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
	"flag"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// MockPodList implements types.PodList for testing
type MockPodList struct {
	pods []*v1.Pod
}

func (m *MockPodList) Len() int {
	return len(m.pods)
}

func (m *MockPodList) All() []*v1.Pod {
	return m.pods
}

func (m *MockPodList) Indexes() []string {
	return []string{}
}

func (m *MockPodList) ListByIndex(index string) []*v1.Pod {
	return m.pods
}

func (m *MockPodList) ListPortsForPod() map[string][]int {
	return nil
}

func createTestRoutingContext(model, message, requestID string) *types.RoutingContext {
	ctx := context.Background()
	return types.NewRoutingContext(ctx, RouterPrefixCachePreble, model, message, requestID, "")
}

func newTestRouter(t testing.TB, cacheSize int, metricCache cache.Cache) *prefixCachePrebleRouter {
	if metricCache == nil {
		metricCache = cache.NewForTest()
	}
	router := &prefixCachePrebleRouter{
		cache:       prefixcacheindexer.NewLPRadixCache(cacheSize),
		metricCache: metricCache,
		histogram: &SlidingWindowHistogram{
			windowDuration:             slidingWindowPeriod,
			histogram:                  make(map[*prefixcacheindexer.TreeNode]int),
			nodeToCount:                make(map[*prefixcacheindexer.TreeNode]int),
			hitTokens:                  make(map[*prefixcacheindexer.TreeNode]int),
			promptTokens:               make(map[*prefixcacheindexer.TreeNode]int),
			decodingSize:               make(map[*prefixcacheindexer.TreeNode]int),
			timestamps:                 []histogramEntry{},
			numPods:                    0,
			podAllocations:             make(map[*prefixcacheindexer.TreeNode]map[int]bool),
			currentDecodeLengthsPerPod: make(map[string]int),
			avgTimePerTokenPerPod:      make(map[string][]float64),
		},
		numPods:        0,
		podAllocations: make(map[*prefixcacheindexer.TreeNode]map[int]bool),
	}
	t.Cleanup(router.stopEvictionLoop)
	return router
}

