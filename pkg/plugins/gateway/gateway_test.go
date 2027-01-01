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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/telemetry"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayapi "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
)

func Test_buildEnvoyProxyHeaders(t *testing.T) {
	headers := []*configPb.HeaderValueOption{}

	headers = util.BuildEnvoyProxyHeaders(headers, "key1", "value1", "key2")
	assert.Equal(t, 0, len(headers))

	headers = util.BuildEnvoyProxyHeaders(headers, "key1", "value1", "key2", "value2")
	assert.Equal(t, 2, len(headers))

	headers = util.BuildEnvoyProxyHeaders(headers, "key3", "value3")
	assert.Equal(t, 3, len(headers))
}

func Test_getMetricErr(t *testing.T) {
	t.Run("uses Header.Value when present", func(t *testing.T) {
		ir := &extProcPb.ImmediateResponse{
			Headers: &extProcPb.HeaderMutation{
				SetHeaders: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: metricHeaderErr, Value: "bad"}},
				},
			},
		}
		assert.Equal(t, "gateway_req_headers_bad", getMetricErr(ir, "gateway_req_headers"))
	})

	t.Run("uses Header.RawValue when Value empty", func(t *testing.T) {
		ir := &extProcPb.ImmediateResponse{
			Headers: &extProcPb.HeaderMutation{
				SetHeaders: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: metricHeaderErr, RawValue: []byte("oops")}},
				},
			},
		}
		assert.Equal(t, "gateway_rsp_headers_oops", getMetricErr(ir, "gateway_rsp_headers"))
	})

	t.Run("returns label underscore when header missing", func(t *testing.T) {
		ir := &extProcPb.ImmediateResponse{
			Headers: &extProcPb.HeaderMutation{
				SetHeaders: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: "x-other", RawValue: []byte("1")}},
				},
			},
		}
		assert.Equal(t, "gateway_rsp_body", getMetricErr(ir, "gateway_rsp_body"))
	})

	t.Run("returns the label when there is no response", func(t *testing.T) {
		assert.Equal(t, "gateway_req_body", getMetricErr(nil, "gateway_req_body"))
	})
}

func TestHandleProcessingRequest_NoResponseGenerated_ReturnsInternalErrorAndCleansUp(t *testing.T) {
	mc := &MockCache{}
	// routerCtx is nil in this scenario; traceTerm defaults to 0.
	mc.On("DoneRequestCount", (*types.RoutingContext)(nil), "rid", "m", int64(0)).Return()

	s := &Server{
		cache: mc,
	}
	st := &processState{
		ctx:       context.Background(),
		requestID: "rid",
		model:     "m",
	}

	// ProcessingRequest with no concrete oneof set => default branch, no resp produced.
	req := &extProcPb.ProcessingRequest{}

	resp, err := s.handleProcessingRequest(st, req)

	assert.Nil(t, resp)
	assert.Error(t, err)
	stErr, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Internal, stErr.Code())
	assert.Contains(t, stErr.Message(), "no response generated")

	mc.AssertExpectations(t)
}

// mockProcessServer implements extProcPb.ExternalProcessor_ProcessServer for testing.
type mockProcessServer struct {
	mock.Mock
	ctx context.Context
}

func (m *mockProcessServer) Send(resp *extProcPb.ProcessingResponse) error {
	args := m.Called(resp)
	return args.Error(0)
}

func (m *mockProcessServer) Recv() (*extProcPb.ProcessingRequest, error) {
	args := m.Called()
	req, _ := args.Get(0).(*extProcPb.ProcessingRequest)
	return req, args.Error(1)
}

func (m *mockProcessServer) Context() context.Context     { return m.ctx }
func (m *mockProcessServer) SetHeader(metadata.MD) error  { return nil }
func (m *mockProcessServer) SendHeader(metadata.MD) error { return nil }
func (m *mockProcessServer) SetTrailer(metadata.MD)       {}
func (m *mockProcessServer) SendMsg(interface{}) error    { return nil }
func (m *mockProcessServer) RecvMsg(interface{}) error    { return nil }

// newProcessTestServer creates a minimal Server for Process tests.
func newProcessTestServer(shutdownCh <-chan struct{}, c *MockCache) *Server {
	return &Server{
		shutdownCh: shutdownCh,
		cache:      c,
	}
}

func closedShutdownCh() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

func openShutdownCh() <-chan struct{} {
	return make(chan struct{})
}

// TestProcess_ServerShutdown verifies that Process exits immediately when the
// shutdown channel is closed before any message is received.
func TestProcess_ServerShutdown(t *testing.T) {
	mc := &MockCache{}
	// st.model is empty (idle stream); DoneRequestCount must not be called.

	srv := &mockProcessServer{ctx: context.Background()}
	s := newProcessTestServer(closedShutdownCh(), mc)

	err := s.Process(srv)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Unavailable, st.Code())
	assert.Contains(t, st.Message(), "server shutdown in progress")

	mc.AssertExpectations(t)
	srv.AssertExpectations(t)
}

// TestProcess_ContextCancelled verifies that Process exits when the client
// context is cancelled before any message is received.
func TestProcess_ContextCancelled(t *testing.T) {
	mc := &MockCache{}
	// st.model is empty (idle stream); DoneRequestCount must not be called.

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	srv := &mockProcessServer{ctx: ctx}
	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.ErrorIs(t, err, context.Canceled)

	mc.AssertExpectations(t)
	srv.AssertExpectations(t)
}

// TestSendProcessingResponse_SendFailure verifies that a transport failure is
// always propagated, even for early rejections where no model was resolved.
// Accounting (metrics + DoneRequestCount) still only runs when a model was set,
// since AddRequestCount never ran for model-less requests.
func TestSendProcessingResponse_SendFailure(t *testing.T) {
	sendErr := errors.New("transport closed")
	resp := &extProcPb.ProcessingResponse{}

	t.Run("empty model propagates error without accounting", func(t *testing.T) {
		mc := &MockCache{}
		s := newProcessTestServer(openShutdownCh(), mc)
		srv := &mockProcessServer{ctx: context.Background()}
		srv.On("Send", resp).Return(sendErr).Once()

		st := &processState{ctx: context.Background(), requestID: "req-no-model", model: ""}
		err := s.sendProcessingResponse(srv, st, resp)

		assert.ErrorIs(t, err, sendErr)
		mc.AssertNotCalled(t, "DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		srv.AssertExpectations(t)
	})

	t.Run("known model propagates error with accounting", func(t *testing.T) {
		mc := &MockCache{}
		mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Once()
		s := newProcessTestServer(openShutdownCh(), mc)
		srv := &mockProcessServer{ctx: context.Background()}
		srv.On("Send", resp).Return(sendErr).Once()

		st := &processState{ctx: context.Background(), requestID: "req-model", model: "test-model"}
		err := s.sendProcessingResponse(srv, st, resp)

		assert.ErrorIs(t, err, sendErr)
		mc.AssertExpectations(t)
		srv.AssertExpectations(t)
	})

	t.Run("send success returns nil", func(t *testing.T) {
		mc := &MockCache{}
		s := newProcessTestServer(openShutdownCh(), mc)
		srv := &mockProcessServer{ctx: context.Background()}
		srv.On("Send", resp).Return(nil).Once()

		st := &processState{ctx: context.Background(), requestID: "req-ok", model: ""}
		assert.NoError(t, s.sendProcessingResponse(srv, st, resp))
		srv.AssertExpectations(t)
	})
}

// TestProcess_RecvEOF_NotCompleted verifies that an EOF received before the
// request completes is surfaced as io.EOF (client closed stream prematurely).
func TestProcess_RecvEOF_NotCompleted(t *testing.T) {
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	srv := &mockProcessServer{ctx: context.Background()}
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Equal(t, io.EOF, err)

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

func TestProcess_CleansRequestBufferOnExitBeforeResponseEnd(t *testing.T) {
	mc := &MockCache{}
	mc.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(0))
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mc.On("HasModel", mock.Anything).Return(true)
	pods := &utils.PodArray{Pods: []*v1.Pod{
		{
			Status: v1.PodStatus{
				PodIP:      "1.2.3.4",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}}
	mc.On("ListPodsByModel", mock.Anything).Return(pods, nil)

	const requestID = "4bf92f3577b34da6a3ce929d0e0e4736"

	srv := &mockProcessServer{ctx: context.Background()}
	req := &extProcPb.ProcessingRequest{}
	recvCount := 0
	srv.On("Recv").Return(req, nil).Run(func(args mock.Arguments) {
		switch recvCount {
		case 0:
			req.Request = &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{
							{Key: ":routing-strategy", Value: "random", RawValue: []byte("random")},
							{Key: ":path", Value: "/v1/chat/completions", RawValue: []byte("/v1/chat/completions")},
							{Key: HeaderTraceParent, Value: "00-" + requestID + "-00f067aa0ba902b7-01", RawValue: []byte("00-" + requestID + "-00f067aa0ba902b7-01")},
						},
					},
				},
			}
		case 1:
			req.Request = &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{
					Body: []byte(`{"model": "test", "messages": [{"role": "user", "content": "hello"}]}`),
				},
			}
		case 2:
			req.Request = &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(`{"model": "test", "usage": {"prompt_tokens": `),
					EndOfStream: false,
				},
			}
		}
		recvCount++
	}).Times(3)
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Run(func(args mock.Arguments) {
		assert.True(t, hasBufferFor(&requestBuffers, requestID), "the partial body should be held until Process exits")
	}).Once()
	srv.On("Send", mock.Anything).Return(nil)

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Equal(t, io.EOF, err)
	assert.False(t, HasRequestBuffers(requestID), "expected request buffer to be removed when Process exits before response end")

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_CleansStreamUsageWhenStreamIsCutOff covers a continuous-usage stream
// that ends before its final usage, e.g. on a client disconnect: the running usage
// kept since the first chunk must be released when Process exits.
func TestProcess_CleansStreamUsageWhenStreamIsCutOff(t *testing.T) {
	mc := &MockCache{}
	mc.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(0))
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mc.On("HasModel", mock.Anything).Return(true)
	pods := &utils.PodArray{Pods: []*v1.Pod{
		{
			Status: v1.PodStatus{
				PodIP:      "1.2.3.4",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}}
	mc.On("ListPodsByModel", mock.Anything).Return(pods, nil)

	const requestID = "5ce92f3577b34da6a3ce929d0e0e4737"

	srv := &mockProcessServer{ctx: context.Background()}
	req := &extProcPb.ProcessingRequest{}
	recvCount := 0
	srv.On("Recv").Return(req, nil).Run(func(args mock.Arguments) {
		switch recvCount {
		case 0:
			req.Request = &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{
							{Key: ":routing-strategy", Value: "random", RawValue: []byte("random")},
							{Key: ":path", Value: "/v1/chat/completions", RawValue: []byte("/v1/chat/completions")},
							{Key: HeaderTraceParent, Value: "00-" + requestID + "-00f067aa0ba902b7-01", RawValue: []byte("00-" + requestID + "-00f067aa0ba902b7-01")},
						},
					},
				},
			}
		case 1:
			req.Request = &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{
					Body: []byte(`{"model": "test", "stream": true, "stream_options": {"include_usage": true, "continuous_usage_stats": true}, "messages": [{"role": "user", "content": "hello"}]}`),
				},
			}
		case 2:
			// A running usage alongside content: not final, so it is kept.
			req.Request = &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body: []byte(`data: {"id": "1", "choices": [{"index": 0, "delta": {"content": "hi"}}], "usage": {"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11}}` + "\n\n"),
				},
			}
		}
		recvCount++
	}).Times(3)
	// The client goes away before the stream ends.
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Run(func(args mock.Arguments) {
		assert.True(t, hasBufferFor(&streamUsage, requestID), "the running usage should be held until the stream ends")
		assert.True(t, !hasBufferFor(&requestBuffers, requestID) && !hasBufferFor(&streamBuffers, requestID) && HasRequestBuffers(requestID),
			"HasRequestBuffers should report the running usage on its own")
	}).Once()
	srv.On("Send", mock.Anything).Return(nil)

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Equal(t, io.EOF, err)
	assert.False(t, HasRequestBuffers(requestID), "Process must release the running usage of a stream that was cut off")

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_RecvGRPCCanceled verifies that a gRPC Canceled error from Recv
// is treated as a normal stream closure and returned as codes.Canceled.
func TestProcess_RecvGRPCCanceled(t *testing.T) {
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	srv := &mockProcessServer{ctx: context.Background()}
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), status.Error(codes.Canceled, "client disconnected")).Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Canceled, st.Code())

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_RecvGRPCError verifies that an unexpected gRPC error from Recv
// is propagated back to the caller.
func TestProcess_RecvGRPCError(t *testing.T) {
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	srv := &mockProcessServer{ctx: context.Background()}
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), status.Error(codes.Internal, "something broke")).Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Internal, st.Code())

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_RecvNonGRPCError verifies that a non-gRPC error from Recv is
// wrapped and returned as a codes.Unknown gRPC error.
func TestProcess_RecvNonGRPCError(t *testing.T) {
	mc := &MockCache{}
	// DoneRequestCount is NOT called for non-gRPC recv errors.

	srv := &mockProcessServer{ctx: context.Background()}
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), errors.New("transport error")).Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Unknown, st.Code())
	assert.Contains(t, st.Message(), "recv stream error")

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_RecvEOF_DuringShutdown verifies that an EOF received while a
// server shutdown is in progress results in a codes.Unavailable error.
func TestProcess_RecvEOF_DuringShutdown(t *testing.T) {
	mc := &MockCache{}
	// st.model is empty (idle stream); DoneRequestCount must not be called.

	shutdownCh := make(chan struct{})

	srv := &mockProcessServer{ctx: context.Background()}
	// Close the shutdown channel when Recv is called so that handleRecvError
	// picks it up (preRecvCheck already passed via the default branch).
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once().
		Run(func(args mock.Arguments) { close(shutdownCh) })

	s := newProcessTestServer(shutdownCh, mc)

	err := s.Process(srv)

	assert.Error(t, err)
	st, ok := status.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, codes.Unavailable, st.Code())
	assert.Contains(t, st.Message(), "server shutdown in progress")

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_CompletedExitsLoop verifies that if a request completes successfully
// (which sets st.completed = true), the loop exits gracefully returning nil,
// even if the client context is cancelled concurrently.
func TestProcess_CompletedExitsLoop(t *testing.T) {
	mc := &MockCache{}
	// A successful response with usage data is finalized through
	// DoneRequestTrace only; Process must not follow it with DoneRequestCount.
	mc.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(0))
	mc.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mc.On("HasModel", mock.Anything).Return(true)
	pods := &utils.PodArray{Pods: []*v1.Pod{
		{
			Status: v1.PodStatus{
				PodIP:      "1.2.3.4",
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		},
	}}
	mc.On("ListPodsByModel", mock.Anything).Return(pods, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := &mockProcessServer{ctx: ctx}

	req := &extProcPb.ProcessingRequest{}
	recvCount := 0
	// we need to fully test s.Process, so we mock a full stream request with header body and resp
	srv.On("Recv").Return(req, nil).Run(func(args mock.Arguments) {
		switch recvCount {
		case 0:
			// mock on RequestHeaders
			req.Request = &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{
							{Key: ":routing-strategy", Value: "random", RawValue: []byte("random")},
							{Key: ":path", Value: "/v1/chat/completions", RawValue: []byte("/v1/chat/completions")},
						},
					},
				},
			}
		case 1:
			// mock on RequestBody，contains stream=true
			req.Request = &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{
					Body: []byte(`{"model": "test", "messages": [{"role": "user", "content": "hello"}], "stream": true}`),
				},
			}
		case 2:
			// mock on ResponseBody，with [DONE]
			req.Request = &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte("data: [DONE]\n\n"),
					EndOfStream: true, // if we get [Done], completed == True
				},
			}
			cancel()
		}
		recvCount++
	})

	srv.On("Send", mock.Anything).Return(nil).Run(nil)

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	// Core assertion: Since st.completed has already been set to true,
	// even if ctx has been canceled, Process should exit gracefully (return nil) instead of throwing a context.Canceled error.
	assert.NoError(t, err)

	srv.AssertExpectations(t)
	mc.AssertExpectations(t)
}

// TestProcess_ShutdownWhileRecvBlocked verifies that Process exits promptly when
// shutdownCh is closed while srv.Recv() is blocking (the idle-stream case that
// previously caused GracefulStop to hang until SIGKILL).
func TestProcess_ShutdownWhileRecvBlocked(t *testing.T) {
	mc := &MockCache{}
	// st.model is empty (idle stream); DoneRequestCount must not be called.

	shutdownCh := make(chan struct{})

	srv := &mockProcessServer{ctx: context.Background()}
	// Recv blocks until shutdownCh is closed, then returns an error.
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), status.Error(codes.Unavailable, "stream closed")).
		Run(func(args mock.Arguments) {
			// Simulate Envoy holding an idle stream open; close shutdown concurrently.
			close(shutdownCh)
			// Recv itself returns after shutdown (as it would when the gRPC server
			// eventually tears down the connection), but the select should have
			// already fired the shutdownCh case and returned before this matters.
			time.Sleep(10 * time.Millisecond)
		})

	s := newProcessTestServer(shutdownCh, mc)

	done := make(chan error, 1)
	go func() { done <- s.Process(srv) }()

	select {
	case err := <-done:
		assert.Error(t, err)
		st, ok := status.FromError(err)
		assert.True(t, ok)
		assert.Equal(t, codes.Unavailable, st.Code())
		assert.Contains(t, st.Message(), "server shutdown in progress")
	case <-time.After(2 * time.Second):
		t.Fatal("Process did not exit within 2s after shutdownCh was closed (would have hung GracefulStop)")
	}

	mc.AssertExpectations(t)
}

func TestProcess_RequestIDFromSpanContext(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	require.NoError(t, err)

	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	require.NoError(t, err)

	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), spanContext)

	mc := &MockCache{}
	mc.On(
		"DoneRequestCount",
		mock.Anything,
		traceID.String(),
		"",
		int64(0),
	).Return().Once()

	srv := &mockProcessServer{ctx: ctx}
	srv.On("Recv").
		Return((*extProcPb.ProcessingRequest)(nil), io.EOF).
		Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err = s.Process(srv)

	assert.ErrorIs(t, err, io.EOF)
	mc.AssertExpectations(t)
	srv.AssertExpectations(t)
}

func TestProcess_RequestIDFallsBackToUUID(t *testing.T) {
	var gotRequestID string

	mc := &MockCache{}
	mc.On(
		"DoneRequestCount",
		mock.Anything,
		mock.AnythingOfType("string"),
		"",
		int64(0),
	).Run(func(args mock.Arguments) {
		gotRequestID = args.String(1)
	}).Return().Once()

	srv := &mockProcessServer{ctx: context.Background()}
	srv.On("Recv").
		Return((*extProcPb.ProcessingRequest)(nil), io.EOF).
		Once()

	s := newProcessTestServer(openShutdownCh(), mc)

	err := s.Process(srv)

	assert.ErrorIs(t, err, io.EOF)
	assert.NotEmpty(t, gotRequestID)

	_, parseErr := uuid.Parse(gotRequestID)
	assert.NoError(t, parseErr, "request ID should fall back to a UUID")

	mc.AssertExpectations(t)
	srv.AssertExpectations(t)
}

func requestOutcomeCounters(counters []capturedCounter) []capturedCounter {
	var outcomes []capturedCounter
	for _, c := range counters {
		if c.name == metrics.GatewayRequestModelSuccessTotal || c.name == metrics.GatewayRequestModelFailTotal {
			outcomes = append(outcomes, c)
		}
	}
	return outcomes
}

