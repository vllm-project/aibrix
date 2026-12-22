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

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

func TestScoreDecodePods(t *testing.T) {
	tests := []struct {
		name         string
		decodePolicy pd.DecodeScorePolicy
		pods         []*v1.Pod
		expectScores int // number of scores expected
		counts       map[string]float64
		throughputs  map[string]float64
		freeGPU      map[string]float64
		check        func(t *testing.T, run pd.DecodeScoreRun)
	}{
		{
			name:         "load_balancing basic",
			decodePolicy: pd.LoadBalancingDecodePolicy{},
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Labels: map[string]string{PDRoleSetIdentifier: "roleset2"}}},
			},
			expectScores: 2,
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.GreaterOrEqual(t, run.MaxScore, 0.0, "max score should be non-negative")
				assert.Nil(t, run.Err)
			},
		},
		{
			name:         "load_balancing multiple pods same roleset",
			decodePolicy: pd.LoadBalancingDecodePolicy{},
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Labels: map[string]string{PDRoleSetIdentifier: "roleset1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3", Labels: map[string]string{PDRoleSetIdentifier: "roleset2"}}},
			},
			expectScores: 2,
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.GreaterOrEqual(t, run.MaxScore, 0.0)
				assert.Nil(t, run.Err)
			},
		},
		{
			name:         "least_request picks lower queue depth per roleset",
			decodePolicy: pd.LeastRequestDecodePolicy{},
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
			},
			expectScores: 1,
			counts: map[string]float64{
				"pod-a": 3,
				"pod-b": 7,
			},
			throughputs: map[string]float64{"pod-a": 100, "pod-b": 500},
			freeGPU:     map[string]float64{"pod-a": 50, "pod-b": 90},
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.Equal(t, float64(3), run.PerRoleset["rs1"].Score)
				assert.Equal(t, "pod-a", run.PerRoleset["rs1"].Pod.Name)
				// MaxScore is the max over all per-pod scores in this pass (for selectFinalPDPair normalization), not the winning roleset score.
				assert.Equal(t, float64(7), run.MaxScore)
				assert.Nil(t, run.Err)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &pdRouter{decodePolicy: tt.decodePolicy}

			ctx := &types.RoutingContext{
				RequestID: "test-request",
			}

			counts := byPodKey(tt.pods, tt.counts)
			throughputs := byPodKey(tt.pods, tt.throughputs)
			freeGPU := byPodKey(tt.pods, tt.freeGPU)

			run := r.scoreDecodePods(
				ctx,
				tt.pods,
				10.0, // maxRequestCount
				100.0,
				80.0,
				counts,
				throughputs,
				freeGPU,
				r.decodePolicy,
			)

			assert.Equal(t, tt.expectScores, len(run.PerRoleset), "number of scores should match")
			if tt.check != nil {
				tt.check(t, run)
			}
		})
	}
}

func TestScoreDecodePods_ConductorFleetMedianFallback(t *testing.T) {
	tests := []struct {
		name        string
		pods        []*v1.Pod
		counts      map[string]float64
		throughputs map[string]float64
		freeGPU     map[string]float64
		check       func(t *testing.T, run pd.DecodeScoreRun)
	}{
		{
			name: "mixed fleet idle unmeasured pod beats busy measured pod",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "busy", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "idle", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
			},
			counts:      map[string]float64{"busy": 20, "idle": 0},
			throughputs: map[string]float64{"busy": 4000, "idle": 0},
			freeGPU:     map[string]float64{"busy": 50, "idle": 50},
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.Equal(t, "idle", run.PerRoleset["rs1"].Pod.Name)
				// Idle: (1 + 1) * (1000 / 4000) = 0.5 ms; Busy: (20 + 1) * (1000 / 4000) = 5.25 ms.
				assert.InDelta(t, 0.5, run.PerRoleset["rs1"].Score, 1e-9)
				assert.InDelta(t, 5.25, run.MaxScore, 1e-9)
				assert.Nil(t, run.Err)
			},
		},
		{
			name: "mixed fleet same load scores unmeasured pod in same units via median",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "m1", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "m2", Labels: map[string]string{PDRoleSetIdentifier: "rs2"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "u1", Labels: map[string]string{PDRoleSetIdentifier: "rs3"}}},
			},
			// Median of [1000, 3000] is 2000; u1 (10 running, 0 tok/s) scores 11*(1000/2000)=5.5 ms,
			// matching m1 (11*1.0=11 ms) and m2 (11*0.333=3.67 ms) in scale.
			counts:      map[string]float64{"m1": 10, "m2": 10, "u1": 10},
			throughputs: map[string]float64{"m1": 1000, "m2": 3000, "u1": 0},
			freeGPU:     map[string]float64{"m1": 50, "m2": 50, "u1": 50},
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.InDelta(t, 11.0, run.PerRoleset["rs1"].Score, 1e-9)
				assert.InDelta(t, 11.0/3.0, run.PerRoleset["rs2"].Score, 1e-9)
				assert.InDelta(t, 5.5, run.PerRoleset["rs3"].Score, 1e-9)
			},
		},
		{
			name: "all unmeasured fleet falls back to 20ms per request consistently",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "light", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "heavy", Labels: map[string]string{PDRoleSetIdentifier: "rs1"}}},
			},
			counts:      map[string]float64{"light": 1, "heavy": 40},
			throughputs: map[string]float64{"light": 0, "heavy": 0},
			freeGPU:     map[string]float64{"light": 50, "heavy": 50},
			check: func(t *testing.T, run pd.DecodeScoreRun) {
				assert.Equal(t, "light", run.PerRoleset["rs1"].Pod.Name)
				assert.InDelta(t, 40.0, run.PerRoleset["rs1"].Score, 1e-9)
				assert.InDelta(t, 820.0, run.MaxScore, 1e-9)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &pdRouter{decodePolicy: pd.ConductorDecodePolicy{}}
			ctx := &types.RoutingContext{RequestID: "test-conductor"}

			run := r.scoreDecodePods(
				ctx,
				tt.pods,
				40.0,
				4000.0,
				50.0,
				byPodKey(tt.pods, tt.counts),
				byPodKey(tt.pods, tt.throughputs),
				byPodKey(tt.pods, tt.freeGPU),
				r.decodePolicy,
			)
			tt.check(t, run)
		})
	}
}

