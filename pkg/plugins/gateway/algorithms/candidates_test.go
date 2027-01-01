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

package routingalgorithms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

func candidatePods(n int) []*v1.Pod {
	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = makeLBPod(fmt.Sprintf("pod-%03d", i), fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	return pods
}

func candidateCtx(t *testing.T, resolved string) *types.RoutingContext {
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(resolved), "m1", "hello", "req", "")
	t.Cleanup(ctx.Delete)
	ctx.ResolvedStrategy = resolved
	return ctx
}

func requireDistinctSubset(t *testing.T, got, ready []*v1.Pod) {
	t.Helper()
	inReady := make(map[*v1.Pod]bool, len(ready))
	for _, pod := range ready {
		inReady[pod] = true
	}
	seen := make(map[*v1.Pod]bool, len(got))
	for _, pod := range got {
		require.True(t, inReady[pod], "candidate %s is not a ready pod", pod.Name)
		require.False(t, seen[pod], "candidate %s appears twice", pod.Name)
		seen[pod] = true
	}
}

// estimator is a strategy whose candidate estimate of pod i is scores[pod].
type estimator struct {
	scores   map[*v1.Pod]float64
	polarity types.Polarity
	err      error
	calls    int
	seen     int // pods in the last CandidateScores call
}

func (e *estimator) Route(*types.RoutingContext, types.PodList) (string, error) { return "", nil }
func (e *estimator) ScoreAll(*types.RoutingContext, types.PodList) ([]float64, []bool, error) {
	panic("the candidate stage must not call ScoreAll")
}
func (e *estimator) Polarity() types.Polarity { return e.polarity }
func (e *estimator) CandidateScores(_ *types.RoutingContext, list types.PodList) ([]float64, []bool, error) {
	e.calls++
	e.seen = list.Len()
	if e.err != nil {
		return nil, nil, e.err
	}
	pods := list.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))
	for i, pod := range pods {
		scores[i], scored[i] = e.scores[pod], true
	}
	return scores, scored, nil
}

// scoreByIndex scores pods[i] as i.
func scoreByIndex(pods []*v1.Pod, polarity types.Polarity) *estimator {
	e := &estimator{scores: make(map[*v1.Pod]float64, len(pods)), polarity: polarity}
	for i, pod := range pods {
		e.scores[pod] = float64(i)
	}
	return e
}

// plainRouter routes but has no estimate, like random.
type plainRouter struct{}

func (plainRouter) Route(*types.RoutingContext, types.PodList) (string, error) { return "", nil }

// plainScorer scores but has no estimate.
type plainScorer struct{}

func (plainScorer) ScoreAll(*types.RoutingContext, types.PodList) ([]float64, []bool, error) {
	panic("the candidate stage must not call ScoreAll")
}
func (plainScorer) Polarity() types.Polarity { return types.PolarityLeast }

func blendOf(parts map[string]types.PodScorer, weights map[string]int) *multiStrategyRouter {
	m := &multiStrategyRouter{config: &MultiRouterConfig{}, scorers: parts}
	for _, name := range []string{"a", "b", "c"} {
		if w, ok := weights[name]; ok {
			m.config.Items = append(m.config.Items, RouterItem{Name: name, Coefficient: w})
		}
	}
	return m
}

func TestSelectCandidates_KeepsAllPodsWhenNotApplicable(t *testing.T) {
	pods := candidatePods(40)
	router := scoreByIndex(pods, types.PolarityMost)
	cases := []struct {
		name     string
		resolved string
		k        int
	}{
		{"disabled", "least-request:1,load-balance:1", 0},
		{"negative K", "load-balance", -1},
		{"K covers every pod", "load-balance", 40},
		{"global-view strategy", "vtc-basic", 8},
		{"blend with a global-view strategy", "least-request:1,vtc-basic:1", 8},
		{"session pin", "session-affinity", 8},
		{"unparseable strategy", "", 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectCandidates(candidateCtx(t, tc.resolved), nil, router, pods, tc.k)
			assert.Equal(t, pods, got)
		})
	}
	assert.Zero(t, router.calls, "no estimate is computed when the stage does not apply")
}

// The best K/2 estimates come first, best first; the other K/2 slots are random pods from the
// rest. With 100 pods a scout of 4K = 64 would cover most of them, so all are estimated.
func TestSelectCandidates_KeepsBestEstimatesPlusRandomSlots(t *testing.T) {
	pods := candidatePods(100)
	for _, tc := range []struct {
		polarity types.Polarity
		best     func(rank int) *v1.Pod
	}{
		{types.PolarityMost, func(rank int) *v1.Pod { return pods[99-rank] }},
		{types.PolarityLeast, func(rank int) *v1.Pod { return pods[rank] }},
	} {
		router := scoreByIndex(pods, tc.polarity)
		explored := map[*v1.Pod]bool{}
		nextBestAfterRanked := 0
		const trials = 200
		for trial := 0; trial < trials; trial++ {
			got := selectCandidates(candidateCtx(t, "load-balance"), nil, router, pods, 16)
			requireDistinctSubset(t, got, pods)
			require.Len(t, got, 16)
			for rank := 0; rank < 8; rank++ {
				require.Same(t, tc.best(rank), got[rank], "rank %d", rank)
			}
			// Pin the split from above too: if more than K/2 slots were ranked, the slot after
			// the ranked half would hold the 9th best pod on every trial. Drawn at random from
			// the 92 pods left, it does so about 1 time in 92.
			if got[8] == tc.best(8) {
				nextBestAfterRanked++
			}
			for _, pod := range got[8:] {
				explored[pod] = true
			}
		}
		assert.Less(t, nextBestAfterRanked, trials/10, "only K/2 slots are ranked; the rest are random")
		assert.Greater(t, len(explored), 70, "the random slots reach across the rest of the fleet")
	}
}

