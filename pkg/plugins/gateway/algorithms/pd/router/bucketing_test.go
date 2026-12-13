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

package router

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// withPromptLengthBucketing installs the process default of
// AIBRIX_PROMPT_LENGTH_BUCKETING for one test. The PD read sites read the
// request's resolved overrides, which fall back to the process default table.
func withPromptLengthBucketing(t *testing.T, enabled bool) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.PD.PromptLengthBucketing = enabled
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

// parseRoutingConfig parses a profile's routingConfig the way the gateway does,
// through configprofiles.ParseRoutingConfig.
func parseRoutingConfig(t *testing.T, raw string) *types.RoutingConfig {
	t.Helper()
	cfg := configprofiles.ParseRoutingConfig(json.RawMessage(raw))
	require.NotNil(t, cfg, "a well-formed routingConfig parses")
	return cfg
}

// --- promptLenBucketBounds ---

func TestPromptLenBucketBounds_Nil(t *testing.T) {
	minLength, maxLength := promptLenBucketBounds(nil)
	assert.Equal(t, 0, minLength)
	assert.Equal(t, math.MaxInt32, maxLength)
}

func TestPromptLenBucketBounds_Empty(t *testing.T) {
	minLength, maxLength := promptLenBucketBounds(parseRoutingConfig(t, `{}`))
	assert.Equal(t, 0, minLength)
	assert.Equal(t, math.MaxInt32, maxLength)
}

func TestPromptLenBucketBounds_AllFields(t *testing.T) {
	minLength, maxLength := promptLenBucketBounds(parseRoutingConfig(t,
		`{"promptLenBucketMinLength":10,"promptLenBucketMaxLength":100,"combined":true}`))
	assert.Equal(t, 10, minLength)
	assert.Equal(t, 100, maxLength)
}

func TestPromptLenBucketBounds_ZeroMaxKeepsTheRangeOpenEnded(t *testing.T) {
	minLength, maxLength := promptLenBucketBounds(parseRoutingConfig(t, `{"promptLenBucketMinLength":5}`))
	assert.Equal(t, 5, minLength)
	assert.Equal(t, math.MaxInt32, maxLength)
}

func TestPromptLenBucketBounds_NegativeMinFallsBackToZero(t *testing.T) {
	minLength, maxLength := promptLenBucketBounds(parseRoutingConfig(t,
		`{"promptLenBucketMinLength":-10,"promptLenBucketMaxLength":50}`))
	assert.Equal(t, 0, minLength)
	assert.Equal(t, 50, maxLength)
}

func TestPromptLenBucketBounds_InvalidJSON(t *testing.T) {
	assert.Nil(t, configprofiles.ParseRoutingConfig(json.RawMessage(`not valid json`)),
		"an unparsable routingConfig has no bucket range")
	minLength, maxLength := promptLenBucketBounds(nil)
	assert.Equal(t, 0, minLength)
	assert.Equal(t, math.MaxInt32, maxLength)
}

func TestParseRoutingConfig_ScorePolicies(t *testing.T) {
	cfg := parseRoutingConfig(t, `{"prefillScorePolicy":"least_request","decodeScorePolicy":"load_balancing"}`)
	assert.Equal(t, "least_request", cfg.PrefillScorePolicy)
	assert.Equal(t, "load_balancing", cfg.DecodeScorePolicy)
}

// --- isPodSuitableForPromptLength ---

func newRouterForBucketingTests() *pdRouter {
	return &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}
}

func podWithBucketAnnotation(name, roleset, role string, minLen, maxLen int, combined bool) *v1.Pod {
	anno := pdConfigAnnotation(minLen, maxLen, combined)
	return makePDPod(name, roleset, role, map[string]string{constants.ModelAnnoConfig: anno})
}

func TestIsPodSuitableForPromptLength_NoAnnotation(t *testing.T) {
	r := newRouterForBucketingTests()
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := makePDPod("p", "rs", "prefill", nil)
	// Pod without annotation is suitable for any length.
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 0))
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 9999))
}

func TestIsPodSuitableForPromptLength_WithinRange(t *testing.T) {
	r := newRouterForBucketingTests()
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := podWithBucketAnnotation("p", "rs", "prefill", 10, 50, false)
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 10)) // at min boundary
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 30)) // in middle
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 50)) // at max boundary
}

func TestIsPodSuitableForPromptLength_OutsideRange(t *testing.T) {
	r := newRouterForBucketingTests()
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := podWithBucketAnnotation("p", "rs", "prefill", 10, 50, false)
	assert.False(t, r.isPodSuitableForPromptLength(ctx, pod, 9))  // below min
	assert.False(t, r.isPodSuitableForPromptLength(ctx, pod, 51)) // above max
}

func TestIsPodSuitableForPromptLength_MinGreaterThanMax(t *testing.T) {
	r := newRouterForBucketingTests()
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	// Malformed config: min > max → always unsuitable.
	anno := `{"defaultProfile":"pd","profiles":{"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":100,"promptLenBucketMaxLength":10,"combined":false}}}}`
	pod := makePDPod("p", "rs", "prefill", map[string]string{constants.ModelAnnoConfig: anno})
	assert.False(t, r.isPodSuitableForPromptLength(ctx, pod, 50))
	assert.False(t, r.isPodSuitableForPromptLength(ctx, pod, 100))
}

func TestIsPodSuitableForPromptLength_ZeroRangeDefaultsToAny(t *testing.T) {
	r := newRouterForBucketingTests()
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	// min=0 and max=MaxInt32 (unset) → suitable for any prompt length.
	pod := podWithBucketAnnotation("p", "rs", "prefill", 0, 0, false) // max 0 → will become MaxInt32
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 0))
	assert.True(t, r.isPodSuitableForPromptLength(ctx, pod, 99999))
}

// --- isCombinedPod ---

func TestIsCombinedPod_NilProfile(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := makePDPod("p", "rs", "combined", nil) // no annotation → no profile
	assert.False(t, isCombinedPod(ctx, pod))
}

func TestIsCombinedPod_FalseInAnnotation(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := podWithBucketAnnotation("p", "rs", "prefill", 0, 100, false)
	assert.False(t, isCombinedPod(ctx, pod))
}

func TestIsCombinedPod_TrueInAnnotation(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
	pod := podWithBucketAnnotation("p", "rs", "all", 0, 0, true)
	assert.True(t, isCombinedPod(ctx, pod))
}

