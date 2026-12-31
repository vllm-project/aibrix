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
	"strconv"
	"testing"
	"time"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcFilterPb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
)

const streamedTestBody = `{"model":"test-model","messages":[{"role":"user","content":"hello streamed body"}],"max_tokens":8}`

// withProtocolConfig round-trips req through the wire format with the
// protocol_config Envoy puts on the first message of a stream.
func withProtocolConfig(t *testing.T, req *extProcPb.ProcessingRequest, mode extProcFilterPb.ProcessingMode_BodySendMode, sendBodyEarly bool) *extProcPb.ProcessingRequest {
	t.Helper()
	return withProtocolModes(t, req, mode, extProcFilterPb.ProcessingMode_STREAMED, sendBodyEarly)
}

func withProtocolModes(t *testing.T, req *extProcPb.ProcessingRequest, mode, responseMode extProcFilterPb.ProcessingMode_BodySendMode, sendBodyEarly bool) *extProcPb.ProcessingRequest {
	t.Helper()
	var config []byte
	config = protowire.AppendTag(config, protocolRequestBodyModeField, protowire.VarintType)
	config = protowire.AppendVarint(config, uint64(mode))
	config = protowire.AppendTag(config, protocolResponseBodyModeField, protowire.VarintType)
	config = protowire.AppendVarint(config, uint64(responseMode))
	config = protowire.AppendTag(config, protocolSendBodyEarlyField, protowire.VarintType)
	config = protowire.AppendVarint(config, protowire.EncodeBool(sendBodyEarly))

	raw, err := proto.Marshal(req)
	require.NoError(t, err)
	raw = protowire.AppendTag(raw, protocolConfigField, protowire.BytesType)
	raw = protowire.AppendBytes(raw, config)
	out := &extProcPb.ProcessingRequest{}
	require.NoError(t, proto.Unmarshal(raw, out))
	return out
}

func streamedHeaders(endOfStream bool, extra ...string) *extProcPb.ProcessingRequest {
	pairs := append([]string{":method", "POST", ":path", PathChatCompletions, HeaderRoutingStrategy, "random"}, extra...)
	headers := &configPb.HeaderMap{}
	for i := 0; i < len(pairs); i += 2 {
		headers.Headers = append(headers.Headers, &configPb.HeaderValue{Key: pairs[i], RawValue: []byte(pairs[i+1])})
	}
	return &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extProcPb.HttpHeaders{Headers: headers, EndOfStream: endOfStream}}}
}

func streamedChunk(body string, endOfStream bool) *extProcPb.ProcessingRequest {
	return &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
		RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: endOfStream}}}
}

