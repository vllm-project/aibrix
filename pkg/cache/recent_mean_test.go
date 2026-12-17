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

package cache

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// seedMean1m records a histogram snapshot taken age ago, as an earlier scrape would have.
func seedMean1m(pod *Pod, model, metric string, sum, count float64, age time.Duration) {
	rateCalculator.mu.Lock()
	defer rateCalculator.mu.Unlock()
	key := rateHistoryKey(pod, model, RecentMeanMetricName(metric))
	rateCalculator.history[key] = append(rateCalculator.history[key],
		MetricSnapshot{Value: sum, Count: count, Timestamp: time.Now().Add(-age)})
}

func TestCalculateMean1m(t *testing.T) {
	const model, metric = "m", metrics.RequestQueueTimeSeconds
	hist := func(sum, count float64) *metrics.HistogramMetricValue {
		return &metrics.HistogramMetricValue{Sum: sum, Count: count}
	}

	t.Run("mean of the observations in the window", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "slow-pod")
		purgeRateHistory(t, pod)
		// 100000 requests queued 0.05 s each, then 300 queued 2 s each in the last minute.
		seedMean1m(pod, model, metric, 100000*0.05, 100000, time.Minute)

		mean, ok := c.calculateMean1m(pod, model, metric, hist(100000*0.05+300*2, 100300))

		require.True(t, ok)
		require.InDelta(t, 2.0, mean, 1e-9)
		// The lifetime mean of the same histogram has hardly moved.
		require.InDelta(t, 0.0558, hist(100000*0.05+300*2, 100300).GetMean(), 1e-4)
	})

	t.Run("no observation in the window", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "idle-pod")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 500, 1000, time.Minute)

		_, ok := c.calculateMean1m(pod, model, metric, hist(500, 1000))

		require.False(t, ok)
	})

	t.Run("too few observations in the window", func(t *testing.T) {
		// One 40 s request on a pod that is otherwise at 2 s must not stand for the
		// whole minute; five observations are enough to trust.
		for _, tc := range []struct {
			observations float64
			wantOK       bool
		}{{1, false}, {recentMeanMinSamples - 1, false}, {recentMeanMinSamples, true}} {
			c, pod := &Store{}, namespacedTestPod("ns", "quiet-pod")
			purgeRateHistory(t, pod)
			seedMean1m(pod, model, metric, 200, 100, time.Minute)

			mean, ok := c.calculateMean1m(pod, model, metric, hist(200+40*tc.observations, 100+tc.observations))

			require.Equal(t, tc.wantOK, ok, "%v observations", tc.observations)
			if ok {
				require.InDelta(t, 40.0, mean, 1e-9)
			}
			purgeRateHistoryNow(pod)
		}
	})

	t.Run("engine restart inside the window", func(t *testing.T) {
		// A young pod had served 100 requests at 0.05 s, restarted, and then served
		// 110 requests at 2 s inside the minute. Base-to-now alone would report
		// (220 - 5) / (110 - 100) = 21.5 s instead of 2 s.
		c, pod := &Store{}, namespacedTestPod("ns", "restarted-in-window")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 5, 100, time.Minute)
		seedMean1m(pod, model, metric, 6, 3, 30*time.Second) // counters started again

		_, ok := c.calculateMean1m(pod, model, metric, hist(220, 110))

		require.False(t, ok, "a restart inside the window falls back to the lifetime mean")
	})

	t.Run("growing counters across several snapshots are used", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "steady-pod")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 5, 100, time.Minute)
		seedMean1m(pod, model, metric, 105, 150, 30*time.Second)

		mean, ok := c.calculateMean1m(pod, model, metric, hist(205, 200))

		require.True(t, ok)
		require.InDelta(t, 2.0, mean, 1e-9) // (205 - 5) / (200 - 100)
	})

	t.Run("restart seen only at the current sample", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "restarted-just-now")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 50, 500, time.Minute)
		seedMean1m(pod, model, metric, 60, 520, 30*time.Second)

		_, ok := c.calculateMean1m(pod, model, metric, hist(1, 1))

		require.False(t, ok)
	})

	t.Run("too little history", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "new-pod")
		purgeRateHistory(t, pod)

		_, ok := c.calculateMean1m(pod, model, metric, hist(10, 20))
		require.False(t, ok, "first scrape")

		purgeRateHistoryNow(pod)
		seedMean1m(pod, model, metric, 10, 20, 6*time.Second)
		_, ok = c.calculateMean1m(pod, model, metric, hist(30, 40))
		require.False(t, ok, "6 s of history is under the 10 s minimum")
	})

	t.Run("histogram reset by an engine restart", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "restarted-pod")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 5000, 100000, time.Minute)

		_, ok := c.calculateMean1m(pod, model, metric, hist(30, 10))

		require.False(t, ok, "a reset falls back to the lifetime mean")
	})
}

