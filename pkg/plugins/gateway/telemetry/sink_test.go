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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type sliceSink struct {
	mu      sync.Mutex
	records []RequestPerformanceRecord
}

func (s *sliceSink) Record(rec RequestPerformanceRecord) {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
}

func (s *sliceSink) snapshot() []RequestPerformanceRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RequestPerformanceRecord, len(s.records))
	copy(out, s.records)
	return out
}

type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type nthFailWriter struct {
	failOnWrite int // 1-indexed write call that fails (<=0 never fails)
	writes      int
	mu          sync.Mutex
	buf         bytes.Buffer
}

func (w *nthFailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.failOnWrite > 0 && w.writes == w.failOnWrite {
		return 0, errors.New("write error on nth flush")
	}
	return w.buf.Write(p)
}

type transientFailWriter struct {
	failRemaining int
	mu            sync.Mutex
	buf           bytes.Buffer
}

func (w *transientFailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failRemaining > 0 {
		w.failRemaining--
		return 0, errors.New("transient enospc")
	}
	return w.buf.Write(p)
}

type stubSnapshotCache struct {
	cache.Cache
	approxRunning map[string]int64
	records       map[string]cache.MetricRecord
}

func (s *stubSnapshotCache) GetPodsRunningRequestsApprox(pods []*v1.Pod) map[string]int64 {
	out := make(map[string]int64, len(pods))
	for _, p := range pods {
		if p == nil {
			continue
		}
		k := utils.GeneratePodKey(p.Namespace, p.Name)
		if v, ok := s.approxRunning[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (s *stubSnapshotCache) GetMetricRecordByPod(_, _, _ string) (cache.MetricRecord, error) {
	return cache.MetricRecord{}, &cache.MetricNotFoundError{}
}

func (s *stubSnapshotCache) GetMetricRecordByPodModel(podName, podNamespace, modelName, metricName string) (cache.MetricRecord, error) {
	key := podNamespace + "/" + podName + ":" + modelName + ":" + metricName
	if rec, ok := s.records[key]; ok {
		return rec, nil
	}
	return cache.MetricRecord{}, &cache.MetricNotFoundError{}
}

type stubSinglePodSnapshotCache struct {
	*stubSnapshotCache
}

func (s *stubSinglePodSnapshotCache) GetPodRunningRequestsApprox(pod *v1.Pod) (int64, bool) {
	if pod == nil {
		return 0, false
	}
	v, ok := s.approxRunning[utils.GeneratePodKey(pod.Namespace, pod.Name)]
	return v, ok
}

func TestPerformanceCollector_SampleRequestDeterministic(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	pcZero := NewPerformanceCollector(Config{Enabled: true, SampleRate: 0.0, Registerer: reg}, nil)
	defer pcZero.Close()
	for i := 0; i < 100; i++ {
		require.False(t, pcZero.SampleRequest())
	}

	reg2 := prometheus.NewPedanticRegistry()
	pcOne := NewPerformanceCollector(Config{Enabled: true, SampleRate: 1.0, Registerer: reg2}, nil)
	defer pcOne.Close()
	for i := 0; i < 100; i++ {
		require.True(t, pcOne.SampleRequest())
	}

	reg3 := prometheus.NewPedanticRegistry()
	pcTenth := NewPerformanceCollector(Config{Enabled: true, SampleRate: 0.1, Registerer: reg3}, nil)
	defer pcTenth.Close()
	hits := 0
	var perPod [10]int
	for i := 0; i < 10000; i++ {
		if pcTenth.SampleRequest() {
			hits++
			perPod[i%10]++
		}
	}
	require.InDelta(t, 1000.0, float64(hits), 100.0)
	// Anti-aliasing check: under 10-pod round-robin, every pod must receive samples.
	for i, c := range perPod {
		require.Greater(t, c, 40, "pod %d starved by periodic sampling aliasing", i)
	}

	reg4 := prometheus.NewPedanticRegistry()
	pcQuarter := NewPerformanceCollector(Config{Enabled: true, SampleRate: 0.25, Registerer: reg4}, nil)
	defer pcQuarter.Close()
	hits = 0
	for i := 0; i < 4000; i++ {
		if pcQuarter.SampleRequest() {
			hits++
		}
	}
	require.InDelta(t, 1000.0, float64(hits), 100.0)

	// DefaultConfig() sets production sampling and buffer defaults.
	dc := DefaultConfig()
	require.False(t, dc.Enabled)
	require.InDelta(t, DefaultSampleRate, dc.SampleRate, 1e-9)
	require.Equal(t, DefaultSinkBufferSize, dc.SinkBufferSize)
}

func TestPerformanceCollector_GatewayObservedAndConcurrencyAndPaired(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	sink := &sliceSink{}

	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	aggPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "agg-0",
			Namespace: "default",
			Labels: map[string]string{
				"model.aibrix.ai/engine": "sglang",
			},
		},
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-L4",
			},
			Containers: []v1.Container{{
				Name: "sglang",
				Args: []string{"--tp-size", "2"},
			}},
		},
	}
	podKey := utils.GeneratePodKey(aggPod.Namespace, aggPod.Name)
	snapCache := &stubSinglePodSnapshotCache{
		stubSnapshotCache: &stubSnapshotCache{
			Cache:         cache.NewForTest(),
			approxRunning: map[string]int64{podKey: 6}, // 5 other running -> total 6 (bucket "5-8")
			records: map[string]cache.MetricRecord{
				"default/agg-0:m1:" + metrics.NumRequestsWaiting: {
					Value:     &metrics.SimpleMetricValue{Value: 2},
					Timestamp: t0.Add(-500 * time.Millisecond),
				},
				"default/agg-0:m1:" + metrics.KVCacheUsagePerc: {
					Value:     &metrics.SimpleMetricValue{Value: 0.42},
					Timestamp: t0.Add(-250 * time.Millisecond),
				},
			},
		},
	}

	pc := NewPerformanceCollector(Config{
		Enabled:    true,
		SampleRate: 1.0,
		Sink:       sink,
		Registerer: reg,
	}, snapCache)
	defer pc.Close()
	pc.now = func() time.Time { return t0 }

	// SnapshotReplica excludes self (6-1=5) and reads waiting + KV with ages.
	dispatchSnap := pc.SnapshotReplica(aggPod, "m1", true, true, true)
	require.True(t, dispatchSnap.Running.Valid)
	require.Equal(t, int64(5), dispatchSnap.Running.Value)
	require.True(t, dispatchSnap.Waiting.Valid)
	require.Equal(t, int64(2), dispatchSnap.Waiting.Value)
	require.Equal(t, int64(500), dispatchSnap.WaitingAgeMs.Value)
	require.True(t, dispatchSnap.KVCacheUsage.Valid)
	require.InDelta(t, 0.42, dispatchSnap.KVCacheUsage.Value, 1e-9)
	require.Equal(t, int64(250), dispatchSnap.KVCacheUsageAgeMs.Value)

	// Without includeWaiting/includeKV (unsampled hot path), only Running is populated.
	fastSnap := pc.SnapshotReplica(aggPod, "m1", false, false, true)
	require.True(t, fastSnap.Running.Valid)
	require.Equal(t, int64(5), fastSnap.Running.Value)
	require.False(t, fastSnap.Waiting.Valid)
	require.False(t, fastSnap.KVCacheUsage.Valid)

	// 1. Streaming gateway_observed fallback (no engine_native):
	//    ingress at t0-20ms, dispatch at t0, first output at t0+80ms, visible at t0+110ms, last output at t0+280ms, 11 output tokens.
	//    TTFT = 80ms, VisibleTTFT = 110ms, Gen = 200ms, TPOT = 200 / (11-1) = 20ms.
	//    FirstTokenSnapshot otherRunning=5, EndSnapshot otherRunning=7 => midpoint total = 0.5*(5+7)+1 = 7.0 (bucket "5-8").
	snapCache.approxRunning[podKey] = 8 // EndSnapshot: 8-1 = 7 other running
	pc.now = func() time.Time { return t0.Add(300 * time.Millisecond) }

	rctx1 := types.NewRoutingContext(context.Background(), "load-balance", "m1", "hi", "req-gw-1", "")
	defer rctx1.Delete()
	rctx1.ReqPath = "/v1/chat/completions"
	rctx1.RequestTime = t0.Add(-5 * time.Millisecond)
	rctx1.RoutingStartTime = t0.Add(-20 * time.Millisecond)
	rctx1.SetTargetPod(aggPod)

	firstTokSnap := ReplicaSnapshot{Running: NewOptionalInt64(5), Waiting: NewOptionalInt64(1), WaitingAgeMs: NewOptionalInt64(200)}
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctx1,
		Model:                    "m1",
		LoraAdapter:              "lora-x",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0,
		RequestCountAdded:        true,
		FirstGeneratedOutputTime: t0.Add(80 * time.Millisecond),
		FirstVisibleContentTime:  t0.Add(110 * time.Millisecond),
		LastGeneratedOutputTime:  t0.Add(280 * time.Millisecond),
		TrackLastOutput:          true,
		Sampled:                  true,
		SampledSet:               true,
		DispatchSnapshot:         dispatchSnap,
		FirstTokenSnapshot:       firstTokSnap,
		InputTokens:              100,
		OutputTokens:             11,
		HasInputTokens:           true,
		HasOutputTokens:          true,
	})

	require.Equal(t, uint64(1), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "serving_config": "tp2", "gpu_type": "nvidia-l4",
	}))
	require.InDelta(t, 80.0, histogramSumForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{
		"model": "m1", "source": sourceGatewayObserved,
	}), 1e-6)
	require.InDelta(t, 20.0, histogramSumForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{
		"model": "m1", "source": sourceGatewayObserved,
	}), 1e-6)

	// Graph 4 concurrency counters (L5 + source + concurrency_bucket, NO lora_adapter).
	require.InDelta(t, 80.0, counterValue(t, reg, "aibrix_perf_concurrency_ttft_ms_sum", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "concurrency_bucket": "5-8",
	}), 1e-6)
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_concurrency_ttft_count", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "concurrency_bucket": "5-8",
	}), 1e-6)
	require.InDelta(t, 20.0, counterValue(t, reg, "aibrix_perf_concurrency_tpot_ms_sum", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "concurrency_bucket": "5-8",
	}), 1e-6)
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_concurrency_tpot_count", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "concurrency_bucket": "5-8",
	}), 1e-6)
	require.InDelta(t, 7.0, counterValue(t, reg, "aibrix_perf_concurrency_running_sum", map[string]string{
		"model": "m1", "source": sourceGatewayObserved, "concurrency_bucket": "5-8",
	}), 1e-6)

	// Verify L5 decoupling on Graph 4 counters (no lora_adapter label).
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if strings.HasPrefix(mf.GetName(), "aibrix_perf_concurrency_") {
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					require.NotEqual(t, "lora_adapter", lp.GetName(), "%s must not carry lora_adapter", mf.GetName())
				}
			}
		}
	}

	// Verify sink record values & missing != 0 invariant.
	recs := sink.snapshot()
	require.Len(t, recs, 1)
	rec := recs[0]
	require.Equal(t, ProvenanceGatewayObserved, rec.Provenance)
	require.Equal(t, podKey, rec.PodKey)
	require.Equal(t, "load-balance", rec.RoutingStrategy)
	require.True(t, rec.TTFTMs.Valid)
	require.Equal(t, rctx1.RoutingStartTime, rec.RequestArrivalTime)
	require.Equal(t, t0, rec.RequestDispatchTime)
	require.InDelta(t, 320.0, rec.GatewayE2EMs.Value, 1e-6)
	require.InDelta(t, 80.0, rec.TTFTMs.Value, 1e-6)
	require.True(t, rec.VisibleTTFTMs.Valid)
	require.InDelta(t, 110.0, rec.VisibleTTFTMs.Value, 1e-6)
	require.True(t, rec.TPOTMs.Valid)
	require.InDelta(t, 20.0, rec.TPOTMs.Value, 1e-6)
	require.True(t, rec.GenerationTimeMs.Valid)
	require.InDelta(t, 200.0, rec.GenerationTimeMs.Value, 1e-6)
	require.False(t, rec.EngineQueueWaitMs.Valid)
	require.False(t, rec.PrefillTimeMs.Valid)
	require.False(t, rec.EngineE2EMs.Valid)
	require.Nil(t, rec.Estimated)
	require.Equal(t, int64(5), rec.RunningAtRoute.Value)
	require.Equal(t, int64(5), rec.RunningAtFirstToken.Value)
	require.Equal(t, int64(7), rec.RunningAtEnd.Value)

	// 2. Merged-chunk SSE burst (< 10ms across >= 4 output tokens) suppresses BOTH TTFT and TPOT.
	rctxMerged := types.NewRoutingContext(context.Background(), "random", "m-merged", "hi", "req-merged", "")
	defer rctxMerged.Delete()
	rctxMerged.ReqPath = "/v1/chat/completions"
	rctxMerged.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctxMerged,
		Model:                    "m-merged",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0,
		FirstGeneratedOutputTime: t0.Add(50 * time.Millisecond),
		LastGeneratedOutputTime:  t0.Add(55 * time.Millisecond), // 5ms < 10ms
		TrackLastOutput:          true,
		OutputTokens:             10,
		HasOutputTokens:          true,
		InputTokens:              20,
		HasInputTokens:           true,
	})
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-merged"}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-merged"}))
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-merged", "field": "ttft", "source": sourceGatewayObserved, "status": "ineligible",
	}), 1e-6)
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-merged", "field": "tpot", "source": sourceGatewayObserved, "status": "ineligible",
	}), 1e-6)

	// 2b. Unsampled stream (TrackLastOutput=false) merged-chunk burst (< 10ms between
	//     FirstGeneratedOutputTime and CompletionTime across >= 4 tokens) MUST also suppress TTFT!
	rctxUnsampledMerged := types.NewRoutingContext(context.Background(), "random", "m-unsampled-merged", "hi", "req-um", "")
	defer rctxUnsampledMerged.Delete()
	rctxUnsampledMerged.ReqPath = "/v1/chat/completions"
	rctxUnsampledMerged.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctxUnsampledMerged,
		Model:                    "m-unsampled-merged",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0,
		FirstGeneratedOutputTime: t0.Add(296 * time.Millisecond), // CompletionTime is t0+300ms => 4ms < 10ms!
		TrackLastOutput:          false,
		Sampled:                  false,
		SampledSet:               true,
		OutputTokens:             10,
		HasOutputTokens:          true,
		InputTokens:              20,
		HasInputTokens:           true,
	})
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-unsampled-merged"}))
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-unsampled-merged", "field": "ttft", "source": sourceGatewayObserved, "status": "ineligible",
	}), 1e-6)

	// 2c. Non-streaming unsampled request must NOT inflate tpot/gateway_observed/ineligible.
	rctxNonStreamUnsampled := types.NewRoutingContext(context.Background(), "random", "m-ns-unsampled", "hi", "req-ns", "")
	defer rctxNonStreamUnsampled.Delete()
	rctxNonStreamUnsampled.ReqPath = "/v1/chat/completions"
	rctxNonStreamUnsampled.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctxNonStreamUnsampled,
		Model:           "m-ns-unsampled",
		Status:          CompletionSuccess,
		Stream:          false,
		Sampled:         false,
		SampledSet:      true,
		InputTokens:     10,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})
	require.InDelta(t, 0.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-ns-unsampled", "field": "tpot", "source": sourceGatewayObserved, "status": "ineligible",
	}), 1e-6)

	// 2d. Pre-dispatch rejected / already-decremented cancelled request (RequestCountAdded=false)
	//     does NOT subtract self from RunningAtEnd.
	rctxRej := types.NewRoutingContext(context.Background(), "random", "m-rej", "hi", "req-rej", "")
	defer rctxRej.Delete()
	rctxRej.ReqPath = "/v1/chat/completions"
	rctxRej.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:         rctxRej,
		Model:             "m-rej",
		Status:            CompletionRejected,
		RequestCountAdded: false,
		Sampled:           true,
		SampledSet:        true,
	})
	recsAfterRej := sink.snapshot()
	require.Equal(t, int64(8), recsAfterRej[len(recsAfterRej)-1].RunningAtEnd.Value)

	// 3. OutputTokens < 4 & MultiCandidate: TTFT still emitted, TPOT marked ineligible.
	rctxShort := types.NewRoutingContext(context.Background(), "random", "m-short", "hi", "req-short", "")
	defer rctxShort.Delete()
	rctxShort.RequestTime = t0
	rctxShort.ReqPath = "/v1/chat/completions"
	rctxShort.SetTargetPod(aggPod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctxShort,
		Model:                    "m-short",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0,
		FirstGeneratedOutputTime: t0.Add(40 * time.Millisecond),
		LastGeneratedOutputTime:  t0.Add(90 * time.Millisecond),
		TrackLastOutput:          true,
		OutputTokens:             3,
		HasOutputTokens:          true,
		InputTokens:              10,
		HasInputTokens:           true,
	})
	require.Equal(t, uint64(1), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-short", "source": sourceGatewayObserved}))
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{"model": "m-short"}))
	require.InDelta(t, 1.0, counterValue(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-short", "field": "tpot", "source": sourceGatewayObserved, "status": "ineligible",
	}), 1e-6)

	// 4. Disaggregated PD: gateway-observed TTFT starts at prefill dispatch,
	//    while decode-side engine_native TPOT takes precedence over gateway_observed TPOT.
	decodePod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pd-decode-0",
			Namespace: "default",
			Labels: map[string]string{
				"roleset-name": "rs-pd",
				"stormservice.orchestration.aibrix.ai/role-name": "decode",
				"model.aibrix.ai/engine":                         "vllm",
			},
		},
	}
	rctxPD := types.NewRoutingContext(context.Background(), types.RouterPD, "m-pd", "hi", "req-pd", "")
	defer rctxPD.Delete()
	rctxPD.ReqPath = "/v1/chat/completions"
	rctxPD.RoutingStartTime = t0.Add(-40 * time.Millisecond)
	rctxPD.RequestTime = t0.Add(-10 * time.Millisecond)
	rctxPD.PrefillStartTime = t0
	rctxPD.SetTargetPod(decodePod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:                rctxPD,
		Model:                    "m-pd",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0.Add(90 * time.Millisecond), // after prefill; PrefillStartTime must win!
		FirstGeneratedOutputTime: t0.Add(120 * time.Millisecond),
		LastGeneratedOutputTime:  t0.Add(320 * time.Millisecond),
		TrackLastOutput:          true,
		OutputTokens:             11,
		HasOutputTokens:          true,
		InputTokens:              100,
		HasInputTokens:           true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           2,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    8,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      195,
			HasGenerationTimeMs:   true,
			MeanITLMs:             19.5,
			HasMeanITLMs:          true,
		},
	})
	// Prefill starts 40 ms after ingress and 90 ms before decode dispatch.
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{"model": "m-pd", "source": sourceEngineNative}))
	require.InDelta(t, 120.0, histogramSumForLabels(t, reg, "aibrix_perf_ttft_ms", map[string]string{
		"model": "m-pd", "source": sourceGatewayObserved, "deployment_mode": "disaggregated",
	}), 1e-6)
	// Decode-side engine_native TPOT emitted; gateway_observed TPOT skipped when pairedValidationMode=false.
	require.InDelta(t, 19.5, histogramSumForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{
		"model": "m-pd", "source": sourceEngineNative, "deployment_mode": "disaggregated",
	}), 1e-6)
	require.Equal(t, uint64(0), histogramCountForLabels(t, reg, "aibrix_perf_tpot_ms", map[string]string{
		"model": "m-pd", "source": sourceGatewayObserved,
	}))
}

