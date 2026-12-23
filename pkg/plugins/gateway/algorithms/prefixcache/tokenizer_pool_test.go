/*
Copyright 2025 The Aibrix Team.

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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Mock tokenizer for testing
type mockTokenizer struct {
	mock.Mock
}

func (m *mockTokenizer) TokenizeInputText(text string) ([]byte, error) {
	args := m.Called(text)
	return args.Get(0).([]byte), args.Error(1)
}

func (m *mockTokenizer) TokenizeWithOptions(ctx context.Context, input tokenizer.TokenizeInput) (*tokenizer.TokenizeResult, error) {
	args := m.Called(ctx, input)
	if result := args.Get(0); result != nil {
		return result.(*tokenizer.TokenizeResult), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *mockTokenizer) Detokenize(ctx context.Context, tokens []int) (string, error) {
	args := m.Called(ctx, tokens)
	return args.String(0), args.Error(1)
}

func (m *mockTokenizer) GetEndpoint() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockTokenizer) IsHealthy(ctx context.Context) bool {
	args := m.Called(ctx)
	return args.Bool(0)
}

func (m *mockTokenizer) Close() error {
	args := m.Called()
	return args.Error(0)
}

// Helper function to create test pods
func createTestPod(name, model, engine string, ready bool) v1.Pod {
	pod := v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				constants.ModelLabelName: model,
			},
			Annotations: map[string]string{},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name: "vllm",
					Env: []v1.EnvVar{
						{Name: "INFERENCE_ENGINE", Value: engine},
					},
					Ports: []v1.ContainerPort{
						{ContainerPort: 8000},
					},
				},
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: fmt.Sprintf("10.0.0.%d", len(name)%255),
		},
	}

	if ready {
		pod.Status.Conditions = []v1.PodCondition{
			{Type: v1.PodReady, Status: v1.ConditionTrue},
		}
	}

	return pod
}

func TestGetModelFromPod(t *testing.T) {
	tests := []struct {
		name     string
		pod      v1.Pod
		expected string
	}{
		{
			name: "model from label",
			pod: v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.ModelLabelName: "llama2-7b",
					},
				},
			},
			expected: "llama2-7b",
		},
		{
			name: "model from annotation",
			pod: v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						constants.ModelLabelName: "qwen-7b",
					},
				},
			},
			expected: "qwen-7b",
		},
		{
			name: "model from env var MODEL_NAME",
			pod: v1.Pod{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Env: []v1.EnvVar{
								{Name: "MODEL_NAME", Value: "gpt2"},
							},
						},
					},
				},
			},
			expected: "gpt2",
		},
		{
			name: "model from env var MODEL",
			pod: v1.Pod{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Env: []v1.EnvVar{
								{Name: "MODEL", Value: "bert-base"},
							},
						},
					},
				},
			},
			expected: "bert-base",
		},
		{
			name:     "no model info",
			pod:      v1.Pod{},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getModelFromPod(&tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsVLLMPod(t *testing.T) {
	tests := []struct {
		name     string
		pod      v1.Pod
		expected bool
	}{
		{
			name: "vllm from label",
			pod: v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.ModelLabelEngine: "vllm",
					},
				},
			},
			expected: true,
		},
		{
			name: "vllm from annotation",
			pod: v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						constants.ModelLabelEngine: "vllm",
					},
				},
			},
			expected: true,
		},
		{
			name: "vllm from env var",
			pod: v1.Pod{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Env: []v1.EnvVar{
								{Name: "INFERENCE_ENGINE", Value: "vllm"},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "vllm from port 8000",
			pod: v1.Pod{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Ports: []v1.ContainerPort{
								{ContainerPort: 8000},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "not vllm",
			pod: v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.ModelLabelEngine: "sglang",
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isVLLMPod(&tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsPodReady(t *testing.T) {
	tests := []struct {
		name     string
		pod      v1.Pod
		expected bool
	}{
		{
			name: "ready pod",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					Conditions: []v1.PodCondition{
						{Type: v1.PodReady, Status: v1.ConditionTrue},
					},
				},
			},
			expected: true,
		},
		{
			name: "not running",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodPending,
				},
			},
			expected: false,
		},
		{
			name: "running but not ready",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					Conditions: []v1.PodCondition{
						{Type: v1.PodReady, Status: v1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isPodReady(&tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// createTestCache creates a test cache that doesn't require initialization
func createTestCache() cache.Cache {
	// Create a new test cache instance
	testCache := cache.NewForTest()
	return testCache
}

// resetPrometheusRegistry resets the Prometheus registry to avoid duplicate registration
func resetPrometheusRegistry() {
	// Create a new registry for each test to avoid conflicts
	reg := prometheus.NewRegistry()
	prometheus.DefaultRegisterer = reg
	prometheus.DefaultGatherer = reg
}

func TestTokenizerPoolGetTokenizer(t *testing.T) {
	resetPrometheusRegistry()

	// Create a mock default tokenizer
	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	// Create test cache
	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     false, // Disabled initially
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    30 * time.Second,
		TokenizerTTL:         5 * time.Minute,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
		Timeout:              10 * time.Second,
		ModelServiceMap:      map[string]string{},
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	t.Run("remote disabled returns default", func(t *testing.T) {
		pod := createTestPod("pod1", "llama2-7b", "vllm", true)
		pods := []*v1.Pod{&pod}

		tok := pool.GetTokenizer("llama2-7b", pods)
		assert.Equal(t, defaultTokenizer, tok)
	})

	t.Run("no matching pod returns default", func(t *testing.T) {
		pool.config.EnableVLLMRemote = true

		pod := createTestPod("pod1", "different-model", "vllm", true)
		pods := []*v1.Pod{&pod}

		tok := pool.GetTokenizer("llama2-7b", pods)
		assert.Equal(t, defaultTokenizer, tok)
	})

	t.Run("service map takes precedence", func(t *testing.T) {
		pool.config.EnableVLLMRemote = true
		pool.config.ModelServiceMap["llama2-7b"] = "http://llama-service:8000"

		pod := createTestPod("pod1", "llama2-7b", "vllm", true)
		pods := []*v1.Pod{&pod}

		// Since we can't create actual remote tokenizers in unit tests,
		// just verify the endpoint discovery works
		endpoint, _, _ := pool.findEndpointForModel("llama2-7b", pods)
		assert.Equal(t, "http://llama-service:8000", endpoint)
	})

	t.Run("fixed endpoint takes precedence over service map and pods", func(t *testing.T) {
		pool.config.FixedEndpoint = "http://tokenizer-service:8000"
		defer func() { pool.config.FixedEndpoint = "" }()

		pod := createTestPod("pod1", "llama2-7b", "vllm", true)
		endpoint, podIP, _ := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&pod})
		assert.Equal(t, "http://tokenizer-service:8000", endpoint)
		assert.Empty(t, podIP, "a fixed endpoint is not pinned to a pod, so pod churn must not replace it")
	})
}

func TestTokenizerPoolHealthCheck(t *testing.T) {
	resetPrometheusRegistry()

	// Create mock tokenizers
	healthyTokenizer := &mockTokenizer{}
	healthyTokenizer.On("IsHealthy", mock.Anything).Return(true)
	healthyTokenizer.On("Close").Return(nil)

	unhealthyTokenizer := &mockTokenizer{}
	unhealthyTokenizer.On("IsHealthy", mock.Anything).Return(false)
	unhealthyTokenizer.On("Close").Return(nil)

	defaultTokenizer := &mockTokenizer{}

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		HealthCheckPeriod:    100 * time.Millisecond,
		TokenizerTTL:         200 * time.Millisecond,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	// Manually add tokenizers to the pool
	pool.mu.Lock()
	pool.tokenizers["model1"] = &tokenizerEntry{
		tokenizer:    healthyTokenizer,
		endpoint:     "http://10.0.0.1:8000",
		lastUsed:     time.Now(),
		lastHealthy:  time.Now(),
		healthStatus: true,
	}
	pool.tokenizers["model2"] = &tokenizerEntry{
		tokenizer:    unhealthyTokenizer,
		endpoint:     "http://10.0.0.2:8000",
		lastUsed:     time.Now(),
		lastHealthy:  time.Now(),
		healthStatus: true,
	}
	pool.mu.Unlock()

	// Let health checker run
	time.Sleep(150 * time.Millisecond)

	// Check health statuses
	pool.mu.RLock()
	assert.True(t, pool.tokenizers["model1"].healthStatus)
	assert.False(t, pool.tokenizers["model2"].healthStatus)
	pool.mu.RUnlock()

	// Wait for TTL to expire
	time.Sleep(250 * time.Millisecond)

	// Check that stale tokenizers are removed
	pool.mu.RLock()
	assert.Len(t, pool.tokenizers, 0)
	pool.mu.RUnlock()

	healthyTokenizer.AssertExpectations(t)
	unhealthyTokenizer.AssertExpectations(t)
}

func TestTokenizerPoolHealthCheckDoesNotBlockLookups(t *testing.T) {
	resetPrometheusRegistry()
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true, MaxTokenizersPerPool: 100, DefaultTokenizer: &mockTokenizer{},
	}, createTestCache())
	defer func() { assert.NoError(t, pool.Close()) }()

	entered, release := make(chan struct{}), make(chan struct{})
	hung := &mockTokenizer{}
	hung.On("IsHealthy", mock.Anything).Run(func(mock.Arguments) {
		close(entered)
		<-release
	}).Return(false)
	hung.On("Close").Return(nil)
	healthy := &mockTokenizer{}
	healthy.On("IsHealthy", mock.Anything).Return(true)
	healthy.On("Close").Return(nil)
	now := time.Now()
	pool.tokenizers["hung"] = &tokenizerEntry{tokenizer: hung, lastUsed: now, healthStatus: true}
	pool.tokenizers["healthy"] = &tokenizerEntry{tokenizer: healthy, lastUsed: now, healthStatus: true}

	checked := make(chan struct{})
	go func() {
		defer close(checked)
		pool.performHealthCheck()
	}()
	<-entered
	got := make(chan tokenizer.Tokenizer, 1)
	go func() { got <- pool.GetTokenizer("healthy", nil) }()
	select {
	case tok := <-got:
		assert.Same(t, healthy, tok)
	case <-time.After(time.Second):
		t.Error("GetTokenizer waited for another model's health probe")
	}
	close(release)
	<-checked
	assert.False(t, pool.tokenizers["hung"].healthStatus)
}

func TestTokenizerPoolMovesOffAPodThatLeft(t *testing.T) {
	resetPrometheusRegistry()
	var endpoints []string
	var pods []*v1.Pod
	for _, name := range []string{"pod-a", "pod-b"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"tokens":[],"count":0}`))
		}))
		defer server.Close()
		pod := createTestPod(name, "m", "vllm", true)
		pod.Status.PodIP = server.URL // EndpointTemplate "%s" turns the pod IP into the endpoint
		endpoints, pods = append(endpoints, server.URL), append(pods, &pod)
	}
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true, MaxTokenizersPerPool: 10, DefaultTokenizer: &mockTokenizer{}, EndpointTemplate: "%s",
	}, nil)
	defer func() { assert.NoError(t, pool.Close()) }()

	first := pool.GetTokenizer("m", pods)
	firstEndpoint := first.(interface{ GetEndpoint() string }).GetEndpoint()
	assert.Contains(t, endpoints, firstEndpoint)
	// The selected pod is deleted, so routing only sees the other one.
	var remaining []*v1.Pod
	for i, endpoint := range endpoints {
		if endpoint != firstEndpoint {
			remaining = append(remaining, pods[i])
		}
	}
	moved := pool.GetTokenizer("m", remaining)
	movedEndpoint := moved.(interface{ GetEndpoint() string }).GetEndpoint()
	assert.NotEqual(t, firstEndpoint, movedEndpoint)
	assert.Contains(t, endpoints, movedEndpoint)
	assert.Len(t, pool.tokenizers, 1)
}

// A pod relabeled to another engine keeps its IP, but its cached tokenizer
// speaks the old engine's API: the pool replaces it with one for the new engine.
func TestTokenizerPoolRebuildsOnEngineRelabel(t *testing.T) {
	resetPrometheusRegistry()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tokens":[],"count":0}`))
	}))
	defer server.Close()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)

	pod := createTestPod("pod-a", "m", "vllm", true)
	pod.Status.PodIP = host
	pod.Labels[constants.ModelLabelPort] = port
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true, MaxTokenizersPerPool: 10, DefaultTokenizer: &mockTokenizer{},
		EndpointTemplate: "http://%s:" + port,
	}, nil)
	defer func() { assert.NoError(t, pool.Close()) }()

	first := pool.GetTokenizer("m", []*v1.Pod{&pod})
	require.Equal(t, vllmEngine, pool.tokenizers["m"].engine)
	assert.Same(t, first, pool.GetTokenizer("m", []*v1.Pod{&pod}), "an unchanged pod keeps its tokenizer")

	relabeled := pod.DeepCopy()
	relabeled.Labels[constants.ModelLabelEngine] = "sglang"
	second := pool.GetTokenizer("m", []*v1.Pod{relabeled})
	assert.NotSame(t, first, second)
	assert.Equal(t, sglangEngine, pool.tokenizers["m"].engine)
	assert.Len(t, pool.tokenizers, 1)
}

func TestTokenizerPoolMaxSize(t *testing.T) {
	resetPrometheusRegistry()

	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		MaxTokenizersPerPool: 2,
		DefaultTokenizer:     defaultTokenizer,
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    30 * time.Second,
		TokenizerTTL:         5 * time.Minute,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	// Create mock tokenizers with Close expectations
	mockTok1 := &mockTokenizer{}
	mockTok1.On("Close").Return(nil)
	mockTok2 := &mockTokenizer{}
	mockTok2.On("Close").Return(nil)

	// Fill the pool to max capacity
	pool.mu.Lock()
	pool.tokenizers["model1"] = &tokenizerEntry{tokenizer: mockTok1, healthStatus: true}
	pool.tokenizers["model2"] = &tokenizerEntry{tokenizer: mockTok2, healthStatus: true}
	pool.mu.Unlock()

	// Try to get a tokenizer for a new model
	pod := createTestPod("pod3", "model3", "vllm", true)
	pods := []*v1.Pod{&pod}

	tok := pool.GetTokenizer("model3", pods)
	assert.Equal(t, defaultTokenizer, tok)

	// Verify pool size didn't increase
	pool.mu.RLock()
	assert.Len(t, pool.tokenizers, 2)
	pool.mu.RUnlock()
}

func TestTokenizerPoolConcurrency(t *testing.T) {
	resetPrometheusRegistry()

	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    100 * time.Millisecond,
		TokenizerTTL:         200 * time.Millisecond,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
		Timeout:              1 * time.Second,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	// Simulate concurrent access
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				tok := pool.GetTokenizer("test-model", nil)
				// Simulate usage
				time.Sleep(time.Microsecond)
				_ = tok
			}
		}(i)
	}

	// Wait for all goroutines
	wg.Wait()
}

func TestTokenizerPoolRaceCondition(t *testing.T) {
	resetPrometheusRegistry()

	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    10 * time.Millisecond,
		TokenizerTTL:         50 * time.Millisecond,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
		Timeout:              1 * time.Second,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	// Create a mock pod
	pod := createTestPod("test-pod", "test-model", "vllm", true)
	pods := []*v1.Pod{&pod}

	// Pre-populate the tokenizer
	mockTok := &mockTokenizer{}
	mockTok.On("IsHealthy", mock.Anything).Return(true)
	mockTok.On("Close").Return(nil).Maybe()

	pool.mu.Lock()
	pool.tokenizers["test-model"] = &tokenizerEntry{
		tokenizer:    mockTok,
		endpoint:     "http://10.0.0.1:8000",
		lastUsed:     time.Now(),
		lastHealthy:  time.Now(),
		healthStatus: true,
	}
	pool.mu.Unlock()

	// Start goroutines that continuously access the tokenizer
	done := make(chan bool)
	var wg sync.WaitGroup

	// Reader goroutines
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					tok := pool.GetTokenizer("test-model", pods)
					_ = tok
					time.Sleep(time.Microsecond)
				}
			}
		}()
	}

	// Let it run for a while to trigger cleanup
	time.Sleep(100 * time.Millisecond)

	// Signal all goroutines to stop
	close(done)
	wg.Wait()
}

func TestCreateOrUpdateConcurrency(t *testing.T) {
	resetPrometheusRegistry()

	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    30 * time.Second,
		TokenizerTTL:         5 * time.Minute,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
		Timeout:              10 * time.Second,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("Failed to close pool: %v", err)
		}
	}()

	// Create test pods
	pods := make([]*v1.Pod, 5)
	for i := 0; i < 5; i++ {
		pod := createTestPod(fmt.Sprintf("pod%d", i), fmt.Sprintf("model%d", i), "vllm", true)
		pods[i] = &pod
	}

	// Test concurrent creation of tokenizers for different models
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(modelIdx int) {
			defer wg.Done()
			model := fmt.Sprintf("model%d", modelIdx)

			// Multiple goroutines try to create tokenizer for same model
			var innerWg sync.WaitGroup
			for j := 0; j < 3; j++ {
				innerWg.Add(1)
				go func() {
					defer innerWg.Done()
					tok := pool.GetTokenizer(model, pods)
					_ = tok
				}()
			}
			innerWg.Wait()
		}(i)
	}
	wg.Wait()

	// Verify no deadlocks or race conditions occurred
	// The test passing with -race flag is the main validation
}

func BenchmarkTokenizerPoolConcurrentCreation(b *testing.B) {
	resetPrometheusRegistry()

	defaultTokenizer := &mockTokenizer{}
	defaultTokenizer.On("TokenizeInputText", mock.Anything).Return([]byte("default"), nil)

	testCache := createTestCache()

	config := TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "http://%s:8000",
		HealthCheckPeriod:    30 * time.Second,
		TokenizerTTL:         5 * time.Minute,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     defaultTokenizer,
		Timeout:              10 * time.Second,
	}

	pool := NewTokenizerPool(config, testCache)
	defer func() {
		if err := pool.Close(); err != nil {
			b.Errorf("Failed to close pool: %v", err)
		}
	}()

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tok := pool.GetTokenizer("test-model", nil)
			_ = tok
		}
	})
}

func BenchmarkTimeNowOptimization(b *testing.B) {
	// Unoptimized version
	b.Run("Unoptimized", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = &tokenizerEntry{
				lastUsed:     time.Now(),
				lastHealthy:  time.Now(),
				healthStatus: true,
			}
		}
	})

	// Optimized version
	b.Run("Optimized", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			now := time.Now()
			_ = &tokenizerEntry{
				lastUsed:     now,
				lastHealthy:  now,
				healthStatus: true,
			}
		}
	})
}

// TestLoadTokenizerPoolConfigFromEnv covers the AIBRIX_TOKENIZER_* durations.
//
// utils.LoadEnvDuration already returns a time.Duration, so the values it hands
// back must not be scaled by time.Second again. Doing so overflows int64 for any
// realistic setting (30s becomes a negative duration, which silently disables the
// health checker in NewTokenizerPool), while still producing the correct value on
// the default path - so only a case that sets the variables explicitly catches it.
func TestLoadTokenizerPoolConfigFromEnv(t *testing.T) {
	const (
		healthCheckEnv = "AIBRIX_TOKENIZER_HEALTH_CHECK_PERIOD"
		ttlEnv         = "AIBRIX_TOKENIZER_TTL"
		timeoutEnv     = "AIBRIX_TOKENIZER_REQUEST_TIMEOUT"
	)

	tests := []struct {
		name            string
		healthCheck     string
		ttl             string
		timeout         string
		wantHealthCheck time.Duration
		wantTTL         time.Duration
		wantTimeout     time.Duration
	}{
		{
			name:            "unset falls back to defaults",
			wantHealthCheck: 30 * time.Second,
			wantTTL:         300 * time.Second,
			wantTimeout:     5 * time.Second,
		},
		{
			name:            "documented defaults set explicitly",
			healthCheck:     "30s",
			ttl:             "300s",
			timeout:         "5s",
			wantHealthCheck: 30 * time.Second,
			wantTTL:         300 * time.Second,
			wantTimeout:     5 * time.Second,
		},
		{
			name:            "custom durations are honored",
			healthCheck:     "45s",
			ttl:             "10m",
			timeout:         "2500ms",
			wantHealthCheck: 45 * time.Second,
			wantTTL:         10 * time.Minute,
			wantTimeout:     2500 * time.Millisecond,
		},
		{
			name:            "unparsable values fall back to defaults",
			healthCheck:     "not-a-duration",
			ttl:             "300", // missing unit, rejected by time.ParseDuration
			timeout:         "-",
			wantHealthCheck: 30 * time.Second,
			wantTTL:         300 * time.Second,
			wantTimeout:     5 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Always set all three so the case is independent of the ambient
			// environment; an empty value is treated as unset by LoadEnvDuration.
			t.Setenv(healthCheckEnv, tt.healthCheck)
			t.Setenv(ttlEnv, tt.ttl)
			t.Setenv(timeoutEnv, tt.timeout)

			cfg := loadTokenizerPoolConfigFromEnv()

			assert.Equal(t, tt.wantHealthCheck, cfg.HealthCheckPeriod, "HealthCheckPeriod")
			assert.Equal(t, tt.wantTTL, cfg.TokenizerTTL, "TokenizerTTL")
			assert.Equal(t, tt.wantTimeout, cfg.Timeout, "Timeout")

			// NewTokenizerPool only starts the health checker (which is also what
			// evicts stale tokenizers) when HealthCheckPeriod is positive.
			assert.Positive(t, cfg.HealthCheckPeriod, "HealthCheckPeriod must stay positive")
			assert.Positive(t, cfg.TokenizerTTL, "TokenizerTTL must stay positive")
			assert.Positive(t, cfg.Timeout, "Timeout must stay positive")
		})
	}
}

// TestLoadTokenizerPoolConfigFromEnvNonDurationDefaults pins the remaining
// defaults documented in pkg/plugins/gateway/ENV_VARS.md.
func TestLoadTokenizerPoolConfigFromEnvNonDurationDefaults(t *testing.T) {
	t.Setenv("AIBRIX_VLLM_TOKENIZER_ENDPOINT_TEMPLATE", "")
	t.Setenv("AIBRIX_MAX_TOKENIZERS_PER_POOL", "")

	cfg := loadTokenizerPoolConfigFromEnv()

	assert.True(t, cfg.EnableVLLMRemote)
	assert.Equal(t, "http://%s:8000", cfg.EndpointTemplate)
	assert.Equal(t, 100, cfg.MaxTokenizersPerPool)
	assert.Nil(t, cfg.DefaultTokenizer)
	assert.NotNil(t, cfg.ModelServiceMap)
}

// TestLoadTokenizerPoolConfigFromEnvFixedEndpoint pins the wiring of
// AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT into the pool config.
func TestLoadTokenizerPoolConfigFromEnvFixedEndpoint(t *testing.T) {
	t.Run("unset leaves FixedEndpoint empty", func(t *testing.T) {
		t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "")
		assert.Empty(t, loadTokenizerPoolConfigFromEnv().FixedEndpoint)
	})
	t.Run("set configures FixedEndpoint", func(t *testing.T) {
		t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "http://tokenizer-service:8000")
		assert.Equal(t, "http://tokenizer-service:8000", loadTokenizerPoolConfigFromEnv().FixedEndpoint)
	})
	t.Run("surrounding whitespace is trimmed", func(t *testing.T) {
		t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "  http://tokenizer-service:8000\n")
		assert.Equal(t, "http://tokenizer-service:8000", loadTokenizerPoolConfigFromEnv().FixedEndpoint)
	})
}

// TestFindVLLMEndpointPicksARandomCandidatePod checks that pod discovery
// picks a random candidate when a tokenizer entry is created instead of
// always pinning the model to the first match.
func TestFindVLLMEndpointPicksARandomCandidatePod(t *testing.T) {
	pool := &TokenizerPool{config: TokenizerPoolConfig{EndpointTemplate: "http://%s:8000"}}
	var pods []*v1.Pod
	for _, name := range []string{"pod-a", "pod-bb", "pod-ccc"} {
		pod := createTestPod(name, "llama2-7b", "vllm", true)
		pods = append(pods, &pod)
	}
	// A ready pod whose IP is not populated yet must never be selected.
	ipLessPod := createTestPod("pod-ipless", "llama2-7b", "vllm", true)
	ipLessPod.Status.PodIP = ""
	pods = append(pods, &ipLessPod)

	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		_, podIP, _ := pool.findEndpointForModel("llama2-7b", pods)
		assert.NotEmpty(t, podIP)
		seen[podIP] = true
	}
	assert.Len(t, seen, 3)
}

// TestTokenizerPoolBacksOffAFailedEndpoint checks that once an endpoint fails
// its probe, requests take the default tokenizer without probing it again
// until its retry time. Probing on every request made each one wait for the
// probe, up to 5s against an endpoint that does not answer.
func TestTokenizerPoolBacksOffAFailedEndpoint(t *testing.T) {
	resetPrometheusRegistry()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	def := &mockTokenizer{}
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true, MaxTokenizersPerPool: 10, DefaultTokenizer: def,
		ModelServiceMap: map[string]string{"m": server.URL}, Timeout: time.Second,
	}, nil)
	defer func() { assert.NoError(t, pool.Close()) }()

	assert.Same(t, def, pool.GetTokenizer("m", nil))
	probed := calls.Load()
	require.Positive(t, probed)
	for i := 0; i < 5; i++ {
		assert.Same(t, def, pool.GetTokenizer("m", nil))
	}
	assert.Equal(t, probed, calls.Load(), "a failed endpoint was probed again before its retry time")

	// Once the retry time passes, the endpoint is tried again.
	pool.mu.Lock()
	pool.retryAt[server.URL] = time.Now().Add(-time.Second)
	pool.mu.Unlock()
	assert.Same(t, def, pool.GetTokenizer("m", nil))
	assert.Greater(t, calls.Load(), probed)
}

// TestTokenizerPoolProbesAnEndpointOnce checks that concurrent requests for a
// model without a tokenizer wait for one probe instead of each sending their
// own, and all get the tokenizer it created.
func TestTokenizerPoolProbesAnEndpointOnce(t *testing.T) {
	resetPrometheusRegistry()
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
		_, _ = w.Write([]byte(`{"tokens":[],"count":0}`))
	}))
	defer server.Close()
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true, MaxTokenizersPerPool: 10, DefaultTokenizer: &mockTokenizer{},
		ModelServiceMap: map[string]string{"m": server.URL}, Timeout: 5 * time.Second,
	}, nil)
	defer func() { assert.NoError(t, pool.Close()) }()

	const requests = 10
	got := make(chan tokenizer.Tokenizer, requests)
	for i := 0; i < requests; i++ {
		go func() { got <- pool.GetTokenizer("m", nil) }()
	}
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, time.Millisecond)
	// Give the other requests time to reach the pool while the probe is held.
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(1), calls.Load(), "concurrent requests each probed the endpoint")
	close(release)

	first := <-got
	assert.Equal(t, server.URL, first.(interface{ GetEndpoint() string }).GetEndpoint())
	for i := 1; i < requests; i++ {
		assert.Same(t, first, <-got)
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestPodEngine(t *testing.T) {
	withLabel := func(engine string, port int32) *v1.Pod {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{constants.ModelLabelEngine: engine}},
		}
		if port != 0 {
			pod.Spec.Containers = []v1.Container{{Ports: []v1.ContainerPort{{ContainerPort: port}}}}
		}
		return pod
	}
	sglangEnv := createTestPod("pod", "m", "sglang", true)

	assert.Equal(t, vllmEngine, podEngine(withLabel("vllm", 0)))
	assert.Equal(t, sglangEngine, podEngine(withLabel("sglang", 0)))
	assert.Equal(t, sglangEngine, podEngine(withLabel("SGLang", 8000)), "the label is matched ignoring case")
	assert.Equal(t, vllmEngine, podEngine(withLabel("vLLM", 0)))
	assert.Equal(t, sglangEngine, podEngine(withLabel("sglang", 8000)), "an sglang label wins over the vLLM port default")
	assert.Equal(t, sglangEngine, podEngine(&sglangEnv), "INFERENCE_ENGINE=sglang wins over the vLLM port default")
	assert.Equal(t, vllmEngine, podEngine(withLabel("other", 8000)), "port 8000 still defaults to vLLM")
	assert.Equal(t, "", podEngine(withLabel("other", 0)))
}

func TestFindEndpointForModelEngines(t *testing.T) {
	pool := &TokenizerPool{config: TokenizerPoolConfig{EndpointTemplate: "http://%s:8000"}}

	vllmPod := createTestPod("vllm-1", "llama2-7b", "vllm", true)
	sglangA := createTestPod("sglang-a", "llama2-7b", "sglang", true)
	sglangA.Labels[constants.ModelLabelPort] = "30000"
	sglangB := createTestPod("sglang-bb", "llama2-7b", "sglang", true)
	sglangB.Labels[constants.ModelLabelPort] = "30000"

	t.Run("sglang pod uses its model port", func(t *testing.T) {
		endpoint, podIP, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangA})
		assert.Equal(t, sglangEngine, engine)
		assert.Equal(t, sglangA.Status.PodIP, podIP)
		assert.Equal(t, "http://"+sglangA.Status.PodIP+":30000", endpoint)
	})

	t.Run("vllm pod uses the endpoint template", func(t *testing.T) {
		endpoint, _, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&vllmPod})
		assert.Equal(t, vllmEngine, engine)
		assert.Equal(t, "http://"+vllmPod.Status.PodIP+":8000", endpoint)
	})

	t.Run("mixed pods use the engine with more ready pods", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			_, podIP, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&vllmPod, &sglangA, &sglangB})
			assert.Equal(t, sglangEngine, engine)
			assert.NotEqual(t, vllmPod.Status.PodIP, podIP)
		}
	})

	t.Run("a tie uses vllm", func(t *testing.T) {
		_, podIP, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangA, &vllmPod})
		assert.Equal(t, vllmEngine, engine)
		assert.Equal(t, vllmPod.Status.PodIP, podIP)
	})
}

func TestFindEndpointForModelConfiguredEndpointEngine(t *testing.T) {
	sglangPod := createTestPod("sglang-a", "llama2-7b", "sglang", true)
	vllmPod := createTestPod("vllm-1", "llama2-7b", "vllm", true)

	pool := &TokenizerPool{config: TokenizerPoolConfig{
		FixedEndpoint: "http://sglang-service:30000",
	}}
	endpoint, podIP, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangPod})
	assert.Equal(t, "http://sglang-service:30000", endpoint)
	assert.Empty(t, podIP)
	assert.Equal(t, sglangEngine, engine, "a fixed endpoint for an SGLang model speaks SGLang's API")

	_, _, engine = pool.findEndpointForModel("llama2-7b", []*v1.Pod{&vllmPod})
	assert.Equal(t, vllmEngine, engine)
	_, _, engine = pool.findEndpointForModel("llama2-7b", nil)
	assert.Equal(t, vllmEngine, engine, "with no ready pod to show the engine, a configured endpoint speaks vLLM's API")

	pool = &TokenizerPool{config: TokenizerPoolConfig{
		ModelServiceMap: map[string]string{"llama2-7b": "http://llama-sglang:30000"},
	}}
	endpoint, _, engine = pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangPod})
	assert.Equal(t, "http://llama-sglang:30000", endpoint)
	assert.Equal(t, sglangEngine, engine)
}

func TestConfiguredEndpointEngineOverride(t *testing.T) {
	sglangPod := createTestPod("sglang-a", "llama2-7b", "sglang", true)
	vllmPod := createTestPod("vllm-1", "llama2-7b", "vllm", true)

	pool := &TokenizerPool{config: TokenizerPoolConfig{
		FixedEndpoint:            "http://tokenizer:8000",
		ConfiguredEndpointEngine: vllmEngine,
	}}
	_, _, engine := pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangPod})
	assert.Equal(t, vllmEngine, engine, "the override wins over the pods' engine")

	pool = &TokenizerPool{config: TokenizerPoolConfig{
		ModelServiceMap:          map[string]string{"llama2-7b": "http://llama:30000"},
		ConfiguredEndpointEngine: sglangEngine,
	}}
	_, _, engine = pool.findEndpointForModel("llama2-7b", []*v1.Pod{&vllmPod})
	assert.Equal(t, sglangEngine, engine)

	// Pod discovery is not affected.
	pool = &TokenizerPool{config: TokenizerPoolConfig{
		EndpointTemplate:         "http://%s:8000",
		ConfiguredEndpointEngine: vllmEngine,
	}}
	_, _, engine = pool.findEndpointForModel("llama2-7b", []*v1.Pod{&sglangPod})
	assert.Equal(t, sglangEngine, engine)

	assert.Equal(t, sglangEngine, configuredEndpointEngine(" SGLang "))
	assert.Equal(t, vllmEngine, configuredEndpointEngine("vllm"))
	assert.Equal(t, "", configuredEndpointEngine(""))
	assert.Equal(t, "", configuredEndpointEngine("trtllm"))
}

// A configured endpoint whose engine came from the pods is rebuilt once the
// pods show another engine: before they were labeled, it was given vLLM's API.
func TestConfiguredEndpointEntryFollowsPodEngine(t *testing.T) {
	vllmPod := createTestPod("vllm-1", "llama2-7b", "vllm", true)
	sglangPod := createTestPod("sglang-a", "llama2-7b", "sglang", true)
	otherModel := createTestPod("sglang-b", "other-model", "sglang", true)

	entry := &tokenizerEntry{engine: vllmEngine, model: "llama2-7b", enginePerPods: true, healthStatus: true}
	assert.True(t, entry.usable([]*v1.Pod{&vllmPod}))
	assert.False(t, entry.usable([]*v1.Pod{&sglangPod}), "the pods were relabeled to sglang")
	assert.True(t, entry.usable([]*v1.Pod{&otherModel}), "pods of another model do not decide")
	assert.True(t, entry.usable(nil), "no pod shows an engine: keep the entry")

	pinned := &tokenizerEntry{engine: vllmEngine, model: "llama2-7b", healthStatus: true}
	assert.True(t, pinned.usable([]*v1.Pod{&sglangPod}), "a configured engine does not follow the pods")

	pool := &TokenizerPool{
		config:     TokenizerPoolConfig{FixedEndpoint: "http://tokenizer:8000", MaxTokenizersPerPool: 10},
		tokenizers: map[string]*tokenizerEntry{},
	}
	pool.addTokenizerEntryLocked("llama2-7b", "llama2-7b", "http://tokenizer:8000", "", vllmEngine, false, nil, nil)
	assert.True(t, pool.tokenizers["llama2-7b"].enginePerPods)
	pool.config.ConfiguredEndpointEngine = vllmEngine
	pool.tokenizers = map[string]*tokenizerEntry{}
	pool.addTokenizerEntryLocked("llama2-7b", "llama2-7b", "http://tokenizer:8000", "", vllmEngine, false, nil, nil)
	assert.False(t, pool.tokenizers["llama2-7b"].enginePerPods)
}

// The cache_salt scope follows the engine the tokenizer pool speaks to: a
// configured endpoint's engine wins over the pods' labels.
func TestKVSyncRunsOnSGLangHonorsConfiguredEngine(t *testing.T) {
	vllmPod := createTestPod("vllm-1", "llama2-7b", "vllm", true)
	sglangPod := createTestPod("sglang-a", "llama2-7b", "sglang", true)

	router := func(cfg TokenizerPoolConfig) *kvSyncPrefixCacheRouter {
		return &kvSyncPrefixCacheRouter{tokenizerPool: &TokenizerPool{config: cfg}}
	}
	fixedSGLang := router(TokenizerPoolConfig{FixedEndpoint: "http://tok:30000", ConfiguredEndpointEngine: sglangEngine})
	assert.True(t, fixedSGLang.runsOnSGLang("llama2-7b", []*v1.Pod{&vllmPod}))

	mappedVLLM := router(TokenizerPoolConfig{
		ModelServiceMap:          map[string]string{"llama2-7b": "http://tok:8000"},
		ConfiguredEndpointEngine: vllmEngine,
	})
	assert.False(t, mappedVLLM.runsOnSGLang("llama2-7b", []*v1.Pod{&sglangPod}))
	assert.True(t, mappedVLLM.runsOnSGLang("other-model", []*v1.Pod{&sglangPod}), "no configured endpoint for this model")

	discovered := router(TokenizerPoolConfig{ConfiguredEndpointEngine: vllmEngine})
	assert.True(t, discovered.runsOnSGLang("llama2-7b", []*v1.Pod{&sglangPod}), "pod discovery follows the pods")
	assert.True(t, (&kvSyncPrefixCacheRouter{}).runsOnSGLang("llama2-7b", []*v1.Pod{&sglangPod}))
}

func TestTokenizerPoolConcurrentCapacity(t *testing.T) {
	for _, sameModel := range []bool{false, true} {
		name := "different models"
		if sameModel {
			name = "same model"
		}
		t.Run(name, func(t *testing.T) {
			resetPrometheusRegistry()
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			closed := make(chan struct{}, 2)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case entered <- struct{}{}:
				case <-r.Context().Done():
					return
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte(`{"tokens":[],"count":0}`))
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					select {
					case closed <- struct{}{}:
					default:
					}
				}
			}
			server.Start()
			defer server.Close()

			fallback := tokenizer.NewCharacterTokenizer()
			// Keep the default 30s client timeout to avoid retries inside the barrier.
			pool := NewTokenizerPool(TokenizerPoolConfig{
				EnableVLLMRemote:     true,
				MaxTokenizersPerPool: 1,
				DefaultTokenizer:     fallback,
				ModelServiceMap:      map[string]string{"first": server.URL, "second": server.URL},
			}, nil)
			defer func() { require.NoError(t, pool.Close()) }()
			require.NotNil(t, pool.metrics)
			results := make([]tokenizer.Tokenizer, 2)
			finished := []chan struct{}{make(chan struct{}), make(chan struct{})}
			// Release handlers and join callers before closing the pool, even on failure.
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
				for _, done := range finished {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("tokenizer caller did not finish during cleanup")
					}
				}
			}()

			for i, model := range []string{"first", "second"} {
				if sameModel {
					model = "first"
				}
				go func() {
					results[i] = pool.GetTokenizer(model, nil)
					close(finished[i])
				}()
			}
			// Both calls must finish their initial capacity check before either
			// remote health check can succeed and commit a tokenizer to the pool.
			// Calls for the same model share one health check.
			probes := 2
			if sameModel {
				probes = 1
			}
			for range probes {
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent health check did not start")
				}
			}
			close(release)
			for _, done := range finished {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("tokenizer caller did not finish")
				}
			}
			// A health-check timeout must not masquerade as a capacity rejection.
			require.Zero(t, testutil.ToFloat64(pool.metrics.tokenizerCreationFailures))
			first, second := results[0], results[1]
			pool.mu.RLock()
			assert.Len(t, pool.tokenizers, 1)
			pool.mu.RUnlock()
			if sameModel {
				assert.Same(t, first, second)
				assert.NotSame(t, fallback, first)
				// No second tokenizer was created, so none is discarded.
				return
			}
			assert.True(t, (first == fallback) != (second == fallback), "exactly one new model should use the fallback")
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Error("discarded tokenizer did not close its idle connection")
			}
		})
	}
}

func TestTokenizerPoolReplaceUnhealthyAtCapacity(t *testing.T) {
	resetPrometheusRegistry()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tokens":[],"count":0}`))
	}))
	defer server.Close()
	fallback := tokenizer.NewCharacterTokenizer()
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		MaxTokenizersPerPool: 1,
		DefaultTokenizer:     fallback,
		ModelServiceMap:      map[string]string{"model": server.URL},
	}, nil)
	defer func() { require.NoError(t, pool.Close()) }()
	previous := &mockTokenizer{}
	previous.On("Close").Return(nil).Once()
	pool.mu.Lock()
	pool.tokenizers["model"] = &tokenizerEntry{tokenizer: previous, healthStatus: false}
	pool.mu.Unlock()

	result := pool.GetTokenizer("model", nil)
	assert.NotSame(t, fallback, result)
	assert.NotSame(t, previous, result)
	pool.mu.RLock()
	assert.Len(t, pool.tokenizers, 1)
	assert.Same(t, result, pool.tokenizers["model"].tokenizer)
	assert.True(t, pool.tokenizers["model"].healthStatus)
	pool.mu.RUnlock()
	previous.AssertExpectations(t)
}

func TestTokenizerPoolFailedHealthCheckReleasesClient(t *testing.T) {
	resetPrometheusRegistry()
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()
	fallback := tokenizer.NewCharacterTokenizer()
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		MaxTokenizersPerPool: 1,
		DefaultTokenizer:     fallback,
		ModelServiceMap:      map[string]string{"model": server.URL},
	}, nil)
	defer func() { require.NoError(t, pool.Close()) }()

	assert.Same(t, fallback, pool.GetTokenizer("model", nil))
	pool.mu.RLock()
	assert.Empty(t, pool.tokenizers)
	pool.mu.RUnlock()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("failed health check did not close the tokenizer's idle connection")
	}
}

// simpleTokenizer implements the tokenizer.Tokenizer interface for testing
type simpleTokenizer struct{}

func (m *simpleTokenizer) TokenizeInputText(text string) ([]byte, error) {
	return []byte(text), nil
}

func TestTokenizerPoolMetricsNotRegisteredByDefault(t *testing.T) {
	// Create pool with feature disabled
	config := TokenizerPoolConfig{
		EnableVLLMRemote: false,
		DefaultTokenizer: &simpleTokenizer{},
	}

	pool := NewTokenizerPool(config, nil)
	defer func() { _ = pool.Close() }()

	// Verify no metrics were created
	if pool.metrics != nil {
		t.Fatal("Expected metrics to be nil when feature is disabled")
	}
	if pool.metricsRegistered {
		t.Fatal("Expected metricsRegistered to be false when feature is disabled")
	}

	// Create a new registry to check metrics
	registry := prometheus.NewRegistry()

	// Gather all metrics
	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}

	// Check that no tokenizer pool metrics are registered
	for _, mf := range metricFamilies {
		name := mf.GetName()
		if name == "aibrix_tokenizer_pool_active_tokenizers" ||
			name == "aibrix_tokenizer_pool_creation_successes_total" ||
			name == "aibrix_tokenizer_pool_creation_failures_total" ||
			name == "aibrix_tokenizer_pool_unhealthy_tokenizers_total" ||
			name == "aibrix_tokenizer_pool_requests_total" ||
			name == "aibrix_tokenizer_pool_latency_seconds" {
			t.Errorf("Found tokenizer pool metric %s when none should be registered", name)
		}
	}

	// Verify operations work without metrics (no panic)
	tok := pool.GetTokenizer("test-model", nil)
	if tok == nil {
		t.Fatal("Expected to get default tokenizer")
	}
}

func TestTokenizerPoolMetricsRegisteredWhenEnabled(t *testing.T) {
	// Create pool with feature enabled
	config := TokenizerPoolConfig{
		EnableVLLMRemote:  true,
		EndpointTemplate:  "http://%s:8000",
		DefaultTokenizer:  &simpleTokenizer{},
		HealthCheckPeriod: 0, // Disable health check for testing
	}

	pool := NewTokenizerPool(config, nil)
	defer func() { _ = pool.Close() }()

	// Verify metrics were created
	if pool.metrics == nil {
		t.Fatal("Expected metrics to be created when feature is enabled")
	}
	if !pool.metricsRegistered {
		t.Fatal("Expected metricsRegistered to be true when feature is enabled")
	}

	// Test that metric operations don't panic
	pool.incTokenizerRequests("test-model")
	pool.incTokenizerCreationSuccesses()
	pool.incTokenizerCreationFailures()
	pool.incUnhealthyTokenizers()
	pool.incActiveTokenizers()
	pool.decActiveTokenizers()
	pool.setActiveTokenizers(5)
	pool.observeTokenizerLatency("test-model", 100*time.Millisecond)
}

func TestTokenizerPoolMetricsNoOpWhenNotInitialized(t *testing.T) {
	// Create pool with feature disabled
	config := TokenizerPoolConfig{
		EnableVLLMRemote: false,
		DefaultTokenizer: &simpleTokenizer{},
	}

	pool := NewTokenizerPool(config, nil)
	defer func() { _ = pool.Close() }()

	// All operations should be no-ops and not panic
	pool.incTokenizerRequests("test-model")
	pool.incTokenizerCreationSuccesses()
	pool.incTokenizerCreationFailures()
	pool.incUnhealthyTokenizers()
	pool.incActiveTokenizers()
	pool.decActiveTokenizers()
	pool.setActiveTokenizers(5)
	pool.observeTokenizerLatency("test-model", 100*time.Millisecond)

	// Verify GetTokenizer works without metrics
	tok := pool.GetTokenizer("test-model", nil)
	if tok == nil {
		t.Fatal("Expected to get default tokenizer")
	}
}

func TestTokenizerPoolMetricsUnregisterOnClose(t *testing.T) {
	// Create pool with feature enabled
	config := TokenizerPoolConfig{
		EnableVLLMRemote:  true,
		EndpointTemplate:  "http://%s:8000",
		DefaultTokenizer:  &simpleTokenizer{},
		HealthCheckPeriod: 0, // Disable health check for testing
	}

	pool := NewTokenizerPool(config, nil)

	// Verify metrics were created
	if pool.metrics == nil {
		t.Fatal("Expected metrics to be created when feature is enabled")
	}

	// Close the pool which should unregister metrics
	err := pool.Close()
	if err != nil {
		t.Fatalf("Failed to close pool: %v", err)
	}

	// The unregister call should have been made (we can't easily verify it was successful
	// without mocking Prometheus, but at least verify it doesn't panic)
}

func TestTokenizerPoolConcurrentMetricsAccess(t *testing.T) {
	// Create pool with feature enabled
	config := TokenizerPoolConfig{
		EnableVLLMRemote:  true,
		EndpointTemplate:  "http://%s:8000",
		DefaultTokenizer:  &simpleTokenizer{},
		HealthCheckPeriod: 0, // Disable health check for testing
	}

	pool := NewTokenizerPool(config, nil)
	defer func() { _ = pool.Close() }()

	// Run concurrent operations
	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func(id int) {
			for j := 0; j < 100; j++ {
				model := "test-model-" + string(rune(id))
				pool.incTokenizerRequests(model)
				pool.observeTokenizerLatency(model, time.Duration(j)*time.Millisecond)
				pool.incActiveTokenizers()
				pool.decActiveTokenizers()
				if j%10 == 0 {
					pool.incTokenizerCreationSuccesses()
				}
				if j%15 == 0 {
					pool.incTokenizerCreationFailures()
				}
			}
			done <- true
		}(i)
	}

	// Wait for all goroutines to complete
	for i := 0; i < 10; i++ {
		<-done
	}
}
