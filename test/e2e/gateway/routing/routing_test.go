/*
Copyright 2024 The Aibrix Team.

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
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestStrategyRequiresCache(t *testing.T) {
	t.Parallel()
	req := "this is test message"
	targetPod := getTargetPodFromChatCompletion(t, req, "least-request")
	assert.NotEmpty(t, targetPod, "least request target pod is empty")
}

func TestRandomRouting(t *testing.T) {
	t.Parallel()
	// Retry up to 3 times to tolerate statistical flakiness in the chi-squared test.
	// Even with a correct random router, the test has a ~1% false-negative rate per run.
	maxAttempts := 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if lastErr = runRandomRoutingCheck(); lastErr == nil {
			return
		}
		t.Logf("Attempt %d/%d failed: %v", attempt, maxAttempts, lastErr)
	}
	t.Fatalf("TestRandomRouting failed after %d attempts: %v", maxAttempts, lastErr)
}

// chiSquaredCriticalValues contains critical values at 0.01 significance level
// for varying degrees of freedom, used to dynamically validate chi-squared results
// regardless of the number of pods in the environment.
var chiSquaredCriticalValues = map[int]float64{
	1: 6.635, 2: 9.210, 3: 11.345, 4: 13.277, 5: 15.086,
}

const (
	// randomRoutingRequests is how many requests the chi-squared check samples.
	randomRoutingRequests = 100
	// randomRoutingWorkers is how many of them are in flight at once. The count stays well under
	// AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP (8): the load-imbalance gate narrows random routing only
	// once pods' running-request counts differ by that much, which a handful of requests spread at
	// random over the pods do not reach, so the picks stay uniform.
	randomRoutingWorkers = 4
	// randomRoutingMaxTokens caps each completion. With no cap the mock samples 10-500 output tokens,
	// and a request takes about twice as long as the routing the check is after.
	randomRoutingMaxTokens = 8
)

func runRandomRoutingCheck() error {
	iteration := randomRoutingRequests
	histogram := make(map[string]int)

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
		}
	}
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil
	}

	requests := make(chan int)
	for w := 0; w < randomRoutingWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A client of its own, because it reads each response's headers through dst.
			var dst *http.Response
			client := createOpenAIClientWithRoutingStrategy(gatewayURL, apiKey, "random", option.WithResponseInto(&dst))
			for i := range requests {
				if failed() {
					continue
				}
				_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
					Messages: []openai.ChatCompletionMessageParamUnion{
						openai.UserMessage("hello test"),
					},
					Model:     modelName,
					MaxTokens: openai.Int(randomRoutingMaxTokens),
				})
				if err != nil {
					fail(fmt.Errorf("chat completion request %d failed: %w", i, err))
					continue
				}
				targetPod := dst.Header.Get("target-pod")
				if targetPod == "" {
					fail(fmt.Errorf("request %d: target pod should not be empty", i))
					continue
				}
				mu.Lock()
				histogram[targetPod]++
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < iteration; i++ {
		requests <- i
	}
	close(requests)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	if len(histogram) <= 1 {
		return fmt.Errorf("target pod distribution should be more than 1, got %d", len(histogram))
	}

	// Collect the occurrence of each pod
	occurrence := make([]float64, 0, len(histogram))
	for _, count := range histogram {
		occurrence = append(occurrence, float64(count))
	}

	// Perform the Chi-Squared test using floating-point division for accurate expected frequency
	chi2Stat, df, err := chiSquaredGoodnessOfFit(occurrence, float64(iteration)/float64(len(occurrence)))
	if err != nil {
		return fmt.Errorf("chi-squared test failed: %w", err)
	}

	// Validate degrees of freedom matches observed pod count
	expectedDf := len(occurrence) - 1
	if df != expectedDf {
		return fmt.Errorf("degrees of freedom should be %d, got %d", expectedDf, df)
	}

	// Using a lower 1% significance level to make sure the null hypothesis is not rejected incorrectly
	criticalValue, ok := chiSquaredCriticalValues[df]
	if !ok {
		return fmt.Errorf("no chi-squared critical value configured for df=%d, "+
			"pod count %d is unexpected", df, len(histogram))
	}

	if chi2Stat >= criticalValue {
		return fmt.Errorf(
			"the observed frequencies (chiSquare: %.3f, df: %d) are significantly different from the expected "+
				"frequencies at the 0.01 significance level (critical value: %.3f), suggesting the selection "+
				"process is likely NOT random", chi2Stat, df, criticalValue)
	}

	return nil
}

func getTargetPodFromChatCompletion(t *testing.T, message string, strategy string) string {
	var dst *http.Response
	client := createOpenAIClientWithRoutingStrategy(gatewayURL, apiKey, strategy, option.WithResponseInto(&dst))

	chatCompletion, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.UserMessage(message),
		},
		Model: modelName,
	})
	// Callers may run this inside require.Eventually, where the condition runs in its own
	// goroutine: require.NoError would FailNow (runtime.Goexit) that goroutine only, leaving
	// Eventually to time out with a misleading message. Fail via assert and return early.
	if err != nil {
		assert.NoError(t, err, "chat completions failed")
		return ""
	}
	assert.Equal(t, modelName, chatCompletion.Model)

	return dst.Header.Get("target-pod")
}

// TestMultiStrategyRouting performs E2E checks for multi-strategy routing configs
func TestMultiStrategyRouting(t *testing.T) {
	t.Parallel()
	// 1. Valid multi-strategy combinations
	t.Run("ValidMultiStrategy_LeastRequest_Throughput", func(t *testing.T) {
		req := "this is a multi-strategy test message"
		// Testing equal weights
		targetPod := getTargetPodFromChatCompletion(t, req, "least-request:1,throughput:1")
		assert.NotEmpty(t, targetPod, "multi-strategy target pod should not be empty")
	})

	t.Run("ValidMultiStrategy_With_Different_Weights", func(t *testing.T) {
		req := "this is another multi-strategy test message"
		// Testing skewed weights
		targetPod := getTargetPodFromChatCompletion(t, req, "prefix-cache:6,least-request:1,throughput:1")
		assert.NotEmpty(t, targetPod, "multi-strategy weighted target pod should not be empty")
	})

	t.Run("ValidMultiStrategy_Partial_Weights", func(t *testing.T) {
		req := "this is a partial weights multi-strategy test message"
		// Testing partial weights (some with explicit weight, some omitted and defaulting to 1)
		targetPod := getTargetPodFromChatCompletion(t, req, "least-request,throughput:2")
		assert.NotEmpty(t, targetPod, "multi-strategy partial weighted target pod should not be empty")
	})

	t.Run("ValidMultiStrategy_No_Weights", func(t *testing.T) {
		req := "this is a no weights multi-strategy test message"
		// Testing no weights (all default to 1)
		targetPod := getTargetPodFromChatCompletion(t, req, "least-request,throughput")
		assert.NotEmpty(t, targetPod, "multi-strategy no weights target pod should not be empty")
	})

	// 2. Exclusive strategies fallback
	t.Run("ExclusiveStrategy_FallbackToSelf_SLO", func(t *testing.T) {
		req := "this is another exclusive strategy fallback test message"
		// "slo" is exclusive and should strip other strategies and fallback to itself
		targetPod := getTargetPodFromChatCompletion(t, req, "least-request:1,slo-least-load")
		assert.NotEmpty(t, targetPod, "exclusive strategy should fallback to slo and return a valid pod")
	})
}

// TestConfigProfileRoutingStrategy verifies that passing config-profile as a header
// causes the gateway plugin to select the correct routing-strategy from the model's
// config (model.aibrix.ai/config annotation).
//
// The config is defined in development/app/config/mock/config-profile.yaml:
//   - defaultProfile: "least-request"
//   - profiles: "least-request" (routingStrategy: least-request), "throughput" (routingStrategy: throughput)
//   - profile: "cache-friendly" (routingStrategy: least-kv-cache)
//   - routingConfig auto-selection hints for long-generation request classes
//
// The gateway resolves config-profile header -> ResolveConfig -> deriveRoutingStrategyFromContext
// and sets routing-strategy in the response headers.
func TestConfigProfileRoutingStrategy(t *testing.T) {
	t.Parallel()
	msg := "config-profile routing test message"

	t.Run("no_config_profile_uses_default", func(t *testing.T) {
		var dst *http.Response
		client := createOpenAIClientWithConfigProfile(gatewayURL, apiKey, "", option.WithResponseInto(&dst))

		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(msg)},
			Model:    modelNameQwen3,
		})
		require.NoError(t, err)

		// No config-profile header -> defaultProfile "least-request" is used
		got := dst.Header.Get("routing-strategy")
		assert.Equal(t, "least-request", got,
			"without config-profile header, gateway should use defaultProfile least-request")
	})

	t.Run("config_profile_least_request", func(t *testing.T) {
		var dst *http.Response
		client := createOpenAIClientWithConfigProfile(gatewayURL, apiKey, "least-request", option.WithResponseInto(&dst))

		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(msg)},
			Model:    modelNameQwen3,
		})
		require.NoError(t, err)

		got := dst.Header.Get("routing-strategy")
		assert.Equal(t, "least-request", got,
			"config-profile: least-request should select routing-strategy least-request")
	})

	t.Run("config_profile_throughput", func(t *testing.T) {
		var dst *http.Response
		client := createOpenAIClientWithConfigProfile(gatewayURL, apiKey, "throughput", option.WithResponseInto(&dst))

		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(msg)},
			Model:    modelNameQwen3,
		})
		require.NoError(t, err)

		got := dst.Header.Get("routing-strategy")
		assert.Equal(t, "throughput", got,
			"config-profile: throughput should select routing-strategy throughput")
	})

	t.Run("config_profile_cache_friendly", func(t *testing.T) {
		var dst *http.Response
		client := createOpenAIClientWithConfigProfile(gatewayURL, apiKey, "cache-friendly", option.WithResponseInto(&dst))

		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(msg)},
			Model:    modelNameQwen3,
		})
		require.NoError(t, err)

		got := dst.Header.Get("routing-strategy")
		assert.Equal(t, "least-kv-cache", got,
			"config-profile: cache-friendly should select routing-strategy least-kv-cache")
	})
}

// TestAutoConfigProfileRoutingStrategy verifies config-profile: auto resolves to a
// concrete profile from request features before routing strategy derivation.
func TestAutoConfigProfileRoutingStrategy(t *testing.T) {
	t.Parallel()
	msg := "auto config-profile routing test message"

	t.Run("auto_profile_max_tokens_rule", func(t *testing.T) {
		var dst *http.Response
		client := createOpenAIClientWithConfigProfile(gatewayURL, apiKey, "auto", option.WithResponseInto(&dst))

		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages:  []openai.ChatCompletionMessageParamUnion{openai.UserMessage(msg)},
			Model:     modelNameQwen3,
			MaxTokens: openai.Int(2048),
		})
		require.NoError(t, err)

		assert.Equal(t, "long-generation", dst.Header.Get("x-aibrix-config-profile"),
			"config-profile: auto should resolve to long-generation profile from max_tokens")
		assert.Equal(t, "throughput", dst.Header.Get("routing-strategy"),
			"long-generation profile should use throughput routing strategy")
	})
}

// chiSquaredGoodnessOfFit runs a chi-squared goodness-of-fit test under uniform
// expected counts: each category should occur expected times on average.
//
// observed holds per-category counts (e.g. per-pod histogram values); expected is the
// uniform expected count per category (total / number of categories). Returns chi²,
// degrees of freedom len(observed)-1, and an error for empty input, negative values,
// or zero expected frequency.
func chiSquaredGoodnessOfFit(observed []float64, expected float64) (chi2Stat float64, degreesOfFreedom int, err error) {
	// Validate inputs
	if len(observed) == 0 {
		return 0, 0, fmt.Errorf("input slices cannot be empty")
	}

	// Calculate the chi-squared statistic
	chi2Stat = 0.0
	for i := 0; i < len(observed); i++ {
		if expected < 0 || observed[i] < 0 {
			return 0, 0, fmt.Errorf("frequencies cannot be negative")
		}
		if expected == 0 {
			// If expected frequency is 0, the term is typically skipped,
			// but this can indicate issues with the model or data.
			// For a strict goodness-of-fit, expected frequencies should ideally be > 0.
			// We'll return an error here as it often suggests a problem.
			return 0, 0, fmt.Errorf("expected frequency for category %d is zero, which is not allowed for this test", i)
		}
		diff := observed[i] - expected
		chi2Stat += (diff * diff) / expected
	}

	// Calculate degrees of freedom
	// For a goodness-of-fit test comparing observed frequencies to expected
	// frequencies from a theoretical distribution, the degrees of freedom
	// are typically the number of categories minus 1.
	degreesOfFreedom = len(observed) - 1

	return chi2Stat, degreesOfFreedom, nil
}

// doSessionAffinityRequest sends a single "session-affinity" chat completion carrying
// headers (e.g. x-session-id or x-aibrix-session-key) and returns the target-pod and
// x-session-id response headers. It performs no test assertions so it is safe to call
// from concurrent goroutines (testify's require/assert.FailNow must only ever run on the
// main test goroutine); callers assert on the returned values themselves.
func doSessionAffinityRequest(ctx context.Context, message string, headers map[string]string) (
	targetPod, sessionID string, err error) {
	var dst *http.Response
	client := createOpenAIClientWithRoutingStrategy(gatewayURL, apiKey, "session-affinity", option.WithResponseInto(&dst))

	opts := make([]option.RequestOption, 0, len(headers))
	for k, v := range headers {
		opts = append(opts, option.WithHeader(k, v))
	}

	_, err = client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.UserMessage(message),
		},
		Model: modelName,
	}, opts...)
	if err != nil {
		return "", "", err
	}
	return dst.Header.Get("target-pod"), dst.Header.Get(constants.HeaderSessionID), nil
}

// getSessionAffinityTarget is the sequential-test convenience wrapper around
// doSessionAffinityRequest: it fails the test immediately on error or a missing
// target-pod header, matching the getTargetPodFromChatCompletion pattern used
// elsewhere in this package.
func getSessionAffinityTarget(t *testing.T, message string, headers map[string]string) (targetPod, sessionID string) {
	t.Helper()
	targetPod, sessionID, err := doSessionAffinityRequest(context.Background(), message, headers)
	require.NoError(t, err, "session-affinity chat completion failed: %v", err)
	require.NotEmpty(t, targetPod, "target-pod header missing")
	return targetPod, sessionID
}

// TestSessionAffinityXSessionIDStickiness covers the sequential multi-turn flow described
// in website/content/docs/en/features/gateway-routing/agentic-routing.mdx: the first request gets a gateway-issued
// x-session-id, and echoing it back on the next request routes to the same pod.
func TestSessionAffinityXSessionIDStickiness(t *testing.T) {
	const msg = "session affinity x-session-id stickiness test"

	pod1, sessionID := getSessionAffinityTarget(t, msg, nil)
	require.NotEmpty(t, sessionID, "first request should return an x-session-id header to carry forward")
	t.Logf("first request (no x-session-id) routed to %s, issued x-session-id=%s", pod1, sessionID)

	pod2, sessionID2 := getSessionAffinityTarget(t, msg, map[string]string{constants.HeaderSessionID: sessionID})
	assert.Equal(t, pod1, pod2, "request carrying the issued x-session-id should route back to the same pod")
	assert.NotEmpty(t, sessionID2, "response should keep returning an x-session-id on every request")
	t.Logf("second request (x-session-id=%s) routed to %s", sessionID, pod2)
}

// TestSessionAffinityConcurrentAgenticRequestsShareSessionKey covers the core agentic-routing
// scenario from website/content/docs/en/features/gateway-routing/agentic-routing.mdx: an agent run mints its own
// x-aibrix-session-key up front and fans out several sub-requests (parallel tool calls,
// sub-agent turns) concurrently, before any of them has produced an x-session-id to reuse.
// All of them must still land on the same ready pod.
func TestSessionAffinityConcurrentAgenticRequestsShareSessionKey(t *testing.T) {
	sessionKey := "agent-run-" + uuid.New().String()
	const concurrency = 8

	var wg sync.WaitGroup
	pods := make([]string, concurrency)
	errs := make([]error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			msg := fmt.Sprintf("concurrent agentic sub-request %d for session key %s", i, sessionKey)
			headers := map[string]string{constants.HeaderSessionKey: sessionKey}
			pod, _, err := doSessionAffinityRequest(context.Background(), msg, headers)
			pods[i] = pod
			errs[i] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "concurrent sub-request %d failed", i)
		require.NotEmpty(t, pods[i], "concurrent sub-request %d returned no target-pod header", i)
	}

	want := pods[0]
	for i, pod := range pods {
		assert.Equal(t, want, pod,
			"sub-request %d routed to %s; all %d concurrent requests sharing session key %s must land on the same pod",
			i, pod, concurrency, sessionKey)
	}
	t.Logf("%d concurrent agentic sub-requests sharing session key %s all routed to pod %s", concurrency, sessionKey, want)
}

// TestSessionAffinitySessionKeyStickyAcrossReplicas exercises the Redis-backed pinning
// path described in the "Staying sticky across gateway plugin replicas" section of
// website/content/docs/en/features/gateway-routing/agentic-routing.mdx. config/test/gateway patches
// aibrix-gateway-plugins to run 2 replicas, and NewOpenAIClient disables HTTP keep-alives,
// so each of these requests is a fresh connection Envoy is free to load-balance to either
// replica. Once a session key is pinned, every follow-up request -- regardless of which
// gateway-plugin replica happens to serve it -- must resolve to the same pod via the
// shared Redis mapping (see resolveSessionPod/storeSessionKeyLocal in
// pkg/plugins/gateway/algorithms/simple_session_affinity.go), not just whichever replica
// originally set the pin.
//
// Note this alone doesn't distinguish Redis-backed pinning from pure rendezvous hashing,
// which is also deterministic across replicas as long as they observe the same ready pod
// set (see the doc's "Without Redis" note) -- the two are only observably different when
// the ready pod set changes between requests, which this test does not induce. What this
// test does guard end-to-end is the documented cross-replica contract: a session key stays
// pinned to one pod for the life of the run no matter which replica handles each request.
func TestSessionAffinitySessionKeyStickyAcrossReplicas(t *testing.T) {
	sessionKey := "agent-run-" + uuid.New().String()
	headers := map[string]string{constants.HeaderSessionKey: sessionKey}

	warmPod, _ := getSessionAffinityTarget(t, "session key warm-up request", headers)
	t.Logf("warm-up pinned session key %s to pod %s", sessionKey, warmPod)

	const requests = 20
	seen := map[string]int{}
	for i := 0; i < requests; i++ {
		msg := fmt.Sprintf("session key follow-up request %d for %s", i, sessionKey)
		pod, _ := getSessionAffinityTarget(t, msg, headers)
		seen[pod]++
		assert.Equal(t, warmPod, pod,
			"request %d: session key %s should stay pinned to warm pod %s across gateway-plugin replicas, got %s",
			i, sessionKey, warmPod, pod)
	}
	t.Logf("%d follow-up requests for session key %s: pod distribution %v", requests, sessionKey, seen)
}

// TestSessionAffinityOversizedSessionKeyFallsBack covers the documented 256-byte cap: a
// session key longer than that is treated as unset rather than rejected, so the request
// still succeeds via normal session-affinity resolution (see validSessionKey in
// pkg/plugins/gateway/algorithms/simple_session_affinity.go).
func TestSessionAffinityOversizedSessionKeyFallsBack(t *testing.T) {
	oversizedKey := strings.Repeat("k", 257)
	headers := map[string]string{constants.HeaderSessionKey: oversizedKey}
	pod, _ := getSessionAffinityTarget(t, "oversized session key fallback test", headers)
	assert.NotEmpty(t, pod, "an oversized session key should fall back to normal session-affinity "+
		"resolution, not fail the request")
}
