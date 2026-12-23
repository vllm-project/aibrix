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
	"context"
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	// vllmEngine is the constant for vLLM inference engine
	vllmEngine = "vllm"
	// sglangEngine is the constant for SGLang inference engine
	sglangEngine = "sglang"
)

// TokenizerPoolConfig represents configuration for the TokenizerPool
type TokenizerPoolConfig struct {
	EnableVLLMRemote     bool                // Feature flag
	EndpointTemplate     string              // "http://%s:8000"
	HealthCheckPeriod    time.Duration       // Default: 30s
	TokenizerTTL         time.Duration       // Default: 5m
	MaxTokenizersPerPool int                 // Default: 100
	DefaultTokenizer     tokenizer.Tokenizer // Default when remote fails
	FixedEndpoint        string              // Used for every model, ahead of ModelServiceMap and pod discovery
	ModelServiceMap      map[string]string   // Model -> Service endpoint mapping
	// ConfiguredEndpointEngine is the tokenize API, vllm or sglang, used with
	// FixedEndpoint and ModelServiceMap entries. Empty, they follow the engine
	// of the model's ready pods.
	ConfiguredEndpointEngine string
	Timeout                  time.Duration // Request timeout
}

// tokenizerEntry represents a cached tokenizer with metadata
type tokenizerEntry struct {
	tokenizer tokenizer.Tokenizer
	endpoint  string
	engine    string // inference engine whose tokenize API the tokenizer speaks
	podIP     string // set when the endpoint is a pod rather than a ModelServiceMap entry
	// model is the resolved model name sent to /tokenize; an entry is replaced
	// if base-model resolution changes. For a configured endpoint whose engine
	// was taken from the model's ready pods (enginePerPods), model is also used
	// to check whether the pods still run that engine.
	model         string
	enginePerPods bool
	lastUsed      time.Time
	lastHealthy   time.Time
	healthStatus  bool
}

// usable reports whether the entry can serve a request routed among pods. A
// tokenizer found through pod discovery is pinned to that pod and has to move
// once the pod leaves the ready set, as it does in every rollout or scale-down.
func (e *tokenizerEntry) usable(pods []*v1.Pod) bool {
	if !e.healthStatus {
		return false
	}
	if e.podIP == "" {
		if !e.enginePerPods {
			return true
		}
		// A configured endpoint created before the pods were labeled with
		// their engine was given vLLM's API. Once they show another engine,
		// the tokenizer is rebuilt for it. Pods that show no engine keep it.
		engine, known := podsTokenizeEngine(e.model, pods)
		return !known || engine == e.engine
	}
	for _, pod := range pods {
		if pod.Status.PodIP == e.podIP {
			// A pod relabeled to another engine keeps its IP, but the tokenizer
			// speaks the tokenize API of the engine it was created for.
			return podEngine(pod) == e.engine
		}
	}
	return false
}

// usableForTarget reports whether the entry can serve targetModel among pods.
// An entry becomes unusable if the resolved /tokenize model changes (e.g.
// after a ModelAdapter's base-model mapping syncs into the cache).
func (e *tokenizerEntry) usableForTarget(pods []*v1.Pod, targetModel string) bool {
	if e.model != "" && e.model != targetModel {
		return false
	}
	return e.usable(pods)
}

// TokenizerPool manages model-specific tokenizers with caching and health checking
type TokenizerPool struct {
	mu                sync.RWMutex
	tokenizers        map[string]*tokenizerEntry // model -> tokenizer mapping
	config            TokenizerPoolConfig
	cache             cache.Cache           // for pod discovery
	metrics           *TokenizerPoolMetrics // Can be nil when feature disabled
	metricsRegistered bool
	stopCh            chan struct{}

	// creating holds, per entryKey, a channel closed when the tokenizer being
	// created for it is ready or has failed. retryAt holds when an endpoint whose
	// tokenizer failed to create or failed its health probe may be tried again.
	// evictionsInFlight bounds concurrent probes started to replace unhealthy
	// entries when the pool is at capacity.
	creating          map[string]chan struct{}
	retryAt           map[string]time.Time
	evictionsInFlight int
}

// defaultCreateRetryBackoff is how long an endpoint that failed is left alone
// when the pool has no health check period to pace retries by.
const defaultCreateRetryBackoff = 30 * time.Second

// TokenizerPoolMetrics contains Prometheus metrics for the pool
type TokenizerPoolMetrics struct {
	activeTokenizers           prometheus.Gauge
	tokenizerCreationSuccesses prometheus.Counter
	tokenizerCreationFailures  prometheus.Counter
	unhealthyTokenizers        prometheus.Counter
	tokenizerRequests          *prometheus.CounterVec
	tokenizerLatency           *prometheus.HistogramVec
}

