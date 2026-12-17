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

package prefill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const prefillRequestSuccessStatus = "pd-prefill-request-success"

func incPrefillOutstanding() {
	metrics.IncGaugeMetric(
		metrics.GatewayPrefillOutstandingRequests,
		metrics.GetMetricHelp(metrics.GatewayPrefillOutstandingRequests),
		[]string{"gateway_pod"},
		metrics.GatewayPodName(),
	)
}

func decPrefillOutstanding() {
	metrics.DecGaugeMetric(
		metrics.GatewayPrefillOutstandingRequests,
		metrics.GetMetricHelp(metrics.GatewayPrefillOutstandingRequests),
		[]string{"gateway_pod"},
		metrics.GatewayPodName(),
	)
}

// DefaultExecutor is the standard PrefillExecutor. It owns the HTTP client and
// the prefill-request tracker so that prefill logic can be tested in isolation
// from the routing/scoring concerns in pdRouter.
type DefaultExecutor struct {
	httpClient *http.Client
	tracker    *pd.PrefillRequestTracker
	tokenLoad  *pd.TokenLoadTracker // optional; nil when no policy charges it
}

// ExecutorOption customizes a DefaultExecutor.
type ExecutorOption func(*DefaultExecutor)

// WithTokenLoadTracker makes the executor release a request's active
// token-load charge (TokenLoadTracker.ReleaseTokens) at the same point where
// it removes the request from the PrefillRequestTracker: when the prefill
// HTTP call returns, on both the sync and the async path.
func WithTokenLoadTracker(tokenLoad *pd.TokenLoadTracker) ExecutorOption {
	return func(e *DefaultExecutor) { e.tokenLoad = tokenLoad }
}

// effectiveRequestTimeout returns the deadline of this request's prefill call:
// its resolved PD overrides, which carry the AIBRIX_PREFILL_REQUEST_TIMEOUT
// default when its profile sets none.
func (e *DefaultExecutor) effectiveRequestTimeout(routingCtx *types.RoutingContext) time.Duration {
	return routingCtx.PDOverrides().PrefillRequestTimeout
}

