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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	clientgotesting "k8s.io/client-go/testing"
	custommetricsv1beta2 "k8s.io/metrics/pkg/apis/custom_metrics/v1beta2"
	externalmetricsv1beta1 "k8s.io/metrics/pkg/apis/external_metrics/v1beta1"
	v1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	"k8s.io/metrics/pkg/client/clientset/versioned"
	"k8s.io/metrics/pkg/client/custom_metrics"
	externalmetricsfake "k8s.io/metrics/pkg/client/external_metrics/fake"
	"k8s.io/utils/ptr"
)

func TestRestMetricsFetcher_FetchPodMetrics(t *testing.T) {
	expectedMetricValue := 30.0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := expfmt.MetricFamilyToText(w, &dto.MetricFamily{
			Name: ptr.To("vllm:gpu_cache_usage_perc"),
			Type: dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{
				{
					Gauge: &dto.Gauge{
						Value: ptr.To(expectedMetricValue),
					},
				},
			},
		})
		require.NoError(t, err)
	}))
	defer server.Close()

	ip, port := parseURL(server.URL)
	require.NotEmpty(t, ip)
	require.NotEmpty(t, port)

	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
		Timeout:    time.Second,
		MaxRetries: 0,
	})

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-1",
			Labels: map[string]string{
				constants.ModelLabelEngine: "vllm",
			},
		},
		Status: corev1.PodStatus{
			PodIP: ip,
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.POD,
		TargetMetric:     "gpu_cache_usage_perc",
		Port:             port,
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.NoError(t, err)
	assert.Equal(t, expectedMetricValue, actualMetricValue)
}

func TestRestMetricsFetcher_PodMetricsPath(t *testing.T) {
	const exposition = `# TYPE sglang:num_queue_reqs gauge
sglang:num_queue_reqs{model_name="omni",stage="tts_engine"} 3
# TYPE trtllm_kv_cache_utilization gauge
trtllm_kv_cache_utilization 0.5
`
	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{Timeout: time.Second})
	tests := []struct {
		name, engine, metric string
		path, wantPath       string
		wantValue            float64
	}{
		{"custom", metrics.EngineNameSGLangOmni, metrics.NumRequestsWaiting, "/custom-metrics", "/custom-metrics", 3},
		{"default", metrics.EngineNameSGLangOmni, metrics.NumRequestsWaiting, "", "/metrics", 3},
		{"relative", metrics.EngineNameSGLangOmni, metrics.NumRequestsWaiting, "engine/metrics", "/engine/metrics", 3},
		{"trtllm override", metrics.EngineNameTRTLLM, metrics.KVCacheUsagePerc, "/metrics", "/metrics", 0.5},
		{"trtllm default", metrics.EngineNameTRTLLM, metrics.KVCacheUsagePerc, "", "/prometheus/metrics", 0.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tt.wantPath {
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprint(w, exposition)
			}))
			t.Cleanup(server.Close)
			ip, port := parseURL(server.URL)
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{constants.ModelLabelEngine: tt.engine}},
				Status:     corev1.PodStatus{PodIP: ip},
			}
			value, err := fetcher.FetchPodMetrics(context.Background(), pod, autoscalingv1alpha1.MetricSource{
				MetricSourceType: autoscalingv1alpha1.POD,
				TargetMetric:     tt.metric,
				Port:             port,
				Path:             tt.path,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantValue, value)
		})
	}
}

func TestRestMetricsFetcher_MissingPathDoesNotFallBack(t *testing.T) {
	var missingHits, defaultHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			missingHits.Add(1)
			http.NotFound(w, r)
		case "/metrics":
			defaultHits.Add(1)
			_, _ = fmt.Fprint(w, "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 3\n")
		default:
			t.Errorf("unexpected scrape path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	ip, port := parseURL(server.URL)
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{constants.ModelLabelEngine: metrics.EngineNameVLLM}},
		Status:     corev1.PodStatus{PodIP: ip},
	}
	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{Timeout: time.Second, MaxRetries: 1})
	_, err := fetcher.FetchPodMetrics(context.Background(), pod, autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.POD,
		TargetMetric:     metrics.NumRequestsWaiting,
		Port:             port,
		Path:             "/missing",
	})
	assert.ErrorIs(t, err, metrics.ErrEngineResponseReceived)
	assert.Equal(t, int32(2), missingHits.Load())
	assert.Zero(t, defaultHits.Load())
}

