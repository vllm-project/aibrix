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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// mockRequestTracker implements RequestTracker for testing
type mockRequestTracker struct {
	addCalled       bool
	doneCalled      bool
	doneTraceCalled bool
	lastCtx         *types.RoutingContext
}

func requestTrackerTestPod(name, namespace, model, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				modelIdentifier: model,
			},
		},
		Status: v1.PodStatus{
			PodIP: ip,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodReady,
					Status: v1.ConditionTrue,
				},
			},
		},
	}
}

func (m *mockRequestTracker) AddRequestCount(ctx *types.RoutingContext, requestID string, modelName string) int64 {
	m.addCalled = true
	m.lastCtx = ctx
	return 1
}

func (m *mockRequestTracker) DoneRequestCount(ctx *types.RoutingContext, requestID string, modelName string, traceTerm int64) {
	m.doneCalled = true
	m.lastCtx = ctx
}

func (m *mockRequestTracker) DoneRequestTrace(ctx *types.RoutingContext, requestID string, modelName string, inputTokens int64, outputTokens int64, traceTerm int64) {
	m.doneTraceCalled = true
	m.lastCtx = ctx
}

// TestDoneRequestCount_NilContext verifies that DoneRequestCount handles nil context
// without panicking. This is critical for the panic fix where context cancellation
// leads to nil RoutingContext being passed to DoneRequestCount.
func TestDoneRequestCount_NilContext(t *testing.T) {
	cache := NewForTest()
	tracker := &mockRequestTracker{}
	cache.RegisterRequestTracker(tracker)

	t.Run("nil context should not panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			cache.DoneRequestCount(nil, "test-request", "test-model", 0)
		})

		assert.True(t, tracker.doneCalled, "tracker should be called")
		assert.Nil(t, tracker.lastCtx, "tracker should receive nil context")
	})

	t.Run("valid context should work normally", func(t *testing.T) {
		tracker.doneCalled = false
		ctx := types.NewRoutingContext(context.Background(), "test-algorithm", "test-model", "", "test-request", "")

		assert.NotPanics(t, func() {
			cache.DoneRequestCount(ctx, "test-request", "test-model", 0)
		})

		assert.True(t, tracker.doneCalled, "tracker should be called")
		assert.NotNil(t, tracker.lastCtx, "tracker should receive valid context")
		assert.Equal(t, "test-model", tracker.lastCtx.Model)
	})
}

// TestDoneRequestTrace_NilContext verifies that DoneRequestTrace handles nil context
// without panicking.
func TestDoneRequestTrace_NilContext(t *testing.T) {
	cache := NewForTest()
	tracker := &mockRequestTracker{}
	cache.RegisterRequestTracker(tracker)

	t.Run("nil context should not panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			cache.DoneRequestTrace(nil, "test-request", "test-model", 100, 50, 0)
		})

		assert.True(t, tracker.doneTraceCalled, "tracker should be called")
		assert.Nil(t, tracker.lastCtx, "tracker should receive nil context")
	})

	t.Run("valid context should work normally", func(t *testing.T) {
		tracker.doneTraceCalled = false
		ctx := types.NewRoutingContext(context.Background(), "test-algorithm", "test-model", "", "test-request", "")

		assert.NotPanics(t, func() {
			cache.DoneRequestTrace(ctx, "test-request", "test-model", 100, 50, 0)
		})

		assert.True(t, tracker.doneTraceCalled, "tracker should be called")
		assert.NotNil(t, tracker.lastCtx, "tracker should receive valid context")
	})
}

// TestAddRequestCount_NilContext verifies that AddRequestCount handles nil context
// gracefully.
func TestAddRequestCount_NilContext(t *testing.T) {
	cache := InitWithRequestTrace(NewForTest())
	tracker := &mockRequestTracker{}
	cache.RegisterRequestTracker(tracker)

	t.Run("nil context should not panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			traceTerm := cache.AddRequestCount(nil, "test-request", "test-model")
			assert.Greater(t, traceTerm, int64(0), "should return valid trace term")
		})

		assert.True(t, tracker.addCalled, "tracker should be called")
		assert.Nil(t, tracker.lastCtx, "tracker should receive nil context")
	})
}

// TestRequestTrackerChain_NilContext tests that multiple registered trackers
// all handle nil context correctly.
func TestRequestTrackerChain_NilContext(t *testing.T) {
	cache := NewForTest()
	tracker1 := &mockRequestTracker{}
	tracker2 := &mockRequestTracker{}
	cache.RegisterRequestTracker(tracker1)
	cache.RegisterRequestTracker(tracker2)

	t.Run("all trackers receive nil context", func(t *testing.T) {
		assert.NotPanics(t, func() {
			cache.DoneRequestCount(nil, "test-request", "test-model", 0)
		})

		assert.True(t, tracker1.doneCalled, "tracker1 should be called")
		assert.True(t, tracker2.doneCalled, "tracker2 should be called")
		assert.Nil(t, tracker1.lastCtx, "tracker1 should receive nil context")
		assert.Nil(t, tracker2.lastCtx, "tracker2 should receive nil context")
	})
}

// TestContextCancellation_RealWorldScenario simulates the actual panic scenario:
// 1. Request starts with valid context
// 2. Context gets cancelled (client disconnect, timeout, etc.)
// 3. Gateway calls DoneRequestCount with potentially nil or cancelled context
func TestContextCancellation_RealWorldScenario(t *testing.T) {
	cache := InitWithRequestTrace(NewForTest())
	tracker := &mockRequestTracker{}
	cache.RegisterRequestTracker(tracker)

	t.Run("context cancelled before routing completes", func(t *testing.T) {
		// Create cancellable context
		ctx, cancel := context.WithCancel(context.Background())
		routingCtx := types.NewRoutingContext(ctx, "test-algorithm", "test-model", "", "test-request", "")

		// Cancel immediately (simulating early cancellation)
		cancel()

		// In gateway.go:183, 241, 250, DoneRequestCount is called even with cancelled context
		assert.NotPanics(t, func() {
			cache.DoneRequestCount(routingCtx, "test-request", "test-model", 0)
		}, "should handle cancelled context gracefully")
	})

	t.Run("nil context passed directly", func(t *testing.T) {
		// In some error paths, routerCtx might be nil
		assert.NotPanics(t, func() {
			cache.DoneRequestCount(nil, "test-request", "test-model", 0)
		}, "should handle nil context gracefully")
	})
}

func TestDoneRequestCountAfterSameNamePodRecreationDoesNotDecrementNewPod(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "request-before-recreate"
	)

	cache := NewForTest()
	oldPod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(oldPod)
	oldMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(oldPod)

	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&oldMetaPod.runningRequests))

	cache.deletePod(oldPod)
	newPod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.2")
	cache.addPod(newPod)
	newMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.NotSame(t, oldMetaPod, newMetaPod)

	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	assert.Equal(t, int32(0), atomic.LoadInt32(&oldMetaPod.runningRequests))
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests))
}

// TestAddPodAfterFlakyDeleteWithSameIPPreservesRunningRequests covers the
// opposite scenario from the recreation test above: the pod key is deleted
// and re-added at the *same* IP, e.g. a transient health-check flap on a pod
// that never actually stopped serving. The re-added pod should resume its
// running-request count instead of restarting at zero, and a request that
// was already in flight before the flap must still correctly decrement it on
// completion rather than the decrement silently landing on the orphaned
// pre-flap object.
func TestAddPodAfterFlakyDeleteWithSameIPPreservesRunningRequests(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "request-across-flap"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	oldPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(oldPod)
	oldMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(oldPod)

	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&oldMetaPod.runningRequests))

	// The pod is briefly dropped from the cache and re-added moments later
	// at the same IP -- the in-flight request above is still running on the
	// real engine the whole time; only the gateway's bookkeeping blipped.
	cache.deletePod(oldPod)
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))

	newMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.NotSame(t, oldMetaPod, newMetaPod)
	assert.Equal(t, int32(1), atomic.LoadInt32(&newMetaPod.runningRequests),
		"re-adding the same pod (same IP) after a flaky delete should preserve its running-request count instead of resetting to zero")

	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests),
		"a request in flight across the flap must decrement the current pod entry, not vanish into the orphaned pre-flap object")
	// The pre-flap object is orphaned (no longer reachable via metaPods) and
	// is never touched again -- the decrement above redirected to newMetaPod
	// instead, so this stays at whatever it was when the flap happened.
	assert.Equal(t, int32(1), atomic.LoadInt32(&oldMetaPod.runningRequests))
}