// createTokenizerPoolMetrics creates metrics only when needed
func createTokenizerPoolMetrics() *TokenizerPoolMetrics {
	return &TokenizerPoolMetrics{
		activeTokenizers: prometheus.NewGauge(prometheus.GaugeOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_active_tokenizers",
			Help:      "Number of active tokenizers in the pool",
		}),
		tokenizerCreationSuccesses: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_creation_successes_total",
			Help:      "Total number of successful tokenizer creations",
		}),
		tokenizerCreationFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_creation_failures_total",
			Help:      "Total number of failed tokenizer creations",
		}),
		unhealthyTokenizers: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_unhealthy_tokenizers_total",
			Help:      "Total number of times tokenizers were marked unhealthy",
		}),
		tokenizerRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_requests_total",
			Help:      "Total number of tokenizer requests by model",
		}, []string{"model"}),
		tokenizerLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "tokenizer_pool_latency_seconds",
			Help:      "Tokenizer request latency in seconds",
			Buckets:   prometheus.DefBuckets,
		}, []string{"model"}),
	}
}

// register registers metrics with Prometheus
func (m *TokenizerPoolMetrics) register() error {
	collectors := []prometheus.Collector{
		m.activeTokenizers,
		m.tokenizerCreationSuccesses,
		m.tokenizerCreationFailures,
		m.unhealthyTokenizers,
		m.tokenizerRequests,
		m.tokenizerLatency,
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

// unregister removes metrics from Prometheus registry
func (m *TokenizerPoolMetrics) unregister() {
	// Best effort unregistration
	prometheus.Unregister(m.activeTokenizers)
	prometheus.Unregister(m.tokenizerCreationSuccesses)
	prometheus.Unregister(m.tokenizerCreationFailures)
	prometheus.Unregister(m.unhealthyTokenizers)
	prometheus.Unregister(m.tokenizerRequests)
	prometheus.Unregister(m.tokenizerLatency)
}

// NewTokenizerPool creates a new TokenizerPool instance
func NewTokenizerPool(config TokenizerPoolConfig, cache cache.Cache) *TokenizerPool {
	pool := &TokenizerPool{
		tokenizers: make(map[string]*tokenizerEntry),
		config:     config,
		cache:      cache,
		stopCh:     make(chan struct{}),
		creating:   make(map[string]chan struct{}),
		retryAt:    make(map[string]time.Time),
	}

	// Only create and register metrics if feature is enabled
	if config.EnableVLLMRemote {
		metrics := createTokenizerPoolMetrics()
		if err := metrics.register(); err != nil {
			klog.Errorf("Failed to register tokenizer pool metrics: %v", err)
			// Continue without metrics rather than failing
		} else {
			pool.metrics = metrics
			pool.metricsRegistered = true
		}

		// Start health checker only if enabled
		if config.HealthCheckPeriod > 0 {
			pool.startHealthChecker()
		}
	}

	return pool
}

// Helper methods for safe metric operations
func (p *TokenizerPool) incActiveTokenizers() {
	if p.metrics != nil {
		p.metrics.activeTokenizers.Inc()
	}
}

func (p *TokenizerPool) decActiveTokenizers() {
	if p.metrics != nil {
		p.metrics.activeTokenizers.Dec()
	}
}

func (p *TokenizerPool) setActiveTokenizers(count float64) {
	if p.metrics != nil {
		p.metrics.activeTokenizers.Set(count)
	}
}

func (p *TokenizerPool) incTokenizerCreationSuccesses() {
	if p.metrics != nil {
		p.metrics.tokenizerCreationSuccesses.Inc()
	}
}

func (p *TokenizerPool) incTokenizerCreationFailures() {
	if p.metrics != nil {
		p.metrics.tokenizerCreationFailures.Inc()
	}
}

func (p *TokenizerPool) incUnhealthyTokenizers() {
	if p.metrics != nil {
		p.metrics.unhealthyTokenizers.Inc()
	}
}

func (p *TokenizerPool) incTokenizerRequests(model string) {
	if p.metrics != nil {
		p.metrics.tokenizerRequests.WithLabelValues(model).Inc()
	}
}

func (p *TokenizerPool) observeTokenizerLatency(model string, duration time.Duration) {
	if p.metrics != nil {
		p.metrics.tokenizerLatency.WithLabelValues(model).Observe(duration.Seconds())
	}
}

func (p *TokenizerPool) resolveBaseModel(model string) string {
	if p.cache != nil {
		if base, ok := p.cache.ModelBaseModel(model); ok && base != "" {
			return base
		}
	}
	return model
}

// podTokenizerKey returns the pool key for a pod-discovered LoRA adapter entry,
// keyed by (baseModel, podIP) so pool size scales with pods rather than adapters.
func podTokenizerKey(baseModel, podIP string) string {
	return baseModel + "@" + podIP
}

// resolveTokenizerMode returns the cache key, target /tokenize model, whether
// the request uses pod discovery, and whether new entries should be keyed by
// (baseModel, podIP).
//
// Fixed endpoints and base-model service mappings are not pinned to a single
// pod, so LoRA adapters on the same base model share one pool entry. In pod
// discovery mode, both base-model and LoRA requests reuse any healthy entry
// keyed by baseModel or (baseModel, podIP) among their ready pods, while LoRA
// adapters create (baseModel, podIP) entries to avoid cross-pod adapter
// thrashing and exhausting MaxTokenizersPerPool.
func (p *TokenizerPool) resolveTokenizerMode(model string) (poolKey, targetModel string, podDiscovery, perPodKey bool) {
	targetModel = p.resolveBaseModel(model)
	if p.config.FixedEndpoint != "" {
		return targetModel, targetModel, false, false
	}
	if _, exists := p.config.ModelServiceMap[model]; exists {
		return model, targetModel, false, false
	}
	if targetModel != model {
		if _, exists := p.config.ModelServiceMap[targetModel]; exists {
			return targetModel, targetModel, false, false
		}
		return "", targetModel, true, true
	}
	return model, targetModel, true, false
}

// lookupPodDiscoveryTokenizerLocked returns any healthy cached tokenizer for
// targetModel whose pod is present in pods. The caller must hold p.mu.
func (p *TokenizerPool) lookupPodDiscoveryTokenizerLocked(targetModel string, pods []*v1.Pod) (tokenizer.Tokenizer, bool) {
	if entry, exists := p.tokenizers[targetModel]; exists && entry.usableForTarget(pods, targetModel) {
		entry.lastUsed = time.Now()
		return entry.tokenizer, true
	}
	for _, pod := range pods {
		if pod == nil || pod.Status.PodIP == "" {
			continue
		}
		key := podTokenizerKey(targetModel, pod.Status.PodIP)
		if entry, exists := p.tokenizers[key]; exists && entry.usableForTarget(pods, targetModel) {
			entry.lastUsed = time.Now()
			return entry.tokenizer, true
		}
	}
	return nil, false
}

// GetTokenizer returns a tokenizer for the specified model. Pass all of the
// model's ready pods: a tokenizer whose pod isn't in the list gets replaced.
func (p *TokenizerPool) GetTokenizer(model string, pods []*v1.Pod) tokenizer.Tokenizer {
	poolKey, targetModel, podDiscovery, perPodKey := p.resolveTokenizerMode(model)

	// Safe metric increment
	p.incTokenizerRequests(targetModel)
	startTime := time.Now()
	defer func() {
		p.observeTokenizerLatency(targetModel, time.Since(startTime))
	}()

	// If remote tokenizer is disabled, return default immediately
	if !p.config.EnableVLLMRemote {
		return p.config.DefaultTokenizer
	}

	// Acquire write lock directly to avoid race condition
	// TODO: Consider implementing reference counting or double-checked locking
	// to improve concurrency performance while maintaining thread safety
	p.mu.Lock()
	if podDiscovery {
		if tok, ok := p.lookupPodDiscoveryTokenizerLocked(targetModel, pods); ok {
			p.mu.Unlock()
			return tok
		}
	} else if entry, exists := p.tokenizers[poolKey]; exists && entry.usableForTarget(pods, targetModel) {
		// Update lastUsed while still holding the lock
		entry.lastUsed = time.Now()
		tok := entry.tokenizer
		p.mu.Unlock()
		return tok
	}
	p.mu.Unlock()

	// Slow path: create new tokenizer
	return p.createOrUpdateTokenizer(model, poolKey, targetModel, podDiscovery, perPodKey, pods)
}

// createOrUpdateTokenizer creates or updates a tokenizer for the model
//
// Creating one ends in a health probe that can take up to 5s against an
// endpoint that does not answer. Only one request at a time creates a tokenizer
// for a given entry key: other requests for the same key wait for its result
// instead of each probing. An endpoint that failed is not tried again until its retry time; until then the
// model gets the default tokenizer at once. An existing entry for it is still
// probed by the background health check, which brings it back when the
// endpoint recovers.
func (p *TokenizerPool) createOrUpdateTokenizer(model, poolKey, targetModel string, podDiscovery, perPodKey bool, pods []*v1.Pod) tokenizer.Tokenizer {
	for {
		p.mu.Lock()

		// Double-check after acquiring write lock
		if podDiscovery {
			if tok, ok := p.lookupPodDiscoveryTokenizerLocked(targetModel, pods); ok {
				p.mu.Unlock()
				return tok
			}
		} else if entry, exists := p.tokenizers[poolKey]; exists && entry.usableForTarget(pods, targetModel) {
			entry.lastUsed = time.Now()
			p.mu.Unlock()
			return entry.tokenizer
		}

		// Find endpoint for model using the already-resolved targetModel
		// snapshot so pod matching and /tokenize always see the same model name.
		endpoint, podIP, engine := p.findEndpoint(model, targetModel, pods)
		if endpoint == "" {
			p.mu.Unlock()
			klog.V(4).Infof("No remote tokenizer endpoint found for model %s, using default tokenizer", model)
			p.incTokenizerCreationFailures()
			return p.config.DefaultTokenizer
		}

		entryKey := poolKey
		if perPodKey {
			if podIP != "" {
				entryKey = podTokenizerKey(targetModel, podIP)
			} else {
				entryKey = targetModel
			}
		}

		// Check whether the pool can admit this creation before waiting on
		// p.creating[entryKey]: if the pool is already full with no evictable
		// unhealthy entries, fall back immediately instead of blocking on a
		// doomed in-flight probe. Same-key waiters share an eligible eviction
		// reservation via canAdmitCreationLocked(busy=true).
		_, exists := p.tokenizers[entryKey]
		done, busy := p.creating[entryKey]
		if !exists && len(p.tokenizers) >= p.config.MaxTokenizersPerPool {
			if !p.canAdmitCreationLocked(busy) {
				p.mu.Unlock()
				klog.Warningf("TokenizerPool reached max size %d, using default tokenizer", p.config.MaxTokenizersPerPool)
				return p.config.DefaultTokenizer
			}
		}
		if busy {
			p.mu.Unlock()
			<-done
			continue
		}
		if retryAt, failed := p.retryAt[endpoint]; failed && time.Now().Before(retryAt) {
			p.mu.Unlock()
			klog.V(4).Infof("Remote tokenizer endpoint %s for model %s failed recently, using default tokenizer until %s",
				endpoint, entryKey, retryAt.Format(time.RFC3339))
			return p.config.DefaultTokenizer
		}

		reservedEviction := false
		if !exists && len(p.tokenizers) >= p.config.MaxTokenizersPerPool {
			p.evictionsInFlight++
			reservedEviction = true
		}

		done = make(chan struct{})
		p.creating[entryKey] = done

		// Release lock before creating tokenizer and health check
		p.mu.Unlock()

		tok := p.newHealthyTokenizer(targetModel, endpoint, engine)

		p.mu.Lock()
		if reservedEviction {
			p.evictionsInFlight--
		}
		delete(p.creating, entryKey)
		close(done)
		if tok == nil {
			p.retryAt[endpoint] = time.Now().Add(p.createRetryBackoff())
			p.mu.Unlock()
			return p.config.DefaultTokenizer
		}
		delete(p.retryAt, endpoint)
		tok, outcome, discarded := p.addTokenizerEntryLocked(entryKey, targetModel, endpoint, podIP, engine, podDiscovery, tok, pods)
		p.mu.Unlock()
		closeTokenizer(discarded)
		switch outcome {
		case tokenizerAdded:
			if entryKey != targetModel {
				klog.V(3).Infof("Created %s tokenizer for model %s (base %s, key %s) at endpoint %s", engine, model, targetModel, entryKey, endpoint)
			} else {
				klog.V(3).Infof("Created %s tokenizer for model %s at endpoint %s", engine, targetModel, endpoint)
			}
		case tokenizerPoolFull:
			klog.Warningf("TokenizerPool reached max size %d, using default tokenizer", p.config.MaxTokenizersPerPool)
		}
		return tok
	}
}

// newHealthyTokenizer creates a remote tokenizer for endpoint and probes it.
// It returns nil, having counted the failure, if either step fails. It must be
// called without the pool lock.
func (p *TokenizerPool) newHealthyTokenizer(model, endpoint, engine string) tokenizer.Tokenizer {
	// Create remote tokenizer (outside of lock)
	config := tokenizer.RemoteTokenizerConfig{
		Engine:           engine,
		Endpoint:         endpoint,
		Model:            model,
		Timeout:          p.config.Timeout,
		MaxRetries:       3,
		AddSpecialTokens: true,
	}

	tok, err := tokenizer.NewRemoteTokenizer(config)
	if err != nil {
		klog.Warningf("Failed to create %s tokenizer for model %s: %v", engine, model, err)
		p.incTokenizerCreationFailures()
		return nil
	}

	// Verify health (outside of lock)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if remoteTok, ok := tok.(interface{ IsHealthy(context.Context) bool }); ok {
		if !remoteTok.IsHealthy(ctx) {
			klog.Warningf("Created tokenizer for model %s is not healthy", model)
			p.incTokenizerCreationFailures()
			if closer, ok := tok.(interface{ Close() error }); ok {
				_ = closer.Close()
			}
			return nil
		}
	}
	return tok
}

// addTokenizerOutcome describes the result of addTokenizerEntryLocked so the
// caller can log it after releasing the pool lock.
type addTokenizerOutcome int

const (
	tokenizerAdded addTokenizerOutcome = iota
	tokenizerAlreadyPresent
	tokenizerPoolFull
)

// addTokenizerEntryLocked inserts tok into the pool while holding p.mu and
// returns any discarded/replaced/evicted tokenizer for the caller to close
// after releasing p.mu.
func (p *TokenizerPool) addTokenizerEntryLocked(poolKey, targetModel, endpoint, podIP, engine string, podDiscovery bool, tok tokenizer.Tokenizer, pods []*v1.Pod) (tokenizer.Tokenizer, addTokenizerOutcome, tokenizer.Tokenizer) {
	// Double-check: another goroutine might have created it while we were checking health
	if podDiscovery {
		if existing, ok := p.lookupPodDiscoveryTokenizerLocked(targetModel, pods); ok {
			return existing, tokenizerAlreadyPresent, tok
		}
	}
	entry, exists := p.tokenizers[poolKey]
	if exists && entry.usableForTarget(pods, targetModel) {
		// Another goroutine beat us to it, use theirs and discard ours
		entry.lastUsed = time.Now()
		return entry.tokenizer, tokenizerAlreadyPresent, tok
	}

	var discarded tokenizer.Tokenizer
	// Another model may have filled the last slot during the health check.
	// Only evict when removing one unhealthy entry is guaranteed to free a slot
	// (len == maxSize && maxSize > 0); reject over-capacity without mutating.
	if !exists && len(p.tokenizers) >= p.config.MaxTokenizersPerPool {
		if p.config.MaxTokenizersPerPool <= 0 || len(p.tokenizers) > p.config.MaxTokenizersPerPool {
			return p.config.DefaultTokenizer, tokenizerPoolFull, tok
		}
		victimTok, evicted := p.evictOneUnhealthyEntryLocked()
		if !evicted {
			return p.config.DefaultTokenizer, tokenizerPoolFull, tok
		}
		discarded = victimTok
	}
	if exists {
		// The existing entry is unhealthy or its pod has left; usable entries returned above under this same lock.
		discarded = entry.tokenizer
	}

	// Add to pool
	now := time.Now()
	p.tokenizers[poolKey] = &tokenizerEntry{
		tokenizer:     tok,
		endpoint:      endpoint,
		engine:        engine,
		model:         targetModel,
		podIP:         podIP,
		enginePerPods: podIP == "" && p.config.ConfiguredEndpointEngine == "",
		lastUsed:      now,
		lastHealthy:   now,
		healthStatus:  true,
	}

	p.setActiveTokenizers(float64(len(p.tokenizers)))
	p.incTokenizerCreationSuccesses()
	return tok, tokenizerAdded, discarded
}

func closeTokenizer(tok tokenizer.Tokenizer) {
	if closer, ok := tok.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			klog.Errorf("Error closing tokenizer: %v", err)
		}
	}
}

