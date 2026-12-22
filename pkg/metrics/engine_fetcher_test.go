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

package metrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Match the model path reported by Omni when the engine is started with local weights.
const omniRequestGauges = `# TYPE vllm_omni:num_requests_running gauge
vllm_omni:num_requests_running{model_name="/models/Wan"} 1
# TYPE vllm_omni:num_requests_waiting gauge
vllm_omni:num_requests_waiting{model_name="/models/Wan"} 4
`

func TestEngineMetricsFetcher_VLLMOmniRequestGauges(t *testing.T) {
	const vllmRunning = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{model_name="/models/Wan"} 0
`
	const vllmWaiting = `# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="/models/Wan"} 2
`
	const omniWaitingZero = `# TYPE vllm_omni:num_requests_waiting gauge
vllm_omni:num_requests_waiting{model_name="/models/Wan"} 0
`
	tests := []struct {
		name, engine, payload string
		want                  map[string]float64
	}{
		{"explicit Omni", "vllm-omni", omniRequestGauges, map[string]float64{NumRequestsRunning: 1, NumRequestsWaiting: 4}},
		{"default vLLM reads Omni-only scrape", EngineNameVLLM, omniRequestGauges, map[string]float64{NumRequestsRunning: 1, NumRequestsWaiting: 4}},
		{"default vLLM prefers Omni when both families are present", EngineNameVLLM, vllmRunning + vllmWaiting + omniRequestGauges, map[string]float64{NumRequestsRunning: 1, NumRequestsWaiting: 4}},
		{"explicit Omni prefers pipeline metrics", "vllm-omni", vllmRunning + vllmWaiting + omniRequestGauges, map[string]float64{NumRequestsRunning: 1, NumRequestsWaiting: 4}},
		{"default vLLM resolves each family separately and keeps an Omni zero", EngineNameVLLM, vllmRunning + vllmWaiting + omniWaitingZero, map[string]float64{NumRequestsRunning: 0, NumRequestsWaiting: 0}},
		{"Omni header alone falls back to vLLM", EngineNameVLLM, vllmRunning + vllmWaiting + "# TYPE vllm_omni:num_requests_waiting gauge\n", map[string]float64{NumRequestsRunning: 0, NumRequestsWaiting: 2}},
		{"vLLM-only scrape keeps vLLM samples", EngineNameVLLM, vllmRunning + vllmWaiting, map[string]float64{NumRequestsRunning: 0, NumRequestsWaiting: 2}},
		{"both request families missing", EngineNameVLLM, "process_start_time_seconds 42\n", nil},
		{"explicit Omni does not read vLLM", "vllm-omni", vllmRunning + vllmWaiting, nil},
		{"SGLang does not read Omni", EngineNameSGLang, omniRequestGauges, nil},
	}
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})
	requested := []string{NumRequestsRunning, NumRequestsWaiting}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := setupMockServer(tc.payload, http.StatusOK, 0)
			defer server.Close()
			endpoint := strings.TrimPrefix(server.URL, "http://")

			bulk, err := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, tc.engine, "omni-pod", requested)
			require.NoError(t, err)
			assert.Len(t, bulk.ModelMetrics, len(tc.want))
			assert.Len(t, bulk.Errors, len(requested)-len(tc.want))

			for _, metric := range requested {
				single, err := fetcher.FetchTypedMetric(context.Background(), endpoint, tc.engine, "omni-pod", metric)
				batch := bulk.ModelMetrics["/models/Wan/"+metric]
				want, present := tc.want[metric]
				if !present {
					assert.Error(t, err, metric)
					assert.Nil(t, batch, metric)
					continue
				}
				if assert.NoError(t, err, metric) {
					assert.Equal(t, want, single.GetSimpleValue(), metric)
				}
				if assert.NotNil(t, batch, metric) {
					assert.Equal(t, want, batch.GetSimpleValue(), metric)
				}
			}
		})
	}
}

func TestEngineMetricsFetcher_VLLMOmniBulkKeepsOmniFamilies(t *testing.T) {
	payload := omniRequestGauges + "# TYPE unrelated gauge\nunrelated not-a-number\n"
	server := setupMockServer(payload, http.StatusOK, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})

	for _, engine := range []string{EngineNameVLLM, "vllm-omni"} {
		result, err := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, engine, "omni-pod", []string{NumRequestsWaiting})
		require.NoError(t, err)
		require.Empty(t, result.Errors)
		require.Contains(t, result.ModelMetrics, "/models/Wan/"+NumRequestsWaiting)
		assert.Equal(t, 4.0, result.ModelMetrics["/models/Wan/"+NumRequestsWaiting].GetSimpleValue())
	}
}

func TestEngineMetricsFetcher_ModelClaimIncludesSupportedPodMetricsOnly(t *testing.T) {
	server := setupMockServer(`# TYPE http_requests_total counter
http_requests_total{method="GET",status="2xx",handler="/v1/models"} 3
# TYPE http_request_duration_seconds histogram
http_request_duration_seconds_bucket{le="+Inf"} 3
http_request_duration_seconds_sum 0.6
http_request_duration_seconds_count 3
`, http.StatusOK, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")

	result, err := NewEngineMetricsFetcher().FetchModelTypedMetrics(
		context.Background(), endpoint, EngineNameVLLM, "claim-pod", "model-a", []string{HTTPRequestTotal, HTTPRequestDurationSeconds})
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	require.Len(t, result.Metrics, 1)
	require.Contains(t, result.Metrics, HTTPRequestTotal)
	assert.Equal(t, 3.0, result.Metrics[HTTPRequestTotal].GetSimpleValue())
	assert.Empty(t, result.Metrics[HTTPRequestTotal].GetLabelValues())
	assert.Empty(t, result.ModelMetrics)
}

func TestEngineMetricsFetcher_VLLMOmniPreferenceDoesNotApplyToModelClaim(t *testing.T) {
	server := setupMockServer(omniRequestGauges, http.StatusOK, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})

	result, err := fetcher.FetchModelTypedMetrics(context.Background(), endpoint, EngineNameVLLM, "claim-pod", "/models/Wan", []string{NumRequestsWaiting})
	require.NoError(t, err)
	assert.Equal(t, EngineNameVLLM, result.EngineType)
	assert.Empty(t, result.ModelMetrics)
	require.Len(t, result.Errors, 1)
	assert.ErrorContains(t, result.Errors[0], "vllm:num_requests_waiting")
}

func TestEngineMetricsFetcher_VLLMOmniNilFamilyIsMissing(t *testing.T) {
	const primary = "vllm:num_requests_waiting"
	fetcher := NewEngineMetricsFetcher()
	families := map[string]*dto.MetricFamily{primary: nil}
	metric := Metrics[NumRequestsWaiting]

	require.NotPanics(t, func() {
		_, err := fetcher.parseMetricFromFamily(families, primary, EngineNameVLLM, metric)
		assert.ErrorContains(t, err, "not found")
	})
	require.NotPanics(t, func() {
		_, err := fetcher.parseModelMetricsFromFamily(families, primary, metric, "")
		assert.ErrorContains(t, err, "not found")
	})
}

// Mock Prometheus metrics response
const mockVllmMetrics = `# HELP vllm_num_requests_running Number of requests currently running on GPU.
# TYPE vllm_num_requests_running gauge
vllm_num_requests_running{model_name="meta-llama/Llama-2-7b-chat-hf"} 2.0
# HELP vllm_num_requests_waiting Number of requests waiting to be processed.
# TYPE vllm_num_requests_waiting gauge
vllm_num_requests_waiting{model_name="meta-llama/Llama-2-7b-chat-hf"} 3.0
# HELP vllm_gpu_cache_usage_perc GPU KV-cache usage. 1.0 means 100 percent usage.
# TYPE vllm_gpu_cache_usage_perc gauge
vllm_gpu_cache_usage_perc 0.75
# HELP vllm_time_to_first_token_seconds Histogram of time to first token in seconds.
# TYPE vllm_time_to_first_token_seconds histogram
vllm_time_to_first_token_seconds_bucket{model_name="meta-llama/Llama-2-7b-chat-hf",le="0.001"} 0.0
vllm_time_to_first_token_seconds_bucket{model_name="meta-llama/Llama-2-7b-chat-hf",le="0.005"} 0.0
vllm_time_to_first_token_seconds_bucket{model_name="meta-llama/Llama-2-7b-chat-hf",le="0.01"} 1.0
vllm_time_to_first_token_seconds_bucket{model_name="meta-llama/Llama-2-7b-chat-hf",le="0.025"} 3.0
vllm_time_to_first_token_seconds_bucket{model_name="meta-llama/Llama-2-7b-chat-hf",le="+Inf"} 5.0
vllm_time_to_first_token_seconds_sum{model_name="meta-llama/Llama-2-7b-chat-hf"} 0.15
vllm_time_to_first_token_seconds_count{model_name="meta-llama/Llama-2-7b-chat-hf"} 5.0
`

// mockVllmSleepStateMetrics deliberately lists the "awake" instance last, the
// order a naive Metric[0] read would get wrong: vLLM registers the three
// sleep_state series in "awake", "weights_offloaded", "discard_all" order
// today, but nothing in the Prometheus exposition format guarantees a scrape
// preserves that, and this fixture must not rely on it either. The first
// listed instance (weights_offloaded=1.0) also deliberately differs from the
// correct awake=0.0 answer: a fixture whose first instance happens to share
// the awake series' value would pass even without label filtering.
const mockVllmSleepStateMetrics = `# HELP vllm:engine_sleep_state Engine sleep state.
# TYPE vllm:engine_sleep_state gauge
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="weights_offloaded"} 1.0
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="discard_all"} 0.0
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="awake"} 0.0
`

// mockVllmSleepLevel2Metrics is the same family as mockVllmSleepStateMetrics
// but at sleep level 2 (discard_all=1, awake=0), with discard_all listed
// last. aggregateModelMetric's gauge folding keeps whichever instance a
// scrape lists last; without a label filter in the model-scoped path,
// discard_all=1 folding in last would read as "awake" (1 == awake's own
// truthy encoding) and hide the very state this metric exists to report.
const mockVllmSleepLevel2Metrics = `# HELP vllm:engine_sleep_state Engine sleep state.
# TYPE vllm:engine_sleep_state gauge
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="awake"} 0.0
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="weights_offloaded"} 0.0
vllm:engine_sleep_state{model_name="meta-llama/Llama-2-7b-chat-hf",sleep_state="discard_all"} 1.0
`

const mockSglangMetrics = `# HELP sglang_running_requests Number of running requests.
# TYPE sglang_running_requests gauge
sglang_running_requests{model_name="meta-llama/Llama-2-7b-chat-hf"} 1.0
# HELP sglang_waiting_requests Number of waiting requests.
# TYPE sglang_waiting_requests gauge
sglang_waiting_requests{model_name="meta-llama/Llama-2-7b-chat-hf"} 2.0
# HELP sglang_cache_usage Cache usage percentage.
# TYPE sglang_cache_usage gauge
sglang_cache_usage 0.65
`

const mockVllmMultiModelMetrics = `# HELP vllm_num_requests_running Number of requests currently running on GPU.
# TYPE vllm_num_requests_running gauge
vllm_num_requests_running{model_name="model-a"} 3.0
vllm_num_requests_running{model_name="model-b"} 5.0
# HELP vllm_num_requests_waiting Number of requests waiting to be processed.
# TYPE vllm_num_requests_waiting gauge
vllm_num_requests_waiting{model_name="model-a"} 1.0
vllm_num_requests_waiting{model_name="model-b"} 7.0
`

// mockVllmMultiSeriesPerModelMetrics exposes counter and histogram families that carry several
// instances per model_name, differing only by the non-model finished_reason label. model-a has two
// instances, model-b has one.
const mockVllmMultiSeriesPerModelMetrics = `# HELP vllm_request_success_total Count of successfully processed requests.
# TYPE vllm_request_success_total counter
vllm_request_success_total{model_name="model-a",finished_reason="stop"} 8.0
vllm_request_success_total{model_name="model-a",finished_reason="length"} 4.0
vllm_request_success_total{model_name="model-b",finished_reason="stop"} 1.0
# HELP vllm_e2e_request_latency_seconds End-to-end request latency in seconds.
# TYPE vllm_e2e_request_latency_seconds histogram
vllm_e2e_request_latency_seconds_bucket{model_name="model-a",finished_reason="stop",le="0.5"} 1
vllm_e2e_request_latency_seconds_bucket{model_name="model-a",finished_reason="stop",le="+Inf"} 2
vllm_e2e_request_latency_seconds_sum{model_name="model-a",finished_reason="stop"} 1.5
vllm_e2e_request_latency_seconds_count{model_name="model-a",finished_reason="stop"} 2
vllm_e2e_request_latency_seconds_bucket{model_name="model-a",finished_reason="length",le="0.5"} 0
vllm_e2e_request_latency_seconds_bucket{model_name="model-a",finished_reason="length",le="+Inf"} 3
vllm_e2e_request_latency_seconds_sum{model_name="model-a",finished_reason="length"} 4.5
vllm_e2e_request_latency_seconds_count{model_name="model-a",finished_reason="length"} 3
`

func setupMockServer(metrics string, statusCode int, delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(statusCode)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, metrics)
	}))
}

func setupMockMetrics() {
	// Add test metrics to the global Metrics registry for testing
	Metrics["running_requests"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Gauge},
		EngineMetricsNameMapping: map[string]string{
			"vllm":   "vllm_num_requests_running",
			"sglang": "sglang_running_requests",
		},
		Description: "Number of running requests",
		MetricScope: PodModelMetricScope,
	}

	Metrics["waiting_requests"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Gauge},
		EngineMetricsNameMapping: map[string]string{
			"vllm":   "vllm_num_requests_waiting",
			"sglang": "sglang_waiting_requests",
		},
		Description: "Number of waiting requests",
		MetricScope: PodModelMetricScope,
	}

	Metrics["cache_usage"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Gauge},
		EngineMetricsNameMapping: map[string]string{
			"vllm":   "vllm_gpu_cache_usage_perc",
			"sglang": "sglang_cache_usage",
		},
		Description: "Cache usage percentage",
		MetricScope: PodMetricScope,
	}

	Metrics["time_to_first_token"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Histogram},
		EngineMetricsNameMapping: map[string]string{
			"vllm": "vllm_time_to_first_token_seconds",
		},
		Description: "Time to first token histogram",
		MetricScope: PodModelMetricScope,
	}

	Metrics["request_success"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Counter},
		EngineMetricsNameMapping: map[string]string{
			"vllm": "vllm_request_success_total",
		},
		Description: "Number of successful requests",
		MetricScope: PodModelMetricScope,
	}

	Metrics["e2e_latency"] = Metric{
		MetricSource: PodRawMetrics,
		MetricType:   MetricType{Raw: Histogram},
		EngineMetricsNameMapping: map[string]string{
			"vllm": "vllm_e2e_request_latency_seconds",
		},
		Description: "End-to-end request latency histogram",
		MetricScope: PodModelMetricScope,
	}
}

func TestEngineMetricsFetcherConfig(t *testing.T) {
	t.Run("DefaultConfig", func(t *testing.T) {
		config := DefaultEngineMetricsFetcherConfig()
		assert.Equal(t, 10*time.Second, config.Timeout)
		assert.Equal(t, 3, config.MaxRetries)
		assert.Equal(t, 1*time.Second, config.BaseDelay)
		assert.Equal(t, 15*time.Second, config.MaxDelay)
		assert.True(t, config.InsecureTLS)
	})

	t.Run("CustomConfig", func(t *testing.T) {
		config := EngineMetricsFetcherConfig{
			Timeout:     5 * time.Second,
			MaxRetries:  2,
			BaseDelay:   500 * time.Millisecond,
			MaxDelay:    10 * time.Second,
			InsecureTLS: false,
		}

		fetcher := NewEngineMetricsFetcherWithConfig(config)
		assert.Equal(t, config, fetcher.config)
	})
}

func TestEngineMetricsFetcher_FetchTypedMetric(t *testing.T) {
	setupMockMetrics()

	tests := []struct {
		name          string
		metrics       string
		engineType    string
		metricName    string
		expectedValue float64
		expectedError string
		statusCode    int
	}{
		{
			name:          "FetchVllmRunningRequests",
			metrics:       mockVllmMetrics,
			engineType:    "vllm",
			metricName:    "running_requests",
			expectedValue: 2.0,
			statusCode:    200,
		},
		{
			name:          "FetchSglangRunningRequests",
			metrics:       mockSglangMetrics,
			engineType:    "sglang",
			metricName:    "running_requests",
			expectedValue: 1.0,
			statusCode:    200,
		},
		{
			name:          "FetchVllmCacheUsage",
			metrics:       mockVllmMetrics,
			engineType:    "vllm",
			metricName:    "cache_usage",
			expectedValue: 0.75,
			statusCode:    200,
		},
		{
			name:          "MetricNotFoundInRegistry",
			metrics:       mockVllmMetrics,
			engineType:    "vllm",
			metricName:    "nonexistent_metric",
			expectedError: "metric nonexistent_metric not found in central registry",
			statusCode:    200,
		},
		{
			name:          "MetricNotSupportedForEngine",
			metrics:       mockVllmMetrics,
			engineType:    "unsupported_engine",
			metricName:    "running_requests",
			expectedError: "metric running_requests not supported for engine type unsupported_engine",
			statusCode:    200,
		},
		{
			name:          "HTTPError",
			metrics:       "",
			engineType:    "vllm",
			metricName:    "running_requests",
			expectedError: "after 4 attempts", // Retry logic masks the original error
			statusCode:    500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := setupMockServer(tt.metrics, tt.statusCode, 0)
			defer server.Close()

			endpoint := strings.TrimPrefix(server.URL, "http://")

			fetcher := NewEngineMetricsFetcher()

			ctx := context.Background()
			value, err := fetcher.FetchTypedMetric(ctx, endpoint, tt.engineType, "test-pod", tt.metricName)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				require.NoError(t, err)
				require.NotNil(t, value)
				assert.Equal(t, tt.expectedValue, value.GetSimpleValue())
			}
		})
	}
}

func TestEngineMetricsFetcher_ModelServingSignals(t *testing.T) {
	var exposition strings.Builder
	gauges := []string{"gen_ai_server_request_queued", "gen_ai_server_request_running"}
	for _, name := range gauges {
		fmt.Fprintf(&exposition, "# TYPE %s gauge\n%s{model_name=\"m\"} 3\n", name, name)
	}
	histograms := []string{
		"gen_ai_server_request_duration_seconds",
		"gen_ai_server_time_to_first_token_seconds",
		"gen_ai_server_time_per_output_token_seconds",
	}
	for _, name := range histograms {
		fmt.Fprintf(&exposition, "# TYPE %[1]s histogram\n%[1]s_bucket{model_name=\"m\",le=\"+Inf\"} 2\n%[1]s_sum{model_name=\"m\"} 0.75\n%[1]s_count{model_name=\"m\"} 2\n", name)
	}
	server := setupMockServer(exposition.String(), http.StatusOK, 0)
	t.Cleanup(server.Close)
	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})

	for _, engine := range []string{EngineNameVLLM, EngineNameSGLang} {
		t.Run(engine, func(t *testing.T) {
			for _, name := range gauges {
				value, err := fetcher.FetchTypedMetric(context.Background(), endpoint, engine, "test-pod", name)
				require.NoError(t, err, name)
				assert.Equal(t, 3.0, value.GetSimpleValue(), name)
				assert.Nil(t, value.GetHistogramValue(), name)
			}
			for _, name := range histograms {
				value, err := fetcher.FetchTypedMetric(context.Background(), endpoint, engine, "test-pod", name)
				require.NoError(t, err, name)
				histogram := value.GetHistogramValue()
				require.NotNil(t, histogram, name)
				assert.Equal(t, 2.0, histogram.Count, name)
				assert.Equal(t, 0.75, histogram.Sum, name)
			}
		})
	}
}

func TestEngineMetricsFetcher_SGLangOmniStageGauges(t *testing.T) {
	const queue = "# TYPE sglang:num_queue_reqs gauge\n"
	const running = "# TYPE sglang:num_running_reqs gauge\n"
	const kvCache = "# TYPE sglang:token_usage gauge\n"
	const throughput = "# TYPE sglang:gen_throughput gauge\n"
	const thinker = `{model_name="omni",stage="thinker"}`
	const talker = `{model_name="omni",stage="talker"}`
	const thinkerKV = "sglang:token_usage" + thinker + " 0.8\n"
	const talkerKV = "sglang:token_usage" + talker + " 0.2\n"
	tests := []struct {
		name       string
		metric     string
		exposition string
		want       float64
		wantError  string
	}{
		{
			name:       "queue for one stage",
			metric:     NumRequestsWaiting,
			exposition: queue + "sglang:num_queue_reqs" + thinker + " 4\n",
			want:       4,
		},
		{
			name:       "idle running count",
			metric:     NumRequestsRunning,
			exposition: running + "sglang:num_running_reqs" + thinker + " 0\n",
		},
		{
			name:       "KV cache usage for one stage",
			metric:     KVCacheUsagePerc,
			exposition: kvCache + thinkerKV,
			want:       0.8,
		},
		{
			name:   "KV cache usage is weighted by DP capacity within a stage",
			metric: KVCacheUsagePerc,
			exposition: kvCache +
				"sglang:token_usage{model_name=\"omni\",stage=\"thinker\",dp_rank=\"0\"} 0.5\n" +
				"sglang:token_usage{model_name=\"omni\",stage=\"thinker\",dp_rank=\"1\"} 1\n" +
				"# TYPE sglang:max_total_num_tokens gauge\n" +
				"sglang:max_total_num_tokens{model_name=\"omni\",stage=\"thinker\",dp_rank=\"0\"} 100\n" +
				"sglang:max_total_num_tokens{model_name=\"omni\",stage=\"thinker\",dp_rank=\"1\"} 300\n",
			want: 0.875,
		},
		{
			name:       "generation throughput for one stage",
			metric:     AvgGenerationThroughputToksPerS,
			exposition: throughput + "sglang:gen_throughput" + thinker + " 42\n",
			want:       42,
		},
		{
			name:       "KV cache usage from two stages",
			metric:     KVCacheUsagePerc,
			exposition: kvCache + thinkerKV + talkerKV,
			wantError:  "expected one sglang-omni stage and model",
		},
		{
			name:       "KV cache usage from two stages in reverse order",
			metric:     KVCacheUsagePerc,
			exposition: kvCache + talkerKV + thinkerKV,
			wantError:  "expected one sglang-omni stage and model",
		},
		{
			name:       "native counter does not fall back",
			metric:     RequestSuccessTotal,
			exposition: "# TYPE sglang:num_requests_total counter\nsglang:num_requests_total" + thinker + " 5\n",
			wantError:  "not supported for engine type sglang-omni",
		},
		{
			name:       "normalized gauge does not fall back",
			metric:     ModelServingRequestsQueued,
			exposition: "# TYPE gen_ai_server_request_queued gauge\ngen_ai_server_request_queued" + thinker + " 5\n",
			wantError:  "not supported for engine type sglang-omni",
		},
		{
			name:   "priority total for one stage",
			metric: NumRequestsWaiting,
			exposition: queue +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",priority=\"high\"} 5\n" +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",priority=\"\"} 7\n",
			want: 7,
		},
		{
			name:   "independent DP queues count once across TP ranks",
			metric: NumRequestsWaiting,
			exposition: queue +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",dp_rank=\"0\",tp_rank=\"0\"} 4\n" +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",dp_rank=\"0\",tp_rank=\"1\"} 4\n" +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",dp_rank=\"1\",tp_rank=\"0\"} 3\n",
			want: 7,
		},
		{
			name:   "do not combine the stages of one request",
			metric: NumRequestsWaiting,
			exposition: queue +
				"sglang:num_queue_reqs" + thinker + " 4\n" +
				"sglang:num_queue_reqs" + talker + " 3\n",
			wantError: "expected one sglang-omni stage and model",
		},
		{
			name:       "missing stage label",
			metric:     NumRequestsWaiting,
			exposition: queue + "sglang:num_queue_reqs{model_name=\"omni\"} 2\n",
			wantError:  "expected stage and model_name labels",
		},
		{
			name:       "priority breakdown without total",
			metric:     NumRequestsWaiting,
			exposition: queue + "sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",priority=\"high\"} 2\n",
			wantError:  "missing stage total",
		},
		{
			name:   "multiple scheduler totals for the same stage",
			metric: NumRequestsWaiting,
			exposition: queue +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",replica=\"0\"} 2\n" +
				"sglang:num_queue_reqs{model_name=\"omni\",stage=\"thinker\",replica=\"1\"} 3\n",
			wantError: "multiple stage totals",
		},
		{
			name:       "unexpected counter",
			metric:     NumRequestsWaiting,
			exposition: "# TYPE sglang:num_queue_reqs counter\nsglang:num_queue_reqs" + thinker + " 2\n",
			wantError:  "expected gauge",
		},
		{
			name:       "queue missing",
			metric:     NumRequestsWaiting,
			exposition: running + "sglang:num_running_reqs" + thinker + " 0\n",
			wantError:  "raw metric sglang:num_queue_reqs not found",
		},
		{
			name:       "invalid gauge value",
			metric:     NumRequestsWaiting,
			exposition: queue + "sglang:num_queue_reqs" + thinker + " NaN\n",
			wantError:  "expected finite nonnegative stage total",
		},
	}

	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := setupMockServer(test.exposition, http.StatusOK, 0)
			t.Cleanup(server.Close)
			endpoint := strings.TrimPrefix(server.URL, "http://")

			value, err := fetcher.FetchTypedMetric(context.Background(), endpoint, "sglang-omni", "test-pod", test.metric)
			bulk, bulkErr := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, "sglang-omni", "test-pod", []string{test.metric})
			require.NoError(t, bulkErr)
			assert.Empty(t, bulk.Errors)
			assert.Empty(t, bulk.Metrics)
			assert.Empty(t, bulk.ModelMetrics, "Gateway scrapes must skip native Omni stage gauges")
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, value.GetSimpleValue())
			assert.Equal(t, "thinker", value.GetLabelValues()["stage"])
		})
	}
}

func TestEngineMetricsFetcher_VLLMOmniStageGaugeFallback(t *testing.T) {
	const kv = "# TYPE vllm:kv_cache_usage_perc gauge\n"
	const stage0 = `{model_name="omni",stage="0",replica="0"}`
	const stage1 = `{model_name="omni",stage="1",replica="0"}`
	const replica1 = `{model_name="omni",stage="0",replica="1"}`

	tests := []struct {
		name       string
		metric     string
		exposition string
		want       float64
		wantError  string
	}{
		{
			name:       "KV cache usage for one stage replica",
			metric:     KVCacheUsagePerc,
			exposition: kv + "vllm:kv_cache_usage_perc" + stage0 + " 0.8\n",
			want:       0.8,
		},
		{
			name:   "ambiguous stages",
			metric: KVCacheUsagePerc,
			exposition: kv +
				"vllm:kv_cache_usage_perc" + stage0 + " 0.8\n" +
				"vllm:kv_cache_usage_perc" + stage1 + " 0.2\n",
			wantError: "expected one vllm-omni stage and model",
		},
		{
			name:   "ambiguous replicas",
			metric: KVCacheUsagePerc,
			exposition: kv +
				"vllm:kv_cache_usage_perc" + replica1 + " 0.2\n" +
				"vllm:kv_cache_usage_perc" + stage0 + " 0.8\n",
			wantError: "expected one vllm-omni replica",
		},
		{
			name:       "missing replica label",
			metric:     KVCacheUsagePerc,
			exposition: kv + "vllm:kv_cache_usage_perc{model_name=\"omni\",stage=\"0\"} 0.8\n",
			wantError:  "expected replica label",
		},
		{
			name:   "keep the registered sleep state label filter",
			metric: EngineSleepState,
			exposition: "# TYPE vllm:engine_sleep_state gauge\n" +
				"vllm:engine_sleep_state{model_name=\"omni\",stage=\"0\",replica=\"0\",sleep_state=\"weights_offloaded\"} 1\n" +
				"vllm:engine_sleep_state{model_name=\"omni\",stage=\"0\",replica=\"0\",sleep_state=\"awake\"} 0\n",
		},
		{
			name:       "counter does not fall back",
			metric:     RequestSuccessTotal,
			exposition: "# TYPE vllm:request_success_total counter\nvllm:request_success_total" + stage0 + " 5\n",
			wantError:  "not supported for engine type vllm-omni",
		},
	}

	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := setupMockServer(test.exposition, http.StatusOK, 0)
			t.Cleanup(server.Close)
			endpoint := strings.TrimPrefix(server.URL, "http://")

			value, err := fetcher.FetchTypedMetric(context.Background(), endpoint, "vllm-omni", "test-pod", test.metric)
			bulk, bulkErr := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, "vllm-omni", "test-pod", []string{test.metric})
			require.NoError(t, bulkErr)
			assert.Empty(t, bulk.Errors)
			assert.Empty(t, bulk.Metrics)
			assert.Empty(t, bulk.ModelMetrics, "Gateway scrapes must skip vLLM-Omni stage gauge fallbacks")
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, value.GetSimpleValue())
			assert.Equal(t, "0", value.GetLabelValues()["stage"])
			assert.Equal(t, "0", value.GetLabelValues()["replica"])
		})
	}
}

func TestEngineMetricsFetcher_ModelServingSignalsNilFamily(t *testing.T) {
	name := ModelServingRequestsQueued
	families := map[string]*dto.MetricFamily{name: nil}
	value, err := NewEngineMetricsFetcher().parseMetricFromFamily(families, name, EngineNameSGLang, Metrics[name])
	require.ErrorContains(t, err, "raw metric "+name+" not found")
	assert.Nil(t, value)
}

// TestEngineMetricsFetcher_FetchTypedMetric_SleepStateLabelFilter covers the
// label-filtered read path (RequiredLabelKey/RequiredLabelValue) that
// EngineSleepState relies on: vllm:engine_sleep_state reports three instances
// under the same name, distinguished only by the sleep_state label, and the
// mock fixture lists "awake" last so a Metric[0] read (the previous,
// unfiltered behavior) would return the wrong series.
func TestEngineMetricsFetcher_FetchTypedMetric_SleepStateLabelFilter(t *testing.T) {
	setupMockMetrics()

	server := setupMockServer(mockVllmSleepStateMetrics, 200, 0)
	defer server.Close()

	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcher()

	value, err := fetcher.FetchTypedMetric(context.Background(), endpoint, "vllm", "test-pod", EngineSleepState)
	require.NoError(t, err)
	require.NotNil(t, value)
	assert.Equal(t, 0.0, value.GetSimpleValue(), "must read the awake=0 series, not whichever instance the scrape listed first")
}

// TestEngineMetricsFetcher_FetchAllTypedMetrics_SleepStateLabelFilter covers
// the path the cache worker actually calls for EngineSleepState: it is
// registered as PodModelMetricScope, so FetchAllTypedMetrics dispatches to
// parseModelMetricsFromFamily, not parseMetricFromFamily / FetchTypedMetric
// above. That model-scoped path folds same-named instances per model_name
// with aggregateModelMetric, which for a gauge keeps whichever instance a
// scrape lists last; without RequiredLabelKey filtering there too, the
// backstop this metric feeds stays scrape-order dependent, the exact bug it
// exists to fix (review on #2735).
func TestEngineMetricsFetcher_FetchAllTypedMetrics_SleepStateLabelFilter(t *testing.T) {
	setupMockMetrics()
	fetcher := NewEngineMetricsFetcher()
	ctx := context.Background()
	const key = "meta-llama/Llama-2-7b-chat-hf/engine_sleep_state"

	t.Run("awake listed last, weights_offloaded first", func(t *testing.T) {
		server := setupMockServer(mockVllmSleepStateMetrics, 200, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", []string{EngineSleepState})
		require.NoError(t, err)
		require.Contains(t, result.ModelMetrics, key)
		assert.Equal(t, 0.0, result.ModelMetrics[key].GetSimpleValue(),
			"must read the awake series regardless of which instance the scrape lists last")
	})

	t.Run("sleep level 2, discard_all listed last", func(t *testing.T) {
		server := setupMockServer(mockVllmSleepLevel2Metrics, 200, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", []string{EngineSleepState})
		require.NoError(t, err)
		require.Contains(t, result.ModelMetrics, key)
		assert.Equal(t, 0.0, result.ModelMetrics[key].GetSimpleValue(),
			"discard_all=1 folding in last must not read as awake=1: the engine is asleep at level 2")
	})
}

func TestEngineMetricsFetcher_HTTPCountsAcrossEngines(t *testing.T) {
	server := setupMockServer(`# TYPE http_requests_total counter
