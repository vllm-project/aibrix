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

package prefixcache

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// newChatTokenizer serves different ids for chat-template and plain-text
// tokenization, the way a real chat template changes the prompt.
func newChatTokenizer(t *testing.T) (tok tokenizer.Tokenizer, chatTokens []int, calls *atomic.Int32) {
	t.Helper()
	chatTokens, textTokens := make([]int, 64), make([]int, 64)
	for i := range chatTokens {
		chatTokens[i], textTokens[i] = 1000+i, 1+i
	}
	calls = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Messages json.RawMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		tokens := textTokens
		if req.Messages != nil {
			tokens = chatTokens
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens, "count": len(tokens)})
	}))
	t.Cleanup(server.Close)
	tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{Engine: "vllm", Endpoint: server.URL, Model: "test-model"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })
	return tok, chatTokens, calls
}

func newChatRoutingContext(t *testing.T) *types.RoutingContext {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello", "chat-request", "")
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)
	t.Cleanup(ctx.Delete)
	return ctx
}

func TestKVSyncPrefixCacheTokenizesChatRequestsLikeRoute(t *testing.T) {
	tok, chatTokens, _ := newChatTokenizer(t)
	router, pods := newPrefixContextRouter(t, tok, true)

	routeCtx := newChatRoutingContext(t)
	_, err := router.Route(routeCtx, pods)
	require.NoError(t, err)
	other := pods.All()[0]
	if other.Name == routeCtx.TargetPod().Name {
		other = pods.All()[1]
	}
	require.NoError(t, router.PostRouteUpdate(newChatRoutingContext(t), pods, other))

	// Both pods hold the chat-template blocks, which is what the engine reports.
	matched, _ := router.kvSyncRouter.syncIndexer.MatchPrefix("test-model", -1, tokenizer.IntToByteArray(chatTokens),
		map[string]struct{}{"/context-pod-1": {}, "/context-pod-2": {}})
	assert.Equal(t, map[string]int{"/context-pod-1": 100, "/context-pod-2": 100}, matched)
	scores, _, err := router.ScoreAll(newChatRoutingContext(t), pods)
	require.NoError(t, err)
	assert.Equal(t, []float64{100, 100}, scores)
}

// TestBlendedPrefixCacheRouteTokenizesOnce drives the sequence the multi-strategy router runs
// for a blended prefix-cache request, ScoreAll then PostRouteUpdate on one routing context, and
// checks the request is tokenized once across both.
func TestBlendedPrefixCacheRouteTokenizesOnce(t *testing.T) {
	for _, kvSync := range []bool{false, true} {
		t.Run(map[bool]string{false: "local-index", true: "kv-sync"}[kvSync], func(t *testing.T) {
			tok, _, calls := newChatTokenizer(t)
			router, pods := newPrefixContextRouter(t, tok, kvSync)
			ctx := newChatRoutingContext(t)

			_, _, err := router.ScoreAll(ctx, pods)
			require.NoError(t, err)
			require.NoError(t, router.PostRouteUpdate(ctx, pods, pods.All()[0]))
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestKVSyncChatFailureUsesLeastRequest(t *testing.T) {
	for _, engine := range []string{"vllm", "sglang"} {
		for _, textFails := range []bool{false, true} {
			for _, first := range prefixContextOperations {
				name := engine + "/" + first.name + "/text-succeeds"
				if textFails {
					name = engine + "/" + first.name + "/text-fails"
				}
				t.Run(name, func(t *testing.T) {
					var chatCalls, textCalls atomic.Int32
					textIDs := make([]int, 64)
					for i := range textIDs {
						textIDs[i] = i + 1
					}
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var req struct {
							Messages json.RawMessage `json:"messages"`
						}
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Error(err)
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						if req.Messages != nil {
							chatCalls.Add(1)
							http.Error(w, "chat template unavailable", http.StatusBadRequest)
							return
						}
						textCalls.Add(1)
						if textFails {
							http.Error(w, "text tokenization unavailable", http.StatusBadRequest)
							return
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"tokens": textIDs, "count": len(textIDs)})
					}))
					t.Cleanup(server.Close)
					tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
						Engine: engine, Endpoint: server.URL, Model: "test-model",
					})
					require.NoError(t, err)
					t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })
					router, pods := newPrefixContextRouter(t, tok, true)
					busy, idle := pods.All()[0], pods.All()[1]
					running := newChatRoutingContext(t)
					running.SetTargetPod(busy)
					router.cache.AddRequestCount(running, "busy-request", running.Model)
					counts := routeutil.GetRequestCounts(router.cache, pods.All())
					require.Greater(t, counts[utils.GeneratePodKey(busy.Namespace, busy.Name)],
						counts[utils.GeneratePodKey(idle.Namespace, idle.Name)])

					// A stale plain-text entry must not attract a chat request to the busy pod.
					textTokens := tokenizer.IntToByteArray(textIDs)
					index := router.kvSyncRouter.syncIndexer
					hashes := index.GetPrefixHashes(textTokens)
					require.NotEmpty(t, hashes)
					require.NoError(t, index.AddPrefix("test-model", -1, utils.GeneratePodKey(busy.Namespace, busy.Name), hashes))

					ctx := newChatRoutingContext(t)
					body := string(ctx.ReqBody)
					require.NoError(t, first.call(router, ctx, pods))
					assert.Empty(t, router.FindCandidates(ctx, pods, 2))
					scores, scored, err := router.CandidateScores(ctx, pods)
					require.NoError(t, err)
					assert.Equal(t, []float64{0, 0}, scores)
					assert.Equal(t, []bool{true, true}, scored)
					scores, _, err = router.ScoreAll(ctx, pods)
					require.NoError(t, err)
					assert.Equal(t, []float64{0, 0}, scores)

					_, err = router.Route(ctx, pods)
					require.NoError(t, err)
					assert.Same(t, idle, ctx.TargetPod(), "failed chat tokenization must use least-request")
					require.NoError(t, router.PostRouteUpdate(ctx, pods, idle))
					assert.EqualValues(t, 1, chatCalls.Load(), "all routing stages share the failed attempt")
					assert.Zero(t, textCalls.Load(), "chat failure must not issue a text-tokenization request")
					require.NotNil(t, ctx.PrefixTokens(), "cache the empty result to avoid another attempt")
					assert.Empty(t, ctx.PrefixTokens())
					assert.Nil(t, ctx.SeededPrefixMatch(), "without tokens there must be no prefix lookup")
					assert.Equal(t, body, string(ctx.ReqBody), "the engine must receive the original messages")
					assert.False(t, ctx.ReqBodyMutated())

					matches, _ := index.MatchPrefix("test-model", -1, textTokens,
						map[string]struct{}{utils.GeneratePodKey(idle.Namespace, idle.Name): {}})
					assert.Empty(t, matches, "fallback must not register a speculative prefix on the target")
				})
			}
		}
	}
}

