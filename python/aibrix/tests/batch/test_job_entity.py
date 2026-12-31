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

"""Unit tests for BatchJobError and related job entity classes"""

import json
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import pytest

import aibrix.batch.job_entity.batch_job as batch_job_module
from aibrix.batch.job_entity import (
    AibrixMetadata,
    BatchJob,
    BatchJobEndpoint,
    BatchJobError,
    BatchJobErrorCode,
    BatchJobSpec,
    BatchJobState,
    BatchJobStatus,
    BatchProfileRef,
    ClientConfig,
    CompletionWindow,
    Condition,
    ConditionStatus,
    ConditionType,
    JobAnnotationKey,
    JobRuntimeRef,
    ModelTemplateRef,
    ResourceAllocation,
    ResourceDetail,
    RuntimeSpec,
    ensure_batch_job_error,
)
from aibrix.batch.job_entity.aibrix_metadata import MAX_CLIENT_CONCURRENCY
from aibrix.batch.job_entity.batch_job import format_completion_window
from aibrix.batch.manifest.renderer import JobManifestRenderer, RenderError
from aibrix.batch.template import local_profile_registry, local_template_registry

_FIXTURE = Path(__file__).parent / "testdata" / "template_configmaps_unittest.yaml"


class TestBatchJobError:
    """Test BatchJobError creation and handling."""

    def test_batch_job_error_with_standard_exception(self):
        """Test creating BatchJobError with a standard Exception converted to string."""
        # Create a standard exception
        fe = Exception("Something went wrong during processing")

        # This should not throw an error
        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        # Verify the error was created correctly
        assert error.code == BatchJobErrorCode.FINALIZING_ERROR.value
        assert error.message == "Something went wrong during processing"
        assert error.param is None
        assert error.line is None
        assert str(error) == "Something went wrong during processing"

    def test_batch_job_error_with_nested_exception(self):
        """Test creating BatchJobError with a nested exception chain."""
        try:
            try:
                raise ValueError("Inner error")
            except ValueError as inner:
                raise RuntimeError("Outer error") from inner
        except RuntimeError as fe:
            error = BatchJobError(
                code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe)
            )

            assert error.code == BatchJobErrorCode.FINALIZING_ERROR.value
            assert error.message == "Outer error"

    def test_batch_job_error_with_all_parameters(self):
        """Test creating BatchJobError with all optional parameters."""
        fe = Exception("Processing failed at specific location")

        error = BatchJobError(
            code=BatchJobErrorCode.FINALIZING_ERROR,
            message=str(fe),
            param="output_file_id",
            line=42,
        )

        assert error.code == BatchJobErrorCode.FINALIZING_ERROR.value
        assert error.message == "Processing failed at specific location"
        assert error.param == "output_file_id"
        assert error.line == 42

    def test_batch_job_error_inheritance(self):
        """Test that BatchJobError is properly an Exception subclass."""
        fe = Exception("Test exception")

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        # Should be an instance of Exception
        assert isinstance(error, Exception)
        assert isinstance(error, BatchJobError)

        # Should be raisable
        with pytest.raises(BatchJobError) as exc_info:
            raise error

        assert exc_info.value.code == BatchJobErrorCode.FINALIZING_ERROR.value
        assert exc_info.value.message == "Test exception"

    def test_batch_job_error_with_unicode_exception(self):
        """Test creating BatchJobError with unicode characters in exception message."""
        fe = Exception("Processing failed: 文件不存在 (file not found)")

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        assert error.code == BatchJobErrorCode.FINALIZING_ERROR.value
        assert error.message == "Processing failed: 文件不存在 (file not found)"

    def test_batch_job_error_with_json_serialization(self):
        """Test that BatchJobError can be represented in JSON-like structure."""
        fe = Exception("JSON serialization test")

        error = BatchJobError(
            code=BatchJobErrorCode.FINALIZING_ERROR,
            message=str(fe),
            param="test_param",
            line=100,
        )

        # Test that error attributes can be serialized
        error_dict = {
            "code": error.code,
            "message": error.message,
            "param": error.param,
            "line": error.line,
        }

        # Should be able to serialize to JSON
        json_str = json.dumps(error_dict)
        assert json_str is not None

        # Should be able to deserialize
        parsed = json.loads(json_str)
        assert parsed["code"] == BatchJobErrorCode.FINALIZING_ERROR.value
        assert parsed["message"] == "JSON serialization test"
        assert parsed["param"] == "test_param"
        assert parsed["line"] == 100