http_requests_total{engine="0",method="GET"} 10
http_requests_total{engine="1",method="GET"} 3
http_requests_total{engine="0",method="POST"} 2
`, http.StatusOK, 0)
	defer server.Close()
	fetcher := NewEngineMetricsFetcher()
	ctx := context.Background()
	endpoint := strings.TrimPrefix(server.URL, "http://")

	total, err := fetcher.FetchTypedMetric(ctx, endpoint, EngineNameVLLM, "pod", HTTPRequestTotal)
	require.NoError(t, err)
	require.Equal(t, 15.0, total.GetSimpleValue())
	require.Empty(t, total.GetLabelValues())

	raw, err := fetcher.FetchRawMetric(ctx, server.URL, "external", HTTPRequestTotal)
	require.NoError(t, err)
	require.Equal(t, 13.0, raw.GetSimpleValue())
	require.Equal(t, map[string]string{"method": "GET"}, raw.GetLabelValues())
}

func TestFetchRawMetricDoesNotFoldNegativeHTTPCounts(t *testing.T) {
	server := setupMockServer(`# TYPE http_requests_total counter
http_requests_total{engine="0",method="GET"} 10
http_requests_total{engine="1",method="GET"} -1
`, http.StatusOK, 0)
	defer server.Close()
	raw, err := NewEngineMetricsFetcher().FetchRawMetric(context.Background(), server.URL, "external", HTTPRequestTotal)
	require.NoError(t, err)
	require.Equal(t, 10.0, raw.GetSimpleValue())
	require.Equal(t, "0", raw.GetLabelValues()["engine"])
}

func TestEngineMetricsFetcher_RejectsInvalidHTTPCounts(t *testing.T) {
	for _, tc := range []struct{ first, second string }{
		{"10", "-1"}, {"10", "NaN"}, {"10", "+Inf"}, {"10", "-Inf"}, {"1e308", "1e308"},
	} {
		t.Run(tc.second, func(t *testing.T) {
			server := setupMockServer(fmt.Sprintf(`# TYPE http_requests_total counter
