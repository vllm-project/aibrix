# Mocked vLLM application

## Usage options

1. You should follow the README.md to deploy aibrix first. After that, you can deploy mocked app as a deployment
2. You can launch `app.py` directly on your dev environment without containers.

## Local Development

### Install dependencies

```bash
# Slim version (basic mock only)
pip install -r requirements.txt

# Full version (with simulator support)
pip install -r requirements-simulator.txt
```

### Running the server locally

Run the mocked app without Kubernetes:

```bash
STANDALONE_MODE=true python app.py
```

The server will start on `http://localhost:8000`.

### Testing endpoints

Two test files are provided for validating the endpoints:

```bash
# Start the server first
STANDALONE_MODE=true python app.py

# In another terminal, run the tests:

# Test OpenAI-compatible endpoints (uses OpenAI SDK)
python test_openai_endpoints.py

# Test vLLM-specific endpoints (uses HTTP client)
python test_vllm_endpoints.py

# Test SGLang-specific endpoints (uses HTTP client)
python test_sglang_endpoints.py
```

You can also specify a custom base URL:

```bash
python test_openai_endpoints.py --base-url http://localhost:8000/v1
python test_vllm_endpoints.py --base-url http://localhost:8000
python test_sglang_endpoints.py --base-url http://localhost:8000
```

### Testing PD contracts locally

The PR2 mock supports explicit, connector-scoped PD contracts. These settings
are test-only and do not change the gateway implementation. When
`MOCK_PD_CONTRACT` is unset, the mock keeps its legacy behavior.

| Environment variable | Values | Purpose |
| --- | --- | --- |
| `MOCK_PD_CONTRACT` | `vllm-aibrix-shfs`, `vllm-aibrix-nixl`, `sglang-http`, `trtllm-openai` | Enables strict PD request validation |
| `MOCK_PD_ROLE` | `prefill`, `decode` | Identifies the current mock pod role |
| `POD_NAME` | pod name | Adds a stable pod name to responses and recorder entries |
| `LLM_ENGINE` | `vllm`, `sglang`, `trtllm` | Identifies the mock engine |
| `SERVED_MODEL_NAME` | model name | Listed first in `GET /v1/models`, like vLLM's `--served-model-name`; the gateway's pod blacklist probe requires the pod's `model.aibrix.ai/name` there |

A standalone process represents one pod, so start separate processes if you
want to test both prefill and decode legs. Use `127.0.0.1` for local curl
requests when a proxy is configured for `localhost`.

Example strict SGLang prefill mock:

```bash
STANDALONE_MODE=true \
MOCK_PD_CONTRACT=sglang-http \
MOCK_PD_ROLE=prefill \
LLM_ENGINE=sglang \
POD_NAME=local-sglang-prefill \
python app.py
```

Send a request with the required bootstrap fields:

```bash
curl -sS -i -X POST http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'x-request-id: local-sglang-1' \
  -d '{
    "model": "llama2-7b-sglang",
    "messages": [{"role": "user", "content": "hello"}],
    "bootstrap_host": "10.0.0.1",
    "bootstrap_port": 8998,
    "bootstrap_room": 12345,
    "max_tokens": 8
  }'
```

The successful response remains a normal OpenAI-compatible completion. The
PD-specific request can be inspected through the recorder:

```bash
curl -sS \
  'http://127.0.0.1:8000/debug/requests?request_id=local-sglang-1'
```

Each record includes the request ID, sequence, path, engine, role, headers,
parsed JSON, status, outcome, response, and the exact raw body as base64.
`Authorization` values are redacted before they are recorded. The debug
endpoint is intended for internal Pod-proxy access and does not use the normal
OpenAI Bearer-token middleware. It has no reset/delete operation; use a unique
`x-request-id` for each test.

The four strict contract modes validate these internal prefill/decode shapes:

- `vllm-aibrix-shfs`: prefill receives `kv_transfer_params.do_remote_decode=true`;
  decode receives the merged transfer fields and opaque sentinel.
