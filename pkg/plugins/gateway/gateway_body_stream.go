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
	"fmt"
	"strconv"
	"strings"

	extProcFilterPb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/protobuf/encoding/protowire"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// Field numbers of ProcessingRequest.protocol_config and of the
// ProtocolConfiguration members read here (envoy/service/ext_proc/v3).
const (
	protocolConfigField           protowire.Number = 11
	protocolRequestBodyModeField  protowire.Number = 1
	protocolResponseBodyModeField protowire.Number = 2
	protocolSendBodyEarlyField    protowire.Number = 3
)

const (
	// defaultMaxStreamedRequestBodySize matches the 4 MiB bufferLimit AIBrix
	// configures on its Gateway's ClientTrafficPolicy.
	defaultMaxStreamedRequestBodySize = 4 * 1024 * 1024
	// DefaultGRPCMaxMessageSizeBytes leaves room for the enclosing ext_proc
	// protobuf when a single chunk fills the entire Envoy buffer.
	DefaultGRPCMaxMessageSizeBytes = defaultMaxStreamedRequestBodySize + (64 << 10)

	// maxHeldResponseBodySize bounds the responses whose headers are withheld.
	// Withholding must stay below every buffer limit Envoy applies, the smallest
	// being Envoy Gateway's 64 KiB HTTP/2 stream window.
	maxHeldResponseBodySize = 64 * 1024
)

var maxStreamedRequestBodySize = utils.LoadEnvInt(constants.EnvGatewayMaxStreamedRequestBodyBytes, defaultMaxStreamedRequestBodySize)

// earlyBodies states in which directions Envoy sends the body without waiting
// for the headers response (body mode STREAMED together with
// send_body_without_waiting_for_header_response, which covers both directions).
type earlyBodies struct {
	request, response bool
}

// earlyBodiesFrom reads the exchange Envoy runs from protocol_config, which it
// puts on the first message of a stream. The plugin follows whichever mode each
// Envoy runs, so the two can be rolled out independently. Guessing wrong would
// deadlock: in the other modes, Envoy sends no body until the headers have been
// answered.
//
// The pinned go-control-plane predates protocol_config, so it is read from the
// message's unknown fields. Once that dependency defines the field, this must
// use the generated accessor instead; TestEarlyBodiesFrom fails if the field
// stops being unknown.
func earlyBodiesFrom(req *extProcPb.ProcessingRequest) earlyBodies {
	field, ok := lastField(req.ProtoReflect().GetUnknown(), protocolConfigField, protowire.BytesType)
	if !ok {
		return earlyBodies{}
	}
	config, n := protowire.ConsumeBytes(field)
	if n < 0 || varintField(config, protocolSendBodyEarlyField) == 0 {
		return earlyBodies{}
	}
	const streamed = uint64(extProcFilterPb.ProcessingMode_STREAMED)
	return earlyBodies{
		request:  varintField(config, protocolRequestBodyModeField) == streamed,
		response: varintField(config, protocolResponseBodyModeField) == streamed,
	}
}

// lastField returns the encoded value of the last occurrence of a field.
func lastField(raw []byte, field protowire.Number, wireType protowire.Type) (value []byte, found bool) {
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, false
		}
		raw = raw[n:]
		if n = protowire.ConsumeFieldValue(num, typ, raw); n < 0 {
			return nil, false
		}
		if num == field && typ == wireType {
			value, found = raw[:n], true
		}
		raw = raw[n:]
	}
	return value, found
}

func varintField(raw []byte, field protowire.Number) uint64 {
	value, ok := lastField(raw, field, protowire.VarintType)
	if !ok {
		return 0
	}
	v, n := protowire.ConsumeVarint(value)
	if n < 0 {
		return 0
	}
	return v
}

// heldMessage stores a headers reply until the entire body has been processed.
// A nil reply means the request was already answered. Ignore chunks Envoy sent
// before it saw the rejection.
type heldMessage struct {
	headers  *extProcPb.ProcessingResponse
	body     []byte   // first chunk or the contiguous assembly buffer
	parts    [][]byte // additional chunks while the final size is unknown
	expected int      // bounded Content-Length hint, zero if unavailable
	size     int
	chunks   int // Envoy expects an acknowledgement even for empty chunks.
}