func TestRestMetricsFetcher_ModelServingSignals(t *testing.T) {
	const queued = "gen_ai_server_request_queued"
	const running = "gen_ai_server_request_running"
	tests := []struct {
		name    string
		engine  string
		target  string
		body    string
		want    float64
		wantErr string
	}{
		{
			name:   "vLLM sums independent engines",
			engine: metrics.EngineNameVLLM,
			target: queued,
			body: `# TYPE gen_ai_server_request_queued gauge
gen_ai_server_request_queued{model_name="m",engine="0"} 3
gen_ai_server_request_queued{model_name="m",engine="1"} 7
`,
			want: 10,
		},
		{
			name:   "SGLang counts replicated TP observations once",
			engine: metrics.EngineNameSGLang,
			target: queued,
			body: `# TYPE gen_ai_server_request_queued gauge
gen_ai_server_request_queued{model_name="m",tp_rank="0",pp_rank="0",moe_ep_rank="0"} 7
gen_ai_server_request_queued{model_name="m",tp_rank="1",pp_rank="0",moe_ep_rank="0"} 7
`,
			want: 7,
		},
		{
			name:   "SGLang prefers totals per label set",
			engine: metrics.EngineNameSGLang,
			target: queued,
			body: `# TYPE gen_ai_server_request_queued gauge
gen_ai_server_request_queued{model_name="a",dp_rank="0",tp_rank="1",priority="high"} 5
gen_ai_server_request_queued{model_name="a",dp_rank="0",tp_rank="0",priority=""} 7
gen_ai_server_request_queued{model_name="a",dp_rank="0",tp_rank="1",priority="low"} 2
gen_ai_server_request_queued{model_name="a",dp_rank="1",tp_rank="2",priority="high"} 4
gen_ai_server_request_queued{model_name="a",dp_rank="1",tp_rank="3",priority="high"} 4
gen_ai_server_request_queued{model_name="a",dp_rank="1",tp_rank="2",priority="low"} 1
gen_ai_server_request_queued{model_name="a",dp_rank="1",tp_rank="3",priority="low"} 1
`,
			want: 12,
		},
		{
			name:   "SGLang running total handles omitted priority",
			engine: metrics.EngineNameSGLang,
			target: running,
			body: `# TYPE gen_ai_server_request_running gauge
gen_ai_server_request_running{model_name="m",priority="high"} 1
gen_ai_server_request_running{model_name="m"} 3
gen_ai_server_request_running{model_name="m",priority="low"} 2
`,
			want: 3,
		},
		{
			name:   "zero queue is a valid observation",
			engine: metrics.EngineNameVLLM,
			target: queued,
			body:   "# TYPE gen_ai_server_request_queued gauge\ngen_ai_server_request_queued 0\n",
		},
		{
			name:    "missing queue is a failed observation",
			engine:  metrics.EngineNameSGLang,
			target:  queued,
			body:    "# TYPE gen_ai_server_request_running gauge\ngen_ai_server_request_running 0\n",
			wantErr: "after 1 attempts",
		},
		{
			name:    "histogram requires a scalar query for autoscaling",
			engine:  metrics.EngineNameVLLM,
			target:  "gen_ai_server_time_to_first_token_seconds",
			wantErr: "histogram",
		},
		{
			name:   "native histogram also requires a scalar query",
			engine: metrics.EngineNameVLLM,
			target: metrics.TimeToFirstTokenSeconds,
			body: `# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{model_name="m",le="+Inf"} 2
vllm:time_to_first_token_seconds_sum{model_name="m"} 0.75
vllm:time_to_first_token_seconds_count{model_name="m"} 2
`,
			wantErr: "histogram",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprint(w, tt.body)
			}))
			t.Cleanup(server.Close)
			ip, port := parseURL(server.URL)
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{constants.ModelLabelEngine: tt.engine}},
				Status:     corev1.PodStatus{PodIP: ip},
			}
			fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{Timeout: time.Second})
			value, err := fetcher.FetchPodMetrics(context.Background(), pod, autoscalingv1alpha1.MetricSource{
				MetricSourceType: autoscalingv1alpha1.POD,
				TargetMetric:     tt.target,
				Port:             port,
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, value)
		})
	}
}

