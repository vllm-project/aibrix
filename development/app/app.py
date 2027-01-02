from flask import Flask, request, Response, jsonify, make_response, g
from flask_httpauth import HTTPTokenAuth
from functools import wraps
from werkzeug import serving
import base64
import random
import re
import logging
import math
import struct
import sys
import threading
import time
from datetime import datetime
from dataclasses import dataclass
from random import randint
import os
import uuid
import json
from typing import Optional

from mock_recorder import RequestRecorder
from pd_contracts import add_prompt_token_ids, parse_fault_headers, validate_or_build
from sglang_handoff import InMemorySGLangHandoffStore, KubernetesSGLangHandoffStore


def _load_metrics_overrides():
    raw = os.getenv("METRICS_OVERRIDES", "")
    if not raw:
        return {}
    parsed = json.loads(raw)
    if not isinstance(parsed, dict):
        raise ValueError("METRICS_OVERRIDES must be a JSON object")
    return parsed


# Global storage for overridden values
overrides = _load_metrics_overrides()

MODEL_NAME = os.getenv("MODEL_NAME", "llama2-7b")
DEPLOYMENT_NAME = os.getenv("DEPLOYMENT_NAME", "llama2-7b")
NAMESPACE = os.getenv("POD_NAMESPACE", "default")
# Kubernetes sets HOSTNAME to the pod name; fall back to the deployment name.
POD_NAME = os.getenv("POD_NAME") or os.getenv("HOSTNAME") or DEPLOYMENT_NAME
DEFAULT_REPLICAS = int(os.getenv("DEFAULT_REPLICAS", "1"))
SERVER_PORT = int(os.getenv("SERVER_PORT", "8000"))
SIMULATION = os.getenv("SIMULATION", "disabled")
STANDALONE_MODE = os.getenv("STANDALONE_MODE", "false").lower() in ("true", "1", "yes")

# Optional kubernetes import (only needed in Kubernetes environment)
if not STANDALONE_MODE:
    try:
        from kubernetes import client, config
    except Exception as e:
        print(f"Failed to import kubernetes, skip: {e}")
        STANDALONE_MODE = True  # Fall back to standalone mode

# Optional simulator/vidur imports - only loaded when SIMULATION is enabled
if SIMULATION != "disabled":
    try:
        from simulator import Simulator
        from vidur.config import SimulationConfig
        from vidur.entities import Request as VidurRequest
    except ImportError as e:
        print(f"Simulator/vidur not available: {e}")
        SIMULATION = "disabled"
    except Exception as e:
        print(f"Error loading simulator: {e}")
        SIMULATION = "disabled"

modelMaps = {
    "llama2-7b": "meta-llama/Llama-2-7b-hf",
    "llama2-70b": "meta-llama/Llama-2-70b-hf",
}

# Polyfill the necessary arguments (only if simulator is enabled)
if SIMULATION != "disabled":
    if "--replica_config_device" not in sys.argv:
        sys.argv.append("--replica_config_device")
        sys.argv.append(SIMULATION)
    if "--replica_config_model_name" not in sys.argv:
        sys.argv.append("--replica_config_model_name")
        sys.argv.append(modelMaps.get(MODEL_NAME, MODEL_NAME))

tokenizer = None
tiktoken_encoding = None
simulator = None  # Optional[Simulator] when simulation is enabled
MAX_LOGGED_BODY_CHARS = int(os.getenv("MAX_LOGGED_BODY_CHARS", "4096"))
MOCK_REQUEST_DURATION_SECONDS = float(
    os.getenv("MOCK_REQUEST_DURATION_SECONDS", "0.2")
)
MOCK_CAPACITY_AWARE_LATENCY = os.getenv(
    "MOCK_CAPACITY_AWARE_LATENCY", "true"
).lower() in ("true", "1", "yes")
MOCK_SERVER_CAPACITY = int(os.getenv("MOCK_SERVER_CAPACITY", "1"))
MOCK_BASE_LATENCY_SECONDS = float(os.getenv("MOCK_BASE_LATENCY_SECONDS", "0.05"))
MOCK_TTFT_BASE_SECONDS = float(os.getenv("MOCK_TTFT_BASE_SECONDS", "0.03"))
MOCK_PREFILL_SECONDS_PER_1K_TOKENS = float(
    os.getenv("MOCK_PREFILL_SECONDS_PER_1K_TOKENS", "0.02")
)
MOCK_DECODE_SECONDS_PER_TOKEN = float(
    os.getenv("MOCK_DECODE_SECONDS_PER_TOKEN", "0.002")
)
MOCK_OVERLOAD_PENALTY_SECONDS = float(
    os.getenv("MOCK_OVERLOAD_PENALTY_SECONDS", "0.08")
)
MOCK_LATENCY_JITTER_SECONDS = float(os.getenv("MOCK_LATENCY_JITTER_SECONDS", "0.01"))

_mock_capacity_lock = threading.Lock()
_mock_capacity_inflight = 0
_mock_capacity_max_inflight = 0
_mock_capacity_requests = 0

# Async video jobs deliberately live in one mock process only. The gateway E2E
# suite runs several mock replicas, so status/content/delete requests succeed
# only when AsyncJobRegistry pins them back to the pod that accepted the create.
_mock_video_jobs_lock = threading.Lock()
_mock_video_jobs = {}

# Uploaded voices are pod-local, as vLLM-Omni keeps them on the serving pod's own disk: a voice
# uploaded through the gateway is listed and deleted only by the replica that took the upload.
_mock_uploaded_voices_lock = threading.Lock()
_mock_uploaded_voices = {}
_MOCK_BUILTIN_VOICES = [
    "aiden", "dylan", "eric", "one_anna", "ryan",
    "serena", "sohee", "uncle_fu", "vivian",
]

# Elastic EP scaling state served to the PodAutoscaler observation (#2288).
# The mock starts idle; /debug/elastic_ep drives the scaling window so the
# observe path can be exercised without a GPU engine.
_elastic_ep_lock = threading.Lock()
_elastic_ep_scaling_deadline = None

ELASTIC_EP_SCALING_ERROR = "The model is currently scaling. Please try again later."

# Persistent fault state set through /debug/fault, so an e2e test can make this
# pod fail and leave it failing: GET /health answers health_status, and every
# completion request answers request_status, until the fault is cleared. Unlike
# the x-aibrix-mock-* request headers it needs no cooperation from the client,
# so a gateway probe or a request the test did not send is failed too. The
# readiness (/ready) and liveness routes are not affected, so Kubernetes keeps
# the pod Ready and in the gateway's routable set.
_persistent_fault_lock = threading.Lock()
_persistent_fault = {"health_status": None, "request_status": None}
PERSISTENT_FAULT_FIELDS = ("health_status", "request_status")
PERSISTENT_FAULT_ERROR = "mock persistent failure injected"


def _persistent_fault_status(field):
    with _persistent_fault_lock:
        return _persistent_fault[field]


def _elastic_ep_scaling_active():
    with _elastic_ep_lock:
        deadline = _elastic_ep_scaling_deadline
    return deadline is not None and time.monotonic() < deadline


# Extract the api_key argument and prepare for authentication
api_key = None
for api_key_arg in ("--api_key", "--api-key"):
    try:
        index = sys.argv.index(api_key_arg)
        if index + 1 < len(sys.argv):
            api_key = sys.argv[index + 1]
            break
    except ValueError:
        pass

auth = HTTPTokenAuth(scheme="Bearer")


@auth.verify_token
def verify_token(token):
    if api_key is None:
        return True
    return token == api_key


@auth.error_handler
def auth_error(status):
    return (
        jsonify(
            {
                "error": {
                    "message": "Incorrect API key provided. You can find your API key at https://platform.openai.com/account/api-keys.",
                    "type": "authentication_error",
                    "param": None,
                    "code": "invalid_api_key",
                }
            }
        ),
        401,
    )


def auth_required(func):
    if api_key is None:
        return func
    return auth.login_required(func)


logger = logging.getLogger(__name__)

try:
    import tiktoken

    tiktoken_encoding = tiktoken.get_encoding("cl100k_base")
except Exception as e:
    logger.warning(f"Failed to initialize tiktoken fallback tokenizer: {e}")


# =============================================================================
# HELPER FUNCTIONS
# =============================================================================

def create_error_response(message, error_type="invalid_request_error", param=None, code=None, status_code=400):
    """
    Create a consistent OpenAI-compatible error response.

    Args:
        message: Error message to display
        error_type: Type of error (invalid_request_error, api_error, authentication_error, etc.)
        param: The parameter that caused the error (if applicable)
        code: Error code (if applicable)
        status_code: HTTP status code

    Returns:
        Tuple of (response, status_code)
    """
    return (
        jsonify({
            "error": {
                "message": message,
                "type": error_type,
                "param": param,
                "code": code,
            }
        }),
        status_code,
    )


def create_vllm_error(message, error_type, status_code):
    """
    Create a vLLM-specific error response.

    Args:
        message: Error message to display
        error_type: Type of error (InvalidUserInput, NotFoundError, etc.)
        status_code: HTTP status code

    Returns:
        Tuple of (response, status_code)
    """
    return (
        jsonify({
            "error": {
                "message": message,
                "type": error_type,
                "param": None,
                "code": status_code,
            }
        }),
        status_code,
    )


def _json_for_log(value, max_chars=MAX_LOGGED_BODY_CHARS):
    text = json.dumps(value, ensure_ascii=False, default=str)
    if len(text) <= max_chars:
        return text
    return text[:max_chars] + "...(truncated)"


def _log_mock_exchange(endpoint, payload, response):
    logger.info(
        "%s mock exchange\nrequest=%s\nresponse=%s",
        endpoint,
        _json_for_log(payload),
        _json_for_log(response),
    )


def _sleep_for_request_latency(started_at, simulated_latency):
    overhead = datetime.now().timestamp() - started_at
    if simulated_latency > overhead:
        time.sleep(simulated_latency - overhead)
    elif simulated_latency > 0.0:
        logger.warning(
            f"Latency is less than overhead: L{simulated_latency} - O{overhead}"
        )
    elif MOCK_REQUEST_DURATION_SECONDS > overhead:
        time.sleep(MOCK_REQUEST_DURATION_SECONDS - overhead)


@dataclass(frozen=True)
class MockLatencySample:
    latency_seconds: float
    ttft_seconds: float
    tpot_seconds: float
    inflight: int
    max_inflight: int
    capacity: int
    overload: int
    request_index: int


def _begin_capacity_aware_request(input_tokens, output_tokens):
    """Return a latency sample and reserve one mock worker slot.

    The model is intentionally simple but captures the core behavior needed by
    smart-client tests: requests are cheap until per-pod capacity is exceeded,
    then queueing pressure increases TTFT and end-to-end latency.
    """
    global _mock_capacity_inflight, _mock_capacity_max_inflight
    global _mock_capacity_requests

    input_token_count = max(int(input_tokens or 0), 0)
    output_token_count = max(int(output_tokens or 0), 0)
    capacity = max(MOCK_SERVER_CAPACITY, 1)
    prompt_latency = (
        input_token_count / 1000.0
    ) * MOCK_PREFILL_SECONDS_PER_1K_TOKENS
    decode_latency = output_token_count * MOCK_DECODE_SECONDS_PER_TOKEN
    jitter = (
        random.uniform(0.0, MOCK_LATENCY_JITTER_SECONDS)
        if MOCK_LATENCY_JITTER_SECONDS > 0
        else 0.0
    )

    with _mock_capacity_lock:
        _mock_capacity_inflight += 1
        _mock_capacity_requests += 1
        _mock_capacity_max_inflight = max(
            _mock_capacity_max_inflight, _mock_capacity_inflight
        )
        inflight = _mock_capacity_inflight
        max_inflight = _mock_capacity_max_inflight
        request_index = _mock_capacity_requests

    overload = max(inflight - capacity, 0)
    overload_latency = overload * MOCK_OVERLOAD_PENALTY_SECONDS
    ttft = MOCK_TTFT_BASE_SECONDS + prompt_latency + overload_latency
    latency = max(MOCK_BASE_LATENCY_SECONDS, ttft + decode_latency + jitter)
    tpot = max((latency - ttft) / max(output_token_count, 1), 0.0)
    return MockLatencySample(
        latency_seconds=latency,
        ttft_seconds=ttft,
        tpot_seconds=tpot,
        inflight=inflight,
        max_inflight=max_inflight,
        capacity=capacity,
        overload=overload,
        request_index=request_index,
    )


def _end_capacity_aware_request():
    global _mock_capacity_inflight
    with _mock_capacity_lock:
        _mock_capacity_inflight = max(_mock_capacity_inflight - 1, 0)


def _capacity_metrics(sample):
    if sample is None:
        return None
    return {
        "time_to_first_token_seconds": round(sample.ttft_seconds, 6),
        "time_per_output_token_seconds": round(sample.tpot_seconds, 6),
        "mock_latency_seconds": round(sample.latency_seconds, 6),
        "mock_inflight_at_start": sample.inflight,
        "mock_max_inflight": sample.max_inflight,
        "mock_capacity": sample.capacity,
        "mock_overload": sample.overload,
        "mock_request_index": sample.request_index,
        "mock_pod": POD_NAME,
    }


def _sleep_for_mock_latency(started_at, simulated_latency, input_tokens, output_tokens):
    sample = None
    try:
        if MOCK_CAPACITY_AWARE_LATENCY:
            sample = _begin_capacity_aware_request(input_tokens, output_tokens)
            _sleep_for_request_latency(started_at, sample.latency_seconds)
        else:
            _sleep_for_request_latency(started_at, simulated_latency)
        return sample
    finally:
        if sample is not None:
            _end_capacity_aware_request()


