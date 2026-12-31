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
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"go.opentelemetry.io/otel/attribute"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

func (s *Server) HandleRequestBody(ctx context.Context, routingCtx *types.RoutingContext, requestID string, req *extProcPb.ProcessingRequest, user utils.User) (*extProcPb.ProcessingResponse, string, bool, int64) {
	var term int64 // Identify the trace window

	requestPath := routingCtx.ReqPath

	body := req.Request.(*extProcPb.ProcessingRequest_RequestBody)

	ctx, span := tracer.Start(ctx, "process.handle_request_body")
	defer span.End()

	// Async video job follow-ups (GET status/content, DELETE) carry their routing
	// key -- the public job id -- in the path, not the (often empty) body. The
	// generated video only exists on the pod that created it, so this bypasses the
	// normal model-based routing below and pins directly back to that pod.
	if publicJobID, isSubResource := extractVideoIDFromPath(requestPath); isSubResource {
		return s.handleVideoJobSubResource(ctx, routingCtx, requestID, requestPath, publicJobID, body.RequestBody.GetBody())
	}

	var routingAlgorithm types.RoutingAlgorithm
	multipart := isMultipartForm(routingCtx)
	model, stream, bodyMeta, errRes := parseRequestBody(routingCtx, requestID, body.RequestBody.GetBody(), user, multipart)
	if errRes != nil {
		return errRes, model, stream, term
	}
	// The prompt text is built below, once the engine serving the request is known.

	routingCtx.Model = model
	routingCtx.Stream = stream
	routingCtx.MultiCandidate = bodyMeta.multiCandidate()
	routingCtx.CacheSalt = bodyMeta.cacheSalt
	routingCtx.InitReqBody(body.RequestBody.GetBody())
	if base, ok := s.cache.ModelBaseModel(model); ok {
		routingCtx.BaseModel = base
	}

	// early reject if model doesn't exist or no pods are ready
	var podsArr types.PodList
	podsArr, errRes = s.validateModelAvailability(requestID, model)
	if errRes != nil {
		return errRes, model, stream, term
	}

	// A canary request is routed against canary pods only. Resolve that list
	// before the engine label and the path rewrite below, which have to describe
	// the pods the request can actually reach: a canary that changes the engine
	// is a case this feature exists for. The empty-list rejection is deferred
	// until after strategy validation and before the model-RPS charge.
	candidatePods := s.canaryCandidatePods(routingCtx, podsArr)

	// Read engine label from pods and assign to routing context
	if pods := candidatePods.All(); len(pods) > 0 {
		routingCtx.Engine = pods[0].Labels[constants.ModelLabelEngine]
		if routingCtx.Engine == "" {
			routingCtx.Engine = pods[0].Annotations[constants.ModelLabelEngine]
		}
	}

	// Automatic profile selection can use prompt length before the strategy is known.
	promptBuiltEarly := setPromptTextBeforeStrategy(routingCtx, requestID, body.RequestBody.GetBody(), multipart)

	// Resolve the model config profile and apply overrides. A config that
	// discovery supplied for the model is used ahead of pod annotations.
	routingCtx.ModelConfig = modelConfigFromCache(s.cache, model)
	applyConfigProfileFromPodList(routingCtx, podsArr)

	// Derive and validate routing strategy (headers -> profile -> env); return 400 on invalid
	// A pass-through request is balanced by the model's Service unless the client asks for a
	// strategy: a profile or environment default may not support a path the gateway does not know.
	if strategy, enabled := deriveRoutingStrategyFromContext(routingCtx); enabled &&
		(!routingCtx.PassThrough || routingCtx.ReqHeaders[HeaderRoutingStrategy] != "") {
		var ok bool
		// Some legacy unit tests construct Server literals directly instead of
		// using NewServerWithOptions. Keep those callers compatible while all
		// production-constructed servers still receive a manager at construction.
		if s.routerManager == nil {
			s.routerManager = routing.DefaultRouterManager()
		}
		if routingAlgorithm, ok = s.routerManager.Validate(strategy); !ok {
			klog.ErrorS(nil, "incorrect routing strategy", "requestID", requestID, "routing-strategy", strategy)
			return util.BuildErrorResponse(envoyTypePb.StatusCode_BadRequest, fmt.Sprintf("incorrect routing strategy %s", strategy), "", "", HeaderErrorRouting, "true"), model, stream, term
		}
		routingCtx.Algorithm = routingAlgorithm
	}

	// Async jobs need a pod for follow-up requests. For sync video, the exact
	// streaming route wins over the model prefix route, so Envoy needs target-pod
	// to avoid forwarding the request to the plugin's gRPC port.
	if routingAlgorithm == routing.RouterNotSet {
		switch pathWithoutQuery(requestPath) {
		case PathVideos, PathVideosSync:
			routingAlgorithm = routing.RouterLeastRequest
			routingCtx.Algorithm = routingAlgorithm
		}
	}

	if err := validateRoutingStrategyForPath(requestPath, routingAlgorithm, routingCtx.Engine); err != nil {
		klog.ErrorS(err, "unsupported routing strategy for endpoint", "requestID", requestID, "requestPath", requestPath, "routingStrategy", routingAlgorithm)
		return util.BuildErrorResponseWithType(envoyTypePb.StatusCode_BadRequest, err.Error(), util.ErrorTypeInvalidRequest, ErrorCodeUnsupportedRoutingStrategy, "", HeaderErrorRouting, "true"), model, stream, term
	}

	// A canary request must never reach a production pod. Reject it before
	// enforceModelRPS charges the model, so a request that cannot be served does
	// not consume a model-RPS slot.
	var canaryErr *extProcPb.ProcessingResponse
	routingAlgorithm, canaryErr = s.applyCanaryPolicy(requestID, model, routingCtx, routingAlgorithm, candidatePods)
	if canaryErr != nil {
		return canaryErr, model, stream, term
	}

	setPromptTextAfterStrategy(routingCtx, requestID, body.RequestBody.GetBody(), multipart, routingAlgorithm, promptBuiltEarly)

	// The tier the caller declared is mapped onto the body that is forwarded
	// upstream. This runs before a pod is chosen because the PD router builds the
	// prefill leg out of the routing context while it routes (see
	// pd/prefill.PreparePayload): both legs of a PD request have to carry the
	// same priority, so the rewrite cannot wait for the routing decision.
	if !routingCtx.PassThrough {
		s.applyPriorityTier(routingCtx)
	}

	// Pre-allocate for the routing path (4 headers: strategy, target-pod, content-length, X-Request-Id).
	headers := make([]*configPb.HeaderValueOption, 0, 4)

	// Path rewriting for image/video generation based on engine type
	// xdit engine uses /generate and /generatevideo endpoints
	// vllm/vllm-omni uses OpenAI-compatible /v1/images/generations
	headers = s.applyEnginePathRewrite(headers, requestPath, candidatePods)

	if errRes = s.enforceModelRPS(ctx, model, routingCtx); errRes != nil {
		return errRes, model, stream, term
	}
	needsRollback := true
	defer func() {
		if needsRollback {
			s.decrModelRPS(ctx, model, routingCtx)
		}
	}()

	if routingAlgorithm == routing.RouterNotSet {
		if err := s.validateHTTPRouteStatus(ctx, model); err != nil {
			return util.BuildErrorResponse(envoyTypePb.StatusCode_ServiceUnavailable, err.Error(), ErrorCodeServiceUnavailable, "", HeaderErrorRouting, "true"), model, stream, term
		}
		// When routing or priority mapping rewrites routingCtx.ReqBody, the
		// response replaces the upstream body with it and may change its size.
		// Envoy validates the upstream request against this header, so it
		// always describes the body that is actually forwarded.
		headers = util.BuildEnvoyProxyHeaders(headers,
			HeaderModel, model,
			"content-length", strconv.Itoa(len(routingCtx.ReqBody)))
		klog.InfoS("request_start", "request_id", requestID, "request_path", requestPath, "model", model, "stream", stream)
	} else {
		externalFilter := routingCtx.ReqHeaders[HeaderExternalFilter]
		targetPodIP, err := s.selectTargetPod(ctx, routingCtx, candidatePods, externalFilter)
		if targetPodIP == "" || err != nil {
			if selectionResponse := buildTargetSelectionErrorResponse(routingCtx, requestID, model, err); selectionResponse != nil {
				return selectionResponse, model, stream, term
			}
			klog.ErrorS(err, "failed to select target pod", "requestID", requestID, "routingStrategy", routingAlgorithm, "model", model, "routingDuration", routingCtx.GetRoutingDelay())
			return buildRoutingErrorResponse(routingCtx, requestID, envoyTypePb.StatusCode_ServiceUnavailable,
				"error on selecting target pod", ErrorCodeServiceUnavailable, "", HeaderErrorRouting, "true"), model, stream, term
		}
		if errRes = s.enforceReplicaInflight(ctx, model, routingCtx); errRes != nil {
			return errRes, model, stream, term
		}
		headers = util.BuildEnvoyProxyHeaders(headers,
			HeaderRoutingStrategy, string(routingAlgorithm),
			HeaderTargetPod, targetPodIP,
			"content-length", strconv.Itoa(len(routingCtx.ReqBody)),
			"X-Request-Id", routingCtx.RequestID)

		var targetPodName, targetNamespace string
		var request_count float64
		if routingCtx.HasRouted() && routingCtx.TargetPod() != nil {
			targetPodName = routingCtx.TargetPod().Name
			targetNamespace = routingCtx.TargetPod().Namespace
			request_count = getRunningRequestsByPod(s, targetPodName, targetNamespace)
		}

		routingDelay := routingCtx.GetRoutingDelay()
		if resolved, _ := routing.ResolveExclusiveStrategy(string(routingAlgorithm)); resolved == string(routing.RouterPD) && !routingCtx.PrefillStartTime.IsZero() {
			routingDelay = routingCtx.PrefillStartTime.Sub(routingCtx.RequestTime)
		}
		if routingCtx.Span != nil {
			routingCtx.Span.SetAttributes(
				attribute.String("request_id", requestID),
				attribute.String("request_path", requestPath),
				attribute.String("model", model),
				attribute.Bool("stream", stream),
				attribute.String("resolved_strategy", routingCtx.ResolvedStrategy),
				attribute.String("target_pod", targetPodName),
				attribute.String("target_pod_ip", targetPodIP),
				attribute.Float64("outstanding_requests_at_start", request_count),
				attribute.Int64("routing_time_taken_ms", routingDelay.Milliseconds()),
			)
		}
		klog.InfoS("request_start", "request_id", requestID, "request_path", requestPath, "model", model, "stream", stream, "routing_strategy", routingAlgorithm,
			"resolved_strategy", routingCtx.ResolvedStrategy,
			"target_pod", targetPodName, "target_pod_ip", targetPodIP, "outstanding_requests", request_count, "routing_time_taken", routingDelay)
	}

	needsRollback = false
	term = s.cache.AddRequestCount(routingCtx, requestID, model)

	// No ModeOverride is sent: the response body mode this create needs (Buffered,
	// so the backend job id can be replaced before anything reaches the client)
	// comes from the Videos route's EnvoyExtensionPolicy. AIBrix intentionally
	// leaves ext_proc's allow_mode_override disabled, so a per-request override
	// here would be ignored rather than enable buffering.
	return buildRequestBodyResponse(headers, routingCtx), model, stream, term
}

