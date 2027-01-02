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
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional

import pytest

from aibrix.batch.manifest.storage_env import build_storage_env
from aibrix.storage import (
    AzureBlobStorage,
    StorageConfig,
    StorageType,
    create_storage,
)
from aibrix.storage.base import PutObjectOptions


class FakeHttpError(Exception):
    def __init__(
        self, message: str, status_code: int, error_code: Optional[str] = None
    ):
        super().__init__(message)
        self.status_code = status_code
        self.error_code = error_code


class FakeContentSettings:
    def __init__(
        self,
        content_type: Optional[str] = None,
        cache_control: Optional[str] = None,
        content_disposition: Optional[str] = None,
        content_encoding: Optional[str] = None,
        content_language: Optional[str] = None,
    ):
        self.content_type = content_type
        self.cache_control = cache_control
        self.content_disposition = content_disposition
        self.content_encoding = content_encoding
        self.content_language = content_language


class FakeBlobBlock:
    def __init__(self, block_id: str):
        self.id = block_id


class FakeDownloadStream:
    def __init__(self, data: bytes):
        self._data = data

    def readall(self) -> bytes:
        return self._data

    def chunks(self):
        yield self._data


class FakePager:
    def __init__(self, items: List[Any], page_size: int):
        self._items = items
        self._page_size = max(1, page_size)
        self.continuation_token: Optional[str] = None

    def by_page(self, continuation_token: Optional[str] = None):
        start = int(continuation_token) if continuation_token else 0

        class _PageIter:
            def __init__(self, items: List[Any], offset: int, size: int):
                self._items = items
                self._offset = offset
                self._size = size
                self.continuation_token: Optional[str] = None

            def __iter__(self):
                return self

            def __next__(self):
                if self._offset >= len(self._items):
                    raise StopIteration
                end = self._offset + self._size
                page = self._items[self._offset : end]
                self._offset = end
                self.continuation_token = str(end) if end < len(self._items) else None
                return page

        return _PageIter(self._items, start, self._page_size)


class FakeBlobClient:
    def __init__(self, store: "FakeStore", key: str):
        self.store = store
        self.key = key

    def upload_blob(
        self,
        data: Any,
        overwrite: bool = True,
        content_settings: Any = None,
        metadata: Optional[dict[str, str]] = None,
        match_condition: Any = None,
    ):
        exists = self.key in self.store.blobs
        if not overwrite and exists:
            raise FakeHttpError("BlobAlreadyExists", 409, "BlobAlreadyExists")
        if match_condition == "IfPresent" and not exists:
            raise FakeHttpError("BlobNotFound", 404, "BlobNotFound")
        if isinstance(data, bytes):
            payload = data
        elif hasattr(data, "read"):
            payload = data.read()
        else:
            payload = b"".join(data)
        self.store.blobs[self.key] = {
            "data": payload,
            "content_settings": content_settings or FakeContentSettings(),
            "metadata": dict(metadata or {}),
            "etag": f'"etag-{len(payload)}"',
            "last_modified": datetime(2026, 12, 13, tzinfo=timezone.utc),
        }

    def download_blob(self, offset: Optional[int] = None, length: Optional[int] = None):
        entry = self.store.blobs.get(self.key)
        if entry is None:
            raise FakeHttpError("BlobNotFound", 404, "BlobNotFound")
        data = entry["data"]
        start = offset or 0
        sliced = data[start : start + length] if length is not None else data[start:]
        return FakeDownloadStream(sliced)

    def delete_blob(self):
        if self.key not in self.store.blobs:
            raise FakeHttpError("BlobNotFound", 404, "BlobNotFound")
        del self.store.blobs[self.key]

    def get_blob_properties(self):
        entry = self.store.blobs.get(self.key)
        if entry is None:
            raise FakeHttpError("BlobNotFound", 404, "BlobNotFound")
        return types.SimpleNamespace(
            name=self.key,
            size=len(entry["data"]),
            etag=entry["etag"],
            last_modified=entry["last_modified"],
            content_settings=entry["content_settings"],
            metadata=entry["metadata"],
            blob_tier="Hot",
            version_id=None,
            server_encrypted=True,
        )

    def stage_block(self, block_id: str, data: bytes):
        self.store.staged.setdefault(self.key, {})[block_id] = data

    def commit_block_list(
        self,
        block_list: List[FakeBlobBlock],
        content_settings: Any = None,
        metadata: Optional[dict[str, str]] = None,
    ):
        staged = self.store.staged.get(self.key, {})
        payload = b"".join(staged[blk.id] for blk in block_list)
        self.store.blobs[self.key] = {
            "data": payload,
            "content_settings": content_settings or FakeContentSettings(),
            "metadata": dict(metadata or {}),
            "etag": f'"etag-mp-{len(payload)}"',
            "last_modified": datetime(2026, 12, 13, tzinfo=timezone.utc),
        }


