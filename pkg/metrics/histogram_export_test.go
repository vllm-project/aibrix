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
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"slices"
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

// The tests in this file compare the histogram export, which parses the bucket
// bounds once (#3818), with copies of the code it replaced.

// referenceGetPercentile is HistogramMetricValue.GetPercentile at 5303a54b.
func referenceGetPercentile(h *HistogramMetricValue, percentile float64) (float64, error) {
	if percentile <= 0 || percentile > 100 {
		return 0, fmt.Errorf("percentile must be between 0 and 100, got: %f", percentile)
	}

	type bucket struct {
		upper float64
		count float64
		isInf bool
	}

	var buckets []bucket
	var maxCount float64
	for k, v := range h.Buckets {
		if k == "+Inf" {
			buckets = append(buckets, bucket{upper: math.Inf(1), count: v, isInf: true})
		} else {
			b, err := strconv.ParseFloat(k, 64)
			if err != nil {
				return 0, err
			}
			buckets = append(buckets, bucket{upper: b, count: v})
		}
		if v > maxCount {
			maxCount = v
		}
	}

	sort.Slice(buckets, func(i, j int) bool {
		return buckets[i].upper < buckets[j].upper
	})

	// Use bucket-derived total if h.Count is missing or smaller than buckets.
	totalCount := h.Count
	if totalCount <= 0 || totalCount < maxCount {
		totalCount = maxCount
	}
	// With no observations every bucket count is 0, so the first bucket would match
	// and its upper bound would be returned as if it had been observed.
	if totalCount <= 0 {
		return 0, fmt.Errorf("histogram has no observations")
	}

	target := percentile / 100.0 * totalCount

	var prevCount float64
	var prevUpper float64

	for _, b := range buckets {
		if b.count >= target {
			if b.isInf {
				return prevUpper, nil
			}
			bucketCount := b.count - prevCount
			if bucketCount == 0 {
				return b.upper, nil
			}
			fraction := (target - prevCount) / bucketCount
			return prevUpper + fraction*(b.upper-prevUpper), nil
		}
		prevCount = b.count
		prevUpper = b.upper
	}

	return 0, fmt.Errorf("percentile not found")
}

// referenceSetHistogramMetric is SetHistogramMetric at 5303a54b, calling the copy of
// histogramCollector.Set below.
func referenceSetHistogramMetric(name string, help string, value *HistogramMetricValue, labelNames []string, labelValues ...string) {
	if value == nil {
		return
	}

	customHistogramsMu.RLock()
	collector, ok := customHistograms[name]
	customHistogramsMu.RUnlock()

	if !ok {
		customHistogramsMu.Lock()
		collector, ok = customHistograms[name]
		if !ok {
			collector = newHistogramCollector(name, help, labelNames)
			prometheus.MustRegister(collector)
			customHistograms[name] = collector
		}
		customHistogramsMu.Unlock()
	}

	// Different engines can expose the same histogram family with different
	// extra labels. Reuse the label schema registered for the family.
	if !slices.Equal(collector.labelNames, labelNames) {
		labelValues = orderedGaugeLabelValues(collector.labelNames, labelNames, labelValues)
	}
	referenceCollectorSet(collector, value, labelValues...)
}

// referenceCollectorSet is histogramCollector.Set at 5303a54b.
func referenceCollectorSet(c *histogramCollector, value *HistogramMetricValue, labelValues ...string) {
	if value == nil || len(labelValues) != len(c.labelNames) {
		return
	}

	buckets := make(map[float64]uint64, len(value.Buckets))
	for bound, cumulativeCount := range value.Buckets {
		bound = strings.TrimSpace(bound)
		upper, err := strconv.ParseFloat(bound, 64)
		if err != nil {
			continue
		}
		if cumulativeCount < 0 {
			continue
		}
		buckets[upper] = uint64(cumulativeCount)
	}

	snapshot := &histogramSnapshot{
		labelValues: append([]string(nil), labelValues...),
		count:       uint64(value.Count),
		sum:         value.Sum,
		buckets:     buckets,
	}

	key := strings.Join(labelValues, "\xff")

	c.mu.Lock()
	c.data[key] = snapshot
	c.mu.Unlock()
}

