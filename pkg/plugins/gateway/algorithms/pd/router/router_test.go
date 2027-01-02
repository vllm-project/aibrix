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

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/internal/routingtest"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/prefill"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/selector"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/prefixcache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestMain installs the PD and prefix-cache halves of the process default table, the way the
// routing algorithm package does at startup, so a request without a profile reads the
// environment-derived knobs instead of zeros. The PD prefill scorer reads the prefix-cache
// standard-deviation factor, which is why the prefix-cache half is needed too.
func TestMain(m *testing.M) {
	types.SetDefaultRoutingOverrides(&types.RoutingOverrides{
		PrefixCache: prefixcache.PrefixCacheEnvOverrides(),
		PD:          EnvOverrides(),
	})
	os.Exit(m.Run())
}

// The fixtures live in internal/routingtest so the tests of the other routing packages can use
// them too. These aliases keep the test bodies in this package unchanged.
const testModelName = routingtest.TestModel

var (
	newPod         = routingtest.NewPod
	newMockPodList = routingtest.NewMockPodList
	sameNamedPod   = routingtest.SameNamedPod
)

const testChatCompletionsPath = "/v1/chat/completions"

func TestPDRouter_Route(t *testing.T) {
	tests := []struct {
		name        string
		readyPods   []*v1.Pod
		serverCode  int
		serverResp  string
		llmEngine   string
		expectError bool
		expectMsg   string
	}{
		{
			name: "successful routing with both prefill and decode pods",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}, Name: "prefill-1"}, Status: v1.PodStatus{PodIP: "127.0.0.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
				{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}, Name: "decode-1"}, Status: v1.PodStatus{PodIP: "127.0.0.2",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			},
			serverCode:  http.StatusOK,
			llmEngine:   "vllm",
			expectError: false,
			expectMsg:   "127.0.0.2:8000",
		},
		{
			name: "missing prefill pod",
			readyPods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"role-name": "decode"}, Name: "decode-1"}, Status: v1.PodStatus{PodIP: "127.0.0.2"}},
			},
			serverCode:  http.StatusOK,
			serverResp:  "",
			llmEngine:   "vllm",
			expectError: true,
			expectMsg:   "",
		},
	}

	testTracker := pd.NewPrefillRequestTracker()
	testClient := &http.Client{}
	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: testTracker,
		httpClient:            testClient,
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(testClient, testTracker)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, prefillPort := setupTestServer(t, tt.serverCode, tt.serverResp, tt.llmEngine)
			defer ts.Close()

			// Stamp the dynamic port onto each prefill pod so GetModelPortForPod
			// resolves it instead of falling back to the default 8000.
			for _, pod := range tt.readyPods {
				if pod.Labels[PDRoleIdentifier] == "prefill" {
					if pod.Labels == nil {
						pod.Labels = map[string]string{}
					}
					pod.Labels[constants.ModelLabelPort] = prefillPort
				}
			}

			ctx := types.NewRoutingContext(context.Background(), "test", "model", "message", "test-request", "user")
			ctx.Engine = tt.llmEngine
			ctx.ReqPath = testChatCompletionsPath
			ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"test"}],"stream":true}`)

			result, err := r.Route(ctx, &utils.PodArray{Pods: tt.readyPods})

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectMsg, result)
			}
		})
	}
}

func TestPDRouter_RouteDoesNotEmitAsyncPrefillSuccessBeforeHTTPCompletes(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	prefillPort := listenerPort(t, l)

	releasePrefill := make(chan struct{})
	releasedPrefill := false
	prefillStarted := make(chan struct{})
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(prefillStarted)
		<-releasePrefill
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	ts.Listener = l
	ts.Start()
	defer ts.Close()
	defer func() {
		if !releasedPrefill {
			close(releasePrefill)
		}
	}()

	successCounter, cleanup := metrics.SetupCounterMetricsForTest(
		metrics.GatewayPrefillRequestSuccessTotal,
		[]string{"gateway_pod", "model", "status", "status_code"},
	)
	defer cleanup()

	pods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "prefill-1",
				Labels: map[string]string{
					PDRoleSetIdentifier:      "test",
					PDRoleIdentifier:         "prefill",
					LLMEngineIdentifier:      SGLangEngine,
					constants.ModelLabelPort: prefillPort,
				},
			},
			Status: v1.PodStatus{
				PodIP:      "127.0.0.1",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "decode-1",
				Labels: map[string]string{
					PDRoleSetIdentifier: "test",
					PDRoleIdentifier:    "decode",
					LLMEngineIdentifier: SGLangEngine,
				},
			},
			Status: v1.PodStatus{
				PodIP:      "127.0.0.2",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}

	tracker := pd.NewPrefillRequestTracker()
	client := &http.Client{}
	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            client,
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)

	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	ctx := types.NewRoutingContext(parentCtx, RouterPD, "test-model", "test", "async-prefill-success", "user")
	ctx.Engine = SGLangEngine
	ctx.ReqPath = testChatCompletionsPath
	ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"test"}],"stream":true}`)

	result, err := r.Route(ctx, &utils.PodArray{Pods: pods})

	assert.NoError(t, err)
	assert.Equal(t, "127.0.0.2:8000", result)
	assert.Equal(t, 0.0, testutil.ToFloat64(successCounter.WithLabelValues("", "test-model", pdRoutePrefillRequestSuccess, "200")))

	<-prefillStarted
	// Keep the client connected while the prefill completes successfully.
	// Client cancellation is covered separately and now cancels the HTTP call.
	close(releasePrefill)
	releasedPrefill = true
	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(successCounter.WithLabelValues("", "test-model", pdRoutePrefillRequestSuccess, "200")) == 1.0
	}, time.Second, 10*time.Millisecond)
}

