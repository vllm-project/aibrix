// Copyright 2026 AIBrix Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build zmq

package kvevent

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
	"github.com/vllm-project/aibrix/pkg/constants"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func updateTestPod() *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "relabeled", Namespace: "default", Labels: map[string]string{
		constants.ModelLabelName: "old-model", constants.LoraIDLabel: "11", constants.KVEventsEnabledLabel: "true",
	}}, Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "127.0.0.1",
		Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}}
}

func setPodReady(pod *v1.Pod, ready bool) {
	status := v1.ConditionFalse
	if ready {
		status = v1.ConditionTrue
	}
	pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: status}}
}

// countSubscriberStarts makes m start real clients, as the other tests here do
// (no publisher is needed), and counts the starts.
func countSubscriberStarts(m *Manager) *int {
	starts := 0
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		c.ReplayTimeout = time.Millisecond
		starts++
		return startZMQSubscriber(c, h)
	}
	return &starts
}

// testPodProvider serves pods to OnPodAdd and Start as the store does.
type testPodProvider map[string]*v1.Pod

func (p testPodProvider) GetPod(_ context.Context, podKey string) (*PodInfo, bool) {
	pod, ok := p[podKey]
	if !ok {
		return nil, false
	}
	return podInfoFromPod(pod), true
}

func (p testPodProvider) RangePods(_ context.Context, f func(string, *PodInfo) bool) error {
	for key, pod := range p {
		if !f(key, podInfoFromPod(pod)) {
			break
		}
	}
	return nil
}

func newUpdateTestManager(t *testing.T) (*Manager, *mockSyncIndexerWithErrors) {
	t.Helper()
	m, indexer := newBackstopTestManager()
	m.enabled = true
	m.ctx, m.cancel = context.WithCancel(context.Background())
	t.Cleanup(m.Stop)
	return m, indexer
}

func TestManagerPodUpdateSubscribableIdentityChange(t *testing.T) {
	for _, field := range []string{"model", "lora"} {
		t.Run(field, func(t *testing.T) {
			m, indexer := newUpdateTestManager(t)
			oldPod := updateTestPod()
			newPod := oldPod.DeepCopy()
			if field == "model" {
				newPod.Labels[constants.ModelLabelName] = "new-model"
			} else {
				newPod.Labels[constants.LoraIDLabel] = "22"
			}
			if !isPodSubscribable(oldPod) || !isPodSubscribable(newPod) || !isSamePod(oldPod, newPod) {
				t.Fatal("fixture must isolate identity change while both pods remain subscribable at the same IP")
			}
			var handlers []*eventHandler
			var configs []*kvcache.ZMQClientConfig
			m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
				c.ReplayTimeout = time.Millisecond
				if len(configs) == 1 && !reflect.DeepEqual(indexer.removePrefixCalls, []removePrefixCall{{"old-model", 11, "default/relabeled"}}) {
					t.Fatal("old context must be purged exactly once before starting the new subscriber")
				}
				configs = append(configs, c)
				handlers = append(handlers, h.(*eventHandler))
				// Exercise the real client constructor, socket startup and shutdown. No
				// publisher is needed: ZMQ connects asynchronously to the loopback address.
				return startZMQSubscriber(c, h)
			}
			key := "default/relabeled"
			if err := m.subscribeToPod(m.ctx, key, podInfoFromPod(oldPod)); err != nil {
				t.Fatal(err)
			}
			oldClient, _ := m.subscribers.Load(key)
			t.Cleanup(oldClient.Stop)
			m.OnPodUpdate(oldPod, newPod)
			newClient, exists := m.subscribers.Load(key)
			if !exists || newClient == oldClient {
				t.Fatal("identity change must replace the old subscriber")
			}
			if oldClient.IsConnected() {
				t.Fatal("old subscriber was not stopped")
			}
			wantPurge := []removePrefixCall{{"old-model", 11, key}}
			if !reflect.DeepEqual(indexer.removePrefixCalls, wantPurge) {
				t.Fatalf("purges = %+v, want %+v", indexer.removePrefixCalls, wantPurge)
			}
			if len(handlers) != 2 {
				t.Fatalf("subscriber starts = %d, want 2", len(handlers))
			}
			wantModel, wantLora := podEventIdentity(newPod)
			if configs[1].ModelName != wantModel || configs[1].PodIP != newPod.Status.PodIP {
				t.Fatalf("new subscriber config = %+v", configs[1])
			}
			// Deliver through the handler actually passed to the new client, so missing
			// Labels in podInfoFromPod or reuse of oldPod changes the observed attribution.
			if err := handlers[1].HandleEvent(&kvcache.BlockStoredEvent{BlockHashes: []int64{42}, TokenIDs: [][]byte{{1}}}); err != nil {
				t.Fatal(err)
			}
			if len(indexer.storedEvents) != 1 {
				t.Fatalf("stored events = %d", len(indexer.storedEvents))
			}
			got := indexer.storedEvents[0]
			if got.ModelName != wantModel || got.LoraID != wantLora || got.SourcePod != key {
				t.Fatalf("new event attribution = %+v, want %s/%d/%s", got, wantModel, wantLora, key)
			}
		})
	}
}