func (st *processState) holdHeaders(req *extProcPb.ProcessingRequest, resp *extProcPb.ProcessingResponse) bool {
	switch msg := req.Request.(type) {
	case *extProcPb.ProcessingRequest_RequestHeaders:
		st.earlyBodies = earlyBodiesFrom(req)
		if st.earlyBodies.request && !msg.RequestHeaders.GetEndOfStream() {
			if resp.GetRequestHeaders() == nil {
				st.discardRequestBody = true
				return false
			}
			st.heldRequest = &heldMessage{headers: resp}
			if n := contentLength(msg.RequestHeaders); n > 0 && n <= maxStreamedRequestBodySize {
				st.heldRequest.expected = n
			}
			return true
		}
	case *extProcPb.ProcessingRequest_ResponseHeaders:
		// Upstream errors are normalized chunk by chunk.
		if !st.isRespError && resp.GetResponseHeaders() != nil && st.holdsResponse(msg.ResponseHeaders) {
			st.heldResponse = &heldMessage{headers: resp}
			return true
		}
	}
	return false
}

// appendChunk borrows a single chunk, including when Envoy follows it with
// an empty end marker. Only our own assembly buffer may have spare capacity.
// The caller enforces the request limit on actual bytes, independent of the hint.
func (h *heldMessage) appendChunk(data []byte, end bool) {
	h.chunks++
	if h.size == 0 {
		h.body = data[:len(data):len(data)]
		h.size = len(data)
		return
	}
	if len(data) == 0 && !end {
		return
	}
	h.size += len(data)
	if h.size <= cap(h.body) {
		h.body = append(h.body, data...)
		return
	}

	// Delay reserving a large declared length until at least an eighth has
	// arrived. With no reliable hint, join once at the end instead of growing
	// and repeatedly copying a multi-MiB buffer.
	capacity := h.expected
	if end {
		capacity = h.size
	}
	if capacity < h.size || h.size < capacity/8 {
		h.parts = append(h.parts, data)
		return
	}
	buf := make([]byte, 0, capacity)
	buf = append(buf, h.body...)
	for _, part := range h.parts {
		buf = append(buf, part...)
	}
	h.parts = nil
	h.body = append(buf, data...)
}

func (s *Server) handleHeldChunk(srv extProcPb.ExternalProcessor_ProcessServer, st *processState, req *extProcPb.ProcessingRequest, held *heldMessage, chunk *extProcPb.HttpBody) error {
	if held.headers == nil {
		return nil
	}
	// Envoy stops reading at its buffer limit. Waiting for the last chunk
	// beyond that point would stall both ends of the stream.
	if held == st.heldRequest && len(chunk.Body) > maxStreamedRequestBodySize-held.size {
		*held = heldMessage{}
		klog.InfoS("request body too large", "requestID", st.requestID, "limit", maxStreamedRequestBodySize)
		return s.sendProcessingResponse(srv, st, util.BuildErrorResponse(envoyTypePb.StatusCode_PayloadTooLarge,
			fmt.Sprintf("request body exceeds the limit of %d bytes", maxStreamedRequestBodySize),
			"", "", HeaderErrorRequestBodyProcessing, "true"))
	}
	held.appendChunk(chunk.Body, chunk.GetEndOfStream())
	if !chunk.GetEndOfStream() {
		return nil
	}
	chunk.Body = held.body
	held.body = nil
	resp, err := s.handleProcessingRequest(st, req)
	if err != nil {
		return err
	}
	if resp.GetImmediateResponse() != nil {
		*held = heldMessage{}
		return s.sendProcessingResponse(srv, st, resp)
	}
	return s.sendHeldResponses(srv, st, held, resp)
}

