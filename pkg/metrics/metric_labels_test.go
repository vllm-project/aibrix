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

package metrics

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// The tests in this file compare the default labels, which are now written in
// their sorted order without a map (#3818), and the gauge functions, which now
// pass the values through when the names equal the registered ones, with a copy
// of the code they replaced.

// referenceBuildMetricLabels is buildMetricLabels at d438dc6e, calling the copy of
// DefaultMetricLabels below. This copy and the others below go with the last pull
// request of #3818.
func referenceBuildMetricLabels(pod *v1.Pod, routingCtx *types.RoutingContext, extras map[string]string) ([]string, []string) {
	defaultLabelMap := referenceDefaultMetricLabels(pod, routingCtx)
	labelNames := make([]string, 0, len(defaultLabelMap)+len(extras))
	labelValues := make([]string, 0, len(defaultLabelMap)+len(extras))

	defaultKeys := make([]string, 0, len(defaultLabelMap))
	for k := range defaultLabelMap {
		defaultKeys = append(defaultKeys, k)
	}
	sort.Strings(defaultKeys)
	for _, k := range defaultKeys {
		labelNames = append(labelNames, k)
		labelValues = append(labelValues, defaultLabelMap[k])
	}

	if len(extras) > 0 {
		keys := make([]string, 0, len(extras))
		for k := range extras {
			if k == "" {
				continue
			}
			if _, exist := defaultLabelMap[k]; exist {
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

// referenceDefaultMetricLabels is DefaultMetricLabels at d438dc6e.
func referenceDefaultMetricLabels(pod *v1.Pod, routingCtx *types.RoutingContext) map[string]string {
	model, loraAdapter := metricModelLabels(routingCtx)
	if pod == nil {
		return map[string]string{
			"model":        model,
			"lora_adapter": loraAdapter,
			"gateway_pod":  gatewayPodName,
		}
	}
	return map[string]string{
		"namespace":          pod.Namespace,
		"pod":                pod.Name,
		"model":              model,
		"lora_adapter":       loraAdapter,
		"engine_type":        GetEngineType(*pod),
		"roleset":            utils.GetPodEnv(pod, "ROLESET_NAME", ""),
		"role":               resolvePodRole(pod),
		"role_replica_index": utils.GetPodEnv(pod, "ROLE_REPLICA_INDEX", ""),
		"gateway_pod":        gatewayPodName,
	}
}

// referenceDeleteGaugeMetric is DeleteGaugeMetric at d438dc6e.
func referenceDeleteGaugeMetric(name string, labelNames []string, labelValues ...string) {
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

// referenceDeleteGaugeMetricForPod is DeleteGaugeMetricForPod at d438dc6e, calling
// the copy of buildMetricLabels above.
func referenceDeleteGaugeMetricForPod(metricName string, routingCtx *types.RoutingContext, pod *v1.Pod, extras map[string]string) {
	customGaugesMu.RLock()
	gauge, ok := customGauges[metricName]
	canonicalNames := customGaugeLabelNames[metricName]
	customGaugesMu.RUnlock()
	if !ok || gauge == nil {
		return
	}

	labelNames, labelValues := referenceBuildMetricLabels(pod, routingCtx, extras)
	if len(canonicalNames) == 0 {
		_ = gauge.DeleteLabelValues(labelValues...)
		return
	}

	labelMap := make(map[string]string, len(labelNames))
	for i, ln := range labelNames {
		labelMap[ln] = labelValues[i]
	}
	orderedValues := make([]string, len(canonicalNames))
	for i, ln := range canonicalNames {
		orderedValues[i] = labelMap[ln]
	}
	_ = gauge.DeleteLabelValues(orderedValues...)
}

// referenceDefaultSetGaugeMetric is defaultSetGaugeMetric at d438dc6e.
func referenceDefaultSetGaugeMetric(name string, help string, value float64, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Set(value)
}

// referenceDefaultIncGaugeMetric is defaultIncGaugeMetric at d438dc6e.
func referenceDefaultIncGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Inc()
}

// referenceDefaultDecGaugeMetric is defaultDecGaugeMetric at d438dc6e.
func referenceDefaultDecGaugeMetric(name string, help string, labelNames []string, labelValues ...string) {
	if len(labelNames) != len(labelValues) {
		return
	}
	gauge, canonicalNames := getOrCreateGaugeVec(name, help, labelNames)
	gauge.WithLabelValues(orderedGaugeLabelValues(canonicalNames, labelNames, labelValues)...).Dec()
}

// referenceEmitMetricToPrometheus is EmitMetricToPrometheus at d438dc6e, calling
// the copies of buildMetricLabels and DeleteGaugeMetric above. Its gauges and
// counters go through emitGaugeMetric and emitCounterMetric, which this change
// leaves as they are; the tests point SetGaugeMetricFnForTest at the copy of
// defaultSetGaugeMetric when they run it.
func referenceEmitMetricToPrometheus(routingCtx *types.RoutingContext, pod *v1.Pod, metricName string, metricValue MetricValue, extra map[string]string) {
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
		labelNames, labelValues := referenceBuildMetricLabels(pod, routingCtx, extra)
		if hv := metricValue.GetHistogramValue(); hv != nil {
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
					referenceDeleteGaugeMetric(metricName+q.suffix, labelNames, labelValues...)
					continue
				}
				SetGaugeMetric(metricName+q.suffix, GetMetricHelp(metricName), value, labelNames, labelValues...)
			}
		}
	}
}

// metricLabelPods are the pods of the label tests: no pod, and pods whose
// labels come from each place DefaultMetricLabels reads.
var metricLabelPods = []struct {
	name string
	pod  *v1.Pod
}{
	{"nil_pod", nil},
	{"plain", &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}}},
	{"engine_label", &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns",
		Labels: map[string]string{constants.ModelLabelEngine: "sglang"}}}},
	// The role label wins over the environment.
	{"role_label", &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Labels: map[string]string{"role-name": "decode"}},
		Spec: v1.PodSpec{Containers: []v1.Container{{Env: []v1.EnvVar{
			{Name: "ROLE_NAME", Value: "prefill"}, {Name: "ROLESET_NAME", Value: "rs"},
		}}}},
	}},
	// An empty role label falls back to the environment.
	{"empty_role_label", &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Labels: map[string]string{"role-name": ""}},
		Spec:       v1.PodSpec{Containers: []v1.Container{{Env: []v1.EnvVar{{Name: "ROLE_NAME", Value: "prefill"}}}}},
	}},
	{"role_env_first_container", &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: v1.PodSpec{Containers: []v1.Container{
			{Env: []v1.EnvVar{
				{Name: "ROLESET_NAME", Value: "rs"}, {Name: "ROLE_NAME", Value: "prefill"}, {Name: "ROLE_REPLICA_INDEX", Value: "1"},
			}},
			{Env: []v1.EnvVar{{Name: "ROLE_NAME", Value: "other"}}},
		}},
	}},
	// The first container that has a variable decides its value.
	{"role_env_later_container", &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: v1.PodSpec{Containers: []v1.Container{
			{Env: []v1.EnvVar{{Name: "OTHER", Value: "x"}}},
			{Env: []v1.EnvVar{{Name: "ROLESET_NAME", Value: "rs"}, {Name: "ROLE_REPLICA_INDEX", Value: "2"}}},
			{Env: []v1.EnvVar{{Name: "ROLE_NAME", Value: "decode"}, {Name: "ROLESET_NAME", Value: "later"}}},
		}},
	}},
}

