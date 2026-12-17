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

package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type stubTelemetryResolverCache struct {
	*cache.Store
	engine        string
	servingConfig string
	gpuType       string
}

func (s *stubTelemetryResolverCache) ResolvedPodEngine(_ *v1.Pod, _ string) string {
	return s.engine
}

func (s *stubTelemetryResolverCache) ResolvedPodServingConfig(_ *v1.Pod, _, _ string) string {
	return s.servingConfig
}

func (s *stubTelemetryResolverCache) ResolvedPodGPUType(_ *v1.Pod) string {
	return s.gpuType
}

func TestNewPerformanceCollector_DisabledRegistersZeroSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := DefaultConfig()
	cfg.Registerer = reg

	pc := NewPerformanceCollector(cfg, nil)
	require.Nil(t, pc)

	// Nil-safe calls must be no-ops.
	pc.RecordArrival("llama-8b", "")
	pc.RecordCompletion(CompletionInput{Model: "llama-8b", Status: CompletionSuccess})
	pc.Close()

	mfs, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, mfs)
}

func TestLoadConfigFromEnv(t *testing.T) {
	t.Setenv(constants.EnvPerfCollectorEnabled, "")
	t.Setenv(constants.EnvPerfCollectorSampleRate, "")
	t.Setenv(constants.EnvPerfCollectorPairedValidation, "")
	t.Setenv(constants.EnvPerfCollectorSinkPath, "")
	t.Setenv(constants.EnvPerfCollectorSinkBufferSize, "")

	cfg := LoadConfigFromEnv()
	require.False(t, cfg.Enabled)
	require.InDelta(t, DefaultSampleRate, cfg.SampleRate, 1e-9)
	require.False(t, cfg.PairedValidationMode)
	require.Empty(t, cfg.SinkPath)
	require.Equal(t, DefaultSinkBufferSize, cfg.SinkBufferSize)

	t.Setenv(constants.EnvPerfCollectorEnabled, "true")
	t.Setenv(constants.EnvPerfCollectorSampleRate, "0")
	t.Setenv(constants.EnvPerfCollectorPairedValidation, "true")
	t.Setenv(constants.EnvPerfCollectorSinkPath, " /tmp/perf.jsonl ")
	t.Setenv(constants.EnvPerfCollectorSinkBufferSize, "512")

	cfg = LoadConfigFromEnv()
	require.True(t, cfg.Enabled)
	require.Equal(t, 0.0, cfg.SampleRate)
	require.True(t, cfg.PairedValidationMode)
	require.Equal(t, "/tmp/perf.jsonl", cfg.SinkPath)
	require.Equal(t, 512, cfg.SinkBufferSize)

	// Invalid values fall back to safe defaults.
	t.Setenv(constants.EnvPerfCollectorEnabled, "invalid")
	t.Setenv(constants.EnvPerfCollectorSampleRate, "1.5")
	t.Setenv(constants.EnvPerfCollectorSinkBufferSize, "-5")
	cfg = LoadConfigFromEnv()
	require.False(t, cfg.Enabled)
	require.InDelta(t, DefaultSampleRate, cfg.SampleRate, 1e-9)
	require.Equal(t, DefaultSinkBufferSize, cfg.SinkBufferSize)

	t.Setenv(constants.EnvPerfCollectorSampleRate, "-0.1")
	require.InDelta(t, DefaultSampleRate, LoadConfigFromEnv().SampleRate, 1e-9)
	t.Setenv(constants.EnvPerfCollectorSampleRate, "NaN")
	require.InDelta(t, DefaultSampleRate, LoadConfigFromEnv().SampleRate, 1e-9)
}

func TestOptionalHelpers_MissingNeqZero(t *testing.T) {
	require.False(t, NewOptionalFloat64(math.NaN()).Valid)
	require.False(t, NewOptionalFloat64(math.Inf(1)).Valid)
	zeroF := NewOptionalFloat64(0)
	require.True(t, zeroF.Valid)
	require.Equal(t, 0.0, zeroF.Value)

	zeroI := NewOptionalInt64(0)
	require.True(t, zeroI.Valid)
	require.Equal(t, int64(0), zeroI.Value)

	// Missing marshals as JSON null; valid 0 marshals as JSON 0.
	b, err := json.Marshal(OptionalFloat64{})
	require.NoError(t, err)
	require.Equal(t, "null", string(b))

	b, err = json.Marshal(OptionalFloat64{Value: math.NaN(), Valid: true})
	require.NoError(t, err)
	require.Equal(t, "null", string(b))

	b, err = json.Marshal(zeroF)
	require.NoError(t, err)
	require.Equal(t, "0", string(b))

	b, err = json.Marshal(OptionalInt64{})
	require.NoError(t, err)
	require.Equal(t, "null", string(b))

	b, err = json.Marshal(zeroI)
	require.NoError(t, err)
	require.Equal(t, "0", string(b))

	b, err = json.Marshal(ProvenanceGatewayObserved)
	require.NoError(t, err)
	require.Equal(t, `"gateway_observed"`, string(b))

	b, err = json.Marshal(CachedTokensEngineUsage)
	require.NoError(t, err)
	require.Equal(t, `"engine_usage"`, string(b))
}

