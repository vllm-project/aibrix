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
from concurrent.futures import ThreadPoolExecutor
from concurrent.futures import TimeoutError as FutureTimeoutError

import pytest

import aibrix.client.redis as redis_client
from aibrix.metadata.core.metrics import (
    begin_backend_operation_count,
    get_backend_operation_count,
    reset_backend_operation_count,
)
from aibrix.storage import RedisStorage, StorageType, create_storage
from aibrix.storage.base import StorageConfig
from aibrix.storage.redis import _TrackedRedisClientProxy
from aibrix.storage.redis_upgrade import (
    REDIS_STORAGE_LATEST_VERSION,
    REDIS_STORAGE_VERSION_KEY,
    REDIS_STORAGE_VERSION_V2,
    ensure_redis_storage_version,
    get_redis_storage_version,
    upgrade_redis_storage_to_v3,
    verify_redis_storage_v3,
)
from aibrix.storage.types import StorageListOrdering
from tests.fake.redis import FakeRedisClient


def _test_redis_connectivity():
    """Test if Redis is accessible on localhost:6379."""
    try:

        def test_connection():
            async def ping():
                # Try to connect to Redis with a short timeout.
                client = redis_client.get_redis_client()
                try:
                    # Test with a simple ping against the async client.
                    return await client.ping()
                finally:
                    await client.aclose()

            return asyncio.run(ping())

        # Use ThreadPoolExecutor to enforce timeout
        with ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(test_connection)
            try:
                return future.result(timeout=5)  # 5 second timeout
            except FutureTimeoutError:
                return False
            except Exception:
                return False

    except ImportError:
        # redis package not available
        return False
    except Exception:
        return False


# Test Redis accessibility
redis_available = _test_redis_connectivity()
requires_redis = pytest.mark.skipif(
    not redis_available,
    reason="Redis not accessible - ensure Redis is running on localhost:6379 or set REDIS_HOST environment variable",
)


def get_redis_storage(**kwargs):
    """Helper to create Redis storage with environment-based configuration."""
    return create_storage(StorageType.REDIS, **kwargs)


def _build_upgrade_fake() -> FakeRedisClient:
    return FakeRedisClient(
        zsets={
            "timestamps:all": {
                "batch/job_001": 10.0,
                "batch/job_002": 30.0,
                "flat-key": 20.0,
            },
            "timestamps:batch": {
                "job_001": 10.0,
                "job_002": 30.0,
            },
        }
    )


@pytest.mark.asyncio
async def test_redis_storage_creation():
    """Test Redis storage can be created."""
    storage = RedisStorage()
    assert storage._kwargs == {}
    await storage.close()


def test_hierarchical_key_parsing():
    """Test hierarchical key parsing."""
    storage = RedisStorage()

    # Simple key
    parent, item = storage._parse_hierarchical_key("simple_key")
    assert parent is None
    assert item == "simple_key"

    # Hierarchical key
    parent, item = storage._parse_hierarchical_key("batch/job_001")
    assert parent == "batch"
    assert item == "job_001"

    # Multi-level hierarchical key
    parent, item = storage._parse_hierarchical_key("project/batch/job_001")
    assert parent == "project"
    assert item == "batch/job_001"


@pytest.mark.asyncio
async def test_multipart_not_supported():
    """Test that multipart operations raise NotImplementedError."""
    storage = RedisStorage()

    assert not storage.is_native_multipart_supported()

    with pytest.raises(NotImplementedError):
        await storage._native_create_multipart_upload("test", None, None)

    with pytest.raises(NotImplementedError):
        await storage._native_upload_part("test", "upload_id", 1, b"data")

    with pytest.raises(NotImplementedError):
        await storage._native_complete_multipart_upload("test", "upload_id", [])

    with pytest.raises(NotImplementedError):
        await storage._native_abort_multipart_upload("test", "upload_id")


@pytest.mark.asyncio
async def test_head_object_not_supported():
    """Test that head_object raises NotImplementedError."""
    storage = RedisStorage()

    with pytest.raises(NotImplementedError):
        await storage.head_object("test")


# Tests for token-based pagination functionality
def test_pagination_parameters():
    """Test that pagination parameters are accepted."""
    storage = RedisStorage()

    # Test that method signature accepts pagination parameters
    import inspect

    sig = inspect.signature(storage.list_objects)
    assert "limit" in sig.parameters
    assert "continuation_token" in sig.parameters
    assert sig.parameters["limit"].default is None
    assert sig.parameters["continuation_token"].default is None