// isMultipartForm reports whether the request is a multipart form on a path that takes one:
// audio endpoints and vLLM-Omni video generation.
func isMultipartForm(routingCtx *types.RoutingContext) bool {
	return isMultipartFormPath(routingCtx.ReqPath) && util.IsMultipartRequest(routingCtx.ReqHeaders[contentTypeKey])
}

// parseRequestBody validates the request body and returns the model it is for. A request that
// names its model only in the model header is validated as if the body had named it. One on a
// path the gateway does not know is marked to pass through unparsed instead.
func parseRequestBody(routingCtx *types.RoutingContext, requestID string, body []byte, user utils.User, multipart bool) (string, bool, requestBodyMeta, *extProcPb.ProcessingResponse) {
	requestPath, headerModel := routingCtx.ReqPath, routingCtx.ReqModelHeader

	if multipart {
		model, stream, errRes := parseMultipartFormDataWithModel(requestID, requestPath, routingCtx.ReqHeaders[contentTypeKey], body, headerModel)
		if errRes == nil && headerModel != "" && model != "" && model != headerModel {
			errRes = util.BuildErrorResponse(envoyTypePb.StatusCode_BadRequest, "model header does not match request model", "", "model", HeaderErrorRequestBodyProcessing, "true")
		}
		// cache_salt is a field of JSON bodies only
		return model, stream, requestBodyMeta{cacheSalt: noCacheSalt}, errRes
	}

	// Use single-pass validation with headerModel as fallback for known paths,
	// or mark eligible unknown paths as pass-through without parsing the body.
	if headerModel != "" && isUnknownPath(requestPath) {
		if canPassThrough(requestPath, headerModel) {
			routingCtx.PassThrough = true
			return headerModel, false, requestBodyMeta{unknownPath: true}, nil
		}
		return "", false, requestBodyMeta{unknownPath: true}, util.BuildErrorResponse(envoyTypePb.StatusCode_NotImplemented, "unknown request path", "", "", HeaderErrorRequestBodyProcessing, "true")
	}

	return validateRequestBodyWithHeaderModel(requestID, requestPath, body, user, headerModel)
}

