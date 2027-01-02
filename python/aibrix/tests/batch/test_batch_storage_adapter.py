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

"""Unit tests for BatchStorageAdapter.finalize_job_output_data metastore-based behavior"""

import asyncio
import json
import logging
import time
import uuid
from datetime import datetime, timezone
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import pytest

from aibrix.batch.job_entity import (
    AibrixMetadata,
    BatchJob,
    BatchJobEndpoint,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    BatchUsage,
    ClientConfig,
    CompletionWindow,
    ObjectMeta,
    RequestCountStats,
    TypeMeta,
)
from aibrix.batch.storage import adapter as adapter_module
from aibrix.batch.storage import batch_metastore
from aibrix.batch.storage.adapter import BatchStorageAdapter
from aibrix.batch.storage.batch_metastore import METASTORE_FANOUT_CONCURRENCY
from aibrix.metadata.core import JsonProfiler
from aibrix.metadata.core.metrics import metrics_names
from aibrix.storage import create_storage
from aibrix.storage.base import (
    LOCAL_PART_PROVIDER_MARKER,
    LOCAL_PART_PROVIDER_MARKER_VALUE,
    BaseStorage,
    StorageType,
)
from aibrix.storage.redis import RedisStorage
from tests.fake.redis import FakeRedisClient


def create_test_batch_job(
    job_id: str = "test-job-id",
    input_file_id: str = "test-input-file",
    state: BatchJobState = BatchJobState.CREATED,
    launched: int = 0,
    completed: int = 0,
    failed: int = 0,
    total: int = 0,
    output_file_id: str = "output_123",
    error_file_id: str = "error_123",
    temp_output_file_id: str = "temp_output_123",
    temp_error_file_id: str = "temp_error_123",
) -> BatchJob:
    """Factory function to create BatchJob instances for testing."""
    return BatchJob(
        typeMeta=TypeMeta(apiVersion="batch/v1", kind="Job"),
        metadata=ObjectMeta(
            name="test-job",
            namespace="default",
            uid=str(uuid.uuid4()),
            creationTimestamp=datetime.now(timezone.utc),
            resourceVersion=None,
            deletionTimestamp=None,
        ),
        spec=BatchJobSpec(
            input_file_id=input_file_id,
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
        ),
        status=BatchJobStatus(
            jobID=job_id,
            state=state,
            createdAt=datetime.now(timezone.utc),
            outputFileID=output_file_id,
            errorFileID=error_file_id,
            tempOutputFileID=temp_output_file_id,
            tempErrorFileID=temp_error_file_id,
            requestCounts=RequestCountStats(
                total=total,
                launched=launched,
                completed=completed,
                failed=failed,
            ),
        ),
    )


def _readline_iter_from_lines(lines: list):
    """Build an async generator that yields the given lines, mimicking
    BaseStorage.readline_iter for tests."""

    async def _iter(*_args, **_kwargs):
        for ln in lines:
            yield ln

    return _iter


@pytest.fixture
def mock_storage():
    """Create a mock storage instance."""
    storage = AsyncMock(spec=BaseStorage)
    # finalize_job_output_data streams the merged output via
    # readline_iter to sum per-record usage; tests that don't care
    # about usage just need an empty stream. AsyncMock can't return
    # an async generator directly, so wire a side_effect callable.
    storage.readline_iter.side_effect = _readline_iter_from_lines([])
    return storage


def _structured_log_events(caplog) -> list[dict]:
    return [json.loads(record.getMessage()) for record in caplog.records]


def _deleted_keys(mock) -> list[str]:
    """Every marker key finalize deleted, however many calls it took.

    ``delete_metadata_many`` takes the whole batch, so the old per-key call
    count is now a length -- the same number, read off the keys themselves.
    """
    return [key for call in mock.call_args_list for key in call.args[0]]


@pytest.mark.asyncio
async def test_write_job_output_data_exposes_missing_output_file_ids(mock_storage):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(
        job_id="job-missing-output-storage",
        temp_output_file_id="",
    )

    with pytest.raises(
        RuntimeError,
        match=(
            "Batch output files are not prepared for job "
            "job-missing-output-storage: missing temp_output_file_id"
        ),
    ):
        await adapter.write_job_output_data(job, 0, {})


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "failure_stage",
    ["output_storage_upload", "completion_metastore_write"],
)
async def test_write_job_output_data_logs_persistence_failure(
    mock_storage, caplog, failure_stage
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(job_id="job-persistence-timeout")
    mock_storage.get_type.return_value = StorageType.TOS
    mock_storage.upload_part.return_value = "etag-0"
    if failure_stage == "output_storage_upload":
        mock_storage.upload_part.side_effect = TimeoutError()
    caplog.set_level(logging.ERROR, logger="aibrix.batch.storage.adapter")

    with (
        patch(
            "aibrix.batch.storage.adapter.get_metastore_type",
            return_value=StorageType.REDIS,
        ),
        patch(
            "aibrix.batch.storage.adapter.unlock_request",
            AsyncMock(
                side_effect=(
                    TimeoutError()
                    if failure_stage == "completion_metastore_write"
                    else None
                )
            ),
        ),
        pytest.raises(TimeoutError),
    ):
        await adapter.write_job_output_data(
            job,
            0,
            {"custom_id": "request-0", "response": {"status_code": 200}},
        )

    failure_event = next(
        event
        for event in _structured_log_events(caplog)
        if event.get("event") == "Failed to persist batch request result"
    )
    assert failure_event["job_id"] == "job-persistence-timeout"
    assert failure_event["stage"] == failure_stage
    assert failure_event["exception_repr"] == "TimeoutError()"


@pytest.mark.asyncio
async def test_read_job_next_input_data_keeps_locking_behavior(
    mock_storage, monkeypatch
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=2)
    job.spec.aibrix = AibrixMetadata(client=ClientConfig(request_timeout_seconds=45))
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        [
            '{"custom_id":"a","body":{"i":0}}',
            '{"custom_id":"b","body":{"i":1}}',
        ]
    )

    # read_job_next_input_data probes is_request_locking_supported() once up
    # front; force it True here so we exercise the per-request locking path and
    # confirm the probe optimization doesn't skip lock_request when locking is
    # available. (The probe reads the process metastore, which isn't initialized
    # in unit tests, so it must be patched.)
    with (
        patch(
            "aibrix.batch.storage.adapter.is_request_locking_supported",
            return_value=True,
        ),
        patch(
            "aibrix.batch.storage.adapter.lock_request",
            AsyncMock(return_value=True),
        ) as mock_lock,
    ):
        requests = [
            item async for item in adapter.read_job_next_input_data(job, start_index=0)
        ]

    assert [request["_request_index"] for request in requests] == [0, 1]
    assert mock_lock.await_count == 2
    assert mock_lock.await_args_list[0].kwargs["expiration_seconds"] == 45
    assert mock_lock.await_args_list[1].kwargs["expiration_seconds"] == 45