func TestKVSyncChatWithoutExtendedTokenizerSkipsPrefixMatching(t *testing.T) {
	router, pods := newPrefixContextRouter(t, tokenizer.NewCharacterTokenizer(), true)
	ctx := newChatRoutingContext(t)
	_, err := router.Route(ctx, pods)
	require.NoError(t, err)
	assert.NotNil(t, ctx.TargetPod())
	require.NotNil(t, ctx.PrefixTokens())
	assert.Empty(t, ctx.PrefixTokens(), "local text tokens cannot stand in for an engine's chat template")
}

func TestKVSyncChatFailureStillHonorsAdmission(t *testing.T) {
	tok := &prefixChatTokenizer{chatErr: errors.New("tokenizer unavailable")}
	router, pods := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })
	_, err := router.Route(ctx, pods)
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.False(t, ctx.HasRouted())
	assert.Empty(t, ctx.PrefixTokens())
	assert.Zero(t, tok.textCalls)
}

func TestKVSyncChatFailureDoesNotMaskCanceledRequest(t *testing.T) {
	for _, operation := range prefixContextOperations {
		t.Run(operation.name, func(t *testing.T) {
			tok := &prefixChatTokenizer{chatErr: errors.New("tokenizer unavailable")}
			router, pods := newPrefixContextRouter(t, tok, true)
			ctx := newChatRoutingContext(t)
			parent, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			ctx.Context = parent

			// Cache the unavailable chat tokens, then cancel before the next stage.
			require.NoError(t, operation.call(router, ctx, pods))
			cancel()
			assert.ErrorIs(t, operation.call(router, ctx, pods), context.Canceled)
			assert.Equal(t, 1, tok.chatCalls)
			assert.Zero(t, tok.textCalls)
		})
	}
}

func TestKVSyncChatTokenizeSkipCounter(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	reasons := []string{skipReasonTokenizerUnsupported, skipReasonInvalidRequest, skipReasonTokenizeError}
	counts := func() map[string]float64 {
		got := make(map[string]float64, len(reasons))
		for _, reason := range reasons {
			got[reason] = testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", reason))
		}
		return got
	}
	chatBody := func(messages string) string { return `{"model":"test-model","messages":` + messages + `}` }

	for _, tc := range []struct {
		name   string
		tok    tokenizer.Tokenizer
		body   string
		cancel bool
		reason string // the reason counted once; empty when the request is not counted
	}{
		{"chat template applied", &prefixChatTokenizer{}, "", false, ""},
		{"tokenizer without chat template", tokenizer.NewCharacterTokenizer(), "", false, skipReasonTokenizerUnsupported},
		{"unparsable messages", &prefixChatTokenizer{}, chatBody(`"oops"`), false, skipReasonInvalidRequest},
		{"no messages", &prefixChatTokenizer{}, chatBody(`[]`), false, skipReasonInvalidRequest},
		{"engine error", &prefixChatTokenizer{chatErr: errors.New("tokenizer unavailable")}, "", false, skipReasonTokenizeError},
		{"canceled request", &prefixChatTokenizer{chatErr: context.Canceled}, "", true, ""},
	} {
		for _, operation := range prefixContextOperations {
			t.Run(tc.name+"/"+operation.name, func(t *testing.T) {
				router, pods := newPrefixContextRouter(t, tc.tok, true)
				ctx := newChatRoutingContext(t)
				if tc.body != "" {
					ctx.ReqBody = []byte(tc.body)
				}
				if tc.cancel {
					parent, cancel := context.WithCancel(context.Background())
					t.Cleanup(cancel)
					ctx.Context = parent
					tc.tok.(*prefixChatTokenizer).cancel = cancel
				}
				before := counts()
				err := operation.call(router, ctx, pods)
				if tc.cancel {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
				}

				// The empty result is cached, so the later stages of a request do not count again.
				if !tc.cancel {
					require.NoError(t, operation.call(router, ctx, pods))
				}
				after := counts()
				for _, reason := range reasons {
					want := before[reason]
					if reason == tc.reason {
						want++
					}
					assert.Equal(t, want, after[reason], reason)
				}
			})
		}
	}
}

// A plain-text prompt that cannot be tokenized is routed like a failed chat request: without
// prefix matching, by least-request, and without asking the tokenizer again.
func TestKVSyncTextFailureUsesLeastRequest(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	skips := func() float64 {
		return testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", skipReasonTokenizeError))
	}
	for _, path := range []string{"/v1/completions", "/v1/embeddings"} {
		for _, first := range prefixContextOperations {
			t.Run(path+"/"+first.name, func(t *testing.T) {
				tok := &prefixChatTokenizer{textErr: errors.New("tokenizer unavailable")}
				router, pods := newPrefixContextRouter(t, tok, true)
				busy, idle := pods.All()[0], pods.All()[1]
				running := newChatRoutingContext(t)
				running.SetTargetPod(busy)
				router.cache.AddRequestCount(running, "busy-request", running.Model)
				counts := routeutil.GetRequestCounts(router.cache, pods.All())
				require.Greater(t, counts[utils.GeneratePodKey(busy.Namespace, busy.Name)],
					counts[utils.GeneratePodKey(idle.Namespace, idle.Name)])

				ctx := newChatRoutingContext(t)
				ctx.ReqPath = path
				ctx.ReqBody = []byte(`{"model":"test-model","prompt":"hello"}`)
				before := skips()
				require.NoError(t, first.call(router, ctx, pods))
				scores, scored, err := router.CandidateScores(ctx, pods)
				require.NoError(t, err)
				assert.Equal(t, []float64{0, 0}, scores)
				assert.Equal(t, []bool{true, true}, scored)
				_, err = router.Route(ctx, pods)
				require.NoError(t, err)
				assert.Same(t, idle, ctx.TargetPod(), "failed tokenization must use least-request")
				require.NoError(t, router.PostRouteUpdate(ctx, pods, idle))

				assert.Equal(t, 1, tok.textCalls, "all routing stages share the failed attempt")
				assert.Zero(t, tok.chatCalls)
				require.NotNil(t, ctx.PrefixTokens(), "cache the empty result to avoid another attempt")
				assert.Empty(t, ctx.PrefixTokens())
				assert.Nil(t, ctx.SeededPrefixMatch(), "without tokens there must be no prefix lookup")
				assert.Equal(t, before+1, skips(), "one skipped request is counted once")
			})
		}
	}
}

