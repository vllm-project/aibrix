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

package metrics

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The tests in this file hold what GetPercentile returns for histogram values of many
// shapes, and what the histogram export leaves in the registry: the histogram itself, and
// the gauges of its 50th, 90th and 99th percentiles, which hold GetPercentile's value and
// are deleted where it fails.

// A percentile's expected result, as the tables below write it: the value that the row's
// arithmetic gives, as a decimal, "NaN" or "+Inf", or the error's text after "error: ".
const (
	noObservations     = "error: histogram has no observations"
	percentileNotFound = "error: percentile not found"
	// someValue and someError leave the value or the error's text open, where they
	// depend on the order in which Go walks the map of buckets.
	someValue = "a value"
	someError = "an error"
)

// parseError is the error of a bucket bound that does not parse as a number.
func parseError(key string) string {
	return fmt.Sprintf("error: strconv.ParseFloat: parsing %q: invalid syntax", key)
}

// oneOf accepts any one of several errors, where the bound that fails first depends on
// map order.
func oneOf(errors ...string) string {
	return strings.Join(errors, "\n")
}

// requirePercentile requires that a percentile and its error are what want states. A finite
// value other than zero is required within a relative 1e-12 of want, because its last bit
// depends on whether the compiler fuses a multiply and an add; a zero, its sign included,
// and an infinity exactly; a NaN as a NaN whatever its bits.
func requirePercentile(t *testing.T, name, want string, got float64, gotErr error) {
	t.Helper()
	switch {
	case want == someValue:
		require.NoError(t, gotErr, name)
	case want == someError:
		require.Error(t, gotErr, name)
	case strings.HasPrefix(want, "error: "):
		require.Error(t, gotErr, name)
		require.Contains(t, strings.Split(want, "\n"), "error: "+gotErr.Error(), name)
	default:
		require.NoError(t, gotErr, name)
		value, err := strconv.ParseFloat(want, 64)
		require.NoError(t, err, "%s: want %q", name, want)
		if math.IsNaN(value) || math.IsInf(value, 0) || value == 0 {
			requireSameFloat(t, value, got, name)
			return
		}
		require.InEpsilon(t, value, got, 1e-12, "%s = %v, want %v", name, got, want)
	}
}

func requireSameFloat(t *testing.T, want, got float64, name string) {
	t.Helper()
	if math.IsNaN(want) {
		require.True(t, math.IsNaN(got), "%s = %v, want NaN", name, got)
		return
	}
	require.Equal(t, math.Float64bits(want), math.Float64bits(got), "%s = %v, want %v", name, got, want)
}

type histogramEdgeCase struct {
	name          string
	h             *HistogramMetricValue
	p50, p90, p99 string
}