@pytest.mark.asyncio
async def test_write_job_output_data_returns_breakdown_timing(mock_storage):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(job_id="job-output-breakdown")

    mock_storage.get_type.return_value = StorageType.TOS
    mock_storage.upload_part.return_value = "etag-0"

    with patch(
        "aibrix.batch.storage.adapter.unlock_request",
        AsyncMock(return_value=True),
    ):
        timing = await adapter.write_job_output_data(
            job,
            0,
            {"custom_id": "request-0", "response": {"status_code": 200}},
        )

    assert timing.storage_persistence_seconds >= 0
    assert timing.metastore_operation_seconds >= 0


@pytest.mark.asyncio
@pytest.mark.parametrize("mode", ["staged", "native", "local"])
@pytest.mark.parametrize("slow", ["check", "upload", "marker"])
async def test_output_write_timing_isolates_operations(
    tmp_path, monkeypatch, mode, slow
):
    storage = create_storage(StorageType.LOCAL, base_path=str(tmp_path))
    adapter = BatchStorageAdapter(storage)
    job = create_test_batch_job()
    now = 0.0
    calls = []

    def operation(name, result):
        async def run(*args, **kwargs):
            nonlocal now
            calls.append(name)
            if slow == name:
                now += 0.125
            return result

        return run

    monkeypatch.setattr(adapter_module.envs, "BATCH_DISPATCH_TELEMETRY_ENABLED", True)
    monkeypatch.setattr(time, "perf_counter", lambda: now)
    monkeypatch.setattr(
        storage, "is_native_multipart_supported", lambda: mode != "local"
    )
    monkeypatch.setattr(storage, "object_exists", operation("check", mode == "staged"))
    method = "_native_upload_part" if mode == "native" else "put_object"
    monkeypatch.setattr(storage, method, operation("upload", "etag"))
    monkeypatch.setattr(adapter_module, "unlock_request", operation("marker", True))

    timing = await adapter.write_job_output_data(job, 0, {"custom_id": "r0"})

    assert calls == (["check"] if mode != "local" else []) + ["upload", "marker"]
    check = 0.125 if slow == "check" and mode != "local" else 0.0
    upload = 0.125 if slow == "upload" else 0.0
    assert timing.multipart_mode_check_seconds == (None if mode == "local" else check)
    assert timing.part_upload_seconds == upload
    assert timing.storage_persistence_seconds == check + upload
    assert timing.metastore_operation_seconds == (0.125 if slow == "marker" else 0.0)


@pytest.mark.asyncio
async def test_output_write_timing_disabled_keeps_upload_contract(
    tmp_path, monkeypatch
):
    storage = create_storage(StorageType.LOCAL, base_path=str(tmp_path))
    adapter = BatchStorageAdapter(storage)
    job = create_test_batch_job()
    marker = AsyncMock(return_value=True)
    monkeypatch.setattr(adapter_module.envs, "BATCH_DISPATCH_TELEMETRY_ENABLED", False)
    monkeypatch.setattr(adapter_module, "unlock_request", marker)
    timing = await adapter.write_job_output_data(job, 0, {"custom_id": "r0"})
    assert timing.multipart_mode_check_seconds is None
    assert timing.part_upload_seconds is None
    assert marker.await_count == 1


class _FakeRequestLocks:
    """Lock state keyed by request index, behind adapter lock keys."""

    def __init__(
        self,
        adapter,
        job,
        *,
        done=(),
        held=(),
        errors=(),
        delay_s=0.0,
        done_errors=(),
        done_delay_s=0.0,
    ):
        self._index_by_key = {
            adapter._get_request_meta_output_key(job, i): i for i in range(128)
        }
        self.done = set(done)
        self.held = set(held) | self.done
        self.errors = set(errors)
        self.delay_s = delay_s
        self.done_errors = set(done_errors)
        self.done_delay_s = done_delay_s
        self.done_in_flight = 0
        self.max_done_in_flight = 0
        self.lock_calls: list[int] = []
        self.done_calls: list[int] = []
        self.in_flight = 0
        self.max_in_flight = 0

    async def lock_request(self, key, expiration_seconds):
        del expiration_seconds
        index = self._index_by_key[key]
        self.lock_calls.append(index)
        self.in_flight += 1
        self.max_in_flight = max(self.max_in_flight, self.in_flight)
        try:
            if self.delay_s:
                await asyncio.sleep(self.delay_s)
            if index in self.errors:
                raise RuntimeError("lock backend down")
            if index in self.held:
                return False
            self.held.add(index)
            return True
        finally:
            self.in_flight -= 1

    async def is_request_done(self, key):
        index = self._index_by_key[key]
        self.done_calls.append(index)
        self.done_in_flight += 1
        self.max_done_in_flight = max(self.max_done_in_flight, self.done_in_flight)
        try:
            if self.done_delay_s:
                await asyncio.sleep(self.done_delay_s)
            if index in self.done_errors:
                raise RuntimeError("metastore read failed")
            return index in self.done
        finally:
            self.done_in_flight -= 1


async def _read_with_fake_locks(adapter, job, locks, start_index, prefetch):
    with (
        patch.object(adapter_module.envs, "BATCH_INPUT_LOCK_PREFETCH", prefetch),
        patch(
            "aibrix.batch.storage.adapter.is_request_locking_supported",
            return_value=True,
        ),
        patch("aibrix.batch.storage.adapter.lock_request", locks.lock_request),
        patch("aibrix.batch.storage.adapter.is_request_done", locks.is_request_done),
    ):
        return [
            item
            async for item in adapter.read_job_next_input_data(
                job, start_index=start_index
            )
        ]


