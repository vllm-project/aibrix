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
	"math"
	"time"

	"github.com/vllm-project/aibrix/pkg/metrics"
)

// recentMeanHistograms are the engine histograms for which the cache tracks ~1-minute
// rolling means. Engines export them as cumulative histograms, so their Sum / Count is
// the mean over the pod's whole lifetime, which barely moves once a pod has served many
// requests (#3297).
var recentMeanHistograms = map[string]bool{
	metrics.RequestQueueTimeSeconds:          true,
	metrics.RequestPrefillTimeSeconds:        true,
	metrics.RequestDecodeTimeSeconds:         true,
	metrics.RequestInferenceTimeSeconds:      true,
	metrics.TimeToFirstTokenSeconds:          true,
	metrics.TimePerOutputTokenSeconds:        true,
	metrics.InterTokenLatencySeconds:         true,
	metrics.RequestTimePerOutputTokenSeconds: true,
	metrics.RequestPromptTokens:              true,
	metrics.RequestGenerationTokens:          true,
}

// PrefixCacheHitRatio1m is the pod-model metric under which the cache stores the
// ~1-minute prefix-cache hit ratio in [0, 1], computed from paired same-scrape
// PrefixCacheHitTotal and PrefixCacheQueriesTotal counter deltas.
const PrefixCacheHitRatio1m = "prefix_cache_hit_ratio_1m"

// prefixCacheRatioMinQueryTokens is the fewest queried tokens a ~1-minute window needs
// before its prefix-cache hit ratio is trusted, filtering out idle windows and tiny probes.
const prefixCacheRatioMinQueryTokens = 64

// recentMeanMinSamples is the fewest observations a ~1-minute window needs before its
// mean is trusted. A quiet pod that served a single slow request in the window would
// otherwise score as if every request were that slow, and lose traffic for a minute.
const recentMeanMinSamples = 5

// RecentMeanMetricName is the pod-model metric under which the cache stores the mean of
// an engine histogram over about the last minute.
func RecentMeanMetricName(histogramName string) string {
	return histogramName + "_mean_1m"
}

// RecentHistogramMean returns the mean of a pod's engine histogram over about the last
// minute, or its lifetime mean when the pod had too few observations in that window (or
// the cache has too little history yet).
func RecentHistogramMean(c MetricCache, podName, podNamespace, modelName, metricName string, lifetime *metrics.HistogramMetricValue) float64 {
	if recent, err := c.GetMetricValueByPodModel(podName, podNamespace, modelName, RecentMeanMetricName(metricName)); err == nil && recent != nil {
		return recent.GetSimpleValue()
	}
	return lifetime.GetMean()
}

// updateRecentMean stores the ~1-minute mean of an engine histogram under
// RecentMeanMetricName, and removes it when there is none, so readers fall back to the
// lifetime mean instead of reading a stale value.
func (c *Store) updateRecentMean(pod *Pod, model, metric string, metricValue metrics.MetricValue) {
	if !recentMeanHistograms[metric] {
		return
	}
	histogram := metricValue.GetHistogramValue()
	if histogram == nil {
		return
	}
	name := RecentMeanMetricName(metric)
	if mean, ok := c.calculateMean1m(pod, model, metric, histogram); ok {
		_ = c.updatePodRecord(pod, model, name, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: mean})
		return
	}
	pod.modelMetricStore(model).Delete(c.getPodModelMetricName(model, name))
}

