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

To scale the DiT role on its queue depth, follow the
[DiT autoscaling example](../diffusion-autoscaling/).

## Prepare the node

Use a cluster with StormService and ModelRouter support for the `gateway` field.
The namespace must allow host IPC and read-only hostPath mounts. Use a trusted
node with three available `nvidia.com/gpu` allocations. The 17-frame smoke test
also ran on a single RTX A6000 with NVIDIA device plugin time-slicing enabled
(four shares, three in use). Time-slicing provides no GPU memory isolation.
Adjust or remove `runtimeClassName: nvidia` in each Pod template if your
cluster uses a different runtime setup.

On the GPU node, use the Hugging Face CLI to download the checkpoint into a
writable directory. All three Pods mount it read-only and run offline. If several
nodes are eligible, prepare the same path on each or pin all roles to a prepared node.

```bash
hf download Wan-AI/Wan2.1-T2V-1.3B-Diffusers \
  --revision 0fad780a534b6463e45facd96134c9f345acfa5b \
  --local-dir /data00/models/Wan2.1-T2V-1.3B-Diffusers
```

## Deploy and test

From the repository root, deploy the ConfigMap and StormService
in the default namespace. StormService creates two Services. The workers connect
to `wan-egd-encoder-master:26000` before the encoder is Ready. Only a Ready
encoder receives requests on `wan-egd-encoder-http:8000`.

```bash
SAMPLE=samples/vllm-omni/diffusion-disaggregation
kubectl apply -k "$SAMPLE"
kubectl -n default wait --for=condition=Ready stormservice/wan-egd --timeout=35m
kubectl -n default get pods -l storm-service-name=wan-egd -o wide
kubectl -n default port-forward svc/wan-egd-encoder-http 18000:8000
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

The HTTP entry opts in with `gateway: true`. ModelRouter creates the
`wan-t2v-router` HTTPRoute and a ReferenceGrant scoped to `wan-egd-encoder-http`.
Remove the flag for direct access only. When upgrading, remove the old manual
route and grant using the previous version of `gateway.yaml` before deploying
the new sample. Retire the old Services after the workers switch to the new DNS name.

ModelRouter matches `/v1/videos/sync` exactly with the `model: wan-t2v` header.
This takes precedence over the Gateway's reserved exact path without a model header.
The smoke test sends the header explicitly and exercises synchronous generation.

```bash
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

Stop the port forwards and delete the workload. The controllers remove the generated Services, route and grant.
The model files remain on the node.

```bash
SAMPLE=samples/vllm-omni/diffusion-disaggregation
kubectl delete -k "$SAMPLE"
```
