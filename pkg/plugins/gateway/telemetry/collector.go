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
	"time"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
)

func normalizeEndpoint(reqPath string) string {
	if idx := strings.IndexByte(reqPath, '?'); idx >= 0 {
		return reqPath[:idx]
	}
	return reqPath
}

func isGenerativeLanguagePath(reqPath string) bool {
	switch normalizeEndpoint(reqPath) {
	case endpointChatCompletions, endpointCompletions, endpointResponses, endpointMessages:
		return true
	default:
		return false
	}
}

// PerformanceCollector implements opt-in, strategy-independent Phase 0
// performance telemetry exporting native low-cardinality Prometheus metrics.
type PerformanceCollector struct {
	cache     cache.Cache
	metrics   *perfMetrics
	now       func() time.Time
	closeOnce sync.Once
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
	return &PerformanceCollector{
		cache:   c,
		metrics: newPerfMetrics(cfg.Registerer),
		now:     time.Now,
	}
}

// Close unregisters Prometheus collectors owned by this instance idempotently
// (nil-safe). Assumes single-owner-per-Registerer lifecycle: collectors adopted
// via AlreadyRegisteredError are not unregistered here, while closing the
// registering owner unregisters them from the shared Registerer.
func (c *PerformanceCollector) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.metrics.unregister()
	})
}

// RecordArrival increments aibrix_perf_requests_arrived_total once per tracked request.
func (c *PerformanceCollector) RecordArrival(model, loraAdapter string) {
	if c == nil || model == "" {
		return
	}
	c.metrics.requestsArrived.WithLabelValues(model, loraAdapter).Inc()
}

// RecordCompletion finalizes base telemetry observations and emits Prometheus
// metrics for a completed, rejected, cancelled, or errored request.
func (c *PerformanceCollector) RecordCompletion(in CompletionInput) {
	if c == nil || in.Model == "" {
		return
	}
	obs := c.buildObservation(in, c.now())
	c.observeMetrics(obs)
}

func (c *PerformanceCollector) buildObservation(in CompletionInput, completionTime time.Time) perfObservation {
	ctx := in.RouterCtx
	status := in.Status
	if status == "" {
		status = CompletionError
	}
	obs := perfObservation{
		Model:            in.Model,
		LoraAdapter:      in.LoraAdapter,
		ServingConfig:    cache.TelemetryUnattributedServingConfig,
		GPUType:          cache.TelemetryUnknownLabel,
		Engine:           cache.TelemetryUnknownLabel,
		DeploymentMode:   cache.TelemetryDeploymentModeAggregated,
		CompletionStatus: status,
	}

	if ctx == nil {
		return obs
	}

	c.populateRoutingFields(&obs, ctx, in.Model, completionTime)

	// Record token counts and engine-native metrics only on error-free
	// successful completions (missing != 0 invariant).
	if status == CompletionSuccess && !ctx.RespError {
		populateTokenFields(&obs, in, ctx)
		if isGenerativeLanguagePath(obs.Endpoint) {
			populateEngineNativeFields(&obs, in.EngineNative, ctx)
		}
	}

	return obs
}