// A model-level config (local mode's endpoints file) is read ahead of the pod
// annotation by both per-pod profile lookups.
func TestPodProfile_ModelConfig(t *testing.T) {
	r := newRouterForBucketingTests()
	modelConfig := `{"defaultProfile":"pd","profiles":{` +
		`"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":10,"promptLenBucketMaxLength":50,"combined":true}},` +
		`"long":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":1000,"promptLenBucketMaxLength":2000,"combined":false}}}}`
	tests := []struct {
		name          string
		modelConfig   string
		configProfile string
		pod           *v1.Pod
		wantSuitable  bool
		wantCombined  bool
	}{
		{
			name:         "model config applies to a pod without annotation",
			modelConfig:  modelConfig,
			pod:          makePDPod("p", "rs", "prefill", nil),
			wantSuitable: true,
			wantCombined: true,
		},
		{
			name:          "config-profile picks a model config profile",
			modelConfig:   modelConfig,
			configProfile: "long",
			pod:           makePDPod("p", "rs", "prefill", nil),
		},
		{
			name:         "model config wins over the pod annotation",
			modelConfig:  modelConfig,
			pod:          podWithBucketAnnotation("p", "rs", "prefill", 100, 200, false),
			wantSuitable: true,
			wantCombined: true,
		},
		{
			name: "no model config keeps the pod annotation",
			pod:  podWithBucketAnnotation("p", "rs", "prefill", 100, 200, false),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")
			ctx.ModelConfig = tt.modelConfig
			ctx.ReqConfigProfile = tt.configProfile
			assert.Equal(t, tt.wantSuitable, r.isPodSuitableForPromptLength(ctx, tt.pod, 30))
			assert.Equal(t, tt.wantCombined, isCombinedPod(ctx, tt.pod))
		})
	}
}

// --- shouldPickCombined ---

// makePodWithRequestRateMetrics creates a pod with the given model label and
// sets up per-model metrics that calculatePodScoreBasedOffRequestRate reads.
func makePodWithRequestRateMetrics(name, namespace, modelName string, waitingReqs, drainRate float64) (*v1.Pod, map[string]metrics.MetricValue) {
	vec := model.Vector{&model.Sample{
		Metric: model.Metric{"__name__": "drain_rate_1m"},
		Value:  model.SampleValue(drainRate),
	}}
	var drainResult model.Value = vec
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{constants.ModelLabelName: modelName},
		},
	}
	values := map[string]metrics.MetricValue{
		metrics.NumRequestsWaiting:          &metrics.SimpleMetricValue{Value: waitingReqs},
		metrics.NumPrefillPreallocQueueReqs: &metrics.SimpleMetricValue{Value: 0},
		metrics.NumDecodePreallocQueueReqs:  &metrics.SimpleMetricValue{Value: 0},
		metrics.DrainRate1m:                 &metrics.PrometheusMetricValue{Result: &drainResult},
	}
	return pod, values
}