func TestManagerPodUpdateSubscribeInterleavesStop(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	oldPod := updateTestPod()
	newPod := oldPod.DeepCopy()
	newPod.Labels[constants.LoraIDLabel] = "22"
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	var startedClient *kvcache.ZMQClient
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		c.ReplayTimeout = time.Millisecond
		var err error
		startedClient, err = startZMQSubscriber(c, h)
		if err != nil {
			return nil, err
		}
		// The real client is running, but the manager cannot see it until Store.
		close(entered)
		<-release
		return startedClient, nil
	}
	go func() { defer close(done); m.OnPodUpdate(oldPod, newPod) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("update did not reach subscriber startup")
	}
	// Stop must finish its Range before the new subscriber is stored.
	m.Stop()
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("update did not finish after startup was released")
	}
	if _, exists := m.subscribers.Load("default/relabeled"); exists {
		t.Error("subscriber stored after Stop must be removed by the post-subscribe stopped check")
	}
	if startedClient.IsConnected() {
		startedClient.Stop()
		t.Fatal("subscriber stored after Stop must have its sockets closed, not only be removed from the map")
	}
}

// TestManagerSubscribesWhenPodTurnsReady checks that a pod is first subscribed
// when it turns Ready, not when it starts Running: vLLM binds its replay
// socket only after loading the model, while the pod is Running but not Ready.
func TestManagerSubscribesWhenPodTurnsReady(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	key := "default/relabeled"

	pending := updateTestPod()
	pending.Status.Phase = v1.PodPending
	setPodReady(pending, false)
	loading := pending.DeepCopy()
	loading.Status.Phase = v1.PodRunning
	m.OnPodUpdate(pending, loading)
	if _, exists := m.subscribers.Load(key); exists || *starts != 0 {
		t.Fatalf("subscribed to a pod that is Running but not Ready (starts=%d)", *starts)
	}

	ready := loading.DeepCopy()
	setPodReady(ready, true)
	m.OnPodUpdate(loading, ready)
	client, exists := m.subscribers.Load(key)
	if !exists || *starts != 1 {
		t.Fatalf("pod turned Ready: subscribed=%v, starts=%d; want one subscription", exists, *starts)
	}

	// Losing readiness later (a slow probe under load) keeps the subscription
	// and the pod's prefixes; turning Ready again starts no second client.
	notReady := ready.DeepCopy()
	setPodReady(notReady, false)
	m.OnPodUpdate(ready, notReady)
	m.OnPodUpdate(notReady, ready)
	if now, _ := m.subscribers.Load(key); now != client || *starts != 1 || !client.IsConnected() {
		t.Fatalf("a NotReady flap replaced or stopped the subscription (starts=%d)", *starts)
	}
	if len(indexer.removePrefixCalls) != 0 {
		t.Fatalf("a NotReady flap purged the pod's prefixes: %+v", indexer.removePrefixCalls)
	}
}

