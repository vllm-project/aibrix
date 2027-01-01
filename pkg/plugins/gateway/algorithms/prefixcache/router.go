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

package prefixcache

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

const (
	defaultStandardDeviationFactor = 1
	defaultLoadCapFactor           = 1.5 // c in the c×(mean+1) matched-pod cap

	// tokenizerTypeTiktoken is the tiktoken tokenizer type
	tokenizerTypeTiktoken = "tiktoken"

	selectionPrefixMatch          = "prefix_match"
	selectionLeastRequestFallback = "least_request_fallback"
)

const RouterPrefixCache types.RoutingAlgorithm = "prefix-cache"

var (
	tokenizerType               = utils.LoadEnv(constants.EnvPrefixCacheTokenizerType, "character")
	standardDeviationFactor int = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR", defaultStandardDeviationFactor)
	// c in the bounded-load cap: a matched pod with more than c×(mean+1) running
	// requests is skipped. Unlike the stddev check it can fire at any pool size.
	loadCapFactor float64 = utils.LoadEnvFloat("AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR", defaultLoadCapFactor)
)

// PrefixCacheMetrics holds all prefix cache metrics
type PrefixCacheMetrics struct {
	prefixCacheRoutingDecisions     *prometheus.CounterVec
	prefixCacheIndexerStatus        *prometheus.GaugeVec
	prefixCacheRoutingLatency       *prometheus.HistogramVec
	prefixCacheRoutingSelection     *prometheus.CounterVec
	prefixCacheRoutingErrors        *prometheus.CounterVec
	prefixCacheMatchOperations      *prometheus.CounterVec
	prefixCacheRoutingTextFallbacks *prometheus.CounterVec
	prefixCacheTokenizeSkips        *prometheus.CounterVec
}

// Global metrics instance
var (
	prefixCacheMetrics     *PrefixCacheMetrics
	prefixCacheMetricsOnce sync.Once
	prefixCacheMetricsMu   sync.RWMutex
)

// createPrefixCacheMetrics creates all prefix cache metrics (but doesn't register them)
func createPrefixCacheMetrics() *PrefixCacheMetrics {
	return &PrefixCacheMetrics{
		prefixCacheRoutingDecisions: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_routing_decisions_total",
				Help:      "Total number of routing decisions by match percentage",
			},
			[]string{"model", "match_percent_bucket", "using_kv_sync"},
		),
		prefixCacheIndexerStatus: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_indexer_status",
				Help:      "Status of prefix cache indexer (1=available, 0=unavailable)",
			},
			[]string{"model", "indexer_type"},
		),
		prefixCacheRoutingLatency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_routing_latency_seconds",
				Help:      "Latency of prefix cache routing decisions",
				Buckets:   prometheus.ExponentialBuckets(0.00001, 2, 15), // 10us to ~160ms
			},
			[]string{"model", "using_kv_sync"},
		),
		prefixCacheRoutingSelection: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_routing_selection_total",
				Help:      "Total number of prefix cache routing pod selections by method",
			},
			[]string{"model", "selection", "using_kv_sync"},
		),
		prefixCacheRoutingErrors: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_routing_errors_total",
				Help:      "Total number of prefix cache routing failures by reason",
			},
			[]string{"model", "reason", "using_kv_sync"},
		),
		prefixCacheMatchOperations: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_match_operations_total",
				Help:      "Prefix matching operations by seeded reuse or index lookup outcome",
			},
			[]string{"model", "result"},
		),
		prefixCacheRoutingTextFallbacks: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_routing_text_fallback_total",
				Help:      "Requests with a body that gave no prompt text, so prefix matching had nothing to hash",
			},
			[]string{"model", "reason"},
		),
		prefixCacheTokenizeSkips: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Subsystem: constants.AibrixSubsystemName,
				Name:      "prefix_cache_tokenize_skipped_total",
				Help:      "Requests routed without prefix matching because tokenization was unavailable or failed, by reason",
			},
			[]string{"model", "reason"},
		),
	}
}

// registerPrefixCacheMetrics registers all metrics with Prometheus
func (m *PrefixCacheMetrics) register() error {
	collectors := []prometheus.Collector{
		m.prefixCacheRoutingDecisions,
		m.prefixCacheIndexerStatus,
		m.prefixCacheRoutingLatency,
		m.prefixCacheRoutingSelection,
		m.prefixCacheRoutingErrors,
		m.prefixCacheMatchOperations,
		m.prefixCacheRoutingTextFallbacks,
		m.prefixCacheTokenizeSkips,
	}

	for _, collector := range collectors {
		if err := prometheus.Register(collector); err != nil {
			// If already registered, it's ok (might happen in tests)
			if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
				return fmt.Errorf("failed to register metric: %w", err)
			}
		}
	}

	return nil
}

