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

package cache

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type testQuarantineChecker struct {
	quarantined map[string]bool
}

func (q testQuarantineChecker) IsQuarantined(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	return q.quarantined[pod.Name]
}

func makeReadyReplicasPod(name, model, ip string, ready bool, labels map[string]string) *v1.Pod {
	pod := requestTrackerTestPod(name, "inference", model, ip)
	if !ready {
		pod.Status.Conditions = []v1.PodCondition{
			{Type: v1.PodReady, Status: v1.ConditionFalse},
		}
	}
	for k, v := range labels {
		pod.Labels[k] = v
	}
	return pod
}

func TestReadyReplicasCollector_DerivedServingConfigNodeGPUTypeRolesQuarantineAndLoRA(t *testing.T) {
	store := NewForTest()
	stop := make(chan struct{})
	defer close(stop)

	// Fake K8s client serving GPU product labels on scheduled Nodes.
	kubeClient := fake.NewSimpleClientset(
		&v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "gpu-node-h100",
				Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3"},
			},
		},
		&v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "gpu-node-l4",
				Labels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"},
			},
		},
	)
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)
	store.SetPodQuarantineChecker(testQuarantineChecker{
		quarantined: map[string]bool{"llama-q": true},
	})

	// 2 ready + 1 quarantined + 1 NotReady aggregated pods deriving serving_config="tp2-awq"
	// from container args and gpu_type="nvidia-h100-80gb-hbm3" from scheduled Node.
	aggLabels := map[string]string{
		constants.ModelLabelEngine: "vllm",
	}
	makeVLLMPod := func(name, ip string, ready bool, extraLabels map[string]string) *v1.Pod {
		p := makeReadyReplicasPod(name, "llama-8b", ip, ready, aggLabels)
		for k, v := range extraLabels {
			p.Labels[k] = v
		}
		p.Spec.NodeName = "gpu-node-h100"
		p.Spec.Containers = []v1.Container{
			{
				Name:    "vllm",
				Command: []string{"vllm", "serve", "llama-8b"},
				Args:    []string{"-tp", "2", "--quantization", "awq"},
			},
		}
		return p
	}
	store.addPod(makeVLLMPod("llama-0", "10.0.0.1", true, nil))
	store.addPod(makeVLLMPod("llama-1", "10.0.0.2", true, nil))
	store.addPod(makeVLLMPod("llama-q", "10.0.0.3", true, nil))
	store.addPod(makeVLLMPod("llama-nr", "10.0.0.4", false, nil))
	// Multi-node worker (pod-group-index=1) has no HTTP server and must not be counted.
	store.addPod(makeVLLMPod("llama-worker", "10.0.0.5", true, map[string]string{podGroupIndex: "1"}))

	// Disaggregated PD + E+PD pods with no container args -> fallback to storm-service-name.
	for _, tc := range []struct {
		name string
		ip   string
		role string
	}{
		{"ss-p-0", "10.0.1.1", "prefill"},
		{"ss-d-0", "10.0.1.2", "decode"},
		{"ss-e-0", "10.0.1.3", "encode"},
	} {
		p := makeReadyReplicasPod(tc.name, "qwen-pd", tc.ip, true, map[string]string{
			stormServiceNameLabel:      "qwen-ss",
			constants.ModelLabelEngine: "sglang",
			pdRoleIdentifier:           tc.role,
		})
		p.Spec.NodeName = "gpu-node-l4"
		store.addPod(p)
	}

	// Pod named "text-encoder" with container args (no allowlisted flags -> "default")
	// and Pod NodeSelector fallback (unscheduled, no NodeName).
	embedPod := makeReadyReplicasPod("text-encoder-0", "text-encoder", "10.0.2.1", true, map[string]string{
		"app.kubernetes.io/name": "embed-deploy",
	})
	embedPod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-tesla-t4"}
	embedPod.Spec.Containers = []v1.Container{
		{Name: "engine", Command: []string{"vllm", "serve", "text-encoder", "--port", "8000"}},
	}
	store.addPod(embedPod)

	// Pod with no args and Deployment fallback.
	deployFallbackPod := makeReadyReplicasPod("fallback-0", "fallback-m", "10.0.2.2", true, map[string]string{
		"app.kubernetes.io/name": "fallback-deploy",
	})
	store.addPod(deployFallbackPod)

	// NotReady-only pod with no args and no workload label -> "unattributed" / "unknown", gauge = 0.
	store.addPod(makeReadyReplicasPod("down-0", "down-model", "10.0.3.1", false, nil))

	// LoRA ModelAdapter pointing to llama-8b must NOT emit a separate replica series.
	llamaBase := "llama-8b"
	store.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "lora-finance", Namespace: "inference"},
		Spec: modelv1alpha1.ModelAdapterSpec{
			BaseModel: &llamaBase,
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"llama-0"},
		},
	})
	base, ok := store.ModelBaseModel("lora-finance")
	require.True(t, ok)
	require.Equal(t, "llama-8b", base)

	// Wait for the async Node GPU prefetches to populate the cache.
	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.Lookup("gpu-node-h100") == "nvidia-h100-80gb-hbm3" &&
			store.nodeGPUTypes.Lookup("gpu-node-l4") == "nvidia-l4"
	}, 2*time.Second, 10*time.Millisecond)

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))

	expected := `# HELP aibrix_gateway_ready_replicas Number of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode as observed by this gateway.
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="nvidia-tesla-t4",model="text-encoder",serving_config="default"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="down-model",serving_config="unattributed"} 0
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="fallback-m",serving_config="fallback-deploy"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="nvidia-h100-80gb-hbm3",model="llama-8b",serving_config="tp2-awq"} 2
aibrix_gateway_ready_replicas{deployment_mode="decode",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="encode",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="prefill",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))
}

func TestReadyReplicasCollector_ModelClaimWatchedEngineArgsAndResolvedEngine(t *testing.T) {
	store := NewForTest()
	stop := make(chan struct{})
	defer close(stop)

	kubeClient := fake.NewSimpleClientset(&v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pool-node-0",
			Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100"},
		},
	})
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)

	// Watched ModelClaim supplies engineConfig.args.
	served := "claimed-llm"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "inference"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &served,
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{
					"-tp":            "2",
					"--quantization": "fp8",
				},
			},
		},
	})

	claimPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-0",
			Namespace: "inference",
			Labels: map[string]string{
				constants.ModelPoolLabelEnabled: constants.ModelPoolLabelEnabledValue,
			},
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "claim-a": `{"model":"claimed-llm","port":9001,"state":"active"}`,
			},
		},
		Spec: v1.PodSpec{
			NodeName: "pool-node-0",
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.9.1",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
	store.addPod(claimPod)

	metaPod, ok := store.metaPods.Load(utils.GeneratePodKey(claimPod.Namespace, claimPod.Name))
	require.True(t, ok)
	target := metaPod.claimMetrics["claimed-llm"]
	require.NotNil(t, target)

	// Before first scrape, unlabeled ModelClaim reports "unknown" engine.
	require.Equal(t, TelemetryUnknownLabel, store.ResolvedPodEngine(claimPod, "claimed-llm"))

	// Simulate scrape detecting vllm.
	target.mu.Lock()
	target.detectedEngine = "vllm"
	target.mu.Unlock()

	require.Equal(t, "vllm", store.ResolvedPodEngine(claimPod, "claimed-llm"))
	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.Lookup("pool-node-0") == "nvidia-h100"
	}, 2*time.Second, 10*time.Millisecond)

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))
	expected := `# HELP aibrix_gateway_ready_replicas Number of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode as observed by this gateway.
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="nvidia-h100",model="claimed-llm",serving_config="tp2-fp8"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))

	// Watched SGLang ModelClaim uses Spec.Engine ("sglang") before first scrape
	// so SGLang-specific "--tp" is parsed without waiting for scrape detection.
	sglangModel := "claimed-sglang"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-sglang", Namespace: "inference"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &sglangModel,
			Engine:    "sglang",
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"--tp": "4"},
			},
		},
	})
	sglangPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-sglang",
			Namespace: "inference",
			Labels: map[string]string{
				constants.ModelPoolLabelEnabled: constants.ModelPoolLabelEnabledValue,
			},
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "claim-sglang": `{"model":"claimed-sglang","port":9002,"state":"active"}`,
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.9.2",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
	store.addPod(sglangPod)
	require.Equal(t, "tp4", store.ResolvedPodServingConfig(sglangPod, "claimed-sglang", TelemetryUnknownLabel))
}

