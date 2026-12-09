# Scale vLLM and SGLang on model-serving signals

This opt-in example uses the standard `gen_ai_server_request_queued` gauge
to scale vLLM with KPA and SGLang with APA. Both strategies use the exporter
sidecar from the [monitoring example](../../observability/model-serving-signals/README.md).

| Metric source | KPA manifest | APA manifest |
| --- | --- | --- |
| Kubernetes Pod Custom Metrics API through Prometheus Adapter (`custom`) | `kpa.yaml` | `apa.yaml` |
| Direct Pod scraping at `PodIP:9464/metrics` (`pod`) | `kpa-pod.yaml` | `apa-pod.yaml` |

Each pair of manifests uses the same `PodAutoscaler` name for its workload.
Apply the manifest for the source you want to use.

## Prepare the sample

Use a test cluster with a working AIBrix controller and at least two available
NVIDIA GPUs. Each Deployment uses one GPU per replica, so test the strategies
one at a time. Follow the monitoring example's GPU prerequisites and
`RuntimeClass` guidance. Run these commands in Bash from the repository root.

```bash
ns=model-serving-signals
sample=samples/autoscaling/model-serving-signals
serving=samples/observability/model-serving-signals
kubectl create namespace "$ns"
```

### Prometheus Adapter

Install Prometheus as shown in the monitoring example and apply its
`ServiceMonitor`. Set the manifest suffix for this source.

```bash
manifest_suffix=""
kubectl -n "$ns" apply -f "$serving/service-monitor.yaml"
```

On a cluster that already provides `custom.metrics.k8s.io`, configure that
provider to expose `gen_ai_server_request_queued` for Pods. Otherwise, install
the Adapter as shown below. The values file assumes the monitoring sample's
Prometheus Helm release and namespace. Adjust `prometheus.url` if your
Prometheus Service is different.

```bash
helm upgrade --install model-serving-signals-adapter \
  oci://ghcr.io/prometheus-community/charts/prometheus-adapter \
  --version 5.4.2 --namespace prometheus --wait \
  -f "$sample/prometheus-adapter-values.yaml"
```

Grant the controller access to the metric with either provider.

```bash
kubectl -n "$ns" apply -f "$sample/custom-metrics-rbac.yaml"
```

The sample Role grants `get` on just this Pod metric in the workload namespace.
If your controller uses a different service account, set the RoleBinding subject
to match. The Adapter rule only selects unified-serving series and filters out
samples that are 20 seconds old or older before summing the series for each Pod.
For SGLang, both sources merge replicated TP, PP, and EP observations before
summing independent DP queues. A fresh queue total takes precedence over its
per-priority counts.

### Direct Pod scraping

Use an AIBrix controller build that includes the model-serving-signals registry
entries. The controller must be able to reach TCP port `9464` on the model Pods.
For your own workloads, set `model.aibrix.ai/engine` on the Pods to `vllm` or
`sglang` so the controller uses the corresponding engine's aggregation.
This path uses the exporter directly and can run without Prometheus, a
`ServiceMonitor`, or Prometheus Adapter.

```bash
manifest_suffix=-pod
```

