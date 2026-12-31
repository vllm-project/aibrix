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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

// sentinelNull is a test-only sentinel meaning "the expected value should be JSON null".
const sentinelNull = "<null>"

// mockRateLimiter implements ratelimiter.RateLimiter for testing
type mockRateLimiter struct {
	mock.Mock
}

func (m *mockRateLimiter) Get(ctx context.Context, key string) (int64, error) {
	args := m.Called(ctx, key)
	return args.Get(0).(int64), args.Error(1)
}

func (m *mockRateLimiter) GetLimit(ctx context.Context, key string) (int64, error) {
	args := m.Called(ctx, key)
	return args.Get(0).(int64), args.Error(1)
}

func (m *mockRateLimiter) Incr(ctx context.Context, key string, val int64, window ...time.Duration) (int64, error) {
	args := m.Called(ctx, key, val)
	return args.Get(0).(int64), args.Error(1)
}

func TestIsLanguageRequest(t *testing.T) {
	tests := []struct {
		name        string
		requestPath string
		want        bool
	}{
		{
			name:        "chat completions is language",
			requestPath: "/v1/chat/completions",
			want:        true,
		},
		{
			name:        "chat completions batch is language",
			requestPath: "/v1/chat/completions/batch",
			want:        true,
		},
		{
			name:        "messages alias is language",
			requestPath: "/v1/messages",
			want:        true,
		},
		{
			name:        "completions is language",
			requestPath: "/v1/completions",
			want:        true,
		},
		{
			name:        "embeddings is language",
			requestPath: "/v1/embeddings",
			want:        true,
		},
		{
			name:        "images generations is not language",
			requestPath: "/v1/images/generations",
			want:        false,
		},
		{
			name:        "images edits is not language",
			requestPath: "/v1/images/edits",
			want:        false,
		},
		{
			name:        "video generations is not language",
			requestPath: "/v1/video/generations",
			want:        false,
		},
		{
			name:        "audio transcriptions is not language",
			requestPath: "/v1/audio/transcriptions",
			want:        false,
		},
		{
			name:        "audio translations is not language",
			requestPath: "/v1/audio/translations",
			want:        false,
		},
		{
			name:        "videos create is not language",
			requestPath: "/v1/videos",
			want:        false,
		},
		{
			name:        "videos sync is not language",
			requestPath: "/v1/videos/sync",
			want:        false,
		},
		{
			name:        "videos status poll is not language",
			requestPath: "/v1/videos/video_gen_abc123",
			want:        false,
		},
		{
			name:        "videos content download is not language",
			requestPath: "/v1/videos/video_gen_abc123/content",
			want:        false,
		},
		{
			name:        "tokenize is not language",
			requestPath: "/tokenize",
			want:        false,
		},
		{
			name:        "messages count_tokens is not language",
			requestPath: "/v1/messages/count_tokens",
			want:        false,
		},
		{
			name:        "pooling is language",
			requestPath: "/pooling",
			want:        true,
		},
		{
			name:        "decisions is language",
			requestPath: "/v1/decisions",
			want:        true,
		},
		{
			name:        "systemone is language",
			requestPath: "/v1/systemone",
			want:        true,
		},
		{
			name:        "score is language",
			requestPath: "/v1/score",
			want:        true,
		},
		{
			name:        "audio speech is not language",
			requestPath: "/v1/audio/speech",
			want:        false,
		},
		{
			name:        "audio speech batch is not language",
			requestPath: "/v1/audio/speech/batch",
			want:        false,
		},
		{
			name:        "audio generate is not language",
			requestPath: "/v1/audio/generate",
			want:        false,
		},
		{
			name:        "empty path is language",
			requestPath: "",
			want:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isLanguageRequest(tt.requestPath)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSlowestTTFTStage(t *testing.T) {
	tests := []struct {
		name       string
		routing    time.Duration
		prefill    time.Duration
		kvTransfer time.Duration
		want       string
	}{
		{"routing dominates", 5 * time.Second, time.Second, 500 * time.Millisecond, "routing"},
		{"prefill dominates", time.Second, 5 * time.Second, 500 * time.Millisecond, "prefill"},
		{"kv transfer dominates", time.Second, 500 * time.Millisecond, 5 * time.Second, "kv_transfer"},
		{"all zero falls back to routing", 0, 0, 0, "routing"},
		{"negative kv transfer never wins", time.Second, time.Second, -time.Second, "routing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, slowestTTFTStage(tt.routing, tt.prefill, tt.kvTransfer))
		})
	}
}

// TestRequestEndHelperSlowTTFLabelsAreBounded ensures per-request values never
// become Prometheus labels. The former high-cardinality labels are still
// registered, so re-adding one produces more than one series.
func TestRequestEndHelperSlowTTFLabelsAreBounded(t *testing.T) {
	labelNames := []string{
		"gateway_pod", "model", "lora_adapter",
		"request_id", "routing_time_taken", "prefill_time_taken",
		"kv_transfer_time_taken", "ttft", "decode_time_taken",
		"p_bucket", "c_bucket", "ttft_bucket", "slowest_stage",
	}
	counter, cleanup := metrics.SetupCounterMetricsForTest(metrics.GatewayFirstTokenDelayOver1sTotal, labelNames)
	defer cleanup()

	server := &Server{}
	now := time.Now()
	for i := 0; i < 64; i++ {
		requestTime := now.Add(-3*time.Second - time.Duration(i)*time.Millisecond)
		ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "", fmt.Sprintf("req-%d", i), "")
		ctx.Stream = true
		ctx.RequestTime = requestTime
		ctx.PrefillStartTime = requestTime.Add(10*time.Millisecond + time.Duration(i)*time.Microsecond)
		ctx.PrefillEndTime = ctx.PrefillStartTime.Add(20*time.Millisecond + time.Duration(i)*time.Microsecond)
		ctx.FirstTokenTime = ctx.PrefillEndTime.Add(2*time.Second + time.Duration(i)*time.Microsecond)
		server.requestEndHelper(ctx, now, 100, 10, 110)
		ctx.Delete()
	}

	assert.Equal(t, 1, testutil.CollectAndCount(counter),
		"64 requests with distinct IDs and timings must share one bounded series")
}

func TestTokenBucketLabel(t *testing.T) {
	tests := []struct {
		name   string
		tokens int64
		want   string
	}{
		{"zero", 0, "0-256"},
		{"small", 100, "0-256"},
		{"boundary 256", 256, "256-512"},
		{"mid range", 500, "256-512"},
		{"boundary 512", 512, "512-1024"},
		{"1024", 1024, "1024-2048"},
		{"2048", 2048, "2048-4096"},
		{"4096", 4096, "4096-8192"},
		{"8192", 8192, "8192-16384"},
		{"16384", 16384, "16384-32768"},
		{"32768", 32768, "32768+"},
		{"large", 100000, "32768+"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tokenBucketLabel(tt.tokens)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDurationBucketLabel(t *testing.T) {
	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"zero", 0, "0-1ms"},
		{"sub millisecond", 500 * time.Microsecond, "0-1ms"},
		{"1ms", time.Millisecond, "1-2ms"},
		{"2ms", 2 * time.Millisecond, "2-5ms"},
		{"5ms", 5 * time.Millisecond, "5-10ms"},
		{"10ms", 10 * time.Millisecond, "10-20ms"},
		{"50ms", 50 * time.Millisecond, "50-100ms"},
		{"100ms", 100 * time.Millisecond, "100-200ms"},
		{"500ms", 500 * time.Millisecond, "500-1000ms"},
		{"1s", time.Second, "1000-2000ms"},
		{"5s", 5 * time.Second, "5000ms+"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := durationBucketLabel(tt.d)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTotalTimeBucketLabel(t *testing.T) {
	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"zero", 0, "0-100ms"},
		{"50ms", 50 * time.Millisecond, "0-100ms"},
		{"100ms", 100 * time.Millisecond, "100-250ms"},
		{"250ms", 250 * time.Millisecond, "250-500ms"},
		{"500ms", 500 * time.Millisecond, "500-1000ms"},
		{"1s", time.Second, "1000-5000ms"},
		{"5s", 5 * time.Second, "5000-20000ms"},
		{"20s", 20 * time.Second, "20000-60000ms"},
		{"30s", 30 * time.Second, "20000-60000ms"},
		{"60s", 60 * time.Second, "60000ms+"},
		{"90s", 90 * time.Second, "60000ms+"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := totalTimeBucketLabel(tt.d)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestProcessLanguageResponse_PartialChunk(t *testing.T) {
	requestID := "test-partial-" + time.Now().Format("150405.000")
	body := []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`)

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        body,
			EndOfStream: false,
		},
	}

	res, complete, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, req)

	assert.False(t, complete)
	assert.Equal(t, int64(0), promptTokens)
	assert.Equal(t, int64(0), completionTokens)
	assert.Equal(t, int64(0), totalTokens)
	assert.NotNil(t, res)
	assert.NotNil(t, res.GetResponseBody())
	assert.NotNil(t, res.GetResponseBody().GetResponse())
}

func TestProcessLanguageResponse_ValidFullResponse(t *testing.T) {
	requestID := "test-valid-" + time.Now().Format("150405.000")
	body := []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`)

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        body,
			EndOfStream: true,
		},
	}

	res, complete, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, req)

	// processLanguageResponse returns complete=false for valid case (no early return)
	assert.False(t, complete)
	assert.Equal(t, int64(10), promptTokens)
	assert.Equal(t, int64(5), completionTokens)
	assert.Equal(t, int64(15), totalTokens)
	assert.Nil(t, res) // No error response for valid case
}

// TestProcessLanguageResponse_DecisionsResponse locks in that SGLang's /v1/decisions body
// needs no special handling: it carries "model" and a usage block of prompt_tokens and
// total_tokens (equal, nothing is generated), so it is metered like any language response.
func TestProcessLanguageResponse_DecisionsResponse(t *testing.T) {
	requestID := "test-decisions-" + time.Now().Format("150405.000")
	body := []byte(`{"object": "decisions", "model": "decider", "prompt_format_version": 1, "answers": {"q1": {"type": "choice", "probabilities": {"a": 0.7, "b": 0.3}, "label_mass": 0.99, "choice": "a"}}, "usage": {"prompt_tokens": 42, "completion_tokens": 0, "total_tokens": 42}}`)

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        body,
			EndOfStream: true,
		},
	}

	res, complete, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, req)

	assert.False(t, complete)
	assert.Nil(t, res)
	assert.Equal(t, int64(42), promptTokens)
	assert.Equal(t, int64(0), completionTokens)
	assert.Equal(t, int64(42), totalTokens)
}

// TestProcessLanguageResponse_ScoreResponse locks in that SGLang's /v1/score body needs no
// special handling: it carries "model" and an optional usage block, so it is metered like
// any language response, and the nil response leaves the body, score matrices included,
// to reach the client as the engine sent it.
func TestProcessLanguageResponse_ScoreResponse(t *testing.T) {
	tests := []struct {
		name                      string
		chunks                    []string
		prompt, completion, total int64
	}{
		{
			name:   "pointwise",
			chunks: []string{`{"scores": [[0.91, 0.09], [0.12, 0.88]], "model": "scorer", "usage": {"prompt_tokens": 30, "completion_tokens": 0, "total_tokens": 30}, "object": "scoring"}`},
			prompt: 30, total: 30,
		},
		{
			name:   "setwise with pooled hidden states",
			chunks: []string{`{"scores": [[[0.7, 0.3], [0.4, 0.6]], [[0.2, 0.8]]], "pooled_hidden_states": [[[0.1, 0.2], null], [[0.3, 0.4]]], "model": "scorer", "usage": {"prompt_tokens": 51, "completion_tokens": 0, "total_tokens": 51}, "object": "scoring"}`},
			prompt: 51, total: 51,
		},
		{
			name:   "split across chunks",
			chunks: []string{`{"scores": [[0.5, 0.5]], "model": "sco`, `rer", "usage": {"prompt_tokens": 8, "total_tokens": 8}}`},
			prompt: 8, total: 8,
		},
		{
			name:   "no usage",
			chunks: []string{`{"scores": [[1.0]], "model": "scorer", "object": "scoring"}`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := "test-score-" + tt.name + "-" + time.Now().Format("150405.000")

			var res *extProcPb.ProcessingResponse
			var complete bool
			var prompt, completion, total int64
			for i, chunk := range tt.chunks {
				req := &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        []byte(chunk),
						EndOfStream: i == len(tt.chunks)-1,
					},
				}
				res, complete, prompt, completion, total = processLanguageResponse(requestID, req)
				if i < len(tt.chunks)-1 {
					assert.Nil(t, res.GetResponseBody().GetResponse().GetBodyMutation(), "a partial chunk must pass through unchanged")
				}
			}

			assert.False(t, complete)
			assert.Nil(t, res, "a nil response forwards the engine's body untouched")
			assert.Equal(t, tt.prompt, prompt)
			assert.Equal(t, tt.completion, completion)
			assert.Equal(t, tt.total, total)
		})
	}
}

// systemOneResponseBody is SGLang's /v1/systemone body: "model" and a usage block of
// input_tokens/output_tokens only, with no total_tokens.
const systemOneResponseBody = `{"model": "decider", "answers": {"team": {"type": "choice", "choice": "billing", "confidence": 0.8, "probabilities": {"billing": 0.9, "support": 0.1}, "x_label_mass": 0.99}}, "usage": {"input_tokens": 120, "output_tokens": 0}}`

