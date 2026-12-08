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

// This file implements the decode watchdog of PD fail-fast.
//
// gateway_pd_fail_fast.go covers a prefill leg that dies. It says nothing about
// the other half of the disaggregated request. In SGLang disaggregation the
// prefill leg's HTTP call only returns once the decode pod has taken the KV
// transfer, so a *successful* prefill is itself a statement about the decode
// pod: the request is in its running batch and it must start answering.
//
// When it does not - the decode pod's scheduler dies mid-request or wedges -
// nobody says so. The prefill goroutine finished happily, Envoy is waiting on a
// decode response that will never come, the ext_proc stream is parked in its
// select, and the client hangs until Envoy's route timeout, which is typically
// very long or disabled for streaming LLM routes. The routing context and its
// load accounting stay live the whole time, too.
//
// The watchdog gives that wait a deadline, in two phases:
//
//   - First response: once the prefill leg succeeded and until the first
//     response body chunk comes back from the decode pod, the stream fails the
//     request after a per-mode timeout. Nothing is armed before the prefill leg
//     succeeds: the prefill call has its own timeout, and its failure is
//     fail-fast's.
//   - Stream idle (streaming requests only): from the first chunk on, every
//     chunk pushes the deadline out by AIBRIX_DECODE_STREAM_IDLE_TIMEOUT, so
//     only a stream that goes silent mid-generation is killed.
//
// The first phase ends on a body chunk, not on the response headers, because
// the headers say nothing about the first token. SGLang serves a streaming
// completion as a Starlette StreamingResponse, which sends the headers before
// it starts iterating the generator; a decode pod that wedges before its first
// token still delivers them. On a streaming request the first chunk is the
// first token, so AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT measures time-to-first-
// token and 60s is generous - the same instant the gateway's
// llm.time_to_first_response_chunk span ends on. On a non-streaming request the
// engine answers only once the whole generation is finished, so the same wait
// is the entire decode; that mode has its own AIBRIX_DECODE_RESPONSE_TIMEOUT,
// off by default. Once its body arrives there is nothing left to be idle
// between, so stream idle is not armed for it.
//
// The watchdog is armed only for a request that carries a gateway-owned rid
// (leg.RID() != ""), i.e. only for SGLang PD. Every other stream selects on
// exactly the channels it did before: a nil timer channel and a nil wakeup
// channel both block forever.

package gateway

import (
	"net/http"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
)

const (
	// decodeWatchdogPhaseFirstResponse is the "phase" label of
	// GatewayPDDecodeWatchdogTotal and the "phase" field of the
	// pd_decode_watchdog log line.
	decodeWatchdogPhaseFirstResponse = "first_response"
	decodeWatchdogPhaseStreamIdle    = "stream_idle"

	// decodeWatchdogStatus is the "status" label the gateway's failed-request
	// counter carries for a watchdog kill, so it is separable from an upstream
	// 504 and from a prefill fail-fast in the same dashboards.
	decodeWatchdogStatus = "pd_decode_watchdog"
)

// decodeAbortClient is the client the stream side uses for watchdog aborts.
//
// The routers own an http.Client because they also send the prefill leg; the
// gateway Server has none, and the abort is the only outbound call the stream
// side makes, so one package-level client with the routers' pooling settings
// is enough. Like the routers' client it sets no Timeout: every abort carries
// its own AIBRIX_DECODE_ABORT_TIMEOUT deadline on the request context, and a
// client-level Timeout would silently cap a longer per-profile value.
var decodeAbortClient = &http.Client{
	Transport: pd.NewHTTPTransport(),
}

// decodeFirstMessageTimeout is the watchdog's budget for this particular
// stream; a non-positive value disables it.
//
// The two modes are not the same measurement, so they cannot share a number:
// for a streaming response the first body chunk is the first token, for a
// non-streaming one it is the finished answer.
func (st *processState) decodeFirstMessageTimeout() time.Duration {
	watchdog := st.routerCtx.PDOverrides().Watchdog
	if st.stream {
		return watchdog.FirstResponseTimeout
	}
	return watchdog.ResponseTimeout
}