func TestPerformanceCollector_EngineNativeAutoSkipAndPairedValidationMode(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	now := t0
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "vllm-0", Namespace: "default"}}
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)

	// Non-paired mode: auto-skips LastGeneratedOutputTime once engine_native is seen on (podKey, endpoint),
	// and re-enables after engineNativeActiveTTL expires.
	reg := prometheus.NewPedanticRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, SampleRate: 1.0, Registerer: reg}, nil)
	defer pc.Close()
	pc.now = func() time.Time { return now }

	require.True(t, pc.ShouldTrackLastOutput(podKey, "/v1/chat/completions", true))
	require.False(t, pc.ShouldTrackLastOutput(podKey, "/v1/chat/completions", false))
	require.False(t, pc.ShouldTrackLastOutput(podKey, "/v1/embeddings", true))

	rctx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "req-en", "")
	defer rctx.Delete()
	rctx.RequestTime = t0
	rctx.ReqPath = "/v1/chat/completions"
	rctx.SetTargetPod(pod)
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctx,
		Model:           "m1",
		Status:          CompletionSuccess,
		Stream:          true,
		InputTokens:     50,
		OutputTokens:    10,
		HasInputTokens:  true,
		HasOutputTokens: true,
		EngineNative: &EngineNativeMetrics{
			TimeToFirstTokenMs:    25,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      180,
			HasGenerationTimeMs:   true,
			MeanITLMs:             20,
			HasMeanITLMs:          true,
		},
	})
	// Now auto-skipped on /v1/chat/completions, but NOT on /v1/messages!
	require.False(t, pc.ShouldTrackLastOutput(podKey, "/v1/chat/completions", true))
	require.True(t, pc.ShouldTrackLastOutput(podKey, "/v1/messages", true))

	// After TTL expires, tracking re-enables automatically.
	now = t0.Add(engineNativeActiveTTL + time.Second)
	require.True(t, pc.ShouldTrackLastOutput(podKey, "/v1/chat/completions", true))

	// Eviction sweep: fill table to cap with expired entries, advance past TTL+sweep interval,
	// and verify a new pod can be inserted and tracked.
	for i := 0; i < maxEngineNativeEntries; i++ {
		pc.markEngineNativeActive(fmt.Sprintf("ns/old-%d", i), "/v1/chat/completions", t0)
	}
	require.Equal(t, int64(maxEngineNativeEntries), pc.engineNativeCount.Load())
	pc.engineNativeLastSweep.Store(0)
	now = t0.Add(engineNativeActiveTTL + 2*time.Minute)
	pc.markEngineNativeActive("ns/new-pod", "/v1/chat/completions", now)
	require.True(t, pc.isEngineNativeActive("ns/new-pod", "/v1/chat/completions"))
	require.Equal(t, int64(1), pc.engineNativeCount.Load())

	// PairedValidationMode=true: never skips LastGeneratedOutputTime and emits BOTH sources + both sink fields.
	regPaired := prometheus.NewPedanticRegistry()
	sink := &sliceSink{}
	pcPaired := NewPerformanceCollector(Config{
		Enabled:              true,
		SampleRate:           1.0,
		PairedValidationMode: true,
		Sink:                 sink,
		Registerer:           regPaired,
	}, nil)
	defer pcPaired.Close()
	pcPaired.now = func() time.Time { return t0.Add(300 * time.Millisecond) }

	rctx.RoutingStartTime = t0.Add(-20 * time.Millisecond)
	pcPaired.RecordCompletion(CompletionInput{
		RouterCtx:                rctx,
		Model:                    "m1",
		Status:                   CompletionSuccess,
		Stream:                   true,
		DispatchTime:             t0,
		FirstGeneratedOutputTime: t0.Add(30 * time.Millisecond),
		LastGeneratedOutputTime:  t0.Add(230 * time.Millisecond),
		TrackLastOutput:          true,
		Sampled:                  true,
		SampledSet:               true,
		InputTokens:              50,
		OutputTokens:             11,
		HasInputTokens:           true,
		HasOutputTokens:          true,
		EngineNative: &EngineNativeMetrics{
			QueueTimeMs:           4,
			HasQueueTimeMs:        true,
			TimeToFirstTokenMs:    25,
			HasTimeToFirstTokenMs: true,
			GenerationTimeMs:      198,
			HasGenerationTimeMs:   true,
			MeanITLMs:             19.8,
			HasMeanITLMs:          true,
		},
	})
	require.True(t, pcPaired.ShouldTrackLastOutput(podKey, "/v1/chat/completions", true))
	require.InDelta(t, 25.0, histogramSumForLabels(t, regPaired, "aibrix_perf_ttft_ms", map[string]string{"model": "m1", "source": sourceEngineNative}), 1e-6)
	require.InDelta(t, 30.0, histogramSumForLabels(t, regPaired, "aibrix_perf_ttft_ms", map[string]string{"model": "m1", "source": sourceGatewayObserved}), 1e-6)
	require.InDelta(t, 19.8, histogramSumForLabels(t, regPaired, "aibrix_perf_tpot_ms", map[string]string{"model": "m1", "source": sourceEngineNative}), 1e-6)
	require.InDelta(t, 20.0, histogramSumForLabels(t, regPaired, "aibrix_perf_tpot_ms", map[string]string{"model": "m1", "source": sourceGatewayObserved}), 1e-6)

	recs := sink.snapshot()
	require.Len(t, recs, 1)
	require.Equal(t, ProvenanceEngineNative, recs[0].Provenance)
	require.InDelta(t, 25.0, recs[0].TTFTMs.Value, 1e-6)
	require.InDelta(t, 19.8, recs[0].TPOTMs.Value, 1e-6)
	require.InDelta(t, 30.0, recs[0].GatewayObservedTTFTMs.Value, 1e-6)
	require.InDelta(t, 320.0, recs[0].GatewayE2EMs.Value, 1e-6)
	require.InDelta(t, 20.0, recs[0].GatewayObservedTPOTMs.Value, 1e-6)
	require.InDelta(t, 227.0, recs[0].EngineE2EMs.Value, 1e-6)
}