func newStreamedTestServer(t *testing.T, options ServerOptions) *Server {
	t.Helper()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"},
		Status: v1.PodStatus{PodIP: "10.0.0.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}}}
	options.Cache = cache.NewWithPodsForTest([]*v1.Pod{pod}, "test-model")
	options.DisableRateLimiting = true
	s := NewServerWithOptions(nil, nil, nil, options)
	t.Cleanup(s.Shutdown)
	return s
}

// runStream feeds msgs to Process and returns the responses once want of them
// were sent and every message was consumed.
func runStream(t *testing.T, s *Server, want int, msgs ...*extProcPb.ProcessingRequest) []*extProcPb.ProcessingResponse {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newBlockingProcessServer(ctx, msgs...)
	done := make(chan error, 1)
	go func() { done <- s.Process(srv) }()
	require.Eventually(t, func() bool { return len(srv.sentResponses()) >= want && len(srv.msgs) == 0 }, 5*time.Second, time.Millisecond)
	cancel()
	// Process returns the stream's cancellation, never a recovered panic.
	require.ErrorContains(t, <-done, "cancel")
	return srv.sentResponses()
}

func setHeaderValues(mutation *extProcPb.HeaderMutation) map[string]string {
	values := map[string]string{}
	for _, h := range mutation.GetSetHeaders() {
		values[h.GetHeader().GetKey()] = string(h.GetHeader().GetRawValue())
	}
	return values
}

func TestEarlyBodiesFrom(t *testing.T) {
	const streamed, buffered = extProcFilterPb.ProcessingMode_STREAMED, extProcFilterPb.ProcessingMode_BUFFERED
	req := streamedHeaders(false)
	assert.Equal(t, earlyBodies{}, earlyBodiesFrom(req), "an Envoy that states no protocol_config keeps the BUFFERED exchange")
	assert.Equal(t, earlyBodies{request: true, response: true}, earlyBodiesFrom(withProtocolConfig(t, req, streamed, true)))
	assert.Equal(t, earlyBodies{}, earlyBodiesFrom(withProtocolConfig(t, req, streamed, false)), "Envoy still waits for the headers response")
	assert.Equal(t, earlyBodies{response: true}, earlyBodiesFrom(withProtocolConfig(t, req, buffered, true)), "Envoy ignores the flag for a BUFFERED body")
	assert.Equal(t, earlyBodies{request: true}, earlyBodiesFrom(withProtocolModes(t, req, streamed, buffered, true)))

	malformed := streamedHeaders(false)
	malformed.ProtoReflect().SetUnknown([]byte{0xff})
	assert.Equal(t, earlyBodies{}, earlyBodiesFrom(malformed))
}

func TestProcess_StreamedRequestBody(t *testing.T) {
	split := func(cuts ...int) []*extProcPb.ProcessingRequest {
		msgs, prev := []*extProcPb.ProcessingRequest{}, 0
		for _, cut := range cuts {
			msgs = append(msgs, streamedChunk(streamedTestBody[prev:cut], false))
			prev = cut
		}
		return append(msgs, streamedChunk(streamedTestBody[prev:], true))
	}
	for _, tc := range []struct {
		name   string
		chunks []*extProcPb.ProcessingRequest
	}{
		{"one_chunk", split()},
		{"leading_empty_chunk", split(0)},
		{"several_chunks", split(10, 40)},
		{"body_then_empty_end", split(len(streamedTestBody))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamedTestServer(t, ServerOptions{})
			headers := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_STREAMED, true)
			sent := runStream(t, s, 1+len(tc.chunks), append([]*extProcPb.ProcessingRequest{headers}, tc.chunks...)...)

			require.Len(t, sent, 1+len(tc.chunks), "one headers response and one acknowledgement per chunk")
			common := sent[0].GetRequestHeaders().GetResponse()
			require.NotNil(t, common, "Envoy requires the headers response first")
			assert.True(t, common.GetClearRouteCache())
			set := setHeaderValues(common.GetHeaderMutation())
			assert.Equal(t, "10.0.0.1:8000", set[HeaderTargetPod])
			assert.Equal(t, "random", set[HeaderRoutingStrategy])
			assert.Equal(t, "true", set[HeaderWentIntoReqHeaders], "header-phase mutations must survive")
			for _, ack := range sent[1:] {
				require.NotNil(t, ack.GetRequestBody())
				assert.Nil(t, ack.GetRequestBody().GetResponse().GetHeaderMutation(), "only the held headers reply carries routing mutations")
				assert.Nil(t, ack.GetRequestBody().GetResponse().GetBodyMutation(), "an unmodified body must not be echoed")
			}
		})
	}

	t.Run("rewritten_body_replaces_the_first_chunk", func(t *testing.T) {
		s := newStreamedTestServer(t, ServerOptions{PriorityTier: true})
		headers := withProtocolConfig(t, streamedHeaders(false, HeaderPriorityTier, "batch"), extProcFilterPb.ProcessingMode_STREAMED, true)
		sent := runStream(t, s, 4, append([]*extProcPb.ProcessingRequest{headers}, split(10, 40)...)...)
		require.Len(t, sent, 4)
		first := sent[1].GetRequestBody().GetResponse().GetBodyMutation().GetBody()
		assert.Contains(t, string(first), `"priority":100`)
		assert.Contains(t, string(first), "hello streamed body")
		for _, ack := range sent[2:] {
			assert.True(t, ack.GetRequestBody().GetResponse().GetBodyMutation().GetClearBody())
		}
	})

	t.Run("buffered_exchange_is_unchanged", func(t *testing.T) {
		s := newStreamedTestServer(t, ServerOptions{})
		headers := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_BUFFERED, false)
		sent := runStream(t, s, 2, headers, streamedChunk(streamedTestBody, true))
		require.Len(t, sent, 2)
		assert.NotContains(t, setHeaderValues(sent[0].GetRequestHeaders().GetResponse().GetHeaderMutation()), HeaderTargetPod)
		assert.Contains(t, setHeaderValues(sent[1].GetRequestBody().GetResponse().GetHeaderMutation()), HeaderTargetPod)
	})
}

