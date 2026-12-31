# Standalone TEPD with llm-d Linked Router

AIBrix StormService manages four vLLM roles for Qwen2.5-VL-3B-Instruct.
The CPU renderer handles tokenization (T). The encoder (E) shares image
features with prefill (P) through a local directory. Decode (D) receives
the KV cache through NIXL. The [Linked Router](https://github.com/llm-d/llm-d-router/tree/cfcc766062cb5a541e96f10b71826fec63c3872f/config/charts)
runs its own endpoint picker and exposes an OpenAI-compatible endpoint.
Skip the parent guide's gateway installation. This example needs no
Gateway API resources, InferencePool or separate endpoint picker.

## Architecture

```mermaid
flowchart TD
    Client[OpenAI client] --> Service[llm-d-router Service on port 8080]
    Service --> Router[Linked Router with embedded endpoint picker]
    subgraph StormService["StormService tepd-probe"]
        T[Tokenizer on CPU]
        E[Encoder on GPU 0]
        P[Prefill on GPU 0]
        D[Decode on GPU 0]
    end
    Router -->|tepd-render Service| T
    Router -->|Selected Pod| E
    Router -->|Selected Pod| P
    Router -->|Selected Pod| D
    E -.->|Shared encoder cache| P
    P -.->|NIXL KV transfer| D
```

| File | Purpose |
| --- | --- |
| [stormservice.yaml](stormservice.yaml) | Defines the four roles and the internal `tepd-render` Service. The controller creates the RoleSet and its Pods. |
| [router-config.yaml](router-config.yaml) | Configures the pipeline, cache connectors and endpoint selection by StormService and role labels. |
| [router.yaml](router.yaml) | Runs Linked Router and exposes its HTTP endpoint through the `llm-d-router` ClusterIP Service. |
| [rbac.yaml](rbac.yaml) | Grants the router's ServiceAccount read access to discovery resources in the default namespace. |
| [kustomization.yaml](kustomization.yaml) | Combines the manifests and generates the ConfigMap from `router-config.yaml`. |

## Prepare one dedicated node

Use a single-node test cluster with the AIBrix StormService controller and
orchestration CRDs installed. The sample uses the default namespace and
the NVIDIA runtime class named `nvidia`. Three pods share GPU 0 through
`NVIDIA_VISIBLE_DEVICES` without reserving GPU resources. Use an isolated
node where this is allowed. The sample was tested on an A100 40 GB with
vLLM v0.31.0 and a digest-pinned development build of Linked Router.

On the node, use the Hugging Face CLI to populate the offline cache.
The model revision and the local `main` reference must agree.

```bash
revision=66285546d2b821cf421d4f5eb2576359d3770cd3
cache=/var/lib/aibrix/tepd/hf/hub
sudo install -d -o "$(id -u)" -g "$(id -g)" "$cache"
hf download Qwen/Qwen2.5-VL-3B-Instruct --revision "$revision" --cache-dir "$cache"
refs="$cache/models--Qwen--Qwen2.5-VL-3B-Instruct/refs"
mkdir -p "$refs"
printf %s "$revision" > "$refs/main"
```

## Deploy

Run from this directory. Kustomize generates the router ConfigMap.
Wait for all four role pods and the router to show `1/1` before forwarding.

```bash
kubectl -n default apply -k .
kubectl -n default rollout status deployment/llm-d-router
kubectl -n default get stormservice,roleset,pods,svc
kubectl -n default port-forward svc/llm-d-router 8080:8080
```

### Expected Pods

A single replica creates four role Pods plus one router Pod in the default
namespace. Generated suffixes and startup times vary. If the router becomes
ready first, wait for all four workers and check that
`kubectl -n default get endpoints llm-d-router` lists an address on port 8080.

```text
NAME                                          READY   STATUS    RESTARTS   AGE
llm-d-router-8fb66b749-nsds2                  1/1     Running   0          6m
tepd-probe-roleset-l44m8-decode-78d784-0      1/1     Running   0          12m
tepd-probe-roleset-l44m8-encode-558cf5-0      1/1     Running   0          12m
tepd-probe-roleset-l44m8-prefill-56fc97-0     1/1     Running   0          12m
tepd-probe-roleset-l44m8-tokenizer-5c886f-0   1/1     Running   0          12m
```

## Request flow

The client sends one request. For a multimodal prompt the router dispatches
the image work before prefill. Text-only requests skip image encoding.

```mermaid
sequenceDiagram
    participant C as Client
    participant R as Linked Router
    participant T as Renderer
    participant E as Encoder
    participant P as Prefill
    participant D as Decode
    C->>R: POST /v1/chat/completions
    R->>T: POST /v1/chat/completions/render
    T-->>R: Token IDs and optional multimodal features
    opt Image input
        R->>E: POST /inference/v1/generate
        E->>E: Write features to shared storage
        E-->>R: Encoding complete
    end
    R->>P: POST /inference/v1/generate
    opt Image input
        P->>P: Look up shared encoder cache
    end
    P-->>R: KV transfer parameters
    R->>D: POST /v1/chat/completions
    P-->>D: KV cache via NIXL
    D-->>R: Completion or SSE stream
    R-->>C: OpenAI-compatible response
```

## Send requests

In another terminal, first check text generation.

```bash
curl -sS http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-vl-3b","messages":[{"role":"user","content":"Reply only with the word apple."}],"temperature":0,"max_tokens":16}'
```

To exercise the encoder and streaming, use Python 3 and Pillow to generate
a red image locally. Expect a red color description followed by `[DONE]`.

```bash
python3 - <<'PY' | curl -sSN http://localhost:8080/v1/chat/completions -H 'Content-Type: application/json' --data-binary @-
import base64, io, json
from PIL import Image

buf = io.BytesIO()
Image.new("RGB", (336, 336), "red").save(buf, format="PNG")
url = "data:image/png;base64," + base64.b64encode(buf.getvalue()).decode()
content = [
    {"type": "image_url", "image_url": {"url": url}},
    {"type": "text", "text": "What color is this image? One word."},
]
print(json.dumps({"model": "qwen2.5-vl-3b", "stream": True, "max_tokens": 16,
                  "messages": [{"role": "user", "content": content}]}))
PY
```

Check `kubectl -n default logs deployment/llm-d-router` for pipeline timings.
Decode uses the chat completions endpoint, so the flow does not guarantee
that tokenization happens only once. Keep this unauthenticated service
on a trusted test network.

## Verify cache transfers

Run the following checks before and after sending the image request.
Use a new image (for example, change `"red"` to `"green"`) to avoid reusing
an existing cache entry. Keep the cluster idle during the comparison.

### Encoder cache (EC)

List the most recently modified cache files from both containers.

```bash
for role in encode prefill; do
  pod=$(kubectl -n default get pods -l "storm-service-name=tepd-probe,role-name=$role" -o name)
  echo "$pod"
  kubectl -n default exec "$pod" -- sh -c 'find /ec-cache -name encoder_cache.safetensors -printf "%T@ %s %p\n" | sort -nr | head -3'
done
```

Look for the same new path and nonzero size on both sides. This confirms
that prefill can see the encoder output. File visibility alone cannot prove
a cache hit. If the lists differ, check the two `/ec-cache` mounts and
verify that both Pods run on the same node.

### KV cache (NIXL)

Read the cumulative transfer metrics directly from the decode Pod.

```bash
decode=$(kubectl -n default get pods -l storm-service-name=tepd-probe,role-name=decode -o name)
kubectl -n default exec "$decode" -- python3 -c '
from urllib.request import urlopen
for line in urlopen("http://127.0.0.1:8000/metrics", timeout=5):
    if line.startswith((b"vllm:nixl_bytes_transferred_count{",
                        b"vllm:nixl_bytes_transferred_sum{",
                        b"vllm:nixl_num_failed_transfers_total{")):
        print(line.decode().strip())
'
```

Allow a few seconds for metrics to update. The transfer count and byte sum
should increase while the failed transfer count stays unchanged. Counters
can be absent before the first transfer and reset when the worker restarts.
If transfers fail, check the prefill and decode logs for NIXL errors and
verify Pod-to-Pod connectivity on the configured side channel (TCP 5558).

## Clean up

Stop the port forward and run `kubectl -n default delete -k .`.
The model and encoder caches remain on the node under `/var/lib/aibrix/tepd`.
