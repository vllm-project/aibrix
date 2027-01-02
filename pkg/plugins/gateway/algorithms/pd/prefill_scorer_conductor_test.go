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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	testModelName = "test-model"
	testMessage   = "test"
	testNamespace = "default"
	testPodName   = "pod-1"
)

var _ cache.MetricCache = (*mockMetricCache)(nil)

// mockMetricCache is a mock implementation of cache.MetricCache for testing.
// It only implements the methods used by conductor policy.
type mockMetricCache struct {
	// key: podName/podNamespace/modelName/metricName -> MetricValue
	values map[string]metrics.MetricValue
}

func newMockMetricCache() *mockMetricCache {
	return &mockMetricCache{
		values: make(map[string]metrics.MetricValue),
	}
}

func (m *mockMetricCache) key(podName, podNamespace, modelName, metricName string) string {
	return fmt.Sprintf("%s/%s/%s/%s", podName, podNamespace, modelName, metricName)
}

func (m *mockMetricCache) SetHistogram(podName, podNamespace, modelName, metricName string, sum, count float64) {
	m.values[m.key(podName, podNamespace, modelName, metricName)] = &metrics.HistogramMetricValue{
		Sum:   sum,
		Count: count,
	}
}

func (m *mockMetricCache) SetSimple(podName, podNamespace, modelName, metricName string, value float64) {
	m.values[m.key(podName, podNamespace, modelName, metricName)] = &metrics.SimpleMetricValue{
		Value: value,
	}
}

func (m *mockMetricCache) Clear(podName, podNamespace, modelName, metricName string) {
	delete(m.values, m.key(podName, podNamespace, modelName, metricName))
}

func (m *mockMetricCache) GetMetricValueByPod(podName, podNamespace, metricName string) (metrics.MetricValue, error) {
	return nil, fmt.Errorf("not implemented in mock")
}

func (m *mockMetricCache) GetMetricValueByPodModel(podName, podNamespace, modelName, metricName string) (metrics.MetricValue, error) {
	key := m.key(podName, podNamespace, modelName, metricName)
	val, ok := m.values[key]
	if !ok {
		return nil, fmt.Errorf("metric not found: %s", key)
	}
	return val, nil
}

func (m *mockMetricCache) AddSubscriber(subscriber metrics.MetricSubscriber) {
	// no-op for testing
}

func (m *mockMetricCache) GetPodRunningRequests(podName, podNamespace string) (int64, error) {
	return 0, fmt.Errorf("not implemented in mock")
}

func (m *mockMetricCache) AdmitPodRunningRequest(podName, podNamespace string, limit int64) (bool, bool, error) {
	return false, false, fmt.Errorf("not implemented in mock")
}

func (m *mockMetricCache) ReleasePodRunningRequest(podName, podNamespace string) {}

func (m *mockMetricCache) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	return nil, nil
}

// Helper to create a test pod
func makeTestPod(name, namespace string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
}

// Helper to create a routing context
func makePrefillRoutingContext(message string) *types.RoutingContext {
	return &types.RoutingContext{
		Model:   testModelName,
		Message: message,
	}
}

// ============================================================
// Test: NewConductorPrefillPolicy
// ============================================================
// Verifies that the policy is created correctly with all dependencies.
func TestNewConductorPrefillPolicy(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()

	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())

	assert.NotNil(t, policy)
	assert.Equal(t, PrefillScorePolicyConductor, policy.Name())
}

// ============================================================
// Test: Prepare basic functionality
// ============================================================
// Verifies that Prepare correctly tokenizes and creates a scorer
// with the right model name and metric cache reference.
func TestConductorPrepare_Basic(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()

	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())

	ctx := makePrefillRoutingContext(testMessage)
	pods := []*v1.Pod{makeTestPod(testPodName, testNamespace)}
	readyMap := map[string]struct{}{testPodName: {}}

	scorer, err := policy.Prepare(ctx, pods, readyMap)

	assert.NoError(t, err)
	assert.NotNil(t, scorer)

	conductorScorer := scorer.(*conductorScorer)
	assert.Equal(t, testModelName, conductorScorer.modelName)
	assert.Equal(t, len(testMessage), conductorScorer.totalTokens)
	assert.Equal(t, mc, conductorScorer.metricCache)
}

