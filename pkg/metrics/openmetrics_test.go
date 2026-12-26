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

package metrics

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reduced vLLM Rust frontend exposition, using the prompt and generation
// counts from #4025. The Python frontend declares the suffixed names.
func TestVLLMScrapeFormats(t *testing.T) {
	data, err := os.ReadFile("testdata/vllm_openmetrics.txt")
	require.NoError(t, err)
	rust := string(data)
	const classic = `# TYPE vllm:prompt_tokens_total counter
vllm:prompt_tokens_total{engine="0",model_name="t"} 35.0
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{engine="0",model_name="t"} 96.0
`
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"Rust", "application/openmetrics-text; version=1.0.0; charset=utf-8", rust},
		{"HeaderOnly", "application/openmetrics-text", strings.TrimSuffix(rust, "# EOF\n")},
		{"Generic", "text/plain; charset=utf-8", strings.TrimSuffix(rust, "\n")},
		{"NoHeader", "", rust},
		{"Python", "text/plain; version=0.0.4; charset=utf-8", classic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					http.NotFound(w, r)
					return
				}
				if tc.contentType == "" {
					w.Header()["Content-Type"] = nil // Suppress net/http content sniffing.
				} else {
					w.Header().Set("Content-Type", tc.contentType)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			ctx := context.Background()
			addr := server.Listener.Addr().String()
			f := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 5 * time.Second})
			single, err := f.FetchTypedMetricWithPath(ctx, addr, EngineNameVLLM, "pod", PromptTokenTotal, "/metrics")
			if assert.NoError(t, err) {
				assert.Equal(t, 35.0, single.GetSimpleValue())
			}

			all, err := f.FetchAllTypedMetrics(ctx, addr, EngineNameVLLM, "pod", []string{PromptTokenTotal, GenerationTokenTotal})
			require.NoError(t, err)
			require.Empty(t, all.Errors)
			require.Contains(t, all.ModelMetrics, "t/"+PromptTokenTotal)
			require.Contains(t, all.ModelMetrics, "t/"+GenerationTokenTotal)
			assert.Equal(t, 35.0, all.ModelMetrics["t/"+PromptTokenTotal].GetSimpleValue())
			assert.Equal(t, 96.0, all.ModelMetrics["t/"+GenerationTokenTotal].GetSimpleValue())

			families, err := ParseMetricsURLWithContext(ctx, server.URL+"/metrics")
			require.NoError(t, err)
			prompt := families["vllm:prompt_tokens_total"]
			require.Len(t, prompt.GetMetric(), 1)
			assert.Equal(t, dto.MetricType_COUNTER, prompt.GetType())
			assert.Equal(t, 35.0, prompt.Metric[0].GetCounter().GetValue())
		})
	}
}

func TestOpenMetricsFamilies(t *testing.T) {
	data, err := os.ReadFile("testdata/vllm_openmetrics.txt")
	require.NoError(t, err)
	full, err := ParseMetricsFromReader(bytes.NewReader(data))
	require.NoError(t, err)
	const success = "vllm:request_success_total"
	require.NotContains(t, full, "vllm:request_success")
	require.Len(t, full[success].GetMetric(), 2)
	assert.Equal(t, "Count of successfully processed requests.", full[success].GetHelp())
	wantByReason := map[string]float64{"length": 1, "stop": 2}
	for _, sample := range full[success].Metric {
		value, err := GetCounterGaugeValue(sample, full[success].GetType())
		require.NoError(t, err)
		assert.Equal(t, "t", value.Labels["model_name"])
		assert.Equal(t, "0", value.Labels["engine"])
		assert.Equal(t, wantByReason[value.Labels["finished_reason"]], value.Value)
	}

	// Filtering must skip even a malformed sample of an unread counter.
	text := strings.Replace(string(data), "# EOF", "# TYPE unrelated counter\nunrelated_total invalid\n# EOF", 1)
	server := setupMockServer(text, http.StatusOK, 0)
	defer server.Close()
	f := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 5 * time.Second})
	keep := map[string]struct{}{success: {}, "vllm:num_requests_waiting": {}, "vllm:time_to_first_token_seconds": {}}
	filtered, err := f.fetchMetricsFromURL(context.Background(), server.URL, "", keep)
	require.NoError(t, err)
	mergeEngineSeries(full)
	requireSameFamilies(t, full, filtered, keep, "OpenMetrics")
	assert.Len(t, filtered, len(keep))
	assert.Equal(t, dto.MetricType_GAUGE, filtered["vllm:num_requests_waiting"].GetType())
	ttft := filtered["vllm:time_to_first_token_seconds"]
	require.Len(t, ttft.GetMetric(), 1)
	h := ttft.Metric[0].GetHistogram()
	assert.Equal(t, uint64(3), h.GetSampleCount())
	assert.Equal(t, 0.18, h.GetSampleSum())
	assert.Len(t, h.GetBucket(), 2)

	// All five counters from #4025 must reach the gateway's model-scoped result.
	result, err := f.FetchAllTypedMetrics(context.Background(), server.Listener.Addr().String(), EngineNameVLLM, "pod",
		[]string{PromptTokenTotal, GenerationTokenTotal, PrefixCacheQueriesTotal, PrefixCacheHitTotal, NumPreemptionsTotal})
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	for name, want := range map[string]float64{
		PromptTokenTotal: 35, GenerationTokenTotal: 96, PrefixCacheQueriesTotal: 35, PrefixCacheHitTotal: 12, NumPreemptionsTotal: 0,
	} {
		require.Contains(t, result.ModelMetrics, "t/"+name)
		assert.Equal(t, want, result.ModelMetrics["t/"+name].GetSimpleValue(), name)
	}
}