func TestShouldPickCombined_PrefillHighLoadCombinedLow(t *testing.T) {
	// prefill score > 1.0 (high), combined score < 0.25 (low) → should pick combined
	modelName := testModelName

	prefill, prefillMetrics := makePodWithRequestRateMetrics("prefill-1", "default", modelName, 10, 5)   // score=2.0 > 1.0
	decode, decodeMetrics := makePodWithRequestRateMetrics("decode-1", "default", modelName, 1, 4)       // score=0.25
	combined, combinedMetrics := makePodWithRequestRateMetrics("combined-1", "default", modelName, 0, 8) // score=0.0 < 0.25

	annotoCombined := pdConfigAnnotation(0, 0, true)
	combined.Annotations = map[string]string{constants.ModelAnnoConfig: annotoCombined}

	allPods := []*v1.Pod{prefill, decode, combined}
	metricsMap := map[string]map[string]metrics.MetricValue{
		prefill.Name:  prefillMetrics,
		decode.Name:   decodeMetrics,
		combined.Name: combinedMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	result := r.shouldPickCombined(ctx, []*v1.Pod{prefill}, []*v1.Pod{decode}, []*v1.Pod{combined})
	assert.True(t, result)
}

func TestShouldPickCombined_DecodeHighLoadCombinedLow(t *testing.T) {
	// decode score > 1.0, combined score < 0.25, prefill score below high threshold → pick combined
	modelName := testModelName

	prefill, prefillMetrics := makePodWithRequestRateMetrics("prefill-1", "default", modelName, 0, 8)    // score=0.0 (low)
	decode, decodeMetrics := makePodWithRequestRateMetrics("decode-1", "default", modelName, 10, 5)      // score=2.0 > 1.0
	combined, combinedMetrics := makePodWithRequestRateMetrics("combined-1", "default", modelName, 0, 8) // score=0.0 < 0.25

	annotoCombined := pdConfigAnnotation(0, 0, true)
	combined.Annotations = map[string]string{constants.ModelAnnoConfig: annotoCombined}

	allPods := []*v1.Pod{prefill, decode, combined}
	metricsMap := map[string]map[string]metrics.MetricValue{
		prefill.Name:  prefillMetrics,
		decode.Name:   decodeMetrics,
		combined.Name: combinedMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	result := r.shouldPickCombined(ctx, []*v1.Pod{prefill}, []*v1.Pod{decode}, []*v1.Pod{combined})
	assert.True(t, result)
}

func TestShouldPickCombined_CombinedHighLoad(t *testing.T) {
	// combined score >= 0.25 → do not route to combined even if prefill is high
	modelName := testModelName

	prefill, prefillMetrics := makePodWithRequestRateMetrics("prefill-1", "default", modelName, 10, 5)    // score=2.0
	decode, decodeMetrics := makePodWithRequestRateMetrics("decode-1", "default", modelName, 1, 4)        // score=0.25
	combined, combinedMetrics := makePodWithRequestRateMetrics("combined-1", "default", modelName, 10, 5) // score=2.0 (high)

	allPods := []*v1.Pod{prefill, decode, combined}
	metricsMap := map[string]map[string]metrics.MetricValue{
		prefill.Name:  prefillMetrics,
		decode.Name:   decodeMetrics,
		combined.Name: combinedMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	result := r.shouldPickCombined(ctx, []*v1.Pod{prefill}, []*v1.Pod{decode}, []*v1.Pod{combined})
	assert.False(t, result)
}

func TestShouldPickCombined_AllLowLoad(t *testing.T) {
	// neither prefill nor decode is high-load → do not route to combined
	modelName := testModelName

	prefill, prefillMetrics := makePodWithRequestRateMetrics("prefill-1", "default", modelName, 1, 4)    // score=0.25 (low)
	decode, decodeMetrics := makePodWithRequestRateMetrics("decode-1", "default", modelName, 1, 4)       // score=0.25 (low)
	combined, combinedMetrics := makePodWithRequestRateMetrics("combined-1", "default", modelName, 0, 8) // score=0 (low)

	allPods := []*v1.Pod{prefill, decode, combined}
	metricsMap := map[string]map[string]metrics.MetricValue{
		prefill.Name:  prefillMetrics,
		decode.Name:   decodeMetrics,
		combined.Name: combinedMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	result := r.shouldPickCombined(ctx, []*v1.Pod{prefill}, []*v1.Pod{decode}, []*v1.Pod{combined})
	assert.False(t, result)
}

func TestShouldPickCombined_NoCombinedPods(t *testing.T) {
	// no combined pods → always false
	modelName := testModelName

	prefill, prefillMetrics := makePodWithRequestRateMetrics("prefill-1", "default", modelName, 10, 5) // high load
	decode, decodeMetrics := makePodWithRequestRateMetrics("decode-1", "default", modelName, 10, 5)    // high load

	allPods := []*v1.Pod{prefill, decode}
	metricsMap := map[string]map[string]metrics.MetricValue{
		prefill.Name: prefillMetrics,
		decode.Name:  decodeMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	result := r.shouldPickCombined(ctx, []*v1.Pod{prefill}, []*v1.Pod{decode}, []*v1.Pod{})
	assert.False(t, result)
}

// --- scoreCombinedPods ---

func TestScoreCombinedPods_SinglePod(t *testing.T) {
	modelName := testModelName
	combined, combinedMetrics := makePodWithRequestRateMetrics("combined-1", "default", modelName, 2, 4) // score=0.5
	allPods := []*v1.Pod{combined}
	metricsMap := map[string]map[string]metrics.MetricValue{combined.Name: combinedMetrics}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	best := r.scoreCombinedPods(ctx, []*v1.Pod{combined})
	assert.NotNil(t, best)
	assert.Equal(t, "combined-1", best.Name)
}

func TestScoreCombinedPods_PicksLowest(t *testing.T) {
	// combined-low has score=0.1 (2/20), combined-high has score=2.0 (10/5)
	modelName := testModelName
	lowPod, lowMetrics := makePodWithRequestRateMetrics("combined-low", "default", modelName, 2, 20)    // score=0.1
	highPod, highMetrics := makePodWithRequestRateMetrics("combined-high", "default", modelName, 10, 5) // score=2.0

	allPods := []*v1.Pod{lowPod, highPod}
	metricsMap := map[string]map[string]metrics.MetricValue{
		lowPod.Name:  lowMetrics,
		highPod.Name: highMetrics,
	}

	r := &pdRouter{cache: cache.NewWithPodsMetricsForTest(allPods, modelName, metricsMap)}
	ctx := types.NewRoutingContext(context.Background(), "pd", modelName, "msg", "req", "user")

	best := r.scoreCombinedPods(ctx, []*v1.Pod{lowPod, highPod})
	assert.NotNil(t, best)
	assert.Equal(t, "combined-low", best.Name)
}

func TestScoreCombinedPods_NoMetricsFallsToZeroScore(t *testing.T) {
	// When no metrics are registered, drainRate=0 → score=0/0=NaN.
	// IEEE 754: NaN < MaxFloat64 is false, so no pod wins the min-score comparison
	// and scoreCombinedPods returns nil.
	r := &pdRouter{cache: cache.NewForTest()}
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "msg", "req", "user")

	pod1 := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c1", Labels: map[string]string{constants.ModelLabelName: "model"}}}
	pod2 := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "c2", Labels: map[string]string{constants.ModelLabelName: "model"}}}

	best := r.scoreCombinedPods(ctx, []*v1.Pod{pod1, pod2})
	assert.Nil(t, best, "no metrics → NaN score does not beat MaxFloat64, returns nil")
}

// --- filterPrefillDecodePods bucketing integration ---

func TestFilterPrefillDecodePods_BucketingSelectsMatchingRoleset(t *testing.T) {
	// Verify that when two rolesets have non-overlapping buckets, the request
	// is routed to the roleset whose bucket covers the actual prompt length.
	// We use one wide-range bucket [0, 99999] and one unreachable bucket [100000, 200000]
	// so the short test prompt definitely hits the wide bucket regardless of tokenizer.
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	// rs-match: covers any realistic prompt length
	annoMatch := pdConfigAnnotation(0, 99999, false)
	// rs-nomatch: unreachably large range for any test prompt
	annoNoMatch := pdConfigAnnotation(100000, 200000, false)

	prefillMatch := makePDPod("prefill-match", "rs-match", "prefill", map[string]string{constants.ModelAnnoConfig: annoMatch})
	decodeMatch := makePDPod("decode-match", "rs-match", "decode", map[string]string{constants.ModelAnnoConfig: annoMatch})
	prefillNoMatch := makePDPod("prefill-nomatch", "rs-nomatch", "prefill", map[string]string{constants.ModelAnnoConfig: annoNoMatch})
	decodeNoMatch := makePDPod("decode-nomatch", "rs-nomatch", "decode", map[string]string{constants.ModelAnnoConfig: annoNoMatch})
	allPods := []*v1.Pod{prefillMatch, decodeMatch, prefillNoMatch, decodeNoMatch}

	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "hello world", "req-1", "user")
	p, d, err := r.filterPrefillDecodePods(ctx, allPods)
	assert.NoError(t, err)
	assert.Equal(t, "prefill-match", p.Name)
	assert.Equal(t, "decode-match", d.Name)
}

func TestFilterPrefillDecodePods_BucketingDisabledIgnoresAnnotations(t *testing.T) {
	withPromptLengthBucketing(t, false)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	// Narrow bucket that would not match any reasonable prompt length.
	annoNarrow := pdConfigAnnotation(99999, 100000, false)
	prefill := makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoNarrow})
	decode := makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoNarrow})

	// With bucketing disabled, annotations are ignored and the pod is selected normally.
	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "hello", "req", "user")
	p, d, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{prefill, decode})
	assert.NoError(t, err)
	assert.NotNil(t, p)
	assert.NotNil(t, d)
}

