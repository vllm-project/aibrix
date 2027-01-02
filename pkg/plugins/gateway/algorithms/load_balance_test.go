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

package routingalgorithms

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMain(m *testing.M) {
	// Test caches stamp every Ready pod routable at the moment it is added, which would put every
	// load-balance test inside the capacity warm-up and replace its capacities with 1.0. The
	// tests that cover the warm-up turn it back on (see withCapacityWarmup), and
	// TestLoadLoadBalanceCapacityWarmup pins the production default.
	loadBalanceCapacityWarmup = 0
	// The load-balance tests state their expected scores as load / capacity. The production
	// score divides by capacity^2; TestLoadBalanceCapacityExponent covers that and pins the
	// default.
	loadBalanceCapacityExponent = 1
	os.Exit(m.Run())
}

func makeLBPod(name, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      ip,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func TestLoadBalanceRoute_SelectsLowestEffectiveLoad(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
		makeLBPod("p3", "3.3.3.3"),
	}
	// Capacity is relative tokens/sec.
	// p1: 2 running / 1 = 2.0
	// p2: 4 running / 2 = 2.0
	// p3: 1 running / 1 = 1.0 — should win
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 4},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
		},
		"p3": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 1},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "3.3.3.3:8000", target)
}

// throughput is a deprecated alias for load-balance: it must follow current load, not the average
// request size the standalone router scored, and the caller must still see the name they sent.
func TestThroughputRoutesAsLoadBalance(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
	// p1 is busy with small requests, which is the pod the old score preferred.
	busy, idle := lbPodMetrics(20, 0, 0), lbPodMetrics(1, 0, 0)
	busy[metrics.AvgPromptToksPerReq] = &metrics.SimpleMetricValue{Value: 1}
	busy[metrics.AvgGenerationToksPerReq] = &metrics.SimpleMetricValue{Value: 1}
	idle[metrics.AvgPromptToksPerReq] = &metrics.SimpleMetricValue{Value: 1000}
	idle[metrics.AvgGenerationToksPerReq] = &metrics.SimpleMetricValue{Value: 1000}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{"p1": busy, "p2": idle})
	rm := NewRouterManagerWithCache(c)
	rm.Init()

	for _, tt := range []struct {
		name         string
		blendWeight  int
		wantResolved string
	}{
		{"auto-blend on", 1, "throughput,load-balance:1,least-request-top-k:1"},
		{"auto-blend off", 0, "throughput"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withAutoBlendWeights(t, tt.blendWeight, 1)
			algorithm, ok := rm.Validate("throughput")
			require.True(t, ok)
			ctx := types.NewRoutingContext(context.Background(), algorithm, "m1", "input", "req1", "")
			router, err := rm.Select(ctx)
			require.NoError(t, err)
			target, err := router.Route(ctx, podsFromCache(c))
			require.NoError(t, err)

			assert.Equal(t, "2.2.2.2:8000", target)
			assert.Equal(t, RouterThroughput, ctx.Algorithm)
			assert.Equal(t, tt.wantResolved, ctx.ResolvedStrategy)
			assert.True(t, candidateStageApplies(ctx))
		})
	}
}

func TestLoadBalanceRoute_FallsBackToUniformCapacityWhenNoTokenRate(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
		makeLBPod("p3", "3.3.3.3"),
	}
	// No token-rate metrics — capacity defaults to 1.0, so score = running requests
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 5}},
		"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 2}},
		"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 8}},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

func TestLoadBalanceRoute_NoPods(t *testing.T) {
	c := cache.NewWithPodsMetricsForTest([]*v1.Pod{}, "m1", nil)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	_, err := r.Route(ctx, podsFromCache(c))
	assert.Error(t, err)
}

func TestLoadBalanceRoute_TiesBrokenRandomly(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	// Both have identical score: 2 running / 2 tokens-per-sec = 1.0
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
		target, err := r.Route(ctx, podsFromCache(c))
		assert.NoError(t, err)
		seen[target] = true
	}
	assert.Contains(t, seen, "1.1.1.1:8000", "p1 should be selected at least once")
	assert.Contains(t, seen, "2.2.2.2:8000", "p2 should be selected at least once")
}

func TestLoadBalanceRoute_TiesBrokenByLeastKvCache(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	// Identical score (same running, capacity and GPU KV usage — the score ignores CPU cache), so
	// the tie is broken by combined GPU+CPU KV-cache usage instead of randomly. p2 has less CPU
	// cache pressure.
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
			metrics.KVCacheUsagePerc:                         &metrics.SimpleMetricValue{Value: 0.3},
			metrics.CPUCacheUsagePerc:                        &metrics.SimpleMetricValue{Value: 0.5},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
			metrics.KVCacheUsagePerc:                         &metrics.SimpleMetricValue{Value: 0.3},
			metrics.CPUCacheUsagePerc:                        &metrics.SimpleMetricValue{Value: 0.1},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	for i := 0; i < 20; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
		target, err := r.Route(ctx, podsFromCache(c))
		assert.NoError(t, err)
		assert.Equal(t, "2.2.2.2:8000", target, "p2 should always win the tie via lower KV-cache usage")
	}
}

func TestLoadBalanceRoute_ZeroTokenRateFallsBackToUniform(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	// A token rate of 0 should be treated as unavailable and fall back to capacity 1.0
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 3},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 0},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 1},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 0},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

func TestLoadBalanceRoute_NoMetricsTreatedAsZeroRequests(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	// p1 has metrics, p2 has none — p2 defaults to 0 running requests → lowest score
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 5}},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

func TestLoadBalanceRoute_HeterogeneousGPUs(t *testing.T) {
	// Simulate a fast GPU (p1) and a slow GPU (p2).
	// p1 generates 4 (relative) tokens/s with 8 in-flight → score 2.0
	// p2 generates 1 (relative) tokens/s with 3 in-flight → score 3.0
	// p1 should win despite having more requests because it drains faster.
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 8},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 4},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 3},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "1.1.1.1:8000", target, "faster GPU should win even with more in-flight requests")
}

func TestLoadBalanceScoreAll_ReturnsScoreForEachPod(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("p1", "1.1.1.1"),
		makeLBPod("p2", "2.2.2.2"),
	}
	podMetrics := map[string]map[string]metrics.MetricValue{
		"p1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 4},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 2},
		},
		"p2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 6},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 3},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	scores, scored, err := r.ScoreAll(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Len(t, scores, 2)
	assert.Len(t, scored, 2)
	for _, s := range scored {
		assert.True(t, s)
	}
	// Both pods have score 2.0 (4/2 and 6/3)
	for _, s := range scores {
		assert.InDelta(t, 2.0, s, 0.0001)
	}
}

func TestLoadBalancePolarity(t *testing.T) {
	r := &loadBalanceRouter{}
	assert.Equal(t, types.PolarityLeast, r.Polarity())
}

