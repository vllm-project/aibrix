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

import asyncio
from datetime import datetime, timezone
from typing import Optional
from unittest.mock import AsyncMock, Mock

import pytest

from aibrix.batch.batch_manager import BatchManager
from aibrix.batch.client import (
    CapacitySignal,
    DispatchEngine,
    InferenceError,
    InferenceErrorCode,
)
from aibrix.batch.job_driver import BaseJobDriver, ExternalRuntime
from aibrix.batch.job_entity import (
    AibrixMetadata,
    BatchJob,
    BatchJobError,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    BatchJobStatusCopy,
    Condition,
    ConditionStatus,
    ConditionType,
    ObjectMeta,
    RequestCountStats,
    TypeMeta,
)
from aibrix.batch.state import JobMetaInfo
from aibrix.batch.storage.adapter import BatchStorageAdapter, RequestPersistenceTiming
from aibrix.batch.worker import SingleJobRunner
from aibrix.context.infra import InfrastructureContext
from aibrix.metadata.core.metrics import Emitter, metrics_names


def _persistence_timing() -> RequestPersistenceTiming:
    return RequestPersistenceTiming()


def _make_job(total: int) -> BatchJob:
    return BatchJob(
        typeMeta=TypeMeta(apiVersion="v1", kind="BatchJob"),
        metadata=ObjectMeta(
            resourceVersion="1",
            creationTimestamp=datetime.now(),
            deletionTimestamp=None,
        ),
        spec=BatchJobSpec(
            input_file_id="input-1",
            endpoint="/v1/chat/completions",
            completion_window=86400,
        ),
        status=BatchJobStatus(
            jobID="job-1",
            state=BatchJobState.IN_PROGRESS,
            createdAt=datetime.now(),
            requestCounts=RequestCountStats(total=total),
        ),
    )


class _SlowChannel:
    def __init__(self, fail_indices: Optional[set[int]] = None):
        self._fail_indices = fail_indices or set()
        self.inflight = 0
        self.peak = 0

    @property
    def id(self):
        return "slow"

    async def send(self, request):
        self.inflight += 1
        self.peak = max(self.peak, self.inflight)
        await asyncio.sleep(0.01)
        self.inflight -= 1
        request_id = request.ref[0] if isinstance(request.ref, tuple) else request.ref
        if request_id in self._fail_indices:
            raise InferenceError(
                InferenceErrorCode.TRANSPORT_ERROR,
                "injected failure",
                retryable=False,
            )
        return {
            "echo": request.payload,
            "usage": {"prompt_tokens": 1, "completion_tokens": 2},
        }

    async def aclose(self):
        return None


class _Source:
    def __init__(self, channel, capacity: int):
        self._channel = channel
        self._capacity = capacity

    async def channels(self):
        return [self._channel]

    async def capacity(self):
        return CapacitySignal(count=self._capacity)

    async def wait_capacity_change(self, previous):
        await asyncio.Future()
        raise AssertionError("unreachable")

    async def aclose(self):
        await self._channel.aclose()


class _CapturingEngine:
    def __init__(self):
        self.run_kwargs = None

    async def run(self, requests, on_result, **kwargs):
        self.run_kwargs = kwargs
        async for request in requests:
            await on_result(request, {"usage": {"prompt_tokens": 1}}, None)

    async def capacity(self) -> CapacitySignal:
        """Expose the source's advertised concurrency capacity to callers that
        need to choose between serial and concurrent orchestration."""
        return CapacitySignal(count=2)


def _driver(
    job: BatchJob,
    *,
    capacity: int = 2,
    fail_indices: Optional[set[int]] = None,
):
    channel = _SlowChannel(fail_indices=fail_indices)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    driver._engine = DispatchEngine(_Source(channel, capacity), max_retries=0)
    return driver, channel