class TestBatchJobEntityCreation:
    """Test creation of various batch job entities."""

    def test_batch_job_spec_creation(self):
        """Test creating BatchJobSpec."""
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            metadata={"priority": "high"},
        )

        assert spec.input_file_id == "test-input-123"
        assert spec.endpoint == "/v1/chat/completions"
        assert spec.completion_window == 86400
        assert spec.metadata == {"priority": "high"}

    def test_batch_job_spec_accepts_arbitrary_valid_completion_windows(self):
        windows = {
            "1h": 3600,
            "6min": 360,
            "1d1h1min": 90060,
        }
        for window, seconds in windows.items():
            spec = BatchJobSpec.from_strings(
                input_file_id="test-input-123",
                endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
                completion_window=window,
            )
            assert spec.completion_window == seconds

    @pytest.mark.parametrize(
        ("seconds", "expected"),
        [
            (90060, "1d1h1min"),
            (176404, "2d1h"),
            (5880, "1h38min"),
            (2, "0h"),
        ],
    )
    def test_format_completion_window(self, seconds, expected):
        assert format_completion_window(seconds) == expected

    @pytest.mark.parametrize(
        "window",
        ["0min", "59s", "1.5h", "38min1h"],
    )
    def test_batch_job_spec_rejects_invalid_completion_windows(self, window):
        with pytest.raises(ValueError):
            BatchJobSpec.from_strings(
                input_file_id="test-input-123",
                endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
                completion_window=window,
            )

    def test_batch_job_spec_creation_with_aibrix_metadata(self):
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(
                job_id="job-123",
                runtime=RuntimeSpec(target="Kubernetes"),
                resource_allocation=ResourceAllocation(
                    provision_id="reservation-1",
                    provision_resource_deadline=3600,
                    resource_details=[
                        ResourceDetail(
                            provider="deployment",
                            endpoint_cluster="cluster-a",
                            gpu_type="H100",
                            replica=2,
                        )
                    ],
                ),
                model_template=ModelTemplateRef(
                    name="mock-vllm",
                    version="v0.0.1",
                    overrides={"engine_args": {"max_num_seqs": 128}},
                ),
                profile=BatchProfileRef(
                    name="unittest",
                    overrides={"scheduling": {"max_concurrency": 4}},
                ),
            ),
        )

        assert spec.aibrix is not None
        assert spec.aibrix.job_id == "job-123"
        assert spec.aibrix.runtime is not None
        assert spec.aibrix.runtime.target == "Kubernetes"
        assert spec.aibrix.runtime_target == "Kubernetes"
        assert spec.aibrix.resource_allocation is not None
        assert spec.aibrix.resource_allocation.provision_id == "reservation-1"
        assert spec.aibrix.resource_allocation.resource_details is not None
        assert spec.aibrix.resource_allocation.resource_details[0].gpu_type == "H100"
        assert spec.aibrix.model_template is not None
        assert spec.aibrix.model_template.name == "mock-vllm"
        assert spec.aibrix.profile is not None
        assert spec.aibrix.profile.name == "unittest"

    def test_resource_allocation_allows_extra_fields(self):
        allocation = ResourceAllocation.model_validate(
            {
                "provision_id": "reservation-1",
                "future_field": {"phase": "queued"},
            }
        )

        assert allocation.provision_id == "reservation-1"
        assert getattr(allocation, "future_field") == {"phase": "queued"}

    def test_aibrix_metadata_extension_fields_include_client(self):
        metadata = AibrixMetadata(
            client=ClientConfig.model_validate(
                {
                    "max_concurrency": MAX_CLIENT_CONCURRENCY,
                    "request_timeout_seconds": 45,
                    "adaptive_concurrency": True,
                    "adaptive_max_factor": 16,
                    "adaptive_healthy_window": 2,
                    "adaptive_additive_increase": 4,
                    "retry_policy": {
                        "max_retries": 5,
                        "base_delay_seconds": 2,
                        "max_delay_seconds": 10,
                        "no_endpoint_max_retries": 5,
                    },
                }
            )
        )

        fields = metadata.to_extension_fields()
        restored = AibrixMetadata.from_extension_fields(**fields)

        assert fields["client"]["max_concurrency"] == MAX_CLIENT_CONCURRENCY
        assert fields["client"]["request_timeout_seconds"] == 45
        assert restored is not None
        assert restored.client is not None
        assert restored.client.request_timeout_seconds == 45
        assert restored.client.adaptive_healthy_window == 2
        assert restored.client.adaptive_additive_increase == 4
        assert restored.client.retry_policy is not None
        assert restored.client.retry_policy.base_delay_seconds == 2

    def test_client_config_rejects_request_timeout_below_one_second(self):
        with pytest.raises(ValueError):
            ClientConfig(request_timeout_seconds=0.5)

    def test_resource_allocation_is_expiring_uses_deadline_timestamp(self):
        now = int(datetime.now(timezone.utc).timestamp())
        allocation = ResourceAllocation(
            provision_id="reservation-1",
            provision_resource_deadline=now - 1,
        )

        assert allocation.is_expiring() is True
        assert (
            ResourceAllocation(provision_resource_deadline=now + 3600).is_expiring()
            is False
        )
        assert ResourceAllocation(provision_resource_deadline=0).is_expiring() is False

    def test_aibrix_metadata_is_expiring_follows_resource_allocation(self):
        now = int(datetime.now(timezone.utc).timestamp())
        metadata = AibrixMetadata(
            resource_allocation=ResourceAllocation(
                provision_id="reservation-1",
                provision_resource_deadline=now - 1,
            )
        )

        assert metadata.is_expiring() is True
        assert AibrixMetadata().is_expiring() is False

    def test_batch_job_is_expiring_is_broader_than_status_expired(self):
        job = BatchJob.new_local(
            BatchJobSpec(
                input_file_id="test-input-123",
                endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
                completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            )
        )
        job.status.add_condition(
            Condition(
                type=ConditionType.EXPIRED,
                status=ConditionStatus.TRUE,
                lastTransitionTime=datetime.now(timezone.utc),
            )
        )

        assert job.is_expiring() is True
        assert job.status.expired is False

        job.status.state = BatchJobState.FINALIZED
        assert job.status.expired is True

    def test_batch_job_is_expiring_prefers_resource_deadline(self):
        now = int(datetime.now(timezone.utc).timestamp())
        due_job = BatchJob(
            typeMeta={"apiVersion": "batch/v1", "kind": "Job"},
            metadata={"creationTimestamp": datetime.now(timezone.utc)},
            spec=BatchJobSpec(
                input_file_id="test-input-124",
                endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
                completion_window=1,
                aibrix=AibrixMetadata(
                    resource_allocation=ResourceAllocation(
                        provision_id="reservation-1",
                        provision_resource_deadline=now + 3600,
                    )
                ),
            ),
            status=BatchJobStatus(
                jobID="job-124",
                state=BatchJobState.CREATED,
                createdAt=datetime.now(timezone.utc) - timedelta(seconds=5),
            ),
        )

        assert due_job.is_expiring() is False

        fresh_job = BatchJob(
            typeMeta={"apiVersion": "batch/v1", "kind": "Job"},
            metadata={"creationTimestamp": datetime.now(timezone.utc)},
            spec=BatchJobSpec(
                input_file_id="test-input-125",
                endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
                completion_window=3600,
                aibrix=AibrixMetadata(
                    resource_allocation=ResourceAllocation(
                        provision_id="reservation-2",
                        provision_resource_deadline=now - 1,
                    )
                ),
            ),
            status=BatchJobStatus(
                jobID="job-125",
                state=BatchJobState.CREATED,
                createdAt=datetime.now(timezone.utc),
            ),
        )

        assert fresh_job.is_expiring() is True

    def test_batch_job_status_execution_accepts_legacy_single_ref(self):
        status = BatchJobStatus.model_validate(
            {
                "jobID": "job-123",
                "state": BatchJobState.IN_PROGRESS,
                "createdAt": "2026-05-24T00:00:00Z",
                "execution": {
                    "driverType": "local",
                    "attempt": 2,
                    "ownerRef": "worker-1",
                },
            }
        )

        execution = status.get_runtime_ref("local")

        assert execution is not None
        assert execution.attempt == 2
        assert execution.owner_ref == "worker-1"

    def test_batch_job_status_execution_is_keyed_by_driver_type(self):
        status = BatchJobStatus(
            jobID="job-123",
            state=BatchJobState.IN_PROGRESS,
            createdAt="2026-05-24T00:00:00Z",
        )

        status.set_runtime_ref(
            "deployment",
            JobRuntimeRef(
                driverType="deployment",
                attempt=1,
                ownerRef="deploy-1",
            ),
        )
        status.set_runtime_ref(
            "local",
            JobRuntimeRef(
                driverType="local",
                attempt=3,
                ownerRef="worker-2",
            ),
        )

        assert status.get_runtime_ref("deployment").owner_ref == "deploy-1"
        assert status.get_runtime_ref("local").attempt == 3

    def test_resource_allocations_wraps_non_list_resource_detail(self):
        allocation = ResourceAllocation.model_validate(
            {
                "provision_id": "reservation-1",
                "resource_details": {"endpoint_cluster": "cluster-a"},
            }
        )

        assert allocation.resource_details is not None
        assert len(allocation.resource_details) == 1
        assert allocation.resource_details[0].endpoint_cluster == "cluster-a"

    def test_resource_allocations_allows_extra_fields(self):
        allocation = ResourceAllocation.model_validate(
            {
                "provision_id": "reservation-1",
                "future_field": {"phase": "queued"},
            }
        )

        assert allocation.provision_id == "reservation-1"
        assert getattr(allocation, "future_field") == {"phase": "queued"}

    def test_resource_detail_allows_extra_fields(self):
        detail = ResourceDetail.model_validate(
            {
                "provider": "deployment",
                "gpu_type": "H100",
                "future_field": ["zone-a", "zone-b"],
            }
        )

        assert detail.provider == "deployment"
        assert detail.gpu_type == "H100"
        assert getattr(detail, "future_field") == ["zone-a", "zone-b"]

    def test_batch_job_error_codes_coverage(self):
        """Test that all BatchJobErrorCode values work with exceptions."""
        test_exception = Exception("Test exception message")

        # Test each error code
        error_codes_to_test = [
            BatchJobErrorCode.INVALID_INPUT_FILE,
            BatchJobErrorCode.INVALID_ENDPOINT,
            BatchJobErrorCode.INVALID_COMPLETION_WINDOW,
            BatchJobErrorCode.INVALID_METADATA,
            BatchJobErrorCode.AUTHENTICATION_ERROR,
            BatchJobErrorCode.INFERENCE_FAILED,
            BatchJobErrorCode.PREPARE_OUTPUT_ERROR,
            BatchJobErrorCode.FINALIZING_ERROR,
            BatchJobErrorCode.UNKNOWN_ERROR,
        ]

        for error_code in error_codes_to_test:
            # This should not throw any errors
            error = BatchJobError(code=error_code, message=str(test_exception))

            assert error.code == error_code.value
            assert error.message == "Test exception message"
            assert isinstance(error, Exception)
            assert isinstance(error, BatchJobError)

    def test_render_job_manifest_with_template_and_profile(self):
        template_registry = local_template_registry(_FIXTURE)
        profile_registry = local_profile_registry(_FIXTURE)
        template_registry.reload()
        profile_registry.reload()

        renderer = JobManifestRenderer(template_registry, profile_registry)
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(
                model_template=ModelTemplateRef(name="mock-vllm"),
                profile=BatchProfileRef(name="unittest"),
            ),
        )

        manifest = renderer.render("session-1", spec, job_name="batch-test")

        pod_annotations = manifest["spec"]["template"]["metadata"]["annotations"]
        assert manifest["metadata"]["name"] == "batch-test"
        assert (
            pod_annotations[JobAnnotationKey.MODEL_TEMPLATE_NAME.value] == "mock-vllm"
        )
        assert pod_annotations[JobAnnotationKey.PROFILE_NAME.value] == "unittest"
        assert manifest["spec"]["suspend"] is True
        assert (
            manifest["spec"]["template"]["spec"]["initContainers"][1]["image"]
            == "aibrix/vllm-mock:nightly"
        )

    def test_render_with_inline_template_and_profile_without_registries(self):
        # Prepare template and profile from fixture, so inline spec is available.
        template_registry = local_template_registry(_FIXTURE)
        profile_registry = local_profile_registry(_FIXTURE)
        template_registry.reload()
        profile_registry.reload()
        template = template_registry.get("mock-vllm")
        profile = profile_registry.get("unittest")
        assert template is not None
        assert profile is not None

        # Renderer without registries: the inline specs carry the resolved data.
        renderer = JobManifestRenderer()
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(
                model_template=ModelTemplateRef(
                    name=template.name,
                    version=template.version,
                    spec=template.spec.model_dump(exclude_none=True),
                ),
                profile=BatchProfileRef(
                    name=profile.name,
                    spec=profile.spec.model_dump(exclude_none=True),
                ),
            ),
        )

        manifest = renderer.render("session-1", spec, job_name="batch-test")

        pod_annotations = manifest["spec"]["template"]["metadata"]["annotations"]
        assert (
            pod_annotations[JobAnnotationKey.MODEL_TEMPLATE_NAME.value] == template.name
        )
        assert pod_annotations[JobAnnotationKey.PROFILE_NAME.value] == profile.name

    def test_render_without_template_registry_reports_render_error(self):
        renderer = JobManifestRenderer()
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(model_template=ModelTemplateRef(name="mock-vllm")),
        )

        with pytest.raises(RenderError, match="template registry is not configured"):
            renderer.render("session-1", spec, job_name="batch-test")

    def test_render_without_profile_registry_reports_render_error(self):
        # Inline template spec is available; the profile is referenced by name
        # with no registry configured -> render error.
        template_registry = local_template_registry(_FIXTURE)
        template_registry.reload()
        template = template_registry.get("mock-vllm")
        assert template is not None

        renderer = JobManifestRenderer()
        spec = BatchJobSpec(
            input_file_id="test-input-123",
            endpoint=BatchJobEndpoint.CHAT_COMPLETIONS.value,
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(
                model_template=ModelTemplateRef(
                    name=template.name,
                    version=template.version,
                    spec=template.spec.model_dump(exclude_none=True),
                ),
                profile=BatchProfileRef(name="unittest"),
            ),
        )

        with pytest.raises(RenderError, match="profile registry is not configured"):
            renderer.render("session-1", spec, job_name="batch-test")


