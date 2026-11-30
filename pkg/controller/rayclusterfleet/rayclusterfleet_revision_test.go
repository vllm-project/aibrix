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

package rayclusterfleet

import (
	"context"
	"encoding/json"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/rayclusterfleet/util"
)

// TestSyncRevisionSavesTheFleetRevisionAnnotation checks that a rollout saves
// the new revision in the fleet's revision annotation, as a Deployment does.
// The status subresource of a CRD keeps only .status, so the annotation must
// not be written with the status update, and the status written alongside it
// must survive the annotation update. The annotation is saved with a patch of
// that annotation alone, so the fleet's spec is never written back.
func TestSyncRevisionSavesTheFleetRevisionAnnotation(t *testing.T) {
	ctx := context.Background()
	var fleetUpdates int
	var fleetPatches []string
	f := newFleetTestFixture(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*orchestrationv1alpha1.RayClusterFleet); ok {
				fleetUpdates++
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*orchestrationv1alpha1.RayClusterFleet); ok {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				fleetPatches = append(fleetPatches, string(data))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	d := f.getFleet(t)
	d.Spec.Template.Spec.HeadGroupSpec.RayStartParams = map[string]string{"num-cpus": "1"}
	if err := f.reconciler.Update(ctx, d); err != nil {
		t.Fatalf("update fleet template: %v", err)
	}
	d = f.getFleet(t)
	rsList, err := f.reconciler.getReplicaSetsForFleet(ctx, d)
	if err != nil {
		t.Fatalf("list replica sets: %v", err)
	}

	fleetUpdates = 0
	newRS, _, err := f.reconciler.getAllReplicaSetsAndSyncRevision(ctx, d, rsList, true)

	if err != nil {
		t.Fatalf("sync revision: %v", err)
	}
	if got := newRS.Annotations[util.RevisionAnnotation]; got != "2" {
		t.Fatalf("new replica set revision = %q, want \"2\"", got)
	}
	stored := &orchestrationv1alpha1.RayClusterFleet{}
	if err := f.reconciler.Get(ctx, client.ObjectKeyFromObject(d), stored); err != nil {
		t.Fatalf("get fleet: %v", err)
	}
	if got := stored.Annotations[util.RevisionAnnotation]; got != "2" {
		t.Fatalf("stored fleet revision = %q, want \"2\"", got)
	}
	if fleetUpdates != 0 {
		t.Fatalf("the fleet was updated %d time(s); only its revision annotation should be patched", fleetUpdates)
	}
	want, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{util.RevisionAnnotation: "2"}}})
	if len(fleetPatches) != 1 || fleetPatches[0] != string(want) {
		t.Fatalf("fleet patches = %q, want one patch %s", fleetPatches, want)
	}
	cond := util.GetDeploymentCondition(stored.Status, orchestrationv1alpha1.RayClusterFleetProgressing)
	if cond == nil || cond.Reason != util.NewReplicaSetReason {
		t.Fatalf("Progressing condition = %+v, want reason %s", cond, util.NewReplicaSetReason)
	}
}