func TestPerformanceCollector_PodTelemetryResolverLabelsAndMetrics(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	resolverCache := &stubTelemetryResolverCache{
		Store:         cache.NewForTest(),
		engine:        "sglang",
		servingConfig: "tp4-spec",
		gpuType:       "nvidia-h100-80gb-hbm3",
	}
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, resolverCache)
	require.NotNil(t, pc)
	defer pc.Close()

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	pc.now = func() time.Time { return t0.Add(250 * time.Millisecond) }

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "qwen-prefill-0",
			Namespace: "default",
			Labels: map[string]string{
				"roleset-name": "qwen-pd",
				"role-name":    "prefill",
			},
		},
	}

	rctx := types.NewRoutingContext(context.Background(), "least-request", "lora-finance", "hi", "req-1", "")
	defer rctx.Delete()
	rctx.BaseModel = "qwen-72b"
	rctx.ReqPath = "/v1/chat/completions?stream=false"
	rctx.RequestTime = t0
	rctx.SetGatewayQueueWait(10 * time.Millisecond)
	rctx.SetTargetPod(pod)

	pc.RecordArrival("qwen-72b", "lora-finance")
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctx,
		Model:           "qwen-72b",
		LoraAdapter:     "lora-finance",
		Status:          CompletionSuccess,
		InputTokens:     120,
		OutputTokens:    45,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})

	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.requestsArrived.WithLabelValues("qwen-72b", "lora-finance")))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"qwen-72b", "lora-finance", "tp4-spec", "nvidia-h100-80gb-hbm3", "sglang", "disaggregated", "success",
	)))
	require.Equal(t, 120.0, testutil.ToFloat64(pc.metrics.tokensTotal.WithLabelValues(
		"qwen-72b", "lora-finance", "tp4-spec", "nvidia-h100-80gb-hbm3", "sglang", "disaggregated", "input",
	)))
	require.Equal(t, 45.0, testutil.ToFloat64(pc.metrics.tokensTotal.WithLabelValues(
		"qwen-72b", "lora-finance", "tp4-spec", "nvidia-h100-80gb-hbm3", "sglang", "disaggregated", "output",
	)))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.fieldObservation.WithLabelValues(
		"qwen-72b", "usage", "engine_usage", "observed",
	)))

	require.Equal(t, uint64(1), histogramSampleCount(t, reg, "aibrix_perf_gateway_e2e_ms"))
	require.InDelta(t, 250.0, histogramSampleSum(t, reg, "aibrix_perf_gateway_e2e_ms"), 1e-6)
	require.Equal(t, uint64(1), histogramSampleCount(t, reg, "aibrix_perf_gateway_queue_wait_ms"))
	require.InDelta(t, 10.0, histogramSampleSum(t, reg, "aibrix_perf_gateway_queue_wait_ms"), 1e-6)
	require.False(t, hasMetricFamily(t, reg, "aibrix_perf_input_tokens"))
	require.False(t, hasMetricFamily(t, reg, "aibrix_perf_output_tokens"))
	require.False(t, metricHasLabel(t, reg, "aibrix_perf_gateway_e2e_ms", "lora_adapter"))
	require.False(t, metricHasLabel(t, reg, "aibrix_perf_gateway_queue_wait_ms", "lora_adapter"))
}

func TestPerformanceCollector_ZeroTokensObservedAndDuplicateRegistration(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	pc1 := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, nil)
	require.NotNil(t, pc1)
	defer pc1.Close()

	// Duplicate registration on the same registry reuses existing collectors,
	// and closing the non-owning second instance leaves pc1's series intact.
	pc2 := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, nil)
	require.NotNil(t, pc2)

	t0 := time.Date(2026, 12, 13, 12, 10, 0, 0, time.UTC)
	pc2.now = func() time.Time { return t0.Add(50 * time.Millisecond) }

	rctx := types.NewRoutingContext(context.Background(), "random", "llama-8b", "hi", "req-zero", "")
	defer rctx.Delete()
	rctx.ReqPath = "/v1/chat/completions"
	rctx.RequestTime = t0
	rctx.SetTargetPod(nil)

	pc2.RecordArrival("llama-8b", "")
	pc2.RecordCompletion(CompletionInput{
		RouterCtx:       rctx,
		Model:           "llama-8b",
		Status:          CompletionSuccess,
		InputTokens:     0,
		OutputTokens:    0,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})

	// Explicit 0/0 tokens must be recorded as observed with both input and output
	// token counter series genuinely materialized at 0.
	require.Equal(t, 2, metricSeriesElements(t, reg, "aibrix_perf_tokens_total"))
	require.Equal(t, 1.0, testutil.ToFloat64(pc1.metrics.fieldObservation.WithLabelValues(
		"llama-8b", "usage", "engine_usage", "observed",
	)))
	require.Equal(t, 0.0, testutil.ToFloat64(pc1.metrics.tokensTotal.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "input",
	)))
	require.Equal(t, 0.0, testutil.ToFloat64(pc1.metrics.tokensTotal.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "output",
	)))
	require.Equal(t, uint64(1), histogramSampleCount(t, reg, "aibrix_perf_gateway_e2e_ms"))

	pc2.Close()
	require.Equal(t, 1.0, testutil.ToFloat64(pc1.metrics.requestsArrived.WithLabelValues("llama-8b", "")))

	pc1.Close()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, mfs)
}

