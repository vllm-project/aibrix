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
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The tests in this file compare the engine merge, which copies a series' value only
// when a second series joins its group (#3818), with a copy of the code it replaced.

// referenceMergeFamilyEngines is mergeFamilyEngines at b443880f, calling the copy of
// copyWithoutEngine below. Both copies go with the last pull request of #3818.
func referenceMergeFamilyEngines(name string, family *dto.MetricFamily) []*dto.Metric {
	switch family.GetType() {
	case dto.MetricType_GAUGE, dto.MetricType_COUNTER, dto.MetricType_UNTYPED, dto.MetricType_HISTOGRAM:
	default:
		return family.Metric
	}
	hasEngine := false
	for _, m := range family.Metric {
		if engineIndex(m) >= 0 {
			hasEngine = true
			break
		}
	}
	if !hasEngine {
		return family.Metric
	}

	merged := make([]*dto.Metric, 0, len(family.Metric))
	groups := make(map[string]int, len(family.Metric))
	engines := make([]int, 0, len(family.Metric))
	for _, m := range family.Metric {
		key := labelKeyWithoutEngine(m)
		i, ok := groups[key]
		if !ok {
			groups[key] = len(merged)
			merged = append(merged, referenceCopyWithoutEngine(m))
			engines = append(engines, 1)
			continue
		}
		addSeries(merged[i], m)
		engines[i]++
	}
	if engineMeanGauges[name] {
		for i, m := range merged {
			if m.Gauge != nil && engines[i] > 1 {
				v := m.Gauge.GetValue() / float64(engines[i])
				m.Gauge.Value = &v
			}
		}
	}
	return merged
}

// referenceCopyWithoutEngine is copyWithoutEngine at b443880f.
func referenceCopyWithoutEngine(m *dto.Metric) *dto.Metric {
	out := &dto.Metric{}
	for _, l := range m.Label {
		if l.GetName() != engineLabel {
			out.Label = append(out.Label, l)
		}
	}
	if m.Gauge != nil {
		v := m.Gauge.GetValue()
		out.Gauge = &dto.Gauge{Value: &v}
	}
	if m.Counter != nil {
		v := m.Counter.GetValue()
		out.Counter = &dto.Counter{Value: &v}
	}
	if m.Untyped != nil {
		v := m.Untyped.GetValue()
		out.Untyped = &dto.Untyped{Value: &v}
	}
	if m.Histogram != nil {
		count, sum := m.Histogram.GetSampleCount(), m.Histogram.GetSampleSum()
		h := &dto.Histogram{SampleCount: &count, SampleSum: &sum}
		for _, b := range m.Histogram.Bucket {
			c, ub := b.GetCumulativeCount(), b.GetUpperBound()
			h.Bucket = append(h.Bucket, &dto.Bucket{CumulativeCount: &c, UpperBound: &ub})
		}
		out.Histogram = h
	}
	return out
}

