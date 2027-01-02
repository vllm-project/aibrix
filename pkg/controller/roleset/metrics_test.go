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

package roleset

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
)

func TestReconcileClearsSeriesOfDeletedRoleSet(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	r := &RoleSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}

	metrics.SetRoleSetRoles("default", "svc", "deleted", map[string]metrics.ReplicaCounts{"decode": {Desired: 2, Ready: 1}})

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "deleted"}})
	require.NoError(t, err)

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.RoleSetRoleReplicas.DeleteLabelValues("default", "svc", "deleted", "decode", metrics.StateReady))
}

// calculateStatusForMetrics runs calculateStatus on a RoleSet with the given
// labels and roles; objs are the Pods or PodSets that exist.
func calculateStatusForMetrics(t *testing.T, name string, labels map[string]string, objs []client.Object, roles ...orchestrationv1alpha1.RoleSpec) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	rs := &orchestrationv1alpha1.RoleSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels},
		Spec:       orchestrationv1alpha1.RoleSetSpec{Roles: roles},
	}
	r := &RoleSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(), Scheme: scheme}
	_, err := r.calculateStatus(context.Background(), rs, nil, nil)
	require.NoError(t, err)
}

func roleSeries(stormService, roleSet, role string) func(state string) float64 {
	return func(state string) float64 {
		return testutil.ToFloat64(metrics.RoleSetRoleReplicas.WithLabelValues("default", stormService, roleSet, role, state))
	}
}

func TestCalculateStatusSetsRoleSeriesFromSpec(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "series-from-spec") })

	calculateStatusForMetrics(t, "series-from-spec", map[string]string{constants.StormServiceNameLabelKey: "svc"}, nil,
		orchestrationv1alpha1.RoleSpec{Name: "decode", Replicas: ptr.To[int32](3)})

	// No Pod exists yet: desired comes from the role's replicas, not from the
	// Pods found.
	series := roleSeries("svc", "series-from-spec", "decode")
	assert.Equal(t, 3.0, series(metrics.StateDesired))
	assert.Equal(t, 0.0, series(metrics.StateReady))
	assert.Equal(t, 3.0, series(metrics.StateUnavailable))
}

func TestCalculateStatusSetsSeriesOfStandaloneRoleSet(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "standalone") })

	calculateStatusForMetrics(t, "standalone", nil, nil, orchestrationv1alpha1.RoleSpec{Name: "worker", Replicas: ptr.To[int32](2)})

	// No storm-service-name label, so the stormservice label is empty.
	series := roleSeries("", "standalone", "worker")
	assert.Equal(t, 2.0, series(metrics.StateDesired))
	assert.Equal(t, 2.0, series(metrics.StateUnavailable))
}

func TestCalculateStatusCountsPodSetsOfPodGroupRoles(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "podsets") })
	podSet := func(name string, phase orchestrationv1alpha1.PodSetPhase) client.Object {
		return &orchestrationv1alpha1.PodSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{
				constants.RoleSetNameLabelKey: "podsets",
				constants.RoleNameLabelKey:    "prefill",
			}},
			Status: orchestrationv1alpha1.PodSetStatus{Phase: phase},
		}
	}

	// Two replicas of two Pods each: one PodSet is ready, the other is not.
	calculateStatusForMetrics(t, "podsets", map[string]string{constants.StormServiceNameLabelKey: "svc"},
		[]client.Object{
			podSet("podsets-prefill-0", orchestrationv1alpha1.PodSetPhaseReady),
			podSet("podsets-prefill-1", orchestrationv1alpha1.PodSetPhaseRunning),
		},
		orchestrationv1alpha1.RoleSpec{Name: "prefill", Replicas: ptr.To[int32](2), PodGroupSize: ptr.To[int32](2)})

	series := roleSeries("svc", "podsets", "prefill")
	assert.Equal(t, 2.0, series(metrics.StateDesired))
	assert.Equal(t, 1.0, series(metrics.StateReady))
	assert.Equal(t, 1.0, series(metrics.StateUnavailable))
}

