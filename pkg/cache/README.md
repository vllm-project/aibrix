# Cache Package

The cache package provides centralized caching and routing capabilities for the AIBrix LLM inference system, including pod management, model routing, and KV cache event synchronization.

## Overview

This package implements:
- Pod and model metadata caching
- Request routing and load tracking
- KV cache event synchronization
- GPU profile management
- Output prediction for performance optimization

## Core Components

### Cache Store

`cache_api.go` defines the interfaces, `cache_init.go` initializes `Store`, and
`cache_impl.go` implements lookups and request tracking for the following data.
- Pod metadata and status
- Model-to-pod mappings
- Request tracking and metrics
- GPU profiles and capabilities

### KV Event Management

#### Event Manager

With `-tags=zmq`, `kv_event_manager_zmq.go` (`//go:build zmq`) wraps the manager
in `pkg/kvevent/manager.go`. Default builds use the stub in `kv_event_manager.go`
(`//go:build !zmq`). For KV sync, set `InitOptions.EnableKVSync` to `true`
and configure all three variables before gateway startup.

```go
// The event manager is created automatically when the cache is initialized
// It subscribes to eligible pods and processes their KV cache events

// Configuration via environment variables:
// AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true
// AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true
// AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE=remote
```

**Features:**
- Automatic pod discovery and subscription
- Lifecycle management (pod add/update/delete)
- Integration with the prefix cache indexer
- Support for multi-model deployments

#### Event Handler (`pkg/kvevent/handler.go`)

Processes incoming KV cache events:
- Routes events to the appropriate indexer
- Handles block stored/removed events
- Maintains consistency across pod restarts

### Request Tracking

#### Request Trace (`trace.go`)

Tracks individual requests through the system:
- Request timing and latency
- Token counts and model information
- GPU utilization metrics

#### Output Predictor ([`internal/predictor/output.go`](internal/predictor/output.go))

Predicts output token counts based on historical data:
- Maintains sliding window of recent requests
- Groups by input token buckets
- Provides weighted predictions for capacity planning

The package is internal to `pkg/cache`.

### Discovery Checker ([`discovery/checker.go`](discovery/checker.go))

The store starts a `discovery.Checker` when periodic Kubernetes checks are
enabled. It tracks API server reachability, samples Pod watch progress on
supported versions, and shares the optional model-list verifier with
`/v1/models`.

### Informers (`informers.go`)

Kubernetes informers for watching:
- Pod lifecycle events
- ModelAdapter resources
- Configuration updates

## KV Cache Event Flow

1. **Pod Discovery**: Cache watches for pods with KV event labels
2. **Subscription**: Event manager creates ZMQ client for eligible pods
3. **Event Processing**: Incoming events update the prefix cache indexer
4. **Query Routing**: Router queries indexer for prefix matches
5. **Request Dispatch**: Requests routed to pods with matching prefixes

## Configuration

### Environment Variables

**Pod labels** (loaded by `pkg/utils/pod.go` and `pkg/utils/raycluster.go`, respectively)
- `AIBRIX_POD_DEPLOYMENT_LABEL` defaults to `app.kubernetes.io/name`.
- `AIBRIX_POD_RAYCLUSTERFLEET_LABEL` defaults to `orchestration.aibrix.ai/raycluster-fleet-name`.

**KV Event Sync:**
- `AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED`: Enable KV event synchronization
- `AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER`: Enable remote tokenizer (required for KV sync)
- `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE` must be `remote` for KV sync.

