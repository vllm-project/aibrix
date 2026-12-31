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
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

var (
	customGauges             = make(map[string]*prometheus.GaugeVec)
	customGaugeLabelNames    = make(map[string][]string)
	customGaugesMu           sync.RWMutex
	customCounters           = make(map[string]*prometheus.CounterVec)
	customCounterLabelNames  = make(map[string][]string)
	customCountersMu         sync.RWMutex
	customCounterSnapshots   = make(map[string]*counterCollector)
	customCounterSnapshotsMu sync.RWMutex
	customHistograms         = make(map[string]*histogramCollector)
	customHistogramsMu       sync.RWMutex
	gatewayPodName           = os.Getenv("POD_NAME")

	// Function variables that can be overridden for testing
	SetGaugeMetricFnForTest         = defaultSetGaugeMetric
	IncGaugeMetricFnForTest         = defaultIncGaugeMetric
	DecGaugeMetricFnForTest         = defaultDecGaugeMetric
	IncrementCounterMetricFnForTest = defaultIncrementCounterMetric

	// podMetricsDurationBuckets reach past the default 5s fetch timeout, because a
	// refresh that queues more pods than there are workers can take several timeouts.
	podMetricsDurationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

	podMetricsFetchDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    PodMetricsFetchDurationSeconds,
		Help:    "Time the gateway cache takes to fetch and parse the metrics of one engine endpoint, including retries.",
		Buckets: podMetricsDurationBuckets,
	}, []string{"engine_type", "result"})
	podMetricsRefreshDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    PodMetricsRefreshDurationSeconds,
		Help:    "Time from the start of a pod metrics refresh until every fetch it queued has been processed. A refresh that queues no fetch is not observed.",
		Buckets: podMetricsDurationBuckets,
	})
)

const (
	PodMetricsEnqueueDroppedTotal = "aibrix_pod_metrics_enqueue_dropped_total"
	PodMetricsFetchFailuresTotal  = "aibrix_pod_metrics_fetch_failures_total"

	PodMetricsFetchDurationSeconds   = "aibrix_pod_metrics_fetch_duration_seconds"
	PodMetricsRefreshDurationSeconds = "aibrix_pod_metrics_refresh_duration_seconds"

	PodMetricsFetchResultSuccess = "success"
	PodMetricsFetchResultError   = "error"

	MetricsEmitDroppedTotal = "aibrix_metrics_emit_dropped_total"

	PodMetricsDropReasonQueueFull            = "queue_full"
	PodMetricsDropReasonBackoff              = "backoff"
	PodMetricsDropReasonAlreadyQueued        = "already_queued"
	PodMetricsFetchFailureReasonFetchError   = "fetch_error"
	podMetricsEnqueueDroppedTotalDescription = "Total number of pod metrics enqueue attempts dropped by the gateway cache."
	podMetricsFetchFailuresTotalDescription  = "Total number of pod metrics fetch failures observed by the gateway cache."
	metricsEmitDroppedTotalDescription       = "Total number of metric emits dropped by EmitMetricToPrometheus because the metric had no definition entry."
)

// GatewayPodName returns the gateway pod name used as the gateway_pod metric label.
func GatewayPodName() string {
	return gatewayPodName
}

func IncrementPodMetricsEnqueueDropped(reason string) {
	IncrementCounterMetric(
		PodMetricsEnqueueDroppedTotal,
		podMetricsEnqueueDroppedTotalDescription,
		1,
		[]string{"reason"},
		reason,
	)
}

func IncrementPodMetricsFetchFailure(engineType, reason string) {
	IncrementCounterMetric(
		PodMetricsFetchFailuresTotal,
		podMetricsFetchFailuresTotalDescription,
		1,
		[]string{"engine_type", "reason"},
		engineType,
		reason,
	)
}

// ObservePodMetricsFetchDuration records how long one engine endpoint took to scrape.
// err is the error the fetch returned, if any.
func ObservePodMetricsFetchDuration(engineType string, err error, duration time.Duration) {
	// Pod metadata can contain arbitrary engine names. Each label set retains
	// a histogram for the lifetime of the process.
	switch engineType {
	case EngineNameVLLM, EngineNameVLLMOmni, EngineNameSGLang, EngineNameSGLangOmni, EngineNameTRTLLM:
	default:
		engineType = "unknown"
	}
	result := PodMetricsFetchResultSuccess
	if err != nil {
		result = PodMetricsFetchResultError
	}
	podMetricsFetchDuration.WithLabelValues(engineType, result).Observe(duration.Seconds())
}

