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

import os
from types import SimpleNamespace

import pytest
import torch

from aibrix_kvcache import KVCacheBlockLayout

pytestmark = pytest.mark.skipif(
    not torch.cuda.is_available(),
    reason="Requires CUDA and the AIBrix CUDA extension",
)


@torch.inference_mode()
def test_type2_load_waits_for_current_stream():
    pytest.importorskip(
        "vllm.utils.math_utils",
        reason="Requires the newer vLLM utils layout",
    )
    pytest.importorskip(
        "flashinfer",
        reason="Type2 imports the FlashInfer backend",
    )
    from aibrix_kvcache.integration.vllm.kv_connector import (
        aibrix_offloading_connector_type2 as type2,
    )

    if os.environ.get("CUDA_LAUNCH_BLOCKING") == "1":
        pytest.skip("CUDA_LAUNCH_BLOCKING=1 masks the stream race")

    worker_cls = type2.AIBrixOffloadingConnectorWorker
    worker = worker_cls.__new__(worker_cls)
    producer = torch.cuda.Stream(device=0)
    worker._recv_stream = torch.cuda.Stream(device=0)

    with torch.cuda.device(0), torch.cuda.stream(producer):
        block_size = 16
        head_size = 64
        offloaded = (
            torch.arange(
                1,
                2 * block_size * head_size + 1,
                dtype=torch.float32,
                device="cpu",
            )
            .to(torch.float16)
            .reshape(1, 2, block_size, head_size)
            .pin_memory()
        )
        kv_cache = torch.zeros(
            (2, 2, block_size, 1, head_size),
            dtype=torch.float16,
            device="cuda",
        )
        slots = torch.arange(
            block_size, 2 * block_size, dtype=torch.long, device="cuda"
        )
        worker._recv_slot_mapping = torch.full(
            (block_size,), -1, dtype=torch.long, device="cuda"
        )
        scale = torch.ones((), dtype=torch.float32, device="cuda")
        worker.layer_name_idx_mapping = {"layer": 0}
        worker.num_layers = 1
        worker.cache_block_ntokens = block_size
        worker.engine_block_ntokens = block_size
        worker.block_layout = KVCacheBlockLayout.LCND
        worker.kv_layout_blocks_first = False
        worker.layers_kv_caches = [kv_cache]
        worker.k_scales = [scale]
        worker.v_scales = [scale]
        worker._meta_cache = {
            "req": SimpleNamespace(context_slot_mapping=slots)
        }
        worker._acquired_kvcache_handles = {
            "req": SimpleNamespace(
                to_tensors=lambda: [offloaded],
                release=lambda: None,
            )
        }
        metadata = {"req": SimpleNamespace(context_len=0)}

        expected = torch.zeros(
            kv_cache.shape, dtype=kv_cache.dtype, device="cpu"
        )
        expected[:, 1].copy_(offloaded[0].reshape(2, block_size, 1, head_size))

        # Warm CUDA modules and the extension's temporary pointer allocations.
        delay_done = torch.cuda.Event()
        delay_done.record()
        torch.cuda._sleep(1)
        torch.cuda.synchronize()
        for _ in range(3):
            worker._start_load_kv(metadata, "layer")
            torch.cuda.synchronize()
        torch.testing.assert_close(kv_cache.cpu(), expected, rtol=0, atol=0)

        kv_cache.zero_()
        worker._recv_slot_mapping.fill_(-1)
        torch.cuda.synchronize()

        try:
            # One SM sleeps while the receive stream can run on the others.
            torch.cuda._sleep(200_000_000)
            delay_done.record()
            assert not delay_done.query(), "Producer delay was not established"
            worker._start_load_kv(metadata, "layer")
            worker.wait_for_layer_load(metadata, "layer")
        finally:
            # Drain both streams even if an assertion fails.
            torch.cuda.synchronize()

        torch.testing.assert_close(
            kv_cache.cpu(),
            expected,
            rtol=0,
            atol=0,
            msg=lambda details: "Type2 load read stale mapping\n" + details,
        )


