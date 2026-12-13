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

package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompletionRequestUnmarshalsVLLMParameters(t *testing.T) {
	var req ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],`+
		`"add_generation_prompt":false,"add_special_tokens":true,"return_token_strs":true}`), &req))
	assert.Len(t, req.Messages, 1)
	assert.Equal(t, "m", req.Model)
	require.NotNil(t, req.AddGenerationPrompt)
	assert.False(t, *req.AddGenerationPrompt)
	require.NotNil(t, req.AddSpecialTokens)
	assert.True(t, *req.AddSpecialTokens)
	require.NotNil(t, req.ReturnTokenStrings)
	assert.True(t, *req.ReturnTokenStrings)

	var plain ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), &plain))
	assert.Nil(t, plain.AddGenerationPrompt)
	assert.Nil(t, plain.AddSpecialTokens)
	assert.Nil(t, plain.ReturnTokenStrings)

	assert.Error(t, json.Unmarshal([]byte(`{"messages":`), &plain))
}