// calculateMean1m returns the mean of the observations a cumulative histogram received
// over about the last minute, (Sum - Sum_base) / (Count - Count_base), with the same
// snapshots and window as calculateRate1m. ok is false when there is too little history,
// fewer than recentMeanMinSamples observations in the window, or the histogram was reset
// by an engine restart, whether before the window or inside it.
func (c *Store) calculateMean1m(pod *Pod, modelName, metricName string, histogram *metrics.HistogramMetricValue) (mean float64, ok bool) {
	key := rateHistoryKey(pod, modelName, RecentMeanMetricName(metricName))
	now := time.Now()

	rateCalculator.mu.Lock()
	defer rateCalculator.mu.Unlock()

	history := appendSnapshot1m(rateCalculator.history[key],
		MetricSnapshot{Value: histogram.Sum, Count: histogram.Count, Timestamp: now})
	rateCalculator.history[key] = history

	if len(history) < 2 {
		return 0, false
	}
	base := baseSnapshot1m(history, now)
	if now.Sub(base.Timestamp).Seconds() < window1mMinElapsed {
		return 0, false
	}

	if counterWentBackwards(history, base, histogram.Sum, histogram.Count) {
		// The engine restarted inside the window. The new run has already passed the old
		// base, so base-to-now would mix two runs: readers use the lifetime mean.
		return 0, false
	}

	sum, count := histogram.Sum-base.Value, histogram.Count-base.Count
	if sum < 0 || count < recentMeanMinSamples {
		// Too few observations in the window to average, or the engine restarted and
		// the histogram started again from zero: either way, readers use the lifetime
		// mean.
		return 0, false
	}
	return sum / count, true
}

// counterWentBackwards reports whether the cumulative sum or count decreased anywhere
// between base and the current sample. Both only ever grow within one engine run, so a
// decrease means a restart; comparing only base with now misses it once the new run's
// count has passed the old base.
func counterWentBackwards(history []MetricSnapshot, base *MetricSnapshot, sum, count float64) bool {
	prev, seenBase := base, false
	for i := range history {
		snapshot := &history[i]
		if !seenBase {
			seenBase = snapshot == base
			continue
		}
		if snapshot.Count < prev.Count || snapshot.Value < prev.Value {
			return true
		}
		prev = snapshot
	}
	return count < prev.Count || sum < prev.Value
}

// RecentPrefixCacheHitRatio returns the pod-model's ~1-minute prefix-cache hit ratio
// in [0, 1], derived from paired same-scrape PrefixCacheHitTotal / PrefixCacheQueriesTotal
// counters. ok is false when history is insufficient, the engine restarted inside the
// window, or fewer than prefixCacheRatioMinQueryTokens tokens were queried. Callers that
// require a freshness check should read PrefixCacheHitRatio1m via
// MetricRecordCache.GetMetricRecordByPodModel and inspect MetricRecord.Timestamp.
func RecentPrefixCacheHitRatio(c MetricCache, podName, podNamespace, modelName string) (float64, bool) {
	if c == nil {
		return 0, false
	}
	recent, err := c.GetMetricValueByPodModel(podName, podNamespace, modelName, PrefixCacheHitRatio1m)
	if err != nil {
		return 0, false
	}
	sv, ok := recent.(*metrics.SimpleMetricValue)
	if !ok || sv == nil {
		return 0, false
	}
	v := sv.Value
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		return 0, false
	}
	return v, true
}

type prefixCacheCounterPair struct {
	hits       float64
	queries    float64
	hasHits    bool
	hasQueries bool
}