// isEvictableUnhealthyLocked defines the single eviction-eligibility rule used
// by both pre-probe reservation and post-probe commit. Entries currently being
// refreshed via p.creating are skipped so in-place recovery is not preempted.
// Caller must hold p.mu.
func (p *TokenizerPool) isEvictableUnhealthyLocked(key string, entry *tokenizerEntry) bool {
	if entry == nil || entry.healthStatus {
		return false
	}
	if _, creating := p.creating[key]; creating {
		return false
	}
	return true
}

// canAdmitCreationLocked reports whether a new-key request may proceed when
// the pool is at capacity. When busy is true (same entryKey already creating),
// any evictable unhealthy entry allows the caller to wait for the shared probe;
// when busy is false, an unreserved evictable unhealthy slot is required so at
// most one concurrent probe is started per evictable unhealthy entry.
// Caller must hold p.mu.
func (p *TokenizerPool) canAdmitCreationLocked(busy bool) bool {
	maxSize := p.config.MaxTokenizersPerPool
	if maxSize <= 0 || len(p.tokenizers) != maxSize {
		return false
	}
	evictable := 0
	for k, entry := range p.tokenizers {
		if !p.isEvictableUnhealthyLocked(k, entry) {
			continue
		}
		evictable++
		if busy || evictable > p.evictionsInFlight {
			return true
		}
	}
	return false
}

