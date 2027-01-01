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
import datetime
from typing import Optional
from unittest.mock import patch

import pytest

from aibrix.batch.job_entity.batch_job import (
    BatchJob,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    ObjectMeta,
    TypeMeta,
)
from aibrix.batch.state.job_entity_manager import JobEntityManager


class _FakeJobEntityManager(JobEntityManager):
    def __init__(self, jobs: list[BatchJob]) -> None:
        super().__init__()
        self._store_jobs = jobs

    async def list_jobs(
        self, after: Optional[str] = None, limit: int = 100
    ) -> list[BatchJob]:
        if after is not None:
            return []
        return [j.model_copy(deep=True) for j in self._store_jobs]

    async def get_job(
        self, job_id: str, force_reload: bool = False
    ) -> Optional[BatchJob]:
        for j in self._store_jobs:
            if j.job_id == job_id:
                return j.model_copy(deep=True)
        return None

    async def submit_job(
        self, session_id: str, job: BatchJobSpec, request_count: int = 0
    ):
        raise NotImplementedError

    async def update_job_ready(self, job: BatchJob):
        raise NotImplementedError

    async def update_job_status(self, job: BatchJob):
        raise NotImplementedError

    async def cancel_job(self, job: BatchJob):
        raise NotImplementedError

    async def delete_job(self, job: BatchJob):
        raise NotImplementedError


def _make_job(job_id: str, resource_version: str = "1") -> BatchJob:
    return BatchJob(
        typeMeta=TypeMeta(apiVersion="v1", kind="BatchJob"),
        metadata=ObjectMeta(
            resourceVersion=resource_version,
            creationTimestamp=None,
            deletionTimestamp=None,
        ),
        spec=BatchJobSpec(
            input_file_id="file-1",
            endpoint="/v1/chat/completions",
            completion_window=86400,
        ),
        status=BatchJobStatus(
            jobID=job_id,
            state=BatchJobState.IN_PROGRESS,
            createdAt=datetime.datetime(
                2026, 12, 10, 0, 0, 0, tzinfo=datetime.timezone.utc
            ),
        ),
    )


@pytest.mark.asyncio
async def test_refresh_skips_deepcopy_and_model_dump_for_unchanged_jobs():
    job = _make_job("job-1", resource_version="1")
    mgr = _FakeJobEntityManager([job])
    updated_calls = []

    async def on_updated(old_job: BatchJob, new_job: BatchJob) -> bool:
        updated_calls.append(
            (old_job.metadata.resource_version, new_job.metadata.resource_version)
        )
        return True

    mgr.on_job_updated(on_updated)
    await mgr._bootstrap_jobs()

    # On unchanged refresh, neither BatchJob.model_copy nor BatchJob.model_dump
    # should be invoked for the monitored job comparison.
    orig_copy = BatchJob.model_copy
    copy_calls = 0
    dump_calls = 0

    def counting_copy(self, *args, **kwargs):
        nonlocal copy_calls
        copy_calls += 1
        return orig_copy(self, *args, **kwargs)

    orig_dump = BatchJob.model_dump

    def counting_dump(self, *args, **kwargs):
        nonlocal dump_calls
        dump_calls += 1
        return orig_dump(self, *args, **kwargs)

    # Return pre-built fresh copies without going through counting_copy
    fresh_list = [job.model_copy(deep=True)]
    with (
        patch.object(mgr, "_list_active_jobs", return_value=fresh_list),
        patch.object(BatchJob, "model_copy", counting_copy),
        patch.object(BatchJob, "model_dump", counting_dump),
    ):
        await mgr.refresh()

    assert copy_calls == 0
    assert dump_calls == 0
    assert updated_calls == []

    # When the job actually changes, refresh still publishes job_updated.
    mutated = _make_job("job-1", resource_version="2")
    with patch.object(mgr, "_list_active_jobs", return_value=[mutated]):
        await mgr.refresh()

    assert updated_calls == [("1", "2")]


@pytest.mark.asyncio
async def test_refresh_skips_pydantic_eq_when_same_object_identity():
    job = _make_job("job-1", resource_version="1")
    mgr = _FakeJobEntityManager([job])
    await mgr._bootstrap_jobs()

    eq_calls = 0
    orig_eq = BatchJob.__eq__

    def counting_eq(self, other):
        nonlocal eq_calls
        eq_calls += 1
        return orig_eq(self, other)

    same_obj = mgr._monitored_job_snapshots["job-1"]
    assert mgr.active_jobs["job-1"] is not same_obj
    with (
        patch.object(mgr, "_list_active_jobs", return_value=[same_obj]),
        patch.object(BatchJob, "__eq__", counting_eq),
    ):
        await mgr.refresh()

    assert eq_calls == 0
