# Prefill/Decode Disaggregation with AIBrix and SGLang on Hygon BW1000

This guide uses DeepSeek-V4-Flash to demonstrate prefill/decode (PD) disaggregation across two Kubernetes nodes. **The AIBrix gateway selects both SGLang workers and coordinates each OpenAI-compatible chat request.** The prefill worker processes the prompt, and the decode worker generates the response. SGLang transfers the KV cache between them using Mooncake. No separate SGLang Router is required.

This text-only smoke test checks that AIBrix routes both non-streaming and streaming requests to the pair and that the model returns the expected answers. It does not measure throughput or latency.

## Tested configuration

| Component | Configuration |
| --- | --- |
| Kubernetes | v1.32.8, Linux, containerd |
| AIBrix | v0.8.0 gateway plugins with Envoy Gateway |
| Prefill | One node, 8 × Hygon BW1000 (64 GiB per device), TP 8, EP 8 |
| Decode | A second node with the same hardware, TP 8, EP 8 |
| HCU driver | `6.4.2-V2.1.0` on both workers |
| Runtime | Hygon build of SGLang 0.5.18, DTK 26.04, PyTorch 2.11.0, Python 3.10 |
| Kernel and transfer packages | `sglang-kernel` 0.4.6.post1, `mooncake-transfer-engine` 0.3.13.post1 (DTK builds) |
| Model | DeepSeek-V4-Flash-Channel-INT8-w8a8, 46 weight shards, per-channel INT8 weights and dynamic per-token INT8 activations |
| Attention and cache | `dsv4`, FP8 E4M3 KV cache, page size 256, context length 32,768 |
| Client | `curl` or Python 3 on a host with access to the Envoy Service |

## 1. Check prerequisites