// initializePrefixCacheMetrics initializes and registers prefix cache metrics
func initializePrefixCacheMetrics() error {
	var err error
	prefixCacheMetricsOnce.Do(func() {
		prefixCacheMetricsMu.Lock()
		defer prefixCacheMetricsMu.Unlock()

		metrics := createPrefixCacheMetrics()
		if registerErr := metrics.register(); registerErr != nil {
			err = registerErr
			klog.Errorf("Failed to register prefix cache metrics: %v", registerErr)
			return
		}
		prefixCacheMetrics = metrics
		klog.Info("Prefix cache metrics registered successfully")
	})
	return err
}

// getPrefixCacheMetrics returns the global metrics instance if available
func getPrefixCacheMetrics() *PrefixCacheMetrics {
	prefixCacheMetricsMu.RLock()
	defer prefixCacheMetricsMu.RUnlock()
	return prefixCacheMetrics
}

func init() {
	// This prefix-cache-specific gate (and its tuning knob) was replaced by the centralized
	// load-imbalance gate the gateway now applies ahead of every non-exclusive strategy (see
	// ApplyLoadImbalanceGate in load_balance.go). Warn rather than silently ignoring the old
	// var, since an operator who tuned it would otherwise have no signal their setting stopped
	// taking effect.
	if _, ok := os.LookupEnv("AIBRIX_PREFIX_CACHE_POD_RUNNING_REQUEST_IMBALANCE_ABS_COUNT"); ok {
		klog.Warning("AIBRIX_PREFIX_CACHE_POD_RUNNING_REQUEST_IMBALANCE_ABS_COUNT is no longer used: " +
			"the load-imbalance gate is now centralized in the gateway and configured via " +
			"AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP / AIBRIX_LOAD_BALANCE_IMBALANCE_FACTOR instead.")
	}
}

type prefixCacheRouter struct {
	cache              cache.Cache
	tokenizer          tokenizer.Tokenizer
	prefixCacheIndexer *prefixcacheindexer.PrefixHashTable

	// Add TokenizerPool field
	tokenizerPool TokenizerPoolInterface // nil when not using remote tokenizer

	// KV sync router - only created when needed
	kvSyncRouter *kvSyncPrefixCacheRouter
}

// TokenizerPoolInterface defines the interface for tokenizer pools
type TokenizerPoolInterface interface {
	GetTokenizer(model string, pods []*v1.Pod) tokenizer.Tokenizer
	Close() error
}

// panicTokenizer is a sentinel implementation that panics if used directly.
// It serves as a safety guard to ensure all tokenization goes through the
// model-aware helper method when TokenizerPool is enabled.
type panicTokenizer struct{}

func (p *panicTokenizer) TokenizeInputText(text string) ([]byte, error) {
	panic("tokenizer.TokenizeInputText was called directly. " +
		"Use the model-aware getTokenizerForRequest(ctx) helper method instead.")
}

// NewTokenizer returns the local tokenizer selected by AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE.
func NewTokenizer() tokenizer.Tokenizer {
	if tokenizerType == tokenizerTypeTiktoken {
		return tokenizer.NewTiktokenTokenizer()
	}
	return tokenizer.NewCharacterTokenizer()
}

// loadTokenizerPoolConfigFromEnv builds the remote tokenizer pool configuration
// from the environment.
//
// The duration defaults are time.Duration values on purpose: utils.LoadEnvDuration
// parses the environment value with time.ParseDuration and already returns a
// time.Duration, so scaling its result by time.Second again would multiply any
// user-supplied value by 1e9. Only KV Event Sync constants are defined in
// pkg/constants, the rest are read by name here.
func loadTokenizerPoolConfigFromEnv() TokenizerPoolConfig {
	return TokenizerPoolConfig{
		EnableVLLMRemote:     true, // We're using it, so enable it
		EndpointTemplate:     utils.LoadEnv("AIBRIX_VLLM_TOKENIZER_ENDPOINT_TEMPLATE", "http://%s:8000"),
		HealthCheckPeriod:    utils.LoadEnvDuration("AIBRIX_TOKENIZER_HEALTH_CHECK_PERIOD", 30*time.Second),
		TokenizerTTL:         utils.LoadEnvDuration("AIBRIX_TOKENIZER_TTL", 300*time.Second),
		MaxTokenizersPerPool: utils.LoadEnvInt("AIBRIX_MAX_TOKENIZERS_PER_POOL", 100),
		DefaultTokenizer:     nil, // Set by the caller
		Timeout:              utils.LoadEnvDuration("AIBRIX_TOKENIZER_REQUEST_TIMEOUT", 5*time.Second),
		ModelServiceMap:      make(map[string]string),
		// Fixed remote tokenizer endpoint shared by all models, e.g. a Service
		// that load-balances tokenize calls across replicas. It is optional, so
		// read it with os.Getenv: LoadEnv would log a warning when unset.
		FixedEndpoint: strings.TrimSpace(os.Getenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint)),
		// Optional too: the tokenize API of the configured endpoints.
		ConfiguredEndpointEngine: configuredEndpointEngine(os.Getenv(constants.EnvPrefixCacheRemoteTokenizerEngine)),
	}
}

