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
"""JobStore: document CRUD delegates to the metastore (one document store);
lifecycle events fire on writes; list_jobs is the active-job source."""

import os
import re
from typing import Optional

import pytest
from prometheus_client import generate_latest

os.environ.setdefault("SECRET_KEY", "test-secret-key-for-testing")

import aibrix.client.redis as redis_client
from aibrix.batch.job_entity import (
    AibrixMetadata,
    BatchJob,
    BatchJobEndpoint,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatusCopy,
    CompletionWindow,
    Condition,
    ConditionStatus,
    ConditionType,
    ModelTemplateRef,
    ResourceAllocation,
    ResourceDetail,
)
from aibrix.batch.state import JobEntityManager, JobStore
from aibrix.batch.storage import batch_metastore
from aibrix.metadata.core.metrics import MetricsConfig, setup_metrics, shutdown_metrics
from aibrix.storage import StorageConfig, StorageType
from aibrix.storage.types import StorageListOrdering
from tests.fake.redis import FakeRedisClient


class FakeMetastore:
    def __init__(self, storage_type: StorageType = StorageType.LOCAL) -> None:
        self.objects: dict[str, bytes] = {}
        self.storage_type = storage_type

    async def put_object(self, key: str, data, **kwargs) -> bool:
        del kwargs
        if isinstance(data, bytes):
            payload = data
        else:
            payload = str(data).encode("utf-8")
        self.objects[key] = payload
        return True

    async def get_object(self, key: str) -> bytes:
        try:
            return self.objects[key]
        except KeyError as exc:
            raise FileNotFoundError(key) from exc

    async def delete_object(self, key: str) -> None:
        self.objects.pop(key, None)

    async def list_objects(
        self,
        prefix: str = "",
        delimiter: Optional[str] = None,
        limit: Optional[int] = None,
        continuation_token: Optional[str] = None,
        after_key: Optional[str] = None,
    ) -> tuple[list[str], Optional[str]]:
        del delimiter
        keys = sorted(key for key in self.objects if key.startswith(prefix))
        if continuation_token is not None:
            offset = int(continuation_token or "0")
        elif after_key is not None:
            try:
                offset = keys.index(after_key) + 1
            except ValueError:
                return [], None
        else:
            offset = 0
        remaining_keys = keys[offset:]
        page = remaining_keys[:limit] if limit is not None else remaining_keys
        next_token = (
            str(offset + len(page))
            if limit is not None and len(remaining_keys) > len(page)
            else None
        )
        return page, next_token

    def get_type(self) -> StorageType:
        return self.storage_type

    def get_list_ordering(self) -> StorageListOrdering:
        return StorageListOrdering.CREATED_AT_DESC


def _metric_value(metrics_text: str, metric_name: str, labels: dict[str, str]) -> float:
    label_text = ",".join(f'{key}="{value}"' for key, value in sorted(labels.items()))
    match = re.search(
        rf"{metric_name}\{{{re.escape(label_text)}\}} ([0-9.]+)",
        metrics_text,
    )
    assert match is not None, f"missing metric line for {metric_name} {{{label_text}}}"
    return float(match.group(1))


@pytest.fixture
def fake_metastore(monkeypatch):
    """In-memory stand-in for the metastore — the single document store the
    JobStore delegates to (keyed ``batchjob/<id>`` like the real one)."""
    store = FakeMetastore()
    calls = []

    def fake_initialize_batch_metastore(storage_type, params=None):
        calls.append((storage_type, dict(params or {})))
        module.batch_metastore.p_metastore = store

    from aibrix.batch.state import job_store as module

    monkeypatch.setattr(
        module, "initialize_batch_metastore", fake_initialize_batch_metastore
    )
    monkeypatch.setattr(module.batch_metastore, "p_metastore", None)
    return store, calls


def _spec(input_file_id: str = "input-1") -> BatchJobSpec:
    return BatchJobSpec.from_strings(
        input_file_id=input_file_id,
        endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
        completion_window=CompletionWindow.TWENTY_FOUR_HOURS,
    )


@pytest.mark.asyncio
async def test_job_store_implements_job_entity_manager(fake_metastore):
    _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    assert isinstance(store, JobEntityManager)


@pytest.mark.asyncio
async def test_job_store_initializes_batch_metastore(fake_metastore):
    _, calls = fake_metastore
    JobStore(storage_type=StorageType.REDIS, params={"db": 3})

    assert calls == [(StorageType.REDIS, {"db": 3})]


