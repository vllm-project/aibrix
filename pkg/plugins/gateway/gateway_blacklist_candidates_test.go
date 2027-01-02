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

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/blacklist"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// candidateBlacklistFleet is n ready pods of model "m" in a real cache, a server over it whose
// breaker confirms every trip, and the routing config that sets the candidate stage to k.
type candidateBlacklistFleet struct {
	t       *testing.T
	server  *Server
	pods    []*v1.Pod
	profile *types.ResolvedConfigProfile
}

func newCandidateBlacklistFleet(t *testing.T, n, k int) *candidateBlacklistFleet {
	t.Helper()
	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("pod-%03d", i), Namespace: "ns",
				Labels: map[string]string{constants.ModelLabelPort: "8000"},
			},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, k))
	return &candidateBlacklistFleet{
		t:       t,
		server:  &Server{cache: store, routerManager: rm, podBlacklist: blacklist.PodBlacklist{}},
		pods:    pods,
		profile: &types.ResolvedConfigProfile{RoutingConfig: raw, Routing: configprofiles.ParseRoutingConfig(raw)},
	}
}

// blacklist trips the breaker of every pod for which excluded reports true.
func (f *candidateBlacklistFleet) blacklist(excluded func(i int) bool) {
	f.t.Helper()
	for i, pod := range f.pods {
		if excluded(i) {
			tripBreaker(&f.server.podBlacklist, pod)
			require.True(f.t, f.server.podBlacklist.IsBlacklisted(pod), pod.Name)
		}
	}
}

// route runs one least-request decision over the whole fleet and returns the address it chose.
func (f *candidateBlacklistFleet) route() (string, error) {
	f.t.Helper()
	ctx := types.NewRoutingContext(context.Background(), least.RouterLeastRequest, "m", "hello", "req", "")
	f.t.Cleanup(ctx.Delete)
	ctx.ConfigProfile = f.profile
	return f.server.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: f.pods}, "")
}

// addrOf is the address a request to pod i is routed to.
func (f *candidateBlacklistFleet) addrOf(i int) string {
	return fmt.Sprintf("%s:8000", f.pods[i].Status.PodIP)
}

// With the candidate stage on, the blacklist filters the K candidates instead of the fleet, so a
// request must still never reach an excluded pod while a healthy one exists: neither when some of
// its candidates are excluded, nor when all of them are.
func Test_selectTargetPod_CandidateStageNeverRoutesToBlacklistedPod(t *testing.T) {
	// These fleets are mostly excluded, past the cap that would route across them all.
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	tests := []struct {
		name    string
		n, k    int
		healthy func(i int) bool
	}{
		// 30 of 40 excluded with K=4: about a third of the draws hold only excluded pods.
		{"most of the fleet excluded", 40, 4, func(i int) bool { return i%4 == 0 }},
		// One healthy pod of 50 with K=4: it is among the candidates in about 8% of the draws, so
		// almost every request finds its whole candidate set excluded.
		{"one healthy pod", 50, 4, func(i int) bool { return i == 17 }},
		{"half excluded", 40, 8, func(i int) bool { return i%2 == 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCandidateBlacklistFleet(t, tt.n, tt.k)
			f.blacklist(func(i int) bool { return !tt.healthy(i) })
			healthy := map[string]bool{}
			for i := range f.pods {
				if tt.healthy(i) {
					healthy[f.addrOf(i)] = true
				}
			}

			for i := 0; i < 300; i++ {
				addr, err := f.route()
				require.NoError(t, err)
				require.True(t, healthy[addr], "request %d was routed to %s, an excluded pod", i, addr)
			}
		})
	}
}

// Every ready pod excluded is the one case where the blacklist is ignored: the request still
// routes, as it did when the whole fleet was filtered first.
func Test_selectTargetPod_CandidateStageAllBlacklistedStillRoutes(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	f := newCandidateBlacklistFleet(t, 30, 4)
	f.blacklist(func(int) bool { return true })

	for i := 0; i < 20; i++ {
		addr, err := f.route()
		require.NoError(t, err)
		require.NotEmpty(t, addr)
	}
}

// Under the default cap a fleet with a minority excluded still never sends a request to an
// excluded pod, even though a sample of K candidates can be mostly excluded by chance: the stage
// then runs again over the pods that are not.
func Test_selectTargetPod_CandidateStageUnderTheCapNeverRoutesToBlacklistedPod(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	f := newCandidateBlacklistFleet(t, 40, 8)
	f.blacklist(func(i int) bool { return i%4 == 0 }) // a quarter of the fleet
	excluded := map[string]bool{}
	for i := range f.pods {
		if i%4 == 0 {
			excluded[f.addrOf(i)] = true
		}
	}

	for i := 0; i < 400; i++ {
		addr, err := f.route()
		require.NoError(t, err)
		require.False(t, excluded[addr], "request %d was routed to %s, an excluded pod", i, addr)
	}
}

