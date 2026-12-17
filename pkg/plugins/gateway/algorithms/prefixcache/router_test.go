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
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/internal/routingtest"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The fixtures live in internal/routingtest so the tests of the other routing packages can use
// them too. These aliases keep the test bodies in this package unchanged.
var (
	newPod               = routingtest.NewPod
	newMockPodList       = routingtest.NewMockPodList
	podsFromCache        = routingtest.PodsFromCache
	sameNamedPod         = routingtest.SameNamedPod
	defaultNamespaceKeys = routingtest.DefaultNamespaceKeys
	getReadyPods         = routingtest.ReadyPods
)

// TestMain installs the prefix-cache and preble halves of the process default table, the way the
// routing algorithm package does at startup, so a request without a profile reads the
// environment-derived knobs instead of zeros.
func TestMain(m *testing.M) {
	types.SetDefaultRoutingOverrides(&types.RoutingOverrides{
		PrefixCache: PrefixCacheEnvOverrides(),
		Preble:      PrebleEnvOverrides(),
	})
	os.Exit(m.Run())
}

func Test_PrefixCacheE2E(t *testing.T) {
	readyPods := getReadyPods()
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	podList := podsFromCache(c)

	// Create tokenizer using factory method
	tokenizerObj, err := tokenizer.NewTokenizer("character", nil)
	assert.NoError(t, err)

	prefixCacheRouter := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
		// No KV sync router, uses original implementation
	}

	const testInputStr = "abcdegfh"

	// no prefix match -> select least request pod
	input := testInputStr
	// pre_request_count: [p1: 0, p2: 0, p3: 0, p4: 0]
	// post_request_count: [p1: 0, p2: 0, p3: 0, p4: 1(abcdefgh)]
	t.Log(input)
	ctx1 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r1", "")
	p4, err := prefixCacheRouter.Route(ctx1, podList)
	assert.NoError(t, err)

	c.AddRequestCount(ctx1, ctx1.RequestID, ctx1.Model)
	t.Log(p4)

	// no prefix match -> select least request pod
	input = "wxyz"
	// pre_request_count: [p1: 0, p2: 0, p3: 0, p4: 1(abcdefgh)]
	// post_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 1(abcdefgh)]
	t.Log(input)
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r2", "")
	p3, err := prefixCacheRouter.Route(ctx2, podList)
	assert.NoError(t, err)
	assert.NotEqual(t, p4, p3)

	c.AddRequestCount(ctx2, ctx2.RequestID, ctx2.Model)
	t.Log(p3)

	// prefix match, load balanced -> select cached pod
	input = testInputStr
	// pre_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 1(abcdefgh)]
	// post_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx3 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r3", "")
	targetPod, err := prefixCacheRouter.Route(ctx3, podList)
	assert.NoError(t, err)
	assert.Equal(t, p4, targetPod)

	c.AddRequestCount(ctx3, ctx3.RequestID, ctx3.Model)
	t.Log(targetPod)

	// prefix match, load imbalanced -> select least request pod, p1 or p2 both are available
	input = "abcd"
	// pre_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0, p2: 1 (abcd), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx4 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r4", "")
	p2, err := prefixCacheRouter.Route(ctx4, podList)
	assert.NoError(t, err)
	assert.NotEqual(t, p4, p2)

	c.AddRequestCount(ctx4, ctx4.RequestID, ctx4.Model)
	t.Log(p2)

	// prefix match, load imbalanced -> selects p2 with lower prefix match
	input = "abcdefghijkl"
	// pre_request_count: [p1: 0, p2: 1 (abcd), p3: 1 (wxyz), p4: 2 (abcdefgh)]
	// post_request_count: [p1: 0, p2: 2 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx5 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r5", "")
	targetPod, err = prefixCacheRouter.Route(ctx5, podList)
	assert.NoError(t, err)
	assert.Equal(t, p2, targetPod)

	c.AddRequestCount(ctx5, ctx5.RequestID, ctx5.Model)
	t.Log(targetPod)

	// prefix match, load balanced -> selects p2 or p4
	input = "abcdefgh"
	// pre_request_count: [p1: 0, p2: 2 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0, p2: 3 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx6 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r6", "")
	targetPod, err = prefixCacheRouter.Route(ctx6, podList)
	assert.NoError(t, err)
	assert.True(t, slices.Contains([]string{p2, p4}, targetPod))
	c.AddRequestCount(ctx6, ctx6.RequestID, ctx6.Model)
	t.Log(targetPod)

	// prefix match, one cached pod severely overloaded -> stddev filter skips it,
	// selects the other prefix-cached pod within threshold (the load-imbalance gate
	// that used to force a global fallback here now lives in the load-balance router,
	// not prefix-cache; see Test_LoadBalanceRouter_LoadImbalanceGate).
	input = "abcdefgh"
	// pre_request_count: [p1: 0, p2: 3 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0 , p2: 9 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	for i := 0; i < 6; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r7-12", "")
		ctx.SetTargetPod(ctx6.TargetPod())
		c.AddRequestCount(ctx, ctx.RequestID, ctx.Model)
	}
	ctx7 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r7", "")
	targetPod, err = prefixCacheRouter.Route(ctx7, podList)
	t.Log(p2, p3, p4)
	t.Log(targetPod)
	assert.NoError(t, err)
	assert.True(t, slices.Contains([]string{p2, p4}, targetPod), "should still select a prefix-cached pod; prefix-cache no longer applies a load-imbalance gate")
}

