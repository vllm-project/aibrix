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
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	testMetricName  = "test_metric"
	testMetricHelp  = "Test metric for unit tests"
	testLabelName   = "test_label"
	testLabelValue  = "test_value"
	testLabelName2  = "test_label2"
	testLabelValue2 = "test_value2"
)

func TestSetGaugeMetric(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()

	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: testMetricName, Help: testMetricHelp},
		[]string{testLabelName},
	)
	registry.MustRegister(gauge)

	originalFn := SetGaugeMetricFnForTest
	defer func() { SetGaugeMetricFnForTest = originalFn }()

	SetGaugeMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		if name == testMetricName {
			gauge.WithLabelValues(labelValues...).Set(value)
		}
	}

	testValue := 42.0
	SetGaugeMetric(testMetricName, testMetricHelp, testValue, []string{testLabelName}, testLabelValue)

	value := testutil.ToFloat64(gauge.WithLabelValues(testLabelValue))
	assert.Equal(t, testValue, value, "Metric value should match what was set")
}

func TestSetupMetricsForTest(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()

	testGauge, cleanup := SetupMetricsForTest(testMetricName, []string{testLabelName})
	defer cleanup()

	testValue := 42.0
	SetGaugeMetric(testMetricName, testMetricHelp, testValue, []string{testLabelName}, testLabelValue)

	value := testutil.ToFloat64(testGauge.WithLabelValues(testLabelValue))
	assert.Equal(t, testValue, value, "Metric value should match what was set")

	cleanup()
	SetGaugeMetric(testMetricName, testMetricHelp, 99.0, []string{testLabelName}, testLabelValue)

	value = testutil.ToFloat64(testGauge.WithLabelValues(testLabelValue))
	assert.Equal(t, testValue, value, "Metric value should not change after cleanup")
}

func TestDeleteGaugeMetric(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	const name = "test_delete_gauge_metric"

	// Deleting before the gauge exists is a no-op.
	DeleteGaugeMetric(name, []string{testLabelName, testLabelName2}, testLabelValue, testLabelValue2)

	defaultSetGaugeMetric(name, testMetricHelp, 1, []string{testLabelName, testLabelName2}, "a", "b")
	defaultSetGaugeMetric(name, testMetricHelp, 2, []string{testLabelName, testLabelName2}, "c", "d")
	customGaugesMu.RLock()
	gauge := customGauges[name]
	customGaugesMu.RUnlock()
	assert.Equal(t, 2, testutil.CollectAndCount(gauge))

	// Label order need not match the registration order.
	DeleteGaugeMetric(name, []string{testLabelName2, testLabelName}, "b", "a")
	assert.Equal(t, 1, testutil.CollectAndCount(gauge))
	assert.Equal(t, 2.0, testutil.ToFloat64(gauge.WithLabelValues("c", "d")))

	// Mismatched or unknown labels do nothing.
	DeleteGaugeMetric(name, []string{testLabelName}, "c", "d")
	DeleteGaugeMetric(name, []string{testLabelName, testLabelName2}, "x", "y")
	assert.Equal(t, 1, testutil.CollectAndCount(gauge))

	DeleteGaugeMetric(name, []string{testLabelName, testLabelName2}, "c", "d")
	assert.Equal(t, 0, testutil.CollectAndCount(gauge))
}

func TestMetricRegistrationOnlyOnce(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	customGauges = make(map[string]*prometheus.GaugeVec)

	for i := 0; i < 5; i++ {
		SetGaugeMetric(testMetricName, testMetricHelp, float64(i), []string{testLabelName}, testLabelValue)
	}

	customGaugesMu.RLock()
	count := len(customGauges)
	customGaugesMu.RUnlock()

	assert.Equal(t, 1, count, "Should only register the metric once")
}

