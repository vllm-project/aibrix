# Model-serving signals for vLLM and SGLang

This opt-in sample collects queue depth and time to first token (TTFT) from
both engines using the upstream [model-serving-signals exporter](https://github.com/kubernetes-sigs/model-serving-signals).
Each model pod runs one exporter sidecar. The sidecar reads the engine's local
`/metrics` endpoint and serves the standard signals on port `9464`. The PD
examples use the same exporter in each prefill and decode pod and exercise
AIBrix Gateway routing between the roles.

## Install the prerequisites

Use a Kubernetes cluster with at least one available NVIDIA GPU, a working GPU
runtime, the [NVIDIA device plugin](https://github.com/NVIDIA/k8s-device-plugin),
and network access to the image registries and Hugging Face. Running both
engines at once or running a prefill/decode example requires two GPUs.
Both engines use `Qwen/Qwen2.5-0.5B-Instruct` at a fixed model revision. The
examples were validated on two A100 40 GB GPUs, and the sequential monitoring
workflow was also validated on one NVIDIA A10. The manifests pin the image
digests for vLLM `v0.34.0`, SGLang `v0.5.23-cu130`, and exporter `v0.0.0`.

If your cluster needs a named GPU RuntimeClass, set `runtimeClassName` in each
Deployment or StormService role's Pod template to the runtime class provided by
your cluster, such as `nvidia` on K3s.

Install Prometheus and the `ServiceMonitor` CRD if your cluster does not already
have them.

```bash
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm repo update
helm upgrade --install prometheus prometheus-community/kube-prometheus-stack \
  --version 94.3.0 --namespace prometheus --create-namespace --wait
```

The sample monitor uses `release: prometheus`. If you use another Helm release
or a custom Prometheus instance, set that label to match its
`serviceMonitorSelector` and ensure its `serviceMonitorNamespaceSelector`
includes the namespace that contains the `ServiceMonitor`.

Apply the monitor in the same namespace as the sample's metrics Services. If
you place it in a different namespace, set `spec.namespaceSelector.matchNames`
on the `ServiceMonitor` to include the sample namespace.

Run these commands in Bash from the repository root for either example.

```bash
ns=model-serving-signals
sample=samples/observability/model-serving-signals
kubectl create namespace "$ns"
kubectl -n "$ns" apply -f "$sample/service-monitor.yaml"
```

## Run the monitoring example

Each Deployment uses one GPU. On a one-GPU cluster, start with
`engines=(vllm)` and switch to SGLang after collecting the vLLM results.

```bash
engines=(vllm sglang)  # Use engines=(vllm) for a one-GPU cluster.
for engine in "${engines[@]}"; do
  kubectl -n "$ns" apply -f "$sample/$engine.yaml"
done
for engine in "${engines[@]}"; do
  kubectl -n "$ns" rollout status "deployment/qwen-signals-$engine" --timeout=10m
done
```

In separate terminals, forward Prometheus and the inference Service for each
running engine.

```bash
kubectl -n model-serving-signals port-forward svc/qwen-signals-vllm 18010:8000
kubectl -n model-serving-signals port-forward svc/qwen-signals-sglang 18011:8000
kubectl -n prometheus port-forward svc/prometheus-operated 9090:9090
```

Open the Prometheus **Targets** page at `http://localhost:9090/targets`. Confirm
that the exporter target for each running engine is `UP`. The `ServiceMonitor`
copies `serving_engine` and `serving_role` from each metrics Service. The
queries below show one series for each engine running in unified mode.

```promql
sum by (serving_engine) (
  gen_ai_server_request_queued{namespace="model-serving-signals", serving_role="unified"}
)
```

```promql
histogram_quantile(
  0.95,
  sum by (serving_engine, le) (
    rate(gen_ai_server_time_to_first_token_seconds_bucket{
      namespace="model-serving-signals", serving_role="unified"
    }[2m])
  )
)
```

The queue is measured in requests. TTFT is a histogram measured in seconds.
Both engines expose the same `le` boundaries in this example.

```text
0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75, 1,
2.5, 5, 7.5, 10, 20, 40, 80, 160, 640, 2560, +Inf
```

With the selected inference port-forwards open, use Python 3 to drive 12
concurrent requests per engine for about 40 seconds. The Deployments limit
each engine to two running requests so the queue is visible across scrapes.
The script retries transient request errors up to twice within the load window.
An unrecovered error fails the run.

```bash
python3 - "${engines[@]}" <<'PY'
import concurrent.futures
import json
import sys
import time
import urllib.error
import urllib.request

deadline = time.monotonic() + 40


def load(engine, port, worker):
    prompt = f"Worker {worker}. " + "Explain how stars form from clouds of gas. " * 110
    data = json.dumps({
        "model": f"qwen-signals-{engine}",
        "messages": [{"role": "user", "content": prompt}],
        "max_tokens": 128,
        "temperature": 0,
    }).encode()
    request = urllib.request.Request(
        f"http://127.0.0.1:{port}/v1/chat/completions",
        data=data,
        headers={"Content-Type": "application/json"},
    )
    while time.monotonic() < deadline:
        for attempt in range(3):
            try:
                with urllib.request.urlopen(request, timeout=120) as response:
                    response.read()
            except (urllib.error.URLError, ConnectionError, TimeoutError) as error:
                if isinstance(error, urllib.error.HTTPError):
                    error.close()
                    if error.code not in (429, 502, 503, 504):
                        raise
                if attempt == 2 or time.monotonic() + 0.1 >= deadline:
                    raise
                time.sleep(0.1)
            else:
                break


ports = {"vllm": 18010, "sglang": 18011}
engines = sys.argv[1:]
with concurrent.futures.ThreadPoolExecutor(max_workers=12 * len(engines)) as pool:
    futures = [pool.submit(load, engine, ports[engine], worker)
               for engine in engines
               for worker in range(12)]
    for future in futures:
        future.result()
PY
```

During the test, expect queue depth to rise above zero for each running engine
and fall back to zero after the requests finish. Use
`kubectl -n "$ns" top pod --containers` to sample the sidecar CPU and memory if
Metrics Server is available. With 5-second scrapes on the A100 test cluster,
the vLLM exporter used 2 millicores and 10–11 MiB, and the SGLang exporter used
2–3 millicores and 7–10 MiB across idle and load samples.

If a target is `UP` but a metric is missing, inspect the `metrics-exporter`
container logs and confirm the engine exposes its native `/metrics` endpoint.
Send successful requests to populate the TTFT histogram.

### Switch engines on a one-GPU cluster

Record the vLLM query results and stop its port-forward before switching.
Keep Prometheus and the ServiceMonitor running.

```bash
kubectl -n "$ns" delete -f "$sample/vllm.yaml"
engines=(sglang)
kubectl -n "$ns" apply -f "$sample/sglang.yaml"
kubectl -n "$ns" rollout status deployment/qwen-signals-sglang --timeout=10m
```

Start the SGLang port-forward and repeat the load and queries above. Check the
current engine's series in the instant results. To compare both runs, select
a Prometheus graph time range that covers both load tests.

## Run a prefill/decode example

The [vLLM](pd/vllm-1p1d.yaml) and [SGLang](pd/sglang-1p1d.yaml) examples each
use one prefill GPU and one decode GPU, with NIXL over TCP. The examples were
validated with both GPUs on a single node.

### Install AIBrix and Envoy Gateway

PD uses the AIBrix controller and Gateway plugins. On a fresh cluster, install
AIBrix `v0.8.0`. The dependency bundle includes Envoy Gateway and the Gateway
API CRDs.

```bash
release=https://github.com/vllm-project/aibrix/releases/download/v0.8.0
kubectl apply --server-side -f "$release/aibrix-dependency-v0.8.0.yaml"
kubectl apply --server-side -f "$release/aibrix-core-crds-v0.8.0.yaml"
kubectl apply -f "$release/aibrix-core-v0.8.0.yaml"
kubectl -n aibrix-system rollout status deployment/aibrix-controller-manager
kubectl -n aibrix-system rollout status deployment/aibrix-gateway-plugins
```

On a test cluster without a load balancer, use a ClusterIP for the sample
Gateway and access it through port-forwarding.

```bash
kubectl -n aibrix-system patch envoyproxy aibrix-custom-proxy-config --type=merge \
  -p '{"spec":{"provider":{"kubernetes":{"envoyService":{"type":"ClusterIP"}}}}}'
```

### Deploy the PD sample

Run one StormService at a time. The commands below pause any running
monitoring Deployments to free their GPUs. Keep this Bash session open to
restore their replica counts after the test.

```bash
paused_deployments=()
paused_replicas=()
for deployment in qwen-signals-vllm qwen-signals-sglang; do
  replicas=$(kubectl -n "$ns" get deployment "$deployment" --ignore-not-found \
    -o jsonpath='{.spec.replicas}')
  if [[ -n "$replicas" && "$replicas" != 0 ]]; then
    paused_deployments+=("$deployment")
    paused_replicas+=("$replicas")
    kubectl -n "$ns" scale "deployment/$deployment" --replicas=0
  fi
done

engine=vllm  # Set to sglang to use the SGLang example.
kubectl -n "$ns" apply -f "$sample/pd/$engine-1p1d.yaml"
kubectl -n "$ns" wait --for=condition=Ready "stormservice/qwen-pd-$engine" --timeout=10m
kubectl -n "$ns" get stormservice,roleset,pod -l "app=qwen-pd-$engine"
```

Once both role pods are `Ready`, forward the AIBrix Gateway Service in another
terminal.

```bash
gateway=$(kubectl -n envoy-gateway-system get service \
  -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n envoy-gateway-system port-forward "svc/$gateway" 18080:80
```

Send an OpenAI-compatible request with the `routing-strategy: pd` header.

```bash
curl --fail-with-body http://localhost:18080/v1/chat/completions \
  -H 'Content-Type: application/json' -H 'routing-strategy: pd' \
  -d "{\"model\":\"qwen-pd-$engine\",\"messages\":[{\"role\":\"user\",\"content\":\"Explain how gravity works.\"}],\"max_tokens\":32}"
```

Check the Gateway plugin logs for `selected prefill/decode pods` with two
different pod names. For detailed NIXL send and receive logs, set
`VLLM_LOGGING_LEVEL=DEBUG` on the vLLM containers in both roles when
troubleshooting. SGLang uses its prefill bootstrap endpoint on port `8998` to
establish the transfer. The vLLM sample uses the Gateway's `shfs` routing label
so it passes vLLM's `kv_transfer_params` between roles. The engine uses
`NixlConnector` for the actual KV transfer.

To test streaming, add `-N` to the curl command and `"stream": true` to the
request body. Expect `data:` events followed by `[DONE]`.

### Query metrics by role

In Prometheus, check for two `UP` exporter targets labeled `prefill` and
`decode` for the engine you deployed. Query queue depth by engine and role.

```promql
sum by (serving_engine, serving_role) (
  gen_ai_server_request_queued{namespace="model-serving-signals", serving_role=~"prefill|decode"}
)
```

After sending requests, query p95 TTFT for each role that reports a histogram.

```promql
histogram_quantile(
  0.95,
  sum by (serving_engine, serving_role, le) (
    rate(gen_ai_server_time_to_first_token_seconds_bucket{
      namespace="model-serving-signals", serving_role=~"prefill|decode"
    }[2m])
  )
)
```

These histograms measure TTFT within each engine role. For client-visible PD
TTFT, measure from sending the request to the Gateway until the client receives
the first token. With the pinned SGLang release, both roles report queue depth
and the decode role reports TTFT.

Delete the current StormService and wait until its pods exit before switching
engines or restoring the monitoring Deployments.

```bash
kubectl -n "$ns" delete -f "$sample/pd/$engine-1p1d.yaml" --cascade=foreground
for i in "${!paused_deployments[@]}"; do
  deployment=$(kubectl -n "$ns" get deployment "${paused_deployments[$i]}" \
    --ignore-not-found -o name)
  if [[ -n "$deployment" ]]; then
    kubectl -n "$ns" scale "$deployment" --replicas="${paused_replicas[$i]}"
  fi
done
```

## Use model-serving signals for Gateway routing

For a unified, single-model vLLM or SGLang Deployment, add the exporter port to
the Pod template to let the Gateway collect the five standard signals.

```yaml
spec:
  template:
    metadata:
      labels:
        model.aibrix.ai/serving-signals-port: "9464"
```

The Gateway continues to collect native metrics at the existing engine metrics
port. The `load-balance` strategy prefers the standard queue length when
`loadBalance.queuedWeight` is positive. The `vtc-basic` strategy prefers the
standard running-request count for its utilization score.

A zero reading is valid. If the exporter is unavailable or a standard reading
is missing, invalid, or older than `AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS`,
the strategy falls back to the corresponding native gauge. Remove the label to
return to native-only collection.

## Clean up the sample

If you deployed a PD example, delete it using the steps above. Then remove
the monitoring resources.

```bash
kubectl -n "$ns" delete -f "$sample/vllm.yaml" -f "$sample/sglang.yaml" \
  -f "$sample/service-monitor.yaml" --ignore-not-found
```
