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
import json
import os
import subprocess
import sys
from datetime import datetime
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest

from aibrix.batch.job_entity import (
    BatchJob,
    BatchJobError,
    BatchJobErrorCode,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    ObjectMeta,
    TypeMeta,
)
from aibrix.batch.worker import BatchWorker, SingleJobRunner, worker_main
from aibrix.context.infra import InfrastructureContext


@pytest.mark.parametrize("has_endpoint", [True, False])
def test_worker_resolves_azure_endpoint_after_secret_injection(
    monkeypatch, has_endpoint
):
    from aibrix import envs
    from aibrix.batch import worker as worker_module
    from aibrix.storage import StorageType

    original = (
        "AccountName=test;AccountKey=test-value;BlobEndpoint=http://metadata.example;"
    )
    monkeypatch.setattr(envs, "STORAGE_AZURE_CONNECTION_STRING", original)
    monkeypatch.setattr(worker_module.settings, "STORAGE_TYPE", StorageType.AZURE)
    if has_endpoint:
        monkeypatch.setenv("WORKER_STORAGE_AZURE_ACCOUNT_URL", "http://worker.example/")
    else:
        monkeypatch.delenv("WORKER_STORAGE_AZURE_ACCOUNT_URL", raising=False)
    captured = {}

    def initialize(storage_type, params):
        captured.update(params)

    monkeypatch.setattr(worker_module._storage, "initialize_batch_storage", initialize)
    monkeypatch.setattr(
        worker_module._storage, "initialize_batch_metastore", lambda _: None
    )
    worker_module.initialize_worker_storage()
    if has_endpoint:
        assert captured["connection_string"] == (
            "AccountName=test;AccountKey=test-value;BlobEndpoint=http://worker.example;"
        )
    else:
        assert captured == {}
    assert envs.STORAGE_AZURE_CONNECTION_STRING == original


def _make_job(state: BatchJobState) -> BatchJob:
    job = BatchJob(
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
        status=BatchJobStatus(jobID="job-1", state=state, createdAt=datetime.now()),
    )
    return job


def test_load_job_from_env_restores_aibrix_client(monkeypatch):
    monkeypatch.setenv("JOB_NAME", "batch-job")
    monkeypatch.setenv("JOB_NAMESPACE", "default")
    monkeypatch.setenv("JOB_UID", "job-1")
    monkeypatch.setenv("BATCH_INPUT_FILE_ID", "file-1")
    monkeypatch.setenv("BATCH_ENDPOINT", "/v1/chat/completions")
    monkeypatch.setenv("BATCH_OUTPUT_FILE_ID", "out")
    monkeypatch.setenv("BATCH_TEMP_OUTPUT_FILE_ID", "tmp-out")
    monkeypatch.setenv("BATCH_ERROR_FILE_ID", "err")
    monkeypatch.setenv("BATCH_TEMP_ERROR_FILE_ID", "tmp-err")
    monkeypatch.setenv("LLM_READY_ENDPOINT", "http://localhost:8000/health")
    monkeypatch.setenv(
        "BATCH_AIBRIX",
        json.dumps(
            {
                "client": {
                    "max_concurrency": 64,
                    "adaptive_concurrency": True,
                    "adaptive_max_factor": 8,
                    "retry_policy": {"max_retries": 5},
                }
            }
        ),
    )

    job = BatchWorker().load_job_from_env()

    assert job.spec.aibrix is not None
    assert job.spec.aibrix.client is not None
    assert job.spec.aibrix.client.max_concurrency == 64
    assert job.spec.aibrix.client.retry_policy is not None
    assert job.spec.aibrix.client.retry_policy.max_retries == 5


@pytest.mark.asyncio
async def test_single_job_runner_marks_failed_and_done():
    # IN_PROGRESS -> FINALIZING on failure, recording the error.
    runner = SingleJobRunner(_make_job(BatchJobState.IN_PROGRESS))
    failed = await runner.mark_job_failed(
        "job-1", BatchJobError(code=BatchJobErrorCode.UNKNOWN_ERROR, message="boom")
    )
    assert failed.status.state == BatchJobState.FINALIZING
    assert failed.status.errors and failed.status.errors[0].message == "boom"

    # FINALIZING -> FINALIZED on done.
    finalizing_job = _make_job(BatchJobState.FINALIZING)
    runner2 = SingleJobRunner(finalizing_job)
    done = await runner2.mark_job_done(finalizing_job)
    assert done.status.state == BatchJobState.FINALIZED

    # get_job resolves by id only.
    assert (await runner2.get_job("job-1")) is not None
    assert (await runner2.get_job("missing")) is None