func TestLoadImbalanceSelectDecodePod(t *testing.T) {
	tests := []struct {
		name                   string
		pods                   []*v1.Pod
		metricsMap             map[string]map[string]metrics.MetricValue
		expectTargetPod        string
		expectTargetInSet      []string
		expectMaxRequestCount  float64
		expectMaxThroughput    float64
		expectMaxFreeGPUUsage  float64
		expectPodRequestCounts map[string]float64
		expectPodThroughputs   map[string]float64
		expectPodFreeGpuUsage  map[string]float64
	}{
		{
			name: "no imbalance - balanced load",
			pods: []*v1.Pod{
				newPod("pod1", "1.1.1.1", true, map[string]string{
					"model.aibrix.ai/port":   "8000",
					constants.ModelLabelName: "test-model",
				}),
				newPod("pod2", "2.2.2.2", true, map[string]string{
					"model.aibrix.ai/port":   "8000",
					constants.ModelLabelName: "test-model",
				}),
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 7},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 120},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.6},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  7,
			expectMaxThroughput:    120,
			expectMaxFreeGPUUsage:  50,
			expectPodRequestCounts: map[string]float64{"pod1": 5, "pod2": 7},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 120},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 50, "pod2": 40},
		},
		{
			name: "request count imbalance - select pod with minimum requests",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 2},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.3},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 40},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 120},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.8},
				},
				"pod3": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 35},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 110},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.7},
				},
			},
			expectTargetPod:        "pod1",
			expectMaxRequestCount:  40,
			expectMaxThroughput:    120,
			expectMaxFreeGPUUsage:  70,
			expectPodRequestCounts: map[string]float64{"pod1": 2, "pod2": 40, "pod3": 35},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 120, "pod3": 110},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 70, "pod2": 20, "pod3": 30},
		},
		{
			// Throughput diff = 3000 - 50 = 2950 > aibrixDecodeMaxThroughputDiff (2048).
			// Request diff = 2, below aibrixDecodeMaxRequest (16), so request imbalance doesn't fire.
			// Throughput imbalance triggers: route to pod with minimum throughput (pod1).
			name: "throughput imbalance - route to min-throughput pod",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 10},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 50},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.4},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 12},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 3000},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
			},
			expectTargetPod:        "pod1",
			expectMaxRequestCount:  12,
			expectMaxThroughput:    3000,
			expectMaxFreeGPUUsage:  60,
			expectPodRequestCounts: map[string]float64{"pod1": 10, "pod2": 12},
			expectPodThroughputs:   map[string]float64{"pod1": 50, "pod2": 3000},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 60, "pod2": 50},
		},
		{
			// Throughput diff = 200 - 100 = 100, below aibrixDecodeMaxThroughputDiff (2048).
			// Request diff = 2, below aibrixDecodeMaxRequest (16).
			// Neither imbalance fires; scoreDecodePods handles fine-grained selection.
			name: "throughput imbalance below threshold - no routing decision",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 10},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.4},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 12},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 200},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  12,
			expectMaxThroughput:    200,
			expectMaxFreeGPUUsage:  60,
			expectPodRequestCounts: map[string]float64{"pod1": 10, "pod2": 12},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 200},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 60, "pod2": 50},
		},
		{
			// With request diff of 5 (below threshold of 32), no imbalance is detected.
			// scoreDecodePods will handle the routing using the collected metrics.
			name: "zero requests on one pod - below imbalance threshold, no routing decision",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 0},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.2},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 120},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.3},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  5,
			expectMaxThroughput:    120,
			expectMaxFreeGPUUsage:  80,
			expectPodRequestCounts: map[string]float64{"pod1": 0, "pod2": 5},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 120},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 80, "pod2": 70},
		},
		{
			// Single pod with unavailable metrics: no imbalance possible, returns nil.
			// Throughput and GPU metrics fall back to 0 but don't drive routing.
			name: "metrics error handling - default values",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				// Empty metrics map to trigger errors
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  1,
			expectMaxThroughput:    1,
			expectMaxFreeGPUUsage:  100,
			expectPodRequestCounts: map[string]float64{"pod1": 0},
			expectPodThroughputs:   map[string]float64{"pod1": 0},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 100},
		},
		{
			name: "high GPU usage - free GPU calculation",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.95},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 7},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 120},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 1.0},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  7,
			expectMaxThroughput:    120,
			expectMaxFreeGPUUsage:  5,
			expectPodRequestCounts: map[string]float64{"pod1": 5, "pod2": 7},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 120},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 5, "pod2": 0.1}, // Minimum 0.1 when <= 0
		},
		{
			name: "NaN KV usage - treated as a missing metric",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: math.NaN()},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.3},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  5,
			expectMaxThroughput:    100,
			expectMaxFreeGPUUsage:  100,
			expectPodRequestCounts: map[string]float64{"pod1": 5, "pod2": 5},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 100},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 100, "pod2": 70},
		},
		{
			name: "infinite KV usage - +Inf looks full and -Inf looks free",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: math.Inf(1)},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: math.Inf(-1)},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  5,
			expectMaxThroughput:    100,
			expectMaxFreeGPUUsage:  100,
			expectPodRequestCounts: map[string]float64{"pod1": 5, "pod2": 5},
			expectPodThroughputs:   map[string]float64{"pod1": 100, "pod2": 100},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 0.1, "pod2": 100},
		},
		{
			name: "NaN and infinite throughput - treated as missing metrics",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod3", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: math.NaN()},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: math.Inf(1)},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
				"pod3": {
					metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 5},
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: math.Inf(-1)},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  5,
			expectMaxThroughput:    1,
			expectMaxFreeGPUUsage:  50,
			expectPodRequestCounts: map[string]float64{"pod1": 5, "pod2": 5, "pod3": 5},
			expectPodThroughputs:   map[string]float64{"pod1": 0, "pod2": 0, "pod3": 0},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 50, "pod2": 50, "pod3": 50},
		},
		{
			// pod1 has 8 running at 2.0 req/s → score=4s
			// pod2 has 6 running at 0.3 req/s → score=20s
			// ratio = 20/4 = 5.0 > 1.5 threshold → route to pod1 (lowest score)
			// request diff = 2, well below the hard threshold of 16
			name: "drain rate imbalance - route to lowest time-to-drain pod",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:         &metrics.SimpleMetricValue{Value: 8},
					metrics.RealtimeRunningRequestsDrainRate1m: &metrics.SimpleMetricValue{Value: 2.0},
					metrics.AvgGenerationThroughputToksPerS:    &metrics.SimpleMetricValue{Value: 200},
					metrics.KVCacheUsagePerc:                   &metrics.SimpleMetricValue{Value: 0.3},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:         &metrics.SimpleMetricValue{Value: 6},
					metrics.RealtimeRunningRequestsDrainRate1m: &metrics.SimpleMetricValue{Value: 0.3},
					metrics.AvgGenerationThroughputToksPerS:    &metrics.SimpleMetricValue{Value: 30},
					metrics.KVCacheUsagePerc:                   &metrics.SimpleMetricValue{Value: 0.5},
				},
			},
			expectTargetPod:        "pod1",
			expectMaxRequestCount:  8,
			expectMaxThroughput:    200,
			expectMaxFreeGPUUsage:  70,
			expectPodRequestCounts: map[string]float64{"pod1": 8, "pod2": 6},
			expectPodThroughputs:   map[string]float64{"pod1": 200, "pod2": 30},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 70, "pod2": 50},
		},
		{
			// Both pods have balanced scores (ratio < 1.5) — no routing decision.
			// pod1: 8/2.0=4s, pod2: 6/1.5=4s → ratio=1.0
			name: "drain rate balanced - no routing decision",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:         &metrics.SimpleMetricValue{Value: 8},
					metrics.RealtimeRunningRequestsDrainRate1m: &metrics.SimpleMetricValue{Value: 2.0},
					metrics.AvgGenerationThroughputToksPerS:    &metrics.SimpleMetricValue{Value: 200},
					metrics.KVCacheUsagePerc:                   &metrics.SimpleMetricValue{Value: 0.3},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning:         &metrics.SimpleMetricValue{Value: 6},
					metrics.RealtimeRunningRequestsDrainRate1m: &metrics.SimpleMetricValue{Value: 1.5},
					metrics.AvgGenerationThroughputToksPerS:    &metrics.SimpleMetricValue{Value: 150},
					metrics.KVCacheUsagePerc:                   &metrics.SimpleMetricValue{Value: 0.4},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  8,
			expectMaxThroughput:    200,
			expectMaxFreeGPUUsage:  70,
			expectPodRequestCounts: map[string]float64{"pod1": 8, "pod2": 6},
			expectPodThroughputs:   map[string]float64{"pod1": 200, "pod2": 150},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 70, "pod2": 60},
		},
		{
			// Drain rate unavailable for pod2 (missing metric) → skip drain rate scoring entirely.
			name: "drain rate unavailable - skip scoring, no routing decision",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}}},
			},
			metricsMap: map[string]map[string]metrics.MetricValue{
				"pod1": {
					metrics.RealtimeNumRequestsRunning:         &metrics.SimpleMetricValue{Value: 8},
					metrics.RealtimeRunningRequestsDrainRate1m: &metrics.SimpleMetricValue{Value: 2.0},
					metrics.AvgGenerationThroughputToksPerS:    &metrics.SimpleMetricValue{Value: 200},
					metrics.KVCacheUsagePerc:                   &metrics.SimpleMetricValue{Value: 0.3},
				},
				"pod2": {
					metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 6},
					// RealtimeRunningRequestsDrainRate1m absent — unavailable
					metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 30},
					metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
				},
			},
			expectTargetPod:        "",
			expectMaxRequestCount:  8,
			expectMaxThroughput:    200,
			expectMaxFreeGPUUsage:  70,
			expectPodRequestCounts: map[string]float64{"pod1": 8, "pod2": 6},
			expectPodThroughputs:   map[string]float64{"pod1": 200, "pod2": 30},
			expectPodFreeGpuUsage:  map[string]float64{"pod1": 70, "pod2": 50},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create cache with test data
			cache := cache.NewWithPodsMetricsForTest(tt.pods, "test-model", tt.metricsMap)

			r := &pdRouter{
				cache: cache,
			}

			ctx := &types.RoutingContext{
				RequestID: "test-request",
				Model:     "test-model",
			}

			targetPod, maxRequestCount, maxThroughput, maxFreeGPUUsage, podRequestCounts, podThroughputs, podFreeGpuUsage := r.loadImbalanceSelectDecodePod(ctx, tt.pods)

			// Check target pod selection
			if tt.expectTargetPod != "" {
				assert.NotNil(t, targetPod, "target pod should not be nil")
				assert.Equal(t, tt.expectTargetPod, targetPod.Name, "target pod should match expected")
			} else if len(tt.expectTargetInSet) > 0 {
				assert.NotNil(t, targetPod, "target pod should not be nil")
				assert.Contains(t, tt.expectTargetInSet, targetPod.Name, "target pod should be one of the expected pods")
			} else {
				assert.Nil(t, targetPod, "target pod should be nil when no imbalance is detected")
			}

			// Check returned metrics
			assert.Equal(t, tt.expectMaxRequestCount, maxRequestCount, "max request count should match")
			assert.Equal(t, tt.expectMaxThroughput, maxThroughput, "max throughput should match")
			assert.Equal(t, tt.expectMaxFreeGPUUsage, maxFreeGPUUsage, "max free GPU usage should match")

			// Check pod metrics maps
			assert.Equal(t, byPodKey(tt.pods, tt.expectPodRequestCounts), podRequestCounts, "pod request counts should match")
			assert.Equal(t, byPodKey(tt.pods, tt.expectPodThroughputs), podThroughputs, "pod throughputs should match")
			assert.Equal(t, byPodKey(tt.pods, tt.expectPodFreeGpuUsage), podFreeGpuUsage, "pod free GPU usage should match")
		})
	}
}

