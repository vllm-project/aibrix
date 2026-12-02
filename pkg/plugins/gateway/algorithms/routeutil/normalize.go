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

package routeutil

import (
	"math"
	"sort"

	"github.com/vllm-project/aibrix/pkg/types"
)

// madOutlierMultiplier bounds how far (in median-absolute-deviations) a raw score may sit
// from the median before winsorizeClip clamps it. 3 MADs is the conventional "extreme outlier"
// threshold (roughly equivalent to ~4 standard deviations for a normal distribution, but robust
// to the outlier itself skewing the estimate the way a stddev computed on the same data would).
const madOutlierMultiplier = 3.0

// winsorizeClip clamps any value more than madOutlierMultiplier median-absolute-deviations from
// the median on the worse side for polarity (above it for PolarityLeast, below it for any
// higher-is-better polarity) to that bound, returning a new slice (the input is left
// untouched). Skipped for fewer than 3 values, where a robust center/spread isn't meaningful,
// and when mad==0 (every value is identical, so there's no spread to judge outliers against).
//
// The better side is left alone: clamping it would pull the best pods onto one bound, so an idle
// pod and a busier one would both normalize to 1.0, leaving the multi-strategy router's tie-break to decide
// between pods that are not equally loaded. With running requests {20, 0, 49, 50, 51} the bound
// is 43, so 20 and 0 tied. An unclamped outlier on the better side does set the scale for that scorer
// and compresses the other pods' normalized scores, as plain min-max scaling would: with
// {0, 49, 50, 51, 52} the pods near 50 score 0.02 to 0.06 instead of 0.2 to 0.6, so the idle
// pod gains weight in a blend. Unlike the motivating case below, it cannot make a worse pod
// look nearly as good as the best one.
func winsorizeClip(values []float64, polarity types.Polarity) []float64 {
	n := len(values)
	if n < 3 {
		return values
	}

	median := medianOf(values)
	absDevs := make([]float64, n)
	for i, v := range values {
		absDevs[i] = math.Abs(v - median)
	}
	mad := medianOf(absDevs)
	if mad == 0 {
		return values
	}

	lower := median - madOutlierMultiplier*mad
	upper := median + madOutlierMultiplier*mad

	clipped := make([]float64, n)
	for i, v := range values {
		switch {
		case polarity == types.PolarityLeast && v > upper:
			clipped[i] = upper
		case polarity != types.PolarityLeast && v < lower:
			clipped[i] = lower
		default:
			clipped[i] = v
		}
	}
	return clipped
}

func medianOf(values []float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2.0
}

// NormalizeScores converts raw scores to [0,1] via min-max scaling, after first
// winsorizing outliers on the worse side (see winsorizeClip). Plain min-max scaling let one pod's extreme,
// unrelated raw value (e.g. a collapsed drain-rate on an otherwise-unrelated pod) stretch the
// comparison scale for every other pod, compressing a real, meaningful gap between two other
// pods down to almost nothing — e.g. with raw pending-times {91, 333, 4534.67}, min-max scored
// 333 as 0.95 (nearly best) purely because 4534.67 was in the pool, masking that it was
// actually carrying 3.7x the load of the 91 pod. Winsorizing first clamps 4534.67 to a robust
// bound before scaling, so the outlier can no longer set the scale's max — while ordinary,
// non-pathological distributions (no value far from the median) are left untouched, preserving
// magnitude-sensitive scoring for cases like a genuine proportional "sweet spot" pod that isn't
// the best on any single strategy but is consistently close to the best on all of them.
func NormalizeScores(scores []float64, scored []bool, polarity types.Polarity) []float64 {
	normScores := make([]float64, len(scores))

	// Collect scored, finite raw values (and their original indices) to winsorize before
	// scaling, so one outlier can't stretch the min-max range for everyone else.
	var indices []int
	var values []float64
	for i, isScored := range scored {
		if isScored && isFiniteScore(scores[i]) {
			indices = append(indices, i)
			values = append(values, scores[i])
		}
	}

	if len(values) == 0 {
		return normScores // all 0.0
	}

	clipped := winsorizeClip(values, polarity)

	minVal := clipped[0]
	maxVal := clipped[0]
	for _, v := range clipped[1:] {
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}

	for j, i := range indices {
		if maxVal == minVal {
			normScores[i] = 1.0 // all (post-clip) scored pods get max score if there's no difference
			continue
		}

		if polarity == types.PolarityLeast {
			// Reverse score if smaller is better: (max - s) / (max - min)
			normScores[i] = (maxVal - clipped[j]) / (maxVal - minVal)
		} else {
			// Higher is better: (s - min) / (max - min)
			normScores[i] = (clipped[j] - minVal) / (maxVal - minVal)
		}
	}

	return normScores
}

func isFiniteScore(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0)
}