// K = 1 ranks no slot, so it does not estimate at all.
func TestSelectCandidates_KOneSkipsEstimates(t *testing.T) {
	pods := candidatePods(10)
	e := scoreByIndex(pods, types.PolarityMost)
	got := selectCandidates(candidateCtx(t, "load-balance"), nil, e, pods, 1)
	requireDistinctSubset(t, got, pods)
	require.Len(t, got, 1)
	assert.Zero(t, e.calls, "no estimate is computed when no slot is ranked")
}

// A small K still ranks K/2 of its slots.
func TestSelectCandidates_SmallK(t *testing.T) {
	pods := candidatePods(10) // a scout of 4K covers most of these, so every pod is estimated
	for _, k := range []int{2, 3} {
		got := selectCandidates(candidateCtx(t, "load-balance"), nil, scoreByIndex(pods, types.PolarityLeast), pods, k)
		requireDistinctSubset(t, got, pods)
		require.Len(t, got, k)
		assert.Same(t, pods[0], got[0])
	}
}

// The estimates are blended like the router blends its scores: a prefix holder that is also
// idle beats both a busy holder and an idle pod without the prefix.
func TestSelectCandidates_BlendsStrategiesUnderOneBudget(t *testing.T) {
	pods := candidatePods(60)
	prefix := &estimator{scores: map[*v1.Pod]float64{}, polarity: types.PolarityMost}
	load := &estimator{scores: map[*v1.Pod]float64{}, polarity: types.PolarityLeast}
	for i := 0; i < 10; i++ {
		prefix.scores[pods[i]] = 100 // pods 0-9 hold the prefix
	}
	for i := 0; i < 5; i++ {
		load.scores[pods[i]] = 10 // pods 0-4 are busy
	}
	router := blendOf(map[string]types.PodScorer{"a": prefix, "b": load}, map[string]int{"a": 1, "b": 1})
	for trial := 0; trial < 50; trial++ {
		got := selectCandidates(candidateCtx(t, "prefix-cache:1,load-balance:1"), nil, router, pods, 10)
		requireDistinctSubset(t, got, pods)
		require.Len(t, got, 10)
		assert.ElementsMatch(t, pods[5:10], got[:5], "the idle holders rank first")
	}

	// A weight shifts the balance: with the load signal weighted 3:1, an idle pod without the
	// prefix (0.75) outranks a busy holder (0.25) for the ranked slots after the idle holders (1.0).
	router = blendOf(map[string]types.PodScorer{"a": prefix, "b": load}, map[string]int{"a": 1, "b": 3})
	got := selectCandidates(candidateCtx(t, "prefix-cache:1,load-balance:3"), nil, router, pods, 16)
	assert.ElementsMatch(t, pods[5:10], got[:5])
	for _, pod := range got[5:8] {
		assert.NotContains(t, pods[:5], pod, "a busy holder does not take a ranked slot over an idle pod")
	}
}

// The weights decide the order strictly. A prefix holder that is busy competes with an idle pod
// that does not hold the prefix. Weighted 3:1 toward prefix, the holder ranks first on every
// request (0.75 against 0.25); weighted 1:3 toward load, the idle pod does. Equal shares would
// tie them at 0.5 and order them at random, which these trials would catch.
func TestSelectCandidates_WeightsOrderStrictly(t *testing.T) {
	pods := candidatePods(12)
	holder, idle := pods[0], pods[1]
	prefix := &estimator{scores: map[*v1.Pod]float64{holder: 100}, polarity: types.PolarityMost}
	load := &estimator{scores: map[*v1.Pod]float64{}, polarity: types.PolarityLeast}
	for _, pod := range pods {
		if pod != idle {
			load.scores[pod] = 10
		}
	}
	for _, tc := range []struct {
		resolved      string
		weights       map[string]int
		first, second *v1.Pod
	}{
		{"prefix-cache:3,load-balance:1", map[string]int{"a": 3, "b": 1}, holder, idle},
		{"prefix-cache:1,load-balance:3", map[string]int{"a": 1, "b": 3}, idle, holder},
	} {
		router := blendOf(map[string]types.PodScorer{"a": prefix, "b": load}, tc.weights)
		for trial := 0; trial < 50; trial++ {
			got := selectCandidates(candidateCtx(t, tc.resolved), nil, router, pods, 4)
			require.Len(t, got, 4)
			require.Same(t, tc.first, got[0], "%s, trial %d", tc.resolved, trial)
			require.Same(t, tc.second, got[1], "%s, trial %d", tc.resolved, trial)
		}
	}
}

// A strategy without an estimate, or whose estimate fails, adds the same 0 to every pod: it
// takes part in the weights but does not reorder pods. With no estimate at all, the K pods are
// drawn at random.
func TestSelectCandidates_StrategiesWithoutEstimates(t *testing.T) {
	pods := candidatePods(60)
	ranked := scoreByIndex(pods, types.PolarityMost)
	failing := &estimator{err: errors.New("no counts"), polarity: types.PolarityLeast}

	router := blendOf(map[string]types.PodScorer{"a": ranked, "b": plainScorer{}, "c": failing}, map[string]int{"a": 1, "b": 5, "c": 5})
	got := selectCandidates(candidateCtx(t, "least-request:1,load-balance:1"), nil, router, pods, 8)
	assert.Equal(t, []*v1.Pod{pods[59], pods[58], pods[57], pods[56]}, got[:4])
	assert.Equal(t, 1, failing.calls)

	for _, router := range []types.Router{
		plainRouter{},
		nil,
		blendOf(map[string]types.PodScorer{"a": plainScorer{}, "b": failing}, map[string]int{"a": 1, "b": 1}),
	} {
		got := selectCandidates(candidateCtx(t, "random"), nil, router, pods, 8)
		requireDistinctSubset(t, got, pods)
		require.Len(t, got, 8)
	}
}

