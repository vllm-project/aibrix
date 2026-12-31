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

package metrics

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricType(t *testing.T) {
	t.Run("IsRawMetric", func(t *testing.T) {
		m := MetricType{Raw: Gauge}
		assert.True(t, m.IsRawMetric())
		assert.False(t, m.IsQuery())
	})

	t.Run("IsQuery", func(t *testing.T) {
		m := MetricType{Query: PromQL}
		assert.True(t, m.IsQuery())
		assert.False(t, m.IsRawMetric())
	})
}

func TestSimpleMetricValue(t *testing.T) {
	value := 42.0
	simpleMetric := SimpleMetricValue{Value: value}

	t.Run("GetSimpleValue", func(t *testing.T) {
		assert.Equal(t, 42.0, simpleMetric.GetSimpleValue())
	})

	t.Run("GetHistogramValue", func(t *testing.T) {
		assert.Nil(t, simpleMetric.GetHistogramValue())
	})

	t.Run("GetPrometheusResult", func(t *testing.T) {
		assert.Nil(t, simpleMetric.GetPrometheusResult())
	})
}

func TestHistogramMetricValue(t *testing.T) {
	histogram := HistogramMetricValue{
		Sum:   100.0,
		Count: 10,
		Buckets: map[string]float64{
			"+Inf":        3369,
			"0.001000":    0,
			"0.005000":    0,
			"0.010000":    0,
			"0.020000":    0,
			"0.040000":    123,
			"0.060000":    126,
			"0.080000":    126,
			"0.100000":    126,
			"0.250000":    127,
			"0.500000":    439,
			"0.750000":    3352,
			"1.000000":    3362,
			"2.500000":    3369,
			"5.000000":    3369,
			"7.500000":    3369,
			"10.000000":   3369,
			"20.000000":   3369,
			"40.000000":   3369,
			"80.000000":   3369,
			"160.000000":  3369,
			"640.000000":  3369,
			"2560.000000": 3369,
		},
	}

	t.Run("GetSimpleValue", func(t *testing.T) {
		assert.Equal(t, 0.0, histogram.GetSimpleValue())
	})

	t.Run("GetHistogramValue", func(t *testing.T) {
		r := histogram.GetHistogramValue()
		assert.NotNil(t, r)
		assert.Equal(t, &histogram, r)
	})

	t.Run("GetPrometheusResult", func(t *testing.T) {
		r := histogram.GetPrometheusResult()
		assert.Nil(t, r)
	})

	t.Run("GetSum", func(t *testing.T) {
		assert.Equal(t, 100.0, histogram.GetSum())
	})

	t.Run("GetCount", func(t *testing.T) {
		assert.Equal(t, 10.0, histogram.GetCount())
	})

	t.Run("GetBucketValue", func(t *testing.T) {
		v, ok := histogram.GetBucketValue("0.100000")
		assert.True(t, ok)
		assert.Equal(t, 126.0, v)

		_, ok = histogram.GetBucketValue("unknown")
		assert.False(t, ok)
	})

	t.Run("GetMean", func(t *testing.T) {
		assert.Equal(t, 10.0, histogram.GetMean())
	})

	t.Run("GetPercentile", func(t *testing.T) {
		p50, err := histogram.GetPercentile(50)
		assert.NoError(t, err)
		assert.InDelta(t, 0.607, p50, 0.1)

		p90, err := histogram.GetPercentile(90)
		assert.NoError(t, err)
		assert.InDelta(t, 0.723, p90, 0.1)

		p99, err := histogram.GetPercentile(99)
		assert.NoError(t, err)
		assert.InDelta(t, 0.749, p99, 0.1)

		_, err = histogram.GetPercentile(110)
		assert.Error(t, err)
		assert.Equal(t, "percentile must be between 0 and 100, got: 110.000000", err.Error())
	})
}