def read_configs(file_path):
    """
    Reads a JSON file that store sensitive information.
    """
    try:
        with open(file_path, "r") as f:
            data = json.load(f)
            if not isinstance(data, dict):
                raise Exception("invalid config format, dict expected.")
            return data
    except Exception as e:
        print(f"Error reading JSON file: {e}")
        return {}


configs = read_configs("config.json")
HUGGINGFACE_TOKEN = configs.get("huggingface_token", "your huggingface token")

# Minimal 1x1 red PNG for mock image responses (89 bytes)
MOCK_PNG_B64 = (
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4"
    "2mP8z8BQDwADhQGAWjR9awAAAABJRU5ErkJggg=="
)

# Image model name patterns (case-insensitive)
_IMAGE_MODEL_KEYWORDS = {"image", "edit", "diffusion", "qwen-image", "z-image"}


# Pool of templates for the mock assistant reply. Picking one at random gives
# the mock server some response variety instead of always emitting the same
# sentence. `{model}` is the served model, `{pod}` is the answering pod name.
_SIMULATED_RESPONSE_TEMPLATES = [
    "This is a simulated message from {model} (pod {pod})!",
    "Hello from {model} on pod {pod} — this is a mock response.",
    "{model} here, served by {pod}. I'm a simulated reply for testing.",
    "Greetings! Pod {pod} running {model} generated this placeholder answer.",
    "Mock output from {model} (pod {pod}): everything looks good on my end.",
    "You've reached the simulated {model} endpoint on {pod}. How can I pretend to help?",
    "Beep boop — {model} on pod {pod} reporting in with a fake but friendly message.",
    "Pretend-thinking complete. {model} (pod {pod}) returns this canned response.",
]


def simulated_message(model, prefix=""):
    """Return a randomized mock assistant message for the given model.

    Each call picks a random template so streamed and non-streamed mock replies
    vary across requests, and embeds the answering pod name so it's clear which
    replica handled the request.
    """
    template = random.choice(_SIMULATED_RESPONSE_TEMPLATES)
    return prefix + template.format(model=model, pod=POD_NAME)


# =============================================================================
# PD DISAGGREGATION HELPERS (vLLM SHFS mode)
# =============================================================================

def _is_prefill_request(data: dict) -> bool:
    """Detect a vLLM PD prefill request (gateway sets do_remote_decode=true)."""
    kv = data.get("kv_transfer_params")
    return isinstance(kv, dict) and kv.get("do_remote_decode") is True


def _mock_prefill_kv_transfer_params() -> dict:
    """Return mock kv_transfer_params as a real vLLM prefill pod would include in its response."""
    return {
        "do_remote_decode": False,
        "do_remote_prefill": True,
        "remote_engine_id": "mock-engine-" + uuid.uuid4().hex[:8],
        "remote_block_ids": list(range(random.randint(1, 8))),
        "remote_host": None,   # gateway will fill this in with prefill pod IP
        "remote_port": 8200,
    }


# =============================================================================
# PD DISAGGREGATION HELPERS (TensorRT-LLM)
# =============================================================================

def _is_trtllm_prefill_request(data: dict) -> bool:
    """Detect a TRT-LLM PD prefill request (disaggregated_params.request_type == context_only)."""
    disagg = data.get("disaggregated_params")
    return isinstance(disagg, dict) and disagg.get("request_type") == "context_only"


def _mock_trtllm_prefill_disaggregated_params(data: dict) -> dict:
    """Return mock disaggregated_params as a real TRT-LLM prefill pod would include in its response.

    The gateway reads this, changes request_type to generation_only, and forwards
    it (along with prompt_token_ids) to the decode pod.
    """
    disagg_request_id = data.get("disaggregated_params", {}).get("disagg_request_id", 0)
    return {
        "request_type": "context_only",  # gateway overrides this to generation_only for decode
        "disagg_request_id": disagg_request_id,
        "first_gen_tokens": [random.randint(100, 32000)],
        "encoded_opaque_state": base64.b64encode(bytes(random.randint(8, 32))).decode(),
    }


def _apply_pd_prefill_fields(response: dict, payload: dict, input_tokens: int) -> None:
    """Add engine-specific fields to a non-streaming completion response for PD prefill probes.

    vLLM (SHFS): prefill returns kv_transfer_params.
    TRT-LLM: prefill returns disaggregated_params and prompt_token_ids for the decode request.
    SGLang: the gateway issues prefill asynchronously and does not rely on this body, so we add nothing.
    """
    if _is_prefill_request(payload):
        response["kv_transfer_params"] = _mock_prefill_kv_transfer_params()
    elif _is_trtllm_prefill_request(payload):
        response["disaggregated_params"] = _mock_trtllm_prefill_disaggregated_params(payload)
        response["prompt_token_ids"] = list(range(input_tokens))


def _is_image_request(data: dict) -> bool:
    """Detect if a /v1/chat/completions request is for image gen/edit (vLLM-Omni)."""
    model = (data.get("model") or "").lower()
    if any(kw in model for kw in _IMAGE_MODEL_KEYWORDS):
        return True
    # Also detect by presence of diffusion params
    if data.get("height") or data.get("width") or data.get("num_inference_steps"):
        return True
    return False


def _has_input_images(messages: list) -> bool:
    """Check if any message contains image_url content (image edit request)."""
    for msg in messages:
        content = msg.get("content", "")
        if isinstance(content, list):
            for block in content:
                if block.get("type") == "image_url":
                    return True
    return False


def get_token_count(text):
    if text is None:
        return 0

    text = str(text)
    if not text:
        return 0

    if tokenizer is not None:
        try:
            encoded_input = tokenizer(text)
            return len(encoded_input["input_ids"])
        except Exception as e:
            logger.warning(f"Failed to use model tokenizer, fallback to tiktoken: {e}")

    if tiktoken_encoding is not None:
        try:
            return len(tiktoken_encoding.encode(text))
        except Exception as e:
            logger.warning(f"Failed to use tiktoken, fallback to heuristic: {e}")

    return max(1, len(text.split()))


def message_token_count(message):
    """Count a chat message's tokens; content is a string or a list of multimodal parts.

    /v1/chat/completions does not validate the message shape, so anything that is not an
    object counts as one token rather than failing the request.
    """
    if not isinstance(message, dict):
        return 1
    content = message.get("content", "")
    if isinstance(content, str):
        return get_token_count(content)
    if isinstance(content, list):
        return sum(
            get_token_count(part.get("text", ""))
            for part in content if isinstance(part, dict) and part.get("type") == "text"
        )
    return 1


models = [
    {
        "id": "meta-llama/Llama-2-7b-hf",
        "object": "model",
        "created": 1715644056,
        "owned_by": "vllm",
        "root": "meta-llama/Llama-2-7b-hf",
        "parent": None,
        "permission": [
            {
                "id": "modelperm-cb1adf4457b2417e8c7770aadcffe4cc",
                "object": "model_permission",
                "created": 1715644056,
                "allow_create_engine": False,
                "allow_sampling": True,
                "allow_logprobs": True,
                "allow_search_indices": False,
                "allow_view": True,
                "allow_fine_tuning": False,
                "organization": "*",
                "group": None,
                "is_blocking": False,
            }
        ],
    },
    {
        "id": "startup-default-lora",
        "object": "model",
        "created": 1715644056,
        "owned_by": "vllm",
        "root": "meta-llama/Llama-2-7b-hf",
        "parent": None,
        "permission": [
            {
                "id": "modelperm-6a01d79e4d0e452b94d52d2c2e8c8562",
                "object": "model_permission",
                "created": 1715644056,
                "allow_create_engine": False,
                "allow_sampling": True,
                "allow_logprobs": True,
                "allow_search_indices": False,
                "allow_view": True,
                "allow_fine_tuning": False,
                "organization": "*",
                "group": None,
                "is_blocking": False,
            }
        ],
    },
]


# The name this pod serves its model under, like vLLM's --served-model-name. The
# gateway's pod blacklist probe requires GET /v1/models to list the pod's
# model.aibrix.ai/name, so a fixture the probe sweep runs against passes that
# label here (through the downward API). Unset, the model list is unchanged.
SERVED_MODEL_NAME = os.getenv("SERVED_MODEL_NAME", "")
if SERVED_MODEL_NAME and all(model["id"] != SERVED_MODEL_NAME for model in models):
    models.insert(
        0,
        {
            "id": SERVED_MODEL_NAME,
            "object": "model",
            "created": 1715644056,
            "owned_by": "vllm",
            "root": SERVED_MODEL_NAME,
            "parent": None,
            "permission": [],
        },
    )


# Note: this is to supress /metrics logs, gateway sends request to pods to scrape
# the metrics and results in lots of meaningless requests that we do not want to log.
def disable_endpoint_logs():
    """Disable logs for requests to specific endpoints."""
    disabled_endpoints = ("/", "/health", "/ready", "/metrics")
    parent_log_request = serving.WSGIRequestHandler.log_request

    def log_request(self, *args, **kwargs):
        if not any(re.match(f"{de}$", self.path) for de in disabled_endpoints):
            parent_log_request(self, *args, **kwargs)

    serving.WSGIRequestHandler.log_request = log_request


app = Flask(__name__)
disable_endpoint_logs()

request_recorder = RequestRecorder()
sglang_handoff_store = (
    InMemorySGLangHandoffStore() if STANDALONE_MODE else None
)
_sglang_store_lock = threading.Lock()


def _mock_pd_config():
    contract = os.getenv("MOCK_PD_CONTRACT", "")
    role = os.getenv("MOCK_PD_ROLE", "")
    engine = os.getenv("LLM_ENGINE")
    if not engine:
        engine = (
            "vllm"
            if contract.startswith("vllm-")
            else "sglang"
            if contract == "sglang-http"
            else "trtllm"
            if contract == "trtllm-openai"
            else "vllm"
        )
    return contract, role, engine


def _get_sglang_handoff_store():
    global sglang_handoff_store
    if sglang_handoff_store is None:
        with _sglang_store_lock:
            if sglang_handoff_store is None:
                sglang_handoff_store = KubernetesSGLangHandoffStore(
                    client.CoreV1Api(), NAMESPACE
                )
    return sglang_handoff_store


def _mark_sglang_prefill_failure(request_id, payload, error):
    if not request_id or not isinstance(payload, dict):
        return False
    room = payload.get("bootstrap_room")
    if room is None:
        return False
    try:
        _get_sglang_handoff_store().mark_failure(request_id, room, error)
        return True
    except Exception:
        logger.warning("Unable to persist SGLang prefill failure", exc_info=True)
        return False


def _find_sglang_prefill_failure(request_id, payload):
    if not request_id or not isinstance(payload, dict):
        return None
    room = payload.get("bootstrap_room")
    if room is None:
        return None
    try:
        return _get_sglang_handoff_store().get_failure(request_id, room)
    except Exception:
        logger.warning("Unable to read SGLang prefill failure", exc_info=True)
        return None


def _json_response_body(response):
    if response.is_streamed:
        return None
    return response.get_json(silent=True)


def _stream_response_metadata(path, payload):
    return {
        "object": "chat.completion.chunk" if "chat" in path else "text_completion",
        "model": payload.get("model") if isinstance(payload, dict) else None,
        "stream": True,
    }


def _safe_merge_contract_response(response, contract_result, path, payload):
    """Merge only PD fields into a normal completion response.

    A contract result may contain a complete backend body as well as explicit
    patches. Request fields are never copied wholesale into the client-facing
    response, and ordinary OpenAI fields remain authoritative.
    """
    if response.status_code >= 400:
        return response

    if response.is_streamed:
        return response

    body = response.get_json(silent=True)
    if not isinstance(body, dict):
        return response

    contract_body = contract_result.get("body")
    if isinstance(contract_body, dict):
        for key in ("kv_transfer_params", "disagg_prefill_resp"):
            if key in contract_body:
                body[key] = contract_body[key]
        if "opaque" in contract_body:
            body["opaque"] = contract_body["opaque"]

    protected_response_keys = {"choices", "message", "finish_reason"}
    for key, value in contract_result.get("response_patch", {}).items():
        if key not in protected_response_keys:
            body[key] = value

    choices = body.get("choices")
    if isinstance(choices, list) and choices and isinstance(choices[0], dict):
        protected_choice_keys = {"message", "finish_reason"}
        for key, value in contract_result.get("choice_patch", {}).items():
            if key not in protected_choice_keys:
                choices[0][key] = value

    response.set_data(json.dumps(body, ensure_ascii=False).encode("utf-8"))
    response.content_type = "application/json"
    return response


def _completion_record_error(response_body):
    if isinstance(response_body, dict):
        error = response_body.get("error")
        if isinstance(error, dict):
            return error.get("message")
    return None


def _recorder_headers(headers):
    sensitive_headers = {
        "authorization",
        "cookie",
        "proxy-authorization",
        "x-api-key",
    }
    return {
        key: "<redacted>" if str(key).lower() in sensitive_headers else value
        for key, value in headers.items()
    }


def _finalize_completion_record(
    handle,
    response,
    *,
    path,
    payload,
    delay_ms,
    forced_outcome=None,
    forced_error=None,
):
    status_code = response.status_code
    response_body = (
        _stream_response_metadata(path, payload)
        if response.is_streamed
        else _json_response_body(response)
    )
    if forced_outcome is not None:
        outcome = forced_outcome
    elif 400 <= status_code < 500:
        outcome = "rejected"
    elif status_code >= 500:
        outcome = "failed"
    else:
        outcome = "success"
    error = forced_error or _completion_record_error(response_body)
    try:
        request_recorder.finish(
            handle,
            outcome=outcome,
            status_code=status_code,
            response=response_body,
            error=error,
            delay_ms=delay_ms,
        )
    except Exception:
        logger.warning(
            "Unable to finalize mock request recorder entry; preserving HTTP response",
            exc_info=True,
        )