// TestProcess_TerminalOutcome counts terminal metric increments from real handlers.
func TestProcess_TerminalOutcome(t *testing.T) {
	const requestBody = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
	const missingBody = `{"model":"missing-model","messages":[{"role":"user","content":"hi"}]}`
	const errorBody = `{"error":{"message":"invalid parameter","type":"BadRequestError","code":400}}`
	const successBody = `{"model":"test-model","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	canceled := status.Error(codes.Canceled, "Envoy closed stream")
	for _, tt := range []struct {
		name, requestBody, upstreamStatus, responseBody, wantStatus, wantCode string
		end                                                                   error
	}{
		{"StreamingEngine400Completes", strings.TrimSuffix(requestBody, "}") + `,"stream":true}`, "400", errorBody, "gateway_rsp_body_fail", "400", nil},
		{"CompletedImmediateResponseProactiveExit", requestBody, "200", `{"model":`, "gateway_rsp_body_fail", "500", nil},
		{"Engine400Completes", requestBody, "400", errorBody, "gateway_rsp_body_fail", "400", nil},
		{"ModelNotFoundThenCanceled", missingBody, "", "", "gateway_req_body_fail", "400", canceled},
		{"CompletedBeforeCanceled", requestBody, "200", successBody, "gateway_rsp_body_success", "200", nil},
		{"ClientDisconnectEOF", requestBody, "", "", "client_cancelled_eof", "499", io.EOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			counters := captureCounters(t)
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}, Status: v1.PodStatus{
				PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			}}
			s := &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, "test-model"), shutdownCh: openShutdownCh()}
			srv := &mockProcessServer{ctx: context.Background()}
			requests := []*extProcPb.ProcessingRequest{
				{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: ":path", RawValue: []byte(PathChatCompletions)},
					{Key: HeaderRoutingStrategy, RawValue: []byte("random")},
				}}}}},
				{Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: []byte(tt.requestBody)}}},
			}
			if tt.upstreamStatus != "" {
				requests = append(requests,
					&extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
						{Key: ":status", RawValue: []byte(tt.upstreamStatus)},
					}}}}},
					&extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{ResponseBody: &extProcPb.HttpBody{Body: []byte(tt.responseBody), EndOfStream: tt.upstreamStatus != "400"}}})
				if tt.upstreamStatus == "400" {
					requests = append(requests, errorBodyChunk("", true))
				}
			}
			for _, req := range requests {
				srv.On("Recv").Return(req, nil).Once()
			}
			if tt.end != nil {
				srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), tt.end).Once()
			}
			immediateResponses := 0
			srv.On("Send", mock.Anything).Return(nil).Run(func(args mock.Arguments) {
				if imm := args.Get(0).(*extProcPb.ProcessingResponse).GetImmediateResponse(); imm != nil {
					immediateResponses++
					assert.Equal(t, tt.wantCode, fmt.Sprint(int(imm.GetStatus().GetCode())))
					if tt.requestBody == missingBody {
						assert.Contains(t, imm.GetBody(), "model_not_found")
					}
				}
			})
			err := s.Process(srv)
			switch tt.end {
			case nil:
				assert.NoError(t, err)
				srv.AssertNumberOfCalls(t, "Recv", len(requests))
			case io.EOF:
				assert.ErrorIs(t, err, io.EOF)
			default:
				assert.Equal(t, codes.Canceled, status.Code(err))
			}
			wantImmediate := 0
			if strings.HasSuffix(tt.wantStatus, "_fail") && tt.upstreamStatus != "400" {
				wantImmediate = 1
			}
			assert.Equal(t, wantImmediate, immediateResponses)
			outcomes := requestOutcomeCounters(counters())
			require.Len(t, outcomes, 1, "unexpected terminal counter increments: %+v", outcomes)
			wantMetric := metrics.GatewayRequestModelFailTotal
			if tt.wantCode == "200" {
				wantMetric = metrics.GatewayRequestModelSuccessTotal
			}
			assert.Equal(t, wantMetric, outcomes[0].name)
			assert.Equal(t, tt.wantStatus, outcomes[0].labels["status"])
			assert.Equal(t, tt.wantCode, outcomes[0].labels["status_code"])
			srv.AssertExpectations(t)
		})
	}
}

func TestTerminalFailure_ResponseOutcome(t *testing.T) {
	for _, tt := range []struct {
		name, wantStatus, wantCode string
		end                        error
	}{
		{"IncompleteEOF", "client_cancelled_eof", "499", io.EOF},
		{"GRPCError", "gateway_request_fail", "13", status.Error(codes.Internal, "recv failed")},
		{"ContextBeforeRecv", "context_cancelled", "499", context.Canceled},
	} {
		for _, priorResponse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/priorResponse=%t", tt.name, priorResponse), func(t *testing.T) {
				counters := captureCounters(t)
				mc := &MockCache{}
				mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Once()
				s := newProcessTestServer(openShutdownCh(), mc)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				st := &processState{ctx: ctx, model: "test-model", routerCtx: types.NewRoutingContext(ctx, "random", "test-model", "", "", "")}
				st.routerCtx.ReqPath = PathChatCompletions
				defer st.routerCtx.Delete()
				defer st.releaseModelInFlight()
				wantStatus, wantCode := tt.wantStatus, tt.wantCode
				if priorResponse {
					mc.On("HasModel", "test-model").Return(false).Once()
					req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
						RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)},
					}}
					resp, err := s.handleProcessingRequest(st, req)
					require.NoError(t, err)
					require.NotNil(t, resp.GetImmediateResponse())
					wantStatus, wantCode = "gateway_req_body_fail", "400"
				}
				if tt.end == context.Canceled {
					cancel()
					assert.ErrorIs(t, s.preRecvCheck(st), tt.end)
				} else {
					assert.ErrorIs(t, s.handleRecvError(st, tt.end), tt.end)
				}
				require.Len(t, counters(), 1)
				assert.Equal(t, metrics.GatewayRequestModelFailTotal, counters()[0].name)
				assert.Equal(t, wantStatus, counters()[0].labels["status"])
				assert.Equal(t, wantCode, counters()[0].labels["status_code"])
				mc.AssertExpectations(t)
			})
		}
	}
}

func TestProcessOnce_CancelDuringReceive(t *testing.T) {
	counters := captureCounters(t)
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Once()
	s := newProcessTestServer(openShutdownCh(), mc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &mockProcessServer{ctx: ctx}
	// Recv starts after preRecvCheck; cancellation then unblocks the receive.
	srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), status.Error(codes.Canceled, "closed")).
		Run(func(mock.Arguments) { cancel() }).Once()
	assert.Equal(t, codes.Canceled, status.Code(s.processOnce(srv, &processState{ctx: ctx, model: "test-model"})))
	require.Len(t, counters(), 1)
	assert.Equal(t, metrics.GatewayRequestModelFailTotal, counters()[0].name)
	assert.Equal(t, "client_cancelled", counters()[0].labels["status"])
	assert.Equal(t, "499", counters()[0].labels["status_code"])
	mc.AssertExpectations(t)
	srv.AssertExpectations(t)
}

func TestSendProcessingResponse_AfterResponseOutcome(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed=%t", completed), func(t *testing.T) {
			counters := captureCounters(t)
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}}
			s := &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, "test-model")}
			st := &processState{ctx: context.Background(), model: "test-model", isRespError: !completed, respErrorCode: 400,
				routerCtx: types.NewRoutingContext(context.Background(), "random", "test-model", "", "", "")}
			st.routerCtx.ReqPath = PathChatCompletions
			defer st.routerCtx.Delete()
			defer st.releaseModelInFlight()
			req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"model":"test-model","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`), EndOfStream: true},
			}}
			resp, err := s.handleProcessingRequest(st, req)
			require.NoError(t, err)
			require.Nil(t, resp.GetImmediateResponse())
			sendErr := errors.New("transport closed")
			srv := &mockProcessServer{ctx: st.ctx}
			srv.On("Send", resp).Return(sendErr).Once()
			assert.ErrorIs(t, s.sendProcessingResponse(srv, st, resp), sendErr)
			outcomes := requestOutcomeCounters(counters())
			require.Len(t, outcomes, 2)
			wantMetric, wantStatus, wantCode := metrics.GatewayRequestModelFailTotal, "gateway_rsp_body_fail", "400"
			if completed {
				wantMetric, wantStatus, wantCode = metrics.GatewayRequestModelSuccessTotal, "gateway_rsp_body_success", "200"
			}
			assert.Equal(t, wantMetric, outcomes[0].name)
			assert.Equal(t, wantStatus, outcomes[0].labels["status"])
			assert.Equal(t, wantCode, outcomes[0].labels["status_code"])
			assert.Equal(t, metrics.GatewayRequestModelFailTotal, outcomes[1].name)
			assert.Equal(t, "send_envoy_proxy", outcomes[1].labels["status"])
			assert.Equal(t, "499", outcomes[1].labels["status_code"])
			srv.AssertExpectations(t)
		})
	}
}

func TestHandleRecvError_CompletedCanceled(t *testing.T) {
	testHandleRecvErrorCanceled(t, true, metrics.GatewayRequestModelSuccessTotal, "gateway_request_success", "200")
}

func TestHandleRecvError_IncompleteCanceled(t *testing.T) {
	testHandleRecvErrorCanceled(t, false, metrics.GatewayRequestModelFailTotal, "client_cancelled", "499")
}

func testHandleRecvErrorCanceled(t *testing.T, completed bool, wantMetric, wantStatus, wantCode string) {
	t.Helper()
	counters := captureCounters(t)
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Once()
	s := newProcessTestServer(openShutdownCh(), mc)
	st := &processState{model: "test-model", completed: completed}
	for i := 0; i < 2; i++ {
		assert.Equal(t, codes.Canceled, status.Code(s.handleRecvError(st, status.Error(codes.Canceled, "closed"))))
	}
	require.Len(t, counters(), 1)
	assert.Equal(t, wantMetric, counters()[0].name)
	assert.Equal(t, wantStatus, counters()[0].labels["status"])
	assert.Equal(t, wantCode, counters()[0].labels["status_code"])
	mc.AssertExpectations(t)
}

func TestProcessOnceLogsRequestStartAfterSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bodyless bool
		sendErr  error
	}{
		{"body", false, nil},
		{"body send failure", false, io.EOF},
		{"headers only", true, nil},
		{"headers send failure", true, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureKlog(t, "0")
			_, mc := newVoicesServer(t)
			mc.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return().Maybe()
			s := newProcessTestServer(openShutdownCh(), mc)
			ctx := context.Background()
			st := &processState{ctx: ctx, rootSpan: trace.SpanFromContext(ctx), requestID: "log-order", routingStart: time.Now().Add(-time.Second)}
			srv := &mockProcessServer{ctx: ctx}
			strategy := &configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte("random")}
			req := voiceHeadersRequest(http.MethodGet, PathAudioVoices+"?model=tts-1", true, strategy)
			if !tc.bodyless {
				srv.On("Recv").Return(voiceHeadersRequest(http.MethodPost, PathChatCompletions, false, strategy), nil).Once()
				srv.On("Send", mock.Anything).Return(nil).Once()
				require.NoError(t, s.processOnce(srv, st))
				req = &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"tts-1","messages":[{"role":"user","content":"hello"}]}`), EndOfStream: true},
				}}
			}
			srv.On("Recv").Return(req, nil).Once()
			srv.On("Send", mock.Anything).Return(tc.sendErr).Once().Run(func(mock.Arguments) {
				assert.NotContains(t, logs(), `"request_start"`)
			})
			require.ErrorIs(t, s.processOnce(srv, st), tc.sendErr)
			require.Equal(t, 1, strings.Count(logs(), `"request_start"`))
			delay := st.routerCtx.GetRoutingDelay()
			require.GreaterOrEqual(t, delay, time.Second)
			assert.Contains(t, logs(), `routing_time_taken="`+delay.String()+`"`)
			assert.Contains(t, logs(), `routing_decision_time="`+st.routingStart.Add(delay).UTC().Format(time.RFC3339Nano)+`"`)
			srv.AssertExpectations(t)
		})
	}
}

func TestRoutingStart(t *testing.T) {
	entry := time.Now()
	ingress := entry.Add(-125 * time.Millisecond)
	stamp := func(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }
	const key = "x-aibrix-request-start-ns"
	for _, tc := range []struct {
		name   string
		values []string
		want   time.Time
	}{
		{"envoy", []string{stamp(ingress)}, ingress},
		{"missing", nil, entry},
		{"malformed", []string{"bad"}, entry},
		{"duplicate", []string{stamp(ingress), stamp(ingress)}, entry},
		{"future", []string{stamp(entry.Add(time.Second))}, entry},
		{"stale", []string{stamp(entry.Add(-11 * time.Minute))}, entry},
	} {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{key: tc.values})
		if got := routingStart(ctx, entry); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNewServerWithOptionsUsesInjectedCache(t *testing.T) {
	// The local manager captures injected for the strategies registered with
	// explicit cache constructors. Other production providers intentionally keep
	// their global-cache dependency and need it initialized before availability
	// (rather than mere registration) is validated.
	cache.InitForTest()
	injected := &MockCache{}

	server := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: injected})
	if server.cache != injected {
		t.Fatalf("NewServerWithOptions() cache = %p, want injected cache %p", server.cache, injected)
	}
	if server.routerManager == nil {
		t.Fatal("NewServerWithOptions() with Cache-only options must create a local router manager")
	}
	assertProductionStrategiesRegistered(t, server)
}

func TestNewServerInitializesGlobalRouterManager(t *testing.T) {
	cache.InitForTest()
	server := NewServer(nil, nil, nil)
	if server.routerManager == nil {
		t.Fatal("NewServer() must retain the initialized global router manager")
	}
	assertProductionStrategiesRegistered(t, server)
}

// countingRouter is a no-op router for counting constructor calls.
type countingRouter struct{}

func (countingRouter) Route(*types.RoutingContext, types.PodList) (string, error) { return "", nil }

// A server on the global router manager constructs each router once.
// Initializing the manager twice built two PD routers, each with its own
// token-load tracker, request-tracker registration and shared-ledger publisher.
func TestNewServerConstructsGlobalRoutersOnce(t *testing.T) {
	cache.InitForTest()
	var constructed atomic.Int32
	routing.Register(types.RoutingAlgorithm("test-construct-once"), func() (types.Router, error) {
		constructed.Add(1)
		return countingRouter{}, nil
	})
	// The router manager has no way to remove a registration; once the test is
	// done, swap in a constructor that no longer touches this test's counter.
	t.Cleanup(func() {
		routing.Register(types.RoutingAlgorithm("test-construct-once"), func() (types.Router, error) {
			return countingRouter{}, nil
		})
	})

	NewServer(nil, nil, nil)

	if got := constructed.Load(); got != 1 {
		t.Fatalf("router constructed %d times, want 1", got)
	}
}

func assertProductionStrategiesRegistered(t *testing.T, server *Server) {
	t.Helper()
	strategies := []string{
		"pd", "slo-pack-load", "slo-least-load", "vtc-basic", "throughput",
		"session-affinity", "least-busy-time", "least-gpu-cache", "least-utilization",
		"least-request", "least-kv-cache", "least-latency", "load-balance", "prefix-cache",
	}
	for _, strategy := range strategies {
		if _, ok := server.routerManager.Validate(strategy); !ok {
			t.Fatalf("router manager does not validate production strategy %q", strategy)
		}
	}
}

// panickingContextStream stands in for a stream that is already broken: asking
// it for its context panics, so the panic happens inside Process.
type panickingContextStream struct {
	extProcPb.ExternalProcessor_ProcessServer
}

func (panickingContextStream) Context() context.Context {
	panic("stream context is gone")
}

// TestProcessRecoversPanicsRaisedOutsideTheInterceptor covers the fallback: the
// server stream interceptor is not the only way into Process, so a panic raised
// while Process runs has to come back as an internal status instead of taking
// the process down.
func TestProcessRecoversPanicsRaisedOutsideTheInterceptor(t *testing.T) {
	err := (&Server{}).Process(panickingContextStream{})

	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
}

func TestHTTPRouteGatewayNamespace(t *testing.T) {
	cache.InitForTest()
	const model = "vendor/Exact-Model.v1"
	routeName := utils.ModelRouterName(model)
	tests := []struct {
		name               string
		gatewayNamespace   string
		inferenceNamespace string
		unset              bool
		wantNamespace      string
		statusCode         int
	}{
		{name: "unset", unset: true, wantNamespace: "aibrix-system"},
		{name: "empty", wantNamespace: "aibrix-system"},
		{name: "explicit default", gatewayNamespace: "aibrix-system", wantNamespace: "aibrix-system"},
		{name: "gateway namespace", gatewayNamespace: "gateway-test", wantNamespace: "gateway-test"},
		{name: "different workload namespace", gatewayNamespace: "gateway-test", inferenceNamespace: "workload-test", wantNamespace: "gateway-test"},
		{name: "missing route does not fall back", gatewayNamespace: "gateway-test", wantNamespace: "gateway-test", statusCode: http.StatusNotFound},
		{name: "forbidden route does not fall back", gatewayNamespace: "gateway-test", wantNamespace: "gateway-test", statusCode: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POD_NAMESPACE", "relocated-plugin")
			t.Setenv("AIBRIX_GATEWAY_NAMESPACE", tt.gatewayNamespace)
			if tt.unset {
				require.NoError(t, os.Unsetenv("AIBRIX_GATEWAY_NAMESPACE"))
			}
			// Workload placement must not select the namespace of routing objects.
			t.Setenv("AIBRIX_INFERENCE_NAMESPACE", tt.inferenceNamespace)
			if tt.inferenceNamespace == "" {
				require.NoError(t, os.Unsetenv("AIBRIX_INFERENCE_NAMESPACE"))
			}
			t.Setenv(envHTTPRouteCacheTTL, "1m")
			wantPath := "/apis/gateway.networking.k8s.io/v1/namespaces/" + tt.wantNamespace + "/httproutes/" + routeName
			var requests atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, wantPath, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == wantPath && tt.statusCode != 0 {
					resource := schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}
					apiErr := apierrors.NewNotFound(resource, routeName)
					if tt.statusCode == http.StatusForbidden {
						apiErr = apierrors.NewForbidden(resource, routeName, nil)
					}
					apiErr.ErrStatus.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
					w.WriteHeader(tt.statusCode)
					assert.NoError(t, json.NewEncoder(w).Encode(apiErr.Status()))
					return
				}
				// An otherwise valid route must not mask a wrong-namespace lookup.
				route := gatewayv1.HTTPRoute{
					TypeMeta: metav1.TypeMeta{APIVersion: "gateway.networking.k8s.io/v1", Kind: "HTTPRoute"},
					Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
						Parents: []gatewayv1.RouteParentStatus{{Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Reason: string(gatewayv1.RouteReasonAccepted), Status: metav1.ConditionTrue},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Reason: string(gatewayv1.RouteReasonResolvedRefs), Status: metav1.ConditionTrue},
						}}},
					}},
				}
				assert.NoError(t, json.NewEncoder(w).Encode(route))
			}))
			t.Cleanup(api.Close)
			client, err := gatewayapi.NewForConfig(&rest.Config{Host: api.URL})
			require.NoError(t, err)
			server := NewServerWithOptions(nil, nil, client, ServerOptions{Cache: cache.NewForTest()})
			t.Cleanup(server.Shutdown)
			server.httprouteErrorTTL = time.Minute
			// The server keeps the namespace resolved at construction, as it does
			// the route cache. Changing the environment must not mix scopes.
			t.Setenv("AIBRIX_GATEWAY_NAMESPACE", "another-gateway")
			for range 2 {
				err = server.validateHTTPRouteStatus(context.Background(), model)
				switch tt.statusCode {
				case http.StatusNotFound:
					require.True(t, apierrors.IsNotFound(err), "expected NotFound, got %v", err)
					require.ErrorContains(t, err, "httproute "+tt.wantNamespace+"/"+routeName+": ")
				case http.StatusForbidden:
					require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
					require.ErrorContains(t, err, "httproute "+tt.wantNamespace+"/"+routeName+": ")
				default:
					require.NoError(t, err)
				}
			}
			assert.Equal(t, int32(1), requests.Load(), "cached lookups must not issue another request")
		})
	}
}

func TestHTTPRouteDefaultNamespaceForDirectServer(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		wantErr    string
	}{
		{
			name: "valid route",
			conditions: []metav1.Condition{
				{Type: string(gatewayv1.RouteConditionAccepted), Reason: string(gatewayv1.RouteReasonAccepted), Status: metav1.ConditionTrue},
				{Type: string(gatewayv1.RouteConditionResolvedRefs), Reason: string(gatewayv1.RouteReasonResolvedRefs), Status: metav1.ConditionTrue},
			},
		},
		{
			name:    "missing conditions",
			wantErr: "does not have valid status: no parent reports both Accepted=True and ResolvedRefs=True",
		},
		{
			name: "route not accepted",
			conditions: []metav1.Condition{
				{Type: string(gatewayv1.RouteConditionAccepted), Reason: "InvalidReason", Status: metav1.ConditionFalse},
			},
			wantErr: "route is not accepted: InvalidReason",
		},
		{
			name: "unresolved references",
			conditions: []metav1.Condition{
				{Type: string(gatewayv1.RouteConditionResolvedRefs), Reason: "InvalidRef", Status: metav1.ConditionFalse},
			},
			wantErr: "route's object references are not resolved: InvalidRef",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/apis/gateway.networking.k8s.io/v1/namespaces/aibrix-system/httproutes/test-model-router", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				route := gatewayv1.HTTPRoute{
					TypeMeta: metav1.TypeMeta{APIVersion: "gateway.networking.k8s.io/v1", Kind: "HTTPRoute"},
					Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
						Parents: []gatewayv1.RouteParentStatus{{Conditions: tt.conditions}},
					}},
				}
				assert.NoError(t, json.NewEncoder(w).Encode(route))
			}))
			t.Cleanup(api.Close)
			client, err := gatewayapi.NewForConfig(&rest.Config{Host: api.URL})
			require.NoError(t, err)
			server := &Server{gatewayClient: client}
			err = server.validateHTTPRouteStatus(context.Background(), "test-model")
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				assert.EqualError(t, err, "httproute: aibrix-system/test-model-router, "+tt.wantErr)
			}
		})
	}
}

func TestValidateHTTPRouteStatus(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		setupMock   func(*MockGatewayClient, *MockGatewayV1Client, *MockHTTPRouteClient)
		wantErr     bool
		errContains string
	}{
		{
			name:  "successful validation for path model name",
			model: "/models/mock",
			setupMock: func(gw *MockGatewayClient, gwv1 *MockGatewayV1Client, http *MockHTTPRouteClient) {
				gw.On("GatewayV1").Return(gwv1)
				gwv1.On("HTTPRoutes", "gateway-test").Return(http)

				route := &gatewayv1.HTTPRoute{
					Status: gatewayv1.HTTPRouteStatus{
						RouteStatus: gatewayv1.RouteStatus{
							Parents: []gatewayv1.RouteParentStatus{{
								Conditions: []metav1.Condition{{
									Type:   string(gatewayv1.RouteConditionAccepted),
									Reason: string(gatewayv1.RouteReasonAccepted),
									Status: metav1.ConditionTrue,
								}, {
									Type:   string(gatewayv1.RouteConditionResolvedRefs),
									Reason: string(gatewayv1.RouteReasonResolvedRefs),
									Status: metav1.ConditionTrue,
								}},
							}},
						},
					},
				}
				http.On("Get", mock.Anything, utils.ModelRouterName("/models/mock"), mock.Anything).Return(route, nil)
			},
			wantErr: false,
		},
		{
			name:  "httproute get returns error",
			model: "get-failed",
			setupMock: func(gw *MockGatewayClient, gwv1 *MockGatewayV1Client, http *MockHTTPRouteClient) {
				gw.On("GatewayV1").Return(gwv1)
				gwv1.On("HTTPRoutes", "gateway-test").Return(http)
				http.On("Get", mock.Anything, "get-failed-router", mock.Anything).Return((*gatewayv1.HTTPRoute)(nil), errors.New("boom"))
			},
			wantErr:     true,
			errContains: "boom",
		},
		{
			name:  "no valid status conditions",
			model: "no-conditions",
			setupMock: func(gw *MockGatewayClient, gwv1 *MockGatewayV1Client, http *MockHTTPRouteClient) {
				gw.On("GatewayV1").Return(gwv1)
				gwv1.On("HTTPRoutes", "gateway-test").Return(http)
				route := &gatewayv1.HTTPRoute{
					Status: gatewayv1.HTTPRouteStatus{
						RouteStatus: gatewayv1.RouteStatus{
							Parents: []gatewayv1.RouteParentStatus{{
								Conditions: []metav1.Condition{},
							}},
						},
					},
				}
				http.On("Get", mock.Anything, "no-conditions-router", mock.Anything).Return(route, nil)
			},
			wantErr:     true,
			errContains: "httproute: gateway-test/no-conditions-router, does not have valid status",
		},
		{
			name:  "resolved refs not resolved",
			model: "refs-not-resolved",
			setupMock: func(gw *MockGatewayClient, gwv1 *MockGatewayV1Client, http *MockHTTPRouteClient) {
				gw.On("GatewayV1").Return(gwv1)
				gwv1.On("HTTPRoutes", "gateway-test").Return(http)
				route := &gatewayv1.HTTPRoute{
					Status: gatewayv1.HTTPRouteStatus{
						RouteStatus: gatewayv1.RouteStatus{
							Parents: []gatewayv1.RouteParentStatus{{
								Conditions: []metav1.Condition{{
									Type:   string(gatewayv1.RouteConditionAccepted),
									Reason: string(gatewayv1.RouteReasonAccepted),
									Status: metav1.ConditionTrue,
								}, {
									Type:   string(gatewayv1.RouteConditionResolvedRefs),
									Reason: "InvalidRef",
									Status: metav1.ConditionFalse,
								}},
							}},
						},
					},
				}
				http.On("Get", mock.Anything, "refs-not-resolved-router", mock.Anything).Return(route, nil)
			},
			wantErr:     true,
			errContains: "httproute: gateway-test/refs-not-resolved-router, route's object references are not resolved",
		},
		{
			name:  "invalid route status",
			model: "invalid-model",
			setupMock: func(gw *MockGatewayClient, gwv1 *MockGatewayV1Client, http *MockHTTPRouteClient) {
				gw.On("GatewayV1").Return(gwv1)
				gwv1.On("HTTPRoutes", "gateway-test").Return(http)

				route := &gatewayv1.HTTPRoute{
					Status: gatewayv1.HTTPRouteStatus{
						RouteStatus: gatewayv1.RouteStatus{
							Parents: []gatewayv1.RouteParentStatus{{
								Conditions: []metav1.Condition{{
									Type:   string(gatewayv1.RouteConditionAccepted),
									Reason: "InvalidReason",
								}},
							}},
						},
					},
				}
				http.On("Get", mock.Anything, "invalid-model-router", mock.Anything).Return(route, nil)
			},
			wantErr:     true,
			errContains: "httproute: gateway-test/invalid-model-router, route is not accepted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup mocks
			mockGW := &MockGatewayClient{}
			mockGWV1 := &MockGatewayV1Client{}
			mockHTTP := &MockHTTPRouteClient{}
			tt.setupMock(mockGW, mockGWV1, mockHTTP)

			// Create test server with mock client
			s := &Server{
				gatewayClient:    mockGW,
				gatewayNamespace: "gateway-test",
			}

			// Run test
			err := s.validateHTTPRouteStatus(context.Background(), tt.model)

			// Verify results
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
			} else {
				assert.NoError(t, err)
			}

			// Verify mock expectations
			mockGW.AssertExpectations(t)
			mockGWV1.AssertExpectations(t)
			mockHTTP.AssertExpectations(t)
		})
	}
}

func TestValidateHTTPRouteStatus_ParentReadiness(t *testing.T) {
	const model = "model"
	parent := func(conditions ...metav1.Condition) gatewayv1.RouteParentStatus {
		return gatewayv1.RouteParentStatus{Conditions: conditions}
	}
	accepted := metav1.Condition{
		Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: "ControllerAccepted",
	}
	resolved := metav1.Condition{
		Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, Reason: "ReferencesVerified",
	}
	pending := metav1.Condition{Type: resolved.Type, Status: metav1.ConditionUnknown, Reason: "Pending"}
	notFound := metav1.Condition{Type: resolved.Type, Status: metav1.ConditionFalse, Reason: "BackendNotFound"}
	programmed := metav1.Condition{Type: "Programmed", Status: metav1.ConditionTrue, Reason: "Programmed"}

	for _, tc := range []struct {
		name    string
		parents []gatewayv1.RouteParentStatus
		wantErr string
	}{
		{name: "no parents", wantErr: "no parent reports"},
		{
			name:    "unrelated condition",
			parents: []gatewayv1.RouteParentStatus{parent(programmed)},
			wantErr: "no parent reports",
		}, {
			name:    "conditions on different parents",
			parents: []gatewayv1.RouteParentStatus{parent(accepted), parent(resolved)},
			wantErr: "no parent reports",
		}, {
			name:    "unknown condition",
			parents: []gatewayv1.RouteParentStatus{parent(accepted, pending)},
			wantErr: "Pending",
		}, {
			name: "one ready parent",
			parents: []gatewayv1.RouteParentStatus{
				parent(accepted, notFound), parent(), parent(accepted, resolved), parent(),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "aibrix-system", Name: utils.ModelRouterName(model)},
			}
			route.Status.Parents = tc.parents
			s := &Server{gatewayClient: gatewayfake.NewSimpleClientset(route)}
			err := s.validateHTTPRouteStatus(context.Background(), model)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateHTTPRouteStatus_StandaloneModeSkipsValidation(t *testing.T) {
	s := &Server{gatewayClient: nil}
	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "any-model"))
}

func TestValidateHTTPRouteStatus_CachesResult(t *testing.T) {
	mockGW := &MockGatewayClient{}
	mockGWV1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}

	route := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: []gatewayv1.RouteParentStatus{{
					Conditions: []metav1.Condition{{
						Type:   string(gatewayv1.RouteConditionAccepted),
						Reason: string(gatewayv1.RouteReasonAccepted),
						Status: metav1.ConditionTrue,
					}, {
						Type:   string(gatewayv1.RouteConditionResolvedRefs),
						Reason: string(gatewayv1.RouteReasonResolvedRefs),
						Status: metav1.ConditionTrue,
					}},
				}},
			},
		},
	}
	// Expect only one API call despite two invocations
	mockGW.On("GatewayV1").Return(mockGWV1).Once()
	mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP).Once()
	mockHTTP.On("Get", mock.Anything, "cached-model-router", mock.Anything).Return(route, nil).Once()

	s := &Server{
		gatewayClient:     mockGW,
		gatewayNamespace:  "aibrix-system",
		httprouteCacheTTL: 30 * time.Second,
	}

	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "cached-model"))
	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "cached-model"))

	mockGW.AssertExpectations(t)
	mockGWV1.AssertExpectations(t)
	mockHTTP.AssertExpectations(t)
}

func TestValidateHTTPRouteStatus_CacheExpiry(t *testing.T) {
	mockGW := &MockGatewayClient{}
	mockGWV1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}

	route := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: []gatewayv1.RouteParentStatus{{
					Conditions: []metav1.Condition{{
						Type:   string(gatewayv1.RouteConditionAccepted),
						Reason: string(gatewayv1.RouteReasonAccepted),
						Status: metav1.ConditionTrue,
					}, {
						Type:   string(gatewayv1.RouteConditionResolvedRefs),
						Reason: string(gatewayv1.RouteReasonResolvedRefs),
						Status: metav1.ConditionTrue,
					}},
				}},
			},
		},
	}
	// Expect two API calls because the TTL is already expired
	mockGW.On("GatewayV1").Return(mockGWV1).Twice()
	mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP).Twice()
	mockHTTP.On("Get", mock.Anything, "expire-model-router", mock.Anything).Return(route, nil).Twice()

	s := &Server{
		gatewayClient:     mockGW,
		gatewayNamespace:  "aibrix-system",
		httprouteCacheTTL: 1 * time.Millisecond,
	}

	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "expire-model"))
	time.Sleep(5 * time.Millisecond)
	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "expire-model"))

	mockGW.AssertExpectations(t)
	mockGWV1.AssertExpectations(t)
	mockHTTP.AssertExpectations(t)
}

func TestValidateHTTPRouteStatus_ContextErrorNotCached(t *testing.T) {
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(ctxErr.Error(), func(t *testing.T) {
			mockGW := &MockGatewayClient{}
			mockGWV1 := &MockGatewayV1Client{}
			mockHTTP := &MockHTTPRouteClient{}

			// First call returns a context error; second call succeeds.
			// Both must hit the API — the context error must not be cached.
			mockGW.On("GatewayV1").Return(mockGWV1).Twice()
			mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP).Twice()
			mockHTTP.On("Get", mock.Anything, "ctx-err-model-router", mock.Anything).
				Return((*gatewayv1.HTTPRoute)(nil), ctxErr).Once()

			route := &gatewayv1.HTTPRoute{
				Status: gatewayv1.HTTPRouteStatus{
					RouteStatus: gatewayv1.RouteStatus{
						Parents: []gatewayv1.RouteParentStatus{{
							Conditions: []metav1.Condition{{
								Type:   string(gatewayv1.RouteConditionAccepted),
								Reason: string(gatewayv1.RouteReasonAccepted),
								Status: metav1.ConditionTrue,
							}, {
								Type:   string(gatewayv1.RouteConditionResolvedRefs),
								Reason: string(gatewayv1.RouteReasonResolvedRefs),
								Status: metav1.ConditionTrue,
							}},
						}},
					},
				},
			}
			mockHTTP.On("Get", mock.Anything, "ctx-err-model-router", mock.Anything).
				Return(route, nil).Once()

			s := &Server{
				gatewayClient:     mockGW,
				gatewayNamespace:  "aibrix-system",
				httprouteCacheTTL: 30 * time.Second,
			}

			assert.ErrorIs(t, s.validateHTTPRouteStatus(context.Background(), "ctx-err-model"), ctxErr)
			assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "ctx-err-model"))

			mockGW.AssertExpectations(t)
			mockGWV1.AssertExpectations(t)
			mockHTTP.AssertExpectations(t)
		})
	}
}

func TestValidateHTTPRouteStatus_TransientRouteErrorExpires(t *testing.T) {
	mockGW := &MockGatewayClient{}
	mockGWV1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}

	mockGW.On("GatewayV1").Return(mockGWV1).Twice()
	mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP).Twice()
	mockHTTP.On("Get", mock.Anything, "transient-route-router", mock.Anything).
		Return((*gatewayv1.HTTPRoute)(nil), errors.New("route is not ready")).Once()

	route := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{
			RouteStatus: gatewayv1.RouteStatus{
				Parents: []gatewayv1.RouteParentStatus{{
					Conditions: []metav1.Condition{{
						Type:   string(gatewayv1.RouteConditionAccepted),
						Reason: string(gatewayv1.RouteReasonAccepted),
						Status: metav1.ConditionTrue,
					}, {
						Type:   string(gatewayv1.RouteConditionResolvedRefs),
						Reason: string(gatewayv1.RouteReasonResolvedRefs),
						Status: metav1.ConditionTrue,
					}},
				}},
			},
		},
	}
	mockHTTP.On("Get", mock.Anything, "transient-route-router", mock.Anything).
		Return(route, nil).Once()

	s := &Server{
		gatewayClient:     mockGW,
		gatewayNamespace:  "aibrix-system",
		httprouteCacheTTL: 30 * time.Second,
		httprouteErrorTTL: time.Millisecond,
	}

	assert.Error(t, s.validateHTTPRouteStatus(context.Background(), "transient-route"))
	time.Sleep(5 * time.Millisecond)
	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "transient-route"))

	mockGW.AssertExpectations(t)
	mockGWV1.AssertExpectations(t)
	mockHTTP.AssertExpectations(t)
}

func TestValidateHTTPRouteStatus_EmptyParentsRecover(t *testing.T) {
	checkHTTPRouteErrorExpiry(t, &gatewayv1.HTTPRoute{})
}

func TestValidateHTTPRouteStatus_UnresolvedRouteErrorExpires(t *testing.T) {
	invalidRoute := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
			Parents: []gatewayv1.RouteParentStatus{{Conditions: []metav1.Condition{{
				Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionFalse, Reason: "BackendNotFound",
			}}}},
		}},
	}
	checkHTTPRouteErrorExpiry(t, invalidRoute)
}

func makeTestHTTPRoute(model string, generation int64, parents ...gatewayv1.RouteParentStatus) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "aibrix-system", Name: utils.ModelRouterName(model), Generation: generation},
		Status:     gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: parents}},
	}
}

func makeRouteCond(condType gatewayv1.RouteConditionType, status metav1.ConditionStatus, reason string, gen int64) metav1.Condition {
	return metav1.Condition{Type: string(condType), Status: status, Reason: reason, ObservedGeneration: gen}
}

func TestValidateHTTPRouteStatus_ObservedGeneration(t *testing.T) {
	const (
		model    = "probe"
		cacheTTL = 30 * time.Second
		errorTTL = 2 * time.Second
	)
	parent := func(conds ...metav1.Condition) gatewayv1.RouteParentStatus {
		return gatewayv1.RouteParentStatus{Conditions: conds}
	}
	acc := func(gen int64) metav1.Condition {
		return makeRouteCond(gatewayv1.RouteConditionAccepted, metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted), gen)
	}
	res := func(gen int64) metav1.Condition {
		return makeRouteCond(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionTrue, string(gatewayv1.RouteReasonResolvedRefs), gen)
	}
	resErr := func(gen int64) metav1.Condition {
		return makeRouteCond(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, "BackendNotFound", gen)
	}

	for _, tc := range []struct {
		name         string
		gen          int64
		parents      []gatewayv1.RouteParentStatus
		wantErr      string
		wantShortTTL bool
	}{
		{"stale observedGeneration fails open under error TTL", 2, []gatewayv1.RouteParentStatus{parent(acc(1), res(1))}, "", true},
		{"zero observedGeneration with generation zero", 0, []gatewayv1.RouteParentStatus{parent(acc(0), res(0))}, "", false},
		{"zero observedGeneration with positive generation", 2, []gatewayv1.RouteParentStatus{parent(acc(0), res(0))}, "", false},
		{"current observedGeneration", 2, []gatewayv1.RouteParentStatus{parent(acc(2), res(2))}, "", false},
		{"higher observedGeneration than generation", 2, []gatewayv1.RouteParentStatus{parent(acc(3), res(3))}, "", false},
		{"mixed current and stale conditions on same parent", 2, []gatewayv1.RouteParentStatus{parent(acc(2), res(1))}, "", true},
		{"current conditions split across different parents", 2, []gatewayv1.RouteParentStatus{parent(acc(2), res(1)), parent(acc(1), res(2))}, "", true},
		{"one stale parent and one current parent", 2, []gatewayv1.RouteParentStatus{parent(acc(1), res(1)), parent(acc(2), res(2))}, "", false},
		{"stale False condition does not leak reason", 2, []gatewayv1.RouteParentStatus{parent(acc(2), resErr(1))}, "", true},
		{"current failing with stale passing reports current reason", 2, []gatewayv1.RouteParentStatus{parent(acc(1), resErr(2))}, "BackendNotFound", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{
				gatewayClient:     gatewayfake.NewSimpleClientset(makeTestHTTPRoute(model, tc.gen, tc.parents...)),
				gatewayNamespace:  "aibrix-system",
				httprouteCacheTTL: cacheTTL,
				httprouteErrorTTL: errorTTL,
			}
			err := s.validateHTTPRouteStatus(context.Background(), model)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			raw, ok := s.httprouteCache.Load(model)
			require.True(t, ok)
			remaining := time.Until(raw.(httpRouteCacheEntry).expiresAt)
			if tc.wantShortTTL {
				assert.LessOrEqual(t, remaining, errorTTL+time.Second)
			} else {
				assert.Greater(t, remaining, cacheTTL/2)
			}
		})
	}
}

func TestValidateHTTPRouteStatus_StaleGenerationTransitions(t *testing.T) {
	const (
		model    = "probe"
		cacheTTL = 30 * time.Second
		errorTTL = 2 * time.Second
	)
	acc := func(gen int64) metav1.Condition {
		return makeRouteCond(gatewayv1.RouteConditionAccepted, metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted), gen)
	}
	res := func(status metav1.ConditionStatus, reason string, gen int64) metav1.Condition {
		return makeRouteCond(gatewayv1.RouteConditionResolvedRefs, status, reason, gen)
	}

	for _, tc := range []struct {
		name         string
		nextConds    []metav1.Condition
		wantErr      string
		wantShortTTL bool
	}{
		{"stale to BackendNotFound", []metav1.Condition{acc(2), res(metav1.ConditionFalse, "BackendNotFound", 2)}, "BackendNotFound", true},
		{"stale to healthy recovers full cache TTL", []metav1.Condition{acc(2), res(metav1.ConditionTrue, string(gatewayv1.RouteReasonResolvedRefs), 2)}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := makeTestHTTPRoute(model, 2, gatewayv1.RouteParentStatus{
				Conditions: []metav1.Condition{acc(1), res(metav1.ConditionTrue, string(gatewayv1.RouteReasonResolvedRefs), 1)},
			})
			gwClient := gatewayfake.NewSimpleClientset(route)
			s := &Server{
				gatewayClient:     gwClient,
				gatewayNamespace:  "aibrix-system",
				httprouteCacheTTL: cacheTTL,
				httprouteErrorTTL: errorTTL,
			}

			// Cache miss on stale status fails open under short error TTL.
			require.NoError(t, s.validateHTTPRouteStatus(context.Background(), model))
			raw, ok := s.httprouteCache.Load(model)
			require.True(t, ok)
			entry := raw.(httpRouteCacheEntry)
			assert.LessOrEqual(t, time.Until(entry.expiresAt), errorTTL+time.Second)
			assert.False(t, s.shouldLogStaleHTTPRoute(model, 2), "stale generation should already be logged")

			// Controller writes generation 2 status; expire cache without wall-clock sleep.
			updated := route.DeepCopy()
			updated.Status.Parents[0].Conditions = tc.nextConds
			_, err := gwClient.GatewayV1().HTTPRoutes("aibrix-system").UpdateStatus(context.Background(), updated, metav1.UpdateOptions{})
			require.NoError(t, err)
			entry.expiresAt = time.Now().Add(-time.Second)
			s.httprouteCache.Store(model, entry)

			err = s.validateHTTPRouteStatus(context.Background(), model)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			_, staleLogged := s.httprouteStaleLogged.Load(model)
			assert.False(t, staleLogged, "current status should clear the stale log marker")
			raw, ok = s.httprouteCache.Load(model)
			require.True(t, ok)
			remaining := time.Until(raw.(httpRouteCacheEntry).expiresAt)
			if tc.wantShortTTL {
				assert.LessOrEqual(t, remaining, errorTTL+time.Second)
			} else {
				assert.Greater(t, remaining, cacheTTL/2)
			}
		})
	}
}

func TestShouldLogStaleHTTPRoute(t *testing.T) {
	s := &Server{}
	assert.True(t, s.shouldLogStaleHTTPRoute("m", 2))
	assert.False(t, s.shouldLogStaleHTTPRoute("m", 2))
	assert.True(t, s.shouldLogStaleHTTPRoute("other", 2))
	assert.True(t, s.shouldLogStaleHTTPRoute("m", 3))
	assert.False(t, s.shouldLogStaleHTTPRoute("m", 3))
}

func checkHTTPRouteErrorExpiry(t *testing.T, invalidRoute *gatewayv1.HTTPRoute) {
	t.Helper()
	mockGW := &MockGatewayClient{}
	mockGWV1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}
	mockGW.On("GatewayV1").Return(mockGWV1).Twice()
	mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP).Twice()

	validRoute := &gatewayv1.HTTPRoute{
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
			Parents: []gatewayv1.RouteParentStatus{{Conditions: []metav1.Condition{{
				Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: string(gatewayv1.RouteReasonAccepted),
			}, {
				Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, Reason: string(gatewayv1.RouteReasonResolvedRefs),
			}}}},
		}},
	}
	mockHTTP.On("Get", mock.Anything, "unresolved-route-router", mock.Anything).Return(invalidRoute, nil).Once()
	mockHTTP.On("Get", mock.Anything, "unresolved-route-router", mock.Anything).Return(validRoute, nil).Once()

	s := &Server{gatewayClient: mockGW, gatewayNamespace: "aibrix-system", httprouteCacheTTL: time.Second, httprouteErrorTTL: time.Millisecond}
	assert.Error(t, s.validateHTTPRouteStatus(context.Background(), "unresolved-route"))
	entry, ok := s.httprouteCache.Load("unresolved-route")
	require.True(t, ok, "pending status should use the error cache")
	require.Error(t, entry.(httpRouteCacheEntry).err)
	time.Sleep(5 * time.Millisecond)
	assert.NoError(t, s.validateHTTPRouteStatus(context.Background(), "unresolved-route"))

	mockGW.AssertExpectations(t)
	mockGWV1.AssertExpectations(t)
	mockHTTP.AssertExpectations(t)
}

type verifiedModelListTestCache struct {
	*cache.Store
	models []string
	err    error
}

func (c *verifiedModelListTestCache) ListModelsVerified(_ context.Context, _ bool) ([]string, error) {
	return c.models, c.err
}

func TestModelListHTTPRoutes(t *testing.T) {
	server := NewServerWithOptions(nil, nil, nil, ServerOptions{
		Cache:         cache.NewForTest(),
		ModelListMode: ModelListKnown,
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.StartHTTPServer("127.0.0.1:0"))

	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/v1/models", http.StatusOK},
		{http.MethodGet, "/v1/models/", http.StatusOK},
		{http.MethodGet, "/v1/models?probe=1", http.StatusOK},
		{http.MethodGet, "/v1/models/?probe=1", http.StatusOK},
		{http.MethodPost, "/v1/models", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/models/", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/models/example", http.StatusNotFound},
		{http.MethodGet, "/v1/models-extra", http.StatusNotFound},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, httptest.NewRequest(tc.method, tc.path, nil))
			require.Equal(t, tc.status, response.Code)
			assert.Empty(t, response.Header().Get("Location"))
			switch tc.status {
			case http.StatusOK:
				assert.Equal(t, "application/json", response.Header().Get("Content-Type"))
				assert.JSONEq(t, `{"object":"list","data":[]}`, response.Body.String())
			case http.StatusMethodNotAllowed:
				assert.Equal(t, "application/json", response.Header().Get("Content-Type"))
				assert.JSONEq(t, `{"error":"method not allowed"}`, response.Body.String())
			}
		})
	}
}

func TestHandleListModelsVerificationFailure(t *testing.T) {
	verified := &verifiedModelListTestCache{
		Store: cache.NewForTest(),
		err:   errors.New("internal Kubernetes permission details"),
	}
	server := NewServerWithOptions(nil, nil, nil, ServerOptions{
		Cache: verified, VerifyModelList: true,
	})
	response := httptest.NewRecorder()
	server.handleListModels(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "application/json", response.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"error":{"message":"model discovery is unavailable","type":"overloaded_error","code":"service_unavailable","param":null}}`, response.Body.String())
	assert.NotContains(t, response.Body.String(), "permission details")

	verified.err = nil
	verified.models = []string{"ready-model"}
	response = httptest.NewRecorder()
	server.handleListModels(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"object":"list","data":[{"id":"ready-model","object":"model","created":0,"owned_by":"aibrix"}]}`, response.Body.String())
}

func TestHandleListModelsMode(t *testing.T) {
	cache.InitForTest()
	store := cache.NewForTest()
	ready := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	unready := ready.DeepCopy()
	unready.Name = "unready"
	unready.Status.Conditions[0].Status = v1.ConditionFalse
	cache.InitWithPods(store, []*v1.Pod{ready}, "ready-model")
	cache.InitWithPods(store, []*v1.Pod{unready}, "unready-model")

	for _, tc := range []struct {
		name string
		mode ModelListMode
		want []string
	}{
		{name: "default", want: []string{"ready-model", "unready-model"}},
		{name: "ready pods", mode: ModelListReadyPods, want: []string{"ready-model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServerWithOptions(nil, nil, nil, ServerOptions{
				Cache:         store,
				ModelListMode: tc.mode,
			})
			response := httptest.NewRecorder()
			server.handleListModels(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "application/json", response.Header().Get("Content-Type"))
			var body struct {
				Object string `json:"object"`
				Data   []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(t, "list", body.Object)
			ids := make([]string, len(body.Data))
			for i, model := range body.Data {
				ids[i] = model.ID
			}
			assert.ElementsMatch(t, tc.want, ids)
		})
	}
}

func TestHandleListModelsReadyPodsEmpty(t *testing.T) {
	server := NewServerWithOptions(nil, nil, nil, ServerOptions{
		Cache:         cache.NewForTest(),
		ModelListMode: ModelListReadyPods,
	})
	response := httptest.NewRecorder()
	server.handleListModels(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"object":"list","data":[]}`, response.Body.String())
}

