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
	"bytes"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/telemetry"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

// perfResponseCapture holds per-stream response usage details and optional
// engine-native metrics parsed from response JSON. It lives inside perfState
// and is passed as a nil pointer when the collector is disabled so disabled
// streams pay zero capture or JSON-extraction cost.
type perfResponseCapture struct {
	hasInput                 bool
	hasOutput                bool
	cachedTokens             int64
	hasCachedTokens          bool
	cacheCreationTokens      int64
	hasCacheCreationTokens   bool
	disjointCacheInputTokens bool
	// engineNative points to engineNativeBuf inside the stream's perfState to
	// avoid a separate heap allocation per completion; parseSSEUsage preserves
	// both fields for in-place writeback back into *capture.
	engineNative    *telemetry.EngineNativeMetrics
	engineNativeBuf telemetry.EngineNativeMetrics
}

var perfStatePool = sync.Pool{
	New: func() any {
		return &perfState{}
	},
}

func acquirePerfState() *perfState {
	return perfStatePool.Get().(*perfState)
}

func releasePerfState(p *perfState) {
	if p == nil {
		return
	}
	*p = perfState{}
	perfStatePool.Put(p)
}

// perfState holds per-stream performance telemetry bookkeeping for a single
// ext_proc stream. Server.Process acquires it from perfStatePool only when
// Server.perfCollector is enabled; a nil pointer leaves every telemetry hook a
// zero-allocation no-op.
type perfState struct {
	model                    string // resolved base model; non-empty once arrival was recorded
	lora                     string // resolved LoRA adapter label recorded at arrival
	targetPod                *v1.Pod
	podKey                   string // precomputed utils.GeneratePodKey for targetPod
	status                   telemetry.CompletionStatus
	dispatchTime             time.Time
	dispatchSnap             telemetry.ReplicaSnapshot
	requestCountAdded        bool
	sampled                  bool
	sampledSet               bool
	trackLastOutput          bool
	sinkSampled              bool
	scanDone                 bool
	firstGeneratedOutputTime time.Time
	firstVisibleContentTime  time.Time
	lastGeneratedOutputTime  time.Time
	firstTokenSnap           telemetry.ReplicaSnapshot
	sseLineBuf               []byte
	sseLineOverflow          bool
	ssePartialHasGen         bool
	ssePartialHasVis         bool
	capture                  perfResponseCapture
	recorded                 bool
}