func buildRequestBodyResponse(headers []*configPb.HeaderValueOption, routingCtx *types.RoutingContext) *extProcPb.ProcessingResponse {
	commonResp := &extProcPb.CommonResponse{
		HeaderMutation: &extProcPb.HeaderMutation{
			SetHeaders: headers,
		},
	}
	// Only echo the request body back to Envoy when a gateway stage modified
	// routingCtx.ReqBody (via SetReqBody). Leaving BodyMutation nil lets Envoy
	// forward its buffered body unchanged without an extra gRPC copy.
	if routingCtx.ReqBodyMutated() {
		commonResp.BodyMutation = &extProcPb.BodyMutation{
			Mutation: &extProcPb.BodyMutation_Body{
				Body: routingCtx.ReqBody,
			},
		}
	}
	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_RequestBody{
			RequestBody: &extProcPb.BodyResponse{
				Response: commonResp,
			},
		},
	}
}

// applyEnginePathRewrite rewrites the upstream path when the engine that will
// serve the request uses a different endpoint, for example xdit's /generate.
// The pod list is the one the request can actually route over, so a canary
// request follows the canary engine.
func (s *Server) applyEnginePathRewrite(headers []*configPb.HeaderValueOption, requestPath string, pods types.PodList) []*configPb.HeaderValueOption {
	if rewritePath := getEngineBasedPathRewrite(requestPath, pods.All()); rewritePath != "" {
		return util.BuildEnvoyProxyHeaders(headers, ":path", rewritePath)
	}
	return headers
}

