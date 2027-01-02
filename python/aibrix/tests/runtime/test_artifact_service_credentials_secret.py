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

import os
from unittest.mock import AsyncMock, patch

import pytest

from aibrix.openapi.protocol import LoadLoraAdapterRuntimeRequest
from aibrix.runtime.artifact_service import ArtifactDelegationService


@pytest.fixture
def mount(tmp_path):
    path = tmp_path / "secrets"
    path.mkdir()
    return path


@pytest.fixture
def service(tmp_path, mount):
    return ArtifactDelegationService(
        local_dir=str(tmp_path / "adapters"), credentials_mount=str(mount)
    )


def _symlink(target, link):
    try:
        os.symlink(target, link)
    except (OSError, NotImplementedError):
        pytest.skip("symlinks unavailable on this platform")


class TestCredentialsSecretValidation:
    """credentials_secret must name something inside credentials_mount."""

    @pytest.mark.parametrize(
        "name",
        [
            "..",
            ".",
            "../other",
            "a/../b",
            "/abs/path",
            "name/with/slash",
            "name\\with\\backslash",
            "name\x00null",
            "name\n",
            ".hidden",
            "-leading-dash",
            "a" * 254,
        ],
    )
    def test_rejects_unsafe_names(self, service, name):
        with pytest.raises(ValueError):
            service._load_credentials(name)

    @pytest.mark.parametrize(
        "name", ["hf-secret", "team.hf-secret", "huggingface_token", "a", "a" * 253]
    )
    def test_accepts_valid_names(self, service, mount, name):
        assert service._get_secret_path(name) == str(mount.resolve() / name)

    def test_symlink_outside_mount_is_rejected(self, service, mount, tmp_path):
        outside = tmp_path / "outside"
        outside.mkdir()
        _symlink(outside, mount / "linked")
        with pytest.raises(ValueError):
            service._load_credentials("linked")


class TestLoadCredentials:
    """Valid secrets keep loading."""

    def test_reads_secret_directory(self, service, mount):
        secret = mount / "hf-secret"
        secret.mkdir()
        (secret / "huggingface_token").write_text("value\n")
        assert service._load_credentials("hf-secret") == {"huggingface_token": "value"}

    def test_reads_kubernetes_symlink_layout(self, service, mount):
        """Kubernetes links each key to ..data, which links to a dated folder."""
        dated = mount / "..2026_12_29"
        dated.mkdir()
        (dated / "huggingface_token").write_text("value")
        _symlink("..2026_12_29", mount / "..data")
        _symlink("..data/huggingface_token", mount / "huggingface_token")
        assert service._load_credentials() == {"huggingface_token": "value"}
        assert service._load_credentials("huggingface_token") == {"default": "value"}

    def test_missing_secret_returns_empty(self, service):
        assert service._load_credentials("not-mounted") == {}


@pytest.mark.asyncio
async def test_load_request_with_unsafe_secret_never_downloads(service):
    request = LoadLoraAdapterRuntimeRequest(
        lora_name="adapter",
        artifact_url="huggingface://org/adapter",
        credentials_secret="../other",
    )
    engine = AsyncMock()
    with patch("aibrix.runtime.artifact_service.get_downloader") as get_downloader:
        response = await service.load_adapter_with_delegation(request, engine)

    assert response.status == "error"
    assert "Invalid credentials_secret" in response.message
    get_downloader.assert_not_called()
    engine.load_lora_adapter.assert_not_called()
