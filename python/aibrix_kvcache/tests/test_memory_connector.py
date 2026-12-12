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

"""Behavior tests for the bounded memory connector."""

from concurrent.futures import ThreadPoolExecutor

import pytest
import torch

from aibrix_kvcache import envs
from aibrix_kvcache.l2 import KeyBuilder, L2Cache
from aibrix_kvcache.l2.connectors import Connector, ConnectorConfig
from aibrix_kvcache.l2.connectors.memory import MemoryConnector
from aibrix_kvcache.memory import (
    ManagedMemoryRegion,
    TensorPoolAllocator,
)
from aibrix_kvcache.memory.external_memory_region import ExternalMemoryRegion


@pytest.mark.asyncio
async def test_reader_lease_prevents_eviction():
    connector = MemoryConnector(capacity_bytes=8)
    assert connector.open().is_ok()
    assert (await connector.put_bytes(b"a", b"1234")).is_ok()

    async with connector.lease_bytes(b"a") as status:
        assert status.is_ok()
        assert status.get() == b"1234"
        put_status = await connector.put_bytes(b"b", b"56789")
        assert put_status.is_out_of_memory()

    assert (await connector.put_bytes(b"b", b"56789")).is_ok()
    assert (await connector.get_bytes(b"a")).is_not_found()


@pytest.mark.asyncio
async def test_get_updates_lru_and_returned_bytes_survive_eviction():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    await connector.put_bytes(b"a", bytearray(b"aaaa"))
    await connector.put_bytes(b"b", b"bbbb")

    fetched = await connector.get_bytes(b"a")
    assert fetched.get() == b"aaaa"
    assert (await connector.put_bytes(b"c", b"cccc")).is_ok()

    assert fetched.get() == b"aaaa"
    assert (await connector.get_bytes(b"a")).is_ok()
    assert (await connector.get_bytes(b"b")).is_not_found()


@pytest.mark.asyncio
async def test_duplicate_key_is_idempotent_but_conflict_is_rejected():
    connector = MemoryConnector(capacity_bytes=16)
    connector.open().raise_if_not_ok()

    assert (await connector.put_bytes(b"key", b"same")).is_ok()
    assert (await connector.put_bytes(b"key", b"same")).is_ok()
    assert (await connector.put_bytes(b"key", b"other")).is_invalid()
    assert (await connector.get_bytes(b"key")).get() == b"same"
    assert connector.used_bytes == 4


@pytest.mark.asyncio
async def test_delete_rejects_leased_entry_then_succeeds():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    await connector.put_bytes(b"key", b"data")

    async with connector.lease_bytes(b"key") as lease_status:
        assert lease_status.is_ok()
        assert (await connector.delete(b"key")).is_denied()

    assert (await connector.delete(b"key")).is_ok()
    assert (await connector.exists(b"key")).is_not_found()


@pytest.mark.asyncio
async def test_close_rejects_active_lease_then_succeeds():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    await connector.put_bytes(b"key", b"data")

    async with connector.lease_bytes(b"key") as lease_status:
        assert lease_status.is_ok()
        assert connector.close().is_denied()
        assert (await connector.get_bytes(b"key")).get() == b"data"

    assert connector.close().is_ok()


@pytest.mark.asyncio
async def test_memory_region_put_get_round_trip_preserves_surrounding_bytes():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    source = torch.tensor([1, 2, 3, 4], dtype=torch.uint8)
    source_mr = ExternalMemoryRegion(source, addr=0, length=4)
    assert (await connector.put(b"key", source_mr)).is_ok()

    destination = torch.full((6,), 0xA5, dtype=torch.uint8)
    destination_mr = ExternalMemoryRegion(destination, addr=1, length=4)
    assert (await connector.get(b"key", destination_mr)).is_ok()
    assert destination.tolist() == [0xA5, 1, 2, 3, 4, 0xA5]


@pytest.mark.asyncio
@pytest.mark.parametrize("payload", [b"abc", b"abcde"])
async def test_get_rejects_payload_length_mismatch_without_writing(payload):
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    assert (await connector.put_bytes(b"key", payload)).is_ok()

    destination = torch.full((6,), 0xA5, dtype=torch.uint8)
    mr = ExternalMemoryRegion(destination, addr=1, length=4)
    status = await connector.get(b"key", mr)

    assert status.is_invalid()
    assert destination.tolist() == [0xA5] * 6


@pytest.mark.asyncio
async def test_get_missing_key_does_not_write_memory_region():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    destination = torch.full((4,), 0xA5, dtype=torch.uint8)
    mr = ExternalMemoryRegion(destination, addr=0, length=4)

    status = await connector.get(b"missing", mr)

    assert status.is_not_found()
    assert destination.tolist() == [0xA5] * 4


