/*
Copyright 2024 The Aibrix Team.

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
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	defaultTTFTThreshold = 1
	// maxStreamBufferSize bounds the trailing partial SSE line carried over between
	// HandleResponseBody calls, so a malformed or malicious upstream that never emits
	// a newline cannot grow streamBuffers without bound.
	maxStreamBufferSize = 1024 * 1024 // 1MB
	// defaultMaxResponseBodySize bounds the per-request buffer that
	// processLanguageResponse accumulates for a non-streamed response before token
	// usage is extracted. Over the cap the body is passed through (not failed) and only
	// its usage accounting is lost, so the default can be modest: 16MiB comfortably covers
	// ordinary chat/completions and responses while bounding per-request memory. A workload
	// with very large non-streamed bodies (e.g. big embeddings batches) that it wants metered
	// can raise it with AIBRIX_GATEWAY_MAX_RESPONSE_BODY_BYTES.
	defaultMaxResponseBodySize = 16 * 1024 * 1024 // 16MiB
)

var (
	ttftThreshold = time.Duration(utils.LoadEnvInt("AIBRIX_TTFT_THRESHOLD_S", defaultTTFTThreshold)) * time.Second
	// maxResponseBodySize is the configurable cap (in bytes) on the non-streamed
	// response body processLanguageResponse buffers per request. A value <= 0 disables
	// the cap. It is a package variable so tests can exercise the limit without
	// allocating the full default.
	maxResponseBodySize = utils.LoadEnvNonNegativeInt(constants.EnvGatewayMaxResponseBodyBytes, defaultMaxResponseBodySize)

	// requestBufferOverflow is stored in requestBuffers in place of a request's *bytes.Buffer
	// once its non-streamed response body has exceeded maxResponseBodySize. The body is already
	// being streamed to the client (the default router uses response.body: Streamed), so it
	// cannot be failed; instead the gateway stops buffering it, forwards the rest unchanged, and
	// skips usage extraction. The sentinel marks that pass-through state so later chunks neither
	// re-buffer nor re-parse. It is a distinct, never-written instance, compared by pointer
	// identity, so an ordinary empty buffer is never mistaken for it.
	requestBufferOverflow = &bytes.Buffer{}
)

// effectiveTTFTThreshold returns the first-token delay threshold for this request:
// the model config profile's ttftThresholdS when set, otherwise the process-wide
// AIBRIX_TTFT_THRESHOLD_S default.
func effectiveTTFTThreshold(routingCtx *types.RoutingContext) time.Duration {
	if routingCtx != nil && routingCtx.ConfigProfile != nil && routingCtx.ConfigProfile.TTFTThresholdS > 0 {
		return time.Duration(routingCtx.ConfigProfile.TTFTThresholdS) * time.Second
	}
	return ttftThreshold
}

type OpenAIResponse struct {
	Model string `json:"model"`
	// Usage carries token accounting. The Chat Completions/Completions APIs report
	// prompt_tokens/completion_tokens, while the Responses API (/v1/responses) reports
	// the same two semantic values under input_tokens/output_tokens. Both naming pairs
	// are therefore aliases for the same concepts:
	//   prompt_tokens     == input_tokens   (tokens in the request)
	//   completion_tokens == output_tokens  (tokens generated)
	// Only one pair is populated per response depending on the upstream API. Fields are
	// pointers so an absent field (nil) is distinguishable from a genuine zero count,
	// which lets the prompt/input (and completion/output) fallback select the right alias.
	Usage *struct {
		PromptTokens     *int64 `json:"prompt_tokens"`
		CompletionTokens *int64 `json:"completion_tokens"`
		TotalTokens      *int64 `json:"total_tokens"`
		InputTokens      *int64 `json:"input_tokens"`
		OutputTokens     *int64 `json:"output_tokens"`
	} `json:"usage"`
	Code int `json:"code"`
}

// TokenUsage contains the token counts reported by an inference response.
type TokenUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

// streamBufferOverflow is stored in streamBuffers (in place of the actual trailing bytes)
// to mark that a request's current SSE line grew past maxStreamBufferSize. It is a
// zero-length, non-nil slice, which is otherwise never stored (the normal path only stores
// a tail once len(tail) > 0), so it is unambiguous as a sentinel.
var streamBufferOverflow = []byte{}

// processStreamingResponse scans one response body chunk of a streaming request. It
// returns the latest usage the stream has reported and whether the stream has reached
// its final usage: a usage event without choices (the OpenAI/vLLM usage-only chunk,
// the Responses API "response.completed" event, an Anthropic message_delta), "[DONE]"
// after usage was reported, or the end of the stream. Usage reported earlier, as with
// stream_options.continuous_usage_stats where every chunk carries a running count, is
// kept until then so the request is not finalized while it is still generating.
func processStreamingResponse(requestID string, bodyBytes []byte, endOfStream bool) (TokenUsage, bool, *extProcPb.ProcessingResponse) {
	return processStreamingResponseWithCapture(requestID, requestID, bodyBytes, endOfStream, nil)
}

// processStreamingResponseWithCapture implements processStreamingResponse and,
// when capture is non-nil, populates per-stream telemetry usage and optional
// engine-native metrics without altering SSE framing or client-visible errors.
// bufferKey must be unique to the request (RoutingContext.TrackerKey); requestID,
// which concurrent requests of one trace share, is only for logs.
//
//nolint:gocyclo // One pass over one chunk: line carry-over and event parsing share its state.
func processStreamingResponseWithCapture(requestID, bufferKey string, bodyBytes []byte, endOfStream bool, capture *perfResponseCapture) (TokenUsage, bool, *extProcPb.ProcessingResponse) {
	var usage TokenUsage
	seenUsage := false
	if v, ok := streamUsage.Load(bufferKey); ok {
		if latest, ok := v.(TokenUsage); ok {
			usage, seenUsage = latest, true
		}
	}
	final := endOfStream
	defer func() {
		if final {
			streamUsage.Delete(bufferKey)
		} else if seenUsage {
			streamUsage.Store(bufferKey, usage)
		}
	}()

	// HandleResponseBody runs once per ext_proc callback, and Envoy delivers response
	// body chunks as TCP data arrives rather than aligned to SSE line boundaries. A
	// "data: {...}" line (and the "usage" field inside it) can therefore be split
	// across two consecutive calls, and the split can land anywhere in the line --
	// not only after "usage" has already appeared. Reassemble any trailing partial
	// line carried over from the previous chunk before scanning.
	if v, ok := streamBuffers.LoadAndDelete(bufferKey); ok {
		buf, ok := v.([]byte)
		if !ok {
			klog.Warningf("streamBuffers held unexpected type %T for requestID %s; discarding", v, requestID)
		} else if len(buf) == 0 {
			// A previous call gave up on this line after it exceeded maxStreamBufferSize
			// (see below). Discard bytes up to and including the next newline -- the rest
			// of that same oversized line -- without attempting to validate/parse it, since
			// its beginning was already dropped, then resume normal processing on whatever
			// follows.
			if idx := bytes.IndexByte(bodyBytes, '\n'); idx >= 0 {
				bodyBytes = bodyBytes[idx+1:]
			} else {
				if !endOfStream {
					streamBuffers.Store(bufferKey, streamBufferOverflow)
				}
				return usage, final, nil
			}
		} else if !endOfStream && len(buf)+len(bodyBytes) <= maxStreamBufferSize && bytes.IndexByte(bodyBytes, '\n') < 0 {
			// Still mid-line: extend the carried bytes instead of copying the whole line again.
			streamBuffers.Store(bufferKey, append(buf, bodyBytes...))
			return usage, final, nil
		} else {
			bodyBytes = append(buf, bodyBytes...)
		}
	}

	// Unless this is the final chunk, carve off any trailing line that isn't yet
	// newline-terminated and carry it over to the next call, regardless of whether
	// it currently contains "usage" -- the "usage" key itself may not have arrived
	// yet. This keeps the scanning below operating only on complete lines, so a
	// chunk boundary landing mid-JSON never gets misreported as malformed JSON.
	//
	// The carried-over tail is capped so a malformed upstream that never emits a newline
	// cannot grow this buffer without bound. A single SSE event legitimately exceeding the
	// cap (e.g. a large tool-call/reasoning/multimodal delta arriving as one long line) must
	// not abort the client's stream with a 500 -- that reproduces the original bug this
	// buffering was added to fix. So instead of erroring, drop the oversized tail, skip usage
	// extraction for that one line, and let the stream continue; the loss is logged.
	if !endOfStream {
		if idx := bytes.LastIndexByte(bodyBytes, '\n'); idx >= 0 {
			if tail := bodyBytes[idx+1:]; len(tail) > 0 {
				if len(tail) > maxStreamBufferSize {
					klog.Warningf("requestID %s: buffered SSE line exceeded %d bytes; dropping remainder, usage extraction for that line may be lost", requestID, maxStreamBufferSize)
					streamBuffers.Store(bufferKey, streamBufferOverflow)
				} else {
					streamBuffers.Store(bufferKey, bytes.Clone(tail))
				}
				bodyBytes = bodyBytes[:idx+1]
			}
		} else if len(bodyBytes) > 0 {
			if len(bodyBytes) > maxStreamBufferSize {
				klog.Warningf("requestID %s: buffered SSE line exceeded %d bytes; dropping remainder, usage extraction for that line may be lost", requestID, maxStreamBufferSize)
				streamBuffers.Store(bufferKey, streamBufferOverflow)
			} else {
				streamBuffers.Store(bufferKey, bytes.Clone(bodyBytes))
			}
			bodyBytes = nil
		}
	}

	// The previous implementation unmarshalled every single SSE chunk into a struct (openai.ChatCompletionChunk).
	// This caused significant CPU overhead and high GC pressure under heavy concurrency.
	// The new implementation uses zero-allocation  byte scanning and pre-filtering,
	// selectively extracting only the "usage" metadata via gjson for chunks that carry it
	// (only the final chunk, unless the client set continuous_usage_stats).
	// After a running usage was reported, "[DONE]" ends the stream even in a chunk
	// that carries no usage of its own.
	scanChunk, hasUsageKey, metricsOnly := shouldScanStreamingChunk(bodyBytes, seenUsage, capture)
	if scanChunk {
		remaining := bodyBytes

		for len(remaining) > 0 {
			var line []byte
			// Manually find the newline to avoid the allocations of bytes.Split.
			// Every line here is guaranteed complete: bodyBytes was trimmed to a
			// newline boundary above unless this is the final chunk, in which case
			// a trailing line with no newline is legitimately the last line.
			if idx := bytes.IndexByte(remaining, '\n'); idx >= 0 {
				line = remaining[:idx]
				remaining = remaining[idx+1:]
			} else {
				line = remaining
				remaining = nil
			}

			// Handle SSE \r\n line endings. bytes.TrimSpace safely strips trailing \r
			// as well as any leading/trailing whitespace.
			line = bytes.TrimSpace(line)

			// Look for the SSE data prefix
			if bytes.HasPrefix(line, []byte("data:")) {
				// Slice the "data:" prefix (zero allocation)
				jsonBytes := bytes.TrimSpace(line[5:])

				// Check for the end of the stream
				if bytes.Equal(jsonBytes, []byte("[DONE]")) {
					if seenUsage {
						final = true
					}
					continue
				}

				// While gjson.ValidBytes is O(N), it does not degrade gateway throughput.
				// Guarded by the bytes.Contains pre-filter, it bypasses the hot path of streaming standard text
				// and only executes on chunks that carry usage, ensuring strict correctness.
				if !gjson.ValidBytes(jsonBytes) {
					if metricsOnly {
						continue
					}
					return usage, final, util.GenerateErrorResponse(
						envoyTypePb.StatusCode_InternalServerError,
						[]*configPb.HeaderValueOption{{Header: &configPb.HeaderValue{
							Key: HeaderErrorStreaming, RawValue: []byte("true"),
						}}},
						"malformed JSON in SSE stream", "", "")
				}

				if !metricsOnly {
					if eventUsage, ok, isFinal, eventCapture := parseSSEUsage(jsonBytes, usage, capture); ok {
						// Counts are cumulative, not increments. Anthropic message deltas
						// retain input usage from message_start when only output is reported.
						usage, seenUsage = eventUsage, true
						if capture != nil {
							*capture = eventCapture
						}
						if isFinal {
							final = true
						}
					}
				}
				extractEngineNativeMetrics(jsonBytes, capture)
			}
		}
		// warnings when "usage" is triggered by a false positive in generated content.
		if !seenUsage && hasUsageKey {
			klog.V(4).Infof("usage string detected but no valid tokens parsed (likely generated text), requestID: %s", requestID)
		}
	}

	return usage, final, nil
}

// parseSSEUsage extracts the usage object from one SSE event's JSON. ok reports
// whether the event carries usage; final reports whether it is the stream's final
// usage rather than a running count. Anthropic deltas retain counts omitted
// from that event; other response formats report complete usage snapshots.
func parseSSEUsage(jsonBytes []byte, previous TokenUsage, prevCapture *perfResponseCapture) (usage TokenUsage, ok bool, final bool, capture perfResponseCapture) {
	// Anthropic streams split usage between message_start.message.usage and
	// message_delta.usage. Deltas are cumulative and may omit input_tokens;
	// preserve absent counts while allowing an explicitly reported zero to replace them.
	if prevCapture != nil && prevCapture.hasEngineNative {
		capture.engineNative = prevCapture.engineNative
		capture.hasEngineNative = true
	}
	eventType := gjson.GetBytes(jsonBytes, "type").String()
	usagePath := "usage"
	switch eventType {
	case "message_start":
		usagePath = "message.usage"
		capture.disjointCacheInputTokens = true
	case "message_delta":
		usage = previous
		if prevCapture != nil {
			capture = *prevCapture
		}
		capture.disjointCacheInputTokens = true
	}
	usageResult := gjson.GetBytes(jsonBytes, usagePath)
	if !usageResult.Exists() {
		// The Responses API nests its terminal usage under response.
		usageResult = gjson.GetBytes(jsonBytes, "response.usage")
	}
	if !usageResult.Exists() || !usageResult.IsObject() {
		return usage, false, false, capture
	}
	switch eventType {
	case "message_start":
		// Recording the prompt must not finalize accounting before generation.
		final = false
	case "message_delta":
		stopReason := gjson.GetBytes(jsonBytes, "delta.stop_reason")
		final = stopReason.Exists() && stopReason.Type != gjson.Null
	default:
		// An OpenAI usage object beside choices is a running count.
		choices := gjson.GetBytes(jsonBytes, "choices")
		final = !choices.IsArray() || !choices.Get("0").Exists()
	}

	// The Responses API uses input_tokens/output_tokens instead of
	// prompt_tokens/completion_tokens, so fall back to those names only when
	// the primary field is genuinely absent (Exists() == false), since a
	// zero count is a semantically valid value.
	if pt := usageResult.Get("prompt_tokens"); pt.Exists() {
		usage.PromptTokens = pt.Int()
		capture.hasInput = pt.Type == gjson.Number
	} else if it := usageResult.Get("input_tokens"); it.Exists() {
		usage.PromptTokens = it.Int()
		capture.hasInput = it.Type == gjson.Number
	}
	if ct := usageResult.Get("completion_tokens"); ct.Exists() {
		usage.CompletionTokens = ct.Int()
		capture.hasOutput = ct.Type == gjson.Number
	} else if ot := usageResult.Get("output_tokens"); ot.Exists() {
		usage.CompletionTokens = ot.Int()
		capture.hasOutput = ot.Type == gjson.Number
	}
	if prevCapture != nil {
		extractUsageCacheDetails(usageResult, &capture)
	}
	if tt := usageResult.Get("total_tokens"); tt.Exists() && tt.Type != gjson.Null {
		usage.TotalTokens = tt.Int()
	} else {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage, true, final, capture
}

func newEmptyResponseBodyResponse() *extProcPb.ProcessingResponse {
	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_ResponseBody{
			ResponseBody: &extProcPb.BodyResponse{
				Response: &extProcPb.CommonResponse{},
			},
		},
	}
}

func reuseOrNewEmptyResponseBody(slot **extProcPb.ProcessingResponse) *extProcPb.ProcessingResponse {
	if slot == nil {
		return newEmptyResponseBodyResponse()
	}
	if *slot == nil {
		*slot = newEmptyResponseBodyResponse()
	}
	return *slot
}

// HandleResponseBody parses and accounts for a response body but deliberately
// does not finalize cache bookkeeping or release routerCtx. Process owns that
// lifecycle and keeps the context valid until its final deferred cleanup.
// The unused integer argument is retained for existing callers.
func (s *Server) HandleResponseBody(ctx context.Context, routerCtx *types.RoutingContext, requestID string, req *extProcPb.ProcessingRequest, user utils.User, _ int64, model string, stream bool, hasCompleted bool) (*extProcPb.ProcessingResponse, bool, TokenUsage) {
	return s.handleResponseBody(ctx, routerCtx, requestID, req, user, model, stream, hasCompleted, nil, nil)
}

// handleResponseBody implements HandleResponseBody, lazily initializing and
// reusing *passThroughSlot (when passThroughSlot is non-nil) for unchanged
// pass-through chunks that emit no headers or body edits.
func (s *Server) handleResponseBody(ctx context.Context, routerCtx *types.RoutingContext, requestID string, req *extProcPb.ProcessingRequest, user utils.User, model string, stream bool, hasCompleted bool, passThroughSlot **extProcPb.ProcessingResponse, perf *perfState) (*extProcPb.ProcessingResponse, bool, TokenUsage) {
	if routerCtx == nil {
		return util.GenerateErrorResponse(
			envoyTypePb.StatusCode_InternalServerError,
			nil,
			"routing context is nil", "", ""), true, TokenUsage{}
	}
	b := req.Request.(*extProcPb.ProcessingRequest_ResponseBody)
	arrival := time.Now()
	capture := perf.responseCapture()

	// Record the arrival time of the first response body chunk. For streaming
	// responses HandleResponseBody runs once per SSE chunk, but request_end
	// metrics are only emitted on the final chunk. Without capturing the first
	// arrival here, TTFT and KV-transfer time would be measured from the last
	// chunk (≈ total request time) instead of the first token.
	if stream && routerCtx.FirstTokenTime.IsZero() {
		routerCtx.FirstTokenTime = arrival
	}

	var processingRes *extProcPb.ProcessingResponse
	var usage TokenUsage
	var headers []*configPb.HeaderValueOption
	complete := hasCompleted

	// Omitted tracer.Start(ctx, "HandleResponseBody") here to avoid excessive CPU and gRPC overhead.
	// Creating a span for each individual token in the stream is too resource-intensive.

	if stream {
		var streamRes *extProcPb.ProcessingResponse
		var final bool
		usage, final, streamRes = processStreamingResponseWithCapture(requestID, routerCtx.TrackerKey(), b.ResponseBody.GetBody(), b.ResponseBody.EndOfStream, capture)
		if streamRes != nil {
			if streamRes.GetImmediateResponse() != nil {
				routerCtx.RespError = true
			}
			complete = true
			return streamRes, complete, usage
		}
		s.observePerfStreamingChunk(perf, routerCtx, b.ResponseBody.GetBody(), b.ResponseBody.EndOfStream, arrival)
		if !final {
			// Usage seen so far is a running count; account for it once the stream ends.
			usage = TokenUsage{}
		}
	} else {
		if !routerCtx.PassThrough && isLanguageRequest(routerCtx.ReqPath) {
			processingRes, complete, usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens = processLanguageResponseWithPassThrough(requestID, routerCtx.TrackerKey(), b, passThroughSlot, capture)
			if processingRes != nil {
				if processingRes.GetImmediateResponse() != nil {
					routerCtx.RespError = true
				}
				return processingRes, complete, usage
			}
		} else if videoResp, videoComplete, handled := s.handleVideoJobResponseBody(ctx, requestID, routerCtx, b); handled {
			// Video create/status responses carry ids the client must never see, so
			// they are held and rewritten instead of forwarded as-is. /content and
			// /v1/videos/sync are not handled here: they keep streaming untouched.
			if isErrorImmediateResponse(videoResp) {
				routerCtx.RespError = true
			}
			return videoResp, videoComplete, usage
		}
	}

	if usage.TotalTokens != 0 {
		complete = true

		// Count token per user. The response is already generated and the client
		// is already receiving it, so a failed increment is reported but must not
		// replace it: an ImmediateResponse now would reset a response that has
		// been served.
		if user.Name != "" {
			tpm, err := s.ratelimiter.Incr(routerCtx, fmt.Sprintf("%v_TPM_CURRENT", user.Name), usage.TotalTokens)
			if err != nil {
				reason := "error"
				if routerCtx.Err() != nil {
					// The request was cancelled or timed out, typically a client
					// that went away; not worth an error line each time.
					reason = "cancelled"
					klog.V(3).InfoS("TPM increment abandoned with the request", "user", user.Name, "requestID", requestID, "tokens", usage.TotalTokens, "err", err)
				} else {
					klog.ErrorS(err, "fail to increment TPM for user", "user", user.Name, "requestID", requestID, "tokens", usage.TotalTokens)
				}
				// With a streamed response body the header below may never reach
				// a client, so the counter is what shows the uncharged tokens.
				metrics.EmitMetricToPrometheus(routerCtx, nil, metrics.GatewayTPMIncrementFailuresTotal,
					&metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"reason": reason})
				headers = util.BuildEnvoyProxyHeaders(headers, HeaderErrorIncrTPM, "true")
			} else {
				headers = util.BuildEnvoyProxyHeaders(headers, HeaderUpdateTPM, strconv.FormatInt(tpm, 10))
			}
		}

		headers = util.BuildEnvoyProxyHeaders(headers, HeaderRequestID, routerCtx.RequestID)
		// arrival is this (final) chunk's arrival time, i.e. the true request-end time.
		// requestEndHelper derives TTFT from routerCtx.FirstTokenTime for streaming
		// requests, so passing the final arrival here (rather than the first chunk's)
		// keeps decode-time/KV-transfer math, which spans first-token-to-end, correct.
		fields := s.requestEndHelper(routerCtx, arrival, usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens)
		if routerCtx.Span != nil {
			routerCtx.Span.SetAttributes(util.FieldsToAttributes(fields)...)
		}
		klog.InfoS("request_end", fields...)
	} else if b.ResponseBody.EndOfStream {
		complete = true
	}

	if len(headers) == 0 {
		return reuseOrNewEmptyResponseBody(passThroughSlot), complete, usage
	}

	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_ResponseBody{
			ResponseBody: &extProcPb.BodyResponse{
				Response: &extProcPb.CommonResponse{
					HeaderMutation: &extProcPb.HeaderMutation{
						SetHeaders: headers,
					},
				},
			},
		},
	}, complete, usage
}

func isLanguageRequest(requestPath string) bool {
	nonLanguagePrefixes := []string{
		// Image
		PathImagesGenerations,
		PathImagesEdits,

		// Video
		PathVideoGenerations,
		// Prefix match: also covers /v1/videos/sync and the GET/DELETE sub-resources
		// (/v1/videos/{id}, /v1/videos/{id}/content).
		PathVideos,

		// Audio
		PathAudioTranscriptions,
		PathAudioTranslations,
		// Speech generation returns binary audio, which may arrive in several chunks, so its
		// response is forwarded byte-for-byte and never parsed as JSON or SSE. The prefix also
		// covers PathAudioSpeechBatch, whose JSON body inlines every item's base64 audio and can
		// run to many megabytes; its HTTP 200 does not say whether individual items failed.
		PathAudioSpeech,
		// Audio generation returns binary audio just as speech does, and it is a different prefix.
		PathAudioGenerate,
		// The voice catalog answers with small JSON documents (a list, an upload receipt, a
		// delete message) that are not completions and carry no usage. The prefix also covers
		// DELETE /v1/audio/voices/{name}.
		PathAudioVoices,

		// Tokenization and token counting
		PathTokenize,
		PathMessagesCountTokens,
	}
	for _, prefix := range nonLanguagePrefixes {
		if strings.HasPrefix(requestPath, prefix) {
			return false
		}
	}
	return true
}

func isErrorImmediateResponse(resp *extProcPb.ProcessingResponse) bool {
	imm := resp.GetImmediateResponse()
	return imm != nil && int(imm.GetStatus().GetCode()) >= http.StatusBadRequest
}

// passThroughOversizeResponse forwards an over-cap non-streamed response body unchanged. The
// body was never fully buffered, so usage cannot be read: a non-final chunk returns CONTINUE
// (empty CommonResponse) so Envoy forwards it, and the final chunk clears the pass-through
// marker and finalizes the request with zero usage (it therefore goes uncharged -- see the
// gateway_response_buffer_overflow_total counter emitted when the cap is first crossed).
// nolint:nakedret
func passThroughOversizeResponse(bufferKey string, b *extProcPb.ProcessingRequest_ResponseBody, passThroughSlot **extProcPb.ProcessingResponse) (processingRes *extProcPb.ProcessingResponse, complete bool, promptTokens, completionTokens, totalTokens int64) {
	if b.ResponseBody.EndOfStream {
		requestBuffers.Delete(bufferKey)
		complete = true
		return
	}
	processingRes = reuseOrNewEmptyResponseBody(passThroughSlot)
	return
}

// processLanguageResponse processes output response for /chatcompletions, /completions, /responses and /embedding endpoints.
func processLanguageResponse(requestID string, b *extProcPb.ProcessingRequest_ResponseBody) (processingRes *extProcPb.ProcessingResponse, complete bool, promptTokens, completionTokens, totalTokens int64) {
	return processLanguageResponseWithPassThrough(requestID, requestID, b, nil, nil)
}

// processLanguageResponseWithPassThrough implements processLanguageResponse. bufferKey and
// requestID are as in processStreamingResponseWithCapture.
// nolint:nakedret
func processLanguageResponseWithPassThrough(requestID, bufferKey string, b *extProcPb.ProcessingRequest_ResponseBody, passThroughSlot **extProcPb.ProcessingResponse, capture *perfResponseCapture) (processingRes *extProcPb.ProcessingResponse, complete bool, promptTokens, completionTokens, totalTokens int64) {
	var res *OpenAIResponse
	// Retrieve or create the per-request buffer, keyed by bufferKey. Load first so a fresh
	// &bytes.Buffer{} is not allocated and immediately discarded on every chunk after the first:
	// LoadOrStore evaluates its argument on every call, even on a hit, so a multi-chunk response
	// would otherwise churn one throwaway buffer per chunk. Only construct one when this request
	// has no buffer yet. Chunks for a given request arrive sequentially, but LoadOrStore still
	// resolves the create safely.
	buf, ok := requestBuffers.Load(bufferKey)
	if !ok {
		buf, _ = requestBuffers.LoadOrStore(bufferKey, &bytes.Buffer{})
	}
	buffer := buf.(*bytes.Buffer)

	// If this response already exceeded the cap on an earlier chunk, it is in pass-through
	// mode: do not buffer or parse it again, just forward the rest and finalize with zero usage.
	if buffer == requestBufferOverflow {
		return passThroughOversizeResponse(bufferKey, b, passThroughSlot)
	}

	// Bound the per-request buffer *before* appending, so an over-cap chunk is never copied or
	// grown into. The default router streams the main language routes (response body: Streamed),
	// so without a limit here a large non-streamed response -- a big max_tokens generation, a
	// large embeddings batch, or a misbehaving/malicious upstream -- accumulates in requestBuffers
	// without bound, and under concurrency grows gateway memory process-wide.
	//
	// Once over the cap we cannot fail the request: with Streamed response bodies Envoy has
	// already sent the 200 and every earlier chunk to the client, so an error/status change no
	// longer reaches it. Instead, stop buffering this response -- free the buffer, switch to
	// pass-through, forward the remaining body unchanged, and skip usage extraction for this one
	// request (counted and logged so operators can see the uncharged request). That bounds the
	// requestBuffers memory, which is the actual risk, without truncating a response in flight.
	if maxResponseBodySize > 0 && buffer.Len()+len(b.ResponseBody.Body) > maxResponseBodySize {
		klog.Warningf("requestID %s: non-streamed response body exceeded %d bytes (at least %d); not buffering further, forwarding and skipping usage", requestID, maxResponseBodySize, buffer.Len()+len(b.ResponseBody.Body))
		requestBuffers.Store(bufferKey, requestBufferOverflow) // replaces (and frees) the real buffer
		// Emit a model-less counter. processLanguageResponse has no routingCtx here; EmitMetricToPrometheus
		// tolerates a nil one, but pass an empty context to match the convention used elsewhere (e.g.
		// gateway.go's GatewayRequestTotal emit) and stay safe against future label additions.
		metrics.EmitMetricToPrometheus(&types.RoutingContext{}, nil, metrics.GatewayResponseBufferOverflowTotal, &metrics.SimpleMetricValue{Value: 1.0}, nil)
		return passThroughOversizeResponse(bufferKey, b, passThroughSlot)
	}

	// Append data to per-request buffer
	buffer.Write(b.ResponseBody.Body)

	if !b.ResponseBody.EndOfStream {
		// Partial data received, wait for more chunks, we just return a common response here.
		processingRes = reuseOrNewEmptyResponseBody(passThroughSlot)
		return
	}

	// Last part received, process the full response
	finalBody := buffer.Bytes()
	// Clean up the buffer after final processing
	requestBuffers.Delete(bufferKey)

	if err := sonic.Unmarshal(finalBody, &res); err != nil {
		klog.ErrorS(err, "error to unmarshal response", "requestID", requestID, "responseBody", string(finalBody))
		complete = true
		processingRes = util.BuildErrorResponse(envoyTypePb.StatusCode_InternalServerError, err.Error(), "", "", HeaderErrorResponseUnmarshal, "true")
		return
	}

	if len(res.Model) == 0 {
		// The body is not a recognized OpenAI response. Normalize any upstream error payload
		// (nested {"error":{...}} or the flat shape) to a single envelope and pass it through;
		// headerStatus == 0 because this 200 path carries a fake-success status, so the real
		// status is derived from the body's numeric code (see upstreamErrorHTTPStatus).
		if body, code, ok := normalizeUpstreamErrorBody(finalBody, 0); ok {
			klog.ErrorS(ErrorUnknownResponse, "unexpected response", "requestID", requestID, "responseBody", string(finalBody))
			complete = true
			errHeaders := util.BuildEnvoyProxyHeaders(nil, HeaderErrorResponseUnknown, "true")
			processingRes = util.BuildErrorResponseWithBody(code, body, errHeaders)
			return
		}

		// Fallback: the body is not a recognizable error payload (e.g. non-JSON or an
		// arbitrary object). Wrap the reassembled finalBody as the error message rather
		// than the current chunk, so multi-chunk error bodies are preserved in full.
		msg := ErrorUnknownResponse.Error()
		responseBodyContent := string(finalBody)
		if len(responseBodyContent) != 0 {
			msg = responseBodyContent
		}
		klog.ErrorS(ErrorUnknownResponse, "unexpected response", "requestID", requestID, "responseBody", responseBodyContent)

		code := envoyTypePb.StatusCode_InternalServerError
		if res.Code >= 100 && res.Code < 600 {
			code = envoyTypePb.StatusCode(res.Code)
		}

		complete = true
		processingRes = util.BuildErrorResponse(code, msg, "", "", HeaderErrorResponseUnknown, "true")
		return
	}

	if res.Usage != nil {
		// Prefer the prompt/completion names; fall back to the Responses API's
		// input/output aliases only when the primary field is genuinely absent
		// (nil), not merely zero.
		if res.Usage.PromptTokens != nil {
			promptTokens = *res.Usage.PromptTokens
		} else if res.Usage.InputTokens != nil {
			promptTokens = *res.Usage.InputTokens
		}
		if res.Usage.CompletionTokens != nil {
			completionTokens = *res.Usage.CompletionTokens
		} else if res.Usage.OutputTokens != nil {
			completionTokens = *res.Usage.OutputTokens
		}
		if capture != nil {
			capture.hasInput = res.Usage.PromptTokens != nil || res.Usage.InputTokens != nil
			capture.hasOutput = res.Usage.CompletionTokens != nil || res.Usage.OutputTokens != nil
		}
		if res.Usage.TotalTokens != nil {
			totalTokens = *res.Usage.TotalTokens
		} else {
			// Some engines report no total (/v1/systemone, on vLLM and SGLang, sends only
			// input_tokens/output_tokens). HandleResponseBody skips TPM accounting and
			// request_end for a zero total, so derive it rather than leave the request
			// unmetered. An explicit total_tokens, even 0, is trusted as sent.
			totalTokens = promptTokens + completionTokens
		}
	}
	extractNonStreamingPerfCapture(finalBody, capture)
	return
}

// normalizeUpstreamErrorBody normalizes an upstream engine's error payload to the nested
// {"error": {...}} shape. It recognizes both the nested form ({"error": {...}}) and the
// flat form where the error fields sit at the top level. It returns the normalized body,
// the HTTP status to use for the response, and whether the body was a recognizable error
// payload (false for invalid JSON, a non-object "error" field, or for flat payloads:
// missing message). For nested payloads, a missing message falls back to a generic error
// string rather than rejecting the payload.
//
// headerStatus is the upstream HTTP status the gateway observed (> 0 for a real non-200
// :status, 0 when the 200 header is a fake success over an error body). The HTTPS-status
// precedence rule (header wins over body code, semantic string code only preserved) lives in
// upstreamErrorHTTPStatus.
func normalizeUpstreamErrorBody(body []byte, headerStatus int) (string, envoyTypePb.StatusCode, bool) {
	if !gjson.ValidBytes(body) {
		return "", 0, false
	}

	nested := gjson.GetBytes(body, "error")
	if nested.Exists() && nested.IsObject() {
		return renderErrorBody(nested), upstreamErrorHTTPStatus(nested, headerStatus), true
	}

	// Flat shape: the error fields sit at the top level. Require a JSON object with a
	// message field so ordinary (non-error) responses such as arrays or primitives are
	// not misclassified.
	flat := gjson.ParseBytes(body)
	if !flat.IsObject() || !flat.Get("message").Exists() {
		return "", 0, false
	}
	return renderErrorBody(flat), upstreamErrorHTTPStatus(flat, headerStatus), true
}

// renderErrorBody renders the normalized {"error": {...}} JSON body from a gjson Result
// representing either the nested error object or the flat error object. Fields absent from
// the upstream payload are emitted as JSON null, except message which falls back to a
// generic error string. The "code" field preserves whatever type the upstream supplied
// (integer HTTP status, string semantic code, or null) verbatim.
func renderErrorBody(e gjson.Result) string {
	obj := map[string]interface{}{}

	if m := e.Get("message"); m.Exists() && m.Type != gjson.Null {
		obj["message"] = m.String()
	} else {
		obj["message"] = ErrorUnknownResponse.Error()
	}

	if t := e.Get("type"); t.Exists() && t.Type != gjson.Null {
		obj["type"] = t.String()
	} else {
		obj["type"] = nil
	}

	if p := e.Get("param"); p.Exists() && p.Type != gjson.Null {
		obj["param"] = p.Value()
	} else {
		obj["param"] = nil
	}

	if c := e.Get("code"); c.Exists() && c.Type != gjson.Null {
		obj["code"] = c.Value()
	} else {
		obj["code"] = nil
	}

	body, err := sonic.Marshal(map[string]interface{}{"error": obj})
	if err != nil {
		klog.ErrorS(err, "failed to marshal upstream error body")
		return `{"error":{"message":"internal server error while formatting error response","type":"api_error","code":null,"param":null}}`
	}
	return string(body)
}

// upstreamErrorHTTPStatus derives the envoy HTTP status for an upstream error payload.
// Precedence (unified across both response paths via headerStatus):
//
//  1. headerStatus > 0 (a real non-200 :status): use it — authoritative, and the body's own
//     "code" must not override a genuine transport status.
//  2. headerStatus == 0 (a 200 body that smuggled an error): the 200 header is a fake success,
//     so derive the status from the body's numeric "code" (stringified integers like "400" too)
//     — this stops clients getting HTTP 200 wrapping an error body.
//  3. A non-numeric semantic "code" (e.g. "invalid_api_key") never derives the status; it is
//     only preserved verbatim in the body. Residual case with no usable status: return 500.
//
// Callers MUST pass the real observed header status (respErrorCode on the non-200 path, 0 on
// the 200 path) rather than re-deriving it, so the rule stays in one place.
func upstreamErrorHTTPStatus(e gjson.Result, headerStatus int) envoyTypePb.StatusCode {
	if headerStatus > 0 {
		return envoyTypePb.StatusCode(headerStatus)
	}
	c := e.Get("code")
	if c.Exists() && c.Type == gjson.Number {
		if v := c.Int(); v >= 100 && v < 600 {
			return envoyTypePb.StatusCode(v)
		}
	}
	// Some upstream engines or intermediary proxies stringify the status code.
	if c.Exists() && c.Type == gjson.String {
		if v, err := strconv.Atoi(c.String()); err == nil {
			if v >= 100 && v < 600 {
				return envoyTypePb.StatusCode(v)
			}
		}
	}
	return envoyTypePb.StatusCode_InternalServerError
}

func (s *Server) requestEndHelper(routingCtx *types.RoutingContext, arrival time.Time,
	promptTokens, completionTokens, totalTokens int64) []interface{} {
	requestID := routingCtx.RequestID
	model := routingCtx.Model
	var targetPod *v1.Pod
	if routingCtx.HasRouted() {
		targetPod = routingCtx.TargetPod()
	}

	fields := []interface{}{
		"request_id", requestID,
		"model_name", model,
		"prompt_tokens", promptTokens,
		"completion_tokens", completionTokens,
		"total_tokens", totalTokens,
	}
	pBucket := tokenBucketLabel(promptTokens)
	cBucket := tokenBucketLabel(completionTokens)
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayPromptTokenBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": pBucket})
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayCompletionTokenBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": cBucket})
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayInputTokensTotal, &metrics.SimpleMetricValue{Value: float64(promptTokens)}, nil)
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayOutputTokensTotal, &metrics.SimpleMetricValue{Value: float64(completionTokens)}, nil)
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayRequestsWithUsageTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"has_usage": "true"})

	if targetPod != nil {
		outstandingRequestCount := math.Max(0, getRunningRequestsByPod(s, targetPod.Name, targetPod.Namespace)-1)
		fields = append(fields,
			"target_pod", targetPod.Name,
			"outstanding_request_count", outstandingRequestCount)
	}
	// Same keys and values as request_start, so a request's start and end lines can be
	// filtered by strategy without joining them. Omitted when routing is delegated to the
	// HTTPRoute (RouterNotSet), as request_start omits them too. resolved_strategy is the
	// actual (possibly load-balance/least-request-top-k blended) composite RouterManager.Select
	// used -- see ResolvedStrategy's doc comment.
	if routingCtx.Algorithm != "" {
		fields = append(fields, "routing_strategy", routingCtx.Algorithm, "resolved_strategy", routingCtx.ResolvedStrategy)
	}

	ttft := arrival.Sub(routingCtx.RequestTime)
	if routingCtx.Stream && !routingCtx.FirstTokenTime.IsZero() {
		ttft = routingCtx.FirstTokenTime.Sub(routingCtx.RequestTime)
	}
	if routingCtx.Stream {
		ttftBucket := durationBucketLabel(ttft)
		metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayTTFTBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": ttftBucket})
	}

	if resolved, _ := routing.ResolveExclusiveStrategy(string(routingCtx.Algorithm)); resolved == string(routing.RouterPD) {
		// Combined pods have no separate prefill leg, so routing ends at pod selection.
		routingTime := routingCtx.GetRoutingDelay()
		if !routingCtx.PrefillStartTime.IsZero() {
			routingTime = routingCtx.PrefillStartTime.Sub(routingCtx.RequestTime)
		}
		fields = append(fields,
			"routing_time_taken", routingTime,
			"ttft", ttft,
		)
		metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayRoutingTimeBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(routingTime)})
		if !routingCtx.PrefillEndTime.IsZero() {
			prefillTime := routingCtx.PrefillEndTime.Sub(routingCtx.PrefillStartTime)
			// KV transfer: time from prefill HTTP completion to first decode token.
			kvTransferTime := ttft - routingCtx.PrefillEndTime.Sub(routingCtx.RequestTime)
			// Decode generation: time from first token to request end. Do not use
			// PrefillEndTime here — that interval includes KV transfer and would
			// double-count kv_transfer_time_taken when summing phase latencies.
			decodeTime := arrival.Sub(routingCtx.PrefillEndTime)
			if routingCtx.Stream && !routingCtx.FirstTokenTime.IsZero() {
				decodeTime = arrival.Sub(routingCtx.FirstTokenTime)
			}
			fields = append(fields,
				"prefill_time_taken", prefillTime,
				"kv_transfer_time_taken", kvTransferTime,
				"decode_time_taken", decodeTime,
			)
			metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayPrefillTimeBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(prefillTime)})
			metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayKVTransferTimeBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(kvTransferTime)})
			metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayDecodeTimeBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(decodeTime)})
			if routingCtx.Stream && completionTokens > 0 && decodeTime > 0 {
				tpot := time.Duration(decodeTime.Nanoseconds() / completionTokens)
				metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayTPOTBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(tpot)})
			}
			if ttft > effectiveTTFTThreshold(routingCtx) {
				// Keep every label bounded: request_id and raw per-phase
				// durations are unique per request, so using them as labels
				// creates unbounded series. The exact values are already on
				// the request_end log line and OTel span.
				metrics.EmitMetricToPrometheus(routingCtx, nil, metrics.GatewayFirstTokenDelayOver1sTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{
					"p_bucket":      pBucket,
					"c_bucket":      cBucket,
					"ttft_bucket":   durationBucketLabel(ttft),
					"slowest_stage": slowestTTFTStage(routingTime, prefillTime, kvTransferTime),
				})
				fields = append(fields, "slow_ttft", true)
			}
		}
	} else if routingCtx.Algorithm != "" {
		fields = append(fields, "routing_time_taken", routingCtx.GetRoutingDelay())
		if routingCtx.Stream && completionTokens > 0 {
			decodeTimeApprox := routingCtx.Elapsed(time.Now()) - ttft
			if decodeTimeApprox > 0 {
				tpot := time.Duration(decodeTimeApprox.Nanoseconds() / completionTokens)
				metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayTPOTBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": durationBucketLabel(tpot)})
			}
		}
	}
	fields = append(fields, "total_time_taken", routingCtx.Elapsed(time.Now()))
	metrics.EmitMetricToPrometheus(routingCtx, targetPod, metrics.GatewayTotalTimeBucketTotal, &metrics.SimpleMetricValue{Value: 1.0}, map[string]string{"bucket": totalTimeBucketLabel(routingCtx.Elapsed(time.Now()))})
	return fields
}

// slowestTTFTStage returns the PD phase with the largest share of TTFT.
// The three phases sum to TTFT, and the result is a bounded 3-value label.
func slowestTTFTStage(routingTime, prefillTime, kvTransferTime time.Duration) string {
	stage := "routing"
	slowest := routingTime
	if prefillTime > slowest {
		stage, slowest = "prefill", prefillTime
	}
	if kvTransferTime > slowest {
		stage = "kv_transfer"
	}
	return stage
}

// tokenBucketLabel returns a human-readable bucket label for token counts.
// Buckets: [0-256), [256-512), [512-1024), [1024-2048), [2048-4096), [4096-8192), [8192-16384), [16384-32768), [32768+]
func tokenBucketLabel(n int64) string {
	bounds := []int64{256, 512, 1024, 2048, 4096, 8192, 16384, 32768}
	low := int64(0)
	for _, b := range bounds {
		if n < b {
			return fmt.Sprintf("%d-%d", low, b)
		}
		low = b
	}
	return fmt.Sprintf("%d+", low)
}

// Add duration bucketizer: ms buckets [0-1), [1-2), [2-5), [5-10), [20-50), [50-100), [100-200), [200-500), [500-1000), [1000-2000), [2000-5000), [5000+}
func durationBucketLabel(d time.Duration) string {
	return msBucketLabel(d.Milliseconds(), []int64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000})
}

// totalTimeBucketLabel buckets end-to-end request latency with coarser windows suited to full request duration.
// Buckets: [0-100), [100-250), [250-500), [500-1000), [1000-5000), [5000-20000), [20000-60000), [60000+)
func totalTimeBucketLabel(d time.Duration) string {
	return msBucketLabel(d.Milliseconds(), []int64{100, 250, 500, 1000, 5000, 20000, 60000})
}

func msBucketLabel(ms int64, bounds []int64) string {
	if ms < 0 {
		ms = 0
	}
	low := int64(0)
	for _, b := range bounds {
		if ms < b {
			return fmt.Sprintf("%d-%dms", low, b)
		}
		low = b
	}
	return fmt.Sprintf("%dms+", low)
}
