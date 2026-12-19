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

// fieldsOf decodes a request body into the top-level fields a router passes in
// TokenizeInput.Fields.
func fieldsOf(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &fields))
	return fields
}

func TestForwardFields(t *testing.T) {
	// Values keep their bytes as sent: spacing, key order inside objects, and an
	// integer too large for a float64.
	fields := fieldsOf(t, `{"model":"client-name","temperature":0.2,`+
		`"messages":[ {"role":"user", "content":"a < b"} ],`+
		`"chat_template_kwargs":{"z":1,"a":12345678901234567890}}`)

	body, err := forwardFields("served-model", fields, []string{"messages", "tools", "chat_template_kwargs"})
	require.NoError(t, err)
	// The adapter's model replaces the client's, keys go in list order, an absent
	// key is left out, and a key that is not listed is never sent.
	assert.Equal(t, `{"model":"served-model",`+
		`"messages":[ {"role":"user", "content":"a < b"} ],`+
		`"chat_template_kwargs":{"z":1,"a":12345678901234567890}}`, string(body))

	body, err = forwardFields("", fields, []string{"messages"})
	require.NoError(t, err)
	assert.Equal(t, `{"messages":[ {"role":"user", "content":"a < b"} ]}`, string(body))

	body, err = forwardFields(`a"b`, nil, []string{"messages"})
	require.NoError(t, err)
	assert.Equal(t, `{"model":"a\"b"}`, string(body))
}
