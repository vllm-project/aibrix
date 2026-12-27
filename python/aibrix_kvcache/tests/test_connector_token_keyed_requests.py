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

"""The offloading connector keys KV by token ids, so it must keep requests
whose KV also depends on something else (LoRA weights, multimodal items,
prompt embeddings, cache_salt) out of the cache.

Like ``test_connector_inheritance.py``, this loads the code under test from
the connector source with ``ast`` instead of importing the module, which
needs a newer vLLM than the test pin. The scheduler-side classes only need
``torch`` and a few stand-ins, so ``build_connector_meta`` runs for real.
"""

import ast
import enum
import logging
from dataclasses import dataclass, field
from pathlib import Path
from types import SimpleNamespace
from typing import Any, Callable, Optional

import torch

TYPE1_SRC = (
    Path(__file__).resolve().parents[1]
    / "aibrix_kvcache"
    / "integration"
    / "vllm"
    / "kv_connector"
    / "aibrix_offloading_connector_type1.py"
)
HELPER = "_kv_depends_only_on_token_ids"
SCHEDULER_NODES = {
    "AIBrixOffloadingConnectorRequestState",
    "AIBrixOffloadingConnectorRequestMetadata",
    "AIBrixOffloadingConnectorMetadata",
    "AIBrixOffloadingConnectorScheduler",
    HELPER,
}
BLOCK_SIZE = 16


def _load_from_source() -> dict:
    tree = ast.parse(TYPE1_SRC.read_text(encoding="utf-8"))
    nodes = [
        node
        for node in tree.body
        if isinstance(node, (ast.ClassDef, ast.FunctionDef))
        and node.name in SCHEDULER_NODES
    ]
    # AIBrixOffloadingConnector.get_num_new_matched_tokens is the only
    # scheduler-side hook that sees the full vLLM Request.
    (connector,) = [
        node
        for node in tree.body
        if isinstance(node, ast.ClassDef)
        and node.name == "AIBrixOffloadingConnector"
    ]
    (matched_tokens,) = [
        node
        for node in connector.body
        if isinstance(node, ast.FunctionDef)
        and node.name == "get_num_new_matched_tokens"
    ]
    namespace = {
        "Any": Any,
        "Callable": Callable,
        "Optional": Optional,
        "dataclass": dataclass,
        "field": field,
        "enum": enum,
        "torch": torch,
        "logger": logging.getLogger(__name__),
        "round_up": lambda x, y: ((x + y - 1) // y) * y,
        # Stand-ins for the vLLM / aibrix_kvcache base classes.
        "CachedPyObjectBase": object,
        "KVConnectorMetadata": object,
    }
    module = ast.Module(body=[*nodes, matched_tokens], type_ignores=[])
    exec(compile(module, str(TYPE1_SRC), "exec"), namespace)
    return namespace


def _helper():
    namespace = _load_from_source()
    assert HELPER in namespace, f"{HELPER} not found in {TYPE1_SRC.name}"
    return namespace[HELPER]


def _new_req(req_id: str = "req", **overrides):
    fields = dict(
        req_id=req_id,
        prompt_token_ids=list(range(3 * BLOCK_SIZE)),
        mm_features=[],
        lora_request=None,
        prompt_embeds=None,
        num_computed_tokens=0,
        block_ids=([0, 1, 2],),
    )
    fields.update(overrides)
    return SimpleNamespace(**fields)


def _scheduler_output(*reqs):
    return SimpleNamespace(
        finished_req_ids=set(),
        scheduled_new_reqs=list(reqs),
        num_scheduled_tokens={r.req_id: 3 * BLOCK_SIZE for r in reqs},
        scheduled_cached_reqs=SimpleNamespace(
            req_ids=[],
            num_computed_tokens=[],
            new_block_ids=[],
            resumed_req_ids=set(),
        ),
    )


def _scheduler(namespace: dict):
    config = SimpleNamespace(
        kv_transfer_config=SimpleNamespace(kv_role="kv_both"),
        cache_config=SimpleNamespace(block_size=BLOCK_SIZE),
    )
    return namespace["AIBrixOffloadingConnectorScheduler"](config)


def test_text_request_is_token_keyed():
    assert _helper()(_new_req())


def test_requests_whose_kv_depends_on_more_than_token_ids_are_not_cached():
    helper = _helper()
    image = SimpleNamespace(identifier="image-a")
    adapter = SimpleNamespace(lora_name="sql", lora_int_id=1)
    # Images share placeholder token ids.
    assert not helper(_new_req(mm_features=[image]))
    # vLLM < 0.11 carried mm_hashes instead of mm_features.
    assert not helper(_new_req(mm_features=None, mm_hashes=["image-a"]))
    # Adapters change the KV of the same tokens.
    assert not helper(_new_req(lora_request=adapter))
    # Prompt-embeds positions have token id 0, and a pure prompt-embeds
    # request has no prompt_token_ids at all.
    assert not helper(_new_req(prompt_embeds=object()))
    assert not helper(_new_req(prompt_token_ids=None, prompt_embeds=object()))


def test_build_connector_meta_only_sends_token_keyed_requests():
    scheduler = _scheduler(_load_from_source())
    meta = scheduler.build_connector_meta(
        _scheduler_output(
            _new_req("text"),
            _new_req("image", mm_features=[SimpleNamespace(identifier="a")]),
            _new_req("lora", lora_request=SimpleNamespace(lora_int_id=1)),
        )
    )
    assert sorted(meta.requests) == ["text"]


def test_build_connector_meta_accepts_prompt_embeds_requests():
    scheduler = _scheduler(_load_from_source())
    embeds = torch.zeros(3 * BLOCK_SIZE, 8)
    # Used to raise TypeError from len(None) and stop the engine core.
    meta = scheduler.build_connector_meta(
        _scheduler_output(
            _new_req("embeds", prompt_token_ids=None, prompt_embeds=embeds)
        )
    )
    assert len(meta.requests) == 0


def test_salted_requests_bypass_the_cache():
    namespace = _load_from_source()
    scheduler = _scheduler(namespace)
    connector = SimpleNamespace(connector_scheduler=scheduler)
    matched_tokens = namespace["get_num_new_matched_tokens"]

    salted = SimpleNamespace(request_id="salted", cache_salt="tenant-a")
    plain = SimpleNamespace(request_id="plain", cache_salt=None)
    assert matched_tokens(connector, salted, 0) == (0, False)
    assert matched_tokens(connector, plain, 0) == (0, False)

    meta = scheduler.build_connector_meta(
        _scheduler_output(_new_req("salted"), _new_req("plain"))
    )
    assert sorted(meta.requests) == ["plain"]

    # The bypass entry is dropped when the request finishes.
    scheduler.request_finished(salted, [])
    meta = scheduler.build_connector_meta(_scheduler_output(_new_req("salted")))
    assert sorted(meta.requests) == ["salted"]
