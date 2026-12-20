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
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func warmModelClaimPod(name, namespace string, models map[string]int) *v1.Pod {
	anns := map[string]string{}
	i := 0
	for served, port := range models {
		anns[fmt.Sprintf("%smc%d", constants.ModelClaimPodAnnotationPrefix, i)] =
			fmt.Sprintf(`{"model":%q,"port":%d}`, served, port)
		i++
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      map[string]string{constants.ModelPoolLabelName: "pool-a", constants.ModelPoolLabelEnabled: "true"},
			Annotations: anns,
		},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.9",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func TestAddPodRegistersModelClaim(t *testing.T) {
	c := NewForTest()
	c.addPod(warmModelClaimPod("p1", "default", map[string]int{"qwen-0.5b": 9001}))

	_, exist := c.metaPods.Load("default/p1")
	assert.True(t, exist, "warm pod should be admitted to the cache")

	pods, err := c.ListPodsByModel("qwen-0.5b")
	require.NoError(t, err)
	assert.Equal(t, 1, pods.Len(), "served model should resolve to the warm pod")
}

func TestAddPodMultipleModelClaimsOnePod(t *testing.T) {
	c := NewForTest()
	c.addPod(warmModelClaimPod("p1", "default", map[string]int{"m-a": 9001, "m-b": 9002}))

	a, err := c.ListPodsByModel("m-a")
	require.NoError(t, err)
	assert.Equal(t, 1, a.Len())

	b, err := c.ListPodsByModel("m-b")
	require.NoError(t, err)
	assert.Equal(t, 1, b.Len())
}

func TestUpdatePodAddsAndRemovesModelClaim(t *testing.T) {
	c := NewForTest()
	old := warmModelClaimPod("p1", "default", map[string]int{"m-a": 9001})
	c.addPod(old)

	both := warmModelClaimPod("p1", "default", map[string]int{"m-a": 9001, "m-b": 9002})
	c.updatePod(old, both)
	a, err := c.ListPodsByModel("m-a")
	require.NoError(t, err)
	assert.Equal(t, 1, a.Len())
	b, err := c.ListPodsByModel("m-b")
	require.NoError(t, err)
	assert.Equal(t, 1, b.Len())

	onlyB := warmModelClaimPod("p1", "default", map[string]int{"m-b": 9002})
	c.updatePod(both, onlyB)
	_, err = c.ListPodsByModel("m-a")
	assert.Error(t, err, "m-a should no longer be registered after the annotation is dropped")
	b, err = c.ListPodsByModel("m-b")
	require.NoError(t, err)
	assert.Equal(t, 1, b.Len())
}

func TestModelClaimPortZeroHasNoRoutableBackend(t *testing.T) {
	c := NewForTest()
	pod := warmModelClaimPod("p1", "default", map[string]int{"m-live": 9001})
	pod.Annotations[constants.ModelClaimPodAnnotationPrefix+"sleeping"] =
		`{"model":"m-sleeping","port":0,"state":"sleeping"}`
	c.addPod(pod)

	assert.True(t, c.HasModel("m-live"))
	assert.False(t, c.HasModel("m-sleeping"), "port 0 ModelClaim must have no routable pods")
	_, err := c.ListPodsByModel("m-sleeping")
	assert.Error(t, err)

	provider, ok := any(c).(ModelClaimBindingProvider)
	require.True(t, ok, "cache must expose non-routable ModelClaim bindings")
	boundPod, binding, found := provider.ModelClaimBinding("m-sleeping")
	require.True(t, found)
	assert.Equal(t, pod.Name, boundPod.Name)
	assert.Zero(t, binding.Port)
	assert.Equal(t, constants.ModelClaimRoutingStateSleeping, binding.State)
	assert.Equal(t, "sleeping", binding.Claim)
}

func TestModelClaimBindingPrefersStateBeforePodKey(t *testing.T) {
	tests := []struct {
		name       string
		candidates map[string]string
		wantPod    string
	}{
		{
			name: "activating over sleeping and failed",
			candidates: map[string]string{
				"a-failed":     constants.ModelClaimRoutingStateFailed,
				"b-sleeping":   constants.ModelClaimRoutingStateSleeping,
				"c-activating": constants.ModelClaimRoutingStateActivating,
			},
			wantPod: "c-activating",
		},
		{
			name: "sleeping over failed",
			candidates: map[string]string{
				"a-failed":   constants.ModelClaimRoutingStateFailed,
				"b-sleeping": constants.ModelClaimRoutingStateSleeping,
			},
			wantPod: "b-sleeping",
		},
		{
			name: "pod key breaks state tie",
			candidates: map[string]string{
				"z-sleeping": constants.ModelClaimRoutingStateSleeping,
				"a-sleeping": constants.ModelClaimRoutingStateSleeping,
			},
			wantPod: "a-sleeping",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewForTest()
			for podName, state := range tt.candidates {
				pod := warmModelClaimPod(podName, "default", nil)
				pod.Annotations[constants.ModelClaimPodAnnotationPrefix+"claim"] =
					fmt.Sprintf(`{"model":"m","port":0,"state":%q}`, state)
				c.addPod(pod)
			}

			pod, binding, found := c.ModelClaimBinding("m")
			require.True(t, found)
			assert.Equal(t, tt.wantPod, pod.Name)
			assert.Equal(t, tt.candidates[tt.wantPod], binding.State)
		})
	}
}

