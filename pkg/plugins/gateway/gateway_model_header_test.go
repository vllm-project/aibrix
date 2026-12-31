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

// Tests for requests that select a model's HTTPRoute with the model header: custom paths the
// gateway has no validator for, and known paths whose body names no model.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	routingalgorithms "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const headerModelName = "tts-1" // the model newVoicesServer serves

// sendWithModelHeader runs the request-header and request-body phases of one POST.
func sendWithModelHeader(t *testing.T, server *Server, path, body, headerModel string, user utils.User, extra ...*configPb.HeaderValue) (*extProcPb.ProcessingResponse, *types.RoutingContext, bool) {
	t.Helper()
	if headerModel != "" {
		extra = append(extra, &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte(headerModel)})
	}
	ctx := context.Background()
	resp, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, "req-header", trace.SpanFromContext(ctx),
		voiceHeadersRequest(http.MethodPost, path, false, extra...))
	require.Nil(t, resp.GetImmediateResponse())
	resp, _, stream, _ := server.HandleRequestBody(ctx, routingCtx, "req-header", &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: []byte(body), EndOfStream: true},
		},
	}, user)
	return resp, routingCtx, stream
}

func rejectionCode(resp *extProcPb.ProcessingResponse) envoyTypePb.StatusCode {
	return resp.GetImmediateResponse().GetStatus().GetCode()
}

func TestHandleRequestBody_CustomPathPassesThrough(t *testing.T) {
	for name, body := range map[string]string{
		"JSON":     `{"model":"tts-1","text_1":"a","text_2":"b"}`,
		"no model": `{"text_1":"a"}`,
		"not JSON": `plain text`,
	} {
		t.Run(name, func(t *testing.T) {
			server, mockCache := newVoicesServer(t)
			resp, routingCtx, stream := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{})

			require.Nil(t, resp.GetImmediateResponse())
			assert.True(t, routingCtx.PassThrough)
			assert.False(t, stream)
			assert.Equal(t, headerModelName, routingCtx.Model)
			assert.Nil(t, resp.GetRequestBody().GetResponse().GetBodyMutation(), "the body is forwarded as sent")
			for _, h := range resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders() {
				assert.NotEqual(t, HeaderTargetPod, h.GetHeader().GetKey(), "the model's Service balances it")
			}
			mockCache.AssertNumberOfCalls(t, "AddRequestCount", 1)
		})
	}
}

func TestHandleRequestBody_UnknownPathsPassThrough(t *testing.T) {
	for _, path := range []string{"/score/", "/generate", PathChatCompletions + "/render", PathResponses + "/resp_1/cancel"} {
		t.Run(path, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, path, `{}`, headerModelName, utils.User{})
			require.Nil(t, resp.GetImmediateResponse())
			assert.True(t, routingCtx.PassThrough)
		})
	}
}

func TestHandleRequestBody_CustomPathIsRejected(t *testing.T) {
	for name, tt := range map[string]struct{ path, model string }{
		"without a model header":              {"/score", ""},
		"path that is still encoded":          {"/v1/completions%20?a=b", headerModelName},
		"metered path with a trailing slash":  {PathCompletions + "/", headerModelName},
		"trailing slash with a query":         {PathChatCompletions + "/?a=b", headerModelName},
		"metered path with a double slash":    {"/v1//completions", headerModelName},
		"metered path with a dot segment":     {"/v1/./chat/completions", headerModelName},
		"known path prefix without the model": {PathChatCompletions + "/render", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, tt.path, `{"model":"tts-1"}`, tt.model, utils.User{})
			assert.Equal(t, envoyTypePb.StatusCode_NotImplemented, rejectionCode(resp))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}

func TestHandleRequestBody_CustomPathRoutingStrategy(t *testing.T) {
	oldStrategy, oldEnabled := defaultRoutingStrategy, defaultRoutingStrategyEnabled
	t.Cleanup(func() { defaultRoutingStrategy, defaultRoutingStrategyEnabled = oldStrategy, oldEnabled })
	defaultRoutingStrategy, defaultRoutingStrategyEnabled = string(routingalgorithms.RouterPD), true

	server, _ := newVoicesServer(t)
	resp, _, _ := sendWithModelHeader(t, server, "/score", `{}`, headerModelName, utils.User{})
	require.Nil(t, resp.GetImmediateResponse(), "a default strategy that cannot serve the path must not reject it")

	resp, _, _ = sendWithModelHeader(t, server, "/score", `{}`, headerModelName, utils.User{},
		&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routingalgorithms.RouterLeastRequest)})
	require.Nil(t, resp.GetImmediateResponse())
	assertHeaderRawValue(t, resp.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders(), HeaderTargetPod, "1.2.3.4:8000")
}

