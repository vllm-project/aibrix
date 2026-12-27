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

"""HTTP-level tests for the batches endpoint in
``aibrix/metadata/api/v1/batch.py``.

Mirrors ``tests/metadata/test_files_api.py``: in-process FastAPI app via
``TestClient``, no K8s, no real inference engine. Coverage focuses on
request-validation (4xx) paths plus list pagination and cancel; the
end-to-end happy path through the worker lives in
``tests/batch/test_e2e_openai_batch_api.py``.
"""

import json
from io import BytesIO
from typing import Any, Dict, List, Optional

import pytest
from fastapi.testclient import TestClient

from aibrix.batch.job_driver.runtime import registered_runtimes
from aibrix.batch.job_entity import (
    BatchJobError,
    BatchJobErrorCode,
    BatchJobState,
    Condition,
    ConditionStatus,
    ConditionType,
)
from aibrix.batch.job_entity.batch_job import parse_completion_window
from aibrix.metadata.api.v1.batch import PUBLIC_GATEWAY_HEADER
from tests.metadata.conftest import create_test_app


def _make_jsonl(lines: List[Dict[str, Any]]) -> BytesIO:
    return BytesIO("\n".join(json.dumps(line) for line in lines).encode("utf-8"))


def _chat_request(custom_id: str = "req-1") -> Dict[str, Any]:
    return {
        "custom_id": custom_id,
        "method": "POST",
        "url": "/v1/chat/completions",
        "body": {
            "model": "gpt-3.5-turbo",
            "messages": [{"role": "user", "content": "hi"}],
        },
    }


def _upload_jsonl(
    client: TestClient, content: BytesIO, filename: str = "input.jsonl"
) -> str:
    """Upload a JSONL via /v1/files and return the file_id."""
    response = client.post(
        "/v1/files",
        files={"file": (filename, content, "application/jsonl")},
        data={"purpose": "batch"},
    )
    assert response.status_code == 200, response.text
    return response.json()["id"]


def _create_chat_batch(
    client: TestClient,
    *,
    extra_spec: Optional[Dict[str, Any]] = None,
    lines: Optional[List[Dict[str, Any]]] = None,
    headers: Optional[Dict[str, str]] = None,
):
    """Upload a valid input file and create a chat/completions batch.

    Returns the raw response object; tests can assert status_code and parse.
    """
    file_id = _upload_jsonl(
        client, _make_jsonl(lines or [_chat_request()]), filename="batch.jsonl"
    )
    spec: Dict[str, Any] = {
        "input_file_id": file_id,
        "endpoint": "/v1/chat/completions",
        "completion_window": "24h",
    }
    if extra_spec:
        spec.update(extra_spec)
    return client.post("/v1/batches", json=spec, headers=headers)