func TestPerformanceCollector_SnapshotReplicaFallbackInterfaces(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "v0-pod", Namespace: "ns"}}
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)

	// Only implements ApproxRunningRequestsProvider (not PodApproxRunningRequestsProvider)
	// and legacy GPUCacheUsagePerc (not KVCacheUsagePerc).
	fallbackCache := &stubSnapshotCache{
		Cache:         cache.NewForTest(),
		approxRunning: map[string]int64{podKey: 1}, // 1-1 = 0 other running
		records: map[string]cache.MetricRecord{
			"ns/v0-pod:m1:" + metrics.GPUCacheUsagePerc: {
				Value:     &metrics.SimpleMetricValue{Value: 0.75},
				Timestamp: t0.Add(-150 * time.Millisecond),
			},
		},
	}
	reg := prometheus.NewPedanticRegistry()
	pc := NewPerformanceCollector(Config{Enabled: true, Registerer: reg}, fallbackCache)
	defer pc.Close()
	pc.now = func() time.Time { return t0 }

	snap := pc.SnapshotReplica(pod, "m1", true, true, true)
	require.True(t, snap.Running.Valid)
	require.Equal(t, int64(0), snap.Running.Value)
	require.False(t, snap.Waiting.Valid)
	require.True(t, snap.KVCacheUsage.Valid)
	require.InDelta(t, 0.75, snap.KVCacheUsage.Value, 1e-9)
	require.Equal(t, int64(150), snap.KVCacheUsageAgeMs.Value)

	// Concurrency buckets cover all 7 documented ranges.
	require.Equal(t, "<=4", concurrencyBucket(1))
	require.Equal(t, "<=4", concurrencyBucket(4))
	require.Equal(t, "5-8", concurrencyBucket(5))
	require.Equal(t, "5-8", concurrencyBucket(8))
	require.Equal(t, "9-16", concurrencyBucket(16))
	require.Equal(t, "17-32", concurrencyBucket(32))
	require.Equal(t, "33-64", concurrencyBucket(64))
	require.Equal(t, "65-128", concurrencyBucket(128))
	require.Equal(t, "129+", concurrencyBucket(129))
}