func TestPrefixCache_ScoreAll(t *testing.T) {
	readyPods := getReadyPods()
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	podList := podsFromCache(c)

	tokenizerObj, err := tokenizer.NewTokenizer("character", nil)
	assert.NoError(t, err)

	prefixCacheRouter := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	// Make an initial request to route to p1 so that it caches the prefix
	const testInputStr2 = "abcdegfh"
	input := testInputStr2
	ctx1 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r1", "")
	_, err = prefixCacheRouter.Route(ctx1, podList)
	assert.NoError(t, err)

	// Now try ScoreAll with the same input, p1 should have higher score (or the selected pod)
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r2", "")
	scores, scored, err := prefixCacheRouter.ScoreAll(ctx2, podList)

	assert.NoError(t, err)
	assert.Equal(t, 4, len(scores))
	assert.Equal(t, 4, len(scored))

	// All should be scored
	for _, s := range scored {
		assert.True(t, s)
	}

	// At least one pod should have a score > 0 (the one that matched the prefix)
	hasPositiveScore := false
	for _, s := range scores {
		if s > 0 {
			hasPositiveScore = true
			break
		}
	}
	assert.True(t, hasPositiveScore)

	// Check polarity
	assert.Equal(t, types.PolarityMost, prefixCacheRouter.Polarity())
}

func TestNewPrefixCacheRouterWithCache(t *testing.T) {
	router, err := NewPrefixCacheRouterWithCache(cache.NewForTest())
	if err != nil || router == nil {
		t.Fatalf("NewPrefixCacheRouterWithCache() = (%v, %v)", router, err)
	}
}

func TestNewPrefixCacheRouterWithOptionsUsesInjectedIndexer(t *testing.T) {
	indexer := prefixcacheindexer.NewPrefixHashTable()
	router, err := NewPrefixCacheRouterWithOptions(cache.NewForTest(), indexer)
	if err != nil {
		t.Fatalf("NewPrefixCacheRouterWithOptions() error = %v", err)
	}
	prefixRouter, ok := router.(prefixCacheRouter)
	if !ok {
		t.Fatalf("NewPrefixCacheRouterWithOptions() returned %T, want prefixCacheRouter", router)
	}
	if prefixRouter.prefixCacheIndexer != indexer {
		t.Fatal("NewPrefixCacheRouterWithOptions() did not retain injected indexer")
	}
}

