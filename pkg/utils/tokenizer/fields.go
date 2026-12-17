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
	"fmt"
)

// forwardFields builds a tokenize request body: "model" when set, then each of keys
// that fields holds, with its value exactly as the client sent it. Nothing is
// re-encoded or defaulted, so the engine sees the same values as for the request
// itself; a key that is not listed is never sent.
func forwardFields(model string, fields map[string]json.RawMessage, keys []string) (json.RawMessage, error) {
	size := 2
	for _, key := range keys {
		size += len(key) + len(fields[key]) + 4
	}
	body := make([]byte, 0, size+len(model)+16)
	body = append(body, '{')
	if model != "" {
		name, err := json.Marshal(model)
		if err != nil {
			return nil, fmt.Errorf("failed to encode model name: %w", err)
		}
		body = append(body, `"model":`...)
		body = append(body, name...)
	}
	for _, key := range keys {
		value, ok := fields[key]
		if !ok {
			continue
		}
		if len(body) > 1 {
			body = append(body, ',')
		}
		// The keys are fixed ASCII names, so they need no escaping.
		body = append(body, '"')
		body = append(body, key...)
		body = append(body, '"', ':')
		body = append(body, value...)
	}
	return append(body, '}'), nil
}