func NewPrefixCacheRouter() (types.Router, error) {
	c, err := cache.Get()
	if err != nil {
		return nil, err
	}
	return NewPrefixCacheRouterWithOptions(c, prefixcacheindexer.GetSharedPrefixHashTable())
}

// NewPrefixCacheRouterWithCache constructs the prefix-cache router with an
// explicit cache while preserving tokenizer and indexer behavior.
func NewPrefixCacheRouterWithCache(c cache.Cache) (types.Router, error) {
	return NewPrefixCacheRouterWithOptions(c, nil)
}

// NewPrefixCacheRouterWithOptions constructs a prefix-cache router with an
// explicit cache and optional per-instance prefix table. A nil indexer creates
// a new private table; the production constructor passes the shared table
// explicitly.
func NewPrefixCacheRouterWithOptions(c cache.Cache, indexer *prefixcacheindexer.PrefixHashTable) (types.Router, error) {
	// Initialize prefix cache metrics if enabled
	if err := initializePrefixCacheMetrics(); err != nil {
		klog.Errorf("Failed to initialize prefix cache metrics: %v", err)
		// Continue without metrics rather than failing
	}

	var tokenizerObj tokenizer.Tokenizer
	var tokenizerPool *TokenizerPool

	// Note: tokenizerType is a package variable defined in this file
	// tokenizerType = utils.LoadEnv(constants.EnvPrefixCacheTokenizerType, "character")

	// Check configuration dependencies
	// Only KV Event Sync constants are defined in pkg/constants
	var useRemoteTokenizer = utils.LoadEnvBool(constants.EnvPrefixCacheUseRemoteTokenizer, false)
	// Using constant from pkg/constants/kv_event_sync.go
	var kvSyncEnabled = utils.LoadEnvBool(constants.EnvPrefixCacheKVEventSyncEnabled, false)

	// Log configuration state
	klog.InfoS("prefix cache router configuration",
		"remote_tokenizer_requested", useRemoteTokenizer,
		"kv_sync_requested", kvSyncEnabled)

	// Preserve existing dependency logic: KV sync requires remote tokenizer
	if kvSyncEnabled && !useRemoteTokenizer {
		klog.Warning("KV event sync requires remote tokenizer. " +
			"Remote tokenizer will be automatically enabled.")
		useRemoteTokenizer = true
	}

	// Configure TokenizerPool if remote tokenizer is needed
	if useRemoteTokenizer {
		// Load pool configuration from environment
		poolConfig := loadTokenizerPoolConfigFromEnv()

		// Create default tokenizer based on configured type
		var defaultTokenizer = NewTokenizer()
		poolConfig.DefaultTokenizer = defaultTokenizer

		// Create the pool
		pool := NewTokenizerPool(poolConfig, c)
		tokenizerPool = pool

		// Use panic tokenizer to catch any direct usage
		// All tokenization should go through pool in route methods
		tokenizerObj = &panicTokenizer{}

		klog.Info("TokenizerPool initialized with remote tokenizer support")
	} else {
		// Fallback to local tokenizer (existing behavior when disabled)
		tokenizerObj = NewTokenizer()
	}

	// Log final configuration
	klog.InfoS("prefix_cache_configurations",
		"tokenizer_type", tokenizerType,
		"remote_tokenizer_enabled", tokenizerPool != nil,
		"kv_sync_enabled", kvSyncEnabled,
		"matched_pods_running_requests_standard_deviation_factor", standardDeviationFactor)

	// Create main router with local indexer
	if indexer == nil {
		indexer = prefixcacheindexer.NewPrefixHashTable()
	}
	router := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: indexer,
		// Only assign tokenizerPool if it's not nil to avoid interface nil issues
	}

	// Only set tokenizerPool if it was actually created
	if tokenizerPool != nil {
		router.tokenizerPool = tokenizerPool
	}

	// Only create KV sync router if enabled
	if kvSyncEnabled && useRemoteTokenizer && tokenizerPool != nil {
		kvSyncRouter := &kvSyncPrefixCacheRouter{
			cache:         c,
			tokenizerPool: tokenizerPool,
			syncIndexer:   syncindexer.GetSharedSyncPrefixHashTable(),
		}

		router.kvSyncRouter = kvSyncRouter

		if metrics := getPrefixCacheMetrics(); metrics != nil {
			metrics.prefixCacheIndexerStatus.WithLabelValues("_init_", "sync").Set(1)
			metrics.prefixCacheIndexerStatus.WithLabelValues("_init_", "local").Set(0)
		}
	} else if metrics := getPrefixCacheMetrics(); metrics != nil {
		metrics.prefixCacheIndexerStatus.WithLabelValues("_init_", "local").Set(1)
		metrics.prefixCacheIndexerStatus.WithLabelValues("_init_", "sync").Set(0)
	}

	return router, nil
}