// histogramEdgeCases are histogram values with GetPercentile's result at 50, 90 and 99.
func histogramEdgeCases(t *testing.T) []histogramEdgeCase {
	// fromBounds converts the bounds and cumulative counts as a scrape does.
	fromBounds := func(count uint64, bounds []float64, counts []uint64) *HistogramMetricValue {
		var buckets []*dto.Bucket
		for i := range bounds {
			buckets = append(buckets, &dto.Bucket{UpperBound: &bounds[i], CumulativeCount: &counts[i]})
		}
		sum := 1.5
		h, err := GetHistogramValue(&dto.Metric{Histogram: &dto.Histogram{SampleCount: &count, SampleSum: &sum, Bucket: buckets}})
		require.NoError(t, err)
		return h
	}
	negZero := math.Copysign(0, -1)
	const outOfRange = "error: strconv.ParseFloat: parsing \"1e400\": value out of range"
	return []histogramEdgeCase{
		{"nil buckets", &HistogramMetricValue{Count: 3}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"empty buckets", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{}}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"no observations", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 0, "1.000000": 0, "+Inf": 0}}, noObservations, noObservations, noObservations},
		{"count missing", &HistogramMetricValue{Sum: 2, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, "0.4", "0.88", "0.988"},
		{"count smaller than buckets", &HistogramMetricValue{Count: 2, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, "0.4", "0.88", "0.988"},
		{"count missing, +Inf largest", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 1, "1.000000": 2, "+Inf": 4}}, "1", "1", "1"},
		{"count missing, counts not cumulative", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 5, "1.000000": 2, "+Inf": 3}}, "0.05", "0.09", "0.099"},
		{"count larger than buckets", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"count larger than buckets without +Inf", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4}}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"percentiles in +Inf", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 2, "+Inf": 10}}, "1", "1", "1"},
		{"only +Inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"+Inf": 3}}, "0", "0", "0"},
		{"empty bucket below the target", &HistogramMetricValue{Count: 4, Buckets: map[string]float64{"0.100000": 2, "0.200000": 2, "1.000000": 4, "+Inf": 4}}, "0.1", "0.84", "0.984"},
		{"bounds that round alike under %f", fromBounds(5, []float64{0.0000001, 0.0000004, 0.5, math.Inf(1)}, []uint64{1, 2, 4, 5}), "0.125", "0.5", "0.5"},
		{"scraped bounds", fromBounds(5, []float64{negZero, 0.001, 0.25, 1e9, math.Inf(1)}, []uint64{0, 1, 2, 4, 5}), "250000000.1875", "1000000000", "1000000000"},
		{"negative bounds", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-2.000000": 1, "-0.500000": 2, "1.000000": 3}}, "-1.25", "0.55", "0.955"},
		{"negative count", &HistogramMetricValue{Count: 4, Buckets: map[string]float64{"0.100000": -1, "1.000000": 4, "+Inf": 4}}, "0.64", "0.928", "0.9928"},
		{"negative counts only", &HistogramMetricValue{Count: -4, Buckets: map[string]float64{"0.100000": -1, "+Inf": -4}}, noObservations, noObservations, noObservations},
		{"fractional counts", &HistogramMetricValue{Count: 2.5, Buckets: map[string]float64{"0.100000": 0.25, "1.000000": 2.5, "+Inf": 2.5}}, "0.5", "0.9", "0.99"},
		{"NaN count", &HistogramMetricValue{Count: math.NaN(), Buckets: map[string]float64{"0.100000": 1, "1.000000": math.NaN(), "+Inf": 4}}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"NaN count in the lowest bucket, count missing", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": math.NaN(), "1.000000": 3, "+Inf": 4}}, "NaN", "1", "1"},
		{"target underflows to 0", &HistogramMetricValue{Count: 5e-324, Buckets: map[string]float64{"0.100000": 0, "+Inf": 5e-324}}, "0.1", "0.1", "0.1"},
		{"NaN Count field", &HistogramMetricValue{Count: math.NaN(), Sum: math.NaN(), Buckets: map[string]float64{"0.100000": 1, "+Inf": 4}}, percentileNotFound, percentileNotFound, percentileNotFound},
		{"infinite counts", &HistogramMetricValue{Count: math.Inf(1), Buckets: map[string]float64{"0.100000": 1, "+Inf": math.Inf(1)}}, "0.1", "0.1", "0.1"},
		{"short keys", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.1": 1, "1": 2, "1e1": 3}}, "0.55", "7.3", "9.73"},
		{"hexadecimal key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0x1p-2": 1, "+Inf": 3}}, "0.25", "0.25", "0.25"},
		{"negative zero key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-0.000000": 1, "1.000000": 3}}, "0.25", "0.85", "0.985"},
		{"-Inf key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-Inf": 1, "1.000000": 3}}, "NaN", "NaN", "NaN"},
		{"infinity spelled Inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "Inf": 3}}, "+Inf", "+Inf", "+Inf"},
		{"infinity spelled +inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "+inf": 3}}, "+Inf", "+Inf", "+Inf"},
		{"infinity spelled infinity", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "infinity": 3}}, "+Inf", "+Inf", "+Inf"},
		{"overflowing key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1e400": 3, "1.000000": 1}}, outOfRange, outOfRange, outOfRange},
		{"key with spaces", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{" 0.100000": 1, "1.000000": 2, "+Inf": 3}}, parseError(" 0.100000"), parseError(" 0.100000"), parseError(" 0.100000")},
		{"+Inf with spaces", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, " +Inf": 3}}, parseError(" +Inf"), parseError(" +Inf"), parseError(" +Inf")},
		{"key not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "fast": 2, "+Inf": 3}}, parseError("fast"), parseError("fast"), parseError("fast")},
		{"empty key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "": 2, "+Inf": 3}}, parseError(""), parseError(""), parseError("")},
		// For the rest, the result depends on the order in which Go walks the map of
		// buckets: for a percentile, the row states only whether there is an error; for an
		// error's text, which texts it can be; for the stored buckets alone, nothing here.
		{"keys that parse alike", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1": 1, "1.000000": 2, "+Inf": 3}}, someValue, someValue, someValue},
		{"NaN key, NaN count", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"NaN": math.NaN(), "1.000000": 2, "+Inf": 3}}, someValue, someValue, someValue},
		{"keys that parse alike, NaN count", &HistogramMetricValue{Count: math.Inf(1), Buckets: map[string]float64{"2.50": math.NaN(), "2.5": 1e6}}, someError, someError, someError},
		{"signed zeros", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-0.000000": 1, "0.000000": 2, "+Inf": 3}}, someValue, someValue, someValue},
		{"two infinities", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "Inf": 2, "+Inf": 3}}, someValue, someValue, someValue},
		{"NaN key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"NaN": 1, "1.000000": 2, "+Inf": 3}}, someValue, someValue, someValue},
		{"keys alike after trimming", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{" 1.000000": 1, "1.000000": 2, "+Inf": 3}}, parseError(" 1.000000"), parseError(" 1.000000"), parseError(" 1.000000")},
		{"two keys not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"fast": 1, "slow": 2, "+Inf": 3}}, oneOf(parseError("fast"), parseError("slow")), oneOf(parseError("fast"), parseError("slow")), oneOf(parseError("fast"), parseError("slow"))},
	}
}

