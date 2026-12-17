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