func TestNodeGPUTypeResolver_ForbiddenDisablesAndFallsBackToPodSpec(t *testing.T) {
	store := NewForTest()
	stop := make(chan struct{})
	defer close(stop)

	var getCalls atomic.Int32
	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls.Add(1)
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node-1", nil)
	})
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)

	pod := makeReadyReplicasPod("p-forbid", "m1", "10.0.0.9", true, nil)
	pod.Spec.NodeName = "node-1"
	pod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
	store.addPod(pod)

	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.disabled.Load()
	}, 2*time.Second, 10*time.Millisecond)

	// Subsequent lookups do not issue further Node Get calls and fall back to Pod NodeSelector.
	callsAfterDisable := getCalls.Load()
	require.Equal(t, "nvidia-l4", store.ResolvedPodGPUType(pod))
	require.Equal(t, "nvidia-l4", store.ResolvedPodGPUType(pod))
	require.Equal(t, callsAfterDisable, getCalls.Load())
}

func TestNodeGPUTypeResolver_TransientErrorBackoffAndRecovery(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)

	var getCalls atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)

	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls.Add(1)
		if failFirst.Load() {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "node-flaky")
		}
		return true, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-flaky",
				Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H200"},
			},
		}, nil
	})

	resolver := newNodeGPUTypeResolver(kubeClient, stop)
	var clockMu sync.Mutex
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	resolver.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Eventually(t, func() bool {
		resolver.mu.RLock()
		_, cached := resolver.entries["node-flaky"]
		resolver.mu.RUnlock()
		return cached
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), getCalls.Load())

	// Repeated lookups within error backoff do not trigger additional API calls.
	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Equal(t, int32(1), getCalls.Load())

	// Advance clock past error backoff and verify recovery caches the Node label.
	failFirst.Store(false)
	clockMu.Lock()
	now = now.Add(nodeGPUTypeErrorBackoff + time.Second)
	clockMu.Unlock()

	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Eventually(t, func() bool {
		return resolver.Lookup("node-flaky") == "nvidia-h200"
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(2), getCalls.Load())
}