// TestAddPodStats_SkipsRedisIncrementWhenReplicaInflightAlreadyAdmitted covers the other
// half of the replica-inflight hard cap fix (see admitRunningRequest in
// cache_running_requests.go and enforceReplicaInflight in
// pkg/plugins/gateway/gateway_inflight.go): when admission already atomically incremented
// this gateway's Redis field for a request, addPodStats must not increment it a second
// time, or the pod's live count would be permanently inflated by one extra per admitted
// request. The eventual matching decrement (donePodStats) must still fire exactly once,
// same as for any other request.
func TestAddPodStats_SkipsRedisIncrementWhenReplicaInflightAlreadyAdmitted(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "req-inflight-admitted"
	)

	client := newTestRunningRequestsClient(t)
	cache := NewForTest()
	cache.redisClient = client
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)

	key := runningRequestsKey(namespace, podName)
	// Simulate enforceReplicaInflight's atomic admit-and-increment having already landed
	// this gateway's +1 for this request before AddRequestCount/addPodStats ever runs.
	require.NoError(t, client.HSet(context.Background(), key, runningRequestsGatewayInstanceID, 1).Err())

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(pod)
	routingCtx.ReplicaInflightAdmitted = true

	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)

	// Check the deterministic, implementation-level invariant directly rather than
	// racing the (otherwise async) increment goroutine: when ReplicaInflightAdmitted is
	// true, addPodStats must record success and close runningReqIncrDone synchronously,
	// without ever spawning incrPodRunningRequests's goroutine.
	podStats, ok := cache.podStats.Load(podStatsAttemptKey(routingCtx, modelName, requestID))
	require.True(t, ok)
	select {
	case <-podStats.runningReqIncrDone:
	default:
		t.Fatal("runningReqIncrDone must already be closed synchronously when ReplicaInflightAdmitted is true")
	}
	assert.True(t, podStats.runningReqIncrOK)

	// Belt-and-suspenders end-to-end check: the field must still read exactly what
	// admission already set it to, both immediately and after giving a wrongly-spawned
	// increment goroutine a window to run.
	val, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	assert.Equal(t, "1", val, "addPodStats must not increment the Redis field again when admission already did")
	assert.Never(t, func() bool {
		v, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
		return err == nil && v == "2"
	}, 200*time.Millisecond, 10*time.Millisecond, "no goroutine should ever double-increment this field")

	// The local atomic is separate bookkeeping (unrelated to the Redis-backed cap) and
	// must still track this request normally regardless of ReplicaInflightAdmitted.
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.EqualValues(t, 1, atomic.LoadInt32(&metaPod.runningRequests))

	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	require.Eventually(t, func() bool {
		v, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
		return err == nil && v == "0"
	}, time.Second, 5*time.Millisecond,
		"the matching decrement must still fire exactly once even though the increment was skipped")
}

func TestAdmitPodRunningRequest_TrackerPreservesBaseline(t *testing.T) {
	for _, tt := range []struct {
		name    string
		hook    *admitScriptHook
		counted bool
	}{
		{"admit never ran", &admitScriptHook{process: failAdmitScript}, false},
		{"reply lost after the admit ran", &admitScriptHook{run: true, process: loseAdmitReply}, true},
		{"confirmed admission", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const modelName = "test-model"
			client := newTestRunningRequestsClient(t)
			if tt.hook != nil {
				client.AddHook(*tt.hook)
			}
			store := NewForTest()
			store.redisClient = client
			pod := requestTrackerTestPod(testPodName, testNamespace, modelName, "10.0.0.1")
			store.addPod(pod)
			metaPod, ok := store.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
			require.True(t, ok)
			atomic.StoreInt32(&metaPod.runningRequests, 3)
			key := runningRequestsKey(testNamespace, testPodName)
			require.NoError(t, client.HSet(context.Background(), key, runningRequestsGatewayInstanceID, 3).Err())
			seedLiveGateway(t, client)

			admitted, counted, err := store.AdmitPodRunningRequest(testPodName, testNamespace, 4)
			require.NoError(t, err)
			require.True(t, admitted)
			require.Equal(t, tt.counted, counted)
			val, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
			require.NoError(t, err)
			if counted {
				require.Equal(t, "4", val)
			} else {
				require.Equal(t, "3", val)
			}

			routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", tt.name, "")
			routingCtx.SetTargetPod(pod)
			routingCtx.ReplicaInflightAdmitted = counted
			term := store.AddRequestCount(routingCtx, routingCtx.RequestID, modelName)
			stats, ok := store.podStats.Load(podStatsAttemptKey(routingCtx, modelName, routingCtx.RequestID))
			require.True(t, ok)
			if counted {
				select {
				case <-stats.runningReqIncrDone:
				default:
					t.Fatal("confirmed admission must skip the asynchronous increment")
				}
			}
			select {
			case <-stats.runningReqIncrDone:
			case <-time.After(5 * time.Second):
				t.Fatal("request increment did not complete")
			}
			require.True(t, stats.runningReqIncrOK)
			val, err = client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
			require.NoError(t, err)
			require.Equal(t, "4", val, "the request must be counted exactly once")
			store.DoneRequestCount(routingCtx, routingCtx.RequestID, modelName, term)
			require.Eventually(t, func() bool {
				val, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
				return err == nil && val == "3"
			}, 5*time.Second, 10*time.Millisecond, "request completion must preserve the baseline of 3")
			require.EqualValues(t, 3, atomic.LoadInt32(&metaPod.runningRequests))
		})
	}
}

// gapTestLoadProvider is a CappedLoadProvider that returns a fixed consumption
// so tests can seed pending-load without a GPU profile.
type gapTestLoadProvider struct {
	load float64
}

func (p gapTestLoadProvider) GetUtilization(*types.RoutingContext, *v1.Pod) (float64, error) {
	return 0, nil
}

func (p gapTestLoadProvider) GetConsumption(*types.RoutingContext, *v1.Pod) (float64, error) {
	return p.load, nil
}

func (p gapTestLoadProvider) Cap() float64 { return 1 }

// TestDoneRequestCountDuringDeleteAddGapDecrementsPendingSnapshot covers a
// request that completes *inside* the delete/re-add gap itself -- the pod
// key is deleted but hasn't been re-added yet when DoneRequestCount runs.
// This is the realistic flap timing, not just the happy-path ordering in
// TestAddPodAfterFlakyDeleteWithSameIPPreservesRunningRequests (which only
// exercises completion *after* the re-add): a pod flap is exactly a
// delete/add window, and in-flight requests can finish at any point inside
// it. Without decrementing the pending snapshot in place, the eventual
// re-add would resume from a count that still includes this already-finished
// request, permanently inflating it by one.
//
// Also covers the snapshot path's other mutation, which the local
// running-request assertion alone would not catch: pending-load is
// decremented on the snapshot and resumed onto the re-added pod.
func TestDoneRequestCountDuringDeleteAddGapDecrementsPendingSnapshot(t *testing.T) {
	const (
		modelName   = "test-model"
		namespace   = "default"
		podName     = "decode-0"
		requestID   = "request-during-gap"
		podIP       = "10.0.0.1"
		pendingLoad = 0.25
	)

	cache := NewForTest()
	cache.pendingLoadProvider = gapTestLoadProvider{load: pendingLoad}

	oldPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(oldPod)

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetOutputPredictor(fixedOutputPredictor{out: 1})
	routingCtx.SetTargetPod(oldPod)
	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)

	oldMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.Equal(t, pendingLoad, oldMetaPod.pendingLoadUtilization.Load())

	// The pod is dropped from the cache (flap) but hasn't reappeared yet --
	// no addPod call in between.
	cache.deletePod(oldPod)
	_, ok = cache.metaPods.Load(namespace + "/" + podName)
	assert.False(t, ok, "pod should be absent from the cache mid-gap")

	snap, ok := cache.recentlyDeletedPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.Equal(t, int32(1), atomic.LoadInt32(&snap.runningRequests))
	assert.Equal(t, pendingLoad, snap.pendingLoadUtilization.Load(),
		"delete should snapshot pending-load so a mid-gap completion can decrement it in place")

	// The in-flight request finishes while the pod is still gone.
	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)

	assert.Equal(t, int32(0), atomic.LoadInt32(&snap.runningRequests),
		"a completion mid-gap should decrement the pending snapshot in place")
	assert.Equal(t, 0.0, snap.pendingLoadUtilization.Load(),
		"a completion mid-gap should decrement snapshot pending-load, not leave it for the re-add to resume")

	// The pod reappears at the same IP.
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	newMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests),
		"re-add should resume from the already-decremented count, not the stale count from delete time")
	assert.Equal(t, 0.0, newMetaPod.pendingLoadUtilization.Load(),
		"re-add should resume from the already-decremented pending-load, not the stale value from delete time")
}