// getTokenizerForRequest returns the appropriate tokenizer for the current request.
// This method encapsulates the conditional logic for choosing between the pool
// and the local tokenizer, ensuring model-aware tokenization when available.
func (p *prefixCacheRouter) getTokenizerForRequest(ctx *types.RoutingContext, readyPodList types.PodList) tokenizer.Tokenizer {
	// If pool exists, use model-specific tokenizer
	if p.tokenizerPool != nil {
		return p.tokenizerPool.GetTokenizer(ctx.Model, readyPodList.All())
	}

	// When pool is nil, return p.tokenizer
	// This is safe because:
	// 1. If useRemoteTokenizer=true, p.tokenizer is panicTokenizer, but p.tokenizerPool!=nil, so we won't reach here
	// 2. If useRemoteTokenizer=false, p.tokenizer is local tokenizer, which is what we want
	return p.tokenizer
}

// tokenizeInputText tokenizes the request's prefix-match key (ctx.PrefixText()). It preserves
// local and legacy tokenizers while allowing remote tokenization to follow the request lifetime.
func tokenizeInputText(ctx *types.RoutingContext, tok tokenizer.Tokenizer) ([]byte, error) {
	return tokenizeText(ctx, tok, ctx.PrefixText())
}

// tokenizeText is tokenizeInputText for a text the caller chose.
func tokenizeText(ctx *types.RoutingContext, tok tokenizer.Tokenizer, text string) ([]byte, error) {
	if ctx.Context != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if contextual, ok := tok.(tokenizer.ContextTokenizer); ok {
			return contextual.TokenizeInputTextWithContext(ctx.Context, text)
		}
	}
	return tok.TokenizeInputText(text)
}

// routingFallbackEmptyText labels a request whose body gave no prompt text, so prefix matching
// had nothing to hash. It shows a request shape the prompt-text rules miss.
const routingFallbackEmptyText = "empty_routing_text"

// recordEmptyPromptText counts a JSON body that kept no prompt field. A multipart upload
// (audio, image edits, videos) is not JSON and has no prompt text on purpose, so it is not
// counted: the metric is for a request shape the prompt-text rules miss.
func recordEmptyPromptText(ctx *types.RoutingContext) {
	if ctx.PrefixText() != "" || len(ctx.ReqBody) == 0 || !jsonBody(ctx.ReqBody) {
		return
	}
	if metrics := getPrefixCacheMetrics(); metrics != nil {
		metrics.prefixCacheRoutingTextFallbacks.WithLabelValues(ctx.Model, routingFallbackEmptyText).Inc()
	}
}

// jsonBody reports whether body is a JSON value. Multipart form bodies open with the boundary
// delimiter, not with '{' or '['.
func jsonBody(body []byte) bool {
	for _, c := range body {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

// cachedPrefixTokens tokenizes a request at most once. A blended route calls
// ScoreAll and then PostRouteUpdate, and a remote tokenizer would otherwise be
// asked for the same prompt twice.
func cachedPrefixTokens(ctx *types.RoutingContext, tokenize func() ([]byte, error)) ([]byte, error) {
	if tokens := ctx.PrefixTokens(); tokens != nil {
		return tokens, nil
	}
	tokens, err := tokenize()
	if err != nil {
		return nil, err
	}
	if tokens == nil {
		tokens = []byte{} // so an empty result is cached too
	}
	ctx.SetPrefixTokens(tokens)
	return tokens, nil
}

func (p *prefixCacheRouter) tokenize(ctx *types.RoutingContext, readyPodList types.PodList) ([]byte, error) {
	if media := ctx.PrefixMedia(); len(media) > 0 && ctx.PrefixTokens() == nil {
		if p.tokenizerPool == nil {
			return p.tokenizeMediaWeighted(ctx, media)
		}
		// A remote tokenizer would be called once per text segment, so media weighting needs a
		// local one. The key builder records no media when this router tokenizes remotely
		// (util.mediaWeightsFromEnv); this guards a builder configured otherwise. The request is
		// matched as plain text.
		remoteTokenizerMediaOnce.Do(func() {
			klog.InfoS("prefix-cache media weighting needs a local tokenizer; requests with media are matched as plain text while the remote tokenizer is on")
		})
	}
	return cachedPrefixTokens(ctx, func() ([]byte, error) {
		recordEmptyPromptText(ctx)
		return tokenizeInputText(ctx, p.getTokenizerForRequest(ctx, readyPodList))
	})
}

// remoteTokenizerMediaOnce logs once that media weighting is off with the remote tokenizer.
var remoteTokenizerMediaOnce sync.Once

// tokenizeMediaWeighted tokenizes the request with its media parts as units and stores the
// tokens with their score, so every later step of the decision matches them the same way.
func (p *prefixCacheRouter) tokenizeMediaWeighted(ctx *types.RoutingContext, media []types.MediaRef) ([]byte, error) {
	tokens, score, err := mediaWeightedTokens(ctx, p.tokenizer, ctx.PrefixText(), media)
	if err != nil {
		return nil, err
	}

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefix_cache_media_weighted",
			"request_id", ctx.RequestID,
			"media_parts", len(media),
			"blocks", score.blocks,
			"text_blocks", score.textBlocks(),
			"block_size", prefixcacheindexer.BlockSize(),
			"parts", describeMediaParts(media, score))
	}
	ctx.SetPrefixTokensScored(tokens, score.scorer)
	ctx.SetPrefixScoreDetail(score) // for logMediaMatch
	return tokens, nil
}

