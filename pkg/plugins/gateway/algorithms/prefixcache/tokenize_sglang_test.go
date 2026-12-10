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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
	// Omitted so SGLang renders the messages as for a chat completion, and
	// fields its tokenize request does not define are not sent.
	for _, key := range []string{"add_generation_prompt", "add_special_tokens", "chat_template", "mm_processor_kwargs", "return_token_strs", "documents"} {
		assert.NotContains(t, call.body, key)
	}
}

// vLLM's /tokenize renders the request's tools whatever tool_choice is, as its
// chat completions do by default; it takes the chat template fields and, from
// v0.35.0, reasoning_effort, which gpt-oss renders in its system header, and the
// documents RAG templates render.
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
	for _, key := range []string{"tool_choice", "response_format"} {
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

// The kwargs objects are forwarded byte for byte, so integers above 2^53 keep
// their value, and continue_final_message reaches vLLM as the request set it.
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
	assert.NotContains(t, call.body, "mm_processor_kwargs", "a non-object value is not forwarded")
	assert.NotContains(t, call.body, "documents", "a non-array value is not forwarded")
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