http_requests_total{engine="0",method="GET",handler="/v1/models"} %s
http_requests_total{engine="1",method="GET",handler="/v1/models"} %s
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="model-a"} 4
`, tc.first, tc.second), http.StatusOK, 0)
			defer server.Close()
			result, err := NewEngineMetricsFetcher().FetchAllTypedMetrics(context.Background(),
				strings.TrimPrefix(server.URL, "http://"), EngineNameVLLM, "test-pod", []string{HTTPRequestTotal, NumRequestsWaiting})
			require.NoError(t, err)
			require.Len(t, result.Errors, 1)
			assert.ErrorContains(t, result.Errors[0], HTTPRequestTotal)
			assert.NotContains(t, result.Metrics, HTTPRequestTotal)
			require.Contains(t, result.ModelMetrics, "model-a/"+NumRequestsWaiting)
			assert.Equal(t, 4.0, result.ModelMetrics["model-a/"+NumRequestsWaiting].GetSimpleValue())
		})
	}
}

func TestSumPodCounterRejectsNilFamily(t *testing.T) {
	_, err := sumPodCounter(nil)
	require.EqualError(t, err, "nil metric family")
}

func TestEngineMetricsFetcher_HTTPRequestTotalIsPodWide(t *testing.T) {
	const (
		header = "# TYPE http_requests_total counter\n"
		chat   = `http_requests_total{method="POST",status="2xx",handler="/v1/chat/completions"} `
		failed = `http_requests_total{method="POST",status="5xx",handler="/v1/chat/completions"} 20` + "\n"
		models = `http_requests_total{method="GET",status="2xx",handler="/v1/models"} 500` + "\n"
	)
	var payload atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, payload.Load())
	}))
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second})
	for _, tc := range []struct {
		name, series string
		want         float64
	}{
		{"single", chat + "3\n", 3},
		{"multiple", chat + "1000\n" + failed + models, 1520},
		{"unchanged", chat + "1000\n" + failed + models, 1520},
		{"increased", chat + "1005\n" + failed + models, 1525},
		{"reversed", models + failed + chat + "1000\n", 1520},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload.Store(header + tc.series)
			result, err := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, EngineNameVLLM, "test-pod", []string{HTTPRequestTotal})
			require.NoError(t, err)
			require.Empty(t, result.Errors)
			require.Contains(t, result.Metrics, HTTPRequestTotal)
			assert.Equal(t, tc.want, result.Metrics[HTTPRequestTotal].GetSimpleValue())
			assert.Empty(t, result.Metrics[HTTPRequestTotal].GetLabelValues())
			assert.Empty(t, result.ModelMetrics)
		})
	}
}

func TestEngineMetricsFetcher_MissingHTTPRequestTotalKeepsOtherMetrics(t *testing.T) {
	server := setupMockServer(`# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="model-a"} 4