// populateTokenFields normalizes input, output, cached, and computed input
// tokens across OpenAI-inclusive and Anthropic-disjoint wire formats. For
// disaggregated PD requests (PrefillStartTime set), cached_tokens is sourced
// exclusively from the prefill pod's PDLegState so decode-side post-KV-transfer
// 100% cache hits are never reported as prefix cache hits.
func populateTokenFields(obs *perfObservation, in CompletionInput, ctx *types.RoutingContext) {
	if in.HasOutputTokens && in.OutputTokens >= 0 {
		obs.OutputTokens = newOptionalInt64(in.OutputTokens)
	}

	// Disaggregated PD only runs on OpenAI-inclusive endpoints today; non-PD
	// Anthropic /v1/messages requests normalize disjoint input/cache fields.
	isDisaggregatedPrefill := ctx != nil && !ctx.PrefillStartTime.IsZero()
	if !isDisaggregatedPrefill && (in.DisjointCacheInputTokens || obs.Endpoint == endpointMessages) {
		populateDisjointTokenFields(obs, in)
		return
	}

	if in.HasInputTokens && in.InputTokens >= 0 {
		obs.InputTokens = newOptionalInt64(in.InputTokens)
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
	obs.CachedTokens = newOptionalInt64(cached)
	obs.ComputedInputTokens = newOptionalInt64(obs.InputTokens.Value - cached)
}

// populateDisjointTokenFields normalizes Anthropic-style disjoint usage fields
// (where input_tokens excludes cache_creation_input_tokens and
// cache_read_input_tokens) into total InputTokens, CachedTokens, and
// ComputedInputTokens, guarding against negative counts and int64 overflow.
func populateDisjointTokenFields(obs *perfObservation, in CompletionInput) {
	cacheCreation := int64(0)
	if in.HasCacheCreationTokens {
		if in.CacheCreationTokens < 0 {
			obs.CachedTokensInvalid = true
			if in.HasInputTokens && in.InputTokens >= 0 {
				obs.InputTokens = newOptionalInt64(in.InputTokens)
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
		obs.InputTokens = newOptionalInt64(in.InputTokens)
		return
	}
	computed := in.InputTokens + cacheCreation
	if !in.HasCachedTokens {
		obs.InputTokens = newOptionalInt64(computed)
		return
	}
	if in.CachedTokens < 0 || in.CachedTokens > math.MaxInt64-computed {
		obs.CachedTokensInvalid = true
		obs.InputTokens = newOptionalInt64(computed)
		return
	}
	obs.InputTokens = newOptionalInt64(computed + in.CachedTokens)
	obs.CachedTokens = newOptionalInt64(in.CachedTokens)
	obs.ComputedInputTokens = newOptionalInt64(computed)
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
			obs.EngineQueueWaitMs = newOptionalFloat64(eng.QueueTimeMs)
		}
		if eng.HasTimeToFirstTokenMs && eng.TimeToFirstTokenMs >= 0 {
			obs.PrefillTimeMs = newOptionalFloat64(eng.TimeToFirstTokenMs)
			obs.TTFTMs = newOptionalFloat64(eng.TimeToFirstTokenMs)
		}
	}
	if eng.HasGenerationTimeMs && eng.GenerationTimeMs >= 0 {
		obs.GenerationTimeMs = newOptionalFloat64(eng.GenerationTimeMs)
	}
	if eng.HasMeanITLMs {
		if eng.MeanITLMs >= 0 {
			obs.TPOTMs = newOptionalFloat64(eng.MeanITLMs)
		}
	} else if obs.GenerationTimeMs.Valid && obs.OutputTokens.Valid && obs.OutputTokens.Value >= 2 && (ctx == nil || !ctx.MultiCandidate) {
		obs.TPOTMs = newOptionalFloat64(obs.GenerationTimeMs.Value / float64(obs.OutputTokens.Value-1))
	}
}

func (c *PerformanceCollector) populateRoutingFields(obs *perfObservation, ctx *types.RoutingContext, model string, completionTime time.Time) {
	obs.Endpoint = normalizeEndpoint(ctx.ReqPath)

	if !ctx.RequestTime.IsZero() {
		if e2e := completionTime.Sub(ctx.RequestTime).Seconds() * 1000.0; e2e >= 0 {
			obs.GatewayE2EMs = newOptionalFloat64(e2e)
		}
	}
	if qWait, ok := ctx.GatewayQueueWait(); ok {
		if qMs := qWait.Seconds() * 1000.0; qMs >= 0 {
			obs.GatewayQueueWaitMs = newOptionalFloat64(qMs)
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
		if resolver, ok := c.cache.(cache.PodTelemetryResolver); ok {
			obs.Engine = resolver.ResolvedPodEngine(targetPod, model)
			obs.ServingConfig = resolver.ResolvedPodServingConfig(targetPod, model, obs.Engine)
			obs.GPUType = resolver.ResolvedPodGPUType(targetPod)
		} else {
			obs.Engine = cache.PodEngineType(targetPod, ctx.Engine)
			obs.ServingConfig = cache.PodServingConfig(targetPod, obs.Engine)
			obs.GPUType = cache.PodGPUType(targetPod)
		}
		obs.DeploymentMode = cache.PodRequestDeploymentMode(targetPod)
		return
	}

	if ctx.Engine != "" {
		obs.Engine = ctx.Engine
	}
	if ctx.ResolvedStrategy == string(types.RouterPD) || ctx.Algorithm == types.RouterPD || !ctx.PrefillStartTime.IsZero() {
		obs.DeploymentMode = cache.TelemetryDeploymentModeDisaggregated
	}
}

func (c *PerformanceCollector) observeMetrics(obs perfObservation) {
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

	if obs.CompletionStatus == CompletionSuccess && isGenerativeLanguagePath(obs.Endpoint) {
		if obs.EngineQueueWaitMs.Valid {
			m.engineQueueMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.EngineQueueWaitMs.Value)
		}
		if obs.PrefillTimeMs.Valid {
			m.prefillMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.PrefillTimeMs.Value)
		}
		if obs.GenerationTimeMs.Valid {
			m.generationMs.WithLabelValues(model, sc, gpu, eng, mode).Observe(obs.GenerationTimeMs.Value)
		}
		if obs.TTFTMs.Valid {
			m.ttftMs.WithLabelValues(model, sc, gpu, eng, mode, sourceEngineNative).Observe(obs.TTFTMs.Value)
		}
		if obs.TPOTMs.Valid {
			m.tpotMs.WithLabelValues(model, sc, gpu, eng, mode, sourceEngineNative).Observe(obs.TPOTMs.Value)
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

		hasEngineNative := obs.EngineQueueWaitMs.Valid || obs.PrefillTimeMs.Valid || obs.GenerationTimeMs.Valid || obs.TTFTMs.Valid || obs.TPOTMs.Valid
		if hasEngineNative {
			m.fieldObservation.WithLabelValues(model, "engine_metrics", sourceEngineNative, "observed").Inc()
		} else {
			m.fieldObservation.WithLabelValues(model, "engine_metrics", sourceEngineNative, "missing").Inc()
		}
	}
}
