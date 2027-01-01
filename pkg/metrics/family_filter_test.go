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
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// vllmMetricsTestdata is a vLLM v1 /metrics response (one engine, LoRA enabled), rendered by
// prometheus_client from vLLM's metric definitions plus its process, GC and HTTP series.
const vllmMetricsTestdata = "testdata/vllm_metrics.txt"

// parseBothWays parses text with the full parser and with the line filter.
func parseBothWays(text string, keep map[string]struct{}) (kept []byte, full, filtered map[string]*dto.MetricFamily, fullErr, filteredErr error) {
	var fullParser, filteredParser expfmt.TextParser
	full, fullErr = fullParser.TextToMetricFamilies(strings.NewReader(text))
	filter := familyLineFilter{keepFamilies: keep, seen: map[string]familyState{}}
	kept = filter.apply([]byte(text))
	filtered, filteredErr = filteredParser.TextToMetricFamilies(bytes.NewReader(kept))
	return kept, full, filtered, fullErr, filteredErr
}

func requireSameFamilies(t *testing.T, full, filtered map[string]*dto.MetricFamily, keep map[string]struct{}, msg string) {
	t.Helper()
	for name := range keep {
		require.Equal(t, full[name] != nil, filtered[name] != nil, "%s: presence of %s", msg, name)
		require.True(t, proto.Equal(full[name], filtered[name]), "%s: family %s", msg, name)
	}
	for name, family := range filtered {
		require.True(t, proto.Equal(full[name], family), "%s: unexpected family %s", msg, name)
	}
}

func TestParseFamiliesMatchesFullParseOnEnginePayloads(t *testing.T) {
	vllm, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	sglangDP := `# HELP sglang:num_running_reqs The number of running requests.
# TYPE sglang:num_running_reqs gauge
sglang:num_running_reqs{model_name="m",dp_rank="0"} 3
sglang:num_running_reqs{model_name="m",dp_rank="1"} 5
# TYPE sglang:token_usage gauge
sglang:token_usage{model_name="m",dp_rank="0"} 0.5
sglang:token_usage{model_name="m",dp_rank="1"} 0.25
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 1000
sglang:max_total_num_tokens{model_name="m",dp_rank="1"} 3000
# TYPE sglang:cache_hit_rate gauge
sglang:cache_hit_rate{model_name="m",dp_rank="0"} 0.5
`
	ef := NewEngineMetricsFetcher()
	for _, tc := range []struct {
		name, engine, text string
		metricNames        []string
	}{
		{"vllm", EngineNameVLLM, string(vllm), ef.getAvailableMetricsForEngine(EngineNameVLLM)},
		{"vllm routing subset", EngineNameVLLM, string(vllm),
			[]string{NumRequestsRunning, KVCacheUsagePerc, TimeToFirstTokenSeconds, MaxLora, KVCacheBlockSize}},
		{"sglang dp attention", EngineNameSGLang, sglangDP, []string{NumRequestsRunning, KVCacheUsagePerc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := setupMockServer(tc.text, 200, 0)
			defer server.Close()
			keep := rawFamiliesToParse(tc.metricNames, tc.engine, true)
			full, err := ef.fetchMetricsFromURL(context.Background(), server.URL, "", nil)
			require.NoError(t, err)
			filtered, err := ef.fetchMetricsFromURL(context.Background(), server.URL, "", keep)
			require.NoError(t, err)
			requireSameFamilies(t, full, filtered, keep, tc.name)
			assert.Less(t, len(filtered), len(full), "families outside the read set are skipped")
		})
	}
}

func TestParseFamiliesKeepsUndeclaredAndMalformedLines(t *testing.T) {
	keep := map[string]struct{}{"vllm:num_requests_running": {}}
	for _, text := range []string{
		"OK\n",
		"invalid metrics format\n",
		"<html>error</html>\n",
		"# HELP OK\nOK\n",
		"# TYPE other\nother{x=\"1\" 1\n",
		"# HELP other{ x\n",
		"# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 1",
	} {
		_, _, _, fullErr, filteredErr := parseBothWays(text, keep)
		require.Error(t, fullErr, "%q", text)
		require.Equal(t, fullErr, filteredErr, "%q", text)
	}

	// A malformed series of a declared family that is not read no longer fails the scrape.
	text := "# TYPE other gauge\nother{x=\"1\" 1\n# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 2\n"
	_, _, filtered, fullErr, filteredErr := parseBothWays(text, keep)
	require.Error(t, fullErr)
	require.NoError(t, filteredErr)
	assert.Equal(t, 2.0, filtered["vllm:num_requests_running"].Metric[0].GetGauge().GetValue())
}

// TestParseFamiliesMatchesFullParseOnRandomText compares the filter with the full
// parser on generated text, including suffix collisions, TYPE quirks and syntax errors.
func TestParseFamiliesMatchesFullParseOnRandomText(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	names := []string{"a", "a_sum", "a_count", "a_bucket", "a_total", "b", "b_sum", "b_bucket", "c_count",
		"c", "vllm:x", "vllm:x_bucket", "vllm:x_created", "_sum", "x_count_sum"}
	types := []string{"counter", "gauge", "histogram", "summary", "untyped", "Gauge", "HISTOGRAM", "Summary",
		"Histogram", `summ\ary`, "gauge ", "bogus", ""}
	pick := func(items []string) string { return items[rng.Intn(len(items))] }
	sample := func(name string) string {
		var labels []string
		if rng.Intn(2) == 0 {
			labels = append(labels, fmt.Sprintf(`model_name="m%d"`, rng.Intn(2)))
		}
		switch rng.Intn(4) {
		case 0:
			labels = append(labels, `le="`+pick([]string{"0.5", "1", "+Inf"})+`"`)
		case 1:
			labels = append(labels, `quantile="`+pick([]string{"0.5", "0.9"})+`"`)
		}
		value := pick([]string{"1", "2.5", "0", "NaN", "+Inf", "17"})
		if len(labels) == 0 {
			return name + " " + value
		}
		return name + "{" + strings.Join(labels, ",") + "} " + value
	}
	line := func() string {
		switch r := rng.Intn(100); {
		case r < 12:
			return "# TYPE " + pick(names) + " " + pick(types)
		case r < 20:
			return "# HELP " + pick(names) + " some \\\\ help \\n text"
		case r < 70:
			return pick([]string{"", " ", "\t"}) + sample(pick(names))
		case r < 74:
			return pick([]string{"", "#", "# a comment", "# HELP", "# TYPE a", "# TYPE  a\tgauge", "  # HELP b x"})
		case r < 77:
			return pick([]string{"{bad} 1", "1abc 2", "a{x=\"1\" 1", "# HELP a{ x", "a 1 2 3", "a\r"})
		default:
			// A well-formed histogram or summary series.
			base := pick([]string{"a", "b", "c", "vllm:x"})
			if rng.Intn(2) == 0 {
				return base + `_bucket{le="1"} 3` + "\n" + base + "_sum 4\n" + base + "_count 3"
			}
			return base + `{quantile="0.5"} 1` + "\n" + base + "_sum 4\n" + base + "_count 3"
		}
	}

	var succeeded, filteredOnly int
	for i := 0; i < 5000; i++ {
		lines := make([]string, 1+rng.Intn(30))
		for j := range lines {
			lines[j] = line()
		}
		text := strings.Join(lines, "\n")
		if rng.Intn(10) != 0 {
			text += "\n"
		}
		keep := map[string]struct{}{}
		for _, name := range names {
			if rng.Intn(3) == 0 {
				keep[name] = struct{}{}
			}
		}
		kept, full, filtered, fullErr, filteredErr := parseBothWays(text, keep)
		msg := fmt.Sprintf("case %d: %q keep=%v", i, text, keep)
		if fullErr == nil {
			require.NoError(t, filteredErr, msg)
			requireSameFamilies(t, full, filtered, keep, msg)
			succeeded++
			continue
		}
		var parseErr expfmt.ParseError
		require.True(t, errors.As(fullErr, &parseErr), msg)
		keptLines := strings.Split(string(kept), "\n")
		if !strings.HasSuffix(text, "\n") && parseErr.Line == len(keptLines) {
			// An unterminated last line is passed through and fails both parses.
			require.Error(t, filteredErr, msg)
			continue
		}
		if parseErr.Line <= len(keptLines) && keptLines[parseErr.Line-1] != "" {
			// The line that fails the full parse reaches the parser and fails it the same way.
			require.Equal(t, fullErr, filteredErr, msg)
			continue
		}
		if filteredErr == nil {
			filteredOnly++
		}
	}
	t.Logf("full parse succeeded in %d cases; %d failed only on skipped lines", succeeded, filteredOnly)
	require.Greater(t, succeeded, 500)
}