func TestPerformanceCollector_MissingUsageEmbeddingsAndPDFailure(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, nil)
	defer pc.Close()

	t0 := time.Date(2026, 12, 13, 12, 5, 0, 0, time.UTC)
	pc.now = func() time.Time { return t0.Add(100 * time.Millisecond) }

	// 1. RouterNotSet (targetPod == nil) + missing usage on streaming chat.
	rctxNoUsage := types.NewRoutingContext(context.Background(), "", "llama-8b", "hi", "req-no-usage", "")
	defer rctxNoUsage.Delete()
	rctxNoUsage.ReqPath = "/v1/chat/completions"
	rctxNoUsage.Stream = true
	rctxNoUsage.RequestTime = t0
	rctxNoUsage.SetTargetPod(nil)

	pc.RecordArrival("llama-8b", "")
	pc.RecordCompletion(CompletionInput{
		RouterCtx: rctxNoUsage,
		Model:     "llama-8b",
		Status:    CompletionSuccess,
	})

	// 2. RespError on a context suppresses token emission even if caller passed tokens.
	rctxRespErr := types.NewRoutingContext(context.Background(), "", "llama-8b", "hi", "req-resp-err", "")
	defer rctxRespErr.Delete()
	rctxRespErr.ReqPath = "/v1/responses"
	rctxRespErr.RequestTime = t0
	rctxRespErr.RespError = true
	rctxRespErr.SetTargetPod(nil)

	pc.RecordArrival("llama-8b", "")
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxRespErr,
		Model:           "llama-8b",
		Status:          CompletionError,
		InputTokens:     10,
		OutputTokens:    20,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})

	// 3. Error / rejected / cancelled do NOT emit gateway_e2e_ms or tokens or usage-missing.
	for _, st := range []CompletionStatus{CompletionError, CompletionRejected, CompletionCancelled} {
		rctxErr := types.NewRoutingContext(context.Background(), "least-request", "llama-8b", "hi", "req-err", "")
		rctxErr.ReqPath = "/v1/chat/completions"
		rctxErr.RequestTime = t0
		pc.RecordArrival("llama-8b", "")
		pc.RecordCompletion(CompletionInput{
			RouterCtx:       rctxErr,
			Model:           "llama-8b",
			Status:          st,
			InputTokens:     5,
			OutputTokens:    5,
			HasInputTokens:  true,
			HasOutputTokens: true,
		})
		rctxErr.Delete()
	}

	// 4. Non-generative /v1/embeddings with prompt_tokens only records input_tokens
	// without fabricating output_tokens=0 or polluting LLM usage-missing counts.
	rctxEmbed := types.NewRoutingContext(context.Background(), "", "llama-8b", "", "req-embed", "")
	defer rctxEmbed.Delete()
	rctxEmbed.ReqPath = "/v1/embeddings"
	rctxEmbed.RequestTime = t0
	rctxEmbed.SetTargetPod(nil)
	pc.RecordArrival("llama-8b", "")
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxEmbed,
		Model:           "llama-8b",
		Status:          CompletionSuccess,
		InputTokens:     16,
		OutputTokens:    0,
		HasInputTokens:  true,
		HasOutputTokens: false,
	})

	// 5. PD synchronous prefill failure before SetTargetPod keeps deployment_mode="disaggregated".
	rctxPD := types.NewRoutingContext(context.Background(), "pd", "llama-8b", "hi", "req-pd-fail", "")
	defer rctxPD.Delete()
	rctxPD.ReqPath = "/v1/chat/completions"
	rctxPD.ResolvedStrategy = "pd"
	rctxPD.PrefillStartTime = t0.Add(2 * time.Millisecond)
	rctxPD.Engine = "vllm"
	rctxPD.SetTargetPod(nil)
	pc.RecordArrival("llama-8b", "")
	pc.RecordCompletion(CompletionInput{
		RouterCtx: rctxPD,
		Model:     "llama-8b",
		Status:    CompletionError,
	})

	require.Equal(t, 7.0, testutil.ToFloat64(pc.metrics.requestsArrived.WithLabelValues("llama-8b", "")))
	require.Equal(t, 2.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "success",
	)))
	require.Equal(t, 2.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "error",
	)))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "rejected",
	)))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "cancelled",
	)))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "vllm", "disaggregated", "error",
	)))
	// Only the input token series (from /v1/embeddings) should exist; output must never be materialized.
	require.Equal(t, 1, metricSeriesElements(t, reg, "aibrix_perf_tokens_total"))
	require.Equal(t, 16.0, testutil.ToFloat64(pc.metrics.tokensTotal.WithLabelValues(
		"llama-8b", "", "unattributed", "unknown", "unknown", "aggregated", "input",
	)))
	require.Equal(t, 1.0, testutil.ToFloat64(pc.metrics.fieldObservation.WithLabelValues(
		"llama-8b", "usage", "engine_usage", "missing",
	)))
	require.Equal(t, uint64(2), histogramSampleCount(t, reg, "aibrix_perf_gateway_e2e_ms"))
}