func TestModelClaimBindingSkipsInactivePods(t *testing.T) {
	for _, state := range []string{"terminating", "failed", "succeeded"} {
		t.Run(state, func(t *testing.T) {
			c := NewForTest()
			sleeping := warmModelClaimPod("a-sleeping", "default", nil)
			sleeping.Annotations[constants.ModelClaimPodAnnotationPrefix+"claim"] =
				`{"model":"m","port":0,"state":"sleeping","wakeByRequest":true}`
			activating := warmModelClaimPod("z-activating", "default", nil)
			activating.Annotations[constants.ModelClaimPodAnnotationPrefix+"claim"] =
				`{"model":"m","port":0,"state":"activating"}`
			activating.Status.Conditions = nil
			c.addPod(sleeping)
			c.addPod(activating)

			pod, binding, found := c.ModelClaimBinding("m")
			require.True(t, found)
			assert.Equal(t, activating.Name, pod.Name)
			assert.Equal(t, constants.ModelClaimRoutingStateActivating, binding.State)

			inactive := activating.DeepCopy()
			switch state {
			case "terminating":
				now := metav1.Now()
				inactive.DeletionTimestamp = &now
			case "failed":
				inactive.Status.Phase = v1.PodFailed
			case "succeeded":
				inactive.Status.Phase = v1.PodSucceeded
			}
			c.updatePod(activating, inactive)

			pod, binding, found = c.ModelClaimBinding("m")
			require.True(t, found)
			assert.Equal(t, sleeping.Name, pod.Name)
			assert.Equal(t, constants.ModelClaimRoutingStateSleeping, binding.State)

			c.deletePod(sleeping)
			_, _, found = c.ModelClaimBinding("m")
			assert.False(t, found, "an inactive Pod alone must not supply a binding")
		})
	}
}

func TestModelClaimBindingTracksAnnotationUpdatesAndDeletion(t *testing.T) {
	c := NewForTest()
	active := warmModelClaimPod("p1", "default", map[string]int{"m": 9001})
	c.addPod(active)

	provider, ok := any(c).(ModelClaimBindingProvider)
	require.True(t, ok, "cache must expose ModelClaim bindings")
	_, binding, found := provider.ModelClaimBinding("m")
	require.True(t, found)
	assert.Equal(t, 9001, binding.Port)
	assert.Equal(t, constants.ModelClaimRoutingStateActive, binding.State)

	sleeping := warmModelClaimPod("p1", "default", nil)
	sleeping.Annotations[constants.ModelClaimPodAnnotationPrefix+"sleeping"] =
		`{"model":"m","port":0,"state":"sleeping","wakeByRequest":true}`
	c.updatePod(active, sleeping)
	_, binding, found = provider.ModelClaimBinding("m")
	require.True(t, found)
	assert.Zero(t, binding.Port)
	assert.Equal(t, constants.ModelClaimRoutingStateSleeping, binding.State)
	assert.Equal(t, "sleeping", binding.Claim)
	assert.True(t, binding.WakeByRequest)
	assert.False(t, c.HasModel("m"))

	c.deletePod(sleeping)
	_, _, found = provider.ModelClaimBinding("m")
	assert.False(t, found)
}

func TestModelClaimRoutabilityViaAnnotationUpdate(t *testing.T) {
	c := NewForTest()
	live := warmModelClaimPod("p1", "default", map[string]int{"m": 9001})
	c.addPod(live)
	require.True(t, c.HasModel("m"))

	notRoutable := warmModelClaimPod("p1", "default", map[string]int{"m": 0})
	c.updatePod(live, notRoutable)
	assert.False(t, c.HasModel("m"))

	c.updatePod(notRoutable, warmModelClaimPod("p1", "default", map[string]int{"m": 9002}))
	assert.True(t, c.HasModel("m"))
}

func TestModelClaimStateClearedOnPodDelete(t *testing.T) {
	c := NewForTest()
	pod := warmModelClaimPod("p1", "default", map[string]int{"m": 0})
	c.addPod(pod)
	require.False(t, c.HasModel("m"))

	c.deletePod(pod)
	assert.False(t, c.HasModel("m"))
}

// pendingModelClaim is a claim the controller has not placed: its Scheduled
// condition is False, and no pod advertises it.
func pendingModelClaim(namespace, name, served string) *modelv1alpha1.ModelClaim {
	claim := &modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status: modelv1alpha1.ModelClaimStatus{
			Phase: modelv1alpha1.ModelClaimPending,
			Conditions: []metav1.Condition{{
				Type:   string(modelv1alpha1.ModelClaimConditionTypeScheduled),
				Status: metav1.ConditionFalse,
				Reason: "NoMatchingPods",
			}},
		},
	}
	if served != "" {
		claim.Spec.ModelName = ptr.To(served)
	}
	return claim
}