class FakeContainerClient:
    def __init__(self, store: "FakeStore"):
        self.store = store

    def get_blob_client(self, key: str) -> FakeBlobClient:
        return FakeBlobClient(self.store, key)

    def delete_blobs(self, *keys: str):
        for k in keys:
            self.store.blobs.pop(k, None)

    def list_blobs(self, name_starts_with: str = "", results_per_page: int = 1000):
        keys = sorted(
            k for k in self.store.blobs if k.startswith(name_starts_with or "")
        )
        items = [types.SimpleNamespace(name=k) for k in keys]
        pager = FakePager(items, results_per_page)

        class _IterablePager:
            def __iter__(self):
                return iter(items)

            def by_page(self, continuation_token=None):
                return pager.by_page(continuation_token)

        return _IterablePager()

    def walk_blobs(
        self,
        name_starts_with: str = "",
        delimiter: str = "/",
        results_per_page: int = 1000,
    ):
        prefix = name_starts_with or ""
        seen: List[str] = []
        for k in sorted(self.store.blobs):
            if not k.startswith(prefix):
                continue
            rest = k[len(prefix) :]
            if delimiter in rest:
                entry = prefix + rest.split(delimiter, 1)[0] + delimiter
            else:
                entry = k
            if entry not in seen:
                seen.append(entry)
        items = [types.SimpleNamespace(name=n) for n in seen]
        return FakePager(items, results_per_page)


class FakeStore:
    def __init__(self):
        self.blobs: Dict[str, Dict[str, Any]] = {}
        self.staged: Dict[str, Dict[str, bytes]] = {}


@pytest.fixture
def azure_storage(monkeypatch):
    store = FakeStore()

    class StubBlobServiceClient:
        def __init__(self, account_url, credential, transport=None, retry_total=3):
            self.account_url = account_url
            self.credential = credential

        @classmethod
        def from_connection_string(cls, conn_str, transport=None, retry_total=3):
            return cls("from-conn", None, transport, retry_total)

        def get_container_client(self, container_name: str):
            return FakeContainerClient(store)

    fake_core = types.ModuleType("azure.core")
    fake_core.MatchConditions = types.SimpleNamespace(IfPresent="IfPresent")  # type: ignore[attr-defined]
    fake_transport = types.ModuleType("azure.core.pipeline.transport")
    fake_transport.RequestsTransport = lambda connection_pool_maxsize=10: object()  # type: ignore[attr-defined]
    fake_id = types.ModuleType("azure.identity")
    fake_id.DefaultAzureCredential = lambda: "default-cred"  # type: ignore[attr-defined]
    fake_blob = types.ModuleType("azure.storage.blob")
    fake_blob.BlobServiceClient = StubBlobServiceClient  # type: ignore[attr-defined]
    fake_blob.BlobBlock = FakeBlobBlock  # type: ignore[attr-defined]
    fake_blob.ContentSettings = FakeContentSettings  # type: ignore[attr-defined]

    monkeypatch.setitem(sys.modules, "azure.core", fake_core)
    monkeypatch.setitem(sys.modules, "azure.core.pipeline.transport", fake_transport)
    monkeypatch.setitem(sys.modules, "azure.identity", fake_id)
    monkeypatch.setitem(sys.modules, "azure.storage.blob", fake_blob)

    storage = create_storage(
        StorageType.AZURE,
        container_name="test-container",
        account_name="myaccount",
        config=StorageConfig(multipart_threshold=64),
    )
    assert isinstance(storage, AzureBlobStorage)
    return storage, store


def test_create_azure_storage_requires_container():
    with pytest.raises(ValueError, match="container_name is required"):
        create_storage(StorageType.AZURE)


def test_azure_storage_crud_range_and_conditionals(azure_storage):
    storage, _ = azure_storage

    async def _run():
        assert storage.get_type() == StorageType.AZURE
        assert await storage.put_object(
            "a/hello.txt",
            b"0123456789",
            content_type="text/plain",
            metadata={"env": "test"},
        )
        assert await storage.object_exists("a/hello.txt")
        assert not await storage.object_exists("a/missing.txt")
        assert await storage.get_object_size("a/hello.txt") == 10
        assert await storage.get_object("a/hello.txt") == b"0123456789"
        # Inclusive range
        assert (
            await storage.get_object("a/hello.txt", range_start=2, range_end=5)
            == b"2345"
        )
        assert await storage.get_object("a/hello.txt", range_start=7) == b"789"

        meta = await storage.head_object("a/hello.txt")
        assert meta.content_length == 10
        assert meta.content_type == "text/plain"
        assert meta.metadata == {"env": "test"}

        # Conditional NX / XX
        assert not await storage.put_object(
            "a/hello.txt", b"new", options=PutObjectOptions(set_if_not_exists=True)
        )
        assert await storage.put_object(
            "a/hello.txt", b"updated", options=PutObjectOptions(set_if_exists=True)
        )
        assert await storage.get_object("a/hello.txt") == b"updated"
        assert not await storage.put_object(
            "a/nope.txt", b"x", options=PutObjectOptions(set_if_exists=True)
        )

        # Copy & delete
        await storage.copy_object("a/hello.txt", "b/copied.txt")
        assert await storage.get_object("b/copied.txt") == b"updated"
        await storage.delete_object("a/hello.txt")
        await storage.delete_object("a/hello.txt")  # idempotent
        assert not await storage.object_exists("a/hello.txt")

        with pytest.raises(FileNotFoundError):
            await storage.get_object("a/hello.txt")

    asyncio.run(_run())


