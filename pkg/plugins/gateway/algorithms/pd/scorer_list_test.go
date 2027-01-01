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

package pd

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBlendScores(t *testing.T) {
	// Scorer 0 prefers pod 0, scorer 1 prefers pod 1; the heavier one decides.
	raw := [][]float64{{1, 5}, {7, 2}}
	assert.Equal(t, []float64{0.25, 0.75}, blendScores(raw, []int{3, 1}, 2))
	assert.Equal(t, []float64{0.5, 0.5}, blendScores(raw, []int{1, 1}, 2))
	// Equal raw scores tie at the best value, and a non-finite one is the worst.
	assert.Equal(t, []float64{0, 0}, blendScores([][]float64{{3, 3}}, []int{1}, 2))
	assert.Equal(t, []float64{0, 1}, blendScores([][]float64{{3, math.NaN()}}, []int{1}, 2))
}

func TestWorstForNaN(t *testing.T) {
	assert.Equal(t, []float64{3, 3, 1}, worstForNaN([]float64{3, math.NaN(), 1}))
	assert.Equal(t, []float64{0, 0}, worstForNaN([]float64{math.NaN(), math.NaN()}))
}

func TestResolvePrefillScorerList(t *testing.T) {
	newPrefixCache := func() PrefillScorePolicy { return newPrefixCacheTestFixture(t).policy }
	for raw, want := range map[string]struct {
		name     string
		seedable bool
	}{
		"prefix_cache":                       {"prefix_cache", true},
		"least_request:1":                    {"least_request", false},
		"prefix_cache,least_request":         {"prefix_cache:1,least_request:1", true},
		" least_request:2,prefix_cache ":     {"least_request:2,prefix_cache:1", true},
		"prefix_cache:0,least_request:4":     {"least_request", false},
		"prefix_cache:5,least_request:4":     {"prefix_cache:5,least_request:4", true},
		"least_request:1,least_request:2000": {"least_request:1,least_request:2000", false},
	} {
		policy, err := ResolvePrefillScorerList(raw, newPrefixCache)
		require.NoError(t, err, raw)
		assert.Equal(t, want.name, policy.Name(), raw)
		_, seedable := policy.(PrefixSeedablePrefillPolicy)
		assert.Equal(t, want.seedable, seedable, raw)
		assert.False(t, UsesTokenLoad(policy), raw)
	}
	for _, raw := range []string{"", "bogus", "load_balance,least_request", "conductor,least_request", "token_load:1", "prefix_cache:x", "prefix_cache:0"} {
		_, err := ResolvePrefillScorerList(raw, newPrefixCache)
		assert.Error(t, err, raw)
	}
}

// The prefix holder is the busier pod, so the two scorers disagree and the
// heavier one decides. The list also has to seed the prefix match and hand the
// router the hashes to index.
func TestPrefillScorerList_PrefixCache(t *testing.T) {
	f := newPrefixCacheTestFixture(t, "idle", "holder")
	f.seedPrefix(t, "holder", 100)
	keys := []string{utils.GeneratePodKey(testNamespace, "idle"), utils.GeneratePodKey(testNamespace, "holder")}

	for raw, wantHolder := range map[string]bool{"prefix_cache:5,least_request:4": true, "prefix_cache:4,least_request:5": false} {
		policy, err := ResolvePrefillScorerList(raw, func() PrefillScorePolicy { return f.policy })
		require.NoError(t, err, raw)
		ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req", "")

		seeded, _, ok := policy.(PrefixSeedablePrefillPolicy).SeedPrefixMatch(ctx, f.ready)
		require.True(t, ok, raw)
		assert.Equal(t, 100, seeded[keys[1]], raw)

		scorer, err := policy.Prepare(ctx, f.pods, f.ready)
		require.NoError(t, err, raw)
		assert.Len(t, scorer.PrefixHashes(), 10, raw)

		batch, ok := scorer.(BatchPrefillScorer)
		require.True(t, ok, raw)
		blended, pairing := batch.ScorePods(f.pods, keys, []float64{0, 2}, 2)
		assert.Equal(t, wantHolder, blended[1] < blended[0], "%s: %v", raw, blended)
		// prefix_cache is listed first in both, so its scores compare the rolesets
		// whichever pod the weights favor.
		assert.Equal(t, []float64{10, 1}, pairing, raw)
	}
}