// weighsMedia reports whether the request's prefix tokens weigh its media parts, the choice
// tokenize makes: the request has weighted media and the tokenizer is local.
func (p *prefixCacheRouter) weighsMedia(ctx *types.RoutingContext) bool {
	return len(ctx.PrefixMedia()) > 0 && p.tokenizerPool == nil
}

// weightedMediaParts returns how many media parts the request's prefix tokens weigh.
func (p *prefixCacheRouter) weightedMediaParts(ctx *types.RoutingContext) int {
	if !p.weighsMedia(ctx) {
		return 0
	}
	return len(ctx.PrefixMedia())
}

func (p prefixCacheRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	if p.kvSyncRouter != nil {
		return p.kvSyncRouter.Route(ctx, readyPodList)
	}
	// Original implementation unchanged
	return p.routeOriginal(ctx, readyPodList)
}

// routeOriginal preserves the exact original implementation for backward compatibility
func (p prefixCacheRouter) routeOriginal(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	startTime := time.Now()
	defer func() {
		if metrics := getPrefixCacheMetrics(); metrics != nil {
			metrics.prefixCacheRoutingLatency.WithLabelValues(ctx.Model, "false").Observe(time.Since(startTime).Seconds())
		}
	}()

	var prefixHashes []uint64
	var matchedPods map[string]int
	var targetPod *v1.Pod
	var selection string

	tokens, err := p.tokenize(ctx, readyPodList)
	if err != nil {
		recordRoutingError(ctx.Model, "tokenize_failed", false)
		return "", err
	}

	readyPods := readyPodList.All()

	// Compute request counts once; reused by pod selection and log calls.
	podRequestCount := routeutil.RequestCounts(ctx, p.cache, readyPods)

	matchedPods, prefixHashes = p.matchPrefixList(ctx, readyPodList, tokens, false)

	if len(matchedPods) > 0 {
		// The request's resolved overrides carry the profile's value on top of
		// the process default (see ResolveRoutingOverrides).
		sigma := ctx.RoutingOverrides().PrefixCache.StandardDeviationFactor
		targetPod = getTargetPodFromMatchedPodsFromCounts(podRequestCount, readyPods, matchedPods, sigma)
		if targetPod != nil {
			selection = selectionPrefixMatch
		}
	}

	// no pod with prefix match, as a fallback select pod with least request count
	if len(matchedPods) == 0 || targetPod == nil {
		fallbackPod := routeutil.SelectTargetPodWithLeastRequestCountFromCounts(podRequestCount, readyPods)
		if fallbackPod != nil {
			targetPod = fallbackPod
			if len(matchedPods) > 0 {
				selection = "prefix_match_skipped"
			} else {
				selection = selectionLeastRequestFallback
			}
		}
	}
	if targetPod == nil {
		klog.V(4).InfoS("prefix_cache_no_pods_available", "request_id", ctx.RequestID)
		recordRoutingError(ctx.Model, "no_target_pod", false)
		return "", errors.New("no target pod found")
	}
	// Index the prompt only on a pod that admitted the request.
	if err := ctx.AdmitTarget(targetPod); err != nil {
		return "", err
	}

	targetPodKey := utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)

	matchPercent := 0
	if percent, exists := matchedPods[targetPodKey]; exists {
		matchPercent = percent
	}

	if klog.V(4).Enabled() {
		p.logMediaMatch(ctx, readyPodList, tokens, targetPod)
		klog.V(4).InfoS("prefix_cache_route",
			"request_id", ctx.RequestID,
			"target_pod", targetPod.Name,
			"selection", selection,
			"cache_hit", selection == selectionPrefixMatch,
			"prefix_overlap_pct", matchPercent,
			"media_weighted", p.weighsMedia(ctx),
			"media_parts", p.weightedMediaParts(ctx),
			"request_count", podRequestCount[targetPodKey])
	}
	// logMediaMatch above must see the index before this request's own tokens are added to it.
	if len(prefixHashes) > 0 {
		p.prefixCacheIndexer.AddPrefix(prefixHashes, ctx.Model, targetPodKey)
	}
	recordRoutingDecision(ctx.Model, matchPercent, false)
	if selection != "" {
		recordRoutingSelection(ctx.Model, selection, false)
	}

	ctx.SetTargetPod(targetPod)
	return ctx.TargetAddress(), nil
}