func TestFilterPrefillDecodePods_MultipleBucketsCombinedFallback(t *testing.T) {
	// With two unreachably high-range PD buckets and a combined pod,
	// any short test prompt falls outside both buckets and routes to combined.
	// Using [99999, 199999] ensures no realistic test message hits either bucket
	// regardless of tokenizer (tiktoken or character-based).
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	annoHigh1 := pdConfigAnnotation(99999, 149999, false)
	annoHigh2 := pdConfigAnnotation(150000, 199999, false)
	annoCombined := pdConfigAnnotation(0, 0, true)

	prefillHigh1 := makePDPod("prefill-high1", "rs-high1", "prefill", map[string]string{constants.ModelAnnoConfig: annoHigh1})
	decodeHigh1 := makePDPod("decode-high1", "rs-high1", "decode", map[string]string{constants.ModelAnnoConfig: annoHigh1})
	prefillHigh2 := makePDPod("prefill-high2", "rs-high2", "prefill", map[string]string{constants.ModelAnnoConfig: annoHigh2})
	decodeHigh2 := makePDPod("decode-high2", "rs-high2", "decode", map[string]string{constants.ModelAnnoConfig: annoHigh2})
	combined := makePDPod("combined-1", "rs-comb", "combined", map[string]string{constants.ModelAnnoConfig: annoCombined})

	allPods := []*v1.Pod{prefillHigh1, decodeHigh1, prefillHigh2, decodeHigh2, combined}

	ctx := types.NewRoutingContext(context.Background(), "pd", "model", "say test", "req-fallback", "user")
	p, d, err := r.filterPrefillDecodePods(ctx, allPods)
	assert.NoError(t, err)
	assert.Nil(t, p, "combined routing should not set a prefill pod")
	assert.NotNil(t, d)
	assert.Equal(t, "combined-1", d.Name)
}

// --- bucket serve ---

// withBucketServe installs the process defaults of AIBRIX_BUCKET_SERVE and
// AIBRIX_BUCKET_SERVE_MODE for one test, the way withPromptLengthBucketing
// installs the bucketing switch. The prefill load-imbalance spread is tightened
// so the load fast path fires on a handful of tracked requests.
func withBucketServe(t *testing.T, enabled bool, mode pd.BucketMode) {
	t.Helper()
	restore := types.DefaultRoutingOverrides()
	next := *restore
	next.PD.BucketServe = enabled
	next.PD.BucketServeMode = string(mode)
	next.PD.Spreads.PrefillLoadImbalanceMinSpread = 1
	types.SetDefaultRoutingOverrides(&next)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restore) })
}

// bucketServeRouter builds a test router carrying a bucket-serve tracker, the
// way NewPDRouterWithCacheAndPrefixIndexer builds one.
func bucketServeRouter() *pdRouter {
	return &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
		bucketServe:           pd.NewBucketServeTracker(),
	}
}

// bucketServeFleet returns two rolesets that declare the same prompt-length
// range, so the planner has a shared range to band: rs-a covers the lower half
// of it and rs-b the upper half.
func bucketServeFleet(maxLength int) []*v1.Pod {
	anno := pdConfigAnnotation(0, maxLength, false)
	return []*v1.Pod{
		makePDPod("prefill-a", "rs-a", "prefill", map[string]string{constants.ModelAnnoConfig: anno}),
		makePDPod("decode-a", "rs-a", "decode", map[string]string{constants.ModelAnnoConfig: anno}),
		makePDPod("prefill-b", "rs-b", "prefill", map[string]string{constants.ModelAnnoConfig: anno}),
		makePDPod("decode-b", "rs-b", "decode", map[string]string{constants.ModelAnnoConfig: anno}),
	}
}

// seedBucketServeCounts records one request per length between the two message
// lengths, so the planner request-count cut lands halfway between them.
func seedBucketServeCounts(t *testing.T, r *pdRouter, mode pd.BucketMode, model string, from, to int) {
	t.Helper()
	now := time.Now()
	for length := from; length <= to; length++ {
		r.bucketServe.Band(model, mode, length, now, nil)
	}
}

// planMetrics is the pd_bucket_serve_* emission of one test: every call, in
// order, keyed by metric name.
type planMetrics struct {
	counters map[string][]map[string]string
	gauges   map[string][]map[string]string
}

// capturePlanMetrics records the pd_bucket_serve_* counter and gauge emissions
// of one test.
func capturePlanMetrics(t *testing.T, r *pdRouter) func() planMetrics {
	t.Helper()
	calls := planMetrics{counters: map[string][]map[string]string{}, gauges: map[string][]map[string]string{}}
	record := func(dst map[string][]map[string]string) func(string, map[string]string) {
		return func(name string, labels map[string]string) {
			if !strings.HasPrefix(name, "pd_bucket_serve_") {
				return
			}
			copy := make(map[string]string, len(labels))
			for labelName, labelValue := range labels {
				copy[labelName] = labelValue
			}
			dst[name] = append(dst[name], copy)
		}
	}
	r.bucketServeMetricObserver = &bucketServeMetricObserver{
		counter: record(calls.counters),
		gauge:   record(calls.gauges),
	}
	return func() planMetrics { return calls }
}

// bucketServeRequestLengths returns one short and one long message, with their
// tokenized lengths, so the test does not depend on which tokenizer the
// environment selects.
func bucketServeRequestLengths(t *testing.T, model string) (shortCtx, longCtx *types.RoutingContext, shortLength, longLength int) {
	t.Helper()
	shortCtx = types.NewRoutingContext(context.Background(), "pd", model, strings.Repeat("s", 1000), "req-band-short", "user")
	var err error
	shortLength, err = shortCtx.PromptLength()
	require.NoError(t, err)
	longCtx = types.NewRoutingContext(context.Background(), "pd", model, strings.Repeat("l", 3000), "req-band-long", "user")
	longLength, err = longCtx.PromptLength()
	require.NoError(t, err)
	require.Less(t, shortLength, longLength, "the two messages must tokenize to different lengths")
	return shortCtx, longCtx, shortLength, longLength
}

