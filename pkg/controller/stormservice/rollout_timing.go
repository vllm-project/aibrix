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
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/stormservice/metrics"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
)

// RolloutStartedAtAnnotationKey holds the RFC3339 time at which a StormService
// left the Ready condition. It lives on the object, so a rollout that spans a
// controller restart is still timed from its start.
const RolloutStartedAtAnnotationKey = "stormservice.orchestration.aibrix.ai/rollout-started-at"

func rolloutStrategyLabel(stormService *orchestrationv1alpha1.StormService) string {
	strategy := string(stormService.Spec.UpdateStrategy.Type)
	if strategy == "" {
		strategy = string(orchestrationv1alpha1.RollingUpdateStormServiceStrategyType)
	}
	return strategy
}

func isStormServiceReady(status *orchestrationv1alpha1.StormServiceStatus) bool {
	condition := utils.GetCondition(status.Conditions, orchestrationv1alpha1.StormServiceReady)
	return condition != nil && condition.Status == corev1.ConditionTrue
}

// trackRolloutDuration times a StormService from leaving the Ready condition
// until it is Ready again. checkpoint is the status read at the start of the
// reconcile and ready is the readiness computed in it.
//
// On Ready to not-Ready it stamps RolloutStartedAtAnnotationKey, keeping an
// existing stamp so that a retried reconcile does not restart the clock. On
// not-Ready to Ready it removes the stamp and observes the duration, only after
// the removal is persisted, so a failed write is retried without counting the
// rollout twice. A StormService that was never Ready has no stamp, so its first
// Ready records nothing.
func (r *StormServiceReconciler) trackRolloutDuration(ctx context.Context, stormService *orchestrationv1alpha1.StormService, checkpoint *orchestrationv1alpha1.StormServiceStatus, ready bool) error {
	if isStormServiceReady(checkpoint) == ready {
		return nil
	}
	startedAt, stamped := stormService.Annotations[RolloutStartedAtAnnotationKey]

	if !ready {
		if stamped {
			return nil
		}
		return r.patchRolloutStartedAt(ctx, stormService, time.Now().UTC().Format(time.RFC3339))
	}

	if !stamped {
		return nil
	}
	if err := r.patchRolloutStartedAt(ctx, stormService, ""); err != nil {
		return err
	}
	start, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		klog.Warningf("stormservice %s/%s has an invalid %s annotation %q: %v", stormService.Namespace, stormService.Name, RolloutStartedAtAnnotationKey, startedAt, err)
		return nil
	}
	metrics.StormServiceRolloutDuration.WithLabelValues(stormService.Namespace, stormService.Name, rolloutStrategyLabel(stormService)).Observe(time.Since(start).Seconds())
	return nil
}

// patchRolloutStartedAt sets the annotation to value, or removes it when value
// is empty, with a merge patch that names only this key, so annotations written
// by others since the read are kept. The patch runs on a copy because the
// response carries the status persisted before this reconcile, which would
// overwrite the status computed in it; only the annotations and the new
// resourceVersion are copied back.
func (r *StormServiceReconciler) patchRolloutStartedAt(ctx context.Context, stormService *orchestrationv1alpha1.StormService, value string) error {
	var annotation any // nil removes the key
	if value != "" {
		annotation = value
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{RolloutStartedAtAnnotationKey: annotation},
		},
	})
	if err != nil {
		return err
	}
	updated := stormService.DeepCopy()
	if err := r.Patch(ctx, updated, client.RawPatch(types.MergePatchType, body)); err != nil {
		return err
	}
	stormService.Annotations = updated.Annotations
	stormService.ResourceVersion = updated.ResourceVersion
	return nil
}