func TestUpdateRecentMean(t *testing.T) {
	const model, metric = "m", metrics.RequestQueueTimeSeconds
	recentName := RecentMeanMetricName(metric)

	t.Run("stores the recent mean, then removes it when the window is empty", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "pod-a")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metric, 100, 100, time.Minute)

		c.updateRecentMean(pod, model, metric, &metrics.HistogramMetricValue{Sum: 120, Count: 110})
		stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, recentName))
		require.True(t, ok)
		require.InDelta(t, 2.0, stored.Value.GetSimpleValue(), 1e-9)

		// A new history in which the count did not move: nothing to average.
		purgeRateHistoryNow(pod)
		seedMean1m(pod, model, metric, 120, 110, time.Minute)
		c.updateRecentMean(pod, model, metric, &metrics.HistogramMetricValue{Sum: 120, Count: 110})
		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, recentName))
		require.False(t, ok, "a stale recent mean must not outlive its window")
	})

	t.Run("ignores histograms the routers do not score by", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "pod-b")
		purgeRateHistory(t, pod)
		seedMean1m(pod, model, metrics.E2ERequestLatencySeconds, 100, 100, time.Minute)

		c.updateRecentMean(pod, model, metrics.E2ERequestLatencySeconds, &metrics.HistogramMetricValue{Sum: 120, Count: 110})

		_, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(metrics.E2ERequestLatencySeconds)))
		require.False(t, ok)
	})

	t.Run("tracks all registered 1m rolling-mean histograms", func(t *testing.T) {
		registered := []string{
			metrics.RequestQueueTimeSeconds,
			metrics.RequestPrefillTimeSeconds,
			metrics.RequestDecodeTimeSeconds,
			metrics.RequestInferenceTimeSeconds,
			metrics.TimeToFirstTokenSeconds,
			metrics.TimePerOutputTokenSeconds,
			metrics.InterTokenLatencySeconds,
			metrics.RequestTimePerOutputTokenSeconds,
			metrics.RequestPromptTokens,
			metrics.RequestGenerationTokens,
		}
		require.Len(t, recentMeanHistograms, len(registered))
		c, pod := &Store{}, namespacedTestPod("ns", "pod-all-recent")
		purgeRateHistory(t, pod)
		for _, histName := range registered {
			seedMean1m(pod, model, histName, 100, 100, time.Minute)
			c.updateRecentMean(pod, model, histName, &metrics.HistogramMetricValue{Sum: 120, Count: 110})
			stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(histName)))
			require.True(t, ok, "%s should store a 1m rolling mean", histName)
			require.InDelta(t, 2.0, stored.Value.GetSimpleValue(), 1e-9, histName)
		}
	})
}

func seedPrefixCacheRatio1mAt(pod *Pod, model string, hits, queries float64, at time.Time) {
	rateCalculator.mu.Lock()
	defer rateCalculator.mu.Unlock()
	key := rateHistoryKey(pod, model, PrefixCacheHitRatio1m)
	rateCalculator.history[key] = append(rateCalculator.history[key],
		MetricSnapshot{Value: hits, Count: queries, Timestamp: at})
}