@pytest.mark.asyncio
@pytest.mark.parametrize("prefetch", [0, 1, 2, 3, 32])
async def test_read_job_next_input_data_prefetch_keeps_per_line_semantics(
    mock_storage, prefetch
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=7)
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        [
            '{"custom_id":"r0"}',
            "",
            '{"custom_id":"r1"}',
            '{"custom_id":"r2"}',
            "  ",
            '{"custom_id":"r3"}',
            '{"custom_id":"r4"}',
            "",
            '{"custom_id":"r5"}',
            '{"custom_id":"r6"}',
        ]
    )
    # r1 and r5 are done, r2 is held by another worker, locking r3 errors.
    locks = _FakeRequestLocks(adapter, job, done={1, 5}, held={2}, errors={3})

    requests = await _read_with_fake_locks(
        adapter, job, locks, start_index=1, prefetch=prefetch
    )

    assert [(r["_request_index"], r["custom_id"], r["_done"]) for r in requests] == [
        (3, "r3", 1),
        (4, "r4", 1),
        (6, "r6", 2),
    ]
    assert sorted(locks.lock_calls) == [1, 2, 3, 4, 5, 6]
    assert locks.done_calls == [1, 2, 5]
    if prefetch <= 1:
        assert locks.max_in_flight == 1
        assert locks.lock_calls == [1, 2, 3, 4, 5, 6]


@pytest.mark.asyncio
async def test_read_job_next_input_data_prefetch_overlaps_lock_round_trips(
    mock_storage,
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=64)
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        [json.dumps({"custom_id": f"r{i}"}) for i in range(64)]
    )
    locks = _FakeRequestLocks(adapter, job, delay_s=0.05)

    started = time.monotonic()
    requests = await _read_with_fake_locks(
        adapter, job, locks, start_index=0, prefetch=32
    )
    elapsed = time.monotonic() - started

    assert [r["_request_index"] for r in requests] == list(range(64))
    assert elapsed < 1.0  # Serial locking takes 64 x 50 ms = 3.2 s.
    assert locks.max_in_flight == 32


@pytest.mark.asyncio
async def test_read_job_next_input_data_prefetch_checks_done_requests_concurrently(
    mock_storage,
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=64)
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        [json.dumps({"custom_id": f"r{i}"}) for i in range(64)]
    )
    # A takeover-like range: every request but the last is already done.
    locks = _FakeRequestLocks(adapter, job, done=set(range(63)), done_delay_s=0.05)

    started = time.monotonic()
    requests = await _read_with_fake_locks(
        adapter, job, locks, start_index=0, prefetch=32
    )
    elapsed = time.monotonic() - started

    assert [(r["_request_index"], r["_done"]) for r in requests] == [(63, 63)]
    assert locks.done_calls == list(range(63))
    assert elapsed < 1.0  # Serial checks take 63 x 50 ms = 3.15 s.
    assert locks.max_done_in_flight == 32


@pytest.mark.asyncio
@pytest.mark.parametrize("prefetch", [1, 32])
async def test_read_job_next_input_data_done_check_error_keeps_line_order(
    mock_storage, prefetch
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=6)
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        [json.dumps({"custom_id": f"r{i}"}) for i in range(6)]
    )
    # r1 is done, r3 is held and checking it fails; r4 and r5 are free.
    locks = _FakeRequestLocks(adapter, job, done={1}, held={3}, done_errors={3})
    yielded = []

    with pytest.raises(RuntimeError, match="metastore read failed"):
        with (
            patch.object(adapter_module.envs, "BATCH_INPUT_LOCK_PREFETCH", prefetch),
            patch(
                "aibrix.batch.storage.adapter.is_request_locking_supported",
                return_value=True,
            ),
            patch("aibrix.batch.storage.adapter.lock_request", locks.lock_request),
            patch(
                "aibrix.batch.storage.adapter.is_request_done", locks.is_request_done
            ),
        ):
            async for item in adapter.read_job_next_input_data(job, start_index=0):
                yielded.append((item["_request_index"], item["_done"]))

    # Same as the serial path: requests before the failed line are yielded,
    # requests after it are not.
    assert yielded == [(0, 0), (2, 1)]


@pytest.mark.asyncio
@pytest.mark.parametrize("reader", ["local", "range"])
async def test_read_job_next_input_data_resumes_after_blank_line(
    tmp_path, monkeypatch, reader
):
    # Request indices skip blank lines, so a resume must not count them.
    storage = create_storage(StorageType.LOCAL, base_path=str(tmp_path))
    if reader == "range":
        # S3, TOS and Redis read lines through BaseStorage's range reader.
        # Small chunks split lines across range reads.
        monkeypatch.setattr(type(storage), "readline_iter", BaseStorage.readline_iter)
        monkeypatch.setattr(storage.config, "range_chunksize", 8)
    lines = [
        '{"custom_id":"a"}',
        "",
        '{"custom_id":"b"}',
        "  ",
        '{"custom_id":"c"}',
        "",
        '{"custom_id":"d"}',
    ]
    await storage.put_object(
        "test-input-file", "\n".join(lines) + "\n", "application/jsonl"
    )
    adapter = BatchStorageAdapter(storage)
    job = create_test_batch_job(total=4)

    with patch(
        "aibrix.batch.storage.adapter.is_request_locking_supported",
        return_value=False,
    ):
        requests = [
            item async for item in adapter.read_job_next_input_data(job, start_index=2)
        ]

    assert [(r["_request_index"], r["custom_id"]) for r in requests] == [
        (2, "c"),
        (3, "d"),
    ]


@pytest.mark.asyncio
async def test_read_job_next_input_data_profiles_json_line_decode(
    mock_storage, monkeypatch
):
    adapter = BatchStorageAdapter(mock_storage)
    job = create_test_batch_job(total=1)
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(
        ['{"custom_id":"a","body":{"i":0}}']
    )
    profiler = JsonProfiler(
        purpose="test-batch-json-storage",
        telemetry_enabled=True,
        telemetry_interval_seconds=0,
    )
    monkeypatch.setattr("aibrix.batch.storage.adapter.JSON_PROFILER", profiler)

    with (
        patch(
            "aibrix.batch.storage.adapter.is_request_locking_supported",
            return_value=False,
        ),
    ):
        requests = [
            item async for item in adapter.read_job_next_input_data(job, start_index=0)
        ]

    assert requests[0]["custom_id"] == "a"
    snapshot = profiler.snapshot(reset_window=False)
    assert snapshot.started == 1
    assert snapshot.failed == 0
    assert snapshot.operations[0].operation == "batch.input.json_loads"