// referenceEmitHistogram is the histogram branch of EmitMetricToPrometheus at
// 5303a54b, calling the copies above.
func referenceEmitHistogram(routingCtx *types.RoutingContext, pod *v1.Pod, metricName string, metricValue MetricValue, extra map[string]string) {
	labelNames, labelValues := buildMetricLabels(pod, routingCtx, extra)
	if hv := metricValue.GetHistogramValue(); hv != nil {
		referenceSetHistogramMetric(metricName, GetMetricHelp(metricName), hv, labelNames, labelValues...)
		for _, q := range []struct {
			suffix     string
			percentile float64
		}{{"_p50", 50}, {"_p90", 90}, {"_p99", 99}} {
			value, err := referenceGetPercentile(hv, q.percentile)
			if err != nil {
				DeleteGaugeMetric(metricName+q.suffix, labelNames, labelValues...)
				continue
			}
			SetGaugeMetric(metricName+q.suffix, GetMetricHelp(metricName), value, labelNames, labelValues...)
		}
	}
}

// mapOrder says which parts of the reference's result for a value can change
// with the order in which Go walks its Buckets.
type mapOrder struct {
	// percentiles: two bounds that GetPercentile parses to the same number, or
	// a bound that parses to NaN, so the sort has no single result.
	percentiles bool
	// buckets: the same for Set's parse, which trims spaces first. Which count
	// Set keeps for a repeated bound depends on the order, and a NaN bound can
	// be neither looked up in the stored map nor sorted in the gathered series.
	buckets bool
	// errorText: more than one bound that GetPercentile cannot parse; the
	// error names whichever it meets first.
	errorText bool
}

// dependsOnMapOrder says which parts of the reference's result for h depend on
// map order. It may flag a value whose result happens not to, such as two keys
// with the same bound and the same count; that only weakens the comparison.
func dependsOnMapOrder(h *HistogramMetricValue) mapOrder {
	var order mapOrder
	percentileBounds := map[float64]bool{}
	setBounds := map[float64]bool{}
	failures := 0
	for k := range h.Buckets {
		upper, err := strconv.ParseFloat(k, 64)
		if k == "+Inf" {
			upper, err = math.Inf(1), nil
		}
		if err != nil {
			failures++
		} else if math.IsNaN(upper) || percentileBounds[upper] {
			order.percentiles = true
		} else {
			percentileBounds[upper] = true
		}

		setUpper, setErr := strconv.ParseFloat(strings.TrimSpace(k), 64)
		if setErr == nil {
			if math.IsNaN(setUpper) || setBounds[setUpper] {
				order.buckets = true
			}
			setBounds[setUpper] = true
		}
	}
	order.errorText = failures > 1
	return order
}

// requireSameResult compares a percentile and its error with the reference's,
// bit for bit and by error text. Where the reference depends on map order it
// compares only what does not: whether there is an error, and that an error
// text is one the reference can give.
func requireSameResult(t *testing.T, name string, h *HistogramMetricValue, got float64, gotErr error, want float64, wantErr error) {
	t.Helper()
	order := dependsOnMapOrder(h)
	require.Equal(t, wantErr != nil, gotErr != nil, "%s: error %v, want %v", name, gotErr, wantErr)
	if order.percentiles {
		return
	}
	if order.errorText && gotErr != nil && gotErr.Error() != wantErr.Error() {
		require.Contains(t, parseErrorTexts(h), gotErr.Error(), name)
	} else {
		require.Equal(t, fmt.Sprint(wantErr), fmt.Sprint(gotErr), name)
	}
	require.Equal(t, math.Float64bits(want), math.Float64bits(got), "%s = %v, want %v", name, got, want)
}