var metricLabelContexts = []struct {
	name string
	ctx  *types.RoutingContext
}{
	{"nil_context", nil},
	{"model", &types.RoutingContext{Model: "m"}},
	{"lora", &types.RoutingContext{Model: "adapter", BaseModel: "base"}},
}

var metricLabelExtras = []struct {
	name   string
	extras map[string]string
}{
	{"no_extras", nil},
	{"empty_extras", map[string]string{}},
	{"one_extra", map[string]string{"model_name": "m"}},
	{"several_extras", map[string]string{"zeta": "z", "alpha": "a", "model_name": "m", "engine": "0", "le": "x", "status": "s", "kind": "k"}},
	{"empty_name", map[string]string{"": "x", "b": "y"}},
	// The default's value is exported, not the extra's.
	{"extra_collides_with_default", map[string]string{"engine_type": "engine-own", "model": "other", "gateway_pod": "gw", "lora_adapter": "l", "z": "1"}},
	// Without a pod these are kept, with one they are dropped.
	{"pod_label_extras", map[string]string{"pod": "extra-pod", "namespace": "extra-ns", "role": "r", "roleset": "rs", "role_replica_index": "9"}},
	{"names_around_defaults", map[string]string{"aaa": "1", "zzz": "2", "m": "3", "role_x": "4", "pod_": "5"}},
}

