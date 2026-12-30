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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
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

// A scrape whose families are unchanged since the pod's last one still stores the pod's
// metrics, and a family that changed reaches them.
func TestWorkerStoresUnchangedAndChangedFamiliesOfAPod(t *testing.T) {
	const first = `# HELP vllm:num_requests_running Number of requests in model execution batches.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{model_name="m"} 3
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="m"} 1
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{le="0.1",model_name="m"} 1
vllm:time_to_first_token_seconds_bucket{le="+Inf",model_name="m"} 2
vllm:time_to_first_token_seconds_sum{model_name="m"} 0.3
vllm:time_to_first_token_seconds_count{model_name="m"} 2
# TYPE vllm:e2e_request_latency_seconds histogram
vllm:e2e_request_latency_seconds_bucket{le="1",model_name="m"} 4
vllm:e2e_request_latency_seconds_bucket{le="+Inf",model_name="m"} 5
vllm:e2e_request_latency_seconds_sum{model_name="m"} 6.5
vllm:e2e_request_latency_seconds_count{model_name="m"} 5
`
	// The gauge num_requests_running and the histogram time_to_first_token_seconds change.
	changed := strings.NewReplacer(
		`vllm:num_requests_running{model_name="m"} 3`, `vllm:num_requests_running{model_name="m"} 5`,
		`vllm:time_to_first_token_seconds_bucket{le="0.1",model_name="m"} 1`,
		`vllm:time_to_first_token_seconds_bucket{le="0.1",model_name="m"} 2`,
		`vllm:time_to_first_token_seconds_bucket{le="+Inf",model_name="m"} 2`,
		`vllm:time_to_first_token_seconds_bucket{le="+Inf",model_name="m"} 4`,
		`vllm:time_to_first_token_seconds_sum{model_name="m"} 0.3`, `vllm:time_to_first_token_seconds_sum{model_name="m"} 0.9`,
		`vllm:time_to_first_token_seconds_count{model_name="m"} 2`, `vllm:time_to_first_token_seconds_count{model_name="m"} 4`,
	).Replace(first)
	require.NotEqual(t, first, changed)

	labels := map[string]string{"model_name": "m"}
	firstValues := map[string]metrics.MetricValue{
		"m/num_requests_running": &metrics.SimpleMetricValue{Value: 3, Labels: labels},
		"m/num_requests_waiting": &metrics.SimpleMetricValue{Value: 1, Labels: labels},
		"m/time_to_first_token_seconds": &metrics.HistogramMetricValue{
			Sum: 0.3, Count: 2, Buckets: map[string]float64{"0.100000": 1, "+Inf": 2}, Labels: labels},
		"m/e2e_request_latency_seconds": &metrics.HistogramMetricValue{
			Sum: 6.5, Count: 5, Buckets: map[string]float64{"1.000000": 4, "+Inf": 5}, Labels: labels},
	}
	changedValues := map[string]metrics.MetricValue{
		"m/num_requests_running": &metrics.SimpleMetricValue{Value: 5, Labels: labels},
		"m/num_requests_waiting": &metrics.SimpleMetricValue{Value: 1, Labels: labels},
		"m/time_to_first_token_seconds": &metrics.HistogramMetricValue{
			Sum: 0.9, Count: 4, Buckets: map[string]float64{"0.100000": 2, "+Inf": 4}, Labels: labels},
		"m/e2e_request_latency_seconds": &metrics.HistogramMetricValue{
			Sum: 6.5, Count: 5, Buckets: map[string]float64{"1.000000": 4, "+Inf": 5}, Labels: labels},
	}

	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	pod := newReadyMetricsPod("pod", "uid-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)

	for _, step := range []struct {
		name string
		body string
		want map[string]metrics.MetricValue
	}{
		{"first body", first, firstValues},
		{"the same body again", first, firstValues},
		{"one gauge and one histogram changed", changed, changedValues},
		{"the first body again", first, firstValues},
	} {
		body.Store(step.body)
		start := time.Now()
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: pod}
		close(jobs)
		c.worker(jobs)

		got := map[string]metrics.MetricValue{}
		pod.ModelMetrics.Range(func(key string, record MetricRecord) bool {
			require.False(t, record.Timestamp.Before(start), "%s: %s is not stored again", step.name, key)
			got[key] = record.Value
			return true
		})
		require.Equal(t, step.want, got, step.name)
	}
}

// A scrape in flight when its pod is deleted or replaced leaves nothing kept for the old object,
// and the object that replaces it starts with an empty cache of its own.
func TestWorkerScrapeInFlightWhenPodIsDeletedOrReplaced(t *testing.T) {
	const first = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{model_name="m"} 3
`
	const second = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{model_name="m"} 4
`
	for _, replace := range []bool{false, true} {
		name := "deleted"
		if replace {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			var body atomic.Value
			var hold atomic.Bool
			arrived, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hold.Load() {
					arrived <- struct{}{}
					<-release
				}
				_, _ = w.Write([]byte(body.Load().(string)))
			}))
			defer server.Close()
			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
			pod := newReadyMetricsPod("pod", "uid-pod")
			pod.Status.PodIP = "127.0.0.1"
			pod.Labels[MetricPortLabel] = port
			key := utils.GeneratePodKey(pod.Namespace, pod.Name)
			c.metaPods.Store(key, pod)
			scrape := func(pod *Pod) {
				jobs := make(chan podMetricsJob, 1)
				jobs <- podMetricsJob{Pod: pod}
				close(jobs)
				c.worker(jobs)
			}

			body.Store(first)
			scrape(pod)
			require.True(t, pod.scrapeCache.HasKeptScrape())

			body.Store(second)
			hold.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				scrape(pod)
			}()
			select {
			case <-arrived:
			case <-done:
				t.Fatal("the scrape ended before it reached the server")
			}
			if replace {
				updated := pod.DeepCopy()
				updated.ResourceVersion = "2"
				c.updatePod(pod.Pod, updated)
			} else {
				c.deletePod(pod.Pod)
			}
			hold.Store(false)
			close(release)
			<-done
			require.False(t, pod.scrapeCache.HasKeptScrape())

			if replace {
				current, ok := c.metaPods.Load(key)
				require.True(t, ok)
				require.NotSame(t, pod, current)
				require.False(t, current.scrapeCache.HasKeptScrape())
				scrape(current)
				require.True(t, current.scrapeCache.HasKeptScrape())
			}
		})
	}
}

