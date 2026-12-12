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

package e2eframework

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMergeEnv(t *testing.T) {
	fromField := corev1.EnvVar{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
	}}
	current := []corev1.EnvVar{{Name: "A", Value: "1"}, fromField, {Name: "B", Value: "2"}}

	got := MergeEnv(current, map[string]string{"B": "20", "Z": "26", "C": "3"})

	assert.Equal(t, []corev1.EnvVar{
		{Name: "A", Value: "1"}, fromField, {Name: "B", Value: "20"}, {Name: "C", Value: "3"}, {Name: "Z", Value: "26"},
	}, got, "existing entries keep their place, new ones are appended in name order")
	assert.Equal(t, "2", current[2].Value, "the input is not modified")
}

func TestDeploymentRolledOut(t *testing.T) {
	two := int32(2)
	done := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 3},
		Spec:       appsv1.DeploymentSpec{Replicas: &two},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 3, UpdatedReplicas: 2, Replicas: 2, AvailableReplicas: 2,
		},
	}
	assert.True(t, deploymentRolledOut(&done))

	notObserved := done
	notObserved.Status.ObservedGeneration = 2
	assert.False(t, deploymentRolledOut(&notObserved), "the controller has not seen the new template")

	oldPodLeft := done
	oldPodLeft.Status.Replicas = 3
	assert.False(t, deploymentRolledOut(&oldPodLeft), "a pod of the old template is still running")

	notAvailable := done
	notAvailable.Status.AvailableReplicas = 1
	assert.False(t, deploymentRolledOut(&notAvailable))
}

func TestAnyTerminating(t *testing.T) {
	now := metav1.Now()
	running := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
	terminating := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old", DeletionTimestamp: &now}}

	assert.False(t, anyTerminating(nil))
	assert.False(t, anyTerminating([]corev1.Pod{running}))
	assert.True(t, anyTerminating([]corev1.Pod{running, terminating}),
		"an old pod that is still draining is not rolled out yet")
}
