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
import contextlib
import copy
from contextlib import asynccontextmanager
from datetime import datetime, timezone
from types import SimpleNamespace
from typing import Optional

import pytest

from aibrix.batch.batch_manager import BatchManager
from aibrix.batch.batch_scheduler import BatchScheduler
from aibrix.batch.client.sources import (
    DiscoveryEndpointSource,
    InClusterEndpointSource,
    PortForwardEndpointSource,
)
from aibrix.batch.job_driver import (
    BaseJobDriver,
    DeploymentRuntime,
    ExternalRuntime,
    TerminateResult,
)
from aibrix.batch.job_driver.driver_factory import create_job_driver
from aibrix.batch.job_driver.runtime.k8s_deployment import DeploymentHandle
from aibrix.batch.job_entity import (
    BatchJob,
    BatchJobEndpoint,
    BatchJobError,
    BatchJobErrorCode,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    Condition,
    ConditionStatus,
    ConditionType,
    ObjectMeta,
    TypeMeta,
)
from aibrix.batch.manifest.renderer import RenderError
from aibrix.batch.state import JobEntityManager
from aibrix.context import InfrastructureContext


class FakeEntityManager(JobEntityManager):
    def __init__(self):
        super().__init__()

    async def submit_job(
        self, session_id: str, job: BatchJobSpec, request_count: int = 0
    ):
        return None

    async def update_job_ready(self, job: BatchJob):
        return None

    async def update_job_status(self, job: BatchJob):
        return None

    async def cancel_job(self, job: BatchJob):
        return None

    async def delete_job(self, job: BatchJob):
        return None

    async def get_job(
        self, job_id: str, force_reload: bool = False
    ) -> Optional[BatchJob]:
        return None

    async def list_jobs(
        self, after=None, limit=JobEntityManager.DEFAULT_JOB_PAGE_LIMIT
    ) -> list[BatchJob]:
        return []


class FakeProgressManager:
    def __init__(self, job: BatchJob):
        self.job = job
        self.failed_messages: list[str] = []
        self.validated_job_ids: list[str] = []

    async def get_job(self, job_id: str) -> Optional[BatchJob]:
        return self.job if self.job.job_id == job_id else None

    async def validate_job(self, job_id: str, endpoint_source=None) -> bool:
        if self.job.job_id != job_id:
            return False
        self.validated_job_ids.append(job_id)
        return True

    async def update_job_local_status(
        self, job_id: str, worker_id: str, status, update_keys=None
    ):
        del job_id, worker_id
        if update_keys is None:
            self.job.status = status
            return self.job

        if "execution" in update_keys:
            self.job.status.execution = copy.deepcopy(status.execution)
        if "state" in update_keys:
            self.job.status.state = status.state
        if "errors" in update_keys:
            self.job.status.errors = copy.deepcopy(status.errors)
        if "request_counts" in update_keys:
            self.job.status.request_counts = status.request_counts.model_copy(deep=True)
        if "usage" in update_keys:
            self.job.status.usage = (
                status.usage.model_copy(deep=True) if status.usage is not None else None
            )
        return self.job

    async def mark_job_finalizing(self, job_id: str):
        del job_id
        self.job.status.state = BatchJobState.FINALIZING
        if self.job.status.finalizing_at is None:
            self.job.status.finalizing_at = datetime.now(timezone.utc)
        return self.job

    async def mark_job_done(self, job: BatchJob):
        if job.status.condition is None:
            job.status.add_condition(
                Condition(
                    type=ConditionType.COMPLETED,
                    status=ConditionStatus.TRUE,
                    lastTransitionTime=datetime.now(timezone.utc),
                )
            )
        job.status.state = BatchJobState.FINALIZED
        job.status.finalized_at = datetime.now(timezone.utc)
        job.status.completed_at = job.status.finalized_at
        self.job = job
        return self.job

    async def mark_job_failed(self, job_id: str, error):
        self.failed_messages.append(str(error))
        self.job.status.state = BatchJobState.FINALIZED
        return self.job


class FakeAppsV1Api:
    def __init__(self):
        self.created: list[tuple[str, dict]] = []
        self.deleted: list[tuple[str, str]] = []

    def create_namespaced_deployment(
        self, namespace: str, body: dict, *, _request_timeout
    ):
        self.created.append((namespace, body))

    def read_namespaced_deployment_status(
        self, name: str, namespace: str, *, _request_timeout
    ):
        return SimpleNamespace(status=SimpleNamespace(available_replicas=1))

    def delete_namespaced_deployment(
        self, name: str, namespace: str, *, _request_timeout
    ):
        self.deleted.append((namespace, name))