// When the pool can only give its local default tokenizer, a plain-text prompt is routed like a
// chat request: without prefix matching, and without registering hashes of local tokens that
// the engine's blocks can never match.
func TestKVSyncTextWithoutExtendedTokenizerSkipsPrefixMatching(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	skips := func() float64 {
		return testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", skipReasonTokenizerUnsupported))
	}
	local := tokenizer.NewCharacterTokenizer()
	prompt := strings.Repeat("a prompt long enough to fill several blocks. ", 3)
	localTokens, err := local.TokenizeInputText(prompt)
	require.NoError(t, err)

	for _, path := range []string{"/v1/completions", "/v1/embeddings"} {
		for _, first := range prefixContextOperations {
			t.Run(path+"/"+first.name, func(t *testing.T) {
				router, pods := newPrefixContextRouter(t, local, true)
				busy, idle := pods.All()[0], pods.All()[1]
				running := newChatRoutingContext(t)
				running.SetTargetPod(busy)
				router.cache.AddRequestCount(running, "busy-request", running.Model)

				ctx := newChatRoutingContext(t)
				ctx.ReqPath = path
				ctx.Message = prompt
				before := skips()
				require.NoError(t, first.call(router, ctx, pods))
				_, err := router.Route(ctx, pods)
				require.NoError(t, err)
				assert.Same(t, idle, ctx.TargetPod(), "local tokens must not drive routing")
				require.NoError(t, router.PostRouteUpdate(ctx, pods, idle))

				require.NotNil(t, ctx.PrefixTokens(), "cache the empty result to avoid another attempt")
				assert.Empty(t, ctx.PrefixTokens())
				assert.Nil(t, ctx.SeededPrefixMatch(), "without tokens there must be no prefix lookup")
				assert.Equal(t, before+1, skips(), "one skipped request is counted once")

				matches, _ := router.kvSyncRouter.syncIndexer.MatchPrefix("test-model", -1, localTokens,
					map[string]struct{}{
						utils.GeneratePodKey(busy.Namespace, busy.Name): {},
						utils.GeneratePodKey(idle.Namespace, idle.Name): {},
					})
				assert.Empty(t, matches, "hashes of local tokens must not be registered")
			})
		}
	}
}

func TestKVSyncTextFailureDoesNotMaskCanceledRequest(t *testing.T) {
	for _, operation := range prefixContextOperations {
		t.Run(operation.name, func(t *testing.T) {
			tok := &prefixChatTokenizer{textErr: context.Canceled}
			router, pods := newPrefixContextRouter(t, tok, true)
			ctx := newChatRoutingContext(t)
			ctx.ReqPath = "/v1/completions"
			ctx.ReqBody = []byte(`{"model":"test-model","prompt":"hello"}`)
			parent, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			ctx.Context = parent
			tok.cancel = cancel

			assert.ErrorIs(t, operation.call(router, ctx, pods), context.Canceled)
			assert.Nil(t, ctx.PrefixTokens(), "a canceled attempt is not cached as an empty result")
			assert.Equal(t, 1, tok.textCalls)
		})
	}
}

// A legacy RoutingContext carries no request context. The chat-template request still needs one,
// and without the plain-text retry a failure here would skip prefix matching for every such request.
func TestKVSyncChatTokenizeWithoutRequestContext(t *testing.T) {
	for _, operation := range prefixContextOperations {
		t.Run(operation.name, func(t *testing.T) {
			tok := &prefixChatTokenizer{}
			router, pods := newPrefixContextRouter(t, tok, true)
			ctx := newChatRoutingContext(t)
			ctx.Context = nil

			require.NoError(t, operation.call(router, ctx, pods))
			assert.Equal(t, 1, tok.chatCalls)
			assert.Zero(t, tok.textCalls)
			assert.NotNil(t, tok.chatCtx, "the tokenizer must get a usable context")
			assert.NotEmpty(t, ctx.PrefixTokens(), "the chat template tokens are used, not skipped")
		})
	}
}

// tokenizeCall is one request a mock tokenize server received.
type tokenizeCall struct {
	path string
	body map[string]json.RawMessage
}

// newTokenizeServer serves tokens for every POST and records each request.
func newTokenizeServer(t *testing.T, tokens []int) (*httptest.Server, chan tokenizeCall) {
	t.Helper()
	calls := make(chan tokenizeCall, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls <- tokenizeCall{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens, "count": len(tokens), "max_model_len": 4096})
	}))
	t.Cleanup(server.Close)
	return server, calls
}

// lastChatCall returns the last recorded request that carried chat messages.
func lastChatCall(t *testing.T, calls chan tokenizeCall) tokenizeCall {
	t.Helper()
	var chat *tokenizeCall
	for {
		select {
		case c := <-calls:
			if _, ok := c.body["messages"]; ok {
				chat = &c
			}
		case <-time.After(100 * time.Millisecond):
			require.NotNil(t, chat, "no chat tokenize request recorded")
			return *chat
		}
	}
}

func newEngineTokenizer(t *testing.T, engine, endpoint string) tokenizer.Tokenizer {
	t.Helper()
	tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
		Engine: engine, Endpoint: endpoint, Model: "test-model", Timeout: time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })
	return tok
}

const toolChoiceChatBody = `{"model":"test-model","messages":[{"role":"user","content":"A"}],` +
	`"tools":[{"type":"function","function":{"name":"f","description":"first"}},` +
	`{"type":"function","function":{"name":"g","description":"second"}}],` +
	`"tool_choice":{"type":"function","function":{"name":"g"}},` +
	`"reasoning_effort":"low","continue_final_message":false,` +
	`"response_format":{"type":"json_object"},` +
	`"chat_template":"{{ messages }}","chat_template_kwargs":{"enable_thinking":false},` +
	`"mm_processor_kwargs":{"max_pixels":1024},` +
	`"media_io_kwargs":{"video":{"num_frames":8}},` +
	`"thinking":{"type":"enabled","effort":"high"},"reasoning":{"effort":"low"},"task":"domain",` +
	`"documents":[{"title":"runbook","text":"restart the pod"}]}`

const bothTools = `[{"type":"function","function":{"name":"f","description":"first"}},` +
	`{"type":"function","function":{"name":"g","description":"second"}}]`

