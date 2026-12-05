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
	"context"
	"encoding/json"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/openai/openai-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

func Test_ValidateRequestBody(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string
		requestBody []byte
		model       string
		messages    string
		stream      bool
		user        utils.User
		statusCode  envoyTypePb.StatusCode
	}{
		{
			// Unknown paths return 501 Not Implemented. Previously the outer JSON unmarshal
			// ran before the switch and accidentally returned 400 for empty bodies; now the
			// switch default correctly returns 501.
			message:     "unknown path",
			requestPath: "/v1/unknown",
			statusCode:  envoyTypePb.StatusCode_NotImplemented,
		},
		{
			// Image edits upload files, so a JSON body is a client error rather than an
			// unknown path.
			message:     "/v1/images/edits rejects a JSON body",
			requestPath: PathImagesEdits,
			requestBody: []byte(`{"model":"qwen-image-edit","prompt":"add a hat"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/completions string prompt",
			requestPath: PathCompletions,
			requestBody: []byte(`{"model":"llama2-7b","prompt":"hello"}`),
			model:       "llama2-7b",
			messages:    "hello",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions string array prompt",
			requestPath: PathCompletions,
			requestBody: []byte(`{"model":"llama2-7b","prompt":["hello","world"]}`),
			model:       "llama2-7b",
			messages:    "hello world",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions string array prompt with whitespace",
			requestPath: PathCompletions,
			requestBody: []byte(`{"model":"llama2-7b","prompt":[  "hello","world"]}`),
			model:       "llama2-7b",
			messages:    "hello world",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions token ID prompt",
			requestPath: PathCompletions,
			requestBody: []byte(`{"model":"llama2-7b","prompt":[1,2,3]}`),
			model:       "llama2-7b",
			messages:    "[1,2,3]",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions token ID array prompt",
			requestPath: PathCompletions,
			requestBody: []byte(`{"model":"llama2-7b","prompt":[[1,2],[3]],"stream":true}`),
			model:       "llama2-7b",
			messages:    "[[1,2],[3]]",
			stream:      true,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions json unmarhsal error",
			requestPath: "/v1/chat/completions",
			requestBody: []byte("bad_request"),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions json unmarhsal ChatCompletionsNewParams",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": 1}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions json unmarhsal no messages",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions json unmarhsal valid messages",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions json unmarhsal invalid messages with complex content",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": {"type": "text", "text": "say this is test", "complex": make(chan int)}}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions json unmarhsal valid messages with complex content",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": [{"type": "text", "text": "say this is test"}, {"type": "text", "text": "say this is test"}]}]}`),
			model:       "llama2-7b",
			// parseChatMessages writes raw JSON bytes directly, preserving the original field order from the request.
			messages:   "this is system [{\"type\": \"text\", \"text\": \"say this is test\"}, {\"type\": \"text\", \"text\": \"say this is test\"}]",
			statusCode: envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions assistant tool_calls with null content",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "hi"},{"role": "assistant", "content": null, "tool_calls": [{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}}]}]}`),
			model:       "llama2-7b",
			// A null content adds nothing; the tool calls are written as raw JSON.
			messages:   "hi [{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":\"{\\\"x\\\":1}\"}}]",
			statusCode: envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions assistant tool_calls after string content",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "assistant", "content": "calling f", "tool_calls": [{"id":"c1"}]},{"role": "tool", "content": "done"}]}`),
			model:       "llama2-7b",
			messages:    "calling f [{\"id\":\"c1\"}] done",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions null content and empty tool_calls add nothing",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "hi"},{"role": "assistant", "content": null, "tool_calls": []},{"role": "assistant", "content": null, "tool_calls": null}]}`),
			model:       "llama2-7b",
			// Each message keeps its separator, as an empty string content does.
			messages:   "hi  ",
			statusCode: envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions deprecated assistant function_call",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "hi"},{"role": "assistant", "content": null, "function_call": {"name":"f","arguments":"{}"}}]}`),
			model:       "llama2-7b",
			messages:    "hi {\"name\":\"f\",\"arguments\":\"{}\"}",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions tool_calls win over function_call, null function_call adds nothing",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "assistant", "content": "a", "tool_calls": [{"id":"c1"}], "function_call": {"name":"f"}},{"role": "assistant", "content": "b", "function_call": null}]}`),
			model:       "llama2-7b",
			messages:    "a [{\"id\":\"c1\"}] b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions empty tool_calls with inner whitespace adds nothing",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "hi"},{"role": "assistant", "content": "ok", "tool_calls": [ ]}]}`),
			model:       "llama2-7b",
			messages:    "hi ok",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions json unmarhsal valid messages with stop string param",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}], "stop": "stop"}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions json unmarhsal valid messages with stop array param",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}], "stop": ["stop"]}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions json unmarshal invalid stream bool",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": "true", "messages": [{"role": "system", "content": "this is system"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions json unmarshal stream options is null",
			requestPath: "/v1/chat/completions",
			user:        utils.User{Tpm: 1},
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "messages": [{"role": "system", "content": "this is system"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions stream_options.include_usage == false with user.TPM >= 1 is NOT OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": false},  "messages": [{"role": "system", "content": "this is system"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions stream_options.include_usage == false with user.TPM == 0 is OK",
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": false},  "messages": [{"role": "system", "content": "this is system"}]}`),
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions valid request body",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/chat/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": true}, "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			stream:      true,
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// HTTP/2 :path carries the query string (RFC 7540); before validateRequestBody
			// stripped it here, this fell through to the "unknown request path" default and
			// returned 501 instead of being parsed as a chat completion.
			message:     "/v1/chat/completions?beta=true query string does not break path matching",
			requestPath: "/v1/chat/completions?beta=true",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions stream without stream_options with user.TPM >= 1 is NOT OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "prompt": "say this is test"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/completions stream_options.include_usage == false with user.TPM >= 1 is NOT OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": false}, "prompt": "say this is test"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/completions stream_options.include_usage == true with user.TPM >= 1 is OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": true}, "prompt": "say this is test"}`),
			stream:      true,
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions stream without stream_options with user.TPM == 0 is OK",
			requestPath: "/v1/completions",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "prompt": "say this is test"}`),
			stream:      true,
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/completions non-streamed request without stream_options with user.TPM >= 1 is OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/completions",
			requestBody: []byte(`{"model": "llama2-7b", "prompt": "say this is test"}`),
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// validateChatRequest's TPM guard compares requestPath against PathChatCompletions
			// exactly (see the "NOT OK" case above), so a 400 here also confirms
			// validateRequestBody passes the query-stripped path down to it, not the raw
			// "/v1/chat/completions?beta=true".
			message:     "/v1/chat/completions?beta=true stream_options.include_usage == false with user.TPM >= 1 is NOT OK",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/chat/completions?beta=true",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": false}, "messages": [{"role": "system", "content": "this is system"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/tokenize prompt form",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b", "prompt": "say this is test"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/tokenize messages form applies no chat template at the gateway",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}], "add_generation_prompt": true}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/tokenize with neither prompt nor messages is left to the engine",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b"}`),
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/tokenize non-string prompt is forwarded, not rejected",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b", "prompt": [1, 2, 3]}`),
			model:       "llama2-7b",
			messages:    "[1, 2, 3]",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/tokenize missing model",
			requestPath: "/tokenize",
			requestBody: []byte(`{"prompt": "say this is test"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/tokenize invalid json",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b", "prompt":`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/pooling string input",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling array input stays raw for routing, like tokenize",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": ["say this is test", "and again"]}`),
			model:       "llama2-7b",
			messages:    `["say this is test", "and again"]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling pre-tokenized input is forwarded, not rejected",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": [1, 2, 3]}`),
			model:       "llama2-7b",
			messages:    "[1, 2, 3]",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling with no input is left to the engine",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b"}`),
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling messages form (chat pooling) routes on the messages",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling input takes precedence over messages, like vLLM's union order",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "messages": [{"role": "user", "content": "ignored"}]}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling input wins over a stray prompt, which vLLM ignores",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "prompt": "wrong text", "input": "say this is test"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling non-array messages does not reject a valid input",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "messages": "nope"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling encoding_format bytes is rejected at the edge",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "encoding_format": "bytes"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/pooling encoding_format bytes_only is rejected at the edge",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "encoding_format": "bytes_only"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/pooling encoding_format float is accepted",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "encoding_format": "float"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/tokenize ignores a stray input field",
			requestPath: "/tokenize",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test"}`),
			model:       "llama2-7b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling stream false is accepted",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "stream": false}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/pooling stream true is rejected",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test", "stream": true}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/pooling missing model",
			requestPath: "/pooling",
			requestBody: []byte(`{"input": "say this is test"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/pooling invalid json",
			requestPath: "/pooling",
			requestBody: []byte(`{"model": "llama2-7b", "input":`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/messages valid request body (same as chat completions)",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/messages",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": true}, "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			stream:      true,
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// HTTP/2 :path carries the query string (RFC 7540), so /v1/messages?beta=true must
			// still match PathMessages, not fall through to the "unknown request path" default
			// case. stream_options.include_usage is deliberately false with Tpm: 1: that
			// combination is a 400 on /v1/chat/completions (see the case above), so passing here
			// also confirms the query string didn't make this get treated as chat completions.
			message:     "/v1/messages?beta=true query string does not break path matching",
			user:        utils.User{Tpm: 1},
			requestPath: "/v1/messages?beta=true",
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "stream_options": {"include_usage": false}, "messages": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			stream:      true,
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/messages/count_tokens valid request body",
			requestPath: "/v1/messages/count_tokens",
			requestBody: []byte(`{"model": "llama2-7b", "system": "this is system", "messages": [{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/messages/count_tokens?beta=true",
			requestPath: "/v1/messages/count_tokens?beta=true",
			requestBody: []byte(`{"model": "llama2-7b", "messages": [{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/messages/count_tokens invalid json",
			requestPath: "/v1/messages/count_tokens",
			requestBody: []byte(`{"model": "llama2-7b", "messages":`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		model, messages, _, stream, errRes := validateRequestBody("1", tt.requestPath, tt.requestBody, tt.user, nil)

		if tt.statusCode == 200 {
			assert.Equal(t, (*extProcPb.ProcessingResponse)(nil), errRes, tt.message)
		}
		if tt.statusCode != 200 {
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().Status.Code, tt.message)
		}

		if tt.model != "" {
			assert.Equal(t, tt.model, model, tt.message, tt.message)
		}
		if tt.messages != "" {
			assert.Equal(t, tt.messages, messages, tt.message, tt.message)
		}
		if tt.stream {
			assert.Equal(t, tt.stream, stream, tt.message, tt.message)
		}
	}
}

func Test_ValidateRequestBody_Embeddings(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string
		requestBody []byte
		model       string
		messages    string
		stream      bool
		user        utils.User
		statusCode  envoyTypePb.StatusCode
	}{
		// Valid embeddings requests
		{
			message:     "/v1/embeddings valid string input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world"}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings valid array of strings input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": ["Hello", "world", "test"]}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings valid token array input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": [1, 2, 3, 4, 5]}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings valid multiple token arrays input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": [[1, 2, 3], [4, 5, 6], [7, 8, 9]]}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings with stream false",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world", "stream": false}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},

		// JSON unmarshaling errors
		{
			message:     "/v1/embeddings json unmarshal error - malformed JSON",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world"`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		// [bug in openai-go library for unmarshal
		// {
		// 	message:     "/v1/embeddings json unmarshal error - invalid field types",
		// 	requestPath: "/v1/embeddings",
		// 	requestBody: []byte(`{"model": 123, "input": "Hello world"}`),
		// 	statusCode:  envoyTypePb.StatusCode_BadRequest,
		// },
		{
			message:     "/v1/embeddings json unmarshal error - unquoted keys",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{model: "text-embedding-ada-002", input: "Hello world"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings json unmarshal error - trailing comma",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world",}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},

		// Input validation errors
		{
			message:     "/v1/embeddings empty string input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": ""}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings empty array input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": []}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings array with empty string",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": ["Hello", "", "world"]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings empty token array",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": [[]]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		// Long inputs are not rejected here: the gateway cannot measure them in
		// the target model's tokens, so the backend decides. This holds whether
		// or not the client asked the backend to truncate, and the three cases
		// below must not collapse into an identical gateway-side 400.
		{
			message:     "/v1/embeddings long string is forwarded, no truncate_prompt_tokens",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "` + strings.Repeat("word ", 9000) + `"}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings long string is forwarded with truncate_prompt_tokens -1",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "truncate_prompt_tokens": -1, "input": "` + strings.Repeat("word ", 9000) + `"}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings long string is forwarded with explicit truncate_prompt_tokens",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "truncate_prompt_tokens": 400, "input": "` + strings.Repeat("word ", 9000) + `"}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},

		// Stream validation errors
		{
			message:     "/v1/embeddings with stream true - should fail",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world", "stream": true}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings with invalid stream value",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world", "stream": "invalid"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},

		// Edge cases
		{
			message:     "/v1/embeddings minimal valid request",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "a"}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings with additional valid fields",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "text-embedding-ada-002", "input": "Hello world", "encoding_format": "float", "dimensions": 1536}`),
			model:       "text-embedding-ada-002",
			messages:    "",
			stream:      false,
			statusCode:  envoyTypePb.StatusCode_OK,
		},

		// Multimodal content-parts input (e.g. image_url for vision-language embedding models)
		{
			message:     "/v1/embeddings multimodal image_url input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,aGVsbG8="}}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings multimodal text and image_url input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "text", "text": "a photo of pets"}, {"type": "image_url", "image_url": {"url": "data:image/png;base64,aGVsbG8="}}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings multimodal input with stream true - should fail",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,aGVsbG8="}}], "stream": true}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings multimodal input missing image_url",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "image_url"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings multimodal video_url input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "video_url", "video_url": {"url": "data:video/mp4;base64,aGVsbG8="}}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings multimodal input missing video_url",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "video_url"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/embeddings multimodal input unsupported content type",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"type": "audio_url"}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},

		// sglang's flat MultimodalEmbeddingInput shape (no "type" discriminator):
		// {"text": "..."} / {"image": "<data-uri>"} / {"video": "<data-uri>"}
		{
			message:     "/v1/embeddings flat image input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"image": "data:image/png;base64,aGVsbG8="}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings flat video input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"video": "data:video/mp4;base64,aGVsbG8="}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings flat text and image input",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{"text": "a photo of pets"}, {"image": "data:image/png;base64,aGVsbG8="}]}`),
			model:       "qwen3-vl-embedding-8b",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/embeddings flat input part with nothing set",
			requestPath: "/v1/embeddings",
			requestBody: []byte(`{"model": "qwen3-vl-embedding-8b", "input": [{}]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		model, messages, _, stream, errRes := validateRequestBody("test-request-id", tt.requestPath, tt.requestBody, tt.user, nil)
		t.Log(tt.message)
		if tt.statusCode == 200 {
			assert.Equal(t, (*extProcPb.ProcessingResponse)(nil), errRes, tt.message)
		}
		if tt.statusCode != 200 {
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().Status.Code, tt.message)
		}

		if tt.model != "" {
			assert.Equal(t, tt.model, model, tt.message)
		}
		if tt.messages != "" {
			assert.Equal(t, tt.messages, messages, tt.message)
		}
		if tt.stream {
			assert.Equal(t, tt.stream, stream, tt.message)
		}
	}
}