class TestExceptionMessageConversion:
    """Test various ways exceptions can be converted to messages."""

    def test_exception_with_args(self):
        """Test exception with multiple arguments."""
        fe = Exception("Primary message", "Secondary info", 42)

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        # str() should convert the first argument
        assert "Primary message" in error.message

    def test_exception_with_no_args(self):
        """Test exception with no arguments."""
        fe = Exception()

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        # Should handle empty exception gracefully
        assert error.message == ""

    def test_custom_exception_class(self):
        """Test with custom exception class."""

        class CustomFinalizationError(Exception):
            def __init__(self, operation, details):
                self.operation = operation
                self.details = details
                super().__init__(f"Operation '{operation}' failed: {details}")

        fe = CustomFinalizationError("file_upload", "network timeout")

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        assert error.message == "Operation 'file_upload' failed: network timeout"

    def test_exception_with_special_characters(self):
        """Test exception message with special characters."""
        fe = Exception("Error with special chars: !@#$%^&*()_+-={}[]|\\:;\"'<>?,./")

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        assert (
            error.message
            == "Error with special chars: !@#$%^&*()_+-={}[]|\\:;\"'<>?,./"
        )

    def test_exception_with_newlines_and_tabs(self):
        """Test exception message with newlines and tabs."""
        fe = Exception("Multi-line\nerror\tmessage\nwith\ttabs")

        error = BatchJobError(code=BatchJobErrorCode.FINALIZING_ERROR, message=str(fe))

        assert error.message == "Multi-line\nerror\tmessage\nwith\ttabs"


