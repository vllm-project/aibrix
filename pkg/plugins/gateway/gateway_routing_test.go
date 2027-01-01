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
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	pdrouter "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/router"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/prefixcache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/vtc"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_ValidateRoutingStrategy(t *testing.T) {
	var tests = []struct {
		routingStrategy    string
		message            string
		expectedValidation bool
	}{
		{
			routingStrategy:    "",
			message:            "empty routing strategy",
			expectedValidation: false,
		},
		{
			routingStrategy:    "  ",
			message:            "spaced routing strategy",
			expectedValidation: false,
		},
		{
			routingStrategy:    "random",
			message:            "random routing strategy",
			expectedValidation: true,
		},
		{
			routingStrategy:    "least-request",
			message:            "least-request routing strategy",
			expectedValidation: true,
		},
		{
			routingStrategy:    "rrandom",
			message:            "misspell routing strategy",
			expectedValidation: false,
		},
	}
	cache.InitForTest()
	routing.Init()
	for _, tt := range tests {
		_, currentValidation := routing.Validate(tt.routingStrategy)
		assert.Equal(t, tt.expectedValidation, currentValidation, tt.message)
	}
}

func Test_selectTargetPod_PDEngineValidation(t *testing.T) {
	ready := func(name, ip, engine string) *v1.Pod {
		labels := map[string]string{}
		if engine != "" {
			labels[constants.ModelLabelEngine] = engine
		}
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Status: v1.PodStatus{
				PodIP:      ip,
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}

	t.Run("rejects mismatched engines before Route", func(t *testing.T) {
		mockRouter := new(mockRouter)
		routing.Register(routing.RouterPD, func() (types.Router, error) {
			return mockRouter, nil
		})
		routing.Init()

		server := &Server{}
		routeCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "test-model", "msg", "req-engine", "user")
		pods := &utils.PodArray{Pods: []*v1.Pod{
			ready("prefill-1", "10.0.0.1", "vllm"),
			ready("decode-1", "10.0.0.2", "sglang"),
		}}

		_, err := server.selectTargetPod(context.Background(), routeCtx, pods, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "engine validation failed")
		assert.Contains(t, err.Error(), "inconsistent LLM engines")
		mockRouter.AssertNotCalled(t, "Route", mock.Anything, mock.Anything)
	})

	t.Run("sets engine on routing context when consistent", func(t *testing.T) {
		mockRouter := new(mockRouter)
		routing.Register(routing.RouterPD, func() (types.Router, error) {
			return mockRouter, nil
		})
		routing.Init()
		mockRouter.On("Route", mock.Anything, mock.Anything).Return("10.0.0.2:8000", nil)

		server := &Server{}
		routeCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "test-model", "msg", "req-engine-ok", "user")
		pods := &utils.PodArray{Pods: []*v1.Pod{
			ready("prefill-1", "10.0.0.1", "vllm"),
			ready("decode-1", "10.0.0.2", "vllm"),
		}}

		addr, err := server.selectTargetPod(context.Background(), routeCtx, pods, "")
		assert.NoError(t, err)
		assert.Equal(t, "10.0.0.2:8000", addr)
		assert.Equal(t, "vllm", routeCtx.Engine)
		mockRouter.AssertExpectations(t)
	})
}

// Test_selectTargetPod_SessionAffinitySurvivesSingleReadyPodFastPath is a regression test for
// the single-ready-pod fast path in selectTargetPod (readyPods == 1, single port, non-exclusive
// strategy): that path used to return the pod directly without ever calling router.Route(), so
// a session-affinity request never got its x-aibrix-session-id response header set. A client
// that started its session while only one pod was ready had nothing to echo back on later
// requests, so once the deployment scaled out, session affinity broke on exactly the pods that
// most needed it.
func Test_selectTargetPod_SessionAffinitySurvivesSingleReadyPodFastPath(t *testing.T) {
	routing.Init()

	readyPod := func(name, ip string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: v1.PodStatus{
				PodIP:      ip,
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}

	podA := readyPod("pod-a", "10.0.0.1")
	server := &Server{}

	// First request: only one ready pod, so selectTargetPod takes the fast path.
	routeCtx1 := types.NewRoutingContext(context.Background(), routing.RouterSessionAffinity, "test-model", "hello", "req-1", "user")
	addr1, err := server.selectTargetPod(context.Background(), routeCtx1, &utils.PodArray{Pods: []*v1.Pod{podA}}, "")
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", addr1)

	// The fast path must still run session-affinity's post-route hook, so the client gets a
	// session id to echo back later.
	sessionID, ok := routeCtx1.RespHeaders[constants.HeaderSessionID]
	require.True(t, ok, "session-affinity fast path must still set the x-aibrix-session-id response header")
	decoded, decodeErr := base64.StdEncoding.DecodeString(sessionID)
	require.NoError(t, decodeErr)
	assert.Equal(t, addr1, string(decoded))

	// The deployment scales out to a second pod. The client echoes back the session id it was
	// given, and the session must stay pinned to the original pod even though selectTargetPod
	// now goes through the normal (non-fast-path) router.Route() call with two ready pods.
	podB := readyPod("pod-b", "10.0.0.2")
	routeCtx2 := types.NewRoutingContext(context.Background(), routing.RouterSessionAffinity, "test-model", "hello again", "req-2", "user")
	routeCtx2.ReqHeaders = map[string]string{constants.HeaderSessionID: sessionID}
	addr2, err := server.selectTargetPod(context.Background(), routeCtx2, &utils.PodArray{Pods: []*v1.Pod{podA, podB}}, "")
	require.NoError(t, err)
	assert.Equal(t, addr1, addr2, "session must remain pinned to the original pod after scale-out")
}

// TestSelectTargetPod_CandidateStageBoundsRedisReads routes least-request requests over 200
// ready pods against a real Redis protocol server and counts the commands the routing path
// sends. With candidate.k=0 (explicit opt-out), every ready pod's running count is read once
// per decision (the gate, least-request and the load-balance blend share that read, #3329).
// By default (AIBRIX_ROUTING_CANDIDATE_K=64) and with a smaller routingConfig.candidate.k,
// only the candidates are read, so the command count stops depending on the fleet size.
func TestSelectTargetPod_CandidateStageBoundsRedisReads(t *testing.T) {
	// Pin the process default K=64 so this test does not depend on AIBRIX_ROUTING_CANDIDATE_K
	// in the caller's environment.
	restoreDefaults := types.DefaultRoutingOverrides()
	pinned := *restoreDefaults
	pinned.Candidate.K = 64
	types.SetDefaultRoutingOverrides(&pinned)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restoreDefaults) })

	const n = 200
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())

	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%03d", i), Namespace: "ns"},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	store := cache.InitWithPods(cache.New(client, nil, nil), pods, "m")
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	s := &Server{cache: store, routerManager: rm}

	route := func(routingConfig string) int {
		t.Helper()
		ctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "req-"+routingConfig, "")
		t.Cleanup(ctx.Delete)
		if routingConfig != "" {
			raw := json.RawMessage(routingConfig)
			ctx.ConfigProfile = &types.ResolvedConfigProfile{RoutingConfig: raw, Routing: configprofiles.ParseRoutingConfig(raw)}
		}
		before := mr.CommandCount()
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err)
		require.NotEmpty(t, addr)
		return mr.CommandCount() - before
	}

	full := route(`{"candidate":{"k":0}}`)
	defaultSampled := route("")
	sampled := route(`{"candidate":{"k":8}}`)
	t.Logf("Redis commands per request over %d pods: %d with k=0, %d with default (k=64), %d with k=8", n, full, defaultSampled, sampled)
	assert.GreaterOrEqual(t, full, n, "with k=0 opt-out every ready pod is read")
	assert.GreaterOrEqual(t, defaultSampled, 64, "with default k=64 all 64 candidates are read")
	assert.LessOrEqual(t, defaultSampled, 64+16, "with default k=64 only the 64 candidates are read")
	assert.LessOrEqual(t, sampled, 8+8, "with k=8 only the 8 candidates are read")
}