func TestManagerPodAddSubscribesOnlyWhenReady(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	key := "default/relabeled"
	pod := updateTestPod()
	m.podProvider = testPodProvider{key: pod}

	setPodReady(pod, false)
	m.OnPodAdd(pod)
	if _, exists := m.subscribers.Load(key); exists || *starts != 0 {
		t.Fatalf("subscribed to an added pod that is not Ready (starts=%d)", *starts)
	}

	setPodReady(pod, true)
	m.OnPodAdd(pod)
	if _, exists := m.subscribers.Load(key); !exists || *starts != 1 {
		t.Fatalf("added Ready pod: subscribed=%v, starts=%d; want one subscription", exists, *starts)
	}
}

// TestManagerPodRelabeledWhileNotReadyWaitsForReady checks that a model change
// on a pod that is not Ready still ends the old subscription and purges the old
// context at once, and starts the new subscription when the pod is Ready.
func TestManagerPodRelabeledWhileNotReadyWaitsForReady(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	key := "default/relabeled"
	oldPod := updateTestPod()
	if err := m.subscribeToPod(m.ctx, key, podInfoFromPod(oldPod)); err != nil {
		t.Fatal(err)
	}
	oldClient, _ := m.subscribers.Load(key)

	notReady := oldPod.DeepCopy()
	setPodReady(notReady, false)
	m.OnPodUpdate(oldPod, notReady)
	relabeled := notReady.DeepCopy()
	relabeled.Labels[constants.ModelLabelName] = "new-model"
	m.OnPodUpdate(notReady, relabeled)
	if _, exists := m.subscribers.Load(key); exists || *starts != 1 {
		t.Fatalf("relabeled pod that is not Ready: subscribed=%v, starts=%d; want the old client stopped and no new one", exists, *starts)
	}
	if oldClient.IsConnected() {
		t.Fatal("old subscriber was not stopped")
	}
	wantPurge := []removePrefixCall{{"old-model", 11, key}}
	if !reflect.DeepEqual(indexer.removePrefixCalls, wantPurge) {
		t.Fatalf("purges = %+v, want %+v", indexer.removePrefixCalls, wantPurge)
	}

	ready := relabeled.DeepCopy()
	setPodReady(ready, true)
	m.OnPodUpdate(relabeled, ready)
	client, exists := m.subscribers.Load(key)
	if !exists || *starts != 2 {
		t.Fatalf("relabeled pod turned Ready: subscribed=%v, starts=%d; want a new subscription", exists, *starts)
	}
	if client == oldClient {
		t.Fatal("the old subscriber was reused for the new model")
	}
	if !reflect.DeepEqual(indexer.removePrefixCalls, wantPurge) {
		t.Fatalf("purges = %+v, want only %+v", indexer.removePrefixCalls, wantPurge)
	}
}

// TestManagerStartWaitsForReady checks that Start, which subscribes the pods
// already in the store when the gateway starts, skips a pod that is not Ready
// and leaves it to the update that makes it Ready.
func TestManagerStartWaitsForReady(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	ready := updateTestPod()
	ready.Name = "ready"
	loading := updateTestPod()
	loading.Name = "loading"
	setPodReady(loading, false)
	m.podProvider = testPodProvider{"default/ready": ready, "default/loading": loading}

	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	if _, exists := m.subscribers.Load("default/ready"); !exists || *starts != 1 {
		t.Fatalf("Start: ready pod subscribed=%v, starts=%d; want only the Ready pod", exists, *starts)
	}

	nowReady := loading.DeepCopy()
	setPodReady(nowReady, true)
	m.OnPodUpdate(loading, nowReady)
	if _, exists := m.subscribers.Load("default/loading"); !exists || *starts != 2 {
		t.Fatalf("pod turned Ready after Start: subscribed=%v, starts=%d; want a subscription", exists, *starts)
	}
}

