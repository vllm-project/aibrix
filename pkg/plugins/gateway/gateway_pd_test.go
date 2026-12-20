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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// firstPodRouter routes to the first pod it is given and remembers the pods.
type firstPodRouter struct {
	mu   sync.Mutex
	pods []*v1.Pod
}

func (r *firstPodRouter) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	r.mu.Lock()
	r.pods = pods.All()
	r.mu.Unlock()
	ctx.SetTargetPod(pods.All()[0])
	return ctx.TargetAddress(), nil
}

func (r *firstPodRouter) candidates() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for _, pod := range r.pods {
		names = append(names, pod.Name)
	}
	return names
}

type encodeRecorder struct {
	mu    sync.Mutex
	calls int
}

func (e *encodeRecorder) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		e.mu.Lock()
		e.calls++
		e.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (e *encodeRecorder) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func epdServingPod(t *testing.T, name, roleset, role string, srv *httptest.Server) *v1.Pod {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{
			"roleset-name":             roleset,
			"role-name":                role,
			constants.ModelLabelEngine: "vllm",
			constants.ModelLabelPort:   port,
		}},
		Status: v1.PodStatus{
			PodIP:      host,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func Test_selectTargetPod_EPlusPD(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	withImage := `{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},` + image + `]}]}`

	tests := []struct {
		name           string
		body           string
		servingPods    int
		inflightLimit  int64
		wantCandidates []string
		wantEncodes    int
	}{
		{name: "media is encoded on the target's roleset", body: withImage, servingPods: 2,
			wantCandidates: []string{"worker-0", "worker-1"}, wantEncodes: 1},
		{name: "media is encoded with a replica inflight cap", body: withImage, servingPods: 2, inflightLimit: 1,
			wantCandidates: []string{"worker-0", "worker-1"}, wantEncodes: 1},
		{name: "text-only requests skip the encoders", body: `{"model":"qwen-vl","messages":[{"role":"user","content":"hi"}]}`,
			servingPods: 2, wantCandidates: []string{"worker-0", "worker-1"}},
		{name: "a single serving pod still gets the encode stage", body: withImage, servingPods: 1, wantEncodes: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoders, otherEncoders := &encodeRecorder{}, &encodeRecorder{}
			encodeSrv, otherSrv := encoders.server(t), otherEncoders.server(t)
			workerSrv := (&encodeRecorder{}).server(t)

			pods := []*v1.Pod{epdServingPod(t, "encode-0", "rs-a", encode.Role, encodeSrv)}
			for i := 0; i < tt.servingPods; i++ {
				pods = append(pods, epdServingPod(t, "worker-"+string(rune('0'+i)), "rs-a", "worker", workerSrv))
			}
			pods = append(pods, epdServingPod(t, "encode-other", "rs-b", encode.Role, otherSrv))

			router := &firstPodRouter{}
			algo := types.RoutingAlgorithm("test-epd-" + strings.ReplaceAll(tt.name, " ", "-"))
			routing.Register(algo, func() (types.Router, error) { return router, nil })
			routing.Init()

			server := &Server{encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
			routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
			defer routeCtx.Delete()
			routeCtx.ReqPath = "/v1/chat/completions"
			routeCtx.ReqBody = []byte(tt.body)
			if tt.inflightLimit > 0 {
				cache := &MockCache{}
				cache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{}, nil)
				cache.On("AdmitPodRunningRequest", mock.Anything, "default", tt.inflightLimit).Return(true, true, nil)
				server.cache = cache
				routeCtx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: tt.inflightLimit}
			}

			_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			require.NotNil(t, routeCtx.TargetPod())
			assert.False(t, encode.IsEncoder(routeCtx.TargetPod()), "an encoder must never serve the request")
			assert.ElementsMatch(t, tt.wantCandidates, router.candidates())
			assert.Equal(t, tt.wantEncodes, encoders.count())
			assert.Zero(t, otherEncoders.count(), "encoders of another roleset must not be used")
		})
	}
}

// A request whose target is full fails routing before the encode stage, so it
// does not pay for encoding before it is rejected.
func Test_selectTargetPod_EPlusPDFullTargetSkipsEncode(t *testing.T) {
	encoders := &encodeRecorder{}
	encodeSrv, workerSrv := encoders.server(t), (&encodeRecorder{}).server(t)
	pods := []*v1.Pod{
		epdServingPod(t, "encode-0", "rs-a", encode.Role, encodeSrv),
		epdServingPod(t, "worker-0", "rs-a", "worker", workerSrv),
		epdServingPod(t, "worker-1", "rs-a", "worker", workerSrv),
	}

	algo := types.RoutingAlgorithm("test-epd-full-target")
	routing.Register(algo, func() (types.Router, error) {
		return routeFunc(func(ctx *types.RoutingContext, pods types.PodList) (string, error) {
			target := pods.All()[0]
			if err := ctx.AdmitTarget(target); err != nil {
				return "", err
			}
			ctx.SetTargetPod(target)
			return ctx.TargetAddress(), nil
		}), nil
	})
	routing.Init()

	cache := &MockCache{}
	cache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{}, nil)
	cache.On("AdmitPodRunningRequest", mock.Anything, "default", int64(1)).Return(false, false, nil)
	server := &Server{cache: cache, encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	routeCtx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)
	routeCtx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: 1}

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.Zero(t, encoders.count())
}

func Test_selectTargetPod_OnlyEncodersReady(t *testing.T) {
	srv := (&encodeRecorder{}).server(t)
	algo := types.RoutingAlgorithm("test-epd-only-encoders")
	routing.Register(algo, func() (types.Router, error) { return &firstPodRouter{}, nil })
	routing.Init()

	server := &Server{}
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
	defer routeCtx.Delete()
	pods := &utils.PodArray{Pods: []*v1.Pod{epdServingPod(t, "encode-0", "rs-a", encode.Role, srv)}}

	_, err := server.selectTargetPod(context.Background(), routeCtx, pods, "")
	assert.Error(t, err)
}

