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

package cache

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// BenchmarkPodMetricsScrapeChanging runs one metrics worker scrape as BenchmarkPodMetricsScrape
// does, against a server that alternates between two bodies made from the vLLM v1 sample, so
// that every scrape differs from the one before in the chosen families and in nothing else.
func BenchmarkPodMetricsScrapeChanging(b *testing.B) {
	payload, err := os.ReadFile("../metrics/testdata/vllm_metrics.txt")
	require.NoError(b, err)
	require.True(b, bytes.HasSuffix(payload, []byte("\n")),
		"the vLLM sample must end with a newline: the second body is built from whole lines")
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}

	// The sample's families that the worker reads, with the bytes of their lines.
	read := map[string]bool{}
	for _, name := range c.getAllAvailableMetrics() {
		if def, ok := metrics.Metrics[name]; ok && def.MetricSource == metrics.PodRawMetrics {
			if raw, ok := def.EngineMetricsNameMapping["vllm"]; ok {
				read[raw] = true
			}
		}
	}
	readBytes := map[string]int{}
	total := 0
	forEachSampleLine(payload, func(family string, line []byte) []byte {
		if read[family] {
			readBytes[family] += len(line)
			total += len(line)
		}
		return line
	})
	all := make([]string, 0, len(readBytes))
	for family := range readBytes {
		all = append(all, family)
	}
	sort.Strings(all)
	generating := []string{"vllm:generation_tokens_total", "vllm:inter_token_latency_seconds", "vllm:iteration_tokens_total"}
	requestEnd := append([]string{"http_request_duration_highr_seconds", "http_request_duration_seconds",
		"vllm:e2e_request_latency_seconds", "vllm:kv_cache_usage_perc", "vllm:num_requests_running",
		"vllm:request_decode_time_seconds", "vllm:request_generation_tokens", "vllm:request_inference_time_seconds",
		"vllm:request_prefill_time_seconds", "vllm:request_prompt_tokens", "vllm:request_queue_time_seconds",
		"vllm:request_time_per_output_token_seconds"}, generating...)

	for _, pattern := range []struct {
		name     string
		families []string
	}{
		{"unchanged", nil},
		{"generating", generating},
		{"request_end", requestEnd},
		{"all", all},
	} {
		changed := map[string]bool{}
		var names []string
		bytesChanged := 0
		for _, family := range pattern.families {
			if n, ok := readBytes[family]; ok {
				changed[family] = true
				names = append(names, family)
				bytesChanged += n
			}
		}
		sort.Strings(names)
		// Every value of a changed family grows by 1, so a histogram's buckets stay
		// cumulative and agree with its count.
		second := forEachSampleLine(bytes.Clone(payload), func(family string, line []byte) []byte {
			if !changed[family] || line[0] == '#' {
				return line
			}
			space := bytes.LastIndexByte(line, ' ')
			value, err := strconv.ParseFloat(strings.TrimSpace(string(line[space+1:])), 64)
			require.NoError(b, err, "%s", line)
			return append(append(line[:space+1:space+1], strconv.FormatFloat(value+1, 'g', -1, 64)...), '\n')
		})
		lines := func(text []byte) map[string]string {
			byFamily := map[string]string{}
			forEachSampleLine(text, func(family string, line []byte) []byte {
				byFamily[family] += string(line)
				return line
			})
			return byFamily
		}
		before, after := lines(payload), lines(second)
		require.Equal(b, len(before), len(after))
		for family, text := range before {
			require.Equal(b, changed[family], text != after[family], "%s", family)
		}
		b.Logf("%s: %d of %d read families, %.1f%% of their %d bytes: %v",
			pattern.name, len(names), len(readBytes), 100*float64(bytesChanged)/float64(total), total, names)

		b.Run(pattern.name, func(b *testing.B) {
			bodies := [2][]byte{payload, second}
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(bodies[requests.Add(1)%2])
			}))
			defer server.Close()
			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(b, err)
			// Both bodies parse and convert with the same errors.
			endpoint := net.JoinHostPort("127.0.0.1", port)
			first, err := c.engineMetricsFetcher.FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "bench", c.getAllAvailableMetrics())
			require.NoError(b, err)
			next, err := c.engineMetricsFetcher.FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "bench", c.getAllAvailableMetrics())
			require.NoError(b, err)
			require.Equal(b, len(first.Errors), len(next.Errors))
			require.Equal(b, len(first.ModelMetrics), len(next.ModelMetrics))

			pod := newReadyMetricsPod("bench", "uid-bench")
			pod.Status.PodIP = "127.0.0.1"
			pod.Labels[MetricPortLabel] = port
			c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
			scrape := func() {
				jobs := make(chan podMetricsJob, 1)
				jobs <- podMetricsJob{Pod: pod}
				close(jobs)
				c.worker(jobs)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				scrape()
			}
			b.ReportMetric(100*float64(bytesChanged)/float64(total), "%changed")
		})
	}
}

// forEachSampleLine calls f with each line of the vLLM sample, with its newline if it has one,
// and the family it belongs to there, and returns the lines f returns. Each family's lines
// follow its HELP and TYPE lines, and a histogram's series carry its name with a suffix.
func forEachSampleLine(text []byte, f func(family string, line []byte) []byte) []byte {
	var out []byte
	family := ""
	for len(text) > 0 {
		end := bytes.IndexByte(text, '\n') + 1
		if end == 0 {
			// A last line without a newline.
			end = len(text)
		}
		line := text[:end]
		text = text[end:]
		if fields := strings.Fields(string(line)); len(fields) >= 3 && fields[0] == "#" {
			family = fields[2]
		}
		out = append(out, f(family, line)...)
	}
	return out
}