func TestGetPercentileOnEdgeCases(t *testing.T) {
	for _, tc := range histogramEdgeCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			for _, q := range []struct {
				percentile float64
				want       string
			}{{50, tc.p50}, {90, tc.p90}, {99, tc.p99}} {
				got, err := tc.h.GetPercentile(q.percentile)
				requirePercentile(t, fmt.Sprintf("GetPercentile(%v)", q.percentile), q.want, got, err)
			}
		})
	}
}

// TestGetPercentileAtOtherPercentiles holds the range check for each kind of percentile
// outside (0, 100], on a value whose bounds do not parse, so that the check has to come
// first, and the percentiles that the export does not ask for where they take another
// path through the buckets than 50, 90 and 99.
func TestGetPercentileAtOtherPercentiles(t *testing.T) {
	values := map[string]*HistogramMetricValue{}
	for _, tc := range histogramEdgeCases(t) {
		values[tc.name] = tc.h
	}
	for _, tc := range []struct {
		value      string
		percentile float64
		want       string
	}{
		{"key not a number", 0, "error: percentile must be between 0 and 100, got: 0.000000"},
		{"key not a number", -1, "error: percentile must be between 0 and 100, got: -1.000000"},
		{"key not a number", 101, "error: percentile must be between 0 and 100, got: 101.000000"},
		{"key not a number", math.Inf(1), "error: percentile must be between 0 and 100, got: +Inf"},
		// NaN is not caught by the range check: no bucket count is at least NaN.
		{"percentiles in +Inf", math.NaN(), percentileNotFound},
		{"count larger than buckets", 0.5, "0.005"},
		{"count larger than buckets", 25, "0.55"},
		{"percentiles in +Inf", 0.5, "0.005"},
		{"hexadecimal key", 0.5, "0.00375"},
		{"hexadecimal key", 25, "0.1875"},
		{"count missing", 100, "1"},
	} {
		got, err := values[tc.value].GetPercentile(tc.percentile)
		requirePercentile(t, fmt.Sprintf("%s: GetPercentile(%v)", tc.value, tc.percentile), tc.want, got, err)
	}
}

var (
	exportPod = &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "histogram-pod", Namespace: "ns"}}
	exportCtx = &types.RoutingContext{Model: "m"}

	// primeValue sets all three percentile gauges, so that a delete that goes
	// missing in the value exported after it shows in the gathered series.
	primeValue = &HistogramMetricValue{Count: 4, Sum: 2, Buckets: map[string]float64{"0.100000": 1, "0.500000": 3, "+Inf": 4}}

	exportedPercentiles = []struct {
		suffix     string
		percentile float64
	}{{"_p50", 50}, {"_p90", 90}, {"_p99", 99}}
)

// gatherFamilies gathers registry and returns its families by name.
func gatherFamilies(t *testing.T, registry *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, family := range families {
		byName[family.GetName()] = family
	}
	return byName
}

// requireExport exports primeValue and then values in order, as one engine series, to a
// fresh default registry, and requires of the gathered registry the histogram, as one
// series, and for each percentile gauge what GetPercentile of the last value that is not
// nil gives: the gauge holds its value, or is gone where it fails. Where orderDependent
// marks a percentile, its value depends on map order, and only that the gauge is there is
// required. Nothing else is gathered.
func requireExport(t *testing.T, orderDependent [3]bool, values ...*HistogramMetricValue) {
	t.Helper()
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()

	last := primeValue
	EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, primeValue, nil)
	for _, value := range values {
		if value != nil {
			last = value
		}
		EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
	}
	families := gatherFamilies(t, registry)
	require.Contains(t, families, TimeToFirstTokenSeconds)
	require.Len(t, families[TimeToFirstTokenSeconds].GetMetric(), 1)
	gauges := 0
	for i, q := range exportedPercentiles {
		name := TimeToFirstTokenSeconds + q.suffix
		want, err := last.GetPercentile(q.percentile)
		if err != nil {
			require.NotContains(t, families, name, "GetPercentile(%v) fails: %v", q.percentile, err)
			continue
		}
		require.Contains(t, families, name)
		require.Len(t, families[name].GetMetric(), 1, name)
		gauges++
		if !orderDependent[i] {
			requireSameFloat(t, want, families[name].GetMetric()[0].GetGauge().GetValue(), name)
		}
	}
	require.Len(t, families, 1+gauges, "families gathered beside the histogram and its gauges")
}

