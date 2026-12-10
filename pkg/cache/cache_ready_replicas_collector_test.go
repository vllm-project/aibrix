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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestReadyReplicasCollector_LabelsRolesQuarantineAndLoRA(t *testing.T) {
	store := NewForTest()
	store.SetPodQuarantineChecker(testQuarantineChecker{
		quarantined: map[string]bool{"llama-q": true},
	})

	// 2 ready + 1 quarantined + 1 NotReady aggregated pods on same tuple.
	aggLabels := map[string]string{
		constants.ModelLabelServingConfig: "awq-tp2",
		constants.ModelLabelGPUSKU:        "h100-80gb",
		constants.ModelLabelEngine:        "vllm",
	}
	store.addPod(makeReadyReplicasPod("llama-0", "llama-8b", "10.0.0.1", true, aggLabels))
	store.addPod(makeReadyReplicasPod("llama-1", "llama-8b", "10.0.0.2", true, aggLabels))
	store.addPod(makeReadyReplicasPod("llama-q", "llama-8b", "10.0.0.3", true, aggLabels))
	store.addPod(makeReadyReplicasPod("llama-nr", "llama-8b", "10.0.0.4", false, aggLabels))
	// Multi-node worker (pod-group-index=1) has no HTTP server and must not be counted.
	workerLabels := map[string]string{
		constants.ModelLabelServingConfig: "awq-tp2",
		constants.ModelLabelGPUSKU:        "h100-80gb",
		constants.ModelLabelEngine:        "vllm",
		podGroupIndex:                     "1",
	}
	store.addPod(makeReadyReplicasPod("llama-worker", "llama-8b", "10.0.0.5", true, workerLabels))

	// Disaggregated PD + E+PD roles using StormService fallback for serving_config.
	store.addPod(makeReadyReplicasPod("ss-p-0", "qwen-pd", "10.0.1.1", true, map[string]string{
		stormServiceNameLabel:      "qwen-ss",
		constants.ModelLabelEngine: "sglang",
		pdRoleIdentifier:           "prefill",
	}))
	store.addPod(makeReadyReplicasPod("ss-d-0", "qwen-pd", "10.0.1.2", true, map[string]string{
		stormServiceNameLabel:      "qwen-ss",
		constants.ModelLabelEngine: "sglang",
		pdRoleIdentifier:           "decode",
	}))
	store.addPod(makeReadyReplicasPod("ss-e-0", "qwen-pd", "10.0.1.3", true, map[string]string{
		stormServiceNameLabel:      "qwen-ss",
		constants.ModelLabelEngine: "sglang",
		pdRoleIdentifier:           "encode",
	}))

	// Model named "text-encoder" without role-name=encode must stay "aggregated".
	store.addPod(makeReadyReplicasPod("text-encoder-0", "text-encoder", "10.0.2.1", true, map[string]string{
		"app.kubernetes.io/name": "embed-deploy",
	}))

	// NotReady-only model still exports 0 so dashboards drop cleanly to zero.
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

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))

	expected := `# HELP aibrix_gateway_ready_replicas Number of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode as observed by this gateway.
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="down-model",serving_config="unattributed"} 0
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="text-encoder",serving_config="embed-deploy"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="h100-80gb",model="llama-8b",serving_config="awq-tp2"} 2
aibrix_gateway_ready_replicas{deployment_mode="decode",engine="sglang",gpu_type="unknown",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="encode",engine="sglang",gpu_type="unknown",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="prefill",engine="sglang",gpu_type="unknown",model="qwen-pd",serving_config="qwen-ss"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))
}

func TestReadyReplicasCollector_ModelClaimResolvedEngine(t *testing.T) {
	store := NewForTest()
	claimPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-0",
			Namespace: "inference",
			Labels: map[string]string{
				constants.ModelPoolLabelEnabled:   constants.ModelPoolLabelEnabledValue,
				constants.ModelLabelServingConfig: "pool-h100",
				constants.ModelLabelGPUSKU:        "h100",
			},
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "claim-a": `{"model":"claimed-llm","port":9001,"state":"active"}`,
			},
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

	// Simulate scrape detecting vllm (even when metricPod label was not rewritten).
	target.mu.Lock()
	target.detectedEngine = "vllm"
	target.mu.Unlock()

	require.Equal(t, "vllm", store.ResolvedPodEngine(claimPod, "claimed-llm"))

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))
	expected := `# HELP aibrix_gateway_ready_replicas Number of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode as observed by this gateway.
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="h100",model="claimed-llm",serving_config="pool-h100"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))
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