// TestLoadBalanceRoute_LoadImbalanceGateRestrictsCandidates verifies the load-imbalance gate
// (moved here from the prefix-cache routers) narrows the candidate set to the least-loaded
// pods by raw running-request count *before* scoring runs. The busy pod is given a token rate so
// high that, absent the gate, it would win on score despite having far more in-flight requests —
// proving the gate actually excludes it rather than the score coincidentally avoiding it.
//
// The gate itself is applied by the gateway centrally (see gateway.go's selectTargetPod), not
// by Route() anymore, so this test applies it explicitly first to mirror that call site.
func TestLoadBalanceRoute_LoadImbalanceGateRestrictsCandidates(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("light-1", "1.1.1.1"),
		makeLBPod("light-2", "2.2.2.2"),
		makeLBPod("light-3", "3.3.3.3"),
		makeLBPod("busy", "4.4.4.4"),
	}
	// meanOfOthers (excluding busy) = (2+2+2)/3 = 2.0; gate fires since 20 > 2.0*(2.0+1)=6.0
	// AND 20-2=18 >= 8. Without the gate, busy's huge token rate (20/1000=0.02) would beat
	// the light pods' score (2/1=2.0) on pure ScoreAll.
	podMetrics := map[string]map[string]metrics.MetricValue{
		"light-1": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
		"light-2": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
		"light-3": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
		"busy": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 20},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1000},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	gated := ApplyLoadImbalanceGate(ctx, c, pods)
	target, err := r.Route(ctx, &utils.PodArray{Pods: gated})
	assert.NoError(t, err)
	assert.NotEqual(t, "4.4.4.4:8000", target, "gate should exclude the busy pod even though it scores lowest")
	assert.Contains(t, []string{"1.1.1.1:8000", "2.2.2.2:8000", "3.3.3.3:8000"}, target)
}

// Two-replica clusters skip the relative factor check (it never holds for n=2 with
// factor=2) and fire on the absolute gap alone, so a hot pod still sheds to the idle replica.
func TestLoadBalanceRoute_TwoPodLoadImbalanceGateRestrictsToIdle(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("idle", "1.1.1.1"),
		makeLBPod("busy", "2.2.2.2"),
	}
	// gap=18 >= minGap=8. Without the n=2 special case the factor check is
	// 20 <= 2*(11+1)=24 and the gate never fires; busy's token rate would then
	// win on score (20/1000=0.02 vs idle 2/1=2.0).
	podMetrics := map[string]map[string]metrics.MetricValue{
		"idle": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1},
		},
		"busy": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 20},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 1000},
		},
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	gated := ApplyLoadImbalanceGate(ctx, c, pods)
	target, err := r.Route(ctx, &utils.PodArray{Pods: gated})
	assert.NoError(t, err)
	assert.Equal(t, "1.1.1.1:8000", target, "gate should restrict to the idle replica")
}

// lbPodMetrics builds a pod's metric set. capacity/kvUsage <= 0 are left unset (unreported).
func lbPodMetrics(running, capacity, kvUsage float64) map[string]metrics.MetricValue {
	m := map[string]metrics.MetricValue{
		metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: running},
	}
	if capacity > 0 {
		m[metrics.RealtimeOutputTokensPerRequestSecondEWMA] = &metrics.SimpleMetricValue{Value: capacity}
	}
	if kvUsage > 0 {
		m[metrics.KVCacheUsagePerc] = &metrics.SimpleMetricValue{Value: kvUsage}
	}
	return m
}

// TestLoadBalanceScoreAll_HeterogeneousExample checks the documented B40/A100/H20 example
// end to end: score = running / (tokens per request-second)² × (1 + 2(1−kvFree)²), lowest wins.
func TestLoadBalanceScoreAll_HeterogeneousExample(t *testing.T) {
	pods := []*v1.Pod{
		makeLBPod("b40", "1.1.1.1"),
		makeLBPod("a100", "2.2.2.2"),
		makeLBPod("h20", "3.3.3.3"),
	}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"b40":  lbPodMetrics(30, 60, 0.50), // 30/60² × (1+2·0.50²) = 0.0125
		"a100": lbPodMetrics(20, 40, 0.70), // 20/40² × (1+2·0.70²) = 0.0248
		"h20":  lbPodMetrics(25, 30, 0.40), // 25/30² × (1+2·0.40²) = 0.0367
	})
	withCapacityExponent(t, loadBalanceCapacityExponentDefault)
	r := &loadBalanceRouter{cache: c}

	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	// Pod order is not stable across podsFromCache calls, so pair scores with the same list.
	podList := podsFromCache(c)
	scores, _, err := r.ScoreAll(ctx, podList)
	assert.NoError(t, err)
	byName := map[string]float64{}
	for i, pod := range podList.All() {
		byName[pod.Name] = scores[i]
	}
	assert.InDelta(t, 0.0125, byName["b40"], 1e-6)
	assert.InDelta(t, 0.02475, byName["a100"], 1e-6)
	assert.InDelta(t, 0.036667, byName["h20"], 1e-6)

	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "1.1.1.1:8000", target)
}

func TestLoadBalanceScore(t *testing.T) {
	critical := loadBalanceKVCriticalFree
	tests := []struct {
		name     string
		load     float64
		capacity float64
		kvFree   float64
		want     float64
	}{
		{"no kv pressure", 10, 2, 1.0, 5},
		{"half kv used", 10, 2, 0.5, 5 * 1.5},
		{"quadratic in kv used", 10, 2, 0.2, 5 * (1 + 2*0.8*0.8)},
		{"idle pod scores zero", 0, 2, 0.5, 0},
		{"exactly at critical is still usable", 10, 2, critical, 5 * (1 + 2*(1-critical)*(1-critical))},
		{"below critical is excluded", 0, 2, critical - 0.01, math.Inf(1)},
		{"fully used is excluded", 10, 2, 0, math.Inf(1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := loadBalanceScore(tt.load, tt.capacity, tt.kvFree, loadBalanceKVPressureAlpha, loadBalanceKVCriticalFree)
			if math.IsInf(tt.want, 1) {
				assert.True(t, math.IsInf(got, 1), "got %v", got)
				return
			}
			assert.InDelta(t, tt.want, got, 1e-9)
		})
	}
}