// With one ready pod the gateway skips Route and runs only the router's
// post-route hook, so that hook must charge the vtc-basic user.
func TestSelectTargetPodSingleCandidateChargesVTCUser(t *testing.T) {
	cache.InitForTest()
	config := vtc.DefaultVTCConfig()
	tracker := vtc.NewInMemorySlidingWindowTokenTracker(&config)
	vtcRouter, err := vtc.NewBasicVTCRouter(tracker, vtc.NewSimpleTokenEstimator(), &config)
	require.NoError(t, err)

	manager := routing.NewRouterManager()
	manager.RegisterProvider(vtc.RouterVTCBasic, func(*types.RoutingContext) (types.Router, error) {
		return vtcRouter, nil
	})
	server := &Server{cache: &MockCache{}, routerManager: manager}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod-a"},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}

	routeCtx := types.NewRoutingContext(context.Background(), vtc.RouterVTCBasic, "model", "please summarize this document", "req", "bob")
	defer routeCtx.Delete()
	_, err = server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: []*v1.Pod{pod}}, "")
	require.NoError(t, err)

	tokens, err := tracker.GetTokenCount(context.Background(), "bob")
	require.NoError(t, err)
	require.Greater(t, tokens, 0.0, "the single-candidate fast path charges the user")
}

func TestBuildExternalRouterErrorResponse(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), routing.RouterExternal, "model", "", "req", "")
	tests := []struct {
		name   string
		err    error
		status envoyTypePb.StatusCode
		code   string
	}{
		{name: "denied", err: routing.ErrExternalPolicyDenied, status: envoyTypePb.StatusCode_Forbidden, code: ErrorCodeExternalPolicyDenied},
		{name: "unavailable", err: fmt.Errorf("%w: upstream secret must stay hidden", routing.ErrExternalRouterUnavailable), status: envoyTypePb.StatusCode_ServiceUnavailable, code: ErrorCodeExternalRouterUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, ok := buildExternalRouterErrorResponse(ctx, "req", tt.err)
			require.True(t, ok)
			require.Equal(t, tt.status, response.GetImmediateResponse().GetStatus().GetCode())
			body := response.GetImmediateResponse().GetBody()
			require.Contains(t, body, tt.code)
			require.NotContains(t, body, "upstream secret")
		})
	}
}

func TestExternalSelectionAdmissionRejectsWithoutSecondDecision(t *testing.T) {
	var decisionCalls atomic.Int32
	decisionService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		decisionCalls.Add(1)
		w.Header().Set("Content-Type", "application/vnd.aibrix.external-routing+json;version=v1alpha1")
		_, _ = fmt.Fprintf(w, `{"apiVersion":"routing.aibrix.ai/v1alpha1","kind":"ReplicaSelectionResponse","metadata":{"requestId":%q},"status":{"decision":"Selected","target":{"id":"ns/a","port":8000}}}`, req.Header.Get("X-Request-Id"))
	}))
	t.Cleanup(decisionService.Close)

	t.Setenv(routing.EnvExternalRouterEndpoint, decisionService.URL)
	t.Setenv(routing.EnvExternalRouterPolicyMode, "Authoritative")
	t.Setenv(routing.EnvExternalRouterFailureMode, "FailClosed")
	t.Setenv(routing.EnvExternalRouterFallback, "")
	t.Setenv(routing.EnvExternalRouterTimeout, "1s")
	t.Setenv(routing.EnvExternalRouterCandidateAttributes, "")
	t.Setenv(routing.EnvExternalRouterCandidateMetrics, "")
	t.Setenv(routing.EnvExternalRouterPolicyAttributes, "")
	t.Setenv(routing.EnvExternalRouterAuthTokenFile, "")

	mockCache := &MockCache{}
	pod := podWithReplicaInflight("a", 1)
	pod.Labels = map[string]string{constants.ModelLabelPort: "8000"}
	podList := &utils.PodArray{Pods: []*v1.Pod{pod}}
	mockCache.On("HasModel", "test-model").Return(true).Once()
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil).Once()
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0}, nil)
	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1)).Return(false, false, nil).Once()

	externalRouter, err := routing.NewExternalRouterWithCache(mockCache)
	require.NoError(t, err)
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterExternal, func(*types.RoutingContext) (types.Router, error) {
		return externalRouter, nil
	})
	server := &Server{
		cache:            mockCache,
		routerManager:    manager,
		modelRateLimiter: ratelimiter.NewNoopRateLimiter(),
	}

	request := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
			},
		},
	}
	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterExternal, "", "", "req-admission-reject", "user")
	routingCtx.ReqPath = PathChatCompletions
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routing.RouterExternal)

	response, _, _, term := server.HandleRequestBody(context.Background(), routingCtx, routingCtx.RequestID, request, utils.User{Name: "user"})
	immediate := response.GetImmediateResponse()
	require.NotNil(t, immediate)
	require.Equal(t, envoyTypePb.StatusCode_TooManyRequests, immediate.GetStatus().GetCode())
	require.Contains(t, immediate.GetBody(), ErrorCodeReplicaInflightExceeded)
	require.Equal(t, int64(0), term)
	require.Same(t, pod, routingCtx.TargetPod())
	require.False(t, routingCtx.ReplicaInflightAdmitted)
	require.Equal(t, int32(1), decisionCalls.Load(), "admission rejection must not trigger another external decision")
	mockCache.AssertNotCalled(t, "AddRequestCount", mock.Anything, mock.Anything, mock.Anything)
	mockCache.AssertExpectations(t)
}