// Keep the declared legacy family through the filtered gateway scrape, including
// when it becomes an alias. The malformed unread family ensures this exercises
// filtering rather than silently falling back to the full parser.
func TestFetchAllTypedMetricsKeepsLegacySGLangPrefillFamily(t *testing.T) {
	const text = `# HELP sglang:num_prefill_prealloc_queue_reqs Number of prefill queue requests.
# TYPE sglang:num_prefill_prealloc_queue_reqs gauge
sglang:num_prefill_prealloc_queue_reqs{model_name="m"} 7
# TYPE unrelated gauge
unrelated not-a-number
`
	_, err := ParseMetricsFromReader(strings.NewReader(text))
	require.Error(t, err, "the unread family must fail the full parser")

	server := setupMockServer(text, 200, 0)
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	result, err := NewEngineMetricsFetcher().FetchAllTypedMetrics(
		context.Background(), endpoint, EngineNameSGLang, "pod", []string{NumPrefillPreallocQueueReqs})
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	value, ok := result.ModelMetrics["m/"+NumPrefillPreallocQueueReqs]
	require.True(t, ok, "the filtered scrape must retain the legacy metric family")
	assert.Equal(t, 7.0, value.GetSimpleValue())
}

// The families of the vLLM sample whose values change while an engine generates, and those
// that change when a request ends. The third pattern changes every family that is read.
var (
	generatingFamilies = []string{
		"vllm:generation_tokens_total", "vllm:inter_token_latency_seconds", "vllm:iteration_tokens_total",
	}
	requestEndFamilies = append([]string{
		"http_request_duration_highr_seconds", "http_request_duration_seconds",
		"vllm:e2e_request_latency_seconds", "vllm:kv_cache_usage_perc", "vllm:num_requests_running",
		"vllm:request_decode_time_seconds", "vllm:request_generation_tokens",
		"vllm:request_inference_time_seconds", "vllm:request_prefill_time_seconds",
		"vllm:request_prompt_tokens", "vllm:request_queue_time_seconds",
		"vllm:request_time_per_output_token_seconds",
	}, generatingFamilies...)
)

// twoEngines is a vLLM text of two engines, whose series the engine merge adds up.
const twoEngines = `# HELP vllm:num_requests_running Number of requests in model execution batches.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="m"} 2
vllm:num_requests_running{engine="1",model_name="m"} 3
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="m"} 0.5
vllm:kv_cache_usage_perc{engine="1",model_name="m"} 0.25
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{engine="0",model_name="m"} 100
vllm:generation_tokens_total{engine="1",model_name="m"} 50
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{engine="0",le="0.1",model_name="m"} 1
vllm:time_to_first_token_seconds_bucket{engine="0",le="+Inf",model_name="m"} 2
vllm:time_to_first_token_seconds_sum{engine="0",model_name="m"} 0.3
vllm:time_to_first_token_seconds_count{engine="0",model_name="m"} 2
vllm:time_to_first_token_seconds_bucket{engine="1",le="0.1",model_name="m"} 0
vllm:time_to_first_token_seconds_bucket{engine="1",le="+Inf",model_name="m"} 1
vllm:time_to_first_token_seconds_sum{engine="1",model_name="m"} 0.2
vllm:time_to_first_token_seconds_count{engine="1",model_name="m"} 1
`

func keptScrapeOf(cache *ScrapeCache) keptScrape {
	if kept := cache.last.Load(); kept != nil {
		return *kept
	}
	return nil
}