// KV pressure alone must be able to flip the choice when load and capacity are equal.
func TestLoadBalanceRoute_KVPressureDiscouragesFullerCache(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(5, 1000, 0.80),
		"p2": lbPodMetrics(5, 1000, 0.30),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

// A replica past the KV guardrail is skipped even when it is the least loaded and fastest.
func TestLoadBalanceRoute_KVGuardrailExcludesCriticalPod(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("full", "1.1.1.1"), makeLBPod("ok", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"full": lbPodMetrics(1, 9000, 0.95), // 5% free < 10% critical
		"ok":   lbPodMetrics(20, 1000, 0.40),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	for i := 0; i < 10; i++ {
		target, err := r.Route(ctx, podsFromCache(c))
		assert.NoError(t, err)
		assert.Equal(t, "2.2.2.2:8000", target)
	}
}

// If every replica is past the guardrail, routing must degrade to the one with the most KV
// headroom rather than fail the request.
func TestLoadBalanceRoute_AllPodsKVCriticalStillRoutes(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(1, 1000, 0.97),
		"p2": lbPodMetrics(9, 1000, 0.92),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target, "most KV headroom wins when every pod is critical")
}

// A replica whose engine reports no KV usage gets no penalty and no guardrail.
func TestLoadBalanceScoreAll_MissingKVMetricIsNotPenalized(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(6, 3, 0),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	scores, _, err := r.ScoreAll(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.InDelta(t, 2.0, scores[0], 1e-9)
}

// A NaN KV usage reading must be treated like a missing one. Left as NaN it would slip past the
// guardrail (NaN < critical is false) and produce a NaN score.
func TestLoadBalanceScoreAll_NaNKVMetricIsNotPenalized(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1")}
	m := lbPodMetrics(6, 3, 0)
	m[metrics.KVCacheUsagePerc] = &metrics.SimpleMetricValue{Value: math.NaN()}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{"p1": m})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")

	assert.Equal(t, 1.0, readKVFree(ctx, r.cache, pods[0]))
	scores, _, err := r.ScoreAll(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.InDelta(t, 2.0, scores[0], 1e-9)
}

// A pod with no capacity estimate yet must compete as an average replica. With a flat 1.0
// fallback it would score in the thousands against tokens/sec-scale peers and never be picked, so
// it would never get the traffic needed to be measured.
func TestLoadBalanceRoute_UnmeasuredPodGetsMeanCapacity(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("measured", "1.1.1.1"), makeLBPod("fresh", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"measured": lbPodMetrics(4, 4000, 0),
		"fresh":    lbPodMetrics(2, 0, 0),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")

	podList := podsFromCache(c)
	scores, _, err := r.ScoreAll(ctx, podList)
	assert.NoError(t, err)
	byName := map[string]float64{}
	for i, pod := range podList.All() {
		byName[pod.Name] = scores[i]
	}
	assert.InDelta(t, 4.0/4000, byName["measured"], 1e-9)
	assert.InDelta(t, 2.0/4000, byName["fresh"], 1e-9, "fresh pod is scored at the mean measured capacity")

	target, err := r.Route(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.Equal(t, "2.2.2.2:8000", target)
}

func TestLoadBalanceSkipsNilPods(t *testing.T) {
	pod := makeLBPod("p1", "1.1.1.1")
	store := cache.NewWithPodsMetricsForTest([]*v1.Pod{pod}, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(2, 1, 0.97),
	})
	list := &utils.PodArray{Pods: []*v1.Pod{nil, pod}}
	for name, c := range map[string]cache.Cache{"shared": store, "per-pod": struct{ *cache.Store }{store}} {
		t.Run(name, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
			defer ctx.Delete()
			r := &loadBalanceRouter{cache: c}
			scores, scored, err := r.CandidateScores(ctx, list)
			require.NoError(t, err)
			require.Equal(t, []bool{false, true}, scored)
			require.True(t, math.IsInf(scores[0], 1))

			withCapacityWarmup(t, time.Minute)
			target, err := r.Route(ctx, list)
			require.NoError(t, err)
			require.Equal(t, "1.1.1.1:8000", target, "only real pods participate in the KV guardrail tie-break")
		})
	}

	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req2", "")
	defer ctx.Delete()
	_, err := (&loadBalanceRouter{cache: store}).Route(ctx, &utils.PodArray{Pods: []*v1.Pod{nil}})
	require.ErrorIs(t, err, ErrorNoAvailablePod)
}

func TestLoadBalanceScoreAll_QueuedRequestsWeighted(t *testing.T) {
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.LoadBalance.QueuedWeight = 0.5
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })

	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1")}
	pm := lbPodMetrics(4, 2, 0)
	pm[metrics.NumRequestsWaiting] = &metrics.SimpleMetricValue{Value: 6}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{"p1": pm})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	scores, _, err := r.ScoreAll(ctx, podsFromCache(c))
	assert.NoError(t, err)
	assert.InDelta(t, (4+0.5*6)/2.0, scores[0], 1e-9)
}

// TestGetTargetPodListOnLoadImbalance tests the relative load-gate logic
func TestGetTargetPodListOnLoadImbalance(t *testing.T) {
	tests := []struct {
		name            string
		requestCounts   map[string]int
		expectImbalance bool
		expectMinPods   []string // pod names that should appear in result (all have min count)
	}{
		{
			name:            "empty",
			requestCounts:   map[string]int{},
			expectImbalance: false,
		},
		{
			name:            "all_zero_no_imbalance",
			requestCounts:   map[string]int{"p0": 0, "p1": 0, "p2": 0},
			expectImbalance: false,
		},
		{
			name:            "uniform_load_no_imbalance",
			requestCounts:   map[string]int{"p0": 10, "p1": 10, "p2": 10},
			expectImbalance: false,
		},
		{
			// The peer sum fits uint64 and puts the relative threshold well above the maximum.
			name:            "sum_of_other_counts_exceeds_int_range",
			requestCounts:   map[string]int{"p0": math.MaxInt, "p1": math.MaxInt, "p2": math.MaxInt / 2},
			expectImbalance: false,
		},
		{
			name:            "sum_of_other_counts_exceeds_uint64_range_on_64_bit",
			requestCounts:   map[string]int{"p0": math.MaxInt, "p1": math.MaxInt, "p2": math.MaxInt, "p3": math.MaxInt, "p4": 8},
			expectImbalance: false,
		},
		{
			name:            "small_absolute_gap_no_imbalance",
			requestCounts:   map[string]int{"p0": 0, "p1": 0, "p2": 5},
			expectImbalance: false, // gap=5 < minGap=8
		},
		{
			name:            "two_pods_gap_below_min_no_imbalance",
			requestCounts:   map[string]int{"p0": 0, "p1": 7},
			expectImbalance: false, // gap=7 < minGap=8
		},
		{
			// The 8-request gap triggers the two-pod gate even though 18 is below the
			// relative threshold of 2*(10+1) = 22.
			name:            "two_pods_gap_at_min_triggers",
			requestCounts:   map[string]int{"p0": 10, "p1": 18},
			expectImbalance: true,
			expectMinPods:   []string{"p0"},
		},
		{
			// meanOfOthers excludes the busiest pod itself: (5+5+5)/3=5, 15>2*(5+1)=12, so
			// this now correctly fires. The old mean-inclusive formula ((5+5+5+15)/4=7.5,
			// 15<=2*(7.5+1)=17) folded the busiest pod's own count into its own baseline,
			// masking a pod carrying 3x its peers' load as "not imbalanced".
			name:            "moderate_load_now_detected_as_imbalance",
			requestCounts:   map[string]int{"p0": 5, "p1": 5, "p2": 5, "p3": 15},
			expectImbalance: true, // gap=15-5=10>=8; 15>2*(5+1)=12
			expectMinPods:   []string{"p0", "p1", "p2"},
		},
		{
			name:            "severe_skew_triggers_imbalance",
			requestCounts:   map[string]int{"p0": 0, "p1": 0, "p2": 0, "p3": 15},
			expectImbalance: true, // meanOfOthers=0, 15>2*(0+1)=2; gap=15>=8
			expectMinPods:   []string{"p0", "p1", "p2"},
		},
		{
			name:            "two_pods_large_gap_triggers",
			requestCounts:   map[string]int{"p0": 0, "p1": 100},
			expectImbalance: true, // n=2 skips factor check; gap=100 >= minGap=8
			expectMinPods:   []string{"p0"},
		},
		{
			name:            "four_pods_one_overloaded",
			requestCounts:   map[string]int{"p0": 0, "p1": 0, "p2": 5, "p3": 20},
			expectImbalance: true, // meanOfOthers=(0+0+5)/3=1.67, 20>2*(1.67+1)=5.33; gap=20>=8
			expectMinPods:   []string{"p0", "p1"},
		},
		{
			name:            "single_pod_never_imbalanced",
			requestCounts:   map[string]int{"p0": 100},
			expectImbalance: false,
		},
		{
			name:            "large_spread_triggers_imbalance",
			requestCounts:   map[string]int{"p0": 0, "p1": 5, "p2": 50, "p3": 100},
			expectImbalance: true, // meanOfOthers=(0+5+50)/3=18.33, 100>2*(18.33+1)=38.67; gap=100>=8
			expectMinPods:   []string{"p0"},
		},
		{
			name:            "multiple_min_pods_returned",
			requestCounts:   map[string]int{"p0": 0, "p1": 0, "p2": 50, "p3": 100},
			expectImbalance: true, // meanOfOthers=(0+0+50)/3=16.67, 100>2*(16.67+1)=35.33; gap=100>=8
			expectMinPods:   []string{"p0", "p1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build pod slice matching the keys in requestCounts
			var pods []*v1.Pod
			for name := range tt.requestCounts {
				pods = append(pods, &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				})
			}

			result, _, _, imbalanced := getTargetPodListOnLoadImbalance(defaultNamespaceKeys(tt.requestCounts), pods, podRunningRequestImbalanceFactor, podRunningRequestImbalanceMinGap)
			assert.Equal(t, tt.expectImbalance, imbalanced)
			if tt.expectImbalance {
				require.NotEmpty(t, result)
				for _, pod := range result {
					assert.Contains(t, tt.expectMinPods, pod.Name)
				}
				// All returned pods must have the minimum count
				minCount := tt.requestCounts[result[0].Name]
				for _, pod := range result {
					assert.Equal(t, minCount, tt.requestCounts[pod.Name])
				}
			} else {
				assert.Empty(t, result)
			}
		})
	}
}