@pytest.mark.asyncio
async def test_finalize_job_output_data_emits_stage_metrics(mock_storage, monkeypatch):
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-stage-metrics")
    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
    ]
    timers = []
    gauges = []

    monkeypatch.setattr(adapter_module.envs, "BATCH_FINALIZE_TELEMETRY_ENABLED", True)
    monkeypatch.setattr(
        adapter_module,
        "Emitter",
        SimpleNamespace(
            timer=lambda name, value, *tags: timers.append((name, value, tags)),
            gauge=lambda name, value, *tags: gauges.append((name, value, tags)),
        ),
        raising=False,
    )

    with (
        patch(
            "aibrix.batch.storage.adapter.list_metastore_keys",
            new_callable=AsyncMock,
        ) as mock_list_keys,
        patch(
            "aibrix.batch.storage.adapter.get_metadata",
            new_callable=AsyncMock,
        ) as mock_get_metadata,
        patch(
            "aibrix.batch.storage.adapter.delete_metadata_many",
            new_callable=AsyncMock,
        ),
    ):
        mock_list_keys.return_value = (expected_keys, None)
        mock_get_metadata.side_effect = [
            ("output:etag0", True),
            ("error:etag1", True),
        ]
        mock_storage.complete_multipart_upload.return_value = None

        finalized_job = await adapter.finalize_job_output_data(batch_job)

    assert finalized_job is batch_job
    assert any(
        name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION
        for name, _, _ in timers
    )
    assert any(
        name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_TOTAL_DURATION
        for name, _, _ in timers
    )
    assert any(
        any(tag.name == "job_id" and tag.value == batch_job.job_id for tag in tags)
        for name, _, tags in timers
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_TOTAL_DURATION
    )
    assert any(
        any(tag.name == "stage" and tag.value == "assemble_parts" for tag in tags)
        for name, _, tags in timers
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION
    )
    assert any(
        any(tag.name == "log_map" and tag.value == "stage_duration_ms" for tag in tags)
        for name, _, tags in timers
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION
    )
    assert any(
        any(tag.name == "stage" and tag.value == "total" for tag in tags)
        for name, _, tags in timers
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION
    )
    assert any(
        name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS
        for name, _, _ in gauges
    )
    assert any(
        any(tag.name == "log_nested_map" and tag.value == "stage_items" for tag in tags)
        for name, _, tags in gauges
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS
    )
    assert any(
        any(
            tag.name == "log_nested_map" and tag.value == "stage_fields" for tag in tags
        )
        for name, _, tags in gauges
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_FIELD
    )
    summary_gauges = [
        tags
        for name, _, tags in gauges
        if name == metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_SUMMARY
    ]
    assert len(summary_gauges) == 1
    assert any(tag.name == "flush" and tag.value == "true" for tag in summary_gauges[0])
    assert any(
        tag.name == "event" and tag.value == "Batch finalize telemetry summary"
        for tag in summary_gauges[0]
    )


def test_finalize_telemetry_env_gate_suppresses_emits(mock_storage, monkeypatch):
    adapter = BatchStorageAdapter(mock_storage)
    timers = []
    gauges = []

    monkeypatch.setattr(adapter_module.envs, "BATCH_FINALIZE_TELEMETRY_ENABLED", False)
    monkeypatch.setattr(
        adapter_module,
        "Emitter",
        SimpleNamespace(
            timer=lambda name, value, *tags: timers.append((name, value, tags)),
            gauge=lambda name, value, *tags: gauges.append((name, value, tags)),
        ),
        raising=False,
    )

    adapter._emit_finalize_stage_duration(
        "job-finalize-disabled",
        "list_metastore_keys",
        time.perf_counter(),
        keys=1,
    )
    adapter._emit_finalize_stage_items(
        "job-finalize-disabled",
        "read_completed_parts",
        "requests",
        1,
    )
    adapter._emit_finalize_job_total_duration(
        "job-finalize-disabled",
        time.perf_counter(),
        failed_finalize=False,
    )

    assert timers == []
    assert gauges == []


@pytest.mark.asyncio
async def test_finalize_job_output_data_corrects_counts_from_metastore(mock_storage):
    """Test that finalize_job_output_data correctly calculates counts from metastore keys."""
    adapter = BatchStorageAdapter(mock_storage)

    # Create job with incorrect initial counts. ``total`` left at 0 to
    # exercise the legacy "infer total from metastore" path; if total is
    # already set at job creation it is preserved through finalize.
    batch_job = create_test_batch_job(
        job_id="job-123",
        launched=10,  # Wrong - should be corrected to 3 based on metastore
        completed=5,  # Wrong - should be corrected to 2 based on metadata
        failed=2,  # Wrong - should be corrected to 1 based on metadata
        total=0,  # Unset - inferred to 5 based on max index (4) + 1
    )

    # Mock metastore keys for indices 0, 2, 4 (non-consecutive to test max calculation)
    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/2",
        f"batch:{batch_job.job_id}:done/4",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                # Setup mocks
                mock_list_keys.return_value = (expected_keys, None)

                # Mock metadata responses: idx 0 and 2 are outputs, idx 4 is error
                mock_get_metadata.side_effect = [
                    ("output:etag123", True),  # idx 0: success
                    ("output:etag456", True),  # idx 2: success
                    ("error:etag789", True),  # idx 4: error
                ]

                # Mock storage operations
                mock_storage.complete_multipart_upload.return_value = None

                # Call the method
                await adapter.finalize_job_output_data(batch_job)

                # Verify list_metastore_keys was called with correct prefix
                mock_list_keys.assert_called_once_with(
                    f"batch:{batch_job.job_id}:done/",
                    delimiter="/",
                    limit=1000,
                    continuation_token=None,
                )

                # Verify get_metadata was called for each found index
                assert mock_get_metadata.call_count == 3

                # Verify job request counts were updated correctly
                assert batch_job.status.request_counts.total == 5  # max index (4) + 1
                assert (
                    batch_job.status.request_counts.launched == 3
                )  # number of keys found
                assert (
                    batch_job.status.request_counts.completed == 2
                )  # 2 outputs (idx 0, 2)
                assert batch_job.status.request_counts.failed == 1  # 1 error (idx 4)

                # Verify storage complete_multipart_upload was called correctly
                assert mock_storage.complete_multipart_upload.call_count == 2

                # Check output parts
                output_call = mock_storage.complete_multipart_upload.call_args_list[0]
                output_parts = output_call[0][2]  # third argument is the parts list
                expected_output_parts = [
                    {"etag": "etag123", "part_number": 0},
                    {"etag": "etag456", "part_number": 2},
                ]
                assert output_parts == expected_output_parts

                # Check error parts
                error_call = mock_storage.complete_multipart_upload.call_args_list[1]
                error_parts = error_call[0][2]  # third argument is the parts list
                expected_error_parts = [{"etag": "etag789", "part_number": 4}]
                assert error_parts == expected_error_parts

                # Verify cleanup - metadata should be deleted for all valid keys
                assert len(_deleted_keys(mock_delete_many)) == 3


