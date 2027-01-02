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

package constants

const (
	// PodRoleLabel distinguishes encoder pods from serving pods.
	PodRoleLabel = "role-name"
	EncoderRole  = "encode"

	// HeaderSessionID identifies the backend selected for session-affinity routing.
	HeaderSessionID = "x-session-id"

	// HeaderSessionKey carries a caller-owned opaque key, used by session-affinity
	// routing and by the PD router's session-delta prefill charge.
	HeaderSessionKey = "x-aibrix-session-key"

	// EnvGatewayMaxResponseBodyBytes caps the size, in bytes, of a non-streamed
	// response body that the gateway buffers per request before extracting token
	// usage. Once a body grows past the cap the gateway stops buffering it: the default
	// router streams the body, so Envoy has already sent the 200 and the earlier chunks
	// and the request cannot be failed -- instead the remaining chunks are forwarded
	// unchanged and token usage is skipped, so the request goes uncharged (surfaced by
	// the gateway_response_buffer_overflow_total counter). This bounds per-request
	// memory. A value of 0 (or negative) disables the cap, restoring the previous
	// unbounded behavior.
	EnvGatewayMaxResponseBodyBytes = "AIBRIX_GATEWAY_MAX_RESPONSE_BODY_BYTES"

	// EnvGatewayMaxStreamedRequestBodyBytes caps the size, in bytes, of a request
	// body that Envoy streams to the gateway (request_body_mode STREAMED). Larger
	// bodies are answered with 413. It must not exceed Envoy's own buffer limit:
	// past that limit Envoy stops reading the client while the gateway still waits
	// for the rest of the body, and the request hangs until message_timeout.
	EnvGatewayMaxStreamedRequestBodyBytes = "AIBRIX_GATEWAY_MAX_STREAMED_REQUEST_BODY_BYTES"

	// EnvPerfCollectorEnabled opts the gateway into strategy-independent Phase 0
	// performance telemetry (native Prometheus metrics). Default false: zero
	// per-request collector callbacks or aibrix_perf_* series.
	EnvPerfCollectorEnabled = "AIBRIX_PERF_COLLECTOR_ENABLED"

	// EnvPerfCollectorSampleRate sets the sampling rate in [0.0, 1.0] for
	// gateway-observed streaming LastGeneratedOutputTime tracking and async
	// RequestPerformanceRecord sink export. Default 0.1.
	EnvPerfCollectorSampleRate = "AIBRIX_PERF_COLLECTOR_SAMPLE_RATE"

	// EnvPerfCollectorPairedValidation forces gateway-observed TTFT/TPOT
	// collection alongside engine-native metrics on sampled requests so live
	// paired MAPE validation can be performed without disabling engine metrics.
	// Default false.
	EnvPerfCollectorPairedValidation = "AIBRIX_PERF_COLLECTOR_PAIRED_VALIDATION"

	// EnvPerfCollectorSinkPath sets an optional JSONL destination path ("stdout",
	// "stderr", or a filesystem path) for sampled ZDR-safe RequestPerformanceRecord
	// export. Empty (default) disables the async sink with zero goroutines or buffers.
	EnvPerfCollectorSinkPath = "AIBRIX_PERF_COLLECTOR_SINK_PATH"

	// EnvPerfCollectorSinkBufferSize sets the bounded channel capacity of the
	// non-blocking async performance record sink. Default 4096.
	EnvPerfCollectorSinkBufferSize = "AIBRIX_PERF_COLLECTOR_SINK_BUFFER_SIZE"
)
