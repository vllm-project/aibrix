/*
Copyright 2025 The Aibrix Team.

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
	"fmt"
	"sort"

	ctrlutil "github.com/vllm-project/aibrix/pkg/controller/util"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
)

const (
	ScalingEventType         = "Scaling"
	RolloutEventType         = "Rollout"
	HeadlessServiceEventType = "HeadlessServiceSynced"
	RoleServiceEventType     = "RoleServiceSynced"
)

// SetStormServiceCondition updates the stormService to include the provided condition. If the condition that
// we are about to add already exists and has the same status and reason then we are not going to update.
func SetStormServiceCondition(status *orchestrationv1alpha1.StormServiceStatus, condition orchestrationv1alpha1.Condition) {
	currentCond := utils.GetCondition(status.Conditions, condition.Type)
	if currentCond != nil && currentCond.Status == condition.Status && currentCond.Reason == condition.Reason {
		return
	}
	// Do not update lastTransitionTime if the status of the condition doesn't change.
	if currentCond != nil && currentCond.Status == condition.Status {
		condition.LastTransitionTime = currentCond.LastTransitionTime
	}
	newConditions := utils.FilterOutCondition(status.Conditions, condition.Type)
	status.Conditions = append(newConditions, condition)
}

// RemoveStormServiceCondition removes the stormService condition with the provided type.
func RemoveStormServiceCondition(status *orchestrationv1alpha1.StormServiceStatus, condType orchestrationv1alpha1.ConditionType) {
	status.Conditions = utils.FilterOutCondition(status.Conditions, condType)
}

// MaxUnavailable returns the maximum unavailable roleSets a rolling stormService can take.
func MaxUnavailable(stormService orchestrationv1alpha1.StormService) int32 {
	replicas := stormService.Spec.ResolvedReplicas()
	if !IsRollingUpdate(&stormService) || replicas == 0 {
		return int32(0)
	}
	// Error caught by validation
	_, maxUnavailable, _ := ResolveFenceposts(stormService.Spec.UpdateStrategy.MaxSurge, stormService.Spec.UpdateStrategy.MaxUnavailable, replicas)
	if maxUnavailable > replicas {
		return replicas
	}
	return maxUnavailable
}

// MinAvailable returns the minimum available roleSets of a given stormService
func MinAvailable(stormService *orchestrationv1alpha1.StormService) int32 {
	if !IsRollingUpdate(stormService) {
		return int32(0)
	}
	return stormService.Spec.ResolvedReplicas() - MaxUnavailable(*stormService)
}

// MaxSurge returns the maximum surge roleSets a rolling stormService can take.
func MaxSurge(stormService *orchestrationv1alpha1.StormService) int32 {
	if !IsRollingUpdate(stormService) {
		return int32(0)
	}
	// Error caught by validation
	maxSurge, _, _ := ResolveFenceposts(stormService.Spec.UpdateStrategy.MaxSurge, stormService.Spec.UpdateStrategy.MaxUnavailable, stormService.Spec.ResolvedReplicas())
	return maxSurge
}

// IsRollingUpdate returns true if the effective strategy type is a rolling update.
//
// It intentionally resolves the strategy through EffectiveUpdateStrategyType instead of
// reading spec.updateStrategy.type directly, so a declared spec.mode wins over the
// (possibly CRD-defaulted) strategy type. In Pooled mode this returns false, which makes
// MaxSurge, MaxUnavailable and MinAvailable evaluate to 0 and keeps scaling() from ever
// creating RoleSets beyond spec.replicas for a pooled StormService.
func IsRollingUpdate(stormService *orchestrationv1alpha1.StormService) bool {
	effectiveType, err := EffectiveUpdateStrategyType(stormService)
	if err != nil {
		// An unresolvable mode/strategy combination must not surge; rollout() surfaces the error.
		return false
	}
	return effectiveType == orchestrationv1alpha1.RollingUpdateStormServiceStrategyType
}

// EffectiveUpdateStrategyType returns the update strategy type that drives the rollout path.
//
// A declared spec.mode is the source of truth: Replica mode replaces RoleSets through the
// RollingUpdate path and Pooled mode updates its single RoleSet through the InPlaceUpdate
// path. The webhook rejects a declared InPlaceUpdate strategy combined with Replica mode.
// The reverse conflict (Pooled with RollingUpdate) cannot be rejected at admission because
// the CRD defaults spec.updateStrategy.type to RollingUpdate whenever the updateStrategy
// block is present, so a RollingUpdate value is indistinguishable from the default; the
// controller resolves that conflict in favor of the declared mode and logs the override
// at verbose level only, because it recurs on every reconcile.
//
// When spec.mode is unset, the legacy updateStrategy.type selection is kept so existing
// manifests behave as before. ResolvedMode is intentionally not consulted for the inferred
// case: its replicas-based inference does not always match the declared strategy type
// (for example replicas: 1 with RollingUpdate infers Pooled but must keep rolling).
func EffectiveUpdateStrategyType(stormService *orchestrationv1alpha1.StormService) (orchestrationv1alpha1.StormServiceUpdateStrategyType, error) {
	declaredType := stormService.Spec.UpdateStrategy.Type
	if stormService.Spec.Mode != "" {
		switch mode := stormService.Spec.ResolvedMode(); mode {
		case orchestrationv1alpha1.StormServiceReplicaMode:
			if declaredType == orchestrationv1alpha1.InPlaceUpdateStormServiceStrategyType {
				// The webhook rejects Replica mode with a declared InPlaceUpdate, so this
				// branch is only reachable for objects that bypassed admission; keep a
				// verbose-only trace for those.
				klog.V(4).Infof("stormservice %s/%s declares mode %s, overriding updateStrategy.type %s with %s",
					stormService.Namespace, stormService.Name, mode, declaredType, orchestrationv1alpha1.RollingUpdateStormServiceStrategyType)
			}
			return orchestrationv1alpha1.RollingUpdateStormServiceStrategyType, nil
		case orchestrationv1alpha1.StormServicePooledMode:
			if declaredType == orchestrationv1alpha1.RollingUpdateStormServiceStrategyType {
				// RollingUpdate is the CRD default whenever the updateStrategy block is
				// present, so this override is steady state for pooled objects and fires
				// on every reconcile; log at verbose level to avoid flooding operator logs.
				klog.V(4).Infof("stormservice %s/%s declares mode %s, overriding updateStrategy.type %s with %s",
					stormService.Namespace, stormService.Name, mode, declaredType, orchestrationv1alpha1.InPlaceUpdateStormServiceStrategyType)
			}
			return orchestrationv1alpha1.InPlaceUpdateStormServiceStrategyType, nil
		default:
			return "", fmt.Errorf("unexpected stormService mode: %s", mode)
		}
	}
	switch declaredType {
	case "":
		// By default use RollingUpdate strategy
		return orchestrationv1alpha1.RollingUpdateStormServiceStrategyType, nil
	case orchestrationv1alpha1.RollingUpdateStormServiceStrategyType, orchestrationv1alpha1.InPlaceUpdateStormServiceStrategyType:
		return declaredType, nil
	default:
		return "", fmt.Errorf("unexpected stormService strategy type: %s", declaredType)
	}
}

// ResolveFenceposts resolves both maxSurge and maxUnavailable. This needs to happen in one
// step. For example:
//
// 2 desired, max unavailable 1%, surge 0% - should scale old(-1), then new(+1), then old(-1), then new(+1)
// 1 desired, max unavailable 1%, surge 0% - should scale old(-1), then new(+1)
// 2 desired, max unavailable 25%, surge 1% - should scale new(+1), then old(-1), then new(+1), then old(-1)
// 1 desired, max unavailable 25%, surge 1% - should scale new(+1), then old(-1)
// 2 desired, max unavailable 0%, surge 1% - should scale new(+1), then old(-1), then new(+1), then old(-1)
// 1 desired, max unavailable 0%, surge 1% - should scale new(+1), then old(-1)
func ResolveFenceposts(maxSurge, maxUnavailable *intstrutil.IntOrString, desired int32) (int32, int32, error) {
	surge, err := intstrutil.GetScaledValueFromIntOrPercent(intstrutil.ValueOrDefault(maxSurge, intstrutil.FromInt(0)), int(desired), true)
	if err != nil {
		return 0, 0, err
	}
	unavailable, err := intstrutil.GetScaledValueFromIntOrPercent(intstrutil.ValueOrDefault(maxUnavailable, intstrutil.FromInt(0)), int(desired), false)
	if err != nil {
		return 0, 0, err
	}

	if surge == 0 && unavailable == 0 {
		// Validation should never allow the user to explicitly use zero values for both maxSurge
		// maxUnavailable. Due to rounding down maxUnavailable though, it may resolve to zero.
		// If both fenceposts resolve to zero, then we should set maxUnavailable to 1 on the
		// theory that surge might not work due to quota.
		unavailable = 1
	}

	return int32(surge), int32(unavailable), nil
}

func getRoleSetRevision(roleSet *orchestrationv1alpha1.RoleSet) string {
	// Revision comparisons and history cleanup need the full name, not the shortened label.
	if name := roleSet.Annotations[constants.RoleSetRevisionAnnotationKey]; name != "" {
		return name
	}
	return roleSet.Labels[constants.StormServiceRevisionLabelKey]
}

func isRoleSetMatchRevision(roleSet *orchestrationv1alpha1.RoleSet, revision string) bool {
	return getRoleSetRevision(roleSet) == revision
}

func getRoleByName(roleSet *orchestrationv1alpha1.RoleSet, name string) *orchestrationv1alpha1.RoleSpec {
	for i := range roleSet.Spec.Roles {
		if roleSet.Spec.Roles[i].Name == name {
			return &roleSet.Spec.Roles[i]
		}
	}
	return nil
}

func isAllRoleUpdated(roleSet *orchestrationv1alpha1.RoleSet) bool {
	var updatedAndReady = true
	for _, roleStatus := range roleSet.Status.Roles {
		roleSpec := getRoleByName(roleSet, roleStatus.Name)
		if roleSpec == nil {
			continue
		}
		var expectedReplicas int32
		if roleSpec.Replicas != nil {
			expectedReplicas = *roleSpec.Replicas
		}
		if expectedReplicas != roleStatus.UpdatedReplicas {
			updatedAndReady = false
			break
		}
	}
	return updatedAndReady
}

func isAllRoleUpdatedAndReady(roleSet *orchestrationv1alpha1.RoleSet) bool {
	var updatedAndReady = true
	for _, roleStatus := range roleSet.Status.Roles {
		roleSpec := getRoleByName(roleSet, roleStatus.Name)
		if roleSpec == nil {
			continue
		}
		var expectedReplicas int32
		if roleSpec.Replicas != nil {
			expectedReplicas = *roleSpec.Replicas
		}
		if expectedReplicas != roleStatus.UpdatedReadyReplicas {
			updatedAndReady = false
			break
		}
	}
	return updatedAndReady
}

func filterRoleSetByRevision(roleSets []*orchestrationv1alpha1.RoleSet, revision string) (match, notMatch []*orchestrationv1alpha1.RoleSet) {
	match = []*orchestrationv1alpha1.RoleSet{}
	notMatch = []*orchestrationv1alpha1.RoleSet{}
	for i := range roleSets {
		if isRoleSetMatchRevision(roleSets[i], revision) {
			match = append(match, roleSets[i])
		} else {
			notMatch = append(notMatch, roleSets[i])
		}
	}
	return
}

func filterReadyRoleSets(roleSets []*orchestrationv1alpha1.RoleSet) (ready []*orchestrationv1alpha1.RoleSet, notReady []*orchestrationv1alpha1.RoleSet) {
	ready = []*orchestrationv1alpha1.RoleSet{}
	notReady = []*orchestrationv1alpha1.RoleSet{}
	for i := range roleSets {
		if utils.IsRoleSetReady(roleSets[i]) {
			ready = append(ready, roleSets[i])
		} else {
			notReady = append(notReady, roleSets[i])
		}
	}
	return
}

func filterTerminatingRoleSets(roleSets []*orchestrationv1alpha1.RoleSet) (active, terminating []*orchestrationv1alpha1.RoleSet) {
	terminating = []*orchestrationv1alpha1.RoleSet{}
	active = []*orchestrationv1alpha1.RoleSet{}
	for i := range roleSets {
		if roleSets[i].DeletionTimestamp != nil {
			terminating = append(terminating, roleSets[i])
		} else {
			active = append(active, roleSets[i])
		}
	}
	return
}

func sortRoleSetByReadiness(roleSets []*orchestrationv1alpha1.RoleSet) {
	sort.Slice(roleSets, func(i, j int) bool {
		return !utils.IsRoleSetReady(roleSets[i])
	})
}

type roleSetOrderRule func(a, b *orchestrationv1alpha1.RoleSet) int

const (
	roleSetOrderBefore = -1
	roleSetOrderSame   = 0
	roleSetOrderAfter  = 1
)

func sortRoleSetsByRules(roleSets []*orchestrationv1alpha1.RoleSet, rules ...roleSetOrderRule) {
	sort.SliceStable(roleSets, func(i, j int) bool {
		for _, rule := range rules {
			switch rule(roleSets[i], roleSets[j]) {
			case roleSetOrderBefore:
				return true
			case roleSetOrderAfter:
				return false
			}
		}
		return false
	})
}

func orderNilBeforeNonNil(a, b *orchestrationv1alpha1.RoleSet) int {
	if a == nil && b == nil {
		return roleSetOrderSame
	}
	if a == nil {
		return roleSetOrderBefore
	}
	if b == nil {
		return roleSetOrderAfter
	}
	return roleSetOrderSame
}

func orderOldRevisionBeforeUpdated(updatedRevision string) roleSetOrderRule {
	return func(a, b *orchestrationv1alpha1.RoleSet) int {
		aUpdated := isRoleSetMatchRevision(a, updatedRevision)
		bUpdated := isRoleSetMatchRevision(b, updatedRevision)
		if aUpdated == bUpdated {
			return roleSetOrderSame
		}
		if !aUpdated && bUpdated {
			return roleSetOrderBefore
		}
		return roleSetOrderAfter
	}
}

func orderNotReadyBeforeReady(a, b *orchestrationv1alpha1.RoleSet) int {
	aReady := utils.IsRoleSetReady(a)
	bReady := utils.IsRoleSetReady(b)
	if aReady == bReady {
		return roleSetOrderSame
	}
	if !aReady && bReady {
		return roleSetOrderBefore
	}
	return roleSetOrderAfter
}

// Sorts role sets: old revisions before new, and within the same revision class,
// not-ready before ready. Equivalent items keep their existing relative order.
func sortRoleSetByRevision(roleSets []*orchestrationv1alpha1.RoleSet, updatedRevision string) {
	sortRoleSetsByRules(
		roleSets,
		orderNilBeforeNonNil,
		orderOldRevisionBeforeUpdated(updatedRevision),
		orderNotReadyBeforeReady,
	)
}

// isServiceEqual compares two Kubernetes Service objects for equality
func isServiceEqual(a, b *corev1.Service) bool {
	return a.Spec.Type == b.Spec.Type &&
		apiequality.Semantic.DeepEqual(a.Spec.Selector, b.Spec.Selector) &&
		a.Spec.ClusterIP == b.Spec.ClusterIP &&
		a.Spec.PublishNotReadyAddresses == b.Spec.PublishNotReadyAddresses
}

// isRoleServiceEqual compares a generated per-role Service with its desired
// state. Unlike isServiceEqual it ignores ClusterIP, which the API server
// allocates, and compares the fields the controller owns: the selector, the
// ports and the readiness semantics. The managed-by label is compared so a
// removed label is restored instead of making the Service invisible to cleanup.
func isRoleServiceEqual(a, b *corev1.Service) bool {
	return a.Spec.Type == b.Spec.Type &&
		apiequality.Semantic.DeepEqual(a.Spec.Selector, b.Spec.Selector) &&
		apiequality.Semantic.DeepEqual(a.Spec.Ports, b.Spec.Ports) &&
		a.Spec.PublishNotReadyAddresses == b.Spec.PublishNotReadyAddresses &&
		a.Labels[constants.RoleServiceManagedByLabelKey] == b.Labels[constants.RoleServiceManagedByLabelKey]
}

// computeRoleRevisions compares roles between current and update StormService versions
// and returns a map of role names to their effective ControllerRevision info.
// This is the key function that links role-template-hash (detection) with ControllerRevision (ordering).
func computeRoleRevisions(current, update *orchestrationv1alpha1.StormService, currentCR, updateCR *apps.ControllerRevision) map[string]*apps.ControllerRevision {
	roleRevisions := make(map[string]*apps.ControllerRevision)

	// Get roles from both versions
	currentRoles := make(map[string]*orchestrationv1alpha1.RoleSpec)
	if current != nil && current.Spec.Template.Spec != nil {
		for i := range current.Spec.Template.Spec.Roles {
			role := &current.Spec.Template.Spec.Roles[i]
			currentRoles[role.Name] = role
		}
	}

	updateRoles := make(map[string]*orchestrationv1alpha1.RoleSpec)
	if update != nil && update.Spec.Template.Spec != nil {
		for i := range update.Spec.Template.Spec.Roles {
			role := &update.Spec.Template.Spec.Roles[i]
			updateRoles[role.Name] = role
		}
	}

	// For each role in the update version, determine which CR to use
	for roleName, updateRole := range updateRoles {
		currentRole, exists := currentRoles[roleName]
		if !exists {
			// New role, use updateCR
			roleRevisions[roleName] = updateCR
			klog.Infof("Role %s is new, using update revision %d (%s)", roleName, updateCR.Revision, updateCR.Name)
			continue
		}

		// Compare template hashes (same hash algorithm as role-template-hash label)
		currentHash := ctrlutil.ComputeHash(&currentRole.Template, nil)
		updateHash := ctrlutil.ComputeHash(&updateRole.Template, nil)

		if currentHash != updateHash {
			// Role template changed, use updateCR
			roleRevisions[roleName] = updateCR
			klog.Infof("Role %s template changed (hash %s -> %s), using update revision %d (%s)",
				roleName, currentHash, updateHash, updateCR.Revision, updateCR.Name)
		} else {
			// Role template unchanged, use currentCR
			roleRevisions[roleName] = currentCR
			klog.Infof("Role %s template unchanged (hash %s), keeping current revision %d (%s)",
				roleName, currentHash, currentCR.Revision, currentCR.Name)
		}
	}

	return roleRevisions
}

// aggregateRoleStatuses aggregates role statuses from all RoleSets by role name.
// This provides pod-level aggregation across all RoleSets, which is useful in both:
// - Pool mode: Multiple roles per RoleSet (e.g., prefill, decode)
// - Replica mode: Single role per RoleSet, aggregated across multiple RoleSets
//
// The aggregation behavior:
// - Replicas, ReadyReplicas, NotReadyReplicas: Aggregated from ALL RoleSets regardless of revision
// - UpdatedReplicas, UpdatedReadyReplicas: Only aggregated from RoleSets matching updateRevision
// - Ready Pods of a terminating RoleSet are draining, so they count as NotReadyReplicas
//
// This ensures that during a rollout, Updated* fields reflect pods at the target revision,
// while other fields show total capacity across all revisions.
//
// Returns aggregated role statuses sorted by role name for consistent output.
func aggregateRoleStatuses(roleSets []*orchestrationv1alpha1.RoleSet, updateRevision string) []orchestrationv1alpha1.RoleStatus {
	roleMap := make(map[string]orchestrationv1alpha1.RoleStatus)

	// Aggregate statuses from all RoleSets
	for _, rs := range roleSets {
		isUpdateRevision := isRoleSetMatchRevision(rs, updateRevision)
		terminating := rs.DeletionTimestamp != nil
		for _, roleStatus := range rs.Status.Roles {
			aggStatus := roleMap[roleStatus.Name]
			aggStatus.Name = roleStatus.Name
			// Always aggregate total capacity metrics from all RoleSets
			aggStatus.Replicas += roleStatus.Replicas
			readyReplicas := roleStatus.ReadyReplicas
			if terminating {
				aggStatus.NotReadyReplicas += readyReplicas
				readyReplicas = 0
			}
			aggStatus.ReadyReplicas += readyReplicas
			aggStatus.NotReadyReplicas += roleStatus.NotReadyReplicas
			// Only aggregate Updated* metrics from RoleSets matching the target revision
			if isUpdateRevision {
				aggStatus.UpdatedReplicas += roleStatus.Replicas
				aggStatus.UpdatedReadyReplicas += readyReplicas
			}
			roleMap[roleStatus.Name] = aggStatus
		}
	}

	// Convert map to slice and sort by role name for consistent output
	roleStatuses := make([]orchestrationv1alpha1.RoleStatus, 0, len(roleMap))
	for _, status := range roleMap {
		roleStatuses = append(roleStatuses, status)
	}

	sort.Slice(roleStatuses, func(i, j int) bool {
		return roleStatuses[i].Name < roleStatuses[j].Name
	})

	return roleStatuses
}
