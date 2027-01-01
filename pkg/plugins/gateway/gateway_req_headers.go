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
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/klog/v2"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"

	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// the key in request headers
const (
	userKey          = "user"
	pathKey          = ":path"
	methodKey        = ":method"
	authorizationKey = "authorization"
	contentTypeKey   = "content-type"
)

// videoCreateRematchHeaders prepares the headers-phase route rematch for an
// asynchronous create whose real routing strategy and target pod can only be
// selected after its multipart body has been decoded.
func videoCreateRematchHeaders(reqHeaders map[string]string, requestPath string, endOfStream bool) []*configPb.HeaderValueOption {
	if endOfStream ||
		!strings.EqualFold(reqHeaders[methodKey], http.MethodPost) ||
		pathWithoutQuery(requestPath) != PathVideos ||
		strings.TrimSpace(reqHeaders[HeaderRoutingStrategy]) != "" {
		return nil
	}
	return util.BuildEnvoyProxyHeaders(nil, HeaderRoutingStrategy, string(routing.RouterLeastRequest))
}

// HandleRequestHeaders keeps the third result for existing callers. It is always zero.
func (s *Server) HandleRequestHeaders(ctx context.Context, requestID string, rootSpan trace.Span, req *extProcPb.ProcessingRequest) (*extProcPb.ProcessingResponse, utils.User, int64, *types.RoutingContext, int64) {
	var start requestStartLog
	defer start.emit()
	resp, user, routingCtx, term := s.handleRequestHeaders(ctx, requestID, rootSpan, req, time.Time{}, &start)
	return resp, user, 0, routingCtx, term
}

