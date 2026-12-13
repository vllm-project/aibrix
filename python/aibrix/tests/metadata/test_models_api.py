# Copyright 2025 The Aibrix Team.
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

"""
Tests for the metadata models API.

Test Coverage:
- K8sModelDiscovery: Kubernetes-based model discovery without caching
- Models API: /v1/models endpoint for listing available models
"""

import os
from unittest.mock import patch

import pytest
from fastapi.testclient import TestClient
from kubernetes.client.models import V1ObjectMeta, V1Pod, V1PodStatus

# Set required environment variable before importing
os.environ.setdefault("SECRET_KEY", "test-secret-key-for-testing")

# Try importing, skip tests if dependencies missing
try:
    from aibrix.metadata.api.v1.models import K8sModelDiscovery
    from aibrix.metadata.app import build_app, build_app_args

    DEPENDENCIES_AVAILABLE = True
except ModuleNotFoundError as e:
    DEPENDENCIES_AVAILABLE = False
    SKIP_REASON = f"Missing dependency: {e}"

pytestmark = pytest.mark.skipif(
    not DEPENDENCIES_AVAILABLE,
    reason="Dependencies not available. Run: poetry install --with dev",
)


class TestK8sModelDiscovery:
    """Tests for K8sModelDiscovery class."""

    @patch("kubernetes.config.load_kube_config")
    @patch("kubernetes.config.load_incluster_config")
    @patch("kubernetes.client.CoreV1Api")
    def test_get_base_models_from_pods(
        self, mock_core_v1, mock_incluster_config, mock_kube_config
    ):
        """Test getting base models from pods."""
        from kubernetes import config as k8s_config

        # Mock config loading to avoid real K8s config
        mock_incluster_config.side_effect = k8s_config.ConfigException("Not in cluster")

        # Mock pods with model label
        mock_pod1 = V1Pod(
            metadata=V1ObjectMeta(
                name="model-pod-1",
                labels={
                    "model.aibrix.ai/name": "llama-3-8b",
                },
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_pod2 = V1Pod(
            metadata=V1ObjectMeta(
                name="model-pod-2",
                labels={
                    "model.aibrix.ai/name": "llama-3-8b",
                },
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_pod3 = V1Pod(
            metadata=V1ObjectMeta(
                name="model-pod-3",
                labels={
                    "model.aibrix.ai/name": "mistral-7b",
                },
            ),
            status=V1PodStatus(phase="Running"),
        )
        # Pod with pending status should be excluded
        mock_pod4 = V1Pod(
            metadata=V1ObjectMeta(
                name="model-pod-4",
                labels={
                    "model.aibrix.ai/name": "gpt-4",
                },
            ),
            status=V1PodStatus(phase="Pending"),
        )
        # Ray worker pod should be excluded
        mock_pod5 = V1Pod(
            metadata=V1ObjectMeta(
                name="ray-worker-1",
                labels={
                    "model.aibrix.ai/name": "ray-model",
                    "ray.io/node-type": "worker",
                },
            ),
            status=V1PodStatus(phase="Running"),
        )

        mock_core_v1.return_value.list_pod_for_all_namespaces.return_value.items = [
            mock_pod1,
            mock_pod2,
            mock_pod3,
            mock_pod4,
            mock_pod5,
        ]

        discovery = K8sModelDiscovery()
        models = discovery.get_base_models_from_pods()

        # Should only include Running pods, exclude Ray workers and duplicates
        assert models == {"llama-3-8b", "mistral-7b"}

    @patch("kubernetes.config.load_kube_config")
    @patch("kubernetes.config.load_incluster_config")
    @patch("kubernetes.client.CustomObjectsApi")
    def test_get_adapter_models_from_crds(
        self, mock_custom_objects, mock_incluster_config, mock_kube_config
    ):
        """Test getting adapter models from ModelAdapter CRDs."""
        from kubernetes import config as k8s_config

        # Mock config loading to avoid real K8s config
        mock_incluster_config.side_effect = k8s_config.ConfigException("Not in cluster")

        mock_adapters = {
            "items": [
                {
                    "metadata": {"name": "lora-adapter-1"},
                },
                {
                    "metadata": {"name": "lora-adapter-2"},
                },
            ]
        }

        mock_custom_objects.return_value.list_cluster_custom_object.return_value = (
            mock_adapters
        )

        discovery = K8sModelDiscovery()
        models = discovery.get_adapter_models_from_crds()

        assert models == {"lora-adapter-1", "lora-adapter-2"}

    @patch("kubernetes.config.load_kube_config")
    @patch("kubernetes.config.load_incluster_config")
    @patch("kubernetes.client.CustomObjectsApi")
    @patch("kubernetes.client.CoreV1Api")
    def test_get_all_models(
        self,
        mock_core_v1,
        mock_custom_objects,
        mock_incluster_config,
        mock_kube_config,
    ):
        """Test getting all models (base + adapters)."""
        from kubernetes import config as k8s_config

        # Mock config loading to avoid real K8s config
        mock_incluster_config.side_effect = k8s_config.ConfigException("Not in cluster")

        # Mock base models
        mock_pod = V1Pod(
            metadata=V1ObjectMeta(
                name="model-pod",
                labels={"model.aibrix.ai/name": "llama-3-8b"},
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_core_v1.return_value.list_pod_for_all_namespaces.return_value.items = [
            mock_pod
        ]

        # Mock adapters
        mock_adapters = {
            "items": [
                {"metadata": {"name": "lora-adapter-1"}},
            ]
        }
        mock_custom_objects.return_value.list_cluster_custom_object.return_value = (
            mock_adapters
        )

        discovery = K8sModelDiscovery()
        models = discovery.get_all_models()

        # Should be sorted list of all models
        assert models == ["llama-3-8b", "lora-adapter-1"]


class TestModelsAPI:
    """Integration tests for /v1/models API."""

    @pytest.fixture(autouse=True)
    def _reset_k8s_discovery_singleton(self):
        """Reset the module-level k8s_discovery singleton around each test.

        models.k8s_discovery caches its CoreV1Api/CustomObjectsApi the first
        time it is used (init_k8s_clients only initializes when core_api is
        None). Without this reset, the first API test's mocked clients leak
        into later tests, making this module order-dependent (e.g. under
        pytest-randomly).
        """
        from aibrix.metadata.api.v1 import models as models_module

        models_module.k8s_discovery.core_api = None
        models_module.k8s_discovery.custom_api = None
        yield
        models_module.k8s_discovery.core_api = None
        models_module.k8s_discovery.custom_api = None

    @patch("kubernetes.config.load_kube_config")
    @patch("kubernetes.config.load_incluster_config")
    @patch("kubernetes.client.CustomObjectsApi")
    @patch("kubernetes.client.CoreV1Api")
    def test_list_models_endpoint(
        self,
        mock_core_v1,
        mock_custom_objects,
        mock_incluster_config,
        mock_kube_config,
    ):
        """Test /v1/models/ endpoint returns model list."""
        from kubernetes import config as k8s_config

        # Mock config loading to avoid real K8s config
        mock_incluster_config.side_effect = k8s_config.ConfigException("Not in cluster")

        # Mock K8s responses
        mock_pod1 = V1Pod(
            metadata=V1ObjectMeta(
                name="llama-3-8b-pod",
                labels={"model.aibrix.ai/name": "llama-3-8b"},
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_pod2 = V1Pod(
            metadata=V1ObjectMeta(
                name="mistral-7b-pod",
                labels={"model.aibrix.ai/name": "mistral-7b"},
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_core_v1.return_value.list_pod_for_all_namespaces.return_value.items = [
            mock_pod1,
            mock_pod2,
        ]

        mock_adapters = {
            "items": [
                {"metadata": {"name": "lora-adapter-1"}},
            ]
        }
        mock_custom_objects.return_value.list_cluster_custom_object.return_value = (
            mock_adapters
        )

        args = build_app_args(
            disable_batch_api=True,
            disable_file_api=True,
            enable_k8s_support=True,
        )
        app = build_app(args)
        client = TestClient(app)

        # Test endpoint (note: API_V1_STR = "/v1" so endpoint is /v1/models/)
        response = client.get("/v1/models/")
        assert response.status_code == 200

        data = response.json()
        assert data["object"] == "list"
        assert len(data["data"]) == 3

        # Verify model structure
        model_ids = [model["id"] for model in data["data"]]
        assert "llama-3-8b" in model_ids
        assert "mistral-7b" in model_ids
        assert "lora-adapter-1" in model_ids

        for model in data["data"]:
            assert model["object"] == "model"
            assert "id" in model
            assert "created" in model
            assert "owned_by" in model
            assert model["owned_by"] == "aibrix"

    @patch("aibrix.metadata.api.v1.models.k8s_discovery.get_all_models")
    def test_list_models_returns_empty_when_k8s_support_disabled(
        self, mock_get_all_models
    ):
        """Disabled K8s support should short-circuit model discovery."""
        args = build_app_args(
            disable_batch_api=True,
            disable_file_api=True,
            enable_k8s_support=False,
        )
        app = build_app(args)
        client = TestClient(app)

        response = client.get("/v1/models/")
        assert response.status_code == 200
        assert response.json() == {"object": "list", "data": []}
        mock_get_all_models.assert_not_called()

    @patch("kubernetes.config.load_kube_config")
    @patch("kubernetes.config.load_incluster_config")
    @patch("kubernetes.client.CustomObjectsApi")
    @patch("kubernetes.client.CoreV1Api")
    def test_list_models_trailing_slash_optional(
        self,
        mock_core_v1,
        mock_custom_objects,
        mock_incluster_config,
        mock_kube_config,
    ):
        """Both /v1/models and /v1/models/ must return 200 (regression for #1740).

        build_app sets redirect_slashes=False, so the router has to register the
        no-trailing-slash path explicitly (mirroring files.py / batch.py); a bare
        /v1/models otherwise 404s instead of getting a 307 redirect.
        """
        from kubernetes import config as k8s_config

        mock_incluster_config.side_effect = k8s_config.ConfigException("Not in cluster")

        mock_pod = V1Pod(
            metadata=V1ObjectMeta(
                name="llama-3-8b-pod",
                labels={"model.aibrix.ai/name": "llama-3-8b"},
            ),
            status=V1PodStatus(phase="Running"),
        )
        mock_core_v1.return_value.list_pod_for_all_namespaces.return_value.items = [
            mock_pod,
        ]
        mock_custom_objects.return_value.list_cluster_custom_object.return_value = {
            "items": []
        }

        args = build_app_args(
            disable_batch_api=True,
            disable_file_api=True,
            enable_k8s_support=True,
        )
        app = build_app(args)
        client = TestClient(app)

        # No trailing slash: the path that used to 404 (#1740).
        resp_no_slash = client.get("/v1/models")
        assert resp_no_slash.status_code == 200

        # Trailing slash keeps working, and both forms hit the same handler.
        resp_slash = client.get("/v1/models/")
        assert resp_slash.status_code == 200
        assert resp_no_slash.json() == resp_slash.json()

    @pytest.mark.asyncio
    async def test_list_models_runs_off_event_loop_with_request_timeout(self):
        """list_models must not block the asyncio event loop on sync k8s calls."""
        import threading
        from types import SimpleNamespace

        from aibrix.metadata.api.v1 import models as models_module

        loop_thread_id = threading.get_ident()
        observed_thread_ids: list[int] = []
        request = SimpleNamespace(
            app=SimpleNamespace(state=SimpleNamespace(enable_k8s_support=True))
        )

        def fake_get_all_models() -> list[str]:
            observed_thread_ids.append(threading.get_ident())
            return ["qwen2.5-0.5b"]

        with patch.object(
            models_module.k8s_discovery,
            "get_all_models",
            side_effect=fake_get_all_models,
        ):
            resp = await models_module.list_models(request=request)  # type: ignore[arg-type]

        assert [m.id for m in resp.data] == ["qwen2.5-0.5b"]
        assert observed_thread_ids and observed_thread_ids[0] != loop_thread_id
        assert models_module.K8sModelDiscovery.REQUEST_TIMEOUT == (5, 10)