// TestManagerPodUpdateContainerRestart checks that a container restart inside a
// pod that keeps its IP is handled as a new pod: the old subscription ends, the
// pod's prefixes are purged once, and a new subscription starts when the pod is
// Ready again (issue #3728). Updates without a restart keep both.
func TestManagerPodUpdateContainerRestart(t *testing.T) {
	engine := func(restarts int32) v1.ContainerStatus {
		return v1.ContainerStatus{Name: "vllm", RestartCount: restarts}
	}
	sidecar := func(restarts int32) v1.ContainerStatus {
		return v1.ContainerStatus{Name: "sidecar", RestartCount: restarts}
	}
	// All containers share the pod's readiness; a pod is Ready only when all its
	// containers are.
	pod := func(isReady bool, statuses []v1.ContainerStatus) *v1.Pod {
		p := updateTestPod()
		setPodReady(p, isReady)
		for i := range statuses {
			statuses[i].Ready = isReady
		}
		p.Status.ContainerStatuses = statuses
		return p
	}
	ready := func(statuses ...v1.ContainerStatus) *v1.Pod { return pod(true, statuses) }
	notReady := func(statuses ...v1.ContainerStatus) *v1.Pod { return pod(false, statuses) }

	tests := []struct {
		name string
		// The subscribed pod, then the updates the gateway receives, in order.
		pods []*v1.Pod
		// Whether a container restarted: the pod's prefixes are purged once and
		// its subscription replaced, or neither happens.
		restart bool
	}{
		{
			// As the kubelet reports an engine container that exits: it
			// terminates, starts again with a higher count while the pod is not
			// Ready, then the pod turns Ready.
			name:    "engine restarts in place",
			pods:    []*v1.Pod{ready(engine(0)), notReady(engine(0)), notReady(engine(1)), ready(engine(1))},
			restart: true,
		},
		{
			name:    "readiness flap without a restart",
			pods:    []*v1.Pod{ready(engine(0)), notReady(engine(0)), ready(engine(0))},
			restart: false,
		},
		{
			// Every container counts: which one runs the engine is not known.
			name:    "another container restarts",
			pods:    []*v1.Pod{ready(engine(0), sidecar(0)), notReady(engine(0), sidecar(0)), ready(engine(0), sidecar(1))},
			restart: true,
		},
		{
			// The count may be reset to 0 when a node restart clears the
			// container runtime's state.
			name:    "restart count reset to 0",
			pods:    []*v1.Pod{ready(engine(2)), notReady(engine(0)), ready(engine(0))},
			restart: true,
		},
		{
			// A container is compared only when both updates carry its status.
			// A Ready pod without statuses does not occur; it isolates the rule.
			// The count is 1 so that a missing status read as 0 would differ.
			name:    "container statuses appear",
			pods:    []*v1.Pod{ready(), ready(engine(1))},
			restart: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, indexer := newUpdateTestManager(t)
			starts := countSubscriberStarts(m)
			key := "default/relabeled"
			if err := m.subscribeToPod(m.ctx, key, podInfoFromPod(tt.pods[0])); err != nil {
				t.Fatal(err)
			}
			oldClient, _ := m.subscribers.Load(key)
			for i := 1; i < len(tt.pods); i++ {
				m.OnPodUpdate(tt.pods[i-1], tt.pods[i])
			}
			client, exists := m.subscribers.Load(key)
			if !exists {
				t.Fatal("the pod is Ready again but not subscribed")
			}
			if !tt.restart {
				if len(indexer.removePrefixCalls) != 0 {
					t.Fatalf("purges = %+v, want none", indexer.removePrefixCalls)
				}
				if client != oldClient || *starts != 1 || !client.IsConnected() {
					t.Fatalf("the subscription was replaced or stopped (starts=%d)", *starts)
				}
				return
			}
			wantPurge := []removePrefixCall{{"old-model", 11, key}}
			if !reflect.DeepEqual(indexer.removePrefixCalls, wantPurge) {
				t.Fatalf("purges = %+v, want %+v", indexer.removePrefixCalls, wantPurge)
			}
			if client == oldClient || *starts != 2 || oldClient.IsConnected() {
				t.Fatalf("the subscription was not replaced (starts=%d)", *starts)
			}
		})
	}
}