func TestFilterPrefillDecodePods_BucketServeBandPicksTheRoleset(t *testing.T) {
	withPromptLengthBucketing(t, true)
	withBucketServe(t, true, pd.BucketModeRPS)

	r := bucketServeRouter()
	shortCtx, longCtx, shortLength, longLength := bucketServeRequestLengths(t, "band-model")
	seedBucketServeCounts(t, r, pd.BucketModeRPS, "band-model", shortLength, longLength)
	pods := bucketServeFleet(2 * longLength)
	metricsSeen := capturePlanMetrics(t, r)

	// Both rolesets declare the same range, so the plan splits it: the shorter
	// half is banded to rs-a, the longer half to rs-b. Without the plan both
	// requests would score against every roleset.
	p, d, err := r.filterPrefillDecodePods(shortCtx, pods)
	require.NoError(t, err)
	assert.Equal(t, "prefill-a", p.Name)
	assert.Equal(t, "decode-a", d.Name)

	p, d, err = r.filterPrefillDecodePods(longCtx, pods)
	require.NoError(t, err)
	assert.Equal(t, "prefill-b", p.Name)
	assert.Equal(t, "decode-b", d.Name)

	// Each request reports the roleset its band picked, so the counters join
	// the pods that received the band.
	var banded []string
	for _, labels := range metricsSeen().counters[metrics.PDBucketServeBandTotal] {
		banded = append(banded, labels["roleset"])
	}
	assert.Equal(t, []string{"rs-a", "rs-b"}, banded)
	assert.NotEmpty(t, metricsSeen().counters[metrics.PDBucketServePromptTokensTotal],
		"the banded prompt tokens are counted per roleset")

	// The plan publishes one upper bound per banded roleset.
	var bounded []string
	for _, labels := range metricsSeen().gauges[metrics.PDBucketServeBandMax] {
		bounded = append(bounded, labels["roleset"])
	}
	assert.ElementsMatch(t, []string{"rs-a", "rs-b"}, bounded)
}

func TestFilterPrefillDecodePods_BucketServeBandLosesToLoadImbalance(t *testing.T) {
	withPromptLengthBucketing(t, true)
	withBucketServe(t, true, pd.BucketModeRPS)

	r := bucketServeRouter()
	_, longCtx, shortLength, longLength := bucketServeRequestLengths(t, "band-model")
	seedBucketServeCounts(t, r, pd.BucketModeRPS, "band-model", shortLength, longLength)
	pods := bucketServeFleet(2 * longLength)
	metricsSeen := capturePlanMetrics(t, r)

	// The long half is banded to rs-b, but rs-b is the loaded roleset: the
	// prefill fast path narrows to the idle rs-a first, so the band cannot pull
	// the request back. The plan is a preference, not a gate, and the request
	// that was not banded is not counted as one. The seed registers the load
	// under the pod key the tracker reads: the fleet pods carry no namespace.
	for i := 0; i < 3; i++ {
		r.prefillRequestTracker.AddPrefillRequest("inflight-"+strconv.Itoa(i), utils.GeneratePodKey("", "prefill-b"))
	}
	p, d, err := r.filterPrefillDecodePods(longCtx, pods)
	require.NoError(t, err)
	assert.Equal(t, "prefill-a", p.Name)
	assert.Equal(t, "decode-a", d.Name)
	assert.Empty(t, metricsSeen().counters[metrics.PDBucketServeBandTotal])
}

func TestFilterPrefillDecodePods_BucketServeOffKeepsThePlannerIdle(t *testing.T) {
	withPromptLengthBucketing(t, true)
	withBucketServe(t, false, pd.BucketModeRPS)

	r := bucketServeRouter()
	shortCtx, _, shortLength, longLength := bucketServeRequestLengths(t, "band-model")
	seedBucketServeCounts(t, r, pd.BucketModeRPS, "band-model", shortLength, longLength)
	metricsSeen := capturePlanMetrics(t, r)

	p, d, err := r.filterPrefillDecodePods(shortCtx, bucketServeFleet(2*longLength))
	require.NoError(t, err)
	require.NotNil(t, p)
	require.NotNil(t, d)
	assert.Empty(t, metricsSeen().counters, "with the switch off the planner records nothing")
	assert.Empty(t, metricsSeen().gauges, "with the switch off the planner publishes nothing")
}

func TestFilterPrefillDecodePods(t *testing.T) {
	tests := []struct {
		name          string
		pods          []*v1.Pod
		expectPrefill string
		expectDecode  string
		expectError   bool
		errorContains string
	}{
		{
			name: "basic successful filtering",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-test",
			expectDecode:  "decode-test",
			expectError:   false,
		},
		{
			name: "pods without roleset-name label are ignored",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "no-roleset", Labels: map[string]string{"role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-test",
			expectDecode:  "decode-test",
			expectError:   false,
		},
		{
			name: "pods without role-name label are ignored",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "no-role", Labels: map[string]string{"roleset-name": "test"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-test",
			expectDecode:  "decode-test",
			expectError:   false,
		},
		{
			name: "pods with empty labels are ignored",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "no-labels"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-test",
			expectDecode:  "decode-test",
			expectError:   false,
		},
		{
			name: "pods with unknown roles are ignored",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "unknown-role", Labels: map[string]string{"roleset-name": "test", "role-name": "unknown"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-test",
			expectDecode:  "decode-test",
			expectError:   false,
		},
		{
			name: "multi-node setup - only pods with PodGroupIndex=0 are selected",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-node0", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-node1", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-node0", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-node1", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "1"}}},
			},
			expectPrefill: "prefill-node0",
			expectDecode:  "decode-node0",
			expectError:   false,
		},
		{
			name: "backward compatibility - pods without PodGroupIndex are included",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-legacy", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-legacy", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectPrefill: "prefill-legacy",
			expectDecode:  "decode-legacy",
			expectError:   false,
		},
		{
			name: "error - no prefill pods",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-test", Labels: map[string]string{"roleset-name": "test", "role-name": "decode"}}},
			},
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
		{
			name: "error - no decode pods",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-test", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill"}}},
			},
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
		{
			name: "error - no valid pods at all",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "invalid1", Labels: map[string]string{"role-name": "other"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "invalid2", Labels: map[string]string{"roleset-name": "test"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "invalid3"}},
			},
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
		{
			name: "error - only multi-node pods with PodGroupIndex=1 (no HTTP server)",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-node1", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-node1", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "1"}}},
			},
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
		{
			name: "edge case - PodGroupIndex with invalid values",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-invalid", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "invalid"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
			},
			expectPrefill: "prefill-valid",
			expectDecode:  "decode-valid",
			expectError:   false,
		},
		{
			name: "edge case - empty PodGroupIndex value",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-empty", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": ""}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
			},
			expectPrefill: "prefill-valid",
			expectDecode:  "decode-valid",
			expectError:   false,
		},
		{
			name: "edge case - negative PodGroupIndex",
			pods: []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-negative", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "-1"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "prefill", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-valid", Labels: map[string]string{"roleset-name": "test", "role-name": "decode", "stormservice.orchestration.aibrix.ai/pod-group-index": "0"}}},
			},
			expectPrefill: "prefill-valid",
			expectDecode:  "decode-valid",
			expectError:   false,
		},
		{
			name:          "empty pod list",
			pods:          []*v1.Pod{},
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
		{
			name:          "nil pod list",
			pods:          nil,
			expectError:   true,
			errorContains: "prefill pods are not ready: prefill=0, decode=0",
		},
	}

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		selectionCounts:       map[string]int64{},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.NewRoutingContext(context.Background(), "test", "model", "message", "test-request", "user")
			prefill, decode, err := r.filterPrefillDecodePods(ctx, tt.pods)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
				assert.Nil(t, prefill)
				assert.Nil(t, decode)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, prefill)
				assert.NotNil(t, decode)
				assert.Equal(t, tt.expectPrefill, prefill.Name)
				assert.Equal(t, tt.expectDecode, decode.Name)
			}
		})
	}
}