func sortedNames[V any](families map[string]V) []string {
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// reusedFamilies returns the families of after that are before's entries, not new parses.
func reusedFamilies(before, after keptScrape) []string {
	var reused []string
	for name, k := range after {
		if b, ok := before[name]; ok && &b.lines[0] == &k.lines[0] && b.family == k.family {
			reused = append(reused, name)
		}
	}
	sort.Strings(reused)
	return reused
}

func readSet(names ...string) map[string]struct{} {
	read := make(map[string]struct{}, len(names))
	for _, name := range names {
		read[name] = struct{}{}
	}
	return read
}

func requireEqualFamilies(t *testing.T, want, got map[string]*dto.MetricFamily, msg string) {
	t.Helper()
	require.Equal(t, sortedNames(want), sortedNames(got), msg)
	for name, family := range want {
		require.True(t, proto.Equal(family, got[name]), "%s: family %s", msg, name)
	}
}

// parseAsWithoutCache parses text through cache and requires the result of the parse
// without a cache: the same families, or the same error.
func parseAsWithoutCache(t *testing.T, cache *ScrapeCache, text string, read map[string]struct{}, msg string) (map[string]*dto.MetricFamily, error) {
	t.Helper()
	want, wantErr := parseFamilies(strings.NewReader(text), read, nil)
	got, err := parseFamilies(strings.NewReader(text), read, cache)
	if wantErr != nil {
		require.EqualError(t, err, wantErr.Error(), msg)
		require.Nil(t, got, msg)
		return nil, err
	}
	require.NoError(t, err, msg)
	requireEqualFamilies(t, want, got, msg)
	return got, nil
}

// requireKeptAsParsed requires each kept family to equal a new parse of its kept lines,
// so that nothing has written into a kept family or its series.
func requireKeptAsParsed(t *testing.T, cache *ScrapeCache, msg string) {
	t.Helper()
	for name, k := range keptScrapeOf(cache) {
		var parser expfmt.TextParser
		parsed, err := parser.TextToMetricFamilies(bytes.NewReader(k.lines))
		require.NoError(t, err, "%s: kept lines of %s", msg, name)
		require.Equal(t, []string{name}, sortedNames(parsed), "%s: kept lines of %s", msg, name)
		require.True(t, proto.Equal(parsed[name], k.family), "%s: kept family %s", msg, name)
	}
}

func TestParseFamiliesWithCache(t *testing.T) {
	const (
		a        = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\n"
		aValue   = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 3\n"
		aHelp    = "# HELP a The A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\n"
		aMore    = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\na{x=\"3\"} 3\n"
		aFewer   = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\n"
		b        = "# TYPE b_total counter\nb_total 5\n"
		bValue   = "# TYPE b_total counter\nb_total 6\n"
		bBad     = "# TYPE b_total counter\nb_total{x=\"1\" 5\n"
		c        = "# TYPE c histogram\nc_bucket{le=\"1\"} 1\nc_bucket{le=\"+Inf\"} 2\nc_sum 3\nc_count 2\n"
		split    = "# TYPE a gauge\na{x=\"1\"} 1\n" + b + "a{x=\"2\"} 2\n" + c
		splitNew = "# TYPE a gauge\na{x=\"1\"} 1\n" + b + "a{x=\"2\"} 4\n" + c
		empty    = "# HELP e E.\n# TYPE e gauge\n"
		eSeries  = empty + "e 1\n"
		eBad     = "# HELP e E.\n# TYPE e bogus\n"
		sample   = "s 1\n"
	)
	all := []string{"a", "b_total", "c"}
	type step struct {
		text string
		// read replaces the row's read set for this step.
		read []string
		// reused are the families taken from the kept scrape; kept are those kept afterwards.
		reused, kept []string
		// same is set when the kept scrape stays the object it was: every family it holds is
		// unchanged, and no other read family has series.
		same bool
		// errLine is the line a failed parse names, which is the line without a cache too.
		errLine int
	}
	for _, tc := range []struct {
		name  string
		read  []string
		steps []step
	}{
		{"first scrape", all, []step{{text: a + b + c, kept: all}}},
		{"nothing changed", all, []step{
			{text: a + b + c, kept: all},
			{text: a + b + c, reused: all, kept: all, same: true},
		}},
		{"one family changed", all, []step{
			{text: a + b + c, kept: all},
			{text: aValue + b + c, reused: []string{"b_total", "c"}, kept: all},
			{text: aValue + bValue + c, reused: []string{"a", "c"}, kept: all},
		}},
		{"HELP changed", all, []step{
			{text: a + b + c, kept: all},
			{text: aHelp + b + c, reused: []string{"b_total", "c"}, kept: all},
		}},
		{"a series added, then one dropped", all, []step{
			{text: a + b + c, kept: all},
			{text: aMore + b + c, reused: []string{"b_total", "c"}, kept: all},
			{text: a + b + c, reused: []string{"b_total", "c"}, kept: all},
			{text: aFewer + b + c, reused: []string{"b_total", "c"}, kept: all},
		}},
		{"families in another order", all, []step{
			{text: a + b + c, kept: all},
			{text: c + a + b, reused: all, kept: all, same: true},
		}},
		{"a family gone and back", all, []step{
			{text: a + b + c, kept: all},
			{text: a + c, reused: []string{"a", "c"}, kept: []string{"a", "c"}},
			{text: a + b + c, reused: []string{"a", "c"}, kept: all},
		}},
		{"a family in two blocks, changed in the second", all, []step{
			{text: split, kept: all},
			{text: split, reused: all, kept: all, same: true},
			{text: splitNew, reused: []string{"b_total", "c"}, kept: all},
			{text: a + b + c, reused: []string{"b_total", "c"}, kept: all},
		}},
		{"a family declared without series", []string{"a", "b_total", "e"}, []step{
			{text: a + empty + b, kept: []string{"a", "b_total"}},
			{text: a + empty + b, reused: []string{"a", "b_total"}, kept: []string{"a", "b_total"}, same: true},
		}},
		{"a family declared without series beside a kept one", []string{"a", "e"}, []step{
			{text: a, kept: []string{"a"}},
			{text: a + empty, reused: []string{"a"}, kept: []string{"a"}, same: true},
			{text: a + empty, reused: []string{"a"}, kept: []string{"a"}, same: true},
			// The declaration is parsed at each scrape, so one that does not parse fails it.
			{text: a + eBad, errLine: 6},
			{text: a + empty, reused: []string{"a"}, kept: []string{"a"}, same: true},
			{text: a + eSeries, reused: []string{"a"}, kept: []string{"a", "e"}},
			{text: a + empty, reused: []string{"a"}, kept: []string{"a"}},
			{text: a + empty, reused: []string{"a"}, kept: []string{"a"}, same: true},
			{text: aValue + empty, kept: []string{"a"}},
			{text: aValue + eSeries, reused: []string{"a"}, kept: []string{"a", "e"}},
			{text: aValue, reused: []string{"a"}, kept: []string{"a"}},
		}},
		{"only a family declared without series", []string{"a", "e"}, []step{
			{text: empty, kept: []string{}, same: true},
			{text: empty, kept: []string{}, same: true},
		}},
		{"a family that starts with a sample", []string{"a", "s"}, []step{
			{text: sample + a, kept: []string{"a"}},
			{text: sample + a, reused: []string{"a"}, kept: []string{"a"}, same: true},
		}},
		{"a malformed line in a changed family, then a good scrape", all, []step{
			{text: a + b + c, kept: all},
			{text: a + bBad + c, errLine: 6},
			{text: a + "{bad} 1\n" + b + c, errLine: 5},
			{text: a + bValue + c, reused: []string{"a", "c"}, kept: all},
		}},
		{"an unterminated last line", all, []step{
			{text: a + b + c, kept: all},
			{text: strings.TrimSuffix(a+b+c, "\n"), errLine: 11},
			// Without a cache the parser reports a second HELP line of a, not the end of input.
			{text: a + b + c + "# HELP a A.", errLine: 12},
			{text: a + b + c + " \t", reused: all, kept: all, same: true},
		}},
		{"a read set that changes", nil, []step{
			{text: a + b + c, read: []string{"a", "b_total"}, kept: []string{"a", "b_total"}},
			{text: a + b + c, read: []string{"b_total", "c"}, reused: []string{"b_total"}, kept: []string{"b_total", "c"}},
			{text: a + b + c, read: []string{"a", "b_total"}, reused: []string{"b_total"}, kept: []string{"a", "b_total"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cache ScrapeCache
			for i, s := range tc.steps {
				msg := fmt.Sprintf("step %d", i)
				read := tc.read
				if s.read != nil {
					read = s.read
				}
				before := cache.last.Load()
				got, err := parseAsWithoutCache(t, &cache, s.text, readSet(read...), msg)
				if s.errLine > 0 {
					require.ErrorContains(t, err, fmt.Sprintf("line %d:", s.errLine), msg)
					require.Same(t, before, cache.last.Load(), "%s: a failed parse keeps the kept scrape", msg)
					continue
				}
				require.NoError(t, err, msg)
				after := keptScrapeOf(&cache)
				var last keptScrape
				if before != nil {
					last = *before
				}
				assert.Equal(t, s.reused, reusedFamilies(last, after), "%s: reused", msg)
				assert.Equal(t, s.kept, sortedNames(after), "%s: kept", msg)
				require.Equal(t, s.same, before == cache.last.Load(), "%s: the kept scrape is the object it was", msg)
				for _, name := range s.reused {
					// A new family object over the kept series, so the merges cannot reach the kept one.
					require.NotSame(t, after[name].family, got[name], msg)
					require.Same(t, after[name].family.Metric[0], got[name].Metric[0], msg)
				}
				requireKeptAsParsed(t, &cache, msg)
			}
		})
	}
}

// gaugeOfSize returns a gauge family named name whose lines take exactly size bytes. Each series
// has labels, which end with a comma unless empty, and a label of its own.
func gaugeOfSize(name, labels string, size int) string {
	typ := "# TYPE " + name + " gauge\n"
	help := "# HELP " + name + " \n"
	var series strings.Builder
	for i := 0; ; i++ {
		line := fmt.Sprintf("%s{%si=\"%07d\"} 1\n", name, labels, i)
		if len(help)+len(typ)+series.Len()+len(line) >= size {
			break
		}
		series.WriteString(line)
	}
	pad := strings.Repeat("x", size-len(help)-len(typ)-series.Len())
	return "# HELP " + name + " " + pad + "\n" + typ + series.String()
}

// A scrape whose read lines take more than maxKeptScrapeLines bytes is parsed as without a cache,
// and the cache keeps nothing of it or of the scrape before.
func TestParseFamiliesWithCacheOverTheBound(t *testing.T) {
	const (
		a = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\n"
		b = "# TYPE b_total counter\nb_total 5\n"
		c = "# TYPE c histogram\nc_bucket{le=\"1\"} 1\nc_bucket{le=\"+Inf\"} 2\nc_sum 3\nc_count 2\n"
	)
	small, all := a+b+c, []string{"a", "b_total", "c"}
	// A label long enough that the bound on the lines holds no more than maxKeptScrapeSeries
	// series, so that only the bound on the lines decides at its edge.
	long := `pad="` + strings.Repeat("x", maxKeptScrapeLines/maxKeptScrapeSeries) + `",`
	atBound := gaugeOfSize("big", long, maxKeptScrapeLines)
	over := gaugeOfSize("big", long, maxKeptScrapeLines+1)
	require.Len(t, atBound, maxKeptScrapeLines)
	require.Len(t, over, maxKeptScrapeLines+1)
	for _, text := range []string{atBound, over} {
		var parser expfmt.TextParser
		parsed, err := parser.TextToMetricFamilies(strings.NewReader(text))
		require.NoError(t, err)
		require.LessOrEqual(t, len(parsed["big"].Metric), maxKeptScrapeSeries)
	}
	// A family that is not read, which the bound does not count.
	unread := gaugeOfSize("u", "", 1024)
	read := readSet("a", "b_total", "c", "big")
	var cache ScrapeCache
	for i, s := range []struct {
		text         string
		reused, kept []string
		failed       bool
	}{
		{text: small, kept: all},
		// A failed parse keeps the kept scrape, over the bound too.
		{text: small + over + "big{\n", failed: true},
		{text: strings.TrimSuffix(small+over, "\n"), failed: true},
		{text: small + over},
		{text: small, kept: all},
		{text: small, reused: all, kept: all},
		// The read lines are those of big alone: at the bound and one byte over it.
		{text: atBound + unread, kept: []string{"big"}},
		{text: over},
		{text: atBound, kept: []string{"big"}},
		{text: atBound, reused: []string{"big"}, kept: []string{"big"}},
	} {
		msg := fmt.Sprintf("step %d", i)
		before := cache.last.Load()
		got, err := parseAsWithoutCache(t, &cache, s.text, read, msg)
		if s.failed {
			require.Error(t, err, msg)
			require.Same(t, before, cache.last.Load(), "%s: a failed parse keeps the kept scrape", msg)
			continue
		}
		require.NoError(t, err, msg)
		var last keptScrape
		if before != nil {
			last = *before
		}
		after := keptScrapeOf(&cache)
		require.Equal(t, s.reused, reusedFamilies(last, after), "%s: reused", msg)
		require.ElementsMatch(t, s.kept, sortedNames(after), "%s: kept", msg)
		require.Equal(t, s.kept != nil, cache.HasKeptScrape(), msg)
		// A family is answered from the kept parse only if it is reused.
		for name, family := range got {
			if k, ok := last[name]; ok {
				_, reused := readSet(s.reused...)[name]
				require.Equal(t, reused, k.family.Metric[0] == family.Metric[0], "%s: family %s", msg, name)
			}
		}
		requireKeptAsParsed(t, &cache, msg)
	}
}

// requestCounters returns a counter family named name with n series of three labels each: a
// handler of its own, method GET and status 200, and the value 1.
func requestCounters(name string, n int) string {
	var b strings.Builder
	b.WriteString("# TYPE " + name + " counter\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s{handler=\"/route/%d\",method=\"GET\",status=\"200\"} 1\n", name, i)
	}
	return b.String()
}

// closingReader closes cache when it is first read: a scrape that has loaded the kept scrape
// then finds the cache closed.
type closingReader struct {
	io.Reader
	cache *ScrapeCache
	once  sync.Once
}

func (r *closingReader) Read(p []byte) (int, error) {
	r.once.Do(r.cache.Close)
	return r.Reader.Read(p)
}

// A scrape whose read families would keep more than maxKeptScrapeSeries series returns what the
// parse without a cache returns, and the cache keeps nothing of it or of the scrape before. A
// family that is not kept counts nothing, and a histogram is one series.
func TestParseFamiliesWithCacheOverTheSeriesLimit(t *testing.T) {
	const (
		a      = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\n"
		c      = "# TYPE c histogram\nc_bucket{le=\"1\"} 1\nc_bucket{le=\"+Inf\"} 2\nc_sum 3\nc_count 2\n"
		empty  = "# HELP e E.\n# TYPE e gauge\n"
		sample = "s 1\n"
	)
	// a has two series and c one; s starts with a sample, e has no series and u is not read.
	others := sample + a + empty + c + requestCounters("u", 8)
	atLimit := others + requestCounters("r", maxKeptScrapeSeries-3)
	overLimit := others + requestCounters("r", maxKeptScrapeSeries-2)
	read := readSet("a", "c", "e", "r", "s")
	// Far under the bound on the lines, so that only the limit on the series decides.
	for _, text := range []string{overLimit, requestCounters("r", maxKeptScrapeSeries+1)} {
		require.Less(t, len(text), maxKeptScrapeLines/2)
	}
	seriesOf := func(families map[string]*dto.MetricFamily, names ...string) int {
		n := 0
		for _, name := range names {
			if family := families[name]; family != nil {
				n += len(family.Metric)
			}
		}
		return n
	}
	var cache ScrapeCache
	for i, s := range []struct {
		text         string
		reused, kept []string
		same         bool
		// series are those of a, c and r in the scrape.
		series int
	}{
		{text: a, kept: []string{"a"}, series: 2},
		{text: atLimit, reused: []string{"a"}, kept: []string{"a", "c", "r"}, series: maxKeptScrapeSeries},
		{text: atLimit, reused: []string{"a", "c", "r"}, kept: []string{"a", "c", "r"}, same: true, series: maxKeptScrapeSeries},
		// a and c are unchanged and r has grown: nothing is kept, and a and c are still returned.
		{text: overLimit, series: maxKeptScrapeSeries + 1},
		{text: a, kept: []string{"a"}, series: 2},
		{text: requestCounters("r", maxKeptScrapeSeries+1), series: maxKeptScrapeSeries + 1},
		{text: requestCounters("r", maxKeptScrapeSeries), kept: []string{"r"}, series: maxKeptScrapeSeries},
		{text: requestCounters("r", maxKeptScrapeSeries), reused: []string{"r"}, kept: []string{"r"}, same: true, series: maxKeptScrapeSeries},
	} {
		msg := fmt.Sprintf("step %d", i)
		before := cache.last.Load()
		got, err := parseAsWithoutCache(t, &cache, s.text, read, msg)
		require.NoError(t, err, msg)
		require.Equal(t, s.series, seriesOf(got, "a", "c", "r"), msg)
		var last keptScrape
		if before != nil {
			last = *before
		}
		after := keptScrapeOf(&cache)
		require.Equal(t, s.reused, reusedFamilies(last, after), "%s: reused", msg)
		require.ElementsMatch(t, s.kept, sortedNames(after), "%s: kept", msg)
		require.Equal(t, s.same, before == cache.last.Load(), "%s: the kept scrape is the object it was", msg)
		if s.kept == nil {
			require.Nil(t, cache.last.Load(), "%s: what was kept is released", msg)
		} else {
			kept := map[string]*dto.MetricFamily{}
			for name, k := range after {
				kept[name] = k.family
			}
			require.Equal(t, s.series, seriesOf(kept, "a", "c", "r"), msg)
		}
		requireKeptAsParsed(t, &cache, msg)
	}

	// A cache closed while a scrape over the limit reads its response stays closed.
	var closed ScrapeCache
	_, err := parseFamilies(strings.NewReader(a), read, &closed)
	require.NoError(t, err)
	require.True(t, closed.HasKeptScrape())
	want, err := parseFamilies(strings.NewReader(overLimit), read, nil)
	require.NoError(t, err)
	got, err := parseFamilies(&closingReader{Reader: strings.NewReader(overLimit), cache: &closed}, read, &closed)
	require.NoError(t, err)
	requireEqualFamilies(t, want, got, "the scrape in flight")
	require.Same(t, closedScrape, closed.last.Load(), "after the scrape in flight")
	_, err = parseAsWithoutCache(t, &closed, a, read, "a later scrape")
	require.NoError(t, err)
	require.False(t, closed.HasKeptScrape(), "after a later scrape")
}

// An engine without requests declares two read families without series beside a gauge: the kept
// scrape stays the object it is at each scrape.
func TestParseFamiliesWithCacheOfAnIdleEngine(t *testing.T) {
	const text = "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"m\"} 0\n" +
		"# TYPE http_requests_total counter\n# TYPE http_request_duration_seconds histogram\n"
	read := readSet("vllm:num_requests_running", "http_requests_total", "http_request_duration_seconds")
	var cache ScrapeCache
	for i := 0; i < 3; i++ {
		_, err := parseAsWithoutCache(t, &cache, text, read, fmt.Sprintf("warm-up %d", i))
		require.NoError(t, err)
	}
	kept := cache.last.Load()
	require.Equal(t, []string{"vllm:num_requests_running"}, sortedNames(keptScrapeOf(&cache)))
	for i := 0; i < 100; i++ {
		msg := fmt.Sprintf("scrape %d", i)
		_, err := parseAsWithoutCache(t, &cache, text, read, msg)
		require.NoError(t, err, msg)
		require.Same(t, kept, cache.last.Load(), msg)
	}
	requireKeptAsParsed(t, &cache, "after the scrapes")
}

// addToFamilies adds k to every value of the families' series in a text where each family's
// samples follow its TYPE line, as in the vLLM sample. A histogram stays a valid one.
func addToFamilies(text string, families []string, k float64) string {
	change := readSet(families...)
	var out strings.Builder
	current := ""
	for _, line := range strings.SplitAfter(text, "\n") {
		if fields := strings.Fields(line); len(fields) >= 3 && fields[0] == "#" && fields[1] == "TYPE" {
			current = fields[2]
		} else if _, ok := change[current]; ok && line != "" && line[0] != '#' {
			name := line[:strings.IndexAny(line, "{ ")]
			space := strings.LastIndexByte(line, ' ')
			value, err := strconv.ParseFloat(strings.TrimSpace(line[space+1:]), 64)
			if err == nil && (name == current || name == current+"_bucket" || name == current+"_sum" || name == current+"_count") {
				line = line[:space+1] + strconv.FormatFloat(value+k, 'g', -1, 64) + "\n"
			}
		}
		out.WriteString(line)
	}
	return out.String()
}

func TestParseFamiliesWithCacheOnVLLMSample(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	vllm := string(payload)
	read := rawFamiliesToParse(NewEngineMetricsFetcher().getAvailableMetricsForEngine(EngineNameVLLM), EngineNameVLLM, true)
	for _, tc := range []struct {
		name     string
		families []string
	}{
		{"generating", generatingFamilies},
		{"request end", requestEndFamilies},
		{"all", sortedNames(read)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cache ScrapeCache
			for k := 0; k < 4; k++ {
				msg := fmt.Sprintf("step %d", k)
				before := keptScrapeOf(&cache)
				_, err := parseAsWithoutCache(t, &cache, addToFamilies(vllm, tc.families, float64(k)), read, msg)
				require.NoError(t, err, msg)
				after := keptScrapeOf(&cache)
				require.NotEmpty(t, after, msg)
				var unchanged []string
				if k > 0 {
					for _, name := range sortedNames(after) {
						if _, changed := readSet(tc.families...)[name]; !changed {
							unchanged = append(unchanged, name)
						}
					}
				}
				require.Equal(t, unchanged, reusedFamilies(before, after), msg)
				requireKeptAsParsed(t, &cache, msg)
			}
		})
	}
}

func TestParseFamiliesWithCacheThroughMerges(t *testing.T) {
	// The SGLang text of TestParseFamiliesMatchesFullParseOnEnginePayloads.
	const sglangDP = `# HELP sglang:num_running_reqs The number of running requests.
# TYPE sglang:num_running_reqs gauge
sglang:num_running_reqs{model_name="m",dp_rank="0"} 3
sglang:num_running_reqs{model_name="m",dp_rank="1"} 5
# TYPE sglang:token_usage gauge
sglang:token_usage{model_name="m",dp_rank="0"} 0.5
sglang:token_usage{model_name="m",dp_rank="1"} 0.25
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 1000
sglang:max_total_num_tokens{model_name="m",dp_rank="1"} 3000
# TYPE sglang:cache_hit_rate gauge
sglang:cache_hit_rate{model_name="m",dp_rank="0"} 0.5
`
	ef := NewEngineMetricsFetcher()
	edit := func(text, old, new string) string {
		require.Equal(t, 1, strings.Count(text, old), old)
		return strings.Replace(text, old, new, 1)
	}
	for _, tc := range []struct {
		name, engine string
		steps        []string
	}{
		{"two engines", EngineNameVLLM, []string{
			twoEngines,
			edit(twoEngines, `{engine="1",model_name="m"} 3`, `{engine="1",model_name="m"} 4`),
			edit(twoEngines, `{engine="0",le="+Inf",model_name="m"} 2`, `{engine="0",le="+Inf",model_name="m"} 3`),
			twoEngines,
			twoEngines,
		}},
		{"sglang dp attention", EngineNameSGLang, []string{
			sglangDP,
			sglangDP,
			edit(sglangDP, `sglang:token_usage{model_name="m",dp_rank="1"} 0.25`, `sglang:token_usage{model_name="m",dp_rank="1"} 0.75`),
			edit(sglangDP, `sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 1000`, `sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 2000`),
			sglangDP,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := rawFamiliesToParse(ef.getAvailableMetricsForEngine(tc.engine), tc.engine, true)
			var cache ScrapeCache
			for i, text := range tc.steps {
				msg := fmt.Sprintf("step %d", i)
				want, err := parseFamilies(strings.NewReader(text), read, nil)
				require.NoError(t, err, msg)
				got, err := parseFamilies(strings.NewReader(text), read, &cache)
				require.NoError(t, err, msg)
				for _, families := range []map[string]*dto.MetricFamily{want, got} {
					mergeEngineSeries(families)
					mergeSGLangDPSeries(families)
				}
				requireEqualFamilies(t, want, got, msg)
				requireKeptAsParsed(t, &cache, msg)
			}
			require.NotEmpty(t, keptScrapeOf(&cache))
		})
	}
}

// randomLine returns a generator of lines as TestParseFamiliesMatchesFullParseOnRandomText makes
// them, over names.
func randomLine(rng *rand.Rand, names []string) func() string {
	types := []string{"counter", "gauge", "histogram", "summary", "untyped", "Gauge", "HISTOGRAM", "Summary",
		"Histogram", `summ\ary`, "gauge ", "bogus", ""}
	pick := func(items []string) string { return items[rng.Intn(len(items))] }
	sample := func(name string) string {
		var labels []string
		if rng.Intn(2) == 0 {
			labels = append(labels, fmt.Sprintf(`model_name="m%d"`, rng.Intn(2)))
		}
		switch rng.Intn(4) {
		case 0:
			labels = append(labels, `le="`+pick([]string{"0.5", "1", "+Inf"})+`"`)
		case 1:
			labels = append(labels, `quantile="`+pick([]string{"0.5", "0.9"})+`"`)
		}
		value := pick([]string{"1", "2.5", "0", "NaN", "+Inf", "17"})
		if len(labels) == 0 {
			return name + " " + value
		}
		return name + "{" + strings.Join(labels, ",") + "} " + value
	}
	return func() string {
		switch r := rng.Intn(100); {
		case r < 12:
			return "# TYPE " + pick(names) + " " + pick(types)
		case r < 20:
			return "# HELP " + pick(names) + " some \\\\ help \\n text"
		case r < 70:
			return pick([]string{"", " ", "\t"}) + sample(pick(names))
		case r < 74:
			return pick([]string{"", "#", "# a comment", "# HELP", "# TYPE a", "# TYPE  a\tgauge", "  # HELP b x"})
		case r < 76:
			return pick([]string{"{bad} 1", "1abc 2", "a{x=\"1\" 1", "# HELP a{ x", "a 1 2 3", "a\r"})
		default:
			base := pick([]string{"a", "b", "c", "vllm:x"})
			if rng.Intn(2) == 0 {
				return base + `_bucket{le="1"} 3` + "\n" + base + "_sum 4\n" + base + "_count 3"
			}
			return base + `{quantile="0.5"} 1` + "\n" + base + "_sum 4\n" + base + "_count 3"
		}
	}
}

// TestParseFamiliesWithCacheOnRandomText chains generated texts, made as in
// TestParseFamiliesMatchesFullParseOnRandomText, through one cache: each step is the last
// text with lines changed, added or dropped, or a new text.
func TestParseFamiliesWithCacheOnRandomText(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	names := []string{"a", "a_sum", "a_count", "a_bucket", "a_total", "b", "b_sum", "b_bucket", "c_count",
		"c", "vllm:x", "vllm:x_bucket", "vllm:x_created", "_sum", "x_count_sum"}
	line := randomLine(rng, names)
	newText := func() []string {
		lines := make([]string, 1+rng.Intn(30))
		for i := range lines {
			lines[i] = line()
		}
		return lines
	}
	newReadSet := func() map[string]struct{} {
		read := map[string]struct{}{}
		for _, name := range names {
			if rng.Intn(2) == 0 {
				read[name] = struct{}{}
			}
		}
		return read
	}

	var steps, succeeded, repeatedKept, repeatedEmpty, reused int
	for chain := 0; chain < 600; chain++ {
		var cache ScrapeCache
		var good []string
		failed := false
		var lastText string
		var lastRead []string
		lines, read := newText(), newReadSet()
		for step := 0; step < 8; step++ {
			switch r := rng.Intn(10); {
			case step == 0:
			case good != nil && r < 5 && failed:
				// Back to the last text that parsed.
				lines = append([]string(nil), good...)
			case r == 0:
				lines = newText()
			case r == 1:
				read = newReadSet()
			case r < 4:
				// The same text again.
			default:
				for n := 1 + rng.Intn(2); n > 0; n-- {
					switch i := rng.Intn(len(lines) + 1); rng.Intn(3) {
					case 0:
						lines = append(lines[:i:i], append([]string{line()}, lines[i:]...)...)
					case 1:
						if i < len(lines) && len(lines) > 1 {
							lines = append(lines[:i:i], lines[i+1:]...)
						}
					default:
						if i < len(lines) {
							lines[i] = line()
						}
					}
				}
			}
			text := strings.Join(lines, "\n")
			if rng.Intn(10) != 0 {
				text += "\n"
			}
			msg := fmt.Sprintf("chain %d step %d: %q read=%v", chain, step, text, sortedNames(read))
			before := cache.last.Load()
			_, err := parseAsWithoutCache(t, &cache, text, read, msg)
			steps++
			if failed = err != nil; failed {
				require.Same(t, before, cache.last.Load(), msg)
				continue
			}
			good = append(good[:0:0], lines...)
			succeeded++
			// The last text that parsed, whose read lines the kept scrape holds, with the same read
			// set: the kept scrape stays the object it was, nil included.
			repeat := text == lastText && assert.ObjectsAreEqual(lastRead, sortedNames(read))
			if repeat {
				require.True(t, before == cache.last.Load(), "%s: the kept scrape is the object it was", msg)
				if before != nil && len(*before) > 0 {
					repeatedKept++
				} else {
					repeatedEmpty++
				}
			}
			if before != nil {
				r := reusedFamilies(*before, keptScrapeOf(&cache))
				if repeat {
					require.ElementsMatch(t, sortedNames(*before), r, msg)
				}
				reused += len(r)
			}
			lastText, lastRead = text, sortedNames(read)
			requireKeptAsParsed(t, &cache, msg)
		}
	}
	repeated := repeatedKept + repeatedEmpty
	t.Logf("%d steps, %d parsed, %d of them a repeated text (%d with a kept family, %d with none); %d families reused",
		steps, succeeded, repeated, repeatedKept, repeatedEmpty, reused)
	require.Greater(t, succeeded, steps/4)
	require.Greater(t, repeated, steps/20)
	require.Greater(t, reused, steps/40)
	require.Greater(t, repeatedKept, steps/100)
}

// FuzzParseFamiliesWithCache puts first, first again, second and first again through one cache,
// reading the names whose bits are set. Each step must parse as without a cache, a failed one must
// keep the kept scrape, and a kept family must be returned as another object and equal a new parse.
func FuzzParseFamiliesWithCache(f *testing.F) {
	const (
		a        = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 2\n"
		aValue   = "# HELP a A.\n# TYPE a gauge\na{x=\"1\"} 1\na{x=\"2\"} 3\n"
		b        = "# TYPE b_total counter\nb_total 5\n"
		bBad     = "# TYPE b_total counter\nb_total{x=\"1\" 5\n"
		c        = "# TYPE c histogram\nc_bucket{le=\"1\"} 1\nc_bucket{le=\"+Inf\"} 2\nc_sum 3\nc_count 2\n"
		split    = "# TYPE a gauge\na{x=\"1\"} 1\n" + b + "a{x=\"2\"} 2\n" + c
		splitNew = "# TYPE a gauge\na{x=\"1\"} 1\n" + b + "a{x=\"2\"} 4\n" + c
		hist     = "# TYPE a histogram\na_bucket{le=\"1\"} 1\na_bucket{le=\"+Inf\"} 2\na_sum 3\na_count 2\n"
		all      = uint16(1<<16 - 1)
	)
	// One family changed.
	f.Add(a+b+c, aValue+b+c, all)
	// A family in two blocks, changed in the second.
	f.Add(split, splitNew, all)
	// A malformed line in a read family: the third step fails, the fourth reuses what the second kept.
	f.Add(a+b+c, a+bBad+c, all)
	// An unterminated last line.
	f.Add(a+b+c, strings.TrimSuffix(a+b+c, "\n"), all)
	// A family that starts with a sample, beside a family that is reused.
	f.Add("s 1\n"+a, "s 2\n"+a, all)
	// A histogram beside a family named like one of its suffixes, the latter changed.
	f.Add(hist+"# TYPE a_total counter\na_total 5\n", hist+"# TYPE a_total counter\na_total 6\n", all)
	// An empty read set: nothing is read and nothing is kept.
	f.Add(a+b+c, aValue+b+c, uint16(0))
	names := []string{"a", "a_sum", "a_count", "a_bucket", "a_total", "b", "b_sum", "b_bucket", "c_count",
		"c", "vllm:x", "vllm:x_bucket", "vllm:x_created", "_sum", "x_count_sum", "b_total"}
	f.Fuzz(func(t *testing.T, first, second string, bits uint16) {
		read := map[string]struct{}{}
		for i, name := range names {
			if bits&(1<<i) != 0 {
				read[name] = struct{}{}
			}
		}
		var cache ScrapeCache
		for i, text := range []string{first, first, second, first} {
			msg := fmt.Sprintf("step %d: %q read=%v", i, text, sortedNames(read))
			before := cache.last.Load()
			got, err := parseAsWithoutCache(t, &cache, text, read, msg)
			if err != nil {
				require.Same(t, before, cache.last.Load(), "%s: a failed parse keeps the kept scrape", msg)
			}
			for name, k := range keptScrapeOf(&cache) {
				if family, ok := got[name]; ok {
					require.NotSame(t, k.family, family, "%s: family %s", msg, name)
				}
			}
			requireKeptAsParsed(t, &cache, msg)
		}
	})
}

func TestFetchAllTypedMetricsWithCacheMatchesFetchAllTypedMetrics(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	vllm := string(payload)
	const sglang = `# TYPE sglang:num_running_reqs gauge
sglang:num_running_reqs{model_name="m",dp_rank="0"} 3
sglang:num_running_reqs{model_name="m",dp_rank="1"} 5
# TYPE sglang:token_usage gauge
sglang:token_usage{model_name="m",dp_rank="0"} 0.5
sglang:token_usage{model_name="m",dp_rank="1"} 0.25
# TYPE sglang:max_total_num_tokens gauge
sglang:max_total_num_tokens{model_name="m",dp_rank="0"} 1000
sglang:max_total_num_tokens{model_name="m",dp_rank="1"} 3000
`
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	ef := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 10 * time.Second})
	for _, tc := range []struct {
		name, engine string
		steps        []string
	}{
		{"vllm", EngineNameVLLM, []string{
			vllm,
			vllm,
			addToFamilies(vllm, generatingFamilies, 1),
			addToFamilies(vllm, requestEndFamilies, 2),
			strings.Replace(vllm, `"} 49.0`+"\n", `"} forty-nine`+"\n", 1),
			strings.TrimSuffix(vllm, "\n"),
			"invalid metrics format\n",
			addToFamilies(vllm, requestEndFamilies, 2),
			vllm,
		}},
		{"vllm two engines", EngineNameVLLM, []string{
			twoEngines,
			strings.Replace(twoEngines, `{engine="1",model_name="m"} 3`, `{engine="1",model_name="m"} 4`, 1),
			strings.Replace(twoEngines, `{engine="0",le="+Inf",model_name="m"} 2`, `{engine="0",le="+Inf",model_name="m"} 3`, 1),
			twoEngines,
		}},
		{"sglang", EngineNameSGLang, []string{
			sglang,
			strings.Replace(sglang, `dp_rank="1"} 0.25`, `dp_rank="1"} 0.75`, 1),
			strings.Replace(sglang, `dp_rank="1"} 3000`, `dp_rank="1"} 2000`, 1),
			sglang,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// In one order, so that the two results list their errors in the same order.
			requested := ef.getAvailableMetricsForEngine(tc.engine)
			sort.Strings(requested)
			var cache ScrapeCache
			for i, text := range tc.steps {
				msg := fmt.Sprintf("step %d", i)
				body.Store(text)
				want, wantErr := ef.FetchAllTypedMetrics(context.Background(), endpoint, tc.engine, "pod", requested)
				got, err := ef.FetchAllTypedMetricsWithCache(context.Background(), endpoint, tc.engine, "pod", requested, &cache)
				if wantErr != nil {
					require.EqualError(t, err, wantErr.Error(), msg)
				} else {
					require.NoError(t, err, msg)
					require.Equal(t, want, got, msg)
					require.Positive(t, len(got.Metrics)+len(got.ModelMetrics), msg)
				}
				// The fetch has merged and converted the families it returned.
				requireKeptAsParsed(t, &cache, msg)
			}
			require.NotEmpty(t, keptScrapeOf(&cache))
		})
	}
}