func TestHandleRequestBody_ModelOnlyInHeader(t *testing.T) {
	const form = "--B\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhi\r\n--B--\r\n"
	for name, tt := range map[string]struct{ path, body, contentType string }{
		"chat":        {PathChatCompletions, `{"messages":[{"role":"user","content":"hi"}]}`, "application/json"},
		"null model":  {PathChatCompletions, `{"model":null,"messages":[{"role":"user","content":"hi"}]}`, "application/json"},
		"empty model": {PathCompletions, `{"model":"","prompt":"hi"}`, "application/json"},
		"embeddings":  {PathEmbeddings, `{"input":"hi"}`, "application/json"},
		"multipart":   {PathAudioTranscriptions, form, "multipart/form-data; boundary=B"},
		"voices":      {PathAudioVoices, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, tt.path, tt.body, headerModelName, utils.User{},
				&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte(tt.contentType)})
			require.Nil(t, resp.GetImmediateResponse())
			assert.Equal(t, headerModelName, routingCtx.Model)
			assert.False(t, routingCtx.PassThrough, "the gateway knows the path, so it stays metered")
			assert.Nil(t, resp.GetRequestBody().GetResponse().GetBodyMutation(), "the body is forwarded as sent")
		})
	}
}

// Leaving the model out of the body must not weaken the checks that metering depends on.
func TestHandleRequestBody_ModelOnlyInHeaderKeepsValidation(t *testing.T) {
	limited := utils.User{Name: "u", Tpm: 100}
	for name, body := range map[string]string{
		"stream without include_usage": `{"messages":[{"role":"user","content":"hi"}],"stream":true}`,
		"invalid JSON":                 `{"messages":`,
		"model of the wrong type":      `{"model":1,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, _, _ := sendWithModelHeader(t, server, PathChatCompletions, body, headerModelName, limited)
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(resp))
		})
	}
}

func TestHandleResponseBody_CustomPathIsForwardedUnparsed(t *testing.T) {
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
}

// Envoy sends no RequestBody message for a bodyless request, so a custom path such as
// GET /version has to be recognized from its headers, or its response is parsed as a completion.
func TestBodylessCustomPathIsForwardedUnparsed(t *testing.T) {
	for name, tt := range map[string]struct{ method, path, body string }{
		"JSON without a model": {http.MethodGet, "/version", `{"version":"0.8.5"}`},
		"plain text":           {http.MethodGet, "/metrics", "# HELP up\nup 1\n"},
		"with a query":         {http.MethodGet, "/version?verbose=1", "ok"},
		"encoded name":         {http.MethodGet, "/files/a%20b", "ok"},
		"POST without a body":  {http.MethodPost, "/reset", "done"},
		"known path prefix":    {http.MethodGet, PathResponses + "/resp_1", `{"id":"resp_1","model":"tts-1","usage":{"total_tokens":9}}`},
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
}

// Request headers alone must not mark a request that still has a body, or a path the gateway knows.
func TestRequestHeadersDoNotMarkOtherRequestsPassThrough(t *testing.T) {
	for name, tt := range map[string]struct {
		path, model string
		endOfStream bool
	}{
		"body follows":    {"/score", headerModelName, false},
		"known path":      {PathChatCompletions, headerModelName, true},
		"no model header": {"/version", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			ctx := context.Background()
			_, _, _, routingCtx, _ := server.HandleRequestHeaders(ctx, "req-headers", trace.SpanFromContext(ctx),
				voiceHeadersRequest(http.MethodPost, tt.path, tt.endOfStream, &configPb.HeaderValue{Key: HeaderModel, RawValue: []byte(tt.model)}))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}

// Non-multipart POSTs to /v1/videos and /v1/videos/sync must be rejected with 400 rather
// than falling through to custom-path pass-through when a model header is present.
func TestHandleRequestBody_VideosRequireMultipartEvenWithModelHeader(t *testing.T) {
	for _, path := range []string{PathVideos, PathVideosSync} {
		t.Run(path, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, routingCtx, _ := sendWithModelHeader(t, server, path, `{"prompt":"cat"}`, headerModelName, utils.User{},
				&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte("application/json")})
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(resp))
			assert.False(t, routingCtx.PassThrough)
		})
	}
}

// A request whose model header and body/form disagree must be rejected so gateway accounting
// and Envoy route selection cannot target different models.
func TestHandleRequestBody_ModelHeaderMismatchIsRejected(t *testing.T) {
	const form = "--B\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ntts-1\r\n--B--\r\n"
	for name, tt := range map[string]struct{ path, body, contentType string }{
		"JSON":      {PathChatCompletions, `{"model":"tts-1","messages":[{"role":"user","content":"hi"}]}`, "application/json"},
		"multipart": {PathAudioTranscriptions, form, "multipart/form-data; boundary=B"},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newVoicesServer(t)
			resp, _, _ := sendWithModelHeader(t, server, tt.path, tt.body, "other-model", utils.User{},
				&configPb.HeaderValue{Key: contentTypeKey, RawValue: []byte(tt.contentType)})
			assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(resp))
		})
	}
}

// Service-balanced custom path requests have no prompt consumer (unless V(4) logging,
// auto profile selection, or an explicit prompt-dependent strategy is requested), so they
// must skip prompt extraction and forward the body unchanged.
func TestHandleRequestBody_CustomPathSkipsPromptBuilderWhenUnused(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"should not be extracted on service-balanced pass-through"}]}`

	t.Run("service-balanced skips prompt extraction", func(t *testing.T) {
		server, _ := newVoicesServer(t)
		resp, routingCtx, _ := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.True(t, routingCtx.PassThrough)
		assert.Empty(t, routingCtx.Message)
		assert.Empty(t, routingCtx.PrefixMatchText)
		assert.Nil(t, resp.GetRequestBody().GetResponse().GetBodyMutation())
		assert.Equal(t, body, string(routingCtx.ReqBody))
	})

	t.Run("prompt-free explicit strategy skips prompt extraction", func(t *testing.T) {
		server, _ := newVoicesServer(t)
		resp, routingCtx, _ := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
			&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routingalgorithms.RouterLeastRequest)})
		require.Nil(t, resp.GetImmediateResponse())
		assert.True(t, routingCtx.PassThrough)
		assert.Empty(t, routingCtx.Message)
		assert.Empty(t, routingCtx.PrefixMatchText)
	})

	t.Run("prompt-dependent explicit strategy still builds prompt", func(t *testing.T) {
		server, _ := newVoicesServer(t)
		resp, routingCtx, _ := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
			&configPb.HeaderValue{Key: HeaderRoutingStrategy, RawValue: []byte(routingalgorithms.RouterPrefixCache)})
		require.Nil(t, resp.GetImmediateResponse())
		assert.True(t, routingCtx.PassThrough)
		assert.NotEmpty(t, routingCtx.Message)
	})

	t.Run("auto config profile still builds prompt", func(t *testing.T) {
		server, _ := newVoicesServer(t)
		resp, routingCtx, _ := sendWithModelHeader(t, server, "/score", body, headerModelName, utils.User{},
			&configPb.HeaderValue{Key: HeaderConfigProfile, RawValue: []byte("auto")})
		require.Nil(t, resp.GetImmediateResponse())
		assert.True(t, routingCtx.PassThrough)
		assert.NotEmpty(t, routingCtx.Message)
	})
}

