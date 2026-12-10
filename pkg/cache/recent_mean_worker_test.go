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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
)

// vllmHistogramPage renders one vLLM-style cumulative histogram of name with the given
// totals, as an engine serves it on /metrics.
func vllmHistogramPage(name, model string, sum, count float64) string {
	return fmt.Sprintf("# TYPE vllm:%[1]s histogram\n"+
		"vllm:%[1]s_bucket{model_name=%[2]q,le=\"1.0\"} %[4]g\n"+
		"vllm:%[1]s_bucket{model_name=%[2]q,le=\"+Inf\"} %[4]g\n"+
		"vllm:%[1]s_sum{model_name=%[2]q} %[3]g\n"+
		"vllm:%[1]s_count{model_name=%[2]q} %[4]g\n", name, model, sum, count)
}

// The scrape worker is what feeds the routers their recent mean: if it stops calling
// updateRecentMean, or leaves a histogram out of recentMeanHistograms, the routers go
// back to the lifetime mean without any other test noticing.
func TestWorkerStoresRecentMeanOfLatencyHistograms(t *testing.T) {
	const model = "m"
	// The pod served 100,000 requests at 0.05 s, and in the last minute 300 more at 2 s.
	const lifetimeSum, lifetimeCount = 100000*0.05 + 300*2, 100300

	histograms := []string{
		metrics.RequestQueueTimeSeconds,
		metrics.RequestPrefillTimeSeconds,
		metrics.RequestDecodeTimeSeconds,
		metrics.RequestInferenceTimeSeconds,
		metrics.TimeToFirstTokenSeconds,
		metrics.TimePerOutputTokenSeconds,
		metrics.InterTokenLatencySeconds,
		metrics.RequestTimePerOutputTokenSeconds,
		metrics.RequestPromptTokens,
		metrics.RequestGenerationTokens,
	}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range histograms {
			_, _ = fmt.Fprint(w, vllmHistogramPage(name, model, lifetimeSum, lifetimeCount))
		}
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-pod", "uid-worker-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	purgeRateHistory(t, pod)
	for _, name := range histograms {
		// The previous scrape, a minute ago, had seen only the fast requests.
		seedMean1m(pod, model, name, 100000*0.05, 100000, time.Minute)
	}

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() { c.deletePodGaugeMetrics(pod) })
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	for _, name := range histograms {
		stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(name)))
		require.True(t, ok, "%s: the worker must store its recent mean", name)
		require.InDelta(t, 2.0, stored.Value.GetSimpleValue(), 1e-9,
			"%s: recent mean, not the lifetime mean %.4f", name, lifetimeSum/lifetimeCount)
	}
	// RequestTimePerOutputTokenSeconds is cached (with its 1m mean) without being
	// re-exported to gateway /metrics, whereas InterTokenLatencySeconds is exported.
	require.NotNil(t, findMetricsTestSample(t, pod.Pod, model, metrics.InterTokenLatencySeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.RequestTimePerOutputTokenSeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.RequestTimePerOutputTokenSeconds+"_p50"))
}

func TestWorkerStoresPrefixCacheHitRatio1m(t *testing.T) {
	const model = "meta-llama/Llama-3.1-8B-Instruct"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w,
			"# TYPE vllm:prefix_cache_hits_total counter\n"+
				"vllm:prefix_cache_hits_total{model_name=%q} 1300\n"+
				"# TYPE vllm:prefix_cache_queries_total counter\n"+
				"vllm:prefix_cache_queries_total{model_name=%q} 2400\n",
			model, model)
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-prefix-pod", "uid-worker-prefix-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	purgeRateHistory(t, pod)
	seedPrefixCacheRatio1mAt(pod, model, 1000, 2000, time.Now().Add(-time.Minute))

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() {
		ctx := &types.RoutingContext{Model: model}
		metrics.DeleteEngineMetricFromPrometheus(ctx, pod.Pod, metrics.PrefixCacheHitTotal, map[string]string{"model_name": model})
		metrics.DeleteEngineMetricFromPrometheus(ctx, pod.Pod, metrics.PrefixCacheQueriesTotal, map[string]string{"model_name": model})
	})
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	ratio, ok := RecentPrefixCacheHitRatio(c, pod.Name, pod.Namespace, model)
	require.True(t, ok)
	require.InDelta(t, 0.75, ratio, 1e-9)
}

func TestWorkerDeduplicatesSGLangInterTokenLatency(t *testing.T) {
	const model = "org/sglang-model"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w,
			"# TYPE sglang:inter_token_latency_seconds histogram\n"+
				"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"0.1\"} 110\n"+
				"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"+Inf\"} 110\n"+
				"sglang:inter_token_latency_seconds_sum{model_name=%[1]q} 120\n"+
				"sglang:inter_token_latency_seconds_count{model_name=%[1]q} 110\n",
			model)
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-sglang-pod", "uid-worker-sglang-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	pod.Labels[engineLabel] = metrics.EngineNameSGLang
	purgeRateHistory(t, pod)
	seedMean1m(pod, model, metrics.TimePerOutputTokenSeconds, 100, 100, time.Minute)
	seedMean1m(pod, model, metrics.InterTokenLatencySeconds, 100, 100, time.Minute)

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() { c.deletePodGaugeMetrics(pod) })
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	_, hasTPOT := pod.ModelMetrics.Load(c.getPodModelMetricName(model, metrics.TimePerOutputTokenSeconds))
	_, hasTPOTMean := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(metrics.TimePerOutputTokenSeconds)))
	_, hasITL := pod.ModelMetrics.Load(c.getPodModelMetricName(model, metrics.InterTokenLatencySeconds))
	_, hasITLMean := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(metrics.InterTokenLatencySeconds)))

	require.True(t, hasTPOT, "sglang scrape must retain canonical time_per_output_token_seconds")
	require.True(t, hasTPOTMean, "sglang scrape must compute 1m mean for time_per_output_token_seconds")
	require.False(t, hasITL, "sglang scrape must not duplicate inter_token_latency_seconds")
	require.False(t, hasITLMean, "sglang scrape must not compute duplicate 1m mean for inter_token_latency_seconds")
	require.NotNil(t, findMetricsTestSample(t, pod.Pod, model, metrics.TimePerOutputTokenSeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.InterTokenLatencySeconds))
}
