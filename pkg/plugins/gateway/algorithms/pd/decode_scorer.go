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
	"sort"
	"strings"
	"sync"

	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type DecodePolicyName string

const (
	// DecodePolicyLoadBalancing routes to the pod with the best balance of
	// running-request count, generation throughput, and free GPU headroom.
	// The load-balance routing strategy has its own formula, unrelated to this
	// one. The former name, load_balancing, is still accepted.
	DecodePolicyLoadBalancing DecodePolicyName = "load_balance"

	// DecodePolicyLeastRequest routes to the pod with the fewest active decode
	// requests (including pending requests not yet reflected in metrics).
	DecodePolicyLeastRequest DecodePolicyName = "least_request"

	// DecodePolicyConductor routes to the pod with the lowest estimated TBT
	// (time between tokens) after adding the request, accounting for GPU-cache
	// pressure. Uses throughput-derived TBT, sublinear batch-size scaling, and
	// a penalty for pods above the GPU-cache utilization threshold.
	DecodePolicyConductor DecodePolicyName = "conductor"

	// DecodePolicyTokenLoad routes to the pod with the fewest prompt tokens
	// charged to it by the gateway's decode ledger (TokenLoadTracker): the
	// requests routed to it that have not completed, weighted by prompt size.
	DecodePolicyTokenLoad DecodePolicyName = "token_load"

	// DecodePolicyCacheLoad blends the pod's decode-side prefix match with its
	// request load, mirroring the prefill hybrid blend, so a session's next
	// turn prefers the decode pod already holding its KV prefix. It reads the
	// decode pod keys credited in the shared prefix index; crediting is active
	// when AIBRIX_DECODE_PREFIX_AFFINITY is on or this policy is selected, so
	// with neither, every match is zero and the score degrades to the load term
	// alone.
	DecodePolicyCacheLoad DecodePolicyName = "cache_load"
)

const (
	ScorePolicyLoadBalancing = string(DecodePolicyLoadBalancing)
	ScorePolicyLeastRequest  = string(DecodePolicyLeastRequest)
	ScorePolicyConductor     = string(DecodePolicyConductor)
	ScorePolicyTokenLoad     = string(DecodePolicyTokenLoad)
	ScorePolicyCacheLoad     = string(DecodePolicyCacheLoad)
)

// legacyDecodePolicyLoadBalancing is the former name of DecodePolicyLoadBalancing.
// Deployed configuration uses it.
const legacyDecodePolicyLoadBalancing = "load_balancing"

// canonicalDecodePolicyName lower-cases and trims name and maps a former
// built-in policy name to the current one.
func canonicalDecodePolicyName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == legacyDecodePolicyLoadBalancing {
		return string(DecodePolicyLoadBalancing)
	}
	return name
}

// Default values for ConductorDecodePolicy.
const (
	DefaultGPUCachePressureThreshold = 0.9
	DefaultGPUCachePressurePenalty   = 1.5
	DefaultDecodeTBTFallbackMs       = 20.0
)

// Weights for the load_balance score numerator:
//
//	score = (wRun*normRunningReqs + wThru*normInverseThroughput) / normFreeGPU
//
// Configurable via AIBRIX_DECODE_LB_WEIGHT_RUNNING and
// AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT, or per request through the model config
// profile knobs routingConfig.pd.decodeLBWeightRunning and
// routingConfig.pd.decodeLBWeightThroughput. Default equal weighting
// (1.0 / 1.0) preserves historical behaviour.
var (
	decodeLBWeightRunningReq   = utils.LoadEnvFloat("AIBRIX_DECODE_LB_WEIGHT_RUNNING", 1.0)
	decodeLBWeightThroughput   = utils.LoadEnvFloat("AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT", 1.0)
	decodePolicyRegistryMu     sync.RWMutex
	decodePolicyRegistryCustom = map[string]func() DecodeScorePolicy{}
)

