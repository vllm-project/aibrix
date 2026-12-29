/*
Copyright 2025 The Aibrix Team.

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
	"testing"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	routingalgorithms "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/auth"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
)

var redisClient = redis.NewClient(&redis.Options{})

// Test_handleRequestHeaders tests the HandleRequestHeaders function for various scenarios
func Test_handleRequestHeaders(t *testing.T) {
	// Initialize routing algorithms
	routingalgorithms.Init()

	// testResponse represents the expected response values from HandleRequestHeaders
	type testResponse struct {
		statusCode envoyTypePb.StatusCode
		headers    []*configPb.HeaderValueOption
		routingCtx *types.RoutingContext
		user       utils.User
		rpm        int64
	}

	// testCase represents a test case with its validation function
	type testCase struct {
		name           string
		requestHeaders []*configPb.HeaderValue
		user           utils.User
		expected       testResponse
		validate       func(*testing.T, *testCase, *extProcPb.ProcessingResponse, utils.User, *types.RoutingContext, int64)
	}

	// defaultSuccessValidator provides common assertions for successful request header processing.
	defaultSuccessValidator := func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, user utils.User, routingCtx *types.RoutingContext, rpm int64) {
		assert.Equal(t, tt.expected.statusCode, envoyTypePb.StatusCode_OK)
		assert.Equal(t, tt.expected.headers, resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders())
		assert.Equal(t, tt.expected.user, user)
		assert.NotNil(t, routingCtx)
		assert.Equal(t, tt.expected.routingCtx.ReqPath, routingCtx.ReqPath)
		assert.Equal(t, tt.expected.routingCtx.ReqHeaders, routingCtx.ReqHeaders)
		assert.Equal(t, tt.expected.rpm, rpm)
	}

	const (
		traceID           = "4bf92f3577b34da6a3ce929d0e0e4736"
		fallbackRequestID = "550e8400-e29b-41d4-a716-446655440000"
	)

	// Define test cases for different routing and error scenarios
	tests := []testCase{
		{
			name: "invalid strategy - passes through to request body (validation deferred)",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("not-found-strategy"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{HeaderRoutingStrategy: "not-found-strategy"},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "not found user in redis cache - should return error",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      userKey,
					RawValue: []byte("test-user"),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("random"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_InternalServerError,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderErrorUser, RawValue: []byte("true")}},
					{Header: &configPb.HeaderValue{Key: "Content-Type", RawValue: []byte("application/json")}},
				},
				routingCtx: nil,
				user:       utils.User{},
				rpm:        0,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, user utils.User, routingCtx *types.RoutingContext, rpm int64) {
				// Validate request headers info
				assert.Equal(t, tt.expected.statusCode, resp.GetImmediateResponse().GetStatus().GetCode())
				assert.Equal(t, tt.expected.headers, resp.GetImmediateResponse().GetHeaders().GetSetHeaders())
				assert.Equal(t, tt.expected.user, user)
				assert.Nil(t, routingCtx)
				assert.Equal(t, tt.expected.rpm, rpm)
				// Verify no special headers are set
				for _, header := range resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
					assert.NotEqual(t, HeaderWentIntoReqHeaders, header.Header.Key)
				}
			},
		},
		{
			name: "empty username to request should return request info",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      userKey,
					RawValue: []byte(""),
				},
				{
					Key:      pathKey,
					RawValue: []byte("test-path"),
				},
				{
					Key:      authorizationKey,
					RawValue: []byte("token:test-token"),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("random"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqPath:    "test-path",
					ReqHeaders: map[string]string{authorizationKey: "token:test-token", HeaderRoutingStrategy: "random"},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "normalize mixed-case request header keys",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      strings.ToUpper(HeaderExternalFilter),
					RawValue: []byte("gpu=true"),
				},
				{
					Key:      strings.ToUpper(contentTypeKey),
					RawValue: []byte("application/json"),
				},
				{
					Key:      strings.ToUpper(HeaderRoutingStrategy),
					RawValue: []byte("random"),
				},
				{
					Key:      strings.ToUpper(HeaderTraceParent),
					RawValue: []byte("00-" + traceID + "-00f067aa0ba902b7-01"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderExternalFilter:  "gpu=true",
						contentTypeKey:        "application/json",
						HeaderRoutingStrategy: "random",
						HeaderTraceParent:     "00-" + traceID + "-00f067aa0ba902b7-01",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "extract x-session-id for session affinity routing",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      HeaderSessionID,
					RawValue: []byte("MTI3LjAuMC4xOjg4OTk="),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("session-affinity"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderSessionID:       "MTI3LjAuMC4xOjg4OTk=",
						HeaderRoutingStrategy: "session-affinity",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "extract opaque session key for session affinity routing",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      HeaderSessionKey,
					RawValue: []byte("agent-session-42"),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("session-affinity"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderSessionKey:      "agent-session-42",
						HeaderRoutingStrategy: "session-affinity",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "extract mixed-case x-session-id for session affinity routing",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      strings.ToUpper(HeaderSessionID),
					RawValue: []byte("MTI3LjAuMC4xOjg4OTk="),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("session-affinity"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderSessionID:       "MTI3LjAuMC4xOjg4OTk=",
						HeaderRoutingStrategy: "session-affinity",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "extract mixed-case opaque session key for session affinity routing",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      strings.ToUpper(HeaderSessionKey),
					RawValue: []byte("agent-session-42"),
				},
				{
					Key:      HeaderRoutingStrategy,
					RawValue: []byte("session-affinity"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderSessionKey:      "agent-session-42",
						HeaderRoutingStrategy: "session-affinity",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: defaultSuccessValidator,
		},
		{
			name: "inherit trace ID from traceparent when root span has no trace ID",
			requestHeaders: []*configPb.HeaderValue{
				{
					Key:      HeaderTraceParent,
					Value:    "00-" + traceID + "-00f067aa0ba902b7-01",
					RawValue: []byte("00-" + traceID + "-00f067aa0ba902b7-01"),
				},
			},
			expected: testResponse{
				statusCode: envoyTypePb.StatusCode_OK,
				headers: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: HeaderWentIntoReqHeaders, RawValue: []byte("true")}},
				},
				routingCtx: &types.RoutingContext{
					ReqHeaders: map[string]string{
						HeaderTraceParent: "00-" + traceID + "-00f067aa0ba902b7-01",
					},
				},
				user: utils.User{},
				rpm:  0,
			},
			validate: func(t *testing.T, tt *testCase, resp *extProcPb.ProcessingResponse, user utils.User, routingCtx *types.RoutingContext, rpm int64) {
				defaultSuccessValidator(t, tt, resp, user, routingCtx, rpm)
				assert.Equal(t, traceID, routingCtx.RequestID)
				assert.NotEqual(t, fallbackRequestID, routingCtx.RequestID)
			},
		},
	}

	for _, tt := range tests {
		// Run each test case as a subtest
		t.Run(tt.name, func(subtest *testing.T) {
			subtest.Parallel()
			// Add panic recovery for subtests too
			subtest.Cleanup(func() {
				if r := recover(); r != nil {
					subtest.Errorf("Subtest %v panicked: %v", tt.name, r)
					subtest.FailNow()
				}
			})

			// Create server with mock cache
			server := &Server{
				redisClients: utils.NewDirectRedisClients(redisClient),
			}

			// Create request for the test case
			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcPb.HttpHeaders{
						Headers: &configPb.HeaderMap{Headers: tt.requestHeaders},
					},
				},
			}

			rootSpan := trace.SpanFromContext(context.Background())
			resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(
				context.Background(),
				fallbackRequestID,
				rootSpan,
				req,
			)

			// Validate response using test-specific validation function
			tt.validate(subtest, &tt, resp, user, routingCtx, rpm)
		})
	}
}

func TestHandleRequestHeaders_PrefersRootSpanTraceIDOverTraceparent(t *testing.T) {
	const (
		rootTraceID   = "4bf92f3577b34da6a3ce929d0e0e4736"
		headerTraceID = "70f5c2d315194bb7a3ec6ad92e15b131"
		spanID        = "00f067aa0ba902b7"
	)

	parsedRootTraceID, err := trace.TraceIDFromHex(rootTraceID)
	if !assert.NoError(t, err) {
		return
	}
	parsedSpanID, err := trace.SpanIDFromHex(spanID)
	if !assert.NoError(t, err) {
		return
	}

	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: parsedRootTraceID,
		SpanID:  parsedSpanID,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), spanContext)
	rootSpan := trace.SpanFromContext(ctx)

	traceparent := "00-" + headerTraceID + "-" + spanID + "-01"
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{
						Key:      HeaderTraceParent,
						Value:    traceparent,
						RawValue: []byte(traceparent),
					},
				}},
			},
		},
	}

	server := &Server{}
	requestID := rootSpan.SpanContext().TraceID().String()
	_, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, requestID, rootSpan, req)

	if assert.NotNil(t, routingCtx) {
		assert.Equal(t, rootTraceID, routingCtx.RequestID)
		assert.NotEqual(t, headerTraceID, routingCtx.RequestID)
		assert.Equal(t, traceparent, routingCtx.ReqHeaders[HeaderTraceParent])
	}
}

// TestHandleRequestHeaders_PriorityTierIsTrimmed pins where the tier value is
// normalized: the tier lookup only lowercases, so the whitespace a caller pads
// the header with has to be gone by the time the value reaches the routing
// context.
func TestHandleRequestHeaders_PriorityTierIsTrimmed(t *testing.T) {
	server := &Server{}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathChatCompletions)},
					{Key: HeaderPriorityTier, RawValue: []byte("  Background  ")},
				}},
			},
		},
	}

	rootSpan := trace.SpanFromContext(context.TODO())
	resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "test-request-id", rootSpan, req)

	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, "Background", routingCtx.ReqHeaders[HeaderPriorityTier])
}

func TestHandleRequestHeadersBearerTokenAuth(t *testing.T) {
	t.Run("valid bearer token is accepted and preserved for upstream", func(t *testing.T) {
		server := &Server{
			apiKeyAuth: &auth.APIKeyAuthConfig{
				Token: "secret-1",
			},
		}

		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: "Authorization", RawValue: []byte("Bearer secret-1")},
						{Key: pathKey, RawValue: []byte(PathCompletions)},
						{Key: HeaderRoutingStrategy, RawValue: []byte("random")},
					}},
				},
			},
		}

		rootSpan := trace.SpanFromContext(context.TODO())
		resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "test-request-id", rootSpan, req)

		assert.Nil(t, resp.GetImmediateResponse())
		assert.Equal(t, utils.User{}, user)
		assert.EqualValues(t, 0, rpm)
		assert.Equal(t, PathCompletions, routingCtx.ReqPath)
		assert.Equal(t, map[string]string{"Authorization": "Bearer secret-1", HeaderRoutingStrategy: "random"}, routingCtx.ReqHeaders)
		assert.Empty(t, resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetRemoveHeaders())
	})

	t.Run("missing bearer token is rejected", func(t *testing.T) {
		server := &Server{
			apiKeyAuth: &auth.APIKeyAuthConfig{
				Token: "secret-1",
			},
		}

		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: pathKey, RawValue: []byte(PathCompletions)},
					}},
				},
			},
		}

		rootSpan := trace.SpanFromContext(context.TODO())
		resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "test-request-id", rootSpan, req)

		assert.Equal(t, envoyTypePb.StatusCode_Unauthorized, resp.GetImmediateResponse().GetStatus().GetCode())
		assert.Equal(t, utils.User{}, user)
		assert.EqualValues(t, 0, rpm)
		assert.Nil(t, routingCtx)
		assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeInvalidAPIKey)
		assert.Contains(t, resp.GetImmediateResponse().GetBody(), `"param":"api_key"`)
	})

	t.Run("non-bearer authorization header is rejected", func(t *testing.T) {
		server := &Server{
			apiKeyAuth: &auth.APIKeyAuthConfig{
				Token: "secret-1",
			},
		}

		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: "Authorization", RawValue: []byte("secret-1")},
						{Key: pathKey, RawValue: []byte(PathCompletions)},
					}},
				},
			},
		}

		rootSpan := trace.SpanFromContext(context.TODO())
		resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "test-request-id", rootSpan, req)

		assert.Equal(t, envoyTypePb.StatusCode_Unauthorized, resp.GetImmediateResponse().GetStatus().GetCode())
		assert.Equal(t, utils.User{}, user)
		assert.EqualValues(t, 0, rpm)
		assert.Nil(t, routingCtx)
		assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeInvalidAPIKey)
	})

	t.Run("wrong bearer token is rejected", func(t *testing.T) {
		server := &Server{
			apiKeyAuth: &auth.APIKeyAuthConfig{
				Token: "secret-1",
			},
		}

		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: "Authorization", RawValue: []byte("Bearer wrong-token")},
						{Key: pathKey, RawValue: []byte(PathCompletions)},
					}},
				},
			},
		}

		rootSpan := trace.SpanFromContext(context.TODO())
		resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "test-request-id", rootSpan, req)

		assert.Equal(t, envoyTypePb.StatusCode_Unauthorized, resp.GetImmediateResponse().GetStatus().GetCode())
		assert.Equal(t, utils.User{}, user)
		assert.EqualValues(t, 0, rpm)
		assert.Nil(t, routingCtx)
		assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeInvalidAPIKey)
		assert.Contains(t, resp.GetImmediateResponse().GetBody(), `"param":"api_key"`)
	})
}

func TestHandleRequestHeadersPreservesMockHeaders(t *testing.T) {
	for _, key := range []string{
		HeaderMockPDFailure,
		"x-aibrix-mock-delay-ms",
		"x-aibrix-mock-delay-role",
		"x-aibrix-mock-stream-stall-ms",
		"x-aibrix-mock-first-token-stall-ms",
		"x-aibrix-mock-future-fault",
	} {
		t.Run(key, func(t *testing.T) {
			for _, incomingKey := range []string{key, strings.ToUpper(key)} {
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestHeaders{
						RequestHeaders: &extProcPb.HttpHeaders{
							Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
								{Key: pathKey, RawValue: []byte(PathCompletions)},
								{Key: incomingKey, RawValue: []byte("test-value")},
								{Key: "x-unrelated-header", RawValue: []byte("ignored")},
								{Key: "x-aibrix-mockish-header", RawValue: []byte("ignored")},
								{Key: "x-forwarded-x-aibrix-mock-delay-ms", RawValue: []byte("ignored")},
							}},
						},
					},
				}
				server := &Server{}
				resp, _, _, routingCtx, _ := server.HandleRequestHeaders(
					context.Background(), "request-id", trace.SpanFromContext(context.Background()), req,
				)
				require.NotNil(t, resp.GetRequestHeaders())
				require.NotNil(t, routingCtx)
				assert.Equal(t, map[string]string{key: "test-value"}, routingCtx.ReqHeaders)
			}
		})
	}
}

// TestHandleRequestHeaders_VideoCreateWithoutRoutingStrategyForcesRematch
// guards the two-phase create route. Envoy chooses the initial Videos route
// before ext_proc runs; the plugin must add a routing strategy while clearing
// that cached route so the request rematches onto original_route_videos. The
// concrete target-pod is selected later, after the multipart body is decoded.
func TestHandleRequestHeaders_VideoCreateWithoutRoutingStrategyForcesRematch(t *testing.T) {
	server := &Server{}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos)},
					{Key: methodKey, RawValue: []byte(http.MethodPost)},
				}},
				EndOfStream: false,
			},
		},
	}

	resp, _, _, routingCtx, _ := server.HandleRequestHeaders(
		context.Background(), "req-video-create", trace.SpanFromContext(context.Background()), req,
	)

	common := resp.GetRequestHeaders().GetResponse()
	require.NotNil(t, common)
	assert.True(t, common.GetClearRouteCache(), "the injected strategy must trigger an Envoy route rematch")
	assertHeaderRawValue(t, common.GetHeaderMutation().GetSetHeaders(), HeaderRoutingStrategy, string(routingalgorithms.RouterLeastRequest))
	assert.Empty(t, routingCtx.ReqHeaders[HeaderRoutingStrategy],
		"the temporary rematch marker must not override a model profile or environment strategy in RequestBody")
	for _, header := range common.GetHeaderMutation().GetSetHeaders() {
		assert.NotEqual(t, HeaderTargetPod, header.GetHeader().GetKey(), "the target pod is not known until the request body is decoded")
	}
}

// TestHandleRequestHeaders_VideoListIsScopedToTheRequestUser walks the whole
// entry point for the job catalog: the owner scope is derived from the `user`
// header, and one caller's jobs must be invisible to another. A bearer token is
// not an identity here -- an authenticated request with no `user` header shares
// one scope with every other such request, which is why the two cases below can
// never see each other's jobs.
func TestHandleRequestHeaders_VideoListIsScopedToTheRequestUser(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	alice := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerFromUserName("alice"), "wan2.1-vace-1.3b", "video_gen_alice", pod)
	shared := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_anon", pod)

	listRequest := func(username string) *extProcPb.ProcessingRequest {
		headers := []*configPb.HeaderValue{
			{Key: pathKey, RawValue: []byte(PathVideos)},
			{Key: methodKey, RawValue: []byte(http.MethodGet)},
		}
		if username != "" {
			headers = append(headers, &configPb.HeaderValue{Key: userKey, RawValue: []byte(username)})
		}
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers:     &configPb.HeaderMap{Headers: headers},
					EndOfStream: true,
				},
			},
		}
	}

	tests := []struct {
		name       string
		username   string
		wantID     string
		unwantedID string
	}{
		{"named user sees only their own jobs", "alice", alice.PublicJobID, shared.PublicJobID},
		{"anonymous caller sees only the shared scope", "", shared.PublicJobID, alice.PublicJobID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, _, _, _, _ := s.HandleRequestHeaders(
				context.Background(), "req-list", trace.SpanFromContext(context.Background()), listRequest(tt.username),
			)

			immediate := resp.GetImmediateResponse()
			if immediate == nil {
				t.Fatal("GET /v1/videos must be answered by the gateway, not routed to a backend")
			}
			assert.Equal(t, envoyTypePb.StatusCode_OK, immediate.GetStatus().GetCode())
			body := immediate.GetBody()
			assert.Contains(t, body, tt.wantID)
			assert.NotContains(t, body, tt.unwantedID)
			assert.NotContains(t, body, "video_gen_", "backend ids must never leave the gateway")
		})
	}
}

func TestHandleRequestHeaders_VideoListDeletedCursorReturns400(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")
	cursor := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1", "video_gen_cursor", pod)
	require.NoError(t, registry.Delete(context.Background(), asyncjob.AsyncJobOwnerShared, cursor.PublicJobID))

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathVideos + "?after=" + cursor.PublicJobID)},
					{Key: methodKey, RawValue: []byte(http.MethodGet)},
				}},
				EndOfStream: true,
			},
		},
	}

	resp, _, _, _, _ := s.HandleRequestHeaders(
		context.Background(), "req-deleted-cursor", trace.SpanFromContext(context.Background()), req,
	)
	immediate := resp.GetImmediateResponse()
	require.NotNil(t, immediate)
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, immediate.GetStatus().GetCode())
	assert.Contains(t, immediate.GetBody(), "invalid video list cursor or parameters")
}