func TestPDRouter_RouteRecordsAsyncPrefillFailureWithoutSuccess(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	prefillPort := listenerPort(t, l)

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("server error"))
	}))
	ts.Listener = l
	ts.Start()
	defer ts.Close()

	failCounter, cleanup := metrics.SetupCounterMetricsForTest(
		metrics.GatewayPrefillRequestFailTotal,
		[]string{"gateway_pod", "model", "status", "status_code"},
	)
	defer cleanup()

	pods := []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "prefill-1",
				Labels: map[string]string{
					PDRoleSetIdentifier:      "test",
					PDRoleIdentifier:         "prefill",
					LLMEngineIdentifier:      SGLangEngine,
					constants.ModelLabelPort: prefillPort,
				},
			},
			Status: v1.PodStatus{
				PodIP:      "127.0.0.1",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "decode-1",
				Labels: map[string]string{
					PDRoleSetIdentifier: "test",
					PDRoleIdentifier:    "decode",
					LLMEngineIdentifier: SGLangEngine,
				},
			},
			Status: v1.PodStatus{
				PodIP:      "127.0.0.2",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}

	tracker := pd.NewPrefillRequestTracker()
	client := &http.Client{}
	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            client,
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)

	ctx := types.NewRoutingContext(context.Background(), RouterPD, "test-model", "test", "async-prefill-fail", "user")
	ctx.Engine = SGLangEngine
	ctx.ReqPath = testChatCompletionsPath
	ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"test"}],"stream":true}`)

	result, err := r.Route(ctx, &utils.PodArray{Pods: pods})

	assert.NoError(t, err)
	assert.Equal(t, "127.0.0.2:8000", result)
	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(failCounter.WithLabelValues("", "test-model", "http_error", "500")) == 1.0
	}, time.Second, 10*time.Millisecond)

	// A failed prefill leg also fires a best-effort abort at the decode pod,
	// from a goroutine that outlives Route and emits a counter sample of its
	// own. Join it before returning, or it races the deferred cleanup above
	// restoring the test counter hook.
	select {
	case <-ctx.PDLeg().AbortDone():
	case <-time.After(30 * time.Second):
		t.Fatal("the decode abort goroutine did not finish")
	}
}

func listenerPort(t *testing.T, l net.Listener) string {
	t.Helper()
	_, port, err := net.SplitHostPort(l.Addr().String())
	assert.NoError(t, err)
	assert.NotEmpty(t, port)
	return port
}

// addRequests seeds the tracker with n in-flight requests for the
// namespace-less test pod podName.
func addRequests(tracker *pd.PrefillRequestTracker, podName string, n int) {
	podKey := utils.GeneratePodKey("", podName)
	for i := 0; i < n; i++ {
		tracker.AddPrefillRequest(podName+"-req-"+strconv.Itoa(i), podKey)
	}
}

// byPodKey rekeys a fixture map from pod name to the pod key of the pod with
// that name in pods. Callers must use unique pod names.
func byPodKey[V any](pods []*v1.Pod, byName map[string]V) map[string]V {
	byKey := make(map[string]V, len(byName))
	for _, pod := range pods {
		if v, ok := byName[pod.Name]; ok {
			byKey[utils.GeneratePodKey(pod.Namespace, pod.Name)] = v
		}
	}
	return byKey
}

func TestEffectiveScorePoliciesFromRoutingConfig(t *testing.T) {
	r := &pdRouter{
		prefillPolicy:      pd.NewLeastRequestPrefillPolicy(),
		decodePolicy:       pd.LoadBalancingDecodePolicy{},
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}
	ctx := &types.RoutingContext{
		RequestID: "req-profile",
		ConfigProfile: &types.ResolvedConfigProfile{
			RoutingConfig: json.RawMessage(`{"prefillScorePolicy":"prefix_cache","decodeScorePolicy":"least_request"}`),
			Routing:       configprofiles.ParseRoutingConfig(json.RawMessage(`{"prefillScorePolicy":"prefix_cache","decodeScorePolicy":"least_request"}`)),
		},
	}
	pre, dec, err := r.effectiveScorePolicies(ctx)
	assert.NoError(t, err)
	assert.Equal(t, pd.PrefillScorePolicyPrefixCache, pre.Name(), "routingConfig should override prefill to prefix_cache")
	assert.Equal(t, pd.DecodePolicyLeastRequest, dec.Name())

	ctxNoProfile := &types.RoutingContext{RequestID: "req-env"}
	pre2, dec2, err2 := r.effectiveScorePolicies(ctxNoProfile)
	assert.NoError(t, err2)
	assert.Equal(t, pd.PrefillScorePolicyLeastRequest, pre2.Name(), "without profile use router env defaults")
	assert.Equal(t, pd.DecodePolicyLoadBalancing, dec2.Name())
}

func TestEffectiveScorePoliciesUnknownDecodeScorePolicy(t *testing.T) {
	r := &pdRouter{
		prefillPolicy: pd.NewLeastRequestPrefillPolicy(),
		decodePolicy:  pd.LoadBalancingDecodePolicy{},
	}
	ctx := &types.RoutingContext{
		RequestID: "req-bad-decode",
		ConfigProfile: &types.ResolvedConfigProfile{
			RoutingConfig: json.RawMessage(`{"decodeScorePolicy":"not_a_real_policy"}`),
			Routing:       configprofiles.ParseRoutingConfig(json.RawMessage(`{"decodeScorePolicy":"not_a_real_policy"}`)),
		},
	}
	_, _, err := r.effectiveScorePolicies(ctx)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown decodeScorePolicy")
}

func scorerListRequest(t *testing.T, requestID, routingConfig string) *types.RoutingContext {
	t.Helper()
	ctx := tokenLoadRequest(t, requestID, 400)
	raw := json.RawMessage(routingConfig)
	ctx.ConfigProfile = &types.ResolvedConfigProfile{RoutingConfig: raw, Routing: configprofiles.ParseRoutingConfig(raw)}
	return ctx
}

func TestPDRouter_ScorerListsFromRoutingConfig(t *testing.T) {
	r, _ := newTokenLoadTestRouter(t, &http.Client{})

	ctx := scorerListRequest(t, "lists", `{"prefillScorePolicy":"least_request:1,prefix_cache:1","decodeScorePolicy":"load_balancing"}`)
	prefillPol, decodePol, err := r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, "least_request:1,prefix_cache:1", prefillPol.Name())
	assert.EqualValues(t, "load_balance", decodePol.Name())

	// A list that does not resolve is handled like any unknown value: prefill
	// keeps the gateway's policy, decode fails the request.
	ctx = scorerListRequest(t, "bad-prefill", `{"prefillScorePolicy":"load_balance,least_request"}`)
	prefillPol, _, err = r.effectiveScorePolicies(ctx)
	require.NoError(t, err)
	assert.Equal(t, r.prefillPolicy.Name(), prefillPol.Name())

	ctx = scorerListRequest(t, "bad-decode", `{"decodeScorePolicy":"token_load,load_balance"}`)
	_, _, err = r.effectiveScorePolicies(ctx)
	assert.Error(t, err)
}

// Scorer lists are opt-in: unset and unrecognised values select the single
// policies.
func TestPDRouter_ScorePoliciesFromEnv(t *testing.T) {
	assert.Equal(t, pd.PrefillScorePolicyPrefixCache, aibrixPrefillScorePolicy)
	assert.Equal(t, pd.ScorePolicyLoadBalancing, aibrixDecodeScorePolicy)

	savedPrefill, savedDecode := aibrixPrefillScorePolicy, aibrixDecodeScorePolicy
	t.Cleanup(func() { aibrixPrefillScorePolicy, aibrixDecodeScorePolicy = savedPrefill, savedDecode })

	for _, tc := range []struct{ prefill, decode, wantPrefill, wantDecode string }{
		{"least_request:1,prefix_cache:2", "load_balance,least_request", "least_request:1,prefix_cache:2", "load_balance:1,least_request:1"},
		{"bogus", "bogus", "prefix_cache", "load_balance"},
		{savedPrefill, "load_balancing", "prefix_cache", "load_balance"},
	} {
		aibrixPrefillScorePolicy, aibrixDecodeScorePolicy = tc.prefill, tc.decode
		r, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), nil)
		require.NoError(t, err)
		assert.Equal(t, tc.wantPrefill, r.(*pdRouter).prefillPolicy.Name(), tc.prefill)
		assert.EqualValues(t, tc.wantDecode, r.(*pdRouter).decodePolicy.Name(), tc.decode)
	}
}

// setupTestServer starts an httptest server on an OS-assigned free port
// (127.0.0.1:0) and returns the server along with that port (as a string).
// Using a dynamic port instead of a hardcoded 127.0.0.1:8000 avoids
// "address already in use" collisions with other packages' tests
// (e.g. pkg/controller/modeladapter) when `go test ./...` runs package
// binaries in parallel. Callers must set the returned port on the prefill
// pod's constants.ModelLabelPort label so GetModelPortForPod resolves it.
func setupTestServer(t *testing.T, code int, resp string, llmEngine string) (*httptest.Server, string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listenerPort(t, l)

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("Failed to read request body: %v", err)
		}

		var completionRequest map[string]any
		if err := sonic.Unmarshal(body, &completionRequest); err != nil {
			assert.NoError(t, err)
		}

		assert.Equal(t, float64(1), completionRequest["max_tokens"])
		// TensorRT-LLM rejects max_completion_tokens; it is omitted from TRT prefill payloads
		if llmEngine != TensorRTLLM {
			assert.Equal(t, float64(1), completionRequest["max_completion_tokens"])
		}
		assert.Equal(t, false, completionRequest["stream"])
		_, exists := completionRequest["stream_options"]
		assert.False(t, exists, "completionRequest should not have 'stream_options' key")

		if llmEngine == SGLangEngine {
			assert.Equal(t, "127.0.0.1", completionRequest["bootstrap_host"])
			assert.Equal(t, float64(8998), completionRequest["bootstrap_port"])
		}

		// Check KV transfer params only for vLLM
		kvParams, hasKV := completionRequest["kv_transfer_params"]
		if llmEngine == VLLMEngine {
			assert.True(t, hasKV, "vLLM should have kv_transfer_params")
			kvMap := kvParams.(map[string]any)
			assert.Equal(t, true, kvMap["do_remote_decode"])
			assert.Equal(t, false, kvMap["do_remote_prefill"])
		} else {
			assert.False(t, hasKV, "non-vLLM engines should not have kv_transfer_params")
		}

		// Check disaggregated_params for TensorRT-LLM prefill requests
		if llmEngine == TensorRTLLM {
			disaggParams, hasDisagg := completionRequest["disaggregated_params"]
			assert.True(t, hasDisagg, "TensorRT-LLM should have disaggregated_params in prefill request")
			if hasDisagg {
				disaggMap := disaggParams.(map[string]any)
				assert.Equal(t, "context_only", disaggMap["request_type"])
			}
		}

		// Check X-Request-Id header is set (should match the request ID from routing context)
		xRequestId := r.Header.Get("X-Request-Id")
		assert.NotEmpty(t, xRequestId, "X-Request-Id header should be set")
		// For most tests it's "test-request", but integration tests use different IDs
		// The vLLM handler adds a per-dispatch suffix.
		valid := xRequestId == "test-request" || xRequestId == "integration-test" ||
			(llmEngine == VLLMEngine && strings.HasPrefix(xRequestId, "test-request-"))
		assert.True(t, valid, "X-Request-Id should be valid request ID: %s", xRequestId)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if resp != "" {
			_, _ = w.Write([]byte(resp))
		} else {
			switch llmEngine {
			case VLLMEngine:
				response := map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{"content": "test response"},
					}},
					"kv_transfer_params": map[string]any{
						"do_remote_decode":  true,
						"do_remote_prefill": false,
						"remote_engine_id":  "test-engine-123",
						"remote_block_ids":  []string{"block1", "block2"},
						"remote_host":       "127.0.0.1", // please use this ip for testing.
						"remote_port":       "8080",
					},
				}
				respBytes, _ := sonic.Marshal(response)
				_, _ = w.Write(respBytes)
			case TensorRTLLM:
				// TRT-LLM prefill response contains disaggregated_params at the top level.
				response := map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{"content": ""},
					}},
					"disaggregated_params": map[string]any{
						"request_type":     "context_only",
						"first_gen_tokens": []int{42},
					},
				}
				respBytes, _ := sonic.Marshal(response)
				_, _ = w.Write(respBytes)
			default:
				// For other engines, return simple success
				respBytes, _ := sonic.Marshal(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "test response"}}}})
				_, _ = w.Write(respBytes)
			}
		}
	}))

	_ = ts.Listener.Close()
	ts.Listener = l
	ts.Start()
	return ts, port
}

// makePDPod creates a minimal pod with PD role labels and optional annotations.
func makePDPod(name, roleset, role string, annotations map[string]string) *v1.Pod {
	return pdPodWithReplica(name, roleset, role, "", annotations)
}

func pdPodWithReplica(name, roleset, role, replicaIndex string, annotations map[string]string) *v1.Pod {
	labels := map[string]string{PDRoleSetIdentifier: roleset, PDRoleIdentifier: role}
	if replicaIndex != "" {
		labels[RoleReplicaIndex] = replicaIndex
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
		},
	}
}

// pdConfigAnnotation returns model.aibrix.ai/config annotation JSON for prompt length bucketing.
func pdConfigAnnotation(minLen, maxLen int, combined bool) string {
	combinedStr := "false"
	if combined {
		combinedStr = "true"
	}
	return `{"defaultProfile":"pd","profiles":{"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":` + strconv.Itoa(minLen) + `,"promptLenBucketMaxLength":` + strconv.Itoa(maxLen) + `,"combined":` + combinedStr + `}}}}`
}

func TestGetDisaggRequestID_CustomEpoch(t *testing.T) {
	id1 := engine.GetDisaggRequestID(0)
	id2 := engine.GetDisaggRequestID(0)
	assert.GreaterOrEqual(t, id1, engine.TRTMinGlobalID)
	assert.GreaterOrEqual(t, id2, engine.TRTMinGlobalID)
	assert.NotEqual(t, id1, id2, "counter should advance")
	id3 := engine.GetDisaggRequestID(42)
	assert.GreaterOrEqual(t, id3, engine.TRTMinGlobalID)
}

func TestValidateTRTMachineIDValue(t *testing.T) {
	maxExclusive := int64(1 << engine.TRTMachineIDBits)
	tests := []struct {
		name    string
		id      int64
		wantErr bool
	}{
		{"zero", 0, false},
		{"mid", 512, false},
		{"max valid", maxExclusive - 1, false},
		{"negative", -1, true},
		{"too large", maxExclusive, true},
		{"overflow bits", maxExclusive + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := engine.ValidateTRTMachineID(tt.id)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestRoute_SGLangDuplicateFieldsRejectsBeforeSelector verifies that an
// SGLang request with duplicate controlled fields is rejected before
// podSelector.Select is called, so no prefix-index or counter state is mutated.
func TestRoute_SGLangDuplicateFieldsRejectsBeforeSelector(t *testing.T) {
	selectorCalled := false
	router := &pdRouter{
		podSelector: selector.NewDefaultSelector(func(_ *types.RoutingContext, _ []*v1.Pod) (*v1.Pod, *v1.Pod, error) {
			selectorCalled = true
			return nil, nil, fmt.Errorf("selector should not have been called")
		}),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
	}

	dupBody := []byte(`{"model":"m","messages":[],"bootstrap_host":"a","bootstrap_host":"b"}`)
	ctx := &types.RoutingContext{
		Engine:  SGLangEngine,
		ReqBody: dupBody,
		Context: context.Background(),
		ReqPath: testChatCompletionsPath,
	}

	_, err := router.Route(ctx, &utils.PodArray{Pods: []*v1.Pod{}})
	assert.Error(t, err)
	assert.False(t, selectorCalled, "podSelector.Select must not be called for invalid SGLang requests")

	var invalidReqErr *engine.InvalidRequestError
	assert.True(t, errors.As(err, &invalidReqErr), "must return *InvalidRequestError")
}

// TestRoute_DuplicateControlledFieldsRejectedForAllEngines verifies that the
// controlled-field validation runs for every engine, before podSelector.Select
// and before any prefill HTTP request: a vLLM/TRT-LLM/unknown-engine body that
// repeats a gateway-written key is rejected with *InvalidRequestError.
func TestRoute_DuplicateControlledFieldsRejectedForAllEngines(t *testing.T) {
	cases := []struct {
		engine string
		body   string
	}{
		{VLLMEngine, `{"model":"m","messages":[],"max_tokens":1,"max_tokens":2}`},
		{VLLMEngine, `{"model":"m","messages":[],"kv_transfer_params":{},"kv_transfer_params":{"remote_host":"x"}}`},
		{VLLMEngine, `{"model":"m","messages":[],"disagg_prefill_resp":{},"disagg_prefill_resp":{}}`},
		{TensorRTLLM, `{"model":"m","messages":[],"disaggregated_params":{},"disaggregated_params":{"request_type":"x"}}`},
		{TensorRTLLM, `{"model":"m","messages":[],"stream":true,"stream":false}`},
		{SGLangEngine, `{"model":"m","messages":[],"bootstrap_host":"a","bootstrap_host":"b"}`},
		{"unknown-engine", `{"model":"m","messages":[],"min_tokens":1,"min_tokens":2}`},
		{VLLMEngine, `null`},
		{VLLMEngine, `[1,2,3]`},
		{TensorRTLLM, `{not json`},
	}
	for _, tc := range cases {
		t.Run(tc.engine+"/"+tc.body, func(t *testing.T) {
			selectorCalled := false
			router := &pdRouter{
				podSelector: selector.NewDefaultSelector(func(_ *types.RoutingContext, _ []*v1.Pod) (*v1.Pod, *v1.Pod, error) {
					selectorCalled = true
					return nil, nil, fmt.Errorf("selector should not have been called")
				}),
				prefillRequestTracker: pd.NewPrefillRequestTracker(),
				pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
			}
			ctx := &types.RoutingContext{
				Engine:  tc.engine,
				ReqBody: []byte(tc.body),
				Context: context.Background(),
				ReqPath: testChatCompletionsPath,
			}

			_, err := router.Route(ctx, &utils.PodArray{Pods: []*v1.Pod{}})
			require.Error(t, err)
			assert.False(t, selectorCalled, "podSelector.Select must not be called for invalid requests")
			var invalidReqErr *engine.InvalidRequestError
			assert.True(t, errors.As(err, &invalidReqErr), "must return *InvalidRequestError, got %T: %v", err, err)
			assert.Equal(t, []byte(tc.body), ctx.ReqBody, "request body must be left untouched")
		})
	}
}

// TestRoute_DuplicateNonControlledFieldAcceptedForVLLM is the positive
// counterpart: a duplicate of a key the gateway never writes still routes.
func TestRoute_DuplicateNonControlledFieldAcceptedForVLLM(t *testing.T) {
	ts, prefillPort := setupTestServer(t, http.StatusOK, "", VLLMEngine)
	defer ts.Close()

	testTracker := pd.NewPrefillRequestTracker()
	testClient := &http.Client{}
	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: testTracker,
		httpClient:            testClient,
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(testClient, testTracker)

	readyPods := []*v1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", constants.ModelLabelPort: prefillPort}, Name: "prefill-1"},
			Status: v1.PodStatus{PodIP: "127.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}, Name: "decode-1"},
			Status: v1.PodStatus{PodIP: "127.0.0.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
	}
	ctx := types.NewRoutingContext(context.Background(), "test", "model", "message", "test-request", "user")
	ctx.Engine = VLLMEngine
	ctx.ReqPath = testChatCompletionsPath
	ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"test"}],"extra":"a","extra":"b","stream":true}`)

	result, err := r.Route(ctx, &utils.PodArray{Pods: readyPods})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.2:8000", result)
}

