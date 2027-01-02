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
	"fmt"
	"math"
	"strings"

	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// Scorer lists are opt-in; by default prefill scores with prefix_cache and decode with
// load_balance, each on its own.
//
// A scorer list is a score policy value in the multi-strategy routing syntax, such as
// "prefix_cache:5,least_request:4". Its scorers are blended the way the gateway's
// multi-strategy router blends strategies: each one's scores are normalized across the
// candidate pods of a roleset and averaged by weight.
//
// The blend picks the pod within each roleset, so another roleset's load must not change
// which pod a roleset picks. For the blend, each scorer scores a roleset's pods with that
// roleset's own maxima (running requests, throughput, free KV cache) in place of the
// batch-wide ones, and its scores are normalized across that roleset's pods only.
// Rolesets are compared by the first listed scorer's scores of those pods with the
// batch-wide maxima, as when that scorer is configured alone. A blended score is relative to the roleset's
// candidates: normalizing can turn a difference of one request into the whole range,
// enough to outweigh a prefix-cache match on the other side.

// BatchPrefillScorer is a PrefillScorer whose score of a pod depends on the other
// candidates, so the router hands it all of them in one call.
type BatchPrefillScorer interface {
	PrefillScorer
	// ScorePods returns two scores per pod, lower is better: blended chooses the pod of a
	// roleset, and pairing is what that pod's roleset is compared with others by. podKeys
	// and reqCnts are parallel to pods; maxRequestCount is as for ScorePod.
	ScorePods(pods []*v1.Pod, podKeys []string, reqCnts []float64, maxRequestCount float64) (blended, pairing []float64)
}

// BatchDecodeScorePolicy is a DecodeScorePolicy whose score of a pod depends on the other
// candidates, so the router hands it all of them in one call.
type BatchDecodeScorePolicy interface {
	DecodeScorePolicy
	// ScoreDecodePods returns two scores per pod, as BatchPrefillScorer.ScorePods does;
	// inputs is parallel to pods.
	ScoreDecodePods(routingCtx *types.RoutingContext, pods []*v1.Pod, inputs []DecodePodInput) (blended, pairing []float64)
}

// blendScores combines lower-is-better raw scores, raw[i][p] being scorer i on pod p. Each
// scorer's scores are normalized to [0, 1] across the pods (see routeutil.NormalizeScores)
// and averaged by weight. The result is 1 minus that average, so it stays lower-is-better
// as PD pairing expects. A non-finite raw score counts as that scorer's worst.
func blendScores(raw [][]float64, weights []int, pods int) []float64 {
	scored := make([]bool, pods)
	for p := range scored {
		scored[p] = true
	}
	sums := make([]float64, pods)
	total := 0.0
	for i, scores := range raw {
		weight := float64(weights[i])
		total += weight
		for p, norm := range routeutil.NormalizeScores(scores, scored, types.PolarityLeast) {
			sums[p] += weight * norm
		}
	}
	blended := make([]float64, pods)
	for p := range blended {
		blended[p] = 1 - sums[p]/total
	}
	return blended
}

// rolesetGroups returns the indices of pods grouped by roleset, in the order each roleset
// first appears.
func rolesetGroups(pods []*v1.Pod) [][]int {
	index := make(map[string]int)
	var groups [][]int
	for p, pod := range pods {
		roleset := pod.Labels[RoleSetLabel]
		g, ok := index[roleset]
		if !ok {
			g = len(groups)
			index[roleset] = g
			groups = append(groups, nil)
		}
		groups[g] = append(groups[g], p)
	}
	return groups
}

// rolesetMax returns the largest of values at indices, floored at 1 as the router floors
// its batch-wide maxima.
func rolesetMax(indices []int, value func(int) float64) float64 {
	m := 1.0
	for _, p := range indices {
		m = math.Max(m, value(p))
	}
	return m
}

// worstForNaN replaces the NaN entries of scores, in place, with the largest other one.
// As a pairing score a NaN would drop its roleset and become the pass maximum, which
// math.Max propagates and which then makes every roleset's final score NaN.
func worstForNaN(scores []float64) []float64 {
	worst := 0.0
	for _, score := range scores {
		if score > worst {
			worst = score
		}
	}
	for i, score := range scores {
		if math.IsNaN(score) {
			scores[i] = worst
		}
	}
	return scores
}

func scorerListName(names []string, weights []int) string {
	entries := make([]string, len(names))
	for i := range names {
		entries[i] = fmt.Sprintf("%s:%d", names[i], weights[i])
	}
	return strings.Join(entries, ",")
}

