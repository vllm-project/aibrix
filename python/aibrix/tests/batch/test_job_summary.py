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

import json
import logging
import sys

import pytest

from aibrix.batch.client import DispatchStats
from aibrix.metadata.core.metrics import Emitter, LogSink
from aibrix.metadata.core.metrics.sink import normalize_metric_tags
from scripts.batch_job_summary import main, summarize
from tests.batch.job_driver.test_base_job_driver import _make_driver, _make_job


def _record(stats, send, storage):
    stats.record_start(limit=1, inflight=1)
    stats.record_persistence(storage_persistence_seconds=storage)
    stats.record_complete(
        success=True,
        latency_seconds=send + storage,
        send_latency_seconds=send,
        limit=1,
        inflight=0,
    )


def test_dispatch_totals_survive_resets_and_repeated_snapshots():
    stats = DispatchStats()
    _record(stats, 0.5, 0.125)
    first = stats.snapshot()
    assert stats.snapshot(reset_window=True).stage_totals == first.stage_totals
    assert stats.snapshot(reset_window=True).stage_totals == first.stage_totals

    stats.record_start(limit=2, inflight=1)
    final = stats.snapshot()
    assert final.stage_totals["queue_wait"] == (2, 0)
    assert final.stage_totals["send"] == (1, 0.5)
    assert final.stage_totals["storage_persistence"] == (1, 0.125)
    assert final.avg_send_latency_seconds is None
    assert first.stage_totals["queue_wait"] == (1, 0)
    assert final.execution_id == first.execution_id
    assert DispatchStats().snapshot().execution_id != first.execution_id


def test_job_summary_separates_identical_final_windows(monkeypatch, caplog):
    sink = LogSink(include_patterns=["metadata.batch.dispatch.telemetry.*"])

    def emit(name, value, *tags):
        assert {tag.name for tag in normalize_metric_tags(tags)} <= {
            "event",
            "job_id",
            "final",
        }
        sink.gauge(name, value, *tags)

    monkeypatch.setattr(Emitter, "gauge", emit)
    caplog.set_level(logging.INFO)
    driver = _make_driver(_make_job())
    for job_id, send, storage in [("A", 0.2, 0.001), ("B", 0.01, 0.191)]:
        stats = DispatchStats()
        for _ in range(100):
            _record(stats, send, storage)
        driver._emit_dispatch_telemetry(
            job_id, stats.snapshot(reset_window=True), 1, final=False
        )
        _record(stats, 0.01, 0.001)
        driver._emit_dispatch_telemetry(
            job_id, stats.snapshot(reset_window=True), 1, final=True
        )

    logs = [
        json.loads(r.message)
        for r in caplog.records
        if "Batch dispatch telemetry summary" in r.message
    ]
    assert len(logs) == 4
    assert (
        logs[1]["avg_send_latency_seconds"]
        == logs[3]["avg_send_latency_seconds"]
        == 0.01
    )
    for job_id, stage, seconds in [
        ("A", "send", 20.01),
        ("B", "storage_persistence", 19.101),
    ]:
        job = summarize(reversed(logs + logs), job_id)
        assert job["dominant_stage"] == stage
        assert job["stages"][stage]["count"] == 101
        assert job["stages"][stage]["total_seconds"] == pytest.approx(seconds)
        assert job["stages"][stage]["avg_seconds"] == pytest.approx(seconds / 101)
        assert job["active_waits"] == []


def test_job_summary_weights_workers_and_keeps_elapsed_separate():
    def snapshot(worker, run, elapsed, count, seconds):
        return dict(
            event="Batch dispatch telemetry summary",
            job_id="A",
            worker_id=worker,
            execution_id=run,
            worker_elapsed_seconds=elapsed,
            stages={"send": {"count": count, "total_seconds": seconds}},
        )

    logs = [
        snapshot("w", "1", 4, 3, 6),
        snapshot("w", "1", 2, 1, 2),
        dict(snapshot("w", "2", 1, 1, 1), pending_step="read", pending_age_seconds=0.5),
        dict(snapshot("w2", "3", 1, 1, 2), final=True, pending_step="read"),
        dict(
            event="Batch job latency telemetry",
            job_id="A",
            execution_duration_ms=5000,
            phase_duration_ms={"validation": 10},
        ),
        dict(
            event="Batch finalize telemetry summary",
            job_id="A",
            stage_duration_ms={"merge": 20},
            job_total_duration_ms=25,
        ),
    ]
    job = summarize(logs + logs, "A")
    assert job["stages"]["send"] == {"count": 5, "total_seconds": 9, "avg_seconds": 1.8}
    assert job["elapsed_seconds"] == 5
    assert job["phase_duration_ms"] == {"validation": 10}
    assert job["finalize_duration_ms"] == 25
    assert job["finalize_stage_duration_ms"] == {"merge": 20}
    assert job["active_waits"] == [
        {"worker_id": "w", "execution_id": "2", "step": "read", "age_seconds": 0.5}
    ]


def test_job_summary_keeps_valid_snapshot_with_incomplete_logs():
    snapshot = dict(
        event="Batch dispatch telemetry summary",
        job_id="A",
        worker_id="w",
        execution_id="run",
        stages={"send": {"count": 2, "total_seconds": 1}},
    )
    valid = dict(snapshot, worker_elapsed_seconds=0)
    missing_worker = dict(valid, execution_id="other")
    del missing_worker["worker_id"]
    logs = [
        missing_worker,
        dict(valid, worker_id=[], execution_id="other"),
        dict(valid, execution_id=None),
        dict(snapshot, stages={}),
        dict(snapshot, worker_elapsed_seconds=None, stages={}),
        dict(snapshot, worker_elapsed_seconds="bad", stages={}),
        valid,
        dict(valid, final=True, stages=None),
    ]
    for events in (logs, reversed(logs)):
        job = summarize(events, "A")
        assert job["worker_executions"] == 1
        assert job["stages"]["send"]["avg_seconds"] == 0.5


def test_job_summary_skips_invalid_stages_without_biasing_averages():
    event = dict(
        event="Batch dispatch telemetry summary",
        job_id="A",
        worker_id="w",
        execution_id="run",
        stages={
            "send": {"count": 2, "total_seconds": 0.5},
            "missing_time": {"count": 5},
            "missing_count": {"total_seconds": 10},
            "bad_count": {"count": "2", "total_seconds": 3},
            "bad_time": {"count": 2, "total_seconds": None},
            "infinite": {"count": 1, "total_seconds": float("inf")},
            "zero_count": {"count": 0, "total_seconds": 3},
            "invalid": [],
        },
    )
    job = summarize([event], "A")
    assert job["stages"] == {
        "send": {"count": 2, "total_seconds": 0.5, "avg_seconds": 0.25}
    }


def test_job_summary_cli_accepts_prefixed_logs(tmp_path, capsys, monkeypatch):
    path = tmp_path / "batch.log"
    path.write_text(
        "noise\ninvalid {\n"
        'INFO - {"event":"Batch job latency telemetry","job_id":"A","execution_duration_ms":250}\n'
    )
    monkeypatch.setattr(sys, "argv", ["summary", "--job-id", "A", str(path)])
    main()
    result = json.loads(capsys.readouterr().out)
    assert result["elapsed_seconds"] == 0.25
    assert result["dominant_stage"] is None
    with pytest.raises(ValueError, match="No batch summary records"):
        summarize([], "missing")