func TestRestMetricsFetcher_FetchPodMetrics_VLLMOmni(t *testing.T) {
	const omni = "# TYPE vllm_omni:num_requests_waiting gauge\nvllm_omni:num_requests_waiting{model_name=\"wan21-vace-13b\"} 4\n"
	const vllm = "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting{model_name=\"wan21-vace-13b\"} 0\n"
	tests := []struct {
		name, engine, payload string
		want                  float64
		wantError             bool
	}{
		{name: "unlabeled pure diffusion", payload: omni, want: 4},
		{name: "unlabeled mixed pipeline prefers Omni", payload: vllm + omni, want: 4},
		{name: "explicit Omni mixed pipeline", engine: "vllm-omni", payload: vllm + omni, want: 4},
		{name: "absent queue gauge", payload: "process_start_time_seconds 42\n", wantError: true},
	}
	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{Timeout: time.Second})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(tc.payload))
			}))
			defer server.Close()
			ip, port := parseURL(server.URL)
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "omni-pod"},
				Status:     corev1.PodStatus{PodIP: ip},
			}
			if tc.engine != "" {
				pod.Labels = map[string]string{constants.ModelLabelEngine: tc.engine}
			}
			source := autoscalingv1alpha1.MetricSource{
				MetricSourceType: autoscalingv1alpha1.POD,
				ProtocolType:     autoscalingv1alpha1.HTTP,
				Port:             port,
				Path:             "metrics",
				TargetMetric:     metrics.NumRequestsWaiting,
			}
			got, err := fetcher.FetchPodMetrics(context.Background(), pod, source)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRestMetricsFetcher_FetchPodMetricsIPv6(t *testing.T) {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is not available: %v", err)
	}
	expectedMetricValue := 30.0
	server := &httptest.Server{
		Listener: listener,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := expfmt.MetricFamilyToText(w, &dto.MetricFamily{
				Name: ptr.To("vllm:gpu_cache_usage_perc"),
				Type: dto.MetricType_GAUGE.Enum(),
				Metric: []*dto.Metric{
					{Gauge: &dto.Gauge{Value: ptr.To(expectedMetricValue)}},
				},
			})
			require.NoError(t, err)
		})},
	}
	server.Start()
	defer server.Close()

	ip, port := parseURL(server.URL)
	require.Equal(t, "::1", ip)
	require.NotEmpty(t, port)

	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
		Timeout:    time.Second,
		MaxRetries: 0,
	})
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pod-1",
			Labels: map[string]string{constants.ModelLabelEngine: "vllm"},
		},
		Status: corev1.PodStatus{
			PodIP: ip,
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.POD,
		TargetMetric:     "gpu_cache_usage_perc",
		Port:             port,
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)
	assert.NoError(t, err)
	assert.Equal(t, expectedMetricValue, actualMetricValue)
}

func TestRestMetricsFetcher_UnknownMetricReturnsError(t *testing.T) {
	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
		Timeout:    time.Second,
		MaxRetries: 0,
	})

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-1",
			Labels: map[string]string{
				constants.ModelLabelEngine: "vllm",
			},
		},
		Status: corev1.PodStatus{
			PodIP: "127.0.0.1",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.POD,
		TargetMetric:     "running_requests",
		Port:             "8000",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found in central registry")
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestRestMetricsFetcher_FetchFailureReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	ip, port := parseURL(server.URL)
	require.NotEmpty(t, ip)
	require.NotEmpty(t, port)

	fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
		Timeout:    time.Second,
		MaxRetries: 0,
	})

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-1",
			Labels: map[string]string{
				constants.ModelLabelEngine: "vllm",
			},
		},
		Status: corev1.PodStatus{
			PodIP: ip,
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.POD,
		TargetMetric:     "gpu_cache_usage_perc",
		Port:             port,
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestResourceMetricsFetcher_FetchPodMetrics(t *testing.T) {
	expectedMetricValue := 50000.0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		metric := v1beta1.PodMetrics{
			Containers: []v1beta1.ContainerMetrics{
				{
					Name: "cpu",
					Usage: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("30.0"),
					},
				},
				{
					Name: "cpu",
					Usage: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("20.0"),
					},
				},
			},
		}
		err := json.NewEncoder(w).Encode(metric)
		require.NoError(t, err)
	}))
	defer server.Close()

	metricsClient, err := versioned.NewForConfig(&rest.Config{
		Host: server.URL,
	})
	require.NoError(t, err)
	fetcher := NewResourceMetricsFetcher(metricsClient)

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelEngine: "vllm",
			},
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.RESOURCE,
		TargetMetric:     "cpu",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.NoError(t, err)
	assert.Equal(t, expectedMetricValue, actualMetricValue)
}