- `vllm-aibrix-nixl`: prefill must not receive the SHFS skeleton; gateway wraps
  the complete prefill response under `disagg_prefill_resp` for decode.
- `sglang-http`: both legs receive top-level `bootstrap_host`,
  `bootstrap_port`, and `bootstrap_room`.
- `trtllm-openai`: prefill uses `context_only`; decode uses `generation_only`
  with `disagg_request_id`, `first_gen_tokens`,
  `encoded_opaque_state`, and prompt token IDs.

Request-scoped fault injection is available for failure-path testing:

```bash
# Fail only when this process has MOCK_PD_ROLE=prefill.
curl -sS -i -X POST http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'x-request-id: local-failure-1' \
  -H 'x-aibrix-mock-fail: prefill' \
  -d '{"model":"llama2-7b","messages":[{"role":"user","content":"fail"}]}'

# Delay the current mock request by 200 ms.
curl -sS -i -X POST http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'x-request-id: local-delay-1' \
  -H 'x-aibrix-mock-delay-ms: 200' \
  -d '{"model":"llama2-7b","messages":[{"role":"user","content":"wait"}]}'

# Delay only the leg handled by a process with MOCK_PD_ROLE=decode.
curl -sS -i -X POST http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'x-request-id: local-delay-2' \
  -H 'x-aibrix-mock-delay-ms: 5000' \
  -H 'x-aibrix-mock-delay-role: decode' \
  -d '{"model":"llama2-7b","messages":[{"role":"user","content":"wait"}]}'
```

A pod can also be made to fail and stay failed, whoever sends it requests,
with `/debug/fault`. It does not touch `/ready`, so Kubernetes keeps the pod
Ready and routable while the gateway's pod blacklist is what has to notice:

```bash
# GET /health answers 503, and every completion request answers 503.
curl -sS -X POST http://127.0.0.1:8000/debug/fault \
  -H 'Content-Type: application/json' \
  -d '{"health_status":503,"request_status":503}'
curl -sS http://127.0.0.1:8000/debug/fault       # read the fault
curl -sS -X DELETE http://127.0.0.1:8000/debug/fault  # healthy again
```

Each field is optional, `null` clears it alone, and a status must be from 400
to 599. The completion fault takes precedence over the `x-aibrix-mock-*`
request headers.

Matching `fail` requests return HTTP 500 and invalid delay values return HTTP
400. Both outcomes are recorded. Use `x-aibrix-mock-fail: backend` for a non-PD
mock deployment; `prefill` and `decode` remain role-specific. The delay limit
is 30 seconds.

`x-aibrix-mock-delay-ms` alone applies to whichever leg receives the request,
which for a disaggregated request is both of them: the gateway forwards client
headers to the prefill and the decode pod alike. `x-aibrix-mock-delay-role`
(`prefill` or `decode`) restricts the delay to one leg, so a test can hold one
leg while the other answers immediately. An unknown role returns HTTP 400.

`x-aibrix-mock-stream-stall-ms` holds a streaming chat completion after its
first chunk, i.e. a pod that started answering and then went silent. It has
the same 30 second limit, invalid values return HTTP 400, and
`x-aibrix-mock-delay-role` scopes it to one leg in the same way.

`x-aibrix-mock-first-token-stall-ms` holds a streaming chat completion after its
response headers and before its first chunk, i.e. a pod that accepted the
request and never produced a token. This is the shape a real streaming engine
shows the gateway: an ASGI `StreamingResponse` sends its headers before it
starts iterating the body. Same limit, validation and role scoping as the
stream stall.

`POST /abort_request` mocks the SGLang endpoint the gateway calls on the decode
pod when a PD prefill leg failed. It takes `{"rid": "..."}`, answers `200`, and
records the abort under that rid so a test can assert which request the gateway
cancelled; a request without a rid is rejected with HTTP 400.

### PD mock deployment in Kubernetes

`config/mock/kustomization.yaml` deploys separate mock topologies for SHFS,
NIXL, SGLang, and TRT-LLM. NIXL uses the independent model
`llama2-7b-vllm-nixl` and the label
`model.aibrix.ai/kv-connector-type: nixl`, so it cannot be paired with the
default vLLM SHFS pods.

