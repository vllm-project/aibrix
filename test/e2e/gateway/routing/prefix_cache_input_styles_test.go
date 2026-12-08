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
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxPrefixStyleMisses is how many follow-up requests in one prefix-cache style test may route
// away from their warm pod. A single reroute is tolerated for the reasons TestMultiTurnConversation
// gives (the load-imbalance gate and the stddev filter can override a match). With three mock pods,
// a router that ignored the prefix would send about two thirds of the follow-ups elsewhere.
const maxPrefixStyleMisses = 1

// prefixCacheStyle is one way clients commonly shape a request: a warm-up request, then the
// request a client of that shape sends next, which must share the warm-up's prompt prefix.
type prefixCacheStyle struct {
	name   string
	path   string
	warm   any
	follow any // a []byte is sent as is; anything else is JSON-encoded
}

// TestPrefixCacheInputStyles checks prefix-cache affinity across the request shapes clients send
// most: chat with a system prompt, text parts instead of a string, reordered keys and escapes,
// sampling parameters that change between calls, a growing conversation, an agent loop with tools
// and tool results, an Anthropic-style cache_control marker that moves to the newest block, an
// inline image, a parameter array that only a later call carries, and a growing completions prompt.
//
// Each style starts its prompt with its own tag, so the warm-up requests of different styles do
// not share a prefix and spread over the pods. Where a style tests an equivalence (string and text
// parts, key order, sampling parameters, cache_control, a later parameter array), the part that
// differs sits at the start of the prompt text, so a routing text that failed to treat the two
// requests as the same prompt would leave the follow-up with almost no match on the warm pod.
//
// All warm-ups are sent first and the follow-ups after one prefixCacheWarmUpDelay, so the gateway
// replicas have synced their prefix-cache state before any follow-up is routed.
func TestPrefixCacheInputStyles(t *testing.T) {
	runPrefixCacheStyles(t, prefixCacheStyles(t, uuid.NewString()[:8]))
}

// runPrefixCacheStyles warms every style, waits for the gateway replicas to sync, then checks
// that each follow-up returns to its warm pod.
func runPrefixCacheStyles(t *testing.T, styles []prefixCacheStyle) {
	t.Helper()

	warmPods := make([]string, len(styles))
	for i, style := range styles {
		warmPods[i] = postForTargetPod(t, style.path, style.warm)
		t.Logf("%s: warm-up routed to %s", style.name, warmPods[i])
	}

	time.Sleep(prefixCacheWarmUpDelay)

	var missed []string
	for i, style := range styles {
		pod := postForTargetPod(t, style.path, style.follow)
		if pod == warmPods[i] {
			t.Logf("%s: follow-up routed to warm pod %s", style.name, pod)
			continue
		}
		t.Logf("%s: follow-up routed to %s, not warm pod %s", style.name, pod, warmPods[i])
		missed = append(missed, fmt.Sprintf("%s (warm %s, follow-up %s)", style.name, warmPods[i], pod))
	}

	assert.LessOrEqual(t, len(missed), maxPrefixStyleMisses,
		"prefix-cache affinity broke for %d of %d request styles: %s",
		len(missed), len(styles), strings.Join(missed, "; "))
}