func TestAsyncRecordSink_JSONLAndNonBlockingDropAndClose(t *testing.T) {
	// 1. File-backed JSONL export via Config.SinkPath.
	dir := t.TempDir()
	sinkPath := filepath.Join(dir, "nested", "perf.jsonl")
	reg := prometheus.NewPedanticRegistry()
	pc := NewPerformanceCollector(Config{
		Enabled:        true,
		SampleRate:     1.0,
		SinkPath:       sinkPath,
		SinkBufferSize: 16,
		Registerer:     reg,
	}, nil)
	rctx := types.NewRoutingContext(context.Background(), "random", "llama-8b", "secret prompt text", "req-jsonl", "")
	defer rctx.Delete()
	rctx.ReqPath = "/v1/chat/completions"
	pc.RecordCompletion(CompletionInput{
		RouterCtx:       rctx,
		Model:           "llama-8b",
		Status:          CompletionSuccess,
		InputTokens:     42,
		OutputTokens:    12,
		HasInputTokens:  true,
		HasOutputTokens: true,
	})
	pc.Close()
	// Idempotent second Close.
	pc.Close()

	info, err := os.Stat(sinkPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "JSONL sink file must be created with 0600 permissions")

	raw, err := os.ReadFile(sinkPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 1)
	// ZDR-safe check: prompt text must never appear in exported JSONL.
	require.NotContains(t, lines[0], "secret prompt text")

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &decoded))
	require.Equal(t, "llama-8b", decoded["model"])
	require.Equal(t, "success", decoded["completion_status"])
	require.Equal(t, float64(42), decoded["input_tokens"])
	require.Equal(t, float64(12), decoded["output_tokens"])
	require.Nil(t, decoded["cached_tokens"], "missing cached_tokens must marshal as JSON null")
	require.Nil(t, decoded["ttft_ms"], "missing ttft_ms must marshal as JSON null")
	_, hasEstimated := decoded["estimated"]
	require.False(t, hasEstimated, "estimated must be omitted in Phase 0")

	// 2. Non-blocking drop when buffer is saturated.
	bw := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var bufferFullDrops atomic.Int64
	sink := NewAsyncRecordSink(bw, nil, 1, func(reason string) {
		if reason == dropReasonBufferFull {
			bufferFullDrops.Add(1)
		}
	})
	// Record 1 enters drain goroutine and blocks in bw.Write.
	sink.Record(RequestPerformanceRecord{Model: "m1"})
	<-bw.started
	// Record 2 fills the capacity-1 channel; Records 3..12 must drop non-blockingly.
	for i := 0; i < 11; i++ {
		sink.Record(RequestPerformanceRecord{Model: "m1"})
	}
	require.GreaterOrEqual(t, bufferFullDrops.Load(), int64(10))
	close(bw.release)
	sink.Close()

	// 3. Transient write/flush error counts ALL lost buffered records under dropReasonWriteError
	//    (not just 1) and recovers cleanly via bw.Reset(w).
	var writeErrDrops atomic.Int64
	tw := &transientFailWriter{failRemaining: 1}
	errSink := NewAsyncRecordSink(tw, nil, 16, func(reason string) {
		if reason == dropReasonWriteError {
			writeErrDrops.Add(1)
		}
	})
	errSink.Record(RequestPerformanceRecord{Model: "m-fail-1"})
	// Wait briefly so first flush hits the transient error before second record arrives.
	require.Eventually(t, func() bool { return writeErrDrops.Load() == 1 }, time.Second, 5*time.Millisecond)
	errSink.Record(RequestPerformanceRecord{Model: "m-recover-2"})
	errSink.Close()
	require.Equal(t, int64(1), writeErrDrops.Load(), "Close must not double-count recovered write error")
	recoveredLines := strings.Split(strings.TrimSpace(tw.buf.String()), "\n")
	require.Len(t, recoveredLines, 1)
	var recovered map[string]any
	require.NoError(t, json.Unmarshal([]byte(recoveredLines[0]), &recovered))
	require.Equal(t, "m-recover-2", recovered["model"])

	// 3b. Multi-record batch flush failure accounts for every buffered record discarded by Reset.
	var batchErrDrops atomic.Int64
	batchFail := &transientFailWriter{failRemaining: 10}
	batchSink := NewAsyncRecordSink(batchFail, nil, 16, func(reason string) {
		if reason == dropReasonWriteError {
			batchErrDrops.Add(1)
		}
	})
	for i := 0; i < 3; i++ {
		batchSink.Record(RequestPerformanceRecord{Model: fmt.Sprintf("m-batch-%d", i)})
	}
	batchSink.Close()
	require.Equal(t, int64(3), batchErrDrops.Load(), "every lost buffered record must be counted on flush failure")

	// 3c. Batch exceeding the 64 KiB bufio buffer flushes cleanly at the boundary
	//     so a failure on the second flush only counts uncommitted records, not
	//     records already written in the first flush.
	var boundaryErrDrops atomic.Int64
	boundaryWriter := &nthFailWriter{failOnWrite: 2}
	boundarySink := NewAsyncRecordSink(boundaryWriter, nil, 512, func(reason string) {
		if reason == dropReasonWriteError {
			boundaryErrDrops.Add(1)
		}
	})
	pad := strings.Repeat("x", 1024)
	const totalRecords = 70 // ~85 KiB > 64 KiB sinkWriteBufferBytes
	for i := 0; i < totalRecords; i++ {
		boundarySink.Record(RequestPerformanceRecord{
			Model:       fmt.Sprintf("m-bound-%02d", i),
			LoraAdapter: pad,
		})
	}
	boundarySink.Close()
	committedLines := 0
	if trimmed := strings.TrimSpace(boundaryWriter.buf.String()); trimmed != "" {
		committedLines = len(strings.Split(trimmed, "\n"))
	}
	require.Greater(t, committedLines, 0, "first 64 KiB batch must commit before second flush fails")
	require.Equal(t, int64(totalRecords), int64(committedLines)+boundaryErrDrops.Load(),
		"committed lines + write_error drops must conserve total records across 64 KiB boundary")
	// Every committed line must be complete valid JSON (no split JSONL lines).
	for _, line := range strings.Split(strings.TrimSpace(boundaryWriter.buf.String()), "\n") {
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &obj))
	}

	// 4. Concurrent Record + Close race test.
	var raceBuf bytes.Buffer
	raceSink := NewAsyncRecordSink(&raceBuf, nil, 64, nil)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				raceSink.Record(RequestPerformanceRecord{Model: "m-race"})
			}
		}()
	}
	time.Sleep(time.Millisecond)
	raceSink.Close()
	wg.Wait()

	// 5. Unwritable SinkPath fails open without crashing collector creation.
	regFail := prometheus.NewPedanticRegistry()
	pcFail := NewPerformanceCollector(Config{
		Enabled:    true,
		SampleRate: 1.0,
		SinkPath:   dir, // directory path fails OpenFile(O_WRONLY)
		Registerer: regFail,
	}, nil)
	require.NotNil(t, pcFail)
	require.False(t, pcFail.HasSink())
	pcFail.Close()
}