class FakeCoreV1Api:
    def __init__(self):
        self.created: list[tuple[str, dict]] = []
        self.deleted: list[tuple[str, str]] = []

    def create_namespaced_service(
        self, namespace: str, body: dict, *, _request_timeout
    ):
        self.created.append((namespace, body))

    def read_namespaced_service(self, name: str, namespace: str):
        return SimpleNamespace(metadata=SimpleNamespace(name=name, namespace=namespace))

    def delete_namespaced_service(self, name: str, namespace: str, *, _request_timeout):
        self.deleted.append((namespace, name))


class FakeRenderer:
    def __init__(self):
        self.provider_specs = []

    def render(
        self,
        job_id: str,
        spec: BatchJobSpec,
        provider_spec,
    ):
        assert job_id is not None
        assert spec.model_template_name == "mock-template"
        self.provider_specs.append(provider_spec)
        return {
            "deployment": {
                "apiVersion": "apps/v1",
                "kind": "Deployment",
                "metadata": {
                    "name": "rendered-deployment",
                    "namespace": "default",
                    "labels": {"model.aibrix.ai/name": "rendered-model"},
                },
                "spec": {
                    "replicas": 1,
                    "selector": {
                        "matchLabels": {
                            "app": "rendered-app",
                            "model.aibrix.ai/name": "rendered-model",
                        }
                    },
                    "template": {
                        "metadata": {
                            "labels": {
                                "app": "rendered-app",
                                "model.aibrix.ai/name": "rendered-model",
                            }
                        },
                        "spec": {"containers": [{"name": "llm-engine"}]},
                    },
                },
            },
            "service": {
                "apiVersion": "v1",
                "kind": "Service",
                "metadata": {"name": "rendered-service", "namespace": "default"},
                "spec": {
                    "selector": {
                        "app": "rendered-app",
                        "model.aibrix.ai/name": "rendered-model",
                    },
                    "ports": [{"port": 8000, "targetPort": 8000}],
                    "type": "ClusterIP",
                },
            },
        }


def _make_job(job_id: str = "job-123456789abc") -> BatchJob:
    spec = BatchJobSpec.from_strings(
        input_file_id="input-file-1",
        endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
        completion_window="24h",
        aibrix={
            "model_template": {"name": "mock-template"},
            "runtime": {"target": "Kubernetes"},
            "resource_allocation": {
                "provision_id": "reservation-1",
                "provision_resource_deadline": 3600,
                "resource_details": [
                    {
                        "endpoint_cluster": "cluster-a",
                        "gpu_type": "H100",
                        "replica": 1,
                    }
                ],
            },
        },
    )
    status = BatchJobStatus.model_validate(
        {
            "jobID": job_id,
            "state": BatchJobState.IN_PROGRESS,
            "createdAt": datetime.now(timezone.utc),
            "inProgressAt": datetime.now(timezone.utc),
        }
    )
    return BatchJob(
        sessionID="session-1",
        typeMeta=TypeMeta(apiVersion="batch/v1", kind="Job"),
        metadata=ObjectMeta.model_validate({"name": "job", "namespace": "default"}),
        spec=spec,
        status=status,
    )


def _make_job_without_resource_details() -> BatchJob:
    job = _make_job()
    assert job.spec.aibrix is not None
    assert job.spec.aibrix.resource_allocation is not None
    job.spec.aibrix.resource_allocation.resource_details = None
    return job


def _make_infrastructure_context(
    apps_v1_api=object(), core_v1_api=object()
) -> InfrastructureContext:
    return InfrastructureContext(
        template_registry=None,
        profile_registry=None,
        apps_v1_api=apps_v1_api,
        core_v1_api=core_v1_api,
    )


class FakeDiscoveryV1Api:
    def __init__(self, slices=None):
        self.slices = slices or []
        self.calls = []

    def list_namespaced_endpoint_slice(
        self, namespace: str, label_selector: str, *, _request_timeout
    ):
        self.calls.append((namespace, label_selector))
        return SimpleNamespace(items=self.slices)


def _make_deployment_driver(
    context, progress_manager, entity_manager, renderer=None
) -> BaseJobDriver:
    """The converged driver: BaseJobDriver wired to a DeploymentRuntime. The
    deployment-owns-the-run behaviors (no re-raise, always aggregate, internal
    default failure) are derived from DeploymentRuntime.provisions=True."""
    del entity_manager
    runtime = DeploymentRuntime(context, renderer=renderer)
    return BaseJobDriver(context, progress_manager, runtime)


