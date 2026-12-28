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
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// newPodChurnFleet returns 100 pods for each of n/100 models, named as a ReplicaSet names them.
func newPodChurnFleet(n int) []*v1.Pod {
	pods := make([]*v1.Pod, n)
	for i := range pods {
		model := fmt.Sprintf("model-%03d", i/100)
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-56f768fbcc-%05d", model, i),
				Namespace: "default",
				Labels:    map[string]string{constants.ModelLabelName: model},
			},
			Status: v1.PodStatus{PodIP: fmt.Sprintf("10.0.%d.%d", i/256, i%256)},
		}
	}
	return pods
}

func unregisterPodKeys(pods []*v1.Pod) {
	for _, pod := range pods {
		utils.UnregisterPodKey(pod.Namespace, pod.Name)
	}
}

// BenchmarkStorePodColdStart is the initial informer sync: an empty store adds every pod.
func BenchmarkStorePodColdStart(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			pods := newPodChurnFleet(n)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				store := NewForTest()
				for _, pod := range pods {
					store.addPod(pod)
				}
				b.StopTimer()
				unregisterPodKeys(pods)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkStorePodStatusUpdate is one status update of a tracked pod, which the store handles
// as a delete and re-add.
func BenchmarkStorePodStatusUpdate(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			pods := newPodChurnFleet(n)
			store := NewForTest()
			for _, pod := range pods {
				store.addPod(pod)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pod := pods[i%n]
				store.updatePod(pod, pod)
			}
			b.StopTimer()
			unregisterPodKeys(pods)
		})
	}
}