// withGatewayPodName sets the gateway_pod label's value for one test.
func withGatewayPodName(t *testing.T, name string) {
	previous := gatewayPodName
	gatewayPodName = name
	t.Cleanup(func() { gatewayPodName = previous })
}

// requireSameLabels compares buildMetricLabels and DefaultMetricLabels with the
// reference for one input, and checks that each call returns new slices and a
// new map.
func requireSameLabels(t *testing.T, pod *v1.Pod, ctx *types.RoutingContext, extras map[string]string) {
	t.Helper()
	extrasBefore := maps.Clone(extras)
	wantNames, wantValues := referenceBuildMetricLabels(pod, ctx, extras)
	names, values := buildMetricLabels(pod, ctx, extras)
	require.Equal(t, extrasBefore, extras, "extras written into")
	require.Equal(t, wantNames, names, "names")
	require.Equal(t, wantValues, values, "values")
	want := referenceDefaultMetricLabels(pod, ctx)
	got := DefaultMetricLabels(pod, ctx)
	require.Equal(t, want, got, "DefaultMetricLabels")

	// A histogram keeps the names of its first call, so a later call must not
	// hand out the same slices.
	names[0], values[0] = "written", "written"
	got["pod"] = "written"
	againNames, againValues := buildMetricLabels(pod, ctx, extras)
	require.Equal(t, wantNames, againNames, "names after the last result was written into")
	require.Equal(t, wantValues, againValues, "values after the last result was written into")
	require.NotSame(t, &names[0], &againNames[0])
	require.NotSame(t, &values[0], &againValues[0])
	again := DefaultMetricLabels(pod, ctx)
	require.Equal(t, want, again, "DefaultMetricLabels after the last result was written into")

	// Nor may a later call with other labels write into an earlier result.
	_, _ = buildMetricLabels(nil, nil, map[string]string{"other": "other"})
	_ = DefaultMetricLabels(nil, nil)
	require.Equal(t, wantNames, againNames, "names after a later call")
	require.Equal(t, wantValues, againValues, "values after a later call")
	require.Equal(t, want, again, "DefaultMetricLabels after a later call")
}

func TestBuildMetricLabelsMatchesReference(t *testing.T) {
	withGatewayPodName(t, "gateway-0")
	for _, p := range metricLabelPods {
		for _, c := range metricLabelContexts {
			for _, e := range metricLabelExtras {
				t.Run(p.name+"/"+c.name+"/"+e.name, func(t *testing.T) {
					requireSameLabels(t, p.pod, c.ctx, e.extras)
				})
			}
		}
	}
}

// TestDefaultMetricLabelsRole checks where the role comes from. The function
// that reads it is not changed, so the reference calls it too.
func TestDefaultMetricLabelsRole(t *testing.T) {
	roles := map[string]string{
		"plain": "", "role_label": "decode", "empty_role_label": "prefill",
		"role_env_first_container": "prefill", "role_env_later_container": "decode",
	}
	for _, p := range metricLabelPods {
		if role, ok := roles[p.name]; ok {
			require.Equal(t, role, DefaultMetricLabels(p.pod, nil)["role"], p.name)
		}
	}
}

// gaugeFuncs are the gauge functions that change: the code under test, or the
// reference.
type gaugeFuncs struct {
	set       func(name string, help string, value float64, labelNames []string, labelValues ...string)
	inc       func(name string, help string, labelNames []string, labelValues ...string)
	dec       func(name string, help string, labelNames []string, labelValues ...string)
	del       func(name string, labelNames []string, labelValues ...string)
	delForPod func(metricName string, routingCtx *types.RoutingContext, pod *v1.Pod, extras map[string]string)
}