func TestModelClaimStatusKnowsAClaimNoPodAdvertises(t *testing.T) {
	c := NewForTest()
	handleDiscoveryObject(c, discovery.EventAdd, pendingModelClaim("default", "qwen-claim", "qwen"), nil)

	// No pod serves the model, so it is not routable, but it is claimed.
	assert.False(t, c.HasModel("qwen"))
	phase, reason, found := c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, string(modelv1alpha1.ModelClaimPending), phase)
	assert.Equal(t, "NoMatchingPods", reason)
	_, _, found = c.ModelClaimStatus("qwen-claim")
	assert.False(t, found, "a claim is known by the name it serves")
}

func TestModelClaimStatusFallsBackToTheClaimName(t *testing.T) {
	c := NewForTest()
	handleDiscoveryObject(c, discovery.EventAdd, pendingModelClaim("default", "gate-a", ""), nil)

	_, _, found := c.ModelClaimStatus("gate-a")
	assert.True(t, found)
}

// Two claims serve one name, and the controller keeps the second waiting for
// it. The claim that keeps the name answers for it, whatever the order of
// their names.
func TestModelClaimStatusPassesOverAClaimThatWaitsForItsName(t *testing.T) {
	c := NewForTest()
	waiting := pendingModelClaim("default", "aaa-claim", "qwen")
	waiting.Status.Conditions[0].Reason = constants.ModelClaimReasonModelNameInUse
	handleDiscoveryObject(c, discovery.EventAdd, waiting, nil)
	_, reason, found := c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, constants.ModelClaimReasonModelNameInUse, reason, "alone, the waiting claim answers")

	keeper := pendingModelClaim("default", "zzz-claim", "qwen")
	keeper.Status.Conditions[0].Reason = constants.ModelClaimReasonTooLargeForAnyCard
	handleDiscoveryObject(c, discovery.EventAdd, keeper, nil)
	_, reason, found = c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, constants.ModelClaimReasonTooLargeForAnyCard, reason)
}

func TestModelClaimStatusFollowsUpdatesAndDeletion(t *testing.T) {
	c := NewForTest()
	pending := pendingModelClaim("default", "qwen-claim", "qwen")
	handleDiscoveryObject(c, discovery.EventAdd, pending, nil)

	// Activation failed. As the controller writes it, Scheduled stays False
	// from the earlier refusal, and Ready says why the claim failed.
	failed := pending.DeepCopy()
	failed.Status.Phase = modelv1alpha1.ModelClaimFailed
	failed.Status.Conditions = append(failed.Status.Conditions, metav1.Condition{
		Type: string(modelv1alpha1.ModelClaimConditionReady), Status: metav1.ConditionFalse, Reason: "ActivateFailed",
	})
	handleDiscoveryObject(c, discovery.EventUpdate, failed, pending)
	phase, reason, found := c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, string(modelv1alpha1.ModelClaimFailed), phase)
	assert.Equal(t, "ActivateFailed", reason)

	// The served name changes: only the new one is claimed.
	renamed := failed.DeepCopy()
	renamed.Spec.ModelName = ptr.To("qwen2")
	handleDiscoveryObject(c, discovery.EventUpdate, renamed, failed)
	_, _, found = c.ModelClaimStatus("qwen")
	assert.False(t, found)
	_, _, found = c.ModelClaimStatus("qwen2")
	assert.True(t, found)

	handleDiscoveryObject(c, discovery.EventDelete, renamed, nil)
	_, _, found = c.ModelClaimStatus("qwen2")
	assert.False(t, found)
}

func TestModelClaimStatusForgetsAClaimBeingDeleted(t *testing.T) {
	c := NewForTest()
	pending := pendingModelClaim("default", "qwen-claim", "qwen")
	handleDiscoveryObject(c, discovery.EventAdd, pending, nil)

	deleting := pending.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	handleDiscoveryObject(c, discovery.EventUpdate, deleting, pending)

	_, _, found := c.ModelClaimStatus("qwen")
	assert.False(t, found, "the model a claim being deleted served is going away")
}

func TestModelClaimStatusWithOneNameClaimedTwice(t *testing.T) {
	c := NewForTest()
	first := pendingModelClaim("team-a", "qwen-claim", "qwen")
	second := pendingModelClaim("team-b", "qwen-claim", "qwen")
	second.Status.Conditions[0].Reason = "InvalidEngineConfig"
	handleDiscoveryObject(c, discovery.EventAdd, second, nil)
	handleDiscoveryObject(c, discovery.EventAdd, first, nil)

	// The first by namespace and name answers, as for bindings.
	_, reason, found := c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, "NoMatchingPods", reason)

	handleDiscoveryObject(c, discovery.EventDelete, first, nil)
	_, reason, found = c.ModelClaimStatus("qwen")
	require.True(t, found)
	assert.Equal(t, "InvalidEngineConfig", reason)
}

func modelClaimMetricsTestPort(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	_, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portString)
	require.NoError(t, err)
	return port
}

func setMetricsTestBinding(pod *v1.Pod, claim, model string, port int, state string) {
	pod.Annotations[constants.ModelClaimPodAnnotationPrefix+claim] =
		fmt.Sprintf(`{"model":%q,"port":%d,"state":%q}`, model, port, state)
}

func newModelClaimMetricsTestPod(name string) *v1.Pod {
	pod := newReadyMetricsPod(name, "uid-"+name).Pod
	pod.Labels = map[string]string{constants.ModelPoolLabelEnabled: constants.ModelPoolLabelEnabledValue}
	pod.Annotations = make(map[string]string)
	pod.Status.PodIP = "127.0.0.1"
	return pod
}

