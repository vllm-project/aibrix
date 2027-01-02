/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package telemetry

import (
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	sampleRateScale = 1_000_000

	minGatewayObservedGenerationMs     = 10.0
	minGatewayObservedTPOTOutputTokens = 4

	engineNativeActiveTTL     = 5 * time.Minute
	engineNativeSweepInterval = time.Minute
	maxEngineNativeEntries    = 4096
)

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

type engineNativeKey struct {
	podKey   string
	endpoint string
}

func normalizeEndpoint(reqPath string) string {
	if idx := strings.IndexByte(reqPath, '?'); idx >= 0 {
		return reqPath[:idx]
	}
	return reqPath
}

// IsGenerativeLanguagePath reports whether reqPath (with any query string
// stripped) is one of the four generative language endpoints tracked for
// TTFT/TPOT and engine-native metrics.
func IsGenerativeLanguagePath(reqPath string) bool {
	switch normalizeEndpoint(reqPath) {
	case endpointChatCompletions, endpointCompletions, endpointResponses, endpointMessages:
		return true
	default:
		return false
	}
}

// PerformanceCollector implements opt-in, strategy-independent Phase 0
// performance telemetry exporting native low-cardinality Prometheus metrics
// and optional p-sampled ZDR-safe RequestPerformanceRecord export.
type PerformanceCollector struct {
	cache                 cache.Cache
	store                 *cache.Store // non-nil when cache is a concrete *cache.Store for single-lookup fast paths
	podRunningProvider    cache.PodApproxRunningRequestsProvider
	batchRunningProvider  cache.ApproxRunningRequestsProvider
	metricRecordCache     cache.MetricRecordCache
	telemetryResolver     cache.PodTelemetryResolver
	metrics               *perfMetrics
	sink                  PerformanceRecordSink
	ownedSink             *AsyncRecordSink
	sampleRateScaled      uint64
	sampleSeq             atomic.Uint64
	pairedValidationMode  bool
	engineNativeSeen      sync.Map // engineNativeKey -> *atomic.Int64 (UnixNano)
	engineNativeCount     atomic.Int64
	engineNativeLastSweep atomic.Int64
	now                   func() time.Time
	closeOnce             sync.Once
}

// NewPerformanceCollector constructs a PerformanceCollector when cfg.Enabled is
// true; otherwise it returns nil so the gateway skips all collector callbacks
// and registers zero aibrix_perf_* Prometheus series.
//
// Each Prometheus Registerer is expected to have a single owning
// PerformanceCollector at a time. If a second collector registers against the
// same Registerer, it adopts the existing metrics without owning them, and
// calling Close on the original owner unregisters those metrics for all sharers.
func NewPerformanceCollector(cfg Config, c cache.Cache) *PerformanceCollector {
	if !cfg.Enabled {
		return nil
	}
	cfg = cfg.normalize()
	m := newPerfMetrics(cfg.Registerer)
	pc := &PerformanceCollector{
		cache:                c,
		metrics:              m,
		sampleRateScaled:     uint64(math.Round(cfg.SampleRate * sampleRateScale)),
		pairedValidationMode: cfg.PairedValidationMode,
		now:                  time.Now,
	}
	if c != nil {
		// Only bind Store-backed bundle/key fast paths on a non-nil *cache.Store
		// directly so wrapper structs embedding a nil *cache.Store to override
		// PodTelemetryResolver or PodApproxRunningRequestsProvider still dispatch
		// through their overridden interface methods.
		if store, ok := c.(*cache.Store); ok && store != nil {
			pc.store = store
		}
		pc.podRunningProvider, _ = c.(cache.PodApproxRunningRequestsProvider)
		pc.batchRunningProvider, _ = c.(cache.ApproxRunningRequestsProvider)
		pc.metricRecordCache, _ = c.(cache.MetricRecordCache)
		pc.telemetryResolver, _ = c.(cache.PodTelemetryResolver)
	}
	if cfg.Sink != nil {
		pc.sink = cfg.Sink
	} else if cfg.SinkPath != "" {
		asyncSink, err := openJSONLSink(cfg.SinkPath, cfg.SinkBufferSize, func(reason string) {
			m.droppedRecords.WithLabelValues(reason).Inc()
		})
		if err != nil {
			klog.ErrorS(err, "failed to open performance telemetry sink; continuing with Prometheus metrics only", "path", cfg.SinkPath)
		} else if asyncSink != nil {
			pc.sink = asyncSink
			pc.ownedSink = asyncSink
		}
	}
	return pc
}

// Close flushes and closes any collector-owned async sink and unregisters
// Prometheus collectors owned by this instance idempotently (nil-safe).
func (c *PerformanceCollector) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.ownedSink.Close()
		c.metrics.unregister()
	})
}

// HasSink reports whether this collector is configured with an active
// PerformanceRecordSink. Nil-safe.
func (c *PerformanceCollector) HasSink() bool {
	return c != nil && c.sink != nil
}

// SampleRequest returns true on approximately SampleRate of calls using a
// lock-free atomic sequence mixed with SplitMix64 (zero locks, zero
// allocations, deterministic, and immune to periodic/round-robin aliasing).
func (c *PerformanceCollector) SampleRequest() bool {
	if c == nil || c.sampleRateScaled == 0 {
		return false
	}
	if c.sampleRateScaled >= sampleRateScale {
		return true
	}
	n := c.sampleSeq.Add(1)
	return splitmix64(n)%sampleRateScale < c.sampleRateScaled
}