var (
	gaugeFuncsUnderTest = gaugeFuncs{defaultSetGaugeMetric, defaultIncGaugeMetric, defaultDecGaugeMetric, DeleteGaugeMetric, DeleteGaugeMetricForPod}
	referenceGaugeFuncs = gaugeFuncs{referenceDefaultSetGaugeMetric, referenceDefaultIncGaugeMetric, referenceDefaultDecGaugeMetric,
		referenceDeleteGaugeMetric, referenceDeleteGaugeMetricForPod}
)

// gatherText gathers registry in the text format.
func gatherText(t *testing.T, registry *prometheus.Registry) string {
	t.Helper()
	families, err := registry.Gather()
	var text bytes.Buffer
	fmt.Fprintf(&text, "gather error: %v\n", err)
	for _, family := range families {
		_, err := expfmt.MetricFamilyToText(&text, family)
		require.NoError(t, err)
	}
	return text.String()
}

// gatherSteps runs steps with fns against a fresh default registry and
// gathers it after each step.
func gatherSteps(t *testing.T, fns gaugeFuncs, steps []func(gaugeFuncs)) []string {
	t.Helper()
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()
	gathered := make([]string, 0, len(steps))
	for _, step := range steps {
		step(fns)
		gathered = append(gathered, gatherText(t, registry))
	}
	return gathered
}

// requireSameGauges runs steps with the reference and with the code under test,
// each against its own registry, and compares what is gathered after each step.
func requireSameGauges(t *testing.T, steps []func(gaugeFuncs)) {
	t.Helper()
	want := gatherSteps(t, referenceGaugeFuncs, steps)
	got := gatherSteps(t, gaugeFuncsUnderTest, steps)
	require.Equal(t, len(want), len(got))
	for i := range want {
		require.Equal(t, want[i], got[i], "after step %d", i)
	}
}

// labels is a list of label names or values that a test checks is not written
// into.
type labels []string

func (l labels) copy() labels { return append(labels(nil), l...) }

