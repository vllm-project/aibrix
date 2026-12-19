# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Failure-convergence tests for the ModelClaim runtime engine supervisor."""

import os
import select
import signal
import subprocess
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone

import pytest

import aibrix.runtime.model_runtime as runtime_module
from aibrix.runtime.engine_registry import EngineRegistry
from aibrix.runtime.model_runtime import EngineLauncher, ModelRuntime


class _ControlledProcess:
    def __init__(self):
        self.alive = True

    def poll(self):
        return None if self.alive else 1


class _ControlledLauncher(EngineLauncher):
    def __init__(self):
        self.launches = []
        self.processes = {}
        self.stopped = []
        self.stop_exits = True

    def launch(self, inst, artifact_url, engine_config, additional_config):
        process = _ControlledProcess()
        inst.proc = process
        self.launches.append(inst.model_name)
        self.processes.setdefault(inst.model_name, []).append(process)
        return 5000 + len(self.launches)

    def stop(self, inst):
        self.stopped.append(inst.model_name)
        if self.stop_exits and inst.proc is not None:
            inst.proc.alive = False

    def sleep(self, inst, level):
        raise AssertionError("sleep is not part of this test launcher")

    def wake(self, inst):
        raise AssertionError("wake is not part of this test launcher")


def _record():
    return {
        "model_name": "qwen",
        "port": 8100,
        "ipc_name": "kvc_qwen",
        "pid": 4321,
        "pid_start_time": "123456",
        "engine": "vllm",
        "artifact_url": "hf://Qwen/Qwen3-0.6B",
        "engine_config": {"args": {"--max-model-len": "2048"}},
        "additional_config": None,
        "claim_ref": {"namespace": "default", "name": "qwen", "uid": "uid-1"},
        "phase": "active",
        "restart_count": 1,
        "last_error": None,
        "last_transition": "2026-07-14T00:00:00+00:00",
        "next_restart_at": None,
    }


def test_re_adopt_keeps_a_live_engine_without_relaunching(tmp_path, monkeypatch):
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([_record()])
    launcher = _ControlledLauncher()
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: pid == 4321)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda pid: "123456")
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: port == 8100)

    runtime = ModelRuntime(launcher, registry=registry)

    adopted = runtime.list_models()
    assert launcher.launches == []
    assert len(adopted) == 1
    assert adopted[0].model_name == "qwen"
    assert adopted[0].port == 8100
    assert adopted[0].ipc_name == "kvc_qwen"
    assert adopted[0].phase == "active"
    assert adopted[0].restart_count == 1
    assert runtime.snapshot_metrics().re_adoption_outcomes == {"success": 1}


@pytest.mark.parametrize("saved_id", [None, "original-activation"])
def test_re_adopt_persists_the_instance_id_across_runtime_restarts(
    tmp_path, monkeypatch, saved_id
):
    registry = EngineRegistry(tmp_path / "engines.json")
    record = _record()
    if saved_id is not None:
        record["instance_id"] = saved_id
    registry.save([record])
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: pid == 4321)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda pid: "123456")
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: port == 8100)
    monkeypatch.setattr(runtime_module, "gpu_memory_observation", lambda: ([], {}))

    runtime = ModelRuntime(_ControlledLauncher(), registry=registry)
    persisted_id = registry.load()[0].get("instance_id")
    assert isinstance(persisted_id, str) and persisted_id
    if saved_id is not None:
        assert persisted_id == saved_id
    assert runtime.snapshot()["models"][0]["instance_id"] == persisted_id

    restarted = ModelRuntime(_ControlledLauncher(), registry=registry)
    assert restarted.snapshot()["models"][0]["instance_id"] == persisted_id


def test_re_adopt_rejects_a_reused_pid(tmp_path, monkeypatch):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    record = _record()
    record["restart_count"] = 0
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: pid == 4321)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda pid: "other")

    runtime = ModelRuntime(
        _ControlledLauncher(), registry=registry, now=lambda: clock[0]
    )

    adopted = runtime.list_models()[0]
    assert adopted.phase == "restarting"
    assert adopted.restart_count == 1
    assert adopted.next_restart_at == clock[0] + timedelta(seconds=2)
    assert runtime.snapshot_metrics().re_adoption_outcomes == {"restart_scheduled": 1}


@pytest.mark.parametrize(
    "phase, saved, was_ready",
    [
        # Records saved before was_ready existed.
        ("active", None, True),
        ("sleeping", None, True),
        ("booting", None, False),
        # A saved value wins.
        ("active", False, False),
        ("booting", True, True),
    ],
)
def test_re_adopt_restores_whether_an_engine_was_ready(
    tmp_path, monkeypatch, phase, saved, was_ready
):
    record = _record()
    record["phase"] = phase
    if saved is not None:
        record["was_ready"] = saved
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: pid == 4321)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda pid: "123456")
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: False)

    runtime = ModelRuntime(_ControlledLauncher(), registry=registry)

    assert runtime.list_models()[0].was_ready is was_ready


