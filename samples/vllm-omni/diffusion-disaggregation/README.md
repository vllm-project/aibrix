# Disaggregated Wan text-to-video inference

Run Wan2.1-T2V-1.3B-Diffusers as three Pods in a Pooled StormService.
The encoder hosts the vLLM-Omni API and coordinates the other stages.

| Role | Stage | Output |
| --- | --- | --- |
| encoder | 0 · UMT5 text encoder | Prompt embeddings |
| dit | 1 · Diffusion transformer | Denoised latents |
| vae | 2 · VAE decoder | Video frames |

The [upstream EGD configuration](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/deploy/wan2_2_egd.yaml)
uses the Wan pipeline name `wan2_2_egd`. Each Pod sees its assigned GPU as device
`0`. Pod affinity keeps the stages on one node and `hostIPC: true` lets the
shared-memory connectors transfer data through the host IPC namespace.

## Prepare the node

Use a cluster with AIBrix StormService enabled and a namespace that permits
host IPC and read-only hostPath mounts. Use a trusted node with three available
`nvidia.com/gpu` allocations. The sample also ran on two RTX A6000s with NVIDIA
device plugin time-slicing enabled (two replicas per GPU). Time-slicing shares
GPU memory without isolating it. Adjust or remove `runtimeClassName: nvidia`
in each Pod template if your cluster uses a different runtime setup.

On the GPU node, use the Hugging Face CLI to download the checkpoint into a
writable directory. All three Pods mount it read-only and run offline. If several
nodes are eligible, prepare the same path on each or pin all roles to a prepared node.

```bash
hf download Wan-AI/Wan2.1-T2V-1.3B-Diffusers \
  --revision 0fad780a534b6463e45facd96134c9f345acfa5b \
  --local-dir /data00/models/Wan2.1-T2V-1.3B-Diffusers
```

## Deploy and test

From the repository root, deploy the ConfigMap, two Services and StormService
in the default namespace. The workers connect to `wan-master:26000` before the
encoder is Ready. Only a Ready encoder receives requests on `wan-t2v:8000`.

```bash
SAMPLE=samples/vllm-omni/diffusion-disaggregation
kubectl apply -k "$SAMPLE"
kubectl -n default wait --for=condition=Ready stormservice/wan-egd --timeout=35m
kubectl -n default get pods -l storm-service-name=wan-egd -o wide
kubectl -n default port-forward svc/wan-t2v 18000:8000
```

In another terminal, run the smoke test with Bash, curl and ffprobe.
It posts a short prompt to `/v1/videos/sync` and checks for 17 decoded frames.
The six denoising steps keep this check short. Increase the step count for quality.

```bash
SAMPLE=samples/vllm-omni/diffusion-disaggregation
bash "$SAMPLE/smoke.sh" http://127.0.0.1:18000 direct.mp4
kubectl -n default logs -l storm-service-name=wan-egd,role-name=encoder -c omni --tail=200 | grep OmniTiming
```

## Optional AIBrix Gateway

StormService needs an explicit model route. The optional manifest attaches an
HTTPRoute to `aibrix-system/aibrix-eg` and grants it access to the `wan-t2v`
Service in `default`. It assumes the standard AIBrix video routes and Gateway
plugin are installed. Keep the model name `wan-t2v` consistent across the request,
encoder labels, served model name and route match.

Use an exact match for `/v1/videos/sync`. The Gateway already has an exact
reserved route for that path. A model route with only a `/v1/videos` prefix
can leave the request on the reserved backend and return HTTP 502. This
example covers synchronous video generation only.

```bash
kubectl apply -f "$SAMPLE/gateway.yaml"
kubectl -n aibrix-system describe httproute wan-t2v-router
selector='gateway.envoyproxy.io/owning-gateway-name=aibrix-eg,gateway.envoyproxy.io/owning-gateway-namespace=aibrix-system'
proxy=$(kubectl -n envoy-gateway-system get svc -l "$selector" -o jsonpath='{.items[0].metadata.name}')
kubectl -n envoy-gateway-system port-forward "svc/$proxy" 18888:80
```

Check that the route reports both `Accepted=True` and `ResolvedRefs=True`.
In another terminal, set `AIBRIX_API_KEY` if authentication is required and run the smoke test.

```bash
bash samples/vllm-omni/diffusion-disaggregation/smoke.sh http://127.0.0.1:18888 gateway.mp4
```

## Clean up

Stop the port forwards. Delete the route if you installed it, then delete the workload.
The model files remain on the node.

```bash
SAMPLE=samples/vllm-omni/diffusion-disaggregation
kubectl delete -f "$SAMPLE/gateway.yaml" --ignore-not-found
kubectl delete -k "$SAMPLE"
```
