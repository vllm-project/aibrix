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
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	aibrixconst "github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	controllerdrain "github.com/vllm-project/aibrix/pkg/controller/drain"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
	ctrlutil "github.com/vllm-project/aibrix/pkg/controller/util"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
	podutil "github.com/vllm-project/aibrix/pkg/utils"
)

type RoleRollingSyncer interface {
	Scale(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error)
	Rollout(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error)
	RolloutByStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, currentStep int32) (controllerdrain.Result, error)
	AllReady(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, error)
	CheckCurrentStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, int32, error)
}

type StatefulRoleSyncer struct {
	cli client.Client
	// To allow injection for testing.
	computeHashFunc func(template *v1.PodTemplateSpec, collisionCount *int32) string
	recorder        record.EventRecorder
}

func (s *StatefulRoleSyncer) Scale(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error) {
	// Clean up orphan PodSets left by the old PodSetRoleSyncer
	// when podGroupSize was switched from >1 to <=1.
	cleaned, err := cleanupOrphanPodSets(ctx, s.cli, roleSet, role)
	if err != nil {
		return controllerdrain.Result{Changed: cleaned}, err
	}
	if cleaned {
		klog.V(4).Infof("[StatefulRoleSyncer.Scale] cleaned orphan podsets for roleset %s/%s role %s, waiting for next reconcile", roleSet.Namespace, roleSet.Name, role.Name)
		return controllerdrain.Result{Changed: true}, nil
	}

	var podsToCreate, podsToDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	// delete pods that are in terminated state
	activePods, inactivePods := filterActivePods(allPods)
	terminatingPods, terminatedPods := filterTerminatingPods(inactivePods)
	podsToDelete = append(podsToDelete, terminatedPods...)

	// delete pods that cannot find the corresponding slot
	slots, toDelete := s.podSlotForRole(role, activePods)
	podsToDelete = append(podsToDelete, toDelete...)
	createBudget := int32(len(slots)) + MaxSurge(role) - int32(len(activePods)) - int32(len(terminatingPods))
	historicalBindings := historicalNodeBindingsForPodCreation(roleSet, role)
	// check pods for each slot
	for i := range slots {
		if len(slots[i]) == 0 {
			if createBudget <= 0 {
				continue
			}
			pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
			if err != nil {
				return controllerdrain.Result{}, err
			}
			renderStormServicePod(roleSet, role, pod, &i)
			maybeInjectHistoricalNodeAffinity(roleSet, role, pod, historicalBindings, &i, false)
			podsToCreate = append(podsToCreate, pod)
			createBudget--
		} else if len(slots[i]) > 1 {
			readyPods, notReadyPods := filterReadyPods(slots[i])
			roleTemplateHash := s.computeHashFunc(&role.Template, nil)
			updatedReadyPods, outdatedReadyPods := filterUpdatedPods(readyPods, roleTemplateHash)
			updatedNotReadyPods, outdatedNotReadyPods := filterUpdatedPods(notReadyPods, roleTemplateHash)
			podsToDelete = append(podsToDelete, outdatedNotReadyPods...)
			if len(updatedReadyPods) > 0 {
				// only keep 1 updated ready pod for each slot
				podsToDelete = append(podsToDelete, outdatedReadyPods...)
				podsToDelete = append(podsToDelete, updatedNotReadyPods...)
				if len(updatedReadyPods) > 1 {
					podsToDelete = append(podsToDelete, updatedReadyPods[1:]...)
				}
			} else {
				// keep 1 updated not ready pod & 1 outdated ready pod for each slot
				if len(outdatedReadyPods) > 1 {
					podsToDelete = append(podsToDelete, outdatedReadyPods[1:]...)
				}
				if len(updatedNotReadyPods) > 1 {
					podsToDelete = append(podsToDelete, updatedNotReadyPods[1:]...)
				}
			}
		}
	}
	created, err := createPodsInBatch(ctx, s.cli, podsToCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	cancelResult, err := controllerdrain.CancelPods(ctx, s.cli, s.recorder, roleSet, staleScaleInDrainingPods(activePods, podsToDelete), aibrixconst.PodDrainReasonScaleIn)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	revertResult, err := controllerdrain.CancelPods(ctx, s.cli, s.recorder, roleSet,
		revertedRolloutDrainingPods(activePods, podsToDelete, s.computeHashFunc(&role.Template, nil)), aibrixconst.PodDrainReasonRollout)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := controllerdrain.DeletePods(ctx, s.cli, s.recorder, roleSet, podsToDelete, role.Drain, aibrixconst.PodDrainReasonScaleIn, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Merge(cancelResult)
	result.Merge(revertResult)
	result.Changed = result.Changed || created > 0
	s.printLog(roleSet, role, podsToCreate, podsToDelete)
	return result, nil
}

func (s *StatefulRoleSyncer) readySlotNum(role *orchestrationv1alpha1.RoleSpec, allPods []*v1.Pod) int {
	activePods, _ := filterActivePods(allPods)
	slots, _ := s.podSlotForRole(role, activePods)
	var result int
	for i := range slots {
		ready, _ := filterReadyPods(slots[i])
		if len(ready) >= 1 {
			result++
		}
	}
	return result
}

func (s *StatefulRoleSyncer) updatedSlotNum(role *orchestrationv1alpha1.RoleSpec, allPods []*v1.Pod) (int32, int32, int32) {
	activePods, _ := filterActivePods(allPods)
	slots, _ := s.podSlotForRole(role, activePods)
	currentHash := s.computeHashFunc(&role.Template, nil)

	updatedTotal := 0
	updatedReadyTotal := 0
	outdatedTotal := 0
	for i := range slots {
		// Consider the slot updated if it contains any Pod with the new version
		hasNewVersion := false
		for _, pod := range slots[i] {
			if pod.Labels[constants.RoleTemplateHashLabelKey] == currentHash {
				hasNewVersion = true
				break
			}
		}
		if hasNewVersion {
			updatedTotal++
			if len(slots[i]) == 1 && podutil.IsPodReady(slots[i][0]) {
				updatedReadyTotal++
			}
		} else if len(slots[i]) > 0 {
			outdatedTotal++
		}
	}
	return int32(updatedTotal), int32(updatedReadyTotal), int32(outdatedTotal)
}

func (s *StatefulRoleSyncer) Rollout(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error) {
	var toCreate, toDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	expectedReplicas := getRoleReplicas(role)
	activePods, _ := filterActivePods(allPods)
	readySlotNum := s.readySlotNum(role, allPods)
	deleteBudget := int32(readySlotNum) - expectedReplicas + MaxUnavailable(role)
	createBudget := expectedReplicas + MaxSurge(role) - int32(len(allPods))
	roleTemplateHash := s.computeHashFunc(&role.Template, nil)
	klog.Infof("[StatefulRoleSyncer.Rollout] roleset %s/%s role %s expectedReplicas %d, deleteBudget %d, createBudget %d, template hash %s", roleSet.Namespace, roleSet.Name, role.Name, expectedReplicas, deleteBudget, createBudget, roleTemplateHash)

	slots, _ := s.podSlotForRole(role, activePods)
	var outdatedPods []*v1.Pod
	for i := range slots {
		if len(slots[i]) != 1 {
			continue
		}
		if slots[i][0].Labels[constants.RoleTemplateHashLabelKey] != roleTemplateHash {
			outdatedPods = append(outdatedPods, slots[i][0])
		}
	}
	strategy := roleUpdateStrategyTypeOrDefault(role)
	if strategy == orchestrationv1alpha1.InPlaceIfPossibleRoleUpdateStrategyType {
		possible, reason, err := canRolloutPodsInPlace(roleSet, role, outdatedPods, roleTemplateHash, s.computeHashFunc)
		if err != nil {
			return controllerdrain.Result{}, err
		}
		if possible {
			return controllerdrain.Result{}, rolloutPodsInPlace(ctx, s.cli, roleSet, role, outdatedPods, roleTemplateHash, deleteBudget, s.computeHashFunc, s.recorder)
		}
		recordInPlaceFallback(s.recorder, roleSet, role, reason)
	}
	historicalBindings := historicalNodeBindingsForPodCreation(roleSet, role)
	for i := range slots {
		if len(slots[i]) != 1 {
			// wait for scale to handle this slot
			continue
		}
		if slots[i][0].Labels[constants.RoleTemplateHashLabelKey] == roleTemplateHash {
			continue
		}
		if !podutil.IsPodReady(slots[i][0]) {
			toDelete = append(toDelete, slots[i][0])
			continue
		}
		if deleteBudget > 0 {
			toDelete = append(toDelete, slots[i][0])
			deleteBudget--
		} else if createBudget > 0 {
			pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
			if err != nil {
				return controllerdrain.Result{}, err
			}
			renderStormServicePod(roleSet, role, pod, &i)
			maybeInjectHistoricalNodeAffinity(roleSet, role, pod, historicalBindings, &i, true)
			toCreate = append(toCreate, pod)
			createBudget--
		}
	}
	created, err := createPodsInBatch(ctx, s.cli, toCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := deletePodsForRollout(ctx, s.cli, s.recorder, roleSet, toDelete, role.Drain, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Changed = result.Changed || created > 0
	s.printLog(roleSet, role, toCreate, toDelete)
	return result, nil
}

func (s *StatefulRoleSyncer) RolloutByStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, currentStep int32) (controllerdrain.Result, error) {
	var toCreate, toDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}

	expectedReplicas := getRoleReplicas(role)
	expectedUpdatedReplicas := utils.MinInt32((MaxSurge(role)+MaxUnavailable(role))*currentStep, expectedReplicas)
	activePods, _ := filterActivePods(allPods)
	readySlotNum := s.readySlotNum(role, allPods)
	deleteBudget := int32(readySlotNum) - expectedReplicas + MaxUnavailable(role)
	createBudget := expectedReplicas + MaxSurge(role) - int32(len(allPods))
	roleTemplateHash := s.computeHashFunc(&role.Template, nil)
	klog.Infof("[StatefulRoleSyncer.RolloutByStep] Step %d: roleset %s/%s role %s expectedReplicas %d, deleteBudget %d, createBudget %d, template hash %s", currentStep, roleSet.Namespace, roleSet.Name, role.Name, expectedReplicas, deleteBudget, createBudget, roleTemplateHash)

	updatedTotal, _, outdatedTotal := s.updatedSlotNum(role, allPods)

	// Constraints for this step:
	// By the end of the current step, we aim to have (expectedReplicas - expectedUpdatedReplicas) outdated Pods
	// and expectedUpdatedReplicas updated Pods.
	// Therefore, the create and delete budgets must not exceed the difference between the current and expected states.
	createBudget = utils.MinInt32(createBudget, expectedUpdatedReplicas-updatedTotal)
	deleteBudget = utils.MinInt32(deleteBudget, outdatedTotal-expectedReplicas+expectedUpdatedReplicas)

	klog.Infof("[StatefulRoleSyncer.RolloutByStep] Step %d: roleset %s/%s role %s expectedUpdatedReplicas %d, updatedTotal %d, outdatedTotal %d, deleteBudget %d, createBudget %d",
		currentStep, roleSet.Namespace, roleSet.Name, role.Name, expectedUpdatedReplicas, updatedTotal, outdatedTotal, deleteBudget, createBudget)
	slots, _ := s.podSlotForRole(role, activePods)
	strategy := roleUpdateStrategyTypeOrDefault(role)
	if strategy == orchestrationv1alpha1.InPlaceIfPossibleRoleUpdateStrategyType {
		var outdatedPods []*v1.Pod
		for i := range slots {
			if len(slots[i]) == 1 && slots[i][0].Labels[constants.RoleTemplateHashLabelKey] != roleTemplateHash {
				outdatedPods = append(outdatedPods, slots[i][0])
			}
		}
		possible, reason, err := canRolloutPodsInPlace(roleSet, role, outdatedPods, roleTemplateHash, s.computeHashFunc)
		if err != nil {
			return controllerdrain.Result{}, err
		}
		if possible {
			selected := selectInPlaceOutdatedPodsForStep(outdatedPods, roleTemplateHash, expectedUpdatedReplicas-updatedTotal)
			return controllerdrain.Result{}, rolloutPodsInPlace(ctx, s.cli, roleSet, role, selected, roleTemplateHash, deleteBudget, s.computeHashFunc, s.recorder)
		}
		recordInPlaceFallback(s.recorder, roleSet, role, reason)
	}
	historicalBindings := historicalNodeBindingsForPodCreation(roleSet, role)
	for i := range slots {
		if len(slots[i]) != 1 {
			// wait for scale to handle this slot
			continue
		}
		if slots[i][0].Labels[constants.RoleTemplateHashLabelKey] == roleTemplateHash {
			continue
		}
		if !podutil.IsPodReady(slots[i][0]) {
			toDelete = append(toDelete, slots[i][0])
			continue
		}
		if deleteBudget > 0 {
			toDelete = append(toDelete, slots[i][0])
			deleteBudget--
		} else if createBudget > 0 {
			pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
			if err != nil {
				return controllerdrain.Result{}, err
			}
			renderStormServicePod(roleSet, role, pod, &i)
			maybeInjectHistoricalNodeAffinity(roleSet, role, pod, historicalBindings, &i, true)
			toCreate = append(toCreate, pod)
			createBudget--
		}
	}
	created, err := createPodsInBatch(ctx, s.cli, toCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := deletePodsForRollout(ctx, s.cli, s.recorder, roleSet, toDelete, role.Drain, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Changed = result.Changed || created > 0
	s.printLog(roleSet, role, toCreate, toDelete)
	return result, nil
}

func (s *StatefulRoleSyncer) AllReady(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, error) {
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, err
	}
	activePods, inactivePods := filterActivePods(allPods)
	if len(inactivePods) != 0 {
		return false, nil
	}
	ready, notReady := filterReadyPods(activePods)
	if len(notReady) != 0 {
		return false, nil
	}
	updated, outdated := filterUpdatedPods(ready, s.computeHashFunc(&role.Template, nil))
	if len(outdated) != 0 {
		return false, nil
	}
	slots, toDelete := s.podSlotForRole(role, updated)
	if len(toDelete) != 0 {
		return false, nil
	}
	for i := range slots {
		if len(slots[i]) != 1 {
			return false, nil
		}
	}
	return true, nil
}

func (s *StatefulRoleSyncer) CheckCurrentStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, int32, error) {
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, 1, err
	}

	stepLength := MaxSurge(role) + MaxUnavailable(role)
	if stepLength < 1 {
		stepLength = 1
	}

	activePods, inactivePods := filterActivePods(allPods)
	ready, notReady := filterReadyPods(activePods)
	_, outdated := filterUpdatedPods(ready, s.computeHashFunc(&role.Template, nil))

	slotsActive, toDelete := s.podSlotForRole(role, activePods)
	updatedSlots, readySlots, outdatedSlots := s.updatedSlotNum(role, activePods)
	klog.Infof("[StatefulRoleSyncer.CheckCurrentStep] roleset %s/%s role %s updatedSlots: %d, updatedReadySlots: %d, outdatedSlots: %d",
		roleSet.Namespace, roleSet.Name, role.Name, updatedSlots, readySlots, outdatedSlots)

	// First, determine the current step based on the number of ready slots already updated.
	currentStep := (readySlots-1)/stepLength + int32(1)

	// Then, check whether we've entered the next step. This handles the following cases:
	// 1. Critical boundary where the current step has just finished:
	//    (len(toDelete) == 0 && int32(readySlots) == currentStep*stepLength && len(inactivePods) == 0 && len(notReady) == 0)
	// 2. The current step has already finished earlier, but no new slot has become ready yet.
	//    2.1 maxSurge is not allowed, so we terminate old slots first, leading to:
	//        int32(outdatedSlots) < int32(len(slotsActive)) - stepLength * currentStep
	//    2.2 maxUnavailable is not allowed, so we update new slots first, leading to:
	//        int32(updatedSlots) > currentStep * stepLength

	// Q: Why not use updatedSlots and outdatedSlots directly to calculate the current step?
	// A: To detect the critical boundary state precisely. The counts of updated and outdated slots
	//    are not sufficient to determine this — we must rely on the number of *ready* slots.
	if (len(toDelete) == 0 && readySlots == currentStep*stepLength && len(inactivePods) == 0 && len(notReady) == 0) ||
		updatedSlots > currentStep*stepLength ||
		outdatedSlots < int32(len(slotsActive))-stepLength*currentStep {
		currentStep++
	}

	allReady := len(toDelete) == 0 &&
		len(inactivePods) == 0 &&
		len(notReady) == 0 &&
		len(outdated) == 0 &&
		readySlots == int32(len(slotsActive))

	return allReady, currentStep, nil
}

func (s *StatefulRoleSyncer) printLog(roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, toCreate, toDelete []*v1.Pod) {
	var creationNames, deletionNames []string
	for _, pod := range toCreate {
		creationNames = append(creationNames, pod.Name)
	}
	for _, pod := range toDelete {
		deletionNames = append(deletionNames, pod.Name)
	}
	klog.Infof("roleset %s/%s role %s, toCreate %v, toDelete %v", roleSet.Namespace, roleSet.Name, role.Name, creationNames, deletionNames)
}

func (s *StatefulRoleSyncer) podSlotForRole(role *orchestrationv1alpha1.RoleSpec, activePods []*v1.Pod) (slots [][]*v1.Pod, toDelete []*v1.Pod) {
	expectedReplicas := getRoleReplicas(role)
	slots = make([][]*v1.Pod, expectedReplicas)
	for i := range activePods {
		indexStr, ok := activePods[i].Annotations[constants.RoleReplicaIndexAnnotationKey]
		if !ok {
			toDelete = append(toDelete, activePods[i])
			continue
		}
		index, err := strconv.Atoi(indexStr)
		if err != nil || index < 0 || index >= len(slots) {
			toDelete = append(toDelete, activePods[i])
			continue
		}
		slots[index] = append(slots[index], activePods[i])
	}
	return
}

type StatelessRoleSyncer struct {
	cli client.Client
	// To allow injection for testing.
	computeHashFunc func(template *v1.PodTemplateSpec, collisionCount *int32) string
	recorder        record.EventRecorder
}

func (s *StatelessRoleSyncer) Scale(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error) {
	// Clean up orphan PodSets left by the old PodSetRoleSyncer
	// when podGroupSize was switched from >1 to <=1.
	cleaned, err := cleanupOrphanPodSets(ctx, s.cli, roleSet, role)
	if err != nil {
		return controllerdrain.Result{Changed: cleaned}, err
	}
	if cleaned {
		klog.V(4).Infof("[StatelessRoleSyncer.Scale] cleaned orphan podsets for roleset %s/%s role %s, waiting for next reconcile", roleSet.Namespace, roleSet.Name, role.Name)
		return controllerdrain.Result{Changed: true}, nil
	}

	var toCreate, toDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	// delete pods that are in terminated state
	activePods, inactivePods := filterActivePods(allPods)
	_, terminatedPods := filterTerminatingPods(inactivePods)
	toDelete = append(toDelete, terminatedPods...)

	// reconcile active pods to meet expected replicas
	expectedReplicas := getRoleReplicas(role)
	diff := len(activePods) - int(expectedReplicas)
	if diff > 0 {
		sortPodsByTemplateHash(activePods, s.computeHashFunc(&role.Template, nil))
		readyPods, _ := filterReadyPods(activePods)
		readyCount := len(readyPods)
		minAvailable := expectedReplicas - MaxUnavailable(role)
		klog.Infof("[StatelessRoleSyncer.Scale] roleset %s/%s role %s readyPods %d, expectedReplicas %d, minAvailable %d, deleting pods...", roleSet.Namespace, roleSet.Name, role.Name, len(readyPods), expectedReplicas, minAvailable)
		for i := 0; i < len(activePods); i++ {
			if diff == 0 {
				break
			}
			if !podutil.IsPodDraining(activePods[i]) {
				continue
			}
			toDelete = append(toDelete, activePods[i])
			if podutil.IsPodReady(activePods[i]) {
				readyCount--
			}
			diff--
		}
		for i := 0; i < len(activePods); i++ {
			if diff == 0 {
				break
			}
			if podutil.IsPodDraining(activePods[i]) {
				continue
			}
			// Stop at the availability floor: removing a ready Pod here would violate
			// maxUnavailable. break (not continue) is safe because sortPodsByTemplateHash
			// orders not-ready Pods before ready ones, so the only not-ready Pod that can
			// sit behind us now is a rollout surge Pod, which must be kept — continue would
			// delete it and thrash with Rollout (it creates the surge, Scale deletes it).
			if podutil.IsPodReady(activePods[i]) && readyCount <= int(minAvailable) {
				break
			}
			toDelete = append(toDelete, activePods[i])
			if podutil.IsPodReady(activePods[i]) {
				readyCount--
			}
			diff--
		}
		klog.Infof("[StatelessRoleSyncer.Scale] roleset %s/%s role %s toDelete %d pods", roleSet.Namespace, roleSet.Name, role.Name, len(toDelete))
	} else if diff < 0 {
		klog.Infof("[StatelessRoleSyncer.Scale] roleset %s/%s role %s activePods %d, expectedReplicas %d, creating pods...", roleSet.Namespace, roleSet.Name, role.Name, len(activePods), expectedReplicas)
		terminatingPods, _ := filterTerminatingPods(allPods)
		terminatingPodCount := len(terminatingPods)
		// take pods that are in terminating state into account
		createBudget := utils.MinInt32(int32(-diff), expectedReplicas+MaxSurge(role)-int32(len(activePods))-int32(terminatingPodCount))
		for i := int32(0); i < createBudget; i++ {
			pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
			if err != nil {
				return controllerdrain.Result{}, err
			}
			renderStormServicePod(roleSet, role, pod, nil)
			toCreate = append(toCreate, pod)
		}
		klog.Infof("[StatelessRoleSyncer.Scale] roleset %s/%s role %s toCreate %d pods", roleSet.Namespace, roleSet.Name, role.Name, len(toCreate))
	}
	created, err := createPodsInBatch(ctx, s.cli, toCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	cancelResult, err := controllerdrain.CancelPods(ctx, s.cli, s.recorder, roleSet, staleScaleInDrainingPods(activePods, toDelete), aibrixconst.PodDrainReasonScaleIn)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	revertResult, err := controllerdrain.CancelPods(ctx, s.cli, s.recorder, roleSet,
		revertedRolloutDrainingPods(activePods, toDelete, s.computeHashFunc(&role.Template, nil)), aibrixconst.PodDrainReasonRollout)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := controllerdrain.DeletePods(ctx, s.cli, s.recorder, roleSet, toDelete, role.Drain, aibrixconst.PodDrainReasonScaleIn, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Merge(cancelResult)
	result.Merge(revertResult)
	result.Changed = result.Changed || created > 0
	return result, nil
}

// revertedRolloutDrainingPods returns the active pods that are draining for a
// rollout but match the current template again: the template was changed back
// before their drain completed. A rollout only processes outdated pods, so
// nothing else would clear these drains, and the pods would stay out of
// routing while counting as Ready. This runs from Scale because every rolling
// manager calls Scale on each pass, while the interleave manager skips
// RolloutByStep for a role whose pods are all updated and ready. Pods this
// pass deletes anyway are left alone.
func revertedRolloutDrainingPods(activePods, toDelete []*v1.Pod, templateHash string) []*v1.Pod {
	// In steady state there is nothing to delete and nothing reverted, so avoid
	// allocating the lookup map and the result slice unless they are needed.
	var deleteSet map[string]struct{}
	if len(toDelete) > 0 {
		deleteSet = make(map[string]struct{}, len(toDelete))
		for _, pod := range toDelete {
			if pod == nil {
				continue
			}
			deleteSet[podutil.GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
		}
	}
	var reverted []*v1.Pod
	for _, pod := range activePods {
		// IsPodDraining guards nil, so no separate nil check is needed here.
		if !podutil.IsPodDraining(pod) {
			continue
		}
		if pod.Annotations[aibrixconst.PodDrainReasonAnnotationKey] != aibrixconst.PodDrainReasonRollout {
			continue
		}
		if pod.Labels[constants.RoleTemplateHashLabelKey] != templateHash {
			continue
		}
		if deleteSet != nil {
			if _, deleting := deleteSet[podutil.GeneratePodKey(pod.Namespace, pod.Name)]; deleting {
				continue
			}
		}
		reverted = append(reverted, pod)
	}
	return reverted
}

func staleScaleInDrainingPods(activePods, toDelete []*v1.Pod) []*v1.Pod {
	deleteSet := make(map[string]struct{}, len(toDelete))
	for _, pod := range toDelete {
		if pod == nil {
			continue
		}
		deleteSet[pod.Namespace+"/"+pod.Name] = struct{}{}
	}
	stale := make([]*v1.Pod, 0)
	for _, pod := range activePods {
		if pod == nil || !podutil.IsPodDraining(pod) {
			continue
		}
		if pod.Annotations[aibrixconst.PodDrainReasonAnnotationKey] != aibrixconst.PodDrainReasonScaleIn {
			continue
		}
		if _, deleting := deleteSet[pod.Namespace+"/"+pod.Name]; deleting {
			continue
		}
		stale = append(stale, pod)
	}
	return stale
}

func deletePodsForRollout(ctx context.Context, cli client.Client, recorder record.EventRecorder, roleSet *orchestrationv1alpha1.RoleSet, pods []*v1.Pod, spec *orchestrationv1alpha1.RoleDrainSpec, now time.Time) (controllerdrain.Result, error) {
	readyPods, notReadyPods := splitPodsByReady(pods)
	result, err := controllerdrain.DeletePods(ctx, cli, recorder, roleSet, notReadyPods, nil, aibrixconst.PodDrainReasonRollout, now)
	if err != nil {
		return result, err
	}
	readyResult, err := controllerdrain.DeletePods(ctx, cli, recorder, roleSet, readyPods, spec, aibrixconst.PodDrainReasonRollout, now)
	if err != nil {
		return result, err
	}
	result.Merge(readyResult)
	return result, nil
}

// outdatedPodsToDelete chooses the outdated pods that a rollout pass deletes,
// given the pass's delete budget. outdated must be in sortPodsByActive order.
//
// Pods that are already draining come first. Each one stays selected until its
// drain completes, and a ready one counts against the budget: a draining pod
// stays Ready, so the budget computed from ready pods doesn't account for it,
// and each pass could otherwise start draining one more pod. The other pods
// follow as before: not-ready pods are always deleted, ready ones only while
// the budget lasts.
func outdatedPodsToDelete(outdated []*v1.Pod, deleteBudget int32) []*v1.Pod {
	var toDelete []*v1.Pod
	for _, pod := range outdated {
		if pod == nil {
			continue
		}
		if !podutil.IsPodDraining(pod) {
			continue
		}
		toDelete = append(toDelete, pod)
		if podutil.IsPodReady(pod) {
			deleteBudget--
		}
	}
	for _, pod := range outdated {
		if pod == nil {
			continue
		}
		if podutil.IsPodDraining(pod) {
			continue
		}
		// A not-ready outdated pod serves no traffic, so delete it regardless of
		// the budget; spend the budget only on ready ones. Use continue, not break,
		// so this does not depend on outdated being sorted not-ready before ready.
		if podutil.IsPodReady(pod) {
			if deleteBudget <= 0 {
				continue
			}
			deleteBudget--
		}
		toDelete = append(toDelete, pod)
	}
	return toDelete
}

func splitPodsByReady(pods []*v1.Pod) (readyPods, notReadyPods []*v1.Pod) {
	for _, pod := range pods {
		if podutil.IsPodReady(pod) {
			readyPods = append(readyPods, pod)
		} else {
			notReadyPods = append(notReadyPods, pod)
		}
	}
	return readyPods, notReadyPods
}

func (s *StatelessRoleSyncer) Rollout(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (controllerdrain.Result, error) {
	var toCreate, toDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	activePods, _ := filterActivePods(allPods)
	expectedReplicas := getRoleReplicas(role)
	roleTemplateHash := s.computeHashFunc(&role.Template, nil)
	updated, outdated := filterUpdatedPods(activePods, roleTemplateHash)
	klog.Infof("[StatelessRoleSyncer.Rollout] roleset %s/%s role %s updated %d, outdated %d, expectedReplicas %d, hash %s", roleSet.Namespace, roleSet.Name, role.Name, len(updated), len(outdated), expectedReplicas, roleTemplateHash)
	ready, _ := filterReadyPods(activePods)
	deleteBudget := int32(len(ready)) - expectedReplicas + MaxUnavailable(role)
	strategy := roleUpdateStrategyTypeOrDefault(role)
	if strategy == orchestrationv1alpha1.InPlaceIfPossibleRoleUpdateStrategyType {
		possible, reason, err := canRolloutPodsInPlace(roleSet, role, outdated, roleTemplateHash, s.computeHashFunc)
		if err != nil {
			return controllerdrain.Result{}, err
		}
		if possible {
			if err := s.rolloutInPlace(ctx, roleSet, role, outdated, roleTemplateHash, deleteBudget); err != nil {
				return controllerdrain.Result{}, err
			}
			return controllerdrain.Result{}, nil
		}
		recordInPlaceFallback(s.recorder, roleSet, role, reason)
	}
	sortPodsByActive(outdated)
	// 1. delete outdated pods
	toDelete = outdatedPodsToDelete(outdated, deleteBudget)
	// 2. created new pods
	terminatingPods, _ := filterTerminatingPods(allPods)
	terminatingPodCount := len(terminatingPods)
	// take terminating pods into account
	createBudget := utils.MinInt32(expectedReplicas+MaxSurge(role)-int32(len(activePods))-int32(terminatingPodCount), expectedReplicas-int32(len(updated)))
	historicalBindings := historicalNodeBindingsForPodCreation(roleSet, role)
	for i := int32(0); i < createBudget; i++ {
		pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
		if err != nil {
			return controllerdrain.Result{}, err
		}
		renderStormServicePod(roleSet, role, pod, nil)
		maybeInjectHistoricalNodeAffinity(roleSet, role, pod, historicalBindings, nil, false)
		toCreate = append(toCreate, pod)
	}
	klog.Infof("[StatelessRoleSyncer.Rollout] roleset %s/%s outdated %d, expectedReplicas %d, deleteBudget %d, createBudget %d, allPods %d, toDelete %d, toCreate %d", roleSet.Namespace, roleSet.Name, len(outdated), expectedReplicas, deleteBudget, createBudget, len(allPods), len(toDelete), len(toCreate))
	created, err := createPodsInBatch(ctx, s.cli, toCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := deletePodsForRollout(ctx, s.cli, s.recorder, roleSet, toDelete, role.Drain, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Changed = result.Changed || created > 0
	return result, nil
}

func (s *StatelessRoleSyncer) rolloutInPlace(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, outdated []*v1.Pod, roleTemplateHash string, unavailableBudget int32) error {
	return rolloutPodsInPlace(ctx, s.cli, roleSet, role, outdated, roleTemplateHash, unavailableBudget, s.computeHashFunc, s.recorder)
}

func rolloutPodsInPlace(ctx context.Context, cli client.Client, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, outdated []*v1.Pod, roleTemplateHash string, unavailableBudget int32, hashFunc func(*v1.PodTemplateSpec, *int32) string, recorder record.EventRecorder) error {
	sortPodsByActive(outdated)
	var candidates []*v1.Pod
	// First settle pods that were patched in a previous reconcile. A ready pod
	// with the target annotation still consumes disruption budget until kubelet
	// reports the desired runtime image and the hash label is promoted.
	for _, pod := range outdated {
		hadTargetAnnotation := pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey] == roleTemplateHash
		if completed, err := markInPlaceUpdateComplete(ctx, cli, roleSet, role, pod, roleTemplateHash); err != nil {
			return err
		} else if completed {
			if hadTargetAnnotation {
				recordInPlaceUpdateCompleted(recorder, roleSet, role, pod)
			}
			continue
		}
		if pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey] == roleTemplateHash {
			if podutil.IsPodReady(pod) {
				unavailableBudget--
			}
			continue
		}
		candidates = append(candidates, pod)
	}

	// Then patch new candidates with any remaining budget.
	for _, pod := range candidates {

		eligible, reason, err := canInPlaceUpdatePod(roleSet, role, pod, hashFunc)
		if err != nil {
			return err
		}
		if !eligible {
			return fmt.Errorf("role %s pod %s is not eligible for in-place update: %s", role.Name, pod.Name, reason)
		}
		if podutil.IsPodReady(pod) {
			if unavailableBudget <= 0 {
				continue
			}
			unavailableBudget--
		}
		if changed, err := patchPodImagesForInPlaceUpdate(ctx, cli, pod, role, roleTemplateHash); err != nil {
			return err
		} else if changed {
			recordInPlaceUpdateStarted(recorder, roleSet, role, pod)
		}
	}
	return nil
}

func canRolloutPodsInPlace(roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, outdated []*v1.Pod, roleTemplateHash string, hashFunc func(*v1.PodTemplateSpec, *int32) string) (bool, string, error) {
	for _, pod := range outdated {
		if pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey] == roleTemplateHash {
			continue
		}
		eligible, reason, err := canInPlaceUpdatePod(roleSet, role, pod, hashFunc)
		if err != nil {
			return false, "", err
		}
		if !eligible {
			return false, fmt.Sprintf("role %s pod %s cannot be updated in place: %s", role.Name, pod.Name, reason), nil
		}
	}
	return true, "", nil
}

// classifyInPlaceFallbackReason maps a fallback reason from canInPlaceUpdatePod,
// canRolloutPodsInPlace or the PodSet syncer to a fixed reason_class value. The
// reasons can embed Pod names, so unknown text maps to "other" rather than to a
// label value built from it.
func classifyInPlaceFallbackReason(reason string) string {
	switch {
	case strings.Contains(reason, "non-image pod fields changed"):
		return "non_image_field_changed"
	case strings.Contains(reason, "no container image changes found"):
		return "no_image_diff"
	case strings.Contains(reason, "pod is already updated"):
		return "already_updated"
	case strings.Contains(reason, "init container image changes require pod recreation"):
		return "init_container_changed"
	case strings.Contains(reason, "uses PodSet and cannot be updated in place"):
		return "podset_role"
	default:
		return "other"
	}
}

func recordInPlaceFallback(recorder record.EventRecorder, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, reason string) {
	metrics.RoleSetRoleInPlaceFallbackTotal.WithLabelValues(roleSet.Namespace, roleSet.Name, role.Name, classifyInPlaceFallbackReason(reason)).Inc()
	if recorder == nil {
		return
	}
	if reason == "" {
		reason = fmt.Sprintf("role %s cannot be updated in place", role.Name)
	}
	recorder.Eventf(roleSet, v1.EventTypeNormal, InPlaceFallbackEventType, "%s; falling back to recreate", reason)
}

func recordInPlaceUpdateStarted(recorder record.EventRecorder, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, pod *v1.Pod) {
	if recorder == nil {
		return
	}
	recorder.Eventf(roleSet, v1.EventTypeNormal, InPlaceUpdateStartedEventType, "role %s pod %s in-place image update started", role.Name, pod.Name)
}

func recordInPlaceUpdateCompleted(recorder record.EventRecorder, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, pod *v1.Pod) {
	if recorder == nil {
		return
	}
	recorder.Eventf(roleSet, v1.EventTypeNormal, InPlaceUpdateCompletedEventType, "role %s pod %s in-place image update completed", role.Name, pod.Name)
}

// RolloutByStep performs rollout in steps based on the defined step size
func (s *StatelessRoleSyncer) RolloutByStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec, currentStep int32) (controllerdrain.Result, error) {
	var toCreate, toDelete []*v1.Pod
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return controllerdrain.Result{}, err
	}

	activePods, _ := filterActivePods(allPods)
	expectedReplicas := getRoleReplicas(role)
	// Calculate the expected number of updated Pods based on the step size
	expectedUpdatedReplicas := utils.MinInt32((MaxSurge(role)+MaxUnavailable(role))*currentStep, expectedReplicas)
	roleTemplateHash := s.computeHashFunc(&role.Template, nil)
	updated, outdated := filterUpdatedPods(activePods, roleTemplateHash)
	klog.Infof("[StatelessRoleSyncer.RolloutByStep] Step %d: roleset %s/%s role %s updated %d, outdated %d, expectedReplicas %d, expectedUpdatedReplicas %d, hash %s", currentStep, roleSet.Namespace, roleSet.Name, role.Name, len(updated), len(outdated), expectedReplicas, expectedUpdatedReplicas, roleTemplateHash)
	if int32(len(updated)) >= expectedUpdatedReplicas {
		return controllerdrain.Result{}, nil
	}

	ready, _ := filterReadyPods(activePods)
	// Calculate the number of Pods that can be safely deleted, considering both step constraints and maxUnavailable:
	// - Step constraint: By the end of this step, we expect (expectedReplicas - expectedUpdatedReplicas) outdated Pods,
	//   so we must avoid deleting too many.
	deleteBudget := utils.MinInt32(int32(len(outdated))-expectedReplicas+expectedUpdatedReplicas, int32(len(ready))-expectedReplicas+MaxUnavailable(role))

	sortPodsByActive(outdated)
	strategy := roleUpdateStrategyTypeOrDefault(role)
	if strategy == orchestrationv1alpha1.InPlaceIfPossibleRoleUpdateStrategyType {
		possible, reason, err := canRolloutPodsInPlace(roleSet, role, outdated, roleTemplateHash, s.computeHashFunc)
		if err != nil {
			return controllerdrain.Result{}, err
		}
		if possible {
			selected := selectInPlaceOutdatedPodsForStep(outdated, roleTemplateHash, expectedUpdatedReplicas-int32(len(updated)))
			return controllerdrain.Result{}, s.rolloutInPlace(ctx, roleSet, role, selected, roleTemplateHash, deleteBudget)
		}
		recordInPlaceFallback(s.recorder, roleSet, role, reason)
	}
	// 1. delete outdated pods
	toDelete = outdatedPodsToDelete(outdated, deleteBudget)
	// 2. created new pods
	terminatingPods, _ := filterTerminatingPods(allPods)
	terminatingPodCount := len(terminatingPods)
	// take terminating pods into account
	// Calculate how many Pods can be created, considering both step constraints and maxSurge:
	// - Step constraint: By the end of this step, we aim to have expectedUpdatedReplicas new Pods,
	//   so we must avoid creating more than necessary.
	createBudget := utils.MinInt32(expectedReplicas+MaxSurge(role)-int32(len(activePods))-int32(terminatingPodCount), expectedUpdatedReplicas-int32(len(updated)))
	historicalBindings := historicalNodeBindingsForPodCreation(roleSet, role)
	for i := int32(0); i < createBudget; i++ {
		pod, err := ctrlutil.GetPodFromTemplate(&role.Template, roleSet, metav1.NewControllerRef(roleSet, orchestrationv1alpha1.SchemeGroupVersion.WithKind(orchestrationv1alpha1.RoleSetKind)))
		if err != nil {
			return controllerdrain.Result{}, err
		}
		renderStormServicePod(roleSet, role, pod, nil)
		maybeInjectHistoricalNodeAffinity(roleSet, role, pod, historicalBindings, nil, false)
		toCreate = append(toCreate, pod)
	}
	klog.Infof("[StatelessRoleSyncer.RolloutByStep] Step %d: roleset %s/%s outdated %d, expectedReplicas %d, expectedUpdatedReplicas %d, deleteBudget %d, createBudget %d, allPods %d, toDelete %d, toCreate %d", currentStep, roleSet.Namespace, roleSet.Name, len(outdated), expectedReplicas, expectedUpdatedReplicas, deleteBudget, createBudget, len(allPods), len(toDelete), len(toCreate))
	created, err := createPodsInBatch(ctx, s.cli, toCreate)
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result, err := deletePodsForRollout(ctx, s.cli, s.recorder, roleSet, toDelete, role.Drain, time.Now())
	if err != nil {
		return controllerdrain.Result{}, err
	}
	result.Changed = result.Changed || created > 0
	return result, nil
}

func selectInPlaceOutdatedPodsForStep(outdated []*v1.Pod, roleTemplateHash string, remaining int32) []*v1.Pod {
	var selected []*v1.Pod
	for _, pod := range outdated {
		if pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey] == roleTemplateHash {
			selected = append(selected, pod)
			continue
		}
		if remaining <= 0 {
			continue
		}
		selected = append(selected, pod)
		remaining--
	}
	return selected
}

func (s *StatelessRoleSyncer) AllReady(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, error) {
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, err
	}
	activePods, inactivePods := filterActivePods(allPods)
	if len(inactivePods) != 0 {
		return false, nil
	}
	ready, notReady := filterReadyPods(activePods)
	if len(notReady) != 0 {
		return false, nil
	}
	updated, outdated := filterUpdatedPods(ready, s.computeHashFunc(&role.Template, nil))
	if len(outdated) != 0 {
		return false, nil
	}
	expectedReplicas := getRoleReplicas(role)
	return len(updated) == int(expectedReplicas), nil
}