func TestGetTargetPodListOnLoadImbalance_WidePeerSumCanTriggerGate(t *testing.T) {
	peerLoad := int64(3_800_000_000_000_000_000)
	if peerLoad > int64(math.MaxInt) {
		t.Skip("load counts require a 64-bit int")
	}
	counts := map[string]int{"busy": math.MaxInt}
	var peers []*v1.Pod
	for _, name := range []string{"p0", "p1", "p2", "p3", "p4"} {
		peers = append(peers, makeLBPod(name, ""))
		counts[name] = int(peerLoad)
	}
	pods := append([]*v1.Pod{makeLBPod("busy", "")}, peers...)

	// The peer sum exceeds MaxUint64, but their mean is below half of the busiest count.
	result, _, _, imbalanced := getTargetPodListOnLoadImbalance(defaultNamespaceKeys(counts), pods, 2, 8)
	assert.True(t, imbalanced)
	assert.ElementsMatch(t, peers, result)
}

func TestGetTargetPodListOnLoadImbalance_PreservesLargeCountThreshold(t *testing.T) {
	var large int64 = 1 << 53
	if int64(math.MaxInt) < large+3 {
		t.Skip("load counts require a 64-bit int")
	}
	pods := []*v1.Pod{makeLBPod("p0", ""), makeLBPod("p1", ""), makeLBPod("p2", "")}
	counts := defaultNamespaceKeys(map[string]int{"p0": int(large + 1), "p1": 1, "p2": int(large + 3)})

	// Preserve the integer-sum decision here if the accumulation is refactored.
	// Converting each peer count to float64 before summing would trip the gate.
	result, _, _, imbalanced := getTargetPodListOnLoadImbalance(counts, pods, 2, 8)
	assert.False(t, imbalanced)
	assert.Empty(t, result)
}

// withCapacitySignal selects the capacity signal for one test.
func withCapacitySignal(t *testing.T, signal string) {
	t.Helper()
	orig := loadBalanceCapacitySignal
	loadBalanceCapacitySignal = signal
	t.Cleanup(func() { loadBalanceCapacitySignal = orig })
}

// TestLoadBalanceScoreAll_SkewedTrafficNoLongerLooksFaster is the state measured on #3450: two
// identical pods split 73:27. The busier one runs 5 requests against 2 and completes 2.7x the
// tokens per second, so by the total rate it looks 2.7x faster and scores lower, and the split
// holds. Per request both decode at the same speed, and the less loaded pod scores lower.
func TestLoadBalanceScoreAll_SkewedTrafficNoLongerLooksFaster(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("busy", "1.1.1.1"), makeLBPod("idle", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"busy": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 5},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 46.0},
			metrics.RealtimeOutputTokenRateEWMA:              &metrics.SimpleMetricValue{Value: 270},
		},
		"idle": {
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: 2},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: 45.8},
			metrics.RealtimeOutputTokenRateEWMA:              &metrics.SimpleMetricValue{Value: 97},
		},
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	byName := func() map[string]float64 {
		list := podsFromCache(c) // one list: its order is not stable between calls
		scores, scored, err := r.ScoreAll(ctx, list)
		assert.NoError(t, err)
		out := map[string]float64{}
		for i, pod := range list.All() {
			assert.True(t, scored[i])
			out[pod.Name] = scores[i]
		}
		return out
	}

	perRequest := byName()
	assert.Less(t, perRequest["idle"], perRequest["busy"], "per-request signal: the less loaded pod wins")
	assert.InDelta(t, 5/46.0, perRequest["busy"], 1e-9)

	withCapacitySignal(t, capacitySignalTotal)
	total := byName()
	assert.Less(t, total["busy"], total["idle"], "total rate: the busier pod looks faster and keeps winning")
	assert.InDelta(t, 5/270.0, total["busy"], 1e-9)
}