// Test_selectTargetPod tests the selectTargetPod method for various pod selection scenarios
func Test_selectTargetPod(t *testing.T) {
	// Initialize routing algorithms for the test
	routing.Init()

	// Define test cases for different pod selection and error scenarios
	tests := []struct {
		name           string
		pods           types.PodList
		mockSetup      func(*mockRouter, types.RoutingAlgorithm)
		expectedError  bool
		expectedPodIP  string
		externalFilter string
	}{
		{
			name: "routing.Route returns error",
			pods: &utils.PodArray{Pods: []*v1.Pod{{
				Status: v1.PodStatus{
					PodIP:      "1.2.3.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
				{
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				}}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that returns an error
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("", errors.New("test error"))

			},
			expectedError: true,
		},
		{
			name: "no pods available",
			pods: &utils.PodArray{Pods: []*v1.Pod{}},
			mockSetup: func(m *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router, but no pods are available
				routing.Register(algo, func() (types.Router, error) {
					return m, nil
				})
				// No expectations needed as pods.Len() == 0
			},
			expectedError: true,
		},
		{
			name: "no ready pods available",
			pods: &utils.PodArray{Pods: []*v1.Pod{{
				Status: v1.PodStatus{
					PodIP:      "1.2.3.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}},
				},
			}}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router, but no pods are ready
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				// No expectations needed as no ready pods
			},
			expectedError: true,
		},
		{
			name: "single ready pod",
			pods: &utils.PodArray{Pods: []*v1.Pod{{
				Status: v1.PodStatus{
					PodIP:      "1.2.3.4",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			}}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router, but only one pod is ready so Route should not be called
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				// Explicitly set expectation that Route should not be called
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError: false,
			expectedPodIP: "1.2.3.4:8000",
		},
		{
			name: "single ready pod out of two",
			pods: &utils.PodArray{Pods: []*v1.Pod{{
				Status: v1.PodStatus{
					PodIP:      "8.9.10.11",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			},
				{
					Status: v1.PodStatus{
						PodIP:      "4.5.6.7",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}},
					},
				}}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router, but only one pod is ready so Route should not be called
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				// Explicitly set expectation that Route should not be called
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError: false,
			expectedPodIP: "8.9.10.11:8000",
		},
		{
			name: "multiple ready pods",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			},
			expectedError: false,
			expectedPodIP: "1.2.3.4:8000",
		},
		{
			name: "single external filter",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "sad",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError:  false,
			expectedPodIP:  "1.2.3.4:8000",
			externalFilter: "foo=bar",
		},
		{
			name: "slice external filter",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"env": "prod",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
							"env": "prod",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "2.3.4.5",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError:  false,
			expectedPodIP:  "2.3.4.5:8000",
			externalFilter: "foo=bar,env=prod",
		},
		{
			name: "external filter and route multiple pods",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			},
			expectedError:  false,
			expectedPodIP:  "1.2.3.4:8000",
			externalFilter: "foo=bar",
		},
		{
			name: "external filter use 'in' and route multiple pods",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bug",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			},
			expectedError:  false,
			expectedPodIP:  "1.2.3.4:8000",
			externalFilter: "foo in (bar, bug)",
		},
		{
			name: "external filter use 'not in' and route multiple pods",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bug",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "par",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "2.3.4.5",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError:  false,
			expectedPodIP:  "2.3.4.5:8000",
			externalFilter: "foo notin (bar, bug)",
		},
		{
			name: "external filter use !=",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bug",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError:  false,
			expectedPodIP:  "5.6.7.8:8000",
			externalFilter: "foo!=bar",
		},
		{
			name: "external filter with key exists",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "sad",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Return("1.2.3.4:8000", nil).Once()
			},
			expectedError:  false,
			expectedPodIP:  "1.2.3.4:8000",
			externalFilter: "foo",
		},
		{
			name: "external filter with key not exists",
			pods: &utils.PodArray{Pods: []*v1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"foo": "bar",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "1.2.3.4",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"sad": "sad",
						},
					},
					Status: v1.PodStatus{
						PodIP:      "5.6.7.8",
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
					},
				},
			}},
			mockSetup: func(mockRouter *mockRouter, algo types.RoutingAlgorithm) {
				// Register a mock router that selects a pod from multiple ready pods
				routing.Register(algo, func() (types.Router, error) {
					return mockRouter, nil
				})
				mockRouter.On("Route", mock.Anything, mock.Anything).Unset()
			},
			expectedError:  false,
			expectedPodIP:  "5.6.7.8:8000",
			externalFilter: "!foo",
		},
	}

	for _, tt := range tests {
		// Run each test case as a subtest
		t.Run(tt.name, func(subtest *testing.T) {
			subtest.Parallel() // Run subtests in parallel
			mockRouter := new(mockRouter)
			routingAlgo := types.RoutingAlgorithm(fmt.Sprintf("test-router-%s", tt.name))

			// Set up the mock router and register the routing algorithm for this test
			tt.mockSetup(mockRouter, routingAlgo)
			routing.Init()

			server := &Server{}
			routeCtx := types.NewRoutingContext(context.Background(), routingAlgo, "test-model", "test-message", "test-request", "test-user")

			// Call selectTargetPod and check the result
			podIP, err := server.selectTargetPod(context.Background(), routeCtx, tt.pods, tt.externalFilter)

			if tt.expectedError {
				assert.Error(subtest, err)
			} else {
				assert.NoError(subtest, err)
				assert.Equal(subtest, tt.expectedPodIP, podIP)
			}

			// Ensure all mock expectations are met
			mockRouter.AssertExpectations(subtest)
		})
	}
}

type singleCandidatePolicyRouter struct {
	bypass bool
	called bool
}

func (r *singleCandidatePolicyRouter) BypassSingleCandidate() bool { return r.bypass }

func (r *singleCandidatePolicyRouter) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	r.called = true
	ctx.SetTargetPod(pods.All()[0])
	ctx.SetTargetPort(8000)
	return ctx.TargetAddress(), nil
}

func TestSelectTargetPodHonorsSingleCandidatePolicy(t *testing.T) {
	algorithm := types.RoutingAlgorithm("single-candidate-policy-test")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-a",
			Labels:    map[string]string{"model.aibrix.ai/port": "8000"},
		},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}

	for _, tt := range []struct {
		name       string
		bypass     bool
		wantCalled bool
	}{
		{name: "advisory bypass", bypass: true, wantCalled: false},
		{name: "authoritative evaluation", bypass: false, wantCalled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policyRouter := &singleCandidatePolicyRouter{bypass: tt.bypass}
			manager := routing.NewRouterManager()
			manager.RegisterProvider(algorithm, func(*types.RoutingContext) (types.Router, error) {
				return policyRouter, nil
			})
			fakeCache := &MockCache{}
			server := &Server{cache: fakeCache, routerManager: manager}
			routeCtx := types.NewRoutingContext(context.Background(), algorithm, "model", "", "req", "")
			address, err := server.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: []*v1.Pod{pod}}, "")
			require.NoError(t, err)
			require.Equal(t, "10.0.0.1:8000", address)
			require.Equal(t, tt.wantCalled, policyRouter.called)
		})
	}
}

func TestIsSnapshot(t *testing.T) {
	pods := makeRoutableSnapshotPods(4, nil)
	snap := &utils.PodArray{Pods: pods}

	assert.False(t, isSnapshot(pods, nil))
	assert.True(t, isSnapshot(pods, snap))
	assert.False(t, isSnapshot(pods[:3], snap), "narrowed prefix slice is not the full snapshot")
	assert.False(t, isSnapshot(pods[1:], snap), "offset suffix slice is not the full snapshot")
	assert.False(t, isSnapshot(slices.Clone(pods), snap), "freshly allocated copy is not the snapshot")
	assert.True(t, isSnapshot(nil, &utils.PodArray{}))
}

// TestSelectTargetPod_PreservesSharedSnapshotOrderConcurrent drives
// selectTargetPod concurrently across all paths where upstream stages may
// return the shared snapshot slice unchanged (K=0, N<=K, exclusive strategies,
// non-candidate-safe session-affinity including fallbackPod's rand.Shuffle,
// empty external-filter) as well as fresh-slice paths (non-empty
// external-filter and K=16 narrowing) on both all-ready and mixed snapshots.
// Run with -race.
func TestSelectTargetPod_PreservesSharedSnapshotOrderConcurrent(t *testing.T) {
	cases := []struct {
		name           string
		n              int
		addUnready     int
		k              int
		algorithm      types.RoutingAlgorithm
		externalFilter string
	}{
		{
			name:      "K=0 least-request all-ready",
			n:         24,
			k:         0,
			algorithm: least.RouterLeastRequest,
		},
		{
			name:       "K=0 least-request mixed ready/unready",
			n:          24,
			addUnready: 6,
			k:          0,
			algorithm:  least.RouterLeastRequest,
		},
		{
			name:      "N<=K least-request",
			n:         8,
			k:         16,
			algorithm: least.RouterLeastRequest,
		},
		{
			name:       "exclusive slo-least-load mixed ready/unready",
			n:          20,
			addUnready: 4,
			k:          16,
			algorithm:  routing.RouterSLOLeastLoad,
		},
		{
			name:      "K=16 non-candidate-safe session-affinity fallbackPod",
			n:         24,
			k:         16,
			algorithm: routing.RouterSessionAffinity,
		},
		{
			name:       "K=0 session-affinity fallbackPod mixed snapshot",
			n:          16,
			addUnready: 4,
			k:          0,
			algorithm:  routing.RouterSessionAffinity,
		},
		{
			// FilterPodsByLabelSelector allocates a fresh slice for non-empty
			// expressions; empty-filter aliasing is exercised by the cases above.
			name:           "fresh-slice external-filter matching all with K=0",
			n:              20,
			k:              0,
			algorithm:      least.RouterLeastRequest,
			externalFilter: "tier=gpu",
		},
		{
			name:           "fresh-slice external-filter matching all with K=16",
			n:              24,
			k:              16,
			algorithm:      least.RouterLeastRequest,
			externalFilter: "tier=gpu",
		},
		{
			name:           "fresh-slice external-filter matching subset with K=0",
			n:              20,
			k:              0,
			algorithm:      least.RouterLeastRequest,
			externalFilter: "subset=even",
		},
		{
			name:      "K=16 least-request narrowed fresh slice",
			n:         40,
			k:         16,
			algorithm: least.RouterLeastRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pods := makeRoutableSnapshotPods(tc.n, map[string]string{"tier": "gpu"})
			for i, pod := range pods {
				if i%2 == 0 {
					pod.Labels["subset"] = "even"
				}
			}
			unreadyAddrs := make(map[string]struct{}, tc.addUnready)
			for i := 0; i < tc.addUnready; i++ {
				ip := fmt.Sprintf("10.99.0.%d", i+1)
				unreadyAddrs[ip+":8000"] = struct{}{}
				pods = append(pods, &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("unready-%02d", i),
						Namespace: "ns",
						Labels:    map[string]string{constants.ModelLabelPort: "8000", "tier": "gpu"},
					},
					Status: v1.PodStatus{
						PodIP:      ip,
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}},
					},
				})
			}

			store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
			rm := routing.NewRouterManagerWithCache(store)
			rm.Init()
			if tc.algorithm == routing.RouterSLOLeastLoad {
				// Register an exclusive router that reorders readyPodList.All() in
				// place, mirroring PD's subset shuffles, on the local RouterManager.
				rm.Register(routing.RouterSLOLeastLoad, func() (types.Router, error) {
					return mutatingExclusiveRouter{}, nil
				})
				rm.Init()
			}
			s := &Server{cache: store, routerManager: rm}

			podsArr, err := store.ListPodsByModel("m")
			require.NoError(t, err)
			arr, ok := podsArr.(*utils.PodArray)
			require.True(t, ok, "expected *utils.PodArray from cache")

			wantAll := slices.Clone(arr.All())
			wantRoutable := slices.Clone(arr.Routable().All())
			require.Len(t, wantRoutable, tc.n)

			var profile *types.ResolvedConfigProfile
			if tc.k > 0 {
				raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, tc.k))
				profile = &types.ResolvedConfigProfile{
					RoutingConfig: raw,
					Routing:       configprofiles.ParseRoutingConfig(raw),
				}
			}

			const workers = 8
			const iters = 40
			var wg sync.WaitGroup
			start := make(chan struct{})
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()
					<-start
					for i := 0; i < iters; i++ {
						reqID := fmt.Sprintf("req-%d-%d", workerID, i)
						ctx := types.NewRoutingContext(context.Background(), tc.algorithm, "m", "hello", reqID, "")
						ctx.ConfigProfile = profile
						addr, err := s.selectTargetPod(context.Background(), ctx, arr, tc.externalFilter)
						ctx.Delete()
						if err != nil {
							t.Errorf("selectTargetPod failed: %v", err)
							return
						}
						if addr == "" {
							t.Errorf("selectTargetPod returned empty target address")
							return
						}
						if _, bad := unreadyAddrs[addr]; bad {
							t.Errorf("selectTargetPod routed to unready pod %s", addr)
							return
						}
					}
				}(w)
			}
			close(start)
			wg.Wait()

			assert.True(t, slices.Equal(arr.All(), wantAll), "shared PodArray.All() order was mutated")
			assert.True(t, slices.Equal(arr.Routable().All(), wantRoutable), "shared PodArray.Routable().All() order was mutated")
		})
	}
}

type mutatingExclusiveRouter struct{}

func (mutatingExclusiveRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	pods := readyPodList.All()
	slices.Reverse(pods)
	ctx.SetTargetPod(pods[0])
	return ctx.TargetAddress(), nil
}

func TestFinishRequest_FinalizesExactlyOnceAfterContextCorruption(t *testing.T) {
	mc := &MockCache{}
	routerCtx := types.NewRoutingContext(
		context.Background(), "random", "m", "", "request-a", "",
	)

	st := &processState{
		routerCtx: routerCtx,
		requestID: "request-a",
		model:     "m",
		traceTerm: 7,
	}

	var recordedContextRequestID string
	mc.On(
		"DoneRequestTrace",
		routerCtx,
		"request-a",
		"m",
		int64(10),
		int64(5),
		int64(7),
	).Run(func(args mock.Arguments) {
		recordedContextRequestID =
			args.Get(0).(*types.RoutingContext).RequestID
	}).Return().Once()

	server := &Server{cache: mc}

	server.finishRequestTrace(st, TokenUsage{
		PromptTokens:     10,
		CompletionTokens: 5,
	})

	// Simulate the pointer being reset for request B.
	routerCtx.RequestID = "request-b"

	// Simulate a second finalization path later in Process.
	server.finishRequestCount(st)

	assert.Equal(t, "request-a", recordedContextRequestID)
	mc.AssertNumberOfCalls(t, "DoneRequestTrace", 1)
	mc.AssertNotCalled(t, "DoneRequestCount",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	mc.AssertExpectations(t)
}

func Test_responseErrorProcessing_ErrorCodeAndMessage(t *testing.T) {
	baseResp := &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_ResponseHeaders{
			ResponseHeaders: &extProcPb.HeadersResponse{
				Response: &extProcPb.CommonResponse{
					HeaderMutation: &extProcPb.HeaderMutation{
						SetHeaders: []*configPb.HeaderValueOption{
							{Header: &configPb.HeaderValue{Key: "x-test", RawValue: []byte("1")}},
						},
					},
				},
			},
		},
	}

	t.Run("401 maps to invalid_api_key and appends httproute error", func(t *testing.T) {
		mockGW := &MockGatewayClient{}
		mockGWV1 := &MockGatewayV1Client{}
		mockHTTP := &MockHTTPRouteClient{}
		mockGW.On("GatewayV1").Return(mockGWV1)
		mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP)
		mockHTTP.On("Get", mock.Anything, "m-router", mock.Anything).Return((*gatewayv1.HTTPRoute)(nil), errors.New("httproute boom"))

		s := &Server{gatewayClient: mockGW, gatewayNamespace: "aibrix-system"}
		out := s.responseErrorProcessing(context.Background(), nil, baseResp, 401, "m", "rid", "Incorrect API key provided")
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			assert.Equal(t, envoyTypePb.StatusCode(401), ir.GetStatus().GetCode())
			var parsed map[string]any
			assert.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj := parsed["error"].(map[string]any)
			assert.Equal(t, util.ErrorTypeAuthentication, errObj["type"])
			assert.Equal(t, ErrorCodeInvalidAPIKey, errObj["code"])
			assert.Contains(t, errObj["message"].(string), "Incorrect API key provided")
			assert.Contains(t, errObj["message"].(string), "httproute boom")
			assert.Len(t, ir.GetHeaders().GetSetHeaders(), 2)
		}

		mockGW.AssertExpectations(t)
		mockGWV1.AssertExpectations(t)
		mockHTTP.AssertExpectations(t)
	})

	t.Run("explicit routing skips httproute on error path", func(t *testing.T) {
		mockGW := &MockGatewayClient{}
		s := &Server{gatewayClient: mockGW, gatewayNamespace: "aibrix-system"}
		rctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "rid", "")
		out := s.responseErrorProcessingWithHeaders(context.Background(), rctx, nil, 404, "m", "rid", `{"detail":"Not Found"}`)
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			var parsed map[string]any
			assert.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj := parsed["error"].(map[string]any)
			assert.Equal(t, `{"detail":"Not Found"}`, errObj["message"])
		}
		mockGW.AssertNotCalled(t, "GatewayV1")
	})

	t.Run("503 maps to service_unavailable", func(t *testing.T) {
		s := &Server{gatewayClient: nil}
		out := s.responseErrorProcessing(context.Background(), nil, baseResp, 503, "m", "rid", "server shutdown")
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			assert.Equal(t, envoyTypePb.StatusCode(503), ir.GetStatus().GetCode())
			var parsed map[string]any
			assert.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj := parsed["error"].(map[string]any)
			assert.Equal(t, util.ErrorTypeOverloaded, errObj["type"])
			assert.Equal(t, ErrorCodeServiceUnavailable, errObj["code"])
		}
	})

	t.Run("500 keeps code null", func(t *testing.T) {
		s := &Server{gatewayClient: nil}
		out := s.responseErrorProcessing(context.Background(), nil, baseResp, 500, "m", "rid", "internal error")
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			assert.Equal(t, envoyTypePb.StatusCode(500), ir.GetStatus().GetCode())
			var parsed map[string]any
			assert.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj := parsed["error"].(map[string]any)
			_, hasCode := errObj["code"]
			assert.True(t, hasCode)
			assert.Nil(t, errObj["code"])
		}
	})

	t.Run("400 with nested upstream error body is not double-wrapped (#2578)", func(t *testing.T) {
		s := &Server{gatewayClient: nil}
		body := `{"error": {"message": "top_p must be in (0, 1], got 2.0.", "type": "BadRequestError", "param": "top_p", "code": 400}}`
		// Provide an explicit-routing ctx so validateHTTPRouteStatus is skipped.
		rctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "rid", "")
		out := s.responseErrorProcessingWithHeaders(context.Background(), rctx, baseResp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders(), 400, "m", "rid", body)
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			assert.Equal(t, envoyTypePb.StatusCode(400), ir.GetStatus().GetCode())
			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj, ok := parsed["error"].(map[string]any)
			require.True(t, ok, "expected nested error object, got: %s", ir.GetBody())
			assert.Equal(t, "top_p must be in (0, 1], got 2.0.", errObj["message"])
			assert.Equal(t, "BadRequestError", errObj["type"])
			assert.Equal(t, "top_p", errObj["param"])
			assert.EqualValues(t, 400, errObj["code"])
		}
	})

	t.Run("400 with non-error body falls back to string wrap", func(t *testing.T) {
		s := &Server{gatewayClient: nil}
		rctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "rid", "")
		out := s.responseErrorProcessingWithHeaders(context.Background(), rctx, nil, 400, "m", "rid", "plain text failure")
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj := parsed["error"].(map[string]any)
			assert.Equal(t, "plain text failure", errObj["message"])
			assert.Equal(t, util.ErrorTypeInvalidRequest, errObj["type"])
		}
	})

	// Header status wins over a semantic (string) body "code". The upstream body carries
	// code:"invalid_api_key", but the gateway observed a 401 header status; the HTTP status
	// must stay 401 and the string code is preserved verbatim in the body. Regression guard
	// for the unified status-precedence rule.
	t.Run("401 header status wins over semantic string body code", func(t *testing.T) {
		s := &Server{gatewayClient: nil}
		rctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "rid", "")
		body := `{"error": {"message": "invalid api key", "type": "authentication_error", "param": null, "code": "invalid_api_key"}}`
		out := s.responseErrorProcessingWithHeaders(context.Background(), rctx, nil, 401, "m", "rid", body)
		ir := out.GetImmediateResponse()
		if assert.NotNil(t, ir) {
			assert.Equal(t, envoyTypePb.StatusCode(401), ir.GetStatus().GetCode())
			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(ir.GetBody()), &parsed))
			errObj, ok := parsed["error"].(map[string]any)
			require.True(t, ok, "expected nested error object, got: %s", ir.GetBody())
			assert.Equal(t, "invalid api key", errObj["message"])
			assert.Equal(t, "authentication_error", errObj["type"])
			assert.Equal(t, "invalid_api_key", errObj["code"])
		}
	})
}

func TestHandleProcessingRequest_ResponseBody_ErrorFromPreviousStage_UsesErrorProcessor(t *testing.T) {
	s := &Server{} // standalone mode; validateHTTPRouteStatus is skipped in error processor

	st := &processState{
		ctx:           context.Background(),
		requestID:     "rid",
		model:         "m",
		isRespError:   true,
		respErrorCode: 401,
		lastRespHeaders: []*configPb.HeaderValueOption{
			{Header: &configPb.HeaderValue{Key: "x-test", RawValue: []byte("1")}},
		},
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"error":"boom"}`),
				EndOfStream: true,
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	require.Nil(t, resp.GetImmediateResponse())
	body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
	assert.Contains(t, string(body), "boom")
	assert.Equal(t, 401, st.respErrorCode)
	assert.True(t, st.completed)
	// metricLabel should be set for response body processing
	assert.Equal(t, gatewayRespBody, st.metricLabel)
}

// TestHandleProcessingRequest_Non200ResponseHeadersThenErrorBody is the end-to-end
// reproduction for #2578: an upstream engine (vLLM / SGLang) returns a non-2xx status
// with an OpenAI-style error body. The prior fix only normalized error bodies on the
// 200 path (processLanguageResponse), so this non-200 path must normalize too,
// otherwise the raw upstream JSON gets double-wrapped into error.message.
func TestHandleProcessingRequest_Non200ResponseHeadersThenErrorBody(t *testing.T) {
	testPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      "1.2.3.4",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	testCache := cache.NewWithPodsForTest([]*v1.Pod{testPod}, "test-model")
	s := &Server{cache: testCache}

	requestID := "req-2578"
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()
	routerCtx.SetTargetPod(testPod)

	st := &processState{
		ctx:       context.Background(),
		routerCtx: routerCtx,
		requestID: requestID,
		model:     "test-model",
		stream:    false,
	}

	// 1) Upstream returns :status 400.
	headersReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{
					Headers: []*configPb.HeaderValue{
						{Key: ":status", RawValue: []byte("400")},
					},
				},
			},
		},
	}
	resp, err := s.handleProcessingRequest(st, headersReq)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.True(t, st.isRespError, "expected isRespError=true after non-200 response header")
	assert.Equal(t, 400, st.respErrorCode)

	// 2) Upstream error body arrives. This is the exact #2578 payload.
	errorBody := `{"error": {"message": "top_p must be in (0, 1], got 2.0. (parameter=top_p, value=2.0)", "type": "BadRequestError", "param": "top_p", "code": 400}}`
	bodyReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(errorBody),
				EndOfStream: true,
			},
		},
	}

	resp, err = s.handleProcessingRequest(st, bodyReq)
	assert.NoError(t, err)
	require.Nil(t, resp.GetImmediateResponse())
	body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
	assert.Equal(t, 400, st.respErrorCode)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(body, &parsed))
	errObj, ok := parsed["error"].(map[string]any)
	require.True(t, ok, "expected nested error object, got: %s", body)
	// The upstream message must not be wrapped into a stringified JSON.
	assert.Equal(t, "top_p must be in (0, 1], got 2.0. (parameter=top_p, value=2.0)", errObj["message"])
	assert.Equal(t, "BadRequestError", errObj["type"])
	assert.Equal(t, "top_p", errObj["param"])
	assert.EqualValues(t, 400, errObj["code"])
	assert.Equal(t, gatewayRespBody, st.metricLabel)
}

func TestHandleProcessingRequest_ResponseBody_SuccessMarksCompletionAndEmitsSuccessMetric(t *testing.T) {
	// Use real in-memory cache for underlying HandleResponseBody logic.
	// Register a pod for "test-model" so DoneRequestTrace finds a non-nil OutputPredictor.
	testPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      "1.2.3.4",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	testCache := cache.NewWithPodsForTest([]*v1.Pod{testPod}, "test-model")
	s := &Server{
		cache: testCache,
	}

	requestID := "test-req-id"
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	st := &processState{
		ctx:       context.Background(),
		routerCtx: routerCtx,
		requestID: requestID,
		model:     "test-model",
		stream:    false,
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`),
				EndOfStream: true,
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.GetResponseBody())
	assert.True(t, st.completed, "expected processState.completed to be true")
	assert.True(t, st.isGatewayRspDone, "expected gateway response to be marked done exactly once")
	assert.Equal(t, gatewayRespBody, st.metricLabel)
}