// parseErrorTexts lists the error of each bound that GetPercentile cannot parse.
func parseErrorTexts(h *HistogramMetricValue) []string {
	var texts []string
	for k := range h.Buckets {
		if _, err := strconv.ParseFloat(k, 64); err != nil && k != "+Inf" {
			texts = append(texts, err.Error())
		}
	}
	return texts
}

// requireBucketsFromKeys checks, for a value whose stored buckets depend on map
// order, that each stored count is the count of a key that Set parses to that
// bound, as one of the reference's map orders would store it.
func requireBucketsFromKeys(t *testing.T, h *HistogramMetricValue, buckets map[float64]uint64) {
	t.Helper()
	for upper, count := range buckets {
		found := false
		for k, c := range h.Buckets {
			bound, err := strconv.ParseFloat(strings.TrimSpace(k), 64)
			if err != nil || c < 0 { // keys Set skips; a NaN count is kept, as Set keeps it
				continue
			}
			sameBound := bound == upper || (math.IsNaN(bound) && math.IsNaN(upper))
			if sameBound && uint64(c) == count {
				found = true
			}
		}
		require.True(t, found, "bucket %v stores %d, which no key of %v gives", upper, count, h.Buckets)
	}
}

var comparedPercentiles = []float64{50, 90, 99, 0.5, 25, 100, 0, -1, 101, math.NaN(), math.Inf(1)}

// requireSamePercentiles compares GetPercentile, and the parse and interpolation
// that the export calls, with the reference.
func requireSamePercentiles(t *testing.T, h *HistogramMetricValue) {
	t.Helper()
	buckets, parseErr := parseHistogramBuckets(h.Buckets)
	for _, p := range comparedPercentiles {
		want, wantErr := referenceGetPercentile(h, p)
		got, gotErr := h.GetPercentile(p)
		requireSameResult(t, fmt.Sprintf("GetPercentile(%v)", p), h, got, gotErr, want, wantErr)

		if p <= 0 || p > 100 || math.IsNaN(p) {
			continue // the export asks only for 50, 90 and 99
		}
		got, gotErr = 0, parseErr
		if parseErr == nil {
			got, gotErr = histogramPercentile(buckets, h.Count, p)
		}
		requireSameResult(t, fmt.Sprintf("histogramPercentile(%v)", p), h, got, gotErr, want, wantErr)
	}
}

type exportFunc func(routingCtx *types.RoutingContext, pod *v1.Pod, metricName string, metricValue MetricValue, extra map[string]string)

// exported is what one run of exports leaves behind.
type exported struct {
	text     string             // the series a registry gathers, in the text format
	families []string           // the names of the gathered families
	snapshot *histogramSnapshot // what the collector stores for the series
}

var (
	exportPod = &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "histogram-pod", Namespace: "ns"}}
	exportCtx = &types.RoutingContext{Model: "m"}

	// primeValue sets all three percentile gauges, so that a delete that goes
	// missing in the value exported after it shows in the gathered series.
	primeValue = &HistogramMetricValue{Count: 4, Sum: 2, Buckets: map[string]float64{"0.100000": 1, "0.500000": 3, "+Inf": 4}}
)

// exportToFreshRegistry exports values in order, as one engine series, to a
// fresh default registry, and gathers it.
func exportToFreshRegistry(t *testing.T, export exportFunc, values ...MetricValue) exported {
	t.Helper()
	registry, restore := SwapDefaultRegistryForTest()
	defer restore()

	for _, value := range values {
		export(exportCtx, exportPod, TimeToFirstTokenSeconds, value, nil)
	}
	return gatherExported(t, registry)
}

func gatherExported(t *testing.T, registry *prometheus.Registry) exported {
	t.Helper()
	var out exported
	families, err := registry.Gather()
	var text bytes.Buffer
	fmt.Fprintf(&text, "gather error: %v\n", err)
	for _, family := range families {
		out.families = append(out.families, family.GetName())
		_, err := expfmt.MetricFamilyToText(&text, family)
		require.NoError(t, err)
	}
	out.text = text.String()

	customHistogramsMu.RLock()
	collector := customHistograms[TimeToFirstTokenSeconds]
	customHistogramsMu.RUnlock()
	if collector != nil {
		collector.mu.RLock()
		require.LessOrEqual(t, len(collector.data), 1)
		for _, snapshot := range collector.data {
			out.snapshot = snapshot
		}
		collector.mu.RUnlock()
	}
	return out
}

