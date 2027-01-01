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
	"bytes"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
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

// setGatewayPodName sets the value of the gateway_pod label for one test.
func setGatewayPodName(t *testing.T, name string) {
	original := gatewayPodName
	gatewayPodName = name
	t.Cleanup(func() { gatewayPodName = original })
}

// labelTestPod returns a pod with one container for each list of variables.
func labelTestPod(labels map[string]string, envs ...[]v1.EnvVar) *v1.Pod {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Labels: labels}}
	for _, env := range envs {
		pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Env: env})
	}
	return pod
}

// gatheredSeries returns the series of registry in the text format.
func gatheredSeries(t *testing.T, registry *prometheus.Registry) []string {
	families, err := registry.Gather()
	assert.NoError(t, err)
	var text bytes.Buffer
	for _, family := range families {
		_, err := expfmt.MetricFamilyToText(&text, family)
		assert.NoError(t, err)
	}
	var series []string
	for _, line := range strings.Split(text.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			series = append(series, line)
		}
	}
	return series
}

func TestBuildMetricLabels(t *testing.T) {
	setGatewayPodName(t, "gw-0")
	podNames := []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset"}
	model := &types.RoutingContext{Model: "m"}

	for _, tc := range []struct {
		name       string
		pod        *v1.Pod
		ctx        *types.RoutingContext
		extras     map[string]string
		wantNames  []string
		wantValues []string
	}{
		{
			name:       "no pod",
			wantNames:  []string{"gateway_pod", "lora_adapter", "model"},
			wantValues: []string{"gw-0", "", ""},
		},
		{
			name:       "no pod, extras named like pod labels are kept",
			ctx:        model,
			extras:     map[string]string{"pod": "extra-pod", "namespace": "extra-ns", "roleset": "extra-rs", "model": "other"},
			wantNames:  []string{"gateway_pod", "lora_adapter", "model", "namespace", "pod", "roleset"},
			wantValues: []string{"gw-0", "", "m", "extra-ns", "extra-pod", "extra-rs"},
		},
		{
			name:       "pod without labels or environment",
			pod:        labelTestPod(nil),
			wantNames:  podNames,
			wantValues: []string{"vllm", "gw-0", "", "", "ns", "p", "", "", ""},
		},
		{
			name: "role label wins over the environment",
			pod: labelTestPod(map[string]string{constants.ModelLabelEngine: "sglang", "role-name": "decode"},
				[]v1.EnvVar{{Name: "ROLE_NAME", Value: "prefill"}, {Name: "ROLESET_NAME", Value: "rs"}, {Name: "ROLE_REPLICA_INDEX", Value: "1"}}),
			wantNames:  podNames,
			wantValues: []string{"sglang", "gw-0", "", "", "ns", "p", "decode", "1", "rs"},
		},
		{
			name:       "empty role label falls back to the environment",
			pod:        labelTestPod(map[string]string{"role-name": ""}, []v1.EnvVar{{Name: "ROLE_NAME", Value: "prefill"}}),
			wantNames:  podNames,
			wantValues: []string{"vllm", "gw-0", "", "", "ns", "p", "prefill", "", ""},
		},
		{
			name: "first container with a variable decides",
			pod: labelTestPod(nil,
				[]v1.EnvVar{{Name: "ROLESET_NAME", Value: "rs"}},
				[]v1.EnvVar{{Name: "ROLE_NAME", Value: "decode"}, {Name: "ROLE_REPLICA_INDEX", Value: "2"}, {Name: "ROLESET_NAME", Value: "later"}},
				[]v1.EnvVar{{Name: "ROLE_NAME", Value: "later"}, {Name: "ROLE_REPLICA_INDEX", Value: "9"}}),
			wantNames:  podNames,
			wantValues: []string{"vllm", "gw-0", "", "", "ns", "p", "decode", "2", "rs"},
		},
		{
			name:       "model",
			pod:        labelTestPod(nil),
			ctx:        model,
			wantNames:  podNames,
			wantValues: []string{"vllm", "gw-0", "", "m", "ns", "p", "", "", ""},
		},
		{
			name:       "model with a LoRA adapter",
			pod:        labelTestPod(nil),
			ctx:        &types.RoutingContext{Model: "adapter", BaseModel: "base"},
			wantNames:  podNames,
			wantValues: []string{"vllm", "gw-0", "adapter", "base", "ns", "p", "", "", ""},
		},
		{
			name:   "extras are sorted after the defaults",
			pod:    labelTestPod(nil),
			ctx:    model,
			extras: map[string]string{"zeta": "z", "alpha": "a", "model_name": "n", "engine": "0", "le": "x"},
			wantNames: []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset",
				"alpha", "engine", "le", "model_name", "zeta"},
			wantValues: []string{"vllm", "gw-0", "", "m", "ns", "p", "", "", "", "a", "0", "x", "n", "z"},
		},
		{
			name:       "extras with a default's name or an empty name are dropped",
			pod:        labelTestPod(nil),
			ctx:        model,
			extras:     map[string]string{"engine_type": "other", "namespace": "other", "pod": "other", "": "other", "model_name": "n"},
			wantNames:  []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset", "model_name"},
			wantValues: []string{"vllm", "gw-0", "", "m", "ns", "p", "", "", "", "n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extras := maps.Clone(tc.extras)
			names, values := buildMetricLabels(tc.pod, tc.ctx, extras)
			assert.Equal(t, tc.wantNames, names)
			assert.Equal(t, tc.wantValues, values)
			assert.Equal(t, tc.extras, extras, "extras written into")
		})
	}
}

