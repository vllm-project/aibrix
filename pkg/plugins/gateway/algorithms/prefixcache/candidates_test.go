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

package prefixcache

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestCandidateScores_AreThePrefixScores checks that the candidate estimate of prefix-cache is
// its exact score, longer matches higher and pods without the prefix at zero, and that the match
// is kept on the context for the scoring that follows the candidate stage.
func TestCandidateScores_AreThePrefixScores(t *testing.T) {
	pods := make([]*v1.Pod, 6)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: "default"},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.0.%d", i+1),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	podList := &utils.PodArray{Pods: pods}
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	router := prefixCacheRouter{
		cache:              cache.NewWithPodsForTest(pods, "m1"),
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	full := strings.Repeat("shared conversation ", 16)
	half := full[:len(full)/2]
	newCtx := func(id, message string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", message, id, "")
		t.Cleanup(ctx.Delete)
		return ctx
	}
	// pod-4 holds the whole prompt, pod-1 only its first half.
	require.NoError(t, router.PostRouteUpdate(newCtx("a", full), podList, pods[4]))
	require.NoError(t, router.PostRouteUpdate(newCtx("b", half), podList, pods[1]))

	ctx := newCtx("estimate", full)
	estimates, scored, err := router.CandidateScores(ctx, podList)
	require.NoError(t, err)
	require.NotNil(t, ctx.SeededPrefixMatch(), "the match is kept for the rest of the decision")
	exact, _, err := router.ScoreAll(newCtx("exact", full), podList)
	require.NoError(t, err)
	assert.Equal(t, exact, estimates)
	assert.Equal(t, []bool{true, true, true, true, true, true}, scored)
	assert.Equal(t, float64(100), estimates[4])
	assert.Greater(t, estimates[1], float64(0))
	assert.Less(t, estimates[1], estimates[4], "a longer match scores higher")
	for _, i := range []int{0, 2, 3, 5} {
		assert.Zero(t, estimates[i], "pod-%d does not hold the prefix", i)
	}
	assert.Equal(t, types.PolarityMost, router.Polarity())
}

// findCandidatesRouter returns a local-index prefix-cache router over n ready pods and the pod
// list it routes over.
func findCandidatesRouter(t *testing.T, n int) (prefixCacheRouter, []*v1.Pod, *utils.PodArray) {
	t.Helper()
	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: "default"},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.0.%d", i+1),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	return prefixCacheRouter{
		cache:              cache.NewWithPodsForTest(pods, "m1"),
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}, pods, &utils.PodArray{Pods: pods}
}

func newFindCtx(t *testing.T, id, message string) *types.RoutingContext {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", message, id, "")
	t.Cleanup(ctx.Delete)
	return ctx
}

// TestFindCandidates_LongestMatchFirstAndTruncated checks that the found pods are the holders
// of the request's prefix, longest match first, cut to max, and that pods without it are left
// out. With more holders than max, the longest matches must be the ones kept.
func TestFindCandidates_LongestMatchFirstAndTruncated(t *testing.T) {
	router, pods, podList := findCandidatesRouter(t, 8)
	full := strings.Repeat("shared conversation ", 16)
	half := full[:len(full)/2]
	quarter := full[:len(full)/4]
	// pods 2 and 6 hold the whole prompt, pod 4 half of it, pods 1 and 7 a quarter.
	for i, holder := range map[int]string{2: full, 6: full, 4: half, 1: quarter, 7: quarter} {
		require.NoError(t, router.PostRouteUpdate(newFindCtx(t, fmt.Sprintf("add-%d", i), holder), podList, pods[i]))
	}

	found := router.FindCandidates(newFindCtx(t, "all", full), podList, 8)
	require.Len(t, found, 5, "only the holders are found")
	assert.ElementsMatch(t, []*v1.Pod{pods[2], pods[6]}, found[:2], "the full matches come first")
	assert.Same(t, pods[4], found[2], "then the half match")
	assert.ElementsMatch(t, []*v1.Pod{pods[1], pods[7]}, found[3:], "then the quarter matches")

	// More holders than max: the longest matches are kept, the weakest dropped.
	for _, max := range []int{1, 2, 3} {
		found = router.FindCandidates(newFindCtx(t, fmt.Sprintf("max-%d", max), full), podList, max)
		require.Len(t, found, max)
		for _, pod := range found[:min(max, 2)] {
			assert.Contains(t, []*v1.Pod{pods[2], pods[6]}, pod, "max=%d keeps a full match", max)
		}
		if max == 3 {
			assert.Same(t, pods[4], found[2], "max=3 keeps the half match over the quarter ones")
		}
	}

	assert.Empty(t, router.FindCandidates(newFindCtx(t, "miss", "an unrelated prompt"), podList, 4))
}

