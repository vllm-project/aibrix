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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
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