// TestProcessLanguageResponse_SystemOneResponse locks in that a usage block without
// total_tokens is still metered: the prompt count comes from input_tokens and the total
// is derived, because HandleResponseBody skips accounting for a zero total.
func TestProcessLanguageResponse_SystemOneResponse(t *testing.T) {
	requestID := "test-systemone-" + time.Now().Format("150405.000")

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        []byte(systemOneResponseBody),
			EndOfStream: true,
		},
	}

	res, complete, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, req)

	assert.False(t, complete)
	assert.Nil(t, res)
	assert.Equal(t, int64(120), promptTokens)
	assert.Equal(t, int64(0), completionTokens)
	assert.Equal(t, int64(120), totalTokens)
}

// vLLM's /v1/decisions body is OpenAI's format: "answers" is an array, and the usage block
// names input_tokens, output_tokens and total_tokens next to two detail objects.
const vllmDecisionsResponseBody = `{"model": "decider", "answers": [{"type": "predicate", "name": "urgent", "probability": 0.12}, {"type": "choice", "name": "team", "choice": "billing", "probabilities": [{"value": "billing", "probability": 0.9}, {"value": "shipping", "probability": 0.1}], "confidence": 0.88}], "usage": {"input_tokens": 254, "input_tokens_details": {"cached_tokens": 128, "cache_write_tokens": 0}, "output_tokens": 2, "output_tokens_details": {"reasoning_tokens": 0}, "total_tokens": 256}}`

// vLLM's /v1/systemone body: input_tokens and output_tokens with no total_tokens, where
// output_tokens counts the label tokens read, and a diagnostics block next to the answers.
const vllmSystemOneResponseBody = `{"id": "decision-1", "object": "structured_decision", "created": 1790000000, "model": "decider", "answers": {"team": {"type": "choice", "choice": "billing", "probabilities": {"billing": 0.97, "shipping": 0.03}, "confidence": 0.9}}, "usage": {"input_tokens": 142, "output_tokens": 3}, "diagnostics": {"team": {"label_mass": 0.93, "argmax_is_label": true}}}`

// TestProcessLanguageResponse_VLLMDecisionResponses locks in that the bodies vLLM sends for
// both decision APIs are metered like any language response: the detail objects and the
// array-valued answers are ignored, an explicit total is kept, and a missing one is derived.
func TestProcessLanguageResponse_VLLMDecisionResponses(t *testing.T) {
	tests := []struct {
		name                      string
		body                      string
		prompt, completion, total int64
	}{
		{name: "decisions", body: vllmDecisionsResponseBody, prompt: 254, completion: 2, total: 256},
		{name: "systemone", body: vllmSystemOneResponseBody, prompt: 142, completion: 3, total: 145},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := "test-vllm-" + tt.name + "-" + time.Now().Format("150405.000")
			req := &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(tt.body),
					EndOfStream: true,
				},
			}

			res, complete, prompt, completion, total := processLanguageResponse(requestID, req)

			assert.False(t, complete)
			assert.Nil(t, res, "a nil response forwards the engine's body untouched")
			assert.Equal(t, tt.prompt, prompt)
			assert.Equal(t, tt.completion, completion)
			assert.Equal(t, tt.total, total)
		})
	}
}

func TestProcessLanguageResponse_TotalTokens(t *testing.T) {
	tests := []struct {
		name                      string
		usage                     string
		prompt, completion, total int64
	}{
		{
			name:       "derived from prompt and completion when absent",
			usage:      `{"prompt_tokens": 10, "completion_tokens": 5}`,
			prompt:     10,
			completion: 5,
			total:      15,
		},
		{
			name:       "derived from input and output aliases when absent",
			usage:      `{"input_tokens": 7, "output_tokens": 3}`,
			prompt:     7,
			completion: 3,
			total:      10,
		},
		{
			name:       "explicit total is kept even when it differs from the sum",
			usage:      `{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 20}`,
			prompt:     10,
			completion: 5,
			total:      20,
		},
		{
			name:       "explicit zero total is not overridden",
			usage:      `{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 0}`,
			prompt:     10,
			completion: 5,
			total:      0,
		},
		{
			name:  "empty usage stays unmetered",
			usage: `{}`,
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := fmt.Sprintf("test-total-tokens-%d-%s", i, time.Now().Format("150405.000"))
			req := &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        []byte(`{"model": "m", "usage": ` + tt.usage + `}`),
					EndOfStream: true,
				},
			}

			res, _, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, req)

			assert.Nil(t, res)
			assert.Equal(t, tt.prompt, promptTokens)
			assert.Equal(t, tt.completion, completionTokens)
			assert.Equal(t, tt.total, totalTokens)
		})
	}
}

func TestProcessLanguageResponse_InvalidJSON(t *testing.T) {
	requestID := "test-invalid-json-" + time.Now().Format("150405.000")
	body := []byte(`{invalid json}`)

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        body,
			EndOfStream: true,
		},
	}

	res, complete, _, _, _ := processLanguageResponse(requestID, req)

	assert.True(t, complete)
	assert.NotNil(t, res)
	// util.BuildErrorResponse returns ImmediateResponse, not ResponseBody
	immResp := res.GetImmediateResponse()
	assert.NotNil(t, immResp)
	headers := immResp.GetHeaders().GetSetHeaders()
	found := false
	for _, h := range headers {
		if h.Header.Key == HeaderErrorResponseUnmarshal {
			found = true
			break
		}
	}
	assert.True(t, found, "expected HeaderErrorResponseUnmarshal in response")
}

func TestProcessLanguageResponse_EmptyModel(t *testing.T) {
	requestID := "test-empty-model-" + time.Now().Format("150405.000")
	body := []byte(`{"model": "", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`)

	req := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        body,
			EndOfStream: true,
		},
	}

	res, complete, _, _, _ := processLanguageResponse(requestID, req)

	assert.True(t, complete)
	assert.NotNil(t, res)
	immResp := res.GetImmediateResponse()
	assert.NotNil(t, immResp)
	headers := immResp.GetHeaders().GetSetHeaders()
	found := false
	for _, h := range headers {
		if h.Header.Key == HeaderErrorResponseUnknown {
			found = true
			break
		}
	}
	assert.True(t, found, "expected HeaderErrorResponseUnknown in response")
}

func TestProcessLanguageResponse_ChunkedAccumulation(t *testing.T) {
	requestID := "test-chunked-" + time.Now().Format("150405.000")

	// First chunk - partial
	chunk1 := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        []byte(`{"model": "test-model", "usage": {"prompt_tokens": `),
			EndOfStream: false,
		},
	}
	res1, complete1, _, _, _ := processLanguageResponse(requestID, chunk1)
	assert.False(t, complete1)
	assert.NotNil(t, res1)

	// Second chunk - complete
	chunk2 := &extProcPb.ProcessingRequest_ResponseBody{
		ResponseBody: &extProcPb.HttpBody{
			Body:        []byte(`10, "completion_tokens": 5, "total_tokens": 15}}`),
			EndOfStream: true,
		},
	}
	_, complete2, promptTokens, completionTokens, totalTokens := processLanguageResponse(requestID, chunk2)
	assert.False(t, complete2) // processLanguageResponse returns complete=false for valid case
	assert.Equal(t, int64(10), promptTokens)
	assert.Equal(t, int64(5), completionTokens)
	assert.Equal(t, int64(15), totalTokens)
}

func TestProcessLanguageResponse_UpstreamErrorNormalization(t *testing.T) {
	tests := []struct {
		name      string
		chunks    [][]byte
		wantCode  envoyTypePb.StatusCode
		wantMsg   string
		wantType  string
		wantParam string // sentinelNull means expect JSON null
	}{
		{
			name:      "nested shape passthrough",
			chunks:    [][]byte{[]byte(`{"error": {"message": "top_p must be in (0, 1], got 2.0.", "type": "BadRequestError", "param": "top_p", "code": 400}}`)},
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "top_p must be in (0, 1], got 2.0.",
			wantType:  "BadRequestError",
			wantParam: "top_p",
		},
		{
			name: "flat shape normalized",
			chunks: [][]byte{[]byte(
				`{"object": "error", "message": "max_new_tokens must be at least 0, got -1.", "type": "BadRequestError", "param": null, "code": 400}`,
			)},
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "max_new_tokens must be at least 0, got -1.",
			wantType:  "BadRequestError",
			wantParam: sentinelNull,
		},
		{
			name: "score error passthrough",
			chunks: [][]byte{[]byte(
				`{"object": "error", "message": "label_token_ids must not be empty", "type": "BadRequestError", "param": null, "code": 400}`,
			)},
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "label_token_ids must not be empty",
			wantType:  "BadRequestError",
			wantParam: sentinelNull,
		},
		{
			// vLLM answers 501 when the model has no supported read strategy.
			name: "vllm decision API on a model without a read strategy",
			chunks: [][]byte{[]byte(
				`{"error": {"message": "model does not support structured decisions", "type": "NotImplementedError", "param": null, "code": 501}}`,
			)},
			wantCode:  envoyTypePb.StatusCode_NotImplemented,
			wantMsg:   "model does not support structured decisions",
			wantType:  "NotImplementedError",
			wantParam: sentinelNull,
		},
		{
			name:      "non-error JSON body falls back to string wrap",
			chunks:    [][]byte{[]byte(`{"foo": "bar"}`)},
			wantCode:  envoyTypePb.StatusCode_InternalServerError,
			wantMsg:   `{"foo": "bar"}`,
			wantType:  "api_error",
			wantParam: sentinelNull,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := "test-err-norm-" + tt.name + "-" + time.Now().Format("150405.000")

			var res *extProcPb.ProcessingResponse
			var complete bool
			for i, chunk := range tt.chunks {
				isLast := i == len(tt.chunks)-1
				req := &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        chunk,
						EndOfStream: isLast,
					},
				}
				res, complete, _, _, _ = processLanguageResponse(requestID, req)
				if !isLast {
					assert.False(t, complete, "should not be complete on partial chunk %d", i)
					assert.NotNil(t, res)
				}
			}

			assert.True(t, complete)
			assert.NotNil(t, res)
			immResp := res.GetImmediateResponse()
			assert.NotNil(t, immResp)
			assert.Equal(t, tt.wantCode, immResp.Status.Code)

			errObj := gjson.Parse(immResp.Body).Get("error")
			assert.True(t, errObj.IsObject(), "expected nested error object, got: %s", immResp.Body)
			assert.Equal(t, tt.wantMsg, errObj.Get("message").String())
			assert.Equal(t, tt.wantType, errObj.Get("type").String())

			if tt.wantParam == sentinelNull {
				assert.True(t, errObj.Get("param").Exists() && errObj.Get("param").Type == gjson.Null, "expected param to be null, got: %s", immResp.Body)
			} else if tt.wantParam != "" {
				assert.Equal(t, tt.wantParam, errObj.Get("param").String())
			}
		})
	}
}