// decodeWatchdogDeadline returns when the watchdog should fire for this stream
// and in which phase, or the zero time when nothing is armed.
//
// It is recomputed from the leg on every pass of the loop rather than kept as
// state, so every event that changes the answer - the prefill leg succeeding,
// the decode pod's first chunk, every later chunk, the response completing -
// re-arms or disarms the timer by construction, with no separate bookkeeping to
// keep in sync.
func (st *processState) decodeWatchdogDeadline() (time.Time, string) {
	leg := st.routerCtx.PDLeg()
	// No leg, no rid: not an SGLang PD request (or not routed yet). Nothing is
	// armed, and such a stream behaves exactly as it did without the watchdog.
	if leg == nil || leg.RID() == "" || st.completed {
		return time.Time{}, ""
	}

	last := leg.LastDecodeChunk()
	if last.IsZero() {
		// No body chunk yet, whether or not the headers already came back.
		succeededAt := leg.PrefillSucceededAt()
		timeout := st.decodeFirstMessageTimeout()
		if succeededAt.IsZero() || timeout <= 0 {
			return time.Time{}, ""
		}
		return succeededAt.Add(timeout), decodeWatchdogPhaseFirstResponse
	}

	timeout := st.routerCtx.PDOverrides().Watchdog.StreamIdleTimeout
	if !st.stream || timeout <= 0 {
		return time.Time{}, ""
	}
	return last.Add(timeout), decodeWatchdogPhaseStreamIdle
}

// armDecodeWatchdog (re)arms the stream's one-shot timer for d and returns the
// channel to select on.
//
// One timer per stream, reused: allocating a fresh one per loop pass would
// leave the old one pending in the runtime's heap until it fired. Reuse means
// Reset, and Reset is only safe on a stopped-and-drained timer, which is what
// stopDecodeWatchdog does.
func (st *processState) armDecodeWatchdog(d time.Duration) <-chan time.Time {
	if d < 0 {
		d = 0
	}
	if st.watchdog == nil {
		st.watchdog = time.NewTimer(d)
		return st.watchdog.C
	}
	st.stopDecodeWatchdog()
	st.watchdog.Reset(d)
	return st.watchdog.C
}

// stopDecodeWatchdog stops the stream's timer and drains a fire that may
// already be in flight. The drain never blocks, so it is also safe after the
// select already took the fire. Idempotent, and safe on a stream that never
// armed one, so Process can defer it unconditionally.
func (st *processState) stopDecodeWatchdog() {
	if st.watchdog == nil {
		return
	}
	if !st.watchdog.Stop() {
		select {
		case <-st.watchdog.C:
		default:
		}
	}
}

