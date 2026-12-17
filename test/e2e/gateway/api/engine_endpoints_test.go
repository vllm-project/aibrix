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

package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const decisionsQuestions = `[{"id": "pick", "type": "choice", "question": "Which replica?", "options": [{"name": "a"}, {"name": "b"}]}]`

// postDecisions sends a raw request to /v1/decisions. Like postPooling, neither the
// openai-go client nor framework.SendPDRequest fits: /v1/decisions is an SGLang
// endpoint with its own body shape, and the error cases below expect a 400.
func postDecisions(t *testing.T, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/decisions", bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, payload
}

// TestDecisions covers the request half: /v1/decisions has to be a case in
// validateRequestBody and on the Envoy route list, otherwise the gateway answers
// 501 "unknown request path" or never sends the request to the ext-proc.
func TestDecisions(t *testing.T) {
	t.Parallel()
	status, payload := postDecisions(t, `{"model": "`+modelName+`", "input": "Route this request", "questions": `+decisionsQuestions+`}`)

	require.Equal(t, http.StatusOK, status, "decisions should be routed, got: %s", payload)

	var resp struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Answers map[string]struct {
			Type   string  `json:"type"`
			Choice *string `json:"choice"`
		} `json:"answers"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.Equal(t, "decisions", resp.Object)
	assert.Equal(t, modelName, resp.Model, "engine should echo the model")
	require.Contains(t, resp.Answers, "pick")
	assert.Equal(t, "choice", resp.Answers["pick"].Type)
	assert.NotNil(t, resp.Answers["pick"].Choice, "a choice question should carry a choice")
	assert.Positive(t, resp.Usage.PromptTokens, "decisions reports prompt usage")
	assert.Zero(t, resp.Usage.CompletionTokens, "decisions generates no tokens")
	assert.Equal(t, resp.Usage.PromptTokens, resp.Usage.TotalTokens, "nothing is generated, so total == prompt")
}

// TestDecisionsObjectInput checks that "input" may be an object or array, not only
// a string: the gateway serializes it to JSON text for routing and must not reject it.
func TestDecisionsObjectInput(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"object": `{"load": [1, 2]}`,
		"array":  `["a", {"b": 2}]`,
	} {
		t.Run(name, func(t *testing.T) {
			status, payload := postDecisions(t, `{"model": "`+modelName+`", "input": `+input+`, "questions": `+decisionsQuestions+`}`)

			assert.Equal(t, http.StatusOK, status, "%s input should be routed, got: %s", name, payload)
		})
	}
}

// TestDecisionsResponseIsForwardedVerbatim covers the response half: the body has
// "model" and "usage", so /v1/decisions stays on the language (usage-metering)
// response path. The test pins that the engine's own fields survive it - a 200
// alone would not catch the body being replaced with an error.
func TestDecisionsResponseIsForwardedVerbatim(t *testing.T) {
	t.Parallel()
	status, payload := postDecisions(t, `{"model": "`+modelName+`", "input": "Route this request", "questions": `+decisionsQuestions+`}`)

	require.Equal(t, http.StatusOK, status, "unexpected status, got: %s", payload)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.Contains(t, resp, "answers")
	assert.Contains(t, resp, "model")
	assert.Contains(t, resp, "usage")
	assert.NotContains(t, resp, "error", "engine body must survive the response path untouched")
}

// TestDecisionsMissingModel checks the one field the gateway requires although
// SGLang treats it as optional: the model is what the router selects a pod with.
func TestDecisionsMissingModel(t *testing.T) {
	t.Parallel()
	status, payload := postDecisions(t, `{"input": "Route this request", "questions": `+decisionsQuestions+`}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing model should be rejected, got: %s", payload)
}

