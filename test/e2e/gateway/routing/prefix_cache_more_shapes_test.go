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
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
)

// TestPrefixCacheMoreShapes covers prompt shapes TestPrefixCacheInputStyles does not: a client
// rebuilding history (null members, dropped reasoning, an empty tool_calls, re-serialized tool
// arguments), text-part types, a long engine option or a chat audio object that only a later call
// carries, and the other APIs whose prompt the gateway reads (a system field, legacy functions,
// documents, embeddings, rerank, decisions, systemone).
//
// The long text of each style is the part a wrong key would move or drop. It sits at the start of
// the prompt text, so a follow-up that no longer shares it has no prefix match on the warm pod.
func TestPrefixCacheMoreShapes(t *testing.T) {
	runPrefixCacheStyles(t, prefixCacheMoreStyles(t, uuid.NewString()[:8]))
}

// TestPrefixCacheStyleKeysShareAPrefix checks the fixture itself, with no cluster: every
// follow-up's prefix-match key must start with its warm-up's key, and that key must be long
// enough for the router to store a block. A style that failed this would pass or fail the live
// test for the wrong reason.
func TestPrefixCacheStyleKeysShareAPrefix(t *testing.T) {
	b := util.NewPromptTextBuilder(util.DefaultPromptTextConfig())
	styles := append(prefixCacheStyles(t, "nonce"), prefixCacheMoreStyles(t, "nonce")...)
	for _, style := range styles {
		t.Run(style.name, func(t *testing.T) {
			warm := b.Build(style.name, prefixStyleBody(t, style.warm)).Key
			follow := b.Build(style.name, prefixStyleBody(t, style.follow)).Key
			require.Greater(t, len(warm), 128, "warm key %q", warm)
			require.True(t, strings.HasPrefix(follow, warm), "warm %q\nfollow %q", warm, follow)
		})
	}
}

