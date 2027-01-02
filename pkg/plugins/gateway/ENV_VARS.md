# Gateway Plugin Environment Variables

This document covers all environment variables used in the `pkg/plugins/gateway` package and its sub-packages.

Variables of type `duration` are parsed with Go's [`time.ParseDuration`](https://pkg.go.dev/time#ParseDuration), so they need a unit: `30s`, `5m`, `1h30m`. A bare number such as `30`, or a zero or negative duration such as `0s` or `-1s`, is rejected with a warning and the default is used instead.

---

## General Gateway

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_DISABLE_RATE_LIMITING` | bool | `false` | Disable AIBrix user TPM and model RPS quota enforcement. Redis and `requestsInflight` remain active. | [cmd/plugins/main.go](../../../cmd/plugins/main.go), [gateway.go](gateway.go) |
| `POD_NAME` | string | `""` | Kubernetes pod name. Used for logging and metric label tagging. | [gateway.go](gateway.go), [util/tracing.go](util/tracing.go) |
| `AIBRIX_GATEWAY_NAMESPACE` | string | `aibrix-system` | Namespace of the Gateway and model HTTPRoutes, shared with ModelRouter. Read once at startup; absent or empty uses the default independently of `POD_NAMESPACE`. | [pkg/config/config.go](../../config/config.go), [gateway.go](gateway.go) |
| `ROUTING_ALGORITHM` | string | _(none)_ | Default routing algorithm when no per-request override is set. | [types.go](types.go), [config_profile.go](config_profile.go) |
| `AIBRIX_PRIORITY_TIER_ENABLED` | bool | `false` | Forward the priority tier declared by the `x-aibrix-priority-tier` request header as the upstream vLLM request priority. | [cmd/plugins/main.go](../../../cmd/plugins/main.go), [util/req_priority.go](util/req_priority.go) |
| `AIBRIX_GATEWAY_CANARY_ROUTING_ENABLED` | bool | `false` | Enable canary routing. A request carrying `x-aibrix-canary: true` is routed only to pods labeled `model.aibrix.ai/canary=true` and gets a `503` with `x-aibrix-error-no-canary-backends` when no canary pod is routable; it never falls back to production pods. Only `true` is accepted, a missing header is production traffic, and with the feature off the header is ignored. See [Canary Routing](../../../docs/source/features/gateway-routing/canary-routing.rst). | [cmd/plugins/main.go](../../../cmd/plugins/main.go), [gateway_canary.go](gateway_canary.go) |
| `AIBRIX_GRPC_MAX_MESSAGE_SIZE_BYTES` | int | `4259840` (4 MiB + 64 KiB) | Maximum gRPC receive message size (`grpc.MaxRecvMsgSize`) in bytes for the Envoy `ext_proc` server. Non-positive or unparseable values fall back to the default. | [cmd/plugins/main.go](../../../cmd/plugins/main.go) |
| `AIBRIX_GATEWAY_MAX_STREAMED_REQUEST_BODY_BYTES` | int | `4194304` (4 MiB) | Largest request body accepted when Envoy streams request bodies to the plugin; larger ones get a `413`. Must not exceed Envoy's buffer limit, see [Streamed request bodies](#streamed-request-bodies). Non-positive or unparseable values fall back to the default. | [gateway_body_stream.go](gateway_body_stream.go) |
| `AIBRIX_AUTH_BEARER_TOKEN` | string | `""` | Static Bearer token enforced on the `Authorization: Bearer <token>` header during `RequestHeaders` processing (whitespace-trimmed, constant-time SHA-256 comparison). Unset or empty disables static bearer auth; missing or mismatched tokens return `401`. | [auth/api_key_auth.go](auth/api_key_auth.go), [gateway_req_headers.go](gateway_req_headers.go) |
| `AIBRIX_HTTPROUTE_CACHE_TTL` | duration | `30s` | TTL for caching successful model `HTTPRoute` lookups (`time.ParseDuration`). Unset, unparseable, or non-positive values fall back to `30s`. | [gateway.go](gateway.go) |
| `AIBRIX_ASYNC_JOB_DEFAULT_TTL` | duration | `168h` (7d) | Default TTL for pinned asynchronous job routing records (e.g. vLLM-Omni Videos API) when the backend does not report `expires_at`. | [asyncjob/async_job_registry.go](asyncjob/async_job_registry.go) |

Set `AIBRIX_GATEWAY_NAMESPACE` to the same value in the controller manager and
plugin. ModelRouter creates, resyncs, and deletes model HTTPRoutes in that
namespace, attaches them to `aibrix-eg` there, and creates cross-namespace
ReferenceGrants for workload Services. The plugin validates those same routes.
Moving only the plugin Pod leaves this setting unchanged; `POD_NAMESPACE`
remains Pod metadata.

The Helm chart supplies its release namespace to both components. For
deployments managed directly or with Kustomize, configure both components
explicitly when the Gateway is outside `aibrix-system`; changing Pod metadata
alone is insufficient. Provision the Gateway and required API permissions in
the selected namespace. Changing this setting requires restarting both
components and does not migrate existing routes, change workload discovery, or
make other components namespace-scoped.

When `AIBRIX_PRIORITY_TIER_ENABLED=true`, the gateway maps the `x-aibrix-priority-tier`
request header to the `priority` field of the backend request body: `batch` becomes `100` and
`background` becomes `1000`. The engine serves smaller values first, so the mapping only
de-prioritizes a request and never pulls one ahead of another; the values sit below the engine
default of `0`. Requests without the header, or with a tier outside the table, are forwarded
unchanged, and a `priority` the caller already set in the body is kept. Tier names are matched
case-insensitively. `POST /v1/decisions` requests are never rewritten, because neither vLLM nor
SGLang accepts a `priority` field there. The deployment has to run a priority-aware vLLM scheduler
(`--scheduling-policy=priority`). With the default `false`, the header is ignored and request
bodies are forwarded byte for byte.

When `AIBRIX_GATEWAY_CANARY_ROUTING_ENABLED=true`, canary requests (`x-aibrix-canary: true`)
are routed against the pods labeled `model.aibrix.ai/canary=true` only. The filter runs before
pod selection, so no routing strategy, session pin, retry, PD leg or external decision can move
the request onto a production pod. A canary request whose model has no routable canary pod is
rejected with `503` and `x-aibrix-error-no-canary-backends`; it is rejected before the model RPS
charge, and it never falls back to production pods. When the request resolves to no routing
strategy (`RouterNotSet`), the gateway routes it with `least-request` over the canary pods and logs
it, because the HTTPRoute path would not pin a pod. Only `true` is accepted; any other value,
including `false`, is a `400` (`invalid_canary_header`), and a missing header means production.
Production traffic still uses every routable pod, canary included, so a model must not mix engine
types between production and canary pods in v1. The model config profile is resolved from the full
pod list, so a canary pod cannot carry a profile of its own. Follow-ups to asynchronous video jobs
stay pinned to the job's pod even when they carry the canary header. While the feature is on, the
post-routing request counters carry a `canary` label (`true`/`false`). With the default `false`,
the header is ignored and routing is unchanged.

When `AIBRIX_DISABLE_RATE_LIMITING=true`, the gateway skips AIBrix user lookup, ignores the
`user` header as routing identity, and does not write user or model quota counters. The header
is still forwarded unchanged. Keep Redis configured when session affinity, asynchronous jobs,
state synchronization, or other gateway features require it. The per-replica
`requestsInflight` guard remains active. Because routing user identity remains empty, asynchronous
video jobs use the shared ownership scope; the unauthenticated `user` header does not isolate jobs
between callers in this mode.

---

### Streamed request bodies

The shared inference route streams request chunks before the plugin replies to
the headers. This is the default for Kustomize, Helm (HTTP, HTTPS and the Envoy
sidecar), and the local and standalone Envoy configurations. The dedicated
Videos policies still buffer requests.

```yaml
processing_mode:
  request_body_mode: STREAMED
send_body_without_waiting_for_header_response: true
```

The plugin holds the headers reply until the last chunk arrives. It routes the complete body
once, returns the selected backend in the headers reply, then acknowledges each chunk in order.
Envoy announces the mode per stream, so the plugin can also serve buffered requests.

**Deployment and upgrades**

Deploy a streaming-capable gateway plugin before updating the proxy configuration.
For managed Envoy, set `config.envoyGateway.extensionApis.enableEnvoyPatchPolicy`
to `true` in Envoy Gateway. Override the older plugin images in the Kustomize
release and VKE overlays and the older plugin and proxy images in the Helm
`stable.yaml` and `vke.yaml` profiles.

**Body assembly and limits**

When a valid `Content-Length` fits the limit, the plugin can copy fragments
into a single buffer as they arrive. A single data chunk needs no copy.
With no known length, it retains the fragments and joins them once at the end.
The plugin always checks the actual byte count.

AIBrix sets the request limit, connection buffer and HTTP/2 stream window to
4 MiB by default. In Helm, the window follows
`gateway.clientTrafficPolicy.connection.bufferLimit`. Configure both size limits
below under `gatewayPlugin.container.envs`. See the
[gateway guide](../../../docs/source/features/gateway-routing/gateway-plugins.rst#message-size-configuration)
for a 16 MiB example.

- Envoy stops reading a client whose body exceeds its buffer limit, and the plugin cannot
  release the chunks before it has seen the last one. The plugin therefore answers `413` above
  `AIBRIX_GATEWAY_MAX_STREAMED_REQUEST_BODY_BYTES`. If Envoy's limit is lower than that, the
  request ends with a `504` after `message_timeout` instead. For HTTP/1.1 the limit is the
  connection buffer limit. For HTTP/2 it is the stream window.
- One chunk can be as large as Envoy's buffer limit. Set `AIBRIX_GRPC_MAX_MESSAGE_SIZE_BYTES`
  at least 64 KiB above it so the protobuf wrapper also fits. The defaults include this space.
- Envoy removes `Content-Length`, so HTTP/1.1 backends receive `Transfer-Encoding: chunked`.
- `send_body_without_waiting_for_header_response` also applies to responses in
  `response_body_mode: STREAMED`. So that a `200` whose body turns out to be an error can still be
  answered with a proper error status, the plugin answers the response headers of a non-streaming
  language request only once the body is complete, if its `Content-Length` is at most 64 KiB.
  A larger body, or one without `Content-Length`, is forwarded as it arrives, and such an error
  cuts the response off.
- HTTP/2 requests that end with trailers are not supported: Envoy does not tell the plugin that
  the body is complete, and the request ends with a `504` after `message_timeout`.

## Gateway-Tracked Pod Metrics (`pkg/cache/cache_metrics.go`)

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_OUTPUT_RATE_MIN_SAMPLES` | int | `8` | Requests with known output tokens that must complete on a pod within one ~1-minute rate window before that window updates the pod's per-request output-token rate (`gateway_pod_output_tokens_per_request_second`). A window with fewer keeps the previous value, so a pod that completes fewer requests than this per minute keeps an old estimate; `gateway_pod_output_rate_age_seconds` shows its age. `load-balance` reads the rate as a pod's capacity and ignores an estimate older than 3 minutes. `0` lets a window with one completed request update it. Negative or unparseable values fall back to the default. Environment-only. | [../../cache/cache_metrics.go](../../cache/cache_metrics.go) |

---

