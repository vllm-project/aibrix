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

package modelrouter

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	api "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	cc "github.com/vllm-project/aibrix/pkg/controller/constants"
)

func stormFixture() (*api.StormService, *corev1.Service) {
	ss := &api.StormService{ObjectMeta: metav1.ObjectMeta{Name: "omni", Namespace: "models", UID: "ss", Labels: modelWorkloadLabels("omni", "9000"),
		Annotations: map[string]string{constants.ModelAnnoServiceName: "wrong", cc.RoleServicesAnnotationKey: `[{"role":"head","name":"master","port":26000,"publishNotReadyAddresses":true},{"role":"head","name":"http","port":8100,"gateway":true}]`}}}
	ss.Spec.Mode = api.StormServicePooledMode
	ss.Spec.Template.Spec = &api.RoleSetSpec{Roles: []api.RoleSpec{{Name: "head"}}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "omni-head-http", Namespace: ss.Namespace,
		Labels:          map[string]string{cc.RoleServiceManagedByLabelKey: cc.RoleServiceManagedByLabelValue},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ss, api.SchemeGroupVersion.WithKind(api.StormServiceKind))}},
		Spec: corev1.ServiceSpec{Selector: map[string]string{cc.StormServiceNameLabelKey: ss.Name, cc.RoleNameLabelKey: "head"}, Ports: []corev1.ServicePort{{Port: 8100}}}}
	return ss, svc
}

func TestStormRouteLifecycle(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss)
	reconcile := func() {
		t.Helper()
		require.NoError(t, m.ensureHTTPRoutes(ctx))
	}
	reconcile()
	require.False(t, httpRouteExists(t, m.Client, "omni"))
	require.NoError(t, m.Create(ctx, svc))
	reconcile()
	route := getHTTPRoute(t, m.Client, "omni")
	require.Equal(t, constants.ModelRouterRouteLabelValue, route.Labels[constants.ModelRouterRouteLabel])
	var paths []string
	for _, rule := range route.Spec.Rules {
		require.LessOrEqual(t, len(rule.Matches), 8)
		require.Equal(t, route.Spec.Rules[0].BackendRefs, rule.BackendRefs)
		for _, match := range rule.Matches {
			paths = append(paths, *match.Path.Value)
		}
	}
	require.Equal(t, append(append([]string{}, modelPaths...), "/v1/videos/sync"), paths)
	backend := route.Spec.Rules[0].BackendRefs[0]
	require.Equal(t, svc.Name, string(backend.Name))
	require.EqualValues(t, 8100, *backend.Port)
	var refs gatewayv1beta1.ReferenceGrantList
	require.NoError(t, m.List(ctx, &refs))
	require.Len(t, refs.Items, 1)
	require.Equal(t, svc.Name, string(*refs.Items[0].Spec.To[0].Name))
	require.NoError(t, m.Delete(ctx, route))
	require.NoError(t, m.Delete(ctx, &refs.Items[0]))
	reconcile()
	require.True(t, httpRouteExists(t, m.Client, "omni"))
	require.NoError(t, m.List(ctx, &refs))
	require.Len(t, refs.Items, 1)
	// The StormService event may arrive before the Service port update.
	ss.Annotations[cc.RoleServicesAnnotationKey] = `[{"role":"head","name":"http","port":8200,"gateway":true}]`
	require.NoError(t, m.Update(ctx, ss))
	reconcile()
	require.EqualValues(t, 8200, *getHTTPRoute(t, m.Client, "omni").Spec.Rules[0].BackendRefs[0].Port)
	ss.Labels[constants.ModelLabelName] = "new"
	svc.Spec.Ports[0].Port = 8200
	require.NoError(t, m.Update(ctx, ss))
	require.NoError(t, m.Update(ctx, svc))
	reconcile()
	require.False(t, httpRouteExists(t, m.Client, "omni"))
	require.EqualValues(t, 8200, *getHTTPRoute(t, m.Client, "new").Spec.Rules[0].BackendRefs[0].Port)
	require.NoError(t, m.Delete(ctx, ss))
	reconcile()
	require.False(t, httpRouteExists(t, m.Client, "new"))
	require.NoError(t, m.List(ctx, &refs))
	require.Empty(t, refs.Items)
}