// mergeEdgeCases are bodies the text parser accepts that the merge has to keep as
// before. They also seed the fuzz target.
var mergeEdgeCases = []struct{ name, body string }{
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
`},
	{"some series without engine", `# TYPE g gauge
g{engine="0",model="m"} 1
g{model="m"} 2
g{engine="1",model="m"} 3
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
`},
	{"groups of different sizes", `# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",m="a"} 0.5
vllm:kv_cache_usage_perc{engine="0",m="b"} 0.25
vllm:kv_cache_usage_perc{engine="1",m="b"} 0.125
vllm:kv_cache_usage_perc{engine="0",m="c"} 1
vllm:kv_cache_usage_perc{engine="1",m="c"} 0.5
vllm:kv_cache_usage_perc{engine="2",m="c"} 0.1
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
`},
	{"untyped family", `u{engine="0",m="x"} 1
u{engine="1",m="x"} 2
u{engine="1",m="x"} 3
u{engine="0",m="y"} 4
`},
	{"summary", `# TYPE s summary
s{engine="0",quantile="0.5"} 1
s{engine="0",quantile="0.9"} 2
s_sum{engine="0"} 5
s_count{engine="0"} 3
s{engine="1",quantile="0.5"} 1
s_sum{engine="1"} 6
s_count{engine="1"} 4
`},
}

func parseBody(body string) (map[string]*dto.MetricFamily, error) {
	var parser expfmt.TextParser
	return parser.TextToMetricFamilies(strings.NewReader(body))
}

// readSeries renders what the readers of a family read from its series: the labels in
// order; each value with its bits, and for a gauge, counter or untyped value whether it is
// nil, which readers test; a histogram's sum and count through getters, as their reader
// does (a lone histogram may keep a nil there); every bucket; and the timestamp.
func readSeries(series []*dto.Metric) []string {
	out := make([]string, 0, len(series))
	for _, m := range series {
		var b strings.Builder
		for _, l := range m.Label {
			fmt.Fprintf(&b, "%q=%q ", l.GetName(), l.GetValue())
		}
		if m.Gauge != nil {
			fmt.Fprintf(&b, "gauge=%t,%x ", m.Gauge.Value == nil, math.Float64bits(m.Gauge.GetValue()))
		}
		if m.Counter != nil {
			fmt.Fprintf(&b, "counter=%t,%x ", m.Counter.Value == nil, math.Float64bits(m.Counter.GetValue()))
		}
		if m.Untyped != nil {
			fmt.Fprintf(&b, "untyped=%t,%x ", m.Untyped.Value == nil, math.Float64bits(m.Untyped.GetValue()))
		}
		if h := m.Histogram; h != nil {
			fmt.Fprintf(&b, "histogram count=%d sum=%x", h.GetSampleCount(), math.Float64bits(h.GetSampleSum()))
			for _, bucket := range h.Bucket {
				fmt.Fprintf(&b, " %x:%d", math.Float64bits(bucket.GetUpperBound()), bucket.GetCumulativeCount())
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

// requireSameMergeAsReference merges every family of body with both functions, each on
// a parse of its own, and requires the same series, values and timestamps, and parsed
// series that the merge did not write into.
func requireSameMergeAsReference(t *testing.T, body string) {
	got, err := parseBody(body)
	require.NoError(t, err)
	want, _ := parseBody(body)
	recorded := recordParsed(got)
	for name, family := range got {
		expected := want[name].Metric
		if name != HTTPRequestTotal {
			expected = referenceMergeFamilyEngines(name, want[name])
		}
		require.Equal(t, readSeries(expected), readSeries(mergeFamilyEngines(name, family)), name)
	}
	requireUnwritten(t, recorded, body)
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

func TestMergeFamilyEnginesMatchesReferenceOnEdgeCases(t *testing.T) {
	for _, c := range mergeEdgeCases {
		t.Run(c.name, func(t *testing.T) { requireSameMergeAsReference(t, c.body) })
	}
}

// TestMergeFamilyEnginesMatchesReferenceOnEnginePayload merges upstream's one-engine
// sample, and the same made into two and four engines, with every family.
func TestMergeFamilyEnginesMatchesReferenceOnEnginePayload(t *testing.T) {
	sample := readSample(t)
	for _, engines := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("engines=%d", engines), func(t *testing.T) {
			body := withEngines(sample, engines)
			requireSameMergeAsReference(t, body)
			families, err := parseBody(body)
			require.NoError(t, err)
			parsed, merged := 0, 0
			for name, family := range families {
				parsed += len(family.Metric)
				merged += len(mergeFamilyEngines(name, family))
			}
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

// TestMergeFamilyEnginesAllocations counts the allocations of one merge of every family
// of the sample: fewer than the reference for one engine, and not more for four.
func TestMergeFamilyEnginesAllocations(t *testing.T) {
	sample := readSample(t)
	for _, engines := range []int{1, 4} {
		families, err := parseBody(withEngines(sample, engines))
		require.NoError(t, err)
		count := func(merge func(string, *dto.MetricFamily) []*dto.Metric) float64 {
			return testing.AllocsPerRun(50, func() {
				for name, family := range families {
					merge(name, family)
				}
			})
		}
		got, want := count(mergeFamilyEngines), count(referenceMergeFamilyEngines)
		t.Logf("engines=%d: %v allocations, reference %v", engines, got, want)
		if engines == 1 {
			require.Less(t, got, want)
		} else {
			// Go gives each map a random hash seed, and the overflow buckets a map
			// allocates depend on it. addSeries builds a map per histogram it adds, so
			// with four engines both counts vary by a few either way. With one engine
			// nothing is added, and that count is stable and compared strictly.
			require.LessOrEqual(t, got, want+16)
		}
	}
}

func FuzzMergeFamilyEnginesMatchesReference(f *testing.F) {
	f.Add("# TYPE http_requests_total counter\nhttp_requests_total{engine=\"0\"} 10\n", uint8(1))
	for _, c := range mergeEdgeCases {
		f.Add(c.body, uint8(0))
		f.Add(c.body, uint8(2))
	}
	f.Fuzz(func(t *testing.T, body string, engines uint8) {
		body = withEngines(body, int(engines%4)+1)
		if _, err := parseBody(body); err != nil {
			return
		}
		requireSameMergeAsReference(t, body)
	})
}