func TestConcurrentMetricUpdates(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	customGauges = make(map[string]*prometheus.GaugeVec)

	numGoroutines := 10
	numUpdatesPerGoroutine := 100

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			defer wg.Done()
			for j := 0; j < numUpdatesPerGoroutine; j++ {
				labelValue := testLabelValue + "_" + string(rune('A'+id))
				SetGaugeMetric(testMetricName, testMetricHelp, float64(j), []string{testLabelName}, labelValue)
			}
		}(i)
	}

	wg.Wait()

	customGaugesMu.RLock()
	count := len(customGauges)
	gauge := customGauges[testMetricName]
	customGaugesMu.RUnlock()

	assert.Equal(t, 1, count, "Should only register the metric once even with concurrent updates")

	ch := make(chan *prometheus.Desc, 1)
	gauge.Describe(ch)
	desc := <-ch
	assert.Contains(t, desc.String(), testMetricName, "Metric description should contain the metric name")
}

func TestMultipleLabels(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	customGauges = make(map[string]*prometheus.GaugeVec)

	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: testMetricName, Help: testMetricHelp},
		[]string{testLabelName, testLabelName2},
	)
	registry.MustRegister(gauge)

	originalFn := SetGaugeMetricFnForTest
	defer func() { SetGaugeMetricFnForTest = originalFn }()

	SetGaugeMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		if name == testMetricName {
			gauge.WithLabelValues(labelValues...).Set(value)
		}
	}

	testValue := 42.0
	SetGaugeMetric(testMetricName, testMetricHelp, testValue,
		[]string{testLabelName, testLabelName2},
		testLabelValue, testLabelValue2)

	value := testutil.ToFloat64(gauge.WithLabelValues(testLabelValue, testLabelValue2))
	assert.Equal(t, testValue, value, "Metric value with multiple labels should match what was set")
}

func TestSetupCounterMetricsForTest(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	customCounters = make(map[string]*prometheus.CounterVec)

	testCounter, cleanup := SetupCounterMetricsForTest("test_counter", []string{"pod", "model"})
	defer cleanup()

	IncrementCounterMetric("test_counter", "Test counter metric", 5.0, []string{"pod", "model"}, "pod-1", "model-1")

	metricValue := testutil.ToFloat64(testCounter.WithLabelValues("pod-1", "model-1"))
	assert.Equal(t, 5.0, metricValue, "Counter metric value should match the incremented value")

	IncrementCounterMetric("test_counter", "Test counter metric", 3.0, []string{"pod", "model"}, "pod-1", "model-1")

	metricValue = testutil.ToFloat64(testCounter.WithLabelValues("pod-1", "model-1"))
	assert.Equal(t, 8.0, metricValue, "Counter metric value should accumulate")

	IncrementCounterMetric("test_counter", "Test counter metric", 10.0, []string{"pod", "model"}, "pod-2", "model-1")

	metricValue = testutil.ToFloat64(testCounter.WithLabelValues("pod-1", "model-1"))
	assert.Equal(t, 8.0, metricValue, "Original counter metric should be unchanged")

	metricValue = testutil.ToFloat64(testCounter.WithLabelValues("pod-2", "model-1"))
	assert.Equal(t, 10.0, metricValue, "Counter metric with different labels should have correct value")
}

func TestSetHistogramMetric(t *testing.T) {
	registry, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)

	hv := &HistogramMetricValue{
		Sum:   3,
		Count: 2,
		Buckets: map[string]float64{
			"0.100000": 1,
			"0.500000": 2,
		},
	}

	SetHistogramMetric("test_histogram", "test histogram", hv, []string{"pod"}, "pod-1")

	mfs, err := registry.Gather()
	assert.NoError(t, err)

	var found bool
	for _, mf := range mfs {
		if mf.GetName() != "test_histogram" {
			continue
		}
		found = true
		assert.NotNil(t, mf.GetMetric())
		assert.Len(t, mf.GetMetric(), 1)
		h := mf.GetMetric()[0].GetHistogram()
		assert.NotNil(t, h)
		assert.Equal(t, uint64(2), h.GetSampleCount())
		assert.InDelta(t, 3.0, h.GetSampleSum(), 1e-9)
	}
	assert.True(t, found)
}