@pytest.mark.asyncio
async def test_list_objects_returns_created_at_desc_order(monkeypatch):
    storage = RedisStorage()
    fake_redis = FakeRedisClient.from_created_at_asc(
        [
            "batchjob:job-b",
            "other:key",
            "batchjob:job-a",
            "batchjob:job-c",
        ]
    )

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)

    all_keys, _ = await storage.list_objects()
    first_page, _ = await storage.list_objects(prefix="batchjob:", limit=2)
    second_page, _ = await storage.list_objects(
        prefix="batchjob:",
        limit=2,
        after_key=first_page[-1],
    )
    delimited_keys, _ = await storage.list_objects(prefix="batchjob:", delimiter=":")

    assert all_keys == [
        "batchjob:job-c",
        "batchjob:job-a",
        "other:key",
        "batchjob:job-b",
    ]
    assert first_page == ["batchjob:job-c", "batchjob:job-a"]
    assert second_page == ["batchjob:job-b"]
    assert delimited_keys == ["batchjob:job-c", "batchjob:job-a", "batchjob:job-b"]

    await storage.close()


@pytest.mark.asyncio
async def test_list_objects_supports_trailing_delimiter_prefix(monkeypatch):
    storage = RedisStorage()
    fake_redis = FakeRedisClient.from_created_at_asc([]).with_hierarchical_index(
        "batchjob",
        ["job-b", "job-a", "job-c"],
    )

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)

    first_page, next_token = await storage.list_objects(
        prefix="batchjob/",
        delimiter="/",
        limit=2,
    )
    second_page, final_token = await storage.list_objects(
        prefix="batchjob/",
        delimiter="/",
        limit=2,
        continuation_token=next_token,
    )

    assert first_page == ["batchjob/job-c", "batchjob/job-a"]
    assert next_token == "2"
    assert second_page == ["batchjob/job-b"]
    assert final_token is None

    await storage.close()


@pytest.mark.asyncio
async def test_list_objects_supports_created_at_asc_order(monkeypatch):
    storage = RedisStorage(
        config=StorageConfig(list_ordering=StorageListOrdering.CREATED_AT_ASC)
    )
    fake_redis = FakeRedisClient.from_created_at_asc(
        [
            "batchjob:job-b",
            "other:key",
            "batchjob:job-a",
            "batchjob:job-c",
        ]
    )

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)

    all_keys, _ = await storage.list_objects()
    first_page, _ = await storage.list_objects(prefix="batchjob:", limit=2)
    second_page, _ = await storage.list_objects(
        prefix="batchjob:",
        limit=2,
        after_key=first_page[-1],
    )

    assert all_keys == [
        "batchjob:job-b",
        "other:key",
        "batchjob:job-a",
        "batchjob:job-c",
    ]
    assert first_page == ["batchjob:job-b", "batchjob:job-a"]
    assert second_page == ["batchjob:job-c"]

    await storage.close()


@pytest.mark.asyncio
async def test_storage_version_defaults_to_v1_without_version_key():
    fake_redis = _build_upgrade_fake()

    version = await get_redis_storage_version(fake_redis)

    assert version == 1


@pytest.mark.asyncio
async def test_ensure_redis_storage_version_upgrades_v1_indexes(monkeypatch):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)

    version = await ensure_redis_storage_version(storage)

    assert version == REDIS_STORAGE_LATEST_VERSION
    assert fake_redis.values[REDIS_STORAGE_VERSION_KEY] == b"3"
    assert fake_redis.zsets["timestamps:all"] == {
        "batch/job_001": 10.0,
        "batch/job_002": 30.0,
        "flat-key": 20.0,
    }
    assert fake_redis.zsets["timestamps:batch"] == {
        "job_001": 10.0,
        "job_002": 30.0,
    }

    await storage.close()


@pytest.mark.asyncio
async def test_ensure_redis_storage_version_upgrades_v1_directly_to_v3(monkeypatch):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()

    async def fake_get_redis():
        return fake_redis

    async def fail_if_called(_redis_client):
        raise AssertionError("v1 -> v2 upgrade should be skipped when upgrading to v3")

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)
    monkeypatch.setattr(
        "aibrix.storage.redis_upgrade.upgrade_redis_storage_v1_to_v2",
        fail_if_called,
        raising=False,
    )

    version = await ensure_redis_storage_version(storage)

    assert version == REDIS_STORAGE_LATEST_VERSION
    assert fake_redis.values[REDIS_STORAGE_VERSION_KEY] == b"3"

    await storage.close()


