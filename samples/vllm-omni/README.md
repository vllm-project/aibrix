# vLLM-Omni through AIBrix

| Manifest | Model name | GPUs per Pod | Request |
| --- | --- | ---: | --- |
| [Qwen-Image](qwen-image.yaml) | `vm-qwen-image` | 1 | [Generate an image](../multimodality/#generate-an-image) |
| [Qwen-Image-Edit](qwen-image-edit.yaml) | `vm-qwen-image-edit` | 1 | [Edit an image](../multimodality/#edit-an-image) |
| [Qwen2.5-Omni-7B](qwen2-5-omni-7b.yaml) | `qwen2-5-omni-7b` | 2 | [Ask about an image](#ask-about-an-image) |
| [Wan2.1 VACE](wan2.1-vace-1.3b.yaml) | `wan21-vace-13b` | 1 | [Generate a video](#generate-a-video) |

## Multi-stage serving and autoscaling

Each pipeline starts with three Pods. The KPA examples scale one role from
one to two replicas while the other two roles keep one Pod each.

| Model | Pipeline | Deployment | Autoscaling |
| --- | --- | --- | --- |
| Qwen2.5-Omni-3B | Thinker → Talker → Code2Wav | [Single node](stormservice/) · [Cross-node NIXL](cross-node/) | [Talker KPA](autoscaling/) |
| Wan2.1-T2V-1.3B | Encoder → DiT → VAE | [Disaggregated video generation](diffusion-disaggregation/) | [DiT KPA](diffusion-autoscaling/) |

## Prepare the node

Follow the [Gateway setup](../multimodality/#compare-direct-and-gateway-requests).
Qwen2.5-Omni downloads its weights at startup and needs two GPUs on the
same node. The other deployments mount `/data00/models` from the host.
Use a trusted test node and run only the download command for your model
on each eligible node. Change the host path in the manifest if needed.

```bash
hf download Qwen/Qwen-Image --revision 75e0b4be04f60ec59a75f475837eced720f823b6 \
  --local-dir /data00/models/Qwen-Image
hf download Qwen/Qwen-Image-Edit --revision ac7f9318f633fc4b5778c59367c8128225f1e3de \
  --local-dir /data00/models/Qwen-Image-Edit
hf download Wan-AI/Wan2.1-VACE-1.3B-diffusers \
  --local-dir /data00/models/Wan2.1-VACE-1.3B-diffusers
```

The Qwen image deployments use vLLM-Omni v0.28.0 with layerwise CPU
offload. Each uses a distinct model name so that the
Gateway can distinguish it from [SGLang Diffusion](../sglang-diffusion/).

## Deploy one model

Run these commands from the repository root. Set both variables for the
selected row. Keep the generated PNG when switching to the edit model.

```bash
manifest=samples/vllm-omni/qwen-image.yaml
model=vm-qwen-image
kubectl apply -f "$manifest"
kubectl -n default rollout status "deployment/$model" --timeout=20m
kubectl -n default port-forward "svc/$model" 18000:8000
```

In another terminal set `model` to the same value and `base=http://localhost:18000`.
Run the linked request, then repeat with `base=http://localhost:18888`.

## Ask about an image

Use the red `lighthouse.png` from the generation example, or supply your
own PNG and adapt the question. Expect the answer to mention red.

```bash
base64 < lighthouse.png | tr -d '\n' > lighthouse.b64
jq -n --rawfile data lighthouse.b64 '{
  model: "qwen2-5-omni-7b", modalities: ["text"], max_tokens: 32,
  messages: [{role: "user", content: [
    {type: "image_url", image_url: {url: ("data:image/png;base64," + $data)}},
    {type: "text", text: "What color is the lighthouse? Reply with one word."}
  ]}]
}' | curl -fsS --max-time 300 "$base/v1/chat/completions" \
  -H 'Content-Type: application/json' --data-binary @- |
  jq -er '.choices[0].message.content'
```

If the Gateway reports `BackendNotFound`, check that the manifest created
both the Deployment and the `qwen2-5-omni-7b` Service in `default`.

## Generate a video

This synchronous request returns MP4 bytes. Keep the explicit routing
strategy when calling the Gateway so it selects a model Pod. See the
[video guide](../../website/content/docs/en/features/gateway-routing/omni-video.mdx)
for asynchronous jobs and image inputs.

```bash
curl -fsS --max-time 600 "$base/v1/videos/sync" \
  -H 'routing-strategy: random' -F model=wan21-vace-13b \
  -F 'prompt=A calico cat playing a piano on stage' \
  -F size=832x480 -F num_frames=17 -o cat.mp4
ffprobe -v error -show_entries stream=width,height,nb_frames cat.mp4
ffmpeg -v error -xerror -i cat.mp4 -f null -
```

Expect 17 frames at 832 × 480.

## Clean up

Stop the model port-forward and run `kubectl delete -f "$manifest"` in
the deployment terminal. The host keeps the downloaded model directories.