// NewDefaultExecutor constructs a DefaultExecutor. httpClient and tracker are
// shared with the router.
func NewDefaultExecutor(httpClient *http.Client, tracker *pd.PrefillRequestTracker, opts ...ExecutorOption) PrefillExecutor {
	e := &DefaultExecutor{
		httpClient: httpClient,
		tracker:    tracker,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// prefillDone is the single point where a finished prefill call is taken off
// the router's ledgers: the request-count tracker always, the token-load
// tracker when one is attached.
func (e *DefaultExecutor) prefillDone(trackerKey string) {
	e.tracker.RemovePrefillRequest(trackerKey)
	if e.tokenLoad != nil {
		e.tokenLoad.ReleaseTokens(trackerKey)
	}
}

// correctDecodeCharge replaces the request's decode token_load charge, which
// the router made from the request body's size when it selected the decode
// pod, with the prompt length the engine reports in its prefill response
// (usage.prompt_tokens, or usage.input_tokens on vLLM's Responses API). The
// body size is a poor estimate for requests with media: inline images count as
// their base64 text, and images given by URL not at all. A response without
// either field leaves the charge alone.
func (e *DefaultExecutor) correctDecodeCharge(trackerKey string, prefillResponse []byte) {
	if e.tokenLoad == nil {
		return
	}
	promptTokens := responsePromptTokens(prefillResponse)
	if promptTokens <= 0 {
		return
	}
	e.tokenLoad.CorrectDecodeCost(trackerKey, promptTokens)
}

// responsePromptTokens returns the prompt length reported by a prefill
// response. Chat/completions and SGLang's Responses API report it as
// usage.prompt_tokens; vLLM's Responses API reports usage.input_tokens.
func responsePromptTokens(prefillResponse []byte) float64 {
	for _, path := range []string{"usage.prompt_tokens", "usage.input_tokens"} {
		result := gjson.GetBytes(prefillResponse, path)
		if result.Type == gjson.Number && result.Float() > 0 {
			return result.Float()
		}
	}
	return 0
}

// recordPrefillCachedTokens extracts the prefill pod's reported cached_tokens
// count and records it on leg so disaggregated PD telemetry uses the prefill
// pod's real cache hit rather than the decode pod's post-KV-transfer
// cached_tokens count. Priority and error handling match extractUsageCacheDetails:
// searching stops at the first prioritized path that exists; explicit JSON null
// leaves PDLegState unset (missing), while a present-but-unusable value
// (negative, non-integer, overflow, or non-numeric type) marks PDLegState invalid.
func recordPrefillCachedTokens(leg *types.PDLegState, prefillResponse []byte) {
	if leg == nil || len(prefillResponse) == 0 {
		return
	}
	if !bytes.Contains(prefillResponse, []byte("cached_tokens")) &&
		!bytes.Contains(prefillResponse, []byte("cache_read_input_tokens")) {
		return
	}
	for _, path := range []string{
		"usage.prompt_tokens_details.cached_tokens",
		"usage.input_tokens_details.cached_tokens",
		"usage.cache_read_input_tokens",
	} {
		result := gjson.GetBytes(prefillResponse, path)
		if !result.Exists() {
			continue
		}
		if result.Type == gjson.Null {
			return
		}
		if result.Type == gjson.Number {
			if n, err := strconv.ParseInt(strings.TrimSpace(result.Raw), 10, 64); err == nil && n >= 0 && n < math.MaxInt64 {
				leg.SetPrefillCachedTokens(n)
				return
			}
		}
		leg.MarkPrefillCachedTokensInvalid()
		return
	}
}

// Execute implements PrefillExecutor. handler is the one the router already
// resolved for this request, so validation and dispatch cannot drift onto
// different handlers for the same engine.
func (e *DefaultExecutor) Execute(routingCtx *types.RoutingContext, prefillPod *v1.Pod, handler engine.EngineHandler, logCtx LogContext) error {
	llmEngine := handler.Name()
	payload, err := PreparePayload(routingCtx, prefillPod, llmEngine, handler)
	if err != nil {
		return fmt.Errorf("failed to prepare prefill payload for request %s: %w", routingCtx.RequestID, err)
	}

	apiURL := fmt.Sprintf("http://%s:%d%s",
		prefillPod.Status.PodIP,
		utils.GetModelPortForPod(routingCtx.RequestID, prefillPod),
		routingCtx.ReqPath)

	fields := []interface{}{
		"request_id", routingCtx.RequestID,
		"llm_engine", llmEngine,
		"model_name", routingCtx.Model,
		"prefill_pod", prefillPod.Name,
		"prefill_url", apiURL,
		"prefill_score_policy", logCtx.PrefillScorePolicy,
		"decode_score_policy", logCtx.DecodeScorePolicy,
		"outstanding_prefill_requests", e.tracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)),
	}
	klog.InfoS("prefill_request_start", fields...)
	// Copy and drop the last two fields (outstanding count) before passing to the
	// completion log; the count is re-fetched after the request finishes. A copy
	// avoids aliasing the underlying array when append is called later.
	var completionFields []interface{}
	if len(fields) >= 2 {
		completionFields = append([]interface{}{}, fields[:len(fields)-2]...)
	} else {
		completionFields = append([]interface{}{}, fields...)
	}

	routingCtx.PrefillStartTime = time.Now()

	// Resolved before the async split: the goroutine must use the same deadline
	// as the sync path, and it must not read the pooled routing context.
	prefillTimeout := e.effectiveRequestTimeout(routingCtx)

	if handler.IsAsync() {
		// The engine coordinates KV transfer out-of-band; return without waiting
		// so Envoy can dispatch the decode leg. How much of the shared contract
		// this mode opts into (client cancellation, a native decode abort, reset
		// after headers) comes from the handler, not from its name.
		policy := engine.AsyncDispatchPolicyFor(handler)
		requestID := routingCtx.RequestID
		// trackerKey keys the gateway-internal load trackers (unlike requestID, which stays the
		// engine/log id). Captured here with the other values because the goroutine below outlives
		// the pooled routingCtx and must not read it after reuse.
		trackerKey := routingCtx.TrackerKey()
		requestTime := routingCtx.RequestTime
		prefillStartTime := routingCtx.PrefillStartTime
		prefillPodName := prefillPod.Name
		prefillPodKey := utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)
		prefillPodIP := prefillPod.Status.PodIP
		model := routingCtx.Model
		asyncContext := context.WithoutCancel(routingCtx.Context)
		if policy.KeepClientCancel {
			// Keep the request's cancellation/deadline, but never the pooled
			// context object itself: the goroutine outlives the stream.
			asyncContext = routingCtx.Context
		}
		asyncCtx := &types.RoutingContext{
			Context:     asyncContext,
			RequestID:   requestID,
			Model:       model,
			Engine:      routingCtx.Engine,
			RequestTime: requestTime,
			ReqHeaders:  maps.Clone(routingCtx.ReqHeaders),
		}
		// Captured before the goroutine starts, and used instead of
		// routingCtx from inside it: this goroutine regularly outlives the
		// client stream, and RoutingContext is pooled, so reporting through it
		// could land on whichever request has since taken the object. The leg
		// is per-incarnation and inert once its request is done.
		leg := routingCtx.PDLeg()
		go func() {
			incPrefillOutstanding()
			defer decPrefillOutstanding()
			defer e.prefillDone(trackerKey)

			prefillResponse, err := e.executeHTTP(apiURL, asyncCtx, payload, prefillTimeout)
			if err != nil {
				if errors.Is(err, context.Canceled) && leg.DecodeResponded() && !policy.ResetAfterHeaders {
					// The ext_proc context also ends on a normal response finish.
					// Decode has answered, so cancellation leaves the late prefill
					// outcome unobserved, rather than proving success or failure.
					// ResetAfterHeaders engines can answer before KV arrives and
					// must retain failure handling, including decode charge release.
					leg.FinishDecodeAbort()
					klog.V(4).InfoS("prefill_request_outcome_unobserved",
						"request_id", requestID,
						"llm_engine", llmEngine,
						"prefill_pod", prefillPodName,
						"elapsed", time.Since(requestTime))
					return
				}
				emitPrefillFailureMetric(asyncCtx, err)
				if logCtx.OnFailure != nil {
					logCtx.OnFailure()
				}
				if e.tracker != nil && pd.IsPodAttributablePrefillFailure(err) {
					e.tracker.RecordPrefillFailure(prefillPodKey, time.Now())
				}
				// The prefill leg is fire-and-forget, so nobody is waiting on
				// this error: record it on the leg (and abort the decode leg
				// that will never receive its KV) before it is only logged.
				var failure *types.PrefillFailure
				if policy.AbortDecode {
					// SGLang owns a native abort endpoint (/abort_request with the
					// shared rid); everything else relies on the gateway failing
					// the Envoy stream, which TRT-LLM turns into a promise cancel.
					failure = pd.OnPrefillLegFailed(e.httpClient, leg, requestID, model, err)
				} else {
					failure = pd.RecordPrefillFailure(leg, err)
					leg.FinishDecodeAbort()
				}
				// A terminal failure fails the client request unless the decode
				// pod is already streaming and the engine leaves it running
				// (SGLang). When the request fails, the KV never lands on the
				// decode pod, so its token_load charge goes now instead of at
				// the completion callback or the TTL.
				if e.tokenLoad != nil && pd.PrefillFailureIsTerminalFor(failure.ClassOrEmpty(), policy.ResetAfterHeaders) &&
					(policy.ResetAfterHeaders || !leg.DecodeResponded()) {
					e.tokenLoad.ReleaseDecode(trackerKey)
				}
				klog.ErrorS(err, "prefill_request_failed",
					"request_id", requestID,
					"llm_engine", llmEngine,
					"prefill_pod", prefillPodName,
					"prefill_pod_ip", prefillPodIP,
					"prefill_failure_class", failure.ClassOrEmpty(),
					"elapsed", time.Since(requestTime))
				if failure != nil && !pd.PrefillFailureIsTerminalFor(failure.Class, policy.ResetAfterHeaders) {
					// A non-terminal failure (SGLang bad_response) is a 200 the
					// gateway could not parse: the KV transfer completed, so the
					// decode pod owes the client a response exactly as after a
					// success, and fail-fast leaves the request alone. Start the
					// decode watchdog anyway, or a decode pod that wedges now is
					// only noticed at Envoy's route timeout. Not a success for
					// the metrics, though.
					leg.MarkPrefillSucceeded()
				}
				return
			}

			e.correctDecodeCharge(trackerKey, prefillResponse)
			recordPrefillCachedTokens(leg, prefillResponse)
			if e.tracker != nil {
				e.tracker.RecordPrefillSuccess(prefillPodKey)
			}

			// For SGLang the prefill pod only answers once the decode pod has
			// taken the KV transfer, so from here on the decode pod owes the
			// client a response. This starts the stream goroutine's decode
			// watchdog, through the leg and never through the pooled context.
			leg.MarkPrefillSucceeded()

			metrics.EmitMetricToPrometheus(asyncCtx, nil, metrics.GatewayPrefillRequestSuccessTotal, &metrics.SimpleMetricValue{Value: 1.0},
				map[string]string{"status": prefillRequestSuccessStatus, "status_code": "200"})

			prefillEndTime := time.Now()
			completionFields = append(completionFields,
				"routing_time_taken", prefillStartTime.Sub(requestTime),
				"prefill_time_taken", prefillEndTime.Sub(prefillStartTime),
				"outstanding_prefill_requests", e.tracker.GetPrefillRequestCountsForPod(prefillPodKey)-1)
			klog.InfoS("prefill_request_end", completionFields...)
		}()
		return nil
	}

	return e.handleSync(routingCtx, prefillPod, llmEngine, apiURL, payload, completionFields, handler.MergePrefillResponse, llmEngine+" response")
}