@pytest.mark.asyncio
async def test_finalize_job_output_data_handles_missing_metadata(mock_storage):
    """Test handling when some keys exist in list but metadata is missing."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-456")

    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
        f"batch:{batch_job.job_id}:done/2",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                mock_list_keys.return_value = (expected_keys, None)

                # Mock metadata: idx 0 exists, idx 1 missing, idx 2 exists
                mock_get_metadata.side_effect = [
                    ("output:etag123", True),  # idx 0: exists
                    ("", False),  # idx 1: missing metadata
                    ("error:etag789", True),  # idx 2: exists
                ]

                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # Should calculate based on all keys found, but only process existing metadata
                assert batch_job.status.request_counts.total == 3  # max index (2) + 1
                assert (
                    batch_job.status.request_counts.launched == 3
                )  # all keys found in list
                assert (
                    batch_job.status.request_counts.completed == 1
                )  # only idx 0 had output
                assert (
                    batch_job.status.request_counts.failed == 1
                )  # only idx 2 had error

                # Should delete metadata for all listed keys, including idx 1
                assert len(_deleted_keys(mock_delete_many)) == 3


@pytest.mark.asyncio
async def test_finalize_job_output_data_deletes_pending_markers(mock_storage):
    """A marker still holding the lock is left out of the output but deleted."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-pending", total=2)

    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                mock_list_keys.return_value = (expected_keys, None)
                mock_get_metadata.side_effect = [
                    ("output:etag0", True),  # idx 0: done
                    ("processing", True),  # idx 1: still locked
                ]
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                assert batch_job.status.request_counts.completed == 1
                assert len(_deleted_keys(mock_delete_many)) == 2