// ShouldTrackLastOutput reports whether a streaming request should scan every
// chunk for LastGeneratedOutputTime. It returns false for unsampled requests,
// non-generative endpoints, and (unless PairedValidationMode is enabled) pods
// that recently emitted engine_native generation/TPOT metrics on this endpoint.
func (c *PerformanceCollector) ShouldTrackLastOutput(podKey, reqPath string, sampled bool) bool {
	if c == nil || !sampled || !IsGenerativeLanguagePath(reqPath) {
		return false
	}
	if c.pairedValidationMode {
		return true
	}
	if podKey != "" && c.isEngineNativeActive(podKey, normalizeEndpoint(reqPath)) {
		return false
	}
	return true
}

func (c *PerformanceCollector) isEngineNativeActive(podKey, endpoint string) bool {
	if c.engineNativeCount.Load() == 0 {
		return false
	}
	v, ok := c.engineNativeSeen.Load(engineNativeKey{podKey: podKey, endpoint: endpoint})
	if !ok {
		return false
	}
	lastSeen := v.(*atomic.Int64).Load()
	return c.now().UnixNano()-lastSeen <= int64(engineNativeActiveTTL)
}

func (c *PerformanceCollector) markEngineNativeActive(podKey, endpoint string, now time.Time) {
	if podKey == "" || endpoint == "" {
		return
	}
	key := engineNativeKey{podKey: podKey, endpoint: endpoint}
	ts := now.UnixNano()
	if v, ok := c.engineNativeSeen.Load(key); ok {
		v.(*atomic.Int64).Store(ts)
		return
	}
	if c.engineNativeCount.Load() >= maxEngineNativeEntries {
		c.sweepExpiredEngineNative(ts)
		if c.engineNativeCount.Load() >= maxEngineNativeEntries {
			return
		}
	}
	entry := &atomic.Int64{}
	entry.Store(ts)
	if actual, loaded := c.engineNativeSeen.LoadOrStore(key, entry); loaded {
		actual.(*atomic.Int64).Store(ts)
	} else {
		c.engineNativeCount.Add(1)
	}
}

func (c *PerformanceCollector) sweepExpiredEngineNative(nowNano int64) {
	last := c.engineNativeLastSweep.Load()
	if nowNano-last < int64(engineNativeSweepInterval) {
		return
	}
	if !c.engineNativeLastSweep.CompareAndSwap(last, nowNano) {
		return
	}
	c.engineNativeSeen.Range(func(k, v any) bool {
		entry := v.(*atomic.Int64)
		if nowNano-entry.Load() > int64(engineNativeActiveTTL) {
			if c.engineNativeSeen.CompareAndDelete(k, v) {
				c.engineNativeCount.Add(-1)
			}
		}
		return true
	})
}

// SnapshotReplica captures a zero-RTT process-local snapshot of pod's running
// request count and, when requested, scraped waiting / KV-cache gauges with
// their freshness ages. When subtractSelf is true (the request has already
// incremented the pod's running count via AddRequestCount), Running excludes
// this request itself: max(0, running - 1).
func (c *PerformanceCollector) SnapshotReplica(pod *v1.Pod, metricModel string, includeWaiting, includeKV, subtractSelf bool) ReplicaSnapshot {
	return c.SnapshotReplicaWithKey(pod, "", metricModel, includeWaiting, includeKV, subtractSelf)
}

// SnapshotReplicaWithKey is equivalent to SnapshotReplica but reuses a
// precomputed utils.GeneratePodKey string when non-empty to avoid repeated key
// allocations on hot-path lifecycle milestones.
func (c *PerformanceCollector) SnapshotReplicaWithKey(pod *v1.Pod, podKey, metricModel string, includeWaiting, includeKV, subtractSelf bool) ReplicaSnapshot {
	if c == nil || c.cache == nil || pod == nil {
		return ReplicaSnapshot{}
	}
	var snap ReplicaSnapshot
	snap.Running = c.snapshotApproxRunning(pod, podKey, subtractSelf)

	if (!includeWaiting && !includeKV) || metricModel == "" {
		return snap
	}
	mr := c.metricRecordCache
	if mr == nil {
		return snap
	}
	now := c.now()

	if includeWaiting {
		if v, ageMs, ok := readMetricGaugeWithAge(mr, pod, metricModel, metrics.NumRequestsWaiting, now); ok {
			snap.Waiting = NewOptionalInt64(int64(math.Round(v)))
			snap.WaitingAgeMs = NewOptionalInt64(ageMs)
		}
	}

	if includeKV {
		v, ageMs, ok := readMetricGaugeWithAge(mr, pod, metricModel, metrics.KVCacheUsagePerc, now)
		if !ok {
			v, ageMs, ok = readMetricGaugeWithAge(mr, pod, metricModel, metrics.GPUCacheUsagePerc, now)
		}
		if ok {
			snap.KVCacheUsage = NewOptionalFloat64(v)
			snap.KVCacheUsageAgeMs = NewOptionalInt64(ageMs)
		}
	}

	return snap
}