// Past the cap the blacklist is ignored: most of the fleet excluded is more likely a wrong
// verdict about many pods than most of a fleet failing, and the few pods left would carry
// everything. The request is routed across the pods as if none were excluded, and counted.
func Test_selectTargetPod_CandidateStageOverTheCapRoutesAcrossAllPods(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	counts := captureFallbackCounts(t)
	f := newCandidateBlacklistFleet(t, 40, 8)
	f.blacklist(func(i int) bool { return i%4 != 0 }) // three quarters of the fleet
	excluded := map[string]bool{}
	for i := range f.pods {
		if i%4 != 0 {
			excluded[f.addrOf(i)] = true
		}
	}

	toExcluded := 0
	for i := 0; i < 300; i++ {
		addr, err := f.route()
		require.NoError(t, err)
		if excluded[addr] {
			toExcluded++
		}
	}

	assert.Positive(t, toExcluded, "the blacklist is ignored, so the excluded pods are routed to again")
	// The cap is judged on the candidates a request is given, so a sample of 8 that happens to hold
	// at most half excluded pods keeps its exclusions: with three quarters of the fleet excluded
	// that is about 11% of requests (a binomial 8, 0.75), so nearly all fall back, not all.
	assert.GreaterOrEqual(t, counts.get(fallbackOverCap), 200, "most requests are counted")
	assert.Zero(t, counts.get(fallbackAllExcluded))
}

// The replica-inflight filter runs after the blacklist's, so it must not see an excluded pod,
// which could be the only replica with room left. Here the one healthy replica is full and the
// excluded one is not; the request is rejected rather than sent to the excluded pod. That holds
// with the blacklist filtering after the candidate stage too: SelectCandidates returns both pods
// when K is off, the blacklist then drops the excluded one, and the inflight filter reads only
// what is left.
func Test_selectTargetPod_BlacklistFiltersAheadOfReplicaInflight(t *testing.T) {
	healthy := podWithReplicaInflight("a", 1)
	excluded := podWithReplicaInflight("b", 1)
	mockCache := &MockCache{}
	// Exactly [healthy]: were the excluded pod still in the list, this call would not match.
	mockCache.On("GetPodsRunningRequests", []*v1.Pod{healthy}).Return(map[string]int64{"ns/a": 1}, nil)
	// Same as Test_selectTargetPod_ReplicaInflightSaturated: Select needs a manager that
	// resolves least-request, not the default one which only knows strategies other tests
	// happened to register.
	manager := routing.NewRouterManagerWithCache(mockCache)
	manager.Init()
	s := &Server{cache: mockCache, routerManager: manager, podBlacklist: blacklist.PodBlacklist{}}
	tripBreaker(&s.podBlacklist, excluded)
	require.True(t, s.podBlacklist.IsBlacklisted(excluded))

	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "r1", "")
	pods := []*v1.Pod{healthy, excluded}
	applyConfigProfile(routingCtx, pods)
	require.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsInflight)

	_, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: pods}, "")
	require.True(t, errors.Is(err, errReplicaInflightExceeded), "got %v", err)
	mockCache.AssertExpectations(t)
}

// excludeBlacklistedCandidates is excludeBlacklisted when the stage did not narrow: the
// candidates are the ready list itself.
func Test_excludeBlacklistedCandidates_NotNarrowed(t *testing.T) {
	a, b := blacklistTestPod("a"), blacklistTestPod("b")
	s := &Server{podBlacklist: blacklist.PodBlacklist{}}
	tripBreaker(&s.podBlacklist, b)
	ctx := types.NewRoutingContext(context.Background(), routing.RouterRandom, "m", "", "r1", "")
	ready := []*v1.Pod{a, b}

	assert.Equal(t, []*v1.Pod{a}, s.excludeBlacklistedCandidates(ctx, nil, ready, ready))

	tripBreaker(&s.podBlacklist, a)
	assert.Equal(t, ready, s.excludeBlacklistedCandidates(ctx, nil, ready, ready),
		"with every ready pod excluded the candidates are kept as they are")
}

// inflightReads is a cache that records how many pods the widest running-request read covered,
// which is what the replica-inflight filter reads, and answers from running when it is set
// instead of from the store's own counts, which are all zero.
type inflightReads struct {
	cache.Cache
	running map[string]int64

	mu     sync.Mutex
	widest int
}

func (c *inflightReads) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	c.mu.Lock()
	if len(pods) > c.widest {
		c.widest = len(pods)
	}
	c.mu.Unlock()
	if c.running == nil {
		return c.Cache.GetPodsRunningRequests(pods)
	}
	counts := make(map[string]int64, len(pods))
	for _, pod := range pods {
		key := utils.GeneratePodKey(pod.Namespace, pod.Name)
		counts[key] = c.running[key]
	}
	return counts, nil
}

// limitInflight gives the fleet's requests a per-replica inflight limit and the counts the
// filter reads for them, and returns the cache that records those reads.
func (f *candidateBlacklistFleet) limitInflight(limit int64, running map[string]int64) *inflightReads {
	f.t.Helper()
	f.profile.RequestsInflight = limit
	reads := &inflightReads{Cache: f.server.cache, running: running}
	f.server.cache = reads
	return reads
}

