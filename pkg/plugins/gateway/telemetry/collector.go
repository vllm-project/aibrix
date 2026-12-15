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

	// Record each token count only when that specific field was present on an
	// error-free successful completion (missing != 0 invariant).
	if status == CompletionSuccess && !ctx.RespError {
		if in.HasInputTokens && in.InputTokens >= 0 {
			obs.InputTokens = newOptionalInt64(in.InputTokens)
		}
		if in.HasOutputTokens && in.OutputTokens >= 0 {
			obs.OutputTokens = newOptionalInt64(in.OutputTokens)
		}
	}

	return obs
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

	if obs.CompletionStatus == CompletionSuccess && isGenerativeLanguagePath(obs.Endpoint) {
		if !obs.InputTokens.Valid || !obs.OutputTokens.Valid {
			m.fieldObservation.WithLabelValues(model, "usage", "engine_usage", "missing").Inc()
		} else {
			m.fieldObservation.WithLabelValues(model, "usage", "engine_usage", "observed").Inc()
		}
	}
}