@pytest.mark.asyncio
async def test_job_store_submit_persists_to_metastore_and_fires_committed(
    fake_metastore,
):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    store.on_job_committed(committed_handler)

    await store.submit_job("session-1", _spec(), request_count=3)

    assert len(committed_jobs) == 1
    committed_job = committed_jobs[0]
    assert committed_job.job_id is not None
    assert committed_job.status.request_counts.total == 3

    persisted_job = await store.get_job(committed_job.job_id, force_reload=True)
    listed_jobs = await store.list_jobs()

    assert persisted_job is not None
    assert persisted_job.job_id == committed_job.job_id
    assert [job.job_id for job in listed_jobs] == [committed_job.job_id]


@pytest.mark.asyncio
async def test_job_store_emits_operation_latency_and_storage_ops_metrics(
    fake_metastore,
):
    _, _ = fake_metastore
    runtime = setup_metrics(MetricsConfig(prometheus_enabled=True))
    store = JobStore(storage_type=StorageType.LOCAL)

    try:
        await store.submit_job("session-1", _spec(), request_count=1)
        job = next(iter(store.active_jobs.values()))

        await store.get_job(job.job_id)
        await store.update_job_status(job)

        assert runtime.registry is not None
        metrics_text = generate_latest(runtime.registry).decode()
        assert "metadata_job_store_duration_ms_bucket" in metrics_text
        assert (
            'metadata_job_store_operation_total{operation="get_job",storage_type="local"} 1.0'
            in metrics_text
        )
        assert (
            'metadata_job_store_storage_operations_total{operation="get_job",storage_type="local"} 0.0'
            in metrics_text
        )
        assert (
            'metadata_job_store_operation_total{operation="update_job_status",storage_type="local"} 1.0'
            in metrics_text
        )
        assert (
            'metadata_job_store_storage_operations_total{operation="update_job_status",storage_type="local"} 0.0'
            in metrics_text
        )
    finally:
        shutdown_metrics()


@pytest.mark.asyncio
async def test_job_store_list_active_jobs_emits_operation_metrics(fake_metastore):
    _, _ = fake_metastore
    runtime = setup_metrics(MetricsConfig(prometheus_enabled=True))
    store = JobStore(storage_type=StorageType.LOCAL)

    try:
        await store._list_active_jobs()

        assert runtime.registry is not None
        metrics_text = generate_latest(runtime.registry).decode()
        assert (
            'metadata_job_store_operation_total{operation="list_active_jobs",storage_type="local"} 1.0'
            in metrics_text
        )
    finally:
        shutdown_metrics()


@pytest.mark.asyncio
async def test_job_store_emits_running_job_metrics_by_state_and_template(
    fake_metastore,
):
    _, _ = fake_metastore
    runtime = setup_metrics(MetricsConfig(prometheus_enabled=True))
    store = JobStore(storage_type=StorageType.LOCAL)

    try:
        await store.submit_job("session-1", _spec(), request_count=1)
        job = next(iter(store.active_jobs.values()))
        job.spec.aibrix = AibrixMetadata(
            model_template=ModelTemplateRef(name="gpu-h100"),
            resource_allocation=ResourceAllocation(
                resource_details=[ResourceDetail(gpu_type="h100")]
            ),
        )

        await store.update_job_status(job)
        await store.refresh()

        assert runtime.registry is not None
        metrics_text = generate_latest(runtime.registry).decode()
        assert (
            _metric_value(
                metrics_text,
                "metadata_batch_job_running",
                {
                    "event": "Batch running job summary",
                    "gpu_type": "h100",
                    "state": BatchJobState.CREATED.value,
                    "template_name": "gpu-h100",
                },
            )
            == 1.0
        )

        job.status.state = BatchJobState.FINALIZED
        await store.update_job_status(job)
        await store.refresh()

        metrics_text = generate_latest(runtime.registry).decode()
        assert (
            _metric_value(
                metrics_text,
                "metadata_batch_job_running",
                {
                    "event": "Batch running job summary",
                    "gpu_type": "h100",
                    "state": BatchJobState.CREATED.value,
                    "template_name": "gpu-h100",
                },
            )
            == 0.0
        )
    finally:
        shutdown_metrics()