class TestCreateBatch:
    def test_create_chat_completions_happy_path(self):
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(client)
            assert response.status_code == 200, response.text

            body = response.json()
            assert body["object"] == "batch"
            assert body["endpoint"] == "/v1/chat/completions"
            assert parse_completion_window(body["completion_window"]) == 24 * 60 * 60
            # CREATED is surfaced as "scheduling" (awaiting admission); may have
            # already advanced to validating/in_progress by the time we read it.
            assert body["status"] in {"scheduling", "validating", "in_progress"}
            assert body["input_file_id"]
            assert body["created_at"] > 0
            assert body["expires_at"] > body["created_at"]

    def test_create_with_metadata_round_trip(self):
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(
                client, extra_spec={"metadata": {"team": "growth", "trace": "abc"}}
            )
            assert response.status_code == 200, response.text
            assert response.json()["metadata"] == {"team": "growth", "trace": "abc"}

    def test_create_rejects_metadata_over_16_keys(self):
        with TestClient(create_test_app()) as client:
            big_metadata = {f"k{i}": str(i) for i in range(17)}
            response = _create_chat_batch(client, extra_spec={"metadata": big_metadata})
            assert response.status_code == 422

    def test_create_rejects_missing_input_file_id(self):
        with TestClient(create_test_app()) as client:
            response = client.post(
                "/v1/batches",
                json={"endpoint": "/v1/chat/completions", "completion_window": "24h"},
            )
            assert response.status_code == 422

    def test_create_rejects_unknown_endpoint(self):
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, _make_jsonl([_chat_request()]))
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/unknown",
                    "completion_window": "24h",
                },
            )
            assert response.status_code == 422

    def test_create_accepts_supported_completion_window(self):
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, _make_jsonl([_chat_request()]))
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/chat/completions",
                    "completion_window": "12h",
                },
            )
            assert response.status_code == 200
            body = response.json()
            assert parse_completion_window(body["completion_window"]) == 12 * 60 * 60

    def test_create_accepts_custom_completion_window(self):
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, _make_jsonl([_chat_request()]))
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/chat/completions",
                    "completion_window": "48h",
                },
            )
            assert response.status_code == 200
            assert (
                parse_completion_window(response.json()["completion_window"])
                == 48 * 60 * 60
            )

    def test_create_rejects_unknown_input_file(self):
        # Route-level create now only stages the batch and returns 200.
        # The semantic input-file validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        with TestClient(create_test_app()) as client:
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": "does-not-exist",
                    "endpoint": "/v1/chat/completions",
                    "completion_window": "24h",
                },
            )
            assert response.status_code == 200

    def test_create_rejects_input_missing_custom_id(self):
        # Route-level create now only stages the batch and returns 200.
        # The semantic request-line validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        line = _chat_request()
        line.pop("custom_id")
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(client, lines=[line])
            assert response.status_code == 200

    def test_create_rejects_input_url_mismatching_batch_endpoint(self):
        # Route-level create now only stages the batch and returns 200.
        # The semantic request-line validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        line = _chat_request()
        line["url"] = "/v1/embeddings"  # mismatch
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(client, lines=[line])
            assert response.status_code == 200

    def test_create_rejects_embeddings_input_missing_input_field(self):
        # Route-level create now only stages the batch and returns 200.
        # The semantic request-body validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        line = {
            "custom_id": "e1",
            "method": "POST",
            "url": "/v1/embeddings",
            "body": {"model": "text-embedding-ada-002"},
        }
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, _make_jsonl([line]))
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/embeddings",
                    "completion_window": "24h",
                },
            )
            assert response.status_code == 200

    def test_create_rejects_chat_messages_not_list(self):
        # Route-level create now only stages the batch and returns 200.
        # The semantic request-body validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        line = _chat_request()
        line["body"]["messages"] = "not-a-list"
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(client, lines=[line])
            assert response.status_code == 200

    def test_create_rejects_empty_input_file(self):
        # Route-level create now only stages the batch and returns 200.
        # The empty-file validation moved to
        # tests/batch/test_base_job_driver.py under BaseJobDriver.validate_job.
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, BytesIO(b"\n\n  \n"))
            response = client.post(
                "/v1/batches",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/chat/completions",
                    "completion_window": "24h",
                },
            )
            assert response.status_code == 200

    def test_create_trailing_slash_works(self):
        with TestClient(create_test_app()) as client:
            file_id = _upload_jsonl(client, _make_jsonl([_chat_request()]))
            # The batch router registers both '' and '/' paths;
            # redirect_slashes is disabled in build_app so trailing-slash
            # must work without a 307.
            response = client.post(
                "/v1/batches/",
                json={
                    "input_file_id": file_id,
                    "endpoint": "/v1/chat/completions",
                    "completion_window": "24h",
                },
            )
            assert response.status_code == 200, response.text


class TestPublicGatewayRuntime:
    """Only runtimes that start no workload are open to the public gateway."""

    @pytest.mark.parametrize("path", ["/v1/batches", "/v1/batches/"])
    def test_gateway_request_cannot_select_other_runtimes(self, path):
        targets = set(registered_runtimes()) - {"External", "noop"}
        assert {"Kubernetes", "KubernetesJob", "LambdaCloud", "RunPod"} <= targets
        with TestClient(create_test_app()) as client:
            for target in sorted(targets):
                response = client.post(
                    path,
                    json={
                        "input_file_id": "file-1",
                        "endpoint": "/v1/chat/completions",
                        "aibrix": {"runtime": {"target": target}},
                    },
                    headers={PUBLIC_GATEWAY_HEADER: "true"},
                )
                assert response.status_code == 403, (target, response.text)
            assert client.get("/v1/batches").json()["data"] == []

    @pytest.mark.parametrize(
        "extra_spec",
        [
            None,
            {"aibrix": {"model": "m"}},
            {"aibrix": {"runtime": {"target": "External"}}},
        ],
    )
    def test_gateway_request_without_workload_is_accepted(self, extra_spec):
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(
                client,
                extra_spec=extra_spec,
                headers={PUBLIC_GATEWAY_HEADER: "true"},
            )
            assert response.status_code == 200, response.text

    def test_direct_request_can_select_any_runtime(self):
        with TestClient(create_test_app()) as client:
            response = _create_chat_batch(
                client, extra_spec={"aibrix": {"runtime": {"target": "KubernetesJob"}}}
            )
            assert response.status_code == 200, response.text


