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
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/exposure"
)

// syncRoleServices reconciles one Service per entry of the role-services
// annotation. The annotation is optional: an invalid declaration only produces
// a Warning event and leaves the last valid Services untouched, so exposure can
// never block scaling or rollout. Only Service API failures are returned.
func (r *StormServiceReconciler) syncRoleServices(ctx context.Context, stormService *orchestrationv1alpha1.StormService) error {
	if stormService.Spec.ResolvedMode() != orchestrationv1alpha1.StormServicePooledMode {
		if _, ok := stormService.Annotations[constants.RoleServicesAnnotationKey]; ok {
			r.EventRecorder.Eventf(stormService, corev1.EventTypeWarning, RoleServiceEventType,
				"role services are only supported for Pooled StormServices; deleting generated role services")
		}
		return r.deleteStaleRoleServices(ctx, stormService, nil)
	}

	entries, err := exposure.Parse(stormService)
	if err != nil {
		r.EventRecorder.Eventf(stormService, corev1.EventTypeWarning, RoleServiceEventType,
			"invalid role services: %s", err.Error())
		return nil
	}

	if gateway, err := exposure.GatewayService(entries); err != nil {
		r.EventRecorder.Eventf(stormService, corev1.EventTypeWarning, RoleServiceEventType, "invalid Gateway selection: %v", err)
	} else if gateway != nil && !exposure.SupportsGateway(stormService) {
		r.EventRecorder.Eventf(stormService, corev1.EventTypeWarning, RoleServiceEventType, "Gateway routing requires Pooled mode with in-place updates")
	}

	// Parse guarantees the generated names are unique.
	expected := make(map[string]*corev1.Service, len(entries))
	for _, entry := range entries {
		name := exposure.ServiceName(stormService.Name, entry)
		expected[name] = buildRoleService(stormService, name, entry)
	}

	names := make([]string, 0, len(expected))
	for name := range expected {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := r.syncRoleService(ctx, stormService, expected[name]); err != nil {
			return err
		}
	}
	return r.deleteStaleRoleServices(ctx, stormService, expected)
}

func (r *StormServiceReconciler) syncRoleService(ctx context.Context, stormService *orchestrationv1alpha1.StormService, expected *corev1.Service) error {
	existing := &corev1.Service{}
	err := r.Get(ctx, client.ObjectKeyFromObject(expected), existing)
	if err != nil {
		if errors.IsNotFound(err) {
			if createErr := r.Create(ctx, expected); createErr != nil {
				return fmt.Errorf("failed to create role service %s: %w", expected.Name, createErr)
			}
			r.EventRecorder.Eventf(stormService, corev1.EventTypeNormal, RoleServiceEventType, "Role Service %s created", expected.Name)
			return nil
		}
		return err
	}

	if !metav1.IsControlledBy(existing, stormService) {
		// The generated name collides with a Service this StormService does not
		// own. Skip it instead of adopting or overwriting it; the rest of the
		// exposure and the core orchestration keep working.
		r.EventRecorder.Eventf(stormService, corev1.EventTypeWarning, RoleServiceEventType,
			"role service %s already exists and is not controlled by this StormService; skipping", existing.Name)
		return nil
	}

	if isRoleServiceEqual(existing, expected) {
		return nil
	}
	existing.Spec.Type = expected.Spec.Type
	existing.Spec.Selector = expected.Spec.Selector
	existing.Spec.Ports = expected.Spec.Ports
	existing.Spec.PublishNotReadyAddresses = expected.Spec.PublishNotReadyAddresses
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	existing.Labels[constants.RoleServiceManagedByLabelKey] = constants.RoleServiceManagedByLabelValue
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to update role service %s: %w", existing.Name, err)
	}
	r.EventRecorder.Eventf(stormService, corev1.EventTypeNormal, RoleServiceEventType, "Role Service %s updated", existing.Name)
	return nil
}

// deleteStaleRoleServices removes the Services this StormService owns that are
// no longer declared, which covers both a deleted entry and a removed
// annotation. The headless Service shares the owner reference and can inherit
// the managed-by label from the StormService, so always exclude it by name.
func (r *StormServiceReconciler) deleteStaleRoleServices(ctx context.Context, stormService *orchestrationv1alpha1.StormService, expected map[string]*corev1.Service) error {
	services := &corev1.ServiceList{}
	if err := r.List(ctx, services,
		client.InNamespace(stormService.Namespace),
		client.MatchingLabels{constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue}); err != nil {
		return err
	}
	for i := range services.Items {
		service := &services.Items[i]
		if service.Name == stormService.Name || service.DeletionTimestamp != nil || !metav1.IsControlledBy(service, stormService) {
			continue
		}
		if _, ok := expected[service.Name]; ok {
			continue
		}
		if err := r.Delete(ctx, service); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("failed to delete stale role service %s: %w", service.Name, err)
		}
		klog.Infof("deleted stale role service %s/%s of stormservice %s", service.Namespace, service.Name, stormService.Name)
		r.EventRecorder.Eventf(stormService, corev1.EventTypeNormal, RoleServiceEventType, "Role Service %s deleted", service.Name)
	}
	return nil
}

func buildRoleService(stormService *orchestrationv1alpha1.StormService, name string, entry exposure.RoleService) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: stormService.Namespace,
			Labels: map[string]string{
				constants.RoleServiceManagedByLabelKey: constants.RoleServiceManagedByLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(stormService, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.StormServiceKind)),
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Selector: map[string]string{
				// Pooled mode runs a single RoleSet, so the storm-service and
				// role labels are enough to address the role pods.
				constants.StormServiceNameLabelKey: stormService.Name,
				constants.RoleNameLabelKey:         entry.Role,
			},
			Ports: []corev1.ServicePort{{
				Port:       entry.Port,
				TargetPort: entry.ResolvedTargetPort(),
				Protocol:   corev1.ProtocolTCP,
			}},
			PublishNotReadyAddresses: entry.PublishNotReadyAddresses,
		},
	}
}