func TestNewHTTPTransport_Defaults(t *testing.T) {
	tr := pd.NewHTTPTransport()
	assert.Equal(t, pd.DefaultHTTPMaxIdleConns, tr.MaxIdleConns)
	assert.Equal(t, pd.DefaultHTTPMaxIdleConnsPerHost, tr.MaxIdleConnsPerHost)
	assert.Equal(t, pd.DefaultHTTPIdleConnTimeout, tr.IdleConnTimeout)
	assert.Equal(t, 1024, tr.MaxIdleConns)
	assert.Equal(t, 128, tr.MaxIdleConnsPerHost)
	assert.Equal(t, 90*time.Second, tr.IdleConnTimeout)

	rawRouter, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), nil)
	require.NoError(t, err)
	r, ok := rawRouter.(*pdRouter)
	require.True(t, ok)
	require.NotNil(t, r.httpClient)
	assert.Zero(t, r.httpClient.Timeout, "PD router HTTP client must not impose a client-level timeout")
}

// TestPDHTTPTransport_ReusesConnectionsAboveOldPoolCaps sends two waves of 128
// simultaneous requests (4 servers x 32 per host) through the PD router's real
// HTTP client, holding each wave in flight together so all 128 connections must
// stay open concurrently. Because 32 > old MaxIdleConnsPerHost (10) and
// 128 > old MaxIdleConns (100), reverting either limit on pdRouter's transport
// forces wave 2 to dial new TCP connections and fails this test.
func TestPDHTTPTransport_ReusesConnectionsAboveOldPoolCaps(t *testing.T) {
	const (
		numHosts = 4
		perHost  = 32
		total    = numHosts * perHost
	)

	var (
		waveMu      sync.Mutex
		waveArrived int
		waveGate    = make(chan struct{})
		newTCPConns atomic.Int64
	)

	servers := make([]*httptest.Server, numHosts)
	for h := 0; h < numHosts; h++ {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()

			waveMu.Lock()
			waveArrived++
			gate := waveGate
			if waveArrived == total {
				close(gate)
			}
			waveMu.Unlock()

			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newTCPConns.Add(1)
			}
		}
		srv.Start()
		servers[h] = srv
		t.Cleanup(srv.Close)
	}

	rawRouter, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), nil)
	require.NoError(t, err)
	r := rawRouter.(*pdRouter)
	defer r.httpClient.CloseIdleConnections()

	runWave := func() (reused, fresh int64) {
		t.Helper()
		waveMu.Lock()
		waveArrived = 0
		waveGate = make(chan struct{})
		waveMu.Unlock()

		var reusedCnt, freshCnt atomic.Int64
		errCh := make(chan error, total)
		var wg sync.WaitGroup
		for h := 0; h < numHosts; h++ {
			targetURL := servers[h].URL + "/v1/chat/completions"
			for i := 0; i < perHost; i++ {
				wg.Add(1)
				go func(url string) {
					defer wg.Done()
					trace := &httptrace.ClientTrace{
						GotConn: func(info httptrace.GotConnInfo) {
							if info.Reused {
								reusedCnt.Add(1)
							} else {
								freshCnt.Add(1)
							}
						},
					}
					reqCtx, cancel := context.WithTimeout(httptrace.WithClientTrace(context.Background(), trace), 10*time.Second)
					defer cancel()
					req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, url, strings.NewReader(`{"model":"m"}`))
					if reqErr != nil {
						errCh <- reqErr
						return
					}
					resp, doErr := r.httpClient.Do(req)
					if doErr != nil {
						errCh <- doErr
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}(targetURL)
			}
		}
		wg.Wait()
		close(errCh)
		for callErr := range errCh {
			require.NoError(t, callErr)
		}
		return reusedCnt.Load(), freshCnt.Load()
	}

	// Wave 1 opens 128 simultaneous TCP connections across 4 hosts and returns them to the idle pool.
	wave1Reused, wave1Fresh := runWave()
	assert.Equal(t, int64(0), wave1Reused)
	assert.Equal(t, int64(total), wave1Fresh)
	assert.Equal(t, int64(total), newTCPConns.Load())

	// Wave 2 needs all 128 connections again; every one must be reused with zero new TCP handshakes.
	wave2Reused, wave2Fresh := runWave()
	assert.Equal(t, int64(total), wave2Reused, "all %d connections from wave 1 must be reused", total)
	assert.Equal(t, int64(0), wave2Fresh, "wave 2 must not dial new TCP connections")
	assert.Equal(t, int64(total), newTCPConns.Load(), "servers must observe no additional TCP handshakes in wave 2")
}

