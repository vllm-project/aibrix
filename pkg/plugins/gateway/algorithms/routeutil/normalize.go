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
	"slices"

	"github.com/vllm-project/aibrix/pkg/types"
)

// madOutlierMultiplier bounds how far (in median-absolute-deviations) a raw score may sit
// from the median before NormalizeScores clamps it. 3 MADs is the conventional "extreme outlier"
// threshold (roughly equivalent to ~4 standard deviations for a normal distribution, but robust
// to the outlier itself skewing the estimate the way a stddev computed on the same data would).
const madOutlierMultiplier = 3.0

// scoreClipBounds computes symmetric MAD bounds using values as scratch. Only the bound on
// the worse side is applied (upper for PolarityLeast, lower for any higher-is-better polarity).
// Clipping is skipped for fewer than 3 values, where a robust center/spread isn't meaningful,
// and when mad==0, since there's no spread to judge outliers against.
//
// The better side is left alone: clamping it would pull the best pods onto one bound, so an idle
// pod and a busier one would both normalize to 1.0, leaving the multi-strategy router's tie-break to decide
// between pods that are not equally loaded. With running requests {20, 0, 49, 50, 51} the bound
// is 43, so 20 and 0 tied. An unclamped outlier on the better side does set the scale for that scorer
// and compresses the other pods' normalized scores, as plain min-max scaling would: with
// {0, 49, 50, 51, 52} the pods near 50 score 0.02 to 0.06 instead of 0.2 to 0.6, so the idle
// pod gains weight in a blend. Unlike the motivating case below, it cannot make a worse pod
// look nearly as good as the best one.
func scoreClipBounds(values []float64) (lower, upper float64, active bool) {
	if len(values) < 3 {
		return 0, 0, false
	}

	slices.Sort(values)
	median := sortedMedian(values)
	for i, v := range values {
		values[i] = math.Abs(v - median)
	}
	slices.Sort(values)
	mad := sortedMedian(values)
	if mad == 0 {
		return 0, 0, false
	}
	return median - madOutlierMultiplier*mad, median + madOutlierMultiplier*mad, true
}

func sortedMedian(sorted []float64) float64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2.0
}

// NormalizeScores converts raw scores to [0,1] via min-max scaling, after first
// winsorizing outliers on the worse side (see scoreClipBounds). Plain min-max scaling let one pod's extreme,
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
	out := make([]float64, len(scores))

	// The output doubles as scratch until the clip bounds are known.
	m := 0
	var firstVal float64
	allEqual := true
	for i, isScored := range scored {
		if !isScored || !isFiniteScore(scores[i]) {
			continue
		}
		v := scores[i]
		if m == 0 {
			firstVal = v
		} else if v != firstVal {
			allEqual = false
		}
		out[m] = v
		m++
	}

	if m == 0 {
		return out
	}
	if allEqual {
		clear(out[:m])
		for i, isScored := range scored {
			if isScored && isFiniteScore(scores[i]) {
				out[i] = 1.0
			}
		}
		return out
	}

	lower, upper, active := scoreClipBounds(out[:m])
	clear(out[:m]) // Packed values may occupy unscored positions.
	clippedVal := func(v float64) float64 {
		if active {
			switch {
			case polarity == types.PolarityLeast && v > upper:
				return upper
			case polarity != types.PolarityLeast && v < lower:
				return lower
			}
		}
		return v
	}

	// Strict comparisons in input order preserve the sign of the first zero at either extreme.
	minVal := clippedVal(firstVal)
	maxVal := minVal
	for i, isScored := range scored {
		if !isScored || !isFiniteScore(scores[i]) {
			continue
		}
		v := clippedVal(scores[i])
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}

	span := maxVal - minVal
	for i, isScored := range scored {
		if !isScored || !isFiniteScore(scores[i]) {
			continue
		}
		switch {
		case maxVal == minVal:
			out[i] = 1.0
		case polarity == types.PolarityLeast:
			out[i] = (maxVal - clippedVal(scores[i])) / span
		default:
			out[i] = (clippedVal(scores[i]) - minVal) / span
		}
	}

	return out
}

func isFiniteScore(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0)
}