func TestNormalizeUpstreamError(t *testing.T) {
	tests := []struct {
		name      string
		body      []byte
		wantOK    bool
		wantCode  envoyTypePb.StatusCode
		wantMsg   string
		wantType  string
		wantParam string
		wantCodeV string
	}{
		{
			name:      "nested shape with all fields",
			body:      []byte(`{"error": {"message": "bad request", "type": "BadRequestError", "param": "top_p", "code": 400}}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "bad request",
			wantType:  "BadRequestError",
			wantParam: "top_p",
			wantCodeV: "400",
		},
		{
			name:      "flat shape with null param",
			body:      []byte(`{"object": "error", "message": "max_new_tokens must be at least 0, got -1.", "type": "BadRequestError", "param": null, "code": 400}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "max_new_tokens must be at least 0, got -1.",
			wantType:  "BadRequestError",
			wantParam: sentinelNull,
			wantCodeV: "400",
		},
		{
			name:     "nested error missing message falls back to generic",
			body:     []byte(`{"error": {"type": "BadRequestError", "code": 400}}`),
			wantOK:   true,
			wantCode: envoyTypePb.StatusCode_BadRequest,
			wantMsg:  "<fallback>",
		},
		{
			name:   "non-error JSON is not classified as error",
			body:   []byte(`{"model": "test-model", "choices": []}`),
			wantOK: false,
		},
		{
			name:   "invalid JSON",
			body:   []byte(`{invalid json}`),
			wantOK: false,
		},
		{
			name:      "string semantic code falls back to 500 but preserves code in body",
			body:      []byte(`{"error": {"message": "invalid api key", "type": "authentication_error", "code": "invalid_api_key"}}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_InternalServerError,
			wantMsg:   "invalid api key",
			wantType:  "authentication_error",
			wantCodeV: "invalid_api_key",
		},
		{
			name:      "flat shape with only message, others null",
			body:      []byte(`{"message": "something went wrong"}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_InternalServerError,
			wantMsg:   "something went wrong",
			wantType:  sentinelNull,
			wantParam: sentinelNull,
			wantCodeV: sentinelNull,
		},
		{
			name:      "missing code emits null in body and falls back to 500",
			body:      []byte(`{"error": {"message": "bad request", "type": "BadRequestError"}}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_InternalServerError,
			wantMsg:   "bad request",
			wantType:  "BadRequestError",
			wantCodeV: sentinelNull,
		},
		{
			name:      "stringified integer code is parsed for HTTP status",
			body:      []byte(`{"error": {"message": "bad request", "type": "BadRequestError", "code": "400"}}`),
			wantOK:    true,
			wantCode:  envoyTypePb.StatusCode_BadRequest,
			wantMsg:   "bad request",
			wantType:  "BadRequestError",
			wantCodeV: "400",
		},
		{
			name:   "top-level JSON array is not classified as error",
			body:   []byte(`[{"message": "not an error object"}]`),
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rendered, code, ok := normalizeUpstreamErrorBody(tt.body, 0)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, tt.wantCode, code)
			errObj := gjson.Parse(rendered).Get("error")
			assert.True(t, errObj.IsObject(), "rendered: %s", rendered)
			if tt.wantMsg == "<fallback>" {
				assert.Equal(t, ErrorUnknownResponse.Error(), errObj.Get("message").String())
			} else if tt.wantMsg != "" {
				assert.Equal(t, tt.wantMsg, errObj.Get("message").String())
			}
			if tt.wantType == sentinelNull {
				assert.True(t, errObj.Get("type").Type == gjson.Null, "type should be null")
			} else if tt.wantType != "" {
				assert.Equal(t, tt.wantType, errObj.Get("type").String())
			}
			if tt.wantParam == sentinelNull {
				assert.True(t, errObj.Get("param").Type == gjson.Null, "param should be null")
			} else if tt.wantParam != "" {
				assert.Equal(t, tt.wantParam, errObj.Get("param").String())
			}
			if tt.wantCodeV == sentinelNull {
				assert.True(t, errObj.Get("code").Type == gjson.Null, "code should be null")
			} else if tt.wantCodeV != "" {
				assert.Equal(t, tt.wantCodeV, errObj.Get("code").String())
			}
		})
	}
}

func TestBuildErrorResponseWithBody(t *testing.T) {
	resp := util.BuildErrorResponseWithBody(
		envoyTypePb.StatusCode_BadRequest,
		`{"error":{"message":"bad","type":"BadRequestError"}}`,
		util.BuildEnvoyProxyHeaders(nil, "x-upstream-error", "true"),
	)
	immResp := resp.GetImmediateResponse()
	assert.NotNil(t, immResp)
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, immResp.Status.Code)
	assert.Equal(t, `{"error":{"message":"bad","type":"BadRequestError"}}`, immResp.Body)

	headers := immResp.GetHeaders().GetSetHeaders()
	hasJSON, hasHeader := false, false
	for _, h := range headers {
		if h.Header.Key == "Content-Type" && string(h.Header.RawValue) == "application/json" {
			hasJSON = true
		}
		if h.Header.Key == "x-upstream-error" {
			hasHeader = true
		}
	}
	assert.True(t, hasJSON, "expected Content-Type: application/json header")
	assert.True(t, hasHeader, "expected x-upstream-error header")
}

func TestHandleResponseBody_NonStreamWithUsage(t *testing.T) {
	server := &Server{}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", "test-req-id", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.GetResponseBody())
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)
}

func TestHandleResponseBody_NilRoutingContext(t *testing.T) {
	server := &Server{}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{EndOfStream: true},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), nil, "test-req-id", req, utils.User{}, 0, "test-model", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{}, usage)
}

func TestHandleResponseBody_PDPrefillTimingMetricsRequirePrefillEndTime(t *testing.T) {
	tests := []struct {
		name             string
		algorithm        types.RoutingAlgorithm
		prefillEndOffset time.Duration
		wantBucket       string
		wantCount        float64
	}{
		{
			name:       "skips prefill timing metric when prefill end is unset",
			algorithm:  "pd",
			wantBucket: "0-1ms",
			wantCount:  0.0,
		},
		{
			name:             "emits prefill timing metric when prefill end is set",
			algorithm:        "pd",
			prefillEndOffset: 50 * time.Millisecond,
			wantBucket:       "50-100ms",
			wantCount:        1.0,
		},
		{
			name:             "emits prefill timing metric for a weighted pd strategy",
			algorithm:        "pd:1,least-request:1",
			prefillEndOffset: 50 * time.Millisecond,
			wantBucket:       "50-100ms",
			wantCount:        1.0,
		},
		{
			name:             "skips prefill timing metric for a non-pd strategy",
			algorithm:        "least-request",
			prefillEndOffset: 50 * time.Millisecond,
			wantBucket:       "50-100ms",
			wantCount:        0.0,
		},
		{
			name:             "skips prefill timing metric for an slo strategy",
			algorithm:        "slo-least-load",
			prefillEndOffset: 50 * time.Millisecond,
			wantBucket:       "50-100ms",
			wantCount:        0.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefillCounter, cleanup := metrics.SetupCounterMetricsForTest(
				metrics.GatewayPrefillTimeBucketTotal,
				[]string{"gateway_pod", "model", "bucket"},
			)
			defer cleanup()

			server := &Server{}
			requestTime := time.Now().Add(-200 * time.Millisecond)
			prefillStartTime := requestTime.Add(20 * time.Millisecond)
			routerCtx := types.NewRoutingContext(context.Background(), tt.algorithm, "test-model", "", "test-req-id", "")
			routerCtx.ReqPath = PathChatCompletions
			routerCtx.RequestTime = requestTime
			routerCtx.PrefillStartTime = prefillStartTime
			if tt.prefillEndOffset > 0 {
				routerCtx.PrefillEndTime = prefillStartTime.Add(tt.prefillEndOffset)
			}

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`),
						EndOfStream: true,
					},
				},
			}

			resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", false, false)

			assert.True(t, complete)
			assert.NotNil(t, resp)
			assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)
			assert.Equal(t, tt.wantCount, testutil.ToFloat64(prefillCounter.WithLabelValues("", "test-model", tt.wantBucket)))
		})
	}
}

// TestHandleResponseBody_PDStreamingDecodeTimeAndTPOT guards against a regression where
// decode_time (and therefore TPOT) collapsed to ~0 for streaming PD requests because the
// caller passed FirstTokenTime itself as the "arrival" used for the FirstTokenTime-to-end
// decode window, instead of the final chunk's real arrival time. It also verifies the PD
// branch emits gateway_tpot_bucket_total, which previously only the non-PD branch did.
func TestHandleResponseBody_PDStreamingDecodeTimeAndTPOT(t *testing.T) {
	decodeCounter, cleanupDecode := metrics.SetupCounterMetricsForTest(
		metrics.GatewayDecodeTimeBucketTotal,
		[]string{"gateway_pod", "model", "bucket"},
	)
	defer cleanupDecode()
	tpotCounter, cleanupTPOT := metrics.SetupCounterMetricsForTest(
		metrics.GatewayTPOTBucketTotal,
		[]string{"gateway_pod", "model", "bucket"},
	)
	defer cleanupTPOT()

	server := &Server{}
	requestTime := time.Now().Add(-250 * time.Millisecond)
	prefillStartTime := requestTime.Add(20 * time.Millisecond)
	prefillEndTime := prefillStartTime.Add(30 * time.Millisecond)
	// FirstTokenTime is set well before "now" to simulate it having been recorded on an
	// earlier SSE chunk, as it would be in real streaming traffic.
	firstTokenTime := prefillEndTime.Add(20 * time.Millisecond)

	routerCtx := types.NewRoutingContext(context.Background(), "pd", "test-model", "", "test-req-id", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.Stream = true
	routerCtx.RequestTime = requestTime
	routerCtx.PrefillStartTime = prefillStartTime
	routerCtx.PrefillEndTime = prefillEndTime
	routerCtx.FirstTokenTime = firstTokenTime

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 5, \"total_tokens\": 15}}\n\n"),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", true, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)

	// The final chunk arrives ~70ms after FirstTokenTime here, so decode_time must not
	// land in the near-zero "0-1ms" bucket.
	assert.Zero(t, testutil.ToFloat64(decodeCounter.WithLabelValues("", "test-model", "0-1ms")))
	assert.Equal(t, 1, testutil.CollectAndCount(decodeCounter), "expected exactly one decode_time bucket to be recorded")
	assert.Equal(t, 1, testutil.CollectAndCount(tpotCounter), "PD streaming path must emit gateway_tpot_bucket_total")
}

func TestHandleResponseBody_WithUserAndTPM(t *testing.T) {
	var failures float64
	originalFn := metrics.IncrementCounterMetricFnForTest
	defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		if name == metrics.GatewayTPMIncrementFailuresTotal {
			failures += value
		}
	}

	mockRL := &mockRateLimiter{}
	mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(15)).Return(int64(100), nil)

	server := &Server{
		ratelimiter: mockRL,
	}

	requestID := "test-req-tpm-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "test-user")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 42, "test-model", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)
	headers := resp.GetResponseBody().GetResponse().GetHeaderMutation().GetSetHeaders()
	foundTPM := false
	foundRPM := false
	foundReqID := false
	for _, h := range headers {
		switch h.Header.Key {
		case HeaderUpdateTPM:
			foundTPM = true
			assert.Equal(t, []byte("100"), h.Header.RawValue)
		case HeaderUpdateRPM:
			foundRPM = true
			assert.Equal(t, []byte("42"), h.Header.RawValue)
		case HeaderRequestID:
			foundReqID = true
			assert.Equal(t, []byte(requestID), h.Header.RawValue)
		}
	}
	assert.True(t, foundTPM, "expected HeaderUpdateTPM in response")
	assert.True(t, foundRPM, "expected HeaderUpdateRPM in response")
	assert.Zero(t, failures, "a successful increment must not count a failure")
	assert.True(t, foundReqID, "expected request-id in response")
	mockRL.AssertExpectations(t)
}

// TestHandleResponseBody_SystemOneIsMetered is the end-to-end half of the total_tokens
// derivation: without it a /v1/systemone response never reaches TPM accounting.
func TestHandleResponseBody_SystemOneIsMetered(t *testing.T) {
	mockRL := &mockRateLimiter{}
	mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(120)).Return(int64(500), nil)

	server := &Server{
		ratelimiter: mockRL,
	}

	requestID := "test-req-systemone-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "decider", "", requestID, "test-user")
	routerCtx.ReqPath = PathSystemOne
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(systemOneResponseBody),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 42, "decider", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Equal(t, TokenUsage{PromptTokens: 120, CompletionTokens: 0, TotalTokens: 120}, usage)
	foundTPM := false
	for _, h := range resp.GetResponseBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if h.Header.Key == HeaderUpdateTPM {
			foundTPM = true
			assert.Equal(t, []byte("500"), h.Header.RawValue)
		}
	}
	assert.True(t, foundTPM, "expected HeaderUpdateTPM in response")
	mockRL.AssertExpectations(t)
}

// TestHandleResponseBody_VLLMDecisionsAreMetered is the end-to-end half of
// TestProcessLanguageResponse_VLLMDecisionResponses: both vLLM bodies reach TPM accounting
// with the total the engine sent or, for /v1/systemone, the derived one.
func TestHandleResponseBody_VLLMDecisionsAreMetered(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		body    string
		usage   TokenUsage
		wantTPM int64
	}{
		{name: "decisions", path: PathDecisions, body: vllmDecisionsResponseBody, usage: TokenUsage{PromptTokens: 254, CompletionTokens: 2, TotalTokens: 256}, wantTPM: 256},
		{name: "systemone", path: PathSystemOne, body: vllmSystemOneResponseBody, usage: TokenUsage{PromptTokens: 142, CompletionTokens: 3, TotalTokens: 145}, wantTPM: 145},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRL := &mockRateLimiter{}
			mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", tt.wantTPM).Return(int64(500), nil)
			server := &Server{ratelimiter: mockRL}

			requestID := "test-req-vllm-" + tt.name + "-" + time.Now().Format("150405.000")
			routerCtx := types.NewRoutingContext(context.Background(), "random", "decider", "", requestID, "test-user")
			routerCtx.ReqPath = tt.path
			routerCtx.RequestTime = time.Now()

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(tt.body), EndOfStream: true},
				},
			}

			resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 42, "decider", false, false)

			assert.True(t, complete)
			assert.NotNil(t, resp)
			assert.Equal(t, tt.usage, usage)
			mockRL.AssertExpectations(t)
		})
	}
}

// Shaped like vLLM's /v1/messages stream, which sends no total_tokens.
func messagesStreamBody(finalUsage string) string {
	return "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":25,"output_tokens":0}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":` + finalUsage + `}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

