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

// Package pd contains the scoring types used by the PD (prefill-decode)
// disaggregated-inference router. The scoring logic is split across these
// files:
//
//   - prefill_scorer.go  — PrefillScorePolicy / PrefillScorer interfaces and
//     their built-in implementations (prefix_cache, least_request, conductor,
//     token_load, hybrid_cache_load).
//   - decode_scorer.go   — DecodeScorePolicy / DecodeScorer interfaces and
//     their built-in implementations (load_balance, least_request), plus the
//     policy registry used by AIBRIX_DECODE_SCORE_POLICY.
//   - scorer_list.go     — weighted scorer lists, which blend several of the
//     above into one prefill or decode score.
//   - trackers.go        — PrefillRequestTracker and PendingDecodeTracker,
//     which bridge the gap between pod selection and actual request start.
//   - token_load_tracker.go — TokenLoadTracker, the token-weighted prefill
//     load ledger behind the token_load and hybrid_cache_load policies.
//   - bucket_serving.go  — BucketServeTracker, the gateway half of a
//     BucketServe-style bucketer: prompt-length bands, adapted to the observed
//     traffic, that the prefill path uses to prefer one roleset per band.
package pd

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	// PrefillScorePolicyPrefixCache selects the prefix-cache scoring policy,
	// which routes prefill requests to pods that already hold matching KV-cache
	// blocks, weighted by the pod's current running-request count.
	PrefillScorePolicyPrefixCache = "prefix_cache"

	// PrefillScorePolicyLeastRequest selects the least-request scoring policy,
	// which routes prefill requests purely by the lowest running-request count
	// without consulting the prefix cache.
	PrefillScorePolicyLeastRequest = "least_request"

	// PrefillScorePolicyConductor selects the conductor scoring policy, which
	// estimates the TTFT (contains queue, prefix, and prefill) for each pod
	PrefillScorePolicyConductor = "conductor"

	// PrefillScorePolicyTokenLoad selects the token-load scoring policy, which
	// routes prefill requests to the pod with the lowest token-weighted load
	// as tracked by TokenLoadTracker, without consulting the prefix cache.
	PrefillScorePolicyTokenLoad = "token_load"

	// PrefillScorePolicyHybridCacheLoad selects the hybrid scoring policy,
	// which discounts a pod's token-weighted load by its prefix-cache match so
	// that cache affinity wins on idle pods and load wins on busy ones.
	PrefillScorePolicyHybridCacheLoad = "hybrid_cache_load"

	// DefaultHybridCacheLoadFactor is how much a full prefix match discounts a
	// pod's token load under hybrid_cache_load: score = load × (1 − factor)
	// at 100 % match.
	DefaultHybridCacheLoadFactor = 0.5

	// DefaultMinMatchPct is the prefix-match percentage below which
	// prefix_cache and hybrid_cache_load treat a match as no match. 0 keeps
	// every match.
	DefaultMinMatchPct = 0.0

	// Default TTFT estimation coefficients for conductor policy.
	// Units: time in milliseconds, tokens are unitless.
	//
	// Prefix time model: T = PrefixTimeCoeffA * tokens + PrefixTimeCoeffB
	DefaultPrefixTimeCoeffA = 0.005
	DefaultPrefixTimeCoeffB = 1.0
	// Prefill time model: T = PrefillTimeCoeffA * tokens^PrefillTimeCoeffB + PrefillTimeCoeffC
	DefaultPrefillTimeCoeffA = 0.001
	DefaultPrefillTimeCoeffB = 1.5
	DefaultPrefillTimeCoeffC = 5.0
)

// PrefillScorer is a request-scoped scorer created by PrefillScorePolicy. Prepare
// for a single request. Each call to Prepare returns a fresh instance; no state
// is shared across concurrent requests.
type PrefillScorer interface {
	// ScorePod returns a score for pod (lower is better). reqCnt is the pod's
	// current running-request count; maxRequestCount is the maximum across all
	// candidate pods and is used for normalization. Implementations may use pod
	// for logging or metadata lookups (e.g. prefix_cache); implementations that
	// score purely by count (e.g. least_request) may ignore it.
	ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64

	// PrefixHashes returns the token-prefix hashes used to warm the prefix-cache
	// index after a pod is selected. Returns nil when the policy does not use
	// the prefix cache (e.g. least_request).
	PrefixHashes() []uint64
}

// KeyedPrefillScorer is an optional PrefillScorer capability that accepts a
// precomputed pod key (namespace/name, see utils.GeneratePodKey) so callers
// scoring many pods do not recompute GeneratePodKey on every pod inside the
// selection critical section.
type KeyedPrefillScorer interface {
	PrefillScorer
	ScorePodByKey(pod *v1.Pod, podKey string, reqCnt, maxRequestCount float64) float64
}