func Test_ValidateRequestBody_Rerank(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string
		requestBody []byte
		model       string
		messages    string
		stream      bool
		user        utils.User
		statusCode  envoyTypePb.StatusCode
	}{
		{
			message:     "/v1/rerank valid request",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"model": "bge-reranker-base", "query": "what is panda?", "documents": ["hi", "panda is a bear"]}`),
			model:       "bge-reranker-base",
			messages:    "what is panda? hi panda is a bear",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/rerank missing model",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"query": "what is panda?", "documents": ["hi", "panda is a bear"]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/rerank missing query",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"model": "bge-reranker-base", "documents": ["hi", "panda is a bear"]}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/rerank missing documents",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"model": "bge-reranker-base", "query": "what is panda?"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/rerank empty documents",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"model": "bge-reranker-base", "query": "what is panda?", "documents": []}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/rerank invalid json",
			requestPath: "/v1/rerank",
			requestBody: []byte(`{"model": "bge-reranker-base", "query": "what is panda?", "documents": ["hi", "panda is a bear"]`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		model, messages, _, stream, errRes := validateRequestBody("test-request-id", tt.requestPath, tt.requestBody, tt.user, nil)
		t.Log(tt.message)
		if tt.statusCode == 200 {
			assert.Equal(t, (*extProcPb.ProcessingResponse)(nil), errRes, tt.message)
		}
		if tt.statusCode != 200 {
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().Status.Code, tt.message)
		}

		if tt.model != "" {
			assert.Equal(t, tt.model, model, tt.message)
		}
		if tt.messages != "" {
			assert.Equal(t, tt.messages, messages, tt.message)
		}
		if tt.stream {
			assert.Equal(t, tt.stream, stream, tt.message)
		}
	}
}

func TestValidateEmbeddingInput(t *testing.T) {
	testCases := []struct {
		name        string
		input       openai.EmbeddingNewParams
		expectError bool
		errorMsg    string
	}{
		// String input tests
		{
			name: "valid single string input",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfString: openai.Opt("Hello world"),
				},
			},
			expectError: false,
		},
		{
			name: "empty string input",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfString: openai.Opt(""),
				},
			},
			expectError: true,
			errorMsg:    "input cannot be an empty string",
		},
		{
			// The gateway does not enforce a context length; the backend does,
			// with the addressed model's own tokenizer.
			name: "long string input is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfString: openai.Opt(strings.Repeat("word ", 9000)),
				},
			},
			expectError: false,
		},

		// Array of strings tests
		{
			name: "valid array of strings",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: []string{"Hello", "world", "test"},
				},
			},
			expectError: false,
		},
		{
			name: "empty array of strings",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: []string{},
				},
			},
			expectError: true,
			errorMsg:    "input array cannot be empty",
		},
		{
			name: "array of strings with empty string",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: []string{"Hello", "", "world"},
				},
			},
			expectError: true,
			errorMsg:    "input at index 1 cannot be an empty string",
		},
		{
			name: "array of strings with one long entry is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: []string{"Hello", strings.Repeat("word ", 9000)},
				},
			},
			expectError: false,
		},
		{
			name: "array of strings with a large total length is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: func() []string {
						largeString := strings.Repeat("word ", 9000)
						return []string{largeString, largeString, largeString}
					}(),
				},
			},
			expectError: false,
		},

		// Single token array tests
		{
			name: "valid single token array",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokens: []int64{1, 2, 3, 4, 5},
				},
			},
			expectError: false,
		},
		{
			name: "empty single token array",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokens: []int64{},
				},
			},
			expectError: true,
			errorMsg:    "token array cannot be empty",
		},
		{
			// A long pre-tokenized input is accepted, exactly as the same
			// content sent as a string would be. MaxArrayDimensions bounds the
			// batch, not the token count of one input.
			name: "long single token array is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokens: make([]int64, MaxArrayDimensions+1),
				},
			},
			expectError: false,
		},

		// Multiple token arrays tests
		{
			name: "valid multiple token arrays",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: [][]int64{
						{1, 2, 3},
						{4, 5, 6},
						{7, 8, 9},
					},
				},
			},
			expectError: false,
		},
		{
			name: "empty multiple token arrays",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: [][]int64{},
				},
			},
			expectError: true,
			errorMsg:    "token arrays cannot be empty",
		},
		{
			name: "multiple token arrays with empty array",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: [][]int64{},
				},
			},
			expectError: true,
			errorMsg:    "token arrays cannot be empty",
		},
		{
			name: "multiple token arrays with empty array",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: [][]int64{
						{1, 2, 3},
						{},
						{7, 8, 9},
					},
				},
			},
			expectError: true,
			errorMsg:    "token array at index 1 cannot be empty",
		},
		{
			name: "batch with one long token array is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: [][]int64{
						{1, 2, 3},
						make([]int64, MaxArrayDimensions+1),
					},
				},
			},
			expectError: false,
		},
		{
			name: "multiple token arrays with a large total length is accepted",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: func() [][]int64 {
						// Each array is within MaxArrayDimensions; only the sum
						// is large, which is no longer capped.
						largeArray := make([]int64, MaxArrayDimensions)
						return [][]int64{largeArray, largeArray, largeArray}
					}(),
				},
			},
			expectError: false,
		},

		// Batch size is still bounded: MaxArrayDimensions is OpenAI's maxItems
		// for the input array, which the gateway can measure exactly.
		{
			name: "array of strings exceeding max batch size",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfStrings: func() []string {
						inputs := make([]string, MaxArrayDimensions+1)
						for i := range inputs {
							inputs[i] = "hello"
						}
						return inputs
					}(),
				},
			},
			expectError: true,
			errorMsg:    "input array exceeds max dimensions (2048)",
		},
		{
			name: "multiple token arrays exceeding max batch size",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{
					OfArrayOfTokenArrays: func() [][]int64 {
						arrays := make([][]int64, MaxArrayDimensions+1)
						for i := range arrays {
							arrays[i] = []int64{1, 2, 3}
						}
						return arrays
					}(),
				},
			},
			expectError: true,
			errorMsg:    "input array exceeds max dimensions (2048)",
		},

		// Nil input test
		{
			name: "nil input",
			input: openai.EmbeddingNewParams{
				Input: openai.EmbeddingNewParamsInputUnion{},
			},
			expectError: false,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			err := validateEmbeddingInput(tt.input)

			if tt.expectError {
				assert.Error(t, err, "Expected error for test case: %s", tt.name)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "Error message should contain expected text for test case: %s", tt.name)
				}
			} else {
				assert.NoError(t, err, "Expected no error for test case: %s", tt.name)
			}
		})
	}
}

func TestValidateStringInputs(t *testing.T) {
	testCases := []struct {
		name        string
		inputs      []string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "valid single string",
			inputs:      []string{"Hello world"},
			expectError: false,
		},
		{
			name:        "valid multiple strings",
			inputs:      []string{"Hello", "world", "test"},
			expectError: false,
		},
		{
			// Length is the backend's call, not the gateway's: the gateway has
			// no access to the target model's tokenizer or context length.
			name:        "very long single string",
			inputs:      []string{strings.Repeat("word ", 100000)},
			expectError: false,
		},
		{
			name:        "non-ASCII input that cl100k over-counts",
			inputs:      []string{strings.Repeat("Příliš žluťoučký kůň úpěl ďábelské ódy. ", 2000)},
			expectError: false,
		},
		{
			name: "array exceeding max batch size",
			inputs: func() []string {
				inputs := make([]string, MaxArrayDimensions+1)
				for i := range inputs {
					inputs[i] = "hello"
				}
				return inputs
			}(),
			expectError: true,
			errorMsg:    "input array exceeds max dimensions (2048)",
		},
		{
			name:        "empty array",
			inputs:      []string{},
			expectError: true,
			errorMsg:    "input array cannot be empty",
		},
		{
			name:        "single empty string",
			inputs:      []string{""},
			expectError: true,
			errorMsg:    "input cannot be an empty string",
		},
		{
			name:        "multiple strings with empty string",
			inputs:      []string{"Hello", "", "world"},
			expectError: true,
			errorMsg:    "input at index 1 cannot be an empty string",
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStringInputs(tt.inputs)

			if tt.expectError {
				assert.Error(t, err, "Expected error for test case: %s", tt.name)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "Error message should contain expected text for test case: %s", tt.name)
				}
			} else {
				assert.NoError(t, err, "Expected no error for test case: %s", tt.name)
			}
		})
	}
}

func TestValidateTokenInputs(t *testing.T) {
	testCases := []struct {
		name        string
		tokenArrays [][]int64
		expectError bool
		errorMsg    string
	}{
		{
			name:        "valid single token array",
			tokenArrays: [][]int64{{1, 2, 3, 4, 5}},
			expectError: false,
		},
		{
			name:        "valid multiple token arrays",
			tokenArrays: [][]int64{{1, 2, 3}, {4, 5, 6}, {7, 8, 9}},
			expectError: false,
		},
		{
			name:        "empty token arrays",
			tokenArrays: [][]int64{},
			expectError: true,
			errorMsg:    "token arrays cannot be empty",
		},
		{
			name:        "single empty token array",
			tokenArrays: [][]int64{{}},
			expectError: true,
			errorMsg:    "token array cannot be empty",
		},
		{
			name:        "multiple token arrays with empty array",
			tokenArrays: [][]int64{{1, 2, 3}, {}, {7, 8, 9}},
			expectError: true,
			errorMsg:    "token array at index 1 cannot be empty",
		},
		{
			// Token count per input is not capped: that is a context-length
			// question, and the same content sent as a string is accepted.
			name:        "long token arrays are accepted",
			tokenArrays: [][]int64{make([]int64, MaxArrayDimensions+1), make([]int64, MaxArrayDimensions+1)},
			expectError: false,
		},
		{
			// Batch size is capped, per OpenAI's maxItems for the input array.
			name: "batch exceeding max dimensions",
			tokenArrays: func() [][]int64 {
				arrays := make([][]int64, MaxArrayDimensions+1)
				for i := range arrays {
					arrays[i] = []int64{1, 2, 3}
				}
				return arrays
			}(),
			expectError: true,
			errorMsg:    "input array exceeds max dimensions (2048)",
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTokenInputs(tt.tokenArrays)

			if tt.expectError {
				assert.Error(t, err, "Expected error for test case: %s", tt.name)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "Error message should contain expected text for test case: %s", tt.name)
				}
			} else {
				assert.NoError(t, err, "Expected no error for test case: %s", tt.name)
			}
		})
	}
}

func Test_ValidateRequestBody_Classify(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string
		requestBody []byte
		model       string
		messages    string
		stream      bool
		user        utils.User
		statusCode  envoyTypePb.StatusCode
	}{
		{
			message:     "/v1/classify valid string input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": "text to classify"}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/classify valid array input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": ["text1", "text2"]}`),
			model:       "classifier-model",
			messages:    "text1 text2",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/classify missing model",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"input": "text to classify"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify empty model",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "", "input": "text to classify"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify missing input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify null input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": null}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify empty string input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": ""}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify empty array input",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": []}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify invalid input type (number)",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": 123}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify invalid input type (object)",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": {"key": "value"}}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/classify invalid json",
			requestPath: "/v1/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": "text"`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/classify string input",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": "text to classify"}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify array input stays raw for routing, like pooling",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": ["text1", "text2"]}`),
			model:       "classifier-model",
			messages:    `["text1", "text2"]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify messages form",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "messages": [{"role": "user", "content": "text to classify"}]}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify ignores a stray prompt field",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "prompt": "ignored", "input": "text to classify"}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify stray stream is left to the engine",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": "text to classify", "stream": true}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify with a query string",
			requestPath: "/classify?foo=bar",
			requestBody: []byte(`{"model": "classifier-model", "input": "text to classify"}`),
			model:       "classifier-model",
			messages:    "text to classify",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/classify missing model",
			requestPath: "/classify",
			requestBody: []byte(`{"input": "text to classify"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/classify invalid json",
			requestPath: "/classify",
			requestBody: []byte(`{"model": "classifier-model", "input": "text"`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		model, messages, _, stream, errRes := validateRequestBody("test-request-id", tt.requestPath, tt.requestBody, tt.user, nil)
		t.Log(tt.message)
		if tt.statusCode == 200 {
			assert.Equal(t, (*extProcPb.ProcessingResponse)(nil), errRes, tt.message)
		}
		if tt.statusCode != 200 {
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().Status.Code, tt.message)
		}

		if tt.model != "" {
			assert.Equal(t, tt.model, model, tt.message)
		}
		if tt.messages != "" {
			assert.Equal(t, tt.messages, messages, tt.message)
		}
		if tt.stream {
			assert.Equal(t, tt.stream, stream, tt.message)
		}
	}
}

