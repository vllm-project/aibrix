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

"""Stop the driver at each step of finalization and cleanup, then restart.

After the restart the job must complete with the output it would have had
without the stop, and the reclaimer must leave no staging data, done keys or
cleanup marker behind (#3583).
"""

import asyncio
import hashlib
import json
import threading

import pytest

import aibrix.batch.storage as batch_storage_pkg
import aibrix.batch.storage.adapter as adapter_module
import aibrix.batch.storage.batch_metastore as metastore
import aibrix.batch.storage.batch_storage as batch_storage
from aibrix.batch import job_data_reclaimer
from aibrix.batch.batch_manager import BatchManager
from aibrix.batch.client.engine import DispatchEngine
from aibrix.batch.client.errors import InferenceError, InferenceErrorCode
from aibrix.batch.job_entity import BatchJobState
from aibrix.storage.base import BaseStorage
from aibrix.storage.base2 import BaseStorage2
from tests.batch.conftest import (
    build_e2e_test_app,
    create_batch_job,
    create_test_client,
    select_e2e_backends,
    upload_batch_input_file,
)
from tests.batch.test_e2e_abnormal_job_behavior import (
    close_test_client_after_driver_crash,
    wait_for_status,
)

N_REQUESTS = 6
FAILED_INDEX = 2

STOP_POINTS = [
    "during_output_assembly",
    "after_output_file",
    "after_error_file",
    "after_marker",
    "after_terminal_save",
    "during_staging_metadata_delete",
    "during_done_key_delete",
    "before_marker_delete",
]


def pytest_generate_tests(metafunc):
    select_e2e_backends(metafunc, [], default_backend="local_metastore_job")


def _stop_driver_loop(app) -> None:
    """Stop the driver's event loop where it is, like a process exit."""
    loop = app.state.batch_driver._async_thread_loop.loop
    loop.call_soon_threadsafe(loop.set_exception_handler, lambda *_: None)
    loop.call_soon_threadsafe(loop.stop)
    raise asyncio.CancelledError("driver stopped by test")


async def _leftovers(app, job_id, stored=None):
    async def collect():
        nonlocal stored
        if stored is None:
            stored = await metastore.get_stored_batch_job(job_id)
        storage = batch_storage.p_storage.storage
        staged = []
        for upload_id in (
            stored.status.temp_output_file_id,
            stored.status.temp_error_file_id,
        ):
            if upload_id and (
                await storage.has_staged_objects(upload_id)
                or await storage.object_exists(storage._multipart_upload_key(upload_id))
            ):
                staged.append(upload_id)
        done_keys = await metastore.list_metastore_all_keys(f"batch:{job_id}:done/")
        markers, header_listed = await metastore.list_gc_markers()
        return {
            "staged": staged,
            "done_keys": len(done_keys),
            "marker": job_id in markers,
            "header_listed": header_listed,
        }

    return await app.state.batch_driver.run_coroutine(collect())


async def _wait_until_clean(app, job_id):
    clean = {"staged": [], "done_keys": 0, "marker": False, "header_listed": True}
    left = None
    for _ in range(40):
        left = await _leftovers(app, job_id)
        if left == clean:
            break
        await asyncio.sleep(0.1)
    return left, clean


def _file_lines(client, file_id):
    response = client.get(f"/v1/files/{file_id}/content")
    assert response.status_code == 200
    lines = [json.loads(line) for line in response.text.splitlines() if line.strip()]
    return sorted(line["custom_id"] for line in lines), response.content


