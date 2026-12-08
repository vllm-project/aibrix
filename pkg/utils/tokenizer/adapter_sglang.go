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

const sglangTokenizePath = "/tokenize"

// sglangAdapter implements engineAdapter for the SGLang inference engine.
//
// SGLang's /tokenize (also served as /v1/tokenize) takes either a "prompt" or chat "messages". Messages go
// through the same message processing as /v1/chat/completions, so the chat
// template, the tools it renders and tool_choice filtering all match what the
// engine does for the real request. Detokenization is not used by the gateway
// and is left unsupported.
type sglangAdapter struct {
	model string
}

// newSGLangAdapter creates a new SGLang adapter
func newSGLangAdapter(model string) *sglangAdapter {
	return &sglangAdapter{
		model: model,
	}
}

// GetTokenizePath returns the tokenize endpoint path for SGLang
func (a *sglangAdapter) GetTokenizePath() string {
	return sglangTokenizePath
}

// GetDetokenizePath returns empty as detokenization is not supported
func (a *sglangAdapter) GetDetokenizePath() string {
	return ""
}

// SupportsTokenization returns true as SGLang serves /tokenize
func (a *sglangAdapter) SupportsTokenization() bool {
	return true
}

// SupportsDetokenization returns false as detokenization is not supported
func (a *sglangAdapter) SupportsDetokenization() bool {
	return false
}

// SupportsChat returns true as SGLang's /tokenize accepts chat messages
func (a *sglangAdapter) SupportsChat() bool {
	return true
}

// PrepareTokenizeRequest prepares a tokenize request for SGLang.
//
// For chat input it leaves out add_generation_prompt, so SGLang renders the
// messages exactly as for a chat completion, and add_special_tokens, which
// SGLang does not use for messages. Fields SGLang's tokenize request does not
// define (chat_template, mm_processor_kwargs, return_token_strs) are not sent.
func (a *sglangAdapter) PrepareTokenizeRequest(input TokenizeInput) (interface{}, error) {
	switch input.Type {
	case CompletionInput:
		return &sglangTokenizeCompletionRequest{
			Model:            a.model,
			Prompt:           input.Text,
			AddSpecialTokens: &input.AddSpecialTokens,
		}, nil

	case ChatInput:
		return &sglangTokenizeChatRequest{
			Model:                a.model,
			Messages:             input.Messages,
			Tools:                input.Tools,
			ToolChoice:           input.ToolChoice,
			ReasoningEffort:      input.ReasoningEffort,
			ResponseFormat:       input.ResponseFormat,
			ContinueFinalMessage: input.ContinueFinalMessage,
			ChatTemplateKwargs:   input.ChatTemplateKwargs,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported input type: %s", input.Type)
	}
}

// PrepareDetokenizeRequest is not supported for SGLang
func (a *sglangAdapter) PrepareDetokenizeRequest(tokens []int) (interface{}, error) {
	return nil, ErrUnsupportedOperation{
		Engine:    "sglang",
		Operation: "detokenization",
	}
}

// ParseTokenizeResponse parses an SGLang tokenize response, which has the same
// tokens/count/max_model_len shape as vLLM's.
func (a *sglangAdapter) ParseTokenizeResponse(data []byte) (*TokenizeResult, error) {
	var resp sglangTokenizeResponse
	if err := sonic.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse tokenize response: %w", err)
	}
	return &TokenizeResult{
		Count:       resp.Count,
		MaxModelLen: resp.MaxModelLen,
		Tokens:      resp.Tokens,
	}, nil
}

// ParseDetokenizeResponse is not supported for SGLang
func (a *sglangAdapter) ParseDetokenizeResponse(data []byte) (string, error) {
	return "", ErrUnsupportedOperation{
		Engine:    "sglang",
		Operation: "detokenize response parsing",
	}
}