@pytest.mark.asyncio
async def test_ensure_redis_storage_version_upgrades_v2_batch_keys_to_v3(monkeypatch):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()
    fake_redis.values[REDIS_STORAGE_VERSION_KEY] = str(REDIS_STORAGE_VERSION_V2).encode(
        "utf-8"
    )
    fake_redis.objects.update(
        {
            "batchjob:job-a": b'{"job_id":"job-a"}',
            "batchstatus_copies:job-a:worker-1": b'{"state":"running"}',
            "other:key": b"other",
        }
    )
    fake_redis.values.update(fake_redis.objects)
    fake_redis.zsets = {
        "timestamps:all": {
            "batchjob:job-a": -100.0,
            "batchstatus_copies:job-a:worker-1": -90.0,
            "other:key": -50.0,
        }
    }

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)

    version = await ensure_redis_storage_version(storage)

    assert version == REDIS_STORAGE_LATEST_VERSION
    assert fake_redis.values[REDIS_STORAGE_VERSION_KEY] == b"3"
    assert "batchjob:job-a" not in fake_redis.objects
    assert (
        fake_redis.objects["batchjob/job-a"]
        == fake_redis.values["batchjob/job-a"]
        == b'{"job_id":"job-a"}'
    )
    assert "batchstatus_copies:job-a:worker-1" not in fake_redis.objects
    assert fake_redis.zsets["timestamps:all"] == {
        "batchjob/job-a": 100.0,
        "other:key": 50.0,
    }
    assert fake_redis.sets["batchjob:index"] == {"job-a"}
    assert fake_redis.zsets["timestamps:batchjob"] == {"job-a": 100.0}
    assert "batchstatus_copies:job-a/worker-1" not in fake_redis.objects
    assert "batchstatus_copies:job-a:index" not in fake_redis.sets
    assert "timestamps:batchstatus_copies:job-a" not in fake_redis.zsets

    await storage.close()


@pytest.mark.asyncio
async def test_upgrade_redis_storage_to_v3_removes_slash_worker_id_indexes():
    fake_redis = _build_upgrade_fake()
    fake_redis.objects = {
        "batchstatus_copies:job-a/cluster-a/default/workload-1": b'{"state":"running"}'
    }
    fake_redis.values.update(fake_redis.objects)
    fake_redis.zsets = {
        "timestamps:all": {
            "batchstatus_copies:job-a/cluster-a/default/workload-1": -90.0,
        },
        "timestamps:batchstatus_copies:job-a": {
            "cluster-a/default/workload-1": -90.0,
        },
        "timestamps:batchstatus_copies:job-a/cluster-a": {
            "default/workload-1": -90.0,
        },
    }
    fake_redis.sets = {
        "batchstatus_copies:job-a:index": {"cluster-a/default/workload-1"},
        "batchstatus_copies:job-a/cluster-a:index": {"default/workload-1"},
    }

    await upgrade_redis_storage_to_v3(fake_redis)

    assert (
        "batchstatus_copies:job-a/cluster-a/default/workload-1"
        not in fake_redis.objects
    )
    assert (
        "batchstatus_copies:job-a/cluster-a-default-workload-1"
        not in fake_redis.objects
    )
    assert (
        "timestamps:all" not in fake_redis.zsets
        or fake_redis.zsets["timestamps:all"] == {}
    )
    assert "batchstatus_copies:job-a:index" not in fake_redis.sets
    assert "batchstatus_copies:job-a/cluster-a:index" not in fake_redis.sets
    assert "timestamps:batchstatus_copies:job-a" not in fake_redis.zsets
    assert "timestamps:batchstatus_copies:job-a/cluster-a" not in fake_redis.zsets


@pytest.mark.asyncio
async def test_verify_redis_storage_v3_accepts_consistent_indexes():
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {
        "timestamps:all": {
            "batchjob/job-a": 100.0,
            "other:key": 50.0,
        },
        "timestamps:batchjob": {
            "job-a": 100.0,
        },
    }
    fake_redis.sets = {
        "batchjob:index": {"job-a"},
    }

    await verify_redis_storage_v3(fake_redis)


@pytest.mark.asyncio
async def test_verify_redis_storage_v3_rejects_parent_index_mismatch():
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {
        "timestamps:all": {
            "batchjob/job-a": 100.0,
        },
        "timestamps:batchjob": {
            "job-a": 100.0,
        },
    }
    fake_redis.sets = {
        "batchjob:index": set(),
    }

    with pytest.raises(RuntimeError, match="parent index mismatch"):
        await verify_redis_storage_v3(fake_redis)