// Pods the estimates cannot tell apart share the ranked slots across requests, so the holders
// of a hot prefix, or an idle fleet, are not narrowed to the same few pods.
func TestSelectCandidates_SpreadsEqualEstimates(t *testing.T) {
	pods := candidatePods(30)
	holders := &estimator{scores: map[*v1.Pod]float64{}, polarity: types.PolarityMost}
	for _, pod := range pods[:20] {
		holders.scores[pod] = 100
	}
	seen := map[*v1.Pod]bool{}
	for trial := 0; trial < 300; trial++ {
		got := selectCandidates(candidateCtx(t, "prefix-cache"), nil, holders, pods, 6)
		for _, pod := range got[:3] {
			require.Contains(t, pods[:20], pod, "ranked slots go to holders")
			seen[pod] = true
		}
	}
	assert.Len(t, seen, 20, "every holder takes a ranked slot some of the time")
}

// finder is an estimator that also finds its best pods directly, like prefix-cache.
type finder struct {
	*estimator
	found []*v1.Pod
}

func (f finder) FindCandidates(_ *types.RoutingContext, _ types.PodList, max int) []*v1.Pod {
	return f.found[:min(max, len(f.found))]
}

// On a large fleet only a scout of 4K random pods plus the pods a finder returns is estimated,
// and the found pods compete for the ranked slots like the others.
func TestSelectCandidates_EstimatesABoundedScout(t *testing.T) {
	pods := candidatePods(2000)
	e := scoreByIndex(pods, types.PolarityMost)
	f := finder{estimator: e, found: []*v1.Pod{pods[1999], pods[1998], pods[1999]}}
	for trial := 0; trial < 50; trial++ {
		got := selectCandidates(candidateCtx(t, "prefix-cache"), nil, f, pods, 16)
		requireDistinctSubset(t, got, pods)
		require.Len(t, got, 16)
		assert.LessOrEqual(t, e.seen, 4*16+2, "the scout is 4K random pods plus the found ones")
		assert.Same(t, pods[1999], got[0], "a found pod with the best estimate ranks first")
		assert.Same(t, pods[1998], got[1])
		for rank := 1; rank < 8; rank++ {
			assert.Greater(t, e.scores[got[rank-1]], e.scores[got[rank]], "ranked slots are in estimate order")
		}
	}

	// Without a finder, the scout is random: the best pod of the fleet is ranked only when the
	// scout drew it, and the stage's work stays bounded by K.
	plain := scoreByIndex(pods, types.PolarityMost)
	got := selectCandidates(candidateCtx(t, "load-balance"), nil, plain, pods, 16)
	require.Len(t, got, 16)
	assert.Equal(t, 4*16, plain.seen)
}

// TestSelectCandidates_LargeSample covers the branch that draws from a permutation when the
// sample is more than half of the ready pods.
func TestSelectCandidates_LargeSample(t *testing.T) {
	pods := candidatePods(30)
	for _, router := range []types.Router{plainRouter{}, scoreByIndex(pods, types.PolarityMost)} {
		for trial := 0; trial < 200; trial++ {
			got := selectCandidates(candidateCtx(t, "least-request"), nil, router, pods, 25)
			requireDistinctSubset(t, got, pods)
			require.Len(t, got, 25)
		}
	}
}

// TestSelectCandidates_SamplesUniformly checks that without estimates every pod is about equally
// likely to be a candidate, so the stage does not bias load toward part of the fleet.
func TestSelectCandidates_SamplesUniformly(t *testing.T) {
	const n, k, trials = 50, 5, 20000
	pods := candidatePods(n)
	counts := make(map[*v1.Pod]int, n)
	for trial := 0; trial < trials; trial++ {
		for _, pod := range selectCandidates(candidateCtx(t, "random"), nil, plainRouter{}, pods, k) {
			counts[pod]++
		}
	}
	want := float64(trials*k) / n // 2000
	for _, pod := range pods {
		assert.InDelta(t, want, float64(counts[pod]), want*0.15, "pod %s", pod.Name)
	}
}

// A pod that is already at the profile's inflight cap is about to be dropped by the Redis
// filter, so the stage must not spend a ranked slot on it. In-memory counts say which pods those
// are; the read is bounded by the scout, not the fleet.
func TestSelectCandidates_ExcludesPodsAtInflightCapBeforeRanking(t *testing.T) {
	const k, ranked = 8, 4
	pods := candidatePods(200)
	atCap := pods[196:200]
	found := []*v1.Pod{pods[199], pods[198], pods[197], pods[196], pods[195], pods[194], pods[193], pods[192]}

	approx := make(map[string]int64, len(pods))
	for _, pod := range pods {
		approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 0
	}
	for _, pod := range atCap {
		approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 4
	}
	c := &countingCache{Cache: cache.NewWithPodsForTest(pods, "m1"), approx: approx}

	ctx := candidateCtx(t, "prefix-cache")
	ctx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: 4}
	e := scoreByIndex(pods, types.PolarityMost)
	got := selectCandidates(ctx, c, finder{estimator: e, found: found}, pods, k)

	require.Len(t, got, k)
	assert.Equal(t, []*v1.Pod{pods[195], pods[194], pods[193], pods[192]}, got[:ranked],
		"the ranked slots skip the pods at the cap and go to the best pods below it")
	for _, pod := range got[:ranked] {
		assert.NotContains(t, atCap, pod)
	}
	require.Len(t, c.approxSizes, 1, "one in-memory read per stage")
	assert.LessOrEqual(t, c.approxSizes[0], 4*k+k, "the read covers the scout only")
	assert.Less(t, c.approxSizes[0], len(pods), "the read is smaller than the fleet")
}

