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
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func buildPrompt(body string) PromptText {
	return NewPromptTextBuilder(DefaultPromptTextConfig()).Build("test", []byte(body))
}

// commonPrefix returns how many leading bytes a and b share.
func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func TestPromptText_ParametersDoNotChangeTheKey(t *testing.T) {
	base := buildPrompt(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	require.NotEmpty(t, base.Key)
	for name, body := range map[string]string{
		"sampling":       `{"model":"m","temperature":0.7,"top_p":0.9,"max_tokens":64,"seed":3,"n":2,"messages":[{"role":"user","content":"hello"}]}`,
		"stream":         `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`,
		"identifiers":    `{"model":"other","user":"alice","metadata":{"trace":"x"},"messages":[{"role":"user","content":"hello"}]}`,
		"ignored arrays": `{"model":"m","stop":["\n"],"messages":[{"role":"user","content":"hello"}]}`,
		"key order":      `{"messages":[{"content":"hello","role":"user"}],"model":"m"}`,
		"whitespace":     "{ \"model\" : \"m\" ,\n \"messages\" : [ { \"role\" : \"user\" , \"content\" : \"hello\" } ] }",
		"escapes":        `{"model":"m","messages":[{"role":"user","content":"\u0068\u0065\u006c\u006c\u006f"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, base.Key, buildPrompt(body).Key)
		})
	}
}

func TestPromptText_TurnsExtendTheKey(t *testing.T) {
	cases := map[string][2]string{
		"chat": {
			`{"model":"m","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"A"}]}`,
			`{"model":"m","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"},{"role":"user","content":"C"}]}`,
		},
		"messages": {
			`{"model":"m","system":"Be brief.","messages":[{"role":"user","content":[{"type":"text","text":"A"}]}]}`,
			`{"model":"m","system":"Be brief.","messages":[{"role":"user","content":[{"type":"text","text":"A"}]},{"role":"assistant","content":[{"type":"text","text":"B"}]},{"role":"user","content":"C"}]}`,
		},
		"responses": {
			`{"model":"m","instructions":"Be brief.","input":[{"role":"user","content":"A"}]}`,
			`{"model":"m","instructions":"Be brief.","input":[{"role":"user","content":"A"},{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"}]}`,
		},
		"completions": {
			`{"model":"m","prompt":"Once upon a time"}`,
			`{"model":"m","prompt":"Once upon a time there was a gateway"}`,
		},
		// Anthropic-style clients move cache_control to the newest block every turn.
		"moving cache_control": {
			`{"model":"m","messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ls","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x","cache_control":{"type":"ephemeral"}}]}]}`,
			`{"model":"m","messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ls","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]},{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"cat","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"y","cache_control":{"type":"ephemeral"}}]}]}`,
		},
	}
	for name, turns := range cases {
		t.Run(name, func(t *testing.T) {
			first, later := buildPrompt(turns[0]).Key, buildPrompt(turns[1]).Key
			require.NotEmpty(t, first)
			assert.True(t, strings.HasPrefix(later, first), "common prefix %d of %d\n first: %s\n later: %s",
				commonPrefix(first, later), len(first), first, later)
		})
	}
}

func TestPromptText_EquivalentFormsShareAKey(t *testing.T) {
	str := buildPrompt(`{"model":"m","messages":[{"role":"user","content":"hello world"}]}`)
	for name, body := range map[string]string{
		"one text part":       `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hello world"}]}]}`,
		"text part keys":      `{"model":"m","messages":[{"role":"user","content":[{"text":"hello world","type":"text"}]}]}`,
		"text part siblings":  `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hello world","cache_control":{"type":"ephemeral"},"annotations":[{"type":"file_citation"}],"logprobs":null}]}]}`,
		"responses part type": `{"model":"m","messages":[{"role":"user","content":[{"type":"input_text","text":"hello world"}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, str.Key, buildPrompt(body).Key)
		})
	}

	// Several text parts read as the string they make joined with newlines.
	joined := buildPrompt(`{"model":"m","messages":[{"role":"user","content":"A\nB"}]}`)
	parts := buildPrompt(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"A"},{"type":"text","text":"B"}]}]}`)
	assert.Equal(t, joined.Key, parts.Key)

	// An empty text part renders like an empty content string, which is dropped.
	empty := buildPrompt(`{"model":"m","messages":[{"role":"user","content":""}]}`)
	emptyPart := buildPrompt(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":""}]}]}`)
	assert.Equal(t, empty.Key, emptyPart.Key)

	// A document that carries an id or a title is not a text part: the sibling stays in the key.
	billing := buildPrompt(`{"model":"m","documents":[{"id":"d1","type":"text","title":"Billing","text":"See policy"}]}`)
	security := buildPrompt(`{"model":"m","documents":[{"id":"d2","type":"text","title":"Security","text":"See policy"}]}`)
	assert.NotEqual(t, billing.Key, security.Key)
	assert.Contains(t, billing.Key, `"id":"d1"`)
	assert.Contains(t, billing.Key, `"title":"Billing"`)
	assert.Contains(t, security.Key, `"title":"Security"`)
}

func TestPromptText_DifferentPromptsDiffer(t *testing.T) {
	image := func(data string) string {
		return `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}]}]}`
	}
	blob := func(seed byte) string {
		b := make([]byte, 2048)
		for i := range b {
			b[i] = seed + byte(i)
		}
		return base64.StdEncoding.EncodeToString(b)
	}
	imageA, imageB := buildPrompt(image(blob(1))), buildPrompt(image(blob(2)))
	assert.NotEqual(t, imageA.Key, imageB.Key, "different images must not share a key")
	assert.Less(t, len(imageA.Key), 300, "an image is a short hash, not its bytes")
	assert.Equal(t, "what is this?\n[blob]\nimage_url\nuser", imageA.Plain)
	assert.NotContains(t, imageA.Plain, "base64")

	// "content" sorts before "role", so the text part is held and rewound before the image
	// object is written. The image still starts on its own line.
	linked := buildPrompt(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"text","text":"again"},{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)
	assert.Equal(t, "what is this?\nagain\nhttps://x/a.png\nimage_url\nuser", linked.Plain)
	assert.Contains(t, linked.Key, `"url":"https://x/a.png"`)
	// A later message already has plain text, so the image object's own leading newline stands.
	follow := buildPrompt(`{"model":"m","messages":[{"role":"user","content":"A"},{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"https://x/a.png"}}]}]}`)
	assert.Equal(t, "A\nuser\nwhat is this?\nhttps://x/a.png\nimage_url\nuser", follow.Plain)

	for name, pair := range map[string][2]string{
		"role": {
			`{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"}]}`,
			`{"model":"m","messages":[{"role":"user","content":"A B"}]}`,
		},
		"tool call arguments": {
			`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}}]}]}`,
			`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"x\":2}"}}]}]}`,
		},
		"unknown item type": {
			`{"model":"m","input":[{"type":"custom_tool_call","call_id":"c","name":"apply_patch","input":"patch A"}]}`,
			`{"model":"m","input":[{"type":"custom_tool_call","call_id":"c","name":"apply_patch","input":"patch B"}]}`,
		},
		"rerank query": {
			`{"model":"m","query":"cats","documents":["a","b"]}`,
			`{"model":"m","query":"dogs","documents":["a","b"]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotEqual(t, buildPrompt(pair[0]).Key, buildPrompt(pair[1]).Key)
		})
	}
}

func TestPromptText_FieldRules(t *testing.T) {
	// The parts an engine renders first come first: a decisions input, then its questions.
	decisions := buildPrompt(`{"model":"m","questions":[{"id":"q"}],"input":"shared context"}`)
	assert.True(t, strings.HasPrefix(decisions.Key, `"input":"shared context",`), decisions.Key)

	// Only listed fields are kept: an unlisted field is dropped whatever its type or size.
	long := strings.Repeat("context ", 40)
	for _, extra := range []string{`"user":"alice"`, `"extra":"` + long + `"`, `"extra":["` + long + `"]`, `"extra":{"k":"` + long + `"}`} {
		assert.Equal(t, `"prompt":"x`, buildPrompt(`{"model":"m",`+extra+`,"prompt":"x"}`).Key, extra)
	}
	// Media fields hold prompt media as an array or a string; an object there is an option.
	for _, media := range []string{`"audio":["data:audio/wav;base64,AAAA"]`, `"images":"https://x/a.png"`, `"videos":["https://x/a.mp4"]`} {
		assert.Contains(t, buildPrompt(`{"model":"m",`+media+`,"prompt":"x"}`).Key, media, media)
	}
	assert.Equal(t, `"prompt":"x`, buildPrompt(`{"model":"m","audio":{"voice":"alloy"},"prompt":"x"}`).Key)

	// A prompt in an unlisted field gives no prompt text.
	assert.Equal(t, PromptText{}, buildPrompt(`{"model":"m","text":"`+long+`"}`))

	// Plain text of a plain completions prompt is that prompt, for KV-sync tokenization.
	assert.Equal(t, "Once upon a time", buildPrompt(`{"model":"m","max_tokens":5,"prompt":"Once upon a time"}`).Plain)

	// Nothing to keep, or not an object: no prompt text, never an error.
	for _, body := range []string{``, `{}`, `{"model":"m","max_tokens":5}`, `[1,2]`, `"text"`, `{"model":`, `not json`} {
		assert.Equal(t, PromptText{}, buildPrompt(body), "body %q", body)
	}
}

func TestPromptText_IncludeToolsFlag(t *testing.T) {
	previous := PrefixCacheIncludeTools.Load()
	t.Cleanup(func() { PrefixCacheIncludeTools.Store(previous) })

	body := `{"model":"m","tools":[{"name":"f"}],"messages":[{"role":"user","content":"A"}]}`
	PrefixCacheIncludeTools.Store(true)
	assert.Contains(t, buildPrompt(body).Key, `"tools":`)
	PrefixCacheIncludeTools.Store(false)
	assert.NotContains(t, buildPrompt(body).Key, `"tools":`)

	// "functions" is the legacy form of "tools": the flag covers both.
	legacy := `{"model":"m","functions":[{"name":"f"}],"messages":[{"role":"user","content":"A"}]}`
	PrefixCacheIncludeTools.Store(true)
	assert.Contains(t, buildPrompt(legacy).Key, `"functions":`)
	PrefixCacheIncludeTools.Store(false)
	assert.Equal(t, `"messages":[{"content":"A","role":"user"}`, buildPrompt(legacy).Key)
}

// An unlisted field that only some turns carry, such as an engine sampling parameter or a long
// grammar, must not move the conversation: the earlier turn's key stays a prefix of the later
// one, whatever the field's type or size.
func TestPromptText_UnlistedFieldDoesNotBreakTheTurnPrefix(t *testing.T) {
	first := buildPrompt(`{"model":"m","messages":[{"role":"user","content":"A"}]}`)
	grammar := strings.Repeat(`root ::= \"x\" ws `, 40) // well over any size cutoff
	for name, extra := range map[string]string{
		"stop_token_ids":    `"stop_token_ids":[7,9]`,
		"bad_words":         `"bad_words":["x"]`,
		"allowed_token_ids": `"allowed_token_ids":[1,2,3]`,
		"guided_choice":     `"guided_choice":["yes","no"]`,
		"unknown array":     `"x_vendor_option":[{"k":1}]`,
		"guided_grammar":    `"guided_grammar":"` + grammar + `"`,
		"guided_regex":      `"guided_regex":"` + grammar + `"`,
		"guided_json":       `"guided_json":"{\"type\":\"object\",\"description\":\"` + grammar + `\"}"`,
		"chat_template":     `"chat_template":"` + grammar + `"`,
		"unknown string":    `"x_vendor_option":"` + grammar + `"`,
		// OpenAI chat's "audio" object sets the reply voice; it is not prompt media.
		"chat audio options": `"audio":{"voice":"alloy","format":"wav"}`,
		"chat image options": `"images":{"size":"1024x1024"}`,
	} {
		t.Run(name, func(t *testing.T) {
			later := buildPrompt(`{"model":"m",` + extra + `,"messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"}]}`)
			assert.True(t, strings.HasPrefix(later.Key, first.Key), "first %q\nlater %q", first.Key, later.Key)
			assert.NotContains(t, later.Plain, "root ::=")
		})
	}
}

// Clients rebuild the history they send each turn, and some rebuild the same message differently
// from one turn to the next without changing what the engine renders: a null or empty member
// added or dropped, tool-call arguments re-serialized, reasoning dropped from older turns. The
// key must not change with them.
func TestPromptText_HistoryRebuildKeepsTheKey(t *testing.T) {
	const call = `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1,\"b\":[\"x\"]}"}}]}`
	for name, pair := range map[string][2]string{
		"null member added": {
			`{"role":"assistant","content":"B"}`,
			`{"role":"assistant","content":"B","refusal":null,"audio":null,"name":null}`,
		},
		"content null, empty or absent": {
			call,
			strings.Replace(call, `"content":null,`, `"content":"",`, 1),
		},
		"content absent": {
			call,
			strings.Replace(call, `"content":null,`, ``, 1),
		},
		"arguments re-serialized with spaces": {
			call,
			strings.Replace(call, `{\"a\":1,\"b\":[\"x\"]}`, `{\"a\": 1, \"b\": [\"x\"]}`, 1),
		},
		"arguments re-serialized in another key order": {
			call,
			strings.Replace(call, `{\"a\":1,\"b\":[\"x\"]}`, `{ \"b\" : [ \"x\" ], \"a\" : 1 }`, 1),
		},
		"reasoning dropped from history": {
			`{"role":"assistant","content":"B"}`,
			`{"role":"assistant","content":"B","reasoning_content":"thinking about B"}`,
		},
		// vLLM returns the reasoning as "reasoning"; "reasoning_content" is its deprecated name.
		"vLLM reasoning dropped from history": {
			`{"role":"assistant","content":"B"}`,
			`{"role":"assistant","content":"B","reasoning":"thinking about B"}`,
		},
		// vLLM drops an empty tool_calls before rendering the template.
		"empty tool_calls or none": {
			`{"role":"assistant","content":"B"}`,
			`{"role":"assistant","content":"B","tool_calls":[]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := func(msg string) string {
				return `{"model":"m","messages":[{"role":"user","content":"A"},` + msg + `,{"role":"user","content":"C"}]}`
			}
			assert.Equal(t, buildPrompt(body(pair[0])).Key, buildPrompt(body(pair[1])).Key)
		})
	}

	// Responses function_call items carry their arguments as a JSON string too.
	item := func(args string) string {
		return `{"model":"m","input":[{"role":"user","content":"A"},{"type":"function_call","call_id":"c1","name":"f","arguments":"` + args + `"}]}`
	}
	assert.Equal(t, buildPrompt(item(`{\"a\":1}`)).Key, buildPrompt(item(`{\"a\": 1}`)).Key)

	// Arguments that differ, or that are not a JSON object or array, still count as sent. Inside
	// parsed arguments every member counts: the template renders them.
	assert.NotEqual(t, buildPrompt(item(`{\"a\":1}`)).Key, buildPrompt(item(`{\"a\":2}`)).Key)
	for _, args := range []string{`{\"a\":\"\"}`, `{\"a\":null}`, `{\"a\":[]}`, `{\"reasoning\":\"r\"}`, `{\"reasoning_content\":\"r\"}`, `{\"type\":\"text\",\"text\":\"x\"}`} {
		assert.NotEqual(t, buildPrompt(item(`{}`)).Key, buildPrompt(item(args)).Key, args)
		assert.Contains(t, buildPrompt(item(args)).Key, `"arguments":{`, args)
	}
	// An array of text-shaped objects inside arguments keeps every sibling. Collapsing it would
	// make bold and italic, and a bare string, the same key.
	blocks := func(style string) string {
		return `{\"blocks\":[{\"type\":\"text\",\"text\":\"hi\",\"style\":\"` + style + `\"}]}`
	}
	bold := buildPrompt(item(blocks("bold"))).Key
	italic := buildPrompt(item(blocks("italic"))).Key
	assert.NotEqual(t, bold, italic)
	assert.Contains(t, bold, `"style":"bold"`)
	assert.Contains(t, italic, `"style":"italic"`)
	assert.NotEqual(t, bold, buildPrompt(item(`{\"blocks\":\"hi\"}`)).Key)
	for _, args := range []string{`not json`, `{\"a\":`, `42`, `\"text\"`} {
		assert.Contains(t, buildPrompt(item(args)).Key, `"arguments":"`, args)
	}
}

// RAG chat templates render documents ahead of the conversation, so a chat request's documents
// come before its messages and a later turn still extends the key. A rerank request keeps its
// query before its documents.
func TestPromptText_DocumentsBeforeTheConversation(t *testing.T) {
	docs := `"documents":[{"title":"runbook","text":"restart the pod"}]`
	first := buildPrompt(`{"model":"m",` + docs + `,"messages":[{"role":"user","content":"A"}]}`)
	later := buildPrompt(`{"model":"m",` + docs + `,"messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"}]}`)
	assert.True(t, strings.HasPrefix(later.Key, first.Key), "first %q\nlater %q", first.Key, later.Key)
	assert.True(t, strings.HasPrefix(first.Key, `"documents":`), first.Key)

	rerank := buildPrompt(`{"model":"m","documents":["d1","d2"],"query":"q"}`)
	assert.True(t, strings.HasPrefix(rerank.Key, `"query":"q","documents":`), rerank.Key)
}

// SGLang's rerank renders "instruct" as a leading system message, so it is prompt text and comes
// before the query and documents.
func TestPromptText_RerankInstruct(t *testing.T) {
	body := func(instruct string) string {
		return `{"model":"m","query":"q","documents":["d1","d2"]` + instruct + `}`
	}
	withInstruct := buildPrompt(body(`,"instruct":"Judge relevance for a support ticket."`))
	assert.True(t, strings.HasPrefix(withInstruct.Key, `"instruct":"Judge relevance for a support ticket.","query":"q","documents":`), withInstruct.Key)
	assert.NotEqual(t, withInstruct.Key, buildPrompt(body(`,"instruct":"Judge relevance for a sales lead."`)).Key)
	assert.Equal(t, `"query":"q","documents":["d1","d2"`, buildPrompt(body(``)).Key)
}

// SGLang renders only the tools tool_choice allows: none for "none", and only the named tool for a
// named choice. vLLM renders every tool by default, so the filter applies only when asked for.
func TestPromptText_ToolChoiceFiltersToolsForSGLang(t *testing.T) {
	const (
		toolF    = `{"type":"function","function":{"name":"f","description":"first"}}`
		toolG    = `{"type":"function","function":{"name":"g","description":"second"}}`
		messages = `"messages":[{"role":"user","content":"A"}]`
	)
	body := func(tools, choice string) string {
		b := `{"model":"m",` + messages
		if tools != "" {
			b += `,"tools":[` + tools + `]`
		}
		if choice != "" {
			b += `,"tool_choice":` + choice
		}
		return b + `}`
	}
	sglang := func(b string) string {
		return NewPromptTextBuilder(DefaultPromptTextConfig()).BuildWith("test", []byte(b), PromptTextOptions{ToolChoiceFiltersTools: true}).Key
	}

	noTools := sglang(body("", ""))
	assert.Equal(t, noTools, sglang(body(toolF+","+toolG, `"none"`)), "none renders no tools")
	assert.Equal(t, noTools, sglang(body(toolF+","+toolG, `{"type":"none"}`)), "Anthropic type none renders no tools")
	assert.Equal(t, sglang(body(toolG, "")), sglang(body(toolF+","+toolG, `{"type":"tool","name":"g"}`)),
		"Anthropic named tool renders only that tool")
	assert.Equal(t, sglang(body(toolG, "")), sglang(body(toolF+","+toolG, `{"type":"function","function":{"name":"g"}}`)),
		"a named tool renders only that tool")
	assert.Equal(t, noTools, sglang(body(toolF, `{"type":"function","function":{"name":"missing"}}`)),
		"a named tool that is not declared renders no tools")
	all := sglang(body(toolF+","+toolG, ""))
	for _, choice := range []string{`"auto"`, `"required"`} {
		assert.Equal(t, all, sglang(body(toolF+","+toolG, choice)), choice)
	}
	// An agent loop whose last call sets tool_choice "none" no longer matches the turns that had tools.
	assert.False(t, strings.HasPrefix(sglang(body(toolF, `"none"`)), sglang(body(toolF, ""))))

	// Without the option, as for vLLM, tool_choice does not change the key.
	assert.Equal(t, buildPrompt(body(toolF+","+toolG, "")).Key, buildPrompt(body(toolF+","+toolG, `"none"`)).Key)
	assert.Equal(t, buildPrompt(body(toolF+","+toolG, "")).Key,
		buildPrompt(body(toolF+","+toolG, `{"type":"function","function":{"name":"g"}}`)).Key)
	// The engine choice reaches the builder through BuildPromptTextForEngine.
	assert.Equal(t, noTools, BuildPromptTextForEngine("test", []byte(body(toolF, `"none"`)), "sglang").Key)
	assert.Contains(t, BuildPromptTextForEngine("test", []byte(body(toolF, `"none"`)), "vllm").Key, `"tools":`)
}

// One builder serves every request, so Build must be safe to call concurrently. Run with -race.
func TestPromptText_ConcurrentBuild(t *testing.T) {
	b := NewPromptTextBuilder(DefaultPromptTextConfig())
	bodies := benchmarkBodies()
	want := make(map[string]PromptText, len(bodies))
	for name, body := range bodies {
		want[name] = b.Build("seq", body)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				for name, body := range bodies {
					got := b.Build("concurrent", body)
					if w := want[name]; got.Key != w.Key || got.Plain != w.Plain || !slices.Equal(got.Media, w.Media) {
						t.Errorf("%s: concurrent Build differs from sequential", name)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestIsBlob(t *testing.T) {
	raw := make([]byte, 1024)
	for i := range raw {
		raw[i] = byte(i * 7)
	}
	b64 := base64.StdEncoding.EncodeToString(raw)
	assert.True(t, isBlob(b64))
	assert.True(t, isBlob("data:image/png;base64,"+b64[:300]))
	assert.True(t, isBlob("data:;base64,"+b64[:300]))
	assert.True(t, isBlob(mimeWrap(b64)), "RFC 2045 line wrapping is still a blob")
	assert.True(t, isBlob("data:image/png;base64,"+mimeWrap(b64)), "a line-wrapped data URI is a blob")
	assert.True(t, isBlob("data:image/png;base64,"+strings.ReplaceAll(mimeWrap(b64), "\n", "\r\n")), "CRLF-wrapped data URI is a blob")
	shortLines := "data:," + strings.Repeat("short\n", 50)
	assert.GreaterOrEqual(t, len(shortLines), dataURIMinBytes)
	assert.False(t, isBlob(shortLines), "a data: payload of short lines is text")
	// The break is prose below mimeLineMin and wrapping at that width.
	under := strings.Repeat("Ab1", 21) + "\n" + strings.Repeat("Ab1", 80)
	atMin := "x" + under
	assert.Equal(t, mimeLineMin-1, strings.IndexByte(under, '\n'))
	assert.Equal(t, mimeLineMin, strings.IndexByte(atMin, '\n'))
	assert.False(t, isBlob("data:,"+under), "a short first line is prose")
	assert.True(t, isBlob("data:,"+atMin), "a first line of mimeLineMin is wrapping")
	assert.False(t, isBlob(strings.Repeat("a", 4096)), "one kind of character is not encoded binary")
	sse := "data:{\"id\":\"cmpl-1\",\"choices\":[{\"text\":\"hi\"}]}\n" + strings.Repeat("token ", 40)
	assert.GreaterOrEqual(t, len(sse), dataURIMinBytes)
	assert.False(t, isBlob(sse), "an SSE line that starts with data: is text")
	assert.False(t, isBlob("data:,"+strings.Repeat("hello world ", 30)), "a data: payload of prose is text")
	assert.False(t, isBlob(strings.Repeat("Ab1\n", 400)), "short newline-delimited ids are text")
	assert.False(t, isBlob(strings.Repeat("ACGT", 1024)), "a DNA sequence is text")
	assert.False(t, isBlob(strings.Repeat("0123456789abcdef", 256)), "a hex dump is text")
	assert.False(t, isBlob(strings.Repeat("hello world ", 200)))
	assert.False(t, isBlob("data:short"))

	// Only the first base64BlobScanBytes are checked, so a large blob is not scanned in full.
	long := strings.Repeat(b64, (base64BlobScanBytes/len(b64))+2)
	assert.True(t, isBlob(long))
	assert.True(t, isBlob(long[:base64BlobScanBytes]+" then prose"), "a base64 head decides")
	assert.False(t, isBlob(long[:base64BlobScanBytes-1]+" then prose"))
	assert.False(t, isBlob(strings.Repeat("0123456789abcdef", 1<<16)), "a long hex dump is text")
}

// mimeWrap inserts a newline every 76 characters, as Python's base64.encodebytes does, and
// ends with a newline so the final line may be shorter than a MIME line.
func mimeWrap(s string) string {
	var b strings.Builder
	for len(s) > 76 {
		b.WriteString(s[:76])
		b.WriteByte('\n')
		s = s[76:]
	}
	b.WriteString(s)
	b.WriteByte('\n')
	return b.String()
}

func TestPromptText_IgnoredFieldDropsAListedField(t *testing.T) {
	cfg := DefaultPromptTextConfig()
	cfg.IgnoredFields = []string{"prompt"}
	got := NewPromptTextBuilder(cfg).Build("test", []byte(`{"prompt":"hello","messages":[{"role":"user","content":"A"}]}`))
	assert.NotContains(t, got.Key, `"prompt"`)
	assert.Contains(t, got.Key, `"content":"A"`)
}

func TestPromptText_DeepPayloadIsCopiedPastTheScanBudget(t *testing.T) {
	// A value wrapped many times is copied as sent once the scan budget is spent, so the
	// unsorted leaf survives. Canonicalizing every level would sort "a" ahead of "b".
	pad := strings.TrimSuffix(strings.Repeat("1,", 80000), ",")
	cur := `{"b":[` + pad + `],"a":2}`
	for range 30 {
		cur = `{"a":` + cur + `}`
	}
	got := buildPrompt(`{"model":"m","prompt":` + cur + `}`)
	assert.Contains(t, got.Key, `"b":[1,`)
	assert.NotContains(t, got.Key, `"a":2,"b":`)
}

// FuzzPromptText checks that any body is read without a panic, and that a turn appended to a
// conversation only extends the key.
func FuzzPromptText(f *testing.F) {
	f.Add(`{"role":"user","content":"hi"}`, `{"role":"assistant","content":[{"type":"text","text":"yo"}]}`)
	f.Add(`{"type":"function_call","name":"f","arguments":"{}"}`, `{"type":"x","y":[1,2,{"z":null}]}`)
	f.Add(`{"content":[{"type":"image_url","image_url":{"url":"data:,x"}}]}`, `{"a":"é"}`)
	b := NewPromptTextBuilder(DefaultPromptTextConfig())
	f.Fuzz(func(t *testing.T, first, second string) {
		one := fmt.Sprintf(`{"model":"m","temperature":1,"messages":[%s]}`, first)
		two := fmt.Sprintf(`{"model":"m","temperature":1,"messages":[%s,%s]}`, first, second)
		keyOne := b.Build("fuzz", []byte(one)).Key
		keyTwo := b.Build("fuzz", []byte(two)).Key
		_ = b.Build("fuzz", []byte(first))
		if keyOne == "" || keyTwo == "" {
			return // not valid JSON
		}
		if !strings.HasPrefix(keyTwo, keyOne) {
			t.Fatalf("appending a turn changed the key prefix:\n one: %s\n two: %s", keyOne, keyTwo)
		}
	})
}

func benchmarkBodies() map[string][]byte {
	turn := `{"role":"user","content":"Summarize the design of the gateway's prefix cache in three sentences."},` +
		`{"role":"assistant","content":"The gateway hashes each request's prompt in blocks and routes to the pod holding the longest matching prefix."},`
	image := base64.StdEncoding.EncodeToString(make([]byte, 512<<10))
	tools := `[{"type":"function","function":{"name":"get_weather","description":"Get the weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]`
	return map[string][]byte{
		"chat-short":   []byte(`{"model":"m","temperature":0.2,"messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"hello"}]}`),
		"chat-50turns": []byte(`{"model":"m","tools":` + tools + `,"messages":[` + strings.Repeat(turn, 50) + `{"role":"user","content":"and then?"}]}`),
		"chat-image":   []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + image + `"}}]}]}`),
		"completions":  []byte(`{"model":"m","max_tokens":16,"prompt":"` + strings.Repeat("lorem ipsum dolor sit amet ", 4000) + `"}`),
	}
}

func BenchmarkBuildPromptText(b *testing.B) {
	builder := NewPromptTextBuilder(DefaultPromptTextConfig())
	for name, body := range benchmarkBodies() {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = builder.Build("bench", body)
			}
		})
	}
}

func mediaBuilder() *PromptTextBuilder {
	cfg := DefaultPromptTextConfig()
	cfg.MediaPartWeights = map[string]float64{"image_url": 0.25, "audio_url": 0.5, "video_url": 0.75}
	return NewPromptTextBuilder(cfg)
}

func chatBody(messages string) string {
	return `{"model":"m","messages":` + messages + `}`
}

func imagePart(url string) string {
	return `{"type":"image_url","image_url":{"url":"` + url + `"}}`
}

func textPart(text string) string {
	return `{"type":"text","text":"` + text + `"}`
}

// mediaSpans returns the key text of every media ref, after checking that the refs are in
// order, do not overlap and each span one object.
func mediaSpans(t *testing.T, p PromptText) []string {
	t.Helper()
	spans := make([]string, 0, len(p.Media))
	prev := 0
	for _, ref := range p.Media {
		require.GreaterOrEqual(t, ref.Start, prev, "media refs must be in order and not overlap")
		require.LessOrEqual(t, ref.End, len(p.Key))
		span := p.Key[ref.Start:ref.End]
		require.True(t, strings.HasPrefix(span, "{") && strings.HasSuffix(span, "}"), "media ref must span an object: %q", span)
		spans = append(spans, span)
		prev = ref.End
	}
	return spans
}

func TestPromptTextMedia_Offsets(t *testing.T) {
	unweighted := DefaultPromptTextConfig()
	unweighted.MediaPartWeights = nil
	plainBuilder := NewPromptTextBuilder(unweighted)
	const (
		a = `{"image_url":{"url":"https://x.com/a.jpg"},"type":"image_url"}`
		b = `{"image_url":{"url":"https://x.com/b.jpg"},"type":"image_url"}`
		v = `{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}}`
	)
	video := `{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}}`
	for _, tc := range []struct {
		name, messages string
		want           []string
	}{
		{"image only", `[{"role":"user","content":[` + imagePart("https://x.com/a.jpg") + `]}]`, []string{a}},
		{"text then image", `[{"role":"user","content":[` + textPart("Analyze") + `,` + imagePart("https://x.com/a.jpg") + `]}]`, []string{a}},
		{"two texts then image", `[{"role":"user","content":[` + textPart("one") + `,` + textPart("two") + `,` + imagePart("https://x.com/a.jpg") + `]}]`, []string{a}},
		{"image text image", `[{"role":"user","content":[` + imagePart("https://x.com/a.jpg") + `,` + textPart("vs") + `,` + imagePart("https://x.com/b.jpg") + `]}]`, []string{a, b}},
		{"text video text image", `[{"role":"user","content":[` + textPart("A") + `,` + video + `,` + textPart("B") + `,` + imagePart("https://x.com/b.jpg") + `]}]`, []string{v, b}},
		{
			"media in several messages",
			`[{"role":"system","content":"sys"},{"role":"user","content":[` + textPart("A") + `,` + imagePart("https://x.com/a.jpg") + `]},{"role":"assistant","content":"cat"},{"role":"user","content":[` + textPart("B") + `,` + imagePart("https://x.com/b.jpg") + `]}]`,
			[]string{a, b},
		},
		{"string-form URL", `[{"role":"user","content":[{"type":"image_url","image_url":"https://x.com/a.jpg"}]}]`, []string{`{"image_url":"https://x.com/a.jpg","type":"image_url"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := chatBody(tc.messages)
			p := mediaBuilder().Build("test", []byte(body))
			assert.Equal(t, tc.want, mediaSpans(t, p))
			// Recording media does not change the key or the plain text.
			plain := plainBuilder.Build("test", []byte(body))
			assert.Equal(t, plain.Key, p.Key)
			assert.Equal(t, plain.Plain, p.Plain)
		})
	}
}

func TestPromptTextMedia_NotRecorded(t *testing.T) {
	blob := base64.StdEncoding.EncodeToString(make([]byte, 2048))
	for name, body := range map[string]string{
		"weighting off":                 "",
		"tool schema shaped like media": `{"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"image_url","image_url":{"url":"https://x.com/t"}}}}],"messages":[{"role":"user","content":"hi"}]}`,
		"data URI":                      chatBody(`[{"role":"user","content":[` + imagePart("data:image/png;base64,"+blob) + `]}]`),
		"short data URI":                chatBody(`[{"role":"user","content":[` + imagePart("data:,x") + `]}]`),
		"uppercase data URI":            chatBody(`[{"role":"user","content":[` + imagePart("DATA:image/png;base64,"+blob) + `]}]`),
		"mixed-case short data URI":     chatBody(`[{"role":"user","content":[` + imagePart("Data:,x") + `]}]`),
		"inline audio":                  chatBody(`[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + blob + `","format":"wav"}}]}]`),
		"unweighted part type":          chatBody(`[{"role":"user","content":[{"type":"file","file":{"url":"https://x.com/f.pdf"}}]}]`),
		"media outside content":         chatBody(`[{"role":"user","content":"hi","extra":` + imagePart("https://x.com/a.jpg") + `}]`),
		"media outside messages":        `{"prompt":[` + imagePart("https://x.com/a.jpg") + `]}`,
		"empty URL":                     chatBody(`[{"role":"user","content":[` + imagePart("") + `]}]`),
	} {
		t.Run(name, func(t *testing.T) {
			if body == "" {
				cfg := DefaultPromptTextConfig()
				cfg.MediaPartWeights = nil
				p := NewPromptTextBuilder(cfg).Build("test", []byte(chatBody(`[{"role":"user","content":[`+imagePart("https://x.com/a.jpg")+`]}]`)))
				assert.Nil(t, p.Media)
				return
			}
			assert.Empty(t, mediaBuilder().Build("test", []byte(body)).Media)
		})
	}
}

func TestPromptTextMedia_Identity(t *testing.T) {
	id := func(part string) uint64 {
		p := mediaBuilder().Build("test", []byte(chatBody(`[{"role":"user","content":[`+part+`]}]`)))
		require.Len(t, p.Media, 1)
		return p.Media[0].ID
	}
	base := id(imagePart("https://b.s3.amazonaws.com/cat.jpg?X-Amz-Date=1&X-Amz-Signature=abc"))
	assert.Equal(t, base, id(imagePart("HTTPS://B.s3.amazonaws.com:443/cat.jpg?X-Amz-Signature=def&X-Amz-Date=2")),
		"re-signed URL, other case and default port are one image")
	assert.Equal(t, base, id(imagePart("https://b.s3.amazonaws.com/cat.jpg")), "the signature is not part of the identity")
	assert.NotEqual(t, base, id(imagePart("https://b.s3.amazonaws.com/dog.jpg")), "another path is another image")
	assert.NotEqual(t, base, id(imagePart("http://b.s3.amazonaws.com/cat.jpg")), "http and https stay apart")
	assert.NotEqual(t, base, id(`{"type":"image_url","image_url":{"url":"https://b.s3.amazonaws.com/cat.jpg","detail":"high"}}`),
		"a processing option such as detail keeps parts apart")
	assert.NotEqual(t, base, id(`{"type":"video_url","video_url":{"url":"https://b.s3.amazonaws.com/cat.jpg"}}`),
		"the part type is part of the identity")
	assert.NotEqual(t, id(imagePart("https://x.com/a.jpg?w=256")), id(imagePart("https://x.com/a.jpg?w=1024")),
		"a content query parameter keeps parts apart")
}

func TestPromptTextMedia_Weights(t *testing.T) {
	body := chatBody(`[{"role":"user","content":[` + imagePart("https://x.com/a.jpg") +
		`,{"type":"audio_url","audio_url":{"url":"https://x.com/a.wav"}},{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}}]}]`)
	p := mediaBuilder().Build("test", []byte(body))
	require.Len(t, p.Media, 3)
	assert.Equal(t, []float64{0.25, 0.5, 0.75}, []float64{p.Media[0].Weight, p.Media[1].Weight, p.Media[2].Weight})

	cfg := DefaultPromptTextConfig()
	cfg.MediaPartWeights = map[string]float64{"image_url": 0, "audio_url": 1, "video_url": 0.75}
	p = NewPromptTextBuilder(cfg).Build("test", []byte(body))
	require.Len(t, p.Media, 1, "a weight of 0 or 1 is not a share; only the video is weighted")
	assert.Equal(t, 0.75, p.Media[0].Weight)
}

func TestPromptTextMedia_DefaultWeights(t *testing.T) {
	t.Setenv(envMediaWeightImage, "")
	t.Setenv(envMediaWeightAudio, "")
	t.Setenv(envMediaWeightVideo, "")
	t.Setenv(constants.EnvPrefixCacheUseRemoteTokenizer, "false")
	t.Setenv(constants.EnvPrefixCacheKVEventSyncEnabled, "false")
	body := chatBody(`[{"role":"user","content":[` + imagePart("https://x.com/a.jpg") +
		`,{"type":"audio_url","audio_url":{"url":"https://x.com/a.wav"}},{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}}]}]`)
	for name, cfg := range map[string]PromptTextConfig{
		"default":     DefaultPromptTextConfig(),
		"environment": PromptTextConfigFromEnv(),
	} {
		t.Run(name, func(t *testing.T) {
			p := NewPromptTextBuilder(cfg).Build("test", []byte(body))
			require.Len(t, p.Media, 3)
			assert.Equal(t, []float64{0.90, 0.90, 0.90},
				[]float64{p.Media[0].Weight, p.Media[1].Weight, p.Media[2].Weight})

			cfg.MediaPartWeights = nil
			plain := NewPromptTextBuilder(cfg).Build("test", []byte(body))
			assert.Empty(t, plain.Media)
			assert.Equal(t, plain.Key, p.Key)
			assert.Equal(t, plain.Plain, p.Plain)
		})
	}
}

func TestValidMediaRefs(t *testing.T) {
	p := mediaBuilder().Build("test", []byte(chatBody(`[{"role":"user","content":[`+imagePart("https://x.com/a.jpg")+`,`+imagePart("https://x.com/b.jpg")+`]}]`)))
	require.Len(t, p.Media, 2)
	key := []byte(p.Key)
	assert.True(t, validMediaRefs(p.Media, key))

	shifted := append(p.Media[:0:0], p.Media...)
	shifted[0].Start++
	assert.False(t, validMediaRefs(shifted, key), "a ref that does not start on an object")

	swapped := append(p.Media[:0:0], p.Media[1], p.Media[0])
	assert.False(t, validMediaRefs(swapped, key), "refs out of order")

	past := append(p.Media[:0:0], p.Media...)
	past[1].End = len(key) + 1
	assert.False(t, validMediaRefs(past, key), "a ref past the key")
}

func TestPromptTextMedia_ProcessingOptions(t *testing.T) {
	video := `[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}},{"type":"text","text":"Summarize."}]}]`
	build := func(options string) PromptText {
		p := mediaBuilder().Build("test", []byte(`{"model":"m",`+options+`"messages":`+video+`}`))
		require.Len(t, p.Media, 1)
		return p
	}
	base := build("")
	frames16 := build(`"media_io_kwargs":{"video":{"num_frames":16,"fps":2}},`)
	frames128 := build(`"media_io_kwargs":{"video":{"num_frames":128,"fps":2}},`)
	reordered := build(`"media_io_kwargs" : { "video" : { "fps" : 2 , "num_frames" : 16 } },`)
	processor := build(`"mm_processor_kwargs":{"max_pixels":1003520},`)

	assert.NotEqual(t, frames16.Media[0].ID, frames128.Media[0].ID, "another frame count is another video to the engine")
	assert.Equal(t, frames16.Media[0].ID, reordered.Media[0].ID, "key order and spacing do not change the options")
	assert.NotEqual(t, base.Media[0].ID, frames16.Media[0].ID, "options set differ from none")
	assert.NotEqual(t, base.Media[0].ID, processor.Media[0].ID, "processor options are part of the identity")
	assert.NotEqual(t, frames16.Media[0].ID, processor.Media[0].ID)
	assert.Equal(t, base.Media[0].ID, build(`"media_io_kwargs":null,"mm_processor_kwargs":{},`).Media[0].ID,
		"null and {} options are no options")

	// The options are not prompt text: the key stays the same.
	assert.Equal(t, base.Key, frames128.Key)
	assert.Equal(t, base.Key, processor.Key)
}

func TestPromptTextMedia_OptionsScopedByModality(t *testing.T) {
	messages := `[{"role":"user","content":[` + imagePart("https://x.com/a.jpg") +
		`,{"type":"audio_url","audio_url":{"url":"https://x.com/a.wav"}},{"type":"video_url","video_url":{"url":"https://x.com/v.mp4"}}]}]`
	// ids returns the identities of the image, the audio clip and the video.
	ids := func(options string) [3]uint64 {
		p := mediaBuilder().Build("test", []byte(`{"model":"m",`+options+`"messages":`+messages+`}`))
		require.Len(t, p.Media, 3)
		return [3]uint64{p.Media[0].ID, p.Media[1].ID, p.Media[2].ID}
	}
	base := ids("")
	for name, tc := range map[string]struct {
		options string
		changed [3]bool // image, audio, video
	}{
		"video io options":        {`"media_io_kwargs":{"video":{"num_frames":16}},`, [3]bool{false, false, true}},
		"image io options":        {`"media_io_kwargs":{"image":{"image_mode":"L"}},`, [3]bool{true, false, false}},
		"video processor options": {`"mm_processor_kwargs":{"videos_kwargs":{"fps":2}},`, [3]bool{false, false, true}},
		"image processor options": {`"mm_processor_kwargs":{"images_kwargs":{"max_pixels":1}},`, [3]bool{true, false, false}},
		"audio processor options": {`"mm_processor_kwargs":{"audio_kwargs":{"sampling_rate":1}},`, [3]bool{false, true, false}},
		"shared processor option": {`"mm_processor_kwargs":{"max_pixels":1},`, [3]bool{true, true, true}},
	} {
		got := ids(tc.options)
		for i, kind := range []string{"image", "audio", "video"} {
			assert.Equal(t, tc.changed[i], got[i] != base[i], "%s: %s identity changed", name, kind)
		}
	}

	frames := func(n string) [3]uint64 {
		return ids(`"media_io_kwargs":{"video":{"num_frames":` + n + `}},"mm_processor_kwargs":{"max_pixels":1},`)
	}
	assert.Equal(t, frames("16")[0], frames("32")[0], "the image stays put while the video's frame count changes")
	assert.NotEqual(t, frames("16")[2], frames("32")[2])
}

func TestPromptTextMedia_OptionsKeepEmptyValues(t *testing.T) {
	id := func(imageOptions string) uint64 {
		p := mediaBuilder().Build("test", []byte(`{"media_io_kwargs":{"image":`+imageOptions+`},"messages":[{"role":"user","content":[`+
			imagePart("https://x.com/a.jpg")+`]}]}`))
		require.Len(t, p.Media, 1)
		return p.Media[0].ID
	}
	omitted := id(`{}`)
	// An engine reads each of these as a value, such as vLLM keeping the alpha channel for a
	// null "image_mode" instead of converting to RGB.
	for _, options := range []string{
		`{"image_mode":null}`,
		`{"image_mode":""}`,
		`{"rgba_background_color":[]}`,
		`{"reasoning":"a member the prompt text ignores"}`,
	} {
		assert.NotEqual(t, omitted, id(options), "%s differs from no options", options)
	}
}