// setKlogVerbosity raises klog's -v level for the duration of one test and restores
// the previous value in t.Cleanup. klog verbosity is process-wide state, so tests
// that use this helper must not run in parallel.
func setKlogVerbosity(t *testing.T, level string) {
	t.Helper()

	fs := flag.NewFlagSet("klog-verbosity", flag.ContinueOnError)
	klog.InitFlags(fs)
	vFlag := fs.Lookup("v")
	if vFlag == nil {
		t.Fatal("klog -v flag is not registered")
	}

	previous := vFlag.Value.String()
	if err := vFlag.Value.Set(level); err != nil {
		t.Fatalf("set klog verbosity to %s: %v", level, err)
	}
	t.Cleanup(func() {
		if err := vFlag.Value.Set(previous); err != nil {
			t.Errorf("restore klog verbosity to %s: %v", previous, err)
		}
	})
}

// TestScoreDecodePods_VerboseSummaryPopulated guards the V(4) fast path in
// scoreDecodePods: the per-pod score strings are built only when the decode_score_summary
// log is going to be written, so this checks they are still populated at -v=4.
func TestScoreDecodePods_VerboseSummaryPopulated(t *testing.T) {
	setKlogVerbosity(t, "4")

	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(io.Discard)
		klog.LogToStderr(true)
	})

	if !klog.V(4).Enabled() {
		t.Fatal("klog V(4) is not enabled after raising verbosity")
	}

	pods := []*v1.Pod{
		makePDPod("verbose-decode-1", "rs1", "decode", nil),
		makePDPod("verbose-decode-2", "rs1", "decode", nil),
		makePDPod("verbose-decode-3", "rs2", "decode", nil),
	}

	podMetrics := make(map[string]map[string]metrics.MetricValue, len(pods))
	podRequestCounts := make(map[string]float64, len(pods))
	podThroughputs := make(map[string]float64, len(pods))
	podFreeGPUUsage := make(map[string]float64, len(pods))
	for i, pod := range pods {
		requestCount := float64(i + 1)
		throughput := float64(512 + i*64)
		freeGPUUsage := float64(25 + i*10)

		podMetrics[pod.Name] = map[string]metrics.MetricValue{
			metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: requestCount},
			metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: throughput},
			metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.3},
		}
		podRequestCounts[pod.Name] = requestCount
		podThroughputs[pod.Name] = throughput
		podFreeGPUUsage[pod.Name] = freeGPUUsage
	}

	router := &pdRouter{cache: cache.NewWithPodsMetricsForTest(pods, "model", podMetrics)}
	ctx := types.NewRoutingContext(context.Background(), RouterPD, "model", "hello", "req-verbose-decode", "user")
	defer ctx.Delete()

	for _, pod := range pods {
		if !router.decodePodMetricsReady(ctx, pod) {
			t.Fatalf("decode pod %s should have ready metrics", pod.Name)
		}
	}

	run := router.scoreDecodePods(ctx, pods, 3, 640, 45,
		podRequestCounts, podThroughputs, podFreeGPUUsage, nil)
	klog.Flush()

	assert.NotEmpty(t, run.PerRoleset, "scoreDecodePods should pick one pod per roleset")

	out := logs.String()
	assert.Contains(t, out, "decode_score_summary")

	match := regexp.MustCompile(`scored="([^"]*)"`).FindStringSubmatch(out)
	if assert.NotNil(t, match, "decode_score_summary should carry a scored= field, got: %s", out) {
		assert.NotEmpty(t, match[1], "scored= must be populated when verbosity is 4")
		for _, pod := range pods {
			assert.Contains(t, match[1], pod.Name, "scored= should list every scored pod")
		}
	}
}

// newDecodeTokenLoadTestRouter is newTokenLoadTestRouter with the token_load
// decode policy and a prefill call that returns immediately.
func newDecodeTokenLoadTestRouter(t *testing.T) (*pdRouter, *pd.TokenLoadTracker) {
	t.Helper()
	gate := make(chan struct{})
	close(gate)
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{Transport: &gatedTransport{gate: gate}})
	r.prefillPolicy = pd.NewLeastRequestPrefillPolicy()
	r.decodePolicy = pd.TokenLoadDecodePolicy{}
	return r, tokenLoad
}