@pytest.mark.asyncio
async def test_verify_redis_storage_v3_rejects_status_copy_entries():
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {
        "timestamps:all": {
            "batchstatus_copies:job-a/cluster-a/default/workload-1": 90.0,
        },
    }

    with pytest.raises(RuntimeError, match="must be removed during upgrade"):
        await verify_redis_storage_v3(fake_redis)


@pytest.mark.asyncio
async def test_put_object_preserves_created_at_order_on_overwrite(monkeypatch):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {"timestamps:all": {}}

    async def fake_get_redis():
        return fake_redis

    times = iter([100.0, 200.0, 300.0])

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)
    monkeypatch.setattr("aibrix.storage.redis.time.time", lambda: next(times))

    await storage.put_object("batchjob:job-a", b"v1")
    await storage.put_object("batchjob:job-b", b"v1")
    await storage.put_object("batchjob:job-a", b"v2")

    keys, _ = await storage.list_objects(prefix="batchjob:")

    assert fake_redis.zsets["timestamps:all"] == {
        "batchjob:job-a": 100.0,
        "batchjob:job-b": 200.0,
    }
    assert fake_redis.zscore_calls == 0
    assert keys == ["batchjob:job-b", "batchjob:job-a"]

    await storage.close()


@pytest.mark.asyncio
async def test_put_object_preserves_parent_timestamp_order_on_hierarchical_overwrite(
    monkeypatch,
):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {"timestamps:all": {}}

    async def fake_get_redis():
        return fake_redis

    times = iter([100.0, 200.0])

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)
    monkeypatch.setattr("aibrix.storage.redis.time.time", lambda: next(times))

    await storage.put_object("batchjob/job-a", b"v1")
    trips_for_insert = fake_redis.round_trips
    await storage.put_object("batchjob/job-a", b"v2")

    # The score is read back in the same pipeline as the write, so an
    # overwrite costs no more trips than the insert.
    assert fake_redis.zscore_calls == 2
    assert trips_for_insert == 2
    assert fake_redis.round_trips == 4
    assert fake_redis.zsets["timestamps:all"] == {"batchjob/job-a": 100.0}
    assert fake_redis.sets["batchjob:index"] == {"job-a"}
    assert fake_redis.zsets["timestamps:batchjob"] == {"job-a": 100.0}

    await storage.close()


@pytest.mark.asyncio
async def test_put_object_pipelines_hierarchical_first_insert(monkeypatch):
    storage = RedisStorage()
    fake_redis = _build_upgrade_fake()
    fake_redis.zsets = {"timestamps:all": {}}

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)
    monkeypatch.setattr("aibrix.storage.redis.time.time", lambda: 123.0)

    await storage.put_object("batchjob/job-a", b"v1")

    # SET, ZADD, ZSCORE and SADD share one trip; the parent score needs the
    # ZSCORE reply, so it takes a second.
    assert fake_redis.round_trips == 2
    assert fake_redis.zsets["timestamps:all"] == {"batchjob/job-a": 123.0}
    assert fake_redis.sets["batchjob:index"] == {"job-a"}
    assert fake_redis.zsets["timestamps:batchjob"] == {"job-a": 123.0}

    await storage.close()