func buildTargetSelectionErrorResponse(routingCtx *types.RoutingContext, requestID, model string, err error) *extProcPb.ProcessingResponse {
	var invalidReqErr *engine.InvalidRequestError
	if errors.As(err, &invalidReqErr) {
		return buildRoutingErrorResponse(routingCtx, requestID, envoyTypePb.StatusCode_BadRequest,
			invalidReqErr.Error(), "", "", HeaderErrorRouting, "true")
	}
	if prefillResponse, ok := buildPrefillErrorResponse(routingCtx, requestID, err); ok {
		return prefillResponse
	}
	if errors.Is(err, types.ErrTargetReplicaInflightExceeded) {
		limit := replicaInflightLimit(routingCtx)
		klog.InfoS("replica_inflight_exceeded", "requestID", requestID, "model", model, "limit", limit, "reason", "replica_at_capacity")
		return withRoutingResponseHeaders(replicaInflightExceededResponse(model, limit), routingCtx, requestID)
	}
	if errors.Is(err, errReplicaInflightExceeded) {
		limit := replicaInflightLimit(routingCtx)
		klog.InfoS("replica_inflight_exceeded", "requestID", requestID, "model", model, "limit", limit, "reason", "all_replicas_saturated")
		return withRoutingResponseHeaders(replicaInflightExceededResponse(model, limit), routingCtx, requestID)
	}
	if externalResponse, ok := buildExternalRouterErrorResponse(routingCtx, requestID, err); ok {
		klog.ErrorS(err, "external routing decision failed", "requestID", requestID, "model", model)
		return externalResponse
	}
	return nil
}

// buildPrefillErrorResponse forwards an error the synchronous prefill leg
// returned for the request: a 4xx the engine raised while judging it (bad
// sampling parameter, unsupported media) or a 5xx from the engine itself. The
// prefill pod was selected and reachable, so this is the engine's answer, not a
// routing failure: the body is normalized like a non-PD upstream error and sent
// with the engine's status.
//
// A 5xx carries x-error-pd-prefill because the status alone does not say which
// leg failed; a 4xx does not, being the engine's verdict on the request and
// matching what a non-PD pod returns. A transport failure (unreachable pod,
// reset, unreadable response, timeout) keeps the 503 and carries the same marker
// and underlying error. Statuses Envoy cannot emit keep the caller's 503.
func buildPrefillErrorResponse(routingCtx *types.RoutingContext, requestID string, err error) (*extProcPb.ProcessingResponse, bool) {
	var transportErr *pd.PrefillTransportError
	if errors.As(err, &transportErr) {
		klog.InfoS("prefill_transport_error", "requestID", requestID)
		return buildRoutingErrorResponse(routingCtx, requestID, envoyTypePb.StatusCode_ServiceUnavailable,
			truncatePrefillMessage(fmt.Sprintf("prefill request failed (transport): %v", transportErr.Err)), "", "",
			HeaderErrorPDPrefill, "true"), true
	}

	var prefillErr *pd.PrefillHTTPError
	if !errors.As(err, &prefillErr) || prefillErr == nil || prefillErr.StatusCode < 400 {
		return nil, false
	}
	// Envoy validates ImmediateResponse status as defined_only, so a code the enum
	// has no name for cannot be sent and keeps the generic 503 instead. This also
	// rejects anything above 599.
	if _, ok := envoyTypePb.StatusCode_name[int32(prefillErr.StatusCode)]; !ok {
		return nil, false
	}
	statusCode := envoyTypePb.StatusCode(prefillErr.StatusCode)
	var marker []string
	if prefillErr.StatusCode >= 500 {
		marker = []string{HeaderErrorPDPrefill, "true"}
	}
	klog.InfoS("prefill_engine_error", "requestID", requestID, "status_code", prefillErr.StatusCode)

	// The response status is the engine's status from PrefillHTTPError, so no header
	// status is passed: the body is rendered from the engine payload alone, and an
	// explicit "code" in it stays the engine's own, as on the non-PD path.
	body, _, ok := normalizeUpstreamErrorBody([]byte(prefillErr.Body), 0)
	if !ok {
		// A non-JSON body (plain text, a proxy page) is the engine's answer too:
		// pass it through as the message, bounded like the transport message.
		message := truncatePrefillMessage(prefillErr.Body)
		if message == "" {
			message = fmt.Sprintf("prefill request failed with status %d", prefillErr.StatusCode)
		}
		return buildRoutingErrorResponse(routingCtx, requestID, statusCode, message, "", "", marker...), true
	}
	return buildRoutingErrorResponseWithBody(routingCtx, requestID, statusCode, body, marker...), true
}

