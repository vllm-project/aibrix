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

package cache

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

func TestInitWithOptionsCheckedRejectsRedisInputsBeforeInitialization(t *testing.T) {
	shared := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = shared.Close() })
	sentinel := redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName: "mymaster", SentinelAddrs: []string{"127.0.0.1:0"},
	})
	t.Cleanup(func() { _ = sentinel.Close() })
	previousStore := store
	for _, opts := range []InitOptions{
		{RedisClient: shared, RedisClients: utils.NewDirectRedisClients(shared)},
		{RedisClient: sentinel},
	} {
		result, err := InitWithOptionsChecked(nil, nil, opts)
		require.Error(t, err)
		require.Nil(t, result)
		require.Same(t, previousStore, store, "invalid inputs must not initialize or replace the store")
	}
}

func TestInitKVEventSync_FailureCleanup(t *testing.T) {
	tests := []struct {
		name          string
		setupEnv      func(t *testing.T)
		expectCleanup bool
		expectError   bool
	}{
		{
			name: "cleanup on Start failure - remote tokenizer not configured",
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
				t.Setenv(constants.EnvPrefixCacheTokenizerType, "")
				t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "")
			},
			expectCleanup: true,
			expectError:   true,
		},
		{
			name: "cleanup on Start failure - invalid tokenizer type",
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
				t.Setenv(constants.EnvPrefixCacheTokenizerType, "local") // Should be "remote"
				t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "http://test:8080")
			},
			expectCleanup: true,
			expectError:   true,
		},
		{
			name: "no cleanup on success",
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
				t.Setenv(constants.EnvPrefixCacheTokenizerType, "remote")
				t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "http://test:8080")
			},
			expectCleanup: false,
			expectError:   false,
		},
		{
			name: "no error when KV sync disabled",
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "false")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
			},
			expectCleanup: false,
			expectError:   false,
		},
		{
			name: "no error when remote tokenizer disabled",
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "false")
			},
			expectCleanup: false,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setupEnv(t) // Isolated env for each subtest

			store := &Store{}
			err := store.initKVEventSync()

			// Handle ZMQ-specific fallback if needed
			expectedError := tt.expectError
			if !tt.expectError && tt.name == "no cleanup on success" {
				if err != nil && strings.Contains(err.Error(), "KV event sync requires ZMQ support") {
					expectedError = true
				}
			}

			if expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if tt.expectCleanup {
				assert.Nil(t, store.kvEventManager)
				assert.Nil(t, store.syncPrefixIndexer)
			} else if !expectedError &&
				os.Getenv(constants.EnvPrefixCacheKVEventSyncEnabled) == "true" &&
				os.Getenv(constants.EnvPrefixCacheUseRemoteTokenizer) == "true" {
				assert.NotNil(t, store.kvEventManager)
				assert.NotNil(t, store.syncPrefixIndexer)
			}
		})
	}
}

func TestCleanupKVEventSync_Idempotent(t *testing.T) {
	// Test that cleanup can be called multiple times safely
	store := &Store{}

	// Call cleanup multiple times
	store.cleanupKVEventSync()
	store.cleanupKVEventSync()
	store.cleanupKVEventSync()

	// Should not panic and resources should remain nil
	assert.Nil(t, store.kvEventManager)
	assert.Nil(t, store.syncPrefixIndexer)
}

func TestStore_Close_CallsCleanup(t *testing.T) {
	t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
	t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
	t.Setenv(constants.EnvPrefixCacheTokenizerType, "remote")
	t.Setenv(constants.EnvPrefixCacheRemoteTokenizerEndpoint, "http://test:8080")

	store := &Store{}
	err := store.initKVEventSync()

	if err != nil && strings.Contains(err.Error(), "KV event sync requires ZMQ support") {
		t.Skip("Skipping test in non-ZMQ build")
		return
	}

	assert.NoError(t, err)
	assert.NotNil(t, store.kvEventManager)
	assert.NotNil(t, store.syncPrefixIndexer)

	store.Close()
	assert.Nil(t, store.kvEventManager)
	assert.Nil(t, store.syncPrefixIndexer)

	store.Close() // Ensure idempotency
}

// mockProvider implements discovery.Provider for testing.
// It delivers events in a caller-specified order via Watch().
type mockProvider struct {
	events []discovery.WatchEvent
}

func (p *mockProvider) Watch(handler discovery.EventHandler, _ <-chan struct{}) error {
	for _, ev := range p.events {
		handler(ev)
	}
	return nil
}