// SGLang applies tool_choice itself in /tokenize, as in chat completions, so
// the gateway forwards the full tools array and tool_choice unchanged.
func TestTokenizeChatRequest_SGLangForwardsChatFields(t *testing.T) {
	server, calls := newTokenizeServer(t, []int{1, 2, 3})
	tok := newEngineTokenizer(t, "sglang", server.URL)

	router, _ := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.ReqBody = []byte(toolChoiceChatBody)

	require.NotNil(t, router.kvSyncRouter.tokenizeChatRequest(ctx, tok))

	call := lastChatCall(t, calls)
	assert.Equal(t, "/tokenize", call.path)
	assert.JSONEq(t, `[{"role":"user","content":"A"}]`, string(call.body["messages"]))
	assert.JSONEq(t, bothTools, string(call.body["tools"]))
	assert.JSONEq(t, `{"type":"function","function":{"name":"g"}}`, string(call.body["tool_choice"]))
	assert.JSONEq(t, `"low"`, string(call.body["reasoning_effort"]))
	// SGLang renders response_format into the prompt for some models.
	assert.JSONEq(t, `{"type":"json_object"}`, string(call.body["response_format"]))
	assert.JSONEq(t, `false`, string(call.body["continue_final_message"]))
	assert.JSONEq(t, `{"enable_thinking":false}`, string(call.body["chat_template_kwargs"]))
	// SGLang merges these into the chat request it renders: thinking and reasoning set
	// the thinking toggle and effort the template reads, and task is DeepSeek-V4's.
	assert.JSONEq(t, `{"type":"enabled","effort":"high"}`, string(call.body["thinking"]))
	assert.JSONEq(t, `{"effort":"low"}`, string(call.body["reasoning"]))
	assert.JSONEq(t, `"domain"`, string(call.body["task"]))
	// Omitted so SGLang renders the messages as for a chat completion, and
	// fields its chat render does not read are not sent.
	for _, key := range []string{"add_generation_prompt", "add_special_tokens", "chat_template", "mm_processor_kwargs", "media_io_kwargs", "documents"} {
		assert.NotContains(t, call.body, key)
	}
}

// vLLM's /tokenize renders the request's tools whatever tool_choice is, as its
// chat completions do by default; it takes the chat template fields,
// reasoning_effort, which gpt-oss renders in its system header, response_format,
// which the Mistral and Kimi-K3 renderers render, media_io_kwargs, which sets how
// many placeholder tokens video expands to, and the documents RAG templates render.
func TestTokenizeChatRequest_VLLMForwardsChatTemplateFields(t *testing.T) {
	server, calls := newTokenizeServer(t, []int{7, 8})
	tok := newEngineTokenizer(t, "vllm", server.URL)

	router, _ := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.ReqBody = []byte(toolChoiceChatBody)

	require.NotNil(t, router.kvSyncRouter.tokenizeChatRequest(ctx, tok))

	call := lastChatCall(t, calls)
	assert.Equal(t, "/tokenize", call.path)
	assert.JSONEq(t, bothTools, string(call.body["tools"]))
	assert.JSONEq(t, `"{{ messages }}"`, string(call.body["chat_template"]))
	assert.JSONEq(t, `{"enable_thinking":false}`, string(call.body["chat_template_kwargs"]))
	assert.JSONEq(t, `{"max_pixels":1024}`, string(call.body["mm_processor_kwargs"]))
	assert.NotContains(t, call.body, "add_generation_prompt", "unset in the request, vLLM defaults it")
	assert.JSONEq(t, `"low"`, string(call.body["reasoning_effort"]))
	assert.JSONEq(t, `[{"title":"runbook","text":"restart the pod"}]`, string(call.body["documents"]))
	assert.JSONEq(t, `{"type":"json_object"}`, string(call.body["response_format"]))
	assert.JSONEq(t, `{"video":{"num_frames":8}}`, string(call.body["media_io_kwargs"]))
	// Sent so the tokens follow once vLLM's /tokenize passes it to the renderer.
	assert.JSONEq(t, `{"type":"function","function":{"name":"g"}}`, string(call.body["tool_choice"]))
	// vLLM's tokenize request has no field for these; they are SGLang's.
	for _, key := range []string{"thinking", "reasoning", "task"} {
		assert.NotContains(t, call.body, key)
	}
}

// TestKVSyncSGLangUsesSGLangTokenizer checks the whole KV sync path for an
// SGLang model: the pool discovers the SGLang pod, tokenizes the chat request
// through SGLang's /tokenize on the pod's model port, and the tokens match
// the blocks the SGLang pod reported in KV events.
func TestKVSyncSGLangUsesSGLangTokenizer(t *testing.T) {
	chatIDs := make([]int, 16)
	for i := range chatIDs {
		chatIDs[i] = 2001 + i
	}
	server, calls := newTokenizeServer(t, chatIDs)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	readyPods := []*v1.Pod{
		sglangPod("pod1", u.Hostname(), u.Port()),
		sglangPod("pod2", u.Hostname(), u.Port()),
	}
	store := cache.NewWithPodsForTest(readyPods, "sglang-model")

	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote: true,
		// vLLM's template; SGLang pods must not use it.
		EndpointTemplate:     "http://%s:1",
		TokenizerTTL:         time.Minute,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
		Timeout:              2 * time.Second,
	}, store)
	t.Cleanup(func() { _ = pool.Close() })

	syncIndexer := syncindexer.NewSyncPrefixHashTable()
	t.Cleanup(syncIndexer.Close)
	chatTokens := tokenizer.IntToByteArray(chatIDs)
	require.NoError(t, syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{9000},
		Tokens:      [][]byte{chatTokens},
		ModelName:   "sglang-model",
		LoraID:      -1,
		SourcePod:   "default/pod1",
	}))

	k := &kvSyncPrefixCacheRouter{cache: store, tokenizerPool: pool, syncIndexer: syncIndexer}

	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sglang-model", "hello", "req-sglang", "")
	t.Cleanup(ctx.Delete)
	ctx.ReqPath = "/v1/chat/completions"
	ctx.ReqBody = []byte(`{"model":"sglang-model","messages":[{"role":"user","content":"hello"}],"tool_choice":"none"}`)

	scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
	require.NoError(t, err)

	call := lastChatCall(t, calls)
	assert.Equal(t, "/tokenize", call.path)
	assert.JSONEq(t, `"none"`, string(call.body["tool_choice"]))
	pool.mu.RLock()
	entry := pool.tokenizers["sglang-model"]
	pool.mu.RUnlock()
	require.NotNil(t, entry)
	assert.Equal(t, sglangEngine, entry.engine)
	assert.Equal(t, "http://"+u.Host, entry.endpoint)
	assert.InDelta(t, 100.0, scores[0], 0.01, "warm pod must fully match the SGLang blocks")
	assert.Equal(t, 0.0, scores[1])
}

func sglangPod(name, ip, port string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName:   "sglang-model",
				constants.ModelLabelEngine: "sglang",
				constants.ModelLabelPort:   port,
			},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "sglang"}}},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: ip,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
}

