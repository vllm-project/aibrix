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

func TestVLLMAdapterPrepareChatTokenizeRequestTools(t *testing.T) {
	adapter := newVLLMAdapter("m")
	const messages = `"messages":[{"role":"user","content":"hi"}]`

	t.Run("tools forwarded verbatim", func(t *testing.T) {
		tools := `[{"type":"function","function":{"name":"f","description":"a < b"}}]`
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{`+messages+`,"tools":`+tools+`}`)})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.Equal(t, tools, string(got["tools"]))
	})

	t.Run("no tools key without tools", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{`+messages+`}`)})
		require.NoError(t, err)
		assert.NotContains(t, marshalRequest(t, req), "tools")
	})

	t.Run("messages forwarded verbatim", func(t *testing.T) {
		rawMsgs := `[{"role":"assistant","content":null,"reasoning_content":"think","tool_calls":[{"id":"1"}]}]`
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{"messages":`+rawMsgs+`}`)})
		require.NoError(t, err)
		assert.Equal(t, rawMsgs, string(marshalRequest(t, req)["messages"]))
	})

	t.Run("chat template fields forwarded when set", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{`+messages+`,`+
			`"model":"client-model","temperature":0.2,"max_tokens":5,`+
			`"add_special_tokens":true,"add_generation_prompt":false,"continue_final_message":true,`+
			`"chat_template":"{{ messages }}","chat_template_kwargs":{"enable_thinking":false},`+
			`"mm_processor_kwargs":{"max_pixels":1024},`+
			// gpt-oss renders it in its system header.
			`"reasoning_effort":"high",`+
			// RAG templates render them.
			`"documents":[{"title":"runbook","text":"restart the pod"}],`+
			// The Mistral and Kimi-K3 renderers render it.
			`"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}},`+
			// Sets how many placeholder tokens video expands to.
			`"media_io_kwargs":{"video":{"num_frames":8}},`+
			// The Kimi-K3 and Inkling renderers render them on chat completions.
			`"tool_choice":"required","parallel_tool_calls":false,`+
			// SGLang's fields, which vLLM's tokenize request does not take.
			`"thinking":{"type":"enabled"},"reasoning":{"effort":"low"},"task":"domain"}`)})
		require.NoError(t, err)
		got := marshalRequest(t, req)
		assert.Equal(t, `"m"`, string(got["model"]), "the served model, not the client's")
		assert.Equal(t, `true`, string(got["add_special_tokens"]))
		assert.Equal(t, `false`, string(got["add_generation_prompt"]))
		assert.Equal(t, `true`, string(got["continue_final_message"]))
		assert.Equal(t, `"{{ messages }}"`, string(got["chat_template"]))
		assert.Equal(t, `{"enable_thinking":false}`, string(got["chat_template_kwargs"]))
		assert.Equal(t, `{"max_pixels":1024}`, string(got["mm_processor_kwargs"]))
		assert.Equal(t, `"high"`, string(got["reasoning_effort"]))
		assert.Equal(t, `[{"title":"runbook","text":"restart the pod"}]`, string(got["documents"]))
		assert.Equal(t, `{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}}`, string(got["response_format"]))
		assert.Equal(t, `{"video":{"num_frames":8}}`, string(got["media_io_kwargs"]))
		assert.Equal(t, `"required"`, string(got["tool_choice"]))
		assert.Equal(t, `false`, string(got["parallel_tool_calls"]))
		// Sampling fields and SGLang's fields.
		for _, key := range []string{"temperature", "max_tokens", "thinking", "reasoning", "task"} {
			assert.NotContains(t, got, key)
		}
	})

	t.Run("chat template fields omitted when unset", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: ChatInput, Fields: fieldsOf(t, `{`+messages+`}`)})
		require.NoError(t, err)
		assert.JSONEq(t, `{"model":"m",`+messages+`}`, mustJSON(t, marshalRequest(t, req)))
	})
}

func TestVLLMAdapterPrepareCompletionTokenizeRequest(t *testing.T) {
	adapter := newVLLMAdapter("m")

	t.Run("request fields forwarded verbatim", func(t *testing.T) {
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: CompletionInput,
			Fields: fieldsOf(t, `{"model":"client-model","prompt":"Hello\nworld","add_special_tokens":false,"max_tokens":5,"suffix":"x"}`)})
		require.NoError(t, err)
		body, ok := req.(json.RawMessage)
		require.True(t, ok, "a body built from request fields is sent as is")
		assert.Equal(t, `{"model":"m","prompt":"Hello\nworld","add_special_tokens":false}`, string(body))
	})

	t.Run("gateway text", func(t *testing.T) {
		addSpecialTokens := true
		req, err := adapter.PrepareTokenizeRequest(TokenizeInput{Type: CompletionInput, Text: "hi", AddSpecialTokens: &addSpecialTokens})
		require.NoError(t, err)
		assert.JSONEq(t, `{"model":"m","prompt":"hi","add_special_tokens":true}`, mustJSON(t, marshalRequest(t, req)))
	})
}