// A cache that keeps a scrape, then a scrape of many series in few bytes: 1,861 series of
// http_requests_total in 131,056 bytes, under the bound on the lines and over the limit on the
// series. The fetch publishes what the fetch without a cache does, the total among it, and the
// cache keeps nothing until a smaller scrape.
func TestFetchAllTypedMetricsWithCacheOverTheSeriesLimit(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	vllm := string(payload)
	const series = 1861
	many := requestCounters("http_requests_total", series)
	require.Len(t, many, 131056)
	require.Less(t, len(many), maxKeptScrapeLines/2)
	require.Greater(t, series, maxKeptScrapeSeries)
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	ef := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 10 * time.Second})
	requested := ef.getAvailableMetricsForEngine(EngineNameVLLM)
	sort.Strings(requested)
	var cache ScrapeCache
	for i, s := range []struct {
		text string
		kept bool
	}{
		{vllm, true},
		{many, false},
		{vllm, true},
	} {
		msg := fmt.Sprintf("step %d", i)
		body.Store(s.text)
		want, err := ef.FetchAllTypedMetrics(context.Background(), endpoint, EngineNameVLLM, "pod", requested)
		require.NoError(t, err, msg)
		got, err := ef.FetchAllTypedMetricsWithCache(context.Background(), endpoint, EngineNameVLLM, "pod", requested, &cache)
		require.NoError(t, err, msg)
		require.Equal(t, want, got, msg)
		require.Equal(t, s.kept, cache.HasKeptScrape(), msg)
		if s.text == many {
			require.Equal(t, 1861.0, got.Metrics[HTTPRequestTotal].GetSimpleValue(), msg)
			require.Nil(t, cache.last.Load(), "%s: what was kept is released", msg)
		}
		requireKeptAsParsed(t, &cache, msg)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// signalingBody closes reading when it is first read.
type signalingBody struct {
	io.ReadCloser
	once    sync.Once
	reading chan struct{}
}

func (b *signalingBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.reading) })
	return b.ReadCloser.Read(p)
}

