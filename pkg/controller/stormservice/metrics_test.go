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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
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

func TestUpdateStatusFailsWhenTheRolloutStartIsNotSaved(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	stormService := &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{Name: "start-not-saved", Namespace: "default"},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "start-not-saved"}},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&orchestrationv1alpha1.StormService{}).
		WithObjects(stormService).
		Build()
	c := interceptor.NewClient(fakeClient, interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
			return errors.New("simulated patch failure")
		},
	})
	r := &StormServiceReconciler{Client: c, Scheme: scheme}
	t.Cleanup(func() { metrics.ClearStormService("default", "start-not-saved") })

	current := &orchestrationv1alpha1.StormService{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stormService), current))
	// Ready at the last reconcile and no RoleSet is ready now, so a rollout
	// starts. If its start time is not saved, the status must not be written
	// either: a status without Ready would hide the transition from the retry.
	current.Status.Conditions = orchestrationv1alpha1.Conditions{
		condition(orchestrationv1alpha1.StormServiceReady, corev1.ConditionTrue, ""),
	}
	revision := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	_, err := r.updateStatus(context.Background(), current, nil, revision, revision, 0)
	assert.ErrorContains(t, err, "simulated patch failure")
}

func TestReconcileClearsSeriesOfDeletedStormService(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	r := &StormServiceReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}

	metrics.SetStormServiceRoleSets("default", "deleted", 2, 2)
	metrics.StormServiceRolloutDuration.WithLabelValues("default", "deleted", "RollingUpdate").Observe(3)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "deleted"}})
	require.NoError(t, err)

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.StormServiceRoleSetReplicas.DeleteLabelValues("default", "deleted", metrics.StateReady))
	assert.False(t, metrics.StormServiceRolloutDuration.DeleteLabelValues("default", "deleted", "RollingUpdate"))
}