// DecodePodInput bundles the per-pod metrics and per-batch maxima needed for
// one decode scoring pass. Maxima are enforced to be positive by the PD router
// (typically floored at 1.0) so that normalisation denominators are never zero.
type DecodePodInput struct {
	RunningReqs        float64 // active decode requests on this pod (incl. pending)
	Throughput         float64 // AvgGenerationThroughputToksPerS for the model
	ThroughputFallback bool    // true when Throughput came from a fleet default (not measured on pod)
	FreeGPUPercent     float64 // 100 - KVCacheUsagePerc*100, floored at 0.1
	MaxRequestCount    float64 // max RunningReqs across the candidate decode pods
	MaxThroughput      float64 // max Throughput across the candidate decode pods
	MaxFreeGPUUsage    float64 // max FreeGPUPercent across the candidate decode pods
	DecodeTokens       float64 // pod decode ledger (token_load): prompt tokens + generated output
	// PrefixMatchPct is this pod's match (0-100) in the decode prefix index
	// for the request's prefix hashes, filled by the router for cache_load.
	// Zero when the feature is off or the pod holds nothing.
	PrefixMatchPct float64
	// ColdStartScore is set (> 0) for a pod without metrics yet, only on the
	// inputs of a BatchDecodeScorePolicy: a scorer list uses it as every
	// scorer's raw score of that pod.
	ColdStartScore float64
}

// RolesetDecodePick is the winning decode pod for one roleset after comparing
// scores within that roleset (lower score is better).
type RolesetDecodePick struct {
	Pod   *v1.Pod
	Score float64
}

// DecodeScoreRun is the outcome of a single call to scoreDecodePods.
//
//   - PerRoleset empty with Err == nil: no decode pod produced a usable score
//     (e.g. the input list was empty or every score was NaN after fallback).
//   - Err non-nil: the pass failed in a way the router should surface to the caller.
//   - FallbackUsed true: at least one pod's primary-policy score was invalid (NaN)
//     and was replaced by load_balance for that pod.
//   - MaxScore is the largest raw score produced in the pass, used by selectFinalPDPair
//     to normalise decode scores before combining them with prefill scores.
type DecodeScoreRun struct {
	PerRoleset   map[string]RolesetDecodePick
	MaxScore     float64
	Err          error
	FallbackUsed bool
	Policy       DecodePolicyName
}

// DecodeScorePolicy is the stateless scoring strategy for decode pod selection.
// Implementations are selected via AIBRIX_DECODE_SCORE_POLICY or registered
// dynamically with RegisterDecodePolicy.
//
// To add a new decode scoring strategy: implement this interface and call
// RegisterDecodePolicy before NewPDRouter is invoked.
type DecodeScorePolicy interface {
	// Name returns the canonical policy identifier used in log lines and metrics.
	Name() DecodePolicyName
	// Describe returns a short human-readable summary for observability (e.g. startup logs).
	Describe() string
	// ScoreDecodePod returns a score for one decode pod; lower is better.
	ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64
}

// LoadBalancingDecodePolicy scores decode pods by combining three normalised
// metrics: running-request count (higher → worse), generation throughput
// (lower → worse, expressed as inverse), and free GPU headroom (higher → better):
//
//	score = (wRun*normRunningReqs + wThru*(1 - normThroughput)) / normFreeGPU
//
// Weights are set by AIBRIX_DECODE_LB_WEIGHT_RUNNING and
// AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT (default 1.0 each).
type LoadBalancingDecodePolicy struct{}

func (LoadBalancingDecodePolicy) Name() DecodePolicyName { return DecodePolicyLoadBalancing }

func (LoadBalancingDecodePolicy) Describe() string {
	return fmt.Sprintf("load_balance: (wRun*normRun + wThru*normThru) / normFreeGPU; wRun=%g wThru=%g (AIBRIX_DECODE_LB_WEIGHT_*)",
		decodeLBWeightRunningReq, decodeLBWeightThroughput)
}

func (LoadBalancingDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	weights := routingCtx.PDOverrides().DecodeLB
	weightRunning := weights.WeightRunning
	weightThroughput := weights.WeightThroughput

	normalizedRunningReqs := in.RunningReqs / in.MaxRequestCount
	normalizedThroughput := 1 - in.Throughput/in.MaxThroughput
	normalizedFreeGPUPercent := in.FreeGPUPercent / in.MaxFreeGPUUsage

	numer := weightRunning*normalizedRunningReqs + weightThroughput*normalizedThroughput
	decodeScore := numer / normalizedFreeGPUPercent

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
			"policy", DecodePolicyLoadBalancing, "decode_score", decodeScore,
			"score", fmt.Sprintf("(%g*%f + %g*%f) / %f", weightRunning, normalizedRunningReqs, weightThroughput, normalizedThroughput, normalizedFreeGPUPercent),
			"running_reqs", in.RunningReqs, "max_running_reqs", in.MaxRequestCount,
			"throughput", in.Throughput, "max_throughput", in.MaxThroughput,
			"free_gpu", in.FreeGPUPercent, "max_free_gpu_usage", in.MaxFreeGPUUsage)
	}

	return decodeScore
}