// The profile knob tests below cover the PD halves of the flow that are specific to
// the PD path: the prompt-length bucketing switch and the parking of the
// resolved PD overrides on the request's leg, where the async prefill and
// decode-abort paths read them after the pooled routing context is recycled.
// The tests hand the router the overrides a profile would resolve to, since the
// resolver lives in the routing algorithm package; the resolution rules
// themselves are covered by routing_profile_knobs_test.go there.

// pdProbeDefaults is the process default table these tests run against, so "kept the process
// default" is asserted against a known value instead of whatever the environment configures.
func pdProbeDefaults() *types.RoutingOverrides {
	return &types.RoutingOverrides{
		PrefixCache: types.PrefixCacheOverrides{StandardDeviationFactor: 2},
		PD: types.PDOverrides{
			Abort: types.PDAbortOverrides{Timeout: 3 * time.Second, RetryDelay: 2 * time.Second},
			Spreads: types.PDSpreadOverrides{
				PrefillLoadImbalanceMinSpread:      16,
				DecodeLoadImbalanceMinSpread:       16,
				DecodeThroughputImbalanceMinSpread: 2048,
				DecodeScoreRatioThreshold:          1.5,
			},
			DecodeLB:              types.PDDecodeLBOverrides{WeightRunning: 1, WeightThroughput: 1},
			TokenLoad:             types.PDTokenLoadOverrides{KVWeight: 0.3, RequestCost: 3500, TTL: time.Minute, SessionTTL: 30 * time.Minute},
			HybridCacheLoadFactor: 0.5,
			MinMatchPct:           0,
			BucketServe:           false,
			BucketServeMode:       string(pd.BucketModeRPS),
			PrefillRequestTimeout: 30 * time.Second,
		},
	}
}