def _make_deployment_handle(replicas: int = 1) -> DeploymentHandle:
    return DeploymentHandle(
        namespace="default",
        deployment_name="rendered-deployment",
        service_name="rendered-service",
        model_name="rendered-model",
        base_url="http://rendered-service.default.svc.cluster.local:8000",
        service_port=8000,
        replicas=replicas,
    )


@pytest.mark.asyncio
async def test_deployment_driver_allows_missing_template_registry_at_construction():
    driver = _make_deployment_driver(
        _make_infrastructure_context(),
        progress_manager=FakeProgressManager(_make_job()),
        entity_manager=FakeEntityManager(),
    )

    assert driver._runtime._renderer is not None


@pytest.mark.asyncio
async def test_deployment_driver_reports_missing_template_registry_at_render_time():
    driver = _make_deployment_driver(
        _make_infrastructure_context(),
        progress_manager=FakeProgressManager(_make_job()),
        entity_manager=FakeEntityManager(),
    )

    with pytest.raises(RenderError, match="template registry is not configured"):
        await driver._runtime._provision(_make_job(), "job-render-test")


@pytest.mark.asyncio
async def test_deployment_driver_creates_runtime_and_finalizes_with_temp_files():
    job = _make_job()
    job.status.temp_output_file_id = "temp-out"
    job.status.temp_error_file_id = "temp-err"
    progress_manager = FakeProgressManager(job)
    entity_manager = FakeEntityManager()
    apps_api = FakeAppsV1Api()
    core_api = FakeCoreV1Api()
    driver = _make_deployment_driver(
        _make_infrastructure_context(apps_v1_api=apps_api, core_v1_api=core_api),
        progress_manager=progress_manager,
        entity_manager=entity_manager,
        renderer=FakeRenderer(),
    )

    called = {"prepare": 0, "finalize": 0, "base_url": None, "model_name": None}

    async def _prepare_job(_job):
        called["prepare"] += 1
        return _job

    async def _execute_worker(job_id, next_pass_start=None):
        del job_id, next_pass_start
        called["base_url"] = driver._runtime._active_handle.base_url
        called["model_name"] = driver._active_model_name
        progress_manager.job.status.state = BatchJobState.FINALIZING
        progress_manager.job.status.add_condition(
            Condition(
                type=ConditionType.COMPLETED,
                status=ConditionStatus.TRUE,
                lastTransitionTime=datetime.now(timezone.utc),
            )
        )
        return progress_manager.job

    async def _finalize_job(_job):
        called["finalize"] += 1
        _job.status.state = BatchJobState.FINALIZED
        return _job

    driver.prepare_job = _prepare_job
    driver.execute_worker = _execute_worker
    driver.finalize_job = _finalize_job

    await driver.execute(job.job_id)

    assert job.status.state == BatchJobState.FINALIZED
    assert called["prepare"] == 0
    assert called["finalize"] == 1
    assert (
        called["base_url"] == "http://rendered-service.default.svc.cluster.local:8000"
    )
    assert called["model_name"] == "rendered-model"
    assert len(apps_api.created) == 1
    assert len(core_api.created) == 1
    created_deployment = apps_api.created[0][1]
    created_service = core_api.created[0][1]
    assert (
        created_deployment["metadata"]["labels"]["model.aibrix.ai/name"]
        == "rendered-model"
    )
    assert (
        created_deployment["spec"]["selector"]["matchLabels"]["model.aibrix.ai/name"]
        == "rendered-model"
    )
    assert (
        created_service["spec"]["selector"]["model.aibrix.ai/name"] == "rendered-model"
    )
    assert core_api.deleted == [("default", "rendered-service")]
    assert apps_api.deleted == [("default", "rendered-deployment")]