func TestPrefixCachePrebleRouterRouting(t *testing.T) {
	tests := []struct {
		name           string
		setupRouter    func(testing.TB) *prefixCachePrebleRouter
		setupContext   func() *types.RoutingContext
		setupPodList   func() types.PodList
		expectedError  bool
		validateResult func(t *testing.T, router *prefixCachePrebleRouter, ctx *types.RoutingContext, selectedPod string)
	}{
		{
			name: "cost_model_routing_with_different_costs",
			setupRouter: func(t testing.TB) *prefixCachePrebleRouter {
				router := newTestRouter(t, 2, nil)

				// Create historical data to generate cost differences
				tokens1, _ := utils.TokenizeInputText("Historical request one")
				node1, _, _ := router.cache.AddPrefix(tokens1, "test-model", "")
				node1.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-1"), time.Now())

				tokens2, _ := utils.TokenizeInputText("Historical request two")
				node2, _, _ := router.cache.AddPrefix(tokens2, "test-model", "")
				node2.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-2"), time.Now())

				// Set up histogram with cost differences
				router.histogram.histogram[node1] = 100
				router.histogram.nodeToCount[node1] = 3
				router.histogram.decodingSize[node1] = 100
				router.histogram.hitTokens[node1] = 50
				router.histogram.promptTokens[node1] = 100

				router.histogram.histogram[node2] = 50
				router.histogram.nodeToCount[node2] = 1
				router.histogram.decodingSize[node2] = 30
				router.histogram.hitTokens[node2] = 25
				router.histogram.promptTokens[node2] = 50

				// Set different decode lengths and time per token
				router.histogram.currentDecodeLengthsPerPod[prebleTestPodKey("pod-1")] = 300
				router.histogram.currentDecodeLengthsPerPod[prebleTestPodKey("pod-2")] = 50

				router.histogram.avgTimePerTokenPerPod[prebleTestPodKey("pod-1")] = []float64{0.3, 0.4, 0.5}
				router.histogram.avgTimePerTokenPerPod[prebleTestPodKey("pod-2")] = []float64{0.1, 0.12, 0.15}

				return router
			},
			setupContext: func() *types.RoutingContext {
				// New request that won't match existing prefixes (low match ratio)
				return createTestRoutingContext("test-model", "Completely different new request", "req-cost-test")
			},
			setupPodList: func() types.PodList {
				pods := []*v1.Pod{
					newPod("pod-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				}
				return &MockPodList{pods: pods}
			},
			expectedError: false,
			validateResult: func(t *testing.T, router *prefixCachePrebleRouter, ctx *types.RoutingContext, selectedPod string) {
				if ctx.TargetPod() == nil {
					t.Error("Expected target pod to be set")
					return
				}

				t.Logf("Selected pod: %s", ctx.TargetPod().Name)

				// For cost model routing, we expect a pod to be selected
				// The specific cost values may change due to route execution side effects
				// What's important is that the routing logic worked and selected a pod
			},
		},
		{
			name: "prefix_cache_routing_with_matching_prefix",
			setupRouter: func(t testing.TB) *prefixCachePrebleRouter {
				router := newTestRouter(t, 3, nil)

				// Pre-populate cache with the exact prefix that the test request will use
				// This ensures the AddPrefix call in Route() will find the existing node
				testTokens, _ := utils.TokenizeInputText("Hello world shared content extra")
				node, _, _ := router.cache.AddPrefix(testTokens, "test-model", "")
				// Associate specific pods with this cached prefix
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-1"), time.Now())
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-3"), time.Now())

				// Set up histogram data
				router.histogram.histogram[node] = len(testTokens)
				router.histogram.nodeToCount[node] = 2
				router.histogram.decodingSize[node] = 45
				router.histogram.hitTokens[node] = len(testTokens) - 1
				router.histogram.promptTokens[node] = len(testTokens)

				return router
			},
			setupContext: func() *types.RoutingContext {
				// Request that exactly matches the cached prefix
				return createTestRoutingContext("test-model", "Hello world shared content extra", "req-prefix-test")
			},
			setupPodList: func() types.PodList {
				pods := []*v1.Pod{
					newPod("pod-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}), // Not in cache
					newPod("pod-3", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				}
				return &MockPodList{pods: pods}
			},
			expectedError: false,
			validateResult: func(t *testing.T, router *prefixCachePrebleRouter, ctx *types.RoutingContext, selectedPod string) {
				if ctx.TargetPod() == nil {
					t.Error("Expected target pod to be set")
					return
				}

				selectedPodName := ctx.TargetPod().Name
				t.Logf("Selected pod: %s", selectedPodName)

				// Verify that one of the pods with cached prefix was selected
				if selectedPodName != "pod-1" && selectedPodName != "pod-3" {
					t.Errorf("Expected pod-1 or pod-3 (pods with cached prefix) to be selected, got %s", selectedPodName)
				}
			},
		},
		{
			name: "no_pods_available_error",
			setupRouter: func(t testing.TB) *prefixCachePrebleRouter {
				return newTestRouter(t, 4, nil)
			},
			setupContext: func() *types.RoutingContext {
				return createTestRoutingContext("test-model", "Any request", "req-no-pods")
			},
			setupPodList: func() types.PodList {
				return &MockPodList{pods: []*v1.Pod{}} // Empty pod list
			},
			expectedError: true,
			validateResult: func(t *testing.T, router *prefixCachePrebleRouter, ctx *types.RoutingContext, selectedPod string) {
				// Error case - no validation needed
			},
		},
		{
			// Preble no longer applies a load-imbalance gate itself (that now lives solely in
			// the load-balance router; see Test_LoadBalanceRouter_LoadImbalanceGate). Even with
			// a severe running-request skew across cache-holding pods, Preble's own cost model
			// must still be free to select any of them.
			name: "severe_running_request_skew_does_not_restrict_candidates",
			setupRouter: func(t testing.TB) *prefixCachePrebleRouter {
				pods := []*v1.Pod{
					newPod("pod-light-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-light-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-busy-1", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-busy-2", "10.0.0.4", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				}
				// light pods: 1 running request each, busy pods: 10 running requests each
				// diff = 9, which would have exceeded the old default gate threshold of 8
				metricCache := cache.NewWithPodsMetricsForTest(
					pods,
					"test-model",
					map[string]map[string]metrics.MetricValue{
						"pod-light-1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
						"pod-light-2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
						"pod-busy-1":  {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}},
						"pod-busy-2":  {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 10}},
					})

				router := newTestRouter(t, 4, metricCache)

				// Populate prefix cache with a request that has prefix matches on all pods
				tokens, _ := utils.TokenizeInputText("shared prefix content")
				node, _, _ := router.cache.AddPrefix(tokens, "test-model", "")
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-light-1"), time.Now())
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-light-2"), time.Now())
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-busy-1"), time.Now())
				node.AddOrUpdatePodForModel("test-model", prebleTestPodKey("pod-busy-2"), time.Now())

				// Setup histogram data for all pods
				router.histogram.histogram[node] = len(tokens)
				router.histogram.nodeToCount[node] = 4
				router.histogram.decodingSize[node] = 45
				router.histogram.hitTokens[node] = len(tokens) - 1
				router.histogram.promptTokens[node] = len(tokens)

				return router
			},
			setupContext: func() *types.RoutingContext {
				return createTestRoutingContext("test-model", "shared prefix content", "req-imbalance-test")
			},
			setupPodList: func() types.PodList {
				pods := []*v1.Pod{
					newPod("pod-light-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-light-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-busy-1", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"}),
					newPod("pod-busy-2", "10.0.0.4", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				}
				return &MockPodList{pods: pods}
			},
			expectedError: false,
			validateResult: func(t *testing.T, router *prefixCachePrebleRouter, ctx *types.RoutingContext, selectedPod string) {
				if ctx.TargetPod() == nil {
					t.Error("Expected target pod to be set")
					return
				}

				selectedPodName := ctx.TargetPod().Name
				t.Logf("Selected pod: %s", selectedPodName)

				// All four pods are valid candidates; Preble must not silently drop the busy
				// ones from consideration the way the old shared load-imbalance gate did.
				validNames := []string{"pod-light-1", "pod-light-2", "pod-busy-1", "pod-busy-2"}
				found := false
				for _, name := range validNames {
					if selectedPodName == name {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Expected one of %v, got %s", validNames, selectedPodName)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := tt.setupRouter(t)
			ctx := tt.setupContext()
			podList := tt.setupPodList()

			result, err := router.Route(ctx, podList)

			if tt.expectedError {
				if err == nil {
					t.Error("Expected error but got none")
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			if result == "" {
				t.Error("Expected non-empty result")
			}

			if tt.validateResult != nil {
				tt.validateResult(t, router, ctx, result)
			}
		})
	}
}

func TestPrefixCachePrebleRouterScoreAllHandlesEmptyInput(t *testing.T) {
	router := newTestRouter(t, 2, nil)
	podList := &MockPodList{pods: []*v1.Pod{
		newPod("pod-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("pod-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}}
	ctx := createTestRoutingContext("test-model", "", "req-empty-input")

	scores, scored, err := router.ScoreAll(ctx, podList)
	if err != nil {
		t.Fatalf("ScoreAll returned unexpected error for empty input: %v", err)
	}
	if len(scores) != podList.Len() || len(scored) != podList.Len() {
		t.Fatalf("expected %d scores and scored flags, got %d and %d", podList.Len(), len(scores), len(scored))
	}
	for i := range scored {
		if !scored[i] {
			t.Fatalf("expected pod %d to remain scored for empty input", i)
		}
		if scores[i] != 0 {
			t.Fatalf("expected zero score for empty input, got %v", scores[i])
		}
	}
}

func TestPrefixCachePrebleRouterScoreAllDoesNotMutateCache(t *testing.T) {
	router := newTestRouter(t, 2, nil)
	seedTokens, err := utils.TokenizeInputText("shared prefix")
	if err != nil {
		t.Fatalf("failed to tokenize seed text: %v", err)
	}
	node, _, _ := router.cache.AddPrefix(seedTokens, "test-model", prebleTestPodKey("pod-1"))
	beforeNodeCount := len(router.cache.GetAllNodes())
	beforeLastAccess := node.GetLastAccess()

	ctx := createTestRoutingContext("test-model", "shared prefix with uncached suffix", "req-score-readonly")
	podList := &MockPodList{pods: []*v1.Pod{
		newPod("pod-1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("pod-2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}}

	_, _, err = router.ScoreAll(ctx, podList)
	if err != nil {
		t.Fatalf("ScoreAll returned unexpected error: %v", err)
	}

	if got := len(router.cache.GetAllNodes()); got != beforeNodeCount {
		t.Fatalf("expected ScoreAll to keep node count %d, got %d", beforeNodeCount, got)
	}
	if got := node.GetLastAccess(); !got.Equal(beforeLastAccess) {
		t.Fatalf("expected ScoreAll not to update lastAccess, before=%v after=%v", beforeLastAccess, got)
	}
}

func TestPrebleConcurrentSplit(t *testing.T) {
	pod := newPod("pod-a", "192.0.2.1", true, nil)
	mc := cache.NewForTest()
	cache.InitWithPods(mc, []*v1.Pod{pod}, "m")
	r := newTestRouter(t, 1, mc)
	pods := newMockPodList([]*v1.Pod{pod}, nil)

	for i := range 50 {
		done := make(chan error, 2)
		for _, suffix := range []string{"A", "B"} {
			prompt := fmt.Sprintf("%d %s %s", i, prebleSharedPrompt, suffix)
			ctx := createTestRoutingContext("m", prompt, fmt.Sprintf("%d-%s", i, suffix))
			t.Cleanup(ctx.Delete)
			go func() { done <- r.PostRouteUpdate(ctx, pods, pod) }()
		}
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	}
	r.stopEvictionLoop()
	require.Len(t, r.histogram.timestamps, 100)
}

func TestPrebleHitTokensAcrossSplit(t *testing.T) {
	r := newTestRouter(t, 1, nil)
	h := r.histogram
	h.windowDuration = time.Minute
	now := time.Now()
	prompt := []int{1, 2, 3, 4}
	node, nodeTokens := r.cache.AddPrefixWithNodeLength(prompt, "m", "ns/pod")

	// A second request splits the leaf before the first records its hits.
	r.cache.AddPrefix([]int{1, 2, 3, 5}, "m", "ns/pod")
	h.update(now, node, nodeTokens, "ns/pod", 16)
	assert.Zero(t, h.hitTokens[node])

	reused, reusedTokens := r.cache.AddPrefixWithNodeLength(prompt, "m", "ns/pod")
	require.Same(t, node, reused)
	h.update(now.Add(30*time.Second), reused, reusedTokens, "ns/pod", 16)
	assert.Equal(t, 3, h.hitTokens[node])
	assert.Equal(t, 8, h.promptTokens[node])

	h.removeOldEntries(now.Add(65 * time.Second))
	assert.Equal(t, 3, h.hitTokens[node])
	assert.Equal(t, 4, h.promptTokens[node])
}

func TestSlidingWindowHistogramDropsExpiredAndEvictedNodes(t *testing.T) {
	setup := func(t testing.TB) (*SlidingWindowHistogram, *prefixcacheindexer.TreeNode, time.Time) {
		router := newTestRouter(t, 1, nil)
		node, nodeTokens := router.cache.AddPrefixWithNodeLength([]int{1, 2, 3}, "test-model", prebleTestPodKey("pod-1"))
		now := time.Now()
		router.histogram.update(now, node, nodeTokens, prebleTestPodKey("pod-1"), 16)
		return router.histogram, node, now
	}

	t.Run("expired", func(t *testing.T) {
		h, node, now := setup(t)
		h.removeOldEntries(now.Add(slidingWindowPeriod + time.Second))
		requireNodeDropped(t, h, node)
	})

	t.Run("evicted", func(t *testing.T) {
		h, node, _ := setup(t)
		h.removeEvictedNodes([]*prefixcacheindexer.TreeNode{node})
		requireNodeDropped(t, h, node)
	})
}

// requireNodeDropped fails if any map of h that is keyed by tree node still has
// an entry for node.
func requireNodeDropped(t *testing.T, h *SlidingWindowHistogram, node *prefixcacheindexer.TreeNode) {
	t.Helper()
	nodeType := reflect.TypeOf(node)
	v := reflect.ValueOf(h).Elem()
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if field.Kind() != reflect.Map || field.Type().Key() != nodeType {
			continue
		}
		if field.MapIndex(reflect.ValueOf(node)).IsValid() {
			t.Errorf("%s still has an entry for the node", v.Type().Field(i).Name)
		}
	}
}

// prebleTestPodKey returns the pod key the router stores for a pod built by newPod,
// which has no namespace.
func prebleTestPodKey(name string) string {
	return utils.GeneratePodKey("", name)
}

// TestPreble_SameNamedPodsInTwoNamespaces checks that a prefix routed to one pod is
// not credited to a same-named pod in another namespace.
func TestPreble_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPod("team-a", "10.0.0.1")
	teamB := sameNamedPod("team-b", "10.0.0.2")
	// team-b is listed last, so resolving the cached pod by name alone would pick it.
	podList := &MockPodList{pods: []*v1.Pod{teamA, teamB}}
	mc := cache.NewForTest()
	cache.InitWithPods(mc, []*v1.Pod{teamA, teamB}, "test-model")
	router := newTestRouter(t, 2, mc)

	const message = "Hello world shared content extra"
	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("test-model", message, "seed"), podList, teamA))

	_, scored, err := router.ScoreAll(createTestRoutingContext("test-model", message, "score"), podList)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, scored, "only team-a/worker-0 holds the prefix")

	ctx := createTestRoutingContext("test-model", message, "route")
	_, err = router.Route(ctx, podList)
	require.NoError(t, err)
	require.NotNil(t, ctx.TargetPod())
	assert.Equal(t, "team-a", ctx.TargetPod().Namespace, "the request must go to the pod that holds the prefix")
}

func TestPrebleDecodingLengthKnobReachesTheHistogram(t *testing.T) {
	router := newTestRouter(t, 1024, nil)
	router.stopEvictionLoop()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "preble-1", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	podList := &MockPodList{pods: []*v1.Pod{pod}}

	profiled := createTestRoutingContext("model", "hello world", "req-preble-overrides")
	profiled.SetRoutingOverrides(&types.RoutingOverrides{Preble: types.PrebleOverrides{DecodingLength: 32}})
	require.NoError(t, router.PostRouteUpdate(profiled, podList, pod))
	assert.Equal(t, 32, router.histogram.currentDecodeLengthsPerPod[utils.GeneratePodKey(pod.Namespace, pod.Name)])

	plain := createTestRoutingContext("model", "hello world", "req-preble-default")
	require.NoError(t, router.PostRouteUpdate(plain, podList, pod))
	assert.Equal(t, 32+decodingLength, router.histogram.currentDecodeLengthsPerPod[utils.GeneratePodKey(pod.Namespace, pod.Name)], "a request without the knob keeps the process default")
}

const prebleSharedPrompt = "You are a helpful assistant. Summarize the attached quarterly report in detail."

// TestPreble_NarrowedCandidatesKeepCachedPrefixes checks that a request routed among a
// subset of the pods does not erase what the other pods have cached. The gateway
// narrows candidates per request (load-imbalance gate, in-flight cap, external-filter
// header) and passes a single remaining candidate straight to PostRouteUpdate.
func TestPreble_NarrowedCandidatesKeepCachedPrefixes(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	both := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router := newTestRouter(t, 2, cache.NewWithPodsMetricsForTest([]*v1.Pod{podA, podB}, "m", nil))

	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prebleSharedPrompt, "seed"), both, podB))

	// pod-b is hot, so the gate left only pod-a for this request.
	onlyA := newMockPodList([]*v1.Pod{podA}, nil)
	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", "an unrelated prompt", "narrowed"), onlyA, podA))

	_, scored, err := router.ScoreAll(createTestRoutingContext("m", prebleSharedPrompt, "score"), both)
	require.NoError(t, err)
	assert.Equal(t, []bool{false, true}, scored, "pod-b still holds the shared prefix")
}

// TestPreble_OtherModelKeepsCachedPrefixes checks that a request for one model does not
// erase the cached prefixes of another model's pods. One router serves every model.
func TestPreble_OtherModelKeepsCachedPrefixes(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	podC := newPod("pod-c", "10.0.0.3", true, nil)
	metricCache := cache.InitWithPods(cache.InitWithPods(cache.NewForTest(), []*v1.Pod{podA}, "m1"), []*v1.Pod{podB, podC}, "m2")
	router := newTestRouter(t, 3, metricCache)
	m2Pods := newMockPodList([]*v1.Pod{podB, podC}, nil)

	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m2", prebleSharedPrompt, "seed"), m2Pods, podB))

	ctx := createTestRoutingContext("m1", "a prompt for the other model", "m1")
	_, err := router.Route(ctx, newMockPodList([]*v1.Pod{podA}, nil))
	require.NoError(t, err)

	_, scored, err := router.ScoreAll(createTestRoutingContext("m2", prebleSharedPrompt, "score"), m2Pods)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, scored, "pod-b still holds the m2 prefix")
}

// TestPreble_SyncPodSetDropsRemovedPods checks that pods leaving the metric cache are
// dropped from the prefix tree, and that pods still present are kept.
func TestPreble_SyncPodSetDropsRemovedPods(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	both := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router := newTestRouter(t, 2, cache.NewWithPodsMetricsForTest([]*v1.Pod{podA, podB}, "m", nil))
	router.stopEvictionLoop()

	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prebleSharedPrompt, "seed"), both, podB))
	router.maintain()
	assert.Equal(t, []string{prebleTestPodKey("pod-b")}, cachedPodKeys(t, router, "m", prebleSharedPrompt),
		"pod-b still exists, so it keeps its prefix")

	// pod-b is deleted.
	router.metricCache = cache.NewWithPodsMetricsForTest([]*v1.Pod{podA}, "m", nil)
	router.maintain()
	assert.Empty(t, cachedPodKeys(t, router, "m", prebleSharedPrompt), "pod-b's prefix is dropped once it is gone")
}