// postRouteFunc is a router whose PostRouteUpdate records the pods it was called for.
type postRouteFunc struct {
	routeFunc
	updated []string
}

func (r *postRouteFunc) PostRouteUpdate(_ *types.RoutingContext, _ types.PodList, pod *v1.Pod) error {
	r.updated = append(r.updated, pod.Name)
	return nil
}

func prefixCacheManager(router types.Router) *routing.RouterManager {
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterPrefixCache, func(*types.RoutingContext) (types.Router, error) {
		return router, nil
	})
	return manager
}

// The prefix-cache routers index the prompt on their target from inside Route, so they get
// the same early admission as PD: a router that admits its target through AdmitTarget is
// admitted by the gateway's requestsInflight admission, and the post-routing check is
// skipped. Without it AdmitTarget was a no-op outside PD, and the prompt was indexed on a
// pod that enforceReplicaInflight then rejected.
func Test_selectTargetPod_PrefixCacheAdmitsTargetInsideRoute(t *testing.T) {
	podA := podWithReplicaInflight("a", 1)
	podB := podWithReplicaInflight("b", 1)
	pods := []*v1.Pod{podA, podB}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0, "ns/b": 0}, nil)
	mockCache.On("AdmitPodRunningRequest", "b", "ns", int64(1)).Return(false, false, nil).Once()

	indexed := false
	router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
		if err := ctx.AdmitTarget(podB); err != nil {
			return "", err
		}
		indexed = true
		ctx.SetTargetPod(podB)
		return ctx.TargetAddress(), nil
	})
	s := &Server{cache: mockCache, routerManager: prefixCacheManager(router)}

	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", "", "r1", "")
	applyConfigProfile(routingCtx, pods)
	_, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: pods}, "")
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.False(t, indexed, "the router must not index the prompt on a pod that rejected the request")
	assert.True(t, routingCtx.ReplicaInflightChecked)
	mockCache.AssertExpectations(t)
}

// With one ready pod the gateway skips Route and runs the router's PostRouteUpdate itself,
// which is where a prefix-cache router indexes the prompt. The pod is admitted first, so a
// request it has no room for is rejected without being indexed there, and an admitted one
// is not admitted a second time by the post-routing check.
func Test_selectTargetPod_SingleCandidateAdmitsBeforePostRouteUpdate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		admit bool
	}{
		{name: "rejected", admit: false},
		{name: "admitted", admit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := podWithReplicaInflight("a", 1)
			mockCache := &MockCache{}
			mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0}, nil)
			mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1)).Return(tc.admit, tc.admit, nil).Once()
			router := &postRouteFunc{routeFunc: func(*types.RoutingContext, types.PodList) (string, error) {
				t.Fatal("the single-candidate fast path must not call Route")
				return "", nil
			}}
			s := &Server{cache: mockCache, routerManager: prefixCacheManager(router)}

			routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", "", "r1", "")
			applyConfigProfile(routingCtx, []*v1.Pod{pod})
			_, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: []*v1.Pod{pod}}, "")
			if !tc.admit {
				require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
				assert.Empty(t, router.updated, "a rejected request must not reach PostRouteUpdate")
			} else {
				require.NoError(t, err)
				assert.Equal(t, []string{"a"}, router.updated)
				assert.True(t, routingCtx.ReplicaInflightAdmitted)
				assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
			}
			mockCache.AssertExpectations(t)
		})
	}
}

type seededDecisionRouter struct {
	t     *testing.T
	err   error
	seeds int
}

func (r *seededDecisionRouter) CandidateScores(ctx *types.RoutingContext, pods types.PodList) ([]float64, []bool, error) {
	r.seeds++
	assert.Nil(r.t, ctx.SeededPrefixMatch(), "a retry must not reuse the previous attempt's matches")
	ctx.SetSeededPrefixMatch(&types.SeededPrefixMatch{Model: "this decision"})
	return make([]float64, pods.Len()), make([]bool, pods.Len()), nil
}

func (r *seededDecisionRouter) ScoreAll(_ *types.RoutingContext, pods types.PodList) ([]float64, []bool, error) {
	return make([]float64, pods.Len()), make([]bool, pods.Len()), nil
}

func (r *seededDecisionRouter) Polarity() types.Polarity { return types.PolarityMost }

func (r *seededDecisionRouter) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	require.NotNil(r.t, ctx.SeededPrefixMatch(), "seeding results remain available during routing")
	assert.Equal(r.t, "this decision", ctx.SeededPrefixMatch().Model)
	if r.err != nil {
		return "", r.err
	}
	ctx.SetTargetPod(pods.All()[0])
	return ctx.TargetAddress(), nil
}

func TestSelectTargetPodClearsSeededPrefixMatch(t *testing.T) {
	pods := make([]*v1.Pod, 4)
	for i := range pods {
		pods[i] = &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: string(rune('a' + i)), Namespace: "ns"},
			Status: v1.PodStatus{PodIP: "10.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}}
	}
	store := cache.NewWithPodsForTest(pods, "model")
	t.Cleanup(store.Close)
	router := &seededDecisionRouter{t: t}
	rm := routing.NewRouterManager()
	rm.RegisterProvider(routing.RouterLoadBalance, func(*types.RoutingContext) (types.Router, error) { return router, nil })
	s := &Server{cache: store, routerManager: rm}
	ctx := types.NewRoutingContext(context.Background(), routing.RouterLoadBalance, "model", "prompt", "retry", "")
	defer ctx.Delete()
	zero, two := 0, 2
	ctx.ConfigProfile = &types.ResolvedConfigProfile{Routing: &types.RoutingConfig{
		Candidate: &types.CandidateProfileConfig{K: &two},
		AutoBlend: &types.AutoBlendProfileConfig{LoadBalanceWeight: &zero, LeastRequestWeight: &zero},
	}}
	for _, routeErr := range []error{nil, errors.New("routing failed")} {
		router.err = routeErr
		ctx.SetSeededPrefixMatch(&types.SeededPrefixMatch{Model: "previous decision"})
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		if routeErr == nil {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, routeErr)
		}
		assert.Nil(t, ctx.SeededPrefixMatch(), "results are released on success and failure")
	}
	assert.Equal(t, 2, router.seeds)
	ctx.SetSeededPrefixMatch(&types.SeededPrefixMatch{Model: "previous decision"})
	_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{}, "")
	require.Error(t, err)
	assert.Nil(t, ctx.SeededPrefixMatch(), "early returns also release results")
}

