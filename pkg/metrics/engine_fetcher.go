/*
Copyright 2025 The Aibrix Team.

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

package metrics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
	"k8s.io/klog/v2"
)

// EngineMetricsFetcherConfig holds configuration for engine metrics fetching
// ErrEngineResponseReceived marks a fetch that failed even though the engine returned an HTTP
// response (a non-200 status, or a 200 whose body could not be parsed / lacked the metric), as
// opposed to a connection failure or a context deadline where no response was received at all.
// Callers that bound a batch of scrapes by one overall deadline use this to tell a pod that
// answered (just not usefully) from a pod that never answered in time: the engine fetcher retries
// with backoff, so a pod that keeps returning 500 can have its final attempt cut by the deadline,
// and without this the error would look identical to an unreachable pod.
var ErrEngineResponseReceived = errors.New("engine responded but no usable metric was available")

type EngineMetricsFetcherConfig struct {
	Timeout     time.Duration
	MaxRetries  int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	InsecureTLS bool
}

// DefaultEngineMetricsFetcherConfig returns sensible defaults for engine metrics fetching
func DefaultEngineMetricsFetcherConfig() EngineMetricsFetcherConfig {
	return EngineMetricsFetcherConfig{
		Timeout:     10 * time.Second,
		MaxRetries:  3,
		BaseDelay:   1 * time.Second,
		MaxDelay:    15 * time.Second,
		InsecureTLS: true, // Engine pods typically use self-signed certs
	}
}

// EngineMetricsFetcher provides a unified interface for fetching typed metrics from inference engine pods
// It leverages the centralized metrics registry and type system in pkg/metrics
type EngineMetricsFetcher struct {
	client *http.Client
	config EngineMetricsFetcherConfig
}

// NewEngineMetricsFetcher creates a new engine metrics fetcher with default configuration
func NewEngineMetricsFetcher() *EngineMetricsFetcher {
	return NewEngineMetricsFetcherWithConfig(DefaultEngineMetricsFetcherConfig())
}

// NewEngineMetricsFetcherWithConfig creates a new engine metrics fetcher with custom configuration
func NewEngineMetricsFetcherWithConfig(config EngineMetricsFetcherConfig) *EngineMetricsFetcher {
	transport := &http.Transport{}
	if config.InsecureTLS {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	return &EngineMetricsFetcher{
		client: &http.Client{
			Timeout:   config.Timeout,
			Transport: transport,
		},
		config: config,
	}
}

// EngineMetricsResult contains the result of fetching metrics from an engine endpoint
type EngineMetricsResult struct {
	Identifier     string // Caller-provided identifier (e.g., pod name)
	Endpoint       string // The endpoint that was queried
	EngineType     string
	EngineDetected bool
	Metrics        map[string]MetricValue // Pod-scoped metrics
	ModelMetrics   map[string]MetricValue // Pod+Model-scoped metrics (key format: "model/metric")
	Errors         []error                // Any errors encountered during fetching
}

// metricsPathForEngine returns the Prometheus metrics path for the given engine type.
// trtllm exposes Prometheus-compatible metrics at /prometheus/metrics, all others use /metrics.
func metricsPathForEngine(engineType string) string {
	if engineType == "trtllm" {
		return "prometheus/metrics"
	}
	return "metrics"
}

// FetchTypedMetric fetches a single typed metric from an engine endpoint
// Note: if the client needs to fetch multiple metrics, it's better to use FetchAllTypedMetrics
func (ef *EngineMetricsFetcher) FetchTypedMetric(ctx context.Context, endpoint, engineType, identifier, metricName string) (MetricValue, error) {
	return ef.FetchTypedMetricWithPath(ctx, endpoint, engineType, identifier, metricName, "")
}

// FetchTypedMetricWithPath fetches a single typed metric at the supplied path.
// An empty path uses the engine's default metrics endpoint.
func (ef *EngineMetricsFetcher) FetchTypedMetricWithPath(ctx context.Context, endpoint, engineType, identifier, metricName, path string) (MetricValue, error) {
	// Get metric definition from central registry
	metricDef, exists := Metrics[metricName]
	if !exists {
		return nil, fmt.Errorf("metric %s not found in central registry", metricName)
	}

	// Only support raw pod metrics for simple fetching
	if metricDef.MetricSource != PodRawMetrics {
		return nil, fmt.Errorf("metric %s is not a raw pod metric, use FetchAllTypedMetrics for complex queries", metricName)
	}

	mappingEngine := directPodMetricMappingEngine(engineType, metricDef)
	rawMetricName, exists := metricDef.EngineMetricsNameMapping[mappingEngine]
	if !exists {
		return nil, fmt.Errorf("metric %s not supported for engine type %s", metricName, engineType)
	}
	omniName := omniRequestMetricName(metricName, engineType, metricDef)

	if path == "" {
		path = metricsPathForEngine(engineType)
	}
	url := fmt.Sprintf("http://%s/%s", endpoint, strings.TrimPrefix(path, "/"))

	var lastErr error
	// responded records whether any attempt reached the engine (a non-200, or a 200 we could not
	// parse). If the deadline later cuts a retry, we surface that so a deadline-bounded caller can
	// tell a pod that answered from one that never did.
	responded := false
	for attempt := 0; attempt <= ef.config.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := ef.calculateBackoffDelay(attempt)
			klog.V(4).InfoS("Retrying typed metric fetch from engine endpoint",
				"attempt", attempt, "delay", delay, "identifier", identifier, "metric", metricName)

			if err := sleepWithContext(ctx, delay); err != nil {
				if responded {
					return nil, fmt.Errorf("%w: %v", ErrEngineResponseReceived, err)
				}
				return nil, err
			}
		}

		// Fetch all metrics and parse the one we need
		allMetrics, err := ef.fetchAllMetricsFromURL(ctx, url)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrEngineResponseReceived) {
				responded = true
			}
			klog.V(4).InfoS("Failed to fetch metrics from engine endpoint",
				"attempt", attempt+1, "identifier", identifier, "error", err)
			continue
		}

		// Parse the specific metric we need
		resolvedName := resolveRawMetricName(allMetrics, rawMetricName, omniName)
		// Keep the standard SGLang queue when present, even if it reports zero.
		var metricValue MetricValue
		if engineType == EngineNameSGLang && metricName == NumRequestsWaiting &&
			len(allMetrics[resolvedName].GetMetric()) == 0 && allMetrics[sglangDiffusionQueue] != nil {
			metricValue, err = readSGLangDiffusionQueue(allMetrics[sglangDiffusionQueue])
		} else {
			metricValue, err = ef.parseMetricFromFamily(allMetrics, resolvedName, engineType, metricDef)
		}
		if err != nil {
			lastErr = err
			// A 200 body was fetched; the metric just was not present / usable in it.
			responded = true
			klog.V(4).InfoS("Failed to parse metric from engine endpoint",
				"attempt", attempt+1, "identifier", identifier, "metric", metricName, "error", err)
			continue
		}

		klog.V(4).InfoS("Successfully fetched typed metric from engine endpoint",
			"identifier", identifier, "metric", metricName, "value", metricValue, "attempt", attempt+1)
		return metricValue, nil
	}

	if responded {
		return nil, fmt.Errorf("%w: failed to fetch typed metric %s from engine endpoint %s after %d attempts: %v",
			ErrEngineResponseReceived, metricName, identifier, ef.config.MaxRetries+1, lastErr)
	}
	if mappingEngine != engineType && lastErr != nil {
		return nil, fmt.Errorf("failed to fetch typed metric %s from engine endpoint %s after %d attempts: %w",
			metricName, identifier, ef.config.MaxRetries+1, lastErr)
	}
	return nil, fmt.Errorf("failed to fetch typed metric %s from engine endpoint %s after %d attempts",
		metricName, identifier, ef.config.MaxRetries+1)
}

const sglangDiffusionQueue = "sglang:diffusion_num_queue_reqs"

// A single monolithic scheduler owns the Pod queue. Disaggregated roles
// and multiple replicas need an explicit aggregation policy.
func readSGLangDiffusionQueue(family *dto.MetricFamily) (MetricValue, error) {
	if family.GetType() != dto.MetricType_GAUGE || len(family.GetMetric()) != 1 {
		return nil, fmt.Errorf("expected one gauge for %s", family.GetName())
	}
	sample := family.GetMetric()[0]
	role, _ := GetLabelValueForKey(sample, "role")
	if role != "monolithic" || sample.GetGauge() == nil || sample.GetGauge().Value == nil {
		return nil, fmt.Errorf("expected a monolithic queue gauge for %s", family.GetName())
	}
	value := sample.GetGauge().GetValue()
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, fmt.Errorf("expected a finite nonnegative queue for %s, got %v", family.GetName(), value)
	}
	return GetCounterGaugeValue(sample, family.GetType())
}

// directPodMetricMappingEngine selects the registry key for a direct Pod scrape.
// Omni engines can reuse native backend gauges as stage metrics.
func directPodMetricMappingEngine(engineType string, metric Metric) string {
	if _, exists := metric.EngineMetricsNameMapping[engineType]; exists || metric.MetricType.Raw != Gauge {
		return engineType
	}

	var backend string
	switch engineType {
	case EngineNameSGLangOmni:
		backend = EngineNameSGLang
	case EngineNameVLLMOmni:
		backend = EngineNameVLLM
	default:
		return engineType
	}
	if strings.HasPrefix(metric.EngineMetricsNameMapping[backend], backend+":") {
		return backend
	}
	return engineType
}

// FetchRawMetric fetches a metric by its raw Prometheus name from an explicit metrics URL,
// bypassing the central metric registry. External sources such as the GPU optimizer expose
// caller-defined metrics on caller-defined paths, so neither the registry's metric
// definitions nor its per-engine paths apply to them.
func (ef *EngineMetricsFetcher) FetchRawMetric(ctx context.Context, url, identifier, rawMetricName string) (MetricValue, error) {
	for attempt := 0; attempt <= ef.config.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := ef.calculateBackoffDelay(attempt)
			klog.V(4).InfoS("Retrying raw metric fetch",
				"attempt", attempt, "delay", delay, "identifier", identifier, "metric", rawMetricName)

			if err := sleepWithContext(ctx, delay); err != nil {
				return nil, err
			}
		}

		// Do not attribute failures of external sources to the engine failure counter.
		allMetrics, err := ef.fetchMetricsFromURL(ctx, url, "", nil)
		if err != nil {
			klog.V(4).InfoS("Failed to fetch metrics from URL",
				"attempt", attempt+1, "identifier", identifier, "url", url, "error", err)
			continue
		}

		family, exists := allMetrics[rawMetricName]
		if !exists || len(family.Metric) == 0 {
			klog.V(4).InfoS("Raw metric not found in response",
				"attempt", attempt+1, "identifier", identifier, "metric", rawMetricName)
			continue
		}

		// Raw reads keep the first label group, or the original first sample if a count is negative.
		samples := family.Metric
		if rawMetricName == HTTPRequestTotal && !slices.ContainsFunc(samples, func(m *dto.Metric) bool {
			return m.GetCounter().GetValue() < 0
		}) {
			samples = mergeByEngineLabel(rawMetricName, family)
		}
		metricValue, err := GetCounterGaugeValue(samples[0], family.GetType())
		if err != nil {
			return nil, fmt.Errorf("failed to parse raw metric %s from %s: %w", rawMetricName, identifier, err)
		}
		return metricValue, nil
	}

	return nil, fmt.Errorf("failed to fetch raw metric %s from %s after %d attempts",
		rawMetricName, identifier, ef.config.MaxRetries+1)
}

// FetchAllTypedMetrics fetches all available typed metrics from an engine endpoint
func (ef *EngineMetricsFetcher) FetchAllTypedMetrics(ctx context.Context, endpoint, engineType, identifier string, requestedMetrics []string) (*EngineMetricsResult, error) {
	return ef.fetchTypedMetrics(ctx, endpoint, engineType, identifier, "", requestedMetrics, nil)
}

// FetchAllTypedMetricsWithCache is FetchAllTypedMetrics for an endpoint whose last parsed
// scrape cache keeps: a family whose lines have not changed since is not parsed again.
// A nil cache parses every family.
func (ef *EngineMetricsFetcher) FetchAllTypedMetricsWithCache(ctx context.Context, endpoint, engineType, identifier string, requestedMetrics []string, cache *ScrapeCache) (*EngineMetricsResult, error) {
	return ef.fetchTypedMetrics(ctx, endpoint, engineType, identifier, "", requestedMetrics, cache)
}

// ModelClaimEngineHint returns the engine used until a bound endpoint's
// exposition identifies it. ModelClaim supports only vLLM and SGLang.
func ModelClaimEngineHint(hint string) string {
	if hint == EngineNameSGLang {
		return EngineNameSGLang
	}
	return EngineNameVLLM
}

// FetchModelTypedMetrics reads model samples and supported pod totals from a bound engine.
func (ef *EngineMetricsFetcher) FetchModelTypedMetrics(ctx context.Context, endpoint, engineHint, identifier, servedModel string, requestedMetrics []string) (*EngineMetricsResult, error) {
	return ef.fetchTypedMetrics(ctx, endpoint, ModelClaimEngineHint(engineHint), identifier, servedModel, requestedMetrics, nil)
}

func (ef *EngineMetricsFetcher) fetchTypedMetrics(ctx context.Context, endpoint, engineType, identifier, servedModel string, requestedMetrics []string, cache *ScrapeCache) (*EngineMetricsResult, error) {
	result := &EngineMetricsResult{
		Identifier:   identifier,
		Endpoint:     endpoint,
		EngineType:   engineType,
		Metrics:      make(map[string]MetricValue),
		ModelMetrics: make(map[string]MetricValue),
		Errors:       []error{},
	}

	url := fmt.Sprintf("http://%s/%s", endpoint, metricsPathForEngine(engineType))

	// Parse requested metrics or all available metrics
	// TODO: it's better to return all metrics from the engine instead, right now the interface still accepts a list of metrics for filter.
	// filter logic could go outside.
	metricsToProcess := requestedMetrics
	if len(metricsToProcess) == 0 {
		// Get all available metrics for this engine type
		metricsToProcess = ef.getAvailableMetricsForEngine(result.EngineType)
	}
	// A bound ModelClaim scrape selects between vLLM and SGLang for its own endpoint.
	preferOmni := servedModel == ""
	families := rawFamiliesToParse(metricsToProcess, result.EngineType, preferOmni)
	if servedModel != "" {
		// Engines on one warm Pod may be different types. Parse both supported
		// sets of families from this request and select the engine per endpoint.
		otherEngine := EngineNameSGLang
		if result.EngineType == EngineNameSGLang {
			otherEngine = EngineNameVLLM
		}
		otherMetrics := requestedMetrics
		if len(otherMetrics) == 0 {
			otherMetrics = ef.getAvailableMetricsForEngine(otherEngine)
		}
		maps.Copy(families, rawFamiliesToParse(otherMetrics, otherEngine, false))
	}

	// Fetch raw metrics with retry logic
	var allMetrics map[string]*dto.MetricFamily
	var err error

	for attempt := 0; attempt <= ef.config.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := ef.calculateBackoffDelay(attempt)
			klog.V(4).InfoS("Retrying all typed metrics fetch from engine endpoint",
				"attempt", attempt, "delay", delay, "identifier", identifier)

			if err := sleepWithContext(ctx, delay); err != nil {
				return nil, err
			}
		}

		allMetrics, err = ef.fetchMetricsFromURLWithCache(ctx, url, LLMEngineMetricsQueryFail, families, cache)
		if err == nil {
			if klog.V(4).Enabled() {
				klog.V(4).InfoS("Successfully fetched raw metrics from engine endpoint",
					"identifier", identifier, "rawMetricsCount", len(allMetrics), "attempt", attempt+1)
			}
			break
		}

		klog.V(4).InfoS("Failed to fetch raw metrics from engine endpoint",
			"attempt", attempt+1, "identifier", identifier, "error", err)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to fetch raw metrics from engine endpoint %s after %d attempts: %v",
			identifier, ef.config.MaxRetries+1, err)
	}

	if servedModel != "" {
		if detected := modelClaimEngineType(allMetrics, ""); detected != "" {
			result.EngineType = detected
			result.EngineDetected = true
		} else {
			result.EngineType = engineType
		}
		if len(requestedMetrics) == 0 && result.EngineType != engineType {
			metricsToProcess = ef.getAvailableMetricsForEngine(result.EngineType)
		}
	}

	// Process each requested metric
	for _, metricName := range metricsToProcess {
		if skipAliasedEngineMetric(metricName, result.EngineType, metricsToProcess) {
			continue
		}
		metricDef, exists := Metrics[metricName]
		if !exists {
			result.Errors = append(result.Errors, fmt.Errorf("metric %s not found in central registry", metricName))
			continue
		}

		// Only process raw pod metrics (Prometheus queries handled separately)
		if metricDef.MetricSource != PodRawMetrics {
			continue
		}

		// Get raw metric name for this engine
		rawMetricName, exists := metricDef.EngineMetricsNameMapping[result.EngineType]
		if !exists {
			if klog.V(5).Enabled() {
				klog.V(5).InfoS("Metric not supported for engine type", "metric", metricName, "engine", result.EngineType)
			}
			continue
		}
		if preferOmni {
			omniName := omniRequestMetricName(metricName, result.EngineType, metricDef)
			rawMetricName = resolveRawMetricName(allMetrics, rawMetricName, omniName)
		}

		// Store in appropriate scope
		if metricDef.isPodMetricFor(servedModel) {
			metricValue, err := ef.parseMetricFromFamily(allMetrics, rawMetricName, result.EngineType, metricDef)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("failed to parse metric %s: %v in endpoint %s", metricName, err, identifier))
				continue
			}
			result.Metrics[metricName] = metricValue
		} else if metricDef.MetricScope == PodModelMetricScope {
			// Parse one value per model_name so models on a multi-model pod don't share a
			// single instance taken from metricFamily.Metric[0].
			modelMetrics, err := ef.parseModelMetricsFromFamily(allMetrics, rawMetricName, metricDef, servedModel)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Errorf("failed to parse metric %s: %v in endpoint %s", metricName, err, identifier))
				continue
			}
			for modelName, value := range modelMetrics {
				key := fmt.Sprintf("%s/%s", modelName, metricName)
				result.ModelMetrics[key] = value
			}
		}

		if klog.V(5).Enabled() {
			klog.V(5).InfoS("Successfully processed typed metric",
				"identifier", identifier, "metric", metricName, "scope", metricDef.MetricScope)
		}
	}

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("Completed typed metrics processing for engine endpoint",
			"identifier", identifier, "engine", result.EngineType,
			"podMetrics", len(result.Metrics), "modelMetrics", len(result.ModelMetrics),
			"errors", len(result.Errors))
	}

	return result, nil
}

// modelClaimEngineType resolves the engine from its own exposition. The hint
// breaks ties and handles an empty scrape, which can happen during startup.
func modelClaimEngineType(families map[string]*dto.MetricFamily, hint string) string {
	var vllm, sglang bool
	for name := range families {
		vllm = vllm || strings.HasPrefix(name, "vllm:")
		sglang = sglang || strings.HasPrefix(name, "sglang:")
	}
	switch {
	case vllm && !sglang:
		return EngineNameVLLM
	case sglang && !vllm:
		return EngineNameSGLang
	default:
		return hint
	}
}

// Helper methods

// calculateBackoffDelay calculates exponential backoff delay
func (ef *EngineMetricsFetcher) calculateBackoffDelay(attempt int) time.Duration {
	delay := time.Duration(float64(ef.config.BaseDelay) * math.Pow(2, float64(attempt-1)))
	if delay > ef.config.MaxDelay {
		delay = ef.config.MaxDelay
	}
	return delay
}

// sleepWithContext blocks for the given delay or until ctx is done, whichever comes first.
// It uses an explicit timer that is stopped on early return so a cancelled context does not
// leave a pending timer behind, unlike time.After, whose timer cannot be stopped.
func sleepWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Unlabeled Omni pods default to vLLM in GetEngineType. Prefer the pipeline
// request gauges when the scrape has samples for them.
func omniRequestMetricName(metricName, engineType string, metric Metric) string {
	if engineType == EngineNameVLLM && (metricName == NumRequestsRunning || metricName == NumRequestsWaiting) {
		return metric.EngineMetricsNameMapping[EngineNameVLLMOmni]
	}
	return ""
}

func resolveRawMetricName(families map[string]*dto.MetricFamily, defaultName, preferredName string) string {
	if preferredName != "" && len(families[preferredName].GetMetric()) > 0 {
		return preferredName
	}
	return defaultName
}

// skipAliasedEngineMetric reports whether metricName is a redundant alias of another
// metric already present in requested on engineType. InterTokenLatencySeconds and
// TimePerOutputTokenSeconds are distinct histograms on vLLM (per-token ITL vs legacy
// TPOT), but map to the same raw histogram on SGLang and TensorRT-LLM; skipping the
// alias in bulk scrapes prevents duplicate parsing, cache storage, 1m mean history,
// and Prometheus emission while preserving single-metric callers that request only
// InterTokenLatencySeconds.
func skipAliasedEngineMetric(metricName, engineType string, requested []string) bool {
	if metricName != InterTokenLatencySeconds {
		return false
	}
	itlDef, ok1 := Metrics[InterTokenLatencySeconds]
	tpotDef, ok2 := Metrics[TimePerOutputTokenSeconds]
	if !ok1 || !ok2 {
		return false
	}
	itlRaw, ok1 := itlDef.EngineMetricsNameMapping[engineType]
	tpotRaw, ok2 := tpotDef.EngineMetricsNameMapping[engineType]
	if !ok1 || !ok2 || itlRaw != tpotRaw {
		return false
	}
	return slices.Contains(requested, TimePerOutputTokenSeconds)
}

// rawFamiliesToParse returns the engine's raw metric families that FetchAllTypedMetrics
// reads for metricNames, so a scrape parses only those.
func rawFamiliesToParse(metricNames []string, engineType string, preferOmni bool) map[string]struct{} {
	families := map[string]struct{}{
		// mergeSGLangDPSeries weights sglang:token_usage by this family.
		"sglang:max_total_num_tokens": {},
	}
	for _, metricName := range metricNames {
		metricDef, exists := Metrics[metricName]
		if !exists || metricDef.MetricSource != PodRawMetrics {
			continue
		}
		if rawMetricName, exists := metricDef.EngineMetricsNameMapping[engineType]; exists {
			families[rawMetricName] = struct{}{}
		}
		if preferOmni {
			if omniName := omniRequestMetricName(metricName, engineType, metricDef); omniName != "" {
				families[omniName] = struct{}{}
			}
		}
	}
	return families
}

// getAvailableMetricsForEngine returns all metrics available for a given engine type
func (ef *EngineMetricsFetcher) getAvailableMetricsForEngine(engineType string) []string {
	var availableMetrics []string
	for metricName, metricDef := range Metrics {
		if metricDef.MetricSource == PodRawMetrics {
			if _, exists := metricDef.EngineMetricsNameMapping[engineType]; exists {
				availableMetrics = append(availableMetrics, metricName)
			}
		}
	}
	return availableMetrics
}

// parseMetricFromFamily reads one Pod value using the registered aggregation or label-selection rule.
func (ef *EngineMetricsFetcher) parseMetricFromFamily(allMetrics map[string]*dto.MetricFamily, rawMetricName, engineType string, metric Metric) (MetricValue, error) {
	metricFamily := allMetrics[rawMetricName]
	if metricFamily == nil {
		return nil, fmt.Errorf("raw metric %s not found", rawMetricName)
	}

	if len(metricFamily.Metric) == 0 {
		return nil, fmt.Errorf("no metric instances found for %s", rawMetricName)
	}
	if directPodMetricMappingEngine(engineType, metric) != engineType {
		return readOmniStageGauge(metricFamily, engineType, metric)
	}
	if metric.sumPodRequestGauge {
		return sumModelServingPodGauge(metricFamily, engineType)
	}
	if metric.sumPodRequestCounter {
		return sumPodCounter(metricFamily)
	}

	instance, err := selectMetricInstance(metricFamily.Metric, metric, rawMetricName)
	if err != nil {
		return nil, err
	}
	return ef.parseMetricInstance(instance, metricFamily, metric, rawMetricName)
}

// A stage is the unit of observation. One logical request can appear in several stages.
func readOmniStageGauge(family *dto.MetricFamily, engineType string, metric Metric) (MetricValue, error) {
	if family.GetType() != dto.MetricType_GAUGE {
		return nil, fmt.Errorf("expected gauge for %s, got %s", family.GetName(), family.GetType())
	}

	var total *dto.Metric
	var stage, modelName, replica string
	usesPriorityTotals := sglangPriorityQueueGauges[family.GetName()]
	for _, sample := range family.GetMetric() {
		sampleStage, _ := GetLabelValueForKey(sample, "stage")
		sampleModel, _ := GetLabelValueForKey(sample, "model_name")
		if sampleStage == "" || sampleModel == "" {
			return nil, fmt.Errorf("expected stage and model_name labels for %s", family.GetName())
		}
		if stage != "" && (stage != sampleStage || modelName != sampleModel) {
			return nil, fmt.Errorf("expected one %s stage and model for %s", engineType, family.GetName())
		}
		stage, modelName = sampleStage, sampleModel
		if engineType == EngineNameVLLMOmni {
			sampleReplica, _ := GetLabelValueForKey(sample, "replica")
			if sampleReplica == "" {
				return nil, fmt.Errorf("expected replica label for %s", family.GetName())
			}
			if replica != "" && replica != sampleReplica {
				return nil, fmt.Errorf("expected one vllm-omni replica for %s", family.GetName())
			}
			replica = sampleReplica
		}
		if priority, _ := GetLabelValueForKey(sample, "priority"); usesPriorityTotals && priority != "" {
			continue
		}
		if metric.RequiredLabelKey != "" {
			value, err := GetLabelValueForKey(sample, metric.RequiredLabelKey)
			if err != nil || value != metric.RequiredLabelValue {
				continue
			}
		}
		if total != nil {
			return nil, fmt.Errorf("multiple stage totals for %s", family.GetName())
		}
		total = sample
	}

	if total == nil || total.GetGauge() == nil || total.GetGauge().Value == nil {
		return nil, fmt.Errorf("missing stage total for %s", family.GetName())
	}
	value := total.GetGauge().GetValue()
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, fmt.Errorf("expected finite nonnegative stage total for %s, got %v", family.GetName(), value)
	}
	return GetCounterGaugeValue(total, family.GetType())
}

// sumModelServingPodGauge matches the Adapter's per-Pod aggregation for the standard request gauges.
func sumModelServingPodGauge(family *dto.MetricFamily, engineType string) (MetricValue, error) {
	if family.GetType() != dto.MetricType_GAUGE {
		return nil, fmt.Errorf("expected gauge for %s, got %s", family.GetName(), family.GetType())
	}
	samples := family.GetMetric()
	if engineType == EngineNameSGLang {
		samples = selectModelServingSGLangQueueSamples(samples)
	}
	var total float64
	for _, sample := range samples {
		gauge := sample.GetGauge()
		if gauge == nil || gauge.Value == nil {
			return nil, fmt.Errorf("missing gauge value for %s", family.GetName())
		}
		total += gauge.GetValue()
	}
	return &SimpleMetricValue{Value: total}, nil
}

// selectModelServingSGLangQueueSamples keeps one observation per queue and priority.
// TP, PP and EP ranks can report the same queue. Each DP rank owns an independent queue.
func selectModelServingSGLangQueueSamples(samples []*dto.Metric) []*dto.Metric {
	type seriesKey struct{ queue, priority string }
	seriesIndexes := make(map[seriesKey]int, len(samples))
	unique := make([]*dto.Metric, 0, len(samples))
	totals := make(map[string]struct{})
	for _, sample := range samples {
		priority, _ := GetLabelValueForKey(sample, "priority")
		queue := modelServingQueueLabelKey(sample)
		if priority == "" {
			totals[queue] = struct{}{}
		}
		key := seriesKey{queue, priority}
		if idx, exists := seriesIndexes[key]; exists {
			previous := unique[idx].GetGauge().GetValue()
			if sample.GetGauge().GetValue() > previous || math.IsNaN(previous) {
				unique[idx] = sample
			}
			continue
		}
		seriesIndexes[key] = len(unique)
		unique = append(unique, sample)
	}
	if len(totals) == 0 {
		return unique
	}
	selected := unique[:0]
	for _, sample := range unique {
		priority, _ := GetLabelValueForKey(sample, "priority")
		if priority != "" {
			if _, hasTotal := totals[modelServingQueueLabelKey(sample)]; hasTotal {
				continue
			}
		}
		selected = append(selected, sample)
	}
	return selected
}

func modelServingQueueLabelKey(sample *dto.Metric) string {
	labels := make(model.LabelSet, len(sample.GetLabel()))
	for _, pair := range sample.GetLabel() {
		name := pair.GetName()
		if name == "priority" || (sglangRankLabel(name) && name != "dp_rank") || pair.GetValue() == "" {
			continue
		}
		labels[model.LabelName(name)] = model.LabelValue(pair.GetValue())
	}
	return labels.String()
}

func sumPodCounter(family *dto.MetricFamily) (MetricValue, error) {
	if family == nil {
		return nil, fmt.Errorf("nil metric family")
	}
	if family.GetType() != dto.MetricType_COUNTER {
		return nil, fmt.Errorf("expected counter for %s, got %s", family.GetName(), family.GetType())
	}

	var total float64
	for _, sample := range family.GetMetric() {
		counter := sample.GetCounter()
		if counter == nil || counter.Value == nil {
			return nil, fmt.Errorf("missing counter value for %s", family.GetName())
		}
		value := counter.GetValue()
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("counter value for %s must be finite and nonnegative, got %v", family.GetName(), value)
		}
		total += value
		if math.IsInf(total, 0) || math.IsNaN(total) {
			return nil, fmt.Errorf("counter total for %s is not finite", family.GetName())
		}
	}
	return &SimpleMetricValue{Value: total}, nil
}

// selectMetricInstance returns the family instance parseMetricFromFamily
// should read. Most metrics report exactly one instance per pod/model and
// keep today's behavior of taking the first one; metric.RequiredLabelKey
// narrows that to the instance whose label matches, for a family that
// reports several instances under the same name distinguished only by a
// label (e.g. vllm:engine_sleep_state, one gauge per sleep_state value).
func selectMetricInstance(instances []*dto.Metric, metric Metric, rawMetricName string) (*dto.Metric, error) {
	instances = filterPriorityMetricInstances(instances, rawMetricName, false)
	if metric.RequiredLabelKey == "" {
		return instances[0], nil
	}
	for _, instance := range instances {
		value, err := GetLabelValueForKey(instance, metric.RequiredLabelKey)
		if err == nil && value == metric.RequiredLabelValue {
			return instance, nil
		}
	}
	return nil, fmt.Errorf(
		"no instance of %s has label %s=%s",
		rawMetricName, metric.RequiredLabelKey, metric.RequiredLabelValue,
	)
}

// sglangPriorityQueueGauges are the SGLang queue gauges written as a priority="" total
// followed by per-priority breakdowns. In SGLang's request counters and latency histograms
// priority="" instead means "no priority set", so only these families are filtered. They are
// the gauges mapped in metrics.go that SGLang v0.5.21 writes through _log_gauge_queue_count;
// num_retracted_reqs is written without a priority label, and num_prefill_prealloc_queue_reqs
// is not emitted by v0.5.21.
var sglangPriorityQueueGauges = map[string]bool{
	"sglang:num_running_reqs":               true,
	"sglang:num_queue_reqs":                 true,
	"sglang:num_decode_prealloc_queue_reqs": true,
}

// filterPriorityMetricInstances prefers SGLang's priority="" queue totals over per-priority
// breakdowns. Unlabeled series are retained, and a scope without a total keeps its existing
// selection behavior rather than summing breakdowns. perModel scopes totals by model_name, so a
// merged family keeps another model's breakdowns; pod-scoped reads use the whole family.
func filterPriorityMetricInstances(instances []*dto.Metric, rawMetricName string, perModel bool) []*dto.Metric {
	if !sglangPriorityQueueGauges[rawMetricName] {
		return instances
	}
	scope := func(instance *dto.Metric) string {
		if !perModel {
			return ""
		}
		model, _ := GetLabelValueForKey(instance, "model_name")
		return model
	}
	hasTotal := map[string]bool{}
	for _, instance := range instances {
		if priority, err := GetLabelValueForKey(instance, "priority"); err == nil && priority == "" {
			hasTotal[scope(instance)] = true
		}
	}
	if len(hasTotal) == 0 {
		return instances
	}
	filtered := make([]*dto.Metric, 0, len(instances))
	for _, instance := range instances {
		if priority, err := GetLabelValueForKey(instance, "priority"); err == nil && priority != "" && hasTotal[scope(instance)] {
			continue
		}
		filtered = append(filtered, instance)
	}
	return filtered
}

// parseModelMetricsFromFamily returns one MetricValue per model_name in the family, so models on a
// multi-model pod no longer share a single instance. Instances that repeat a model_name (differing
// only by a non-model label) are folded together by aggregateModelMetric.
func (ef *EngineMetricsFetcher) parseModelMetricsFromFamily(allMetrics map[string]*dto.MetricFamily, rawMetricName string, metric Metric, servedModel string) (map[string]MetricValue, error) {
	metricFamily := allMetrics[rawMetricName]
	if metricFamily == nil {
		return nil, fmt.Errorf("raw metric %s not found", rawMetricName)
	}

	if len(metricFamily.Metric) == 0 {
		return nil, fmt.Errorf("no metric instances found for %s", rawMetricName)
	}

	instances := filterPriorityMetricInstances(metricFamily.Metric, rawMetricName, true)
	if servedModel != "" {
		instances = selectBoundModelInstances(instances, servedModel)
	}
	modelMetrics := make(map[string]MetricValue)
	for _, familyMetric := range instances {
		modelName := servedModel
		if modelName == "" {
			modelName, _ = GetLabelValueForKey(familyMetric, "model_name")
			if modelName == "" {
				continue
			}
		}
		// A family that reports several instances per model_name,
		// distinguished only by a label (e.g. vllm:engine_sleep_state's
		// sleep_state), must be narrowed here too: aggregateModelMetric's
		// gauge folding keeps whichever instance the scrape lists last,
		// which is scrape-order dependent and defeats the label filter for
		// every caller of this model-scoped path (review on #2735).
		if metric.RequiredLabelKey != "" {
			labelValue, labelErr := GetLabelValueForKey(familyMetric, metric.RequiredLabelKey)
			if labelErr != nil || labelValue != metric.RequiredLabelValue {
				continue
			}
		}

		value, err := ef.parseMetricInstance(familyMetric, metricFamily, metric, rawMetricName)
		if err != nil {
			// Skip the malformed instance rather than dropping every model in the family.
			klog.V(4).InfoS("skipping metric instance that failed to parse",
				"metric", rawMetricName, "model", modelName, "err", err)
			continue
		}

		if servedModel != "" && metric.MetricType.IsRawMetric() {
			// Parsed DTO samples own their label maps. Add the served name for
			// engines that omit it, so storage and exported labels agree.
			value.GetLabelValues()["model_name"] = servedModel
		}
		if existing, ok := modelMetrics[modelName]; ok {
			value = aggregateModelMetric(existing, value, modelName, metric.MetricType.Raw)
		}
		modelMetrics[modelName] = value
	}

	if len(modelMetrics) == 0 {
		klog.V(4).InfoS("metric family has no model_name-labeled instances", "metric", rawMetricName)
	}

	return modelMetrics, nil
}

// An exact served-model match wins. Only a family with no concrete model
// labels can be attributed using the identity of the bound endpoint alone.
func selectBoundModelInstances(instances []*dto.Metric, servedModel string) []*dto.Metric {
	var matching []*dto.Metric
	hasOtherModel := false
	for _, instance := range instances {
		model, _ := GetLabelValueForKey(instance, "model_name")
		switch model {
		case servedModel:
			matching = append(matching, instance)
		case "", "undefined":
		default:
			hasOtherModel = true
		}
	}
	if len(matching) == 0 && !hasOtherModel {
		return instances
	}
	return matching
}

// aggregateModelMetric folds incoming into the value already parsed for modelName and returns it.
// Counters and histograms that repeat a model_name (differing only by a non-model label such as
// finished_reason on vllm:request_success_total) are summed; gauges keep the latest instance. The
// differentiating labels are reset to model_name only so EmitMetricToPrometheus does not report the
// merged total under a single arbitrary label value. It mutates and returns existing in place; the
// sole caller reassigns the map entry.
func aggregateModelMetric(existing, incoming MetricValue, modelName string, rawType RawMetricType) MetricValue {
	switch rawType {
	case Counter:
		existingVal, ok := existing.(*SimpleMetricValue)
		if !ok {
			return incoming
		}
		incomingVal, ok := incoming.(*SimpleMetricValue)
		if !ok {
			return incoming
		}
		existingVal.Value += incomingVal.Value
		existingVal.Labels = map[string]string{"model_name": modelName}
		return existingVal
	case Histogram:
		existingVal, ok := existing.(*HistogramMetricValue)
		if !ok {
			return incoming
		}
		incomingVal, ok := incoming.(*HistogramMetricValue)
		if !ok {
			return incoming
		}
		existingVal.Sum += incomingVal.Sum
		existingVal.Count += incomingVal.Count
		for bound, count := range incomingVal.Buckets {
			existingVal.Buckets[bound] += count
		}
		existingVal.Labels = map[string]string{"model_name": modelName}
		return existingVal
	case Gauge:
		// A gauge is a single value per model, so keep the latest instance.
		return incoming
	default:
		// Only raw Gauge/Counter/Histogram metrics reach this path.
		return incoming
	}
}

// parseMetricInstance converts a single Prometheus metric instance into a typed MetricValue
// according to the metric definition.
func (ef *EngineMetricsFetcher) parseMetricInstance(familyMetric *dto.Metric, metricFamily *dto.MetricFamily, metric Metric, rawMetricName string) (MetricValue, error) {
	if metric.MetricType.IsRawMetric() {
		switch metric.MetricType.Raw {
		case Gauge, Counter:
			simpleValue, err := GetCounterGaugeValue(familyMetric, metricFamily.GetType())
			if err != nil {
				return nil, fmt.Errorf("failed to parse counter/gauge metric %s: %v", rawMetricName, err)
			}
			return simpleValue, nil

		case Histogram:
			histValue, err := GetHistogramValue(familyMetric)
			if err != nil {
				return nil, fmt.Errorf("failed to parse histogram metric %s: %v", rawMetricName, err)
			}
			return histValue, nil

		default:
			return nil, fmt.Errorf("unsupported raw metric type: %v", metric.MetricType.Raw)
		}
	} else if metric.MetricType.Query == QueryLabel {
		label, err := GetLabelValueForKey(familyMetric, metric.LabelKey)
		if err != nil {
			return nil, fmt.Errorf("failed to extract label %s for metric %s: %v", metric.LabelKey, rawMetricName, err)
		}
		return &LabelValueMetricValue{Value: label}, nil
	}

	return nil, fmt.Errorf("unsupported metric type for raw parsing: %v", metric.MetricType)
}

// fetchAllMetricsFromURL performs a single HTTP request against an engine endpoint and parses
// all Prometheus metrics. Transport failures are counted in llm_engine_metrics_query_fail.
func (ef *EngineMetricsFetcher) fetchAllMetricsFromURL(ctx context.Context, url string) (map[string]*dto.MetricFamily, error) {
	return ef.fetchMetricsFromURL(ctx, url, LLMEngineMetricsQueryFail, nil)
}

// fetchMetricsFromURL performs a single HTTP request and parses the Prometheus metrics in the
// response: the given families, or all of them when families is nil. If failureMetric is
// non-empty, transport failures increment that counter; callers scraping non-engine sources
// pass an empty name so their failures are not attributed to engines.
func (ef *EngineMetricsFetcher) fetchMetricsFromURL(ctx context.Context, url, failureMetric string, families map[string]struct{}) (map[string]*dto.MetricFamily, error) {
	return ef.fetchMetricsFromURLWithCache(ctx, url, failureMetric, families, nil)
}

// fetchMetricsFromURLWithCache is fetchMetricsFromURL with the endpoint's last parsed scrape,
// which is used when families is not nil.
func (ef *EngineMetricsFetcher) fetchMetricsFromURLWithCache(ctx context.Context, url, failureMetric string, families map[string]struct{}, cache *ScrapeCache) (map[string]*dto.MetricFamily, error) {
	// Use our configured HTTP client with the existing parsing logic
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for %s: %v", url, err)
	}

	resp, err := ef.client.Do(req)
	if err != nil {
		if failureMetric != "" {
			EmitMetricToPrometheus(nil, nil, failureMetric, &SimpleMetricValue{Value: 1.0}, nil)
		}
		return nil, fmt.Errorf("failed to fetch metrics from %s: %v", url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			klog.ErrorS(err, "failed to close response body")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		// The engine answered, just not with 200; mark it so a deadline-bounded caller does not
		// treat a responding pod as unreachable.
		return nil, fmt.Errorf("bad status code while fetching metrics from %s: %d: %w", url, resp.StatusCode, ErrEngineResponseReceived)
	}

	// Parse using existing Prometheus parser logic
	var parsed map[string]*dto.MetricFamily
	if families == nil {
		parsed, err = ParseMetricsFromReader(resp.Body)
	} else {
		parsed, err = parseFamilies(resp.Body, families, cache)
	}
	if err != nil {
		// A body was received but could not be parsed. Treat it as a response from the engine
		// (a malformed body is the engine's own answer) UNLESS our own context deadline cut the
		// body mid-stream: then the sample was genuinely dropped by the deadline, so leave it
		// untagged and let the caller count it as a timed-out drop.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("failed to parse metrics from %s: %w", url, err)
		}
		return nil, fmt.Errorf("failed to parse metrics from %s (%v): %w", url, err, ErrEngineResponseReceived)
	}
	mergeEngineSeries(parsed)
	mergeSGLangDPSeries(parsed)
	return parsed, nil
}