// Every call returns new slices, or a new map: a histogram keeps the names of
// its first call, so no two calls may share a result.
func TestMetricLabelsBelongToTheCaller(t *testing.T) {
	setGatewayPodName(t, "gw-0")
	ctx := &types.RoutingContext{Model: "adapter", BaseModel: "base"}
	pod := labelTestPod(map[string]string{"role-name": "decode"},
		[]v1.EnvVar{{Name: "ROLESET_NAME", Value: "rs"}, {Name: "ROLE_REPLICA_INDEX", Value: "1"}})
	podLabels := map[string]string{"engine_type": "vllm", "gateway_pod": "gw-0", "lora_adapter": "adapter", "model": "base",
		"namespace": "ns", "pod": "p", "role": "decode", "role_replica_index": "1", "roleset": "rs"}

	for _, tc := range []struct {
		name        string
		pod         *v1.Pod
		extras      map[string]string
		wantNames   []string
		wantValues  []string
		wantDefault map[string]string
	}{
		{
			name:        "no pod",
			wantNames:   []string{"gateway_pod", "lora_adapter", "model"},
			wantValues:  []string{"gw-0", "adapter", "base"},
			wantDefault: map[string]string{"gateway_pod": "gw-0", "lora_adapter": "adapter", "model": "base"},
		},
		{
			name:        "pod",
			pod:         pod,
			wantNames:   []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset"},
			wantValues:  []string{"vllm", "gw-0", "adapter", "base", "ns", "p", "decode", "1", "rs"},
			wantDefault: podLabels,
		},
		{
			name:        "pod and an extra",
			pod:         pod,
			extras:      map[string]string{"model_name": "n"},
			wantNames:   []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset", "model_name"},
			wantValues:  []string{"vllm", "gw-0", "adapter", "base", "ns", "p", "decode", "1", "rs", "n"},
			wantDefault: podLabels,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, values := buildMetricLabels(tc.pod, ctx, tc.extras)
			labels := DefaultMetricLabels(tc.pod, ctx)
			for i := range names {
				names[i], values[i] = "written", "written"
			}
			labels["model"], labels["written"] = "written", "written"

			names, values = buildMetricLabels(tc.pod, ctx, tc.extras)
			labels = DefaultMetricLabels(tc.pod, ctx)
			// Nor may a later call write into these results.
			for _, later := range []*v1.Pod{nil, pod} {
				buildMetricLabels(later, nil, map[string]string{"later": "later"})
				DefaultMetricLabels(later, nil)
			}
			assert.Equal(t, tc.wantNames, names)
			assert.Equal(t, tc.wantValues, values)
			assert.Equal(t, tc.wantDefault, labels)
		})
	}
}