func newModelClaimMetricsTestStore() *Store {
	return &Store{
		engineMetricsFetcher: metrics.NewEngineMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
			Timeout: 4 * time.Second,
		}),
		podMetricsJobs: make(chan podMetricsJob, 8),
	}
}

func startMetricsTestWorkers(t *testing.T, store *Store) func() {
	t.Helper()
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			store.worker(store.podMetricsJobs)
		}()
	}
	stop := sync.OnceFunc(func() {
		close(store.podMetricsJobs)
		workers.Wait()
	})
	t.Cleanup(stop)
	return stop
}

func writeMetricsTestGauge(w http.ResponseWriter, model string, value float64) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintf(w, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc{model_name=%q} %g\n", model, value)
}

func findMetricsTestSample(t *testing.T, pod *v1.Pod, model, metric string) *dto.Metric {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
		for _, sample := range family.Metric {
			labels := map[string]string{}
			for _, pair := range sample.Label {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["namespace"] == pod.Namespace && labels["pod"] == pod.Name && labels["model"] == model {
				return sample
			}
		}
	}
	return nil
}

func assertMetricsTestGauge(t *testing.T, pod *v1.Pod, model string, want *float64, engineType ...string) {
	t.Helper()
	sample := findMetricsTestSample(t, pod, model, metrics.KVCacheUsagePerc)
	if want == nil {
		require.Nil(t, sample, "retired binding still exports a gauge")
		return
	}
	require.NotNil(t, sample, "active binding never exported its gauge")
	require.InDelta(t, *want, sample.GetGauge().GetValue(), 0.0001)
	if len(engineType) != 0 {
		got, err := metrics.GetLabelValueForKey(sample, "engine_type")
		require.NoError(t, err)
		require.Equal(t, engineType[0], got)
	}
}

func waitForMetricsTestValue(t *testing.T, store *Store, pod *v1.Pod, model string, want float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		record, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.KVCacheUsagePerc)
		return err == nil && record.Value.GetSimpleValue() == want
	}, 2*time.Second, 5*time.Millisecond, "no KV-cache usage %g for %s", want, model)
}

func TestModelClaimMetricsIndependentScrapes(t *testing.T) {
	stalled := make(chan struct{})
	release := make(chan struct{})
	allowFailure := sync.OnceFunc(func() { close(release) })
	var failedHits atomic.Int32
	a := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		if failedHits.Add(1) == 1 {
			close(stalled)
		}
		select {
		case <-release:
			http.Error(w, "engine unavailable", http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	})
	t.Cleanup(allowFailure)
	var healthyHits atomic.Int32
	b := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		writeMetricsTestGauge(w, "org/model-b", 0.25*float64(healthyHits.Add(1)))
		_, _ = fmt.Fprintln(w, `vllm:kv_cache_usage_perc{model_name="another-model"} 0.9`)
		_, _ = fmt.Fprintln(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3")
		_, _ = fmt.Fprintln(w, "# TYPE vllm:num_requests_waiting gauge")
		_, _ = fmt.Fprintln(w, `vllm:num_requests_waiting{model_name="another-model"} 7`)
	})

	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-independent")
	setMetricsTestBinding(pod, "a", "model-a", a, constants.ModelClaimRoutingStateActive)
	setMetricsTestBinding(pod, "b", "org/model-b", b, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)
	stop := startMetricsTestWorkers(t, store)
	defer store.deletePod(pod)
	defer allowFailure()

	store.updatePodMetrics()
	select {
	case <-stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker did not scrape the bound port")
	}
	waitForMetricsTestValue(t, store, pod, "org/model-b", 0.25)
	allowFailure()
	stop()

	store.podMetricsJobs = make(chan podMetricsJob, 8)
	stop = startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	stop()
	waitForMetricsTestValue(t, store, pod, "org/model-b", 0.5)
	require.EqualValues(t, 1, failedHits.Load(), "only the failing binding should be in backoff")
	_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "another-model", metrics.KVCacheUsagePerc)
	require.Error(t, err)
	running, err := store.GetMetricValueByPodModel(pod.Name, pod.Namespace, "org/model-b", metrics.NumRequestsRunning)
	require.NoError(t, err)
	require.Equal(t, float64(3), running.GetSimpleValue())
	require.Equal(t, "org/model-b", running.GetLabelValues()["model_name"])
	_, err = store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "org/model-b", metrics.NumRequestsWaiting)
	require.Error(t, err, "a named sample for another engine cannot be attributed to the binding")
}