# Integration tests - enabled when Redis is available
@requires_redis
@pytest.mark.asyncio
async def test_redis_put_get_delete():
    """Test basic Redis operations (requires Redis running)."""
    storage = get_redis_storage()
    try:
        # Test put and get
        await storage.put_object("test_key", b"test_data")
        data = await storage.get_object("test_key")
        assert data == b"test_data"

        # Test size
        size = await storage.get_object_size("test_key")
        assert size == len(b"test_data")

        # Test exists
        exists = await storage.object_exists("test_key")
        assert exists is True

        # Test delete
        await storage.delete_object("test_key")

        # Verify deletion
        with pytest.raises(FileNotFoundError):
            await storage.get_object("test_key")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_hierarchical_operations():
    """Test hierarchical key operations (requires Redis running)."""
    storage = get_redis_storage()
    try:
        # Test hierarchical put
        await storage.put_object("batch/job_001", b"job data 1")
        await storage.put_object("batch/job_002", b"job data 2")

        # Test list operations
        objects, _ = await storage.list_objects("batch", "/")
        assert "batch/job_001" in objects
        assert "batch/job_002" in objects

        # Test get hierarchical objects
        data1 = await storage.get_object("batch/job_001")
        assert data1 == b"job data 1"

        # Test delete hierarchical objects
        await storage.delete_object("batch/job_001")
        await storage.delete_object("batch/job_002")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_default_ordering_is_created_at_desc():
    """Test that default Redis listing order is newest-first."""
    storage = get_redis_storage()
    try:
        await storage.put_object("test_key_3", b"third")
        await asyncio.sleep(0.01)  # Small delay
        await storage.put_object("test_key_1", b"first")
        await asyncio.sleep(0.01)
        await storage.put_object("test_key_2", b"second")

        objects, _ = await storage.list_objects()

        assert objects == ["test_key_2", "test_key_1", "test_key_3"]

        # Clean up
        await storage.delete_object("test_key_1")
        await storage.delete_object("test_key_2")
        await storage.delete_object("test_key_3")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_hierarchical_ordering_is_created_at_desc():
    """Test hierarchical Redis listing order is newest-first."""
    storage = get_redis_storage()
    try:
        # Put hierarchical objects with delays
        await storage.put_object("batch/job_003", b"job data 3")
        await asyncio.sleep(0.01)
        await storage.put_object("batch/job_001", b"job data 1")
        await asyncio.sleep(0.01)
        await storage.put_object("batch/job_002", b"job data 2")

        await asyncio.sleep(0.01)
        await storage.put_object("batch2/job_001", b"job data 1")

        objects, _ = await storage.list_objects("batch", "/")

        assert len(objects) == 3
        assert objects == ["batch/job_002", "batch/job_001", "batch/job_003"]

        # Clean up
        await storage.delete_object("batch/job_001")
        await storage.delete_object("batch/job_002")
        await storage.delete_object("batch/job_003")
        await storage.delete_object("batch2/job_001")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_token_pagination():
    """Test Redis token-based pagination functionality (requires Redis running)."""
    storage = get_redis_storage()
    try:
        # Clean up any existing keys first to ensure clean state
        all_existing, _ = await storage.list_objects()
        for key in all_existing:
            await storage.delete_object(key)

        # Create test objects
        for i in range(10):
            await storage.put_object(f"test_key_{i:02d}", f"data_{i}".encode())

        # Test token-based pagination
        page1, token1 = await storage.list_objects(limit=3)
        page2, token2 = await storage.list_objects(limit=3, continuation_token=token1)
        page3, _ = await storage.list_objects(limit=3, continuation_token=token2)

        # Should have 3 items each (except maybe last page)
        assert len(page1) == 3
        assert len(page2) == 3
        assert len(page3) == 3

        # Tokens should be present for first two pages
        assert token1 is not None
        assert token2 is not None
        # Last page might have more items or not

        # Should preserve the same created_at-desc order as a full listing
        all_paginated = page1 + page2 + page3
        all_objects, _ = await storage.list_objects()
        assert all_paginated[:9] == all_objects[:9]  # First 9 should match

        # Test limit without token
        limited, limited_token = await storage.list_objects(limit=5)
        assert len(limited) == 5
        assert limited == all_objects[:5]
        assert limited_token is not None  # Should have token for next page

        # Test using the limited_token
        remaining, remaining_token = await storage.list_objects(
            limit=5, continuation_token=limited_token
        )
        assert len(remaining) == 5
        assert remaining == all_objects[5:]
        assert remaining_token is None  # No more pages

        # Clean up
        for i in range(10):
            await storage.delete_object(f"test_key_{i:02d}")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_hierarchical_token_pagination():
    """Test hierarchical token-based pagination (requires Redis running)."""
    storage = get_redis_storage()
    try:
        # Create hierarchical test objects
        for i in range(10):
            await storage.put_object(f"batch/job_{i:03d}", f"job data {i}".encode())

        # Test token-based pagination on hierarchical objects
        page1, token1 = await storage.list_objects("batch", "/", limit=4)
        page2, _ = await storage.list_objects(
            "batch", "/", limit=4, continuation_token=token1
        )

        assert len(page1) == 4
        assert len(page2) == 4

        # All should be hierarchical format
        assert all(key.startswith("batch/") for key in page1)
        assert all(key.startswith("batch/") for key in page2)

        # No overlap between pages
        assert set(page1).isdisjoint(set(page2))

        # Should have token for first page, but second page might not
        assert token1 is not None

        # Clean up
        for i in range(10):
            await storage.delete_object(f"batch/job_{i:03d}")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_hierarchical_after_key_pagination():
    """Test hierarchical after_key pagination follows created_at-desc ordering."""
    storage = get_redis_storage()
    try:
        test_keys = [f"batch/after_job_{i:03d}" for i in range(4)]

        for key in test_keys:
            await storage.put_object(key, f"job data for {key}".encode())

        all_objects, _ = await storage.list_objects("batch", "/")
        first_page, _ = await storage.list_objects("batch", "/", limit=2)
        second_page, next_token = await storage.list_objects(
            "batch", "/", limit=2, after_key=first_page[-1]
        )

        assert first_page == all_objects[:2]
        assert second_page == all_objects[2:4]
        assert next_token is None

        missing_page, missing_token = await storage.list_objects(
            "batch", "/", limit=2, after_key="batch/does-not-exist"
        )
        assert missing_page == []
        assert missing_token is None

        for key in test_keys:
            await storage.delete_object(key)
    finally:
        await storage.close()