// The gate reads running counts after seeding. This optional fault injection
// models a future caller resetting tokens between seeding and final scoring.
type prefixMatchGateCache struct {
	cache.Cache
	beforeCounts func()
}

func (c *prefixMatchGateCache) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	if c.beforeCounts != nil {
		before := c.beforeCounts
		c.beforeCounts = nil
		before()
	}
	return c.Cache.GetPodsRunningRequests(pods)
}

func prefixMatchOperations(t *testing.T, model string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	counts := make(map[string]float64)
	for _, family := range families {
		if family.GetName() != "aibrix_prefix_cache_match_operations_total" {
			continue
		}
		for _, metric := range family.Metric {
			var metricModel, result string
			for _, label := range metric.Label {
				switch label.GetName() {
				case "model":
					metricModel = label.GetValue()
				case "result":
					result = label.GetValue()
				}
			}
			if metricModel == model {
				counts[result] += metric.GetCounter().GetValue()
			}
		}
	}
	return counts
}

// Use the real gateway, candidate selector, composite router, prefix index and
// PostRouteUpdate. An all-miss first decision also proves that successful
// admission still credits the selected pod while retaining the zero matches.
func TestSelectTargetPodReusesPrefixMatchesThroughRealPipeline(t *testing.T) {
	for _, kvSync := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			algorithm  types.RoutingAlgorithm
			k          int
			invalidate bool
			lookups    float64
			reuses     float64
			rounds     int
		}{
			{"blend", "prefix-cache:1,least-request:1", 2, false, 1, 2, 2},
			{"tokens-reset", "prefix-cache:1,least-request:1", 2, true, 3, 0, 1},
			// K=1 ranks no slot, so the stage does not look the prefix up; the one lookup is
			// the post-route update's own, with nothing to reuse.
			{"single-candidate", "prefix-cache:1,least-request:1", 1, false, 1, 0, 1},
			{"disabled", "prefix-cache:1,least-request:1", 0, false, 2, 0, 1},
			{"standalone", routing.RouterPrefixCache, 2, false, 1, 1, 1},
		} {
			t.Run(fmt.Sprintf("kvSync=%v/%s", kvSync, tc.name), func(t *testing.T) {
				t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "false")
				t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, strconv.FormatBool(kvSync))
				model := strings.ReplaceAll(t.Name(), "/", "-")
				pods := make([]*v1.Pod, 8)
				for i := range pods {
					pods[i] = &v1.Pod{
						ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: fmt.Sprintf("seeded-%d", i)},
						Status: v1.PodStatus{PodIP: fmt.Sprintf("10.0.0.%d", i+1),
							Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
					}
				}
				store := cache.NewWithPodsForTest(pods, model)
				t.Cleanup(store.Close)
				c := &prefixMatchGateCache{Cache: store}
				index := prefixcacheindexer.NewPrefixHashTable()
				prefix, err := prefixcache.NewPrefixCacheRouterWithOptions(c, index)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, prefix.(interface{ Cleanup() error }).Cleanup()) })
				manager := routing.NewRouterManager()
				manager.RegisterProvider(routing.RouterPrefixCache, func(*types.RoutingContext) (types.Router, error) { return prefix, nil })
				manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
					return least.NewLeastRequestTopKRouterWithCache(c), nil
				})
				manager.Init()
				s := &Server{cache: c, routerManager: manager}
				prompt := strings.Repeat("shared conversation ", 64)
				tokens, err := tokenizer.NewCharacterTokenizer().TokenizeInputText(prompt)
				require.NoError(t, err)
				for round := 0; round < tc.rounds; round++ {
					ctx := types.NewRoutingContext(context.Background(), tc.algorithm, model, prompt, fmt.Sprintf("decision-%d", round), "")
					// Pre-cached tokens exercise both indexes without a remote tokenizer service.
					ctx.SetPrefixTokens(tokens)
					zero, k := 0, tc.k
					ctx.ConfigProfile = &types.ResolvedConfigProfile{Routing: &types.RoutingConfig{
						Candidate: &types.CandidateProfileConfig{K: &k},
						AutoBlend: &types.AutoBlendProfileConfig{LoadBalanceWeight: &zero, LeastRequestWeight: &zero},
					}}
					if tc.invalidate {
						c.beforeCounts = func() { ctx.SetPrefixTokens(append([]byte(nil), tokens...)) }
					}
					before := prefixMatchOperations(t, model)
					_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
					require.NoError(t, err)
					require.NotNil(t, ctx.TargetPod())
					require.Nil(t, ctx.SeededPrefixMatch(), "the gateway releases each decision's retained result")
					after := prefixMatchOperations(t, model)
					var lookups float64
					for result, count := range after {
						if result != "reuse" {
							lookups += count - before[result]
						}
					}
					require.Equal(t, tc.lookups, lookups, "round %d: real index queries, including fallback", round)
					require.Equal(t, tc.reuses, after["reuse"]-before["reuse"], "round %d: scoring/post-update reuse", round)
					ready := map[string]struct{}{utils.GeneratePodKey(ctx.TargetPod().Namespace, ctx.TargetPod().Name): {}}
					var matched map[string]int
					if kvSync {
						matched, _ = syncindexer.GetSharedSyncPrefixHashTable().MatchPrefix(model, -1, tokens, ready)
					} else {
						matched, _ = index.MatchPrefix(tokens, model, ready)
					}
					require.Equal(t, 100, matched[utils.GeneratePodKey(ctx.TargetPod().Namespace, ctx.TargetPod().Name)], "post-route credit must reach the real index")
					ctx.Delete()
				}
			})
		}
	}
}

