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
	// l6Labels is the bounded 6-label tuple shared by post-routing Phase 0 metrics.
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
	// record serving_config="unattributed", gpu_type="unknown", and
	// deployment_mode="disaggregated" (prefill pod hardware is not tracked
	// separately on the low-cardinality request series).
	l6Labels = []string{"model", "lora_adapter", "serving_config", "gpu_type", "engine", "deployment_mode"}

	l6StatusLabels    = append(append([]string{}, l6Labels...), "status")
	l6TokenTypeLabels = append(append([]string{}, l6Labels...), "token_type")

	// queueWaitBucketsMs covers sub-millisecond to 60s admission queue waits.
	queueWaitBucketsMs = []float64{
		0.5, 1, 2, 5, 10, 25, 50, 100, 250, 500,
		1000, 2500, 5000, 15000, 30000, 60000,
	}
	// e2eBucketsMs covers fast short-turn responses up to 320s long generations.
	e2eBucketsMs = []float64{
		10, 25, 50, 100, 250, 500, 1000, 2500, 5000,
		10000, 20000, 40000, 80000, 160000, 320000,
	}
	// tokenBuckets covers short chat turns up to 128K+ contexts.
	tokenBuckets = []float64{
		16, 64, 128, 256, 512, 1024, 2048, 4096,
		8192, 16384, 32768, 65536, 131072,
	}
)

type perfMetrics struct {
	registerer prometheus.Registerer
	owned      []prometheus.Collector

	requestsArrived   *prometheus.CounterVec
	requestsCompleted *prometheus.CounterVec
	tokensTotal       *prometheus.CounterVec

	gatewayE2EMs   *prometheus.HistogramVec
	gatewayQueueMs *prometheus.HistogramVec
	inputTokens    *prometheus.HistogramVec
	outputTokens   *prometheus.HistogramVec

	fieldObservation *prometheus.CounterVec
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
			Help: "Total completed requests by model, serving configuration, hardware, engine, deployment mode, and completion status.",
		}, l6StatusLabels),
		tokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_tokens_total",
			Help: "Total observed tokens by type (input, output) for successful, non-overflowed completions.",
		}, l6TokenTypeLabels),

		gatewayE2EMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_gateway_e2e_ms",
			Help:    "End-to-end gateway request duration from arrival to completion for successful requests in milliseconds.",
			Buckets: e2eBucketsMs,
		}, l6Labels),
		gatewayQueueMs: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_gateway_queue_wait_ms",
			Help:    "Gateway admission queue waiting time in milliseconds across all queued requests (including failed or cancelled waits).",
			Buckets: queueWaitBucketsMs,
		}, l6Labels),
		inputTokens: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_input_tokens",
			Help:    "Observed input token count distribution for successful, non-overflowed completions.",
			Buckets: tokenBuckets,
		}, l6Labels),
		outputTokens: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "aibrix_perf_output_tokens",
			Help:    "Observed output token count distribution for successful, non-overflowed completions.",
			Buckets: tokenBuckets,
		}, l6Labels),

		fieldObservation: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aibrix_perf_field_observation_total",
			Help: "Per-field observation quality outcomes (observed or missing) for data coverage monitoring.",
		}, []string{"model", "field", "source", "status"}),
	}

	m.requestsArrived = registerCounterVec(m, m.requestsArrived)
	m.requestsCompleted = registerCounterVec(m, m.requestsCompleted)
	m.tokensTotal = registerCounterVec(m, m.tokensTotal)

	m.gatewayE2EMs = registerHistogramVec(m, m.gatewayE2EMs)
	m.gatewayQueueMs = registerHistogramVec(m, m.gatewayQueueMs)
	m.inputTokens = registerHistogramVec(m, m.inputTokens)
	m.outputTokens = registerHistogramVec(m, m.outputTokens)

	m.fieldObservation = registerCounterVec(m, m.fieldObservation)

	return m
}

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