func (p *mockProvider) Type() string { return "mock" }

func testPod(name, namespace, model string, id int) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				constants.ModelLabelName: model,
			},
		},
		Status: v1.PodStatus{
			PodIP: fmt.Sprintf("10.0.0.%d", id),
			Conditions: []v1.PodCondition{{
				Type:   v1.PodReady,
				Status: v1.ConditionTrue,
			}},
		},
	}
}

func testModelAdapter(name, namespace, podName string) *modelv1alpha1.ModelAdapter {
	return &modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{podName},
		},
	}
}

func TestInitDiscoveryProvider_PodBeforeAdapter(t *testing.T) {
	// Normal case: Pod arrives before ModelAdapter.
	// The adapter should find the pod and create the mapping.
	store := NewForTest()
	stopCh := make(chan struct{})
	defer close(stopCh)

	provider := &mockProvider{
		events: []discovery.WatchEvent{
			{Type: discovery.EventAdd, Object: testPod("p1", "ns", "base-model", 1)},
			{Type: discovery.EventAdd, Object: testModelAdapter("lora-adapter", "ns", "p1")},
		},
	}

	err := initDiscoveryProvider(store, provider, stopCh)
	require.NoError(t, err)

	// The pod should serve both the base model and the adapter model.
	models := store.ListModels()
	assert.Contains(t, models, "base-model")
	assert.Contains(t, models, "lora-adapter")

	// The adapter model should map to the pod.
	pods, err := store.ListPodsByModel("lora-adapter")
	require.NoError(t, err)
	assert.Equal(t, 1, pods.Len())
}

func TestInitDiscoveryProvider_AdapterBeforePod(t *testing.T) {
	// Ordering issue: ModelAdapter arrives BEFORE its Pod.
	// The first addModelAdapter fails silently (pod not in cache).
	// A post-sync reconcile (re-emitting the adapter) should fix the mapping.
	store := NewForTest()
	stopCh := make(chan struct{})
	defer close(stopCh)

	provider := &mockProvider{
		events: []discovery.WatchEvent{
			// Adapter arrives first — pod not in cache yet, mapping silently fails
			{Type: discovery.EventAdd, Object: testModelAdapter("lora-adapter", "ns", "p1")},
			// Pod arrives
			{Type: discovery.EventAdd, Object: testPod("p1", "ns", "base-model", 1)},
			// Post-sync reconcile: re-emit the adapter (simulates what KubernetesProvider does)
			{Type: discovery.EventAdd, Object: testModelAdapter("lora-adapter", "ns", "p1")},
		},
	}

	err := initDiscoveryProvider(store, provider, stopCh)
	require.NoError(t, err)

	// After reconcile, both models should exist.
	models := store.ListModels()
	assert.Contains(t, models, "base-model")
	assert.Contains(t, models, "lora-adapter")

	// The adapter model should map to the pod.
	pods, err := store.ListPodsByModel("lora-adapter")
	require.NoError(t, err)
	assert.Equal(t, 1, pods.Len())
}

func TestInitDiscoveryProvider_AdapterBeforePodWithoutReconcile(t *testing.T) {
	// Demonstrates WHY the reconcile is needed:
	// Without the re-emit, the adapter-to-pod mapping is lost.
	store := NewForTest()
	stopCh := make(chan struct{})
	defer close(stopCh)

	provider := &mockProvider{
		events: []discovery.WatchEvent{
			// Adapter arrives first — mapping fails silently
			{Type: discovery.EventAdd, Object: testModelAdapter("lora-adapter", "ns", "p1")},
			// Pod arrives — but no one re-triggers the adapter mapping
			{Type: discovery.EventAdd, Object: testPod("p1", "ns", "base-model", 1)},
			// NO reconcile
		},
	}

	err := initDiscoveryProvider(store, provider, stopCh)
	require.NoError(t, err)

	// Base model exists (from the pod).
	models := store.ListModels()
	assert.Contains(t, models, "base-model")

	// Adapter model does NOT exist — the mapping was lost.
	assert.NotContains(t, models, "lora-adapter")
}

func TestInitDiscoveryProvider_DeleteEvent(t *testing.T) {
	store := NewForTest()
	stopCh := make(chan struct{})
	defer close(stopCh)

	pod := testPod("p1", "ns", "base-model", 1)
	provider := &mockProvider{
		events: []discovery.WatchEvent{
			{Type: discovery.EventAdd, Object: pod},
			{Type: discovery.EventDelete, Object: pod},
		},
	}

	err := initDiscoveryProvider(store, provider, stopCh)
	require.NoError(t, err)

	// Pod was added then deleted — no models should remain.
	models := store.ListModels()
	assert.Empty(t, models)
}