def test_supervisor_restarts_only_the_dead_engine_after_backoff(tmp_path):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = _ControlledLauncher()
    runtime = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
    )
    failed = runtime.activate(
        model_name="failed", artifact_url="hf://Org/Failed", engine="sglang"
    )
    healthy = runtime.activate(
        model_name="healthy", artifact_url="hf://Org/Healthy", engine="sglang"
    )
    healthy_process = healthy.proc
    failed.proc.alive = False

    runtime.supervise_once()

    assert failed.phase == "restarting"
    assert failed.restart_count == 1
    assert failed.next_restart_at == clock[0] + timedelta(seconds=2)
    assert launcher.launches == ["failed", "healthy"]
    assert healthy.proc is healthy_process

    clock[0] += timedelta(seconds=2)
    runtime.supervise_once()

    assert failed.phase == "booting"
    assert launcher.launches == ["failed", "healthy", "failed"]
    assert healthy.proc is healthy_process
    assert runtime.snapshot_metrics().restart_attempts == {"failed": 1}


def test_supervisor_reports_terminal_failure_after_restart_budget(
    tmp_path, monkeypatch
):
    # The engines' PIDs are made up, so no process group of the host is asked.
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda pid: False)
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = _ControlledLauncher()
    runtime = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
        max_restarts=2,
    )
    failed = runtime.activate(
        model_name="failed", artifact_url="hf://Org/Failed", engine="sglang"
    )

    failed.proc.alive = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=2)
    runtime.supervise_once()

    failed.proc.alive = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=4)
    runtime.supervise_once()

    failed.proc.alive = False
    runtime.supervise_once()

    snapshot = runtime.snapshot()["models"]
    assert launcher.launches == ["failed", "failed", "failed"]
    assert failed.phase == "failed"
    assert failed.restart_count == 2
    assert failed.last_error == "engine exited; restart budget exhausted"
    assert snapshot[0]["alive"] is False
    assert snapshot[0]["ready"] is False
    assert snapshot[0]["phase"] == "failed"
    metrics = runtime.snapshot_metrics()
    assert metrics.restart_attempts == {"failed": 2}
    assert metrics.restart_budget_exhausted == {"failed": 1}


def test_supervisor_cleans_an_orphaned_process_group_before_backoff(
    tmp_path, monkeypatch
):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = _ControlledLauncher()
    runtime = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
    )
    failed = runtime.activate(
        model_name="failed", artifact_url="hf://Org/Failed", engine="sglang"
    )
    stale_pid = failed.pid
    failed.proc.alive = False

    group_liveness = iter((True, True, False))
    monkeypatch.setattr(
        runtime_module,
        "process_group_is_alive",
        lambda process_group_id: next(group_liveness, False),
    )
    killed = []
    monkeypatch.setattr(
        runtime_module.os,
        "killpg",
        lambda process_group_id, signum: killed.append((process_group_id, signum)),
    )

    runtime.supervise_once()

    assert launcher.launches == ["failed"]
    assert launcher.stopped == ["failed"]
    assert killed == [(stale_pid, signal.SIGKILL)]
    assert failed.next_restart_at == clock[0] + timedelta(seconds=2)

    clock[0] += timedelta(seconds=2)
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: False)
    runtime.supervise_once()

    assert launcher.launches == ["failed", "failed"]


def _hanging_engine(tmp_path, monkeypatch, engine="vllm", **kwargs):
    """A runtime with one live engine whose health check the test controls.
    Its process group lives as long as its process."""
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = _ControlledLauncher()
    runtime = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
        **kwargs,
    )
    inst = runtime.activate(
        model_name="hung", artifact_url="hf://Org/Hung", engine=engine
    )
    ready = [True]
    # The probe takes an optional timeout, so keep the stub tolerant of it.
    monkeypatch.setattr(
        runtime_module, "engine_ready", lambda port, *_args, **_kwargs: ready[0]
    )
    monkeypatch.setattr(
        runtime_module,
        "process_group_is_alive",
        lambda process_group_id: inst.proc is not None and inst.proc.alive,
    )
    killed = []
    monkeypatch.setattr(
        runtime_module.os,
        "killpg",
        lambda process_group_id, signum: killed.append((process_group_id, signum)),
    )
    return clock, launcher, runtime, inst, ready, killed


def test_supervisor_restarts_an_engine_that_stays_unready_after_being_ready(
    tmp_path, monkeypatch
):
    clock, launcher, runtime, inst, ready, killed = _hanging_engine(
        tmp_path, monkeypatch
    )
    runtime.supervise_once()
    assert inst.phase == "active"

    ready[0] = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=59)
    runtime.supervise_once()

    assert inst.phase == "booting"
    assert launcher.stopped == []

    clock[0] += timedelta(seconds=1)
    runtime.supervise_once()

    assert launcher.stopped == ["hung"]
    assert killed == []
    assert inst.phase == "restarting"
    assert inst.restart_count == 1
    assert inst.last_error == "engine not ready for 60s after it was ready"

    clock[0] += timedelta(seconds=2)
    runtime.supervise_once()

    assert launcher.launches == ["hung", "hung"]
    assert inst.phase == "booting"
    # The replacement loads the model again, for as long as that takes.
    clock[0] += timedelta(minutes=10)
    runtime.supervise_once()
    assert inst.phase == "booting"
    assert launcher.stopped == ["hung"]


