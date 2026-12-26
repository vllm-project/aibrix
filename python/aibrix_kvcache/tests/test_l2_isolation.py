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

import ast
import re
from concurrent.futures import ThreadPoolExecutor
from dataclasses import replace
from pathlib import Path

import pytest
import torch

from aibrix_kvcache import BaseKVCacheManager, KVCacheConfig
from aibrix_kvcache.cache_hashable import TokenListView
from aibrix_kvcache.l2 import KeyBuilder, L2Cache
from aibrix_kvcache.l2.connectors import Connector, ConnectorConfig
from aibrix_kvcache.memory import TensorPoolAllocator
from aibrix_kvcache.spec import (
    KVCacheBlockLayout,
    KVCacheBlockSpec,
    KVCacheTensorSpec,
    ModelSpec,
)

from .test_l2cache import build_get_mrs, build_put_mrs, release_mrs


def _make_block_spec(
    *,
    block_dtype: torch.dtype = torch.bfloat16,
    cache_dtype: str | None = None,
    block_layout: KVCacheBlockLayout = KVCacheBlockLayout.LCND,
    block_ntokens: int = 16,
    head_size: int = 64,
) -> KVCacheBlockSpec:
    return KVCacheBlockSpec(
        block_ntokens=block_ntokens,
        block_dtype=block_dtype,
        cache_dtype=cache_dtype,
        block_layout=block_layout,
        tensor_spec=KVCacheTensorSpec(
            heads=[0, 1],
            layers=list(range(4)),
            head_size=head_size,
        ),
    )


def test_block_spec_signature_distinguishes_dtype_layout_tokens_and_head_size():
    base = _make_block_spec(
        block_dtype=torch.bfloat16,
        block_layout=KVCacheBlockLayout.LCND,
        block_ntokens=16,
        head_size=64,
    )
    fp16 = _make_block_spec(
        block_dtype=torch.float16,
        block_layout=KVCacheBlockLayout.LCND,
        block_ntokens=16,
        head_size=64,
    )
    other_head = _make_block_spec(
        block_dtype=torch.bfloat16,
        block_layout=KVCacheBlockLayout.LCND,
        block_ntokens=16,
        head_size=128,
    )
    other_layout = _make_block_spec(
        block_dtype=torch.bfloat16,
        block_layout=KVCacheBlockLayout.NCLD,
        block_ntokens=16,
        head_size=64,
    )
    other_tokens = _make_block_spec(
        block_dtype=torch.bfloat16,
        block_layout=KVCacheBlockLayout.LCND,
        block_ntokens=32,
        head_size=64,
    )

    sigs = {
        base.signature,
        fp16.signature,
        other_head.signature,
        other_layout.signature,
        other_tokens.signature,
    }
    assert len(sigs) == 5
    for sig in sigs:
        assert re.fullmatch(r"[a-z0-9_]+", sig), sig


@pytest.mark.parametrize(
    "cache_dtype", [None, "", "  ", "auto", " AuTo ", "bfloat16"]
)
def test_default_cache_dtype_preserves_signature(cache_dtype):
    spec = _make_block_spec(cache_dtype=cache_dtype)
    assert spec.signature == "lcnd16_bfloat16_d64"


@pytest.mark.parametrize(
    "storage,alias", [(torch.float16, "half"), (torch.float32, "float")]
)
def test_storage_alias_preserves_signature(storage, alias):
    spec = _make_block_spec(block_dtype=storage)
    assert replace(spec, cache_dtype=alias).signature == spec.signature


def test_logical_cache_dtype_distinguishes_uint8_encodings():
    base = _make_block_spec(block_dtype=torch.uint8)
    e4m3 = replace(base, cache_dtype="fp8_e4m3")
    assert replace(base, cache_dtype=" FP8 ").signature == e4m3.signature
    assert replace(base, cache_dtype="Fp8_E4M3").signature == e4m3.signature
    signatures = {
        replace(base, cache_dtype=dtype).signature
        for dtype in (None, "fp8_e4m3", "fp8_e5m2", "fp8_ds_mla", "nvfp4")
    }
    assert len(signatures) == 5


def test_native_fp8_omits_redundant_encoding_but_keeps_fp8_inc():
    native = _make_block_spec(block_dtype=torch.float8_e4m3fn)
    for dtype in ("fp8", "fp8_e4m3"):
        assert replace(native, cache_dtype=dtype).signature == native.signature
    assert replace(native, cache_dtype="fp8_inc").signature != native.signature
    e5m2 = _make_block_spec(block_dtype=torch.float8_e5m2)
    assert replace(e5m2, cache_dtype="fp8_e5m2").signature == e5m2.signature


