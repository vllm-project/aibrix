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
"""K8sJobRuntime: create a suspended Job, poll it to completion (no kopf),
delete it. Exercised against a fake BatchV1Api — no real cluster."""

import asyncio
from types import SimpleNamespace

import pytest
from kubernetes import client

from aibrix.batch.job_driver.runtime.k8s_job import K8sJobHandle, K8sJobRuntime
from aibrix.batch.job_entity import (
    BatchJob,
    BatchJobEndpoint,
    BatchJobError,
    BatchJobErrorCode,
    BatchJobSpec,
)


class _FakeBatchV1Api:
    def __init__(self):
        self.created = []
        self.deleted = []
        self.conditions = []  # what read_namespaced_job_status reports
        self._existing = set()

    def create_namespaced_job(self, namespace, body):
        name = body["metadata"]["name"]
        self.created.append((namespace, body))
        self._existing.add((namespace, name))
        return body

    def add_job(self, namespace, name):
        self._existing.add((namespace, name))

    def read_namespaced_job_status(self, name, namespace):
        if (namespace, name) not in self._existing:
            raise client.ApiException(status=404)
        return SimpleNamespace(status=SimpleNamespace(conditions=self.conditions))

    def delete_namespaced_job(self, name, namespace, propagation_policy):
        del propagation_policy
        if (namespace, name) not in self._existing:
            raise client.ApiException(status=404)
        self.deleted.append(name)
        self._existing.remove((namespace, name))


class _FakeRenderer:
    def render(
        self, session_id, spec, prepared_job=None, parallelism=None, job_name=None
    ):
        return {
            "metadata": {"name": "batch-job-1", "namespace": "ns-x"},
            "spec": {"suspend": True},
        }


def _cond(type_, status="True", reason="", message=""):
    return SimpleNamespace(type=type_, status=status, reason=reason, message=message)


class _FakeCoreV1Api:
    def __init__(self, restarts=0, worker_running=False, error=None):
        self.calls = 0
        self.error = error
        exited = client.V1ContainerStateTerminated(exit_code=127)
        self.pod = SimpleNamespace(
            status=client.V1PodStatus(
                init_container_statuses=[
                    client.V1ContainerStatus(
                        name="llm-engine",
                        image="engine",
                        image_id="",
                        ready=False,
                        restart_count=restarts,
                        last_state=client.V1ContainerState(terminated=exited),
                    )
                ],
                container_statuses=[
                    client.V1ContainerStatus(
                        name="batch-worker",
                        image="worker",
                        image_id="",
                        ready=False,
                        restart_count=0,
                        state=client.V1ContainerState(
                            running=client.V1ContainerStateRunning()
                            if worker_running
                            else None
                        ),
                    )
                ],
            )
        )
        self.pods = [self.pod]

    def list_namespaced_pod(self, namespace, label_selector):
        assert (namespace, label_selector) == ("ns-x", "job-name=batch-job-1")
        self.calls += 1
        if self.error:
            raise self.error
        return SimpleNamespace(items=self.pods)


def _runtime(api, core_api=None):
    ctx = SimpleNamespace(
        batch_v1_api=api,
        core_v1_api=core_api,
        template_registry=None,
        profile_registry=None,
    )
    return K8sJobRuntime(
        ctx,
        renderer=_FakeRenderer(),
        done_timeout_seconds=2,
        poll_interval_seconds=0,
    )


def _job():
    job = BatchJob.new_local(
        BatchJobSpec(
            input_file_id="input-1",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
        )
    )
    job.session_id = "sess"
    job.status.job_id = "jid"
    return job


@pytest.mark.asyncio
async def test_provision_creates_suspended_job():
    api = _FakeBatchV1Api()
    handle = await _runtime(api)._provision(_job(), "jid")
    assert handle == K8sJobHandle(namespace="ns-x", job_name="batch-job-1")
    assert len(api.created) == 1
    namespace, body = api.created[0]
    assert namespace == "ns-x"
    assert body["spec"]["suspend"] is True


@pytest.mark.asyncio
async def test_build_runtime_ref_uses_job_handle_metadata():
    api = _FakeBatchV1Api()
    runtime = _runtime(api)
    job = _job()

    await runtime._provision(job, "jid")
    runtime_ref = runtime._build_runtime_ref(job)

    assert runtime_ref is not None
    assert runtime_ref.driver_type == "k8s-job"
    assert runtime_ref.owner_ref == "ns-x:batch-job-1"
    assert runtime_ref.reconnect_payload == {
        "namespace": "ns-x",
        "jobName": "batch-job-1",
    }