class TestGetBatch:
    def test_get_existing_batch_round_trip(self):
        with TestClient(create_test_app()) as client:
            create_response = _create_chat_batch(client)
            assert create_response.status_code == 200
            batch_id = create_response.json()["id"]

            get_response = client.get(f"/v1/batches/{batch_id}")
            assert get_response.status_code == 200
            body = get_response.json()
            assert body["id"] == batch_id
            assert body["endpoint"] == "/v1/chat/completions"

    def test_get_unknown_batch_404(self):
        with TestClient(create_test_app()) as client:
            response = client.get("/v1/batches/does-not-exist")
            assert response.status_code == 404
            assert response.json()["error"]["message"] == "Batch not found"


class TestCancelBatch:
    def test_cancel_unknown_batch_404(self):
        with TestClient(create_test_app()) as client:
            response = client.post("/v1/batches/does-not-exist/cancel")
            assert response.status_code == 404
            assert response.json()["error"]["message"] == "Batch not found"

    def test_cancel_pending_batch_marks_cancelling(self):
        # We only assert the synchronous "pending → cancellable" path here.
        # An in_progress batch's cancel is driven asynchronously through
        # the worker and is covered in tests/batch/test_e2e_*.
        # If the local scheduler wins the race and finalizes the job first,
        # the cancel request is rejected with HTTP 409.
        with TestClient(create_test_app()) as client:
            create_response = _create_chat_batch(client)
            assert create_response.status_code == 200
            batch_id = create_response.json()["id"]

            response = client.post(f"/v1/batches/{batch_id}/cancel")
            if response.status_code == 409:
                body = response.json()
                assert body == {
                    "error": {
                        "message": "Cannot cancel a batch with status 'finalized'.",
                        "type": "invalid_request_error",
                    }
                }
                return

            assert response.status_code == 200
            body = response.json()
            assert body["id"] == batch_id
            assert body["status"] in {"cancelling", "cancelled"}

    def test_cancel_rejected_returns_409_without_mutating_job_errors(self):
        app = create_test_app()
        with TestClient(app) as client:
            create_response = _create_chat_batch(client)
            assert create_response.status_code == 200
            batch_id = create_response.json()["id"]

            job_manager = client.app.state.batch_driver.job_manager
            job = job_manager._pending_jobs.pop(batch_id)
            job.status.state = BatchJobState.FINALIZED
            job.status.failed_at = job.status.created_at
            job.status.errors = [
                BatchJobError(code=BatchJobErrorCode.INTERNAL_ERROR, message="")
            ]
            job.status.conditions = [
                Condition(
                    type=ConditionType.FAILED,
                    status=ConditionStatus.TRUE,
                    lastTransitionTime=job.status.created_at,
                    reason=BatchJobErrorCode.INTERNAL_ERROR.value,
                    message="",
                )
            ]
            job_manager._done_jobs[batch_id] = job

            response = client.post(f"/v1/batches/{batch_id}/cancel")
            assert response.status_code == 409
            assert response.json() == {
                "error": {
                    "message": "Cannot cancel a batch with status 'finalized'.",
                    "type": "invalid_request_error",
                }
            }

            get_response = client.get(f"/v1/batches/{batch_id}")
            assert get_response.status_code == 200
            get_body = get_response.json()
            assert get_body["status"] == "failed"
            assert get_body["errors"] is not None
            assert [error["code"] for error in get_body["errors"]["data"]] == [
                "internal_error"
            ]


