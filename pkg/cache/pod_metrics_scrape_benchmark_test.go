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
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// BenchmarkPodMetricsScrape runs one metrics worker scrape of a vLLM v1 /metrics
// response, which the gateway repeats for every ready pod on each refresh.
func BenchmarkPodMetricsScrape(b *testing.B) {
	payload, err := os.ReadFile("../metrics/testdata/vllm_metrics.txt")
	require.NoError(b, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(b, err)

	pod := newReadyMetricsPod("bench", "uid-bench")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	scrape := func() {
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: pod}
		close(jobs)
		c.worker(jobs)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scrape()
	}
}

// BenchmarkUpdatePodMetricsSaturated runs one tick of the scrape dispatcher
// (updatePodMetrics) over 1000 ready pods with a zero-capacity job queue, so
// every pod hits the "pool saturated" skip path every tick -- the regime a
// cluster with more pods than the worker pool can keep up with is in on most
// ticks (see AIBRIX_POD_METRICS_WORKER_COUNT, AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS).
func BenchmarkUpdatePodMetricsSaturated(b *testing.B) {
	const numPods = 1000
	c := NewForTest()
	c.podMetricsJobs = make(chan podMetricsJob) // zero-capacity: every send is dropped, never blocks
	for i := 0; i < numPods; i++ {
		pod := newReadyMetricsPod(fmt.Sprintf("bench-pod-%d", i), fmt.Sprintf("uid-bench-%d", i))
		c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.updatePodMetrics()
	}
}
