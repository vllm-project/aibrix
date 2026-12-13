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

package modelclaim

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
)

const pendingStopPrefix = "model.aibrix.ai/pending-stop."

// Use cancellation so a short cleanup budget does not trip the runtime
// client's silence window for placement and health checks.
func relocationCleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(2*time.Second, cancel)
	return ctx, func() {
		timer.Stop()
		cancel()
	}
}

// Remember the activation while the wake path still has a verified snapshot.
// A marker stays on the original Pod and can survive a controller restart or
// a source Runtime outage. Re-evaluate it each time a new move is marked.
func (r *ModelClaimReconciler) rememberMovingSource(
	ctx context.Context, claim *modelv1alpha1.ModelClaim, pod *corev1.Pod, port int32, snapshot *RuntimeSnapshot,
) error {
	key := pendingStopPrefix + string(claim.UID)
	var instanceID string
	if snapshot != nil {
		model := snapshotModelByName(snapshot, servedModelName(claim))
		if model != nil && model.Port == port && model.ClaimRef != nil &&
			model.ClaimRef.Namespace == claim.Namespace && model.ClaimRef.UID != "" &&
			model.ClaimRef.UID == string(claim.UID) {
			instanceID = model.InstanceID
		}
	}
	if pod.Annotations[key] == instanceID {
		return nil
	}
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if instanceID == "" {
		delete(pod.Annotations, key)
	} else {
		if pod.Annotations == nil {
			pod.Annotations = make(map[string]string)
		}
		pod.Annotations[key] = instanceID
	}
	return r.Patch(ctx, pod, patch)
}

// Ensure the original activation is recorded and withdraw its route before
// replacing the instance in Claim status.
func (r *ModelClaimReconciler) recordPendingStop(ctx context.Context, claim *modelv1alpha1.ModelClaim, podName string) error {
	budget, cancel := relocationCleanupContext(ctx)
	defer cancel()
	pod, err := r.readPendingStopPod(budget, client.ObjectKey{Namespace: claim.Namespace, Name: podName})
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if key := pendingStopPrefix + string(claim.UID); pod.Annotations[key] == "" {
		instanceID, err := r.findSourceActivation(budget, claim, pod)
		if err != nil {
			return err
		}
		if instanceID != "" {
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations[key] = instanceID
		}
	}
	delete(pod.Annotations, constants.ModelClaimPodAnnotationPrefix+claim.Name)
	delete(pod.Annotations, constants.ModelClaimWakeAnnotationPrefix+claim.Name)
	return r.Patch(budget, pod, patch)
}

func (r *ModelClaimReconciler) findSourceActivation(
	ctx context.Context, claim *modelv1alpha1.ModelClaim, pod *corev1.Pod,
) (string, error) {
	if pod.Status.PodIP == "" {
		return "", fmt.Errorf("source Pod has no runtime address")
	}
	snapshot, err := r.Runtime.Snapshot(ctx, pod.Status.PodIP, DefaultRuntimePort)
	if err != nil {
		return "", err
	}
	if snapshot == nil {
		return "", fmt.Errorf("source runtime returned no snapshot")
	}
	model := snapshotModelByName(snapshot, servedModelName(claim))
	if model == nil || (model.ClaimRef != nil && model.ClaimRef.UID != "" && model.ClaimRef.UID != string(claim.UID)) {
		return "", nil
	}
	if model.InstanceID == "" || model.ClaimRef == nil || model.ClaimRef.Namespace != claim.Namespace ||
		model.ClaimRef.UID == "" {
		return "", fmt.Errorf("source runtime could not verify the old instance for %s", model.ModelName)
	}
	return model.InstanceID, nil
}