def test_supervisor_kills_a_hanging_engine_that_ignores_sigterm(tmp_path, monkeypatch):
    clock, launcher, runtime, inst, ready, _ = _hanging_engine(tmp_path, monkeypatch)
    # The launcher's stop stands for SIGTERM, which this engine ignores.
    launcher.stop_exits = False
    hung_pid = inst.pid
    killed = []

    def killpg(process_group_id, signum):
        killed.append((process_group_id, signum, list(launcher.stopped)))
        inst.proc.alive = False

    monkeypatch.setattr(runtime_module.os, "killpg", killpg)
    runtime.supervise_once()
    ready[0] = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=60)
    runtime.supervise_once()

    assert killed == [(hung_pid, signal.SIGKILL, ["hung"])]
    assert inst.phase == "restarting"

    clock[0] += timedelta(seconds=2)
    runtime.supervise_once()

    assert launcher.launches == ["hung", "hung"]
    assert inst.phase == "booting"


def test_supervisor_does_not_restart_an_unready_sglang_engine(tmp_path, monkeypatch):
    clock, launcher, runtime, inst, ready, _ = _hanging_engine(
        tmp_path, monkeypatch, engine="sglang"
    )
    runtime.supervise_once()
    assert inst.phase == "active"

    ready[0] = False
    runtime.supervise_once()
    clock[0] += timedelta(minutes=10)
    runtime.supervise_once()

    assert inst.phase == "booting"
    assert launcher.stopped == []


def test_supervisor_gives_a_first_boot_no_deadline(tmp_path, monkeypatch):
    clock, launcher, runtime, inst, ready, _ = _hanging_engine(tmp_path, monkeypatch)
    ready[0] = False

    runtime.supervise_once()
    clock[0] += timedelta(minutes=30)
    runtime.supervise_once()

    assert inst.phase == "booting"
    assert launcher.stopped == []
    assert launcher.launches == ["hung"]


def test_supervisor_counts_unready_time_from_the_latest_phase_change(
    tmp_path, monkeypatch
):
    clock, launcher, runtime, inst, ready, _ = _hanging_engine(tmp_path, monkeypatch)
    runtime.supervise_once()
    ready[0] = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=30)
    with runtime._lock:
        runtime._transition(inst, "sleeping")
    clock[0] += timedelta(hours=1)
    with runtime._lock:
        runtime._transition(inst, "booting")

    runtime.supervise_once()
    clock[0] += timedelta(seconds=59)
    runtime.supervise_once()

    assert inst.phase == "booting"
    assert launcher.stopped == []

    clock[0] += timedelta(seconds=1)
    runtime.supervise_once()

    assert launcher.stopped == ["hung"]
    assert inst.phase == "restarting"


def test_supervisor_says_why_a_hanging_engine_failed(tmp_path, monkeypatch):
    clock, launcher, runtime, inst, ready, _ = _hanging_engine(
        tmp_path, monkeypatch, max_restarts=1
    )
    for _ in range(2):
        ready[0] = True
        runtime.supervise_once()
        ready[0] = False
        runtime.supervise_once()
        clock[0] += timedelta(seconds=60)
        runtime.supervise_once()
        clock[0] += timedelta(seconds=2)
        runtime.supervise_once()

    assert launcher.launches == ["hung", "hung"]
    assert inst.phase == "failed"
    assert inst.last_error == (
        "engine not ready for 60s after it was ready; restart budget exhausted"
    )


def test_supervisor_restarts_a_hanging_engine_after_the_agent_restarts(
    tmp_path, monkeypatch
):
    clock, _, runtime, inst, ready, _ = _hanging_engine(tmp_path, monkeypatch)
    runtime.supervise_once()
    ready[0] = False
    runtime.supervise_once()
    clock[0] += timedelta(seconds=30)

    # The agent restarts, and the engine keeps running under the same PID.
    group = {"alive": True}
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: group["alive"])
    monkeypatch.setattr(
        runtime_module, "process_start_time", lambda pid: inst.pid_start_time
    )
    monkeypatch.setattr(
        runtime_module, "process_group_is_alive", lambda pid: group["alive"]
    )
    monkeypatch.setattr(
        runtime_module.os,
        "killpg",
        lambda process_group_id, signum: group.update(alive=False),
    )
    launcher = _ControlledLauncher()
    agent = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
    )
    adopted = agent.list_models()[0]
    assert adopted.phase == "booting"

    agent.supervise_once()
    assert launcher.stopped == []

    clock[0] += timedelta(seconds=30)
    agent.supervise_once()

    assert launcher.stopped == ["hung"]
    assert adopted.phase == "restarting"
    assert adopted.last_error == "engine not ready for 60s after it was ready"