// PrefillScorePolicy is the stateless factory for per-request PrefillScorers.
// The policy itself holds only immutable config (e.g. tokenizer and cache index
// handles). All per-request state is captured inside the PrefillScorer returned
// by Prepare, so the policy is safe to share across concurrent goroutines.
//
// To add a new prefill scoring strategy: implement this interface and register
// it in NewPDRouter (pd/router/router.go) by handling the new policy name in
// the AIBRIX_PREFILL_SCORE_POLICY switch statement.
type PrefillScorePolicy interface {
	// Prepare is called once per request. pods and readyPodsMap represent the
	// same candidate set; readyPodsMap is keyed by pod key (namespace/name, see
	// utils.GeneratePodKey) and is provided for O(1) lookups.
	// Returns an error only when scoring cannot proceed at all (e.g. tokenization
	// failure); in that case the router falls back to skipping the request.
	Prepare(routingCtx *types.RoutingContext, pods []*v1.Pod, readyPodsMap map[string]struct{}) (PrefillScorer, error)

	// Name returns the policy identifier used in log lines and metrics.
	Name() string
}

// PrefixSeedablePrefillPolicy is implemented by prefix-aware PrefillScorePolicy
// implementations so the PD candidate stage can discover prefix-cache holders
// using the exact same tokenizer and prefix-cache index instance that Prepare
// will later score with. SeedPrefixMatch publishes the raw match on routingCtx
// (via SetPrefixTokens + SetSeededPrefixMatch) so Prepare can project it onto
// the narrowed prefill subset without a second tokenization or index lookup.
type PrefixSeedablePrefillPolicy interface {
	PrefillScorePolicy
	SeedPrefixMatch(routingCtx *types.RoutingContext, readyPodsMap map[string]struct{}) (matchedPods map[string]int, hashes []uint64, ok bool)
}

const pdSeededPrefixLoRAID int64 = -1

// seedPDPrefixMatch tokenizes routingCtx.PrefixText() with tok, queries indexer
// over readyPodsMap, and publishes an immutable SeededPrefixMatch on routingCtx.
// SetPrefixTokens is called before SetSeededPrefixMatch because SetPrefixTokens
// invalidates any prior SeededPrefixMatch.
func seedPDPrefixMatch(
	routingCtx *types.RoutingContext,
	tok tokenizer.Tokenizer,
	indexer *prefixcacheindexer.PrefixHashTable,
	readyPodsMap map[string]struct{},
) (map[string]int, []uint64, bool) {
	if routingCtx == nil || tok == nil || indexer == nil || len(readyPodsMap) == 0 {
		return nil, nil, false
	}
	tokens, err := tok.TokenizeInputText(routingCtx.PrefixText())
	if err != nil {
		return nil, nil, false
	}
	matchedPods, hashes := indexer.MatchPrefixScored(tokens, routingCtx.Model, routeutil.RequestCacheSalt(routingCtx), readyPodsMap, nil)
	hashes = hashes[:len(hashes):len(hashes)]
	routingCtx.SetPrefixTokens(tokens)
	routingCtx.SetSeededPrefixMatch(&types.SeededPrefixMatch{
		Index:   indexer,
		Model:   routingCtx.Model,
		LoRAID:  pdSeededPrefixLoRAID,
		Pods:    readyPodsMap,
		Matches: matchedPods,
		Hashes:  hashes,
	})
	return matchedPods, hashes, true
}

// matchPDPrefix reuses routingCtx.SeededPrefixMatch() when it came from the
// exact same indexer pointer and model and covers every key in readyPodsMap
// (plus PrefixTokens when needTokenCount is true). Otherwise it falls back to
// tokenizing with tok and calling indexer.MatchPrefixScored with the request
// cache_salt and a nil scoring callback to preserve PD match percentages.
func matchPDPrefix(
	routingCtx *types.RoutingContext,
	tok tokenizer.Tokenizer,
	indexer *prefixcacheindexer.PrefixHashTable,
	readyPodsMap map[string]struct{},
	needTokenCount bool,
) (matchedPods map[string]int, hashes []uint64, tokenCount int, err error) {
	if routingCtx == nil || tok == nil || indexer == nil {
		return nil, nil, 0, fmt.Errorf("prefix match requires non-nil routing context, tokenizer, and indexer")
	}
	if snap := routingCtx.SeededPrefixMatch(); snap != nil &&
		snap.Index == indexer &&
		snap.Model == routingCtx.Model &&
		snap.LoRAID == pdSeededPrefixLoRAID {
		if tokens := routingCtx.PrefixTokens(); !needTokenCount || len(tokens) > 0 || routingCtx.PrefixText() == "" {
			covered := true
			projected := make(map[string]int, min(len(readyPodsMap), len(snap.Matches)))
			for key := range readyPodsMap {
				if _, ok := snap.Pods[key]; !ok {
					covered = false
					break
				}
				if pct, ok := snap.Matches[key]; ok {
					projected[key] = pct
				}
			}
			if covered {
				return projected, snap.Hashes[:len(snap.Hashes):len(snap.Hashes)], promptTokenCount(routingCtx, len(tokens), needTokenCount), nil
			}
		}
	}
	tokens, err := tok.TokenizeInputText(routingCtx.PrefixText())
	if err != nil {
		return nil, nil, 0, err
	}
	matchedPods, hashes = indexer.MatchPrefixScored(tokens, routingCtx.Model, routeutil.RequestCacheSalt(routingCtx), readyPodsMap, nil)
	return matchedPods, hashes, promptTokenCount(routingCtx, len(tokens), needTokenCount), nil
}

