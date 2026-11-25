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

"""A finalizer that is still assembling when another one commits must not
rewrite the committed files, even when one of its part reads fails (#3583)."""

import asyncio
import hashlib
import threading

import pytest

import aibrix.batch.storage.batch_metastore as metastore
import aibrix.batch.storage.batch_storage as batch_storage
from aibrix.batch import job_data_reclaimer
from aibrix.batch.batch_manager import BatchManager
from aibrix.batch.job_driver.base import BaseJobDriver
from aibrix.storage.base2 import BaseStorage2
from aibrix.storage.local import LocalStorage
from tests.batch.conftest import (
    create_batch_job,
    create_test_client,
    select_e2e_backends,
    upload_batch_input_file,
)

N_REQUESTS = 6


def pytest_generate_tests(metafunc):
    select_e2e_backends(metafunc, [], default_backend="local_metastore_job")


async def _file_hashes(job_id):
    stored = await metastore.get_stored_batch_job(job_id)
    storage = batch_storage.p_storage.storage
    return {
        name: hashlib.sha256(
            await storage.get_object(getattr(stored.status, name))
        ).hexdigest()
        for name in ("output_file_id", "error_file_id")
    }


@pytest.mark.asyncio
@pytest.mark.batch_driver_stand_alone
async def test_late_finalizer_does_not_rewrite_committed_files(
    e2e_test_app, test_backend, monkeypatch
):
    # Keep the parts and done keys for the whole test, as inside the grace.
    monkeypatch.setattr(job_data_reclaimer, "GC_SWEEP_INTERVAL", 3600)
    monkeypatch.setattr(job_data_reclaimer, "GC_RELEASE_GRACE", 3600)
    late_paused = threading.Event()
    state: dict = {"output_iters": 0, "fail_part_read": False, "failed_reads": 0}
    returns: list[str] = []
    marked_failed: list[str] = []

    original_iter = BaseStorage2._iter_prefetched_staged_parts
    original_get_object = LocalStorage.get_object
    original_finalize_job = BaseJobDriver.finalize_job
    original_mark_failed = BatchManager.mark_job_failed

    def iter_parts(self, upload_id, parts, staged_part_keys, **kwargs):
        is_output = kwargs.get("local_part_provider") is None
        if is_output:
            state["output_iters"] += 1
        late = is_output and state["output_iters"] == 1

        async def gen():
            if late:
                # The scheduler's finalize waits here until the other commits.
                state["resume"] = asyncio.Event()
                late_paused.set()
                await state["resume"].wait()
            async for item in original_iter(
                self, upload_id, parts, staged_part_keys, **kwargs
            ):
                yield item

        return gen()

    async def get_object(self, key, *args, **kwargs):
        if state["fail_part_read"] and "/part_" in str(key):
            state["fail_part_read"] = False
            state["failed_reads"] += 1
            raise TimeoutError("injected part read timeout")
        return await original_get_object(self, key, *args, **kwargs)

    async def finalize_job(self, job):
        result = await original_finalize_job(self, job)
        returns.append(result.status.state.value)
        return result

    async def mark_job_failed(self, job_id, ex):
        marked_failed.append(job_id)
        return await original_mark_failed(self, job_id, ex)

    monkeypatch.setattr(BaseStorage2, "_iter_prefetched_staged_parts", iter_parts)
    monkeypatch.setattr(LocalStorage, "get_object", get_object)
    monkeypatch.setattr(BaseJobDriver, "finalize_job", finalize_job)
    monkeypatch.setattr(BatchManager, "mark_job_failed", mark_job_failed)

    with create_test_client(e2e_test_app) as client:
        driver = e2e_test_app.state.batch_driver
        input_file_id = upload_batch_input_file(client, N_REQUESTS)
        batch_id = create_batch_job(client, input_file_id, test_backend=test_backend)
        for _ in range(100):
            if late_paused.is_set():
                break
            await asyncio.sleep(0.1)
        assert late_paused.is_set(), "the scheduler's finalize never assembled"

        async def finalize_again():
            meta = driver.job_manager._in_progress_jobs[batch_id]
            job = await driver.job_manager.get_job(batch_id)
            return await meta.job_driver.finalize_job(job)

        committed = await driver.run_coroutine(finalize_again())
        assert committed.status.state.value == "finalized"
        committed_hashes = await driver.run_coroutine(_file_hashes(batch_id))

        # Resume the late finalizer with one failing part read: if it wrote,
        # the output would lose a line and the error file would gain one.
        state["fail_part_read"] = True
        loop = driver._async_thread_loop.loop
        loop.call_soon_threadsafe(state["resume"].set)
        for _ in range(100):
            if len(returns) >= 2:
                break
            await asyncio.sleep(0.1)
        assert returns == ["finalized", "finalized"]

        assert state["failed_reads"] == 1
        assert await driver.run_coroutine(_file_hashes(batch_id)) == committed_hashes
        assert marked_failed == []
        batch = client.get(f"/v1/batches/{batch_id}").json()
        assert batch["status"] == "completed"
        assert batch["request_counts"]["completed"] == N_REQUESTS
        assert batch["request_counts"]["failed"] == 0