// evictOneUnhealthyEntryLocked detaches the least-recently-used evictable
// unhealthy entry and returns its tokenizer for closing outside p.mu.
// Caller must hold p.mu.
func (p *TokenizerPool) evictOneUnhealthyEntryLocked() (tokenizer.Tokenizer, bool) {
	var victimKey string
	var victim *tokenizerEntry
	for k, entry := range p.tokenizers {
		if !p.isEvictableUnhealthyLocked(k, entry) {
			continue
		}
		if victim == nil || entry.lastUsed.Before(victim.lastUsed) {
			victimKey = k
			victim = entry
		}
	}
	if victim == nil {
		return nil, false
	}
	delete(p.tokenizers, victimKey)
	klog.V(4).Infof("Evicted unhealthy tokenizer %s to free pool slot", victimKey)
	return victim.tokenizer, true
}

// createRetryBackoff is how long an endpoint that failed is left alone. It
// follows the health check period, so requests retry an endpoint no more often
// than the background check probes the pool.
func (p *TokenizerPool) createRetryBackoff() time.Duration {
	if p.config.HealthCheckPeriod > 0 {
		return p.config.HealthCheckPeriod
	}
	return defaultCreateRetryBackoff
}

// findEndpointForModel finds the remote tokenizer endpoint for a model and the
// engine whose tokenize API it serves.
//
// A model is expected to run on one engine. If its ready pods run both vLLM and
// SGLang, the engine with more ready pods is used (vLLM on a tie), so every
// request of the model is tokenized the same way. A configured endpoint is
// spoken to with the API of ConfiguredEndpointEngine when set, and otherwise
// of that engine too, vLLM's when no ready pod of the model shows its engine.
func (p *TokenizerPool) findEndpointForModel(model string, pods []*v1.Pod) (endpoint, podIP, engine string) {
	_, targetModel, _, _ := p.resolveTokenizerMode(model)
	return p.findEndpoint(model, targetModel, pods)
}