func TestReadyReplicasCollector_InitUnregisterAndConcurrentBaseModelRace(t *testing.T) {
	store := NewForTest()
	store.addPod(makeReadyReplicasPod("p-0", "base-m", "10.0.0.1", true, nil))

	registry := prometheus.NewPedanticRegistry()
	stop := make(chan struct{})
	require.NoError(t, initReadyReplicasCollector(store, registry, stop))
	require.Error(t, initReadyReplicasCollector(store, registry, nil))

	baseName := "base-m"
	store.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "lora-race", Namespace: "inference"},
		Spec:       modelv1alpha1.ModelAdapterSpec{BaseModel: &baseName},
		Status:     modelv1alpha1.ModelAdapterStatus{Instances: []string{"p-0"}},
	})
	// Exercise concurrent Collect(), ModelBaseModel(), and ModelAdapter BaseModel writes under -race.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, err := registry.Gather()
			require.NoError(t, err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			baseName := "base-m"
			store.mu.Lock()
			store.setModelBaseModelLocked(&modelv1alpha1.ModelAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "lora-race", Namespace: "inference"},
				Spec:       modelv1alpha1.ModelAdapterSpec{BaseModel: &baseName},
			})
			store.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, _ = store.ModelBaseModel("lora-race")
		}
	}()
	wg.Wait()

	close(stop)
	require.Eventually(t, func() bool {
		return registry.Register(newReadyReplicasCollector(NewForTest())) == nil
	}, time.Second, 10*time.Millisecond)
}
