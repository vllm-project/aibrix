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

package roleset

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strconv"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	ssctrl "github.com/vllm-project/aibrix/pkg/controller/stormservice"
	ctrlutil "github.com/vllm-project/aibrix/pkg/controller/util"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
	podutil "github.com/vllm-project/aibrix/pkg/utils"
)

const (
	// Reasons for roleSet conditions
	//
	// Ready:

	ReadyConditionType       = "Ready"
	ProgressingConditionType = "Progressing"
	FailureConditionType     = "Failure"

	PodGroupSyncedEventType         = "PodGroupSynced"
	PodSyncedEventType              = "PodSynced"
	InPlaceFallbackEventType        = "InPlaceFallback"
	InPlaceUpdateStartedEventType   = "InPlaceUpdateStarted"
	InPlaceUpdateCompletedEventType = "InPlaceUpdateCompleted"
	FailureEventType                = "Failure"

	topologyPreferredAffinityWeight int32 = 100
)

// GetReadyReplicaCountForRole returns the number of ready roleSets corresponding to the given replica sets.
func GetReadyReplicaCountForRole(pods []*v1.Pod) int32 {
	totalReadyReplicas := int32(0)
	for _, pod := range pods {
		if pod != nil {
			if podutil.IsPodReady(pod) {
				totalReadyReplicas++
			}
		}
	}
	return totalReadyReplicas
}