func Test_selectTargetPod_EncodersNeedARoleset(t *testing.T) {
	encoders := &encodeRecorder{}
	encodeSrv, workerSrv := encoders.server(t), (&encodeRecorder{}).server(t)
	encoder := epdServingPod(t, "encode-0", "", encode.Role, encodeSrv)
	worker := epdServingPod(t, "worker-0", "", "worker", workerSrv)
	delete(encoder.Labels, "roleset-name")
	delete(worker.Labels, "roleset-name")

	algo := types.RoutingAlgorithm("test-epd-no-roleset")
	routing.Register(algo, func() (types.Router, error) { return &firstPodRouter{}, nil })
	routing.Init()

	server := &Server{encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	routeCtx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: []*v1.Pod{encoder, worker}}, "")
	require.NoError(t, err)
	assert.Equal(t, "worker-0", routeCtx.TargetPod().Name)
	assert.Zero(t, encoders.count(), "pods without a roleset don't share encoders")
}

func Test_selectTargetPod_EPlusPDEngine(t *testing.T) {
	tests := []struct {
		name        string
		engine      string
		wantEncodes int
	}{
		{name: "a pod without the engine label counts as vLLM", wantEncodes: 1},
		{name: "other engines skip the encode stage", engine: "sglang"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoders := &encodeRecorder{}
			encodeSrv, workerSrv := encoders.server(t), (&encodeRecorder{}).server(t)
			pods := []*v1.Pod{
				epdServingPod(t, "encode-0", "rs-a", encode.Role, encodeSrv),
				epdServingPod(t, "worker-0", "rs-a", "worker", workerSrv),
			}
			for _, pod := range pods {
				delete(pod.Labels, constants.ModelLabelEngine)
				if tt.engine != "" {
					pod.Labels[constants.ModelLabelEngine] = tt.engine
				}
			}

			algo := types.RoutingAlgorithm("test-epd-engine-" + strings.ReplaceAll(tt.name, " ", "-"))
			routing.Register(algo, func() (types.Router, error) { return &firstPodRouter{}, nil })
			routing.Init()

			server := &Server{encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
			routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
			defer routeCtx.Delete()
			routeCtx.ReqPath = "/v1/chat/completions"
			routeCtx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)

			_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			assert.Equal(t, "worker-0", routeCtx.TargetPod().Name)
			assert.Equal(t, tt.wantEncodes, encoders.count())
		})
	}
}

func Test_selectTargetPod_PDKeepsEncoders(t *testing.T) {
	encoders := &encodeRecorder{}
	encodeSrv, servingSrv := encoders.server(t), (&encodeRecorder{}).server(t)
	pods := []*v1.Pod{
		epdServingPod(t, "encode-0", "rs-a", encode.Role, encodeSrv),
		epdServingPod(t, "prefill-0", "rs-a", "prefill", servingSrv),
		epdServingPod(t, "decode-0", "rs-a", "decode", servingSrv),
	}
	router := &firstPodRouter{}
	routing.Register(routing.RouterPD, func() (types.Router, error) { return router, nil })
	routing.Init()

	server := &Server{encodeExecutor: encode.NewExecutor(encodeSrv.Client())}
	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "qwen-vl", "", "epd-request", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	routeCtx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	// The PD router picks the encoders itself, so it gets them and the gateway
	// doesn't run the stage a second time.
	assert.ElementsMatch(t, []string{"encode-0", "prefill-0", "decode-0"}, router.candidates())
	assert.Zero(t, encoders.count())
}

func Test_selectTargetPod_EncodeSkipsNonHTTPEncoderPods(t *testing.T) {
	leader, follower := &encodeRecorder{}, &encodeRecorder{}
	leaderSrv, followerSrv, workerSrv := leader.server(t), follower.server(t), (&encodeRecorder{}).server(t)
	// A multi-node encoder: only the first pod of the group runs the HTTP server.
	encodeLeader := epdServingPod(t, "encode-0-0", "rs-a", encode.Role, leaderSrv)
	encodeLeader.Labels["stormservice.orchestration.aibrix.ai/pod-group-index"] = "0"
	encodeFollower := epdServingPod(t, "encode-0-1", "rs-a", encode.Role, followerSrv)
	encodeFollower.Labels["stormservice.orchestration.aibrix.ai/pod-group-index"] = "1"
	pods := []*v1.Pod{encodeLeader, encodeFollower, epdServingPod(t, "worker-0", "rs-a", "worker", workerSrv)}

	algo := types.RoutingAlgorithm("test-epd-multi-node-encoder")
	routing.Register(algo, func() (types.Router, error) { return &firstPodRouter{}, nil })
	routing.Init()

	server := &Server{encodeExecutor: encode.NewExecutor(leaderSrv.Client())}
	routeCtx := types.NewRoutingContext(context.Background(), algo, "qwen-vl", "", "epd-request", "user")
	defer routeCtx.Delete()
	routeCtx.ReqPath = "/v1/chat/completions"
	image := `{"type":"image_url","image_url":{"url":"https://x/a.png"}}`
	routeCtx.ReqBody = []byte(`{"model":"qwen-vl","messages":[{"role":"user","content":[` + image + `,` + image + `]}]}`)

	_, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	assert.Equal(t, 2, leader.count())
	assert.Zero(t, follower.count())
}

