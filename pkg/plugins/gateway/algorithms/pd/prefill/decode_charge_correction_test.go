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

package prefill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/engine"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// The router charges the decode pod an estimate from the request body's size
// (60,000 tokens here, as for a request with a ~240 KB inline image). Once the
// prefill response reports usage.prompt_tokens, the charge becomes that count.
func TestExecuteCorrectsDecodeChargeFromPrefillUsage(t *testing.T) {
	const (
		decodeKey = "default/decode-1"
		estimate  = 60_000.0
	)
	cases := []struct {
		name   string
		engine string
		status int
		body   string
		want   float64
	}{
		{name: "vllm sync prefill reports usage", engine: "vllm", status: http.StatusOK,
			body: `{"choices":[],"usage":{"prompt_tokens":1052,"completion_tokens":1,"total_tokens":1053}}`, want: 1052},
		{name: "sglang async prefill reports usage", engine: sglangEngine, status: http.StatusOK,
			body: `{"choices":[],"usage":{"prompt_tokens":1052,"completion_tokens":1,"total_tokens":1053}}`, want: 1052},
		{name: "response without usage keeps the estimate", engine: "vllm", status: http.StatusOK,
			body: `{"choices":[]}`, want: estimate},
		{name: "non-numeric prompt_tokens keeps the estimate", engine: "vllm", status: http.StatusOK,
			body: `{"usage":{"prompt_tokens":"1052"}}`, want: estimate},
		{name: "zero prompt_tokens keeps the estimate", engine: "vllm", status: http.StatusOK,
			body: `{"usage":{"prompt_tokens":0}}`, want: estimate},
		{name: "infinite prompt_tokens keeps the estimate", engine: "vllm", status: http.StatusOK,
			body: `{"usage":{"prompt_tokens":1e999}}`, want: estimate},
		{name: "implausibly large prompt_tokens keeps the estimate", engine: "vllm", status: http.StatusOK,
			body: `{"usage":{"prompt_tokens":1e308}}`, want: estimate},
		{name: "failed prefill keeps the estimate", engine: "vllm", status: http.StatusInternalServerError,
			body: `{"error":"boom","usage":{"prompt_tokens":1052}}`, want: estimate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefillSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer prefillSrv.Close()
			_, decodeSrv := newAbortSink(t)
			defer decodeSrv.Close()

			exec := failFastExecutor()
			ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("pd"), "test-model", "message",
				"req-"+strings.ReplaceAll(tc.name, " ", "-"), "user")
			ctx.ReqPath = "/v1/chat/completions"
			ctx.Engine = tc.engine
			ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
			ctx.SetDecodeTarget(strings.TrimPrefix(decodeSrv.URL, "http://"), "decode-1")
			exec.tokenLoad.AcquireDecodeWithTTL(ctx.TrackerKey(), decodeKey, estimate, 0)

			prefillPod := failFastPod(t, "prefill-1", strings.TrimPrefix(prefillSrv.URL, "http://"))
			prefillKey := utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)
			// Registered as the router's Select does, so the count below drops
			// to 0 only once prefillDone has run (sync, or the async goroutine).
			exec.tracker.AddPrefillRequest(ctx.TrackerKey(), prefillKey)
			_ = exec.Execute(ctx, prefillPod, engine.Resolve(tc.engine), LogContext{})
			require.Eventually(t, func() bool {
				return exec.tracker.GetPrefillRequestCountsForPod(prefillKey) == 0
			}, 2*time.Second, 10*time.Millisecond)
			assert.Equal(t, tc.want, exec.tokenLoad.GetDecodeLoad(decodeKey))
		})
	}
}

// Without a decode charge (another decode policy), a prefill response with
// usage changes nothing.
func TestExecuteWithoutDecodeChargeIgnoresUsage(t *testing.T) {
	prefillSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":1052}}`))
	}))
	defer prefillSrv.Close()

	exec := failFastExecutor()
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("pd"), "test-model", "message", "req-no-charge", "user")
	ctx.ReqPath = "/v1/chat/completions"
	ctx.Engine = "vllm"
	ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)

	prefillPod := failFastPod(t, "prefill-1", strings.TrimPrefix(prefillSrv.URL, "http://"))
	require.NoError(t, exec.Execute(ctx, prefillPod, engine.Resolve("vllm"), LogContext{}))
	assert.Zero(t, exec.tokenLoad.GetDecodeLoad("default/decode-1"))
	tokens, charges, _ := exec.tokenLoad.DecodeLedgerState("default/decode-1")
	assert.Zero(t, tokens)
	assert.Zero(t, charges)
}