// SetRoleSetCondition updates the roleSet to include the provided condition. If the condition that
// we are about to add already exists and has the same status and reason then we are not going to update.
func SetRoleSetCondition(status *orchestrationv1alpha1.RoleSetStatus, condition orchestrationv1alpha1.Condition) {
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

// RemoveRoleSetCondition removes the roleSet condition with the provided type.
func RemoveRoleSetCondition(status *orchestrationv1alpha1.RoleSetStatus, condType orchestrationv1alpha1.ConditionType) {
	status.Conditions = utils.FilterOutCondition(status.Conditions, condType)
}

var (
	ContainerInjectEnv   = sets.NewString(constants.RoleTemplateHashEnvKey, constants.StormServiceNameEnvKey, constants.RoleSetNameEnvKey, constants.RoleSetIndexEnvKey, constants.RoleNameEnvKey, constants.RoleReplicaIndexEnvKey)
	roleSetInheritLabels = map[string]bool{
		// TODO: move to const
		"name":           true,
		"previous-owner": true,
	}
)

func updateRoleRevisionLabels(pod *v1.Pod, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) {
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	roleRevisionKey := fmt.Sprintf("%s.%s", constants.RoleRevisionAnnotationPrefix, role.Name)
	if roleRevision, ok := roleSet.Annotations[roleRevisionKey]; ok {
		pod.Labels[constants.RoleRevisionLabelKey] = roleRevision
	}
	roleRevisionNameKey := fmt.Sprintf("%s.%s", constants.RoleRevisionNameAnnotationPrefix, role.Name)
	if roleRevisionName, ok := roleSet.Annotations[roleRevisionNameKey]; ok {
		pod.Labels[constants.RoleRevisionNameLabelKey] = utils.Shorten(roleRevisionName, false, false)
	}
}

func renderStormServicePod(roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, pod *v1.Pod, roleIndex *int) {
	templateHash := ctrlutil.ComputeHash(&role.Template, nil)
	if roleIndex != nil {
		// add role template hash to pod name, to avoid pod name duplication during rollout
		pod.Name = utils.Shorten(fmt.Sprintf("%s-%s-%s-%d", roleSet.Name, role.Name, templateHash, *roleIndex), false, false)
	} else {
		pod.GenerateName = utils.Shorten(fmt.Sprintf("%s-%s-", roleSet.Name, role.Name), false, true)
	}
	pod.Namespace = roleSet.Namespace
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	// inject pod labels
	pod.Labels[constants.RoleSetNameLabelKey] = roleSet.Name
	pod.Labels[constants.RoleNameLabelKey] = role.Name
	pod.Labels[constants.RoleTemplateHashLabelKey] = templateHash
	pod.Labels[constants.StormServiceNameLabelKey] = roleSet.Labels[constants.StormServiceNameLabelKey]
	for k, v := range roleSet.Labels {
		if _, ok := roleSetInheritLabels[k]; ok {
			pod.Labels[k] = v
		}
	}
	if roleSet.Spec.SchedulingStrategy != nil {
		if roleSet.Spec.SchedulingStrategy.CoschedulingSchedulingStrategy != nil {
			pod.Labels[constants.CoschedulingPodGroupNameLabelKey] = roleSet.Name
		}
		if roleSet.Spec.SchedulingStrategy.GodelSchedulingStrategy != nil {
			pod.Labels[constants.GodelPodGroupNameAnnotationKey] = roleSet.Name
		}
		if roleSet.Spec.SchedulingStrategy.VolcanoSchedulingStrategy != nil {
			pod.Labels[constants.VolcanoPodGroupNameAnnotationKey] = roleSet.Name
			if pod.Spec.SchedulerName == "" {
				pod.Spec.SchedulerName = "volcano"
			}
		}
	}

	// inject pod annotations
	pod.Annotations[constants.RoleSetIndexAnnotationKey] = roleSet.Annotations[constants.RoleSetIndexAnnotationKey]
	if roleIndex != nil {
		pod.Annotations[constants.RoleReplicaIndexAnnotationKey] = strconv.Itoa(*roleIndex)
		// inject to label as well for routing service discovery (some engines use label selector to find pods only)
		pod.Labels[constants.RoleReplicaIndexLabelKey] = strconv.Itoa(*roleIndex)
	}
	if roleSet.Spec.SchedulingStrategy != nil {
		if roleSet.Spec.SchedulingStrategy.VolcanoSchedulingStrategy != nil {
			pod.Annotations[constants.VolcanoPodGroupNameAnnotationKey] = roleSet.Name
			ensureVolcanoTaskSpec(pod.Labels, pod.Annotations, role.Name)
		}
		if roleSet.Spec.SchedulingStrategy.GodelSchedulingStrategy != nil {
			pod.Annotations[constants.GodelPodGroupNameAnnotationKey] = roleSet.Name
		}
	}

	updateRoleRevisionLabels(pod, roleSet, role)

	// manually set the hostname and subdomain for FQDN
	pod.Spec.Hostname = pod.Name
	pod.Spec.Subdomain = roleSet.Labels[constants.StormServiceNameLabelKey]

	// inject container env
	for i := range pod.Spec.Containers {
		injectContainerEnvVars(
			&pod.Spec.Containers[i],
			roleSet,
			role,
			roleIndex,
			templateHash,
		)
	}

	// inject topology co-location affinity if TopologyPolicy is specified
	if roleSet.Spec.TopologyPolicy != nil {
		injectTopologyAffinity(&pod.Spec, roleSet, role.Name, roleSet.Spec.TopologyPolicy)
	}
}

// injectContainerEnvVars injects env variables into container.
// Note: Built-in env variables are added first to ensure they're available for expansion
// in user-defined env variables. User-defined env variables maintain their original order
// from the container spec, which should be stable across reconcile loops if the upstream
// RoleSpec preserves order (e.g., through YAML unmarshalling). Otherwise, unnecessary pod
// updates may occur.
func injectContainerEnvVars(
	container *v1.Container,
	roleSet *orchestrationv1alpha1.RoleSet,
	role *orchestrationv1alpha1.RoleSpec,
	roleIndex *int,
	templateHash string,
) {
	// Use slice to maintain env variable order
	envs := make([]v1.EnvVar, 0, len(container.Env)+6)
	builtInEnvs := []v1.EnvVar{
		{
			Name:  constants.StormServiceNameEnvKey,
			Value: roleSet.Labels[constants.StormServiceNameLabelKey],
		},
		{
			Name:  constants.RoleSetNameEnvKey,
			Value: roleSet.Name,
		},
		{
			Name:  constants.RoleSetIndexEnvKey,
			Value: roleSet.Annotations[constants.RoleSetIndexAnnotationKey],
		},
		{
			Name:  constants.RoleNameEnvKey,
			Value: role.Name,
		},
		{
			Name:  constants.RoleTemplateHashEnvKey,
			Value: templateHash,
		},
	}

	if roleIndex != nil {
		builtInEnvs = append(builtInEnvs, v1.EnvVar{
			Name:  constants.RoleReplicaIndexEnvKey,
			Value: strconv.Itoa(*roleIndex),
		})
	}
	envs = append(envs, builtInEnvs...)

	// Add original container env variables, skipping built-in envs
	for _, env := range container.Env {
		if !ContainerInjectEnv.Has(env.Name) {
			envs = append(envs, env)
		}
	}

	container.Env = envs
}

func ensureVolcanoTaskSpec(labels, annotations map[string]string, roleName string) {
	if _, ok := annotations[constants.VolcanoTaskSpecKey]; !ok {
		annotations[constants.VolcanoTaskSpecKey] = roleName
	}
	if _, ok := labels[constants.VolcanoTaskSpecKey]; !ok {
		labels[constants.VolcanoTaskSpecKey] = roleName
	}
}

// injectTopologyAffinityToPodSpec injects pod affinity into the given PodSpec
// based on the TopologyPolicy and provided matching labels.
func injectTopologyAffinityToPodSpec(
	spec *v1.PodSpec,
	matchLabels map[string]string,
	topologyKey string,
	mode orchestrationv1alpha1.TopologyPolicyMode,
) {
	affinityTerm := v1.PodAffinityTerm{
		TopologyKey: topologyKey,
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: matchLabels,
		},
	}

	if spec.Affinity == nil {
		spec.Affinity = &v1.Affinity{}
	}
	if spec.Affinity.PodAffinity == nil {
		spec.Affinity.PodAffinity = &v1.PodAffinity{}
	}

	// The API defaults Mode to Preferred; this fallback keeps direct callers and older objects safe.
	if mode == "" {
		mode = orchestrationv1alpha1.TopologyPolicyPreferred
	}
	switch mode {
	case orchestrationv1alpha1.TopologyPolicyRequired:
		// avoid duplicate terms
		for _, term := range spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			if term.TopologyKey == topologyKey &&
				term.LabelSelector != nil &&
				reflect.DeepEqual(term.LabelSelector.MatchLabels, matchLabels) {
				return
			}
		}
		spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution =
			append(spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution, affinityTerm)
	default:
		weightedTerm := v1.WeightedPodAffinityTerm{
			Weight:          topologyPreferredAffinityWeight,
			PodAffinityTerm: affinityTerm,
		}
		for _, term := range spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
			if term.Weight == weightedTerm.Weight &&
				term.PodAffinityTerm.TopologyKey == topologyKey &&
				term.PodAffinityTerm.LabelSelector != nil &&
				reflect.DeepEqual(term.PodAffinityTerm.LabelSelector.MatchLabels, matchLabels) {
				return
			}
		}
		spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution =
			append(spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution, weightedTerm)
	}
}

