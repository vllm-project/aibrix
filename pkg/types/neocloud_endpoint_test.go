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

package types

import (
	"context"
	"testing"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodTargetAddressHonorsNeocloudRemappedEndpoints(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "qwen-vllm-0",
			Labels: map[string]string{
				"model.aibrix.ai/port": "8000",
			},
			Annotations: map[string]string{
				"cloud.aibrix.ai/endpoints": `[{"containerPort":8000,"protocol":"TCP","host":"103.196.86.118","port":53007},{"containerPort":20000,"protocol":"TCP","host":"103.196.86.118","port":53008}]`,
			},
		},
		Status: v1.PodStatus{
			PodIP: "103.196.86.118",
		},
	}

	if got := PodTargetAddress(pod, "qwen2-5-1-5b-instruct", "req-1"); got != "103.196.86.118:53007" {
		t.Fatalf("PodTargetAddress(standard) = %q, want 103.196.86.118:53007", got)
	}

	// ModelClaim route on container port 20000 also resolves its remapped port.
	pod.Annotations[constants.ModelClaimPodAnnotationPrefix+"qwen-claim"] = `{"model":"qwen-claim","port":20000,"state":"Ready"}`
	if got := PodTargetAddress(pod, "qwen-claim", "req-2"); got != "103.196.86.118:53008" {
		t.Fatalf("PodTargetAddress(modelclaim) = %q, want 103.196.86.118:53008", got)
	}

	// Explicit SetTargetPort also resolves remapped endpoints.
	rctx := NewRoutingContext(context.Background(), "random", "qwen2-5-1-5b-instruct", "", "req-explicit", "")
	rctx.SetTargetPod(pod)
	rctx.SetTargetPort(8000)
	if got := rctx.TargetAddress(); got != "103.196.86.118:53007" {
		t.Fatalf("TargetAddress(explicit port 8000) = %q, want 103.196.86.118:53007", got)
	}

	// Unmapped container port falls back to PodIP:containerPort (including IPv6).
	pod.Labels["model.aibrix.ai/port"] = "9000"
	if got := PodTargetAddress(pod, "other-model", "req-3"); got != "103.196.86.118:9000" {
		t.Fatalf("PodTargetAddress(unmapped) = %q, want 103.196.86.118:9000", got)
	}

	ipv6Pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ipv6-pod", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status:     v1.PodStatus{PodIP: "2001:db8::1"},
	}
	if got := PodTargetAddress(ipv6Pod, "other-model", "req-ipv6"); got != "[2001:db8::1]:8000" {
		t.Fatalf("PodTargetAddress(ipv6 fallback) = %q, want [2001:db8::1]:8000", got)
	}

	// Malformed annotation falls back gracefully to PodIP:containerPort.
	pod.Annotations["cloud.aibrix.ai/endpoints"] = "not-json"
	if got := PodTargetAddress(pod, "other-model", "req-4"); got != "103.196.86.118:9000" {
		t.Fatalf("PodTargetAddress(malformed) = %q, want 103.196.86.118:9000", got)
	}
}

func TestFilterRoutablePodsGuardsUnmappedNeocloudPods(t *testing.T) {
	readyCond := []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}

	normalPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "normal-pod"},
		Status:     v1.PodStatus{PodIP: "10.0.0.10", Conditions: readyCond},
	}
	unmappedNeocloud := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "neocloud-pending-endpoints",
			Labels:      map[string]string{"model.aibrix.ai/port": "8000"},
			Annotations: map[string]string{"cloud.aibrix.ai/provider": "runpod"},
		},
		Status: v1.PodStatus{PodIP: "103.196.86.118", Conditions: readyCond},
	}
	wrongPortNeocloud := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "neocloud-wrong-port",
			Labels: map[string]string{"model.aibrix.ai/port": "8000"},
			Annotations: map[string]string{
				"cloud.aibrix.ai/provider":  "runpod",
				"cloud.aibrix.ai/endpoints": `[{"containerPort":9000,"protocol":"TCP","host":"103.196.86.118","port":53007}]`,
			},
		},
		Status: v1.PodStatus{PodIP: "103.196.86.118", Conditions: readyCond},
	}
	mappedNeocloud := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "neocloud-ready",
			Labels: map[string]string{"model.aibrix.ai/port": "8000"},
			Annotations: map[string]string{
				"cloud.aibrix.ai/provider":  "runpod",
				"cloud.aibrix.ai/endpoints": `[{"containerPort":8000,"protocol":"TCP","host":"103.196.86.118","port":53007}]`,
			},
		},
		Status: v1.PodStatus{PodIP: "103.196.86.118", Conditions: readyCond},
	}

	routable := utils.FilterRoutablePods([]*v1.Pod{normalPod, unmappedNeocloud, wrongPortNeocloud, mappedNeocloud})
	if len(routable) != 2 || routable[0].Name != "normal-pod" || routable[1].Name != "neocloud-ready" {
		names := make([]string, 0, len(routable))
		for _, p := range routable {
			names = append(names, p.Name)
		}
		t.Fatalf("FilterRoutablePods() = %v, want [normal-pod neocloud-ready]", names)
	}
}