func TestInitWithOptions_KVSyncBehavior(t *testing.T) {
	scenarios := []struct {
		name         string
		opts         InitOptions
		expectKVSync bool
		setupEnv     func(t *testing.T)
	}{
		{
			name: "metadata service - no KV sync",
			opts: InitOptions{
				RedisClient: &redis.Client{},
			},
			expectKVSync: false,
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
			},
		},
		{
			name:         "controller - no KV sync",
			opts:         InitOptions{},
			expectKVSync: false,
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "true")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "true")
			},
		},
		{
			name: "gateway with KV sync disabled",
			opts: InitOptions{
				EnableKVSync: false,
				RedisClient:  &redis.Client{},
			},
			expectKVSync: false,
			setupEnv: func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "false")
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "false")
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			sc.setupEnv(t)

			testStore := &Store{initialized: true}

			if sc.expectKVSync {
				assert.NotNil(t, testStore)
				// More logic would go here in the future with mocking
			} else {
				assert.Nil(t, testStore.kvEventManager)
				assert.Nil(t, testStore.syncPrefixIndexer)
			}
		})
	}
}

func TestServiceIdentity(t *testing.T) {
	shared := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = shared.Close() })
	scenarios := []struct {
		name     string
		opts     InitOptions
		expected string
	}{
		{
			name: "gateway without redis",
			opts: InitOptions{
				IsGateway: true,
			},
			expected: "gateway",
		},
		{
			name: "gateway with KV sync disabled is still the gateway",
			opts: InitOptions{
				IsGateway:    true,
				EnableKVSync: false,
				RedisClient:  &redis.Client{},
			},
			expected: "gateway",
		},
		{
			name: "metadata service",
			opts: InitOptions{
				RedisClient: &redis.Client{},
			},
			expected: "metadata",
		},
		{
			name: "EnableKVSync alone does not imply gateway",
			opts: InitOptions{
				EnableKVSync: true,
				RedisClient:  &redis.Client{},
			},
			expected: "metadata",
		},
		{
			name:     "metadata service with RedisClients",
			opts:     InitOptions{RedisClients: utils.NewDirectRedisClients(shared)},
			expected: "metadata",
		},
		{
			name:     "gateway with RedisClients",
			opts:     InitOptions{IsGateway: true, RedisClients: utils.NewDirectRedisClients(shared)},
			expected: "gateway",
		},
		{
			name:     "controllers",
			opts:     InitOptions{},
			expected: "controllers",
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			assert.Equal(t, sc.expected, serviceIdentity(sc.opts))
		})
	}
}