// TestHandleProcessingRequest_ResponseBody_NotYetCompleted covers the ResponseBody switch
// case when the stream is still in progress (EndOfStream=false). The response is returned
// but completed stays false and the success metric is not emitted yet.
func TestHandleProcessingRequest_ResponseBody_NotYetCompleted(t *testing.T) {
	// No cache interaction expected: DoneRequestTrace is only called when complete transitions to true.
	s := &Server{}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", "req-rb-partial", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	st := &processState{
		ctx:       context.Background(),
		routerCtx: routerCtx,
		requestID: "req-rb-partial",
		model:     "test-model",
		stream:    false,
		completed: false,
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"id":"chunk-1"}`),
				EndOfStream: false,
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.GetResponseBody(), "expected a body response for partial data")
	assert.False(t, st.completed, "stream should not be marked complete before EndOfStream")
	assert.False(t, st.isGatewayRspDone)
	assert.Equal(t, gatewayRespBody, st.metricLabel)
}

func TestHandleProcessingRequest_ChunkedUpstreamError(t *testing.T) {
	const nested = `{"error":{"message":"invalid parameter","type":"invalid_request_error","param":"top_p","code":400}}`
	for _, tc := range []struct {
		name    string
		chunks  []string
		message string
	}{
		{"single chunk", []string{nested}, "invalid parameter"},
		{"empty end chunk", []string{nested, ""}, "invalid parameter"},
		{"split JSON", []string{nested[:25], nested[25:70], nested[70:]}, "invalid parameter"},
		{"empty initial chunk", []string{"", nested, ""}, "invalid parameter"},
		{"flat error", []string{`{"message":"invalid `, `parameter","type":"invalid_request_error"}`}, "invalid parameter"},
		{"plain text", []string{"invalid ", "parameter", ""}, "invalid parameter"},
		{"empty body", []string{""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counters := captureCounters(t)
			server := &Server{}
			st := &processState{
				ctx: context.Background(), requestID: "chunked-error", model: "m",
				routerCtx:   types.NewRoutingContext(context.Background(), "random", "m", "", "chunked-error", ""),
				isRespError: true, respErrorCode: http.StatusBadRequest,
			}
			defer st.routerCtx.Delete()
			defer st.releaseModelInFlight()
			var downstream []byte
			for i, chunk := range tc.chunks {
				final := i == len(tc.chunks)-1
				resp, err := server.handleProcessingRequest(st, errorBodyChunk(chunk, final))
				require.NoError(t, err)
				require.Nil(t, resp.GetImmediateResponse(), "a local reply after streamed headers can reset the response")
				body := resp.GetResponseBody().GetResponse()
				require.NotNil(t, body)
				mutation := body.GetBodyMutation()
				require.NotNil(t, mutation, "unmodified chunks would leak partial upstream JSON")
				if !mutation.GetClearBody() {
					downstream = append(downstream, mutation.GetBody()...)
				}
				assert.Equal(t, final, st.completed)
				if final {
					assert.Nil(t, st.respErrorBody, "release the completed error buffer")
					headers := body.GetHeaderMutation().GetSetHeaders()
					require.NotEmpty(t, headers, "final chunk must retain buffered/empty-response header mutations")
					foundJSON := false
					for _, h := range headers {
						if strings.EqualFold(h.GetHeader().GetKey(), "content-type") {
							foundJSON = true
							assert.Empty(t, h.Header.GetValue())
							assert.Equal(t, []byte("application/json"), h.Header.GetRawValue())
							assert.Equal(t, configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD, h.GetAppendAction())
						}
					}
					require.True(t, foundJSON, "final chunk must set JSON Content-Type through RawValue")
				}
				if !final {
					assert.Empty(t, downstream)
					assert.Empty(t, requestOutcomeCounters(counters()))
				}
			}
			var parsed struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(downstream, &parsed))
			assert.Equal(t, tc.message, parsed.Error.Message)
			if tc.chunks[0] == nested || tc.name == "split JSON" || tc.name == "empty initial chunk" {
				assert.JSONEq(t, nested, string(downstream))
			}
			outcomes := requestOutcomeCounters(counters())
			require.Len(t, outcomes, 1)
			assert.Equal(t, metrics.GatewayRequestModelFailTotal, outcomes[0].name)
			assert.Equal(t, "400", outcomes[0].labels["status_code"])
			// A queued chunk after completion must not generate another error or metric.
			resp, err := server.handleProcessingRequest(st, errorBodyChunk("", true))
			require.NoError(t, err)
			assert.Nil(t, resp.GetImmediateResponse())
			assert.True(t, resp.GetResponseBody().GetResponse().GetBodyMutation().GetClearBody())
			assert.Len(t, requestOutcomeCounters(counters()), 1)
		})
	}
}

func TestHandleProcessingRequest_ErrorBodyRetentionIsBounded(t *testing.T) {
	counters := captureCounters(t)
	server := &Server{}
	st := &processState{
		ctx: context.Background(), requestID: "large-error", model: "m",
		routerCtx:   types.NewRoutingContext(context.Background(), "random", "m", "", "large-error", ""),
		isRespError: true, respErrorCode: http.StatusBadGateway,
	}
	defer st.routerCtx.Delete()
	defer st.releaseModelInFlight()
	// Reuse a large incoming chunk: retention must depend on the error limit,
	// not the total upstream response size.
	chunk := strings.Repeat("x", 1024*1024)
	for i := 0; i < 6; i++ {
		resp, err := server.handleProcessingRequest(st, errorBodyChunk(chunk, false))
		require.NoError(t, err)
		require.True(t, resp.GetResponseBody().GetResponse().GetBodyMutation().GetClearBody())
		require.LessOrEqual(t, len(st.respErrorBody), 64*1024)
	}
	resp, err := server.handleProcessingRequest(st, errorBodyChunk("", true))
	require.NoError(t, err)
	var result struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody(), &result))
	assert.True(t, strings.HasPrefix(result.Error.Message, strings.Repeat("x", 64*1024)))
	assert.Contains(t, result.Error.Message, "upstream error body truncated")
	assert.Less(t, len(result.Error.Message), 64*1024+128)
	assert.Nil(t, st.respErrorBody)
	require.Len(t, requestOutcomeCounters(counters()), 1)
	assert.Equal(t, "502", requestOutcomeCounters(counters())[0].labels["status_code"])
}

func TestHandleProcessingRequest_ErrorEndsOnHeaders(t *testing.T) {
	counters := captureCounters(t)
	ctx := types.NewRoutingContext(context.Background(), "random", "m", "", "headers-only", "")
	defer ctx.Delete()
	mc := &MockCache{}
	mc.On("DoneRequestCount", ctx, "headers-only", "m", int64(0)).Return().Once()
	server := &Server{cache: mc}
	st := &processState{ctx: context.Background(), routerCtx: ctx, requestID: "headers-only", model: "m"}
	defer st.releaseModelInFlight()
	req := newVideoResponseHeadersRequest("400")
	req.GetResponseHeaders().EndOfStream = true
	resp, err := server.handleProcessingRequest(st, req)
	require.NoError(t, err)
	immediate := resp.GetImmediateResponse()
	require.NotNil(t, immediate, "no body callback is available to finish this error")
	assert.Equal(t, 400, int(immediate.GetStatus().GetCode()))
	assert.JSONEq(t, `{"error":{"message":"","type":"invalid_request_error","code":null,"param":null}}`, immediate.GetBody())
	assert.True(t, st.completed)
	require.Len(t, requestOutcomeCounters(counters()), 1)
	assert.Equal(t, "400", requestOutcomeCounters(counters())[0].labels["status_code"])
	mc.AssertExpectations(t)
}

// TestHandleProcessingRequest_ResponseHeaders_200 covers the ResponseHeaders switch case
// when the upstream returns 200 OK. No error is raised and isRespError stays false.
func TestHandleProcessingRequest_ResponseHeaders_200(t *testing.T) {
	s := &Server{} // no cache needed — DoneRequestCount is only called on non-200

	st := &processState{
		ctx:       context.Background(),
		requestID: "req-rh-200",
		model:     "test-model",
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{
					Headers: []*configPb.HeaderValue{
						{Key: ":status", RawValue: []byte("200")},
					},
				},
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Nil(t, resp.GetImmediateResponse(), "expected no ImmediateResponse for 200 OK")
	assert.False(t, st.isRespError)
	assert.Equal(t, gatewayRespHeaders, st.metricLabel)
}

// TestHandleProcessingRequest_ResponseHeaders_NonOK covers the ResponseHeaders switch case
// when the upstream returns a non-200 status. HandleResponseHeaders calls DoneRequestCount
// and handleProcessingRequest transforms the response into an ImmediateResponse.
func TestHandleProcessingRequest_ResponseHeaders_NonOK(t *testing.T) {
	mc := &MockCache{}
	mc.On("DoneRequestCount", (*types.RoutingContext)(nil), "req-rh-401", "m", int64(0)).Return()

	s := &Server{
		cache:         mc,
		gatewayClient: nil, // standalone — validateHTTPRouteStatus skipped
	}

	st := &processState{
		ctx:       context.Background(),
		requestID: "req-rh-401",
		model:     "m",
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{
					Headers: []*configPb.HeaderValue{
						{Key: ":status", RawValue: []byte("401")},
					},
				},
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	if assert.NotNil(t, resp) {
		imm := resp.GetImmediateResponse()
		assert.NotNil(t, imm, "expected ImmediateResponse for non-200 response header")
		assert.Equal(t, envoyTypePb.StatusCode(401), imm.GetStatus().GetCode())
	}
	assert.True(t, st.isRespError)
	assert.True(t, st.completed, "header-stage local replies must finish processing")
	assert.Equal(t, 401, st.respErrorCode)
	assert.Equal(t, gatewayRespHeaders, st.metricLabel)

	mc.AssertExpectations(t)
}

// TestHandleProcessingRequest_RequestBody_ModelNotFound covers the RequestBody switch case
// when the model extracted from the body does not exist in the cache. The handler returns an
// immediate 400 response and sets metricLabel to gatewayReqBody.
func TestHandleProcessingRequest_RequestBody_ModelNotFound(t *testing.T) {
	mc := &MockCache{}
	mc.On("HasModel", "no-such-model").Return(false)

	s := &Server{cache: mc}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "", "", "req-rb-1", "")
	routerCtx.ReqPath = PathChatCompletions

	st := &processState{
		ctx:       context.Background(),
		routerCtx: routerCtx,
		requestID: "req-rb-1",
		model:     "",
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	if assert.NotNil(t, resp) {
		assert.NotNil(t, resp.GetImmediateResponse(), "expected 400 ImmediateResponse for missing model")
		assert.Equal(t, envoyTypePb.StatusCode(400), resp.GetImmediateResponse().GetStatus().GetCode())
	}
	assert.Equal(t, gatewayReqBody, st.metricLabel)
	assert.Equal(t, "no-such-model", st.model)

	mc.AssertExpectations(t)
}

func TestHandleProcessingRequest_RequestHeaders_SetsRoutingContext(t *testing.T) {
	s := &Server{}
	st := &processState{
		ctx:       context.Background(),
		requestID: "test-req-id",
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{
					Headers: []*configPb.HeaderValue{},
				},
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "gateway_req_headers", st.metricLabel)
	if assert.NotNil(t, st.routerCtx) {
		assert.NotEqual(t, st.routerCtx, st.ctx)
	}
	assert.Equal(t, "", st.model)
}

func TestModelInFlightTracking(t *testing.T) {
	var gauges []map[string]string
	originalIncFn := metrics.IncGaugeMetricFnForTest
	originalDecFn := metrics.DecGaugeMetricFnForTest
	defer func() {
		metrics.IncGaugeMetricFnForTest = originalIncFn
		metrics.DecGaugeMetricFnForTest = originalDecFn
	}()
	recordFn := func(dir string) func(name string, help string, labelNames []string, labelValues ...string) {
		return func(name string, help string, labelNames []string, labelValues ...string) {
			if name != metrics.GatewayModelInFlight {
				return
			}
			labels := make(map[string]string, len(labelNames))
			for i, ln := range labelNames {
				labels[ln] = labelValues[i]
			}
			labels["_dir"] = dir
			gauges = append(gauges, labels)
		}
	}
	metrics.IncGaugeMetricFnForTest = recordFn("inc")
	metrics.DecGaugeMetricFnForTest = recordFn("dec")

	st := &processState{model: "qwen3-8B"}
	st.trackModelInFlight()
	st.trackModelInFlight() // idempotent
	require.Len(t, gauges, 1)
	require.Equal(t, "qwen3-8B", gauges[0]["model"])
	require.Equal(t, "inc", gauges[0]["_dir"])

	st.releaseModelInFlight()
	st.releaseModelInFlight() // idempotent
	require.Len(t, gauges, 2)
	require.Equal(t, "dec", gauges[1]["_dir"])
}

func TestModelInFlightTracking_LoraAdapter(t *testing.T) {
	var gauges []map[string]string
	originalIncFn := metrics.IncGaugeMetricFnForTest
	originalDecFn := metrics.DecGaugeMetricFnForTest
	defer func() {
		metrics.IncGaugeMetricFnForTest = originalIncFn
		metrics.DecGaugeMetricFnForTest = originalDecFn
	}()
	recordFn := func(dir string) func(name string, help string, labelNames []string, labelValues ...string) {
		return func(name string, help string, labelNames []string, labelValues ...string) {
			if name != metrics.GatewayModelInFlight {
				return
			}
			labels := make(map[string]string, len(labelNames))
			for i, ln := range labelNames {
				labels[ln] = labelValues[i]
			}
			labels["_dir"] = dir
			gauges = append(gauges, labels)
		}
	}
	metrics.IncGaugeMetricFnForTest = recordFn("inc")
	metrics.DecGaugeMetricFnForTest = recordFn("dec")

	st := &processState{
		model:     "hip-adapter",
		routerCtx: &types.RoutingContext{Model: "hip-adapter", BaseModel: "qwen3-8b"},
	}
	st.trackModelInFlight()
	require.Len(t, gauges, 1)
	require.Equal(t, "qwen3-8b", gauges[0]["model"])
	require.Equal(t, "hip-adapter", gauges[0]["lora_adapter"])

	st.releaseModelInFlight()
	require.Len(t, gauges, 2)
	require.Equal(t, "qwen3-8b", gauges[1]["model"])
	require.Equal(t, "hip-adapter", gauges[1]["lora_adapter"])
}

func TestModelInFlightTracking_ModelChange(t *testing.T) {
	var gauges []map[string]string
	originalIncFn := metrics.IncGaugeMetricFnForTest
	originalDecFn := metrics.DecGaugeMetricFnForTest
	defer func() {
		metrics.IncGaugeMetricFnForTest = originalIncFn
		metrics.DecGaugeMetricFnForTest = originalDecFn
	}()
	recordFn := func(dir string) func(name string, help string, labelNames []string, labelValues ...string) {
		return func(name string, help string, labelNames []string, labelValues ...string) {
			if name != metrics.GatewayModelInFlight {
				return
			}
			labels := make(map[string]string, len(labelNames))
			for i, ln := range labelNames {
				labels[ln] = labelValues[i]
			}
			labels["_dir"] = dir
			gauges = append(gauges, labels)
		}
	}
	metrics.IncGaugeMetricFnForTest = recordFn("inc")
	metrics.DecGaugeMetricFnForTest = recordFn("dec")

	st := &processState{model: "inferred-model"}
	st.trackModelInFlight()
	require.Len(t, gauges, 1)
	require.Equal(t, "inferred-model", gauges[0]["model"])
	require.Equal(t, "inc", gauges[0]["_dir"])

	st.model = "actual-model"
	st.trackModelInFlight()
	require.Len(t, gauges, 3)
	require.Equal(t, "inferred-model", gauges[1]["model"])
	require.Equal(t, "dec", gauges[1]["_dir"])
	require.Equal(t, "actual-model", gauges[2]["model"])
	require.Equal(t, "inc", gauges[2]["_dir"])

	st.releaseModelInFlight()
	require.Len(t, gauges, 4)
	require.Equal(t, "actual-model", gauges[3]["model"])
	require.Equal(t, "dec", gauges[3]["_dir"])
}

func TestProcessInFlightMetricLabelContract(t *testing.T) {
	// The pod-local preStop hook requires one series, regardless of model or
	// tenant. Check the real Process emissions so a new label cannot silently
	// make every terminating Pod wait for the full hook timeout.
	originalInc := metrics.IncGaugeMetricFnForTest
	originalDec := metrics.DecGaugeMetricFnForTest
	t.Cleanup(func() {
		metrics.IncGaugeMetricFnForTest = originalInc
		metrics.DecGaugeMetricFnForTest = originalDec
	})
	var updates []int
	capture := func(delta int) func(string, string, []string, ...string) {
		return func(name, help string, labels []string, values ...string) {
			if name != metrics.GatewayInFlight {
				return
			}
			require.Equal(t, []string{"gateway_pod"}, labels)
			require.Equal(t, []string{metrics.GatewayPodName()}, values)
			updates = append(updates, delta)
		}
	}
	metrics.IncGaugeMetricFnForTest = capture(1)
	metrics.DecGaugeMetricFnForTest = capture(-1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (&Server{}).Process(newBlockingProcessServer(ctx))
	require.Error(t, err)
	require.Equal(t, []int{1, -1}, updates)
}

func TestModelListGateDuringInitialDiscovery(t *testing.T) {
	gate := &ModelListGate{}
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	response := httptest.NewRecorder()
	gate.handleListModels(response, request)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.JSONEq(t, `{"error":{"message":"model discovery is unavailable","type":"overloaded_error","code":"service_unavailable","param":null}}`, response.Body.String())

	gate.SetServer(NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: cache.NewForTest()}))
	response = httptest.NewRecorder()
	gate.handleListModels(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"object":"list","data":[]}`, response.Body.String())
}

// TestShutdown_RecordsOutcomeForRoutedRequest pins what a server shutdown does
// to a stream that has already resolved a model: the request is counted as a
// 503 failure, its request accounting is finished exactly once, and the stream
// ends Unavailable. The TestProcess_*Shutdown* tests cover the same exits for
// an idle stream, where there is no model and so nothing to record.
func TestShutdown_RecordsOutcomeForRoutedRequest(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(t *testing.T, s *Server, st *processState, shutdown chan struct{}) error
	}{
		{"before the next receive", func(_ *testing.T, s *Server, st *processState, shutdown chan struct{}) error {
			close(shutdown)
			return s.preRecvCheck(st)
		}},
		{"stream closed (EOF) while draining", func(_ *testing.T, s *Server, st *processState, shutdown chan struct{}) error {
			close(shutdown)
			return s.handleRecvError(st, io.EOF)
		}},
		{"stream cancelled by the forced stop", func(_ *testing.T, s *Server, st *processState, shutdown chan struct{}) error {
			close(shutdown)
			return s.handleRecvError(st, status.Error(codes.Canceled, "context canceled"))
		}},
		{"while a receive is blocked", func(t *testing.T, s *Server, st *processState, shutdown chan struct{}) error {
			// Recv parks until the test ends, so only the shutdown case of
			// processOnce's select can be ready.
			unblock := make(chan struct{})
			t.Cleanup(func() { close(unblock) })
			srv := &mockProcessServer{ctx: st.ctx}
			srv.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).
				Run(func(mock.Arguments) {
					close(shutdown)
					<-unblock
				}).Once()
			return s.processOnce(srv, st)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			counters := captureCounters(t)
			mc := &MockCache{}
			mc.On("DoneRequestCount", mock.Anything, "req-1", "test-model", int64(0)).Return().Once()
			shutdown := make(chan struct{})
			s := newProcessTestServer(shutdown, mc)
			st := &processState{ctx: context.Background(), requestID: "req-1", model: "test-model"}

			err := tt.run(t, s, st, shutdown)

			assert.Equal(t, codes.Unavailable, status.Code(err))
			assert.Contains(t, status.Convert(err).Message(), "server shutdown in progress")
			require.Len(t, counters(), 1)
			assert.Equal(t, metrics.GatewayRequestModelFailTotal, counters()[0].name)
			assert.Equal(t, "test-model", counters()[0].labels["model"])
			assert.Equal(t, "aibrix_gateway_server_shutdown", counters()[0].labels["status"])
			assert.Equal(t, "503", counters()[0].labels["status_code"])
			mc.AssertExpectations(t)
		})
	}
}

// TestShutdown_CancelledContextCountsAsShutdown covers a forced stop seen before the next
// receive: the shutdown and the cancelled context are both ready, and select picks either.
func TestShutdown_CancelledContextCountsAsShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 50; i++ {
		s := newProcessTestServer(closedShutdownCh(), &MockCache{})
		require.Equal(t, codes.Unavailable, status.Code(s.preRecvCheck(&processState{ctx: ctx})))
	}
}