// updateRecentPrefixCacheHitRatio computes and stores PrefixCacheHitRatio1m for each
// model in a single scrape's modelMetrics map, pairing PrefixCacheHitTotal and
// PrefixCacheQueriesTotal from the same scrape only. When a model lacks either counter
// in the scrape or its 1m window cannot produce a valid ratio, any previously stored
// PrefixCacheHitRatio1m for that model is removed so readers never see a stale ratio.
func (c *Store) updateRecentPrefixCacheHitRatio(pod *Pod, modelMetrics map[string]metrics.MetricValue, now time.Time, resolveModel bool) {
	if pod == nil || pod.Pod == nil || len(modelMetrics) == 0 {
		return
	}

	// Fast path avoids heap-allocating a map on single-model pods (the common case),
	// promoting to multiPairs only if a scrape carries more than one resolved model.
	var (
		singleModel string
		singlePair  prefixCacheCounterPair
		multiPairs  map[string]prefixCacheCounterPair
	)
	for key, metricValue := range modelMetrics {
		model, metric := parseModelMetricKey(key)
		if model == "" {
			continue
		}
		if resolveModel {
			model = resolveMetricModelName(pod, model)
		}

		var pair prefixCacheCounterPair
		if multiPairs != nil {
			pair = multiPairs[model]
		} else if singleModel == "" {
			singleModel = model
		} else if model == singleModel {
			pair = singlePair
		} else {
			multiPairs = map[string]prefixCacheCounterPair{
				singleModel: singlePair,
			}
		}

		switch metric {
		case metrics.PrefixCacheHitTotal:
			if sv, ok := metricValue.(*metrics.SimpleMetricValue); ok && sv != nil && !shouldSkipMetric(pod.Pod, metric) {
				pair.hits = sv.Value
				pair.hasHits = true
			}
		case metrics.PrefixCacheQueriesTotal:
			if sv, ok := metricValue.(*metrics.SimpleMetricValue); ok && sv != nil && !shouldSkipMetric(pod.Pod, metric) {
				pair.queries = sv.Value
				pair.hasQueries = true
			}
		}

		if multiPairs != nil {
			multiPairs[model] = pair
		} else {
			singlePair = pair
		}
	}

	apply := func(model string, pair prefixCacheCounterPair) {
		if pair.hasHits && pair.hasQueries {
			if ratio, ok := c.calculatePrefixCacheHitRatio1mAt(pod, model, pair.hits, pair.queries, now); ok {
				_ = c.updatePodRecordAt(pod, model, PrefixCacheHitRatio1m, metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: ratio}, now)
				return
			}
		}
		pod.modelMetricStore(model).Delete(c.getPodModelMetricName(model, PrefixCacheHitRatio1m))
	}

	if multiPairs != nil {
		for model, pair := range multiPairs {
			apply(model, pair)
		}
		return
	}
	if singleModel != "" {
		apply(singleModel, singlePair)
	}
}

// calculatePrefixCacheHitRatio1mAt returns the prefix-cache hit ratio over about the
// last minute, (hits - hits_base) / (queries - queries_base), clamped to [0, 1]. Both
// counters are snapshotted together from one scrape so numerator and denominator always
// share the same baseline and endpoint. ok is false on invalid values, insufficient
// history, engine restart, or fewer than prefixCacheRatioMinQueryTokens queried tokens.
func (c *Store) calculatePrefixCacheHitRatio1mAt(pod *Pod, modelName string, hits, queries float64, now time.Time) (ratio float64, ok bool) {
	if math.IsNaN(hits) || math.IsInf(hits, 0) || math.IsNaN(queries) || math.IsInf(queries, 0) || hits < 0 || queries < 0 {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}

	key := rateHistoryKey(pod, modelName, PrefixCacheHitRatio1m)

	rateCalculator.mu.Lock()
	defer rateCalculator.mu.Unlock()

	history := rateCalculator.history[key]
	if len(history) > 0 {
		last := history[len(history)-1]
		if now.Before(last.Timestamp) {
			return 0, false
		}
		// Token counters can overtake a pre-restart total within a single prompt (<5s).
		// Record any counter decrease immediately instead of letting the 5s snapshot
		// throttle drop the reset and mix two engine runs.
		if hits < last.Value || queries < last.Count {
			rateCalculator.history[key] = []MetricSnapshot{{Value: hits, Count: queries, Timestamp: now}}
			return 0, false
		}
	}

	history = appendSnapshot1m(history, MetricSnapshot{Value: hits, Count: queries, Timestamp: now})
	rateCalculator.history[key] = history

	if len(history) < 2 {
		return 0, false
	}
	base := baseSnapshot1m(history, now)
	if now.Sub(base.Timestamp).Seconds() < window1mMinElapsed {
		return 0, false
	}
	// Defensive guard against any non-monotonic history already present before this sample.
	if counterWentBackwards(history, base, hits, queries) {
		return 0, false
	}

	deltaHits := hits - base.Value
	deltaQueries := queries - base.Count
	if deltaHits < 0 || deltaQueries < prefixCacheRatioMinQueryTokens {
		return 0, false
	}

	ratio = deltaHits / deltaQueries
	if ratio <= 0 {
		ratio = 0
	} else if ratio > 1 {
		ratio = 1
	}
	return ratio, true
}
