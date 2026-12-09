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
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routingalgorithms "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// newBenchmarkServer creates a server and request for benchmark tests.
// mockSetup is called once; mock expectations must use maybe/AnyTimes so they survive b.N iterations.
func newBenchmarkServer(b *testing.B, requestBody string, routingAlgo types.RoutingAlgorithm, mockSetup func(*MockCache, *mockRouter)) (*Server, *extProcPb.ProcessingRequest, *types.RoutingContext, utils.User) {
	b.Helper()

	mockCache := &MockCache{Cache: cache.NewForTest()}
	mr := new(mockRouter)
	if mockSetup != nil {
		mockSetup(mockCache, mr)
	}

	mockGW := &MockGatewayClient{}
	mockGWv1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}
	mockGW.On("GatewayV1").Return(mockGWv1)
	mockGWv1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP)

	route := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: []gatewayv1.RouteParentStatus{{
					Conditions: []metav1.Condition{
						{Type: string(gatewayv1.RouteConditionAccepted), Reason: string(gatewayv1.RouteReasonAccepted), Status: metav1.ConditionTrue},
						{Type: string(gatewayv1.RouteConditionResolvedRefs), Reason: string(gatewayv1.RouteReasonResolvedRefs), Status: metav1.ConditionTrue},
					},
				}},
			},
		},
	}
	mockHTTP.On("Get", mock.Anything, "test-model-router", mock.Anything).Return(route, nil)

	server := &Server{cache: mockCache, gatewayClient: mockGW, gatewayNamespace: "aibrix-system"}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(requestBody)},
		},
	}

	user := utils.User{Name: "bench-user"}
	routingCtx := types.NewRoutingContext(context.Background(), routingAlgo, "test-model", "", "bench-request-id", user.Name)
	routingCtx.ReqPath = PathChatCompletions
	if routingAlgo != "" {
		if routingCtx.ReqHeaders == nil {
			routingCtx.ReqHeaders = make(map[string]string)
		}
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingAlgo)
	}

	return server, req, routingCtx, user
}

// BenchmarkHandleRequestBody_NoRoutingStrategy benchmarks the happy path where
// no routing algorithm is set and the request goes through HTTPRoute validation.
func BenchmarkHandleRequestBody_NoRoutingStrategy(b *testing.B) {
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			{Status: v1.PodStatus{PodIP: "4.5.6.7", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		},
	}

	server, req, baseCtx, user := newBenchmarkServer(b,
		`{"model": "test-model", "messages": [{"role": "user", "content": "hello"}]}`,
		"",
		func(mc *MockCache, _ *mockRouter) {
			mc.On("HasModel", "test-model").Return(true)
			mc.On("ListPodsByModel", "test-model").Return(podList, nil)
			mc.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
		},
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Rebuild routing context each iteration (cheap) to avoid shared state.
		routingCtx := types.NewRoutingContext(context.Background(), baseCtx.Algorithm, "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions

		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_WithRoutingStrategy benchmarks the path where a
// routing algorithm selects a target pod.
func BenchmarkHandleRequestBody_WithRoutingStrategy(b *testing.B) {
	const benchRouter types.RoutingAlgorithm = "bench-router"

	mr := new(mockRouter)
	mr.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil)

	routingalgorithms.Register(benchRouter, func() (types.Router, error) { return mr, nil })
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			{Status: v1.PodStatus{PodIP: "4.5.6.7", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		},
	}

	server, req, _, user := newBenchmarkServer(b,
		`{"model": "test-model", "messages": [{"role": "user", "content": "hello"}]}`,
		benchRouter,
		func(mc *MockCache, _ *mockRouter) {
			mc.On("HasModel", "test-model").Return(true)
			mc.On("ListPodsByModel", "test-model").Return(podList, nil)
			mc.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
		},
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), benchRouter, "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions
		if routingCtx.ReqHeaders == nil {
			routingCtx.ReqHeaders = make(map[string]string)
		}
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(benchRouter)

		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_ModelNotFound benchmarks the early-exit error path
// when the requested model does not exist in the cache.
func BenchmarkHandleRequestBody_ModelNotFound(b *testing.B) {
	routingalgorithms.Init()

	server, req, _, user := newBenchmarkServer(b,
		`{"model": "unknown-model", "messages": [{"role": "user", "content": "hello"}]}`,
		"",
		func(mc *MockCache, _ *mockRouter) {
			mc.On("HasModel", "unknown-model").Return(false)
		},
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), "", "unknown-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions

		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_NoPodsAvailable benchmarks the error path when all
// pods for the model are not ready.
func BenchmarkHandleRequestBody_NoPodsAvailable(b *testing.B) {
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}}},
		},
	}

	server, req, _, user := newBenchmarkServer(b,
		`{"model": "test-model", "messages": [{"role": "user", "content": "hello"}]}`,
		"",
		func(mc *MockCache, _ *mockRouter) {
			mc.On("HasModel", "test-model").Return(true)
			mc.On("ListPodsByModel", "test-model").Return(podList, nil)
		},
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), "", "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions

		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// benchStubCache is a zero-overhead cache stub for benchmarks.
