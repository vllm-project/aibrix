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
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

func TestMetricRecordValueCompatibilityAndPartialUpdate(t *testing.T) {
	c := NewForTest()
	pod := newReadyMetricsPod("p", "uid-a")
	c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	before := time.Unix(1000, 0)
	value := &metrics.SimpleMetricValue{Value: 0.1}
	require.NoError(t, c.updatePodRecordAt(pod, "model", metrics.KVCacheUsagePerc, metrics.PodModelMetricScope, value, before))
	require.NoError(t, c.updatePodRecordAt(pod, "", metrics.GPUBusyTimeRatio, metrics.PodMetricScope, value, before))
	for _, model := range []bool{false, true} {
		var record MetricRecord
		var old metrics.MetricValue
		var err error
		if model {
			record, err = c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
			require.NoError(t, err)
			old, err = c.GetMetricValueByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
		} else {
			record, err = c.GetMetricRecordByPod(pod.Name, pod.Namespace, metrics.GPUBusyTimeRatio)
			require.NoError(t, err)
			old, err = c.GetMetricValueByPod(pod.Name, pod.Namespace, metrics.GPUBusyTimeRatio)
		}
		require.NoError(t, err)
		require.Same(t, value, old)
		require.Same(t, value, record.Value)
		require.Equal(t, before, record.Timestamp)
	}
	later := before.Add(time.Minute)
	c.updatePodMetricsFromTypedResultAt(pod, &metrics.EngineMetricsResult{
		ModelMetrics: map[string]metrics.MetricValue{"model/" + metrics.NumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
		Errors:       []error{errors.New("KV metric absent")},
	}, later)
	retained, err := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
	require.NoError(t, err)
	require.Equal(t, before, retained.Timestamp)
	running, err := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.NumRequestsRunning)
	require.NoError(t, err)
	require.Equal(t, later, running.Timestamp)
	require.NoError(t, c.updatePodRecordAt(pod, "model", metrics.KVCacheUsagePerc, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: 0.9}, later))
	recovered, err := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
	require.NoError(t, err)
	require.Equal(t, later, recovered.Timestamp)
	require.Equal(t, 0.9, recovered.Value.GetSimpleValue())
	_, err = c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.CPUCacheUsagePerc)
	var missing *MetricNotFoundError
	require.ErrorAs(t, err, &missing)
}

func TestMetricRecordWorkerFailureDoesNotRefreshSamples(t *testing.T) {
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"model\"} 1\n")
		default:
			fmt.Fprint(w, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc{model_name=\"model\"} 0.1\n")
		}
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	pod := newReadyMetricsPod("worker", "uid-worker")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	oldTimeout := podMetricsFetchTimeout
	podMetricsFetchTimeout = 100 * time.Millisecond
	t.Cleanup(func() { podMetricsFetchTimeout = oldTimeout })
	scrape := func() {
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: pod}
		close(jobs)
		c.worker(jobs)
	}
	scrape()
	first, err := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
	require.NoError(t, err)
	require.False(t, first.Timestamp.IsZero())
	for _, phase := range []int32{1, 2} {
		mode.Store(phase)
		scrape()
		retained, e := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
		require.NoError(t, e)
		require.Equal(t, first, retained, "phase %d", phase)
	}
	running, err := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.NumRequestsRunning)
	require.NoError(t, err)
	require.GreaterOrEqual(t, running.Timestamp.UnixNano(), first.Timestamp.UnixNano())
}

func TestMetricRecordsDoNotSurvivePodUIDReplacement(t *testing.T) {
	c := NewForTest()
	old := newReadyMetricsPod("p", "old")
	c.addPod(old.Pod)
	key := utils.GeneratePodKey(old.Namespace, old.Name)
	meta, ok := c.metaPods.Load(key)
	require.True(t, ok)
	require.NoError(t, c.updatePodRecord(meta, "model", metrics.KVCacheUsagePerc, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: 0.1}))
	replacement := old.DeepCopy()
	replacement.UID = "new"
	c.updatePod(old.Pod, replacement)
	_, err := c.GetMetricRecordByPodModel(old.Name, old.Namespace, "model", metrics.KVCacheUsagePerc)
	var missing *MetricNotFoundError
	require.ErrorAs(t, err, &missing)
	// A finishing worker for the detached old Pod cannot populate the replacement.
	require.NoError(t, c.updatePodRecord(meta, "model", metrics.KVCacheUsagePerc, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: 0.2}))
	_, err = c.GetMetricRecordByPodModel(old.Name, old.Namespace, "model", metrics.KVCacheUsagePerc)
	require.ErrorAs(t, err, &missing)
}