// promptTokenCount is the prompt length the prefill cost uses. keyTokens counts the tokens of
// the prefix-match key, whose JSON syntax is not prompt, so the count is scaled by the ratio of
// the plain prompt text (routingCtx.Message) to the key. That keeps one tokenization per
// request. It is 0 when the caller does not need a count.
func promptTokenCount(routingCtx *types.RoutingContext, keyTokens int, needTokenCount bool) int {
	key := routingCtx.PrefixText()
	if !needTokenCount || keyTokens == 0 || key == "" {
		return 0
	}
	plain := len(routingCtx.PromptText())
	if plain >= len(key) {
		return keyTokens
	}
	return int(int64(keyTokens) * int64(plain) / int64(len(key)))
}

// prefixCachePrefillPolicy scores prefill pods by prefix-cache hit percentage
// combined with their current running-request count:
//
//	score = (100 - matchPercent) * 0.1 + reqCnt / maxReqCnt
//
// A pod with a 100 % cache match contributes 0.0 from the cache term, so its
// final score is determined solely by load. A pod with no match contributes
// 10.0 from the cache term, making it significantly less preferred.
//
// The cache term spans 10.0 while the load term spans 1.0, so any match at
// all outweighs the whole load range: a 1 % match scores 9.9 + load against
// 10.0 + load for an unmatched pod. Concurrent cold prompts that share only a
// system prompt or a template header match each other's first blocks by a few
// percent on whichever pod was inserted first, which makes that pod a
// deterministic magnet for the rest of the burst. The request's resolved
// MinMatchPct override treats matches below the threshold as no match so that
// such incidental overlap falls through to the load term.
//
// The policy is stateless: tok and prefixCacheIndexer are read-only handles
// shared across all requests. Obtain an instance via NewPrefixCachePrefillPolicy.
type prefixCachePrefillPolicy struct {
	tok                tokenizer.Tokenizer
	prefixCacheIndexer *prefixcacheindexer.PrefixHashTable
}

// NewPrefixCachePrefillPolicy constructs a prefix_cache PrefillScorePolicy over
// the given tokenizer and shared prefix-hash table. The minimum match
// percentage is not a property of the policy: it is the request's resolved
// MinMatchPct override, so a model config profile can raise it for its own
// requests without rebuilding the policy.
func NewPrefixCachePrefillPolicy(tok tokenizer.Tokenizer, prefixCacheIndexer *prefixcacheindexer.PrefixHashTable) PrefillScorePolicy {
	return &prefixCachePrefillPolicy{
		tok:                tok,
		prefixCacheIndexer: prefixCacheIndexer,
	}
}

// SeedPrefixMatch tokenizes with p.tok and queries p.prefixCacheIndexer so the
// PD candidate stage and Prepare share one tokenization and index lookup.
func (p *prefixCachePrefillPolicy) SeedPrefixMatch(routingCtx *types.RoutingContext, readyPodsMap map[string]struct{}) (map[string]int, []uint64, bool) {
	return seedPDPrefixMatch(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap)
}

// Prepare tokenizes routingCtx.PrefixText(), performs a prefix-cache lookup against
// the ready-pod set (reusing a matching SeededPrefixMatch when available), and
// returns a prefixCacheScorer populated with the match percentages and prefix
// hashes for the request.
func (p *prefixCachePrefillPolicy) Prepare(routingCtx *types.RoutingContext, _ []*v1.Pod, readyPodsMap map[string]struct{}) (PrefillScorer, error) {
	matchedPods, hashes, _, err := matchPDPrefix(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap, false)
	if err != nil {
		return nil, err
	}
	minMatchPct := routingCtx.PDOverrides().MinMatchPct
	return &prefixCacheScorer{matchedPods: matchedPods, hashes: hashes, minMatchPct: minMatchPct}, nil
}

func (p *prefixCachePrefillPolicy) Name() string { return PrefillScorePolicyPrefixCache }

// prefixCacheScorer is the request-scoped scorer produced by PrefixCachePrefillPolicy.
// matchedPods maps pod key (namespace/name) → prefix-match percentage (0–100); hashes are the
// token-prefix hashes to be added to the index once a pod is selected.
// Matches below minMatchPct score as no match.
type prefixCacheScorer struct {
	matchedPods map[string]int
	hashes      []uint64
	minMatchPct float64
}

func (s *prefixCacheScorer) PrefixHashes() []uint64 { return s.hashes }

func (s *prefixCacheScorer) ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64 {
	return s.ScorePodByKey(pod, utils.GeneratePodKey(pod.Namespace, pod.Name), reqCnt, maxRequestCount)
}