// TestAddPodAfterDeleteGracePeriodExpiryDoesNotPreserveRunningRequests
// verifies the preservation in TestAddPodAfterFlakyDeleteWithSameIPPreservesRunningRequests
// is bounded: a pod key that stays gone longer than recentlyDeletedPodGracePeriod
// is presumed genuinely dead, not just slow to answer a health probe, so a
// later re-add must not resurrect a stale count.
func TestAddPodAfterDeleteGracePeriodExpiryDoesNotPreserveRunningRequests(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	atomic.StoreInt32(&metaPod.runningRequests, 5)

	cache.deletePod(pod)

	// Backdate the snapshot past the grace period instead of sleeping.
	key := namespace + "/" + podName
	snap, ok := cache.recentlyDeletedPods.Load(key)
	assert.True(t, ok)
	snap.deletedAt = snap.deletedAt.Add(-recentlyDeletedPodGracePeriod)
	cache.recentlyDeletedPods.Store(key, snap)

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	newMetaPod, ok := cache.metaPods.Load(key)
	assert.True(t, ok)
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests))
}

// TestAddPodSetsReadySinceOnFreshAdd covers readySince (see pod.go), the timestamp
// LeastRequestTopKRouter's ramp-decay adjustment reads via GetPodsReadySince: a genuinely new
// pod (no matching recentlyDeletedPods snapshot) must get a fresh readySince at add time.
func TestAddPodSetsReadySinceOnFreshAdd(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	before := time.Now()
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1"))
	after := time.Now()

	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	readySince := time.Unix(0, metaPod.readySince.Load())
	assert.False(t, readySince.Before(before), "readySince must not predate the add")
	assert.False(t, readySince.After(after), "readySince must not postdate the add")
}

// readySince starts when the pod is first observed routable (utils.FilterReadyPod), not when it
// is added: the cache holds pods from creation, and a pod that sits Pending or NotReady for
// longer than the ramp window would otherwise reach its first routing decision with the ramp
// already decayed to nothing.
func TestAddPodNotYetRoutableHasNoReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	tests := []struct {
		name   string
		mutate func(pod *v1.Pod)
	}{
		{name: "no IP yet", mutate: func(pod *v1.Pod) { pod.Status.PodIP = "" }},
		{name: "Ready condition false", mutate: func(pod *v1.Pod) { pod.Status.Conditions[0].Status = v1.ConditionFalse }},
		{name: "terminating", mutate: func(pod *v1.Pod) {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}},
		{name: "draining", mutate: func(pod *v1.Pod) {
			pod.Annotations = map[string]string{constants.PodDrainingAnnotationKey: "true"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewForTest()
			pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
			tt.mutate(pod)

			cache.addPod(pod)

			metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
			require.True(t, ok)
			assert.Zero(t, metaPod.readySince.Load(), "a pod routing cannot see yet has no ramp clock")
			assert.Zero(t, cache.LatestPodReadySince(), "and must not advance the running max")
		})
	}
}

// The update that makes a pod routable starts its ramp clock. updatePod is a delete + re-add, and
// a same-IP re-add resumes the pod's snapshot, so this is the path that used to carry the
// add-time stamp straight through a long Pending -> Ready wait.
func TestUpdatePodBecomingRoutableStampsReadySinceAtThatTransition(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	tests := []struct {
		name      string
		pendingIP string
	}{
		{name: "IP already assigned while NotReady", pendingIP: "10.0.0.1"},
		{name: "IP assigned together with Ready", pendingIP: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewForTest()
			pending := requestTrackerTestPod(podName, namespace, modelName, tt.pendingIP)
			pending.Status.Conditions[0].Status = v1.ConditionFalse
			cache.addPod(pending)
			pendingMeta, ok := cache.metaPods.Load(namespace + "/" + podName)
			require.True(t, ok)
			require.Zero(t, pendingMeta.readySince.Load(), "Pending pod has no ramp clock")

			ready := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
			before := time.Now()
			cache.updatePod(pending, ready)
			after := time.Now()

			metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
			require.True(t, ok)
			readySince := time.Unix(0, metaPod.readySince.Load())
			assert.False(t, readySince.Before(before) || readySince.After(after),
				"the ramp clock must start at the update that made the pod routable")
			assert.Equal(t, metaPod.readySince.Load(), cache.LatestPodReadySince())
		})
	}
}

// A Ready flap on an unchanged IP must not restart the ramp: the engine behind it never went
// away, so treating it as cold would send a warm pod the same ramp penalty as a new one.
func TestReadyFlapOnSameIPKeepsReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	ready := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(ready)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	origReadySince := metaPod.readySince.Load()
	require.NotZero(t, origReadySince)

	notReady := requestTrackerTestPod(podName, namespace, modelName, podIP)
	notReady.Status.Conditions[0].Status = v1.ConditionFalse
	cache.updatePod(ready, notReady)
	metaPod, ok = cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.Equal(t, origReadySince, metaPod.readySince.Load(), "going NotReady keeps the clock")

	readyAgain := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.updatePod(notReady, readyAgain)
	metaPod, ok = cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.Equal(t, origReadySince, metaPod.readySince.Load(), "coming back Ready does not restart it")
}

// TestAddPodAfterFlakyDeleteWithSameIPPreservesReadySince is the readySince companion to
// TestAddPodAfterFlakyDeleteWithSameIPPreservesRunningRequests: a same-IP re-add within the
// grace period means the pod never actually stopped serving, so its ramp must not restart --
// otherwise a transient health-check flap would make an already-warm pod look newly cold to
// LeastRequestTopKRouter, piling new traffic onto it exactly as if it had just been created.
func TestAddPodAfterFlakyDeleteWithSameIPPreservesReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	oldMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	origReadySince := oldMetaPod.readySince.Load()
	require.NotZero(t, origReadySince)

	cache.deletePod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))

	newMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.NotSame(t, oldMetaPod, newMetaPod)
	assert.Equal(t, origReadySince, newMetaPod.readySince.Load(),
		"a same-IP re-add within the grace period must resume the original readySince, not restart the ramp")
}

// TestAddPodAfterSameNamePodRecreationResetsReadySince is the readySince companion to
// TestDoneRequestCountAfterSameNamePodRecreationDoesNotDecrementNewPod: a re-add at a
// different IP is a genuinely different backend process, which must start its ramp fresh
// rather than inherit a stale, unrelated readySince.
func TestAddPodAfterSameNamePodRecreationResetsReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1"))
	oldMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)

	cache.deletePod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1"))
	before := time.Now()
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.2"))
	after := time.Now()

	newMetaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.NotSame(t, oldMetaPod, newMetaPod)
	newReadySince := time.Unix(0, newMetaPod.readySince.Load())
	assert.False(t, newReadySince.Before(before) || newReadySince.After(after),
		"a different-IP re-add is a different backend and must get a fresh readySince")
}

// TestAddPodAfterDeleteGracePeriodExpiryResetsReadySince is the readySince companion to
// TestAddPodAfterDeleteGracePeriodExpiryDoesNotPreserveRunningRequests: a pod key gone longer
// than recentlyDeletedPodGracePeriod is presumed genuinely dead, so a later re-add must not
// resurrect a stale ramp state either.
func TestAddPodAfterDeleteGracePeriodExpiryResetsReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	cache.deletePod(pod)

	key := namespace + "/" + podName
	snap, ok := cache.recentlyDeletedPods.Load(key)
	require.True(t, ok)
	snap.deletedAt = snap.deletedAt.Add(-recentlyDeletedPodGracePeriod)
	cache.recentlyDeletedPods.Store(key, snap)

	before := time.Now()
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	after := time.Now()

	newMetaPod, ok := cache.metaPods.Load(key)
	require.True(t, ok)
	newReadySince := time.Unix(0, newMetaPod.readySince.Load())
	assert.False(t, newReadySince.Before(before) || newReadySince.After(after),
		"a re-add past the grace period must not resurrect the expired snapshot's readySince")
}