def _recorded_completion(path):
    def decorator(func):
        def _start_record(raw_body, payload, contract, role, engine, request_id):
            handle = request_recorder.start(
                path=path,
                headers=_recorder_headers(request.headers),
                raw_body=raw_body,
                parsed_json=payload,
                pod=POD_NAME,
                engine=engine,
                role=role,
                request_id=request_id,
            )
            g._aibrix_completion_handle = handle
            g._aibrix_completion_payload = payload
            g._aibrix_completion_delay_ms = 0
            return handle

        def _after_auth(*args, **kwargs):
            raw_body = g._aibrix_completion_raw_body
            contract, role, engine = _mock_pd_config()
            request_id = request.headers.get("X-Request-ID")

            try:
                payload = request.json
            except Exception as exc:
                _start_record(raw_body, None, contract, role, engine, request_id)
                return make_response(
                    create_error_response(
                        "The server had an error while processing your request. Sorry about that!",
                        error_type="api_error",
                        status_code=400,
                    )
                )

            handle = _start_record(raw_body, payload, contract, role, engine, request_id)
            try:
                fault = parse_fault_headers(request.headers, role)
                g._aibrix_completion_delay_ms = fault.delay_ms
                g._aibrix_stream_stall_ms = fault.stream_stall_ms
                g._aibrix_first_token_stall_ms = fault.first_token_stall_ms
                if fault.validation_status_code != 200:
                    return make_response(
                        create_error_response(
                            fault.metadata["error"],
                            status_code=fault.validation_status_code,
                        )
                    )

                persistent_status = _persistent_fault_status("request_status")
                if persistent_status is not None:
                    return make_response(
                        create_error_response(
                            PERSISTENT_FAULT_ERROR,
                            error_type="api_error",
                            status_code=persistent_status,
                        )
                    )

                if fault.delay_ms:
                    time.sleep(fault.delay_ms / 1000.0)

                if fault.injected_status_code is not None:
                    message = (
                        f"mock failure injected for role {role}"
                        if role
                        else "mock failure injected for backend"
                    )
                    if contract == "sglang-http" and role == "prefill":
                        _mark_sglang_prefill_failure(
                            request_id,
                            payload,
                            f"prefill handoff failed: {message}",
                        )
                    return make_response(
                        create_error_response(
                            message,
                            error_type="api_error",
                            status_code=fault.injected_status_code,
                        )
                    )

                if contract == "sglang-http" and role == "decode":
                    prefill_failure = None
                    if request.headers.get("X-Aibrix-Mock-Fail") == "prefill":
                        room = payload.get("bootstrap_room") if isinstance(payload, dict) else None
                        if not request_id or room is None:
                            prefill_failure = "prefill handoff state unavailable"
                        else:
                            deadline = time.monotonic() + 5.0
                            while time.monotonic() < deadline:
                                prefill_failure = _find_sglang_prefill_failure(
                                    request_id, payload
                                )
                                if prefill_failure:
                                    break
                                time.sleep(0.25)
                            if not prefill_failure:
                                prefill_failure = "prefill handoff state unavailable"
                    if prefill_failure:
                        return make_response(
                            create_error_response(
                                prefill_failure,
                                error_type="api_error",
                                status_code=500,
                            )
                        )

                contract_result = None
                if contract:
                    request_result = validate_or_build(
                        contract,
                        role,
                        payload,
                        request_id=request_id,
                    )
                    if request_result["status_code"] != 200:
                        return make_response(
                            (
                                jsonify(request_result["body"]),
                                request_result["status_code"],
                            )
                        )
                    contract_result = request_result

                response = make_response(func(*args, **kwargs))
                if contract_result is not None:
                    if contract == "trtllm-openai" and role == "prefill":
                        response_body = _json_response_body(response)
                        usage = response_body.get("usage", {}) if isinstance(response_body, dict) else {}
                        contract_result = add_prompt_token_ids(
                            contract_result,
                            usage.get("prompt_tokens"),
                        )
                    response = _safe_merge_contract_response(
                        response,
                        contract_result,
                        path,
                        payload,
                    )
                return response
            except Exception as exc:
                logger.exception("Error in recorded completion endpoint")
                return make_response(
                    create_error_response(
                        "The server had an error while processing your request. Sorry about that!",
                        error_type="api_error",
                        status_code=500,
                    )
                )

        # Applying auth_required here keeps authentication in one place while
        # letting the outer recorder capture the request before auth runs.
        authenticated_handler = auth_required(_after_auth)

        @wraps(func)
        def wrapped(*args, **kwargs):
            raw_body = request.get_data(cache=True)
            g._aibrix_completion_raw_body = raw_body
            g._aibrix_completion_handle = None
            g._aibrix_completion_payload = None
            g._aibrix_completion_delay_ms = 0
            g._aibrix_stream_stall_ms = 0
            g._aibrix_first_token_stall_ms = 0
            contract, role, engine = _mock_pd_config()
            request_id = request.headers.get("X-Request-ID")

            try:
                response = make_response(authenticated_handler(*args, **kwargs))
            except Exception as exc:
                logger.exception("Error in recorded completion authentication")
                if g._aibrix_completion_handle is None:
                    _start_record(raw_body, None, contract, role, engine, request_id)
                response = make_response(
                    create_error_response(
                        "The server had an error while processing your request. Sorry about that!",
                        error_type="api_error",
                        status_code=500,
                    )
                )

            if g._aibrix_completion_handle is None:
                # auth_required returned its normal 401/403 response before
                # body parsing, fault handling, or contract validation.
                _start_record(raw_body, None, contract, role, engine, request_id)

            _finalize_completion_record(
                g._aibrix_completion_handle,
                response,
                path=path,
                payload=g._aibrix_completion_payload,
                delay_ms=g._aibrix_completion_delay_ms,
            )
            return response

        return wrapped

    return decorator


@app.route("/abort_request", methods=["POST"])
def abort_request():
    """Mock of the SGLang /abort_request endpoint.

    The gateway calls it on the decode pod when the prefill leg of a PD request
    failed, so that the decode leg stops waiting for a KV transfer that will
    never arrive. The abort is matched by "rid" alone - the engine carries no
    bootstrap room on this path - and the rid is recorded under its own entry so
    e2e tests can assert which request was aborted.
    """
    raw_body = request.get_data(cache=True)
    payload = request.get_json(silent=True)
    rid = payload.get("rid") if isinstance(payload, dict) else None
    _, role, engine = _mock_pd_config()

    handle = request_recorder.start(
        path="/abort_request",
        headers=_recorder_headers(request.headers),
        raw_body=raw_body,
        parsed_json=payload,
        pod=POD_NAME,
        engine=engine,
        role=role,
        request_id=rid,
    )

    if not rid:
        # An empty rid would prefix-match every live request on a real engine.
        request_recorder.finish(
            handle, outcome="rejected", status_code=400, error="rid is required"
        )
        return make_response(
            create_error_response("'rid' is required", param="rid", status_code=400)
        )

    response = {"status": "ok", "rid": rid}
    request_recorder.finish(
        handle, outcome="success", status_code=200, response=response
    )
    return jsonify(response), 200


@app.route("/debug/requests", methods=["GET"])
def debug_requests():
    return jsonify(request_recorder.query(request_id=request.args.get("request_id")))


@app.route("/debug/fault", methods=["GET", "POST", "DELETE"])
def debug_fault():
    """Read, set or clear the pod's persistent fault.

    POST {"health_status": 503, "request_status": 503} makes GET /health and
    every completion request answer with those statuses until cleared. Each
    field is optional and may be null to clear it alone; a status must be an
    integer from 400 to 599. DELETE clears both.
    """
    if request.method == "DELETE":
        with _persistent_fault_lock:
            for field in PERSISTENT_FAULT_FIELDS:
                _persistent_fault[field] = None
            state = dict(_persistent_fault)
        return jsonify(state), 200

    if request.method == "POST":
        data = request.get_json(silent=True)
        if not isinstance(data, dict) or not data:
            return {"status": "error", "message": "No data provided"}, 400
        unknown = sorted(set(data) - set(PERSISTENT_FAULT_FIELDS))
        if unknown:
            return {"status": "error", "message": f"unknown fields: {', '.join(unknown)}"}, 400
        for field, value in data.items():
            if value is None:
                continue
            if isinstance(value, bool) or not isinstance(value, int) or not 400 <= value <= 599:
                return {
                    "status": "error",
                    "message": f"'{field}' must be an integer status from 400 to 599, or null",
                }, 400
        with _persistent_fault_lock:
            _persistent_fault.update(data)

    with _persistent_fault_lock:
        state = dict(_persistent_fault)
    return jsonify(state), 200


# =============================================================================
# ELASTIC EP ENDPOINTS
# =============================================================================


@app.before_request
def block_requests_while_elastic_ep_scaling():
    # Mirror the vLLM elastic EP middleware: while a scaling commit is in
    # flight every HTTP request is answered with a 503. The /debug surface
    # stays reachable so the simulated state can always be inspected and
    # cleared.
    if request.path.startswith("/debug/"):
        return None
    if _elastic_ep_scaling_active():
        return jsonify({"error": ELASTIC_EP_SCALING_ERROR}), 503
    return None


@app.route("/is_scaling_elastic_ep", methods=["POST"])
def is_scaling_elastic_ep():
    # While idle the engine reports the boolean field the PodAutoscaler probe
    # reads. A scaling window answers 503 before this handler runs.
    return jsonify({"is_scaling_elastic_ep": False})


@app.route("/debug/elastic_ep", methods=["GET", "POST"])
def debug_elastic_ep():
    global _elastic_ep_scaling_deadline

    if request.method == "GET":
        return jsonify({"is_scaling_elastic_ep": _elastic_ep_scaling_active()})

    data = request.get_json(silent=True)
    if not isinstance(data, dict) or not data:
        return {"status": "error", "message": "No data provided"}, 400

    scaling = data.get("scaling")
    if not isinstance(scaling, bool):
        return {"status": "error", "message": "'scaling' must be a boolean"}, 400

    deadline = None
    if scaling:
        duration = data.get("duration_seconds")
        if duration is None:
            # Hold the window until it is cleared explicitly.
            deadline = float("inf")
        elif (
            isinstance(duration, bool)
            or not isinstance(duration, (int, float))
            or duration <= 0
        ):
            return (
                {
                    "status": "error",
                    "message": "'duration_seconds' must be a positive number",
                },
                400,
            )
        else:
            try:
                seconds = float(duration)
            except OverflowError:
                seconds = float("inf")
            if not math.isfinite(seconds):
                return (
                    {
                        "status": "error",
                        "message": "'duration_seconds' must be a finite positive number",
                    },
                    400,
                )
            deadline = time.monotonic() + seconds

    with _elastic_ep_lock:
        _elastic_ep_scaling_deadline = deadline
    return {"status": "success", "is_scaling_elastic_ep": scaling}, 200


# =============================================================================
# HEALTH & UTILITY ENDPOINTS
# =============================================================================

@app.route("/health", methods=["GET"])
def health():
    status = _persistent_fault_status("health_status")
    if status is not None:
        return {"status": "error", "message": PERSISTENT_FAULT_ERROR}, status
    return {"status": "ok"}, 200


@app.route("/ready", methods=["GET"])
def ready():
    return {"status": "ready"}, 200


@app.route("/v1/models", methods=["GET"])
@auth_required
def get_models():
    return jsonify({"object": "list", "data": models})


# =============================================================================
# VLLM-SPECIFIC ENDPOINTS
# =============================================================================

@app.route("/v1/load_lora_adapter", methods=["POST"])
@auth_required
def load_lora_adapter():
    """
    Load a LoRA adapter. Matches vLLM error handling behavior.
    """
    data = request.json or {}
    lora_name = data.get("lora_name")
    lora_path = data.get("lora_path")

    # Validate required fields
    if not lora_name or not lora_path:
        return create_vllm_error(
            "Both 'lora_name' and 'lora_path' must be provided.",
            "InvalidUserInput",
            400,
        )

    # Check if adapter already loaded
    if any(model["id"] == lora_name for model in models):
        return create_vllm_error(
            f"The lora adapter '{lora_name}' has already been loaded.",
            "InvalidUserInput",
            400,
        )

    # Simulate path not found for paths containing "nonexistent" or "/invalid/"
    if "nonexistent" in lora_path.lower() or "/invalid/" in lora_path.lower():
        return create_vllm_error(
            f"Loading lora {lora_name} failed: No adapter found for {lora_path}",
            "NotFoundError",
            404,
        )

    new_model = {
        "id": lora_name,
        "created": int(time.time()),
        "object": "model",
        "owned_by": "vllm",
        "parent": None,
        "root": lora_path,
    }

    models.append(new_model)
    return jsonify({"status": "success", "message": "Model loaded successfully"}), 200


@app.route("/v1/unload_lora_adapter", methods=["POST"])
@auth_required
def unload_lora_adapter():
    """
    Unload a LoRA adapter. Matches vLLM error handling behavior.
    """
    global models
    data = request.json or {}
    lora_name = data.get("lora_name")

    # Validate required field
    if not lora_name:
        return create_vllm_error(
            "'lora_name' must be provided.",
            "InvalidUserInput",
            400,
        )

    # Check if adapter exists
    if not any(model["id"] == lora_name for model in models):
        return create_vllm_error(
            f"The lora adapter '{lora_name}' cannot be found.",
            "NotFoundError",
            400,
        )

    models = [model for model in models if model["id"] != lora_name]
    return jsonify({"status": "success", "message": "Model unloaded successfully"}), 200


# =============================================================================
# OPENAI-COMPATIBLE ENDPOINTS
# =============================================================================