// TestPDRouter_DecodeTokenLoadSpreadsByPromptCost routes one long prompt and
// two short ones, with no engine metrics to tell the decode pods apart. The
// long prompt's KV lands on one decode pod, so token_load sends both short
// prompts to the other one; request counts alone would treat the long prompt
// like a short one.
func TestPDRouter_DecodeTokenLoadSpreadsByPromptCost(t *testing.T) {
	const (
		longBytes  = 40_000 // 10_000 tokens
		shortBytes = 400    // 100 tokens
	)
	decodePods := []*v1.Pod{
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
	}
	readyPods := append([]*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1")}, decodePods...)
	r, tokenLoad := newDecodeTokenLoadTestRouter(t)

	longReq := tokenLoadRequest(t, "long", longBytes)
	_, longDecode, err := r.filterPrefillDecodePods(longReq, readyPods)
	require.NoError(t, err)

	// The decode scores are the ledger itself: the pod holding the long prompt
	// scores its tokens, the other one scores zero and wins.
	run := r.scoreDecodePods(tokenLoadRequest(t, "probe", shortBytes), append([]*v1.Pod{}, decodePods...),
		1, 1, 1, map[string]float64{}, map[string]float64{}, map[string]float64{}, pd.TokenLoadDecodePolicy{})
	require.NoError(t, run.Err)
	assert.Equal(t, float64(longBytes/4), run.MaxScore)
	pick := run.PerRoleset["burst-rs"]
	assert.NotEqual(t, longDecode.Name, pick.Pod.Name)
	assert.Equal(t, float64(0), pick.Score)

	shortReqs := map[string]*types.RoutingContext{}
	for _, id := range []string{"short-0", "short-1"} {
		req := tokenLoadRequest(t, id, shortBytes)
		shortReqs[id] = req
		_, decode, err := r.filterPrefillDecodePods(req, readyPods)
		require.NoError(t, err)
		assert.NotEqualf(t, longDecode.Name, decode.Name, "%s must avoid the decode pod holding the long prompt", id)
	}

	assert.Equal(t, float64(longBytes/4), tokenLoad.GetDecodeLoad(burstPodKey(longDecode.Name)))
	other := decodePods[0].Name
	if other == longDecode.Name {
		other = decodePods[1].Name
	}
	assert.Equal(t, float64(2*shortBytes/4), tokenLoad.GetDecodeLoad(burstPodKey(other)))

	// Completion releases each request's decode charge. Completion carries the request's routing
	// context (as the gateway does), so the release matches the charge's TrackerKey.
	r.DoneRequestCount(longReq, longReq.RequestID, "token-load-model", 0)
	r.DoneRequestTrace(shortReqs["short-0"], shortReqs["short-0"].RequestID, "token-load-model", 0, 0, 0)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(burstPodKey(longDecode.Name)))
	assert.Equal(t, float64(shortBytes/4), tokenLoad.GetDecodeLoad(burstPodKey(other)), "short-1 has not completed yet")
	r.DoneRequestCount(shortReqs["short-1"], shortReqs["short-1"].RequestID, "token-load-model", 0)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(burstPodKey(other)))
}

// TestPDRouter_DecodeTokenLoadIgnoresColdStartScore checks that a decode pod
// without scraped metrics is scored from the ledger like any other. The
// cold-start score (1 + pending) is in the units of the metric-based
// policies; next to token counts it would make an unmeasured pod look almost
// free and draw every request.
func TestPDRouter_DecodeTokenLoadIgnoresColdStartScore(t *testing.T) {
	warm := burstPod("decode-warm", "decode", "127.0.0.100")
	cold := burstPod("decode-cold", "decode", "127.0.0.101")
	readyPods := []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), warm, cold}
	r, tokenLoad := newDecodeTokenLoadTestRouter(t)
	r.cache = cache.NewWithPodsMetricsForTest(readyPods, "token-load-model", map[string]map[string]metrics.MetricValue{
		warm.Name: {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
	})
	require.True(t, r.decodePodMetricsReady(tokenLoadRequest(t, "probe", 400), warm))
	require.False(t, r.decodePodMetricsReady(tokenLoadRequest(t, "probe", 400), cold))

	tokenLoad.AcquireDecodeWithTTL("earlier-warm", burstPodKey(warm.Name), 3000, 0)
	tokenLoad.AcquireDecodeWithTTL("earlier-cold", burstPodKey(cold.Name), 5000, 0)

	_, decode, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "next", 400), readyPods)
	require.NoError(t, err)
	assert.Equal(t, warm.Name, decode.Name, "the cold pod holds more tokens and must not win on a cold-start score")
}

// TestPDRouter_DecodeTokenLoadReleasedAfterRoute checks the charge outlives
// Route, which only covers selection and the prefill call, and is released
// by completion; and that a failed prefill leaves nothing charged.
func TestPDRouter_DecodeTokenLoadReleasedAfterRoute(t *testing.T) {
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	podList := &utils.PodArray{Pods: []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), decodePod}}
	decodeKey := utils.GeneratePodKey(decodePod.Namespace, decodePod.Name)

	r, tokenLoad := newDecodeTokenLoadTestRouter(t)
	okReq := tokenLoadRequest(t, "ok", 4000)
	_, err := r.Route(okReq, podList)
	require.NoError(t, err)
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(decodeKey), "the decode pod holds the KV until the request completes")
	r.DoneRequestCount(okReq, okReq.RequestID, "token-load-model", 0)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(decodeKey))

	failing, failingLoad := newTokenLoadTestRouter(t, &http.Client{Transport: failingTransport{}})
	failing.prefillPolicy = pd.NewLeastRequestPrefillPolicy()
	failing.decodePolicy = pd.TokenLoadDecodePolicy{}
	_, err = failing.Route(tokenLoadRequest(t, "doomed", 4000), podList)
	require.Error(t, err)
	assert.Equal(t, float64(0), failingLoad.GetDecodeLoad(decodeKey), "a failed prefill releases the decode charge")
}

// TestPDRouter_DecodeTokenLoadChargedOnlyForTokenLoadPolicy checks that the
// decode ledger is left alone under the default policy, and that
// routingConfig can switch a request to token_load.
func TestPDRouter_DecodeTokenLoadChargedOnlyForTokenLoadPolicy(t *testing.T) {
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	readyPods := []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), decodePod}
	decodeKey := utils.GeneratePodKey(decodePod.Namespace, decodePod.Name)

	r, tokenLoad := newDecodeTokenLoadTestRouter(t)
	r.decodePolicy = pd.LoadBalancingDecodePolicy{}

	_, _, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "load-balancing", 4000), readyPods)
	require.NoError(t, err)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(decodeKey), "load_balancing must not charge the decode ledger")

	routingConfig := json.RawMessage(fmt.Sprintf(`{"decodeScorePolicy":%q}`, pd.ScorePolicyTokenLoad))
	ctx := tokenLoadRequest(t, "via-routing-config", 4000)
	ctx.ConfigProfile = &types.ResolvedConfigProfile{
		RoutingConfig: routingConfig,
		Routing:       configprofiles.ParseRoutingConfig(routingConfig),
	}
	_, decodePol, err := r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, pd.DecodePolicyTokenLoad, decodePol.Name())

	_, _, err = r.filterPrefillDecodePods(ctx, readyPods)
	require.NoError(t, err)
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(decodeKey), "token_load selected through routingConfig charges the decode ledger")
}

