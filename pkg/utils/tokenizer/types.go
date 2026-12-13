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
	"encoding/json"
	"time"
)

// TokenizeInputType represents the type of tokenization input
type TokenizeInputType string

const (
	// CompletionInput represents simple text completion tokenization
	CompletionInput TokenizeInputType = "completion"
	// ChatInput represents chat message tokenization with templates
	ChatInput TokenizeInputType = "chat"
)

// TokenizeInput represents a unified input structure for tokenization
type TokenizeInput struct {
	Type                TokenizeInputType
	Text                string          // For completion input
	Messages            json.RawMessage // For chat input only: the request's raw "messages" array
	AddSpecialTokens    bool
	ReturnTokenStrings  bool
	AddGenerationPrompt *bool           // For chat input only: sent to vLLM only when the request sets it
	Tools               json.RawMessage // For chat input only: the request's raw "tools" array
	// Optional chat-template fields that change the rendered prompt when present.
	ChatTemplate       *string         // For chat input only
	ChatTemplateKwargs json.RawMessage // For chat input only: the request's raw "chat_template_kwargs" object
	MMProcessorKwargs  json.RawMessage // For chat input only: the request's raw "mm_processor_kwargs" object
	// Documents is sent only to vLLM, which renders them for RAG templates from
	// v0.35.0; SGLang's tokenize endpoint does not take them.
	Documents json.RawMessage // For chat input only: the request's raw "documents" array
	// ToolChoice is sent only to SGLang, whose tokenize endpoint applies it the way
	// its chat completions do; vLLM's tokenize endpoint does not take it.
	ToolChoice json.RawMessage // For chat input only: the request's raw "tool_choice"
	// ReasoningEffort is sent to both engines. vLLM renders it from v0.35.0 and
	// earlier versions ignore it.
	ReasoningEffort json.RawMessage // For chat input only: the request's raw "reasoning_effort"
	// ResponseFormat is the request's raw "response_format" object. SGLang renders
	// it into the prompt for some models (gpt-oss's native encoder, Mistral
	// templates), so the prompt it caches depends on it.
	ResponseFormat json.RawMessage // For chat input only
	// ContinueFinalMessage is sent to both engines when the request sets it.
	ContinueFinalMessage *bool // For chat input only
}

// TokenizeResult represents the result of tokenization
type TokenizeResult struct {
	Count        int      `json:"count"`
	MaxModelLen  int      `json:"max_model_len"`
	Tokens       []int    `json:"tokens"`
	TokenStrings []string `json:"token_strs,omitempty"`
}

// ChatMessage represents a single message in a chat conversation
// Content can be either a string (simple text) or a structured array (multimodal)
type ChatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"` // Can be string or array for multimodal
}

// RemoteTokenizerConfig represents configuration for a remote tokenizer
type RemoteTokenizerConfig struct {
	Engine             string        // "vllm", "sglang", "triton", etc.
	Endpoint           string        // Base URL of the service
	Model              string        // Model identifier (optional)
	Timeout            time.Duration // Request timeout
	MaxRetries         int           // Max retry attempts
	AddSpecialTokens   bool          // Default: true
	ReturnTokenStrings bool          // Default: false
}

// vllmTokenizeCompletionRequest represents a request to tokenize completion text
type vllmTokenizeCompletionRequest struct {
	Model            string `json:"model,omitempty"`
	Prompt           string `json:"prompt"`
	AddSpecialTokens *bool  `json:"add_special_tokens,omitempty"`
	ReturnTokenStrs  *bool  `json:"return_token_strs,omitempty"`
}

// vllmTokenizeChatRequest represents a request to tokenize chat messages
type vllmTokenizeChatRequest struct {
	Model                string          `json:"model,omitempty"`
	Messages             json.RawMessage `json:"messages"`
	AddSpecialTokens     *bool           `json:"add_special_tokens,omitempty"`
	AddGenerationPrompt  *bool           `json:"add_generation_prompt,omitempty"`
	ContinueFinalMessage *bool           `json:"continue_final_message,omitempty"`
	ReturnTokenStrs      *bool           `json:"return_token_strs,omitempty"`
	ChatTemplate         *string         `json:"chat_template,omitempty"`
	ChatTemplateKwargs   json.RawMessage `json:"chat_template_kwargs,omitempty"`
	ReasoningEffort      json.RawMessage `json:"reasoning_effort,omitempty"`
	Documents            json.RawMessage `json:"documents,omitempty"`
	Tools                json.RawMessage `json:"tools,omitempty"`
	MMProcessorKwargs    json.RawMessage `json:"mm_processor_kwargs,omitempty"`
}

// vllmTokenizeResponse represents the response from tokenization endpoints
type vllmTokenizeResponse struct {
	Count       int      `json:"count"`
	MaxModelLen int      `json:"max_model_len"`
	Tokens      []int    `json:"tokens"`
	TokenStrs   []string `json:"token_strs,omitempty"`
}

// sglangTokenizeCompletionRequest is SGLang's /tokenize request for text
type sglangTokenizeCompletionRequest struct {
	Model            string `json:"model,omitempty"`
	Prompt           string `json:"prompt"`
	AddSpecialTokens *bool  `json:"add_special_tokens,omitempty"`
}

// sglangTokenizeChatRequest is SGLang's /tokenize request for chat messages
type sglangTokenizeChatRequest struct {
	Model                string          `json:"model,omitempty"`
	Messages             json.RawMessage `json:"messages"`
	Tools                json.RawMessage `json:"tools,omitempty"`
	ToolChoice           json.RawMessage `json:"tool_choice,omitempty"`
	ReasoningEffort      json.RawMessage `json:"reasoning_effort,omitempty"`
	ResponseFormat       json.RawMessage `json:"response_format,omitempty"`
	ContinueFinalMessage *bool           `json:"continue_final_message,omitempty"`
	ChatTemplateKwargs   json.RawMessage `json:"chat_template_kwargs,omitempty"`
}

// sglangTokenizeResponse is SGLang's /tokenize response
type sglangTokenizeResponse struct {
	Count       int   `json:"count"`
	MaxModelLen int   `json:"max_model_len"`
	Tokens      []int `json:"tokens"`
}

// vllmDetokenizeRequest represents a request to detokenize tokens
type vllmDetokenizeRequest struct {
	Model  string `json:"model,omitempty"`
	Tokens []int  `json:"tokens"`
}

// vllmDetokenizeResponse represents the response from detokenization endpoint
type vllmDetokenizeResponse struct {
	Prompt string `json:"prompt"`
}