func filterRolePods(role *orchestrationv1alpha1.RoleSpec, pods []*v1.Pod) []*v1.Pod {
	var filtered []*v1.Pod
	for i := range pods {
		if pods[i].Labels[constants.RoleNameLabelKey] == role.Name {
			filtered = append(filtered, pods[i])
		}
	}
	return filtered
}

// getTopologyMatchLabels returns the match labels for topology affinity based on the TopologyPolicy scope.
// If the scope is invalid, it returns false.
// - TopologyStormServiceScope: match on StormService name only.
// - TopologyRoleSetScope: match on StormService name and RoleSet name.
// - TopologyRoleScope: match on StormService name and Role name.
func getTopologyMatchLabels(
	roleSet *orchestrationv1alpha1.RoleSet,
	roleName string,
	tp *orchestrationv1alpha1.TopologyPolicy,
) (map[string]string, bool) {
	stormServiceName := roleSet.Labels[constants.StormServiceNameLabelKey]
	if stormServiceName == "" {
		klog.Warningf("RoleSet %s/%s missing label %q; skipping topology policy enforcement",
			roleSet.Namespace, roleSet.Name, constants.StormServiceNameLabelKey)
		return nil, false
	}

	var matchLabels map[string]string
	switch tp.Scope {
	case orchestrationv1alpha1.TopologyStormServiceScope:
		matchLabels = map[string]string{
			constants.StormServiceNameLabelKey: stormServiceName,
		}
	case orchestrationv1alpha1.TopologyRoleSetScope:
		matchLabels = map[string]string{
			constants.StormServiceNameLabelKey: stormServiceName,
			constants.RoleSetNameLabelKey:      roleSet.Name,
		}
	case orchestrationv1alpha1.TopologyRoleScope:
		matchLabels = map[string]string{
			constants.StormServiceNameLabelKey: stormServiceName,
			constants.RoleNameLabelKey:         roleName,
		}
	default:
		klog.Warningf("RoleSet %s/%s: unsupported TopologyPolicy.Scope=%q",
			roleSet.Namespace, roleSet.Name, tp.Scope)
		return nil, false
	}
	return matchLabels, true
}