func TestIsPodSuitableForPromptLength(t *testing.T) {
	tests := []struct {
		name         string
		minLen       int
		maxLen       int
		promptLength int
		expected     bool
	}{
		{
			name:         "no prompt length range configured",
			minLen:       0,
			maxLen:       math.MaxInt32,
			promptLength: 1000,
			expected:     true,
		},
		{
			name:         "prompt length exactly at min",
			minLen:       1000,
			maxLen:       2000,
			promptLength: 1000,
			expected:     true,
		},
		{
			name:         "prompt length exactly at max",
			minLen:       1000,
			maxLen:       2000,
			promptLength: 2000,
			expected:     true,
		},
		{
			name:         "prompt length in middle of range",
			minLen:       1000,
			maxLen:       2000,
			promptLength: 1500,
			expected:     true,
		},
		{
			name:         "prompt length below min",
			minLen:       1000,
			maxLen:       2000,
			promptLength: 900,
			expected:     false,
		},
		{
			name:         "prompt length above max",
			minLen:       1000,
			maxLen:       2000,
			promptLength: 2100,
			expected:     false,
		},
		{
			name:         "prompt length min larger than max",
			minLen:       2000,
			maxLen:       1000,
			promptLength: 1000,
			expected:     false,
		},
	}

	router := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		httpClient:            &http.Client{},
	}
	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "", "req", "user")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := pdConfigAnnotation(tt.minLen, tt.maxLen, false)
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Annotations: map[string]string{constants.ModelAnnoConfig: config}}}
			result := router.isPodSuitableForPromptLength(ctx, pod, tt.promptLength)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func podNames(pods []*v1.Pod) []string {
	names := make([]string, len(pods))
	for i, p := range pods {
		names[i] = p.Name
	}
	return names
}

func TestCollectAndBucketPods(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "hello world", "req-1", "user")
	router := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		httpClient:            &http.Client{},
	}

	// Annotations for prompt-length bucketing tests.
	// promptLength for "hello world" (11 chars with character tokenizer) = 11.
	annoShort := pdConfigAnnotation(0, 100, false)    // suitable for promptLength=11
	annoLong := pdConfigAnnotation(1000, 9999, false) // not suitable for promptLength=11

	t.Run("complete roleset included", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", nil),
			makePDPod("decode-1", "rs1", "decode", nil),
		}
		prefills, decodes, bucketPrefills, bucketDecodes, combined := router.collectAndBucketPods(ctx, pods, 11)

		assert.ElementsMatch(t, []string{"prefill-1"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-1"}, podNames(decodes))
		assert.Empty(t, bucketPrefills)
		assert.Empty(t, bucketDecodes)
		assert.Empty(t, combined)
	})

	t.Run("incomplete roleset - only prefill - excluded", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			makePDPod("prefill-only", "rs1", "prefill", nil),
		}
		prefills, decodes, _, _, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.Empty(t, prefills)
		assert.Empty(t, decodes)
	})

	t.Run("incomplete roleset - only decode - excluded", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			makePDPod("decode-only", "rs1", "decode", nil),
		}
		prefills, decodes, _, _, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.Empty(t, prefills)
		assert.Empty(t, decodes)
	})

	t.Run("multiple rolesets - complete ones included, incomplete excluded", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			makePDPod("prefill-rs1", "rs1", "prefill", nil),
			makePDPod("decode-rs1", "rs1", "decode", nil),
			makePDPod("prefill-rs2", "rs2", "prefill", nil),
			makePDPod("decode-rs2", "rs2", "decode", nil),
			makePDPod("orphan-prefill", "rs3", "prefill", nil), // no matching decode
		}
		prefills, decodes, _, _, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"prefill-rs1", "prefill-rs2"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-rs1", "decode-rs2"}, podNames(decodes))
	})

	t.Run("partial decode replicas still eligible when peer roleset has more decodes", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			pdPodWithReplica("prefill-rs1", "rs1", "prefill", "0", nil),
			pdPodWithReplica("decode-rs1", "rs1", "decode", "0", nil),
			pdPodWithReplica("prefill-rs2", "rs2", "prefill", "0", nil),
			pdPodWithReplica("decode-rs2-a", "rs2", "decode", "0", nil),
			pdPodWithReplica("decode-rs2-b", "rs2", "decode", "1", nil),
		}
		prefills, decodes, _, _, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"prefill-rs1", "prefill-rs2"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-rs1", "decode-rs2-a", "decode-rs2-b"}, podNames(decodes))
	})

	t.Run("bucketing: both sides suitable - roleset included in bucketed slices", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoShort}),
		}
		_, _, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"prefill-1"}, podNames(bucketPrefills))
		assert.ElementsMatch(t, []string{"decode-1"}, podNames(bucketDecodes))
	})

	t.Run("bucketing: prefill suitable but decode not - roleset excluded from bucketed slices", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoLong}),
		}
		prefills, decodes, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)
		// Base slices still contain the complete roleset.
		assert.ElementsMatch(t, []string{"prefill-1"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-1"}, podNames(decodes))
		// Bucketed slices must be empty: decode is not suitable so the pair is rejected.
		assert.Empty(t, bucketPrefills, "half-pair must not appear in bucketed prefills")
		assert.Empty(t, bucketDecodes, "half-pair must not appear in bucketed decodes")
	})

	t.Run("bucketing: decode suitable but prefill not - roleset excluded from bucketed slices", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoLong}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoShort}),
		}
		_, _, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.Empty(t, bucketPrefills, "half-pair must not appear in bucketed prefills")
		assert.Empty(t, bucketDecodes, "half-pair must not appear in bucketed decodes")
	})

	t.Run("bucketing: neither side suitable - roleset excluded from bucketed slices", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoLong}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoLong}),
		}
		_, _, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.Empty(t, bucketPrefills)
		assert.Empty(t, bucketDecodes)
	})

	t.Run("bucketing: multiple rolesets - only fully-suitable roleset enters bucketed slices", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		pods := []*v1.Pod{
			// rs1: both suitable
			makePDPod("prefill-rs1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-rs1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoShort}),
			// rs2: prefill suitable, decode not
			makePDPod("prefill-rs2", "rs2", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-rs2", "rs2", "decode", map[string]string{constants.ModelAnnoConfig: annoLong}),
		}
		prefills, decodes, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)

		// Only rs1 is fully suitable for the bucket.
		assert.ElementsMatch(t, []string{"prefill-rs1"}, podNames(bucketPrefills))
		assert.ElementsMatch(t, []string{"decode-rs1"}, podNames(bucketDecodes))
		// Because bucketed slices are non-empty, the base slices are overridden with them.
		assert.ElementsMatch(t, []string{"prefill-rs1"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-rs1"}, podNames(decodes))
	})

	t.Run("bucketing disabled: annotations ignored, bucketed slices always empty", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoShort}),
		}
		prefills, decodes, bucketPrefills, bucketDecodes, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"prefill-1"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-1"}, podNames(decodes))
		assert.Empty(t, bucketPrefills)
		assert.Empty(t, bucketDecodes)
	})

	t.Run("bucketing: combined pods collected", func(t *testing.T) {
		withPromptLengthBucketing(t, true)

		annoCombined := pdConfigAnnotation(0, 100, true)
		pods := []*v1.Pod{
			makePDPod("prefill-1", "rs1", "prefill", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("decode-1", "rs1", "decode", map[string]string{constants.ModelAnnoConfig: annoShort}),
			makePDPod("combined-1", "rs2", "combined", map[string]string{constants.ModelAnnoConfig: annoCombined}),
		}
		_, _, _, _, combinedPods := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"combined-1"}, podNames(combinedPods))
	})

	t.Run("pods missing roleset label are ignored entirely", func(t *testing.T) {
		withPromptLengthBucketing(t, false)

		pods := []*v1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "no-roleset", Labels: map[string]string{PDRoleIdentifier: "prefill"}}},
			makePDPod("prefill-1", "rs1", "prefill", nil),
			makePDPod("decode-1", "rs1", "decode", nil),
		}
		prefills, decodes, _, _, _ := router.collectAndBucketPods(ctx, pods, 11)
		assert.ElementsMatch(t, []string{"prefill-1"}, podNames(prefills))
		assert.ElementsMatch(t, []string{"decode-1"}, podNames(decodes))
	})
}