func TestHandleResponseBody_MessagesStreamIsMetered(t *testing.T) {
	tests := []struct {
		name  string
		usage string
	}{
		{
			name:  "no total_tokens",
			usage: `{"input_tokens":25,"output_tokens":15}`,
		},
		{
			name:  "null total_tokens",
			usage: `{"input_tokens":25,"output_tokens":15,"total_tokens":null}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRL := &mockRateLimiter{}
			mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(40)).Return(int64(40), nil)

			server := &Server{
				ratelimiter: mockRL,
			}

			requestID := "test-req-messages-stream-" + tt.name + "-" + time.Now().Format("150405.000")
			routerCtx := types.NewRoutingContext(context.Background(), "random", "m", "", requestID, "test-user")
			routerCtx.ReqPath = PathMessages
			routerCtx.RequestTime = time.Now()

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        []byte(messagesStreamBody(tt.usage)),
						EndOfStream: true,
					},
				},
			}

			_, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user", Tpm: 1000}, 1, "m", true, false)

			assert.True(t, complete)
			assert.Equal(t, TokenUsage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}, usage)
			mockRL.AssertExpectations(t)
		})
	}
}

// SGLang sends input usage in message_start and only output usage in message_delta.
func TestHandleResponseBody_MessagesSplitUsageIsMetered(t *testing.T) {
	for _, name := range []string{"one_callback", "separate_callbacks", "cumulative_deltas", "byte_chunks"} {
		separateCallbacks := name != "one_callback"
		t.Run(name, func(t *testing.T) {
			requestID := "messages-split-usage-" + name
			limiter := &mockRateLimiter{}
			limiter.Test(t)
			limiter.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(40)).Return(int64(40), nil).Once()
			server := &Server{ratelimiter: limiter}
			routingCtx := types.NewRoutingContext(context.Background(), "random", "m", "", requestID, "test-user")
			routingCtx.ReqPath = PathMessages
			routingCtx.RequestTime = time.Now()
			body := messagesStreamBody(`{"output_tokens":15}`)
			if name == "cumulative_deltas" {
				// Duplicate running counts must replace each other, never add.
				running := `data: {"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":5}}` + "\n\n"
				body = strings.Replace(body, "event: message_delta\n", running+running+"event: message_delta\n", 1)
			}
			chunks := []string{body}
			if name == "byte_chunks" {
				chunks = strings.Split(body, "")
			} else if separateCallbacks {
				chunks = strings.SplitAfter(strings.TrimSuffix(body, "\n\n"), "\n\n")
			}
			var complete bool
			var finalUsage TokenUsage
			for i, chunk := range chunks {
				if chunk == "" {
					continue
				}
				req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(chunk), EndOfStream: i == len(chunks)-1},
				}}
				response, done, usage := server.HandleResponseBody(context.Background(), routingCtx, requestID, req,
					utils.User{Name: "test-user", Tpm: 1000}, 1, "m", true, complete)
				require.Nil(t, response.GetImmediateResponse())
				if i == 0 && separateCallbacks {
					assert.False(t, done, "message_start must not finalize token accounting")
					assert.Zero(t, usage)
				}
				complete = done
				if usage.TotalTokens != 0 {
					finalUsage = usage
				}
			}
			assert.True(t, complete)
			assert.Equal(t, TokenUsage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}, finalUsage)
			limiter.AssertExpectations(t)
		})
	}
}

func TestProcessStreamingResponse_MessagesUsageFields(t *testing.T) {
	tests := []struct {
		name  string
		delta string
		want  TokenUsage
	}{
		{"output_only", `{"output_tokens":15}`, TokenUsage{25, 15, 40}},
		{"full_snapshot", `{"input_tokens":7,"output_tokens":15}`, TokenUsage{7, 15, 22}},
		{"explicit_zero_input", `{"input_tokens":0,"output_tokens":15}`, TokenUsage{0, 15, 15}},
		{"explicit_zero_output", `{"output_tokens":0}`, TokenUsage{25, 0, 25}},
		{"null_total", `{"output_tokens":15,"total_tokens":null}`, TokenUsage{25, 15, 40}},
		{"explicit_total", `{"output_tokens":15,"total_tokens":100}`, TokenUsage{25, 15, 100}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := "messages-usage-fields-" + tt.name
			t.Cleanup(func() { streamUsage.Delete(requestID); streamBuffers.Delete(requestID) })
			body := messagesStreamBody(tt.delta)
			// Exercise every possible transport split, including inside usage keys.
			for split := 0; split <= len(body); split++ {
				firstUsage, firstFinal, response := processStreamingResponse(requestID, []byte(body[:split]), false)
				require.Nil(t, response)
				got, final, response := processStreamingResponse(requestID, []byte(body[split:]), true)
				require.Nil(t, response)
				require.True(t, final)
				if firstFinal {
					require.Equal(t, tt.want, firstUsage, "final usage before split at byte %d", split)
					require.Zero(t, got, "terminal usage must not be charged again at byte %d", split)
				} else {
					require.Equal(t, tt.want, got, "split at byte %d", split)
				}
			}
		})
	}
}

func TestProcessStreamingResponse_OpenAIUsageStillReplaces(t *testing.T) {
	requestID := "openai-usage-replaces"
	t.Cleanup(func() { streamUsage.Delete(requestID); streamBuffers.Delete(requestID) })
	running := `data: {"choices":[{"delta":{"content":"hi"}}],"usage":{"input_tokens":25,"output_tokens":5}}` + "\n\n"
	_, final, response := processStreamingResponse(requestID, []byte(running), false)
	require.Nil(t, response)
	require.False(t, final)
	terminal := `data: {"choices":[],"usage":{"output_tokens":15}}` + "\n\n"
	usage, final, response := processStreamingResponse(requestID, []byte(terminal), true)
	require.Nil(t, response)
	require.True(t, final)
	assert.Equal(t, TokenUsage{PromptTokens: 0, CompletionTokens: 15, TotalTokens: 15}, usage)
}

func TestHandleResponseBody_NonLanguageRequest(t *testing.T) {
	server := &Server{}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", "test-req-id", "")
	routerCtx.ReqPath = "/v1/images/generations"
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model": "test-model"}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", false, false)

	// Non-language request with EndOfStream sets complete=true
	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Equal(t, TokenUsage{}, usage)
}

func TestHandleResponseBody_MessagesCountTokensPassesThrough(t *testing.T) {
	server := &Server{}

	requestID := "test-req-count-tokens-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = "/v1/messages/count_tokens?beta=true"
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"input_tokens": 12}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{}, 0, "test-model", false, false)

	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.NotNil(t, resp.GetResponseBody())
	assert.Equal(t, TokenUsage{}, usage)
}

// TestHandleResponseBody_AudioSpeechPassesThrough: /v1/audio/speech returns binary audio, often
// in several chunks, so the gateway must forward every chunk byte for byte, parse no tokens from
// it and meter no usage, while still completing on the last chunk.
func TestHandleResponseBody_AudioSpeechPassesThrough(t *testing.T) {
	server := &Server{}

	requestID := "test-req-speech-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "tts-model", "", requestID, "test-user")
	routerCtx.ReqPath = PathAudioSpeech
	routerCtx.RequestTime = time.Now()

	chunks := [][]byte{
		{0xff, 0xf3, 0x60, 0xc4, 0x00, 0x10}, // raw MP3 bytes, not text
		{0x30, 0x31, 0x32, 0x33},             // a second audio chunk
	}

	for i, chunk := range chunks {
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        chunk,
					EndOfStream: i == len(chunks)-1,
				},
			},
		}

		resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 0, "tts-model", false, false)

		assert.Equal(t, i == len(chunks)-1, complete)
		assert.NotNil(t, resp)
		assert.Equal(t, TokenUsage{}, usage, "binary audio carries no token usage")
		assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation(), "audio chunks must pass through unchanged")
	}
}

// TestHandleResponseBody_AudioGeneratePassesThrough: /v1/audio/generate returns binary audio,
// often in several chunks, so the gateway must forward every chunk byte for byte, parse no tokens
// from it and meter no usage, while still completing on the last chunk.
func TestHandleResponseBody_AudioGeneratePassesThrough(t *testing.T) {
	server := &Server{}

	requestID := "test-req-generate-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "stable-audio", "", requestID, "test-user")
	routerCtx.ReqPath = PathAudioGenerate
	routerCtx.RequestTime = time.Now()

	chunks := [][]byte{
		{0x52, 0x49, 0x46, 0x46, 0x24, 0x08}, // the start of a WAV file, not text
		{0x00, 0x01, 0xfe, 0xff},             // a second audio chunk
	}

	for i, chunk := range chunks {
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        chunk,
					EndOfStream: i == len(chunks)-1,
				},
			},
		}

		resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 0, "stable-audio", false, false)

		assert.Equal(t, i == len(chunks)-1, complete)
		assert.NotNil(t, resp)
		assert.Equal(t, TokenUsage{}, usage, "binary audio carries no token usage")
		assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation(), "audio chunks must pass through unchanged")
	}
}

// TestHandleResponseBody_AudioSpeechBatchPassesThrough: /v1/audio/speech/batch returns one JSON
// document that inlines every item's base64 audio, possibly across several chunks. It looks like
// a language response (JSON with an id and a usage-free body), so the gateway must still forward
// every chunk untouched, buffer nothing, meter no usage, and leave a batch whose items all failed
// as the HTTP 200 the engine sent rather than turning it into an error.
func TestHandleResponseBody_AudioSpeechBatchPassesThrough(t *testing.T) {
	server := &Server{}

	requestID := "test-req-speech-batch-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "tts-model", "", requestID, "test-user")
	routerCtx.ReqPath = PathAudioSpeechBatch
	routerCtx.RequestTime = time.Now()

	chunks := [][]byte{
		[]byte(`{"id":"speech-batch-1","results":[{"index":0,"status":"success","audio_data":"UklGR`),
		[]byte(`iQ=","format":"wav"},{"index":1,"status":"error","error":{"message":"bad","param":"items.1.input"}}],`),
		[]byte(`"total":2,"succeeded":1,"failed":1}`),
	}

	for i, chunk := range chunks {
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        chunk,
					EndOfStream: i == len(chunks)-1,
				},
			},
		}

		resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 0, "tts-model", false, false)

		assert.Equal(t, i == len(chunks)-1, complete)
		if assert.NotNil(t, resp) {
			assert.Nil(t, resp.GetImmediateResponse(), "a partially failed batch must not become an error response")
			assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation(), "batch chunks must pass through unchanged")
		}
		assert.Equal(t, TokenUsage{}, usage, "a speech batch carries no token usage")
	}

	assert.False(t, hasBufferFor(&requestBuffers, requestID), "the response must not be held in the language-response buffer")
}

// TestHandleResponseBody_ChatCompletionsBatchIsMetered: the engine answers a batch with one
// chat completion holding a choice per conversation and the usage summed over all of them, so a
// TPM-limited user is charged for the whole batch from that one document.
func TestHandleResponseBody_ChatCompletionsBatchIsMetered(t *testing.T) {
	mockRL := &mockRateLimiter{}
	mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(40)).Return(int64(500), nil)

	server := &Server{
		ratelimiter: mockRL,
	}

	requestID := "test-req-chat-batch-" + time.Now().Format("150405.000")
	routerCtx := types.NewRoutingContext(context.Background(), "random", "chat-model", "", requestID, "test-user")
	routerCtx.ReqPath = PathChatCompletionsBatch
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body: []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"chat-model","choices":[` +
					`{"index":0,"message":{"role":"assistant","content":"Paris."},"finish_reason":"stop"},` +
					`{"index":1,"message":{"role":"assistant","content":"Tokyo."},"finish_reason":"stop"}],` +
					`"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 42, "chat-model", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40}, usage)
	mockRL.AssertExpectations(t)
}

func TestHandleResponseBody_EndOfStreamNoTokens(t *testing.T) {
	server := &Server{}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", "test-req-id", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{}`),
				EndOfStream: true,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", false, false)

	assert.True(t, complete)
	assert.NotNil(t, resp)
	assert.Equal(t, TokenUsage{}, usage)
}

// The response is already generated and on its way to the client when TPM is
// counted, so a failed increment must be reported without replacing it: an
// ImmediateResponse at this point would reset a response that has been served.
func TestHandleResponseBody_TPMIncrError(t *testing.T) {
	nonStreamingBody := `{"model": "test-model", "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}`
	for _, tt := range []struct {
		name       string
		stream     bool
		cancelled  bool
		body       string
		wantReason string
	}{
		{
			name:       "non-streaming",
			body:       nonStreamingBody,
			wantReason: "error",
		},
		{
			name:   "streaming",
			stream: true,
			body: "data: {\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"model\":\"test-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
				"data: [DONE]\n\n",
			wantReason: "error",
		},
		{
			name:       "request cancelled",
			cancelled:  true,
			body:       nonStreamingBody,
			wantReason: "cancelled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requestsWithUsage, failures float64
			var failureReasons []string
			originalFn := metrics.IncrementCounterMetricFnForTest
			defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
			metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
				switch name {
				case metrics.GatewayRequestsWithUsageTotal:
					requestsWithUsage += value
				case metrics.GatewayTPMIncrementFailuresTotal:
					failures += value
					for i, l := range labelNames {
						if l == "reason" {
							failureReasons = append(failureReasons, labelValues[i])
						}
					}
				}
			}

			mockRL := &mockRateLimiter{}
			mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(15)).Return(int64(0), errors.New("mock error"))
			server := &Server{
				ratelimiter: mockRL,
			}

			requestID := "test-req-tpm-err-" + tt.name + "-" + time.Now().Format("150405.000")
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			routerCtx := types.NewRoutingContext(reqCtx, "random", "test-model", "", requestID, "test-user")
			routerCtx.ReqPath = PathChatCompletions
			routerCtx.RequestTime = time.Now()
			routerCtx.Stream = tt.stream

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        []byte(tt.body),
						EndOfStream: true,
					},
				},
			}

			resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{Name: "test-user"}, 0, "test-model", tt.stream, false)

			assert.True(t, complete)
			assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)
			require.NotNil(t, resp)
			assert.Nil(t, resp.GetImmediateResponse(), "the served response must not be replaced")
			headers := map[string]string{}
			for _, h := range resp.GetResponseBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
				headers[h.Header.Key] = string(h.Header.RawValue)
			}
			assert.Equal(t, "true", headers[HeaderErrorIncrTPM])
			assert.NotContains(t, headers, HeaderUpdateRPM)
			assert.NotContains(t, headers, HeaderUpdateTPM)
			assert.Equal(t, requestID, headers[HeaderRequestID])
			assert.Equal(t, 1.0, requestsWithUsage, "request_end must still run")
			assert.Equal(t, []string{tt.wantReason}, failureReasons, "the failed increment must be counted once, by reason")
			assert.Equal(t, 1.0, failures, "the failed increment must add exactly 1")
			mockRL.AssertExpectations(t)
		})
	}
}

