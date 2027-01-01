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
import sys
import types
from typing import Dict, List, Optional

import pytest
from azure.core.exceptions import HttpResponseError, ResourceNotFoundError

import aibrix.downloader.azure as azure_module
from aibrix.common.errors import ArgNotCongiuredError, ModelNotFoundError
from aibrix.downloader import download_model
from aibrix.downloader.azure import AzureBlobDownloader
from aibrix.downloader.base import DownloadExtraConfig, get_downloader
from aibrix.runtime.downloaders import (
    AzureBlobArtifactDownloader,
)
from aibrix.runtime.downloaders import (
    get_downloader as get_runtime_downloader,
)


class FakeStream:
    def __init__(self, data: bytes):
        self._data = data

    def readinto(self, fh):
        fh.write(self._data)
        return len(self._data)


class FakeBlobItem:
    def __init__(self, name: str, data: bytes):
        self.name = name
        self.size = len(data)
        self.etag = f'"etag-{name}"'


class FakeBlobClient:
    def __init__(self, client: "FakeBlobServiceClient", container: str, name: str):
        self.client = client
        self.container = container
        self.name = name

    def get_blob_properties(self):
        data = self.client.objects.get(self.container, {}).get(self.name)
        if data is None:
            err = ResourceNotFoundError("BlobNotFound")
            err.status_code = 404
            raise err
        return FakeBlobItem(self.name, data)

    def download_blob(self):
        props = self.get_blob_properties()
        self.client.downloaded.append(self.name)
        return FakeStream(self.client.objects[self.container][props.name])


class FakeContainerClient:
    def __init__(self, client: "FakeBlobServiceClient", container: str):
        self.client = client
        self.container = container

    def get_blob_client(self, blob_name: str) -> FakeBlobClient:
        return FakeBlobClient(self.client, self.container, blob_name)

    def list_blobs(self, name_starts_with: Optional[str] = None, results_per_page=None):
        if self.client.list_error is not None:
            raise self.client.list_error
        prefix = name_starts_with or ""
        self.client.list_prefixes.append(prefix)
        names = sorted(
            n
            for n in self.client.objects.get(self.container, {})
            if n.startswith(prefix)
        )
        if results_per_page is not None:
            names = names[:results_per_page]
        return iter(
            FakeBlobItem(n, self.client.objects[self.container][n]) for n in names
        )


class FakeBlobServiceClient:
    def __init__(self, objects: Dict[str, Dict[str, bytes]]):
        self.objects = objects
        self.downloaded: List[str] = []
        self.list_error: Optional[Exception] = None
        self.list_prefixes: List[str] = []

    def get_container_client(self, container: str) -> FakeContainerClient:
        return FakeContainerClient(self, container)


@pytest.fixture
def azure_client(monkeypatch):
    client = FakeBlobServiceClient(
        {
            "models-container": {
                "models/llama/config.json": b"{}",
                "models/llama/model.safetensors": b"weights",
                "models/llama/tokenizer/vocab.txt": b"vocab",
                "models/llama/": b"",
                "models/llama-2/config.json": b"{}",
                "models/single.bin": b"single",
            }
        }
    )
    monkeypatch.setattr(
        azure_module,
        "_create_blob_service_client",
        lambda download_extra_config, pool_maxsize: client,
    )
    return client


def test_get_downloader_azure(azure_client):
    downloader = get_downloader("az://models-container/models/llama")
    assert isinstance(downloader, AzureBlobDownloader)
    assert downloader.bucket_name == "models-container"
    assert downloader.bucket_path == "models/llama"
    assert downloader.model_name == "llama"


def test_get_downloader_azure_empty_container(azure_client):
    with pytest.raises(ArgNotCongiuredError, match="`bucket_name` is not configured"):
        get_downloader("az://")


def test_get_downloader_azure_empty_path(azure_client):
    with pytest.raises(ArgNotCongiuredError, match="`bucket_path` is not configured"):
        get_downloader("az://models-container/")


def test_get_downloader_azure_access_error(azure_client):
    azure_client.list_error = RuntimeError("403 AuthorizationPermissionMismatch")
    with pytest.raises(ModelNotFoundError):
        get_downloader("az://models-container/models/llama")