func TestBuildMetricLabels_LoraVsBase(t *testing.T) {
	t.Setenv("POD_NAME", "gw-0")
	gatewayPodName = "gw-0"

	loraCtx := &types.RoutingContext{Model: "hip-adapter", BaseModel: "qwen3-8b"}
	names, values := buildMetricLabels(nil, loraCtx, nil)
	got := zipLabels(names, values)
	assert.Equal(t, "qwen3-8b", got["model"])
	assert.Equal(t, "hip-adapter", got["lora_adapter"])

	baseCtx := &types.RoutingContext{Model: "qwen3-8b"}
	names, values = buildMetricLabels(nil, baseCtx, nil)
	got = zipLabels(names, values)
	assert.Equal(t, "qwen3-8b", got["model"])
	assert.Equal(t, "", got["lora_adapter"])
}

func zipLabels(names, values []string) map[string]string {
	out := make(map[string]string, len(names))
	for i, n := range names {
		out[n] = values[i]
	}
	return out
}

// podQuantileSeries counts the series of the custom gauge name that belong to pod.
func podQuantileSeries(t *testing.T, name, pod string) int {
	customGaugesMu.RLock()
	gauge := customGauges[name]
	customGaugesMu.RUnlock()
	if gauge == nil {
		return 0
	}
	ch := make(chan prometheus.Metric)
	go func() {
		gauge.Collect(ch)
		close(ch)
	}()
	n := 0
	for m := range ch {
		var out dto.Metric
		assert.NoError(t, m.Write(&out))
		for _, l := range out.Label {
			if l.GetName() == "pod" && l.GetValue() == pod {
				n++
			}
		}
	}
	return n
}

func TestEmitHistogramWithoutObservationsExportsNoQuantiles(t *testing.T) {
	_, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)
	ctx := &types.RoutingContext{}
	quantiles := []string{"_p50", "_p90", "_p99"}
	empty := func() *HistogramMetricValue {
		return &HistogramMetricValue{Buckets: map[string]float64{"0.300000": 0, "0.800000": 0, "+Inf": 0}}
	}

	// A pod that has not served a request yet.
	fresh := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "quantile-fresh-pod", Namespace: "ns1"}}
	EmitMetricToPrometheus(ctx, fresh, TimeToFirstTokenSeconds, empty(), nil)
	for _, q := range quantiles {
		assert.Equal(t, 0, podQuantileSeries(t, TimeToFirstTokenSeconds+q, fresh.Name), q)
	}

	// A pod with observations, then the same pod after its engine restarted.
	served := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "quantile-served-pod", Namespace: "ns1"}}
	withData := &HistogramMetricValue{Sum: 1.2, Count: 2, Buckets: map[string]float64{"0.300000": 0, "0.800000": 2, "+Inf": 2}}
	EmitMetricToPrometheus(ctx, served, TimeToFirstTokenSeconds, withData, nil)
	for _, q := range quantiles {
		assert.Equal(t, 1, podQuantileSeries(t, TimeToFirstTokenSeconds+q, served.Name), q)
	}
	EmitMetricToPrometheus(ctx, served, TimeToFirstTokenSeconds, empty(), nil)
	for _, q := range quantiles {
		assert.Equal(t, 0, podQuantileSeries(t, TimeToFirstTokenSeconds+q, served.Name), q)
	}
}

func TestEngineHistogramsWithDifferentLabelsExportAndRetireIndependently(t *testing.T) {
	registry, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: "test"}}
	first := &types.RoutingContext{Model: "first"}
	second := &types.RoutingContext{Model: "second"}
	firstLabels := map[string]string{"model_name": "first", "engine": "0"}
	secondLabels := map[string]string{"model_name": "second"}
	value := &HistogramMetricValue{Count: 1, Sum: 0.1, Buckets: map[string]float64{"1": 1}}
	EmitMetricToPrometheus(first, pod, TimeToFirstTokenSeconds, value, firstLabels)
	EmitMetricToPrometheus(second, pod, TimeToFirstTokenSeconds, value, secondLabels)

	readModels := func() []string {
		families, err := registry.Gather()
		assert.NoError(t, err)
		var models []string
		for _, family := range families {
			if family.GetName() != TimeToFirstTokenSeconds {
				continue
			}
			for _, sample := range family.Metric {
				for _, label := range sample.Label {
					if label.GetName() == "model" {
						models = append(models, label.GetValue())
					}
				}
			}
		}
		return models
	}
	assert.ElementsMatch(t, []string{"first", "second"}, readModels())
	DeleteEngineMetricFromPrometheus(second, pod, TimeToFirstTokenSeconds, secondLabels)
	assert.Equal(t, []string{"first"}, readModels())
}