func buildExternalRouterErrorResponse(routingCtx *types.RoutingContext, requestID string, err error) (*extProcPb.ProcessingResponse, bool) {
	if errors.Is(err, routing.ErrExternalPolicyDenied) {
		return buildRoutingErrorResponse(routingCtx, requestID, envoyTypePb.StatusCode_Forbidden,
			"request denied by external routing policy", ErrorCodeExternalPolicyDenied, "", HeaderErrorRouting, "true"), true
	}
	if errors.Is(err, routing.ErrExternalRouterUnavailable) {
		return buildRoutingErrorResponse(routingCtx, requestID, envoyTypePb.StatusCode_ServiceUnavailable,
			"external routing service unavailable", ErrorCodeExternalRouterUnavailable, "", HeaderErrorRouting, "true"), true
	}
	return nil, false
}

func buildRoutingErrorResponse(
	routingCtx *types.RoutingContext,
	requestID string,
	statusCode envoyTypePb.StatusCode,
	errBody, errorCode, param string,
	headers ...string,
) *extProcPb.ProcessingResponse {
	return withRoutingResponseHeaders(
		util.BuildErrorResponse(statusCode, errBody, errorCode, param, headers...), routingCtx, requestID)
}

// buildRoutingErrorResponseWithBody is buildRoutingErrorResponse for a body that is
// already an OpenAI-shaped error payload and must reach the client verbatim.
func buildRoutingErrorResponseWithBody(
	routingCtx *types.RoutingContext,
	requestID string,
	statusCode envoyTypePb.StatusCode,
	body string,
	headers ...string,
) *extProcPb.ProcessingResponse {
	return withRoutingResponseHeaders(
		util.BuildErrorResponseWithBody(statusCode, body, util.BuildEnvoyProxyHeaders(nil, headers...)), routingCtx, requestID)
}

// withRoutingResponseHeaders adds the request id and the target-pod headers the
// routing context recorded to an immediate error response. It copies RespHeaders
// unfiltered, unlike HandleResponseHeaders under authoritativeRoutingPolicy. So under a
// requestsInflight cap, a router must add its headers only after the target is admitted:
// by AdmitTarget in Route, or by the gateway before PostRouteUpdate. A header added
// earlier would reach the 429 for a pod that was refused.
func withRoutingResponseHeaders(response *extProcPb.ProcessingResponse, routingCtx *types.RoutingContext, requestID string) *extProcPb.ProcessingResponse {
	setHeaders := response.GetImmediateResponse().GetHeaders().GetSetHeaders()
	setHeaders = util.BuildEnvoyProxyHeaders(setHeaders, HeaderRequestID, requestID)
	if routingCtx != nil {
		for key, value := range routingCtx.RespHeaders {
			setHeaders = util.BuildEnvoyProxyHeaders(setHeaders, key, value)
		}
	}
	response.GetImmediateResponse().GetHeaders().SetHeaders = setHeaders
	return response
}

// getEngineBasedPathRewrite returns the rewritten path for image/video generation endpoints
// based on the engine type specified in the pod labels/annotations.
// Returns empty string if no rewrite is needed (e.g., for vllm/vllm-omni which uses OpenAI-compatible paths).
func getEngineBasedPathRewrite(requestPath string, pods []*v1.Pod) string {
	if len(pods) == 0 {
		return ""
	}

	// Get engine type from the first pod (all pods for a model should have the same engine)
	pod := pods[0]
	engine := pod.Labels[constants.ModelLabelEngine]
	if engine == "" {
		engine = pod.Annotations[constants.ModelLabelEngine]
	}

	// Only xdit engine needs path rewriting to its native endpoints
	if engine == EngineXdit {
		switch pathWithoutQuery(requestPath) {
		case PathImagesGenerations:
			return PathXditGenerate
		case PathVideoGenerations:
			return PathXditGenerateVideo
		}
	}

	// vllm, vllm-omni, sglang, and other engines use OpenAI-compatible paths
	return ""
}

