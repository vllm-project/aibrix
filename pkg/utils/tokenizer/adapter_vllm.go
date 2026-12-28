/*
Copyright 2025 The Aibrix Team.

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
	"fmt"

	"github.com/bytedance/sonic"
)

const (
	vllmTokenizePath   = "/tokenize"
	vllmDetokenizePath = "/detokenize"
)

// vllmAdapter implements engineAdapter for vLLM inference engine
type vllmAdapter struct {
	model string
}

// newVLLMAdapter creates a new vLLM adapter
func newVLLMAdapter(model string) *vllmAdapter {
	return &vllmAdapter{
		model: model,
	}
}

// GetTokenizePath returns the tokenize endpoint path for vLLM
func (va *vllmAdapter) GetTokenizePath() string {
	return vllmTokenizePath
}

// GetDetokenizePath returns the detokenize endpoint path for vLLM
func (va *vllmAdapter) GetDetokenizePath() string {
	return vllmDetokenizePath
}

// SupportsTokenization returns true as vLLM supports tokenization
func (va *vllmAdapter) SupportsTokenization() bool {
	return true
}

// SupportsDetokenization returns true as vLLM supports detokenization
func (va *vllmAdapter) SupportsDetokenization() bool {
	return true
}

// SupportsChat returns true as vLLM supports chat tokenization
func (va *vllmAdapter) SupportsChat() bool {
	return true
}

// vllmCompletionFields are the request fields vLLM's /tokenize takes for a
// completion prompt.
var vllmCompletionFields = []string{
	"prompt",
	"add_special_tokens",
}

// vllmChatFields are the chat request fields vLLM's /tokenize takes. They are the
// fields its chat completions render the prompt from, so /tokenize returns the
// prompt the engine prefills:
//   - add_generation_prompt, continue_final_message and add_special_tokens are
//     forwarded only as the request set them. vLLM rejects an explicit
//     add_generation_prompt next to continue_final_message, as its chat
//     completions do.
//   - documents are rendered by RAG templates.
//   - response_format is rendered by the Mistral and Kimi-K3 renderers.
//   - media_io_kwargs sets how media are loaded (video fps and num_frames), so it
//     changes how many placeholder tokens a multimodal prompt expands to.
//   - tool_choice and parallel_tool_calls are rendered by the Kimi-K3 and Inkling
//     renderers on chat completions. vLLM's /tokenize does not pass them to the
//     renderer yet and ignores them; they are sent so the tokens follow once it does.
var vllmChatFields = []string{
	"messages",
	"tools",
	"add_special_tokens",
	"add_generation_prompt",
	"continue_final_message",
	"chat_template",
	"chat_template_kwargs",
	"reasoning_effort",
	"documents",
	"response_format",
	"mm_processor_kwargs",
	"media_io_kwargs",
	"tool_choice",
	"parallel_tool_calls",
}

// PrepareTokenizeRequest prepares a tokenize request for vLLM. Request fields are
// forwarded as the client sent them (see forwardFields); a completion prompt the
// gateway built (input.Text) is sent as text.
func (va *vllmAdapter) PrepareTokenizeRequest(input TokenizeInput) (interface{}, error) {
	switch input.Type {
	case CompletionInput:
		if input.Fields != nil {
			return forwardFields(va.model, input.Fields, vllmCompletionFields)
		}
		req := &vllmTokenizeCompletionRequest{
			Prompt:           input.Text,
			AddSpecialTokens: input.AddSpecialTokens,
		}
		if va.model != "" {
			req.Model = va.model
		}
		return req, nil

	case ChatInput:
		return forwardFields(va.model, input.Fields, vllmChatFields)

	default:
		return nil, fmt.Errorf("unsupported input type: %s", input.Type)
	}
}

// PrepareDetokenizeRequest prepares a detokenize request for vLLM
func (va *vllmAdapter) PrepareDetokenizeRequest(tokens []int) (interface{}, error) {
	req := &vllmDetokenizeRequest{
		Tokens: tokens,
	}
	if va.model != "" {
		req.Model = va.model
	}
	return req, nil
}

// ParseTokenizeResponse parses a vLLM tokenize response
func (va *vllmAdapter) ParseTokenizeResponse(data []byte) (*TokenizeResult, error) {
	var resp vllmTokenizeResponse
	// Required fields: count, max_model_len, tokens
	// Optional fields: token_strs (omitempty tag allows this field to be missing)
	// Note: json.Unmarshal will not fail if required fields are missing;
	// they will be set to their zero values (0 for ints, nil for slices)
	if err := sonic.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse tokenize response: %w", err)
	}

	return &TokenizeResult{
		Count:        resp.Count,
		MaxModelLen:  resp.MaxModelLen,
		Tokens:       resp.Tokens,
		TokenStrings: resp.TokenStrs,
	}, nil
}

// ParseDetokenizeResponse parses a vLLM detokenize response
func (va *vllmAdapter) ParseDetokenizeResponse(data []byte) (string, error) {
	var resp vllmDetokenizeResponse
	if err := sonic.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("failed to parse detokenize response: %w", err)
	}
	return resp.Prompt, nil
}