// A replica-inflight limit does not take the blacklist off the candidate stage: the filter runs
// on the K candidates after the blacklist's does, so the request still never reaches an excluded
// pod, including when every one of its candidates is excluded and the stage runs again, and the
// filter reads no more than the K candidates.
func Test_selectTargetPod_CandidateStageWithReplicaInflightNeverRoutesToBlacklistedPod(t *testing.T) {
	// One healthy pod of 50 with K=4: almost every request finds its whole candidate set excluded.
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	f := newCandidateBlacklistFleet(t, 50, 4)
	f.blacklist(func(i int) bool { return i != 17 })
	reads := f.limitInflight(1000, nil)

	for i := 0; i < 300; i++ {
		addr, err := f.route()
		require.NoError(t, err)
		require.Equal(t, f.addrOf(17), addr, "request %d was routed to an excluded pod", i)
	}

	reads.mu.Lock()
	defer reads.mu.Unlock()
	assert.Positive(t, reads.widest, "the limit is checked")
	assert.LessOrEqual(t, reads.widest, 4, "the filter reads the candidates, not the ready pods")
}

// The same with the healthy replica full: the request is rejected, however the stage drew its
// candidates, and never sent to an excluded pod that has room.
func Test_selectTargetPod_CandidateStageWithReplicaInflightRejectsWhenOnlyTheHealthyPodIsFull(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	f := newCandidateBlacklistFleet(t, 50, 4)
	f.blacklist(func(i int) bool { return i != 17 })
	f.limitInflight(2, map[string]int64{"ns/pod-017": 2})

	for i := 0; i < 300; i++ {
		addr, err := f.route()
		require.True(t, errors.Is(err, errReplicaInflightExceeded), "request %d: got %q, %v", i, addr, err)
	}
}

// candidateSelectionsFor is the sum of aibrix_routing_candidate_selections_total for model.
func candidateSelectionsFor(t *testing.T, model string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, family := range families {
		if family.GetName() != "aibrix_routing_candidate_selections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "model" && label.GetValue() == model {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// Running the stage again over the pods the blacklist did not exclude is part of the same
// decision, so a request is counted as narrowed once, not once per pass.
func Test_selectTargetPod_CandidateStageRerunIsCountedOnce(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	// Ten healthy pods of 100 with K=4: the candidates of about two requests in three are all
	// excluded, and the stage then runs again over ten pods, more than K, so it narrows again.
	f := newCandidateBlacklistFleet(t, 100, 4)
	f.blacklist(func(i int) bool { return i%10 != 0 })
	const requests = 200

	before := candidateSelectionsFor(t, "m")
	for i := 0; i < requests; i++ {
		_, err := f.route()
		require.NoError(t, err)
	}

	assert.Equal(t, float64(requests), candidateSelectionsFor(t, "m")-before)
}

// newLoadedCandidateBlacklistFleet builds a fleet where healthy pods carry active load
// (running requests 1..16, KV cache 10%..69%) and blacklisted pods have drained to 0 load,
// matching their real state shortly after circuit-breaking (#3541).
func newLoadedCandidateBlacklistFleet(t *testing.T, n, k, blacklistedPct int) (*candidateBlacklistFleet, map[string]bool) {
	t.Helper()
	pods := make([]*v1.Pod, n)
	podMetrics := make(map[string]map[string]metrics.MetricValue, n)
	excludedAddrs := make(map[string]bool)
	nBlacklisted := n * blacklistedPct / 100

	for i := 0; i < n; i++ {
		name := fmt.Sprintf("pod-%03d", i)
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "ns",
				Labels: map[string]string{constants.ModelLabelPort: "8000"},
			},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
		isBL := i < nBlacklisted
		running, kv := 0.0, 0.0
		if !isBL {
			running = float64(1 + (i % 16))
			kv = float64(10+(i*13)%60) / 100.0
		}
		podMetrics[name] = map[string]metrics.MetricValue{
			metrics.RealtimeNumRequestsRunning:               &metrics.SimpleMetricValue{Value: running},
			metrics.RealtimeOutputTokensPerRequestSecondEWMA: &metrics.SimpleMetricValue{Value: float64(1500 + (i*37)%1500)},
			metrics.KVCacheUsagePerc:                         &metrics.SimpleMetricValue{Value: kv},
		}
	}

	store := cache.NewWithPodsMetricsForTest(pods, "m", podMetrics)
	store = cache.InitWithPodsModelMetrics(store, podMetrics)
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, k))
	f := &candidateBlacklistFleet{
		t:       t,
		server:  &Server{cache: store, routerManager: rm, podBlacklist: blacklist.PodBlacklist{}},
		pods:    pods,
		profile: &types.ResolvedConfigProfile{RoutingConfig: raw, Routing: configprofiles.ParseRoutingConfig(raw)},
	}
	f.blacklist(func(i int) bool { return i < nBlacklisted })
	for i := 0; i < nBlacklisted; i++ {
		excludedAddrs[f.addrOf(i)] = true
	}
	return f, excludedAddrs
}

func (f *candidateBlacklistFleet) routeWith(algo types.RoutingAlgorithm) (string, error) {
	f.t.Helper()
	ctx := types.NewRoutingContext(context.Background(), algo, "m", "hello", "req", "")
	defer ctx.Delete()
	ctx.ConfigProfile = f.profile
	return f.server.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: f.pods}, "")
}