func (c *PerformanceCollector) snapshotApproxRunning(pod *v1.Pod, podKey string, subtractSelf bool) OptionalInt64 {
	var cnt int64
	var exists bool
	if c.store != nil {
		if podKey == "" {
			podKey = utils.GeneratePodKey(pod.Namespace, pod.Name)
		}
		cnt, exists = c.store.GetPodRunningRequestsApproxByKey(podKey)
	} else if c.podRunningProvider != nil {
		cnt, exists = c.podRunningProvider.GetPodRunningRequestsApprox(pod)
	} else if c.batchRunningProvider != nil {
		if counts := c.batchRunningProvider.GetPodsRunningRequestsApprox([]*v1.Pod{pod}); counts != nil {
			if podKey == "" {
				podKey = utils.GeneratePodKey(pod.Namespace, pod.Name)
			}
			cnt, exists = counts[podKey]
		}
	}
	if !exists {
		return OptionalInt64{}
	}
	if subtractSelf {
		cnt--
	}
	if cnt < 0 {
		cnt = 0
	}
	return NewOptionalInt64(cnt)
}

func readMetricGaugeWithAge(mr cache.MetricRecordCache, pod *v1.Pod, metricModel, metricName string, now time.Time) (float64, int64, bool) {
	rec, err := mr.GetMetricRecordByPodModel(pod.Name, pod.Namespace, metricModel, metricName)
	if err != nil || rec.Value == nil || rec.Timestamp.IsZero() {
		return 0, 0, false
	}
	v := rec.Value.GetSimpleValue()
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, 0, false
	}
	ageMs := now.Sub(rec.Timestamp).Milliseconds()
	if ageMs < 0 {
		ageMs = 0
	}
	return v, ageMs, true
}

// RecordArrival increments aibrix_perf_requests_arrived_total once per tracked request.
func (c *PerformanceCollector) RecordArrival(model, loraAdapter string) {
	if c == nil || model == "" {
		return
	}
	c.metrics.requestsArrived.WithLabelValues(model, loraAdapter).Inc()
}

// RecordCompletion finalizes telemetry observations, emits native Prometheus
// metrics, and (when configured and sampled) synchronously value-copies a
// RequestPerformanceRecord into the non-blocking async sink.
func (c *PerformanceCollector) RecordCompletion(in CompletionInput) {
	if c == nil || in.Model == "" {
		return
	}
	sampled := in.Sampled
	if !in.SampledSet {
		sampled = c.SampleRequest()
	}
	emitToSink := c.sink != nil && sampled
	now := c.now()
	var obs perfObservation
	c.buildObservation(&obs, &in, now, sampled, emitToSink)
	c.observeMetrics(&obs)
	if obs.PodKey != "" && (obs.EngineNativeTPOTMs.Valid || obs.EngineNativeGenerationMs.Valid) {
		c.markEngineNativeActive(obs.PodKey, obs.Endpoint, now)
	}
	if emitToSink {
		c.sink.Record(buildPerformanceRecord(&obs))
	}
}

func (c *PerformanceCollector) buildObservation(obs *perfObservation, in *CompletionInput, completionTime time.Time, sampled, emitToSink bool) {
	ctx := in.RouterCtx
	status := in.Status
	if status == "" {
		status = CompletionError
	}
	*obs = perfObservation{
		CompletionTime:     completionTime,
		Model:              in.Model,
		LoraAdapter:        in.LoraAdapter,
		ServingConfig:      cache.TelemetryUnattributedServingConfig,
		GPUType:            cache.TelemetryUnknownLabel,
		Engine:             cache.TelemetryUnknownLabel,
		DeploymentMode:     cache.TelemetryDeploymentModeAggregated,
		CompletionStatus:   status,
		Stream:             in.Stream,
		Sampled:            sampled,
		TrackLastOutput:    in.TrackLastOutput,
		DispatchSnapshot:   in.DispatchSnapshot,
		FirstTokenSnapshot: in.FirstTokenSnapshot,
	}

	if ctx == nil {
		obs.DispatchOrigin = in.DispatchTime
		return
	}

	targetPod := c.populateRoutingFields(obs, ctx, in.Model, in.PodKey, in.DispatchTime, completionTime)
	isGen := IsGenerativeLanguagePath(obs.Endpoint)
	obs.IsGenerative = isGen

	// Record token counts, engine-native metrics, and gateway-observed timing
	// only on error-free successful completions (missing != 0 invariant).
	if status == CompletionSuccess && !ctx.RespError {
		populateTokenFields(obs, in, ctx)
		if isGen {
			populateEngineNativeFields(obs, in.EngineNative, ctx)
			populateGatewayObservedFields(obs, in, ctx)
		}
	}

	// EndSnapshot is consumed only by async sink records and TPOT concurrency
	// counters; skip capturing it on unsampled/non-TPOT completions.
	if targetPod != nil && (emitToSink || obs.EngineNativeTPOTMs.Valid || obs.GatewayObservedTPOTMs.Valid) {
		metricModel := ctx.MetricModel()
		if metricModel == "" {
			metricModel = in.Model
		}
		obs.EndSnapshot = c.SnapshotReplicaWithKey(targetPod, obs.PodKey, metricModel, emitToSink, emitToSink, in.RequestCountAdded)
	}
}

