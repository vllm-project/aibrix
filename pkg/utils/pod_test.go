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
package utils

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/vllm-project/aibrix/pkg/constants"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

func genPods(cnt int, readyCnt int) []*v1.Pod {
	readyMap := make([]int, cnt) // 0: ready, 1: no ip, 2: unready, 3: terminated
	for i := readyCnt; i < cnt; i++ {
		readyMap[i] = rand.Intn(3) + 1
	}
	// Random permutation
	for i := cnt - 1; i > 0; i-- {
		j := rand.Intn(i + 1)                               // Generate a random index from 0 to i (inclusive)
		readyMap[i], readyMap[j] = readyMap[j], readyMap[i] // Swap elements
	}

	pods := make([]*v1.Pod, 0, cnt)
	for i := 0; i < cnt; i++ {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("p%d", i+1),
			},
			Status: v1.PodStatus{
				PodIP: fmt.Sprintf("10.0.0.%d", i+1),
				Conditions: []v1.PodCondition{
					{
						Type:   v1.PodReady,
						Status: v1.ConditionTrue,
					},
				},
			},
		}
		switch readyMap[i] {
		case 1:
			pod.Status.PodIP = ""
		case 2:
			pod.Status.Conditions[0].Status = v1.ConditionFalse
		case 3:
			pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}
		pods = append(pods, pod)
	}
	return pods
}

func TestFilterReadyPodExcludesDrainingPod(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{constants.PodDrainingAnnotationKey: "true"},
		},
		Status: v1.PodStatus{
			PodIP: "10.0.0.1",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}

	if FilterReadyPod(pod) {
		t.Fatalf("expected draining pod to be excluded from ready routing filter")
	}
}

// Sample ray cluser head:
//
//	apiVersion: v1
//	kind: Pod
//	metadata:
//	  creationTimestamp: "2025-06-23T21:31:29Z"
//	  generateName: qwen-coder-7b-instruct-77d9bbd669-s68dw-head-
//	  labels:
//	    app.kubernetes.io/created-by: kuberay-operator
//	    app.kubernetes.io/name: kuberay
//	    bke.prometheus.stack/scrape: "true"
//	    model.aibrix.ai/name: qwen-coder-7b-instruct
//	    orchestration.aibrix.ai/raycluster-fleet-name: qwen-coder-7b-instruct
//	    pod-template-hash: 77d9bbd669
//	    ray.io/cluster: qwen-coder-7b-instruct-77d9bbd669-s68dw
//	    ray.io/cluster-dashboard: qwen-coder-7b-instruct-77d9bbd669-s68dw-dashboard
//	    ray.io/group: headgroup
//	    ray.io/identifier: qwen-coder-7b-instruct-77d9bbd669-s68dw-head
//	    ray.io/is-ray-node: "yes"
//	    ray.io/node-type: head
//	  name: qwen-coder-7b-instruct-77d9bbd669-s68dw-head-hzmsf
//	  namespace: aibrix-system
//	  ownerReferences:
//	  - apiVersion: ray.io/v1alpha1
//	    blockOwnerDeletion: true
//	    controller: true
//	    kind: RayCluster
//	    name: qwen-coder-7b-instruct-77d9bbd669-s68dw
//	    uid: b51b8718-f517-4dd6-a5c5-50695fe54944
//	  resourceVersion: "6389111448"
//	  selfLink: /api/v1/namespaces/aibrix-system/pods/qwen-coder-7b-instruct-77d9bbd669-s68dw-head-hzmsf
//	  uid: 6e8a0d75-1b06-4fdf-8b87-5a852574e353
func getRayClusterHead(withLabel bool) *v1.Pod {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				DeploymentIdentifier: "kuberay",
				"ray.io/is-ray-node": "yes",
				"ray.io/node-type":   "head",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "RayCluster",
					Name: "qwen-coder-7b-instruct-by-owner-77d9bbd669-s68dw",
				},
			},
		},
	}
	if withLabel {
		pod.Labels[ReyClusterFleetIdentifier] = "qwen-coder-7b-instruct-by-label"
	}
	return pod
}