// TestSelectTargetPod_PrefixCacheSnapshotReuseGuard verifies that:
//  1. With empty external-filter and no encoders, selectTargetPod passes the
//     routable *utils.PodArray snapshot into SelectCandidatesFromPodList so
//     prefix-cache FindCandidates reuses KeySet/ByKey across requests.
//  2. With a non-empty external-filter, it falls back cleanly so excluded
//     prefix holders are never selected or leaked into SeededPrefixMatch.
//  3. With encoder pods present, it reuses a serving-only snapshot so encoder pods are
//     excluded from candidate lookup and never selected.
//  4. Concurrent -race execution preserves the shared snapshot order and
//     KeySet/ByKey integrity.
func TestSelectTargetPod_PrefixCacheSnapshotReuseGuard(t *testing.T) {
	raw := json.RawMessage(`{"candidate":{"k":8}}`)
	profile := &types.ResolvedConfigProfile{
		RoutingConfig: raw,
		Routing:       configprofiles.ParseRoutingConfig(raw),
	}
	prompt := strings.Repeat("shared prefix routing prompt ", 32)

	t.Run("reuses routable snapshot when unfiltered and zero encoders", func(t *testing.T) {
		// Need > 2*4*K = 64 pods so candidateScout invokes FindCandidates.
		pods := makeRoutableSnapshotPods(80, map[string]string{"tier": "gpu"})
		store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		podsArr, err := store.ListPodsByModel("m")
		require.NoError(t, err)
		arr := podsArr.(*utils.PodArray)
		wantOrder := slices.Clone(arr.All())

		// Seed prefix onto one pod via a normal routing decision.
		seedCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, "seed", "")
		seedCtx.ConfigProfile = profile
		seedAddr, err := s.selectTargetPod(context.Background(), seedCtx, arr, "")
		seedCtx.Delete()
		require.NoError(t, err)
		require.NotEmpty(t, seedAddr)

		// Drive concurrent requests under -race; all should succeed and leave snapshot order untouched.
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := 0; w < 6; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := 0; i < 25; i++ {
					ctx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, fmt.Sprintf("r-%d-%d", id, i), "")
					ctx.ConfigProfile = profile
					addr, err := s.selectTargetPod(context.Background(), ctx, arr, "")
					ctx.Delete()
					if err != nil || addr == "" {
						t.Errorf("selectTargetPod failed: addr=%q err=%v", addr, err)
						return
					}
				}
			}(w)
		}
		close(start)
		wg.Wait()

		assert.True(t, slices.Equal(arr.All(), wantOrder), "shared snapshot order was mutated")
		assert.Equal(t, 80, len(arr.Routable().KeySet()), "routable snapshot KeySet should cover all ready pods")
	})

	t.Run("external-filter falls back cleanly and never routes to filtered-out prefix holder", func(t *testing.T) {
		pods := makeRoutableSnapshotPods(80, map[string]string{"pool": "b"})
		// Mark pods[0..9] as pool=a and seed the prefix on pods[0] (pool=a).
		for i := 0; i < 10; i++ {
			pods[i].Labels["pool"] = "a"
		}
		store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		podsArr, err := store.ListPodsByModel("m")
		require.NoError(t, err)
		arr := podsArr.(*utils.PodArray)

		// Route with pool=a to seed prefix onto a pool=a pod.
		seedCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, "seed-a", "")
		seedCtx.ConfigProfile = profile
		poolAAddr, err := s.selectTargetPod(context.Background(), seedCtx, arr, "pool=a")
		seedCtx.Delete()
		require.NoError(t, err)

		poolAAddrs := make(map[string]struct{}, 10)
		for i := 0; i < 10; i++ {
			poolAAddrs[pods[i].Status.PodIP+":8000"] = struct{}{}
		}
		require.Contains(t, poolAAddrs, poolAAddr)

		// Now route with pool=b (> 64 pods, so candidateScout runs FindCandidates).
		// Must never reuse the full snapshot or select the pool=a holder.
		for i := 0; i < 20; i++ {
			ctx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, fmt.Sprintf("req-b-%d", i), "")
			ctx.ConfigProfile = profile
			addr, err := s.selectTargetPod(context.Background(), ctx, arr, "pool=b")
			ctx.Delete()
			require.NoError(t, err)
			assert.NotContains(t, poolAAddrs, addr, "filtered-out pool=a prefix holder must not be routed to")
		}
	})

	t.Run("mixed fleet excludes encoders from the serving snapshot", func(t *testing.T) {
		pods := makeRoutableSnapshotPods(80, nil)
		encoderAddrs := make(map[string]struct{}, 5)
		for i := 0; i < 5; i++ {
			pods[i].Labels[pd.RoleLabel] = encode.Role
			encoderAddrs[pods[i].Status.PodIP+":8000"] = struct{}{}
		}
		store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		podsArr, err := store.ListPodsByModel("m")
		require.NoError(t, err)
		arr := podsArr.(*utils.PodArray)

		// Seed the prefix directly onto an encoder pod (pods[0]) so that a
		// regression reusing routableSnapshot despite SplitEncoders would have
		// FindCandidates return pods[0] and route to an encoder.
		seedCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, "seed-enc", "")
		router, err := rm.Select(seedCtx)
		require.NoError(t, err)
		updater, ok := router.(types.PostRouteUpdater)
		require.True(t, ok, "prefix-cache router should implement PostRouteUpdater")
		require.NoError(t, updater.PostRouteUpdate(seedCtx, arr, pods[0]))
		seedCtx.Delete()

		for i := 0; i < 20; i++ {
			ctx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, fmt.Sprintf("enc-%d", i), "")
			ctx.ConfigProfile = profile
			addr, err := s.selectTargetPod(context.Background(), ctx, arr, "")
			ctx.Delete()
			require.NoError(t, err)
			assert.NotContains(t, encoderAddrs, addr, "encoder pod must never be routed to")
		}
	})
}

// snapshotSpyRouter records the pod list the candidate stage looks up holders in.
type snapshotSpyRouter struct {
	estimateRouter
	seen []types.PodList
}

func (r *snapshotSpyRouter) FindCandidates(_ *types.RoutingContext, pods types.PodList, _ int) []*v1.Pod {
	r.seen = append(r.seen, pods)
	return nil
}