func TestOpenMetricsDoesNotInferUndeclaredCounters(t *testing.T) {
	const text = `vllm:prompt_tokens_total{model_name="t"} 35
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="t"} 2
# EOF
`
	server := setupMockServer(text, http.StatusOK, 0)
	defer server.Close()
	f := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 5 * time.Second})
	all, err := f.FetchAllTypedMetrics(context.Background(), server.Listener.Addr().String(), EngineNameVLLM, "pod",
		[]string{PromptTokenTotal, NumRequestsWaiting})
	require.NoError(t, err)
	assert.NotContains(t, all.ModelMetrics, "t/"+PromptTokenTotal)
	require.Contains(t, all.ModelMetrics, "t/"+NumRequestsWaiting)
	assert.Equal(t, 2.0, all.ModelMetrics["t/"+NumRequestsWaiting].GetSimpleValue())
	require.Len(t, all.Errors, 1)
	assert.ErrorContains(t, all.Errors[0], "vllm:prompt_tokens_total")
	assert.ErrorContains(t, all.Errors[0], "Metric type not supported: UNTYPED")
}

func TestOpenMetricsCounterNames(t *testing.T) {
	// An exporter can expose a gauge ending in _total, or already use
	// classic counter naming. Neither is a reason to add another suffix.
	const text = `# TYPE jobs counter
# HELP jobs Completed jobs.
jobs_total{queue="a_total"} 3
jobs_created{queue="a_total"} 123
# TYPE ready counter
# TYPE ready_total gauge
ready_total 1
# TYPE legacy_total counter
legacy_total 2
# EOF
`
	families, err := ParseMetricsFromReader(strings.NewReader(text))
	require.NoError(t, err)
	require.Len(t, families["jobs_total"].GetMetric(), 1)
	assert.Equal(t, "Completed jobs.", families["jobs_total"].GetHelp())
	assert.Equal(t, 3.0, families["jobs_total"].Metric[0].GetCounter().GetValue())
	assert.Equal(t, dto.MetricType_UNTYPED, families["jobs_created"].GetType())
	assert.Equal(t, dto.MetricType_GAUGE, families["ready_total"].GetType())
	require.Len(t, families["legacy_total"].GetMetric(), 1)
	assert.Equal(t, 2.0, families["legacy_total"].Metric[0].GetCounter().GetValue())
}

func TestClassicCounterAndSeparateTotal(t *testing.T) {
	const text = `# TYPE jobs counter
jobs 2
jobs_total 3
# TYPE other counter
other_total 4
# EOF
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprint(w, text)
	}))
	defer server.Close()
	families, err := ParseMetricsURLWithContext(context.Background(), server.URL)
	require.NoError(t, err)
	require.Len(t, families["jobs"].GetMetric(), 1)
	assert.Equal(t, 2.0, families["jobs"].Metric[0].GetCounter().GetValue())
	assert.Equal(t, dto.MetricType_UNTYPED, families["jobs_total"].GetType())
	assert.Equal(t, dto.MetricType_UNTYPED, families["other_total"].GetType())
}
