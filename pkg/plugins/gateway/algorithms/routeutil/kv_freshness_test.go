/*
Copyright 2025 The Aibrix Team.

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
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

type recordReader struct {
	cache.Cache
	record cache.MetricRecord
	err    error
}

func (r recordReader) GetMetricRecordByPod(_, _, _ string) (cache.MetricRecord, error) {
	return r.record, r.err
}
func (r recordReader) GetMetricRecordByPodModel(_, _, _, _ string) (cache.MetricRecord, error) {
	return r.record, r.err
}

func TestReadKVUsageDiagnostics(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	flags := flag.NewFlagSet("freshness", flag.ContinueOnError)
	klog.InitFlags(flags)
	require.NoError(t, flags.Set("v", "4"))
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	now := time.Now()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}}
	valid := cache.MetricRecord{Value: &metrics.SimpleMetricValue{Value: 0.2}, Timestamp: now}
	for _, tc := range []struct {
		name, metric, label, reason string
		record                      cache.MetricRecord
		err                         error
		want                        bool
	}{
		{"stale", metrics.KVCacheUsagePerc, "gpu", "stale", cache.MetricRecord{Value: valid.Value, Timestamp: now.Add(-2 * time.Second)}, nil, false},
		{"missing GPU", metrics.KVCacheUsagePerc, "gpu", "missing", cache.MetricRecord{}, &cache.MetricNotFoundError{}, false},
		{"invalid", metrics.CPUCacheUsagePerc, "cpu", "invalid", cache.MetricRecord{}, nil, false},
		{"lookup error", metrics.CPUCacheUsagePerc, "cpu", "lookup_error", cache.MetricRecord{}, errors.New("cache unavailable"), false},
		{"missing CPU is optional", metrics.CPUCacheUsagePerc, "cpu", "missing", cache.MetricRecord{}, &cache.MetricNotFoundError{}, true},
		{"fresh", metrics.KVCacheUsagePerc, "gpu", "stale", valid, nil, true},
		{"custom label bounded", "user-supplied-name", "other", "invalid", cache.MetricRecord{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			counter := kvMetricRejections.WithLabelValues(tc.reason, tc.label)
			before := testutil.ToFloat64(counter)
			_, ok, _ := ReadKVUsage(recordReader{record: tc.record, err: tc.err}, pod, "model", tc.metric, now, time.Second)
			require.Equal(t, tc.want, ok)
			klog.Flush()
			if tc.want {
				require.Equal(t, before, testutil.ToFloat64(counter))
				require.Empty(t, logs.String())
			} else {
				require.Equal(t, before+1, testutil.ToFloat64(counter))
				for _, field := range []string{"ns/p", tc.metric, tc.reason, "age=", "threshold="} {
					require.Contains(t, logs.String(), field)
				}
			}
		})
	}
}

func TestReadKVUsageWarnsOnceForLegacyAdapter(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	legacyKVCacheWarning = sync.Once{}
	defer func() { legacyKVCacheWarning = sync.Once{} }()
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	klog.SetOutputBySeverity("WARNING", &logs)
	valueOnly := struct{ cache.Cache }{cache.NewForTest()}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "ns"}}
	for i := 0; i < 2; i++ {
		ReadKVUsage(valueOnly, pod, "model", metrics.KVCacheUsagePerc, time.Now(), time.Second)
	}
	klog.Flush()
	require.Equal(t, 1, strings.Count(logs.String(), "does not implement MetricRecordCache"))
}

func BenchmarkReadKVUsageStale(b *testing.B) {
	now := time.Now()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}}
	var reader cache.Cache = recordReader{record: cache.MetricRecord{Value: &metrics.SimpleMetricValue{Value: 0.9}, Timestamp: now.Add(-2 * time.Second)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ReadKVUsage(reader, pod, "model", metrics.KVCacheUsagePerc, now, time.Second)
	}
}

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

	for _, tc := range []struct {
		name      string
		model     string
		baseModel string
	}{
		{"base", "m1", ""},
		{"lora", "m1-lora", "m1"},
	} {
		ctx.Model = tc.model
		ctx.BaseModel = tc.baseModel
		for name, now := range map[string]time.Time{"fresh": time.Now(), "stale": time.Now().Add(time.Hour)} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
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

	ctx.Model = "m1-lora"
	ctx.BaseModel = "m1"
	loraLookup := lookup(store, pods)
	require.Same(t, first, loraLookup, "LoRA request resolves against the base metric model")
	require.Same(t, loraLookup, lookup(store, pods), "LoRA request reuses its cached lookup across stages")
	ctx.BaseModel = "m2"
	require.NotSame(t, loraLookup, lookup(store, pods), "different base model")
	ctx.Model = "m1"
	ctx.BaseModel = ""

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
