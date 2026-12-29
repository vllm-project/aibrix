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
	"math/rand"
	"os"
	"strings"
	"testing"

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

// OpenMetrics counters (base name declared, _total sampled) must survive the
// filtered scrape the gateway uses, with and without the scrape cache: the
// TYPE line belongs to a family outside the read set, so the _total samples
// reach the parser undeclared and are normalized back to COUNTER.
func TestParseFamiliesOpenMetricsCounter(t *testing.T) {
	keep := map[string]struct{}{
		"vllm:prompt_tokens_total":     {},
		"vllm:generation_tokens_total": {},
		"vllm:num_requests_waiting":    {},
	}
	text := func(prompt, generation string) string {
		return "# HELP vllm:prompt_tokens Number of prefill tokens processed.\n" +
			"# TYPE vllm:prompt_tokens counter\n" +
			"vllm:prompt_tokens_total{model_name=\"t\",engine=\"0\"} " + prompt + "\n" +
			"# TYPE vllm:generation_tokens counter\n" +
			"vllm:generation_tokens_total{model_name=\"t\",engine=\"0\"} " + generation + "\n" +
			"# TYPE vllm:num_requests_waiting gauge\n" +
			"vllm:num_requests_waiting{model_name=\"t\",engine=\"0\"} 0\n" +
			"# TYPE unrelated gauge\nunrelated{model_name=\"t\"} 1\n# EOF\n"
	}
	check := func(families map[string]*dto.MetricFamily, prompt, generation float64) {
		t.Helper()
		for name, want := range map[string]float64{
			"vllm:prompt_tokens_total":     prompt,
			"vllm:generation_tokens_total": generation,
		} {
			family := families[name]
			require.NotNil(t, family, name)
			require.Equal(t, dto.MetricType_COUNTER, family.GetType(), name)
			require.Len(t, family.Metric, 1, name)
			value, err := GetCounterGaugeValue(family.Metric[0], family.GetType())
			require.NoError(t, err, name)
			assert.Equal(t, want, value.Value, name)
		}
		assert.Equal(t, dto.MetricType_GAUGE, families["vllm:num_requests_waiting"].GetType())
		assert.NotContains(t, families, "unrelated")
	}

	families, err := parseFamilies(strings.NewReader(text("35", "96")), keep, nil)
	require.NoError(t, err)
	check(families, 35, 96)

	cache := &ScrapeCache{}
	for _, scrape := range []struct{ prompt, generation string }{{"35", "96"}, {"35", "96"}, {"40", "120"}} {
		families, err := parseFamilies(strings.NewReader(text(scrape.prompt, scrape.generation)), keep, cache)
		require.NoError(t, err)
		var prompt, generation float64
		_, err = fmt.Sscan(scrape.prompt, &prompt)
		require.NoError(t, err)
		_, err = fmt.Sscan(scrape.generation, &generation)
		require.NoError(t, err)
		check(families, prompt, generation)
	}
}