@torch.inference_mode()
def test_type2_multilayer_load_overlaps_with_current_stream():
    pytest.importorskip(
        "vllm.utils.math_utils",
        reason="Requires the newer vLLM utils layout",
    )
    pytest.importorskip(
        "flashinfer",
        reason="Type2 imports the FlashInfer backend",
    )
    from aibrix_kvcache.integration.vllm.kv_connector import (
        aibrix_offloading_connector_type2 as type2,
    )

    if os.environ.get("CUDA_LAUNCH_BLOCKING") == "1":
        pytest.skip("CUDA_LAUNCH_BLOCKING=1 masks stream overlap")

    worker_cls = type2.AIBrixOffloadingConnectorWorker
    worker = worker_cls.__new__(worker_cls)
    producer = torch.cuda.Stream(device=0)
    worker._recv_stream = torch.cuda.Stream(device=0)

    with torch.cuda.device(0), torch.cuda.stream(producer):
        num_layers = 2
        block_size = 16
        head_size = 64
        offloaded = (
            torch.arange(
                1,
                num_layers * 2 * block_size * head_size + 1,
                dtype=torch.float32,
                device="cpu",
            )
            .to(torch.float16)
            .reshape(num_layers, 2, block_size, head_size)
            .pin_memory()
        )
        kv_caches = [
            torch.zeros(
                (2, 2, block_size, 1, head_size),
                dtype=torch.float16,
                device="cuda",
            )
            for _ in range(num_layers)
        ]
        slots = torch.arange(
            block_size, 2 * block_size, dtype=torch.long, device="cuda"
        )
        bad_slots = torch.full_like(slots, -1)
        worker._recv_slot_mapping = torch.full(
            (block_size,), -1, dtype=torch.long, device="cuda"
        )
        scale = torch.ones((), dtype=torch.float32, device="cuda")
        worker.no_compile_layers = {"layer0": None, "layer1": None}
        worker.layer_name_idx_mapping = {"layer0": 0, "layer1": 1}
        worker.num_layers = num_layers
        worker.cache_block_ntokens = block_size
        worker.engine_block_ntokens = block_size
        worker.block_layout = KVCacheBlockLayout.LCND
        worker.kv_layout_blocks_first = False
        worker.layers_kv_caches = kv_caches
        worker.k_scales = [scale] * num_layers
        worker.v_scales = [scale] * num_layers
        worker._meta_cache = {
            "req": SimpleNamespace(context_slot_mapping=slots)
        }
        release_count = 0

        def release():
            nonlocal release_count
            release_count += 1

        def make_handles():
            return {
                "req": SimpleNamespace(
                    to_tensors=lambda: [offloaded],
                    release=release,
                )
            }

        metadata = {"req": SimpleNamespace(context_len=0)}

        expected = []
        for lid in range(num_layers):
            exp = torch.zeros(
                kv_caches[lid].shape,
                dtype=kv_caches[lid].dtype,
                device="cpu",
            )
            exp[:, 1].copy_(
                offloaded[lid].reshape(2, block_size, 1, head_size)
            )
            expected.append(exp)

        # Warm CUDA modules and the extension's temporary pointer allocations.
        compute_done = torch.cuda.Event()
        compute_done.record()
        torch.cuda._sleep(1)
        torch.cuda.synchronize()
        for _ in range(3):
            worker._acquired_kvcache_handles = make_handles()
            worker._start_load_kv(metadata, "layer0")
            worker.wait_for_layer_load(metadata, "layer0")
            worker.wait_for_layer_load(metadata, "layer1")
            torch.cuda.synchronize()
        for kv_cache, exp in zip(kv_caches, expected):
            torch.testing.assert_close(kv_cache.cpu(), exp, rtol=0, atol=0)

        for kv_cache in kv_caches:
            kv_cache.zero_()
        worker._recv_slot_mapping.fill_(-1)
        worker._meta_cache["req"].context_slot_mapping = slots
        worker._acquired_kvcache_handles = make_handles()
        release_count = 0
        torch.cuda.synchronize()

        try:
            worker._start_load_kv(metadata, "layer0")
            # Swap the cached mapping after layer 0 so a redundant layer 1
            # copy would overwrite _recv_slot_mapping with -1.
            worker._meta_cache["req"].context_slot_mapping = bad_slots
            # Simulate in-flight compute on the current stream before
            # wait_for_layer_load kicks off layer 1.
            torch.cuda._sleep(200_000_000)
            compute_done.record()
            assert not compute_done.query(), "Compute delay was not established"

            worker.wait_for_layer_load(metadata, "layer0")
            assert release_count == 0
            worker.wait_for_layer_load(metadata, "layer1")
            assert release_count == 1
            assert not worker._acquired_kvcache_handles
            assert not compute_done.query(), (
                "Layer 1 load serialized behind current stream"
            )
        finally:
            # Drain both streams even if an assertion fails.
            torch.cuda.synchronize()

        torch.testing.assert_close(
            worker._recv_slot_mapping.cpu(),
            slots.cpu(),
            rtol=0,
            atol=0,
            msg=lambda details: "Layer 1 overwrote _recv_slot_mapping\n"
            + details,
        )
        for lid, (kv_cache, exp) in enumerate(zip(kv_caches, expected)):
            torch.testing.assert_close(
                kv_cache.cpu(),
                exp,
                rtol=0,
                atol=0,
                msg=lambda details, layer=lid: (
                    f"Type2 layer {layer} load mismatch\n" + details
                ),
            )


