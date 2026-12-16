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

	"github.com/vllm-project/aibrix/pkg/types"
)

const (
	endpointChatCompletions = "/v1/chat/completions"
	endpointCompletions     = "/v1/completions"
	endpointResponses       = "/v1/responses"
	endpointMessages        = "/v1/messages"

	sourceEngineUsage  = "engine_usage"
	sourceEngineNative = "engine_native"
)

// optionalFloat64 enforces the missing != 0 invariant for float64 measurements.
type optionalFloat64 struct {
	Value float64
	Valid bool
}

// newOptionalFloat64 returns a valid optionalFloat64 when v is finite.
func newOptionalFloat64(v float64) optionalFloat64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return optionalFloat64{}
	}
	return optionalFloat64{Value: v, Valid: true}
}

// optionalInt64 enforces the missing != 0 invariant for integer measurements.
type optionalInt64 struct {
	Value int64
	Valid bool
}

// newOptionalInt64 returns a valid optionalInt64 holding v.
func newOptionalInt64(v int64) optionalInt64 {
	return optionalInt64{Value: v, Valid: true}
}

// CompletionStatus classifies the terminal outcome of a tracked request.
type CompletionStatus string

const (
	CompletionSuccess   CompletionStatus = "success"
	CompletionRejected  CompletionStatus = "rejected"
	CompletionCancelled CompletionStatus = "cancelled"
	CompletionError     CompletionStatus = "error"
)

// EngineNativeMetrics holds optional per-request timing fields parsed from an
// inference engine's response "metrics" JSON object (for example, vLLM
// --enable-per-request-metrics). Each field carries an explicit presence flag
// to preserve the missing != 0 invariant.
type EngineNativeMetrics struct {
	QueueTimeMs           float64
	HasQueueTimeMs        bool
	TimeToFirstTokenMs    float64
	HasTimeToFirstTokenMs bool
	GenerationTimeMs      float64
	HasGenerationTimeMs   bool
	MeanITLMs             float64
	HasMeanITLMs          bool
}

// CompletionInput supplies terminal request state to PerformanceCollector.RecordCompletion.
type CompletionInput struct {
	RouterCtx   *types.RoutingContext
	Model       string
	LoraAdapter string
	Status      CompletionStatus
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
	Model               string
	LoraAdapter         string
	ServingConfig       string
	GPUType             string
	Engine              string
	DeploymentMode      string
	Endpoint            string
	CompletionStatus    CompletionStatus
	InputTokens         optionalInt64
	OutputTokens        optionalInt64
	CachedTokens        optionalInt64
	ComputedInputTokens optionalInt64
	CachedTokensInvalid bool
	GatewayQueueWaitMs  optionalFloat64
	GatewayE2EMs        optionalFloat64
	EngineQueueWaitMs   optionalFloat64
	PrefillTimeMs       optionalFloat64
	GenerationTimeMs    optionalFloat64
	TTFTMs              optionalFloat64
	TPOTMs              optionalFloat64
}
