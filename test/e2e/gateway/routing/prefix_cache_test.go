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
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
)

// prefixCacheWarmUpDelay must exceed two full prefix cache sync periods so that all
// gateway replicas have had time to push and pull prefix-cache state via Redis.
// The E2E gateway sets AIBRIX_PREFIX_CACHE_SYNC_PERIOD=1s
// (config/test/gateway/vtc-test-env-patch.yaml); worst-case propagation is push (≤1s) +
// pull on the peer (≤1s) plus jitter, so 5s gives a comfortable buffer.
const prefixCacheWarmUpDelay = 5 * time.Second

// TestPrefixCacheRouting verifies that an identical prompt reuses the warm-up pod.
//
// "prefix-cache" isn't pure prefix-affinity: ApplyLoadImbalanceGate
// (pkg/plugins/gateway/algorithms/load_balance.go) and prefixcache/router.go's own stddev-based
// getTargetPodFromMatchedPodsFromCounts filtering (see TestPrefixCacheRoutingConsistency's
// comment below) can both reroute a request to a less-loaded pod even on an exact prefix
// match — and the warm-up request itself briefly bumps the warm pod's outstanding count.
// A single such reroute right after warm-up is expected anti-hotspotting behavior, so the
// repeat request is retried briefly rather than asserted on the first attempt.
//
//nolint:lll // long test prompts exceed line-length limit
func TestPrefixCacheRouting(t *testing.T) {
	// First request: populate the prefix cache on the selected pod (>128 bytes).
	req := "prefix-cache routing algorithm test message, ensure test message is longer than 128 bytes!! this is first message! 这是测试消息！"
	targetPod := getTargetPodFromChatCompletion(t, req, "prefix-cache")
	t.Logf("req: %s, target pod: %v\n", req, targetPod)

	// Brief pause so the gateway can record the cache entry before the repeat request.
	time.Sleep(2 * time.Second)

	// Repeat the same prompt; routing should hit the same pod as the warm-up. Retry
	// briefly to tolerate a transient load-balance reroute rather than failing on the
	// first deviation.
	var targetPod2 string
	require.Eventually(t, func() bool {
		targetPod2 = getTargetPodFromChatCompletion(t, req, "prefix-cache")
		t.Logf("req: %s, target pod: %v\n", req, targetPod2)
		return targetPod2 == targetPod
	}, 10*time.Second, 2*time.Second, "expected repeat request to route back to warm pod %s, last saw %s", targetPod, targetPod2)
}

// TestMultiTurnConversation verifies that a growing multi-turn context mostly keeps
// routing to the anchor pod chosen on turn 1. After turn 1 it waits
// prefixCacheWarmUpDelay so all gateway replicas can sync prefix-cache state before
// asserting turns 2-5.
//
// "prefix-cache" isn't pure prefix-affinity: two layers can override the prefix match
// once a pod's outstanding request count grows relative to its peers. The gateway
// applies ApplyLoadImbalanceGate (pkg/plugins/gateway/algorithms/load_balance.go)
// ahead of routing, narrowing the candidate pods to the least-loaded subset when
// running-request counts are severely skewed; and within whatever candidate set
// remains, prefixcache/router.go's own getTargetPodFromMatchedPodsFromCounts filters
// matched pods by a stddev threshold on request count, so even a matched anchor pod
// can be skipped for a less busy one. As a multi-turn conversation grows, the anchor
// pod naturally accumulates more in-flight/running requests than idle peers, so a
// single such reroute near the end of the run is expected anti-hotspotting behavior,
// not a routing bug. More than one reroute would suggest prefix-cache affinity isn't
// holding at all.
//
//nolint:lll // long test prompts exceed line-length limit
func TestMultiTurnConversation(t *testing.T) {
	var dst *http.Response
	var targetPod string
	const maxReroutes = 1
	reroutes := 0
	messages := []openai.ChatCompletionMessageParamUnion{}
	client := createOpenAIClientWithRoutingStrategy(gatewayURL, apiKey, "prefix-cache", option.WithResponseInto(&dst))

	t.Logf("starting multi-turn prefix-cache test (%d turns, warm-up delay %s — waiting for all gateway replicas to sync)", 5, prefixCacheWarmUpDelay)
	t.Logf("debug gateway logs: kubectl logs -n aibrix-system -l app=gateway-plugins --prefix -f | grep -E 'prefixcache|prefix cache sync'")

	for i := 1; i <= 5; i++ {
		input := fmt.Sprintf("Ensure test message is longer than 128 bytes!! This is test %d for multiturn conversation!! 这是多轮对话测试!! Have a good day!!", i)
		messages = append(messages, openai.UserMessage(input))

		chatCompletion, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: messages,
			Model:    modelName,
		})
		require.NoError(t, err, "chat completitions failed %v", err)
		assert.Greater(t, chatCompletion.Usage.CompletionTokens, int64(0), "chat completions usage tokens greater than 0")
		assert.NotEmpty(t, chatCompletion.Choices[0].Message.Content)

		messages = append(messages, openai.AssistantMessage(chatCompletion.Choices[0].Message.Content))

		pod := dst.Header.Get("target-pod")
		require.NotEmpty(t, pod, "turn %d: target-pod header missing", i)

		if i == 1 {
			targetPod = pod
			t.Logf("turn %d: routed to %s (anchor pod); %d messages in context; waiting %s for prefix cache sync",
				i, targetPod, len(messages), prefixCacheWarmUpDelay)
			time.Sleep(prefixCacheWarmUpDelay)
			continue
		}

		if pod != targetPod {
			reroutes++
			t.Logf("turn %d: rerouted from %s to %s (likely load-imbalance safeguard, tolerated); %d messages in context; prompt_tokens=%d completion_tokens=%d",
				i, targetPod, pod, len(messages),
				chatCompletion.Usage.PromptTokens, chatCompletion.Usage.CompletionTokens)
			targetPod = pod
		} else {
			t.Logf("turn %d: routed to %s (expected %s); %d messages in context; prompt_tokens=%d completion_tokens=%d",
				i, pod, targetPod, len(messages),
				chatCompletion.Usage.PromptTokens, chatCompletion.Usage.CompletionTokens)
		}
	}

	assert.LessOrEqual(t, reroutes, maxReroutes,
		"prefix-cache affinity broke down: %d reroutes across 5 turns (max tolerated %d)", reroutes, maxReroutes)
	t.Logf("multi-turn test finished: %d reroute(s) across %d turns, ended on pod %s", reroutes, 5, targetPod)
}