func TestStormRouteEligibility(t *testing.T) {
	for name, mutate := range map[string]func(*api.StormService, *corev1.Service){
		"no opt in": func(ss *api.StormService, _ *corev1.Service) {
			ss.Annotations[cc.RoleServicesAnnotationKey] = `[{"role":"head","name":"http","port":8100}]`
		},
		"two gateways": func(ss *api.StormService, _ *corev1.Service) {
			ss.Annotations[cc.RoleServicesAnnotationKey] = `[{"role":"head","name":"a","port":8000,"gateway":true},{"role":"head","name":"http","port":8100,"gateway":true}]`
		},
		"unready": func(ss *api.StormService, _ *corev1.Service) {
			ss.Annotations[cc.RoleServicesAnnotationKey] = `[{"role":"head","name":"http","port":8100,"publishNotReadyAddresses":true,"gateway":true}]`
		},
		"wrong owner":      func(_ *api.StormService, s *corev1.Service) { s.OwnerReferences[0].UID = "other" },
		"unsafe service":   func(_ *api.StormService, s *corev1.Service) { s.Spec.PublishNotReadyAddresses = true },
		"inferred rolling": func(ss *api.StormService, _ *corev1.Service) { ss.Spec.Mode = "" },
		"replica":          func(ss *api.StormService, _ *corev1.Service) { ss.Spec.Mode = api.StormServiceReplicaMode },
	} {
		t.Run(name, func(t *testing.T) {
			ss, svc := stormFixture()
			mutate(ss, svc)
			m := newEventTestRouter(t, ss, svc)
			require.NoError(t, m.ensureHTTPRoutes(context.Background()))
			require.False(t, httpRouteExists(t, m.Client, "omni"))
		})
	}
}

func TestStormRouteHandoff(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	ss.Namespace = aibrixEnvoyGatewayNamespace
	svc.Namespace = ss.Namespace
	m := newEventTestRouter(t, ss, svc)
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	require.True(t, httpRouteExists(t, m.Client, "omni"))
	var refs gatewayv1beta1.ReferenceGrantList
	require.NoError(t, m.List(ctx, &refs))
	require.Empty(t, refs.Items)
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "second", Labels: modelWorkloadLabels("omni", "8123")}}
	require.NoError(t, m.Create(ctx, deploy))
	require.NoError(t, m.Delete(ctx, ss))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	route := getHTTPRoute(t, m.Client, "omni")
	require.Empty(t, route.Labels[stormGatewayLabel])
	require.Equal(t, deploy.Namespace, string(*route.Spec.Rules[0].BackendRefs[0].Namespace))
	require.NoError(t, m.Get(ctx, client.ObjectKey{Namespace: "second", Name: aibrixEnvoyGatewayNamespace + "-reserved-referencegrant-in-second"}, &gatewayv1beta1.ReferenceGrant{}))
}

func TestStormRouteLeavesManualRouteAlone(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss, svc)
	manual := m.buildHTTPRoute("external", "omni", nil, nil)
	require.NoError(t, m.Create(ctx, manual))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	require.NoError(t, m.Delete(ctx, ss))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	route := getHTTPRoute(t, m.Client, "omni")
	require.Equal(t, "external", string(*route.Spec.Rules[0].BackendRefs[0].Namespace))
	var refs gatewayv1beta1.ReferenceGrantList
	require.NoError(t, m.List(ctx, &refs))
	require.Empty(t, refs.Items)
}

func TestStormRouteSurvivesLegacyWorkloadDeletion(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss, svc)
	labels := modelWorkloadLabels("omni", "8123")
	// Older releases did not mark generated routes. Without an explicit
	// operator decision we cannot distinguish one from a manual route.
	legacy := m.buildHTTPRoute("legacy", "omni", labels, nil)
	legacy.Labels = nil
	require.NoError(t, m.Create(ctx, legacy))
	require.NoError(t, m.createReferenceGrant(ctx, "legacy"))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	unchanged := getHTTPRoute(t, m.Client, "omni")
	require.Equal(t, "legacy", string(*unchanged.Spec.Rules[0].BackendRefs[0].Namespace))
	unchanged.Labels = map[string]string{routeManagedLabel: "true"}
	require.NoError(t, m.Update(ctx, unchanged))
	m.deleteHTTPRoute("legacy", labels, nil)
	require.True(t, httpRouteExists(t, m.Client, "omni"))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	route := getHTTPRoute(t, m.Client, "omni")
	require.Equal(t, svc.Name, string(route.Spec.Rules[0].BackendRefs[0].Name))
	require.Equal(t, constants.ModelRouterRouteLabelValue, route.Labels[constants.ModelRouterRouteLabel])
	var refs gatewayv1beta1.ReferenceGrantList
	require.NoError(t, m.List(ctx, &refs))
	require.Len(t, refs.Items, 1)
	require.Equal(t, svc.Namespace, refs.Items[0].Namespace)
}

