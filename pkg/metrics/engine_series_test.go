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
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The engine merge tests hold what it gives: one series for each set of
// labels other than engine, whose value is the sum of its engines' values, or their mean
// for the gauges that are means; families without the engine label, families of other
// types, and http_requests_total, as parsed; and no write into a parsed series.

// mergeEdgeCases are bodies the text parser accepts, each with the page that holds what
// the merge of every family gives.
var mergeEdgeCases = []struct{ name, body, merged string }{
	{"same labels twice", `# TYPE c counter
c{engine="0",a="1"} 5
c{engine="0",a="1"} 7
c{engine="1",a="1"} 1
c{a="2"} 3
c{a="2"} 3
# TYPE h histogram
h_bucket{engine="0",le="1"} 1
h_bucket{engine="0",le="+Inf"} 2
h_sum{engine="0"} 3
h_count{engine="0"} 2
h_bucket{engine="0",le="1"} 10
h_bucket{engine="0",le="+Inf"} 20
h_sum{engine="0"} 30
h_count{engine="0"} 20
h_bucket{engine="1",le="1"} 4
h_bucket{engine="1",le="+Inf"} 5
h_sum{engine="1"} 6
h_count{engine="1"} 5
`, `# TYPE c counter
c{a="1"} 13
c{a="2"} 6
# TYPE h histogram
h_bucket{le="1"} 5
h_bucket{le="+Inf"} 7
h_bucket{le="1"} 14
h_bucket{le="+Inf"} 25
h_sum 36
h_count 25
`},
	{"some series without engine", `# TYPE g gauge
g{engine="0",model="m"} 1
g{model="m"} 2
g{engine="1",model="m"} 3
g{model="n"} 4
`, `# TYPE g gauge
g{model="m"} 6
g{model="n"} 4
`},
	{"series without any label", `# TYPE g gauge
g 4
g{engine="0"} 1
g{} 2
# TYPE h histogram
h_bucket{le="1"} 1
h_sum 1
h_count 1
h_bucket{engine="0",le="1"} 2
h_sum{engine="0"} 2
h_count{engine="0"} 2
`, `# TYPE g gauge
g 7
# TYPE h histogram
h_bucket{le="1"} 3
h_sum 3
h_count 3
`},
	{"groups of different sizes", `# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",m="a"} 0.5
vllm:kv_cache_usage_perc{engine="0",m="b"} 0.25
vllm:kv_cache_usage_perc{engine="1",m="b"} 0.125
vllm:kv_cache_usage_perc{engine="0",m="c"} 1
vllm:kv_cache_usage_perc{engine="1",m="c"} 0.5
vllm:kv_cache_usage_perc{engine="2",m="c"} 0.1
`, `# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{m="a"} 0.5
vllm:kv_cache_usage_perc{m="b"} 0.1875
vllm:kv_cache_usage_perc{m="c"} 0.5333333333333333
`},
	{"labels in another order per engine", `# TYPE g gauge
g{x="1",engine="0",model="m"} 1
g{model="m",engine="1",x="1"} 2
g{x="1",model="m",engine="2"} 3
# TYPE h histogram
h_bucket{engine="0",model="m",le="1"} 1
h_sum{engine="0",model="m"} 1
h_count{engine="0",model="m"} 1
h_bucket{model="m",le="1",engine="1"} 2
h_sum{model="m",engine="1"} 2
h_count{model="m",engine="1"} 2
`, `# TYPE g gauge
g{x="1",model="m"} 6
# TYPE h histogram
h_bucket{model="m",le="1"} 3
h_sum{model="m"} 3
h_count{model="m"} 3
`},
	{"histograms without sum, count or buckets", `# TYPE nosum histogram
nosum_bucket{engine="0",le="1"} 1
nosum_count{engine="0"} 1
nosum_bucket{engine="1",le="1"} 2
nosum_sum{engine="1"} 2
nosum_count{engine="1"} 2
nosum_bucket{engine="0",m="alone",le="1"} 1
nosum_count{engine="0",m="alone"} 1
# TYPE nocount histogram
nocount_bucket{engine="0",le="1"} 1
nocount_sum{engine="0"} 1
nocount_bucket{engine="1",le="1"} 2
nocount_sum{engine="1"} 2
# TYPE nobuckets histogram
nobuckets_sum{engine="0"} 1
nobuckets_count{engine="0"} 1
nobuckets_bucket{engine="1",le="1"} 2
nobuckets_sum{engine="1"} 2
nobuckets_count{engine="1"} 2
nobuckets_bucket{engine="2",le="1"} 2
# TYPE onlysum histogram
onlysum_sum{engine="0"} 1
onlysum_sum{engine="1"} 2
`, `# TYPE nosum histogram
nosum_bucket{le="1"} 3
nosum_sum 2
nosum_count 3
nosum_bucket{m="alone",le="1"} 1
nosum_sum{m="alone"} 0
nosum_count{m="alone"} 1
# TYPE nocount histogram
nocount_bucket{le="1"} 3
nocount_sum 3
nocount_count 0
# TYPE nobuckets histogram
nobuckets_sum 3
nobuckets_count 3
# TYPE onlysum histogram
onlysum_sum 3
onlysum_count 0
`},
	{"engines with different buckets", `# TYPE h histogram
h_bucket{engine="0",le="1"} 1
h_bucket{engine="0",le="+Inf"} 2
h_sum{engine="0"} 1
h_count{engine="0"} 2
h_bucket{engine="1",le="2"} 1
h_bucket{engine="1",le="5"} 1
h_bucket{engine="1",le="+Inf"} 3
h_sum{engine="1"} 1
h_count{engine="1"} 3
h_bucket{engine="2",le="5"} 1
h_bucket{engine="2",le="1"} 1
h_bucket{engine="2",le="1"} 2
h_bucket{engine="2",le="+Inf"} 4
`, `# TYPE h histogram
h_bucket{le="1"} 3
h_bucket{le="+Inf"} 9
h_sum 2
h_count 5
`},
	{"NaN, infinite and negative values", `# TYPE g gauge
g{engine="0",a="1"} NaN
g{engine="1",a="1"} 1
g{engine="0",a="2"} +Inf
g{engine="1",a="2"} -Inf
g{engine="0",a="3"} -2.5
g{engine="1",a="3"} -0
g{engine="0",a="4"} -0
g{engine="0",a="5"} Inf
# TYPE h histogram
h_bucket{engine="0",le="-Inf"} 0
h_bucket{engine="0",le="-1"} 1
h_bucket{engine="0",le="+Inf"} 4
h_sum{engine="0"} NaN
h_count{engine="0"} 4
h_bucket{engine="1",le="-1"} 1
h_sum{engine="1"} -Inf
`, `# TYPE g gauge
g{a="1"} NaN
g{a="2"} NaN
g{a="3"} -2.5
g{a="4"} -0
g{a="5"} +Inf
# TYPE h histogram
h_bucket{le="-Inf"} 0
h_bucket{le="-1"} 2
h_bucket{le="+Inf"} 4
h_sum NaN
h_count 4
`},
	{"timestamps", `# TYPE g gauge
g{engine="0",a="1"} 1 1700000000000
g{engine="1",a="1"} 2 1700000000001
g{engine="0",a="2"} 3 -5
# TYPE h histogram
h_bucket{engine="0",le="1"} 1 100
h_bucket{engine="0",le="+Inf"} 2
h_sum{engine="0"} 3 200
h_count{engine="0"} 2
h_bucket{engine="1",le="1"} 1 300
h_bucket{engine="0",m="alone",le="1"} 1 400
`, `# TYPE g gauge
g{a="1"} 3
g{a="2"} 3
# TYPE h histogram
h_bucket{le="1"} 2
h_bucket{le="+Inf"} 2
h_sum 3
h_count 2
h_bucket{m="alone",le="1"} 1
h_sum{m="alone"} 0
h_count{m="alone"} 0
`},
	{"untyped family", `u{engine="0",m="x"} 1
u{engine="1",m="x"} 2
u{engine="1",m="x"} 3
u{engine="0",m="y"} 4
`, `u{m="x"} 6
u{m="y"} 4
`},
	{"summary", `# TYPE s summary
s{engine="0",quantile="0.5"} 1
s{engine="0",quantile="0.9"} 2
s_sum{engine="0"} 5
s_count{engine="0"} 3
s{engine="1",quantile="0.5"} 1
s_sum{engine="1"} 6
s_count{engine="1"} 4
`, `# TYPE s summary
s{engine="0",quantile="0.5"} 1
s{engine="0",quantile="0.9"} 2
s_sum{engine="0"} 5
s_count{engine="0"} 3
s{engine="1",quantile="0.5"} 1
s_sum{engine="1"} 6
s_count{engine="1"} 4
`},
	// http_requests_total comes back as parsed, for sumPodCounter.
	{"http_requests_total in two engines", `# TYPE http_requests_total counter
http_requests_total{engine="0"} 10
http_requests_total{engine="1"} 11
`, `# TYPE http_requests_total counter
http_requests_total{engine="0"} 10
http_requests_total{engine="1"} 11
`},
	// A family without the engine label comes back as parsed, its series as they are.
	{"same labels twice without engine", `# TYPE g gauge
g{a="1"} 1
g{a="1"} 2
`, `# TYPE g gauge
g{a="1"} 1
g{a="1"} 2
`},
}