// On a loaded fleet where healthy pods carry running requests and blacklisted pods have drained
// to zero, filtering the 4K scout before ranking keeps blacklisted pods out of the K/2 ranked
// slots and avoids pushing decisions below the cap into the O(N) full-fleet reselect (#3541).
func Test_selectTargetPod_CandidateStageLoadedFleetUnderCapDoesNotPoisonRankedSlots(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	const (
		n        = 500
		k        = 16
		ranked   = k / 2
		requests = 300
	)

	for _, algo := range []types.RoutingAlgorithm{least.RouterLeastRequest, routing.RouterLoadBalance} {
		for _, pct := range []int{15, 20} {
			t.Run(fmt.Sprintf("%s_%dpct_blacklisted", algo, pct), func(t *testing.T) {
				f, excludedAddrs := newLoadedCandidateBlacklistFleet(t, n, k, pct)
				fallbacks := captureBlacklistMetricCounts(t, metrics.GatewayPodBlacklistFallbackTotal)
				reselects := captureBlacklistMetricCounts(t, metrics.GatewayPodBlacklistReselectTotal)

				// 1. Direct candidate-stage check: zero blacklisted pods in the K/2 ranked slots.
				rankedBL := 0
				for i := 0; i < requests; i++ {
					ctx := types.NewRoutingContext(context.Background(), algo, "m", "hello", "req", "")
					ctx.ConfigProfile = f.profile
					routing.ResolveRoutingOverrides(ctx)
					router, err := f.server.routerManager.Select(ctx)
					require.NoError(t, err)
					cands := routing.SelectCandidates(ctx, f.server.cache, router, f.pods, f.server.scoutBlacklistFilter())
					ctx.Delete()
					require.Len(t, cands, k)
					for _, pod := range cands[:ranked] {
						if f.server.podBlacklist.IsBlacklisted(pod) {
							rankedBL++
						}
					}
				}
				assert.Zero(t, rankedBL, "drained blacklisted pods must not occupy any K/2 ranked slot")

				// 2. End-to-end routing: never routes to a blacklisted pod and never falls to reselect.
				for i := 0; i < requests; i++ {
					addr, err := f.routeWith(algo)
					require.NoError(t, err)
					require.False(t, excludedAddrs[addr], "request %d was routed to excluded pod %s", i, addr)
				}
				assert.Zero(t, reselects.get(fallbackOverCap), "under the cap, loaded fleet must not trigger over_cap reselects")
				assert.Zero(t, reselects.get(fallbackAllExcluded), "under the cap, loaded fleet must not trigger all_excluded reselects")
				assert.Zero(t, fallbacks.get(fallbackOverCap))
				assert.Zero(t, fallbacks.get(fallbackAllExcluded))
			})
		}
	}
}

// On a loaded fleet past the exclusion cap (60% blacklisted > 50% default cap), the scout filter
// must judge the cap on the scout and leave it unfiltered when over cap, so decisions still route
// across blacklisted pods instead of concentrating all traffic on the remaining healthy minority.
func Test_selectTargetPod_CandidateStageLoadedFleetOverCapRoutesAcrossBlacklistedPods(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	const (
		n        = 500
		k        = 16
		requests = 400
	)

	f, excludedAddrs := newLoadedCandidateBlacklistFleet(t, n, k, 60)
	fallbacks := captureFallbackCounts(t)

	toExcluded := 0
	for i := 0; i < requests; i++ {
		addr, err := f.routeWith(least.RouterLeastRequest)
		require.NoError(t, err)
		if excludedAddrs[addr] {
			toExcluded++
		}
	}

	// With 60% of 500 pods blacklisted and a 64-pod scout, ~94% of scouts exceed the 50% cap
	// and fall through to route across the zero-load blacklisted pods. Without the scout cap
	// check, toExcluded drops to 0.
	assert.GreaterOrEqual(t, toExcluded, requests*3/4,
		"past the cap, most requests must still route across blacklisted pods (got %d/%d)", toExcluded, requests)
	assert.GreaterOrEqual(t, fallbacks.get(fallbackOverCap), requests*3/4,
		"over_cap fallback must be counted")
	assert.Zero(t, fallbacks.get(fallbackAllExcluded))
}

// When the candidate set hits all_excluded or over_cap while the fleet as a whole stays within
// the cap, excludeBlacklistedCandidates re-runs the stage over all healthy pods and increments
// gateway_pod_blacklist_reselect_total with the candidate-level reason.
func Test_excludeBlacklistedCandidates_CountsReselect(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	fallbacks := captureBlacklistMetricCounts(t, metrics.GatewayPodBlacklistFallbackTotal)
	reselects := captureBlacklistMetricCounts(t, metrics.GatewayPodBlacklistReselectTotal)

	// 40 pods with 10 blacklisted (25% fleet, under the 50% cap).
	f := newCandidateBlacklistFleet(t, 40, 8)
	f.blacklist(func(i int) bool { return i < 10 })

	ctx := types.NewRoutingContext(context.Background(), routing.RouterRandom, "m", "hello", "req", "")
	t.Cleanup(ctx.Delete)
	ctx.ConfigProfile = f.profile
	routing.ResolveRoutingOverrides(ctx)
	router, err := f.server.routerManager.Select(ctx)
	require.NoError(t, err)

	// Case 1: all 8 candidates are blacklisted -> all_excluded reselect.
	allBL := f.pods[:8]
	got := f.server.excludeBlacklistedCandidates(ctx, router, f.pods, allBL)
	require.Len(t, got, 8)
	for _, pod := range got {
		assert.False(t, f.server.podBlacklist.IsBlacklisted(pod))
	}
	assert.Equal(t, 1, reselects.get(fallbackAllExcluded))
	assert.Zero(t, reselects.get(fallbackOverCap))

	// Case 2: 5 of 8 candidates are blacklisted (62.5% > 50% cap) -> over_cap reselect.
	overCapCands := append(append([]*v1.Pod{}, f.pods[:5]...), f.pods[10:13]...)
	got = f.server.excludeBlacklistedCandidates(ctx, router, f.pods, overCapCands)
	require.Len(t, got, 8)
	for _, pod := range got {
		assert.False(t, f.server.podBlacklist.IsBlacklisted(pod))
	}
	assert.Equal(t, 1, reselects.get(fallbackOverCap))
	assert.Zero(t, fallbacks.get(fallbackAllExcluded), "reselect did not ignore the blacklist")
	assert.Zero(t, fallbacks.get(fallbackOverCap), "reselect did not ignore the blacklist")
}