// A per-request estimate that was last updated too long ago describes a load the pod no longer
// has: the pod is scored like one without an estimate, at the mean of the pods that have one.
func TestLoadBalanceCapacities_IgnoresAStalePerRequestEstimate(t *testing.T) {
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(1, 40, 0),
		"p2": lbPodMetrics(1, 160, 0),
	})
	r := &loadBalanceRouter{cache: c}
	all := podsFromCache(c).All()
	index := map[string]int{}
	for i, pod := range all {
		index[pod.Name] = i
	}

	caps := r.capacities(all, nil)
	assert.Equal(t, 40.0, caps[index["p1"]])
	assert.Equal(t, 160.0, caps[index["p2"]])

	orig := loadBalanceCapacityMaxAge
	t.Cleanup(func() { loadBalanceCapacityMaxAge = orig })
	time.Sleep(5 * time.Millisecond)
	loadBalanceCapacityMaxAge = time.Millisecond // both records are now older than the limit
	caps = r.capacities(all, nil)
	assert.Equal(t, []float64{1, 1}, caps, "no usable estimate: uniform capacity")

	// The total-rate signal has no age limit, as before.
	withCapacitySignal(t, capacitySignalTotal)
	c2 := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": {metrics.RealtimeOutputTokenRateEWMA: &metrics.SimpleMetricValue{Value: 300}},
		"p2": {metrics.RealtimeOutputTokenRateEWMA: &metrics.SimpleMetricValue{Value: 100}},
	})
	time.Sleep(5 * time.Millisecond)
	caps = (&loadBalanceRouter{cache: c2}).capacities(podsFromCache(c2).All(), nil)
	assert.ElementsMatch(t, []float64{300, 100}, caps)
}

// The signal is the per-request rate unless the variable selects the total rate; anything else
// falls back to the per-request rate. The age limit is pinned.
func TestLoadLoadBalanceCapacitySignal(t *testing.T) {
	for raw, want := range map[string]string{
		"": capacitySignalPerRequest, "per-request": capacitySignalPerRequest, "total": capacitySignalTotal,
		"Total": capacitySignalPerRequest, "bogus": capacitySignalPerRequest,
	} {
		t.Setenv(loadBalanceCapacitySignalEnv, raw)
		assert.Equal(t, want, loadLoadBalanceCapacitySignal(), "env %q", raw)
	}
	assert.Equal(t, 3*time.Minute, loadBalanceCapacityMaxAgeDefault)
}

// withCapacityExponent sets the capacity exponent for one test.
func withCapacityExponent(t *testing.T, exponent float64) {
	t.Helper()
	orig := loadBalanceCapacityExponent
	loadBalanceCapacityExponent = exponent
	t.Cleanup(func() { loadBalanceCapacityExponent = orig })
}

// TestLoadBalanceCapacityExponent is the mixed pair measured on #3491: one replica about 4.5x
// faster per request, carrying 5 requests while the slow one carries 1. Dividing by the capacity
// sends the next request to the slow replica (5/180 > 1/40). Dividing by its square keeps it on
// the fast one (5/180^2 < 1/40^2), which is what the total-rate signal did there.
func TestLoadBalanceCapacityExponent(t *testing.T) {
	assert.Equal(t, 2.0, loadBalanceCapacityExponentDefault)

	pods := []*v1.Pod{makeLBPod("fast", "1.1.1.1"), makeLBPod("slow", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"fast": lbPodMetrics(5, 180, 0),
		"slow": lbPodMetrics(1, 40, 0),
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	byName := func() map[string]float64 {
		list := podsFromCache(c)
		scores, _, err := r.ScoreAll(ctx, list)
		assert.NoError(t, err)
		out := map[string]float64{}
		for i, pod := range list.All() {
			out[pod.Name] = scores[i]
		}
		return out
	}

	withCapacityExponent(t, 1)
	linear := byName()
	assert.InDelta(t, 5.0/180, linear["fast"], 1e-12)
	assert.Less(t, linear["slow"], linear["fast"], "exponent 1: the slow replica is chosen")

	withCapacityExponent(t, 2)
	squared := byName()
	assert.InDelta(t, 5.0/(180*180), squared["fast"], 1e-12)
	assert.InDelta(t, 1.0/(40*40), squared["slow"], 1e-12)
	assert.Less(t, squared["fast"], squared["slow"], "exponent 2: the fast replica is chosen")

	// The total-rate signal is scored as before, whatever the exponent is set to.
	withCapacitySignal(t, capacitySignalTotal)
	assert.Equal(t, 1.0, effectiveCapacityExponent())
	assert.Equal(t, 300.0, capacityDivisor(300))
}

// Replicas with the same estimate score by load alone at any exponent, and so do replicas
// without one: the fallback capacity is raised to the same power.
func TestLoadBalanceCapacityExponent_EqualCapacitiesScoreByLoad(t *testing.T) {
	withCapacityExponent(t, 2)
	pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2"), makeLBPod("p3", "3.3.3.3")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"p1": lbPodMetrics(3, 46, 0),
		"p2": lbPodMetrics(2, 46, 0),
		"p3": lbPodMetrics(1, 0, 0), // no estimate: the mean of the others, 46
	})
	r := &loadBalanceRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	list := podsFromCache(c)
	scores, _, err := r.ScoreAll(ctx, list)
	assert.NoError(t, err)
	for i, pod := range list.All() {
		running := map[string]float64{"p1": 3, "p2": 2, "p3": 1}[pod.Name]
		assert.InDelta(t, running/(46*46), scores[i], 1e-12, pod.Name)
	}
}

// klog's JSON formatter cannot encode +Inf or NaN, so the logged score must be a string then.
func TestFormatLoadBalanceScore(t *testing.T) {
	assert.Equal(t, "+Inf", formatLoadBalanceScore(math.Inf(1)))
	assert.Equal(t, "-Inf", formatLoadBalanceScore(math.Inf(-1)))
	assert.Equal(t, "NaN", formatLoadBalanceScore(math.NaN()))
	assert.Equal(t, 1.5, formatLoadBalanceScore(1.5))
}

// With the total-rate signal, a pod that reports no rate, or a zero rate, has no capacity
// estimate: capacities then treats it as unmeasured rather than dividing by zero.
func TestLoadBalanceCapacityEstimate_TotalSignalWithoutRate(t *testing.T) {
	withCapacitySignal(t, capacitySignalTotal)
	pods := []*v1.Pod{makeLBPod("no-rate", "1.1.1.1"), makeLBPod("zero-rate", "2.2.2.2"), makeLBPod("rated", "3.3.3.3")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"zero-rate": {metrics.RealtimeOutputTokenRateEWMA: &metrics.SimpleMetricValue{Value: 0}},
		"rated":     {metrics.RealtimeOutputTokenRateEWMA: &metrics.SimpleMetricValue{Value: 120}},
	})
	r := &loadBalanceRouter{cache: c}
	now := time.Now()

	_, ok := r.capacityEstimate(pods[0], now)
	assert.False(t, ok, "a pod without a rate has no estimate")
	_, ok = r.capacityEstimate(pods[1], now)
	assert.False(t, ok, "a zero rate is not an estimate")
	rate, ok := r.capacityEstimate(pods[2], now)
	assert.True(t, ok)
	assert.Equal(t, 120.0, rate)
}

type retainedKVCache struct{ *cache.Store }