@pytest.mark.asyncio
async def test_zero_length_memory_region_round_trip():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()
    empty_mr = ExternalMemoryRegion(torch.empty(0, dtype=torch.uint8), 0, 0)

    assert (await connector.put(b"empty", empty_mr)).is_ok()
    assert (await connector.get(b"empty", empty_mr)).is_ok()


@pytest.mark.asyncio
async def test_lease_bytes_missing_key_returns_not_found():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()

    async with connector.lease_bytes(b"missing") as status:
        assert status.is_not_found()


@pytest.mark.asyncio
async def test_put_overwrite():
    connector = MemoryConnector(capacity_bytes=8)
    connector.open().raise_if_not_ok()

    mr1 = ExternalMemoryRegion(
        torch.tensor([1, 2, 3, 4], dtype=torch.uint8), addr=0, length=4
    )
    mr2 = ExternalMemoryRegion(
        torch.tensor([5, 6, 7, 8], dtype=torch.uint8), addr=0, length=4
    )
    mr_other = ExternalMemoryRegion(
        torch.tensor([9, 10, 11, 12], dtype=torch.uint8), addr=0, length=4
    )
    mr_large = ExternalMemoryRegion(
        torch.tensor([1, 2, 3, 4, 5, 6], dtype=torch.uint8), addr=0, length=6
    )

    assert (await connector.put(b"k", mr1)).is_ok()
    assert (await connector.put(b"other", mr_other)).is_ok()
    assert connector.used_bytes == 8

    # Overwriting an existing key with MemoryRegion succeeds and updates value.
    assert (await connector.put(b"k", mr2)).is_ok()
    assert connector.used_bytes == 8

    out = torch.zeros((4,), dtype=torch.uint8)
    out_mr = ExternalMemoryRegion(out, addr=0, length=4)
    assert (await connector.get(b"k", out_mr)).is_ok()
    assert out.tolist() == [5, 6, 7, 8]

    # Overwriting with a larger payload evicts unleased victims.
    assert (await connector.put(b"k", mr_large)).is_ok()
    assert connector.used_bytes == 6
    assert (await connector.exists(b"other")).is_not_found()

    # Overwriting a leased entry is denied without modifying it.
    async with connector.lease_bytes(b"k") as status:
        assert status.is_ok()
        assert (await connector.put(b"k", mr1)).is_denied()
        assert (await connector.get_bytes(b"k")).get() == bytes(
            [1, 2, 3, 4, 5, 6]
        )

    # Shrink to make room for a leased neighbor, then reject over-capacity
    # overwrite without evicting or mutating either entry.
    assert (await connector.put(b"k", mr1)).is_ok()
    assert (await connector.put(b"other", mr_other)).is_ok()
    async with connector.lease_bytes(b"other") as status:
        assert status.is_ok()
        assert (await connector.put(b"k", mr_large)).is_out_of_memory()
        assert connector.used_bytes == 8
        assert (await connector.get_bytes(b"k")).get() == bytes([1, 2, 3, 4])
        assert (await connector.exists(b"other")).is_ok()


def test_factory_default_capacity_is_bounded(monkeypatch):
    monkeypatch.delenv(
        "AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES", raising=False
    )
    assert envs.AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES == 64 * 1024**2
    with pytest.raises(ValueError, match="positive"):
        MemoryConnector(capacity_bytes=True)  # type: ignore[arg-type]


def test_factory_requires_positive_memory_capacity(monkeypatch):
    config = ConnectorConfig(
        backend_name="MEMORY",
        namespace="test",
        partition_id="partition",
        executor=ThreadPoolExecutor(1),
    )
    monkeypatch.setenv("AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES", "0")
    with pytest.raises(ValueError, match="positive"):
        Connector.create(config)

    monkeypatch.setenv("AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES", "9")
    connector = Connector.create(config)
    assert connector.name == "Memory"
    assert connector.capacity_bytes == 9
    assert connector.feature.variable_payload


@pytest.mark.asyncio
async def test_read_only_buffer_borrowed_on_lease_and_copied_on_get(
    monkeypatch,
):
    import numpy as np

    monkeypatch.setenv("AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES", "64")
    connector = Connector.create(
        ConnectorConfig(
            backend_name="MEMORY",
            namespace="ro",
            partition_id="p",
            executor=ThreadPoolExecutor(1),
        )
    )
    assert connector.open().is_ok()
    array = np.arange(16, dtype=np.uint8)
    array.flags.writeable = False
    view = memoryview(array)
    assert (await connector.put_bytes(b"k", view)).is_ok()

    # lease_bytes borrows the read-only buffer zero-copy while pinned.
    async with connector.lease_bytes(b"k") as status:
        assert status.is_ok()
        assert status.get() is view

    # get_bytes returns an owned bytes copy safe after eviction and mutation.
    fetched_status = await connector.get_bytes(b"k")
    assert fetched_status.is_ok()
    fetched = fetched_status.get()
    assert type(fetched) is bytes
    assert fetched == bytes(range(16))

    assert (await connector.put_bytes(b"evict", b"z" * 64)).is_ok()
    assert (await connector.exists(b"k")).is_not_found()
    array.flags.writeable = True
    array.fill(0)
    assert fetched == bytes(range(16))

    # Writable buffers are still copied so callers cannot mutate entries.
    data = bytearray(b"abc")
    assert (await connector.put_bytes(b"w", data)).is_ok()
    data[0] = 0
    assert (await connector.get_bytes(b"w")).get() == b"abc"