// In a mixed fleet, unfiltered requests must share the snapshot's cached serving
// subset, since a per-request copy rebuilds its key indexes. A selector must get
// its own list, still without encoders.
func TestSelectTargetPod_MixedFleetReusesServingSnapshot(t *testing.T) {
	// Each list needs more than 2*4*K = 16 serving pods for the stage to call FindCandidates.
	pods := makeRoutableSnapshotPods(40, map[string]string{"pool": "b"})
	var wantFiltered []*v1.Pod
	for i, pod := range pods {
		if i < 10 {
			pod.Labels["pool"] = "a"
		}
		if i%5 == 0 {
			pod.Labels[pd.RoleLabel] = encode.Role
		} else if i >= 10 {
			wantFiltered = append(wantFiltered, pod)
		}
	}
	store := cache.NewWithPodsForTest(pods, "m")
	t.Cleanup(store.Close)
	router := &snapshotSpyRouter{estimateRouter: estimateRouter{
		route: func(ctx *types.RoutingContext, pods types.PodList) (string, error) {
			ctx.SetTargetPod(pods.All()[0])
			return ctx.TargetAddress(), nil
		},
	}}
	rm := routing.NewRouterManager()
	rm.RegisterProvider(routing.RouterLoadBalance, func(*types.RoutingContext) (types.Router, error) { return router, nil })
	s := &Server{cache: store, routerManager: rm}
	arr := &utils.PodArray{Pods: pods}

	zero, two := 0, 2
	profile := &types.ResolvedConfigProfile{Routing: &types.RoutingConfig{
		Candidate: &types.CandidateProfileConfig{K: &two},
		AutoBlend: &types.AutoBlendProfileConfig{LoadBalanceWeight: &zero, LeastRequestWeight: &zero},
	}}
	lookupList := func(selector string) *utils.PodArray {
		t.Helper()
		router.seen = nil
		ctx := types.NewRoutingContext(context.Background(), routing.RouterLoadBalance, "m", "prompt", "r", "")
		defer ctx.Delete()
		ctx.ConfigProfile = profile
		_, err := s.selectTargetPod(context.Background(), ctx, arr, selector)
		require.NoError(t, err)
		require.Len(t, router.seen, 1, "the candidate stage must look up holders once")
		list, ok := router.seen[0].(*utils.PodArray)
		require.True(t, ok)
		return list
	}

	serving, encoders := arr.Routable().ServingAndEncoders()
	require.Len(t, encoders, 8)
	require.Equal(t, 32, serving.Len())

	assert.True(t, lookupList("") == serving, "an unfiltered request must use the cached serving snapshot")
	filtered := lookupList("pool=b")
	assert.False(t, filtered == serving, "a selector must not use the full serving snapshot")
	assert.True(t, slices.Equal(wantFiltered, filtered.All()), "a selector must keep only its own serving pods")
	assert.True(t, lookupList("") == serving, "a filtered request must not replace the cached snapshot")
}

func makeRoutableSnapshotPods(n int, extraLabels map[string]string) []*v1.Pod {
	pods := make([]*v1.Pod, n)
	for i := range pods {
		lbls := map[string]string{
			constants.ModelLabelPort: "8000",
		}
		for k, v := range extraLabels {
			lbls[k] = v
		}
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("pod-%03d", i),
				Namespace: "ns",
				Labels:    lbls,
			},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	return pods
}

type customPodList struct {
	pods []*v1.Pod
}

func (c *customPodList) Len() int                          { return len(c.pods) }
func (c *customPodList) All() []*v1.Pod                    { return c.pods }
func (c *customPodList) ListByIndex(string) []*v1.Pod      { return c.pods }
func (c *customPodList) Indexes() []string                 { return nil }
func (c *customPodList) ListPortsForPod() map[string][]int { return nil }

func TestApplyConfigProfileFromPodList_UsesCachedRoutableCount(t *testing.T) {
	// Place the config annotation only on an unready pod to verify
	// ResolveModelConfigFrom still inspects podsArr.All(), while
	// requestsPerSecondPerReplica counts only routable pods.
	unreadyAnnotated := podWithReplicaRPS("unready-cfg", 5)
	unreadyAnnotated.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}

	readyA := makeRoutableSnapshotPods(1, nil)[0]
	readyA.Name = "ready-a"
	readyB := makeRoutableSnapshotPods(1, nil)[0]
	readyB.Name = "ready-b"

	arr := &utils.PodArray{Pods: []*v1.Pod{unreadyAnnotated, readyA, readyB}}
	routingCtx := &types.RoutingContext{Model: "m", RequestID: "req-1"}

	applyConfigProfileFromPodList(routingCtx, arr)
	require.NotNil(t, routingCtx.ConfigProfile)
	// 5 rps/replica * 2 routable pods = 10 rps (1s window), not 15.
	assert.Equal(t, int64(10), routingCtx.ConfigProfile.RequestsPerSecond)
	assert.Equal(t, int64(1), routingCtx.ConfigProfile.RateWindowSeconds)
	assert.Equal(t, string(routing.RouterLeastRequest), routingCtx.ConfigProfile.RoutingStrategy)

	// Warmed *PodArray countRoutablePodsFromList allocates nothing.
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if got := countRoutablePodsFromList(arr); got != 2 {
			t.Fatalf("countRoutablePodsFromList = %d, want 2", got)
		}
	}))

	// Non-*PodArray PodList falls back to CountRoutablePods and matches.
	fallbackCtx := &types.RoutingContext{Model: "m", RequestID: "req-2"}
	applyConfigProfileFromPodList(fallbackCtx, &customPodList{pods: arr.Pods})
	require.NotNil(t, fallbackCtx.ConfigProfile)
	assert.Equal(t, int64(10), fallbackCtx.ConfigProfile.RequestsPerSecond)
	assert.Equal(t, int64(1), fallbackCtx.ConfigProfile.RateWindowSeconds)

	// Nil PodList is a clean no-op.
	nilCtx := &types.RoutingContext{Model: "m", RequestID: "req-3"}
	applyConfigProfileFromPodList(nilCtx, nil)
	assert.Nil(t, nilCtx.ConfigProfile)
}

func TestValidateModelAvailability_UsesPodArrayRoutable(t *testing.T) {
	unready := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "u-0", Namespace: "ns"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}},
	}
	storeUnready := cache.InitWithPods(cache.New(nil, nil, nil), []*v1.Pod{unready}, "m-unready")
	sUnready := &Server{cache: storeUnready}
	podsArr, errRes := sUnready.validateModelAvailability("req-u", "m-unready")
	assert.Nil(t, podsArr)
	assert.NotNil(t, errRes)

	ready := makeRoutableSnapshotPods(2, nil)
	storeReady := cache.InitWithPods(cache.New(nil, nil, nil), append(ready, unready), "m-ready")
	sReady := &Server{cache: storeReady}
	podsArr, errRes = sReady.validateModelAvailability("req-r", "m-ready")
	require.Nil(t, errRes)
	require.NotNil(t, podsArr)
	arr, ok := podsArr.(*utils.PodArray)
	require.True(t, ok)
	assert.Equal(t, 2, arr.Routable().Len())
}