func TestModelClaimMetricsRejectsLateScrapeAfterSamePortWake(t *testing.T) {
	oldInFlight := make(chan struct{})
	release := make(chan struct{})
	releaseOld := sync.OnceFunc(func() { close(release) })
	var hits atomic.Int32
	port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			writeMetricsTestGauge(w, "model", 0.25)
		case 2:
			close(oldInFlight)
			select {
			case <-release:
				writeMetricsTestGauge(w, "model", 0.5)
			case <-r.Context().Done():
			}
		default:
			writeMetricsTestGauge(w, "model", 0.75)
		}
	})
	t.Cleanup(releaseOld)
	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-same-port")
	setMetricsTestBinding(pod, "claim", "model", port, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)
	stop := startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	stop()
	waitForMetricsTestValue(t, store, pod, "model", 0.25)
	first := 0.25
	assertMetricsTestGauge(t, pod, "model", &first)

	store.podMetricsJobs = make(chan podMetricsJob, 8)
	stop = startMetricsTestWorkers(t, store)
	defer releaseOld()
	store.updatePodMetrics()
	select {
	case <-oldInFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("the old scrape did not start")
	}

	sleeping := pod.DeepCopy()
	setMetricsTestBinding(sleeping, "claim", "model", 0, constants.ModelClaimRoutingStateSleeping)
	store.updatePod(pod, sleeping)
	_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
	require.Error(t, err)
	assertMetricsTestGauge(t, pod, "model", nil)

	awake := pod.DeepCopy()
	store.updatePod(sleeping, awake)
	defer store.deletePod(awake)
	store.updatePodMetrics()
	waitForMetricsTestValue(t, store, pod, "model", 0.75)
	releaseOld()
	stop()
	waitForMetricsTestValue(t, store, pod, "model", 0.75)
	current := 0.75
	assertMetricsTestGauge(t, pod, "model", &current)
}

// Samples for an unchanged engine must survive a sibling's port change.
func TestModelClaimMetricsPortChangePreservesSibling(t *testing.T) {
	first := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		writeMetricsTestGauge(w, "a", 0.25)
	})
	second := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		writeMetricsTestGauge(w, "b", 0.5)
	})
	replacement := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		writeMetricsTestGauge(w, "a", 0.75)
	})
	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-port-change")
	setMetricsTestBinding(pod, "a", "a", first, constants.ModelClaimRoutingStateActive)
	setMetricsTestBinding(pod, "b", "b", second, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)
	defer store.deletePod(pod)

	stop := startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	stop()
	waitForMetricsTestValue(t, store, pod, "a", 0.25)
	waitForMetricsTestValue(t, store, pod, "b", 0.5)

	rebound := pod.DeepCopy()
	setMetricsTestBinding(rebound, "a", "a", replacement, constants.ModelClaimRoutingStateActive)
	store.updatePod(pod, rebound)
	_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "a", metrics.KVCacheUsagePerc)
	require.Error(t, err)
	assertMetricsTestGauge(t, pod, "a", nil)
	waitForMetricsTestValue(t, store, pod, "b", 0.5)

	store.podMetricsJobs = make(chan podMetricsJob, 8)
	stop = startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	stop()
	waitForMetricsTestValue(t, store, pod, "a", 0.75)

	unbound := rebound.DeepCopy()
	delete(unbound.Annotations, constants.ModelClaimPodAnnotationPrefix+"a")
	store.updatePod(rebound, unbound)
	_, err = store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "a", metrics.KVCacheUsagePerc)
	require.Error(t, err)
	assertMetricsTestGauge(t, pod, "a", nil)
	waitForMetricsTestValue(t, store, pod, "b", 0.5)
}

func TestModelClaimMetricsDetectsMixedEngines(t *testing.T) {
	vllmPort := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		writeMetricsTestGauge(w, "vllm-model", 0.2)
	})
	sglangPort := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintln(w, "# TYPE sglang:token_usage gauge")
		_, _ = fmt.Fprintln(w, `sglang:token_usage{model_name="sglang-model"} 0.8`)
	})
	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-mixed-engines")
	pod.Labels[constants.ModelLabelEngine] = metrics.EngineNameVLLM
	setMetricsTestBinding(pod, "vllm", "vllm-model", vllmPort, constants.ModelClaimRoutingStateActive)
	setMetricsTestBinding(pod, "sglang", "sglang-model", sglangPort, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)
	defer store.deletePod(pod)

	stop := startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	stop()
	waitForMetricsTestValue(t, store, pod, "vllm-model", 0.2)
	waitForMetricsTestValue(t, store, pod, "sglang-model", 0.8)
	usage := 0.8
	assertMetricsTestGauge(t, pod, "sglang-model", &usage, metrics.EngineNameSGLang)
}

func TestModelClaimMetricsPublishesPodCounterSnapshots(t *testing.T) {
	_, restore := metrics.SwapDefaultRegistryForTest()
	t.Cleanup(restore)
	const model = "org/model"
	var count atomic.Int64
	port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `# TYPE http_requests_total counter
http_requests_total{method="GET",status="2xx",handler="/v1/models"} %d
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="org/model"} 4
`, count.Load())
	})
	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-pod-counter")
	setMetricsTestBinding(pod, "claim", model, port, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)

	for _, total := range []int64{10, 13, 13, 2} {
		count.Store(total)
		store.podMetricsJobs = make(chan podMetricsJob, 1)
		store.updatePodMetrics()
		require.Len(t, store.podMetricsJobs, 1)
		close(store.podMetricsJobs)
		store.worker(store.podMetricsJobs)

		record, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.HTTPRequestTotal)
		require.NoError(t, err)
		require.EqualValues(t, total, record.Value.GetSimpleValue())
		require.Empty(t, record.Value.GetLabelValues())
		requireHTTPPodCounter(t, pod, model, total)
		waiting, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.NumRequestsWaiting)
		require.NoError(t, err)
		require.Equal(t, 4.0, waiting.Value.GetSimpleValue())
	}
	store.deletePod(pod)
	require.Nil(t, findMetricsTestSample(t, pod, model, metrics.HTTPRequestTotal))
}