// TestShutdown_KeepsRecordedOutcome verifies that a shutdown neither counts a request twice
// nor turns a completed one into a failure.
func TestShutdown_KeepsRecordedOutcome(t *testing.T) {
	canceled := status.Error(codes.Canceled, "context canceled")
	for _, tt := range []struct {
		name       string
		st         *processState
		run        func(s *Server, st *processState) error
		wantCode   codes.Code
		wantMetric string // empty when nothing more may be counted
	}{
		{"recorded, before the next receive", &processState{isGatewayRspDone: true},
			func(s *Server, st *processState) error { return s.preRecvCheck(st) }, codes.Unavailable, ""},
		{"recorded, stream cancelled", &processState{isGatewayRspDone: true},
			func(s *Server, st *processState) error { return s.handleRecvError(st, canceled) }, codes.Unavailable, ""},
		{"completed, stream cancelled", &processState{completed: true},
			func(s *Server, st *processState) error { return s.handleRecvError(st, canceled) }, codes.Canceled, metrics.GatewayRequestModelSuccessTotal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			counters := captureCounters(t)
			mc := &MockCache{}
			mc.On("DoneRequestCount", mock.Anything, "req-1", "test-model", int64(0)).Return().Once()
			s := newProcessTestServer(closedShutdownCh(), mc)
			st := tt.st
			st.ctx, st.requestID, st.model = context.Background(), "req-1", "test-model"

			require.Equal(t, tt.wantCode, status.Code(tt.run(s, st)))

			if tt.wantMetric == "" {
				require.Empty(t, counters())
			} else {
				require.Len(t, counters(), 1)
				require.Equal(t, tt.wantMetric, counters()[0].name)
			}
			mc.AssertExpectations(t)
		})
	}
}

// TestRoutablePodsFromList covers the three shapes a PodList takes: absent, a
// *utils.PodArray whose cached routable view is reused as the snapshot, and any
// other PodList, which is filtered afresh and has no snapshot.
func TestRoutablePodsFromList(t *testing.T) {
	ready := makeRoutableSnapshotPods(2, nil)
	unready := makeRoutableSnapshotPods(1, nil)[0]
	unready.Name = "unready"
	unready.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	all := []*v1.Pod{ready[0], unready, ready[1]}

	t.Run("nil list", func(t *testing.T) {
		pods, snapshot := routablePodsFromList(nil)
		assert.Nil(t, pods)
		assert.Nil(t, snapshot)
	})

	t.Run("PodArray reuses its routable snapshot", func(t *testing.T) {
		arr := &utils.PodArray{Pods: all}
		pods, snapshot := routablePodsFromList(arr)
		require.NotNil(t, snapshot)
		assert.Same(t, arr.Routable(), snapshot)
		assert.Equal(t, []*v1.Pod{ready[0], ready[1]}, pods)
		assert.True(t, isSnapshot(pods, snapshot), "the returned slice is the snapshot's own backing slice")
	})

	t.Run("other PodList is filtered without a snapshot", func(t *testing.T) {
		pods, snapshot := routablePodsFromList(&customPodList{pods: all})
		assert.Nil(t, snapshot)
		assert.Equal(t, []*v1.Pod{ready[0], ready[1]}, pods)
	})
}

func TestCountRoutablePodsFromList(t *testing.T) {
	unready := makeRoutableSnapshotPods(1, nil)[0]
	unready.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	all := append(makeRoutableSnapshotPods(2, nil), unready)

	assert.Equal(t, 0, countRoutablePodsFromList(nil), "an absent list has no routable pods")
	assert.Equal(t, 2, countRoutablePodsFromList(&utils.PodArray{Pods: all}))
	assert.Equal(t, 2, countRoutablePodsFromList(&customPodList{pods: all}))
}

// TestValidateHTTPRouteStatus_ConcurrentColdCallersShareOneLookup is the
// thundering-herd case the singleflight and the cache re-check inside it exist
// for: many requests for a model whose route is not cached yet cost the API
// server one lookup, not one each.
func TestValidateHTTPRouteStatus_ConcurrentColdCallersShareOneLookup(t *testing.T) {
	const (
		model   = "stampede"
		callers = 64
	)
	route := makeTestHTTPRoute(model, 0, gatewayv1.RouteParentStatus{Conditions: []metav1.Condition{
		makeRouteCond(gatewayv1.RouteConditionAccepted, metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted), 0),
		makeRouteCond(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionTrue, string(gatewayv1.RouteReasonResolvedRefs), 0),
	}})
	client := gatewayfake.NewSimpleClientset(route)
	var lookups atomic.Int32
	client.PrependReactor("get", "httproutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		lookups.Add(1)
		time.Sleep(5 * time.Millisecond) // long enough for the others to arrive while it is in flight
		return false, nil, nil           // fall through to the object tracker
	})
	s := &Server{gatewayClient: client, gatewayNamespace: "aibrix-system", httprouteCacheTTL: time.Minute}

	start := make(chan struct{})
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = s.validateHTTPRouteStatus(context.Background(), model)
		}()
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "caller %d", i)
	}
	assert.Equal(t, int32(1), lookups.Load(), "%d concurrent cold callers must share one HTTPRoute lookup", callers)
}

func TestAsyncJobRegistry_BuildsOnFirstUse(t *testing.T) {
	t.Run("a Server literal gets one registry and keeps it", func(t *testing.T) {
		s := &Server{}
		first := s.asyncJobRegistry()
		require.NotNil(t, first)
		assert.True(t, first == s.asyncJobRegistry(), "the registry is built once, not per call")
	})

	t.Run("a registry installed by the constructor is not replaced", func(t *testing.T) {
		installed := asyncjob.NewAsyncJobRegistryForClient(nil, nil)
		s := &Server{asyncJobs: installed}
		assert.True(t, installed == s.asyncJobRegistry())
	})
}

// TestNewServerWithOptions_RejectsInvalidConfiguration pins the fail-fast
// contract of the constructor: a configuration that cannot work stops the
// gateway at startup instead of surfacing as errors on the first request.
func TestNewServerWithOptions_RejectsInvalidConfiguration(t *testing.T) {
	// MockCache implements neither cache.ReadyModelCache nor cache.VerifiedModelCache.
	plain := &MockCache{}
	for _, tt := range []struct {
		name    string
		options ServerOptions
		env     map[string]string
		want    string
	}{
		{"ready-pods listing needs ready model snapshots",
			ServerOptions{Cache: plain, ModelListMode: ModelListReadyPods}, nil,
			"ready-pods model listing requires a cache that supports ready model snapshots"},
		{"unsupported model-list mode",
			ServerOptions{Cache: cache.NewForTest(), ModelListMode: "bogus"}, nil,
			`unsupported model list mode "bogus"`},
		{"verified listing needs discovery verification",
			ServerOptions{Cache: plain, VerifyModelList: true}, nil,
			"verified model listing requires a cache that supports discovery verification"},
		{"external router configured but unusable",
			ServerOptions{Cache: cache.NewForTest()},
			map[string]string{routing.EnvExternalRouterEndpoint: "file:///tmp/router"},
			"invalid external router configuration"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				NewServerWithOptions(nil, nil, nil, tt.options)
			}()
			require.NotNil(t, recovered, "construction must not succeed")
			assert.Contains(t, fmt.Sprint(recovered), tt.want)
		})
	}
}

func TestProcess_ReportsInFlightToObserver(t *testing.T) {
	var deltas []int
	s := &Server{inFlightObserver: func(delta int) { deltas = append(deltas, delta) }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.Error(t, s.Process(newBlockingProcessServer(ctx)))

	assert.Equal(t, []int{1, -1}, deltas, "the stream is counted in when it opens and out when it ends")
}

// TestProcess_HeadersOnlySuccessRecordsSuccess drives a real request whose
// response is complete on its headers (an empty-body 200). No body callback
// records the outcome, so Process itself must, once, when it ends the stream.
func TestProcess_HeadersOnlySuccessRecordsSuccess(t *testing.T) {
	counters := captureCounters(t)
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}, Status: v1.PodStatus{
		PodIP: "1.2.3.4", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
	}}
	s := &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, "test-model"), shutdownCh: openShutdownCh()}
	srv := &mockProcessServer{ctx: context.Background()}
	for _, req := range []*extProcPb.ProcessingRequest{
		{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
			{Key: ":path", RawValue: []byte(PathChatCompletions)},
			{Key: HeaderRoutingStrategy, RawValue: []byte("random")},
		}}}}},
		{Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{
			Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`),
		}}},
		headersOnlyResponseHeaders("200", true),
	} {
		srv.On("Recv").Return(req, nil).Once()
	}
	srv.On("Send", mock.Anything).Return(nil)

	require.NoError(t, s.Process(srv))

	srv.AssertNumberOfCalls(t, "Recv", 3)
	outcomes := requestOutcomeCounters(counters())
	require.Len(t, outcomes, 1, "exactly one terminal outcome: %+v", outcomes)
	assert.Equal(t, metrics.GatewayRequestModelSuccessTotal, outcomes[0].name)
	assert.Equal(t, "gateway_request_success", outcomes[0].labels["status"])
	assert.Equal(t, "200", outcomes[0].labels["status_code"])
}

// A receive error that is not a gRPC status ends the stream as Unknown. The
// request's accounting is finished only when the request got far enough to
// have a routing context, because that is what AddRequestCount needs.
func TestHandleRecvError_NonGRPCErrorFinishesRoutedRequest(t *testing.T) {
	for _, routed := range []bool{true, false} {
		t.Run(fmt.Sprintf("routed=%t", routed), func(t *testing.T) {
			mc := &MockCache{}
			if routed {
				mc.On("DoneRequestCount", mock.Anything, "req-1", "test-model", int64(0)).Return().Once()
			}
			s := newProcessTestServer(openShutdownCh(), mc)
			st := &processState{ctx: context.Background(), requestID: "req-1", model: "test-model"}
			if routed {
				st.routerCtx = types.NewRoutingContext(context.Background(), "random", "test-model", "", "req-1", "")
				t.Cleanup(st.routerCtx.Delete)
			}

			err := s.handleRecvError(st, errors.New("transport error"))

			assert.Equal(t, codes.Unknown, status.Code(err))
			assert.Contains(t, status.Convert(err).Message(), "transport error")
			mc.AssertExpectations(t)
			if !routed {
				mc.AssertNotCalled(t, "DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

// When the handler cannot answer a message, processOnce ends the stream with
// the handler's error and sends Envoy nothing: the failure is recorded and the
// request's accounting finished by the handler, not by a reply.
func TestProcessOnce_ReturnsHandlerError(t *testing.T) {
	counters := captureCounters(t)
	mc := &MockCache{}
	mc.On("DoneRequestCount", mock.Anything, "req-1", "test-model", int64(0)).Return().Once()
	s := newProcessTestServer(openShutdownCh(), mc)
	ctx := context.Background()
	srv := &mockProcessServer{ctx: ctx}
	// A message with no request set is one the handler cannot answer.
	srv.On("Recv").Return(&extProcPb.ProcessingRequest{}, nil).Once()

	err := s.processOnce(srv, &processState{ctx: ctx, requestID: "req-1", model: "test-model"})

	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), "no response generated")
	srv.AssertNotCalled(t, "Send", mock.Anything)
	require.Len(t, counters(), 1)
	assert.Equal(t, metrics.GatewayRequestModelFailTotal, counters()[0].name)
	assert.Equal(t, "no_response_err", counters()[0].labels["status"])
	assert.Equal(t, "500", counters()[0].labels["status_code"])
	mc.AssertExpectations(t)
}

// A Send that fails because the client already went away is reported to the
// caller and accounted exactly like any other failed send; the cancellation
// and EOF spellings only change how it is logged.
func TestSendProcessingResponse_ClientGoneIsStillAccounted(t *testing.T) {
	for _, sendErr := range []error{context.Canceled, io.EOF, fmt.Errorf("stream: %w", io.EOF)} {
		t.Run(sendErr.Error(), func(t *testing.T) {
			counters := captureCounters(t)
			mc := &MockCache{}
			mc.On("DoneRequestCount", mock.Anything, "req-1", "test-model", int64(0)).Return().Once()
			s := newProcessTestServer(openShutdownCh(), mc)
			st := &processState{ctx: context.Background(), requestID: "req-1", model: "test-model"}
			resp := &extProcPb.ProcessingResponse{}
			srv := &mockProcessServer{ctx: st.ctx}
			srv.On("Send", resp).Return(sendErr).Once()

			err := s.sendProcessingResponse(srv, st, resp)

			assert.ErrorIs(t, err, sendErr)
			require.Len(t, counters(), 1)
			assert.Equal(t, metrics.GatewayRequestModelFailTotal, counters()[0].name)
			assert.Equal(t, "send_envoy_proxy", counters()[0].labels["status"])
			assert.Equal(t, "499", counters()[0].labels["status_code"])
			mc.AssertExpectations(t)
			srv.AssertExpectations(t)
		})
	}
}

// postRouteErrRouter is a router that has state to persist once a pod is
// picked, and whose persistence fails. Route must not run: with one ready pod
// the gateway skips it.
type postRouteErrRouter struct {
	routeFunc
	updates int
}

func (r *postRouteErrRouter) PostRouteUpdate(*types.RoutingContext, types.PodList, *v1.Pod) error {
	r.updates++
	return errors.New("redis unavailable")
}

func TestSelectTargetPod_SelectionErrors(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod-a", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	pods := &utils.PodArray{Pods: []*v1.Pod{pod}}
	newRouteCtx := func(algorithm types.RoutingAlgorithm) *types.RoutingContext {
		return types.NewRoutingContext(context.Background(), algorithm, "model", "", "req", "")
	}

	t.Run("an external filter that does not parse fails the request", func(t *testing.T) {
		s := &Server{cache: &MockCache{}, routerManager: routing.NewRouterManager()}
		address, err := s.selectTargetPod(context.Background(), newRouteCtx("random"), pods, "env in (")
		assert.Empty(t, address)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "filter pods by label selector failed")
	})

	t.Run("an unregistered strategy is reported rather than replaced", func(t *testing.T) {
		s := &Server{cache: &MockCache{}, routerManager: routing.NewRouterManager()}
		address, err := s.selectTargetPod(context.Background(), newRouteCtx("no-such-router"), pods, "")
		assert.Empty(t, address)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported router strategy")
	})

	t.Run("a failed post-route update does not fail routing", func(t *testing.T) {
		algorithm := types.RoutingAlgorithm("post-route-update-error-test")
		router := &postRouteErrRouter{routeFunc: func(*types.RoutingContext, types.PodList) (string, error) {
			return "", errors.New("Route must not run on the single-candidate path")
		}}
		manager := routing.NewRouterManager()
		manager.RegisterProvider(algorithm, func(*types.RoutingContext) (types.Router, error) { return router, nil })
		s := &Server{cache: &MockCache{}, routerManager: manager}
		routeCtx := newRouteCtx(algorithm)

		address, err := s.selectTargetPod(context.Background(), routeCtx, pods, "")

		require.NoError(t, err)
		assert.Equal(t, "10.0.0.1:8000", address)
		assert.Same(t, pod, routeCtx.TargetPod())
		assert.Equal(t, 1, router.updates)
	})
}

// TargetPod blocks until routing finishes, and is nil when routing ended in an
// error. The encode stage then has no engine to prepare media for and must not
// reach for one.
func TestEncodeMedia_SkipsWhenRoutingFailed(t *testing.T) {
	s := &Server{encodeExecutor: newEncodeExecutor()}
	routeCtx := types.NewRoutingContext(context.Background(), "random", "model", "", "req", "")
	routeCtx.SetError(errors.New("no pod could be chosen"))
	encoder := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "encoder", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.9"},
	}

	assert.NotPanics(t, func() { s.encodeMedia(routeCtx, []*v1.Pod{encoder}, true) })
	assert.Nil(t, routeCtx.TargetPod())
}

// With no routing strategy in the request, an upstream error that carries no
// message of its own is explained by the model's HTTPRoute error.
func TestResponseErrorProcessing_PayloadTooLargeSkipsHTTPRoute(t *testing.T) {
	for _, model := range []string{"", "m"} {
		client := &MockGatewayClient{}
		s := &Server{gatewayClient: client}
		out := s.responseErrorProcessingWithHeaders(context.Background(), nil, nil, http.StatusRequestEntityTooLarge, model, "rid", "Payload Too Large")
		immediate := out.GetImmediateResponse()
		require.NotNil(t, immediate)
		assert.Equal(t, envoyTypePb.StatusCode(413), immediate.GetStatus().GetCode())
		assert.JSONEq(t, `{"error":{"message":"Payload Too Large","type":"api_error","code":null,"param":null}}`, immediate.GetBody())
		client.AssertNotCalled(t, "GatewayV1")
	}
}

func TestResponseErrorProcessing_EmptyMessageUsesHTTPRouteError(t *testing.T) {
	mockGW := &MockGatewayClient{}
	mockGWV1 := &MockGatewayV1Client{}
	mockHTTP := &MockHTTPRouteClient{}
	mockGW.On("GatewayV1").Return(mockGWV1)
	mockGWV1.On("HTTPRoutes", "aibrix-system").Return(mockHTTP)
	mockHTTP.On("Get", mock.Anything, "m-router", mock.Anything).Return((*gatewayv1.HTTPRoute)(nil), errors.New("httproute boom"))
	s := &Server{gatewayClient: mockGW, gatewayNamespace: "aibrix-system"}

	out := s.responseErrorProcessingWithHeaders(context.Background(), nil, nil, 503, "m", "rid", "")

	immediate := out.GetImmediateResponse()
	require.NotNil(t, immediate)
	assert.Equal(t, envoyTypePb.StatusCode(503), immediate.GetStatus().GetCode())
	assert.Contains(t, immediate.GetBody(), "httproute boom")
}

// failingResponseWriter is a response whose client went away: every write fails.
type failingResponseWriter struct {
	http.ResponseWriter
	writes int
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("client went away")
}

func TestHandleListModels_SurvivesAWriteFailure(t *testing.T) {
	s := &Server{cache: cache.NewForTest()}
	recorder := httptest.NewRecorder()
	w := &failingResponseWriter{ResponseWriter: recorder}

	assert.NotPanics(t, func() {
		s.handleListModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	})

	assert.Equal(t, 1, w.writes, "the response was attempted once and not retried")
	assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
}

func TestStartHTTPServer(t *testing.T) {
	t.Run("a second start keeps the running listener", func(t *testing.T) {
		s := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: cache.NewForTest()})
		t.Cleanup(s.Shutdown)
		require.NoError(t, s.StartHTTPServer("127.0.0.1:0"))
		first := s.httpServer
		require.NotNil(t, first)

		require.NoError(t, s.StartHTTPServer("127.0.0.1:0"))

		assert.Same(t, first, s.httpServer)
	})

	t.Run("an address already in use is reported and nothing is kept", func(t *testing.T) {
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = busy.Close() })
		s := &Server{cache: cache.NewForTest()}

		err = s.StartHTTPServer(busy.Addr().String())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to listen")
		assert.Nil(t, s.httpServer)
	})
}

// freeLocalAddr returns a loopback address that was free a moment ago, for a
// listener whose bound port the code under test does not expose.
func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestModelListGate_RejectsNonGETWhileDiscovering(t *testing.T) {
	gate := &ModelListGate{}
	response := httptest.NewRecorder()

	gate.handleListModels(response, httptest.NewRequest(http.MethodPost, "/v1/models", nil))

	assert.Equal(t, http.StatusMethodNotAllowed, response.Code)
	assert.Equal(t, "application/json", response.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"error":"method not allowed"}`, response.Body.String())
}

func TestModelListGate_StartReportsAnAddressInUse(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })
	gate := &ModelListGate{}

	err = gate.StartHTTPServer(busy.Addr().String())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to listen")
	assert.Nil(t, gate.httpServer, "a listener that never started must not be kept to stop later")
}