@pytest.mark.asyncio
async def test_job_store_redis_emits_tracked_storage_operation_metrics(monkeypatch):
    runtime = setup_metrics(MetricsConfig(prometheus_enabled=True))
    fake_client = FakeRedisClient()

    def fake_get_redis_client(**kwargs):
        del kwargs
        return fake_client

    monkeypatch.setattr(redis_client, "get_redis_client", fake_get_redis_client)
    monkeypatch.setattr(batch_metastore, "p_metastore", None)
    store = JobStore(storage_type=StorageType.REDIS)

    try:
        await store.submit_job("session-1", _spec(), request_count=1)
        job = next(iter(store.active_jobs.values()))

        await store.get_job(job.job_id, force_reload=True)
        await store.update_job_status(job)
        await store._list_active_jobs()

        assert runtime.registry is not None
        metrics_text = generate_latest(runtime.registry).decode()
        redis_labels = {"operation": "submit_job", "storage_type": "redis"}
        # SET, ZADD timestamps:all, ZSCORE, SADD, ZADD timestamps:{parent}.
        # The ZSCORE rides in the pipeline: a command, but no round trip.
        assert (
            _metric_value(
                metrics_text,
                "metadata_job_store_storage_operations_total",
                redis_labels,
            )
            == 5.0
        )
        assert (
            _metric_value(
                metrics_text,
                "metadata_job_store_storage_operations_total",
                {"operation": "get_job", "storage_type": "redis"},
            )
            == 1.0
        )
        assert (
            _metric_value(
                metrics_text,
                "metadata_job_store_storage_operations_total",
                {"operation": "update_job_status", "storage_type": "redis"},
            )
            == 7.0
        )
        assert (
            _metric_value(
                metrics_text,
                "metadata_job_store_storage_operations_total",
                {"operation": "list_active_jobs", "storage_type": "redis"},
            )
            == 4.0
        )
    finally:
        monkeypatch.setattr(batch_metastore, "p_metastore", None)
        shutdown_metrics()


@pytest.mark.asyncio
async def test_status_copy_worker_id_encoding_is_reversible(monkeypatch):
    store = FakeMetastore()
    monkeypatch.setattr(batch_metastore, "p_metastore", store)

    job = BatchJob.new_local(spec=_spec(), request_count=1)
    assert job.job_id is not None
    job.status.state = BatchJobState.IN_PROGRESS
    job.status.status_copies = {
        "cluster-a/default/workload-1": BatchJobStatusCopy(
            state=BatchJobState.IN_PROGRESS,
            updated=True,
        )
    }

    await batch_metastore.put_batch_job(job.job_id, job)

    status_copy_keys = [
        key
        for key in store.objects
        if key.startswith(f"batchstatus_copies:{job.job_id}/")
    ]
    assert status_copy_keys == [
        f"batchstatus_copies:{job.job_id}/cluster-a%2Fdefault%2Fworkload-1"
    ]

    loaded = await batch_metastore.get_batch_job(job.job_id)

    assert loaded is not None
    assert loaded.status.status_copies is not None
    assert list(loaded.status.status_copies) == ["cluster-a/default/workload-1"]
    assert (
        batch_metastore._normalize_status_copy_worker_id("cluster-a/default/workload-1")
        == "cluster-a%2Fdefault%2Fworkload-1"
    )
    assert (
        batch_metastore._decode_status_copy_worker_id(
            "cluster-a%2Fdefault%2Fworkload-1"
        )
        == "cluster-a/default/workload-1"
    )