// TestGetPodsReadySince covers the PodReadySinceProvider implementation directly: correct
// values for known pods, correct keying by utils.GeneratePodKey (not bare pod name -- getting
// this wrong would silently break LeastRequestTopKRouter's lookups), and omission of pods
// the cache doesn't know about.
func TestGetPodsReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
	)

	cache := NewForTest()
	podA := requestTrackerTestPod("podA", namespace, modelName, "10.0.0.1")
	cache.addPod(podA)
	metaPodA, ok := cache.metaPods.Load(namespace + "/podA")
	require.True(t, ok)
	wantReadySince := metaPodA.readySince.Load()
	require.NotZero(t, wantReadySince)

	unknownPod := requestTrackerTestPod("podUnknown", namespace, modelName, "10.0.0.9")

	result, err := cache.GetPodsReadySince([]*v1.Pod{podA, unknownPod})

	require.NoError(t, err)
	assert.Equal(t, map[string]int64{namespace + "/podA": wantReadySince}, result,
		"result must be keyed by utils.GeneratePodKey and omit pods the cache does not know")
}

// TestLatestPodReadySince covers the O(1) running-max LeastRequestTopKRouter's ramp adjustment
// relies on to skip per-pod work once nothing anywhere is ramping (see storeIfGreater in
// informers.go): starts at 0, tracks the max across adds of different pods, and -- critically --
// a same-IP flaky re-add resuming an OLDER readySince must never pull the running max backward.
func TestLatestPodReadySince(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
	)

	cache := NewForTest()
	assert.Zero(t, cache.LatestPodReadySince(), "no pods added yet")

	cache.addPod(requestTrackerTestPod("podA", namespace, modelName, "10.0.0.1"))
	metaPodA, ok := cache.metaPods.Load(namespace + "/podA")
	require.True(t, ok)
	readySinceA := metaPodA.readySince.Load()
	assert.Equal(t, readySinceA, cache.LatestPodReadySince())

	// podB is added strictly after podA, so it becomes the new max. readySince is a
	// wall-clock reading (see informers.go), and a coarse clock can hand two adds in the
	// same tick the same nanosecond, so wait for the clock to move on rather than assuming
	// that it did.
	require.Eventually(t, func() bool {
		return time.Now().UnixNano() > readySinceA
	}, 2*time.Second, time.Millisecond, "the wall clock must advance for podB to outrank podA")
	cache.addPod(requestTrackerTestPod("podB", namespace, modelName, "10.0.0.2"))
	metaPodB, ok := cache.metaPods.Load(namespace + "/podB")
	require.True(t, ok)
	readySinceB := metaPodB.readySince.Load()
	require.Greater(t, readySinceB, readySinceA, "podB's fresh readySince must outrank podA's")
	assert.Equal(t, readySinceB, cache.LatestPodReadySince())

	// A same-IP flaky re-add of podA resumes its original (older) readySince -- the running max
	// must stay at podB's newer value, not regress to podA's resumed one.
	cache.deletePod(requestTrackerTestPod("podA", namespace, modelName, "10.0.0.1"))
	cache.addPod(requestTrackerTestPod("podA", namespace, modelName, "10.0.0.1"))
	assert.Equal(t, readySinceB, cache.LatestPodReadySince(),
		"resuming an older readySince on re-add must not pull the running max backward")
}

func TestDoneRequestWithNilContextCleansPreviouslyAddedPodStats(t *testing.T) {
	for _, tt := range []struct {
		name string
		done func(cache *Store, requestID, modelName string, traceTerm int64)
	}{
		{
			name: "DoneRequestCount",
			done: func(cache *Store, requestID, modelName string, traceTerm int64) {
				cache.DoneRequestCount(nil, requestID, modelName, traceTerm)
			},
		},
		{
			name: "DoneRequestTrace",
			done: func(cache *Store, requestID, modelName string, traceTerm int64) {
				cache.DoneRequestTrace(nil, requestID, modelName, 10, 20, traceTerm)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const (
				modelName = "test-model"
				namespace = "default"
				podName   = "decode-0"
				requestID = "request-with-nil-done-context"
			)

			cache := NewForTest()
			pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
			cache.addPod(pod)
			metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
			assert.True(t, ok)

			routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
			routingCtx.SetTargetPod(pod)

			traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
			assert.Equal(t, int32(1), atomic.LoadInt32(&metaPod.runningRequests))
			// Primary attempt key plus nil-ctx requestID alias.
			assert.Equal(t, 2, cache.podStats.Len())

			tt.done(cache, requestID, modelName, traceTerm)

			assert.Equal(t, int32(0), atomic.LoadInt32(&metaPod.runningRequests))
			assert.Equal(t, 0, cache.podStats.Len())
		})
	}
}

func TestDoubleCleanupOnlyDecrementsPodStatsOnce(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "request-with-double-cleanup"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(pod)

	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPod.runningRequests))
	// Primary attempt key plus nil-ctx requestID alias.
	assert.Equal(t, 2, cache.podStats.Len())

	cache.DoneRequestTrace(routingCtx, requestID, modelName, 10, 20, traceTerm)
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPod.runningRequests))
	assert.Equal(t, 0, cache.podStats.Len())

	assert.NotPanics(t, func() {
		cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
	})
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPod.runningRequests))
	assert.Equal(t, 0, cache.podStats.Len())
}

// TestConcurrentRequestsAndPodFlapDoNotDriftRunningRequests is a regression test for
// a production incident where a pod's gateway-local running-request counter drifted
// permanently negative after enough requests completed while the pod was being
// repeatedly deleted/re-added by the informer's updatePod handler, which runs on
// every in-place pod update, not just genuine flaps.
//
// addPodStats/donePodStats (this file's cache.AddRequestCount/DoneRequestCount) and
// deletePodLocked/addPodLocked (informers.go) each read-then-act on the same pod key
// across two separate maps (metaPods and recentlyDeletedPods) without previously
// sharing a lock, so a delete+re-add could land in the gap and misdirect or lose a
// completing request's decrement. This race is invisible to `go test -race`: every
// individual memory access is already atomic (atomic.AddInt32 / sync.Map), so nothing
// trips the low-level race detector -- only asserting the final, business-logic-level
// count catches it. Run with -race anyway to make sure the fix's new locking itself
// introduces no genuine memory race.
//
// Every AddRequestCount below is paired with exactly one DoneRequestCount, so a
// correct implementation must always settle back to exactly zero -- concurrently with
// a goroutine continuously flapping the same pod key -- regardless of how many
// requester goroutines and delete/re-add cycles interleave.
//
// The final counter value alone cannot catch every regression here: donePodStats
// decrements through decrementClamped, which floors at 0, so a bug that issues one
// extra decrement per lost pairing would settle at the same visible 0 as a correctly
// balanced run -- silently masked by the very floor meant to keep the incident's
// symptom (a negative count) from reaching production. clampedRunningRequestDecrements
// is the unmasked signal: it counts every time the floor actually had to fire, which
// should be exactly zero here since no decrement is ever unpaired.
func TestConcurrentRequestsAndPodFlapDoNotDriftRunningRequests(t *testing.T) {
	const (
		modelName         = "test-model"
		namespace         = "default"
		podName           = "decode-0"
		podIP             = "10.0.0.1"
		numRequesters     = 20
		itersPerRequester = 200
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)

	clampedBefore := atomic.LoadInt64(&clampedRunningRequestDecrements)

	stopFlapping := make(chan struct{})
	var flapWG sync.WaitGroup
	flapWG.Add(1)
	go func() {
		defer flapWG.Done()
		for {
			select {
			case <-stopFlapping:
				return
			default:
				cache.deletePod(requestTrackerTestPod(podName, namespace, modelName, podIP))
				cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
			}
		}
	}()

	var reqWG sync.WaitGroup
	for r := 0; r < numRequesters; r++ {
		reqWG.Add(1)
		go func(r int) {
			defer reqWG.Done()
			for i := 0; i < itersPerRequester; i++ {
				requestID := fmt.Sprintf("req-%d-%d", r, i)
				routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
				routingCtx.SetTargetPod(pod)
				traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
				cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
			}
		}(r)
	}
	reqWG.Wait()
	close(stopFlapping)
	flapWG.Wait()

	// Whatever object (live pod, or a snapshot pending re-add) currently represents
	// the pod key holds the ground truth.
	key := namespace + "/" + podName
	var finalCount int32
	if metaPod, ok := cache.metaPods.Load(key); ok {
		finalCount = atomic.LoadInt32(&metaPod.runningRequests)
	} else if snap, ok := cache.recentlyDeletedPods.Load(key); ok {
		finalCount = atomic.LoadInt32(&snap.runningRequests)
	} else {
		t.Fatal("pod key missing from both metaPods and recentlyDeletedPods after the flap loop stopped")
	}

	assert.GreaterOrEqual(t, finalCount, int32(0), "running-request count must never go negative")
	assert.Equal(t, int32(0), finalCount,
		"every AddRequestCount was matched by a DoneRequestCount, so the running-request "+
			"count must settle back to exactly zero even under concurrent pod flapping -- a "+
			"nonzero result means a completion's decrement was lost or misdirected by a race "+
			"against the concurrent delete/re-add cycle")

	clampedAfter := atomic.LoadInt64(&clampedRunningRequestDecrements)
	assert.Equal(t, clampedBefore, clampedAfter,
		"decrementClamped must never hit its floor when every AddRequestCount is matched "+
			"by exactly one DoneRequestCount -- a nonzero delta means an extra decrement "+
			"occurred and was silently floored to 0 instead of surfacing as the negative "+
			"count that finalCount alone can no longer catch once clamping is in place; "+
			"this is exactly the production incident this test guards against")
}