func parseBody(body string) (map[string]*dto.MetricFamily, error) {
	var parser expfmt.TextParser
	return parser.TextToMetricFamilies(strings.NewReader(body))
}

// readSeries renders what the readers of a family read from its series: the labels in
// order; each value, and for a gauge, counter or untyped value whether it is nil, which
// readers test; a histogram's sum and count through getters, as their reader does (a lone
// histogram may keep a nil there); every bucket; and the timestamp. A value is rendered by
// its bits, and a NaN as NaN whatever its bits.
func readSeries(series []*dto.Metric) []string {
	out := make([]string, 0, len(series))
	for _, m := range series {
		var b strings.Builder
		for _, l := range m.Label {
			fmt.Fprintf(&b, "%q=%q ", l.GetName(), l.GetValue())
		}
		if m.Gauge != nil {
			fmt.Fprintf(&b, "gauge=%t,%s ", m.Gauge.Value == nil, valueBits(m.Gauge.GetValue()))
		}
		if m.Counter != nil {
			fmt.Fprintf(&b, "counter=%t,%s ", m.Counter.Value == nil, valueBits(m.Counter.GetValue()))
		}
		if m.Untyped != nil {
			fmt.Fprintf(&b, "untyped=%t,%s ", m.Untyped.Value == nil, valueBits(m.Untyped.GetValue()))
		}
		if h := m.Histogram; h != nil {
			fmt.Fprintf(&b, "histogram count=%d sum=%s", h.GetSampleCount(), valueBits(h.GetSampleSum()))
			for _, bucket := range h.Bucket {
				fmt.Fprintf(&b, " %s:%d", valueBits(bucket.GetUpperBound()), bucket.GetCumulativeCount())
			}
		}
		if m.Summary != nil {
			fmt.Fprintf(&b, "summary=%v ", m.Summary)
		}
		if m.TimestampMs != nil {
			fmt.Fprintf(&b, "timestamp=%d", m.GetTimestampMs())
		}
		out = append(out, b.String())
	}
	return out
}