// populateTokenFields normalizes input, output, cached, and computed input
// tokens across OpenAI-inclusive and Anthropic-disjoint wire formats. For
// disaggregated PD requests (PrefillStartTime set), cached_tokens is sourced
// exclusively from the prefill pod's PDLegState so decode-side post-KV-transfer
// 100% cache hits are never reported as prefix cache hits.
func populateTokenFields(obs *perfObservation, in *CompletionInput, ctx *types.RoutingContext) {
	if in.HasOutputTokens && in.OutputTokens >= 0 {
		obs.OutputTokens = NewOptionalInt64(in.OutputTokens)
	}

	// Disaggregated PD only runs on OpenAI-inclusive endpoints today; non-PD
	// Anthropic /v1/messages requests normalize disjoint input/cache fields.
	isDisaggregatedPrefill := ctx != nil && !ctx.PrefillStartTime.IsZero()
	if !isDisaggregatedPrefill && (in.DisjointCacheInputTokens || obs.Endpoint == endpointMessages) {
		populateDisjointTokenFields(obs, in)
		return
	}

	if in.HasInputTokens && in.InputTokens >= 0 {
		obs.InputTokens = NewOptionalInt64(in.InputTokens)
	}

	var cached int64
	var hasCached bool
	if isDisaggregatedPrefill {
		if ctx.PDLeg().PrefillCachedTokensInvalid() {
			obs.CachedTokensInvalid = true
			return
		}
		cached, hasCached = ctx.PDLeg().PrefillCachedTokens()
	} else {
		cached, hasCached = in.CachedTokens, in.HasCachedTokens
	}
	if !hasCached {
		return
	}
	if !obs.InputTokens.Valid || cached < 0 || cached > obs.InputTokens.Value {
		obs.CachedTokensInvalid = true
		return
	}
	obs.CachedTokens = NewOptionalInt64(cached)
	obs.ComputedInputTokens = NewOptionalInt64(obs.InputTokens.Value - cached)
}

// populateDisjointTokenFields normalizes Anthropic-style disjoint usage fields
// (where input_tokens excludes cache_creation_input_tokens and
// cache_read_input_tokens) into total InputTokens, CachedTokens, and
// ComputedInputTokens, guarding against negative counts and int64 overflow.
func populateDisjointTokenFields(obs *perfObservation, in *CompletionInput) {
	cacheCreation := int64(0)
	if in.HasCacheCreationTokens {
		if in.CacheCreationTokens < 0 {
			obs.CachedTokensInvalid = true
			if in.HasInputTokens && in.InputTokens >= 0 {
				obs.InputTokens = NewOptionalInt64(in.InputTokens)
			}
			return
		}
		cacheCreation = in.CacheCreationTokens
	}
	if !in.HasInputTokens || in.InputTokens < 0 {
		if in.HasCachedTokens {
			obs.CachedTokensInvalid = true
		}
		return
	}
	if cacheCreation > math.MaxInt64-in.InputTokens {
		obs.CachedTokensInvalid = true
		obs.InputTokens = NewOptionalInt64(in.InputTokens)
		return
	}
	computed := in.InputTokens + cacheCreation
	if !in.HasCachedTokens {
		obs.InputTokens = NewOptionalInt64(computed)
		return
	}
	if in.CachedTokens < 0 || in.CachedTokens > math.MaxInt64-computed {
		obs.CachedTokensInvalid = true
		obs.InputTokens = NewOptionalInt64(computed)
		return
	}
	obs.InputTokens = NewOptionalInt64(computed + in.CachedTokens)
	obs.CachedTokens = NewOptionalInt64(in.CachedTokens)
	obs.ComputedInputTokens = NewOptionalInt64(computed)
}

