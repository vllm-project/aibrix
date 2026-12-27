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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/exposure"
)

const roleServicesAnnotation = `[
	{"role": "thinker", "name": "master", "port": 26000, "publishNotReadyAddresses": true},
	{"role": "thinker", "name": "http", "port": 8000},
	{"role": "talker", "port": 9000, "targetPort": "rpc"}
]`

func newRoleServiceTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, orchestrationv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newRoleServiceTestStormService(annotation string, roles ...string) *orchestrationv1alpha1.StormService {
	roleSpecs := make([]orchestrationv1alpha1.RoleSpec, 0, len(roles))
	for _, role := range roles {
		roleSpecs = append(roleSpecs, orchestrationv1alpha1.RoleSpec{Name: role, Replicas: ptr.To(int32(1))})
	}
	stormService := &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice",
			Namespace: "default",
			UID:       types.UID("test-uid"),
		},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Mode:     orchestrationv1alpha1.StormServicePooledMode,
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test-stormservice"}},
			Template: orchestrationv1alpha1.RoleSetTemplateSpec{
				Spec: &orchestrationv1alpha1.RoleSetSpec{Roles: roleSpecs},
			},
		},
	}
	if annotation != "" {
		stormService.Annotations = map[string]string{constants.RoleServicesAnnotationKey: annotation}
	}
	return stormService
}

func newRoleServiceTestReconciler(t *testing.T, stormService *orchestrationv1alpha1.StormService, objects ...client.Object) (*StormServiceReconciler, *record.FakeRecorder) {
	t.Helper()
	scheme := newRoleServiceTestScheme(t)
	allObjects := append([]client.Object{stormService}, objects...)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allObjects...).Build()
	recorder := record.NewFakeRecorder(100)
	return &StormServiceReconciler{Client: cli, Scheme: scheme, EventRecorder: recorder}, recorder
}

func listRoleServices(t *testing.T, r *StormServiceReconciler, namespace string) []corev1.Service {
	t.Helper()
	services := &corev1.ServiceList{}
	require.NoError(t, r.List(context.Background(), services,
		client.InNamespace(namespace),
		client.MatchingLabels{constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue}))
	return services.Items
}

func TestSyncRoleServicesCreatesOneServicePerEntry(t *testing.T) {
	stormService := newRoleServiceTestStormService(roleServicesAnnotation, "thinker", "talker")
	r, _ := newRoleServiceTestReconciler(t, stormService)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	services := listRoleServices(t, r, stormService.Namespace)
	require.Len(t, services, 3)

	byName := make(map[string]corev1.Service, len(services))
	for _, service := range services {
		byName[service.Name] = service
		assert.True(t, metav1.IsControlledBy(&service, stormService), "service %s should be controlled by the StormService", service.Name)
	}

	master, ok := byName["test-stormservice-thinker-master"]
	require.True(t, ok)
	assert.Equal(t, corev1.ServiceTypeClusterIP, master.Spec.Type)
	assert.Equal(t, map[string]string{
		constants.StormServiceNameLabelKey: "test-stormservice",
		constants.RoleNameLabelKey:         "thinker",
	}, master.Spec.Selector)
	assert.True(t, master.Spec.PublishNotReadyAddresses)
	require.Len(t, master.Spec.Ports, 1)
	assert.Equal(t, int32(26000), master.Spec.Ports[0].Port)
	assert.Equal(t, intstrutil.FromInt32(26000), master.Spec.Ports[0].TargetPort)
	assert.Equal(t, corev1.ProtocolTCP, master.Spec.Ports[0].Protocol)

	http, ok := byName["test-stormservice-thinker-http"]
	require.True(t, ok)
	assert.False(t, http.Spec.PublishNotReadyAddresses)

	talker, ok := byName["test-stormservice-talker"]
	require.True(t, ok)
	assert.Equal(t, intstrutil.FromString("rpc"), talker.Spec.Ports[0].TargetPort)
}

func TestSyncRoleServicesUpdatesChangedPort(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "name": "http", "port": 8000}]`, "thinker")
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-thinker-http",
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: "10.0.0.10",
			Selector: map[string]string{
				constants.StormServiceNameLabelKey: "test-stormservice",
				constants.RoleNameLabelKey:         "thinker",
			},
			Ports: []corev1.ServicePort{{Port: 9000, TargetPort: intstrutil.FromInt32(9000), Protocol: corev1.ProtocolTCP}},
		},
	}
	r, _ := newRoleServiceTestReconciler(t, stormService, existing)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	updated := &corev1.Service{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(existing), updated))
	assert.Equal(t, int32(8000), updated.Spec.Ports[0].Port)
	// The allocated ClusterIP must survive an update of the fields we own.
	assert.Equal(t, "10.0.0.10", updated.Spec.ClusterIP)
}

func TestSyncRoleServicesDeletesStaleServiceButKeepsHeadless(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "port": 8000}]`, "thinker", "talker")
	headless := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stormService.Name,
			Namespace: stormService.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	stale := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-talker",
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	r, _ := newRoleServiceTestReconciler(t, stormService, headless, stale)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	assert.True(t, apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(stale), &corev1.Service{})))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(headless), &corev1.Service{}))
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: stormService.Namespace, Name: "test-stormservice-thinker"}, &corev1.Service{}))
}

