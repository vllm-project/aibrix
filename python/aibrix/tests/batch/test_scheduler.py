# Copyright 2024 The Aibrix Team.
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

import asyncio
import time
from datetime import datetime, timezone
from types import SimpleNamespace

import pytest

from aibrix.batch.batch_scheduler import BatchScheduler
from aibrix.batch.job_entity import BatchJobState, BatchJobStatus
from aibrix.context import InfrastructureContext
from aibrix.metadata.core.metrics import Emitter, metrics_names

# Stand-in for the JobDriver admit() returns; the scheduler only forwards it.
_SENTINEL_DRIVER = object()


def _pending_job(job_id, due_epoch):
    """Stub pending job with the supplied authoritative deadline."""
    return SimpleNamespace(
        job_id=job_id,
        status=SimpleNamespace(
            state=BatchJobState.CREATED,
            created_at=datetime.fromtimestamp(0, tz=timezone.utc),
        ),
        spec=SimpleNamespace(
            endpoint="/v1/chat/completions",
            completion_window=due_epoch,
            aibrix=None,
        ),
        expiration_timestamp=lambda: due_epoch,
    )


class FakeProgressManager:
    def __init__(self, job_id_status=None, pending=None, in_progress=None):
        self.job_id_status = job_id_status or {}
        self.validated_job_ids = []
        self.expired_job_ids = []
        self.failed_errors = {}
        self._pending = list(pending or [])
        self._in_progress = list(in_progress or [])

    async def get_job(self, job_id):
        for job in [*self._pending, *self._in_progress]:
            if job.job_id == job_id:
                return job
        return None

    async def get_job_status(self, job_id):
        if job_id not in self.job_id_status:
            return None
        return BatchJobStatus(
            jobID=job_id, state=self.job_id_status[job_id], createdAt=datetime.now()
        )

    async def admit(self, job_id):
        self.validated_job_ids.append(job_id)
        if job_id not in self.job_id_status:
            return None
        self.job_id_status[job_id] = BatchJobState.IN_PROGRESS
        # Mirror the real manager: admission removes the job from the pending
        # pool, so list_pending() no longer returns it.
        self._pending = [j for j in self._pending if j.job_id != job_id]
        return _SENTINEL_DRIVER

    async def expire_job(self, job_id):
        self.expired_job_ids.append(job_id)
        # An expired job is finalized in the registry, so it is no longer
        # schedulable afterwards.
        self.job_id_status.pop(job_id, None)
        self._pending = [j for j in self._pending if j.job_id != job_id]
        self._in_progress = [j for j in self._in_progress if j.job_id != job_id]
        return True

    async def list_pending(self):
        return list(self._pending)

    async def list_in_progress(self):
        return list(self._in_progress)


def _make_scheduler(progress_manager, pool_size=1):
    scheduler = BatchScheduler(
        InfrastructureContext(),
        progress_manager,
        pool_size=pool_size,
    )
    scheduler._idle_interval = 0
    return scheduler


@pytest.mark.asyncio
async def test_schedule_next_job_pops_fifo_without_admitting():
    progress_manager = FakeProgressManager(
        {
            "job-1": BatchJobState.CREATED,
            "job-2": BatchJobState.CREATED,
        }
    )
    scheduler = _make_scheduler(progress_manager)
    scheduler.append_job("job-1")
    scheduler.append_job("job-2")

    first = await scheduler.schedule_next_job()
    second = await scheduler.schedule_next_job()
    assert first == "job-1"
    assert second == "job-2"
    assert progress_manager.validated_job_ids == []


@pytest.mark.asyncio
async def test_admit_and_execute_skips_unadmittable_job():
    progress_manager = FakeProgressManager()
    scheduler = _make_scheduler(progress_manager)
    scheduler.append_job("gone-job")

    await scheduler._admit_and_execute_scheduled_job("gone-job")

    assert progress_manager.validated_job_ids == ["gone-job"]