func (p *TokenizerPool) findEndpoint(model, targetModel string, pods []*v1.Pod) (endpoint, podIP, engine string) {
	candidates := tokenizeCandidates(targetModel, pods)
	engine = vllmEngine
	if len(candidates[sglangEngine]) > len(candidates[vllmEngine]) {
		engine = sglangEngine
	}
	if len(candidates) > 1 {
		klog.Warningf("Model %s has ready pods on more than one engine (vllm: %d, sglang: %d); tokenizing with %s",
			targetModel, len(candidates[vllmEngine]), len(candidates[sglangEngine]), engine)
	}

	// Priority order for endpoint discovery:
	// 1. Fixed endpoint (AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT), e.g. a
	// Service that load-balances tokenize calls across replicas.
	configuredEngine := engine
	if p.config.ConfiguredEndpointEngine != "" {
		configuredEngine = p.config.ConfiguredEndpointEngine
	}
	if p.config.FixedEndpoint != "" {
		return p.config.FixedEndpoint, "", configuredEngine
	}

	// 2. Service endpoint (if configured)
	if service, exists := p.config.ModelServiceMap[model]; exists {
		return service, "", configuredEngine
	}
	if targetModel != model {
		if service, exists := p.config.ModelServiceMap[targetModel]; exists {
			return service, "", configuredEngine
		}
	}

	// 3. Direct pod endpoint. Pick a random candidate rather than the first
	// match: an entry lives until its pod leaves the ready set or turns
	// unhealthy, so a deterministic pick would pin every tokenize call of the
	// model to one pod indefinitely.
	if len(candidates[engine]) == 0 {
		return "", "", ""
	}
	pod := candidates[engine][rand.Intn(len(candidates[engine]))]
	return p.podEndpoint(pod, engine), pod.Status.PodIP, engine
}

