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

package rayclusterreplicaset

import (
	"context"
	"fmt"
	"testing"
	"time"

	rayclusterv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/util/expectation"
)

// TestReconcileRequeuesUntilReadyClustersAreAvailable checks that a replica set
// with a cluster that is ready but not yet ready for minReadySeconds asks to be
// reconciled again after minReadySeconds, even while other clusters are still
// starting. Once a RayCluster is ready nothing else changes, so without the
// requeue availableReplicas stays below readyReplicas until some unrelated event.
func TestReconcileRequeuesUntilReadyClustersAreAvailable(t *testing.T) {
	// readyFor < 0 marks a cluster that is not ready yet.
	const notReady = time.Duration(-1)
	for _, tt := range []struct {
		name            string
		minReadySeconds int32
		readyFor        []time.Duration
		wantReady       int32
		wantAvailable   int32
		wantRequeue     time.Duration
	}{
		{name: "ready just now", minReadySeconds: 30, readyFor: []time.Duration{0}, wantReady: 1, wantAvailable: 0, wantRequeue: 30 * time.Second},
		{name: "ready for longer than minReadySeconds", minReadySeconds: 30, readyFor: []time.Duration{time.Minute}, wantReady: 1, wantAvailable: 1},
		{name: "no minReadySeconds", minReadySeconds: 0, readyFor: []time.Duration{0}, wantReady: 1, wantAvailable: 1},
		{name: "one of two ready just now, the other starting", minReadySeconds: 30, readyFor: []time.Duration{0, notReady}, wantReady: 1, wantAvailable: 0, wantRequeue: 30 * time.Second},
		{name: "one of two available, the other starting", minReadySeconds: 30, readyFor: []time.Duration{time.Minute, notReady}, wantReady: 1, wantAvailable: 1},
		{name: "one of two available, the other ready just now", minReadySeconds: 30, readyFor: []time.Duration{time.Minute, 0}, wantReady: 2, wantAvailable: 1, wantRequeue: 30 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = rayclusterv1.AddToScheme(scheme)
			_ = orchestrationv1alpha1.AddToScheme(scheme)
			labels := map[string]string{"app": "llm"}
			rs := &orchestrationv1alpha1.RayClusterReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "default", UID: "rs-uid", Generation: 1},
				Spec: orchestrationv1alpha1.RayClusterReplicaSetSpec{
					Replicas:        ptr.To(int32(len(tt.readyFor))),
					MinReadySeconds: tt.minReadySeconds,
					Selector:        &metav1.LabelSelector{MatchLabels: labels},
					Template:        orchestrationv1alpha1.RayClusterTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}},
				},
			}
			objects := []client.Object{rs}
			for i, readyFor := range tt.readyFor {
				name := fmt.Sprintf("c%d", i)
				var cluster rayclusterv1.RayCluster
				if readyFor == notReady {
					cluster = notReadyRayCluster(name, "default", "0", time.Unix(1, 0))
				} else {
					cluster = readyRayCluster(name, "default", "0", time.Unix(1, 0))
					readySince := metav1.NewTime(time.Now().Add(-readyFor))
					for j := range cluster.Status.Conditions {
						cluster.Status.Conditions[j].LastTransitionTime = readySince
					}
				}
				cluster.Labels = labels
				cluster.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(rs, controllerKind)}
				objects = append(objects, &cluster)
			}
			r := &RayClusterReplicaSetReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
					WithStatusSubresource(&orchestrationv1alpha1.RayClusterReplicaSet{}).Build(),
				Scheme:       scheme,
				Expectations: expectation.NewControllerExpectations(),
			}
			key := types.NamespacedName{Namespace: "default", Name: "rs"}

			result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})

			if err != nil {
				t.Fatalf("Reconcile returned error: %v", err)
			}
			got := &orchestrationv1alpha1.RayClusterReplicaSet{}
			if err := r.Get(context.Background(), key, got); err != nil {
				t.Fatalf("get replica set: %v", err)
			}
			if got.Status.ReadyReplicas != tt.wantReady || got.Status.AvailableReplicas != tt.wantAvailable {
				t.Fatalf("ready=%d available=%d, want ready=%d available=%d",
					got.Status.ReadyReplicas, got.Status.AvailableReplicas, tt.wantReady, tt.wantAvailable)
			}
			if result.RequeueAfter != tt.wantRequeue {
				t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, tt.wantRequeue)
			}
		})
	}
}