func TestGaugeSeries(t *testing.T) {
	setGatewayPodName(t, "gw-0")
	set := func(value float64, names []string, values ...string) {
		defaultSetGaugeMetric("g", testMetricHelp, value, names, values...)
	}
	inc := func(names []string, values ...string) { defaultIncGaugeMetric("g", testMetricHelp, names, values...) }
	dec := func(names []string, values ...string) { defaultDecGaugeMetric("g", testMetricHelp, names, values...) }
	del := func(names []string, values ...string) { DeleteGaugeMetric("g", names, values...) }
	ctx := &types.RoutingContext{Model: "m"}
	delForPod := func(pod *v1.Pod, extras map[string]string) { DeleteGaugeMetricForPod("g", ctx, pod, extras) }

	abc, abcValues := []string{"a", "b", "c"}, []string{"1", "2", "3"}
	cab, cabValues := []string{"c", "a", "b"}, []string{"3", "1", "2"}
	pod, extras := labelTestPod(nil), map[string]string{"model_name": "n"}
	const podSeries = `g{engine_type="vllm",gateway_pod="gw-0",lora_adapter="",model="m",model_name="n",namespace="ns",pod="p",role="",role_replica_index="",roleset=""} 1`

	type step struct {
		do   func()
		want []string // the series after the step
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"registered order", []step{
			{func() { set(1, abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { inc(abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 2`}},
			{func() { dec(abc, "4", "5", "6") }, []string{`g{a="1",b="2",c="3"} 2`, `g{a="4",b="5",c="6"} -1`}},
			{func() { del(abc, "7", "8", "9") }, []string{`g{a="1",b="2",c="3"} 2`, `g{a="4",b="5",c="6"} -1`}},
			{func() { del(abc, "1", "2", "3") }, []string{`g{a="4",b="5",c="6"} -1`}},
		}},
		{"reordered names", []step{
			{func() { set(1, abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { set(5, []string{"c", "a", "b"}, "3", "1", "2") }, []string{`g{a="1",b="2",c="3"} 5`}},
			{func() { inc([]string{"b", "c", "a"}, "2", "3", "1") }, []string{`g{a="1",b="2",c="3"} 6`}},
			{func() { dec([]string{"c", "b", "a"}, "3", "2", "1") }, []string{`g{a="1",b="2",c="3"} 5`}},
			{func() { del([]string{"b", "a", "c"}, "2", "1", "3") }, nil},
		}},
		{"as many names but other ones", []step{
			{func() { set(1, abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { set(5, []string{"a", "b", "d"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 5`, `g{a="1",b="2",c="3"} 1`}},
			{func() { inc([]string{"a", "b", "d"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 6`, `g{a="1",b="2",c="3"} 1`}},
			{func() { dec([]string{"a", "b", "d"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 5`, `g{a="1",b="2",c="3"} 1`}},
			{func() { del([]string{"a", "b", "d"}, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 1`}},
		}},
		{"fewer names than registered", []step{
			{func() { set(1, abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { set(5, []string{"a", "b"}, "1", "2") }, []string{`g{a="1",b="2",c=""} 5`, `g{a="1",b="2",c="3"} 1`}},
			{func() { inc([]string{"a", "b"}, "1", "2") }, []string{`g{a="1",b="2",c=""} 6`, `g{a="1",b="2",c="3"} 1`}},
			{func() { dec([]string{"a", "b"}, "1", "2") }, []string{`g{a="1",b="2",c=""} 5`, `g{a="1",b="2",c="3"} 1`}},
			{func() { del([]string{"a", "b"}, "1", "2") }, []string{`g{a="1",b="2",c="3"} 1`}},
		}},
		{"more names than registered", []step{
			{func() { set(1, []string{"a", "b"}, "1", "2") }, []string{`g{a="1",b="2"} 1`}},
			{func() { set(5, abc, "1", "2", "3") }, []string{`g{a="1",b="2"} 5`}},
			{func() { inc(abc, "1", "2", "3") }, []string{`g{a="1",b="2"} 6`}},
			{func() { dec(abc, "1", "2", "3") }, []string{`g{a="1",b="2"} 5`}},
			{func() { del(abc, "1", "2", "3") }, nil},
		}},
		{"names and values of different lengths", []step{
			{func() { set(1, abc, "1", "2") }, nil},
			// Without the third value, the labels below are those of this series.
			{func() { set(1, abc, "1", "2", "") }, []string{`g{a="1",b="2",c=""} 1`}},
			{func() { set(5, []string{"a", "b"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 1`}},
			{func() { inc([]string{"a", "b"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 1`}},
			{func() { dec([]string{"a", "b"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 1`}},
			{func() { del([]string{"a", "b"}, "1", "2", "3") }, []string{`g{a="1",b="2",c=""} 1`}},
		}},
		{"registered without names", []step{
			{func() { set(1, nil) }, []string{`g 1`}},
			{func() { inc([]string{"a"}, "1") }, []string{`g 2`}},
			{func() { del([]string{"a"}, "1") }, []string{`g 2`}},
			{func() { delForPod(pod, extras) }, []string{`g 2`}},
			{func() { del(nil) }, nil},
		}},
		{"delete of a gauge that does not exist", []step{
			{func() { del(abc, "1", "2", "3") }, nil},
			{func() { delForPod(pod, extras) }, nil},
		}},
		{"delete for a pod, built order", []step{
			{func() {
				set(1, []string{"engine_type", "gateway_pod", "lora_adapter", "model", "namespace", "pod", "role", "role_replica_index", "roleset", "model_name"},
					"vllm", "gw-0", "", "m", "ns", "p", "", "", "", "n")
			}, []string{podSeries}},
			{func() { delForPod(pod, map[string]string{"model_name": "other"}) }, []string{podSeries}},
			{func() { delForPod(pod, extras) }, nil},
		}},
		{"delete for a pod, another order", []step{
			{func() {
				set(1, []string{"model_name", "pod", "namespace", "model", "lora_adapter", "gateway_pod", "engine_type", "role", "role_replica_index", "roleset"},
					"n", "p", "ns", "m", "", "gw-0", "vllm", "", "", "")
			}, []string{podSeries}},
			{func() { delForPod(pod, map[string]string{"model_name": "other"}) }, []string{podSeries}},
			{func() { delForPod(pod, extras) }, nil},
		}},
		{"delete without a pod", []step{
			{func() { set(1, []string{"gateway_pod", "lora_adapter", "model", "pod"}, "gw-0", "", "m", "x") },
				[]string{`g{gateway_pod="gw-0",lora_adapter="",model="m",pod="x"} 1`}},
			{func() { delForPod(nil, map[string]string{"pod": "y"}) },
				[]string{`g{gateway_pod="gw-0",lora_adapter="",model="m",pod="x"} 1`}},
			{func() { delForPod(nil, map[string]string{"pod": "x"}) }, nil},
		}},
		{"values written into after the call", []step{
			{func() {
				values := []string{"1", "2", "3"}
				set(1, abc, values...)
				values[0], values[1], values[2] = "written", "written", "written"
			}, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { inc(abc, "1", "2", "3") }, []string{`g{a="1",b="2",c="3"} 2`}},
		}},
		{"names and values are not written into", []step{
			{func() { set(1, abc, abcValues...) }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { inc(abc, abcValues...) }, []string{`g{a="1",b="2",c="3"} 2`}},
			{func() { dec(abc, abcValues...) }, []string{`g{a="1",b="2",c="3"} 1`}},
			{func() { del(abc, abcValues...) }, nil},
			{func() { set(5, cab, cabValues...) }, []string{`g{a="1",b="2",c="3"} 5`}},
			{func() { inc(cab, cabValues...) }, []string{`g{a="1",b="2",c="3"} 6`}},
			{func() { dec(cab, cabValues...) }, []string{`g{a="1",b="2",c="3"} 5`}},
			{func() { del(cab, cabValues...) }, nil},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry, restore := SwapDefaultRegistryForTest()
			t.Cleanup(restore)
			for i, s := range tc.steps {
				s.do()
				assert.Equal(t, s.want, gatheredSeries(t, registry), "after step %d", i+1)
				assert.Equal(t, [][]string{{"a", "b", "c"}, {"1", "2", "3"}, {"c", "a", "b"}, {"3", "1", "2"}},
					[][]string{abc, abcValues, cab, cabValues}, "written into by step %d", i+1)
			}
		})
	}
}

func TestEmitMetricToPrometheus_Labels(t *testing.T) {
	setGatewayPodName(t, "gw-0")
	registry, restore := SwapDefaultRegistryForTest()
	t.Cleanup(restore)
	ctx, pod := &types.RoutingContext{Model: "m"}, labelTestPod(nil)
	extras := map[string]string{"engine_type": "other", "model_name": "n"}

	const labels = `engine_type="vllm",gateway_pod="gw-0",lora_adapter="",model="m",model_name="n",namespace="ns",pod="p",role="",role_replica_index="",roleset=""`
	want := []string{
		`time_to_first_token_seconds_bucket{` + labels + `,le="1"} 50`,
		`time_to_first_token_seconds_bucket{` + labels + `,le="2"} 100`,
		`time_to_first_token_seconds_bucket{` + labels + `,le="+Inf"} 100`,
		`time_to_first_token_seconds_sum{` + labels + `} 120`,
		`time_to_first_token_seconds_count{` + labels + `} 100`,
		`time_to_first_token_seconds_p50{` + labels + `} 1`,
		`time_to_first_token_seconds_p90{` + labels + `} 1.8`,
		`time_to_first_token_seconds_p99{` + labels + `} 1.98`,
	}
	t.Run("histogram value", func(t *testing.T) {
		value := &HistogramMetricValue{Sum: 120, Count: 100, Buckets: map[string]float64{"1": 50, "2": 100, "+Inf": 100}}
		EmitMetricToPrometheus(ctx, pod, TimeToFirstTokenSeconds, value, extras)
		assert.Equal(t, want, gatheredSeries(t, registry))
	})
	t.Run("metric read as a label's value changes nothing", func(t *testing.T) {
		EmitMetricToPrometheus(ctx, pod, KVCacheBlockSize, &LabelValueMetricValue{Value: "16"}, extras)
		assert.Equal(t, want, gatheredSeries(t, registry))
	})
}

// Kept in package variables so that the compiler cannot drop the builds.
var benchmarkLabelNames, benchmarkLabelValues []string

// benchmarkEnv returns count environment variables, numbered from first. The
// name of variable k is "V", k in two digits, "_" and as many "X" as make it
// 5+(7k mod 20) characters long: every length from 5 to 24 occurs, among them
// 9, 12 and 18, the lengths of ROLE_NAME, ROLESET_NAME and ROLE_REPLICA_INDEX.
func benchmarkEnv(first, count int) []v1.EnvVar {
	env := make([]v1.EnvVar, 0, count)
	for k := first; k < first+count; k++ {
		name := fmt.Sprintf("V%02d_", k)
		name += strings.Repeat("X", 5+(7*k)%20-len(name))
		env = append(env, v1.EnvVar{Name: name, Value: "value"})
	}
	return env
}

// benchmarkPod returns the pod of BenchmarkPodMetricsScrape with containers
// that hold the given numbers of environment variables, each after the
// variables of roleEnv.
func benchmarkPod(labels map[string]string, roleEnv []v1.EnvVar, counts ...int) *v1.Pod {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bench", Namespace: "default", Labels: labels}}
	first := 0
	for i, count := range counts {
		env := append(append([]v1.EnvVar(nil), roleEnv...), benchmarkEnv(first, count)...)
		pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Name: fmt.Sprintf("c%d", i), Env: env})
		first += count
	}
	return pod
}

// BenchmarkBuildMetricLabels builds the labels of one export, with a model in
// the routing context and one extra, as most exports of a scrape have, on pods
// with and without an environment for the lookups of DefaultMetricLabels.
func BenchmarkBuildMetricLabels(b *testing.B) {
	modelLabel := map[string]string{constants.ModelLabelName: "model"}
	roleSetLabels := map[string]string{constants.ModelLabelName: "model", "role-name": "decode"}
	// The variables the RoleSet controller writes first into every container,
	// in its order.
	roleSetEnv := []v1.EnvVar{
		{Name: "STORM_SERVICE_NAME", Value: "storm"},
		{Name: "ROLESET_NAME", Value: "storm-roleset"},
		{Name: "ROLESET_INDEX", Value: "0"},
		{Name: "ROLE_NAME", Value: "decode"},
		{Name: "ROLE_TEMPLATE_HASH", Value: "5d8f7c9b6"},
		{Name: "ROLE_REPLICA_INDEX", Value: "0"},
	}
	ctx := &types.RoutingContext{Model: "model"}
	extras := map[string]string{"model_name": "model"}
	for _, bm := range []struct {
		name string
		pod  *v1.Pod
	}{
		{"no_containers", benchmarkPod(modelLabel, nil)},
		{"plain_50_env", benchmarkPod(modelLabel, nil, 17, 17, 16)},
		{"plain_100_env", benchmarkPod(modelLabel, nil, 34, 33, 33)},
		{"roleset_100_env", benchmarkPod(roleSetLabels, roleSetEnv, 34, 33, 33)},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchmarkLabelNames, benchmarkLabelValues = buildMetricLabels(bm.pod, ctx, extras)
			}
		})
	}
}

// The tests below hold what the histogram export leaves in the registry: the histogram
// itself, and the gauges of its 50th, 90th and 99th percentiles, which hold GetPercentile's
// value and are deleted where it fails.

var (
	exportPod = &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "histogram-pod", Namespace: "ns"}}
	exportCtx = &types.RoutingContext{Model: "m"}

	// primeValue sets all three percentile gauges, so that a delete that goes
	// missing in the value exported after it shows in the gathered series.
	primeValue = &HistogramMetricValue{Count: 4, Sum: 2, Buckets: map[string]float64{"0.100000": 1, "0.500000": 3, "+Inf": 4}}

	exportedPercentiles = []struct {
		suffix     string
		percentile float64
	}{{"_p50", 50}, {"_p90", 90}, {"_p99", 99}}
)