// TestSelectTargetPod_ReadsRunningRequestsOnce routes one request per strategy over n ready
// pods against a Redis protocol server and counts the commands the routing path sends. The
// inflight filter, the load-imbalance gate, the strategy and its auto-blend all read the same
// pods' running counts; one routing decision must read them from Redis once (n HGETALLs plus
// the live-gateways read), not once per reader.
func TestSelectTargetPod_ReadsRunningRequestsOnce(t *testing.T) {
	const n = 100
	mr := miniredis.RunT(t)
	reads := &fleetReadCounter{}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())

	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%03d", i), Namespace: "ns"},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	store := cache.InitWithPods(cache.New(client, nil, nil), pods, "m")
	t.Cleanup(store.Close)
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	s := &Server{cache: store, routerManager: rm}

	// One fleet read is n HGETALLs and one ZRANGEBYSCORE of the live gateways, in one pipeline.
	const oneRead = n + 1
	strategies := []types.RoutingAlgorithm{
		least.RouterLeastRequest,
		routing.RouterLoadBalance,
		routing.RouterThroughput,
		least.RouterLeastLatency,
		least.RouterLeastKvCache,
		prefixcache.RouterPrefixCache,
		routing.RouterPowerOfTwo,
		routing.RouterRandom,
	}
	// Opt out of the default candidate stage (K=64) so every strategy reads the full 100-pod fleet once.
	noCandidateRaw := json.RawMessage(`{"candidate":{"k":0}}`)
	noCandidateRouting := configprofiles.ParseRoutingConfig(noCandidateRaw)
	for _, inflight := range []int64{0, 1000} {
		for _, strategy := range strategies {
			t.Run(fmt.Sprintf("%s/inflight=%d", strategy, inflight), func(t *testing.T) {
				ctx := types.NewRoutingContext(context.Background(), strategy, "m", "hello world", fmt.Sprintf("req-%s-%d", strategy, inflight), "")
				t.Cleanup(ctx.Delete)
				ctx.ConfigProfile = &types.ResolvedConfigProfile{
					RequestsInflight: inflight,
					RoutingConfig:    noCandidateRaw,
					Routing:          noCandidateRouting,
				}
				before, readsBefore := mr.CommandCount(), reads.count.Load()
				addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
				require.NoError(t, err)
				require.NotEmpty(t, addr)
				sent := mr.CommandCount() - before
				t.Logf("%d Redis commands for one request over %d pods", sent, n)
				// Every read of running-request counts, of the fleet or of any subset (e.g.
				// power-of-two's two pods), sends one ZRANGEBYSCORE of the live gateways.
				assert.EqualValues(t, 1, reads.count.Load()-readsBefore, "one read of running-request counts per decision")
				// A few commands besides the read are allowed (e.g. the admission under an
				// inflight cap); a second fleet read is not.
				assert.GreaterOrEqual(t, sent, oneRead, "the ready pods are read")
				assert.Less(t, sent, oneRead+n/2, "the ready pods are read once, not once per reader")

				// The decision's counts end with it: a read after selectTargetPod is live.
				readsBefore = reads.count.Load()
				_, err = ctx.RunningRequests(pods[:2], store.GetPodsRunningRequests)
				require.NoError(t, err)
				assert.EqualValues(t, 1, reads.count.Load()-readsBefore, "a read after the decision goes to Redis")
			})
		}
	}
}