func TestHandleResponseBody_LanguagePartialResponse(t *testing.T) {
	server := &Server{}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "m", "", "rid-partial", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model":"m","usage":{"prompt_tokens":1}}`),
				EndOfStream: false,
			},
		},
	}

	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "rid-partial", req, utils.User{}, 0, "m", false, false)
	assert.False(t, complete)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.GetResponseBody().GetResponse())
	assert.Equal(t, TokenUsage{}, usage)
}

func TestHandleResponseBody_DoesNotFinalizeTrace(t *testing.T) {
	mockCache := &MockCache{}
	server := &Server{cache: mockCache}

	routerCtx := types.NewRoutingContext(context.Background(), "random", "m", "", "rid", "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model":"m","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`),
				EndOfStream: true,
			},
		},
	}

	_, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "rid", req, utils.User{}, 0, "m", false, false)
	assert.True(t, complete)
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, usage)
	mockCache.AssertNotCalled(t, "DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestHandleResponseBody_DoesNotFinalizeOrReleaseRoutingContext(t *testing.T) {
	mockCache := &MockCache{}
	server := &Server{cache: mockCache}

	routerCtx := types.NewRoutingContext(
		context.Background(), "random", "m", "", "request-a", "",
	)
	routerCtx.ReqPath = PathChatCompletions

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body: []byte(
					`{"model":"m","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
				),
				EndOfStream: true,
			},
		},
	}

	_, complete, _ := server.HandleResponseBody(
		context.Background(), routerCtx, "request-a",
		req, utils.User{}, 0, "m", false, false,
	)

	assert.True(t, complete)
	assert.Equal(t, "request-a", routerCtx.RequestID)

	// Delete() changes an unrouted targetPod from nilPod to nil, preventing a
	// subsequent SetTargetPod call from succeeding. This assertion therefore
	// detects an early Delete deterministically, without relying on sync.Pool
	// returning the same pointer.
	pod := &v1.Pod{}
	routerCtx.SetTargetPod(pod)
	assert.True(t, routerCtx.HasRouted(),
		"HandleResponseBody must not release RoutingContext")

	mockCache.AssertNotCalled(t, "DoneRequestTrace",
		mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything)
	mockCache.AssertNotCalled(t, "DoneRequestCount",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestHandleResponseBody_SSEParsing(t *testing.T) {
	tests := []struct {
		name             string
		body             []byte
		promptTokens     int64
		completionTokens int64
		totalTokens      int64
		expectError      bool
	}{
		{
			name:             "Normal usage chunk with \\n",
			body:             []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30}}\n\n"),
			promptTokens:     10,
			completionTokens: 20,
			totalTokens:      30,
			expectError:      false,
		},
		{
			name:             "Normal usage chunk with \\r\\n",
			body:             []byte("data: {\"id\": \"2\", \"usage\": {\"prompt_tokens\": 5, \"completion_tokens\": 5, \"total_tokens\": 10}}\r\n\r\n"),
			promptTokens:     5,
			completionTokens: 5,
			totalTokens:      10,
			expectError:      false,
		},
		{
			name:             "DONE terminator",
			body:             []byte("data: [DONE]\n\n"),
			promptTokens:     0,
			completionTokens: 0,
			totalTokens:      0,
			expectError:      false,
		},
		{
			name:             "Malformed JSON payload is passed through transparently",
			body:             []byte("data: {\"id\": \"1\", \"usage\": { broken json \n\n"),
			promptTokens:     0,
			completionTokens: 0,
			totalTokens:      0,
			expectError:      true,
		},
		{
			name:             "False positive 'usage' text in response",
			body:             []byte("data: {\"id\": \"1\", \"choices\": [{\"delta\": {\"content\": \"Here is the usage example\"}}]}\n\n"),
			promptTokens:     0,
			completionTokens: 0,
			totalTokens:      0,
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := &Server{}

			routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", "test-req-id", "")
			routerCtx.ReqPath = PathChatCompletions
			routerCtx.RequestTime = time.Now()

			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        tt.body,
						EndOfStream: true, // assume this is last chunk
					},
				},
			}

			// stream=true
			resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, "test-req-id", req, utils.User{}, 0, "test-model", true, false)
			assert.Equal(t, TokenUsage{
				PromptTokens:     tt.promptTokens,
				CompletionTokens: tt.completionTokens,
				TotalTokens:      tt.totalTokens,
			}, usage)

			if tt.expectError {
				assert.True(t, complete)
				assert.NotNil(t, resp)

				immediateRes := resp.GetImmediateResponse()
				assert.NotNil(t, immediateRes, "Expected ImmediateResponse on error, but got nil. Response: %v", resp)

				hasErrorHeader := false
				if immediateRes.GetHeaders() != nil {
					for _, header := range immediateRes.GetHeaders().GetSetHeaders() {
						if header.Header.Key == HeaderErrorStreaming {
							hasErrorHeader = true
							break
						}
					}
				}
				assert.True(t, hasErrorHeader, "Expected HeaderErrorStreaming to be set on error")
			} else {
				assert.True(t, complete)
				assert.NotNil(t, resp)
				assert.NotNil(t, resp.GetResponseBody(), "Expected ResponseBody on success")
			}
		})
	}
}

// TestHandleResponseBody_SSEChunkSplitAcrossCallbacks reproduces
// https://github.com/vllm-project/aibrix/issues/2638: Envoy ext_proc delivers
// response body chunks as TCP data arrives, so a single SSE "data: {...}" line
// carrying the final usage payload can be split across two HandleResponseBody
// invocations, and the split can land anywhere in the line -- including before
// the "usage" key itself has arrived. The first (non-final) call must not treat
// its truncated tail as malformed JSON; the second call should complete the
// line and extract usage.
func TestHandleResponseBody_SSEChunkSplitAcrossCallbacks(t *testing.T) {
	full := []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30}}\n\n")

	tests := []struct {
		name    string
		splitAt int
	}{
		{name: "split after the usage key has appeared", splitAt: 40},
		{name: "split before the usage key appears", splitAt: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestID := "test-req-id-" + tt.name + "-" + time.Now().Format("150405.000000")

			server := &Server{}

			routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
			routerCtx.ReqPath = PathChatCompletions
			routerCtx.RequestTime = time.Now()

			firstHalf, secondHalf := full[:tt.splitAt], full[tt.splitAt:]

			firstReq := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        firstHalf,
						EndOfStream: false,
					},
				},
			}
			resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, firstReq, utils.User{}, 0, "test-model", true, false)
			assert.False(t, complete, "stream is not complete after the first partial chunk")
			assert.Equal(t, TokenUsage{}, usage)
			assert.Nil(t, resp.GetImmediateResponse(), "a mid-stream chunk boundary must not be reported as malformed JSON")

			secondReq := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{
						Body:        secondHalf,
						EndOfStream: true,
					},
				},
			}
			resp, complete, usage = server.HandleResponseBody(context.Background(), routerCtx, requestID, secondReq, utils.User{}, 0, "test-model", true, false)
			assert.True(t, complete)
			assert.Nil(t, resp.GetImmediateResponse())
			assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}, usage)
		})
	}
}

// TestHandleResponseBody_SSEEmptyEOSChunkAfterBufferedTail covers a standard Envoy
// ext_proc pattern that TestHandleResponseBody_SSEChunkSplitAcrossCallbacks does not: the
// final chunk carrying EndOfStream can itself have an empty body, with the actual last
// bytes of the line having arrived in the previous (non-final) chunk. The buffered tail
// must still be reassembled and scanned on EOS even though the EOS chunk contributes no
// new bytes.
func TestHandleResponseBody_SSEEmptyEOSChunkAfterBufferedTail(t *testing.T) {
	// No trailing "\n\n": the whole line arrives with no newline terminator at all, so it
	// is entirely carried over into streamBuffers rather than scanned on this call.
	noTerminator := []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30}}")

	requestID := "test-req-id-empty-eos-" + time.Now().Format("150405.000000")

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	firstReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        noTerminator,
				EndOfStream: false,
			},
		},
	}
	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, firstReq, utils.User{}, 0, "test-model", true, false)
	assert.False(t, complete)
	assert.Equal(t, TokenUsage{}, usage)
	assert.Nil(t, resp.GetImmediateResponse())

	eosReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte{},
				EndOfStream: true,
			},
		},
	}
	resp, complete, usage = server.HandleResponseBody(context.Background(), routerCtx, requestID, eosReq, utils.User{}, 0, "test-model", true, false)
	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}, usage)
}

// TestHandleResponseBody_SSEChunkSplitThreeWays covers a line split across three (not just
// two) consecutive HandleResponseBody calls, chaining the trailing-buffer carry-over twice.
func TestHandleResponseBody_SSEChunkSplitThreeWays(t *testing.T) {
	full := []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30}}\n\n")

	requestID := "test-req-id-three-way-" + time.Now().Format("150405.000000")

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	part1, part2, part3 := full[:10], full[10:40], full[40:]

	for i, part := range [][]byte{part1, part2} {
		req := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body:        part,
					EndOfStream: false,
				},
			},
		}
		resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, utils.User{}, 0, "test-model", true, false)
		assert.False(t, complete, "part %d should not complete the stream", i)
		assert.Equal(t, TokenUsage{}, usage)
		assert.Nil(t, resp.GetImmediateResponse(), "part %d must not be reported as malformed JSON", i)
	}

	finalReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        part3,
				EndOfStream: true,
			},
		},
	}
	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, finalReq, utils.User{}, 0, "test-model", true, false)
	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}, usage)
}

// TestHandleResponseBody_SSECarriageReturnSplitAcrossCallbacks covers the line terminator
// itself being split across callbacks: one chunk ends with '\r' and the next begins with
// '\n'. bytes.TrimSpace strips a trailing '\r' from the line content either way, but the
// buffering must not treat the dangling '\r' as part of an unterminated next line.
func TestHandleResponseBody_SSECarriageReturnSplitAcrossCallbacks(t *testing.T) {
	full := []byte("data: {\"id\": \"1\", \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 20, \"total_tokens\": 30}}\r\n\r\n")
	splitAt := bytes.IndexByte(full, '\r') + 1 // split right after the '\r', before the '\n'

	requestID := "test-req-id-crlf-split-" + time.Now().Format("150405.000000")

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	firstReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        full[:splitAt],
				EndOfStream: false,
			},
		},
	}
	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, firstReq, utils.User{}, 0, "test-model", true, false)
	assert.False(t, complete)
	assert.Equal(t, TokenUsage{}, usage)
	assert.Nil(t, resp.GetImmediateResponse())

	secondReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        full[splitAt:],
				EndOfStream: true,
			},
		},
	}
	resp, complete, usage = server.HandleResponseBody(context.Background(), routerCtx, requestID, secondReq, utils.User{}, 0, "test-model", true, false)
	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}, usage)
}

// TestHandleResponseBody_SSELineExceedsBufferLimit reproduces a single SSE event (e.g. a
// large tool-call/reasoning/multimodal delta) that exceeds maxStreamBufferSize before a
// newline arrives. Per https://github.com/vllm-project/aibrix/pull/2653#issuecomment
// feedback, this must not abort the client's stream with a 500 -- that reproduces the
// original bug (issue #2638) for a different reason. The gateway should drop the oversized
// line and let the stream continue; only usage extraction for that one line is lost.
func TestHandleResponseBody_SSELineExceedsBufferLimit(t *testing.T) {
	requestID := "test-req-id-oversized-line-" + time.Now().Format("150405.000000")

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), "random", "test-model", "", requestID, "")
	routerCtx.ReqPath = PathChatCompletions
	routerCtx.RequestTime = time.Now()

	// A single line, no newline yet, larger than maxStreamBufferSize.
	oversizedChunk := append([]byte("data: "), bytes.Repeat([]byte("a"), maxStreamBufferSize+1)...)

	firstReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        oversizedChunk,
				EndOfStream: false,
			},
		},
	}
	resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, firstReq, utils.User{}, 0, "test-model", true, false)
	assert.False(t, complete)
	assert.Equal(t, TokenUsage{}, usage)
	assert.Nil(t, resp.GetImmediateResponse(), "an oversized single-line SSE event must not abort the client stream with a 500")

	// The line finally terminates, along with a well-formed subsequent usage line. The
	// terminator here only closes out (and discards) the oversized line; usage extraction
	// for that dropped line is lost, but the stream must still complete cleanly.
	finalReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte("\n\ndata: {\"id\": \"2\", \"usage\": {\"prompt_tokens\": 1, \"completion_tokens\": 1, \"total_tokens\": 2}}\n\n"),
				EndOfStream: true,
			},
		},
	}
	resp, complete, usage = server.HandleResponseBody(context.Background(), routerCtx, requestID, finalReq, utils.User{}, 0, "test-model", true, false)
	assert.True(t, complete)
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, TokenUsage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}, usage)
}

func TestRequestEndHelper_EmitsTokenUsageMetrics(t *testing.T) {
	var counterCalls []struct {
		name  string
		value float64
		extra map[string]string
	}

	originalFn := metrics.IncrementCounterMetricFnForTest
	defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		extra := make(map[string]string, len(labelNames))
		for i, ln := range labelNames {
			extra[ln] = labelValues[i]
		}
		counterCalls = append(counterCalls, struct {
			name  string
			value float64
			extra map[string]string
		}{name: name, value: value, extra: extra})
	}

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(""), "test-model", "", "req-1", "")
	arrival := time.Now()

	server.requestEndHelper(routerCtx, arrival, 100, 50, 150)

	var inputTokens, outputTokens, requestsWithUsage float64
	for _, call := range counterCalls {
		switch call.name {
		case metrics.GatewayInputTokensTotal:
			inputTokens += call.value
		case metrics.GatewayOutputTokensTotal:
			outputTokens += call.value
		case metrics.GatewayRequestsWithUsageTotal:
			assert.Equal(t, "true", call.extra["has_usage"])
			requestsWithUsage += call.value
		}
	}

	assert.Equal(t, 100.0, inputTokens)
	assert.Equal(t, 50.0, outputTokens)
	assert.Equal(t, 1.0, requestsWithUsage)
}

func TestRequestEndHelper_EmitsTTFTForStreaming(t *testing.T) {
	var counterCalls []struct {
		name  string
		extra map[string]string
	}

	originalFn := metrics.IncrementCounterMetricFnForTest
	defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		extra := make(map[string]string, len(labelNames))
		for i, ln := range labelNames {
			extra[ln] = labelValues[i]
		}
		counterCalls = append(counterCalls, struct {
			name  string
			extra map[string]string
		}{name: name, extra: extra})
	}

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(""), "test-model", "", "req-1", "")
	routerCtx.Stream = true
	routerCtx.RequestTime = time.Now().Add(-500 * time.Millisecond)
	routerCtx.FirstTokenTime = time.Now().Add(-200 * time.Millisecond)
	arrival := time.Now()

	server.requestEndHelper(routerCtx, arrival, 100, 50, 150)

	var ttftCalls int
	for _, call := range counterCalls {
		if call.name == metrics.GatewayTTFTBucketTotal {
			ttftCalls++
			assert.Equal(t, "200-500ms", call.extra["bucket"])
		}
	}
	assert.Equal(t, 1, ttftCalls)
}

func TestRequestEndHelper_SkipsTTFTForNonStreaming(t *testing.T) {
	var counterCalls []string

	originalFn := metrics.IncrementCounterMetricFnForTest
	defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		counterCalls = append(counterCalls, name)
	}

	server := &Server{}
	routerCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(""), "test-model", "", "req-1", "")
	arrival := time.Now()

	server.requestEndHelper(routerCtx, arrival, 100, 50, 150)

	for _, name := range counterCalls {
		assert.NotEqual(t, metrics.GatewayTTFTBucketTotal, name)
	}
}

func TestRequestEndHelper_PDRoutingTime(t *testing.T) {
	for _, tc := range []struct {
		name          string
		algorithm     types.RoutingAlgorithm
		prefillOffset time.Duration
	}{
		{name: "combined", algorithm: routing.RouterPD},
		{name: "weighted_pd", algorithm: "pd:1,least-request:1", prefillOffset: 12 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counters := captureCounters(t)
			pod := readyPod("target", "ns", "10.0.0.1")
			store := &MockCache{}
			store.On("GetMetricValueByPod", pod.Name, pod.Namespace, metrics.RealtimeNumRequestsRunning).
				Return(&metrics.SimpleMetricValue{}, nil)
			server := &Server{cache: store}
			rc := types.NewRoutingContext(context.Background(), tc.algorithm, "test-model", "", t.Name(), "")
			t.Cleanup(rc.Delete)
			rc.RequestTime = time.Now().Add(-35 * time.Millisecond)
			if tc.prefillOffset > 0 {
				rc.PrefillStartTime = rc.RequestTime.Add(tc.prefillOffset)
			}
			rc.SetTargetPod(pod)

			// SetTargetPod records the actual selection time, which can vary with scheduling.
			wantTime := rc.GetRoutingDelay()
			require.GreaterOrEqual(t, wantTime, 35*time.Millisecond)
			if tc.prefillOffset > 0 {
				wantTime = tc.prefillOffset
			}

			fields := server.requestEndHelper(rc, time.Now(), 100, 50, 150)
			assert.Contains(t, util.FieldsToAttributes(fields), attribute.String("routing_time_taken", wantTime.String()))
			counter, ok := findCounter(counters(), metrics.GatewayRoutingTimeBucketTotal)
			require.True(t, ok)
			assert.Equal(t, durationBucketLabel(wantTime), counter.labels["bucket"])
		})
	}
}

func TestRequestEndHelper_LogsRoutingAndResolvedStrategy(t *testing.T) {
	fieldValue := func(fields []interface{}, key string) (interface{}, bool) {
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i] == key {
				return fields[i+1], true
			}
		}
		return nil, false
	}

	t.Run("blended", func(t *testing.T) {
		routerCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("least-kv-cache"), "test-model", "", "req-1", "")
		routerCtx.ResolvedStrategy = "least-kv-cache,load-balance:1,least-request-top-k:1"

		fields := (&Server{}).requestEndHelper(routerCtx, time.Now(), 100, 50, 150)

		got, ok := fieldValue(fields, "routing_strategy")
		assert.True(t, ok)
		assert.Equal(t, types.RoutingAlgorithm("least-kv-cache"), got, "routing_strategy stays what the caller asked for")
		got, ok = fieldValue(fields, "resolved_strategy")
		assert.True(t, ok)
		assert.Equal(t, "least-kv-cache,load-balance:1,least-request-top-k:1", got)
	})

	t.Run("omitted when the request was never routed", func(t *testing.T) {
		routerCtx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm(""), "test-model", "", "req-3", "")

		fields := (&Server{}).requestEndHelper(routerCtx, time.Now(), 100, 50, 150)

		_, ok := fieldValue(fields, "routing_strategy")
		assert.False(t, ok)
		_, ok = fieldValue(fields, "resolved_strategy")
		assert.False(t, ok)
	})
}

// TestHandleResponseBody_VideoCreateRegistersAndRewritesID drives the create
// path through the real entry point, since only HandleResponseBody decides
// whether a response body is a video job response at all.
func TestHandleResponseBody_VideoCreateRegistersAndRewritesID(t *testing.T) {
	s, mockCache, registry := newTestVideoJobServer(t)
	pod := readyPod("pod-a", "ns-a", "10.0.0.5")

	routerCtx := types.NewRoutingContext(context.Background(), "random", "wan2.1-vace-1.3b", "", "req-create", "")
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodPost}
	routerCtx.ReqPath = PathVideos
	routerCtx.SetTargetPod(pod)

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"id":"video_gen_abc","status":"queued"}`),
				EndOfStream: true,
			},
		},
	}

	resp, _, _ := s.HandleResponseBody(context.Background(), routerCtx, "req-create", req, utils.User{}, 0, "wan2.1-vace-1.3b", false, false)

	body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
	publicJobID := gjson.GetBytes(body, "id").String()
	assert.True(t, strings.HasPrefix(publicJobID, "aibrixjob-"), "client must never see the backend id: %s", publicJobID)
	assert.Equal(t, "queued", gjson.GetBytes(body, "status").String())

	record, err := listTestAsyncJobs(context.Background(), registry, asyncjob.AsyncJobOwnerShared, asyncjob.AsyncJobTypeVideo)
	require.NoError(t, err)
	require.Len(t, record, 1)
	assert.Equal(t, publicJobID, record[0].PublicJobID)
	assert.Equal(t, "video_gen_abc", record[0].BackendJobID)
	mockCache.AssertExpectations(t)
}