// TestPrefixCacheRouterConfiguration tests the configuration logic
func TestPrefixCacheRouterConfiguration(t *testing.T) {
	tests := []struct {
		name               string
		envVars            map[string]string
		expectKVSync       bool
		expectSyncIndexer  bool
		expectLocalIndexer bool
	}{
		{
			name: "default configuration - no KV sync",
			envVars: map[string]string{
				constants.EnvPrefixCacheUseRemoteTokenizer: "false",
				constants.EnvPrefixCacheKVEventSyncEnabled: "false",
			},
			expectKVSync:       false,
			expectSyncIndexer:  false,
			expectLocalIndexer: true,
		},
		{
			name: "KV sync enabled with remote tokenizer",
			envVars: map[string]string{
				constants.EnvPrefixCacheUseRemoteTokenizer: "true",
				constants.EnvPrefixCacheKVEventSyncEnabled: "true",
			},
			expectKVSync:       true,
			expectSyncIndexer:  true,
			expectLocalIndexer: false,
		},
		{
			name: "remote tokenizer without KV sync",
			envVars: map[string]string{
				constants.EnvPrefixCacheUseRemoteTokenizer: "true",
				constants.EnvPrefixCacheKVEventSyncEnabled: "false",
			},
			expectKVSync:       false,
			expectSyncIndexer:  false,
			expectLocalIndexer: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set environment variables
			for k, v := range tt.envVars {
				t.Setenv(k, v)
			}

			// Create mock cache
			c := cache.NewWithPodsMetricsForTest([]*v1.Pod{}, "test-model", map[string]map[string]metrics.MetricValue{})

			// Create tokenizer
			tok, err := tokenizer.NewTokenizer("character", nil)
			require.NoError(t, err)

			// Parse configuration
			useRemoteTokenizer := utils.LoadEnvBool(constants.EnvPrefixCacheUseRemoteTokenizer, false)
			kvSyncEnabled := utils.LoadEnvBool(constants.EnvPrefixCacheKVEventSyncEnabled, false)

			// Create router with test configuration
			router := prefixCacheRouter{
				cache:              c,
				tokenizer:          tok,
				prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
			}

			// Set up KV sync router if needed
			if kvSyncEnabled && useRemoteTokenizer {
				// Create mock tokenizer pool
				mockPool := &mockTokenizerPool{
					tokenizer: tok,
				}
				kvSyncRouter := &kvSyncPrefixCacheRouter{
					cache:         c,
					tokenizerPool: mockPool,
					syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
				}
				router.kvSyncRouter = kvSyncRouter
			}

			// Verify configuration
			assert.Equal(t, tt.expectKVSync, router.kvSyncRouter != nil, "KV sync router presence mismatch")

			if tt.expectSyncIndexer {
				assert.NotNil(t, router.kvSyncRouter, "KV sync router should be created")
				if router.kvSyncRouter != nil {
					assert.NotNil(t, router.kvSyncRouter.syncIndexer, "Sync indexer should be created")
				}
			} else {
				assert.Nil(t, router.kvSyncRouter, "KV sync router should be nil")
			}

			if tt.expectLocalIndexer {
				assert.NotNil(t, router.prefixCacheIndexer, "Local indexer should be created")
			}
		})
	}
}