// requireSameExport exports values with EmitMetricToPrometheus and with the
// reference, each after primeValue, and compares what each leaves behind.
func requireSameExport(t *testing.T, values ...*HistogramMetricValue) {
	t.Helper()
	// The last value that is not nil decides what the exports leave behind.
	last := primeValue
	exports := []MetricValue{primeValue}
	for _, value := range values {
		if value != nil {
			last = value
		}
		exports = append(exports, value)
	}
	want := exportToFreshRegistry(t, referenceEmitHistogram, exports...)
	got := exportToFreshRegistry(t, EmitMetricToPrometheus, exports...)

	require.Equal(t, want.families, got.families, "gathered families")
	require.NotNil(t, got.snapshot)
	require.Equal(t, want.snapshot.labelValues, got.snapshot.labelValues)
	require.Equal(t, want.snapshot.count, got.snapshot.count)
	require.Equal(t, math.Float64bits(want.snapshot.sum), math.Float64bits(got.snapshot.sum))
	require.Len(t, got.snapshot.buckets, len(want.snapshot.buckets))
	if dependsOnMapOrder(last).buckets {
		// The gathered text is not compared, but the families above already show
		// which gauges are set or deleted.
		requireBucketsFromKeys(t, last, got.snapshot.buckets)
		return
	}
	for upper, count := range want.snapshot.buckets {
		gotCount, ok := got.snapshot.buckets[upper]
		require.True(t, ok, "bucket %v missing", upper)
		require.Equal(t, count, gotCount, "bucket %v", upper)
	}
	require.Equal(t, want.text, got.text)
}

func requireSameAsReference(t *testing.T, h *HistogramMetricValue) {
	t.Helper()
	requireSamePercentiles(t, h)
	requireSameExport(t, h)
}