@pytest.mark.asyncio
async def test_l2cache_with_memory_backend_put_overwrite_and_delete(
    cache_conf_fixture,
    cache_key_fixture,
    monkeypatch,
):
    _, spec = cache_conf_fixture
    monkeypatch.setenv(
        "AIBRIX_KV_CACHE_OL_MEMORY_CAPACITY_BYTES", str(16 * spec.block_nbytes)
    )
    l2cache = L2Cache(
        backend_name="MEMORY",
        placement_policy="SIMPLE",
        namespace="mem-l2-test",
        block_spec=spec,
        executor=ThreadPoolExecutor(max_workers=1),
        key_builder=KeyBuilder.create(
            "ROLLING_HASH", block_size=spec.block_ntokens
        ),
    )
    l2cache.open().raise_if_not_ok()
    allocator = TensorPoolAllocator.create(
        capacity_nbytes=8 * spec.block_nbytes
    )
    tokens = cache_key_fixture(
        list(range(spec.block_ntokens)), spec.block_ntokens
    )
    size = ManagedMemoryRegion.calculate_size(
        block_nbytes=spec.block_nbytes, ntokens=len(tokens)
    )
    try:
        mr1 = allocator.alloc(size).get()[0]
        mr1.block_nbytes = spec.block_nbytes
        mr1.slab[mr1.addr : mr1.addr + mr1.length].fill_(1)
        assert (await l2cache.put(None, tokens, [mr1])).is_ok()

        mr2 = allocator.alloc(size).get()[0]
        mr2.block_nbytes = spec.block_nbytes
        mr2.slab[mr2.addr : mr2.addr + mr2.length].fill_(2)
        assert (await l2cache.put(None, tokens, [mr2])).is_ok()

        get_mr = allocator.alloc(size).get()[0]
        get_mr.block_nbytes = spec.block_nbytes
        assert (await l2cache.get(None, tokens, [get_mr])).is_ok()
        assert torch.equal(get_mr.to_tensor(), mr2.to_tensor())

        assert (await l2cache.delete(None, tokens)).is_ok()
        assert (await l2cache.exists(None, tokens)).is_not_found()

        mr1.ref_down()
        mr2.ref_down()
        get_mr.ref_down()
    finally:
        l2cache.close()


@pytest.mark.asyncio
async def test_capacity_rejection_preserves_unleased_entries_and_lru():
    connector = MemoryConnector(capacity_bytes=12)
    connector.open().raise_if_not_ok()
    for key in (b"a", b"b", b"c"):
        (await connector.put_bytes(key, key * 4)).raise_if_not_ok()
    async with connector.lease_bytes(b"b") as lease_status:
        assert lease_status.is_ok()
        status = await connector.put_bytes(b"large", b"x" * 9)
        assert status.is_out_of_memory()
        assert connector.used_bytes == 12
        for key in (b"a", b"b", b"c"):
            assert (await connector.exists(key)).is_ok()
        (await connector.put_bytes(b"fits", b"y" * 8)).raise_if_not_ok()
        assert (await connector.exists(b"a")).is_not_found()
        assert (await connector.exists(b"c")).is_not_found()
        assert (await connector.get_bytes(b"b")).get() == b"bbbb"
        assert connector.used_bytes == 12


@pytest.mark.asyncio
@pytest.mark.parametrize("kind", ["typed", "shaped", "strided"])
async def test_memoryview_capacity_counts_bytes(kind):
    import numpy as np

    array = np.arange(8, dtype=np.uint32)
    if kind == "shaped":
        array = array.reshape(2, 4)
    elif kind == "strided":
        array = array[::2]
    array.flags.writeable = False
    view = memoryview(array)
    connector = MemoryConnector(capacity_bytes=view.nbytes)
    connector.open().raise_if_not_ok()
    (await connector.put_bytes(b"key", view)).raise_if_not_ok()
    assert connector.used_bytes == view.nbytes
    assert bytes((await connector.get_bytes(b"key")).get()) == view.tobytes()
    small = MemoryConnector(capacity_bytes=view.nbytes - 1)
    small.open().raise_if_not_ok()
    assert (await small.put_bytes(b"key", view)).is_out_of_memory()
    assert small.used_bytes == 0
