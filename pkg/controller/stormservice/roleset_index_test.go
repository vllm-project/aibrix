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

package stormservice

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
)

func newIndexTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newIndexTestStormService(name string, replicas int32, maxSurge int, paused bool) *orchestrationv1alpha1.StormService {
	ms := intstrutil.FromInt32(int32(maxSurge))
	mu := intstrutil.FromInt32(0)
	return &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID("uid-" + name),
		},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Replicas: ptr.To(replicas),
			Paused:   paused,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			UpdateStrategy: orchestrationv1alpha1.StormServiceUpdateStrategy{
				Type:           orchestrationv1alpha1.RollingUpdateStormServiceStrategyType,
				MaxSurge:       &ms,
				MaxUnavailable: &mu,
			},
			Template: orchestrationv1alpha1.RoleSetTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
				},
				Spec: &orchestrationv1alpha1.RoleSetSpec{
					Roles: []orchestrationv1alpha1.RoleSpec{
						{
							Name:     "worker",
							Replicas: ptr.To(int32(1)),
						},
					},
				},
			},
		},
	}
}

func newOwnedRoleSet(ss *orchestrationv1alpha1.StormService, name, rev, idx string, ready bool) *orchestrationv1alpha1.RoleSet {
	rs := &orchestrationv1alpha1.RoleSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ss.Namespace,
			Labels: map[string]string{
				"app":                                  ss.Name,
				constants.StormServiceNameLabelKey:     ss.Name,
				constants.StormServiceRevisionLabelKey: rev,
			},
			Annotations: map[string]string{
				constants.RoleSetRevisionAnnotationKey: rev,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(ss, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	if idx != "" {
		rs.Annotations[constants.RoleSetIndexAnnotationKey] = idx
	}
	if ready {
		rs.Status.Conditions = []orchestrationv1alpha1.Condition{
			{
				Type:   orchestrationv1alpha1.RoleSetReady,
				Status: corev1.ConditionTrue,
			},
		}
	}
	return rs
}

func collectRoleSetIndices(t *testing.T, cli client.Client, ns string) []string {
	t.Helper()
	var list orchestrationv1alpha1.RoleSetList
	require.NoError(t, cli.List(context.Background(), &list, client.InNamespace(ns)))
	indices := make([]string, 0, len(list.Items))
	for i := range list.Items {
		indices = append(indices, list.Items[i].Annotations[constants.RoleSetIndexAnnotationKey])
	}
	sort.Strings(indices)
	return indices
}

func TestScalingOutPreservesUniqueRoleSetIndices(t *testing.T) {
	scheme := newIndexTestScheme(t)
	ss := newIndexTestStormService("demo", 2, 1, false)
	cr1 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "demo-rev1", Namespace: "default"}, Revision: 1}
	existing0 := newOwnedRoleSet(ss, "demo-roleset-a", "demo-rev1", "0", true)

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ss, existing0).Build()
	r := &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: record.NewFakeRecorder(16)}

	// 1 -> 2 scale out: must assign index "1", not duplicate "0".
	scaled, err := r.scaling(context.Background(), ss, ss, cr1, cr1)
	require.NoError(t, err)
	assert.True(t, scaled)
	assert.Equal(t, []string{"0", "1"}, collectRoleSetIndices(t, cli, "default"))

	// 2 -> 4 scale out: must assign "2" and "3".
	ss.Spec.Replicas = ptr.To(int32(4))
	scaled, err = r.scaling(context.Background(), ss, ss, cr1, cr1)
	require.NoError(t, err)
	assert.True(t, scaled)
	assert.Equal(t, []string{"0", "1", "2", "3"}, collectRoleSetIndices(t, cli, "default"))

	// Delete the RoleSet holding index "1", then scale back to 4: must reuse lowest free slot "1".
	var list orchestrationv1alpha1.RoleSetList
	require.NoError(t, cli.List(context.Background(), &list, client.InNamespace("default")))
	for i := range list.Items {
		if list.Items[i].Annotations[constants.RoleSetIndexAnnotationKey] == "1" {
			require.NoError(t, cli.Delete(context.Background(), &list.Items[i]))
			break
		}
	}
	scaled, err = r.scaling(context.Background(), ss, ss, cr1, cr1)
	require.NoError(t, err)
	assert.True(t, scaled)
	assert.Equal(t, []string{"0", "1", "2", "3"}, collectRoleSetIndices(t, cli, "default"))
}

func TestScalingOutDoesNotReuseTerminatingRoleSetIndex(t *testing.T) {
	scheme := newIndexTestScheme(t)
	ss := newIndexTestStormService("term", 2, 1, false)
	cr1 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "term-rev1", Namespace: "default"}, Revision: 1}
	active0 := newOwnedRoleSet(ss, "term-roleset-0", "term-rev1", "0", true)
	terminating1 := newOwnedRoleSet(ss, "term-roleset-1", "term-rev1", "1", false)
	now := metav1.Now()
	terminating1.DeletionTimestamp = &now
	terminating1.Finalizers = []string{"orchestration.aibrix.ai/test"}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ss, active0, terminating1).Build()
	r := &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: record.NewFakeRecorder(16)}

	scaled, err := r.scaling(context.Background(), ss, ss, cr1, cr1)
	require.NoError(t, err)
	assert.True(t, scaled)
	// Terminating RoleSet still occupies "1", so the newly created RoleSet must get "2".
	assert.Equal(t, []string{"0", "1", "2"}, collectRoleSetIndices(t, cli, "default"))
}