func TestHistogramExportMatchesReferenceOnEdgeCases(t *testing.T) {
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
	tests := []struct {
		name  string
		h     *HistogramMetricValue
		order mapOrder
	}{
		{"nil buckets", &HistogramMetricValue{Count: 3}, mapOrder{}},
		{"empty buckets", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{}}, mapOrder{}},
		{"no observations", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 0, "1.000000": 0, "+Inf": 0}}, mapOrder{}},
		{"count missing", &HistogramMetricValue{Sum: 2, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, mapOrder{}},
		{"count smaller than buckets", &HistogramMetricValue{Count: 2, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, mapOrder{}},
		{"count missing, +Inf largest", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 1, "1.000000": 2, "+Inf": 4}}, mapOrder{}},
		{"count missing, counts not cumulative", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": 5, "1.000000": 2, "+Inf": 3}}, mapOrder{}},
		{"count larger than buckets", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4, "+Inf": 4}}, mapOrder{}},
		{"count larger than buckets without +Inf", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 4}}, mapOrder{}},
		{"percentiles in +Inf", &HistogramMetricValue{Count: 10, Buckets: map[string]float64{"0.100000": 1, "1.000000": 2, "+Inf": 10}}, mapOrder{}},
		{"only +Inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"+Inf": 3}}, mapOrder{}},
		{"empty bucket below the target", &HistogramMetricValue{Count: 4, Buckets: map[string]float64{"0.100000": 2, "0.200000": 2, "1.000000": 4, "+Inf": 4}}, mapOrder{}},
		{"bounds that round alike under %f", fromBounds(5, []float64{0.0000001, 0.0000004, 0.5, math.Inf(1)}, []uint64{1, 2, 4, 5}), mapOrder{}},
		{"scraped bounds", fromBounds(5, []float64{negZero, 0.001, 0.25, 1e9, math.Inf(1)}, []uint64{0, 1, 2, 4, 5}), mapOrder{}},
		{"negative bounds", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-2.000000": 1, "-0.500000": 2, "1.000000": 3}}, mapOrder{}},
		{"negative count", &HistogramMetricValue{Count: 4, Buckets: map[string]float64{"0.100000": -1, "1.000000": 4, "+Inf": 4}}, mapOrder{}},
		{"negative counts only", &HistogramMetricValue{Count: -4, Buckets: map[string]float64{"0.100000": -1, "+Inf": -4}}, mapOrder{}},
		{"fractional counts", &HistogramMetricValue{Count: 2.5, Buckets: map[string]float64{"0.100000": 0.25, "1.000000": 2.5, "+Inf": 2.5}}, mapOrder{}},
		{"NaN count", &HistogramMetricValue{Count: math.NaN(), Buckets: map[string]float64{"0.100000": 1, "1.000000": math.NaN(), "+Inf": 4}}, mapOrder{}},
		{"NaN count in the lowest bucket, count missing", &HistogramMetricValue{Buckets: map[string]float64{"0.100000": math.NaN(), "1.000000": 3, "+Inf": 4}}, mapOrder{}},
		{"target underflows to 0", &HistogramMetricValue{Count: 5e-324, Buckets: map[string]float64{"0.100000": 0, "+Inf": 5e-324}}, mapOrder{}},
		{"NaN Count field", &HistogramMetricValue{Count: math.NaN(), Sum: math.NaN(), Buckets: map[string]float64{"0.100000": 1, "+Inf": 4}}, mapOrder{}},
		{"infinite counts", &HistogramMetricValue{Count: math.Inf(1), Buckets: map[string]float64{"0.100000": 1, "+Inf": math.Inf(1)}}, mapOrder{}},
		{"short keys", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.1": 1, "1": 2, "1e1": 3}}, mapOrder{}},
		{"hexadecimal key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0x1p-2": 1, "+Inf": 3}}, mapOrder{}},
		{"negative zero key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-0.000000": 1, "1.000000": 3}}, mapOrder{}},
		{"-Inf key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-Inf": 1, "1.000000": 3}}, mapOrder{}},
		{"infinity spelled Inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "Inf": 3}}, mapOrder{}},
		{"infinity spelled +inf", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "+inf": 3}}, mapOrder{}},
		{"infinity spelled infinity", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "infinity": 3}}, mapOrder{}},
		{"overflowing key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1e400": 3, "1.000000": 1}}, mapOrder{}},
		{"key with spaces", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{" 0.100000": 1, "1.000000": 2, "+Inf": 3}}, mapOrder{}},
		{"+Inf with spaces", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, " +Inf": 3}}, mapOrder{}},
		{"key not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "fast": 2, "+Inf": 3}}, mapOrder{}},
		{"empty key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"0.100000": 1, "": 2, "+Inf": 3}}, mapOrder{}},
		// The rest depend on map order in the reference, in the ways their mapOrder says.
		{"keys that parse alike", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1": 1, "1.000000": 2, "+Inf": 3}}, mapOrder{percentiles: true, buckets: true}},
		{"NaN key, NaN count", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"NaN": math.NaN(), "1.000000": 2, "+Inf": 3}}, mapOrder{percentiles: true, buckets: true}},
		{"keys that parse alike, NaN count", &HistogramMetricValue{Count: math.Inf(1), Buckets: map[string]float64{"2.50": math.NaN(), "2.5": 1e6}}, mapOrder{percentiles: true, buckets: true}},
		{"signed zeros", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"-0.000000": 1, "0.000000": 2, "+Inf": 3}}, mapOrder{percentiles: true, buckets: true}},
		{"two infinities", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"1.000000": 1, "Inf": 2, "+Inf": 3}}, mapOrder{percentiles: true, buckets: true}},
		{"NaN key", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"NaN": 1, "1.000000": 2, "+Inf": 3}}, mapOrder{percentiles: true, buckets: true}},
		{"keys alike after trimming", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{" 1.000000": 1, "1.000000": 2, "+Inf": 3}}, mapOrder{buckets: true}},
		{"two keys not a number", &HistogramMetricValue{Count: 3, Buckets: map[string]float64{"fast": 1, "slow": 2, "+Inf": 3}}, mapOrder{errorText: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.order, dependsOnMapOrder(tc.h))
			requireSameAsReference(t, tc.h)
		})
	}

	t.Run("nil value", func(t *testing.T) {
		requireSameExport(t, nil)
	})
	t.Run("values of different shapes in turn", func(t *testing.T) {
		byName := map[string]*HistogramMetricValue{}
		for _, tc := range tests {
			byName[tc.name] = tc.h
		}
		requireSameExport(t, byName["percentiles in +Inf"], byName["key not a number"],
			byName["no observations"], byName["count missing"], byName["empty buckets"])
	})
}