// BenchmarkAddDoneRequestCountWithPodFlap is the same shape as
// TestConcurrentRequestsAndPodFlapDoNotDriftRunningRequests -- concurrent
// AddRequestCount/DoneRequestCount pairs racing a continuous pod delete/re-add
// flap -- but driven by the standard go test -bench harness instead of a fixed
// iteration count, so it can be run at whatever load -benchtime/-cpu ask for
// to hunt for the race under more (or less) contention than a fixed-size test
// loop provides.
//
// It doubles as a correctness check, not just a timing measurement: ns/op
// here is secondary (the flap goroutine competes for CPU with the timed loop,
// so throughput numbers are noisy) and the real signal is whether the
// benchmark fails at all. After all b.N pairs finish, it asserts the
// running-request count has settled back to exactly zero and that
// decrementClamped never had to floor a stray decrement -- see
// TestConcurrentRequestsAndPodFlapDoNotDriftRunningRequests's doc comment for
// why both checks are needed (the clamp added by this fix would otherwise
// mask a regression that reintroduces an extra decrement behind a
// business-logic-level 0 that looks identical to a correctly balanced run).
//
// Run with -race to check the locking itself introduces no data race, and
// scale -benchtime / -cpu to vary how much pressure the flap puts on the
// counter:
//
//	go test ./pkg/cache/ -run '^$' -bench BenchmarkAddDoneRequestCountWithPodFlap -benchtime=200000x -race
func BenchmarkAddDoneRequestCountWithPodFlap(b *testing.B) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "pod-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)

	clampedBefore := atomic.LoadInt64(&clampedRunningRequestDecrements)

	stopFlapping := make(chan struct{})
	var flapWG sync.WaitGroup
	flapWG.Add(1)
	go func() {
		defer flapWG.Done()
		for {
			select {
			case <-stopFlapping:
				return
			default:
				cache.deletePod(requestTrackerTestPod(podName, namespace, modelName, podIP))
				cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
			}
		}
	}()

	var counter int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := atomic.AddInt64(&counter, 1)
			requestID := fmt.Sprintf("bench-req-%d", id)
			routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
			routingCtx.SetTargetPod(pod)
			traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
			cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
		}
	})
	b.StopTimer()

	close(stopFlapping)
	flapWG.Wait()

	// Whatever object (live pod, or a snapshot pending re-add) currently
	// represents the pod key holds the ground truth.
	key := namespace + "/" + podName
	var finalCount int32
	if metaPod, ok := cache.metaPods.Load(key); ok {
		finalCount = atomic.LoadInt32(&metaPod.runningRequests)
	} else if snap, ok := cache.recentlyDeletedPods.Load(key); ok {
		finalCount = atomic.LoadInt32(&snap.runningRequests)
	} else {
		b.Fatal("pod key missing from both metaPods and recentlyDeletedPods after the flap loop stopped")
	}

	if finalCount != 0 {
		b.Fatalf("running-request count drifted to %d after %d paired Add/Done calls under concurrent "+
			"pod flapping (want 0) -- a completion's decrement was lost or misdirected by a race against "+
			"the concurrent delete/re-add cycle", finalCount, b.N)
	}

	if clampedAfter := atomic.LoadInt64(&clampedRunningRequestDecrements); clampedAfter != clampedBefore {
		b.Fatalf("decrementClamped floored %d stray decrement(s) during the benchmark -- an extra "+
			"decrement occurred and was silently clamped to 0 instead of surfacing as a negative count",
			clampedAfter-clampedBefore)
	}
}

// TestRetriedRequestReusingIDDoesNotLeakPodStats covers a retried request that
// reuses the original requestID while the first attempt is still in flight
// (e.g. the client retries after its own timeout, or the upstream engine
// rejects the retry as "already running"). Before podStatsAttemptKey, the
// second addPodStats call would silently overwrite the first attempt's
// c.podStats entry, permanently leaking its pod-stats increment once the
// first attempt eventually completed and found nothing to clean up.
func TestRetriedRequestReusingIDDoesNotLeakPodStats(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		requestID = "request-retried-same-id"
	)

	cache := NewForTest()
	podA := requestTrackerTestPod("decode-a", namespace, modelName, "10.0.0.1")
	podB := requestTrackerTestPod("decode-b", namespace, modelName, "10.0.0.2")
	cache.addPod(podA)
	cache.addPod(podB)
	metaPodA, ok := cache.metaPods.Load(namespace + "/decode-a")
	assert.True(t, ok)
	metaPodB, ok := cache.metaPods.Load(namespace + "/decode-b")
	assert.True(t, ok)

	// Attempt A routes to podA.
	ctxA := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	ctxA.SetTargetPod(podA)
	traceTermA := cache.AddRequestCount(ctxA, requestID, modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPodA.runningRequests))

	// Attempt B is a retry reusing the same requestID, routed to podB while A
	// is still in flight.
	ctxB := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	ctxB.SetTargetPod(podB)
	traceTermB := cache.AddRequestCount(ctxB, requestID, modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPodB.runningRequests))
	// Two attempt keys plus the nil-ctx alias held by A (LoadOrStore first-wins).
	assert.Equal(t, 3, cache.podStats.Len(), "both attempts should have their own tracked entry")

	// B finishes first (out of order) -- must decrement podB, not podA.
	cache.DoneRequestTrace(ctxB, requestID, modelName, 10, 20, traceTermB)
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPodB.runningRequests))
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPodA.runningRequests), "A's entry must survive B's cleanup")
	assert.Equal(t, 2, cache.podStats.Len())

	// A finishes -- must still find and decrement its own entry, not leak it.
	cache.DoneRequestTrace(ctxA, requestID, modelName, 10, 20, traceTermA)
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPodA.runningRequests))
	assert.Equal(t, 0, cache.podStats.Len())
}

// TestAddRequestCountDuringDeleteAddGapIncrementsPendingSnapshot is the
// counterpart of TestDoneRequestCountDuringDeleteAddGapDecrementsPendingSnapshot:
// a request that *starts* inside the delete/re-add window must increment the
// pending snapshot (and store podStats) instead of returning as "can't find
// routing pod". Otherwise the request is invisible to least-request scoring
// for its whole lifetime, and the matching Done is a no-op.
func TestAddRequestCountDuringDeleteAddGapIncrementsPendingSnapshot(t *testing.T) {
	const (
		modelName   = "test-model"
		namespace   = "default"
		podName     = "decode-0"
		requestID   = "request-add-during-gap"
		podIP       = "10.0.0.1"
		pendingLoad = 0.25
	)

	cache := NewForTest()
	cache.pendingLoadProvider = gapTestLoadProvider{load: pendingLoad}

	oldPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(oldPod)
	key := namespace + "/" + podName

	cache.deletePod(oldPod)
	_, ok := cache.metaPods.Load(key)
	assert.False(t, ok, "pod should be absent from the cache mid-gap")

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetOutputPredictor(fixedOutputPredictor{out: 1})
	routingCtx.SetTargetPod(oldPod)
	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)

	snap, ok := cache.recentlyDeletedPods.Load(key)
	assert.True(t, ok)
	assert.Equal(t, int32(1), atomic.LoadInt32(&snap.runningRequests),
		"a request that starts mid-gap should increment the pending snapshot in place")
	assert.Equal(t, pendingLoad, snap.pendingLoadUtilization.Load(),
		"a request that starts mid-gap should apply pending-load to the snapshot")

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	newMetaPod, ok := cache.metaPods.Load(key)
	assert.True(t, ok)
	assert.Equal(t, int32(1), atomic.LoadInt32(&newMetaPod.runningRequests),
		"re-add should resume the mid-gap increment instead of dropping the request")
	assert.Equal(t, pendingLoad, newMetaPod.pendingLoadUtilization.Load(),
		"re-add should resume the mid-gap pending-load")

	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests))
	assert.Equal(t, 0.0, newMetaPod.pendingLoadUtilization.Load())
	assert.Equal(t, 0, cache.podStats.Len())
}