@pytest.mark.asyncio
async def test_run_returns_failure_when_execution_fails(monkeypatch):
    worker = BatchWorker()
    worker.llm_engine_base_url = "http://localhost:8000"
    batch_job = _make_job(BatchJobState.IN_PROGRESS)

    monkeypatch.setattr(worker, "load_job_from_env", lambda: batch_job)
    monkeypatch.setattr(
        worker, "wait_for_in_progress", AsyncMock(return_value=batch_job)
    )
    worker.health_checker = SimpleNamespace(wait_for_ready=AsyncMock(return_value=True))

    from aibrix.batch import worker as worker_module

    # The single-job execution raises; run() must swallow it and return 1.
    failing_driver = SimpleNamespace(
        execute=AsyncMock(side_effect=RuntimeError("boom"))
    )
    monkeypatch.setattr(worker_module, "SingleJobRunner", lambda job: object())
    monkeypatch.setattr(worker_module, "GatewayEndpointSource", lambda url: object())
    monkeypatch.setattr(worker_module, "ExternalRuntime", lambda src: object())
    monkeypatch.setattr(
        worker_module,
        "BaseJobDriver",
        lambda _context, runner, runtime, **kwargs: failing_driver,
    )

    result = await worker.run()

    assert result == 1
    failing_driver.execute.assert_awaited_once()


@pytest.mark.asyncio
async def test_run_constructs_driver_in_worker_mode(monkeypatch):
    """The worker pod builds its driver in worker_mode: it dispatches and writes
    output parts and per-request done markers, but does not finalize. Aggregating
    the markers is the metadata service's job; finalizing here would consume them
    and the coordinator would then overwrite the output with zero counts (#2263)."""
    worker = BatchWorker()
    worker.llm_engine_base_url = "http://localhost:8000"
    batch_job = _make_job(BatchJobState.IN_PROGRESS)

    monkeypatch.setattr(worker, "load_job_from_env", lambda: batch_job)
    monkeypatch.setattr(
        worker, "wait_for_in_progress", AsyncMock(return_value=batch_job)
    )
    worker.health_checker = SimpleNamespace(wait_for_ready=AsyncMock(return_value=True))

    from aibrix.batch import worker as worker_module

    captured: dict = {}

    def _capture_driver(context, runner, runtime, **kwargs):
        captured["context"] = context
        captured.update(kwargs)
        return SimpleNamespace(execute=AsyncMock(return_value=None))

    monkeypatch.setattr(worker_module, "SingleJobRunner", lambda job: object())
    monkeypatch.setattr(worker_module, "GatewayEndpointSource", lambda url: object())
    monkeypatch.setattr(worker_module, "ExternalRuntime", lambda src: object())
    monkeypatch.setattr(worker_module, "BaseJobDriver", _capture_driver)

    result = await worker.run()

    assert result == 0
    assert isinstance(captured.get("context"), InfrastructureContext)
    assert captured.get("worker_mode") is True


@pytest.mark.asyncio
async def test_worker_main_returns_failure_and_kills_engine(monkeypatch):
    loop = asyncio.get_running_loop()
    monkeypatch.setattr(loop, "add_signal_handler", lambda *args, **kwargs: None)

    fake_worker = SimpleNamespace(run=AsyncMock(return_value=1))
    killed = []

    from aibrix.batch import worker as worker_module

    monkeypatch.setattr(worker_module, "initialize_worker_storage", lambda: None)
    monkeypatch.setattr(worker_module, "BatchWorker", lambda: fake_worker)
    monkeypatch.setattr(worker_module, "kill_llm_engine", lambda: killed.append(True))

    result = await worker_main()

    assert result == 1
    assert killed == [True]