// valueBits renders v by its bits, which tell -0 from 0, and a NaN as NaN: the bits of a
// NaN differ between a parse and an addition.
func valueBits(v float64) string {
	if math.IsNaN(v) {
		return "NaN"
	}
	return fmt.Sprintf("%x", math.Float64bits(v))
}

// recordParsed keeps each family's slice of series as parsed, before a merge.
func recordParsed(families map[string]*dto.MetricFamily) map[string][]*dto.Metric {
	out := make(map[string][]*dto.Metric, len(families))
	for name, family := range families {
		out[name] = family.Metric
	}
	return out
}

// requireUnwritten requires that the merge wrote into no parsed series and no parsed
// slice: each series kept by recordParsed still equals the series of a fresh parse.
func requireUnwritten(t *testing.T, recorded map[string][]*dto.Metric, body string) {
	again, err := parseBody(body)
	require.NoError(t, err)
	for name, series := range recorded {
		require.Len(t, series, len(again[name].Metric), name)
		for i, m := range series {
			require.True(t, proto.Equal(again[name].Metric[i], m), "%s: parsed series %d was written", name, i)
		}
	}
}

func readSample(t *testing.T) string {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	return string(payload)
}

// withEngines repeats each line of body that has engine="0" for n engines, with the
// engine's index in the label and added to the line's last field, which on a line with a
// timestamp is the timestamp. The line of engine 0 is kept as it is.
func withEngines(body string, n int) string {
	var b strings.Builder
	for _, line := range strings.SplitAfter(body, "\n") {
		b.WriteString(line)
		text := strings.TrimSuffix(line, "\n")
		cut := strings.LastIndexByte(text, ' ')
		if strings.HasPrefix(line, "#") || !strings.Contains(line, `engine="0"`) || cut < 0 {
			continue
		}
		last := text[cut+1:]
		v, err := strconv.ParseFloat(last, 64)
		for k := 1; k < n; k++ {
			if err == nil {
				last = strconv.FormatFloat(v+float64(k), 'f', -1, 64)
			}
			labels := strings.Replace(text[:cut+1], `engine="0"`, fmt.Sprintf(`engine="%d"`, k), 1)
			b.WriteString(labels + last + line[len(text):])
		}
	}
	return b.String()
}