// TestModelListGate_ListenerLifecycle follows the early listener through its
// life: it answers 503 before discovery, serves the model list once the server
// is published, ignores a second start, and is gone after Shutdown.
func TestModelListGate_ListenerLifecycle(t *testing.T) {
	addr := freeLocalAddr(t)
	gate := &ModelListGate{}
	require.NoError(t, gate.StartHTTPServer(addr))
	t.Cleanup(gate.Shutdown)
	first := gate.httpServer
	require.NotNil(t, first)
	require.NoError(t, gate.StartHTTPServer(addr), "a second start is a no-op")
	assert.Same(t, first, gate.httpServer)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	get := func() (int, string, error) {
		resp, err := client.Get("http://" + addr + "/v1/models")
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), err
	}

	code, _, err := get()
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, code)

	server := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: cache.NewForTest()})
	t.Cleanup(server.Shutdown)
	gate.SetServer(server)
	code, body, err := get()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"object":"list","data":[]}`, body)

	gate.Shutdown()
	_, _, err = get()
	assert.Error(t, err, "the listener must be closed after Shutdown")
}

func TestModelListGate_ShutdownWithoutAListener(t *testing.T) {
	var absent *ModelListGate
	assert.NotPanics(t, absent.Shutdown, "a nil gate")
	assert.NotPanics(t, (&ModelListGate{}).Shutdown, "a gate that never started")
}

// blockingListCache parks model listing until released, so a request to the
// model-list listener stays in flight for as long as a test wants.
type blockingListCache struct {
	*cache.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingListCache() *blockingListCache {
	return &blockingListCache{Store: cache.NewForTest(), entered: make(chan struct{}), release: make(chan struct{})}
}

func (c *blockingListCache) ListModels() []string {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return nil
}

// TestShutdown_LogsWhenTheListenerDoesNotDrain: Shutdown gives the HTTP
// listener five seconds to finish its in-flight requests and then gives up. It
// must still return, and say why it stopped waiting. Both listeners are shut
// down together, so the test waits out the deadline once.
func TestShutdown_LogsWhenTheListenerDoesNotDrain(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out Shutdown's five-second drain deadline")
	}
	logs := captureKlog(t, "0")
	serverCache, gateCache := newBlockingListCache(), newBlockingListCache()
	releaseAll := sync.OnceFunc(func() {
		close(serverCache.release)
		close(gateCache.release)
	})
	t.Cleanup(releaseAll)

	server := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: serverCache})
	t.Cleanup(server.Shutdown)
	gateServer := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: gateCache})
	t.Cleanup(gateServer.Shutdown)
	gate := &ModelListGate{}
	gate.SetServer(gateServer)

	serverAddr, gateAddr := freeLocalAddr(t), freeLocalAddr(t)
	require.NoError(t, server.StartHTTPServer(serverAddr))
	require.NoError(t, gate.StartHTTPServer(gateAddr))

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	var inflight sync.WaitGroup
	for _, addr := range []string{serverAddr, gateAddr} {
		inflight.Add(1)
		go func() {
			defer inflight.Done()
			if resp, err := client.Get("http://" + addr + "/v1/models"); err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	<-serverCache.entered
	<-gateCache.entered

	start := time.Now()
	var stopped sync.WaitGroup
	for _, stop := range []func(){server.Shutdown, gate.Shutdown} {
		stopped.Add(1)
		go func() {
			defer stopped.Done()
			stop()
		}()
	}
	stopped.Wait()

	assert.GreaterOrEqual(t, time.Since(start), 4*time.Second, "Shutdown must wait for in-flight requests before giving up")
	out := logs()
	assert.Contains(t, out, "Error stopping HTTP server")
	assert.Contains(t, out, "Error stopping model-list HTTP server")
	assert.Contains(t, out, "context deadline exceeded")

	releaseAll()
	inflight.Wait()
}

const uninitializedCacheChildEnv = "AIBRIX_TEST_NEW_SERVER_UNINITIALIZED_CACHE"

// TestNewServerWithOptions_PanicsWhenCacheIsNotInitialized: with no cache
// injected the constructor takes the process-global one, and refuses to build a
// server around a cache that was never initialized. Other tests in this binary
// initialize the global cache and it cannot be reset, so the check runs in a
// fresh process of this same test binary.
func TestNewServerWithOptions_PanicsWhenCacheIsNotInitialized(t *testing.T) {
	if os.Getenv(uninitializedCacheChildEnv) == "1" {
		NewServerWithOptions(nil, nil, nil, ServerOptions{})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNewServerWithOptions_PanicsWhenCacheIsNotInitialized$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), uninitializedCacheChildEnv+"=1")
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the constructor must not return when the global cache was never initialized:\n%s", out)
	assert.Contains(t, string(out), "cache is not initialized")
}

func gatherPerfCounterSum(t *testing.T, reg *prometheus.Registry, metricName string, matchLabels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var sum float64
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := true
			for k, want := range matchLabels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == want {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if matched {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func TestServerProcess_PerformanceCollectorConservationAndExitPaths(t *testing.T) {
	// 1. Disabled collector registers zero aibrix_perf_* series.
	disabledReg := prometheus.NewPedanticRegistry()
	require.Nil(t, telemetry.NewPerformanceCollector(telemetry.Config{Enabled: false, Registerer: disabledReg}, nil))
	mfs, err := disabledReg.Gather()
	require.NoError(t, err)
	require.Empty(t, mfs)

	reg := prometheus.NewPedanticRegistry()
	mockCache := new(MockCache)
	mockCache.On("HasModel", "lora-1").Return(true)
	mockCache.On("ModelBaseModel", "lora-1").Return("base-llm", true)
	mockCache.On("HasModel", "m-ok").Return(true)
	mockCache.On("ModelBaseModel", "m-ok").Return("", false)
	mockCache.On("ListPodsByModel", mock.Anything).Return(&utils.PodArray{Pods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-0",
				Namespace: "default",
				Labels: map[string]string{
					constants.ModelLabelEngine: "vllm",
				},
			},
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name: "vllm",
					Args: []string{"-tp", "2", "--quantization", "fp8"},
				}},
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: "10.0.0.1",
				Conditions: []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionTrue},
				},
			},
		},
	}}, nil)
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).Return(&metrics.SimpleMetricValue{Value: 1}, nil)
	mockCache.On("GetPodRunningRequests", mock.Anything, mock.Anything).Return(int64(1), nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1))
	mockCache.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockCache.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	pc := telemetry.NewPerformanceCollector(telemetry.Config{
		Enabled:    true,
		Registerer: reg,
	}, mockCache)
	s := newProcessTestServer(openShutdownCh(), mockCache)
	s.perfCollector = pc
	s.routerManager = routing.NewRouterManagerWithCache(mockCache)
	s.routerManager.Init()
	defer pc.Close()

	makeReqHeaders := func(path, strategy string) *extProcPb.ProcessingRequest {
		headers := []*configPb.HeaderValue{
			{Key: ":path", RawValue: []byte(path)},
			{Key: ":method", RawValue: []byte("POST")},
		}
		if strategy != "" {
			headers = append(headers, &configPb.HeaderValue{Key: "routing-strategy", RawValue: []byte(strategy)})
		}
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: headers},
				},
			},
		}
	}
	makeReqBody := func(body string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
			},
		}
	}
	makeRespHeaders := func(statusCode string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{{Key: ":status", RawValue: []byte(statusCode)}},
					},
					EndOfStream: eos,
				},
			},
		}
	}
	makeRespBody := func(body string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: eos},
			},
		}
	}

	// 1. 200 non-streaming with usage.
	srv1 := &mockProcessServer{ctx: context.Background()}
	srv1.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	srv1.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	srv1.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	srv1.On("Recv").Return(makeRespBody(`{"model":"m-ok","usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`, true), nil).Once()
	srv1.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv1))

	// 2. Streaming without usage -> success + usage missing observation.
	srv2 := &mockProcessServer{ctx: context.Background()}
	srv2.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespBody("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n", false), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	srv2.On("Recv").Return(makeRespBody("data: [DONE]\n\n", true), nil).Once()
	srv2.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv2))

	// 3. Response buffer overflow -> success + missing usage observation.
	oldCap := maxResponseBodySize
	maxResponseBodySize = 32
	defer func() { maxResponseBodySize = oldCap }()
	srv3 := &mockProcessServer{ctx: context.Background()}
	srv3.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv3.On("Send", mock.Anything).Return(nil).Once()
	srv3.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv3.On("Send", mock.Anything).Return(nil).Once()
	srv3.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srv3.On("Send", mock.Anything).Return(nil).Once()
	srv3.On("Recv").Return(makeRespBody(`{"model":"m-ok","usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`, true), nil).Once()
	srv3.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv3))
	maxResponseBodySize = oldCap

	// 4. Early validation 400 on LoRA adapter -> status="rejected", BaseModel="base-llm", LoraAdapter="lora-1".
	srv4 := &mockProcessServer{ctx: context.Background()}
	srv4.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv4.On("Send", mock.Anything).Return(nil).Once()
	srv4.On("Recv").Return(makeReqBody(`{"model":"lora-1","messages":[]}`), nil).Once()
	srv4.On("Send", mock.Anything).Return(nil).Once()
	srv4.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once()
	require.ErrorIs(t, s.Process(srv4), io.EOF)

	// 5. RouterNotSet -> unattributed/unknown/aggregated.
	srv5 := &mockProcessServer{ctx: context.Background()}
	srv5.On("Recv").Return(makeReqHeaders(PathChatCompletions, ""), nil).Once()
	srv5.On("Send", mock.Anything).Return(nil).Once()
	srv5.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv5.On("Send", mock.Anything).Return(nil).Once()
	srv5.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srv5.On("Send", mock.Anything).Return(nil).Once()
	srv5.On("Recv").Return(makeRespBody(`{"model":"m-ok","usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, true), nil).Once()
	srv5.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv5))

	// 6. Upstream 500 error in ResponseHeaders -> status="error".
	srv6 := &mockProcessServer{ctx: context.Background()}
	srv6.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv6.On("Send", mock.Anything).Return(nil).Once()
	srv6.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv6.On("Send", mock.Anything).Return(nil).Once()
	srv6.On("Recv").Return(makeRespHeaders("500", true), nil).Once()
	srv6.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv6))

	// 7. Client cancel (EOF) after RequestBody dispatch -> status="cancelled".
	srv7 := &mockProcessServer{ctx: context.Background()}
	srv7.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv7.On("Send", mock.Anything).Return(nil).Once()
	srv7.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv7.On("Send", mock.Anything).Return(nil).Once()
	srv7.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once()
	require.ErrorIs(t, s.Process(srv7), io.EOF)

	// 8. /v1/embeddings with prompt_tokens only -> records input_tokens without fabricating output_tokens=0.
	srv9 := &mockProcessServer{ctx: context.Background()}
	srv9.On("Recv").Return(makeReqHeaders(PathEmbeddings, "random"), nil).Once()
	srv9.On("Send", mock.Anything).Return(nil).Once()
	srv9.On("Recv").Return(makeReqBody(`{"model":"m-ok","input":"hello"}`), nil).Once()
	srv9.On("Send", mock.Anything).Return(nil).Once()
	srv9.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srv9.On("Send", mock.Anything).Return(nil).Once()
	srv9.On("Recv").Return(makeRespBody(`{"model":"m-ok","usage":{"prompt_tokens":9,"total_tokens":9}}`, true), nil).Once()
	srv9.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv9))

	// 9. Server shutdown 503 during Recv -> status="error" (must run last because shutCh closes s.shutdownCh).
	shutCh := make(chan struct{})
	s.shutdownCh = shutCh
	srv8 := &mockProcessServer{ctx: context.Background()}
	srv8.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv8.On("Send", mock.Anything).Return(nil).Once()
	srv8.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv8.On("Send", mock.Anything).Return(nil).Once()
	srv8.On("Recv").Run(func(mock.Arguments) {
		close(shutCh)
	}).Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once()
	err = s.Process(srv8)
	require.Error(t, err)
	require.Equal(t, codes.Unavailable, status.Code(err))

	// Check exact 1:1 conservation: arrived == completed == 9 across all paths.
	require.InDelta(t, 9.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_arrived_total", nil), 1e-6)
	require.InDelta(t, 9.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", nil), 1e-6)
	require.InDelta(t, 8.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_arrived_total", map[string]string{"model": "m-ok", "lora_adapter": ""}), 1e-6)
	require.InDelta(t, 1.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_arrived_total", map[string]string{"model": "base-llm", "lora_adapter": "lora-1"}), 1e-6)

	// Routed pod uses derived serving_config="tp2-fp8", engine="vllm".
	require.InDelta(t, 4.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "serving_config": "tp2-fp8", "engine": "vllm", "status": "success",
	}), 1e-6)
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "serving_config": "tp2-fp8", "engine": "vllm", "status": "error",
	}), 1e-6)
	require.InDelta(t, 1.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "serving_config": "tp2-fp8", "engine": "vllm", "status": "cancelled",
	}), 1e-6)
	// RouterNotSet -> unattributed serving_config and unknown gpu_type (ctx.Engine still carries candidate pod engine).
	require.InDelta(t, 1.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "serving_config": "unattributed", "gpu_type": "unknown", "engine": "vllm", "status": "success",
	}), 1e-6)
	// LoRA early 400 -> rejected under base-llm + lora-1.
	require.InDelta(t, 1.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "base-llm", "lora_adapter": "lora-1", "status": "rejected",
	}), 1e-6)

	// Tokens: srv1 (12/6) + srv5 (4/2) + srv9 embeddings (9/no output) => input=25, output=8.
	require.InDelta(t, 25.0, gatherPerfCounterSum(t, reg, "aibrix_perf_tokens_total", map[string]string{
		"model": "m-ok", "token_type": "input",
	}), 1e-6)
	require.InDelta(t, 8.0, gatherPerfCounterSum(t, reg, "aibrix_perf_tokens_total", map[string]string{
		"model": "m-ok", "token_type": "output",
	}), 1e-6)

	// Data quality observations on m-ok: 2 observed (srv1 + srv5), 2 missing (srv2 + srv3 overflow);
	// srv9 (/v1/embeddings) does not increment LLM usage observations.
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-ok", "field": "usage", "source": "engine_usage", "status": "observed",
	}), 1e-6)
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-ok", "field": "usage", "source": "engine_usage", "status": "missing",
	}), 1e-6)
}

func gatherPerfHistogramCount(t *testing.T, reg *prometheus.Registry, metricName, model string) uint64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var count uint64
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "model" && lp.GetValue() == model {
					count += m.GetHistogram().GetSampleCount()
					break
				}
			}
		}
	}
	return count
}

func TestServerProcess_PerformanceCollectorEdgeCases(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	mockCache := new(MockCache)
	mockCache.On("HasModel", "m-ok").Return(true)
	mockCache.On("ModelBaseModel", "m-ok").Return("", false)
	mockCache.On("HasModel", "unknown-client-model").Return(false)
	mockCache.On("ModelBaseModel", "unknown-client-model").Return("", false)
	mockCache.On("ListPodsByModel", "m-ok").Return(&utils.PodArray{Pods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-0",
				Namespace: "default",
				Labels: map[string]string{
					constants.ModelLabelEngine: "vllm",
				},
			},
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name: "vllm",
					Args: []string{"-tp", "2", "--quantization", "fp8"},
				}},
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: "10.0.0.1",
				Conditions: []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionTrue},
				},
			},
		},
	}}, nil)
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).Return(&metrics.SimpleMetricValue{Value: 1}, nil)
	mockCache.On("GetPodRunningRequests", mock.Anything, mock.Anything).Return(int64(1), nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1))
	mockCache.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockCache.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	pc := telemetry.NewPerformanceCollector(telemetry.Config{
		Enabled:    true,
		Registerer: reg,
	}, mockCache)
	s := newProcessTestServer(openShutdownCh(), mockCache)
	s.perfCollector = pc
	s.routerManager = routing.NewRouterManagerWithCache(mockCache)
	s.routerManager.Init()
	defer pc.Close()

	makeReqHeaders := func(path, strategy string) *extProcPb.ProcessingRequest {
		headers := []*configPb.HeaderValue{
			{Key: ":path", RawValue: []byte(path)},
			{Key: ":method", RawValue: []byte("POST")},
		}
		if strategy != "" {
			headers = append(headers, &configPb.HeaderValue{Key: "routing-strategy", RawValue: []byte(strategy)})
		}
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{Headers: headers},
				},
			},
		}
	}
	makeReqBody := func(body string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
			},
		}
	}
	makeRespHeaders := func(statusCode string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{{Key: ":status", RawValue: []byte(statusCode)}},
					},
					EndOfStream: eos,
				},
			},
		}
	}
	makeRespBody := func(body string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: eos},
			},
		}
	}

	// 1. Unknown client-supplied model name 400 -> zero aibrix_perf_* series created.
	srvUnknown := &mockProcessServer{ctx: context.Background()}
	srvUnknown.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srvUnknown.On("Send", mock.Anything).Return(nil).Once()
	srvUnknown.On("Recv").Return(makeReqBody(`{"model":"unknown-client-model","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	var unknownResp *extProcPb.ProcessingResponse
	srvUnknown.On("Send", mock.Anything).Run(func(args mock.Arguments) {
		unknownResp = args.Get(0).(*extProcPb.ProcessingResponse)
	}).Return(nil).Once()
	srvUnknown.On("Recv").Return((*extProcPb.ProcessingRequest)(nil), io.EOF).Once()
	require.ErrorIs(t, s.Process(srvUnknown), io.EOF)
	require.NotNil(t, unknownResp.GetImmediateResponse())
	require.Equal(t, envoyTypePb.StatusCode_BadRequest, unknownResp.GetImmediateResponse().GetStatus().GetCode())
	mfs, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, mfs)

	// 2. Explicit 0/0 tokens on non-streaming and streaming -> recorded as observed, not missing.
	srvZeroNonStream := &mockProcessServer{ctx: context.Background()}
	srvZeroNonStream.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srvZeroNonStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroNonStream.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvZeroNonStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroNonStream.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srvZeroNonStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroNonStream.On("Recv").Return(makeRespBody(`{"model":"m-ok","usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`, true), nil).Once()
	srvZeroNonStream.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvZeroNonStream))

	srvZeroStream := &mockProcessServer{ctx: context.Background()}
	srvZeroStream.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srvZeroStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroStream.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvZeroStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroStream.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srvZeroStream.On("Send", mock.Anything).Return(nil).Once()
	srvZeroStream.On("Recv").Return(makeRespBody("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\ndata: [DONE]\n\n", true), nil).Once()
	srvZeroStream.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvZeroStream))

	// 3. Anthropic /v1/messages streaming: message_start + message_delta omitting input_tokens
	// preserves PromptTokens=25 and OutputTokens=12.
	srvAnthropic := &mockProcessServer{ctx: context.Background()}
	srvAnthropic.On("Recv").Return(makeReqHeaders(PathMessages, "random"), nil).Once()
	srvAnthropic.On("Send", mock.Anything).Return(nil).Once()
	srvAnthropic.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvAnthropic.On("Send", mock.Anything).Return(nil).Once()
	srvAnthropic.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srvAnthropic.On("Send", mock.Anything).Return(nil).Once()
	srvAnthropic.On("Recv").Return(makeRespBody("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":25,\"output_tokens\":1}}}\n\n", false), nil).Once()
	srvAnthropic.On("Send", mock.Anything).Return(nil).Once()
	srvAnthropic.On("Recv").Return(makeRespBody("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":12}}\n\n", true), nil).Once()
	srvAnthropic.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvAnthropic))

	// 4. OpenAI /v1/responses non-streaming using input_tokens / output_tokens.
	srvResponses := &mockProcessServer{ctx: context.Background()}
	srvResponses.On("Recv").Return(makeReqHeaders(PathResponses, "random"), nil).Once()
	srvResponses.On("Send", mock.Anything).Return(nil).Once()
	srvResponses.On("Recv").Return(makeReqBody(`{"model":"m-ok","input":"hi"}`), nil).Once()
	srvResponses.On("Send", mock.Anything).Return(nil).Once()
	srvResponses.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srvResponses.On("Send", mock.Anything).Return(nil).Once()
	srvResponses.On("Recv").Return(makeRespBody(`{"id":"resp_1","model":"m-ok","usage":{"input_tokens":14,"output_tokens":7,"total_tokens":21}}`, true), nil).Once()
	srvResponses.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvResponses))

	// 5. SSE line buffer overflow (> maxStreamBufferSize) -> missing usage observation.
	srvSSEOverflow := &mockProcessServer{ctx: context.Background()}
	srvSSEOverflow.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srvSSEOverflow.On("Send", mock.Anything).Return(nil).Once()
	srvSSEOverflow.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvSSEOverflow.On("Send", mock.Anything).Return(nil).Once()
	srvSSEOverflow.On("Recv").Return(makeRespHeaders("200", false), nil).Once()
	srvSSEOverflow.On("Send", mock.Anything).Return(nil).Once()
	oversizedLine := "data: " + strings.Repeat("x", maxStreamBufferSize+128)
	srvSSEOverflow.On("Recv").Return(makeRespBody(oversizedLine, false), nil).Once()
	srvSSEOverflow.On("Send", mock.Anything).Return(nil).Once()
	srvSSEOverflow.On("Recv").Return(makeRespBody("data: [DONE]\n\n", true), nil).Once()
	srvSSEOverflow.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvSSEOverflow))

	// 6. Headers-only 204 (EndOfStream=true) -> status="success", missing usage.
	srv204 := &mockProcessServer{ctx: context.Background()}
	srv204.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srv204.On("Send", mock.Anything).Return(nil).Once()
	srv204.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srv204.On("Send", mock.Anything).Return(nil).Once()
	srv204.On("Recv").Return(makeRespHeaders("204", true), nil).Once()
	srv204.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srv204))

	// 7. Panic after RequestBody tracking (on Process goroutine via srv.Send) -> Process recovers to Internal and records error completion (1:1 conservation).
	srvPanic := &mockProcessServer{ctx: context.Background()}
	srvPanic.On("Recv").Return(makeReqHeaders(PathChatCompletions, "random"), nil).Once()
	srvPanic.On("Send", mock.Anything).Return(nil).Once()
	srvPanic.On("Recv").Return(makeReqBody(`{"model":"m-ok","messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvPanic.On("Send", mock.Anything).Run(func(mock.Arguments) {
		panic("boom")
	}).Return(nil).Once()
	err = s.Process(srvPanic)
	require.Error(t, err)
	require.Equal(t, codes.Internal, status.Code(err))

	// Conservation: 7 valid m-ok arrivals == 7 completions; 0 unknown-client-model series.
	require.InDelta(t, 7.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_arrived_total", nil), 1e-6)
	require.InDelta(t, 7.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", nil), 1e-6)
	require.InDelta(t, 0.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_arrived_total", map[string]string{"model": "unknown-client-model"}), 1e-6)
	require.InDelta(t, 6.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "status": "success",
	}), 1e-6)
	require.InDelta(t, 1.0, gatherPerfCounterSum(t, reg, "aibrix_perf_requests_completed_total", map[string]string{
		"model": "m-ok", "status": "error",
	}), 1e-6)

	// Tokens: srvZeroNonStream (0/0) + srvZeroStream (0/0) + srvAnthropic (25/12) + srvResponses (14/7) => input=39, output=19.
	require.InDelta(t, 39.0, gatherPerfCounterSum(t, reg, "aibrix_perf_tokens_total", map[string]string{
		"model": "m-ok", "token_type": "input",
	}), 1e-6)
	require.InDelta(t, 19.0, gatherPerfCounterSum(t, reg, "aibrix_perf_tokens_total", map[string]string{
		"model": "m-ok", "token_type": "output",
	}), 1e-6)
	require.Equal(t, uint64(6), gatherPerfHistogramCount(t, reg, "aibrix_perf_gateway_e2e_ms", "m-ok"))

	// Data quality: 4 observed (2x zero + Anthropic + Responses), 2 missing (204 + SSE overflow).
	require.InDelta(t, 4.0, gatherPerfCounterSum(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-ok", "field": "usage", "source": "engine_usage", "status": "observed",
	}), 1e-6)
	require.InDelta(t, 2.0, gatherPerfCounterSum(t, reg, "aibrix_perf_field_observation_total", map[string]string{
		"model": "m-ok", "field": "usage", "source": "engine_usage", "status": "missing",
	}), 1e-6)
}

func TestPerformanceCollector_ReviewGuards(t *testing.T) {
	// 1. parseSSEUsage preserves string-coerced counts for TPM accounting while keeping
	// telemetry presence restricted to JSON numbers and carrying Anthropic delta presence.
	prev := TokenUsage{PromptTokens: 11, CompletionTokens: 4, TotalTokens: 15}
	prevCapture := &perfResponseCapture{hasInput: true, hasOutput: true}

	usage, ok, final, capture := parseSSEUsage(
		[]byte(`{"choices":[],"usage":{"prompt_tokens":"12","completion_tokens":"3","total_tokens":"15"}}`),
		prev,
		prevCapture,
	)
	require.True(t, ok)
	require.True(t, final)
	require.Equal(t, int64(12), usage.PromptTokens)
	require.Equal(t, int64(3), usage.CompletionTokens)
	require.Equal(t, int64(15), usage.TotalTokens)
	require.False(t, capture.hasInput)
	require.False(t, capture.hasOutput)

	// Anthropic message_delta omitting input_tokens inherits previous input count & capture flags.
	usageDelta, ok, final, deltaCapture := parseSSEUsage(
		[]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`),
		prev,
		prevCapture,
	)
	require.True(t, ok)
	require.True(t, final)
	require.Equal(t, int64(11), usageDelta.PromptTokens)
	require.Equal(t, int64(7), usageDelta.CompletionTokens)
	require.Equal(t, int64(18), usageDelta.TotalTokens)
	require.True(t, deltaCapture.hasInput)
	require.True(t, deltaCapture.hasOutput)

	// Explicit JSON null on message_delta clears capture.hasInput so telemetry never
	// fabricates an observed 0 when the underlying Exists() check overwrites PromptTokens.
	_, ok, final, nullCapture := parseSSEUsage(
		[]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":null,"output_tokens":7}}`),
		prev,
		prevCapture,
	)
	require.True(t, ok)
	require.True(t, final)
	require.False(t, nullCapture.hasInput)
	require.True(t, nullCapture.hasOutput)

	// 2. markError() only latches perf.status without mutating routerCtx.RespError,
	//    and is a safe no-op when st.perf is nil (collector disabled).
	rctx := types.NewRoutingContext(context.Background(), "random", "m-ok", "hi", "req-markerr", "")
	defer rctx.Delete()
	stDisabled := &processState{routerCtx: rctx}
	stDisabled.markError()
	require.Nil(t, stDisabled.perf)
	require.False(t, rctx.RespError)

	st := &processState{routerCtx: rctx, perf: &perfState{}}
	st.markError()
	require.Equal(t, telemetry.CompletionError, st.perf.status)
	require.False(t, rctx.RespError)
}