func TestModelClaimMetricsPublishesCounterSnapshots(t *testing.T) {
	var count atomic.Int64
	port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintf(w, "# TYPE vllm:prompt_tokens_total counter\nvllm:prompt_tokens_total{model_name=\"model\"} %d\n", count.Load())
	})
	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-counter")
	setMetricsTestBinding(pod, "claim", "model", port, constants.ModelClaimRoutingStateActive)
	store.addPod(pod)
	defer store.deletePod(pod)

	for _, sample := range []int64{100, 100, 130, 5, 9} {
		count.Store(sample)
		store.podMetricsJobs = make(chan podMetricsJob, 1)
		store.updatePodMetrics()
		require.Len(t, store.podMetricsJobs, 1)
		close(store.podMetricsJobs)
		store.worker(store.podMetricsJobs)

		record, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.PromptTokenTotal)
		require.NoError(t, err)
		require.EqualValues(t, sample, record.Value.GetSimpleValue())
		exported := findMetricsTestSample(t, pod, "model", metrics.PromptTokenTotal)
		require.NotNil(t, exported)
		require.EqualValues(t, sample, exported.GetCounter().GetValue())
	}
}

func TestModelClaimMetricsScrapeMode(t *testing.T) {
	tests := []struct {
		name         string
		servingModel bool
		bindingState string
		bindingPort  int
		ignoreClaims bool
		wantLegacy   bool
	}{
		{name: "serving-pod-with-pool-label", servingModel: true, wantLegacy: true},
		{name: "empty-warm-pod"},
		{name: "sleeping-binding", servingModel: true, bindingState: constants.ModelClaimRoutingStateSleeping},
		{name: "discovery-disabled", servingModel: true, bindingState: constants.ModelClaimRoutingStateActive, bindingPort: 20000, ignoreClaims: true, wantLegacy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
				writeMetricsTestGauge(w, "resident", 0.25)
			})
			pod := newModelClaimMetricsTestPod(tt.name)
			pod.Labels[MetricPortLabel] = strconv.Itoa(port)
			if tt.servingModel {
				pod.Labels[constants.ModelLabelName] = "resident"
			}
			if tt.bindingState != "" {
				setMetricsTestBinding(pod, "claim", "resident", tt.bindingPort, tt.bindingState)
			}
			store := newModelClaimMetricsTestStore()
			store.disableModelClaimBindings = tt.ignoreClaims
			store.addPod(pod)
			defer store.deletePod(pod)

			store.updatePodMetrics()
			if !tt.wantLegacy {
				require.Empty(t, store.podMetricsJobs)
				return
			}
			require.Len(t, store.podMetricsJobs, 1)
			close(store.podMetricsJobs)
			store.worker(store.podMetricsJobs)
			waitForMetricsTestValue(t, store, pod, "resident", 0.25)
		})
	}
}

func TestModelClaimMetricsDiscardsInFlightResultOnPodChange(t *testing.T) {
	tests := []struct {
		name         string
		change       func(*Store, *v1.Pod)
		wantRetired  bool
		wantEligible bool
	}{
		{
			name: "delete", wantRetired: true,
			change: func(store *Store, pod *v1.Pod) { store.deletePod(pod) },
		},
		{
			name: "new-uid", wantRetired: true, wantEligible: true,
			change: func(store *Store, pod *v1.Pod) {
				replacement := pod.DeepCopy()
				replacement.UID = "replacement-uid"
				store.updatePod(pod, replacement)
			},
		},
		{
			name: "new-ip", wantRetired: true, wantEligible: true,
			change: func(store *Store, pod *v1.Pod) {
				replacement := pod.DeepCopy()
				replacement.Status.PodIP = "127.0.0.2"
				store.updatePod(pod, replacement)
			},
		},
		{
			name: "not-ready",
			change: func(store *Store, pod *v1.Pod) {
				unready := pod.DeepCopy()
				for i := range unready.Status.Conditions {
					if unready.Status.Conditions[i].Type == v1.PodReady {
						unready.Status.Conditions[i].Status = v1.ConditionFalse
					}
				}
				store.updatePod(pod, unready)
			},
		},
		{
			name: "quarantined",
			change: func(store *Store, pod *v1.Pod) {
				store.SetPodQuarantineChecker(fakeQuarantine{pod.Name: true})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inFlight := make(chan struct{})
			release := make(chan struct{})
			releaseScrape := sync.OnceFunc(func() { close(release) })
			var hits atomic.Int32
			port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					writeMetricsTestGauge(w, "model", 0.25)
					return
				}
				close(inFlight)
				select {
				case <-release:
					writeMetricsTestGauge(w, "model", 0.75)
				case <-r.Context().Done():
				}
			})
			defer releaseScrape()
			store := newModelClaimMetricsTestStore()
			pod := newModelClaimMetricsTestPod("claim-metrics-" + tt.name)
			setMetricsTestBinding(pod, "claim", "model", port, constants.ModelClaimRoutingStateActive)
			store.addPod(pod)
			defer store.deletePod(pod)

			store.updatePodMetrics()
			close(store.podMetricsJobs)
			store.worker(store.podMetricsJobs)
			record, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
			require.NoError(t, err)
			require.Equal(t, 0.25, record.Value.GetSimpleValue())
			meta, ok := store.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
			require.True(t, ok)
			historyKey := rateHistoryKey(meta, "model", metrics.PromptTokenTotal)
			rateCalculator.mu.Lock()
			rateCalculator.history[historyKey] = []MetricSnapshot{{Value: 100, Timestamp: time.Now()}}
			rateCalculator.mu.Unlock()

			store.podMetricsJobs = make(chan podMetricsJob, 1)
			stop := startMetricsTestWorkers(t, store)
			store.updatePodMetrics()
			select {
			case <-inFlight:
			case <-time.After(2 * time.Second):
				t.Fatal("second scrape did not reach the engine")
			}
			tt.change(store, pod)
			releaseScrape()
			stop()

			newRecord, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
			if tt.wantRetired {
				require.Error(t, err)
				assertMetricsTestGauge(t, pod, "model", nil)
			} else {
				require.NoError(t, err)
				require.Equal(t, record, newRecord)
				value := 0.25
				assertMetricsTestGauge(t, pod, "model", &value)
			}
			rateCalculator.mu.Lock()
			_, historyFound := rateCalculator.history[historyKey]
			rateCalculator.mu.Unlock()
			require.Equal(t, !tt.wantRetired, historyFound)

			store.podMetricsJobs = make(chan podMetricsJob, 1)
			store.updatePodMetrics()
			require.Equal(t, tt.wantEligible, len(store.podMetricsJobs) == 1)
		})
	}
}