def test_supervisor_restarts_an_engine_that_hangs_right_after_re_adoption(
    tmp_path, monkeypatch
):
    clock, _, runtime, inst, ready, _ = _hanging_engine(tmp_path, monkeypatch)
    # The agent restarts while the engine is still on its first boot.
    ready[0] = False
    runtime.supervise_once()
    assert not inst.was_ready

    group = {"alive": True}
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: group["alive"])
    monkeypatch.setattr(
        runtime_module, "process_start_time", lambda pid: inst.pid_start_time
    )
    monkeypatch.setattr(
        runtime_module, "process_group_is_alive", lambda pid: group["alive"]
    )
    monkeypatch.setattr(
        runtime_module.os,
        "killpg",
        lambda process_group_id, signum: group.update(alive=False),
    )
    # Re-adoption finds the engine ready, and it hangs before the next pass.
    ready[0] = True
    launcher = _ControlledLauncher()
    agent = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
    )
    adopted = agent.list_models()[0]
    assert adopted.phase == "active"
    ready[0] = False

    agent.supervise_once()
    clock[0] += timedelta(seconds=60)
    agent.supervise_once()

    assert launcher.stopped == ["hung"]
    assert adopted.phase == "restarting"


class _WakeFailingLauncher(_ControlledLauncher):
    """A launcher whose engines sleep, and whose wakes all fail."""

    def sleep(self, inst, level):
        pass

    def wake(self, inst):
        raise RuntimeError("wake timed out")


def _engine_asleep(tmp_path, monkeypatch):
    """A runtime with one sleeping vLLM engine whose wakes fail. Its process
    group lives as long as its process, and the waits between health checks and
    after a kill take no time."""
    launcher = _WakeFailingLauncher()
    registry = EngineRegistry(tmp_path / "engines.json")
    runtime = ModelRuntime(launcher, registry=registry)
    inst = runtime.activate(model_name="m", artifact_url="hf://Org/M")
    with runtime._lock:
        runtime._transition(inst, "sleeping")
    monkeypatch.setattr(runtime_module, "ENGINE_GONE_PROBE_INTERVAL_SECONDS", 0)
    monkeypatch.setattr(runtime_module, "ENGINE_STOP_WAIT_SECONDS", 0)
    monkeypatch.setattr(
        runtime_module,
        "process_group_is_alive",
        lambda process_group_id: inst.proc.alive,
    )
    return runtime, launcher, registry, inst


@pytest.mark.parametrize(
    "process_alive,healthy,why",
    [
        pytest.param(True, False, "it failed 3 health checks in a row", id="api-up"),
        pytest.param(False, True, "its process exited", id="process-exited"),
        pytest.param(True, True, None, id="engine-healthy"),
    ],
)
def test_a_failed_wake_fails_an_engine_that_died(
    tmp_path, monkeypatch, process_alive, healthy, why
):
    runtime, launcher, registry, inst = _engine_asleep(tmp_path, monkeypatch)
    inst.proc.alive = process_alive
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: healthy)

    with pytest.raises(RuntimeError, match="wake timed out"):
        runtime.wake("m", operation_id="wake-1")

    outcomes = runtime.snapshot_metrics().lifecycle_outcomes
    if why is None:
        assert inst.phase == "sleeping"
        assert launcher.stopped == []
        assert outcomes == {("m", "wake", "failed"): 1}
        return
    assert inst.phase == "failed"
    assert (
        inst.last_error == f"engine failed during a wake, since {why}: wake timed out"
    )
    assert outcomes == {("m", "wake", "engine_failed"): 1}
    # A process that is still running is stopped first.
    assert launcher.stopped == (["m"] if process_alive else [])
    assert not inst.stop_pending
    assert registry.load()[0]["phase"] == "failed"
    # The supervisor does not restart a failed engine in place.
    runtime.supervise_once()
    assert launcher.launches == ["m"]
    assert inst.phase == "failed"


def test_a_failed_wake_keeps_an_engine_that_passes_a_later_health_check(
    tmp_path, monkeypatch
):
    runtime, launcher, _, inst = _engine_asleep(tmp_path, monkeypatch)
    answers = iter([False, True])
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: next(answers))

    with pytest.raises(RuntimeError, match="wake timed out"):
        runtime.wake("m", operation_id="wake-1")

    assert inst.phase == "sleeping"
    assert launcher.stopped == []
    assert next(answers, None) is None


def test_supervisor_stops_a_failed_engine_whose_processes_outlived_the_stop(
    tmp_path, monkeypatch
):
    runtime, launcher, _, inst = _engine_asleep(tmp_path, monkeypatch)
    # Neither SIGTERM nor SIGKILL ends the group at first.
    launcher.stop_exits = False
    monkeypatch.setattr(runtime_module.os, "killpg", lambda *_: None)
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: False)

    with pytest.raises(RuntimeError, match="wake timed out"):
        runtime.wake("m", operation_id="wake-1")

    assert inst.phase == "failed"
    assert inst.stop_pending
    assert launcher.stopped == ["m"]
    # Its processes may still hold its memory, so it is reported alive.
    assert runtime.snapshot()["models"][0]["alive"] is True

    runtime.supervise_once()
    assert launcher.stopped == ["m", "m"]
    assert inst.stop_pending

    inst.proc.alive = False
    runtime.supervise_once()
    assert not inst.stop_pending
    assert runtime.snapshot()["models"][0]["alive"] is False
    runtime.supervise_once()
    assert launcher.stopped == ["m", "m"]
    assert launcher.launches == ["m"]