func TestCalculatePrefixCacheHitRatio1m(t *testing.T) {
	const model = "meta-llama/Llama-3.1-8B-Instruct"
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("steady-state ratio over 1m window", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-steady")
		purgeRateHistory(t, pod)
		// Lifetime hit rate is 10%, last-minute hit rate is 75%.
		seedPrefixCacheRatio1mAt(pod, model, 10000, 100000, baseTime)

		ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 10750, 101000, baseTime.Add(time.Minute))
		require.True(t, ok)
		require.InDelta(t, 0.75, ratio, 1e-9)
	})

	t.Run("zero hits reports 0.0 when enough queries occurred", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-zero-hits")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 500, 1000, baseTime)

		ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 500, 1000+prefixCacheRatioMinQueryTokens, baseTime.Add(time.Minute))
		require.True(t, ok)
		require.Equal(t, 0.0, ratio)
	})

	t.Run("clamps slight counter skew above 1.0", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-clamp")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 1000, 1000, baseTime)

		ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 1205, 1200, baseTime.Add(time.Minute))
		require.True(t, ok)
		require.Equal(t, 1.0, ratio)
	})

	t.Run("enforces minimum queried tokens threshold", func(t *testing.T) {
		for _, tc := range []struct {
			deltaQueries float64
			wantOK       bool
		}{
			{0, false},
			{prefixCacheRatioMinQueryTokens - 1, false},
			{prefixCacheRatioMinQueryTokens, true},
		} {
			c, pod := &Store{}, namespacedTestPod("ns", "prefix-min-queries")
			purgeRateHistory(t, pod)
			seedPrefixCacheRatio1mAt(pod, model, 100, 1000, baseTime)

			ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 100+tc.deltaQueries/2, 1000+tc.deltaQueries, baseTime.Add(time.Minute))
			require.Equal(t, tc.wantOK, ok, "deltaQueries=%v", tc.deltaQueries)
			if ok {
				require.InDelta(t, 0.5, ratio, 1e-9)
			}
			purgeRateHistoryNow(pod)
		}
	})

	t.Run("too little history", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-short-history")
		purgeRateHistory(t, pod)

		_, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 100, 200, baseTime)
		require.False(t, ok, "first scrape")

		_, ok = c.calculatePrefixCacheHitRatio1mAt(pod, model, 300, 600, baseTime.Add(6*time.Second))
		require.False(t, ok, "6s is under 10s minimum elapsed")
	})

	t.Run("rejects engine restart inside window or at current sample", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-restart-seeded")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 5000, 10000, baseTime)
		seedPrefixCacheRatio1mAt(pod, model, 10, 20, baseTime.Add(30*time.Second))

		_, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 6000, 12000, baseTime.Add(time.Minute))
		require.False(t, ok, "seeded restart inside window must be rejected")

		purgeRateHistoryNow(pod)
		seedPrefixCacheRatio1mAt(pod, model, 5000, 10000, baseTime)
		_, ok = c.calculatePrefixCacheHitRatio1mAt(pod, model, 4999, 10500, baseTime.Add(time.Minute))
		require.False(t, ok, "hits counter drop must be rejected")

		purgeRateHistoryNow(pod)
		seedPrefixCacheRatio1mAt(pod, model, 5000, 10000, baseTime)
		_, ok = c.calculatePrefixCacheHitRatio1mAt(pod, model, 5000, 9999, baseTime.Add(time.Minute))
		require.False(t, ok, "queries counter drop must be rejected")
	})

	t.Run("fast token-counter restart within 5s throttle window does not mix runs", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-fast-restart")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 6000, 12000, baseTime)

		// Engine restarts 2s later (< 5s snapshot throttle) and resets to (0, 0).
		_, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 0, 0, baseTime.Add(2*time.Second))
		require.False(t, ok)

		// 2s after restart, one large prompt pushes counters past the pre-restart totals.
		// Must NOT compare against the pre-restart (6000, 12000) snapshot.
		_, ok = c.calculatePrefixCacheHitRatio1mAt(pod, model, 8000, 16000, baseTime.Add(4*time.Second))
		require.False(t, ok)

		// Once 10s have elapsed since the post-restart baseline at baseTime+2s, recover cleanly.
		ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 10000, 20000, baseTime.Add(15*time.Second))
		require.True(t, ok)
		require.InDelta(t, 0.5, ratio, 1e-9)
	})

	t.Run("rejects out-of-order timestamp and invalid values", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-invalid")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 100, 200, baseTime)

		_, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, 200, 400, baseTime.Add(-time.Second))
		require.False(t, ok, "out-of-order timestamp")

		for _, pair := range [][2]float64{
			{math.NaN(), 1000},
			{100, math.NaN()},
			{math.Inf(1), 1000},
			{100, math.Inf(1)},
			{-1, 1000},
			{100, -1},
		} {
			_, ok = c.calculatePrefixCacheHitRatio1mAt(pod, model, pair[0], pair[1], baseTime.Add(time.Minute))
			require.False(t, ok, "invalid pair %v", pair)
		}
	})
}

