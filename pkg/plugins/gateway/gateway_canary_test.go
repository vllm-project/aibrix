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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/external"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const canaryTestModel = "canary-model"

// canaryTestPod returns a ready pod serving canaryTestModel. Canary pods carry
// the canary label; every pod serves the model port the external router needs.
func canaryTestPod(name, namespace, ip string, canary bool, engine string) *v1.Pod {
	labels := map[string]string{
		constants.ModelLabelEngine: engine,
		constants.ModelLabelPort:   "8000",
	}
	if canary {
		labels[constants.ModelLabelCanary] = "true"
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Status: v1.PodStatus{
			PodIP:      ip,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func canaryTestCache(pods ...*v1.Pod) *MockCache {
	mc := &MockCache{Cache: cache.NewForTest()}
	mc.On("HasModel", canaryTestModel).Return(true)
	mc.On("ListPodsByModel", canaryTestModel).Return(&utils.PodArray{Pods: pods}, nil)
	mc.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
	mc.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1)).Maybe()
	return mc
}

// canaryRouteRecorder records the pod set a router was asked to route over.
type canaryRouteRecorder struct {
	called int
	pods   []string
	err    error
}

func (r *canaryRouteRecorder) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	r.called++
	r.pods = nil
	for _, pod := range pods.All() {
		r.pods = append(r.pods, pod.Name)
	}
	if r.err != nil {
		return "", r.err
	}
	if len(pods.All()) == 0 {
		return "", errors.New("no pods")
	}
	ctx.SetTargetPod(pods.All()[0])
	return ctx.TargetAddress(), nil
}

func newCanaryServer(mc *MockCache, algorithm types.RoutingAlgorithm, router types.Router) *Server {
	manager := routing.NewRouterManager()
	manager.RegisterProvider(algorithm, func(*types.RoutingContext) (types.Router, error) {
		return router, nil
	})
	return &Server{
		cache:               mc,
		routerManager:       manager,
		canaryRouting:       true,
		modelRateLimiter:    ratelimiter.NewNoopRateLimiter(),
		requestCountTracker: map[string]int{},
	}
}

func canaryRequestBody() *extProcPb.ProcessingRequest {
	return &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body:        []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, canaryTestModel)),
				EndOfStream: true,
			},
		},
	}
}

func newCanaryRoutingCtx(canary bool, strategy, path string) *types.RoutingContext {
	ctx := types.NewRoutingContext(context.Background(), routing.RouterNotSet, "", "", "canary-req", "")
	ctx.ReqPath = path
	ctx.Canary = canary
	if strategy != "" {
		ctx.ReqHeaders[HeaderRoutingStrategy] = strategy
	}
	return ctx
}

// routedTargetPod returns the target-pod header of a routed body response.
func routedTargetPod(resp *extProcPb.ProcessingResponse) string {
	for _, option := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if option.GetHeader().GetKey() == HeaderTargetPod {
			return string(option.GetHeader().GetRawValue())
		}
	}
	return ""
}