// handleDecodeWatchdog runs when the watchdog timer fires: the decode leg of
// this PD request has stopped talking. It aborts the decode leg, fails the
// client and returns the error that ends the ext_proc stream.
//
// What the client can still be told depends on whether its response has
// started, and the gateway cannot read that off the decode pod's headers: the
// headers reaching this stream does not mean they reached the client. Envoy
// holds the response at its headers until the first body chunk has been
// processed (v1.39 does; v1.33 released them as soon as ext_proc acknowledged
// them). So the first-response phase, which ends with the first chunk, is the
// one where the client may not have a status line yet, whatever the headers did:
//
//   - First response (no body chunk yet, headers or not): the gateway answers
//     the client the same way a prefill fail-fast does - an ImmediateResponse
//     with 504 and the usual OpenAI-shaped body, then a gRPC error close. See
//     failStreamOnPrefillFailure for why both are sent. When Envoy still holds
//     the headers the client gets that 504. When it already released them,
//     Envoy cannot replace a status line that is on its way and resets the
//     stream instead: the client sees a truncated response and a broken
//     connection. Without the ImmediateResponse, a gRPC error close alone would
//     reach a client whose headers are still held as an empty 500.
//   - Stream idle (a chunk went through, so the response has started): there
//     is nothing left to send. The stream is closed with codes.DeadlineExceeded:
//     with failure_mode_allow: false, which is what the Envoy configuration in
//     this repo uses, a failed ext_proc stream makes Envoy reset the downstream
//     and the upstream connection. The client sees a truncated response and a
//     broken connection - an error its HTTP client reports at once - rather
//     than a stream that never ends.
func (s *Server) handleDecodeWatchdog(srv extProcPb.ExternalProcessor_ProcessServer, st *processState, phase string) error {
	leg := st.routerCtx.PDLeg()
	decodeAddr, decodePod := leg.DecodeTarget()

	headersSent := leg.DecodeResponded()

	trigger := pd.AbortTriggerWatchdogStreamIdle
	timeout := st.routerCtx.PDOverrides().Watchdog.StreamIdleTimeout
	elapsed := time.Since(leg.LastDecodeChunk())
	if phase == decodeWatchdogPhaseFirstResponse {
		trigger = pd.AbortTriggerWatchdogFirstResponse
		timeout = st.decodeFirstMessageTimeout()
		elapsed = time.Since(leg.PrefillSucceededAt())
	}

	klog.ErrorS(nil, "pd_decode_watchdog",
		"request_id", st.requestID,
		"rid", leg.RID(),
		"decode_pod", decodePod,
		"decode_addr", decodeAddr,
		"phase", phase,
		"elapsed", elapsed,
		"timeout", timeout,
		"stream", st.stream,
		"headers_sent", headersSent)

	metrics.EmitMetricToPrometheus(&types.RoutingContext{Model: st.model}, nil,
		metrics.GatewayPDDecodeWatchdogTotal, &metrics.SimpleMetricValue{Value: 1.0},
		map[string]string{"phase": phase})

	// Tell the decode pod to drop the request so it stops holding KV pages for
	// a client that is about to be disconnected. Non-blocking, and it only
	// holds the leg, which outlives the routing context released when this
	// stream ends.
	pd.AbortDecodeLegOnWatchdog(decodeAbortClient, leg, st.requestID, st.model, trigger)

	if phase == decodeWatchdogPhaseFirstResponse {
		// What the missing message was: a first token on a streaming request,
		// the finished answer on a non-streaming one. The phase label stays
		// first_response either way, and the log line already carries "stream".
		what := "did not start responding within "
		closeErr := status.Errorf(codes.DeadlineExceeded, "pd decode leg sent nothing within %s", timeout)
		switch {
		case !st.stream:
			what = "did not finish responding within "
		case headersSent:
			// The decode pod's headers arrived, its first token did not.
			what = "sent response headers but no body within "
			closeErr = status.Errorf(codes.DeadlineExceeded, "pd decode leg sent headers but no body within %s", timeout)
		}
		resp := util.BuildErrorResponse(envoyTypePb.StatusCode_GatewayTimeout,
			"decode pod "+decodePod+" "+what+timeout.String(),
			"", "",
			HeaderErrorPDDecode, "true",
			HeaderRequestID, st.requestID)
		return s.failStreamWithResponse(srv, st, resp, envoyTypePb.StatusCode_GatewayTimeout, decodeWatchdogStatus, closeErr)
	}

	// A chunk went through, so the response is already on its way to the client
	// and there is nothing to send - only the same terminal bookkeeping every
	// failed stream does, and the close that resets both connections.
	if st.routerCtx != nil {
		st.routerCtx.RespError = true
	}
	s.emitStreamFailureCounters(st, envoyTypePb.StatusCode_GatewayTimeout, decodeWatchdogStatus)
	s.finishRequestCount(st)
	return status.Errorf(codes.DeadlineExceeded, "pd decode leg stopped sending for %s", timeout)
}