def test_azure_storage_list_pagination_and_batch_delete(azure_storage):
    storage, _ = azure_storage

    async def _run():
        for name in ("dir/a.txt", "dir/b.txt", "dir/sub/c.txt", "other/d.txt"):
            await storage.put_object(name, b"x")

        page1, tok = await storage.list_objects(prefix="dir/", limit=2)
        assert page1 == ["dir/a.txt", "dir/b.txt"]
        assert tok is not None
        page2, tok2 = await storage.list_objects(
            prefix="dir/", limit=2, continuation_token=tok
        )
        assert page2 == ["dir/sub/c.txt"]
        assert tok2 is None

        delim, _ = await storage.list_objects(prefix="dir/", delimiter="/")
        assert delim == ["dir/a.txt", "dir/b.txt", "dir/sub/"]

        after, _ = await storage.list_objects(prefix="dir/", after_key="dir/a.txt")
        assert after == ["dir/b.txt", "dir/sub/c.txt"]

        await storage.delete_objects(["dir/a.txt", "dir/b.txt"])
        assert not await storage.object_exists("dir/a.txt")
        assert await storage.object_exists("dir/sub/c.txt")

    asyncio.run(_run())


def test_azure_storage_native_multipart(azure_storage):
    storage, _ = azure_storage

    async def _run():
        payload = b"abcdefghij" * 20  # 200 bytes > 64-byte multipart_threshold
        assert await storage.put_object(
            "large.bin", payload, content_type="application/octet-stream"
        )
        assert await storage.get_object("large.bin") == payload

    asyncio.run(_run())


def test_batch_storage_env_azure(monkeypatch):
    import aibrix.envs as aibrix_envs

    monkeypatch.setenv("STORAGE_TYPE", "azure")
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_CONTAINER", "batch-data")
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_NAME", "myaccount")
    monkeypatch.setattr(
        aibrix_envs, "STORAGE_AZURE_ENDPOINT_SUFFIX", "blob.core.windows.net"
    )
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_CONNECTION_STRING", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_KEY", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_SAS_TOKEN", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_URL", None)

    env = {item["name"]: item["value"] for item in build_storage_env()}
    assert env["STORAGE_TYPE"] == "azure"
    assert env["STORAGE_AZURE_CONTAINER"] == "batch-data"
    assert env["STORAGE_AZURE_ACCOUNT_NAME"] == "myaccount"


def test_batch_storage_env_azure_overrides_connection_string_blob_endpoint(monkeypatch):
    import aibrix.envs as aibrix_envs

    monkeypatch.setenv("STORAGE_TYPE", "azure")
    monkeypatch.setenv(
        "WORKER_STORAGE_AZURE_ACCOUNT_URL",
        "http://azurite.aibrix-system.svc.cluster.local:10000/devstoreaccount1/",
    )
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_CONTAINER", "batch-data")
    monkeypatch.setattr(
        aibrix_envs,
        "STORAGE_AZURE_CONNECTION_STRING",
        "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;"
        "AccountKey=fakekey;BlobEndpoint=http://127.0.0.1:10000/devstoreaccount1;",
    )
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_NAME", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_KEY", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_SAS_TOKEN", None)
    monkeypatch.setattr(aibrix_envs, "STORAGE_AZURE_ACCOUNT_URL", None)

    env = {item["name"]: item for item in build_storage_env()}
    assert env["STORAGE_AZURE_CONNECTION_STRING"] == {
        "name": "STORAGE_AZURE_CONNECTION_STRING",
        "valueFrom": {
            "secretKeyRef": {
                "name": "aibrix-azure-credentials",
                "key": "connection-string",
            }
        },
    }
    assert env["WORKER_STORAGE_AZURE_ACCOUNT_URL"]["value"] == (
        "http://azurite.aibrix-system.svc.cluster.local:10000/devstoreaccount1/"
    )