## Response Processing

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_TTFT_THRESHOLD_S` | int (seconds) | `1` | Time-to-first-token threshold in seconds. Requests exceeding this are flagged in response processing. | [gateway_rsp_body.go](gateway_rsp_body.go) |
| `AIBRIX_GATEWAY_MAX_RESPONSE_BODY_BYTES` | int | `16777216` (16 MiB) | Per-request cap in bytes on non-streamed response body buffering before token-usage extraction. `0` disables the cap (unbounded buffering); negative or unparseable values fall back to the default. Bodies exceeding the cap are passed through unchanged without usage accounting and counted by `gateway_response_buffer_overflow_total`. | [pkg/constants/gateway.go](../../constants/gateway.go), [gateway_rsp_body.go](gateway_rsp_body.go) |

`AIBRIX_TTFT_THRESHOLD_S` can also be set per model with the top-level `ttftThresholdS` profile field; see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## Performance Telemetry Collector (`telemetry/`)

Opt-in, strategy-independent Phase 0 performance telemetry exporting low-cardinality native Prometheus metrics (`aibrix_perf_*`). Always-on scrape-time capacity (`aibrix_gateway_ready_replicas`) is exported independently by the cache with zero request-path cost.

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_PERF_COLLECTOR_ENABLED` | bool | `false` | Master switch for the performance telemetry collector. When `false`, the gateway registers zero `aibrix_perf_*` Prometheus series, allocates no per-request `perfState`, and performs zero per-request collector callbacks. | [cmd/plugins/main.go](../../../cmd/plugins/main.go), [telemetry/config.go](telemetry/config.go) |
| `AIBRIX_PERF_COLLECTOR_SAMPLE_RATE` | float64 | `0.1` | Sampling rate in `[0.0, 1.0]` for gateway-observed streaming `LastGeneratedOutputTime` scanning (when `engine_native` metrics are not active on the pod/endpoint, or when `AIBRIX_PERF_COLLECTOR_PAIRED_VALIDATION=true`) and async `RequestPerformanceRecord` sink export. `0` disables sampled `gateway_observed` TPOT tracking and sink export while keeping 100% unsampled Prometheus metrics (arrivals, completions, tokens, E2E, `engine_native` latencies, and `gateway_observed` TTFT). Invalid values fall back to `0.1`. | [telemetry/config.go](telemetry/config.go), [telemetry/collector.go](telemetry/collector.go) |
| `AIBRIX_PERF_COLLECTOR_PAIRED_VALIDATION` | bool | `false` | Forces `gateway_observed` TTFT (on all streaming requests) and `gateway_observed` TPOT (on sampled streaming requests) alongside `engine_native` metrics so operators can measure live paired MAPE (`engine_native` vs `gateway_observed`) without disabling engine metrics. | [telemetry/config.go](telemetry/config.go), [telemetry/collector.go](telemetry/collector.go) |
| `AIBRIX_PERF_COLLECTOR_SINK_PATH` | string | `""` | Optional JSONL export target (`stdout`, `-`, `stderr`, or a filesystem path) for sampled ZDR-safe `RequestPerformanceRecord` entries (strictly numeric measurements and low-cardinality metadata; never prompt/response text or PII). Filesystem targets are opened append-only with mode `0600` and have no built-in rotation or size cap (manage externally via logrotate/sidecar, or use `stdout` with container log collection). Empty disables the async sink with zero goroutines or channels. | [telemetry/config.go](telemetry/config.go), [telemetry/sink.go](telemetry/sink.go) |
| `AIBRIX_PERF_COLLECTOR_SINK_BUFFER_SIZE` | int | `4096` | Bounded channel capacity for the non-blocking async JSONL record sink. When saturated, new records are dropped immediately and counted by `aibrix_perf_collector_dropped_records_total{reason="buffer_full"}` without stalling `ext_proc`. | [telemetry/config.go](telemetry/config.go), [telemetry/sink.go](telemetry/sink.go) |

When `AIBRIX_PERF_COLLECTOR_ENABLED=true`, `aibrix_perf_requests_completed_total` records each tracked request (once a known model is resolved) under one `status` label: `success` (normal completion or gateway-handled 2xx reply), `rejected` (pre-inference gateway-local 4xx/5xx rejections such as validation 400, policy denial 403, rate-limit/inflight 429, or no-ready-pods/routing 503), `cancelled` (client EOF or context/stream cancellation before completion), or `error` (post-dispatch/inference failures such as PD prefill failures, upstream 4xx/5xx responses, response-body errors, decode watchdog kills, server shutdown 503, or recovered panics). Requests rejected before a model is resolved (for example, `RequestHeaders` API-key 401s) are not tracked. `aibrix_perf_gateway_e2e_ms` measures from `RequestHeaders` arrival (`RoutingContext.RequestTime`, before Envoy request-body buffering) to completion.

When engine responses include prefix-cache usage (`prompt_tokens_details.cached_tokens`, `input_tokens_details.cached_tokens`, or Anthropic `cache_read_input_tokens` / `cache_creation_input_tokens`), `aibrix_perf_tokens_total` records `cached_input`, `computed_input`, and `input_with_cache_metrics` together so `cached_input / input_with_cache_metrics` remains unbiased across requests lacking cache reporting. On disaggregated PD requests (`PrefillStartTime` set), `cached_tokens` is read exclusively from the prefill pod's response (never falling back to the decode pod's post-KV-transfer `cached_tokens`). When engines emit per-request `"metrics"` payloads (vLLM `v0.25.0+` with `--enable-per-request-metrics` on `/v1/chat/completions` and `/v1/completions`, and `v0.30.0+` on `/v1/responses`, including streaming `response.metrics`), the collector exports `aibrix_perf_ttft_ms{source="engine_native"}` (from `time_to_first_token_ms`, excluding queue wait), `aibrix_perf_engine_queue_wait_ms` (from `queue_time_ms`), `aibrix_perf_prefill_ms` (from `time_to_first_token_ms`), `aibrix_perf_generation_ms` (from `generation_time_ms`), and `aibrix_perf_tpot_ms{source="engine_native"}` (from `mean_itl_ms`, falling back to `generation_time_ms / (output_tokens - 1)` when `mean_itl_ms` is absent, `output_tokens >= 2`, and the request is not multi-candidate); on disaggregated PD requests only decode-side `aibrix_perf_generation_ms` and `aibrix_perf_tpot_ms` are recorded because decode-pod `queue_time_ms`/`time_to_first_token_ms` exclude prefill-pod execution.