type failedStormRead struct {
	client.Client
	fail client.Object
}

func (c failedStormRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if reflect.TypeOf(obj) == reflect.TypeOf(c.fail) {
		return errors.New("temporary read failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestStormGrantSurvivesReadError(t *testing.T) {
	for _, obj := range []client.Object{&api.StormService{}, &corev1.Service{}, &gatewayv1.HTTPRoute{}} {
		t.Run(reflect.TypeOf(obj).String(), func(t *testing.T) {
			ctx := context.Background()
			ss, svc := stormFixture()
			m := newEventTestRouter(t, ss, svc)
			require.NoError(t, m.ensureHTTPRoutes(ctx))
			var grants gatewayv1beta1.ReferenceGrantList
			require.NoError(t, m.List(ctx, &grants))
			require.Len(t, grants.Items, 1)
			base := m.Client
			m.Client = failedStormRead{base, obj}
			require.NoError(t, m.ensureHTTPRoutes(ctx))
			require.True(t, httpRouteExists(t, base, "omni"))
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(&grants.Items[0]), &gatewayv1beta1.ReferenceGrant{}))
		})
	}
}

func TestStormRouteNilAnnotations(t *testing.T) {
	ss, svc := stormFixture()
	ss.Annotations = nil
	m := newEventTestRouter(t, ss, svc)
	route, err := m.stormRoute(context.Background(), ss, "omni")
	require.NoError(t, err)
	require.Nil(t, route)
}

func TestStormVideoSyncExactMatch(t *testing.T) {
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss, svc)
	route, err := m.stormRoute(context.Background(), ss, "omni")
	require.NoError(t, err)
	for _, rule := range route.Spec.Rules {
		for _, match := range rule.Matches {
			if *match.Path.Value == "/v1/videos/sync" {
				require.Equal(t, gatewayv1.PathMatchExact, *match.Path.Type)
				require.Equal(t, "omni", match.Headers[0].Value)
				return
			}
		}
	}
	t.Fatal("missing exact match for synchronous video generation")
}

type conflictingStormDelete struct{ client.Client }

func (c conflictingStormDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return apierrors.NewConflict(schema.GroupResource{Resource: "httproutes"}, obj.GetName(), errors.New("status changed"))
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestStormDeleteConflictRechecksOptIn(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss, svc)
	m.stormChanges = workqueue.NewTyped[string]()
	defer m.stormChanges.ShutDown()
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	base := m.Client
	m.Client = conflictingStormDelete{base}
	original := ss.Annotations
	ss.Annotations = nil
	require.NoError(t, m.Update(ctx, ss))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	require.Equal(t, 1, m.stormChanges.Len())
	m.Client = base
	ss.Annotations = original
	require.NoError(t, m.Update(ctx, ss))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	require.True(t, httpRouteExists(t, base, "omni"))
}

func TestStormQueueLimitsRenameAndServiceEventsToTheirModels(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	unrelated := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ss.Namespace, Labels: modelWorkloadLabels("unrelated", "8000")}}
	m := newEventTestRouter(t, ss, svc, unrelated)
	m.stormChanges = workqueue.NewTyped[string]()
	defer m.stormChanges.ShutDown()
	reconcile := func(want string) {
		t.Helper()
		require.Positive(t, m.stormChanges.Len())
		key, _ := m.stormChanges.Get()
		defer m.stormChanges.Done(key)
		require.Equal(t, want+"-router", key)
		require.NoError(t, m.reconcileRoutes(ctx, key))
		require.False(t, httpRouteExists(t, m.Client, "unrelated"))
	}
	m.signalStormChange(svc)
	m.signalStormChange(ss)
	require.Equal(t, 1, m.stormChanges.Len())
	reconcile("omni")
	require.True(t, httpRouteExists(t, m.Client, "omni"))
	old := ss.DeepCopy()
	ss.Labels[constants.ModelLabelName] = "renamed"
	require.NoError(t, m.Update(ctx, ss))
	m.signalStormChange(old)
	m.signalStormChange(ss)
	reconcile("omni")
	reconcile("renamed")
	require.False(t, httpRouteExists(t, m.Client, "omni"))
	require.True(t, httpRouteExists(t, m.Client, "renamed"))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	require.True(t, httpRouteExists(t, m.Client, "unrelated"))
}