func TestUpdateRecentPrefixCacheHitRatio(t *testing.T) {
	const model = "meta-llama/Llama-3.1-8B-Instruct"
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("stores paired ratio and deletes stale entry on idle or missing counter", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-update")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, model, 1000, 2000, baseTime)

		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 1600},
			model + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 2800},
		}, baseTime.Add(time.Minute), true)

		stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.True(t, ok)
		require.InDelta(t, 0.75, stored.Value.GetSimpleValue(), 1e-9)
		require.Equal(t, baseTime.Add(time.Minute), stored.Timestamp)

		// Partial scrape missing queries counter must NOT cross-scrape pair and must clear stale ratio.
		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.PrefixCacheHitTotal: &metrics.SimpleMetricValue{Value: 1700},
		}, baseTime.Add(time.Minute+5*time.Second), true)
		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.False(t, ok, "missing counter must remove stale ratio")

		// Restore a valid ratio first, then verify an idle window removes it.
		purgeRateHistoryNow(pod)
		seedPrefixCacheRatio1mAt(pod, model, 1700, 3000, baseTime)
		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 1800},
			model + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 3200},
		}, baseTime.Add(time.Minute), true)
		stored, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.True(t, ok, "valid ratio must be restored before testing idle deletion")
		require.InDelta(t, 0.5, stored.Value.GetSimpleValue(), 1e-9)

		purgeRateHistoryNow(pod)
		seedPrefixCacheRatio1mAt(pod, model, 1800, 3200, baseTime)
		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 1800},
			model + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 3200},
		}, baseTime.Add(time.Minute), true)
		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.False(t, ok, "idle window must remove stale ratio")

		// Restore again, then verify a scrape with only unrelated metrics clears the stale ratio.
		purgeRateHistoryNow(pod)
		seedPrefixCacheRatio1mAt(pod, model, 1800, 3200, baseTime)
		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 1900},
			model + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 3400},
		}, baseTime.Add(time.Minute), true)
		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.True(t, ok)

		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			model + "/" + metrics.KVCacheUsagePerc: &metrics.SimpleMetricValue{Value: 0.4},
		}, baseTime.Add(time.Minute+5*time.Second), true)
		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
		require.False(t, ok, "scrape without prefix-cache counters must remove stale ratio")
	})

	t.Run("multi-model pod updates one model while clearing another and ignores non-simple values", func(t *testing.T) {
		const modelA, modelB = "org/model-a", "org/model-b"
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-multi")
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, modelA, 1000, 2000, baseTime)
		seedPrefixCacheRatio1mAt(pod, modelB, 1000, 2000, baseTime)

		// Seed stored ratio for modelB so we can verify it is deleted when modelB drops counters.
		_ = c.updatePodRecordAt(pod, modelB, PrefixCacheHitRatio1m, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: 0.8}, baseTime)

		var typedNil *metrics.SimpleMetricValue
		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			modelA + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 1300},
			modelA + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 2400},
			modelB + "/" + metrics.PrefixCacheHitTotal:     typedNil,
			modelB + "/" + metrics.PrefixCacheQueriesTotal: &metrics.HistogramMetricValue{Sum: 10, Count: 1},
		}, baseTime.Add(time.Minute), true)

		storedA, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(modelA, PrefixCacheHitRatio1m))
		require.True(t, ok)
		require.InDelta(t, 0.75, storedA.Value.GetSimpleValue(), 1e-9)

		_, ok = pod.ModelMetrics.Load(c.getPodModelMetricName(modelB, PrefixCacheHitRatio1m))
		require.False(t, ok, "typed-nil/non-simple counter values must not produce a ratio and must clear stale value")

		// Nil pod / nil embedded pod must no-op safely.
		c.updateRecentPrefixCacheHitRatio(nil, map[string]metrics.MetricValue{modelA + "/" + metrics.PrefixCacheHitTotal: &metrics.SimpleMetricValue{Value: 1}}, baseTime, true)
		c.updateRecentPrefixCacheHitRatio(&Pod{}, map[string]metrics.MetricValue{modelA + "/" + metrics.PrefixCacheHitTotal: &metrics.SimpleMetricValue{Value: 1}}, baseTime, true)
	})

	t.Run("resolves undefined model name on static pods", func(t *testing.T) {
		c, pod := &Store{}, namespacedTestPod("ns", "prefix-undefined")
		pod.Labels = map[string]string{constants.ModelLabelName: "fallback-model"}
		purgeRateHistory(t, pod)
		seedPrefixCacheRatio1mAt(pod, "fallback-model", 100, 200, baseTime)

		c.updateRecentPrefixCacheHitRatio(pod, map[string]metrics.MetricValue{
			undefinedMetricLabelValue + "/" + metrics.PrefixCacheHitTotal:     &metrics.SimpleMetricValue{Value: 200},
			undefinedMetricLabelValue + "/" + metrics.PrefixCacheQueriesTotal: &metrics.SimpleMetricValue{Value: 600},
		}, baseTime.Add(time.Minute), true)

		stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName("fallback-model", PrefixCacheHitRatio1m))
		require.True(t, ok)
		require.InDelta(t, 0.25, stored.Value.GetSimpleValue(), 1e-9)
	})
}