// gatherFamilies gathers registry and returns its families by name.
func gatherFamilies(t *testing.T, registry *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, family := range families {
		byName[family.GetName()] = family
	}
	return byName
}

// requireExport exports primeValue and then values in order, as one engine series, to a
// fresh default registry, and requires of the gathered registry the histogram, as one
// series, and for each percentile gauge what GetPercentile of the last value that is not
// nil gives: the gauge holds its value, or is gone where it fails. Where orderDependent
// marks a percentile, its value depends on map order, and only that the gauge is there is
// required. Nothing else is gathered.
func requireExport(t *testing.T, orderDependent [3]bool, values ...*HistogramMetricValue) {
	t.Helper()
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()

	last := primeValue
	EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, primeValue, nil)
	for _, value := range values {
		if value != nil {
			last = value
		}
		EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
	}
	families := gatherFamilies(t, registry)
	require.Contains(t, families, TimeToFirstTokenSeconds)
	require.Len(t, families[TimeToFirstTokenSeconds].GetMetric(), 1)
	gauges := 0
	for i, q := range exportedPercentiles {
		name := TimeToFirstTokenSeconds + q.suffix
		want, err := last.GetPercentile(q.percentile)
		if err != nil {
			require.NotContains(t, families, name, "GetPercentile(%v) fails: %v", q.percentile, err)
			continue
		}
		require.Contains(t, families, name)
		require.Len(t, families[name].GetMetric(), 1, name)
		gauges++
		if !orderDependent[i] {
			requireSameFloat(t, want, families[name].GetMetric()[0].GetGauge().GetValue(), name)
		}
	}
	require.Len(t, families, 1+gauges, "families gathered beside the histogram and its gauges")
}