// TestDoneRequestCountAfterGracePeriodExpiryDoesNotDecrementNewGeneration
// extends TestAddPodAfterDeleteGracePeriodExpiryDoesNotPreserveRunningRequests:
// after the grace period a same-IP re-add is a new statsGeneration, so a
// stale Done of a pre-delete request must not decrement the new object --
// including when the new generation already has its own in-flight requests.
func TestDoneRequestCountAfterGracePeriodExpiryDoesNotDecrementNewGeneration(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	key := namespace + "/" + podName
	oldMetaPod, ok := cache.metaPods.Load(key)
	assert.True(t, ok)

	oldCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", "request-before-expiry", "")
	oldCtx.SetTargetPod(pod)
	oldTerm := cache.AddRequestCount(oldCtx, "request-before-expiry", modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&oldMetaPod.runningRequests))

	cache.deletePod(pod)
	snap, ok := cache.recentlyDeletedPods.Load(key)
	assert.True(t, ok)
	snap.deletedAt = snap.deletedAt.Add(-recentlyDeletedPodGracePeriod)
	cache.recentlyDeletedPods.Store(key, snap)

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	newMetaPod, ok := cache.metaPods.Load(key)
	assert.True(t, ok)
	assert.NotSame(t, oldMetaPod, newMetaPod)
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests))
	assert.NotEqual(t, oldMetaPod.statsGeneration, newMetaPod.statsGeneration)

	newCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", "request-after-expiry", "")
	newCtx.SetTargetPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	newTerm := cache.AddRequestCount(newCtx, "request-after-expiry", modelName)
	assert.Equal(t, int32(1), atomic.LoadInt32(&newMetaPod.runningRequests))

	clampedBefore := atomic.LoadInt64(&clampedRunningRequestDecrements)
	cache.DoneRequestCount(oldCtx, "request-before-expiry", modelName, oldTerm)
	assert.Equal(t, int32(1), atomic.LoadInt32(&newMetaPod.runningRequests),
		"a stale completion after grace expiry must not decrement the new generation")
	assert.Equal(t, clampedBefore, atomic.LoadInt64(&clampedRunningRequestDecrements),
		"the stale completion must land on the orphaned object, not clamp the new generation")

	cache.DoneRequestCount(newCtx, "request-after-expiry", modelName, newTerm)
	assert.Equal(t, int32(0), atomic.LoadInt32(&newMetaPod.runningRequests))
}

// TestConcurrentDoneOfRetriedRequestDoesNotLeakPodStats covers the race
// TestRetriedRequestReusingIDDoesNotLeakPodStats cannot: both attempts of a
// reused requestID completing at the same time. The old LoadAndDelete +
// put-back of the shared requestID key could drop the original's record in
// that hole and leak its increment.
func TestConcurrentDoneOfRetriedRequestDoesNotLeakPodStats(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		iters     = 500
	)

	cache := NewForTest()
	podA := requestTrackerTestPod("decode-a", namespace, modelName, "10.0.0.1")
	podB := requestTrackerTestPod("decode-b", namespace, modelName, "10.0.0.2")
	cache.addPod(podA)
	cache.addPod(podB)
	metaPodA, ok := cache.metaPods.Load(namespace + "/decode-a")
	assert.True(t, ok)
	metaPodB, ok := cache.metaPods.Load(namespace + "/decode-b")
	assert.True(t, ok)

	clampedBefore := atomic.LoadInt64(&clampedRunningRequestDecrements)

	for i := 0; i < iters; i++ {
		requestID := fmt.Sprintf("request-retried-concurrent-%d", i)
		ctxA := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
		ctxA.SetTargetPod(podA)
		ctxB := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
		ctxB.SetTargetPod(podB)
		termA := cache.AddRequestCount(ctxA, requestID, modelName)
		termB := cache.AddRequestCount(ctxB, requestID, modelName)

		var wg sync.WaitGroup
		wg.Add(2)
		go func(ctx *types.RoutingContext, requestID string, term int64) {
			defer wg.Done()
			cache.DoneRequestCount(ctx, requestID, modelName, term)
		}(ctxA, requestID, termA)
		go func(ctx *types.RoutingContext, requestID string, term int64) {
			defer wg.Done()
			cache.DoneRequestCount(ctx, requestID, modelName, term)
		}(ctxB, requestID, termB)
		wg.Wait()
	}

	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPodA.runningRequests),
		"every attempt on podA must have been decremented")
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPodB.runningRequests),
		"every attempt on podB must have been decremented")
	assert.Equal(t, 0, cache.podStats.Len())
	assert.Equal(t, clampedBefore, atomic.LoadInt64(&clampedRunningRequestDecrements),
		"no extra decrement should have been clamped away")
}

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
	routingCtx.SetOutputPredictor(fixedOutputPredictor{out: 1})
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
	routingCtx.SetOutputPredictor(fixedOutputPredictor{out: 1})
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

// Output tokens reported at completion feed the pod's completed-output-token counter, the
// basis of the load-balance capacity signal. Completions without usage add nothing, and a bogus
// negative count must not run the monotonic counter backwards.
func TestDonePodStatsAccumulatesOutputTokens(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)

	finish := func(requestID string, done func(ctx *types.RoutingContext, traceTerm int64)) {
		ctx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
		ctx.SetTargetPod(pod)
		traceTerm := cache.AddRequestCount(ctx, requestID, modelName)
		done(ctx, traceTerm)
	}

	finish("with-usage", func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestTrace(ctx, "with-usage", modelName, 10, 20, term)
	})
	assert.Equal(t, int64(20), atomic.LoadInt64(&metaPod.completedOutputTokens))

	finish("without-usage", func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestCount(ctx, "without-usage", modelName, term)
	})
	assert.Equal(t, int64(20), atomic.LoadInt64(&metaPod.completedOutputTokens))
	assert.Equal(t, int64(2), atomic.LoadInt64(&metaPod.completedRequests))

	finish("bogus-usage", func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestTrace(ctx, "bogus-usage", modelName, 10, -5, term)
	})
	assert.Equal(t, int64(20), atomic.LoadInt64(&metaPod.completedOutputTokens))
}

// The busy time behind the per-request decode rate covers the same requests as the tokens:
// a request whose usage is unknown adds neither, or it would bias the rate down.
func TestDonePodStatsAccumulatesBusyTimeOnlyWithKnownTokens(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)

	run := func(requestID string, hold time.Duration, done func(ctx *types.RoutingContext, traceTerm int64)) {
		ctx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
		ctx.SetTargetPod(pod)
		traceTerm := cache.AddRequestCount(ctx, requestID, modelName)
		time.Sleep(hold)
		done(ctx, traceTerm)
	}

	run("with-usage", 30*time.Millisecond, func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestTrace(ctx, "with-usage", modelName, 10, 20, term)
	})
	busy := atomic.LoadInt64(&metaPod.completedOutputBusyNanos)
	assert.GreaterOrEqual(t, busy, int64(30*time.Millisecond), "the request's time on the pod is added")
	assert.Less(t, busy, int64(5*time.Second))
	assert.Equal(t, int64(1), atomic.LoadInt64(&metaPod.completedOutputRequests), "and it counts as one sample")

	run("without-usage", 30*time.Millisecond, func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestCount(ctx, "without-usage", modelName, term)
	})
	run("bogus-usage", 30*time.Millisecond, func(ctx *types.RoutingContext, term int64) {
		cache.DoneRequestTrace(ctx, "bogus-usage", modelName, 10, -5, term)
	})
	assert.Equal(t, busy, atomic.LoadInt64(&metaPod.completedOutputBusyNanos), "no tokens counted, no time counted")
	assert.Equal(t, int64(1), atomic.LoadInt64(&metaPod.completedOutputRequests), "and no sample counted")
}