// populateEngineNativeFields maps optional engine-native per-request timing
// fields (e.g., vLLM --enable-per-request-metrics) onto obs.
//
// In vLLM, time_to_first_token_ms is measured from scheduling to the first
// output token (excluding queue_time_ms), and queue_time_ms is the wait before
// scheduling. aibrix_perf_ttft_ms{source="engine_native"} publishes
// time_to_first_token_ms directly while queue_time_ms stays on
// aibrix_perf_engine_queue_wait_ms. On disaggregated PD requests
// (PrefillStartTime set), the client-facing response comes from the decode pod
// whose queue_time_ms and time_to_first_token_ms exclude prefill-pod work and
// would misattribute prefill latency onto the decode pod's L5 labels; only
// decode-side generation_ms and tpot_ms are recorded there.
func populateEngineNativeFields(obs *perfObservation, eng *EngineNativeMetrics, ctx *types.RoutingContext) {
	if eng == nil {
		return
	}
	isDisaggregatedPrefill := ctx != nil && !ctx.PrefillStartTime.IsZero()
	if !isDisaggregatedPrefill {
		if eng.HasQueueTimeMs && eng.QueueTimeMs >= 0 {
			obs.EngineQueueWaitMs = NewOptionalFloat64(eng.QueueTimeMs)
		}
		if eng.HasTimeToFirstTokenMs && eng.TimeToFirstTokenMs >= 0 {
			obs.PrefillTimeMs = NewOptionalFloat64(eng.TimeToFirstTokenMs)
			obs.EngineNativeTTFTMs = NewOptionalFloat64(eng.TimeToFirstTokenMs)
		}
		if eng.HasTimeToFirstContentTokenMs && eng.TimeToFirstContentTokenMs >= 0 {
			obs.EngineNativeVisibleTTFTMs = NewOptionalFloat64(eng.TimeToFirstContentTokenMs)
		}
	}
	if eng.HasGenerationTimeMs && eng.GenerationTimeMs >= 0 {
		obs.EngineNativeGenerationMs = NewOptionalFloat64(eng.GenerationTimeMs)
	}
	if eng.HasMeanITLMs {
		if eng.MeanITLMs >= 0 {
			obs.EngineNativeTPOTMs = NewOptionalFloat64(eng.MeanITLMs)
		}
	} else if obs.EngineNativeGenerationMs.Valid && obs.OutputTokens.Valid && obs.OutputTokens.Value >= 2 && (ctx == nil || !ctx.MultiCandidate) {
		obs.EngineNativeTPOTMs = NewOptionalFloat64(obs.EngineNativeGenerationMs.Value / float64(obs.OutputTokens.Value-1))
	}
	if obs.EngineQueueWaitMs.Valid && obs.PrefillTimeMs.Valid && obs.EngineNativeGenerationMs.Valid {
		obs.EngineE2EMs = NewOptionalFloat64(obs.EngineQueueWaitMs.Value + obs.PrefillTimeMs.Value + obs.EngineNativeGenerationMs.Value)
	}
}

// populateGatewayObservedFields derives streaming gateway-observed TTFT,
// visible TTFT, generation duration, and TPOT from endpoint-aware SSE output
// timestamps. Merged single-chunk SSE bursts (< 10ms across >= 4 output tokens)
// suppress both gateway-observed TTFT and TPOT.
func populateGatewayObservedFields(obs *perfObservation, in *CompletionInput, ctx *types.RoutingContext) {
	if ctx != nil && ctx.MultiCandidate {
		obs.MultiCandidate = true
	}
	if !in.Stream {
		return
	}
	if in.TrackLastOutput && obs.OutputTokens.Valid && obs.OutputTokens.Value >= minGatewayObservedTPOTOutputTokens &&
		!in.FirstGeneratedOutputTime.IsZero() && !in.LastGeneratedOutputTime.IsZero() {
		genMs := in.LastGeneratedOutputTime.Sub(in.FirstGeneratedOutputTime).Seconds() * 1000.0
		if genMs < minGatewayObservedGenerationMs {
			obs.MergedChunk = true
			return
		}
		if !obs.MultiCandidate {
			obs.GatewayObservedGenerationMs = NewOptionalFloat64(genMs)
			obs.GatewayObservedTPOTMs = NewOptionalFloat64(genMs / float64(obs.OutputTokens.Value-1))
		}
	} else if !in.TrackLastOutput && obs.OutputTokens.Valid && obs.OutputTokens.Value >= minGatewayObservedTPOTOutputTokens &&
		!in.FirstGeneratedOutputTime.IsZero() && !obs.CompletionTime.IsZero() {
		// Since FirstGeneratedOutputTime <= LastGeneratedOutputTime <= CompletionTime,
		// a total remaining span < 10ms across >= 4 output tokens guarantees a merged
		// single-chunk SSE burst even on unsampled streams or disaggregated PD streams
		// whose decode pod auto-skipped Tier 2 LastGeneratedOutputTime scanning.
		spanMs := obs.CompletionTime.Sub(in.FirstGeneratedOutputTime).Seconds() * 1000.0
		if spanMs >= 0 && spanMs < minGatewayObservedGenerationMs {
			obs.MergedChunk = true
			return
		}
	}
	// Match the replica concurrency snapshot at dispatch. For disaggregated
	// requests, DispatchOrigin starts at prefill so TTFT includes both legs.
	if !obs.DispatchOrigin.IsZero() && !in.FirstGeneratedOutputTime.IsZero() {
		if ttftMs := in.FirstGeneratedOutputTime.Sub(obs.DispatchOrigin).Seconds() * 1000.0; ttftMs >= 0 {
			obs.GatewayObservedTTFTMs = NewOptionalFloat64(ttftMs)
		}
	}
	if !obs.DispatchOrigin.IsZero() && !in.FirstVisibleContentTime.IsZero() {
		if visMs := in.FirstVisibleContentTime.Sub(obs.DispatchOrigin).Seconds() * 1000.0; visMs >= 0 {
			obs.GatewayObservedVisibleTTFTMs = NewOptionalFloat64(visMs)
		}
	}
}