// Using testify/mock causes ~80% of allocs via reflect.packEface in Arguments.Diff,
// masking the real handler cost. This plain struct eliminates that noise entirely.
type benchStubCache struct {
	cache.Cache // embed for interface completeness; only overridden methods are called
	pods        types.PodList
}

func (c *benchStubCache) HasModel(_ string) bool                                     { return true }
func (c *benchStubCache) ListPodsByModel(_ string) (types.PodList, error)            { return c.pods, nil }
func (c *benchStubCache) AddRequestCount(_ *types.RoutingContext, _, _ string) int64 { return 1 }

// benchStubRouter is a zero-overhead router stub for benchmarks.
type benchStubRouter struct{}

func (r *benchStubRouter) Route(_ *types.RoutingContext, _ types.PodList) (string, error) {
	return "1.2.3.4:8000", nil
}
func (r *benchStubRouter) Name() string { return "bench-stub" }

// BenchmarkHandleRequestBody_WithRoutingStrategy_32k benchmarks the routing-
// algorithm path with a large message body: 8 000 randomly generated 4-char
// words joined by spaces (~40 k characters of content).
//
// Uses plain stub implementations instead of testify/mock to eliminate the ~80%
// allocation overhead that mock.Called() introduces via reflect.packEface.
func BenchmarkHandleRequestBody_WithRoutingStrategy_ChatCompletions_32k(b *testing.B) {
	const benchRouter types.RoutingAlgorithm = "bench-router-32k"

	routingalgorithms.Register(benchRouter, func() (types.Router, error) { return &benchStubRouter{}, nil })
	routingalgorithms.Init()

	// Build an 8 000-word message where every word is exactly 4 lowercase letters.
	const (
		wordCount = 8_000
		wordLen   = 4
		charset   = "abcdefghijklmnopqrstuvwxyz"
	)
	rng := rand.New(rand.NewSource(42))
	words := make([]string, wordCount)
	buf := make([]byte, wordLen)
	for i := range words {
		for j := range buf {
			buf[j] = charset[rng.Intn(len(charset))]
		}
		words[i] = string(buf)
	}
	content := strings.Join(words, " ")

	requestBody := fmt.Sprintf(
		`{"model":"test-model","messages":[{"role":"user","content":%s}]}`,
		strconv.Quote(content),
	)

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			{Status: v1.PodStatus{PodIP: "4.5.6.7", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		},
	}

	stubCache := &benchStubCache{Cache: cache.NewForTest(), pods: podList}
	server := &Server{cache: stubCache}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(requestBody)},
		},
	}
	user := utils.User{Name: "bench-user"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), benchRouter, "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions
		if routingCtx.ReqHeaders == nil {
			routingCtx.ReqHeaders = make(map[string]string)
		}
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(benchRouter)
		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_WithRoutingStrategy_Completions_32k benchmarks