func (s *Server) handleRequestHeaders(ctx context.Context, requestID string, rootSpan trace.Span, req *extProcPb.ProcessingRequest, routingStart time.Time, requestStart *requestStartLog) (*extProcPb.ProcessingResponse, utils.User, *types.RoutingContext, int64) {
	var username, requestPath string
	var term int64
	var routingCtx *types.RoutingContext
	var reqConfigProfile string
	var canaryValue string
	var canaryPresent bool
	var canaryDuplicate bool

	_, span := tracer.Start(ctx, "process.handle_request_headers")
	defer span.End()

	h := req.Request.(*extProcPb.ProcessingRequest_RequestHeaders)
	reqHeaders := map[string]string{}
	for _, n := range h.RequestHeaders.Headers.Headers {
		key := strings.ToLower(n.Key)
		switch key {
		case userKey:
			username = string(n.RawValue)
		case pathKey:
			requestPath = string(n.RawValue)
		case methodKey:
			reqHeaders[n.Key] = string(n.RawValue)
		case authorizationKey:
			reqHeaders[n.Key] = string(n.RawValue)
		case HeaderExternalFilter:
			reqHeaders[HeaderExternalFilter] = string(n.RawValue)
		case contentTypeKey:
			reqHeaders[contentTypeKey] = string(n.RawValue)
		case HeaderRoutingStrategy:
			reqHeaders[HeaderRoutingStrategy] = string(n.RawValue)
		case HeaderPriorityTier:
			reqHeaders[HeaderPriorityTier] = strings.TrimSpace(string(n.RawValue))
		case HeaderCanary:
			// Gateway control header, not part of ReqHeaders: it must not be
			// forwarded to engines or copied onto PD legs. With canary routing
			// off the header is ignored and costs nothing.
			if canaryPresent {
				// Duplicate values are ambiguous. Reject them instead of letting
				// header order decide whether the request is canary.
				canaryDuplicate = true
			}
			canaryValue = string(n.RawValue)
			canaryPresent = true
		case HeaderConfigProfile:
			reqConfigProfile = strings.TrimSpace(string(n.RawValue))
		case constants.HeaderSessionID:
			reqHeaders[constants.HeaderSessionID] = string(n.RawValue)
		case constants.HeaderSessionKey:
			reqHeaders[constants.HeaderSessionKey] = string(n.RawValue)
		case HeaderTraceParent: // Preserve the trace context for requests initiated by the gateway plugin. like PD
			reqHeaders[HeaderTraceParent] = string(n.RawValue)
			if !rootSpan.SpanContext().HasTraceID() { // prefers rootSpan traceID over traceparent
				requestID = util.GetTraceID(string(n.RawValue), requestID)
			}
		default:
			// Preserve mock fault controls for gateway-initiated prefill and encode
			// requests, which forward only the headers retained in ReqHeaders.
			if strings.HasPrefix(key, HeaderMockPrefix) {
				reqHeaders[key] = string(n.RawValue)
			}
		}
	}

	if authErr := s.authorizeGatewayRequest(requestID, reqHeaders); authErr != nil {
		return authErr, utils.User{}, nil, term
	}

	// Only "true" opts a request into canary routing; every other value is a
	// client error rather than production traffic, so a typo cannot silently
	// send canary traffic to production pods. A missing header means production.
	canaryRequest, canaryErr := s.resolveCanaryRequest(requestID, canaryValue, canaryPresent, canaryDuplicate)
	if canaryErr != nil {
		return canaryErr, utils.User{}, nil, term
	}

	user, userErrRes := s.resolveUserForRequest(ctx, requestID, username)
	if userErrRes != nil {
		return userErrRes, utils.User{}, routingCtx, term
	}

	routingCtx = types.NewRoutingContext(ctx, "", "", "", requestID, user.Name)
	// Bodyless requests can route before the headers handler returns.
	routingCtx.RoutingStartTime = routingStart
	routingCtx.ReqPath = requestPath
	routingCtx.ReqHeaders = reqHeaders
	routingCtx.ReqConfigProfile = reqConfigProfile
	routingCtx.Canary = canaryRequest

	// Do not create a second, subtly different Videos API under a trailing-slash
	// alias. In particular POST /v1/videos/ must not reach response rewriting
	// after having missed multipart parsing and create pinning.
	if isUnsupportedVideoTrailingSlash(requestPath) {
		return util.BuildErrorResponse(
			envoyTypePb.StatusCode_NotFound,
			"video paths do not support a trailing slash",
			"", "", HeaderErrorRequestBodyProcessing, "true"), user, routingCtx, term
	}

	// Async video job follow-ups (GET status/content, DELETE) carry their routing
	// key -- the public job id -- in the path, not the (often empty/absent) body.
	// Envoy's ext_proc filter only invokes RequestBody processing when the request
	// actually has a body, so a bodyless request must be pinned here, at
	// RequestHeaders, or it never gets pinned at all (see
	// handleVideoJobSubResourceHeaders for the full explanation). When a body IS
	// coming (EndOfStream false), HandleRequestBody's existing handling covers it.
	if h.RequestHeaders.EndOfStream {
		if publicJobID, isSubResource := extractVideoIDFromPath(requestPath); isSubResource {
			resp, videoTerm := s.handleVideoJobSubResourceHeaders(ctx, routingCtx, requestID, requestPath, publicJobID)
			return resp, user, routingCtx, videoTerm
		}
		// GET /v1/videos is the caller's own job catalog, which only the gateway's
		// registry knows -- there is no backend to route it to.
		if isVideoListRequest(requestPath, reqHeaders[methodKey]) {
			options, err := parseVideoListOptions(requestPath)
			if err != nil {
				return util.BuildErrorResponse(envoyTypePb.StatusCode_BadRequest,
					err.Error(), "", "", HeaderErrorRequestBodyProcessing, "true"), user, routingCtx, term
			}
			return s.handleVideoListHeaders(ctx, requestID, asyncJobOwnerFromRoutingContext(routingCtx), options), user, routingCtx, term
		}
	}

	// A voice GET or DELETE has no body, so Envoy never sends a RequestBody message for it and the
	// request must be routed here. A voice upload has a body and is routed in HandleRequestBody.
	if h.RequestHeaders.EndOfStream && isAudioVoicesPath(requestPath) {
		resp, voicesTerm := s.handleAudioVoicesHeaders(ctx, routingCtx, requestID, user, requestStart)
		return resp, user, routingCtx, voicesTerm
	}

	headers := videoCreateRematchHeaders(reqHeaders, requestPath, h.RequestHeaders.EndOfStream)
	// The initial /v1/videos route is selected before ext_proc sees the request.
	// When the client supplies no routing strategy, stamp a temporary valid value
	// while the headers-phase ClearRouteCache below can still rematch the request
	// onto the Videos ORIGINAL_DST route. Do not put this synthetic value in
	// routingCtx.ReqHeaders: HandleRequestBody must still resolve the real strategy
	// from the model profile or environment before it selects the concrete pod and
	// overwrites this header together with target-pod.
	headers = append(headers, &configPb.HeaderValueOption{
		Header: &configPb.HeaderValue{
			Key:      HeaderWentIntoReqHeaders,
			RawValue: []byte("true"),
		},
	})

	outCarrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, outCarrier)
	for k, val := range outCarrier {
		headers = append(headers, &configPb.HeaderValueOption{
			Header: &configPb.HeaderValue{
				Key:   k,
				Value: val, // OTel generates a string, which is assigned directly to Envoy's Value field
			},
			AppendAction: configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		})
	}

	// Note: Path rewriting for /v1/images/generations and /v1/video/generations
	// is handled in HandleRequestBody based on the engine type (model.aibrix.ai/engine label).
	// - xdit engine: rewrites to /generate or /generatevideo
	// - vllm/vllm-omni engine: keeps the original OpenAI-compatible path

	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extProcPb.HeadersResponse{
				Response: &extProcPb.CommonResponse{
					HeaderMutation:  s.headerMutation(headers),
					ClearRouteCache: true,
				},
			},
		},
	}, user, routingCtx, term
}