// withDefaultOverrides swaps the process default table for one test and
// restores the previous one afterwards.
func withDefaultOverrides(t *testing.T, defaults *types.RoutingOverrides) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	types.SetDefaultRoutingOverrides(defaults)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

// pdKnobsContext builds a PD request the way the gateway does: a routing
// context that has a PD leg. These tests read the overrides off that leg, where
// the PD router parks them.
func pdKnobsContext(t *testing.T) *types.RoutingContext {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterPD, "model", "message", "req-pd-knobs", "user")
	t.Cleanup(ctx.Delete)
	return ctx
}

// resolvedOverrides is what a profile that sets one knob resolves to: the process defaults with
// that knob changed.
func resolvedOverrides(mutate func(*types.RoutingOverrides)) *types.RoutingOverrides {
	resolved := *types.DefaultRoutingOverrides()
	mutate(&resolved)
	return &resolved
}

// parkOnLeg is the parking step of pdRouter.Route: the request's resolved PD
// overrides, which the PD read sites then read off the request's leg rather
// than the pooled routing context.
func parkOnLeg(ctx *types.RoutingContext) {
	pdOverrides := ctx.RoutingOverrides().PD
	ctx.SetPDOverrides(&pdOverrides)
}

func TestEffectivePromptLengthBucketing(t *testing.T) {
	withPromptLengthBucketing(t, false)
	assert.False(t, effectivePromptLengthBucketing(pdKnobsContext(t)),
		"without a profile the process default decides")

	profiled := pdKnobsContext(t)
	profiled.SetRoutingOverrides(resolvedOverrides(func(o *types.RoutingOverrides) { o.PD.PromptLengthBucketing = true }))
	parkOnLeg(profiled)
	assert.True(t, effectivePromptLengthBucketing(profiled),
		"the profile turns bucketing on for its requests only")

	withPromptLengthBucketing(t, true)
	off := pdKnobsContext(t)
	off.SetRoutingOverrides(resolvedOverrides(func(o *types.RoutingOverrides) { o.PD.PromptLengthBucketing = false }))
	parkOnLeg(off)
	assert.False(t, effectivePromptLengthBucketing(off), "and off again")
}