func newFakePrefillBackend(t *testing.T) (host, port string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"prefill-ok","kv_transfer_params":{}}`))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Hostname(), u.Port()
}

func TestInferenceSpanStartTimes(t *testing.T) {
	previousTracer := tracer
	tracer = sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample())).Tracer(t.Name())
	t.Cleanup(func() { tracer = previousTracer })

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/server_info" {
			_, _ = io.WriteString(w, `{"disaggregated_params":{"ctx_info_endpoint":"tcp://ctx:5555","ctx_dp_rank":0}}`)
			return
		}
		_, _ = io.WriteString(w, `{"kv_transfer_params":{},"disaggregated_params":{}}`)
	}))
	t.Cleanup(backend.Close)
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	host, port := u.Hostname(), u.Port()
	pdPods := func(llmEngine string) []*v1.Pod {
		labels := map[string]string{constants.ModelLabelEngine: llmEngine}
		return []*v1.Pod{
			makePDInflightTestPod("prefill", "rs", pd.RolePrefill, host, port, labels),
			makePDInflightTestPod("decode", "rs", pd.RoleDecode, host, port, labels),
		}
	}
	combined := makePDInflightTestPod("combined", "rs", "combined", host, port, nil)
	combined.Annotations = map[string]string{constants.ModelAnnoConfig: `{"defaultProfile":"combined","profiles":{"combined":{"routingConfig":{"promptLengthBucketing":true,"combined":true}}}}`}
	worker := readyPod("worker", "ns", host)
	worker.Labels = map[string]string{constants.ModelLabelEngine: EngineVLLM, constants.ModelLabelPort: port}
	for _, tc := range []struct {
		name         string
		strategy     string
		stream       bool
		pods         []*v1.Pod
		trtSchedule  string
		wantPrefill  bool
		asyncPrefill bool
	}{
		{name: "vllm_weighted_pd", strategy: "pd:1,least-request:1", stream: true, pods: pdPods(EngineVLLM), wantPrefill: true},
		{name: "vllm_nonstreaming", strategy: "pd", pods: pdPods(EngineVLLM), wantPrefill: true},
		{name: "trtllm_context_first", strategy: "pd", stream: true, pods: pdPods(pd.EngineTRTLLM), trtSchedule: engine.TRTContextFirst, wantPrefill: true},
		{name: "trtllm_generation_first", strategy: "pd", stream: true, pods: pdPods(pd.EngineTRTLLM), trtSchedule: engine.TRTGenerationFirst, wantPrefill: true, asyncPrefill: true},
		{name: "sglang", strategy: "pd", stream: true, pods: pdPods(EngineSGLang), wantPrefill: true, asyncPrefill: true},
		{name: "pd_combined", strategy: "pd", stream: true, pods: []*v1.Pod{combined}},
		{name: "vllm_random", strategy: "random", stream: true, pods: []*v1.Pod{worker}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.trtSchedule != "" {
				t.Setenv("AIBRIX_TRT_SCHEDULE_STYLE", tc.trtSchedule)
			}
			prefillDone := make(chan struct{})
			if tc.asyncPrefill {
				// Wait until the prefill goroutine finishes using the metric hooks.
				signalPrefillDone := sync.OnceFunc(func() { close(prefillDone) })
				decGauge := metrics.DecGaugeMetricFnForTest
				metrics.DecGaugeMetricFnForTest = func(name, help string, labelNames []string, labelValues ...string) {
					decGauge(name, help, labelNames, labelValues...)
					if name == metrics.GatewayPrefillOutstandingRequests {
						signalPrefillDone()
					}
				}
				t.Cleanup(func() { metrics.DecGaugeMetricFnForTest = decGauge })
			}
			store := cache.NewWithPodsForTest(tc.pods, "test-model")
			t.Cleanup(store.Close)
			server := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: store})
			t.Cleanup(server.Shutdown)
			ctx := context.Background()
			rc := types.NewRoutingContext(ctx, "", "", "", t.Name(), "")
			t.Cleanup(rc.Delete)
			rc.ReqPath = PathChatCompletions
			rc.ReqHeaders[HeaderRoutingStrategy] = tc.strategy
			st := &processState{ctx: ctx, requestID: rc.RequestID, routerCtx: rc}
			defer st.releaseModelInFlight()

			req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: []byte(fmt.Sprintf(
					`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":%t}`, tc.stream))},
			}}
			resp, err := server.handleProcessingRequest(st, req)
			require.NoError(t, err)
			require.NotNil(t, resp.GetRequestBody(), "routing failed: %v", resp.GetImmediateResponse())
			defer server.finishRequestCount(st)
			if tc.asyncPrefill {
				select {
				case <-prefillDone:
				case <-time.After(2 * time.Second):
					t.Fatal("async prefill did not finish")
				}
				require.False(t, rc.PrefillSucceededAt().IsZero(), "async prefill must succeed")
				assert.True(t, rc.PrefillEndTime.IsZero(), "async prefill leaves the synchronous end timestamp unset")
			}
			inferenceSpan, ok := st.inferenceSpan.(sdktrace.ReadWriteSpan)
			require.True(t, ok, "expected a recording inference span")
			defer inferenceSpan.End()
			require.Equal(t, "llm.inference", inferenceSpan.Name())
			if tc.wantPrefill {
				require.Equal(t, string(routing.RouterPD), rc.ResolvedStrategy)
				require.False(t, rc.PrefillStartTime.IsZero(), "routing must start prefill")
				if !tc.asyncPrefill {
					require.False(t, rc.PrefillEndTime.IsZero(), "synchronous prefill must finish inside routing")
				}
				assert.Equal(t, rc.PrefillStartTime, inferenceSpan.StartTime())
			} else {
				assert.True(t, rc.PrefillStartTime.IsZero())
				assert.False(t, inferenceSpan.StartTime().Before(rc.RequestTime.Add(rc.GetRoutingDelay())), "span must not start before routing completes")
			}

			if !tc.stream {
				assert.Nil(t, st.firstRespSpan)
				return
			}
			firstRespSpan, ok := st.firstRespSpan.(sdktrace.ReadWriteSpan)
			require.True(t, ok, "expected a recording TTFT span")
			defer firstRespSpan.End()
			require.Equal(t, "llm.time_to_first_response_chunk", firstRespSpan.Name())
			if tc.wantPrefill {
				assert.Equal(t, rc.PrefillStartTime, firstRespSpan.StartTime())
			} else {
				assert.False(t, firstRespSpan.StartTime().Before(rc.RequestTime.Add(rc.GetRoutingDelay())), "span must not start before routing completes")
			}
			_, err = server.handleProcessingRequest(st, responseHeadersMsg("200"))
			require.NoError(t, err)
			require.True(t, firstRespSpan.EndTime().IsZero(), "response headers must leave TTFT running")
			_, err = server.handleProcessingRequest(st, responseBodyChunk("data: {\"choices\":[]}\n\n"))
			require.NoError(t, err)
			assert.False(t, firstRespSpan.EndTime().IsZero(), "the first body chunk must end TTFT")
			assert.True(t, inferenceSpan.EndTime().IsZero(), "the first body chunk must leave inference running")
			defer st.toLastRespSpan.End()
		})
	}
}