@pytest.mark.asyncio
async def test_base_job_driver_finalizes_when_runtime_session_exit_fails():
    job = _make_job("job-session-exit-failure")
    job.status.temp_output_file_id = "temp-out"
    job.status.temp_error_file_id = "temp-err"

    class _ProgressManager(FakeProgressManager):
        async def mark_job_failed(self, job_id: str, error):
            del job_id
            self.failed_messages.append(str(error))
            failed_at = datetime.now(timezone.utc)
            self.job.status.errors = [error]
            self.job.status.add_condition(
                Condition(
                    type=ConditionType.FAILED,
                    status=ConditionStatus.TRUE,
                    lastTransitionTime=failed_at,
                    reason=error.code,
                    message=error.message,
                )
            )
            self.job.status.failed_at = failed_at
            self.job.status.state = BatchJobState.IN_PROGRESS
            return self.job

    class _ExitFailureRuntime(ExternalRuntime):
        @asynccontextmanager
        async def session(self, job, job_id, **kwargs):
            del job, job_id, kwargs
            yield SimpleNamespace(source=None, model_name="m")
            raise BatchJobError(
                code=BatchJobErrorCode.RESOURCE_NOTFOUND_ERROR,
                message="runtime vanished during session exit",
            )

    progress_manager = _ProgressManager(job)
    driver = BaseJobDriver(
        InfrastructureContext(),
        progress_manager,
        _ExitFailureRuntime(None),
    )
    finalized: list[str] = []

    async def _execute_worker(job_id: str, next_pass_start=None):
        del job_id, next_pass_start
        return progress_manager.job

    async def _finalize_job(current_job):
        finalized.append(current_job.job_id)
        current_job.status.state = BatchJobState.FINALIZED
        current_job.status.finalized_at = datetime.now(timezone.utc)
        return current_job

    driver.execute_worker = _execute_worker
    driver.finalize_job = _finalize_job

    await driver.execute(job.job_id)

    assert progress_manager.failed_messages == ["runtime vanished during session exit"]
    assert finalized == [job.job_id]
    assert job.status.state == BatchJobState.FINALIZED
    assert job.status.get_condition(ConditionType.FAILED) is not None


@pytest.mark.asyncio
async def test_deployment_driver_job_deleted_interrupts_execution_and_tears_down():
    job = _make_job("job-delete-1234")
    progress_manager = FakeProgressManager(job)
    entity_manager = FakeEntityManager()
    apps_api = FakeAppsV1Api()
    core_api = FakeCoreV1Api()
    driver = _make_deployment_driver(
        _make_infrastructure_context(apps_v1_api=apps_api, core_v1_api=core_api),
        progress_manager=progress_manager,
        entity_manager=entity_manager,
        renderer=FakeRenderer(),
    )

    entered = asyncio.Event()

    async def _prepare_job(_job):
        _job.status.temp_output_file_id = "temp-out"
        _job.status.temp_error_file_id = "temp-err"
        return _job

    async def _execute_worker(_job_id, next_pass_start=None):
        del next_pass_start
        entered.set()
        await driver._runtime._stop_requested.wait()
        raise asyncio.CancelledError

    async def _finalize_job(_job):
        raise AssertionError("finalize_job should not run after deletion")

    driver.prepare_job = _prepare_job
    driver.execute_worker = _execute_worker
    driver.finalize_job = _finalize_job

    task = asyncio.create_task(driver.execute(job.job_id))
    await asyncio.wait_for(entered.wait(), timeout=1)
    deleted = await driver.terminate(job)
    assert deleted is TerminateResult.ACCEPTED
    await task

    assert core_api.deleted == [("default", "rendered-service")]
    assert apps_api.deleted == [("default", "rendered-deployment")]


@pytest.mark.asyncio
async def test_create_job_driver_uses_deployment_runtime_for_kubernetes_target():
    """Protect Runtime selection for runtime.target=Kubernetes.

    If the factory regresses and falls back to the local/standalone path,
    metadata-server jobs that request deployment execution silently stop
    being wired to a DeploymentRuntime.
    """
    job = _make_job()
    entity_manager = FakeEntityManager()

    driver = create_job_driver(
        _make_infrastructure_context(),
        progress_manager=FakeProgressManager(job),
        entity_manager=entity_manager,
        job=job,
    )

    assert isinstance(driver, BaseJobDriver)
    assert isinstance(driver._runtime, DeploymentRuntime)


@pytest.mark.asyncio
async def test_deployment_runtime_uses_replica_capacity_for_in_cluster_service(
    monkeypatch,
):
    monkeypatch.setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
    runtime = DeploymentRuntime(_make_infrastructure_context(), FakeEntityManager())

    source = runtime._build_endpoint_source(_make_deployment_handle(replicas=3))
    try:
        assert isinstance(source, InClusterEndpointSource)
        assert len(await source.channels()) == 1
        assert (await source.capacity()).count == 3
    finally:
        await source.aclose()