// Fields are forwarded byte for byte, so integers above 2^53 keep their value and
// continue_final_message reaches vLLM as the request set it. A value of the wrong
// type is forwarded too: vLLM rejects it as it rejects the request itself, and the
// request is routed without prefix matching.
func TestTokenizeChatRequest_VLLMForwardsExactKwargsAndContinueFinalMessage(t *testing.T) {
	server, calls := newTokenizeServer(t, []int{7, 8})
	tok := newEngineTokenizer(t, "vllm", server.URL)

	router, _ := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"Hel"}],"add_generation_prompt":false,"continue_final_message":true,` +
		`"chat_template_kwargs":{"seed":9007199254740993},"mm_processor_kwargs":"not-an-object",` +
		`"documents":{"text":"not an array"}}`)

	require.NotNil(t, router.kvSyncRouter.tokenizeChatRequest(ctx, tok))

	call := lastChatCall(t, calls)
	assert.Equal(t, `{"seed":9007199254740993}`, string(call.body["chat_template_kwargs"]))
	assert.JSONEq(t, `true`, string(call.body["continue_final_message"]))
	assert.JSONEq(t, `false`, string(call.body["add_generation_prompt"]))
	assert.Equal(t, `"not-an-object"`, string(call.body["mm_processor_kwargs"]))
	assert.Equal(t, `{"text":"not an array"}`, string(call.body["documents"]))
}

// A request that sets continue_final_message alone reaches vLLM without an
// add_generation_prompt, which vLLM would reject next to it if sent as true.
func TestTokenizeChatRequest_VLLMOmitsUnsetAddGenerationPrompt(t *testing.T) {
	server, calls := newTokenizeServer(t, []int{7, 8})
	tok := newEngineTokenizer(t, "vllm", server.URL)

	router, _ := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"Hel"}],"continue_final_message":true}`)

	require.NotNil(t, router.kvSyncRouter.tokenizeChatRequest(ctx, tok))

	call := lastChatCall(t, calls)
	assert.JSONEq(t, `true`, string(call.body["continue_final_message"]))
	assert.NotContains(t, call.body, "add_generation_prompt")
}

// TestKVSyncToolChat verifies that KV-sync chat tokenization preserves tool-call history
// (tool_calls and tool_call_id) as well as nullable or omitted assistant content and unmodelled
// fields (such as reasoning_content), so valid requests retain prefix-cache affinity (#3307).
func TestKVSyncToolChat(t *testing.T) {
	cases := []struct {
		name     string
		messages string
	}{
		{"plain_control", `[{"role":"user","content":"Weather in Paris?"}]`},
		{"assistant_text", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":"Checking.","reasoning_content":"Checking current weather conditions.","tool_calls":[{"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"call_weather","content":"sunny"}]`},
		{"assistant_null", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"call_weather","content":"sunny"}]`},
		{"assistant_omitted", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","tool_calls":[{"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"call_weather","content":"sunny"}]`},
		{"multimodal_tool_history", `[{"role":"user","content":[{"type":"text","text":"What is in this image?"},{"type":"image_url","image_url":{"url":"https://example.com/pic.jpg"}}]},{"role":"assistant","content":"Let me inspect it.","tool_calls":[{"id":"call_vision","type":"function","function":{"name":"analyze_image","arguments":"{\"detail\":\"high\"}"}}]},{"role":"tool","tool_call_id":"call_vision","content":"A sunny beach"}]`},
		{"function_call_and_name", `[{"role":"user","name":"alice","content":"Weather in Paris?"},{"role":"assistant","name":"bot","content":null,"function_call":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},{"role":"function","name":"get_weather","content":"sunny"}]`},
	}
	for _, tc := range cases {
		for _, operation := range prefixContextOperations {
			t.Run(tc.name+"/"+operation.name, func(t *testing.T) {
				captured := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					captured <- body
					tokens := make([]int, 64)
					for i := range tokens {
						tokens[i] = i + 1
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens, "count": len(tokens)})
				}))
				t.Cleanup(server.Close)
				tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
					Engine: "vllm", Endpoint: server.URL, Model: "test-model", Timeout: time.Second,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })
				router, pods := newPrefixContextRouter(t, tok, true)
				ctx := newChatRoutingContext(t)
				ctx.ReqBody = []byte(`{"model":"test-model","messages":` + tc.messages + `,"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`)
				require.NoError(t, operation.call(router, ctx, pods))
				var body []byte
				select {
				case body = <-captured:
				case <-time.After(time.Second):
					t.Fatal("no tokenizer HTTP request recorded")
				}
				var got struct {
					Messages json.RawMessage `json:"messages"`
					Prompt   json.RawMessage `json:"prompt"`
					Tools    json.RawMessage `json:"tools"`
				}
				require.NoError(t, json.Unmarshal(body, &got))
				require.NotEmpty(t, got.Messages, "valid tool chat must reach the chat-template tokenizer with its messages: %s", got.Prompt)
				assert.JSONEq(t, tc.messages, string(got.Messages), "chat-template input must preserve the tool-call history")
				assert.Contains(t, string(got.Tools), "get_weather", "top-level tool definitions are a separate, already supported path")
			})
		}
	}
}

// TestKVSyncToolChat_NegativeCases verifies that chat requests with invalid messages
// (such as content: null or content omitted without tool calls, or empty tool_calls: [])
// route without prefix matching or a plain-text tokenization attempt.
func TestKVSyncToolChat_NegativeCases(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	cases := []struct {
		name     string
		messages string
	}{
		{"content_null_no_tools", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":null}]`},
		{"tool_calls_empty_array_content_null", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":null,"tool_calls":[]}]`},
		{"tool_calls_empty_array_content_omitted", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","tool_calls":[]}]`},
		{"content_omitted_no_tools", `[{"role":"user","content":"Weather in Paris?"},{"role":"assistant"}]`},
	}
	for _, tc := range cases {
		for _, operation := range prefixContextOperations {
			t.Run(tc.name+"/"+operation.name, func(t *testing.T) {
				captured := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					captured <- body
					tokens := make([]int, 64)
					for i := range tokens {
						tokens[i] = i + 1
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens, "count": len(tokens)})
				}))
				t.Cleanup(server.Close)
				tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
					Engine: "vllm", Endpoint: server.URL, Model: "test-model", Timeout: time.Second,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })
				router, pods := newPrefixContextRouter(t, tok, true)
				ctx := newChatRoutingContext(t)
				ctx.ReqBody = []byte(`{"model":"test-model","messages":` + tc.messages + `}`)
				before := testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", skipReasonInvalidRequest))
				require.NoError(t, operation.call(router, ctx, pods))
				select {
				case body := <-captured:
					t.Fatalf("invalid chat must not issue a tokenizer request: %s", body)
				default:
				}
				assert.Equal(t, before+1, testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", skipReasonInvalidRequest)),
					"an invalid chat counts as one skipped prefix match")
				require.NotNil(t, ctx.PrefixTokens())
				assert.Empty(t, ctx.PrefixTokens())
			})
		}
	}
}