func TestGaugeOperationsMatchReference(t *testing.T) {
	withGatewayPodName(t, "gateway-0")
	const g = "metric_labels_test_gauge"
	abc, abcValues := labels{"a", "b", "c"}, labels{"1", "2", "3"}
	pod := metricLabelPods[5].pod
	ctx := &types.RoutingContext{Model: "m"}
	podExtras := map[string]string{"model_name": "m"}
	podNames, podValues := buildMetricLabels(pod, ctx, podExtras)
	reversedPodNames, reversedPodValues := labels(podNames).copy(), labels(podValues).copy()
	slices.Reverse(reversedPodNames)
	slices.Reverse(reversedPodValues)

	cases := []struct {
		name  string
		steps []func(f gaugeFuncs)
	}{
		{"registered_order", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, abcValues...) },
			// The library keeps no slice that is passed through.
			func(f gaugeFuncs) {
				values := labels{"8", "9", "10"}
				f.set(g, "h", 8, abc, values...)
				values[0], values[1], values[2] = "written", "written", "written"
			},
			func(f gaugeFuncs) { f.set(g, "h", 2, abc, "1", "2", "4") },
			func(f gaugeFuncs) { f.inc(g, "h", abc, abcValues...) },
			func(f gaugeFuncs) { f.dec(g, "h", abc, "1", "2", "4") },
			func(f gaugeFuncs) { f.inc(g, "h", abc, "5", "6", "7") },
			func(f gaugeFuncs) { f.del(g, abc, abcValues...) },
			func(f gaugeFuncs) { f.del(g, abc, "x", "y", "z") },
		}},
		{"reordered_labels", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, abcValues...) },
			func(f gaugeFuncs) { f.set(g, "h", 2, labels{"c", "a", "b"}, "3", "1", "2") },
			func(f gaugeFuncs) { f.set(g, "h", 3, labels{"b", "c", "a"}, "x", "y", "z") },
			func(f gaugeFuncs) { f.inc(g, "h", labels{"c", "b", "a"}, "z", "x", "y") },
			func(f gaugeFuncs) { f.dec(g, "h", labels{"a", "c", "b"}, "1", "3", "2") },
			func(f gaugeFuncs) { f.del(g, labels{"b", "a", "c"}, "2", "1", "3") },
			func(f gaugeFuncs) { f.del(g, labels{"c", "a", "b"}, "y", "z", "x") },
		}},
		// As many names as registered, but not the same ones.
		{"same_count_other_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, abcValues...) },
			func(f gaugeFuncs) { f.set(g, "h", 2, labels{"a", "b", "d"}, "1", "2", "4") },
			func(f gaugeFuncs) { f.inc(g, "h", labels{"a", "d", "c"}, "1", "4", "3") },
			func(f gaugeFuncs) { f.dec(g, "h", labels{"d", "a", "b"}, "4", "1", "2") },
			func(f gaugeFuncs) { f.del(g, labels{"a", "b", "d"}, "1", "2", "3") },
		}},
		{"fewer_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, abcValues...) },
			func(f gaugeFuncs) { f.set(g, "h", 2, labels{"a", "b"}, "1", "2") },
			func(f gaugeFuncs) { f.inc(g, "h", labels{"c"}, "3") },
			func(f gaugeFuncs) { f.dec(g, "h", labels{}) },
			func(f gaugeFuncs) { f.del(g, labels{"b", "a"}, "2", "1") },
		}},
		{"more_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, labels{"a", "b"}, "1", "2") },
			func(f gaugeFuncs) { f.set(g, "h", 2, abc, abcValues...) },
			func(f gaugeFuncs) { f.inc(g, "h", labels{"c", "b", "a", "d"}, "3", "2", "1", "4") },
			func(f gaugeFuncs) { f.dec(g, "h", labels{"a", "a", "b"}, "1", "5", "2") },
			func(f gaugeFuncs) { f.del(g, labels{"b", "a", "c"}, "2", "1", "3") },
		}},
		{"mismatched_lengths", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, "1", "2") },
			func(f gaugeFuncs) { f.set(g, "h", 1, abc, abcValues...) },
			func(f gaugeFuncs) { f.inc(g, "h", abc, "1") },
			func(f gaugeFuncs) { f.dec(g, "h", labels{"a"}, abcValues...) },
			func(f gaugeFuncs) { f.del(g, abc, "1", "2") },
		}},
		{"registered_without_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, nil) },
			func(f gaugeFuncs) { f.inc(g, "h", labels{}) },
			func(f gaugeFuncs) { f.set(g, "h", 3, labels{"a"}, "1") },
			func(f gaugeFuncs) { f.del(g, labels{"a"}, "1") },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
			func(f gaugeFuncs) { f.del(g, nil) },
		}},
		{"delete_unknown_gauge", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.del(g, abc, abcValues...) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
		}},
		{"delete_for_pod_in_built_order", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, podNames, podValues...) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, nil, podExtras) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, nil) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
		}},
		{"delete_for_pod_reordered_labels", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, reversedPodNames, reversedPodValues...) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
		}},
		{"delete_for_pod_same_count_other_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) {
				names := append(labels(podNames[:len(podNames)-1]).copy(), "other_name")
				f.set(g, "h", 1, names, podValues...)
			},
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
		}},
		{"delete_for_pod_fewer_names", []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, podNames[:len(podNames)-1], podValues[:len(podValues)-1]...) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, podExtras) },
		}},
		{"delete_for_pod_nil_pod", []func(f gaugeFuncs){
			func(f gaugeFuncs) {
				names, values := buildMetricLabels(nil, ctx, map[string]string{"pod": "x"})
				f.set(g, "h", 1, names, values...)
			},
			func(f gaugeFuncs) { f.delForPod(g, ctx, nil, map[string]string{"pod": "y"}) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, nil, map[string]string{"pod": "x"}) },
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := [][]string{abc.copy(), abcValues.copy(), labels(podNames).copy(), labels(podValues).copy(),
				reversedPodNames.copy(), reversedPodValues.copy()}
			requireSameGauges(t, c.steps)
			require.Equal(t, before, [][]string{abc, abcValues, podNames, podValues, reversedPodNames, reversedPodValues},
				"label names or values written into")
		})
	}
}

// exportCase is one export of a metric through EmitMetricToPrometheus.
type exportCase struct {
	metric string
	value  MetricValue
	extras map[string]string
}

var (
	observedHistogram   = &HistogramMetricValue{Count: 4, Sum: 2, Buckets: map[string]float64{"0.100000": 1, "0.500000": 3, "+Inf": 4}}
	unobservedHistogram = &HistogramMetricValue{Count: 0, Sum: 0, Buckets: map[string]float64{"0.100000": 0, "+Inf": 0}}
)