// A pod that serves several models on different ports has one set of completion counters: a
// request routed to a port is credited to the pod like any other.
func TestDonePodStatsCreditsOutputCountersOnMultiPortPods(t *testing.T) {
	cache := NewForTest()
	pod := warmModelClaimPod("multi-0", "default", map[string]int{"model-a": 9001, "model-b": 9002})
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load("default/multi-0")
	require.True(t, ok)

	for i, target := range []struct {
		model string
		port  int
	}{{"model-a", 9001}, {"model-b", 9002}} {
		requestID := fmt.Sprintf("req-%d", i)
		ctx := types.NewRoutingContext(context.Background(), "least-request", target.model, "", requestID, "")
		ctx.SetTargetPod(pod)
		ctx.SetTargetPort(target.port)
		term := cache.AddRequestCount(ctx, requestID, target.model)
		time.Sleep(5 * time.Millisecond)
		cache.DoneRequestTrace(ctx, requestID, target.model, 10, 20, term)
	}

	counters := cache.readOutputRateCounters(metaPod)
	require.Equal(t, 40.0, counters.tokens)
	require.Equal(t, 2.0, counters.requests)
	require.Equal(t, 2.0, counters.finished)
	require.GreaterOrEqual(t, counters.busySeconds, 0.010)
}

// A request that finishes while its pod is briefly out of the cache (a same-IP flap) is credited
// to the pending snapshot. The tokens, the time on the pod and the sample must all land there,
// or the pod would resume with tokens that have no time behind them and read as faster than it is.
func TestDonePodStatsDuringFlapGapCreditsOutputCounters(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "request-during-gap"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)

	ctx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	ctx.SetTargetPod(pod)
	traceTerm := cache.AddRequestCount(ctx, requestID, modelName)
	time.Sleep(30 * time.Millisecond)

	cache.deletePod(pod)
	snap, ok := cache.recentlyDeletedPods.Load(namespace + "/" + podName)
	require.True(t, ok)

	cache.DoneRequestTrace(ctx, requestID, modelName, 10, 20, traceTerm)
	assert.Equal(t, int64(20), atomic.LoadInt64(&snap.completedOutputTokens))
	assert.GreaterOrEqual(t, atomic.LoadInt64(&snap.completedOutputBusyNanos), int64(30*time.Millisecond))
	assert.Equal(t, int64(1), atomic.LoadInt64(&snap.completedOutputRequests))

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	resumed, ok := cache.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.Equal(t, int64(20), atomic.LoadInt64(&resumed.completedOutputTokens))
	assert.GreaterOrEqual(t, atomic.LoadInt64(&resumed.completedOutputBusyNanos), int64(30*time.Millisecond))
	assert.Equal(t, int64(1), atomic.LoadInt64(&resumed.completedOutputRequests))
}

// A brief delete/re-add of the same pod (same IP, within the grace period) must carry the
// completed-output-token counter over, exactly like completedRequests; a bare re-add after the
// pod was never deleted must not reset it either.
func TestPodFlapPreservesCompletedOutputTokens(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	atomic.StoreInt64(&metaPod.completedRequests, 3)
	atomic.StoreInt64(&metaPod.completedOutputTokens, 450)
	atomic.StoreInt64(&metaPod.completedOutputBusyNanos, int64(9*time.Second))
	atomic.StoreInt64(&metaPod.completedOutputRequests, 12)

	cache.deletePod(pod)
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1"))

	resumed, ok := cache.metaPods.Load(namespace + "/" + podName)
	assert.True(t, ok)
	assert.Equal(t, int64(3), atomic.LoadInt64(&resumed.completedRequests))
	assert.Equal(t, int64(450), atomic.LoadInt64(&resumed.completedOutputTokens))
	assert.Equal(t, int64(9*time.Second), atomic.LoadInt64(&resumed.completedOutputBusyNanos))
	assert.Equal(t, int64(12), atomic.LoadInt64(&resumed.completedOutputRequests))
}

// blockingTestLoadProvider holds GetConsumption until release is closed, so a test can
// keep the CanAddStats winner inside addPodStats before it publishes the pending load.
type blockingTestLoadProvider struct {
	load    float64
	entered chan struct{}
	release chan struct{}
}

func (p *blockingTestLoadProvider) GetUtilization(*types.RoutingContext, *v1.Pod) (float64, error) {
	return 0, nil
}

func (p *blockingTestLoadProvider) GetConsumption(*types.RoutingContext, *v1.Pod) (float64, error) {
	p.entered <- struct{}{}
	<-p.release
	return p.load, nil
}

func (p *blockingTestLoadProvider) Cap() float64 { return 1 }

// enteredTestTracker reports each AddRequestCount call. Registered trackers run at the
// start of Store.AddRequestCount, so a test knows a caller has entered it.
type enteredTestTracker struct {
	entered chan struct{}
}

func (t *enteredTestTracker) AddRequestCount(*types.RoutingContext, string, string) int64 {
	t.entered <- struct{}{}
	return 0
}

func (t *enteredTestTracker) DoneRequestCount(*types.RoutingContext, string, string, int64) {}

func (t *enteredTestTracker) DoneRequestTrace(*types.RoutingContext, string, string, int64, int64, int64) {
}

// TestAddRequestCountLoserWaitsForWinner covers the queue router calling
// AddRequestCount for the same request from both its serve goroutine and the
// requester. CanAddStats lets only one of them run addPodStats, but the other
// must not return before that update has finished: the requester reads
// RealtimeNormalizedPendings right after Route() returns, and serve routes the
// next queued request against it. Returning early let the SLO queue spec read a
// stale pending load and overfill the pod.
func TestAddRequestCountLoserWaitsForWinner(t *testing.T) {
	const (
		modelName   = "test-model"
		namespace   = "default"
		podName     = "decode-0"
		requestID   = "request-concurrent-add"
		podIP       = "10.0.0.1"
		pendingLoad = 0.25
	)

	cache := NewForTest()
	provider := &blockingTestLoadProvider{
		load:    pendingLoad,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	cache.pendingLoadProvider = provider
	tracker := &enteredTestTracker{entered: make(chan struct{}, 2)}
	cache.RegisterRequestTracker(tracker)

	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)

	routingCtx := types.NewRoutingContext(context.Background(), "slo", modelName, "", requestID, "")
	routingCtx.SetOutputPredictor(fixedOutputPredictor{out: 1})
	routingCtx.SetTargetPod(pod)

	waitFor := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}

	// The winner takes the CAS and blocks inside addPodStats, before the pending
	// load is published.
	winnerDone := make(chan struct{})
	go func() {
		defer close(winnerDone)
		cache.AddRequestCount(routingCtx, requestID, modelName)
	}()
	waitFor(tracker.entered, "winning AddRequestCount never started")
	waitFor(provider.entered, "winning AddRequestCount never reached GetConsumption")

	// The loser has entered AddRequestCount before the winner is released, so a late
	// schedule cannot make it return only after the release.
	loserDone := make(chan struct{})
	go func() {
		defer close(loserDone)
		cache.AddRequestCount(routingCtx, requestID, modelName)
	}()
	waitFor(tracker.entered, "losing AddRequestCount never started")
	select {
	case <-loserDone:
		t.Fatal("losing AddRequestCount returned before the winner finished updating pod stats")
	case <-time.After(100 * time.Millisecond):
	}

	close(provider.release)
	waitFor(loserDone, "losing AddRequestCount did not return after the winner finished")

	// Once the losing call has returned, the pending load must already include
	// this request.
	pending, err := cache.GetMetricValueByPod(podName, namespace, metrics.RealtimeNormalizedPendings)
	require.NoError(t, err)
	assert.Equal(t, pendingLoad, pending.GetSimpleValue())

	waitFor(winnerDone, "winning AddRequestCount did not return")
}

type countingRequestTracker struct {
	addCalls   atomic.Int64
	doneCalls  atomic.Int64
	traceCalls atomic.Int64
}

func (c *countingRequestTracker) AddRequestCount(*types.RoutingContext, string, string) int64 {
	c.addCalls.Add(1)
	return 0
}

func (c *countingRequestTracker) DoneRequestCount(*types.RoutingContext, string, string, int64) {
	c.doneCalls.Add(1)
}

func (c *countingRequestTracker) DoneRequestTrace(*types.RoutingContext, string, string, int64, int64, int64) {
	c.traceCalls.Add(1)
}

type recordingOutputPredictor struct {
	mu     sync.Mutex
	traces [][2]int
}

func (p *recordingOutputPredictor) Predict(int) int { return 1 }

