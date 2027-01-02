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

"""JobManifestRenderer end-to-end tests.

Each test builds inline registries via LocalFileSource so no
Kubernetes cluster is required.
"""

import json
from pathlib import Path

import pytest
import yaml

from aibrix import envs
from aibrix.batch.job_entity import (
    AibrixMetadata,
    BatchJobSpec,
    BatchJobTransformer,
    BatchProfileRef,
    ClientConfig,
    CompletionWindow,
    ModelTemplateRef,
)
from aibrix.batch.manifest import (
    EndpointNotSupported,
    ForbiddenOverride,
    JobManifestRenderer,
    ProfileNotFound,
    RenderError,
    TemplateNotFound,
    UnsupportedDeploymentMode,
)
from aibrix.batch.template import (
    local_profile_registry,
    local_template_registry,
)

# ─────────────────────────────────────────────────────────────────────────────
# Fixtures
# ─────────────────────────────────────────────────────────────────────────────

_TESTDATA_DIR = Path(__file__).parents[1] / "testdata"


def _write_yaml(path: Path, obj) -> Path:
    path.write_text(yaml.safe_dump(obj))
    return path


def _load_testdata_yaml(name: str):
    return yaml.safe_load((_TESTDATA_DIR / name).read_text())


def _vllm_template(name="vllm-prod", count=4, **engine_args):
    return {
        "name": name,
        "version": "v1",
        "status": "active",
        "spec": {
            "engine": {
                "type": "vllm",
                "version": "0.6.3",
                "image": "vllm/vllm-openai:v0.6.3",
                "serve_args": ["--port=8000"],
            },
            "model_source": {"type": "huggingface", "uri": "Qwen/Qwen2.5-7B"},
            "accelerator": {"type": "H100", "count": count},
            "parallelism": {"tp": count},
            "engine_args": engine_args,
            "supported_endpoints": ["/v1/chat/completions", "/v1/embeddings"],
            "deployment_mode": "dedicated",
        },
    }


def _mock_template(name="mock"):
    return {
        "name": name,
        "version": "v1",
        "status": "active",
        "spec": {
            "engine": {
                "type": "mock",
                "version": "0.1",
                "image": "aibrix/vllm-mock:nightly",
            },
            "model_source": {"type": "local", "uri": "/x"},
            "accelerator": {"type": "cpu", "count": 1},
            "parallelism": {"tp": 1},
            "supported_endpoints": ["/v1/chat/completions"],
        },
    }


def _sglang_template(name="sglang-prod", count=1, **engine_args):
    return {
        "name": name,
        "version": "v1",
        "status": "active",
        "spec": {
            "engine": {
                "type": "sglang",
                "version": "0.4.6",
                "image": "lmsysorg/sglang:latest",
                "serve_args": ["--port=8000"],
            },
            "model_source": {"type": "huggingface", "uri": "Qwen/Qwen2.5-7B"},
            "accelerator": {"type": "H100-SXM-80GB", "count": count},
            "parallelism": {"tp": count},
            "engine_args": engine_args,
            "supported_endpoints": ["/v1/chat/completions"],
            "deployment_mode": "dedicated",
        },
    }


def _profile(name="default-profile"):
    spec = {
        "scheduling": {"completion_window": "24h"},
    }
    return {
        "name": name,
        "spec": spec,
    }


@pytest.fixture
def renderer_factory(tmp_path):
    """Build a renderer from inline templates + profiles."""

    def _build(templates, profiles, default_profile="default-profile"):
        t_path = _write_yaml(tmp_path / "t.yaml", templates)
        p_path = _write_yaml(
            tmp_path / "p.yaml",
            {"default": default_profile, "items": profiles},
        )
        treg = local_template_registry(t_path)
        preg = local_profile_registry(p_path)
        treg.reload()
        preg.reload()
        return JobManifestRenderer(treg, preg)

    return _build


def _spec(model_template="vllm-prod", endpoint="/v1/chat/completions", **kw):
    return BatchJobSpec.from_strings(
        input_file_id="file-1",
        endpoint=endpoint,
        completion_window="24h",
        model_template_name=model_template,
        **kw,
    )


def _engine_container(manifest):
    return next(
        c
        for c in manifest["spec"]["template"]["spec"]["initContainers"]
        if c["name"] == "llm-engine"
    )


def _worker_container(manifest):
    return next(
        c
        for c in manifest["spec"]["template"]["spec"]["containers"]
        if c["name"] == "batch-worker"
    )