class TestEnsureBatchJobError:
    def test_unknown_exception_records_traceback_source(self):
        def raise_unknown():
            raise RuntimeError("boom")

        try:
            raise_unknown()
        except RuntimeError as exc:
            error = ensure_batch_job_error(exc, BatchJobErrorCode.INTERNAL_ERROR)

        assert error.code == BatchJobErrorCode.INTERNAL_ERROR.value
        assert error.message.startswith("RuntimeError: boom")
        assert "(source: test_job_entity.py:" in error.message
        assert error.param is None
        assert error.line is None

    def test_unknown_exception_without_message_uses_class_name(self):
        try:
            raise Exception()
        except Exception as exc:
            error = ensure_batch_job_error(exc, BatchJobErrorCode.INTERNAL_ERROR)

        assert error.message.startswith("Exception")

    def test_unknown_exception_uses_input_line_context(self):
        try:
            raise RuntimeError("boom")
        except RuntimeError as exc:
            error = ensure_batch_job_error(
                exc,
                BatchJobErrorCode.INTERNAL_ERROR,
                line=79,
                param="custom_id=req-79",
            )

        assert error.line == 79
        assert error.param == "custom_id=req-79"
        assert error.message.startswith("RuntimeError: boom")

    def test_unknown_exception_ignores_unexpected_kwargs(self):
        try:
            raise RuntimeError("boom")
        except RuntimeError as exc:
            error = ensure_batch_job_error(
                exc,
                BatchJobErrorCode.INTERNAL_ERROR,
                line=13,
                param="custom_id=req-13",
                request_id="req-13",
            )

        assert error.line == 13
        assert error.param == "custom_id=req-13"
        assert error.message.startswith("RuntimeError: boom")

    def test_unknown_exception_logs_job_and_cause_context(self):
        with patch.object(batch_job_module.logger, "error") as mock_error:
            try:
                try:
                    raise ValueError("inner boom")
                except ValueError as cause:
                    raise RuntimeError("outer boom") from cause
            except RuntimeError as exc:
                error = ensure_batch_job_error(
                    exc,
                    BatchJobErrorCode.INTERNAL_ERROR,
                    job=SimpleNamespace(job_id="job-123"),
                )

        assert error.message.startswith("RuntimeError: outer boom")
        mock_error.assert_called_once()
        _, kwargs = mock_error.call_args
        assert kwargs["job_id"] == "job-123"
        assert kwargs["error_type"] == "RuntimeError"
        assert kwargs["cause_type"] == "ValueError"
        assert kwargs["cause_message"] == "inner boom"
        assert "context_type" not in kwargs
        assert kwargs["exc_info"].__class__ is RuntimeError

    def test_unknown_exception_logs_job_id_without_job_object(self):
        with patch.object(batch_job_module.logger, "error") as mock_error:
            try:
                raise RuntimeError("boom")
            except RuntimeError as exc:
                ensure_batch_job_error(
                    exc,
                    BatchJobErrorCode.INTERNAL_ERROR,
                    job_id="job-456",
                )

        _, kwargs = mock_error.call_args
        assert kwargs["job_id"] == "job-456"

    def test_existing_batch_job_error_keeps_existing_context(self):
        original = BatchJobError(
            code=BatchJobErrorCode.INTERNAL_ERROR,
            message="known",
            param="status",
            line=7,
        )

        error = ensure_batch_job_error(original, BatchJobErrorCode.FINALIZING_ERROR)

        assert error is original
        assert error.param == "status"
        assert error.line == 7

    def test_existing_batch_job_error_fills_missing_input_context(self):
        original = BatchJobError(
            code=BatchJobErrorCode.INTERNAL_ERROR,
            message="known",
        )

        error = ensure_batch_job_error(
            original,
            BatchJobErrorCode.FINALIZING_ERROR,
            line=11,
            param="custom_id=req-11",
        )

        assert error is not original
        assert error.message == "known"
        assert error.line == 11
        assert error.param == "custom_id=req-11"


