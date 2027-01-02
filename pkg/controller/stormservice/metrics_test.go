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
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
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
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
)

func TestReconcileSetsRoleSetSeries(t *testing.T) {
	for _, tc := range []struct {
		name string
		// rejected is the kind whose creation fails.
		rejected client.Object
		// noFinalizer makes the patch that adds the finalizer fail.
		noFinalizer bool
		// The StormService had two RoleSets in its status, both ready. Now it
		// wants three, and one of the two is no longer ready.
		scaleUp bool
		// A third RoleSet is being deleted and still has its ready condition.
		terminating bool
		// noStatus makes the status write fail, and every list after it.
		noStatus bool
		ready    float64
		fails    bool
	}{
		{name: "created", ready: 0},
		{name: "created, finalizer rejected", noFinalizer: true, ready: 0, fails: true},
		{name: "created, ControllerRevision rejected", rejected: &appsv1.ControllerRevision{}, ready: 0, fails: true},
		{name: "created, headless Service rejected", rejected: &corev1.Service{}, ready: 0, fails: true},
		{name: "scaled up", scaleUp: true, ready: 1},
		{name: "scaled up, headless Service rejected", rejected: &corev1.Service{}, scaleUp: true, ready: 1, fails: true},
		{name: "scaled up, RoleSet rejected", rejected: &orchestrationv1alpha1.RoleSet{}, scaleUp: true, ready: 1},
		{name: "scaled up, finalizer rejected", noFinalizer: true, scaleUp: true, ready: 1, fails: true},
		{name: "scaled up, a ready RoleSet is being deleted", scaleUp: true, terminating: true, ready: 1},
		{name: "scaled up, a ready RoleSet is being deleted, headless Service rejected", rejected: &corev1.Service{}, scaleUp: true, terminating: true, ready: 1, fails: true},
		{name: "scaled up, a ready RoleSet is being deleted, status write rejected", noStatus: true, scaleUp: true, terminating: true, ready: 1, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			stormService := newIndexTestStormService("series", 3, 0, false)
			objects := []client.Object{stormService}
			if tc.scaleUp {
				stormService.Status.ReadyReplicas = 2
				objects = append(objects, newOwnedRoleSet(stormService, "series-0", "old", "0", true), newOwnedRoleSet(stormService, "series-1", "old", "1", false))
			}
			if tc.terminating {
				roleSet := newOwnedRoleSet(stormService, "series-2", "old", "2", true)
				roleSet.DeletionTimestamp = ptr.To(metav1.Now())
				roleSet.Finalizers = []string{"test/finalizer"}
				objects = append(objects, roleSet)
			}
			statusFailed := false
			c := fake.NewClientBuilder().
				WithScheme(newIndexTestScheme(t)).
				WithStatusSubresource(&orchestrationv1alpha1.StormService{}).
				WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if tc.rejected != nil && reflect.TypeOf(obj) == reflect.TypeOf(tc.rejected) {
							return errors.New("exceeded quota")
						}
						return c.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*orchestrationv1alpha1.StormService); ok && tc.noFinalizer {
							return errors.New("denied by an admission webhook")
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if tc.noStatus {
							statusFailed = true
							return errors.New("the API server is gone")
						}
						return c.SubResource(subResource).Update(ctx, obj, opts...)
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if statusFailed {
							return errors.New("the API server is gone")
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()
			r := &StormServiceReconciler{Client: c, Scheme: c.Scheme(), EventRecorder: record.NewFakeRecorder(32)}
			t.Cleanup(func() { metrics.ClearStormService("default", "series") })

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stormService)})
			assert.Equal(t, tc.fails, err != nil, "error: %v", err)

			series := func(state string) float64 {
				return testutil.ToFloat64(metrics.StormServiceRoleSetReplicas.WithLabelValues("default", "series", state))
			}
			assert.Equal(t, 3.0, series(metrics.StateDesired), "desired")
			assert.Equal(t, tc.ready, series(metrics.StateReady), "ready")
			assert.Equal(t, 3-tc.ready, series(metrics.StateUnavailable), "unavailable")
		})
	}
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
