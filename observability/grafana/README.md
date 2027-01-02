# AIBrix Grafana Dashboards

Import these JSON files into Grafana after Prometheus is scraping AIBrix
metrics (typically via `kube-prometheus-stack` and the ServiceMonitors under
[`../monitor/`](../monitor/)).

## Dashboards

| File | Purpose |
|------|---------|
| `AIBrix_Control_Plane_Runtime_Dashboard.json` | Controller-runtime reconcile / workqueue / process resources |
| `AIBrix_Envoy_Gateway_Dashboard.json` | Envoy Gateway proxy traffic |
| `AIBrix_vLLM_Engine_Dashboard.json` | vLLM engine latency and throughput |
| `AIBrix_ModelClaim_Runtime_Dashboard.json` | ModelClaim lifecycle + warm-pool KV / HBM density |
| `AIBrix_Phase0_Performance_Baseline_Dashboard.json` | Strategy-independent Phase 0 performance telemetry (traffic vs. capacity, daily/weekly peak patterns, gateway vs. engine queue wait, TTFT/TPOT percentiles and SLO attainment by source, outcome rates and shares, replica load imbalance, optional Gateway workload CPU/RSS, concurrency curves, token distributions, GPU/replica efficiency, P/D breakdown, cache efficiency, data quality) |

Official import URLs are also listed in
[Observability](../../website/content/docs/en/production/observability.mdx).

For requests with an identified model, gRPC Canceled preserves an already-recorded
response outcome. Otherwise, completed requests record `gateway_request_success`/200
and incomplete requests record `client_cancelled`/499. Incomplete requests cut off
when the gateway's drain deadline expires record
`aibrix_gateway_server_shutdown`/503 instead. Outside shutdown,
incomplete EOF without a recorded outcome records `client_cancelled_eof`/499.
These are metric classifications; outside shutdown, the Canceled branch still returns
gRPC Canceled.
A completed ImmediateResponse failure (for example, malformed non-streaming
upstream JSON) also prevents a later success increment at proactive completion
or in the completed-EOF fallback. A recorded response outcome also suppresses
later incomplete-EOF, gRPC receive-error, pre-receive context-cancel, and shutdown
counters. Send-failure accounting is unchanged.

## Import

1. Open Grafana → **Dashboards** → **New** → **Import**.
2. Upload a JSON file from this directory (or paste the raw GitHub URL).
3. Select your Prometheus datasource when prompted (`DS_PROMETHEUS`).

## Query Gateway Pod Outstanding Requests

Scrape each gateway plugin replica's `/metrics` endpoint once to collect
`gateway_pod_outstanding_requests`, using the shipped
[`service_monitor_gateway_plugin.yaml`](../monitor/service_monitor_gateway_plugin.yaml).
This recipe assumes the Kustomize installation in `aibrix-system`: the monitor
selects Services labeled `app: gateway-plugins`. For a Helm installation, add
`app: gateway-plugins` to the gateway plugin Service's `metadata.labels` to use
this monitor, and set `spec.namespaceSelector.matchNames` to the release's
namespace. The chart's default Service labels do not match this selector.
The Envoy `/stats/prometheus` endpoint
configured in [`service_monitor_gateway.yaml`](../monitor/service_monitor_gateway.yaml)
does not expose this metric.

This Gauge counts requests tracked locally by a gateway that were routed to a
target inference pod and have not been finalized. It excludes requests sent
directly to the engine or still waiting for pod selection. It is not the engine's
GPU-running request count or the estimate from `realtime_num_requests_running`.

On `/metrics`, labels `namespace` and `pod` identify the target inference
pod; `gateway_pod` identifies the reporting gateway. `model` comes from the pod's
`model.aibrix.ai/name` label, falling back to the same annotation or an empty
value. The count is a pod total across all models and adapters, not a per-model
request count. This uses the same inference pod identity labels as the shared
gateway metric exporter.

For prefill/decode (PD) disaggregated models, the ledger tracks the selected
decode pod, not the prefill pod. Prefill-only pods therefore emit zero even
while serving prefill requests; this metric cannot diagnose load imbalance
between prefill pods. `gateway_prefill_outstanding_requests` tracks prefill
requests separately per gateway, without a target pod label.
`pd_token_load_decode_tokens` provides estimated prompt-token load for decode
pods, but uses `pod_name` for their names; joining it with this metric requires
label normalization.