@pytest.mark.asyncio
async def test_finalize_job_output_data_handles_empty_metastore(mock_storage):
    """Test handling when no keys are found in metastore."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(
        job_id="job-789", launched=5, total=0
    )  # Initial wrong counts (total=0 to exercise inference path)

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                # No keys found in metastore
                mock_list_keys.return_value = ([], None)

                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # Verify counts are corrected to zero
                assert batch_job.status.request_counts.total == 0
                assert batch_job.status.request_counts.launched == 0
                assert batch_job.status.request_counts.completed == 0
                assert batch_job.status.request_counts.failed == 0

                # get_metadata should not be called
                mock_get_metadata.assert_not_called()

                # delete_metadata should not be called
                mock_delete_many.assert_not_called()

                # Storage operations should still be called with empty lists
                assert mock_storage.complete_multipart_upload.call_count == 2


@pytest.mark.asyncio
async def test_finalize_job_output_data_handles_paginated_key_batches(mock_storage):
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-paginated")

    page_one = [
        f"batch:{batch_job.job_id}:done/10",
        f"batch:{batch_job.job_id}:done/2",
    ]
    page_two = [
        f"batch:{batch_job.job_id}:done/5",
        f"batch:{batch_job.job_id}:done/11",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                mock_list_keys.side_effect = [
                    (page_one, "page-2"),
                    (page_two, None),
                ]
                mock_get_metadata.side_effect = [
                    ("output:etag2", True),
                    ("error:etag10", True),
                    ("output:etag5", True),
                    ("output:etag11", True),
                ]
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                assert len(mock_list_keys.await_args_list) == 2
                assert mock_list_keys.await_args_list[0].args == (
                    f"batch:{batch_job.job_id}:done/",
                )
                assert mock_list_keys.await_args_list[1].args == (
                    f"batch:{batch_job.job_id}:done/",
                )
                assert mock_list_keys.await_args_list[0].kwargs == {
                    "delimiter": "/",
                    "limit": 1000,
                    "continuation_token": None,
                }
                assert mock_list_keys.await_args_list[1].kwargs == {
                    "delimiter": "/",
                    "limit": 1000,
                    "continuation_token": "page-2",
                }

                assert batch_job.status.request_counts.total == 12
                assert batch_job.status.request_counts.launched == 4
                assert batch_job.status.request_counts.completed == 3
                assert batch_job.status.request_counts.failed == 1

                output_call = mock_storage.complete_multipart_upload.call_args_list[0]
                output_parts = sorted(
                    output_call[0][2], key=lambda part: part["part_number"]
                )
                assert output_parts == [
                    {"etag": "etag2", "part_number": 2},
                    {"etag": "etag5", "part_number": 5},
                    {"etag": "etag11", "part_number": 11},
                ]

                error_call = mock_storage.complete_multipart_upload.call_args_list[1]
                error_parts = error_call[0][2]
                assert error_parts == [{"etag": "etag10", "part_number": 10}]
                assert len(_deleted_keys(mock_delete_many)) == 4


class _RangeRecordingRedis(FakeRedisClient):
    """Fake Redis that records which sorted sets were read by range."""

    def __init__(self) -> None:
        super().__init__()
        self.ranged_keys: list[str] = []

    async def zrange(self, key, *args, **kwargs):
        self.ranged_keys.append(key)
        return await super().zrange(key, *args, **kwargs)

    async def zrevrange(self, key, *args, **kwargs):
        self.ranged_keys.append(key)
        return await super().zrevrange(key, *args, **kwargs)


@pytest.mark.asyncio
async def test_finalize_job_output_data_lists_redis_markers_from_job_index(
    mock_storage, monkeypatch
):
    """Finalize must find a job's markers through that job's index, not by
    reading timestamps:all, which holds every key in the metastore."""
    fake_redis = _RangeRecordingRedis()
    metastore = RedisStorage()

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(metastore, "_get_redis", fake_get_redis)
    monkeypatch.setattr(batch_metastore, "p_metastore", metastore)

    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-redis", total=2)
    other_job = create_test_batch_job(job_id="job-other")
    for job, index, is_error in [
        (batch_job, 0, False),
        (batch_job, 1, True),
        (other_job, 0, False),
    ]:
        await batch_metastore.set_metadata(
            adapter._get_request_meta_output_key(job, index),
            adapter._get_request_meta_output_val(is_error, f"etag-{index}"),
        )
    fake_redis.ranged_keys.clear()
    mock_storage.complete_multipart_upload.return_value = None

    await adapter.finalize_job_output_data(batch_job)

    assert "timestamps:all" not in fake_redis.ranged_keys
    assert "timestamps:batch:job-redis:done" in fake_redis.ranged_keys
    assert batch_job.status.request_counts.completed == 1
    assert batch_job.status.request_counts.failed == 1
    # Finalize consumes this job's markers and leaves the other job's alone.
    assert "batch:job-redis:done/0" not in fake_redis.objects
    assert "batch:job-redis:done/1" not in fake_redis.objects
    assert "batch:job-other:done/0" in fake_redis.objects


@pytest.mark.asyncio
async def test_finalize_job_output_data_handles_invalid_key_formats(mock_storage):
    """Test handling of invalid key formats in metastore."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-invalid")

    keys_with_invalid = [
        f"batch:{batch_job.job_id}:done/0",  # valid
        f"batch:{batch_job.job_id}:done/abc",  # invalid - non-numeric
        f"batch:{batch_job.job_id}:done/2",  # valid
        f"batch:{batch_job.job_id}:done/",  # invalid - empty index
        "batch:other-job:done/1",  # invalid - different job prefix
        "other:format:key/3",  # invalid - completely different format
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                mock_list_keys.return_value = (keys_with_invalid, None)

                # Only valid keys should get metadata calls
                mock_get_metadata.side_effect = [
                    ("output:etag123", True),  # idx 0
                    ("output:etag456", True),  # idx 2
                ]

                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # Should only process valid indices (0, 2)
                assert (
                    batch_job.status.request_counts.total == 3
                )  # max valid index (2) + 1
                assert batch_job.status.request_counts.launched == 2  # valid keys found
                assert (
                    batch_job.status.request_counts.completed == 2
                )  # both were outputs
                assert batch_job.status.request_counts.failed == 0

                # Should only call metadata operations for valid keys
                assert mock_get_metadata.call_count == 2
                assert len(_deleted_keys(mock_delete_many)) == 2


@pytest.mark.asyncio
async def test_finalize_job_output_data_no_update_when_counts_match(mock_storage):
    """Test that job counts are not updated when they already match metastore data."""
    adapter = BatchStorageAdapter(mock_storage)

    # Create job with correct initial counts
    batch_job = create_test_batch_job(
        job_id="job-correct",
        launched=2,  # Correct
        completed=1,  # Correct
        failed=1,  # Correct
        total=2,  # Correct (max index 1 + 1)
    )

    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                mock_list_keys.return_value = (expected_keys, None)
                mock_get_metadata.side_effect = [
                    ("output:etag123", True),  # idx 0: success
                    ("error:etag456", True),  # idx 1: error
                ]
                mock_storage.complete_multipart_upload.return_value = None

                # Store initial counts to verify they don't change
                initial_counts = {
                    "total": batch_job.status.request_counts.total,
                    "launched": batch_job.status.request_counts.launched,
                    "completed": batch_job.status.request_counts.completed,
                    "failed": batch_job.status.request_counts.failed,
                }

                await adapter.finalize_job_output_data(batch_job)

                # Verify counts remain the same (since they were already correct)
                assert batch_job.status.request_counts.total == initial_counts["total"]
                assert (
                    batch_job.status.request_counts.launched
                    == initial_counts["launched"]
                )
                assert (
                    batch_job.status.request_counts.completed
                    == initial_counts["completed"]
                )
                assert (
                    batch_job.status.request_counts.failed == initial_counts["failed"]
                )


@pytest.mark.asyncio
async def test_finalize_job_output_data_sequential_indices_calculation(mock_storage):
    """Test proper calculation when indices are sequential starting from 0."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-sequential")

    # Sequential indices 0,1,2,3,4
    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
        f"batch:{batch_job.job_id}:done/2",
        f"batch:{batch_job.job_id}:done/3",
        f"batch:{batch_job.job_id}:done/4",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                mock_list_keys.return_value = (expected_keys, None)
                mock_get_metadata.side_effect = [
                    ("output:etag0", True),
                    ("output:etag1", True),
                    ("error:etag2", True),
                    ("output:etag3", True),
                    ("error:etag4", True),
                ]
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # For sequential indices 0-4, total should be 5 (max index 4 + 1)
                assert batch_job.status.request_counts.total == 5
                assert batch_job.status.request_counts.launched == 5  # All 5 keys found
                assert (
                    batch_job.status.request_counts.completed == 3
                )  # indices 0,1,3 are outputs
                assert (
                    batch_job.status.request_counts.failed == 2
                )  # indices 2,4 are errors


@pytest.mark.asyncio
async def test_finalize_job_output_data_single_request(mock_storage):
    """Test edge case with single request (index 0 only)."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(
        job_id="job-single", launched=10, total=0
    )  # Wrong initial counts (total=0 to exercise inference path)

    expected_keys = [f"batch:{batch_job.job_id}:done/0"]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                mock_list_keys.return_value = (expected_keys, None)
                mock_get_metadata.side_effect = [("output:etag0", True)]
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # For single request at index 0, total should be 1
                assert batch_job.status.request_counts.total == 1
                assert batch_job.status.request_counts.launched == 1
                assert batch_job.status.request_counts.completed == 1
                assert batch_job.status.request_counts.failed == 0