When `engine_native` TTFT or TPOT is absent (including disaggregated PD TTFT, SGLang, Anthropic `/v1/messages`, or vLLM without `--enable-per-request-metrics`) — or when `AIBRIX_PERF_COLLECTOR_PAIRED_VALIDATION=true` — the collector falls back to zero-allocation endpoint-aware streaming observations (`source="gateway_observed"`). `aibrix_perf_ttft_ms{source="gateway_observed"}` measures from dispatch origin (`PrefillStartTime` on disaggregated PD, else post-routing request dispatch) to the first generated output delta across `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, and `/v1/messages`, ignoring metadata-only frames (`role`-only deltas, empty `choices`, `[DONE]`, `response.created`, `message_start`, `ping`). `aibrix_perf_tpot_ms{source="gateway_observed"}` samples `AIBRIX_PERF_COLLECTOR_SAMPLE_RATE` of streams (auto-skipping pods/endpoints already emitting `engine_native` generation/TPOT metrics unless paired validation is enabled) and requires single-candidate streams (`n <= 1 && best_of <= 1`), `output_tokens >= 4`, and generation span `>= 10 ms` (suppressing merged single-chunk SSE bursts for both TTFT and TPOT). Because `gateway_observed` TPOT divides `(LastGeneratedOutputTime - FirstGeneratedOutputTime)` by `output_tokens - 1`, it assumes roughly one output token per SSE chunk; when chunks carry multiple tokens (for example, `stream_interval > 1`, speculative decoding multi-token bursts, or intermediate proxy coalescing), `gateway_observed` TPOT can be biased low (the `10 ms` guard catches fully merged bursts only). For concurrency-vs-latency curves, zero-RTT process-local replica snapshots populate `aibrix_perf_concurrency_{ttft_ms_sum,ttft_count,tpot_ms_sum,tpot_count,running_sum}` grouped by 7 bounded `concurrency_bucket` values (`<=4`, `5-8`, `9-16`, `17-32`, `33-64`, `65-128`, `129+`), where `running_sum` sums midpoint total replica concurrency (`0.5*(running_at_first_token + running_at_end) + 1`) so aggregate decode throughput is `1000 * rate(aibrix_perf_concurrency_running_sum) / rate(aibrix_perf_concurrency_tpot_ms_sum)`.

---

## Pod Blacklist (`blacklist/`)

How the gateway stops routing to a broken or overloaded pod is described in [blacklist/README.md](blacklist/README.md).

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_POD_BLACKLIST_ENABLED` | bool | `false` | Master switch for the whole pod blacklist (background probe sweep, load-outlier sweep, flaky re-add, request failures and quarantine). Unset, empty, `false` or `0` leaves every path a no-op and starts no background work, so healthy-fleet routing matches the pre-blacklist behaviour. Set to `true` (or `1`) to enable. The per-request load-imbalance gate is unaffected and runs with the blacklist on or off (see [Load Balance Router](#load-balance-router-algorithmsload_balancego)). | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go), [gateway_blacklist.go](gateway_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD` | int | `0` | Upstream failures in a row that block the pod that served them. **Off by default**: the request-failure source is opt-in, separately from `AIBRIX_POD_BLACKLIST_ENABLED`, which does not turn it on. Set it above `0` (the value is the failures needed, so `5` blocks on the fifth) to enable it; it is only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. A failure is a 502, 503 or 504 in the response headers the gateway receives, sent by the engine or by a proxy in front of it. A bare 500 (which an engine also returns for a request that made it throw), a 4xx, a 429, a 501, a stream that closes early and a client that leaves never count. **A response Envoy generates itself does not count either**: on the pinned Envoy (1.33), ext_proc is skipped for Envoy's own local replies, so a connection refused or reset before any response, and a route timeout, never reach this source; the probe sweep is what finds a pod that refuses connections. The source needs the ext_proc response header mode to be `SEND`, Envoy's default, which the shipped manifests keep. Any other response from the pod, or a pause of more than `AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_STREAK_GAP` (default 1 minute) between two failures, starts the count over. The first block lasts 1 minute and each further one doubles it, up to 10 minutes; once a block ends the pod is routable again and its next failure blocks it again at once, until 10 responses in a row that are not failures, or 20 minutes without a block, end that probation. A healthy probe sweep does not lift or shorten a request block. State is kept per gateway replica, so each replica needs the threshold on its own traffic and replicas can disagree while a block runs. `0` leaves the probe sweep, the load-outlier sweep and the flaky re-add as they are. The block is soft, like every other: `AIBRIX_POD_BLACKLIST_MAX_EXCLUDED_PERCENT` applies, and a model with one pod keeps routing to it (the block is still recorded and counted). Counted by `gateway_pod_blacklist_exclusions_total{reason="request_failures"}` (first blocks) and `{reason="request_failures_probation"}` (re-blocks on probation), with every failure seen by `gateway_pod_blacklist_request_failures_total{status,outcome}`. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go), [gateway_blacklist.go](gateway_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_MAX_EXCLUDED_PERCENT` | int | `50` | Most of the pods a request considers that the blacklist may exclude, as a percentage (0-100). When more than this share of them is excluded, the request is routed across all of them as if none were: excluding most of a model's pods leaves the few that remain to carry its traffic, and a verdict wrong for many pods at once (a network fault on the gateway's side, say) is more likely than most of a fleet failing together. At the default one pod of two, two of four and three of eight may be excluded, two of three may not, and a model with one pod never excludes it. `100` turns the cap off, so only a model with every pod excluded is routed across. Counted by `gateway_pod_blacklist_fallback_total{reason="over_cap"}`. For a PD request the cap is taken over the serving pods (prefill, decode, combined), not the encoders, and the request also ignores the blacklist when the pods it leaves give the PD router no RoleSet to route to, counted as `reason="roleset_incomplete"` (see [blacklist/README.md](blacklist/README.md#prefill-decode-and-encode-pods)). Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_PROBE_INTERVAL` | duration | `300s` | How often the background probe sweep probes every routable pod, as a Go duration (`5s`, `300s`, `5m`). A pod is blacklisted after 3 failing sweeps in a row and its block lifted after 2 healthy ones, so this sets how fast both happen; every sweep sends `GET /health` (and `GET /v1/models` to vLLM and SGLang pods) to every pod, so a short interval multiplies that traffic. Must be positive and at most `15m`: an entry untouched for 30 minutes is pruned, and with it the count of failing sweeps. Any other value falls back to the default. Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_PROBE_DEAD_DURATION` | duration | `1h` | How long the probe sweep blacklists a pod it found dead (`GET /health` failing, or `GET /v1/models` answering 2xx with a body that is not a model list), as a Go duration (`1h`, `90s`). Every further 3 dead sweeps renew the block, and 2 healthy sweeps in a row lift it early. Must be positive; any other value falls back to the default. The default is deliberately far longer than the 1-minute backoff a degraded pod gets, so a stale registration is not handed real traffic every few minutes; a value shorter than 3 sweeps lets the block lapse before the next dead verdict renews it. Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_BASE_DURATION` | duration | `1m` | How long the first block of a pod lasts, as a Go duration (`1m`, `5m`); each further block doubles it, up to a cap of `10m`. It applies to every block the ordinary breaker puts on a pod: one from the request-failure source (`AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD`) and one from a degraded probe sweep. A block is not extended by the failures a pod answers with while it lasts, so a longer base is for tests that must keep a block in place for minutes. Must be positive and at most `10m`; any other value falls back to the default. Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go) |
| `AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_STREAK_GAP` | duration | `1m` | Longest pause between two upstream failures that still count as in a row for `AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD`, as a Go duration (`1m`, `10s`). A failure later than this after the previous one starts a new count, so failures minutes apart on a pod with little traffic never add up to a block. Must be positive; any other value falls back to the default. Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on and the threshold is above `0`. | [blacklist/pod_blacklist.go](blacklist/pod_blacklist.go) |
| `AIBRIX_LOAD_OUTLIER_MIN_GAP` | int | `16` | Minimum absolute gap in engine-reported running+waiting requests that a pod must have over the mean of its peers before the load-outlier sweep excludes it. Without it a pod a few standard deviations above identical, near-idle peers (for example loads `[0, 0, 1]`) would qualify. Only consulted when `AIBRIX_POD_BLACKLIST_ENABLED` is on. | [blacklist/pod_load_blacklist.go](blacklist/pod_load_blacklist.go) |

---

## Redis Connections

Direct connections normalize `REDIS_HOST` and `REDIS_PORT`, accepting both bare
IPv6 hosts (for example, `::1`) and bracketed IPv6 hosts (`[::1]`).

In Sentinel mode, the gateway's shared client, asynchronous job store, cache
admission and routing-read clients, and session-affinity router each have an
independent failover client and connection pool.
All use the startup Redis configuration snapshot, including data and Sentinel
credentials. A `+switch-master` notification invalidates old-master connections
in all five pools, even when the old master remains reachable. The asynchronous
job store keeps go-redis internal retries disabled and context-based timeouts
enabled.
The cache admission client also disables internal retries to avoid counting a
non-idempotent admission script twice. All derived clients enable context
deadlines, including in direct mode, so a stalled socket respects the admission
and routing-read budgets. The shared direct client's timeout policy is unchanged.

Code embedding the gateway with a Sentinel client must use
`utils.GetRedisClients()` and pass the returned object to
`gateway.NewServerWithRedisClients` and `cache.InitOptions.RedisClients`.
Copying a failover client's `Options()` into `redis.NewClient()` does not preserve
its pool invalidation callback. Legacy direct-client constructors remain supported;
they reject bare Sentinel clients to prevent incomplete failover wiring.
Use `utils.GetRedisClientsWithError()` and `cache.InitWithOptionsChecked()` when
startup must report errors to the caller. Cache initialization normalizes the
legacy direct client at the boundary and rejects conflicting inputs before
initializing any workers. Legacy constructors log invalid inputs and return nil;
they do not silently replace a rejected Sentinel dependency with a memory store.
The caller closes the shared pool through `RedisClients.Close`; each component
closes the independent pools it derives. Server shutdown releases the async job
pool exactly once, including concurrent shutdown calls, and stops the session
router; cache shutdown releases admission and read pools. The server keeps only
`RedisClients` and borrows its `Shared()` client for authorization and quotas.

Routing reads and session affinity retain separate pools despite similar timeout
settings. Periodic session reconciliation can issue a batch of reads; keeping it
isolated prevents that work from consuming the request-path routing pool.

Sentinel pools log successful connection address changes with `pool`,
`previousAddress`, and `address` fields. Initial connections log at verbosity 2.
These logs observe new connections rather than the arrival of a Sentinel notification.
go-redis's master-discovery log does not identify which consumer pool connected,
so it cannot replace these pool-specific diagnostics.
They do not include credentials.

---

## Prefix cache synchronization (`prefixsync/`)

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_PREFIX_CACHE_SYNC_ENABLED` | bool | `false` | Share the prefix hash table across gateway replicas through Redis. | [cmd/plugins/main.go](../../../cmd/plugins/main.go) |
| `AIBRIX_PREFIX_CACHE_SYNC_PERIOD` | duration | `10s` | How often each gateway publishes its prefix cache updates. Others apply them as they arrive. | [prefixsync/sync.go](prefixsync/sync.go) |

---

## Prefix Cache Router (`algorithms/prefixcache/router.go`)

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE` | string | `"character"` | Tokenizer type for prefix cache hashing. Options: `character`, `tiktoken`, `remote`. | [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go) |
| `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` | int | `1` | Factor multiplied by the standard deviation of pod loads when selecting among prefix-matched pods (`pod.req ≤ mean + factor × σ`). | [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go) |
| `AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR` | float64 | `1.5` | Prefix-matched pods with more than `max(c, 1) × (mean + 1)` running requests are skipped, where `c` is this factor. Applies only when `prefix-cache` routes on its own, with the auto-blend off (`AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0`). Unlike the `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` check, which cannot skip any pod in a pool of five or fewer at a factor of `2`, it applies to pools of any size. Values between `0` and `1` are treated as `1`; `0`, negative or unparsable values use the default `1.5`. To effectively disable the cap, set a large value such as `100`. Environment-only. | [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go) |
| `AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS` | bool | `true` | Keep the request's `tools`, and the legacy `functions`, in the prompt text used for prefix matching, since chat templates commonly render tools ahead of the messages. Set to `false` to leave both out. On SGLang pods (`model.aibrix.ai/engine: sglang`), `tool_choice` is applied the way SGLang renders it: `"none"` leaves the tools out and a named function keeps only that tool; vLLM renders every tool, so its requests keep them all. In KV-sync mode, chat requests tokenized through the remote chat template always forward the raw `tools` to the tokenizer, independent of this flag, since the template itself decides where tools go. | [util/routing_text.go](util/routing_text.go) |
| `AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS` | string | `messages,input,prompt,contents,system,instructions,instruct,query,documents,questions,state,items` | Comma-separated top-level request fields kept in the prompt text whatever their size or type. The prompt text is read from every request body by shape. Every other field is dropped, whatever its type or size, so a parameter that only later turns carry (`stop_token_ids`, `guided_grammar`, `chat_template`, ...) cannot break the prefix between turns. Setting this variable replaces the default list; it does not add to it. Fields named in `AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS` are kept anyway, and that list defaults to the conversation fields (`messages`, `input`, `prompt`, and the rest of the trailing default), so a custom prompt list still keeps those while dropping `system`, `instructions` and `instruct` unless it names them. A request whose prompt is in a field that is in neither list gives no prompt text and is counted by `aibrix_prefix_cache_routing_text_fallback_total`. `images`, `audio` and `videos` are always kept when they hold an array or a string, as prompt media; an object there, such as OpenAI chat's `audio` reply-voice settings, is dropped. The prompt text has two forms: a canonical key for prefix matching (`RoutingContext.PrefixText()`), and plain text (`routingCtx.Message`) for prompt-size estimates (VTC, `PromptTokens`, config-profile `promptTokensGte`/`promptTokensLt`), logs, and KV-sync tokenization off the chat path. Because the plain text holds every prompt field, these estimates count more than the conversation: the text of `system`, `instructions`, role names and, while `AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS` is on, every string in the `tools`/`functions` definitions. A request with large tool schemas estimates noticeably more prompt tokens than with the per-API extraction this replaced, which counted the message text only, so review VTC and `promptTokensGte`/`promptTokensLt` thresholds set against the old estimates. `RoutingContext.PromptLength`, which the SLO queue, in-flight tracking and PD routing read, counts the same text. | [util/routing_text.go](util/routing_text.go) |
| `AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS` | string | `query,documents,messages,input,prompt,contents,state,questions,items` | Comma-separated top-level fields placed last in the prompt text, in this order: the parts an engine renders ahead of the conversation (a rerank query before its documents, chat documents before the messages, as RAG templates place them), then the conversation fields that grow with every turn, then the parts an engine renders after them. The last field is left open in the key, so a later turn of a conversation extends the key of an earlier one. | [util/routing_text.go](util/routing_text.go) |
| `AIBRIX_PREFIX_CACHE_ROUTING_IGNORED_FIELDS` | string | `(empty)` | Comma-separated top-level fields left out of the prompt text even when a prompt, trailing or media list would keep them. Unlisted fields are already dropped, so the default is empty. For this and the other two field lists, an unset or empty value keeps the default: a list can be replaced, not cleared. Requests whose JSON body gives no prompt text are counted by `aibrix_prefix_cache_routing_text_fallback_total`; multipart uploads are not. | [util/routing_text.go](util/routing_text.go) |
| `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_IMAGE`, `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_AUDIO`, `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_VIDEO` | float | `0.90` for all three | Share of the prefix-cache match score one `image_url`, `audio_url` or `video_url` chat part takes when it is the request's only media, in `[0, 0.95]`. A weighted part is matched as a unit by its type, normalized URL, other members and the request's `mm_processor_kwargs` and `media_io_kwargs` for its modality, and credited only when all of it matches. Unset or empty values keep the defaults. `0` matches that part type as text; set all three to `0` to disable media weighting. Malformed, negative or non-finite values are `0`; values above `0.95` are capped. Applies to `prefix-cache` with a local tokenizer only. | [util/media_url.go](util/media_url.go) |
| `AIBRIX_PREFIX_CACHE_MEDIA_URL_SORT_QUERY` | bool | `true` | Sort the query parameters of a weighted media URL by name before matching. | [util/media_url.go](util/media_url.go) |
| `AIBRIX_PREFIX_CACHE_MEDIA_URL_DROP_QUERY` | bool | `false` | Drop the whole query string of a weighted media URL before matching. Merges URLs whose query selects different content. | [util/media_url.go](util/media_url.go) |
| `AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER` | bool | `false` | Use a remote HTTP tokenizer service instead of the local tokenizer. Requires `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE=remote`. | [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go) |
| `AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED` | bool | `false` | Enable KV cache event synchronization across gateway replicas. When `true`, also requires `AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true`. | [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go) |
| `AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT` | string | `""` | Optional fixed remote tokenizer endpoint URL (e.g. a Service in front of the inference pods) that every model's tokenizer uses, taking precedence over per-pod discovery. Global: only set when all models share one tokenizer endpoint. | [pkg/constants/kv_event_sync.go](../../constants/kv_event_sync.go) |
| `AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENGINE` | string | `""` | Tokenize API protocol (`vllm` or `sglang`, case-insensitive) used with `AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT` and per-model service endpoints. Unset values, or unrecognized values (logged with a warning), follow the engine label of the model's ready pods. | [pkg/constants/kv_event_sync.go](../../constants/kv_event_sync.go), [algorithms/prefixcache/router.go](algorithms/prefixcache/router.go), [algorithms/prefixcache/tokenizer_pool.go](algorithms/prefixcache/tokenizer_pool.go) |
| `AIBRIX_PREFIX_CACHE_KV_EVENT_PUBLISH_ADDR` | string | `""` | ZMQ publish address for KV cache events. Used when KV event sync is enabled. | [pkg/constants/kv_event_sync.go](../../constants/kv_event_sync.go) |
| `AIBRIX_PREFIX_CACHE_KV_EVENT_SUBSCRIBE_ADDRS` | string | `""` | ZMQ subscribe addresses for KV cache events (comma-separated). Used when KV event sync is enabled. | [pkg/constants/kv_event_sync.go](../../constants/kv_event_sync.go) |

### Remote Tokenizer Pool (`algorithms/prefixcache/router.go`)

These configure the pool of remote tokenizer connections used when `AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true`.

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_VLLM_TOKENIZER_ENDPOINT_TEMPLATE` | string | `"http://%s:8000"` | HTTP endpoint template for tokenizer pods. `%s` is replaced with the pod name. |
| `AIBRIX_TOKENIZER_HEALTH_CHECK_PERIOD` | duration | `30s` | How often to health-check tokenizer pool members. |
| `AIBRIX_TOKENIZER_TTL` | duration | `300s` | TTL for cached tokenizer connections in the pool. |
| `AIBRIX_MAX_TOKENIZERS_PER_POOL` | int | `100` | Maximum number of tokenizer connections in the pool. |
| `AIBRIX_TOKENIZER_REQUEST_TIMEOUT` | duration | `5s` | Timeout for individual remote tokenizer requests. |

`AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` can also be set per request by the model config profile (`routingConfig.prefixCache.standardDeviationFactor`); see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## Load Balance Router (`algorithms/load_balance.go`)

The load-imbalance gate below is applied centrally by the gateway (`selectTargetPod` in
`gateway.go`), once per request, ahead of whichever strategy actually routes it — not just when
`load-balance` is selected. It restricts candidates to the least-loaded pods before that
strategy runs when load is severely skewed, and it **is** applied to the Prefix Cache and
Preble routers (this replaces the prefix-cache-specific gate that used to live in
`prefixcache/router.go`; see the deprecation note under [Variable Dependency
Notes](#variable-dependency-notes)). It is exempted only for exclusive strategies (`pd`,
`slo*`), which manage their own pod subsets and would have that management disrupted by a
blanket running-request-count filter applied ahead of time. It is applied whether or not the
pod blacklist is on (`AIBRIX_POD_BLACKLIST_ENABLED`); with the blacklist on, pods it has
excluded are removed first and the gate narrows the rest. It does not participate in
multi-strategy soft-scoring (`ScoreAll`) for strategies blended alongside `load-balance` — see
`AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT` below for how `load-balance` itself gets
silently blended into other strategies to compensate.

**TODO / known limitation:** the gate compares raw running-request count, with no notion of a
pod's capacity. In a heterogeneous pool this conflates "carrying a lot of work" with
"overloaded" — a replica that's simply *faster* than its peers is expected to carry more
concurrent requests without being more loaded (the same capacity signal `load-balance`'s own
score uses), but this gate can still flag it as a hotspot and exclude it from routing before any
strategy's capacity-aware scoring gets a chance to run. See `getTargetPodListOnLoadImbalance` in
[algorithms/load_balance.go](algorithms/load_balance.go).

When `load-balance` is the (sole, non-blended) strategy that routes the request and multiple
pods tie on the lowest effective-load score, `Route()` breaks the tie using least combined
GPU+CPU KV-cache usage (falling back to a random pick if cache metrics are unavailable for the
tied pods) — the same secondary-signal pattern the Prefix Cache router uses to break ties in
prefix-match percentage via request count.

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_LOAD_BALANCE_IMBALANCE_FACTOR` | float64 | `2.0` | Gate multiplier for 3+ pods: gate fires when `max_req > factor × (mean_req + 1)`. Ignored for 2-pod clusters (the relative check never holds there). | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP` | int | `8` | Minimum absolute gap (`max_req − min_req`) required to trigger the load-imbalance gate. For 2 pods this is the sole trigger; for 3+ pods it is required alongside the factor check. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_QUEUED_WEIGHT` | float64 | `0` | Weight λ of engine-queued requests (`num_requests_waiting`) added to the running count in the score: `(running + λ·queued) / capacity × …`. The default `0` scores on running requests only, since the gateway's running count already includes requests queued inside the engine; raise it only if you want queued work to count extra. Non-positive values fall back to the default. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_KV_PRESSURE_ALPHA` | float64 | `2.0` | Strength α of the KV-pressure penalty: the score is multiplied by `1 + α·(1 − kv_free)²`. Non-positive values fall back to the default. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_KV_CRITICAL_FREE` | float64 | `0.10` | Free-KV-cache fraction below which a pod scores `+Inf` from `load-balance`. When `load-balance` is the sole routing strategy this excludes the pod outright (falling back to the pod with the most KV headroom if every pod is below the threshold, instead of failing the request). When `load-balance` is blended with other strategies (the default for most requests — see "Router Selection / Auto-Blend" below), a `+Inf` score is only a strong penalty, not an exclusion: another strategy can still select the pod. Non-positive values fall back to the default. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_CAPACITY_SIGNAL` | string | `per-request` | The metric `load-balance` divides a pod's load by. `per-request`: output tokens per second of one request's time on the pod (`gateway_pod_output_tokens_per_request_second`), which does not grow with the share of traffic a pod receives; an estimate last updated more than 3 minutes ago is not used. `total`: the pod's total output tokens per second, the signal before #3491, which below saturation follows the traffic a pod receives (#3450). Any other value is logged and treated as `per-request`. Environment-only. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_CAPACITY_EXPONENT` | float64 | `2.0` | Exponent β of the capacity in the score, `load / capacity^β`, with the `per-request` signal. `2` prefers faster replicas as strongly as the total-rate signal did; `1` sends slower replicas more of the load (see [load_balance.md](algorithms/load_balance.md#why-the-capacity-is-squared)). Replicas with equal capacity score by load alone at any value. Not applied to `AIBRIX_LOAD_BALANCE_CAPACITY_SIGNAL=total`. Non-positive values fall back to the default. Environment-only. | [algorithms/load_balance.go](algorithms/load_balance.go) |
| `AIBRIX_LOAD_BALANCE_CAPACITY_WARMUP` | duration | `60s` | While any candidate pod became routable less than this long ago, `load-balance` gives every candidate the same capacity (`1.0`), so the score is load × KV penalty. A new pod's first capacity estimates are not comparable with the others' (see [load_balance.md](algorithms/load_balance.md)). The window stays on for a whole rolling update or scale-up plus this duration. `0` disables it. Any other non-positive or unparseable value falls back to the default. Environment-only. | [algorithms/load_balance.go](algorithms/load_balance.go) |

The five `AIBRIX_LOAD_BALANCE_*` gate and score variables can also be set per request by the model config profile (`routingConfig.loadBalance.*`); see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## Least-Request Top-K Router (`algorithms/least/request_top_k.go`)

Strategy name `least-request-top-k`. Plain `least-request` always resolves to the single
least-loaded pod, so when several gateway replicas read the same Redis-backed running-request
counter and decide at the same moment, they can all send their next request to that pod. This
router instead picks uniformly at random among the ready pods that are both among the `K`
least-loaded and within `epsilon` requests of the least-loaded pod's count. It is also a scorer
(`ScoreAll`), so it can be blended with other strategies; it is the load-count scorer that the
[auto-blend](#router-selection--auto-blend-algorithmsroutergo) appends by default, so the variables below
apply to every auto-blended request, not only to requests that name this strategy.

A pod that has just become eligible reads as count `0` and would otherwise be the sole eligible
candidate until it catches up. To prevent that, a pod's effective count is raised by a penalty
that starts at the lowest count among the already-warm pods and decays linearly to `0` over the
ramp window. The window is measured from when this gateway first sees the pod routable (Ready,
with an IP, not terminating or draining), not from when the pod was created, so time spent
Pending or loading a model does not use it up. Ramp state is local to each gateway; a gateway
that has just restarted sees every pod as new, so with no warm pod to compare against it applies
no penalty until some pods age out of the window. The clock is kept, not restarted, when a pod
flaps NotReady or is re-added with the same IP within 60 seconds; a new IP, or a longer gap, starts
it over.

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_ROUTING_LEAST_REQUEST_TOP_K` | int | `5` | `K`: how many of the least-loaded ready pods are eligible. Should be at least the number of gateway replicas deciding concurrently. Must be positive; any other value falls back to the default. | [algorithms/least/request_top_k.go](algorithms/least/request_top_k.go) |
| `AIBRIX_ROUTING_LEAST_REQUEST_TOP_K_EPSILON` | int | `4` | A pod is eligible only if its count is within this many requests of the least-loaded pod's. Combined with `K` as an AND. Must be positive; any other value falls back to the default. The default is a starting point, not a validated one: tune it to the deployment's typical running-request count. | [algorithms/least/request_top_k.go](algorithms/least/request_top_k.go) |
| `AIBRIX_ROUTING_LEAST_REQUEST_TOP_K_RAMP_WINDOW` | duration | `300s` | Window over which a newly routable pod's ramp penalty decays to `0`, counted from the first time the gateway sees the pod routable. `0` disables the ramp. Any other non-positive or unparseable value falls back to the default. | [algorithms/least/request_top_k.go](algorithms/least/request_top_k.go) |

These are read once at startup and are environment-only (no `routingConfig` override).

---

## Router Selection / Auto-Blend (`algorithms/router.go`)

`RouterManager.Select` silently blends `load-balance` and [`least-request-top-k`](#least-request-top-k-router-algorithmsleastrequest_top_kgo)
behind whatever strategy a caller actually asked for, so no single strategy can keep steering
traffic at an already-hot pod even without going through the central load-imbalance gate above.
The caller never sees this: `ctx.Algorithm`, response headers, and `Validate()` all continue to
reflect exactly what was requested. The blend is skipped entirely for exclusive strategies
(`pd`, `slo*`), for an explicit, standalone `load-balance` selection, and for a bare
`session-affinity` selection, all of which must keep running their own dedicated routing logic.
`session-affinity`'s own scoring is binary (1 for its resolved pod, 0 for everything else), so
any load-balance weight below its own could never change the outcome anyway — blending it in
would be dead weight at best. A bare `prefix-cache` request, whose scoring is graded rather than
binary, still uses a 5:4 (1.25:1) ratio against `load-balance` instead of the flat weight-1
append, and does not receive `least-request-top-k`, so the cache-affinity signal wins an exact-tie
disagreement without masking real load imbalance.

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT` | int | `1` | Weight coefficient for the silently-appended `load-balance` scorer. Set to `0` to disable the whole auto-blend feature. | [algorithms/router.go](algorithms/router.go) |
| `AIBRIX_ROUTING_AUTO_BLEND_LEAST_REQUEST_WEIGHT` | int | `1` | Weight coefficient for the silently-appended `least-request-top-k` scorer. It is added only when neither `least-request` nor `least-request-top-k` is already in the strategy (an explicit weight of `0` on either also suppresses it), and is needed so multi-port/data-parallel pod routing keeps working under the blend. Plain `least-request` is not used here because every gateway replica would score the same single least-loaded pod best. The variable keeps its `LEAST_REQUEST` name for compatibility. Set to `0` to omit it from the blend. | [algorithms/router.go](algorithms/router.go) |
| `AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT` | int | `5` | Primary weight used when auto-blending a bare `prefix-cache` request. With the matching load-balance weight this is a 5:4 (1.25:1) lean toward cache affinity. `0` is rejected with a warning and the default is used. | [algorithms/router.go](algorithms/router.go) |
| `AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_LOAD_BALANCE_WEIGHT` | int | `4` | `load-balance` weight paired with `AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT` for a bare `prefix-cache` request. `0` leaves those requests with prefix-cache scoring alone. | [algorithms/router.go](algorithms/router.go) |

The four `AIBRIX_ROUTING_AUTO_BLEND_*` weights can also be set per request by the model config profile (`routingConfig.autoBlend.*`); see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## Candidate Stage (`algorithms/candidates.go`)

Defaults to `64` (evaluated per model, per request on routable pods: models with 64 or fewer
routable pods are unaffected; a model autoscaling across 64 replicas switches paths mid-traffic,
visible in `aibrix_routing_candidate_selections_total`; set `0` to disable). When `AIBRIX_ROUTING_CANDIDATE_K` is above 0, `selectTargetPod` narrows the ready
pods to K pods before the load-imbalance gate and the router run. The gate and every strategy then
read running counts, from Redis when it is configured, for those K pods only, which bounds the
per-request routing work by K instead of the number of ready pods (RFC #3188). When the
[pod blacklist](blacklist/README.md) is on and has active exclusions, it first drops excluded pods
from the bounded scout before ranking (cap-aware; up to 4K lookups plus any prefix-finder pods, or
the ready pods when 2×4K ≥ N), then filters the K candidates afterwards (with full-fleet reselects
counted by `gateway_pod_blacklist_reselect_total`), so per-request lookups stay O(K) however many
pods are tracked and zero when nothing is excluded.

The K pods are chosen by the strategies themselves, from a scout: 4K ready pods drawn at random
(the whole fleet when that would cover half of it or more), plus up to K pods a strategy finds
directly, which for `prefix-cache` are the holders of the request's longest cached prefix. Each
strategy that can estimate its score from memory (`types.CandidateScorer`) scores the scout
without Redis: `prefix-cache` from its prefix index, `load-balance` and `least-request` from this
gateway's own running counts plus the other gateways' counts from the remote running reader
(default `1s` sweep of `aibrix:rrq:*`), and the `least-*` strategies from
the scraped metrics they already read.
These estimates are normalized and weighted exactly as the router blends its scores, the best
`K/2` scouted pods are kept, ties broken at random, and the other slots go to pods drawn at random
from the whole fleet. The random half keeps lagging estimates from offering the router the same
few pods on every request, and keeps the candidates representative of the fleet for the checks
that compare a pod with its pool (with three quarters ranked, the gate fires against hot prefix
holders in simulation). A request's prefix holders, its least-loaded pods and the pods with
the most KV headroom therefore compete for the same K slots. Estimating only the scout keeps the
stage's own work bounded by K once N > 8K. For K < N <= 8K (such as 64 < N <= 512 at the default
K=64), the whole-fleet scout still estimates every ready pod in memory, so the stage narrows
per-request Redis reads rather than gateway CPU or allocations (estimating every pod costs about a
microsecond per pod and strategy, and single-gateway or no-Redis setups see little benefit below 8K
pods); in simulation (`algorithms/candidatesim/RESULTS.md`), `K=64` with `prefix-cache` and 1 s
remote-running refresh also carries roughly 7–16% mean/median latency overhead in that mid-size
band (more under heavy-tailed load, while `prefix=false` stays within 1–4%). Strategies without an estimate (`random`, `power-of-two`) get K pods drawn at random.

The flat candidate stage applies only when every strategy in the resolved strategy, including the auto-blend,
is candidate-safe: it judges pods only by the pods it is given, with no fleet-wide state of its
own. These are `least-request`, `least-request-top-k`, `load-balance`, `prefix-cache`, `random`,
`power-of-two` and the other `least-*` strategies. The exclusive `pd` router runs its own
RoleSet-aligned two-level candidate stage (`algorithms/pd/router/candidate_stage.go`, RFC #3620)
using the same `AIBRIX_ROUTING_CANDIDATE_K` knob: it bypasses fleets with `N_p ≤ K && N_d + N_c ≤ K`
or when `AIBRIX_BUCKET_SERVE` is enabled, guarantees RoleSet pairing (≥1 prefill and ≥1 decode per
kept RoleSet) and encoder preservation, and bounds `|P_cand| ≤ K` and `|D_cand| + |C_cand| ≤ K` so
downstream Redis `aibrix:rrq:*` reads and scoring stay `O(K)` (note: prefix-cache seeding still
builds an eligible-prefill key set in `O(N_p)` so `MatchPrefix` can find holders across the fleet
without leaking filtered or blacklisted pods). Any other strategy, such as `vtc-basic`,
`session-affinity`, the queue router, `external` or `slo*`, keeps every ready
pod. It also does nothing when there are K ready pods or fewer. When a per-replica inflight cap is
set, its saturation filter runs on the candidate set, not on every ready pod, so the capped
deployment keeps the bounded read; if every candidate is at the cap, the request returns the usual
429 instead of falling back to the full ready set.

The scoring formulas are unchanged, but checks that compare a pod with the rest of its pool now
compare it with the candidates: the load-imbalance gate's spread, `prefix-cache`'s
standard-deviation check, and the blend's min-max normalization and winsorizing. Use K of at
least 2. With K = 1 the set has one pod, and the gateway routes to it without exact scoring.

`aibrix_routing_candidate_selections_total{model,path}` counts each decision the stage narrows:
`ranked` when half the candidates were ranked on the estimates, `random_no_estimate` when the
strategy has none (`random`, `power-of-two`), and `random_estimate_failed` when the strategy has
estimates but none could be computed, which means the stage is running without its ranking, and
`random_no_ranked_slot` when K = 1 leaves no slot to rank.

When Redis is configured, a background reader supplies the other gateways' counts for the
estimates and the `realtime_num_requests_running` gauge, read from the `aibrix:rrq:*` hashes.

Once per `AIBRIX_REMOTE_RUNNING_READER_INTERVAL` (default `1s`), it reads every ready pod this
gateway knows (`utils.FilterReadyPod`): one `ZRANGEBYSCORE` for the live gateways, then one
`HGETALL` per pod not refreshed within the last half interval, in pipelines of 100. If every pod
was refreshed recently, the sweep sends no commands. The first sweep starts immediately, and later
sweeps are staggered by a random startup jitter so that gateways starting together do not sweep
together. Each exact read on the request path also refreshes the pods it read, with no extra command.

A pod's remote count is used for 3 × the interval after it was read (3 s by default). After that
(`stale`), or before the first read (`unread`), the estimates use this gateway's local count.
`realtime_num_requests_running` then shows the local count for a `stale` pod and is not emitted for
an `unread` pod. A sweep that runs out of time keeps the batches it finished, and the next sweep
resumes where it stopped. Another gateway's count is included only while its heartbeat is within
the 3 s liveness window, so a crashed gateway's counts stop being used within about 3 s plus one
sweep interval.

`aibrix_gateway_remote_running_reader_pods{state}` counts the pods that were ready at sweep start
and still are at its end, by `fresh`, `stale` or `unread`.
`aibrix_gateway_remote_running_reader_oldest_read_age_seconds` is the age of the least recently
read of them. A sustained non-zero `stale` means sweeps are not reaching every pod within 3 × the
interval (for example, an interval shorter than one fleet sweep, or Redis instability).

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_ROUTING_CANDIDATE_K` | int | `64` | Number of ready pods the gate and the router consider: the best half of a 4K-pod scout (plus prefix holders, or the whole ready set when 8K >= N) on the strategies' in-memory estimates, and half drawn at random. Evaluated per model, per request on routable pods (models with K or fewer routable pods bypass the stage unchanged; autoscaling across K switches paths mid-traffic, visible in `aibrix_routing_candidate_selections_total`). Set `0` to disable the candidate stage (opt-out). | [algorithms/candidates.go](algorithms/candidates.go) |
| `AIBRIX_REMOTE_RUNNING_READER_INTERVAL` | duration | `1s` | How often the reader sweeps known ready pods (`utils.FilterReadyPod`) when Redis is configured; also each sweep's Redis-phase time budget. Clamped to a minimum of `100ms` (with a warning). Pods refreshed within the last half interval are skipped, and a pod's count is used for 3 × this interval after it was read. Read at gateway startup. | [cache_remote_running_reader.go](../../cache/cache_remote_running_reader.go) |

It can also be set per request by the model config profile (`routingConfig.candidate.k`); see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## External Replica Router (`algorithms/external*.go`)

The optional `external` strategy sends the already-filtered candidate snapshot to one
operator-configured HTTP endpoint. An unset endpoint disables the strategy. Invalid enabled
configuration fails Gateway startup. Candidate metrics and labels are opt-in allowlists; prompts,
request bodies, credentials, arbitrary client headers, and pod IPs are never sent.

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_EXTERNAL_ROUTER_ENDPOINT` | URL | _(unset)_ | Complete `http` or `https` operation URL. Userinfo and fragments are rejected. |
| `AIBRIX_EXTERNAL_ROUTER_POLICY_MODE` | enum | _(required)_ | `Advisory` or `Authoritative`. |
| `AIBRIX_EXTERNAL_ROUTER_FAILURE_MODE` | enum | _(required)_ | `FailOpen` or `FailClosed`; Authoritative requires FailClosed. |
| `AIBRIX_EXTERNAL_ROUTER_FALLBACK` | string | _(none)_ | Registered non-external, non-exclusive local router; required for Advisory and FailOpen. `pd` and `slo*` are rejected because they require dedicated Gateway preprocessing. |
| `AIBRIX_EXTERNAL_ROUTER_TIMEOUT` | duration | `10ms` | Deadline for one decision exchange. |
| `AIBRIX_EXTERNAL_ROUTER_MAX_INFLIGHT` | int | `256` | Non-blocking per-process bulkhead capacity. |
| `AIBRIX_EXTERNAL_ROUTER_MAX_REQUEST_BYTES` | bytes | `256KiB` | Maximum encoded request size. Accepts bytes, `KiB`, or `MiB`. |
| `AIBRIX_EXTERNAL_ROUTER_MAX_RESPONSE_BYTES` | bytes | `64KiB` | Maximum response body size. Accepts bytes, `KiB`, or `MiB`. |
| `AIBRIX_EXTERNAL_ROUTER_FAILURE_THRESHOLD` | int | `5` | Consecutive attempted-exchange system failures before opening the circuit. |
| `AIBRIX_EXTERNAL_ROUTER_OPEN_DURATION` | duration | `1s` | Circuit-open duration before one half-open probe. |
| `AIBRIX_EXTERNAL_ROUTER_AUTH_TOKEN_FILE` | path | _(unset)_ | Optional non-empty bearer token file loaded at startup. |
| `AIBRIX_EXTERNAL_ROUTER_CANDIDATE_ATTRIBUTES` | CSV | _(empty)_ | Pod-label keys allowed into candidate attributes. |
| `AIBRIX_EXTERNAL_ROUTER_CANDIDATE_METRICS` | CSV | _(empty)_ | Any of `runningRequests`, `engineUtilization`, `kvCacheUsage`. |
| `AIBRIX_EXTERNAL_ROUTER_POLICY_ATTRIBUTES` | CSV | _(empty)_ | Downstream extension-point allowlist for trusted RoutingContext policy attributes. Upstream AIBrix has no built-in producer; integrators must call `SetTrustedPolicyAttribute`. Raw headers are never copied automatically. |

See the [External Replica Routing guide](../../../docs/source/features/gateway-routing/external-replica-routing.rst)
and the published OpenAPI contract for policy and protocol details.

---

## Preble (Prefix Cache with Histogram) Router (`algorithms/prefixcache/preble.go`)

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_ROUTER_PREBLE_TARGET_GPU` | string | `"V100"` | GPU model used for hardware-specific latency estimates in the Preble algorithm. |
| `AIBRIX_ROUTER_PREBLE_DECODING_LENGTH` | int | `45` | Expected decode sequence length used for cache allocation decisions. |
| `AIBRIX_ROUTER_PREBLE_SLIDING_WINDOW_PERIOD` | int (minutes) | `3` | Sliding window length in minutes for histogram metrics collection. |
| `AIBRIX_ROUTER_PREBLE_EVICTION_LOOP_INTERVAL` | int (ms) | `1000` | Interval in milliseconds between cache eviction loop executions. |

`AIBRIX_ROUTER_PREBLE_TARGET_GPU` and `AIBRIX_ROUTER_PREBLE_DECODING_LENGTH` can also be set per request by the model config profile (`routingConfig.preble.*`). The window and eviction variables stay environment-only; see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## VTC (Virtual Token Counter) Router

### Token Tracker (`algorithms/vtc/token_tracker.go`)

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_WINDOW_SIZE` | int | `5` | Sliding window size (in `TIME_UNIT` units) for token usage tracking. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_TIME_UNIT` | string | `"minutes"` | Time unit for the sliding window. Options: `minutes`, `seconds`, `milliseconds`. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_MIN_TOKENS` | float64 | `1000.0` | Minimum token count threshold for adaptive load normalization. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_MAX_TOKENS` | float64 | `8000.0` | Maximum token count threshold for adaptive load normalization. |

### VTC Basic Scorer (`algorithms/vtc/vtc_basic.go`)

Scoring formula: `score = (fairnessWeight * normFairness + utilizationWeight * normUtilization) / normFreeGPU`

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_ROUTER_VTC_BASIC_MAX_POD_LOAD` | float64 | `100.0` | Load value at which a pod is considered fully saturated. |
| `AIBRIX_ROUTER_VTC_BASIC_INPUT_TOKEN_WEIGHT` | float64 | `1.0` | Weight applied to input tokens when computing pod load. |
| `AIBRIX_ROUTER_VTC_BASIC_OUTPUT_TOKEN_WEIGHT` | float64 | `2.0` | Weight applied to output tokens when computing pod load (typically higher than input). |
| `AIBRIX_ROUTER_VTC_BASIC_FAIRNESS_WEIGHT` | float64 | `1.0` | Weight of the fairness component in the routing score. |
| `AIBRIX_ROUTER_VTC_BASIC_UTILIZATION_WEIGHT` | float64 | `1.0` | Weight of the utilization component in the routing score. |

`AIBRIX_ROUTER_VTC_BASIC_MAX_POD_LOAD`, `AIBRIX_ROUTER_VTC_BASIC_FAIRNESS_WEIGHT` and `AIBRIX_ROUTER_VTC_BASIC_UTILIZATION_WEIGHT` can also be set per request by the model config profile (`routingConfig.vtc.*`). The token tracker variables stay environment-only; see [Model Config Profile Overrides](#model-config-profile-overrides).

---

## PD (Prefill-Decode) Disaggregation Router (`algorithms/pd/router/router.go`)

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_PREFILL_REQUEST_TIMEOUT` | int (seconds) | `30` | HTTP request timeout for prefill pod calls. |
| `AIBRIX_ENCODE_SELECTION_POLICY` | string | `round_robin` | How the encode stage (`algorithms/pd/encode`) picks an encode pod for each media item, for `pd` routing and for E+PD under other strategies: `round_robin`, or `least_request` for the encode pod with the fewest items in flight. The counts are per executor: one for `pd` routing and one for the other strategies, on each gateway replica. Environment-only; an unknown value uses `round_robin`. |
| `AIBRIX_PREFILL_LOAD_IMBALANCE_MIN_SPREAD` | int32 | `16` | Minimum (max − min) running-request spread across prefill pods to trigger load-imbalance routing. |
| `AIBRIX_PREFILL_LOAD_CAP_FACTOR` | float64 | `1.5` | Prefill pods with more than `c × (mean + 1)` in-flight prefill requests are skipped, where `c` is this factor. Unlike the `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` check, it applies to pools of any size. Values between `0` and `1` are treated as `1`; `0`, negative or unparsable values use the default `1.5`. To effectively disable the cap, set a large value such as `100`. Lower values give up more prefix-cache affinity: with random (Poisson) load and no hot pod, `1.5` skips at least one pod on up to about 10% of requests with 4 prefill pods and about 20% with 6. `2` skips less often but cannot fire in a two-pod pool. |
| `AIBRIX_DECODE_LOAD_IMBALANCE_MIN_SPREAD` | float64 | `16.0` | Minimum (max − min) running-request spread across decode pods to trigger load-imbalance routing. |
| `AIBRIX_DECODE_THROUGHPUT_IMBALANCE_MIN_SPREAD` | float64 | `2048.0` | Minimum (max − min) token-throughput spread (tokens/s) across decode pods to trigger throughput-imbalance routing. |
| `AIBRIX_DECODE_SCORE_RATIO_THRESHOLD` | float64 | `1.5` | Max/min drain-rate score ratio above which the slowest decode pod is excluded from selection. |
| `AIBRIX_PROMPT_LENGTH_BUCKETING` | bool | `false` | Route requests to prefill pods whose prompt-length bucket matches the request length. |
| `AIBRIX_BUCKET_SERVE` | bool | `false` | Adaptive bucket serving: band the prompt-length range that several rolesets declare in common and prefer the roleset a request length is banded to. Requires `AIBRIX_PROMPT_LENGTH_BUCKETING=true`. |
| `AIBRIX_BUCKET_SERVE_MODE` | string | `"throughput"` | The unit the adaptive cut points are measured in: `throughput` (prompt token mass) or `rps` (request counts). An unknown value keeps the default. |
| `AIBRIX_KV_CONNECTOR_TYPE` | string | `"shfs"` | KV cache transfer backend. Options: `shfs` (GPU shared memory), `nixl` (Neuron), `mooncake` (Mooncake). |
| `AIBRIX_PREFILL_SCORE_POLICY` | string | `"prefix_cache"` | Strategy for selecting the prefill pod. Options: `prefix_cache`, `least_request`, `conductor`, `token_load`, `hybrid_cache_load`, or a weighted list of `prefix_cache` and `least_request`. |
| `AIBRIX_DECODE_SCORE_POLICY` | string | `"load_balance"` | Strategy for selecting the decode pod. Options: `load_balance` (formerly `load_balancing`, still accepted), `least_request`, `conductor`, `token_load`, or a weighted list of `load_balance`, `least_request` and policies registered via `pd.RegisterDecodePolicy` (`conductor` and `token_load` cannot be listed). |
| `AIBRIX_TOKEN_LOAD_IMAGE_TOKENS` | int | `1024` | `token_load` prompt estimate: add this many tokens per image content part after excluding its URL or inline payload from the four-bytes-per-token body count. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_AUDIO_TOKENS` | int | `1024` | `token_load` prompt estimate: add this many tokens per audio content part after excluding its URL or inline payload from the body count. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_VIDEO_TOKENS` | int | `2048` | `token_load` prompt estimate: add this many tokens per video content part after excluding its URL or inline payload from the body count. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_FILE_TOKENS` | int | `2048` | `token_load` prompt estimate: add this many tokens per Responses `input_file` part, including `file_id`-only references, after excluding any `file_data` / `file_url` payload bytes from the body count. `0` disables the surcharge. Environment-only. |
| `AIBRIX_DECODE_TOKEN_LOAD_OUTPUT_GROWTH` | bool | `true` | `token_load` decode policy only: add an estimate of the output generated so far (per-request decode rate × time since routing) to the decode score. `false` scores prompt tokens only. |
| `AIBRIX_DECODE_TOKEN_LOAD_CAPACITY_AWARE` | bool | `true` | `token_load` decode policy only: multiply each decode pod's score by the candidates' mean KV capacity divided by the pod's own (`num_gpu_blocks` × `block_size` from vLLM's `vllm:cache_config_info`, or SGLang's `sglang:max_total_num_tokens`), so pods of different sizes are compared by how full they are. Unknown capacities count as the mean; with none known, or `false`, scores are token counts. |
| `AIBRIX_TOKEN_LOAD_SHARED_LEDGER` | bool | `true` | `token_load` decode policy only, with Redis configured: share the decode ledger across gateway replicas, so each replica adds the other live replicas' charges to its decode score. `false` keeps the ledger local to each replica. |
| `AIBRIX_TRT_SCHEDULE_STYLE` | string | `"context_first"` | TensorRT-LLM disaggregated serving schedule style. Options: `context_first`, `generation_first`. Unrecognized values log an info message and fall back to `context_first`. Environment-only. |

The prefill/decode routing thresholds (`AIBRIX_PREFILL_*`, `AIBRIX_DECODE_*`, `AIBRIX_TOKEN_LOAD_*`, `AIBRIX_HYBRID_CACHE_LOAD_FACTOR`, `AIBRIX_MIN_MATCH_PCT`, `AIBRIX_PROMPT_LENGTH_BUCKETING`, `AIBRIX_BUCKET_SERVE`,
`AIBRIX_BUCKET_SERVE_MODE`) can also be set per request by the model config profile
(`routingConfig.pd.*`, `routingConfig.promptLengthBucketing` and `routingConfig.bucketServe*`); see [Model Config Profile Overrides](#model-config-profile-overrides). Environment-only exceptions include `AIBRIX_PREFILL_LOAD_CAP_FACTOR`, `AIBRIX_TOKEN_LOAD_MAX_SESSIONS`, `AIBRIX_TOKEN_LOAD_IMAGE_TOKENS`, `AIBRIX_TOKEN_LOAD_AUDIO_TOKENS`, and `AIBRIX_TOKEN_LOAD_VIDEO_TOKENS`.

### PD Prefill Fail-Fast (`algorithms/pd/abort.go`)

When the prefill leg of a PD request fails, the decode pod is left waiting for a
KV transfer that will never arrive until its own bootstrap timeout expires
(300s in SGLang), holding its pre-allocated KV pages. The gateway injects its own
request id (`rid`) into both legs, so on a prefill failure it can post
`{"rid": ...}` to the decode pod's `/abort_request` and release those pages
immediately. The abort is best-effort and asynchronous: nothing waits on it, and
it is skipped once the decode pod has started answering the client - a call
already on the wire when that happens is cancelled rather than left to run.

The abort is sent twice, because the first attempt can overtake the decode
request itself on the pod (the engine answers `200` either way, so the gateway
cannot tell a matched abort from a dropped one). Repeating an abort the engine
already applied, or never matched, is a no-op on both sides. The wait between
the two attempts is interruptible, so a decode leg that starts answering in the
meantime ends the retry immediately instead of at the end of the delay.

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_DECODE_ABORT_TIMEOUT` | int (seconds) | `3` | Per-attempt timeout of the `/abort_request` call to the decode pod. `0` disables decode aborts entirely; the prefill failure is still recorded, logged and reported to the client. |
| `AIBRIX_DECODE_ABORT_RETRY_DELAY` | int (seconds) | `2` | Delay before the second abort attempt. `0` sends a single attempt. |

Metrics: `gateway_pd_decode_abort_total{prefill_failure_class, result}`, where
`result` is one of `ok`, `error`, `skipped_streaming`, `skipped_disabled`,
`skipped_no_rid`, `skipped_no_target`.

### PD Decode Watchdog (`gateway_decode_watchdog.go`)

In SGLang disaggregation the prefill leg only returns once the decode pod has
taken the KV transfer, so a successful prefill means the decode pod owes the
client a response. If the decode pod then stops answering (its scheduler died or
wedged), nothing else notices and the client hangs until Envoy's route timeout.
The watchdog bounds that wait: once the prefill leg succeeded and until the
first response body chunk comes back from the decode pod, it fails the request
after the first-response timeout and posts one best-effort `/abort_request` for
the request's `rid` to the decode pod. Response headers do not end this phase:
SGLang sends the headers of a streaming response before its first token, so a
decode pod that wedges before the first token still delivers them. How the
client is failed depends on whether those headers already went out:

- No headers yet: the client gets a `504` carrying the `x-error-pd-decode`
  header, and the ext_proc stream is closed with `DeadlineExceeded`.
- Headers sent: no error response can replace a response whose status line is
  already on its way, so the ext_proc stream is only closed with
  `DeadlineExceeded` and Envoy resets the client connection. The client sees a
  `200` with a truncated (here: empty) body and no `x-error-pd-decode` header.

From the first chunk of a streaming response on, the watchdog watches the gap
between chunks instead: a stream that goes silent for
`AIBRIX_DECODE_STREAM_IDLE_TIMEOUT` is cut the same way, and the decode pod
gets the same abort. It is armed only for requests that carry a gateway-owned
`rid`, i.e. SGLang PD requests.

A prefill leg that answered `200` with a body the gateway could not parse
(`bad_response`) counts as succeeded for the watchdog: the KV transfer completed
all the same, so fail-fast leaves the request alone and the watchdog times the
decode pod from that answer.

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT` | int (seconds) | `60` | **Streaming requests only** (`"stream": true`). Time to first token: how long the decode pod is given to send its first response body chunk, measured from the moment the prefill leg returned successfully. Response headers alone do not count. On expiry the client gets a `504` (`did not start responding within …`), or a cut stream if the headers already went out. `0` disables the watchdog for streaming requests. |
| `AIBRIX_DECODE_RESPONSE_TIMEOUT` | int (seconds) | `0` (disabled) | **Non-streaming requests only**. Same arming point, different meaning: the decode pod sends the body of a non-streaming response only once generation is finished, so this budget bounds the *whole* decode, not the time to first token. It is off by default because the safe value depends on the caller's `max_tokens` and the pod's throughput; operators who know both can set one. On expiry the client gets a `504` (`did not finish responding within …`). |
| `AIBRIX_DECODE_STREAM_IDLE_TIMEOUT` | int (seconds) | `120` | **Streaming requests only**. Longest gap allowed between two response body chunks once the first one arrived. Every chunk re-arms it. On expiry the stream is cut short. `0` disables it. |

The abort uses `AIBRIX_DECODE_ABORT_TIMEOUT` as its timeout and is counted in
`gateway_pd_decode_abort_total` with `prefill_failure_class="watchdog_first_response"`
or `"watchdog_stream_idle"`.

Metrics: `gateway_pd_decode_watchdog_total{phase}`, where `phase` is
`first_response` or `stream_idle`. A request failed by the watchdog is also counted in
`gateway_request_model_fail_total` with `status="pd_decode_watchdog"` and
`status_code="504"`, including the cut streams whose client saw a `200`: watch
for those through this counter and the client's stream error, not through an
error body.

### Decode Load Balancer Scorer (`algorithms/pd/decode_scorer.go`)

Scoring formula: `score = (wRun × normRunning + wThroughput × normInvThroughput) / normFreeGPU`

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_DECODE_LB_WEIGHT_RUNNING` | float64 | `1.0` | Weight for the normalized running-request term in the decode LB score. |
| `AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT` | float64 | `1.0` | Weight for the normalized inverse-throughput term in the decode LB score. |

---

## Utilities (`algorithms/pd/engine/trtllm.go`)

| Variable | Type | Default | Description |
|---|---|---|---|
| `AIBRIX_TRT_MACHINE_ID` | int64 | `0` | 10-bit machine ID (0–1023) used in Snowflake-style disaggregation request ID generation: `[timestamp:41b][machineID:10b][counter:12b]`. Panics on init if out of range. |

---

## Model Config Profile Overrides

A model's `model.aibrix.ai/config` annotation can carry per-profile routing knobs
(`routingConfig`) that override the matching variable above for that profile's requests only.
An unset knob keeps the environment default, and a value the variable would reject (a negative
factor, a percentage outside its range, an unknown GPU name) is ignored, so a profile can only
narrow or sharpen routing behavior. The values are resolved once per request and applied to that
request alone; a request whose profile sets none behaves exactly as before. The user-facing
description and examples live in the Config Profiles section of the gateway plugin guide
([docs/source/features/gateway-routing/gateway-plugins.rst](../../../docs/source/features/gateway-routing/gateway-plugins.rst)).

| Variable | Profile field | Notes |
|---|---|---|
| `AIBRIX_TTFT_THRESHOLD_S` | `ttftThresholdS` | Top-level profile field, not inside `routingConfig`. `0` counts as unset and keeps the environment default, so a profile can only change the threshold to another positive value, never to `0`. |
| `AIBRIX_PROMPT_LENGTH_BUCKETING` | `routingConfig.promptLengthBucketing` | Turns bucketing on or off for the profile's requests. |
| `AIBRIX_BUCKET_SERVE` | `routingConfig.bucketServe` | Turns the adaptive plan on or off for the profile's requests. |
| `AIBRIX_BUCKET_SERVE_MODE` | `routingConfig.bucketServeMode` | `throughput` or `rps`; a name the planner does not know keeps the environment default. |
| `AIBRIX_DECODE_ABORT_TIMEOUT` | `routingConfig.pd.decodeAbortTimeout` | `0` disables decode aborts. |
| `AIBRIX_DECODE_ABORT_RETRY_DELAY` | `routingConfig.pd.decodeAbortRetryDelay` | `0` sends a single attempt. |
| `AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT` | `routingConfig.pd.decodeFirstResponseTimeout` | Seconds; `0` disables the decode watchdog for the profile's streaming requests. |
| `AIBRIX_DECODE_RESPONSE_TIMEOUT` | `routingConfig.pd.decodeResponseTimeout` | Seconds; `0` disables the decode watchdog for the profile's non-streaming requests. |
| `AIBRIX_DECODE_STREAM_IDLE_TIMEOUT` | `routingConfig.pd.decodeStreamIdleTimeout` | Seconds; `0` disables the stream-idle phase for the profile. |
| `AIBRIX_PREFILL_LOAD_IMBALANCE_MIN_SPREAD` | `routingConfig.pd.prefillLoadImbalanceMinSpread` | |
| `AIBRIX_DECODE_LOAD_IMBALANCE_MIN_SPREAD` | `routingConfig.pd.decodeLoadImbalanceMinSpread` | |
| `AIBRIX_DECODE_THROUGHPUT_IMBALANCE_MIN_SPREAD` | `routingConfig.pd.decodeThroughputImbalanceMinSpread` | |
| `AIBRIX_DECODE_SCORE_RATIO_THRESHOLD` | `routingConfig.pd.decodeScoreRatioThreshold` | |
| `AIBRIX_DECODE_LB_WEIGHT_RUNNING` | `routingConfig.pd.decodeLBWeightRunning` | |
| `AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT` | `routingConfig.pd.decodeLBWeightThroughput` | |
| `AIBRIX_TOKEN_LOAD_KV_WEIGHT` | `routingConfig.pd.tokenLoadKVWeight` | |
| `AIBRIX_TOKEN_LOAD_REQUEST_COST` | `routingConfig.pd.tokenLoadRequestCost` | |
| `AIBRIX_TOKEN_LOAD_TTL_SECONDS` | `routingConfig.pd.tokenLoadTTLSeconds` | `0` disables the sweep for the profile's requests. |
| `AIBRIX_TOKEN_LOAD_SESSION_TTL_SECONDS` | `routingConfig.pd.tokenLoadSessionTTLSeconds` | `0` disables the session delta. |
| `AIBRIX_HYBRID_CACHE_LOAD_FACTOR` | `routingConfig.pd.hybridCacheLoadFactor` | Accepted range 0 to 1. |
| `AIBRIX_MIN_MATCH_PCT` | `routingConfig.pd.minMatchPct` | Accepted range 0 to 100; `0` disables the minimum-match clamp. |
| `AIBRIX_PREFILL_REQUEST_TIMEOUT` | `routingConfig.pd.prefillRequestTimeout` | Seconds. |
| `AIBRIX_LOAD_BALANCE_IMBALANCE_FACTOR` | `routingConfig.loadBalance.imbalanceFactor` | |
| `AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP` | `routingConfig.loadBalance.imbalanceMinGap` | |
| `AIBRIX_LOAD_BALANCE_QUEUED_WEIGHT` | `routingConfig.loadBalance.queuedWeight` | `0` is the V1 formula, running requests only. |
| `AIBRIX_LOAD_BALANCE_KV_PRESSURE_ALPHA` | `routingConfig.loadBalance.kvPressureAlpha` | `0` drops the penalty. |
| `AIBRIX_LOAD_BALANCE_KV_CRITICAL_FREE` | `routingConfig.loadBalance.kvCriticalFree` | Accepted range 0 to 1; `0` disables the guardrail. |
| `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` | `routingConfig.prefixCache.standardDeviationFactor` | Also read by the PD prefill candidacy filter. |
| `AIBRIX_ROUTER_PREBLE_TARGET_GPU` | `routingConfig.preble.targetGPU` | Known values `A6000` and `V100`; anything else is ignored. |
| `AIBRIX_ROUTER_PREBLE_DECODING_LENGTH` | `routingConfig.preble.decodingLength` | |
| `AIBRIX_ROUTER_VTC_BASIC_MAX_POD_LOAD` | `routingConfig.vtc.maxPodLoad` | |
| `AIBRIX_ROUTER_VTC_BASIC_FAIRNESS_WEIGHT` | `routingConfig.vtc.fairnessWeight` | `0` drops the fairness term. |
| `AIBRIX_ROUTER_VTC_BASIC_UTILIZATION_WEIGHT` | `routingConfig.vtc.utilizationWeight` | `0` drops the utilization term. |
| `AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT` | `routingConfig.autoBlend.loadBalanceWeight` | `0` disables the auto-blend for the profile's requests. |
| `AIBRIX_ROUTING_AUTO_BLEND_LEAST_REQUEST_WEIGHT` | `routingConfig.autoBlend.leastRequestWeight` | |
| `AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT` | `routingConfig.autoBlend.prefixCacheWeight` | `0` is rejected with a warning and the environment value is kept; it would drop the caller's own strategy from the blend. |
| `AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_LOAD_BALANCE_WEIGHT` | `routingConfig.autoBlend.prefixCacheLoadBalanceWeight` | `0` leaves those requests with prefix-cache scoring alone. |
| `AIBRIX_ROUTING_CANDIDATE_K` | `routingConfig.candidate.k` | `0` disables the candidate stage for the profile's requests. |
| `AIBRIX_ROUTER_VTC_BASIC_INPUT_TOKEN_WEIGHT` | `routingConfig.vtc.inputTokenWeight` | Also scopes the VTC token tracker: this weight is baked into the tracker, so the profile's requests get one of their own. |
| `AIBRIX_ROUTER_VTC_BASIC_OUTPUT_TOKEN_WEIGHT` | `routingConfig.vtc.outputTokenWeight` | Scopes the tracker the same way as the input weight. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_WINDOW_SIZE` | `routingConfig.vtc.tokenTrackerWindowSize` | Sliding window of the profile's tracker, in `tokenTrackerTimeUnit` units. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_TIME_UNIT` | `routingConfig.vtc.tokenTrackerTimeUnit` | Bucket size of that window: `minutes`, `seconds` or `milliseconds`. An unknown name is ignored instead of being normalized. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_MIN_TOKENS` | `routingConfig.vtc.tokenTrackerMinTokens` | Floor the profile's tracker reports while its window holds little activity. |
| `AIBRIX_ROUTER_VTC_TOKEN_TRACKER_MAX_TOKENS` | `routingConfig.vtc.tokenTrackerMaxTokens` | Ceiling the profile's tracker reports while its window holds little activity. |

### Scoped state behind the profile overrides

The VTC token tracker is constructed once from its window, time unit, token floors and the two
token weights, so a profile that overrides any of the six gets a tracker of its own instead of
retuning the shared one: trackers are keyed by the resolved values, so profiles that agree share
one, a profile that sets none keeps the shared tracker exactly as before, and the number of
trackers is bounded (16 per process; a profile past the bound keeps the shared tracker rather
than failing its requests).

### Environment-only routing variables

These configure state shared by every model of one gateway process, so a profile cannot override
them without splitting or resizing that state for everyone:

- `AIBRIX_ROUTER_PREBLE_SLIDING_WINDOW_PERIOD` and `AIBRIX_ROUTER_PREBLE_EVICTION_LOOP_INTERVAL`: the preble histogram window and its eviction loop are process-wide timers; scoping those needs a design of its own.
- `AIBRIX_SESSION_AFFINITY_MAX_LOCAL_KEYS`: bounds the gateway-local session pin cache, whose entries are shared facts about a model and a session.
- `AIBRIX_ROUTER_MAX_CACHED_ALGORITHM_STRINGS`: bounds the process-wide routing string caches.
- `AIBRIX_TOKEN_LOAD_MAX_SESSIONS`: bounds the (model, session) table of the token-load tracker, which the gateway shares across models.

Variables without a `routingConfig` field (tokenizer endpoints, Redis and prefix cache sync settings, the
rate limiting switches, `AIBRIX_KV_CONNECTOR_TYPE`) stay environment-only as deployment-level
settings.

---

## Variable Dependency Notes

The following variables have interdependencies that must be satisfied together:

- **KV event sync** requires all three to be set consistently:
  ```
  AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true
  AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true
  AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE=remote
  ```
  `AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT` is optional; when set, it overrides per-pod discovery for all models.

  Chat completions use the engine's chat-template tokenizer, and `/v1/completions` the engine's
  tokenizer on the request's own `prompt`: the request fields the
  engine's `/tokenize` takes are forwarded as the client sent them. vLLM also takes the
  request's `add_special_tokens`; SGLang's `/v1/completions` does not, so it is not sent there. A token-id prompt is used as
  given, and any other prompt that is not one string (such as a list of prompts) skips prefix
  matching. If an attempt fails or the tokenizer cannot handle the request, the gateway skips
  prefix matching and does not retry with plain prompt text. Other endpoints tokenize the plain
  prompt text with the engine's tokenizer; if that fails, or the pool returned only its local
  default tokenizer (for example, the remote endpoint is unavailable), the gateway likewise
  skips prefix matching and does not reject the request. The standalone prefix-cache router selects the pod with the
  fewest running requests; blended routing gets zero prefix-match scores and continues with
  its other configured scorers. No speculative prefix entry is added for the failed attempt,
  and later routing stages reuse the empty token result instead of retrying tokenization.
  Each skipped request increments `aibrix_prefix_cache_tokenize_skipped_total`, labelled
  `tokenizer_unsupported` (the pool returned its local default tokenizer), `invalid_request`
  or `tokenize_error`.
  Client cancellation and expired request deadlines still stop routing. Standard
  (non-KV-sync) prefix-cache routing is unchanged and still returns a tokenizer error.

- **Remote tokenizer pool** is initialized whenever `AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true`. The pool variables (`AIBRIX_VLLM_TOKENIZER_ENDPOINT_TEMPLATE`, `AIBRIX_TOKENIZER_*`, `AIBRIX_MAX_TOKENIZERS_PER_POOL`) all apply in that case.

- **`AIBRIX_PREFIX_CACHE_POD_RUNNING_REQUEST_IMBALANCE_ABS_COUNT` is removed.** The
  prefix-cache-specific load-imbalance gate it used to tune was replaced by the centralized gate
  described under [Load Balance Router](#load-balance-router-algorithmsload_balancego), which
  now applies to prefix-cache (and every other non-exclusive strategy) via
  `AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP` / `AIBRIX_LOAD_BALANCE_IMBALANCE_FACTOR` instead. The
  trigger condition also changed: the old gate fired on absolute gap alone; the new one
  additionally requires a relative `factor × (mean + 1)` check for 3+ pod clusters, so it fires
  less often on larger fleets. Setting the old variable now only logs a startup warning.

## OpenTelemetry

The gateway plugins feature built-in support for distributed tracing via OpenTelemetry (OTel), empowering you to monitor and trace end-to-end requests across the entire external processing pipeline.

**Tracing is opt-in by default.** Telemetry components will only initialize if you explicitly configure either ``OTEL_EXPORTER_OTLP_ENDPOINT`` or ``OTEL_EXPORTER_OTLP_TRACES_ENDPOINT``. If both are omitted, all tracing capabilities remain disabled to conserve system resources.

| Variable | Type | Default | Description                                                                                                                                                                                                                       | Source                                                                                                             |
|---|---|---------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------|
| `OTEL_EXPORTER_OTLP_PROTOCOL` | string | `grpc`  | The transport protocol for OTLP data. Valid options are `grpc`, `http`, or `http/protobuf`.                                                                                                                                       | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | string | `""`    | Base URL for all OTLP signals. **⚠️ Note:** ensure your ENDPOINT URLs include the `http://` or `https://` prefix. The SDK automatically appends signal-specific paths to this URL (e.g., appending `/v1/traces` for HTTP exports). | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | string | `""`    | Target URL specifically for traces. Takes precedence over the global `ENDPOINT`. **⚠️ Note:** This URL is used exactly **as-is**. The SDK will **NOT** automatically append `/v1/traces` to it.                                   | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_HEADERS` | string | `""`    | Key-value pairs used as headers for OTLP requests (e.g., `key1=value1,key2=value2`). Useful for passing auth tokens to backends like Datadog or Honeycomb.                                                                        | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_TIMEOUT` | string | `10s`   | Maximum time the OTLP exporter will wait for each batch export.                                                                                                                                                                   | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_INSECURE` | bool | `false` | Set to `true` to disable TLS/HTTPS for the exporter. Force downgrade to HTTP.                                                                                                                                                     | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                |
| `OTEL_EXPORTER_OTLP_INSECURE_SKIP_VERIFY` | bool | `false` |  Keeps TLS active but skips server certificate validation (useful for self-signed certs). Set to "true" to enable. | [cmd/plugins/main.go](../../../cmd/plugins/main.go)                                                                      |

> **Note on OpenTelemetry Configuration:**
> Aibrix supports the standard OpenTelemetry Protocol Exporter environment variables. For advanced OTLP configurations (such as `_CERTIFICATE`, `_CLIENT_KEY`, or specific `_COMPRESSION` settings), please refer to the [OpenTelemetry Protocol Exporter](https://opentelemetry.io/docs/specs/otel/protocol/exporter/)

---

## KV metric freshness (`algorithms/routeutil/kv_freshness.go`)

| Variable | Type | Default | Description | Source |
|---|---|---|---|---|
| `AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS` | int (milliseconds) | `max(5000, 3 * refresh_ms, fetch_timeout_ms + refresh_ms)` | Maximum age of a successfully collected KV metric. Uses the initialized collection refresh interval and fetch timeout (defaults: 1000 ms and 5000 ms, yielding 6000 ms). Positive values override the default; zero, negative, malformed or overflowing values use the default. Read at gateway startup. Environment-only; no model config profile override. | [metric_record.go](../../cache/metric_record.go), [kv_freshness.go](algorithms/routeutil/kv_freshness.go) |

For example, set `AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS=15000` to accept KV
samples up to 15 seconds old. Age equal to the threshold is accepted. The age
starts when this gateway completes a successful scrape, not when the engine
computed its value. A failed scrape or a successful response that omits that
metric does not refresh its timestamp. A healthy HTTP endpoint returning frozen
gauges is still fresh under this rule; this is not an engine liveness probe.

`least-kv-cache`, its deprecated `least-gpu-cache` alias, and the KV tie-breaker
in `load-balance` skip scoring a pod whose GPU KV metric is missing or stale.
A CPU KV metric that has never been reported contributes zero, preserving vLLM
V1 compatibility; a previously reported CPU metric that becomes stale makes
the combined KV score unavailable. If no pod has a usable score, the existing
random fallback still routes to a ready pod.

The `load-balance` **primary** KV penalty and guardrail use the same age check.
A previously reported GPU KV metric that becomes stale receives a `+Inf` primary
score, preferring a fresh or never-reporting peer when load-balance routes alone.
If all candidates are unavailable, the existing tie-break/fallback still routes.
In a multi-strategy blend `+Inf` is a penalty rather than a hard exclusion. Missing
GPU KV usage remains neutral to preserve support for engines without the metric.
Independent `pd` scoring and other metric consumers are outside this change.

The default is a minimum allowance for a slow successful fetch, not a fleet-wide
collection deadline. With many pods, bounded worker/queue capacity and backoff
can make healthy samples exceed it. Tune workers, queue size and this threshold
using observed collection age and saturation; do not assume three refresh ticks
refresh every pod. There is no boolean off switch: a large positive override
(e.g. `86400000` for 24 hours) relaxes age rejection, but does not disable checks
for missing/invalid records. Zero uses the default, not infinity. The gateway logs
its effective threshold at startup and warns when an override is below the derived
default; the override remains honored. Restart to apply changes.

`aibrix_routing_kv_metric_rejections_total{reason,metric}` counts rejected metric
reads, not unique pods or requests. `reason` is `stale`, `missing`, `invalid`, or
`lookup_error`; `metric` is `gpu`, `cpu`, or `other`. An absent optional CPU metric
is not counted. V(4) logs include pod, metric, reason, age and threshold. A request
may read a metric in both primary scoring and tie-breaking and count twice.

The built-in Store atomically stores each value and timestamp together. Value-only
custom cache adapters retain legacy behavior with a once-per-process warning;
implement `cache.MetricRecordCache` to enforce freshness. Existing value getter
signatures remain unchanged, but the exported `Pod.Metrics` and `Pod.ModelMetrics`
map element types change to `MetricRecord`. Direct map consumers must unwrap
`record.Value` (or use the getters). This is not blanket Go source compatibility.
Collection allowlists and Prometheus series staleness remain unchanged.
