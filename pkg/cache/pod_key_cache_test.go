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
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/utils"
)

var podKeyCacheSink string

// A pod's key is cached while the store tracks the pod, and dropped with it, so pod churn does
// not leave entries behind.
func TestStorePodKeyCacheFollowsPodLifetime(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-key-lifetime-56f768fbcc-bgrxq", Namespace: "default"}}
	allocs := func() float64 {
		return testing.AllocsPerRun(100, func() { podKeyCacheSink = utils.GeneratePodKey(pod.Namespace, pod.Name) })
	}
	assert.NotZero(t, allocs())

	store := NewWithPodsForTest([]*v1.Pod{pod}, "m")
	assert.Zero(t, allocs(), "tracked pod")

	store.deletePod(pod)
	assert.NotZero(t, allocs(), "deleted pod")
	assert.Equal(t, "default/"+pod.Name, podKeyCacheSink)
}