func Test_ValidateRequestBody_Decisions(t *testing.T) {
	const questions = `[{"id": "q1", "type": "choice", "question": "Which?", "options": [{"name": "a"}, {"name": "b"}]}]`
	const questionsOpenAI = `[{"type": "predicate", "name": "urgent", "instructions": "Is it urgent?"}, ` +
		`{"type": "choice", "name": "team", "instructions": "Which team?", "choices": [{"value": "billing"}, {"value": "shipping"}]}, ` +
		`{"type": "score", "instructions": "How upset?", "levels": [{"label": "calm"}, {"label": "furious"}]}]`

	testCases := []struct {
		message     string
		requestPath string // defaults to PathDecisions
		requestBody string
		model       string
		messages    string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/decisions string input",
			requestBody: `{"model": "decider", "input": "pick a replica", "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "pick a replica",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions object input is compacted to JSON text",
			requestBody: `{"model": "decider", "input": {"a": 1,  "b": ["x", "y"]}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `{"a":1,"b":["x","y"]}`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions array input is compacted to JSON text",
			requestBody: `{"model": "decider", "input": [ {"role": "user"}, "text" ], "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `[{"role":"user"},"text"]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions object input is rendered like SGLang: escapes decoded, floats normalized",
			requestBody: `{"model": "decider", "input": {"text": "你", "n": 1e0}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `{"text":"你","n":1.0}`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions routes on input, not on question text",
			requestBody: `{"model": "decider", "input": "shared prefix", "questions": [{"id": "q", "type": "yes_no", "question": "Is it?"}]}`,
			model:       "decider",
			messages:    "shared prefix",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions images are forwarded, not inspected",
			requestBody: `{"model": "decider", "input": "describe", "images": ["data:image/png;base64,AAAA", {"url": "https://example.com/a.png"}], "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "describe",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// vLLM serves OpenAI's format, where input is a string or an array of user
			// messages. The gateway routes on the compact JSON of the messages.
			message:     "/v1/decisions OpenAI format: input as user messages with input_text parts",
			requestBody: `{"model": "decider", "input": [ {"role": "user", "content": [{"type": "input_text", "text": "Charged twice"}]} ], "questions": ` + questionsOpenAI + `}`,
			model:       "decider",
			messages:    `[{"role":"user","content":[{"type":"input_text","text":"Charged twice"}]}]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions OpenAI format: string input with named predicate, choice and score questions",
			requestBody: `{"model": "decider", "input": "Charged twice", "safety_identifier": "user-1", "questions": ` + questionsOpenAI + `}`,
			model:       "decider",
			messages:    "Charged twice",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions OpenAI format: missing model",
			requestBody: `{"input": "Charged twice", "questions": ` + questionsOpenAI + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/decisions OpenAI format: questions as an object",
			requestBody: `{"model": "decider", "input": "Charged twice", "questions": {"urgent": {"type": "predicate"}}}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/decisions query string does not break path matching",
			requestPath: PathDecisions + "?api-version=1",
			requestBody: `{"model": "decider", "input": "pick", "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "pick",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/decisions missing model",
			requestBody: `{"input": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/decisions empty model",
			requestBody: `{"model": "", "input": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/decisions whitespace-only model",
			requestBody: `{"model": "  ", "input": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/decisions missing input",
			requestBody: `{"model": "decider", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions null input",
			requestBody: `{"model": "decider", "input": null, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions blank string input",
			requestBody: `{"model": "decider", "input": "   ", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions empty object input",
			requestBody: `{"model": "decider", "input": {}, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions empty array input",
			requestBody: `{"model": "decider", "input": [], "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions number input",
			requestBody: `{"model": "decider", "input": 42, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/decisions missing questions",
			requestBody: `{"model": "decider", "input": "pick"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/decisions null questions",
			requestBody: `{"model": "decider", "input": "pick", "questions": null}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/decisions empty questions",
			requestBody: `{"model": "decider", "input": "pick", "questions": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/decisions questions not an array",
			requestBody: `{"model": "decider", "input": "pick", "questions": {"id": "q1"}}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/decisions invalid json",
			requestBody: `{"model": "decider", "input": "pick"`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathDecisions
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// Decisions never stream and never carry a separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, tt.model, model)
				assert.Equal(t, tt.messages, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

func Test_ValidateRequestBody_SystemOne(t *testing.T) {
	const questions = `{"team": {"type": "choice", "instructions": "Which team?", "criteria": {"billing": null, "support": "Bugs"}}}`

	testCases := []struct {
		message     string
		requestPath string // defaults to PathSystemOne
		requestBody string
		model       string
		messages    string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/systemone string state",
			requestBody: `{"model": "decider", "state": "stripe integration keeps failing", "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "stripe integration keeps failing",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone object state is compacted to JSON text",
			requestBody: `{"model": "decider", "state": {"a": 1,  "b": ["x", "y"]}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `{"a":1,"b":["x","y"]}`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone array state is compacted to JSON text",
			requestBody: `{"model": "decider", "state": [ {"role": "user"}, "text" ], "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `[{"role":"user"},"text"]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone object state is rendered like SGLang: escapes decoded, floats normalized",
			requestBody: `{"model": "decider", "state": {"text": "你", "n": 1e0}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `{"text":"你","n":1.0}`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone routes on state, not on question text",
			requestBody: `{"model": "decider", "state": "shared prefix", "questions": {"q": {"type": "noul", "instructions": "Is it urgent?"}}}`,
			model:       "decider",
			messages:    "shared prefix",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone empty string state is accepted, as SGLang accepts it",
			requestBody: `{"model": "decider", "state": "", "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone empty object state is accepted",
			requestBody: `{"model": "decider", "state": {}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "{}",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone blank question id is accepted",
			requestBody: `{"model": "decider", "state": "x", "questions": {"": {"type": "noul", "instructions": "Is it?"}}}`,
			model:       "decider",
			messages:    "x",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone images and unknown top-level fields are forwarded, not inspected",
			requestBody: `{"model": "decider", "state": "describe", "images": ["data:image/png;base64,AAAA", {"url": "https://example.com/a.png"}], "chat_template_kwargs": {"enable_thinking": false}, "extra": 1, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "describe",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// vLLM declares these on /v1/systemone and rejects any other top-level field.
			message:     "/v1/systemone vLLM fields are forwarded, not inspected",
			requestBody: `{"model": "decider", "state": {"ticket": "Charged twice"}, "instructions": "Be brief", "priority": 3, "cache_salt": "tenant-a", "joint": false, "audio": ["data:audio/wav;base64,AAAA"], "videos": ["https://example.com/a.mp4"], "chat_template_kwargs": {"enable_thinking": false}, "questions": ` + questions + `}`,
			model:       "decider",
			messages:    `{"ticket":"Charged twice"}`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			// vLLM treats model as optional and answers with its served model. The
			// gateway selects a pod by it, so the request is refused.
			message:     "/v1/systemone vLLM request that leaves out model",
			requestBody: `{"state": "Charged twice", "priority": 3, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/systemone query string does not break path matching",
			requestPath: PathSystemOne + "?api-version=1",
			requestBody: `{"model": "decider", "state": "pick", "questions": ` + questions + `}`,
			model:       "decider",
			messages:    "pick",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/systemone missing model",
			requestBody: `{"state": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/systemone empty model",
			requestBody: `{"model": "", "state": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/systemone whitespace-only model",
			requestBody: `{"model": "  ", "state": "pick", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/systemone missing state",
			requestBody: `{"model": "decider", "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "state",
		},
		{
			message:     "/v1/systemone null state",
			requestBody: `{"model": "decider", "state": null, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "state",
		},
		{
			message:     "/v1/systemone number state",
			requestBody: `{"model": "decider", "state": 42, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "state",
		},
		{
			message:     "/v1/systemone boolean state",
			requestBody: `{"model": "decider", "state": true, "questions": ` + questions + `}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "state",
		},
		{
			message:     "/v1/systemone missing questions",
			requestBody: `{"model": "decider", "state": "pick"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/systemone null questions",
			requestBody: `{"model": "decider", "state": "pick", "questions": null}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/systemone empty questions",
			requestBody: `{"model": "decider", "state": "pick", "questions": {}}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/systemone questions as an array, the /v1/decisions shape",
			requestBody: `{"model": "decider", "state": "pick", "questions": [{"id": "q1", "type": "yes_no", "question": "Is it?"}]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "questions",
		},
		{
			message:     "/v1/systemone invalid json",
			requestBody: `{"model": "decider", "state": "pick"`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathSystemOne
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// System One never streams and never carries a separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, tt.model, model)
				assert.Equal(t, tt.messages, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

func Test_ValidateRequestBody_Responses(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string
		requestBody []byte
		model       string
		messages    string
		stream      bool
		user        utils.User
		statusCode  envoyTypePb.StatusCode
	}{
		{
			message:     "/v1/responses valid string input",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": "say this is test"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/responses valid array input with string content",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": [{"role": "system", "content": "this is system"},{"role": "user", "content": "say this is test"}]}`),
			model:       "llama2-7b",
			messages:    "this is system say this is test",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/responses valid array input with content parts",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": [{"role": "user", "content": [{"type": "input_text", "text": "say this is test"}]}]}`),
			model:       "llama2-7b",
			messages:    `[{"type": "input_text", "text": "say this is test"}]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/responses valid streaming request",
			requestPath: "/v1/responses",
			user:        utils.User{Tpm: 1},
			requestBody: []byte(`{"model": "llama2-7b", "stream": true, "input": "say this is test"}`),
			model:       "llama2-7b",
			messages:    "say this is test",
			stream:      true,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/responses json unmarshal error",
			requestPath: "/v1/responses",
			requestBody: []byte("bad_request"),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/responses missing input",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b"}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/responses null input",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": null}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/responses empty array input",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": []}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/responses invalid input type (number)",
			requestPath: "/v1/responses",
			requestBody: []byte(`{"model": "llama2-7b", "input": 123}`),
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		model, messages, _, stream, errRes := validateRequestBody("test-request-id", tt.requestPath, tt.requestBody, tt.user, nil)
		t.Log(tt.message)
		if tt.statusCode == 200 {
			assert.Equal(t, (*extProcPb.ProcessingResponse)(nil), errRes, tt.message)
		}
		if tt.statusCode != 200 {
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().Status.Code, tt.message)
		}

		if tt.model != "" {
			assert.Equal(t, tt.model, model, tt.message)
		}
		if tt.messages != "" {
			assert.Equal(t, tt.messages, messages, tt.message)
		}
		if tt.stream {
			assert.Equal(t, tt.stream, stream, tt.message)
		}
	}
}

func TestValidateRoutingStrategyForPath(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		strategy  types.RoutingAlgorithm
		engine    string
		wantErr   bool
		errString string
	}{
		{
			name:     "chat completions with pd is supported",
			path:     PathChatCompletions,
			strategy: routing.RouterPD,
			wantErr:  false,
		},
		{
			name:     "chat completions with query string and pd is supported",
			path:     PathChatCompletions + "?stream=true",
			strategy: routing.RouterPD,
			wantErr:  false,
		},
		{
			name:     "completions with pd is supported",
			path:     PathCompletions,
			strategy: routing.RouterPD,
			wantErr:  false,
		},
		{
			name:     "completions with query string and pd is supported",
			path:     PathCompletions + "?max_tokens=100",
			strategy: routing.RouterPD,
			wantErr:  false,
		},
		{
			name:     "multi-strategy resolving to pd on chat completions is supported",
			path:     PathChatCompletions,
			strategy: types.RoutingAlgorithm("pd:1,least-request:1"),
			wantErr:  false,
		},
		{
			name:     "responses with pd and vllm is supported",
			path:     PathResponses,
			strategy: routing.RouterPD,
			engine:   EngineVLLM,
			wantErr:  false,
		},
		{
			name:     "responses with pd and sglang is supported",
			path:     PathResponses,
			strategy: routing.RouterPD,
			engine:   EngineSGLang,
			wantErr:  false,
		},
		{
			name:     "responses with pd and empty engine defaults to vllm",
			path:     PathResponses,
			strategy: routing.RouterPD,
			wantErr:  false,
		},
		{
			name:     "responses with query string and pd and vllm is supported",
			path:     PathResponses + "?stream=true",
			strategy: routing.RouterPD,
			engine:   EngineVLLM,
			wantErr:  false,
		},
		{
			name:      "responses with pd and trtllm is rejected",
			path:      PathResponses,
			strategy:  routing.RouterPD,
			engine:    EngineTRTLLM,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/responses' with engine 'trtllm'",
		},
		{
			name:      "responses with pd and unknown engine is rejected",
			path:      PathResponses,
			strategy:  routing.RouterPD,
			engine:    "unknown-engine",
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/responses' with engine 'unknown-engine'",
		},
		{
			name:     "multi-strategy resolving to pd on responses and vllm is supported",
			path:     PathResponses,
			strategy: types.RoutingAlgorithm("pd:1,least-request:1"),
			engine:   EngineVLLM,
			wantErr:  false,
		},
		{
			name:      "messages with pd is rejected",
			path:      PathMessages,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/messages'",
		},
		{
			name:      "embeddings with pd is rejected",
			path:      PathEmbeddings,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/embeddings'",
		},
		{
			name:      "score endpoint with pd is rejected",
			path:      "/v1/score",
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/score'",
		},
		{
			name:      "score endpoint with query string and pd is rejected",
			path:      "/v1/score?stream=true",
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/score'",
		},
		{
			name:      "chat completions batch with pd is rejected",
			path:      PathChatCompletionsBatch,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/chat/completions/batch'",
		},
		{
			name:      "rerank with pd is rejected",
			path:      PathRerank,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/rerank'",
		},
		{
			name:      "classify with pd is rejected",
			path:      PathClassify,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/classify'",
		},
		{
			name:      "decisions with pd is rejected",
			path:      PathDecisions,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/decisions'",
		},
		{
			name:      "systemone with pd is rejected",
			path:      PathSystemOne,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/systemone'",
		},
		{
			name:      "images generations with pd is rejected",
			path:      PathImagesGenerations,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/images/generations'",
		},
		{
			name:      "images edits with pd is rejected",
			path:      PathImagesEdits,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/images/edits'",
		},
		{
			name:      "videos with pd is rejected",
			path:      PathVideos,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/videos'",
		},
		{
			name:      "audio transcriptions with pd is rejected",
			path:      PathAudioTranscriptions,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/audio/transcriptions'",
		},
		{
			name:      "tokenize with pd is rejected",
			path:      PathTokenize,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/tokenize'",
		},
		{
			name:      "pooling with pd is rejected",
			path:      PathPooling,
			strategy:  routing.RouterPD,
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/pooling'",
		},
		{
			name:      "multi-strategy resolving to pd on score endpoint is rejected",
			path:      "/v1/score",
			strategy:  types.RoutingAlgorithm("pd:1,least-request:1"),
			wantErr:   true,
			errString: "routing strategy 'pd' is not supported for endpoint '/v1/score'",
		},
		{
			name:     "non-pd strategy least-request on score is accepted",
			path:     "/v1/score",
			strategy: routing.RouterLeastRequest,
			wantErr:  false,
		},
		{
			name:     "non-pd strategy prefix-cache on embeddings is accepted",
			path:     PathEmbeddings,
			strategy: types.RoutingAlgorithm("prefix-cache"),
			wantErr:  false,
		},
		{
			name:     "empty strategy is accepted",
			path:     PathEmbeddings,
			strategy: "",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRoutingStrategyForPath(tt.path, tt.strategy, tt.engine)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, tt.errString, err.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_ValidateRequestBody_Score(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string // defaults to PathScore
		requestBody string
		messages    string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/score pointwise routes on the query",
			requestBody: `{"model": "scorer", "query": "Is this relevant?", "items": ["doc a", "doc b"], "label_token_ids": [9454, 2753]}`,
			messages:    "Is this relevant?",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score setwise fields are forwarded, not inspected",
			requestBody: `{"model": "scorer", "query": "rank these", "items": ["a<sep>b<sep>"], "score_extraction_token": "<sep>", "return_pooled_hidden_states": true, "item_first": false, "apply_softmax": true}`,
			messages:    "rank these",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score unknown fields are accepted",
			requestBody: `{"model": "scorer", "query": "q", "items": "one item", "x_future_option": {"k": 1}}`,
			messages:    "q",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score without a query routes on the first item",
			requestBody: `{"model": "scorer", "items": ["first item", "second item"]}`,
			messages:    "first item",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score a blank query falls back to the first item",
			requestBody: `{"model": "scorer", "query": "  ", "items": ["first item"]}`,
			messages:    "first item",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score a single string item",
			requestBody: `{"model": "scorer", "items": "only item"}`,
			messages:    "only item",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score token-id query and items give no routing text",
			requestBody: `{"model": "scorer", "query": [101, 2054], "items": [[2023, 2003], [2008]]}`,
			messages:    "",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score text query with token-id items routes on the query",
			requestBody: `{"model": "scorer", "query": "q", "items": [[2023, 2003]]}`,
			messages:    "q",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score stream false is accepted",
			requestBody: `{"model": "scorer", "items": ["a"], "stream": false}`,
			messages:    "a",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score query string does not break path matching",
			requestPath: PathScore + "?api-version=1",
			requestBody: `{"model": "scorer", "query": "q", "items": ["a"]}`,
			messages:    "q",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/score missing model",
			requestBody: `{"query": "q", "items": ["a"]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/score blank model",
			requestBody: `{"model": " ", "query": "q", "items": ["a"]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/score non-string model",
			requestBody: `{"model": 7, "items": ["a"]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/score missing items",
			requestBody: `{"model": "scorer", "query": "q"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/score null items",
			requestBody: `{"model": "scorer", "items": null}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/score empty items array",
			requestBody: `{"model": "scorer", "items": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/score empty items string",
			requestBody: `{"model": "scorer", "items": ""}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/score stream true is rejected",
			requestBody: `{"model": "scorer", "items": ["a"], "stream": true}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "stream",
		},
		{
			message:     "/v1/score malformed JSON",
			requestBody: `{"model": "scorer", "items": ["a"]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/score array root",
			requestBody: `[{"model": "scorer", "items": ["a"]}]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/score null root",
			requestBody: `null`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathScore
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// Score never streams and never carries a separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, "scorer", model)
				assert.Equal(t, tt.messages, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

func Test_ValidateRequestBody_ChatCompletionsBatch(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string // defaults to PathChatCompletionsBatch
		requestBody string
		text        string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/chat/completions/batch routes on the model and joins the conversation texts",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": "What is the capital of France?"}], [{"role": "system", "content": "Be brief."}, {"role": "user", "content": "What is the capital of Japan?"}]]}`,
			text:        "What is the capital of France?\nBe brief. What is the capital of Japan?",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions/batch multimodal content parts reach the routing text like a single chat request",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": [{"type": "text", "text": "Describe it"}]}]]}`,
			text:        `[{"type": "text", "text": "Describe it"}]`,
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions/batch sampling options are forwarded, not inspected",
			requestBody: `{"model": "chat-model", "n": 4, "tools": [{"type": "function"}], "temperature": "hot", "messages": [[{"role": "user", "content": "Hi"}]]}`,
			text:        "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions/batch a request-level stream field does not make it an SSE stream",
			requestBody: `{"model": "chat-model", "stream": true, "messages": [[{"role": "user", "content": "Hi"}]]}`,
			text:        "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions/batch query string does not break path matching",
			requestPath: PathChatCompletionsBatch + "?api-version=1",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": "Hi"}]]}`,
			text:        "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/chat/completions/batch missing model",
			requestBody: `{"messages": [[{"role": "user", "content": "Hi"}]]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/chat/completions/batch blank model",
			requestBody: `{"model": " ", "messages": [[{"role": "user", "content": "Hi"}]]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/chat/completions/batch non-string model",
			requestBody: `{"model": 7, "messages": [[{"role": "user", "content": "Hi"}]]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions/batch the model is checked before the messages",
			requestBody: `{"model": "", "messages": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/chat/completions/batch missing messages",
			requestBody: `{"model": "chat-model"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages",
		},
		{
			message:     "/v1/chat/completions/batch null messages",
			requestBody: `{"model": "chat-model", "messages": null}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages",
		},
		{
			message:     "/v1/chat/completions/batch empty messages",
			requestBody: `{"model": "chat-model", "messages": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages",
		},
		{
			message:     "/v1/chat/completions/batch non-array messages",
			requestBody: `{"model": "chat-model", "messages": {"role": "user", "content": "Hi"}}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions/batch single-conversation messages are named by their first entry",
			requestBody: `{"model": "chat-model", "messages": [{"role": "user", "content": "Hi"}]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages.0",
		},
		{
			message:     "/v1/chat/completions/batch the failing conversation is named by its index",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": "Hi"}], [{"role": "user", "content": "Hi"}], "Hi"]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages.2",
		},
		{
			message:     "/v1/chat/completions/batch null conversation",
			requestBody: `{"model": "chat-model", "messages": [null]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages.0",
		},
		{
			message:     "/v1/chat/completions/batch empty conversation",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": "Hi"}], []]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages.1",
		},
		{
			message:     "/v1/chat/completions/batch non-object message",
			requestBody: `{"model": "chat-model", "messages": [["Hi"]]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "messages.0",
		},
		{
			message:     "/v1/chat/completions/batch malformed JSON",
			requestBody: `{"model": "chat-model", "messages": [[{"role": "user", "content": "Hi"}]]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions/batch array root",
			requestBody: `[[{"role": "user", "content": "Hi"}]]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions/batch null root",
			requestBody: `null`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/chat/completions/batch empty body",
			requestBody: ``,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathChatCompletionsBatch
			}
			// A TPM-limited user must not be asked for stream_options: a batch is never streamed.
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{Tpm: 100}, nil)

			// The batch response is one JSON document, never an SSE stream, and has no separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, "chat-model", model)
				assert.Equal(t, tt.text, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

func Test_ValidateRequestBody_AudioSpeechBatch(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string // defaults to PathAudioSpeechBatch
		requestBody string
		input       string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/audio/speech/batch routes on the model and joins the item inputs",
			requestBody: `{"model": "tts-1", "items": [{"input": "First sentence."}, {"input": "Second sentence.", "speed": 1.1}]}`,
			input:       "First sentence.\nSecond sentence.",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch shared defaults and a reference clip item are forwarded, not inspected",
			requestBody: `{"model": "tts-1", "voice": "default", "response_format": "wav", "items": [{"input": "First sentence."}, {"input": "Use a reference clip.", "ref_audio": "https://example.com/prompt.wav", "ref_text": "We asked over twenty people."}]}`,
			input:       "First sentence.\nUse a reference clip.",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch item problems are left to the engine to report per item",
			requestBody: `{"model": "tts-1", "items": [{"input": ""}, {"voice": "alloy"}, {"input": 5}, {"input": "  "}, {"input": "kept", "stream": true, "x_future_option": {"k": 1}}]}`,
			input:       "kept",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch an item model is forwarded, not compared",
			requestBody: `{"model": "tts-1", "items": [{"model": "another-model", "input": "Hi"}]}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch a request-level stream field does not make it an SSE stream",
			requestBody: `{"model": "tts-1", "stream": true, "items": [{"input": "Hi"}]}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch query string does not break path matching",
			requestPath: PathAudioSpeechBatch + "?api-version=1",
			requestBody: `{"model": "tts-1", "items": [{"input": "Hi"}]}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech/batch missing model",
			requestBody: `{"items": [{"input": "Hi"}]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/speech/batch blank model",
			requestBody: `{"model": " ", "items": [{"input": "Hi"}]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/speech/batch non-string model",
			requestBody: `{"model": 7, "items": [{"input": "Hi"}]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech/batch the model is checked before the items",
			requestBody: `{"model": "", "items": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/speech/batch missing items",
			requestBody: `{"model": "tts-1", "voice": "default"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/audio/speech/batch single-request body without items",
			requestBody: `{"model": "tts-1", "input": "Hi"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/audio/speech/batch empty items",
			requestBody: `{"model": "tts-1", "items": []}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/audio/speech/batch null items",
			requestBody: `{"model": "tts-1", "items": null}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items",
		},
		{
			message:     "/v1/audio/speech/batch non-array items",
			requestBody: `{"model": "tts-1", "items": {"input": "Hi"}}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech/batch string item",
			requestBody: `{"model": "tts-1", "items": ["Hi"]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items.0",
		},
		{
			message:     "/v1/audio/speech/batch the failing item is named by its index",
			requestBody: `{"model": "tts-1", "items": [{"input": "Hi"}, {"input": "Hi"}, 7]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items.2",
		},
		{
			message:     "/v1/audio/speech/batch null item",
			requestBody: `{"model": "tts-1", "items": [null]}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "items.0",
		},
		{
			message:     "/v1/audio/speech/batch malformed JSON",
			requestBody: `{"model": "tts-1", "items": [{"input": "Hi"}]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech/batch array root",
			requestBody: `[{"input": "Hi"}]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech/batch null root",
			requestBody: `null`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech/batch empty body",
			requestBody: ``,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathAudioSpeechBatch
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// The batch response is one JSON document, never an SSE stream, and has no separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, "tts-1", model)
				assert.Equal(t, tt.input, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

func Test_ValidateRequestBody_AudioSpeech(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string // defaults to PathAudioSpeech
		requestBody string
		input       string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/audio/speech routes on the model and speaks the input",
			requestBody: `{"model": "tts-1", "input": "Hello world", "voice": "alloy"}`,
			input:       "Hello world",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech speech options are forwarded, not inspected",
			requestBody: `{"model": "tts-1", "input": "Hi", "voice": "verse", "response_format": "wav", "speed": 1.25, "instructions": "excited", "language": "en", "stream_format": "audio", "task_type": "Base", "x_future_option": {"k": 1}}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech unknown fields are accepted",
			requestBody: `{"model": "tts-1", "input": "Hi", "x_future_option": {"k": 1}}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech a request-level stream field does not make it an SSE stream",
			requestBody: `{"model": "tts-1", "input": "Hi", "stream": true}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech query string does not break path matching",
			requestPath: PathAudioSpeech + "?api-version=1",
			requestBody: `{"model": "tts-1", "input": "Hi"}`,
			input:       "Hi",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/speech missing model",
			requestBody: `{"input": "Hi"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/speech blank model",
			requestBody: `{"model": " ", "input": "Hi"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/speech non-string model",
			requestBody: `{"model": 7, "input": "Hi"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech missing input",
			requestBody: `{"model": "tts-1", "voice": "alloy"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/audio/speech blank input",
			requestBody: `{"model": "tts-1", "input": "   "}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/audio/speech empty input",
			requestBody: `{"model": "tts-1", "input": ""}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/audio/speech non-string input",
			requestBody: `{"model": "tts-1", "input": 42}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech malformed JSON",
			requestBody: `{"model": "tts-1", "input": "Hi"`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech array root",
			requestBody: `[{"model": "tts-1", "input": "Hi"}]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech null root",
			requestBody: `null`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/speech empty body",
			requestBody: ``,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathAudioSpeech
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// Binary audio is never treated as an SSE stream and carries no separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, "tts-1", model)
				assert.Equal(t, tt.input, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

// Test_ValidateRequestBody_AudioGenerate: /v1/audio/generate has the same envelope as speech, a
// model to route on and an input to generate from, so the gateway checks only those two and
// forwards everything else (audio_length, negative_prompt, seed, ...) for the engine to judge.
func Test_ValidateRequestBody_AudioGenerate(t *testing.T) {
	testCases := []struct {
		message     string
		requestPath string // defaults to PathAudioGenerate
		requestBody string
		input       string
		statusCode  envoyTypePb.StatusCode
		param       string
	}{
		{
			message:     "/v1/audio/generate routes on the model and generates from the input",
			requestBody: `{"model": "stable-audio", "input": "The sound of a hammer hitting a wooden surface", "audio_length": 10.0}`,
			input:       "The sound of a hammer hitting a wooden surface",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/generate generation options are forwarded, not inspected",
			requestBody: `{"model": "stable-audio", "input": "Rain", "audio_length": 5, "negative_prompt": "low quality", "guidance_scale": 7.0, "num_inference_steps": 100, "seed": 42, "response_format": "wav", "x_future_option": {"k": 1}}`,
			input:       "Rain",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/generate a request-level stream field does not make it an SSE stream",
			requestBody: `{"model": "stable-audio", "input": "Rain", "stream": true}`,
			input:       "Rain",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/generate query string does not break path matching",
			requestPath: PathAudioGenerate + "?api-version=1",
			requestBody: `{"model": "stable-audio", "input": "Rain"}`,
			input:       "Rain",
			statusCode:  envoyTypePb.StatusCode_OK,
		},
		{
			message:     "/v1/audio/generate missing model",
			requestBody: `{"input": "Rain"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/generate blank model",
			requestBody: `{"model": " ", "input": "Rain"}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "model",
		},
		{
			message:     "/v1/audio/generate missing input",
			requestBody: `{"model": "stable-audio", "audio_length": 10}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/audio/generate blank input",
			requestBody: `{"model": "stable-audio", "input": "   "}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
			param:       "input",
		},
		{
			message:     "/v1/audio/generate non-string input",
			requestBody: `{"model": "stable-audio", "input": 42}`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/generate malformed JSON",
			requestBody: `{"model": "stable-audio", "input": "Rain"`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/generate array root",
			requestBody: `[{"model": "stable-audio", "input": "Rain"}]`,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
		{
			message:     "/v1/audio/generate empty body",
			requestBody: ``,
			statusCode:  envoyTypePb.StatusCode_BadRequest,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.message, func(t *testing.T) {
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = PathAudioGenerate
			}
			model, messages, prefixText, stream, errRes := validateRequestBody("test-request-id", requestPath, []byte(tt.requestBody), utils.User{}, nil)

			// Binary audio is never treated as an SSE stream and carries no separate prefix text.
			assert.False(t, stream)
			assert.Empty(t, prefixText)

			if tt.statusCode == envoyTypePb.StatusCode_OK {
				assert.Nil(t, errRes)
				assert.Equal(t, "stable-audio", model)
				assert.Equal(t, tt.input, messages)
				return
			}

			if !assert.NotNil(t, errRes) {
				return
			}
			assert.Equal(t, tt.statusCode, errRes.GetImmediateResponse().GetStatus().GetCode())
			assert.Empty(t, model)
			assert.Empty(t, messages)

			var errResponse map[string]any
			require.NoError(t, sonic.Unmarshal([]byte(errRes.GetImmediateResponse().GetBody()), &errResponse))
			errObj, ok := errResponse["error"].(map[string]any)
			require.True(t, ok, "response should have an 'error' object")
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"])
			}
		})
	}
}

// A parse failure is logged with its reason only: sonic's error text quotes the body around the
// failure, which is customer content.
func Test_jsonParseReason_OmitsBodyContent(t *testing.T) {
	const secret = "SECRET" // short enough to fit in the excerpt sonic quotes
	var req struct {
		Model string `json:"model"`
	}
	for name, body := range map[string]string{
		"syntax error":  `{"model":"m","input":"` + secret + `" "oops":1}`,
		"type mismatch": `{"model":{"leak":"` + secret + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := sonic.Unmarshal([]byte(body), &req)
			require.Error(t, err)
			require.Contains(t, err.Error(), secret, "premise: sonic's own error text quotes the body")

			reason := jsonParseReason(err)
			assert.NotEmpty(t, reason)
			assert.NotContains(t, reason, secret)
		})
	}
}

// setIncludeTools sets AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS and reloads the flag through the
// real env loader, restoring the previous value when the test ends.
func setIncludeTools(t *testing.T, enabled bool) {
	t.Helper()
	t.Setenv(constants.EnvPrefixCacheIncludeTools, strconv.FormatBool(enabled))
	previous := util.PrefixCacheIncludeTools.Load()
	util.PrefixCacheIncludeTools.Store(utils.LoadEnvBool(constants.EnvPrefixCacheIncludeTools, true))
	require.Equal(t, enabled, util.PrefixCacheIncludeTools.Load())
	t.Cleanup(func() { util.PrefixCacheIncludeTools.Store(previous) })
}

// chatRoutingTexts returns the routing message and the prefix-match text of a chat request.
func chatRoutingTexts(t *testing.T, path, body string) (message, prefixText string) {
	t.Helper()
	_, message, prefixText, _, errRes := validateRequestBody("test-request-id", path, []byte(body), utils.User{}, nil)
	require.Nil(t, errRes, "unexpected error response for body: %s", body)
	return message, prefixText
}

// chatPrefixText returns the text prefix-matching policies hash for a chat request, as
// RoutingContext.PrefixText resolves it.
func chatPrefixText(t *testing.T, body string) string {
	t.Helper()
	message, prefixText := chatRoutingTexts(t, PathChatCompletions, body)
	ctx := types.NewRoutingContext(context.Background(), "", "m", message, "test-request-id", "")
	defer ctx.Delete()
	ctx.PrefixMatchText = prefixText
	return ctx.PrefixText()
}

const (
	toolsTestMessages = `"messages":[{"role":"system","content":"you are a helpful assistant"},{"role":"user","content":[{"type":"text","text":"what is the weather?"}]}]`
	// toolsTestMessagesText is the routing message built from toolsTestMessages alone.
	toolsTestMessagesText = `you are a helpful assistant [{"type":"text","text":"what is the weather?"}]`
	toolsTestWeather      = `[{"type":"function","function":{"name":"get_weather","description":"Get the weather","parameters":{"type":"object","properties":{"city":{"type":"string"},"days":{"type":"integer","maximum":1e1}}}}}]`
	// toolsTestWeatherCanonical is toolsTestWeather with keys sorted at every level.
	toolsTestWeatherCanonical = `[{"function":{"description":"Get the weather","name":"get_weather","parameters":{"properties":{"city":{"type":"string"},"days":{"maximum":1e1,"type":"integer"}},"type":"object"}},"type":"function"}]`
)

func TestValidateChatRequest_EmptyMessagesWithTopLevelMedia(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		user   utils.User
		status envoyTypePb.StatusCode
	}{
		{
			name: "audio",
			path: PathChatCompletions,
			body: `{"model":"omni","messages":[],"audios":["https://example.org/a.wav"],"stream":true}`,
		},
		{
			name: "image",
			path: PathChatCompletions,
			body: `{"model":"omni","messages":[ ],"images":["https://example.org/a.png"],"stream":true}`,
		},
		{
			name: "video",
			path: PathChatCompletions,
			body: `{"model":"omni","messages":[],"images":null,"audios":[],"videos":["https://example.org/a.mp4"],"stream":true}`,
		},
		{
			name:   "no top-level media",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"audio":{"format":"wav"}}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "null or empty arrays",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"audios":null,"images":[]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "blank or null entries",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"audios":[" ",null]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "media of the wrong type",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"images":[42]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "one invalid media field alongside a valid field",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"images":["a.png"],"videos":"a.mp4"}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "missing messages",
			path:   PathChatCompletions,
			body:   `{"model":"omni","audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "null messages",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":null,"audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "messages of the wrong type",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":{},"audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "anthropic messages",
			path:   PathMessages,
			body:   `{"model":"omni","messages":[],"audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "anthropic token count",
			path:   PathMessagesCountTokens,
			body:   `{"model":"omni","messages":[],"audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "chat batch",
			path:   PathChatCompletionsBatch,
			body:   `{"model":"omni","messages":[],"audios":["a.wav"]}`,
			status: envoyTypePb.StatusCode_BadRequest,
		},
		{
			name:   "stream with a TPM limit still requires usage",
			path:   PathChatCompletions,
			body:   `{"model":"omni","messages":[],"audios":["a.wav"],"stream":true}`,
			user:   utils.User{Tpm: 100},
			status: envoyTypePb.StatusCode_BadRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, message, prefix, stream, response := validateRequestBody("request-id", tt.path, []byte(tt.body), tt.user, func(_ string) bool { return true })
			if tt.status != 0 {
				require.NotNil(t, response.GetImmediateResponse())
				assert.Equal(t, tt.status, response.GetImmediateResponse().GetStatus().GetCode())
				if tt.user.Tpm > 0 {
					assert.Contains(t, string(response.GetImmediateResponse().GetBody()), "include usage")
				}
				return
			}
			require.Nil(t, response)
			assert.Equal(t, "omni", model)
			assert.Empty(t, message)
			assert.Empty(t, prefix)
			assert.True(t, stream)
		})
	}
}

func TestChatPrefixText_NoToolsUnchanged(t *testing.T) {
	setIncludeTools(t, true)

	cases := map[string]string{
		"absent":                  `{"model":"m",` + toolsTestMessages + `}`,
		"null":                    `{"model":"m",` + toolsTestMessages + `,"tools":null}`,
		"empty array":             `{"model":"m",` + toolsTestMessages + `,"tools":[]}`,
		"empty array whitespace":  `{"model":"m",` + toolsTestMessages + `,"tools":[ ]}`,
		"empty array before msgs": `{"model":"m","tools":[],` + toolsTestMessages + `}`,
		"object":                  `{"model":"m",` + toolsTestMessages + `,"tools":{}}`,
		"string":                  `{"model":"m",` + toolsTestMessages + `,"tools":"x"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			message, prefixText := chatRoutingTexts(t, PathChatCompletions, body)
			assert.Equal(t, toolsTestMessagesText, message)
			assert.Empty(t, prefixText)
			assert.Equal(t, toolsTestMessagesText, chatPrefixText(t, body))
		})
	}
}

func TestChatPrefixText_ToolsPrecedeMessages(t *testing.T) {
	setIncludeTools(t, true)

	body := `{"model":"m",` + toolsTestMessages + `,"tools":` + toolsTestWeather + `}`
	message, prefixText := chatRoutingTexts(t, PathChatCompletions, body)
	// The routing message feeds size estimates and stays messages-only.
	assert.Equal(t, toolsTestMessagesText, message)
	assert.Equal(t, toolsTestWeatherCanonical+" "+toolsTestMessagesText, prefixText)
	assert.Equal(t, prefixText, chatPrefixText(t, body))

	// Anthropic-style /v1/messages requests share the chat parser; the rendering does not
	// depend on the tool schema.
	anthropic := `{"model":"m",` + toolsTestMessages + `,"tools":[{"name":"get_weather","input_schema":{"type":"object"},"description":"Get the weather"}]}`
	message, prefixText = chatRoutingTexts(t, PathMessages, anthropic)
	assert.Equal(t, toolsTestMessagesText, message)
	assert.Equal(t, `[{"description":"Get the weather","input_schema":{"type":"object"},"name":"get_weather"}] `+toolsTestMessagesText, prefixText)
}

func TestRequestPrefixText_IncludesPromptFields(t *testing.T) {
	setIncludeTools(t, true)

	messages := `{"role":"user","content":"hello"}`
	systemA := `{"model":"m","system":"You are concise.","messages":[` + messages + `],"tools":[{"type":"function","name":"weather"}]}`
	systemB := `{"model":"m","system":"You are verbose.","messages":[` + messages + `],"tools":[{"type":"function","name":"weather"}]}`
	_, messageA, prefixA, _, errA := validateRequestBody("test-request-id", PathMessages, []byte(systemA), utils.User{}, nil)
	_, messageB, prefixB, _, errB := validateRequestBody("test-request-id", PathMessages, []byte(systemB), utils.User{}, nil)
	require.Nil(t, errA)
	require.Nil(t, errB)
	assert.Equal(t, messageA, messageB)
	assert.Equal(t, `You are concise. [{"name":"weather","type":"function"}] hello`, prefixA)
	assert.NotEqual(t, prefixA, prefixB)

	systemArray := `{"model":"m","system":[{"cache_control":{"type":"ephemeral"},"text":"You are concise.","type":"text"}],"messages":[` + messages + `],"tools":[{"type":"function","name":"weather"}]}`
	_, _, arrayPrefix, _, err := validateRequestBody("test-request-id", PathMessages, []byte(systemArray), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, prefixA, arrayPrefix)

	tok := tokenizer.NewCharacterTokenizer()
	systemTokens, tokenErr := tok.TokenizeInputText(prefixA)
	require.NoError(t, tokenErr)
	arrayTokens, tokenErr := tok.TokenizeInputText(arrayPrefix)
	require.NoError(t, tokenErr)
	verboseTokens, tokenErr := tok.TokenizeInputText(prefixB)
	require.NoError(t, tokenErr)
	indexer := prefixcacheindexer.NewPrefixHashTable()
	indexer.AddPrefix(indexer.GetPrefixHashes(systemTokens), "m", "pod-a")
	matched, _ := indexer.MatchPrefix(arrayTokens, "m", map[string]struct{}{"pod-a": {}})
	assert.Equal(t, 100, matched["pod-a"])
	matched, _ = indexer.MatchPrefix(verboseTokens, "m", map[string]struct{}{"pod-a": {}})
	assert.Less(t, matched["pod-a"], 100)

	systemBlocks := `{"model":"m","system":[{"type":"text","text":"You are concise."},{"type":"text","text":"Use short answers."}],"messages":[` + messages + `]}`
	_, _, arrayPrefix, _, err = validateRequestBody("test-request-id", PathMessages, []byte(systemBlocks), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, "You are concise. Use short answers. hello", arrayPrefix)

	escapedInstructions := `{"model":"m","instructions":"Be \u003cbrief\u003e.","input":"hello"}`
	_, _, prefixA, _, err = validateRequestBody("test-request-id", PathResponses, []byte(escapedInstructions), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, "Be <brief>. hello", prefixA)

	instructionsA := `{"model":"m","instructions":"Be brief.","input":"hello","tools":[{"type":"function","name":"weather"}]}`
	instructionsB := `{"model":"m","instructions":"Be detailed.","input":"hello","tools":[{"type":"function","name":"weather"}]}`
	_, messageA, prefixA, _, errA = validateRequestBody("test-request-id", PathResponses, []byte(instructionsA), utils.User{}, nil)
	_, messageB, prefixB, _, errB = validateRequestBody("test-request-id", PathResponses, []byte(instructionsB), utils.User{}, nil)
	require.Nil(t, errA)
	require.Nil(t, errB)
	assert.Equal(t, messageA, messageB)
	assert.Equal(t, `Be brief. [{"name":"weather","type":"function"}] hello`, prefixA)
	assert.NotEqual(t, prefixA, prefixB)

	toolsA := `{"model":"m","instructions":"Be brief.","input":"hello","tools":[{"type":"function","name":"weather"}]}`
	toolsB := `{"model":"m","instructions":"Be brief.","input":"hello","tools":[{"type":"function","name":"calendar"}]}`
	_, _, prefixA, _, errA = validateRequestBody("test-request-id", PathResponses, []byte(toolsA), utils.User{}, nil)
	_, _, prefixB, _, errB = validateRequestBody("test-request-id", PathResponses, []byte(toolsB), utils.User{}, nil)
	require.Nil(t, errA)
	require.Nil(t, errB)
	assert.NotEqual(t, prefixA, prefixB)
}

func TestRequestPrefixText_EmptyPromptFields(t *testing.T) {
	setIncludeTools(t, true)

	messages := `"messages":[{"role":"user","content":"hello"}]`
	for _, system := range []string{"", `,"system":null`, `,"system":""`, `,"system":[]`, `,"system":[{"type":"text","text":""}]`} {
		t.Run(system, func(t *testing.T) {
			body := `{"model":"m",` + messages + system + `}`
			_, _, prefixText, _, err := validateRequestBody("test-request-id", PathMessages, []byte(body), utils.User{}, nil)
			require.Nil(t, err)
			assert.Empty(t, prefixText, "system field %q should use Message as the prefix fallback", system)

			bodyWithTools := `{"model":"m",` + messages + system + `,"tools":[{"type":"function","name":"weather"}]}`
			_, _, prefixText, _, err = validateRequestBody("test-request-id", PathMessages, []byte(bodyWithTools), utils.User{}, nil)
			require.Nil(t, err)
			assert.Equal(t, `[{"name":"weather","type":"function"}] hello`, prefixText)
		})
	}

	completions := `{"model":"m",` + messages + `,"system":"ignored","tools":[{"type":"function","name":"weather"}]}`
	_, _, prefixText, _, err := validateRequestBody("test-request-id", PathChatCompletions, []byte(completions), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, `[{"name":"weather","type":"function"}] hello`, prefixText, "chat completions must ignore Anthropic's top-level system field")

	responses := `{"model":"m","input":"hello"}`
	_, _, prefixText, _, err = validateRequestBody("test-request-id", PathResponses, []byte(responses), utils.User{}, nil)
	require.Nil(t, err)
	assert.Empty(t, prefixText, "responses without instructions or tools should use Message as the prefix fallback")
}

func TestRequestPrefixText_ToolsFlagAppliesToPromptFields(t *testing.T) {
	setIncludeTools(t, false)

	messages := `{"model":"m","system":"Be concise.","messages":[{"role":"user","content":"hello"}],"tools":[{"name":"weather"}]}`
	_, _, prefixText, _, err := validateRequestBody("test-request-id", PathMessages, []byte(messages), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, "Be concise. hello", prefixText)

	responses := `{"model":"m","instructions":"Be concise.","input":"hello","tools":[{"type":"function","name":"weather"}]}`
	_, _, prefixText, _, err = validateRequestBody("test-request-id", PathResponses, []byte(responses), utils.User{}, nil)
	require.Nil(t, err)
	assert.Equal(t, "Be concise. hello", prefixText)
}

func TestChatPrefixText_DifferentToolsDiffer(t *testing.T) {
	setIncludeTools(t, true)

	toolsB := strings.Replace(toolsTestWeather, "Get the weather", "Get the forecast", 1)
	bodyA := `{"model":"m",` + toolsTestMessages + `,"tools":` + toolsTestWeather + `}`
	bodyB := `{"model":"m",` + toolsTestMessages + `,"tools":` + toolsB + `}`
	textA, textB := chatPrefixText(t, bodyA), chatPrefixText(t, bodyB)
	require.NotEqual(t, textA, textB)

	// The two texts diverge early inside the tools block, so only the few blocks
	// ahead of the differing description match. Without tools they would be identical.
	tok := tokenizer.NewCharacterTokenizer()
	indexer := prefixcacheindexer.NewPrefixHashTable()
	tokensA, err := tok.TokenizeInputText(textA)
	require.NoError(t, err)
	tokensB, err := tok.TokenizeInputText(textB)
	require.NoError(t, err)
	indexer.AddPrefix(indexer.GetPrefixHashes(tokensA), "m", "pod-a")
	matched, _ := indexer.MatchPrefix(tokensB, "m", map[string]struct{}{"pod-a": {}})
	assert.Less(t, matched["pod-a"], 50, "requests with different tools must not look like a full prefix match")

	matched, _ = indexer.MatchPrefix(tokensA, "m", map[string]struct{}{"pod-a": {}})
	assert.Equal(t, 100, matched["pod-a"], "an identical request must still fully match")
}

func TestChatPrefixText_ToolsHTMLNotEscaped(t *testing.T) {
	setIncludeTools(t, true)

	body := `{"model":"m",` + toolsTestMessages + `,"tools":[{"type":"function","function":{"name":"f","description":"a < b && c > d"}}]}`
	text := chatPrefixText(t, body)
	assert.Contains(t, text, `"a < b && c > d"`)
	assert.NotContains(t, text, "\\u003c", "HTML characters must not be escaped")
}

// writeShuffledJSON serializes v with object keys in a random order and random
// insignificant whitespace, standing in for clients that emit the same tools differently.
func writeShuffledJSON(b *strings.Builder, v interface{}, r *rand.Rand) {
	ws := func() {
		b.WriteString([]string{"", " ", "\n  ", "\t"}[r.Intn(4)])
	}
	switch val := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			ws()
			kb, _ := json.Marshal(k)
			b.Write(kb)
			ws()
			b.WriteByte(':')
			ws()
			writeShuffledJSON(b, val[k], r)
		}
		ws()
		b.WriteByte('}')
	case []interface{}:
		b.WriteByte('[')
		for i, e := range val {
			if i > 0 {
				b.WriteByte(',')
			}
			ws()
			writeShuffledJSON(b, e, r)
		}
		ws()
		b.WriteByte(']')
	default:
		vb, _ := json.Marshal(val)
		b.Write(vb)
	}
}

func TestChatPrefixText_ToolsKeyOrderIndependent(t *testing.T) {
	setIncludeTools(t, true)

	const tools = `[
		{"type":"function","function":{"name":"get_weather","description":"Get the weather","strict":true,
			"parameters":{"type":"object","required":["city"],"additionalProperties":false,
				"properties":{"city":{"type":"string","description":"City name"},"days":{"type":"integer","minimum":1},"unit":{"type":"string","enum":["c","f"]}}}}},
		{"type":"function","function":{"name":"search","description":"Search the web",
			"parameters":{"type":"object","properties":{"query":{"type":"string"},"top_k":{"type":"number","default":0.5}}}}}
	]`
	var parsed interface{}
	d := json.NewDecoder(strings.NewReader(tools))
	d.UseNumber()
	require.NoError(t, d.Decode(&parsed))

	expected := chatPrefixText(t, `{"model":"m",`+toolsTestMessages+`,"tools":`+tools+`}`)
	require.True(t, strings.HasSuffix(expected, " "+toolsTestMessagesText))

	r := rand.New(rand.NewSource(1))
	seen := map[string]struct{}{}
	for i := 0; i < 50; i++ {
		var b strings.Builder
		writeShuffledJSON(&b, parsed, r)
		seen[b.String()] = struct{}{}
		body := `{"model":"m",` + toolsTestMessages + `,"tools":` + b.String() + `}`
		require.Equal(t, expected, chatPrefixText(t, body), "tools: %s", b.String())
	}
	require.Greater(t, len(seen), 1, "the permutations must actually vary the input")
}

func TestChatPrefixText_ToolsDisabled(t *testing.T) {
	setIncludeTools(t, false)

	body := `{"model":"m",` + toolsTestMessages + `,"tools":` + toolsTestWeather + `}`
	message, prefixText := chatRoutingTexts(t, PathChatCompletions, body)
	assert.Equal(t, toolsTestMessagesText, message)
	assert.Empty(t, prefixText)
	assert.Equal(t, "", util.CanonicalToolsText("test-request-id", json.RawMessage(toolsTestWeather)))
}

func TestCanonicalToolsText_InvalidFallsBackToRaw(t *testing.T) {
	setIncludeTools(t, true)

	assert.Equal(t, `[{"type":`, util.CanonicalToolsText("test-request-id", json.RawMessage(` [{"type": `)))
}

func TestResponsesPrefixText_FunctionCallItemsDiffer(t *testing.T) {
	setIncludeTools(t, true)

	// Two agent loops with the same opening turn whose tool calls and tool outputs
	// differ. The engine renders both items into the prompt ahead of the next turn.
	body := func(args, output string) string {
		return `{"model":"m","instructions":"Be brief.","tools":[{"type":"function","name":"lookup"}],"input":[` +
			`{"role":"user","content":"find the order"},` +
			`{"type":"function_call","call_id":"c1","name":"lookup","arguments":` + strconv.Quote(args) + `},` +
			`{"type":"function_call_output","call_id":"c1","output":` + strconv.Quote(output) + `},` +
			`{"role":"user","content":"and then?"}]}`
	}
	_, messageA, prefixA, _, errA := validateRequestBody("test-request-id", PathResponses, []byte(body(`{"id":1}`, "shipped")), utils.User{}, nil)
	_, messageB, prefixB, _, errB := validateRequestBody("test-request-id", PathResponses, []byte(body(`{"id":2}`, "cancelled")), utils.User{}, nil)
	require.Nil(t, errA)
	require.Nil(t, errB)
	assert.NotEqual(t, messageA, messageB)
	assert.NotEqual(t, prefixA, prefixB)

	// Each item matters on its own: a different call with the same output, and a
	// different output of the same call, give different routing text.
	_, _, prefixArgs, _, errArgs := validateRequestBody("test-request-id", PathResponses, []byte(body(`{"id":2}`, "shipped")), utils.User{}, nil)
	_, _, prefixOut, _, errOut := validateRequestBody("test-request-id", PathResponses, []byte(body(`{"id":1}`, "cancelled")), utils.User{}, nil)
	require.Nil(t, errArgs)
	require.Nil(t, errOut)
	assert.NotEqual(t, prefixA, prefixArgs)
	assert.NotEqual(t, prefixA, prefixOut)
	assert.Contains(t, prefixA, `{"name":"lookup","arguments":"{\"id\":1}"} shipped`)

	// The next turn of the same loop still extends the previous turn's prefix.
	next := strings.TrimSuffix(body(`{"id":1}`, "shipped"), "]}") + `,{"role":"user","content":"thanks"}]}`
	_, _, prefixNext, _, errNext := validateRequestBody("test-request-id", PathResponses, []byte(next), utils.User{}, nil)
	require.Nil(t, errNext)
	assert.True(t, strings.HasPrefix(prefixNext, prefixA))

	tok := tokenizer.NewCharacterTokenizer()
	tokensA, err := tok.TokenizeInputText(prefixA)
	require.NoError(t, err)
	tokensB, err := tok.TokenizeInputText(prefixB)
	require.NoError(t, err)
	indexer := prefixcacheindexer.NewPrefixHashTable()
	indexer.AddPrefix(indexer.GetPrefixHashes(tokensA), "m", "pod-a")
	matched, _ := indexer.MatchPrefix(tokensB, "m", map[string]struct{}{"pod-a": {}})
	assert.Less(t, matched["pod-a"], 100)
}