`, http.StatusOK, 0)
	defer server.Close()

	result, err := NewEngineMetricsFetcher().FetchAllTypedMetrics(
		context.Background(), strings.TrimPrefix(server.URL, "http://"), EngineNameVLLM, "test-pod", []string{HTTPRequestTotal, NumRequestsWaiting})
	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	assert.ErrorContains(t, result.Errors[0], HTTPRequestTotal)
	assert.NotContains(t, result.Metrics, HTTPRequestTotal)
	require.Contains(t, result.ModelMetrics, "model-a/"+NumRequestsWaiting)
	assert.Equal(t, 4.0, result.ModelMetrics["model-a/"+NumRequestsWaiting].GetSimpleValue())
}

func TestEngineMetricsFetcher_FetchAllTypedMetrics(t *testing.T) {
	setupMockMetrics()

	t.Run("FetchAllVllmMetrics", func(t *testing.T) {
		server := setupMockServer(mockVllmMetrics, 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", nil)

		require.NoError(t, err)
		require.NotNil(t, result)

		assert.Equal(t, "test-pod", result.Identifier)
		assert.Equal(t, endpoint, result.Endpoint)
		assert.Equal(t, "vllm", result.EngineType)

		// Check pod-scoped metrics
		assert.Contains(t, result.Metrics, "cache_usage")
		assert.Equal(t, 0.75, result.Metrics["cache_usage"].GetSimpleValue())

		// Check model-scoped metrics
		assert.Contains(t, result.ModelMetrics, "meta-llama/Llama-2-7b-chat-hf/running_requests")
		assert.Equal(t, 2.0, result.ModelMetrics["meta-llama/Llama-2-7b-chat-hf/running_requests"].GetSimpleValue())

		assert.Contains(t, result.ModelMetrics, "meta-llama/Llama-2-7b-chat-hf/waiting_requests")
		assert.Equal(t, 3.0, result.ModelMetrics["meta-llama/Llama-2-7b-chat-hf/waiting_requests"].GetSimpleValue())

		// Check histogram metrics
		assert.Contains(t, result.ModelMetrics, "meta-llama/Llama-2-7b-chat-hf/time_to_first_token")
		histMetric := result.ModelMetrics["meta-llama/Llama-2-7b-chat-hf/time_to_first_token"]
		histValue := histMetric.GetHistogramValue()
		require.NotNil(t, histValue)
		assert.Equal(t, 0.15, histValue.Sum)
		assert.Equal(t, 5.0, histValue.Count)
	})

	t.Run("FetchSpecificMetrics", func(t *testing.T) {
		server := setupMockServer(mockVllmMetrics, 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		requestedMetrics := []string{"running_requests", "cache_usage"}
		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", requestedMetrics)

		require.NoError(t, err)
		require.NotNil(t, result)

		// Should have requested metrics
		assert.Contains(t, result.Metrics, "cache_usage")
		assert.Contains(t, result.ModelMetrics, "meta-llama/Llama-2-7b-chat-hf/running_requests")

		// Should not have unrequested metrics
		assert.NotContains(t, result.ModelMetrics, "meta-llama/Llama-2-7b-chat-hf/waiting_requests")
	})

	t.Run("FetchMultiModelMetrics", func(t *testing.T) {
		server := setupMockServer(mockVllmMultiModelMetrics, 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", nil)

		require.NoError(t, err)
		require.NotNil(t, result)

		// Each model on the pod must carry its own value and its own model_name label,
		// not a single shared instance taken from metricFamily.Metric[0].
		runningA := result.ModelMetrics["model-a/running_requests"]
		require.NotNil(t, runningA)
		assert.Equal(t, 3.0, runningA.GetSimpleValue())
		assert.Equal(t, "model-a", runningA.GetLabelValues()["model_name"])

		runningB := result.ModelMetrics["model-b/running_requests"]
		require.NotNil(t, runningB)
		assert.Equal(t, 5.0, runningB.GetSimpleValue())
		assert.Equal(t, "model-b", runningB.GetLabelValues()["model_name"])

		waitingA := result.ModelMetrics["model-a/waiting_requests"]
		require.NotNil(t, waitingA)
		assert.Equal(t, 1.0, waitingA.GetSimpleValue())

		waitingB := result.ModelMetrics["model-b/waiting_requests"]
		require.NotNil(t, waitingB)
		assert.Equal(t, 7.0, waitingB.GetSimpleValue())
	})

	t.Run("FetchMultiSeriesPerModelMetrics", func(t *testing.T) {
		server := setupMockServer(mockVllmMultiSeriesPerModelMetrics, 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod", nil)

		require.NoError(t, err)
		require.NotNil(t, result)

		// model-a exposes two counter instances (finished_reason=stop|length) under one model_name.
		// The per-model value must be their sum, not whichever instance is parsed last.
		successA := result.ModelMetrics["model-a/request_success"]
		require.NotNil(t, successA)
		assert.Equal(t, 12.0, successA.GetSimpleValue())
		assert.Equal(t, "model-a", successA.GetLabelValues()["model_name"])
		// The aggregated total is keyed on model_name only; the differentiating label is dropped so
		// EmitMetricToPrometheus does not attribute the whole total to a single finished_reason.
		_, hasFinishedReason := successA.GetLabelValues()["finished_reason"]
		assert.False(t, hasFinishedReason)

		successB := result.ModelMetrics["model-b/request_success"]
		require.NotNil(t, successB)
		assert.Equal(t, 1.0, successB.GetSimpleValue())

		// Histogram instances split by the same non-model label merge their sum, count and buckets.
		latencyA := result.ModelMetrics["model-a/e2e_latency"]
		require.NotNil(t, latencyA)
		histA := latencyA.GetHistogramValue()
		require.NotNil(t, histA)
		assert.Equal(t, 6.0, histA.Sum)
		assert.Equal(t, 5.0, histA.Count)
		_, histHasFinishedReason := latencyA.GetLabelValues()["finished_reason"]
		assert.False(t, histHasFinishedReason)
	})
}

func TestEngineMetricsFetcher_RetryLogic(t *testing.T) {
	setupMockMetrics()

	t.Run("RetryOnHTTPError", func(t *testing.T) {
		callCount := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount < 3 {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(200)
			_, _ = fmt.Fprint(w, mockVllmMetrics)
		}))
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		config := EngineMetricsFetcherConfig{
			Timeout:     5 * time.Second,
			MaxRetries:  3,
			BaseDelay:   10 * time.Millisecond, // Short delay for testing
			MaxDelay:    100 * time.Millisecond,
			InsecureTLS: true,
		}
		fetcher := NewEngineMetricsFetcherWithConfig(config)

		ctx := context.Background()
		value, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", "running_requests")

		require.NoError(t, err)
		assert.Equal(t, 2.0, value.GetSimpleValue())
		assert.Equal(t, 3, callCount)
	})

	t.Run("ExceedMaxRetries", func(t *testing.T) {
		server := setupMockServer("", 500, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		config := EngineMetricsFetcherConfig{
			Timeout:     1 * time.Second,
			MaxRetries:  2,
			BaseDelay:   10 * time.Millisecond,
			MaxDelay:    100 * time.Millisecond,
			InsecureTLS: true,
		}
		fetcher := NewEngineMetricsFetcherWithConfig(config)

		ctx := context.Background()
		_, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", "running_requests")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "after 3 attempts")
	})
}

func TestEngineMetricsFetcher_FetchRawMetric(t *testing.T) {
	optimizerMetrics := `# HELP vllm:deployment_replicas Number of suggested replicas.