// ConfiguredEngine returns ConfiguredEndpointEngine when a configured endpoint
// (FixedEndpoint, or a ModelServiceMap entry for model) tokenizes model, and ""
// otherwise. The model then runs on that engine, whatever its pods' labels say.
func (p *TokenizerPool) ConfiguredEngine(model string) string {
	if p.config.ConfiguredEndpointEngine == "" {
		return ""
	}
	if p.config.FixedEndpoint != "" {
		return p.config.ConfiguredEndpointEngine
	}
	if _, ok := p.config.ModelServiceMap[model]; ok {
		return p.config.ConfiguredEndpointEngine
	}
	if targetModel := p.resolveBaseModel(model); targetModel != model {
		if _, ok := p.config.ModelServiceMap[targetModel]; ok {
			return p.config.ConfiguredEndpointEngine
		}
	}
	return ""
}

// podsTokenizeEngine returns the engine findEndpointForModel picks from the
// ready pods of model, SGLang when more of them run it than vLLM and vLLM
// otherwise, and whether any of them shows an engine at all. It does not
// allocate, as usable calls it on every request.
func podsTokenizeEngine(model string, pods []*v1.Pod) (engine string, known bool) {
	var sglang, vllm int
	for _, pod := range pods {
		if !isPodReady(pod) || pod.Status.PodIP == "" || getModelFromPod(pod) != model {
			continue
		}
		switch podEngine(pod) {
		case sglangEngine:
			sglang++
		case vllmEngine:
			vllm++
		}
	}
	if sglang > vllm {
		return sglangEngine, true
	}
	return vllmEngine, sglang+vllm > 0
}