// TestMergeFamilyEnginesOnEdgeCases merges every family of each body and requires the
// series of its page, and parsed series that the merge did not write into.
func TestMergeFamilyEnginesOnEdgeCases(t *testing.T) {
	for _, c := range mergeEdgeCases {
		t.Run(c.name, func(t *testing.T) {
			families, err := parseBody(c.body)
			require.NoError(t, err)
			want, err := parseBody(c.merged)
			require.NoError(t, err)
			recorded := recordParsed(families)
			require.Len(t, families, len(want))
			for name, family := range families {
				require.Contains(t, want, name)
				require.Equal(t, readSeries(want[name].Metric), readSeries(mergeFamilyEngines(name, family)), name)
			}
			requireUnwritten(t, recorded, c.body)
		})
	}
}

// meanGauges are the sample's gauges whose value across engines is their mean. Every
// other value is summed.
var meanGauges = map[string]bool{"vllm:kv_cache_usage_perc": true, "vllm:engine_sleep_state": true}

// sumOverEngines is the sum of the values withEngines gives n engines for a line of value
// v, added in engine order: engine k has v+k.
func sumOverEngines(v float64, n int) float64 {
	sum := v
	for k := 1; k < n; k++ {
		sum += v + float64(k)
	}
	return sum
}

func countOverEngines(c uint64, n int) uint64 {
	sum := c
	for k := 1; k < n; k++ {
		sum += c + uint64(k)
	}
	return sum
}

// requireMergedEngines requires of the series merged from a family of the sample made
// into n engines by withEngines what follows from the family's one-engine series, one by
// one: the same labels without engine, in the same order, no timestamp, and each value
// the sum over the n engines of the series that had the engine label, or for a mean gauge
// that sum divided by n. A series without the label is alone in the page and keeps its
// value.
func requireMergedEngines(t *testing.T, name string, oneEngine, merged []*dto.Metric, n int) {
	t.Helper()
	require.Len(t, merged, len(oneEngine), name)
	for i, m := range oneEngine {
		engines := 1
		var labels []string
		for _, l := range m.Label {
			if l.GetName() == "engine" {
				engines = n
				continue
			}
			labels = append(labels, l.GetName()+"="+l.GetValue())
		}
		got := merged[i]
		var gotLabels []string
		for _, l := range got.Label {
			gotLabels = append(gotLabels, l.GetName()+"="+l.GetValue())
		}
		series := fmt.Sprintf("%s series %d", name, i)
		require.Equal(t, labels, gotLabels, series)
		require.Nil(t, got.TimestampMs, series)
		switch {
		case m.Gauge != nil:
			require.NotNil(t, got.Gauge, series)
			want := sumOverEngines(m.Gauge.GetValue(), engines)
			if meanGauges[name] {
				want /= float64(engines)
			}
			require.Equal(t, valueBits(want), valueBits(got.Gauge.GetValue()), series)
		case m.Counter != nil:
			require.NotNil(t, got.Counter, series)
			require.Equal(t, valueBits(sumOverEngines(m.Counter.GetValue(), engines)), valueBits(got.Counter.GetValue()), series)
		case m.Untyped != nil:
			require.NotNil(t, got.Untyped, series)
			require.Equal(t, valueBits(sumOverEngines(m.Untyped.GetValue(), engines)), valueBits(got.Untyped.GetValue()), series)
		case m.Histogram != nil:
			require.NotNil(t, got.Histogram, series)
			require.Equal(t, countOverEngines(m.Histogram.GetSampleCount(), engines), got.Histogram.GetSampleCount(), series)
			require.Equal(t, valueBits(sumOverEngines(m.Histogram.GetSampleSum(), engines)), valueBits(got.Histogram.GetSampleSum()), series)
			require.Len(t, got.Histogram.Bucket, len(m.Histogram.Bucket), series)
			for j, b := range m.Histogram.Bucket {
				gotBucket := got.Histogram.Bucket[j]
				require.Equal(t, valueBits(b.GetUpperBound()), valueBits(gotBucket.GetUpperBound()), "%s bucket %d", series, j)
				require.Equal(t, countOverEngines(b.GetCumulativeCount(), engines), gotBucket.GetCumulativeCount(), "%s bucket %d", series, j)
			}
		default:
			t.Fatalf("%s: no value the merge adds", series)
		}
	}
}