func TestHandleRequestHeaders_Canary(t *testing.T) {
	requestWithCanary := func(values ...string) *extProcPb.ProcessingRequest {
		headers := []*configPb.HeaderValue{{Key: pathKey, RawValue: []byte(PathChatCompletions)}}
		for _, value := range values {
			headers = append(headers, &configPb.HeaderValue{Key: HeaderCanary, RawValue: []byte(value)})
		}
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: headers},
				},
			},
		}
	}
	rootSpan := trace.SpanFromContext(context.TODO())

	t.Run("ignored when canary routing is off", func(t *testing.T) {
		server := &Server{}
		resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "req-off", rootSpan, requestWithCanary("true"))
		require.Nil(t, resp.GetImmediateResponse())
		require.NotNil(t, routingCtx)
		assert.False(t, routingCtx.Canary)
		assert.NotContains(t, routingCtx.ReqHeaders, HeaderCanary)
		assert.Empty(t, resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetRemoveHeaders())
	})

	t.Run("true opts in and is stripped from the upstream request", func(t *testing.T) {
		server := &Server{canaryRouting: true}
		resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "req-on", rootSpan, requestWithCanary("true"))
		require.Nil(t, resp.GetImmediateResponse())
		require.NotNil(t, routingCtx)
		assert.True(t, routingCtx.Canary)
		assert.NotContains(t, routingCtx.ReqHeaders, HeaderCanary)
		assert.Contains(t, resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetRemoveHeaders(), HeaderCanary)
	})

	t.Run("any other value is a 400", func(t *testing.T) {
		for _, value := range []string{"false", "1", "v2", "", "TRUE"} {
			server := &Server{canaryRouting: true}
			resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "req-bad", rootSpan, requestWithCanary(value))
			immediate := resp.GetImmediateResponse()
			require.NotNil(t, immediate, "value %q", value)
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, immediate.GetStatus().GetCode(), "value %q", value)
			assert.Contains(t, immediate.GetBody(), ErrorCodeInvalidCanaryHeader, "value %q", value)
			assert.Nil(t, routingCtx)
		}
	})

	t.Run("duplicate headers are rejected regardless of order", func(t *testing.T) {
		for _, values := range [][]string{{"false", "true"}, {"true", "false"}, {"true", "true"}} {
			server := &Server{canaryRouting: true}
			resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "req-dup", rootSpan, requestWithCanary(values...))
			immediate := resp.GetImmediateResponse()
			require.NotNil(t, immediate, "values %v", values)
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, immediate.GetStatus().GetCode(), "values %v", values)
			assert.Contains(t, immediate.GetBody(), ErrorCodeInvalidCanaryHeader, "values %v", values)
			assert.Nil(t, routingCtx)
		}
	})

	t.Run("missing header means production", func(t *testing.T) {
		server := &Server{canaryRouting: true}
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: pathKey, RawValue: []byte(PathChatCompletions)},
					}},
				},
			},
		}
		resp, _, _, routingCtx, _ := server.HandleRequestHeaders(context.Background(), "req-prod", rootSpan, req)
		require.Nil(t, resp.GetImmediateResponse())
		require.NotNil(t, routingCtx)
		assert.False(t, routingCtx.Canary)
	})
}

// TestHandleAudioVoicesHeaders_StripsCanaryHeader covers the bodyless voice
// path, which routes at RequestHeaders: it must apply the same header removal
// as the main path instead of forwarding the gateway control header upstream.
func TestHandleAudioVoicesHeaders_StripsCanaryHeader(t *testing.T) {
	cache.InitForTest()
	routing.Init()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	pod := canaryTestPod("voices-canary", "ns-a", "1.2.3.5", true, EngineVLLM)
	mockCache.On("HasModel", "tts-1").Return(true)
	mockCache.On("ListPodsByModel", "tts-1").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "tts-1").Return(int64(1))
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	server := &Server{cache: mockCache, canaryRouting: true}
	req := voiceHeadersRequest(http.MethodGet, PathAudioVoices+"?model=tts-1", true,
		&configPb.HeaderValue{Key: HeaderCanary, RawValue: []byte("true")},
		&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routing.RouterLeastRequest)})

	resp, _, _, _, _ := server.HandleRequestHeaders(context.Background(), "req-voices-canary",
		trace.SpanFromContext(context.Background()), req)
	require.Nil(t, resp.GetImmediateResponse())
	mutation := resp.GetRequestHeaders().GetResponse().GetHeaderMutation()
	require.NotNil(t, mutation)
	assert.Contains(t, mutation.GetRemoveHeaders(), HeaderCanary)
}

func TestHandleRequestBody_CanaryRoutesOnlyToCanaryPods(t *testing.T) {
	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineVLLM),
	}

	t.Run("canary request", func(t *testing.T) {
		recorder := &canaryRouteRecorder{}
		server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
		ctx := newCanaryRoutingCtx(true, string(routing.RouterLeastRequest), PathChatCompletions)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.ElementsMatch(t, []string{"canary-b", "canary-c"}, recorder.pods)
		assert.Contains(t, []string{"10.0.0.2:8000", "10.0.0.3:8000"}, routedTargetPod(resp))
	})

	t.Run("production request still sees every pod", func(t *testing.T) {
		recorder := &canaryRouteRecorder{}
		server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
		ctx := newCanaryRoutingCtx(false, string(routing.RouterLeastRequest), PathChatCompletions)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.ElementsMatch(t, []string{"prod-a", "canary-b", "canary-c"}, recorder.pods)
	})
}