func (s *prefixCacheScorer) ScorePodByKey(pod *v1.Pod, podKey string, reqCnt, maxRequestCount float64) float64 {
	rawMatch := s.matchedPods[podKey]
	matchPct := float64(ClampMinMatch(rawMatch, s.minMatchPct))
	score := (100-matchPct)*.1 + reqCnt/maxRequestCount
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefill_score", "pod_name", pod.Name,
			"policy", PrefillScorePolicyPrefixCache,
			"score", fmt.Sprintf("(100 - %f) * 0.1 + %f / %f", matchPct, reqCnt, maxRequestCount),
			"prefix_match_percent", matchPct, "raw_match_percent", rawMatch,
			"running_reqs", reqCnt, "max_running_reqs", maxRequestCount)
	}
	return score
}

// leastRequestPrefillPolicy scores prefill pods solely by their running-request
// count with no prefix-cache consultation. It is suitable when prefix-cache
// locality is not important or when a tokenizer is unavailable.
//
// The scorer returned by Prepare is a zero-size struct; no per-request
// allocation is needed. Obtain an instance via NewLeastRequestPrefillPolicy.
type leastRequestPrefillPolicy struct{}

// NewLeastRequestPrefillPolicy returns a least_request PrefillScorePolicy that
// routes to the pod with the fewest active prefill requests.
func NewLeastRequestPrefillPolicy() PrefillScorePolicy {
	return &leastRequestPrefillPolicy{}
}

// Prepare returns a leastRequestScorer; no tokenization or cache lookup is performed.
func (p *leastRequestPrefillPolicy) Prepare(_ *types.RoutingContext, _ []*v1.Pod, _ map[string]struct{}) (PrefillScorer, error) {
	return leastRequestScorer{}, nil
}

func (p *leastRequestPrefillPolicy) Name() string { return PrefillScorePolicyLeastRequest }

// leastRequestScorer is the request-scoped scorer produced by LeastRequestPrefillPolicy.
type leastRequestScorer struct{}

// PrefixHashes returns nil because this policy does not use the prefix cache.
func (s leastRequestScorer) PrefixHashes() []uint64 { return nil }

func (s leastRequestScorer) ScorePod(pod *v1.Pod, reqCnt, _ float64) float64 {
	return s.ScorePodByKey(pod, "", reqCnt, 0)
}

func (s leastRequestScorer) ScorePodByKey(pod *v1.Pod, _ string, reqCnt, _ float64) float64 {
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefill_score", "pod_name", pod.Name,
			"policy", PrefillScorePolicyLeastRequest,
			"running_reqs", reqCnt)
	}
	return reqCnt
}

// ConductorPrefillPolicyConfig contains TTFT estimation coefficients for the conductor policy.
// These coefficients are used to model the time taken for prefix processing and prefill computation.
type ConductorPrefillPolicyConfig struct {
	// PrefixTimeCoeffA is the linear coefficient for prefix time estimation.
	// Prefix time model: T = PrefixTimeCoeffA * tokens + PrefixTimeCoeffB
	PrefixTimeCoeffA float64
	// PrefixTimeCoeffB is the constant offset for prefix time estimation.
	PrefixTimeCoeffB float64
	// PrefillTimeCoeffA is the scaling coefficient for prefill time estimation.
	// Prefill time model: T = PrefillTimeCoeffA * tokens^PrefillTimeCoeffB + PrefillTimeCoeffC
	PrefillTimeCoeffA float64
	// PrefillTimeCoeffB is the exponent for prefill time estimation (accounts for attention complexity).
	PrefillTimeCoeffB float64
	// PrefillTimeCoeffC is the constant offset for prefill time estimation.
	PrefillTimeCoeffC float64
}

// NewConductorPrefillPolicyConfig returns a config with default coefficients.
// different GPU device may have different default coefficients
// A possible solution: add 'device' arg to ConductorPrefillPolicyConfig.
// like ConductorPrefillPolicyConfig("default"), ConductorPrefillPolicyConfig("a100")
//
// now only support default config. arg not applied.
func NewConductorPrefillPolicyConfig() ConductorPrefillPolicyConfig {
	return ConductorPrefillPolicyConfig{
		PrefixTimeCoeffA:  DefaultPrefixTimeCoeffA,
		PrefixTimeCoeffB:  DefaultPrefixTimeCoeffB,
		PrefillTimeCoeffA: DefaultPrefillTimeCoeffA,
		PrefillTimeCoeffB: DefaultPrefillTimeCoeffB,
		PrefillTimeCoeffC: DefaultPrefillTimeCoeffC,
	}
}

// conductorPrefillPolicy estimates TTFT by summing three per-pod components
// estimated_TTFT(pod) = queue(reqCnt, PrefillTimePerRequest) + prefix(matched_tokens) + prefill(unmatched_tokens)
// metricCache is used to get real-time info PrefillTimePerRequest.
type conductorPrefillPolicy struct {
	tok                tokenizer.Tokenizer
	prefixCacheIndexer *prefixcacheindexer.PrefixHashTable
	metricCache        cache.MetricCache
	config             ConductorPrefillPolicyConfig
}