// ObservePodMetricsRefreshDuration records how long one refresh of all pods took.
func ObservePodMetricsRefreshDuration(duration time.Duration) {
	podMetricsRefreshDuration.Observe(duration.Seconds())
}

// IncrementMetricsEmitDropped counts an emit that EmitMetricToPrometheus dropped
// because the metric had no definition entry. The metric label names the dropped
// series, so a misregistered metric shows up here instead of vanishing silently
// (#3506). Emitted metrics never call this for themselves: the dropped-emit
// counter goes through IncrementCounterMetric directly, not through
// EmitMetricToPrometheus, so it cannot recurse.
func IncrementMetricsEmitDropped(metricName string) {
	IncrementCounterMetric(
		MetricsEmitDroppedTotal,
		metricsEmitDroppedTotalDescription,
		1,
		[]string{"metric"},
		metricName,
	)
}

func SetGaugeMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	SetGaugeMetricFnForTest(name, help, value, labelNames, labelValues...)
}

// IncGaugeMetric increments a gauge by 1. Prefer Inc/Dec over Set for concurrent
// in-flight counters to avoid stale snapshot races.
func IncGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	IncGaugeMetricFnForTest(name, help, labelNames, labelValues...)
}

// DecGaugeMetric decrements a gauge by 1.
func DecGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	DecGaugeMetricFnForTest(name, help, labelNames, labelValues...)
}

// DeleteGaugeMetric removes one label combination of a custom gauge so the
// series is no longer exported. No-op when the gauge or the series does not
// exist, or when labelNames and labelValues differ in length.
func DeleteGaugeMetric(name string, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	customGaugesMu.RLock()
	gauge, ok := customGauges[name]
	canonicalNames := customGaugeLabelNames[name]
	customGaugesMu.RUnlock()
	if !ok || gauge == nil {
		return
	}
	if len(canonicalNames) == 0 {
		_ = gauge.DeleteLabelValues(labelValues...)
		return
	}
	_ = gauge.DeleteLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...)
}

func DeleteGaugeMetricForPod(metricName string, routingCtx *types.RoutingContext, pod *v1.Pod, extras map[string]string) {
	customGaugesMu.RLock()
	gauge, ok := customGauges[metricName]
	canonicalNames := customGaugeLabelNames[metricName]
	customGaugesMu.RUnlock()
	if !ok || gauge == nil {
		return
	}

	labelNames, labelValues := buildMetricLabels(pod, routingCtx, extras)
	if len(canonicalNames) == 0 {
		_ = gauge.DeleteLabelValues(labelValues...)
		return
	}
	_ = gauge.DeleteLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...)
}

func getOrCreateGaugeVec(name string, help string, labelNames []string) (*prometheus.GaugeVec, []string) {
	customGaugesMu.RLock()
	gauge, ok := customGauges[name]
	canonicalNames := customGaugeLabelNames[name]
	customGaugesMu.RUnlock()

	if ok {
		return gauge, canonicalNames
	}

	customGaugesMu.Lock()
	defer customGaugesMu.Unlock()
	gauge, ok = customGauges[name]
	canonicalNames = customGaugeLabelNames[name]
	if !ok {
		namesCopy := append([]string(nil), labelNames...)
		gauge = promauto.NewGaugeVec(
			prometheus.GaugeOpts{Name: name, Help: help},
			namesCopy,
		)
		customGauges[name] = gauge
		customGaugeLabelNames[name] = namesCopy
		canonicalNames = namesCopy
	}
	return gauge, canonicalNames
}

// orderedGaugeLabelValues returns labelValues in the order of canonicalNames.
// Equal names leave nothing to reorder: the result is then labelValues itself,
// not a copy.
func orderedGaugeLabelValues(canonicalNames []string, labelNames []string, labelValues []string) []string {
	if slices.Equal(canonicalNames, labelNames) {
		return labelValues
	}
	labelValueMap := make(map[string]string, len(labelNames))
	for i, ln := range labelNames {
		labelValueMap[ln] = labelValues[i]
	}
	orderedValues := make([]string, len(canonicalNames))
	for i, ln := range canonicalNames {
		orderedValues[i] = labelValueMap[ln]
	}
	return orderedValues
}

func defaultSetGaugeMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Set(value)
}

func defaultIncGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Inc()
}

func defaultDecGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Dec()
}

func IncrementCounterMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	IncrementCounterMetricFnForTest(name, help, value, labelNames, labelValues...)
}

func emitGaugeMetric(routingCtx *types.RoutingContext, pod *v1.Pod, name string, value float64, extras map[string]string) {
	labelNames, labelValues := buildMetricLabels(pod, routingCtx, extras)
	SetGaugeMetric(name, GetMetricHelp(name), value, labelNames, labelValues...)
}

func emitCounterMetric(routingCtx *types.RoutingContext, pod *v1.Pod, name string, value float64, extras map[string]string) {
	labelNames, labelValues := buildMetricLabels(pod, routingCtx, extras)
	IncrementCounterMetricFnForTest(name, GetMetricHelp(name), value, labelNames, labelValues...)
}

func defaultIncrementCounterMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}

	customCountersMu.RLock()
	counter, ok := customCounters[name]
	canonicalNames := customCounterLabelNames[name]
	customCountersMu.RUnlock()

	if !ok {
		customCountersMu.Lock()
		counter, ok = customCounters[name]
		canonicalNames = customCounterLabelNames[name]
		if !ok {
			namesCopy := append([]string(nil), labelNames...)
			counter = promauto.NewCounterVec(
				prometheus.CounterOpts{Name: name, Help: help},
				namesCopy,
			)
			customCounters[name] = counter
			customCounterLabelNames[name] = namesCopy
			canonicalNames = namesCopy
		}
		customCountersMu.Unlock()
	}

	counter.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Add(value)
}

// SetCounterSnapshotMetric atomically publishes a cumulative counter snapshot
// without deleting and re-creating the Prometheus series.
func SetCounterSnapshotMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return
	}

	customCounterSnapshotsMu.RLock()
	collector, ok := customCounterSnapshots[name]
	customCounterSnapshotsMu.RUnlock()

	if !ok {
		customCounterSnapshotsMu.Lock()
		collector, ok = customCounterSnapshots[name]
		if !ok {
			namesCopy := append([]string(nil), labelNames...)
			collector = newCounterCollector(name, help, namesCopy)
			prometheus.MustRegister(collector)
			customCounterSnapshots[name] = collector
		}
		customCounterSnapshotsMu.Unlock()
	}

	if !slices.Equal(collector.labelNames, labelNames) {
		labelValues = orderedGaugeLabelValues(collector.labelNames, labelNames, labelValues)
	}
	collector.Set(value, labelValues...)
}

type counterSnapshot struct {
	labelValues []string
	value       float64
}

type counterCollector struct {
	desc       *prometheus.Desc
	labelNames []string
	mu         sync.RWMutex
	data       map[string]*counterSnapshot
}

func newCounterCollector(name string, help string, labelNames []string) *counterCollector {
	return &counterCollector{
		desc:       prometheus.NewDesc(name, help, labelNames, nil),
		labelNames: labelNames,
		data:       make(map[string]*counterSnapshot),
	}
}

func (c *counterCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *counterCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	snapshots := make([]*counterSnapshot, 0, len(c.data))
	for _, snapshot := range c.data {
		snapshots = append(snapshots, snapshot)
	}
	c.mu.RUnlock()

	for _, snapshot := range snapshots {
		ch <- prometheus.MustNewConstMetric(
			c.desc,
			prometheus.CounterValue,
			snapshot.value,
			snapshot.labelValues...,
		)
	}
}

func (c *counterCollector) Set(value float64, labelValues ...string) {
	key := strings.Join(labelValues, "\xff")

	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.data[key]; old != nil && old.value == value {
		return
	}
	c.data[key] = &counterSnapshot{
		labelValues: append([]string(nil), labelValues...),
		value:       value,
	}
}

func (c *counterCollector) Delete(labelValues ...string) {
	if len(labelValues) != len(c.labelNames) {
		return
	}
	key := strings.Join(labelValues, "\xff")

	c.mu.Lock()
	delete(c.data, key)
	c.mu.Unlock()
}