// handleAudioVoicesHeaders routes a bodyless voice request (GET list, DELETE) at RequestHeaders.
// It runs the routing HandleRequestBody does for any model request, on an empty body, and returns
// the resulting header mutations as the RequestHeaders response, with the route cache cleared so
// that Envoy matches the model route or the pinned pod they select. A rejection is passed on as
// the immediate response it already is.
func (s *Server) handleAudioVoicesHeaders(ctx context.Context, routingCtx *types.RoutingContext, requestID string, user utils.User, requestStart *requestStartLog) (*extProcPb.ProcessingResponse, int64) {
	resp, _, _, term := s.handleRequestBody(ctx, routingCtx, requestID, &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{EndOfStream: true}},
	}, user, requestStart)
	routed := resp.GetRequestBody()
	if routed == nil {
		return resp, term
	}

	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extProcPb.HeadersResponse{
				Response: &extProcPb.CommonResponse{
					HeaderMutation:  s.headerMutation(routed.GetResponse().GetHeaderMutation().GetSetHeaders()),
					ClearRouteCache: true,
				},
			},
		},
	}, term
}

// authorizeGatewayRequest enforces the optional gateway API key before any
// request-level validation. It returns nil when the request is authorized or
// the feature is disabled.
func (s *Server) authorizeGatewayRequest(requestID string, reqHeaders map[string]string) *extProcPb.ProcessingResponse {
	if s.apiKeyAuth == nil || s.apiKeyAuth.Token == "" {
		return nil
	}
	authHeaderValue := ""
	for key, value := range reqHeaders {
		if strings.EqualFold(key, authorizationKey) {
			authHeaderValue = value
			break
		}
	}
	if s.apiKeyAuth.IsAuthorized(authHeaderValue) {
		return nil
	}
	klog.V(2).InfoS("rejecting request with invalid gateway API key", "requestID", requestID, "header", "Authorization")
	return util.GenerateErrorResponse(
		envoyTypePb.StatusCode_Unauthorized,
		nil,
		"Incorrect API key provided",
		ErrorCodeInvalidAPIKey,
		"api_key",
	)
}

// resolveUserForRequest resolves user quota state only when rate limiting is enabled.
func (s *Server) resolveUserForRequest(ctx context.Context, requestID, username string) (utils.User, *extProcPb.ProcessingResponse) {
	if s.disableRateLimiting || username == "" {
		return utils.User{}, nil
	}

	user := utils.User{Name: username}
	redisClient := s.redisClients.Shared()
	if redisClient == nil {
		return user, nil
	}

	user, err := utils.GetUser(ctx, user, redisClient)
	if err != nil {
		klog.ErrorS(err, "unable to process user info", "requestID", requestID, "username", username)
		return utils.User{}, util.GenerateErrorResponse(
			envoyTypePb.StatusCode_InternalServerError,
			[]*configPb.HeaderValueOption{{Header: &configPb.HeaderValue{
				Key: HeaderErrorUser, RawValue: []byte("true"),
			}}},
			err.Error(), "", "")
	}

	// Streaming validation also needs the effective limit to require usage reporting.
	if user.Tpm <= 0 {
		user.Tpm = DefaultTPM
	}
	code, err := s.checkTPM(ctx, user.Name, user.Tpm)
	if err != nil {
		klog.ErrorS(err, "error checking TPM", "requestID", requestID, "username", username)
		header, errorCode := HeaderErrorGetTPM, ""
		if code == envoyTypePb.StatusCode_TooManyRequests {
			header, errorCode = HeaderErrorTPMExceeded, ErrorCodeRateLimitExceeded
		}
		return utils.User{}, util.BuildErrorResponse(code, err.Error(), errorCode, "", header, "true")
	}
	return user, nil
}