class TestBatchJobErrorFastAPICompatibility:
    """Test BatchJobError compatibility with FastAPI serialization."""

    def test_batch_job_error_pydantic_type_adapter_compatibility(self):
        """Test BatchJobError with Pydantic TypeAdapter (FastAPI requirement)."""
        from pydantic import TypeAdapter

        # Create a BatchJobError instance
        fe = Exception("Pydantic TypeAdapter test")
        error = BatchJobError(
            code=BatchJobErrorCode.FINALIZING_ERROR,
            message=str(fe),
            param="test_param",
            line=100,
        )

        # Create TypeAdapter for BatchJobError
        adapter = TypeAdapter(BatchJobError)

        # Test serialization (this is what was failing)
        serialized = adapter.dump_python(error)

        assert isinstance(serialized, dict)
        assert serialized["code"] == BatchJobErrorCode.FINALIZING_ERROR.value
        assert serialized["message"] == "Pydantic TypeAdapter test"
        assert serialized["param"] == "test_param"
        assert serialized["line"] == 100

    def test_batch_job_error_pydantic_json_serialization(self):
        """Test BatchJobError JSON serialization through Pydantic TypeAdapter."""
        from pydantic import TypeAdapter

        fe = Exception("JSON TypeAdapter test")
        error = BatchJobError(
            code=BatchJobErrorCode.AUTHENTICATION_ERROR,
            message=str(fe),
            param=None,
            line=None,
        )

        adapter = TypeAdapter(BatchJobError)

        # Test JSON serialization
        json_str = adapter.dump_json(error)
        assert json_str is not None

        # Test the JSON content
        parsed = json.loads(json_str)
        assert parsed["code"] == BatchJobErrorCode.AUTHENTICATION_ERROR.value
        assert parsed["message"] == "JSON TypeAdapter test"
        assert "param" not in parsed
        assert "line" not in parsed

    def test_batch_job_error_pydantic_validation_and_serialization_roundtrip(self):
        """Test BatchJobError validation and serialization roundtrip through Pydantic."""
        from pydantic import TypeAdapter

        # Original error
        fe = Exception("Roundtrip test")
        original_error = BatchJobError(
            code=BatchJobErrorCode.PREPARE_OUTPUT_ERROR,
            message=str(fe),
            param="roundtrip_param",
            line=50,
        )

        adapter = TypeAdapter(BatchJobError)

        # Serialize to dict
        error_dict = adapter.dump_python(original_error)

        # Validate back to BatchJobError (roundtrip)
        validated_error = adapter.validate_python(error_dict)

        # Verify the roundtrip worked
        assert isinstance(validated_error, BatchJobError)
        assert validated_error.code == original_error.code
        assert validated_error.message == original_error.message
        assert validated_error.param == original_error.param
        assert validated_error.line == original_error.line

    def test_batch_job_error_list_serialization_for_fastapi(self):
        """Test BatchJobError list serialization for FastAPI responses with errors list."""
        from typing import List

        from pydantic import TypeAdapter

        # Create multiple errors
        exceptions = [
            ValueError("First validation error"),
            FileNotFoundError("Second file error"),
            RuntimeError("Third runtime error"),
        ]

        errors = []
        error_codes = [
            BatchJobErrorCode.INVALID_INPUT_FILE,
            BatchJobErrorCode.AUTHENTICATION_ERROR,
            BatchJobErrorCode.FINALIZING_ERROR,
        ]

        for exc, code in zip(exceptions, error_codes):
            error = BatchJobError(
                code=code, message=str(exc), param=f"param_{code.value}", line=None
            )
            errors.append(error)

        # Test list serialization
        adapter = TypeAdapter(List[BatchJobError])

        # Serialize list of errors
        serialized_errors = adapter.dump_python(errors)

        assert isinstance(serialized_errors, list)
        assert len(serialized_errors) == 3

        # Verify each error was serialized correctly
        for i, serialized_error in enumerate(serialized_errors):
            assert isinstance(serialized_error, dict)
            assert serialized_error["code"] == error_codes[i].value
            assert serialized_error["message"] == str(exceptions[i])
            assert serialized_error["param"] == f"param_{error_codes[i].value}"
            assert "line" not in serialized_error