# TYPE vllm:deployment_replicas gauge
vllm:deployment_replicas{model_name="deepseek-r1-distill-llama-8b"} 3
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics/default/deepseek-r1-distill-llama-8b" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(200)
		_, _ = fmt.Fprint(w, optimizerMetrics)
	}))
	defer server.Close()

	config := EngineMetricsFetcherConfig{
		Timeout:     5 * time.Second,
		MaxRetries:  0,
		BaseDelay:   10 * time.Millisecond,
		MaxDelay:    100 * time.Millisecond,
		InsecureTLS: true,
	}
	fetcher := NewEngineMetricsFetcherWithConfig(config)
	ctx := context.Background()

	t.Run("FetchUnregisteredMetricFromExplicitPath", func(t *testing.T) {
		url := server.URL + "/metrics/default/deepseek-r1-distill-llama-8b"
		value, err := fetcher.FetchRawMetric(ctx, url, "gpu-optimizer", "vllm:deployment_replicas")

		require.NoError(t, err)
		assert.Equal(t, 3.0, value.GetSimpleValue())
	})

	t.Run("MetricMissingFromResponse", func(t *testing.T) {
		url := server.URL + "/metrics/default/deepseek-r1-distill-llama-8b"
		_, err := fetcher.FetchRawMetric(ctx, url, "gpu-optimizer", "vllm:missing_metric")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to fetch raw metric")
	})

	t.Run("WrongPathReturnsError", func(t *testing.T) {
		url := server.URL + "/metrics"
		_, err := fetcher.FetchRawMetric(ctx, url, "gpu-optimizer", "vllm:deployment_replicas")

		require.Error(t, err)
	})

	t.Run("TransportFailureIsNotCountedAsEngineQueryFailure", func(t *testing.T) {
		counter, cleanup := SetupCounterMetricsForTest(LLMEngineMetricsQueryFail, []string{"gateway_pod", "model"})
		defer cleanup()

		// A closed server yields a connection error, the only path that emits the counter.
		deadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		deadURL := deadServer.URL
		deadServer.Close()

		_, err := fetcher.FetchRawMetric(ctx, deadURL+"/metrics/default/model", "gpu-optimizer", "vllm:deployment_replicas")
		require.Error(t, err)
		assert.Equal(t, 0, testutil.CollectAndCount(counter),
			"external metric fetch failures must not increment llm_engine_metrics_query_fail")

		// The engine path must keep counting, so the counter is still useful for engine scrapes.
		_, err = fetcher.FetchTypedMetric(ctx, strings.TrimPrefix(deadURL, "http://"), "vllm", "test-pod", NumRequestsRunning)
		require.Error(t, err)
		assert.Equal(t, 1, testutil.CollectAndCount(counter),
			"engine metric fetch failures should still increment llm_engine_metrics_query_fail")
	})
}

func TestEngineMetricsFetcher_SGLangPriorityQueueTotals(t *testing.T) {
	fetcher := NewEngineMetricsFetcher()
	for _, metricName := range []string{NumRequestsRunning, NumRequestsWaiting, NumDecodePreallocQueueReqs} {
		t.Run(metricName, func(t *testing.T) {
			metric := Metrics[metricName]
			rawMetricName := metric.EngineMetricsNameMapping[EngineNameSGLang]
			series := func(labels string, value int) string {
				return fmt.Sprintf("%s{model_name=\"model-a\"%s} %d\n", rawMetricName, labels, value)
			}
			total := series(`,priority=""`, 10)
			high := series(`,priority="1"`, 8)
			low := series(`,priority="5"`, 2)
			tests := []struct {
				name          string
				metrics       string
				expectedFirst float64
				expectedModel float64
			}{
				{"TotalFirst", total + high + low, 10, 10},
				{"TotalLast", low + high + total, 10, 10},
				{"LegacyWithoutPriority", series("", 10), 10, 10},
				{"BreakdownsOnly", high + low, 8, 2},
				{"ZeroTotal", high + series(`,priority=""`, 0) + low, 0, 0},
				{"LegacyAlongsideTotal", total + high + low + fmt.Sprintf("%s{model_name=\"model-b\"} 7\n", rawMetricName), 10, 10},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					families, err := ParseMetricsFromReader(strings.NewReader("# TYPE " + rawMetricName + " gauge\n" + tt.metrics))
					require.NoError(t, err)

					t.Run("SingleMetric", func(t *testing.T) {
						value, err := fetcher.parseMetricFromFamily(families, rawMetricName, EngineNameSGLang, metric)
						require.NoError(t, err)
						assert.Equal(t, tt.expectedFirst, value.GetSimpleValue())
					})
					t.Run("ModelMetrics", func(t *testing.T) {
						values, err := fetcher.parseModelMetricsFromFamily(families, rawMetricName, metric, "")
						require.NoError(t, err)
						require.Contains(t, values, "model-a")
						assert.Equal(t, tt.expectedModel, values["model-a"].GetSimpleValue())
						if tt.name == "LegacyAlongsideTotal" {
							require.Contains(t, values, "model-b")
							assert.Equal(t, 7.0, values["model-b"].GetSimpleValue())
						}
					})
				})
			}
		})
	}
}

// In SGLang's request counters and latency histograms priority="" marks requests without an
// explicit priority, not a total, so their priority series must still be combined.
// A merged family where only model-a has a total: model-b keeps its breakdowns (and today's
// last-series behavior) in the per-model parser, while the pod-scoped read uses the total.
func TestEngineMetricsFetcher_SGLangPriorityTotalsPerModel(t *testing.T) {
	fetcher := NewEngineMetricsFetcher()
	metric := Metrics[NumRequestsWaiting]
	rawMetricName := metric.EngineMetricsNameMapping[EngineNameSGLang]
	series := func(model, priority string, value int) string {
		return fmt.Sprintf("%s{model_name=%q,priority=%q} %d\n", rawMetricName, model, priority, value)
	}
	families, err := ParseMetricsFromReader(strings.NewReader("# TYPE " + rawMetricName + " gauge\n" +
		series("model-a", "", 10) + series("model-a", "1", 8) + series("model-a", "5", 2) +
		series("model-b", "1", 3) + series("model-b", "5", 4)))
	require.NoError(t, err)

	values, err := fetcher.parseModelMetricsFromFamily(families, rawMetricName, metric, "")
	require.NoError(t, err)
	assert.Equal(t, 10.0, values["model-a"].GetSimpleValue())
	require.Contains(t, values, "model-b")
	assert.Equal(t, 4.0, values["model-b"].GetSimpleValue())

	value, err := fetcher.parseMetricFromFamily(families, rawMetricName, EngineNameSGLang, metric)
	require.NoError(t, err)
	assert.Equal(t, 10.0, value.GetSimpleValue())
}

func TestEngineMetricsFetcher_SGLangPriorityLabelOutsideQueues(t *testing.T) {
	fetcher := NewEngineMetricsFetcher()

	counter := Metrics[RequestSuccessTotal]
	counterName := counter.EngineMetricsNameMapping[EngineNameSGLang]
	families, err := ParseMetricsFromReader(strings.NewReader(fmt.Sprintf("# TYPE %[1]s counter\n"+
		"%[1]s{model_name=\"model-a\",priority=\"\"} 4\n"+
		"%[1]s{model_name=\"model-a\",priority=\"1\"} 6\n", counterName)))
	require.NoError(t, err)
	values, err := fetcher.parseModelMetricsFromFamily(families, counterName, counter, "")
	require.NoError(t, err)
	assert.Equal(t, 10.0, values["model-a"].GetSimpleValue())

	histogram := Metrics[E2ERequestLatencySeconds]
	histogramName := histogram.EngineMetricsNameMapping[EngineNameSGLang]
	series := func(priority string, sum int) string {
		return fmt.Sprintf("%[1]s_bucket{model_name=\"model-a\",priority=\"%[2]s\",le=\"+Inf\"} 1\n"+
			"%[1]s_sum{model_name=\"model-a\",priority=\"%[2]s\"} %[3]d\n"+
			"%[1]s_count{model_name=\"model-a\",priority=\"%[2]s\"} 1\n", histogramName, priority, sum)
	}
	families, err = ParseMetricsFromReader(strings.NewReader("# TYPE " + histogramName + " histogram\n" +
		series("", 4) + series("1", 6)))
	require.NoError(t, err)
	values, err = fetcher.parseModelMetricsFromFamily(families, histogramName, histogram, "")
	require.NoError(t, err)
	hist := values["model-a"].GetHistogramValue()
	require.NotNil(t, hist)
	assert.Equal(t, 10.0, hist.Sum)
	assert.Equal(t, 2.0, hist.Count)
}

func TestEngineMetricsFetcher_ParseVllmSleepState(t *testing.T) {
	fetcher := NewEngineMetricsFetcher()
	metric := Metrics[EngineSleepState]
	rawMetricName := metric.EngineMetricsNameMapping[EngineNameVLLM]
	for _, metrics := range []string{mockVllmSleepStateMetrics, mockVllmSleepLevel2Metrics} {
		families, err := ParseMetricsFromReader(strings.NewReader(metrics))
		require.NoError(t, err)

		value, err := fetcher.parseMetricFromFamily(families, rawMetricName, EngineNameVLLM, metric)
		require.NoError(t, err)
		assert.Equal(t, 0.0, value.GetSimpleValue())

		values, err := fetcher.parseModelMetricsFromFamily(families, rawMetricName, metric, "")
		require.NoError(t, err)
		require.Contains(t, values, "meta-llama/Llama-2-7b-chat-hf")
		assert.Equal(t, 0.0, values["meta-llama/Llama-2-7b-chat-hf"].GetSimpleValue())
	}
}

func TestEngineMetricsFetcher_BackoffDelay(t *testing.T) {
	config := DefaultEngineMetricsFetcherConfig()
	fetcher := NewEngineMetricsFetcherWithConfig(config)

	tests := []struct {
		attempt     int
		expectedMin time.Duration
		expectedMax time.Duration
	}{
		{1, 1 * time.Second, 2 * time.Second},
		{2, 2 * time.Second, 4 * time.Second},
		{3, 4 * time.Second, 8 * time.Second},
		{4, 8 * time.Second, 15 * time.Second},  // Capped at MaxDelay
		{5, 15 * time.Second, 15 * time.Second}, // Still capped
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("Attempt%d", tt.attempt), func(t *testing.T) {
			delay := fetcher.calculateBackoffDelay(tt.attempt)
			assert.GreaterOrEqual(t, delay, tt.expectedMin)
			assert.LessOrEqual(t, delay, tt.expectedMax)
		})
	}
}