def test_retry_config_prefers_job_client_and_falls_back_to_env(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setenv("AIBRIX_BATCH_INFERENCE_MAX_RETRIES", "9")
    monkeypatch.setenv("AIBRIX_BATCH_NO_ENDPOINT_MAX_RETRIES", "11")
    monkeypatch.setenv("AIBRIX_BATCH_RETRY_BASE_DELAY_SECONDS", "2")
    monkeypatch.setenv("AIBRIX_BATCH_RETRY_MAX_DELAY_SECONDS", "10")
    job = _make_job(total=1)
    job.spec.aibrix = AibrixMetadata(
        client={
            "retry_policy": {
                "max_retries": 5,
                "max_delay_seconds": 6,
            }
        }
    )
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    retry = driver._retry_config_for_job(job)

    assert retry.max_retries == 5
    assert retry.no_endpoint_retries() == 11
    assert retry.base_delay_seconds == 2
    assert retry.max_delay_seconds == 6
    expected_deadline = (
        job.status.created_at.replace(tzinfo=timezone.utc).timestamp()
        + job.spec.completion_window
    )
    assert retry.no_endpoint_deadline_epoch_seconds == expected_deadline
    assert base_module._inference_max_retries() == 9


def test_no_endpoint_default_uses_job_deadline_without_retry_cap(monkeypatch):
    monkeypatch.delenv("AIBRIX_BATCH_NO_ENDPOINT_MAX_RETRIES", raising=False)
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    retry = driver._retry_config_for_job(job)

    assert retry.no_endpoint_retries() is None
    assert retry.no_endpoint_deadline_epoch_seconds is not None


def test_no_endpoint_deadline_prefers_provision_resource_deadline(monkeypatch):
    monkeypatch.delenv("AIBRIX_BATCH_NO_ENDPOINT_MAX_RETRIES", raising=False)
    job = _make_job(total=1)
    provision_deadline = int(job.status.created_at.timestamp()) + 3600
    job.spec.aibrix = AibrixMetadata(
        resource_allocation={
            "provision_resource_deadline": provision_deadline,
        }
    )
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    retry = driver._retry_config_for_job(job)

    assert retry.no_endpoint_deadline_epoch_seconds == provision_deadline


def test_retry_backoff_delays_are_configurable_from_env(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setenv("AIBRIX_BATCH_RETRY_BASE_DELAY_SECONDS", "2")
    monkeypatch.setenv("AIBRIX_BATCH_RETRY_MAX_DELAY_SECONDS", "10")

    assert base_module._retry_base_delay_seconds() == 2.0
    assert base_module._retry_max_delay_seconds() == 10.0


def test_dispatch_kwargs_preserve_adaptive_capacity_factor_when_cap_absent(
    monkeypatch,
):
    monkeypatch.setenv("AIBRIX_BATCH_ADAPTIVE_MAX_FACTOR", "12")
    monkeypatch.setenv("AIBRIX_BATCH_ADAPTIVE_HEALTHY_WINDOW", "2")
    monkeypatch.setenv("AIBRIX_BATCH_ADAPTIVE_ADDITIVE_INCREASE", "4")
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    kwargs = driver._dispatch_run_kwargs_for_job(job)

    assert kwargs == {
        "adaptive_concurrency": True,
        "adaptive_max_factor": 12.0,
        "adaptive_healthy_window": 2,
        "adaptive_additive_increase": 4,
    }


def test_adaptive_ramp_env_clamps_nonpositive_and_defaults_invalid(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    cases = (
        (
            base_module._ADAPTIVE_HEALTHY_WINDOW_ENV,
            base_module._adaptive_healthy_window,
            base_module.DEFAULT_ADAPTIVE_HEALTHY_WINDOW,
        ),
        (
            base_module._ADAPTIVE_ADDITIVE_INCREASE_ENV,
            base_module._adaptive_additive_increase,
            base_module.DEFAULT_ADAPTIVE_ADDITIVE_INCREASE,
        ),
    )
    for env_name, reader, default in cases:
        monkeypatch.setenv(env_name, "0")
        assert reader() == 1
        monkeypatch.setenv(env_name, "not-an-int")
        assert reader() == default


def test_dispatch_kwargs_prefer_job_client_when_adaptive_disabled(monkeypatch):
    monkeypatch.setenv("AIBRIX_BATCH_ADAPTIVE_HEALTHY_WINDOW", "2")
    monkeypatch.setenv("AIBRIX_BATCH_ADAPTIVE_ADDITIVE_INCREASE", "4")
    job = _make_job(total=1)
    job.spec.aibrix = AibrixMetadata(
        client={
            "max_concurrency": 64,
            "adaptive_concurrency": False,
            "adaptive_max_factor": 16,
            "adaptive_healthy_window": 3,
            "adaptive_additive_increase": 8,
        }
    )
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    kwargs = driver._dispatch_run_kwargs_for_job(job)

    assert kwargs == {
        "adaptive_concurrency": False,
        "adaptive_max_factor": 16,
        "adaptive_healthy_window": 3,
        "adaptive_additive_increase": 8,
        "max_concurrency": 64,
    }


def test_build_response_shapes_output_payload_model():
    job = _make_job(total=1)
    job.spec.aibrix = AibrixMetadata(model="requested-model")
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    driver._active_model_name = "served-model"

    response = driver._build_response(
        "req-0",
        "job-1",
        0,
        job.spec,
        {"id": "resp-1", "model": "served-model"},
        None,
    )

    assert response["response"]["body"]["model"] == "requested-model"


@pytest.mark.asyncio
async def test_execute_request_raises_after_consecutive_failed_active_buckets(
    monkeypatch,
):
    # Unit-level coverage for the per-request path: use failed buckets 0 then 3
    # to model slow requests / idle wall-clock gaps between attempts. Active-
    # bucket semantics should not reset on empty buckets 1 and 2, so the second
    # failed attempt still reaches the threshold and raises.
    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setenv("AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD", "2")
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    async def fake_send_one(_endpoint, _body, _request_id, read_timeout=None):
        return {"usage": {"prompt_tokens": 1, "completion_tokens": 2}}, None

    async def write_job_output_data(_job, _request_index, _output_data):
        raise RuntimeError("retry later")

    monkeypatch.setattr(driver, "_send_one", fake_send_one)
    failed_buckets = iter([0, 3])
    monkeypatch.setattr(
        driver,
        "_current_output_persistence_failure_bucket",
        lambda: next(failed_buckets),
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )

    first_result = await driver._execute_request(
        job,
        {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
    )

    assert first_result == (0, None, None)

    with pytest.raises(BatchJobError, match="RuntimeError: retry later"):
        await driver._execute_request(
            job,
            {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
        )


@pytest.mark.asyncio
async def test_execute_request_counts_only_once_per_failed_bucket(
    monkeypatch,
):
    # Per-request coverage for the burst-collapse rule: two failures in bucket 0
    # count as one failed active bucket, so only the later failure in bucket 1
    # reaches the threshold.
    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setenv("AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD", "2")
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    async def fake_send_one(_endpoint, _body, _request_id, read_timeout=None):
        return {"usage": {"prompt_tokens": 1, "completion_tokens": 2}}, None

    async def write_job_output_data(_job, _request_index, _output_data):
        raise RuntimeError("retry later")

    monkeypatch.setattr(driver, "_send_one", fake_send_one)
    failed_buckets = iter([0, 0, 1])
    monkeypatch.setattr(
        driver,
        "_current_output_persistence_failure_bucket",
        lambda: next(failed_buckets),
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )

    first_result = await driver._execute_request(
        job,
        {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
    )
    second_result = await driver._execute_request(
        job,
        {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
    )

    assert first_result == (0, None, None)
    assert second_result == (0, None, None)

    with pytest.raises(BatchJobError, match="RuntimeError: retry later"):
        await driver._execute_request(
            job,
            {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
        )


@pytest.mark.asyncio
async def test_execute_request_success_resets_failed_active_bucket_streak(
    monkeypatch,
):
    # Per-request coverage for the success-reset rule: a successful persistence
    # between failures clears the failed active-bucket streak, so a later failure
    # starts a new streak instead of inheriting the previous bucket.
    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setenv("AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD", "2")
    job = _make_job(total=3)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    failures = iter([True, False, True])

    async def fake_send_one(_endpoint, _body, _request_id, read_timeout=None):
        return {"usage": {"prompt_tokens": 1, "completion_tokens": 2}}, None

    async def write_job_output_data(_job, _request_index, _output_data):
        if next(failures):
            raise RuntimeError("retry later")

    monkeypatch.setattr(driver, "_send_one", fake_send_one)
    buckets = iter([0, 1, 3])
    monkeypatch.setattr(
        driver,
        "_current_output_persistence_failure_bucket",
        lambda: next(buckets),
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )

    first_result = await driver._execute_request(
        job,
        {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
    )
    second_result = await driver._execute_request(
        job,
        {"_request_index": 1, "custom_id": "req-1", "body": {"i": 1}},
    )
    third_result = await driver._execute_request(
        job,
        {"_request_index": 2, "custom_id": "req-2", "body": {"i": 2}},
    )

    assert first_result == (0, None, None)
    assert second_result == (1, False, None)
    assert third_result == (2, None, None)


@pytest.mark.asyncio
async def test_sync_completed_request_tasks_ignores_deferred_results():
    job = _make_job(total=3)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )

    updated_job, synced = await driver._sync_completed_request_tasks(
        job,
        [
            (0, None),
            (1, False),
            (2, True),
        ],
    )

    assert synced == 2
    assert updated_job.status.request_counts.completed == 1
    assert updated_job.status.request_counts.failed == 1


def _patch_storage(monkeypatch, requests, done: Optional[set[int]] = None):
    done = done or set()
    outputs = {}

    async def read_job_next_request(_job, _start_index=0):
        for request in requests:
            yield dict(request)

    async def write_job_output_data(_job, request_index, output_data):
        outputs[request_index] = output_data
        done.add(request_index)
        return _persistence_timing()

    async def is_request_done(_job, request_index):
        return request_index in done

    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)
    return outputs, done


@pytest.mark.asyncio
async def test_execute_worker_uses_concurrent_dispatch_for_known_total(monkeypatch):
    job = _make_job(total=4)
    driver, channel = _driver(job, capacity=2)
    requests = [
        {"_request_index": i, "custom_id": f"req-{i}", "body": {"i": i}}
        for i in range(4)
    ]
    outputs, _ = _patch_storage(monkeypatch, requests)

    result = await driver.execute_worker(job.job_id)

    assert (
        result.status.state == BatchJobState.IN_PROGRESS
    )  # No finalize triggered by execute_worker
    assert result.status.request_counts.completed == 4
    assert set(outputs) == {0, 1, 2, 3}
    assert channel.peak == 2
    assert result.status.usage.input_tokens == 4
    assert result.status.usage.output_tokens == 8
    assert result.status.usage.total_tokens == 12


@pytest.mark.asyncio
async def test_execute_worker_honors_client_concurrency_for_single_endpoint(
    monkeypatch,
):
    job = _make_job(total=4)
    job.spec.aibrix = AibrixMetadata(
        client={"max_concurrency": 4, "adaptive_concurrency": False}
    )
    driver, channel = _driver(job, capacity=1)
    requests = [
        {"_request_index": i, "custom_id": f"req-{i}", "body": {"i": i}}
        for i in range(4)
    ]
    outputs, _ = _patch_storage(monkeypatch, requests)

    result = await driver.execute_worker(job.job_id)

    assert result.status.state == BatchJobState.IN_PROGRESS
    assert result.status.request_counts.completed == 4
    assert set(outputs) == {0, 1, 2, 3}
    assert channel.peak > 1


@pytest.mark.asyncio
async def test_execute_worker_sends_client_request_timeout(monkeypatch):
    job = _make_job(total=2)
    job.spec.aibrix = AibrixMetadata(client={"request_timeout_seconds": 5})
    driver, channel = _driver(job)
    timeouts = []
    send = channel.send

    async def recording_send(request):
        timeouts.append(request.read_timeout)
        return await send(request)

    channel.send = recording_send
    requests = [
        {"_request_index": i, "custom_id": f"req-{i}", "body": {"i": i}}
        for i in range(2)
    ]
    _patch_storage(monkeypatch, requests)

    result = await driver.execute_worker(job.job_id)

    assert result.status.request_counts.completed == 2
    assert timeouts == [5.0, 5.0]


@pytest.mark.asyncio
async def test_execute_request_sends_client_request_timeout(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    job = _make_job(total=1)
    job.spec.aibrix = AibrixMetadata(client={"request_timeout_seconds": 5})
    driver, channel = _driver(job)
    timeouts = []
    send = channel.send

    async def recording_send(request):
        timeouts.append(request.read_timeout)
        return await send(request)

    async def write_job_output_data(_job, _request_index, _output_data):
        return _persistence_timing()

    channel.send = recording_send
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )

    result = await driver._execute_request(
        job,
        {"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}},
    )

    assert result == (0, False, None)
    assert timeouts == [5.0]


@pytest.mark.asyncio
async def test_execute_worker_passes_client_concurrency_as_absolute_adaptive_cap(
    monkeypatch,
):
    job = _make_job(total=1)
    job.spec.aibrix = AibrixMetadata(
        client={
            "max_concurrency": 64,
            "adaptive_concurrency": True,
            "adaptive_max_factor": 16,
            "adaptive_healthy_window": 2,
            "adaptive_additive_increase": 4,
        }
    )
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    engine = _CapturingEngine()
    driver._engine = engine
    requests = [{"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}}]
    _patch_storage(monkeypatch, requests)

    result = await driver.execute_worker(job.job_id)

    assert (
        result.status.state == BatchJobState.IN_PROGRESS
    )  # execute_worker will not set FINALIZING status
    assert engine.run_kwargs is not None
    assert engine.run_kwargs["adaptive_concurrency"] is True
    assert engine.run_kwargs["adaptive_max_concurrency"] == 64
    assert engine.run_kwargs["adaptive_max_factor"] == 16
    assert engine.run_kwargs["adaptive_healthy_window"] == 2
    assert engine.run_kwargs["adaptive_additive_increase"] == 4
    assert "max_concurrency" not in engine.run_kwargs


@pytest.mark.asyncio
async def test_execute_worker_reconciles_storage_done_requests(monkeypatch):
    job = _make_job(total=2)
    driver, _ = _driver(job, capacity=2)
    read_starts = []
    done = {0}

    async def read_job_next_request(_job, start_index=0):
        read_starts.append(start_index)
        yield {"_request_index": 1, "custom_id": "req-1", "body": {"i": 1}}

    async def is_request_done(_job, request_index):
        return request_index in done

    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)
    outputs = {}

    async def write_job_output_data(_job, request_index, output_data):
        done.add(request_index)
        outputs[request_index] = output_data
        return _persistence_timing()

    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )

    result = await driver.execute_worker(job.job_id)

    assert read_starts == [1]
    assert result.status.request_counts.completed == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("worker", ["serial", "concurrent", "copied_snapshot"])
async def test_worker_reconciles_without_local_dispatch(monkeypatch, worker):
    job = _make_job(total=1)
    driver, channel = _driver(job)
    _patch_storage(monkeypatch, [], done={0})

    async def get_job(job_id):
        return job.model_copy(deep=True)

    if worker == "copied_snapshot":
        monkeypatch.setattr(driver._progress_manager, "get_job", get_job)

    # Start a pass even though the peer has since finished the last request.
    if worker == "serial":
        result = await driver._execute_worker_serial(job, start_index=0)
    else:
        result = await driver.execute_worker(job.job_id, next_pass_start=0)

    assert channel.peak == 0
    assert driver._get_local_request_counts(job.job_id).total == 0
    assert result.status.request_counts.total == 1
    assert result.status.state == BatchJobState.IN_PROGRESS
    assert result.status.condition == ConditionType.COMPLETED
    assert len(result.status.conditions) == 1
    assert result.status.conditions[0].status == ConditionStatus.TRUE


@pytest.mark.asyncio
async def test_worker_logs_global_total_after_partial_dispatch(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    # BatchManager keeps the validated total when merging a worker's counts.
    context = InfrastructureContext()
    manager = BatchManager(context)
    job = JobMetaInfo(_make_job(total=4))
    manager._in_progress_jobs[job.job_id] = job
    driver = BaseJobDriver(context, manager, ExternalRuntime(None))
    driver._engine = _CapturingEngine()
    outputs, done = _patch_storage(
        monkeypatch, [{"_request_index": 0, "body": {"i": 0}}], done={1, 2, 3}
    )
    info = Mock()
    monkeypatch.setattr(base_module.logger, "info", info)

    result = await driver.execute_worker(job.job_id, next_pass_start=0)

    assert set(outputs) == {0}
    assert done == {0, 1, 2, 3}
    assert driver._get_local_request_counts(job.job_id).total == 1
    assert result.status.request_counts.total == 4
    assert result.status.condition == ConditionType.COMPLETED
    info.assert_any_call(
        "Job completed, total requests are processed", job_id=job.job_id, total=4
    )


@pytest.mark.asyncio
async def test_reconciled_tail_requires_positive_job_total(monkeypatch):
    job = _make_job(total=0)
    driver, _ = _driver(job)
    _patch_storage(monkeypatch, [])
    monkeypatch.setattr(driver, "_get_next_pass_start", AsyncMock(return_value=-1))

    result = await driver._execute_worker_concurrent(job, start_index=0)

    assert result.status.condition is None
    assert driver._mark_job_completed_when_reconciled(result).status.condition is None


@pytest.mark.asyncio
async def test_worker_polls_until_peer_finishes_locked_request(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    job = _make_job(total=1)
    driver, _ = _driver(job)
    driver._engine = _CapturingEngine()
    _patch_storage(monkeypatch, [])
    is_done = AsyncMock(side_effect=[False, True])
    monkeypatch.setattr(base_module.storage, "is_request_done", is_done)
    monkeypatch.setattr(base_module, "_dispatch_telemetry_enabled", lambda: False)
    sleep = AsyncMock()
    monkeypatch.setattr(asyncio, "sleep", sleep)

    result = await driver.execute_worker(job.job_id, next_pass_start=0)

    assert is_done.await_count == 2
    sleep.assert_awaited_once_with(driver._pending_request_retry_poll_seconds(job))
    assert driver._get_local_request_counts(job.job_id).total == 0
    assert result.status.condition == ConditionType.COMPLETED


def _add_condition(job: BatchJob, condition: ConditionType) -> None:
    job.status.add_condition(
        Condition(
            type=condition,
            status=ConditionStatus.TRUE,
            lastTransitionTime=datetime.now(timezone.utc),
        )
    )


@pytest.mark.parametrize("condition", list(ConditionType))
def test_reconciled_completion_preserves_existing_condition(condition):
    job = _make_job(total=1)
    driver, _ = _driver(job)
    if condition == ConditionType.COMPLETED:
        driver._mark_job_completed_when_reconciled(job)
    else:
        _add_condition(job, condition)
    original = job.status.model_copy(deep=True)

    result = driver._mark_job_completed_when_reconciled(job)

    assert result.status.condition == condition
    assert result.status == original


@pytest.mark.asyncio
@pytest.mark.parametrize("stop", [BatchJobState.CANCELLING, ConditionType.EXPIRED])
async def test_worker_stopped_during_done_scan(monkeypatch, stop):
    from aibrix.batch.job_driver import base as base_module

    job = _make_job(total=1)
    driver, _ = _driver(job)
    _patch_storage(monkeypatch, [])

    async def is_request_done(current, request_index):
        if stop == BatchJobState.CANCELLING:
            current.status.state = stop
        else:
            _add_condition(current, stop)
        return True

    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)
    result = await driver.execute_worker(job.job_id, next_pass_start=0)

    assert driver._should_stop_before_proceed(result)
    assert not result.status.check_condition(ConditionType.COMPLETED)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "stop",
    [
        BatchJobState.CANCELLING,
        ConditionType.CANCELLED,
        ConditionType.EXPIRED,
        ConditionType.FAILED,
    ],
)
async def test_worker_preserves_stop_on_reload_after_reconciliation(monkeypatch, stop):
    job = _make_job(total=1)
    driver, _ = _driver(job)
    _patch_storage(monkeypatch, [], done={0})
    snapshots = []

    async def get_job(job_id):
        snapshots.append(job.model_copy(deep=True))
        return snapshots[-1]

    async def run(requests, on_result, **kwargs):
        await _CapturingEngine().run(requests, on_result, **kwargs)
        assert snapshots[-1].status.condition == ConditionType.COMPLETED
        if stop == BatchJobState.CANCELLING:
            job.status.state = stop
        else:
            _add_condition(job, stop)

    monkeypatch.setattr(driver._progress_manager, "get_job", get_job)
    monkeypatch.setattr(driver._engine, "run", run)

    result = await driver.execute_worker(job.job_id, next_pass_start=0)

    assert result.status == job.status
    assert not result.status.check_condition(ConditionType.COMPLETED)


@pytest.mark.asyncio
async def test_worker_reconciles_after_peer_wins_all_locks(monkeypatch):
    from aibrix.batch.job_driver import base as base_module

    job = _make_job(total=2)
    first, _ = _driver(job)
    second, channel = _driver(job.model_copy(deep=True))
    locked = set()
    done = set()
    writes = []
    all_locked = asyncio.Event()
    peer_scanned = asyncio.Event()
    all_done = asyncio.Event()

    async def read_job_next_request(current, start_index):
        acquired = []
        for index in range(start_index, current.status.request_counts.total):
            if index in locked or index in done:
                continue
            locked.add(index)
            acquired.append(index)
        if not acquired:
            # Let the owner commit its results before this empty pass reconciles.
            peer_scanned.set()
            await all_done.wait()
            return
        all_locked.set()
        for index in acquired:
            yield {"_request_index": index, "body": {"i": index}}

    async def write_job_output_data(current, index, record):
        await peer_scanned.wait()
        writes.append(index)
        locked.remove(index)
        done.add(index)
        if len(done) == 2:
            all_done.set()
        return _persistence_timing()

    async def is_request_done(current, index):
        return index in done

    async def run_second():
        await all_locked.wait()
        return await second.execute_worker(job.job_id, next_pass_start=0)

    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)

    owner, peer = await asyncio.wait_for(
        asyncio.gather(
            first.execute_worker(job.job_id, next_pass_start=0), run_second()
        ),
        timeout=5,
    )

    assert sorted(writes) == [0, 1]
    assert owner.status.request_counts.completed == 2
    assert channel.peak == 0
    assert second._get_local_request_counts(job.job_id).total == 0
    assert peer.status.condition == ConditionType.COMPLETED


@pytest.mark.asyncio
async def test_runtime_finalizes_mixed_peer_results_without_local_dispatch(monkeypatch):
    from aibrix.batch.storage import adapter, batch_metastore, batch_storage

    job = _make_job(total=2)
    job.status.output_file_id = "output"
    job.status.error_file_id = "error"
    job.status.temp_output_file_id = "temp-output"
    job.status.temp_error_file_id = "temp-error"
    channel = _SlowChannel()
    runtime = ExternalRuntime(_Source(channel, capacity=2))
    runtime.session_retry_attempts = 0
    driver = BaseJobDriver(InfrastructureContext(), SingleJobRunner(job), runtime, job)
    markers = {
        f"batch:{job.job_id}:done/0": "output:etag0",
        f"batch:{job.job_id}:done/1": "error:etag1",
    }

    async def get_metadata(key):
        return markers[key], True

    # Read and aggregate the same durable markers through the real adapter.
    async def readline_iter(file_id):
        if file_id == job.spec.input_file_id:
            yield '{"body":{"i":0}}'
            yield '{"body":{"i":1}}'

    storage = Mock(readline_iter=readline_iter)
    storage.complete_multipart_upload = AsyncMock(return_value=[])
    monkeypatch.setattr(adapter, "is_request_locking_supported", lambda: True)
    monkeypatch.setattr(adapter, "lock_request", AsyncMock(return_value=False))
    monkeypatch.setattr(batch_storage, "p_storage", BatchStorageAdapter(storage))
    monkeypatch.setattr(batch_metastore, "get_metadata", get_metadata)
    monkeypatch.setattr(adapter, "get_metadata", get_metadata)
    monkeypatch.setattr(
        adapter, "list_metastore_keys", AsyncMock(return_value=(list(markers), None))
    )
    monkeypatch.setattr(adapter, "delete_metadata_many", AsyncMock())
    finalize = driver.finalize_job

    async def finalize_job(current):
        assert current.status.condition == ConditionType.COMPLETED
        counts = current.status.request_counts
        assert counts.completed + counts.failed < counts.total
        assert driver._get_local_request_counts(job.job_id).total == 0
        return await finalize(current)

    monkeypatch.setattr(driver, "finalize_job", finalize_job)

    result = await driver._execute_job_in_runtime(runtime, job, next_pass_start=0)

    assert channel.peak == 0
    assert storage.complete_multipart_upload.await_count == 2
    assert result.status.request_counts == RequestCountStats(
        total=2, launched=2, completed=1, failed=1
    )
    assert result.status.state == BatchJobState.FINALIZED
    assert result.status.condition == ConditionType.COMPLETED


@pytest.mark.asyncio
async def test_execute_worker_emits_usage_metrics_in_concurrent_path(monkeypatch):
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    requests = [{"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}}]
    metric_calls: list[tuple[str, float, tuple[str, ...]]] = []
    base_tags = (
        job.spec.endpoint,
        str(job.spec.completion_window),
        job.job_id,
        "none",
    )

    class _OneShotEngine:
        async def run(self, request_iter, on_result, **_kwargs):
            request = await anext(request_iter.__aiter__())
            await on_result(
                request,
                {
                    "usage": {
                        "prompt_tokens": 11,
                        "completion_tokens": 7,
                        "prompt_tokens_details": {"cached_tokens": 5},
                        "completion_tokens_details": {"reasoning_tokens": 3},
                    }
                },
                None,
            )

        async def capacity(self) -> CapacitySignal:
            return CapacitySignal(count=1)

    async def read_job_next_request(_job, _start_index=0):
        for request in requests:
            yield dict(request)

    async def write_job_output_data(_job, _request_index, _output_data):
        return _persistence_timing()

    async def is_request_done(_job, _request_index):
        return False

    def _record_counter(name, value, *tags):
        metric_calls.append((name, value, tuple(tag.value for tag in tags)))

    from aibrix.batch.job_driver import base as base_module

    driver._engine = _OneShotEngine()
    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)
    monkeypatch.setattr(Emitter, "counter", _record_counter)

    await driver.execute_worker(job.job_id)

    usage_metric_calls = [
        call
        for call in metric_calls
        if call[0]
        in {
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_USAGE_TOKENS,
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_CACHED_TOKENS,
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_REASONING_TOKENS,
        }
    ]

    assert usage_metric_calls == [
        (
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_USAGE_TOKENS,
            11,
            (*base_tags, "input_token"),
        ),
        (
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_USAGE_TOKENS,
            7,
            (*base_tags, "output_token"),
        ),
        (
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_CACHED_TOKENS,
            5,
            base_tags,
        ),
        (
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_REASONING_TOKENS,
            3,
            base_tags,
        ),
    ]


@pytest.mark.asyncio
async def test_execute_worker_defers_generic_output_persistence_failure(monkeypatch):
    # Worker-level coverage for the deferred path: the request is launched and a
    # response is built, but the worker must not count it completed/failed until
    # persistence succeeds and the completion queue is updated.
    monkeypatch.setenv("AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD", "2")
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    requests = [{"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}}]
    done: set[int] = set()
    outputs = {}

    class _OneShotEngine:
        async def run(self, request_iter, on_result, **_kwargs):
            request = await anext(request_iter.__aiter__())
            await on_result(request, {"usage": {"prompt_tokens": 1}}, None)

        async def capacity(self) -> CapacitySignal:
            return CapacitySignal(count=1)

    driver._engine = _OneShotEngine()

    async def read_job_next_request(_job, _start_index=0):
        for request in requests:
            yield dict(request)

    async def write_job_output_data(_job, request_index, output_data):
        outputs[request_index] = output_data
        raise RuntimeError("retry later")

    async def is_request_done(_job, request_index):
        return request_index in done

    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)

    result = await driver.execute_worker(job.job_id)
    local_counts = driver._get_local_request_counts(job.job_id)

    assert result.status.state == BatchJobState.IN_PROGRESS
    assert result.status.request_counts.completed == 0
    assert result.status.request_counts.failed == 0
    assert local_counts.launched == 1
    assert done == set()
    assert outputs[0]["custom_id"] == "req-0"
    assert set(outputs) == {0}


@pytest.mark.asyncio
async def test_execute_worker_raises_after_output_persistence_failure_threshold(
    monkeypatch,
):
    # Worker-level coverage for the concurrent dispatch path: repeated
    # persistence failures across active buckets propagate out of execute_worker.
    # Buckets 0 then 4 model slow requests / idle gaps that must not reset the
    # active-bucket streak before the threshold is reached.
    monkeypatch.setenv("AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD", "2")
    job = _make_job(total=2)
    driver, _ = _driver(job, capacity=1)
    requests = [
        {"_request_index": i, "custom_id": f"req-{i}", "body": {"i": i}}
        for i in range(2)
    ]
    outputs = {}

    async def read_job_next_request(_job, _start_index=0):
        for request in requests:
            yield dict(request)

    async def write_job_output_data(_job, request_index, output_data):
        outputs[request_index] = output_data
        raise RuntimeError("retry later")

    async def is_request_done(_job, _request_index):
        return False

    from aibrix.batch.job_driver import base as base_module

    failed_buckets = iter([0, 4])
    monkeypatch.setattr(
        driver,
        "_current_output_persistence_failure_bucket",
        lambda: next(failed_buckets),
    )
    monkeypatch.setattr(
        base_module.storage, "read_job_next_request", read_job_next_request
    )
    monkeypatch.setattr(
        base_module.storage, "write_job_output_data", write_job_output_data
    )
    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)

    with pytest.raises(BatchJobError, match="RuntimeError: retry later"):
        await driver.execute_worker(job.job_id)

    assert set(outputs) == {0, 1}


@pytest.mark.asyncio
async def test_execute_worker_raises_when_completion_sync_fails_before_round_drain(
    monkeypatch,
):
    job = _make_job(total=1)
    driver, _ = _driver(job, capacity=1)
    requests = [{"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}}]
    _patch_storage(monkeypatch, requests)
    sync_started = asyncio.Event()
    loop = asyncio.get_running_loop()
    loop_errors = []
    original_exception_handler = loop.get_exception_handler()

    async def fail_sync_completed_request_tasks(_job, _completed_request_tasks):
        sync_started.set()
        raise RuntimeError("sync boom")

    monkeypatch.setattr(
        driver,
        "_sync_completed_request_tasks",
        fail_sync_completed_request_tasks,
    )

    def record_loop_error(_loop, context):
        loop_errors.append(context)

    loop.set_exception_handler(record_loop_error)
    try:
        with pytest.raises(BatchJobError, match="RuntimeError: sync boom"):
            await asyncio.wait_for(driver.execute_worker(job.job_id), timeout=0.2)
        await asyncio.sleep(0)
    finally:
        loop.set_exception_handler(original_exception_handler)

    assert sync_started.is_set()
    assert loop_errors == []


@pytest.mark.asyncio
async def test_execute_worker_raises_sync_failure_after_engine_stops_advancing_feed(
    monkeypatch,
):
    job = _make_job(total=1)
    driver = BaseJobDriver(
        InfrastructureContext(),
        SingleJobRunner(job),
        ExternalRuntime(None),
    )
    requests = [{"_request_index": 0, "custom_id": "req-0", "body": {"i": 0}}]
    _patch_storage(monkeypatch, requests)
    sync_started = asyncio.Event()
    loop = asyncio.get_running_loop()
    loop_errors = []
    original_exception_handler = loop.get_exception_handler()

    class _EarlyReturnEngine:
        async def run(self, request_iter, on_result, **_kwargs):
            request = await anext(request_iter.__aiter__())
            await on_result(request, {"usage": {"prompt_tokens": 1}}, None)

        async def capacity(self) -> CapacitySignal:
            return CapacitySignal(count=1)

    async def fail_sync_completed_request_tasks(_job, _completed_request_tasks):
        sync_started.set()
        raise RuntimeError("sync boom")

    driver._engine = _EarlyReturnEngine()
    monkeypatch.setattr(
        driver,
        "_sync_completed_request_tasks",
        fail_sync_completed_request_tasks,
    )

    def record_loop_error(_loop, context):
        loop_errors.append(context)

    loop.set_exception_handler(record_loop_error)
    try:
        with pytest.raises(BatchJobError, match="RuntimeError: sync boom"):
            await driver.execute_worker(job.job_id)
        await asyncio.sleep(0)
    finally:
        loop.set_exception_handler(original_exception_handler)

    assert sync_started.is_set()
    assert loop_errors == []


@pytest.mark.asyncio
async def test_execute_worker_stats_fallback_preserves_failed_count(monkeypatch):
    job = _make_job(total=3)
    driver, _ = _driver(job, capacity=2, fail_indices={1})
    requests = [
        {"_request_index": i, "custom_id": f"req-{i}", "body": {"i": i}}
        for i in range(3)
    ]
    _patch_storage(monkeypatch, requests)
    persisted_statuses = []

    async def update_job_local_status(job_id, worker_id, status, update_keys=None):
        del update_keys
        persisted_statuses.append(status.model_copy(deep=True))
        updated = job.model_copy(deep=True)
        updated.status = status.model_copy(deep=True)
        driver._progress_manager._meta = updated
        return updated

    driver._progress_manager.update_job_local_status = update_job_local_status

    result = await driver.execute_worker(job.job_id)

    assert (
        result.status.state == BatchJobState.IN_PROGRESS
    )  # Execute worker will not set state to FINALIZING anymore.
    assert persisted_statuses
    assert persisted_statuses[-1].request_counts.completed == 2
    assert persisted_statuses[-1].request_counts.failed == 1
    assert result.status.request_counts.completed == 2
    assert result.status.request_counts.failed == 1


@pytest.mark.asyncio
async def test_reconcile_storage_done_checks_are_parallel(monkeypatch):
    job = _make_job(total=4)
    driver, _ = _driver(job, capacity=2)
    inflight = 0
    peak = 0

    async def is_request_done(_job, request_index):
        nonlocal inflight, peak
        inflight += 1
        peak = max(peak, inflight)
        await asyncio.sleep(0)
        inflight -= 1
        return request_index in {0, 1, 2, 3}

    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setattr(base_module.storage, "is_request_done", is_request_done)

    result = await driver._get_next_pass_start(job)

    assert peak > 1
    assert result == -1


@pytest.mark.asyncio
async def test_finalize_job_persists_calibrated_counts_before_done(monkeypatch):
    job = _make_job(total=4)
    driver, _ = _driver(job, capacity=2)
    worker_status = job.status.model_copy(deep=True)
    worker_status.request_counts = RequestCountStats(total=4, launched=1, completed=1)
    job.status = worker_status
    job.status.status_copies = {
        driver._worker_id: BatchJobStatusCopy.from_status(worker_status)
    }
    driver._progress_manager._meta.status = job.status.model_copy(deep=True)
    captured = {}
    lifecycle = []

    async def finalize_job_output_data(finalizing_job):
        finalizing_job.status.request_counts = RequestCountStats(
            total=4,
            launched=4,
            completed=4,
            failed=0,
        )
        return finalizing_job

    async def mark_job_done(finalized_job):
        lifecycle.append("done")
        captured["job_id"] = finalized_job.job_id
        captured["status"] = finalized_job.status.model_copy(deep=True)
        if finalized_job.status.finalizing_at is None:
            finalized_job.status.finalizing_at = datetime.now()
        finalized_job.status.finalized_at = datetime.now()
        finalized_job.status.state = BatchJobState.FINALIZED
        driver._progress_manager._meta = finalized_job
        return driver._progress_manager._meta

    async def mark_job_finalizing(job_id):
        lifecycle.append("finalizing")
        finalizing_job = driver._progress_manager._meta.model_copy(deep=True)
        finalizing_job.status.state = BatchJobState.FINALIZING
        finalizing_job.status.finalizing_at = datetime.now()
        driver._progress_manager._meta = finalizing_job
        return finalizing_job

    from aibrix.batch.job_driver import base as base_module

    monkeypatch.setattr(
        base_module.storage, "finalize_job_output_data", finalize_job_output_data
    )
    monkeypatch.setattr(driver._progress_manager, "mark_job_done", mark_job_done)
    monkeypatch.setattr(
        driver._progress_manager, "mark_job_finalizing", mark_job_finalizing
    )

    result = await driver.finalize_job(job)

    assert lifecycle == ["finalizing", "done"]
    assert captured["job_id"] == job.job_id
    assert captured["status"].state == BatchJobState.FINALIZING
    assert captured["status"].finalizing_at is not None
    assert captured["status"].request_counts.total == 4
    assert captured["status"].request_counts.launched == 4
    assert captured["status"].request_counts.completed == 4
    assert captured["status"].request_counts.failed == 0
    assert result.status.state == BatchJobState.FINALIZED
    assert result.status.finalizing_at is not None
    assert result.status.request_counts.total == 4
    assert result.status.request_counts.launched == 4
    assert result.status.request_counts.completed == 4
    assert result.status.request_counts.failed == 0