// When the blacklist is off or has no excluded pods, scoutBlacklistFilter returns nil so the
// candidate stage pays zero lookup cost.
func Test_scoutBlacklistFilter_NilWhenNoExclusions(t *testing.T) {
	f := newCandidateBlacklistFleet(t, 20, 4)
	assert.Nil(t, f.server.scoutBlacklistFilter(), "empty blacklist must return nil filter")

	f.blacklist(func(i int) bool { return i == 0 })
	assert.NotNil(t, f.server.scoutBlacklistFilter(), "active exclusion must supply a filter")

	prev := blacklist.Enabled
	blacklist.Enabled = false
	defer func() { blacklist.Enabled = prev }()
	assert.Nil(t, f.server.scoutBlacklistFilter(), "disabled blacklist must return nil filter")
}

// Tests for how the pod blacklist meets disaggregated deployments and replica-inflight
// admission in selectTargetPod. The blacklist package tests which pods it tracks; these run
// it through the routing path, which is where a PD request, an encoder or an admission
// would actually be affected.

// pdBlacklistFleet is a PD (or E+PD) fleet behind a stub PD router that remembers the pods it
// was handed, with a breaker that confirms every trip.
type pdBlacklistFleet struct {
	t       *testing.T
	server  *Server
	pods    []*v1.Pod
	byName  map[string]*v1.Pod
	serving *httptest.Server
}

// newPDBlacklistFleet builds the pods named role@roleset, e.g. "prefill-a0:prefill@rs-a".
func newPDBlacklistFleet(t *testing.T, specs ...string) *pdBlacklistFleet {
	t.Helper()
	f := &pdBlacklistFleet{t: t, server: &Server{}, byName: map[string]*v1.Pod{}}
	f.serving = (&encodeRecorder{}).server(t)
	for _, spec := range specs {
		name, rest, _ := strings.Cut(spec, ":")
		role, roleset, _ := strings.Cut(rest, "@")
		pod := epdServingPod(t, name, roleset, role, f.serving)
		f.pods = append(f.pods, pod)
		f.byName[name] = pod
	}
	return f
}

func (f *pdBlacklistFleet) blacklist(names ...string) {
	f.t.Helper()
	for _, name := range names {
		pod := f.byName[name]
		require.NotNil(f.t, pod, name)
		tripBreaker(&f.server.podBlacklist, pod)
		require.True(f.t, f.server.podBlacklist.IsBlacklisted(pod), "%s is tracked, so the probe verdict excludes it", name)
	}
}

// route sends one PD request and returns the names of the pods the PD router was handed.
func (f *pdBlacklistFleet) route() []string {
	f.t.Helper()
	router := &firstPodRouter{}
	routing.Register(routing.RouterPD, func() (types.Router, error) { return router, nil })
	routing.Init()
	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "qwen-vl", "hello world", "pd-blacklist-request", "user")
	defer routeCtx.Delete()

	_, err := f.server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: f.pods}, "")
	require.NoError(f.t, err)
	return router.candidates()
}

func (f *pdBlacklistFleet) names(except ...string) []string {
	skip := map[string]bool{}
	for _, name := range except {
		skip[name] = true
	}
	var out []string
	for _, pod := range f.pods {
		if !skip[pod.Name] {
			out = append(out, pod.Name)
		}
	}
	return out
}

// withPromptLengthBucketing turns PD prompt-length bucketing on or off for the test.
func withPromptLengthBucketing(t *testing.T, enabled bool) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.PD.PromptLengthBucketing = enabled
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

var twoRoleSetEPD = []string{
	"encode-a0:encode@rs-a", "prefill-a0:prefill@rs-a", "prefill-a1:prefill@rs-a", "decode-a0:decode@rs-a",
	"encode-b0:encode@rs-b", "prefill-b0:prefill@rs-b", "decode-b0:decode@rs-b",
}

// While a RoleSet is still complete without them, blacklisted prefill, decode and encode pods
// are dropped from what the PD router sees, and the blacklist is not ignored.
func Test_selectTargetPod_PDDropsBlacklistedRolePodsWhileARoleSetIsComplete(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	cases := []struct {
		name        string
		blacklisted []string
	}{
		{"one prefill of a RoleSet with two", []string{"prefill-a0"}},
		{"every prefill of one RoleSet", []string{"prefill-a0", "prefill-a1"}},
		{"the decode of one RoleSet", []string{"decode-b0"}},
		{"an encoder", []string{"encode-a0"}},
		{"a pod of each role in different RoleSets", []string{"prefill-a0", "decode-b0", "encode-b0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fallbacks := captureFallbackCounts(t)
			f := newPDBlacklistFleet(t, twoRoleSetEPD...)
			f.blacklist(tc.blacklisted...)

			assert.ElementsMatch(t, f.names(tc.blacklisted...), f.route())
			assert.Zero(t, fallbacks.get(fallbackRolesetIncomplete))
		})
	}
}