// Another roleset's pods must not change which pod a roleset picks. Alone, roleset a
// takes the prefix holder: prefix_cache is heavier. Normalized across both rolesets,
// roleset b's idle holder becomes the best prefix_cache score, a's holder loses most of
// its prefix_cache lead, and least_request hands roleset a to its idle pod.
func TestPrefillScorerList_NormalizesPerRoleset(t *testing.T) {
	names := []string{"idle", "holder", "b-idle-holder", "b-busy-holder"}
	f := newPrefixCacheTestFixture(t, names...)
	keys := make([]string, len(names))
	for i, pod := range f.pods {
		if i > 0 {
			f.seedPrefix(t, names[i], 100)
		}
		pod.Labels = map[string]string{RoleSetLabel: []string{"a", "b"}[i/2]}
		keys[i] = utils.GeneratePodKey(testNamespace, names[i])
	}

	policy, err := ResolvePrefillScorerList("prefix_cache:5,least_request:4", func() PrefillScorePolicy { return f.policy })
	require.NoError(t, err)
	ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req", "")
	scorer, err := policy.Prepare(ctx, f.pods, f.ready)
	require.NoError(t, err)

	blended, _ := scorer.(BatchPrefillScorer).ScorePods(f.pods, keys, []float64{0, 1, 0, 1}, 1)
	assert.Less(t, blended[1], blended[0], "the holder wins roleset a: %v", blended)
	// Roleset a alone gives the same blend.
	alone, _ := scorer.(BatchPrefillScorer).ScorePods(f.pods[:2], keys[:2], []float64{0, 1}, 1)
	assert.Equal(t, alone, blended[:2])
}

// nanPrefillScorer scores a pod by its request count, except the pod named "nan".
type nanPrefillScorer struct{}

func (nanPrefillScorer) ScorePod(pod *v1.Pod, reqCnt, _ float64) float64 {
	if pod.Name == "nan" {
		return math.NaN()
	}
	return reqCnt
}

func (nanPrefillScorer) PrefixHashes() []uint64 { return nil }

// A NaN pairing score would make the router's pass maximum NaN, and with it every
// roleset's final score, so it counts as the worst score instead.
func TestPrefillScorerList_NaNPairingIsWorst(t *testing.T) {
	scorer := &scorerListPrefillScorer{
		scorers: []PrefillScorer{nanPrefillScorer{}, leastRequestScorer{}},
		weights: []int{1, 1},
	}
	pods := []*v1.Pod{tokenLoadTestPod("idle"), tokenLoadTestPod("nan"), tokenLoadTestPod("busy")}
	_, pairing := scorer.ScorePods(pods, []string{"idle", "nan", "busy"}, []float64{0, 1, 3}, 3)
	assert.Equal(t, []float64{0, 3, 3}, pairing)
}

func TestRolesetGroups(t *testing.T) {
	pod := func(roleset string) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{RoleSetLabel: roleset}}}
	}
	assert.Equal(t, [][]int{{0, 2}, {1, 3}}, rolesetGroups([]*v1.Pod{pod("a"), pod("b"), pod("a"), pod("b")}))
}

// lowestBlended returns the index, among indices, of the pod with the lowest blended score.
func lowestBlended(blended []float64, indices ...int) int {
	best := indices[0]
	for _, i := range indices[1:] {
		if blended[i] < blended[best] {
			best = i
		}
	}
	return best
}

// Roleset b's load raises the batch-wide maximum request count, which prefix_cache
// divides each pod's load by. Scored with it, roleset a's prefix holder would gain on
// its idle pod and win; with roleset a's own maximum the idle pod wins however busy b is.
// Pairing still uses the batch-wide maximum.
func TestPrefillScorerList_RolesetPickIgnoresOtherRolesetLoad(t *testing.T) {
	names := []string{"holder", "idle", "busy", "b"}
	f := newPrefixCacheTestFixture(t, names...)
	f.seedPrefix(t, "holder", 100)
	f.seedPrefix(t, "idle", 90)
	f.seedPrefix(t, "busy", 90)
	keys := make([]string, len(names))
	for i, pod := range f.pods {
		pod.Labels = map[string]string{RoleSetLabel: []string{"a", "a", "a", "b"}[i]}
		keys[i] = utils.GeneratePodKey(testNamespace, names[i])
	}

	policy, err := ResolvePrefillScorerList("prefix_cache:5,least_request:4", func() PrefillScorePolicy { return f.policy })
	require.NoError(t, err)
	ctx := types.NewRoutingContext(context.Background(), "pd", testModelName, hybridTestMessage, "req", "")
	scorer, err := policy.Prepare(ctx, f.pods, f.ready)
	require.NoError(t, err)
	prefixCache, err := f.policy.Prepare(ctx, f.pods, f.ready)
	require.NoError(t, err)

	for _, bLoad := range []float64{3, 12} {
		reqCnts := []float64{2, 0, 3, bLoad}
		blended, pairing := scorer.(BatchPrefillScorer).ScorePods(f.pods, keys, reqCnts, bLoad)
		assert.Equal(t, 1, lowestBlended(blended, 0, 1, 2), "b load %v: %v", bLoad, blended)
		for i, pod := range f.pods {
			assert.Equal(t, prefixCache.ScorePod(pod, reqCnts[i], bLoad), pairing[i], "b load %v, pod %s", bLoad, pod.Name)
		}
	}
}