// Only inspect markers for this Claim, including source Pods that no longer
// match its placement selector.
func (r *ModelClaimReconciler) retrySourceStops(ctx context.Context, claim *modelv1alpha1.ModelClaim) error {
	reader := client.Reader(r.Client)
	// Finalization must see markers that have yet to reach the Pod informer.
	if !claim.DeletionTimestamp.IsZero() && r.APIReader != nil {
		reader = r.APIReader
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(claim.Namespace)); err != nil {
		return fmt.Errorf("list Pods for pending source stops: %w", err)
	}
	var errs []error
	key := pendingStopPrefix + string(claim.UID)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Annotations[key] == "" {
			continue
		}
		if err := r.retrySourceStop(ctx, claim, client.ObjectKeyFromObject(pod), key); err != nil {
			errs = append(errs, fmt.Errorf("pending source stop on %s: %w", pod.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *ModelClaimReconciler) retrySourceStop(parent context.Context, claim *modelv1alpha1.ModelClaim, podKey client.ObjectKey, key string) error {
	ctx, cancel := relocationCleanupContext(parent)
	defer cancel()
	pod, err := r.readPendingStopPod(ctx, podKey)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	instanceID := pod.Annotations[key]
	if instanceID == "" || !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return r.clearPendingStop(ctx, pod, key)
	}
	if pod.Status.PodIP == "" || pod.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("source Pod runtime is not available")
	}
	deleting := !claim.DeletionTimestamp.IsZero()
	// A live Claim may still own the engine on an unfinished move.
	if !deleting {
		for _, instance := range claim.Status.Instances {
			if instance.Pod == pod.Name {
				if !movingReason(instance.Reason) {
					return r.clearPendingStop(ctx, pod, key)
				}
				return nil
			}
		}
	}
	snapshot, err := r.Runtime.Snapshot(ctx, pod.Status.PodIP, DefaultRuntimePort)
	if err != nil {
		return err
	}
	if snapshot == nil {
		return fmt.Errorf("source runtime returned no snapshot")
	}
	modelName := servedModelName(claim)
	model := snapshotModelByName(snapshot, modelName)
	if model == nil || (model.InstanceID != "" && model.InstanceID != instanceID) {
		return r.clearPendingStop(ctx, pod, key)
	}
	if model.InstanceID == "" {
		return fmt.Errorf("source runtime did not report an instance ID")
	}
	// A stopping phase can be visible before its registry write succeeds.
	// Finalization needs an acknowledged stop before dropping the marker.
	if model.Phase != runtimePhaseStopping || deleting {
		err = r.Runtime.Deactivate(ctx, pod.Status.PodIP, DefaultRuntimePort, &DeactivateRequest{
			ModelName: modelName, Mode: DeactivateStop, InstanceID: instanceID,
		})
		if err != nil {
			r.Recorder.Eventf(claim, corev1.EventTypeWarning, "RelocatedEngineStopRetry",
				"will retry stopping the old engine on %s: %v", pod.Name, err)
			return err
		}
		r.Recorder.Eventf(claim, corev1.EventTypeNormal, "RelocatedEngineStopRequested",
			"requested a stop for the old engine on %s", pod.Name)
	}
	// A deleting Claim can hand off once the Runtime owns the stop. The GPU
	// ledger still guards the card until the old engine exits.
	if deleting {
		return r.clearPendingStop(ctx, pod, key)
	}
	return nil
}

func snapshotModelByName(snapshot *RuntimeSnapshot, name string) *RuntimeSnapshotModel {
	for i := range snapshot.Models {
		if snapshot.Models[i].ModelName == name {
			return &snapshot.Models[i]
		}
	}
	return nil
}

func (r *ModelClaimReconciler) readPendingStopPod(ctx context.Context, key client.ObjectKey) (*corev1.Pod, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	pod := &corev1.Pod{}
	return pod, reader.Get(ctx, key, pod)
}

func (r *ModelClaimReconciler) clearPendingStop(ctx context.Context, pod *corev1.Pod, key string) error {
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(pod.Annotations, key)
	return client.IgnoreNotFound(r.Patch(ctx, pod, patch))
}
