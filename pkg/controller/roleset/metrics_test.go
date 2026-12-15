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
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
)

func TestClassifyInPlaceFallbackReason(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{"non-image fields", "non-image pod fields changed", "non_image_field_changed"},
		{"no image diff", "no container image changes found", "no_image_diff"},
		{"already updated", "pod is already updated", "already_updated"},
		{"init container", "init container image changes require pod recreation", "init_container_changed"},
		{"PodSet role", fmt.Sprintf("role %s uses PodSet and cannot be updated in place", "decode"), "podset_role"},
		{
			"reason wrapped by canRolloutPodsInPlace",
			fmt.Sprintf("role %s pod %s cannot be updated in place: %s", "decode", "decode-0", "init container image changes require pod recreation"),
			"init_container_changed",
		},
		{"invalid replica index", fmt.Sprintf("invalid role replica index %q", "abc"), "other"},
		{"empty", "", "other"},
		{"unknown text with a pod name", "role decode pod decode-7f8b9c-xyz12 hit an unexpected error", "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, classifyInPlaceFallbackReason(tt.reason))
		})
	}
}

func TestReconcileClearsSeriesOfDeletedRoleSet(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	r := &RoleSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}

	metrics.SetRoleSetRolePods("default", "deleted", "decode", 2, 1)
	metrics.RoleSetRoleInPlaceFallbackTotal.WithLabelValues("default", "deleted", "decode", "other").Inc()

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "deleted"}})
	require.NoError(t, err)

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.RoleSetRolePodReplicas.DeleteLabelValues("default", "deleted", "decode", metrics.StateReady))
	assert.False(t, metrics.RoleSetRoleInPlaceFallbackTotal.DeleteLabelValues("default", "deleted", "decode", "other"))
}

func calculateStatusForMetrics(t *testing.T, name string, roles ...orchestrationv1alpha1.RoleSpec) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	rs := &orchestrationv1alpha1.RoleSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       orchestrationv1alpha1.RoleSetSpec{Roles: roles},
	}
	r := &RoleSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	_, err := r.calculateStatus(context.Background(), rs, nil, nil)
	require.NoError(t, err)
}

func TestCalculateStatusSetsRoleSeriesFromSpec(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "series-from-spec") })

	calculateStatusForMetrics(t, "series-from-spec", orchestrationv1alpha1.RoleSpec{Name: "decode", Replicas: ptr.To[int32](3)})

	// No Pod exists yet: desired comes from the role's replicas, not from the
	// Pods found.
	series := func(state string) float64 {
		return testutil.ToFloat64(metrics.RoleSetRolePodReplicas.WithLabelValues("default", "series-from-spec", "decode", state))
	}
	assert.Equal(t, 3.0, series(metrics.StateDesired))
	assert.Equal(t, 0.0, series(metrics.StateReady))
	assert.Equal(t, 3.0, series(metrics.StateUnavailable))
}

func TestCalculateStatusDropsSeriesOfRemovedRoles(t *testing.T) {
	t.Cleanup(func() { metrics.ClearRoleSet("default", "role-removed") })
	// prefill was in the spec at the previous reconcile.
	metrics.SetRoleSetRolePods("default", "role-removed", "prefill", 2, 2)
	metrics.RoleSetRoleInPlaceFallbackTotal.WithLabelValues("default", "role-removed", "prefill", "no_image_diff").Inc()

	calculateStatusForMetrics(t, "role-removed", orchestrationv1alpha1.RoleSpec{Name: "decode", Replicas: ptr.To[int32](1)})

	// DeleteLabelValues reports whether the series was still there.
	assert.False(t, metrics.RoleSetRolePodReplicas.DeleteLabelValues("default", "role-removed", "prefill", metrics.StateReady))
	assert.False(t, metrics.RoleSetRoleInPlaceFallbackTotal.DeleteLabelValues("default", "role-removed", "prefill", "no_image_diff"))
	assert.True(t, metrics.RoleSetRolePodReplicas.DeleteLabelValues("default", "role-removed", "decode", metrics.StateDesired))
}