func TestEngineMetricsFetcher_ContextCancellation(t *testing.T) {
	setupMockMetrics()

	server := setupMockServer(mockVllmMetrics, 200, 100*time.Millisecond)
	defer server.Close()

	endpoint := strings.TrimPrefix(server.URL, "http://")

	fetcher := NewEngineMetricsFetcher()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", "running_requests")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestEngineMetricsFetcher_InvalidMetrics(t *testing.T) {
	setupMockMetrics()

	t.Run("InvalidPrometheusFormat", func(t *testing.T) {
		server := setupMockServer("invalid metrics format", 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		_, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", "running_requests")

		require.Error(t, err)
	})

	t.Run("MetricNotFound", func(t *testing.T) {
		emptyMetrics := `# No metrics here`
		server := setupMockServer(emptyMetrics, 200, 0)
		defer server.Close()

		endpoint := strings.TrimPrefix(server.URL, "http://")

		fetcher := NewEngineMetricsFetcher()

		ctx := context.Background()
		_, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", "running_requests")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "after 4 attempts")
	})
}

func TestEngineMetricsResult(t *testing.T) {
	result := &EngineMetricsResult{
		Identifier:   "test-pod",
		Endpoint:     "10.0.0.1:8000",
		EngineType:   "vllm",
		Metrics:      make(map[string]MetricValue),
		ModelMetrics: make(map[string]MetricValue),
		Errors:       []error{},
	}

	result.Metrics["cache_usage"] = &SimpleMetricValue{Value: 0.75}
	result.ModelMetrics["model1/running_requests"] = &SimpleMetricValue{Value: 2.0}
	result.Errors = append(result.Errors, fmt.Errorf("test error"))

	assert.Equal(t, "test-pod", result.Identifier)
	assert.Equal(t, "10.0.0.1:8000", result.Endpoint)
	assert.Equal(t, "vllm", result.EngineType)
	assert.Equal(t, 0.75, result.Metrics["cache_usage"].GetSimpleValue())
	assert.Equal(t, 2.0, result.ModelMetrics["model1/running_requests"].GetSimpleValue())
	assert.Len(t, result.Errors, 1)
	assert.Equal(t, "test error", result.Errors[0].Error())
}

// vLLM reports its KV cache size as labels of an info gauge; SGLang as a gauge.
func TestEngineMetricsFetcher_FetchAllTypedMetrics_KVCacheCapacity(t *testing.T) {
	fetcher := NewEngineMetricsFetcher()
	ctx := context.Background()

	t.Run("vllm cache_config_info labels", func(t *testing.T) {
		server := setupMockServer(`# HELP vllm:cache_config_info Information of the LLMEngine CacheConfig
# TYPE vllm:cache_config_info gauge
vllm:cache_config_info{block_size="16",cache_dtype="auto",enable_prefix_caching="True",engine="0",gpu_memory_utilization="0.9",num_gpu_blocks="10000",num_gpu_blocks_override="None"} 1.0
`, 200, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod",
			[]string{KVCacheNumGPUBlocks, KVCacheBlockSize, KVCacheCapacityTokens})
		require.NoError(t, err)
		require.Contains(t, result.Metrics, KVCacheNumGPUBlocks)
		require.Contains(t, result.Metrics, KVCacheBlockSize)
		assert.Equal(t, "10000", result.Metrics[KVCacheNumGPUBlocks].(*LabelValueMetricValue).Value)
		assert.Equal(t, "16", result.Metrics[KVCacheBlockSize].(*LabelValueMetricValue).Value)
		assert.NotContains(t, result.Metrics, KVCacheCapacityTokens, "vLLM has no capacity gauge")
	})

	t.Run("sglang max_total_num_tokens", func(t *testing.T) {
		server := setupMockServer(`# HELP sglang:max_total_num_tokens Maximum total number of tokens in the KV cache pool.
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{model_name="m"} 160000.0
`, 200, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "sglang", "test-pod",
			[]string{KVCacheNumGPUBlocks, KVCacheBlockSize, KVCacheCapacityTokens})
		require.NoError(t, err)
		require.Contains(t, result.Metrics, KVCacheCapacityTokens)
		assert.Equal(t, 160000.0, result.Metrics[KVCacheCapacityTokens].GetSimpleValue())
		assert.NotContains(t, result.Metrics, KVCacheNumGPUBlocks)
	})
}

// vLLM started with --data-parallel-size N reports one series per engine, labeled engine="<rank>".
func TestEngineMetricsFetcher_DataParallelEngines(t *testing.T) {
	server := setupMockServer(`# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="m"} 5.0
vllm:num_requests_waiting{engine="1",model_name="m"} 7.0
vllm:num_requests_waiting{engine="2",model_name="m"} 3.0
vllm:num_requests_waiting{engine="3",model_name="m"} 5.0
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="m"} 0.9
vllm:kv_cache_usage_perc{engine="1",model_name="m"} 0.8
vllm:kv_cache_usage_perc{engine="2",model_name="m"} 0.7
vllm:kv_cache_usage_perc{engine="3",model_name="m"} 0.2
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{engine="0",model_name="m"} 100.0
vllm:generation_tokens_total{engine="1",model_name="m"} 50.0
vllm:generation_tokens_total{engine="2",model_name="m"} 30.0
vllm:generation_tokens_total{engine="3",model_name="m"} 20.0
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{engine="0",le="0.1",model_name="m"} 1.0
vllm:time_to_first_token_seconds_bucket{engine="0",le="+Inf",model_name="m"} 2.0
vllm:time_to_first_token_seconds_sum{engine="0",model_name="m"} 0.5
vllm:time_to_first_token_seconds_count{engine="0",model_name="m"} 2.0
vllm:time_to_first_token_seconds_bucket{engine="1",le="0.1",model_name="m"} 3.0
vllm:time_to_first_token_seconds_bucket{engine="1",le="+Inf",model_name="m"} 3.0
vllm:time_to_first_token_seconds_sum{engine="1",model_name="m"} 0.2
vllm:time_to_first_token_seconds_count{engine="1",model_name="m"} 3.0
`, 200, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	fetcher := NewEngineMetricsFetcher()
	ctx := context.Background()
	want := map[string]float64{
		NumRequestsWaiting:   20,
		KVCacheUsagePerc:     0.65,
		GenerationTokenTotal: 200,
	}

	result, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, "vllm", "test-pod",
		[]string{NumRequestsWaiting, KVCacheUsagePerc, GenerationTokenTotal, TimeToFirstTokenSeconds})
	require.NoError(t, err)
	for name, v := range want {
		require.Contains(t, result.ModelMetrics, "m/"+name)
		assert.InDelta(t, v, result.ModelMetrics["m/"+name].GetSimpleValue(), 1e-9, name)

		single, err := fetcher.FetchTypedMetric(ctx, endpoint, "vllm", "test-pod", name)
		require.NoError(t, err)
		assert.InDelta(t, v, single.GetSimpleValue(), 1e-9, name)
	}

	ttft, ok := result.ModelMetrics["m/"+TimeToFirstTokenSeconds].(*HistogramMetricValue)
	require.True(t, ok)
	assert.Equal(t, 5.0, ttft.Count)
	assert.InDelta(t, 0.7, ttft.Sum, 1e-9)
	assert.Equal(t, 4.0, ttft.Buckets["0.100000"])
}

// A single-engine vLLM still labels every series engine="0". The value stays the same,
// but the merged series no longer carries the engine label.
func TestEngineMetricsFetcher_SingleEngineDropsEngineLabel(t *testing.T) {
	server := setupMockServer(`# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="m"} 5.0
`, 200, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")

	result, err := NewEngineMetricsFetcher().FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "test-pod",
		[]string{NumRequestsWaiting})
	require.NoError(t, err)
	require.Contains(t, result.ModelMetrics, "m/"+NumRequestsWaiting)
	value := result.ModelMetrics["m/"+NumRequestsWaiting]
	assert.Equal(t, 5.0, value.GetSimpleValue())
	assert.Equal(t, map[string]string{"model_name": "m"}, value.GetLabelValues())
}

func TestEngineMetricsFetcher_DataParallelSleepStateIsAveraged(t *testing.T) {
	server := setupMockServer(`# TYPE vllm:engine_sleep_state gauge
vllm:engine_sleep_state{engine="0",model_name="m",sleep_state="awake"} 1.0
vllm:engine_sleep_state{engine="0",model_name="m",sleep_state="weights_offloaded"} 0.0
vllm:engine_sleep_state{engine="1",model_name="m",sleep_state="awake"} 0.0
vllm:engine_sleep_state{engine="1",model_name="m",sleep_state="weights_offloaded"} 1.0
`, 200, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")

	result, err := NewEngineMetricsFetcher().FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "test-pod",
		[]string{EngineSleepState})
	require.NoError(t, err)
	require.Contains(t, result.ModelMetrics, "m/"+EngineSleepState)
	value := result.ModelMetrics["m/"+EngineSleepState]
	assert.Equal(t, 0.5, value.GetSimpleValue(), "one of two engines is awake")
	assert.Equal(t, "awake", value.GetLabelValues()["sleep_state"])
}

// Synthetic subset of SGLang v0.5.21 metrics for:
// --tp 2 --dp 2 --enable-dp-attention --enable-metrics (default EP=1, PP=1; no priority scheduling).
// Two independent, equal-capacity pools; these values are not a recorded scrape.
const sglangDPAttentionRepro = `# HELP sglang:num_running_reqs The number of running requests.
# TYPE sglang:num_running_reqs gauge
sglang:num_running_reqs{dp_rank="1",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="1"} 1.0
sglang:num_running_reqs{dp_rank="0",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 3.0
# HELP sglang:num_queue_reqs The number of requests in the waiting queue.
# TYPE sglang:num_queue_reqs gauge
sglang:num_queue_reqs{dp_rank="1",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="1"} 1.0
sglang:num_queue_reqs{dp_rank="0",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 7.0
# HELP sglang:token_usage The token usage.
# TYPE sglang:token_usage gauge
sglang:token_usage{dp_rank="1",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="1"} 0.1
sglang:token_usage{dp_rank="0",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 0.9
# HELP sglang:max_total_num_tokens Maximum total number of tokens in the KV cache pool.
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{dp_rank="1",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="1"} 100000.0
sglang:max_total_num_tokens{dp_rank="0",engine_type="unified",model_name="Qwen/Qwen3-8B",moe_ep_rank="0",pp_rank="0",tp_rank="0"} 100000.0
`

func TestEngineMetricsFetcher_SGLangDPPools(t *testing.T) {
	duplicateRanks := func(input string) string {
		var lines []string
		for _, line := range strings.Split(input, "\n") {
			lines = append(lines, line)
			if strings.HasPrefix(line, "sglang:") {
				lines = append(lines, strings.Replace(line, `pp_rank="0"`, `pp_rank="1"`, 1))
				lines = append(lines, strings.Replace(line, `tp_rank="0"`, `tp_rank="2"`, 1))
				lines = append(lines, strings.Replace(line, `moe_ep_rank="0"`, `moe_ep_rank="1"`, 1))
			}
		}
		return strings.Join(lines, "\n")
	}
	reverseSamples := func(input string) string {
		var headers, samples []string
		for _, line := range strings.Split(input, "\n") {
			if strings.HasPrefix(line, "sglang:") {
				samples = append(samples, line)
			} else {
				headers = append(headers, line)
			}
		}
		for i, j := 0, len(samples)-1; i < j; i, j = i+1, j-1 {
			samples[i], samples[j] = samples[j], samples[i]
		}
		return strings.Join(append(headers, samples...), "\n") + "\n"
	}
	unequal := strings.ReplaceAll(sglangDPAttentionRepro, `tp_rank="1"} 100000.0`, `tp_rank="1"} 300000.0`)
	tests := []struct {
		name, input     string
		usage, capacity float64
	}{
		{"ordinary", sglangDPAttentionRepro, 0.5, 200000},
		{"reversed", reverseSamples(sglangDPAttentionRepro), 0.5, 200000},
		{"replicated_pp_ep", duplicateRanks(sglangDPAttentionRepro), 0.5, 200000},
		{"replicated_reversed", reverseSamples(duplicateRanks(sglangDPAttentionRepro)), 0.5, 200000},
		{"unequal_capacity", unequal, 0.3, 400000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := setupMockServer(tt.input, http.StatusOK, 0)
			defer server.Close()
			endpoint := strings.TrimPrefix(server.URL, "http://")
			fetcher := NewEngineMetricsFetcher()
			want := map[string]float64{NumRequestsRunning: 4, NumRequestsWaiting: 8,
				KVCacheUsagePerc: tt.usage, KVCacheCapacityTokens: tt.capacity}
			result, err := fetcher.FetchAllTypedMetrics(context.Background(), endpoint, "sglang", "pod-0",
				[]string{NumRequestsRunning, NumRequestsWaiting, KVCacheUsagePerc, KVCacheCapacityTokens})
			require.NoError(t, err)
			require.Empty(t, result.Errors)
			for name, expected := range want {
				value := result.Metrics[name]
				if name != KVCacheCapacityTokens {
					value = result.ModelMetrics["Qwen/Qwen3-8B/"+name]
				}
				require.NotNil(t, value, name)
				assert.InDelta(t, expected, value.GetSimpleValue(), 1e-9, name)
				assert.NotContains(t, value.GetLabelValues(), "dp_rank")
				assert.NotContains(t, value.GetLabelValues(), "pp_rank")
				single, err := fetcher.FetchTypedMetric(context.Background(), endpoint, "sglang", "pod-0", name)
				require.NoError(t, err)
				assert.InDelta(t, expected, single.GetSimpleValue(), 1e-9, name)
			}
		})
	}
}

