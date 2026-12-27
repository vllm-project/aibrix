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
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	modelapi "github.com/vllm-project/aibrix/api/model/v1alpha1"
	orchestration "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	controllerconstants "github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/exposure"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const stormGatewayLabel = "model.aibrix.ai/stormservice-gateway"

// Index by the generated route name so annotation-based model names and
// names that require DNS normalization use the same key as reconciliation.
const routeIndex = "model.aibrix.ai/route-name"

func indexedRoute(obj client.Object) []string {
	switch obj.(type) {
	case *gatewayv1.HTTPRoute:
		return []string{obj.GetName()}
	case *gatewayv1beta1.ReferenceGrant:
		if name := obj.GetAnnotations()[routeIndex]; name != "" {
			return []string{name}
		}
	default:
		if model, ok := constants.ModelNameFromMetadata(obj.GetLabels(), obj.GetAnnotations()); ok {
			return []string{utils.ModelRouterName(model)}
		}
	}
	return nil
}

func routeObjects() []client.Object {
	return []client.Object{
		&appsv1.Deployment{}, &modelapi.ModelAdapter{}, &orchestration.RayClusterFleet{},
		&orchestration.StormService{}, &gatewayv1.HTTPRoute{}, &gatewayv1beta1.ReferenceGrant{},
	}
}

