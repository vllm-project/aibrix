# Scale vLLM and SGLang on model-serving signals

This opt-in example uses the standard `gen_ai_server_request_queued` gauge
to scale vLLM with KPA and SGLang with APA. Prometheus scrapes the per-Pod
exporter from the [monitoring example](../../observability/model-serving-signals/README.md).
Prometheus Adapter exposes the gauge through the Kubernetes Pod Custom Metrics
API, which the two `PodAutoscaler` resources read with `metricSourceType: custom`.

## Prepare the sample

Use a test cluster with a working AIBrix controller and at least two available
NVIDIA GPUs. Each Deployment uses one GPU per replica, so test the strategies
one at a time. Start with the monitoring example's prerequisites and its unified
vLLM Deployment. Confirm that Prometheus is scraping the exporter before running
the commands below. Run them in Bash from the repository root.

```bash
ns=model-serving-signals
sample=samples/autoscaling/model-serving-signals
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
For SGLang, a fresh queue total takes precedence over its per-priority counts.

## Verify KPA and APA

Use `engine=vllm` and `strategy=kpa` for the first run. For the second, delete
the first `PodAutoscaler` and Deployment, deploy the monitoring sample's unified
SGLang manifest, and set `engine=sglang` and `strategy=apa`.

```bash
engine=vllm
strategy=kpa
workload=qwen-signals-$engine
pa=$workload-$strategy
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

kubectl -n "$ns" rollout status "deployment/$workload" --timeout=10m
read_queues
```

Repeat the raw GET if the Adapter has not discovered the metric yet. An idle
queue should return a metric value of zero. The `--as` check requires permission
to impersonate the controller's service account.

```bash
kubectl -n "$ns" apply -f "$sample/$strategy.yaml"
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
temporarily remove the metrics Service from the sample ServiceMonitor's selector.
This interrupts metric collection while keeping the inference Service available.

```bash
kubectl -n "$ns" label service "$workload-metrics" aibrix.ai/metrics-
```

Once `read_queues` shows that the Custom Metrics API has no value for either
replica, stop the load. Check the Deployment over multiple reconciliation cycles.
Both strategies should hold the configured replica count at two while their only
metric is unavailable. On current AIBrix builds, the `PodAutoscaler` reports
`ScalingActive=False` with reason `FailedComputeScale`. A numeric zero represents
an observed empty queue and can trigger scale-down.
Prometheus can mark a removed target stale before the rule's 20-second cutoff.

```bash
kubectl -n "$ns" label service "$workload-metrics" aibrix.ai/metrics=model-serving-signals
```

Check that `read_queues` returns values again and the Deployment scales down to
one Ready replica once the queue has drained.

## Clean up

Delete each example's autoscaler before deleting its workload. Remove the
sample's Role and RoleBinding after both runs. Uninstall the Adapter if you
installed it for this example and no other workload uses it.

```bash
kubectl -n "$ns" delete -f "$sample/$strategy.yaml"
kubectl -n "$ns" delete -f "samples/observability/model-serving-signals/$engine.yaml"
kubectl -n "$ns" delete -f "$sample/custom-metrics-rbac.yaml"
helm uninstall model-serving-signals-adapter --namespace prometheus
```