def test_download_directory_skips_sibling_and_caches(azure_client, tmp_path):
    download_model(
        model_uri="az://models-container/models/llama",
        local_path=str(tmp_path),
        model_name="llama",
    )

    model_dir = tmp_path / "llama"
    assert (model_dir / "config.json").read_bytes() == b"{}"
    assert (model_dir / "model.safetensors").read_bytes() == b"weights"
    assert (model_dir / "tokenizer" / "vocab.txt").read_bytes() == b"vocab"
    assert not any("llama-2" in name for name in azure_client.downloaded)

    first_count = len(azure_client.downloaded)
    download_model(
        model_uri="az://models-container/models/llama",
        local_path=str(tmp_path),
        model_name="llama",
    )
    assert len(azure_client.downloaded) == first_count


def test_download_single_file(azure_client, tmp_path):
    download_model(
        model_uri="az://models-container/models/single.bin",
        local_path=str(tmp_path),
        model_name="single",
    )
    assert (tmp_path / "single" / "single.bin").read_bytes() == b"single"


def test_download_single_blob_without_list_permission(azure_client, tmp_path):
    """Single-blob read-only SAS (sp=r) cannot list the container."""
    err = RuntimeError("403 AuthorizationPermissionMismatch")
    err.status_code = 403  # type: ignore[attr-defined]
    azure_client.list_error = err

    download_model(
        model_uri="az://models-container/models/single.bin",
        local_path=str(tmp_path),
        model_name="single-sas",
    )
    assert (tmp_path / "single-sas" / "single.bin").read_bytes() == b"single"


def test_create_blob_service_client_auth_modes(monkeypatch):
    calls: List[tuple] = []

    class StubBlobServiceClient:
        def __init__(self, account_url, credential, transport=None):
            calls.append(("init", account_url, credential, transport))

        @classmethod
        def from_connection_string(cls, conn_str, transport=None):
            calls.append(("conn_str", conn_str, transport))
            return cls("from-conn", None, transport)

    class StubDefaultCredential:
        pass

    class StubTransport:
        def __init__(self, connection_pool_maxsize=10):
            self.connection_pool_maxsize = connection_pool_maxsize

    fake_blob_mod = types.ModuleType("azure.storage.blob")
    fake_blob_mod.BlobServiceClient = StubBlobServiceClient  # type: ignore[attr-defined]
    fake_id_mod = types.ModuleType("azure.identity")
    fake_id_mod.DefaultAzureCredential = StubDefaultCredential  # type: ignore[attr-defined]
    fake_transport_mod = types.ModuleType("azure.core.pipeline.transport")
    fake_transport_mod.RequestsTransport = StubTransport  # type: ignore[attr-defined]

    monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob_mod)
    monkeypatch.setitem(sys.modules, "azure.identity", fake_id_mod)
    monkeypatch.setitem(
        sys.modules, "azure.core.pipeline.transport", fake_transport_mod
    )
    for var in (
        "AZURE_STORAGE_CONNECTION_STRING",
        "AZURE_STORAGE_ACCOUNT_NAME",
        "AZURE_STORAGE_ENDPOINT_SUFFIX",
        "AZURE_STORAGE_SAS_TOKEN",
        "AZURE_STORAGE_ACCOUNT_KEY",
    ):
        monkeypatch.delenv(var, raising=False)

    # 1. DefaultAzureCredential via account name
    monkeypatch.setenv("AZURE_STORAGE_ACCOUNT_NAME", "myaccount")
    azure_module._create_blob_service_client(DownloadExtraConfig(), pool_maxsize=16)
    assert calls[-1][0] == "init"
    assert calls[-1][1] == "https://myaccount.blob.core.windows.net"
    assert isinstance(calls[-1][2], StubDefaultCredential)
    assert calls[-1][3].connection_pool_maxsize == 16

    # 2. SAS token strips leading '?'
    monkeypatch.setenv("AZURE_STORAGE_SAS_TOKEN", "?sv=2022-11-02&sig=abc")
    azure_module._create_blob_service_client(DownloadExtraConfig(), pool_maxsize=4)
    assert calls[-1][2] == "sv=2022-11-02&sig=abc"
    assert calls[-1][3].connection_pool_maxsize == 10

    # 3. Connection string takes precedence over ambient account env vars
    calls.clear()
    monkeypatch.setenv(
        "AZURE_STORAGE_CONNECTION_STRING",
        "DefaultEndpointsProtocol=https;AccountName=a",
    )
    azure_module._create_blob_service_client(DownloadExtraConfig(), pool_maxsize=10)
    assert calls[0][0] == "conn_str"

    # 4. Explicit endpoint + sk override both env connection string and env SAS
    calls.clear()
    azure_module._create_blob_service_client(
        DownloadExtraConfig(
            endpoint="https://accountb.blob.core.windows.net",
            sk="explicit-key-b",
        ),
        pool_maxsize=10,
    )
    assert len(calls) == 1
    assert calls[0][0] == "init"
    assert calls[0][1] == "https://accountb.blob.core.windows.net"
    assert calls[0][2] == "explicit-key-b"

    # 5. Explicit sk alone overrides env connection string and env SAS token
    calls.clear()
    azure_module._create_blob_service_client(
        DownloadExtraConfig(sk="?sv=2022-11-02&sig=explicit"),
        pool_maxsize=10,
    )
    assert len(calls) == 1
    assert calls[0][0] == "init"
    assert calls[0][1] == "https://myaccount.blob.core.windows.net"
    assert calls[0][2] == "sv=2022-11-02&sig=explicit"

    # 6. Explicit endpoint alone uses DefaultAzureCredential instead of leaking
    #    ambient connection string or SAS token from another account
    calls.clear()
    azure_module._create_blob_service_client(
        DownloadExtraConfig(endpoint="accountb"),
        pool_maxsize=10,
    )
    assert len(calls) == 1
    assert calls[0][0] == "init"
    assert calls[0][1] == "https://accountb.blob.core.windows.net"
    assert isinstance(calls[0][2], StubDefaultCredential)