// TestFindCandidates_NonPositiveMaxSkipsTheLookup checks that max <= 0 finds nothing and does
// not even query the index: no match is published on the context.
func TestFindCandidates_NonPositiveMaxSkipsTheLookup(t *testing.T) {
	router, pods, podList := findCandidatesRouter(t, 4)
	prompt := strings.Repeat("shared conversation ", 16)
	require.NoError(t, router.PostRouteUpdate(newFindCtx(t, "add", prompt), podList, pods[1]))
	for _, max := range []int{0, -1} {
		ctx := newFindCtx(t, fmt.Sprintf("max%d", max), prompt)
		assert.Empty(t, router.FindCandidates(ctx, podList, max))
		assert.Nil(t, ctx.SeededPrefixMatch(), "max=%d must not query the index", max)
	}
}

// TestFindCandidates_SpreadsTiesOverAllHolders checks that when more pods hold the prefix equally
// than fit in max, the found pods rotate over all of them instead of always naming the same ones.
func TestFindCandidates_SpreadsTiesOverAllHolders(t *testing.T) {
	router, pods, podList := findCandidatesRouter(t, 8)
	prompt := strings.Repeat("shared conversation ", 16)
	for i, pod := range pods {
		require.NoError(t, router.PostRouteUpdate(newFindCtx(t, fmt.Sprintf("add-%d", i), prompt), podList, pod))
	}
	seen := map[*v1.Pod]bool{}
	for i := 0; i < 200; i++ {
		found := router.FindCandidates(newFindCtx(t, fmt.Sprintf("find-%d", i), prompt), podList, 2)
		require.Len(t, found, 2)
		for _, pod := range found {
			seen[pod] = true
		}
	}
	assert.Len(t, seen, len(pods), "every holder is found some of the time")
}

// oracleFindCandidates reproduces the pre-#3545c scoreAll-based FindCandidates
// implementation as a differential oracle for testing equivalence.
func oracleFindCandidates(r *prefixCacheRouter, ctx *types.RoutingContext, readyPodList types.PodList, max int) []*v1.Pod {
	if max <= 0 {
		return nil
	}
	scores, scored, err := r.scoreAll(ctx, readyPodList, true)
	if err != nil {
		return nil
	}
	pods := readyPodList.All()
	matched := make([]int, 0, max)
	for i := range pods {
		if scored[i] && scores[i] > 0 {
			matched = append(matched, i)
		}
	}
	rand.Shuffle(len(matched), func(a, b int) { matched[a], matched[b] = matched[b], matched[a] })
	sort.SliceStable(matched, func(a, b int) bool { return scores[matched[a]] > scores[matched[b]] })
	if len(matched) > max {
		matched = matched[:max]
	}
	found := make([]*v1.Pod, len(matched))
	for j, i := range matched {
		found[j] = pods[i]
	}
	return found
}

type nonPodArrayList struct {
	pods []*v1.Pod
}

func (n *nonPodArrayList) Len() int                          { return len(n.pods) }
func (n *nonPodArrayList) All() []*v1.Pod                    { return n.pods }
func (n *nonPodArrayList) ListByIndex(string) []*v1.Pod      { return n.pods }
func (n *nonPodArrayList) Indexes() []string                 { return nil }
func (n *nonPodArrayList) ListPortsForPod() map[string][]int { return nil }

