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
	"math"
	"strconv"
	"time"

	"github.com/vllm-project/aibrix/pkg/types"
)

const (
	endpointChatCompletions = "/v1/chat/completions"
	endpointCompletions     = "/v1/completions"
	endpointResponses       = "/v1/responses"
	endpointMessages        = "/v1/messages"

	sourceEngineUsage     = "engine_usage"
	sourceEngineNative    = "engine_native"
	sourceGatewayObserved = "gateway_observed"
)

var jsonNullBytes = []byte("null")

// OptionalFloat64 enforces the missing != 0 invariant for float64 measurements.
// MarshalJSON emits JSON null when Valid is false or Value is non-finite.
type OptionalFloat64 struct {
	Value float64
	Valid bool
}

// NewOptionalFloat64 returns a valid OptionalFloat64 when v is finite.
func NewOptionalFloat64(v float64) OptionalFloat64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return OptionalFloat64{}
	}
	return OptionalFloat64{Value: v, Valid: true}
}

// MarshalJSON encodes an invalid or non-finite OptionalFloat64 as JSON null.
func (o OptionalFloat64) MarshalJSON() ([]byte, error) {
	if !o.Valid || math.IsNaN(o.Value) || math.IsInf(o.Value, 0) {
		return jsonNullBytes, nil
	}
	return strconv.AppendFloat(nil, o.Value, 'f', -1, 64), nil
}

// OptionalInt64 enforces the missing != 0 invariant for integer measurements.
// MarshalJSON emits JSON null when Valid is false.
type OptionalInt64 struct {
	Value int64
	Valid bool
}

// NewOptionalInt64 returns a valid OptionalInt64 holding v.
func NewOptionalInt64(v int64) OptionalInt64 {
	return OptionalInt64{Value: v, Valid: true}
}

// MarshalJSON encodes an invalid OptionalInt64 as JSON null.
func (o OptionalInt64) MarshalJSON() ([]byte, error) {
	if !o.Valid {
		return jsonNullBytes, nil
	}
	return strconv.AppendInt(nil, o.Value, 10), nil
}

// MetricProvenance identifies the measurement source of latency fields on a
// RequestPerformanceRecord.
type MetricProvenance uint8

const (
	ProvenanceUnknown MetricProvenance = iota
	ProvenanceEngineNative
	ProvenanceGatewayObserved
	ProvenanceAggregate1m
)