@pytest.mark.asyncio
async def test_finalize_job_output_data_preserves_part_numbers(mock_storage):
    """Test that part numbers in multipart upload correspond to original indices."""
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-parts")

    # Non-sequential indices to test part number preservation
    expected_keys = [
        f"batch:{batch_job.job_id}:done/5",  # Large index
        f"batch:{batch_job.job_id}:done/10",  # Even larger index
        f"batch:{batch_job.job_id}:done/15",  # Largest index
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                mock_list_keys.return_value = (expected_keys, None)
                mock_get_metadata.side_effect = [
                    ("output:etag5", True),  # idx 5
                    ("output:etag10", True),  # idx 10
                    ("error:etag15", True),  # idx 15
                ]
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

                # Verify part numbers match original indices
                output_call = mock_storage.complete_multipart_upload.call_args_list[0]
                output_parts = output_call[0][2]
                expected_output_parts = [
                    {"etag": "etag5", "part_number": 5},
                    {"etag": "etag10", "part_number": 10},
                ]
                assert output_parts == expected_output_parts

                error_call = mock_storage.complete_multipart_upload.call_args_list[1]
                error_parts = error_call[0][2]
                expected_error_parts = [{"etag": "etag15", "part_number": 15}]
                assert error_parts == expected_error_parts

                # Total should be max index + 1
                assert batch_job.status.request_counts.total == 16  # 15 + 1


@pytest.mark.asyncio
async def test_finalize_job_output_data_reroutes_unreadable_output_parts(
    mock_storage,
):
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-reroute")
    batch_job.status.usage = BatchUsage()

    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
    ]

    output_usage = BatchUsage(input_tokens=3, output_tokens=4, total_tokens=7)
    error_usage = BatchUsage(input_tokens=1, output_tokens=2, total_tokens=3)

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ) as mock_delete_many:
                with patch.object(
                    adapter,
                    "_sum_usage_from_output",
                    new=AsyncMock(side_effect=[output_usage, error_usage]),
                ):
                    mock_list_keys.return_value = (expected_keys, None)
                    mock_get_metadata.side_effect = [
                        (
                            '{"result":"output","etag":"etag0","custom_id":"request-0"}',
                            True,
                        ),
                        (
                            '{"result":"output","etag":"etag1","custom_id":"request-1"}',
                            True,
                        ),
                    ]
                    mock_storage.complete_multipart_upload.side_effect = [
                        [{"etag": "etag1", "part_number": 1}],
                        [],
                    ]
                    mock_storage.abort_multipart_upload.return_value = None

                    await adapter.finalize_job_output_data(batch_job)

    assert batch_job.status.request_counts.total == 2
    assert batch_job.status.request_counts.launched == 2
    assert batch_job.status.request_counts.completed == 1
    assert batch_job.status.request_counts.failed == 1
    assert batch_job.status.usage.input_tokens == 4
    assert batch_job.status.usage.output_tokens == 6
    assert batch_job.status.usage.total_tokens == 10

    output_call = mock_storage.complete_multipart_upload.call_args_list[0]
    assert output_call.kwargs["tolerate_part_get_error"] is True

    error_call = mock_storage.complete_multipart_upload.call_args_list[1]
    local_part_provider = error_call.kwargs["local_part_provider"]
    synthesized_parts = error_call.args[2]
    assert [part["part_number"] for part in synthesized_parts] == [1]
    assert synthesized_parts[0]["custom_id"] == "request-1"
    assert (
        synthesized_parts[0][LOCAL_PART_PROVIDER_MARKER]
        == LOCAL_PART_PROVIDER_MARKER_VALUE
    )
    synth_payload = json.loads(
        (await local_part_provider(synthesized_parts[0])).decode("utf-8")
    )
    assert synth_payload["custom_id"] == "request-1"
    assert synth_payload["response"] is None
    assert synth_payload["error"]["code"] == "internal_error"
    mock_storage.abort_multipart_upload.assert_awaited_once_with(
        batch_job.status.output_file_id,
        batch_job.status.temp_output_file_id,
    )
    assert len(_deleted_keys(mock_delete_many)) == 2


@pytest.mark.asyncio
async def test_finalize_job_output_data_merges_rerouted_parts_by_part_number(
    mock_storage,
):
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-reroute-merge")
    batch_job.status.usage = BatchUsage()

    expected_keys = [
        f"batch:{batch_job.job_id}:done/0",
        f"batch:{batch_job.job_id}:done/1",
        f"batch:{batch_job.job_id}:done/2",
    ]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                with patch.object(
                    adapter,
                    "_sum_usage_from_output",
                    new=AsyncMock(side_effect=[BatchUsage(), BatchUsage()]),
                ):
                    mock_list_keys.return_value = (expected_keys, None)
                    mock_get_metadata.side_effect = [
                        (
                            '{"result":"output","etag":"etag0","custom_id":"request-0"}',
                            True,
                        ),
                        (
                            '{"result":"error","etag":"etag1","custom_id":"request-1"}',
                            True,
                        ),
                        (
                            '{"result":"output","etag":"etag2","custom_id":"request-2"}',
                            True,
                        ),
                    ]
                    mock_storage.complete_multipart_upload.side_effect = [
                        [
                            {"etag": "etag2", "part_number": 2},
                            {"etag": "etag1-duplicate", "part_number": 1},
                        ],
                        [],
                    ]
                    mock_storage.abort_multipart_upload.return_value = None

                    await adapter.finalize_job_output_data(batch_job)

    assert batch_job.status.request_counts.total == 3
    assert batch_job.status.request_counts.launched == 3
    assert batch_job.status.request_counts.completed == 1
    assert batch_job.status.request_counts.failed == 2

    error_call = mock_storage.complete_multipart_upload.call_args_list[1]
    assert error_call.args[2][0] == {
        "etag": "etag1",
        "part_number": 1,
        "custom_id": "request-1",
    }
    synthesized_part = error_call.args[2][1]
    assert synthesized_part["part_number"] == 2
    assert synthesized_part["custom_id"] == "request-2"
    assert (
        synthesized_part[LOCAL_PART_PROVIDER_MARKER] == LOCAL_PART_PROVIDER_MARKER_VALUE
    )
    synth_payload = json.loads(
        (await error_call.kwargs["local_part_provider"](synthesized_part)).decode(
            "utf-8"
        )
    )
    assert synth_payload["custom_id"] == "request-2"
    assert synth_payload["error"]["code"] == "internal_error"