// readKVFree is the free KV load-balance scores pod with.
func readKVFree(ctx *types.RoutingContext, c cache.Cache, pod *v1.Pod) float64 {
	kv := routeutil.NewKVReader(ctx, c, []*v1.Pod{pod}, time.Now(), cache.RoutingMetricStaleThreshold())
	return kvFreeFraction(kv.GPU(0))
}

func (c *retainedKVCache) GetMetricRecordByPodModel(pod, ns, model, metric string) (cache.MetricRecord, error) {
	record, err := c.Store.GetMetricRecordByPodModel(pod, ns, model, metric)
	if pod == "a" && metric == metrics.KVCacheUsagePerc {
		record.Timestamp = time.Unix(1, 0)
	}
	return record, err
}

func TestKVFreshnessSharedConsumers(t *testing.T) {
	pods := []*v1.Pod{
		newPod("a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	base := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"a": {metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.1}},
		"b": {metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.4}},
	})
	c := &retainedKVCache{Store: base}
	// No running requests: load-balance has equal primary scores, so KV breaks the tie.
	lb, err := NewLoadBalanceRouterWithCache(c)
	require.NoError(t, err)
	manager := NewRouterManagerWithCache(c)
	manager.Init()
	alias, err := manager.Lookup(RouterLeastGpuCache)
	require.NoError(t, err)
	for name, router := range map[string]types.Router{"load-balance tie-breaker": lb, "least-gpu-cache alias": alias} {
		t.Run(name, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), "test", "m1", "input", "req", "")
			target, e := router.Route(ctx, podsFromCache(base))
			require.NoError(t, e)
			require.Equal(t, "2.2.2.2:8000", target, "retained low KV sample must not win")
		})
	}
}

// A stale record is excluded from primary scoring while fresh records retain their values.
func TestLoadBalancePrimaryIgnoresRetainedKV(t *testing.T) {
	for _, usage := range []float64{0.01, 0.8, 0.99} {
		pod := newPod("a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
		base := cache.NewWithPodsModelMetricsForTest([]*v1.Pod{pod}, "m1", map[string]map[string]metrics.MetricValue{
			"a": {metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: usage}},
		})
		ctx := types.NewRoutingContext(context.Background(), "test", "m1", "input", "req", "")
		stale := &loadBalanceRouter{cache: &retainedKVCache{Store: base}}
		require.True(t, math.IsNaN(readKVFree(ctx, stale.cache, pod)))
		scores, scored, err := stale.ScoreAll(ctx, podsFromCache(base))
		require.NoError(t, err)
		require.Equal(t, []bool{true}, scored)
		require.True(t, math.IsInf(scores[0], 1))
		fresh := &loadBalanceRouter{cache: base}
		require.InDelta(t, 1-usage, readKVFree(ctx, fresh.cache, pod), 1e-10)
	}
}

func TestLoadBalanceStalePodWithFreshPeer(t *testing.T) {
	pods := []*v1.Pod{
		newPod("a", "1.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("b", "2.2.2.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	base := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"a": {metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.98}},
		"b": {metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.3}},
	})
	router := &loadBalanceRouter{cache: &retainedKVCache{Store: base}}
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "input", "req", "")
	list := &utils.PodArray{Pods: pods}
	scores, _, err := router.ScoreAll(ctx, list)
	require.NoError(t, err)
	require.True(t, math.IsInf(scores[0], 1))
	require.False(t, math.IsInf(scores[1], 1))
	target, err := router.Route(ctx, list)
	require.NoError(t, err)
	require.Equal(t, "2.2.2.2:8000", target)
}

func withCapacityWarmup(t *testing.T, window time.Duration) {
	t.Helper()
	orig := loadBalanceCapacityWarmup
	loadBalanceCapacityWarmup = window
	t.Cleanup(func() { loadBalanceCapacityWarmup = orig })
}

// readySinceStore overrides the readySince the test store stamped at add time, by pod name.
type readySinceStore struct {
	*cache.Store
	readySince map[string]int64
	err        error
	calls      int
}

func (s *readySinceStore) GetPodsReadySince(pods []*v1.Pod) (map[string]int64, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[string]int64, len(pods))
	for _, pod := range pods {
		if rs, ok := s.readySince[pod.Name]; ok {
			out[utils.GeneratePodKey(pod.Namespace, pod.Name)] = rs
		}
	}
	return out, nil
}

func (s *readySinceStore) LatestPodReadySince() int64 {
	var latest int64
	for _, rs := range s.readySince {
		latest = max(latest, rs)
	}
	return latest
}

// skewedAfterRollout is the state #3450 measured one minute after a rollout: the pod that got
// ~73% of the first requests runs 5 and has a capacity estimate of 271 tokens/s, the other runs
// 2 at 96. Both estimates are just the traffic each pod happened to get, so their scores are
// about equal (5/271 = 0.0185, 2/96 = 0.0208) and the busy pod keeps winning.
func skewedAfterRollout() (*cache.Store, *utils.PodArray) {
	pods := []*v1.Pod{makeLBPod("busy", "1.1.1.1"), makeLBPod("idle", "2.2.2.2")}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"busy": lbPodMetrics(5, 271, 0),
		"idle": lbPodMetrics(2, 96, 0),
	})
	return c, podsFromCache(c)
}

func lbScoresByName(t *testing.T, r *loadBalanceRouter, pods *utils.PodArray) map[string]float64 {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req1", "")
	scores, _, err := r.ScoreAll(ctx, pods)
	require.NoError(t, err)
	byName := map[string]float64{}
	for i, pod := range pods.All() {
		byName[pod.Name] = scores[i]
	}
	return byName
}

// TestLoadBalanceCapacityWarmup_JustRoutablePodsUseUniformCapacity is a regression test for
// #3450. Right after a rollout every pod's estimate covers only the first seconds of traffic.
// Scoring with it hands the next request to the busier pod; with the warm-up every pod gets the
// same capacity, so the pod with fewer running requests wins.
func TestLoadBalanceCapacityWarmup_JustRoutablePodsUseUniformCapacity(t *testing.T) {
	withCapacityWarmup(t, time.Minute)
	c, pods := skewedAfterRollout() // the test store stamps both pods routable now

	scores := lbScoresByName(t, &loadBalanceRouter{cache: c}, pods)
	assert.InDelta(t, 5.0, scores["busy"], 1e-9, "capacity 1.0: the score is the running count")
	assert.InDelta(t, 2.0, scores["idle"], 1e-9)
	assert.Less(t, scores["idle"], scores["busy"])
}