func TestHistogramExportMatchesReferenceOnEnginePayload(t *testing.T) {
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
				require.Equal(t, mapOrder{}, dependsOnMapOrder(h))
				requireSameAsReference(t, h)
			})
		}
	}
	require.NotZero(t, series, "the payload has histograms")
}

// TestHistogramExportConcurrent exports one value from several goroutines while
// the registry is gathered and the percentiles are read, for -race.
func TestHistogramExportConcurrent(t *testing.T) {
	value := &HistogramMetricValue{Count: 9, Sum: 3.5, Buckets: map[string]float64{
		"0.010000": 1, "0.100000": 4, "0.500000": 6, "1.000000": 8, "+Inf": 9,
	}}
	want := exportToFreshRegistry(t, referenceEmitHistogram, value)
	wantP99, err := referenceGetPercentile(value, 99)
	require.NoError(t, err)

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
	require.Equal(t, want.text, gatherExported(t, registry).text)
}

// fuzzKeys are bounds of each kind of key, for the fuzzer to start from.
var fuzzKeys = []string{
	"0.001000", "0.100000", "0.500000", "1.000000", "2.500000", "-1.000000", "-0.000000", "0.000000",
	"+Inf", "1", "1e1", "0x1p-2", "Inf", "+inf", "-Inf", "NaN", " 1.000000", "fast", "",
}

// histogramFromFuzz builds a value from up to 32 keys separated by "|" and one
// cumulative count per key, eight bytes each, read as a float64.
func histogramFromFuzz(keys string, counts []byte, count, sum float64) *HistogramMetricValue {
	h := &HistogramMetricValue{Count: count, Sum: sum, Buckets: map[string]float64{}}
	for i, key := range strings.SplitN(keys, "|", 32) {
		var c float64
		if len(counts) >= 8*(i+1) {
			c = math.Float64frombits(binary.LittleEndian.Uint64(counts[8*i:]))
		}
		h.Buckets[key] = c
	}
	return h
}

func FuzzHistogramExportMatchesReference(f *testing.F) {
	encode := func(values ...float64) []byte {
		raw := make([]byte, 8*len(values))
		for i, v := range values {
			binary.LittleEndian.PutUint64(raw[8*i:], math.Float64bits(v))
		}
		return raw
	}
	f.Add("0.100000|0.500000|1.000000|+Inf", encode(1, 3, 5, 6), 6.0, 2.0)
	f.Add("0.100000|0.500000|+Inf", encode(0, 0, 0), 0.0, 0.0)
	f.Add("0.100000|1.000000|+Inf", encode(1, 4, 4), 10.0, 1.0)
	f.Add("-1.000000|-0.000000|2.500000", encode(-1, math.NaN(), 2.5), math.NaN(), math.Inf(1))
	f.Add(strings.Join(fuzzKeys, "|"), encode(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19), 19.0, 3.0)
	f.Add("1|1.000000|Inf|+Inf", encode(1, 2, 3, 4), 4.0, 1.0)
	f.Add(" 1.000000|fast|+Inf", encode(1, 2, 3), 3.0, 1.0)
	f.Fuzz(func(t *testing.T, keys string, counts []byte, count, sum float64) {
		requireSameAsReference(t, histogramFromFuzz(keys, counts, count, sum))
	})
}