@pytest.mark.asyncio
async def test_get_redis_tracks_backend_calls(monkeypatch):
    storage = RedisStorage()
    fake_client = FakeRedisClient(values={"demo-key": b"demo-key"})
    monkeypatch.setattr(redis_client, "get_redis_client", lambda **kwargs: fake_client)

    token = begin_backend_operation_count()
    try:
        client = await storage._get_redis()
        result = await client.get("demo-key")
        assert result == b"demo-key"
        assert get_backend_operation_count() == 1
    finally:
        reset_backend_operation_count(token)


def test_tracked_redis_proxy_preserves_wrapped_method_metadata():
    class _Client:
        def sample_method(self, key: str) -> bytes:
            """Sample redis operation."""
            return key.encode("utf-8")

    proxy = _TrackedRedisClientProxy(_Client())
    wrapped = proxy.sample_method

    assert wrapped.__name__ == "sample_method"
    assert wrapped.__doc__ == "Sample redis operation."
    assert wrapped.__wrapped__.__name__ == "sample_method"
    assert wrapped("demo") == b"demo"


def test_feature_detection():
    """Test feature detection methods."""
    storage = RedisStorage()

    # Redis should support all advanced features
    assert storage.is_ttl_supported() is True
    assert storage.is_set_if_not_exists_supported() is True
    assert storage.is_set_if_exists_supported() is True


def test_put_object_options_validation():
    """Test PutObjectOptions validation."""
    from aibrix.storage.base import PutObjectOptions

    # Valid options
    options = PutObjectOptions()
    assert options.ttl_seconds is None
    assert options.ttl_milliseconds is None
    assert options.set_if_not_exists is False
    assert options.set_if_exists is False

    # Valid options with TTL seconds
    options = PutObjectOptions(ttl_seconds=60)
    assert options.ttl_seconds == 60

    # Valid conditional options
    options = PutObjectOptions(set_if_not_exists=True)
    assert options.set_if_not_exists is True

    # Invalid: both conditions
    with pytest.raises(
        ValueError, match="Cannot specify both set_if_not_exists and set_if_exists"
    ):
        PutObjectOptions(set_if_not_exists=True, set_if_exists=True)

    # Invalid: both TTL types
    with pytest.raises(
        ValueError, match="Cannot specify both ttl_seconds and ttl_milliseconds"
    ):
        PutObjectOptions(ttl_seconds=60, ttl_milliseconds=60000)


def test_put_object_options_builder():
    """Test PutObjectOptionsBuilder helper class."""
    from aibrix.storage.base import PutObjectOptionsBuilder

    # Test building with TTL seconds
    options = PutObjectOptionsBuilder().ttl_seconds(60).build()
    assert options.ttl_seconds == 60
    assert options.ttl_milliseconds is None

    # Test building with TTL milliseconds
    options = PutObjectOptionsBuilder().ttl_milliseconds(60000).build()
    assert options.ttl_milliseconds == 60000
    assert options.ttl_seconds is None

    # Test building with conditional operations
    options = PutObjectOptionsBuilder().if_not_exists().build()
    assert options.set_if_not_exists is True
    assert options.set_if_exists is False

    options = PutObjectOptionsBuilder().if_exists().build()
    assert options.set_if_exists is True
    assert options.set_if_not_exists is False

    # Test chaining
    options = PutObjectOptionsBuilder().ttl_seconds(300).if_not_exists().build()
    assert options.ttl_seconds == 300
    assert options.set_if_not_exists is True