func (p prefixCacheRouter) PostRouteUpdate(ctx *types.RoutingContext, readyPodList types.PodList, targetPod *v1.Pod) error {
	if p.kvSyncRouter != nil {
		return p.kvSyncRouter.PostRouteUpdate(ctx, readyPodList, targetPod)
	}

	tokens, err := p.tokenize(ctx, readyPodList)
	if err != nil {
		return err
	}

	targetPodKey := utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)
	matchedPods, prefixHashes := p.matchPrefix(ctx, []*v1.Pod{targetPod}, tokens, false)

	// Log the media match even when the target holds none of the prefix: top_holders then shows
	// which pods did, as it does from Route.
	p.logMediaMatch(ctx, readyPodList, tokens, targetPod)
	matchPercent := matchedPods[targetPodKey]
	if matchPercent > 0 && klog.V(4).Enabled() {
		klog.V(4).InfoS("prefix_cache_route",
			"request_id", ctx.RequestID,
			"target_pod", targetPod.Name,
			"prefix_overlap_pct", matchPercent,
			"media_weighted", p.weighsMedia(ctx),
			"media_parts", p.weightedMediaParts(ctx))
	}

	if len(prefixHashes) > 0 {
		p.prefixCacheIndexer.AddPrefix(prefixHashes, ctx.Model, targetPodKey)
	}

	return nil
}

// ScoreAll traverses the Radix Tree to calculate the prefix match ratio (matched tokens / total tokens) for all ready pods.
// Unlike simple metric fetching, this dynamically calculates the score based on the specific request's input tokens.
func (p prefixCacheRouter) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	return p.scoreAll(ctx, readyPodList, false)
}

func (p prefixCacheRouter) scoreAll(ctx *types.RoutingContext, readyPodList types.PodList, remember bool) ([]float64, []bool, error) {
	if p.kvSyncRouter != nil {
		return p.kvSyncRouter.scoreAll(ctx, readyPodList, remember)
	}
	pods := readyPodList.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))

	tokens, err := p.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, nil, err
	}

	matchedPods, _ := p.matchPrefixList(ctx, readyPodList, tokens, remember)

	if len(matchedPods) > 0 {
		for i, pod := range pods {
			matchPercent := matchedPods[utils.GeneratePodKey(pod.Namespace, pod.Name)]
			scores[i] = float64(matchPercent)
			scored[i] = true
		}
	} else {
		for i := range scored {
			scored[i] = true
		}
	}

	return scores, scored, nil
}

// CandidateScores implements types.CandidateScorer. Prefix matching reads only the in-memory
// prefix index, so these are the scores ScoreAll returns. The tokens and raw matches are kept on
// ctx for the rest of the decision (see types.SeededPrefixMatch), so scoring the candidates that
// survive the stage reuses this lookup instead of matching again.
func (p prefixCacheRouter) CandidateScores(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	return p.scoreAll(ctx, readyPodList, true)
}

func (p prefixCacheRouter) matchForCandidates(ctx *types.RoutingContext, readyPodList types.PodList) (map[string]int, error) {
	if p.kvSyncRouter != nil {
		return p.kvSyncRouter.matchForCandidates(ctx, readyPodList)
	}
	tokens, err := p.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, err
	}
	matchedPods, _ := p.matchPrefixList(ctx, readyPodList, tokens, true)
	return matchedPods, nil
}

// matchedCandidate pairs a prefix-holding pod with its match percentage for ranking.
type matchedCandidate struct {
	pod   *v1.Pod
	score int
}