// LeastRequestDecodePolicy scores decode pods solely by their running-request
// count (including pending decode requests not yet visible in metrics). It is
// the simplest policy and useful when GPU-memory headroom differences between
// pods are negligible or when throughput metrics are unavailable.
type LeastRequestDecodePolicy struct{}

func (LeastRequestDecodePolicy) Name() DecodePolicyName { return DecodePolicyLeastRequest }

func (LeastRequestDecodePolicy) Describe() string {
	return "least_request: raw running decode request count (including pending)"
}

func (LeastRequestDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
			"policy", DecodePolicyLeastRequest, "running_reqs", in.RunningReqs)
	}

	return in.RunningReqs
}

// ConductorDecodePolicy scores decode pods by an estimated per-request TBT
// ranking proxy after adding the request, with a GPU-cache pressure penalty.
//
//	token_gap_ms = 1000 / Throughput (or DefaultDecodeTBTFallbackMs when unmeasured)
//	estimated_TBT = (max(running_reqs, 1) + 1) * token_gap_ms
//	if gpu_cache_usage > threshold: estimated_TBT *= penalty
//
// Note: this proxy holds aggregate Throughput constant when adding one request
// (overestimating marginal TBT on large batches only in proportion, preserving rank
// order); scrape-window mismatch amplification is tracked separately.
// Lower score is better.
type ConductorDecodePolicy struct{}

func (ConductorDecodePolicy) Name() DecodePolicyName { return DecodePolicyConductor }

func (ConductorDecodePolicy) Describe() string {
	return fmt.Sprintf("conductor: estimated TBT after adding request; gpu_penalty=%gx above %.0f%% usage",
		DefaultGPUCachePressurePenalty, DefaultGPUCachePressureThreshold*100)
}

func (ConductorDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	// Throughput is the aggregate generation throughput across all running requests on the pod.
	// Per-request TBT scales with batch size: (runningReqs + 1) * (1000 / Throughput).
	runningReqs := math.Max(in.RunningReqs, 1.0)
	tokenGapMs := DefaultDecodeTBTFallbackMs
	if in.Throughput > 0 {
		tokenGapMs = 1000.0 / in.Throughput
	}
	throughputMeasured := in.Throughput > 0 && !in.ThroughputFallback
	estimatedTBT := (runningReqs + 1.0) * tokenGapMs

	// GPU-cache pressure penalty.
	gpuCacheUsage := 1.0 - in.FreeGPUPercent/100.0
	if gpuCacheUsage > DefaultGPUCachePressureThreshold {
		estimatedTBT *= DefaultGPUCachePressurePenalty
	}

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
			"policy", DecodePolicyConductor, "decode_score", estimatedTBT,
			"token_gap_ms", tokenGapMs, "throughput_measured", throughputMeasured,
			"running_reqs", in.RunningReqs, "gpu_cache_usage", gpuCacheUsage,
			"throughput", in.Throughput, "free_gpu_percent", in.FreeGPUPercent)
	}

	return estimatedTBT
}

// TokenLoadDecodePolicy scores decode pods by the KV the gateway has routed to
// them: a request is charged its prompt size when its decode pod is selected and
// released when it completes (see TokenLoadTracker), and the router adds an
// estimate of the output the outstanding requests have generated since (see
// TokenLoadTracker.DecodeGrowth). A decode pod receives the whole prompt's KV
// from the prefill pod, so this tracks the KV each decoder holds, updated
// synchronously with every selection instead of once per metric refresh. Lower
// is better.
type TokenLoadDecodePolicy struct{}

func (TokenLoadDecodePolicy) Name() DecodePolicyName { return DecodePolicyTokenLoad }

func (TokenLoadDecodePolicy) Describe() string {
	return "token_load: prompt tokens charged to the decode pod by the gateway ledger"
}

func (TokenLoadDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
			"policy", DecodePolicyTokenLoad, "decode_tokens", in.DecodeTokens)
	}
	return in.DecodeTokens
}

// decodePrefixAffinityWeight is how much a full prefix match discounts a decode
// pod's score in cache_load, on the same 0-1 scale as the normalized load term:
// score = runningReqs/maxRunningReqs + (1 - matchPct/100) * weight.
// AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT overrides the default; [0, 1].
var decodePrefixAffinityWeight = loadEnvFloatInRange("AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT", DefaultDecodePrefixAffinityWeight, 0, 1)