@app.route("/v1/completions", methods=["POST"])
@_recorded_completion("/v1/completions")
def completion():
    try:
        prompt = request.json.get("prompt")
        model = request.json.get("model")
        max_tokens = request.json.get("max_tokens")
        stream = request.json.get("stream", False)
        if not prompt or not model:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "'prompt' and 'model' are required parameters",
                            "type": "invalid_request_error",
                            "param": "prompt" if not prompt else "model",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        arrived_at = datetime.now().timestamp()
        input_tokens = get_token_count(prompt)
        output_tokens = max_tokens if max_tokens else randint(10, 500)
        arrived_next = request.json.get("next_in")
        if not arrived_next:
            arrived_next = 0.0
        else:
            arrived_next += arrived_at

        start = datetime.now().timestamp()
        latency = 0.0
        if simulator is not None:
            latency = simulator.execute(
                VidurRequest(
                    arrived_at, input_tokens, output_tokens, arrived_next=arrived_next
                )
            )

        latency_sample = _sleep_for_mock_latency(
            start, latency, input_tokens, output_tokens
        )

        simulated_text = simulated_message(model)

        if stream:

            def generate():
                completion_id = "cmpl-" + "".join(
                    random.choices(
                        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
                        k=20,
                    )
                )
                full_text = simulated_text
                words = full_text.split()
                for i, word in enumerate(words):
                    chunk = {
                        "id": completion_id,
                        "object": "text_completion",
                        "created": int(arrived_at),
                        "model": model,
                        "system_fingerprint": "fp_44709d6fcb",
                        "choices": [
                            {
                                "text": word + (" " if i < len(words) - 1 else ""),
                                "index": 0,
                                "logprobs": None,
                                "finish_reason": None,
                            }
                        ],
                    }
                    yield f"data: {json.dumps(chunk)}\n\n"
                    time.sleep(0.05)

                final_chunk = {
                    "id": completion_id,
                    "object": "text_completion",
                    "created": int(arrived_at),
                    "model": model,
                    "system_fingerprint": "fp_44709d6fcb",
                    "choices": [
                        {
                            "text": "",
                            "index": 0,
                            "logprobs": None,
                            "finish_reason": "length",
                        }
                    ],
                    "usage": {
                        "prompt_tokens": input_tokens,
                        "completion_tokens": output_tokens,
                        "total_tokens": input_tokens + output_tokens,
                    },
                }
                yield f"data: {json.dumps(final_chunk)}\n\n"
                time.sleep(0.01)  # Small delay to ensure data is flushed
                yield "data: [DONE]\n\n"

            response = Response(generate(), mimetype="text/event-stream")
            response.headers['Cache-Control'] = 'no-cache'
            response.headers['X-Accel-Buffering'] = 'no'
            _log_mock_exchange(
                "/v1/completions",
                request.json,
                {
                    "object": "text_completion",
                    "model": model,
                    "stream": True,
                    "content_preview": simulated_text,
                    "metrics": _capacity_metrics(latency_sample),
                    "usage": {
                        "prompt_tokens": input_tokens,
                        "completion_tokens": output_tokens,
                        "total_tokens": input_tokens + output_tokens,
                    },
                },
            )
            return response
        else:
            response = {
                "id": "cmpl-uqkvlQyYK7bGYrRHQ0eXlWi7",
                "object": "text_completion",
                "created": int(arrived_at),
                "model": model,
                "system_fingerprint": "fp_44709d6fcb",
                "choices": [
                    {
                        "text": simulated_text,
                        "index": 0,
                        "logprobs": None,
                        "finish_reason": "length",
                    }
                ],
                "usage": {
                    "prompt_tokens": input_tokens,
                    "completion_tokens": output_tokens,
                    "total_tokens": input_tokens + output_tokens,
                },
            }
            metrics = _capacity_metrics(latency_sample)
            if metrics is not None:
                response["metrics"] = metrics

            if os.getenv("MOCK_PD_CONTRACT") != "trtllm-openai":
                _apply_pd_prefill_fields(response, request.json, input_tokens)

            _log_mock_exchange("/v1/completions", request.json, response)
            return jsonify(response), 200
    except Exception as e:
        err = {
            "error": {
                "message": f"The server had an error while processing your request. Sorry about that!",
                "type": "api_error",
                "param": None,
                "code": None,
            }
        }
        return jsonify(err), 500


@app.route("/v1/chat/completions", methods=["POST"])
@_recorded_completion("/v1/chat/completions")
def chat_completions():
    try:
        messages = request.json.get("messages")
        model = request.json.get("model")
        max_tokens = request.json.get("max_tokens")
        stream = request.json.get("stream", False)
        stream_options = request.json.get("stream_options", {})
        include_usage = stream_options.get("include_usage", False) if stream else False
        if not messages or not model:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "'messages' and 'model' are required parameters",
                            "type": "invalid_request_error",
                            "param": "messages" if not messages else "model",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        arrived_at = datetime.now().timestamp()
        modalities = request.json.get("modalities", ["text"])

        input_tokens = sum(message_token_count(m) for m in messages)
        output_tokens = max_tokens if max_tokens else randint(10, 500)
        arrived_next = request.json.get("next_in")
        if not arrived_next:
            arrived_next = 0.0
        else:
            arrived_next += arrived_at

        start = datetime.now().timestamp()
        latency = 0.0
        if simulator is not None:
            latency = simulator.execute(
                VidurRequest(
                    arrived_at, input_tokens, output_tokens, arrived_next=arrived_next
                )
            )

        latency_sample = _sleep_for_mock_latency(
            start, latency, input_tokens, output_tokens
        )

        simulated_text = simulated_message(model, prefix="\n\n")

        if stream:
            # Read in the request context; the generator runs after it is gone.
            stream_stall_ms = g.get("_aibrix_stream_stall_ms", 0)
            first_token_stall_ms = g.get("_aibrix_first_token_stall_ms", 0)

            def generate():
                completion_id = "chatcmpl-" + "".join(
                    random.choices(
                        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
                        k=20,
                    )
                )

                # x-aibrix-mock-first-token-stall-ms: the response headers go
                # out, then the pod goes silent before its first chunk. The
                # empty yield is what makes the server flush the headers.
                if first_token_stall_ms:
                    yield ""
                    time.sleep(first_token_stall_ms / 1000.0)

                # First chunk with role
                role_chunk = {
                    "id": completion_id,
                    "object": "chat.completion.chunk",
                    "created": int(arrived_at),
                    "model": model,
                    "system_fingerprint": "fp_44709d6fcb",
                    "choices": [
                        {
                            "index": 0,
                            "delta": {"role": "assistant"},
                            "logprobs": None,
                            "finish_reason": None,
                        }
                    ],
                }
                yield f"data: {json.dumps(role_chunk)}\n\n"

                # x-aibrix-mock-stream-stall-ms: the response has started, then
                # the pod goes silent.
                if stream_stall_ms:
                    time.sleep(stream_stall_ms / 1000.0)

                # Content chunks
                full_text = simulated_text
                words = full_text.split()
                for i, word in enumerate(words):
                    chunk = {
                        "id": completion_id,
                        "object": "chat.completion.chunk",
                        "created": int(arrived_at),
                        "model": model,
                        "system_fingerprint": "fp_44709d6fcb",
                        "choices": [
                            {
                                "index": 0,
                                "delta": {
                                    "content": word
                                    + (" " if i < len(words) - 1 else "")
                                },
                                "logprobs": None,
                                "finish_reason": None,
                            }
                        ],
                    }
                    yield f"data: {json.dumps(chunk)}\n\n"
                    time.sleep(0.05)

                # Final chunk with finish_reason
                final_chunk = {
                    "id": completion_id,
                    "object": "chat.completion.chunk",
                    "created": int(arrived_at),
                    "model": model,
                    "system_fingerprint": "fp_44709d6fcb",
                    "choices": [
                        {
                            "index": 0,
                            "delta": {},
                            "logprobs": None,
                            "finish_reason": "stop",
                        }
                    ],
                }
                yield f"data: {json.dumps(final_chunk)}\n\n"

                # Usage chunk (optional, included when stream_options.include_usage is true)
                if include_usage:
                    usage_chunk = {
                        "id": completion_id,
                        "object": "chat.completion.chunk",
                        "created": int(arrived_at),
                        "model": model,
                        "system_fingerprint": "fp_44709d6fcb",
                        "choices": [],
                        "usage": {
                            "prompt_tokens": input_tokens,
                            "completion_tokens": output_tokens,
                            "total_tokens": input_tokens + output_tokens,
                        },
                    }
                    yield f"data: {json.dumps(usage_chunk)}\n\n"

                # Stream termination
                time.sleep(0.01)  # Small delay to ensure data is flushed
                yield "data: [DONE]\n\n"

            response = Response(generate(), mimetype="text/event-stream")
            response.headers['Cache-Control'] = 'no-cache'
            response.headers['X-Accel-Buffering'] = 'no'
            _log_mock_exchange(
                "/v1/chat/completions",
                request.json,
                {
                    "object": "chat.completion.chunk",
                    "model": model,
                    "stream": True,
                    "content_preview": simulated_text,
                    "metrics": _capacity_metrics(latency_sample),
                    "usage": {
                        "prompt_tokens": input_tokens,
                        "completion_tokens": output_tokens,
                        "total_tokens": input_tokens + output_tokens,
                    },
                },
            )
            return response
        else:
            # --- vLLM-Omni: image gen/edit via /v1/chat/completions ---
            if _is_image_request(request.json):
                time.sleep(0.2)  # simulate diffusion time
                is_edit = _has_input_images(messages)
                response = {
                    "id": "chatcmpl-img-" + "".join(
                        random.choices("abcdefghijklmnopqrstuvwxyz0123456789", k=8)
                    ),
                    "object": "chat.completion",
                    "created": int(arrived_at),
                    "model": model,
                    "choices": [{
                        "index": 0,
                        "message": {
                            "role": "assistant",
                            "content": [{
                                "type": "image_url",
                                "image_url": {
                                    "url": f"data:image/png;base64,{MOCK_PNG_B64}"
                                },
                            }],
                        },
                        "finish_reason": "stop",
                    }],
                    "usage": {
                        "prompt_tokens": input_tokens,
                        "completion_tokens": 0,
                        "total_tokens": input_tokens,
                    },
                }
                _log_mock_exchange("/v1/chat/completions", request.json, response)
                return jsonify(response), 200

            # --- Standard text response (with optional audio) ---
            text_content = simulated_text
            message_body = {
                "role": "assistant",
                "content": text_content,
            }
            # vLLM-Omni: include mock audio when modalities has "audio"
            if "audio" in modalities:
                # 16 bytes of mock WAV data
                mock_wav = base64.b64encode(bytes(16)).decode()
                message_body["audio"] = {
                    "data": mock_wav,
                    "format": "wav",
                }

            response = {
                "id": "chatcmpl-abc123",
                "object": "chat.completion",
                "created": int(arrived_at),
                "model": model,
                "usage": {
                    "prompt_tokens": input_tokens,
                    "completion_tokens": output_tokens,
                    "total_tokens": input_tokens + output_tokens,
                },
                "choices": [
                    {
                        "message": message_body,
                        "logprobs": None,
                        "finish_reason": "stop",
                        "index": 0,
                    }
                ],
            }
            metrics = _capacity_metrics(latency_sample)
            if metrics is not None:
                response["metrics"] = metrics

            if os.getenv("MOCK_PD_CONTRACT") != "trtllm-openai":
                _apply_pd_prefill_fields(response, request.json, input_tokens)

            _log_mock_exchange("/v1/chat/completions", request.json, response)
            return jsonify(response), 200
    except Exception as e:
        err = {
            "error": {
                "message": f"The server had an error while processing your request. Sorry about that!",
                "type": "api_error",
                "param": None,
                "code": None,
            }
        }
        return jsonify(err), 500


@app.route("/v1/chat/completions/batch", methods=["POST"])
@auth_required
def chat_completions_batch():
    """
    Simulates vLLM-Omni's batch chat endpoint: "messages" is a list of conversations and the
    reply is one non-streaming chat completion with a choice per conversation and the usage
    summed over all of them. Like the engine it refuses streaming ("stream": true), n > 1
    and beam search; "stream" must be false or omitted.
    """
    try:
        payload = request.get_json(silent=True)
        if not isinstance(payload, dict):
            return create_error_response("chat batch request body must be valid JSON")

        model = payload.get("model")
        if not model:
            return create_error_response("'model' is a required parameter", param="model")

        conversations = payload.get("messages")
        if not isinstance(conversations, list) or not conversations:
            return create_error_response(
                "'messages' is a required parameter and cannot be empty", param="messages"
            )
        for index, conversation in enumerate(conversations):
            if (
                not isinstance(conversation, list)
                or not conversation
                or not all(isinstance(message, dict) for message in conversation)
            ):
                return create_error_response(
                    f"'messages.{index}' must be a non-empty array of messages",
                    param=f"messages.{index}",
                )

        if payload.get("stream"):
            return create_error_response(
                "Batch chat completions do not support streaming. Please set `stream` to False.",
                param="stream",
            )
        if payload.get("n", 1) != 1:
            return create_error_response(
                "Batch chat completions do not support `n > 1`. Please set `n` to 1.",
                param="n",
            )
        if payload.get("use_beam_search"):
            return create_error_response(
                "Batch chat completions do not support beam search. "
                "Please set `use_beam_search` to False.",
                param="use_beam_search",
            )

        started_at = datetime.now().timestamp()
        max_tokens = payload.get("max_tokens")
        choices = []
        input_tokens = 0
        output_tokens = 0
        longest_input_tokens = 0
        longest_output_tokens = 0
        for index, conversation in enumerate(conversations):
            conversation_input_tokens = sum(message_token_count(m) for m in conversation)
            conversation_output_tokens = max_tokens if max_tokens else randint(10, 500)
            input_tokens += conversation_input_tokens
            output_tokens += conversation_output_tokens
            longest_input_tokens = max(longest_input_tokens, conversation_input_tokens)
            longest_output_tokens = max(longest_output_tokens, conversation_output_tokens)
            choices.append({
                "index": index,
                "message": {"role": "assistant", "content": simulated_message(model)},
                "logprobs": None,
                "finish_reason": "stop",
            })

        # Conversations run concurrently in the engine, so the slowest one sets the latency.
        _sleep_for_mock_latency(started_at, 0.0, longest_input_tokens, longest_output_tokens)

        response = {
            "id": "chatcmpl-batch-" + str(uuid.uuid4()),
            "object": "chat.completion",
            "created": int(datetime.now().timestamp()),
            "model": model,
            "choices": choices,
            "usage": {
                "prompt_tokens": input_tokens,
                "completion_tokens": output_tokens,
                "total_tokens": input_tokens + output_tokens,
            },
        }
        _log_mock_exchange("/v1/chat/completions/batch", payload, response)
        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in chat completions batch endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/v1/audio/speech", methods=["POST"])
