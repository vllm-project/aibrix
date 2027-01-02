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
	"errors"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
)

var (
	// l5Labels is the bounded 5-label tuple shared by Phase 0 latency histograms,
	// matching aibrix_gateway_ready_replicas and keeping histogram cardinality
	// independent of LoRA adapter count.
	l5Labels = []string{"model", "serving_config", "gpu_type", "engine", "deployment_mode"}

	// l6Labels extends l5Labels with lora_adapter for low-cost counter metrics.
	// High-cardinality identifiers (request_id, pod, namespace, configFingerprint)
	// are deliberately excluded. On request metrics deployment_mode is "aggregated"
	// or "disaggregated" (a PD request spans prefill+decode roles), whereas
	// aibrix_gateway_ready_replicas emits per-role "aggregated", "prefill",
	// "decode", or "encode": aggregated joins on all shared labels directly, and PD
	// queries join on (model, serving_config, gpu_type, engine) by role or relabel
	// prefill|decode|encode -> disaggregated.
	//
	// For routed disaggregated PD completions, serving_config, gpu_type, and engine
	// reflect the decode pod (ctx.TargetPod()); prefill failures before SetTargetPod
	// record serving_config="unattributed", gpu_type="unknown",
	// deployment_mode="disaggregated", and engine from ctx.Engine when set (else
	// "unknown").
	l6Labels = []string{"model", "lora_adapter", "serving_config", "gpu_type", "engine", "deployment_mode"}

	l5SourceLabels            = append(append([]string{}, l5Labels...), "source")
	l5SourceConcurrencyLabels = append(append([]string{}, l5SourceLabels...), "concurrency_bucket")
	l6StatusLabels            = append(append([]string{}, l6Labels...), "status")
	l6TokenTypeLabels         = append(append([]string{}, l6Labels...), "token_type")

	// queueWaitBucketsMs covers 5ms to 60s queue waits with 8 log-spaced bounds
	// (11 series per L5 tuple).
	queueWaitBucketsMs = []float64{
		5, 20, 75, 250, 1000, 4000, 15000, 60000,
	}
	// e2eBucketsMs covers 100ms to 150s LLM request durations with 8 log-spaced
	// bounds (11 series per L5 tuple).
	e2eBucketsMs = []float64{
		100, 500, 1500, 4000, 10000, 25000, 60000, 150000,
	}
	// ttftBucketsMs covers 25ms to 35s TTFT durations with 8 log-spaced bounds.
	ttftBucketsMs = []float64{
		25, 75, 200, 500, 1500, 4000, 12000, 35000,
	}
	// tpotBucketsMs covers 2ms to 400ms per-token decode latencies with 8
	// log-spaced bounds.
	tpotBucketsMs = []float64{
		2, 5, 10, 20, 40, 80, 160, 400,
	}
	// prefillBucketsMs covers 10ms to 20s prefill compute durations with 8
	// log-spaced bounds.
	prefillBucketsMs = []float64{
		10, 25, 75, 200, 600, 2000, 6000, 20000,
	}
	// generationBucketsMs covers 50ms to 150s decode generation durations with
	// 8 log-spaced bounds.
	generationBucketsMs = []float64{
		50, 200, 750, 2500, 8000, 25000, 60000, 150000,
	}
)

// concurrencyBucket maps total in-flight request concurrency on the target
// replica into 7 bounded coarse buckets for Graph 4 concurrency curves.
func concurrencyBucket(running int64) string {
	switch {
	case running <= 4:
		return "<=4"
	case running <= 8:
		return "5-8"
	case running <= 16:
		return "9-16"
	case running <= 32:
		return "17-32"
	case running <= 64:
		return "33-64"
	case running <= 128:
		return "65-128"
	default:
		return "129+"
	}
}

type perfMetrics struct {
	registerer prometheus.Registerer
	owned      []prometheus.Collector

	requestsArrived   *prometheus.CounterVec
	requestsCompleted *prometheus.CounterVec
	tokensTotal       *prometheus.CounterVec

	gatewayE2EMs   *prometheus.HistogramVec
	gatewayQueueMs *prometheus.HistogramVec
	ttftMs         *prometheus.HistogramVec
	tpotMs         *prometheus.HistogramVec
	engineQueueMs  *prometheus.HistogramVec
	prefillMs      *prometheus.HistogramVec
	generationMs   *prometheus.HistogramVec

	concurrencyTTFTMsSum  *prometheus.CounterVec
	concurrencyTTFTCount  *prometheus.CounterVec
	concurrencyTPOTMsSum  *prometheus.CounterVec
	concurrencyTPOTCount  *prometheus.CounterVec
	concurrencyRunningSum *prometheus.CounterVec

	fieldObservation *prometheus.CounterVec
	droppedRecords   *prometheus.CounterVec
}