func makeLargePDFleet(rolesets, replicas int, host, port string, anno string) []*v1.Pod {
	pods := make([]*v1.Pod, 0, rolesets*replicas*2)
	for rs := 0; rs < rolesets; rs++ {
		rsID := fmt.Sprintf("rs-%03d", rs)
		for rep := 0; rep < replicas; rep++ {
			p := makePDInflightTestPod(fmt.Sprintf("p-%03d-%03d", rs, rep), rsID, pd.RolePrefill, host, port, nil)
			d := makePDInflightTestPod(fmt.Sprintf("d-%03d-%03d", rs, rep), rsID, pd.RoleDecode, host, port, nil)
			if anno != "" {
				p.Annotations = map[string]string{constants.ModelAnnoConfig: anno}
				d.Annotations = map[string]string{constants.ModelAnnoConfig: anno}
			}
			pods = append(pods, p, d)
		}
	}
	return pods
}

func TestSelectTargetPod_PDCandidateStageBoundsRedisFanoutAtN500(t *testing.T) {
	host, port := newFakePrefillBackend(t)
	pods := makeLargePDFleet(50, 5, host, port, "") // 250P + 250D

	cases := []struct {
		name          string
		model         string
		routingConfig string
		wantMaxRRQ    int64
		wantMaxDTL    int64
		wantNarrowed  bool
	}{
		{
			name:          "load_balancing_K0_full_fleet_baseline",
			model:         "pd-n500-lb-k0",
			routingConfig: `{"candidate":{"k":0}}`,
			wantMaxRRQ:    250,
			wantMaxDTL:    0,
			wantNarrowed:  false,
		},
		{
			name:          "load_balancing_K64_bounded",
			model:         "pd-n500-lb-k64",
			routingConfig: `{"candidate":{"k":64}}`,
			wantMaxRRQ:    64,
			wantMaxDTL:    0,
			wantNarrowed:  true,
		},
		{
			name:          "token_load_K64_bounded_rrq_and_dtl",
			model:         "pd-n500-tl-k64",
			routingConfig: `{"decodeScorePolicy":"token_load","candidate":{"k":64}}`,
			wantMaxRRQ:    64,
			wantMaxDTL:    64,
			wantNarrowed:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			reads := &fleetReadCounter{}
			client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
			t.Cleanup(func() { _ = client.Close() })
			require.NoError(t, client.Ping(context.Background()).Err())

			store := cache.InitWithPods(cache.New(client, nil, nil), pods, tc.model)
			t.Cleanup(store.Close)
			rm := routing.NewRouterManagerWithCache(store)
			rm.Init()
			t.Cleanup(func() { _ = rm.Close() })
			s := &Server{cache: store, routerManager: rm}

			raw := json.RawMessage(tc.routingConfig)
			ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, tc.model, "hello world", "req-"+tc.name, "user")
			t.Cleanup(ctx.Delete)
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hello world"}],"stream":true}`)
			ctx.ConfigProfile = &types.ResolvedConfigProfile{
				RequestsInflight: 1000,
				RoutingConfig:    raw,
				Routing:          configprofiles.ParseRoutingConfig(raw),
			}

			beforeSel := candidateSelectionsFor(t, tc.model)
			rrqBefore := reads.rrqHGetAlls.Load()
			dtlBefore := reads.ledgerHGetAlls.Load()

			addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			require.NotEmpty(t, addr)

			rrqDelta := reads.rrqHGetAlls.Load() - rrqBefore
			dtlDelta := reads.ledgerHGetAlls.Load() - dtlBefore
			assert.EqualValues(t, tc.wantMaxRRQ, rrqDelta, "rrq HGETALLs for %s", tc.name)
			assert.EqualValues(t, tc.wantMaxDTL, dtlDelta, "dtl HGETALLs for %s", tc.name)

			afterSel := candidateSelectionsFor(t, tc.model)
			if tc.wantNarrowed {
				assert.Equal(t, beforeSel+1, afterSel, "candidate stage metric must record narrowed PD decision")
			} else {
				assert.Equal(t, beforeSel, afterSel, "bypassed PD decision must not increment candidate stage metric")
			}
		})
	}
}