// TestLoadBalanceCapacityWarmup_OneYoungPodMakesEveryCapacityUniform covers a scale-up or the
// second pod of a rolling update: one pod is warm, the other just became routable. Every
// candidate gets the same capacity, so the warm pod's estimate cannot outweigh the new pod's
// partial one.
func TestLoadBalanceCapacityWarmup_OneYoungPodMakesEveryCapacityUniform(t *testing.T) {
	withCapacityWarmup(t, time.Minute)
	c, pods := skewedAfterRollout()
	now := time.Now()
	s := &readySinceStore{Store: c, readySince: map[string]int64{
		"busy": now.Add(-10 * time.Minute).UnixNano(),
		"idle": now.Add(-10 * time.Second).UnixNano(),
	}}

	// The young pod must be found wherever it is in the candidate list.
	byName := map[string]*v1.Pod{}
	for _, pod := range pods.All() {
		byName[pod.Name] = pod
	}
	for _, order := range [][]string{{"idle", "busy"}, {"busy", "idle"}} {
		ordered := &utils.PodArray{Pods: []*v1.Pod{byName[order[0]], byName[order[1]]}}
		scores := lbScoresByName(t, &loadBalanceRouter{cache: s}, ordered)
		assert.InDelta(t, 5.0, scores["busy"], 1e-9, "young pod at %v", order)
		assert.InDelta(t, 2.0, scores["idle"], 1e-9, "young pod at %v", order)
	}
}

// TestLoadBalanceCapacityWarmup_WindowBoundary pins the window length: a pod routable for less
// than the window keeps every capacity uniform, one routable for longer does not.
func TestLoadBalanceCapacityWarmup_WindowBoundary(t *testing.T) {
	withCapacityWarmup(t, time.Minute)
	old := time.Now().Add(-10 * time.Minute).UnixNano()

	for name, tc := range map[string]struct {
		age     time.Duration
		uniform bool
	}{
		"40s old, inside the window": {age: 40 * time.Second, uniform: true},
		"61s old, past the window":   {age: 61 * time.Second, uniform: false},
	} {
		t.Run(name, func(t *testing.T) {
			c, pods := skewedAfterRollout()
			s := &readySinceStore{Store: c, readySince: map[string]int64{
				"busy": old,
				"idle": time.Now().Add(-tc.age).UnixNano(),
			}}
			scores := lbScoresByName(t, &loadBalanceRouter{cache: s}, pods)
			if tc.uniform {
				assert.InDelta(t, 5.0, scores["busy"], 1e-9)
				assert.InDelta(t, 2.0, scores["idle"], 1e-9)
			} else {
				assert.InDelta(t, 5.0/271, scores["busy"], 1e-9)
				assert.InDelta(t, 2.0/96, scores["idle"], 1e-9)
			}
		})
	}
}

// storeWithoutReadySince hides the store's cache.PodReadySinceProvider methods.
type storeWithoutReadySince struct{ cache.Cache }

// TestLoadBalanceCapacityWarmup_NoReadySinceCountsAsWarm: a cache that cannot say when a pod
// became routable, or fails to, leaves the estimates in use rather than blanking them.
func TestLoadBalanceCapacityWarmup_NoReadySinceCountsAsWarm(t *testing.T) {
	withCapacityWarmup(t, time.Minute)
	young := time.Now().Add(-5 * time.Second).UnixNano()

	c, pods := skewedAfterRollout()
	for name, lbCache := range map[string]cache.Cache{
		"cache without the provider": storeWithoutReadySince{Cache: c},
		"read error": &readySinceStore{Store: c, err: errors.New("boom"),
			readySince: map[string]int64{"busy": young, "idle": young}},
	} {
		t.Run(name, func(t *testing.T) {
			scores := lbScoresByName(t, &loadBalanceRouter{cache: lbCache}, pods)
			assert.InDelta(t, 5.0/271, scores["busy"], 1e-9)
			assert.InDelta(t, 2.0/96, scores["idle"], 1e-9)
		})
	}
}

// TestLoadLoadBalanceCapacityWarmup pins the default (TestMain turns the warm-up off for the
// package, so no other test sees it) and the env parsing: "0" is the off switch.
func TestLoadLoadBalanceCapacityWarmup(t *testing.T) {
	assert.Equal(t, time.Minute, loadBalanceCapacityWarmupDefault, "one rate window (window1mTarget in pkg/cache)")
	for value, want := range map[string]time.Duration{
		"":     time.Minute,
		"0":    0,
		"0s":   0,
		"30s":  30 * time.Second,
		"2m":   2 * time.Minute,
		"-5s":  time.Minute,
		"junk": time.Minute,
	} {
		t.Run("value="+value, func(t *testing.T) {
			t.Setenv(loadBalanceCapacityWarmupEnv, value)
			assert.Equal(t, want, loadLoadBalanceCapacityWarmup())
		})
	}
}

// TestLoadBalanceCapacityWarmup_WarmFleetUsesEstimates checks that the warm-up does not touch a
// fleet whose pods have all been routable for longer than the window, or whose readySince is
// unknown (0 or missing), and that LatestPodReadySince skips the per-pod read for a warm fleet.
func TestLoadBalanceCapacityWarmup_WarmFleetUsesEstimates(t *testing.T) {
	withCapacityWarmup(t, time.Minute)
	old := time.Now().Add(-10 * time.Minute).UnixNano()

	for name, readySince := range map[string]map[string]int64{
		"both warm":     {"busy": old, "idle": old},
		"never stamped": {"busy": 0, "idle": 0},
		"no entry":      {},
	} {
		t.Run(name, func(t *testing.T) {
			c, pods := skewedAfterRollout()
			s := &readySinceStore{Store: c, readySince: readySince}

			scores := lbScoresByName(t, &loadBalanceRouter{cache: s}, pods)
			assert.InDelta(t, 5.0/271, scores["busy"], 1e-9, "the measured capacity is used")
			assert.InDelta(t, 2.0/96, scores["idle"], 1e-9)
			assert.Zero(t, s.calls, "a warm fleet is decided by LatestPodReadySince alone")
		})
	}
}

// TestLoadBalanceCapacityWarmup_Disabled keeps today's behavior when the window is 0.
func TestLoadBalanceCapacityWarmup_Disabled(t *testing.T) {
	withCapacityWarmup(t, 0)
	c, pods := skewedAfterRollout()

	scores := lbScoresByName(t, &loadBalanceRouter{cache: c}, pods)
	assert.InDelta(t, 5.0/271, scores["busy"], 1e-9)
	assert.InDelta(t, 2.0/96, scores["idle"], 1e-9)
}