func (p MetricProvenance) String() string {
	switch p {
	case ProvenanceEngineNative:
		return sourceEngineNative
	case ProvenanceGatewayObserved:
		return sourceGatewayObserved
	case ProvenanceAggregate1m:
		return "aggregate_1m"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes MetricProvenance as its bounded string label.
func (p MetricProvenance) MarshalJSON() ([]byte, error) {
	return []byte(`"` + p.String() + `"`), nil
}

// CachedTokensSource identifies where CachedTokens on a RequestPerformanceRecord
// originated. Phase 0 records only authoritative engine usage.
type CachedTokensSource uint8

const (
	CachedTokensUnavailable CachedTokensSource = iota
	CachedTokensEngineUsage
)

func (s CachedTokensSource) String() string {
	switch s {
	case CachedTokensEngineUsage:
		return sourceEngineUsage
	default:
		return "unavailable"
	}
}

// MarshalJSON encodes CachedTokensSource as its bounded string label.
func (s CachedTokensSource) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// CompletionStatus classifies the terminal outcome of a tracked request.
type CompletionStatus string

const (
	CompletionSuccess   CompletionStatus = "success"
	CompletionRejected  CompletionStatus = "rejected"
	CompletionCancelled CompletionStatus = "cancelled"
	CompletionError     CompletionStatus = "error"
)

// ReplicaSnapshot holds a zero-RTT process-local snapshot of a target replica's
// concurrency and scraped queue/KV gauges at a request lifecycle milestone.
// Running excludes the current request itself: max(0, approxRunning - 1).
type ReplicaSnapshot struct {
	Running           OptionalInt64
	Waiting           OptionalInt64
	WaitingAgeMs      OptionalInt64
	KVCacheUsage      OptionalFloat64
	KVCacheUsageAgeMs OptionalInt64
}

// EngineNativeMetrics holds optional per-request timing fields parsed from an
// inference engine's response "metrics" JSON object (for example, vLLM
// --enable-per-request-metrics). Each field carries an explicit presence flag
// to preserve the missing != 0 invariant.
type EngineNativeMetrics struct {
	QueueTimeMs                  float64
	HasQueueTimeMs               bool
	TimeToFirstTokenMs           float64
	HasTimeToFirstTokenMs        bool
	TimeToFirstContentTokenMs    float64
	HasTimeToFirstContentTokenMs bool
	GenerationTimeMs             float64
	HasGenerationTimeMs          bool
	MeanITLMs                    float64
	HasMeanITLMs                 bool
}

// EstimatedTelemetry holds Phase 1-2 route-time shadow/live estimates strictly
// separated from Phase 0 observed fields. Always nil in Phase 0.
type EstimatedTelemetry struct {
	InflightUncachedKTok OptionalFloat64 `json:"inflight_uncached_ktok"`
	ActiveContextKTok    OptionalFloat64 `json:"active_context_ktok"`
	PredictedTTFTMs      OptionalFloat64 `json:"predicted_ttft_ms"`
	PredictedTPOTMs      OptionalFloat64 `json:"predicted_tpot_ms"`
}

// RequestPerformanceRecord captures a value-copied, provenance-tagged,
// strategy-independent observation emitted synchronously before pooled
// RoutingContext recycling and consumed asynchronously by PerformanceRecordSink.
//
// ZDR-safe & missing != 0 invariant: contains strictly numeric measurements and
// low-cardinality metadata (never prompt/response text or user PII); unavailable
// measurements have Valid=false and marshal as JSON null.
type RequestPerformanceRecord struct {
	RequestArrivalTime       time.Time           `json:"request_arrival_time"`
	RequestDispatchTime      time.Time           `json:"request_dispatch_time"`
	RequestCompletionTime    time.Time           `json:"request_completion_time"`
	Model                    string              `json:"model"`
	LoraAdapter              string              `json:"lora_adapter"`
	ServingConfig            string              `json:"serving_config"`
	GPUType                  string              `json:"gpu_type"`
	Engine                   string              `json:"engine"`
	DeploymentMode           string              `json:"deployment_mode"`
	Endpoint                 string              `json:"endpoint"`
	PodKey                   string              `json:"pod_key"`
	RoutingStrategy          string              `json:"routing_strategy"`
	CompletionStatus         CompletionStatus    `json:"completion_status"`
	Provenance               MetricProvenance    `json:"provenance"`
	Stream                   bool                `json:"stream"`
	InputTokens              OptionalInt64       `json:"input_tokens"`
	CachedTokens             OptionalInt64       `json:"cached_tokens"`
	CachedTokensSource       CachedTokensSource  `json:"cached_tokens_source"`
	ComputedInputTokens      OptionalInt64       `json:"computed_input_tokens"`
	OutputTokens             OptionalInt64       `json:"output_tokens"`
	RunningAtRoute           OptionalInt64       `json:"running_at_route"`
	WaitingAtRoute           OptionalInt64       `json:"waiting_at_route"`
	WaitingAtRouteAgeMs      OptionalInt64       `json:"waiting_at_route_age_ms"`
	KVCacheUsageAtRoute      OptionalFloat64     `json:"kv_cache_usage_at_route"`
	KVCacheUsageAtRouteAgeMs OptionalInt64       `json:"kv_cache_usage_at_route_age_ms"`
	RunningAtFirstToken      OptionalInt64       `json:"running_at_first_token"`
	WaitingAtFirstToken      OptionalInt64       `json:"waiting_at_first_token"`
	WaitingAtFirstTokenAgeMs OptionalInt64       `json:"waiting_at_first_token_age_ms"`
	RunningAtEnd             OptionalInt64       `json:"running_at_end"`
	WaitingAtEnd             OptionalInt64       `json:"waiting_at_end"`
	WaitingAtEndAgeMs        OptionalInt64       `json:"waiting_at_end_age_ms"`
	KVCacheUsageAtEnd        OptionalFloat64     `json:"kv_cache_usage_at_end"`
	KVCacheUsageAtEndAgeMs   OptionalInt64       `json:"kv_cache_usage_at_end_age_ms"`
	GatewayQueueWaitMs       OptionalFloat64     `json:"gateway_queue_wait_ms"`
	EngineQueueWaitMs        OptionalFloat64     `json:"engine_queue_wait_ms"`
	PrefillTimeMs            OptionalFloat64     `json:"prefill_time_ms"`
	GenerationTimeMs         OptionalFloat64     `json:"generation_time_ms"`
	TTFTMs                   OptionalFloat64     `json:"ttft_ms"`
	VisibleTTFTMs            OptionalFloat64     `json:"visible_ttft_ms"`
	TPOTMs                   OptionalFloat64     `json:"tpot_ms"`
	GatewayObservedTTFTMs    OptionalFloat64     `json:"gateway_observed_ttft_ms"`
	GatewayObservedTPOTMs    OptionalFloat64     `json:"gateway_observed_tpot_ms"`
	GatewayE2EMs             OptionalFloat64     `json:"gateway_e2e_ms"`
	EngineE2EMs              OptionalFloat64     `json:"engine_e2e_ms"`
	KVTransferMs             OptionalFloat64     `json:"kv_transfer_ms"`
	EncoderMs                OptionalFloat64     `json:"encoder_ms"`
	Estimated                *EstimatedTelemetry `json:"estimated,omitempty"`
}

// CompletionInput supplies terminal request state to PerformanceCollector.RecordCompletion.
type CompletionInput struct {
	RouterCtx   *types.RoutingContext
	Model       string
	LoraAdapter string
	Status      CompletionStatus
	Stream      bool
	// DispatchTime records when the gateway finished routing and dispatched the
	// request upstream (RequestBody pass-through). Disaggregated PD uses
	// RouterCtx.PrefillStartTime when set.
	DispatchTime time.Time
	// RequestCountAdded reports explicitly that cache.AddRequestCount ran for
	// this request and its completion decrement has not yet run, so
	// EndSnapshot.Running safely excludes self via max(0, running - 1).
	RequestCountAdded bool
	// PodKey optionally carries a precomputed utils.GeneratePodKey for
	// RouterCtx.TargetPod() (matching dispatch) so completion avoids redundant
	// pod-key allocations; recomputed automatically when empty.
	PodKey string
	// Streaming output timestamps observed by the gateway SSE scanner.
	FirstGeneratedOutputTime time.Time
	FirstVisibleContentTime  time.Time
	LastGeneratedOutputTime  time.Time
	// TrackLastOutput reports whether steady-state LastGeneratedOutputTime
	// scanning was active for this stream.
	TrackLastOutput bool
	// Sampled / SampledSet carry a pre-decided request sampling outcome from
	// dispatch so LastGeneratedOutputTime and sink export stay correlated.
	Sampled    bool
	SampledSet bool
	// DispatchSnapshot and FirstTokenSnapshot hold process-local replica load
	// snapshots captured at dispatch and first generated output.
	DispatchSnapshot   ReplicaSnapshot
	FirstTokenSnapshot ReplicaSnapshot
	// InputTokens and OutputTokens hold the engine-reported prompt/output counts
	// guarded by HasInputTokens/HasOutputTokens (missing != 0).
	InputTokens     int64
	OutputTokens    int64
	HasInputTokens  bool
	HasOutputTokens bool
	// CachedTokens and CacheCreationTokens hold optional prefix-cache token
	// counts guarded by HasCachedTokens/HasCacheCreationTokens.
	CachedTokens           int64
	HasCachedTokens        bool
	CacheCreationTokens    int64
	HasCacheCreationTokens bool
	// DisjointCacheInputTokens reports that InputTokens excludes cached and
	// cache-creation tokens (Anthropic /v1/messages wire semantics).
	DisjointCacheInputTokens bool
	// EngineNative carries optional engine-reported per-request timing metrics
	// (nil when the engine did not emit a "metrics" object).
	EngineNative *EngineNativeMetrics
}

type perfObservation struct {
	ArrivalTime    time.Time
	DispatchOrigin time.Time
	CompletionTime time.Time

	Model            string
	LoraAdapter      string
	ServingConfig    string
	GPUType          string
	Engine           string
	DeploymentMode   string
	Endpoint         string
	PodKey           string
	RoutingStrategy  string
	CompletionStatus CompletionStatus
	Stream           bool
	IsGenerative     bool
	Sampled          bool
	TrackLastOutput  bool
	MultiCandidate   bool
	MergedChunk      bool

	InputTokens         OptionalInt64
	OutputTokens        OptionalInt64
	CachedTokens        OptionalInt64
	ComputedInputTokens OptionalInt64
	CachedTokensInvalid bool

	DispatchSnapshot   ReplicaSnapshot
	FirstTokenSnapshot ReplicaSnapshot
	EndSnapshot        ReplicaSnapshot

	GatewayQueueWaitMs OptionalFloat64
	GatewayE2EMs       OptionalFloat64

	EngineQueueWaitMs         OptionalFloat64
	PrefillTimeMs             OptionalFloat64
	EngineNativeGenerationMs  OptionalFloat64
	EngineNativeTTFTMs        OptionalFloat64
	EngineNativeVisibleTTFTMs OptionalFloat64
	EngineNativeTPOTMs        OptionalFloat64
	EngineE2EMs               OptionalFloat64

	GatewayObservedGenerationMs  OptionalFloat64
	GatewayObservedTTFTMs        OptionalFloat64
	GatewayObservedVisibleTTFTMs OptionalFloat64
	GatewayObservedTPOTMs        OptionalFloat64
}