// TestPrefixCacheRouterWithLocalIndexer tests routing with local indexer
func TestPrefixCacheRouterWithLocalIndexer(t *testing.T) {
	// Create test pods
	readyPods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod1",
				Namespace: "default",
				Labels: map[string]string{
					constants.ModelLabelName: "test-model",
				},
			},
			Status: v1.PodStatus{PodIP: "1.1.1.1"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod2",
				Namespace: "default",
				Labels: map[string]string{
					constants.ModelLabelName: "test-model",
				},
			},
			Status: v1.PodStatus{PodIP: "2.2.2.2"},
		},
	}

	// Create cache
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"test-model",
		map[string]map[string]metrics.MetricValue{
			"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"pod2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})

	// Create tokenizer
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)

	// Create router with local indexer
	router := prefixCacheRouter{
		cache:              c,
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	// Create pod list
	podList := testPodsFromCache(c)

	// Test 1: Route without any prefix cache
	ctx1 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello world", "req1", "")
	endpoint1, err := router.Route(ctx1, podList)
	assert.NoError(t, err)
	assert.NotEmpty(t, endpoint1)

	// Test 2: Route again - should use cached prefix
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello world", "req2", "")
	endpoint2, err := router.Route(ctx2, podList)
	assert.NoError(t, err)
	assert.Equal(t, endpoint1, endpoint2) // Should route to same pod
}

// TestRecordRoutingDecision tests the metric recording function
func TestRecordRoutingDecision(t *testing.T) {
	// Reset global state for testing
	prefixCacheMetrics = nil
	prefixCacheMetricsOnce = sync.Once{}

	_ = initializePrefixCacheMetrics()
	tests := []struct {
		matchPercent   int
		expectedBucket string
	}{
		{0, "0"},
		{10, "1-25"},
		{25, "1-25"},
		{30, "26-50"},
		{50, "26-50"},
		{60, "51-75"},
		{75, "51-75"},
		{80, "76-100"},
		{99, "76-100"},
		{100, "76-100"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("match_%d", tt.matchPercent), func(t *testing.T) {
			recordRoutingDecision("test-model", tt.matchPercent, true)

			// Check metric was recorded with correct bucket
			if metrics := getPrefixCacheMetrics(); metrics != nil {
				metric := &dto.Metric{}
				vec, _ := metrics.prefixCacheRoutingDecisions.MetricVec.GetMetricWith(prometheus.Labels{
					"model":                "test-model",
					"match_percent_bucket": tt.expectedBucket,
					"using_kv_sync":        "true",
				})
				_ = vec.Write(metric)
				assert.Greater(t, metric.Counter.GetValue(), float64(0))
			}
		})
	}
}

// Mock remote tokenizer for testing
type mockRemoteTokenizer struct {
	tokenizer.Tokenizer
	failTokenize bool
}

func (m *mockRemoteTokenizer) TokenizeInputText(text string) ([]byte, error) {
	if m.failTokenize {
		return nil, fmt.Errorf("mock tokenizer error")
	}
	// Simple mock tokenization
	return []byte(text), nil
}

// The mock stands in for the engine's remote tokenizer, so KV-sync routing uses its tokens.
func (m *mockRemoteTokenizer) TokenizeWithOptions(context.Context, tokenizer.TokenizeInput) (*tokenizer.TokenizeResult, error) {
	return nil, fmt.Errorf("mock tokenizer does not apply chat templates")
}

func (m *mockRemoteTokenizer) Detokenize(context.Context, []int) (string, error) {
	return "", fmt.Errorf("mock tokenizer does not detokenize")
}

// mockTokenizerPool is a mock implementation of TokenizerPool for testing
type mockTokenizerPool struct {
	tokenizer tokenizer.Tokenizer
}

func (m *mockTokenizerPool) GetTokenizer(model string, pods []*v1.Pod) tokenizer.Tokenizer {
	return m.tokenizer
}

func (m *mockTokenizerPool) Close() error {
	return nil
}

