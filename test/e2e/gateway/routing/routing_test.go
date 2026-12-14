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
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func runRandomRoutingCheck() error {
	histogram := make(map[string]int)
	iteration := 100

	var dst *http.Response
	client := createOpenAIClientWithRoutingStrategy(gatewayURL, apiKey, "random", option.WithResponseInto(&dst))

	for i := 0; i < iteration; i++ {
		_, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
			Messages: []openai.ChatCompletionMessageParamUnion{
				openai.UserMessage("hello test"),
			},
			Model: modelName,
		})
		if err != nil {
			return fmt.Errorf("chat completion request %d failed: %w", i, err)
		}
		targetPod := dst.Header.Get("target-pod")
		if targetPod == "" {
			return fmt.Errorf("request %d: target pod should not be empty", i)
		}
		histogram[targetPod]++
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
	require.NoError(t, err, "chat completitions failed %v", err)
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
