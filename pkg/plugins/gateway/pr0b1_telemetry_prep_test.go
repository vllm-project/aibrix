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
	"io"
	"testing"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseOptionalPositiveInt(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{"empty", "", 0},
		{"null", "null", 0},
		{"zero", "0", 0},
		{"negative", "-2", 0},
		{"leading zero", "02", 0},
		{"plus sign", "+2", 0},
		{"float", "1.5", 0},
		{"scientific", "1e2", 0},
		{"string", `"2"`, 0},
		{"bool", "true", 0},
		{"overflow", "99999999999999999999999999", 0},
		{"one", "1", 1},
		{"positive with spaces", "  4 ", 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, parseOptionalPositiveInt(json.RawMessage(tc.raw)))
		})
	}

	for _, sample := range []string{"4", "1.5", "1e2", "99999999999999999999999999"} {
		raw := json.RawMessage(sample)
		allocs := testing.AllocsPerRun(100, func() {
			_ = parseOptionalPositiveInt(raw)
		})
		require.Zero(t, allocs, "parseOptionalPositiveInt(%s) must be zero-alloc", sample)
	}
}

func TestHandleRequestBody_PopulatesNAndBestOf(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"},
		Status: v1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
	s := &Server{cache: cache.NewWithPodsForTest([]*v1.Pod{pod}, "m1")}
	rctx := types.NewRoutingContext(context.Background(), "random", "", "", "req-nb", "")
	defer rctx.Delete()
	rctx.ReqPath = PathChatCompletions
	rctx.ReqHeaders = map[string]string{contentTypeKey: "application/json"}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"m1","messages":[{"role":"user","content":"hi"}],"n":2,"best_of":3}`),
			},
		},
	}
	resp, model, _, _ := s.HandleRequestBody(context.Background(), rctx, "req-nb", req, utils.User{})
	require.NotNil(t, resp)
	require.Equal(t, "m1", model)
	require.Equal(t, 2, rctx.N)
	require.Equal(t, 3, rctx.BestOf)
}

func TestValidateRequestBodyWithMeta_NAndBestOf(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		body       string
		wantN      int
		wantBestOf int
	}{
		{
			name:       "chat completions parses n and best_of",
			path:       PathChatCompletions,
			body:       `{"model":"m1","messages":[{"role":"user","content":"hi"}],"n":2,"best_of":4}`,
			wantN:      2,
			wantBestOf: 4,
		},
		{
			name:       "chat completions lenient on null and malformed types",
			path:       PathChatCompletions,
			body:       `{"model":"m1","messages":[{"role":"user","content":"hi"}],"n":null,"best_of":"bad"}`,
			wantN:      0,
			wantBestOf: 0,
		},
		{
			name:       "completions parses n and best_of",
			path:       PathCompletions,
			body:       `{"model":"m1","prompt":"hi","n":3,"best_of":5}`,
			wantN:      3,
			wantBestOf: 5,
		},
		{
			name:       "anthropic messages ignores n and best_of",
			path:       PathMessages,
			body:       `{"model":"m1","messages":[{"role":"user","content":"hi"}],"n":2,"best_of":4}`,
			wantN:      0,
			wantBestOf: 0,
		},
		{
			name:       "anthropic count_tokens ignores n and best_of",
			path:       PathMessagesCountTokens,
			body:       `{"model":"m1","messages":[{"role":"user","content":"hi"}],"n":2,"best_of":4}`,
			wantN:      0,
			wantBestOf: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, _, meta, errRes := validateRequestBodyWithMeta("req-meta", tc.path, []byte(tc.body), utils.User{})
			require.Nil(t, errRes)
			require.Equal(t, "m1", model)
			require.Equal(t, tc.wantN, meta.n)
			require.Equal(t, tc.wantBestOf, meta.bestOf)
		})
	}
}

func TestRoutingContext_RespErrorAndResponseOverflowed(t *testing.T) {
	t.Run("HandleResponseHeaders marks RespError on non-2xx and tolerates nil routerCtx", func(t *testing.T) {
		s := &Server{}
		mkReq := func(status string) *extProcPb.ProcessingRequest {
			return &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseHeaders{
					ResponseHeaders: &extProcPb.HttpHeaders{
						Headers: &configPb.HeaderMap{
							Headers: []*configPb.HeaderValue{
								{Key: ":status", RawValue: []byte(status)},
							},
						},
					},
				},
			}
		}

		// 200 leaves RespError false.
		okCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-200", "")
		defer okCtx.Delete()
		_, isErr, _ := s.HandleResponseHeaders(context.Background(), okCtx, "req-200", "m1", mkReq("200"))
		require.False(t, isErr)
		require.False(t, okCtx.RespError)

		// 503 sets RespError true.
		errCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-503", "")
		defer errCtx.Delete()
		_, isErr, code := s.HandleResponseHeaders(context.Background(), errCtx, "req-503", "m1", mkReq("503"))
		require.True(t, isErr)
		require.Equal(t, 503, code)
		require.True(t, errCtx.RespError)

		// nil routerCtx must not panic.
		_, isErr, _ = s.HandleResponseHeaders(context.Background(), nil, "req-nil", "m1", mkReq("500"))
		require.True(t, isErr)
	})

	t.Run("handleResponseBody marks ResponseOverflowed without RespError on oversize pass-through", func(t *testing.T) {
		origMax := maxResponseBodySize
		maxResponseBodySize = 16
		t.Cleanup(func() { maxResponseBodySize = origMax })

		s := &Server{}
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-overflow", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		t.Cleanup(func() { requestBuffers.Delete("req-overflow") })

		// Chunk 1 crosses the 16-byte cap -> pass-through mode, ResponseOverflowed=true, RespError=false.
		chunk1 := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(`{"model":"m1","choices":[{"text":"too long for cap"}]}`),
					EndOfStream: false,
				},
			},
		}
		var slot *extProcPb.ProcessingResponse
		resp1, complete1, _ := s.handleResponseBody(context.Background(), rctx, "req-overflow", chunk1, utils.User{}, 0, "m1", false, false, &slot)
		require.NotNil(t, resp1)
		require.Nil(t, resp1.GetImmediateResponse())
		require.False(t, complete1)
		require.True(t, rctx.ResponseOverflowed)
		require.False(t, rctx.RespError)

		// Final chunk finishes cleanly with ResponseOverflowed still true and RespError false.
		chunk2 := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(` tail`),
					EndOfStream: true,
				},
			},
		}
		resp2, complete2, usage2 := s.handleResponseBody(context.Background(), rctx, "req-overflow", chunk2, utils.User{}, 0, "m1", false, false, &slot)
		require.NotNil(t, resp2)
		require.Nil(t, resp2.GetImmediateResponse())
		require.True(t, complete2)
		require.Zero(t, usage2.TotalTokens)
		require.True(t, rctx.ResponseOverflowed)
		require.False(t, rctx.RespError)
	})

	t.Run("handleResponseBody marks RespError on non-stream error bodies and leaves intermediate 200 clean", func(t *testing.T) {
		s := &Server{}

		// Intermediate non-overflow chunk must leave both flags false.
		midCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-mid", "")
		defer midCtx.Delete()
		midCtx.ReqPath = PathChatCompletions
		t.Cleanup(func() { requestBuffers.Delete("req-mid") })
		var slot *extProcPb.ProcessingResponse
		midReq := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"model":"m1"`), EndOfStream: false},
			},
		}
		midResp, complete, _ := s.handleResponseBody(context.Background(), midCtx, "req-mid", midReq, utils.User{}, 0, "m1", false, false, &slot)
		require.NotNil(t, midResp)
		require.Nil(t, midResp.GetImmediateResponse())
		require.False(t, complete)
		require.False(t, midCtx.RespError)
		require.False(t, midCtx.ResponseOverflowed)

		// Unmarshal failure (500 ImmediateResponse) sets RespError=true.
		badJSONCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-badjson", "")
		defer badJSONCtx.Delete()
		badJSONCtx.ReqPath = PathChatCompletions
		badReq := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`not-json`), EndOfStream: true},
			},
		}
		badResp, complete, _ := s.handleResponseBody(context.Background(), badJSONCtx, "req-badjson", badReq, utils.User{}, 0, "m1", false, false, nil)
		require.NotNil(t, badResp.GetImmediateResponse())
		require.True(t, complete)
		require.True(t, badJSONCtx.RespError)
		require.False(t, badJSONCtx.ResponseOverflowed)

		// Fake-200 error body with numeric code < 400 still produces ImmediateResponse and sets RespError=true.
		fake200Ctx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-fake200", "")
		defer fake200Ctx.Delete()
		fake200Ctx.ReqPath = PathChatCompletions
		fakeReq := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(`{"error":{"message":"upstream failure","type":"server_error","code":200}}`),
					EndOfStream: true,
				},
			},
		}
		fakeResp, complete, _ := s.handleResponseBody(context.Background(), fake200Ctx, "req-fake200", fakeReq, utils.User{}, 0, "m1", false, false, nil)
		require.NotNil(t, fakeResp.GetImmediateResponse())
		require.True(t, complete)
		require.True(t, fake200Ctx.RespError)
	})

	t.Run("handleResponseBody marks RespError on streaming error payload", func(t *testing.T) {
		s := &Server{}
		rctx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-sse-err", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions

		errChunk := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(`data: {"usage": {broken}` + "\n\n"),
					EndOfStream: true,
				},
			},
		}
		resp, complete, _ := s.handleResponseBody(context.Background(), rctx, "req-sse-err", errChunk, utils.User{}, 0, "m1", true, false, nil)
		require.NotNil(t, resp.GetImmediateResponse())
		require.True(t, complete)
		require.True(t, rctx.RespError)
	})

	t.Run("preRecvCheck marks RespError on shutdown 503 but not client cancel 499", func(t *testing.T) {
		shutdownCh := make(chan struct{})
		close(shutdownCh)
		s := &Server{cache: &cache.Store{}, shutdownCh: shutdownCh}
		shutCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-shut", "")
		defer shutCtx.Delete()
		stShut := &processState{ctx: context.Background(), routerCtx: shutCtx, requestID: "req-shut", model: "m1"}
		require.Error(t, s.preRecvCheck(stShut))
		require.True(t, shutCtx.RespError)

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		sOpen := &Server{cache: &cache.Store{}, shutdownCh: make(chan struct{})}
		cCtx := types.NewRoutingContext(cancelCtx, "random", "m1", "", "req-cancel", "")
		defer cCtx.Delete()
		stCancel := &processState{ctx: cancelCtx, routerCtx: cCtx, requestID: "req-cancel", model: "m1"}
		require.Error(t, sOpen.preRecvCheck(stCancel))
		require.False(t, cCtx.RespError)
	})

	t.Run("handleRecvError marks RespError on non-cancel gRPC and non-gRPC errors but not EOF or Canceled", func(t *testing.T) {
		s := &Server{cache: &cache.Store{}, shutdownCh: make(chan struct{})}

		// Non-cancel gRPC error -> RespError = true.
		grpcCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-grpc-err", "")
		defer grpcCtx.Delete()
		stGrpc := &processState{ctx: context.Background(), routerCtx: grpcCtx, requestID: "req-grpc-err", model: "m1"}
		require.Error(t, s.handleRecvError(stGrpc, status.Error(codes.Unavailable, "transport down")))
		require.True(t, grpcCtx.RespError)

		// Non-gRPC error -> RespError = true.
		plainCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-plain-err", "")
		defer plainCtx.Delete()
		stPlain := &processState{ctx: context.Background(), routerCtx: plainCtx, requestID: "req-plain-err", model: "m1"}
		require.Error(t, s.handleRecvError(stPlain, errors.New("unexpected read error")))
		require.True(t, plainCtx.RespError)

		// codes.Canceled -> RespError stays false.
		cancelCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-grpc-cancel", "")
		defer cancelCtx.Delete()
		stCancel := &processState{ctx: context.Background(), routerCtx: cancelCtx, requestID: "req-grpc-cancel", model: "m1"}
		require.Error(t, s.handleRecvError(stCancel, status.Error(codes.Canceled, "client gone")))
		require.False(t, cancelCtx.RespError)

		// io.EOF -> RespError stays false.
		eofCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-eof", "")
		defer eofCtx.Delete()
		stEOF := &processState{ctx: context.Background(), routerCtx: eofCtx, requestID: "req-eof", model: "m1"}
		require.Equal(t, io.EOF, s.handleRecvError(stEOF, io.EOF))
		require.False(t, eofCtx.RespError)
	})

	t.Run("handlePrefillFailFast ResetAfterHeaders and handleDecodeWatchdog stream_idle mark RespError", func(t *testing.T) {
		s := &Server{cache: &cache.Store{}}

		pfCtx := types.NewRoutingContext(context.Background(), "pd", "m1", "", "req-pf-reset", "")
		defer pfCtx.Delete()
		pfCtx.SetResetAfterHeaders(true)
		pfCtx.MarkDecodeResponded()
		pfCtx.SetPrefillFailure(&types.PrefillFailure{Class: "connect", Message: "refused"})
		stPF := &processState{ctx: context.Background(), routerCtx: pfCtx, requestID: "req-pf-reset", model: "m1", stream: true}
		require.Error(t, s.handlePrefillFailFast(nil, stPF))
		require.True(t, pfCtx.RespError)

		wdCtx := types.NewRoutingContext(context.Background(), "pd", "m1", "", "req-wd-idle", "")
		defer wdCtx.Delete()
		wdCtx.MarkDecodeChunk()
		stWD := &processState{ctx: context.Background(), routerCtx: wdCtx, requestID: "req-wd-idle", model: "m1", stream: true}
		require.Error(t, s.handleDecodeWatchdog(nil, stWD, decodeWatchdogPhaseStreamIdle))
		require.True(t, wdCtx.RespError)
	})

	t.Run("isErrorImmediateResponse distinguishes >=400 from 2xx and nil", func(t *testing.T) {
		require.False(t, isErrorImmediateResponse(nil))
		require.False(t, isErrorImmediateResponse(newEmptyResponseBodyResponse()))
		require.False(t, isErrorImmediateResponse(&extProcPb.ProcessingResponse{
			Response: &extProcPb.ProcessingResponse_ImmediateResponse{
				ImmediateResponse: &extProcPb.ImmediateResponse{
					Status: &envoyTypePb.HttpStatus{Code: envoyTypePb.StatusCode_OK},
				},
			},
		}))
		require.True(t, isErrorImmediateResponse(&extProcPb.ProcessingResponse{
			Response: &extProcPb.ProcessingResponse_ImmediateResponse{
				ImmediateResponse: &extProcPb.ImmediateResponse{
					Status: &envoyTypePb.HttpStatus{Code: envoyTypePb.StatusCode_ServiceUnavailable},
				},
			},
		}))
	})
}