// TestPrefixCacheRouterEdgeCases tests edge cases and error scenarios
func TestPrefixCacheRouterEdgeCases(t *testing.T) {
	tests := []struct {
		name          string
		setupRouter   func() prefixCacheRouter
		setupPods     func() ([]*v1.Pod, *cache.Store)
		inputText     string
		expectError   bool
		errorContains string
	}{
		{
			name: "empty pod list",
			setupRouter: func() prefixCacheRouter {
				c := cache.NewWithPodsMetricsForTest([]*v1.Pod{}, "test-model", map[string]map[string]metrics.MetricValue{})
				tok, _ := tokenizer.NewTokenizer("character", nil)

				// Create mock tokenizer pool
				mockPool := &mockTokenizerPool{
					tokenizer: tok,
				}

				kvSyncRouter := &kvSyncPrefixCacheRouter{
					cache:         c,
					tokenizerPool: mockPool,
					syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
				}

				return prefixCacheRouter{
					cache:              c,
					tokenizer:          tok,
					prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
					kvSyncRouter:       kvSyncRouter, // Use KV sync path to test error handling
				}
			},
			setupPods: func() ([]*v1.Pod, *cache.Store) {
				c := cache.NewWithPodsMetricsForTest([]*v1.Pod{}, "test-model", map[string]map[string]metrics.MetricValue{})
				return []*v1.Pod{}, c
			},
			inputText:     "test",
			expectError:   true,
			errorContains: "no ready pods available for routing",
		},
		{
			name: "nil sync indexer with KV sync enabled and fallback disabled",
			setupRouter: func() prefixCacheRouter {
				readyPods := []*v1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod1",
							Namespace: "default",
						},
						Status: v1.PodStatus{PodIP: "1.1.1.1"},
					},
				}
				c := cache.NewWithPodsMetricsForTest(readyPods, "test-model", map[string]map[string]metrics.MetricValue{
					"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
				})
				tok, _ := tokenizer.NewTokenizer("character", nil)
				// Create mock tokenizer pool
				mockPool := &mockTokenizerPool{
					tokenizer: tok,
				}
				kvSyncRouter := &kvSyncPrefixCacheRouter{
					cache:         c,
					tokenizerPool: mockPool,
					syncIndexer:   nil, // nil indexer to test error
				}

				return prefixCacheRouter{
					cache:              c,
					tokenizer:          tok,
					prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
					kvSyncRouter:       kvSyncRouter,
				}
			},
			setupPods: func() ([]*v1.Pod, *cache.Store) {
				readyPods := []*v1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod1",
							Namespace: "default",
						},
						Status: v1.PodStatus{PodIP: "1.1.1.1"},
					},
				}
				c := cache.NewWithPodsMetricsForTest(readyPods, "test-model", map[string]map[string]metrics.MetricValue{
					"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
				})
				return readyPods, c
			},
			inputText:     "test",
			expectError:   true,
			errorContains: "sync indexer not available",
		},
		{
			name: "tokenizer error",
			setupRouter: func() prefixCacheRouter {
				readyPods := []*v1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod1",
							Namespace: "default",
						},
						Status: v1.PodStatus{PodIP: "1.1.1.1"},
					},
				}
				c := cache.NewWithPodsMetricsForTest(readyPods, "test-model", map[string]map[string]metrics.MetricValue{
					"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
				})
				mockTok := &mockRemoteTokenizer{
					failTokenize: true,
				}
				return prefixCacheRouter{
					cache:              c,
					tokenizer:          mockTok,
					prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
					// No KV sync router, so uses original path which should fail on tokenizer
				}
			},
			setupPods: func() ([]*v1.Pod, *cache.Store) {
				readyPods := []*v1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod1",
							Namespace: "default",
						},
						Status: v1.PodStatus{PodIP: "1.1.1.1"},
					},
				}
				c := cache.NewWithPodsMetricsForTest(readyPods, "test-model", map[string]map[string]metrics.MetricValue{
					"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
				})
				return readyPods, c
			},
			inputText:     "test",
			expectError:   true,
			errorContains: "mock tokenizer error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := tt.setupRouter()
			_, c := tt.setupPods()
			podList := testPodsFromCache(c)

			ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", tt.inputText, "req1", "")
			_, err := router.Route(ctx, podList)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestPrefixCacheRouterModelExtraction tests model name extraction from pods