// CheckCurrentStep determines which step the current role is in
func (s *StatelessRoleSyncer) CheckCurrentStep(ctx context.Context, roleSet *orchestrationv1alpha1.RoleSet, role *orchestrationv1alpha1.RoleSpec) (bool, int32, error) {
	allPods, err := getRolePods(ctx, s.cli, roleSet.Namespace, roleSet.Name, role.Name)
	if err != nil {
		return false, 1, err
	}

	// The step size defaults to MaxSurge(role) + MaxUnavailable(role)
	stepLength := MaxSurge(role) + MaxUnavailable(role)
	if stepLength < 1 {
		stepLength = 1
	}

	activePods, inactivePods := filterActivePods(allPods)
	ready, notReady := filterReadyPods(activePods)

	// 'updated' contains ready Pods with the new version, while 'updatedActive' includes all new Pods regardless of readiness
	roleTemplateHash := s.computeHashFunc(&role.Template, nil)
	updated, outdated := filterUpdatedPods(ready, roleTemplateHash)
	updatedActive, outdatedActive := filterUpdatedPods(activePods, roleTemplateHash)
	klog.Infof("[StatelessRoleSyncer.CheckCurrentStep] roleset %s/%s role %s updatedReadyTotal: %d, outdatedReadyTotal: %d, updatedTotal: %d, outdatedTotal: %d",
		roleSet.Namespace, roleSet.Name, role.Name, len(updated), len(outdated), len(updatedActive), len(outdatedActive))

	expectedReplicas := getRoleReplicas(role)

	// First, determine the minimum current step based on the number of ready Pods with the updated version
	currentStep := int32(len(updated)-1)/stepLength + int32(1)

	// Then, consider whether we have already entered the next step. Handle the following cases:
	// 1. Critical boundary where the current step is just completed:
	//    (len(inactivePods) == 0 && len(notReady) == 0 && int32(len(updated)) == stepLength * currentStep)
	// 2. The current step was already completed earlier, but no new Pod has become ready yet:
	//    2.1 maxSurge is not allowed, so old Pods must be deleted first, resulting in:
	//        int32(len(outdatedActive)) < expectedReplicas - stepLength * currentStep
	//    2.2 maxUnavailable is not allowed, so new Pods are updated first, resulting in:
	//        int32(len(updatedActive)) > stepLength * currentStep

	// Q: Why not use updatedActive and outdatedActive directly to determine the current step?
	// A: To detect the exact boundary where the step has just completed.
	//    The counts of updatedActive and outdatedActive alone are not sufficient to identify this state;
	//    we must rely on the number of ready updated Pods.
	if (len(inactivePods) == 0 && len(notReady) == 0 && int32(len(updated)) == stepLength*currentStep) ||
		int32(len(updatedActive)) > stepLength*currentStep ||
		int32(len(outdatedActive)) < expectedReplicas-stepLength*currentStep {
		currentStep++
	}

	allReady := len(inactivePods) == 0 &&
		len(notReady) == 0 &&
		len(outdated) == 0 &&
		len(updated) >= int(expectedReplicas)

	return allReady, currentStep, nil
}

func GetRoleSyncer(cli client.Client, role *orchestrationv1alpha1.RoleSpec) RoleRollingSyncer {
	return GetRoleSyncerWithRecorder(cli, role, nil)
}

func GetRoleSyncerWithRecorder(cli client.Client, role *orchestrationv1alpha1.RoleSpec, recorder record.EventRecorder) RoleRollingSyncer {
	// Check if role requires PodSet (podGroupSize > 1)
	if role.PodGroupSize != nil && *role.PodGroupSize > 1 {
		return &PodSetRoleSyncer{
			cli:             cli,
			computeHashFunc: ctrlutil.ComputeHash,
			recorder:        recorder,
		}
	}

	// Use existing pod-based syncers for podGroupSize <= 1
	if role.Stateful {
		return &StatefulRoleSyncer{
			cli:             cli,
			computeHashFunc: ctrlutil.ComputeHash,
			recorder:        recorder,
		}
	}
	return &StatelessRoleSyncer{
		cli:             cli,
		computeHashFunc: ctrlutil.ComputeHash,
		recorder:        recorder,
	}
}