func TestWorkerCollectsServingSignalsIndependently(t *testing.T) {
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "# TYPE sglang:num_queue_reqs gauge\nsglang:num_queue_reqs{model_name=\"model\"} 2\n")
	}))
	t.Cleanup(native.Close)
	var calls, mode atomic.Int32
	exporter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		case 2:
			fmt.Fprint(w, "# TYPE gen_ai_server_request_running gauge\ngen_ai_server_request_running 4\n")
			return
		case 3:
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `# TYPE gen_ai_server_request_queued gauge
gen_ai_server_request_queued{dp_rank="0",tp_rank="0",priority=""} 3
gen_ai_server_request_queued{dp_rank="0",tp_rank="1",priority=""} 3
gen_ai_server_request_queued{dp_rank="1",tp_rank="2",priority=""} 7
gen_ai_server_request_queued{dp_rank="1",tp_rank="2",priority="1"} 5
# TYPE gen_ai_server_request_running gauge
gen_ai_server_request_running 4
`)
		for _, name := range []string{metrics.ModelServingRequestDurationSeconds, metrics.ModelServingTimeToFirstTokenSeconds, metrics.ModelServingTimePerOutputTokenSeconds} {
			fmt.Fprintf(w, "# TYPE %[1]s histogram\n%[1]s_bucket{le=\"+Inf\"} 2\n%[1]s_sum 0.5\n%[1]s_count 2\n", name)
		}
	}))
	t.Cleanup(exporter.Close)
	_, nativePort, err := net.SplitHostPort(native.Listener.Addr().String())
	require.NoError(t, err)
	_, exporterPort, err := net.SplitHostPort(exporter.Listener.Addr().String())
	require.NoError(t, err)
	pod := newReadyMetricsPod("signals", "uid-signals")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = nativePort
	pod.Labels["model.aibrix.ai/engine"] = metrics.EngineNameSGLang
	c := NewForTest()
	c.addPod(pod.Pod)
	scrape := func() {
		meta, ok := c.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
		require.True(t, ok)
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: meta}
		close(jobs)
		c.worker(jobs)
	}
	get := func(name string) (metrics.MetricValue, error) {
		return c.GetMetricValueByPodModel(pod.Name, pod.Namespace, "model", name)
	}
	scrape()
	require.Zero(t, calls.Load())
	configured := pod.DeepCopy()
	configured.Labels["model.aibrix.ai/serving-signals-port"] = exporterPort
	c.updatePod(pod.Pod, configured)
	scrape()
	require.Zero(t, calls.Load(), "non-gateway caches must not scrape the exporter")
	c.enableServingSignals = true
	scrape()
	require.Equal(t, int32(1), calls.Load())
	queue, err := get(metrics.ModelServingRequestsQueued)
	require.NoError(t, err)
	require.Equal(t, 10.0, queue.GetSimpleValue())
	running, err := get(metrics.ModelServingRequestsRunning)
	require.NoError(t, err)
	require.Equal(t, 4.0, running.GetSimpleValue())
	for _, name := range []string{metrics.ModelServingRequestDurationSeconds, metrics.ModelServingTimeToFirstTokenSeconds, metrics.ModelServingTimePerOutputTokenSeconds} {
		value, err := get(name)
		require.NoError(t, err, name)
		require.Equal(t, 2.0, value.GetHistogramValue().Count, name)
	}
	for _, phase := range []int32{1, 2, 3} {
		mode.Store(phase)
		scrape()
		_, err = get(metrics.ModelServingRequestsQueued)
		require.Error(t, err)
		original, err := get(metrics.NumRequestsWaiting)
		require.NoError(t, err)
		require.Equal(t, 2.0, original.GetSimpleValue())
		mode.Store(0)
		scrape()
		_, err = get(metrics.ModelServingRequestsQueued)
		require.NoError(t, err)
	}
	require.Equal(t, int32(7), calls.Load())
	changedPort := configured.DeepCopy()
	changedPort.Labels["model.aibrix.ai/serving-signals-port"] = "invalid"
	c.updatePod(configured, changedPort)
	scrape()
	require.Equal(t, int32(7), calls.Load())
	_, err = get(metrics.ModelServingRequestsQueued)
	require.Error(t, err)
	c.updatePod(changedPort, configured)
	scrape()
	_, err = get(metrics.ModelServingRequestsQueued)
	require.NoError(t, err)
	unconfigured := configured.DeepCopy()
	delete(unconfigured.Labels, "model.aibrix.ai/serving-signals-port")
	c.updatePod(configured, unconfigured)
	_, err = get(metrics.ModelServingRequestsQueued)
	require.Error(t, err)
	_, err = get(metrics.NumRequestsWaiting)
	require.NoError(t, err)
}