// TestHandleResponseBody_VideoStatusRewritesIDBackToPublic: the backend answers
// a status poll with its own id, which the client has never seen and cannot use.
func TestHandleResponseBody_VideoStatusRewritesIDBackToPublic(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc",
		readyPod("pod-a", "ns-a", "10.0.0.5"))

	routerCtx := types.NewRoutingContext(context.Background(), "random", "wan2.1-vace-1.3b", "", "req-status", "")
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"id":"video_gen_abc","status":"completed"}`),
				EndOfStream: true,
			},
		},
	}

	resp, _, _ := s.HandleResponseBody(context.Background(), routerCtx, "req-status", req, utils.User{}, 0, "wan2.1-vace-1.3b", false, false)

	body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
	assert.Equal(t, record.PublicJobID, gjson.GetBytes(body, "id").String())
	assert.Equal(t, "completed", gjson.GetBytes(body, "status").String())
}

// TestHandleResponseBody_VideoContentStaysStreaming guards the one video
// response that must never be buffered: the video file itself.
func TestHandleResponseBody_VideoContentStaysStreaming(t *testing.T) {
	s, _, registry := newTestVideoJobServer(t)
	record := registerTestVideoJob(t, registry, asyncjob.AsyncJobOwnerShared, "wan2.1-vace-1.3b", "video_gen_abc",
		readyPod("pod-a", "ns-a", "10.0.0.5"))

	routerCtx := types.NewRoutingContext(context.Background(), "random", "wan2.1-vace-1.3b", "", "req-content", "")
	routerCtx.ReqHeaders = map[string]string{methodKey: http.MethodGet}
	routerCtx.ReqPath = PathVideos + "/" + record.PublicJobID + "/content"

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte{0x00, 0x00, 0x00, 0x18},
				EndOfStream: false,
			},
		},
	}

	resp, _, _ := s.HandleResponseBody(context.Background(), routerCtx, "req-content", req, utils.User{}, 0, "wan2.1-vace-1.3b", false, false)

	assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation())
	assert.False(t, HasRequestBuffers("req-content"))
}

func TestEffectiveTTFTThreshold(t *testing.T) {
	if got := effectiveTTFTThreshold(nil); got != ttftThreshold {
		t.Errorf("effectiveTTFTThreshold(nil) = %v, want env default %v", got, ttftThreshold)
	}
	rc := &types.RoutingContext{}
	if got := effectiveTTFTThreshold(rc); got != ttftThreshold {
		t.Errorf("effectiveTTFTThreshold(no profile) = %v, want env default %v", got, ttftThreshold)
	}
	rc.ConfigProfile = &types.ResolvedConfigProfile{TTFTThresholdS: 2}
	if got := effectiveTTFTThreshold(rc); got != 2*time.Second {
		t.Errorf("effectiveTTFTThreshold(profile=2s) = %v, want 2s", got)
	}
	rc.ConfigProfile.TTFTThresholdS = 0
	if got := effectiveTTFTThreshold(rc); got != ttftThreshold {
		t.Errorf("effectiveTTFTThreshold(profile=0) = %v, want env default %v", got, ttftThreshold)
	}
}

// TestHandleResponseBody_ContinuousUsageStatsFinalizesAtStreamEnd covers
// stream_options.continuous_usage_stats (vLLM, SGLang), where every chunk carries the
// running usage. The request must not be finalized or metered on the first such chunk,
// only once the stream reports its final usage, and then with the final counts.
func TestHandleResponseBody_ContinuousUsageStatsFinalizesAtStreamEnd(t *testing.T) {
	chunk := func(choices string, prompt, completion int) string {
		return fmt.Sprintf(`data: {"id":"c","object":"chat.completion.chunk","choices":%s,"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`+"\n\n",
			choices, prompt, completion, prompt+completion)
	}
	role := chunk(`[{"index":0,"delta":{"role":"assistant"}}]`, 20, 0)
	content := chunk(`[{"index":0,"delta":{"content":"Hi"}}]`, 20, 5)
	finish := chunk(`[{"index":0,"delta":{},"finish_reason":"stop"}]`, 20, 7)
	usageOnly := chunk(`[]`, 20, 7)
	done := "data: [DONE]\n\n"
	final := TokenUsage{PromptTokens: 20, CompletionTokens: 7, TotalTokens: 27}

	tests := []struct {
		name string
		// The body of each callback; the last one carries EndOfStream.
		bodies []string
		// Index of the callback that should finalize the request.
		finalAt int
	}{
		{
			name:    "usage-only chunk ends the stream",
			bodies:  []string{role, content, finish, usageOnly + done, ""},
			finalAt: 3,
		},
		{
			name:    "usage on the finish chunk, then [DONE]",
			bodies:  []string{role, content, finish, done, ""},
			finalAt: 3,
		},
		{
			name:    "no [DONE] before end of stream",
			bodies:  []string{role, content, finish, ""},
			finalAt: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRL := &mockRateLimiter{}
			mockRL.On("Incr", mock.Anything, "test-user_TPM_CURRENT", int64(27)).Return(int64(27), nil).Once()
			server := &Server{ratelimiter: mockRL}

			requestID := "test-req-continuous-usage-" + tt.name + "-" + time.Now().Format("150405.000000")
			routerCtx := types.NewRoutingContext(context.Background(), "random", "m", "", requestID, "test-user")
			routerCtx.ReqPath = PathChatCompletions
			routerCtx.RequestTime = time.Now()
			user := utils.User{Name: "test-user", Tpm: 1000}

			for i, body := range tt.bodies[:tt.finalAt+1] {
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_ResponseBody{
						ResponseBody: &extProcPb.HttpBody{
							Body:        []byte(body),
							EndOfStream: i == len(tt.bodies)-1,
						},
					},
				}
				resp, complete, usage := server.HandleResponseBody(context.Background(), routerCtx, requestID, req, user, 1, "m", true, false)
				assert.Nil(t, resp.GetImmediateResponse())
				if i < tt.finalAt {
					assert.False(t, complete, "callback %d carries a running count, not the final usage", i)
					assert.Equal(t, TokenUsage{}, usage, "callback %d", i)
					continue
				}
				assert.True(t, complete)
				assert.Equal(t, final, usage)
			}
			mockRL.AssertExpectations(t)
			assert.False(t, hasBufferFor(&streamUsage, requestID), "the running usage is dropped once the request is finalized")
		})
	}
}