func TestRollingUpdateMaxSurgeAssignsUniqueRoleSetIndices(t *testing.T) {
	scheme := newIndexTestScheme(t)
	ss := newIndexTestStormService("roll", 2, 1, false)
	cr1 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "roll-rev1", Namespace: "default"}, Revision: 1}
	cr2 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "roll-rev2", Namespace: "default"}, Revision: 2}
	rs0 := newOwnedRoleSet(ss, "roll-roleset-0", "roll-rev1", "0", true)
	rs1 := newOwnedRoleSet(ss, "roll-roleset-1", "roll-rev1", "1", true)

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ss, rs0, rs1).Build()
	r := &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: record.NewFakeRecorder(16)}

	err := r.rollingUpdate([]*orchestrationv1alpha1.RoleSet{rs0, rs1}, ss, ss, cr1, cr2)
	require.NoError(t, err)
	// With maxSurge=1, the surge RoleSet must get index "2", not duplicate "0".
	assert.Equal(t, []string{"0", "1", "2"}, collectRoleSetIndices(t, cli, "default"))
}

func TestPausedDualRevisionScalingSharesIndexAllocator(t *testing.T) {
	scheme := newIndexTestScheme(t)
	ss := newIndexTestStormService("paused", 4, 1, true)
	ss.Status.CurrentReplicas = 1
	ss.Status.UpdatedReplicas = 1
	cr1 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "paused-rev1", Namespace: "default"}, Revision: 1}
	cr2 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "paused-rev2", Namespace: "default"}, Revision: 2}
	rs0 := newOwnedRoleSet(ss, "paused-roleset-0", "paused-rev1", "0", true)
	rs1 := newOwnedRoleSet(ss, "paused-roleset-1", "paused-rev2", "1", true)

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ss, rs0, rs1).Build()
	r := &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: record.NewFakeRecorder(16)}

	scaled, err := r.scaling(context.Background(), ss, ss, cr1, cr2)
	require.NoError(t, err)
	assert.True(t, scaled)
	// Both current and updated branches create 1 RoleSet each in the same reconcile;
	// sharing one allocator guarantees disjoint indices "2" and "3".
	assert.Equal(t, []string{"0", "1", "2", "3"}, collectRoleSetIndices(t, cli, "default"))
}

func TestRoleSetIndexAllocator_EdgeCases(t *testing.T) {
	ss := newIndexTestStormService("edge", 1, 1, false)
	alloc := newRoleSetIndexAllocator([]*orchestrationv1alpha1.RoleSet{
		nil,
		newOwnedRoleSet(ss, "rs-empty", "rev1", "", true),
		newOwnedRoleSet(ss, "rs-invalid", "rev1", "not-a-number", true),
		newOwnedRoleSet(ss, "rs-negative", "rev1", "-3", true),
		newOwnedRoleSet(ss, "rs-0", "rev1", "0", true),
		newOwnedRoleSet(ss, "rs-2", "rev1", "2", true),
	})
	assert.Equal(t, 1, alloc.Next())
	assert.Equal(t, 3, alloc.Next())
	assert.Equal(t, 4, alloc.Next())
}

// A paused StormService scaled out mid-rollout must split the new RoleSets by the
// RoleSets each revision has, not by status: Status.UpdatedReplicas leaves out an
// update-revision RoleSet whose pods are still coming up.
func TestPausedDualRevisionScalingCountsUpdateRevisionRoleSetsNotYetUpdated(t *testing.T) {
	scheme := newIndexTestScheme(t)
	ss := newIndexTestStormService("paused", 5, 1, true)
	ss.Status.CurrentReplicas = 3
	ss.Status.UpdatedReplicas = 0
	cr1 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "paused-rev1", Namespace: "default"}, Revision: 1}
	cr2 := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "paused-rev2", Namespace: "default"}, Revision: 2}
	rs0 := newOwnedRoleSet(ss, "paused-roleset-0", "paused-rev1", "0", true)
	rs1 := newOwnedRoleSet(ss, "paused-roleset-1", "paused-rev1", "1", true)
	rs2 := newOwnedRoleSet(ss, "paused-roleset-2", "paused-rev1", "2", true)
	// The surge RoleSet of the rollout: its pod has not been created yet.
	rs3 := newOwnedRoleSet(ss, "paused-roleset-3", "paused-rev2", "3", false)
	rs3.Spec.Roles = []orchestrationv1alpha1.RoleSpec{{Name: "worker", Replicas: ptr.To(int32(1))}}
	rs3.Status.Roles = []orchestrationv1alpha1.RoleStatus{{Name: "worker"}}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ss, rs0, rs1, rs2, rs3).Build()
	r := &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: record.NewFakeRecorder(16)}

	_, err := r.scaling(context.Background(), ss, ss, cr1, cr2)
	require.NoError(t, err)

	list := &orchestrationv1alpha1.RoleSetList{}
	require.NoError(t, cli.List(context.Background(), list, client.InNamespace("default")))
	revisions := map[string]int{}
	for i := range list.Items {
		revisions[list.Items[i].Labels[constants.StormServiceRevisionLabelKey]]++
	}
	assert.Equal(t, map[string]int{"paused-rev1": 4, "paused-rev2": 1}, revisions)
}