// validateModelAvailability checks that the model exists in cache and has routable pods.
// Returns the pod list and nil on success, or nil and an error response on failure.
func (s *Server) validateModelAvailability(requestID, model string) (types.PodList, *extProcPb.ProcessingResponse) {
	if !s.cache.HasModel(model) {
		if provider, ok := s.cache.(cache.ModelClaimBindingProvider); ok {
			if pod, binding, found := provider.ModelClaimBinding(model); found {
				state := binding.State
				klog.InfoS("ModelClaim is known but not routable", "requestID", requestID, "model", model, "state", state)
				wakeRequested := state == constants.ModelClaimRoutingStateSleeping && s.wakeRequester != nil
				if wakeRequested {
					s.wakeRequester.RequestWake(pod, binding)
				}
				// The controller gets past every state a pod carries by itself.
				// An engine that failed for good is moved to another pod once
				// one can take it, so its client is asked to retry as well.
				return nil, modelClaimRetryResponse(model, state, binding.Reason, true, wakeRequested)
			}
		}
		// A claim that no pod advertises yet has not been placed. Its model is
		// on the way, so it is not a model that does not exist.
		if provider, ok := s.cache.(cache.ModelClaimStatusProvider); ok {
			if phase, reason, found := provider.ModelClaimStatus(model); found {
				klog.InfoS("ModelClaim is known but not placed", "requestID", requestID, "model", model,
					"phase", phase, "reason", reason)
				return nil, modelClaimRetryResponse(model, unplacedModelClaimState(phase), reason,
					modelClaimRetried(reason), false)
			}
		}
		klog.ErrorS(nil, "model doesn't exist in cache, probably wrong model name", "requestID", requestID, "model", model)
		return nil, util.GenerateErrorResponse(envoyTypePb.StatusCode_BadRequest,
			[]*configPb.HeaderValueOption{{Header: &configPb.HeaderValue{
				Key: HeaderErrorNoModelBackends, RawValue: []byte(model)}}},
			fmt.Sprintf("model %s does not exist", model), ErrorCodeModelNotFound, "model")
	}

	podsArr, err := s.cache.ListPodsByModel(model)
	if err != nil || podsArr == nil || countRoutablePodsFromList(podsArr) == 0 {
		klog.ErrorS(err, "no ready pod available", "requestID", requestID, "model", model)
		return nil, util.GenerateErrorResponse(envoyTypePb.StatusCode_ServiceUnavailable,
			[]*configPb.HeaderValueOption{{Header: &configPb.HeaderValue{
				Key: HeaderErrorNoModelBackends, RawValue: []byte("true")}}},
			fmt.Sprintf("error on getting pods for model %s", model), ErrorCodeServiceUnavailable, "")
	}

	return podsArr, nil
}

// modelClaimRetryResponse answers for a model whose ModelClaim cannot serve
// it now. The reason, when there is one, is the controller's own word for why,
// such as NoMatchingPods. A client is asked to retry only when retry is set.
func modelClaimRetryResponse(model, state, reason string, retry, wakeRequested bool) *extProcPb.ProcessingResponse {
	headers := []*configPb.HeaderValueOption{
		{Header: &configPb.HeaderValue{Key: HeaderErrorNoModelBackends, RawValue: []byte(model)}},
	}
	message := fmt.Sprintf("model %s is %s", model, state)
	if reason != "" {
		message += fmt.Sprintf(" (%s)", reason)
	}
	if retry {
		headers = append(headers, &configPb.HeaderValueOption{
			Header: &configPb.HeaderValue{
				Key: "Retry-After", RawValue: []byte(strconv.Itoa(modelClaimRetryAfter(state, reason, wakeRequested))),
			},
		})
		message += "; retry shortly"
	}
	return util.GenerateErrorResponse(envoyTypePb.StatusCode_ServiceUnavailable, headers,
		message,
		ErrorCodeServiceUnavailable, "model")
}

// modelClaimReasonsNotRetried are the reasons the controller does not get past
// by itself: the claim or its pool has to be changed first. Waiting does not
// help, so a client is not asked to retry. The controller tries any other
// refusal again, including a failed activation, and it moves a claim whose
// engine failed for good to another pod once one can take it.
var modelClaimReasonsNotRetried = map[string]struct{}{
	constants.ModelClaimReasonTooLargeForAnyCard: {},
	"InvalidEngineConfig":                        {},
	"InvalidPerGPU":                              {},
}

const (
	modelClaimRetryAfterSeconds = 10
	// A sleeping model gets an earlier chance to be retried than one that starts
	// from scratch. Whether it is ready is still up to the controller and the
	// gateway cache.
	modelClaimWakeRetryAfterSeconds = 3
)

// modelClaimRetryAfterByReason is how long a client is asked to wait, by the
// reason the controller gives, when that is longer than a wake or a start
// takes. A wake that waits for room, and a claim that room is made for, wait
// for other engines to go to sleep first. A move starts the engine again on
// another pod.
var modelClaimRetryAfterByReason = map[string]int{
	constants.ModelClaimRouteReasonWaitingForRoom: 20,
	constants.ModelClaimReasonMakingRoom:          20,
	constants.ModelClaimRouteReasonMoving:         30,
}

