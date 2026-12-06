# Serve SGLang-Omni models through AIBrix

These examples use the same AIBrix Gateway to route transcription, speech,
multimodal chat, and music requests by model name.

| Manifest | Served model name | GPUs per Pod |
| --- | --- | --- |
| [Qwen3-ASR 1.7B](qwen3-asr-1.7b.yaml) | `qwen3-asr` | 1 |
| [Qwen3-TTS 0.6B Base](qwen3-tts-0.6b-base.yaml) | `qwen3-tts` | 1 |
| [Qwen3-Omni 30B-A3B](qwen3-omni-30b-a3b.yaml) | `qwen3-omni` | 2 |
| [MiniMax Music 3](minimax-music3.yaml) | `minimax-music3` | 2 |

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
warms up. The smoke commands use Bash, curl, jq, base64, and FFmpeg.

Qwen3-Omni uses TP=2 for its BF16 thinker and uses a separate talker process
on the second GPU. The example caps the input context at 8192 tokens and
sets explicit KV cache budgets so startup order does not determine memory
allocation. The talker uses Triton MoE, a backend that also works on SM86.
Qwen3-TTS uses its deterministic inference configuration for this hardware.

## Deploy a sample and compare both request paths

Run these commands from the repository root. The table above gives the
`manifest` and `model` values for the other examples. On a
two-GPU cluster, run the single-GPU workloads together and the dual-GPU
workloads separately.

```bash
ns=default
sample=samples/sglang-omni
manifest=qwen3-omni-30b-a3b.yaml
model=qwen3-omni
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

In the original terminal, run the section for your model against the Service
port-forward first. Repeat it with `base=http://127.0.0.1:18888` and
`target=gateway`. If your Gateway requires authentication, add the bearer
token header to the Gateway request.

```bash
base=http://127.0.0.1:18000
target=direct
```

### Qwen3-ASR

Download the fixed audio clip. The transcript should mention cars and a picture.

```bash
curl -fsSL --connect-timeout 10 --max-time 45 'https://raw.githubusercontent.com/sgl-project/sglang-omni/7fc1a31850efbc1138e1895b5a3bcbeecf3a8481/tests/data/query_to_cars.wav' -o "$results/cars.wav"
curl -fsS --max-time 300 "$base/v1/audio/transcriptions" \
  -F model=qwen3-asr -F response_format=json -F "file=@$results/cars.wav" |
  jq -er '.text | select(test("cars.*picture"; "i"))'
```

### Qwen3-TTS

Use the fixed recording and its transcript as the reference. The output should
be a playable 24 kHz mono WAV.

```bash
curl -fsSL --connect-timeout 10 --max-time 45 'https://huggingface.co/datasets/zhaochenyang20/seed-tts-eval-mini/resolve/0df0b57b45253d5a9fa0b0e98846642f235f828e/en/prompt-wavs/common_voice_en_10119832.wav' -o "$results/reference.wav"
{ printf 'data:audio/wav;base64,'; base64 < "$results/reference.wav" | tr -d '\r\n'; } > "$results/reference-data-url.txt"
jq -n --rawfile reference "$results/reference-data-url.txt" '{
  model: "qwen3-tts",
  input: "This is a speech synthesis test for A I Brix.",
  references: [{audio_path: $reference, text: "We asked over twenty different people, and they all said it was his."}],
  response_format: "wav"
}' | curl -fsS --max-time 300 "$base/v1/audio/speech" -H 'Content-Type: application/json' \
  --data-binary @- -o "$results/$target-tts.wav"
```

### Qwen3-Omni

Send a red PNG with a text prompt. The model should describe the color and
return playable speech. The streaming request should deliver text and audio
deltas and end with `data: [DONE]`.

```bash
image='data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAIAAAAlC+aJAAAAb0lEQVR4nO3PAQkAAAyEwO9feoshgnABdLep8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3IPanc8OLDQitxAAAAAElFTkSuQmCC'
jq -n --arg image "$image" '{
  model: "qwen3-omni", messages: [{role: "user", content: "What color is the image?"}],
  images: [$image], modalities: ["text", "audio"], audio: {format: "wav"}, max_tokens: 40
}' > "$results/chat.json"

curl -fsS --max-time 300 "$base/v1/chat/completions" -H 'Content-Type: application/json' \
  --data-binary "@$results/chat.json" -o "$results/$target-chat.json"
jq -er '.choices[0].message.content' "$results/$target-chat.json"
jq -er '.choices[0].message.audio.data' "$results/$target-chat.json" |
  base64 -d > "$results/$target-omni.wav"

jq '.stream = true' "$results/chat.json" |
  curl -fsSN --max-time 300 "$base/v1/chat/completions" -H 'Content-Type: application/json' --data-binary @-
```

### MiniMax Music 3

Send fixed lyrics and a style description. The output should be a nonempty
32 kHz stereo WAV.

```bash
curl -fsS --max-time 300 "$base/v1/audio/speech" -H 'Content-Type: application/json' \
  --data '{
    "model":"minimax-music3",
    "input":"[Verse]\nClouds above, and stars below\nFollow where the evening goes",
    "instructions":"Gentle folk with acoustic guitar",
    "seed":42, "max_new_tokens":100, "response_format":"wav"
  }' -o "$results/$target-music.wav"
```

Use `ffprobe` to inspect the audio properties and `ffmpeg` to verify complete
decoding. Substitute the WAV path for the case you ran.

```bash
wav="$results/$target-music.wav"
ffprobe -v error -select_streams a:0 -show_entries stream=sample_rate,channels,duration "$wav"
ffmpeg -v error -xerror -i "$wav" -f null -
```

### Check media-only chat on an engine that serves it

When qualifying an engine that supports `messages: []` with top-level media,
use the clip from the ASR example. Send the following request directly first,
then through the Gateway. Set `stream` to `true` and repeat to verify SSE.

```bash
{ printf 'data:audio/wav;base64,'; base64 < "$results/cars.wav" | tr -d '\r\n'; } > "$results/audio-data-url.txt"
jq -n --rawfile audio "$results/audio-data-url.txt" '{
  model: "qwen3-omni", messages: [], audios: [$audio], modalities: ["text"], stream: false
}' | curl -sSN -i --max-time 300 "$base/v1/chat/completions" -H 'Content-Type: application/json' --data-binary @-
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
