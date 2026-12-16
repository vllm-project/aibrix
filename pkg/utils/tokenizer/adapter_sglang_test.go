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

package tokenizer

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// marshalRequest returns the fields of the body the HTTP client sends for req: a
// json.RawMessage as is, anything else marshaled.
func marshalRequest(t *testing.T, req interface{}) map[string]json.RawMessage {
	t.Helper()
	body, ok := req.(json.RawMessage)
	if !ok {
		var err error
		body, err = json.Marshal(req)
		require.NoError(t, err)
	}
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &got))
	return got
}

func TestSGLangAdapterCapabilities(t *testing.T) {
	adapter := newSGLangAdapter("m")
	assert.Equal(t, "/tokenize", adapter.GetTokenizePath())
	assert.True(t, adapter.SupportsTokenization())
	assert.True(t, adapter.SupportsChat())
	assert.False(t, adapter.SupportsDetokenization())
}

func TestSGLangAdapterPrepareTokenizeRequest(t *testing.T) {
	adapter := newSGLangAdapter("m")

	t.Run("completion", func(t *testing.T) {
		addSpecialTokens := true
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: CompletionInput, Text: "hi", AddSpecialTokens: &addSpecialTokens})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.JSONEq(t, `{"model":"m","prompt":"hi","add_special_tokens":true}`, mustJSON(t, got))
	})

	t.Run("completion request fields forwarded verbatim", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: CompletionInput,
			Fields: fieldsOf(t, `{"model":"client-model","prompt":"hi","add_special_tokens":false,"max_tokens":5}`)})
		require.NoError(t, err)
		body, ok := req.(json.RawMessage)
		require.True(t, ok, "a body built from request fields is sent as is")
		assert.Equal(t, `{"model":"m","prompt":"hi","add_special_tokens":false}`, string(body))
	})

	t.Run("chat", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{`+
			`"model":"client-model","temperature":0.2,`+
			`"messages":[{"role":"user","content":"hi"}],`+
			`"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"none",`+
			`"reasoning_effort":"high",`+
			`"thinking":{"type":"adaptive","effort":"high"},"reasoning":{"effort":"low","enabled":true},`+
			`"task":"domain",`+
			`"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}},`+
			`"continue_final_message":true,`+
			`"chat_template_kwargs":{"enable_thinking":false},`+
			// Sent with messages, these make SGLang render them as given.
			`"add_special_tokens":true,"add_generation_prompt":true,`+
			// vLLM's fields, which SGLang's chat render does not read.
			`"chat_template":"{{ messages }}","mm_processor_kwargs":{"max_pixels":1},`+
			`"media_io_kwargs":{"video":{"num_frames":8}},`+
			`"documents":[{"title":"runbook","text":"restart the pod"}]}`)})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.JSONEq(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],`+
			`"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"none",`+
			`"reasoning_effort":"high",`+
			`"thinking":{"type":"adaptive","effort":"high"},"reasoning":{"effort":"low","enabled":true},`+
			`"task":"domain",`+
			`"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}},`+
			`"continue_final_message":true,`+
			`"chat_template_kwargs":{"enable_thinking":false}}`, mustJSON(t, got))
	})

	t.Run("chat omits unset fields", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput,
			Fields: fieldsOf(t, `{"messages":[{"role":"user","content":"hi"}]}`)})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.JSONEq(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, mustJSON(t, got))
	})
}

func TestSGLangAdapterParseTokenizeResponse(t *testing.T) {
	result, err := newSGLangAdapter("m").ParseTokenizeResponse([]byte(`{"tokens":[1,2],"count":2,"max_model_len":4096}`))
	require.NoError(t, err)
	assert.Equal(t, &TokenizeResult{Tokens: []int{1, 2}, Count: 2, MaxModelLen: 4096}, result)
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
