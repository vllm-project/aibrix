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

package util

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// setPrefixCacheIncludeTools forces the tools flag for one test and restores it afterwards.
func setPrefixCacheIncludeTools(t *testing.T, enabled bool) {
	t.Helper()
	previous := PrefixCacheIncludeTools.Load()
	PrefixCacheIncludeTools.Store(enabled)
	t.Cleanup(func() { PrefixCacheIncludeTools.Store(previous) })
}

func TestCombinePrefixText(t *testing.T) {
	tests := []struct {
		name                           string
		message, systemText, toolsText string
		want                           string
	}{
		{"system, tools and message", "msg", "sys", "tools", "sys tools msg"},
		{"system and message", "msg", "sys", "", "sys msg"},
		{"tools and message", "msg", "", "tools", "tools msg"},
		// With neither system text nor tools there is no prefix beyond the message itself,
		// which callers match separately, so the prefix text is empty.
		{"message only", "msg", "", "", ""},
		{"nothing", "", "", "", ""},
		{"system and tools without a message", "", "sys", "tools", "sys tools "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CombinePrefixText(tt.message, tt.systemText, tt.toolsText))
		})
	}
}

func TestRequestPromptText(t *testing.T) {
	tests := []struct {
		name  string
		field string
		want  string
	}{
		{"empty", ``, ""},
		{"only whitespace", "  \n\t ", ""},
		{"null", `null`, ""},
		{"surrounding whitespace is trimmed", `  "hello"  `, "hello"},
		{"plain string", `"hello world"`, "hello world"},
		{"empty string", `""`, ""},
		{"escaped string is decoded", `"line one\nline \"two\""`, "line one\nline \"two\""},
		{"unicode escape is decoded", `"café"`, "café"},
		{"text blocks are joined with a space", `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, "a b"},
		{"empty text blocks are skipped", `[{"type":"text","text":""},{"type":"text","text":"a"},{"type":"text","text":""},{"type":"text","text":"b"}]`, "a b"},
		{"empty array", `[]`, ""},
		{
			"a non-text block makes the whole array canonical JSON",
			`[{"type":"image","source":{"b":1,"a":2}},{"type":"text","text":"x"}]`,
			`[{"source":{"a":2,"b":1},"type":"image"},{"text":"x","type":"text"}]`,
		},
		{"object keys are sorted", `{"b":2,"a":1}`, `{"a":1,"b":2}`},
		{"nested object keys are sorted", `{"z":{"d":1,"c":2},"a":[{"y":1,"x":2}]}`, `{"a":[{"x":2,"y":1}],"z":{"c":2,"d":1}}`},
		{"output is compact", "{ \"a\" : 1,\n \"b\" : [ 1, 2 ] }", `{"a":1,"b":[1,2]}`},
		{"HTML characters are not escaped", `{"k":"<a&b>"}`, `{"k":"<a&b>"}`},
		{"numbers keep their spelling", `{"n":1.50,"m":1e3}`, `{"m":1e3,"n":1.50}`},
		{"invalid JSON falls back to the raw bytes", `{"a":`, `{"a":`},
		{"an array that is not text blocks is canonicalized", `[2,1]`, `[2,1]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RequestPromptText("req-1", json.RawMessage(tt.field)))
		})
	}
}

func TestRequestPromptText_KeyOrderDoesNotChangeTheText(t *testing.T) {
	a := RequestPromptText("req-1", json.RawMessage(`{"type":"doc","meta":{"a":1,"b":2}}`))
	b := RequestPromptText("req-1", json.RawMessage(`{"meta":{"b":2,"a":1},"type":"doc"}`))
	assert.Equal(t, a, b)
}

func TestCanonicalToolsText(t *testing.T) {
	setPrefixCacheIncludeTools(t, true)

	tests := []struct {
		name  string
		tools string
		want  string
	}{
		{"absent", ``, ""},
		{"only whitespace", "  \n", ""},
		{"null", `null`, ""},
		{"an empty array contributes nothing", `[]`, ""},
		{"an object is not a tool list", `{"type":"function"}`, ""},
		{"a string is not a tool list", `"tools"`, ""},
		{
			"keys are sorted at every level",
			`[{"type":"function","function":{"name":"f","parameters":{"z":1,"a":2}}}]`,
			`[{"function":{"name":"f","parameters":{"a":2,"z":1}},"type":"function"}]`,
		},
		{"surrounding whitespace is trimmed", "  [{\"b\":1,\"a\":2}]\n", `[{"a":2,"b":1}]`},
		{"HTML characters are not escaped", `[{"description":"a < b && c > d"}]`, `[{"description":"a < b && c > d"}]`},
		{"invalid JSON falls back to the bytes as sent", ` [{"type": `, `[{"type":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CanonicalToolsText("req-1", json.RawMessage(tt.tools)))
		})
	}
}

func TestCanonicalToolsText_KeyOrderDoesNotChangeTheText(t *testing.T) {
	setPrefixCacheIncludeTools(t, true)

	a := CanonicalToolsText("req-1", json.RawMessage(`[{"type":"function","function":{"name":"f","parameters":{"a":1,"b":2}}}]`))
	b := CanonicalToolsText("req-1", json.RawMessage(`[{"function":{"parameters":{"b":2,"a":1},"name":"f"},"type":"function"}]`))
	assert.NotEmpty(t, a)
	assert.Equal(t, a, b)
}

func TestCanonicalToolsText_DifferentToolsDiffer(t *testing.T) {
	setPrefixCacheIncludeTools(t, true)

	a := CanonicalToolsText("req-1", json.RawMessage(`[{"type":"function","function":{"name":"weather"}}]`))
	b := CanonicalToolsText("req-1", json.RawMessage(`[{"type":"function","function":{"name":"search"}}]`))
	assert.NotEqual(t, a, b)
}

func TestCanonicalToolsText_DisabledContributesNothing(t *testing.T) {
	setPrefixCacheIncludeTools(t, false)

	assert.Equal(t, "", CanonicalToolsText("req-1", json.RawMessage(`[{"type":"function","function":{"name":"f"}}]`)))
}