func newPerfMetrics(reg prometheus.Registerer) *perfMetrics {
	m := &perfMetrics{
		registerer: reg,
		requestsArrived: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_requests_arrived_total",
			Help: "Total requests arriving at the gateway with a resolved model, labeled by base model and LoRA adapter.",
		}, []string{"model", "lora_adapter"}),
		requestsCompleted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_requests_completed_total",
			Help: "Total completed requests by model, LoRA adapter, serving configuration, hardware, engine, deployment mode, and completion status.",
		}, l6StatusLabels),
		tokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_tokens_total",
			Help: "Total observed tokens by type (input, output, cached_input, computed_input, input_with_cache_metrics) for successful completions.",
		}, l6TokenTypeLabels),

		gatewayE2EMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_gateway_e2e_ms",
			Help:    "End-to-end gateway request duration from gateway ingress to completion for successful requests in milliseconds.",
			Buckets: e2eBucketsMs,
		}, l5Labels),
		gatewayQueueMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_gateway_queue_wait_ms",
			Help:    "Gateway admission queue waiting time in milliseconds across all queued requests (including failed or cancelled waits).",
			Buckets: queueWaitBucketsMs,
		}, l5Labels),
		ttftMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_ttft_ms",
			Help:    "Time to first token in milliseconds for successful generative requests. Gateway observations start at dispatch (prefill start for disaggregated requests). Engine-native values use engine timing.",
			Buckets: ttftBucketsMs,
		}, l5SourceLabels),
		tpotMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_tpot_ms",
			Help:    "Time per output token (inter-token latency) in milliseconds for successful generative requests, labeled by provenance source.",
			Buckets: tpotBucketsMs,
		}, l5SourceLabels),
		engineQueueMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_engine_queue_wait_ms",
			Help:    "Engine scheduler queue waiting time in milliseconds reported by engine-native per-request metrics (non-disaggregated requests).",
			Buckets: queueWaitBucketsMs,
		}, l5Labels),
		prefillMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_prefill_ms",
			Help:    "Engine prefill compute duration in milliseconds reported by engine-native per-request metrics (excluding queue wait; non-disaggregated requests).",
			Buckets: prefillBucketsMs,
		}, l5Labels),
		generationMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_generation_ms",
			Help:    "Engine decode generation duration in milliseconds reported by engine-native per-request metrics for successful generative requests.",
			Buckets: generationBucketsMs,
		}, l5Labels),

		concurrencyTTFTMsSum: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_concurrency_ttft_ms_sum",
			Help: "Sum of observed TTFT in milliseconds grouped by target-replica dispatch concurrency bucket and provenance source.",
		}, l5SourceConcurrencyLabels),
		concurrencyTTFTCount: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_concurrency_ttft_count",
			Help: "Count of TTFT observations grouped by target-replica dispatch concurrency bucket and provenance source.",
		}, l5SourceConcurrencyLabels),
		concurrencyTPOTMsSum: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_concurrency_tpot_ms_sum",
			Help: "Sum of observed TPOT in milliseconds grouped by target-replica midpoint decode concurrency bucket and provenance source.",
		}, l5SourceConcurrencyLabels),
		concurrencyTPOTCount: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_concurrency_tpot_count",
			Help: "Count of TPOT observations grouped by target-replica midpoint decode concurrency bucket and provenance source.",
		}, l5SourceConcurrencyLabels),
		concurrencyRunningSum: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_concurrency_running_sum",
			Help: "Sum of midpoint total concurrent requests on the target replica across TPOT observations, enabling mean-concurrency throughput (1000 * rate(running_sum) / rate(tpot_ms_sum)).",
		}, l5SourceConcurrencyLabels),

		fieldObservation: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_field_observation_total",
			Help: "Per-field observation quality outcomes (observed, missing, invalid, or ineligible) for data coverage monitoring.",
		}, []string{"model", "field", "source", "status"}),
		droppedRecords: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_collector_dropped_records_total",
			Help: "Total sampled performance records dropped by the non-blocking async sink, labeled by reason.",
		}, []string{"reason"}),
	}

	m.requestsArrived = registerCounterVec(m, m.requestsArrived)
	m.requestsCompleted = registerCounterVec(m, m.requestsCompleted)
	m.tokensTotal = registerCounterVec(m, m.tokensTotal)

	m.gatewayE2EMs = registerHistogramVec(m, m.gatewayE2EMs)
	m.gatewayQueueMs = registerHistogramVec(m, m.gatewayQueueMs)
	m.ttftMs = registerHistogramVec(m, m.ttftMs)
	m.tpotMs = registerHistogramVec(m, m.tpotMs)
	m.engineQueueMs = registerHistogramVec(m, m.engineQueueMs)
	m.prefillMs = registerHistogramVec(m, m.prefillMs)
	m.generationMs = registerHistogramVec(m, m.generationMs)

	m.concurrencyTTFTMsSum = registerCounterVec(m, m.concurrencyTTFTMsSum)
	m.concurrencyTTFTCount = registerCounterVec(m, m.concurrencyTTFTCount)
	m.concurrencyTPOTMsSum = registerCounterVec(m, m.concurrencyTPOTMsSum)
	m.concurrencyTPOTCount = registerCounterVec(m, m.concurrencyTPOTCount)
	m.concurrencyRunningSum = registerCounterVec(m, m.concurrencyRunningSum)

	m.fieldObservation = registerCounterVec(m, m.fieldObservation)
	m.droppedRecords = registerCounterVec(m, m.droppedRecords)

	return m
}

// registerCounterVec registers c on m.registerer and records ownership on m.
// Single-owner-per-Registerer is assumed: on AlreadyRegisteredError, the
// existing collector is adopted without adding it to m.owned.
func registerCounterVec(m *perfMetrics, c *prometheus.CounterVec) *prometheus.CounterVec {
	if err := m.registerer.Register(c); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(*prometheus.CounterVec); ok {
				return existing
			}
		}
		klog.ErrorS(err, "failed to register performance telemetry counter")
		return c
	}
	m.owned = append(m.owned, c)
	return c
}

// registerHistogramVec registers h on m.registerer with the same single-owner
// semantics as registerCounterVec.
func registerHistogramVec(m *perfMetrics, h *prometheus.HistogramVec) *prometheus.HistogramVec {
	if err := m.registerer.Register(h); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(*prometheus.HistogramVec); ok {
				return existing
			}
		}
		klog.ErrorS(err, "failed to register performance telemetry histogram")
		return h
	}
	m.owned = append(m.owned, h)
	return h
}

func (m *perfMetrics) unregister() {
	if m == nil || m.registerer == nil {
		return
	}
	for _, c := range m.owned {
		m.registerer.Unregister(c)
	}
	m.owned = nil
}