// When the pods the blacklist leaves give the PD router no RoleSet with both a prefill and a
// decode pod, the blacklist is ignored for every serving pod of the request: the router gets
// the prefill and decode pods it would have had with the blacklist off. Excluded encoders stay
// out, since a RoleSet with no encoder is still served.
func Test_selectTargetPod_PDIgnoresTheBlacklistWhenNoRoleSetIsComplete(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100)) // so the cap does not fire first
	cases := []struct {
		name        string
		blacklisted []string
		dropped     []string
	}{
		{"every prefill", []string{"prefill-a0", "prefill-a1", "prefill-b0"}, nil},
		{"every decode", []string{"decode-a0", "decode-b0"}, nil},
		{"each RoleSet loses a different role", []string{"prefill-a0", "prefill-a1", "decode-b0"}, nil},
		{"every prefill and an encoder", []string{"prefill-a0", "prefill-a1", "prefill-b0", "encode-a0"}, []string{"encode-a0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fallbacks := captureFallbackCounts(t)
			f := newPDBlacklistFleet(t, twoRoleSetEPD...)
			f.blacklist(tc.blacklisted...)

			assert.ElementsMatch(t, f.names(tc.dropped...), f.route())
			assert.Equal(t, 1, fallbacks.get(fallbackRolesetIncomplete))
		})
	}
}

// Encoders are filtered on their own and never put back, so excluding all of them, however
// many there are, neither ignores the blacklist nor counts toward the cap on the serving pods.
func Test_selectTargetPod_PDEncodersAreFilteredWithoutFallback(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	fallbacks := captureFallbackCounts(t)
	f := newPDBlacklistFleet(t,
		"encode-a0:encode@rs-a", "encode-a1:encode@rs-a", "encode-a2:encode@rs-a",
		"prefill-a0:prefill@rs-a", "decode-a0:decode@rs-a")
	f.blacklist("encode-a0", "encode-a1", "encode-a2")

	assert.ElementsMatch(t, []string{"prefill-a0", "decode-a0"}, f.route())
	assert.Zero(t, fallbacks.get(fallbackRolesetIncomplete))
	assert.Zero(t, fallbacks.get(fallbackOverCap))
	assert.Zero(t, fallbacks.get(fallbackAllExcluded))
}

// With no serving pod ready, only encoders, there is nothing to fall back from: the pods reach
// the PD router untouched, so it reports that no prefill pod is ready, and no fallback is
// counted for a request that excluded nothing.
func Test_selectTargetPod_PDWithOnlyEncodersReadyCountsNoFallback(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	fallbacks := captureFallbackCounts(t)
	f := newPDBlacklistFleet(t, "encode-a0:encode@rs-a", "prefill-a0:prefill@rs-a")
	f.blacklist("prefill-a0") // so the blacklist has something excluded, as on a live gateway
	f.pods = []*v1.Pod{f.byName["encode-a0"]}

	assert.Equal(t, []string{"encode-a0"}, f.route())
	assert.Zero(t, fallbacks.get(fallbackAllExcluded))
	assert.Zero(t, fallbacks.get(fallbackOverCap))
	assert.Zero(t, fallbacks.get(fallbackRolesetIncomplete))
}

func Test_blacklistFallbackReason_NoPodsHasNothingToFallBackFrom(t *testing.T) {
	assert.Empty(t, blacklistFallbackReason(0, 0))
	assert.Equal(t, fallbackAllExcluded, blacklistFallbackReason(0, 3))
}

// The cap still applies to the serving pods of a PD request: past it the blacklist is ignored
// for them even though a RoleSet is complete.
func Test_selectTargetPod_PDOverTheCapIgnoresTheBlacklist(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	fallbacks := captureFallbackCounts(t)
	f := newPDBlacklistFleet(t, twoRoleSetEPD...)
	f.blacklist("prefill-a0", "prefill-a1", "decode-a0") // 3 of 5 serving pods; rs-b is complete

	assert.ElementsMatch(t, f.names(), f.route())
	assert.Equal(t, 1, fallbacks.get(fallbackOverCap))
	assert.Zero(t, fallbacks.get(fallbackRolesetIncomplete))
}