@pytest.mark.asyncio
@pytest.mark.batch_driver_stand_alone
@pytest.mark.parametrize("failures", [0, 1], ids=["no-failures", "one-failure"])
@pytest.mark.parametrize("stop_point", STOP_POINTS)
async def test_finalize_completes_after_driver_stops(
    e2e_test_app, test_backend, request, tmp_path, monkeypatch, stop_point, failures
):
    monkeypatch.setattr(job_data_reclaimer, "GC_SWEEP_INTERVAL", 0.1)
    monkeypatch.setattr(job_data_reclaimer, "GC_RELEASE_GRACE", 0.2)
    fired = threading.Event()
    first_output = {}

    def stop_once(point):
        if stop_point == point and not fired.is_set():
            fired.set()
            _stop_driver_loop(e2e_test_app)

    original_send = DispatchEngine._send_with_failover
    original_iter = BaseStorage2._iter_prefetched_staged_parts
    original_complete = BaseStorage2.complete_multipart_upload
    original_put_marker = batch_storage_pkg.put_gc_marker
    original_delete_marker = batch_storage_pkg.delete_gc_marker
    original_mark_done = BatchManager.mark_job_done
    original_delete_staging_metadata = BaseStorage.delete_staging_metadata
    original_delete_metadata = adapter_module.delete_metadata

    async def send(self, req):
        if failures and req.ref[0] == FAILED_INDEX:
            raise InferenceError(
                InferenceErrorCode.HTTP_ERROR, "test failure", status_code=500
            )
        return await original_send(self, req)

    def iter_parts(self, upload_id, parts, staged_part_keys, **kwargs):
        async def gen():
            async for item in original_iter(
                self, upload_id, parts, staged_part_keys, **kwargs
            ):
                yield item
                if kwargs.get("local_part_provider") is None:
                    stop_once("during_output_assembly")

        return gen()

    async def complete(self, key, upload_id, parts, **kwargs):
        result = await original_complete(self, key, upload_id, parts, **kwargs)
        kind = "error" if kwargs.get("local_part_provider") is not None else "output"
        if kind == "output" and not fired.is_set():
            first_output["sha"] = hashlib.sha256(await self.get_object(key)).digest()
        stop_once(f"after_{kind}_file")
        return result

    async def put_marker(job_id):
        await original_put_marker(job_id)
        stop_once("after_marker")

    async def mark_done(self, job):
        result = await original_mark_done(self, job)
        if result.status.state == BatchJobState.FINALIZED:
            stop_once("after_terminal_save")
        return result

    async def delete_staging_metadata(self, upload_id):
        # Stops after the first of the two uploads lost its metadata.
        await original_delete_staging_metadata(self, upload_id)
        stop_once("during_staging_metadata_delete")

    async def delete_metadata(key):
        await original_delete_metadata(key)
        if key.endswith(":done/1"):
            stop_once("during_done_key_delete")

    async def delete_marker(job_id):
        stop_once("before_marker_delete")
        return await original_delete_marker(job_id)

    monkeypatch.setattr(DispatchEngine, "_send_with_failover", send)
    monkeypatch.setattr(BaseStorage2, "_iter_prefetched_staged_parts", iter_parts)
    monkeypatch.setattr(BaseStorage2, "complete_multipart_upload", complete)
    monkeypatch.setattr(batch_storage_pkg, "put_gc_marker", put_marker)
    monkeypatch.setattr(batch_storage_pkg, "delete_gc_marker", delete_marker)
    monkeypatch.setattr(BatchManager, "mark_job_done", mark_done)
    monkeypatch.setattr(BaseStorage, "delete_staging_metadata", delete_staging_metadata)
    monkeypatch.setattr(adapter_module, "delete_metadata", delete_metadata)

    client = create_test_client(e2e_test_app)
    client.__enter__()
    try:
        input_file_id = upload_batch_input_file(client, N_REQUESTS)
        batch_id = create_batch_job(client, input_file_id, test_backend=test_backend)
        for _ in range(100):
            if fired.is_set():
                break
            await asyncio.sleep(0.1)
        assert fired.is_set(), f"driver never reached {stop_point}"
    finally:
        # The stopped loop owns the reclaimer task; don't await it from here.
        e2e_test_app.state.batch_driver._reclaimer._task = None
        close_test_client_after_driver_crash(client)

    restarted = build_e2e_test_app(request, test_backend, tmp_path, monkeypatch)
    with create_test_client(restarted) as restarted_client:
        batch = await wait_for_status(
            restarted_client, batch_id, "completed", max_polls=50, poll_interval=0.1
        )
        assert batch["status"] == "completed"
        expected_errors = [f"request-{FAILED_INDEX + 1}"] if failures else []
        expected_outputs = [
            f"request-{i + 1}"
            for i in range(N_REQUESTS)
            if f"request-{i + 1}" not in expected_errors
        ]
        assert batch["request_counts"]["total"] == N_REQUESTS
        assert batch["request_counts"]["completed"] == len(expected_outputs)
        assert batch["request_counts"]["failed"] == len(expected_errors)
        output_ids, output_bytes = _file_lines(
            restarted_client, batch["output_file_id"]
        )
        assert output_ids == expected_outputs
        if "sha" in first_output:
            assert hashlib.sha256(output_bytes).digest() == first_output["sha"]
        if failures:
            error_ids, _ = _file_lines(restarted_client, batch["error_file_id"])
            assert error_ids == expected_errors

        left, clean = await _wait_until_clean(restarted, batch_id)
        assert left == clean


@pytest.mark.asyncio
@pytest.mark.batch_driver_stand_alone
async def test_clear_job_releases_temp_data_during_grace(
    e2e_test_app, test_backend, monkeypatch
):
    # The reclaimer must not run: clear_job deletes the doc it needs.
    monkeypatch.setattr(job_data_reclaimer, "GC_SWEEP_INTERVAL", 3600)
    monkeypatch.setattr(job_data_reclaimer, "GC_RELEASE_GRACE", 3600)
    with create_test_client(e2e_test_app) as client:
        input_file_id = upload_batch_input_file(client, N_REQUESTS)
        batch_id = create_batch_job(client, input_file_id, test_backend=test_backend)
        batch = await wait_for_status(
            client, batch_id, "completed", max_polls=50, poll_interval=0.1
        )
        assert batch["status"] == "completed"
        driver = e2e_test_app.state.batch_driver
        stored = await driver.run_coroutine(metastore.get_stored_batch_job(batch_id))
        before = await _leftovers(e2e_test_app, batch_id, stored)
        assert before["marker"] and before["done_keys"] == N_REQUESTS

        await driver.run_coroutine(driver.clear_job(batch_id))

        left = await _leftovers(e2e_test_app, batch_id, stored)
        assert left == {
            "staged": [],
            "done_keys": 0,
            "marker": False,
            "header_listed": True,
        }