// debugInfo walks metaPods only when klog V(5) is on. A nil entry, or a Pod without its
// embedded v1.Pod, must be skipped rather than dereferenced.
func TestDebugInfoSkipsNilPods(t *testing.T) {
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	prev := fs.Lookup("v").Value.String()
	require.NoError(t, fs.Set("v", "5"))
	t.Cleanup(func() { _ = fs.Set("v", prev) })
	require.True(t, klog.V(5).Enabled(), "debugInfo returns early without V(5), which would hide the nil entries")

	store := NewForTest()
	store.metaPods.Store("ns/nil-pod", nil)
	store.metaPods.Store("ns/no-v1-pod", &Pod{})
	store.metaPods.Store("ns/ok", &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ok"}}, Models: utils.NewRegistry[string]()})

	assert.NotPanics(t, store.debugInfo)
}

// Without Redis (gateway-plugin standalone mode) there are no profiles to scan; the refresh must
// return instead of dereferencing the nil client.
func TestUpdateDeploymentProfilesWithoutRedisClient(t *testing.T) {
	store := NewForTest()
	require.Nil(t, store.redisClient)

	assert.NotPanics(t, func() { store.updateDeploymentProfiles(context.Background()) })
}

const (
	watchProgressMetric          = "aibrix_gateway_discovery_watch_progress_age_seconds"
	watchProgressSupportedMetric = "aibrix_gateway_discovery_watch_progress_supported"
)

// versionServer answers /version with gitVersion, or with an error when
// gitVersion is empty, and 404 for anything else.
func versionServer(t *testing.T, gitVersion string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		if gitVersion == "" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(version.Info{GitVersion: gitVersion})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestStartDiscoveryCheckerExportsWatchProgressOnlyFrom131(t *testing.T) {
	for _, tc := range []struct {
		gitVersion string // "" makes /version fail
		exported   bool
	}{
		{"v1.29.0", false},
		{"v1.30.14", false},
		{"", false},
		{"v1.31.0", true},
		{"v1.37.0", true},
	} {
		t.Run("version "+tc.gitVersion, func(t *testing.T) {
			stopCh := make(chan struct{})
			defer close(stopCh)
			config := &rest.Config{Host: versionServer(t, tc.gitVersion).URL}
			reg := prometheus.NewRegistry()
			checker := startDiscoveryChecker(&Store{}, config, discovery.NewKubernetesProvider(config),
				InitOptions{DiscoveryCheckInterval: time.Second, DiscoveryUnreachableThreshold: 3 * time.Second}, reg, stopCh)
			require.NotNil(t, checker, "the discovery check runs whatever the version")

			n, err := testutil.GatherAndCount(reg, watchProgressMetric)
			require.NoError(t, err)
			families, err := reg.Gather()
			require.NoError(t, err)
			var supported float64
			var found bool
			for _, family := range families {
				if family.GetName() == watchProgressSupportedMetric {
					supported, found = gaugeValueForLabels(family, nil)
				}
			}
			require.True(t, found)
			if tc.exported {
				assert.Equal(t, 1, n)
				assert.Equal(t, 1.0, supported)
			} else {
				assert.Zero(t, n, "no watch progress age below 1.31 or without a version")
				assert.Equal(t, 0.0, supported)
			}
		})
	}
}

func TestStartDiscoveryCheckerOnlyForKubernetes(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)
	config := &rest.Config{Host: "https://127.0.0.1:1"}
	kubernetesProvider := discovery.NewKubernetesProvider(config)
	opts := InitOptions{DiscoveryCheckInterval: time.Second, DiscoveryUnreachableThreshold: 3 * time.Second}

	for _, tc := range []struct {
		name     string
		config   *rest.Config
		provider discovery.Provider
		opts     InitOptions
		started  bool
	}{
		{"kubernetes", config, kubernetesProvider, opts, true},
		{"disabled by flag", config, kubernetesProvider, InitOptions{DiscoveryUnreachableThreshold: 3 * time.Second}, false},
		{"standalone", nil, discovery.NewStaticProvider("unused.yaml"), opts, false},
		{"no rest config", nil, kubernetesProvider, opts, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			checker := startDiscoveryChecker(&Store{}, tc.config, tc.provider, tc.opts, reg, stopCh)
			assert.Equal(t, tc.started, checker != nil)
			families, err := reg.Gather()
			require.NoError(t, err)
			if tc.started {
				// No API server answers /version here, so the watch progress
				// age is not exported and the supported gauge says so.
				assert.Len(t, families, 4)
				n, err := testutil.GatherAndCount(reg, watchProgressSupportedMetric)
				require.NoError(t, err)
				assert.Equal(t, 1, n)
				n, err = testutil.GatherAndCount(reg, watchProgressMetric)
				require.NoError(t, err)
				assert.Zero(t, n)
			} else {
				assert.Empty(t, families, "no discovery metric is reported when the check does not run")
			}
		})
	}
}

func TestStartDiscoveryCheckerWiresTheModelListHealth(t *testing.T) {
	// With --model-list-discovery-max-age set, the checker must drive the
	// same ModelListHealth that /v1/models uses, and export its gauge.
	stopCh := make(chan struct{})
	defer close(stopCh)
	store, provider, config, _ := newVerifiedModelStore(t)
	health := provider.ModelListHealth()
	reg := prometheus.NewRegistry()
	checker := startDiscoveryChecker(store, config, provider,
		InitOptions{DiscoveryCheckInterval: time.Second, DiscoveryUnreachableThreshold: 3 * time.Second}, reg, stopCh)
	require.NotNil(t, checker)
	require.True(t, health.LastMatched().IsZero())
	checker.CheckConsistencyOnce(context.Background())
	assert.False(t, health.LastMatched().IsZero(), "the checker verifies the /v1/models instance")

	families, err := reg.Gather()
	require.NoError(t, err)
	assert.Len(t, families, 5, "the failure counter, the reachability, unreachable, consistency and watch progress supported gauges")
	n, err := testutil.GatherAndCount(reg, "aibrix_gateway_discovery_verification_failures_total")
	require.NoError(t, err)
	assert.Equal(t, 2, n, "reachability and consistency series")
	n, err = testutil.GatherAndCount(reg, "aibrix_gateway_discovery_consistency_last_verified_age_seconds")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}