func TestPrefixCacheRouterModelExtraction(t *testing.T) {
	// Create pods with model labels
	readyPods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod1",
				Namespace: "default",
				Labels: map[string]string{
					constants.ModelLabelName: "llama-2-7b",
				},
			},
			Status: v1.PodStatus{PodIP: "1.1.1.1"},
		},
	}

	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"llama-2-7b", // Use the same model as the pod label
		map[string]map[string]metrics.MetricValue{
			"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})

	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)

	router := prefixCacheRouter{
		cache:              c,
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
		// No KV sync router for model extraction test
	}

	podList := testPodsFromCache(c)

	// Route with empty model in context
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "", "test", "req1", "")
	endpoint, err := router.Route(ctx, podList)
	assert.NoError(t, err)
	assert.NotEmpty(t, endpoint)
}

// TestPrefixCacheRouterConcurrency tests concurrent routing
func TestPrefixCacheRouterConcurrency(t *testing.T) {
	// Create test pods
	readyPods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod1",
				Namespace: "default",
			},
			Status: v1.PodStatus{PodIP: "1.1.1.1"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod2",
				Namespace: "default",
			},
			Status: v1.PodStatus{PodIP: "2.2.2.2"},
		},
	}

	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"test-model",
		map[string]map[string]metrics.MetricValue{
			"pod1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"pod2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})

	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)

	// Test with both indexer types
	indexerTypes := []struct {
		name      string
		useKVSync bool
	}{
		{"local indexer", false},
		{"sync indexer", true},
	}

	for _, it := range indexerTypes {
		t.Run(it.name, func(t *testing.T) {
			router := prefixCacheRouter{
				cache:              c,
				tokenizer:          tok,
				prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
			}

			if it.useKVSync {
				// Create mock tokenizer pool
				mockPool := &mockTokenizerPool{
					tokenizer: tok,
				}
				kvSyncRouter := &kvSyncPrefixCacheRouter{
					cache:         c,
					tokenizerPool: mockPool,
					syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
				}
				router.kvSyncRouter = kvSyncRouter
			}

			podList := testPodsFromCache(c)

			// Run concurrent routing
			numGoroutines := 10
			errChan := make(chan error, numGoroutines)

			for i := 0; i < numGoroutines; i++ {
				go func(id int) {
					ctx := types.NewRoutingContext(
						context.Background(),
						RouterPrefixCache,
						"test-model",
						fmt.Sprintf("test message %d", id),
						fmt.Sprintf("req%d", id),
						"")
					_, err := router.Route(ctx, podList)
					errChan <- err
				}(i)
			}

			// Check all goroutines completed without error
			for i := 0; i < numGoroutines; i++ {
				err := <-errChan
				assert.NoError(t, err)
			}
		})
	}
}

// Helper function to convert cache.Store to PodList
func testPodsFromCache(c *cache.Store) types.PodList {
	return &utils.PodArray{Pods: c.ListPods()}
}

// runningReadCounter counts the running-request reads that reach the cache.
type runningReadCounter struct {
	cache.Cache
	reads int
}

func (c *runningReadCounter) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	c.reads++
	return c.Cache.GetPodsRunningRequests(pods)
}