// handleSync executes a synchronous HTTP prefill and optionally post-processes
// the response via mergeFn. Pass nil mergeFn when no response processing is needed.
func (e *DefaultExecutor) handleSync(
	routingCtx *types.RoutingContext,
	prefillPod *v1.Pod,
	llmEngine, apiURL string,
	payload []byte,
	fields []interface{},
	mergeFn func(*types.RoutingContext, []byte, *v1.Pod) error,
	errorContext string,
) error {
	incPrefillOutstanding()
	defer decPrefillOutstanding()
	defer e.prefillDone(routingCtx.TrackerKey())

	prefillResponse, err := e.executeHTTP(apiURL, routingCtx, payload, e.effectiveRequestTimeout(routingCtx))
	if err != nil {
		emitPrefillFailureMetric(routingCtx, err)
		klog.ErrorS(err, "prefill_request_failed",
			"request_id", routingCtx.RequestID,
			"llm_engine", llmEngine,
			"prefill_pod", prefillPod.Name,
			"prefill_pod_ip", prefillPod.Status.PodIP,
			"elapsed", routingCtx.Elapsed(time.Now()))
		return fmt.Errorf("prefill request failed for request %s, pod %s: %w", routingCtx.RequestID, prefillPod.Name, err)
	}

	if mergeFn != nil {
		if err := mergeFn(routingCtx, prefillResponse, prefillPod); err != nil {
			return fmt.Errorf("failed to update routing context with %s for request %s: %w", errorContext, routingCtx.RequestID, err)
		}
	}
	e.correctDecodeCharge(routingCtx.TrackerKey(), prefillResponse)
	recordPrefillCachedTokens(routingCtx.PDLeg(), prefillResponse)

	routingCtx.PrefillEndTime = time.Now()
	fields = append(fields,
		"routing_time_taken", routingCtx.PrefillStartTime.Sub(routingCtx.RequestTime),
		"prefill_time_taken", routingCtx.PrefillEndTime.Sub(routingCtx.PrefillStartTime),
		"outstanding_prefill_requests", e.tracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))-1)
	klog.InfoS("prefill_request_end", fields...)
	return nil
}