func TestFilterPrefillDecodePods_SelectCorrectBucketPods(t *testing.T) {
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	// Pods use model.aibrix.ai/config annotation (not labels) for prompt length bucketing.
	configOK := pdConfigAnnotation(0, 1000000, false)
	configBlocked := pdConfigAnnotation(1000000, 2000000, false)
	prefillOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "prefill"}, Annotations: map[string]string{constants.ModelAnnoConfig: configOK}}}
	prefillBlocked := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-blocked", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "prefill"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}
	decodeOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "decode-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "decode"}, Annotations: map[string]string{constants.ModelAnnoConfig: configOK}}}
	decodeBlocked := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "decode-blocked", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "decode"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}

	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "short", "req-bucket", "user")
	prefill, decode, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{prefillOK, prefillBlocked, decodeOK, decodeBlocked})
	assert.NoError(t, err)
	assert.NotNil(t, prefill)
	assert.NotNil(t, decode)
	assert.Equal(t, "prefill-ok", prefill.Name)
	assert.Equal(t, "decode-ok", decode.Name)
}

func TestFilterPrefillDecodePods_CombinedFallbackBucketing(t *testing.T) {
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	// prefill/decode with 0-1 range: blocked for "say test" (prompt length > 1)
	// combined with 0-1000000 + combined:true: suitable for fallback
	configBlocked := pdConfigAnnotation(0, 1, false)
	configCombined := pdConfigAnnotation(0, 1000000, true)
	combined := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "combined-1", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "combined"}, Annotations: map[string]string{constants.ModelAnnoConfig: configCombined}}}
	prefillOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "prefill"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}
	decodeOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "decode-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "decode"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}

	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "say test", "req-combined", "user")
	prefill, decode, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{prefillOK, decodeOK, combined})
	assert.NoError(t, err)
	assert.Nil(t, prefill)
	assert.NotNil(t, decode)
	assert.Equal(t, "combined-1", decode.Name)
	assert.Equal(t, 0, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillOK.Namespace, prefillOK.Name)))
}

func TestFilterPrefillDecodePods_BucketDecodeDownFallbackToCombined(t *testing.T) {
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	// Build a prompt that tokenizes to exactly 20 tokens (medium bucket: 16–32).
	mediumPrompt := ""
	for len(mediumPrompt) < 4096 {
		tokens, err := utils.TokenizeInputText(mediumPrompt)
		if err != nil {
			t.Fatalf("tokenize: %v", err)
		}
		if len(tokens) == 20 {
			break
		}
		mediumPrompt += "a"
	}
	tokens, err := utils.TokenizeInputText(mediumPrompt)
	if err != nil {
		t.Fatalf("tokenize: %v", err)
	}
	if len(tokens) != 20 {
		t.Fatalf("expected 20 tokens, got %d", len(tokens))
	}

	configShort := pdConfigAnnotation(0, 15, false)
	configMedium := pdConfigAnnotation(16, 32, false)
	configCombined := pdConfigAnnotation(0, 0, true)

	shortPrefill := makePDPod("prefill-short", "rs-short", "prefill", map[string]string{constants.ModelAnnoConfig: configShort})
	shortDecode := makePDPod("decode-short", "rs-short", "decode", map[string]string{constants.ModelAnnoConfig: configShort})
	medPrefill := makePDPod("prefill-med", "rs-med", "prefill", map[string]string{constants.ModelAnnoConfig: configMedium})
	// Medium decode is down — only prefill remains.
	combined := makePDPod("combined-1", "rs-comb", "combined", map[string]string{constants.ModelAnnoConfig: configCombined})

	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", mediumPrompt, "req-decode-down", "user")
	prefill, decode, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{shortPrefill, shortDecode, medPrefill, combined})
	assert.NoError(t, err)
	assert.Nil(t, prefill, "combined routing should not set a prefill pod")
	assert.NotNil(t, decode)
	assert.Equal(t, "combined-1", decode.Name)
}