func TestPodDPLayout(t *testing.T) {
	for name, tc := range map[string]struct {
		labels map[string]string
		want   dpLayout
	}{
		"unset":               {nil, dpLayout{size: 1, replayBase: 5558}},
		"one rank":            {map[string]string{constants.KVEventsDPSizeLabel: "1"}, dpLayout{size: 1, replayBase: 5558}},
		"ranks with replay":   {map[string]string{constants.KVEventsDPSizeLabel: "4", constants.KVEventsReplayPortLabel: "5600"}, dpLayout{size: 4, replayBase: 5600}},
		"replay port only":    {map[string]string{constants.KVEventsReplayPortLabel: "6000"}, dpLayout{size: 1, replayBase: 6000}},
		"ranks overlap 5558":  {map[string]string{constants.KVEventsDPSizeLabel: "2"}, dpLayout{size: 1, replayBase: 5558}},
		"replay inside range": {map[string]string{constants.KVEventsDPSizeLabel: "8", constants.KVEventsReplayPortLabel: "5560"}, dpLayout{size: 1, replayBase: 5560}},
		"bad size":            {map[string]string{constants.KVEventsDPSizeLabel: "zero"}, dpLayout{size: 1, replayBase: 5558}},
		"largest size":        {map[string]string{constants.KVEventsDPSizeLabel: "64", constants.KVEventsReplayPortLabel: "5700"}, dpLayout{size: 64, replayBase: 5700}},
		"size above cap":      {map[string]string{constants.KVEventsDPSizeLabel: "65", constants.KVEventsReplayPortLabel: "5700"}, dpLayout{size: 1, replayBase: 5700}},
		"size wraps ports":    {map[string]string{constants.KVEventsDPSizeLabel: "9223372036854775807", constants.KVEventsReplayPortLabel: "5700"}, dpLayout{size: 1, replayBase: 5700}},
		"bad port":            {map[string]string{constants.KVEventsReplayPortLabel: "70000"}, dpLayout{size: 1, replayBase: 5558}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, podDPLayout("default/pod", tc.labels))
		})
	}
}

// SGLang binds rank r's publisher on 5557 + r and its replay endpoint on the
// replay base + r; each rank's blocks go to its own index source.
func TestManagerSubscribesEachDPRank(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	pod := updateTestPod()
	pod.Labels[constants.KVEventsDPSizeLabel] = "3"
	pod.Labels[constants.KVEventsReplayPortLabel] = "5600"

	var configs []*kvcache.ZMQClientConfig
	handlers := map[string]*eventHandler{}
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		c.ReplayTimeout = time.Millisecond
		configs = append(configs, c)
		handlers[c.PodKey] = h.(*eventHandler)
		return startZMQSubscriber(c, h)
	}

	key := "default/relabeled"
	require.NoError(t, m.subscribeToPod(m.ctx, key, podInfoFromPod(pod)))

	require.Len(t, configs, 3)
	for rank, want := range []struct {
		source            string
		pubPort, replayPt int
	}{
		{key, 5557, 5600},
		{key + "@dp1", 5558, 5601},
		{key + "@dp2", 5559, 5602},
	} {
		assert.Equal(t, want.source, configs[rank].PodKey)
		assert.Equal(t, want.pubPort, configs[rank].PubPort)
		assert.Equal(t, want.replayPt, configs[rank].RouterPort)
		_, stored := m.subscribers.Load(want.source)
		assert.True(t, stored, want.source)
	}

	require.NoError(t, handlers[key+"@dp1"].HandleEvent(&kvcache.BlockStoredEvent{BlockHashes: []int64{1}, TokenIDs: [][]byte{{1}}}))
	require.Len(t, indexer.storedEvents, 1)
	assert.Equal(t, key+"@dp1", indexer.storedEvents[0].SourcePod)

	m.unsubscribeFromPod(key)
	m.subscribers.Range(func(k string, _ *kvcache.ZMQClient) bool {
		t.Errorf("subscriber %s left after unsubscribe", k)
		return true
	})
}