func TestSelectTargetPod_PDCandidateStageInflightScope429AndBucketing(t *testing.T) {
	host, port := newFakePrefillBackend(t)

	t.Run("saturated_narrowed_candidates_return_429_with_candidates_scope", func(t *testing.T) {
		const model = "pd-cand-429-scope"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		pods := makeLargePDFleet(10, 2, host, port, "") // 20P + 20D
		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		t.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		// Saturate every decode pod at cap=1.
		for _, pod := range pods {
			if pod.Labels[pd.RoleLabel] != pd.RoleDecode {
				continue
			}
			satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "seed-"+pod.Name, "user")
			satCtx.SetTargetPod(pod)
			store.AddRequestCount(satCtx, satCtx.RequestID, model)
			satCtx.Delete()
		}

		raw := json.RawMessage(`{"candidate":{"k":4}}`)
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello", "req-429-cand", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    raw,
			Routing:          configprofiles.ParseRoutingConfig(raw),
		}

		beforeCand := inflightRejectionCount(t, model, util.InflightScopeCandidates)
		beforeFleet := inflightRejectionCount(t, model, util.InflightScopeFleet)
		rrqBefore := reads.rrqHGetAlls.Load()

		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.ErrorIs(t, err, errReplicaInflightExceeded)
		assert.Equal(t, beforeCand+1, inflightRejectionCount(t, model, util.InflightScopeCandidates),
			"narrowed PD saturation must record scope=candidates")
		assert.Equal(t, beforeFleet, inflightRejectionCount(t, model, util.InflightScopeFleet))
		assert.EqualValues(t, 4, reads.rrqHGetAlls.Load()-rrqBefore,
			"saturated narrowed PD rejection must only query the K=4 candidate decode pods in Redis")
	})

	t.Run("bucketing_combined_and_decode_share_k_redis_budget", func(t *testing.T) {
		const model = "pd-cand-bucket-combined-k"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		matchAnno := `{"defaultProfile":"short","profiles":{"short":{"routingConfig":{"promptLengthBucketing":true,"promptLenBucketMinLength":1,"promptLenBucketMaxLength":500}}}}`
		combAnno := `{"defaultProfile":"comb","profiles":{"comb":{"routingConfig":{"promptLengthBucketing":true,"combined":true,"promptLenBucketMinLength":1,"promptLenBucketMaxLength":500}}}}`
		pods := makeLargePDFleet(10, 2, host, port, matchAnno) // 20P + 20D
		for i := 0; i < 10; i++ {
			c := makePDInflightTestPod(fmt.Sprintf("comb-%02d", i), "rs-comb", "combined", host, port, nil)
			c.Annotations = map[string]string{constants.ModelAnnoConfig: combAnno}
			pods = append(pods, c)
		}

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		t.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		raw := json.RawMessage(`{"promptLengthBucketing":true,"candidate":{"k":8}}`)
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "short prompt", "req-bkt-comb", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"short prompt"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1000,
			RoutingConfig:    raw,
			Routing:          configprofiles.ParseRoutingConfig(raw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err)
		require.NotEmpty(t, addr)
		assert.LessOrEqual(t, reads.rrqHGetAlls.Load()-rrqBefore, int64(8),
			"decode + combined Redis rrq HGETALLs together must stay <= K")
	})

	t.Run("bucketing_mismatch_on_large_fleet_bypasses_and_preserves_503", func(t *testing.T) {
		const model = "pd-cand-bucket-mismatch-503"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		longOnlyAnno := `{"defaultProfile":"long","profiles":{"long":{"routingConfig":{"promptLengthBucketing":true,"promptLenBucketMinLength":50000,"promptLenBucketMaxLength":100000}}}}`
		pods := makeLargePDFleet(20, 2, host, port, longOnlyAnno) // 40P + 40D

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		t.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		raw := json.RawMessage(`{"promptLengthBucketing":true,"candidate":{"k":4}}`)
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "short", "req-bkt-503", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"short"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 10,
			RoutingConfig:    raw,
			Routing:          configprofiles.ParseRoutingConfig(raw),
		}

		beforeSel := candidateSelectionsFor(t, model)
		rrqBefore := reads.rrqHGetAlls.Load()
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.Error(t, err)
		assert.False(t, errors.Is(err, errReplicaInflightExceeded))
		assert.Contains(t, err.Error(), "no prompt-length bucket matches")
		assert.EqualValues(t, 0, reads.rrqHGetAlls.Load()-rrqBefore)
		assert.Equal(t, beforeSel, candidateSelectionsFor(t, model))
	})

	t.Run("invalid_decodeScorePolicy_still_bounds_redis_to_k_before_error", func(t *testing.T) {
		const model = "pd-cand-invalid-decode-policy"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		pods := makeLargePDFleet(50, 5, host, port, "") // 250P + 250D
		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		t.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		raw := json.RawMessage(`{"decodeScorePolicy":"invalid_policy","candidate":{"k":64}}`)
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello", "req-bad-dec", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1000,
			RoutingConfig:    raw,
			Routing:          configprofiles.ParseRoutingConfig(raw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown decodeScorePolicy")
		assert.LessOrEqual(t, reads.rrqHGetAlls.Load()-rrqBefore, int64(64),
			"invalid decodeScorePolicy must not fall through to full-fleet O(N) Redis reads")
	})

	t.Run("partial_saturation_soft_exclude_succeeds_and_sampled_saturation_returns_candidates_429", func(t *testing.T) {
		const model = "pd-cand-partial-sat"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		pods := makeLargePDFleet(1, 20, host, port, "") // 1rs x 20P/20D
		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		t.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		// Part A: Saturate 16 of 20 decodes via this gateway's store (known to local approx).
		// Soft-exclude steers ranked slots to the 4 idle decodes -> succeeds with <= 4 HGETALLs.
		satCount := 0
		for _, pod := range pods {
			if pod.Labels[pd.RoleLabel] != pd.RoleDecode {
				continue
			}
			if satCount < 16 {
				satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "seed-local-"+pod.Name, "user")
				satCtx.SetTargetPod(pod)
				store.AddRequestCount(satCtx, satCtx.RequestID, model)
				satCtx.Delete()
				satCount++
			}
		}

		raw := json.RawMessage(`{"candidate":{"k":4}}`)
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello", "req-partial-ok", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    raw,
			Routing:          configprofiles.ParseRoutingConfig(raw),
		}
		rrqBefore := reads.rrqHGetAlls.Load()
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err, "in-memory soft-exclude must steer ranked slots to idle decodes")
		require.NotEmpty(t, addr)
		assert.EqualValues(t, 4, reads.rrqHGetAlls.Load()-rrqBefore)

		// Part B: Initialize store2 before the peer gateway burst so store2's in-memory
		// approx lags the peer's counts (within one 1s remote-running sweep interval).
		// Then saturate 19 of 20 decodes from peerStore sharing mr2, leaving 1 idle
		// unsampled decode in the fleet. When a K=4 sample lands on 4 peer-saturated
		// decodes, narrowPDToInflightCapacity returns 429 with scope="candidates" and
		// only 4 Redis HGETALLs.
		mr2 := miniredis.RunT(t)
		const remoteModel = "pd-cand-partial-sat-remote"

		reads2 := &fleetReadCounter{}
		client2 := redis.NewClient(&redis.Options{Addr: mr2.Addr(), Dialer: reads2.dial})
		t.Cleanup(func() { _ = client2.Close() })
		require.NoError(t, client2.Ping(context.Background()).Err())

		store2 := cache.InitWithPods(cache.New(client2, nil, nil), pods, remoteModel)
		t.Cleanup(store2.Close)
		rm2 := routing.NewRouterManagerWithCache(store2)
		rm2.Init()
		t.Cleanup(func() { _ = rm2.Close() })
		s2 := &Server{cache: store2, routerManager: rm2}

		// Register a distinct live peer gateway in aibrix:rrq:gateways (with a fresh ms
		// heartbeat) and mark 19/20 decodes at cap=1 in Redis under that peer's hash field.
		peerClient := redis.NewClient(&redis.Options{Addr: mr2.Addr()})
		t.Cleanup(func() { _ = peerClient.Close() })
		require.NoError(t, peerClient.ZAdd(context.Background(), "aibrix:rrq:gateways", redis.Z{
			Score:  float64(time.Now().UnixMilli() + 60_000),
			Member: "peer-gw-other",
		}).Err())
		remoteSat := 0
		for _, pod := range pods {
			if pod.Labels[pd.RoleLabel] != pd.RoleDecode {
				continue
			}
			if remoteSat < 19 {
				key := "aibrix:rrq:" + utils.GeneratePodKey(pod.Namespace, pod.Name)
				require.NoError(t, peerClient.HSet(context.Background(), key, "peer-gw-other", 1).Err())
				remoteSat++
			}
		}

		sawCandidates429 := false
		for trial := 0; trial < 20; trial++ {
			tCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, remoteModel, "hello", fmt.Sprintf("req-remote-sat-%d", trial), "user")
			tCtx.ReqPath = "/v1/chat/completions"
			tCtx.ReqBody = []byte(`{"model":"` + remoteModel + `","messages":[{"role":"user","content":"hello"}],"stream":true}`)
			tCtx.ConfigProfile = &types.ResolvedConfigProfile{
				RequestsInflight: 1,
				RoutingConfig:    raw,
				Routing:          configprofiles.ParseRoutingConfig(raw),
			}
			beforeCand := inflightRejectionCount(t, remoteModel, util.InflightScopeCandidates)
			rrqB := reads2.rrqHGetAlls.Load()
			_, err := s2.selectTargetPod(context.Background(), tCtx, &utils.PodArray{Pods: pods}, "")
			tCtx.Delete()
			assert.EqualValues(t, 4, reads2.rrqHGetAlls.Load()-rrqB, "must only query K=4 sampled decodes in Redis")
			if errors.Is(err, errReplicaInflightExceeded) {
				assert.Equal(t, beforeCand+1, inflightRejectionCount(t, remoteModel, util.InflightScopeCandidates))
				sawCandidates429 = true
				break
			}
		}
		assert.True(t, sawCandidates429, "sampled saturation on a partially saturated fleet must return 429 with scope=candidates")
	})
}