// executeHTTP posts payload to url and returns the raw JSON response body,
// which is guaranteed to be a JSON object. Callers record failure metrics after
// deciding whether a cancellation leaves the outcome unobserved. The body is
// deliberately not decoded: merge functions read the fields they need with
// gjson so that large integers (e.g. TRT-LLM disagg_request_id) and nested key
// order are preserved exactly.
//
// Failures are returned as the typed errors of package pd (PrefillSetupError,
// PrefillTransportError, PrefillHTTPError, PrefillBodyError), so that
// pd.OnPrefillLegFailed can classify them without parsing error strings.
func (e *DefaultExecutor) executeHTTP(url string, routingCtx *types.RoutingContext, payload []byte, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(routingCtx.Context, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(payload))
	if err != nil {
		return nil, &pd.PrefillSetupError{Err: fmt.Errorf("failed to create http prefill request: %w", err)}
	}

	// ReqHeaders is populated from Envoy and includes HTTP/2 pseudo-headers
	// such as ":method". net/http rejects those names on the outbound HTTP/1
	// prefill call (invalid header field name), which fails every PD route
	// before the prefill pod is contacted. Combined routing never makes this
	// call, so only the prefill/decode path would 503.
	for key, value := range routingCtx.ReqHeaders {
		if !forwardablePrefillHeader(key) {
			continue
		}
		req.Header.Set(key, value)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("X-Request-Id", routingCtx.RequestID)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, &pd.PrefillTransportError{Err: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		// A reset or timeout while reading is still the prefill call failing to
		// complete, not an answer from the engine.
		return nil, &pd.PrefillTransportError{Err: fmt.Errorf("failed to read prefill response body: %w", err)}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &pd.PrefillHTTPError{StatusCode: resp.StatusCode, Body: string(body)}
	}

	if err := pd.ValidateJSONObject(body, "prefill response"); err != nil {
		// A 200 with an unparseable body is its own class: for engines whose KV
		// handshake is the HTTP body (SGLang) the transfer completed, while for
		// an out-of-band handshake (TRT-LLM generation-first) it is terminal and
		// resets the stream. See pd.PrefillFailureIsTerminalFor.
		return nil, &pd.PrefillBodyError{Err: err}
	}

	return body, nil
}

// emitPrefillFailureMetric records HTTP and transport failures only after the
// caller has ruled out an unobserved late cancellation. Use the typed errors to
// retain the HTTP status and the existing transport/deadline metric labels.
func emitPrefillFailureMetric(routingCtx *types.RoutingContext, err error) {
	var httpErr *pd.PrefillHTTPError
	var transportErr *pd.PrefillTransportError
	var status, code string
	switch {
	case errors.As(err, &httpErr):
		status, code = metrics.HttpFailureStatusCode(routingCtx.Context, nil, &http.Response{StatusCode: httpErr.StatusCode})
	case errors.As(err, &transportErr):
		status, code = metrics.HttpFailureStatusCode(routingCtx.Context, transportErr.Err, nil)
	default:
		return
	}
	metrics.EmitMetricToPrometheus(routingCtx, nil, metrics.GatewayPrefillRequestFailTotal, &metrics.SimpleMetricValue{Value: 1.0},
		map[string]string{"status": status, "status_code": code})
}

// forwardablePrefillHeader reports whether key can be copied onto the
// outbound prefill HTTP request. Envoy :pseudo-headers are not valid HTTP/1
// field names and must be dropped.
func forwardablePrefillHeader(key string) bool {
	return key != "" && !strings.HasPrefix(key, ":")
}