// tokenizeCandidates groups by engine the ready pods of model that run an
// engine with a tokenize API and have an IP.
func tokenizeCandidates(model string, pods []*v1.Pod) map[string][]*v1.Pod {
	candidates := make(map[string][]*v1.Pod)
	for _, pod := range pods {
		if !isPodReady(pod) {
			continue
		}

		// Check model match
		podModel := getModelFromPod(pod)
		if podModel != model {
			continue
		}

		// Check the pod runs an engine with a tokenize API
		engine := podEngine(pod)
		if engine == "" {
			continue
		}

		// A pod in a state transition can report Ready before its IP is
		// populated; an empty IP would build an endpoint like "http://:8000".
		if pod.Status.PodIP == "" {
			continue
		}

		candidates[engine] = append(candidates[engine], pod)
	}
	return candidates
}

// podEndpoint returns the tokenize base URL of a pod. vLLM pods use the
// configured EndpointTemplate. SGLang pods use the pod's model port, the port
// the gateway routes the request itself to.
func (p *TokenizerPool) podEndpoint(pod *v1.Pod, engine string) string {
	if engine == sglangEngine {
		port := utils.GetModelPortForPod("", pod)
		return "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.FormatInt(port, 10))
	}
	return fmt.Sprintf(p.config.EndpointTemplate, pod.Status.PodIP)
}

// getModelFromPod extracts model information from pod
func getModelFromPod(pod *v1.Pod) string {
	// 1. Check Kubernetes metadata (label first, then annotation)
	if model, ok := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations); ok {
		return model
	}

	// 2. Check environment variables
	for _, container := range pod.Spec.Containers {
		for _, env := range container.Env {
			if env.Name == "MODEL_NAME" || env.Name == "MODEL" {
				return env.Value
			}
		}
	}

	return ""
}

// isVLLMPod checks if a pod is running vLLM engine
func isVLLMPod(pod *v1.Pod) bool {
	return podEngine(pod) == vllmEngine
}

// podEngine returns the engine with a tokenize API that a pod runs, vllm or
// sglang, or "" if it runs neither. An engine label, annotation or
// INFERENCE_ENGINE value of vllm or sglang, in any case, decides; otherwise a
// container port of 8000 is taken to mean vLLM.
func podEngine(pod *v1.Pod) string {
	// Check labels
	// Only KV Event Sync constants are defined in pkg/constants
	if engine := tokenizeEngine(pod.Labels[constants.ModelLabelEngine]); engine != "" {
		return engine
	}

	// Check annotations
	if engine := tokenizeEngine(pod.Annotations[constants.ModelLabelEngine]); engine != "" {
		return engine
	}

	// Check environment variables
	for _, container := range pod.Spec.Containers {
		for _, env := range container.Env {
			if env.Name != "INFERENCE_ENGINE" {
				continue
			}
			if engine := tokenizeEngine(env.Value); engine != "" {
				return engine
			}
		}
	}

	// Default assumption based on port (vLLM typically runs on 8000)
	for _, container := range pod.Spec.Containers {
		for _, port := range container.Ports {
			if port.ContainerPort == 8000 {
				return vllmEngine
			}
		}
	}

	return ""
}

// configuredEndpointEngine reads the engine set for configured tokenizer
// endpoints from value, ignoring case. An unknown value is ignored with a
// warning, so configured endpoints follow the engine of the model's pods.
func configuredEndpointEngine(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	if engine := tokenizeEngine(value); engine != "" {
		return engine
	}
	klog.Warningf("Ignoring %s=%q: must be %q or %q", constants.EnvPrefixCacheRemoteTokenizerEngine,
		value, vllmEngine, sglangEngine)
	return ""
}