func (p *perfState) resetSSELineState() {
	p.sseLineBuf = nil
	p.sseLineOverflow = false
	p.ssePartialHasGen = false
	p.ssePartialHasVis = false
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
	if st.perfArrived || s.perfCollector == nil || st.perf == nil || st.model == "" || st.perf.model != "" {
		return
	}
	arrivedModel, arrivedLora := s.resolveArrivalModelLabels(st)
	if arrivedModel != "" {
		st.perf.model = arrivedModel
		st.perf.lora = arrivedLora
		st.perfArrived = true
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

// perfStreamState returns the stream's perfState when performance telemetry is
// enabled, or nil when disabled so response-body processing skips all telemetry
// extraction and SSE output scanning.
func (s *Server) perfStreamState(st *processState) *perfState {
	if s.perfCollector == nil || st.perf == nil {
		return nil
	}
	return st.perf
}

// responseCapture returns the response JSON capture struct for p, or nil when p is nil.
func (p *perfState) responseCapture() *perfResponseCapture {
	if p == nil {
		return nil
	}
	return &p.capture
}

// perfRequestCountActive reports whether this request currently holds an active
// increment in the target pod's running-request count. It combines the
// authoritative RoutingContext stats lifecycle (covering paths like queueRouter
// where AddRequestCount ran before a later rejection skipped recordPerfDispatch)
// with perf.requestCountAdded (covering MockCache tests whose AddRequestCount
// stub does not advance RoutingContext.lifecycle).
func perfRequestCountActive(perf *perfState, routerCtx *types.RoutingContext) bool {
	if routerCtx.HasDonePodStats() {
		return false
	}
	return routerCtx.HasActivePodStats() || (perf != nil && perf.requestCountAdded)
}

// recordPerfHeaderDispatchIfRouted records dispatch telemetry for bodyless
// requests routed directly in HandleRequestHeaders (for example, GET/DELETE
// video sub-resources or /v1/audio/voices where Envoy never sends RequestBody).
func (s *Server) recordPerfHeaderDispatchIfRouted(st *processState, endOfStream bool, resp *extProcPb.ProcessingResponse) {
	if endOfStream && resp != nil && resp.GetImmediateResponse() == nil && st.routerCtx != nil && st.routerCtx.HasRouted() {
		s.recordPerfDispatch(st)
	}
}

// recordPerfDispatch captures dispatch timing, a zero-RTT target-replica load
// snapshot (right after routing has incremented the local running count), and
// the correlated per-stream sampling decision for LastGeneratedOutputTime
// scanning and async sink export.
func (s *Server) recordPerfDispatch(st *processState) {
	if s.perfCollector == nil || st.perf == nil || st.routerCtx == nil {
		return
	}
	st.perf.dispatchTime = time.Now()
	st.perf.requestCountAdded = true
	metricModel := st.routerCtx.MetricModel()
	if metricModel == "" {
		metricModel = st.model
	}

	sampled := s.perfCollector.SampleRequest()
	sinkSampled := sampled && s.perfCollector.HasSink()
	st.perf.sampled = sampled
	st.perf.sampledSet = true
	st.perf.sinkSampled = sinkSampled

	var podKey string
	if st.routerCtx.HasRouted() {
		if targetPod := st.routerCtx.TargetPod(); targetPod != nil {
			podKey = utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)
			st.perf.targetPod = targetPod
			st.perf.podKey = podKey
			st.perf.dispatchSnap = s.perfCollector.SnapshotReplicaWithKey(targetPod, podKey, metricModel, sinkSampled, sinkSampled, perfRequestCountActive(st.perf, st.routerCtx))
		}
	}
	if st.stream {
		if !telemetry.IsGenerativeLanguagePath(st.routerCtx.ReqPath) {
			st.perf.scanDone = true
			st.perfScanDone = true
		} else {
			st.perf.trackLastOutput = s.perfCollector.ShouldTrackLastOutput(podKey, st.routerCtx.ReqPath, sampled)
		}
	}
}

// observePerfStreamingChunk performs two-tier zero-alloc SSE output timing:
//   - Tier 1 (100% of enabled streams, one-shot): scans only until
//     firstGeneratedOutputTime is observed (first 1-2 chunks), then captures the
//     zero-RTT first-token replica snapshot.
//   - Tier 2 (p-sampled fallback / paired validation): updates
//     lastGeneratedOutputTime on each generated output chunk when trackLastOutput
//     is enabled, and continues checking for firstVisibleContentTime on sampled
//     streams that have not yet emitted visible text.
//
// It returns true once the stream no longer needs chunk scanning so callers can
// mirror scanDone directly on processState and skip subsequent calls without
// dereferencing *perfState.
func (s *Server) observePerfStreamingChunk(perf *perfState, routerCtx *types.RoutingContext, bodyBytes []byte, endOfStream bool, arrival time.Time) bool {
	if perf == nil || routerCtx == nil {
		return true
	}
	if perf.scanDone {
		return true
	}
	if len(bodyBytes) == 0 && !endOfStream {
		return false
	}
	needFirstGen := perf.firstGeneratedOutputTime.IsZero()
	needFirstVis := perf.firstVisibleContentTime.IsZero() && (needFirstGen || perf.trackLastOutput || perf.sinkSampled)
	if !needFirstGen && !needFirstVis && !perf.trackLastOutput {
		perf.scanDone = true
		return true
	}
	hasGen, hasVis := scanPerfStreamingChunk(perf, routerCtx.ReqPath, bodyBytes, endOfStream)
	if hasGen || hasVis {
		if needFirstGen && hasGen {
			perf.firstGeneratedOutputTime = arrival
			s.captureFirstTokenSnapshot(perf, routerCtx)
		}
		if needFirstVis && hasVis {
			perf.firstVisibleContentTime = arrival
		}
		if perf.trackLastOutput && hasGen {
			perf.lastGeneratedOutputTime = arrival
		}
	}
	// Release any carried SSE line buffer once this stream no longer needs scanning.
	stillNeedFirstGen := perf.firstGeneratedOutputTime.IsZero()
	stillNeedFirstVis := perf.firstVisibleContentTime.IsZero() && (stillNeedFirstGen || perf.trackLastOutput || perf.sinkSampled)
	if !stillNeedFirstGen && !stillNeedFirstVis && !perf.trackLastOutput {
		perf.resetSSELineState()
		perf.scanDone = true
		return true
	}
	return false
}

func (s *Server) captureFirstTokenSnapshot(perf *perfState, routerCtx *types.RoutingContext) {
	if s.perfCollector == nil || !routerCtx.HasRouted() {
		return
	}
	targetPod := routerCtx.TargetPod()
	if targetPod == nil {
		return
	}
	metricModel := routerCtx.MetricModel()
	if metricModel == "" {
		metricModel = perf.model
	}
	podKey := ""
	if targetPod == perf.targetPod {
		podKey = perf.podKey
	}
	perf.firstTokenSnap = s.perfCollector.SnapshotReplicaWithKey(targetPod, podKey, metricModel, perf.sinkSampled, false, perfRequestCountActive(perf, routerCtx))
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// shouldScanStreamingChunk reports whether bodyBytes should enter the SSE line
// scanner for usage or (when telemetry is enabled) engine-native "metrics":
// extraction. When capture is nil, the "metrics" pre-filter is skipped.
// metricsOnly is true when scanning was triggered solely by `"metrics"` (no
// `"usage"` or pending `[DONE]`), so malformed lines can be ignored without
// altering client-visible stream behavior.
//
// Uses a single zero-allocation ':' pass (skipping optional JSON whitespace
// before ':') so enabling telemetry adds no second byte scan over intermediate
// chunks while still capturing spaced JSON keys (`"usage" :`, `"metrics" :`)
// and standalone `"metrics"` chunks without `"usage"`.
func shouldScanStreamingChunk(bodyBytes []byte, seenUsage bool, capture *perfResponseCapture) (scan bool, hasUsageKey bool, metricsOnly bool) {
	checkMetrics := capture != nil
	foundMetrics := false
	pos := 0
	for pos < len(bodyBytes) {
		rel := bytes.IndexByte(bodyBytes[pos:], ':')
		if rel < 0 {
			break
		}
		colon := pos + rel
		end := colon
		for end > 0 && isJSONSpace(bodyBytes[end-1]) {
			end--
		}
		if end >= 7 && bodyBytes[end-1] == '"' {
			if string(bodyBytes[end-7:end]) == `"usage"` {
				return true, true, false
			}
			if checkMetrics && end >= 9 && string(bodyBytes[end-9:end]) == `"metrics"` {
				foundMetrics = true
			}
		}
		pos = colon + 1
	}
	if seenUsage && bytes.Contains(bodyBytes, []byte("[DONE]")) {
		return true, false, false
	}
	if foundMetrics {
		return true, false, true
	}
	return false, false, false
}

// parseJSONInt64 parses r as an exact base-10 int64 JSON integer, rejecting
// floats, scientific-notation overflows, and out-of-range decimal integers.
func parseJSONInt64(r gjson.Result) (int64, bool) {
	if r.Type != gjson.Number {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(r.Raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// assignOptionalCacheInt updates target/present from r. Explicit JSON null
// clears presence (missing); an unparseable, overflowing, or wrong-type value
// (such as 12.5, 1e308, or "bad") records -1 with present=true so the collector
// marks the observation invalid instead of silently dropping or truncating it.
func assignOptionalCacheInt(r gjson.Result, target *int64, present *bool) bool {
	if r.Type == gjson.Null {
		*target = 0
		*present = false
		return false
	}
	if v, ok := parseJSONInt64(r); ok {
		*target = v
		*present = true
		return true
	}
	*target = -1
	*present = true
	return true
}

// extractUsageCacheDetails extracts optional cached_tokens and Anthropic cache
// read/creation fields from a parsed JSON "usage" object into capture.
// OpenAI-inclusive fields (prompt_tokens_details / input_tokens_details) take
// precedence so coexisting null Anthropic fields on OpenAI-compatible proxies
// never flip an inclusive payload into disjoint mode.
func extractUsageCacheDetails(usageResult gjson.Result, capture *perfResponseCapture) {
	if capture == nil || !usageResult.Exists() || !usageResult.IsObject() || !strings.Contains(usageResult.Raw, "cache") {
		return
	}
	if ct := usageResult.Get("prompt_tokens_details.cached_tokens"); ct.Exists() {
		assignOptionalCacheInt(ct, &capture.cachedTokens, &capture.hasCachedTokens)
		return
	}
	if ct := usageResult.Get("input_tokens_details.cached_tokens"); ct.Exists() {
		assignOptionalCacheInt(ct, &capture.cachedTokens, &capture.hasCachedTokens)
		return
	}
	if cr := usageResult.Get("cache_read_input_tokens"); cr.Exists() {
		if assignOptionalCacheInt(cr, &capture.cachedTokens, &capture.hasCachedTokens) {
			capture.disjointCacheInputTokens = true
		}
	}
	if cc := usageResult.Get("cache_creation_input_tokens"); cc.Exists() {
		if assignOptionalCacheInt(cc, &capture.cacheCreationTokens, &capture.hasCacheCreationTokens) {
			capture.disjointCacheInputTokens = true
		}
	}
}

// extractEngineNativeMetrics parses optional vLLM per-request "metrics" timing
// fields (top-level on /v1/chat/completions, /v1/completions, and non-streaming
// /v1/responses, or nested under response.metrics on streaming /v1/responses
// response.completed / response.incomplete events) from jsonBytes into capture.
// Nil-safe and guarded by a literal `"metrics"` byte check so normal chunks
// pay zero gjson overhead while still accepting spaced JSON keys (`"metrics" :`).
func extractEngineNativeMetrics(jsonBytes []byte, capture *perfResponseCapture) {
	if capture == nil || !bytes.Contains(jsonBytes, []byte(`"metrics"`)) {
		return
	}
	m := gjson.GetBytes(jsonBytes, "metrics")
	if !m.Exists() || !m.IsObject() {
		m = gjson.GetBytes(jsonBytes, "response.metrics")
		if !m.Exists() || !m.IsObject() {
			return
		}
	}
	var eng telemetry.EngineNativeMetrics
	var anyValid bool
	var seen uint8
	m.ForEach(func(k, val gjson.Result) bool {
		switch k.Str {
		case "queue_time_ms":
			if seen&(1<<0) == 0 {
				seen |= 1 << 0
				if v, ok := parseNonNegativeFiniteMetric(val); ok {
					eng.QueueTimeMs = v
					eng.HasQueueTimeMs = true
					anyValid = true
				}
			}
		case "time_to_first_token_ms":
			if seen&(1<<1) == 0 {
				seen |= 1 << 1
				if v, ok := parseNonNegativeFiniteMetric(val); ok {
					eng.TimeToFirstTokenMs = v
					eng.HasTimeToFirstTokenMs = true
					anyValid = true
				}
			}
		case "time_to_first_content_token_ms":
			if seen&(1<<2) == 0 {
				seen |= 1 << 2
				if v, ok := parseNonNegativeFiniteMetric(val); ok {
					eng.TimeToFirstContentTokenMs = v
					eng.HasTimeToFirstContentTokenMs = true
					anyValid = true
				}
			}
		case "generation_time_ms":
			if seen&(1<<3) == 0 {
				seen |= 1 << 3
				if v, ok := parseNonNegativeFiniteMetric(val); ok {
					eng.GenerationTimeMs = v
					eng.HasGenerationTimeMs = true
					anyValid = true
				}
			}
		case "mean_itl_ms":
			if seen&(1<<4) == 0 {
				seen |= 1 << 4
				if v, ok := parseNonNegativeFiniteMetric(val); ok {
					eng.MeanITLMs = v
					eng.HasMeanITLMs = true
					anyValid = true
				}
			}
		}
		return seen != (1<<5)-1
	})
	if anyValid {
		capture.engineNativeBuf = eng
		capture.engineNative = &capture.engineNativeBuf
	}
}

// parseNonNegativeFiniteMetric returns (v, true) iff r is a finite, non-negative JSON number.
func parseNonNegativeFiniteMetric(r gjson.Result) (float64, bool) {
	if r.Type != gjson.Number {
		return 0, false
	}
	v := r.Float()
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

// extractNonStreamingPerfCapture extracts cached_tokens and engine-native
// "metrics" from a non-streaming response body when telemetry is enabled.
func extractNonStreamingPerfCapture(finalBody []byte, capture *perfResponseCapture) {
	if capture == nil {
		return
	}
	if bytes.Contains(finalBody, []byte(`"usage"`)) {
		extractUsageCacheDetails(gjson.GetBytes(finalBody, "usage"), capture)
	}
	extractEngineNativeMetrics(finalBody, capture)
}

// recordPerfCompletionOnce emits the stream's single telemetry completion event
// using the exact (model, lora_adapter) recorded at arrival, enforcing 1:1
// arrival/completion conservation across all exit paths.
func (s *Server) recordPerfCompletionOnce(st *processState, usage TokenUsage, includeResponseCapture bool) {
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

	var podKey string
	if st.routerCtx != nil && st.routerCtx.HasRouted() && st.routerCtx.TargetPod() == st.perf.targetPod {
		podKey = st.perf.podKey
	}

	in := telemetry.CompletionInput{
		RouterCtx:         st.routerCtx,
		Model:             st.perf.model,
		LoraAdapter:       st.perf.lora,
		Status:            status,
		Stream:            st.stream,
		DispatchTime:      st.perf.dispatchTime,
		RequestCountAdded: perfRequestCountActive(st.perf, st.routerCtx),
		PodKey:            podKey,
		Sampled:           st.perf.sampled,
		SampledSet:        st.perf.sampledSet,
		DispatchSnapshot:  st.perf.dispatchSnap,
	}
	if includeResponseCapture {
		p := st.perf
		c := &p.capture
		in.FirstGeneratedOutputTime = p.firstGeneratedOutputTime
		in.FirstVisibleContentTime = p.firstVisibleContentTime
		in.LastGeneratedOutputTime = p.lastGeneratedOutputTime
		in.TrackLastOutput = p.trackLastOutput
		in.FirstTokenSnapshot = p.firstTokenSnap
		in.InputTokens = usage.PromptTokens
		in.OutputTokens = usage.CompletionTokens
		in.HasInputTokens = c.hasInput
		in.HasOutputTokens = c.hasOutput
		in.CachedTokens = c.cachedTokens
		in.HasCachedTokens = c.hasCachedTokens
		in.CacheCreationTokens = c.cacheCreationTokens
		in.HasCacheCreationTokens = c.hasCacheCreationTokens
		in.DisjointCacheInputTokens = c.disjointCacheInputTokens
		in.EngineNative = c.engineNative
	}

	s.perfCollector.RecordCompletion(in)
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