// startMetricCollectionForTest runs the bounded pod metrics queue and its workers.
// Stop collection before closing the HTTP server so queued scrapes can finish.
func startMetricCollectionForTest(port, prefix string, count, workerCount, queueSize int) (*Store, []*Pod, func()) {
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher(), podMetricsJobs: make(chan podMetricsJob, queueSize)}
	pods := make([]*Pod, count)
	for i := range pods {
		name := fmt.Sprintf("%s-%d", prefix, i)
		pod := newReadyMetricsPod(name, name)
		pod.Status.PodIP = "127.0.0.1"
		pod.Labels[MetricPortLabel] = port
		c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
		pods[i] = pod
	}
	var workers sync.WaitGroup
	for range workerCount {
		workers.Add(1)
		go func() { defer workers.Done(); c.worker(c.podMetricsJobs) }()
	}
	stop := make(chan struct{})
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		ticker := time.NewTicker(podMetricRefreshInterval)
		defer ticker.Stop()
		c.updatePodMetrics()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				c.updatePodMetrics()
			}
		}
	}()
	return c, pods, func() {
		close(stop)
		<-producerDone
		close(c.podMetricsJobs)
		workers.Wait()
	}
}

// Opt-in collection experiment, not a serving or Kubernetes benchmark. Uses
// the actual bounded queue, scheduler and HTTP workers against a fake engine.
// Run alone with AIBRIX_TEST_METRIC_FRESHNESS_SCALE=1 and -parallel 9.
func TestMetricFreshnessCollectionScale(t *testing.T) {
	if os.Getenv("AIBRIX_TEST_METRIC_FRESHNESS_SCALE") != "1" {
		t.Skip("opt-in collection scale experiment")
	}
	const workerCount, queueSize = 10, 100
	require.Equal(t, time.Second, podMetricRefreshInterval, "run with default refresh interval")
	require.Equal(t, 5*time.Second, podMetricsFetchTimeout, "run with default fetch timeout")
	require.Equal(t, 6*time.Second, RoutingMetricStaleThreshold(), "run with default freshness threshold")
	for _, count := range []int{1000, 3000, 5000} {
		for _, latency := range []time.Duration{20 * time.Millisecond, 50 * time.Millisecond, 200 * time.Millisecond} {
			t.Run(fmt.Sprintf("pods%d_latency%dms", count, latency/time.Millisecond), func(t *testing.T) {
				t.Parallel()
				var completed atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(latency)
					fmt.Fprint(w, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc{model_name=\"model\"} 0.1\n")
					completed.Add(1)
				}))
				defer server.Close()
				_, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(t, err)
				prefix := fmt.Sprintf("scale-%d-%d", count, latency/time.Millisecond)
				c, pods, stop := startMetricCollectionForTest(port, prefix, count, workerCount, queueSize)
				defer stop()
				// Two ideal collection cycles for warmup, followed by at least
				// one ideal cycle of observations. Bounded windows do not prove
				// convergence; report halves separately to expose drift.
				idealCycle := time.Duration(count) * latency / workerCount
				warmup := max(10*time.Second, 2*idealCycle)
				observe := max(10*time.Second, idealCycle)
				time.Sleep(warmup)
				before := completed.Load()
				previous := make([]bool, count)
				var missing, stale, flips [2]int64
				var samples [2]int64
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				start := time.Now()
				ticks := int(observe / time.Second)
				for sample := 0; sample < ticks; sample++ {
					now := <-ticker.C
					half := 0
					if sample >= ticks/2 {
						half = 1
					}
					for i, pod := range pods {
						record, e := c.GetMetricRecordByPodModel(pod.Name, pod.Namespace, "model", metrics.KVCacheUsagePerc)
						fresh := e == nil && now.Sub(record.Timestamp) <= RoutingMetricStaleThreshold()
						if e != nil {
							missing[half]++
						} else if !fresh {
							stale[half]++
						}
						if sample > 0 && fresh != previous[i] {
							flips[half]++
						}
						previous[i] = fresh
						samples[half]++
					}
				}
				elapsed := time.Since(start).Seconds()
				t.Logf("collection pods=%d latency=%s workers=%d queue=%d refresh=%s threshold=%s warmup=%s observe=%.2fs completed_per_s=%.2f", count, latency, workerCount, queueSize, podMetricRefreshInterval, RoutingMetricStaleThreshold(), warmup, elapsed, float64(completed.Load()-before)/elapsed)
				for half := range 2 {
					t.Logf("half=%d missing=%.4f stale=%.4f unscorable=%.4f eligibility_flips_per_pod_sample=%.4f samples=%d", half+1, float64(missing[half])/float64(samples[half]), float64(stale[half])/float64(samples[half]), float64(missing[half]+stale[half])/float64(samples[half]), float64(flips[half])/float64(samples[half]), samples[half])
				}
				require.Greater(t, completed.Load(), int64(0), "HTTP collection must actually run")
			})
		}
	}
}