@pytest.mark.asyncio
async def test_scheduler_emits_scheduling_metric_before_admit(monkeypatch):
    metric_calls: list[tuple[str, float, dict[str, str]]] = []

    def _record_timer(name, value, *tags):
        metric_calls.append((name, value, {tag.name: tag.value for tag in tags}))

    async def _skip_execute(job_id, job_driver):
        del job_id, job_driver

    monkeypatch.setattr(Emitter, "timer", _record_timer)
    now = time.time()
    pending_job = _pending_job("job-1", now + 600)
    pending_job.scheduling_started_at = datetime.now(timezone.utc)
    progress_manager = FakeProgressManager(
        {"job-1": BatchJobState.CREATED},
        pending=[pending_job],
    )
    scheduler = _make_scheduler(progress_manager)
    scheduler._execute_scheduled_job = _skip_execute  # type: ignore[method-assign]
    scheduler.append_job("job-1")

    await scheduler._admit_and_execute_scheduled_job("job-1")

    assert progress_manager.validated_job_ids == ["job-1"]
    assert len(metric_calls) == 1
    name, value, tags = metric_calls[0]
    assert (
        name == f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_PHASE_TIME}.ms"
    )
    assert value >= 0
    assert tags["job_id"] == "job-1"
    assert tags["phase"] == "scheduling"
    assert tags["phase_order"] == "010"
    assert tags["event"] == "Batch job latency telemetry"
    assert tags["log_map"] == "phase_duration_ms"
    assert tags["log_key"] == "scheduling"


@pytest.mark.asyncio
async def test_expire_jobs_expires_due_jobs_via_manager():
    # expire_jobs derives deadlines from the registry's pending pool, not a
    # scheduler-side due list.
    now = time.time()
    progress_manager = FakeProgressManager(
        pending=[_pending_job("past", now - 1), _pending_job("future", now + 600)]
    )
    scheduler = _make_scheduler(progress_manager)

    await scheduler.expire_jobs()

    # Past-due jobs are expired through the manager (the registry is the single
    # source of truth); future jobs are untouched.
    assert progress_manager.expired_job_ids == ["past"]
    assert "future" not in progress_manager.expired_job_ids


@pytest.mark.asyncio
async def test_expire_jobs_continues_after_a_job_fails_to_expire():
    now = time.time()
    progress_manager = FakeProgressManager(
        pending=[_pending_job("broken", now - 2), _pending_job("ok", now - 1)]
    )
    real_expire = progress_manager.expire_job

    async def flaky_expire(job_id):
        if job_id == "broken":
            raise RuntimeError("transient storage error")
        return await real_expire(job_id)

    progress_manager.expire_job = flaky_expire
    scheduler = _make_scheduler(progress_manager)

    await scheduler.expire_jobs()

    assert progress_manager.expired_job_ids == ["ok"]


@pytest.mark.asyncio
async def test_expire_jobs_skips_due_finalizing_jobs():
    now = time.time()
    progress_manager = FakeProgressManager(
        in_progress=[
            SimpleNamespace(
                job_id="finalizing",
                status=SimpleNamespace(
                    state=BatchJobState.FINALIZING,
                    created_at=datetime.fromtimestamp(0, tz=timezone.utc),
                ),
                spec=SimpleNamespace(completion_window=now - 1),
            )
        ]
    )
    scheduler = _make_scheduler(progress_manager)

    await scheduler.expire_jobs()

    assert "finalizing" not in progress_manager.expired_job_ids


def test_fifo_scheduling_policy_order_and_empty():
    from aibrix.batch.scheduling_policy import FIFOScheduling, SchedulingPolicy

    policy: SchedulingPolicy = FIFOScheduling()
    assert policy.empty() is True
    assert policy.next() is None

    policy.add("a")
    policy.add("b")
    assert policy.empty() is False
    assert policy.next() == "a"
    assert policy.next() == "b"
    assert policy.next() is None
    assert policy.empty() is True