func TestRecentPrefixCacheHitRatio(t *testing.T) {
	const model = "m1"
	pods := []*v1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "p3", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "p4", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "p5", Namespace: "default"}},
	}
	c := NewWithPodsModelMetricsForTest(pods, model, map[string]map[string]metrics.MetricValue{
		"p1": {},
		"p2": {PrefixCacheHitRatio1m: &metrics.SimpleMetricValue{Value: 0.42}},
		"p3": {PrefixCacheHitRatio1m: &metrics.SimpleMetricValue{Value: math.NaN()}},
		"p4": {PrefixCacheHitRatio1m: &metrics.SimpleMetricValue{Value: 1.5}},
		"p5": {PrefixCacheHitRatio1m: &metrics.HistogramMetricValue{Sum: 1, Count: 2}},
	})

	_, ok := RecentPrefixCacheHitRatio(nil, "p2", "default", model)
	require.False(t, ok)

	_, ok = RecentPrefixCacheHitRatio(c, "p1", "default", model)
	require.False(t, ok)

	ratio, ok := RecentPrefixCacheHitRatio(c, "p2", "default", model)
	require.True(t, ok)
	require.InDelta(t, 0.42, ratio, 1e-9)

	_, ok = RecentPrefixCacheHitRatio(c, "p3", "default", model)
	require.False(t, ok)

	_, ok = RecentPrefixCacheHitRatio(c, "p4", "default", model)
	require.False(t, ok)

	_, ok = RecentPrefixCacheHitRatio(c, "p5", "default", model)
	require.False(t, ok)
}