// FindCandidates implements types.CandidateFinder: up to max ready pods that hold a cached
// prefix of this request, longest match first. Holders of the same match length are
// interchangeable here, so they are shuffled and a hot prefix spreads over all its holders. The
// lookup covers every ready pod and is kept on ctx, so CandidateScores and ScoreAll on any of
// them reuse it.
//
// When readyPodList is a *utils.PodArray snapshot, both the ready key set and holder-to-pod
// lookup come from its lazy KeySet/ByKey caches, keeping FindCandidates O(holders log holders)
// rather than scanning or allocating O(N) over the entire fleet.
func (p prefixCacheRouter) FindCandidates(ctx *types.RoutingContext, readyPodList types.PodList, max int) []*v1.Pod {
	if max <= 0 || readyPodList == nil {
		return nil
	}
	matchedPods, err := p.matchForCandidates(ctx, readyPodList)
	if err != nil {
		klog.V(4).ErrorS(err, "prefix-cache candidate lookup skipped", "request_id", ctx.RequestID)
		return nil
	}
	if len(matchedPods) == 0 {
		return nil
	}

	var byKey map[string]*v1.Pod
	if arr, ok := readyPodList.(*utils.PodArray); ok && arr != nil {
		byKey = arr.ByKey()
	} else {
		pods := readyPodList.All()
		byKey = make(map[string]*v1.Pod, len(pods))
		for _, pod := range pods {
			byKey[utils.GeneratePodKey(pod.Namespace, pod.Name)] = pod
		}
	}

	holders := make([]matchedCandidate, 0, len(matchedPods))
	for podKey, matchPercent := range matchedPods {
		if matchPercent <= 0 {
			continue
		}
		if pod := byKey[podKey]; pod != nil {
			holders = append(holders, matchedCandidate{pod: pod, score: matchPercent})
		}
	}
	if len(holders) == 0 {
		return nil
	}
	rand.Shuffle(len(holders), func(a, b int) { holders[a], holders[b] = holders[b], holders[a] })
	sort.SliceStable(holders, func(a, b int) bool { return holders[a].score > holders[b].score })
	if len(holders) > max {
		holders = holders[:max]
	}
	found := make([]*v1.Pod, len(holders))
	for i, h := range holders {
		found[i] = h.pod
	}
	return found
}

// Polarity returns whether higher or lower score is better.
func (p prefixCacheRouter) Polarity() types.Polarity {
	return types.PolarityMost
}

// Cleanup gracefully shuts down the TokenizerPool if it exists
// A value receiver supports the router value returned by the constructors.
func (p prefixCacheRouter) Cleanup() error {
	if p.tokenizerPool != nil {
		klog.Info("Shutting down TokenizerPool...")
		if err := p.tokenizerPool.Close(); err != nil {
			klog.Errorf("Error closing TokenizerPool: %v", err)
			return err
		}
	}
	return nil
}

// getTargetPodFromMatchedPods selects among matchedPods, keyed by pod key (namespace/name).
// stdDevFactor is how many standard deviations above the mean replica request count a candidate
// may sit before it is skipped: the environment default, or the request profile's override.
func getTargetPodFromMatchedPods(cache cache.Cache, readyPods []*v1.Pod, matchedPods map[string]int, stdDevFactor int) *v1.Pod {
	return getTargetPodFromMatchedPodsFromCounts(routeutil.GetRequestCounts(cache, readyPods), readyPods, matchedPods, stdDevFactor)
}

// getTargetPodFromMatchedPodsFromCounts is getTargetPodFromMatchedPods with request counts the
// caller already has, keyed by pod key like matchedPods. A candidate above the bounded-load cap
// (see routeutil.LoadCap) is skipped as well, since the stddev check cannot skip any pod in a
// pool of five or fewer at a factor of 2.
func getTargetPodFromMatchedPodsFromCounts(podRequestCount map[string]int, readyPods []*v1.Pod, matchedPods map[string]int, stdDevFactor int) *v1.Pod {
	var targetPodKey string
	requestCount := make([]float64, 0, len(podRequestCount))

	for _, cnt := range podRequestCount {
		requestCount = append(requestCount, float64(cnt))
	}
	meanRequestCount := routeutil.Mean(requestCount)
	stdDevRequestCount := routeutil.StandardDeviation(requestCount)
	loadCap := routeutil.LoadCap(meanRequestCount, loadCapFactor)

	podKeys := make([]string, 0, len(matchedPods))
	for podKey := range matchedPods {
		podKeys = append(podKeys, podKey)
	}
	rand.Shuffle(len(podKeys), func(i, j int) {
		podKeys[i], podKeys[j] = podKeys[j], podKeys[i]
	})

	// sort pods with decreasing %prefixmatch AND for same %prefixmatch sort by increasing request count
	sort.SliceStable(podKeys, func(i, j int) bool {
		if matchedPods[podKeys[i]] == matchedPods[podKeys[j]] {
			return podRequestCount[podKeys[i]] < podRequestCount[podKeys[j]]
		}
		return matchedPods[podKeys[i]] > matchedPods[podKeys[j]]
	})

	// select targetpod with highest %prefixmatch and request_count within stddev and the load cap
	for _, podKey := range podKeys {
		reqCnt := float64(podRequestCount[podKey])
		if reqCnt <= meanRequestCount+float64(stdDevFactor)*stdDevRequestCount && reqCnt <= loadCap {
			targetPodKey = podKey
			break
		}
	}
	return routeutil.PodsByKey(readyPods)[targetPodKey]
}