// prefillLegError builds the error chain a synchronous PD prefill failure carries
// at the gateway: pd.PrefillHTTPError wrapped by the prefill executor
// (algorithms/pd/prefill/default.go) and then by the PD router
// (algorithms/pd/router/router.go).
func prefillLegError(statusCode int, body string) error {
	prefillErr := &pd.PrefillHTTPError{StatusCode: statusCode, Body: body}
	executorErr := fmt.Errorf("prefill request failed for request r1, pod prefill-0: %w", prefillErr)
	return fmt.Errorf("prefill request failed for request r1: %w", executorErr)
}

func prefillErrorRoutingContext(t *testing.T) *types.RoutingContext {
	t.Helper()
	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "test-request-id", "test-user")
	routingCtx.ReqPath = PathChatCompletions
	return routingCtx
}

type prefillErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Param   string `json:"param"`
		Code    any    `json:"code"`
	} `json:"error"`
}

func TestBuildTargetSelectionErrorResponse_PassesPrefillEngineErrorsThrough(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  envoyTypePb.StatusCode
		wantMessage string
		wantType    string
		wantParam   string
		wantCode    any
		rawContains string
		wantMarker  bool
	}{
		{
			name:        "vLLM rejects a sampling parameter",
			err:         prefillLegError(400, `{"error":{"message":"temperature must be in [0, 2], got 2.1. (parameter=temperature, value=2.1)","type":"BadRequestError","param":"temperature","code":400}}`),
			wantStatus:  envoyTypePb.StatusCode_BadRequest,
			wantMessage: "temperature must be in [0, 2], got 2.1. (parameter=temperature, value=2.1)",
			wantType:    "BadRequestError",
			wantParam:   "temperature",
			wantCode:    float64(400),
		},
		{
			name:        "vLLM rejects audio in a text-only deployment",
			err:         prefillLegError(400, `{"error":{"message":"At most 0 audio(s) may be provided in one prompt. (parameter=audio)","type":"BadRequestError","param":"audio","code":400}}`),
			wantStatus:  envoyTypePb.StatusCode_BadRequest,
			wantMessage: "At most 0 audio(s) may be provided in one prompt. (parameter=audio)",
			wantType:    "BadRequestError",
			wantParam:   "audio",
			wantCode:    float64(400),
		},
		{
			name:        "a flat upstream payload keeps its fields",
			err:         prefillLegError(400, `{"message":"bad input","type":"invalid_request_error","param":"messages","code":"bad_request"}`),
			wantStatus:  envoyTypePb.StatusCode_BadRequest,
			wantMessage: "bad input",
			wantType:    "invalid_request_error",
			wantParam:   "messages",
			wantCode:    "bad_request",
		},
		{
			name:        "an unprocessable entity keeps its status",
			err:         prefillLegError(422, `{"error":{"message":"unsupported content type","type":"UnprocessableEntityError","param":"messages","code":422}}`),
			wantStatus:  envoyTypePb.StatusCode_UnprocessableEntity,
			wantMessage: "unsupported content type",
			wantType:    "UnprocessableEntityError",
			wantParam:   "messages",
			wantCode:    float64(422),
		},
		{
			name:        "a non-JSON body still passes the status",
			err:         prefillLegError(400, "upstream refused the request"),
			wantStatus:  envoyTypePb.StatusCode_BadRequest,
			rawContains: "upstream refused the request",
		},
		{
			name:        "an engine 5xx keeps its status and is marked",
			err:         prefillLegError(500, `{"error":{"message":"CUDA out of memory","type":"InternalServerError","param":"","code":500}}`),
			wantStatus:  envoyTypePb.StatusCode_InternalServerError,
			wantMessage: "CUDA out of memory",
			wantType:    "InternalServerError",
			wantCode:    float64(500),
			wantMarker:  true,
		},
		{
			name:        "a non-JSON 5xx keeps its status and marker",
			err:         prefillLegError(502, "bad gateway page"),
			wantStatus:  envoyTypePb.StatusCode_BadGateway,
			rawContains: "bad gateway page",
			wantMarker:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model", tc.err)
			require.NotNil(t, resp, "a prefill engine error must not fall through to the generic 503")
			assert.Equal(t, tc.wantStatus, resp.GetImmediateResponse().GetStatus().GetCode())
			if tc.wantMarker {
				assertHeaderRawValue(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill, "true")
			} else {
				assertHeaderAbsent(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill)
			}

			body := resp.GetImmediateResponse().GetBody()
			if tc.rawContains != "" {
				assert.Contains(t, body, tc.rawContains)
				return
			}
			var got prefillErrorBody
			require.NoError(t, json.Unmarshal([]byte(body), &got))
			assert.Equal(t, tc.wantMessage, got.Error.Message)
			assert.Equal(t, tc.wantType, got.Error.Type)
			assert.Equal(t, tc.wantParam, got.Error.Param)
			assert.Equal(t, tc.wantCode, got.Error.Code)
		})
	}
}