func (c *PerformanceCollector) populateRoutingFields(obs *perfObservation, ctx *types.RoutingContext, model, podKey string, dispatchTime, completionTime time.Time) *v1.Pod {
	obs.Endpoint = normalizeEndpoint(ctx.ReqPath)
	obs.ArrivalTime = ctx.RoutingStart()
	if !ctx.PrefillStartTime.IsZero() {
		obs.DispatchOrigin = ctx.PrefillStartTime
	} else {
		obs.DispatchOrigin = dispatchTime
	}
	if ctx.ResolvedStrategy != "" {
		obs.RoutingStrategy = ctx.ResolvedStrategy
	} else {
		obs.RoutingStrategy = string(ctx.Algorithm)
	}

	if !obs.ArrivalTime.IsZero() {
		if e2e := completionTime.Sub(obs.ArrivalTime).Seconds() * 1000.0; e2e >= 0 {
			obs.GatewayE2EMs = NewOptionalFloat64(e2e)
		}
	}
	if qWait, ok := ctx.GatewayQueueWait(); ok {
		if qMs := qWait.Seconds() * 1000.0; qMs >= 0 {
			obs.GatewayQueueWaitMs = NewOptionalFloat64(qMs)
		}
	}

	var targetPod *v1.Pod
	if ctx.HasRouted() {
		targetPod = ctx.TargetPod()
	}
	// For PD requests, pd/router calls ctx.SetTargetPod(decodePod) after prefill,
	// so serving_config, gpu_type, and engine reflect the decode pod on routed
	// completions; prefill failures before SetTargetPod fall back to
	// unattributed/unknown (retaining ctx.Engine when already set).
	if targetPod != nil {
		if podKey == "" {
			podKey = utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)
		}
		obs.PodKey = podKey
		if c.store != nil {
			obs.Engine, obs.ServingConfig, obs.GPUType, obs.DeploymentMode = c.store.ResolvePodTelemetry(targetPod, podKey, model)
		} else if c.telemetryResolver != nil {
			obs.Engine = c.telemetryResolver.ResolvedPodEngine(targetPod, model)
			obs.ServingConfig = c.telemetryResolver.ResolvedPodServingConfig(targetPod, model, obs.Engine)
			obs.GPUType = c.telemetryResolver.ResolvedPodGPUType(targetPod)
			obs.DeploymentMode = cache.PodRequestDeploymentMode(targetPod)
		} else {
			obs.Engine = cache.PodEngineType(targetPod, ctx.Engine)
			obs.ServingConfig = cache.PodServingConfig(targetPod, obs.Engine)
			obs.GPUType = cache.PodGPUType(targetPod)
			obs.DeploymentMode = cache.PodRequestDeploymentMode(targetPod)
		}
		return targetPod
	}

	if ctx.Engine != "" {
		obs.Engine = ctx.Engine
	}
	if ctx.ResolvedStrategy == string(types.RouterPD) || ctx.Algorithm == types.RouterPD || !ctx.PrefillStartTime.IsZero() {
		obs.DeploymentMode = cache.TelemetryDeploymentModeDisaggregated
	}
	return nil
}

func (c *PerformanceCollector) observeMetrics(obs *perfObservation) {
	m := c.metrics
	model, lora, sc, gpu, eng, mode := obs.Model, obs.LoraAdapter, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode

	m.requestsCompleted.WithLabelValues(model, lora, sc, gpu, eng, mode, string(obs.CompletionStatus)).Inc()

	if obs.CompletionStatus == CompletionSuccess && obs.GatewayE2EMs.Valid {
		m.gatewayE2EMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.GatewayE2EMs.Value)
	}
	if obs.GatewayQueueWaitMs.Valid {
		m.gatewayQueueMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.GatewayQueueWaitMs.Value)
	}

	if obs.InputTokens.Valid {
		m.tokensTotal.WithLabelValues(model, lora, sc, gpu, eng, mode, "input").Add(float64(obs.InputTokens.Value))
	}
	if obs.OutputTokens.Valid {
		m.tokensTotal.WithLabelValues(model, lora, sc, gpu, eng, mode, "output").Add(float64(obs.OutputTokens.Value))
	}
	if obs.CachedTokens.Valid && obs.ComputedInputTokens.Valid && obs.InputTokens.Valid {
		m.tokensTotal.WithLabelValues(model, lora, sc, gpu, eng, mode, "cached_input").Add(float64(obs.CachedTokens.Value))
		m.tokensTotal.WithLabelValues(model, lora, sc, gpu, eng, mode, "computed_input").Add(float64(obs.ComputedInputTokens.Value))
		m.tokensTotal.WithLabelValues(model, lora, sc, gpu, eng, mode, "input_with_cache_metrics").Add(float64(obs.InputTokens.Value))
	}

	if obs.CompletionStatus == CompletionSuccess && obs.IsGenerative {
		c.observeGenerativeMetrics(obs)
		c.observeFieldObservations(obs)
	}
}