func TestCalculateStatusDropsSeriesOfRemovedRoles(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "role-removed") })
	// prefill was in the spec at the previous reconcile.
	metrics.SetRoleSetRoles("default", "svc", "role-removed", map[string]metrics.ReplicaCounts{"prefill": {Desired: 2, Ready: 2}})

	calculateStatusForMetrics(t, "role-removed", map[string]string{constants.StormServiceNameLabelKey: "svc"}, nil,
		orchestrationv1alpha1.RoleSpec{Name: "decode", Replicas: ptr.To[int32](1)})

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.RoleSetRoleReplicas.DeleteLabelValues("default", "svc", "role-removed", "prefill", metrics.StateReady))
	assert.True(t, metrics.RoleSetRoleReplicas.DeleteLabelValues("default", "svc", "role-removed", "decode", metrics.StateDesired))
}

// reconcileRoleSet reconciles rs once with a client that fails as funcs say, and
// returns the RoleSet that is stored afterwards.
func reconcileRoleSet(t *testing.T, rs *orchestrationv1alpha1.RoleSet, funcs interceptor.Funcs) (*orchestrationv1alpha1.RoleSet, error) {
	t.Helper()
	t.Cleanup(func() { metrics.ClearRoleSet(rs.Namespace, rs.Name) })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rs).WithObjects(rs).WithInterceptorFuncs(funcs).Build()
	r := &RoleSetReconciler{Client: c, Scheme: scheme, EventRecorder: record.NewFakeRecorder(32)}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)})
	stored := &orchestrationv1alpha1.RoleSet{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(rs), stored))
	return stored, err
}

// readyRoleSet was ready with its prefill PodSet and its decode Pod. Since then
// both are gone, and decode wants two more replicas.
func readyRoleSet(finalizers ...string) *orchestrationv1alpha1.RoleSet {
	return &orchestrationv1alpha1.RoleSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "was-ready", Namespace: "default", Finalizers: finalizers,
			Labels: map[string]string{constants.StormServiceNameLabelKey: "svc"},
		},
		Spec: orchestrationv1alpha1.RoleSetSpec{Roles: []orchestrationv1alpha1.RoleSpec{
			{Name: "prefill", Replicas: ptr.To[int32](1), PodGroupSize: ptr.To[int32](2)},
			{Name: "decode", Replicas: ptr.To[int32](3)},
		}},
		Status: orchestrationv1alpha1.RoleSetStatus{
			Roles: []orchestrationv1alpha1.RoleStatus{
				{Name: "prefill", Replicas: 1, ReadyReplicas: 1},
				{Name: "decode", Replicas: 1, ReadyReplicas: 1},
			},
			Conditions: orchestrationv1alpha1.Conditions{{Type: orchestrationv1alpha1.RoleSetReady, Status: corev1.ConditionTrue}},
		},
	}
}

func TestReconcileKeepsTheRolesItCanLookUp(t *testing.T) {
	stored, err := reconcileRoleSet(t, readyRoleSet(RoleSetFinalizer), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*orchestrationv1alpha1.PodSetList); ok {
				return errors.New("cannot list PodSets")
			}
			return c.List(ctx, list, opts...)
		},
	})
	require.ErrorContains(t, err, "cannot list PodSets", "the reconcile has to be retried")

	// decode has no ready Pod, so the RoleSet is not ready any more. prefill
	// keeps what the last status said about it.
	assert.False(t, utils.IsRoleSetReady(stored))
	require.Len(t, stored.Status.Roles, 2)
	assert.Equal(t, int32(1), stored.Status.Roles[0].ReadyReplicas)
	assert.Equal(t, int32(0), stored.Status.Roles[1].ReadyReplicas)

	prefill, decode := roleSeries("svc", "was-ready", "prefill"), roleSeries("svc", "was-ready", "decode")
	assert.Equal(t, 1.0, prefill(metrics.StateDesired))
	assert.Equal(t, 1.0, prefill(metrics.StateReady))
	assert.Equal(t, 3.0, decode(metrics.StateDesired))
	assert.Equal(t, 0.0, decode(metrics.StateReady))
	assert.Equal(t, 3.0, decode(metrics.StateUnavailable))
}

func TestReconcileSetsRoleSeriesWithoutTheFinalizer(t *testing.T) {
	_, err := reconcileRoleSet(t, readyRoleSet(), interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("denied by an admission webhook")
		},
	})
	require.ErrorContains(t, err, "denied")

	decode := roleSeries("svc", "was-ready", "decode")
	assert.Equal(t, 3.0, decode(metrics.StateDesired))
	assert.Equal(t, 1.0, decode(metrics.StateReady))
	assert.Equal(t, 2.0, decode(metrics.StateUnavailable))
}
