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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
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

// kvSyncPrefixCacheRouter handles routing when KV sync is enabled
type kvSyncPrefixCacheRouter struct {
	cache         cache.Cache
	tokenizerPool TokenizerPoolInterface
	syncIndexer   *syncindexer.SyncPrefixHashTable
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

func (k *kvSyncPrefixCacheRouter) getTokenizerForRequest(ctx *types.RoutingContext, readyPodList types.PodList) tokenizer.Tokenizer {
	if k.tokenizerPool != nil {
		return k.tokenizerPool.GetTokenizer(ctx.Model, readyPodList.All())
	}
	// This shouldn't happen as kvSyncRouter requires TokenizerPool
	return nil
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

// Reasons a request is routed without prefix matching, the label of
// aibrix_prefix_cache_tokenize_skipped_total.
const (
	// skipReasonTokenizerUnsupported: the pool returned a tokenizer that cannot apply the chat
	// template, such as its local default when the remote endpoint is missing, unhealthy or full.
	skipReasonTokenizerUnsupported = "tokenizer_unsupported"
	// skipReasonInvalidRequest: the body did not parse as a chat request, had no messages, or
	// could not be turned into tokenizer input.
	skipReasonInvalidRequest = "invalid_request"
	// skipReasonTokenizeError: the tokenizer returned an error, from the chat template for a chat
	// request or from the plain prompt text for any other.
	skipReasonTokenizeError = "tokenize_error"
)

// recordTokenizeSkipped counts a request that is routed without prefix matching. A
// request whose client has gone is not counted: tokenize returns its error instead of routing.
func recordTokenizeSkipped(ctx *types.RoutingContext, reason string) {
	if ctx.Context != nil && ctx.Err() != nil {
		return
	}
	if metrics := getPrefixCacheMetrics(); metrics != nil {
		metrics.prefixCacheTokenizeSkips.WithLabelValues(ctx.Model, reason).Inc()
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
	return cachedPrefixTokens(ctx, func() ([]byte, error) {
		recordEmptyPromptText(ctx)
		return tokenizeInputText(ctx, p.getTokenizerForRequest(ctx, readyPodList))
	})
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
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefix_hashes", "request_id", ctx.RequestID, "prefix_hashes", prefixHashes, "cached_blocks", p.prefixCacheIndexer.Len())
	}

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
	if len(prefixHashes) > 0 {
		p.prefixCacheIndexer.AddPrefix(prefixHashes, ctx.Model, targetPodKey)
	}

	matchPercent := 0
	if percent, exists := matchedPods[targetPodKey]; exists {
		matchPercent = percent
	}

	klog.InfoS("prefix_cache_route",
		"request_id", ctx.RequestID,
		"target_pod", targetPod.Name,
		"selection", selection,
		"cache_hit", selection == selectionPrefixMatch,
		"prefix_overlap_pct", matchPercent,
		"request_count", podRequestCount[targetPodKey])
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

	matchPercent := matchedPods[targetPodKey]
	if matchPercent > 0 {
		klog.InfoS("prefix_cache_route",
			"request_id", ctx.RequestID,
			"target_pod", targetPod.Name,
			"prefix_overlap_pct", matchPercent)
	}

	if len(prefixHashes) > 0 {
		p.prefixCacheIndexer.AddPrefix(prefixHashes, ctx.Model, targetPodKey)
	}

	return nil
}

// indexContext returns the sync index context a request's blocks are kept
// under. KV events index an adapter's blocks under its base model, keyed by
// the adapter name, which is also the model name the request uses. Events take
// the base model from the pod's model label, so the adapter's baseModel must
// match that label or its requests won't find any blocks.
func (k *kvSyncPrefixCacheRouter) indexContext(model string) (string, int64) {
	if k.cache != nil {
		if base, ok := k.cache.ModelBaseModel(model); ok {
			return base, syncindexer.LoraIDFromName(model)
		}
	}
	return model, -1
}

// requestIndexContext is indexContext for one request: it also scopes the
// context by the request's cache_salt when the model's pods run SGLang, which
// keys its radix tree by the salt and names it in each BlockStored event (see
// syncindexer.CacheSaltedLoraID). vLLM carries the salt only inside its
// extra_keys, which the index does not read yet, so its requests keep the
// unsalted context rather than never matching.
func (k *kvSyncPrefixCacheRouter) requestIndexContext(ctx *types.RoutingContext, model string, readyPodList types.PodList) (string, int64) {
	indexModel, loraID := k.indexContext(model)
	if salt := requestCacheSalt(ctx.ReqBody); salt != "" && k.runsOnSGLang(ctx.Model, readyPodList.All()) {
		loraID = syncindexer.CacheSaltedLoraID(loraID, salt)
	}
	return indexModel, loraID
}

// runsOnSGLang reports whether model runs on SGLang. A configured tokenizer
// endpoint with AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENGINE set names the
// engine for the model, as it does for the tokenizer pool; otherwise the
// pods' engines decide (see runsOnSGLang).
func (k *kvSyncPrefixCacheRouter) runsOnSGLang(model string, pods []*v1.Pod) bool {
	if pool, ok := k.tokenizerPool.(interface{ ConfiguredEngine(string) string }); ok {
		if engine := pool.ConfiguredEngine(model); engine != "" {
			return engine == sglangEngine
		}
	}
	return runsOnSGLang(pods)
}

// requestCacheSalt returns the top-level "cache_salt" string of a request body,
// or "" when it has none.
func requestCacheSalt(body []byte) string {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"cache_salt"`)) {
		return ""
	}
	node, err := sonic.Get(body, "cache_salt")
	if err != nil {
		return ""
	}
	salt, err := node.StrictString()
	if err != nil {
		return ""
	}
	return salt
}

// runsOnSGLang reports whether most of the pods that run a known engine run
// SGLang, the same rule the tokenizer pool uses to pick the tokenize API.
func runsOnSGLang(pods []*v1.Pod) bool {
	var sglang, vllm int
	for _, pod := range pods {
		switch podEngine(pod) {
		case sglangEngine:
			sglang++
		case vllmEngine:
			vllm++
		}
	}
	return sglang > vllm
}

func (k *kvSyncPrefixCacheRouter) PostRouteUpdate(ctx *types.RoutingContext, readyPodList types.PodList, targetPod *v1.Pod) error {
	pods := readyPodList.All()
	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return err
	}

	if k.syncIndexer == nil {
		return fmt.Errorf("sync indexer not available for KV sync routing")
	}
	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)
	_, prefixHashes := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, false)
	if len(prefixHashes) == 0 {
		return nil
	}
	if publishesPerDPRank(targetPod) {
		return nil
	}
	selectedPodKey := fmt.Sprintf("%s/%s", targetPod.Namespace, targetPod.Name)
	return k.syncIndexer.AddPrefix(indexModel, loraID, selectedPodKey, prefixHashes)
}

// publishesPerDPRank reports whether pod's KV events come from more than one
// data-parallel rank (constants.KVEventsDPSizeLabel). The engine, not the
// gateway, picks the rank that serves a request, so the gateway cannot credit
// the right rank's source (syncindexer.DPRankSource) when it routes. Crediting
// the pod itself would leave an entry that only rank 0's events can clear: when
// another rank evicts or offloads the block, or clears its cache, the pod would
// still score as holding it on GPU. The ranks' own BlockStored events index
// such a pod instead.
func publishesPerDPRank(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	size, err := strconv.Atoi(pod.Labels[constants.KVEventsDPSizeLabel])
	return err == nil && size > 1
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

// ScoreAll computes the scores for all ready pods in a single batch operation for KV sync router.
func (k *kvSyncPrefixCacheRouter) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	return k.scoreAll(ctx, readyPodList, false)
}

func (k *kvSyncPrefixCacheRouter) matchForCandidates(ctx *types.RoutingContext, readyPodList types.PodList) (map[string]int, error) {
	pods := readyPodList.All()
	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, err
	}

	if k.syncIndexer == nil {
		return nil, fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, _ := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, true)
	return matchedPods, nil
}

func (k *kvSyncPrefixCacheRouter) scoreAll(ctx *types.RoutingContext, readyPodList types.PodList, remember bool) ([]float64, []bool, error) {
	pods := readyPodList.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))

	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, nil, err
	}

	if k.syncIndexer == nil {
		return nil, nil, fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, _ := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, remember)

	if len(matchedPods) > 0 {
		for i, pod := range pods {
			podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
			matchPercent := matchedPods[podKey]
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

type rawChatMessageValidation struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    json.RawMessage `json:"tool_calls"`
	FunctionCall json.RawMessage `json:"function_call"`
}

func isEmptyJSONContainer(b []byte, open, close byte) bool {
	if len(b) < 2 || b[0] != open || b[len(b)-1] != close {
		return false
	}
	return len(bytes.TrimSpace(b[1:len(b)-1])) == 0
}

func hasPayload(raw json.RawMessage, isContainer bool, open, close byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if isContainer && isEmptyJSONContainer(trimmed, open, close) {
		return false
	}
	return true
}

// chatTokenizeExtras carries optional request fields that change the chat
// template rendering when forwarded to the engine's tokenize endpoint. Each
// engine adapter sends the ones its tokenize API takes.
type chatTokenizeExtras struct {
	ToolChoice           json.RawMessage
	ReasoningEffort      json.RawMessage
	ResponseFormat       json.RawMessage
	ContinueFinalMessage *bool
	ChatTemplate         *string
	ChatTemplateKwargs   json.RawMessage
	MMProcessorKwargs    json.RawMessage
	Documents            json.RawMessage
}

// buildTokenizeInputFromChatRequest converts ChatCompletionRequest to TokenizeInput
// using rawMsgs and tools byte slices when available to forward unmodelled fields verbatim
// and preserve wire fidelity (#3307).
func buildTokenizeInputFromChatRequest(chatReq *types.ChatCompletionRequest, rawMsgs json.RawMessage, tools json.RawMessage, extras chatTokenizeExtras) (*tokenizer.TokenizeInput, error) {
	if len(rawMsgs) == 0 && (chatReq == nil || len(chatReq.Messages) == 0) {
		return nil, fmt.Errorf("no messages in chat completion request")
	}

	if len(rawMsgs) == 0 {
		var err error
		rawMsgs, err = json.Marshal(chatReq.Messages)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal messages: %w", err)
		}
	}

	var validationMsgs []rawChatMessageValidation
	if err := json.Unmarshal(rawMsgs, &validationMsgs); err != nil {
		return nil, fmt.Errorf("failed to parse messages: %w", err)
	}

	if len(validationMsgs) == 0 {
		return nil, fmt.Errorf("no messages in chat completion request")
	}

	for i, msg := range validationMsgs {
		if msg.Role == "" {
			return nil, fmt.Errorf("message at index %d has no role", i)
		}
		hasContent := len(bytes.TrimSpace(msg.Content)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Content), []byte("null"))
		hasToolCalls := hasPayload(msg.ToolCalls, true, '[', ']')
		hasFunctionCall := hasPayload(msg.FunctionCall, true, '{', '}')
		if !hasContent && !hasToolCalls && !hasFunctionCall {
			return nil, fmt.Errorf("message at index %d has nil content", i)
		}
	}

	if chatReq != nil && len(chatReq.Messages) > 0 && len(validationMsgs) != len(chatReq.Messages) {
		return nil, fmt.Errorf("message count mismatch: %d in raw payload vs %d in parsed request", len(validationMsgs), len(chatReq.Messages))
	}

	// Extract vLLM-specific parameters with defaults matching vLLM behavior
	addSpecialTokens := false
	if chatReq != nil && chatReq.AddSpecialTokens != nil {
		addSpecialTokens = *chatReq.AddSpecialTokens
	}

	// Left unset when the request leaves it unset, so the engine defaults it as
	// it does for the request: vLLM rejects an explicit true next to
	// continue_final_message, but not its own default.
	var addGenerationPrompt *bool
	if chatReq != nil {
		addGenerationPrompt = chatReq.AddGenerationPrompt
	}

	returnTokenStrings := false
	if chatReq != nil && chatReq.ReturnTokenStrings != nil {
		returnTokenStrings = *chatReq.ReturnTokenStrings
	}

	return &tokenizer.TokenizeInput{
		Type:                 tokenizer.ChatInput,
		Messages:             rawMsgs,
		AddSpecialTokens:     addSpecialTokens,
		AddGenerationPrompt:  addGenerationPrompt,
		ReturnTokenStrings:   returnTokenStrings,
		Tools:                tools,
		ChatTemplate:         extras.ChatTemplate,
		ChatTemplateKwargs:   extras.ChatTemplateKwargs,
		MMProcessorKwargs:    extras.MMProcessorKwargs,
		Documents:            extras.Documents,
		ToolChoice:           extras.ToolChoice,
		ReasoningEffort:      extras.ReasoningEffort,
		ResponseFormat:       extras.ResponseFormat,
		ContinueFinalMessage: extras.ContinueFinalMessage,
	}, nil
}

// optionalBool renders an optional request flag for logging.
func optionalBool(v *bool) string {
	if v == nil {
		return "unset"
	}
	return strconv.FormatBool(*v)
}

// rawChatTokenizePayload extracts the "messages" and "tools" arrays of a chat
// request body, and the optional fields that change the tokens the engine
// produces for it, in a single unmarshal pass, preserving unmodelled fields and
// exact wire bytes (#3307). messages and tools are nil when absent, null or not
// an array.
func rawChatTokenizePayload(body []byte) (messages json.RawMessage, tools json.RawMessage, extras chatTokenizeExtras) {
	if len(body) == 0 {
		return nil, nil, extras
	}
	var req struct {
		Messages             json.RawMessage `json:"messages"`
		Tools                json.RawMessage `json:"tools"`
		ToolChoice           json.RawMessage `json:"tool_choice"`
		ReasoningEffort      json.RawMessage `json:"reasoning_effort"`
		ResponseFormat       json.RawMessage `json:"response_format"`
		ContinueFinalMessage *bool           `json:"continue_final_message"`
		ChatTemplate         *string         `json:"chat_template"`
		ChatTemplateKwargs   json.RawMessage `json:"chat_template_kwargs"`
		MMProcessorKwargs    json.RawMessage `json:"mm_processor_kwargs"`
		Documents            json.RawMessage `json:"documents"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, extras
	}
	messages = rawJSONArray(req.Messages)
	tools = rawJSONArray(req.Tools)
	extras.Documents = rawJSONArray(req.Documents)
	extras.ToolChoice = bytes.TrimSpace(req.ToolChoice)
	extras.ReasoningEffort = bytes.TrimSpace(req.ReasoningEffort)
	extras.ResponseFormat = rawJSONObject(req.ResponseFormat)
	extras.ContinueFinalMessage = req.ContinueFinalMessage
	extras.ChatTemplate = req.ChatTemplate
	// The kwargs objects are forwarded as sent: decoding them into Go values
	// would turn integers above 2^53 into floats.
	extras.ChatTemplateKwargs = rawJSONObject(req.ChatTemplateKwargs)
	extras.MMProcessorKwargs = rawJSONObject(req.MMProcessorKwargs)
	return messages, tools, extras
}

// rawJSONObject returns raw if it is a JSON object, and nil otherwise.
func rawJSONObject(raw json.RawMessage) json.RawMessage {
	return rawJSONOpenedBy(raw, '{')
}

// rawJSONArray returns raw if it is a JSON array, and nil otherwise.
func rawJSONArray(raw json.RawMessage) json.RawMessage {
	return rawJSONOpenedBy(raw, '[')
}

func rawJSONOpenedBy(raw json.RawMessage, open byte) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == open {
		return raw
	}
	return nil
}