func TestHistogramExportOnEdgeCases(t *testing.T) {
	cases := histogramEdgeCases(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireExport(t, [3]bool{tc.p50 == someValue, tc.p90 == someValue, tc.p99 == someValue}, tc.h)
		})
	}

	t.Run("nil value", func(t *testing.T) {
		requireExport(t, [3]bool{}, nil)
	})
	t.Run("values of different shapes in turn", func(t *testing.T) {
		byName := map[string]*HistogramMetricValue{}
		for _, tc := range cases {
			byName[tc.name] = tc.h
		}
		requireExport(t, [3]bool{}, byName["percentiles in +Inf"], byName["key not a number"],
			byName["no observations"], byName["count missing"], byName["empty buckets"])
	})
}

func TestHistogramExportOnEnginePayload(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(bytes.NewReader(payload))
	require.NoError(t, err)

	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)
	series := 0
	for _, name := range names {
		family := families[name]
		if family.GetType() != dto.MetricType_HISTOGRAM {
			continue
		}
		for i, metric := range family.GetMetric() {
			h, err := GetHistogramValue(metric)
			require.NoError(t, err)
			series++
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				requireExport(t, [3]bool{}, h)
			})
		}
	}
	require.NotZero(t, series, "the payload has histograms")
}

// ordinaryValue is a histogram value as a scrape gives it.
var ordinaryValue = &HistogramMetricValue{Count: 9, Sum: 3.5, Buckets: map[string]float64{
	"0.010000": 1, "0.100000": 4, "0.500000": 6, "1.000000": 8, "+Inf": 9,
}}

// TestHistogramExportStoresTheHistogram holds what an export stores of a value: its count,
// sum and cumulative buckets, as the registry gathers them. A bound that does not parse is
// left out, also when the percentiles fail, and of two keys with the same bound one is
// kept.
func TestHistogramExportStoresTheHistogram(t *testing.T) {
	for _, tc := range []struct {
		name    string
		h       *HistogramMetricValue
		count   uint64
		sum     float64
		buckets []string
	}{
		{"ordinary value", ordinaryValue, 9, 3.5, []string{"0.01:1", "0.1:4", "0.5:6", "1:8", "+Inf:9"}},
		{"key not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "fast": 2, "+Inf": 3}}, 3, 0, []string{"0.1:1", "+Inf:3"}},
		{"keys that parse alike, same count", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1": 2, "1.000000": 2, "+Inf": 3}}, 3, 0, []string{"1:2", "+Inf:3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry, restore := SwapDefaultRegistryForTest()
			defer restore()
			EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, tc.h, nil)

			families := gatherFamilies(t, registry)
			require.Contains(t, families, TimeToFirstTokenSeconds)
			require.Len(t, families[TimeToFirstTokenSeconds].GetMetric(), 1)
			h := families[TimeToFirstTokenSeconds].GetMetric()[0].GetHistogram()
			require.Equal(t, tc.count, h.GetSampleCount())
			require.Equal(t, tc.sum, h.GetSampleSum())
			var buckets []string
			for _, b := range h.GetBucket() {
				buckets = append(buckets, fmt.Sprintf("%v:%d", b.GetUpperBound(), b.GetCumulativeCount()))
			}
			require.Equal(t, tc.buckets, buckets)
		})
	}
}

// gatheredText renders what registry gathers in the text format.
func gatheredText(t *testing.T, registry *prometheus.Registry) string {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	var text bytes.Buffer
	for _, family := range families {
		_, err := expfmt.MetricFamilyToText(&text, family)
		require.NoError(t, err)
	}
	return text.String()
}

// TestHistogramExportConcurrent exports one value from several goroutines while
// the registry is gathered and the percentiles are read, for -race.
func TestHistogramExportConcurrent(t *testing.T) {
	value := ordinaryValue
	wantP99, err := value.GetPercentile(99)
	require.NoError(t, err)
	var want string
	func() {
		registry, restore := SwapDefaultRegistryForTest()
		defer restore()
		EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
		want = gatheredText(t, registry)
	}()

	registry, restore := SwapDefaultRegistryForTest()
	defer restore()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				switch worker % 4 {
				case 0:
					_, err := registry.Gather()
					assert.NoError(t, err)
				case 1:
					p99, err := value.GetPercentile(99)
					assert.NoError(t, err)
					assert.Equal(t, math.Float64bits(wantP99), math.Float64bits(p99))
				default:
					EmitMetricToPrometheus(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
				}
			}
		}()
	}
	wg.Wait()
	require.Equal(t, want, gatheredText(t, registry))
}