// recordRoutingDecision records metrics for routing decisions
func recordRoutingDecision(model string, matchPercent int, usingKVSync bool) {
	metrics := getPrefixCacheMetrics()
	if metrics == nil {
		return
	}

	var bucket string
	switch {
	case matchPercent == 0:
		bucket = "0"
	case matchPercent <= 25:
		bucket = "1-25"
	case matchPercent <= 50:
		bucket = "26-50"
	case matchPercent <= 75:
		bucket = "51-75"
	default:
		bucket = "76-100"
	}

	metrics.prefixCacheRoutingDecisions.WithLabelValues(model, bucket, strconv.FormatBool(usingKVSync)).Inc()
}

func recordRoutingSelection(model, selection string, usingKVSync bool) {
	metrics := getPrefixCacheMetrics()
	if metrics == nil {
		return
	}
	metrics.prefixCacheRoutingSelection.WithLabelValues(model, selection, strconv.FormatBool(usingKVSync)).Inc()
}

func recordRoutingError(model, reason string, usingKVSync bool) {
	metrics := getPrefixCacheMetrics()
	if metrics == nil {
		return
	}
	metrics.prefixCacheRoutingErrors.WithLabelValues(model, reason, strconv.FormatBool(usingKVSync)).Inc()
}

// maxLoggedMediaHolders bounds the pods a prefix_cache_media_match line lists, best match first.
const maxLoggedMediaHolders = 8

// logMediaMatch logs at V(4) how much of a media-weighted request the target pod already held:
// its matched blocks, how many media parts they cover in full, and where the match ended (text
// before a part, the part itself, text after the last part). It also lists the pods that hold the
// longest prefixes, so a request that missed the target can be compared with the pods that did
// not. The index reports a match as a percentage, from which the media parts cannot be told apart
// when each holds under 1% of the score, so this looks every ready pod up again for its depth.
// That repeats the lookup of the match itself, so it runs only when V(4) is on: with weighting on
// by default, every multimodal request would otherwise pay for it. Call it before the request is
// indexed on the target.
func (p *prefixCacheRouter) logMediaMatch(ctx *types.RoutingContext, readyPodList types.PodList, tokens []byte, targetPod *v1.Pod) {
	if !klog.V(4).Enabled() || !p.weighsMedia(ctx) {
		return
	}
	// tokenizeMediaWeighted stored the score with the tokens. Only tokens stored another way
	// lack it, and then the prompt is tokenized again here.
	score, _ := ctx.PrefixScoreDetail().(*mediaScore)
	if score == nil {
		var err error
		if _, score, err = mediaWeightedTokens(ctx, p.tokenizer, ctx.PrefixText(), ctx.PrefixMedia()); err != nil {
			return
		}
	}
	targetKey := utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)
	ready := keySetFromPodList(readyPodList)
	if _, ok := ready[targetKey]; !ok {
		// The list has no cached key set, or the target is not in it. The cached set is shared
		// and must not change, so look up a copy that holds the target.
		pods := readyPodList.All()
		ready = make(map[string]struct{}, len(pods)+1)
		for _, pod := range pods {
			ready[utils.GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
		}
		ready[targetKey] = struct{}{}
	}
	depths, _ := p.prefixCacheIndexer.MatchPrefixScored(tokens, ctx.Model, routeutil.RequestCacheSalt(ctx), ready, func(depth int) int { return depth })

	type holder struct {
		key   string
		depth int
	}
	holders := make([]holder, 0, len(depths))
	for key, depth := range depths {
		if depth > 0 {
			holders = append(holders, holder{key: key, depth: depth})
		}
	}
	sort.Slice(holders, func(i, j int) bool {
		if holders[i].depth != holders[j].depth {
			return holders[i].depth > holders[j].depth
		}
		return holders[i].key < holders[j].key
	})
	shown := min(len(holders), maxLoggedMediaHolders)
	top := make([]string, 0, shown)
	for _, h := range holders[:shown] {
		top = append(top, fmt.Sprintf("%s pct=%d blocks=%d/%d media=%d/%d ended=%s",
			h.key, score.percent(h.depth), h.depth, score.blocks,
			score.mediaMatched(h.depth), len(score.media), score.matchEnded(h.depth)))
	}

	depth := depths[targetKey]
	klog.V(4).InfoS("prefix_cache_media_match",
		"request_id", ctx.RequestID,
		"target_pod", targetPod.Name,
		"prefix_overlap_pct", score.percent(depth),
		"media_parts", len(score.media),
		"matched_media_parts", score.mediaMatched(depth),
		"matched_blocks", depth,
		"blocks", score.blocks,
		"match_ended", score.matchEnded(depth),
		"pods_holding_prefix", len(holders),
		"top_holders", top,
		"indexed_blocks", p.prefixCacheIndexer.Len())

}