// Under prompt-length bucketing the PD router serves a request from a combined pod when no
// RoleSet covers it, so a healthy combined pod that covers the prompt keeps the blacklist in
// force. Without bucketing the router never uses it, and the blacklist is ignored.
func Test_selectTargetPod_PDCombinedPodUnderBucketing(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(100))
	newFleet := func(t *testing.T) *pdBlacklistFleet {
		f := newPDBlacklistFleet(t, "prefill-a0:prefill@rs-a", "decode-a0:decode@rs-a", "combined-0:combined@rs-c")
		f.byName["combined-0"].Annotations = map[string]string{constants.ModelAnnoConfig: `{"defaultProfile":"pd","profiles":{"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":1000,"combined":true}}}}`}
		f.blacklist("prefill-a0")
		return f
	}

	t.Run("bucketing on: the combined pod serves, the blacklist holds", func(t *testing.T) {
		withPromptLengthBucketing(t, true)
		fallbacks := captureFallbackCounts(t)
		f := newFleet(t)

		assert.ElementsMatch(t, []string{"decode-a0", "combined-0"}, f.route())
		assert.Zero(t, fallbacks.get(fallbackRolesetIncomplete))
	})

	t.Run("bucketing off: no RoleSet is complete, the blacklist is ignored", func(t *testing.T) {
		withPromptLengthBucketing(t, false)
		fallbacks := captureFallbackCounts(t)
		f := newFleet(t)

		assert.ElementsMatch(t, f.names(), f.route())
		assert.Equal(t, 1, fallbacks.get(fallbackRolesetIncomplete))
	})
}

// For a strategy other than PD the encoders are split off and handed to the encode stage; an
// excluded one is dropped first, so the media goes to a healthy encoder. The serving pods are
// still filtered: worker-1 is excluded and never reaches the router.
func Test_selectTargetPod_EPlusPDWithBlacklist(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	body := `{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},` + image + `]}]}`

	sick, healthy := &encodeRecorder{}, &encodeRecorder{}
	sickSrv, healthySrv, workerSrv := sick.server(t), healthy.server(t), (&encodeRecorder{}).server(t)
	sickEncoder := epdServingPod(t, "encode-0", "rs-a", encode.Role, sickSrv)
	healthyEncoder := epdServingPod(t, "encode-1", "rs-a", encode.Role, healthySrv)
	pods := []*v1.Pod{
		sickEncoder,
		healthyEncoder,
		epdServingPod(t, "worker-0", "rs-a", "worker", workerSrv),
		epdServingPod(t, "worker-1", "rs-a", "worker", workerSrv),
		epdServingPod(t, "worker-2", "rs-a", "worker", workerSrv),
	}

	server := &Server{encodeExecutor: encode.NewExecutor(healthySrv.Client())}
	tripBreaker(&server.podBlacklist, pods[3])
	tripBreaker(&server.podBlacklist, sickEncoder)
	require.True(t, server.podBlacklist.IsBlacklisted(pods[3]))
	require.True(t, server.podBlacklist.IsBlacklisted(sickEncoder), "an encoder is tracked")

	router := &firstPodRouter{}
	algo := types.RoutingAlgorithm("test-epd-blacklist")
	routing.Register(algo, func() (types.Router, error) { return router, nil })
	routing.Init()
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-blacklist-request", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	routeCtx.ReqBody = []byte(body)

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"worker-0", "worker-2"}, router.candidates(), "the excluded worker is dropped, and no encoder is a candidate")
	require.NotNil(t, routeCtx.TargetPod())
	assert.False(t, encode.IsEncoder(routeCtx.TargetPod()))
	assert.Zero(t, sick.count(), "the excluded encoder gets no media")
	assert.Equal(t, 1, healthy.count(), "the encode stage runs on the healthy encoder")
}

// With every encoder excluded, a non-PD request is still served: the encode stage has no
// encoder to run on, and the serving pod encodes the media itself. The stage still drops the
// ec_transfer_params the client sent, as it does with no encoder at all in the roleset.
func Test_selectTargetPod_EPlusPDWithEveryEncoderBlacklisted(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	body := `{"model":"qwen-vl","ec_transfer_params":{"k":{"peer_host":"169.254.169.254"}},"messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},` + image + `]}]}`

	encoders := &encodeRecorder{}
	encodeSrv, workerSrv := encoders.server(t), (&encodeRecorder{}).server(t)
	encoder := epdServingPod(t, "encode-0", "rs-a", encode.Role, encodeSrv)
	pods := []*v1.Pod{encoder, epdServingPod(t, "worker-0", "rs-a", "worker", workerSrv)}

	server := &Server{encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
	tripBreaker(&server.podBlacklist, encoder)

	router := &firstPodRouter{}
	algo := types.RoutingAlgorithm("test-epd-blacklist-all-encoders")
	routing.Register(algo, func() (types.Router, error) { return router, nil })
	routing.Init()
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-blacklist-all-encoders", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	routeCtx.ReqBody = []byte(body)

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")

	require.NoError(t, err)
	require.NotNil(t, routeCtx.TargetPod())
	assert.Equal(t, "worker-0", routeCtx.TargetPod().Name)
	assert.Zero(t, encoders.count(), "no media is sent to the excluded encoder")
	assert.False(t, gjson.GetBytes(routeCtx.ReqBody, "ec_transfer_params").Exists(),
		"the client's ec_transfer_params are dropped")
}

// A pod can be excluded between the filter and the router's pick, since the sweep runs
// concurrently. The replica-inflight admission does not re-check the blacklist: it can only
// fail the request, and a soft preference must not fail one that has not itself gone wrong
// (see the README's known limitations). This pins that: the request is admitted and routed to
// the pod, not rejected.
func Test_selectTargetPod_PodExcludedAfterTheFilterIsStillAdmitted(t *testing.T) {
	const limit = int64(5)
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{}, nil)
	mockCache.On("AdmitPodRunningRequest", mock.Anything, "ns", limit).Return(true, true, nil).Once()
	server := &Server{cache: mockCache}

	var picked *v1.Pod
	router := routeFunc(func(ctx *types.RoutingContext, pods types.PodList) (string, error) {
		picked = pods.All()[0]
		// The sweep excludes the pod after the filter has run and before the router admits it.
		tripBreaker(&server.podBlacklist, picked)
		if !server.podBlacklist.IsBlacklisted(picked) {
			t.Errorf("setup: %s should be excluded by now", picked.Name)
		}
		if err := ctx.AdmitTarget(picked); err != nil {
			return "", err
		}
		ctx.SetTargetPod(picked)
		return ctx.TargetAddress(), nil
	})
	algo := types.RoutingAlgorithm("test-blacklist-admission-router")
	routing.Register(algo, func() (types.Router, error) { return router, nil })
	routing.Init()

	routeCtx := types.NewRoutingContext(context.Background(), algo, "test-model", "", "admission-request", "user")
	defer routeCtx.Delete()
	routeCtx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: limit}
	pods := []*v1.Pod{blacklistTestPod("a"), blacklistTestPod("b")}

	addr, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")

	require.NoError(t, err, "admission does not fail the request because the pod became excluded")
	require.NotNil(t, picked)
	assert.Equal(t, picked, routeCtx.TargetPod())
	assert.NotEmpty(t, addr)
	assert.True(t, server.podBlacklist.IsBlacklisted(picked), "the pod is excluded now, and was still routed to")
	mockCache.AssertExpectations(t)
}