// the routing-algorithm path for /v1/completions with a large prompt body:
// 8 000 randomly generated 4-char words joined by spaces (~40 k characters
// of content).
func BenchmarkHandleRequestBody_WithRoutingStrategy_Completions_32k(b *testing.B) {
	const benchRouter types.RoutingAlgorithm = "bench-router-completions-32k"

	routingalgorithms.Register(benchRouter, func() (types.Router, error) { return &benchStubRouter{}, nil })
	routingalgorithms.Init()

	// Build an 8 000-word prompt where every word is exactly 4 lowercase letters.
	const (
		wordCount = 8_000
		wordLen   = 4
		charset   = "abcdefghijklmnopqrstuvwxyz"
	)
	rng := rand.New(rand.NewSource(42))
	words := make([]string, wordCount)
	buf := make([]byte, wordLen)
	for i := range words {
		for j := range buf {
			buf[j] = charset[rng.Intn(len(charset))]
		}
		words[i] = string(buf)
	}
	content := strings.Join(words, " ")

	requestBody := fmt.Sprintf(
		`{"model":"test-model","prompt":%s}`,
		strconv.Quote(content),
	)

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
			{Status: v1.PodStatus{PodIP: "4.5.6.7", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		},
	}

	stubCache := &benchStubCache{Cache: cache.NewForTest(), pods: podList}
	server := &Server{cache: stubCache}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(requestBody)},
		},
	}
	user := utils.User{Name: "bench-user"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), benchRouter, "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathCompletions
		if routingCtx.ReqHeaders == nil {
			routingCtx.ReqHeaders = make(map[string]string)
		}
		routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(benchRouter)
		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_StreamRequest benchmarks the happy path with a
// streaming request body.
func BenchmarkHandleRequestBody_StreamRequest(b *testing.B) {
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{Status: v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}},
		},
	}

	server, req, _, user := newBenchmarkServer(b,
		`{"model": "test-model", "messages": [{"role": "user", "content": "hello"}], "stream": true}`,
		"",
		func(mc *MockCache, _ *mockRouter) {
			mc.On("HasModel", "test-model").Return(true)
			mc.On("ListPodsByModel", "test-model").Return(podList, nil)
			mc.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
		},
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routingCtx := types.NewRoutingContext(context.Background(), "", "test-model", "", "bench-request-id", user.Name)
		routingCtx.ReqPath = PathChatCompletions

		server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
	}
}

// BenchmarkHandleRequestBody_Marshal measures HandleRequestBody plus protobuf
// serialization of the returned ProcessingResponse across prompt sizes to
// capture the wire-encoding cost of BodyMutation.
func BenchmarkHandleRequestBody_Marshal(b *testing.B) {
	cache.InitForTest()
	routingalgorithms.Init()

	podList := &utils.PodArray{
		Pods: []*v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default", Labels: map[string]string{constants.ModelLabelPort: "8000"}},
				Status:     v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-2", Namespace: "default", Labels: map[string]string{constants.ModelLabelPort: "8000"}},
				Status:     v1.PodStatus{PodIP: "4.5.6.7", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
			},
		},
	}

	sizes := []struct {
		name  string
		bytes int
	}{
		{"4KB", 4 * 1024},
		{"32KB", 32 * 1024},
		{"256KB", 256 * 1024},
		{"1MB", 1024 * 1024},
	}

	for _, sz := range sizes {
		b.Run(sz.name, func(b *testing.B) {
			// Use a multimodal base64 image payload so validateRequestBody does not
			// spend the benchmark tokenizing a single 1 MB text string, keeping
			// the measurement focused on HandleRequestBody + response marshaling.
			body := `{"model":"test-model","messages":[{"role":"user","content":[{"type":"text","content":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", sz.bytes) + `"}}]}]}`
			server, req, _, user := newBenchmarkServer(b, body, routingalgorithms.RouterRandom,
				func(mc *MockCache, _ *mockRouter) {
					mc.On("HasModel", "test-model").Return(true)
					mc.On("ListPodsByModel", "test-model").Return(podList, nil)
					mc.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1))
					mc.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).
						Return(&metrics.SimpleMetricValue{Value: 0}, nil).Maybe()
				},
			)

			// Measure response protobuf marshaling of the ProcessingResponse returned
			// by HandleRequestBody, matching what gRPC serializes back to Envoy.
			routingCtx := types.NewRoutingContext(context.Background(), routingalgorithms.RouterRandom, "test-model", "", "bench-request-id", user.Name)
			routingCtx.ReqPath = PathChatCompletions
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routingalgorithms.RouterRandom)
			resp, _, _, _ := server.HandleRequestBody(context.Background(), routingCtx, "bench-request-id", req, user)
			routingCtx.Delete()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := proto.Marshal(resp)
				if err != nil || len(out) == 0 {
					b.Fatalf("marshal failed: err=%v len=%d", err, len(out))
				}
			}
		})
	}
}

