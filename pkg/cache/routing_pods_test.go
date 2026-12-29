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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/metrics"
)

// The shared lookup omits the pods GetPodsRunningRequestsApprox omits, nil ones included.
func TestResolveRoutingPodsSkipsNilAndUnknownPods(t *testing.T) {
	store := &Store{}
	known := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&known.runningRequests, 3)
	store.metaPods.Store("ns/a", known)
	unknown := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	pods := []*v1.Pod{nil, known.Pod, unknown}

	resolved := store.ResolveRoutingPods(pods, "m1")
	require.True(t, resolved.ResolvedFor(store, pods, "m1"))
	require.Equal(t, map[string]int64{"ns/a": 3}, resolved.RunningRequestsApprox())
	require.Equal(t, store.GetPodsRunningRequestsApprox(pods), resolved.RunningRequestsApprox())
	require.False(t, resolved.Tracked(0))
	require.True(t, resolved.Tracked(1))
	require.False(t, resolved.Tracked(2))
}

// A warm-pool pod keeps each claimed model's metrics apart from its own, so the shared lookup
// must read the store the per-pod read picks for the model.
func TestRoutingPodsReadsModelClaimMetrics(t *testing.T) {
	store := &Store{}
	warm := &Pod{
		Pod:          &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: "ns"}},
		claimMetrics: map[string]*modelClaimMetricsTarget{"claimed-a": {}, "claimed-b": {}},
	}
	store.metaPods.Store("ns/warm", warm)
	for model, usage := range map[string]float64{"claimed-a": 0.2, "claimed-b": 0.4, "own": 0.6} {
		require.NoError(t, store.updatePodRecord(warm, model, metrics.KVCacheUsagePerc,
			metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: usage}))
	}
	// The pod's own store also has a record for a claimed model; it must not be the one read.
	warm.ModelMetrics.Store(store.getPodModelMetricName("claimed-a", metrics.KVCacheUsagePerc),
		MetricRecord{Value: &metrics.SimpleMetricValue{Value: 0.9}})

	for model, usage := range map[string]float64{"claimed-a": 0.2, "claimed-b": 0.4, "own": 0.6} {
		want, err := store.GetMetricRecordByPodModel("warm", "ns", model, metrics.KVCacheUsagePerc)
		require.NoError(t, err)
		resolved := store.ResolveRoutingPods([]*v1.Pod{warm.Pod}, model)
		got, ok := resolved.ModelRecord(0, resolved.ModelMetricKey(metrics.KVCacheUsagePerc))
		require.True(t, ok, model)
		require.Equal(t, want, got, model)
		require.Equal(t, usage, got.Value.GetSimpleValue(), model)
	}
}