func TestRejectedStreamDoesNotHoldHeaders(t *testing.T) {
	var st processState
	req := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_STREAMED, true)
	rejection := &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_ImmediateResponse{
		ImmediateResponse: &extProcPb.ImmediateResponse{},
	}}
	assert.False(t, st.holdHeaders(req, rejection))
	assert.Nil(t, st.heldRequest)
	assert.True(t, st.discardRequestBody)
}

func TestProcess_StreamedRequestRejections(t *testing.T) {
	status := func(resp *extProcPb.ProcessingResponse) envoyTypePb.StatusCode {
		return resp.GetImmediateResponse().GetStatus().GetCode()
	}

	t.Run("chunks_after_a_headers_rejection_are_dropped", func(t *testing.T) {
		t.Setenv("AIBRIX_AUTH_BEARER_TOKEN", "secret")
		s := newStreamedTestServer(t, ServerOptions{})
		headers := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_STREAMED, true)
		sent := runStream(t, s, 1, headers, streamedChunk("{", false), streamedChunk("}", true))
		require.Len(t, sent, 1)
		assert.Equal(t, envoyTypePb.StatusCode_Unauthorized, status(sent[0]))
	})

	t.Run("routing_rejection_is_the_only_response", func(t *testing.T) {
		s := newStreamedTestServer(t, ServerOptions{})
		headers := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_STREAMED, true)
		sent := runStream(t, s, 1, headers, streamedChunk(`{"model":"unknown",`, false), streamedChunk(`"messages":[{"role":"user","content":"x"}]}`, true))
		require.Len(t, sent, 1)
		assert.GreaterOrEqual(t, int(status(sent[0])), 400)
	})

	t.Run("oversized_body_is_rejected_before_it_completes", func(t *testing.T) {
		orig := maxStreamedRequestBodySize
		maxStreamedRequestBodySize = 16
		defer func() { maxStreamedRequestBodySize = orig }()
		s := newStreamedTestServer(t, ServerOptions{})
		headers := withProtocolConfig(t, streamedHeaders(false), extProcFilterPb.ProcessingMode_STREAMED, true)
		sent := runStream(t, s, 1, headers, streamedChunk("0123456789", false), streamedChunk("0123456789", false), streamedChunk("rest", true))
		require.Len(t, sent, 1)
		assert.Equal(t, envoyTypePb.StatusCode_PayloadTooLarge, status(sent[0]))
	})
}

