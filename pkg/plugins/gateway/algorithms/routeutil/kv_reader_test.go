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

package routeutil

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
)

func kvReaderFixture() (*cache.Store, []*v1.Pod) {
	pod := func(name string) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	}
	usage := func(v float64) metrics.MetricValue { return &metrics.SimpleMetricValue{Value: v} }
	pods := []*v1.Pod{pod("gpu-only"), pod("gpu-and-cpu"), pod("no-metrics"), pod("no-value")}
	store := cache.NewWithPodsModelMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"gpu-only":    {metrics.KVCacheUsagePerc: usage(0.2)},
		"gpu-and-cpu": {metrics.KVCacheUsagePerc: usage(0.3), metrics.CPUCacheUsagePerc: usage(0.4)},
		"no-value":    {metrics.KVCacheUsagePerc: nil, metrics.CPUCacheUsagePerc: nil},
	})
	return store, append(pods, pod("untracked"))
}

// A wrapper around the store takes the per-pod path, so reading through both must give the same
// values, reasons and rejection counts for every state a record can be in.
func TestKVReaderMatchesPerPodReads(t *testing.T) {
	store, pods := kvReaderFixture()
	wrapped := struct{ *cache.Store }{store}
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	type reading struct {
		value  float64
		ok     bool
		reason string
	}
	read := func(c cache.Cache, now time.Time) (got []reading, rejected map[string]float64) {
		before := map[string]float64{}
		for key, counter := range rejectionCounters {
			before[key] = testutil.ToFloat64(counter)
		}
		kv := NewKVReader(ctx, c, pods, now, time.Minute)
		for i, pod := range pods {
			require.Equal(t, pod.Namespace+"/"+pod.Name, kv.PodKey(i))
			var gpu, cpu reading
			gpu.value, gpu.ok, gpu.reason = kv.GPU(i)
			cpu.value, cpu.ok, cpu.reason = kv.CPU(i)
			got = append(got, gpu, cpu)
		}
		rejected = map[string]float64{}
		for key, counter := range rejectionCounters {
			rejected[key] = testutil.ToFloat64(counter) - before[key]
		}
		return got, rejected
	}

	for name, now := range map[string]time.Time{"fresh": time.Now(), "stale": time.Now().Add(time.Hour)} {
		t.Run(name, func(t *testing.T) {
			require.NotNil(t, NewKVReader(ctx, store, pods, now, time.Minute).shared)
			require.Nil(t, NewKVReader(ctx, wrapped, pods, now, time.Minute).shared)
			shared, sharedRejected := read(store, now)
			perPod, perPodRejected := read(wrapped, now)
			require.Equal(t, perPod, shared)
			require.Equal(t, perPodRejected, sharedRejected)
			if name == "fresh" {
				require.Equal(t, []reading{
					{0.2, true, ""}, {0, true, ""},
					{0.3, true, ""}, {0.4, true, ""},
					{0, false, "missing"}, {0, true, ""},
					{0, false, "invalid"}, {0, false, "invalid"},
					{0, false, "lookup_error"}, {0, false, "lookup_error"},
				}, shared)
			}
		})
	}
}

// Lookups are shared only between readers of one pod list inside one routing decision.
func TestKVReaderSharesLookupsWithinDecision(t *testing.T) {
	store, pods := kvReaderFixture()
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	lookup := func(c *cache.Store, pods []*v1.Pod) *cache.RoutingPods {
		return NewKVReader(ctx, c, pods, time.Now(), time.Minute).shared
	}

	require.NotSame(t, lookup(store, pods), lookup(store, pods), "outside a decision")

	ctx.StartRunningRequestsSnapshot()
	first := lookup(store, pods)
	require.Same(t, first, lookup(store, pods))
	require.Same(t, first, lookup(store, append([]*v1.Pod(nil), pods...)), "same pods in another slice")

	reordered := []*v1.Pod{pods[1], pods[0], pods[2], pods[3], pods[4]}
	kv := NewKVReader(ctx, store, reordered, time.Now(), time.Minute)
	require.NotSame(t, first, kv.shared)
	value, ok, _ := kv.GPU(0)
	require.True(t, ok)
	require.Equal(t, 0.3, value, "pod 0 is now gpu-and-cpu")

	first = lookup(store, pods)
	require.NotSame(t, first, lookup(store, pods[:2]), "a subset")
	other, _ := kvReaderFixture()
	first = lookup(store, pods)
	require.NotSame(t, first, lookup(other, pods), "another store")
	first = lookup(store, pods)
	ctx.Model = "m2"
	require.NotSame(t, first, lookup(store, pods), "another model")
	ctx.Model = "m1"

	first = lookup(store, pods)
	ctx.StopRunningRequestsSnapshot()
	require.Nil(t, ctx.PodLookup())
	ctx.StartRunningRequestsSnapshot()
	require.NotSame(t, first, lookup(store, pods), "the next decision")
}

// Readers still resolving when a decision ends must not bring its lookup back, in particular
// into the retry that starts next.
func TestResolvePodsDoesNotOutliveDecision(t *testing.T) {
	store, pods := kvReaderFixture()
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	for i := 0; i < 500; i++ {
		ctx.StartRunningRequestsSnapshot()
		var wg sync.WaitGroup
		started := make(chan struct{}, 8)
		for g := 0; g < cap(started); g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				started <- struct{}{}
				if !ResolvePods(ctx, store, pods).ResolvedFor(store, pods, "m1") {
					t.Error("a reader got a lookup for other pods")
				}
			}()
		}
		<-started
		ctx.StopRunningRequestsSnapshot()
		wg.Wait()
		require.Nil(t, ctx.PodLookup(), "decision %d", i)
	}
}
