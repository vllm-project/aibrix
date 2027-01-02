/*
Copyright 2024 The Aibrix Team.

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

package least

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestLeastUtil(t *testing.T) {
	tests := []struct {
		name       string
		readyPods  []*v1.Pod
		podMetrics map[string]map[string]metrics.MetricValue
		expectErr  bool
		expectMsgs []string
	}{
		{
			name: "successful routing with least utilization",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Status: v1.PodStatus{PodIP: "1.1.1.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Status: v1.PodStatus{PodIP: "2.2.2.2",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p3"}, Status: v1.PodStatus{PodIP: "3.3.3.3",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p4"}, Status: v1.PodStatus{PodIP: "4.4.4.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.25}},
				"p2": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.5}},
				"p3": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.75}},
				"p4": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.9}},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000"},
		},
		{
			name:       "no ready pods",
			readyPods:  []*v1.Pod{},
			podMetrics: map[string]map[string]metrics.MetricValue{},
			expectErr:  true,
		},
		{
			name: "multiple pods with same least utilization",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Status: v1.PodStatus{PodIP: "1.1.1.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Status: v1.PodStatus{PodIP: "2.2.2.2",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p3"}, Status: v1.PodStatus{PodIP: "3.3.3.3",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.25}},
				"p2": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.5}},
				"p3": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.25}},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000", "3.3.3.3:8000"},
		},
		{
			name: "one pod has no metrics",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Status: v1.PodStatus{PodIP: "1.1.1.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Status: v1.PodStatus{PodIP: "2.2.2.2",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			},
			podMetrics: map[string]map[string]metrics.MetricValue{
				"p1": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.5}},
			},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000"},
		},
		{
			name: "all pods have no metrics",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Status: v1.PodStatus{PodIP: "1.1.1.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Status: v1.PodStatus{PodIP: "2.2.2.2",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			},
			podMetrics: map[string]map[string]metrics.MetricValue{},
			expectErr:  false,
			expectMsgs: []string{"1.1.1.1:8000", "2.2.2.2:8000"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cache.NewWithPodsModelMetricsForTest(
				tt.readyPods,
				"m1",
				tt.podMetrics)
			podList := podsFromCache(c)

			leastUtilRouter := leastUtilRouter{
				cache: c,
			}

			ctx := types.NewRoutingContext(context.Background(), "test", "m1", "message", "request", "user")
			targetPod, err := leastUtilRouter.Route(ctx, podList)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Contains(t, tt.expectMsgs, targetPod)
			}
		})
	}
}

func TestLeastUtil_ScoreAll(t *testing.T) {
	podA := newPod("pA", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pB", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	c := cache.NewWithPodsModelMetricsForTest(
		[]*v1.Pod{podA, podB},
		"m1",
		map[string]map[string]metrics.MetricValue{
			"pA": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.2}},
			"pB": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.9}},
		})

	r := leastUtilRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")

	podArray := podsFromCache(c)
	scores, scored, err := r.ScoreAll(ctx, podArray)
	assert.NoError(t, err)

	podScores := make(map[string]float64)
	podScored := make(map[string]bool)
	for i, p := range podArray.All() {
		podScores[p.Name] = scores[i]
		podScored[p.Name] = scored[i]
	}

	assert.True(t, podScored["pA"])
	assert.InDelta(t, 0.2, podScores["pA"], 0.001)

	assert.True(t, podScored["pB"])
	assert.InDelta(t, 0.9, podScores["pB"], 0.001)

	assert.Equal(t, types.PolarityLeast, r.Polarity())
}

func TestLeastUtilRouteMatchesScoreAllMinimum(t *testing.T) {
	podA := newPod("pA", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pB", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	c := cache.NewWithPodsModelMetricsForTest(
		[]*v1.Pod{podA, podB},
		"m1",
		map[string]map[string]metrics.MetricValue{
			"pA": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.8}},
			"pB": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.1}},
		})
	r := leastUtilRouter{cache: c}
	podArray := podsFromCache(c)
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")

	scores, scored, err := r.ScoreAll(ctx, podArray)
	assert.NoError(t, err)

	expectedPod := podArray.All()[0]
	minScore := scores[0]
	for i, pod := range podArray.All() {
		if scored[i] && scores[i] < minScore {
			minScore = scores[i]
			expectedPod = pod
		}
	}

	addr, err := r.Route(ctx, podArray)
	assert.NoError(t, err)
	assert.Equal(t, expectedPod, ctx.TargetPod())
	assert.Equal(t, expectedPod.Status.PodIP+":8000", addr)
}

func TestLeastUtil_LoRAUsesBaseModelMetrics(t *testing.T) {
	podA := newPod("pA", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pB", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	c := cache.NewWithPodsModelMetricsForTest(
		[]*v1.Pod{podA, podB},
		"base-model",
		map[string]map[string]metrics.MetricValue{
			"pA": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.9}},
			"pB": {metrics.EngineUtilization: &metrics.SimpleMetricValue{Value: 0.1}},
		})

	r := leastUtilRouter{cache: c}
	podArray := podsFromCache(c)
	ctx := types.NewRoutingContext(context.Background(), RouterUtil, "sql-lora", "", "req-lora", "")
	ctx.BaseModel = "base-model"

	scores, scored, err := r.ScoreAll(ctx, podArray)
	assert.NoError(t, err)
	podScores := make(map[string]float64)
	podScored := make(map[string]bool)
	for i, p := range podArray.All() {
		podScores[p.Name] = scores[i]
		podScored[p.Name] = scored[i]
	}
	assert.True(t, podScored["pA"])
	assert.True(t, podScored["pB"])
	assert.InDelta(t, 0.9, podScores["pA"], 0.001)
	assert.InDelta(t, 0.1, podScores["pB"], 0.001)

	addr, err := r.Route(ctx, podArray)
	assert.NoError(t, err)
	assert.Equal(t, podB, ctx.TargetPod())
	assert.Equal(t, "2.2.2.2:8000", addr)
}