var _ = Describe("Pod", func() {
	It("should FilterRoutablePodsInPlace return sames as FilterRoutablePods", func() {
		original := genPods(100, 75)
		expected := FilterRoutablePods(original)
		Expect(len(expected)).To(Equal(75))

		modified := FilterRoutablePodsInPlace(original)

		Expect(modified[0]).To(BeIdenticalTo(original[0]))
		Expect(cap(modified)).To(Equal(cap(original)))
		Expect(len(modified)).NotTo(Equal(len(original)))

		Expect(modified).To(Equal(expected))
	})

	Describe("DeploymentNameFromPod", func() {

		It("should return correct deployment name from pod labels", func() {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						DeploymentIdentifier: "test-deployment",
					},
				},
			}
			expected := "test-deployment"
			result := DeploymentNameFromPod(pod)
			Expect(result).To(Equal(expected))
		})

		It("should return correct deployment name from ReplicaSet ownerReferences", func() {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind: "ReplicaSet",
							Name: "mock-llama2-7b-754558b67c",
						},
					},
				},
			}
			expected := "mock-llama2-7b"
			result := DeploymentNameFromPod(pod)
			Expect(result).To(Equal(expected))
		})

		It("should return correct rayclusterfleet name from pod labels", func() {
			pod := getRayClusterHead(true)
			expected := "qwen-coder-7b-instruct-by-label"
			result := DeploymentNameFromPod(pod)
			Expect(result).To(Equal(expected))
		})

		It("should return correct rayclusterfleet name from pod ownerReferences", func() {
			pod := getRayClusterHead(false)
			expected := "qwen-coder-7b-instruct-by-owner"
			result := DeploymentNameFromPod(pod)
			Expect(result).To(Equal(expected))
		})

		It("should DeploymentNameFromPod return empty string if no valid source found", func() {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels:          map[string]string{},
					OwnerReferences: []metav1.OwnerReference{},
				},
			}
			expected := ""
			result := DeploymentNameFromPod(pod)
			Expect(result).To(Equal(expected))
		})
	})
})

func TestModePortForPod(t *testing.T) {
	testcases := []struct {
		message      string
		pod          *v1.Pod
		expectedPort int64
	}{
		{
			message: "read port from pod labels",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p1",
					Labels: map[string]string{
						constants.ModelLabelPort: "9000",
					},
				},
			},
			expectedPort: 9000,
		},
		{
			message: "incorrect model port label value",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p1",
					Labels: map[string]string{
						constants.ModelLabelPort: "port",
					},
				},
			},
			expectedPort: 8000,
		},
		{
			message: "return default port if not configured in pod labels",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "p1",
					Labels: map[string]string{},
				},
			},
			expectedPort: 8000,
		},
		{
			message: "return default port if no label is present",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p1",
				},
			},
			expectedPort: 8000,
		},
	}

	for _, tt := range testcases {
		assert.Equal(t, tt.expectedPort, GetModelPortForPod("1", tt.pod), tt.message)
	}
}

// The gateway resolves the model port on every request, so a pod without the
// label falls back to the default port without warning each time.
func TestModelPortForPodLogging(t *testing.T) {
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	assert.Equal(t, int64(8000), GetModelPortForPod("1", pod))
	assert.Empty(t, logs.String(), "a missing port label must not warn")

	// An invalid value is a real misconfiguration: it keeps its warning, which
	// also shows that the capture above is wired up.
	logs.Reset()
	pod.Labels = map[string]string{constants.ModelLabelPort: "port"}
	assert.Equal(t, int64(8000), GetModelPortForPod("1", pod))
	assert.Contains(t, logs.String(), "has incorrect value")
}