// When every scouted pod looks saturated, the stage keeps the scout and still returns K pods.
// The Redis filter owns the 429; this check must not turn a recoverable ranking into an empty set.
func TestSelectCandidates_KeepsScoutWhenEveryPodIsAtCap(t *testing.T) {
	pods := candidatePods(10)
	approx := make(map[string]int64, len(pods))
	for _, pod := range pods {
		approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 2
	}
	c := &countingCache{Cache: cache.NewWithPodsForTest(pods, "m1"), approx: approx}

	ctx := candidateCtx(t, "load-balance")
	ctx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: 2}
	got := selectCandidates(ctx, c, scoreByIndex(pods, types.PolarityMost), pods, 4)

	require.Len(t, got, 4, "the soft fallback still returns K candidates")
	assert.Equal(t, []*v1.Pod{pods[9], pods[8]}, got[:2], "the fallback ranks the scout as usual")
}

// The check exists only when the request has a cap and the cache can answer from memory. With no
// cap, no cache, or a cache without the optional provider, ranking is unchanged.
func TestSelectCandidates_NoInflightCapSkipsTheCountRead(t *testing.T) {
	pods := candidatePods(40)
	approx := make(map[string]int64, len(pods))
	for _, pod := range pods {
		approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 10
	}
	full := &countingCache{Cache: cache.NewWithPodsForTest(pods, "m1"), approx: approx}
	e := scoreByIndex(pods, types.PolarityMost)
	top := []*v1.Pod{pods[39], pods[38], pods[37], pods[36], pods[35], pods[34], pods[33], pods[32]}
	want := []*v1.Pod{pods[39], pods[38], pods[37], pods[36]}

	uncapped := candidateCtx(t, "load-balance")
	got := selectCandidates(uncapped, full, e, pods, 8)
	assert.Equal(t, want, got[:4])
	assert.Empty(t, full.approxSizes, "no cap, so no in-memory count read")

	noProvider := &struct{ cache.Cache }{cache.NewWithPodsForTest(pods, "m1")}
	capped := candidateCtx(t, "load-balance")
	capped.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: 4}
	for name, c := range map[string]cache.Cache{"nil cache": nil, "cache without provider": noProvider} {
		e := scoreByIndex(pods, types.PolarityMost)
		got := selectCandidates(capped, c, finder{estimator: e, found: top}, pods, 8)
		assert.Equal(t, want, got[:4], name)
	}
}

func TestBestIndices(t *testing.T) {
	scores := []float64{3, 9, 1, 9, 5}
	got := bestIndices(scores, 3)
	require.Len(t, got, 3)
	assert.ElementsMatch(t, []int{1, 3}, got[:2])
	assert.Equal(t, 4, got[2])
	assert.Len(t, bestIndices(scores, 10), 5)
	assert.Empty(t, bestIndices(scores, 0))
}

// countingCache answers exact running counts (counting the reads) and in-memory estimates.
type countingCache struct {
	cache.Cache
	exact, approx map[string]int64
	exactReads    int
	approxSizes   []int // pods passed to each in-memory count read
}

func (c *countingCache) GetPodsRunningRequests([]*v1.Pod) (map[string]int64, error) {
	c.exactReads++
	return c.exact, nil
}

func (c *countingCache) GetPodsRunningRequestsApprox(pods []*v1.Pod) map[string]int64 {
	c.approxSizes = append(c.approxSizes, len(pods))
	return c.approx
}

// The load estimates read memory, not Redis, and they never stand in for the exact counts that
// the gate and the router read for the candidates afterwards.
func TestLoadEstimatesReadNoExactCounts(t *testing.T) {
	pods := candidatePods(20)
	c := &countingCache{Cache: cache.NewWithPodsForTest(pods, "m1"), exact: map[string]int64{}, approx: map[string]int64{}}
	for i, pod := range pods {
		key := utils.GeneratePodKey(pod.Namespace, pod.Name)
		c.approx[key] = int64(i) // pod-000 looks idle in memory
		c.exact[key] = 50
	}
	c.exact[utils.GeneratePodKey(pods[0].Namespace, pods[0].Name)] = 0

	lb := &loadBalanceRouter{cache: c}
	lr := least.NewLeastRequestTopKRouterWithCache(c)
	for _, scorer := range []types.CandidateScorer{lb, lr} {
		ctx := candidateCtx(t, "load-balance")
		ctx.StartRunningRequestsSnapshot()
		c.exactReads = 0
		scores, scored, err := scorer.CandidateScores(ctx, &utils.PodArray{Pods: pods})
		require.NoError(t, err)
		require.Len(t, scores, len(pods))
		for i := range scored {
			require.True(t, scored[i], "pod %d is scored", i)
		}
		assert.Less(t, scores[0], scores[19], "the estimate follows the in-memory counts")
		assert.Zero(t, c.exactReads, "estimates read no exact counts")

		counts, err := ctx.RunningRequests(pods[:4], c.GetPodsRunningRequests)
		require.NoError(t, err)
		assert.Equal(t, int64(50), counts[utils.GeneratePodKey(pods[1].Namespace, pods[1].Name)],
			"a later reader gets the exact count, not the estimate")
		assert.Equal(t, 1, c.exactReads)
		ctx.StopRunningRequestsSnapshot()
	}

	// A cache without in-memory counts gives no estimate rather than reading Redis.
	plain := &struct{ cache.Cache }{c}
	for _, scorer := range []types.CandidateScorer{&loadBalanceRouter{cache: plain}, least.NewLeastRequestTopKRouterWithCache(plain)} {
		c.exactReads = 0
		_, _, err := scorer.CandidateScores(candidateCtx(t, "load-balance"), &utils.PodArray{Pods: pods})
		assert.Error(t, err)
		assert.Zero(t, c.exactReads)
	}
}