func SetHistogramMetric(name string, help string, value *HistogramMetricValue, labelNames []string, labelValues ...string) {
	if value == nil {
		return
	}

	customHistogramsMu.RLock()
	collector, ok := customHistograms[name]
	customHistogramsMu.RUnlock()

	if !ok {
		customHistogramsMu.Lock()
		collector, ok = customHistograms[name]
		if !ok {
			collector = newHistogramCollector(name, help, labelNames)
			prometheus.MustRegister(collector)
			customHistograms[name] = collector
		}
		customHistogramsMu.Unlock()
	}

	// Different engines can expose the same histogram family with different
	// extra labels. Reuse the label schema registered for the family.
	if !slices.Equal(collector.labelNames, labelNames) {
		labelValues = orderedGaugeLabelValues(collector.labelNames, labelNames, labelValues)
	}
	collector.Set(value, labelValues...)
}

type histogramSnapshot struct {
	labelValues []string
	count       uint64
	sum         float64
	buckets     map[float64]uint64
}

type histogramCollector struct {
	desc       *prometheus.Desc
	labelNames []string
	mu         sync.RWMutex
	data       map[string]*histogramSnapshot
}

func newHistogramCollector(name string, help string, labelNames []string) *histogramCollector {
	return &histogramCollector{
		desc:       prometheus.NewDesc(name, help, labelNames, nil),
		labelNames: labelNames,
		data:       make(map[string]*histogramSnapshot),
	}
}

func (c *histogramCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *histogramCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	snapshots := make([]*histogramSnapshot, 0, len(c.data))
	for _, snapshot := range c.data {
		snapshots = append(snapshots, snapshot)
	}
	c.mu.RUnlock()

	for _, snapshot := range snapshots {
		ch <- prometheus.MustNewConstHistogram(
			c.desc,
			snapshot.count,
			snapshot.sum,
			snapshot.buckets,
			snapshot.labelValues...,
		)
	}
}

func (c *histogramCollector) Set(value *HistogramMetricValue, labelValues ...string) {
	if value == nil || len(labelValues) != len(c.labelNames) {
		return
	}

	buckets := make(map[float64]uint64, len(value.Buckets))
	for bound, cumulativeCount := range value.Buckets {
		bound = strings.TrimSpace(bound)
		upper, err := strconv.ParseFloat(bound, 64)
		if err != nil {
			continue
		}
		if cumulativeCount < 0 {
			continue
		}
		buckets[upper] = uint64(cumulativeCount)
	}

	snapshot := &histogramSnapshot{
		labelValues: append([]string(nil), labelValues...),
		count:       uint64(value.Count),
		sum:         value.Sum,
		buckets:     buckets,
	}

	key := strings.Join(labelValues, "\xff")

	c.mu.Lock()
	c.data[key] = snapshot
	c.mu.Unlock()
}

func GetMetricHelp(metricName string) string {
	metric, ok := Metrics[metricName]
	if !ok {
		return ""
	}
	return metric.Description
}

func GetGaugeValueForTest(name string, labelValues ...string) float64 {
	customGaugesMu.RLock()
	defer customGaugesMu.RUnlock()
	// Tests should use their own registry
	return 0
}

func SetupMetricsForTest(metricName string, labelNames []string) (*prometheus.GaugeVec, func()) {
	testRegistry := prometheus.NewRegistry()
	testGauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: metricName},
		labelNames,
	)
	testRegistry.MustRegister(testGauge)

	originalFn := SetGaugeMetricFnForTest
	SetGaugeMetricFnForTest = func(name string, help string, value float64, gotNames []string, gotValues ...string) {
		if name == metricName {
			testGauge.WithLabelValues(projectLabelValues(labelNames, gotNames, gotValues)...).Set(value)
		}
	}

	return testGauge, func() { SetGaugeMetricFnForTest = originalFn }
}

func SetupCounterMetricsForTest(metricName string, labelNames []string) (*prometheus.CounterVec, func()) {
	testRegistry := prometheus.NewRegistry()
	testCounter := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: metricName},
		labelNames,
	)
	testRegistry.MustRegister(testCounter)

	originalFn := IncrementCounterMetricFnForTest
	IncrementCounterMetricFnForTest = func(name string, help string, value float64, gotNames []string, gotValues ...string) {
		if name == metricName {
			testCounter.WithLabelValues(projectLabelValues(labelNames, gotNames, gotValues)...).Add(value)
		}
	}

	return testCounter, func() { IncrementCounterMetricFnForTest = originalFn }
}