// TestFindCandidates_OracleEquivalence verifies the O(holders) FindCandidates
// implementation against the old scoreAll-based oracle across both local and
// KV-sync indexers and both *utils.PodArray and generic PodList inputs:
//   - exact same holder set (including skipping 0%-rounded sub-1% matches)
//   - identical descending match-length tier ordering
//   - unbiased random tie-shuffling within tied tiers
//   - exact truncation when max < len(holders)
//   - SeededPrefixMatch coverage equivalence for downstream CandidateScores/ScoreAll
func TestFindCandidates_OracleEquivalence(t *testing.T) {
	full := strings.Repeat("shared conversation prompt block ", 16)
	threeQuarters := full[:len(full)*3/4]
	half := full[:len(full)/2]
	quarter := full[:len(full)/4]

	for _, kvSync := range []bool{false, true} {
		for _, wrapPodArray := range []bool{true, false} {
			name := fmt.Sprintf("kvSync=%v/podArray=%v", kvSync, wrapPodArray)
			t.Run(name, func(t *testing.T) {
				r, podArr := newSeededMatchRouter(t, 24, kvSync)
				pods := podArr.Pods

				var podList types.PodList = podArr
				if !wrapPodArray {
					podList = &nonPodArrayList{pods: pods}
				}

				// Seed tiered holders:
				//   tier 1 (100%): pods 2, 7, 15
				//   tier 2 (~75%): pods 4, 19
				//   tier 3 (~50%): pod 11
				//   tier 4 (~25%): pods 0, 9, 22
				tierSeeds := map[int]string{
					2: full, 7: full, 15: full,
					4: threeQuarters, 19: threeQuarters,
					11: half,
					0:  quarter, 9: quarter, 22: quarter,
				}
				for idx, p := range tierSeeds {
					addSeededMatch(t, r, podList, pods[idx], p)
				}

				// Capture exact per-pod scores from ScoreAll as ground truth for tier checking.
				gtCtx := newSeededMatchContext(full)
				gtScores, _, err := r.ScoreAll(gtCtx, podList)
				gtCtx.Delete()
				require.NoError(t, err)
				scoreOf := make(map[*v1.Pod]float64, len(pods))
				for i, pod := range pods {
					scoreOf[pod] = gtScores[i]
				}

				// 1. Exact holder set and descending tier ordering for max >= holders and max < holders.
				for _, max := range []int{1, 2, 3, 4, 5, 6, 8, 9, 16} {
					oracleCtx := newSeededMatchContext(full)
					oracle := oracleFindCandidates(r, oracleCtx, podList, max)
					oracleCtx.Delete()

					gotCtx := newSeededMatchContext(full)
					got := r.FindCandidates(gotCtx, podList, max)
					require.NotNil(t, gotCtx.SeededPrefixMatch(), "FindCandidates must retain SeededPrefixMatch")

					require.Len(t, got, len(oracle), "max=%d length mismatch", max)

					// Scores sequence must match oracle element-by-element (exact same descending
					// match-length profile, even though ties within a tier are randomly shuffled).
					oracleProfile := make([]float64, len(oracle))
					gotProfile := make([]float64, len(got))
					for i := range oracle {
						oracleProfile[i] = scoreOf[oracle[i]]
						gotProfile[i] = scoreOf[got[i]]
						assert.Greater(t, gotProfile[i], float64(0), "returned pod must have >0 match")
						if i > 0 {
							assert.GreaterOrEqual(t, gotProfile[i-1], gotProfile[i], "must be sorted longest match first")
						}
					}
					assert.Equal(t, oracleProfile, gotProfile, "max=%d match-score profile differs from oracle", max)

					if max >= len(tierSeeds) {
						assert.ElementsMatch(t, oracle, got, "full holder set must match oracle exactly")
					}

					// Downstream CandidateScores on a subset and ScoreAll on final candidates
					// must reuse SeededPrefixMatch and return the exact same scores as a fresh ScoreAll.
					subset := &utils.PodArray{Pods: []*v1.Pod{pods[2], pods[4], pods[11], pods[3]}}
					subScores, subScored, err := r.CandidateScores(gotCtx, subset)
					require.NoError(t, err)
					assert.Equal(t, []bool{true, true, true, true}, subScored)
					assert.Equal(t, []float64{scoreOf[pods[2]], scoreOf[pods[4]], scoreOf[pods[11]], 0}, subScores)

					gotCtx.Delete()
				}

				// 2. Unbiased tie-shuffle over 3 tied 100% holders (pods 2, 7, 15).
				// Checking all 3! = 6 permutations pins rand.Shuffle: Go map iteration
				// randomizes the starting bucket but visits entries in cyclic order
				// (at most 3 permutations), so dropping rand.Shuffle fails this check.
				permCounts := map[string]int{}
				includedTop2 := map[*v1.Pod]int{}
				const trials = 600
				for i := 0; i < trials; i++ {
					ctx := newSeededMatchContext(full)
					got := r.FindCandidates(ctx, podList, 3)
					ctx.Delete()
					require.Len(t, got, 3)
					perm := got[0].Name + "," + got[1].Name + "," + got[2].Name
					permCounts[perm]++
					includedTop2[got[0]]++
					includedTop2[got[1]]++
				}
				tiedFull := []*v1.Pod{pods[2], pods[7], pods[15]}
				assert.Len(t, includedTop2, len(tiedFull), "only full-match holders should be picked in top-3")
				assert.Len(t, permCounts, 6, "all 6 permutations of 3 tied holders must appear (rand.Shuffle required)")
				for perm, count := range permCounts {
					assert.GreaterOrEqual(t, count, 40, "permutation %s appeared only %d/%d times; expected ~%d", perm, count, trials, trials/6)
				}

				// 3. Cache miss returns empty without failing and retains SeededPrefixMatch.
				missCtx := newSeededMatchContext("completely unrelated prompt that matches nothing")
				assert.Empty(t, r.FindCandidates(missCtx, podList, 8))
				assert.NotNil(t, missCtx.SeededPrefixMatch())
				missCtx.Delete()

				// 4. Nil readyPodList returns nil safely without panicking or populating SeededPrefixMatch.
				nilCtx := newSeededMatchContext(full)
				assert.Nil(t, r.FindCandidates(nilCtx, nil, 8))
				assert.Nil(t, nilCtx.SeededPrefixMatch())
				nilCtx.Delete()
			})
		}
	}
}

