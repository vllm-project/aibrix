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
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
)

func TestUpdateStatusSetsRoleSetSeriesFromSpec(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	stormService := &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{Name: "series-from-spec", Namespace: "default"},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Replicas: ptr.To(int32(3)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "series-from-spec"}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&orchestrationv1alpha1.StormService{}).
		WithObjects(stormService).
		Build()
	r := &StormServiceReconciler{Client: c, Scheme: scheme}
	t.Cleanup(func() { metrics.ClearStormService("default", "series-from-spec") })

	current := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stormService), current))
	revision := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	_, err := r.updateStatus(context.Background(), current, nil, revision, revision, 0)
	require.NoError(t, err)

	// No RoleSet exists yet: desired comes from spec.replicas, not from the
	// RoleSets found.
	series := func(state string) float64 {
		return testutil.ToFloat64(metrics.StormServiceRoleSetReplicas.WithLabelValues("default", "series-from-spec", state))
	}
	assert.Equal(t, 3.0, series(metrics.StateDesired))
	assert.Equal(t, 0.0, series(metrics.StateReady))
	assert.Equal(t, 3.0, series(metrics.StateUnavailable))
}

func TestUpdateStatusSetsSeriesWhenScalingFails(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	stormService := &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{Name: "scale-up-fails", Namespace: "default"},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Replicas: ptr.To(int32(3)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "scale-up-fails"}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&orchestrationv1alpha1.StormService{}).
		WithObjects(stormService).
		Build()
	r := &StormServiceReconciler{Client: c, Scheme: scheme}
	t.Cleanup(func() { metrics.ClearStormService("default", "scale-up-fails") })

	current := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(stormService), current))
	// The two RoleSets from before the scale-up from 2 to 3. The status still
	// counts both as ready, but one is no longer ready.
	for name, ready := range map[string]corev1.ConditionStatus{"rs-0": corev1.ConditionTrue, "rs-1": corev1.ConditionFalse} {
		require.NoError(t, c.Create(ctx, &orchestrationv1alpha1.RoleSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       "default",
				Labels:          map[string]string{constants.StormServiceNameLabelKey: "scale-up-fails"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(current, orchestrationv1alpha1.GroupVersion.WithKind("StormService"))},
			},
			Status: orchestrationv1alpha1.RoleSetStatus{Conditions: orchestrationv1alpha1.Conditions{
				condition(orchestrationv1alpha1.RoleSetReady, ready, ""),
			}},
		}))
	}
	current.Status.ReadyReplicas = 2

	revision := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	_, err := r.updateStatus(ctx, current, errors.New(`rolesets.orchestration.aibrix.ai "scale-up-fails-2" is forbidden: exceeded quota`), revision, revision, 0)
	require.NoError(t, err)

	series := func(state string) float64 {
		return testutil.ToFloat64(metrics.StormServiceRoleSetReplicas.WithLabelValues("default", "scale-up-fails", state))
	}
	assert.Equal(t, 3.0, series(metrics.StateDesired))
	assert.Equal(t, 1.0, series(metrics.StateReady))
	assert.Equal(t, 2.0, series(metrics.StateUnavailable))
}

func TestReconcileClearsSeriesOfDeletedStormService(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	r := &StormServiceReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}

	metrics.SetStormServiceRoleSets("default", "deleted", 2, 2)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "deleted"}})
	require.NoError(t, err)

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.StormServiceRoleSetReplicas.DeleteLabelValues("default", "deleted", metrics.StateReady))
}