def test_restart_budget_failure_stops_processes_that_outlived_the_stop(
    tmp_path, monkeypatch, caplog
):
    runtime, launcher, _, inst = _engine_asleep(tmp_path, monkeypatch)
    with runtime._lock:
        runtime._transition(inst, "active")
    inst.restart_count = runtime._max_restarts
    launcher.stop_exits = False
    monkeypatch.setattr(runtime_module.os, "killpg", lambda *_: None)

    with runtime._lock:
        runtime._schedule_restart(inst, "engine exited")

    assert inst.phase == "failed"
    assert inst.last_error == "engine exited; restart budget exhausted"
    assert runtime.snapshot_metrics().restart_budget_exhausted == {"m": 1}
    assert "failed: engine exited; restart budget exhausted" in caplog.text
    assert "still has processes after its stop" in caplog.text
    assert inst.stop_pending
    assert runtime.snapshot()["models"][0]["alive"] is True
    inst.proc.alive = False
    runtime.supervise_once()
    assert not inst.stop_pending
    assert runtime.snapshot()["models"][0]["alive"] is False


def test_supervisor_fails_a_sleeping_engine_that_exits(tmp_path, monkeypatch):
    runtime, launcher, registry, inst = _engine_asleep(tmp_path, monkeypatch)
    inst.proc.alive = False

    runtime.supervise_once()

    assert inst.phase == "failed"
    assert inst.last_error == "engine exited while asleep"
    assert registry.load()[0]["phase"] == "failed"
    runtime.supervise_once()
    assert launcher.launches == ["m"]
    assert inst.phase == "failed"


@pytest.mark.parametrize("write_failure", [False, True])
def test_guarded_deactivate_removes_a_clean_failed_record_without_signaling(
    tmp_path, monkeypatch, write_failure
):
    monkeypatch.setenv("AIBRIX_WEIGHT_CACHE_DIR", str(tmp_path))
    runtime, launcher, registry, inst = _engine_asleep(tmp_path, monkeypatch)
    inst.proc.alive = False
    runtime.supervise_once()
    assert inst.phase == "failed"
    assert not inst.stop_pending
    # By the time the controller stops the failed record, the group ID may
    # belong to an unrelated process.
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda pid: True)

    if write_failure:

        def fail_save(_):
            raise OSError("registry unavailable")

        with monkeypatch.context() as patch:
            patch.setattr(registry, "save", fail_save)
            with pytest.raises(OSError, match="registry unavailable"):
                runtime.deactivate("m", instance_id=inst.instance_id)
        assert runtime.list_models() == [inst]
        assert inst.phase == "failed"
        assert registry.load()[0]["instance_id"] == inst.instance_id

    runtime.deactivate("m", instance_id=inst.instance_id)

    assert launcher.stopped == []
    assert runtime.list_models() == []
    assert registry.load() == []


def test_re_adoption_fails_a_sleeping_engine_that_is_gone(tmp_path, monkeypatch):
    record = _record()
    record["phase"] = "sleeping"
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    launcher = _ControlledLauncher()
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: False)
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda pid: False)

    runtime = ModelRuntime(launcher, registry=registry)

    adopted = runtime.list_models()[0]
    assert adopted.phase == "failed"
    assert adopted.last_error == "engine exited while asleep"
    assert launcher.launches == []
    assert registry.load()[0]["phase"] == "failed"


def test_supervisor_treats_missing_process_group_id_as_clean(tmp_path, monkeypatch):
    launcher = _ControlledLauncher()
    runtime = ModelRuntime(launcher, registry=EngineRegistry(tmp_path / "engines.json"))
    inst = runtime.activate(
        model_name="no-pid", artifact_url="hf://Org/NoPID", engine="sglang"
    )
    inst.pid = None
    monkeypatch.setattr(
        runtime_module,
        "process_group_is_alive",
        lambda _: pytest.fail("missing PID must not be probed"),
    )

    assert runtime._terminate_stale_process_group(inst)
    assert launcher.stopped == []


def test_re_adopt_stops_an_orphaned_group_for_a_terminal_engine(tmp_path, monkeypatch):
    record = _record()
    record["phase"] = "failed"
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    launcher = _ControlledLauncher()
    group = {"alive": True}
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: group["alive"])
    monkeypatch.setattr(
        runtime_module, "process_group_is_alive", lambda pid: group["alive"]
    )
    monkeypatch.setattr(runtime_module.os, "killpg", lambda *_: None)

    runtime = ModelRuntime(launcher, registry=registry)

    adopted = runtime.list_models()[0]
    assert adopted.phase == "failed"
    assert launcher.stopped == ["qwen"]
    # The group outlived the stop. The supervisor stops it again, and the
    # engine is reported alive until the group is gone.
    assert adopted.stop_pending
    assert runtime.snapshot()["models"][0]["alive"] is True
    runtime.supervise_once()
    assert launcher.stopped == ["qwen", "qwen"]

    group["alive"] = False
    runtime.supervise_once()
    assert not adopted.stop_pending
    assert runtime.snapshot()["models"][0]["alive"] is False