// ============================================================
// Test: ScorePod with valid histogram metric
// ============================================================
// Verifies that ScorePod correctly extracts avgPrefillTime from
// a histogram metric using GetMean() when the cache has no recent mean.
func TestConductorScorePod_WithHistogramMetric(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()

	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())

	pod := makeTestPod(testPodName, testNamespace)

	// Set up histogram: sum=0.2ms, count=100 -> mean=0.02ms
	mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 0.2, 100.0)

	ctx := makePrefillRoutingContext(testMessage)
	readyMap := map[string]struct{}{testPodName: {}}

	scorer, err := policy.Prepare(ctx, []*v1.Pod{pod}, readyMap)
	assert.NoError(t, err)

	score := scorer.ScorePod(pod, 3.0, 10.0)
	// tokenLen = 4, where 0 matched, 4 unmatched
	// queue 3 * 0.2s / 100 = 6ms
	// prefix = 0ms
	// prefill = 0.001 * 4^1.5 + 5 = 5.008ms
	// total = 6 + 0 + 5.008 = 11.008ms
	assert.InDelta(t, 11.008, score, 1e-9)
}

// A pod whose prefill slowed down in the last minute is scored by that recent mean, not
// by the lifetime mean of its cumulative histogram.
func TestConductorScorePod_UsesRecentPrefillMean(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()
	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())
	pod := makeTestPod(testPodName, testNamespace)

	// Lifetime mean 2ms, recent mean 10ms.
	mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 0.2, 100.0)
	mc.SetSimple(testPodName, testNamespace, testModelName, cache.RecentMeanMetricName(metrics.RequestPrefillTimeSeconds), 0.01)

	scorer, err := policy.Prepare(makePrefillRoutingContext(testMessage), []*v1.Pod{pod}, map[string]struct{}{testPodName: {}})
	assert.NoError(t, err)

	// queue 3 * 10ms = 30ms, prefix 0ms, prefill 0.001 * 4^1.5 + 5 = 5.008ms
	assert.InDelta(t, 35.008, scorer.ScorePod(pod, 3.0, 10.0), 1e-9)
}

func TestConductorScorePod_LoRAUsesBaseModelMetricsAndAdapterPrefixKey(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()
	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())
	pod := makeTestPod(testPodName, testNamespace)

	// Engine histogram and recent mean are indexed by base model.
	mc.SetHistogram(testPodName, testNamespace, "base-model", metrics.RequestPrefillTimeSeconds, 0.2, 100.0)
	mc.SetSimple(testPodName, testNamespace, "base-model", cache.RecentMeanMetricName(metrics.RequestPrefillTimeSeconds), 0.01)

	// Prefix cache remains indexed by requested LoRA adapter identity.
	tokens, err := tok.TokenizeInputText(testMessage)
	require.NoError(t, err)
	_, hashes := pt.MatchPrefix(tokens, "sql-lora", nil)
	require.NotEmpty(t, hashes)
	pt.AddPrefix(hashes, "sql-lora", testNamespace+"/"+testPodName)

	ctx := &types.RoutingContext{
		Model:     "sql-lora",
		BaseModel: "base-model",
		Message:   testMessage,
	}
	ready := map[string]struct{}{testNamespace + "/" + testPodName: {}}
	prefetched, err := policy.Prepare(ctx, []*v1.Pod{pod}, ready)
	require.NoError(t, err)
	onDemand, err := policy.Prepare(ctx, nil, ready)
	require.NoError(t, err)

	// Only a pod missing from the snapshot should see the new 20 ms mean.
	// Both scores include the full adapter prefix and no unmatched tokens.
	mc.SetSimple(testPodName, testNamespace, "base-model", cache.RecentMeanMetricName(metrics.RequestPrefillTimeSeconds), 0.02)
	prefixMs := DefaultPrefixTimeCoeffA*float64(len(tokens)) + DefaultPrefixTimeCoeffB
	assert.InDelta(t, 3*10+prefixMs, prefetched.ScorePod(pod, 3, 10), 1e-9)
	assert.InDelta(t, 3*20+prefixMs, onDemand.ScorePod(pod, 3, 10), 1e-9)
}

// ============================================================
// Test: ScorePod with zero tokens (empty message)
// ============================================================
// Verifies that an empty message (totalTokens = 0) results in
// both prefix and prefill estimates short-circuit to 0.
// The score reduces to purely the queue component.
func TestConductorScorePod_EmptyMessage(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()

	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())

	pod := makeTestPod(testPodName, testNamespace)

	// Set up histogram: sum=0.2s, count=100 -> mean=0.002s = 2ms
	mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 0.2, 100.0)

	// Empty message -> totalTokens = 0
	ctx := makePrefillRoutingContext("")
	readyMap := map[string]struct{}{testPodName: {}}

	scorer, err := policy.Prepare(ctx, []*v1.Pod{pod}, readyMap)
	assert.NoError(t, err)

	conductorScorer := scorer.(*conductorScorer)
	assert.Equal(t, 0, conductorScorer.totalTokens)

	score := scorer.ScorePod(pod, 3.0, 10.0)
	assert.InDelta(t, 6.0, score, 1e-9)
}