func TestHistogramExportOnEdgeCases(t *testing.T) {
	cases := histogramEdgeCases(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireExport(t, [3]bool{tc.p50 == someValue, tc.p90 == someValue, tc.p99 == someValue}, tc.h)
		})
	}

	t.Run("nil value", func(t *testing.T) {
		requireExport(t, [3]bool{}, nil)
	})
	t.Run("values of different shapes in turn", func(t *testing.T) {
		byName := map[string]*HistogramMetricValue{}
		for _, tc := range cases {
			byName[tc.name] = tc.h
		}
		requireExport(t, [3]bool{}, byName["percentiles in +Inf"], byName["key not a number"],
			byName["no observations"], byName["count missing"], byName["empty buckets"])
	})
}

func TestHistogramExportOnEnginePayload(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(bytes.NewReader(payload))
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)
	series := 0
	for _, name := range names {
		family := families[name]
		if family.GetType() != dto.MetricType_HISTOGRAM {
			continue
		}
		for i, metric := range family.GetMetric() {
			h, err := GetHistogramValue(metric)
			require.NoError(t, err)
			series++
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				requireExport(t, [3]bool{}, h)
			})
		}
	}
	require.NotZero(t, series, "the payload has histograms")
}

// ordinaryValue is a histogram value as a scrape gives it.
var ordinaryValue = &HistogramMetricValue{Count: 9, Sum: 3.5, Buckets: map[string]float64{
	"0.010000": 1, "0.100000": 4, "0.500000": 6, "1.000000": 8, "+Inf": 9,
}}

