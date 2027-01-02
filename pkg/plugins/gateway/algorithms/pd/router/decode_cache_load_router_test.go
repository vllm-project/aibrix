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

package router

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

// warmDecodeRouter builds the hybrid fixture with both decode pods carrying
// scraped metrics, so the cache_load policy scores them (cold pods take the
// metric-free cold-start score and no policy runs).
func warmDecodeRouter(t *testing.T) *pdRouter {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	r.cache = cache.NewWithPodsMetricsForTest(decodeCreditPodList().Pods, "token-load-model", map[string]map[string]metrics.MetricValue{
		"decode-0": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}, metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.1}},
		"decode-1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}, metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.1}},
	})
	return r
}

// seedDecodePrefix credits decode-1 with the hybrid message's prefix in the
// shared table, as a prior admitted turn would have.
func seedDecodePrefix(t *testing.T, r *pdRouter, model string) {
	t.Helper()
	hashes := r.prefixCacheIndexer.GetPrefixHashes([]byte(hybridTestMessage))
	require.NotEmpty(t, hashes)
	r.prefixCacheIndexer.AddPrefix(hashes, model, burstPodKey("decode-1"))
}

func cacheLoadRoute(t *testing.T, r *pdRouter) string {
	t.Helper()
	ctx := hybridRequest(t, "steer", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })
	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)
	return addr
}

func hostOf(t *testing.T, addr string) string {
	t.Helper()
	host, _, found := strings.Cut(addr, ":")
	require.True(t, found, "Route must return host:port, got %q", addr)
	return host
}

// cache_load selected: the pick follows the prefix match to decode-1 even
// though decode-0 is less loaded.
func TestCacheLoadDecode_AffinitySteersPick(t *testing.T) {
	r := warmDecodeRouter(t)
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	seedDecodePrefix(t, r, "token-load-model")
	// decode-1, the pod holding the prefix, is the (slightly) more loaded one:
	// 7 vs 8 pending is a 12.5% load gap, inside the affinity weight.
	for i := 0; i < 7; i++ {
		r.pendingDecodeTracker.AddPendingDecode("k", burstPodKey("decode-0"))
	}
	for i := 0; i < 8; i++ {
		r.pendingDecodeTracker.AddPendingDecode("k", burstPodKey("decode-1"))
	}

	addr := cacheLoadRoute(t, r)
	assert.Equal(t, "127.0.0.101", hostOf(t, addr), "affinity must pull the pick onto the matched pod")
}

// A load-only policy with the flag off: decode pod keys in the shared table
// are not consulted and the pick is least-loaded (decode-0).
func TestCacheLoadDecode_FlagOffIgnoresIndex(t *testing.T) {
	r := warmDecodeRouter(t)
	require.False(t, aibrixDecodePrefixAffinity, "this test covers the flag-off path")
	seedDecodePrefix(t, r, "token-load-model")
	r.pendingDecodeTracker.AddPendingDecode("k", burstPodKey("decode-1"))

	addr := cacheLoadRoute(t, r)
	assert.Equal(t, "127.0.0.100", hostOf(t, addr), "with affinity off the pick must follow load only")
}

// The flag on but a load-only policy: the decode keys are likewise ignored.
func TestCacheLoadDecode_LoadOnlyPolicyIgnoresIndex(t *testing.T) {
	r := warmDecodeRouter(t)
	enableDecodePrefixAffinity(t)
	// default policy (load_balancing), no cache_load
	seedDecodePrefix(t, r, "token-load-model")
	r.pendingDecodeTracker.AddPendingDecode("k", burstPodKey("decode-1"))

	addr := cacheLoadRoute(t, r)
	assert.Equal(t, "127.0.0.100", hostOf(t, addr), "load-only policies must not consult the decode credits")
}

// The load guard: an overloaded or KV-full decode pod gets no prefix match, so
// affinity cannot choose it.
func TestCacheLoadDecode_LoadGuardWithholdsAffinity(t *testing.T) {
	r := warmDecodeRouter(t)
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	seedDecodePrefix(t, r, "token-load-model")
	hashes := r.prefixCacheIndexer.GetPrefixHashes([]byte(hybridTestMessage))
	pods := decodeCreditPodList().Pods[1:]
	d0, d1 := burstPodKey("decode-0"), burstPodKey("decode-1")
	ctx := hybridRequest(t, "guard", 4000, "session-A")
	match := func(counts, free map[string]float64) map[string]int {
		return r.decodePrefixMatches(ctx, pods, pd.CacheLoadDecodePolicy{}, hashes, counts, free, map[string]bool{d0: true, d1: true})
	}

	got := match(map[string]float64{d0: 1, d1: 1}, map[string]float64{d0: 90, d1: 90})
	assert.Contains(t, got, d1, "control: a healthy matched pod keeps its match")

	got = match(map[string]float64{d0: 0, d1: 12}, map[string]float64{d0: 90, d1: 90})
	assert.NotContains(t, got, d1, "an overloaded pod must not get affinity")

	got = match(map[string]float64{d0: 1, d1: 1}, map[string]float64{d0: 90, d1: 5})
	assert.NotContains(t, got, d1, "a KV-full pod must not get affinity")
}

