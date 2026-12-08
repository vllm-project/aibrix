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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

func TestFilterToolsByToolChoice(t *testing.T) {
	toolF := json.RawMessage(`{"type":"function","function":{"name":"f","description":"first"}}`)
	toolG := json.RawMessage(`{"type":"function","function":{"name":"g","description":"second"}}`)
	both, err := json.Marshal([]json.RawMessage{toolF, toolG})
	require.NoError(t, err)

	assert.Nil(t, filterToolsByToolChoice(both, json.RawMessage(`"none"`)))
	assert.Nil(t, filterToolsByToolChoice(both, json.RawMessage(`{"type":"none"}`)))

	got := filterToolsByToolChoice(both, json.RawMessage(`{"type":"function","function":{"name":"g"}}`))
	assert.JSONEq(t, `[{"type":"function","function":{"name":"g","description":"second"}}]`, string(got))

	got = filterToolsByToolChoice(both, json.RawMessage(`{"type":"tool","name":"g"}`))
	assert.JSONEq(t, `[{"type":"function","function":{"name":"g","description":"second"}}]`, string(got))

	assert.Nil(t, filterToolsByToolChoice(both, json.RawMessage(`{"type":"function","function":{"name":"missing"}}`)))
	assert.JSONEq(t, string(both), string(filterToolsByToolChoice(both, json.RawMessage(`"auto"`))))
	assert.JSONEq(t, string(both), string(filterToolsByToolChoice(both, json.RawMessage(`"required"`))))
	assert.JSONEq(t, string(both), string(filterToolsByToolChoice(both, nil)))
}

func TestTokenizeChatRequest_SGLangToolChoiceFiltersTools(t *testing.T) {
	cases := []struct {
		name       string
		engine     string
		toolChoice string
		wantTools  string // empty means tools key absent / nil
	}{
		{name: "sglang_none", engine: "sglang", toolChoice: `"none"`, wantTools: ""},
		{name: "sglang_named", engine: "sglang", toolChoice: `{"type":"function","function":{"name":"g"}}`,
			wantTools: `[{"type":"function","function":{"name":"g","description":"second"}}]`},
		{name: "vllm_keeps_all", engine: "vllm", toolChoice: `"none"`,
			wantTools: `[{"type":"function","function":{"name":"f","description":"first"}},{"type":"function","function":{"name":"g","description":"second"}}]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captured := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				captured <- body
				_ = json.NewEncoder(w).Encode(map[string]any{"tokens": []int{1, 2, 3}, "count": 3})
			}))
			t.Cleanup(server.Close)

			tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
				Engine: "vllm", Endpoint: server.URL, Model: "test-model", Timeout: time.Second,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })

			router, _ := newPrefixContextRouter(t, tok, true)
			ctx := newChatRoutingContext(t)
			ctx.Engine = tc.engine
			ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"A"}],` +
				`"tools":[{"type":"function","function":{"name":"f","description":"first"}},` +
				`{"type":"function","function":{"name":"g","description":"second"}}],` +
				`"tool_choice":` + tc.toolChoice + `}`)

			tokens := router.kvSyncRouter.tokenizeChatRequest(ctx, tok)
			require.NotNil(t, tokens)

			var body []byte
			select {
			case body = <-captured:
			case <-time.After(time.Second):
				t.Fatal("no tokenizer HTTP request recorded")
			}
			var got struct {
				Tools json.RawMessage `json:"tools"`
			}
			require.NoError(t, json.Unmarshal(body, &got))
			if tc.wantTools == "" {
				assert.True(t, len(bytesTrimSpaceNil(got.Tools)) == 0, "tools must be omitted for tool_choice none, got %s", got.Tools)
			} else {
				assert.JSONEq(t, tc.wantTools, string(got.Tools))
			}
		})
	}
}

func TestTokenizeChatRequest_ForwardsChatTemplateFields(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		captured <- body
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": []int{7, 8}, "count": 2})
	}))
	t.Cleanup(server.Close)

	tok, err := tokenizer.NewRemoteTokenizer(tokenizer.RemoteTokenizerConfig{
		Engine: "vllm", Endpoint: server.URL, Model: "test-model", Timeout: time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tok.(interface{ Close() error }).Close() })

	router, _ := newPrefixContextRouter(t, tok, true)
	ctx := newChatRoutingContext(t)
	ctx.ReqBody = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],` +
		`"chat_template":"{{ messages }}","chat_template_kwargs":{"enable_thinking":false},` +
		`"mm_processor_kwargs":{"max_pixels":1024}}`)

	require.NotNil(t, router.kvSyncRouter.tokenizeChatRequest(ctx, tok))

	var body []byte
	select {
	case body = <-captured:
	case <-time.After(time.Second):
		t.Fatal("no tokenizer HTTP request recorded")
	}
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &got))
	assert.JSONEq(t, `"{{ messages }}"`, string(got["chat_template"]))
	assert.JSONEq(t, `{"enable_thinking":false}`, string(got["chat_template_kwargs"]))
	assert.JSONEq(t, `{"max_pixels":1024}`, string(got["mm_processor_kwargs"]))
}

func bytesTrimSpaceNil(b []byte) []byte {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return b
}
