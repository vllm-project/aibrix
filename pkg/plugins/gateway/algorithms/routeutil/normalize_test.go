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

package routeutil_test

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
)

const madOutlierMultiplier = 3.0

// referenceNormalizeScores and its helpers are copied from 014f733.
func referenceNormalizeScores(scores []float64, scored []bool, polarity types.Polarity) []float64 {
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

func requireScoreBits(t *testing.T, name string, got, want []float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s returned nil=%t, want nil=%t", name, got == nil, want == nil)
	}
	if len(got) != len(want) {
		t.Fatalf("%s returned %d scores, want %d", name, len(got), len(want))
	}
	for i, v := range want {
		if math.IsNaN(v) && math.IsNaN(got[i]) {
			continue
		}
		if math.Float64bits(got[i]) != math.Float64bits(v) {
			t.Fatalf("%s[%d] = %g (%#016x), want %g (%#016x)", name, i,
				got[i], math.Float64bits(got[i]), v, math.Float64bits(v))
		}
	}
}

func checkNormalization(t *testing.T, scores []float64, scored []bool, polarity types.Polarity) {
	t.Helper()
	rawBefore, maskBefore := slices.Clone(scores), slices.Clone(scored)
	want := referenceNormalizeScores(scores, scored, polarity)
	requireScoreBits(t, "NormalizeScores", routeutil.NormalizeScores(scores, scored, polarity), want)

	for i, v := range rawBefore {
		if math.Float64bits(scores[i]) != math.Float64bits(v) {
			t.Fatalf("scores[%d] changed from %#016x to %#016x", i, math.Float64bits(v), math.Float64bits(scores[i]))
		}
	}
	if !slices.Equal(scored, maskBefore) {
		t.Fatalf("mask changed from %v to %v", maskBefore, scored)
	}
}

func TestNormalizeScoresMatchesReference(t *testing.T) {
	all := func(n int) []bool {
		scored := make([]bool, n)
		for i := range scored {
			scored[i] = true
		}
		return scored
	}
	negZero := math.Copysign(0, -1)
	const tiny, large = math.SmallestNonzeroFloat64, math.MaxFloat64
	tests := []struct {
		name   string
		scores []float64
		scored []bool
	}{
		{"empty", nil, nil},
		{"empty_long_mask", nil, []bool{false, false}},
		{"nil_mask", []float64{1, 9}, nil},
		{"all_masked", []float64{1, 9}, []bool{false, false}},
		{"short_mask", []float64{4, 1, 8, 90, 91}, []bool{true, true, true}},
		{"long_mask_false_tail", []float64{5, 1}, []bool{true, true, false, false}},
		{"sparse_leading_holes", []float64{9, 8, 7, 3, 5, 4, 6}, []bool{false, false, true, true, false, true, false}},
		{"one_finite", []float64{math.NaN(), 1, 8, math.Inf(1)}, []bool{true, false, true, true}},
		{"two_finite", []float64{3, math.Inf(-1), 1}, all(3)},
		{"equal_with_holes", []float64{1, 8, 8, 2, 8}, []bool{false, true, true, false, true}},
		{"equal_signed_zeros", []float64{negZero, 0, negZero, 0}, all(4)},
		{"equal_extreme", []float64{large, large, large, large}, all(4)},
		{"signed_zero_min", []float64{0, negZero, 2}, all(3)},
		{"signed_zero_max", []float64{negZero, 0, -2}, all(3)},
		{"signed_zero_min_with_clipping", []float64{1, 0, negZero, 2, 80}, all(5)},
		{"signed_zero_max_with_clipping", []float64{-1, negZero, 0, -2, -80}, all(5)},
		{"zero_mad_distinct", []float64{0, 0, 99}, all(3)},
		{"odd_two_tails", []float64{50, -1000, 52, 49, 1000}, all(5)},
		{"even_two_tails", []float64{3, 6, 2000, -1000, 2, 6}, all(6)},
		{"nonfinite_only", []float64{math.Inf(1), math.NaN(), math.Inf(-1)}, all(3)},
		{"mixed_nonfinite", []float64{math.NaN(), 4, math.Inf(1), 1, math.Inf(-1), 9}, all(6)},
		{"subnormals", []float64{-tiny, 0, tiny, 2 * tiny}, all(4)},
		{"range_overflow", []float64{-large, large}, all(2)},
		{"deviation_overflow", []float64{-large, 0, large / 2, 0.75 * large, large}, all(5)},
		{"lower_bound_overflow", []float64{-large, -0.875 * large, -0.75 * large, -0.5 * large, -0.25 * large}, all(5)},
		{"median_overflow_positive", []float64{0, large, large, large}, all(4)},
		{"median_overflow_negative", []float64{0, -large, -large, -large}, all(4)},
		{"mad_overflow", []float64{-large, -large, large, large}, all(4)},
	}
	for _, tc := range tests {
		for _, polarity := range []types.Polarity{types.PolarityLeast, types.PolarityMost, -1} {
			t.Run(fmt.Sprintf("%s/polarity=%d", tc.name, polarity), func(t *testing.T) {
				checkNormalization(t, tc.scores, tc.scored, polarity)
			})
		}
	}

	t.Run("long_mask_scored_tail_panics", func(t *testing.T) {
		scores := []float64{1}
		scored := []bool{true, false, true}
		require.Panics(t, func() { referenceNormalizeScores(scores, scored, types.PolarityLeast) })
		require.Panics(t, func() { routeutil.NormalizeScores(scores, scored, types.PolarityLeast) })
	})

	t.Run("independent_results", func(t *testing.T) {
		scores, scored := []float64{3, 1, 4}, all(3)
		rawBefore := slices.Clone(scores)
		want := referenceNormalizeScores(scores, scored, types.PolarityMost)
		first := routeutil.NormalizeScores(scores, scored, types.PolarityMost)
		second := routeutil.NormalizeScores(scores, scored, types.PolarityMost)
		for i := range first {
			first[i] = 999
		}
		requireScoreBits(t, "second result", second, want)
		requireScoreBits(t, "input", scores, rawBefore)
	})
}

