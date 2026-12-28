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

package cache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type recordingQueueRouter struct {
	calls []types.PodList
}

func (r *recordingQueueRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	r.calls = append(r.calls, readyPodList)
	return "", nil
}

func (r *recordingQueueRouter) Len() int {
	return 0
}

func TestDonePodStatsNotifiesQueueRouterWithRoutablePodsOnly(t *testing.T) {
	const (
		modelName = "mock-slo"
		namespace = "default"
		requestID = "req-1"
	)

	recorder := &recordingQueueRouter{}
	store := InitWithModelRouterProvider(NewForTest(), func(string) (types.QueueRouter, error) {
		return recorder, nil
	})
	store.pendingLoadProvider = gapTestLoadProvider{load: 0.5}

	readyPod := requestTrackerTestPod("ready-0", namespace, modelName, "10.0.0.1")

	unreadyPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unready-0",
			Namespace: namespace,
			Labels:    map[string]string{constants.ModelLabelName: modelName},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.0.2",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionFalse},
			},
		},
	}

	now := metav1.NewTime(time.Now())
	terminatingPod := requestTrackerTestPod("terminating-0", namespace, modelName, "10.0.0.3")
	terminatingPod.DeletionTimestamp = &now

	noIPPod := requestTrackerTestPod("no-ip-0", namespace, modelName, "")

	store.addPod(readyPod)
	store.addPod(unreadyPod)
	store.addPod(terminatingPod)
	store.addPod(noIPPod)

	routingCtx := types.NewRoutingContext(context.Background(), "slo", modelName, "", requestID, "")
	routingCtx.SetTargetPod(readyPod)
	traceTerm := store.AddRequestCount(routingCtx, requestID, modelName)

	store.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	require.Len(t, recorder.calls, 1, "donePodStats should notify QueueRouter once when pending load drops below cap")
	gotPods := recorder.calls[0].All()
	require.Len(t, gotPods, 1, "QueueRouter drain should receive only routable pods")
	assert.Equal(t, readyPod.Name, gotPods[0].Name)
}

func TestDonePodStatsSkipsQueueRouterNotificationWhenNoRoutablePods(t *testing.T) {
	const (
		modelName = "mock-slo-unready"
		namespace = "default"
		requestID = "req-2"
	)

	recorder := &recordingQueueRouter{}
	store := InitWithModelRouterProvider(NewForTest(), func(string) (types.QueueRouter, error) {
		return recorder, nil
	})
	store.pendingLoadProvider = gapTestLoadProvider{load: 0.5}

	pod := requestTrackerTestPod("pod-0", namespace, modelName, "10.0.0.1")
	store.addPod(pod)

	routingCtx := types.NewRoutingContext(context.Background(), "slo", modelName, "", requestID, "")
	routingCtx.SetTargetPod(pod)
	traceTerm := store.AddRequestCount(routingCtx, requestID, modelName)

	// Pod becomes unready before the in-flight request finishes.
	unreadyPod := pod.DeepCopy()
	unreadyPod.Status.Conditions = []v1.PodCondition{
		{Type: v1.PodReady, Status: v1.ConditionFalse},
	}
	store.updatePod(pod, unreadyPod)

	store.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	assert.Empty(t, recorder.calls, "donePodStats must not notify QueueRouter when no pods are routable")
}