@pytest.mark.asyncio
async def test_wait_until_done_complete():
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    api.conditions = [_cond("Complete")]
    out = await _runtime(api)._wait_until_done(K8sJobHandle("ns-x", "batch-job-1"))
    assert out.succeeded is True


@pytest.mark.asyncio
async def test_wait_until_done_failed():
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    api.conditions = [_cond("Failed", reason="DeadlineExceeded", message="too slow")]
    out = await _runtime(api)._wait_until_done(K8sJobHandle("ns-x", "batch-job-1"))
    assert out.succeeded is False
    assert out.reason == "DeadlineExceeded"


@pytest.mark.asyncio
async def test_engine_that_never_starts_fails_the_batch():
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    runtime = _runtime(api, _FakeCoreV1Api(restarts=5))
    with pytest.raises(BatchJobError, match="exited 5 times .* exit code 127") as exc:
        await runtime._wait_until_done(K8sJobHandle("ns-x", "batch-job-1"))
    assert exc.value.code == BatchJobErrorCode.RESOURCE_CREATION_ERROR


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "core_api, keeps_watching",
    [
        (_FakeCoreV1Api(restarts=4), True),
        (_FakeCoreV1Api(restarts=9, worker_running=True), True),
        (_FakeCoreV1Api(error=client.ApiException(status=403)), False),
        (_FakeCoreV1Api(error=client.ApiException(status=500)), True),
        (_FakeCoreV1Api(error=ConnectionError()), True),
    ],
    ids=[
        "few-restarts",
        "worker-started",
        "no-permission",
        "server-error",
        "no-connection",
    ],
)
async def test_other_engine_states_do_not_end_the_wait(core_api, keeps_watching):
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    runtime = _runtime(api, core_api)

    async def _finish_later():
        await asyncio.sleep(0.2)
        api.conditions = [_cond("Complete")]

    finish = asyncio.create_task(_finish_later())
    out = await runtime._wait_until_done(K8sJobHandle("ns-x", "batch-job-1"))
    await finish
    assert out.succeeded is True
    assert (core_api.calls > 1) is keeps_watching


@pytest.mark.asyncio
@pytest.mark.parametrize("newest_first", [True, False])
async def test_engine_of_a_replacement_pod_is_watched(newest_first):
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    core_api = _FakeCoreV1Api(worker_running=True)
    runtime = _runtime(api, core_api)

    async def _replace_pod():
        while core_api.calls < 2:
            await asyncio.sleep(0)
        core_api.pod.status.container_statuses[0].state = client.V1ContainerState(
            terminated=client.V1ContainerStateTerminated(exit_code=1)
        )
        pods = [core_api.pod, _FakeCoreV1Api(restarts=5).pod]
        core_api.pods = pods[::-1] if newest_first else pods

    replace = asyncio.create_task(_replace_pod())
    with pytest.raises(BatchJobError, match="exited 5 times"):
        await runtime._wait_until_done(K8sJobHandle("ns-x", "batch-job-1"))
    await replace


@pytest.mark.asyncio
async def test_teardown_deletes_job():
    api = _FakeBatchV1Api()
    api.add_job("ns-x", "batch-job-1")
    await _runtime(api)._teardown(K8sJobHandle("ns-x", "batch-job-1"))
    assert api.deleted == ["batch-job-1"]


@pytest.mark.asyncio
async def test_deletion_cancels_wait():
    api = _FakeBatchV1Api()  # no terminal condition → would poll forever
    rt = _runtime(api)
    job = _job()
    job.spec.opts = {}
    wait_entered = asyncio.Event()
    original_wait_until_done = rt._wait_until_done

    async def _persist_runtime_ref(job, **kwargs):
        del kwargs
        return job, None

    async def _wait_until_done(handle):
        wait_entered.set()
        return await original_wait_until_done(handle)

    rt._persist_runtime_ref = _persist_runtime_ref
    rt._wait_until_done = _wait_until_done

    async def _run_session():
        async with rt.session(job, "jid"):
            await rt.await_completion()

    # Start session
    task = asyncio.create_task(_run_session())
    # Wait until the session is inside await_completion(); otherwise terminate()
    # could race ahead of the wait loop and make this cancellation assertion flaky.
    await asyncio.wait_for(wait_entered.wait(), timeout=1)

    # Trigger termination
    await rt.terminate(SimpleNamespace(job_id="jid"))

    with pytest.raises(asyncio.CancelledError):
        await task

    assert rt.cancelled() is True
    assert api.deleted == ["batch-job-1"]