def test_cli_explicit_config_overrides_env_two_accounts(monkeypatch, tmp_path):
    """Explicit endpoint/sk must bind to Account B even when env points to Account A."""
    account_a_client = FakeBlobServiceClient(
        {"models": {"demo/config.json": b'{"account": "a"}'}}
    )
    account_b_client = FakeBlobServiceClient(
        {"models": {"demo/config.json": b'{"account": "b"}'}}
    )
    seen: List[tuple] = []

    class MultiAccountBlobServiceClient:
        def __init__(self, account_url, credential, transport=None):
            seen.append(("init", account_url, credential))
            if "accountb" in account_url:
                self._delegate = account_b_client
            else:
                self._delegate = account_a_client

        @classmethod
        def from_connection_string(cls, conn_str, transport=None):
            seen.append(("conn_str", conn_str))
            return cls("https://accounta.blob.core.windows.net", None, transport)

        def get_container_client(self, container):
            return self._delegate.get_container_client(container)

    fake_blob_mod = types.ModuleType("azure.storage.blob")
    fake_blob_mod.BlobServiceClient = MultiAccountBlobServiceClient  # type: ignore[attr-defined]
    fake_id_mod = types.ModuleType("azure.identity")
    fake_id_mod.DefaultAzureCredential = lambda: "default-cred"  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob_mod)
    monkeypatch.setitem(sys.modules, "azure.identity", fake_id_mod)

    # Ambient environment targets Account A via connection string, SAS, and key.
    monkeypatch.setenv(
        "AZURE_STORAGE_CONNECTION_STRING",
        "DefaultEndpointsProtocol=https;AccountName=accounta;AccountKey=key-a",
    )
    monkeypatch.setenv("AZURE_STORAGE_ACCOUNT_NAME", "accounta")
    monkeypatch.setenv("AZURE_STORAGE_SAS_TOKEN", "?sv=2022-11-02&sig=env-sas-a")
    monkeypatch.setenv("AZURE_STORAGE_ACCOUNT_KEY", "env-key-a")

    download_model(
        model_uri="az://models/demo/",
        local_path=str(tmp_path),
        model_name="demo",
        download_extra_config={
            "endpoint": "https://accountb.blob.core.windows.net",
            "sk": "explicit-key-b",
        },
    )

    assert (tmp_path / "demo" / "config.json").read_bytes() == b'{"account": "b"}'
    assert seen == [
        ("init", "https://accountb.blob.core.windows.net", "explicit-key-b")
    ]