func TestBuildTargetSelectionErrorResponse_MatchesNonPDErrorBody(t *testing.T) {
	// Same body and status the non-PD path produces for the same upstream error
	// (see processRequestBodyError in gateway.go). Only a 4xx can match: the non-PD
	// path answers a 5xx with its own generic message instead of the engine's body.
	const engineBody = `{"error":{"message":"temperature must be in [0, 2], got 2.1. (parameter=temperature, value=2.1)","type":"BadRequestError","param":"temperature","code":400}}`

	normalizedBody, statusCode, ok := normalizeUpstreamErrorBody([]byte(engineBody), 400)
	require.True(t, ok)
	nonPDResp := util.BuildErrorResponseWithBody(statusCode, normalizedBody, nil)

	resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model",
		prefillLegError(400, engineBody))
	require.NotNil(t, resp)

	assert.Equal(t, nonPDResp.GetImmediateResponse().GetStatus().GetCode(), resp.GetImmediateResponse().GetStatus().GetCode())
	// Key order is not part of the contract: the normalization re-marshals the upstream
	// fields, so compare the payloads semantically.
	assert.JSONEq(t, nonPDResp.GetImmediateResponse().GetBody(), resp.GetImmediateResponse().GetBody())
	assertHeaderAbsent(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill)
}

func TestBuildTargetSelectionErrorResponse_MarksPrefillTransportFailures(t *testing.T) {
	// The gateway cannot reach the prefill pod: there is no engine answer to pass
	// through, so the status stays 503 but the marker and the wrapped error tell
	// the client which leg failed.
	transportErr := &pd.PrefillTransportError{Err: errors.New("read tcp 10.0.0.1:34567->10.0.0.2:8000: read: connection reset by peer")}
	wrapped := fmt.Errorf("prefill request failed for request r1, pod prefill-0: %w", transportErr)
	wrapped = fmt.Errorf("prefill request failed for request r1: %w", wrapped)

	resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model", wrapped)
	require.NotNil(t, resp)

	immediate := resp.GetImmediateResponse()
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, immediate.GetStatus().GetCode())
	var got prefillErrorBody
	require.NoError(t, json.Unmarshal([]byte(immediate.GetBody()), &got))
	assert.Contains(t, got.Error.Message, "prefill request failed (transport)")
	assert.Contains(t, got.Error.Message, "connection reset by peer")
	assertHeaderRawValue(t, immediate.GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill, "true")
	assertHeaderAbsent(t, immediate.GetHeaders().GetSetHeaders(), HeaderErrorRouting)
}