def test_deactivate_keeps_real_process_in_stopping_state_until_exit(tmp_path):
    registry = EngineRegistry(tmp_path / "engines.json")
    launcher = _ControlledLauncher()
    launcher.stop_exits = False
    runtime = ModelRuntime(launcher, registry=registry)
    inst = runtime.activate(
        model_name="stopping", artifact_url="hf://Org/Stopping", engine="sglang"
    )

    runtime.deactivate("stopping")

    assert runtime.list_models() == [inst]
    assert inst.phase == "stopping"
    assert registry.load()[0]["phase"] == "stopping"

    inst.proc.alive = False
    runtime.supervise_once()

    assert runtime.list_models() == []
    assert registry.load() == []


@pytest.mark.skipif(os.name != "posix", reason="requires POSIX process groups")
def test_stop_terminates_a_real_process_ignoring_sigterm(tmp_path, monkeypatch):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = runtime_module.SubprocessEngineLauncher()
    processes = []

    def launch(inst, *_):
        proc = subprocess.Popen(
            [
                sys.executable,
                "-u",
                "-c",
                "import signal; signal.signal(signal.SIGTERM, signal.SIG_IGN); "
                "print('ready'); signal.pause()",
            ],
            stdout=subprocess.PIPE,
            start_new_session=True,
        )
        processes.append(proc)
        inst.proc = proc
        assert select.select([proc.stdout], [], [], 5)[0], "child did not become ready"
        assert proc.stdout.readline() == b"ready\n"
        return proc.pid

    monkeypatch.setattr(launcher, "launch", launch)
    monkeypatch.setattr(runtime_module, "instance_ready", lambda _: True)
    runtime = ModelRuntime(
        launcher,
        registry=EngineRegistry(tmp_path / "engines.json"),
        now=lambda: clock[0],
    )
    try:
        stuck = runtime.activate(
            model_name="stuck", artifact_url="hf://Org/Stuck", engine="sglang"
        )
        other = runtime.activate(
            model_name="other", artifact_url="hf://Org/Other", engine="sglang"
        )
        runtime.deactivate("stuck")
        clock[0] += timedelta(seconds=29.9)
        runtime.supervise_once()
        assert stuck.proc.poll() is None
        clock[0] += timedelta(seconds=0.1)
        runtime.supervise_once()
        assert stuck.proc.wait(timeout=5) == -signal.SIGKILL
        runtime.supervise_once()
        assert runtime.list_models() == [other]
        assert other.proc.poll() is None
    finally:
        for proc in processes:
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGKILL)
            proc.wait(timeout=5)
            proc.stdout.close()


def test_production_singleton_enables_registry_and_supervisor(tmp_path, monkeypatch):
    monkeypatch.delenv("AIBRIX_MODEL_RUNTIME_MOCK", raising=False)
    monkeypatch.setenv("AIBRIX_ENGINE_REGISTRY_PATH", str(tmp_path / "engines.json"))
    monkeypatch.setattr(runtime_module, "SubprocessEngineLauncher", _ControlledLauncher)
    runtime_module._AGENT = None

    runtime = runtime_module.get_model_runtime()
    try:
        assert runtime._registry.path == tmp_path / "engines.json"
        assert runtime._supervisor_thread is not None
        assert runtime._supervisor_thread.is_alive()
    finally:
        runtime.stop_supervisor()
        runtime_module._AGENT = None


@pytest.fixture
def stopping_runtime(tmp_path, monkeypatch):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = _ControlledLauncher()
    launcher.stop_exits = False
    registry = EngineRegistry(tmp_path / "engines.json")
    runtime = ModelRuntime(launcher, registry=registry, now=lambda: clock[0])
    signals = []
    monkeypatch.setattr(
        runtime_module.os, "killpg", lambda pid, sig: signals.append((pid, sig))
    )
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: False)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: "123456")
    monkeypatch.setattr(runtime_module, "instance_ready", lambda _: True)
    inst = runtime.activate(model_name="stuck", artifact_url="hf://Org/Stuck")
    return runtime, inst, launcher, registry, clock, signals


@pytest.mark.parametrize("operation", ["deactivate", "supervise"])
def test_expired_mock_stop_never_signals_host_processes(monkeypatch, operation):
    clock = [datetime(2026, 7, 14, tzinfo=timezone.utc)]
    launcher = runtime_module.MockEngineLauncher()
    runtime = ModelRuntime(launcher, now=lambda: clock[0])
    inst = runtime.activate(model_name="mock", artifact_url="hf://Org/Mock")
    # Simulate an interrupted stop rather than the normal mock deactivation,
    # which immediately removes an instance without a process handle.
    inst.phase = "stopping"
    clock[0] += timedelta(seconds=31)
    signals = []
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: None)
    monkeypatch.setattr(
        runtime_module.os, "killpg", lambda pid, sig: signals.append((pid, sig))
    )

    if operation == "deactivate":
        runtime.deactivate("mock")
        assert runtime.list_models() == []
    else:
        runtime.supervise_once()
    assert signals == []
    assert launcher.stopped == ["mock"]