@pytest.mark.asyncio
async def test_deployment_runtime_keeps_port_forward_capacity_as_single_tunnel(
    monkeypatch,
):
    monkeypatch.delenv("KUBERNETES_SERVICE_HOST", raising=False)
    runtime = DeploymentRuntime(_make_infrastructure_context(), FakeEntityManager())

    source = runtime._build_endpoint_source(_make_deployment_handle(replicas=3))
    try:
        assert isinstance(source, PortForwardEndpointSource)
        assert (await source.capacity()).count == 1
    finally:
        await source.aclose()


@pytest.mark.asyncio
async def test_deployment_runtime_can_use_endpoint_slice_discovery_in_cluster(
    monkeypatch,
):
    monkeypatch.setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
    monkeypatch.setenv("AIBRIX_BATCH_K8S_ENDPOINT_SOURCE", "endpointslice")
    endpoint_slice = SimpleNamespace(
        metadata=SimpleNamespace(name="slice-a", resource_version="10"),
        ports=[SimpleNamespace(port=8000)],
        endpoints=[
            SimpleNamespace(
                addresses=["10.244.0.11"],
                conditions=SimpleNamespace(ready=True),
            ),
            SimpleNamespace(
                addresses=["10.244.0.12"],
                conditions=SimpleNamespace(ready=True),
            ),
        ],
    )
    discovery_api = FakeDiscoveryV1Api([endpoint_slice])
    context = _make_infrastructure_context()
    context.values["discovery_v1_api"] = discovery_api
    runtime = DeploymentRuntime(context, FakeEntityManager())

    source = runtime._build_endpoint_source(_make_deployment_handle(replicas=3))
    try:
        assert isinstance(source, DiscoveryEndpointSource)
        assert (await source.capacity()).count == 2
        assert discovery_api.calls == [
            ("default", "kubernetes.io/service-name=rendered-service")
        ]
    finally:
        await source.aclose()


@pytest.mark.asyncio
async def test_deployment_runtime_defaults_when_resource_details_absent():
    job = _make_job_without_resource_details()
    apps_api = FakeAppsV1Api()
    core_api = FakeCoreV1Api()
    renderer = FakeRenderer()
    driver = _make_deployment_driver(
        _make_infrastructure_context(apps_api, core_api),
        progress_manager=FakeProgressManager(job),
        entity_manager=FakeEntityManager(),
        renderer=renderer,
    )

    await driver._runtime._provision(job, job.job_id)

    assert len(renderer.provider_specs) == 1
    assert renderer.provider_specs[0].replica is None
    assert apps_api.created[0][1]["spec"]["replicas"] == 1


@pytest.mark.asyncio
async def test_create_job_driver_passes_infrastructure_context_to_deployment_runtime():
    """Protect infrastructure propagation into the DeploymentRuntime.

    The runtime depends on the shared infrastructure context for registries
    and Kubernetes APIs. This catches regressions where the factory selects
    the right runtime but forgets to forward that context.
    """
    job = _make_job()
    entity_manager = FakeEntityManager()
    context = _make_infrastructure_context(
        apps_v1_api="apps-api",
        core_v1_api="core-api",
    )

    driver = create_job_driver(
        context,
        progress_manager=FakeProgressManager(job),
        entity_manager=entity_manager,
        job=job,
    )

    runtime = driver._runtime
    assert isinstance(runtime, DeploymentRuntime)
    assert runtime._context is context
    assert runtime._apps_v1_api == "apps-api"
    assert runtime._core_v1_api == "core-api"
    assert runtime._renderer is not None


@pytest.mark.asyncio
async def test_scheduler_uses_create_job_driver_for_deployment_jobs(monkeypatch):
    job = _make_job()
    entity_manager = FakeEntityManager()
    context = _make_infrastructure_context()
    progress_manager = BatchManager(context)
    progress_manager._job_entity_manager = entity_manager
    assert job.job_id is not None
    progress_manager._pending_jobs[job.job_id] = job
    created = {}

    class _Driver:
        async def validate_job(self, job_arg):
            return None

        async def execute(self, job_id):
            created["job_id"] = job_id

    def _create_job_driver(
        context_arg,
        progress_manager_arg,
        entity_manager_arg,
        job_arg,
        endpoint_source_arg=None,
        **kwargs,
    ):
        created["context"] = context_arg
        created["progress_manager"] = progress_manager_arg
        created["entity_manager"] = entity_manager_arg
        created["job"] = job_arg
        created["endpoint_source"] = endpoint_source_arg
        created["kwargs"] = kwargs
        return _Driver()

    scheduled_job_ids = [job.job_id]

    async def _one_job():
        return scheduled_job_ids.pop(0) if scheduled_job_ids else None

    monkeypatch.setattr(
        "aibrix.batch.batch_manager.create_job_driver",
        _create_job_driver,
    )
    scheduler = BatchScheduler(context, progress_manager, 1)
    monkeypatch.setattr(scheduler, "schedule_next_job", _one_job)

    task = asyncio.create_task(scheduler.jobs_running_loop())
    try:
        for _ in range(20):
            if created.get("job_id") == job.job_id:
                break
            await asyncio.sleep(0)
        assert created["context"] is context
        assert created["progress_manager"] is progress_manager
        assert created["entity_manager"] is entity_manager
        assert created["job"].job_id == job.job_id
        assert created["endpoint_source"] is None
        assert created["job_id"] == job.job_id
    finally:
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task