@pytest.mark.asyncio
async def test_finalize_job_output_data_synthesizes_unreadable_error_parts(
    mock_storage,
):
    adapter = BatchStorageAdapter(mock_storage)
    batch_job = create_test_batch_job(job_id="job-unreadable-error-part")
    batch_job.status.usage = BatchUsage()

    expected_keys = [f"batch:{batch_job.job_id}:done/0"]

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch(
            "aibrix.batch.storage.adapter.get_metadata", new_callable=AsyncMock
        ) as mock_get_metadata:
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many",
                new_callable=AsyncMock,
            ):
                with patch.object(
                    adapter,
                    "_sum_usage_from_output",
                    new=AsyncMock(side_effect=[BatchUsage(), BatchUsage()]),
                ):
                    mock_list_keys.return_value = (expected_keys, None)
                    mock_get_metadata.side_effect = [
                        (
                            '{"result":"error","etag":"etag0","custom_id":"request-0"}',
                            True,
                        ),
                    ]
                    mock_storage.complete_multipart_upload.side_effect = [
                        [],
                        [],
                    ]

                    await adapter.finalize_job_output_data(batch_job)

    assert batch_job.status.request_counts.total == 1
    assert batch_job.status.request_counts.launched == 1
    assert batch_job.status.request_counts.completed == 0
    assert batch_job.status.request_counts.failed == 1

    first_error_call = mock_storage.complete_multipart_upload.call_args_list[1]
    assert first_error_call.kwargs["tolerate_part_get_error"] is True
    assert len(mock_storage.complete_multipart_upload.call_args_list) == 2
    original_error_part = first_error_call.args[2][0]
    assert original_error_part == {
        "etag": "etag0",
        "part_number": 0,
        "custom_id": "request-0",
    }
    synth_payload = json.loads(
        (
            await first_error_call.kwargs["local_part_provider"](original_error_part)
        ).decode("utf-8")
    )
    assert synth_payload["custom_id"] == "request-0"
    assert synth_payload["response"] is None
    assert (
        synth_payload["error"]["message"]
        == "Failed to read failed request error part during batch finalization"
    )


@pytest.mark.asyncio
async def test_sum_usage_from_output_aggregates_per_line(mock_storage):
    """Per-line usage from the merged output JSONL is summed into
    BatchJob.status.usage. This is the only path that populates usage —
    workers don't propagate their accumulator to metadata."""
    adapter = BatchStorageAdapter(mock_storage)
    lines = [
        '{"custom_id":"a","response":{"body":{"usage":'
        '{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}}}',
        '{"custom_id":"b","response":{"body":{"usage":'
        '{"input_tokens":5,"output_tokens":11,"total_tokens":16}}}}',
        '{"custom_id":"c","response":{"body":{"usage":'
        '{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,'
        '"prompt_tokens_details":{"cached_tokens":4},'
        '"completion_tokens_details":{"reasoning_tokens":5}}}}}',
    ]
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(lines)

    usage = await adapter._sum_usage_from_output("any-output-id")

    assert usage.input_tokens == 3 + 5 + 1
    assert usage.output_tokens == 7 + 11 + 2
    assert usage.total_tokens == 10 + 16 + 3
    assert usage.input_tokens_details.cached_tokens == 4
    assert usage.output_tokens_details.reasoning_tokens == 5


@pytest.mark.asyncio
async def test_sum_usage_skips_malformed_and_missing_fields(mock_storage):
    adapter = BatchStorageAdapter(mock_storage)
    lines = [
        "not-json",
        '{"no":"usage"}',
        '{"custom_id":"a","response":{"body":{"usage":'
        '{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}}}',
        "",
        '{"custom_id":"b","response":{"body":{}}}',
        # response is a string instead of dict — must not raise
        '{"custom_id":"c","response":"oops"}',
    ]
    mock_storage.readline_iter.side_effect = _readline_iter_from_lines(lines)

    usage = await adapter._sum_usage_from_output("any-output-id")

    assert usage.input_tokens == 2
    assert usage.output_tokens == 3
    assert usage.total_tokens == 5


@pytest.mark.asyncio
async def test_sum_usage_returns_zero_when_output_missing(mock_storage):
    adapter = BatchStorageAdapter(mock_storage)
    mock_storage.readline_iter.side_effect = FileNotFoundError

    usage = await adapter._sum_usage_from_output("missing-id")

    assert usage.input_tokens == 0
    assert usage.output_tokens == 0
    assert usage.total_tokens == 0


@pytest.mark.asyncio
async def test_finalize_job_output_data_bounds_per_request_fanout(mock_storage):
    """Finalize's per-request metastore calls stay inside a fixed window.

    The number of requests comes from the workload, so without a bound the
    fan-out is one task per request -- the whole job at once on the loop and on
    the thread pool.
    """
    adapter = BatchStorageAdapter(mock_storage)
    request_count = METASTORE_FANOUT_CONCURRENCY * 3 + 7
    batch_job = create_test_batch_job(job_id="job-fanout", total=request_count)
    expected_keys = [
        f"batch:{batch_job.job_id}:done/{index}" for index in range(request_count)
    ]

    class _Window:
        def __init__(self) -> None:
            self.in_flight = 0
            self.peak = 0
            self.calls = 0

        async def __call__(self, key: str):
            self.calls += 1
            self.in_flight += 1
            self.peak = max(self.peak, self.in_flight)
            try:
                await asyncio.sleep(0)
                return (f"output:etag{key.rsplit('/', 1)[1]}", True)
            finally:
                self.in_flight -= 1

    reads = _Window()
    deleted: list[list[str]] = []

    async def record_deletes(keys: list[str]) -> None:
        deleted.append(list(keys))

    with patch(
        "aibrix.batch.storage.adapter.list_metastore_keys", new_callable=AsyncMock
    ) as mock_list_keys:
        with patch("aibrix.batch.storage.adapter.get_metadata", reads):
            with patch(
                "aibrix.batch.storage.adapter.delete_metadata_many", record_deletes
            ):
                mock_list_keys.return_value = (expected_keys, None)
                mock_storage.complete_multipart_upload.return_value = None

                await adapter.finalize_job_output_data(batch_job)

    # Every request is still read and every marker still deleted.
    assert reads.calls == request_count
    assert batch_job.status.request_counts.completed == request_count
    assert reads.peak == METASTORE_FANOUT_CONCURRENCY
    # Deletes are handed over whole, once: the fan-out is the backend's now.
    assert deleted == [expected_keys]
