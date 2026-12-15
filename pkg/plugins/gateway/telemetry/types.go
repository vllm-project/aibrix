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

// CompletionInput supplies terminal request state to PerformanceCollector.RecordCompletion.
type CompletionInput struct {
	RouterCtx       *types.RoutingContext
	Model           string
	LoraAdapter     string
	Status          CompletionStatus
	InputTokens     int64
	OutputTokens    int64
	HasInputTokens  bool
	HasOutputTokens bool
}

type perfObservation struct {
	Model              string
	LoraAdapter        string
	ServingConfig      string
	GPUType            string
	Engine             string
	DeploymentMode     string
	Endpoint           string
	CompletionStatus   CompletionStatus
	InputTokens        optionalInt64
	OutputTokens       optionalInt64
	GatewayQueueWaitMs optionalFloat64
	GatewayE2EMs       optionalFloat64
}