// NewConductorPrefillPolicy constructs a conductor PrefillScorePolicy with the
// given tokenizer, shared prefix-hash table, metric cache, and TTFT estimation config.
func NewConductorPrefillPolicy(tok tokenizer.Tokenizer, prefixCacheIndexer *prefixcacheindexer.PrefixHashTable, metricCache cache.MetricCache, config ConductorPrefillPolicyConfig) PrefillScorePolicy {
	return &conductorPrefillPolicy{
		tok:                tok,
		prefixCacheIndexer: prefixCacheIndexer,
		metricCache:        metricCache,
		config:             config,
	}
}

// SeedPrefixMatch tokenizes with p.tok and queries p.prefixCacheIndexer so the
// PD candidate stage and Prepare share one tokenization and index lookup.
func (p *conductorPrefillPolicy) SeedPrefixMatch(routingCtx *types.RoutingContext, readyPodsMap map[string]struct{}) (map[string]int, []uint64, bool) {
	return seedPDPrefixMatch(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap)
}

// Prepare tokenizes routingCtx.PrefixText(), performs a prefix-cache lookup against the
// ready-pod set (reusing a matching SeededPrefixMatch when available), and prefetches
// each prefill pod's scraped RequestPrefillTimeSeconds histogram mean outside the
// model's selection lock so ScorePod needs no cache lookups.
func (p *conductorPrefillPolicy) Prepare(routingCtx *types.RoutingContext, prefillPods []*v1.Pod, readyPodsMap map[string]struct{}) (PrefillScorer, error) {
	matchedPods, hashes, totalTokens, err := matchPDPrefix(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap, true)
	if err != nil {
		return nil, err
	}
	var avgPrefillTimeMs map[string]float64
	if p.metricCache != nil && len(prefillPods) > 0 {
		avgPrefillTimeMs = make(map[string]float64, len(prefillPods))
		for _, pod := range prefillPods {
			if pod == nil {
				continue
			}
			podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
			avgPrefillTimeMs[podKey] = avgPrefillTimeMsFromCache(p.metricCache, pod.Name, pod.Namespace, routingCtx.MetricModel())
		}
	}
	return &conductorScorer{
		matchedPods:      matchedPods,
		hashes:           hashes,
		totalTokens:      totalTokens,
		metricCache:      p.metricCache,
		modelName:        routingCtx.MetricModel(),
		config:           p.config,
		avgPrefillTimeMs: avgPrefillTimeMs,
	}, nil
}

func (p *conductorPrefillPolicy) Name() string { return PrefillScorePolicyConductor }

// conductorScorer is the request-scoped scorer produced by conductorPrefillPolicy.
type conductorScorer struct {
	matchedPods      map[string]int
	hashes           []uint64
	totalTokens      int
	metricCache      cache.MetricCache
	modelName        string
	config           ConductorPrefillPolicyConfig
	avgPrefillTimeMs map[string]float64
}

func (s *conductorScorer) PrefixHashes() []uint64 { return s.hashes }

// estimateQueue estimates the queue-wait component of TTFT (in ms) as a simple linear function
// of the pod's currently running request count.
//
// queue_estimate = reqCnt * avgPrefillTimeMs
func (s *conductorScorer) estimateQueue(reqCnt float64, avgPrefillTimeMs float64) float64 {
	if reqCnt <= 0 {
		return 0.0
	}
	return reqCnt * avgPrefillTimeMs
}

// estimatePrefix estimates the prefix-cache portion of TTFT (in ms) based on the number of
// tokens already matched in the pod.
//
// use model: T = A * tokens + B (linear)
func (s *conductorScorer) estimatePrefix(matchedTokens float64) float64 {
	if matchedTokens <= 0 {
		return 0.0
	}
	return s.config.PrefixTimeCoeffA*matchedTokens + s.config.PrefixTimeCoeffB
}

// estimatePrefill estimates the prefill-compute portion of TTFT (in ms)
// for the tokens that did not match the prefix cache.
//
// Uses model: T = A * tokens^B + C (superlinear due to attention complexity).
func (s *conductorScorer) estimatePrefill(unmatchedTokens float64) float64 {
	if unmatchedTokens <= 0 {
		return 0.0
	}
	return s.config.PrefillTimeCoeffA*math.Pow(unmatchedTokens, s.config.PrefillTimeCoeffB) + s.config.PrefillTimeCoeffC
}

// getAvgPrefillTimeMs returns the average prefill time (in ms) for the given pod.
// Returns -1 if the metric lookup fails for any reason.
func (s *conductorScorer) getAvgPrefillTimeMs(podName, podNamespace, modelName string) float64 {
	return avgPrefillTimeMsFromCache(s.metricCache, podName, podNamespace, modelName)
}