@pytest.mark.asyncio
async def test_jobs_running_loop_admits_up_to_pool_size_concurrently():
    pool_size = 4
    job_ids = [f"job-{index}" for index in range(pool_size)]
    all_admits_started = asyncio.Event()
    release_admits = asyncio.Event()

    class _Driver:
        async def execute(self, job_id):
            assert release_admits.is_set()

    class _ProgressManager(FakeProgressManager):
        async def admit(self, job_id):
            self.validated_job_ids.append(job_id)
            if len(self.validated_job_ids) == pool_size:
                all_admits_started.set()
            await release_admits.wait()
            return _Driver()

    progress_manager = _ProgressManager()
    scheduler = _make_scheduler(progress_manager, pool_size=pool_size)
    for job_id in job_ids:
        scheduler.append_job(job_id)

    task = asyncio.create_task(scheduler.jobs_running_loop())
    try:
        await asyncio.wait_for(all_admits_started.wait(), timeout=1)
        assert progress_manager.validated_job_ids == job_ids
        assert len(scheduler._job_execution_tasks) == pool_size
    finally:
        release_admits.set()
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        await asyncio.gather(
            *scheduler._job_execution_tasks.values(),
            return_exceptions=True,
        )


@pytest.mark.asyncio
async def test_jobs_running_loop_skips_duplicate_active_job():
    job_id = "job-1"
    first_admit_started = asyncio.Event()
    release_admit = asyncio.Event()
    admit_tasks = []

    class _Driver:
        async def execute(self, job_id):
            pass

    class _ProgressManager(FakeProgressManager):
        async def admit(self, job_id):
            current_task = asyncio.current_task()
            assert current_task is not None
            admit_tasks.append(current_task)
            self.validated_job_ids.append(job_id)
            first_admit_started.set()
            await release_admit.wait()
            return _Driver()

    progress_manager = _ProgressManager()
    scheduler = _make_scheduler(progress_manager, pool_size=2)
    scheduler.append_job(job_id)
    scheduler.append_job(job_id)

    task = asyncio.create_task(scheduler.jobs_running_loop())
    try:
        await asyncio.wait_for(first_admit_started.wait(), timeout=1)
        while not scheduler._policy.empty():
            await asyncio.sleep(0)

        assert progress_manager.validated_job_ids == [job_id]
        assert scheduler._job_execution_tasks[job_id] is admit_tasks[0]
    finally:
        release_admit.set()
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        await asyncio.gather(*admit_tasks, return_exceptions=True)


@pytest.mark.asyncio
@pytest.mark.parametrize("detach_enabled", [False, True])
async def test_stop_detaches_driver_runtimes_only_when_enabled(
    monkeypatch, detach_enabled: bool
):
    from aibrix import envs

    monkeypatch.setattr(envs, "BATCH_DETACH_RUNTIME_ON_SHUTDOWN", detach_enabled)
    progress_manager = FakeProgressManager(
        job_id_status={"job-1": BatchJobState.CREATED}
    )
    executing = asyncio.Event()

    class _Driver:
        def __init__(self) -> None:
            self.detached = False
            self.detached_when_cancelled: bool | None = None

        def detach_runtime_on_cancel(self) -> None:
            self.detached = True

        async def execute(self, job_id):
            del job_id
            executing.set()
            try:
                await asyncio.Event().wait()
            except asyncio.CancelledError:
                self.detached_when_cancelled = self.detached
                raise

    driver = _Driver()

    async def _admit(job_id):
        progress_manager.validated_job_ids.append(job_id)
        return driver

    monkeypatch.setattr(progress_manager, "admit", _admit)
    scheduler = _make_scheduler(progress_manager)
    scheduler._serve_loop = asyncio.get_running_loop()
    task = asyncio.create_task(scheduler._admit_and_execute_scheduled_job("job-1"))
    scheduler._job_execution_tasks["job-1"] = task
    await asyncio.wait_for(executing.wait(), timeout=1)
    assert scheduler._job_drivers == {"job-1": driver}

    await scheduler.stop()

    assert driver.detached_when_cancelled is detach_enabled
    assert task.cancelled()
    assert scheduler._job_drivers == {}