// TestPreble_SyncPodSetDropsRemovedHistory checks that dropping a departed pod
// also removes its sliding-window entries for nodes that no longer have a valid
// pod. The aggregates must stay equal to the sum of the timestamps that remain.
func TestPreble_SyncPodSetDropsRemovedHistory(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	both := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router := newTestRouter(t, 2, cache.NewWithPodsMetricsForTest([]*v1.Pod{podA, podB}, "m", nil))
	router.stopEvictionLoop()

	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prebleSharedPrompt, "seed"), both, podB))
	tokens, err := utils.TokenizeInputText(prebleSharedPrompt)
	require.NoError(t, err)
	node, _ := router.cache.MatchPrefixNodeReadOnly(tokens)
	require.NotNil(t, node)
	require.NotZero(t, router.histogram.nodeToCount[node])

	// pod-b is deleted. The node keeps no valid pod afterwards, so its
	// timestamps are dropped and the aggregates must be decremented with them.
	router.metricCache = cache.NewWithPodsMetricsForTest([]*v1.Pod{podA}, "m", nil)
	router.maintain()

	requireNodeDropped(t, router.histogram, node)
}

// TestPreble_RemovedPodHistoryDoesNotDoubleCount checks that a node reused by a
// surviving pod does not keep the departed pod's aggregates on top of the new
// request's entry.
func TestPreble_RemovedPodHistoryDoesNotDoubleCount(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	both := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router := newTestRouter(t, 2, cache.NewWithPodsMetricsForTest([]*v1.Pod{podA, podB}, "m", nil))
	router.stopEvictionLoop()

	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prebleSharedPrompt, "seed"), both, podB))
	router.metricCache = cache.NewWithPodsMetricsForTest([]*v1.Pod{podA}, "m", nil)
	router.maintain()

	// The same prefix is served by pod-a after pod-b leaves.
	onlyA := newMockPodList([]*v1.Pod{podA}, nil)
	require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prebleSharedPrompt, "reuse"), onlyA, podA))

	tokens, err := utils.TokenizeInputText(prebleSharedPrompt)
	require.NoError(t, err)
	node, _ := router.cache.MatchPrefixNodeReadOnly(tokens)
	require.NotNil(t, node)
	assert.Equal(t, 1, router.histogram.nodeToCount[node],
		"only the surviving request should count toward pod-a")
}

