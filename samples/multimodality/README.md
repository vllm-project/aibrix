# Multimodal serving with AIBrix

Choose a model, then follow its engine guide to prepare the node and deploy it.
GPU counts are per model Pod. Allow host RAM for weights offloaded from the GPU.

| Task | Engine and model | GPUs | Endpoint |
| --- | --- | ---: | --- |
| Generate or edit images | [SGLang Diffusion – Qwen-Image and Qwen-Image-Edit](../sglang-diffusion/) | 1 | `/v1/images/generations`, `/v1/images/edits` |
| Generate or edit images | [vLLM-Omni – Qwen-Image and Qwen-Image-Edit](../vllm-omni/) | 1 | Same as above |
| Create a video job | [SGLang Diffusion – Wan2.1 T2V](../sglang-diffusion/#generate-a-video) | 1 | `/v1/videos` |
| Stream an MP4 response | [vLLM-Omni – Wan2.1 VACE](../vllm-omni/#generate-a-video) | 1 | `/v1/videos/sync` |
| Ask about an image | [vLLM-Omni – Qwen2.5-Omni](../vllm-omni/#ask-about-an-image) | 2 | `/v1/chat/completions` |
| Transcribe or synthesize speech | [SGLang-Omni – Qwen3-ASR and Qwen3-TTS](../sglang-omni/) | 1 | `/v1/audio/transcriptions`, `/v1/audio/speech` |
| Multimodal chat or music | [SGLang-Omni – Qwen3-Omni and MiniMax Music 3](../sglang-omni/) | 2 | `/v1/chat/completions`, `/v1/audio/speech` |

See also [vLLM vision and audio](vllm/), [xDiT](xDiT/),
[encoder disaggregation](../disaggregation/vllm/) and
[SGLang-Omni autoscaling](../autoscaling/sglang-omni/).

## Multi-stage serving and autoscaling

These vLLM-Omni examples use a Pooled StormService. Each autoscaling overlay
includes its base pipeline and needs a fourth GPU allocation for scale-out.

| Task | Three-stage deployment | Independently scaled role |
| --- | --- | --- |
| Generate speech | [Qwen2.5-Omni-3B](../vllm-omni/stormservice/) | [Talker](../vllm-omni/autoscaling/) |
| Generate video | [Wan2.1-T2V-1.3B](../vllm-omni/diffusion-disaggregation/) | [DiT](../vllm-omni/diffusion-autoscaling/) |

## Compare direct and Gateway requests

Run commands from the repository root in Bash with kubectl, curl, jq, base64
and FFmpeg. Use a test cluster with [AIBrix Gateway](../../website/content/docs/en/features/gateway-routing/omni.mdx)
and NVIDIA GPUs. The examples use the `default` namespace. On clusters that
require an explicit GPU runtime, set `spec.template.spec.runtimeClassName`
to your NVIDIA runtime class before applying the manifest.

Forward the Gateway in another terminal. Adjust the Gateway name if needed.
Include authentication headers if required.

```bash
gateway_service=$(kubectl -n envoy-gateway-system get svc \
  -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg -o name)
kubectl -n envoy-gateway-system port-forward "$gateway_service" 18888:80
```

Use the engine guide to forward the model to port 18000. Run each request
first with `base=http://localhost:18000`, then with
`base=http://localhost:18888`. Keep the same model name for both.
Compare decoded results. Random samples may differ.

## Generate an image

Set `model` using the engine guide. The Gateway selects the backend from
the JSON model field. The response contains base64-encoded image bytes.
Decode them with FFmpeg to produce a PNG even when the engine returns JPEG.

```bash
set -o pipefail
curl -fsS --max-time 600 "$base/v1/images/generations" \
  -H 'Content-Type: application/json' \
  -d "$(jq -n --arg model "$model" '{
    model: $model, size: "1024x1024", n: 1, response_format: "b64_json",
    prompt: "A red lighthouse on a grassy cliff above a blue sea in daylight"
  }')" | jq -er '.data[0].b64_json' | base64 -d > generated.img
ffmpeg -v error -xerror -i generated.img -frames:v 1 -y lighthouse.png
ffprobe -v error -show_entries stream=width,height lighthouse.png
```

Check for a 1024 × 1024 image with a red lighthouse. Keep `lighthouse.png`
for editing. On a single GPU, remove the generation deployment before
starting the edit model.

## Edit an image

Deploy the edit model, update `model` and restart the direct port-forward.
Send the PNG as multipart form data. Let curl set the boundary.

```bash
set -o pipefail
curl -fsS --max-time 600 "$base/v1/images/edits" \
  -F "model=$model" -F image=@lighthouse.png -F response_format=b64_json \
  -F 'prompt=Change the red lighthouse to yellow, keep the blue sea and grassy cliff unchanged.' |
  jq -er '.data[0].b64_json' | base64 -d > edited.img
ffmpeg -v error -xerror -i edited.img -frames:v 1 -y edited.png
```

Open both PNGs. The lighthouse should turn yellow while the sea and cliff
remain recognizable. If the Gateway returns HTTP 400, check the model
form field and the [upload limits](../../website/content/docs/en/features/gateway-routing/omni-image.mdx).