func TestPrometheusMetricValue(t *testing.T) {
	result := model.Vector{
		&model.Sample{
			Metric: model.Metric{"__name__": "test_metric"},
			Value:  123.45,
		},
	}
	var value model.Value = result
	prometheusMetric := PrometheusMetricValue{Result: &value}

	t.Run("GetSimpleValue", func(t *testing.T) {
		assert.Equal(t, 0.0, prometheusMetric.GetSimpleValue())
	})

	t.Run("GetHistogramValue", func(t *testing.T) {
		assert.Nil(t, prometheusMetric.GetHistogramValue())
	})

	t.Run("GetPrometheusResult", func(t *testing.T) {
		r := prometheusMetric.GetPrometheusResult()
		assert.NotNil(t, r)
		assert.Equal(t, result.Type(), (*r).Type())
	})
}

func TestMetric(t *testing.T) {
	metric := Metric{
		MetricSource: PodRawMetrics,
		MetricType: MetricType{
			Raw: Gauge,
		},
		PromQL:      "",
		Description: "A test metric",
	}

	t.Run("Metric fields", func(t *testing.T) {
		assert.Equal(t, PodRawMetrics, metric.MetricSource)
		assert.Equal(t, Gauge, metric.MetricType.Raw)
		assert.Equal(t, "", metric.PromQL)
		assert.Equal(t, "A test metric", metric.Description)
	})
}

func TestHistogramPercentileWithoutObservations(t *testing.T) {
	// Scraped before the engine served a request: every bucket is still 0.
	empty := &HistogramMetricValue{
		Buckets: map[string]float64{"0.300000": 0, "0.500000": 0, "0.800000": 0, "+Inf": 0},
	}
	for _, percentile := range []float64{50, 90, 99} {
		_, err := empty.GetPercentile(percentile)
		assert.Error(t, err, "p%v of a histogram with no observations", percentile)
	}

	// A missing count still falls back to the bucket counts.
	noCount := &HistogramMetricValue{
		Buckets: map[string]float64{"0.300000": 2, "0.500000": 4, "+Inf": 4},
	}
	p50, err := noCount.GetPercentile(50)
	assert.NoError(t, err)
	assert.Equal(t, 0.3, p50)
}

func numericPromValue(result model.Value) *PrometheusMetricValue {
	return &PrometheusMetricValue{Result: &result}
}

func TestNumericValue(t *testing.T) {
	tests := []struct {
		name   string
		value  MetricValue
		want   float64
		wantOK bool
	}{
		{"simple value", &SimpleMetricValue{Value: 3}, 3, true},
		{"promql vector", numericPromValue(model.Vector{&model.Sample{Value: 42}}), 42, true},
		{"promql scalar", numericPromValue(&model.Scalar{Value: 7}), 7, true},
		{"promql empty vector", numericPromValue(model.Vector{}), 0, false},
		{"promql matrix", numericPromValue(model.Matrix{&model.SampleStream{Values: []model.SamplePair{{Value: 5}}}}), 5, true},
		{"promql NaN from a pod with no requests", numericPromValue(model.Vector{&model.Sample{Value: model.SampleValue(math.NaN())}}), 0, false},
		{"promql +Inf", numericPromValue(model.Vector{&model.Sample{Value: model.SampleValue(math.Inf(1))}}), 0, false},
		{"simple +Inf", &SimpleMetricValue{Value: math.Inf(1)}, 0, false},
		{"promql nil result", &PrometheusMetricValue{}, 0, false},
		{"promql result holding a nil value", &PrometheusMetricValue{Result: new(model.Value)}, 0, false},
		{"typed nil promql value", (*PrometheusMetricValue)(nil), 0, false},
		{"typed nil simple value", (*SimpleMetricValue)(nil), 0, false},
		{"histogram holds no single number", &HistogramMetricValue{Sum: 4, Count: 2}, 0, false},
		{"nil value", nil, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := NumericValue(tt.value)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// The tests below hold what GetPercentile returns for histogram values of many shapes.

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