func TestLatchImmediateResponseStatus_RequestAndResponsePhases(t *testing.T) {
	reg := prometheus.NewRegistry()
	pc := telemetry.NewPerformanceCollector(telemetry.Config{Enabled: true, Registerer: reg}, nil)
	defer pc.Close()
	srv := &Server{perfCollector: pc}

	immWithHeader := func(code envoyTypePb.StatusCode, headerKey string) *extProcPb.ImmediateResponse {
		imm := &extProcPb.ImmediateResponse{
			Status: &envoyTypePb.HttpStatus{Code: code},
		}
		if headerKey != "" {
			imm.Headers = &extProcPb.HeaderMutation{
				SetHeaders: []*configPb.HeaderValueOption{
					{Header: &configPb.HeaderValue{Key: headerKey, RawValue: []byte("true")}},
				},
			}
		}
		return imm
	}

	cases := []struct {
		name        string
		metricLabel string
		code        envoyTypePb.StatusCode
		headerKey   string
		prefill     bool
		want        telemetry.CompletionStatus
	}{
		{
			name:        "request-phase 200 gateway-handled reply is success",
			metricLabel: "gateway_req_headers",
			code:        envoyTypePb.StatusCode_OK,
			want:        telemetry.CompletionSuccess,
		},
		{
			name:        "request-phase 400 validation error is rejected",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_BadRequest,
			headerKey:   HeaderErrorRequestBodyProcessing,
			want:        telemetry.CompletionRejected,
		},
		{
			name:        "request-phase 403 external policy denial is rejected",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_Forbidden,
			headerKey:   HeaderErrorRouting,
			want:        telemetry.CompletionRejected,
		},
		{
			name:        "request-headers 404 bodyless video subresource rejection is rejected",
			metricLabel: "gateway_req_headers",
			code:        envoyTypePb.StatusCode_NotFound,
			headerKey:   HeaderErrorRequestBodyProcessing,
			want:        telemetry.CompletionRejected,
		},
		{
			name:        "request-phase 429 rate-limit is rejected",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_TooManyRequests,
			want:        telemetry.CompletionRejected,
		},
		{
			name:        "request-phase 503 no-ready-pods or routing failure is rejected",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_ServiceUnavailable,
			headerKey:   HeaderErrorRouting,
			want:        telemetry.CompletionRejected,
		},
		{
			name:        "request-phase 502 with PD prefill error header is error",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_BadGateway,
			headerKey:   HeaderErrorPDPrefill,
			want:        telemetry.CompletionError,
		},
		{
			name:        "request-phase 500 after PrefillStartTime is set is error",
			metricLabel: gatewayReqBody,
			code:        envoyTypePb.StatusCode_InternalServerError,
			prefill:     true,
			want:        telemetry.CompletionError,
		},
		{
			name:        "response-headers 500 is error",
			metricLabel: gatewayRespHeaders,
			code:        envoyTypePb.StatusCode_InternalServerError,
			want:        telemetry.CompletionError,
		},
		{
			name:        "response-body 500 is error",
			metricLabel: gatewayRespBody,
			code:        envoyTypePb.StatusCode_InternalServerError,
			want:        telemetry.CompletionError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rctx := types.NewRoutingContext(context.Background(), types.RouterPD, "m-ok", "hi", "req-imm", "")
			defer rctx.Delete()
			if tc.prefill {
				rctx.PrefillStartTime = time.Now()
			}
			st := &processState{
				metricLabel: tc.metricLabel,
				routerCtx:   rctx,
				perf:        &perfState{},
			}
			imm := immWithHeader(tc.code, tc.headerKey)
			srv.latchImmediateResponseStatus(st, imm, int(tc.code))
			require.Equal(t, tc.want, st.perf.status)
		})
	}

	// Disabled collector / nil perfState is a safe no-op.
	disabledSrv := &Server{}
	stNil := &processState{metricLabel: gatewayReqBody}
	disabledSrv.latchImmediateResponseStatus(stNil, immWithHeader(envoyTypePb.StatusCode_ServiceUnavailable, HeaderErrorRouting), http.StatusServiceUnavailable)
	require.Nil(t, stNil.perf)
}

func TestSendProcessingResponse_PerfStatusClassification(t *testing.T) {
	cases := []struct {
		name    string
		sendErr error
		want    telemetry.CompletionStatus
	}{
		{name: "io.EOF is cancelled", sendErr: io.EOF, want: telemetry.CompletionCancelled},
		{name: "io.ErrUnexpectedEOF is cancelled", sendErr: io.ErrUnexpectedEOF, want: telemetry.CompletionCancelled},
		{name: "wrapped io.EOF is cancelled", sendErr: fmt.Errorf("stream send: %w", io.EOF), want: telemetry.CompletionCancelled},
		{name: "context.Canceled is cancelled", sendErr: context.Canceled, want: telemetry.CompletionCancelled},
		{name: "gRPC Canceled is cancelled", sendErr: status.Error(codes.Canceled, "canceled"), want: telemetry.CompletionCancelled},
		{name: "arbitrary error containing EOF substring is error", sendErr: errors.New("upstream EOF framing failure"), want: telemetry.CompletionError},
		{name: "gRPC Unavailable is error", sendErr: status.Error(codes.Unavailable, "transport closing"), want: telemetry.CompletionError},
	}

	resp := &extProcPb.ProcessingResponse{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newProcessTestServer(openShutdownCh(), &MockCache{})
			srv := &mockProcessServer{ctx: context.Background()}
			srv.On("Send", resp).Return(tc.sendErr).Once()

			st := &processState{ctx: context.Background(), requestID: "req-send-err", perf: &perfState{}}
			err := s.sendProcessingResponse(srv, st, resp)
			require.ErrorIs(t, err, tc.sendErr)
			require.Equal(t, tc.want, st.perf.status)
			srv.AssertExpectations(t)
		})
	}
}

func TestPerfResponseCapture_StreamingAndNonStreamingFourEndpointsAndEngineMetrics(t *testing.T) {
	t.Run("non-streaming OpenAI chat with cached_tokens and vLLM metrics", func(t *testing.T) {
		body := []byte(`{"model":"m1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}},"metrics":{"queue_time_ms":4.5,"time_to_first_token_ms":35.5,"generation_time_ms":190.0,"mean_itl_ms":10.0}}`)
		var cap perfResponseCapture
		_, complete, pt, ct, _ := processLanguageResponseWithPassThrough("req-ns-chat", "req-ns-chat", &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
		}, nil, &cap)
		require.False(t, complete)
		require.Equal(t, int64(100), pt)
		require.Equal(t, int64(20), ct)
		require.True(t, cap.hasInput)
		require.True(t, cap.hasOutput)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(60), cap.cachedTokens)
		require.False(t, cap.disjointCacheInputTokens)
		require.True(t, cap.hasEngineNative)
		require.True(t, cap.engineNative.HasQueueTimeMs)
		require.InDelta(t, 4.5, cap.engineNative.QueueTimeMs, 1e-6)
		require.True(t, cap.engineNative.HasTimeToFirstTokenMs)
		require.InDelta(t, 35.5, cap.engineNative.TimeToFirstTokenMs, 1e-6)
		require.True(t, cap.engineNative.HasGenerationTimeMs)
		require.InDelta(t, 190.0, cap.engineNative.GenerationTimeMs, 1e-6)
		require.True(t, cap.engineNative.HasMeanITLMs)
		require.InDelta(t, 10.0, cap.engineNative.MeanITLMs, 1e-6)
	})

	t.Run("non-streaming Anthropic messages disjoint cache fields", func(t *testing.T) {
		body := []byte(`{"id":"msg_1","type":"message","model":"claude-3","usage":{"input_tokens":15,"cache_creation_input_tokens":25,"cache_read_input_tokens":80,"output_tokens":12}}`)
		var cap perfResponseCapture
		_, _, pt, ct, _ := processLanguageResponseWithPassThrough("req-ns-anth", "req-ns-anth", &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
		}, nil, &cap)
		require.Equal(t, int64(15), pt) // TokenUsage unchanged for existing TPM accounting
		require.Equal(t, int64(12), ct)
		require.True(t, cap.disjointCacheInputTokens)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(80), cap.cachedTokens)
		require.True(t, cap.hasCacheCreationTokens)
		require.Equal(t, int64(25), cap.cacheCreationTokens)
	})

	t.Run("streaming Anthropic message_start carries cached_tokens across message_delta", func(t *testing.T) {
		var cap perfResponseCapture
		chunk1 := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-3\",\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":30,\"cache_read_input_tokens\":60,\"output_tokens\":0}}}\n\n")
		_, final, errResp := processStreamingResponseWithCapture("req-sse-anth", "req-sse-anth", chunk1, false, &cap)
		require.Nil(t, errResp)
		require.False(t, final)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(60), cap.cachedTokens)
		require.True(t, cap.hasCacheCreationTokens)
		require.Equal(t, int64(30), cap.cacheCreationTokens)

		chunk2 := []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":14}}\n\n")
		usage, final, errResp := processStreamingResponseWithCapture("req-sse-anth", "req-sse-anth", chunk2, true, &cap)
		require.Nil(t, errResp)
		require.True(t, final)
		require.Equal(t, int64(10), usage.PromptTokens)
		require.Equal(t, int64(14), usage.CompletionTokens)
		require.True(t, cap.disjointCacheInputTokens)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(60), cap.cachedTokens)
		require.True(t, cap.hasCacheCreationTokens)
		require.Equal(t, int64(30), cap.cacheCreationTokens)
	})

	t.Run("streaming Responses API response.completed with input_tokens_details.cached_tokens and response.metrics", func(t *testing.T) {
		var cap perfResponseCapture
		chunk := []byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":90,\"output_tokens\":15,\"input_tokens_details\":{\"cached_tokens\":45}},\"metrics\":{\"queue_time_ms\":3.2,\"time_to_first_token_ms\":21.5,\"generation_time_ms\":140.0,\"mean_itl_ms\":10.0}}}\n\n")
		usage, final, errResp := processStreamingResponseWithCapture("req-sse-resp", "req-sse-resp", chunk, true, &cap)
		require.Nil(t, errResp)
		require.True(t, final)
		require.Equal(t, int64(90), usage.PromptTokens)
		require.Equal(t, int64(15), usage.CompletionTokens)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(45), cap.cachedTokens)
		require.True(t, cap.hasEngineNative)
		require.True(t, cap.engineNative.HasQueueTimeMs)
		require.InDelta(t, 3.2, cap.engineNative.QueueTimeMs, 1e-6)
		require.True(t, cap.engineNative.HasTimeToFirstTokenMs)
		require.InDelta(t, 21.5, cap.engineNative.TimeToFirstTokenMs, 1e-6)
		require.True(t, cap.engineNative.HasGenerationTimeMs)
		require.InDelta(t, 140.0, cap.engineNative.GenerationTimeMs, 1e-6)
		require.True(t, cap.engineNative.HasMeanITLMs)
		require.InDelta(t, 10.0, cap.engineNative.MeanITLMs, 1e-6)
	})

	t.Run("streaming standalone metrics chunk survives subsequent usage chunk and prose mentions ignored", func(t *testing.T) {
		var cap perfResponseCapture
		proseChunk := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"see \\\"metrics\\\": in docs\"}}]}\n\n")
		_, final, errResp := processStreamingResponseWithCapture("req-sse-metrics", "req-sse-metrics", proseChunk, false, &cap)
		require.Nil(t, errResp)
		require.False(t, final)
		require.False(t, cap.hasEngineNative)

		metricsChunk := []byte("data: {\"choices\":[],\"metrics\":{\"queue_time_ms\":6.0,\"time_to_first_token_ms\":24.0,\"generation_time_ms\":80.0,\"mean_itl_ms\":null}}\n\n")
		_, final, errResp = processStreamingResponseWithCapture("req-sse-metrics", "req-sse-metrics", metricsChunk, false, &cap)
		require.Nil(t, errResp)
		require.False(t, final)
		require.True(t, cap.hasEngineNative)

		usageChunk := []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":10}}}\n\n")
		usage, final, errResp := processStreamingResponseWithCapture("req-sse-metrics", "req-sse-metrics", usageChunk, true, &cap)
		require.Nil(t, errResp)
		require.True(t, final)
		require.Equal(t, int64(40), usage.PromptTokens)
		require.Equal(t, int64(5), usage.CompletionTokens)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(10), cap.cachedTokens)
		require.True(t, cap.hasEngineNative)
		require.InDelta(t, 6.0, cap.engineNative.QueueTimeMs, 1e-6)
		require.InDelta(t, 24.0, cap.engineNative.TimeToFirstTokenMs, 1e-6)
		require.InDelta(t, 80.0, cap.engineNative.GenerationTimeMs, 1e-6)
		require.False(t, cap.engineNative.HasMeanITLMs)
	})

	t.Run("disabled capture nil is safe no-op for streaming and non-streaming", func(t *testing.T) {
		nsBody := []byte(`{"model":"m1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}},"metrics":{"queue_time_ms":1.0}}`)
		_, _, pt, ct, _ := processLanguageResponseWithPassThrough("req-nil-ns", "req-nil-ns", &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: nsBody, EndOfStream: true},
		}, nil, nil)
		require.Equal(t, int64(10), pt)
		require.Equal(t, int64(5), ct)

		sseChunk := []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":4}},\"metrics\":{\"queue_time_ms\":1.0}}\n\n")
		usage, final, errResp := processStreamingResponseWithCapture("req-nil-sse", "req-nil-sse", sseChunk, true, nil)
		require.Nil(t, errResp)
		require.True(t, final)
		require.Equal(t, int64(10), usage.PromptTokens)
		require.Equal(t, int64(5), usage.CompletionTokens)
	})

	t.Run("metrics-only malformed SSE chunk must not fail client stream with 500", func(t *testing.T) {
		var cap perfResponseCapture
		malformedChunk := []byte("data: debug \"metrics\": not-json\n\n")
		_, final, errResp := processStreamingResponseWithCapture("req-metrics-malformed", "req-metrics-malformed", malformedChunk, false, &cap)
		require.Nil(t, errResp)
		require.False(t, final)
		require.False(t, cap.hasEngineNative)
	})

	t.Run("OpenAI cached_tokens with coexisting null Anthropic cache fields stays inclusive", func(t *testing.T) {
		body := []byte(`{"model":"m1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":40},"cache_creation_input_tokens":null,"cache_read_input_tokens":null}}`)
		var cap perfResponseCapture
		_, _, pt, ct, _ := processLanguageResponseWithPassThrough("req-coexist-null", "req-coexist-null", &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
		}, nil, &cap)
		require.Equal(t, int64(100), pt)
		require.Equal(t, int64(10), ct)
		require.False(t, cap.disjointCacheInputTokens)
		require.True(t, cap.hasCachedTokens)
		require.Equal(t, int64(40), cap.cachedTokens)
	})

	t.Run("float, overflowing, and non-numeric non-null cached_tokens mark negative sentinel for invalid observation", func(t *testing.T) {
		for _, raw := range []string{"12.5", "1e308", "99999999999999999999999", `"bad"`, "true"} {
			body := []byte(`{"model":"m1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":` + raw + `}}}`)
			var cap perfResponseCapture
			_, _, _, _, _ = processLanguageResponseWithPassThrough("req-bad-num-"+raw, "req-bad-num-"+raw, &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
			}, nil, &cap)
			require.True(t, cap.hasCachedTokens, "raw=%s", raw)
			require.Equal(t, int64(-1), cap.cachedTokens, "raw=%s", raw)
		}
	})
}

func TestServerProcess_CachedTokensAndEngineNativeEndToEnd(t *testing.T) {
	reg := prometheus.NewRegistry()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "m-ok-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName:         "m-ok",
				constants.ModelLabelEngine:       "vllm",
				"model.aibrix.ai/serving-config": "tp2-awq",
				"model.aibrix.ai/gpu-sku":        "nvidia-h100-80gb-hbm3",
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.0.0.10",
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}

	mockCache := &MockCache{}
	mockCache.On("HasModel", "m-ok").Return(true)
	mockCache.On("ModelBaseModel", "m-ok").Return("", false)
	mockCache.On("ListPodsByModel", "m-ok").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
	mockCache.On("GetMetricValueByPod", mock.Anything, mock.Anything, mock.Anything).Return(&metrics.SimpleMetricValue{Value: 1}, nil)
	mockCache.On("GetPodRunningRequests", mock.Anything, mock.Anything).Return(int64(1), nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1))
	mockCache.On("DoneRequestCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockCache.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	pc := telemetry.NewPerformanceCollector(telemetry.Config{
		Enabled:    true,
		Registerer: reg,
	}, mockCache)
	defer pc.Close()

	s := newProcessTestServer(openShutdownCh(), mockCache)
	s.perfCollector = pc
	s.routerManager = routing.NewRouterManagerWithCache(mockCache)
	s.routerManager.Init()

	makeReqHeaders := func(path string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{
							{Key: ":path", RawValue: []byte(path)},
							{Key: ":method", RawValue: []byte("POST")},
							{Key: "routing-strategy", RawValue: []byte("random")},
						},
					},
				},
			},
		}
	}
	makeReqBody := func(body string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
			},
		}
	}
	makeRespHeaders := func() *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcPb.HttpHeaders{
					Headers: &configPb.HeaderMap{
						Headers: []*configPb.HeaderValue{{Key: ":status", RawValue: []byte("200")}},
					},
				},
			},
		}
	}
	makeRespBody := func(body string, eos bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: eos},
			},
		}
	}

	// 1. Streaming /v1/chat/completions with cached_tokens + vLLM metrics.
	srvChat := &mockProcessServer{ctx: context.Background()}
	srvChat.On("Recv").Return(makeReqHeaders(PathChatCompletions), nil).Once()
	srvChat.On("Send", mock.Anything).Return(nil).Once()
	srvChat.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvChat.On("Send", mock.Anything).Return(nil).Once()
	srvChat.On("Recv").Return(makeRespHeaders(), nil).Once()
	srvChat.On("Send", mock.Anything).Return(nil).Once()
	srvChat.On("Recv").Return(makeRespBody("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":60}},\"metrics\":{\"queue_time_ms\":5.0,\"time_to_first_token_ms\":35.0,\"generation_time_ms\":90.0,\"mean_itl_ms\":10.0}}\n\ndata: [DONE]\n\n", true), nil).Once()
	srvChat.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvChat))

	// 2. Streaming /v1/messages with Anthropic disjoint cache fields across message_start -> message_delta.
	srvAnth := &mockProcessServer{ctx: context.Background()}
	srvAnth.On("Recv").Return(makeReqHeaders(PathMessages), nil).Once()
	srvAnth.On("Send", mock.Anything).Return(nil).Once()
	srvAnth.On("Recv").Return(makeReqBody(`{"model":"m-ok","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`), nil).Once()
	srvAnth.On("Send", mock.Anything).Return(nil).Once()
	srvAnth.On("Recv").Return(makeRespHeaders(), nil).Once()
	srvAnth.On("Send", mock.Anything).Return(nil).Once()
	srvAnth.On("Recv").Return(makeRespBody("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":70,\"output_tokens\":0}}}\n\n", false), nil).Once()
	srvAnth.On("Send", mock.Anything).Return(nil).Once()
	srvAnth.On("Recv").Return(makeRespBody("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n", true), nil).Once()
	srvAnth.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvAnth))

	// 3. Non-streaming /v1/responses with input_tokens_details.cached_tokens.
	srvResp := &mockProcessServer{ctx: context.Background()}
	srvResp.On("Recv").Return(makeReqHeaders(PathResponses), nil).Once()
	srvResp.On("Send", mock.Anything).Return(nil).Once()
	srvResp.On("Recv").Return(makeReqBody(`{"model":"m-ok","input":"hi"}`), nil).Once()
	srvResp.On("Send", mock.Anything).Return(nil).Once()
	srvResp.On("Recv").Return(makeRespHeaders(), nil).Once()
	srvResp.On("Send", mock.Anything).Return(nil).Once()
	srvResp.On("Recv").Return(makeRespBody(`{"id":"resp_1","model":"m-ok","usage":{"input_tokens":50,"output_tokens":5,"input_tokens_details":{"cached_tokens":20}}}`, true), nil).Once()
	srvResp.On("Send", mock.Anything).Return(nil).Once()
	require.NoError(t, s.Process(srvResp))

	mfs, err := reg.Gather()
	require.NoError(t, err)
	counterVal := func(name string, want map[string]string) float64 {
		for _, mf := range mfs {
			if mf.GetName() != name {
				continue
			}
			for _, m := range mf.GetMetric() {
				matched := true
				for k, v := range want {
					found := false
					for _, lp := range m.GetLabel() {
						if lp.GetName() == k && lp.GetValue() == v {
							found = true
							break
						}
					}
					if !found {
						matched = false
						break
					}
				}
				if matched {
					return m.GetCounter().GetValue()
				}
			}
		}
		return 0
	}
	histSum := func(name string) float64 {
		for _, mf := range mfs {
			if mf.GetName() == name {
				var sum float64
				for _, m := range mf.GetMetric() {
					sum += m.GetHistogram().GetSampleSum()
				}
				return sum
			}
		}
		return 0
	}

	// Input tokens: 100 (chat) + 100 (anthropic 10+20+70) + 50 (responses) = 250.
	// Cached tokens: 60 + 70 + 20 = 150.
	// Computed tokens: 40 + 30 + 30 = 100.
	// Paired denominator: 100 + 100 + 50 = 250.
	require.Equal(t, 250.0, counterVal("aibrix_perf_tokens_total", map[string]string{"model": "m-ok", "token_type": "input"}))
	require.Equal(t, 150.0, counterVal("aibrix_perf_tokens_total", map[string]string{"model": "m-ok", "token_type": "cached_input"}))
	require.Equal(t, 100.0, counterVal("aibrix_perf_tokens_total", map[string]string{"model": "m-ok", "token_type": "computed_input"}))
	require.Equal(t, 250.0, counterVal("aibrix_perf_tokens_total", map[string]string{"model": "m-ok", "token_type": "input_with_cache_metrics"}))
	require.Equal(t, 23.0, counterVal("aibrix_perf_tokens_total", map[string]string{"model": "m-ok", "token_type": "output"}))
	require.Equal(t, 3.0, counterVal("aibrix_perf_field_observation_total", map[string]string{"model": "m-ok", "field": "cached_tokens", "source": "engine_usage", "status": "observed"}))
	require.Equal(t, 1.0, counterVal("aibrix_perf_field_observation_total", map[string]string{"model": "m-ok", "field": "engine_metrics", "source": "engine_native", "status": "observed"}))
	require.Equal(t, 2.0, counterVal("aibrix_perf_field_observation_total", map[string]string{"model": "m-ok", "field": "engine_metrics", "source": "engine_native", "status": "missing"}))

	// Engine-native histograms from req 1: queue=5, prefill=35, ttft=35 (time_to_first_token_ms directly), gen=90, tpot=10.
	require.InDelta(t, 5.0, histSum("aibrix_perf_engine_queue_wait_ms"), 1e-6)
	require.InDelta(t, 35.0, histSum("aibrix_perf_prefill_ms"), 1e-6)
	require.InDelta(t, 35.0, histSum("aibrix_perf_ttft_ms"), 1e-6)
	require.InDelta(t, 90.0, histSum("aibrix_perf_generation_ms"), 1e-6)
	require.InDelta(t, 10.0, histSum("aibrix_perf_tpot_ms"), 1e-6)
}