// Unsubscribing runs in the pod informer's handlers, so a pod with many ranks
// must not take a stop per rank in a row: the rank clients stop together.
func TestManagerUnsubscribesDPRanksConcurrently(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	pod := updateTestPod()
	pod.Labels[constants.KVEventsDPSizeLabel] = "16"
	pod.Labels[constants.KVEventsReplayPortLabel] = "5600"
	var pollTimeout time.Duration
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		c.ReplayTimeout = time.Millisecond
		pollTimeout = c.PollTimeout
		return startZMQSubscriber(c, h)
	}
	key := "default/relabeled"
	require.NoError(t, m.subscribeToPod(m.ctx, key, podInfoFromPod(pod)))
	require.Positive(t, pollTimeout)

	start := time.Now()
	m.unsubscribeFromPod(key)
	elapsed := time.Since(start)
	m.subscribers.Range(func(k string, _ *kvcache.ZMQClient) bool {
		t.Errorf("subscriber %s left after unsubscribe", k)
		return true
	})
	// One rank's stop waits up to a poll interval for its event loop; sixteen in
	// a row would take at least eight of them.
	assert.Less(t, elapsed, 8*pollTimeout, "the rank clients must stop concurrently")
}

// A rank that fails to start leaves no subscriber behind, so the next attempt
// subscribes every rank again.
func TestManagerDPRankSubscriptionIsAllOrNothing(t *testing.T) {
	m, _ := newUpdateTestManager(t)
	pod := updateTestPod()
	pod.Labels[constants.KVEventsDPSizeLabel] = "2"
	pod.Labels[constants.KVEventsReplayPortLabel] = "5600"
	m.startSubscriber = func(c *kvcache.ZMQClientConfig, h kvcache.EventHandler) (*kvcache.ZMQClient, error) {
		if c.PubPort == 5558 {
			return nil, errors.New("rank 1 failed")
		}
		c.ReplayTimeout = time.Millisecond
		return startZMQSubscriber(c, h)
	}
	require.Error(t, m.subscribeToPod(m.ctx, "default/relabeled", podInfoFromPod(pod)))
	_, stored := m.subscribers.Load("default/relabeled")
	assert.False(t, stored)
}

// Changing the rank layout replaces the subscriptions and purges the pod.
func TestManagerPodUpdateDPLayoutChange(t *testing.T) {
	m, indexer := newUpdateTestManager(t)
	starts := countSubscriberStarts(m)
	oldPod := updateTestPod()
	newPod := oldPod.DeepCopy()
	newPod.Labels[constants.KVEventsDPSizeLabel] = "2"
	newPod.Labels[constants.KVEventsReplayPortLabel] = "5600"

	key := "default/relabeled"
	require.NoError(t, m.subscribeToPod(m.ctx, key, podInfoFromPod(oldPod)))
	m.OnPodUpdate(oldPod, newPod)

	assert.Equal(t, 3, *starts, "one rank before, two after")
	assert.Equal(t, []removePrefixCall{{"old-model", 11, key}}, indexer.removePrefixCalls)
	_, rank1 := m.subscribers.Load(key + "@dp1")
	assert.True(t, rank1)
}