func TestProcess_HeldResponse(t *testing.T) {
	const streamed, buffered = extProcFilterPb.ProcessingMode_STREAMED, extProcFilterPb.ProcessingMode_BUFFERED
	respHeaders := func(pairs ...string) *extProcPb.ProcessingRequest {
		headers := &configPb.HeaderMap{}
		for i := 0; i < len(pairs); i += 2 {
			headers.Headers = append(headers.Headers, &configPb.HeaderValue{Key: pairs[i], RawValue: []byte(pairs[i+1])})
		}
		return &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extProcPb.HttpHeaders{Headers: headers}}}
	}
	respChunk := func(body string, endOfStream bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: endOfStream}}}
	}
	const okBody = `{"id":"x","model":"test-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	const errBody = `{"error":{"message":"engine failed","type":"server_error","code":503}}`

	// run plays a routed request followed by the response, and returns what was
	// sent for the response. Process ends by itself once the response is done.
	run := func(t *testing.T, responseMode extProcFilterPb.ProcessingMode_BodySendMode, requestBody string, msgs ...*extProcPb.ProcessingRequest) []*extProcPb.ProcessingResponse {
		t.Helper()
		s := newStreamedTestServer(t, ServerOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv := newBlockingProcessServer(ctx, append([]*extProcPb.ProcessingRequest{
			withProtocolModes(t, streamedHeaders(false), streamed, responseMode, true), streamedChunk(requestBody, true)}, msgs...)...)
		require.NoError(t, s.Process(srv))
		sent := srv.sentResponses()
		require.NotNil(t, sent[0].GetRequestHeaders())
		require.NotNil(t, sent[1].GetRequestBody())
		return sent[2:]
	}

	t.Run("success_is_released_unchanged", func(t *testing.T) {
		sent := run(t, streamed, streamedTestBody, respHeaders(":status", "200", "content-length", "111"), respChunk(okBody[:20], false), respChunk(okBody[20:], false), respChunk("", true))
		require.Len(t, sent, 4)
		require.NotNil(t, sent[0].GetResponseHeaders(), "Envoy requires the headers response first")
		assert.Equal(t, "p1", setHeaderValues(sent[0].GetResponseHeaders().GetResponse().GetHeaderMutation())[HeaderTargetPod])
		for _, ack := range sent[1:] {
			require.NotNil(t, ack.GetResponseBody())
			assert.Nil(t, ack.GetResponseBody().GetResponse().GetHeaderMutation())
			assert.Nil(t, ack.GetResponseBody().GetResponse().GetBodyMutation())
		}
	})

	t.Run("error_in_a_200_is_the_only_response", func(t *testing.T) {
		sent := run(t, streamed, streamedTestBody, respHeaders(":status", "200", "content-length", "70"), respChunk(errBody, false), respChunk("", true))
		require.Len(t, sent, 1)
		assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, sent[0].GetImmediateResponse().GetStatus().GetCode())
	})

	// Each of these would hang or delay the response if its headers were held.
	for _, tc := range []struct {
		name         string
		responseMode extProcFilterPb.ProcessingMode_BodySendMode
		requestBody  string
		headers      []string
	}{
		{"buffered_response_mode", buffered, streamedTestBody, []string{":status", "200", "content-length", "111"}},
		{"no_content_length", streamed, streamedTestBody, []string{":status", "200"}},
		{"large_body", streamed, streamedTestBody, []string{":status", "200", "content-length", "65537"}},
		{"streaming_request", streamed, `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"x"}]}`, []string{":status", "200", "content-length", "111"}},
	} {
		t.Run("not_held_"+tc.name, func(t *testing.T) {
			s := newStreamedTestServer(t, ServerOptions{})
			sent := runStream(t, s, 3, withProtocolModes(t, streamedHeaders(false), streamed, tc.responseMode, true),
				streamedChunk(tc.requestBody, true), respHeaders(tc.headers...))
			require.Len(t, sent, 3)
			assert.NotNil(t, sent[2].GetResponseHeaders(), "headers must be answered before any body arrives")
		})
	}
}

// Count sends without including gRPC serialization in the benchmark.
type discardStreamAcks struct {
	extProcPb.ExternalProcessor_ProcessServer
	sent int
}

func (s *discardStreamAcks) Send(*extProcPb.ProcessingResponse) error {
	s.sent++
	return nil
}

func TestSendHeldResponsesMissingCommonResponse(t *testing.T) {
	for _, missing := range []string{"headers", "body"} {
		t.Run(missing, func(t *testing.T) {
			headers := &extProcPb.HeadersResponse{Response: &extProcPb.CommonResponse{}}
			body := requestBodyMessage(nil)
			body.GetRequestBody().Response.HeaderMutation = &extProcPb.HeaderMutation{}
			if missing == "headers" {
				headers.Response = nil
			} else {
				body.GetRequestBody().Response = nil
			}
			held := &heldMessage{chunks: 1, headers: &extProcPb.ProcessingResponse{
				Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: headers},
			}}
			srv := &discardStreamAcks{}
			err := (&Server{}).sendHeldResponses(srv, &processState{}, held, body)
			require.Error(t, err)
			assert.Zero(t, srv.sent)
		})
	}
}

func BenchmarkHeldAcks(b *testing.B) {
	for _, n := range []int{2, 64, 1024} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s, st, srv := &Server{}, &processState{}, &discardStreamAcks{}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				headers := &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_RequestHeaders{
					RequestHeaders: &extProcPb.HeadersResponse{Response: &extProcPb.CommonResponse{HeaderMutation: &extProcPb.HeaderMutation{}}}}}
				body := &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_RequestBody{
					RequestBody: &extProcPb.BodyResponse{Response: &extProcPb.CommonResponse{HeaderMutation: &extProcPb.HeaderMutation{}}}}}
				h := heldMessage{chunks: n, headers: headers}
				if err := s.sendHeldResponses(srv, st, &h, body); err != nil {
					b.Fatal(err)
				}
			}
			if srv.sent != b.N*(n+1) {
				b.Fatal(srv.sent)
			}
		})
	}
}

func TestHeldMessageAssembly(t *testing.T) {
	first := make([]byte, 2, 32)
	copy(first, "ab")
	t.Run("single chunk with empty end marker", func(t *testing.T) {
		h := heldMessage{expected: 2}
		h.appendChunk(first, false)
		h.appendChunk(nil, true)
		require.Same(t, &first[0], &h.body[0])
		require.Equal(t, 2, h.chunks)
	})
	for _, length := range []string{"8", "", "bad", "3", "1000000000"} {
		t.Run("content length "+length, func(t *testing.T) {
			var st processState
			req := withProtocolConfig(t, streamedHeaders(false, "content-length", length), extProcFilterPb.ProcessingMode_STREAMED, true)
			resp := &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: &extProcPb.HeadersResponse{}}}
			require.True(t, st.holdHeaders(req, resp))
			h := st.heldRequest
			h.appendChunk(first, false)
			h.appendChunk([]byte("c"), false)
			if length == "8" {
				require.Nil(t, h.parts)
				require.Equal(t, 8, cap(h.body))
			}
			h.appendChunk(nil, false)
			h.appendChunk([]byte("def"), false)
			h.appendChunk([]byte("gh"), true)
			require.Equal(t, "abcdefgh", string(h.body))
			require.Equal(t, 8, h.size)
			require.Nil(t, h.parts)
			require.Equal(t, 5, h.chunks)
			require.Zero(t, first[:cap(first)][2], "must not write into a borrowed gRPC buffer")
		})
	}
	t.Run("releases early fragments once the length hint is useful", func(t *testing.T) {
		h := heldMessage{expected: 64}
		for i := 0; i < 8; i++ {
			h.appendChunk([]byte{byte(i)}, false)
		}
		require.Nil(t, h.parts)
		require.Equal(t, 64, cap(h.body))
		start := &h.body[0]
		for i := 8; i < 64; i++ {
			h.appendChunk([]byte{byte(i)}, i == 63)
		}
		require.Same(t, start, &h.body[0])
		require.Len(t, h.body, 64)
		for i, v := range h.body {
			require.Equal(t, byte(i), v)
		}
	})
	t.Run("small fragments do not reserve the declared size", func(t *testing.T) {
		h := heldMessage{expected: 4 << 20}
		h.appendChunk(first, false)
		h.appendChunk(first, false)
		require.Equal(t, len(first), cap(h.body))
		h.appendChunk(nil, true)
		require.Equal(t, "abab", string(h.body))
	})
}

func BenchmarkHeldMessageAssembly(b *testing.B) {
	const size = 4 << 20
	data := make([]byte, size)
	for _, chunks := range []int{1, 2, 4, 64, 256} {
		for _, hint := range []int{0, size} {
			b.Run("chunks="+strconv.Itoa(chunks)+"/hint="+strconv.Itoa(hint), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(size)
				for i := 0; i < b.N; i++ {
					h := heldMessage{expected: hint}
					for pos := 0; pos < size; pos += size / chunks {
						h.appendChunk(data[pos:pos+size/chunks], false)
					}
					h.appendChunk(nil, true)
					if len(h.body) != size {
						b.Fatal(len(h.body))
					}
				}
			})
		}
	}
}