```bash
kubectl apply -k config/mock
kubectl get stormservices -n default
kubectl delete -k config/mock
```

The Kubernetes PD manifests set `MOCK_PD_CONTRACT` and `MOCK_PD_ROLE` on every
prefill/decode container. The mock app does not require Redis for PR2. SGLang
cross-pod failure state is reserved for the later PD failure e2e work.

### Upstream KV connector source map

The mock contracts are compatibility contracts for the gateway behavior that
is declared in AIBrix. When an upstream engine or connector changes, check the
HTTP schema first, then the prefill request/response code, then the decode
consumer. Do not silently change an existing contract for a new upstream
version; add a version- or connector-specific contract when the wire shape
changes.

#### vLLM

vLLM implements KV transfer through the `kv_connector` hierarchy:

```text
vllm/distributed/kv_transfer/
└── kv_connector/v1/
    ├── base.py
    ├── nixl_connector.py
    ├── shared_storage_connector.py
    └── mooncake/
        └── mooncake_connector.py
```

The HTTP extension (`kv_transfer_params`) is defined in
[`vllm/entrypoints/openai/completion/protocol.py`](https://github.com/vllm-project/vllm/blob/main/vllm/entrypoints/openai/completion/protocol.py)
and [`vllm/entrypoints/openai/chat_completion/protocol.py`](https://github.com/vllm-project/vllm/blob/main/vllm/entrypoints/openai/chat_completion/protocol.py).
The connector implementations are under the
[`v1 kv_connector directory`](https://github.com/vllm-project/vllm/tree/main/vllm/distributed/kv_transfer/kv_connector/v1).

The corresponding AIBrix code is:

```text
pkg/plugins/gateway/algorithms/pd/engine/vllm.go
pkg/plugins/gateway/algorithms/pd/transfer/resolver.go
pkg/plugins/gateway/algorithms/pd/transfer/shfs.go
pkg/plugins/gateway/algorithms/pd/transfer/nixl.go
pkg/plugins/gateway/algorithms/pd/transfer/mooncake.go
```

For vLLM changes, update the SHFS or NIXL mock contract only after confirming
which AIBrix transfer agent is selected. Do not treat every `LLM_ENGINE=vllm`
request as having the same wire protocol.

#### SGLang

SGLang uses disaggregation and bootstrap fields rather than vLLM's
`kv_connector` hierarchy:

```text
python/sglang/srt/entrypoints/openai/protocol.py
python/sglang/srt/entrypoints/openai/serving_chat.py
python/sglang/srt/disaggregation/prefill.py
python/sglang/srt/disaggregation/decode.py
```

The relevant HTTP fields are top-level
`bootstrap_host`, `bootstrap_port`, and `bootstrap_room`:

- [`protocol.py`](https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/entrypoints/openai/protocol.py)
- [`serving_chat.py`](https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/entrypoints/openai/serving_chat.py)
- [`prefill.py`](https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/disaggregation/prefill.py)
- [`decode.py`](https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/disaggregation/decode.py)

AIBrix mutates these fields in
`pkg/plugins/gateway/algorithms/pd/engine/sglang.go`. If SGLang changes the
bootstrap schema, update `sglang-http` and its raw-body preservation tests.

#### TensorRT-LLM

TensorRT-LLM keeps the HTTP protocol and PD service in:

```text
tensorrt_llm/serve/openai_protocol/
tensorrt_llm/serve/openai_disagg_service.py
tensorrt_llm/disaggregated_params.py
```

Useful upstream references:

- [`openai_protocol/`](https://github.com/NVIDIA/TensorRT-LLM/tree/main/tensorrt_llm/serve/openai_protocol)
- [`openai_disagg_service.py`](https://github.com/NVIDIA/TensorRT-LLM/blob/main/tensorrt_llm/serve/openai_disagg_service.py)
- [`disaggregated_params.py`](https://github.com/NVIDIA/TensorRT-LLM/blob/main/tensorrt_llm/disaggregated_params.py)

The AIBrix implementation is
`pkg/plugins/gateway/algorithms/pd/engine/trtllm.go`. Track
`request_type`, `disagg_request_id`, `first_gen_tokens`,
`encoded_opaque_state`, and `prompt_token_ids`. The HTTP response shape uses
`choices[0].disaggregated_params`; the mock must not replace it with an
unrelated top-level shape.

When a field changes, use this maintenance path:

```text
upstream HTTP schema
  → prefill request builder
  → prefill response builder
  → AIBrix gateway merge
  → decode request validator
```

The detailed evidence and version notes are maintained in
[`PD_CONTRACT_TRACE.md`](./PD_CONTRACT_TRACE.md).

## Batching mock engine

`app.py` answers each request after a latency that does not depend on load.
`engine_server.py` serves the same OpenAI routes from `mock_engine.py`, a
step-level model of a continuous-batching engine, so latency and metrics
respond to load the way a real engine's do: queueing, batching, prefix-cache
hits and KV-cache pressure all show up in TTFT, inter-token latency and
`/metrics`. Use it for autoscaling, routing and capacity tests. It runs on CPU
and needs no model. It is a separate entry point; `app.py` is unchanged.

```bash
pip install -r requirements.txt
ENGINE_PROFILE=dense-8b-h100-roofline python engine_server.py
curl http://localhost:8000/v1/completions -H 'Content-Type: application/json' \
  -d '{"model": "mock-model", "prompt": [1, 2, 3, 4], "max_tokens": 32}'
```

Routes: `/v1/completions`, `/v1/chat/completions` (both accept `stream`),
`/v1/models`, `/health`, `/ready` and `/metrics`. Each response carries a
`timing` object with the request's TTFT, inter-token latency, queue time,
cached tokens and preemptions as the engine computed them.

Request lengths are exact; there is no tokenizer:

| Field | Meaning |
|---|---|
| `input_tokens` | Optional, either route: the input length. Overrides the two rows below. |
| `prompt` (completions) | A list of token ids: its length is the input length. A string counts as `len // 4` tokens. |
| `messages` (chat) | Message text counts as `len // 4` tokens. |
| `max_tokens` / `max_completion_tokens` | Output length. Generation never stops early, as with `ignore_eos`. |
| `prefix_group`, `prefix_len` | Optional. Requests in the same group share their first `prefix_len` tokens in the prefix cache. |

Environment variables:

| Variable | Default | Meaning |
|---|---|---|
| `ENGINE_PROFILE` | `fast` | Profile name in `mock_engine.PROFILES` |
| `ENGINE_PROFILE_OVERRIDES` | none | JSON object that overrides profile fields, e.g. `{"num_kv_blocks": 2000}` |
| `ENGINE_INIT_SECONDS` | `0` | Seconds before `/ready` succeeds, to model engine start-up |
| `TIME_SCALE` | `1.0` | Engine seconds per wall-clock second |
| `DEFAULT_MAX_TOKENS` | `16` | Output length when the request sets none |
| `MODEL_NAME`, `SERVER_PORT`, `ENGINE_SEED` | `mock-model`, `8000`, `0` | |

### Engine model

Each step follows the vLLM v1 scheduler at the level that matters for latency:

1. Running requests go first: one token per decoding request, and the next
   prompt chunk for each request still in prefill, within the
   `max_num_batched_tokens` budget.
2. With budget left and fewer than `max_num_seqs` running, waiting requests are
   admitted in FCFS order. Prefix-cache hits skip compute. Admission stops at
   the first request that does not fit.
3. KV blocks are allocated on demand, not reserved for `max_tokens`. When
   blocks run out, the most recently admitted request is preempted: its blocks
   are freed and it is recomputed from the start later.
4. When the step ends, requests that finished prefill emit their first token,
   decoding requests emit one token each, and finished requests free their
   blocks. Prefix blocks stay cached until LRU eviction.

Step time:

```
t_step = c0
       + a * (prefill tokens computed this step)
       + b * sum over prefill chunks of n * (ctx + (n + 1) / 2)
       + c1 * (decoding requests)
       + c2 * (context tokens read by decoding requests)
```

where `n` is the chunk length and `ctx` the tokens already computed for that
request. Prefill and decode share a step, so a long prompt chunk raises the
inter-token latency of the requests decoding beside it. TTFT is measured from
arrival at the engine to the end of the step that emits the first token.
Inter-token latency is the sum of step times between two tokens of a request.

When only decoding remains and no allocation can fail, consecutive step times
form an arithmetic series, and the engine advances to the next event in one
closed-form step. Tests check that this matches stepping one at a time.

### Profiles

Unless the Basis column says the profile was measured, every coefficient is an estimate:

| Profile | Use | Basis |
|---|---|---|
| `toy` | Unit tests | Round numbers that are easy to check by hand |
| `fast` | HTTP functional tests | Small coefficients, so tests run quickly |
| `dense-8b-h100-roofline` | 8B dense model, GQA (32 layers, 8 KV heads), one 80 GB H100 | Roofline estimate, below |
| `qwen3-8b-a100-measured` | Qwen3-8B bf16 on one A100-SXM4-40GB, vLLM v0.32.0 | Measured: fitted to a per-request ITL sweep of 7804 requests, mean relative error 12% |
| `dense-70b-4xh100-roofline` | 70B dense model, GQA (80 layers, 8 KV heads), TP=4 on 80 GB H100s | Roofline estimate |

How the `dense-8b-h100-roofline` values were estimated:

| Field | Value | Estimate |
|---|---:|---|
| `c0` | 6 ms | One read of about 16 GB of weights at about 3.3 TB/s is 4.8 ms, plus scheduling overhead |
| `a` | 27 µs/token | About 16 GFLOP per token at an effective 600 TFLOPS |
| `b` | 0.9 ns/token² | Attention FLOPs per token pair at the same effective rate |
| `c1` | 0.05 ms/request | Sampling and scheduling per request |
| `c2` | 0.04 µs/context token | About 128 KB of KV per token read at memory bandwidth |
| `num_kv_blocks` | 25,000 (400k tokens) | (80 GB × 0.9 − weights − activations) / KV bytes per token |
| `max_num_seqs` / `max_num_batched_tokens` | 256 / 8192 | Common vLLM defaults |

To calibrate a profile for a deployment, run the vLLM benchmark over a grid of
input length, output length, prefix-hit rate and concurrency; fit `c0`, `a`,
`b`, `c1` and `c2` by least squares from per-step timings; and read the KV
capacity from the vLLM start-up log. Until then, treat results as relative
comparisons under assumed parameters. MoE, speculative decoding and P/D
disaggregation may not follow this step model.

### Metrics

`/metrics` exports the vLLM metric names that autoscalers and the gateway read:

- Gauges: `vllm:num_requests_running`, `vllm:num_requests_waiting`,
  `vllm:kv_cache_usage_perc` (also as `vllm:gpu_cache_usage_perc`)
- Counters: `vllm:prompt_tokens_total`, `vllm:generation_tokens_total`,
  `vllm:request_success_total`, `vllm:num_preemptions_total`,
  `vllm:prefix_cache_queries_total`, `vllm:prefix_cache_hits_total`
- Histograms: `vllm:iteration_tokens_total`,
  `vllm:time_to_first_token_seconds`, `vllm:inter_token_latency_seconds`,
  `vllm:e2e_request_latency_seconds`, `vllm:request_queue_time_seconds`

### Tests

```bash
pip install pytest
pytest test_mock_engine.py test_engine_server.py -q
```

`test_mock_engine.py` checks TTFT and inter-token latency against the step-time
formula, and the scheduler's batching, preemption and prefix-cache behaviour.
`test_engine_server.py` starts the server and checks the readiness gate,
streamed latency against the model, batching of concurrent streams, and
metrics.

## Mocked vLLM Basic Deployment

### Deploy the mocked app
1. Builder mocked base model image
```dockerfile
docker build -t aibrix/vllm-mock:nightly -f Dockerfile .
```

1.b (Optional) Load container image to docker context

> Note: If you are using Docker-Desktop on Mac, Kubernetes shares the local image repository with Docker.
> Therefore, the following command is not necessary. Only kind user need this step.

```shell
kind load docker-image aibrix/vllm-mock:nightly
```

2. Deploy mocked model image
```shell
kubectl create -k config/mock

# you can run following command to delete the deployment 
kubectl delete -k config/mock
```

### Deploy the simulator app
Alternatively, [vidur](https://github.com/microsoft/vidur) is integrated for high-fidality vLLM simulation:
0. Config HuggingFace token for model tokenizer by changing huggingface_token in config.json
```json
{
    "huggingface_token": "your huggingface token"
}
```

1. Builder simulator base model image
```dockerfile
docker build -t aibrix/vllm-simulator:nightly --build-arg SIMULATION=a100 -f Dockerfile .
```

1.b (Optional) Load container image to docker context

> Note: If you are using Docker-Desktop on Mac, Kubernetes shares the local image repository with Docker.
> Therefore, the following command is not necessary. Only kind user need this step.

```shell
kind load docker-image aibrix/vllm-simulator:nightly
```

2. Deploy simulator model image
```shell
kubectl create -k config/simulator

# you can run following command to delete the deployment 
kubectl delete -k config/simulator
```

### Test the metric invocation

1. Get the service endpoint

You have two options to expose the service:

```shell
# Option 1: Port forward the envoy service
kubectl -n envoy-gateway-system port-forward service/envoy-aibrix-system-aibrix-eg-903790dc 8000:80 &

# Option 2: Port forward the model service
kubectl -n default port-forward svc/llama2-7b 8000:8000 &
```

> The default Bearer Token is test-key-1234567890, defined in [api-key-patch.yaml](./config/mock/api-key-patch.yaml)

1. Test model invocation

```shell
curl http://localhost:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer test-key-1234567890" \
  -d '{
     "model": "llama2-7b",
     "messages": [{"role": "user", "content": "Say this is a test!"}],
     "temperature": 0.7
   }'
```

## Mocked vLLM Features

Endpoints are grouped by modality. An endpoint that exists for only one engine is tagged with its name.

### Text Generation
- `/v1/chat/completions` - Chat completions (streaming supported)
- `/v1/completions` - Text completions (streaming supported)
- `/v1/chat/completions/batch` - Batch chat: `messages` is a list of conversations, answered by one non-streaming response with a choice per conversation and the usage summed over all of them; `stream: true`, `n > 1` and beam search are refused (vLLM-Omni)

### Embeddings, Ranking and Scoring
- `/v1/embeddings` - Text embeddings
- `/v1/rerank` - Document reranking
- `/v1/decisions` - Typed choice, score, and yes/no questions about an input (string, object, or array), answered without generation; usage reports prompt tokens only (SGLang)
- `/v1/systemone` - The same decisions in the System One request shape: a `state` (string, object, or array) and a map of `noul`, `choice`, and `score` questions keyed by id; usage reports `input_tokens` and `output_tokens` with no total (SGLang)

### Tokenization and Pooling
- `/tokenize` - Tokenize text (vLLM)
- `/detokenize` - Detokenize tokens (vLLM)
- `/pooling` - Pooling models (embed/classify/score; string, array, or pre-tokenized input) (vLLM)

### Image
- `/v1/images/generations` - Image generation (OpenAI format)
- `/v1/chat/completions` - Image generation/editing (returns base64 image in content array when model name contains image keywords or diffusion params are present)

### Audio
- `/v1/audio/speech` - Text-to-speech (OpenAI + vLLM-Omni voices, and voices uploaded to this pod until they are deleted)
- `/v1/audio/speech` - TTS with vLLM-Omni params (`language`, `instructions`, `task_type`, `ref_audio`, `ref_text`)
- `/v1/audio/speech/batch` - Batch TTS (SGLang-Omni format: shared defaults plus `items`; one JSON response with a base64 `audio_data` result per item, and a bad item becomes an `error` entry inside an HTTP 200)
- `GET /v1/audio/voices` - List the built-in TTS voices (`voices`) and the voices uploaded to this pod (`uploaded_voices`)
- `POST /v1/audio/voices` - Upload a voice (vLLM-Omni format: multipart `audio_sample`, `consent`, `name`, optional `ref_text` and `speaker_description`); re-uploading a name replaces it
- `DELETE /v1/audio/voices/{name}` - Delete an uploaded voice (404 for a name that was not uploaded, built-in voices included). Uploaded voices live in one mock process only, like the video jobs
- `/v1/audio/transcriptions` - Audio transcription
- `/v1/audio/translations` - Audio translation
- `/v1/chat/completions` - Chat with `modalities: ["text", "audio"]` returns mock audio in response

### Video
- `/v1/video/generations` - Video generation (OpenAI/Sora format)
- `/v1/videos` - Video generation (vLLM-Omni/Wan2.2 format, multipart/form-data, synchronous `b64_json` response, supports `input_reference` for I2V)

### Models and LoRA Adapters
- `/v1/models` - List available models
- `/v1/load_lora_adapter` - Load a LoRA adapter (vLLM)
- `/v1/unload_lora_adapter` - Unload a LoRA adapter (vLLM)

### Health and Server Utilities
- `/health` - Health check
- `/ready` - Ready check
- `/ping` - Ping check
- `/load` - Server load metrics (vLLM)
- `/version` - Version info (vLLM)
- `/metrics` - Prometheus metrics (vLLM)


### Elastic EP Endpoints

The mock engine serves the elastic EP state surface that the PodAutoscaler
observes (issue #2288):

- `POST /is_scaling_elastic_ep` - Answers `200 {"is_scaling_elastic_ep": false}` while idle.
- `GET /debug/elastic_ep` - Read the simulated scaling state.
- `POST /debug/elastic_ep` - Drive the simulated scaling state.

While a scaling window is active, every request that is not under `/debug/`
answers the upstream 503 payload
`{"error": "The model is currently scaling. Please try again later."}`,
matching the vLLM elastic EP middleware, which blocks all HTTP requests while
a scaling commit is in flight.

```bash
# Simulate a scaling commit that expires after 5 seconds.
curl -s -X POST http://localhost:8000/debug/elastic_ep \
  -H "Content-Type: application/json" \
  -d '{"scaling": true, "duration_seconds": 5}'

# The probe now answers 503, which the PodAutoscaler records as scaling.
curl -i -X POST http://localhost:8000/is_scaling_elastic_ep

# Hold the window until it is cleared.
curl -s -X POST http://localhost:8000/debug/elastic_ep \
  -H "Content-Type: application/json" \
  -d '{"scaling": true}'
curl -s -X POST http://localhost:8000/debug/elastic_ep \
  -H "Content-Type: application/json" \
  -d '{"scaling": false}'
```

The surface is covered by `test_elastic_ep.py`.


## How to test AIBrix features

### Gateway per-user rate limits

The following example sets a per-user token limit. To limit requests across all users, set [`requestsPerSecond` on the model profile](../../pkg/plugins/gateway/ratelimiter/README.md#per-profile-model-rps).

```shell
# note: not mandatory to create user to access gateway API

kubectl -n aibrix-system port-forward svc/aibrix-metadata-service 8090:8090 &

curl http://localhost:8090/CreateUser \
  -H "Content-Type: application/json" \
  -d '{"name": "your-user-name","tpm": 1000}'
```

Test request
```shell
curl -v http://localhost:8000/v1/chat/completions \
  -H "user: your-user-name" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer test-key-1234567890" \
  -d '{
     "model": "llama2-7b",
     "messages": [{"role": "user", "content": "Say this is a test!"}],
     "temperature": 0.7
   }'
```

### Routing Strategy

valid options: `random`, `least-latency`, `throughput`

```shell
curl -v http://localhost:8000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer test-key-1234567890" \
  -H "routing-strategy: random" \
  -d '{
     "model": "llama2-7b",
     "messages": [{"role": "user", "content": "Say this is a test!"}],
     "temperature": 0.7
   }'
```

### Metrics

In order to facilitate the testing of Metrics, we make the Metrics value returned by
this mocked vllm deployment inversely proportional to the replica.

We scale the deployment to 1 replica firstly.
We can observe that the total value of Metrics is 100.

```shell
kubectl scale deployment llama2-7b --replicas=1
curl http://localhost:8000/metrics
```

```log
# HELP vllm:request_success_total Count of successfully processed requests.
# TYPE vllm:request_success_total counter
vllm:request_success_total{model_name="llama2-7b"} 100.0
# HELP vllm:avg_prompt_throughput_toks_per_s Average prefill throughput in tokens/s.
# TYPE vllm:avg_prompt_throughput_toks_per_s gauge
vllm:avg_prompt_throughput_toks_per_s{model_name="llama2-7b"} 100.0
# HELP vllm:avg_generation_throughput_toks_per_s Average generation throughput in tokens/s.
# TYPE vllm:avg_generation_throughput_toks_per_s gauge
vllm:avg_generation_throughput_toks_per_s{model_name="llama2-7b"} 100.0
```

Then we scale the deployment to 5 replicas.
We can now see that the total value of Metrics becomes 100 / 5 = 20. 
This is beneficial for testing AutoScaling.

```shell
kubectl scale deployment llama2-7b --replicas=5
curl http://localhost:8000/metrics
```

```log
# HELP vllm:request_success_total Count of successfully processed requests.
# TYPE vllm:request_success_total counter
vllm:request_success_total{model_name="llama2-7b"} 20.0
# HELP vllm:avg_prompt_throughput_toks_per_s Average prefill throughput in tokens/s.
# TYPE vllm:avg_prompt_throughput_toks_per_s gauge
vllm:avg_prompt_throughput_toks_per_s{model_name="llama2-7b"} 20.0
# HELP vllm:avg_generation_throughput_toks_per_s Average generation throughput in tokens/s.
# TYPE vllm:avg_generation_throughput_toks_per_s gauge
vllm:avg_generation_throughput_toks_per_s{model_name="llama2-7b"} 20.0
```

#### Update Override Metrics

You can dynamically override specific metric values via the `/set_metrics` endpoint.

### Supported Override Keys

The following keys can be included in the JSON payload to override metrics:

- `total` – base total requests (used to derive other defaults)
- `success_total` → `vllm:request_success_total`
- `prompt_tokens_total` → `vllm:prompt_tokens_total`
- `generation_tokens_total` → `vllm:generation_tokens_total`
- `running` → `vllm:num_requests_running`
- `waiting` → `vllm:num_requests_waiting`
- `swapped` → `vllm:num_requests_swapped`
- `avg_prompt_throughput` → `vllm:avg_prompt_throughput_toks_per_s`
- `avg_generation_throughput` → `vllm:avg_generation_throughput_toks_per_s`
- `kv_cache_usage_perc` → `vllm:kv_cache_usage_perc` (defaults to the GPU value)
- `gpu_cache_usage_perc` → `vllm:gpu_cache_usage_perc`
- `cpu_cache_usage_perc` → `vllm:cpu_cache_usage_perc`
- `model_name` – sets the `model_name` label on all metrics

Cache usage overrides are passed through unchanged. Use fractions from 0 to 1,
where `0.75` means 75%.

> Note: Histogram metrics (e.g., latency, token counts) are randomly generated and cannot be overridden.

### Examples

```bash
# Check current metrics
curl -X GET http://localhost:8000/metrics

# Override GPU cache usage and running requests
curl -X POST http://localhost:8000/set_metrics \
  -H "Content-Type: application/json" \
  -d '{
    "gpu_cache_usage_perc": 0.75,
    "running": 50,
    "waiting": 10,
    "success_total": 200
  }'