def test_runtime_azure_artifact_downloader(monkeypatch, tmp_path):
    fake_client = FakeBlobServiceClient(
        {
            "adapters": {
                "lora/v1/adapter_config.json": b'{"r": 8}',
                "lora/v1/adapter_model.safetensors": b"lora-bytes",
                "lora/single.safetensors": b"single-lora",
            }
        }
    )

    class StubBlobServiceClient:
        def __init__(self, account_url, credential):
            self.account_url = account_url
            self.credential = credential

        def get_container_client(self, container):
            return fake_client.get_container_client(container)

    fake_blob_mod = types.ModuleType("azure.storage.blob")
    fake_blob_mod.BlobServiceClient = StubBlobServiceClient  # type: ignore[attr-defined]
    fake_id_mod = types.ModuleType("azure.identity")
    fake_id_mod.DefaultAzureCredential = lambda: "default-cred"  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob_mod)
    monkeypatch.setitem(sys.modules, "azure.identity", fake_id_mod)
    monkeypatch.setenv("AZURE_STORAGE_ACCOUNT_NAME", "myaccount")
    monkeypatch.delenv("AZURE_STORAGE_CONNECTION_STRING", raising=False)

    rt_downloader = get_runtime_downloader("az://adapters/lora/v1/")
    assert isinstance(rt_downloader, AzureBlobArtifactDownloader)

    # Directory download
    dir_dest = tmp_path / "dir_out"
    asyncio.run(rt_downloader.download("az://adapters/lora/v1/", str(dir_dest)))
    assert (dir_dest / "adapter_config.json").read_bytes() == b'{"r": 8}'
    assert (dir_dest / "adapter_model.safetensors").read_bytes() == b"lora-bytes"

    # Directory download without trailing slash falls back to prefix
    dir_no_slash = tmp_path / "dir_no_slash"
    asyncio.run(rt_downloader.download("az://adapters/lora/v1", str(dir_no_slash)))
    assert (dir_no_slash / "adapter_config.json").read_bytes() == b'{"r": 8}'
    assert (dir_no_slash / "adapter_model.safetensors").read_bytes() == b"lora-bytes"

    # Single-file download
    file_dest = tmp_path / "file_out"
    asyncio.run(
        rt_downloader.download("az://adapters/lora/single.safetensors", str(file_dest))
    )
    assert (file_dest / "single.safetensors").read_bytes() == b"single-lora"

    # Single-file path traversal is refused
    with pytest.raises(ValueError, match="Refusing to write blob outside"):
        asyncio.run(
            rt_downloader.download("az://adapters/..", str(tmp_path / "escape"))
        )

    # Missing prefix raises FileNotFoundError
    with pytest.raises(FileNotFoundError):
        asyncio.run(
            rt_downloader.download("az://adapters/missing/", str(tmp_path / "empty"))
        )


def test_runtime_azure_explicit_creds_override_env_connection_string(
    monkeypatch, tmp_path
):
    fake_client = FakeBlobServiceClient(
        {"adapters": {"lora/single.safetensors": b"from-explicit-account"}}
    )
    seen: List[tuple] = []

    class StubBlobServiceClient:
        def __init__(self, account_url, credential):
            seen.append(("init", account_url, credential))

        @classmethod
        def from_connection_string(cls, conn_str):
            seen.append(("conn_str", conn_str))
            return cls("from-env-conn", None)

        def get_container_client(self, container):
            return fake_client.get_container_client(container)

    fake_blob_mod = types.ModuleType("azure.storage.blob")
    fake_blob_mod.BlobServiceClient = StubBlobServiceClient  # type: ignore[attr-defined]
    fake_id_mod = types.ModuleType("azure.identity")
    fake_id_mod.DefaultAzureCredential = lambda: "default-cred"  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob_mod)
    monkeypatch.setitem(sys.modules, "azure.identity", fake_id_mod)
    monkeypatch.setenv(
        "AZURE_STORAGE_CONNECTION_STRING",
        "DefaultEndpointsProtocol=https;AccountName=poddefault",
    )

    rt_downloader = get_runtime_downloader("az://adapters/lora/single.safetensors")
    out = tmp_path / "explicit_out"
    asyncio.run(
        rt_downloader.download(
            "az://adapters/lora/single.safetensors",
            str(out),
            credentials={
                "azure_storage_account_name": "adapteraccount",
                "azure_storage_account_key": "explicit-key",
            },
        )
    )
    assert (out / "single.safetensors").read_bytes() == b"from-explicit-account"
    assert seen == [
        ("init", "https://adapteraccount.blob.core.windows.net", "explicit-key")
    ]