// Every strategy that the gateway asks for an estimate exposes one, and the ones that read
// running counts take them from memory.
func TestCandidateSafeStrategiesWithEstimates(t *testing.T) {
	c := cache.NewWithPodsForTest(candidatePods(2), "m1")
	for _, scorer := range []types.PodScorer{
		&loadBalanceRouter{cache: c},
		least.NewLeastRequestTopKRouterWithCache(c),
		least.NewLeastKvCacheScorer(c),
	} {
		_, ok := scorer.(types.CandidateScorer)
		assert.True(t, ok, "%T", scorer)
	}
}

func selectionCount(t *testing.T, model, path string) float64 {
	t.Helper()
	if candidateSelections == nil {
		return 0
	}
	return testutil.ToFloat64(candidateSelections.WithLabelValues(model, path))
}

// Each narrowed decision is counted once by the path it took; decisions the stage leaves alone
// are not counted.
func TestSelectCandidates_CountsPaths(t *testing.T) {
	pods := candidatePods(40)
	failing := &estimator{err: errors.New("no counts"), polarity: types.PolarityLeast}
	ctxFor := func(resolved string) *types.RoutingContext {
		ctx := candidateCtx(t, resolved)
		ctx.Model = "metric-model"
		return ctx
	}
	for _, tc := range []struct {
		router   types.Router
		resolved string
		k        int
		path     string
	}{
		{scoreByIndex(pods, types.PolarityMost), "load-balance", 8, candidatePathRanked},
		{plainRouter{}, "random", 8, candidatePathNoEstimate},
		{failing, "load-balance", 8, candidatePathEstimateFailed},
		{scoreByIndex(pods, types.PolarityMost), "load-balance", 1, candidatePathNoRankedSlot},
	} {
		before := selectionCount(t, "metric-model", tc.path)
		selectCandidates(ctxFor(tc.resolved), nil, tc.router, pods, tc.k)
		assert.Equal(t, before+1, selectionCount(t, "metric-model", tc.path), tc.path)
	}

	allPaths := []string{candidatePathRanked, candidatePathNoEstimate, candidatePathEstimateFailed, candidatePathNoRankedSlot}
	before := 0.0
	for _, path := range allPaths {
		before += selectionCount(t, "metric-model", path)
	}
	selectCandidates(ctxFor("load-balance"), nil, plainRouter{}, pods, 0)
	selectCandidates(ctxFor("load-balance"), nil, plainRouter{}, pods, 40)
	selectCandidates(ctxFor("vtc-basic"), nil, plainRouter{}, pods, 8)
	after := 0.0
	for _, path := range allPaths {
		after += selectionCount(t, "metric-model", path)
	}
	assert.Equal(t, before, after, "decisions the stage leaves alone are not counted")
}

// The gateway runs the stage a second time when the blacklist leaves a request's candidates
// mostly excluded. The pass narrows as SelectCandidates does but is not a second decision: the
// counter says how many requests the stage narrowed.
func TestReselectCandidates_NarrowsWithoutCountingAgain(t *testing.T) {
	pods := candidatePods(40)
	ctx := routingOverridesContext(t, `{"candidate":{"k":8}}`)
	ctx.Model = "reselect-model"
	ctx.Algorithm = RouterRandom
	ctx.ResolvedStrategy = string(RouterRandom)
	ResolveRoutingOverrides(ctx)

	before := selectionCount(t, "reselect-model", candidatePathNoEstimate)
	first := SelectCandidates(ctx, nil, plainRouter{}, pods, nil)
	require.Len(t, first, 8)
	require.Equal(t, before+1, selectionCount(t, "reselect-model", candidatePathNoEstimate))

	second := ReselectCandidates(ctx, nil, plainRouter{}, pods)

	require.Len(t, second, 8, "the second pass narrows to K as the first does")
	requireDistinctSubset(t, second, pods)
	assert.Equal(t, before+1, selectionCount(t, "reselect-model", candidatePathNoEstimate),
		"one request is one narrowing, however many passes it takes")
}