func TestModelClaimMetricsRejectsOrdinaryResultAfterBindingAppears(t *testing.T) {
	inFlight := make(chan struct{})
	release := make(chan struct{})
	releaseScrape := sync.OnceFunc(func() { close(release) })
	port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		select {
		case <-release:
			writeMetricsTestGauge(w, "resident", 0.25)
		case <-r.Context().Done():
		}
	})
	defer releaseScrape()

	store := newModelClaimMetricsTestStore()
	pod := newModelClaimMetricsTestPod("claim-metrics-from-ordinary")
	pod.Labels[constants.ModelLabelName] = "resident"
	pod.Labels[MetricPortLabel] = strconv.Itoa(port)
	store.addPod(pod)
	defer store.deletePod(pod)
	stop := startMetricsTestWorkers(t, store)
	store.updatePodMetrics()
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("ordinary scrape did not reach the engine")
	}

	sleeping := pod.DeepCopy()
	setMetricsTestBinding(sleeping, "claim", "resident", 0, constants.ModelClaimRoutingStateSleeping)
	store.updatePod(pod, sleeping)
	releaseScrape()
	stop()

	_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "resident", metrics.KVCacheUsagePerc)
	require.Error(t, err)
	assertMetricsTestGauge(t, pod, "resident", nil)
}