// A metric name without a definition entry must not vanish silently: the emit is
// counted on aibrix_metrics_emit_dropped_total with the dropped name as the
// metric label, while a registered name emits normally and never touches the
// drop counter (#3506).
func TestEmitMetricToPrometheus_DroppedEmitCounted(t *testing.T) {
	droppedName := "test_emit_without_definition"
	_, registered := Metrics[droppedName]
	assert.False(t, registered, "fixture metric must not have a definition entry")

	type counterCall struct {
		name        string
		value       float64
		labelNames  []string
		labelValues []string
	}
	var counterCalls []counterCall
	originalCounterFn := IncrementCounterMetricFnForTest
	defer func() { IncrementCounterMetricFnForTest = originalCounterFn }()
	IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		counterCalls = append(counterCalls, counterCall{name: name, value: value, labelNames: labelNames, labelValues: labelValues})
	}

	var gaugeCalls []string
	originalGaugeFn := SetGaugeMetricFnForTest
	defer func() { SetGaugeMetricFnForTest = originalGaugeFn }()
	SetGaugeMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		gaugeCalls = append(gaugeCalls, name)
	}

	// A registered name emits its gauge and never touches the drop counter.
	EmitMetricToPrometheus(nil, nil, NumRequestsRunning, &SimpleMetricValue{Value: 3}, nil)
	assert.Equal(t, []string{NumRequestsRunning}, gaugeCalls)
	assert.Empty(t, counterCalls)

	// A name without a definition entry is dropped, and the drop is counted.
	EmitMetricToPrometheus(nil, nil, droppedName, &SimpleMetricValue{Value: 3}, nil)
	assert.Len(t, counterCalls, 1)
	assert.Equal(t, MetricsEmitDroppedTotal, counterCalls[0].name)
	assert.Equal(t, 1.0, counterCalls[0].value)
	assert.Equal(t, []string{"metric"}, counterCalls[0].labelNames)
	assert.Equal(t, []string{droppedName}, counterCalls[0].labelValues)
	assert.Len(t, gaugeCalls, 1, "the dropped emit must not reach any metric path")
}

func TestEngineCounterSnapshots_AtomicUpdateAndConcurrentGather(t *testing.T) {
	registry, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "counter-pod", Namespace: "test"}}
	ctx := &types.RoutingContext{Model: "snapshot-model"}
	extra := map[string]string{"model_name": "snapshot-model"}

	emit := func(value float64) {
		EmitEngineMetricToPrometheus(ctx, pod, PromptTokenTotal, &SimpleMetricValue{Value: value}, extra)
	}
	emit(1000)
	emit(-1)
	emit(math.NaN())
	emit(math.Inf(1))

	readCounter := func() (float64, bool) {
		families, err := registry.Gather()
		assert.NoError(t, err)
		for _, family := range families {
			if family.GetName() != PromptTokenTotal {
				continue
			}
			assert.Equal(t, dto.MetricType_COUNTER, family.GetType())
			if len(family.Metric) == 1 {
				return family.Metric[0].GetCounter().GetValue(), true
			}
		}
		return 0, false
	}

	val, ok := readCounter()
	assert.True(t, ok)
	assert.Equal(t, 1000.0, val)

	// A scrape should see either the old value or the new one.
	done := make(chan struct{})
	for i := 0; i < 400; i++ {
		go func() {
			for j := 0; j < 10; j++ {
				emit(1250)
				emit(1000)
			}
			done <- struct{}{}
		}()

		got, found := readCounter()
		<-done
		assert.True(t, found, "counter series disappeared during concurrent update")
		assert.Contains(t, []float64{1000, 1250}, got)
	}

	emit(200)
	val, ok = readCounter()
	assert.True(t, ok)
	assert.Equal(t, 200.0, val)

	DeleteEngineMetricFromPrometheus(ctx, pod, PromptTokenTotal, extra)
	_, ok = readCounter()
	assert.False(t, ok)
}