// filterScout runs on the bounded scout before estimation and before excludeInflightSaturated:
// excluded high-scoring pods cannot win the K/2 ranked slots, filterScout never scans the whole
// fleet, and inflight drops do not shrink the denominator filterScout judges its cap on.
func TestSelectCandidates_ScoutFilterExcludesBeforeInflightAndRanking(t *testing.T) {
	const k, ranked = 8, 4
	pods := candidatePods(200)
	excluded := map[*v1.Pod]bool{
		pods[199]: true,
		pods[198]: true,
		pods[197]: true,
		pods[196]: true,
	}
	found := []*v1.Pod{pods[199], pods[198], pods[197], pods[196], pods[195], pods[194], pods[193], pods[192]}

	// Mark every healthy pod except pods[195..192] as inflight-saturated. If
	// excludeInflightSaturated ran before filterScout, filterScout would see only 8 pods
	// (half excluded) instead of the full bounded scout (4K + K).
	approx := make(map[string]int64, len(pods))
	for i, pod := range pods {
		if excluded[pod] || (i >= 192 && i <= 195) {
			approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 0
		} else {
			approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 4
		}
	}
	c := &countingCache{Cache: cache.NewWithPodsForTest(pods, "m1"), approx: approx}

	ctx := routingOverridesContext(t, `{"candidate":{"k":8}}`)
	ctx.Model = "m1"
	ctx.Algorithm = RouterPrefixCache
	ctx.ResolvedStrategy = string(RouterPrefixCache)
	ctx.ConfigProfile.RequestsInflight = 4
	ResolveRoutingOverrides(ctx)

	var seenScoutSizes []int
	filterScout := func(scout []*v1.Pod) []*v1.Pod {
		seenScoutSizes = append(seenScoutSizes, len(scout))
		kept := make([]*v1.Pod, 0, len(scout))
		for _, pod := range scout {
			if !excluded[pod] {
				kept = append(kept, pod)
			}
		}
		return kept
	}

	e := scoreByIndex(pods, types.PolarityMost)
	got := SelectCandidates(ctx, c, finder{estimator: e, found: found}, pods, filterScout)

	require.Len(t, got, k)
	assert.Equal(t, []*v1.Pod{pods[195], pods[194], pods[193], pods[192]}, got[:ranked],
		"the ranked slots skip the filtered pods and go to the best remaining pods")
	require.Len(t, seenScoutSizes, 1, "filterScout runs once per stage")
	assert.GreaterOrEqual(t, seenScoutSizes[0], 4*k,
		"filterScout sees the full bounded scout before excludeInflightSaturated shrinks it")
	assert.LessOrEqual(t, seenScoutSizes[0], 4*k+k, "filterScout sees the bounded scout only")
	assert.Less(t, seenScoutSizes[0], len(pods), "filterScout never scans the whole fleet")
	require.Len(t, c.approxSizes, 1)
	assert.Equal(t, seenScoutSizes[0]-len(excluded), c.approxSizes[0],
		"excludeInflightSaturated runs on the post-filter scout, not on excluded pods")
}

// If filterScout drops every pod in the scout, SelectCandidates keeps the unfiltered scout so
// ranking still produces K candidates and the caller's fallback stays in charge.
func TestSelectCandidates_ScoutFilterEmptyFallbackKeepsScout(t *testing.T) {
	pods := candidatePods(20)
	ctx := routingOverridesContext(t, `{"candidate":{"k":4}}`)
	ctx.Model = "m1"
	ctx.Algorithm = RouterLoadBalance
	ctx.ResolvedStrategy = string(RouterLoadBalance)
	ResolveRoutingOverrides(ctx)

	got := SelectCandidates(ctx, nil, scoreByIndex(pods, types.PolarityMost), pods, func([]*v1.Pod) []*v1.Pod {
		return nil
	})

	require.Len(t, got, 4)
	assert.Equal(t, []*v1.Pod{pods[19], pods[18]}, got[:2], "empty filter falls back to the unfiltered scout")
}

// fakeCandidateSelector is a router that runs its own candidate stage, returning the first
// keep ready pods and path.
type fakeCandidateSelector struct {
	plainRouter
	keep  int
	path  string
	calls int
}

func (s *fakeCandidateSelector) SelectCandidates(_ *types.RoutingContext, readyPods []*v1.Pod, _ int) ([]*v1.Pod, string) {
	s.calls++
	return readyPods[:min(s.keep, len(readyPods))], s.path
}

func candidateCtxWithK(t *testing.T, k int) *types.RoutingContext {
	ctx := candidateCtx(t, "pd")
	overrides := *types.DefaultRoutingOverrides()
	overrides.Candidate.K = k
	ctx.SetRoutingOverrides(&overrides)
	return ctx
}

func TestSelectRouterCandidates(t *testing.T) {
	pods := candidatePods(8)

	t.Run("nil context keeps every pod", func(t *testing.T) {
		selector := &fakeCandidateSelector{keep: 2}
		assert.Equal(t, pods, SelectRouterCandidates(nil, selector, pods))
		assert.Zero(t, selector.calls)
	})
	t.Run("router without its own stage keeps every pod", func(t *testing.T) {
		assert.Equal(t, pods, SelectRouterCandidates(candidateCtxWithK(t, 2), plainRouter{}, pods))
	})
	t.Run("K of zero disables the stage", func(t *testing.T) {
		selector := &fakeCandidateSelector{keep: 2}
		assert.Equal(t, pods, SelectRouterCandidates(candidateCtxWithK(t, 0), selector, pods))
		assert.Zero(t, selector.calls)
	})
	t.Run("narrowing without a path is counted as no estimate", func(t *testing.T) {
		selector := &fakeCandidateSelector{keep: 2}
		ctx := candidateCtxWithK(t, 2)
		before := selectionCount(t, ctx.Model, candidatePathNoEstimate)
		got := SelectRouterCandidates(ctx, selector, pods)
		assert.Equal(t, pods[:2], got)
		assert.Equal(t, before+1, selectionCount(t, ctx.Model, candidatePathNoEstimate))
	})
	t.Run("narrowing is counted under the router's path", func(t *testing.T) {
		selector := &fakeCandidateSelector{keep: 3, path: candidatePathRanked}
		ctx := candidateCtxWithK(t, 3)
		before := selectionCount(t, ctx.Model, candidatePathRanked)
		assert.Len(t, SelectRouterCandidates(ctx, selector, pods), 3)
		assert.Equal(t, before+1, selectionCount(t, ctx.Model, candidatePathRanked))
	})
	t.Run("a stage that keeps every pod is not counted", func(t *testing.T) {
		selector := &fakeCandidateSelector{keep: len(pods), path: candidatePathRanked}
		ctx := candidateCtxWithK(t, 4)
		before := selectionCount(t, ctx.Model, candidatePathRanked)
		assert.Equal(t, pods, SelectRouterCandidates(ctx, selector, pods))
		assert.Equal(t, before, selectionCount(t, ctx.Model, candidatePathRanked))
	})
}