func avgPrefillTimeMsFromCache(metricCache cache.MetricCache, podName, podNamespace, modelName string) float64 {
	if metricCache == nil {
		return -1
	}
	histogramMetric, err := metricCache.GetMetricValueByPodModel(podName, podNamespace, modelName, metrics.RequestPrefillTimeSeconds)
	if err != nil || histogramMetric == nil {
		return -1
	}
	histogram := histogramMetric.GetHistogramValue()
	if histogram == nil || histogram.Count <= 0 {
		return -1
	}
	return cache.RecentHistogramMean(metricCache, podName, podNamespace, modelName, metrics.RequestPrefillTimeSeconds, histogram) * 1000.0
}

// ScorePod returns the estimated TTFT (in ms) for a single pod by summing the queue,
// prefix, and prefill components. Lower scores are preferred by the router.
func (s *conductorScorer) ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64 {
	return s.ScorePodByKey(pod, utils.GeneratePodKey(pod.Namespace, pod.Name), reqCnt, maxRequestCount)
}

func (s *conductorScorer) ScorePodByKey(pod *v1.Pod, podKey string, reqCnt, _ float64) float64 {
	matchPct := float64(s.matchedPods[podKey]) // 0..100, 0 when the pod is not in matchedPods
	matchedTokens := float64(s.totalTokens) * matchPct / 100.0
	unmatchedTokens := float64(s.totalTokens) - matchedTokens

	// default value applied if metric lookup fails
	// assume it's 512 tokens' prefill time under config
	avgPrefillTimeMs, ok := s.avgPrefillTimeMs[podKey]
	if !ok {
		avgPrefillTimeMs = s.getAvgPrefillTimeMs(pod.Name, pod.Namespace, s.modelName)
	}
	if avgPrefillTimeMs < 0 {
		klog.V(4).InfoS("failed to get RequestPrefillTimeSeconds for pod", "pod", pod.Name)
		avgPrefillTimeMs = s.estimatePrefill(512)
	}
	queueEst := s.estimateQueue(reqCnt, avgPrefillTimeMs)
	prefixEst := s.estimatePrefix(matchedTokens)
	prefillEst := s.estimatePrefill(unmatchedTokens)
	score := queueEst + prefixEst + prefillEst

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefill_score", "pod_name", pod.Name,
			"policy", PrefillScorePolicyConductor,
			"score", score,
			"running_reqs", reqCnt,
			"total_tokens", s.totalTokens,
			"prefix_match_percent", matchPct,
			"matched_tokens", matchedTokens,
			"unmatched_tokens", unmatchedTokens,
			"queue_estimate", queueEst,
			"prefix_estimate", prefixEst,
			"prefill_estimate", prefillEst)
	}
	return score
}

// tokenLoadPrefillPolicy scores prefill pods by the token-weighted load the
// router has charged to them in a shared TokenLoadTracker:
//
//	score = active_tokens + kv_weight * kv_tokens
//
// Lower is better. Unlike least_request, a pod holding one long prompt scores
// higher than a pod holding two short ones, so long prompts are spread by
// their cost rather than by count. The prefix cache is not consulted.
//
// The policy is stateless apart from the read-only tracker handle; the router
// that owns the tracker charges and releases it around each request. Obtain an
// instance via NewTokenLoadPrefillPolicy.
type tokenLoadPrefillPolicy struct {
	tracker *TokenLoadTracker
}

// NewTokenLoadPrefillPolicy returns a token_load PrefillScorePolicy reading
// from tracker.
func NewTokenLoadPrefillPolicy(tracker *TokenLoadTracker) PrefillScorePolicy {
	return &tokenLoadPrefillPolicy{tracker: tracker}
}

// tokenLoadKVWeightFor returns the KV weight of the request's resolved
// overrides: the AIBRIX_TOKEN_LOAD_KV_WEIGHT default with the profile's value
// applied. The scoring policies and the router's charge both resolve it through
// here, so what the score sees and what the ledger books can never disagree.
func tokenLoadKVWeightFor(routingCtx *types.RoutingContext) float64 {
	return routingCtx.PDOverrides().TokenLoad.KVWeight
}

// Prepare returns a tokenLoadScorer; no tokenization or cache lookup is
// performed. The KV weight is resolved here, so a profile override applies to
// the score and, through the router's charge, to the ledger it reads.
func (p *tokenLoadPrefillPolicy) Prepare(routingCtx *types.RoutingContext, _ []*v1.Pod, _ map[string]struct{}) (PrefillScorer, error) {
	return tokenLoadScorer{tracker: p.tracker, kvWeight: tokenLoadKVWeightFor(routingCtx)}, nil
}

func (p *tokenLoadPrefillPolicy) Name() string { return PrefillScorePolicyTokenLoad }

// UsesTokenLoad reports whether policy scores from a TokenLoadTracker, i.e.
// whether the router must charge the tracker for requests scored by it.
func UsesTokenLoad(policy PrefillScorePolicy) bool {
	if policy == nil {
		return false
	}
	switch policy.Name() {
	case PrefillScorePolicyTokenLoad, PrefillScorePolicyHybridCacheLoad:
		return true
	}
	return false
}