@pytest.mark.skipif(
    not os.path.exists("/proc/self/environ"), reason="reads /proc/<pid>/environ"
)
def test_kill_llm_engine_stops_the_engine_of_an_older_job(monkeypatch):
    """An older metadata service runs the mock engine in a container that shares
    the worker's process namespace, so the worker sees it like this process."""
    from aibrix.batch import worker as worker_module

    engine = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(60)"],
        env={**os.environ, "WORKER_VICTIM": "1"},
    )
    signalled = []
    run = subprocess.run

    def scan_engine_only(command, **kwargs):
        # Leave out other processes on this host that set WORKER_VICTIM.
        *shell, script = command
        assert "/proc/*/environ" in script
        script = script.replace("/proc/*/environ", f"/proc/{engine.pid}/environ")
        return run([*shell, script], **kwargs)

    try:
        with monkeypatch.context() as patch:
            patch.setattr(worker_module.subprocess, "run", scan_engine_only)
            patch.setattr(
                worker_module.os, "kill", lambda pid, sig: signalled.append(pid)
            )
            worker_module.kill_llm_engine()
    finally:
        engine.kill()
        engine.wait()
    assert signalled == [engine.pid]


@pytest.mark.asyncio
async def test_worker_main_initializes_storage_and_metastore(monkeypatch, tmp_path):
    """The worker runs in its own pod, so nothing else initializes the batch
    storage and metastore singletons there. worker_main must do it before the
    worker reads input or writes output."""
    loop = asyncio.get_running_loop()
    monkeypatch.setattr(loop, "add_signal_handler", lambda *args, **kwargs: None)

    from aibrix.batch import worker as worker_module
    from aibrix.batch.storage import batch_metastore, batch_storage
    from aibrix.metadata.setting import settings
    from aibrix.storage import StorageType

    # Start from a fresh process state, as in a newly started worker pod.
    monkeypatch.setattr(batch_storage, "p_storage", None)
    monkeypatch.setattr(batch_metastore, "p_metastore", None)
    monkeypatch.setattr(settings, "STORAGE_TYPE", StorageType.LOCAL)
    monkeypatch.setattr(settings, "METASTORE_TYPE", StorageType.LOCAL)
    monkeypatch.setenv("STORAGE_LOCAL_PATH", str(tmp_path))

    seen: dict = {}

    async def _run():
        seen["storage"] = batch_storage.p_storage
        seen["metastore"] = batch_metastore.p_metastore
        return 0

    monkeypatch.setattr(worker_module, "BatchWorker", lambda: SimpleNamespace(run=_run))
    monkeypatch.setattr(worker_module, "kill_llm_engine", lambda: None)

    result = await worker_main()

    assert result == 0
    assert seen["storage"] is not None
    assert seen["metastore"] is not None


@pytest.mark.asyncio
async def test_worker_main_signal_cancels_execution(monkeypatch):
    from aibrix.batch import worker as worker_module

    loop = asyncio.get_running_loop()
    handlers = {}
    monkeypatch.setattr(
        loop,
        "add_signal_handler",
        lambda sig, cb, *args: handlers.update({sig: (cb, args)}),
    )
    monkeypatch.setattr(worker_module, "initialize_worker_storage", lambda: None)
    started = asyncio.Event()
    cancelled = asyncio.Event()

    async def run():
        started.set()
        try:
            await asyncio.Future()
        finally:
            cancelled.set()

    monkeypatch.setattr(worker_module, "BatchWorker", lambda: SimpleNamespace(run=run))
    task = asyncio.create_task(worker_main())
    await started.wait()
    cb, args = handlers[worker_module.signal.SIGTERM]
    cb(*args)
    assert await task == 1
    assert cancelled.is_set()


@pytest.mark.asyncio
async def test_worker_main_storage_initialization_failure(monkeypatch):
    from aibrix.batch import worker as worker_module

    monkeypatch.setattr(
        asyncio.get_running_loop(), "add_signal_handler", lambda *args: None
    )

    def fail():
        raise ValueError("Storage unavailable")

    monkeypatch.setattr(worker_module, "initialize_worker_storage", fail)
    assert await worker_main() == 1


_FILE_ID_ENVS = {
    "BATCH_OUTPUT_FILE_ID": "out",
    "BATCH_TEMP_OUTPUT_FILE_ID": "tmp-out",
    "BATCH_ERROR_FILE_ID": "err",
    "BATCH_TEMP_ERROR_FILE_ID": "tmp-err",
}


def _set_base_job_env(monkeypatch):
    monkeypatch.setenv("JOB_NAME", "batch-job")
    monkeypatch.setenv("JOB_NAMESPACE", "default")
    monkeypatch.setenv("JOB_UID", "job-1")
    monkeypatch.setenv("BATCH_INPUT_FILE_ID", "file-1")
    monkeypatch.setenv("BATCH_ENDPOINT", "/v1/chat/completions")


