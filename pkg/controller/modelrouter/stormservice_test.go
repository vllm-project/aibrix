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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	var paths []string
	for _, rule := range route.Spec.Rules {
		require.LessOrEqual(t, len(rule.Matches), 8)
		require.Equal(t, route.Spec.Rules[0].BackendRefs, rule.BackendRefs)
		for _, match := range rule.Matches {
			paths = append(paths, *match.Path.Value)
		}
	}
	require.Equal(t, modelPaths, paths)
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
	m.createHTTPRoute("legacy", labels, nil)
	m.deleteHTTPRoute("legacy", labels, nil)
	require.True(t, httpRouteExists(t, m.Client, "omni"))
	require.NoError(t, m.ensureHTTPRoutes(ctx))
	route := getHTTPRoute(t, m.Client, "omni")
	require.Equal(t, svc.Name, string(route.Spec.Rules[0].BackendRefs[0].Name))
	var refs gatewayv1beta1.ReferenceGrantList
	require.NoError(t, m.List(ctx, &refs))
	require.Len(t, refs.Items, 1)
	require.Equal(t, svc.Namespace, refs.Items[0].Namespace)
}