// projectLabelValues maps emitted label values onto the subset of names a test
// CounterVec/GaugeVec was registered with, so tests can ignore extra default
// labels (lora_adapter, ...).
func projectLabelValues(wantNames, gotNames, gotValues []string) []string {
	m := make(map[string]string, len(gotNames))
	for i, n := range gotNames {
		if i < len(gotValues) {
			m[n] = gotValues[i]
		}
	}
	out := make([]string, len(wantNames))
	for i, n := range wantNames {
		out[i] = m[n]
	}
	return out
}

func EmitMetricToPrometheus(routingCtx *types.RoutingContext, pod *v1.Pod, metricName string, metricValue MetricValue, extra map[string]string) {
	metricDef, exists := Metrics[metricName]
	if !exists {
		// Count and log the drop instead of returning silently: an emit for a
		// name without a definition entry otherwise vanishes, and the next
		// missing gateway gauge is found by an operator rather than by CI
		// (#3498, #3501, #3506).
		IncrementMetricsEmitDropped(metricName)
		klog.V(4).InfoS("dropping metric emit: metric has no definition entry", "metric", metricName)
		return
	}

	switch metricDef.MetricType.Raw {
	case Gauge:
		emitGaugeMetric(routingCtx, pod, metricName, metricValue.GetSimpleValue(), extra)
	case Counter:
		emitCounterMetric(routingCtx, pod, metricName, metricValue.GetSimpleValue(), extra)
	default:
		// Without a histogram value nothing is exported, as for a metric that is
		// read as a label's value, so no labels are built.
		if hv := metricValue.GetHistogramValue(); hv != nil {
			labelNames, labelValues := buildMetricLabels(pod, routingCtx, extra)
			SetHistogramMetric(metricName, GetMetricHelp(metricName), hv, labelNames, labelValues...)
			// Parse the bounds once for all three percentiles rather than once per
			// GetPercentile call (#3818). A bound that does not parse fails every
			// percentile, as it fails GetPercentile.
			buckets, parseErr := parseHistogramBuckets(hv.Buckets)
			for _, q := range []struct {
				suffix     string
				percentile float64
			}{{"_p50", 50}, {"_p90", 90}, {"_p99", 99}} {
				var value float64
				err := parseErr
				if err == nil {
					value, err = histogramPercentile(buckets, hv.Count, q.percentile)
				}
				if err != nil {
					// The percentile cannot be computed, for example with no observations
					// yet or none since the engine restarted: drop the series instead of
					// exporting a value that was never observed.
					DeleteGaugeMetric(metricName+q.suffix, labelNames, labelValues...)
					continue
				}
				SetGaugeMetric(metricName+q.suffix, GetMetricHelp(metricName), value, labelNames, labelValues...)
			}
		}
	}
}

// EmitEngineMetricToPrometheus exports engine metrics.
// Engine counters report cumulative totals, so each scrape replaces the previous value.
func EmitEngineMetricToPrometheus(routingCtx *types.RoutingContext, pod *v1.Pod, metricName string, metricValue MetricValue, extra map[string]string) {
	if def, ok := Metrics[metricName]; ok && def.MetricType.Raw == Counter {
		if metricValue == nil {
			return
		}
		labelNames, labelValues := buildMetricLabels(pod, routingCtx, extra)
		SetCounterSnapshotMetric(metricName, GetMetricHelp(metricName), metricValue.GetSimpleValue(), labelNames, labelValues...)
		return
	}
	EmitMetricToPrometheus(routingCtx, pod, metricName, metricValue, extra)
}