The controller reads the exporter on each poll and sums fresh queue series per
Pod. For SGLang, it uses the total when a matching total and per-priority
counts are both present. The three standard latency histograms retain their
histogram type in the registry. Use a scalar query for latency-based scaling.
See the [upstream metric contract](https://github.com/kubernetes-sigs/model-serving-signals/blob/v0.0.0/model-server-contract.md)
for the five signal definitions and their engine mappings.

## Native Omni gauges

For SGLang-Omni deployments that expose native stage gauges, see the
[SGLang-Omni autoscaling example](../sglang-omni/README.md).

For Pods labeled `model.aibrix.ai/engine: vllm-omni`, direct `pod` scraping
reads the pipeline waiting and running gauges under `vllm_omni:`. It can
also read native backend gauges such as `kv_cache_usage_perc` from
`vllm:kv_cache_usage_perc`. Use a build that exposes the requested gauge.
Backend gauge samples must identify one model, stage, and replica and yield
one value after any registered label filtering. For a Deployment with
multiple reporting stages or replicas, configure Prometheus Adapter to
select a scalar per Pod and use the `custom` source.

## Verify KPA and APA

Use `engine=vllm` and `strategy=kpa` for the first run. For the second, delete
the first `PodAutoscaler` and workload, set `engine=sglang` and `strategy=apa`,
and repeat the commands below.

```bash
engine=vllm
strategy=kpa
workload=qwen-signals-$engine
pa=$workload-$strategy
autoscaler="$sample/${strategy}${manifest_suffix}.yaml"

kubectl -n "$ns" apply -f "$serving/$engine.yaml"
kubectl -n "$ns" rollout status "deployment/$workload" --timeout=10m
```

For the Adapter source, check that the controller can read the gauge for each
Pod. The `--as` check requires permission to impersonate the controller's
service account.

```bash
account=system:serviceaccount:aibrix-system:aibrix-controller-manager

read_queues() {
  local pod
  local prefix="/apis/custom.metrics.k8s.io/v1beta1/namespaces/$ns/pods"
  for pod in $(kubectl -n "$ns" get pods -l "app=$workload" \
    -o jsonpath='{.items[*].metadata.name}'); do
    kubectl --as="$account" get --raw "$prefix/$pod/gen_ai_server_request_queued"
    printf '\n'
  done
}

read_queues
```

Repeat the raw GET if the Adapter has not discovered the metric yet. An idle
queue should return a metric value of zero.

For the direct source, you can inspect the exporter's queue gauge with a
port-forward to a model Pod. Run the port-forward in a separate terminal.

```bash
kubectl -n "$ns" port-forward "deployment/$workload" 19464:9464
```

```bash
curl -fsS http://localhost:19464/metrics | grep '^gen_ai_server_request_queued'
```

Apply the selected autoscaler.

```bash
kubectl -n "$ns" apply -f "$autoscaler"
```

Start the monitoring example's inference port-forward and run its load script
with only the selected engine. Increase the script's 40-second load window as
needed to keep the queue above the target of two requests until the second
replica is Ready. In another terminal, watch the Deployment and autoscaler.

```bash
kubectl -n "$ns" get deployment "$workload" -w
```

```bash
kubectl -n "$ns" get podautoscaler "$pa" -w
```

Expect one replica at idle, two Ready replicas under sustained load, and a
return to one Ready replica after traffic drains and the scale-down window
passes. `kubectl -n "$ns" describe podautoscaler "$pa"` shows the recent
scaling decisions and events.

## Verify missing metrics and recovery

Repeat the load until two replicas are Ready. While the load is still running,
interrupt metric collection using the command for your source.

For the Adapter source, remove the metrics Service from the sample
ServiceMonitor's selector.

```bash
kubectl -n "$ns" label service "$workload-metrics" aibrix.ai/metrics-
```

For the direct source, point the autoscaler at a port where the sample Pods
have no exporter.

```bash
kubectl -n "$ns" patch podautoscaler "$pa" --type=json \
  -p='[{"op":"replace","path":"/spec/metricsSources/0/port","value":"9465"}]'
```

Wait for a `FailedComputeScale` warning event in
`kubectl -n "$ns" describe podautoscaler "$pa"`, then stop the load.
Check that the replica count holds at two over multiple reconciliation cycles.
If direct scrape retries consume the reconciliation deadline, the event can
appear before the status condition updates.
For the Adapter source, `read_queues` should report missing values. Prometheus
can mark a removed target stale before the rule's 20-second cutoff. A numeric
zero is an observed empty queue and can trigger scale-down.

Restore the Adapter source by adding the label back.

```bash
kubectl -n "$ns" label service "$workload-metrics" aibrix.ai/metrics=model-serving-signals
```

Restore the direct source by setting the port back to `9464`.

```bash
kubectl -n "$ns" patch podautoscaler "$pa" --type=json \
  -p='[{"op":"replace","path":"/spec/metricsSources/0/port","value":"9464"}]'
```

Check that the autoscaler reports a successful metric read and the Deployment
scales down to one Ready replica once the queue has drained.

## Clean up

Delete each example's autoscaler before deleting its workload.

```bash
kubectl -n "$ns" delete -f "$autoscaler"
kubectl -n "$ns" delete -f "$serving/$engine.yaml"
```

For the Adapter path, remove the sample's Role and RoleBinding after both runs.
Uninstall the Adapter if you installed it for this example and no other workload
uses it.

```bash
kubectl -n "$ns" delete -f "$sample/custom-metrics-rbac.yaml"
helm uninstall model-serving-signals-adapter --namespace prometheus
```