// skipUnsupportedTokenizer records a request routed without prefix matching because the pool
// gave only its local default tokenizer (the remote endpoint is unavailable). Its tokens are
// not the engine's, so their hashes cannot match the blocks the engine reports in KV events,
// and registering them would only leave speculative entries behind.
func skipUnsupportedTokenizer(ctx *types.RoutingContext) {
	klog.V(4).InfoS("tokenizer does not support ExtendedTokenizer, skipping prefix matching",
		"request_id", ctx.RequestID)
	recordTokenizeSkipped(ctx, skipReasonTokenizerUnsupported)
}

// tokenizeChatRequest attempts to tokenize a chat completion request using chat template.
// Returns the tokenized bytes on success, or nil to route without prefix matching.
// All errors are logged internally at V(4) level.
func (k *kvSyncPrefixCacheRouter) tokenizeChatRequest(ctx *types.RoutingContext, tokenizerToUse tokenizer.Tokenizer) []byte {
	// Check if tokenizer supports extended features
	extTokenizer, ok := tokenizerToUse.(tokenizer.ExtendedTokenizer)
	if !ok {
		skipUnsupportedTokenizer(ctx)
		return nil
	}

	// Parse request body as ChatCompletionRequest
	var chatReq types.ChatCompletionRequest
	if err := json.Unmarshal(ctx.ReqBody, &chatReq); err != nil {
		klog.V(4).InfoS("failed to parse chat request, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	if len(chatReq.Messages) == 0 {
		klog.V(4).InfoS("no messages in chat request, skipping prefix matching",
			"request_id", ctx.RequestID)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	// Build TokenizeInput from request. The tokenizer's engine adapter forwards
	// the fields its tokenize API takes, so the engine renders the chat template
	// as it does for the request itself (SGLang applies tool_choice there).
	rawMsgs, tools, extras := rawChatTokenizePayload(ctx.ReqBody)
	input, err := buildTokenizeInputFromChatRequest(&chatReq, rawMsgs, tools, extras)
	if err != nil {
		klog.V(4).InfoS("failed to build tokenize input, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	// Perform tokenization with chat template. A legacy RoutingContext may carry no request
	// context, and the tokenizer's HTTP request cannot be built without one.
	reqCtx := ctx.Context
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	result, err := extTokenizer.TokenizeWithOptions(reqCtx, *input)
	if err != nil {
		klog.V(4).InfoS("chat tokenization failed, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonTokenizeError)
		return nil
	}

	// Success - log and return tokens
	tokens := tokenizer.IntToByteArray(result.Tokens)
	klog.V(4).InfoS("tokenized using chat template",
		"request_id", ctx.RequestID,
		"message_count", len(chatReq.Messages),
		"tools_included", len(input.Tools) > 0,
		"token_count", len(result.Tokens),
		"add_generation_prompt", optionalBool(input.AddGenerationPrompt),
		"add_special_tokens", input.AddSpecialTokens)
	return tokens
}

// tokenize renders chat requests through the chat template, as the engine does,
// so the hashes line up with the blocks it reports in KV events. Route, ScoreAll
// and PostRouteUpdate must all tokenize this way. A failed attempt caches an empty
// result and the request is routed without prefix matching: a tokenizer that failed
// once is not asked again, and plain-text tokens cannot match the engine's
// chat-template blocks. Only cancellation of the client request is an error.
func (k *kvSyncPrefixCacheRouter) tokenize(ctx *types.RoutingContext, readyPodList types.PodList) ([]byte, error) {
	if ctx.Context != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return cachedPrefixTokens(ctx, func() ([]byte, error) {
		recordEmptyPromptText(ctx)
		tok := k.getTokenizerForRequest(ctx, readyPodList)
		if tok == nil {
			return nil, fmt.Errorf("TokenizerPool not initialized for KV sync router")
		}
		if utils.PathWithoutQuery(ctx.ReqPath) == "/v1/chat/completions" {
			tokens := k.tokenizeChatRequest(ctx, tok)
			// A tokenizer failure must not hide cancellation of the client request.
			if ctx.Context != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return tokens, nil
		}
		// Other paths tokenize the plain prompt text, not the prefix-match key: the engine
		// reports blocks of the prompt it tokenized, which has no JSON syntax. For a plain
		// completions prompt the two are the same text. Only the engine's tokenizer gives
		// tokens that can match those blocks, as for chat requests.
		if _, ok := tok.(tokenizer.ExtendedTokenizer); !ok {
			skipUnsupportedTokenizer(ctx)
			return nil, nil
		}
		tokens, err := tokenizeText(ctx, tok, ctx.PromptText())
		if err != nil {
			// A tokenizer failure must not hide cancellation of the client request.
			if ctx.Context != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			klog.V(4).InfoS("prompt tokenization failed, skipping prefix matching",
				"request_id", ctx.RequestID,
				"error", err)
			recordTokenizeSkipped(ctx, skipReasonTokenizeError)
			return nil, nil
		}
		return tokens, nil
	})
}

// Route handles KV sync routing with clean implementation
func (k *kvSyncPrefixCacheRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	var prefixHashes []uint64
	var matchedPods map[string]int
	var targetPod *v1.Pod
	var selection string

	// Get model information from context
	modelName := ctx.Model
	allPods := readyPodList.All()
	if modelName == "" && len(allPods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(allPods[0].Labels, allPods[0].Annotations)
	}

	startTime := time.Now()
	defer func() {
		if metrics := getPrefixCacheMetrics(); metrics != nil {
			metrics.prefixCacheRoutingLatency.WithLabelValues(modelName, "true").Observe(time.Since(startTime).Seconds())
		}
	}()

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		recordRoutingError(modelName, "tokenize_failed", true)
		return "", err
	}

	readyPods := readyPodList.All()

	// Match prefixes using sync indexer
	if k.syncIndexer == nil {
		recordRoutingError(modelName, "sync_indexer_unavailable", true)
		return "", fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, prefixHashes = k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, false)

	podRequestCount := routeutil.RequestCounts(ctx, k.cache, readyPods)

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefix cache matching completed",
			"model", modelName,
			"lora_id", loraID,
			"matched_pods", len(matchedPods),
			"prefix_hashes", len(prefixHashes),
			"ready_pods", readyPodList.Len())
	}

	if len(matchedPods) > 0 {
		// The request's resolved overrides carry the profile's value on top of
		// the process default (see ResolveRoutingOverrides).
		sigma := ctx.RoutingOverrides().PrefixCache.StandardDeviationFactor
		targetPod = getTargetPodFromMatchedPodsFromCounts(podRequestCount, readyPods, matchedPods, sigma)
		if targetPod != nil {
			selection = selectionPrefixMatch
			klog.V(4).InfoS("prefix_cache_matched_pods",
				"request_id", ctx.RequestID,
				"target_pod", targetPod.Name,
				"target_pod_ip", targetPod.Status.PodIP,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		} else {
			klog.V(4).InfoS("prefix_cache_skip_matched_pods",
				"request_id", ctx.RequestID,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		}
	}

	// Fallback to least request count selection
	if len(matchedPods) == 0 || targetPod == nil {
		targetPod = routeutil.SelectTargetPodWithLeastRequestCountFromCounts(podRequestCount, readyPods)
		if targetPod != nil {
			if len(matchedPods) > 0 {
				selection = "prefix_match_skipped"
			} else {
				selection = selectionLeastRequestFallback
			}
			klog.V(4).InfoS("prefix_cache_fallback_least_request_count",
				"request_id", ctx.RequestID,
				"target_pod", targetPod.Name,
				"target_pod_ip", targetPod.Status.PodIP,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		}
	}

	// Handle case where no pods are available
	if targetPod == nil {
		recordRoutingError(modelName, "no_target_pod", true)
		return "", fmt.Errorf("no ready pods available for routing")
	}
	// Index the prompt only on a pod that admitted the request.
	if err := ctx.AdmitTarget(targetPod); err != nil {
		return "", err
	}

	selectedPodKey := fmt.Sprintf("%s/%s", targetPod.Namespace, targetPod.Name)

	// Add prefix to sync indexer if we have prefixes. A pod whose data-parallel
	// ranks publish their own events is indexed from those events only
	// (publishesPerDPRank).
	if len(prefixHashes) > 0 && !publishesPerDPRank(targetPod) {
		_ = k.syncIndexer.AddPrefix(indexModel, loraID, selectedPodKey, prefixHashes)
	}

	matchPercent := 0
	if len(matchedPods) > 0 {
		if percent, exists := matchedPods[selectedPodKey]; exists {
			matchPercent = percent
		}
	}
	recordRoutingDecision(modelName, matchPercent, true)
	if selection != "" {
		recordRoutingSelection(modelName, selection, true)
	}

	ctx.SetTargetPod(targetPod)
	return ctx.TargetAddress(), nil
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