// gatherExports runs exports against a fresh default registry, through emit and
// with set as the gauge setter, and gathers it after each export.
func gatherExports(t *testing.T, emit func(*types.RoutingContext, *v1.Pod, string, MetricValue, map[string]string),
	set func(string, string, float64, []string, ...string), pod *v1.Pod, exports []exportCase) []string {
	t.Helper()
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()
	previous := SetGaugeMetricFnForTest
	SetGaugeMetricFnForTest = set
	defer func() { SetGaugeMetricFnForTest = previous }()
	ctx := &types.RoutingContext{Model: "m"}
	gathered := make([]string, 0, len(exports))
	for _, e := range exports {
		emit(ctx, pod, e.metric, e.value, e.extras)
		gathered = append(gathered, gatherText(t, registry))
	}
	return gathered
}

func TestEmitMetricToPrometheusMatchesReference(t *testing.T) {
	withGatewayPodName(t, "gateway-0")
	modelName := map[string]string{"model_name": "m"}
	collides := map[string]string{"engine_type": "engine-own", "model_name": "m"}
	exports := []exportCase{
		{KVCacheBlockSize, &LabelValueMetricValue{Value: "16"}, modelName},
		{NumRequestsRunning, &SimpleMetricValue{Value: 3}, modelName},
		{NumRequestsRunning, &SimpleMetricValue{Value: 4}, collides},
		{NumPreemptionsTotal, &SimpleMetricValue{Value: 2}, modelName},
		{TimeToFirstTokenSeconds, observedHistogram, modelName},
		{TimeToFirstTokenSeconds, observedHistogram, collides},
		{TimeToFirstTokenSeconds, unobservedHistogram, modelName},
		{TimeToFirstTokenSeconds, &SimpleMetricValue{Value: 1}, modelName},
		{MaxLora, &LabelValueMetricValue{Value: "4"}, nil},
		{RunningLoraAdapters, &LabelValueMetricValue{Value: "a,b"}, modelName},
		{"metric_labels_test_undefined", &SimpleMetricValue{Value: 1}, modelName},
	}
	for _, p := range metricLabelPods {
		t.Run(p.name, func(t *testing.T) {
			want := gatherExports(t, referenceEmitMetricToPrometheus, referenceDefaultSetGaugeMetric, p.pod, exports)
			got := gatherExports(t, EmitMetricToPrometheus, defaultSetGaugeMetric, p.pod, exports)
			for i := range want {
				require.Equal(t, want[i], got[i], "after export %d of %s", i, exports[i].metric)
			}
		})
	}
}

// TestExportOfLabelValueMetricBuildsNoLabels exports metrics that are read as
// a label's value: the registry is left as it was, and no labels are built.
func TestExportOfLabelValueMetricBuildsNoLabels(t *testing.T) {
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()
	pod, ctx := metricLabelPods[5].pod, &types.RoutingContext{Model: "m"}
	extras := map[string]string{"model_name": "m"}
	before := gatherText(t, registry)
	for _, metric := range []string{KVCacheBlockSize, KVCacheNumGPUBlocks, MaxLora, RunningLoraAdapters, WaitingLoraAdapters} {
		value := &LabelValueMetricValue{Value: "16"}
		EmitMetricToPrometheus(ctx, pod, metric, value, extras)
		require.Equal(t, before, gatherText(t, registry), metric)
		allocs := testing.AllocsPerRun(100, func() { EmitMetricToPrometheus(ctx, pod, metric, value, extras) })
		reference := testing.AllocsPerRun(100, func() { referenceEmitMetricToPrometheus(ctx, pod, metric, value, extras) })
		t.Logf("%s: %v allocations, reference %v", metric, allocs, reference)
		require.Zero(t, allocs, metric)
	}
}