// TestPrefixCacheRoutingConsistency sends a warm-up request, waits for all gateway
// replicas to sync prefix-cache state via Redis, confirms convergence with
// require.Eventually, then sends 10 identical prompts and asserts the warm pod is never
// starved out by load-balance reroutes.
//
// A clear majority for the warm pod is NOT guaranteed, and an even (or close to even)
// split is expected rather than a bug: once any single reroute sends this exact prompt to
// the other pod (via ApplyLoadImbalanceGate or prefixcache/router.go's own stddev-based
// getTargetPodFromMatchedPodsFromCounts filtering — both in
// pkg/plugins/gateway/algorithms/load_balance.go / prefixcache/router.go), that pod also gets
// the prompt cached. From that point both pods show a 100% prefix match, so
// prefix-cache's own score can no longer differentiate them (see
// multiStrategyRouter.normalizeScoresArray's tied-value case in
// pkg/plugins/gateway/algorithms/router.go) — prefix-cache and load-balance are blended
// at a 1:1 weight for prefix-cache requests (see appendLoadBalanceBlend), so the decision
// between two equally-matched pods becomes a fair, load-driven coin flip. What this test
// actually guards is that the warm pod keeps at least half the traffic rather than being
// systematically avoided, which would indicate a real routing bug.
//
//nolint:lll // long test prompts exceed line-length limit
func TestPrefixCacheRoutingConsistency(t *testing.T) {
	// Message must exceed the prefix cache block threshold (>128 bytes) so that
	// at least one full block is hashed and stored in the prefix cache.
	const msg = "prefix-cache consistency test: this message is intentionally long to exceed the " +
		"128-byte block threshold required for prefix cache routing to engage. 这是前缀缓存路由一致性测试消息！"

	// Warm up: populate the prefix cache for this prompt on the target pod.
	warmPod := getTargetPodFromChatCompletion(t, msg, "prefix-cache")
	require.NotEmpty(t, warmPod, "warm-up request returned no target-pod header")
	t.Logf("warm-up routed to: %s", warmPod)

	time.Sleep(prefixCacheWarmUpDelay)

	// Confirm routing has converged on all gateway replicas before asserting
	// majority consistency. With multiple gateway pods each pulling state on their
	// own sync cycle, the warm-up delay should be sufficient, but we add an
	// extra Eventually check as a safety net.
	require.Eventually(t, func() bool {
		return getTargetPodFromChatCompletion(t, msg, "prefix-cache") == warmPod
	}, 30*time.Second, 2*time.Second, "routing did not converge to warm pod %s within 30s after warm-up", warmPod)

	// The warm pod should win at least half of the 10 subsequent identical requests;
	// an even split with the reroute target is expected, not a bug (see comment above).
	const requests = 10
	tally := map[string]int{}
	for i := 0; i < requests; i++ {
		pod := getTargetPodFromChatCompletion(t, msg, "prefix-cache")
		tally[pod]++
		if pod != warmPod {
			t.Logf("request %d routed to %s (expected warm pod %s) -- treating as load-balance reroute", i+1, pod, warmPod)
		} else {
			t.Logf("request %d routed to: %s", i+1, pod)
		}
	}

	assert.GreaterOrEqual(t, tally[warmPod], requests/2,
		"prefix-cache affinity broke down: warm pod %s only won %d/%d requests, distribution: %v",
		warmPod, tally[warmPod], requests, tally)
}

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