func TestHandleRequestBody_CanaryRouterNotSetUsesLeastRequest(t *testing.T) {
	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineVLLM),
	}
	recorder := &canaryRouteRecorder{}
	// Only least-request is registered, so validation succeeds exactly when the
	// gateway turned RouterNotSet into least-request for the canary request.
	server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
	ctx := newCanaryRoutingCtx(true, "", PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	require.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, routing.RouterLeastRequest, ctx.Algorithm)
	assert.ElementsMatch(t, []string{"canary-b", "canary-c"}, recorder.pods)
}

func TestHandleRequestBody_CanaryWithoutCanaryPodsReturns503BeforeRPS(t *testing.T) {
	prod := canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM)
	prod.Annotations = map[string]string{
		constants.ModelAnnoConfig: `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`,
	}
	recorder := &canaryRouteRecorder{}
	server := newCanaryServer(canaryTestCache(prod), routing.RouterLeastRequest, recorder)
	rateLimiter := &mockRateLimiter{}
	server.modelRateLimiter = rateLimiter
	ctx := newCanaryRoutingCtx(true, string(routing.RouterLeastRequest), PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	immediate := resp.GetImmediateResponse()
	require.NotNil(t, immediate)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, immediate.GetStatus().GetCode())
	assert.Equal(t, "true", responseHeader(resp, HeaderErrorNoCanaryBackends))
	assert.Contains(t, immediate.GetBody(), ErrorCodeNoCanaryBackends)
	assert.Zero(t, recorder.called, "a canary request with no canary pod must not route")
	rateLimiter.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
}

func TestHandleRequestBody_CanarySinglePodFastPath(t *testing.T) {
	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
	}
	recorder := &canaryRouteRecorder{}
	server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
	ctx := newCanaryRoutingCtx(true, string(routing.RouterLeastRequest), PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	require.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, "10.0.0.2:8000", routedTargetPod(resp))
	assert.Zero(t, recorder.called, "the single canary pod is chosen by the fast path")
}

func TestHandleRequestBody_CanaryAuthoritativePolicyKeepsIsolation(t *testing.T) {
	prod := canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM)
	prod.Annotations = map[string]string{constants.ModelAnnoConfig: `{"authoritativeRoutingPolicy":true}`}
	pods := []*v1.Pod{
		prod,
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineVLLM),
	}
	recorder := &canaryRouteRecorder{}
	server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
	ctx := newCanaryRoutingCtx(true, string(routing.RouterLeastRequest), PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	require.Nil(t, resp.GetImmediateResponse())
	assert.True(t, ctx.Canary)
	assert.ElementsMatch(t, []string{"canary-b", "canary-c"}, recorder.pods)
}

func TestHandleRequestBody_CanaryEngineAndPathRewriteUseCanaryPods(t *testing.T) {
	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineXdit),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineXdit),
	}
	rewrittenPath := func(resp *extProcPb.ProcessingResponse) string {
		for _, option := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
			if option.GetHeader().GetKey() == ":path" {
				return string(option.GetHeader().GetRawValue())
			}
		}
		return ""
	}

	t.Run("canary request follows the canary engine", func(t *testing.T) {
		recorder := &canaryRouteRecorder{}
		server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
		ctx := newCanaryRoutingCtx(true, string(routing.RouterLeastRequest), PathImagesGenerations)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.Equal(t, PathXditGenerate, rewrittenPath(resp))
	})

	t.Run("production request follows the production engine", func(t *testing.T) {
		recorder := &canaryRouteRecorder{}
		server := newCanaryServer(canaryTestCache(pods...), routing.RouterLeastRequest, recorder)
		ctx := newCanaryRoutingCtx(false, string(routing.RouterLeastRequest), PathImagesGenerations)

		resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.Empty(t, rewrittenPath(resp))
	})
}

func TestHandleRequestBody_CanaryPDNotReadyUsesGenericError(t *testing.T) {
	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineVLLM),
	}
	recorder := &canaryRouteRecorder{err: errors.New("no complete prefill/decode roleset")}
	server := newCanaryServer(canaryTestCache(pods...), routing.RouterPD, recorder)
	ctx := newCanaryRoutingCtx(true, string(routing.RouterPD), PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	immediate := resp.GetImmediateResponse()
	require.NotNil(t, immediate)
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, immediate.GetStatus().GetCode())
	assert.Equal(t, "", responseHeader(resp, HeaderErrorNoCanaryBackends))
	assert.ElementsMatch(t, []string{"canary-b", "canary-c"}, recorder.pods,
		"PD must never see a production pod for a canary request")
}