func TestResourceMetricsFetcher_FetchPodMetricsMemoryInMiB(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		metric := v1beta1.PodMetrics{
			Containers: []v1beta1.ContainerMetrics{
				{Name: "app", Usage: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}},
				{Name: "sidecar", Usage: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1536Ki")}},
			},
		}
		require.NoError(t, json.NewEncoder(w).Encode(metric))
	}))
	defer server.Close()

	metricsClient, err := versioned.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	fetcher := NewResourceMetricsFetcher(metricsClient)

	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"}}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.RESOURCE,
		TargetMetric:     "memory",
	}

	actual, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	require.NoError(t, err)
	assert.Equal(t, 513.5, actual)
}

func TestResourceMetricsFetcher_NilClientReturnsError(t *testing.T) {
	fetcher := NewResourceMetricsFetcher(nil)
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.RESOURCE,
		TargetMetric:     "cpu",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "kubernetes resource metrics client not initialized")
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestResourceMetricsFetcher_FetchFailureReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	metricsClient, err := versioned.NewForConfig(&rest.Config{
		Host: server.URL,
	})
	require.NoError(t, err)
	fetcher := NewResourceMetricsFetcher(metricsClient)

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.RESOURCE,
		TargetMetric:     "cpu",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestCustomMetricsFetcher_NilClientReturnsError(t *testing.T) {
	fetcher := NewCustomMetricsFetcher(nil)
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.CUSTOM,
		TargetMetric:     "queue_depth",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "kubernetes custom metrics client not initialized")
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestCustomMetricsFetcher_FetchFailureReturnsError(t *testing.T) {
	fetcher := NewCustomMetricsFetcher(&stubCustomMetricsClient{
		err: errors.New("custom metrics api unavailable"),
	})
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.CUSTOM,
		TargetMetric:     "queue_depth",
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "custom metrics api unavailable")
	assert.Equal(t, 0.0, actualMetricValue)
}

// The custom metrics API reports values as resource.Quantity, so a fractional
// reading such as a 0.5 utilization ratio arrives as "500m". The fetcher must
// keep the fraction: rounding it to a whole number would make the autoscaler
// see 1.0 and scale on a load that is twice the real one.
func TestCustomMetricsFetcher_FetchPodMetricsKeepsFractionalValues(t *testing.T) {
	tests := []struct {
		name     string
		quantity string
		want     float64
	}{
		{name: "fraction below one", quantity: "500m", want: 0.5},
		{name: "small fraction", quantity: "200m", want: 0.2},
		{name: "fraction above one", quantity: "1500m", want: 1.5},
		{name: "whole number", quantity: "3", want: 3},
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "default",
		},
	}
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.CUSTOM,
		TargetMetric:     "gpu_utilization_ratio",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := NewCustomMetricsFetcher(&stubCustomMetricsClient{
				value: &custommetricsv1beta2.MetricValue{Value: resource.MustParse(tt.quantity)},
			})

			actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

			assert.NoError(t, err)
			assert.InDelta(t, tt.want, actualMetricValue, 1e-9)
		})
	}
}