func (m *ModelRouter) indexModelRoutes(ctx context.Context, indexer client.FieldIndexer) error {
	objects := routeObjects()
	for _, gvk := range m.workloadGVKs {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		objects = append(objects, obj)
	}
	for _, obj := range objects {
		// Discovery can lag CRD installation. Retry only the missing type:
		// indexes already installed on the other informers cannot be added twice.
		waiting := false
		err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			err := indexer.IndexField(ctx, obj, routeIndex, indexedRoute)
			if meta.IsNoMatchError(err) {
				if !waiting {
					klog.InfoS("Waiting for ModelRouter resource discovery", "error", err)
					waiting = true
				}
				return false, nil
			}
			return err == nil, err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func routeOptions(name string) []client.ListOption {
	if name == "" {
		return nil
	}
	return []client.ListOption{client.MatchingFields{routeIndex: name}}
}

func (m *ModelRouter) watchStormServices(mgr manager.Manager) error {
	m.stormChanges = workqueue.NewTyped[string]()
	for _, obj := range []client.Object{&orchestration.StormService{}, &corev1.Service{}} {
		informer, err := mgr.GetCache().GetInformer(context.Background(), obj)
		if err != nil {
			return err
		}
		_, err = informer.AddEventHandler(cache.FilteringResourceEventHandler{
			FilterFunc: func(obj any) bool {
				if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = tombstone.Obj
				}
				switch v := obj.(type) {
				case *corev1.Service:
					return v.Labels[controllerconstants.RoleServiceManagedByLabelKey] == controllerconstants.RoleServiceManagedByLabelValue
				case *orchestration.StormService:
					return v.Annotations[controllerconstants.RoleServicesAnnotationKey] != ""
				}
				return false
			},
			Handler: cache.ResourceEventHandlerFuncs{
				AddFunc:    m.signalStormChange,
				DeleteFunc: m.signalStormChange,
				UpdateFunc: func(oldObj, newObj any) {
					old, current := oldObj.(client.Object), newObj.(client.Object)
					_, service := current.(*corev1.Service)
					if service || old.GetGeneration() != current.GetGeneration() || !maps.Equal(old.GetLabels(), current.GetLabels()) ||
						!maps.Equal(old.GetAnnotations(), current.GetAnnotations()) || current.GetDeletionTimestamp() != nil {
						// Transfer the Service-scoped grant before pruning the old route.
						m.signalStormChange(current)
						m.signalStormChange(old)
					}
				},
			},
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *ModelRouter) enqueueRoute(name string) {
	if m.stormChanges != nil && name != "" {
		m.stormChanges.Add(name)
	}
}

func (m *ModelRouter) signalStormChange(event any) {
	if tombstone, ok := event.(cache.DeletedFinalStateUnknown); ok {
		event = tombstone.Obj
	}
	obj, ok := event.(client.Object)
	if !ok {
		return
	}
	if svc, ok := obj.(*corev1.Service); ok {
		owner := metav1.GetControllerOf(svc)
		if owner == nil || owner.Kind != orchestration.StormServiceKind {
			return
		}
		ss := &orchestration.StormService{}
		if err := m.Get(context.Background(), client.ObjectKey{Namespace: svc.Namespace, Name: owner.Name}, ss); err != nil || ss.UID != owner.UID {
			return
		}
		obj = ss
	}
	for _, name := range indexedRoute(obj) {
		m.enqueueRoute(name)
	}
}

func stormBackend(ss *orchestration.StormService) *exposure.RoleService {
	if ss.DeletionTimestamp != nil || !exposure.SupportsGateway(ss) {
		return nil
	}
	entries, err := exposure.Parse(ss)
	if err != nil {
		return nil
	}
	entry, err := exposure.GatewayService(entries)
	if err != nil {
		return nil
	}
	return entry
}

// Only use a generated Service owned by this incarnation of the workload.
// A conflicting user Service may already occupy the generated name.
func (m *ModelRouter) stormRoute(ctx context.Context, ss *orchestration.StormService, model string) (*gatewayv1.HTTPRoute, error) {
	entry := stormBackend(ss)
	if entry == nil {
		return nil, nil
	}
	name := exposure.ServiceName(ss.Name, *entry)
	var svc corev1.Service
	if err := m.Get(ctx, client.ObjectKey{Namespace: ss.Namespace, Name: name}, &svc); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	// Port updates reach the two informers in either order. Keep the route
	// and grant for the same owned Service and use the declared backend port.
	if !metav1.IsControlledBy(&svc, ss) || svc.DeletionTimestamp != nil ||
		svc.Labels[controllerconstants.RoleServiceManagedByLabelKey] != controllerconstants.RoleServiceManagedByLabelValue ||
		svc.Spec.PublishNotReadyAddresses || len(svc.Spec.Ports) != 1 ||
		svc.Spec.Selector[controllerconstants.StormServiceNameLabelKey] != ss.Name || svc.Spec.Selector[controllerconstants.RoleNameLabelKey] != entry.Role {
		return nil, nil
	}
	labels := map[string]string{}
	maps.Copy(labels, ss.Labels)
	labels[modelPortIdentifier] = strconv.Itoa(int(entry.Port))
	annotations := make(map[string]string, len(ss.Annotations)+1)
	maps.Copy(annotations, ss.Annotations)
	annotations[constants.ModelAnnoServiceName] = name
	route := m.buildHTTPRoute(ss.Namespace, model, labels, annotations)
	// Gateway API v1.0 accepts at most eight matches per HTTPRoute rule.
	// Keep the backend and timeout identical for every group of paths.
	const maxMatches = 8
	rule := route.Spec.Rules[0]
	// The Gateway reserves an exact /v1/videos/sync route. A prefix match
	// loses to that route even when the request carries the model header.
	rule.Matches = append(rule.Matches, gatewayv1.HTTPRouteMatch{
		Path:    &gatewayv1.HTTPPathMatch{Type: ptr.To(gatewayv1.PathMatchExact), Value: ptr.To("/v1/videos/sync")},
		Headers: rule.Matches[0].Headers,
	})
	route.Spec.Rules = nil
	for matches := rule.Matches; len(matches) > 0; {
		n := min(maxMatches, len(matches))
		rule.Matches = matches[:n:n]
		route.Spec.Rules = append(route.Spec.Rules, rule)
		matches = matches[n:]
	}
	if route.Labels == nil {
		route.Labels = map[string]string{}
	}
	route.Labels[stormGatewayLabel] = m.gatewayNamespace()
	return route, nil
}

func (m *ModelRouter) stormGrantKey(namespace string, service gatewayv1.ObjectName) client.ObjectKey {
	return client.ObjectKey{Namespace: namespace, Name: "storm-" + m.gatewayNamespace() + "-" + string(service)}
}

// Unlike the legacy namespace-wide grant, this authorizes only the selected
// HTTP Service. Never adopt a grant with a conflicting name.
func (m *ModelRouter) ensureStormGrant(ctx context.Context, key client.ObjectKey, service gatewayv1.ObjectName, routeName string) error {
	grant := &gatewayv1beta1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{routeIndex: routeName}, Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{stormGatewayLabel: m.gatewayNamespace()}},
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{{Group: gatewayv1.GroupName, Kind: "HTTPRoute", Namespace: gatewayv1.Namespace(m.gatewayNamespace())}},
			To:   []gatewayv1beta1.ReferenceGrantTo{{Kind: "Service", Name: ptr.To(service)}},
		},
	}
	var current gatewayv1beta1.ReferenceGrant
	err := m.Get(ctx, key, &current)
	if apierrors.IsNotFound(err) {
		return m.Create(ctx, grant)
	}
	if err != nil {
		return err
	}
	if current.Labels[stormGatewayLabel] != m.gatewayNamespace() {
		return fmt.Errorf("unmanaged ReferenceGrant %s", key)
	}
	if reflect.DeepEqual(current.Spec, grant.Spec) && current.Annotations[routeIndex] == routeName {
		return nil
	}
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[routeIndex] = routeName
	current.Spec = grant.Spec
	return m.Update(ctx, &current)
}

// Sweep only resources marked by this Gateway, including opt-outs and
// deletions missed while the controller was offline.
func (m *ModelRouter) pruneStormResources(ctx context.Context, routes, grants map[client.ObjectKey]bool, opts ...client.ListOption) error {
	selector := client.MatchingLabels{stormGatewayLabel: m.gatewayNamespace()}
	opts = append(opts, selector)
	var existing gatewayv1.HTTPRouteList
	if err := m.List(ctx, &existing, append(opts, client.InNamespace(m.gatewayNamespace()))...); err != nil {
		return err
	}
	var refs gatewayv1beta1.ReferenceGrantList
	if err := m.List(ctx, &refs, opts...); err != nil {
		return err
	}
	remove := func(obj client.Object) {
		if err := client.IgnoreNotFound(m.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID()), ResourceVersion: ptr.To(obj.GetResourceVersion())})); err != nil {
			if apierrors.IsConflict(err) {
				// Re-evaluate ownership and desired state before retrying a stale delete.
				m.signalStormChange(obj)
				return
			}
			klog.ErrorS(err, "Failed to remove stale StormService Gateway resource", "object", client.ObjectKeyFromObject(obj))
		}
	}
	for i := range existing.Items {
		route := &existing.Items[i]
		if !routes[client.ObjectKeyFromObject(route)] {
			remove(route)
			continue
		}
		// A failed workload, Service or route read can leave the desired grant
		// unknown. Preserve the grant used by the last observed managed route
		// until the new backend is visible. Never create grants from observed data.
		for _, rule := range route.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				if ref.Namespace != nil && string(*ref.Namespace) != m.gatewayNamespace() {
					grants[m.stormGrantKey(string(*ref.Namespace), ref.Name)] = true
				}
			}
		}
	}
	for i := range refs.Items {
		grant := &refs.Items[i]
		if !grants[client.ObjectKeyFromObject(grant)] {
			remove(grant)
		}
	}
	return nil
}
