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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
)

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