func (c *PerformanceCollector) observeGenerativeMetrics(obs *perfObservation) {
	m := c.metrics
	model, sc, gpu, eng, mode := obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode

	if obs.EngineQueueWaitMs.Valid {
		m.engineQueueMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.EngineQueueWaitMs.Value)
	}
	if obs.PrefillTimeMs.Valid {
		m.prefillMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.PrefillTimeMs.Value)
	}
	if obs.EngineNativeGenerationMs.Valid {
		m.generationMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.EngineNativeGenerationMs.Value)
	}
	if obs.EngineNativeTTFTMs.Valid {
		m.ttftMs.WithLabelValues(model, sc, gpu, eng, mode, sourceEngineNative).Observe(obs.EngineNativeTTFTMs.Value)
		c.observeConcurrencyTTFT(obs, sourceEngineNative, obs.EngineNativeTTFTMs.Value)
	}
	if obs.EngineNativeTPOTMs.Valid {
		m.tpotMs.WithLabelValues(model, sc, gpu, eng, mode, sourceEngineNative).Observe(obs.EngineNativeTPOTMs.Value)
		c.observeConcurrencyTPOT(obs, sourceEngineNative, obs.EngineNativeTPOTMs.Value)
	}
	if obs.GatewayObservedTTFTMs.Valid && (!obs.EngineNativeTTFTMs.Valid || c.pairedValidationMode) {
		m.ttftMs.WithLabelValues(model, sc, gpu, eng, mode, sourceGatewayObserved).Observe(obs.GatewayObservedTTFTMs.Value)
		c.observeConcurrencyTTFT(obs, sourceGatewayObserved, obs.GatewayObservedTTFTMs.Value)
	}
	if obs.GatewayObservedTPOTMs.Valid && (!obs.EngineNativeTPOTMs.Valid || c.pairedValidationMode) {
		m.tpotMs.WithLabelValues(model, sc, gpu, eng, mode, sourceGatewayObserved).Observe(obs.GatewayObservedTPOTMs.Value)
		c.observeConcurrencyTPOT(obs, sourceGatewayObserved, obs.GatewayObservedTPOTMs.Value)
	}
}

func (c *PerformanceCollector) observeFieldObservations(obs *perfObservation) {
	m := c.metrics
	model := obs.Model

	if !obs.EngineNativeTTFTMs.Valid || c.pairedValidationMode {
		switch {
		case !obs.Stream || obs.MergedChunk:
			m.fieldObservation.WithLabelValues(model, "ttft", sourceGatewayObserved, "ineligible").Inc()
		case obs.GatewayObservedTTFTMs.Valid:
			m.fieldObservation.WithLabelValues(model, "ttft", sourceGatewayObserved, "observed").Inc()
		default:
			m.fieldObservation.WithLabelValues(model, "ttft", sourceGatewayObserved, "missing").Inc()
		}
	}

	if !obs.EngineNativeTPOTMs.Valid || c.pairedValidationMode {
		switch {
		case !obs.Stream:
			// Gate non-streaming TPOT ineligibility on Sampled so non-streaming and
			// streaming TPOT field observations share the same sampling denominator.
			if obs.Sampled {
				m.fieldObservation.WithLabelValues(model, "tpot", sourceGatewayObserved, "ineligible").Inc()
			}
		case !obs.TrackLastOutput:
			// Unsampled stream (or engine_native active): do not emit missing/ineligible.
		case obs.GatewayObservedTPOTMs.Valid:
			m.fieldObservation.WithLabelValues(model, "tpot", sourceGatewayObserved, "observed").Inc()
		case obs.MergedChunk || obs.MultiCandidate || (obs.OutputTokens.Valid && obs.OutputTokens.Value < minGatewayObservedTPOTOutputTokens):
			m.fieldObservation.WithLabelValues(model, "tpot", sourceGatewayObserved, "ineligible").Inc()
		default:
			m.fieldObservation.WithLabelValues(model, "tpot", sourceGatewayObserved, "missing").Inc()
		}
	}

	if !obs.InputTokens.Valid || !obs.OutputTokens.Valid {
		m.fieldObservation.WithLabelValues(model, "usage", sourceEngineUsage, "missing").Inc()
	} else {
		m.fieldObservation.WithLabelValues(model, "usage", sourceEngineUsage, "observed").Inc()
	}

	switch {
	case obs.CachedTokensInvalid:
		m.fieldObservation.WithLabelValues(model, "cached_tokens", sourceEngineUsage, "invalid").Inc()
	case obs.CachedTokens.Valid:
		m.fieldObservation.WithLabelValues(model, "cached_tokens", sourceEngineUsage, "observed").Inc()
	default:
		m.fieldObservation.WithLabelValues(model, "cached_tokens", sourceEngineUsage, "missing").Inc()
	}

	if obs.hasEngineNative() {
		m.fieldObservation.WithLabelValues(model, "engine_metrics", sourceEngineNative, "observed").Inc()
	} else {
		m.fieldObservation.WithLabelValues(model, "engine_metrics", sourceEngineNative, "missing").Inc()
	}
}

func (obs *perfObservation) hasEngineNative() bool {
	return obs.EngineQueueWaitMs.Valid ||
		obs.PrefillTimeMs.Valid ||
		obs.EngineNativeGenerationMs.Valid ||
		obs.EngineNativeTTFTMs.Valid ||
		obs.EngineNativeVisibleTTFTMs.Valid ||
		obs.EngineNativeTPOTMs.Valid
}

func (c *PerformanceCollector) observeConcurrencyTTFT(obs *perfObservation, source string, ttftMs float64) {
	if !obs.DispatchSnapshot.Running.Valid {
		return
	}
	bucket := concurrencyBucket(obs.DispatchSnapshot.Running.Value + 1)
	m := c.metrics
	m.concurrencyTTFTMsSum.WithLabelValues(obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode, source, bucket).Add(ttftMs)
	m.concurrencyTTFTCount.WithLabelValues(obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode, source, bucket).Inc()
}

