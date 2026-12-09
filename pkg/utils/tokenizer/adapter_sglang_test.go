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

func marshalRequest(t *testing.T, req interface{}) map[string]json.RawMessage {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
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
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: CompletionInput, Text: "hi", AddSpecialTokens: true})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.JSONEq(t, `{"model":"m","prompt":"hi","add_special_tokens":true}`, mustJSON(t, got))
	})

	t.Run("chat", func(t *testing.T) {
		continueFinal := true
		addGenerationPrompt := true
		tmpl := "{{ messages }}"
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{
			Type:                 ChatInput,
			Messages:             json.RawMessage(`[{"role":"user","content":"hi"}]`),
			Tools:                json.RawMessage(`[{"type":"function","function":{"name":"f"}}]`),
			ToolChoice:           json.RawMessage(`"none"`),
			ReasoningEffort:      json.RawMessage(`"high"`),
			ResponseFormat:       json.RawMessage(`{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}}`),
			ContinueFinalMessage: &continueFinal,
			ChatTemplateKwargs:   json.RawMessage(`{"enable_thinking":false}`),
			AddSpecialTokens:     true,
			AddGenerationPrompt:  &addGenerationPrompt,
			ReturnTokenStrings:   true,
			ChatTemplate:         &tmpl,
			MMProcessorKwargs:    json.RawMessage(`{"max_pixels":1}`),
		})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.JSONEq(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],`+
			`"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"none",`+
			`"reasoning_effort":"high",`+
			`"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}},`+
			`"continue_final_message":true,`+
			`"chat_template_kwargs":{"enable_thinking":false}}`, mustJSON(t, got))
	})

	t.Run("chat omits unset fields", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{
			Type:     ChatInput,
			Messages: json.RawMessage(`[{"role":"user","content":"hi"}]`),
		})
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