func hasEngineLabel(series []*dto.Metric) bool {
	for _, m := range series {
		for _, l := range m.Label {
			if l.GetName() == "engine" {
				return true
			}
		}
	}
	return false
}

// TestMergeFamilyEnginesOnEnginePayload merges upstream's one-engine sample, and the same
// made into two and four engines, with every family. A family with the engine label is
// merged as requireMergedEngines requires; any other comes back as parsed.
func TestMergeFamilyEnginesOnEnginePayload(t *testing.T) {
	sample := readSample(t)
	oneEngine, err := parseBody(sample)
	require.NoError(t, err)
	for _, engines := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("engines=%d", engines), func(t *testing.T) {
			body := withEngines(sample, engines)
			families, err := parseBody(body)
			require.NoError(t, err)
			recorded := recordParsed(families)
			parsed, merged := 0, 0
			for name, family := range families {
				got := mergeFamilyEngines(name, family)
				parsed += len(family.Metric)
				merged += len(got)
				if hasEngineLabel(oneEngine[name].Metric) {
					requireMergedEngines(t, name, oneEngine[name].Metric, got, engines)
				} else {
					require.Equal(t, readSeries(family.Metric), readSeries(got), name)
				}
			}
			requireUnwritten(t, recorded, body)
			require.Equal(t, engines > 1, merged < parsed, "series %d parsed, %d merged", parsed, merged)
		})
	}
}

// TestMergeEngineSeriesWritesNoParsedSeries requires of mergeEngineSeries, which the
// fetch calls and which assigns each family's merged series, what requireUnwritten
// requires: on the one-engine sample, where every group is alone and shares its value,
// on four engines, and on the edge cases. A merge that writes into a parsed series can
// still give the right values, because the series it wrote into is not read again.
// On the one-engine sample it also requires that no value was copied: each merged
// series still holds its parsed series' value.
func TestMergeEngineSeriesWritesNoParsedSeries(t *testing.T) {
	sample := readSample(t)
	bodies := []string{sample, withEngines(sample, 4)}
	for _, c := range mergeEdgeCases {
		bodies = append(bodies, c.body)
	}
	for k, body := range bodies {
		families, err := parseBody(body)
		require.NoError(t, err)
		recorded := recordParsed(families)
		mergeEngineSeries(families)
		requireUnwritten(t, recorded, body)
		if k > 0 {
			continue
		}
		for name, family := range families {
			for i, m := range family.Metric {
				p := recorded[name][i]
				require.True(t, m.Gauge == p.Gauge && m.Counter == p.Counter && m.Untyped == p.Untyped &&
					m.Histogram == p.Histogram, "%s: series %d was copied", name, i)
			}
		}
	}
}