func TestRouteParksProfileKnobsOnTheLeg(t *testing.T) {
	withDefaultOverrides(t, pdProbeDefaults())

	decodePod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "decode-1"},
		Status:     v1.PodStatus{PodIP: "127.0.0.2"},
	}
	newRouter := func() *pdRouter {
		r := &pdRouter{pendingDecodeTracker: pd.NewPendingDecodeTracker()}
		r.podSelector = selector.NewDefaultSelector(func(_ *types.RoutingContext, _ []*v1.Pod) (*v1.Pod, *v1.Pod, error) {
			return nil, decodePod, nil
		})
		return r
	}

	ctx := pdKnobsContext(t)
	ctx.Engine = VLLMEngine
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	ctx.SetRoutingOverrides(resolvedOverrides(func(o *types.RoutingOverrides) { o.PD.Abort.Timeout = 0 }))

	_, err := newRouter().Route(ctx, &utils.PodArray{Pods: []*v1.Pod{}})
	require.NoError(t, err)

	assert.Equal(t, time.Duration(0), ctx.PDOverrides().Abort.Timeout,
		"Route must park the resolved profile overrides on the request's PD leg")

	plain := pdKnobsContext(t)
	plain.Engine = VLLMEngine
	plain.ReqPath = "/v1/chat/completions"
	plain.ReqBody = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)

	_, err = newRouter().Route(plain, &utils.PodArray{Pods: []*v1.Pod{}})
	require.NoError(t, err)
	assert.Equal(t, pdProbeDefaults().PD.Abort.Timeout, plain.PDOverrides().Abort.Timeout,
		"a request without profile knobs keeps the process defaults")
}