// Credits applied by the real updater goroutine land in the shared table and
// are visible to the next request's decode match.
func TestDecodePrefixAffinity_UpdaterAppliesDecodeCredit(t *testing.T) {
	r := warmDecodeRouter(t)
	enableDecodePrefixAffinity(t)
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })
	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	r.startPrefixUpdater()
	t.Cleanup(func() { close(r.prefixUpdateCh) })
	key := decodePickKey(t, addr)
	require.Eventually(t, func() bool {
		m := r.prefixCacheIndexer.MatchPrefixHashes(
			r.prefixCacheIndexer.GetPrefixHashes([]byte(hybridTestMessage)), ctx.Model,
			map[string]struct{}{key: {}})
		return len(m) > 0
	}, 2*time.Second, 10*time.Millisecond, "updater must apply the decode credit")
}

// A pod whose KV usage was not scraped looks fully free to the snapshot, so it
// must get no affinity instead of keeping a match a KV-full pod could hold.
func TestCacheLoadDecode_UnknownKVUsageWithholdsAffinity(t *testing.T) {
	r := warmDecodeRouter(t)
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	seedDecodePrefix(t, r, "token-load-model")
	hashes := r.prefixCacheIndexer.GetPrefixHashes([]byte(hybridTestMessage))
	pods := decodeCreditPodList().Pods[1:]
	d0, d1 := burstPodKey("decode-0"), burstPodKey("decode-1")
	ctx := hybridRequest(t, "kv-unknown", 4000, "session-A")
	counts := map[string]float64{d0: 1, d1: 1}
	free := map[string]float64{d0: 100, d1: 100}

	got := r.decodePrefixMatches(ctx, pods, pd.CacheLoadDecodePolicy{}, hashes, counts, free, map[string]bool{d0: true, d1: true})
	assert.Contains(t, got, d1, "control: a pod with scraped KV usage keeps its match")

	got = r.decodePrefixMatches(ctx, pods, pd.CacheLoadDecodePolicy{}, hashes, counts, free, map[string]bool{d0: true, d1: false})
	assert.NotContains(t, got, d1, "a pod with unknown KV usage must not get affinity")
}

// The decode load-imbalance fast path narrows to one pod before prefix matches
// exist. Under cache_load it must stand down so a mid-load pod holding the
// prefix can still win: loads 0 / 3 (matched) / 16 spread past the default
// fast-path threshold of 16, and the scores favor the matched pod
// (3/16 - 0.25 < 0).
func TestCacheLoadDecode_SkipsFastPathSoMatchedMidLoadPodWins(t *testing.T) {
	pods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
		burstPod("decode-2", "decode", "127.0.0.102"),
	}
	kv := &metrics.SimpleMetricValue{Value: 0.1}
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	r.cache = cache.NewWithPodsMetricsForTest(pods, "token-load-model", map[string]map[string]metrics.MetricValue{
		"decode-0": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}, metrics.KVCacheUsagePerc: kv},
		"decode-1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 3}, metrics.KVCacheUsagePerc: kv},
		"decode-2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 16}, metrics.KVCacheUsagePerc: kv},
	})
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	seedDecodePrefix(t, r, "token-load-model")

	fast, _, _, _, _, _, _ := r.loadImbalanceSelectDecodePod(hybridRequest(t, "probe", 4000, "session-A"), append([]*v1.Pod{}, pods[1:]...))
	require.NotNil(t, fast, "the fixture must trigger the decode fast path")
	require.Equal(t, "decode-0", fast.Name)

	ctx := hybridRequest(t, "steer", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })
	addr, err := r.Route(ctx, &utils.PodArray{Pods: pods})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.101", hostOf(t, addr), "the matched mid-load pod must beat the fast path's idle pick")

	// A load-only policy: the fast path still decides.
	r.decodePolicy = pd.LoadBalancingDecodePolicy{}
	ctx = hybridRequest(t, "no-affinity", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })
	addr, err = r.Route(ctx, &utils.PodArray{Pods: pods})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.100", hostOf(t, addr), "load-only policies keep the load fast path")
}

// When every decode pod is withheld (overloaded, KV-full or unknown KV), the
// result is an empty non-nil map, so the pick still counts as a prefix miss.
func TestCacheLoadDecode_AllPodsWithheldIsEmptyNotNil(t *testing.T) {
	r := warmDecodeRouter(t)
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	seedDecodePrefix(t, r, "token-load-model")
	hashes := r.prefixCacheIndexer.GetPrefixHashes([]byte(hybridTestMessage))
	pods := decodeCreditPodList().Pods[1:]
	d0, d1 := burstPodKey("decode-0"), burstPodKey("decode-1")
	ctx := hybridRequest(t, "all-withheld", 4000, "session-A")

	got := r.decodePrefixMatches(ctx, pods, pd.CacheLoadDecodePolicy{}, hashes,
		map[string]float64{d0: 1, d1: 1}, map[string]float64{d0: 100, d1: 100}, map[string]bool{d0: false, d1: false})
	require.NotNil(t, got, "withheld-everywhere must be a miss, not 'affinity inactive'")
	assert.Empty(t, got)
}

// The fast path steps aside for cache_load, which must score every decode pod,
// and stays for load-only policies.
func TestDecodeFastPathPick_CacheLoadScoresEveryPod(t *testing.T) {
	pod := burstPod("decode-0", "decode", "127.0.0.100")
	ctx := hybridRequest(t, "fp", 100, "")
	assert.Nil(t, decodeFastPathPick(ctx, pod, pd.CacheLoadDecodePolicy{}), "cache_load scores every pod")
	assert.Same(t, pod, decodeFastPathPick(ctx, pod, pd.LoadBalancingDecodePolicy{}), "load-only policies keep the fast path")
	assert.Same(t, pod, decodeFastPathPick(ctx, pod, nil), "no policy keeps the fast path")
}