func TestModelAdapterLoadInvalidatesServingSignals(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var scrapes atomic.Int32
	exporter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scrapes.Add(1) == 2 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, "# TYPE gen_ai_server_request_queued gauge\ngen_ai_server_request_queued 7\n"+
			"# TYPE gen_ai_server_request_running gauge\ngen_ai_server_request_running 4\n")
	}))
	t.Cleanup(exporter.Close)
	_, port, err := net.SplitHostPort(exporter.Listener.Addr().String())
	require.NoError(t, err)

	store := NewForTest()
	store.enableServingSignals = true
	pod := newReadyMetricsPod("base-pod", "base-uid")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[constants.ModelLabelServingSignalsPort] = port
	store.addPod(pod.Pod)
	entry, ok := store.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
	require.True(t, ok)
	require.NoError(t, store.updatePodRecord(entry, "model", metrics.NumRequestsWaiting,
		metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: 2}))
	store.scrapeServingSignals(entry)
	for _, name := range []string{metrics.ModelServingRequestsQueued, metrics.ModelServingRequestsRunning} {
		_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", name)
		require.NoError(t, err, name)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		store.scrapeServingSignals(entry)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("second exporter scrape did not start")
	}

	pending := &modelv1alpha1.ModelAdapter{ObjectMeta: metav1.ObjectMeta{Name: "adapter", Namespace: pod.Namespace}}
	loaded := pending.DeepCopy()
	loaded.Status.Instances = []string{pod.Name}
	store.addModelAdapter(pending)
	store.updateModelAdapter(pending, loaded)

	checkEvicted := func(phase string) {
		t.Helper()
		for _, name := range []string{metrics.ModelServingRequestsQueued, metrics.ModelServingRequestsRunning} {
			_, err := store.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", name)
			var missing *MetricNotFoundError
			assert.ErrorAs(t, err, &missing, "%s: %s", phase, name)
		}
	}
	checkEvicted("after registering the adapter")
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("exporter scrape did not complete")
	}
	checkEvicted("after the in-flight scrape finished")
	native, err := store.GetMetricValueByPodModel(pod.Name, pod.Namespace, "model", metrics.NumRequestsWaiting)
	require.NoError(t, err)
	require.Equal(t, 2.0, native.GetSimpleValue())
}

func TestRoutingMetricStaleThreshold(t *testing.T) {
	oldRefresh, oldTimeout := podMetricRefreshInterval, podMetricsFetchTimeout
	t.Cleanup(func() { podMetricRefreshInterval, podMetricsFetchTimeout = oldRefresh, oldTimeout })
	for _, tc := range []struct {
		name             string
		refresh, timeout time.Duration
		override         string
		want             time.Duration
	}{
		{"defaults", time.Second, 5 * time.Second, "", 6 * time.Second},
		{"refresh dominates", 3 * time.Second, time.Second, "", 9 * time.Second},
		{"timeout dominates", time.Second, 10 * time.Second, "", 11 * time.Second},
		{"floor", 50 * time.Millisecond, time.Second, "", 5 * time.Second},
		{"override", time.Second, 5 * time.Second, "15000", 15 * time.Second},
		{"short override remains honored", time.Second, 5 * time.Second, "500", 500 * time.Millisecond},
		{"zero", time.Second, 5 * time.Second, "0", 6 * time.Second},
		{"negative", time.Second, 5 * time.Second, "-1", 6 * time.Second},
		{"malformed", time.Second, 5 * time.Second, "bad", 6 * time.Second},
		{"overflow", time.Second, 5 * time.Second, "9223372036854775807", 6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			podMetricRefreshInterval, podMetricsFetchTimeout = tc.refresh, tc.timeout
			t.Setenv("AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS", tc.override)
			require.Equal(t, tc.want, loadRoutingMetricStaleThreshold())
		})
	}
}

func TestGlobalCacheProvidesMetricRecords(t *testing.T) {
	previous := store
	t.Cleanup(func() { store = previous })
	initialized := InitForTest()
	got, err := Get()
	require.NoError(t, err)
	records, ok := got.(MetricRecordCache)
	require.True(t, ok)
	require.Same(t, initialized, records)
}

// MetricRecordWorkerForTest exposes the real collector only to external-package
// integration tests, so they can run a router without a cache import cycle.
func MetricRecordWorkerForTest(port string) (*Store, *v1.Pod, func()) {
	pod := newReadyMetricsPod("worker-router", "uid-worker-router")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	c := NewWithPodsForTest([]*v1.Pod{pod.Pod}, "model")
	meta, _ := c.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name))
	return c, pod.Pod, func() {
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: meta}
		close(jobs)
		c.worker(jobs)
	}
}

func TestShortFreshnessThresholdWarns(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutputBySeverity("WARNING", &logs)
	t.Setenv("AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS", "500")
	require.Equal(t, 500*time.Millisecond, loadRoutingMetricStaleThreshold())
	klog.Flush()
	require.Contains(t, logs.String(), "below recommended")
}