func TestPerformanceCollector_HistogramCardinalityDecoupledFromLoRA(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	resolverCache := &stubTelemetryResolverCache{
		Store:         cache.NewForTest(),
		engine:        "vllm",
		servingConfig: "tp2-fp8",
		gpuType:       "nvidia-h100-80gb-hbm3",
	}
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, resolverCache)
	require.NotNil(t, pc)
	defer pc.Close()

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	pc.now = func() time.Time { return t0.Add(300 * time.Millisecond) }
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "vllm-0", Namespace: "default"}}

	const numLoras = 20
	for i := 0; i < numLoras; i++ {
		lora := fmt.Sprintf("lora-%02d", i)
		rctx := types.NewRoutingContext(context.Background(), "least-request", lora, "hi", fmt.Sprintf("req-%d", i), "")
		rctx.BaseModel = "llama-8b"
		rctx.ReqPath = "/v1/chat/completions"
		rctx.RequestTime = t0
		rctx.SetGatewayQueueWait(15 * time.Millisecond)
		rctx.SetTargetPod(pod)
		pc.RecordArrival("llama-8b", lora)
		pc.RecordCompletion(CompletionInput{
			RouterCtx:       rctx,
			Model:           "llama-8b",
			LoraAdapter:     lora,
			Status:          CompletionSuccess,
			InputTokens:     100,
			OutputTokens:    50,
			HasInputTokens:  true,
			HasOutputTokens: true,
		})
		rctx.Delete()
	}

	// Histograms stay at 1 L5 label-set (8 finite buckets -> 11 series each) regardless of LoRA count.
	require.Equal(t, 1, metricSeriesElements(t, reg, "aibrix_perf_gateway_e2e_ms"))
	require.Equal(t, 1, metricSeriesElements(t, reg, "aibrix_perf_gateway_queue_wait_ms"))
	require.Equal(t, uint64(numLoras), histogramSampleCount(t, reg, "aibrix_perf_gateway_e2e_ms"))
	require.Equal(t, uint64(numLoras), histogramSampleCount(t, reg, "aibrix_perf_gateway_queue_wait_ms"))
	require.Equal(t, len(e2eBucketsMs), histogramBucketCount(t, reg, "aibrix_perf_gateway_e2e_ms"))
	require.Equal(t, len(queueWaitBucketsMs), histogramBucketCount(t, reg, "aibrix_perf_gateway_queue_wait_ms"))
	// Counters still preserve per-LoRA attribution.
	require.Equal(t, numLoras, metricSeriesElements(t, reg, "aibrix_perf_requests_arrived_total"))
	require.Equal(t, numLoras, metricSeriesElements(t, reg, "aibrix_perf_requests_completed_total"))
	require.Equal(t, 2*numLoras, metricSeriesElements(t, reg, "aibrix_perf_tokens_total"))
}

func TestPerformanceCollector_ConcurrentRaceAndIdempotentClose(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, nil)

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vllm-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelEngine: "vllm",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name: "vllm",
				Args: []string{"-tp", "2", "--quantization", "fp8"},
			}},
		},
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				pc.RecordArrival("llama-8b", "")
				rctx := types.NewRoutingContext(context.Background(), "least-request", "llama-8b", "hi", "req-race", "")
				rctx.ReqPath = "/v1/chat/completions"
				rctx.SetTargetPod(pod)
				pc.RecordCompletion(CompletionInput{
					RouterCtx:       rctx,
					Model:           "llama-8b",
					Status:          CompletionSuccess,
					InputTokens:     8,
					OutputTokens:    4,
					HasInputTokens:  true,
					HasOutputTokens: true,
				})
				rctx.Delete()
			}
		}()
	}
	wg.Wait()

	require.Equal(t, 200.0, testutil.ToFloat64(pc.metrics.requestsArrived.WithLabelValues("llama-8b", "")))
	require.Equal(t, 200.0, testutil.ToFloat64(pc.metrics.requestsCompleted.WithLabelValues(
		"llama-8b", "", "tp2-fp8", "unknown", "vllm", "aggregated", "success",
	)))

	pc.Close()
	pc.Close()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, mfs)
}

func histogramSampleCount(t *testing.T, reg *prometheus.Registry, metricName string) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == metricName {
			var total uint64
			for _, m := range mf.GetMetric() {
				total += m.GetHistogram().GetSampleCount()
			}
			return total
		}
	}
	return 0
}