// DeleteEngineMetricFromPrometheus removes one retired engine series and any
// percentile gauges emitted alongside it.
func DeleteEngineMetricFromPrometheus(ctx *types.RoutingContext, pod *v1.Pod, name string, extra map[string]string) {
	def, ok := Metrics[name]
	if !ok {
		return
	}
	labelNames, labelValues := buildMetricLabels(pod, ctx, extra)
	switch def.MetricType.Raw {
	case Gauge:
		DeleteGaugeMetric(name, labelNames, labelValues...)
	case Counter:
		customCounterSnapshotsMu.RLock()
		collector := customCounterSnapshots[name]
		customCounterSnapshotsMu.RUnlock()
		if collector != nil {
			values := labelValues
			if !slices.Equal(collector.labelNames, labelNames) {
				values = orderedGaugeLabelValues(collector.labelNames, labelNames, labelValues)
			}
			collector.Delete(values...)
		}
		customCountersMu.RLock()
		counter := customCounters[name]
		canonicalNames := customCounterLabelNames[name]
		customCountersMu.RUnlock()
		if counter != nil {
			counter.DeleteLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...)
		}
	case Histogram:
		customHistogramsMu.RLock()
		collector := customHistograms[name]
		customHistogramsMu.RUnlock()
		if collector != nil {
			values := orderedGaugeLabelValues(collector.labelNames, labelNames, labelValues)
			collector.mu.Lock()
			delete(collector.data, strings.Join(values, "\xff"))
			collector.mu.Unlock()
		}
		for _, suffix := range []string{"_p50", "_p90", "_p99"} {
			DeleteGaugeMetric(name+suffix, labelNames, labelValues...)
		}
	}
}

func buildMetricLabels(pod *v1.Pod, routingCtx *types.RoutingContext, extras map[string]string) ([]string, []string) {
	labelNames, labelValues := defaultMetricLabels(pod, routingCtx, len(extras))

	if len(extras) > 0 {
		keys := make([]string, 0, len(extras))
		for k := range extras {
			if k == "" {
				continue
			}
			// labelNames holds only the default labels here.
			if slices.Contains(labelNames, k) {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			labelNames = append(labelNames, k)
			labelValues = append(labelValues, extras[k])
		}
	}
	return labelNames, labelValues
}

// DefaultMetricLabels returns the shared gateway metric labels. A nil pod
// omits pod-specific labels. The returned map belongs to the caller.
func DefaultMetricLabels(pod *v1.Pod, routingCtx *types.RoutingContext) map[string]string {
	labelNames, labelValues := defaultMetricLabels(pod, routingCtx, 0)
	labels := make(map[string]string, len(labelNames))
	for i, name := range labelNames {
		labels[name] = labelValues[i]
	}
	return labels
}

// The names of the default metric labels with and without a pod, sorted.
// defaultMetricLabels gives their values in the same order.
var (
	podMetricLabelNames     = []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset"}
	podlessMetricLabelNames = []string{"gateway_pod", "lora_adapter", "model"}
)

// defaultMetricLabels returns the names and values of the default metric
// labels, sorted by name, in new slices with room for extra more labels. A nil
// pod omits pod-specific labels.
func defaultMetricLabels(pod *v1.Pod, routingCtx *types.RoutingContext, extra int) ([]string, []string) {
	model, loraAdapter := metricModelLabels(routingCtx)
	names := podlessMetricLabelNames
	if pod != nil {
		names = podMetricLabelNames
	}
	labelNames := append(make([]string, 0, len(names)+extra), names...)
	labelValues := make([]string, 0, len(names)+extra)
	if pod == nil {
		return labelNames, append(labelValues, gatewayPodName, loraAdapter, model)
	}
	return labelNames, append(labelValues,
		GetEngineType(*pod),
		gatewayPodName,
		loraAdapter,
		model,
		pod.Namespace,
		pod.Name,
		resolvePodRole(pod),
		utils.GetPodEnv(pod, "ROLE_REPLICA_INDEX", ""),
		utils.GetPodEnv(pod, "ROLESET_NAME", ""),
	)
}

// metricModelLabels returns (model, lora_adapter) for gateway request metrics.
// model is always the served base-model name so existing $model dashboard
// filters keep working. For a LoRA request, lora_adapter is the adapter name;
// for a base-model request it is empty.
func metricModelLabels(routingCtx *types.RoutingContext) (model, loraAdapter string) {
	if routingCtx == nil {
		return "", ""
	}
	return routingCtx.MetricModel(), routingCtx.MetricLoraAdapter()
}

func resolvePodRole(pod *v1.Pod) string {
	if role, ok := pod.Labels["role-name"]; ok && role != "" {
		return role
	}
	return utils.GetPodEnv(pod, "ROLE_NAME", "")
}