@auth_required
def audio_speech():
    """
    Simulates the OpenAI text-to-speech endpoint.
    Returns mock audio data.
    """
    try:
        model = request.json.get("model", "tts-1")
        input_text = request.json.get("input")
        voice = request.json.get("voice", "alloy")
        response_format = request.json.get("response_format", "mp3")
        speed = request.json.get("speed", 1.0)
        # vLLM-Omni TTS params (accepted but not validated strictly)
        language = request.json.get("language", "Auto")
        instructions = request.json.get("instructions", "")
        task_type = request.json.get("task_type", "CustomVoice")
        ref_audio = request.json.get("ref_audio")
        ref_text = request.json.get("ref_text")

        if not input_text:
            return create_error_response("'input' is a required parameter", param="input")

        # Validate voice — accept OpenAI voices, vLLM-Omni voices, and the voices uploaded to this pod
        openai_voices = ["alloy", "echo", "fable", "onyx", "nova", "shimmer"]
        with _mock_uploaded_voices_lock:
            uploaded_voices = list(_mock_uploaded_voices)
        valid_voices = openai_voices + _MOCK_BUILTIN_VOICES + uploaded_voices
        if voice not in valid_voices:
            return create_error_response(
                f"Invalid voice '{voice}'. Must be one of: {', '.join(valid_voices)}",
                param="voice"
            )

        # Validate response format against the table that also supplies its content type
        if not is_supported_speech_format(response_format):
            return create_error_response(
                f"Invalid response_format '{response_format}'. Must be one of: {', '.join(SPEECH_CONTENT_TYPES)}",
                param="response_format"
            )

        # Simulate processing time based on text length
        time.sleep(0.1 + len(input_text) * 0.001)

        return Response(
            build_mock_speech_audio(response_format),
            mimetype=SPEECH_CONTENT_TYPES.get(response_format, "audio/mpeg"),
            headers={
                "Content-Disposition": f"attachment; filename=speech.{response_format}"
            }
        )

    except Exception as e:
        logger.error(f"Error in audio speech endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


SPEECH_CONTENT_TYPES = {
    "mp3": "audio/mpeg",
    "opus": "audio/opus",
    "aac": "audio/aac",
    "flac": "audio/flac",
    "wav": "audio/wav",
    "pcm": "audio/pcm",
}


def is_supported_speech_format(response_format):
    """True for a response_format the mock can serve.

    A JSON list or object is unhashable and would raise on a dict membership test, so only a
    string is ever looked up. Handlers that pass this check can index SPEECH_CONTENT_TYPES.
    """
    return isinstance(response_format, str) and response_format in SPEECH_CONTENT_TYPES


def build_mock_speech_audio(response_format):
    """Return placeholder audio bytes for a /v1/audio/speech response format."""
    if response_format == "wav":
        # Minimal WAV header (44 bytes) with 0 data
        return (
            b"RIFF" + struct.pack("<I", 36) + b"WAVE"
            + b"fmt " + struct.pack("<IHHIIHH", 16, 1, 1, 24000, 48000, 2, 16)
            + b"data" + struct.pack("<I", 0)
        )
    # Minimal MP3 frame header for other formats
    return bytes([
        0xFF, 0xFB, 0x90, 0x00,
        0x00, 0x00, 0x00, 0x00,
        0x00, 0x00, 0x00, 0x00,
        0x00, 0x00, 0x00, 0x00,
    ])


def speech_batch_item_error(index, message, param):
    """Build a failed entry for the /v1/audio/speech/batch results list."""
    return {
        "index": index,
        "status": "error",
        "error": {
            "message": message,
            "type": "invalid_request_error",
            "param": param,
        },
    }


@app.route("/v1/audio/speech/batch", methods=["POST"])
@auth_required
def audio_speech_batch():
    """
    Simulates SGLang-Omni's batch text-to-speech endpoint.
    A bad envelope fails the request with 400. A bad item becomes an error entry inside an
    otherwise successful (HTTP 200) response, so the other items still return audio.
    Top-level fields are shared defaults that each item may override.
    """
    try:
        payload = request.get_json(silent=True)
        if not isinstance(payload, dict):
            return create_error_response("speech batch request body must be valid JSON")

        items = payload.get("items")
        if not isinstance(items, list) or not items:
            return create_error_response(
                "'items' is a required parameter and cannot be empty", param="items"
            )
        for index, item in enumerate(items):
            if not isinstance(item, dict):
                return create_error_response(
                    f"'items.{index}' must be a JSON object", param=f"items.{index}"
                )

        longest_input = max(
            (len(item["input"]) for item in items if isinstance(item.get("input"), str)),
            default=0,
        )
        # Items run concurrently in the engine, so the slowest one sets the latency.
        time.sleep(0.1 + longest_input * 0.001)

        defaults = {key: value for key, value in payload.items() if key != "items"}
        results = []
        for index, item in enumerate(items):
            merged = {**defaults, **item}
            response_format = merged.get("response_format", "wav")
            input_text = merged.get("input")
            # Only an item-level stream is refused, as in the engine; a top-level one is dropped.
            if item.get("stream"):
                results.append(speech_batch_item_error(
                    index, "stream is not supported for batch speech requests",
                    f"items.{index}.stream"))
            elif not isinstance(input_text, str) or not input_text.strip():
                results.append(speech_batch_item_error(
                    index, "'input' is a required parameter and cannot be empty",
                    f"items.{index}.input"))
            elif not is_supported_speech_format(response_format):
                results.append(speech_batch_item_error(
                    index,
                    f"Invalid response_format '{response_format}'. "
                    f"Must be one of: {', '.join(SPEECH_CONTENT_TYPES)}",
                    f"items.{index}.response_format"))
            else:
                results.append({
                    "index": index,
                    "status": "success",
                    "audio_data": base64.b64encode(
                        build_mock_speech_audio(response_format)).decode("ascii"),
                    "format": response_format,
                    "media_type": SPEECH_CONTENT_TYPES.get(response_format, "audio/mpeg"),
                    "finish_reason": "stop",
                })

        succeeded = sum(1 for result in results if result["status"] == "success")
        return jsonify({
            "id": "speech-batch-" + str(uuid.uuid4()),
            "results": results,
            "total": len(results),
            "succeeded": succeeded,
            "failed": len(results) - succeeded,
        })

    except Exception as e:
        logger.error(f"Error in audio speech batch endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/v1/audio/voices", methods=["GET"])
@auth_required
def audio_voices():
    """
    Returns the built-in TTS voices and the voices uploaded to this pod (vLLM-Omni compatible).
    """
    with _mock_uploaded_voices_lock:
        uploaded = list(_mock_uploaded_voices.values())
    return jsonify({
        "voices": list(_MOCK_BUILTIN_VOICES),
        "uploaded_voices": uploaded,
    })


@app.route("/v1/audio/voices", methods=["POST"])
@auth_required
def audio_voices_upload():
    """
    Registers a voice sample (vLLM-Omni compatible). Takes multipart/form-data with an
    `audio_sample` file, a `consent` id and a `name`, and optionally `ref_text` and
    `speaker_description`. Uploading an existing name replaces it.
    """
    audio_sample = request.files.get("audio_sample")
    name = (request.form.get("name") or "").strip()
    consent = (request.form.get("consent") or "").strip()

    for param, value in (("audio_sample", audio_sample), ("consent", consent), ("name", name)):
        if not value:
            return create_error_response(f"'{param}' is a required parameter", param=param)
    if name in _MOCK_BUILTIN_VOICES:
        return create_error_response(
            f"Voice name '{name}' conflicts with a built-in voice", param="name"
        )

    voice = {
        "name": name,
        "consent": consent,
        "created_at": int(time.time()),
        "mime_type": audio_sample.mimetype,
        "file_size": len(audio_sample.read()),
    }
    for optional in ("ref_text", "speaker_description"):
        if request.form.get(optional):
            voice[optional] = request.form[optional]

    with _mock_uploaded_voices_lock:
        _mock_uploaded_voices[name] = voice
    return jsonify({"success": True, "voice": voice}), 200


@app.route("/v1/audio/voices/<name>", methods=["DELETE"])
@auth_required
def audio_voices_delete(name):
    """
    Removes a voice uploaded to this pod (vLLM-Omni compatible). Built-in voices cannot be deleted.
    """
    with _mock_uploaded_voices_lock:
        removed = _mock_uploaded_voices.pop(name, None)
    if removed is None:
        return jsonify({"success": False, "error": f"Voice '{name}' not found"}), 404
    return jsonify({"success": True, "message": f"Voice '{name}' deleted successfully"}), 200


@app.route("/v1/audio/transcriptions", methods=["POST"])
@auth_required
def audio_transcriptions():
    """
    Simulates the OpenAI audio transcription endpoint.
    Accepts multipart/form-data with audio file and returns a mock transcription.
    """
    try:
        # Get form data
        model = request.form.get("model")
        language = request.form.get("language", "en")
        response_format = request.form.get("response_format", "json")
        stream = request.form.get("stream", "false").lower() in ("true", "1")

        # Get the uploaded file (optional for mock)
        audio_file = request.files.get("file")

        if not model:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "'model' is a required parameter",
                            "type": "invalid_request_error",
                            "param": "model",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        # Simulate processing time
        time.sleep(0.1)

        # Mock transcription text
        mock_text = f"This is a simulated transcription from {model}. The audio file was processed successfully."

        if stream:
            def generate():
                completion_id = "transcript-" + "".join(
                    random.choices(
                        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
                        k=20,
                    )
                )
                words = mock_text.split()
                for i, word in enumerate(words):
                    chunk = {
                        "id": completion_id,
                        "object": "audio.transcription.chunk",
                        "text": word + (" " if i < len(words) - 1 else ""),
                    }
                    yield f"data: {json.dumps(chunk)}\n\n"
                    time.sleep(0.05)

                # Final chunk
                final_chunk = {
                    "id": completion_id,
                    "object": "audio.transcription",
                    "text": mock_text,
                }
                yield f"data: {json.dumps(final_chunk)}\n\n"
                yield "data: [DONE]\n\n"

            response = Response(generate(), mimetype="text/event-stream")
            response.headers['Cache-Control'] = 'no-cache'
            response.headers['X-Accel-Buffering'] = 'no'
            return response
        else:
            if response_format == "verbose_json":
                response = {
                    "task": "transcribe",
                    "language": language,
                    "duration": 5.5,
                    "text": mock_text,
                    "words": [
                        {"word": word, "start": i * 0.5, "end": (i + 1) * 0.5}
                        for i, word in enumerate(mock_text.split())
                    ],
                    "segments": [
                        {
                            "id": 0,
                            "seek": 0,
                            "start": 0.0,
                            "end": 5.5,
                            "text": mock_text,
                            "tokens": list(range(100)),
                            "temperature": 0.0,
                            "avg_logprob": -0.25,
                            "compression_ratio": 1.5,
                            "no_speech_prob": 0.01,
                        }
                    ],
                }
            elif response_format in ("text", "srt", "vtt"):
                return Response(mock_text, mimetype="text/plain")
            else:  # json (default)
                response = {"text": mock_text}

            return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in audio transcriptions endpoint: {e}")
        err = {
            "error": {
                "message": "The server had an error while processing your request. Sorry about that!",
                "type": "api_error",
                "param": None,
                "code": None,
            }
        }
        return jsonify(err), 500


@app.route("/v1/audio/translations", methods=["POST"])
@auth_required
def audio_translations():
    """
    Simulates the OpenAI audio translation endpoint.
    Accepts multipart/form-data with audio file and returns a mock translation to English.
    """
    try:
        # Get form data
        model = request.form.get("model")
        response_format = request.form.get("response_format", "json")
        stream = request.form.get("stream", "false").lower() in ("true", "1")

        # Get the uploaded file (optional for mock)
        audio_file = request.files.get("file")

        if not model:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "'model' is a required parameter",
                            "type": "invalid_request_error",
                            "param": "model",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        # Simulate processing time
        time.sleep(0.1)

        # Mock translation text (always to English)
        mock_text = f"This is a simulated English translation from {model}. The audio was translated successfully."

        if stream:
            def generate():
                completion_id = "translation-" + "".join(
                    random.choices(
                        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
                        k=20,
                    )
                )
                words = mock_text.split()
                for i, word in enumerate(words):
                    chunk = {
                        "id": completion_id,
                        "object": "audio.translation.chunk",
                        "text": word + (" " if i < len(words) - 1 else ""),
                    }
                    yield f"data: {json.dumps(chunk)}\n\n"
                    time.sleep(0.05)

                # Final chunk
                final_chunk = {
                    "id": completion_id,
                    "object": "audio.translation",
                    "text": mock_text,
                }
                yield f"data: {json.dumps(final_chunk)}\n\n"
                yield "data: [DONE]\n\n"

            response = Response(generate(), mimetype="text/event-stream")
            response.headers['Cache-Control'] = 'no-cache'
            response.headers['X-Accel-Buffering'] = 'no'
            return response
        else:
            if response_format == "verbose_json":
                response = {
                    "task": "translate",
                    "language": "en",
                    "duration": 5.5,
                    "text": mock_text,
                    "segments": [
                        {
                            "id": 0,
                            "seek": 0,
                            "start": 0.0,
                            "end": 5.5,
                            "text": mock_text,
                            "tokens": list(range(100)),
                            "temperature": 0.0,
                            "avg_logprob": -0.25,
                            "compression_ratio": 1.5,
                            "no_speech_prob": 0.01,
                        }
                    ],
                }
            elif response_format in ("text", "srt", "vtt"):
                return Response(mock_text, mimetype="text/plain")
            else:  # json (default)
                response = {"text": mock_text}

            return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in audio translations endpoint: {e}")
        err = {
            "error": {
                "message": "The server had an error while processing your request. Sorry about that!",
                "type": "api_error",
                "param": None,
                "code": None,
            }
        }
        return jsonify(err), 500


@app.route("/v1/embeddings", methods=["POST"])
@auth_required
def embeddings():
    try:
        input_data = request.json.get("input")
        model = request.json.get("model")
        encoding_format = request.json.get("encoding_format", "float")
        dimensions = request.json.get("dimensions")
        user = request.json.get("user")

        if not input_data or not model:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "'input' and 'model' are required parameters",
                            "type": "invalid_request_error",
                            "param": "input" if not input_data else "model",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        # Convert single string input to list for uniform processing
        inputs = [input_data] if isinstance(input_data, str) else input_data

        # Validate input limits
        if len(inputs) > 2048:
            return (
                jsonify(
                    {
                        "error": {
                            "message": "The maximum number of inputs is 2048",
                            "type": "invalid_request_error",
                            "param": "input",
                            "code": None,
                        }
                    }
                ),
                400,
            )

        # Default dimensions based on model
        default_dimensions = {
            "text-embedding-3-small": 1536,
            "text-embedding-3-large": 3072,
            "text-embedding-ada-002": 1536,
        }
        embedding_dim = (
            dimensions if dimensions else default_dimensions.get(model, 1536)
        )

        # Generate embeddings
        embeddings_data = []
        total_tokens = 0

        for idx, text in enumerate(inputs):
            # Calculate token count
            if isinstance(text, str):
                tokens = get_token_count(text)
            elif isinstance(text, list):
                # Array of tokens (integers)
                tokens = len(text)
            elif isinstance(text, int):
                # Single token (from a token array)
                tokens = 1
            else:
                tokens = 1  # Fallback for unexpected types
            total_tokens += tokens

            # Validate token limit per input
            if tokens > 8192:
                return (
                    jsonify(
                        {
                            "error": {
                                "message": f"Input {idx} exceeds maximum token limit of 8192",
                                "type": "invalid_request_error",
                                "param": "input",
                                "code": None,
                            }
                        }
                    ),
                    400,
                )

            # Generate random embedding vector
            if encoding_format == "float":
                # Generate normalized random vector
                embedding = [random.uniform(-1, 1) for _ in range(embedding_dim)]
                # Normalize the vector
                magnitude = sum(x**2 for x in embedding) ** 0.5
                if magnitude > 0:
                    embedding = [x / magnitude for x in embedding]
                else:
                    # Extremely unlikely but handle zero vector case
                    embedding = [1.0 / (embedding_dim ** 0.5)] * embedding_dim
            elif encoding_format == "base64":
                # Generate random vector and encode as base64
                embedding_floats = [random.uniform(-1, 1) for _ in range(embedding_dim)]
                # Pack floats as bytes
                embedding_bytes = struct.pack(f"{embedding_dim}f", *embedding_floats)
                # Encode to base64
                embedding = base64.b64encode(embedding_bytes).decode("utf-8")
            else:
                return (
                    jsonify(
                        {
                            "error": {
                                "message": f"Invalid encoding_format: {encoding_format}. Must be 'float' or 'base64'",
                                "type": "invalid_request_error",
                                "param": "encoding_format",
                                "code": None,
                            }
                        }
                    ),
                    400,
                )

            embeddings_data.append(
                {"object": "embedding", "embedding": embedding, "index": idx}
            )

        response = {
            "object": "list",
            "data": embeddings_data,
            "model": model,
            "usage": {"prompt_tokens": total_tokens, "total_tokens": total_tokens},
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in embeddings endpoint: {e}")
        err = {
            "error": {
                "message": "The server had an error while processing your request. Sorry about that!",
                "type": "api_error",
                "param": None,
                "code": None,
            }
        }
        return jsonify(err), 500


@app.route("/v1/images/generations", methods=["POST"])
@auth_required
def images_generations():
    """
    Simulates the OpenAI image generation endpoint.
    Returns mock image data in OpenAI format.
    """
    try:
        model = request.json.get("model", "dall-e-3")
        prompt = request.json.get("prompt")
        n = request.json.get("n", 1)
        size = request.json.get("size", "1024x1024")
        quality = request.json.get("quality", "standard")
        response_format = request.json.get("response_format", "url")
        style = request.json.get("style", "vivid")
        user = request.json.get("user")

        if not prompt:
            return create_error_response("'prompt' is a required parameter", param="prompt")

        # Simulate processing time
        time.sleep(0.2)

        created = int(datetime.now().timestamp())

        # Generate mock image data
        data = []
        for i in range(n):
            if response_format == "url":
                image_data = {
                    "url": f"https://mock-images.example.com/{model}/{created}_{i}.png",
                    "revised_prompt": f"Mock revised prompt for: {prompt[:50]}..."
                }
            else:  # b64_json
                # Generate a small mock base64 encoded PNG (1x1 pixel transparent)
                mock_b64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
                image_data = {
                    "b64_json": mock_b64,
                    "revised_prompt": f"Mock revised prompt for: {prompt[:50]}..."
                }
            data.append(image_data)

        response = {
            "created": created,
            "data": data,
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in images generations endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/v1/video/generations", methods=["POST"])
@auth_required
def video_generations():
    """
    Simulates a video generation endpoint.
    Returns mock video data.
    """
    try:
        model = request.json.get("model", "video-model")
        prompt = request.json.get("prompt")
        duration = request.json.get("duration", 5)
        fps = request.json.get("fps", 24)
        size = request.json.get("size", "1280x720")

        if not prompt:
            return create_error_response("'prompt' is a required parameter", param="prompt")

        # Simulate processing time
        time.sleep(0.3)

        created = int(datetime.now().timestamp())

        response = {
            "id": f"video-{created}",
            "object": "video.generation",
            "created": created,
            "model": model,
            "data": [
                {
                    "url": f"https://mock-videos.example.com/{model}/{created}.mp4",
                    "duration": duration,
                    "fps": fps,
                    "size": size,
                    "revised_prompt": f"Mock revised prompt for: {prompt[:50]}..."
                }
            ],
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in video generations endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/v1/videos", methods=["POST"])
@auth_required
def vllm_omni_videos():
    """
    Simulates the vLLM-Omni /v1/videos endpoint (Wan2.2).
    Accepts multipart/form-data and creates a pod-local asynchronous job.
    """
    try:
        model = request.form.get("model", MODEL_NAME)
        prompt = request.form.get("prompt")

        if not prompt:
            return create_error_response(
                "'prompt' is a required parameter", param="prompt"
            )

        created_at = int(time.time())
        expires_at = created_at + 3600
        video_id = "video_" + uuid.uuid4().hex
        video_content = (
            b"\x00\x00\x00\x1c"  # box size
            b"ftypisom"  # major brand
            b"\x00\x00\x02\x00"  # minor version
            b"isomiso2mp41"  # compatible brands
            + POD_NAME.encode()
        )

        job = {
            "id": video_id,
            "object": "video",
            "model": model,
            "status": "completed",
            "created_at": created_at,
            "expires_at": expires_at,
            "mock_pod": POD_NAME,
            "content": video_content,
        }
        with _mock_video_jobs_lock:
            _mock_video_jobs[video_id] = job

        return jsonify(
            {key: value for key, value in job.items() if key != "content"}
        ), 200

    except Exception as e:
        logger.error(f"Error in vLLM-Omni videos endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request.",
            error_type="api_error",
            status_code=500,
        )


def _mock_video_job(video_id):
    with _mock_video_jobs_lock:
        return _mock_video_jobs.get(video_id)


@app.route("/v1/videos/<video_id>", methods=["GET"])
@auth_required
def vllm_omni_video_status(video_id):
    job = _mock_video_job(video_id)
    if job is None:
        return create_error_response(
            f"Video {video_id} not found",
            code="video_not_found",
            status_code=404,
        )
    return jsonify(
        {key: value for key, value in job.items() if key != "content"}
    ), 200


@app.route("/v1/videos/<video_id>/content", methods=["GET"])
@auth_required
def vllm_omni_video_content(video_id):
    job = _mock_video_job(video_id)
    if job is None:
        return create_error_response(
            f"Video {video_id} not found",
            code="video_not_found",
            status_code=404,
        )
    return Response(job["content"], status=200, mimetype="video/mp4")


@app.route("/v1/videos/<video_id>", methods=["DELETE"])
@auth_required
def vllm_omni_video_delete(video_id):
    with _mock_video_jobs_lock:
        job = _mock_video_jobs.pop(video_id, None)
    if job is None:
        return create_error_response(
            f"Video {video_id} not found",
            code="video_not_found",
            status_code=404,
        )
    return jsonify({"id": video_id, "object": "video.deleted", "deleted": True}), 200


@app.route("/v1/rerank", methods=["POST"])
@auth_required
def rerank():
    """
    Simulates the rerank endpoint (vLLM/JinaAI format).
    Re-ranks documents based on relevance to a query.
    """
    try:
        model = request.json.get("model", "rerank-model")
        query = request.json.get("query")
        documents = request.json.get("documents", [])
        top_n = request.json.get("top_n", 0)

        if not query:
            return create_error_response("'query' is a required parameter", param="query")

        if not documents:
            return create_error_response("'documents' is a required parameter", param="documents")

        # Simulate processing time
        time.sleep(0.1)

        # Generate mock relevance scores
        results = []
        for idx, doc in enumerate(documents):
            # Generate a random relevance score between 0 and 1
            relevance_score = random.uniform(0.1, 0.95)
            results.append({
                "index": idx,
                "document": {"text": doc if isinstance(doc, str) else str(doc)},
                "relevance_score": round(relevance_score, 6)
            })

        # Sort by relevance score (descending)
        results.sort(key=lambda x: x["relevance_score"], reverse=True)

        # Apply top_n if specified
        if top_n > 0:
            results = results[:top_n]

        # Calculate token counts
        query_tokens = get_token_count(query) if tokenizer else len(query.split())
        doc_tokens = sum(
            get_token_count(d) if tokenizer else len(str(d).split())
            for d in documents
        )
        total_tokens = query_tokens + doc_tokens

        response = {
            "id": f"rerank-{int(datetime.now().timestamp())}",
            "model": model,
            "usage": {
                "prompt_tokens": total_tokens,
                "total_tokens": total_tokens
            },
            "results": results
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in rerank endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/version", methods=["GET"])
def version():
    """
    Returns the version information (vLLM-compatible).
    """
    return jsonify({"version": "0.13.0-mock"})


@app.route("/tokenize", methods=["POST"])
@auth_required
def tokenize():
    """
    Simulates the tokenize endpoint.
    Returns token IDs for the given text.
    """
    try:
        data = request.json or {}
        model = data.get("model")
        prompt = data.get("prompt")
        add_special_tokens = data.get("add_special_tokens", True)

        if not prompt:
            return create_error_response("'prompt' is a required parameter", param="prompt")

        # Generate mock tokens
        if tokenizer is not None:
            encoded = tokenizer(prompt, add_special_tokens=add_special_tokens)
            tokens = encoded["input_ids"]
        else:
            # Mock tokenization: split by whitespace and assign sequential IDs
            words = prompt.split()
            tokens = list(range(100, 100 + len(words)))

        response = {
            "tokens": tokens,
            "count": len(tokens),
            "max_model_len": 16384,
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in tokenize endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/pooling", methods=["POST"])
@auth_required
def pooling():
    """
    Simulates the vLLM pooling endpoint (embed/classify/score models served
    with --task embed/classify/score). Input may be a string, a list of
    strings, or pre-tokenized token ids; the response carries model and usage
    like the embeddings endpoint, so the gateway meters it on the language
    response path.
    """
    try:
        data = request.json or {}
        model = data.get("model")
        input_data = data.get("input")
        messages = data.get("messages")

        if not model:
            return create_error_response("'model' is a required parameter", param="model")
        if input_data is None and messages is None:
            return create_error_response(
                "'input' is a required parameter", param="input"
            )

        # Chat form: vLLM's PoolingChatRequest carries messages instead of input.
        if input_data is None:
            # Guard messages the same way as input: a string, dict, number, or a
            # list of non-dicts would otherwise raise inside _msg_text and turn a
            # client error into a 500.
            if not isinstance(messages, list) or not all(
                isinstance(m, dict) for m in messages
            ):
                return create_error_response(
                    "'messages' must be an array of message objects",
                    param="messages",
                )

            def _msg_text(msg):
                c = msg.get("content", "")
                if isinstance(c, str):
                    return c
                if isinstance(c, list):
                    return " ".join(
                        b.get("text", "") for b in c if b.get("type") == "text"
                    )
                return ""

            inputs = [" ".join(_msg_text(m) for m in messages)]
        else:
            # Reject shapes the loop below cannot handle before normalizing: a dict
            # would iterate its keys and an int/float/bool would raise TypeError,
            # both turning a client error into a 500.
            if not isinstance(input_data, (str, list)):
                return create_error_response(
                    "'input' must be a string, an array of strings, or an array of token ids",
                    param="input",
                )

            # Normalize input to a list for uniform processing, mirroring vLLM:
            # a bare string is one input, a list is many, and a list of ints is a
            # single pre-tokenized input.
            if isinstance(input_data, str) or (
                isinstance(input_data, list) and input_data and all(isinstance(i, int) for i in input_data)
            ):
                inputs = [input_data]
            else:
                inputs = input_data

        data_out = []
        total_tokens = 0
        for idx, item in enumerate(inputs):
            if isinstance(item, str):
                total_tokens += get_token_count(item)
            elif isinstance(item, list):
                # Pre-tokenized token ids
                total_tokens += len(item)
            else:
                return create_error_response(
                    "'input' must be a string, an array of strings, or an array of token ids",
                    param="input",
                )
            # A fixed 8-dim vector stands in for the pooled output.
            data_out.append({"index": idx, "object": "pooling", "data": [0.1] * 8})

        response = {
            "object": "list",
            "data": data_out,
            "model": model,
            "usage": {"prompt_tokens": total_tokens, "total_tokens": total_tokens},
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in pooling endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


_DECISION_FIELDS = {
    "model",
    "input",
    "images",
    "questions",
    "temperature",
    "chat_template_kwargs",
    "prompt_format_version",
    "return_prompt_token_ids",
}


def _decision_text(value):
    """Render a decision text the way SGLang does: strings as-is, objects/arrays as compact JSON."""
    if isinstance(value, str):
        return value
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def _is_blank_decision_text(value):
    return not (value.strip() if isinstance(value, str) else value)


def _validate_decision_question(question):
    """Return (names, error) for one question; names are the answer labels in order."""
    if not isinstance(question, dict):
        return None, "each question must be an object"
    qtype = question.get("type")
    if qtype not in ("choice", "score", "yes_no"):
        return None, "question 'type' must be one of choice, score, yes_no"
    qid = question.get("id")
    if not isinstance(qid, str) or not qid.strip():
        return None, "question 'id' must be a non-blank string"
    text = question.get("question")
    if not isinstance(text, (str, dict, list)) or _is_blank_decision_text(text):
        return None, f"question {qid!r}: 'question' must be a non-blank string, object, or array"
    if qtype == "choice":
        options = question.get("options")
        if not isinstance(options, list) or not 2 <= len(options) <= 26:
            return None, f"question {qid!r}: 'options' must hold 2 to 26 items"
        names = [o.get("name") if isinstance(o, dict) else None for o in options]
        if not all(isinstance(n, str) and n.strip() for n in names):
            return None, f"question {qid!r}: every option needs a non-blank 'name'"
        if len({n.strip().casefold() for n in names}) != len(names):
            return None, f"question {qid!r}: option names must be distinct"
        return names, None
    if qtype == "score":
        levels = question.get("levels")
        if not isinstance(levels, list) or not 2 <= len(levels) <= 10:
            return None, f"question {qid!r}: 'levels' must hold 2 to 10 items"
        return [str(i) for i in range(len(levels))], None
    return ["yes", "no"], None


@app.route("/v1/decisions", methods=["POST"])
@auth_required
def decisions():
    """
    Simulates SGLang's /v1/decisions endpoint: typed choice, score, and yes_no
    questions about an input, answered by scoring without generation. Mirrors
    SGLang's request validation (extra fields are rejected, so a stray `stream`
    is an error) and its response shape. Probabilities are uniform. Usage
    reports prompt_tokens and total_tokens only, like the engine, so the gateway
    meters it on the language response path.
    """
    try:
        data = request.get_json(silent=True)
        if not isinstance(data, dict):
            return create_error_response("request body must be a JSON object")

        extra = sorted(set(data) - _DECISION_FIELDS)
        if extra:
            return create_error_response(f"Extra inputs are not permitted: {', '.join(extra)}", param=extra[0])

        input_data = data.get("input")
        if not isinstance(input_data, (str, dict, list)) or _is_blank_decision_text(input_data):
            return create_error_response(
                "'input' must be a non-blank string, object, or array", param="input"
            )

        questions = data.get("questions")
        if not isinstance(questions, list) or not questions:
            return create_error_response("'questions' must be a non-empty array", param="questions")

        input_text = _decision_text(input_data)
        input_tokens = get_token_count(input_text)
        answers = {}
        prompt_tokens = 0
        for question in questions:
            names, error = _validate_decision_question(question)
            if error:
                return create_error_response(error, param="questions")
            if question["id"] in answers:
                return create_error_response(
                    f"question id {question['id']!r} repeats another question", param="questions"
                )

            probability = 1.0 / len(names)
            answer = {
                "type": question["type"],
                "probabilities": {name: probability for name in names},
                "label_mass": 1.0,
            }
            if question["type"] == "choice":
                answer["choice"] = names[0]
            elif question["type"] == "score":
                answer["score"] = sum(i * probability for i in range(len(names)))
            answers[question["id"]] = answer
            # Each question is scored against its own prompt: the input plus the question.
            prompt_tokens += input_tokens + get_token_count(_decision_text(question))

        response = {
            "object": "decisions",
            "model": data.get("model") or "default",
            "prompt_format_version": 1,
            "answers": answers,
            "usage": {
                "prompt_tokens": prompt_tokens,
                "completion_tokens": 0,
                "total_tokens": prompt_tokens,
            },
        }
        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in decisions endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


_SYSTEMONE_QUESTION_FIELDS = {"type", "instructions", "criteria"}
# /v1/decisions fields that SGLang refuses by name on /v1/systemone rather than ignoring.
_SYSTEMONE_REFUSED_FIELDS = ("temperature", "prompt_format_version", "return_prompt_token_ids")


def _validate_systemone_question(question):
    """Return (names, legend, error) for one question; names are the answer labels in order."""
    if not isinstance(question, dict):
        return None, None, "a question must be an object"
    extra = sorted(set(question) - _SYSTEMONE_QUESTION_FIELDS)
    if extra:
        return None, None, f"Extra inputs are not permitted: {', '.join(extra)}"
    instructions = question.get("instructions")
    if instructions is not None and not isinstance(instructions, (str, dict, list)):
        return None, None, "'instructions' must be a string, object, or array"
    criteria = question.get("criteria")
    qtype = question.get("type")
    if qtype == "noul":
        if criteria is not None and (not isinstance(criteria, dict) or set(criteria) - {"true", "false"}):
            return None, None, "noul 'criteria' may only hold 'true' and 'false'"
        if all(_is_blank_decision_text(v) for v in [instructions, *(criteria or {}).values()]):
            return None, None, "a noul question needs instructions or a true or false description to decide on"
        return ["yes", "no"], None, None
    if qtype == "choice":
        if not isinstance(criteria, dict) or not 1 <= len(criteria) <= 255:
            return None, None, "'criteria' must map 1 to 255 option names to descriptions"
        names = list(criteria)
        if not all(n.strip() for n in names):
            return None, None, "option names must be non-blank"
        if len({n.strip().casefold() for n in names}) != len(names):
            return None, None, "option names must be distinct"
        return names, dict(criteria), None
    if qtype == "score":
        if not isinstance(criteria, list) or not 1 <= len(criteria) <= 10:
            return None, None, "'criteria' must list 1 to 10 levels"
        if not all(isinstance(v, (str, dict, list)) and not _is_blank_decision_text(v) for v in criteria):
            return None, None, "every level must be a non-blank string, object, or array"
        names = [str(i) for i in range(len(criteria))]
        return names, dict(zip(names, criteria)), None
    return None, None, "question 'type' must be one of noul, choice, score"


@app.route("/v1/systemone", methods=["POST"])
@auth_required
def systemone():
    """
    Simulates SGLang's /v1/systemone endpoint: the System One compatible form of
    /v1/decisions, with a `state` and a map of noul, choice, and score questions
    keyed by caller ids. Mirrors SGLang's request checks (unknown top-level
    fields are ignored, an empty `state` is accepted, schema errors are 422) and
    its response shape. Probabilities are uniform. Usage reports input_tokens
    and output_tokens with no total_tokens, like the engine, so the gateway has
    to derive the total to meter it.
    """
    try:
        data = request.get_json(silent=True)
        if not isinstance(data, dict):
            return create_error_response("request body must be a JSON object", status_code=422)

        for field in _SYSTEMONE_REFUSED_FIELDS:
            if data.get(field) is not None:
                return create_error_response(
                    f"{field} is not part of this API, use /v1/decisions for it", param=field, status_code=422
                )

        model = data.get("model")
        if not isinstance(model, str):
            return create_error_response("'model' must be a string", param="model", status_code=422)

        state = data.get("state")
        if not isinstance(state, (str, dict, list)):
            return create_error_response(
                "'state' must be a string, object, or array", param="state", status_code=422
            )

        questions = data.get("questions")
        if not isinstance(questions, dict) or not questions:
            return create_error_response(
                "'questions' must be a non-empty object", param="questions", status_code=422
            )

        state_tokens = get_token_count(_decision_text(state))
        answers = {}
        input_tokens = 0
        for question_id, question in questions.items():
            names, legend, error = _validate_systemone_question(question)
            if error:
                return create_error_response(
                    f"question {question_id!r}: {error}", param="questions", status_code=422
                )

            probability = 1.0 / len(names)
            confidence = 1.0 if len(names) == 1 else 0.0
            probabilities = {name: probability for name in names}
            if question["type"] == "noul":
                answer = {"type": "noul", "noul": probability, "x_label_mass": 1.0}
            elif question["type"] == "choice":
                answer = {
                    "type": "choice",
                    "choice": names[0],
                    "confidence": confidence,
                    "probabilities": probabilities,
                    "x_label_mass": 1.0,
                }
            else:
                answer = {
                    "type": "score",
                    "score": sum(i * probability for i in range(len(names))),
                    "confidence": confidence,
                    "legend": legend,
                    "probabilities": probabilities,
                    "x_label_mass": 1.0,
                }
            answers[question_id] = answer
            # Each question is scored against its own prompt, so the state counts once per question.
            input_tokens += state_tokens + get_token_count(_decision_text(question))

        # SGLang reports the served model's name here, whatever name the request used.
        response = {
            "model": model,
            "answers": answers,
            "usage": {"input_tokens": input_tokens, "output_tokens": 0},
        }
        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in systemone endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/detokenize", methods=["POST"])
@auth_required
def detokenize():
    """
    Simulates the detokenize endpoint.
    Returns text for the given token IDs.
    """
    try:
        data = request.json or {}
        model = data.get("model")
        tokens = data.get("tokens")

        if not tokens:
            return create_error_response("'tokens' is a required parameter", param="tokens")

        # Generate mock detokenization
        if tokenizer is not None:
            try:
                prompt = tokenizer.decode(tokens)
            except Exception:
                prompt = f"[Detokenized {len(tokens)} tokens]"
        else:
            prompt = f"[Mock detokenized text for {len(tokens)} tokens]"

        response = {
            "prompt": prompt,
        }

        return jsonify(response), 200

    except Exception as e:
        logger.error(f"Error in detokenize endpoint: {e}")
        return create_error_response(
            "The server had an error while processing your request. Sorry about that!",
            error_type="api_error",
            status_code=500
        )


@app.route("/load", methods=["GET"])
def load():
    """
    Returns the current server load metrics (vLLM-compatible).
    """
    server_load = overrides.get("server_load", random.randint(0, 10))
    return jsonify({"server_load": server_load})


@app.route("/ping", methods=["GET", "POST"])
def ping():
    """
    Simple health check endpoint (SageMaker-compatible).
    """
    return Response(status=200)


@app.route("/set_metrics", methods=["POST"])
def set_metrics():
    global overrides
    # Get JSON data from the request
    data = request.json
    if data:
        # Update overrides with new key-value pairs
        overrides.update(data)
        return {"status": "success", "message": "Overrides updated"}, 200
    else:
        return {"status": "error", "message": "No data provided"}, 400


@app.delete("/set_metrics/<name>")
def reset_metric(name):
    """Restore one override to its startup setting without affecting other metrics."""
    defaults = _load_metrics_overrides()
    if name in defaults:
        overrides[name] = defaults[name]
    else:
        overrides.pop(name, None)
    return "", 204


# Initialize global state to keep track of metrics data
metrics_state = {}


def generate_histogram_metric(
    metric_name, description, model_name, buckets, new_requests, help_header=True
):
    """
    Generate Prometheus histogram metrics with dynamically updated bucket values.

    Args:
        metric_name (str): Name of the metric.
        description (str): Metric description.
        model_name (str): Model name.
        buckets (list): List of bucket boundaries.
        new_requests (dict): Dictionary with new requests to update bucket values.
        help_header: the flag to include HELP Header

    Returns:
        str: Prometheus-formatted histogram metric.
    """
    global metrics_state

    # Initialize state if not already present
    if metric_name not in metrics_state:
        metrics_state[metric_name] = {
            "buckets": {bucket: 0 for bucket in buckets},  # Bucket values
            "total_sum": 0,  # Total sum of all values
            "total_count": 0,  # Total count of all events
        }

    # Retrieve current metric state
    current_state = metrics_state[metric_name]

    # Update buckets and ensure cumulative nature
    for bucket in buckets:
        if bucket in new_requests:
            # Add new requests for this bucket
            current_state["buckets"][bucket] += new_requests[bucket]

        # Ensure cumulative updates for histogram buckets
        if bucket != buckets[0]:  # Skip the first bucket
            current_state["buckets"][bucket] = max(
                current_state["buckets"][bucket],
                current_state["buckets"][buckets[buckets.index(bucket) - 1]],
            )

    # Update total_count and total_sum
    current_state["total_count"] = current_state["buckets"][
        buckets[-1]
    ]  # `+Inf` bucket is the total count
    current_state["total_sum"] += sum(
        float(bucket) * value
        for bucket, value in new_requests.items()
        if bucket != "+Inf"
    )

    # Generate Prometheus bucket strings
    bucket_strings = "\n".join(
        [
            f'vllm:{metric_name}_bucket{{le="{bucket}",model_name="{model_name}"}} {current_state["buckets"][bucket]}'
            for bucket in buckets
        ]
    )

    # Return formatted histogram metric
    histogram_template = (
        """
# HELP vllm:{metric_name} {description}
# TYPE vllm:{metric_name} histogram
vllm:{metric_name}_sum{{model_name="{model_name}"}} {value}
{buckets}
vllm:{metric_name}_count{{model_name="{model_name}"}} {count}
"""
        if help_header
        else """
vllm:{metric_name}_sum{{model_name="{model_name}"}} {value}
{buckets}
vllm:{metric_name}_count{{model_name="{model_name}"}} {count}
"""
    )

    return histogram_template.format(
        metric_name=metric_name,
        description=description,
        model_name=model_name,
        value=current_state["total_sum"],
        buckets=bucket_strings,
        count=current_state["total_count"],
    )


def generate_counter_gauge_metric(
    metric_name, metric_type, description, model_name, value, help_header=True
):
    """
    Generates a Prometheus metric string for counter or gauge.

    Args:
        metric_name (str): The name of the metric.
        metric_type (str): The type of the metric ('counter' or 'gauge').
        description (str): The HELP description of the metric.
        model_name (str): The name of the model.
        value (float): The value of the metric.
        help_header: the flag to include HELP Header

    Returns:
        str: A formatted Prometheus metric string.
    """
    counter_gauge_template = (
        """
# HELP vllm:{metric_name} {description}
# TYPE vllm:{metric_name} {metric_type}
vllm:{metric_name}{{model_name="{model_name}"}} {value}
"""
        if help_header
        else """
vllm:{metric_name}{{model_name="{model_name}"}} {value}
"""
    )

    return counter_gauge_template.format(
        metric_name=metric_name,
        metric_type=metric_type,
        description=description,
        model_name=model_name,
        value=value,
    )


@app.route("/metrics")
def metrics():
    # get deployment information
    if STANDALONE_MODE:
        replicas = DEFAULT_REPLICAS
    else:
        try:
            apps_v1 = client.AppsV1Api()
            resp = apps_v1.read_namespaced_deployment(DEPLOYMENT_NAME, NAMESPACE)
            replicas = resp.spec.replicas if resp.spec.replicas is not None else 1
        except Exception as e:
            print(
                f"Failed to get deployment information: {DEPLOYMENT_NAME=} {NAMESPACE=} error={str(e)}"
            )
            print(
                f"Due to the failure, replicas {DEFAULT_REPLICAS} will be used to calculate metrics"
            )
            replicas = DEFAULT_REPLICAS

    # a reasonable mock total value
    total = overrides.get("total", 100.0)
    model_name = overrides.get("model_name", MODEL_NAME)
    # calculate metrics with potential overrides
    success_total = overrides.get("success_total", total / replicas)
    avg_prompt_throughput = overrides.get(
        "avg_prompt_throughput", total / replicas if replicas > 0 else 0
    )
    avg_generation_throughput = overrides.get(
        "avg_generation_throughput", total / replicas if replicas > 0 else 0
    )
    prompt_tokens_total = overrides.get(
        "prompt_tokens_total", randint(100, 1024) * success_total
    )
    generation_tokens_total = overrides.get(
        "generation_tokens_total", randint(100, 1024) * success_total
    )
    running = overrides.get("running", randint(1, 100)) or 0
    cpu_running = overrides.get("cpu_running", randint(1, 100))
    waiting = overrides.get("waiting", randint(1, 100))
    swapped = overrides.get("swapped", randint(1, 100))
    max_running_capacity = 100
    gpu_cache_usage_perc = overrides.get(
        "gpu_cache_usage_perc", min(100.0, (running / max_running_capacity) * 100)
    )
    kv_cache_usage_perc = gpu_cache_usage_perc
    cpu_cache_usage_perc = overrides.get(
        "cpu_cache_usage_perc", min(100.0, (cpu_running / max_running_capacity) * 100)
    )

    # Define metrics and their attributes
    simple_metrics = [
        {
            "name": "prompt_tokens_total",
            "type": "counter",
            "description": "Count of prefill tokens processed.",
            "value": overrides.get("prompt_tokens_total", prompt_tokens_total),
        },
        {
            "name": "generation_tokens_total",
            "type": "counter",
            "description": "Count of generation tokens processed.",
            "value": overrides.get("generation_tokens_total", generation_tokens_total),
        },
        {
            "name": "request_success_total",
            "type": "counter",
            "description": "Count of successfully processed requests.",
            "value": overrides.get("success_total", success_total),
        },
        {
            "name": "num_requests_running",
            "type": "gauge",
            "description": "Number of requests currently running on GPU.",
            "value": overrides.get("running", running),
        },
        {
            "name": "num_requests_swapped",
            "type": "gauge",
            "description": "Number of requests swapped to CPU.",
            "value": overrides.get("swapped", swapped),
        },
        {
            "name": "num_requests_waiting",
            "type": "gauge",
            "description": "Number of requests waiting to be processed.",
            "value": overrides.get("waiting", waiting),
        },
        {
            "name": "avg_prompt_throughput_toks_per_s",
            "type": "gauge",
            "description": "Average prefill throughput in tokens/s.",
            "value": overrides.get("avg_prompt_throughput", avg_prompt_throughput),
        },
        {
            "name": "avg_generation_throughput_toks_per_s",
            "type": "gauge",
            "description": "Average generation throughput in tokens/s.",
            "value": overrides.get(
                "avg_generation_throughput", avg_generation_throughput
            ),
        },
        {
            "name": "gpu_cache_usage_perc",
            "type": "gauge",
            "description": "GPU KV-cache usage. 1 means 100 percent usage.",
            "value": overrides.get("gpu_cache_usage_perc", gpu_cache_usage_perc),
        },
        {
            "name": "kv_cache_usage_perc",
            "type": "gauge",
            "description": "KV-cache usage. 1 means 100 percent usage.",
            "value": overrides.get("kv_cache_usage_perc", kv_cache_usage_perc),
        },
        {
            "name": "cpu_cache_usage_perc",
            "type": "gauge",
            "description": "CPU KV-cache usage. 1 means 100 percent usage.",
            "value": overrides.get("cpu_cache_usage_perc", cpu_cache_usage_perc),
        },
    ]

    # A null queue override omits that gauge while the rest of the scrape stays valid.
    simple_metrics = [metric for metric in simple_metrics if metric["value"] is not None]

    # Generate all metrics
    metrics_output = ""
    for metric in simple_metrics:
        metrics_output += generate_counter_gauge_metric(
            metric["name"],
            metric["type"],
            metric["description"],
            model_name,
            metric["value"],
        )
        metrics_output += generate_counter_gauge_metric(
            metric["name"],
            metric["type"],
            metric["description"],
            "text2sql-lora-2",
            metric["value"],
            help_header=False,
        )

    metrics_output += """
# HELP vllm:lora_requests_info Running stats on lora requests.
# TYPE vllm:lora_requests_info gauge
vllm:lora_requests_info{max_lora="1",running_lora_adapters="text2sql-lora-2",waiting_lora_adapters=""} 1
"""

    histogram_metrics = [
        {
            "name": "iteration_tokens_total",
            "type": "histogram",
            "description": "Histogram of number of tokens per engine_step.",
            "buckets": [
                "1.0",
                "8.0",
                "16.0",
                "32.0",
                "64.0",
                "128.0",
                "256.0",
                "512.0",
                "1024.0",
                "2048.0",
                "4096.0",
                "8192.0",
                "+Inf",
            ],
        },
        {
            "name": "time_to_first_token_seconds",
            "type": "histogram",
            "description": "Histogram of time to first token in seconds.",
            "buckets": [
                "0.001",
                "0.005",
                "0.01",
                "0.02",
                "0.04",
                "0.06",
                "0.08",
                "0.1",
                "0.25",
                "0.5",
                "+Inf",
            ],
        },
        {
            "name": "time_per_output_token_seconds",
            "type": "histogram",
            "description": "Histogram of time per output token in seconds.",
            "buckets": [
                "0.01",
                "0.025",
                "0.05",
                "0.075",
                "0.1",
                "0.15",
                "0.2",
                "0.3",
                "0.4",
                "+Inf",
            ],
        },
        {
            "name": "request_prompt_tokens",
            "type": "histogram",
            "description": "Histogram of number of prefill tokens processed..",
            "buckets": [
                "1.0",
                "2.0",
                "5.0",
                "10.0",
                "20.0",
                "50.0",
                "100.0",
                "200.0",
                "500.0",
                "1000.0",
                "2000.0",
                "5000.0",
                "10000.0",
                "+Inf",
            ],
        },
        {
            "name": "request_generation_tokens",
            "type": "histogram",
            "description": "Histogram of number of generation tokens processed..",
            "buckets": [
                "1.0",
                "2.0",
                "5.0",
                "10.0",
                "20.0",
                "50.0",
                "100.0",
                "200.0",
                "500.0",
                "1000.0",
                "2000.0",
                "5000.0",
                "10000.0",
                "+Inf",
            ],
        },
        {
            "name": "e2e_request_latency_seconds",
            "type": "histogram",
            "description": "Histogram of end to end request latency in seconds.",
            "buckets": ["0.3", "0.5", "0.8", "1.0", "1.5", "2.0", "5.0", "+Inf"],
        },
        {
            "name": "request_queue_time_seconds",
            "type": "histogram",
            "description": "Histogram of time spent in WAITING phase for request.",
            "buckets": ["0.3", "0.5", "0.8", "1.0", "1.5", "2.0", "5.0", "+Inf"],
        },
        {
            "name": "request_inference_time_seconds",
            "type": "histogram",
            "description": "Histogram of time spent in RUNNING phase for request.",
            "buckets": ["0.3", "0.5", "0.8", "1.0", "1.5", "2.0", "5.0", "+Inf"],
        },
        {
            "name": "request_decode_time_seconds",
            "type": "histogram",
            "description": "Histogram of time spent in DECODE phase for request.",
            "buckets": ["0.3", "0.5", "0.8", "1.0", "1.5", "2.0", "5.0", "+Inf"],
        },
        {
            "name": "request_prefill_time_seconds",
            "type": "histogram",
            "description": "Histogram of time spent in PREFILL phase for request.",
            "buckets": ["0.3", "0.5", "0.8", "1.0", "1.5", "2.0", "5.0", "+Inf"],
        },
    ]

    # Generate metrics output
    histogram_metrics_output = ""
    for metric in histogram_metrics:
        # Simulate random new requests for the metric
        new_requests = {bucket: random.randint(0, 5) for bucket in metric["buckets"]}
        histogram_metrics_output += generate_histogram_metric(
            metric_name=metric["name"],
            description=metric["description"],
            model_name=model_name,
            buckets=metric["buckets"],
            new_requests=new_requests,
        )
        new_requests = {bucket: random.randint(0, 5) for bucket in metric["buckets"]}
        histogram_metrics_output += generate_histogram_metric(
            metric_name=metric["name"],
            description=metric["description"],
            model_name="text2sql-lora-2",
            buckets=metric["buckets"],
            new_requests=new_requests,
            help_header=False,
        )

    return Response(metrics_output + histogram_metrics_output, mimetype="text/plain")


if __name__ == "__main__":
    logging.basicConfig(level=logging.DEBUG)
    logging.getLogger("kubernetes.client.rest").setLevel(
        logging.ERROR
    )  # Suppress kubenetes logs

    print(
        f"Starting app. DEPLOYMENT_NAME: {DEPLOYMENT_NAME}, NAMESPACE: {NAMESPACE}, MODEL: {MODEL_NAME}"
    )

    # Extract gpu_device without call argparse
    gpu_device = "disabled"
    try:
        index = sys.argv.index("--replica_config_device")
        if index + 1 < len(sys.argv):
            gpu_device = sys.argv[index + 1]
    except ValueError:
        pass

    # Restore -h functionality
    if "-h" in sys.argv:
        SimulationConfig.create_from_cli_args()

    # Launch simulator
    if gpu_device != "disabled":
        # Load the tokenizer for your model
        from transformers import AutoTokenizer

        default_model = "bert-base-uncased"
        try:
            # can we make this as an application argument.
            # no need to use such map, we can use huggingface id directly.
            token_model = modelMaps.get(MODEL_NAME, default_model)
            tokenizer = AutoTokenizer.from_pretrained(
                token_model,
                token=HUGGINGFACE_TOKEN,
                model_max_length=16384,  # Suppress warning
                clean_up_tokenization_spaces=True,
            )
        except Exception as e:
            logger.error(
                f"Failed to initialize tokenizer, will use default tokenizer model: {e}"
            )
            tokenizer = AutoTokenizer.from_pretrained(
                default_model,
                model_max_length=16384,  # Suppress warning
                clean_up_tokenization_spaces=True,
            )

        # TODO: check whether able to use argparse to build SimulationConfig
        simulator = Simulator(SimulationConfig.create_from_cli_args())
        overrides = {"total": 100.0, "running": 0, "waiting": 0, "swapped": 0}

    thread = None
    if simulator is not None:
        # TODO: Move simulation to a separate workflow, independent of the main web service
        thread = simulator.start()

    # Perform profiling and skip actual run
    if "--time_limit" not in sys.argv:
        if not STANDALONE_MODE:
            try:
                # config.load_kube_config()
                config.load_incluster_config()
            except Exception as e:
                print(f"Failed to load k8s config: {e}")

        app.run(host="0.0.0.0", port=SERVER_PORT)

    if simulator is not None:
        simulator.stop()

    if thread is not None:
        thread.join()