func histogramSampleSum(t *testing.T, reg *prometheus.Registry, metricName string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == metricName {
			var total float64
			for _, m := range mf.GetMetric() {
				total += m.GetHistogram().GetSampleSum()
			}
			return total
		}
	}
	return 0
}

func hasMetricFamily(t *testing.T, reg *prometheus.Registry, metricName string) bool {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == metricName {
			return true
		}
	}
	return false
}

func metricHasLabel(t *testing.T, reg *prometheus.Registry, metricName, labelName string) bool {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelName {
					return true
				}
			}
		}
	}
	return false
}

func metricSeriesElements(t *testing.T, reg *prometheus.Registry, metricName string) int {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == metricName {
			return len(mf.GetMetric())
		}
	}
	return 0
}

func histogramBucketCount(t *testing.T, reg *prometheus.Registry, metricName string) int {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == metricName && len(mf.GetMetric()) > 0 {
			return len(mf.GetMetric()[0].GetHistogram().GetBucket())
		}
	}
	return 0
}

func TestPerformanceCollector_CachedTokensNormalizationAndPDAuthoritative(t *testing.T) {
	reg := prometheus.NewRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, &stubTelemetryResolverCache{
		servingConfig: "tp2-awq",
		gpuType:       "nvidia-h100-80gb-hbm3",
		engine:        "vllm",
	})
	defer pc.Close()

	aggPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agg-1", Namespace: "default"}}
	decodePod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "decode-1",
			Namespace: "default",
			Labels:    map[string]string{"roleset-name": "rs-1", "stormservice.orchestration.aibrix.ai/role-name": "decode"},
		},
	}

	// 1. OpenAI inclusive (/v1/chat/completions): 100 input, 40 cached => 60 computed, 100 paired denominator.
	rctxChat := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-chat", "")
	defer rctxChat.Delete()
	rctxChat.ReqPath = "/v1/chat/completions"
	rctxChat.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxChat,
		Model:           "m1",
		Status:          CompletionSuccess,
		InputTokens:     100,
		OutputTokens:    20,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    40,
		HasCachedTokens: true,
	})

	// 2. OpenAI /v1/responses missing cached_tokens: must NOT increment input_with_cache_metrics.
	rctxResp := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-resp", "")
	defer rctxResp.Delete()
	rctxResp.ReqPath = "/v1/responses"
	rctxResp.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxResp,
		Model:           "m1",
		Status:          CompletionSuccess,
		InputTokens:     50,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})

	// 3. Invalid cached_tokens > input_tokens: must NOT clamp to 0; records invalid observation.
	rctxInvalid := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-invalid", "")
	defer rctxInvalid.Delete()
	rctxInvalid.ReqPath = "/v1/completions"
	rctxInvalid.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxInvalid,
		Model:           "m1",
		Status:          CompletionSuccess,
		InputTokens:     30,
		OutputTokens:    5,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    45,
		HasCachedTokens: true,
	})

	// 4. Anthropic disjoint (/v1/messages): input=10, cache_creation=20, cache_read=70 => total=100, computed=30, cached=70.
	rctxAnth := types.NewRoutingContext(context.Background(), "random", "m-anth", "hi", "req-anth", "")
	defer rctxAnth.Delete()
	rctxAnth.ReqPath = "/v1/messages"
	rctxAnth.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctxAnth,
		Model:                    "m-anth",
		Status:                   CompletionSuccess,
		InputTokens:              10,
		OutputTokens:             15,
		HasInputTokens:           true,
		HasOutputTokens:          true,
		CachedTokens:             70,
		HasCachedTokens:          true,
		CacheCreationTokens:      20,
		HasCacheCreationTokens:   true,
		DisjointCacheInputTokens: true,
	})

	// 5. Disaggregated PD (#3873): decode pod reports bogus 100% hit (cached=100), prefill pod reports real cold miss (0).
	rctxPDMiss := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd", "hi", "req-pd-miss", "")
	defer rctxPDMiss.Delete()
	rctxPDMiss.ReqPath = "/v1/chat/completions"
	rctxPDMiss.PrefillStartTime = time.Now().Add(-50 * time.Millisecond)
	rctxPDMiss.PDLeg().SetPrefillCachedTokens(0)
	rctxPDMiss.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxPDMiss,
		Model:           "m-pd",
		Status:          CompletionSuccess,
		InputTokens:     100,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    100, // bogus decode-pod post-KV-transfer cached_tokens
		HasCachedTokens: true,
	})

	// 6. Disaggregated PD (#3873): prefill pod omitted cached_tokens, decode pod reports 100 => must stay missing!
	rctxPDNoPrefill := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd", "hi", "req-pd-missing", "")
	defer rctxPDNoPrefill.Delete()
	rctxPDNoPrefill.ReqPath = "/v1/chat/completions"
	rctxPDNoPrefill.PrefillStartTime = time.Now().Add(-50 * time.Millisecond)
	rctxPDNoPrefill.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxPDNoPrefill,
		Model:           "m-pd",
		Status:          CompletionSuccess,
		InputTokens:     80,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    80, // must be ignored!
		HasCachedTokens: true,
	})

	// 7. Disaggregated PD (#3873): prefill pod reported malformed cached_tokens => must record invalid (not missing, not decode's 60).
	rctxPDInvalid := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd", "hi", "req-pd-invalid", "")
	defer rctxPDInvalid.Delete()
	rctxPDInvalid.ReqPath = "/v1/chat/completions"
	rctxPDInvalid.PrefillStartTime = time.Now().Add(-50 * time.Millisecond)
	rctxPDInvalid.PDLeg().MarkPrefillCachedTokensInvalid()
	rctxPDInvalid.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxPDInvalid,
		Model:           "m-pd",
		Status:          CompletionSuccess,
		InputTokens:     60,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    60, // decode-side count must be ignored
		HasCachedTokens: true,
	})

	// Verify m1 (chat + resp + invalid): total input = 100+50+30 = 180, cached=40, computed=60, paired=100.
	require.Equal(t, 180.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m1", "token_type": "input"}))
	require.Equal(t, 40.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m1", "token_type": "cached_input"}))
	require.Equal(t, 60.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m1", "token_type": "computed_input"}))
	require.Equal(t, 100.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m1", "token_type": "input_with_cache_metrics"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m1", "field": "cached_tokens", "source": "engine_usage", "status": "observed"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m1", "field": "cached_tokens", "source": "engine_usage", "status": "missing"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m1", "field": "cached_tokens", "source": "engine_usage", "status": "invalid"}))

	// Verify Anthropic disjoint normalization.
	require.Equal(t, 100.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-anth", "token_type": "input"}))
	require.Equal(t, 70.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-anth", "token_type": "cached_input"}))
	require.Equal(t, 30.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-anth", "token_type": "computed_input"}))
	require.Equal(t, 100.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-anth", "token_type": "input_with_cache_metrics"}))

	// Verify PD disaggregated (#3873): 0 cached (not 240!), 100 computed, 100 paired denominator, 1 observed + 1 missing + 1 invalid.
	require.Equal(t, 240.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated", "token_type": "input"}))
	require.Equal(t, 0.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated", "token_type": "cached_input"}))
	require.Equal(t, 100.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated", "token_type": "computed_input"}))
	require.Equal(t, 100.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated", "token_type": "input_with_cache_metrics"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-pd", "field": "cached_tokens", "source": "engine_usage", "status": "observed"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-pd", "field": "cached_tokens", "source": "engine_usage", "status": "missing"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-pd", "field": "cached_tokens", "source": "engine_usage", "status": "invalid"}))
}

func TestPerformanceCollector_EngineNativeMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, &stubTelemetryResolverCache{
		servingConfig: "tp2-awq",
		gpuType:       "nvidia-h100-80gb-hbm3",
		engine:        "vllm",
	})
	defer pc.Close()

	aggPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agg-1", Namespace: "default"}}
	decodePod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "decode-1",
			Namespace: "default",
			Labels:    map[string]string{"roleset-name": "rs-1", "stormservice.orchestration.aibrix.ai/role-name": "decode"},
		},
	}

	// 1. Aggregated request with full vLLM engine_native metrics.
	rctx1 := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-en-1", "")
	defer rctx1.Delete()
	rctx1.ReqPath = "/v1/chat/completions"
	rctx1.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctx1,
		Model:           "m1",
		LoraAdapter:     "lora-a",
		Status:          CompletionSuccess,
		InputTokens:     50,
		OutputTokens:    11,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           10,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    40,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      200,
			HasGenerationTimeMs:   true,
			MeanITLMs:             18.5,
			HasMeanITLMs:          true,
		},
	})

	// 2. Aggregated request with mean_itl_ms absent => fallback TPOT = 150 / (6-1) = 30ms.
	rctx2 := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-en-2", "")
	defer rctx2.Delete()
	rctx2.ReqPath = "/v1/chat/completions"
	rctx2.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctx2,
		Model:           "m1",
		Status:          CompletionSuccess,
		InputTokens:     20,
		OutputTokens:    6,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           5,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    25,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      150,
			HasGenerationTimeMs:   true,
		},
	})

	// 3. Single-token output (output=1) & MultiCandidate request without mean_itl_ms must NOT emit fallback TPOT.
	rctxSingle := types.NewRoutingContext(context.Background(), "random", "m-single", "hi", "req-en-single", "")
	defer rctxSingle.Delete()
	rctxSingle.ReqPath = "/v1/chat/completions"
	rctxSingle.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxSingle,
		Model:           "m-single",
		Status:          CompletionSuccess,
		InputTokens:     20,
		OutputTokens:    1,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           2,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    18,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      0,
			HasGenerationTimeMs:   true,
		},
	})

	rctxMulti := types.NewRoutingContext(context.Background(), "random", "m-multi", "hi", "req-en-multi", "")
	defer rctxMulti.Delete()
	rctxMulti.ReqPath = "/v1/chat/completions"
	rctxMulti.MultiCandidate = true
	rctxMulti.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxMulti,
		Model:           "m-multi",
		Status:          CompletionSuccess,
		InputTokens:     20,
		OutputTokens:    20,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			GenerationTimeMs:    200,
			HasGenerationTimeMs: true,
		},
	})

	// 4. Disaggregated PD: only decode-side generation_ms & tpot_ms recorded; queue/prefill/ttft skipped.
	rctxPD := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd", "hi", "req-en-pd", "")
	defer rctxPD.Delete()
	rctxPD.ReqPath = "/v1/chat/completions"
	rctxPD.PrefillStartTime = time.Now().Add(-50 * time.Millisecond)
	rctxPD.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxPD,
		Model:           "m-pd",
		Status:          CompletionSuccess,
		InputTokens:     100,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           3,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    7,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      120,
			HasGenerationTimeMs:   true,
			MeanITLMs:             12,
			HasMeanITLMs:          true,
		},
	})

	// 5. Non-generative endpoint (/v1/embeddings) emits no LLM latency histograms or field_observation.
	rctxEmb := types.NewRoutingContext(context.Background(), "random", "m-emb", "hi", "req-emb", "")
	defer rctxEmb.Delete()
	rctxEmb.ReqPath = "/v1/embeddings"
	rctxEmb.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:      rctxEmb,
		Model:          "m-emb",
		Status:         CompletionSuccess,
		InputTokens:    10,
		HasInputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           5,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    10,
			HasTimeToFirstTokenMs: true,
		},
	})

	// Verify L5 decoupling (no lora_adapter on any new histogram) and 8 finite buckets each.
	for _, metricName := range []string{
		"aibrix_perf_ttft_ms",
		"aibrix_perf_tpot_ms",
		"aibrix_perf_engine_queue_wait_ms",
		"aibrix_perf_prefill_ms",
		"aibrix_perf_generation_ms",
	} {
		require.False(t, metricHasLabel(t, reg, metricName, "lora_adapter"), "%s must not include lora_adapter", metricName)
		require.Equal(t, 8, histogramBucketCount(t, reg, metricName), "%s must have 8 finite buckets", metricName)
	}

	// Verify exact sums/counts on m1 (req1 + req2):
	// queue=10+5=15, prefill=40+25=65, ttft=40+25=65 (time_to_first_token_ms directly, excluding queue_time_ms), gen=200+150=350, tpot=18.5+30=48.5.
	require.Equal(t, uint64(2), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m1", "source": "engine_native"}))
	require.InDelta(t, 65.0, histogramSumForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m1", "source": "engine_native"}), 1e-6)
	require.Equal(t, uint64(2), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m1", "source": "engine_native"}))
	require.InDelta(t, 48.5, histogramSumForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m1", "source": "engine_native"}), 1e-6)
	require.InDelta(t, 15.0, histogramSumForLabels(t, reg, "aibrix_perf_engine_queue_wait_ms", map[string]string{"model": "m1"}), 1e-6)
	require.InDelta(t, 65.0, histogramSumForLabels(t, reg, "aibrix_perf_prefill_ms", map[string]string{"model": "m1"}), 1e-6)
	require.InDelta(t, 350.0, histogramSumForLabels(t, reg, "aibrix_perf_generation_ms", map[string]string{"model": "m1"}), 1e-6)

	// Single-token & multi-candidate omitted TPOT.
	require.Equal(t, uint64(1), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-single", "source": "engine_native"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-single", "source": "engine_native"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-multi", "source": "engine_native"}))

	// Disaggregated PD recorded generation_ms & tpot_ms only, zero queue/prefill/ttft.
	require.Equal(t, uint64(1), histogramCountForLabels(t, reg, "aibrix_perf_generation_ms", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated"}))
	require.Equal(t, uint64(1), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-pd", "deployment_mode": "disaggregated", "source": "engine_native"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-pd"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_prefill_ms", map[string]string{"model": "m-pd"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_engine_queue_wait_ms", map[string]string{"model": "m-pd"}))
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-pd", "field": "engine_metrics", "source": "engine_native", "status": "observed"}))

	// Embeddings emitted zero LLM histograms or engine_metrics field observations.
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-emb"}))
	require.Equal(t, 0.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-emb", "field": "engine_metrics", "source": "engine_native", "status": "observed"}))

	// 6. Combined-pod PD (ResolvedStrategy="pd", PrefillStartTime unset) records cached_tokens and all 5 engine_native histograms.
	rctxCombined := types.NewRoutingContext(context.Background(), types.RouterPD, "m-comb", "hi", "req-en-comb", "")
	defer rctxCombined.Delete()
	rctxCombined.ResolvedStrategy = string(types.RouterPD)
	rctxCombined.ReqPath = "/v1/chat/completions"
	rctxCombined.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxCombined,
		Model:           "m-comb",
		Status:          CompletionSuccess,
		InputTokens:     100,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		CachedTokens:    30,
		HasCachedTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           4,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    16,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      90,
			HasGenerationTimeMs:   true,
			MeanITLMs:             10,
			HasMeanITLMs:          true,
		},
	})
	require.Equal(t, 30.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-comb", "token_type": "cached_input"}))
	require.InDelta(t, 16.0, histogramSumForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-comb", "source": "engine_native"}), 1e-6)
	require.InDelta(t, 4.0, histogramSumForLabels(t, reg, "aibrix_perf_engine_queue_wait_ms", map[string]string{"model": "m-comb"}), 1e-6)
	require.InDelta(t, 10.0, histogramSumForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-comb", "source": "engine_native"}), 1e-6)

	// 6b. time_to_first_token_ms without queue_time_ms still publishes aibrix_perf_ttft_ms{source="engine_native"}.
	rctxNoQueue := types.NewRoutingContext(context.Background(), "random", "m-noq", "hi", "req-en-noq", "")
	defer rctxNoQueue.Delete()
	rctxNoQueue.ReqPath = "/v1/chat/completions"
	rctxNoQueue.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxNoQueue,
		Model:           "m-noq",
		Status:          CompletionSuccess,
		InputTokens:     30,
		OutputTokens:    5,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			TimeToFirstTokenMs:    22,
			HasTimeToFirstTokenMs: true,
		},
	})
	require.InDelta(t, 22.0, histogramSumForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-noq", "source": "engine_native"}), 1e-6)
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_engine_queue_wait_ms", map[string]string{"model": "m-noq"}))

	// 7. Disaggregated PD where decode "metrics" contains only queue/prefill (no generation/mean_itl) => engine_metrics status="missing".
	rctxPDOnlyPrefillFields := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd-empty", "hi", "req-en-pd-empty", "")
	defer rctxPDOnlyPrefillFields.Delete()
	rctxPDOnlyPrefillFields.ReqPath = "/v1/chat/completions"
	rctxPDOnlyPrefillFields.PrefillStartTime = time.Now().Add(-20 * time.Millisecond)
	rctxPDOnlyPrefillFields.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxPDOnlyPrefillFields,
		Model:           "m-pd-empty",
		Status:          CompletionSuccess,
		InputTokens:     50,
		OutputTokens:    5,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           2,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    8,
			HasTimeToFirstTokenMs: true,
		},
	})
	require.Equal(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-pd-empty", "field": "engine_metrics", "source": "engine_native", "status": "missing"}))

	// 8. Disjoint Anthropic int64 overflow must mark cached_tokens invalid and NEVER panic Prometheus Counter.Add.
	rctxOverflow := types.NewRoutingContext(context.Background(), "random", "m-ovf", "hi", "req-ovf", "")
	defer rctxOverflow.Delete()
	rctxOverflow.ReqPath = "/v1/messages"
	rctxOverflow.SetTargetPod(aggPod)
	require.NotPanics(t, func() {
		pc.RecordCompletion(CompletionInput{
			RouterCtx:                rctxOverflow,
			Model:                    "m-ovf",
			Status:                   CompletionSuccess,
			InputTokens:              100,
			OutputTokens:             5,
			HasInputTokens:           true,
			HasOutputTokens:          true,
			CachedTokens:             math.MaxInt64,
			HasCachedTokens:          true,
			DisjointCacheInputTokens: true,
		})
		pc.RecordCompletion(CompletionInput{
			RouterCtx:                rctxOverflow,
			Model:                    "m-ovf",
			Status:                   CompletionSuccess,
			InputTokens:              100,
			OutputTokens:             5,
			HasInputTokens:           true,
			HasOutputTokens:          true,
			CacheCreationTokens:      math.MaxInt64,
			HasCacheCreationTokens:   true,
			DisjointCacheInputTokens: true,
		})
	})
	require.Equal(t, 2.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{"model": "m-ovf", "field": "cached_tokens", "source": "engine_usage", "status": "invalid"}))
	require.Equal(t, 0.0, counterValue(t, reg, "aibrix_perf_tokens_total", map[string]string{"model": "m-ovf", "token_type": "cached_input"}))
}

func histogramCountForLabels(t *testing.T, reg *prometheus.Registry, metricName string, wantLabels map[string]string) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	var total uint64
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), wantLabels) {
				total += m.GetHistogram().GetSampleCount()
			}
		}
	}
	return total
}

func histogramSumForLabels(t *testing.T, reg *prometheus.Registry, metricName string, wantLabels map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	var total float64
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), wantLabels) {
				total += m.GetHistogram().GetSampleSum()
			}
		}
	}
	return total
}

func matchLabels(got []*dto.LabelPair, want map[string]string) bool {
	for k, v := range want {
		found := false
		for _, lp := range got {
			if lp.GetName() == k && lp.GetValue() == v {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func counterValue(t *testing.T, reg *prometheus.Registry, metricName string, wantLabels map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	var total float64
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), wantLabels) {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}