// DefaultDecodeMinMatchPct is the decode-side floor applied when the request's
// effective MinMatchPct is 0 (AIBRIX_MIN_MATCH_PCT unset or 0, and no profile
// minMatchPct). A tiny match,
// such as a shared system prompt, would otherwise pull every session onto one
// decode pod and the pod would snowball.
const DefaultDecodeMinMatchPct = 10.0

// decodeMinMatchPct is the decode-only floor, AIBRIX_DECODE_MIN_MATCH_PCT
// (0 to 100); an invalid value falls back to the default. The request's
// resolved MinMatchPct above 0 (AIBRIX_MIN_MATCH_PCT or a profile minMatchPct)
// wins over it.
var decodeMinMatchPct = loadEnvFloatInRange("AIBRIX_DECODE_MIN_MATCH_PCT", DefaultDecodeMinMatchPct, 0, 100)

func effectiveDecodeMinMatchPct(override float64) float64 {
	if override > 0 {
		return override
	}
	return decodeMinMatchPct
}

// EffectiveDecodeMinMatchPct returns the decode match floor for a request: the
// request's resolved MinMatchPct when it is above 0, else the decode default.
func EffectiveDecodeMinMatchPct(routingCtx *types.RoutingContext) float64 {
	return effectiveDecodeMinMatchPct(routingCtx.PDOverrides().MinMatchPct)
}

// DefaultDecodePrefixAffinityWeight is the weight the affinity was measured to
// bind at. A full match is worth 0.8 of the normalized load range, so a pod
// holding the prefix wins against a pod up to 80% of the fleet maximum less
// loaded, and loses to one that is more loaded than that.
//
// The 0.25 this started at showed no clear effect in the cluster runs reviewed
// on #3696: the discount rarely changed the pick. At 0.8 the kind 1P2D vLLM
// runs on #3696 measured 33 of 36 follow-up turns sticky against 13 of 36 with
// affinity off, and 25.7% less NIXL transfer. The load cap, the 10% free-KV
// withhold and the min-match floor are what keep affinity from choosing an
// overloaded pod, not a small weight.
const DefaultDecodePrefixAffinityWeight = 0.8

// CacheLoadDecodePolicy scores decode pods by blending request load with their
// decode-side prefix match:
//
//	score = runningReqs / maxRunningReqs + (1 - matchPct/100) * weight
//
// matchPct comes from the decode pod keys in the shared prefix index
// (DecodePodInput.PrefixMatchPct),
// clamped by the request's MinMatchPct override, or by AIBRIX_DECODE_MIN_MATCH_PCT (default 10) when none is set. Lower is better. With no
// decode credits every match is zero and the policy ranks like least_request. Overloaded
// and KV-full pods never get a match: the router withholds their prefix match
// before scoring (see decodePrefixMatches), so affinity cannot choose them.
type CacheLoadDecodePolicy struct{}

func (CacheLoadDecodePolicy) Name() DecodePolicyName { return DecodePolicyCacheLoad }

func (CacheLoadDecodePolicy) Describe() string {
	return fmt.Sprintf("cache_load: normRun + (1 - matchPct/100) * %g (AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT)", decodePrefixAffinityWeight)
}

func (CacheLoadDecodePolicy) ScoreDecodePod(routingCtx *types.RoutingContext, pod *v1.Pod, in DecodePodInput) float64 {
	matchPct := float64(ClampMinMatch(int(in.PrefixMatchPct), EffectiveDecodeMinMatchPct(routingCtx)))
	load := in.RunningReqs / in.MaxRequestCount
	score := load + (1-matchPct/100)*decodePrefixAffinityWeight

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("decode_score", "request_id", routingCtx.RequestID, "pod_name", pod.Name,
			"policy", DecodePolicyCacheLoad, "decode_score", score,
			"score", fmt.Sprintf("%f / %f + (1 - %f/100) * %g", in.RunningReqs, in.MaxRequestCount, matchPct, decodePrefixAffinityWeight),
			"prefix_match_percent", matchPct, "raw_match_percent", in.PrefixMatchPct,
			"running_reqs", in.RunningReqs, "max_running_reqs", in.MaxRequestCount)
	}

	return score
}

// UsesDecodeTokenLoad reports whether policy scores from the decode ledger, so
// the router must charge the ledger when it selects a decode pod.
func UsesDecodeTokenLoad(policy DecodeScorePolicy) bool {
	return policy != nil && policy.Name() == DecodePolicyTokenLoad
}