@requires_redis
@pytest.mark.asyncio
async def test_redis_put_object_with_ttl():
    """Test Redis put_object with TTL options (requires Redis running)."""
    storage = get_redis_storage()
    try:
        from aibrix.storage.base import PutObjectOptions

        # Test TTL in seconds
        options = PutObjectOptions(ttl_seconds=1)  # 1 second TTL
        result = await storage.put_object("test_ttl_key", b"test_data", options=options)
        assert result is True

        # Verify data exists initially
        data = await storage.get_object("test_ttl_key")
        assert data == b"test_data"

        # Wait for TTL to expire
        await asyncio.sleep(1.1)

        # Verify data expired
        with pytest.raises(FileNotFoundError):
            await storage.get_object("test_ttl_key")

        # Test TTL in milliseconds
        options = PutObjectOptions(ttl_milliseconds=500)  # 500ms TTL
        result = await storage.put_object(
            "test_ttl_ms_key", b"test_data_ms", options=options
        )
        assert result is True

        # Verify data exists initially
        data = await storage.get_object("test_ttl_ms_key")
        assert data == b"test_data_ms"

        # Wait for TTL to expire
        await asyncio.sleep(0.6)

        # Verify data expired
        with pytest.raises(FileNotFoundError):
            await storage.get_object("test_ttl_ms_key")

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_put_object_conditional():
    """Test Redis put_object conditional operations (requires Redis running)."""
    storage = get_redis_storage()
    try:
        from aibrix.storage.base import PutObjectOptions

        key = "test_conditional_key"

        # Ensure key doesn't exist
        await storage.delete_object(key)

        # Test SET IF NOT EXISTS (NX) - should succeed
        options = PutObjectOptions(set_if_not_exists=True)
        result = await storage.put_object(key, b"first_value", options=options)
        assert result is True

        # Verify data was set
        data = await storage.get_object(key)
        assert data == b"first_value"

        # Test SET IF NOT EXISTS again - should fail since key exists
        result = await storage.put_object(key, b"second_value", options=options)
        assert result is False

        # Verify data unchanged
        data = await storage.get_object(key)
        assert data == b"first_value"

        # Test SET IF EXISTS (XX) - should succeed since key exists
        options = PutObjectOptions(set_if_exists=True)
        result = await storage.put_object(key, b"updated_value", options=options)
        assert result is True

        # Verify data was updated
        data = await storage.get_object(key)
        assert data == b"updated_value"

        # Delete key and test SET IF EXISTS - should fail
        await storage.delete_object(key)
        result = await storage.put_object(key, b"should_fail", options=options)
        assert result is False

        # Verify key doesn't exist
        with pytest.raises(FileNotFoundError):
            await storage.get_object(key)

    finally:
        await storage.close()


@requires_redis
@pytest.mark.asyncio
async def test_redis_put_object_combined_options():
    """Test Redis put_object with combined TTL and conditional options (requires Redis running)."""
    storage = get_redis_storage()
    try:
        from aibrix.storage.base import PutObjectOptionsBuilder

        key = "test_combined_key"

        # Ensure key doesn't exist
        await storage.delete_object(key)

        # Test NX with TTL
        options = PutObjectOptionsBuilder().ttl_seconds(2).if_not_exists().build()

        result = await storage.put_object(key, b"ttl_nx_value", options=options)
        assert result is True

        # Verify data exists
        data = await storage.get_object(key)
        assert data == b"ttl_nx_value"

        # Try to set again with NX - should fail
        result = await storage.put_object(key, b"should_fail", options=options)
        assert result is False

        # Wait for TTL to expire
        await asyncio.sleep(2.1)

        # Verify data expired
        with pytest.raises(FileNotFoundError):
            await storage.get_object(key)

    finally:
        await storage.close()


async def _fake_backed_storage(monkeypatch, fake_redis):
    storage = RedisStorage()

    async def fake_get_redis():
        return fake_redis

    monkeypatch.setattr(storage, "_get_redis", fake_get_redis)
    return storage