// TestPrefixCache_UsesPrefixText checks that prefix matching hashes PrefixMatchText when
// set: requests sharing their messages but not their tools must not look like a match.
func TestPrefixCache_UsesPrefixText(t *testing.T) {
	c := cache.NewWithPodsMetricsForTest(
		getReadyPods(),
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	podList := podsFromCache(c)

	tokenizerObj, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	router := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	message := strings.Repeat("shared conversation ", 8)
	newCtx := func(requestID, tools string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", message, requestID, "")
		ctx.PrefixMatchText = tools + " " + message
		return ctx
	}
	maxScore := func(ctx *types.RoutingContext) float64 {
		scores, _, err := router.ScoreAll(ctx, podList)
		require.NoError(t, err)
		best := 0.0
		for _, s := range scores {
			best = max(best, s)
		}
		return best
	}

	toolsA := `[{"function":{"name":"get_weather"},"type":"function"}]`
	toolsB := `[{"function":{"name":"web_search"},"type":"function"}]`
	_, err = router.Route(newCtx("r1", toolsA), podList)
	require.NoError(t, err)

	assert.Equal(t, 100.0, maxScore(newCtx("r2", toolsA)), "same tools and messages must fully match")
	// Only the blocks ahead of the differing tool name match; hashing Message alone
	// would have reported a full match.
	assert.Less(t, maxScore(newCtx("r3", toolsB)), 50.0, "different tools must not look like a full match")
}

// requestFields keeps each value's bytes as sent, and a field of any JSON type is kept,
// so a field of the wrong type does not cost the request its messages.
func TestRequestFields(t *testing.T) {
	fields := requestFields([]byte(`{"messages":[ {"role":"user","content":"hi"} ],` +
		`"chat_template_kwargs":{"z":1,"a":12345678901234567890},"thinking":true,"task":5}`))
	assert.Equal(t, `[ {"role":"user","content":"hi"} ]`, string(fields["messages"]))
	assert.Equal(t, `{"z":1,"a":12345678901234567890}`, string(fields["chat_template_kwargs"]))
	assert.Equal(t, `true`, string(fields["thinking"]))
	assert.Equal(t, `5`, string(fields["task"]))

	for _, body := range []string{``, `[]`, `"x"`, `{"messages":`} {
		assert.Nil(t, requestFields([]byte(body)), "body %q", body)
	}
}

func TestValidateChatMessages(t *testing.T) {
	invalid := map[string]struct{ messages, err string }{
		"absent":                                {``, "no messages in chat completion request"},
		"null":                                  {`null`, "no messages in chat completion request"},
		"object":                                {`{}`, "no messages in chat completion request"},
		"empty array":                           {`[]`, "no messages in chat completion request"},
		"missing role":                          {`[{"content":"hi"}]`, "message at index 0 has no role"},
		"content null without tool calls":       {`[{"role":"user","content":"hi"},{"role":"assistant","content":null}]`, "message at index 1 has nil content"},
		"content null with empty tool_calls":    {`[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[]}]`, "message at index 1 has nil content"},
		"content null with empty function_call": {`[{"role":"user","content":"hi"},{"role":"assistant","content":null,"function_call":{}}]`, "message at index 1 has nil content"},
		"content omitted without tool calls":    {`[{"role":"user","content":"hi"},{"role":"assistant"}]`, "message at index 1 has nil content"},
	}
	for name, tc := range invalid {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, validateChatMessages(json.RawMessage(tc.messages)), tc.err)
		})
	}

	valid := map[string]string{
		"tool_calls and null content":    `[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f"}}]}]`,
		"function_call and null content": `[{"role":"assistant","content":null,"function_call":{"name":"f","arguments":"{}"}}]`,
		"tool_calls and omitted content": `[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f"}}]}]`,
	}
	for name, messages := range valid {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, validateChatMessages(json.RawMessage(messages)))
		})
	}
}

// newCompletionsContext is a /v1/completions request with body.
func newCompletionsContext(t *testing.T, body string) *types.RoutingContext {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "", "completions-request", "")
	ctx.ReqPath = "/v1/completions"
	ctx.ReqBody = []byte(body)
	t.Cleanup(ctx.Delete)
	return ctx
}

// A string prompt goes to the engine's tokenizer with the fields that engine's /tokenize
// renders the prompt from, as the client sent them, not the gateway's rebuilt prompt text
// or its own add_special_tokens.
func TestKVSyncCompletionsTokenizeRequestFields(t *testing.T) {
	for _, engine := range []string{"vllm", "sglang"} {
		t.Run(engine, func(t *testing.T) {
			server, calls := newTokenizeServer(t, []int{1, 2, 3})
			tok := newEngineTokenizer(t, engine, server.URL)
			router, pods := newPrefixContextRouter(t, tok, true)
			ctx := newCompletionsContext(t, `{"model":"test-model","prompt":"Hello\nworld","add_special_tokens":false,"max_tokens":5,"suffix":"x"}`)

			tokens, err := router.kvSyncRouter.tokenize(ctx, pods)
			require.NoError(t, err)
			assert.Equal(t, tokenizer.IntToByteArray([]int{1, 2, 3}), tokens)

			call := <-calls
			assert.Equal(t, "/tokenize", call.path)
			assert.Equal(t, `"Hello\nworld"`, string(call.body["prompt"]))
			assert.Equal(t, `"test-model"`, string(call.body["model"]))
			if engine == "sglang" {
				// SGLang's /v1/completions does not take add_special_tokens and
				// prefills with the tokenizer's default, so sending the request's
				// own value would shift every block (see sglangCompletionFields).
				assert.NotContains(t, call.body, "add_special_tokens")
				assert.Len(t, call.body, 2, "only the fields the tokenize API takes are sent")
				return
			}
			assert.Equal(t, `false`, string(call.body["add_special_tokens"]))
			assert.Len(t, call.body, 3, "only the fields the tokenize API takes are sent")
		})
	}
}

// A token-id prompt is the tokens the engine prefills, so it is used as given and the
// tokenizer is not asked. Any other prompt that is not one string has no single prefix.
func TestKVSyncCompletionsPromptShapes(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	skips := func() float64 {
		return testutil.ToFloat64(metrics.prefixCacheTokenizeSkips.WithLabelValues("test-model", skipReasonInvalidRequest))
	}

	t.Run("token ids", func(t *testing.T) {
		tok := &prefixChatTokenizer{}
		router, pods := newPrefixContextRouter(t, tok, true)
		ctx := newCompletionsContext(t, `{"model":"test-model","prompt":[15496, 995, 0]}`)
		tokens, err := router.kvSyncRouter.tokenize(ctx, pods)
		require.NoError(t, err)
		assert.Equal(t, tokenizer.IntToByteArray([]int{15496, 995, 0}), tokens)
		assert.Zero(t, tok.textCalls+tok.chatCalls, "the tokenizer is not asked")
	})

	for name, prompt := range map[string]string{
		"list of prompts":   `["a","b"]`,
		"batch of id lists": `[[1,2],[3]]`,
		"empty ids":         `[]`,
		"number":            `5`,
		"absent":            ``,
	} {
		t.Run(name, func(t *testing.T) {
			tok := &prefixChatTokenizer{}
			router, pods := newPrefixContextRouter(t, tok, true)
			body := `{"model":"test-model"}`
			if prompt != "" {
				body = `{"model":"test-model","prompt":` + prompt + `}`
			}
			ctx := newCompletionsContext(t, body)
			before := skips()
			tokens, err := router.kvSyncRouter.tokenize(ctx, pods)
			require.NoError(t, err)
			assert.Empty(t, tokens)
			assert.Zero(t, tok.textCalls+tok.chatCalls, "the tokenizer is not asked")
			assert.Equal(t, before+1, skips())
		})
	}
}