func TestSGLangDPPriorityScopesAndLegacy(t *testing.T) {
	families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:num_queue_reqs gauge
sglang:num_queue_reqs{model_name="a",dp_rank="0",priority=""} 7
sglang:num_queue_reqs{model_name="a",dp_rank="1",priority=""} 1
sglang:num_queue_reqs{model_name="a",dp_rank="0",priority="high"} 5
sglang:num_queue_reqs{model_name="a",dp_rank="1",priority="high"} 1
sglang:num_queue_reqs{model_name="b",dp_rank="0",priority=""} 2
sglang:num_queue_reqs{model_name="b",dp_rank="1",priority=""} 3
sglang:num_queue_reqs{model_name="legacy"} 4
# TYPE sglang:cache_hit_rate gauge
sglang:cache_hit_rate{model_name="a",dp_rank="0"} 0.5
sglang:cache_hit_rate{model_name="a",dp_rank="1"} 0.25
`))
	require.NoError(t, err)
	original := families["sglang:num_queue_reqs"].Metric[0]
	mergeSGLangDPSeries(families)
	values := map[string]float64{}
	for _, m := range families["sglang:num_queue_reqs"].Metric {
		model, _ := GetLabelValueForKey(m, "model_name")
		priority, _ := GetLabelValueForKey(m, "priority")
		values[model+"/"+priority] = m.Gauge.GetValue()
	}
	assert.Equal(t, map[string]float64{"a/": 8, "a/high": 6, "b/": 5, "legacy/": 4}, values)
	assert.Len(t, families["sglang:cache_hit_rate"].Metric, 2, "do not guess aggregation for other gauges")
	assert.Equal(t, 7.0, original.Gauge.GetValue(), "do not change original rank values")
	assert.Len(t, original.Label, 3)
}

// gen_throughput is reported per DP rank, and each rank generates for its own
// requests, so the pod's throughput is their sum. TP replicas of a rank are
// counted once, and the model-scoped and pod-scoped reads both see the sum.
func TestSGLangDPGenThroughputIsSummed(t *testing.T) {
	families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:gen_throughput gauge
sglang:gen_throughput{model_name="m",dp_rank="0",tp_rank="0"} 100
sglang:gen_throughput{model_name="m",dp_rank="0",tp_rank="1"} 100
sglang:gen_throughput{model_name="m",dp_rank="1",tp_rank="0"} 120
sglang:gen_throughput{model_name="m",dp_rank="2",tp_rank="0"} 80
sglang:gen_throughput{model_name="m",dp_rank="3",tp_rank="0"} 90
`))
	require.NoError(t, err)
	mergeSGLangDPSeries(families)

	ef := &EngineMetricsFetcher{}
	metric := Metrics[AvgGenerationThroughputToksPerS]
	perModel, err := ef.parseModelMetricsFromFamily(families, "sglang:gen_throughput", metric, "")
	require.NoError(t, err)
	assert.Equal(t, 390.0, perModel["m"].GetSimpleValue())
	podScoped, err := ef.parseMetricFromFamily(families, "sglang:gen_throughput", EngineNameSGLang, metric)
	require.NoError(t, err)
	assert.Equal(t, 390.0, podScoped.GetSimpleValue())
}

func TestSGLangDPUsageCapacityIsScoped(t *testing.T) {
	for _, label := range []string{"model_name", "engine_type"} {
		t.Run(label, func(t *testing.T) {
			families, err := ParseMetricsFromReader(strings.NewReader(fmt.Sprintf(`# TYPE sglang:token_usage gauge
sglang:token_usage{%s="a",dp_rank="0"} 0.9
sglang:token_usage{%s="a",dp_rank="1"} 0.1
sglang:token_usage{%s="b",dp_rank="0"} 0.9
sglang:token_usage{%s="b",dp_rank="1"} 0.1
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{%s="a",dp_rank="0"} 100
sglang:max_total_num_tokens{%s="a",dp_rank="1"} 300
sglang:max_total_num_tokens{%s="b",dp_rank="0"} 300
sglang:max_total_num_tokens{%s="b",dp_rank="1"} 100
`, label, label, label, label, label, label, label, label)))
			require.NoError(t, err)
			mergeSGLangDPSeries(families)

			usage := families["sglang:token_usage"].Metric
			require.Len(t, usage, 2)
			values := map[string]float64{}
			for _, metric := range usage {
				scope, _ := GetLabelValueForKey(metric, label)
				values[scope] = metric.Gauge.GetValue()
			}
			// Identical rank IDs and utilizations need each scope's own capacities.
			assert.InDelta(t, 0.3, values["a"], 1e-9)
			assert.InDelta(t, 0.7, values["b"], 1e-9)
		})
	}
}

func TestSGLangDPUsageWithoutCompleteCapacityIsUnchanged(t *testing.T) {
	for _, capacity := range []string{"", `sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 100`,
		`sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 100
sglang:max_total_num_tokens{model_name="m",dp_rank="1"} 0`} {
		for _, missingGauge := range []bool{false, true} {
			families, err := ParseMetricsFromReader(strings.NewReader(`# TYPE sglang:token_usage gauge
sglang:token_usage{model_name="m",dp_rank="0"} 0.9
sglang:token_usage{model_name="m",dp_rank="1"} 0.1
# TYPE sglang:max_total_num_tokens gauge
` + capacity + "\n"))
			require.NoError(t, err)
			original := families["sglang:token_usage"].Metric
			if missingGauge {
				original[0].Gauge = nil
			}
			mergeSGLangDPSeries(families)
			assert.ElementsMatch(t, original, families["sglang:token_usage"].Metric)
		}
	}
}