// benchProcessStream replays one streaming request whose response arrives in
// the given number of chunks. The embedded interface covers the methods Process
// does not call.
type benchProcessStream struct {
	extProcPb.ExternalProcessor_ProcessServer
	head        []*extProcPb.ProcessingRequest
	chunk, last *extProcPb.ProcessingRequest
	chunks      int
	received    int
}

func (s *benchProcessStream) Context() context.Context                 { return context.Background() }
func (s *benchProcessStream) Send(*extProcPb.ProcessingResponse) error { return nil }

func (s *benchProcessStream) Recv() (*extProcPb.ProcessingRequest, error) {
	i := s.received
	s.received++
	switch {
	case i < len(s.head):
		return s.head[i], nil
	case i < len(s.head)+s.chunks:
		return s.chunk, nil
	default:
		return s.last, nil
	}
}

// BenchmarkProcess_ResponseChunk measures what one streamed response chunk costs
// in the ext_proc loop: receive, handle, reply. InMemory isolates the gateway's
// own work; GRPC adds a real stream, including the client's side of it.
func BenchmarkProcess_ResponseChunk(b *testing.B) {
	routingalgorithms.Init()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}
	newServer := func() *Server {
		return &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, "test-model"), shutdownCh: openShutdownCh()}
	}
	head := []*extProcPb.ProcessingRequest{
		{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
			{Key: ":path", RawValue: []byte(PathChatCompletions)},
			{Key: HeaderRoutingStrategy, RawValue: []byte("random")},
		}}}}},
		{Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{
			Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}}},
		{Request: &extProcPb.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
			{Key: ":status", RawValue: []byte("200")},
		}}}}},
	}
	chunk := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{ResponseBody: &extProcPb.HttpBody{
		Body: []byte(`data: {"id":"cmpl-bench","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"content":"tok"}}]}` + "\n\n"),
	}}}
	last := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{ResponseBody: &extProcPb.HttpBody{
		Body: []byte("data: [DONE]\n\n"), EndOfStream: true,
	}}}

	b.Run("InMemory", func(b *testing.B) {
		silenceGatewayBenchKlog(b)
		s := newServer()
		srv := &benchProcessStream{head: head, chunk: chunk, last: last, chunks: b.N}
		b.ReportAllocs()
		b.ResetTimer()
		if err := s.Process(srv); err != nil {
			b.Fatalf("Process failed: %v", err)
		}
	})

	b.Run("GRPC", func(b *testing.B) {
		silenceGatewayBenchKlog(b)
		lis := bufconn.Listen(1 << 20)
		g := grpc.NewServer()
		extProcPb.RegisterExternalProcessorServer(g, newServer())
		go func() { _ = g.Serve(lis) }()
		defer g.Stop()
		conn, err := grpc.NewClient("passthrough:///bufconn",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			b.Fatalf("dial failed: %v", err)
		}
		defer func() { _ = conn.Close() }()
		stream, err := extProcPb.NewExternalProcessorClient(conn).Process(context.Background())
		if err != nil {
			b.Fatalf("open stream failed: %v", err)
		}
		exchange := func(req *extProcPb.ProcessingRequest) {
			if err := stream.Send(req); err != nil {
				b.Fatalf("send failed: %v", err)
			}
			if _, err := stream.Recv(); err != nil {
				b.Fatalf("recv failed: %v", err)
			}
		}
		for _, req := range head {
			exchange(req)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			exchange(chunk)
		}
		b.StopTimer()
		exchange(last)
	})
}
