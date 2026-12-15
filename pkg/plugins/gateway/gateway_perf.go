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

package gateway

import (
	"net/http"
	"strings"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/telemetry"
)

// perfState holds per-stream performance telemetry bookkeeping for a single
// ext_proc stream. Server.Process allocates it only when Server.perfCollector
// is enabled; a nil pointer leaves every telemetry hook a zero-allocation no-op.
type perfState struct {
	model    string // resolved base model; non-empty once arrival was recorded
	lora     string // resolved LoRA adapter label recorded at arrival
	status   telemetry.CompletionStatus
	presence tokenPresence
	recorded bool
}

// latch records status if no completion status has been latched yet. Nil-safe.
func (p *perfState) latch(status telemetry.CompletionStatus) {
	if p != nil && p.status == "" {
		p.status = status
	}
}

// latchCompletionStatus records the stream's first terminal telemetry status.
// It is a nil-safe no-op when performance telemetry is disabled.
func (st *processState) latchCompletionStatus(status telemetry.CompletionStatus) {
	st.perf.latch(status)
}

// markError latches telemetry.CompletionError for the stream without mutating
// routerCtx.RespError, keeping telemetry status decoupled from upstream-error
// bookkeeping.
func (st *processState) markError() {
	st.perf.latch(telemetry.CompletionError)
}

// trackRequestArrival updates the in-flight model gauge for st and, when
// performance telemetry is enabled, records the stream's single arrival event
// once a known model has been resolved.
func (s *Server) trackRequestArrival(st *processState) {
	st.trackModelInFlight()
	if s.perfCollector == nil || st.perf == nil || st.model == "" || st.perf.model != "" {
		return
	}
	arrivedModel, arrivedLora := s.resolveArrivalModelLabels(st)
	if arrivedModel != "" {
		st.perf.model = arrivedModel
		st.perf.lora = arrivedLora
		s.perfCollector.RecordArrival(arrivedModel, arrivedLora)
	}
}

// isKnownTelemetryModel reports whether model corresponds to a registered
// model, LoRA adapter, or ModelClaim in the cache so unknown client-supplied
// model strings cannot create unbounded Prometheus series.
func (s *Server) isKnownTelemetryModel(model string) bool {
	if model == "" {
		return false
	}
	if s.cache == nil {
		return true
	}
	if s.cache.HasModel(model) {
		return true
	}
	if base, ok := s.cache.ModelBaseModel(model); ok && base != "" {
		return true
	}
	if provider, ok := s.cache.(cache.ModelClaimBindingProvider); ok {
		if _, _, found := provider.ModelClaimBinding(model); found {
			return true
		}
	}
	if provider, ok := s.cache.(cache.ModelClaimStatusProvider); ok {
		if _, _, found := provider.ModelClaimStatus(model); found {
			return true
		}
	}
	return false
}

// resolveArrivalModelLabels returns the canonical (base model, LoRA adapter)
// label pair for st, or ("", "") when the model is unknown. Early validation
// failures can return before HandleRequestBody sets routerCtx.BaseModel, so
// cache.ModelBaseModel is consulted as a fallback to keep arrival and
// completion labels conserved.
func (s *Server) resolveArrivalModelLabels(st *processState) (model, loraAdapter string) {
	if st.model == "" || !s.isKnownTelemetryModel(st.model) {
		return "", ""
	}
	if st.routerCtx != nil {
		if m := st.routerCtx.MetricModel(); m != "" {
			return m, st.routerCtx.MetricLoraAdapter()
		}
	}
	model = st.model
	if s.cache != nil {
		if base, ok := s.cache.ModelBaseModel(model); ok && base != "" && base != model {
			return base, model
		}
	}
	return model, ""
}

// perfPresence returns a pointer to the stream's token-presence tracker when
// performance telemetry is enabled, or nil when disabled so response-body
// parsing skips presence writes.
func (s *Server) perfPresence(st *processState) *tokenPresence {
	if s.perfCollector == nil || st.perf == nil {
		return nil
	}
	return &st.perf.presence
}

// recordPerfCompletionOnce emits the stream's single telemetry completion event
// using the exact (model, lora_adapter) recorded at arrival, enforcing 1:1
// arrival/completion conservation across all exit paths.
func (s *Server) recordPerfCompletionOnce(st *processState, usage TokenUsage, hasInputTokens, hasOutputTokens bool) {
	if s.perfCollector == nil || st.perf == nil || st.perf.model == "" || st.perf.recorded {
		return
	}
	st.perf.recorded = true

	status := st.perf.status
	if status == "" {
		if st.isRespError || (st.routerCtx != nil && st.routerCtx.RespError) {
			status = telemetry.CompletionError
		} else if st.completed {
			status = telemetry.CompletionSuccess
		} else {
			status = telemetry.CompletionError
		}
	}

	s.perfCollector.RecordCompletion(telemetry.CompletionInput{
		RouterCtx:       st.routerCtx,
		Model:           st.perf.model,
		LoraAdapter:     st.perf.lora,
		Status:          status,
		InputTokens:     usage.PromptTokens,
		OutputTokens:    usage.CompletionTokens,
		HasInputTokens:  hasInputTokens,
		HasOutputTokens: hasOutputTokens,
	})
}

// latchResponseBodyErrorStatus latches telemetry.CompletionError when
// response-body processing returns an ImmediateResponse with HTTP status >= 400.
func latchResponseBodyErrorStatus(st *processState, resp *extProcPb.ProcessingResponse) {
	if st.perf == nil {
		return
	}
	if imm := resp.GetImmediateResponse(); imm != nil && int(imm.GetStatus().GetCode()) >= http.StatusBadRequest {
		st.markError()
	}
}

// latchImmediateResponseStatus maps an ext_proc ImmediateResponse to a
// telemetry completion status.
//
// Status split (for tracked requests once a known model is resolved):
//   - HTTP < 400 (for example, gateway-handled 2xx video endpoints): success.
//   - HTTP >= 400 in response phases (response headers/body), or with PD
//     prefill already started / HeaderErrorPDPrefill set: error (post-dispatch
//     or inference failure).
//   - All other request-phase HTTP >= 400 local replies (validation 400,
//     external policy denial 403, rate-limit/inflight 429, no-ready-pods /
//     routing 503): rejected (pre-inference gateway-local rejection).
//     Requests rejected before a model is resolved (such as RequestHeaders
//     API-key 401s) are not tracked and emit zero series.
func (s *Server) latchImmediateResponseStatus(st *processState, imm *extProcPb.ImmediateResponse, immCode int) {
	if s.perfCollector == nil || st.perf == nil {
		return
	}
	if immCode < http.StatusBadRequest {
		st.latchCompletionStatus(telemetry.CompletionSuccess)
		return
	}
	if st.metricLabel == gatewayRespHeaders || st.metricLabel == gatewayRespBody ||
		hasImmediateResponseHeader(imm, HeaderErrorPDPrefill) ||
		(st.routerCtx != nil && !st.routerCtx.PrefillStartTime.IsZero()) {
		st.markError()
		return
	}
	st.latchCompletionStatus(telemetry.CompletionRejected)
}

// hasImmediateResponseHeader reports whether imm sets a header matching key
// (case-insensitively).
func hasImmediateResponseHeader(imm *extProcPb.ImmediateResponse, key string) bool {
	if imm == nil || imm.GetHeaders() == nil {
		return false
	}
	for _, h := range imm.GetHeaders().GetSetHeaders() {
		if strings.EqualFold(h.GetHeader().GetKey(), key) {
			return true
		}
	}
	return false
}