// greedyFinder returns every pod it was asked about, whatever the limit.
type greedyFinder struct {
	*estimator
	found []*v1.Pod
}

func (f greedyFinder) FindCandidates(*types.RoutingContext, types.PodList, int) []*v1.Pod {
	return f.found
}

// A finder that returns more than K pods must not widen the scout past K found pods: the
// stage's work stays bounded by K whatever a strategy returns.
func TestCandidateScoutCapsFinderResults(t *testing.T) {
	pods := candidatePods(200)
	const k = 4
	f := greedyFinder{estimator: scoreByIndex(pods, types.PolarityMost), found: pods[100:150]}

	scout, full := candidateScout(candidateCtx(t, "prefix-cache"), []weightedScorer{{scorer: f, weight: 1}}, pods, nil, k)
	require.False(t, full)
	requireDistinctSubset(t, scout, pods)
	assert.Len(t, scout, k+candidateScoutFactor*k, "K found pods plus the random scout")
	for _, pod := range pods[100 : 100+k] {
		assert.Contains(t, scout, pod, "the first K found pods are kept")
	}
}

func TestCandidateEstimatesWithoutWeight(t *testing.T) {
	pods := candidatePods(4)
	e := scoreByIndex(pods, types.PolarityMost)
	scores, ok := candidateEstimates(candidateCtx(t, "a"), []weightedScorer{{scorer: e, weight: 0}}, pods, nil, &scoutCounts{})
	assert.False(t, ok)
	assert.Nil(t, scores)
	assert.Zero(t, e.calls, "no estimate is computed when no strategy carries weight")
}

// A second registration of the candidate-selection counter, as after a test or a restart of
// the once, must adopt the registered collector instead of losing its counts.
func TestRecordCandidateSelectionAdoptsRegisteredCollector(t *testing.T) {
	const model, path = "metric-adopt-model", candidatePathRanked
	recordCandidateSelection(model, path)
	before := selectionCount(t, model, path)
	registered := candidateSelections

	candidateSelectionsOnce = sync.Once{}
	candidateSelections = nil
	recordCandidateSelection(model, path)

	assert.Same(t, registered, candidateSelections)
	assert.Equal(t, before+1, selectionCount(t, model, path))
}

type spyCandidateFinder struct {
	plainRouter
	findList  types.PodList
	scoreList types.PodList
}

func (s *spyCandidateFinder) Polarity() types.Polarity { return types.PolarityMost }
func (s *spyCandidateFinder) ScoreAll(_ *types.RoutingContext, ready types.PodList) ([]float64, []bool, error) {
	return s.CandidateScores(nil, ready)
}
func (s *spyCandidateFinder) CandidateScores(_ *types.RoutingContext, ready types.PodList) ([]float64, []bool, error) {
	s.scoreList = ready
	n := ready.Len()
	scores := make([]float64, n)
	scored := make([]bool, n)
	for i := range scored {
		scored[i] = true
	}
	return scores, scored, nil
}
func (s *spyCandidateFinder) FindCandidates(_ *types.RoutingContext, ready types.PodList, max int) []*v1.Pod {
	s.findList = ready
	return nil
}