func TestFilterPodsByLabelSelector(t *testing.T) {
	pods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p1",
				Labels: map[string]string{
					"env":  "prod",
					"tier": "frontend",
					"foo":  "bar",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p2",
				Labels: map[string]string{
					"env":  "stg",
					"tier": "backend",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p3",
				Labels: map[string]string{
					"env":  "qa",
					"tier": "frontend",
					"foo":  "baz",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "p4",
				Labels: map[string]string{}, // no labels
			},
		},
	}

	testcases := []struct {
		name          string
		expr          string
		inputPods     []*v1.Pod
		expectedNames []string
		expectError   bool
	}{
		{
			name:          "empty selector returns all pods",
			expr:          "",
			inputPods:     pods,
			expectedNames: []string{"p1", "p2", "p3", "p4"},
			expectError:   false,
		},
		{
			name:          "= selector match env=prod",
			expr:          "env=prod",
			inputPods:     pods,
			expectedNames: []string{"p1"},
			expectError:   false,
		},
		{
			name:          "!= selector exclude env=prod",
			expr:          "env!=prod",
			inputPods:     pods,
			expectedNames: []string{"p2", "p3", "p4"},
			expectError:   false,
		},
		{
			name:          "in selector env in (prod,stg)",
			expr:          "env in (prod,stg)",
			inputPods:     pods,
			expectedNames: []string{"p1", "p2"},
			expectError:   false,
		},
		{
			name:          "notin selector env notin (qa)",
			expr:          "env notin (qa)",
			inputPods:     pods,
			expectedNames: []string{"p1", "p2", "p4"},
			expectError:   false,
		},
		{
			name:          "exists selector foo",
			expr:          "foo",
			inputPods:     pods,
			expectedNames: []string{"p1", "p3"},
			expectError:   false,
		},
		{
			name:          "not exists selector !foo",
			expr:          "!foo",
			inputPods:     pods,
			expectedNames: []string{"p2", "p4"},
			expectError:   false,
		},
		{
			name:          "combined selector env=prod,tier=frontend",
			expr:          "env=prod,tier=frontend",
			inputPods:     pods,
			expectedNames: []string{"p1"},
			expectError:   false,
		},
		{
			name:        "invalid selector returns error",
			expr:        "env=prod,",
			inputPods:   pods,
			expectError: true,
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := FilterPodsByLabelSelector(tt.inputPods, tt.expr)
			if tt.expectError {
				assert.Error(t, err, tt.name)
				return
			}
			assert.NoError(t, err, tt.name)

			gotNames := make([]string, 0, len(out))
			for _, p := range out {
				gotNames = append(gotNames, p.Name)
			}
			assert.ElementsMatch(t, tt.expectedNames, gotNames, tt.name)
		})
	}
}

func TestGeneratePodKey(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		podName   string
		want      string
	}{
		{"namespace and name are joined with a slash", "default", "mypod", "default/mypod"},
		{"empty name still produces a separator", "default", "", "default/"},
		{"empty namespace still produces a separator", "", "mypod", "/mypod"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GeneratePodKey(tt.namespace, tt.podName); got != tt.want {
				t.Errorf("GeneratePodKey(%q, %q) = %q, want %q",
					tt.namespace, tt.podName, got, tt.want)
			}
		})
	}
}

func TestParsePodKey(t *testing.T) {
	// A key is only parsed when it splits into exactly two segments. Callers
	// build keys with GeneratePodKey from Kubernetes object fields, which can
	// neither be empty nor contain a slash, so the empty-segment cases below
	// record the observed behaviour rather than assert that it is desirable.
	tests := []struct {
		name          string
		key           string
		wantNamespace string
		wantName      string
		wantOK        bool
	}{
		{"well formed key is split into namespace and name", "default/mypod", "default", "mypod", true},
		// more than two segments: the length check rejects the key outright
		{"three segments are rejected", "a/b/c", "", "", false},
		// no separator at all
		{"no separator is rejected", "abc", "", "", false},
		{"empty key is rejected", "", "", "", false},
		// exactly two segments, but one of them is empty
		{"two segments with an empty name are reported as parsed", "a/", "a", "", true},
		{"two segments with an empty namespace are reported as parsed", "/name", "", "name", true},
		{"a lone separator is reported as parsed", "/", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotNamespace, gotName, gotOK := ParsePodKey(tt.key)

			if gotOK != tt.wantOK {
				t.Errorf("ParsePodKey(%q) ok = %v, want %v", tt.key, gotOK, tt.wantOK)
			}
			if gotNamespace != tt.wantNamespace {
				t.Errorf("ParsePodKey(%q) namespace = %q, want %q", tt.key, gotNamespace, tt.wantNamespace)
			}
			if gotName != tt.wantName {
				t.Errorf("ParsePodKey(%q) name = %q, want %q", tt.key, gotName, tt.wantName)
			}
		})
	}
}

func TestGenerateParsePodKeyRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		podName   string
	}{
		{"typical namespace and name", "default", "mypod"},
		{"namespace with hyphens", "kube-system", "coredns-abc123"},
		{"single character segments", "a", "b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := GeneratePodKey(tt.namespace, tt.podName)

			gotNamespace, gotName, ok := ParsePodKey(key)
			if !ok {
				t.Fatalf("ParsePodKey(%q) failed for a key built by GeneratePodKey(%q, %q)",
					key, tt.namespace, tt.podName)
			}
			if gotNamespace != tt.namespace || gotName != tt.podName {
				t.Errorf("round trip through %q returned (%q, %q), want (%q, %q)",
					key, gotNamespace, gotName, tt.namespace, tt.podName)
			}
		})
	}
}

// routableTestPod builds a pod that FilterRoutablePods accepts: it has a pod IP,
// is not terminating, is not draining, and reports the Ready condition as true.
func routableTestPod(name string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func TestSelectRandomPod(t *testing.T) {
	tests := []struct {
		name string
		pods []*v1.Pod
		// randomIndex is what the injected randomFn returns, which makes the
		// selection deterministic.
		randomIndex int
		wantPodName string
		wantErr     bool
		// wantRandomFnArg is the value randomFn is expected to receive, i.e. the
		// number of pods left after filtering. -1 means randomFn is never called.
		wantRandomFnArg int
	}{
		{
			name:            "no pods at all is an error",
			pods:            nil,
			wantErr:         true,
			wantRandomFnArg: -1,
		},
		{
			name:            "pods that are all unroutable is an error",
			pods:            []*v1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "no-ip"}}},
			wantErr:         true,
			wantRandomFnArg: -1,
		},
		{
			name:            "single routable pod is selected at index 0",
			pods:            []*v1.Pod{routableTestPod("only")},
			randomIndex:     0,
			wantPodName:     "only",
			wantRandomFnArg: 1,
		},
		{
			name:            "index returned by randomFn picks the pod",
			pods:            []*v1.Pod{routableTestPod("first"), routableTestPod("second"), routableTestPod("third")},
			randomIndex:     1,
			wantPodName:     "second",
			wantRandomFnArg: 3,
		},
		{
			name:            "last index is selectable",
			pods:            []*v1.Pod{routableTestPod("first"), routableTestPod("second"), routableTestPod("third")},
			randomIndex:     2,
			wantPodName:     "third",
			wantRandomFnArg: 3,
		},
		{
			// randomFn is handed the filtered count, not the length of the input,
			// so the unroutable pods must not widen the index range.
			name: "unroutable pods are filtered out before indexing",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "no-ip"}},
				routableTestPod("routable"),
				{ObjectMeta: metav1.ObjectMeta{Name: "also-no-ip"}},
			},
			randomIndex:     0,
			wantPodName:     "routable",
			wantRandomFnArg: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRandomFnArg := -1
			randomFn := func(n int) int {
				gotRandomFnArg = n
				return tt.randomIndex
			}

			got, err := SelectRandomPod(tt.pods, randomFn)

			if (err != nil) != tt.wantErr {
				t.Fatalf("SelectRandomPod() error = %v, wantErr %v", err, tt.wantErr)
			}
			if gotRandomFnArg != tt.wantRandomFnArg {
				t.Errorf("randomFn received %d, want %d", gotRandomFnArg, tt.wantRandomFnArg)
			}

			if tt.wantErr {
				if got != nil {
					t.Errorf("SelectRandomPod() = %v, want nil on error", got)
				}
				return
			}

			if got == nil {
				t.Fatalf("SelectRandomPod() returned nil pod without an error")
			}
			if got.Name != tt.wantPodName {
				t.Errorf("SelectRandomPod() selected %q, want %q", got.Name, tt.wantPodName)
			}
		})
	}
}