// Scoring and estimating through the decision's shared pod lookup must give what the
// per-pod reads give. A wrapper around the store always takes the per-pod path.
func TestSharedPodLookupMatchesPerPodReads(t *testing.T) {
	value := func(v float64) metrics.MetricValue { return &metrics.SimpleMetricValue{Value: v} }
	fixtures := map[string]func(i int) map[string]metrics.MetricValue{
		"output token rate": func(i int) map[string]metrics.MetricValue {
			m := map[string]metrics.MetricValue{metrics.KVCacheUsagePerc: value(float64(i%10) / 10)}
			if i%4 != 0 { // some pods have no estimate yet
				m[metrics.RealtimeOutputTokensPerRequestSecondEWMA] = value(float64(20 + i))
				m[metrics.RealtimeOutputTokenRateEWMA] = value(float64(200 + 3*i))
			}
			if i%5 != 0 { // some pods are idle
				m[metrics.RealtimeNumRequestsRunning] = value(float64(i % 40))
			}
			// Exercise a reported queue, a nil value, and an absent record.
			switch i % 3 {
			case 0:
				m[metrics.NumRequestsWaiting] = value(float64(i % 7))
			case 1:
				m[metrics.NumRequestsWaiting] = nil
			}
			return m
		},
		"no metrics": func(int) map[string]metrics.MetricValue { return nil },
	}
	identities := []struct {
		name      string
		model     string
		baseModel string
	}{
		{"base", "m1", ""},
		{"lora", "m1-lora", "m1"},
	}
	for name, fixture := range fixtures {
		for _, id := range identities {
			for _, signal := range []string{capacitySignalPerRequest, capacitySignalTotal} {
				for _, maxAge := range []time.Duration{loadBalanceCapacityMaxAgeDefault, -time.Second} { // negative: every estimate is too old
					for _, queuedWeight := range []float64{0, 0.5} {
						t.Run(fmt.Sprintf("%s/%s/%s/maxAge=%s/queuedWeight=%v", name, id.name, signal, maxAge, queuedWeight), func(t *testing.T) {
							withCapacityWarmup(t, 0)
							origSignal, origAge := loadBalanceCapacitySignal, loadBalanceCapacityMaxAge
							loadBalanceCapacitySignal, loadBalanceCapacityMaxAge = signal, maxAge
							t.Cleanup(func() { loadBalanceCapacitySignal, loadBalanceCapacityMaxAge = origSignal, origAge })

							pods := make([]*v1.Pod, 40)
							podMetrics := map[string]map[string]metrics.MetricValue{}
							for i := range pods {
								pods[i] = makeLBPod(fmt.Sprintf("p%d", i), fmt.Sprintf("10.0.0.%d", i))
								podMetrics[pods[i].Name] = fixture(i)
							}
							store := cache.NewWithPodsMetricsForTest(pods, "m1", podMetrics)
							pods = append(pods, makeLBPod("untracked", "10.0.1.1"))
							list := &utils.PodArray{Pods: pods}
							wrapped := struct{ *cache.Store }{store}

							baseCtx := types.NewRoutingContext(context.Background(), RouterLoadBalance, "m1", "input", "req-base", "")
							baseCtx.StartRunningRequestsSnapshot()
							defer baseCtx.StopRunningRequestsSnapshot()
							baseOverrides := *baseCtx.RoutingOverrides()
							baseOverrides.LoadBalance.QueuedWeight = queuedWeight
							baseCtx.SetRoutingOverrides(&baseOverrides)
							baseScores, baseScored, err := (&loadBalanceRouter{cache: store}).CandidateScores(baseCtx, list)
							require.NoError(t, err)

							ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, id.model, "input", "req1", "")
							ctx.BaseModel = id.baseModel
							ctx.StartRunningRequestsSnapshot()
							defer ctx.StopRunningRequestsSnapshot()
							overrides := *ctx.RoutingOverrides()
							overrides.LoadBalance.QueuedWeight = queuedWeight
							ctx.SetRoutingOverrides(&overrides)
							shared := routeutil.ResolvePods(ctx, store, pods)
							require.NotNil(t, shared)
							require.Nil(t, routeutil.ResolvePods(ctx, wrapped, pods))

							wantRunning, _, _ := routeutil.ApproxRunningRequests(ctx, wrapped, pods)
							gotRunning, gotShared, _ := routeutil.ApproxRunningRequests(ctx, store, pods)
							require.Same(t, shared, gotShared)
							require.Equal(t, wantRunning, gotRunning)

							want, wantScored, err := (&loadBalanceRouter{cache: wrapped}).CandidateScores(ctx, list)
							require.NoError(t, err)
							got, gotScored, err := (&loadBalanceRouter{cache: store}).CandidateScores(ctx, list)
							require.NoError(t, err)
							require.Equal(t, want, got)
							require.Equal(t, wantScored, gotScored)
							require.Equal(t, baseScores, got)
							require.Equal(t, baseScored, gotScored)
							if name != "no metrics" { // equal scores prove nothing if they are all 0 or +Inf
								require.True(t, slices.ContainsFunc(got, func(s float64) bool { return s > 0 && !math.IsInf(s, 1) }))
							}
						})
					}
				}
			}
		}
	}
}

func TestLoadBalanceRoute_LoRAUsesBaseModelEngineMetrics(t *testing.T) {
	const (
		baseModel = "meta-llama/Llama-3.1-8B-Instruct"
		loraModel = "sql-lora"
	)

	for _, tc := range []struct {
		name        string
		model       string
		base        string
		metricModel string
		secondKV    float64
		allCritical bool
	}{
		{"KV guardrail", loraModel, baseModel, baseModel, 0.40, false},
		{"all critical uses least KV", loraModel, baseModel, baseModel, 0.92, true},
		{"empty BaseModel uses request model", "claim-model", "", "claim-model", 0.40, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1"), makeLBPod("p2", "2.2.2.2")}
			c := cache.NewWithPodsMetricsForTest(pods, tc.metricModel, map[string]map[string]metrics.MetricValue{
				"p1": lbPodMetrics(1, 1000, 0.97),
				"p2": lbPodMetrics(9, 1000, tc.secondKV),
			})
			r := &loadBalanceRouter{cache: c}
			ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, tc.model, "input", "req-kv", "")
			defer ctx.Delete()
			ctx.BaseModel = tc.base

			podList := newMockPodList(pods, nil)
			scores, _, err := r.ScoreAll(ctx, podList)
			require.NoError(t, err)
			assert.True(t, math.IsInf(scores[0], 1))
			assert.Equal(t, tc.allCritical, math.IsInf(scores[1], 1))

			target, err := r.Route(ctx, podList)
			require.NoError(t, err)
			assert.Equal(t, "2.2.2.2:8000", target)
		})
	}

	t.Run("queued requests weight reads base model metrics", func(t *testing.T) {
		pods := []*v1.Pod{makeLBPod("p1", "1.1.1.1")}
		pm := lbPodMetrics(4, 2, 0)
		pm[metrics.NumRequestsWaiting] = &metrics.SimpleMetricValue{Value: 6}
		c := cache.NewWithPodsMetricsForTest(pods, baseModel, map[string]map[string]metrics.MetricValue{"p1": pm})
		r := &loadBalanceRouter{cache: c}
		ctx := types.NewRoutingContext(context.Background(), RouterLoadBalance, loraModel, "input", "req-lora-queue", "")
		defer ctx.Delete()
		ctx.BaseModel = baseModel
		overrides := *ctx.RoutingOverrides()
		overrides.LoadBalance.QueuedWeight = 0.5
		ctx.SetRoutingOverrides(&overrides)

		scores, _, err := r.ScoreAll(ctx, podsFromCache(c))
		require.NoError(t, err)
		assert.InDelta(t, (4+0.5*6)/2.0, scores[0], 1e-9)
	})
}