def test_stop_escalates_only_after_grace_and_retains_record_until_exit(
    stopping_runtime,
):
    runtime, inst, launcher, registry, clock, signals = stopping_runtime
    other = runtime.activate(model_name="other", artifact_url="hf://Org/Other")
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=29.9)
    runtime.supervise_once()
    assert signals == []

    clock[0] += timedelta(seconds=0.1)
    runtime.supervise_once()
    assert signals == [(inst.pid, signal.SIGKILL)]
    assert inst in runtime.list_models()
    assert any(record["model_name"] == "stuck" for record in registry.load())
    assert other.proc.alive
    assert other.phase == "active"
    assert set(launcher.stopped) == {"stuck"}

    inst.proc.alive = False
    runtime.supervise_once()
    assert runtime.list_models() == [other]
    assert [record["model_name"] for record in registry.load()] == ["other"]


def test_stop_does_not_force_kill_an_engine_that_exits_during_grace(stopping_runtime):
    runtime, inst, _, registry, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    inst.proc.alive = False
    clock[0] += timedelta(seconds=31)
    runtime.supervise_once()
    assert runtime.list_models() == []
    assert registry.load() == []
    assert signals == []


@pytest.mark.parametrize("retry", ["deactivate", "supervise"])
def test_stop_errors_do_not_extend_the_grace_period(
    stopping_runtime, monkeypatch, retry
):
    runtime, inst, launcher, registry, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    started = inst.last_transition
    clock[0] += timedelta(seconds=20)

    def fail_stop(_):
        raise RuntimeError("stop unavailable")

    monkeypatch.setattr(launcher, "stop", fail_stop)
    if retry == "deactivate":
        with pytest.raises(RuntimeError, match="stop unavailable"):
            runtime.deactivate("stuck")
    else:
        runtime.supervise_once()
    assert inst.last_transition == started
    assert registry.load()[0]["last_transition"] == started.isoformat()

    clock[0] += timedelta(seconds=10)
    runtime.supervise_once()
    assert signals == [(inst.pid, signal.SIGKILL)]


def test_repeated_deactivate_does_not_extend_stop_grace(stopping_runtime):
    runtime, inst, _, _, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=20)
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=10)
    runtime.supervise_once()
    assert signals == [(inst.pid, signal.SIGKILL)]


@pytest.mark.parametrize("elapsed", [20, 31])
def test_re_adopt_preserves_stop_deadline(tmp_path, monkeypatch, elapsed):
    record = _record()
    record["phase"] = "stopping"
    started = datetime.fromisoformat(record["last_transition"])
    clock = [started + timedelta(seconds=elapsed)]
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    launcher = _ControlledLauncher()
    launcher.stop_exits = False
    signals = []
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda _: True)
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: True)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: "123456")
    monkeypatch.setattr(
        runtime_module.os, "killpg", lambda pid, sig: signals.append((pid, sig))
    )

    runtime = ModelRuntime(launcher, registry=registry, now=lambda: clock[0])
    assert runtime.list_models()[0].last_transition == started
    if elapsed < 30:
        assert signals == []
        assert launcher.stopped == ["qwen"]
        clock[0] = started + timedelta(seconds=30)
        runtime.supervise_once()
    assert signals == [(4321, signal.SIGKILL)]
    assert registry.load()[0]["phase"] == "stopping"


def test_re_adopt_keeps_stop_failure_retryable(tmp_path, monkeypatch):
    record = _record()
    record["phase"] = "stopping"
    started = datetime.fromisoformat(record["last_transition"])
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([record])
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda _: True)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: "123456")

    def fail_killpg(pid, sig):
        raise PermissionError("signal denied")

    monkeypatch.setattr(runtime_module.os, "killpg", fail_killpg)
    runtime = ModelRuntime(
        _ControlledLauncher(),
        registry=registry,
        now=lambda: started + timedelta(seconds=31),
    )
    inst = runtime.list_models()[0]
    assert "signal denied" in inst.last_error
    assert inst.last_transition == started
    assert registry.load()[0]["last_error"] == inst.last_error
    signals = []
    monkeypatch.setattr(
        runtime_module.os, "killpg", lambda pid, sig: signals.append((pid, sig))
    )
    runtime.supervise_once()
    assert (4321, signal.SIGKILL) in signals


def test_stop_waits_for_surviving_process_group(stopping_runtime, monkeypatch):
    runtime, inst, _, registry, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    inst.proc.alive = False
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: True)
    # A missing leader must not prevent stopping its surviving worker group.
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: None)
    clock[0] += timedelta(seconds=30)
    runtime.supervise_once()
    assert signals == [(inst.pid, signal.SIGKILL)]
    assert registry.load()[0]["phase"] == "stopping"
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: False)
    runtime.supervise_once()
    assert registry.load() == []