**Metrics and performance**
- `AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS` defaults to 1000 ms.
- `AIBRIX_POD_METRICS_FETCH_TIMEOUT_MS` defaults to 5000 ms.
- `AIBRIX_POD_METRICS_WORKER_COUNT` defaults to 10 workers.
- `AIBRIX_POD_METRICS_JOB_QUEUE_SIZE` defaults to 10 jobs per worker (100 with 10 workers).
- For `AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS`, see [Routing metric records and freshness](#routing-metric-records-and-freshness).
- `AIBRIX_OUTPUT_RATE_MIN_SAMPLES` defaults to 8 completed requests with known output token counts per window.
- `AIBRIX_REMOTE_RUNNING_READER_INTERVAL` controls how often Redis is polled for requests running on other gateways (default `1s`, minimum `100ms`).
- `AIBRIX_MODEL_GPU_PROFILE_CACHING_FLAG` enables GPU profile caching from Redis (`aibrix:profile_*`) and `PendingLoadProvider` initialization for SLO queue routing (default `false`; set to `true` on `gateway-plugin` before upgrading deployments that use `slo`, `slo-pack-load`, `slo-least-load`, or `slo-least-load-pulling`).
- `AIBRIX_GPU_OPTIMIZER_TRACING_FLAG` enables GPU optimizer tracing (default `false`).

**Prometheus**
- `PROMETHEUS_ENDPOINT` defaults to empty, disabling Prometheus queries.
- `AIBRIX_PROMETHEUS_QUERY_INTERVAL_MS` defaults to 200 ms and `AIBRIX_PROMETHEUS_QUERY_TIMEOUT_MS` to 2000 ms.
- Set `PROMETHEUS_BASIC_AUTH_SECRET_NAME` to read credentials from a Kubernetes Secret in `PROMETHEUS_BASIC_AUTH_SECRET_NAMESPACE` (default `aibrix-system`).
- `PROMETHEUS_BASIC_AUTH_USERNAME_KEY` and `PROMETHEUS_BASIC_AUTH_PASSWORD_KEY` default to `username` and `password`.
- If the Secret name is empty (the default), the cache reads `PROMETHEUS_BASIC_AUTH_USERNAME` and `PROMETHEUS_BASIC_AUTH_PASSWORD` (both empty by default).

## Usage Example

```go
// Create cache with KV event sync enabled
os.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
os.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
os.Setenv(constants.EnvPrefixCacheTokenizerType, "remote")

// KV sync requires a Redis client. Kubernetes informers populate the store
// unless InitOptions.DiscoveryProvider is set.
store := cache.InitWithOptions(restConfig, stopCh, cache.InitOptions{
	IsGateway: true, EnableKVSync: true, RedisClient: redisClient,
})
defer store.Close()

// Query pods for a model
pods, err := store.ListPodsByModel(model)
if err != nil {
	return err
}
fmt.Printf("%d pods for %s\n", pods.Len(), model)

// After routing to a ready pod, use the request's *types.RoutingContext.
term := store.AddRequestCount(routingCtx, requestID, model)
// On completion, pass both token counts (int64) and the same trace term.
store.DoneRequestTrace(routingCtx, requestID, model, inputTokens, outputTokens, term)
```

## Integration Points

### With Routing Algorithms
The cache provides data for routing decisions:
- Pod availability and load
- Prefix cache hit rates
- GPU utilization metrics

### With Gateway Plugins
Gateway plugins query the cache for:
- Available pods per model
- Current request counts
- Performance predictions

## Monitoring

Prometheus metrics are exposed for:
- Cache hit/miss rates
- Request queue depths
- KV event processing rates
- Pod synchronization status

## Testing

Run tests:
```bash
# All cache tests
go test ./pkg/cache/...

# KV event specific tests  
go test -v ./pkg/cache/ -run ".*KV.*"

# With ZMQ support
go test -tags="zmq" ./pkg/cache/...
```

## Thread Safety

All cache operations are thread-safe through:
- Read-write mutexes for data structures
- Atomic operations for counters
- Channel-based event processing
## Routing metric records and freshness

`Store` implements `MetricRecordCache`, which returns a metric value together
with the local successful-collection timestamp. The pair is stored atomically.
Scrape failures and metrics omitted from a successful scrape retain their old
timestamps. A new pod UID starts without the previous pod's records.

Value-only getters still return `metrics.MetricValue` and do not enforce an age
limit. Freshness-sensitive routing uses the record getters through
`routeutil.ReadKVUsage`. The exported `Pod.Metrics` / `Pod.ModelMetrics` maps now
store `MetricRecord`, so code accessing those maps directly must adapt; use the
value getters when age does not matter. Value-only custom adapters are supported
with a once-per-process warning that freshness checks are unavailable.

`AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS` is a positive millisecond override read
at startup. Its default is `max(5s, 3 * refreshInterval, fetchTimeout + refreshInterval)`
(6s with the default 1s refresh and 5s timeout). Zero is not a disable switch. An override below the derived default is honored
but logs a warning. A value such as `86400000` relaxes the age limit to 24 hours;
it does not disable missing or invalid record checks. Changes require restart.
The default does not guarantee freshness at arbitrary pod counts; bounded
collection capacity and backoff must be considered when tuning it. See the
[gateway freshness configuration](../plugins/gateway/ENV_VARS.md#kv-metric-freshness-algorithmsrouteutilkv_freshnessgo)
for routing fallback policies, diagnostic counters and tuning limitations.

The opt-in fake HTTP collection experiment exercises the real bounded queue,
workers and record writes for 1k/3k/5k logical pods at 20/50/200ms latency:

```sh
AIBRIX_TEST_METRIC_FRESHNESS_SCALE=1 go test ./pkg/cache \
  -run '^TestMetricFreshnessCollectionScale$' -count=1 -parallel 9 -timeout 15m -v
```

It reports missing/stale fractions and eligibility transitions in two observation
windows after warmup. These are local collection measurements, not Kubernetes,
GPU serving performance, or proof that the scheduler converges to a fair sweep.