// Inside a routing decision, both prefix-cache routes (the local indexer and KV sync) answer
// their load check from the counts an earlier reader of the decision (e.g. the gateway's
// load-imbalance gate) already read, instead of reading them again.
func TestPrefixCacheRoute_SharesDecisionRead(t *testing.T) {
	pods := make([]*v1.Pod, 3)
	podMetrics := map[string]map[string]metrics.MetricValue{}
	for i := range pods {
		name := fmt.Sprintf("pod%d", i)
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{constants.ModelLabelName: "test-model"}},
			Status:     v1.PodStatus{PodIP: fmt.Sprintf("1.1.1.%d", i+1)},
		}
		podMetrics[name] = map[string]metrics.MetricValue{metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}}
	}
	store := cache.NewWithPodsMetricsForTest(pods, "test-model", podMetrics)
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)

	routers := map[string]func(c cache.Cache) prefixCacheRouter{
		"local indexer": func(c cache.Cache) prefixCacheRouter {
			return prefixCacheRouter{cache: c, tokenizer: tok, prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable()}
		},
		"kv sync": func(c cache.Cache) prefixCacheRouter {
			return prefixCacheRouter{
				cache:              c,
				tokenizer:          tok,
				prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
				kvSyncRouter: &kvSyncPrefixCacheRouter{
					cache:         c,
					tokenizerPool: &mockTokenizerPool{tokenizer: tok},
					syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
				},
			}
		},
	}
	for name, newRouter := range routers {
		t.Run(name, func(t *testing.T) {
			counter := &runningReadCounter{Cache: store}
			router := newRouter(counter)
			ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello world", "req-"+name, "")
			t.Cleanup(ctx.Delete)
			ctx.StartRunningRequestsSnapshot()
			podList := testPodsFromCache(store)

			_, err := ctx.RunningRequests(podList.All(), counter.GetPodsRunningRequests)
			require.NoError(t, err)
			_, err = router.Route(ctx, podList)
			require.NoError(t, err)
			assert.Equal(t, 1, counter.reads, "the route reuses the decision's read")
		})
	}
}

// matchedPods returns the pods the router's index holds the prompt on.
func matchedPods(t *testing.T, r *prefixCacheRouter, pods types.PodList, model, prompt string) map[string]int {
	t.Helper()
	ready := map[string]struct{}{}
	for _, pod := range pods.All() {
		ready[utils.GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
	}
	if r.kvSyncRouter != nil {
		matched, _ := r.kvSyncRouter.syncIndexer.MatchPrefix(model, -1, []byte(prompt), ready)
		return matched
	}
	matched, _ := r.prefixCacheIndexer.MatchPrefix([]byte(prompt), model, ready)
	return matched
}

// A request its target pod has no room for is rejected by the gateway's requestsInflight
// cap. Indexing its prompt on that pod first left an entry for a prompt the pod never
// received, and the next requests with the same prefix were routed to it for a cache hit
// that is not there. The router has to admit its target before it indexes the prompt.
func TestPrefixCacheRouteIndexesOnlyAdmittedTarget(t *testing.T) {
	const prompt = "a prompt long enough to fill several prefix blocks"
	for _, kvSync := range []bool{false, true} {
		mode := "local-index"
		if kvSync {
			mode = "kv-sync"
		}
		t.Run(mode+"/rejected", func(t *testing.T) {
			r, pods := newPrefixContextRouter(t, engineTokenizer{tokenizer.NewCharacterTokenizer()}, kvSync)
			ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", prompt, "rejected", "")
			t.Cleanup(ctx.Delete)
			var admitted []string
			ctx.SetTargetAdmitter(func(pod *v1.Pod) error {
				admitted = append(admitted, pod.Name)
				return types.ErrTargetReplicaInflightExceeded
			})

			_, err := r.Route(ctx, pods)
			require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
			assert.Len(t, admitted, 1)
			assert.Empty(t, matchedPods(t, r, pods, "test-model", prompt), "a rejected request must not be indexed on any pod")
		})
		t.Run(mode+"/admitted", func(t *testing.T) {
			r, pods := newPrefixContextRouter(t, engineTokenizer{tokenizer.NewCharacterTokenizer()}, kvSync)
			ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", prompt, "admitted", "")
			t.Cleanup(ctx.Delete)
			ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

			_, err := r.Route(ctx, pods)
			require.NoError(t, err)
			target := utils.GeneratePodKey(ctx.TargetPod().Namespace, ctx.TargetPod().Name)
			assert.Equal(t, 100, matchedPods(t, r, pods, "test-model", prompt)[target])
		})
	}
}