func TestSGLangDPPriorityScopesAndLegacy(t *testing.T) {
	families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:num_queue_reqs gauge
sglang:num_queue_reqs{model_name="a",dp_rank="0",priority=""} 7
sglang:num_queue_reqs{model_name="a",dp_rank="1",priority=""} 1
sglang:num_queue_reqs{model_name="a",dp_rank="0",priority="high"} 5
sglang:num_queue_reqs{model_name="a",dp_rank="1",priority="high"} 1
sglang:num_queue_reqs{model_name="b",dp_rank="0",priority=""} 2
sglang:num_queue_reqs{model_name="b",dp_rank="1",priority=""} 3
sglang:num_queue_reqs{model_name="legacy"} 4
# TYPE sglang:cache_hit_rate gauge
sglang:cache_hit_rate{model_name="a",dp_rank="0"} 0.5
sglang:cache_hit_rate{model_name="a",dp_rank="1"} 0.25
`))
	require.NoError(t, err)
	original := families["sglang:num_queue_reqs"].Metric[0]
	mergeSGLangDPSeries(families)
	values := map[string]float64{}
	for _, m := range families["sglang:num_queue_reqs"].Metric {
		model, _ := GetLabelValueForKey(m, "model_name")
		priority, _ := GetLabelValueForKey(m, "priority")
		values[model+"/"+priority] = m.Gauge.GetValue()
	}
	assert.Equal(t, map[string]float64{"a/": 8, "a/high": 6, "b/": 5, "legacy/": 4}, values)
	assert.Len(t, families["sglang:cache_hit_rate"].Metric, 2, "do not guess aggregation for other gauges")
	assert.Equal(t, 7.0, original.Gauge.GetValue(), "do not change original rank values")
	assert.Len(t, original.Label, 3)
}

// gen_throughput is reported per DP rank, and each rank generates for its own
// requests, so the pod's throughput is their sum. TP replicas of a rank are
// counted once, and the model-scoped and pod-scoped reads both see the sum.
func TestSGLangDPGenThroughputIsSummed(t *testing.T) {
	families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:gen_throughput gauge
sglang:gen_throughput{model_name="m",dp_rank="0",tp_rank="0"} 100
sglang:gen_throughput{model_name="m",dp_rank="0",tp_rank="1"} 100
sglang:gen_throughput{model_name="m",dp_rank="1",tp_rank="0"} 120
sglang:gen_throughput{model_name="m",dp_rank="2",tp_rank="0"} 80
sglang:gen_throughput{model_name="m",dp_rank="3",tp_rank="0"} 90
`))
	require.NoError(t, err)
	mergeSGLangDPSeries(families)

	ef := &EngineMetricsFetcher{}
	metric := Metrics[AvgGenerationThroughputToksPerS]
	perModel, err := ef.parseModelMetricsFromFamily(families, "sglang:gen_throughput", metric, "")
	require.NoError(t, err)
	assert.Equal(t, 390.0, perModel["m"].GetSimpleValue())
	podScoped, err := ef.parseMetricFromFamily(families, "sglang:gen_throughput", EngineNameSGLang, metric)
	require.NoError(t, err)
	assert.Equal(t, 390.0, podScoped.GetSimpleValue())
}

func TestSGLangDPUsageCapacityIsScoped(t *testing.T) {
	for _, label := range []string{"model_name", "engine_type"} {
		t.Run(label, func(t *testing.T) {
			families, err := ParseMetricsFromReader(strings.NewReader(fmt.Sprintf(`# TYPE sglang:token_usage gauge
sglang:token_usage{%s="a",dp_rank="0"} 0.9
sglang:token_usage{%s="a",dp_rank="1"} 0.1
sglang:token_usage{%s="b",dp_rank="0"} 0.9
sglang:token_usage{%s="b",dp_rank="1"} 0.1
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{%s="a",dp_rank="0"} 100
sglang:max_total_num_tokens{%s="a",dp_rank="1"} 300
sglang:max_total_num_tokens{%s="b",dp_rank="0"} 300
sglang:max_total_num_tokens{%s="b",dp_rank="1"} 100
`, label, label, label, label, label, label, label, label)))
			require.NoError(t, err)
			mergeSGLangDPSeries(families)

			usage := families["sglang:token_usage"].Metric
			require.Len(t, usage, 2)
			values := map[string]float64{}
			for _, metric := range usage {
				scope, _ := GetLabelValueForKey(metric, label)
				values[scope] = metric.Gauge.GetValue()
			}
			// Identical rank IDs and utilizations need each scope's own capacities.
			assert.InDelta(t, 0.3, values["a"], 1e-9)
			assert.InDelta(t, 0.7, values["b"], 1e-9)
		})
	}
}