- Install [AIBrix](../../../../docs/source/getting_started/quickstart.rst) with the gateway enabled. Check that the gateway watches the test namespace and supports the [SGLang PD routing protocol](../../../../docs/source/features/gateway-routing/pd-disaggregation.rst). No change to the cluster-wide routing strategy is required.
- Obtain access to the [DeepSeek-V4-Flash-Channel-INT8-w8a8 checkpoint](https://www.modelscope.cn/models/hygon/DeepSeek-V4-Flash-Channel-INT8-w8a8). Download the complete revision to the same absolute path on both nodes. With shared storage, download it once. The tested snapshot contained 54 files (294.36 GB), including 46 `.safetensors` shards. Verify file sizes and SHA-256 hashes against the ModelScope manifest before starting the offline workers.
- Install [HAMi](https://github.com/Project-HAMi/HAMi), the [Hygon HCU device plugin](https://github.com/HYGON-AI/k8s-hcu-device-plugin) and an RDMA shared device plugin. Confirm that both nodes can pull the image and expose the HCU driver and RDMA devices to the Pods.
- Use two idle nodes that allow `hostNetwork` and a read-only model `hostPath`. Reserve TCP 8080 on both nodes and TCP 8998 on prefill. The gateway must reach the workers. The workers must also reach each other over the bootstrap and Mooncake data paths, including any dynamically allocated ports required by your transport. Restrict these interfaces to trusted networks.
- Run the commands in one Bash session with `kubectl` access. If the client cannot reach the cluster network, use port forwarding in step 4.

The tested cluster used the following resource requests **per Pod**. Check your plugin settings and adjust the resource names and units in both `requests` and `limits` in step 2. The virtual device quota alone does not indicate the physical card count.

| Resource | Value | Meaning in the tested cluster |
| --- | ---: | --- |
| `hygon.com/hcunum` | 8 | Eight HCUs per Pod |
| `hygon.com/hcucores` | 100 | 100% of each HCU’s compute capacity |
| `hygon.com/hcumem` | 65520 | 65,520 MiB of memory per HCU |
| `rdma/rdma_shared_devices_a` | 1 | One allocation from the RDMA shared device plugin |

Check the cluster context, node labels and gateway services.

```bash
kubectl config current-context
kubectl get nodes -o wide -L kubernetes.io/hostname
kubectl -n aibrix-system get deploy aibrix-gateway-plugins
kubectl -n envoy-gateway-system get svc
```

Choose a new namespace and an unused model name. Set `P_NODE` and `D_NODE` to the `kubernetes.io/hostname` label values of two different nodes. Set `MODEL_DIR` to the absolute path of the model directory on both hosts.

```bash
NS=dsv4-flash-pd
MODEL=dsv4-flash-pd
P_NODE=replace-with-prefill-hostname
D_NODE=replace-with-decode-hostname
IMAGE=harbor.sourcefind.cn:5443/hcu/admin/base/sglang:0.5.18-ubuntu22.04-dtk26041-py3.10
MODEL_DIR=/path/to/DeepSeek-V4-Flash-Channel-INT8-w8a8
P_IB=shca_0,shca_1,shca_2,shca_3
D_IB=shca_0,shca_1,shca_2,shca_3
```

Check the model name before deploying. If the command lists any resources, choose a different `MODEL` and repeat the check.

```bash
kubectl get pods,svc -A -l "model.aibrix.ai/name=$MODEL"
```

On each worker host, run `ibstat` and `ls /dev/infiniband` and check the model directory. Replace the example `P_IB` and `D_IB` lists with the active devices on each node. After startup, confirm that the devices are visible inside the Pods. An active link alone does not prove that a transfer uses RDMA.

## 2. Start one prefill and one decode worker

The following function renders one Pod per role. The downward API supplies the node IP because the Pods use host networking. The model is mounted read-only and each worker gets its own memory-backed `/dev/shm`. These standalone Pods are for a smoke test; they do not provide automatic recovery.

```bash
render_worker() {
  local role=$1 node=$2 devices=$3 extra='' bootstrap=''
  case "$role" in
    prefill) bootstrap='        - {name: bootstrap, containerPort: 8998, hostPort: 8998}' ;;
    decode) extra='--disable-radix-cache' ;;
    *) return 1 ;;
  esac
  cat <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${role}
  namespace: ${NS}
  labels:
    app: ${MODEL}
spec:
  schedulerName: hami-scheduler
  nodeSelector:
    kubernetes.io/hostname: "${node}"
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: sglang
      image: "${IMAGE}"
      imagePullPolicy: IfNotPresent
      ports:
        - {name: http, containerPort: 8080, hostPort: 8080}
${bootstrap}
      env:
        - name: IP
          valueFrom:
            fieldRef:
              apiVersion: v1
              fieldPath: status.hostIP
        - name: ROCSHMEM_ALLOWED_IBV_DEVICES
          value: "${devices}"
      command: ["bash", "-lc"]
      args:
        - |
          set -eo pipefail
          export HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 PYTHONUNBUFFERED=1
          export HSA_USE_SVM=0 HSA_ENABLE_COREDUMP=0 HSA_KERNARG_POOL_SIZE=8388608
          export ROC_AQL_QUEUE_SIZE=131072 HIP_KERNEL_EVENT_SYSTENFENCE=1
          export HIP_KERNEL_BATCH_CEILING=100 GPU_FORCE_BLIT_COPY_SIZE=16
          export GLIBC_TUNABLES=glibc.rtld.optional_static_tls=0x40000
          export USE_DCU_CUSTOM_ALLREDUCE=0 SGLANG_USE_AITER_AR=0
          export SGLANG_ROCM_USE_AITER_MOE=0 SGLANG_CUSTOM_ALLREDUCE_INPUT_FENCE=thread0
          export ALLREDUCE_STREAM_WITH_COMPUTE=1 SGLANG_CHUNKED_PREFIX_CACHE_THRESHOLD=0
          export SGLANG_USE_LIGHTOP=1 W8A8_SUPPORT_METHODS=3 SGLANG_KVALLOC_KERNEL=1
          export SGLANG_HCU_SPEC_ASYNC_SCHEDULING=1 SGLANG_OPT_DEEPGEMM_HC_PRENORM=0
          ulimit -s 67108864
          cd /opt
          python3 -c 'import torch, mooncake.engine; print("visible HCU", torch.cuda.device_count()); assert torch.cuda.device_count() == 8'
          args=(
            --model-path /models/DeepSeek-V4-Flash-Channel-INT8-w8a8
            --host "\${IP}" --port 8080 --served-model-name "${MODEL}"
            --tp-size 8 --ep-size 8 --quantization w8a8_int8
            --attention-backend dsv4 --kv-cache-dtype fp8_e4m3 --page-size 256
            --context-length 32768 --chunked-prefill-size 8192 --max-prefill-tokens 8192
            --max-running-requests 4 --mem-fraction-static 0.88
            --disable-shared-experts-fusion --disable-chunked-prefix-cache
            --disable-cuda-graph --enable-metrics --log-requests
            --disaggregation-transfer-backend mooncake
            --disaggregation-ib-device "\${ROCSHMEM_ALLOWED_IBV_DEVICES}"
            --disaggregation-mode ${role} ${extra}
          )
          exec python3 -m sglang.launch_server "\${args[@]}"
      readinessProbe:
        httpGet: {path: /health, port: 8080}
        periodSeconds: 15
        timeoutSeconds: 10
      resources:
        requests:
          cpu: "32"
          memory: 256Gi
          hygon.com/hcunum: "8"
          hygon.com/hcucores: "100"
          hygon.com/hcumem: "65520"
          rdma/rdma_shared_devices_a: "1"
        limits:
          cpu: "64"
          memory: 512Gi
          hygon.com/hcunum: "8"
          hygon.com/hcucores: "100"
          hygon.com/hcumem: "65520"
          rdma/rdma_shared_devices_a: "1"
      volumeMounts:
        - {name: model, mountPath: /models/DeepSeek-V4-Flash-Channel-INT8-w8a8, readOnly: true}
        - {name: shm, mountPath: /dev/shm}
  volumes:
    - name: model
      hostPath: {path: "${MODEL_DIR}", type: Directory}
    - name: shm
      emptyDir: {medium: Memory, sizeLimit: 64Gi}
YAML
}
```

The startup check imports PyTorch and Mooncake and requires eight visible devices. Only the decode worker uses `--disable-radix-cache`. Use synthetic prompts because `--log-requests` can expose request content.

Create the namespace only for this test. Stop if it already exists or if either Pod fails admission.

```bash
test "$P_NODE" != "$D_NODE" &&
  kubectl create namespace "$NS" &&
  render_worker prefill "$P_NODE" "$P_IB" | kubectl create -f - &&
  render_worker decode "$D_NODE" "$D_IB" | kubectl create -f -
```

Wait for both Pods to report `1/1` Ready. A `Running` Pod can still be loading weights or compiling kernels. The readiness probe may report `connection refused` before the server starts listening, then HTTP 503 during warm-up. Check `kubectl logs` for progress before treating these events as failures.

Both Pods became Ready about 16 minutes after creation. This excludes downloading the weights and pulling the image, which was already cached on both nodes.

```bash
kubectl -n "$NS" get pods -o wide
kubectl -n "$NS" wait --for=condition=Ready pod/prefill pod/decode --timeout=45m
for role in prefill decode; do
  kubectl -n "$NS" exec "$role" -- ls /dev/infiniband
  kubectl -n "$NS" exec "$role" -- bash -lc 'python3 -c "import torch, mooncake.engine; print(torch.cuda.device_count())"'
  kubectl -n "$NS" logs "$role" --tail=10
done
```

Check that the Pods have different node IPs, each reports eight devices, and both engines finish disaggregation warm-up. Do not register an unhealthy worker.

## 3. Register the pair with AIBrix

Both Pods must share the model name and `roleset-name`. The `role-name` labels distinguish the two phases. The gateway uses `model.aibrix.ai/engine=sglang` to select the bootstrap protocol. The tested prefill worker used the default bootstrap port, 8998.

```bash
for role in prefill decode; do
  kubectl -n "$NS" label pod "$role" \
    model.aibrix.ai/name="$MODEL" model.aibrix.ai/port=8080 \
    model.aibrix.ai/engine=sglang role-name="$role" roleset-name="$MODEL"
done
kubectl -n "$NS" get pods -L role-name,roleset-name,model.aibrix.ai/engine
```

## 4. Send two requests through the gateway

From the Services listed in step 1, choose the Envoy data plane Service that exposes port 80 for the AIBrix gateway. Replace `GATEWAY_SVC` below with its name. Send requests to this Service, avoiding direct requests to the workers on port 8080. The ClusterIP can be reachable while the external load balancer is pending.

```bash
GATEWAY_SVC=replace-with-envoy-service-name
GATEWAY_IP=$(kubectl -n envoy-gateway-system get svc "$GATEWAY_SVC" -o jsonpath='{.spec.clusterIP}')
BASE_URL="http://${GATEWAY_IP}:80"
```

If the machine running `curl` cannot reach the ClusterIP, run `kubectl -n envoy-gateway-system port-forward service/NAME 8888:80` in another terminal, replacing `NAME` with the Service name. Set `BASE_URL=http://127.0.0.1:8888` in the original shell.

Send a non-streaming request. The `routing-strategy: pd` header enables PD routing for this request only. Expect HTTP 200 and `42` in `choices[0].message.content`.

```bash
curl --noproxy '*' -sS -i --max-time 120 "$BASE_URL/v1/chat/completions" \
  -H 'Content-Type: application/json' -H 'routing-strategy: pd' \
  --data-binary @- <<JSON
{
  "model": "$MODEL",
  "messages": [{"role": "user", "content": "What is 17 + 25? Reply with the number only."}],
  "temperature": 0,
  "max_tokens": 128,
  "stream": false,
  "chat_template_kwargs": {"thinking": false, "enable_thinking": false}
}
JSON
```

Send a streaming request. Expect HTTP 200, `37` after joining the content deltas, and a final `data: [DONE]` event. Both responses should include `routing-strategy: pd`, `prefill-target-pod: prefill` and `target-pod: decode`.

```bash
curl --noproxy '*' -sS -i -N --max-time 120 "$BASE_URL/v1/chat/completions" \
  -H 'Content-Type: application/json' -H 'routing-strategy: pd' \
  --data-binary @- <<JSON
{
  "model": "$MODEL",
  "messages": [{"role": "user", "content": "What is 21 + 16? Reply with the number only."}],
  "temperature": 0,
  "max_tokens": 128,
  "stream": true,
  "chat_template_kwargs": {"thinking": false, "enable_thinking": false}
}
JSON
```

## 5. Clean up

Stop any port-forward you started. To keep the service running, skip the remaining commands. Otherwise, verify that the namespace and Pods belong to this test.

```bash
kubectl -n "$NS" get pod prefill decode -o wide -L model.aibrix.ai/name,role-name
```

Delete the two test Pods to release all 16 HCUs. This leaves AIBrix, the namespace and the model files in place.

```bash
kubectl -n "$NS" delete pod prefill decode
```

**Optional:** Delete the namespace only if you created it exclusively for this test and have confirmed that no other resources need to be retained. This removes all remaining resources in the namespace.

```bash
kubectl delete namespace "$NS"
```