func TestMetricLabelsAllocations(t *testing.T) {
	withGatewayPodName(t, "gateway-0")
	pod, ctx := metricLabelPods[5].pod, &types.RoutingContext{Model: "m"}
	for _, c := range []struct {
		name   string
		pod    *v1.Pod
		extras map[string]string
		want   float64
	}{
		{"pod/no_extras", pod, nil, 2},
		{"pod/one_extra", pod, map[string]string{"model_name": "m"}, 3},
		{"pod/two_extras", pod, map[string]string{"model_name": "m", "engine": "0"}, 3},
		{"nil_pod/no_extras", nil, nil, 2},
		{"nil_pod/one_extra", nil, map[string]string{"model_name": "m"}, 3},
	} {
		got := testing.AllocsPerRun(100, func() { _, _ = buildMetricLabels(c.pod, ctx, c.extras) })
		reference := testing.AllocsPerRun(100, func() { _, _ = referenceBuildMetricLabels(c.pod, ctx, c.extras) })
		t.Logf("build %s: %v allocations, reference %v", c.name, got, reference)
		require.Equal(t, c.want, got, "build %s", c.name)
		require.Equal(t, c.want+3, reference, "reference build %s", c.name)
	}

	_, restore := SwapDefaultRegistryForTest()
	defer restore()
	const g = "metric_labels_test_gauge"
	names, values := buildMetricLabels(pod, ctx, map[string]string{"model_name": "m"})
	defaultSetGaugeMetric(g, "h", 1, names, values...)
	reordered, reorderedValues := labels(names).copy(), labels(values).copy()
	slices.Reverse(reordered)
	slices.Reverse(reorderedValues)
	for _, c := range []struct {
		name       string
		got, ref   func()
		equalNames bool
	}{
		{"set/equal_names", func() { defaultSetGaugeMetric(g, "h", 1, names, values...) },
			func() { referenceDefaultSetGaugeMetric(g, "h", 1, names, values...) }, true},
		{"inc/equal_names", func() { defaultIncGaugeMetric(g, "h", names, values...) },
			func() { referenceDefaultIncGaugeMetric(g, "h", names, values...) }, true},
		{"dec/equal_names", func() { defaultDecGaugeMetric(g, "h", names, values...) },
			func() { referenceDefaultDecGaugeMetric(g, "h", names, values...) }, true},
		{"delete/equal_names", func() { DeleteGaugeMetric(g, names, values...) },
			func() { referenceDeleteGaugeMetric(g, names, values...) }, true},
		{"set/reordered_labels", func() { defaultSetGaugeMetric(g, "h", 1, reordered, reorderedValues...) },
			func() { referenceDefaultSetGaugeMetric(g, "h", 1, reordered, reorderedValues...) }, false},
		{"inc/reordered_labels", func() { defaultIncGaugeMetric(g, "h", reordered, reorderedValues...) },
			func() { referenceDefaultIncGaugeMetric(g, "h", reordered, reorderedValues...) }, false},
		{"dec/reordered_labels", func() { defaultDecGaugeMetric(g, "h", reordered, reorderedValues...) },
			func() { referenceDefaultDecGaugeMetric(g, "h", reordered, reorderedValues...) }, false},
		{"delete/reordered_labels", func() { DeleteGaugeMetric(g, reordered, reorderedValues...) },
			func() { referenceDeleteGaugeMetric(g, reordered, reorderedValues...) }, false},
	} {
		got, reference := testing.AllocsPerRun(100, c.got), testing.AllocsPerRun(100, c.ref)
		t.Logf("gauge %s: %v allocations, reference %v", c.name, got, reference)
		if c.equalNames {
			require.Equal(t, reference-2, got, "gauge %s", c.name)
		} else {
			require.LessOrEqual(t, got, reference, "gauge %s", c.name)
		}
	}

	// With names equal to the registered ones, a delete for a pod allocates only
	// for the build of its labels.
	extras := map[string]string{"model_name": "m"}
	build := testing.AllocsPerRun(100, func() { _, _ = buildMetricLabels(pod, ctx, extras) })
	got := testing.AllocsPerRun(100, func() { DeleteGaugeMetricForPod(g, ctx, pod, extras) })
	reference := testing.AllocsPerRun(100, func() { referenceDeleteGaugeMetricForPod(g, ctx, pod, extras) })
	t.Logf("delete for pod/equal_names: %v allocations, reference %v, build %v", got, reference, build)
	require.Equal(t, build, got)

	const reversed = "metric_labels_test_reversed_gauge"
	defaultSetGaugeMetric(reversed, "h", 1, reordered, reorderedValues...)
	got = testing.AllocsPerRun(100, func() { DeleteGaugeMetricForPod(reversed, ctx, pod, extras) })
	reference = testing.AllocsPerRun(100, func() { referenceDeleteGaugeMetricForPod(reversed, ctx, pod, extras) })
	t.Logf("delete for pod/reordered_labels: %v allocations, reference %v", got, reference)
	require.LessOrEqual(t, got, reference)
}