// TestFindCandidates_SkipsZeroPercentRoundedMatches verifies that when a prompt
// has >100 blocks and a pod holds only 1 block (integer-dividing to 0%),
// FindCandidates skips it identically to the scoreAll oracle (scores[i] > 0).
func TestFindCandidates_SkipsZeroPercentRoundedMatches(t *testing.T) {
	// Default local block size is 4 bytes, kvSync block size is 16 bytes.
	// 200 blocks at 16 bytes = 3200 bytes -> 1 matching block rounds to 0%.
	longPrompt := strings.Repeat("0123456789abcdef", 220)
	tinyPrefix := longPrompt[:16]

	for _, kvSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("kvSync=%v", kvSync), func(t *testing.T) {
			r, podArr := newSeededMatchRouter(t, 8, kvSync)
			addSeededMatch(t, r, podArr, podArr.Pods[1], tinyPrefix)
			addSeededMatch(t, r, podArr, podArr.Pods[3], longPrompt)

			oracleCtx := newSeededMatchContext(longPrompt)
			oracle := oracleFindCandidates(r, oracleCtx, podArr, 8)
			oracleCtx.Delete()

			gotCtx := newSeededMatchContext(longPrompt)
			got := r.FindCandidates(gotCtx, podArr, 8)
			gotCtx.Delete()

			assert.Equal(t, oracle, got)
			if kvSync {
				assert.Equal(t, []*v1.Pod{podArr.Pods[3]}, got, "kvSync 0%-rounded match must be excluded")
			} else {
				// Local PrefixHashTable clamps sub-1% hits to 1%, so both holders appear ordered longest first.
				assert.Equal(t, []*v1.Pod{podArr.Pods[3], podArr.Pods[1]}, got)
			}
		})
	}
}

// TestFindCandidates_FlatAllocationsAcrossFleetSize checks that on a warmed
// *utils.PodArray snapshot, FindCandidates does not scale allocations with N.
func TestFindCandidates_FlatAllocationsAcrossFleetSize(t *testing.T) {
	prompt := strings.Repeat("shared conversation ", 64)
	for _, kvSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("kvSync=%v", kvSync), func(t *testing.T) {
			measure := func(n int) float64 {
				r, podArr := newSeededMatchRouter(t, n, kvSync)
				for _, pod := range podArr.Pods[:8] {
					addSeededMatch(t, r, podArr, pod, prompt)
				}
				// Warm tokenizer output + PodArray KeySet/ByKey caches.
				warm := newSeededMatchContext(prompt)
				found := r.FindCandidates(warm, podArr, 16)
				require.Len(t, found, 8)
				tokens := append([]byte(nil), warm.PrefixTokens()...)
				warm.Delete()

				return testing.AllocsPerRun(50, func() {
					ctx := newSeededMatchContext(prompt)
					ctx.SetPrefixTokens(tokens)
					got := r.FindCandidates(ctx, podArr, 16)
					if len(got) != 8 {
						t.Fatalf("got %d holders, want 8", len(got))
					}
					ctx.Delete()
				})
			}

			allocs50 := measure(50)
			allocs2000 := measure(2000)
			assert.InDelta(t, allocs50, allocs2000, 2,
				"FindCandidates allocations must stay flat from N=50 (%.1f) to N=2000 (%.1f)", allocs50, allocs2000)
		})
	}
}