func injectTopologyAffinity(
	spec *v1.PodSpec,
	roleSet *orchestrationv1alpha1.RoleSet,
	roleName string,
	tp *orchestrationv1alpha1.TopologyPolicy,
) {
	if !validateTopologyKey(roleSet, tp) {
		return
	}

	matchLabels, ok := getTopologyMatchLabels(roleSet, roleName, tp)
	if !ok {
		return
	}

	injectTopologyAffinityToPodSpec(spec, matchLabels, tp.Key, tp.Mode)
}

func validateTopologyKey(roleSet *orchestrationv1alpha1.RoleSet, tp *orchestrationv1alpha1.TopologyPolicy) bool {
	if tp.Key != "" {
		return true
	}

	klog.Warningf("RoleSet %s/%s has empty TopologyPolicy.Key; skipping topology policy enforcement",
		roleSet.Namespace, roleSet.Name)
	return false
}

func filterActivePods(pods []*v1.Pod) (active []*v1.Pod, inactive []*v1.Pod) {
	for i := range pods {
		if podutil.IsPodActive(pods[i]) {
			active = append(active, pods[i])
		} else {
			inactive = append(inactive, pods[i])
		}
	}
	return
}

func filterTerminatingPods(pods []*v1.Pod) (terminating []*v1.Pod, notTerminating []*v1.Pod) {
	for i := range pods {
		if pods[i].DeletionTimestamp != nil {
			terminating = append(terminating, pods[i])
		} else {
			notTerminating = append(notTerminating, pods[i])
		}
	}
	return
}

func filterPodsByIndex(pods []*v1.Pod, index int) (result []*v1.Pod) {
	for i := range pods {
		if pods[i].Annotations[constants.RoleReplicaIndexAnnotationKey] == strconv.Itoa(index) {
			result = append(result, pods[i])
		}
	}
	return
}

func filterReadyPods(pods []*v1.Pod) (ready []*v1.Pod, notReady []*v1.Pod) {
	for i := range pods {
		if podutil.IsPodActive(pods[i]) && podutil.IsPodReady(pods[i]) {
			ready = append(ready, pods[i])
		} else {
			notReady = append(notReady, pods[i])
		}
	}
	return
}

// podMatchesTemplateHash reports whether the pod runs the template with the
// given hash. A pod with an unfinished in-place update is mid-change toward its
// target, so it does not match any template until the update completes, even
// when its hash label equals the current template, e.g. after the template was
// reverted during the update.
func podMatchesTemplateHash(pod *v1.Pod, templateHash string) bool {
	if pod.Labels[constants.RoleTemplateHashLabelKey] != templateHash {
		return false
	}
	_, inPlacePending := pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey]
	return !inPlacePending
}

// hasAbandonedInPlaceUpdate reports whether the pod was patched in place toward
// a template that is no longer current, e.g. because the template was reverted
// before the update finished. Such a pod has to be brought back to the current
// template whatever the rollout step, since it is already disrupted.
func hasAbandonedInPlaceUpdate(pod *v1.Pod, templateHash string) bool {
	target, ok := pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey]
	return ok && target != templateHash
}

func filterUpdatedPods(pods []*v1.Pod, templateHash string) (updated []*v1.Pod, outdated []*v1.Pod) {
	for i := range pods {
		if podMatchesTemplateHash(pods[i], templateHash) {
			updated = append(updated, pods[i])
		} else {
			outdated = append(outdated, pods[i])
		}
	}
	return
}

func sortPodsByActive(pods []*v1.Pod) {
	sort.Slice(pods, func(i, j int) bool {
		// Compare each property only when it differs between the two pods.
		// Returning true whenever pods[i] is in a state (e.g. both inactive, or
		// both active-but-not-ready) would make less(i,j) and less(j,i) both
		// true, which breaks the strict weak ordering sort.Slice requires.
		if podutil.IsPodActive(pods[i]) != podutil.IsPodActive(pods[j]) {
			return !podutil.IsPodActive(pods[i]) // inactive pods first
		}
		if podutil.IsPodReady(pods[i]) != podutil.IsPodReady(pods[j]) {
			return !podutil.IsPodReady(pods[i]) // not-ready pods first
		}
		if pods[i].CreationTimestamp.Before(&pods[j].CreationTimestamp) {
			return false
		}
		if pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp) {
			return true
		}
		// Deterministic tie-break: pods created in the same second would
		// otherwise let the informer cache's list order decide which one is
		// picked, so a later pass could pick a different pod. Break ties by name.
		return pods[i].Name < pods[j].Name
	})
}

