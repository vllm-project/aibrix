# Serve OneRec with vLLM-GR

Deploy [OneRec-1.7B](https://huggingface.co/OpenOneRec/OneRec-1.7B) as a
single-GPU vLLM-GR server behind AIBrix. The client sends a recommendation
prompt to `POST /v1/completions` and reads the ranked semantic IDs (SIDs) from
`choices[].text`.

## Prerequisites

- An AIBrix cluster with a working gateway and a node that exposes
  `nvidia.com/gpu`. See the [AIBrix quickstart](https://aibrix.readthedocs.io/latest/getting_started/quickstart.html).
- An NVIDIA driver compatible with CUDA 13.0. See the pinned
  [vLLM-GR CUDA installation guide](https://github.com/vllm-project/vllm-gr/blob/v0.34.0/docs/getting_started/installation/gpu.md).
- An image registry accessible from the cluster. The Pod also needs access to
  Hugging Face to download the pinned model snapshot, which is about 4 GiB.
- Bash, curl 7.76 or later, and Python 3 on the client.

This example runs prefill and decode in the same vLLM-GR process with tensor
parallelism set to 1. See the [Beam runtime requirements](https://github.com/vllm-project/vllm-gr/blob/v0.34.0/vllm_gr/config/execution.py#L34-L56).

## Build the CUDA image

Set `GR_IMAGE` to the image you will push to your registry. The image installs
vLLM-GR `v0.34.0`, which pins vLLM `0.34.0`, and applies the matching `--gr`
CLI patch. It keeps the upstream example files for catalog preparation.

```bash
export GR_IMAGE=registry.example.com/vllm-gr:v0.34.0
docker build --platform linux/amd64 -t "$GR_IMAGE" - <<'DOCKERFILE'
FROM docker.io/library/ubuntu:24.04

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
      build-essential ca-certificates git python3-dev python3-venv \
    && rm -rf /var/lib/apt/lists/*

RUN python3 -m venv /opt/gr-env
ENV PATH="/opt/gr-env/bin:${PATH}"
ENV NVIDIA_DRIVER_CAPABILITIES=compute,utility

WORKDIR /opt/vllm-gr
RUN git clone --depth 1 --branch v0.34.0 https://github.com/vllm-project/vllm-gr.git . \
    && VLLM_GR_TARGET_DEVICE=cuda python -m pip install --no-cache-dir -e . \
    && python -m pip check \
    && python tools/packaging/apply_gr_cli_patch.py
DOCKERFILE
docker push "$GR_IMAGE"
```

## Deploy on AIBrix

Run these commands from the AIBrix checkout. The init container downloads the
model and builds the two-SID sample Constraint Table with the model tokenizer.
Both containers mount the Pod-local artifacts at `/artifacts` so the absolute
table path in the generated configuration resolves correctly. A replacement
Pod prepares its own artifacts. The `Recreate` strategy releases the GPU
before starting a replacement on a single-GPU node.

The sample sets `VLLM_USE_FLASHINFER_SAMPLER=0` to avoid a FlashInfer sampler
JIT failure during startup with the vLLM `0.34.0` wheel installation. See
[vLLM issue #72692](https://github.com/vllm-project/vllm/issues/72692).

```bash
sed "s|registry.example.com/vllm-gr:v0.34.0|${GR_IMAGE}|g" \
  samples/vllm-gr/onerec.yaml | kubectl apply -f -
kubectl rollout status deployment/onerec --timeout=20m
```

The Deployment label, Pod label, Service name, served model name, and request
`model` all use `onerec`. AIBrix registers the `/v1/completions` route for that
name. If the Pod is still initializing, inspect the preparation logs with
`kubectl logs deployment/onerec -c prepare-onerec`. After initialization, use
`kubectl logs deployment/onerec -c vllm-gr` for engine startup logs.

## Verify the gateway response

If the gateway is reachable only inside the cluster, forward the Envoy Gateway
Service's HTTP port from a separate terminal. This command uses the Service
from the [AIBrix quickstart](https://aibrix.readthedocs.io/latest/getting_started/quickstart.html).

```bash
kubectl -n envoy-gateway-system port-forward \
  service/envoy-aibrix-system-aibrix-eg-903790dc 8888:80
```

The request below defaults to the forwarded port. To use an existing gateway
endpoint, set `AIBRIX_ENDPOINT` to its base URL, including the scheme and port.
Set `VLLM_API_KEY` if your gateway requires a Bearer token.

```bash
AIBRIX_ENDPOINT=${AIBRIX_ENDPOINT:-http://127.0.0.1:8888}
headers=(-H 'Content-Type: application/json')
if [[ -n "${VLLM_API_KEY:-}" ]]; then
  headers+=(-H "Authorization: Bearer $VLLM_API_KEY")
fi

curl --silent --show-error --fail-with-body --max-time 300 \
  "${headers[@]}" --data-binary @- \
  "${AIBRIX_ENDPOINT%/}/v1/completions" > onerec-result.json <<'JSON' &&
{
  "model": "onerec",
  "prompt": "Recommend the next video.",
  "use_beam_search": true,
  "n": 128,
  "temperature": 0.0,
  "max_tokens": 5,
  "ignore_eos": true,
  "vllm_xargs": {
    "begin_token": "<|sid_begin|>",
    "end_token": "<|sid_end|>"
  }
}
JSON
python3 - onerec-result.json <<'PY'
import json
import sys
from pathlib import Path

response = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
sids = [choice["text"] for choice in response.get("choices", [])]
expected = {
    "<|sid_begin|><s_a_1><s_b_2><s_c_3><|sid_end|>",
    "<|sid_begin|><s_a_1><s_b_2><s_c_4><|sid_end|>",
}
if len(sids) != len(expected) or set(sids) != expected:
    raise SystemExit(f"Unexpected SIDs: {sids!r}")
print("SUCCESS: All 2 generated SIDs exist in the catalog.")
PY
```

The request's `n` sets the beam width. The `choices` array contains the two
SIDs from the sample catalog. Their order can vary with the prompt.

```json
{
  "choices": [
    {"text": "<|sid_begin|><s_a_1><s_b_2><s_c_4><|sid_end|>"},
    {"text": "<|sid_begin|><s_a_1><s_b_2><s_c_3><|sid_end|>"}
  ]
}
```

The verifier checks the SID count and catalog membership. A successful check
prints the following line.

```text
SUCCESS: All 2 generated SIDs exist in the catalog.
```

To isolate the engine from the gateway during troubleshooting, run `kubectl
port-forward svc/onerec 8000:8000` in another terminal and repeat the beam
request against `http://127.0.0.1:8000`.