// modelClaimRetryAfter is the Retry-After, in seconds, for a claim's state and
// reason. A known reason takes precedence over the shorter wait for a
// sleeping claim with no reason whose wake was requested (possibly already
// deduplicated). Without a wake requester or a binding, use the default delay.
func modelClaimRetryAfter(state, reason string, wakeRequested bool) int {
	if seconds, found := modelClaimRetryAfterByReason[reason]; found {
		return seconds
	}
	if wakeRequested && state == constants.ModelClaimRoutingStateSleeping && reason == "" {
		return modelClaimWakeRetryAfterSeconds
	}
	return modelClaimRetryAfterSeconds
}

func modelClaimRetried(reason string) bool {
	_, notRetried := modelClaimReasonsNotRetried[reason]
	return !notRetried
}

// unplacedModelClaimState words the phase of a claim that is not placed the
// way routing states are worded. A claim the controller has not looked at yet
// is pending.
func unplacedModelClaimState(phase string) string {
	if phase == "" {
		return "pending"
	}
	return strings.ToLower(phase)
}

// getRunningRequestsByPod fetches the local metric slot for a pod's running-request
// count, with a safe zero fallback. This is the periodically synced cache
// (RealtimeNumRequestsRunning), not a live cross-gateway read -- fine for per-request
// logging (request_start/request_end sit on the ext_proc Send path, where an extra
// Redis round trip is not worth paying), but not for a routing or admission decision.
// Use cache.GetPodRunningRequests (or, for admission, AdmitPodRunningRequest -- see
// gateway_inflight.go's enforceReplicaInflight) for those.
func getRunningRequestsByPod(s *Server, podName, namespace string) float64 {
	mv, err := s.cache.GetMetricValueByPod(podName, namespace, metrics.RealtimeNumRequestsRunning)
	if err != nil || mv == nil {
		return 0
	}
	return mv.GetSimpleValue()
}

// isMultipartFormPath returns true if requestPath is an endpoint whose request
// body is multipart/form-data rather than JSON -- audio transcription and translation,
// image edits, and vLLM-Omni's Videos API create endpoints (PathVideos, PathVideosSync).
func isMultipartFormPath(requestPath string) bool {
	switch pathWithoutQuery(requestPath) {
	case PathAudioTranscriptions, PathAudioTranslations, PathImagesEdits, PathVideos, PathVideosSync:
		return true
	default:
		return false
	}
}

// parseMultipartFormData parses a multipart/form-data request body and extracts the model field
// and stream flag (see util.ParseMultipartFormData). The Videos API create endpoints (PathVideos,
// PathVideosSync) ignore the "stream" field: video creation is an async job, and a stray
// stream=true field must not route the response down the SSE branch.
func parseMultipartFormData(requestID, requestPath, contentType string, requestBody []byte) (model string, stream bool, errRes *extProcPb.ProcessingResponse) {
	return parseMultipartFormDataWithModel(requestID, requestPath, contentType, requestBody, "")
}

// parseMultipartFormDataWithModel is parseMultipartFormData for a request that may name its
// model only in the model header: a form without a model field uses headerModel.
func parseMultipartFormDataWithModel(requestID, requestPath, contentType string, requestBody []byte, headerModel string) (model string, stream bool, errRes *extProcPb.ProcessingResponse) {
	path := pathWithoutQuery(requestPath)
	ignoreStream := path == PathVideos || path == PathVideosSync
	return util.ParseMultipartFormData(requestID, contentType, requestBody, ignoreStream, headerModel, HeaderErrorMultipartParsing)
}

// applyPriorityTier maps the priority tier the request declares to an upstream
// priority (see util.ApplyPriorityTier), when the deployment opted in. A
// /v1/decisions request is never rewritten, because neither engine accepts a
// priority there.
func (s *Server) applyPriorityTier(routingCtx *types.RoutingContext) {
	if !s.priorityTier {
		return
	}

	// The /v1/decisions request models of vLLM and SGLang declare no priority
	// and forbid unknown fields, so a tier written there fails the request with
	// 400. /v1/systemone is different: vLLM declares a priority and schedules by
	// it, and SGLang ignores unknown fields.
	if pathWithoutQuery(routingCtx.ReqPath) == PathDecisions {
		return
	}

	util.ApplyPriorityTier(routingCtx, routingCtx.ReqHeaders[HeaderPriorityTier])
}

// setPromptTextBeforeStrategy builds the prompt before routing-strategy selection
// when automatic profile selection needs the prompt length. It reports whether
// the prompt was built so the later call can skip a second extraction.
func setPromptTextBeforeStrategy(routingCtx *types.RoutingContext, requestID string, body []byte, multipart bool) bool {
	if !strings.EqualFold(strings.TrimSpace(routingCtx.ReqConfigProfile), "auto") {
		return false
	}
	setPromptText(routingCtx, requestID, body, multipart, routing.RouterNotSet)
	return true
}