// A cache closed while a fetch with it waits for the response, which the server holds, keeps
// nothing afterwards: the fetch has loaded the kept scrape and cannot replace the closed cache.
func TestFetchAllTypedMetricsWithCacheClosedDuringFetch(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	vllm := string(payload)
	for _, tc := range []struct{ name, inFlight string }{
		{"a changed scrape", addToFamilies(vllm, requestEndFamilies, 1)},
		{"a scrape over the bound", gaugeOfSize("vllm:num_requests_running", `model_name="m",`, maxKeptScrapeLines+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body atomic.Value
			var hold atomic.Bool
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hold.Load() {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-release
				}
				_, _ = io.WriteString(w, body.Load().(string))
			}))
			defer server.Close()
			endpoint := strings.TrimPrefix(server.URL, "http://")
			ef := NewEngineMetricsFetcherWithConfig(EngineMetricsFetcherConfig{Timeout: 10 * time.Second})
			reading := make(chan struct{})
			transport := ef.client.Transport
			ef.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := transport.RoundTrip(r)
				if err == nil && hold.Load() {
					resp.Body = &signalingBody{ReadCloser: resp.Body, reading: reading}
				}
				return resp, err
			})
			requested := ef.getAvailableMetricsForEngine(EngineNameVLLM)
			sort.Strings(requested)
			fetch := func(cache *ScrapeCache) (*EngineMetricsResult, error) {
				if cache == nil {
					return ef.FetchAllTypedMetrics(context.Background(), endpoint, EngineNameVLLM, "pod", requested)
				}
				return ef.FetchAllTypedMetricsWithCache(context.Background(), endpoint, EngineNameVLLM, "pod", requested, cache)
			}

			var cache ScrapeCache
			body.Store(vllm)
			_, err := fetch(&cache)
			require.NoError(t, err)
			require.True(t, cache.HasKeptScrape())

			body.Store(tc.inFlight)
			hold.Store(true)
			var got *EngineMetricsResult
			var gotErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				got, gotErr = fetch(&cache)
			}()
			select {
			case <-reading:
			case <-done:
			}
			cache.Close()
			close(release)
			<-done
			hold.Store(false)
			want, err := fetch(nil)
			require.NoError(t, err)
			require.NoError(t, gotErr)
			require.Equal(t, want, got)
			require.False(t, cache.HasKeptScrape(), "after the fetch in flight")

			body.Store(vllm)
			want, err = fetch(nil)
			require.NoError(t, err)
			got, err = fetch(&cache)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.False(t, cache.HasKeptScrape(), "after a later fetch")
		})
	}
}