@pytest.mark.asyncio
async def test_delete_objects_groups_the_index_cleanups_per_parent(monkeypatch):
    """3N round trips become N plus two per parent, with the same end state."""
    storage = await _fake_backed_storage(
        monkeypatch,
        FakeRedisClient(
            objects={
                f"p{parent}/k{index}": b"v" for parent in (1, 2) for index in (1, 2)
            },
            sets={"p1:index": {"k1", "k2"}, "p2:index": {"k1", "k2"}},
            zsets={
                "timestamps:all": {
                    f"p{parent}/k{index}": 1.0 for parent in (1, 2) for index in (1, 2)
                },
                "timestamps:p1": {"k1": 1.0, "k2": 2.0},
                "timestamps:p2": {"k1": 3.0, "k2": 4.0},
            },
        ),
    )
    fake_redis = await storage._get_redis()

    await storage.delete_objects(["p1/k1", "p1/k2", "p2/k1", "p2/k2"])

    # 4 DELs, one global ZREM, then SREM + ZREM per parent: 9, not 12.
    assert fake_redis.round_trips == 9
    assert fake_redis.objects == {}
    assert fake_redis.sets == {"p1:index": set(), "p2:index": set()}
    assert fake_redis.zsets["timestamps:all"] == {}
    assert fake_redis.zsets["timestamps:p1"] == {}
    assert fake_redis.zsets["timestamps:p2"] == {}


@pytest.mark.asyncio
async def test_delete_objects_names_the_batch_and_retries_member_by_member(
    monkeypatch, caplog
):
    """A grouped failure must not read as "the count came up short".

    The grouped command says how many members it removed, not which, so on
    failure this falls back to exactly the per-key commands -- and says in the
    log which index and how many members it is retrying.
    """
    fake_redis = FakeRedisClient(
        objects={"p1/k1": b"v", "p1/k2": b"v"},
        sets={"p1:index": {"k1", "k2"}},
        zsets={"timestamps:all": {}, "timestamps:p1": {"k1": 1.0, "k2": 2.0}},
    )
    original_srem = fake_redis.srem
    attempts: list[tuple[str, ...]] = []

    async def failing_srem(key, *values):
        attempts.append(values)
        if len(values) > 1:
            raise RuntimeError("CROSSSLOT-ish refusal")
        return await original_srem(key, *values)

    monkeypatch.setattr(fake_redis, "srem", failing_srem)
    storage = await _fake_backed_storage(monkeypatch, fake_redis)

    with caplog.at_level("WARNING"):
        await storage.delete_objects(["p1/k1", "p1/k2"])

    assert attempts == [("k1", "k2"), ("k1",), ("k2",)]
    assert fake_redis.sets["p1:index"] == set()
    # The ZREM after it still groups: one member's failure is not the batch's.
    assert fake_redis.zsets["timestamps:p1"] == {}
    warning = next(
        json.loads(str(record.msg))
        for record in caplog.records
        if "Grouped index removal failed" in str(record.msg)
    )
    assert warning["index"] == "p1:index"
    assert warning["members"] == 2


@pytest.mark.asyncio
async def test_delete_objects_chunks_a_long_member_list(monkeypatch):
    from aibrix.storage.redis import _INDEX_REMOVAL_CHUNK

    count = _INDEX_REMOVAL_CHUNK + 1
    keys = [f"p1/k{index}" for index in range(count)]
    fake_redis = FakeRedisClient(
        objects={key: b"v" for key in keys},
        sets={"p1:index": {f"k{index}" for index in range(count)}},
        zsets={"timestamps:all": {}, "timestamps:p1": {}},
    )
    srem_sizes: list[int] = []
    original_srem = fake_redis.srem

    async def sized_srem(key, *values):
        srem_sizes.append(len(values))
        return await original_srem(key, *values)

    monkeypatch.setattr(fake_redis, "srem", sized_srem)
    storage = await _fake_backed_storage(monkeypatch, fake_redis)

    await storage.delete_objects(keys)

    assert srem_sizes == [_INDEX_REMOVAL_CHUNK, 1]
    assert fake_redis.sets["p1:index"] == set()


@pytest.mark.asyncio
async def test_delete_objects_elsewhere_is_still_one_delete_per_key(monkeypatch):
    """The default stays exactly the per-key path, in order, for every backend."""
    from aibrix.storage.base import BaseStorage
    from aibrix.storage.local import LocalStorage

    # Only Redis groups anything; the shared default is the sequential loop.
    assert "delete_objects" not in vars(LocalStorage)
    assert "delete_objects" in vars(BaseStorage)

    storage = LocalStorage(base_path="/tmp/aibrix-delete-objects-default")
    deleted: list[str] = []

    async def recording_delete(key: str) -> None:
        deleted.append(key)

    monkeypatch.setattr(storage, "delete_object", recording_delete)
    await storage.delete_objects(["a", "b", "c"])

    assert deleted == ["a", "b", "c"]