def test_custom_cache_dtype_is_path_safe():
    base = _make_block_spec(block_dtype=torch.uint8)
    a = replace(base, cache_dtype="../custom/a").signature
    b = replace(base, cache_dtype="../custom:b").signature
    assert len({a, b, base.signature}) == 3
    for signature in (a, b):
        assert re.fullmatch(r"[a-z0-9_]+", signature)


@pytest.mark.parametrize(
    "filename",
    ["aibrix_offloading_connector_type1.py", "aibrix_pd_reuse_connector.py"],
)
def test_vllm_workers_forward_logical_cache_dtype(filename):
    # As in test_connector_inheritance, avoid importing vLLM and CUDA.
    path = (
        Path(__file__).resolve().parents[1]
        / "aibrix_kvcache/integration/vllm/kv_connector"
        / filename
    )
    tree = ast.parse(path.read_text(encoding="utf-8"))
    calls = {
        node.func.id: node
        for node in ast.walk(tree)
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name)
    }
    logical = calls["get_kv_cache_torch_dtype"].args[0]
    kwargs = {kw.arg: kw.value for kw in calls["KVCacheBlockSpec"].keywords}
    assert ast.unparse(kwargs["cache_dtype"]) == ast.unparse(logical)


def test_model_spec_signature_behavior():
    assert ModelSpec(max_model_len=1024).signature == ""
    empty = ModelSpec(
        max_model_len=1024, model_name="", model_revision="", code_revision=""
    )
    assert empty.signature == ""

    a_rev1 = ModelSpec(
        max_model_len=1024,
        model_name="org/kvskew-demo",
        model_revision="rev-a",
    )
    a_rev1_longer = ModelSpec(
        max_model_len=4096,
        model_name="org/kvskew-demo",
        model_revision="rev-a",
    )
    a_rev2 = ModelSpec(
        max_model_len=1024,
        model_name="org/kvskew-demo",
        model_revision="rev-b",
    )
    a_unpinned = ModelSpec(
        max_model_len=1024,
        model_name="org/kvskew-demo",
        model_revision=None,
    )
    a_code_rev = ModelSpec(
        max_model_len=1024,
        model_name="org/kvskew-demo",
        model_revision="rev-a",
        code_revision="code-1",
    )
    other_model = ModelSpec(
        max_model_len=1024,
        model_name="org/other-model",
        model_revision="rev-a",
    )
    traversal = ModelSpec(
        max_model_len=1024,
        model_name="../../org/model:v1",
        model_revision="main/../../evil",
    )

    assert a_rev1.signature == a_rev1_longer.signature
    assert (
        replace(a_unpinned, model_revision="").signature == a_unpinned.signature
    )
    assert (
        replace(a_unpinned, code_revision="").signature == a_unpinned.signature
    )
    revision_only = ModelSpec(max_model_len=1024, model_revision="rev-a")
    assert (
        replace(revision_only, model_name="").signature
        == revision_only.signature
    )
    distinct = {
        a_rev1.signature,
        a_rev2.signature,
        a_unpinned.signature,
        a_code_rev.signature,
        other_model.signature,
        traversal.signature,
    }
    assert len(distinct) == 6
    for sig in distinct:
        assert re.fullmatch(r"[a-z0-9]+", sig), sig


def test_connector_create_includes_model_spec_signature(monkeypatch):
    captured: list[str] = []

    class _FakeRocksDB:
        @classmethod
        def from_envs(cls, conn_id, executor, **kwargs):
            captured.append(conn_id)
            return cls()

    import aibrix_kvcache.l2.connectors.rocksdb as rocksdb_mod

    monkeypatch.setattr(rocksdb_mod, "RocksDBConnector", _FakeRocksDB)
    executor = ThreadPoolExecutor(max_workers=1)
    try:
        Connector.create(
            ConnectorConfig(
                backend_name="ROCKSDB",
                namespace="aibrix",
                partition_id="h0_1_l0_3",
                executor=executor,
                block_spec_signature="lcnd16_bfloat16_d64",
                key_builder_signature="r",
                layout_signature="c",
                model_spec_signature="m0123456789abcdef",
            )
        )
    finally:
        executor.shutdown()

    assert captured == [
        "aibrix_h0_1_l0_3_m0123456789abcdef_lcnd16_bfloat16_d64rc"
    ]