// tokenLoadScorer is the request-scoped scorer produced by tokenLoadPrefillPolicy.
type tokenLoadScorer struct {
	tracker *TokenLoadTracker
	// kvWeight is the request's effective KV weight; see tokenLoadKVWeightFor.
	kvWeight float64
}

// PrefixHashes returns nil because this policy does not use the prefix cache.
func (s tokenLoadScorer) PrefixHashes() []uint64 { return nil }

func (s tokenLoadScorer) ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64 {
	return s.ScorePodByKey(pod, utils.GeneratePodKey(pod.Namespace, pod.Name), reqCnt, maxRequestCount)
}

func (s tokenLoadScorer) ScorePodByKey(pod *v1.Pod, podKey string, reqCnt, _ float64) float64 {
	if s.tracker == nil {
		// No ledger to read; every pod ties and the caller's tie-break applies.
		return 0
	}
	score := s.tracker.GetPriorityWithKVWeight(podKey, s.kvWeight)
	if klog.V(4).Enabled() {
		active, kv := s.tracker.GetLoad(podKey)
		klog.V(4).InfoS("prefill_score", "pod_name", pod.Name,
			"policy", PrefillScorePolicyTokenLoad,
			"score", score, "active_tokens", active, "kv_tokens", kv,
			"running_reqs", reqCnt)
	}
	return score
}

// PrefixMatchScorer is implemented by PrefillScorers that looked the request
// up in the prefix cache during Prepare. The router uses it to charge only
// the uncached part of the prompt to the token-load tracker.
type PrefixMatchScorer interface {
	// PrefixMatchPercent returns how much of the request's prompt (0-100) the
	// pod with the given pod key (namespace/name) already holds in its prefix
	// cache, or -1 when unknown.
	PrefixMatchPercent(podKey string) int
}

// PrefixMatchPercent returns the prefix-match percentage scorer reports for
// podKey, or -1 when scorer does not implement PrefixMatchScorer.
func PrefixMatchPercent(scorer PrefillScorer, podKey string) int {
	if m, ok := scorer.(PrefixMatchScorer); ok {
		return m.PrefixMatchPercent(podKey)
	}
	return -1
}

// HybridCacheLoadConfig tunes the hybrid_cache_load policy.
type HybridCacheLoadConfig struct {
	// Factor is the discount a full prefix match applies to a pod's token
	// load; see hybridCacheLoadPrefillPolicy for the formula.
	Factor float64
	// MinMatchPct is the prefix-match percentage below which a match is
	// treated as no match, so a few shared tokens do not attract a request.
	MinMatchPct float64
}

// DefaultHybridCacheLoadConfig returns the defaults, overridden by the
// AIBRIX_HYBRID_CACHE_LOAD_FACTOR (0 to 1) and AIBRIX_MIN_MATCH_PCT (0 to
// 100) environment variables. An unset, empty or out-of-range value keeps the
// default. A factor of 1 makes a full match score 0, so it always wins; above
// 1 the discount would go negative, which is why the range stops there.
func DefaultHybridCacheLoadConfig() HybridCacheLoadConfig {
	return HybridCacheLoadConfig{
		Factor:      loadEnvFloatInRange("AIBRIX_HYBRID_CACHE_LOAD_FACTOR", DefaultHybridCacheLoadFactor, 0, 1),
		MinMatchPct: loadMinMatchPct(),
	}
}

// loadMinMatchPct reads AIBRIX_MIN_MATCH_PCT (0 to 100), shared by the
// prefix_cache and hybrid_cache_load policies.
func loadMinMatchPct() float64 {
	return loadEnvFloatInRange("AIBRIX_MIN_MATCH_PCT", DefaultMinMatchPct, 0, 100)
}