func TestCounterSnapshotReuse(t *testing.T) {
	c := newCounterCollector(testMetricName, testMetricHelp, []string{"pod"})
	labels := []string{"worker"}
	c.Set(0, labels...)
	first := c.data["worker"]
	c.Set(0, labels...)
	assert.Same(t, first, c.data["worker"])
	labels[0] = "other"
	c.Set(1, "worker")
	assert.Equal(t, []string{"worker"}, first.labelValues)
	assert.Zero(t, first.value)
	assert.Equal(t, 1.0, c.data["worker"].value)
}

func TestDeleteEngineCounterReorderedLabels(t *testing.T) {
	_, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "test"}}
	ctx := &types.RoutingContext{Model: "model"}
	names, values := buildMetricLabels(pod, ctx, nil)
	slices.Reverse(names)
	slices.Reverse(values)
	SetCounterSnapshotMetric(PromptTokenTotal, testMetricHelp, 1, names, values...)
	DeleteEngineMetricFromPrometheus(ctx, pod, PromptTokenTotal, nil)
	assert.Empty(t, customCounterSnapshots[PromptTokenTotal].data)
}

// TestIncrementCounterMetric_LabelOrder checks that emits are matched to a counter's series by
// label name, not position: the first emit fixes the registered order.
func TestIncrementCounterMetric_LabelOrder(t *testing.T) {
	_, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)
	const name = "test_counter_label_order_total"
	IncrementCounterMetric(name, "help", 1, []string{"model", "pod"}, "m", "p")
	IncrementCounterMetric(name, "help", 2, []string{"model", "pod"}, "m", "p")
	IncrementCounterMetric(name, "help", 4, []string{"pod", "model"}, "p", "m")
	IncrementCounterMetric(name, "help", 8, []string{"model", "other"}, "m", "x")

	customCountersMu.RLock()
	counter := customCounters[name]
	customCountersMu.RUnlock()
	assert.Equal(t, 7.0, testutil.ToFloat64(counter.WithLabelValues("m", "p")), "a reordered emit adds to the same series")
	assert.Equal(t, 8.0, testutil.ToFloat64(counter.WithLabelValues("m", "")), "a missing label is empty and an unregistered one is dropped")
	assert.Equal(t, 2, testutil.CollectAndCount(counter))
}

// One operation covers one counter series per pod over the entire fleet.
func BenchmarkCounterSnapshots(b *testing.B) {
	names := []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset"}
	for _, n := range []int{100, 1000} {
		labels := make([][]string, n)
		for i := range labels {
			labels[i] = []string{"vllm", "", "", "model-a", "default", fmt.Sprintf("worker-%d", i), "", "", ""}
		}
		for _, pattern := range []string{"unchanged", "increasing"} {
			for _, op := range []string{"update", "collect"} {
				b.Run(fmt.Sprintf("%d/%s/%s", n, pattern, op), func(b *testing.B) {
					c := newCounterCollector("engine_tokens_total", "Tokens", names)
					ch := make(chan prometheus.Metric, n)
					update := func(value float64) {
						for _, values := range labels {
							c.Set(value, values...)
						}
					}
					update(1)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						value := 1.0
						if pattern == "increasing" {
							value = float64(i + 2)
						}
						if op == "update" {
							update(value)
							continue
						}
						b.StopTimer()
						update(value)
						b.StartTimer()
						c.Collect(ch)
						for j := 0; j < n; j++ {
							<-ch
						}
					}
				})
			}
		}
	}
}