func TestSyncRoleServicesKeepsHeadlessWithInheritedManagedByLabel(t *testing.T) {
	ctx := context.Background()
	stormService := newRoleServiceTestStormService("", "thinker")
	stormService.Labels = map[string]string{
		constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
	}
	r, _ := newRoleServiceTestReconciler(t, stormService)

	require.NoError(t, r.syncHeadlessService(ctx, stormService))
	require.NoError(t, r.syncRoleServices(ctx, stormService))

	headless := &corev1.Service{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(stormService), headless))
	assert.Equal(t, corev1.ClusterIPNone, headless.Spec.ClusterIP)
}

func TestSyncRoleServicesInvalidAnnotationKeepsExistingServices(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "port": 8000, "gatewy": true}]`, "thinker")
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-thinker",
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	r, recorder := newRoleServiceTestReconciler(t, stormService, existing)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(existing), &corev1.Service{}))
	event := <-recorder.Events
	assert.Contains(t, event, corev1.EventTypeWarning)
	assert.Contains(t, event, "invalid role services")
}

func TestSyncRoleServicesRemovedAnnotationDeletesServices(t *testing.T) {
	stormService := newRoleServiceTestStormService("", "thinker")
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-thinker",
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	r, _ := newRoleServiceTestReconciler(t, stormService, existing)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	assert.True(t, apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(existing), &corev1.Service{})))
}

func TestSyncRoleServicesRecreatesDeletedService(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "port": 8000}]`, "thinker")
	r, _ := newRoleServiceTestReconciler(t, stormService)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))
	service := &corev1.Service{}
	key := client.ObjectKey{Namespace: stormService.Namespace, Name: "test-stormservice-thinker"}
	require.NoError(t, r.Get(context.Background(), key, service))
	require.NoError(t, r.Delete(context.Background(), service))

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))
	require.NoError(t, r.Get(context.Background(), key, &corev1.Service{}))
}

func TestSyncRoleServicesReplicaModeDeletesRoleServices(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "port": 8000}]`, "thinker")
	stormService.Spec.Mode = orchestrationv1alpha1.StormServiceReplicaMode
	stormService.Spec.Replicas = ptr.To(int32(3))
	// A Service created while the StormService was still Pooled: its selector is
	// not RoleSet-scoped, so it must not survive the switch to Replica mode.
	leftover := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-thinker",
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
	}
	r, recorder := newRoleServiceTestReconciler(t, stormService, leftover)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	assert.Empty(t, listRoleServices(t, r, stormService.Namespace))
	assert.True(t, apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(leftover), &corev1.Service{})))
	event := <-recorder.Events
	assert.Contains(t, event, corev1.EventTypeWarning)
	assert.Contains(t, event, "only supported for Pooled")
}

func TestSyncRoleServicesSkipsUnownedService(t *testing.T) {
	stormService := newRoleServiceTestStormService(`[{"role": "thinker", "port": 8000}]`, "thinker")
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-stormservice-thinker",
			Namespace: stormService.Namespace,
		},
	}
	r, recorder := newRoleServiceTestReconciler(t, stormService, foreign)

	require.NoError(t, r.syncRoleServices(context.Background(), stormService))

	// The foreign Service must not be adopted, overwritten or deleted.
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(foreign), &corev1.Service{}))
	event := <-recorder.Events
	assert.Contains(t, event, corev1.EventTypeWarning)
	assert.Contains(t, event, "not controlled by this StormService")
}

func TestExistingMasterSurvivesMigrationToExplicitPooled(t *testing.T) {
	ss := newRoleServiceTestStormService(`[{"role":"thinker","name":"master","port":26000,"publishNotReadyAddresses":true}]`, "thinker")
	ss.Spec.Mode = ""
	ss.Spec.Replicas = ptr.To(int32(1))
	svc := buildRoleService(ss, ss.Name+"-thinker-master", exposure.RoleService{Role: "thinker", Name: "master", Port: 26000, PublishNotReadyAddresses: true})
	svc.UID = "existing-master"
	r, _ := newRoleServiceTestReconciler(t, ss, svc)
	for _, mode := range []orchestrationv1alpha1.StormServiceMode{"", orchestrationv1alpha1.StormServicePooledMode} {
		ss.Spec.Mode = mode
		require.NoError(t, r.syncRoleServices(context.Background(), ss))
		var current corev1.Service
		require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(svc), &current))
		require.Equal(t, svc.UID, current.UID)
		require.True(t, current.Spec.PublishNotReadyAddresses)
	}
}