func TestRecentHistogramMean(t *testing.T) {
	const model, metric = "m1", metrics.RequestPrefillTimeSeconds
	lifetime := &metrics.HistogramMetricValue{Sum: 10, Count: 100}
	pods := []*v1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: "default"}},
	}
	c := NewWithPodsModelMetricsForTest(pods, model, map[string]map[string]metrics.MetricValue{
		"p1": {metric: lifetime},
		"p2": {metric: lifetime, RecentMeanMetricName(metric): &metrics.SimpleMetricValue{Value: 1.5}},
	})

	require.InDelta(t, 0.1, RecentHistogramMean(c, "p1", "default", model, metric, lifetime), 1e-9,
		"no recent mean: lifetime mean")
	require.InDelta(t, 1.5, RecentHistogramMean(c, "p2", "default", model, metric, lifetime), 1e-9,
		"recent mean available: it wins")
}

// purgeRateHistoryNow drops a pod's rate history immediately.
func purgeRateHistoryNow(pod *Pod) {
	rateCalculator.PurgeEntriesForPod(pod.Namespace, pod.Name)
}

// vllmHistogramPage renders one vLLM-style cumulative histogram of name with the given
// totals, as an engine serves it on /metrics.
func vllmHistogramPage(name, model string, sum, count float64) string {
	return fmt.Sprintf("# TYPE vllm:%[1]s histogram\n"+
		"vllm:%[1]s_bucket{model_name=%[2]q,le=\"1.0\"} %[4]g\n"+
		"vllm:%[1]s_bucket{model_name=%[2]q,le=\"+Inf\"} %[4]g\n"+
		"vllm:%[1]s_sum{model_name=%[2]q} %[3]g\n"+
		"vllm:%[1]s_count{model_name=%[2]q} %[4]g\n", name, model, sum, count)
}

// The scrape worker is what feeds the routers their recent mean: if it stops calling
// updateRecentMean, or leaves a histogram out of recentMeanHistograms, the routers go
// back to the lifetime mean without any other test noticing.
func TestWorkerStoresRecentMeanOfLatencyHistograms(t *testing.T) {
	const model = "m"
	// The pod served 100,000 requests at 0.05 s, and in the last minute 300 more at 2 s.
	const lifetimeSum, lifetimeCount = 100000*0.05 + 300*2, 100300

	histograms := []string{
		metrics.RequestQueueTimeSeconds,
		metrics.RequestPrefillTimeSeconds,
		metrics.RequestDecodeTimeSeconds,
		metrics.RequestInferenceTimeSeconds,
		metrics.TimeToFirstTokenSeconds,
		metrics.TimePerOutputTokenSeconds,
		metrics.InterTokenLatencySeconds,
		metrics.RequestTimePerOutputTokenSeconds,
		metrics.RequestPromptTokens,
		metrics.RequestGenerationTokens,
	}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range histograms {
			_, _ = fmt.Fprint(w, vllmHistogramPage(name, model, lifetimeSum, lifetimeCount))
		}
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-pod", "uid-worker-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	purgeRateHistory(t, pod)
	for _, name := range histograms {
		// The previous scrape, a minute ago, had seen only the fast requests.
		seedMean1m(pod, model, name, 100000*0.05, 100000, time.Minute)
	}

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() { c.deletePodGaugeMetrics(pod) })
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	for _, name := range histograms {
		stored, ok := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(name)))
		require.True(t, ok, "%s: the worker must store its recent mean", name)
		require.InDelta(t, 2.0, stored.Value.GetSimpleValue(), 1e-9,
			"%s: recent mean, not the lifetime mean %.4f", name, lifetimeSum/lifetimeCount)
	}
	// RequestTimePerOutputTokenSeconds is cached (with its 1m mean) without being
	// re-exported to gateway /metrics, whereas InterTokenLatencySeconds is exported.
	require.NotNil(t, findMetricsTestSample(t, pod.Pod, model, metrics.InterTokenLatencySeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.RequestTimePerOutputTokenSeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.RequestTimePerOutputTokenSeconds+"_p50"))
}