// TestProcessLanguageResponse_OversizeBodyCap covers the configurable cap on the per-request
// non-streamed response buffer (requestBuffers). Because the default router streams the body,
// an over-cap response cannot be failed once it is in flight: the gateway must stop buffering,
// forward the remaining chunks unchanged (CONTINUE, never an ImmediateResponse), skip usage, and
// leave no buffer behind -- while a body under the cap (and any body when the cap is disabled)
// is still buffered and metered as before.
func TestProcessLanguageResponse_OversizeBodyCap(t *testing.T) {
	t.Run("over-cap body is passed through, not failed, and leaves no buffer", func(t *testing.T) {
		orig := maxResponseBodySize
		maxResponseBodySize = 64
		defer func() { maxResponseBodySize = orig }()

		// Capture the overflow counter.
		var overflow float64
		originalFn := metrics.IncrementCounterMetricFnForTest
		defer func() { metrics.IncrementCounterMetricFnForTest = originalFn }()
		metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
			if name == metrics.GatewayResponseBufferOverflowTotal {
				overflow += value
			}
		}

		requestID := "test-oversize-" + time.Now().Format("150405.000")
		defer requestBuffers.Delete(requestID)

		// First chunk stays under the cap: a normal "wait for more" response, buffer retained.
		first := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: bytes.Repeat([]byte("a"), 32), EndOfStream: false},
		}
		res, complete, _, _, _ := processLanguageResponse(requestID, first)
		assert.False(t, complete)
		assert.Nil(t, res.GetImmediateResponse())
		assert.NotNil(t, res.GetResponseBody().GetResponse(), "an under-cap chunk continues")

		// Second chunk crosses the cap before end-of-stream. The body is already streaming, so it
		// must be forwarded (CONTINUE), not failed, and the buffer must be dropped (pass-through).
		second := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: bytes.Repeat([]byte("b"), 64), EndOfStream: false},
		}
		res, complete, _, _, _ = processLanguageResponse(requestID, second)
		assert.False(t, complete, "the stream is not done; keep forwarding")
		assert.Nil(t, res.GetImmediateResponse(), "an in-flight streamed response must not be failed")
		assert.NotNil(t, res.GetResponseBody().GetResponse(), "the over-cap chunk is forwarded (CONTINUE)")
		assert.Equal(t, float64(1), overflow, "the overflow counter is incremented once")
		if v, ok := requestBuffers.Load(requestID); assert.True(t, ok, "a pass-through marker is kept until end of stream") {
			assert.Same(t, requestBufferOverflow, v, "the real buffer is replaced by the overflow sentinel")
		}

		// A later chunk stays in pass-through: forwarded, still no re-buffering.
		third := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: bytes.Repeat([]byte("c"), 1024), EndOfStream: false},
		}
		res, complete, _, _, _ = processLanguageResponse(requestID, third)
		assert.False(t, complete)
		assert.Nil(t, res.GetImmediateResponse())
		assert.Equal(t, float64(1), overflow, "the counter is not incremented again for the same request")

		// Final chunk: finalize with zero usage and release the marker.
		final := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte("d"), EndOfStream: true},
		}
		res, complete, pt, ct, tt2 := processLanguageResponse(requestID, final)
		assert.True(t, complete)
		assert.Nil(t, res.GetImmediateResponse())
		assert.Nil(t, res, "the final pass-through chunk defers to the caller's end-of-stream handling")
		assert.Equal(t, int64(0), pt)
		assert.Equal(t, int64(0), ct)
		assert.Equal(t, int64(0), tt2)
		_, buffered := requestBuffers.Load(requestID)
		assert.False(t, buffered, "the pass-through marker must be released, not left behind")
	})

	t.Run("single over-cap final chunk is passed through and leaves no buffer", func(t *testing.T) {
		orig := maxResponseBodySize
		maxResponseBodySize = 64
		defer func() { maxResponseBodySize = orig }()

		requestID := "test-oversize-final-" + time.Now().Format("150405.000")
		defer requestBuffers.Delete(requestID)

		req := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: bytes.Repeat([]byte("x"), 128), EndOfStream: true},
		}
		res, complete, _, _, tt2 := processLanguageResponse(requestID, req)
		assert.True(t, complete)
		assert.Nil(t, res.GetImmediateResponse(), "an over-cap body is not failed")
		assert.Equal(t, int64(0), tt2, "an unbuffered over-cap body yields no usage")
		_, buffered := requestBuffers.Load(requestID)
		assert.False(t, buffered, "no buffer or marker is left behind")
	})

	t.Run("body under the cap is buffered and metered normally", func(t *testing.T) {
		orig := maxResponseBodySize
		maxResponseBodySize = 1024
		defer func() { maxResponseBodySize = orig }()

		requestID := "test-undersize-" + time.Now().Format("150405.000")
		defer requestBuffers.Delete(requestID)

		req := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"model":"m","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`),
				EndOfStream: true,
			},
		}
		// processLanguageResponse leaves finalization (complete) to HandleResponseBody, which
		// sets it from the usage; here we assert the body was accepted and metered.
		res, _, pt, ct, tt2 := processLanguageResponse(requestID, req)
		assert.Nil(t, res.GetImmediateResponse(), "a body under the cap is not rejected")
		assert.Equal(t, int64(10), pt)
		assert.Equal(t, int64(5), ct)
		assert.Equal(t, int64(15), tt2)
		_, buffered := requestBuffers.Load(requestID)
		assert.False(t, buffered, "the buffer is released after final processing")
	})

	t.Run("body exactly at the cap is buffered and metered, not passed through", func(t *testing.T) {
		// The cap is exclusive (len > cap), so a body whose size equals the cap is still buffered.
		// Guards the boundary: the `>`-to-`>=` mutant would pass this body through and lose usage.
		body := []byte(`{"model":"m","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
		orig := maxResponseBodySize
		maxResponseBodySize = len(body) // cap exactly equals the body size
		defer func() { maxResponseBodySize = orig }()

		requestID := "test-atcap-" + time.Now().Format("150405.000")
		defer requestBuffers.Delete(requestID)

		req := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: body, EndOfStream: true},
		}
		res, _, pt, ct, tt2 := processLanguageResponse(requestID, req)
		assert.Nil(t, res.GetImmediateResponse())
		// Non-zero usage proves the body was buffered and parsed, not passed through (which skips usage).
		assert.Equal(t, int64(1), pt)
		assert.Equal(t, int64(2), ct)
		assert.Equal(t, int64(3), tt2, "a body exactly at the cap must be metered, not passed through")
		_, buffered := requestBuffers.Load(requestID)
		assert.False(t, buffered, "the buffer is released after final processing")
	})

	t.Run("cap disabled buffers and meters a large body", func(t *testing.T) {
		orig := maxResponseBodySize
		maxResponseBodySize = 0 // disabled
		defer func() { maxResponseBodySize = orig }()

		requestID := "test-capdisabled-" + time.Now().Format("150405.000")
		defer requestBuffers.Delete(requestID)

		large := append([]byte(`{"model":"m","content":"`), bytes.Repeat([]byte("z"), 4096)...)
		large = append(large, []byte(`","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)...)
		req := &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: large, EndOfStream: true},
		}
		res, _, _, _, tt2 := processLanguageResponse(requestID, req)
		assert.Nil(t, res.GetImmediateResponse(), "with the cap disabled no overflow handling runs")
		assert.Equal(t, int64(3), tt2)
		_, buffered := requestBuffers.Load(requestID)
		assert.False(t, buffered)
	})
}

func TestHandleProcessingRequest_ResponseBody_ErrorRewritesPinnedVideoBackendID(t *testing.T) {
	s := &Server{} // explicit routing skips HTTPRoute validation in the error processor
	publicID := "aibrixjob-public"
	backendID := "video-abc"
	routerCtx := types.NewRoutingContext(context.Background(), routing.RouterRandom, "video-model", "", "rid-video-error", "")
	routerCtx.ReqPath = PathVideos + "/" + publicID
	routerCtx.AsyncJobBackendID = backendID

	st := &processState{
		ctx:           context.Background(),
		routerCtx:     routerCtx,
		requestID:     "rid-video-error",
		model:         "video-model",
		isRespError:   true,
		respErrorCode: http.StatusNotFound,
	}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"error":{"message":"Video video-abc not found","param":"video-abc","code":404}}`),
				EndOfStream: true,
			},
		},
	}

	resp, err := s.handleProcessingRequest(st, req)
	require.NoError(t, err)
	require.Nil(t, resp.GetImmediateResponse())
	body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
	assert.Equal(t, http.StatusNotFound, st.respErrorCode)
	assert.Contains(t, string(body), publicID)
	assert.NotContains(t, string(body), backendID)
}

func errorBodyChunk(body string, final bool) *extProcPb.ProcessingRequest {
	return &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: final},
		},
	}
}

func TestHandleResponseHeaders_ErrorBodyFraming(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusBadRequest, http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			server := &Server{}
			req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: ":status", RawValue: []byte(strconv.Itoa(code))},
					{Key: "content-length", RawValue: []byte("17")},
					{Key: "content-type", RawValue: []byte("text/plain")},
				}}},
			}}
			resp, isError, gotCode := server.HandleResponseHeaders(context.Background(), nil, "error-framing", "m", req)
			mutation := resp.GetResponseHeaders().GetResponse().GetHeaderMutation()
			require.NotNil(t, mutation)
			if code >= 400 {
				assert.True(t, isError)
				assert.Equal(t, code, gotCode)
				assert.Contains(t, mutation.GetRemoveHeaders(), "content-length")
				contentType := &configPb.HeaderValueOption{
					Header:       &configPb.HeaderValue{Key: "content-type", RawValue: []byte("application/json")},
					AppendAction: configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
				}
				assert.Contains(t, mutation.GetSetHeaders(), contentType)
			} else {
				assert.False(t, isError)
				assert.NotContains(t, mutation.GetRemoveHeaders(), "content-length")
				assert.NotContains(t, mutation.GetSetHeaders(), util.ContentTypeHeader())
			}
		})
	}
}