// loadEnvFloatInRange is utils.LoadEnvFloat for a knob whose valid values are
// the closed range [lo, hi] rather than "positive": 0 is a valid setting of
// the discount factor and of the minimum match, and each has an upper bound.
func loadEnvFloatInRange(key string, defaultValue, lo, hi float64) float64 {
	raw := os.Getenv(key)
	if raw == "" {
		klog.Infof("set %s: %g, using default value", key, defaultValue)
		return defaultValue
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || value < lo || value > hi {
		klog.Warningf("invalid %s: %s (valid range %g to %g), falling back to default: %g", key, raw, lo, hi, defaultValue)
		return defaultValue
	}
	klog.Infof("set %s: %g", key, value)
	return value
}

// ClampMinMatch returns matchPct, or 0 when a positive minPct is set and
// matchPct falls below it.
func ClampMinMatch(matchPct int, minPct float64) int {
	if minPct > 0 && float64(matchPct) < minPct {
		return 0
	}
	return matchPct
}

// hybridCacheLoadPrefillPolicy combines the prefix-cache lookup of prefix_cache
// with the token-weighted load of token_load:
//
//	r        = matchPercent / 100        (0 when below MinMatchPct)
//	discount = 1 − r² × factor
//	score    = load × discount           when load ≥ 1
//	score    = discount                  when load < 1 (idle pod)
//
// where load = active_tokens + kv_weight × kv_tokens from the TokenLoadTracker.
// Lower is better. On idle pods every score is below 1 and the best prefix
// match wins outright; on busy pods the match only discounts the load, so a
// pod holding the prefix but also a queue of long prompts loses to an idle
// neighbour. The square keeps small matches from moving the decision.
//
// Obtain an instance via NewHybridCacheLoadPrefillPolicy.
type hybridCacheLoadPrefillPolicy struct {
	tok                tokenizer.Tokenizer
	prefixCacheIndexer *prefixcacheindexer.PrefixHashTable
	tracker            *TokenLoadTracker
}

// NewHybridCacheLoadPrefillPolicy constructs a hybrid_cache_load
// PrefillScorePolicy over the given tokenizer, shared prefix-hash table and
// token-load tracker. The discount factor and the minimum match percentage are
// not properties of the policy: they are the request's resolved overrides, so a
// model config profile can retune them without rebuilding the policy.
func NewHybridCacheLoadPrefillPolicy(tok tokenizer.Tokenizer, prefixCacheIndexer *prefixcacheindexer.PrefixHashTable, tracker *TokenLoadTracker) PrefillScorePolicy {
	return &hybridCacheLoadPrefillPolicy{
		tok:                tok,
		prefixCacheIndexer: prefixCacheIndexer,
		tracker:            tracker,
	}
}

// SeedPrefixMatch tokenizes with p.tok and queries p.prefixCacheIndexer so the
// PD candidate stage and Prepare share one tokenization and index lookup.
func (p *hybridCacheLoadPrefillPolicy) SeedPrefixMatch(routingCtx *types.RoutingContext, readyPodsMap map[string]struct{}) (map[string]int, []uint64, bool) {
	return seedPDPrefixMatch(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap)
}

// Prepare tokenizes routingCtx.PrefixText() and looks it up in the prefix cache
// (reusing a matching SeededPrefixMatch when available), exactly as prefix_cache
// does; the load side is read at ScorePod time.
func (p *hybridCacheLoadPrefillPolicy) Prepare(routingCtx *types.RoutingContext, _ []*v1.Pod, readyPodsMap map[string]struct{}) (PrefillScorer, error) {
	matchedPods, hashes, _, err := matchPDPrefix(routingCtx, p.tok, p.prefixCacheIndexer, readyPodsMap, false)
	if err != nil {
		return nil, err
	}
	overrides := routingCtx.PDOverrides()
	return &hybridCacheLoadScorer{
		tracker: p.tracker,
		cfg: HybridCacheLoadConfig{
			Factor:      overrides.HybridCacheLoadFactor,
			MinMatchPct: overrides.MinMatchPct,
		},
		kvWeight:    tokenLoadKVWeightFor(routingCtx),
		matchedPods: matchedPods,
		hashes:      hashes,
	}, nil
}

func (p *hybridCacheLoadPrefillPolicy) Name() string { return PrefillScorePolicyHybridCacheLoad }

// hybridCacheLoadScorer is the request-scoped scorer produced by
// hybridCacheLoadPrefillPolicy.
type hybridCacheLoadScorer struct {
	tracker *TokenLoadTracker
	// cfg and kvWeight are the request's effective values, resolved in Prepare:
	// a model config profile may set the discount factor, the minimum match
	// and the KV weight per request.
	cfg         HybridCacheLoadConfig
	kvWeight    float64
	matchedPods map[string]int
	hashes      []uint64
}

func (s *hybridCacheLoadScorer) PrefixHashes() []uint64 { return s.hashes }

// PrefixMatchPercent implements PrefixMatchScorer with the clamped match, so
// the router's charge and the score agree on what counts as cached.
func (s *hybridCacheLoadScorer) PrefixMatchPercent(podKey string) int {
	return ClampMinMatch(s.matchedPods[podKey], s.cfg.MinMatchPct)
}

func (s *hybridCacheLoadScorer) ScorePod(pod *v1.Pod, reqCnt, maxRequestCount float64) float64 {
	return s.ScorePodByKey(pod, utils.GeneratePodKey(pod.Namespace, pod.Name), reqCnt, maxRequestCount)
}

func (s *hybridCacheLoadScorer) ScorePodByKey(pod *v1.Pod, podKey string, reqCnt, _ float64) float64 {
	matchPct := s.PrefixMatchPercent(podKey)
	r := float64(matchPct) / 100
	discount := 1 - r*r*s.cfg.Factor
	load := 0.0
	if s.tracker != nil {
		load = s.tracker.GetPriorityWithKVWeight(podKey, s.kvWeight)
	}
	score := discount
	if load >= 1 {
		score = load * discount
	}
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefill_score", "pod_name", pod.Name,
			"policy", PrefillScorePolicyHybridCacheLoad,
			"score", score, "token_load", load, "discount", discount,
			"prefix_match_percent", matchPct, "raw_match_percent", s.matchedPods[podKey],
			"running_reqs", reqCnt)
	}
	return score
}