// TestPreble_SharedPrefixCostIsSplitAcrossPods checks that a prefix node's prefill
// cost is divided by the number of pods holding it, not charged in full to each of
// them, following the Preble cost model. Four requests share a prefix held by
// pod-a and pod-b, while pod-c holds three of its own; all pods share the decode
// term, so the split determines which pod looks cheapest for an unrelated request.
//
// The scores are pinned to the decomposition of the cost model: every pod
// carries the decode term (pinned to 45 tokens at the 0.15 ms/token default;
// 6.75), the shared node's four-request prefill (4 x 0.062) is spread over its
// two holders (0.124 each, 6.874 total), and pod-c pays its own node's
// three-request prefill in full (3 x 0.062, 6.936 total). Pinning kills the
// mutants a bare inequality admits: no split, splitting by len(modelPods)+1
// or by len(modelPods)*2, and splitting the decode term across holders all
// move the scores. A flat divisor over every pod the node lists is
// indistinguishable in this fixture, because all three pods hold model m;
// that distinction only shows on nodes shared by several models.
func TestPreble_SharedPrefixCostIsSplitAcrossPods(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, nil)
	podB := newPod("pod-b", "10.0.0.2", true, nil)
	podC := newPod("pod-c", "10.0.0.3", true, nil)
	pods := []*v1.Pod{podA, podB, podC}
	all := newMockPodList(pods, nil)
	router := newTestRouter(t, 3, cache.NewWithPodsMetricsForTest(pods, "m", nil))
	router.stopEvictionLoop()

	ownPrompt := "Translate the following technical manual section from German into plain English."
	seed := func(prompt string, pod *v1.Pod, n int) {
		for i := 0; i < n; i++ {
			require.NoError(t, router.PostRouteUpdate(createTestRoutingContext("m", prompt, "seed"), all, pod))
		}
	}
	// Four requests share a prefix held by pod-a and pod-b; pod-c holds three of its own.
	seed(prebleSharedPrompt, podA, 2)
	seed(prebleSharedPrompt, podB, 2)
	seed(ownPrompt, podC, 3)

	// PostRouteUpdate stores the per-request decode length on the node; its
	// default is read from AIBRIX_ROUTER_PREBLE_DECODING_LENGTH once the
	// process starts. Pin both nodes to that default so the pinned scores
	// below do not depend on the environment running the test.
	sharedTokens, err := utils.TokenizeInputText(prebleSharedPrompt)
	require.NoError(t, err)
	sharedNode, _ := router.cache.MatchPrefixNodeReadOnly(sharedTokens)
	require.NotNil(t, sharedNode)
	ownTokens, err := utils.TokenizeInputText(ownPrompt)
	require.NoError(t, err)
	ownNode, _ := router.cache.MatchPrefixNodeReadOnly(ownTokens)
	require.NotNil(t, ownNode)
	router.histogram.decodingSize[sharedNode] = 45
	router.histogram.decodingSize[ownNode] = 45

	costs := router.histogram.getCurrentAllocationCostPerPod("")
	keyA := utils.GeneratePodKey(podA.Namespace, podA.Name)
	keyB := utils.GeneratePodKey(podB.Namespace, podB.Name)
	keyC := utils.GeneratePodKey(podC.Namespace, podC.Name)
	assert.InDelta(t, 6.874, costs[keyA], 1e-9, "pod-a: half of the shared node's four-request prefill on top of the decode term")
	assert.InDelta(t, 6.874, costs[keyB], 1e-9, "pod-b carries the other half")
	assert.InDelta(t, 6.936, costs[keyC], 1e-9, "pod-c: its own node's three-request prefill, unsplit")
	assert.Less(t, costs[keyA], costs[keyC], "pod-a carries half of four requests, pod-c all of three")

	// An unrelated prompt matches no prefix, so Route picks the lowest-cost pod.
	ctx := createTestRoutingContext("m", "zq", "route")
	_, err = router.Route(ctx, all)
	require.NoError(t, err)
	require.NotNil(t, ctx.TargetPod())
	assert.NotEqual(t, podC.Name, ctx.TargetPod().Name)
}