func TestWorkerStoresPrefixCacheHitRatio1m(t *testing.T) {
	const model = "meta-llama/Llama-3.1-8B-Instruct"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w,
			"# TYPE vllm:prefix_cache_hits_total counter\n"+
				"vllm:prefix_cache_hits_total{model_name=%q} 1300\n"+
				"# TYPE vllm:prefix_cache_queries_total counter\n"+
				"vllm:prefix_cache_queries_total{model_name=%q} 2400\n",
			model, model)
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-prefix-pod", "uid-worker-prefix-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	purgeRateHistory(t, pod)
	seedPrefixCacheRatio1mAt(pod, model, 1000, 2000, time.Now().Add(-time.Minute))

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() {
		ctx := &types.RoutingContext{Model: model}
		metrics.DeleteEngineMetricFromPrometheus(ctx, pod.Pod, metrics.PrefixCacheHitTotal, map[string]string{"model_name": model})
		metrics.DeleteEngineMetricFromPrometheus(ctx, pod.Pod, metrics.PrefixCacheQueriesTotal, map[string]string{"model_name": model})
	})
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	ratio, ok := RecentPrefixCacheHitRatio(c, pod.Name, pod.Namespace, model)
	require.True(t, ok)
	require.InDelta(t, 0.75, ratio, 1e-9)
}

func TestWorkerDeduplicatesSGLangInterTokenLatency(t *testing.T) {
	const model = "org/sglang-model"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w,
			"# TYPE sglang:inter_token_latency_seconds histogram\n"+
				"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"0.1\"} 110\n"+
				"sglang:inter_token_latency_seconds_bucket{model_name=%[1]q,le=\"+Inf\"} 110\n"+
				"sglang:inter_token_latency_seconds_sum{model_name=%[1]q} 120\n"+
				"sglang:inter_token_latency_seconds_count{model_name=%[1]q} 110\n",
			model)
	}))
	defer engine.Close()
	_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
	require.NoError(t, err)

	pod := newReadyMetricsPod("worker-sglang-pod", "uid-worker-sglang-pod")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	pod.Labels[engineLabel] = metrics.EngineNameSGLang
	purgeRateHistory(t, pod)
	seedMean1m(pod, model, metrics.TimePerOutputTokenSeconds, 100, 100, time.Minute)
	seedMean1m(pod, model, metrics.InterTokenLatencySeconds, 100, 100, time.Minute)

	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	t.Cleanup(func() { c.deletePodGaugeMetrics(pod) })
	c.metaPods.Store(podMetricsBackoffKey(pod), pod)
	jobs := make(chan podMetricsJob, 1)
	jobs <- podMetricsJob{Pod: pod}
	close(jobs)
	c.worker(jobs)

	_, hasTPOT := pod.ModelMetrics.Load(c.getPodModelMetricName(model, metrics.TimePerOutputTokenSeconds))
	_, hasTPOTMean := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(metrics.TimePerOutputTokenSeconds)))
	_, hasITL := pod.ModelMetrics.Load(c.getPodModelMetricName(model, metrics.InterTokenLatencySeconds))
	_, hasITLMean := pod.ModelMetrics.Load(c.getPodModelMetricName(model, RecentMeanMetricName(metrics.InterTokenLatencySeconds)))

	require.True(t, hasTPOT, "sglang scrape must retain canonical time_per_output_token_seconds")
	require.True(t, hasTPOTMean, "sglang scrape must compute 1m mean for time_per_output_token_seconds")
	require.False(t, hasITL, "sglang scrape must not duplicate inter_token_latency_seconds")
	require.False(t, hasITLMean, "sglang scrape must not compute duplicate 1m mean for inter_token_latency_seconds")
	require.NotNil(t, findMetricsTestSample(t, pod.Pod, model, metrics.TimePerOutputTokenSeconds))
	require.Nil(t, findMetricsTestSample(t, pod.Pod, model, metrics.InterTokenLatencySeconds))
}