// TestPDRouter_DecodeTokenLoadSkipsDecodeFastPath sets up the case the decode
// fast path gets wrong for token_load: the pod with the fewest running requests
// holds one long prompt, the other holds many short ones, and the request-count
// spread is above the default threshold of 16. The fast path picks the
// low-count pod; token_load must score both and pick the one holding fewer
// tokens. load_balancing keeps the fast path.
func TestPDRouter_DecodeTokenLoadSkipsDecodeFastPath(t *testing.T) {
	longPod := burstPod("decode-long", "decode", "127.0.0.100")
	shortPod := burstPod("decode-short", "decode", "127.0.0.101")
	decodePods := []*v1.Pod{longPod, shortPod}
	readyPods := append([]*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1")}, decodePods...)

	r, tokenLoad := newDecodeTokenLoadTestRouter(t)
	r.cache = cache.NewWithPodsMetricsForTest(readyPods, "token-load-model", map[string]map[string]metrics.MetricValue{
		longPod.Name:  {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
		shortPod.Name: {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 18}},
	})
	tokenLoad.AcquireDecodeWithTTL("one-long", burstPodKey(longPod.Name), 32_000, 0)
	tokenLoad.AcquireDecodeWithTTL("many-short", burstPodKey(shortPod.Name), 18*200, 0)

	fastPath, _, _, _, _, _, _ := r.loadImbalanceSelectDecodePod(tokenLoadRequest(t, "probe", 400), append([]*v1.Pod{}, decodePods...))
	require.NotNil(t, fastPath, "the fixture must trigger the request-count fast path")
	require.Equal(t, longPod.Name, fastPath.Name)

	_, decode, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "token-load", 400), readyPods)
	require.NoError(t, err)
	assert.Equal(t, shortPod.Name, decode.Name, "token_load must not be overridden by the request-count fast path")

	r.decodePolicy = pd.LoadBalancingDecodePolicy{}
	_, decode, err = r.filterPrefillDecodePods(tokenLoadRequest(t, "load-balancing", 400), readyPods)
	require.NoError(t, err)
	assert.Equal(t, longPod.Name, decode.Name, "load_balancing keeps the fast path")
}

// TestPDRouter_DecodeTokenLoadChargesPromptOnly checks the decode charge at the
// real default request cost: the prefill charge carries it, the decode charge
// does not.
func TestPDRouter_DecodeTokenLoadChargesPromptOnly(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	gate := make(chan struct{})
	close(gate)
	cfg := pd.TokenLoadConfig{KVWeight: 0.5, RequestCost: pd.DefaultTokenLoadRequestCost}
	r, tokenLoad := newTokenLoadTestRouterWithConfig(t, &http.Client{Transport: &gatedTransport{gate: gate}}, cfg)
	r.decodePolicy = pd.TokenLoadDecodePolicy{}

	_, _, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "req", 4000), []*v1.Pod{prefillPod, decodePod})
	require.NoError(t, err)
	_, kv := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(1000+pd.DefaultTokenLoadRequestCost), kv, "the prefill charge includes the request cost")
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(utils.GeneratePodKey(decodePod.Namespace, decodePod.Name)),
		"the decode charge is the prompt only")
}

// withDecodeTokenLoadOutputGrowth sets AIBRIX_DECODE_TOKEN_LOAD_OUTPUT_GROWTH for
// one test.
func withDecodeTokenLoadOutputGrowth(t *testing.T, on bool) {
	t.Helper()
	prev := aibrixDecodeTokenLoadOutputGrowth
	aibrixDecodeTokenLoadOutputGrowth = on
	t.Cleanup(func() { aibrixDecodeTokenLoadOutputGrowth = prev })
}

func TestDecodeTokenLoadRates(t *testing.T) {
	withDecodeTokenLoadOutputGrowth(t, true)
	throughputs := map[string]float64{"ns/a": 600, "ns/b": 200, "ns/cold": 0}
	counts := map[string]float64{"ns/a": 3, "ns/b": 4, "ns/cold": 2, "ns/idle": 0}

	rates := decodeTokenLoadRates(true, throughputs, counts)
	assert.Equal(t, 200.0, rates["ns/a"], "throughput / running requests")
	assert.Equal(t, 50.0, rates["ns/b"])
	assert.Equal(t, 125.0, rates["ns/cold"], "no throughput yet: mean of the measured pods")
	assert.Equal(t, 125.0, rates["ns/idle"], "no running requests: mean of the measured pods")

	assert.Nil(t, decodeTokenLoadRates(false, throughputs, counts), "only token_load uses the rates")
	assert.Nil(t, decodeTokenLoadRates(true, map[string]float64{}, counts), "nothing measured: prompt tokens only")

	withDecodeTokenLoadOutputGrowth(t, false)
	assert.Nil(t, decodeTokenLoadRates(true, throughputs, counts), "switched off")
}

// TestPDRouter_DecodeTokenLoadCountsGeneratedOutput routes against two decode
// pods whose prompt charges are close, where the request on one of them has
// been decoding longer. With output growth, the output it has generated since
// is counted and the other pod wins; without it, the smaller prompt charge
// wins.
func TestPDRouter_DecodeTokenLoadCountsGeneratedOutput(t *testing.T) {
	older := burstPod("decode-older", "decode", "127.0.0.100")
	newer := burstPod("decode-newer", "decode", "127.0.0.101")
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	readyPods := []*v1.Pod{prefillPod, older, newer}
	for _, pod := range readyPods {
		pod.Labels[constants.ModelLabelName] = "token-load-model"
	}

	route := func(t *testing.T, growth bool) string {
		withDecodeTokenLoadOutputGrowth(t, growth)
		r, tokenLoad := newDecodeTokenLoadTestRouter(t)
		// Both pods run one request and generate 2000 tokens/s: 2000 tokens/s per request.
		r.cache = cache.NewWithPodsMetricsForTest(readyPods, "token-load-model", map[string]map[string]metrics.MetricValue{
			older.Name: {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
			newer.Name: {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
		})
		cache.InitWithPodsModelMetrics(r.cache.(*cache.Store), map[string]map[string]metrics.MetricValue{
			older.Name: {metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 2000}},
			newer.Name: {metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 2000}},
		})
		tokenLoad.AcquireDecodeWithTTL("earlier", burstPodKey(older.Name), 1000, 0)
		// At least 400ms at 2000 tokens/s: 800 or more generated tokens.
		time.Sleep(400 * time.Millisecond)
		tokenLoad.AcquireDecodeWithTTL("later", burstPodKey(newer.Name), 1100, 0)

		_, decode, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "next", 400), readyPods)
		require.NoError(t, err)
		return decode.Name
	}

	assert.Equal(t, newer.Name, route(t, true), "the older request's generated output must count")
	assert.Equal(t, older.Name, route(t, false), "without growth, the smaller prompt charge wins")
}