class TestRenderJobExample:
    def test_k8s_job_example_matches_yaml(self, renderer_factory, monkeypatch):
        monkeypatch.setenv("STORAGE_TYPE", "local")
        monkeypatch.setenv("WORKER_STORAGE_LOCAL_PATH", "/tmp/aibrix-storage")
        template = _mock_template()
        template["spec"]["engine"]["health_endpoint"] = "/ready"
        r = renderer_factory(
            templates=[template],
            profiles=[_profile(name="example-profile")],
            default_profile="example-profile",
        )
        spec = _spec(model_template="mock")
        spec.metadata = {"team": "infra", "project": "p"}

        rendered = r.render(
            session_id="example-session",
            spec=spec,
            job_name="batch-job-template",
        )

        assert rendered == _load_testdata_yaml("k8s_job_example.yaml")


# ─────────────────────────────────────────────────────────────────────────────
# Happy paths
# ─────────────────────────────────────────────────────────────────────────────


class TestRendererHappyPath:
    def test_vllm_h100x4(self, renderer_factory):
        r = renderer_factory(
            templates=[
                _vllm_template(
                    count=4, max_num_batched_tokens=32768, enable_prefix_caching=True
                )
            ],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec(), job_name="batch-1")
        assert m["metadata"]["name"] == "batch-1"
        # Templates are provider-agnostic; namespace is the system default.
        assert m["metadata"]["namespace"] == "default"
        engine = _engine_container(m)
        assert engine["image"] == "vllm/vllm-openai:v0.6.3"
        assert engine["resources"]["limits"]["nvidia.com/gpu"] == "4"
        # vLLM args: tp + engine args
        args = " ".join(engine["args"])
        assert "--tensor-parallel-size 4" in args
        assert "--max-num-batched-tokens 32768" in args
        assert "--enable-prefix-caching" in args

    def test_sglang_template_renders_launch_args(self, renderer_factory):
        template = _sglang_template(
            count=4,
            max_model_len=32768,
            max_num_seqs=64,
            gpu_memory_utilization=0.9,
            block_size=16,
            enable_prefix_caching=True,
        )
        template["spec"]["parallelism"] = {"tp": 2, "pp": 2}

        r = renderer_factory(
            templates=[template],
            profiles=[_profile()],
        )

        m = r.render(
            session_id="s1",
            spec=_spec(model_template="sglang-prod"),
            job_name="batch-sglang",
        )
        engine = _engine_container(m)
        args = " ".join(engine["args"])

        assert engine["image"] == "lmsysorg/sglang:latest"
        assert engine["ports"][0]["containerPort"] == 8000
        assert "--model-path Qwen/Qwen2.5-7B" in args
        assert "--tp 2" in args
        assert "--pipeline-parallel-size 2" in args
        assert "--context-length 32768" in args
        assert "--max-running-requests 64" in args
        assert "--mem-fraction-static 0.9" in args
        assert "--page-size 16" in args
        assert "--enable-prefix-caching" in args

    def test_mock_template_no_gpu_resources(self, renderer_factory):
        r = renderer_factory(
            templates=[_mock_template()],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec(model_template="mock"))
        engine = _engine_container(m)
        assert engine["image"] == "aibrix/vllm-mock:nightly"
        # CPU accelerator: no GPU resources
        assert "resources" not in engine
        # Mock uses shell wrapper
        assert engine["command"] == ["/bin/sh", "-c"]

    def test_storage_env_injected(self, renderer_factory, monkeypatch):
        monkeypatch.setenv("STORAGE_TYPE", "s3")
        monkeypatch.setattr(envs, "STORAGE_AWS_ACCESS_KEY_ID", "test-access-key-value")
        monkeypatch.setattr(
            envs, "STORAGE_AWS_SECRET_ACCESS_KEY", "test-secret-key-value"
        )
        monkeypatch.setattr(envs, "STORAGE_AWS_REGION", "us-east-1")
        monkeypatch.setattr(envs, "STORAGE_AWS_BUCKET", "bucket")
        r = renderer_factory(
            templates=[_vllm_template(count=1)],  # tp default 1, count=1
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env_names = {e["name"] for e in worker["env"]}
        assert "STORAGE_TYPE" in env_names
        assert "STORAGE_AWS_ACCESS_KEY_ID" in env_names
        assert "STORAGE_AWS_BUCKET" in env_names
        assert "test-access-key-value" not in json.dumps(m)
        assert "test-secret-key-value" not in json.dumps(m)

    def test_tos_storage_env_injected(self, renderer_factory, monkeypatch):
        monkeypatch.setenv("STORAGE_TYPE", "tos")
        monkeypatch.setenv("WORKER_STORAGE_TOS_ENDPOINT", "http://tos.worker")
        monkeypatch.setattr(envs, "STORAGE_TOS_VERSION", "v2")
        monkeypatch.setattr(envs, "STORAGE_TOS_ACCESS_KEY", "ak")
        monkeypatch.setattr(envs, "STORAGE_TOS_SECRET_KEY", "sk")
        monkeypatch.setattr(envs, "STORAGE_TOS_ENDPOINT", "http://tos.metadata")
        monkeypatch.setattr(envs, "STORAGE_TOS_REGION", "cn-beijing")
        monkeypatch.setattr(envs, "STORAGE_TOS_BUCKET", "bucket")
        monkeypatch.setattr(envs, "STORAGE_TOS_ENABLE_CRC", True)
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"]}
        assert env["STORAGE_TYPE"] == "tos"
        assert env["STORAGE_TOS_VERSION"] == "v2"
        references = {
            e["name"]: e["valueFrom"]["secretKeyRef"]
            for e in worker["env"]
            if "secretKeyRef" in e.get("valueFrom", {})
        }
        assert references["STORAGE_TOS_ACCESS_KEY"] == {
            "name": "aibrix-tos-credentials",
            "key": "access-key",
        }
        assert references["STORAGE_TOS_SECRET_KEY"] == {
            "name": "aibrix-tos-credentials",
            "key": "secret-key",
        }
        assert env["STORAGE_TOS_ENDPOINT"] == "http://tos.worker"
        assert env["STORAGE_TOS_REGION"] == "cn-beijing"
        assert env["STORAGE_TOS_BUCKET"] == "bucket"
        assert env["STORAGE_TOS_ENABLE_CRC"] == "true"

    def test_local_storage_env_injected(self, renderer_factory, monkeypatch):
        monkeypatch.setenv("STORAGE_TYPE", "local")
        monkeypatch.setenv("WORKER_STORAGE_LOCAL_PATH", "/tmp/aibrix-storage")
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"]}
        assert env["STORAGE_TYPE"] == "local"
        assert env["STORAGE_LOCAL_PATH"] == "/tmp/aibrix-storage"

    def test_azure_workload_identity_wired_on_worker_pod(
        self, renderer_factory, monkeypatch
    ):
        monkeypatch.setenv("STORAGE_TYPE", "azure")
        monkeypatch.setenv("WORKER_STORAGE_AZURE_SERVICE_ACCOUNT", "azure-batch-sa")
        monkeypatch.setenv(
            "WORKER_STORAGE_AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000001"
        )
        monkeypatch.setattr(envs, "STORAGE_AZURE_CONTAINER", "batch-data")
        monkeypatch.setattr(envs, "STORAGE_AZURE_ACCOUNT_NAME", "myaccount")
        monkeypatch.setattr(envs, "STORAGE_AZURE_CONNECTION_STRING", None)
        monkeypatch.setattr(envs, "STORAGE_AZURE_ACCOUNT_KEY", None)
        monkeypatch.setattr(envs, "STORAGE_AZURE_SAS_TOKEN", None)
        monkeypatch.setattr(envs, "STORAGE_AZURE_ACCOUNT_URL", None)
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        pod_template = m["spec"]["template"]
        assert (
            pod_template["metadata"]["labels"]["azure.workload.identity/use"] == "true"
        )
        assert pod_template["spec"]["serviceAccountName"] == "azure-batch-sa"
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"]}
        assert env["STORAGE_TYPE"] == "azure"
        assert env["STORAGE_AZURE_CONTAINER"] == "batch-data"
        assert env["AZURE_CLIENT_ID"] == "00000000-0000-0000-0000-000000000001"

    def test_default_profile_used_when_omitted(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
            default_profile="default-profile",
        )
        m = r.render(session_id="s1", spec=_spec())
        # Default profile name persisted as annotation
        ann = m["spec"]["template"]["metadata"]["annotations"]
        assert ann["batch.job.aibrix.ai/profile-name"] == "default-profile"

    def test_explicit_profile_overrides_default(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile("default-profile"), _profile("alt")],
        )
        spec = _spec(profile_name="alt")
        m = r.render(session_id="s1", spec=spec)
        ann = m["spec"]["template"]["metadata"]["annotations"]
        assert ann["batch.job.aibrix.ai/profile-name"] == "alt"

    def test_inline_template_and_profile_bypass_registry_lookup(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(name="registry-template", count=1)],
            profiles=[_profile(name="registry-profile")],
        )
        inline_template = _mock_template(name="inline-template")
        inline_profile = _profile(name="inline-profile")
        spec = BatchJobSpec(
            input_file_id="file-1",
            endpoint="/v1/chat/completions",
            completion_window=CompletionWindow.TWENTY_FOUR_HOURS.expires_at(),
            aibrix=AibrixMetadata(
                model_template=ModelTemplateRef(
                    name=inline_template["name"],
                    version=inline_template["version"],
                    spec=inline_template["spec"],
                ),
                profile=BatchProfileRef(
                    name=inline_profile["name"],
                    spec=inline_profile["spec"],
                ),
            ),
        )

        m = r.render(session_id="s1", spec=spec)

        ann = m["spec"]["template"]["metadata"]["annotations"]
        assert ann["batch.job.aibrix.ai/model-template-name"] == "inline-template"
        assert ann["batch.job.aibrix.ai/profile-name"] == "inline-profile"

    def test_per_batch_metadata_persisted(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        spec = _spec()
        spec.metadata = {"team": "infra", "project": "p"}
        m = r.render(session_id="s1", spec=spec)
        ann = m["spec"]["template"]["metadata"]["annotations"]
        assert ann["batch.job.aibrix.ai/metadata.team"] == "infra"
        assert ann["batch.job.aibrix.ai/metadata.project"] == "p"

    def test_completion_window_drives_deadline(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        spec = _spec()
        spec.completion_window = CompletionWindow.SIX_HOURS.expires_at()
        m = r.render(session_id="s1", spec=spec)
        assert m["spec"]["activeDeadlineSeconds"] == 21600  # 6h

    def test_parallelism_override(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec(), parallelism=3)
        assert m["spec"]["parallelism"] == 3
        assert m["spec"]["completions"] == 3


# ─────────────────────────────────────────────────────────────────────────────
# Override paths
# ─────────────────────────────────────────────────────────────────────────────


class TestRendererOverrides:
    def test_engine_args_override(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1, max_num_seqs=256)],
            profiles=[_profile()],
        )
        spec = _spec(template_overrides={"engine_args": {"max_num_seqs": 1024}})
        m = r.render(session_id="s1", spec=spec)
        engine = _engine_container(m)
        idx = engine["args"].index("--max-num-seqs")
        assert engine["args"][idx + 1] == "1024"

    def test_forbidden_override_field_rejected(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        spec = _spec(template_overrides={"accelerator": {"count": 8}})
        with pytest.raises(ForbiddenOverride):
            r.render(session_id="s1", spec=spec)

    def test_invalid_override_value_rejected(self, renderer_factory):
        from pydantic import ValidationError

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        spec = _spec(
            template_overrides={"engine_args": {"gpu_memory_utilization": 2.0}}
        )
        # Renderer's merge step re-validates via EngineArgsSpec
        with pytest.raises(ValidationError):
            r.render(session_id="s1", spec=spec)


# ─────────────────────────────────────────────────────────────────────────────
# Validation / error paths
# ─────────────────────────────────────────────────────────────────────────────


class TestRendererValidation:
    def test_missing_template_raises(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        spec = _spec(model_template=None, job_id="job-123")
        assert spec.aibrix is not None
        assert spec.aibrix.job_id == "job-123"
        with pytest.raises(RenderError, match="aibrix.model_template"):
            r.render(session_id="s1", spec=spec)

    def test_template_not_found(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        with pytest.raises(TemplateNotFound):
            r.render(session_id="s1", spec=_spec(model_template="missing"))

    def test_profile_not_found(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        spec = _spec(profile_name="missing-profile")
        with pytest.raises(ProfileNotFound):
            r.render(session_id="s1", spec=spec)

    def test_no_default_and_no_profile_raises(self, tmp_path):
        # Profiles list has no 'default' field; spec doesn't pick one
        t_path = _write_yaml(tmp_path / "t.yaml", [_vllm_template(count=1)])
        p_path = _write_yaml(tmp_path / "p.yaml", {"items": [_profile("p")]})
        treg = local_template_registry(t_path)
        preg = local_profile_registry(p_path)
        treg.reload()
        preg.reload()
        r = JobManifestRenderer(treg, preg)
        with pytest.raises(RenderError, match="no profile"):
            r.render(session_id="s1", spec=_spec())

    def test_endpoint_not_in_supported(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        # _vllm_template supports chat/completions and embeddings
        with pytest.raises(EndpointNotSupported):
            r.render(session_id="s1", spec=_spec(endpoint="/v1/completions"))

    def test_rejects_shared_deployment_mode(self, renderer_factory):
        t = _vllm_template(count=1)
        t["spec"]["deployment_mode"] = "shared"
        r = renderer_factory(templates=[t], profiles=[_profile()])
        with pytest.raises(UnsupportedDeploymentMode):
            r.render(session_id="s1", spec=_spec())

    def test_rejects_external_deployment_mode(self, renderer_factory):
        t = _vllm_template(count=1)
        t["spec"]["deployment_mode"] = "external"
        r = renderer_factory(templates=[t], profiles=[_profile()])
        with pytest.raises(UnsupportedDeploymentMode):
            r.render(session_id="s1", spec=_spec())


# ─────────────────────────────────────────────────────────────────────────────
# Roundtrip: rendered manifest -> annotations -> BatchJobSpec
# ─────────────────────────────────────────────────────────────────────────────


class TestRendererRoundtrip:
    def test_annotations_extract_back_to_spec(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile(name="vllm-profile")],
        )
        spec = _spec(
            template_overrides={"engine_args": {"max_num_seqs": 512}},
            profile_name="vllm-profile",
            profile_overrides={"scheduling": {"max_concurrency": 16}},
        )
        spec.metadata = {"team": "x"}
        spec.opts = {"priority": "high", "max_retries": "3"}
        m = r.render(session_id="s1", spec=spec)
        extracted = BatchJobTransformer._extract_batch_job_spec(
            m["spec"]["template"]["metadata"]["annotations"], m["spec"]
        )
        assert extracted.input_file_id == spec.input_file_id
        assert extracted.endpoint == spec.endpoint
        assert extracted.model_template_name == "vllm-prod"
        # The renderer roundtrips the resolved version even when the spec
        # didn't pin one (the _vllm_template fixture defaults to "v1").
        assert extracted.model_template_version == "v1"
        assert extracted.profile_name == "vllm-profile"
        assert extracted.metadata == {"team": "x"}
        assert extracted.opts == {"priority": "high", "max_retries": "3"}
        assert extracted.template_overrides == {"engine_args": {"max_num_seqs": 512}}
        assert extracted.profile_overrides == {"scheduling": {"max_concurrency": 16}}

    def test_annotations_roundtrip_client_config(self, renderer_factory):
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile(name="vllm-profile")],
        )
        spec = _spec(profile_name="vllm-profile")
        assert spec.aibrix is not None
        spec.aibrix.client = ClientConfig.model_validate(
            {
                "max_concurrency": 64,
                "adaptive_concurrency": True,
                "adaptive_max_factor": 8,
                "retry_policy": {
                    "max_retries": 5,
                    "base_delay_seconds": 2,
                    "max_delay_seconds": 10,
                    "no_endpoint_max_retries": 7,
                },
            }
        )

        m = r.render(session_id="s1", spec=spec)
        extracted = BatchJobTransformer._extract_batch_job_spec(
            m["spec"]["template"]["metadata"]["annotations"], m["spec"]
        )

        assert extracted.aibrix is not None
        assert extracted.aibrix.client is not None
        assert extracted.aibrix.client.max_concurrency == 64
        assert extracted.aibrix.client.retry_policy is not None
        assert extracted.aibrix.client.retry_policy.max_delay_seconds == 10


class TestMetastoreEnv:
    """Regression tests for the Redis-metastore env var injection.

    The legacy controller applied two patches per batch (storage +
    metastore). The renderer must keep emitting REDIS_HOST/PORT/DB
    when the process metastore is Redis, otherwise the worker can't
    find the kv store and crashes silently.
    """

    def test_redis_metastore_env_injected(self, renderer_factory, monkeypatch):
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env_names = {e["name"] for e in _worker_container(m)["env"]}
        assert "REDIS_HOST" in env_names
        assert "REDIS_PORT" in env_names
        assert "REDIS_DB" in env_names

    def test_non_redis_metastore_emits_no_redis_env(
        self, renderer_factory, monkeypatch
    ):
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.LOCAL
        )
        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env_names = {e["name"] for e in _worker_container(m)["env"]}
        assert "REDIS_HOST" not in env_names

    def test_worker_redis_host_overrides_metadata_redis_host(
        self, renderer_factory, monkeypatch
    ):
        """Metadata may use ``REDIS_HOST=localhost`` (port-forwarded
        for an off-cluster dev process), but workers running in-cluster
        need a Service DNS name. WORKER_REDIS_HOST is the override
        that lets the two views diverge."""
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.setenv("REDIS_HOST", "localhost")
        monkeypatch.setenv("WORKER_REDIS_HOST", "redis.default.svc.cluster.local")
        monkeypatch.setenv("WORKER_REDIS_PORT", "16379")

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env = {
            e["name"]: e["value"] for e in _worker_container(m)["env"] if "value" in e
        }
        assert env["REDIS_HOST"] == "redis.default.svc.cluster.local"
        assert env["REDIS_PORT"] == "16379"

    def test_worker_redis_host_falls_back_to_redis_host(
        self, renderer_factory, monkeypatch
    ):
        """When metadata and workers share the same Redis address (the
        common in-cluster production case), the operator only needs to
        set REDIS_HOST."""
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.delenv("WORKER_REDIS_HOST", raising=False)
        monkeypatch.delenv("WORKER_REDIS_PORT", raising=False)
        monkeypatch.setattr(envs, "STORAGE_REDIS_HOST", "redis-shared.aibrix.svc")
        monkeypatch.setattr(envs, "STORAGE_REDIS_PORT", "16379")

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env = {
            e["name"]: e["value"] for e in _worker_container(m)["env"] if "value" in e
        }
        assert env["REDIS_HOST"] == "redis-shared.aibrix.svc"
        assert env["REDIS_PORT"] == "16379"

    def test_worker_redis_password_injected_as_secret_ref(
        self, renderer_factory, monkeypatch
    ):
        """An authenticated metastore needs the worker to receive the Redis
        password. It is delivered via a Secret reference so the password is
        never written into the rendered pod spec as a literal value."""
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.setenv("WORKER_REDIS_PASSWORD_SECRET_NAME", "aibrix-redis")
        monkeypatch.setenv("WORKER_REDIS_PASSWORD_SECRET_KEY", "redis-password")

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env = {e["name"]: e for e in _worker_container(m)["env"]}
        assert "value" not in env["REDIS_PASSWORD"]
        secret_ref = env["REDIS_PASSWORD"]["valueFrom"]["secretKeyRef"]
        assert secret_ref == {"name": "aibrix-redis", "key": "redis-password"}

    def test_redis_password_secret_ref_omitted_when_unset(
        self, renderer_factory, monkeypatch
    ):
        """Without the Secret env vars the worker emits no REDIS_PASSWORD entry,
        so the Deployment path and no-auth dev setups stay unchanged."""
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.delenv("WORKER_REDIS_PASSWORD_SECRET_NAME", raising=False)
        monkeypatch.delenv("WORKER_REDIS_PASSWORD_SECRET_KEY", raising=False)

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env_names = {e["name"] for e in _worker_container(m)["env"]}
        assert "REDIS_PASSWORD" not in env_names

    def test_worker_redis_password_partial_config_warns(
        self, renderer_factory, monkeypatch
    ):
        """A half-configured secret (only the name or only the key) injects no
        REDIS_PASSWORD and logs a warning so the misconfiguration is visible."""
        from unittest import mock

        from aibrix.batch.manifest import storage_env
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.setenv("WORKER_REDIS_PASSWORD_SECRET_NAME", "aibrix-redis")
        monkeypatch.delenv("WORKER_REDIS_PASSWORD_SECRET_KEY", raising=False)
        log = mock.Mock()
        monkeypatch.setattr(storage_env, "logger", log)

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env_names = {e["name"] for e in _worker_container(m)["env"]}
        assert "REDIS_PASSWORD" not in env_names
        log.warning.assert_called_once()
        assert "partial" in log.warning.call_args.args[0].lower()

    def test_worker_redis_password_warns_when_metastore_password_unwired(
        self, renderer_factory, monkeypatch
    ):
        """A metastore password with no worker secret ref leaves the worker
        unable to authenticate, so the renderer logs a warning."""
        from unittest import mock

        from aibrix import envs
        from aibrix.batch.manifest import storage_env
        from aibrix.batch.storage import batch_metastore
        from aibrix.storage import StorageType

        monkeypatch.setattr(
            batch_metastore, "get_metastore_type", lambda: StorageType.REDIS
        )
        monkeypatch.delenv("WORKER_REDIS_PASSWORD_SECRET_NAME", raising=False)
        monkeypatch.delenv("WORKER_REDIS_PASSWORD_SECRET_KEY", raising=False)
        monkeypatch.setattr(envs, "STORAGE_REDIS_PASSWORD", "s3cr3t")
        log = mock.Mock()
        monkeypatch.setattr(storage_env, "logger", log)

        r = renderer_factory(
            templates=[_vllm_template(count=1)],
            profiles=[_profile()],
        )
        m = r.render(session_id="s1", spec=_spec())
        env_names = {e["name"] for e in _worker_container(m)["env"]}
        assert "REDIS_PASSWORD" not in env_names
        log.warning.assert_called_once()
        assert "no worker secret ref" in log.warning.call_args.args[0]


class TestMockEngineOverrideNoop:
    def test_mock_template_ignores_engine_args_override(self, renderer_factory, caplog):
        r = renderer_factory(
            templates=[_mock_template()],
            profiles=[_profile()],
        )
        spec = _spec(
            model_template="mock",
            template_overrides={"engine_args": {"max_num_seqs": 256}},
        )
        m = r.render(session_id="s1", spec=spec)
        engine = _engine_container(m)
        # Mock engine args derived from serve_args / fallback only;
        # overridden engine_args do NOT appear.
        joined = " ".join(engine["args"])
        assert "--max-num-seqs" not in joined


class TestSuspendLogic:
    """Regression: K8s Job suspend must be True until file IDs are ready.

    suspend=True means "do not create Pods". A Job with missing file
    annotations should stay suspended until an external reconciler
    patches in the IDs and unsuspends.
    """

    def _make_prepared_job(self, **status_kwargs):
        """Build a minimal BatchJob with the given status fields populated."""
        from datetime import datetime, timezone

        from aibrix.batch.job_entity import (
            BatchJob,
            BatchJobSpec,
            BatchJobState,
            BatchJobStatus,
            ObjectMeta,
            RequestCountStats,
            TypeMeta,
        )

        # BatchJobStatus uses camelCase aliases on populate; build via the
        # validate API so populate-by-name works for our snake_case kwargs.
        status_data = {
            "jobID": "test-job-uid",
            "state": BatchJobState.CREATED,
            "requestCounts": RequestCountStats(),
            "createdAt": datetime.now(timezone.utc),
        }
        # Map snake_case test kwargs to camelCase aliases.
        alias_map = {
            "output_file_id": "outputFileID",
            "temp_output_file_id": "tempOutputFileID",
            "error_file_id": "errorFileID",
            "temp_error_file_id": "tempErrorFileID",
        }
        for k, v in status_kwargs.items():
            status_data[alias_map.get(k, k)] = v

        return BatchJob(
            sessionID="sess",
            typeMeta=TypeMeta(apiVersion="batch/v1", kind="Job"),
            metadata=ObjectMeta(name="x", namespace="default"),
            spec=BatchJobSpec(input_file_id="f", endpoint="/v1/chat/completions"),
            status=BatchJobStatus.model_validate(status_data),
        )

    def test_no_prepared_job_keeps_suspended(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        m = r.render(session_id="s1", spec=_spec(), prepared_job=None)
        assert m["spec"]["suspend"] is True

    def test_partial_file_ids_keeps_suspended(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        prepared = self._make_prepared_job(
            output_file_id="out-1",
            # temp_output / error / temp_error all missing
        )
        m = r.render(session_id="s1", spec=_spec(), prepared_job=prepared)
        assert m["spec"]["suspend"] is True

    def test_all_file_ids_unsuspends(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        prepared = self._make_prepared_job(
            output_file_id="out-1",
            temp_output_file_id="tmp-out-1",
            error_file_id="err-1",
            temp_error_file_id="tmp-err-1",
        )
        m = r.render(session_id="s1", spec=_spec(), prepared_job=prepared)
        assert m["spec"]["suspend"] is False
        ann = m["spec"]["template"]["metadata"]["annotations"]
        assert ann["batch.job.aibrix.ai/output-file-id"] == "out-1"
        assert ann["batch.job.aibrix.ai/error-file-id"] == "err-1"


class TestLlmReadyEndpoint:
    """Regression: LLM_READY_ENDPOINT must follow template's port + health_endpoint."""

    def test_default_port_and_health(self, renderer_factory):
        r = renderer_factory(templates=[_vllm_template(count=1)], profiles=[_profile()])
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"] if "value" in e}
        # vllm template default health_endpoint=/health (from EngineSpec default)
        assert env["LLM_READY_ENDPOINT"] == "http://localhost:8000/health"

    def test_custom_port_in_serve_args(self, renderer_factory):
        t = _vllm_template(count=1)
        t["spec"]["engine"]["serve_args"] = ["--port=9001"]
        r = renderer_factory(templates=[t], profiles=[_profile()])
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"] if "value" in e}
        assert env["LLM_READY_ENDPOINT"] == "http://localhost:9001/health"

    def test_custom_health_endpoint(self, renderer_factory):
        t = _vllm_template(count=1)
        t["spec"]["engine"]["health_endpoint"] = "/v1/healthz"
        r = renderer_factory(templates=[t], profiles=[_profile()])
        m = r.render(session_id="s1", spec=_spec())
        worker = _worker_container(m)
        env = {e["name"]: e.get("value") for e in worker["env"] if "value" in e}
        assert env["LLM_READY_ENDPOINT"] == "http://localhost:8000/v1/healthz"

    def test_engine_readiness_probe_matches(self, renderer_factory):
        """Engine container probe and worker LLM_READY_ENDPOINT must agree."""
        t = _vllm_template(count=1)
        t["spec"]["engine"]["serve_args"] = ["--port=7000"]
        t["spec"]["engine"]["health_endpoint"] = "/ping"
        r = renderer_factory(templates=[t], profiles=[_profile()])
        m = r.render(session_id="s1", spec=_spec())
        engine = _engine_container(m)
        worker = _worker_container(m)

        probe = engine["readinessProbe"]["httpGet"]
        assert probe["port"] == 7000
        assert probe["path"] == "/ping"

        env = {e["name"]: e.get("value") for e in worker["env"] if "value" in e}
        assert env["LLM_READY_ENDPOINT"] == "http://localhost:7000/ping"


class TestEngineSidecar:
    @pytest.mark.parametrize("template", [_vllm_template(), _mock_template()])
    def test_engine_is_native_sidecar(self, renderer_factory, template):
        renderer = renderer_factory([template], [_profile()])
        manifest = renderer.render("session", _spec(model_template=template["name"]))
        pod = manifest["spec"]["template"]["spec"]
        assert "shareProcessNamespace" not in pod
        assert [c["name"] for c in pod["containers"]] == ["batch-worker"]
        assert [c["name"] for c in pod["initContainers"]] == [
            "network-config",
            "llm-engine",
        ]
        engine = pod["initContainers"][1]
        assert engine["restartPolicy"] == "Always"
        # The worker owns readiness timeout; a startupProbe must not prevent
        # it from starting and reporting an engine startup failure.
        assert "startupProbe" not in engine

    @pytest.mark.parametrize("template", [_vllm_template(), _mock_template()])
    def test_network_config_container(self, renderer_factory, template):
        renderer = renderer_factory([template], [_profile()])
        manifest = renderer.render("session", _spec(model_template=template["name"]))
        pod = manifest["spec"]["template"]["spec"]
        copy, engine = pod["initContainers"]
        assert engine["securityContext"]["capabilities"]["drop"] == ["NET_RAW"]
        assert "restartPolicy" not in copy
        assert "volumeMounts" not in engine
        assert copy["image"] == pod["containers"][0]["image"]
        mounts = pod["containers"][0]["volumeMounts"]
        assert {m["mountPath"]: m["subPath"] for m in mounts} == {
            "/etc/hosts": "hosts",
            "/etc/resolv.conf": "resolv.conf",
        }
        assert all(m["readOnly"] for m in mounts)
        assert pod["volumes"] == [{"name": mounts[0]["name"], "emptyDir": {}}]

    def test_mock_engine_forwards_sigterm(self, renderer_factory):
        renderer = renderer_factory([_mock_template()], [_profile()])
        manifest = renderer.render("session", _spec(model_template="mock"))
        # The shell stays PID 1 and forwards SIGTERM to the app.
        assert _engine_container(manifest)["args"] == [
            "trap 'kill $pid' TERM; python app.py & pid=$!; wait $pid"
        ]

    def test_azure_identity_skips_engine(self, renderer_factory, monkeypatch):
        monkeypatch.setenv("STORAGE_TYPE", "azure")
        monkeypatch.setenv("WORKER_STORAGE_AZURE_WORKLOAD_IDENTITY", "true")
        renderer = renderer_factory([_mock_template()], [_profile()])
        manifest = renderer.render("session", _spec(model_template="mock"))
        metadata = manifest["spec"]["template"]["metadata"]
        assert metadata["labels"]["azure.workload.identity/use"] == "true"
        assert (
            metadata["annotations"]["azure.workload.identity/skip-containers"]
            == "network-config;llm-engine"
        )

    @pytest.mark.parametrize(
        "storage_type,access_key,skipped",
        [
            ("s3", None, "network-config,llm-engine"),
            ("s3", "test-access-key", None),
            ("local", None, None),
        ],
    )
    def test_aws_identity_skips_engine(
        self, renderer_factory, monkeypatch, storage_type, access_key, skipped
    ):
        monkeypatch.setenv("STORAGE_TYPE", storage_type)
        monkeypatch.setattr(envs, "STORAGE_AWS_ACCESS_KEY_ID", access_key)
        monkeypatch.setattr(envs, "STORAGE_AWS_SECRET_ACCESS_KEY", access_key)
        renderer = renderer_factory([_mock_template()], [_profile()])
        manifest = renderer.render("session", _spec(model_template="mock"))
        annotations = manifest["spec"]["template"]["metadata"].get("annotations", {})
        assert annotations.get("eks.amazonaws.com/skip-containers") == skipped