func TestModelClaimMetricsPrefixCacheRatioAndSGLangDedup(t *testing.T) {
	t.Run("vllm binding tracks PrefixCacheHitRatio1m and purges history on retirement", func(t *testing.T) {
		const model = "org/vllm-claim"
		port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = fmt.Fprintf(w,
				"# TYPE vllm:prefix_cache_hits_total counter\n"+
					"vllm:prefix_cache_hits_total{model_name=%[1]q} 1500\n"+
					"# TYPE vllm:prefix_cache_queries_total counter\n"+
					"vllm:prefix_cache_queries_total{model_name=%[1]q} 2500\n"+
					"# TYPE vllm:inter_token_latency_seconds histogram\n"+
					"vllm:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"1.0\"} 110\n"+
					"vllm:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"+Inf\"} 110\n"+
					"vllm:inter_token_latency_seconds_sum{model_name=%[1]q} 120\n"+
					"vllm:inter_token_latency_seconds_count{model_name=%[1]q} 110\n"+
					"# TYPE vllm:request_time_per_output_token_seconds histogram\n"+
					"vllm:request_time_per_output_token_seconds_bucket{model_name=%[1]q,le=\"1.0\"} 110\n"+
					"vllm:request_time_per_output_token_seconds_bucket{model_name=%[1]q,le=\"+Inf\"} 110\n"+
					"vllm:request_time_per_output_token_seconds_sum{model_name=%[1]q} 120\n"+
					"vllm:request_time_per_output_token_seconds_count{model_name=%[1]q} 110\n",
				model)
		})

		store := newModelClaimMetricsTestStore()
		pod := newModelClaimMetricsTestPod("claim-vllm-prefix")
		setMetricsTestBinding(pod, "claim-a", model, port, constants.ModelClaimRoutingStateActive)
		store.addPod(pod)
		defer store.deletePod(pod)

		meta, ok := store.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
		require.True(t, ok)
		purgeRateHistory(t, meta)
		seedPrefixCacheRatio1mAt(meta, model, 1000, 1500, time.Now().Add(-time.Minute))
		seedMean1m(meta, model, metrics.InterTokenLatencySeconds, 100, 100, time.Minute)
		seedMean1m(meta, model, metrics.RequestTimePerOutputTokenSeconds, 100, 100, time.Minute)

		store.updatePodMetrics()
		close(store.podMetricsJobs)
		store.worker(store.podMetricsJobs)

		ratio, ok := RecentPrefixCacheHitRatio(store, pod.Name, pod.Namespace, model)
		require.True(t, ok)
		require.InDelta(t, 0.5, ratio, 1e-9)

		itlMean, err := store.GetMetricValueByPodModel(pod.Name, pod.Namespace, model, RecentMeanMetricName(metrics.InterTokenLatencySeconds))
		require.NoError(t, err)
		require.InDelta(t, 2.0, itlMean.GetSimpleValue(), 1e-9)

		reqTPOTMean, err := store.GetMetricValueByPodModel(pod.Name, pod.Namespace, model, RecentMeanMetricName(metrics.RequestTimePerOutputTokenSeconds))
		require.NoError(t, err)
		require.InDelta(t, 2.0, reqTPOTMean.GetSimpleValue(), 1e-9)
		require.NotNil(t, findMetricsTestSample(t, pod, model, metrics.InterTokenLatencySeconds))
		require.Nil(t, findMetricsTestSample(t, pod, model, metrics.RequestTimePerOutputTokenSeconds))

		// Retire binding and confirm both cache records and rate history are purged.
		retired := pod.DeepCopy()
		delete(retired.Annotations, constants.ModelClaimPodAnnotationPrefix+"claim-a")
		store.updatePod(pod, retired)

		_, ok = RecentPrefixCacheHitRatio(store, pod.Name, pod.Namespace, model)
		require.False(t, ok)
		rateCalculator.mu.Lock()
		_, hasPrefixHist := rateCalculator.history[rateHistoryKey(meta, model, PrefixCacheHitRatio1m)]
		_, hasITLHist := rateCalculator.history[rateHistoryKey(meta, model, RecentMeanMetricName(metrics.InterTokenLatencySeconds))]
		rateCalculator.mu.Unlock()
		require.False(t, hasPrefixHist, "retiring ModelClaim must purge PrefixCacheHitRatio1m history")
		require.False(t, hasITLHist, "retiring ModelClaim must purge new 1m histogram history")
	})

	t.Run("sglang binding deduplicates inter_token_latency_seconds on first scrape with vllm hint", func(t *testing.T) {
		const model = "org/sglang-claim"
		port := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = fmt.Fprintf(w,
				"# TYPE sglang:inter_token_latency_seconds histogram\n"+
					"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"0.1\"} 110\n"+
					"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"+Inf\"} 110\n"+
					"sglang:inter_token_latency_seconds_sum{model_name=%[1]q} 120\n"+
					"sglang:inter_token_latency_seconds_count{model_name=%[1]q} 110\n",
				model)
		})

		store := newModelClaimMetricsTestStore()
		pod := newModelClaimMetricsTestPod("claim-sglang-dedup")
		// No engine label -> GetEngineType defaults to vllm on first scrape.
		setMetricsTestBinding(pod, "claim-s", model, port, constants.ModelClaimRoutingStateActive)
		store.addPod(pod)
		defer store.deletePod(pod)

		meta, ok := store.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
		require.True(t, ok)
		purgeRateHistory(t, meta)

		// First scrape auto-detects sglang from the default vllm hint and deduplicates immediately.
		store.updatePodMetrics()
		close(store.podMetricsJobs)
		store.worker(store.podMetricsJobs)

		_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.TimePerOutputTokenSeconds)
		require.NoError(t, err)
		_, err = store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.InterTokenLatencySeconds)
		require.Error(t, err, "sglang ModelClaim must not store duplicate inter_token_latency_seconds")
		require.NotNil(t, findMetricsTestSample(t, pod, model, metrics.TimePerOutputTokenSeconds))
		require.Nil(t, findMetricsTestSample(t, pod, model, metrics.InterTokenLatencySeconds))

		// Second scrape after 1m of history computes 1m mean only for TimePerOutputTokenSeconds.
		purgeRateHistoryNow(meta)
		seedMean1m(meta, model, metrics.TimePerOutputTokenSeconds, 100, 100, time.Minute)
		seedMean1m(meta, model, metrics.InterTokenLatencySeconds, 100, 100, time.Minute)
		store.podMetricsJobs = make(chan podMetricsJob, 8)
		store.updatePodMetrics()
		close(store.podMetricsJobs)
		store.worker(store.podMetricsJobs)

		tpotMean, err := store.GetMetricValueByPodModel(pod.Name, pod.Namespace, model, RecentMeanMetricName(metrics.TimePerOutputTokenSeconds))
		require.NoError(t, err)
		require.InDelta(t, 2.0, tpotMean.GetSimpleValue(), 1e-9)

		_, err = store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, model, metrics.InterTokenLatencySeconds)
		require.Error(t, err, "sglang ModelClaim must not store duplicate inter_token_latency_seconds")
		_, err = store.GetMetricValueByPodModel(pod.Name, pod.Namespace, model, RecentMeanMetricName(metrics.InterTokenLatencySeconds))
		require.Error(t, err, "sglang ModelClaim must not store duplicate 1m mean for inter_token_latency_seconds")
		require.Nil(t, findMetricsTestSample(t, pod, model, metrics.InterTokenLatencySeconds))
	})
}