func TestSelectCandidatesFromPodList_PreservesSnapshotSafely(t *testing.T) {
	raw := json.RawMessage(`{"candidate":{"k":8}}`)
	profile := &types.ResolvedConfigProfile{
		RoutingConfig: raw,
		Routing:       configprofiles.ParseRoutingConfig(raw),
	}
	newCtx := func() *types.RoutingContext {
		ctx := candidateCtx(t, "prefix-cache")
		ctx.ConfigProfile = profile
		ResolveRoutingOverrides(ctx)
		return ctx
	}

	t.Run("nil PodList returns nil", func(t *testing.T) {
		assert.Nil(t, SelectCandidatesFromPodList(newCtx(), nil, &spyCandidateFinder{}, nil, nil))
	})

	t.Run("large fleet hands cached PodArray to FindCandidates and fresh scout to CandidateScores", func(t *testing.T) {
		// K=8 -> 2*4K = 64; N=80 > 64 invokes FindCandidates.
		podArr := &utils.PodArray{Pods: candidatePods(80)}
		spy := &spyCandidateFinder{}
		got := SelectCandidatesFromPodList(newCtx(), nil, spy, podArr, nil)
		require.Len(t, got, 8)
		assert.Same(t, podArr, spy.findList, "FindCandidates must receive the cached *utils.PodArray snapshot")
		require.NotNil(t, spy.scoreList)
		assert.NotSame(t, podArr, spy.scoreList, "CandidateScores on a 4K scout must see only the scout")
		assert.Equal(t, 4*8, spy.scoreList.Len())
	})

	t.Run("small fleet hands cached PodArray to CandidateScores when unfiltered", func(t *testing.T) {
		// K=8 -> 2*4K = 64; N=20 <= 64 skips FindCandidates and scores the full fleet.
		podArr := &utils.PodArray{Pods: candidatePods(20)}
		spy := &spyCandidateFinder{}
		got := SelectCandidatesFromPodList(newCtx(), nil, spy, podArr, nil)
		require.Len(t, got, 8)
		assert.Nil(t, spy.findList)
		assert.Same(t, podArr, spy.scoreList, "unfiltered full-fleet CandidateScores should reuse cached *PodArray")
	})

	t.Run("small fleet drops PodArray reuse when filterScout excludes pods", func(t *testing.T) {
		podArr := &utils.PodArray{Pods: candidatePods(20)}
		spy := &spyCandidateFinder{}
		dropFirst := func(scout []*v1.Pod) []*v1.Pod {
			return scout[1:]
		}
		got := SelectCandidatesFromPodList(newCtx(), nil, spy, podArr, dropFirst)
		require.Len(t, got, 8)
		require.NotNil(t, spy.scoreList)
		assert.NotSame(t, podArr, spy.scoreList, "filtered scout must not hand the full cached PodArray to CandidateScores")
		assert.Equal(t, 19, spy.scoreList.Len())
	})
}

// The cap and both load scorers see the same scout counts. A new selection
// (including a blacklist retry) must take a new sample, even on the same context.
func TestCandidateBlendSharesScoutCounts(t *testing.T) {
	const blend = "least-request,load-balance,least-kv-cache"
	pods := candidatePods(80)
	store := cache.NewWithPodsForTest(pods, "m1")
	c := &countingCache{Cache: store, approx: make(map[string]int64)}
	for i, pod := range pods {
		c.approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = int64(i)
	}
	cfg, err := ParseMultiRouterConfig(blend)
	require.NoError(t, err)
	router := &multiStrategyRouter{
		config: cfg,
		scorers: map[string]types.PodScorer{
			"least-request":  least.NewLeastRequestTopKRouterWithCache(c),
			"load-balance":   &loadBalanceRouter{cache: c},
			"least-kv-cache": least.NewLeastKvCacheScorer(store),
		},
	}

	ctx := candidateCtx(t, blend)
	ResolveRoutingOverrides(ctx)
	ctx.StartRunningRequestsSnapshot()
	defer ctx.StopRunningRequestsSnapshot()
	for i, limit := range []int64{0, 50} {
		ctx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: limit}
		got := selectCandidates(ctx, c, router, pods, 64)
		require.Len(t, got, 64)
		assert.Equal(t, pods[i:i+32], got[:32])
		require.Len(t, c.approxSizes, i+1)
		assert.Equal(t, len(pods), c.approxSizes[i])
		assert.Zero(t, c.exactReads)
		_, ok := ctx.CachedRunningRequests(got)
		assert.False(t, ok)
		// Make the old winner saturated before the retry.
		c.approx[utils.GeneratePodKey(pods[0].Namespace, pods[0].Name)] = 100
	}
}

type customLeastRequest struct {
	*least.LeastRequestTopKRouter
	override *estimator
}

func (r *customLeastRequest) CandidateScores(ctx *types.RoutingContext, list types.PodList) ([]float64, []bool, error) {
	return r.override.CandidateScores(ctx, list)
}

func TestSelectCandidates_HonorsEmbeddedRouterOverride(t *testing.T) {
	pods := candidatePods(8)
	c := &countingCache{approx: make(map[string]int64)}
	for i, pod := range pods {
		c.approx[utils.GeneratePodKey(pod.Namespace, pod.Name)] = int64(i)
	}
	r := &customLeastRequest{
		LeastRequestTopKRouter: least.NewLeastRequestTopKRouterWithCache(c),
		override:               scoreByIndex(pods, types.PolarityLeast),
	}
	// The override prefers the busiest pod, opposite to the embedded scorer.
	r.override.scores[pods[7]] = -1
	got := selectCandidates(candidateCtx(t, "least-request"), c, r, pods, 2)
	require.Equal(t, 1, r.override.calls)
	require.Same(t, pods[7], got[0])
	assert.Empty(t, c.approxSizes)
}

func TestScoutCountsSkipsValueCacheWithUncomparableField(t *testing.T) {
	// The struct type is comparable, but comparing these interface values would panic.
	c := struct {
		*countingCache
		options any
	}{&countingCache{}, []string{"local"}}
	pods := candidatePods(1)
	var counts scoutCounts
	for i := 0; i < 2; i++ {
		_, ok := counts.read(nil, c, pods)
		require.True(t, ok)
	}
	assert.Equal(t, []int{1, 1}, c.approxSizes)
}

func TestScoutCountsKeepsCacheSourcesSeparate(t *testing.T) {
	pods := candidatePods(1)
	key := utils.GeneratePodKey(pods[0].Namespace, pods[0].Name)
	first := &countingCache{approx: map[string]int64{key: 1}}
	second := &countingCache{approx: map[string]int64{key: 2}}
	var counts scoutCounts
	for _, c := range []*countingCache{first, second} {
		got, ok := counts.read(nil, c, pods)
		require.True(t, ok)
		require.Equal(t, c.approx, got)
	}
}