// TestSelectTargetPod_PDReadsRunningRequestsOnce verifies that PD routing
// shares the per-decision RoutingContext.RunningRequests snapshot with
// narrowToInflightCapacity, sending one Redis read (ZRANGEBYSCORE + HGETALL
// pipeline) per routing decision rather than reading the decode pods a second
// time inside pdRouter.
func TestSelectTargetPod_PDReadsRunningRequestsOnce(t *testing.T) {
	const half = 50
	mr := miniredis.RunT(t)
	reads := &fleetReadCounter{}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())

	prefillServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(prefillServer.Close)
	u, err := url.Parse(prefillServer.URL)
	require.NoError(t, err)
	host, port := u.Hostname(), u.Port()

	pods := make([]*v1.Pod, 0, half*2)
	for i := 0; i < half; i++ {
		rs := fmt.Sprintf("rs-%d", i/5)
		pods = append(pods, &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("prefill-%02d", i),
				Namespace: "ns",
				Labels: map[string]string{
					pdrouter.LLMEngineIdentifier: pdrouter.VLLMEngine,
					pdrouter.PDRoleIdentifier:    pdrouter.PDRolePrefill,
					pdrouter.PDRoleSetIdentifier: rs,
					constants.ModelLabelPort:     port,
				},
			},
			Status: v1.PodStatus{
				PodIP:      host,
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		})
		pods = append(pods, &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("decode-%02d", i),
				Namespace: "ns",
				Labels: map[string]string{
					pdrouter.LLMEngineIdentifier: pdrouter.VLLMEngine,
					pdrouter.PDRoleIdentifier:    pdrouter.PDRoleDecode,
					pdrouter.PDRoleSetIdentifier: rs,
					constants.ModelLabelPort:     port,
				},
			},
			Status: v1.PodStatus{
				PodIP:      host,
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		})
	}
	store := cache.InitWithPods(cache.New(client, nil, nil), pods, "pd-m")
	t.Cleanup(store.Close)
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	s := &Server{cache: store, routerManager: rm}

	for _, inflight := range []int64{0, 1000} {
		t.Run(fmt.Sprintf("pd/inflight=%d", inflight), func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, "pd-m", "hello world", fmt.Sprintf("req-pd-%d", inflight), "user")
			t.Cleanup(ctx.Delete)
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"pd-m","messages":[{"role":"user","content":"hello world"}],"stream":true}`)
			ctx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: inflight}

			before, readsBefore := mr.CommandCount(), reads.count.Load()
			addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			require.NotEmpty(t, addr)
			sent := mr.CommandCount() - before
			t.Logf("pd inflight=%d: %d Redis commands, %d fleet reads over %dP+%dD pods", inflight, sent, reads.count.Load()-readsBefore, half, half)

			assert.EqualValues(t, 1, reads.count.Load()-readsBefore, "PD routing must send one running-requests read per decision")
			if inflight == 0 {
				// Decode pods only (50 HGETALLs + 1 ZRANGEBYSCORE).
				assert.GreaterOrEqual(t, sent, half+1)
				assert.Less(t, sent, half+20)
			} else {
				// One read of decode pods only (50 HGETALLs + 1 ZRANGEBYSCORE) plus admission:
				// prefill pods are excluded from the inflight Redis check (#3619) and pdRouter
				// reuses the decode snapshot instead of reading decode pods a second time.
				assert.GreaterOrEqual(t, sent, half+1)
				assert.Less(t, sent, half+25)
			}

			// The snapshot ends with selectTargetPod: a subsequent read goes live to Redis.
			readsBefore = reads.count.Load()
			_, err = ctx.RunningRequests(pods[:2], store.GetPodsRunningRequests)
			require.NoError(t, err)
			assert.EqualValues(t, 1, reads.count.Load()-readsBefore, "a read after the decision goes to Redis")
		})
	}

	// Under token_load + requestsInflight, narrowPDToInflightCapacity populates the
	// decision-level running-requests snapshot for decode pods only (50 aibrix:rrq:*
	// HGETALLs, skipping prefill pods per #3619), and PD's decodeRunningRequests
	// reuses those cached counts, issuing only a ledger-only read (50 aibrix:dtl:*
	// HGETALLs, 0 duplicate aibrix:rrq:* reads). ZRANGEBYSCORE stays at 2 (one for
	// inflight, one for the ledger read to filter live gateways), keeping
	// gateway_inflight.go and pkg/types decoupled from PD/Redis internals.
	for _, inflight := range []int64{0, 1000} {
		t.Run(fmt.Sprintf("pd/token_load/inflight=%d", inflight), func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, "pd-m", "hello world", fmt.Sprintf("req-pd-token-load-%d", inflight), "user")
			t.Cleanup(ctx.Delete)
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"pd-m","messages":[{"role":"user","content":"hello world"}],"stream":true}`)
			raw := json.RawMessage(`{"decodeScorePolicy":"token_load"}`)
			ctx.ConfigProfile = &types.ResolvedConfigProfile{
				RequestsInflight: inflight,
				RoutingConfig:    raw,
				Routing:          configprofiles.ParseRoutingConfig(raw),
			}

			before := mr.CommandCount()
			readsBefore := reads.count.Load()
			rrqBefore := reads.rrqHGetAlls.Load()
			dtlBefore := reads.ledgerHGetAlls.Load()

			addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			require.NotEmpty(t, addr)

			sent := mr.CommandCount() - before
			zrangeSent := reads.count.Load() - readsBefore
			rrqSent := reads.rrqHGetAlls.Load() - rrqBefore
			dtlSent := reads.ledgerHGetAlls.Load() - dtlBefore
			t.Logf("pd token_load inflight=%d: %d Redis commands, %d ZRANGEBYSCORE, %d rrq HGETALLs, %d dtl HGETALLs over %dP+%dD pods",
				inflight, sent, zrangeSent, rrqSent, dtlSent, half, half)

			if inflight == 0 {
				// Without a snapshot, token_load reads running counts and decode ledgers together in one round trip.
				assert.EqualValues(t, 1, zrangeSent, "token_load without inflight must use one combined Redis pipeline")
				assert.EqualValues(t, half, rrqSent, "token_load without inflight reads rrq only for decode pods")
				assert.EqualValues(t, half, dtlSent, "token_load without inflight reads dtl only for decode pods")
			} else {
				// With inflight enabled, narrowPDToInflightCapacity reads rrq once for the 50 decode pods only;
				// PD reuses that snapshot and reads only the 50 decode-ledger hashes (no prefill or duplicate rrq HGETALLs).
				assert.EqualValues(t, 2, zrangeSent, "token_load + requestsInflight sends inflight + ledger-only pipelines")
				assert.EqualValues(t, half, rrqSent, "token_load + requestsInflight reads aibrix:rrq:* only for decode pods")
				assert.EqualValues(t, half, dtlSent, "token_load + requestsInflight reads aibrix:dtl:* only for decode pods")
				assert.GreaterOrEqual(t, sent, half*2+2)
				assert.Less(t, sent, half*2+30)
			}
		})
	}
}

// fleetReadCounter counts ZRANGEBYSCORE and per-prefix HGETALL commands on
// connections opened by the copied dialer, including those owned by the store's
// derived Redis clients.
type fleetReadCounter struct {
	count          atomic.Int64
	rrqHGetAlls    atomic.Int64
	ledgerHGetAlls atomic.Int64
}

func (c *fleetReadCounter) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &fleetReadConn{Conn: conn, reads: c}, nil
}

type fleetReadConn struct {
	net.Conn
	reads   *fleetReadCounter
	pending []byte
}

func (c *fleetReadConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.pending = append(c.pending, p[:n]...)
	// A command may span socket writes; retain incomplete RESP frames.
	for len(c.pending) > 0 {
		input := bytes.NewReader(c.pending)
		reader := bufio.NewReader(input)
		command, parseErr := readRESPCommand(reader)
		if parseErr != nil {
			break
		}
		consumed := len(c.pending) - input.Len() - reader.Buffered()
		c.pending = c.pending[consumed:]
		if len(command) == 0 {
			continue
		}
		switch {
		case strings.EqualFold(command[0], "zrangebyscore"):
			c.reads.count.Add(1)
		case strings.EqualFold(command[0], "hgetall") && len(command) > 1:
			switch {
			case strings.HasPrefix(command[1], "aibrix:rrq:"):
				c.reads.rrqHGetAlls.Add(1)
			case strings.HasPrefix(command[1], "aibrix:dtl:"):
				c.reads.ledgerHGetAlls.Add(1)
			}
		}
	}
	return n, err
}

// readRESPCommand reads one RESP array of bulk strings, which is how a client
// sends a command. Inline commands are not supported: go-redis never sends them.
func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimRight(header, "\r\n")
	if !strings.HasPrefix(header, "*") {
		return nil, fmt.Errorf("unsupported RESP frame %q", header)
	}
	count, err := strconv.Atoi(strings.TrimPrefix(header, "*"))
	if err != nil {
		return nil, err
	}

	command := make([]string, 0, count)
	for i := 0; i < count; i++ {
		sizeLine, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimRight(strings.TrimPrefix(sizeLine, "$"), "\r\n"))
		if err != nil {
			return nil, err
		}
		payload := make([]byte, size+2) // +2 for the trailing CRLF
		if _, err := io.ReadFull(reader, payload); err != nil {
			return nil, err
		}
		command = append(command, string(payload[:size]))
	}
	return command, nil
}