// Exercise each production entry point: blended routing uses ScoreAll, and the
// gateway's single-backend fast path uses PostRouteUpdate rather than Route.
var prefixContextOperations = []struct {
	name string
	call func(*prefixCacheRouter, *types.RoutingContext, types.PodList) error
}{
	{"route", func(r *prefixCacheRouter, ctx *types.RoutingContext, pods types.PodList) error {
		_, err := r.Route(ctx, pods)
		return err
	}},
	{"score", func(r *prefixCacheRouter, ctx *types.RoutingContext, pods types.PodList) error {
		_, _, err := r.ScoreAll(ctx, pods)
		return err
	}},
	{"post-route", func(r *prefixCacheRouter, ctx *types.RoutingContext, pods types.PodList) error {
		return r.PostRouteUpdate(ctx, pods, pods.All()[0])
	}},
}

func newPrefixContextRouter(t *testing.T, tok tokenizer.Tokenizer, kvSync bool) (*prefixCacheRouter, types.PodList) {
	t.Helper()
	pods := []*v1.Pod{
		newPod("context-pod-1", "10.0.0.1", true, map[string]string{constants.ModelLabelName: "test-model", constants.ModelLabelPort: "8000"}),
		newPod("context-pod-2", "10.0.0.2", true, map[string]string{constants.ModelLabelName: "test-model", constants.ModelLabelPort: "8000"}),
	}
	c := cache.NewWithPodsMetricsForTest(pods, "test-model", map[string]map[string]metrics.MetricValue{})
	t.Cleanup(c.Close)
	r := &prefixCacheRouter{
		cache: c, tokenizer: tok, tokenizerPool: &mockTokenizerPool{tokenizer: tok},
	}
	if kvSync {
		r.kvSyncRouter = &kvSyncPrefixCacheRouter{
			cache: c, tokenizerPool: &mockTokenizerPool{tokenizer: tok},
			syncIndexer: syncindexer.NewSyncPrefixHashTable(),
		}
		t.Cleanup(r.kvSyncRouter.syncIndexer.Close)
	} else {
		r.prefixCacheIndexer = prefixcacheindexer.NewPrefixHashTable()
	}
	return r, &utils.PodArray{Pods: pods}
}

func TestPrefixCacheRemoteTokenizationCanceledInFlight(t *testing.T) {
	for _, kvSync := range []bool{false, true} {
		mode := "local-index"
		if kvSync {
			mode = "kv-sync"
		}
		for _, operation := range prefixContextOperations {
			t.Run(mode+"/"+operation.name, func(t *testing.T) {
				arrived, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var arrivedOnce, canceledOnce sync.Once
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					arrivedOnce.Do(func() { close(arrived) })
					select {
					case <-r.Context().Done():
						canceledOnce.Do(func() { close(canceled) })
					case <-release:
						_, _ = io.WriteString(w, `{"tokens":[1,2],"count":2}`)
					}
				}))
				tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
					Engine: "vllm", Endpoint: server.URL, Model: "test-model", Timeout: 10 * time.Second, MaxRetries: 2,
				})
				require.NoError(t, err)
				router, pods := newPrefixContextRouter(t, tok, kvSync)
				parent, cancel := context.WithCancel(context.Background())
				ctx := types.NewRoutingContext(parent, RouterPrefixCache, "test-model", "hello", "context-request", "")
				result, finished := make(chan error, 1), make(chan struct{})
				go func() {
					defer close(finished)
					result <- operation.call(router, ctx, pods)
				}()
				t.Cleanup(func() {
					cancel()
					close(release)
					<-finished
					server.Close()
					_ = tok.(interface{ Close() error }).Close()
					ctx.Delete()
				})

				select {
				case <-arrived:
				case <-time.After(5 * time.Second):
					t.Fatal("tokenizer request did not arrive")
				}
				// Cancel only after the real transport has issued its request. No
				// tokenizer timeout or retry delay is used to order this test.
				cancel()
				select {
				case err := <-result:
					assert.ErrorIs(t, err, context.Canceled)
				case <-time.After(time.Second):
					t.Error("routing stayed blocked after the parent request was canceled")
				}
				select {
				case <-canceled:
				case <-time.After(time.Second):
					t.Error("remote tokenizer did not observe request cancellation")
				}
				assert.EqualValues(t, 1, calls.Load(), "cancellation must not trigger another remote attempt")
			})
		}
	}
}

func TestPrefixCacheRemoteTokenizationAlreadyDone(t *testing.T) {
	for _, kvSync := range []bool{false, true} {
		for _, operation := range prefixContextOperations {
			for _, deadline := range []bool{false, true} {
				t.Run(operation.name+"/"+map[bool]string{false: "local-index", true: "kv-sync"}[kvSync]+"/"+map[bool]string{false: "canceled", true: "deadline"}[deadline], func(t *testing.T) {
					var calls atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						_, _ = io.WriteString(w, `{"tokens":[1,2],"count":2}`)
					}))
					defer server.Close()
					tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{Engine: "vllm", Endpoint: server.URL})
					require.NoError(t, err)
					defer func() { _ = tok.(interface{ Close() error }).Close() }()
					router, pods := newPrefixContextRouter(t, tok, kvSync)
					parent, cancel := context.WithCancel(context.Background())
					cancel()
					if deadline {
						parent, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
						defer cancel()
					}
					ctx := types.NewRoutingContext(parent, RouterPrefixCache, "test-model", "hello", "context-request", "")
					defer ctx.Delete()
					assert.ErrorIs(t, operation.call(router, ctx, pods), parent.Err())
					assert.Zero(t, calls.Load(), "a finished request must not start remote tokenization")
				})
			}
		}
	}
}

func TestPrefixCacheRemoteTokenizationPreservesOptions(t *testing.T) {
	for _, specialTokens := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-special-tokens", true: "special-tokens"}[specialTokens], func(t *testing.T) {
			requests := make(chan map[string]any, 6)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				requests <- body
				_, _ = io.WriteString(w, `{"tokens":[1,2],"count":2}`)
			}))
			defer server.Close()
			tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
				Engine: "vllm", Endpoint: server.URL, Model: "test-model", AddSpecialTokens: specialTokens,
			})
			require.NoError(t, err)
			defer func() { _ = tok.(interface{ Close() error }).Close() }()
			for _, kvSync := range []bool{false, true} {
				router, pods := newPrefixContextRouter(t, tok, kvSync)
				for _, operation := range prefixContextOperations {
					ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello", "context-request", "")
					err := operation.call(router, ctx, pods)
					ctx.Delete()
					require.NoError(t, err)
					var body map[string]any
					select {
					case body = <-requests:
					case <-time.After(time.Second):
						t.Fatal("successful tokenization did not dispatch a request")
					}
					assert.Equal(t, specialTokens, body["add_special_tokens"])
					assert.Equal(t, "hello", body["prompt"])
					assert.Equal(t, "test-model", body["model"])
				}
			}
		})
	}
}