// outdated notReady -> outdated ready -> current notReady -> current ready
func sortPodsByTemplateHash(pods []*v1.Pod, targetHash string) {
	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Labels[constants.RoleTemplateHashLabelKey] != pods[j].Labels[constants.RoleTemplateHashLabelKey] {
			if pods[i].Labels[constants.RoleTemplateHashLabelKey] == targetHash {
				return false
			}
			if pods[j].Labels[constants.RoleTemplateHashLabelKey] == targetHash {
				return true
			}
		}
		if !podutil.IsPodReady(pods[i]) {
			return true
		} else if !podutil.IsPodReady(pods[j]) {
			return false
		}
		return !pods[i].CreationTimestamp.Before(&pods[j].CreationTimestamp)
	})
}

func validateUpdateBudget(role *orchestrationv1alpha1.RoleSpec) error {
	expectedReplicas := getRoleReplicas(role)
	if expectedReplicas == 0 {
		return nil
	}
	_, _, err := ssctrl.ResolveFenceposts(role.UpdateStrategy.MaxSurge, role.UpdateStrategy.MaxUnavailable, expectedReplicas)
	if err != nil {
		return fmt.Errorf("role %s updateStrategy (maxSurge=%v, maxUnavailable=%v): %w", role.Name, role.UpdateStrategy.MaxSurge, role.UpdateStrategy.MaxUnavailable, err)
	}
	return nil
}

func MaxUnavailable(role *orchestrationv1alpha1.RoleSpec) int32 {
	expectedReplicas := getRoleReplicas(role)
	if expectedReplicas == 0 {
		return 0
	}
	// Budgets are validated before any role syncer runs.
	_, maxUnavailable, _ := ssctrl.ResolveFenceposts(role.UpdateStrategy.MaxSurge, role.UpdateStrategy.MaxUnavailable, expectedReplicas)
	if maxUnavailable > expectedReplicas {
		return expectedReplicas
	}
	return maxUnavailable
}

func MaxSurge(role *orchestrationv1alpha1.RoleSpec) int32 {
	expectedReplicas := getRoleReplicas(role)
	if expectedReplicas == 0 {
		return 0
	}
	// Budgets are validated before any role syncer runs.
	maxSurge, _, _ := ssctrl.ResolveFenceposts(role.UpdateStrategy.MaxSurge, role.UpdateStrategy.MaxUnavailable, expectedReplicas)
	return maxSurge
}

func getRoleReplicas(role *orchestrationv1alpha1.RoleSpec) int32 {
	if role.Replicas != nil && *role.Replicas > 0 {
		return *role.Replicas
	}
	return 0
}

func getRolePods(ctx context.Context, cli client.Client, namespace, roleSetName, roleName string) (pods []*v1.Pod, err error) {
	podList := &v1.PodList{}
	if err = cli.List(ctx, podList, client.InNamespace(namespace), client.MatchingLabels{
		constants.RoleNameLabelKey:    roleName,
		constants.RoleSetNameLabelKey: roleSetName,
	}); err != nil {
		return nil, err
	}
	for i := range podList.Items {
		pods = append(pods, &podList.Items[i])
	}
	return
}

func createPodsInBatch(ctx context.Context, cli client.Client, podsToCreate []*v1.Pod) (creation int, err error) {
	if len(podsToCreate) > PodBurst {
		podsToCreate = podsToCreate[:PodBurst]
	}
	return utils.SlowStartBatch(len(podsToCreate), PodOperationInitBatchSize, func(index int) error {
		pod := podsToCreate[index]
		err := cli.Create(ctx, pod)
		if err != nil {
			if apierrors.IsAlreadyExists(err) {
				klog.V(4).InfoS("Pod already exists, skipping", "pod", pod.Name)
				return nil
			}
			if apierrors.HasStatusCause(err, v1.NamespaceTerminatingCause) {
				// if the namespace is being terminated, we don't have to do
				// anything because any creation will fail
				return nil
			}
		}
		return err
	})
}