// TestHistogramExportStoresTheHistogram holds what an export stores of a value: its count,
// sum and cumulative buckets, as the registry gathers them. A bound that does not parse is
// left out, also when the percentiles fail, and of two keys with the same bound one is
// kept.
func TestHistogramExportStoresTheHistogram(t *testing.T) {
	for _, tc := range []struct {
		name    string
		h       *HistogramMetricValue
		count   uint64
		sum     float64
		buckets []string
	}{
		{"ordinary value", ordinaryValue, 9, 3.5, []string{"0.01:1", "0.1:4", "0.5:6", "1:8", "+Inf:9"}},
		{"key not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "fast": 2, "+Inf": 3}}, 3, 0, []string{"0.1:1", "+Inf:3"}},
		{"keys that parse alike, same count", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1": 2, "1.000000": 2, "+Inf": 3}}, 3, 0, []string{"1:2", "+Inf:3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry, restore := SwapDefaultRegistryForTest()
			defer restore()
			EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, tc.h, nil)

			families := gatherFamilies(t, registry)
			require.Contains(t, families, TimeToFirstTokenSeconds)
			require.Len(t, families[TimeToFirstTokenSeconds].GetMetric(), 1)
			h := families[TimeToFirstTokenSeconds].GetMetric()[0].GetHistogram()
			require.Equal(t, tc.count, h.GetSampleCount())
			require.Equal(t, tc.sum, h.GetSampleSum())
			var buckets []string
			for _, b := range h.GetBucket() {
				buckets = append(buckets, fmt.Sprintf("%v:%d", b.GetUpperBound(), b.GetCumulativeCount()))
			}
			require.Equal(t, tc.buckets, buckets)
		})
	}
}

// gatheredText renders what registry gathers in the text format.
func gatheredText(t *testing.T, registry *prometheus.Registry) string {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	var text bytes.Buffer
	for _, family := range families {
		_, err := expfmt.MetricFamilyToText(&text, family)
		require.NoError(t, err)
	}
	return text.String()
}

// TestHistogramExportConcurrent exports one value from several goroutines while
// the registry is gathered and the percentiles are read, for -race.
func TestHistogramExportConcurrent(t *testing.T) {
	value := ordinaryValue
	wantP99, err := value.GetPercentile(99)
	require.NoError(t, err)
	var want string
	func() {
		registry, restore := SwapDefaultRegistryForTest()
		defer restore()
		EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
		want = gatheredText(t, registry)
	}()

	registry, restore := SwapDefaultRegistryForTest()
	defer restore()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				switch worker % 4 {
				case 0:
					_, err := registry.Gather()
					assert.NoError(t, err)
				case 1:
					p99, err := value.GetPercentile(99)
					assert.NoError(t, err)
					assert.Equal(t, math.Float64bits(wantP99), math.Float64bits(p99))
				default:
					EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
				}
			}
		}()
	}
	wg.Wait()
	require.Equal(t, want, gatheredText(t, registry))
}