func prefixCacheStyles(t *testing.T, nonce string) []prefixCacheStyle {
	t.Helper()

	// Every prompt part is well over the 128-byte minimum the other prefix-cache tests use.
	systemPrompt := func(tag string) string {
		return "Run " + tag + ". You are the on-call assistant for the checkout team. " +
			strings.Repeat("Keep answers short, cite the runbook section you rely on, and never invent metrics. ", 2)
	}
	const (
		question = "The checkout service returns HTTP 503 for about two percent of requests since the last " +
			"deploy, mostly from one zone. 这是前缀缓存路由测试。 What should I check first?"
		answer = "Start with the readiness probes and the connection pool limits of the checkout pods, then " +
			"compare error rates per pod and per zone to see whether one replica is responsible."
		followUp = "Readiness probes are green and the connection pool is far from saturated. The errors " +
			"come from a single pod. What should I look at next?"
	)

	msg := func(role string, content any) map[string]any {
		return map[string]any{"role": role, "content": content}
	}
	textPart := func(text string) map[string]any {
		return map[string]any{"type": "text", "text": text}
	}
	cachedTextPart := func(text string) map[string]any {
		return map[string]any{"type": "text", "text": text, "cache_control": map[string]any{"type": "ephemeral"}}
	}
	chat := func(messages ...map[string]any) map[string]any {
		return map[string]any{"model": modelName, "max_tokens": 8, "messages": messages}
	}
	with := func(body, extra map[string]any) map[string]any {
		out := maps.Clone(body)
		maps.Copy(out, extra)
		return out
	}
	tag := func(style string) string { return style + "-" + nonce }

	var styles []prefixCacheStyle

	// The same request again: the baseline.
	{
		sys := systemPrompt(tag("repeat"))
		body := chat(msg("system", sys), msg("user", question))
		styles = append(styles, prefixCacheStyle{"repeat", "/v1/chat/completions", body, body})
	}

	// Sampling parameters, identifiers and stop sequences that differ between calls.
	{
		sys := systemPrompt(tag("sampling-params"))
		body := chat(msg("system", sys), msg("user", question))
		styles = append(styles, prefixCacheStyle{"sampling-params", "/v1/chat/completions", body, with(body, map[string]any{
			"max_tokens": 16, "temperature": 0.2, "top_p": 0.9, "seed": 7, "presence_penalty": 0.1,
			"frequency_penalty": 0.1, "stop": []string{"\n\n"}, "user": "e2e-" + nonce,
		})})
	}

	// The same text sent as a string, then as text parts, as SDKs and agent frameworks mix them.
	{
		sys := systemPrompt(tag("text-parts"))
		warm := chat(msg("system", sys), msg("user", question))
		follow := chat(msg("system", []any{textPart(sys)}), msg("user", []any{textPart(question)}))
		styles = append(styles, prefixCacheStyle{"text-parts", "/v1/chat/completions", warm, follow})
	}

	// The same request with other key order, indentation and \u escapes, as another client
	// library writes it.
	{
		sys := systemPrompt(tag("key-order"))
		warm := chat(msg("system", sys), msg("user", question))
		follow := []byte(fmt.Sprintf("{\n  \"model\": %s,\n  \"messages\": [\n"+
			"    {\"role\": \"system\", \"content\": %s},\n"+
			"    {\"role\": \"user\", \"content\": %s}\n  ],\n  \"max_tokens\": 8\n}",
			strconv.QuoteToASCII(modelName), strconv.QuoteToASCII(sys), strconv.QuoteToASCII(question)))
		styles = append(styles, prefixCacheStyle{"key-order", "/v1/chat/completions", warm, follow})
	}

	// A conversation that grows by a turn.
	{
		sys := systemPrompt(tag("multi-turn"))
		warm := chat(msg("system", sys), msg("user", question))
		follow := chat(msg("system", sys), msg("user", question), msg("assistant", answer), msg("user", followUp))
		styles = append(styles, prefixCacheStyle{"multi-turn", "/v1/chat/completions", warm, follow})
	}

	// An agent loop: tools, then an assistant tool call and its result.
	{
		sys := systemPrompt(tag("tools"))
		tools := []any{map[string]any{"type": "function", "function": map[string]any{
			"name":        "get_pod_errors",
			"description": "Error counts per pod of a service over the last hour, grouped by status code.",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"service": map[string]any{"type": "string"}},
				"required":   []string{"service"},
			},
		}}}
		toolCall := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function",
			"function": map[string]any{"name": "get_pod_errors", "arguments": `{"service":"checkout"}`},
		}}}
		toolResult := map[string]any{"role": "tool", "tool_call_id": "call_1",
			"content": `{"checkout-7f9c":{"503":118},"checkout-2b1d":{},"checkout-9e4a":{}}`}
		warm := with(chat(msg("system", sys), msg("user", question)), map[string]any{"tools": tools})
		follow := with(chat(msg("system", sys), msg("user", question), toolCall, toolResult, msg("user", followUp)),
			map[string]any{"tools": tools})
		styles = append(styles, prefixCacheStyle{"tools", "/v1/chat/completions", warm, follow})
	}

	// Anthropic-style clients mark the newest block with cache_control, so the marker moves off
	// the first block on the next call. The first block is where the marker starts.
	{
		first := systemPrompt(tag("cache-control")) + question
		warm := chat(msg("user", []any{cachedTextPart(first)}))
		follow := chat(msg("user", []any{textPart(first)}), msg("assistant", answer),
			msg("user", []any{cachedTextPart(followUp)}))
		styles = append(styles, prefixCacheStyle{"cache-control", "/v1/chat/completions", warm, follow})
	}

	// An inline image, then a follow-up question about it.
	{
		raw := make([]byte, 3072)
		_, err := rand.Read(raw)
		require.NoError(t, err)
		image := map[string]any{"type": "image_url",
			"image_url": map[string]any{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)}}
		first := []any{textPart(systemPrompt(tag("image")) + "Here is the latency dashboard."), image}
		warm := chat(msg("user", first))
		follow := chat(msg("user", first), msg("assistant", answer), msg("user", followUp))
		styles = append(styles, prefixCacheStyle{"image", "/v1/chat/completions", warm, follow})
	}

	// An engine parameter array that only the later call carries.
	{
		sys := systemPrompt(tag("late-param-array"))
		warm := chat(msg("system", sys), msg("user", question))
		follow := with(chat(msg("system", sys), msg("user", question), msg("assistant", answer), msg("user", followUp)),
			map[string]any{"stop_token_ids": []int{2}, "bad_words": []string{"lorem"}})
		styles = append(styles, prefixCacheStyle{"late-param-array", "/v1/chat/completions", warm, follow})
	}

	// A completions prompt that the next call extends.
	{
		prompt := systemPrompt(tag("completions")) + "\n\nQ: " + question + "\nA:"
		warm := map[string]any{"model": modelName, "max_tokens": 8, "prompt": prompt}
		follow := map[string]any{"model": modelName, "max_tokens": 8,
			"prompt": prompt + " " + answer + "\nQ: " + followUp + "\nA:"}
		styles = append(styles, prefixCacheStyle{"completions", "/v1/completions", warm, follow})
	}

	return styles
}

// prefixStyleBody is the JSON a style sends. A []byte is the body as written.
func prefixStyleBody(t *testing.T, body any) []byte {
	t.Helper()
	raw, ok := body.([]byte)
	if ok {
		return raw
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return raw
}

// postForTargetPod sends body to path with the prefix-cache strategy and returns the pod the
// gateway routed it to.
func postForTargetPod(t *testing.T, path string, body any) string {
	t.Helper()
	raw := prefixStyleBody(t, body)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("routing-strategy", "prefix-cache")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", path, respBody)
	pod := resp.Header.Get("target-pod")
	require.NotEmpty(t, pod, "%s: target-pod header missing", path)
	return pod
}