func TestValidateRequestBodyWithHeaderModel_RequiredModelEndpoints(t *testing.T) {
	for name, tt := range map[string]struct {
		path string
		body string
	}{
		"responses":    {PathResponses, `{"input":"hi"}`},
		"rerank":       {PathRerank, `{"query":"q","documents":["d1"]}`},
		"score":        {PathScore, `{"items":["a"]}`},
		"audio speech": {PathAudioSpeech, `{"input":"hello"}`},
		"voices":       {PathAudioVoices, ""},
	} {
		t.Run(name+" header fallback", func(t *testing.T) {
			model, _, _, errRes := validateRequestBodyWithHeaderModel("req-hdr", tt.path, []byte(tt.body), utils.User{}, headerModelName)
			require.Nil(t, errRes)
			assert.Equal(t, headerModelName, model)
		})
	}

	t.Run("responses mismatch rejected", func(t *testing.T) {
		_, _, _, errRes := validateRequestBodyWithHeaderModel("req-hdr", PathResponses, []byte(`{"model":"other","input":"hi"}`), utils.User{}, headerModelName)
		assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(errRes))
	})

	t.Run("voices query vs header mismatch rejected", func(t *testing.T) {
		_, _, _, errRes := validateRequestBodyWithHeaderModel("req-hdr", PathAudioVoices+"?model=other", nil, utils.User{}, headerModelName)
		assert.Equal(t, envoyTypePb.StatusCode_BadRequest, rejectionCode(errRes))
	})
}