func TestParseFamiliesWithCacheConcurrently(t *testing.T) {
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(t, err)
	read := rawFamiliesToParse(NewEngineMetricsFetcher().getAvailableMetricsForEngine(EngineNameVLLM), EngineNameVLLM, true)
	texts := []string{string(payload), addToFamilies(string(payload), requestEndFamilies, 1)}
	wants := make([]map[string]*dto.MetricFamily, len(texts))
	for i, text := range texts {
		wants[i], err = parseFamilies(strings.NewReader(text), read, nil)
		require.NoError(t, err)
		mergeEngineSeries(wants[i])
		mergeSGLangDPSeries(wants[i])
	}
	var cache ScrapeCache
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				text := (g + i/2) % len(texts)
				got, err := parseFamilies(strings.NewReader(texts[text]), read, &cache)
				if !assert.NoError(t, err) {
					return
				}
				mergeEngineSeries(got)
				mergeSGLangDPSeries(got)
				assert.Equal(t, sortedNames(wants[text]), sortedNames(got))
				for name, family := range wants[text] {
					assert.True(t, proto.Equal(family, got[name]), "goroutine %d scrape %d: family %s", g, i, name)
				}
			}
		}(g)
	}
	wg.Wait()
	requireKeptAsParsed(t, &cache, "after concurrent scrapes")
}

