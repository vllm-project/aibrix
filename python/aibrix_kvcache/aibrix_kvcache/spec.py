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

import enum
import hashlib
import json
import re
from dataclasses import dataclass
from typing import List, Tuple

import torch

from . import envs

_NATIVE_DTYPE_ALIASES = {
    "float16": "half",
    "float32": "float",
    "float8_e4m3fn": "fp8_e4m3",
    "float8_e5m2": "fp8_e5m2",
}


@dataclass
class KVCacheTensorSpec:
    """The specification of the kv cache tensor.
    Args:
        heads: head ids. To support tensor parallelism.
        layers: layer ids. To support pipeline parallelism.
        head_size: head size.
    """

    heads: List[int]
    layers: List[int]
    head_size: int

    def __post_init__(self):
        if len(self.heads) <= 0:
            raise ValueError("The number of heads must be greater than 0.")
        if len(self.layers) <= 0:
            raise ValueError("The number of layers must be greater than 0.")
        if self.head_size <= 0:
            raise ValueError("Head size must be greater than 0.")


class KVCacheBlockLayout(enum.Enum):
    """The layout of the kv cache block.

    Args:
        NCLD:
            This layout signifies that the shape would be
            [num_tokens, 2 (k & v), num_layers, layer_dim].
            |<------------------------ Block i ------------------------------>|
            |...|<------------------------ Token j ---------------------->|...|
            |...|<------------ K ---------->|<------------ V ------------>|...|
            |...|<-- Layer 0 ->||<-- L 1 ->|...|<-- L 0 ->||<-- L 1 ->|...|...|

        LCND:
            This layout signifies that the shape would be
            [num_layers, 2 (k & v), num_tokens, layer_dim].
            |<------------------------ Block i ------------------------------>|
            |...|<------------------------ Layer j ---------------------->|...|
            |...|<------------ K ---------->|<------------ V ------------>|...|
            |...|<-- Token 0 ->||<-- T 1 ->|...|<-- T 0 ->||<-- T 1 ->|...|...|

    """

    NCLD = enum.auto()
    LCND = enum.auto()


@dataclass
class KVCacheBlockSpec:
    """The specification of the kv cache block.
    Args:
        block_ntokens: The number of tokens in each block.
        block_dtype: The dtype of the kv cache block.
        block_layout: The layout of the kv cache block.
        tensor_spec: The specification of the kv cache tensor.
        cache_dtype: Optional logical KV encoding when several formats share
            the same storage dtype.
    """

    block_ntokens: int
    block_dtype: torch.dtype
    block_layout: KVCacheBlockLayout
    tensor_spec: KVCacheTensorSpec
    cache_dtype: str | None = None

    def __post_init__(self):
        if self.block_ntokens <= 0:
            raise ValueError("block_ntokens must be greater than 0.")
        self.engine_block_ntokens = self.block_ntokens
        # If AIBRIX_KV_CACHE_OL_BLOCK_SIZE is set, use it to override
        # block spec's block_ntokens
        configured_block_ntokens = envs.AIBRIX_KV_CACHE_OL_BLOCK_SIZE
        if configured_block_ntokens > 0:
            assert (
                configured_block_ntokens & (configured_block_ntokens - 1) == 0
            ), "AIBRIX_KV_CACHE_OL_BLOCK_SIZE must be power of two"
            self.block_ntokens = configured_block_ntokens

        self.block_nbytes: int = (
            2
            * self.block_ntokens
            * len(self.tensor_spec.layers)
            * len(self.tensor_spec.heads)
            * self.tensor_spec.head_size
            * self.block_dtype.itemsize
        )
        self.engine_block_nbytes: int = (
            2
            * self.engine_block_ntokens
            * len(self.tensor_spec.layers)
            * len(self.tensor_spec.heads)
            * self.tensor_spec.head_size
            * self.block_dtype.itemsize
        )
        self.block_shape: Tuple[int, ...] = self._get_block_shape(
            self.block_ntokens
        )
        self.engine_block_shape: Tuple[int, ...] = self._get_block_shape(
            self.engine_block_ntokens
        )
        self.block_shape_token_dim: int = 0
        if self.block_layout == KVCacheBlockLayout.NCLD:
            self.block_shape_token_dim = 0
        else:
            self.block_shape_token_dim = 2

    def _get_block_shape(self, block_ntokens: int) -> Tuple[int, ...]:
        if self.block_layout == KVCacheBlockLayout.NCLD:
            return (
                block_ntokens,
                2,
                len(self.tensor_spec.layers),
                len(self.tensor_spec.heads),
                self.tensor_spec.head_size,
            )
        elif self.block_layout == KVCacheBlockLayout.LCND:
            return (
                len(self.tensor_spec.layers),
                2,
                block_ntokens,
                len(self.tensor_spec.heads),
                self.tensor_spec.head_size,
            )

    def _dtype_signature(self) -> str:
        storage = str(self.block_dtype).removeprefix("torch.")
        logical = (self.cache_dtype or "").strip().lower()
        if logical == "fp8":
            logical = "fp8_e4m3"

        # vLLM uses uint8 for both FP8 encodings. A native torch dtype
        # can already identify the encoding without an extra token.
        if logical in ("", "auto", storage, _NATIVE_DTYPE_ALIASES.get(storage)):
            return storage

        # Store IDs are also directory names. Reserve a double underscore
        # for hashed custom formats so they cannot alias literal names.
        if not re.fullmatch(r"[a-z0-9][a-z0-9_]{0,63}", logical):
            digest = hashlib.sha256(logical.encode()).hexdigest()[:16]
            return f"{storage}__{digest}"
        return f"{storage}_{logical}"

    @property
    def signature(self) -> str:
        return (
            f"{self.block_layout.name.lower()}{self.block_ntokens}"
            f"_{self._dtype_signature()}_d{self.tensor_spec.head_size}"
        )


@dataclass
class ModelSpec:
    """Model specification.

    Args:
        max_model_len: Max length of a sequence (including prompt and output).
        max_num_batched_tokens: Max num. of tokens to be processed in a single
                                iteration. <= 0 means using kvcache's chunk size
                                as the max num of batched tokens.
        model_name: Optional model identifier used to isolate L2 cache entries
                    across checkpoints that share the same KV layout.
        model_revision: Optional model revision (e.g., pinned commit or tag).
        code_revision: Optional custom modeling code revision.
    """

    max_model_len: int
    max_num_batched_tokens: int = -1
    model_name: str | None = None
    model_revision: str | None = None
    code_revision: str | None = None

    def __post_init__(self):
        if self.max_model_len <= 0:
            raise ValueError("max_model_len must be greater than 0.")

    @property
    def signature(self) -> str:
        if not (self.model_name or self.model_revision or self.code_revision):
            return ""
        payload = json.dumps(
            [
                self.model_name or None,
                self.model_revision or None,
                self.code_revision or None,
            ],
            separators=(",", ":"),
        ).encode("utf-8")
        return f"m{hashlib.sha256(payload).hexdigest()[:16]}"