func TestExecuteRecordsPrefillCachedTokens(t *testing.T) {
	cases := []struct {
		name        string
		engine      string
		body        string
		wantOK      bool
		wantInvalid bool
		wantVal     int64
	}{
		{
			name:    "vllm sync prefill positive prompt_tokens_details.cached_tokens",
			engine:  "vllm",
			body:    `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":64}}}`,
			wantOK:  true,
			wantVal: 64,
		},
		{
			name:    "vllm sync prefill explicit zero cached_tokens (cold miss)",
			engine:  "vllm",
			body:    `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":0}}}`,
			wantOK:  true,
			wantVal: 0,
		},
		{
			name:    "sglang async prefill records cached_tokens before PrefillSucceeded",
			engine:  sglangEngine,
			body:    `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":32}}}`,
			wantOK:  true,
			wantVal: 32,
		},
		{
			name:    "responses api input_tokens_details.cached_tokens",
			engine:  "vllm",
			body:    `{"choices":[],"usage":{"input_tokens":80,"input_tokens_details":{"cached_tokens":48}}}`,
			wantOK:  true,
			wantVal: 48,
		},
		{
			name:    "anthropic cache_read_input_tokens",
			engine:  "vllm",
			body:    `{"choices":[],"usage":{"input_tokens":20,"cache_read_input_tokens":80}}`,
			wantOK:  true,
			wantVal: 80,
		},
		{
			name:   "null cached_tokens leaves PDLeg unset",
			engine: "vllm",
			body:   `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":null}}}`,
		},
		{
			name:   "null higher-priority cached_tokens stops search and does not fall back to cache_read_input_tokens",
			engine: "vllm",
			body:   `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":null},"cache_read_input_tokens":20}}`,
		},
		{
			name:        "negative cached_tokens marks PDLeg invalid",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":-5}}}`,
			wantInvalid: true,
		},
		{
			name:        "float cached_tokens marks PDLeg invalid",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":12.5}}}`,
			wantInvalid: true,
		},
		{
			name:        "overflow scientific cached_tokens marks PDLeg invalid",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":1e308}}}`,
			wantInvalid: true,
		},
		{
			name:        "decimal overflow cached_tokens marks PDLeg invalid",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":99999999999999999999999}}}`,
			wantInvalid: true,
		},
		{
			name:        "maxInt64 cached_tokens marks PDLeg invalid",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":9223372036854775807}}}`,
			wantInvalid: true,
		},
		{
			name:        "string cached_tokens marks PDLeg invalid without falling back",
			engine:      "vllm",
			body:        `{"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":"bad"},"cache_read_input_tokens":20}}`,
			wantInvalid: true,
		},
		{
			name:   "omitted cached_tokens leaves PDLeg unset",
			engine: "vllm",
			body:   `{"choices":[],"usage":{"prompt_tokens":100}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefillSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer prefillSrv.Close()
			_, decodeSrv := newAbortSink(t)
			defer decodeSrv.Close()

			exec := failFastExecutor()
			ctx := types.NewRoutingContext(context.Background(), types.RouterPD, "test-model", "message",
				"req-cache-"+strings.ReplaceAll(tc.name, " ", "-"), "user")
			ctx.ReqPath = "/v1/chat/completions"
			ctx.Engine = tc.engine
			ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
			ctx.SetDecodeTarget(strings.TrimPrefix(decodeSrv.URL, "http://"), "decode-1")

			prefillPod := failFastPod(t, "prefill-1", strings.TrimPrefix(prefillSrv.URL, "http://"))
			prefillKey := utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)
			exec.tracker.AddPrefillRequest(ctx.TrackerKey(), prefillKey)

			require.NoError(t, exec.Execute(ctx, prefillPod, engine.Resolve(tc.engine), LogContext{}))
			require.Eventually(t, func() bool {
				return exec.tracker.GetPrefillRequestCountsForPod(prefillKey) == 0
			}, 2*time.Second, 10*time.Millisecond)

			got, ok := ctx.PDLeg().PrefillCachedTokens()
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantInvalid, ctx.PDLeg().PrefillCachedTokensInvalid())
			if tc.wantOK {
				require.Equal(t, tc.wantVal, got)
			}
		})
	}
}