func TestIsKnownRequestPathMatchesValidator(t *testing.T) {
	paths := []string{
		PathChatCompletions, PathMessages, PathMessagesCountTokens,
		PathChatCompletionsBatch, PathResponses, PathCompletions,
		PathEmbeddings, PathRerank, PathClassify, PathNativeClassify,
		PathDecisions, PathSystemOne, PathScore,
		PathTokenize, PathPooling,
		PathImagesGenerations, PathVideoGenerations, PathImagesEdits,
		PathVideos, PathVideosSync,
		PathAudioTranscriptions, PathAudioTranslations,
		PathAudioSpeech, PathAudioGenerate, PathAudioSpeechBatch,
		PathAudioVoices, PathAudioVoices + "/v1",
		"/score", "/version", "/generate", PathChatCompletions + "/",
	}
	for _, p := range paths {
		_, _, meta, _ := validateRequestBodyWithMeta("req-path", p, nil, utils.User{})
		assert.Equal(t, !meta.unknownPath, isKnownRequestPath(p), "path %s", p)
	}
}

func BenchmarkParseRequestBody_HeaderOnlyChat(b *testing.B) {
	smallBody := []byte(`{"messages":[{"role":"user","content":"hello world"}]}`)
	largeBody := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("a", 64*1024) + `"}]}`)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"small", smallBody},
		{"large_64KB", largeBody},
	} {
		b.Run(tc.name, func(b *testing.B) {
			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "bench-req", "")
			defer routingCtx.Delete()
			routingCtx.ReqPath = PathChatCompletions
			routingCtx.ReqModelHeader = headerModelName
			routingCtx.ReqHeaders = map[string]string{contentTypeKey: "application/json"}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				model, _, _, errRes := parseRequestBody(routingCtx, "bench-req", tc.body, utils.User{}, false)
				if errRes != nil || model != headerModelName {
					b.Fatalf("unexpected result: model=%q errRes=%v", model, errRes)
				}
			}
		})
	}
}
