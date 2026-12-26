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

package routingalgorithms

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
)

func TestThroughput(t *testing.T) {
	tests := []struct {
		name       string
		readyPods  []*v1.Pod
		podMetrics map[string]map[string]metrics.MetricValue
		expectErr  bool
		expectMsgs []string
	}{
		{
			name: "successful routing with least throughput",
			readyPods: []*v1.Pod{
				newPod("p1", "1.1.1.1", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p2", "2.2.2.2", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p3", "3.3.3.3", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p4", "4.4.4.4", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 1},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 2},
				},
				"p2": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 2},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 1},
				},
				"p3": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 3},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 3},
				},
				"p4": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 4},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 4},
				},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000"}, // p1 has lowest throughput: 2*1+2=4
		},
		{
			name:       "no ready pods",
			readyPods:  []*v1.Pod{},
			podMetrics: map[string]map[string]metrics.MetricValue{},
			expectErr:  true,
		},
		{
			name: "multiple pods with same least throughputs",
			readyPods: []*v1.Pod{
				newPod("p1", "1.1.1.1", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p2", "2.2.2.2", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p3", "3.3.3.3", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 1},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 4},
				},
				"p2": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 5},
				},
				"p3": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 2},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 2},
				},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000", "3.3.3.3:8000"}, // both p1 and p3 have lowest throughput: 6
		},
		{
			name: "one pod has no metrics",
			readyPods: []*v1.Pod{
				newPod("p1", "1.1.1.1", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p2", "2.2.2.2", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {
					metrics.AvgPromptToksPerReq:     &metrics.SimpleMetricValue{Value: 1},
					metrics.AvgGenerationToksPerReq: &metrics.SimpleMetricValue{Value: 2},
				},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000"}, // p1 is the only one with metrics
		},
		{
			name: "all pods have no metrics",
			readyPods: []*v1.Pod{
				newPod("p1", "1.1.1.1", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
				newPod("p2", "2.2.2.2", true, map[string]string{
					"model.aibrix.ai/port": "8000",
				}),
			},
			podMetrics: map[string]map[string]metrics.MetricValue{},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000", "2.2.2.2:8000"}, // falls back to random
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cache.NewWithPodsModelMetricsForTest(
				tt.readyPods,
				"m1",
				tt.podMetrics)
			podList := podsFromCache(c)

			throughputRouter := throughputRouter{
				cache: c,
			}

			ctx := types.NewRoutingContext(context.Background(), "test", "m1", "message", "request", "user")
			targetPod, err := throughputRouter.Route(ctx, podList)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Contains(t, tt.expectMsgs, targetPod)
			}
		})
	}
}

// promqlAverage is how the cache stores a PromQL average such as avg_prompt_toks_per_req: a query
// result, not a simple value.
func promqlAverage(v float64) *metrics.PrometheusMetricValue {
	var result model.Value = model.Vector{&model.Sample{Value: model.SampleValue(v)}}
	return &metrics.PrometheusMetricValue{Result: &result}
}

func TestThroughputReadsPromQLAverages(t *testing.T) {
	pods := []*v1.Pod{
		newPod("p1", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("p2", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("p3", "3.3.3.3", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("p4", "4.4.4.4", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	c := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.AvgPromptToksPerReq:     promqlAverage(100),
			metrics.AvgGenerationToksPerReq: promqlAverage(50),
		},
		"p2": {
			metrics.AvgPromptToksPerReq:     promqlAverage(10),
			metrics.AvgGenerationToksPerReq: promqlAverage(5),
		},
		// A pod that served nothing in the window: the averaging query divides 0 by 0.
		"p3": {
			metrics.AvgPromptToksPerReq:     promqlAverage(math.NaN()),
			metrics.AvgGenerationToksPerReq: promqlAverage(math.NaN()),
		},
		// Only one of the two averages is usable, which is not enough to score the pod.
		"p4": {
			metrics.AvgPromptToksPerReq:     promqlAverage(1),
			metrics.AvgGenerationToksPerReq: promqlAverage(math.NaN()),
		},
	})
	podList := podsFromCache(c)
	r := throughputRouter{cache: c}

	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "message", "request", "user")
	scores, scored, err := r.ScoreAll(ctx, podList)
	assert.NoError(t, err)
	got := map[string]float64{}
	for i, pod := range podList.All() {
		if scored[i] {
			got[pod.Name] = scores[i]
		}
	}
	assert.Equal(t, map[string]float64{"p1": 250, "p2": 25}, got,
		"PromQL averages score as 2*prompt + generation, and a NaN in either average leaves the pod unscored")

	for i := 0; i < 20; i++ {
		ctx := types.NewRoutingContext(context.Background(), "test", "m1", "message", "request", "user")
		target, err := r.Route(ctx, podList)
		assert.NoError(t, err)
		assert.Equal(t, "2.2.2.2:8000", target)
	}
}

func TestThroughput_LoRAUsesBaseModelMetrics(t *testing.T) {
	pods := []*v1.Pod{
		newPod("p1", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("p2", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	c := cache.NewWithPodsModelMetricsForTest(pods, "base-model", map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.AvgPromptToksPerReq:     promqlAverage(100),
			metrics.AvgGenerationToksPerReq: promqlAverage(50),
		},
		"p2": {
			metrics.AvgPromptToksPerReq:     promqlAverage(10),
			metrics.AvgGenerationToksPerReq: promqlAverage(5),
		},
	})
	podList := newMockPodList(pods, nil)
	r := throughputRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), "test", "sql-lora", "message", "req-lora-tp", "user")
	defer ctx.Delete()
	ctx.BaseModel = "base-model"

	scores, scored, err := r.ScoreAll(ctx, podList)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true}, scored)
	assert.Equal(t, []float64{250, 25}, scores)

	target, err := r.Route(ctx, podList)
	require.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

// namespacedMetricsCache serves per-model metrics by namespace, so two
// same-named pods in different namespaces can report different values.
type namespacedMetricsCache struct {
	cache.Cache
	values map[string]float64 // namespace -> value of every metric
}

func (c *namespacedMetricsCache) GetMetricValueByPodModel(podName, podNamespace, modelName, metricName string) (metrics.MetricValue, error) {
	v, ok := c.values[podNamespace]
	if !ok {
		return nil, fmt.Errorf("no metrics for %s/%s", podNamespace, podName)
	}
	return &metrics.SimpleMetricValue{Value: v}, nil
}

// TestThroughput_SameNamedPodsInTwoNamespaces checks that the least-loaded pod is
// selected even when a same-named pod in another namespace is listed first.
func TestThroughput_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPod("team-a", "10.0.0.1")
	teamB := sameNamedPod("team-b", "10.0.0.2")
	router := throughputRouter{cache: &namespacedMetricsCache{values: map[string]float64{"team-a": 100, "team-b": 1}}}

	ctx := types.NewRoutingContext(context.Background(), RouterThroughput, "m1", "hello", "req-throughput", "")
	_, err := router.Route(ctx, newMockPodList([]*v1.Pod{teamA, teamB}, nil))
	require.NoError(t, err)
	require.NotNil(t, ctx.TargetPod())
	assert.Equal(t, "team-b", ctx.TargetPod().Namespace, "team-b/worker-0 processed fewer tokens")
}