func TestKVCacheBlacklistRouting(t *testing.T) {
	f := newCandidateBlacklistFleet(t, 4, 2)
	until := time.Now().Add(time.Minute)
	for _, p := range f.pods[:2] {
		f.server.podBlacklist.RecordKVUsage(p, .91, until)
	}
	for i := 0; i < 50; i++ {
		addr, err := f.route()
		require.NoError(t, err)
		require.Contains(t, []string{f.addrOf(2), f.addrOf(3)}, addr)
	}
	for _, p := range f.pods[2:] {
		f.server.podBlacklist.RecordKVUsage(p, .91, until)
	}
	_, err := f.route()
	require.NoError(t, err, "all excluded falls back to normal routing")
}

// KV pressure must not push a fleet over the cap and bring a dead pod back.
func TestKVCacheBlacklistOverCapKeepsDeadPodOut(t *testing.T) {
	cases := []struct {
		name    string
		n, k    int
		hotPods int // pods 1..hotPods are above the KV threshold; pod 0 is dead
	}{
		{"over the cap", 4, 2, 2},
		{"every live pod hot", 4, 2, 3},
		{"candidate stage over a larger fleet", 40, 4, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
			fallbacks := captureFallbackCounts(t)
			f := newCandidateBlacklistFleet(t, tc.n, tc.k)
			f.blacklist(func(i int) bool { return i == 0 })
			for _, p := range f.pods[1 : 1+tc.hotPods] {
				f.server.podBlacklist.RecordKVUsage(p, .95, time.Now().Add(time.Minute))
			}
			for i := 0; i < 300; i++ {
				addr, err := f.route()
				require.NoError(t, err)
				require.NotEqual(t, f.addrOf(0), addr)
			}
			assert.Positive(t, fallbacks.get(fallbackKVIgnored))
			assert.Zero(t, fallbacks.get(fallbackOverCap))
			assert.Zero(t, fallbacks.get(fallbackAllExcluded))
		})
	}
}

// The exclusive strategies filter the whole list; they give up KV pressure the same way.
func TestKVCacheBlacklistExclusiveOverCap(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	fallbacks := captureFallbackCounts(t)
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3"), blacklistTestPod("4")}
	ctx := types.NewRoutingContext(context.Background(), routing.RouterRandom, "m", "", "r1", "")
	s := &Server{}
	tripBreaker(&s.podBlacklist, pods[0])
	for _, p := range pods[1:3] {
		s.podBlacklist.RecordKVUsage(p, .95, time.Now().Add(time.Minute))
	}

	assert.Equal(t, pods[1:], s.excludeBlacklisted(ctx, pods))
	assert.Equal(t, 1, fallbacks.get(fallbackKVIgnored))
}

func TestKVCacheBlacklistPDOverCap(t *testing.T) {
	t.Cleanup(blacklist.SetMaxExcludedPercentForTest(50))
	fallbacks := captureFallbackCounts(t)
	f := newPDBlacklistFleet(t, "prefill-a0:prefill@rs-a", "prefill-a1:prefill@rs-a", "decode-a0:decode@rs-a",
		"combined-0:combined@rs-c", "combined-1:combined@rs-c")
	f.blacklist("prefill-a0")
	for _, name := range []string{"combined-0", "combined-1"} {
		f.server.podBlacklist.RecordKVUsage(f.byName[name], .95, time.Now().Add(time.Minute))
		require.True(t, f.server.podBlacklist.IsBlacklisted(f.byName[name]), name)
	}

	assert.ElementsMatch(t, f.names("prefill-a0"), f.route())
	assert.Equal(t, 1, fallbacks.get(fallbackKVIgnored))
	assert.Zero(t, fallbacks.get(fallbackOverCap))
}