func (p *recordingOutputPredictor) AddTrace(inputTokens, outputTokens int, _ int32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.traces = append(p.traces, [2]int{inputTokens, outputTokens})
}

func TestStore_RequestTrackers_RegisterAndConcurrency(t *testing.T) {
	store := &Store{}

	t1 := &countingRequestTracker{}
	t2 := &countingRequestTracker{}

	// Nil registrations are safe no-ops.
	store.RegisterRequestTracker(nil)

	store.RegisterRequestTracker(t1)
	store.RegisterRequestTracker(t2)

	store.AddRequestCount(nil, "r1", "m1")
	store.DoneRequestCount(nil, "r1", "m1", 0)
	store.DoneRequestTrace(nil, "r2", "m1", 10, 20, 0)
	require.Equal(t, int64(1), t1.addCalls.Load())
	require.Equal(t, int64(1), t1.doneCalls.Load())
	require.Equal(t, int64(1), t1.traceCalls.Load())
	require.Equal(t, int64(1), t2.addCalls.Load())
	require.Equal(t, int64(1), t2.doneCalls.Load())
	require.Equal(t, int64(1), t2.traceCalls.Load())

	// Concurrent RegisterRequestTracker alongside hot-path Add/Done/Trace calls must be -race clean.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			store.RegisterRequestTracker(&countingRequestTracker{})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			store.AddRequestCount(nil, "r-conc", "m1")
			store.DoneRequestCount(nil, "r-conc", "m1", 0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			store.DoneRequestTrace(nil, "r-trace", "m1", 10, 20, 0)
		}
	}()
	wg.Wait()
}

func TestStore_DoneRequestTrace_OutputPredictorGuard(t *testing.T) {
	store := &Store{}
	predictor := &recordingOutputPredictor{}
	store.metaModels.Store("m1", &Model{OutputPredictor: predictor})

	// (0, 0): streaming without include_usage / overflowed response -> skipped.
	store.DoneRequestTrace(nil, "r-zero", "m1", 0, 0, 0)
	// Embeddings / zero output -> skipped.
	store.DoneRequestTrace(nil, "r-no-out", "m1", 120, 0, 0)
	// Missing input / partial Anthropic delta -> skipped.
	store.DoneRequestTrace(nil, "r-no-in", "m1", 0, 40, 0)
	// Bogus negative usage -> skipped.
	store.DoneRequestTrace(nil, "r-neg-out", "m1", 50, -5, 0)
	store.DoneRequestTrace(nil, "r-neg-in", "m1", -1, 50, 0)

	// Mid-stream SSE error with partial usage (RespError == true) -> skipped.
	errCtx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "r-err", "")
	errCtx.RespError = true
	store.DoneRequestTrace(errCtx, "r-err", "m1", 100, 25, 0)
	errCtx.Delete()

	// Multi-candidate requests (n > 1 or best_of > 1) sum completion tokens across choices -> skipped.
	multiCtx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "r-multi", "")
	multiCtx.MultiCandidate = true
	store.DoneRequestTrace(multiCtx, "r-multi", "m1", 100, 400, 0)
	multiCtx.Delete()

	require.Empty(t, predictor.traces, "zero, negative, partial, errored, or multi-candidate traces must not poison OutputPredictor")

	// Valid single-candidate positive usage (a context or nil) -> recorded.
	okCtx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "r-ok", "")
	store.DoneRequestTrace(okCtx, "r-ok", "m1", 128, 64, 0)
	okCtx.Delete()

	store.DoneRequestTrace(nil, "r-ok-nil", "m1", 32, 16, 0)

	require.Equal(t, [][2]int{{128, 64}, {32, 16}}, predictor.traces)
}

func TestModelGPUProfileCachingDisabledByDefault(t *testing.T) {
	t.Setenv("AIBRIX_MODEL_GPU_PROFILE_CACHING_FLAG", "")
	assert.False(t, getModelGPUProfileCachingFlag(), "GPU profile caching flag should default to false")

	store := NewForTest()
	assert.False(t, store.enableProfileCaching)
	assert.Nil(t, store.pendingLoadProvider, "pendingLoadProvider must remain nil when profile caching is disabled")

	t.Setenv("AIBRIX_MODEL_GPU_PROFILE_CACHING_FLAG", "true")
	assert.True(t, getModelGPUProfileCachingFlag(), "explicit opt-in should enable GPU profile caching")
}

type countingLoadProvider struct {
	calls atomic.Int64
	inner CappedLoadProvider
}

func (p *countingLoadProvider) GetUtilization(ctx *types.RoutingContext, pod *v1.Pod) (float64, error) {
	return p.inner.GetUtilization(ctx, pod)
}

func (p *countingLoadProvider) GetConsumption(ctx *types.RoutingContext, pod *v1.Pod) (float64, error) {
	p.calls.Add(1)
	return p.inner.GetConsumption(ctx, pod)
}

func (p *countingLoadProvider) Cap() float64 {
	return p.inner.Cap()
}

func TestAddRequestCountSkipsGetConsumptionWithoutOutputPredictor(t *testing.T) {
	const (
		modelName  = "test-model"
		deployment = "dep-a100"
		namespace  = "default"
		podName    = "pod-0"
	)

	store := InitWithProfileCache(NewForTest())
	require.NotNil(t, store.pendingLoadProvider)
	spy := &countingLoadProvider{inner: store.pendingLoadProvider}
	store.pendingLoadProvider = spy

	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	pod.Labels[utils.DeploymentIdentifier] = deployment
	store.addPod(pod)

	store.UpdateModelProfile(ModelGPUProfileKey(modelName, deployment), &ModelGPUProfile{
		Deployment: deployment,
		Indexes:    [][]float64{{0, 4}, {0, 4}},
		Tputs:      [][]float64{{10, 10}, {10, 10}},
		E2E:        [][]float64{{0.5, 0.5}, {0.5, 0.5}},
		SLOs:       ModelSLOs{E2E: 1.0},
	}, true)

	// 1. Request without OutputPredictor: must skip GetConsumption, prompt build, and tokenization,
	// while still maintaining exact running-request counts.
	var promptBuilds atomic.Int64
	noPredCtx := types.NewRoutingContext(context.Background(), "session-affinity", modelName, "", "req-no-pred", "")
	defer noPredCtx.Delete()
	noPredCtx.DeferPromptText(func() (string, string) {
		promptBuilds.Add(1)
		return "hello world", "hello world"
	})
	noPredCtx.SetTargetPod(pod)

	term := store.AddRequestCount(noPredCtx, "req-no-pred", modelName)
	assert.Zero(t, spy.calls.Load(), "GetConsumption must not run without an output predictor")
	assert.Zero(t, promptBuilds.Load(), "deferred prompt must not be built without an output predictor")
	metaPod, ok := store.metaPods.Load(namespace + "/" + podName)
	require.True(t, ok)
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPod.runningRequests))
	assert.Equal(t, 0.0, metaPod.pendingLoadUtilization.Load())

	store.DoneRequestTrace(noPredCtx, "req-no-pred", modelName, 16, 8, term)
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPod.runningRequests))
	assert.Zero(t, promptBuilds.Load(), "DoneRequestTrace must not build the deferred prompt either")

	// 2. Request with OutputPredictor attached (SLO queue path): preserves exact SLO pending-load accounting.
	sloCtx := types.NewRoutingContext(context.Background(), "slo", modelName, "hello world", "req-slo", "")
	defer sloCtx.Delete()
	sloCtx.SetOutputPredictor(fixedOutputPredictor{out: 2})
	sloCtx.SetTargetPod(pod)

	sloTerm := store.AddRequestCount(sloCtx, "req-slo", modelName)
	assert.Equal(t, int64(1), spy.calls.Load(), "GetConsumption must run when an output predictor is attached")
	assert.Equal(t, int32(1), atomic.LoadInt32(&metaPod.runningRequests))
	assert.InDelta(t, 0.2, metaPod.pendingLoadUtilization.Load(), 1e-9)

	pendingMetric, err := store.GetMetricValueByPod(podName, namespace, metrics.RealtimeNormalizedPendings)
	require.NoError(t, err)
	assert.InDelta(t, 0.2, pendingMetric.GetSimpleValue(), 1e-9)

	store.DoneRequestCount(sloCtx, "req-slo", modelName, sloTerm)
	assert.Equal(t, int32(0), atomic.LoadInt32(&metaPod.runningRequests))
	assert.InDelta(t, 0.0, metaPod.pendingLoadUtilization.Load(), 1e-9)
}