func TestBuildTargetSelectionErrorResponse_KeepsGatewayFailuresGeneric(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "an untyped failure",
			err:  errors.New("boom"),
		},
		{
			name: "a status Envoy cannot emit",
			err:  prefillLegError(599, `{"error":{"message":"unknown"}}`),
		},
		{
			name: "a status below the client-error range",
			err:  prefillLegError(204, `{"error":{"message":"no answer"}}`),
		},
		{
			name: "a redirect below the client-error range",
			err:  prefillLegError(302, `{"error":{"message":"moved"}}`),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model", tc.err)
			assert.Nil(t, resp, "untyped failures and unnamed statuses keep the generic 503")
		})
	}

	// A 4xx that arrives without the router wrapping is still recognized.
	resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model",
		&pd.PrefillHTTPError{StatusCode: 400, Body: `{"error":{"message":"bad","type":"BadRequestError","param":"temperature","code":400}}`})
	require.NotNil(t, resp)
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, resp.GetImmediateResponse().GetStatus().GetCode())
}

func TestBuildTargetSelectionErrorResponse_EmptyEngineBodyFallsBackToStatusMessage(t *testing.T) {
	resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model",
		prefillLegError(400, ""))
	require.NotNil(t, resp)

	var got prefillErrorBody
	require.NoError(t, json.Unmarshal([]byte(resp.GetImmediateResponse().GetBody()), &got))
	assert.Equal(t, "prefill request failed with status 400", got.Error.Message)
}

func TestBuildTargetSelectionErrorResponse_BoundsNonJSONEngineBody(t *testing.T) {
	huge := strings.Repeat("x", 1<<20)

	resp := buildTargetSelectionErrorResponse(prefillErrorRoutingContext(t), "test-request-id", "test-model",
		prefillLegError(502, huge))
	require.NotNil(t, resp)

	var got prefillErrorBody
	require.NoError(t, json.Unmarshal([]byte(resp.GetImmediateResponse().GetBody()), &got))
	assert.Len(t, got.Error.Message, maxPrefillFailureMessage+3)
}

func TestHandleRequestBody_PrefillErrorsReachTheClient(t *testing.T) {
	tests := []struct {
		name       string
		prefillErr error
		wantStatus envoyTypePb.StatusCode
		wantBody   string
		wantMarker bool
	}{
		{
			name:       "a 4xx is the engine's own answer",
			prefillErr: prefillLegError(400, `{"error":{"message":"temperature must be in [0, 2], got 2.1. (parameter=temperature, value=2.1)","type":"BadRequestError","param":"temperature","code":400}}`),
			wantStatus: envoyTypePb.StatusCode_BadRequest,
			wantBody:   "temperature must be in [0, 2]",
		},
		{
			name:       "a 5xx is marked as a prefill failure",
			prefillErr: prefillLegError(500, `{"error":{"message":"CUDA out of memory","type":"InternalServerError","param":"","code":500}}`),
			wantStatus: envoyTypePb.StatusCode_InternalServerError,
			wantBody:   "CUDA out of memory",
			wantMarker: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := handleRequestBodyWithPrefillError(t, tc.prefillErr)
			assert.Equal(t, tc.wantStatus, resp.GetImmediateResponse().GetStatus().GetCode())
			assert.Contains(t, resp.GetImmediateResponse().GetBody(), tc.wantBody)
			if tc.wantMarker {
				assertHeaderRawValue(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill, "true")
			} else {
				assertHeaderAbsent(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorPDPrefill)
			}
			assertHeaderAbsent(t, resp.GetImmediateResponse().GetHeaders().GetSetHeaders(), HeaderErrorRouting)
		})
	}
}

// handleRequestBodyWithPrefillError runs the request-body phase with a PD router
// that fails the prefill leg, and returns the response the client would get.
func handleRequestBodyWithPrefillError(t *testing.T, prefillErr error) *extProcPb.ProcessingResponse {
	t.Helper()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	mockRouter := new(mockRouter)
	registerTestRouter(mockRouter)

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"},
				Status: v1.PodStatus{
					PodIP:      "1.2.3.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"},
				Status: v1.PodStatus{
					PodIP:      "4.5.6.7",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
		},
	}

	mockCache.On("HasModel", "test-model").Return(true).Once()
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil).Once()
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()

	// The PD router returns the executor's prefill error unchanged to the gateway.
	mockRouter.On("Route", mock.Anything, mock.Anything).Return("", prefillErr).Once()

	server := &Server{
		cache:               mockCache,
		requestCountTracker: map[string]int{},
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","temperature":2.1,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
	}

	routingCtx := prefillErrorRoutingContext(t)
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)

	resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "test-request-id", req, utils.User{Name: "test-user"})
	require.NotNil(t, resp)
	return resp
}

// assertHeaderAbsent checks that the response carries none of the gateway's own
// failure markers.
func assertHeaderAbsent(t *testing.T, headers []*configPb.HeaderValueOption, key string) {
	t.Helper()
	for _, h := range headers {
		if h.GetHeader().GetKey() == key {
			t.Errorf("header %q must not be set, got %q", key, string(h.GetHeader().GetRawValue()))
		}
	}
}
