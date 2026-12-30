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

package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/transfer"
	"github.com/vllm-project/aibrix/pkg/types"
)

const (
	vllmTestBody = `{"model":"m","prompt":"hi","stream":true}`
	// What vLLM v0.36.0 returns in push mode: the transfer_id is not echoed.
	vllmPrefillResponse = `{"id":"x","kv_transfer_params":{"do_remote_prefill":true,"do_remote_decode":false,` +
		`"remote_block_ids":[[1,2]],"remote_engine_id":"e","remote_host":"0.0.0.0","remote_port":5600}}`
)

func useConnector(t *testing.T, name string) {
	t.Helper()
	original := connectorTypeFunc
	t.Cleanup(func() { connectorTypeFunc = original })
	SetConnectorTypeFunc(func() string { return name })
}

func newVLLMCtx(requestID string) *types.RoutingContext {
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("pd"), "m", "", requestID, "")
	ctx.ReqPath = "/v1/completions"
	ctx.Engine = "vllm"
	ctx.ReqBody = []byte(vllmTestBody)
	return ctx
}

// vllmDispatch runs one PD dispatch and returns the transfer_id on each leg.
func vllmDispatch(t *testing.T, ctx *types.RoutingContext) (prefillID, decodeID string) {
	t.Helper()
	h, pod := &VLLMHandler{}, ridTestPod("prefill-1", "10.0.0.1")

	prefillBody, err := h.AugmentPrefillRequest(ctx, pod, ctx.ReqBody)
	require.NoError(t, err)
	assert.Equal(t, vllmTestBody, string(ctx.ReqBody), "the decode body changes only once the prefill has answered")
	require.NoError(t, h.MergePrefillResponse(ctx, []byte(vllmPrefillResponse), pod))

	return gjson.GetBytes(prefillBody, "kv_transfer_params.transfer_id").String(),
		gjson.GetBytes(ctx.ReqBody, "kv_transfer_params.transfer_id").String()
}

func TestVLLMTransferIDOnBothLegs(t *testing.T) {
	useConnector(t, transfer.ConnectorTypeSHFS)
	ctx := newVLLMCtx("req-1")

	prefillID, decodeID := vllmDispatch(t, ctx)

	assert.True(t, strings.HasPrefix(prefillID, "req-1-"), "transfer_id should start with the request id: %s", prefillID)
	assert.Equal(t, prefillID, decodeID, "vLLM pairs the two legs by transfer_id")
	assert.Equal(t, "req-1", ctx.RequestID, "X-Request-Id is sent from RequestID and must not change")

	kv := gjson.GetBytes(ctx.ReqBody, "kv_transfer_params")
	assert.Equal(t, "10.0.0.1", kv.Get("remote_host").String())
	assert.Equal(t, "[[1,2]]", kv.Get("remote_block_ids").Raw)
}

// Requests of one trace, and a client retry within it, arrive with the same
// RequestID (the trace id of the traceparent header).
func TestVLLMTransferIDDiffersForSharedRequestID(t *testing.T) {
	useConnector(t, transfer.ConnectorTypeSHFS)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"

	seen := map[string]bool{}
	for range 16 {
		prefillID, decodeID := vllmDispatch(t, newVLLMCtx(traceID))
		assert.Equal(t, prefillID, decodeID)
		assert.False(t, seen[prefillID], "transfer_id repeated: %s", prefillID)
		seen[prefillID] = true
	}
}

// A second dispatch on the same routing context must not reuse the first id.
func TestVLLMTransferIDRenewedOnRetry(t *testing.T) {
	useConnector(t, transfer.ConnectorTypeSHFS)
	ctx := newVLLMCtx("req-1")

	first, _ := vllmDispatch(t, ctx)
	ctx.ReqBody = []byte(vllmTestBody)
	prefillID, decodeID := vllmDispatch(t, ctx)

	assert.NotEqual(t, first, prefillID)
	assert.Equal(t, prefillID, decodeID)
}

func TestVLLMPrefillWithoutTransferParams(t *testing.T) {
	useConnector(t, transfer.ConnectorTypeSHFS)
	h, pod := &VLLMHandler{}, ridTestPod("prefill-1", "10.0.0.1")

	for _, tt := range []struct {
		name, response string
		wantErr        bool
	}{
		{"null", `{"id":"x","kv_transfer_params":null}`, false},
		{"missing", `{"id":"x"}`, false},
		{"malformed", `{"id":"x","kv_transfer_params":"str"}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newVLLMCtx("req-1")
			_, err := h.AugmentPrefillRequest(ctx, pod, ctx.ReqBody)
			require.NoError(t, err)

			err = h.MergePrefillResponse(ctx, []byte(tt.response), pod)
			assert.Equal(t, tt.wantErr, err != nil, "err: %v", err)
			assert.Equal(t, vllmTestBody, string(ctx.ReqBody), "decode must run its own prefill, not wait for a transfer")
		})
	}
}

func TestVLLMNixlAgentGetsNoTransferID(t *testing.T) {
	useConnector(t, transfer.ConnectorTypeNIXL)
	ctx := newVLLMCtx("req-1")

	prefillBody, err := (&VLLMHandler{}).AugmentPrefillRequest(ctx, ridTestPod("prefill-1", "10.0.0.1"), ctx.ReqBody)
	require.NoError(t, err)
	assert.Equal(t, vllmTestBody, string(prefillBody))
}

// BenchmarkVLLMHandler covers the gateway's JSON work for one PD dispatch: the
// prefill request body and the decode request body, for an 8 kB client body.
func BenchmarkVLLMHandler(b *testing.B) {
	h, pod := &VLLMHandler{}, ridTestPod("prefill-1", "10.0.0.1")
	body := []byte(`{"model":"m","prompt":"` + strings.Repeat("x", 8000) + `","stream":true}`)
	ctx := newVLLMCtx("4bf92f3577b34da6a3ce929d0e0e4736")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx.ReqBody = body
		if _, err := h.AugmentPrefillRequest(ctx, pod, ctx.ReqBody); err != nil {
			b.Fatal(err)
		}
		if err := h.MergePrefillResponse(ctx, []byte(vllmPrefillResponse), pod); err != nil {
			b.Fatal(err)
		}
	}
}