func TestHandleRequestBody_CanaryExternalRouterUsesFilteredList(t *testing.T) {
	var decisionCalls atomic.Int32
	decisionService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		decisionCalls.Add(1)
		w.Header().Set("Content-Type", "application/vnd.aibrix.external-routing+json;version=v1alpha1")
		// Select a production pod that is outside the canary-filtered list.
		_, _ = fmt.Fprintf(w, `{"apiVersion":"routing.aibrix.ai/v1alpha1","kind":"ReplicaSelectionResponse","metadata":{"requestId":%q},"status":{"decision":"Selected","target":{"id":"ns/prod-a","port":8000}}}`, req.Header.Get("X-Request-Id"))
	}))
	t.Cleanup(decisionService.Close)

	t.Setenv(routing.EnvExternalRouterEndpoint, decisionService.URL)
	t.Setenv(routing.EnvExternalRouterPolicyMode, "Advisory")
	t.Setenv(routing.EnvExternalRouterFailureMode, "FailOpen")
	t.Setenv(routing.EnvExternalRouterFallback, string(routing.RouterRandom))
	t.Setenv(routing.EnvExternalRouterTimeout, "1s")
	t.Setenv(routing.EnvExternalRouterCandidateAttributes, "")
	t.Setenv(routing.EnvExternalRouterCandidateMetrics, "")
	t.Setenv(routing.EnvExternalRouterPolicyAttributes, "")
	t.Setenv(routing.EnvExternalRouterAuthTokenFile, "")

	pods := []*v1.Pod{
		canaryTestPod("prod-a", "ns", "10.0.0.1", false, EngineVLLM),
		canaryTestPod("canary-b", "ns", "10.0.0.2", true, EngineVLLM),
		canaryTestPod("canary-c", "ns", "10.0.0.3", true, EngineVLLM),
	}
	mc := canaryTestCache(pods...)
	fallback := &canaryRouteRecorder{}
	manager := routing.NewRouterManager()
	externalRouter, err := external.NewRouter(mc, manager.Select)
	require.NoError(t, err)
	manager.RegisterProvider(routing.RouterExternal, func(*types.RoutingContext) (types.Router, error) {
		return externalRouter, nil
	})
	manager.RegisterProvider(routing.RouterRandom, func(*types.RoutingContext) (types.Router, error) {
		return fallback, nil
	})
	server := &Server{
		cache:               mc,
		routerManager:       manager,
		canaryRouting:       true,
		modelRateLimiter:    ratelimiter.NewNoopRateLimiter(),
		requestCountTracker: map[string]int{},
	}
	ctx := newCanaryRoutingCtx(true, string(routing.RouterExternal), PathChatCompletions)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), ctx, ctx.RequestID, canaryRequestBody(), utils.User{})
	require.Nil(t, resp.GetImmediateResponse())
	assert.EqualValues(t, 1, decisionCalls.Load())
	assert.ElementsMatch(t, []string{"canary-b", "canary-c"}, fallback.pods,
		"the fallback router must receive the canary-filtered list")
}

func TestEmitMetricsCounterHelper_CanaryLabel(t *testing.T) {
	t.Run("label present while the feature is on", func(t *testing.T) {
		emitted := captureCounters(t)
		server := &Server{canaryRouting: true}
		server.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, "m", "ok", "200",
			&types.RoutingContext{Canary: true})
		server.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, "m", "ok", "200",
			&types.RoutingContext{})
		counters := emitted()
		require.Len(t, counters, 2)
		assert.Equal(t, "true", counters[0].labels["canary"])
		assert.Equal(t, "false", counters[1].labels["canary"])
	})

	t.Run("label absent while the feature is off", func(t *testing.T) {
		emitted := captureCounters(t)
		server := &Server{}
		server.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, "m", "ok", "200",
			&types.RoutingContext{Canary: true})
		counters := emitted()
		require.Len(t, counters, 1)
		assert.NotContains(t, counters[0].labels, "canary")
	})
}