// TestPDRouter_SharedTraceIDKeepsLoadAccountingIndependent is the regression test for #3586: two
// concurrent requests that share one client trace id (so routingCtx.RequestID is identical, as a
// retrying or fan-out client produces) must be tracked independently. Each gets its own charge,
// and completing each releases only its own, so both decode pods' counters return to zero. Keyed
// by RequestID the two would collide: the second charge would evict the first (AcquireDecode
// swaps on a repeated key), leaving one pod's counter permanently wrong.
func TestPDRouter_SharedTraceIDKeepsLoadAccountingIndependent(t *testing.T) {
	decodePods := []*v1.Pod{
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
	}
	readyPods := append([]*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1")}, decodePods...)
	r, tokenLoad := newDecodeTokenLoadTestRouter(t)

	// One 32-hex trace id, reused by both requests (what GetTraceID yields from a shared traceparent).
	const sharedTrace = "4bf92f3577b34da6a3ce929d0e0e4736"

	reqA := tokenLoadRequest(t, sharedTrace, 4000) // 1000 tokens
	_, decodeA, err := r.filterPrefillDecodePods(reqA, readyPods)
	require.NoError(t, err)

	reqB := tokenLoadRequest(t, sharedTrace, 4000) // same trace id
	_, decodeB, err := r.filterPrefillDecodePods(reqB, readyPods)
	require.NoError(t, err)

	// Same client trace id, but distinct internal tracker keys.
	require.Equal(t, sharedTrace, reqA.RequestID)
	require.Equal(t, sharedTrace, reqB.RequestID)
	require.NotEqual(t, reqA.TrackerKey(), reqB.TrackerKey())

	// Both charges are held independently: token-load spreads them to different decode pods,
	// each holding its own 1000 tokens (keyed by RequestID, the second would have evicted the first).
	require.NotEqual(t, decodeA.Name, decodeB.Name, "token-load should spread the two across pods")
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(burstPodKey(decodeA.Name)))
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(burstPodKey(decodeB.Name)))

	// Completing one request releases only its own charge.
	r.DoneRequestCount(reqA, reqA.RequestID, "token-load-model", 0)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(burstPodKey(decodeA.Name)))
	assert.Equal(t, float64(1000), tokenLoad.GetDecodeLoad(burstPodKey(decodeB.Name)),
		"the other request sharing the trace id must be unaffected")

	// Completing the second returns both pods' counters to zero.
	r.DoneRequestCount(reqB, reqB.RequestID, "token-load-model", 0)
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(burstPodKey(decodeA.Name)))
	assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(burstPodKey(decodeB.Name)))
}

func withDecodeTokenLoadCapacityAware(t *testing.T, on bool) {
	t.Helper()
	prev := aibrixDecodeTokenLoadCapacityAware
	aibrixDecodeTokenLoadCapacityAware = on
	t.Cleanup(func() { aibrixDecodeTokenLoadCapacityAware = prev })
}

// vllmCapacity is the cache_config_info labels of a vLLM pod with blocks × 16 tokens of KV.
func vllmCapacity(blocks string) map[string]metrics.MetricValue {
	return map[string]metrics.MetricValue{
		metrics.KVCacheNumGPUBlocks: &metrics.LabelValueMetricValue{Value: blocks},
		metrics.KVCacheBlockSize:    &metrics.LabelValueMetricValue{Value: "16"},
	}
}

func TestDecodeKVCapacities(t *testing.T) {
	small := burstPod("decode-small", "decode", "127.0.0.100")
	large := burstPod("decode-large", "decode", "127.0.0.101")
	sglang := burstPod("decode-sglang", "decode", "127.0.0.102")
	unknown := burstPod("decode-unknown", "decode", "127.0.0.103")
	broken := burstPod("decode-broken", "decode", "127.0.0.104")
	infinite := burstPod("decode-infinite", "decode", "127.0.0.105")
	pods := []*v1.Pod{small, large, sglang, unknown, broken, infinite}

	r, _ := newDecodeTokenLoadTestRouter(t)
	r.cache = cache.NewWithPodsMetricsForTest(pods, "token-load-model", map[string]map[string]metrics.MetricValue{
		small.Name:  vllmCapacity("6250"),  // 100k tokens
		large.Name:  vllmCapacity("12500"), // 200k tokens
		sglang.Name: {metrics.KVCacheCapacityTokens: &metrics.SimpleMetricValue{Value: 300_000}},
		// vLLM reports "None" before the engine has allocated its blocks.
		broken.Name: vllmCapacity("None"),
		// The Prometheus text format accepts +Inf as a gauge value.
		infinite.Name: {metrics.KVCacheCapacityTokens: &metrics.SimpleMetricValue{Value: math.Inf(1)}},
	})

	t.Run("factors scale to the mean capacity", func(t *testing.T) {
		withDecodeTokenLoadCapacityAware(t, true)
		factors := r.decodeKVCapacities(true, pods)
		require.Len(t, factors, len(pods))
		// Mean of the known capacities: (100k + 200k + 300k) / 3 = 200k.
		assert.InDelta(t, 2.0, factors[burstPodKey(small.Name)], 1e-9)
		assert.InDelta(t, 1.0, factors[burstPodKey(large.Name)], 1e-9)
		assert.InDelta(t, 2.0/3, factors[burstPodKey(sglang.Name)], 1e-9)
		assert.Equal(t, 1.0, factors[burstPodKey(unknown.Name)], "an unknown capacity counts as the mean")
		assert.Equal(t, 1.0, factors[burstPodKey(broken.Name)], "an unparsable capacity counts as the mean")
		assert.Equal(t, 1.0, factors[burstPodKey(infinite.Name)], "an infinite capacity counts as the mean")
	})

	t.Run("no scaling", func(t *testing.T) {
		withDecodeTokenLoadCapacityAware(t, true)
		assert.Nil(t, r.decodeKVCapacities(false, pods), "only token_load is scaled")
		assert.Nil(t, r.decodeKVCapacities(true, []*v1.Pod{unknown, broken, infinite}), "no candidate reports a capacity")
		withDecodeTokenLoadCapacityAware(t, false)
		assert.Nil(t, r.decodeKVCapacities(true, pods), "switch off")
	})
}

// Two decode pods hold close token loads, but one has half the KV of the
// other. Scaled by capacity, the request goes to the larger pod, which is
// less full; with the switch off, the smaller token count wins.
func TestPDRouter_DecodeTokenLoadScalesByCapacity(t *testing.T) {
	small := burstPod("decode-small", "decode", "127.0.0.100")
	large := burstPod("decode-large", "decode", "127.0.0.101")
	readyPods := []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), small, large}
	for _, pod := range readyPods {
		pod.Labels[constants.ModelLabelName] = "token-load-model"
	}

	route := func(t *testing.T, capacityAware bool) string {
		withDecodeTokenLoadCapacityAware(t, capacityAware)
		r, tokenLoad := newDecodeTokenLoadTestRouter(t)
		r.cache = cache.NewWithPodsMetricsForTest(readyPods, "token-load-model", map[string]map[string]metrics.MetricValue{
			small.Name: vllmCapacity("6250"),  // 100k tokens, 60% full
			large.Name: vllmCapacity("12500"), // 200k tokens, 40% full
		})
		tokenLoad.AcquireDecodeWithTTL("on-small", burstPodKey(small.Name), 60_000, 0)
		tokenLoad.AcquireDecodeWithTTL("on-large", burstPodKey(large.Name), 80_000, 0)

		_, decode, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "next", 400), readyPods)
		require.NoError(t, err)
		return decode.Name
	}

	assert.Equal(t, large.Name, route(t, true), "the larger pod is less full")
	assert.Equal(t, small.Name, route(t, false), "without capacities, the smaller token count wins")
}

// With equal capacities the scaled scores are the token scores themselves.
func TestPDRouter_DecodeTokenLoadEqualCapacitiesUnchanged(t *testing.T) {
	a := burstPod("decode-a", "decode", "127.0.0.100")
	b := burstPod("decode-b", "decode", "127.0.0.101")
	pods := []*v1.Pod{a, b}

	scores := func(t *testing.T, capacityAware bool) map[string]float64 {
		withDecodeTokenLoadCapacityAware(t, capacityAware)
		r, tokenLoad := newDecodeTokenLoadTestRouter(t)
		r.cache = cache.NewWithPodsMetricsForTest(pods, "token-load-model", map[string]map[string]metrics.MetricValue{
			a.Name: vllmCapacity("10000"),
			b.Name: vllmCapacity("10000"),
		})
		tokenLoad.AcquireDecodeWithTTL("on-a", burstPodKey(a.Name), 1234, 0)
		run := r.scoreDecodePods(tokenLoadRequest(t, "probe", 400), append([]*v1.Pod{}, pods...),
			1, 1, 1, map[string]float64{}, map[string]float64{}, map[string]float64{}, nil)
		require.NoError(t, run.Err)
		return map[string]float64{"max": run.MaxScore, "pick": run.PerRoleset["burst-rs"].Score}
	}

	assert.Equal(t, scores(t, false), scores(t, true))
}

