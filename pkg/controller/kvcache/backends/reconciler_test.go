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

package backends

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func int32Ptr(v int32) *int32 {
	return &v
}

func makeTestDeployment(replicas *int32, containers []corev1.Container) *appsv1.Deployment {
	return &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Replicas: replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: containers,
				},
			},
		},
	}
}

func makeTestStatefulSet(replicas *int32, containers []corev1.Container) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Replicas: replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: containers,
				},
			},
		},
	}
}

func TestNeedsUpdateDeployment(t *testing.T) {
	testCases := []struct {
		name              string
		desiredReplicas   *int32
		foundReplicas     *int32
		desiredContainers []corev1.Container
		foundContainers   []corev1.Container
		expected          bool
	}{
		{
			name:            "identical replicas and containers",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			expected: false,
		},
		{
			name:            "same containers in different order should not trigger update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "watcher", Image: "aibrix/watcher:v1"},
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: false,
		},
		{
			name:            "different order with image change triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v2"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "watcher", Image: "aibrix/watcher:v1"},
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
		{
			name:            "more containers in desired triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
		{
			name:            "fewer containers in desired triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "sidecar", Image: "sidecar:v1"},
			},
			expected: true,
		},
		{
			name:            "container name changed with same image triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache-v2", Image: "aibrix/kvcache:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
		{
			name:            "replicas changed triggers update",
			desiredReplicas: int32Ptr(3),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			desired := makeTestDeployment(tc.desiredReplicas, tc.desiredContainers)
			found := makeTestDeployment(tc.foundReplicas, tc.foundContainers)
			assert.Equal(t, tc.expected, needsUpdateDeployment(desired, found))
		})
	}
}

func TestNeedsUpdateStatefulset(t *testing.T) {
	testCases := []struct {
		name              string
		desiredReplicas   *int32
		foundReplicas     *int32
		desiredContainers []corev1.Container
		foundContainers   []corev1.Container
		expected          bool
	}{
		{
			name:            "identical replicas and reordered containers",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "watcher", Image: "aibrix/watcher:v1"},
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: false,
		},
		{
			name:            "different container count triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
				{Name: "watcher", Image: "aibrix/watcher:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
		{
			name:            "image changed on matched container name triggers update",
			desiredReplicas: int32Ptr(2),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v2"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
		{
			name:            "replicas changed triggers update",
			desiredReplicas: int32Ptr(4),
			foundReplicas:   int32Ptr(2),
			desiredContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			foundContainers: []corev1.Container{
				{Name: "kvcache", Image: "aibrix/kvcache:v1"},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			desired := makeTestStatefulSet(tc.desiredReplicas, tc.desiredContainers)
			found := makeTestStatefulSet(tc.foundReplicas, tc.foundContainers)
			assert.Equal(t, tc.expected, needsUpdateStatefulset(desired, found))
		})
	}
}