func TestSGLangDPUsageWithoutCompleteCapacityIsUnchanged(t *testing.T) {
	for _, capacity := range []string{"", `sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 100`,
		`sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 100
sglang:max_total_num_tokens{model_name="m",dp_rank="1"} 0`} {
		for _, missingGauge := range []bool{false, true} {
			families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:token_usage gauge
sglang:token_usage{model_name="m",dp_rank="0"} 0.9
sglang:token_usage{model_name="m",dp_rank="1"} 0.1
# TYPE sglang:max_total_num_tokens gauge
` + capacity + "\n"))
			require.NoError(t, err)
			original := families["sglang:token_usage"].Metric
			if missingGauge {
				original[0].Gauge = nil
			}
			mergeSGLangDPSeries(families)
			assert.ElementsMatch(t, original, families["sglang:token_usage"].Metric)
		}
	}
}

func TestFetchTypedMetrics_AliasedInterTokenLatencyDedup(t *testing.T) {
	vllmExposition := `# TYPE vllm:time_per_output_token_seconds histogram
vllm:time_per_output_token_seconds_bucket{model_name="org/model",le="0.05"} 10
vllm:time_per_output_token_seconds_bucket{model_name="org/model",le="+Inf"} 10
vllm:time_per_output_token_seconds_sum{model_name="org/model"} 0.2
vllm:time_per_output_token_seconds_count{model_name="org/model"} 10
# TYPE vllm:inter_token_latency_seconds histogram
vllm:inter_token_latency_seconds_bucket{model_name="org/model",le="0.05"} 20
vllm:inter_token_latency_seconds_bucket{model_name="org/model",le="+Inf"} 20
vllm:inter_token_latency_seconds_sum{model_name="org/model"} 0.4
vllm:inter_token_latency_seconds_count{model_name="org/model"} 20
# TYPE vllm:request_time_per_output_token_seconds histogram
vllm:request_time_per_output_token_seconds_bucket{model_name="org/model",le="0.05"} 5
vllm:request_time_per_output_token_seconds_bucket{model_name="org/model",le="+Inf"} 5
vllm:request_time_per_output_token_seconds_sum{model_name="org/model"} 0.15
vllm:request_time_per_output_token_seconds_count{model_name="org/model"} 5
`
	sglangExposition := `# TYPE sglang:inter_token_latency_seconds histogram
sglang:inter_token_latency_seconds_bucket{model_name="org/model",le="0.05"} 12
sglang:inter_token_latency_seconds_bucket{model_name="org/model",le="+Inf"} 12
sglang:inter_token_latency_seconds_sum{model_name="org/model"} 0.36
sglang:inter_token_latency_seconds_count{model_name="org/model"} 12
`
	trtllmExposition := `# TYPE trtllm_time_per_output_token_seconds histogram
trtllm_time_per_output_token_seconds_bucket{model_name="org/model",le="0.05"} 8
trtllm_time_per_output_token_seconds_bucket{model_name="org/model",le="+Inf"} 8
trtllm_time_per_output_token_seconds_sum{model_name="org/model"} 0.16
trtllm_time_per_output_token_seconds_count{model_name="org/model"} 8
`

	fetcher := NewEngineMetricsFetcher()
	bulk := []string{TimePerOutputTokenSeconds, InterTokenLatencySeconds, RequestTimePerOutputTokenSeconds}

	t.Run("vllm keeps distinct TPOT, ITL, and V1 request TPOT histograms", func(t *testing.T) {
		srv := setupMockServer(vllmExposition, 200, 0)
		defer srv.Close()
		ep := strings.TrimPrefix(srv.URL, "http://")

		res, err := fetcher.FetchAllTypedMetrics(context.Background(), ep, EngineNameVLLM, "vllm-pod", bulk)
		require.NoError(t, err)
		assert.Contains(t, res.ModelMetrics, "org/model/"+TimePerOutputTokenSeconds)
		assert.Contains(t, res.ModelMetrics, "org/model/"+InterTokenLatencySeconds)
		assert.Contains(t, res.ModelMetrics, "org/model/"+RequestTimePerOutputTokenSeconds)
	})

	for _, tc := range []struct {
		name       string
		engine     string
		exposition string
	}{
		{name: "sglang", engine: EngineNameSGLang, exposition: sglangExposition},
		{name: "trtllm", engine: EngineNameTRTLLM, exposition: trtllmExposition},
	} {
		t.Run(tc.name+" bulk scrape deduplicates ITL alias", func(t *testing.T) {
			srv := setupMockServer(tc.exposition, 200, 0)
			defer srv.Close()
			ep := strings.TrimPrefix(srv.URL, "http://")

			for _, req := range [][]string{bulk, {InterTokenLatencySeconds, TimePerOutputTokenSeconds}, nil} {
				res, err := fetcher.FetchAllTypedMetrics(context.Background(), ep, tc.engine, tc.name+"-pod", req)
				require.NoError(t, err)
				assert.Contains(t, res.ModelMetrics, "org/model/"+TimePerOutputTokenSeconds)
				assert.NotContains(t, res.ModelMetrics, "org/model/"+InterTokenLatencySeconds)
			}
		})

		t.Run(tc.name+" explicit single-metric ITL request still succeeds", func(t *testing.T) {
			srv := setupMockServer(tc.exposition, 200, 0)
			defer srv.Close()
			ep := strings.TrimPrefix(srv.URL, "http://")

			res, err := fetcher.FetchAllTypedMetrics(context.Background(), ep, tc.engine, tc.name+"-pod", []string{InterTokenLatencySeconds})
			require.NoError(t, err)
			assert.Contains(t, res.ModelMetrics, "org/model/"+InterTokenLatencySeconds)
			assert.NotContains(t, res.ModelMetrics, "org/model/"+TimePerOutputTokenSeconds)
		})
	}

	t.Run("ModelClaim auto-detects sglang from vllm hint and deduplicates on first scrape", func(t *testing.T) {
		srv := setupMockServer(sglangExposition, 200, 0)
		defer srv.Close()
		ep := strings.TrimPrefix(srv.URL, "http://")

		res, err := fetcher.FetchModelTypedMetrics(context.Background(), ep, EngineNameVLLM, "claim-pod", "org/model", bulk)
		require.NoError(t, err)
		assert.Equal(t, EngineNameSGLang, res.EngineType)
		assert.Contains(t, res.ModelMetrics, "org/model/"+TimePerOutputTokenSeconds)
		assert.NotContains(t, res.ModelMetrics, "org/model/"+InterTokenLatencySeconds)
	})

	t.Run("ModelClaim auto-detects vllm from sglang hint and keeps ITL and V1 request TPOT", func(t *testing.T) {
		srv := setupMockServer(vllmExposition, 200, 0)
		defer srv.Close()
		ep := strings.TrimPrefix(srv.URL, "http://")

		res, err := fetcher.FetchModelTypedMetrics(context.Background(), ep, EngineNameSGLang, "claim-pod", "org/model", bulk)
		require.NoError(t, err)
		assert.Equal(t, EngineNameVLLM, res.EngineType)
		assert.Contains(t, res.ModelMetrics, "org/model/"+TimePerOutputTokenSeconds)
		assert.Contains(t, res.ModelMetrics, "org/model/"+InterTokenLatencySeconds)
		assert.Contains(t, res.ModelMetrics, "org/model/"+RequestTimePerOutputTokenSeconds)
	})
}

// TestEngineMetricsFetcher_ResponseReceivedTagging checks that a failure where the engine
// actually answered (a non-200, or a 200 whose body lacked the metric) is tagged with
// ErrEngineResponseReceived, while a connection failure (no response) is not. A deadline-bounded
// caller relies on this to avoid treating a pod that keeps returning 500 as an unreachable one.
func TestEngineMetricsFetcher_ResponseReceivedTagging(t *testing.T) {
	setupMockMetrics()
	cfg := EngineMetricsFetcherConfig{Timeout: 2 * time.Second, MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}

	t.Run("non-200 is tagged as responded", func(t *testing.T) {
		server := setupMockServer("", 500, 0)
		defer server.Close()
		fetcher := NewEngineMetricsFetcherWithConfig(cfg)
		_, err := fetcher.FetchTypedMetric(context.Background(), strings.TrimPrefix(server.URL, "http://"), "vllm", "p", "running_requests")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrEngineResponseReceived), "a 500 means the engine responded: %v", err)
	})

	t.Run("200 without the metric is tagged as responded", func(t *testing.T) {
		server := setupMockServer("some_other_metric 1\n", 200, 0)
		defer server.Close()
		fetcher := NewEngineMetricsFetcherWithConfig(cfg)
		_, err := fetcher.FetchTypedMetric(context.Background(), strings.TrimPrefix(server.URL, "http://"), "vllm", "p", "running_requests")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrEngineResponseReceived), "a 200 body is a response even if the metric is absent: %v", err)
	})

	t.Run("connection failure is not tagged as responded", func(t *testing.T) {
		server := setupMockServer("", 200, 0)
		endpoint := strings.TrimPrefix(server.URL, "http://")
		server.Close() // nothing listening now -> connection refused
		fetcher := NewEngineMetricsFetcherWithConfig(cfg)
		_, err := fetcher.FetchTypedMetric(context.Background(), endpoint, "vllm", "p", "running_requests")
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrEngineResponseReceived), "a connection failure is not a response: %v", err)
	})
}

// TestEngineMetricsFetcher_DeadlineTruncatedBodyNotResponded checks the narrow case the audit
// flagged: a pod returns 200 and starts streaming, but OUR collection deadline cuts the body
// mid-read. The sample was dropped by the deadline, so the error must NOT carry
// ErrEngineResponseReceived (otherwise a genuinely deadline-dropped Ready pod would wrongly let
// scale-down proceed). A non-200 is still "responded" (the engine gave a complete answer).
func TestEngineMetricsFetcher_DeadlineTruncatedBodyNotResponded(t *testing.T) {
	setupMockMetrics()
	// 200 + partial body, then hang until the client's context cancels.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("vllm_num_requests_running "))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	cfg := EngineMetricsFetcherConfig{Timeout: 5 * time.Second, MaxRetries: 0, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	fetcher := NewEngineMetricsFetcherWithConfig(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := fetcher.FetchTypedMetric(ctx, strings.TrimPrefix(server.URL, "http://"), "vllm", "p", "running_requests")
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrEngineResponseReceived),
		"a 200 body cut by our own deadline is a deadline drop, not a responded error: %v", err)
}

func TestEngineMetricsFetcher_RequestSuccessTotal(t *testing.T) {
	fetcher := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: time.Second, MaxRetries: 0})
	ctx := context.Background()

	t.Run("reads checked-in vLLM fixture", func(t *testing.T) {
		raw, err := os.ReadFile(vllmMetricsTestdata)
		require.NoError(t, err)
		server := setupMockServer(string(raw), http.StatusOK, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		direct, err := fetcher.FetchTypedMetric(ctx, endpoint, EngineNameVLLM, "test-pod", RequestSuccessTotal)
		require.NoError(t, err)
		assert.Equal(t, 273958.0, direct.GetSimpleValue())

		batch, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, EngineNameVLLM, "test-pod", []string{RequestSuccessTotal, GenerationTokenTotal})
		require.NoError(t, err)
		assert.Empty(t, batch.Errors)
		const modelKey = "meta-llama/Llama-3.1-8B-Instruct/"
		require.Contains(t, batch.ModelMetrics, modelKey+RequestSuccessTotal)
		assert.Equal(t, 273958.0, batch.ModelMetrics[modelKey+RequestSuccessTotal].GetSimpleValue())
		require.Contains(t, batch.ModelMetrics, modelKey+GenerationTokenTotal)
		assert.Equal(t, 37828635.0, batch.ModelMetrics[modelKey+GenerationTokenTotal].GetSimpleValue())
	})

	t.Run("sums finished_reason series regardless of order", func(t *testing.T) {
		stop := `vllm:request_success_total{engine="0",finished_reason="stop",model_name="model-a"} 0` + "\n"
		length := `vllm:request_success_total{engine="0",finished_reason="length",model_name="model-a"} 2` + "\n"
		for _, tc := range []struct {
			name string
			body string
		}{
			{"stop then length", "# TYPE vllm:request_success_total counter\n" + stop + length},
			{"length then stop", "# TYPE vllm:request_success_total counter\n" + length + stop},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := setupMockServer(tc.body, http.StatusOK, 0)
				defer server.Close()
				endpoint := strings.TrimPrefix(server.URL, "http://")

				direct, err := fetcher.FetchTypedMetric(ctx, endpoint, EngineNameVLLM, "test-pod", RequestSuccessTotal)
				require.NoError(t, err)
				assert.Equal(t, 2.0, direct.GetSimpleValue())
				assert.Empty(t, direct.GetLabelValues())

				batch, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, EngineNameVLLM, "test-pod", []string{RequestSuccessTotal})
				require.NoError(t, err)
				assert.Empty(t, batch.Errors)
				require.Contains(t, batch.ModelMetrics, "model-a/"+RequestSuccessTotal)
				assert.Equal(t, 2.0, batch.ModelMetrics["model-a/"+RequestSuccessTotal].GetSimpleValue())
			})
		}
	})

	t.Run("keeps models separate in batch reads and preserves unrelated metrics", func(t *testing.T) {
		body := `# TYPE vllm:request_success_total counter
vllm:request_success_total{engine="0",finished_reason="stop",model_name="model-a"} 8
vllm:request_success_total{engine="0",finished_reason="length",model_name="model-a"} 4
vllm:request_success_total{engine="0",finished_reason="stop",model_name="model-b"} 1
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="model-a"} 3
`
		server := setupMockServer(body, http.StatusOK, 0)
		defer server.Close()
		endpoint := strings.TrimPrefix(server.URL, "http://")

		batch, err := fetcher.FetchAllTypedMetrics(ctx, endpoint, EngineNameVLLM, "test-pod", []string{RequestSuccessTotal, NumRequestsWaiting})
		require.NoError(t, err)
		assert.Empty(t, batch.Errors)
		require.Contains(t, batch.ModelMetrics, "model-a/"+RequestSuccessTotal)
		require.Contains(t, batch.ModelMetrics, "model-b/"+RequestSuccessTotal)
		require.Contains(t, batch.ModelMetrics, "model-a/"+NumRequestsWaiting)
		assert.Equal(t, 12.0, batch.ModelMetrics["model-a/"+RequestSuccessTotal].GetSimpleValue())
		assert.Equal(t, 1.0, batch.ModelMetrics["model-b/"+RequestSuccessTotal].GetSimpleValue())
		assert.Equal(t, 3.0, batch.ModelMetrics["model-a/"+NumRequestsWaiting].GetSimpleValue())
	})
}