@torch.inference_mode()
def test_type2_aborted_step_syncs_recv_stream_before_release():
    pytest.importorskip(
        "vllm.utils.math_utils",
        reason="Requires the newer vLLM utils layout",
    )
    pytest.importorskip(
        "flashinfer",
        reason="Type2 imports the FlashInfer backend",
    )
    from aibrix_kvcache.integration.vllm.kv_connector import (
        aibrix_offloading_connector_type2 as type2,
    )

    if os.environ.get("CUDA_LAUNCH_BLOCKING") == "1":
        pytest.skip("CUDA_LAUNCH_BLOCKING=1 masks stream overlap")

    worker_cls = type2.AIBrixOffloadingConnectorWorker
    worker = worker_cls.__new__(worker_cls)
    producer = torch.cuda.Stream(device=0)
    worker._recv_stream = torch.cuda.Stream(device=0)

    with torch.cuda.device(0), torch.cuda.stream(producer):
        num_layers = 2
        block_size = 16
        head_size = 64
        numel = num_layers * 2 * block_size * head_size
        step1_offloaded = (
            torch.arange(1, numel + 1, dtype=torch.float32, device="cpu")
            .to(torch.float16)
            .reshape(num_layers, 2, block_size, head_size)
            .pin_memory()
        )
        step2_offloaded = (
            torch.arange(
                numel + 1, 2 * numel + 1, dtype=torch.float32, device="cpu"
            )
            .to(torch.float16)
            .reshape(num_layers, 2, block_size, head_size)
            .pin_memory()
        )
        kv_caches = [
            torch.zeros(
                (2, 2, block_size, 1, head_size),
                dtype=torch.float16,
                device="cuda",
            )
            for _ in range(num_layers)
        ]
        step1_slots = torch.arange(
            0, block_size, dtype=torch.long, device="cuda"
        )
        step2_slots = torch.arange(
            block_size, 2 * block_size, dtype=torch.long, device="cuda"
        )
        worker._recv_slot_mapping = torch.full(
            (block_size,), -1, dtype=torch.long, device="cuda"
        )
        scale = torch.ones((), dtype=torch.float32, device="cuda")
        worker.no_compile_layers = {"layer0": None, "layer1": None}
        worker.layer_name_idx_mapping = {"layer0": 0, "layer1": 1}
        worker.num_layers = num_layers
        worker.cache_block_ntokens = block_size
        worker.engine_block_ntokens = block_size
        worker.block_layout = KVCacheBlockLayout.LCND
        worker.kv_layout_blocks_first = False
        worker.layers_kv_caches = kv_caches
        worker.k_scales = [scale] * num_layers
        worker.v_scales = [scale] * num_layers
        worker.kv_group = None
        worker._meta_cache = {}
        worker._acquired_kvcache_handles = {}
        worker._send_lengths = {}

        step1_done = torch.cuda.Event()
        released_before_recv_done = False
        step_handles = {}

        def _update_meta_cache(meta):
            for req_id, req_meta in meta.items():
                worker._meta_cache[req_id] = SimpleNamespace(
                    context_slot_mapping=req_meta.slots
                )

        def _recv_kv_impl(req_meta):
            worker._acquired_kvcache_handles[req_meta.req_id] = step_handles[
                req_meta.req_id
            ]
            return block_size

        worker._update_meta_cache = _update_meta_cache
        worker._recv_kv_impl = _recv_kv_impl

        def on_step1_release():
            nonlocal released_before_recv_done
            if not step1_done.query():
                released_before_recv_done = True

        step_handles["req1"] = SimpleNamespace(
            to_tensors=lambda: [step1_offloaded],
            release=on_step1_release,
        )
        step_handles["req2"] = SimpleNamespace(
            to_tensors=lambda: [step2_offloaded],
            release=lambda: None,
        )

        meta1 = {
            "req1": SimpleNamespace(
                req_id="req1",
                context_len=0,
                query_len=block_size,
                slots=step1_slots,
                state=None,
            )
        }
        meta2 = {
            "req2": SimpleNamespace(
                req_id="req2",
                context_len=0,
                query_len=block_size,
                slots=step2_slots,
                state=None,
            )
        }

        expected_l0 = torch.zeros(
            kv_caches[0].shape, dtype=kv_caches[0].dtype, device="cpu"
        )
        expected_l0[:, 0].copy_(
            step1_offloaded[0].reshape(2, block_size, 1, head_size)
        )
        expected_l0[:, 1].copy_(
            step2_offloaded[0].reshape(2, block_size, 1, head_size)
        )
        expected_l1 = torch.zeros(
            kv_caches[1].shape, dtype=kv_caches[1].dtype, device="cpu"
        )
        expected_l1[:, 1].copy_(
            step2_offloaded[1].reshape(2, block_size, 1, head_size)
        )

        # Warm CUDA modules and allocator before timing stream dependencies.
        step1_done.record()
        torch.cuda._sleep(1)
        torch.cuda.synchronize()
        worker.start_load_kv_before_update(meta2)
        worker.wait_for_layer_load(meta2, "layer0")
        worker.wait_for_layer_load(meta2, "layer1")
        torch.cuda.synchronize()

        for kv_cache in kv_caches:
            kv_cache.zero_()
        worker._recv_slot_mapping.fill_(-1)
        released_before_recv_done = False
        torch.cuda.synchronize()

        try:
            # Step 1 starts loading layer 0 and aborts before layer 1 finishes.
            worker.start_load_kv_before_update(meta1)
            with torch.cuda.stream(worker._recv_stream):
                torch.cuda._sleep(200_000_000)
                step1_done.record()
            assert not step1_done.query(), (
                "Step 1 recv delay was not established"
            )

            # Step 2 must synchronize _recv_stream before releasing Step 1's
            # handles or overwriting _recv_slot_mapping.
            worker.start_load_kv_before_update(meta2)
            assert not released_before_recv_done, (
                "Step 1 handles released while _recv_stream was still running"
            )
            assert step1_done.query(), (
                "Step 2 did not drain _recv_stream before proceeding"
            )

            worker.wait_for_layer_load(meta2, "layer0")
            worker.wait_for_layer_load(meta2, "layer1")
        finally:
            torch.cuda.synchronize()

        torch.testing.assert_close(
            kv_caches[0].cpu(), expected_l0, rtol=0, atol=0
        )
        torch.testing.assert_close(
            kv_caches[1].cpu(), expected_l1, rtol=0, atol=0
        )