func TestNormalizeScoresConcurrent(t *testing.T) {
	scores := []float64{math.NaN(), 5, 0, 7, -1000, math.Inf(-1), 1000, 6, 3}
	scored := []bool{true, true, false, true, true, true, true, true, false}
	for worker := range 8 {
		t.Run(fmt.Sprintf("worker_%d", worker), func(t *testing.T) {
			t.Parallel()
			polarity := types.PolarityLeast
			if worker%2 != 0 {
				polarity = types.PolarityMost
			}
			want := referenceNormalizeScores(scores, scored, polarity)
			for range 32 {
				requireScoreBits(t, "NormalizeScores", routeutil.NormalizeScores(scores, scored, polarity), want)
			}
		})
	}
}

func FuzzNormalizeScores(f *testing.F) {
	values := []float64{
		math.Copysign(0, -1), 0, -math.MaxFloat64, math.MaxFloat64, math.SmallestNonzeroFloat64,
		math.NaN(), math.Inf(1), math.Inf(-1), 3, 4, 99,
	}
	raw := make([]byte, 8*len(values))
	for i, v := range values {
		binary.LittleEndian.PutUint64(raw[8*i:], math.Float64bits(v))
	}
	f.Add(int(types.PolarityLeast), raw, []byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1})
	f.Add(int(types.PolarityMost), raw, []byte{0, 1, 0, 0, 1, 1, 0, 1, 1, 1, 1})
	f.Add(-1, []byte{}, []byte{})
	f.Fuzz(func(t *testing.T, polarity int, raw, mask []byte) {
		n := min(len(raw)/8, 256)
		scores := make([]float64, n)
		for i := range scores {
			scores[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[8*i:]))
		}
		scored := make([]bool, min(len(mask), n))
		for i := range scored {
			scored[i] = mask[i]&1 != 0
		}
		checkNormalization(t, scores, scored, types.Polarity(polarity))
	})
}

var benchmarkNormalizedScores []float64

func BenchmarkNormalizeScores(b *testing.B) {
	for _, n := range []int{16, 50, 64, 500, 2000} {
		for _, dist := range []string{"equal", "sparse_zero_mad", "varying", "outlier", "half_masked"} {
			scores := make([]float64, n)
			scored := make([]bool, n)
			for i := range scores {
				scores[i] = float64(37 * i % n)
				scored[i] = true
				switch dist {
				case "equal":
					scores[i] = 42
				case "sparse_zero_mad":
					scores[i] = 0
					if i%8 == 0 {
						scores[i] = 99
					}
				case "outlier":
					if i == n-1 {
						scores[i] = 1e9
					}
				case "half_masked":
					scored[i] = i%2 == 0
				}
			}
			b.Run(fmt.Sprintf("N=%d/%s", n, dist), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					benchmarkNormalizedScores = routeutil.NormalizeScores(scores, scored, types.PolarityLeast)
				}
			})
		}
	}
}