func deletePodsInBatch(ctx context.Context, cli client.Client, podsToDelete []*v1.Pod) (deletion int, err error) {
	if len(podsToDelete) > PodBurst {
		podsToDelete = podsToDelete[:PodBurst]
	}
	return utils.SlowStartBatch(len(podsToDelete), PodOperationInitBatchSize, func(index int) error {
		pod := podsToDelete[index]
		err := cli.Delete(ctx, pod)
		if err != nil {
			if apierrors.IsNotFound(err) {
				klog.V(4).InfoS("Pod already deleted, skipping", "pod", pod.Name)
				return nil
			}
		}
		return err
	})
}

// isOwnedByRoleSet checks whether an object's controller OwnerReference points to the given RoleSet.
func isOwnedByRoleSet(obj client.Object, roleSet *orchestrationv1alpha1.RoleSet) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller &&
			ref.APIVersion == orchestrationv1alpha1.SchemeGroupVersion.String() &&
			ref.Kind == orchestrationv1alpha1.RoleSetKind &&
			ref.UID == roleSet.UID {
			return true
		}
	}
	return false
}

// cleanupOrphanPods detects and deletes Pods that were directly created by the old
// StatefulRoleSyncer/StatelessRoleSyncer (OwnerRef → RoleSet) when podGroupSize switches
// from <=1 to >1. Returns true if at least one orphan Pod was successfully deleted.
func cleanupOrphanPods(ctx context.Context, cli client.Client, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, error) {
	allPods, err := getRolePods(ctx, cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, err
	}

	var orphanPods []*v1.Pod
	for _, pod := range allPods {
		if isOwnedByRoleSet(pod, roleSet) {
			orphanPods = append(orphanPods, pod)
		}
	}

	if len(orphanPods) == 0 {
		return false, nil
	}

	klog.V(4).Infof("[cleanupOrphanPods] found %d orphan pods for roleset %s/%s role %s, cleaning up",
		len(orphanPods), roleSet.Namespace, roleSet.Name, role.Name)
	cleaned := false
	var errs []error
	for _, pod := range orphanPods {
		if err := cli.Delete(ctx, pod); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
		} else {
			cleaned = true
		}
	}
	return cleaned, utilerrors.NewAggregate(errs)
}

// cleanupOrphanPodSets detects and deletes PodSets that were created by the old
// PodSetRoleSyncer when podGroupSize switches from >1 to <=1.
// Returns true if at least one orphan PodSet was successfully deleted.
func cleanupOrphanPodSets(ctx context.Context, cli client.Client, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, error) {
	allPodSets, err := getRolePodSets(ctx, cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, err
	}

	var orphanPodSets []*orchestrationv1alpha1.PodSet
	for _, podSet := range allPodSets {
		if isOwnedByRoleSet(podSet, roleSet) {
			orphanPodSets = append(orphanPodSets, podSet)
		}
	}

	if len(orphanPodSets) == 0 {
		return false, nil
	}

	klog.V(4).Infof("[cleanupOrphanPodSets] found %d orphan podsets for roleset %s/%s role %s, cleaning up",
		len(orphanPodSets), roleSet.Namespace, roleSet.Name, role.Name)
	cleaned := false
	var errs []error
	for _, podSet := range orphanPodSets {
		// Child Pods will be garbage collected via OwnerReferences by the Kubernetes GC.
		if err := cli.Delete(ctx, podSet); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
		} else {
			cleaned = true
		}
	}
	return cleaned, utilerrors.NewAggregate(errs)
}

func sortRolesByUpgradeOrder(roles []orchestrationv1alpha1.RoleSpec) []orchestrationv1alpha1.RoleSpec {
	sortedRoles := make([]orchestrationv1alpha1.RoleSpec, len(roles))
	copy(sortedRoles, roles)
	sort.SliceStable(sortedRoles, func(i, j int) bool {
		iOrder := sortedRoles[i].UpgradeOrder
		jOrder := sortedRoles[j].UpgradeOrder
		if iOrder == nil {
			// i is nil. If j is also nil, stable sort. If j is not nil, i comes after.
			// In both cases, i is not "less than" j.
			return false
		}
		if jOrder == nil {
			// i is not nil, but j is. i comes before.
			return true
		}
		// Both have explicit orders, sort by value.
		return *iOrder < *jOrder
	})
	return sortedRoles
}