// Envoy only accepts header changes on the withheld headers reply. Move the
// body-phase mutations there, then acknowledge the chunks in arrival order.
func (s *Server) sendHeldResponses(srv extProcPb.ExternalProcessor_ProcessServer, st *processState, held *heldMessage, resp *extProcPb.ProcessingResponse) error {
	headers := held.headers
	held.headers = nil
	var head, body *extProcPb.CommonResponse
	if headers.GetRequestHeaders() != nil {
		head = headers.GetRequestHeaders().GetResponse()
		body = resp.GetRequestBody().GetResponse()
	} else {
		head = headers.GetResponseHeaders().GetResponse()
		body = resp.GetResponseBody().GetResponse()
	}
	if head == nil || body == nil {
		return fmt.Errorf("missing headers or body response for streamed message")
	}
	if mutation := body.GetHeaderMutation(); mutation != nil {
		if head.HeaderMutation == nil {
			head.HeaderMutation = mutation
		} else {
			// Later assignments override earlier ones, just as in BUFFERED mode.
			head.HeaderMutation.SetHeaders = append(head.HeaderMutation.SetHeaders, mutation.SetHeaders...)
			head.HeaderMutation.RemoveHeaders = append(head.HeaderMutation.RemoveHeaders, mutation.RemoveHeaders...)
		}
		body.HeaderMutation = nil
	}
	if err := s.sendProcessingResponse(srv, st, headers); err != nil {
		return err
	}

	// The first acknowledgement carries any rewrite. Clear the remaining
	// original chunks on a rewrite, otherwise reuse the unchanged reply.
	if err := s.sendProcessingResponse(srv, st, resp); err != nil {
		return err
	}
	ack := resp
	if held.chunks > 1 && body.GetBodyMutation() != nil {
		clear := &extProcPb.BodyMutation{Mutation: &extProcPb.BodyMutation_ClearBody{ClearBody: true}}
		if headers.GetRequestHeaders() != nil {
			ack = requestBodyMessage(clear)
		} else {
			ack = responseBodyMessage(clear)
		}
	}
	for i := 1; i < held.chunks; i++ {
		if err := s.sendProcessingResponse(srv, st, ack); err != nil {
			return err
		}
	}
	return nil
}

// holdsResponse reports whether the answer to these response headers waits for
// the body. A complete response of a non-streaming language request can still be
// turned into an error, for example when an engine reports a failure in the body
// of a 200. That needs an ImmediateResponse, which Envoy can only deliver intact
// while it holds the headers. Without send_body_without_waiting_for_header_response
// a small body normally reaches the plugin that way.
//
// Only a body that announces a small Content-Length is waited for: it follows its
// headers directly and cannot outgrow Envoy's buffers. Everything else is
// forwarded as it arrives.
func (st *processState) holdsResponse(headers *extProcPb.HttpHeaders) bool {
	if !st.earlyBodies.response || st.stream || headers.GetEndOfStream() ||
		st.routerCtx == nil || !isLanguageRequest(st.routerCtx.ReqPath) {
		return false
	}
	n := contentLength(headers)
	return n >= 0 && n <= maxHeldResponseBodySize
}

func contentLength(headers *extProcPb.HttpHeaders) int {
	for _, h := range headers.GetHeaders().GetHeaders() {
		if strings.EqualFold(h.GetKey(), "content-length") {
			n, err := strconv.Atoi(string(h.GetRawValue()))
			if err == nil && n >= 0 {
				return n
			}
			break
		}
	}
	return -1
}

func requestBodyMessage(mutation *extProcPb.BodyMutation) *extProcPb.ProcessingResponse {
	return &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_RequestBody{
		RequestBody: &extProcPb.BodyResponse{Response: &extProcPb.CommonResponse{BodyMutation: mutation}}}}
}

func responseBodyMessage(mutation *extProcPb.BodyMutation) *extProcPb.ProcessingResponse {
	return &extProcPb.ProcessingResponse{Response: &extProcPb.ProcessingResponse_ResponseBody{
		ResponseBody: &extProcPb.BodyResponse{Response: &extProcPb.CommonResponse{BodyMutation: mutation}}}}
}
