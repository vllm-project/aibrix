# SGLang Diffusion through AIBrix

These single-GPU examples use SGLang Diffusion for image and video generation.
For speech and multimodal chat, see [SGLang-Omni](../sglang-omni/).

| Manifest | Model name | Request |
| --- | --- | --- |
| [Qwen-Image](qwen-image.yaml) | `qwen-image` | [Generate an image](../multimodality/#generate-an-image) |
| [Qwen-Image-Edit](qwen-image-edit.yaml) | `qwen-image-edit` | [Edit an image](../multimodality/#edit-an-image) |
| [Wan2.1 T2V](wan2.1-t2v-1.3b.yaml) | `wan21-t2v-13b` | [Generate a video](#generate-a-video) |

To scale independent Wan video servers on their queue depth, see the [KPA example](autoscaling/).

## Deploy one model

Follow the [Gateway setup](../multimodality/#compare-direct-and-gateway-requests).
The node needs access to Hugging Face and space under `/root/models` for
the weight cache. SGLang can offload model layers to host memory when
GPU memory is limited.

Set both variables for the selected row. For editing, keep the PNG from
the generation example and switch to `qwen-image-edit.yaml` and `qwen-image-edit`.

```bash
manifest=samples/sglang-diffusion/qwen-image.yaml
model=qwen-image
kubectl apply -f "$manifest"
kubectl -n default rollout status "deployment/$model" --timeout=20m
kubectl -n default port-forward "svc/$model" 18000:30000
```

In another terminal set `model` to the same value and `base=http://localhost:18000`.
Run the linked request, then repeat with `base=http://localhost:18888`.

## Generate a video

Deploy `wan2.1-t2v-1.3b.yaml` with model `wan21-t2v-13b`. Run this block
in Bash. Keep the same base URL for the entire job. Gateway job IDs are
specific to that Gateway.

```bash
(
  set -euo pipefail
  job=$(curl -fsS --max-time 180 "$base/v1/videos" \
    -F model=wan21-t2v-13b -F size=832x480 \
    -F 'prompt=A calico cat playing a piano on stage' | jq -er '.id')
  url="$base/v1/videos/$job"
  echo "$url"
  deadline=$((SECONDS + 900))
  while true; do
    status=$(curl -fsS --max-time 30 "$url" | jq -er '.status')
    case "$status" in
      completed) break ;;
      failed|cancelled|canceled) echo "$status" >&2; exit 1 ;;
    esac
    if (( SECONDS >= deadline )); then echo "Timed out waiting for $job" >&2; exit 1; fi
    sleep 5
  done
  curl -fsS --max-time 120 "$url/content" -o cat.mp4
  ffmpeg -v error -xerror -i cat.mp4 -f null -
  curl -fsS -X DELETE "$url"
  test "$(curl -sS -o /dev/null -w '%{http_code}' "$url")" = 404
)
```

Expect a playable 832 × 480 MP4. If the block exits early, inspect the
printed URL and delete the job when finished.

## Clean up

Stop the model port-forward and run `kubectl delete -f "$manifest"` in
the deployment terminal. This leaves cached weights on the node.