// fakeSharedLedgerCache is a test cache whose other gateway replicas hold the
// decode ledger in remote.
type fakeSharedLedgerCache struct {
	*cache.Store
	available bool
	remote    map[string]cache.RemoteDecodeLoad

	mu              sync.Mutex
	provider        cache.DecodeLedgerProvider
	notified        []string
	reads           int
	ledgerOnlyReads int
}

func (f *fakeSharedLedgerCache) SharedDecodeLedgerAvailable() bool { return f.available }

func (f *fakeSharedLedgerCache) PublishDecodeLedger(provider cache.DecodeLedgerProvider) func(string) {
	f.provider = provider
	return func(podKey string) {
		f.mu.Lock()
		f.notified = append(f.notified, podKey)
		f.mu.Unlock()
	}
}

func (f *fakeSharedLedgerCache) GetPodsRunningRequestsAndDecodeLedger(pods []*v1.Pod) (map[string]int64, map[string]cache.RemoteDecodeLoad, error) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	counts, err := f.GetPodsRunningRequests(pods)
	return counts, f.remote, err
}

func (f *fakeSharedLedgerCache) GetPodsDecodeLedger(_ []*v1.Pod) map[string]cache.RemoteDecodeLoad {
	f.mu.Lock()
	f.ledgerOnlyReads++
	remote := f.remote
	f.mu.Unlock()
	return remote
}

func withTokenLoadSharedLedger(t *testing.T, on bool) {
	t.Helper()
	prev := aibrixTokenLoadSharedLedger
	aibrixTokenLoadSharedLedger = on
	t.Cleanup(func() { aibrixTokenLoadSharedLedger = prev })
}

// With the ledger shared, token_load adds what the other replicas hold on each
// decode pod to this replica's own charges: here this replica has charged
// decode-0 and another replica has charged more to decode-1, so the request
// goes to decode-0. With the ledger local, it goes to decode-1.
func TestPDRouter_DecodeTokenLoadAddsRemoteLedger(t *testing.T) {
	decode0 := burstPod("decode-0", "decode", "127.0.0.100")
	decode1 := burstPod("decode-1", "decode", "127.0.0.101")
	readyPods := []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), decode0, decode1}

	route := func(t *testing.T, shared bool) (string, *fakeSharedLedgerCache) {
		withTokenLoadSharedLedger(t, true)
		r, tokenLoad := newDecodeTokenLoadTestRouter(t)
		fake := &fakeSharedLedgerCache{
			Store:     r.cache.(*cache.Store),
			available: shared,
			remote:    map[string]cache.RemoteDecodeLoad{burstPodKey(decode1.Name): {Tokens: 5000}},
		}
		r.cache = fake
		r.shareDecodeLedger()
		tokenLoad.AcquireDecodeWithTTL("local", burstPodKey(decode0.Name), 1000, 0)

		_, decode, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "next", 400), readyPods)
		require.NoError(t, err)
		return decode.Name, fake
	}

	picked, fake := route(t, true)
	assert.Equal(t, decode0.Name, picked, "decode-1 carries 5000 tokens charged by another replica")
	assert.Equal(t, 1, fake.reads, "without a snapshot, the remote ledger is read with the running-request counts")
	assert.Zero(t, fake.ledgerOnlyReads)

	picked, fake = route(t, false)
	assert.Equal(t, decode1.Name, picked, "with a local ledger only this replica's charge on decode-0 counts")
	assert.Zero(t, fake.reads)
	assert.Zero(t, fake.ledgerOnlyReads)
}

// When the routing decision already holds a populated RunningRequests snapshot
// covering the decode pods (e.g. from narrowToInflightCapacity), token_load
// reuses those cached counts and calls GetPodsDecodeLedger instead of
// re-reading running-request hashes. When the snapshot does not cover all
// decode pods, it falls back to the combined single-RTT read.
func TestPDRouter_DecodeTokenLoadReusesSnapshotWithLedgerOnlyRead(t *testing.T) {
	decode0 := burstPod("decode-0", "decode", "127.0.0.100")
	decode1 := burstPod("decode-1", "decode", "127.0.0.101")
	readyPods := []*v1.Pod{burstPod("prefill-0", "prefill", "127.0.0.1"), decode0, decode1}
	decodePods := []*v1.Pod{decode0, decode1}

	newRouter := func(t *testing.T) (*pdRouter, *pd.TokenLoadTracker, *fakeSharedLedgerCache) {
		t.Helper()
		withTokenLoadSharedLedger(t, true)
		r, tokenLoad := newDecodeTokenLoadTestRouter(t)
		fake := &fakeSharedLedgerCache{
			Store:     r.cache.(*cache.Store),
			available: true,
			remote:    map[string]cache.RemoteDecodeLoad{burstPodKey(decode1.Name): {Tokens: 5000}},
		}
		r.cache = fake
		r.shareDecodeLedger()
		return r, tokenLoad, fake
	}

	t.Run("snapshot hit uses ledger-only read", func(t *testing.T) {
		r, tokenLoad, fake := newRouter(t)
		tokenLoad.AcquireDecodeWithTTL("local", burstPodKey(decode0.Name), 1000, 0)

		ctx := tokenLoadRequest(t, "snap-hit", 400)
		ctx.StartRunningRequestsSnapshot()
		defer ctx.StopRunningRequestsSnapshot()
		_, err := ctx.RunningRequests(readyPods, func([]*v1.Pod) (map[string]int64, error) {
			return map[string]int64{
				burstPodKey("prefill-0"):  0,
				burstPodKey(decode0.Name): 7,
				burstPodKey(decode1.Name): 11,
			}, nil
		})
		require.NoError(t, err)

		_, picked, err := r.filterPrefillDecodePods(ctx, readyPods)
		require.NoError(t, err)
		assert.Equal(t, decode0.Name, picked.Name, "remote decode ledger on decode-1 must still steer traffic to decode-0")
		assert.Zero(t, fake.reads, "snapshot hit must not call combined GetPodsRunningRequestsAndDecodeLedger")
		assert.Equal(t, 1, fake.ledgerOnlyReads, "snapshot hit must call ledger-only GetPodsDecodeLedger")
	})

	t.Run("snapshot hit preserves cached counts when ledger-only read degrades to nil", func(t *testing.T) {
		r, _, fake := newRouter(t)
		fake.remote = nil

		ctx := tokenLoadRequest(t, "snap-hit-nil-ledger", 400)
		ctx.StartRunningRequestsSnapshot()
		defer ctx.StopRunningRequestsSnapshot()
		_, err := ctx.RunningRequests(decodePods, func([]*v1.Pod) (map[string]int64, error) {
			return map[string]int64{
				burstPodKey(decode0.Name): 7,
				burstPodKey(decode1.Name): 11,
			}, nil
		})
		require.NoError(t, err)

		var remote map[string]cache.RemoteDecodeLoad
		counts, err := r.decodeRunningRequests(ctx, decodePods, &remote)
		require.NoError(t, err)
		assert.Equal(t, int64(7), counts[burstPodKey(decode0.Name)])
		assert.Equal(t, int64(11), counts[burstPodKey(decode1.Name)])
		assert.Nil(t, remote)
		assert.Zero(t, fake.reads)
		assert.Equal(t, 1, fake.ledgerOnlyReads)
	})

	t.Run("snapshot miss falls back to combined single-RTT read", func(t *testing.T) {
		r, tokenLoad, fake := newRouter(t)
		tokenLoad.AcquireDecodeWithTTL("local", burstPodKey(decode0.Name), 1000, 0)

		ctx := tokenLoadRequest(t, "snap-miss", 400)
		ctx.StartRunningRequestsSnapshot()
		defer ctx.StopRunningRequestsSnapshot()
		// Populate snapshot for decode-0 only, leaving decode-1 uncovered.
		_, err := ctx.RunningRequests([]*v1.Pod{decode0}, func([]*v1.Pod) (map[string]int64, error) {
			return map[string]int64{burstPodKey(decode0.Name): 3}, nil
		})
		require.NoError(t, err)

		_, picked, err := r.filterPrefillDecodePods(ctx, readyPods)
		require.NoError(t, err)
		assert.Equal(t, decode0.Name, picked.Name)
		assert.Equal(t, 1, fake.reads, "partial snapshot miss must fall back to combined single-RTT read")
		assert.Zero(t, fake.ledgerOnlyReads)
	})
}

