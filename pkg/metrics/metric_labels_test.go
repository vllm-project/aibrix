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
	"maps"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