// tokenizeEngine returns the engine value names, ignoring case, if the pool can
// tokenize with it, and "" otherwise.
func tokenizeEngine(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case vllmEngine, sglangEngine:
		return value
	}
	return ""
}

// isPodReady checks if a pod is ready to serve requests
func isPodReady(pod *v1.Pod) bool {
	if pod.Status.Phase != v1.PodRunning {
		return false
	}

	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.PodReady && condition.Status == v1.ConditionTrue {
			return true
		}
	}

	return false
}

// startHealthChecker starts the background health checking routine
func (p *TokenizerPool) startHealthChecker() {
	ticker := time.NewTicker(p.config.HealthCheckPeriod)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.performHealthCheck()
				p.cleanupStaleTokenizers()
			case <-p.stopCh:
				return
			}
		}
	}()
}

// performHealthCheck checks health of all tokenizers
func (p *TokenizerPool) performHealthCheck() {
	// Probe without the lock: GetTokenizer takes it on every routed request,
	// and one unresponsive endpoint would stall them all.
	p.mu.RLock()
	entries := make(map[string]*tokenizerEntry, len(p.tokenizers))
	for model, entry := range p.tokenizers {
		entries[model] = entry
	}
	p.mu.RUnlock()

	for model, entry := range entries {
		remoteTok, ok := entry.tokenizer.(interface{ IsHealthy(context.Context) bool })
		if !ok {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		healthy := remoteTok.IsHealthy(ctx)
		cancel()

		p.mu.Lock()
		// Skip entries replaced or removed while the probe ran.
		if p.tokenizers[model] != entry {
			p.mu.Unlock()
			continue
		}
		oldStatus := entry.healthStatus
		entry.healthStatus = healthy
		if healthy {
			entry.lastHealthy = time.Now()
		}
		p.mu.Unlock()
		if !healthy && oldStatus {
			// Only log and count when transitioning from healthy to unhealthy
			klog.Warningf("Tokenizer for model %s is now unhealthy", model)
			p.incUnhealthyTokenizers()
		}
	}
}

// cleanupStaleTokenizers removes unused tokenizers
func (p *TokenizerPool) cleanupStaleTokenizers() {
	var staleTokenizers []struct {
		model string
		tok   tokenizer.Tokenizer
	}

	// Collect stale tokenizers under lock
	p.mu.Lock()
	now := time.Now()
	for endpoint, retryAt := range p.retryAt {
		if !now.Before(retryAt) {
			delete(p.retryAt, endpoint)
		}
	}
	for model, entry := range p.tokenizers {
		// Remove if unused for TTL duration
		if now.Sub(entry.lastUsed) > p.config.TokenizerTTL {
			staleTokenizers = append(staleTokenizers, struct {
				model string
				tok   tokenizer.Tokenizer
			}{model: model, tok: entry.tokenizer})
			delete(p.tokenizers, model)
			klog.V(4).Infof("Removed stale tokenizer for model %s", model)
		}
	}
	p.setActiveTokenizers(float64(len(p.tokenizers)))
	p.mu.Unlock()

	// Close tokenizers outside of lock
	for _, stale := range staleTokenizers {
		if closer, ok := stale.tok.(interface{ Close() error }); ok {
			if err := closer.Close(); err != nil {
				klog.Errorf("Error closing tokenizer for model %s: %v", stale.model, err)
			}
		}
	}
}

// Close gracefully shuts down the TokenizerPool
func (p *TokenizerPool) Close() error {
	// Stop health checker
	close(p.stopCh)

	var tokenizersToClose []struct {
		model string
		tok   tokenizer.Tokenizer
	}

	// Collect all tokenizers under lock
	p.mu.Lock()
	for model, entry := range p.tokenizers {
		tokenizersToClose = append(tokenizersToClose, struct {
			model string
			tok   tokenizer.Tokenizer
		}{model: model, tok: entry.tokenizer})
	}
	p.tokenizers = make(map[string]*tokenizerEntry)
	p.setActiveTokenizers(0)
	p.mu.Unlock()

	// Close tokenizers outside of lock
	for _, item := range tokenizersToClose {
		if closer, ok := item.tok.(interface{ Close() error }); ok {
			if err := closer.Close(); err != nil {
				klog.Errorf("Error closing tokenizer for model %s: %v", item.model, err)
			}
		}
	}

	// Unregister metrics if they were registered
	if p.metricsRegistered && p.metrics != nil {
		p.metrics.unregister()
	}

	return nil
}