type prefixChatTokenizer struct {
	chatErr   error
	textErr   error
	chatCtx   context.Context // the context of the last chat tokenization
	cancel    context.CancelFunc
	textCalls int
	chatCalls int
}

func (t *prefixChatTokenizer) TokenizeInputText(string) ([]byte, error) {
	t.textCalls++
	if t.cancel != nil {
		t.cancel()
	}
	if t.textErr != nil {
		return nil, t.textErr
	}
	return tokenizer.IntToByteArray([]int{1, 2}), nil
}

func (t *prefixChatTokenizer) TokenizeWithOptions(ctx context.Context, input tokenizer.TokenizeInput) (*tokenizer.TokenizeResult, error) {
	if input.Type == tokenizer.CompletionInput {
		// A completions prompt is tokenized as text.
		if _, err := t.TokenizeInputText(""); err != nil {
			return nil, err
		}
		return &tokenizer.TokenizeResult{Tokens: []int{1, 2}}, nil
	}
	t.chatCalls++
	t.chatCtx = ctx
	if t.cancel != nil {
		t.cancel()
	}
	if t.chatErr != nil {
		return nil, t.chatErr
	}
	return &tokenizer.TokenizeResult{Tokens: []int{1, 2}}, nil
}

func (t *prefixChatTokenizer) Detokenize(context.Context, []int) (string, error) {
	return "", nil
}

// engineTokenizer lets a plain-text tokenizer stand in for the engine's remote tokenizer.
// KV-sync routing skips prefix matching for any other tokenizer, because only the engine's
// tokens match the blocks it reports. It is meant for plain-text prompts: a chat request
// reaching it is an error.
type engineTokenizer struct{ tokenizer.Tokenizer }

func (engineTokenizer) TokenizeWithOptions(context.Context, tokenizer.TokenizeInput) (*tokenizer.TokenizeResult, error) {
	return nil, errors.New("engineTokenizer does not apply chat templates")
}

func (engineTokenizer) Detokenize(context.Context, []int) (string, error) {
	return "", errors.New("engineTokenizer does not detokenize")
}

func TestPrefixCacheChatTokenizeHonorsParentContext(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chatErr    error
		cancel     bool
		wantText   int
		wantCancel bool
	}{
		{"success", nil, false, 0, false},
		{"ordinary-error", errors.New("unsupported chat template"), false, 0, false},
		{"independent-timeout", context.DeadlineExceeded, false, 0, false},
		{"parent-canceled", context.Canceled, true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			tok := &prefixChatTokenizer{chatErr: tc.chatErr}
			if tc.cancel {
				tok.cancel = cancel
			}
			router, pods := newPrefixContextRouter(t, tok, true)
			ctx := types.NewRoutingContext(parent, RouterPrefixCache, "test-model", "hello", "chat-context-request", "")
			defer ctx.Delete()
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)
			_, err := router.Route(ctx, pods)
			if tc.wantCancel {
				assert.ErrorIs(t, err, context.Canceled)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, 1, tok.chatCalls)
			assert.Equal(t, tc.wantText, tok.textCalls)
		})
	}
}

// A local tokenizer implements only the original interface. A zero Context in a
// legacy RoutingContext must retain its existing text-tokenization behavior. KV-sync
// routing only tokenizes with the engine's tokenizer, so it gets one that has no
// context-aware method either.
func TestPrefixCacheLocalTokenizationCompatibility(t *testing.T) {
	for _, kvSync := range []bool{false, true} {
		var tok = tokenizer.NewCharacterTokenizer()
		if kvSync {
			tok = engineTokenizer{tok}
		}
		router, pods := newPrefixContextRouter(t, tok, kvSync)
		for _, operation := range prefixContextOperations {
			for _, noContext := range []bool{false, true} {
				ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "test-model", "hello", "local-context-request", "")
				if noContext {
					ctx.Context = nil
				}
				assert.NoError(t, operation.call(router, ctx, pods))
				ctx.Delete()
			}
		}
	}
}

// Both modes count a request whose body gave no prompt text, so a request shape the prompt-text
// rules miss is visible whichever index the router uses.
func TestPrefixCacheTokenizeCountsEmptyPromptText(t *testing.T) {
	require.NoError(t, initializePrefixCacheMetrics())
	metrics := getPrefixCacheMetrics()
	require.NotNil(t, metrics)
	for _, kvSync := range []bool{false, true} {
		mode := "local-index"
		if kvSync {
			mode = "kv-sync"
		}
		t.Run(mode, func(t *testing.T) {
			r, pods := newPrefixContextRouter(t, tokenizer.NewCharacterTokenizer(), kvSync)
			model := "empty-prompt-" + mode
			counter := metrics.prefixCacheRoutingTextFallbacks.WithLabelValues(model, routingFallbackEmptyText)
			before := testutil.ToFloat64(counter)

			ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, model, "", "empty-prompt", "")
			ctx.ReqPath = "/v1/completions"
			ctx.ReqBody = []byte(`{"model":"` + model + `","max_tokens":5}`)
			if kvSync {
				_, _ = r.kvSyncRouter.tokenize(ctx, pods)
			} else {
				_, _ = r.tokenize(ctx, pods)
			}
			assert.Equal(t, before+1, testutil.ToFloat64(counter))

			// A request with prompt text is not counted.
			ctx = types.NewRoutingContext(context.Background(), RouterPrefixCache, model, "hello", "with-prompt", "")
			ctx.ReqPath = "/v1/completions"
			ctx.ReqBody = []byte(`{"model":"` + model + `","prompt":"hello"}`)
			if kvSync {
				_, _ = r.kvSyncRouter.tokenize(ctx, pods)
			} else {
				_, _ = r.tokenize(ctx, pods)
			}
			assert.Equal(t, before+1, testutil.ToFloat64(counter))

			// A multipart upload has no JSON prompt text, and that is not a missed shape.
			ctx = types.NewRoutingContext(context.Background(), RouterPrefixCache, model, "", "multipart", "")
			ctx.ReqPath = "/v1/audio/transcriptions"
			ctx.ReqBody = []byte("--boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\n" + model + "\r\n--boundary--\r\n")
			if kvSync {
				_, _ = r.kvSyncRouter.tokenize(ctx, pods)
			} else {
				_, _ = r.tokenize(ctx, pods)
			}
			assert.Equal(t, before+1, testutil.ToFloat64(counter))
		})
	}
}
