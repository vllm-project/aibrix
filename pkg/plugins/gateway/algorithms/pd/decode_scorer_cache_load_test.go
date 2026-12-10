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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
)

func cacheLoadCtx() *types.RoutingContext {
	return &types.RoutingContext{RequestID: "t", Model: "m"}
}

func cacheLoadInput(matchPct, running, maxRunning float64) DecodePodInput {
	return DecodePodInput{
		PrefixMatchPct:  matchPct,
		RunningReqs:     running,
		MaxRequestCount: maxRunning,
	}
}

// A full match discounts the score by exactly the weight; partial matches
// scale linearly.
func TestCacheLoadDecodePolicy_MatchDiscountsScore(t *testing.T) {
	policy := CacheLoadDecodePolicy{}
	ctx := cacheLoadCtx()
	pod := &v1.Pod{}

	idle := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 0, 10))
	matched := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(100, 0, 10))
	half := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(50, 0, 10))

	assert.InDelta(t, decodePrefixAffinityWeight, idle-matched, 1e-9)
	assert.InDelta(t, 0.5*decodePrefixAffinityWeight, idle-half, 1e-9)
}

// Equal matches rank purely by load, so the policy degrades to least-loaded
// when the index is empty (feature off or nothing credited yet).
func TestCacheLoadDecodePolicy_EmptyIndexIsLeastLoaded(t *testing.T) {
	policy := CacheLoadDecodePolicy{}
	ctx := cacheLoadCtx()
	pod := &v1.Pod{}

	busy := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 8, 10))
	idle := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10))
	assert.InDelta(t, 0.7, busy-idle, 1e-9)
}

// The blend is a nudge: a full match beats a modest load gap but never a large
// one, and a small match never beats a clearly less loaded pod.
func TestCacheLoadDecodePolicy_NudgeNotPin(t *testing.T) {
	policy := CacheLoadDecodePolicy{}
	ctx := cacheLoadCtx()
	pod := &v1.Pod{}

	// Full match, 10% of max load more than the unmatched pod: match wins.
	assert.Less(t,
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(100, 2, 10)),
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10)))
	// Full match, 60% of max load more: the match still wins at the default
	// weight (0.8), which is the boundary the cluster runs on #3696 measured.
	assert.Less(t,
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(100, 7, 10)),
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10)))
	// Full match, 90% of max load more: load wins.
	assert.Greater(t,
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(100, 10, 10)),
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10)))
	// 10% match never beats a pod 30% less loaded.
	assert.Greater(t,
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(10, 4, 10)),
		policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10)))
}

// A match below the request's MinMatchPct override counts as no match.
func TestCacheLoadDecodePolicy_MinMatchClamp(t *testing.T) {
	policy := CacheLoadDecodePolicy{}
	pod := &v1.Pod{}
	overrides := *types.DefaultPDOverrides()
	overrides.MinMatchPct = 30
	ctx := knobsContext(t, &overrides)

	below := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(20, 0, 10))
	none := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 0, 10))
	above := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(40, 0, 10))
	assert.InDelta(t, none, below, 1e-9, "a match under the minimum is ignored")
	assert.Less(t, above, none, "a match over the minimum discounts the score")
	require.NotEmpty(t, policy.Describe())
}

// The default weight is the measured one: at 0.8 a full match beats a 60% load
// gap, which is the pick 0.25 used to lose.
func TestCacheLoadDecodePolicy_DefaultWeightBinds(t *testing.T) {
	assert.InDelta(t, 0.8, DefaultDecodePrefixAffinityWeight, 1e-9)

	policy := CacheLoadDecodePolicy{}
	ctx := cacheLoadCtx()
	pod := &v1.Pod{}
	matched := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(100, 7, 10))
	unmatched := policy.ScoreDecodePod(ctx, pod, cacheLoadInput(0, 1, 10))
	assert.Less(t, matched, unmatched, "a full match outweighs a 60% load gap at the default")

	// Same pair of pods scored with the weight this PR replaces: the matched pod
	// loses, which is why the cluster runs showed no effect at 0.25.
	const oldWeight = 0.25
	matchedAtOld := 0.7 + (1-1.0)*oldWeight
	unmatchedAtOld := 0.1 + (1-0.0)*oldWeight
	assert.Greater(t, matchedAtOld, unmatchedAtOld, "the old weight lost the same pick")
}
