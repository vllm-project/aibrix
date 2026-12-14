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

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestTargetAddressUsesModelClaimPort(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "algo", "qwen-0.5b", "msg", "r1", "")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p1",
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "qwen": `{"model":"qwen-0.5b","port":9001}`,
				constants.ModelClaimPodAnnotationPrefix + "llm":  `{"model":"llama-1b","port":9002}`,
			},
		},
		Status: v1.PodStatus{PodIP: "10.0.0.9"},
	}
	ctx.SetTargetPod(pod)
	assert.Equal(t, "10.0.0.9:9001", ctx.TargetAddress())

	ctx2 := NewRoutingContext(context.Background(), "algo", "llama-1b", "msg", "r2", "")
	ctx2.SetTargetPod(pod)
	assert.Equal(t, "10.0.0.9:9002", ctx2.TargetAddress())
}

func TestTargetAddressFallsBackToLabel(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "algo", "other-model", "msg", "r1", "")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "p1",
			Labels: map[string]string{constants.ModelLabelPort: "8000"},
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "qwen": `{"model":"qwen-0.5b","port":9001}`,
			},
		},
		Status: v1.PodStatus{PodIP: "10.0.0.9"},
	}
	ctx.SetTargetPod(pod)
	assert.Equal(t, "10.0.0.9:8000", ctx.TargetAddress())
}

// A known ModelClaim model held at the non-routable marker (port 0) must not
// fall back to the default deployment port on the warm pool pod.
func TestTargetAddressPortZeroIsNotRoutable(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "algo", "qwen-0.5b", "msg", "r1", "")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "p1",
			Labels: map[string]string{constants.ModelLabelPort: "8000"},
			Annotations: map[string]string{
				constants.ModelClaimPodAnnotationPrefix + "qwen": `{"model":"qwen-0.5b","port":0}`,
			},
		},
		Status: v1.PodStatus{PodIP: "10.0.0.9"},
	}
	ctx.SetTargetPod(pod)
	assert.Equal(t, "", ctx.TargetAddress())
}

// An IPv6 pod IP must be bracketed, or the host:port is ambiguous and Envoy cannot
// connect to it. Every way the address is built is covered: a ModelClaim port, the
// port label, and a port a router set explicitly.
func TestTargetAddressBracketsIPv6(t *testing.T) {
	const ip = "2001:db8::1"
	claim := map[string]string{
		constants.ModelClaimPodAnnotationPrefix + "qwen": `{"model":"qwen-0.5b","port":9001}`,
	}
	tests := []struct {
		name        string
		model       string
		annotations map[string]string
		targetPort  int
		want        string
	}{
		{name: "modelclaim port", model: "qwen-0.5b", annotations: claim, want: "[2001:db8::1]:9001"},
		{name: "label port", model: "other-model", want: "[2001:db8::1]:8000"},
		{name: "explicit target port", model: "other-model", targetPort: 9100, want: "[2001:db8::1]:9100"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := NewRoutingContext(context.Background(), "algo", tc.model, "msg", "r1", "")
			defer ctx.Delete()
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "p1",
					Labels:      map[string]string{constants.ModelLabelPort: "8000"},
					Annotations: tc.annotations,
				},
				Status: v1.PodStatus{PodIP: ip},
			}
			ctx.SetTargetPod(pod)
			if tc.targetPort != 0 {
				ctx.SetTargetPort(tc.targetPort)
			}
			assert.Equal(t, tc.want, ctx.TargetAddress())
			if tc.targetPort == 0 {
				assert.Equal(t, tc.want, ctx.PodAddress(pod), "PodAddress must match TargetAddress")
			}
		})
	}
}