# ── converged-driver behavior (replaces the deleted Deployment/K8sJob subclasses) ──


@pytest.mark.asyncio
async def test_provisioning_runtime_drives_converged_failure_policy():
    """A provisioning runtime makes the base driver own the whole run: no
    re-raise, always aggregate, internal default failure. This is the
    load-bearing replacement for the old DeploymentJobDriver overrides."""
    runtime = DeploymentRuntime(_make_infrastructure_context())
    driver = BaseJobDriver(
        InfrastructureContext(),
        FakeProgressManager(_make_job()),
        runtime,
    )
    assert driver._reraise_on_failure is False
    assert driver._default_failure_code == BatchJobErrorCode.INTERNAL_ERROR


def test_standalone_runtime_drives_inline_failure_policy():
    """A non-provisioning runtime is the scheduler-driven inline path: re-raise,
    inference default failure."""
    driver = BaseJobDriver(
        InfrastructureContext(),
        FakeProgressManager(_make_job()),
        ExternalRuntime(None),
    )
    assert driver._reraise_on_failure is True
    assert driver._default_failure_code == BatchJobErrorCode.INFERENCE_FAILED


def test_factory_unknown_provider_raises_invalid_driver():
    job = SimpleNamespace(spec=SimpleNamespace(runtime_target="providr"))
    with pytest.raises(BatchJobError) as excinfo:
        create_job_driver(
            _make_infrastructure_context(),
            FakeProgressManager(_make_job()),
            entity_manager=FakeEntityManager(),
            job=job,
        )
    assert excinfo.value.code == BatchJobErrorCode.INVALID_DRIVER


def test_factory_kubernetes_without_entity_manager_still_creates_runtime():
    job = _make_job(job_id="job-k8s-no-em")
    driver = create_job_driver(
        _make_infrastructure_context(),
        FakeProgressManager(_make_job()),
        entity_manager=None,
        job=job,
    )
    assert isinstance(driver, BaseJobDriver)
    assert isinstance(driver._runtime, DeploymentRuntime)


def test_factory_kubernetes_without_k8s_context_raises_invalid_driver():
    job = SimpleNamespace(spec=SimpleNamespace(runtime_target="Kubernetes"))
    with pytest.raises(BatchJobError) as excinfo:
        create_job_driver(
            InfrastructureContext(),
            FakeProgressManager(_make_job()),
            entity_manager=FakeEntityManager(),
            job=job,
        )
    assert excinfo.value.code == BatchJobErrorCode.INVALID_DRIVER
    assert "--enable-k8s-support" in excinfo.value.message


def test_factory_external_provider_uses_local_runtime():
    job = _make_job(job_id="job-external")
    assert job.spec.aibrix is not None
    assert job.spec.aibrix.runtime is not None
    job.spec.aibrix.runtime.target = "External"
    sentinel = object()
    driver = create_job_driver(
        _make_infrastructure_context(),
        FakeProgressManager(_make_job()),
        entity_manager=FakeEntityManager(),
        job=job,
        endpoint_source=sentinel,
    )
    assert isinstance(driver, BaseJobDriver)
    assert isinstance(driver._runtime, ExternalRuntime)
    assert driver._runtime._source is sentinel


def test_factory_preserves_job_id_on_driver():
    job = _make_job(job_id="job-factory")

    driver = create_job_driver(
        _make_infrastructure_context(),
        FakeProgressManager(job),
        entity_manager=FakeEntityManager(),
        job=job,
    )

    assert isinstance(driver, BaseJobDriver)
    assert driver._job_id == "job-factory"