// cachedPodKeys returns the pods the prefix tree lists for model on the node that
// matches prompt.
func cachedPodKeys(t *testing.T, router *prefixCachePrebleRouter, model, prompt string) []string {
	t.Helper()
	tokens, err := utils.TokenizeInputText(prompt)
	require.NoError(t, err)
	node, _ := router.cache.MatchPrefixNodeReadOnly(tokens)
	require.NotNil(t, node)
	keys := make([]string, 0)
	for key := range node.GetModelToPods()[model] {
		keys = append(keys, key)
	}
	return keys
}

func capturePrebleKlog(t *testing.T, level string) func() string {
	t.Helper()

	fs := flag.NewFlagSet("klog-capture", flag.ContinueOnError)
	klog.InitFlags(fs)
	vFlag := fs.Lookup("v")
	require.NotNil(t, vFlag)
	previous := vFlag.Value.String()
	require.NoError(t, vFlag.Value.Set(level))

	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(io.Discard)
		klog.LogToStderr(true)
		require.NoError(t, vFlag.Value.Set(previous))
	})

	return func() string {
		klog.Flush()
		return logs.String()
	}
}

func TestPrefixCachePreble_NoMatchedPods_LogsMetadataOnly(t *testing.T) {
	const promptSecret = "SECRET-PREBLE-PROMPT-CANARY"
	prompt := promptSecret + " shared prefix text across turns"

	livePod := newPod("pod-live", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	readyPods := newMockPodList([]*v1.Pod{livePod}, nil)
	router := newTestRouter(t, 3, cache.NewWithPodsMetricsForTest([]*v1.Pod{livePod}, "m", nil))

	tokens, err := utils.TokenizeInputText(prompt)
	require.NoError(t, err)
	node, _, _ := router.cache.AddPrefix(tokens, "m", "")
	// Attach the cached prefix strictly to a pod that is no longer ready, so
	// matchRatio exceeds the threshold while len(prefixMatches) stays empty.
	node.AddOrUpdatePodForModel("m", prebleTestPodKey("pod-offline"), time.Now())

	logs := capturePrebleKlog(t, "0")
	ctx := createTestRoutingContext("m", prompt, "req-preble-log")
	target, err := router.Route(ctx, readyPods)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", target)

	logged := logs()
	assert.Contains(t, logged, "No matched pods found")
	assert.Contains(t, logged, fmt.Sprintf("totalTokens=%d", len(tokens)))
	assert.Contains(t, logged, fmt.Sprintf("matchedTokens=%d", len(tokens)))
	assert.Contains(t, logged, `requestID="req-preble-log"`)
	assert.Contains(t, logged, `model="m"`)
	assert.NotContains(t, logged, promptSecret)
	assert.NotContains(t, logged, "shared prefix text")
}

// prefix-cache-preble records the prompt and the request's decode load on its target in
// PostRouteUpdate, from inside Route, so it admits the target first as well.
func TestPrebleRouteRecordsOnlyAdmittedTarget(t *testing.T) {
	r := newTestRouter(t, 10, nil)
	pods := &MockPodList{pods: []*v1.Pod{
		newPod("preble-pod-1", "10.0.0.1", true, nil),
		newPod("preble-pod-2", "10.0.0.2", true, nil),
	}}
	ctx := createTestRoutingContext("test-model", "a prompt for preble", "rejected")
	t.Cleanup(ctx.Delete)
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := r.Route(ctx, pods)
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	r.stopEvictionLoop()
	assert.Empty(t, r.histogram.timestamps, "a rejected request must not be recorded on any pod")
}

func TestPrebleBlendedStartsMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blended bool
	}{
		{"blended", true},
		{"single pod", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := newPod("pod-a", "10.0.0.1", true, nil)
			pods := &utils.PodArray{Pods: []*v1.Pod{pod}}
			if tc.blended {
				pods.Pods = append(pods.Pods, newPod("pod-b", "10.0.0.2", true, nil))
			}
			cache.InitWithPods(cache.InitForTest(), pods.All(), "m")
			router, err := NewPrefixCachePrebleRouter()
			require.NoError(t, err)
			r := router.(*prefixCachePrebleRouter)
			t.Cleanup(r.stopEvictionLoop)
			r.histogram.windowDuration = 50 * time.Millisecond

			ctx := createTestRoutingContext("m", prebleSharedPrompt, "seed")
			defer ctx.Delete()
			if tc.blended {
				_, _, err = r.ScoreAll(ctx, pods)
				require.NoError(t, err)
				require.Zero(t, r.loopStarts.Load(), "scoring alone must not start maintenance")
			}
			require.NoError(t, r.PostRouteUpdate(ctx, pods, pod))
			require.Equal(t, 1, r.histogram.getPodLoad(pod))

			deadline := time.Now().Add(2*evictionLoopInterval + 250*time.Millisecond)
			for time.Now().Before(deadline) && r.histogram.getPodLoad(pod) > 0 {
				time.Sleep(25 * time.Millisecond)
			}
			if loops, load := r.loopStarts.Load(), r.histogram.getPodLoad(pod); loops != 1 || load != 0 {
				t.Fatalf("after two eviction intervals: loops=%d, pod load=%d (want 1 and 0)", loops, load)
			}
		})
	}
}