@pytest.mark.asyncio
async def test_job_store_update_persists_and_fires_updated(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []
    updated_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    async def updated_handler(old_job, new_job):
        updated_jobs.append((old_job, new_job))
        return True

    store.on_job_committed(committed_handler)
    store.on_job_updated(updated_handler)

    await store.submit_job("session-1", _spec())
    job = committed_jobs[0].model_copy(deep=True)
    job.status.temp_output_file_id = "temp-output"

    await store.update_job_status(job)

    assert len(updated_jobs) == 1
    old_job, new_job = updated_jobs[0]
    assert old_job.job_id == job.job_id
    assert new_job.job_id == job.job_id
    assert old_job.status.temp_output_file_id is None
    assert new_job.status.temp_output_file_id == "temp-output"

    persisted_job = await store.get_job(job.job_id, force_reload=True)
    assert persisted_job is not None
    assert persisted_job.status.temp_output_file_id == "temp-output"


@pytest.mark.asyncio
async def test_refresh_does_not_apply_older_resource_version(
    fake_metastore, monkeypatch
):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    current_job = BatchJob.new_local(spec=_spec())
    current_job.status.state = BatchJobState.IN_PROGRESS
    current_job.metadata.resource_version = "5"
    current_job.status.output_file_id = "output"
    current_job.status.error_file_id = "error"
    current_job.status.temp_output_file_id = "temp-output"
    current_job.status.temp_error_file_id = "temp-error"
    stale_job = current_job.model_copy(deep=True)
    stale_job.metadata.resource_version = "4"
    stale_job.status.output_file_id = None
    stale_job.status.error_file_id = None
    stale_job.status.temp_output_file_id = None
    stale_job.status.temp_error_file_id = None
    published_updates = []

    async def list_stale_recovery_jobs():
        return [stale_job]

    async def updated_handler(old_job, new_job):
        published_updates.append((old_job, new_job))
        return True

    monkeypatch.setattr(store, "_list_active_jobs", list_stale_recovery_jobs)
    store.active_jobs[current_job.job_id] = current_job
    store._monitored_job_snapshots[current_job.job_id] = current_job.model_copy(
        deep=True
    )
    store.on_job_updated(updated_handler)

    await store.refresh()

    assert published_updates == []
    assert store.active_jobs[current_job.job_id].metadata.resource_version == "5"
    assert store.active_jobs[current_job.job_id].status.output_file_id == "output"
    assert (
        store._monitored_job_snapshots[current_job.job_id].metadata.resource_version
        == "5"
    )


@pytest.mark.asyncio
async def test_job_store_delete_removes_from_metastore_and_fires_deleted(
    fake_metastore,
):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []
    deleted_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    async def deleted_handler(job):
        deleted_jobs.append(job)
        return True

    store.on_job_committed(committed_handler)
    store.on_job_deleted(deleted_handler)

    await store.submit_job("session-1", _spec())
    job = committed_jobs[0]

    await store.delete_job(job)

    assert len(deleted_jobs) == 1
    assert deleted_jobs[0].job_id == job.job_id
    assert await store.get_job(job.job_id, force_reload=True) is None
    assert await store.list_jobs() == []


@pytest.mark.asyncio
async def test_job_store_delete_updates_oldest_unfinished_marker(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)

    await store.submit_job("session-1", _spec("input-1"))
    await store.submit_job("session-2", _spec("input-2"))

    listed_jobs = await store.list_jobs()
    oldest_job = min(listed_jobs, key=lambda job: job.status.created_at)
    expected_next_oldest = max(listed_jobs, key=lambda job: job.status.created_at)

    await store.delete_job(oldest_job)

    assert (
        await batch_metastore.get_oldest_unfinished_job_created_at()
        == expected_next_oldest.status.created_at
    )


@pytest.mark.asyncio
async def test_job_store_submit_update_list_and_delete(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []
    updated_jobs = []
    deleted_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    async def updated_handler(old_job, new_job):
        updated_jobs.append((old_job, new_job))
        return True

    async def deleted_handler(job):
        deleted_jobs.append(job)
        return True

    store.on_job_committed(committed_handler)
    store.on_job_updated(updated_handler)
    store.on_job_deleted(deleted_handler)

    older_spec = _spec("input-1")
    newer_spec = _spec("input-2")

    await store.submit_job("session-1", older_spec)
    await store.submit_job("session-2", newer_spec)

    first_job = committed_jobs[0]
    second_job = committed_jobs[1]
    listed_jobs = await store.list_jobs()

    assert len(committed_jobs) == 2
    assert {job.session_id for job in listed_jobs} == {"session-1", "session-2"}
    assert (await store.get_job(first_job.job_id)).session_id == "session-1"

    ready_job = (await store.get_job(first_job.job_id)).model_copy(deep=True)
    ready_job.status.temp_output_file_id = "temp-output"
    await store.update_job_ready(ready_job)

    finalized_job = (await store.get_job(first_job.job_id)).model_copy(deep=True)
    finalized_job.status.state = BatchJobState.FINALIZED
    await store.update_job_status(finalized_job)

    persisted_job = await store.get_job(first_job.job_id)
    assert persisted_job.status.temp_output_file_id == "temp-output"
    assert persisted_job.status.state == BatchJobState.FINALIZED
    assert persisted_job.metadata.resource_version == "3"
    assert updated_jobs[-1][0].metadata.resource_version == "2"
    assert updated_jobs[-1][1].metadata.resource_version == "3"

    await store.delete_job(second_job)

    assert await store.get_job(second_job.job_id) is None
    assert deleted_jobs[0].job_id == second_job.job_id


@pytest.mark.asyncio
async def test_batch_metastore_list_metastore_keys_supports_pagination(fake_metastore):
    store, _ = fake_metastore
    JobStore(storage_type=StorageType.LOCAL)

    for suffix in ("001", "002", "003"):
        await store.put_object(f"batchjob/{suffix}", "{}")

    first_page, next_token = await batch_metastore.list_metastore_keys(
        "batchjob/", delimiter="/", limit=2
    )
    second_page, final_token = await batch_metastore.list_metastore_keys(
        "batchjob/", delimiter="/", limit=2, continuation_token=next_token
    )

    assert first_page == ["batchjob/001", "batchjob/002"]
    assert next_token == "2"
    assert second_page == ["batchjob/003"]
    assert final_token is None


@pytest.mark.asyncio
async def test_batch_metastore_list_batch_jobs_supports_pagination(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)

    for index in range(3):
        spec = _spec(f"input-{index}")
        await store.submit_job(f"session-{index}", spec)

    first_page = await batch_metastore.list_batch_jobs(limit=2)
    second_page = await batch_metastore.list_batch_jobs(
        after=first_page[-1].job_id,
        limit=2,
    )

    combined_ids = {
        job.job_id for job in first_page + second_page if job.job_id is not None
    }

    assert len(first_page) == 2
    assert len(second_page) == 1
    assert len(combined_ids) == 3


@pytest.mark.asyncio
async def test_batch_metastore_list_batch_jobs_prefers_cached_jobs(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)

    await store.submit_job("session-1", _spec())
    job = (await store.list_jobs())[0]

    cached_job = job.model_copy(deep=True)
    cached_job.status.temp_output_file_id = "cached-output"
    store.active_jobs[job.job_id] = cached_job

    jobs = await batch_metastore.list_batch_jobs(
        limit=1,
        cached_job_getter=store.active_jobs.get,
    )

    assert jobs[0].status.temp_output_file_id == "cached-output"


@pytest.mark.asyncio
async def test_job_store_list_jobs_prefers_active_jobs(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)

    await store.submit_job("session-1", _spec())
    job = (await store.list_jobs())[0]

    cached_job = job.model_copy(deep=True)
    cached_job.status.temp_output_file_id = "cached-output"
    store.active_jobs[job.job_id] = cached_job

    listed_jobs = await store.list_jobs()

    assert listed_jobs[0].status.temp_output_file_id == "cached-output"


@pytest.mark.asyncio
async def test_job_store_start_bootstraps_unfinished_jobs(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    store.on_job_committed(committed_handler)

    running_spec = _spec("input-1")
    finished_spec = _spec("input-2")

    await store.submit_job("session-running", running_spec)
    running_job = committed_jobs.pop()
    running_job.status.state = BatchJobState.IN_PROGRESS
    await store.update_job_status(running_job)

    await store.submit_job("session-finished", finished_spec)
    finished_job = committed_jobs.pop()
    finished_job.status.state = BatchJobState.FINALIZED
    await store.update_job_status(finished_job)

    restarted_store = JobStore(storage_type=StorageType.LOCAL)
    restarted_commits = []

    async def restarted_committed_handler(job):
        restarted_commits.append(job)
        return True

    restarted_store.on_job_committed(restarted_committed_handler)
    restarted_store._refresh_interval_seconds = 3600

    await restarted_store.start()
    await restarted_store.stop()

    assert (
        await batch_metastore.get_oldest_unfinished_job_created_at()
        == running_job.status.created_at
    )
    assert [job.job_id for job in restarted_commits] == [running_job.job_id]


@pytest.mark.asyncio
async def test_job_store_start_replays_unfinished_expired_jobs(fake_metastore):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    committed_jobs = []

    async def committed_handler(job):
        committed_jobs.append(job)
        return True

    store.on_job_committed(committed_handler)

    await store.submit_job("session-expired", _spec("input-expired"))
    expired_job = committed_jobs.pop()
    expired_job.status.add_condition(
        Condition(
            type=ConditionType.EXPIRED,
            status=ConditionStatus.TRUE,
            lastTransitionTime=expired_job.status.created_at,
        )
    )
    await store.update_job_status(expired_job)

    restarted_store = JobStore(storage_type=StorageType.LOCAL)
    restarted_commits = []

    async def restarted_committed_handler(job):
        restarted_commits.append(job)
        return True

    restarted_store.on_job_committed(restarted_committed_handler)
    restarted_store._refresh_interval_seconds = 3600

    await restarted_store.start()
    await restarted_store.stop()

    assert [job.job_id for job in restarted_commits] == [expired_job.job_id]
    assert expired_job.job_id in restarted_store.active_jobs
    assert (
        restarted_store.active_jobs[expired_job.job_id].status.condition
        == ConditionType.EXPIRED
    )


@pytest.mark.asyncio
async def test_job_store_active_job_listing_stops_after_oldest_unfinished_marker(
    fake_metastore, monkeypatch
):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    jobs: list[BatchJob] = []
    for index in range(25):
        spec = _spec(f"input-{index}")
        job = BatchJob.new_local(spec=spec)
        job.session_id = f"session-{index}"
        jobs.append(job)
    jobs.sort(key=lambda job: job.status.created_at, reverse=True)
    first_page = jobs[:20]
    second_page = jobs[20:]
    for job in first_page[3:]:
        job.status.state = BatchJobState.FINALIZED
    for job in second_page:
        job.status.state = BatchJobState.FINALIZED
    oldest_unfinished = min(job.status.created_at for job in first_page[:3])
    await batch_metastore.set_oldest_unfinished_job_created_at(oldest_unfinished)

    async def fake_list_jobs(after=None, limit=JobEntityManager.DEFAULT_JOB_PAGE_LIMIT):
        del limit
        if after is None:
            return first_page
        if after == first_page[-1].job_id:
            return second_page
        return []

    monkeypatch.setattr(store, "list_jobs", fake_list_jobs)

    active_jobs = await store._list_active_jobs()

    assert [job.job_id for job in active_jobs] == [job.job_id for job in first_page[:3]]


@pytest.mark.asyncio
async def test_job_store_active_job_listing_does_not_stop_early_without_time_ordering(
    fake_metastore, monkeypatch
):
    _, _ = fake_metastore
    store = JobStore(storage_type=StorageType.LOCAL)
    jobs: list[BatchJob] = []
    for index in range(25):
        spec = _spec(f"input-{index}")
        job = BatchJob.new_local(spec=spec)
        job.session_id = f"session-{index}"
        jobs.append(job)
    jobs.sort(key=lambda job: job.status.created_at, reverse=True)
    unfinished_jobs = jobs[:3]
    for job in jobs[3:]:
        job.status.state = BatchJobState.FINALIZED
    oldest_unfinished = min(job.status.created_at for job in unfinished_jobs)

    first_page = jobs[:2] + jobs[3:20] + [jobs[-1]]
    second_page = [jobs[2]] + jobs[22:24]

    async def fake_list_jobs(after=None, limit=JobEntityManager.DEFAULT_JOB_PAGE_LIMIT):
        del limit
        if after is None:
            return first_page
        if after == first_page[-1].job_id:
            return second_page
        return []

    monkeypatch.setattr(store, "list_jobs", fake_list_jobs)
    monkeypatch.setattr(
        store,
        "_supports_created_at_desc_job_ordering",
        lambda: False,
    )

    active_jobs = await store._list_active_job_impl(oldest_unfinished)

    assert [job.job_id for job in active_jobs] == [job.job_id for job in jobs[:3]]


def test_batch_metastore_initialize_errors_for_unsupported_ordering_backend():
    with pytest.raises(
        ValueError,
        match="List ordering created_at_desc is not supported by s3 storage",
    ):
        batch_metastore.initialize_batch_metastore(
            StorageType.S3,
            {"bucket_name": "test-bucket"},
        )

    with pytest.raises(
        ValueError,
        match="List ordering created_at_desc is not supported by tos storage",
    ):
        batch_metastore.initialize_batch_metastore(
            StorageType.TOS,
            {
                "bucket_name": "test-bucket",
                "access_key": "key",
                "secret_key": "secret",
                "endpoint": "http://example.com",
                "region": "cn-beijing",
            },
        )


def test_batch_metastore_initialize_merges_config_and_defaults_ordering(
    monkeypatch, tmp_path
):
    monkeypatch.setenv("STORAGE_LOCAL_PATH", str(tmp_path))
    monkeypatch.setattr(batch_metastore, "p_metastore", None)

    config = StorageConfig(max_retries=11)
    batch_metastore.initialize_batch_metastore(
        StorageType.LOCAL,
        {"config": config},
    )

    assert batch_metastore.p_metastore is not None
    assert batch_metastore.p_metastore.config.max_retries == 11
    assert (
        batch_metastore.p_metastore.get_list_ordering()
        == StorageListOrdering.CREATED_AT_DESC
    )
    assert config.list_ordering is None