func TestPrefillSigmaKnobControlsPrefillCandidacy(t *testing.T) {
	newCtx := func(requestID string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), RouterPD, "model", "hello world", requestID, "user")
		t.Cleanup(ctx.Delete)
		return ctx
	}

	pods := []*v1.Pod{
		makePDPod("prefill-1", "roleset-1", "", nil),
		makePDPod("prefill-2", "roleset-2", "", nil),
		makePDPod("prefill-3", "roleset-3", "", nil),
		makePDPod("prefill-hot", "roleset-hot", "", nil),
	}
	tracker := pd.NewPrefillRequestTracker()
	addRequests(tracker, "prefill-1", 1)
	addRequests(tracker, "prefill-2", 1)
	addRequests(tracker, "prefill-3", 1)
	addRequests(tracker, "prefill-hot", 10)

	r := &pdRouter{
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefillRequestTracker: tracker,
	}
	hotIsCandidate := func(scores map[string]*Scores) bool {
		for _, score := range scores {
			if score.Pod.Name == "prefill-hot" {
				return true
			}
		}
		return false
	}

	// Counts are [1,1,1,10]: the hot prefill replica sits several deviations above
	// the pool mean, so the sigma of the request decides its candidacy, the same
	// knob the prefix-cache strategies read. The bounded-load cap would skip the hot
	// replica on its own, so lift it out of the way to isolate sigma.
	defer func(f float64) { aibrixPrefillLoadCapFactor = f }(aibrixPrefillLoadCapFactor)
	aibrixPrefillLoadCapFactor = 100
	sharp := newCtx("req-prefill-sharp")
	sharp.SetRoutingOverrides(&types.RoutingOverrides{PrefixCache: types.PrefixCacheOverrides{StandardDeviationFactor: 1}})
	sharpScores, _, _ := r.scorePrefillPods(sharp, pods, nil)
	assert.Len(t, sharpScores, 3)
	assert.False(t, hotIsCandidate(sharpScores), "a sharp sigma drops the loaded prefill replica")

	wide := newCtx("req-prefill-wide")
	wide.SetRoutingOverrides(&types.RoutingOverrides{PrefixCache: types.PrefixCacheOverrides{StandardDeviationFactor: 4}})
	wideScores, _, _ := r.scorePrefillPods(wide, pods, nil)
	assert.Len(t, wideScores, 4)
	assert.True(t, hotIsCandidate(wideScores), "a generous sigma keeps it a candidate")
}

func trtRoutePod(t *testing.T, role string, srv *httptest.Server) *v1.Pod {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	pod := burstPod(role+"-trt", role, host)
	pod.Labels[constants.ModelLabelPort] = port
	pod.Labels[LLMEngineIdentifier] = TensorRTLLM
	return pod
}

func newTRTGenerationFirstRouter(t *testing.T, client *http.Client) *pdRouter {
	t.Helper()
	r, _ := newTokenLoadTestRouter(t, client)
	h, err := engine.NewTRTLLMHandler(engine.TRTGenerationFirst, engine.NewTRTServerInfoCache(client))
	require.NoError(t, err)
	// Route resolves this handler and passes it to the executor, so the router
	// field is the only place the mode lives.
	r.trtHandler = h
	return r
}