func prefixCacheMoreStyles(t *testing.T, nonce string) []prefixCacheStyle {
	t.Helper()

	systemPrompt := func(style string) string {
		return "Run " + style + "-" + nonce + ". You are the on-call assistant for the checkout team. " +
			strings.Repeat("Keep answers short, cite the runbook section you rely on, and never invent metrics. ", 2)
	}
	msg := func(role string, content any) map[string]any {
		return map[string]any{"role": role, "content": content}
	}
	textPart := func(typ, text string) map[string]any {
		return map[string]any{"type": typ, "text": text}
	}
	chat := func(messages ...map[string]any) map[string]any {
		return map[string]any{"model": modelName, "max_tokens": 8, "messages": messages}
	}
	shortUser := msg("user", "What should I check first?")
	nextTurn := []map[string]any{shortUser, msg("assistant", "Look at the pool."), msg("user", "And then?")}

	var styles []prefixCacheStyle

	// input_text is the Responses part type; it renders as the same string.
	{
		text := systemPrompt("input-text")
		warm := chat(msg("user", text))
		follow := chat(msg("user", []any{textPart("input_text", text)}))
		styles = append(styles, prefixCacheStyle{"input-text", "/v1/chat/completions", warm, follow})
	}

	// Several text parts are the string they make, joined with newlines.
	{
		head := systemPrompt("joined-parts")
		tail := "Then compare error rates per pod and per zone before touching the deploy."
		warm := chat(msg("user", head+"\n"+tail))
		follow := chat(msg("user", []any{textPart("text", head), textPart("output_text", tail)}))
		styles = append(styles, prefixCacheStyle{"joined-parts", "/v1/chat/completions", warm, follow})
	}

	// A client adds null members when it resends a message. "audio" sorts ahead of "content",
	// so keeping the nulls would hide the prompt.
	{
		text := systemPrompt("null-members")
		warm := chat(msg("user", text))
		follow := chat(map[string]any{
			"role": "user", "content": text, "audio": nil, "refusal": nil, "name": nil,
		})
		styles = append(styles, prefixCacheStyle{"null-members", "/v1/chat/completions", warm, follow})
	}

	// vLLM returns reasoning on the latest assistant turn and clients drop it when they resend
	// the history. The long text is inside the tool call, after the reasoning keys.
	{
		text := systemPrompt("reasoning")
		call := func(withReasoning bool) map[string]any {
			m := map[string]any{
				"role": "assistant", "content": "ok",
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{
						"name": "get_pod_errors", "arguments": `{"service":` + strconv.Quote(text) + `}`,
					},
				}},
			}
			if withReasoning {
				m["reasoning"] = "thinking about the checkout errors"
				m["reasoning_content"] = "the same thought under the old field name"
			}
			return m
		}
		styles = append(styles, prefixCacheStyle{
			"reasoning", "/v1/chat/completions", chat(call(true)), chat(call(false)),
		})
	}

	// vLLM drops an empty tool_calls before rendering. The long text is the next message.
	{
		text := systemPrompt("empty-tool-calls")
		warm := chat(msg("assistant", "ok"), msg("user", text))
		follow := chat(map[string]any{"role": "assistant", "content": "ok", "tool_calls": []any{}}, msg("user", text))
		styles = append(styles, prefixCacheStyle{"empty-tool-calls", "/v1/chat/completions", warm, follow})
	}

	// content:null and a re-serialized arguments object are how clients rebuild a tool call.
	// The long text is inside the arguments, after content.
	{
		text := systemPrompt("rebuilt-tool-call")
		compact := `{"a":1,"z":` + strconv.Quote(text) + `}`
		spaced := `{ "z" : ` + strconv.Quote(text) + `, "a" : 1 }`
		call := func(args string, nullContent bool) map[string]any {
			m := map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "get_pod_errors", "arguments": args},
				}},
			}
			if nullContent {
				m["content"] = nil
			}
			return m
		}
		styles = append(styles, prefixCacheStyle{
			"rebuilt-tool-call", "/v1/chat/completions", chat(call(compact, true)), chat(call(spaced, false)),
		})
	}

	// Fields the engine renders ahead of the conversation, then a later turn. The long text is
	// that field, so dropping it or placing it after the messages leaves no prefix match.
	{
		text := systemPrompt("system-field")
		warm := chat(shortUser)
		warm["system"] = text
		follow := chat(nextTurn...)
		follow["system"] = text
		styles = append(styles, prefixCacheStyle{"system-field", "/v1/chat/completions", warm, follow})
	}
	{
		text := systemPrompt("functions")
		functions := []any{map[string]any{
			"name": "get_pod_errors", "description": text, "parameters": map[string]any{"type": "object"},
		}}
		warm := chat(shortUser)
		warm["functions"] = functions
		follow := chat(nextTurn...)
		follow["functions"] = functions
		styles = append(styles, prefixCacheStyle{"functions", "/v1/chat/completions", warm, follow})
	}
	{
		text := systemPrompt("documents")
		documents := []any{map[string]any{"title": "runbook", "text": text}}
		warm := chat(shortUser)
		warm["documents"] = documents
		follow := chat(nextTurn...)
		follow["documents"] = documents
		styles = append(styles, prefixCacheStyle{"documents", "/v1/chat/completions", warm, follow})
	}

	// The default e2e model is not SGLang, so tool_choice "none" must not drop the tools.
	// The long text is the tool description, which is ahead of the messages.
	{
		text := systemPrompt("tool-choice")
		tools := []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "get_pod_errors", "description": text,
		}}}
		warm := chat(shortUser)
		warm["tools"] = tools
		follow := chat(nextTurn...)
		follow["tools"] = tools
		follow["tool_choice"] = "none"
		styles = append(styles, prefixCacheStyle{"tool-choice", "/v1/chat/completions", warm, follow})
	}

	// A long engine option, and chat's audio reply settings, appear on a later turn only.
	// Either one sorts ahead of the messages if it is kept.
	{
		text := systemPrompt("later-options")
		grammar := strings.Repeat(`root ::= "x" ws `, 40)
		warm := chat(msg("user", text))
		follow := chat(msg("user", text), msg("assistant", "Next."), msg("user", "And then?"))
		follow["guided_grammar"] = grammar
		follow["audio"] = map[string]any{"voice": "alloy", "format": "wav"}
		styles = append(styles, prefixCacheStyle{"later-options", "/v1/chat/completions", warm, follow})
	}

	// Embeddings: sampling-style fields must not move the input, and a longer input extends it.
	{
		text := systemPrompt("embeddings")
		warm := map[string]any{"model": modelName, "input": text}
		follow := map[string]any{
			"model": modelName, "input": text + " Compare error rates per pod.",
			"encoding_format": "float", "dimensions": 8, "user": "e2e-" + nonce,
		}
		styles = append(styles, prefixCacheStyle{"embeddings", "/v1/embeddings", warm, follow})
	}

	// Rerank renders instruct, then the query, then the documents. top_n is not prompt text.
	{
		instruct := systemPrompt("rerank")
		warm := map[string]any{
			"model": modelName, "instruct": instruct, "query": "Which doc?",
			"documents": []string{"probes", "pool"},
		}
		follow := map[string]any{
			"model": modelName, "instruct": instruct, "query": "Which doc?",
			"documents": []string{"probes", "pool", "zones"}, "top_n": 2,
		}
		styles = append(styles, prefixCacheStyle{"rerank", "/v1/rerank", warm, follow})
	}

	// Decisions renders the input ahead of the questions. temperature is not prompt text.
	{
		input := systemPrompt("decisions")
		q1 := map[string]any{
			"id": "pick", "type": "choice", "question": "Which replica?",
			"options": []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}},
		}
		q2 := map[string]any{"id": "zone", "type": "yes_no", "question": "Is one zone worse?"}
		warm := map[string]any{"model": modelName, "input": input, "questions": []any{q1}}
		follow := map[string]any{
			"model": modelName, "input": input, "questions": []any{q1, q2}, "temperature": 0,
		}
		styles = append(styles, prefixCacheStyle{"decisions", "/v1/decisions", warm, follow})
	}

	// Systemone keeps state ahead of its question map. An unlisted field must not sort first.
	{
		// The same question map the systemone API test sends, which the mock accepts.
		const questionsJSON = `{"team":{"type":"choice","instructions":"Which team?",` +
			`"criteria":{"billing":null,"support":"Bugs or integration problems"}},` +
			`"urgent":{"type":"noul","instructions":"The customer needs an answer today."}}`
		var questions map[string]any
		require.NoError(t, json.Unmarshal([]byte(questionsJSON), &questions))
		state := systemPrompt("systemone")
		warm := map[string]any{"model": modelName, "state": state, "questions": questions}
		follow := map[string]any{
			"questions": questions, "state": state, "model": modelName, "user": "e2e-" + nonce,
		}
		styles = append(styles, prefixCacheStyle{"systemone", "/v1/systemone", warm, follow})
	}

	return styles
}