type conflictingRouteUpdate struct{ client.Client }

func (c conflictingRouteUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return apierrors.NewConflict(schema.GroupResource{Resource: "httproutes"}, obj.GetName(), errors.New("status changed"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

func TestStormRouteHandoffRetriesConflict(t *testing.T) {
	ctx := context.Background()
	ss, svc := stormFixture()
	m := newEventTestRouter(t, ss, svc)
	m.stormChanges = workqueue.NewTyped[string]()
	defer m.stormChanges.ShutDown()
	m.createHTTPRoute("legacy", modelWorkloadLabels("omni", "8123"), nil)
	base := m.Client
	m.Client = conflictingRouteUpdate{base}
	require.NoError(t, m.reconcileRoutes(ctx, "omni-router"))
	require.Equal(t, 1, m.stormChanges.Len())
	key, _ := m.stormChanges.Get()
	defer m.stormChanges.Done(key)
	require.Equal(t, "omni-router", key)
	m.Client = base
	require.NoError(t, m.reconcileRoutes(ctx, key))
	route := getHTTPRoute(t, base, "omni")
	require.Equal(t, svc.Name, string(route.Spec.Rules[0].BackendRefs[0].Name))
}

type failingGrantCreate struct{ client.Client }

func (c failingGrantCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*gatewayv1beta1.ReferenceGrant); ok {
		return errors.New("temporary grant create failure")
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestStormRouteHandoffWaitsForGrant(t *testing.T) {
	for _, failure := range []string{"read", "create"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			ss, svc := stormFixture()
			m := newEventTestRouter(t, ss, svc)
			require.NoError(t, m.ensureHTTPRoutes(ctx))
			base := m.Client
			before := getHTTPRoute(t, base, "omni")
			deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: "other", Namespace: "second", Labels: modelWorkloadLabels("omni", "8123"),
			}}
			require.NoError(t, m.Create(ctx, deploy))
			require.NoError(t, m.Delete(ctx, ss))
			if failure == "read" {
				m.Client = failedStormRead{base, &gatewayv1beta1.ReferenceGrant{}}
			} else {
				m.Client = failingGrantCreate{base}
			}
			require.NoError(t, m.ensureHTTPRoutes(ctx))
			require.Equal(t, before, getHTTPRoute(t, base, "omni"))
			var grants gatewayv1beta1.ReferenceGrantList
			require.NoError(t, base.List(ctx, &grants))
			require.Len(t, grants.Items, 1)
			require.Equal(t, svc.Namespace, grants.Items[0].Namespace)

			m.Client = base
			require.NoError(t, m.ensureHTTPRoutes(ctx))
			after := getHTTPRoute(t, base, "omni")
			require.Empty(t, after.Labels[stormGatewayLabel])
			require.Equal(t, deploy.Namespace, string(*after.Spec.Rules[0].BackendRefs[0].Namespace))
			require.NoError(t, base.List(ctx, &grants))
			require.Len(t, grants.Items, 1)
			require.Equal(t, deploy.Namespace, grants.Items[0].Namespace)
		})
	}
}

type delayedStormIndexer struct {
	calls map[reflect.Type]int
	err   error
}

func (i *delayedStormIndexer) IndexField(_ context.Context, obj client.Object, _ string, _ client.IndexerFunc) error {
	key := reflect.TypeOf(obj)
	i.calls[key]++
	if _, ok := obj.(*api.StormService); ok && i.calls[key] == 1 {
		return i.err
	}
	return nil
}

func TestRouteIndexRetriesOnlyUndiscoveredResource(t *testing.T) {
	indexer := &delayedStormIndexer{
		calls: map[reflect.Type]int{},
		err:   &meta.NoKindMatchError{GroupKind: api.SchemeGroupVersion.WithKind(api.StormServiceKind).GroupKind()},
	}
	router := &ModelRouter{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, router.indexModelRoutes(ctx, indexer))
	for _, obj := range routeObjects() {
		want := 1
		if _, ok := obj.(*api.StormService); ok {
			want = 2
		}
		require.Equal(t, want, indexer.calls[reflect.TypeOf(obj)], "%T", obj)
	}
	indexer.calls = map[reflect.Type]int{}
	indexer.err = errors.New("cannot register index")
	require.ErrorIs(t, router.indexModelRoutes(ctx, indexer), indexer.err)
}