def test_load_job_from_env_treats_empty_file_ids_as_missing(monkeypatch):
    """The downward API renders a missing pod annotation as an empty string.
    Empty file IDs must not make the job look prepared."""
    _set_base_job_env(monkeypatch)
    for name in _FILE_ID_ENVS:
        monkeypatch.setenv(name, "")

    job = BatchWorker().load_job_from_env()

    assert job.status.state == BatchJobState.CREATED
    assert job.status.output_file_id is None
    assert job.status.temp_output_file_id is None
    assert job.status.error_file_id is None
    assert job.status.temp_error_file_id is None


@pytest.fixture
def local_metastore(monkeypatch, tmp_path):
    from aibrix.batch.storage import batch_metastore
    from aibrix.storage import StorageType

    monkeypatch.setattr(batch_metastore, "p_metastore", None)
    monkeypatch.setenv("STORAGE_LOCAL_PATH", str(tmp_path))
    batch_metastore.initialize_batch_metastore(StorageType.LOCAL)
    return batch_metastore


def _prepared_job() -> BatchJob:
    job = _make_job(BatchJobState.IN_PROGRESS)
    job.status.output_file_id = "out"
    job.status.temp_output_file_id = "tmp-out"
    job.status.error_file_id = "err"
    job.status.temp_error_file_id = "tmp-err"
    return job


def _fast_worker() -> BatchWorker:
    worker = BatchWorker()
    worker.metastore_poll_interval = 0.01
    return worker


@pytest.mark.asyncio
async def test_wait_for_in_progress_reads_file_ids_from_metastore(local_metastore):
    await local_metastore.put_batch_job("job-1", _prepared_job())

    job = await _fast_worker().wait_for_in_progress(
        _make_job(BatchJobState.CREATED), max_wait=5
    )

    assert job.status.state == BatchJobState.IN_PROGRESS
    assert job.status.output_file_id == "out"
    assert job.status.temp_output_file_id == "tmp-out"
    assert job.status.error_file_id == "err"
    assert job.status.temp_error_file_id == "tmp-err"


@pytest.mark.asyncio
async def test_wait_for_in_progress_polls_until_files_are_prepared(local_metastore):
    # The stored job exists before its output files are prepared.
    await local_metastore.put_batch_job("job-1", _make_job(BatchJobState.IN_PROGRESS))

    async def _prepare_later():
        await asyncio.sleep(0.1)
        await local_metastore.put_batch_job("job-1", _prepared_job())

    preparer = asyncio.create_task(_prepare_later())
    job = await _fast_worker().wait_for_in_progress(
        _make_job(BatchJobState.CREATED), max_wait=5
    )
    await preparer

    assert job.status.state == BatchJobState.IN_PROGRESS
    assert job.status.output_file_id == "out"
    assert job.status.temp_error_file_id == "tmp-err"


@pytest.mark.asyncio
async def test_wait_for_in_progress_times_out_without_prepared_files(local_metastore):
    job = await _fast_worker().wait_for_in_progress(
        _make_job(BatchJobState.CREATED), max_wait=0.1
    )

    assert job.status.state == BatchJobState.CREATED
    assert job.status.output_file_id is None


@pytest.mark.asyncio
async def test_wait_for_in_progress_times_out_when_metastore_read_hangs(monkeypatch):
    """A metastore read that never returns must not outlive max_wait."""
    read_started = asyncio.Event()

    async def _hang(_job_id):
        read_started.set()
        await asyncio.Event().wait()

    monkeypatch.setattr("aibrix.batch.worker.get_batch_job", _hang)

    job = await asyncio.wait_for(
        _fast_worker().wait_for_in_progress(
            _make_job(BatchJobState.CREATED), max_wait=0.1
        ),
        timeout=5,
    )

    assert read_started.is_set()
    assert job.status.state == BatchJobState.CREATED


@pytest.mark.asyncio
async def test_wait_for_in_progress_stops_when_job_already_finished(local_metastore):
    await local_metastore.put_batch_job("job-1", _make_job(BatchJobState.FINALIZED))

    job = await asyncio.wait_for(
        _fast_worker().wait_for_in_progress(
            _make_job(BatchJobState.CREATED), max_wait=60
        ),
        timeout=5,
    )

    assert job.status.state == BatchJobState.CREATED