@pytest.mark.parametrize(
    "storage,writer_dtype,matching_dtype,dtype_miss",
    [
        (torch.bfloat16, None, "auto", {"block_dtype": torch.float16}),
        (torch.uint8, "fp8_e4m3", "fp8", {"cache_dtype": "fp8_e5m2"}),
    ],
    ids=["bfloat16", "fp8"],
)
@pytest.mark.asyncio
async def test_rocksdb_l2_isolates_revision_dtype_and_head_size(
    tmp_path, monkeypatch, storage, writer_dtype, matching_dtype, dtype_miss
):
    from aibrix_kvcache import envs

    monkeypatch.setattr(envs, "AIBRIX_KV_CACHE_OL_ROCKSDB_ROOT", str(tmp_path))
    monkeypatch.setattr(envs, "AIBRIX_KV_CACHE_OL_ROCKSDB_TTL_S", 60)

    def open_cache(
        *,
        model_revision: str = "rev-a",
        block_dtype: torch.dtype = storage,
        cache_dtype: str | None = writer_dtype,
        head_size: int = 64,
    ) -> tuple[L2Cache, KVCacheBlockSpec]:
        spec = _make_block_spec(
            block_dtype=block_dtype,
            cache_dtype=cache_dtype,
            head_size=head_size,
        )
        model_spec = ModelSpec(
            max_model_len=1024,
            model_name="org/kvskew-demo",
            model_revision=model_revision,
        )
        cache = L2Cache(
            backend_name="ROCKSDB",
            placement_policy="SIMPLE",
            namespace="aibrix",
            block_spec=spec,
            executor=ThreadPoolExecutor(max_workers=1),
            key_builder=KeyBuilder.create(
                "ROLLING_HASH", block_size=spec.block_ntokens
            ),
            model_spec=model_spec,
        )
        status = cache.open()
        status.raise_if_not_ok()
        return cache, spec

    tokens = TokenListView(list(range(32)))

    writer, writer_spec = open_cache()
    writer_alloc = TensorPoolAllocator.create(
        capacity_nbytes=16 * writer_spec.block_nbytes
    )
    put_mrs = build_put_mrs(
        writer_alloc,
        writer_spec.block_nbytes,
        writer_spec.block_ntokens,
        None,
        tokens,
    )
    expected_bytes = [mr.to_tensor().clone() for mr in put_mrs]
    put_status = await writer.put(None, tokens, put_mrs)
    assert put_status.is_ok()
    assert put_status.value == 2
    release_mrs(put_mrs)
    writer.close()

    for kwargs in ({"model_revision": "rev-b"}, dtype_miss, {"head_size": 128}):
        reader, reader_spec = open_cache(**kwargs)
        try:
            exists = await reader.exists(None, tokens)
            assert exists.is_not_found()
            reader_alloc = TensorPoolAllocator.create(
                capacity_nbytes=16 * reader_spec.block_nbytes
            )
            get_mrs = build_get_mrs(
                reader_alloc,
                reader_spec.block_nbytes,
                reader_spec.block_ntokens,
                None,
                tokens,
            )
            get_status = await reader.get(None, tokens, get_mrs)
            assert get_status.is_not_found()
            release_mrs(get_mrs)
        finally:
            reader.close()

    same_reader, same_spec = open_cache(cache_dtype=matching_dtype)
    try:
        exists = await same_reader.exists(None, tokens)
        assert exists.is_ok()
        assert exists.value == 2
        same_alloc = TensorPoolAllocator.create(
            capacity_nbytes=16 * same_spec.block_nbytes
        )
        get_mrs = build_get_mrs(
            same_alloc,
            same_spec.block_nbytes,
            same_spec.block_ntokens,
            None,
            tokens,
        )
        get_status = await same_reader.get(None, tokens, get_mrs)
        assert get_status.is_ok()
        assert get_status.value == 2
        for mr, expected in zip(get_mrs, expected_bytes):
            assert torch.equal(mr.to_tensor(), expected)
        release_mrs(get_mrs)
    finally:
        same_reader.close()

    # Only 4 distinct RocksDB store directories should exist.
    assert len([p for p in tmp_path.iterdir() if p.is_dir()]) == 4


def test_cache_manager_forwards_model_spec_to_l2_cache(monkeypatch):
    from aibrix_kvcache import envs

    monkeypatch.setattr(envs, "AIBRIX_KV_CACHE_OL_L1_CACHE_ENABLED", False)
    monkeypatch.setattr(envs, "AIBRIX_KV_CACHE_OL_L2_CACHE_BACKEND", "MOCK")

    captured: dict[str, object] = {}

    class _FakeL2Cache:
        def __init__(self, *args, **kwargs):
            from aibrix_kvcache.l2.connectors import ConnectorFeature

            captured.update(kwargs)
            self.feature = ConnectorFeature()

        def open(self):
            from aibrix_kvcache.status import Status

            return Status.ok()

        def close(self):
            from aibrix_kvcache.status import Status

            return Status.ok()

    import aibrix_kvcache.cache_manager as cm_mod

    monkeypatch.setattr(cm_mod, "L2Cache", _FakeL2Cache)
    model_spec = ModelSpec(
        max_model_len=2048,
        model_name="org/model",
        model_revision="abc123",
    )
    config = KVCacheConfig(
        block_spec=_make_block_spec(),
        model_spec=model_spec,
    )
    manager = BaseKVCacheManager(config=config)
    try:
        assert captured.get("model_spec") is model_spec
    finally:
        manager.close()