func TestExternalMetricsFetcher_FetchPodMetricsFromK8sExternalMetrics(t *testing.T) {
	externalClient := &externalmetricsfake.FakeExternalMetricsClient{}
	externalClient.AddReactor("list", "queue_depth", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		listAction := action.(clientgotesting.ListAction)
		assert.Equal(t, "default", listAction.GetNamespace())
		return true, &externalmetricsv1beta1.ExternalMetricValueList{
			Items: []externalmetricsv1beta1.ExternalMetricValue{
				{
					MetricName: "queue_depth",
					Value:      resource.MustParse("40"),
				},
				{
					MetricName: "queue_depth",
					Value:      resource.MustParse("60"),
				},
			},
		}, nil
	})

	fetcher := NewExternalMetricsFetcherWithClients(nil, externalClient)
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.EXTERNAL,
		TargetMetric:     "queue_depth",
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-source",
			Namespace: "default",
		},
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.NoError(t, err)
	assert.Equal(t, 100.0, actualMetricValue)
}

func TestExternalMetricsFetcher_FetchPodMetricsReturnsErrorForEmptyExternalMetrics(t *testing.T) {
	externalClient := &externalmetricsfake.FakeExternalMetricsClient{}
	externalClient.AddReactor("list", "queue_depth", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		return true, &externalmetricsv1beta1.ExternalMetricValueList{}, nil
	})

	fetcher := NewExternalMetricsFetcherWithClients(nil, externalClient)
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.EXTERNAL,
		TargetMetric:     "queue_depth",
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-source",
			Namespace: "default",
		},
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no external metric values")
	assert.Equal(t, 0.0, actualMetricValue)
}

func TestExternalMetricsFetcher_FetchPodMetricsReturnsErrorWithoutK8sExternalMetricsClient(t *testing.T) {
	fetcher := NewExternalMetricsFetcher()
	source := autoscalingv1alpha1.MetricSource{
		MetricSourceType: autoscalingv1alpha1.EXTERNAL,
		TargetMetric:     "queue_depth",
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-source",
			Namespace: "default",
		},
	}

	actualMetricValue, err := fetcher.FetchPodMetrics(context.TODO(), pod, source)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "kubernetes external.metrics client not initialized")
	assert.Equal(t, 0.0, actualMetricValue)
}

func parseURL(rawURL string) (string, string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}
	return u.Hostname(), u.Port()
}

type stubCustomMetricsClient struct {
	value *custommetricsv1beta2.MetricValue
	err   error
}

func (s *stubCustomMetricsClient) RootScopedMetrics() custom_metrics.MetricsInterface {
	return s
}

func (s *stubCustomMetricsClient) NamespacedMetrics(string) custom_metrics.MetricsInterface {
	return s
}

func (s *stubCustomMetricsClient) GetForObject(schema.GroupKind, string, string, labels.Selector) (*custommetricsv1beta2.MetricValue, error) {
	return s.value, s.err
}

func (s *stubCustomMetricsClient) GetForObjects(schema.GroupKind, labels.Selector, string, labels.Selector) (*custommetricsv1beta2.MetricValueList, error) {
	return nil, s.err
}

// TestRestMetricsFetcher_RejectsNonFiniteValues checks that a pod scrape whose
// value is NaN, +Inf or -Inf is reported as a failed scrape instead of being
// returned as a sample, which would poison the autoscaler's metric windows.
func TestRestMetricsFetcher_RejectsNonFiniteValues(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    float64
		wantErr bool
	}{
		{name: "finite", value: "0.9", want: 0.9},
		{name: "NaN", value: "NaN", wantErr: true},
		{name: "+Inf", value: "+Inf", wantErr: true},
		{name: "-Inf", value: "-Inf", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, "# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc %s\n", tt.value)
			}))
			t.Cleanup(server.Close)
			ip, port := parseURL(server.URL)
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Labels: map[string]string{constants.ModelLabelEngine: metrics.EngineNameVLLM}},
				Status:     corev1.PodStatus{PodIP: ip},
			}
			fetcher := NewRestMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{Timeout: time.Second, MaxRetries: 0})
			value, err := fetcher.FetchPodMetrics(context.Background(), pod, autoscalingv1alpha1.MetricSource{
				MetricSourceType: autoscalingv1alpha1.POD,
				TargetMetric:     "gpu_cache_usage_perc",
				Port:             port,
			})
			if tt.wantErr {
				require.Error(t, err, "a %s scrape must be rejected", tt.name)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, value)
		})
	}
}