// Policies other than token_load don't read the remote ledger.
func TestPDRouter_SharedLedgerReadOnlyForTokenLoad(t *testing.T) {
	withTokenLoadSharedLedger(t, true)
	readyPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
	}
	r, _ := newDecodeTokenLoadTestRouter(t)
	r.decodePolicy = pd.LeastRequestDecodePolicy{}
	fake := &fakeSharedLedgerCache{Store: r.cache.(*cache.Store), available: true}
	r.cache = fake
	r.shareDecodeLedger()

	_, _, err := r.filterPrefillDecodePods(tokenLoadRequest(t, "next", 400), readyPods)
	require.NoError(t, err)
	assert.Zero(t, fake.reads)
}

// decodeTokenLoad adds the remote charges, and their estimated output at the
// pod's per-request rate, to the local ledger.
func TestPDRouter_DecodeTokenLoadRemoteGrowth(t *testing.T) {
	r, tokenLoad := newDecodeTokenLoadTestRouter(t)
	pod := burstPodKey("decode-0")
	tokenLoad.AcquireDecodeWithTTL("local", pod, 1000, 0)
	remote := map[string]cache.RemoteDecodeLoad{pod: {Tokens: 300, Elapsed: 10}}

	assert.Equal(t, 1300.0, r.decodeTokenLoad(pod, 0, remote), "no rate: no growth")
	assert.InDelta(t, 1300.0+50*10, r.decodeTokenLoad(pod, 50, remote), 50*0.5,
		"50 tokens/s for 10 s of remote charges, plus a negligible local growth")
	assert.InDelta(t, 1000.0, r.decodeTokenLoad(pod, 50, nil), 50*0.5, "no remote ledger: local only")
	assert.InDelta(t, 1000.0, r.decodeTokenLoad(burstPodKey("decode-0"), 50, map[string]cache.RemoteDecodeLoad{}), 50*0.5)
}

// shareDecodeLedger publishes the ledger and reads the others' only when the
// flag is on and the cache can share it.
func TestPDRouter_ShareDecodeLedger(t *testing.T) {
	cases := []struct {
		name      string
		flag      bool
		available bool
		shared    bool
	}{
		{"on and available", true, true, true},
		{"flag off", false, true, false},
		{"no redis", true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTokenLoadSharedLedger(t, tc.flag)
			r, tokenLoad := newDecodeTokenLoadTestRouter(t)
			fake := &fakeSharedLedgerCache{Store: r.cache.(*cache.Store), available: tc.available}
			r.cache = fake
			r.shareDecodeLedger()

			tokenLoad.AcquireDecodeWithTTL("req", "ns/decode-0", 100, 0)
			if !tc.shared {
				assert.Nil(t, r.sharedDecodeLedger)
				assert.Empty(t, fake.notified)
				return
			}
			assert.NotNil(t, r.sharedDecodeLedger)
			assert.Equal(t, []string{"ns/decode-0"}, fake.notified)
			require.NotNil(t, fake.provider)
			state := fake.provider("ns/decode-0")
			assert.Equal(t, 100.0, state.Tokens)
			assert.EqualValues(t, 1, state.Charges)
			assert.Greater(t, state.SumChargedAt, 0.0)
		})
	}

	t.Run("cache without sharing", func(t *testing.T) {
		withTokenLoadSharedLedger(t, true)
		r, _ := newDecodeTokenLoadTestRouter(t)
		r.shareDecodeLedger()
		assert.Nil(t, r.sharedDecodeLedger, "the plain test store has no Redis")
	})
}

// TestPDDecodeScoring_SameNamedPodsInTwoNamespaces checks that decode request counts
// collected for one pod are not applied to a same-named pod in another namespace.
func TestPDDecodeScoring_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPDPod("team-a", "10.0.0.1", "rs-a")
	teamB := sameNamedPDPod("team-b", "10.0.0.2", "rs-b")
	pods := []*v1.Pod{teamB, teamA}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"worker-0": {
			metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 0},
			metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
			metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
		},
	})

	pending := pd.NewPendingDecodeTracker()
	for i := 0; i < 10; i++ {
		pending.AddPendingDecode(fmt.Sprintf("req-%d", i), utils.GeneratePodKey(teamB.Namespace, teamB.Name))
	}
	r := &pdRouter{cache: c, pendingDecodeTracker: pending}
	ctx := &types.RoutingContext{RequestID: "test-request", Model: "m1"}

	_, maxRequestCount, maxThroughput, maxFreeGPUUsage, podRequestCounts, podThroughputs, podFreeGpuUsage :=
		r.loadImbalanceSelectDecodePod(ctx, pods)
	run := r.scoreDecodePods(ctx, pods, maxRequestCount, maxThroughput, maxFreeGPUUsage,
		podRequestCounts, podThroughputs, podFreeGpuUsage, pd.LeastRequestDecodePolicy{})
	require.NoError(t, run.Err)
	require.Contains(t, run.PerRoleset, "rs-a")
	require.Contains(t, run.PerRoleset, "rs-b")
	assert.Equal(t, 0.0, run.PerRoleset["rs-a"].Score, "team-a/worker-0 has no requests")
	assert.Equal(t, 10.0, run.PerRoleset["rs-b"].Score, "team-b/worker-0 has 10 pending decodes")
}

func TestPDDecodeScoring_LoRAUsesBaseModelMetrics(t *testing.T) {
	pod := sameNamedPDPod("default", "10.0.0.1", "rs-a")
	pods := []*v1.Pod{pod}
	c := cache.NewWithPodsMetricsForTest(pods, "base-model", map[string]map[string]metrics.MetricValue{
		"worker-0": {
			metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 0},
			metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 250},
			metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.8},
		},
	})

	r := &pdRouter{cache: c, pendingDecodeTracker: pd.NewPendingDecodeTracker()}
	ctx := &types.RoutingContext{RequestID: "req-lora-pd", Model: "sql-lora", BaseModel: "base-model"}

	_, _, _, _, _, podThroughputs, podFreeGpuUsage := r.loadImbalanceSelectDecodePod(ctx, pods)
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	assert.InDelta(t, 250.0, podThroughputs[podKey], 1e-9)
	assert.InDelta(t, 20.0, podFreeGpuUsage[podKey], 1e-9)
}