// BenchmarkScrapeCacheMemory fills the kept scrapes of 100 pods from the vLLM sample through the
// fetcher and reports the heap that one holds: the heap after a collection with the kept
// scrapes, less the same reading after as many scrapes without them, per pod.
func BenchmarkScrapeCacheMemory(b *testing.B) {
	const pods = 100
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(b, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	ef := NewEngineMetricsFetcher()
	requested := ef.getAvailableMetricsForEngine(EngineNameVLLM)
	sort.Strings(requested)
	heap := func() (alloc, inuse int64) {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc), int64(ms.HeapInuse)
	}
	scrapeAll := func(caches []ScrapeCache) {
		for i := 0; i < pods; i++ {
			var cache *ScrapeCache
			if caches != nil {
				cache = &caches[i]
			}
			_, err := ef.FetchAllTypedMetricsWithCache(context.Background(), endpoint, EngineNameVLLM, "pod", requested, cache)
			require.NoError(b, err)
		}
	}

	var alloc, inuse int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		caches := make([]ScrapeCache, pods)
		alloc0, inuse0 := heap()
		scrapeAll(nil)
		alloc1, inuse1 := heap()
		scrapeAll(caches)
		alloc2, inuse2 := heap()
		runtime.KeepAlive(caches)
		alloc += (alloc2 - alloc1) - (alloc1 - alloc0)
		inuse += (inuse2 - inuse1) - (inuse1 - inuse0)
	}
	b.ReportMetric(float64(alloc)/float64(b.N*pods), "heap-alloc-B/cache")
	b.ReportMetric(float64(inuse)/float64(b.N*pods), "heap-inuse-B/cache")
}