func (c *PerformanceCollector) observeConcurrencyTPOT(obs *perfObservation, source string, tpotMs float64) {
	var midTotal float64
	switch {
	case obs.FirstTokenSnapshot.Running.Valid && obs.EndSnapshot.Running.Valid:
		midTotal = 0.5*float64(obs.FirstTokenSnapshot.Running.Value+obs.EndSnapshot.Running.Value) + 1.0
	case obs.EndSnapshot.Running.Valid:
		midTotal = float64(obs.EndSnapshot.Running.Value) + 1.0
	default:
		return
	}
	bucket := concurrencyBucket(int64(math.Round(midTotal)))
	m := c.metrics
	m.concurrencyTPOTMsSum.WithLabelValues(obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode, source, bucket).Add(tpotMs)
	m.concurrencyTPOTCount.WithLabelValues(obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode, source, bucket).Inc()
	m.concurrencyRunningSum.WithLabelValues(obs.Model, obs.ServingConfig, obs.GPUType, obs.Engine, obs.DeploymentMode, source, bucket).Add(midTotal)
}

func buildPerformanceRecord(obs *perfObservation) RequestPerformanceRecord {
	prov := ProvenanceUnknown
	switch {
	case obs.hasEngineNative():
		prov = ProvenanceEngineNative
	case obs.GatewayObservedTTFTMs.Valid || obs.GatewayObservedTPOTMs.Valid:
		prov = ProvenanceGatewayObserved
	}

	cachedSrc := CachedTokensUnavailable
	if obs.CachedTokens.Valid {
		cachedSrc = CachedTokensEngineUsage
	}

	ttft := obs.EngineNativeTTFTMs
	if !ttft.Valid {
		ttft = obs.GatewayObservedTTFTMs
	}
	visibleTTFT := obs.EngineNativeVisibleTTFTMs
	if !visibleTTFT.Valid {
		visibleTTFT = obs.GatewayObservedVisibleTTFTMs
	}
	tpot := obs.EngineNativeTPOTMs
	if !tpot.Valid {
		tpot = obs.GatewayObservedTPOTMs
	}
	genMs := obs.EngineNativeGenerationMs
	if !genMs.Valid {
		genMs = obs.GatewayObservedGenerationMs
	}

	return RequestPerformanceRecord{
		RequestArrivalTime:       obs.ArrivalTime,
		RequestDispatchTime:      obs.DispatchOrigin,
		RequestCompletionTime:    obs.CompletionTime,
		Model:                    obs.Model,
		LoraAdapter:              obs.LoraAdapter,
		ServingConfig:            obs.ServingConfig,
		GPUType:                  obs.GPUType,
		Engine:                   obs.Engine,
		DeploymentMode:           obs.DeploymentMode,
		Endpoint:                 obs.Endpoint,
		PodKey:                   obs.PodKey,
		RoutingStrategy:          obs.RoutingStrategy,
		CompletionStatus:         obs.CompletionStatus,
		Provenance:               prov,
		Stream:                   obs.Stream,
		InputTokens:              obs.InputTokens,
		CachedTokens:             obs.CachedTokens,
		CachedTokensSource:       cachedSrc,
		ComputedInputTokens:      obs.ComputedInputTokens,
		OutputTokens:             obs.OutputTokens,
		RunningAtRoute:           obs.DispatchSnapshot.Running,
		WaitingAtRoute:           obs.DispatchSnapshot.Waiting,
		WaitingAtRouteAgeMs:      obs.DispatchSnapshot.WaitingAgeMs,
		KVCacheUsageAtRoute:      obs.DispatchSnapshot.KVCacheUsage,
		KVCacheUsageAtRouteAgeMs: obs.DispatchSnapshot.KVCacheUsageAgeMs,
		RunningAtFirstToken:      obs.FirstTokenSnapshot.Running,
		WaitingAtFirstToken:      obs.FirstTokenSnapshot.Waiting,
		WaitingAtFirstTokenAgeMs: obs.FirstTokenSnapshot.WaitingAgeMs,
		RunningAtEnd:             obs.EndSnapshot.Running,
		WaitingAtEnd:             obs.EndSnapshot.Waiting,
		WaitingAtEndAgeMs:        obs.EndSnapshot.WaitingAgeMs,
		KVCacheUsageAtEnd:        obs.EndSnapshot.KVCacheUsage,
		KVCacheUsageAtEndAgeMs:   obs.EndSnapshot.KVCacheUsageAgeMs,
		GatewayQueueWaitMs:       obs.GatewayQueueWaitMs,
		EngineQueueWaitMs:        obs.EngineQueueWaitMs,
		PrefillTimeMs:            obs.PrefillTimeMs,
		GenerationTimeMs:         genMs,
		TTFTMs:                   ttft,
		VisibleTTFTMs:            visibleTTFT,
		TPOTMs:                   tpot,
		GatewayObservedTTFTMs:    obs.GatewayObservedTTFTMs,
		GatewayObservedTPOTMs:    obs.GatewayObservedTPOTMs,
		GatewayE2EMs:             obs.GatewayE2EMs,
		EngineE2EMs:              obs.EngineE2EMs,
	}
}