// ResolvePrefillScorerList builds the prefill policy of a scorer list. A list takes
// prefix_cache and least_request. newPrefixCache builds the former, whose tokenizer and
// prefix index belong to the caller. A single name is a list of one. The policy of a
// list with prefix_cache is a PrefixSeedablePrefillPolicy.
func ResolvePrefillScorerList(raw string, newPrefixCache func() PrefillScorePolicy) (PrefillScorePolicy, error) {
	items, err := routeutil.ParseWeightedList(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	list := &scorerListPrefillPolicy{}
	var seeder PrefixSeedablePrefillPolicy
	names := make([]string, 0, len(items))
	for _, item := range items {
		var policy PrefillScorePolicy
		switch item.Name {
		case PrefillScorePolicyPrefixCache:
			policy = newPrefixCache()
			seeder, _ = policy.(PrefixSeedablePrefillPolicy)
		case PrefillScorePolicyLeastRequest:
			policy = NewLeastRequestPrefillPolicy()
		default:
			return nil, fmt.Errorf("unknown prefill scorer %q (a scorer list takes %s and %s)",
				item.Name, PrefillScorePolicyPrefixCache, PrefillScorePolicyLeastRequest)
		}
		list.policies = append(list.policies, policy)
		list.weights = append(list.weights, item.Coefficient)
		names = append(names, policy.Name())
	}
	if len(list.policies) == 1 {
		return list.policies[0], nil
	}
	list.name = scorerListName(names, list.weights)
	if seeder != nil {
		return &seedableScorerListPrefillPolicy{scorerListPrefillPolicy: list, seeder: seeder}, nil
	}
	return list, nil
}

// seedableScorerListPrefillPolicy is a scorer list with a scorer that can seed the
// prefix match, which the router does before choosing the candidate pods.
type seedableScorerListPrefillPolicy struct {
	*scorerListPrefillPolicy
	seeder PrefixSeedablePrefillPolicy
}

func (p *seedableScorerListPrefillPolicy) SeedPrefixMatch(routingCtx *types.RoutingContext, readyPodsMap map[string]struct{}) (map[string]int, []uint64, bool) {
	return p.seeder.SeedPrefixMatch(routingCtx, readyPodsMap)
}

type scorerListPrefillPolicy struct {
	name     string
	policies []PrefillScorePolicy
	weights  []int
}

func (p *scorerListPrefillPolicy) Name() string { return p.name }

func (p *scorerListPrefillPolicy) Prepare(routingCtx *types.RoutingContext, pods []*v1.Pod, readyPodsMap map[string]struct{}) (PrefillScorer, error) {
	scorers := make([]PrefillScorer, len(p.policies))
	for i, policy := range p.policies {
		scorer, err := policy.Prepare(routingCtx, pods, readyPodsMap)
		if err != nil {
			return nil, fmt.Errorf("prefill scorer %s: %w", policy.Name(), err)
		}
		scorers[i] = scorer
	}
	return &scorerListPrefillScorer{name: p.name, scorers: scorers, weights: p.weights}, nil
}

type scorerListPrefillScorer struct {
	name    string
	scorers []PrefillScorer
	weights []int
}

// PrefixHashes returns those of the listed scorer that uses the prefix cache, so that
// the router warms the index for the pod it picks.
func (s *scorerListPrefillScorer) PrefixHashes() []uint64 {
	for _, scorer := range s.scorers {
		if hashes := scorer.PrefixHashes(); hashes != nil {
			return hashes
		}
	}
	return nil
}

// ScorePod satisfies PrefillScorer with the first scorer's score: one pod on its own has
// nothing to be blended against. The router calls ScorePods.
func (s *scorerListPrefillScorer) ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64 {
	return s.scorers[0].ScorePod(pod, reqCnt, maxRequestCount)
}

func (s *scorerListPrefillScorer) ScorePods(pods []*v1.Pod, podKeys []string, reqCnts []float64, maxRequestCount float64) (blended, pairing []float64) {
	score := func(scorer PrefillScorer, p int, maxReqs float64) float64 {
		if keyed, ok := scorer.(KeyedPrefillScorer); ok {
			return keyed.ScorePodByKey(pods[p], podKeys[p], reqCnts[p], maxReqs)
		}
		return scorer.ScorePod(pods[p], reqCnts[p], maxReqs)
	}
	pairing = make([]float64, len(pods))
	for p := range pods {
		pairing[p] = score(s.scorers[0], p, maxRequestCount)
	}
	pairing = worstForNaN(pairing)

	blended = make([]float64, len(pods))
	for _, indices := range rolesetGroups(pods) {
		maxReqs := rolesetMax(indices, func(p int) float64 { return reqCnts[p] })
		raw := make([][]float64, len(s.scorers))
		for i, scorer := range s.scorers {
			raw[i] = make([]float64, len(indices))
			for j, p := range indices {
				raw[i][j] = score(scorer, p, maxReqs)
			}
		}
		for j, b := range blendScores(raw, s.weights, len(indices)) {
			blended[indices[j]] = b
		}
	}
	if klog.V(4).Enabled() {
		for p, pod := range pods {
			klog.V(4).InfoS("prefill_score", "pod_name", pod.Name, "policy", s.name,
				"score", blended[p], "pairing_score", pairing[p], "running_reqs", reqCnts[p])
		}
	}
	return blended, pairing
}

// resolveDecodeScorerList builds the decode policy of a scorer list. conductor and
// token_load cannot be listed: they need state the router only prepares when they score
// alone.
func resolveDecodeScorerList(raw string) (DecodeScorePolicy, error) {
	items, err := routeutil.ParseWeightedList(raw)
	if err != nil {
		return nil, err
	}
	list := &scorerListDecodePolicy{}
	names := make([]string, 0, len(items))
	for _, item := range items {
		policy, ok := lookupDecodePolicy(canonicalDecodePolicyName(item.Name))
		if !ok {
			return nil, fmt.Errorf("unknown decode scorer %q", item.Name)
		}
		if name := policy.Name(); name == DecodePolicyConductor || name == DecodePolicyTokenLoad {
			return nil, fmt.Errorf("decode scorer %q cannot be used in a scorer list", name)
		}
		list.policies = append(list.policies, policy)
		list.weights = append(list.weights, item.Coefficient)
		names = append(names, string(policy.Name()))
	}
	if len(list.policies) == 1 {
		return list.policies[0], nil
	}
	list.name = DecodePolicyName(scorerListName(names, list.weights))
	return list, nil
}

// DecodePolicyIncludes reports whether the resolved decode policy is name or a
// scorer list containing name. Routing behaviour that extends beyond scoring,
// such as cache_load's prefix matching and crediting, keys on this so a list
// like "cache_load:2,least_request:1" behaves like cache_load for those steps.
func DecodePolicyIncludes(policy DecodeScorePolicy, name DecodePolicyName) bool {
	if policy == nil {
		return false
	}
	if policy.Name() == name {
		return true
	}
	if list, ok := policy.(*scorerListDecodePolicy); ok {
		for _, p := range list.policies {
			if p.Name() == name {
				return true
			}
		}
	}
	return false
}

type scorerListDecodePolicy struct {
	name     DecodePolicyName
	policies []DecodeScorePolicy
	weights  []int
}

func (p *scorerListDecodePolicy) Name() DecodePolicyName { return p.name }

func (p *scorerListDecodePolicy) Describe() string {
	return fmt.Sprintf("scorer list %s: weighted average of each scorer's normalized scores picks the pod, %s compares rolesets",
		p.name, p.policies[0].Name())
}

// ScoreDecodePod satisfies DecodeScorePolicy with the first policy's score: one pod on its
// own has nothing to be blended against. The router calls ScoreDecodePods.
func (p *scorerListDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	return p.policies[0].ScoreDecodePod(routingCtx, pod, in)
}

func (p *scorerListDecodePolicy) ScoreDecodePods(routingCtx *types.RoutingContext, pods []*v1.Pod, inputs []DecodePodInput) (blended, pairing []float64) {
	score := func(policy DecodeScorePolicy, j int, in DecodePodInput) float64 {
		if in.ColdStartScore > 0 {
			return in.ColdStartScore
		}
		return policy.ScoreDecodePod(routingCtx, pods[j], in)
	}
	pairing = make([]float64, len(pods))
	for j := range pods {
		pairing[j] = score(p.policies[0], j, inputs[j])
	}
	pairing = worstForNaN(pairing)

	blended = make([]float64, len(pods))
	for _, indices := range rolesetGroups(pods) {
		maxReqs := rolesetMax(indices, func(j int) float64 { return inputs[j].RunningReqs })
		maxThroughput := rolesetMax(indices, func(j int) float64 { return inputs[j].Throughput })
		maxFreeGPU := rolesetMax(indices, func(j int) float64 { return inputs[j].FreeGPUPercent })
		raw := make([][]float64, len(p.policies))
		for i, policy := range p.policies {
			raw[i] = make([]float64, len(indices))
			for k, j := range indices {
				in := inputs[j]
				in.MaxRequestCount, in.MaxThroughput, in.MaxFreeGPUUsage = maxReqs, maxThroughput, maxFreeGPU
				raw[i][k] = score(policy, j, in)
			}
		}
		for k, b := range blendScores(raw, p.weights, len(indices)) {
			blended[indices[k]] = b
		}
	}
	if klog.V(4).Enabled() {
		for j, pod := range pods {
			klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
				"policy", p.name, "decode_score", blended[j], "pairing_score", pairing[j])
		}
	}
	return blended, pairing
}