// TestPrebleEvictionLoopStartsLazily checks that building a router starts no
// eviction loop, and that concurrent Route and PostRouteUpdate calls start exactly one.
func TestPrebleEvictionLoopStartsLazily(t *testing.T) {
	cache.InitForTest()

	unused, err := NewPrefixCachePrebleRouter()
	require.NoError(t, err)
	t.Cleanup(unused.(*prefixCachePrebleRouter).stopEvictionLoop)
	assert.Zero(t, unused.(*prefixCachePrebleRouter).loopStarts.Load(), "an unused router starts no eviction loop")

	podA := newPod("pod-a", "10.0.0.1", true, nil)
	pods := newMockPodList([]*v1.Pod{podA}, nil)
	const routers, requests = 3, 16
	var all []*prefixCachePrebleRouter
	for i := 0; i < routers; i++ {
		r, err := NewPrefixCachePrebleRouter()
		require.NoError(t, err)
		t.Cleanup(r.(*prefixCachePrebleRouter).stopEvictionLoop)
		all = append(all, r.(*prefixCachePrebleRouter))
	}

	var wg sync.WaitGroup
	for _, r := range all {
		for i := 0; i < requests; i++ {
			wg.Add(1)
			go func(r *prefixCachePrebleRouter, i int) {
				defer wg.Done()
				ctx := createTestRoutingContext("m", prebleSharedPrompt, fmt.Sprintf("req-%d", i))
				defer ctx.Delete()
				if i%2 == 0 {
					assert.NoError(t, r.PostRouteUpdate(ctx, pods, podA))
				} else {
					_, err := r.Route(ctx, pods)
					assert.NoError(t, err)
				}
			}(r, i)
		}
	}
	wg.Wait()

	for i, r := range all {
		assert.Equal(t, int32(1), r.loopStarts.Load(), "router %d starts exactly one eviction loop", i)
	}
	assert.Zero(t, unused.(*prefixCachePrebleRouter).loopStarts.Load(), "the unused router stays idle")
}