// decodePolicyFactories is the immutable registry of built-in decode scoring
// policies. Custom policies registered at runtime go into decodePolicyRegistryCustom
// so that the built-in map never needs a mutex.
var decodePolicyFactories = map[string]func() DecodeScorePolicy{
	string(DecodePolicyLoadBalancing): func() DecodeScorePolicy { return LoadBalancingDecodePolicy{} },
	string(DecodePolicyLeastRequest):  func() DecodeScorePolicy { return LeastRequestDecodePolicy{} },
	string(DecodePolicyConductor):     func() DecodeScorePolicy { return ConductorDecodePolicy{} },
	string(DecodePolicyTokenLoad):     func() DecodeScorePolicy { return TokenLoadDecodePolicy{} },
	string(DecodePolicyCacheLoad):     func() DecodeScorePolicy { return CacheLoadDecodePolicy{} },
}

// RegisterDecodePolicy registers a custom decode scoring policy factory under
// name (case-insensitive, trimmed, aliases resolved as in
// canonicalDecodePolicyName). Calling this with a name that already exists
// replaces the previous factory. Nil factories are rejected with a warning.
// Must be called before ResolveDecodePolicy is invoked for the same name; safe
// for concurrent use.
func RegisterDecodePolicy(name string, factory func() DecodeScorePolicy) {
	if factory == nil {
		klog.Warningf("RegisterDecodePolicy ignored: nil factory for name %q", name)
		return
	}
	decodePolicyRegistryMu.Lock()
	defer decodePolicyRegistryMu.Unlock()
	decodePolicyRegistryCustom[canonicalDecodePolicyName(name)] = factory
}

// ResolveDecodePolicy resolves raw (e.g. from AIBRIX_DECODE_SCORE_POLICY) to a
// DecodeScorePolicy. The default is load_balance on its own, and an empty raw
// string resolves to it. raw may otherwise name one policy or, to opt in to
// blending, a scorer list (see scorer_list.go). Names are lower-cased, trimmed
// and de-aliased, then looked up in the custom registry first and the built-in
// factory map second. Returns unknown=true when raw is not recognised, in which
// case policy is load_balance and canonical is DecodePolicyLoadBalancing.
func ResolveDecodePolicy(raw string) (policy DecodeScorePolicy, canonical DecodePolicyName, unknown bool) {
	key := canonicalDecodePolicyName(raw)
	if key == "" {
		key = string(DecodePolicyLoadBalancing)
	}
	if p, ok := lookupDecodePolicy(key); ok {
		return p, p.Name(), false
	}
	if strings.ContainsAny(key, ",:") {
		p, err := resolveDecodeScorerList(key)
		if err == nil {
			return p, p.Name(), false
		}
		klog.Warningf("invalid decode scorer list %q: %v", raw, err)
	}
	return LoadBalancingDecodePolicy{}, DecodePolicyLoadBalancing, true
}

// lookupDecodePolicy builds the policy registered under the canonical name key.
func lookupDecodePolicy(key string) (DecodeScorePolicy, bool) {
	decodePolicyRegistryMu.RLock()
	f, ok := decodePolicyRegistryCustom[key]
	decodePolicyRegistryMu.RUnlock()
	if !ok {
		f, ok = decodePolicyFactories[key]
	}
	if !ok || f == nil {
		return nil, false
	}
	p := f()
	return p, p != nil
}

// ValidDecodePolicyNames returns the sorted list of all recognised decode
// policy names, including both built-in and dynamically registered custom ones.
// Used in log/error messages to guide operators toward valid values.
func ValidDecodePolicyNames() []string {
	names := []string{string(DecodePolicyLoadBalancing), string(DecodePolicyLeastRequest), string(DecodePolicyConductor), string(DecodePolicyTokenLoad), string(DecodePolicyCacheLoad)}
	decodePolicyRegistryMu.RLock()
	defer decodePolicyRegistryMu.RUnlock()
	for name := range decodePolicyRegistryCustom {
		if _, builtin := decodePolicyFactories[name]; !builtin {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// InvalidDecodeScore reports whether score s cannot be used for routing.
// Only NaN is treated as invalid; +Inf is allowed so that a pod with zero free
// GPU headroom (causing division by zero in load_balance) is routed last
// rather than skipped, preserving historical behaviour.
func InvalidDecodeScore(s float64) bool {
	return math.IsNaN(s)
}