class TestListBatches:
    def test_list_empty(self):
        with TestClient(create_test_app()) as client:
            response = client.get("/v1/batches")
            assert response.status_code == 200
            body = response.json()
            assert body["object"] == "list"
            assert body["data"] == []
            assert body["has_more"] is False
            assert "first_id" not in body
            assert "last_id" not in body

    def test_list_with_limit_reports_has_more(self):
        with TestClient(create_test_app()) as client:
            ids = [_create_chat_batch(client).json()["id"] for _ in range(3)]
            response = client.get("/v1/batches", params={"limit": 2})
            assert response.status_code == 200
            body = response.json()
            assert len(body["data"]) == 2
            assert body["has_more"] is True
            assert body["first_id"] == body["data"][0]["id"]
            assert body["last_id"] == body["data"][-1]["id"]
            # All returned ids must be a subset of the ones we created.
            returned = {item["id"] for item in body["data"]}
            assert returned.issubset(set(ids))

    def test_list_with_after_cursor_pages(self):
        with TestClient(create_test_app()) as client:
            for _ in range(3):
                _create_chat_batch(client)
            page1 = client.get("/v1/batches", params={"limit": 2}).json()
            page2 = client.get(
                "/v1/batches", params={"limit": 2, "after": page1["last_id"]}
            ).json()
            assert len(page2["data"]) == 1
            assert page2["has_more"] is False
            # Page 2's first item must not be in page 1.
            page1_ids = {item["id"] for item in page1["data"]}
            assert page2["data"][0]["id"] not in page1_ids

    def test_list_after_unknown_cursor_returns_empty(self):
        with TestClient(create_test_app()) as client:
            _create_chat_batch(client)
            response = client.get("/v1/batches", params={"after": "no-such-id"})
            assert response.status_code == 200
            body = response.json()
            assert body["data"] == []
            assert body["has_more"] is False

    @pytest.mark.parametrize("limit", [0, 101])
    def test_list_rejects_out_of_range_limit(self, limit):
        with TestClient(create_test_app()) as client:
            response = client.get("/v1/batches", params={"limit": limit})
            assert response.status_code == 422


class TestAibrixModelField:
    """The serving identifier rides under ``extra_body.aibrix.model``.

    Regression guard for the 422 ``extra_forbidden`` that fired when the
    request-entry schema (``AibrixExtension``, ``extra='forbid'``) lacked the
    ``model`` field that the console BFF started sending. The value must also
    survive the conversion into the internal job spec so the renderer can pin
    ``--served-model-name`` and ``BatchResponse.model`` can echo it.
    """

    def test_entry_schema_accepts_model(self):
        from aibrix.metadata.api.v1.batch import BatchSpec

        spec = BatchSpec.model_validate(
            {
                "input_file_id": "file-1",
                "endpoint": "/v1/chat/completions",
                "aibrix": {
                    "model": "Qwen/Qwen3.5-32B",
                    "model_template": {"name": "A30-2"},
                },
            }
        )
        assert spec.aibrix is not None
        assert spec.aibrix.model == "Qwen/Qwen3.5-32B"

    def test_model_survives_internal_spec_conversion(self):
        from aibrix.metadata.api.v1.batch import BatchSpec

        spec = BatchSpec.model_validate(
            {
                "input_file_id": "file-1",
                "endpoint": "/v1/chat/completions",
                "aibrix": {
                    "model": "Qwen/Qwen3.5-32B",
                    "model_template": {"name": "A30-2"},
                },
            }
        )
        job_spec = BatchSpec.newBatchJobSpec(spec)
        assert job_spec.model == "Qwen/Qwen3.5-32B"

    def test_model_is_optional(self):
        # The wire schema stays permissive: External / standalone requests may
        # omit model, and deploy-bound requests fall back to the template name.
        from aibrix.metadata.api.v1.batch import BatchSpec

        spec = BatchSpec.model_validate(
            {
                "input_file_id": "file-1",
                "endpoint": "/v1/chat/completions",
                "aibrix": {"model_template": {"name": "A30-2"}},
            }
        )
        assert spec.aibrix.model is None
        assert BatchSpec.newBatchJobSpec(spec).model is None