// envFromFuzz reads containers separated by ";", each a list of variables
// separated by "|", each a name and a value separated by the first "=".
func envFromFuzz(env string) []v1.Container {
	if env == "" {
		return nil
	}
	var containers []v1.Container
	for _, c := range strings.SplitN(env, ";", 4) {
		var container v1.Container
		for _, kv := range strings.SplitN(c, "|", 16) {
			name, value, _ := strings.Cut(kv, "=")
			container.Env = append(container.Env, v1.EnvVar{Name: name, Value: value})
		}
		containers = append(containers, container)
	}
	return containers
}

// extrasFromFuzz reads up to 16 extras separated by "|", each a name and a
// value separated by the first "=".
func extrasFromFuzz(extras string) map[string]string {
	if extras == "" {
		return nil
	}
	out := make(map[string]string)
	for _, kv := range strings.SplitN(extras, "|", 16) {
		name, value, _ := strings.Cut(kv, "=")
		out[name] = value
	}
	return out
}

var fuzzLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// registrable says whether a gauge can be registered and set with names and
// values; the gauge part of the fuzz target runs only then.
func registrable(names, values []string) bool {
	for _, name := range names {
		if !fuzzLabelName.MatchString(name) || strings.HasPrefix(name, "__") {
			return false
		}
	}
	for _, value := range values {
		if !utf8.ValidString(value) {
			return false
		}
	}
	return true
}

func FuzzBuildMetricLabelsMatchesReference(f *testing.F) {
	f.Add(false, "ns", "p", "", "", "", "m", "", false, "model_name=m", uint8(0))
	f.Add(true, "", "", "", "", "", "m", "", false, "pod=x|namespace=y|model=z", uint8(1))
	f.Add(false, "ns", "p", "sglang", "decode", "ROLE_NAME=prefill|ROLESET_NAME=rs", "adapter", "base", false, "engine_type=e|z=1", uint8(2))
	f.Add(false, "ns", "p", "", "", "X=1;ROLESET_NAME=rs|ROLE_REPLICA_INDEX=2;ROLE_NAME=d", "", "", true, "=x|b=y|aaa=1|zzz=2", uint8(3))
	f.Add(false, "ns", "p", "", "", "ROLE_NAME=;ROLE_NAME=later", "m", "m", false, "role=r|roleset=s|role_replica_index=1", uint8(9))
	f.Fuzz(func(t *testing.T, nilPod bool, namespace, name, engine, role, env, model, baseModel string, nilCtx bool, extras string, rotate uint8) {
		var pod *v1.Pod
		if !nilPod {
			pod = &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace,
					Labels: map[string]string{constants.ModelLabelEngine: engine, "role-name": role}},
				Spec: v1.PodSpec{Containers: envFromFuzz(env)},
			}
		}
		var ctx *types.RoutingContext
		if !nilCtx {
			ctx = &types.RoutingContext{Model: model, BaseModel: baseModel}
		}
		e := extrasFromFuzz(extras)
		requireSameLabels(t, pod, ctx, e)

		names, values := buildMetricLabels(pod, ctx, e)
		if !registrable(names, values) {
			return
		}
		// The gauge is registered with the built names, then called with them
		// rotated, and deleted for the pod.
		const g = "metric_labels_fuzz_gauge"
		k := int(rotate) % len(names)
		rotated := append(labels(names[k:]).copy(), names[:k]...)
		rotatedValues := append(labels(values[k:]).copy(), values[:k]...)
		requireSameGauges(t, []func(f gaugeFuncs){
			func(f gaugeFuncs) { f.set(g, "h", 1, names, values...) },
			func(f gaugeFuncs) { f.inc(g, "h", rotated, rotatedValues...) },
			func(f gaugeFuncs) { f.del(g, rotated[1:], rotatedValues[1:]...) },
			func(f gaugeFuncs) { f.delForPod(g, ctx, pod, e) },
		})
	})
}