Cardinality is one series per gateway per cached inference pod, including idle
pods: G gateways caching the same N pods emit G × N series. Each scrape visits
all cached pods, so collection work and response size grow with N.

When a pod is removed from the cache, its series disappears even if unfinished
requests remain in the recently deleted pod snapshot during the grace period.
Pod deletion can therefore cause a dip in the aggregate without requests having
drained; a disappearing series is not evidence of request completion.

The shipped ServiceMonitor uses Prometheus' default `honor_labels: false`.
The operator adds the gateway's `namespace` and `pod` target labels. At ingestion,
the inference pod's labels become `exported_namespace` and `exported_pod`;
`namespace` and `pod` identify the gateway scrape target. `gateway_pod` still
identifies the reporting gateway. The existing
[gateway plugin dashboard](AIBrix_Envoy_Gateway_Plugins_Dashboard.json) uses
`exported_pod` for the same inference pod dimension. The `model` label follows
the existing gateway metric convention.
[Prometheus scrape configuration](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#scrape_config)

```promql
# Total outstanding requests per inference pod across gateway replicas
sum by (exported_namespace, exported_pod) (gateway_pod_outstanding_requests)

# Identify which gateway retains a count after traffic has drained
sum by (gateway_pod, exported_namespace, exported_pod) (gateway_pod_outstanding_requests)

# Aggregate by model only for single-model pods
sum by (exported_namespace, model) (gateway_pod_outstanding_requests)
```

These are gateway-local counts, so sum them across gateway replicas rather
than using `max` to deduplicate repeated engine observations. Scrape each
replica once to avoid double-counting.

With effective `honorLabels: true` on the `metrics` endpoint, replace
`exported_namespace` and `exported_pod` with `namespace` and `pod` in these
queries. This setting affects all metrics on the endpoint.
`spec.overrideHonorLabels: true` on the Prometheus resource forces the default
behavior. Conflicts are resolved independently for each label: custom scrape
configurations that do not supply a conflicting target label keep the original
inference label name. Use the labels produced by your scrape configuration;
this change does not modify the ServiceMonitor settings.
[Prometheus Operator API reference](https://prometheus-operator.dev/docs/api-reference/api/#monitoring.coreos.com/v1.CommonPrometheusFields)

For multiple clusters, also retain your cluster label.

A persistent nonzero value reflects the gateway's local accounting state; it
does not prove that the engine is still executing requests.

## Query Gateway Per-Pod Output Rate

The same endpoint exports, per target pod and with the same labels, what each
gateway measured from the requests it routed:

| Metric | Meaning |
|---|---|
| `gateway_pod_output_tokens_per_request_second` | Output tokens per second of one request's time on the pod, smoothed over ~1-minute windows. |
| `gateway_pod_output_rate_age_seconds` | Seconds since that value was last updated. |
| `gateway_pod_requests_without_output_tokens_fraction` | Share of the pod's requests that finished without output tokens in the last window in which any finished. |
| `gateway_pod_requests_without_output_tokens_fraction_age_seconds` | Seconds since that value was last updated. |

`load-balance` reads the rate as a pod's capacity and ignores a value older than
3 minutes. Read both values with their age:

- **They keep their last value.** The rate is only updated by a window in which
  `AIBRIX_OUTPUT_RATE_MIN_SAMPLES` (default 8) requests with output tokens
  completed, and the fraction only by a window in which a request finished. An
  idle or low-traffic pod reports an old value until it is deleted.
- **The fraction is not a failure rate.** A streaming request sent without
  `stream_options.include_usage` reports no output tokens, so it counts here and
  not in the rate.
- **The rate covers the whole request**, including queueing and prompt
  processing, so pods serving different request mixes read differently on the
  same hardware.
- **One value per pod.** On a pod that serves several models it covers all of them.

```promql
# Per-request output rate per pod, only where it was updated in the last 2 minutes
gateway_pod_output_tokens_per_request_second
  and on (gateway_pod, target_namespace, target_pod) gateway_pod_output_rate_age_seconds < 120
```

Gateway cache initialization through `InitWithOptions` is guarded by
`sync.Once` and supports one store per process. The collector retains that
store until it is unregistered after `stopCh` closes. Registration failures are
logged and initialization continues; a duplicate registration leaves the
existing collector attached to its original store. In-process store replacement
is unsupported; tests that initialize collectors directly must use an isolated
registry or wait for the previous collector to unregister before registering
another store in the same registry.

The collector registers with `prometheus.DefaultRegisterer`. Wrapping the
registerer with a `namespace` or `pod` const label is unsupported: it duplicates
the collector's variable labels, so registration fails and the metric is not
exposed.
This registration-time conflict is separate from Prometheus' scrape-time label
handling described above.

## Query Cross-Gateway Running-Request Estimates

`realtime_num_requests_running` estimates in-flight requests for an inference
pod by adding the reporting gateway's local count to recent counts available
from other gateways. The value is a pod total across all models and adapters.
`model` comes from the pod's `model.aibrix.ai/name` label, falling back to the
same annotation or an empty value.

Unlike the local counts in `gateway_pod_outstanding_requests`, these estimates
overlap across reporting gateways and can differ with how recently each gateway
read the remote counts.
Do not sum them across gateway replicas: doing so can double-count requests.
Select a reporting gateway with `gateway_pod` when inspecting an estimate.
Use this gauge to inspect the cross-gateway load estimate available to a
particular gateway, including its remote-freshness fallbacks. To count locally
tracked unfinished requests across gateways, sum
`gateway_pod_outstanding_requests` instead.

This gauge follows the shared gateway metric label schema: on the raw plugin
`/metrics` endpoint, `namespace` and `pod` identify the inference pod, and
`gateway_pod` identifies the reporting gateway. It retains this schema rather
than adopting the separate labels of `gateway_pod_outstanding_requests`;
aligning those schemas requires a separate compatibility decision.

With the shipped ServiceMonitor and effective `honor_labels: false`, the
gateway's `namespace` and `pod` scrape target labels collide with the inference
pod labels. Prometheus stores the inference pod identity as
`exported_namespace` and `exported_pod`. Each collision is resolved independently.
With effective `honor_labels: true`, the sample's `namespace` and `pod` labels
remain the inference pod identity. For example, when both collisions occur
under the default scrape policy:

```promql
realtime_num_requests_running{exported_namespace="inference", exported_pod="model-0", gateway_pod="gateway-0"}
```

The collector waits until the remote running reader has read the pod at least
once, so without Redis (and therefore without a reader) the gauge is never
emitted. Once remote counts have been read, expired contributions are excluded
at scrape time; the gauge can therefore report only the local count under the
same metric name. A pod that was read with no remote requests still produces a
sample, including a zero total.

The gateway exports this gauge through a pod collector. At scrape
time, its running-request calculation adds the local atomic counter to fresh
remote contributions for ready, non-quarantined pods currently in the cache.
Pods without an IP or with Ready other than true, terminating pods, and
draining pods are omitted, matching the sync path's eligibility checks.
Quarantined pods are also omitted until the quarantine ends. Omission does
not mean zero load.
Removed pods and old model label combinations stop appearing on the next
scrape after the cache processes their removal or update.
A pod update removes and re-adds the cache entry, so a concurrent scrape can
temporarily omit the pod. Subsequent scrapes use the replacement's labels and
do not need another metric sync once the remote source is initialized.
A removed pod stops contributing even if some of its requests remain unfinished;
this drop does not mean those requests completed.

Collection performs only in-memory reads and does not depend on successful
engine metrics fetches or metric-record timestamps. Remote freshness uses the
reader's age limit (three sweep intervals); there is no additional age limit
on the combined estimate. When remote data expires,
the local count remains visible, including zero. Routing cache update and
freshness policies are unchanged.
Label values are cached per pod object and rebuilt when a pod update replaces
it. Each scrape still visits the cached pods, so collection work grows with
the pod count and repeats for each reporting gateway.

## ModelClaim Runtime Dashboard

### Required metrics

**Controller** (controller-manager `/metrics`, scraped by
`service_monitor_controller_manager.yaml`):

| Metric | Labels |
|--------|--------|
| `aibrix_modelclaim_desired_replicas` | `namespace`, `model` |
| `aibrix_modelclaim_ready_replicas` | `namespace`, `model` |
| `aibrix_modelclaim_activating` | `namespace`, `model` |
| `aibrix_modelclaim_activation_total` | `namespace`, `model`, `result` |
| `aibrix_modelclaim_no_ready_duration_seconds` | `namespace`, `model` |
| `aibrix_modelclaim_pool_policy_valid` | `namespace`, `deployment` |
| `aibrix_modelclaim_pool_policy_evaluations_total` | `namespace`, `pool`, `result`, `reason` |
| `aibrix_modelclaim_pool_policy_actions_total` | `namespace`, `pool`, `action`, `result`, `reason` |

**Runtime sidecar** (warm-pool `aibrix-runtime` `/metrics` on port `runtime`):

| Metric | Labels |
|--------|--------|
| `aibrix:modelclaim_models_resident` | scrape labels only (`namespace`, `pod`, `pool`) |
| `aibrix:modelclaim_kv_used_bytes` | `model` (+ scrape labels) |
| `aibrix:modelclaim_kv_total_bytes` | `model` (+ scrape labels) |
| `aibrix:modelclaim_hbm_peak_bytes` | `model` (+ scrape labels) |
| `aibrix:modelclaim_engine_state` | `phase` (+ scrape labels) |
| `aibrix:modelclaim_engine_restart_attempts_total` | `model` (+ scrape labels) |
| `aibrix:modelclaim_engine_restart_budget_exhausted_total` | `model` (+ scrape labels) |
| `aibrix:modelclaim_engine_re_adoptions_total` | `result` (+ scrape labels) |
| `aibrix:modelclaim_kv_limit_operations_total` | `model`, `result` (+ scrape labels) |
| `aibrix:modelclaim_kv_limit_requested_bytes` | `model` (+ scrape labels) |
| `aibrix:modelclaim_kv_limit_applied_bytes` | `model` (+ scrape labels) |
| `aibrix:modelclaim_lifecycle_operations_total` | `model`, `action`, `result` (+ scrape labels) |
| `aibrix:modelclaim_lifecycle_operation_duration_seconds` | `model`, `action`, `result` (+ scrape labels) |

Note the naming split: Go controller metrics use underscores
(`aibrix_modelclaim_*`); the Python runtime collector uses colons
(`aibrix:modelclaim_*`).

### Enable runtime scraping

```bash
# ServiceMonitor (attaches bounded `pool` label from claim.model.aibrix.ai/pool)
kubectl apply -f observability/monitor/service_monitor_modelclaim_runtime.yaml

# Sample warm pool includes a Service labeled aibrix.ai/metrics=modelclaim-runtime
kubectl apply -f samples/modelclaim/warm-runtime-pool.yaml
```

Dashboard variables cascade as **namespace → pool → pod → model**. The `pool`
label is produced by the ServiceMonitor relabel rule (Prometheus cannot use
`claim.model.aibrix.ai/pool` as a label name). The **Pool Policy Valid** tile
is keyed by `namespace`/`deployment` (not `pool`/`pod`/`model`), so it follows
only the `namespace` variable and reports the worst-case validity across
warm-pool Deployments in the selected namespace(s).

### Operational panels

- **Engine Operations** covers availability, engine state, recovery, and
  sleep/wake activity.
- **Pool Policy & KV Control** covers policy decisions, actions, and KV limits.

Operational labels use bounded values; detailed errors and identifiers remain
in logs and Kubernetes Events. No-ready duration is zero while an engine is
ready, and KV-limit gauges disappear when their model is removed.

## Phase 0 Performance Baseline Dashboard

`AIBrix_Phase0_Performance_Baseline_Dashboard.json` visualizes the opt-in,
strategy-independent Phase 0 performance collector (RFC #3751) alongside
scrape-time backend capacity (`aibrix_gateway_ready_replicas`).

### Enablement

1. Deploy a `gateway-plugins` image that includes the Phase 0 performance
   collector (AIBrix `v0.8.0` predates the collector) and enable it via
   `AIBRIX_PERF_COLLECTOR_ENABLED=true` (see
   [`pkg/plugins/gateway/ENV_VARS.md`](../../pkg/plugins/gateway/ENV_VARS.md)
   for `AIBRIX_PERF_COLLECTOR_SAMPLE_RATE`, `AIBRIX_PERF_COLLECTOR_PAIRED_VALIDATION`,
   and `AIBRIX_PERF_COLLECTOR_SINK_PATH`).
2. Scrape `gateway-plugins` `/metrics` with
   [`service_monitor_gateway_plugin.yaml`](../monitor/service_monitor_gateway_plugin.yaml).
3. Apply the multi-resolution `1m`/`5m`/`1h`/`1d` recording rules for fast
   daily/weekly peak-vs-off-peak panels and long-horizon Thanos/Mimir retention:

```bash
kubectl apply -f observability/monitor/service_monitor_gateway_plugin.yaml
kubectl apply -f observability/monitor/prometheus_rules_phase0.yaml
```

Core panels query raw `aibrix_perf_*` and `aibrix_gateway_ready_replicas`
series directly via `$window` (`1m`–`1d`, default `5m`), so they render
immediately after import. The **Daily & Weekly Traffic Patterns & Peak /
Off-Peak** row (Panels 30–32) and the **Replica Load Imbalance** model-level
summary panels (Panels 43–44) query only recorded
`aibrix:perf_requests_arrived_model:*` and
`aibrix:gateway_pod_outstanding_requests_model:*` series (never scanning
multi-day raw counters or `G × N` per-pod series on dashboard refresh) and
require applying `observability/monitor/prometheus_rules_phase0.yaml`.

### Historical Retention and Downsampling

For multi-week and seasonal workload characterization without blowing up local
Prometheus TSDB disk usage, keep 15 days of raw scrapes locally and
`remote_write` the low-cardinality `aibrix:perf_*` and `aibrix:gateway_*`
recording rules to a long-term store (Thanos or Grafana Mimir) for 90–365 days.
To bound local evaluation overhead on full-day raw histogram scans, the `1d`
raw-window rollups live in a dedicated `aibrix.phase0.daily_rollups_1d` group at
a `30m` cadence (48 evaluations/day) that very high-cardinality clusters can
omit without affecting `5m`/`1h` rules or the dashboard's daily/weekly panels.
See
[`observability/monitor/prometheus_remote_write_phase0.example.yaml`](../monitor/prometheus_remote_write_phase0.example.yaml)
for a ready-to-merge `Prometheus` CR snippet along with recommended Thanos
Compactor downsampling flags and Mimir compactor retention settings.
By default the example keeps capacity, traffic/peak trend, concurrency,
data-quality, and pre-recorded P50/P95/P99 series while dropping the 19
`*_bucket:*` rules (cutting remote-write volume by ~40%+); remove the `drop`
relabel rule if you need to recompute historical quantiles across custom label
groupings. Note: forwarding only `aibrix:perf_*` and `aibrix:gateway_*` covers
long-term PromQL/recording-rule queries and the dashboard's daily/weekly panels;
to query all raw-metric dashboard panels and dropdowns beyond the local 15-day
window, also forward `aibrix_perf_*` and `aibrix_gateway_ready_replicas` (shown
in the example comments).

### Aggregation, Optional Scrapes, and Label Notes

- **Replica capacity deduplication:** Every gateway replica exports the full
  pool view on `aibrix_gateway_ready_replicas`. Always aggregate across
  `M >= 1` gateways with `max by (model, serving_config, gpu_type, engine, deployment_mode)`
  — never `sum`.
- **Aggregated vs. disaggregated P/D joins:** Request metrics use
  `deployment_mode ∈ {aggregated, disaggregated}`, whereas
  `aibrix_gateway_ready_replicas` emits per-role
  `deployment_mode ∈ {aggregated, prefill, decode, encode}`. Per-replica
  efficiency panels (RPS/Replica and tok/s/Replica) aggregate `aggregated` and
  `prefill|decode|encode` separately before relabeling P/D roles to
  `disaggregated`, so aggregated and disaggregated pools never
  cross-contaminate (note: on heterogeneous P/D pools where prefill and decode
  pods have distinct `serving_config` or `gpu_type`, disaggregated completions
  carry the decode pod's tuple and therefore divide by decode replicas). The P:D
  ready replica ratio aggregates by `(model, engine)` so heterogeneous P/D
  deployments match cleanly, alongside per-role replica counts and prefill
  (`computed_input`) vs. decode (`output`) token throughput.
- **Token length distributions (P50 / P95 / P99):** The gateway collector exports
  mean input/output tokens via `aibrix_perf_tokens_total` without adding hot-path
  histogram overhead; the **Input & Output Token Length Percentiles** panel reads
  `vllm:request_prompt_tokens_bucket` and `vllm:request_generation_tokens_bucket`
  when `service_monitor_vllm.yaml` is enabled. For engine-agnostic (including
  SGLang) per-request token quantiles, export sampled ZDR-safe records with
  `AIBRIX_PERF_COLLECTOR_SINK_PATH`.
- **Model-scoped GPU efficiency and utilization (optional scrapes):** The
  **Token Throughput per Ready GPU**, **Request Throughput per Ready GPU**, and
  **Model-Scoped KV Cache Usage & GPU Utilization** panels join
  `kube_pod_container_resource_requests{resource="nvidia_com_gpu"}` and
  `DCGM_FI_DEV_GPU_UTIL` with
  `kube_pod_labels{label_model_aibrix_ai_name!="", label_model_aibrix_ai_name=~"$model"}`.
  Configure `kube-state-metrics` with
  `--metric-labels-allowlist=pods=[model.aibrix.ai/name]` so the model label is
  exported. Both numerator and denominator on the GPU efficiency panels are
  model-wide across serving configs/roles and apply to NVIDIA GPU pods carrying
  the `model.aibrix.ai/name` pod label (models named via pod annotations
  containing `/` or ModelClaim bindings, or non-NVIDIA accelerators, should rely
  on the always-available per-replica panels). Per-`(model, serving_config)`
  efficiency is tracked via the per-replica panels; vLLM KV cache usage
  automatically falls back between vLLM v1 (`vllm:kv_cache_usage_perc`) and
  vLLM v0 (`vllm:gpu_cache_usage_perc`).
- **Concurrency decode throughput and paired validation caveats:** The
  concurrency decode throughput panel is labeled **Estimated** because
  `aibrix_perf_concurrency_running_sum` sums gateway-tracked in-flight requests
  (including engine-queued work). The **Paired Validation Ratio** panel compares
  fleet-level means as a directional health check; use the JSONL sink for exact
  per-request paired error calculation.
- **Unbiased prefix cache hit ratio:** Computed as
  `cached_input / input_with_cache_metrics` (with `> 0` denominator guard) so
  requests without cache reporting never pull the ratio toward `0%`.
- **TTFT / TPOT SLO attainment (Panels 39–40):** Computes the percentage of
  observed samples within the selected histogram bucket boundary
  (`$ttft_slo_ms` from `ttftBucketsMs` and `$tpot_slo_ms` from `tpotBucketsMs`)
  separately per `source` (`engine_native` vs. `gateway_observed`), matching
  both Prometheus text (`le="500"`) and OpenMetrics (`le="500.0"`) bucket
  labels and returning no data when there are no observations (`> 0` guard).
  For aggregated vLLM, `engine_native` TTFT starts at first scheduling.
  `gateway_observed` starts at dispatch and can include engine queue wait.
  The two series answer different questions and normally cover different
  requests. Enable paired validation and a sampled JSONL sink to compare
  individual requests (see [collector settings](../../pkg/plugins/gateway/ENV_VARS.md)).
  On successful paired streams, compare `gateway_observed_ttft_ms` with
  `engine_queue_wait_ms + prefill_time_ms` from the same record, requiring
  all three fields. The sum still excludes transport and frontend overhead.
  Record-level `provenance` alone cannot establish an engine TTFT: when only
  other engine fields are present, `ttft_ms` can fall back to the gateway
  observation itself. Keep the denominator and missing observations visible.
- **Non-success outcome shares (Panel 41):** Placed alongside Panel 25's
  rates, dividing each non-success `status` (`rejected`, `cancelled`, `error`)
  by all completed outcomes (including `success`) under the exact same label
  filters, with a `> 0` denominator guard.
- **Replica load imbalance and per-pod drill-down (Panels 43–44, collapsed
  Row 47 / Panel 48):** Model-level `min`, `mean`, `max`, and coefficient of
  variation (`CV = stddev / mean`) by `(model, namespace)` sum
  `gateway_pod_outstanding_requests` across gateway replicas per backend pod
  first (normalizing `exported_namespace`/`exported_pod` and `namespace`/`pod`
  independently across `honorLabels` modes) via the
  `aibrix.phase0.replica_imbalance` recording rule group (`1m` interval,
  4 recorded series per `(model, namespace)`). Reported zeros are included and
  zero-mean periods return no data in CV (`avg > 0` guard, never `NaN`/`Inf`).
  An instantaneous zero does not by itself prove a replica received no traffic
  over a window, and disaggregated prefill-only pods always emit `0` because
  the ledger tracks decode pods. Per-pod drill-down (Panel 48) stays in a
  collapsed row by default and is strictly bounded to the single-select
  `$drilldown_model` variable.
- **Optional Gateway workload CPU and RSS (Panels 45–46):** Reads Go runtime
  `process_cpu_seconds_total` and `process_resident_memory_bytes` scoped
  strictly to `$gateway_job` (per pod and workload total), never attributed to
  individual models.