func TestTRTGenerationFirstRouteOverlapsPrefillAndDecode(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/completions?test=1"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", path, stream), func(t *testing.T) {
				counter, cleanup := metrics.SetupCounterMetricsForTest(metrics.GatewayPrefillRequestSuccessTotal,
					[]string{"gateway_pod", "model", "status", "status_code"})
				defer cleanup()
				prefillBody := make(chan []byte, 1)
				decodeBody := make(chan []byte, 1)
				release := make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(release) }) }
				var infoCalls atomic.Int32
				pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path == "/server_info" {
						infoCalls.Add(1)
						_, _ = io.WriteString(w, `{"disaggregated_params":{"ctx_info_endpoint":"tcp://ctx:5555","ctx_dp_rank":3}}`)
						return
					}
					b, _ := io.ReadAll(req.Body)
					prefillBody <- b
					select {
					case <-release:
						_, _ = io.WriteString(w, `{"prompt_token_ids":[999],"disaggregated_params":{"stale":true}}`)
					case <-req.Context().Done():
					}
				}))
				defer pSrv.Close()
				defer unblock()
				response := `{"choices":[{"text":"hello"}]}`
				if stream {
					response = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n"
				}
				var decodeCalls atomic.Int32
				dSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					decodeCalls.Add(1)
					b, _ := io.ReadAll(req.Body)
					decodeBody <- b
					_, _ = io.WriteString(w, response)
				}))
				defer dSrv.Close()
				p, d := trtRoutePod(t, "prefill", pSrv), trtRoutePod(t, "decode", dSrv)
				r := newTRTGenerationFirstRouter(t, pSrv.Client())
				requestCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ctx := types.NewRoutingContext(requestCtx, RouterPD, "trt-parallel", "hello", "parallel-request", "user")
				defer ctx.Delete()
				ctx.Engine, ctx.ReqPath = TensorRTLLM, path
				input := `"messages":[{"role":"user","content":"hello"}]`
				if strings.HasPrefix(path, "/v1/completions") {
					input = `"prompt":"hello"`
				}
				ctx.ReqBody = []byte(fmt.Sprintf(`{%s,"stream":%t,"max_tokens":37}`, input, stream))
				addr, err := r.Route(ctx, &utils.PodArray{Pods: []*v1.Pod{p, d}})
				require.NoError(t, err, "Route must not wait for the blocked prefill response")
				assert.Equal(t, strings.TrimPrefix(dSrv.URL, "http://"), addr)
				assert.EqualValues(t, 1, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(p.Namespace, p.Name)))
				assert.Equal(t, 0.0, testutil.ToFloat64(counter.WithLabelValues("", ctx.Model, pdRoutePrefillRequestSuccess, "200")))
				active, _ := r.tokenLoadTracker.GetLoad(utils.GeneratePodKey(p.Namespace, p.Name))
				assert.Greater(t, active, 0.0)
				select {
				case b := <-prefillBody:
					assert.Equal(t, "context_only", gjson.GetBytes(b, "disaggregated_params.request_type").String())
					assert.Equal(t, "1", gjson.GetBytes(b, "max_tokens").Raw)
					assert.Equal(t, "false", gjson.GetBytes(b, "stream").Raw)
					assert.Equal(t, "1", gjson.GetBytes(b, "disaggregated_params.schedule_style").Raw)
					assert.Equal(t, gjson.GetBytes(ctx.ReqBody, "disaggregated_params.disagg_request_id").Raw,
						gjson.GetBytes(b, "disaggregated_params.disagg_request_id").Raw)
				case <-requestCtx.Done():
					t.Fatal("prefill never arrived")
				}
				// Emulate Envoy's forwarding, not a second POST from the router.
				forwarded := append([]byte(nil), ctx.ReqBody...)
				req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, "http://"+addr+path, bytes.NewReader(forwarded))
				require.NoError(t, err)
				resp, err := dSrv.Client().Do(req)
				require.NoError(t, err)
				got, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				require.NoError(t, err)
				assert.Equal(t, response, string(got))
				b := <-decodeBody
				assert.Equal(t, forwarded, b)
				assert.Equal(t, "generation_only", gjson.GetBytes(b, "disaggregated_params.request_type").String())
				assert.Equal(t, "3", gjson.GetBytes(b, "disaggregated_params.ctx_dp_rank").Raw)
				assert.Equal(t, "37", gjson.GetBytes(b, "max_tokens").Raw)
				assert.Equal(t, stream, gjson.GetBytes(b, "stream").Bool())
				unblock()
				require.Eventually(t, func() bool {
					return r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(p.Namespace, p.Name)) == 0
				}, 5*time.Second, time.Millisecond)
				assert.Equal(t, forwarded, ctx.ReqBody, "late prefill response must not overwrite the decode request")
				assert.Equal(t, 1.0, testutil.ToFloat64(counter.WithLabelValues("", ctx.Model, pdRoutePrefillRequestSuccess, "200")))
				active, _ = r.tokenLoadTracker.GetLoad(utils.GeneratePodKey(p.Namespace, p.Name))
				assert.Zero(t, active)
				assert.EqualValues(t, 1, infoCalls.Load())
				// The router dispatched exactly one request: the context leg. The
				// generation leg above was this test's own Envoy emulation, so a
				// second call here would mean the router posted it a second time.
				assert.EqualValues(t, 1, decodeCalls.Load(), "the router must not POST the decode leg itself")
			})
		}
	}
}

func TestTRTGenerationFirstMissingMetadataFailsBeforeDispatch(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			posts.Add(1)
		}
		_, _ = io.WriteString(w, `{"disaggregated_params":{"ctx_info_endpoint":"tcp://ctx:5555"}}`)
	}))
	defer srv.Close()
	r := newTRTGenerationFirstRouter(t, srv.Client())
	p, d := trtRoutePod(t, "prefill", srv), burstPod("decode", "decode", "127.0.0.2")
	ctx := tokenLoadRequest(t, "missing-info", 400)
	defer ctx.Delete()
	ctx.Engine = TensorRTLLM
	original := string(ctx.ReqBody)
	_, err := r.Route(ctx, &utils.PodArray{Pods: []*v1.Pod{p, d}})
	require.ErrorContains(t, err, "ctx_dp_rank")
	assert.Zero(t, posts.Load())
	assert.Equal(t, original, string(ctx.ReqBody))
	assert.Zero(t, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(p.Namespace, p.Name)))
	assert.Zero(t, r.pendingDecodeTracker.GetPendingDecodeCount(d.Name))
	active, kv := r.tokenLoadTracker.GetLoad(utils.GeneratePodKey(p.Namespace, p.Name))
	assert.Zero(t, active)
	assert.Zero(t, kv)
}

// An unrecognized AIBRIX_TRT_SCHEDULE_STYLE degrades to context_first with an
// error log, following the other env-driven knobs. Construction must not fail:
// the router manager would then register a nil provider for "pd" and every pd
// request would hit a recovered panic instead of a working context-first route.
func TestPDRouterFallsBackOnInvalidTRTScheduleStyle(t *testing.T) {
	t.Setenv("AIBRIX_TRT_SCHEDULE_STYLE", "typo")
	r, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), nil)
	require.NoError(t, err)
	router, ok := r.(*pdRouter)
	require.True(t, ok)
	require.NotNil(t, router.trtHandler)
	assert.False(t, router.trtHandler.IsAsync(), "a typo must leave the default context-first dispatch")
	policy := engine.AsyncDispatchPolicyFor(router.trtHandler)
	assert.Equal(t, engine.DefaultAsyncDispatchPolicy, policy, "context-first must not opt into generation-first dispatch behavior")
}

// sameNamedPDPod returns a ready "worker-0" pod in namespace that belongs to roleset.
func sameNamedPDPod(namespace, ip, roleset string) *v1.Pod {
	pod := sameNamedPod(namespace, ip)
	pod.Labels = map[string]string{PDRoleSetIdentifier: roleset}
	return pod
}