// The reviewer's case: roleset b's throughput raises the batch-wide maximum, which
// load_balance's throughput term is relative to. Scored with it, a1's smaller free KV
// cache turns that term against it and a2 wins roleset a; with roleset a's own maxima a1
// wins however fast b is. Pairing still uses the batch-wide maxima.
func TestDecodeScorerList_RolesetPickIgnoresOtherRolesetLoad(t *testing.T) {
	policy, _, unknown := ResolveDecodePolicy("load_balance:2,least_request:1")
	require.False(t, unknown)
	batch, ok := policy.(BatchDecodeScorePolicy)
	require.True(t, ok)
	pods := []*v1.Pod{tokenLoadTestPod("a1"), tokenLoadTestPod("a2"), tokenLoadTestPod("b1")}
	for i, pod := range pods {
		pod.Labels = map[string]string{RoleSetLabel: []string{"a", "a", "b"}[i]}
	}
	ctx := types.NewRoutingContext(context.Background(), "pd", "m", "msg", "req", "")

	for _, bThroughput := range []float64{100, 110} {
		inputs := []DecodePodInput{
			{RunningReqs: 1, Throughput: 100, FreeGPUPercent: 26},
			{RunningReqs: 2, Throughput: 100, FreeGPUPercent: 50},
			{RunningReqs: 2, Throughput: bThroughput, FreeGPUPercent: 50},
		}
		for i := range inputs {
			inputs[i].MaxRequestCount, inputs[i].MaxThroughput, inputs[i].MaxFreeGPUUsage = 2, bThroughput, 50
		}
		blended, pairing := batch.ScoreDecodePods(ctx, pods, inputs)
		assert.Equal(t, 0, lowestBlended(blended, 0, 1), "b throughput %v: %v", bThroughput, blended)
		for i, pod := range pods {
			assert.Equal(t, LoadBalancingDecodePolicy{}.ScoreDecodePod(ctx, pod, inputs[i]), pairing[i], "b throughput %v, pod %s", bThroughput, pod.Name)
		}
	}
}

func TestResolveDecodePolicy_LoadBalanceNames(t *testing.T) {
	for raw, want := range map[string]DecodePolicyName{
		"":                                 "load_balance",
		"load_balance":                     "load_balance",
		" Load_Balancing ":                 "load_balance",
		"load_balance:5":                   "load_balance",
		"load_balancing:1,least_request:1": "load_balance:1,least_request:1",
		"load_balance:2,least_request":     "load_balance:2,least_request:1",
	} {
		_, name, unknown := ResolveDecodePolicy(raw)
		assert.False(t, unknown, raw)
		assert.Equal(t, want, name, raw)
	}
	for _, raw := range []string{"load-balance", "conductor,load_balance", "token_load,load_balance", "bogus,load_balance", "load_balance:x"} {
		policy, name, unknown := ResolveDecodePolicy(raw)
		assert.True(t, unknown, raw)
		assert.Equal(t, DecodePolicyLoadBalancing, name, raw)
		assert.Equal(t, name, policy.Name(), raw)
	}
}

// A custom policy registered under the former name keeps overriding the
// built-in under both names.
func TestRegisterDecodePolicy_FormerLoadBalanceName(t *testing.T) {
	RegisterDecodePolicy("load_balancing", func() DecodeScorePolicy { return LeastRequestDecodePolicy{} })
	t.Cleanup(func() {
		decodePolicyRegistryMu.Lock()
		delete(decodePolicyRegistryCustom, string(DecodePolicyLoadBalancing))
		decodePolicyRegistryMu.Unlock()
	})
	for _, raw := range []string{"load_balance", "load_balancing", ""} {
		policy, _, unknown := ResolveDecodePolicy(raw)
		assert.False(t, unknown, raw)
		assert.IsType(t, LeastRequestDecodePolicy{}, policy, raw)
	}
}

func TestDecodeScorerList_ColdStartScoreIsEveryScorersRawScore(t *testing.T) {
	policy, _, unknown := ResolveDecodePolicy("load_balance,least_request")
	require.False(t, unknown)
	batch, ok := policy.(BatchDecodeScorePolicy)
	require.True(t, ok)

	base := DecodePodInput{FreeGPUPercent: 100, MaxRequestCount: 4, MaxThroughput: 1, MaxFreeGPUUsage: 100}
	busy, cold := base, base
	busy.RunningReqs = 4
	cold.ColdStartScore = 9
	ctx := types.NewRoutingContext(context.Background(), "pd", "m", "msg", "req", "")
	blended, pairing := batch.ScoreDecodePods(ctx, []*v1.Pod{tokenLoadTestPod("busy"), tokenLoadTestPod("cold")}, []DecodePodInput{busy, cold})
	assert.Equal(t, []float64{0, 1}, blended, "without the cold-start score the idle-looking cold pod would win")
	loadBalance := LoadBalancingDecodePolicy{}.ScoreDecodePod(ctx, tokenLoadTestPod("busy"), busy)
	assert.Equal(t, []float64{loadBalance, 9}, pairing)
}