func TestHandleResponseBody_ReusesPassThroughPerStream(t *testing.T) {
	mockCache := &MockCache{}
	mockCache.On("DoneRequestTrace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	server := &Server{cache: mockCache}

	makeState := func(reqID string) *processState {
		rc := types.NewRoutingContext(context.Background(), "", "test-model", "", reqID, "")
		rc.ReqPath = PathChatCompletions
		rc.Stream = true
		return &processState{
			ctx:       context.Background(),
			requestID: reqID,
			model:     "test-model",
			routerCtx: rc,
			stream:    true,
		}
	}

	deltaReq := func(tok string) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{
					Body: []byte(`data: {"id":"cmpl-1","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"content":"` + tok + `"}}]}` + "\n\n"),
				},
			},
		}
	}

	finalReq := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`data: {"id":"cmpl-1","object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\ndata: [DONE]\n\n"),
				EndOfStream: true,
			},
		},
	}

	st1 := makeState("stream-reuse-1")
	defer func() {
		streamBuffers.Delete(st1.routerCtx.TrackerKey())
		streamUsage.Delete(st1.routerCtx.TrackerKey())
		st1.routerCtx.Delete()
	}()
	st2 := makeState("stream-reuse-2")
	defer func() {
		streamBuffers.Delete(st2.routerCtx.TrackerKey())
		streamUsage.Delete(st2.routerCtx.TrackerKey())
		st2.routerCtx.Delete()
	}()

	// Intermediate chunks on the same stream reuse the exact same pass-through response
	// with nil HeaderMutation and nil BodyMutation.
	resp1a, err := server.handleProcessingRequest(st1, deltaReq("a"))
	require.NoError(t, err)
	resp1b, err := server.handleProcessingRequest(st1, deltaReq("b"))
	require.NoError(t, err)
	assert.Same(t, resp1a, resp1b, "pass-through chunks on the same stream must reuse the same ProcessingResponse")
	assert.Nil(t, resp1a.GetResponseBody().GetResponse().GetHeaderMutation(), "empty pass-through response must omit HeaderMutation")
	assert.Nil(t, resp1a.GetResponseBody().GetResponse().GetBodyMutation(), "empty pass-through response must omit BodyMutation")

	// A separate stream gets its own isolated pass-through response.
	resp2a, err := server.handleProcessingRequest(st2, deltaReq("x"))
	require.NoError(t, err)
	assert.NotSame(t, resp1a, resp2a, "pass-through responses must be per-stream, never shared across streams")

	// The final chunk carrying usage emits headers in a fresh response without mutating st1's reusable response.
	resp1Final, err := server.handleProcessingRequest(st1, finalReq)
	require.NoError(t, err)
	assert.True(t, st1.completed)
	assert.NotSame(t, resp1a, resp1Final, "final chunk with headers must return a fresh ProcessingResponse")
	require.NotNil(t, resp1Final.GetResponseBody().GetResponse().GetHeaderMutation())
	assert.Nil(t, resp1a.GetResponseBody().GetResponse().GetHeaderMutation(), "reused pass-through response must remain untouched")

	// Direct callers of the exported HandleResponseBody get fresh empty responses with nil HeaderMutation.
	directCtx := types.NewRoutingContext(context.Background(), "", "test-model", "", "direct-call", "")
	defer func() {
		streamBuffers.Delete(directCtx.TrackerKey())
		streamUsage.Delete(directCtx.TrackerKey())
		directCtx.Delete()
	}()
	d1, _, _ := server.HandleResponseBody(context.Background(), directCtx, "direct-call", deltaReq("1"), utils.User{}, 0, "test-model", true, false)
	d2, _, _ := server.HandleResponseBody(context.Background(), directCtx, "direct-call", deltaReq("2"), utils.User{}, 0, "test-model", true, false)
	assert.NotSame(t, d1, d2, "direct HandleResponseBody callers must not share response pointers")
	assert.Nil(t, d1.GetResponseBody().GetResponse().GetHeaderMutation())

	// Non-streaming multi-chunk language responses and oversize pass-through also reuse the stream's pass-through response.
	nonStreamSt := makeState("non-stream-reuse")
	nonStreamSt.stream = false
	nonStreamSt.routerCtx.Stream = false
	defer func() {
		requestBuffers.Delete(nonStreamSt.routerCtx.TrackerKey())
		nonStreamSt.routerCtx.Delete()
	}()
	part1 := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"cmpl-2","model":"test-model",`)},
		},
	}
	part2 := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte(`"choices":[]}`), EndOfStream: false},
		},
	}
	nr1, err := server.handleProcessingRequest(nonStreamSt, part1)
	require.NoError(t, err)
	nr2, err := server.handleProcessingRequest(nonStreamSt, part2)
	require.NoError(t, err)
	assert.Same(t, nr1, nr2, "non-final language chunks on the same stream must reuse the stream pass-through response")

	// Oversize non-streaming pass-through chunks also reuse the stream's pass-through response.
	func() {
		origCap := maxResponseBodySize
		maxResponseBodySize = 16
		defer func() { maxResponseBodySize = origCap }()
		oversizeSt := makeState("oversize-reuse")
		oversizeSt.stream = false
		oversizeSt.routerCtx.Stream = false
		defer func() {
			requestBuffers.Delete(oversizeSt.routerCtx.TrackerKey())
			oversizeSt.routerCtx.Delete()
		}()
		bigChunk := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"id":"oversize-payload-exceeding-16-bytes"}`)},
			},
		}
		or1, err := server.handleProcessingRequest(oversizeSt, bigChunk)
		require.NoError(t, err)
		or2, err := server.handleProcessingRequest(oversizeSt, bigChunk)
		require.NoError(t, err)
		assert.Same(t, or1, or2, "oversize pass-through chunks on the same stream must reuse the stream pass-through response")
		assert.Nil(t, or1.GetResponseBody().GetResponse().GetHeaderMutation())

		bigFinalChunk := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`}`), EndOfStream: true},
			},
		}
		orFinal, err := server.handleProcessingRequest(oversizeSt, bigFinalChunk)
		require.NoError(t, err)
		assert.Same(t, or1, orFinal, "final oversize pass-through chunk must reuse the stream pass-through response")
		assert.True(t, oversizeSt.completed)
		assert.False(t, hasBufferFor(&requestBuffers, oversizeSt.requestID), "final oversize pass-through chunk must clean up requestBuffers")
	}()

	// Single-chunk non-streaming responses that emit usage headers must leave
	// emptyRespBodyResp nil (truly lazy, zero wasted allocation).
	singleSt := makeState("single-chunk-non-stream")
	singleSt.stream = false
	singleSt.routerCtx.Stream = false
	defer func() {
		requestBuffers.Delete(singleSt.routerCtx.TrackerKey())
		singleSt.routerCtx.Delete()
	}()
	singleChunk := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"id":"cmpl-3","model":"test-model","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`),
				EndOfStream: true,
			},
		},
	}
	singleResp, err := server.handleProcessingRequest(singleSt, singleChunk)
	require.NoError(t, err)
	assert.True(t, singleSt.completed)
	require.NotNil(t, singleResp.GetResponseBody().GetResponse().GetHeaderMutation())
	assert.Nil(t, singleSt.emptyRespBodyResp, "single-chunk response emitting headers must not allocate an unused pass-through response")

	// Multi-chunk non-language responses (e.g. /v1/audio/speech) also reuse the
	// stream's pass-through response across chunks.
	audioSt := makeState("audio-speech-reuse")
	audioSt.stream = false
	audioSt.routerCtx.Stream = false
	audioSt.routerCtx.ReqPath = PathAudioSpeech
	defer audioSt.routerCtx.Delete()
	audioChunk1 := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte{0x01, 0x02}},
		},
	}
	audioChunk2 := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte{0x03, 0x04}, EndOfStream: true},
		},
	}
	ar1, err := server.handleProcessingRequest(audioSt, audioChunk1)
	require.NoError(t, err)
	ar2, err := server.handleProcessingRequest(audioSt, audioChunk2)
	require.NoError(t, err)
	assert.Same(t, ar1, ar2, "non-language pass-through chunks on the same stream must reuse the stream pass-through response")
	assert.True(t, audioSt.completed)
}

func TestRoutingContext_RespError(t *testing.T) {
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

	t.Run("handleResponseBody marks RespError on non-stream error bodies and leaves intermediate 200 clean", func(t *testing.T) {
		s := &Server{}

		// Intermediate chunk must leave RespError false.
		midCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-mid", "")
		defer midCtx.Delete()
		midCtx.ReqPath = PathChatCompletions
		defer requestBuffers.Delete(midCtx.TrackerKey())
		var slot *extProcPb.ProcessingResponse
		midReq := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`{"model":"m1"`), EndOfStream: false},
			},
		}
		midResp, complete, _ := s.handleResponseBody(context.Background(), midCtx, "req-mid", midReq, utils.User{}, 0, "m1", false, false, &slot, nil)
		require.NotNil(t, midResp)
		require.Nil(t, midResp.GetImmediateResponse())
		require.False(t, complete)
		require.False(t, midCtx.RespError)

		// Unmarshal failure (500 ImmediateResponse) sets RespError=true.
		badJSONCtx := types.NewRoutingContext(context.Background(), "random", "m1", "", "req-badjson", "")
		defer badJSONCtx.Delete()
		badJSONCtx.ReqPath = PathChatCompletions
		badReq := &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_ResponseBody{
				ResponseBody: &extProcPb.HttpBody{Body: []byte(`not-json`), EndOfStream: true},
			},
		}
		badResp, complete, _ := s.handleResponseBody(context.Background(), badJSONCtx, "req-badjson", badReq, utils.User{}, 0, "m1", false, false, nil, nil)
		require.NotNil(t, badResp.GetImmediateResponse())
		require.True(t, complete)
		require.True(t, badJSONCtx.RespError)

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
		fakeResp, complete, _ := s.handleResponseBody(context.Background(), fake200Ctx, "req-fake200", fakeReq, utils.User{}, 0, "m1", false, false, nil, nil)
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
		resp, complete, _ := s.handleResponseBody(context.Background(), rctx, "req-sse-err", errChunk, utils.User{}, 0, "m1", true, false, nil, nil)
		require.NotNil(t, resp.GetImmediateResponse())
		require.True(t, complete)
		require.True(t, rctx.RespError)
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

// TestResponseBuffers_SharedTraceparent covers concurrent requests of one trace, such as an
// agent's fan-out. Their request ID is the client's trace ID, so it is the same for both, and
// their interleaved response chunks must still be reassembled and metered separately.
func TestResponseBuffers_SharedTraceparent(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"

	openRequest := func(t *testing.T, s *Server, spanID string, stream bool) *processState {
		st := &processState{ctx: context.Background(), requestID: spanID, rootSpan: trace.SpanFromContext(context.Background())}
		_, err := s.handleProcessingRequest(st, &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
				{Key: ":path", RawValue: []byte(PathChatCompletions)},
				{Key: HeaderTraceParent, RawValue: []byte("00-" + traceID + "-" + spanID + "-01")},
			}}},
		}})
		require.NoError(t, err)
		require.Equal(t, traceID, st.requestID)
		t.Cleanup(st.routerCtx.Delete)
		st.model, st.stream = "m", stream
		st.routerCtx.Model, st.routerCtx.Stream = "m", stream
		return st
	}

	for _, tt := range []struct {
		name   string
		stream bool
		format string
	}{
		{"non-streaming", false, `{"model":"m","usage":{"prompt_tokens":%d,"completion_tokens":1}}`},
		{"streaming", true, `data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":1}}` + "\n\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mc := &MockCache{}
			s := &Server{cache: mc}
			first := openRequest(t, s, "00f067aa0ba902b7", tt.stream)
			second := openRequest(t, s, "00f067aa0ba902b8", tt.stream)
			mc.On("DoneRequestTrace", first.routerCtx, traceID, "m", int64(10), int64(1), mock.Anything).Return().Once()
			mc.On("DoneRequestTrace", second.routerCtx, traceID, "m", int64(500), int64(1), mock.Anything).Return().Once()

			firstBody, secondBody := fmt.Sprintf(tt.format, 10), fmt.Sprintf(tt.format, 500)
			const split = 25
			for _, step := range []struct {
				st   *processState
				body string
				end  bool
			}{
				{first, firstBody[:split], false},
				{second, secondBody[:split], false},
				{first, firstBody[split:], true},
				{second, secondBody[split:], true},
			} {
				resp, err := s.handleProcessingRequest(step.st, &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(step.body), EndOfStream: step.end},
				}})
				require.NoError(t, err)
				assert.Nil(t, resp.GetImmediateResponse(), "a healthy response must not become a gateway error")
				assert.Equal(t, step.end, step.st.completed)
			}
			mc.AssertExpectations(t)
			assert.False(t, HasRequestBuffers(traceID))
		})
	}
}

func TestHandleResponseBody_CustomPathForwardedUnparsed(t *testing.T) {
	t.Run("chunked pass-through", func(t *testing.T) {
		server := &Server{}
		routingCtx := types.NewRoutingContext(context.Background(), "", headerModelName, "", "req-custom", "")
		t.Cleanup(routingCtx.Delete)
		routingCtx.ReqPath = "/score"
		routingCtx.PassThrough = true

		for _, chunk := range []struct {
			body string
			last bool
		}{{"0.93, ", false}, {"0.12", true}} {
			resp, complete, usage := server.HandleResponseBody(context.Background(), routingCtx, "req-custom", &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(chunk.body), EndOfStream: chunk.last},
				},
			}, utils.User{}, 0, headerModelName, false, false)
			assert.Nil(t, resp.GetImmediateResponse())
			assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation())
			assert.Equal(t, chunk.last, complete)
			assert.Zero(t, usage)
		}
	})

	for name, tt := range map[string]struct{ method, path, body string }{
		"bodyless JSON":     {http.MethodGet, "/version", `{"version":"0.8.5"}`},
		"bodyless text":     {http.MethodGet, "/metrics", "# HELP up\nup 1\n"},
		"bodyless query":    {http.MethodGet, "/version?verbose=1", "ok"},
		"bodyless encoded":  {http.MethodGet, "/files/a%20b", "ok"},
		"bodyless POST":     {http.MethodPost, "/reset", "done"},
		"bodyless sub-path": {http.MethodGet, PathResponses + "/resp_1", `{"id":"resp_1","model":"tts-1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			ctx := context.Background()
			resp, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, "req-bodyless", trace.SpanFromContext(ctx),
				voiceHeadersRequest(tt.method, tt.path, true, &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte(headerModelName)}))
			require.Nil(t, resp.GetImmediateResponse())
			require.True(t, routingCtx.PassThrough)

			resp, complete, usage := server.HandleResponseBody(ctx, routingCtx, "req-bodyless", &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcPb.HttpBody{Body: []byte(tt.body), EndOfStream: true},
				},
			}, utils.User{}, 0, "", false, false)
			assert.Nil(t, resp.GetImmediateResponse())
			assert.Nil(t, resp.GetResponseBody().GetResponse().GetBodyMutation())
			assert.True(t, complete)
			assert.Zero(t, usage)
		})
	}

	for name, tt := range map[string]struct {
		path, model string
		endOfStream bool
	}{
		"body follows":    {"/score", headerModelName, false},
		"known path":      {PathChatCompletions, headerModelName, true},
		"no model header": {"/version", "", true},
	} {
		t.Run("not pass-through: "+name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			ctx := context.Background()
			_, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, "req-headers", trace.SpanFromContext(ctx),
				voiceHeadersRequest(http.MethodPost, tt.path, tt.endOfStream, &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte(tt.model)}))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}