// TestDecisionsMissingQuestions checks the gateway-side guard: a body the engine
// would reject for lacking questions fails at the edge instead of being forwarded.
func TestDecisionsMissingQuestions(t *testing.T) {
	t.Parallel()
	status, payload := postDecisions(t, `{"model": "`+modelName+`", "input": "Route this request"}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing questions should be rejected, got: %s", payload)
}

// postPooling sends a raw request to /pooling. Like postTokenize, neither the
// openai-go client nor framework.SendPDRequest fits: /pooling is a vLLM endpoint
// served at the root rather than an OpenAI-compatible one under /v1, and
// SendPDRequest hardcodes /v1/chat/completions and treats a non-2xx as an error,
// while the missing-model case below expects a 400.
func postPooling(t *testing.T, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/pooling", bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, payload
}

// TestPooling covers the request half of the fix: /pooling has to be a case in
// validateRequestBody, otherwise the gateway answers 501 "unknown request path"
// before the request reaches an engine.
func TestPooling(t *testing.T) {
	t.Parallel()
	status, payload := postPooling(t, `{"model": "`+modelName+`", "input": "Say this is a test"}`)

	require.Equal(t, http.StatusOK, status, "pooling should be routed, got: %s", payload)

	var resp struct {
		Data []struct {
			Index  int64     `json:"index"`
			Object string    `json:"object"`
			Data   []float64 `json:"data"`
		} `json:"data"`
		Model string `json:"model"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.NotEmpty(t, resp.Data, "data should not be empty")
	assert.Equal(t, modelName, resp.Model, "engine should echo the model")
	assert.Positive(t, resp.Usage.PromptTokens, "pooling reports prompt usage")
	assert.Equal(t, resp.Usage.PromptTokens, resp.Usage.TotalTokens, "pooling generates no tokens, so total == prompt")
}

// TestPoolingResponseIsForwardedVerbatim covers the response half. Unlike
// /tokenize, the pooling response carries "model" and "usage", so /pooling stays
// on the language (usage-metering) response path: processLanguageResponse parses
// the usage and re-serializes the body. The test pins that the engine's own
// fields survive that path - a 200 alone would not catch the body being replaced
// with an ImmediateResponse error.
func TestPoolingResponseIsForwardedVerbatim(t *testing.T) {
	t.Parallel()
	status, payload := postPooling(t, `{"model": "`+modelName+`", "input": "Say this is a test"}`)

	require.Equal(t, http.StatusOK, status, "unexpected status, got: %s", payload)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.Contains(t, resp, "data")
	assert.Contains(t, resp, "model")
	assert.Contains(t, resp, "usage")
	assert.NotContains(t, resp, "error", "engine body must survive the response path untouched")
}

// TestPoolingChatForm covers vLLM's chat pooling form: PoolingChatRequest carries
// "messages" instead of "input". The gateway routes on "model" either way, and the
// routing message comes from the messages, like tokenize's chat form.
func TestPoolingChatForm(t *testing.T) {
	t.Parallel()
	status, payload := postPooling(t, `{"model": "`+modelName+`", "messages": [{"role": "user", "content": "Say this is a test"}]}`)

	require.Equal(t, http.StatusOK, status, "chat-form pooling should be routed, got: %s", payload)

	var resp struct {
		Data  []struct{} `json:"data"`
		Model string     `json:"model"`
	}
	require.NoError(t, json.Unmarshal(payload, &resp))
	assert.NotEmpty(t, resp.Data, "data should not be empty")
	assert.Equal(t, modelName, resp.Model, "engine should echo the model")
}

// TestPoolingMissingModel checks the one field the gateway itself requires. It
// has to reject the body rather than forward it, because the model is what the
// router selects a pod with.
func TestPoolingMissingModel(t *testing.T) {
	t.Parallel()
	status, payload := postPooling(t, `{"input": "Say this is a test"}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing model should be rejected, got: %s", payload)
}

// TestPoolingStreamRejected checks the gateway-side stream guard: pooling never
// streams, and the gateway rejects stream=true up front with a field-specific
// error instead of forwarding it to fail in the engine.
func TestPoolingStreamRejected(t *testing.T) {
	t.Parallel()
	status, payload := postPooling(t, `{"model": "`+modelName+`", "input": "Say this is a test", "stream": true}`)

	assert.Equal(t, http.StatusBadRequest, status, "stream=true should be rejected, got: %s", payload)
}

const systemOneQuestions = `{"team": {"type": "choice", "instructions": "Which team?", "criteria": {"billing": null, "support": "Bugs or integration problems"}}, "urgent": {"type": "noul", "instructions": "The customer needs an answer today."}}`

// postSystemOne sends a raw request to /v1/systemone. Like postDecisions, neither the
// openai-go client nor framework.SendPDRequest fits: /v1/systemone is an SGLang endpoint
// with its own body shape, and the error cases below expect a 400.
func postSystemOne(t *testing.T, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/systemone", bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, payload
}

// TestSystemOne covers the request half: /v1/systemone has to be a case in
// validateRequestBody and on the Envoy route list, otherwise the gateway answers
// 501 "unknown request path" or never sends the request to the ext-proc.
func TestSystemOne(t *testing.T) {
	t.Parallel()
	status, payload := postSystemOne(t, `{"model": "`+modelName+`", "state": "Stripe keeps failing", "questions": `+systemOneQuestions+`}`)

	require.Equal(t, http.StatusOK, status, "systemone should be routed, got: %s", payload)

	var resp struct {
		Model   string `json:"model"`
		Answers map[string]struct {
			Type   string   `json:"type"`
			Choice *string  `json:"choice"`
			Noul   *float64 `json:"noul"`
		} `json:"answers"`
		Usage struct {
			InputTokens  int64  `json:"input_tokens"`
			OutputTokens int64  `json:"output_tokens"`
			TotalTokens  *int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal(payload, &resp))

	// The engine reports the model that answered, which need not be the requested name.
	assert.NotEmpty(t, resp.Model)
	require.Contains(t, resp.Answers, "team")
	assert.Equal(t, "choice", resp.Answers["team"].Type)
	assert.NotNil(t, resp.Answers["team"].Choice, "a choice question should carry a choice")
	require.Contains(t, resp.Answers, "urgent")
	assert.Equal(t, "noul", resp.Answers["urgent"].Type)
	assert.NotNil(t, resp.Answers["urgent"].Noul, "a noul question should carry a probability")
	assert.Positive(t, resp.Usage.InputTokens, "systemone reports input usage")
	assert.Zero(t, resp.Usage.OutputTokens, "systemone generates no tokens")
	// The gateway derives a total for its own metering only; it must not add one to the body.
	assert.Nil(t, resp.Usage.TotalTokens, "the usage block should reach the client as the engine sent it")
}

// TestSystemOneStructuredState checks that "state" may be an object or array, not only
// a string: the gateway serializes it to JSON text for routing and must not reject it.
func TestSystemOneStructuredState(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]string{
		"object": `{"load": [1, 2]}`,
		"array":  `["a", {"b": 2}]`,
		// SGLang accepts an empty state on this route, so the gateway must not refuse it.
		"empty string": `""`,
	} {
		t.Run(name, func(t *testing.T) {
			status, payload := postSystemOne(t, `{"model": "`+modelName+`", "state": `+state+`, "questions": `+systemOneQuestions+`}`)

			assert.Equal(t, http.StatusOK, status, "%s state should be routed, got: %s", name, payload)
		})
	}
}

// TestSystemOneResponseIsForwardedVerbatim covers the response half: the body has
// "model" and "usage", so /v1/systemone stays on the language (usage-metering)
// response path. The test pins that the engine's own fields survive it - a 200
// alone would not catch the body being replaced with an error.
func TestSystemOneResponseIsForwardedVerbatim(t *testing.T) {
	t.Parallel()
	status, payload := postSystemOne(t, `{"model": "`+modelName+`", "state": "Stripe keeps failing", "questions": `+systemOneQuestions+`}`)

	require.Equal(t, http.StatusOK, status, "unexpected status, got: %s", payload)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.Contains(t, resp, "answers")
	assert.Contains(t, resp, "model")
	assert.Contains(t, resp, "usage")
	assert.NotContains(t, resp, "error", "engine body must survive the response path untouched")
}

// TestSystemOneMissingModel checks the one field the gateway requires although
// SGLang accepts any model name: the model is what the router selects a pod with.
func TestSystemOneMissingModel(t *testing.T) {
	t.Parallel()
	status, payload := postSystemOne(t, `{"state": "Stripe keeps failing", "questions": `+systemOneQuestions+`}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing model should be rejected, got: %s", payload)
}

// TestSystemOneMissingState checks the gateway-side guard: a body the engine would
// reject for lacking a state fails at the edge instead of being forwarded.
func TestSystemOneMissingState(t *testing.T) {
	t.Parallel()
	status, payload := postSystemOne(t, `{"model": "`+modelName+`", "questions": `+systemOneQuestions+`}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing state should be rejected, got: %s", payload)
}

// TestSystemOneBadQuestions checks that questions must be a non-empty map keyed by id.
// An array is the /v1/decisions shape, which a client may send here by mistake.
func TestSystemOneBadQuestions(t *testing.T) {
	t.Parallel()
	for name, questions := range map[string]string{
		"missing": ``,
		"empty":   `, "questions": {}`,
		"array":   `, "questions": [{"id": "team", "type": "yes_no", "question": "Is it?"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			status, payload := postSystemOne(t, `{"model": "`+modelName+`", "state": "Stripe keeps failing"`+questions+`}`)

			assert.Equal(t, http.StatusBadRequest, status, "%s questions should be rejected, got: %s", name, payload)
		})
	}
}

// postTokenize sends a raw request to /tokenize. Neither the openai-go client nor
// framework.SendPDRequest fits: /tokenize is a vLLM endpoint served at the root
// rather than an OpenAI-compatible one under /v1, so the SDK has no method for it,
// and SendPDRequest hardcodes /v1/chat/completions and treats a non-2xx as an
// error, while the missing-model case below expects a 400.
func postTokenize(t *testing.T, body string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/tokenize", bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, payload
}

// TestTokenize covers the request half of the fix: /tokenize has to be a case in
// validateRequestBody, otherwise the gateway answers 501 "unknown request path"
// before the request reaches an engine.
func TestTokenize(t *testing.T) {
	t.Parallel()
	status, payload := postTokenize(t, `{"model": "`+modelName+`", "prompt": "Say this is a test"}`)

	require.Equal(t, http.StatusOK, status, "tokenize should be routed, got: %s", payload)

	var resp struct {
		Tokens      []int64 `json:"tokens"`
		Count       int64   `json:"count"`
		MaxModelLen int64   `json:"max_model_len"`
	}
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.NotEmpty(t, resp.Tokens, "tokens should not be empty")
	assert.Equal(t, int64(len(resp.Tokens)), resp.Count, "count should match the number of tokens")
	assert.Positive(t, resp.MaxModelLen, "max_model_len should be reported")
}

// TestTokenizeResponseIsForwardedVerbatim covers the response half, which is the
// half that is easy to regress: the tokenize response carries neither "model" nor
// "usage", so if /tokenize is ever dropped from nonLanguagePrefixes then
// processLanguageResponse rejects the engine's body as an unknown response and
// replaces it with an ImmediateResponse 500. A 200 alone does not catch that -
// the body has to be the engine's own.
func TestTokenizeResponseIsForwardedVerbatim(t *testing.T) {
	t.Parallel()
	status, payload := postTokenize(t, `{"model": "`+modelName+`", "prompt": "Say this is a test"}`)

	require.Equal(t, http.StatusOK, status, "unexpected status, got: %s", payload)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(payload, &resp))

	assert.Contains(t, resp, "tokens")
	assert.Contains(t, resp, "count")
	assert.NotContains(t, resp, "model", "gateway must not add fields the engine did not send")
	assert.NotContains(t, resp, "usage", "tokenize does no generation, so there is no usage to report")
	assert.NotContains(t, resp, "error", "engine body must survive the response path untouched")
}

// TestTokenizeMissingModel checks the one field the gateway itself requires. It
// has to reject the body rather than forward it, because the model is what the
// router selects a pod with.
func TestTokenizeMissingModel(t *testing.T) {
	t.Parallel()
	status, payload := postTokenize(t, `{"prompt": "Say this is a test"}`)

	assert.Equal(t, http.StatusBadRequest, status, "missing model should be rejected, got: %s", payload)
}
