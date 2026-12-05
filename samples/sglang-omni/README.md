# Serve SGLang-Omni models through AIBrix

These examples use the same AIBrix Gateway to route transcription, speech,
multimodal chat, and music requests by model name.

| Manifest | Served model name | GPUs per Pod | Smoke case |
| --- | --- | --- | --- |
| [Qwen3-ASR 1.7B](qwen3-asr-1.7b.yaml) | `qwen3-asr` | 1 | `asr` |
| [Qwen3-TTS 0.6B Base](qwen3-tts-0.6b-base.yaml) | `qwen3-tts` | 1 | `tts` |
| [Qwen3-Omni 30B-A3B](qwen3-omni-30b-a3b.yaml) | `qwen3-omni` | 2 | `omni` |
| [MiniMax Music 3](minimax-music3.yaml) | `minimax-music3` | 2 | `music` |

## Prepare the cluster

Install AIBrix with its Gateway, and use NVIDIA GPU nodes that advertise
`nvidia.com/gpu`. Both GPUs for a two-GPU Pod must be available on the same node.
The Qwen3 workloads were exercised on RTX A6000 GPUs with 46,068 MiB of memory
per card. Use comparable or larger cards for this profile. The GPU count alone
does not establish the required memory for MiniMax Music 3. Record per-card
memory and peak usage when validating that sample.
[Installation guide](https://aibrix.readthedocs.io/latest/getting_started/installation/installation.html) ·
[MiniMax Music 3 cookbook](https://sgl-project.github.io/sglang-omni/cookbook/minimax_music3.html)

The manifests pin the container image digest, SGLang-Omni package version,
and model snapshot. The image takes about 65 GB unpacked. Allow additional
node disk for weights, installed packages, and compiled kernels. The examples
use `/root/models` on each GPU node to retain those caches between runs. Use
these manifests in a test namespace and allow up to an hour for the startup
probe while the engine installs its dependencies, downloads weights, and
warms up. Python 3.10 or later runs the client smoke tests.

Qwen3-Omni uses TP=2 for its BF16 thinker and uses a separate talker process
on the second GPU. The example caps the input context at 8192 tokens and
sets explicit KV cache budgets so startup order does not determine memory
allocation. The talker uses Triton MoE, a backend that also works on SM86.
Qwen3-TTS uses its deterministic inference configuration for this hardware.

## Deploy a sample and compare both request paths

Run these commands from the repository root. The table above gives the
`manifest`, `model`, and `case` values for the other examples. On a
two-GPU cluster, run the single-GPU workloads together and the dual-GPU
workloads separately.

```bash
ns=default
sample=samples/sglang-omni
manifest=qwen3-omni-30b-a3b.yaml
model=qwen3-omni
case=omni
results="$(mktemp -d)"

kubectl -n "$ns" apply -f "$sample/$manifest"
kubectl -n "$ns" rollout status "deployment/$model" --timeout=90m
kubectl -n "$ns" get endpointslices -l "kubernetes.io/service-name=$model"
```

Open two additional terminals for the port-forwards. In the first, substitute
your model Service and namespace if they differ from the Qwen3-Omni example.
In the second, use the Service matching your AIBrix Gateway. [Gateway access guide](https://aibrix.readthedocs.io/latest/features/gateway-routing/omni.html)

```bash
kubectl -n default port-forward service/qwen3-omni 18000:8000
```

```bash
kubectl -n envoy-gateway-system get svc
kubectl -n envoy-gateway-system port-forward service/envoy-aibrix-system-aibrix-eg-903790dc 18888:80
```

In the original terminal, run the same case against each URL. If your Gateway requires a bearer token,
set `AIBRIX_API_KEY` only for the Gateway invocation.

```bash
python3 "$sample/smoke.py" "$case" --base-url http://127.0.0.1:18000 --output-dir "$results/direct"
python3 "$sample/smoke.py" "$case" --base-url http://127.0.0.1:18888 --output-dir "$results/gateway"
```

The ASR case checks the transcription of a fixed clip. The TTS case uses a
fixed text and a reference recording, then writes a 24 kHz mono WAV. The
Omni case sends a red image with a text prompt and checks the returned text,
non-streaming WAV, and text and audio SSE chunks through the terminal
`[DONE]` event. The music case sends short lyrics, a style description, and
a fixed seed, then checks a nonempty 32 kHz stereo WAV. The script verifies
the audio fixtures against SHA-256 checksums before sending requests.

### Check media-only chat on an engine that serves it

When qualifying an engine version that supports `messages: []` with top-level
media, run `omni-empty` first against the backend and then against the Gateway.

```bash
python3 "$sample/smoke.py" omni-empty --base-url http://127.0.0.1:18000
python3 "$sample/smoke.py" omni-empty --base-url http://127.0.0.1:18888
```

AIBrix accepts an explicit empty messages array with a populated `audios`,
`images`, or `videos` list on the single chat endpoint when each candidate
Pod for the request is labeled `model.aibrix.ai/engine: sglang-omni`.
The Qwen3-Omni example sets this label on its Pods. AIBrix sends these
requests to a Pod from that candidate list. In the
pinned SGLang-Omni 0.2.0 trial, the Qwen3-Omni pipeline returned 500 on the
direct empty-messages audio request. Its streaming form returned an error
event. For that version, use a user message with empty content when the
question is carried by the audio, such as
`"messages": [{"role": "user", "content": ""}]`.

### Clean up after testing

Record the tested AIBrix and engine image digests, model revisions, CUDA
driver, GPU type and memory, and both smoke results. Stop the port-forwards
and remove the resources created for the sample. The node-local model cache
can be reused for the next test.

```bash
kubectl -n "$ns" delete -f "$sample/$manifest"
```
