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
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	// vllmEngine is the constant for vLLM inference engine
	vllmEngine = "vllm"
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
	Timeout              time.Duration       // Request timeout
}

// tokenizerEntry represents a cached tokenizer with metadata
type tokenizerEntry struct {
	tokenizer    tokenizer.Tokenizer
	endpoint     string
	targetModel  string // model name sent to /tokenize; entry is replaced if base-model resolution changes
	podIP        string // set when the endpoint is a pod rather than a ModelServiceMap entry
	lastUsed     time.Time
	lastHealthy  time.Time
	healthStatus bool
}

// usable reports whether the entry can serve a request routed among pods. A
// tokenizer found through pod discovery is pinned to that pod and has to move
// once the pod leaves the ready set, as it does in every rollout or scale-down.
// An entry also becomes unusable if the resolved /tokenize model changes (e.g.
// after a ModelAdapter's base-model mapping syncs into the cache).
func (e *tokenizerEntry) usable(pods []*v1.Pod, targetModel string) bool {
	if !e.healthStatus {
		return false
	}
	if e.targetModel != "" && e.targetModel != targetModel {
		return false
	}
	if e.podIP == "" {
		return true
	}
	for _, pod := range pods {
		if pod.Status.PodIP == e.podIP {
			return true
		}
	}
	return false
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

	// creating holds, per model, a channel closed when the tokenizer being
	// created for it is ready or has failed. retryAt holds when an endpoint whose
	// tokenizer failed to create or failed its health probe may be tried again.
	// Together they keep a down endpoint from being probed by every request.
	creating map[string]chan struct{}
	retryAt  map[string]time.Time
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

// resolveBaseModel returns the base model name for a LoRA adapter when the
// cache knows one, or model itself otherwise.
func (p *TokenizerPool) resolveBaseModel(model string) string {
	if p.cache != nil {
		if base, ok := p.cache.ModelBaseModel(model); ok && base != "" {
			return base
		}
	}
	return model
}

// resolveTokenizerKey returns the pool cache key and the target model name
// used for pod label matching and /tokenize requests.
//
// Fixed endpoints and base-model service mappings are not pinned to a single
// pod, so LoRA adapters on the same base model share one pool entry. When
// discovering endpoints directly from pods, entries are pinned to a pod IP and
// checked against the request's ready pods; keying by adapter avoids thrashing
// when two adapters on the same base model are hosted on disjoint pod sets.
func (p *TokenizerPool) resolveTokenizerKey(model string) (poolKey, targetModel string) {
	targetModel = p.resolveBaseModel(model)
	if p.config.FixedEndpoint != "" {
		return targetModel, targetModel
	}
	if _, exists := p.config.ModelServiceMap[model]; exists {
		return model, targetModel
	}
	if targetModel != model {
		if _, exists := p.config.ModelServiceMap[targetModel]; exists {
			return targetModel, targetModel
		}
	}
	return model, targetModel
}

// GetTokenizer returns a tokenizer for the specified model. Pass all of the
// model's ready pods: a tokenizer whose pod isn't in the list gets replaced.
func (p *TokenizerPool) GetTokenizer(model string, pods []*v1.Pod) tokenizer.Tokenizer {
	poolKey, targetModel := p.resolveTokenizerKey(model)

	// Safe metric increment
	p.incTokenizerRequests(poolKey)
	startTime := time.Now()
	defer func() {
		p.observeTokenizerLatency(poolKey, time.Since(startTime))
	}()

	// If remote tokenizer is disabled, return default immediately
	if !p.config.EnableVLLMRemote {
		return p.config.DefaultTokenizer
	}

	// Acquire write lock directly to avoid race condition
	// TODO: Consider implementing reference counting or double-checked locking
	// to improve concurrency performance while maintaining thread safety
	p.mu.Lock()
	entry, exists := p.tokenizers[poolKey]
	if exists && entry.usable(pods, targetModel) {
		// Update lastUsed while still holding the lock
		entry.lastUsed = time.Now()
		tok := entry.tokenizer
		p.mu.Unlock()
		return tok
	}
	p.mu.Unlock()

	// Slow path: create new tokenizer
	return p.createOrUpdateTokenizer(poolKey, targetModel, pods)
}

// createOrUpdateTokenizer creates or updates a tokenizer for the model
//
// Creating one ends in a health probe that can take up to 5s against an
// endpoint that does not answer. Only one request at a time creates a model's
// tokenizer: the others wait for its result instead of each probing. An
// endpoint that failed is not tried again until its retry time; until then the
// model gets the default tokenizer at once. An existing entry for it is still
// probed by the background health check, which brings it back when the
// endpoint recovers.
func (p *TokenizerPool) createOrUpdateTokenizer(poolKey, targetModel string, pods []*v1.Pod) tokenizer.Tokenizer {
	for {
		p.mu.Lock()

		// Double-check after acquiring write lock
		if entry, exists := p.tokenizers[poolKey]; exists && entry.usable(pods, targetModel) {
			entry.lastUsed = time.Now()
			p.mu.Unlock()
			return entry.tokenizer
		}

		// Replacing an unhealthy tokenizer does not need another pool slot.
		if _, exists := p.tokenizers[poolKey]; !exists && len(p.tokenizers) >= p.config.MaxTokenizersPerPool {
			p.mu.Unlock()
			klog.Warningf("TokenizerPool reached max size %d, using default tokenizer", p.config.MaxTokenizersPerPool)
			return p.config.DefaultTokenizer
		}

		// Find endpoint for model using the already-resolved (poolKey, targetModel)
		// snapshot so pod matching and /tokenize always see the same model name.
		endpoint, podIP := p.findVLLMEndpoint(poolKey, targetModel, pods)
		if endpoint == "" {
			p.mu.Unlock()
			klog.V(4).Infof("No vLLM endpoint found for model %s, using default tokenizer", poolKey)
			p.incTokenizerCreationFailures()
			return p.config.DefaultTokenizer
		}

		if done, busy := p.creating[poolKey]; busy {
			// Another request is already creating this model's tokenizer.
			p.mu.Unlock()
			<-done
			continue
		}
		if retryAt, failed := p.retryAt[endpoint]; failed && time.Now().Before(retryAt) {
			p.mu.Unlock()
			klog.V(4).Infof("vLLM tokenizer endpoint %s for model %s failed recently, using default tokenizer until %s",
				endpoint, poolKey, retryAt.Format(time.RFC3339))
			return p.config.DefaultTokenizer
		}
		done := make(chan struct{})
		p.creating[poolKey] = done

		// Release lock before creating tokenizer and health check
		p.mu.Unlock()

		tok := p.newHealthyTokenizer(targetModel, endpoint)

		p.mu.Lock()
		delete(p.creating, poolKey)
		close(done)
		if tok == nil {
			p.retryAt[endpoint] = time.Now().Add(p.createRetryBackoff())
			p.mu.Unlock()
			return p.config.DefaultTokenizer
		}
		delete(p.retryAt, endpoint)
		tok, outcome := p.addTokenizerLocked(poolKey, targetModel, endpoint, podIP, tok, pods)
		p.mu.Unlock()
		switch outcome {
		case tokenizerAdded:
			if poolKey != targetModel {
				klog.V(3).Infof("Created vLLM tokenizer for model %s (base %s) at endpoint %s", poolKey, targetModel, endpoint)
			} else {
				klog.V(3).Infof("Created vLLM tokenizer for model %s at endpoint %s", poolKey, endpoint)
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
func (p *TokenizerPool) newHealthyTokenizer(model, endpoint string) tokenizer.Tokenizer {
	// Create remote tokenizer (outside of lock)
	config := tokenizer.RemoteTokenizerConfig{
		Engine:             vllmEngine,
		Endpoint:           endpoint,
		Model:              model,
		Timeout:            p.config.Timeout,
		MaxRetries:         3,
		AddSpecialTokens:   true,
		ReturnTokenStrings: false,
	}

	tok, err := tokenizer.NewRemoteTokenizer(config)
	if err != nil {
		klog.Warningf("Failed to create vLLM tokenizer for model %s: %v", model, err)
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

// addTokenizerOutcome says what addTokenizerLocked did, for the caller to log
// once it has released the pool lock.
type addTokenizerOutcome int

const (
	tokenizerAdded addTokenizerOutcome = iota
	tokenizerAlreadyPresent
	tokenizerPoolFull
)

// addTokenizerLocked puts a newly created tokenizer in the pool and returns
// the tokenizer the caller should use. The caller must hold the pool lock.
func (p *TokenizerPool) addTokenizerLocked(model, targetModel, endpoint, podIP string, tok tokenizer.Tokenizer, pods []*v1.Pod) (tokenizer.Tokenizer, addTokenizerOutcome) {
	// Double-check: another goroutine might have created it while we were checking health
	entry, exists := p.tokenizers[model]
	if exists && entry.usable(pods, targetModel) {
		// Another goroutine beat us to it, use theirs and discard ours
		entry.lastUsed = time.Now()
		// Close the tokenizer we just created since we won't use it
		if closer, ok := tok.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return entry.tokenizer, tokenizerAlreadyPresent
	}

	// Another model may have filled the last slot during the health check.
	if !exists && len(p.tokenizers) >= p.config.MaxTokenizersPerPool {
		if closer, ok := tok.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return p.config.DefaultTokenizer, tokenizerPoolFull
	}
	if exists {
		// The existing entry is unhealthy or its pod has left; usable entries returned above under this same lock.
		if closer, ok := entry.tokenizer.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}

	// Add to pool
	now := time.Now()
	p.tokenizers[model] = &tokenizerEntry{
		tokenizer:    tok,
		endpoint:     endpoint,
		targetModel:  targetModel,
		podIP:        podIP,
		lastUsed:     now,
		lastHealthy:  now,
		healthStatus: true,
	}

	p.setActiveTokenizers(float64(len(p.tokenizers)))
	p.incTokenizerCreationSuccesses()
	return tok, tokenizerAdded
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

// findVLLMEndpointForModel finds the vLLM endpoint for a specific model
func (p *TokenizerPool) findVLLMEndpointForModel(model string, pods []*v1.Pod) (endpoint, podIP string) {
	poolKey, targetModel := p.resolveTokenizerKey(model)
	return p.findVLLMEndpoint(poolKey, targetModel, pods)
}

func (p *TokenizerPool) findVLLMEndpoint(poolKey, targetModel string, pods []*v1.Pod) (endpoint, podIP string) {
	// Priority order for endpoint discovery:
	// 1. Fixed endpoint (AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT), e.g. a
	// Service that load-balances tokenize calls across replicas.
	if p.config.FixedEndpoint != "" {
		return p.config.FixedEndpoint, ""
	}

	// 2. Service endpoint (if configured)
	if service, exists := p.config.ModelServiceMap[poolKey]; exists {
		return service, ""
	}
	if targetModel != poolKey {
		if service, exists := p.config.ModelServiceMap[targetModel]; exists {
			return service, ""
		}
	}

	// 3. Direct pod endpoint. Pick a random candidate rather than the first
	// match: an entry lives until its pod leaves the ready set or turns
	// unhealthy, so a deterministic pick would pin every tokenize call of the
	// model to one pod indefinitely.
	var candidates []string
	for _, pod := range pods {
		if !isPodReady(pod) {
			continue
		}

		// Check model match
		podModel := getModelFromPod(pod)
		if podModel != targetModel {
			continue
		}

		// Check if it's a vLLM pod
		if !isVLLMPod(pod) {
			continue
		}

		// A pod in a state transition can report Ready before its IP is
		// populated; an empty IP would build an endpoint like "http://:8000".
		if pod.Status.PodIP == "" {
			continue
		}

		candidates = append(candidates, pod.Status.PodIP)
	}
	if len(candidates) == 0 {
		return "", ""
	}
	podIP = candidates[rand.Intn(len(candidates))]
	return fmt.Sprintf(p.config.EndpointTemplate, podIP), podIP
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
	// Check labels
	// Only KV Event Sync constants are defined in pkg/constants
	if engine := pod.Labels[constants.ModelLabelEngine]; engine == vllmEngine {
		return true
	}

	// Check annotations
	if engine := pod.Annotations[constants.ModelLabelEngine]; engine == vllmEngine {
		return true
	}

	// Check environment variables
	for _, container := range pod.Spec.Containers {
		for _, env := range container.Env {
			if env.Name == "INFERENCE_ENGINE" && env.Value == vllmEngine {
				return true
			}
		}
	}

	// Default assumption based on port (vLLM typically runs on 8000)
	for _, container := range pod.Spec.Containers {
		for _, port := range container.Ports {
			if port.ContainerPort == 8000 {
				return true
			}
		}
	}

	return false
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