// setPromptTextAfterStrategy builds the prompt once the routing strategy is known,
// unless automatic profile selection already built it or a pass-through custom-path
// request has no prompt consumer (Service-balanced or prompt-free strategy without V(4) logging).
func setPromptTextAfterStrategy(routingCtx *types.RoutingContext, requestID string, body []byte, multipart bool, strategy types.RoutingAlgorithm, builtBeforeStrategy bool) {
	if builtBeforeStrategy {
		return
	}
	if routingCtx.PassThrough && !klog.V(4).Enabled() && (strategy == routing.RouterNotSet || routesWithoutPrompt(strategy)) {
		return
	}
	setPromptText(routingCtx, requestID, body, multipart, strategy)
}

// promptFreeStrategies are the built-in strategies that pick a pod from pod state or request
// headers and never read the request's prompt. The prompt is built lazily for a request routed
// only by these. session-affinity qualifies because it resolves the pod from the
// x-session-id and x-aibrix-session-key headers.
//
// This is an allowlist on purpose. A strategy missing from it keeps the prompt eager, which is
// always correct, so a new strategy cannot lose its prompt by omission. Do not match on a name
// fragment: slo-least-load and slo-least-load-pulling contain "least" but tokenize the prompt
// to look up a GPU profile (RoutingContext.Features).
var promptFreeStrategies = map[string]struct{}{
	string(routing.RouterRandom):           {},
	string(routing.RouterLeastRequest):     {},
	string(routing.RouterLeastRequestTopK): {},
	string(routing.RouterLeastKvCache):     {},
	string(routing.RouterLeastGpuCache):    {},
	string(routing.RouterLeastLatency):     {},
	string(routing.RouterLeastBusyTime):    {},
	string(routing.RouterUtil):             {},
	string(routing.RouterLoadBalance):      {},
	string(routing.RouterSessionAffinity):  {},
}

// routesWithoutPrompt reports whether every strategy in a routing string is in
// promptFreeStrategies. The string may be a weighted list such as
// "least-latency:2,least-request". It is parsed the way the router manager parses it, so an
// exclusive strategy (pd, slo*) mixed into the list collapses to that strategy and an entry
// with weight 0 is ignored. The gateway's own load-balance blend never reads the prompt.
// An empty or invalid string is not prompt-free.
func routesWithoutPrompt(strategy types.RoutingAlgorithm) bool {
	cfg, err := routing.ParseMultiRouterConfig(string(strategy))
	if err != nil {
		return false
	}
	for _, item := range cfg.Items {
		if _, ok := promptFreeStrategies[item.Name]; !ok {
			return false
		}
	}
	return true
}

// setPromptText sets the request's prompt text: the plain text for prompt-size estimates and
// logs, and the key for prefix matching. The prompt is read from the body by shape, the same way
// for every path. It depends on the engine only where the engine renders a different prompt from
// the same body (SGLang applies tool_choice to the tools it renders), so it is set once
// routingCtx.Engine is known. Audio and video uploads carry no prompt text.
func setPromptText(routingCtx *types.RoutingContext, requestID string, body []byte, multipart bool, strategy types.RoutingAlgorithm) {
	if multipart {
		routingCtx.Message, routingCtx.PrefixMatchText = "", ""
		routingCtx.SetPrefixMedia(nil)
		return
	}
	// A strategy that routes without reading the prompt does not need it built.
	// Keep small requests eager to avoid the cost of a closure and synchronization.
	// Media parts are only weighed by prefix-cache, which reads the prompt, so the
	// deferred path does not record them.
	if len(body) >= 64<<10 && pathWithoutQuery(routingCtx.ReqPath) == PathChatCompletions && !klog.V(4).Enabled() &&
		routesWithoutPrompt(strategy) {
		engine := routingCtx.Engine
		routingCtx.DeferPromptText(func() (string, string) {
			prompt := util.BuildPromptTextForEngine(requestID, body, engine)
			return prompt.Plain, prompt.Key
		})
		return
	}
	prompt := util.BuildPromptTextForEngine(requestID, body, routingCtx.Engine)
	routingCtx.Message, routingCtx.PrefixMatchText = prompt.Plain, prompt.Key
	routingCtx.SetPrefixMedia(prompt.Media)
	logRequestPrompt(requestID, prompt.Plain)
}

// logRequestPrompt logs the size of a request's prompt text, and the text itself, capped,
// only at V(6): it is customer content.
func logRequestPrompt(requestID, plain string) {
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("request prompt text", "requestID", requestID, "messageBytes", len(plain))
	}
	if v := klog.V(6); v.Enabled() {
		text, truncated := truncateForLog([]byte(plain))
		v.InfoS("request prompt text", "requestID", requestID, "message", text, "messageTruncated", truncated)
	}
}