def test_runtime_azure_error_classification_uses_sdk_types_only(monkeypatch, tmp_path):
    """Status codes / SDK exception types drive classification, not message text."""

    class FailingContainerClient:
        def __init__(self, exc: Exception):
            self._exc = exc
            self.list_called = False

        def get_blob_client(self, blob_name: str):
            exc = self._exc

            class _Blob:
                def download_blob(self):
                    raise exc

            return _Blob()

        def list_blobs(self, name_starts_with=None):
            self.list_called = True
            raise self._exc

    def _run_with_exc(url: str, exc: Exception):
        container = FailingContainerClient(exc)

        class StubBlobServiceClient:
            def __init__(self, account_url, credential):
                pass

            def get_container_client(self, _name):
                return container

        fake_blob_mod = types.ModuleType("azure.storage.blob")
        fake_blob_mod.BlobServiceClient = StubBlobServiceClient  # type: ignore[attr-defined]
        fake_id_mod = types.ModuleType("azure.identity")
        fake_id_mod.DefaultAzureCredential = lambda: "default-cred"  # type: ignore[attr-defined]
        monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob_mod)
        monkeypatch.setitem(sys.modules, "azure.identity", fake_id_mod)
        monkeypatch.setenv("AZURE_STORAGE_ACCOUNT_NAME", "myaccount")
        monkeypatch.delenv("AZURE_STORAGE_CONNECTION_STRING", raising=False)

        rt = AzureBlobArtifactDownloader()
        return rt, container

    # 1. Non-SDK error containing "404" and "403" in message must NOT be
    #    misclassified as FileNotFoundError/PermissionError or trigger prefix fallback.
    rt, container = _run_with_exc(
        "az://adapters/model-404-403.safetensors",
        RuntimeError("transient error reading blob model-404-403.safetensors"),
    )
    with pytest.raises(RuntimeError, match="Azure Blob download error"):
        asyncio.run(
            rt.download("az://adapters/model-404-403.safetensors", str(tmp_path / "r1"))
        )
    assert not container.list_called

    # 2. HttpResponseError with status 500 whose message contains "404"/"403"
    #    must still raise RuntimeError.
    err_500 = HttpResponseError("Server busy for blob-404-403")
    err_500.status_code = 500
    rt, container = _run_with_exc("az://adapters/blob-404-403", err_500)
    with pytest.raises(RuntimeError, match="Azure Blob download error"):
        asyncio.run(rt.download("az://adapters/blob-404-403", str(tmp_path / "r2")))
    assert not container.list_called

    # 3. HttpResponseError with status 403 -> PermissionError
    err_403 = HttpResponseError("Forbidden")
    err_403.status_code = 403
    rt, _ = _run_with_exc("az://adapters/lora/", err_403)
    with pytest.raises(PermissionError, match="Access denied"):
        asyncio.run(rt.download("az://adapters/lora/", str(tmp_path / "r3")))

    # 4. HttpResponseError with status 401 -> PermissionError
    err_401 = HttpResponseError("Unauthorized")
    err_401.status_code = 401
    rt, _ = _run_with_exc("az://adapters/lora/", err_401)
    with pytest.raises(PermissionError, match="Access denied"):
        asyncio.run(rt.download("az://adapters/lora/", str(tmp_path / "r4")))

    # 5. HttpResponseError with status 404 -> FileNotFoundError
    err_404 = HttpResponseError("Not found")
    err_404.status_code = 404
    rt, container = _run_with_exc("az://adapters/missing-dir", err_404)
    with pytest.raises(FileNotFoundError, match="Azure Blob object not found"):
        asyncio.run(rt.download("az://adapters/missing-dir", str(tmp_path / "r5")))
    assert container.list_called