@pytest.mark.parametrize("operation", ["supervise", "deactivate", "re_adopt"])
def test_stop_does_not_signal_a_reused_pid(stopping_runtime, monkeypatch, operation):
    runtime, inst, _, registry, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=30)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda _: "different")
    inst.proc.alive = False
    monkeypatch.setattr(runtime_module, "process_group_is_alive", lambda _: True)
    if operation == "deactivate":
        runtime.deactivate("stuck")
    elif operation == "re_adopt":
        runtime = ModelRuntime(
            runtime._launcher, registry=registry, now=lambda: clock[0]
        )
    else:
        runtime.supervise_once()
    assert signals == []
    assert runtime.list_models() == []
    assert registry.load() == []
    runtime.deactivate("stuck")
    replacement = runtime.activate(model_name="stuck", artifact_url="hf://Org/Stuck")
    assert replacement.phase != "stopping"


@pytest.mark.parametrize("error", [ProcessLookupError, PermissionError])
def test_force_stop_handles_signal_races_and_retries(
    stopping_runtime, monkeypatch, error
):
    runtime, inst, _, registry, clock, signals = stopping_runtime
    runtime.deactivate("stuck")
    started = inst.last_transition
    clock[0] += timedelta(seconds=30)

    def fail_killpg(pid, sig):
        assert (pid, sig) == (inst.pid, signal.SIGKILL)
        if error is ProcessLookupError:
            inst.proc.alive = False
        raise error("signal failed")

    monkeypatch.setattr(runtime_module.os, "killpg", fail_killpg)
    runtime.supervise_once()
    assert inst.last_transition == started
    assert registry.load()[0]["phase"] == "stopping"
    if error is PermissionError:
        assert "signal failed" in inst.last_error
        monkeypatch.setattr(
            runtime_module.os, "killpg", lambda pid, sig: signals.append((pid, sig))
        )
        runtime.supervise_once()
        assert signals == [(inst.pid, signal.SIGKILL)]
        inst.proc.alive = False
    runtime.supervise_once()
    assert registry.load() == []


def test_deactivate_ignores_process_lookup_race(stopping_runtime, monkeypatch):
    runtime, inst, _, registry, clock, _ = stopping_runtime
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=30)

    def disappeared(pid, sig):
        inst.proc.alive = False
        raise ProcessLookupError("already gone")

    monkeypatch.setattr(runtime_module.os, "killpg", disappeared)
    runtime.deactivate("stuck")
    assert inst.last_error is None
    assert registry.load() == []


def test_force_stop_logs_model_pid_and_wait(stopping_runtime, monkeypatch):
    runtime, inst, _, _, clock, _ = stopping_runtime
    warnings = []
    monkeypatch.setattr(
        runtime_module.logger, "warning", lambda *args, **kwargs: warnings.append(args)
    )
    runtime.deactivate("stuck")
    clock[0] += timedelta(seconds=30)
    runtime.supervise_once()
    assert any(
        "SIGKILL" in args[0] and args[1:] == ("stuck", inst.pid, 30.0)
        for args in warnings
    )


def test_concurrent_runtime_initialization_keeps_one_legacy_instance_id(
    tmp_path, monkeypatch
):
    registry = EngineRegistry(tmp_path / "engines.json")
    registry.save([_record()])
    monkeypatch.setattr(runtime_module, "_AGENT", None)
    monkeypatch.delenv("AIBRIX_MODEL_RUNTIME_MOCK", raising=False)
    monkeypatch.setenv("AIBRIX_ENGINE_REGISTRY_PATH", str(registry.path))
    monkeypatch.setattr(runtime_module, "SubprocessEngineLauncher", _ControlledLauncher)
    monkeypatch.setattr(runtime_module, "pid_is_alive", lambda pid: pid == 4321)
    monkeypatch.setattr(runtime_module, "process_start_time", lambda pid: "123456")
    monkeypatch.setattr(runtime_module, "engine_ready", lambda port: port == 8100)

    first_read = threading.Event()
    second_read = threading.Event()
    load = EngineRegistry.load

    def load_with_overlap(self):
        records = load(self)
        if first_read.is_set():
            second_read.set()
        else:
            first_read.set()
            # Give the concurrent caller time to read the same legacy record.
            second_read.wait(1)
        return records

    monkeypatch.setattr(EngineRegistry, "load", load_with_overlap)
    with ThreadPoolExecutor(2) as pool:
        first = pool.submit(runtime_module.get_model_runtime)
        assert first_read.wait(5)
        second = pool.submit(runtime_module.get_model_runtime)
        runtimes = first.result(), second.result()
    try:
        persisted_id = load(registry)[0]["instance_id"]
        assert [runtime.list_models()[0].instance_id for runtime in runtimes] == [
            persisted_id,
            persisted_id,
        ]
        assert not second_read.is_set()
    finally:
        for runtime in runtimes:
            runtime.stop_supervisor()