func TestFilterPrefillDecodePods_NoBucketMatchNoCombined(t *testing.T) {
	withPromptLengthBucketing(t, true)

	r := pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
		prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		httpClient:            &http.Client{},
		selectionCounts:       map[string]int64{},
	}

	configBlocked := pdConfigAnnotation(0, 1, false)
	prefillOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "prefill"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}
	decodeOK := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "decode-ok", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "decode"}, Annotations: map[string]string{constants.ModelAnnoConfig: configBlocked}}}

	ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "say test", "req-no-bucket", "user")
	prefill, decode, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{prefillOK, decodeOK})
	assert.Error(t, err)
	assert.Nil(t, prefill)
	assert.Nil(t, decode)
	assert.Contains(t, err.Error(), "no prompt-length bucket matches")
}

func TestFilterPrefillDecodePods_CombinedPickImbalance(t *testing.T) {
	withPromptLengthBucketing(t, true)

	tests := []struct {
		name           string
		prefillWait    float64
		decodeWait     float64
		combinedWait   float64
		combinedDrain  float64
		expectCombined bool
	}{
		{
			name:           "combined low load -> pick combined",
			prefillWait:    200,
			decodeWait:     30,
			combinedWait:   0,
			combinedDrain:  200,
			expectCombined: true,
		},
		{
			name:           "combined high load -> do not pick combined",
			prefillWait:    200,
			decodeWait:     30,
			combinedWait:   100,
			combinedDrain:  100,
			expectCombined: false,
		},
	}

	configPrefillDecode := pdConfigAnnotation(0, 1000000, false)
	configCombined := pdConfigAnnotation(0, 1000000, true)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefill := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prefill-high", Namespace: "default", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "prefill", constants.ModelLabelName: "test-model"}, Annotations: map[string]string{constants.ModelAnnoConfig: configPrefillDecode}}}
			decode := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "decode-mid", Namespace: "default", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "decode", constants.ModelLabelName: "test-model"}, Annotations: map[string]string{constants.ModelAnnoConfig: configPrefillDecode}}}
			combined := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "combined-low", Namespace: "default", Labels: map[string]string{PDRoleSetIdentifier: "rs1", PDRoleIdentifier: "combined", constants.ModelLabelName: "test-model"}, Annotations: map[string]string{constants.ModelAnnoConfig: configCombined}}}

			metricsMap := map[string]map[string]metrics.MetricValue{}
			vecDrain100 := model.Vector{&model.Sample{Metric: model.Metric{"__name__": "drain_rate_1m"}, Value: model.SampleValue(100)}}
			var drain100 model.Value = vecDrain100
			vecDrainComb := model.Vector{&model.Sample{Metric: model.Metric{"__name__": "drain_rate_1m"}, Value: model.SampleValue(tt.combinedDrain)}}
			var drainComb model.Value = vecDrainComb

			metricsMap[prefill.Name] = map[string]metrics.MetricValue{
				metrics.NumRequestsWaiting:          &metrics.SimpleMetricValue{Value: tt.prefillWait},
				metrics.NumPrefillPreallocQueueReqs: &metrics.SimpleMetricValue{Value: 0},
				metrics.NumDecodePreallocQueueReqs:  &metrics.SimpleMetricValue{Value: 0},
				metrics.DrainRate1m:                 &metrics.PrometheusMetricValue{Result: &drain100},
			}
			metricsMap[decode.Name] = map[string]metrics.MetricValue{
				metrics.NumRequestsWaiting:              &metrics.SimpleMetricValue{Value: tt.decodeWait},
				metrics.NumPrefillPreallocQueueReqs:     &metrics.SimpleMetricValue{Value: 0},
				metrics.NumDecodePreallocQueueReqs:      &metrics.SimpleMetricValue{Value: 0},
				metrics.DrainRate1m:                     &metrics.PrometheusMetricValue{Result: &drain100},
				metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 1},
				metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 100},
				metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.5},
			}
			metricsMap[combined.Name] = map[string]metrics.MetricValue{
				metrics.NumRequestsWaiting:          &metrics.SimpleMetricValue{Value: tt.combinedWait},
				metrics.NumPrefillPreallocQueueReqs: &metrics.SimpleMetricValue{Value: 0},
				metrics.NumDecodePreallocQueueReqs:  &metrics.SimpleMetricValue{Value: 0},
				metrics.DrainRate1m:                 &metrics.PrometheusMetricValue{Result: &drainComb},
			}

			cacheStore := cache.NewWithPodsMetricsForTest([]*v1.Pod{prefill, decode, combined}, "test-model", metricsMap)
			r := pdRouter{
				cache:                 cacheStore,
				prefillPolicy:         pd.NewPrefixCachePrefillPolicy(tokenizer.NewCharacterTokenizer(), prefixcacheindexer.NewPrefixHashTable()),
				prefixCacheIndexer:    prefixcacheindexer.NewPrefixHashTable(),
				prefillRequestTracker: pd.NewPrefillRequestTracker(),
				httpClient:            &http.Client{},
				selectionCounts:       map[string]int64{},
			}

			ctx := types.NewRoutingContext(context.Background(), "pd", "test-model", "short", "req-combined-pick", "user")
			p, d, err := r.filterPrefillDecodePods(ctx, []*v1.Pod{prefill, decode, combined})
			assert.NoError(t, err)

			if tt.expectCombined {
				assert.Nil(t, p)
				assert.NotNil(t, d)
				assert.Equal(t, "combined-low", d.Name)
			} else {
				assert.NotNil(t, p)
				assert.NotNil(t, d)
				assert.Equal(t, "decode-mid", d.Name)
				assert.NotEqual(t, "combined-low", d.Name)
			}
		})
	}
}