// ============================================================
// Test: External cache change is reflected in new Prepare() calls
// ============================================================
// KEY TEST: Verifies that when the external cache values change,
// a new Prepare() call picks up the updated values.
// This validates that policy holds a reference to cache (not a snapshot),
// and each scorer gets fresh data from cache at ScorePod time.
func TestConductorScorePod_CacheUpdateReflected(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	mc := newMockMetricCache()

	policy := NewConductorPrefillPolicy(tok, pt, mc, NewConductorPrefillPolicyConfig())

	pod := makeTestPod(testPodName, testNamespace)

	// Phase 1: Initial state - avgPrefillTime = 1.0s
	mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 0.1, 100.0)

	ctx := makePrefillRoutingContext(testMessage)
	readyMap := map[string]struct{}{testPodName: {}}

	scorer1, err := policy.Prepare(ctx, []*v1.Pod{pod}, readyMap)
	assert.NoError(t, err)

	score1 := scorer1.ScorePod(pod, 5.0, 10.0)

	// Phase 2: Update cache - avgPrefillTime becomes 10.0s (10x slower)
	mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 1.0, 100.0)

	// Create a NEW scorer via Prepare (simulating a new routing request)
	scorer2, err := policy.Prepare(ctx, []*v1.Pod{pod}, readyMap)
	assert.NoError(t, err)

	score2 := scorer2.ScorePod(pod, 5.0, 10.0)

	// Score should be much higher now because avgPrefillTime increased
	// Queue component went from 5*1.0=5.0 to 5*10.0=50.0
	assert.Greater(t, score2, score1)
}

// ============================================================
// Test: ScorePod falls back to default when metric lookup fails
// ============================================================
// Covers all failure modes of getAvgPrefillTimeMs:
// 1. metric not found (GetMetricValueByPodModel returns error)
// 2. metric value is nil (cache returns nil without error)
// 3. metric exists but is not a histogram type (GetHistogramValue returns nil)
// 4. histogram exists but has zero count
// In all cases, ScorePod should not panic and should fall back to
// the estimated prefill time based on the config model.
func TestConductorScorePod_MetricFallback(t *testing.T) {
	tok := tokenizer.NewCharacterTokenizer()
	pt := prefixcacheindexer.NewPrefixHashTable()
	cfg := NewConductorPrefillPolicyConfig()

	pod := makeTestPod(testPodName, testNamespace)
	ctx := makePrefillRoutingContext(testMessage)
	readyMap := map[string]struct{}{testPodName: {}}

	// expected fallback value: prefill time for 512 tokens
	expectedFallbackMs := cfg.PrefillTimeCoeffA*math.Pow(512, cfg.PrefillTimeCoeffB) + cfg.PrefillTimeCoeffC

	tests := []struct {
		name  string
		setup func(*mockMetricCache)
	}{
		{
			name: "metric not found (error)",
			setup: func(mc *mockMetricCache) {
				// do nothing -> key not in map -> returns error
			},
		},
		{
			name: "metric value is nil (no error)",
			setup: func(mc *mockMetricCache) {
				mc.values[mc.key(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds)] = nil
			},
		},
		{
			name: "metric is not a histogram (simple value)",
			setup: func(mc *mockMetricCache) {
				mc.SetSimple(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 42.0)
			},
		},
		{
			name: "histogram with zero count",
			setup: func(mc *mockMetricCache) {
				mc.SetHistogram(testPodName, testNamespace, testModelName, metrics.RequestPrefillTimeSeconds, 0.0, 0.0)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockMetricCache()
			policy := NewConductorPrefillPolicy(tok, pt, mc, cfg)

			tt.setup(mc)

			scorer, err := policy.Prepare(ctx, []*v1.Pod{pod}, readyMap)
			assert.NoError(t, err)

			// With reqCnt=0, queue component is 0.
			// With 0 matched prefix, prefix component is 0.
			// score = 0 + 0 + estimatePrefill(totalTokens)
			// but we're testing fallback uses expectedFallbackMs for the queue component.
			// Let's use reqCnt=1 so queue component = fallback value.
			scoreWithReq := scorer.ScorePod(pod, 1.0, 10.0)

			// totalTokens = len(testMessage) = 4
			// prefix = 0 (no match)
			prefillEst := cfg.PrefillTimeCoeffA*math.Pow(float64(len(testMessage)), cfg.PrefillTimeCoeffB) + cfg.PrefillTimeCoeffC
			// queue = 1 * expectedFallbackMs
			expectedScore := expectedFallbackMs + 0 + prefillEst
			assert.InDelta(t, expectedScore, scoreWithReq, 1e-9,
				"score should use fallback prefill time when metric is unavailable")
		})
	}
}
