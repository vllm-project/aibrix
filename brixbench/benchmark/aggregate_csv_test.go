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

package benchmark

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vllm-project/aibrix/brixbench/internal/resolver"
	"gopkg.in/yaml.v3"
)

const (
	aggregateCSVSchemaVersion = "1.0"
	aggregateCSVObjectName    = "benchmark_metrics.csv"
)

// Aggregate CSV columns
// TOS path: tos://{bucket}/{prefix}/aggregates/benchmark_metrics.csv
var aggregateCSVHeader = []string{
	"schema_version",
	"row_id",
	"run_id",
	"testcase",
	"category",
	"status",
	"started_at",
	"run_date",
	"finished_at",
	"row_updated_at",
	"platform",
	"platform_version",
	"platform_commit",
	"engine",
	"engine_version",
	"topology",
	"router",
	"model",
	"workload",
	"scenario",
	"benchmark_kind",
	"rate",
	"concurrency",
	"num_prefixes",
	"prefix_len",
	"suffix_len",
	"output_len",
	"num_prompts",
	"series_label",
	"sort_key",
	"completed",
	"failed",
	"duration_s",
	"ttft_mean_ms",
	"ttft_p50_ms",
	"ttft_p90_ms",
	"ttft_p99_ms",
	"tpot_mean_ms",
	"tpot_p99_ms",
	"itl_mean_ms",
	"e2el_mean_ms",
	"e2el_p99_ms",
	"request_throughput",
	"goodput",
	"output_throughput",
	"source_tos_uri",
	"note",
}

func (c publishConfig) aggregateURI() string {
	object := strings.TrimSpace(c.aggregateObject)
	if object == "" {
		object = aggregateCSVObjectName
	}
	return fmt.Sprintf("tos://%s/%s/aggregates/%s", c.bucket, c.prefix, object)
}

func maybeUpdateAggregateCSV(t *testing.T, uploader tosUploader, config publishConfig, scenario *resolver.Scenario, summary scenarioSummary, runID string, startedAt, finishedAt time.Time) error {
	t.Helper()
	rows, err := buildAggregateRows(scenario, summary, runID, config, startedAt, finishedAt)
	if err != nil {
		if config.strict {
			return err
		}
		t.Logf("Warning: aggregate CSV generation failed: %v", err)
		return nil
	}
	if len(rows) == 0 {
		t.Logf("Skipping aggregate CSV update: no case rows for run %s", runID)
		return nil
	}
	if err := appendAggregateCSV(uploader, config, rows); err != nil {
		if config.strict {
			return err
		}
		t.Logf("Warning: aggregate CSV update failed: %v", err)
		return nil
	}
	t.Logf("Appended %d row(s) to aggregate CSV %s", len(rows), config.aggregateURI())
	return nil
}

func buildAggregateRows(scenario *resolver.Scenario, summary scenarioSummary, runID string, config publishConfig, startedAt, finishedAt time.Time) ([]map[string]string, error) {
	byName := make(map[string]resolver.Test, len(scenario.Tests))
	workloadByName := make(map[string]aggregateWorkloadFields, len(scenario.Tests))
	for _, tc := range scenario.Tests {
		byName[tc.Name] = tc
		workloadByName[tc.Name] = loadAggregateWorkloadFields(tc.Benchmark)
	}
	now := time.Now().In(benchmarkLocation()).Format(time.RFC3339)
	start := startedAt.In(benchmarkLocation()).Format(time.RFC3339)
	runDate := startedAt.In(benchmarkLocation()).Format("2006-01-02")
	finish := finishedAt.In(benchmarkLocation()).Format(time.RFC3339)
	rows := make([]map[string]string, 0, len(summary.Results))
	for _, result := range summary.Results {
		tc, ok := byName[result.TestCase]
		if !ok {
			return nil, fmt.Errorf("missing scenario test configuration for testcase %q", result.TestCase)
		}
		resultKind := strings.TrimSpace(result.BenchmarkKind)
		configKind := strings.TrimSpace(tc.BenchmarkKind)
		if resultKind != "" && configKind != "" && resultKind != configKind {
			return nil, fmt.Errorf("conflicting benchmark kinds for testcase %q: result %q, configuration %q", result.TestCase, resultKind, configKind)
		}
		benchmarkKind := firstNonEmpty(resultKind, configKind)
		if benchmarkKind == "" {
			return nil, fmt.Errorf("missing benchmark kind for testcase %q", result.TestCase)
		}
		if benchmarkKind != "vllm-bench" && benchmarkKind != "vllm-omni-bench" {
			return nil, fmt.Errorf("unsupported benchmark kind %q for testcase %q", benchmarkKind, result.TestCase)
		}
		engineName := strings.TrimSpace(tc.Engine.Type)
		if engineName == "" {
			return nil, fmt.Errorf("missing engine.type for testcase %q", result.TestCase)
		}
		workloadFields := workloadByName[result.TestCase]
		platform := tc.ProviderName()
		if platform == "" {
			platform = "vllm"
		}
		metrics := result.Metrics
		if metrics == nil {
			metrics = map[string]any{}
		}
		topology := inferTopology(result.TestCase)
		router := strings.TrimSpace(tc.Gateway.Env["ROUTING_ALGORITHM"])
		if router == "" && platform == "aibrix" {
			router = recordedGatewayRoutingAlgorithm(result.ResultPath)
		}
		if router == "" {
			router = inferRouter(result.TestCase)
		}
		var model, workload string
		if benchmarkKind == "vllm-omni-bench" {
			model = metricString(metrics, "model")
			// Groups cover all measured requests, including failed requests,
			// after num-prompts has selected the effective workload.
			groups, _ := metrics["groups"].([]any)
			switch {
			case len(groups) == 1:
				workload = "homogeneous_video"
			case len(groups) > 1:
				workload = "heterogeneous_video"
			}
		} else if benchmarkKind == "vllm-bench" {
			model = metricString(metrics, "model_id")
			data, err := os.ReadFile(tc.Benchmark)
			if err != nil {
				return nil, fmt.Errorf("read benchmark config %q for testcase %q: %w", tc.Benchmark, result.TestCase, err)
			}
			var benchmark struct {
				VLLMArgs map[string]any `yaml:"vllmArgs"`
			}
			if err := yaml.Unmarshal(data, &benchmark); err != nil {
				return nil, fmt.Errorf("parse benchmark config %q for testcase %q: %w", tc.Benchmark, result.TestCase, err)
			}
			if benchmark.VLLMArgs == nil {
				return nil, fmt.Errorf("missing vllmArgs in benchmark config %q for testcase %q", tc.Benchmark, result.TestCase)
			}
			model = firstNonEmpty(model, metricString(benchmark.VLLMArgs, "model"))
			if dataset, ok := benchmark.VLLMArgs["dataset-name"]; ok {
				value, ok := dataset.(string)
				if !ok || strings.TrimSpace(value) == "" {
					return nil, fmt.Errorf("vllmArgs.dataset-name must be a non-empty string in benchmark config %q for testcase %q", tc.Benchmark, result.TestCase)
				}
				workload = strings.TrimSpace(value)
			} else {
				// The text driver explicitly passes --dataset-name random when omitted.
				workload = "random"
			}
		}
		platformVersion := strings.TrimSpace(result.Version)
		if platformVersion == "" {
			platformVersion = strings.TrimSpace(tc.Version)
		}
		if platformVersion == "" {
			// Avoid blank platform_version in dashboards; tip/unknown builds use main.
			platformVersion = "main"
		}
		// Only text vLLM fixtures have known default versions. Video results provide none.
		engineLabel, engineColumn, engineVersion := engineName, engineName, ""
		if benchmarkKind == "vllm-bench" && engineName == "vllm" {
			engineVersion = inferEngineVersion(metrics, platform, platformVersion)
			engineLabel += " " + engineVersion
			engineColumn += "-" + engineVersion
		}
		platformCommit := shortCommit(firstNonEmpty(result.ResolvedCommit, result.Commit, tc.ResolvedCommit, tc.Commit))
		platformTitle := platform
		if platform != "" {
			platformTitle = strings.ToUpper(platform[:1]) + platform[1:]
		}
		platformLabelVersion := platformVersion
		if platform == "aibrix" &&
			platformVersion == "main" &&
			platformCommit != "" {
			platformLabelVersion += "@" + platformCommit
		}
		seriesParts := []string{strings.TrimSpace(platformTitle + " " + platformLabelVersion)}
		seriesParts = append(seriesParts, engineLabel)
		if router != "" {
			seriesParts = append(seriesParts, router)
		}
		seriesLabel := strings.Join(seriesParts, " + ")
		rowID := fmt.Sprintf("%s:%s", runID, result.TestCase)
		row := map[string]string{
			"schema_version":     aggregateCSVSchemaVersion,
			"row_id":             rowID,
			"run_id":             runID,
			"testcase":           result.TestCase,
			"category":           scenarioCategory(scenario.Name),
			"status":             result.Status,
			"started_at":         start,
			"run_date":           runDate,
			"finished_at":        finish,
			"row_updated_at":     now,
			"platform":           platform,
			"platform_version":   platformVersion,
			"platform_commit":    platformCommit,
			"engine":             engineColumn,
			"engine_version":     engineVersion,
			"topology":           topology,
			"router":             router,
			"model":              model,
			"workload":           workload,
			"scenario":           scenario.Name,
			"benchmark_kind":     benchmarkKind,
			"rate":               metricString(metrics, "request_rate"),
			"concurrency":        metricString(metrics, "max_concurrency"),
			"num_prefixes":       workloadFields.numPrefixes,
			"prefix_len":         workloadFields.prefixLen,
			"suffix_len":         workloadFields.suffixLen,
			"output_len":         workloadFields.outputLen,
			"num_prompts":        metricString(metrics, "num_prompts"),
			"series_label":       seriesLabel,
			"sort_key":           platformSortKey(platform, platformVersion),
			"completed":          metricString(metrics, "completed"),
			"failed":             metricString(metrics, "failed"),
			"duration_s":         metricString(metrics, "duration"),
			"ttft_mean_ms":       metricString(metrics, "mean_ttft_ms"),
			"ttft_p50_ms":        metricString(metrics, "p50_ttft_ms"),
			"ttft_p90_ms":        metricString(metrics, "p90_ttft_ms"),
			"ttft_p99_ms":        metricString(metrics, "p99_ttft_ms"),
			"tpot_mean_ms":       metricString(metrics, "mean_tpot_ms"),
			"tpot_p99_ms":        metricString(metrics, "p99_tpot_ms"),
			"itl_mean_ms":        metricString(metrics, "mean_itl_ms"),
			"e2el_mean_ms":       metricString(metrics, "mean_e2el_ms"),
			"e2el_p99_ms":        metricString(metrics, "p99_e2el_ms"),
			"request_throughput": metricString(metrics, "request_throughput"),
			"goodput":            firstNonEmpty(metricString(metrics, "request_goodput"), metricString(metrics, "goodput")),
			"output_throughput":  metricString(metrics, "output_throughput"),
			"source_tos_uri":     config.runURI(runID) + "cases/" + sanitizePathComponent(result.TestCase) + "/results/bench_results.json",
			"note":               strings.TrimSpace(result.Error),
		}
		if benchmarkKind == "vllm-omni-bench" {
			row["completed"] = metricString(metrics, "completed_requests")
			row["failed"] = metricString(metrics, "failed_requests")
			row["request_throughput"] = metricString(metrics, "throughput_qps")
			for column, metric := range map[string]string{
				"e2el_mean_ms": "latency_mean", "e2el_p99_ms": "latency_p99",
			} {
				if seconds, ok := metrics[metric].(float64); ok {
					row[column] = fmt.Sprint(seconds * 1000)
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func recordedGatewayRoutingAlgorithm(resultPath string) string {
	if strings.TrimSpace(resultPath) == "" {
		return ""
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(resultPath), "resource-yaml", "gateway-pod-*.yaml"))
	if err != nil {
		return ""
	}
	var algorithm string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		var pod struct {
			Spec struct {
				Containers []struct {
					Env []struct {
						Name  string
						Value string
					}
				}
			}
		}
		if err := yaml.Unmarshal(data, &pod); err != nil {
			return ""
		}
		var current string
		for _, container := range pod.Spec.Containers {
			for _, env := range container.Env {
				if env.Name != "ROUTING_ALGORITHM" {
					continue
				}
				value := strings.TrimSpace(env.Value)
				if value == "" || (current != "" && current != value) {
					return ""
				}
				current = value
			}
		}
		if current == "" || (algorithm != "" && algorithm != current) {
			return ""
		}
		algorithm = current
	}
	return algorithm
}

type aggregateWorkloadFields struct {
	numPrefixes string
	prefixLen   string
	suffixLen   string
	outputLen   string
}

type aggregateBenchmarkConfig struct {
	VLLMArgs map[string]any `yaml:"vllmArgs"`
}

func loadAggregateWorkloadFields(benchmarkPath string) aggregateWorkloadFields {
	benchmarkPath = strings.TrimSpace(benchmarkPath)
	if benchmarkPath == "" {
		return aggregateWorkloadFields{}
	}
	data, err := os.ReadFile(benchmarkPath)
	if err != nil && !filepath.IsAbs(benchmarkPath) {
		data, err = os.ReadFile(filepath.Join("..", benchmarkPath))
	}
	if err != nil {
		return aggregateWorkloadFields{}
	}
	var config aggregateBenchmarkConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return aggregateWorkloadFields{}
	}
	return aggregateWorkloadFields{
		numPrefixes: yamlValueString(config.VLLMArgs["prefix-repetition-num-prefixes"]),
		prefixLen:   yamlValueString(config.VLLMArgs["prefix-repetition-prefix-len"]),
		suffixLen:   yamlValueString(config.VLLMArgs["prefix-repetition-suffix-len"]),
		outputLen:   yamlValueString(config.VLLMArgs["prefix-repetition-output-len"]),
	}
}

func yamlValueString(value any) string {
	if value == nil {
		return ""
	}
	return metricString(map[string]any{"value": value}, "value")
}

func appendAggregateCSV(uploader tosUploader, config publishConfig, newRows []map[string]string) error {
	if len(newRows) == 0 {
		return nil
	}
	remoteURI := config.aggregateURI()

	// Probe whether the appendable aggregate object already exists (Head, not full download).
	exists, err := uploader.Exists(remoteURI)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	if !exists {
		if err := writer.Write(aggregateCSVHeader); err != nil {
			return err
		}
	}
	for _, row := range newRows {
		record := make([]string, len(aggregateCSVHeader))
		for i, key := range aggregateCSVHeader {
			record[i] = row[key]
		}
		if err := writer.Write(record); err != nil {
			return err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return err
	}
	return uploader.AppendBytes(remoteURI, buf.Bytes())
}

// upsertAggregateRows is retained for unit tests of row_id merge helpers used by
// historical download-merge flows; production publish uses appendAggregateCSV.
func upsertAggregateRows(existing, incoming []map[string]string) []map[string]string {
	byID := make(map[string]int, len(existing))
	out := make([]map[string]string, 0, len(existing)+len(incoming))
	for _, row := range existing {
		id := strings.TrimSpace(row["row_id"])
		if id == "" {
			continue
		}
		byID[id] = len(out)
		out = append(out, row)
	}
	for _, row := range incoming {
		id := strings.TrimSpace(row["row_id"])
		if id == "" {
			continue
		}
		if idx, ok := byID[id]; ok {
			out[idx] = row
			continue
		}
		byID[id] = len(out)
		out = append(out, row)
	}
	return out
}

func readAggregateCSV(path string) ([]map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := csv.NewReader(f)
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, err
	}
	rows := make([]map[string]string, 0)
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		row := make(map[string]string, len(header))
		for i, key := range header {
			if i < len(record) {
				row[key] = record[i]
			} else {
				row[key] = ""
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func writeAggregateCSV(path string, rows []map[string]string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	writer := csv.NewWriter(f)
	if err := writer.Write(aggregateCSVHeader); err != nil {
		return err
	}
	for _, row := range rows {
		record := make([]string, len(aggregateCSVHeader))
		for i, key := range aggregateCSVHeader {
			record[i] = row[key]
		}
		if err := writer.Write(record); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}

func metricString(metrics map[string]any, key string) string {
	if metrics == nil {
		return ""
	}
	v, ok := metrics[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case jsonNumberStringer:
		return t.String()
	default:
		s := strings.TrimSpace(fmt.Sprintf("%v", v))
		if s == "<nil>" {
			return ""
		}
		return s
	}
}

type jsonNumberStringer interface {
	String() string
}

func inferTopology(testcase string) string {
	name := strings.ToLower(testcase)
	for _, size := range []string{"4p4d", "4p8d", "8p4d", "8p8d"} {
		if !strings.Contains(name, size) {
			continue
		}
		if strings.Contains(name, "multinode") {
			return size + "-multinode"
		}
		if strings.Contains(name, "singlenode") {
			return size + "-singlenode"
		}
		return size
	}
	return ""
}

func shortCommit(commit string) string {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return ""
	}
	// Keep already-short refs; truncate full SHAs to 7 hex chars.
	if len(commit) >= 7 && isHexString(commit) {
		return commit[:7]
	}
	return commit
}

func isHexString(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func inferRouter(testcase string) string {
	name := strings.ToLower(testcase)
	switch {
	case strings.Contains(name, "round-robin"):
		return "round-robin"
	case strings.Contains(name, "-kv-") || strings.HasSuffix(name, "-kv") || strings.Contains(name, "_kv_"):
		return "kv"
	case strings.Contains(name, "-pd-") || strings.Contains(name, "_pd_") || strings.HasPrefix(name, "aibrix-pd") || strings.HasPrefix(name, "llmd-pd"):
		return "pd"
	default:
		return ""
	}
}

func inferEngineVersion(metrics map[string]any, platform, platformVersion string) string {
	if tok := stringifyValue(metrics["tokenizer_id"]); strings.Contains(tok, "Qwen3") {
		// tokenizer path is not engine version; fall through to defaults.
	}
	// Defaults used by current multi-node fixtures.
	switch platform {
	case "dynamo":
		ver := strings.TrimPrefix(platformVersion, "v")
		switch {
		case strings.HasPrefix(ver, "1.4."):
			return "0.26.0"
		case strings.HasPrefix(ver, "1.3."):
			return "0.23.0"
		default:
			return "0.21.0"
		}
	case "llmd":
		return "0.23.0"
	default:
		return "0.22.0"
	}
}

func platformSortKey(platform, version string) string {
	base := 0
	switch platform {
	case "aibrix":
		base = 300
	case "dynamo":
		base = 200
	case "llmd":
		base = 100
	default:
		base = 10
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, version)
	if len(digits) > 4 {
		digits = digits[:4]
	}
	n, _ := strconv.Atoi(digits)
	return fmt.Sprintf("%04d", base+n)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isMissingRemoteObject(err error) bool {
	return err != nil && (os.IsNotExist(err) || strings.Contains(strings.ToLower(err.Error()), "404") || strings.Contains(strings.ToLower(err.Error()), "not exist") || strings.Contains(strings.ToLower(err.Error()), "not found") || strings.Contains(strings.ToLower(err.Error()), "nosuchkey"))
}

func TestAppendAggregateCSVCreatesThenAppends(t *testing.T) {
	uploader := &fakeTOSUploader{}
	config := publishConfig{bucket: "bucket", prefix: "prefix"}
	row1 := []map[string]string{{"row_id": "run1:case", "status": "passed", "schema_version": "1.0"}}
	if err := appendAggregateCSV(uploader, config, row1); err != nil {
		t.Fatal(err)
	}
	uri := config.aggregateURI()
	if len(uploader.appends) != 1 || uploader.objects[uri] == "" {
		t.Fatalf("expected first append create, got %#v", uploader)
	}
	if !strings.Contains(uploader.objects[uri], "platform_commit") {
		t.Fatalf("header missing platform_commit: %s", uploader.objects[uri])
	}
	row2 := []map[string]string{{"row_id": "run2:case", "status": "failed", "schema_version": "1.0"}}
	if err := appendAggregateCSV(uploader, config, row2); err != nil {
		t.Fatal(err)
	}
	if len(uploader.appends) != 2 {
		t.Fatalf("appends=%d", len(uploader.appends))
	}
	body := uploader.objects[uri]
	if strings.Count(body, "schema_version") != 1 {
		t.Fatalf("header should appear once, body=%s", body)
	}
	if !strings.Contains(body, "run1:case") || !strings.Contains(body, "run2:case") {
		t.Fatalf("missing rows: %s", body)
	}
}

func TestUpsertAggregateRowsReplacesByRowID(t *testing.T) {
	existing := []map[string]string{{"row_id": "a", "status": "old"}, {"row_id": "b", "status": "keep"}}
	incoming := []map[string]string{{"row_id": "a", "status": "new"}, {"row_id": "c", "status": "add"}}
	got := upsertAggregateRows(existing, incoming)
	if len(got) != 3 {
		t.Fatalf("len=%d want 3", len(got))
	}
	if got[0]["status"] != "new" {
		t.Fatalf("row a status=%q", got[0]["status"])
	}
	if got[2]["row_id"] != "c" {
		t.Fatalf("expected append c, got %#v", got[2])
	}
}

func TestWriteReadAggregateCSVRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.csv")
	rows := []map[string]string{{
		"schema_version": "1.0",
		"row_id":         "run:case",
		"run_id":         "run",
		"testcase":       "case",
		"status":         "passed",
		"platform":       "aibrix",
		"ttft_mean_ms":   "12.5",
	}}
	if err := writeAggregateCSV(path, rows); err != nil {
		t.Fatal(err)
	}
	got, err := readAggregateCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0]["row_id"] != "run:case" || got[0]["ttft_mean_ms"] != "12.5" {
		t.Fatalf("unexpected %#v", got)
	}
}

func TestInferTopologyAndRouter(t *testing.T) {
	if got := inferTopology("aibrix-pd-4p4d-multinode-r8"); got != "4p4d-multinode" {
		t.Fatalf("topology=%q", got)
	}
	if got := inferTopology("aibrix-pd-4p4d-singlenode-r8"); got != "4p4d-singlenode" {
		t.Fatalf("topology=%q", got)
	}
	if got := inferTopology("dynamo-v1.2.1-qwen3-8b-round-robin-4p8d-multinode-r8"); got != "4p8d-multinode" {
		t.Fatalf("topology=%q", got)
	}
	if got := inferTopology("llmd-pd-8p4d-multinode-r16"); got != "8p4d-multinode" {
		t.Fatalf("topology=%q", got)
	}
	if got := inferTopology("aibrix-pd-8p8d-r8"); got != "8p8d" {
		t.Fatalf("topology=%q", got)
	}
	if got := inferRouter("dynamo-v1.2.1-qwen3-8b-round-robin-4p4d-multinode-r8"); got != "round-robin" {
		t.Fatalf("router=%q", got)
	}
	if got := inferRouter("llmd-pd-4p4d-multinode-r8"); got != "pd" {
		t.Fatalf("router=%q", got)
	}
	if got := inferRouter("wan21-t2v-14b-mixed"); got != "" {
		t.Fatalf("router=%q, want empty without routing metadata", got)
	}
}

func TestInferEngineVersionForDynamoRelease(t *testing.T) {
	tests := []struct {
		version string
		want    string
	}{
		{version: "v1.2.1", want: "0.21.0"},
		{version: "v1.3.1", want: "0.23.0"},
		{version: "v1.4.0", want: "0.26.0"},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			if got := inferEngineVersion(nil, "dynamo", tt.version); got != tt.want {
				t.Fatalf("inferEngineVersion(dynamo, %q) = %q, want %q", tt.version, got, tt.want)
			}
		})
	}
}

func TestBuildAggregateRowsSeriesLabelAndCommit(t *testing.T) {
	t.Setenv("BENCHMARK_GATEWAY_COMMIT", "0123456789abcdef0123456789abcdef01234567")

	const benchmarkPath = "testdata/benchmarks/routing/qwen3-8b-tc-rt-02-pd-4p4d-singlenode-r8-p1000.yaml"
	aibrix, dynamo, llmd := "aibrix", "dynamo", "llmd"
	scenario := &resolver.Scenario{
		Name: "routing-compare-qwen3-8b-4p4d-singlenode",
		Tests: []resolver.Test{
			{Name: "aibrix-pd-4p4d-singlenode-r8", Provider: &aibrix, Version: "v0.6.0", ResolvedCommit: "abcdef1234567890", Engine: resolver.Engine{Type: "vllm"}, BenchmarkKind: "vllm-bench", Benchmark: benchmarkPath},
			{Name: "dynamo-v1.2.1-qwen3-8b-round-robin-4p4d-singlenode-r16", Provider: &dynamo, Version: "v1.2.1", Engine: resolver.Engine{Type: "vllm"}, BenchmarkKind: "vllm-bench", Benchmark: benchmarkPath},
			{Name: "llmd-pd-4p4d-singlenode-r8", Provider: &llmd, Engine: resolver.Engine{Type: "vllm"}, BenchmarkKind: "vllm-bench", Benchmark: benchmarkPath},
		},
	}
	// Every case has a result path. The Dynamo and llm-d directories hold a
	// Gateway Pod snapshot that must not replace the router named in the test case.
	resultPaths := map[string]string{}
	for name, snapshot := range map[string]string{
		"aibrix": "",
		"dynamo": "spec:\n  containers:\n    - env:\n        - name: ROUTING_ALGORITHM\n          value: random\n",
		"llmd":   "spec:\n  containers:\n    - env:\n        - name: ROUTING_ALGORITHM\n          value: random\n",
	} {
		caseDir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(filepath.Join(caseDir, "resource-yaml"), 0755); err != nil {
			t.Fatal(err)
		}
		if snapshot != "" {
			if err := os.WriteFile(filepath.Join(caseDir, "resource-yaml", "gateway-pod-0.yaml"), []byte(snapshot), 0644); err != nil {
				t.Fatal(err)
			}
		}
		resultPaths[name] = filepath.Join(caseDir, "bench_results.json")
	}
	summary := scenarioSummary{Results: []scenarioCaseResult{
		{TestCase: "aibrix-pd-4p4d-singlenode-r8", Status: "passed", Version: "v0.6.0", ResolvedCommit: "abcdef1234567890", ResultPath: resultPaths["aibrix"], Metrics: map[string]any{"request_rate": 8, "num_prompts": 1000, "mean_ttft_ms": 1.5}},
		{TestCase: "dynamo-v1.2.1-qwen3-8b-round-robin-4p4d-singlenode-r16", Status: "passed", Version: "v1.2.1", ResultPath: resultPaths["dynamo"], Metrics: map[string]any{"request_rate": 16}},
		{TestCase: "llmd-pd-4p4d-singlenode-r8", Status: "failed", ResultPath: resultPaths["llmd"]},
	}}
	startedAt := time.Date(2026, time.August, 5, 3, 6, 37, 0, time.FixedZone("CST", 8*60*60))
	rows, err := buildAggregateRows(scenario, summary, "run-1", publishConfig{bucket: "b", prefix: "p"}, startedAt, startedAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0]["run_date"] != "2026-08-05" {
		t.Fatalf("run_date=%q", rows[0]["run_date"])
	}
	if rows[0]["series_label"] != "Aibrix v0.6.0 + vllm 0.22.0 + pd" {
		t.Fatalf("aibrix series_label=%q", rows[0]["series_label"])
	}
	if rows[0]["platform_commit"] != "abcdef1" {
		t.Fatalf("aibrix platform_commit=%q", rows[0]["platform_commit"])
	}
	if rows[0]["topology"] != "4p4d-singlenode" {
		t.Fatalf("topology=%q", rows[0]["topology"])
	}
	if rows[1]["series_label"] != "Dynamo v1.2.1 + vllm 0.21.0 + round-robin" {
		t.Fatalf("dynamo series_label=%q", rows[1]["series_label"])
	}
	if rows[2]["platform_version"] != "main" {
		t.Fatalf("llmd platform_version=%q want main", rows[2]["platform_version"])
	}
	if rows[2]["series_label"] != "Llmd main + vllm 0.23.0 + pd" {
		t.Fatalf("llmd series_label=%q", rows[2]["series_label"])
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "benchmark_metrics.csv")
	if err := writeAggregateCSV(path, rows); err != nil {
		t.Fatal(err)
	}
	got, err := readAggregateCSV(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[0]["platform_commit"]; !ok {
		t.Fatalf("missing platform_commit column in round-trip")
	}
	if got[0]["run_date"] != "2026-08-05" {
		t.Fatalf("round-trip run_date=%q", got[0]["run_date"])
	}
	header := aggregateCSVHeader
	found := false
	for _, h := range header {
		if h == "platform_commit" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("platform_commit missing from aggregateCSVHeader")
	}
}

func TestBuildAggregateRowsLabelsMainCommit(t *testing.T) {
	const gatewayCommit = "9aa8b21ef6053dc19dde76f71552247b82f93630"
	t.Setenv("BENCHMARK_GATEWAY_COMMIT", gatewayCommit)

	aibrix := "aibrix"
	scenario := &resolver.Scenario{
		Name: "aibrix-routing-qwen3-8b-4p4d-multinode",
		Tests: []resolver.Test{{
			Name:          "aibrix-pd-4p4d-multinode-r8",
			Provider:      &aibrix,
			Engine:        resolver.Engine{Type: "vllm"},
			BenchmarkKind: "vllm-bench",
			Benchmark:     "testdata/benchmarks/routing/qwen3-8b-tc-rt-02-pd-4p4d-multinode-r8-p1000.yaml",
		}},
	}
	summary := scenarioSummary{Results: []scenarioCaseResult{{
		TestCase:       "aibrix-pd-4p4d-multinode-r8",
		Status:         "passed",
		ResolvedCommit: gatewayCommit,
		Metrics:        map[string]any{"request_rate": 8},
	}}}

	rows, err := buildAggregateRows(
		scenario,
		summary,
		"run-prebuilt",
		publishConfig{bucket: "b", prefix: "p"},
		time.Now(),
		time.Now(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	if rows[0]["platform_version"] != "main" {
		t.Fatalf("platform_version=%q", rows[0]["platform_version"])
	}
	if rows[0]["platform_commit"] != "9aa8b21" {
		t.Fatalf("platform_commit=%q", rows[0]["platform_commit"])
	}
	const wantLabel = "Aibrix main@9aa8b21 + vllm 0.22.0 + pd"
	if rows[0]["series_label"] != wantLabel {
		t.Fatalf("series_label=%q, want %q", rows[0]["series_label"], wantLabel)
	}
}

func TestBuildAggregateRowsPrefixRepetitionWorkloadFields(t *testing.T) {
	dir := t.TempDir()
	withPrefixArgs := filepath.Join(dir, "prefix.yaml")
	if err := os.WriteFile(withPrefixArgs, []byte(`
kind: vllm-bench
vllmArgs:
  prefix-repetition-num-prefixes: 20
  prefix-repetition-prefix-len: 6000
  prefix-repetition-suffix-len: 2000
  prefix-repetition-output-len: 1024
`), 0644); err != nil {
		t.Fatal(err)
	}
	withoutPrefixArgs := filepath.Join(dir, "plain.yaml")
	if err := os.WriteFile(withoutPrefixArgs, []byte(`
kind: vllm-bench
vllmArgs:
  num-prompts: 1000
`), 0644); err != nil {
		t.Fatal(err)
	}

	aibrix := "aibrix"
	scenario := &resolver.Scenario{
		Name: "aibrix-routing-qwen3-8b-4p4d-multinode",
		Tests: []resolver.Test{
			{Name: "aibrix-pd-4p4d-multinode-r8", Provider: &aibrix, Engine: resolver.Engine{Type: "vllm"}, BenchmarkKind: "vllm-bench", Benchmark: withPrefixArgs},
			{Name: "aibrix-pd-4p4d-multinode-r16", Provider: &aibrix, Engine: resolver.Engine{Type: "vllm"}, BenchmarkKind: "vllm-bench", Benchmark: withoutPrefixArgs},
		},
	}
	summary := scenarioSummary{Results: []scenarioCaseResult{
		{TestCase: "aibrix-pd-4p4d-multinode-r8", Status: "passed", Metrics: map[string]any{"request_rate": 8}},
		{TestCase: "aibrix-pd-4p4d-multinode-r16", Status: "passed", Metrics: map[string]any{"request_rate": 16}},
	}}

	rows, err := buildAggregateRows(
		scenario,
		summary,
		"run-workload",
		publishConfig{bucket: "b", prefix: "p"},
		time.Now(),
		time.Now(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d", len(rows))
	}
	want := map[string]string{
		"num_prefixes": "20",
		"prefix_len":   "6000",
		"suffix_len":   "2000",
		"output_len":   "1024",
	}
	for key, value := range want {
		if rows[0][key] != value {
			t.Fatalf("rows[0][%s]=%q, want %q", key, rows[0][key], value)
		}
		if rows[1][key] != "" {
			t.Fatalf("rows[1][%s]=%q, want empty", key, rows[1][key])
		}
	}
}

func TestBuildAggregateRowsTextMetadata(t *testing.T) {
	const configuredWorkload = "vllmArgs:\n  model: qwen3-32b\n  dataset-name: prefix_repetition\n"
	for _, tc := range []struct {
		name, kind, declaredKind, config, resultModel, engine, model, workload, wantError string
	}{
		{name: "result model takes precedence", kind: "vllm-bench", config: configuredWorkload, resultModel: "served-model", engine: " vllm ", model: "served-model", workload: "prefix_repetition"},
		{name: "configured model and engine", kind: "vllm-bench", config: configuredWorkload, engine: "sglang", model: "qwen3-32b", workload: "prefix_repetition"},
		{name: "driver defaults to random", kind: "vllm-bench", config: "vllmArgs:\n  model: qwen3-32b\n", engine: "vllm", model: "qwen3-32b", workload: "random"},
		{name: "failed run without metrics", kind: "vllm-bench", config: configuredWorkload, engine: "vllm", model: "qwen3-32b", workload: "prefix_repetition"},
		{name: "explicit empty dataset", kind: "vllm-bench", config: "vllmArgs:\n  model: qwen3-32b\n  dataset-name: \"\"\n", engine: "vllm", wantError: "vllmArgs.dataset-name"},
		{name: "invalid dataset type", kind: "vllm-bench", config: "vllmArgs:\n  model: qwen3-32b\n  dataset-name: 123\n", engine: "vllm", wantError: "vllmArgs.dataset-name"},
		{name: "missing config", kind: "vllm-bench", resultModel: "served-model", engine: "vllm", wantError: "read benchmark config"},
		{name: "invalid config", kind: "vllm-bench", config: "vllmArgs: [", resultModel: "served-model", engine: "vllm", wantError: "parse benchmark config"},
		{name: "missing args", kind: "vllm-bench", config: "kind: vllm-bench\n", engine: "vllm", wantError: "missing vllmArgs"},
		{name: "missing kind", config: configuredWorkload, engine: "vllm", wantError: "missing benchmark kind"},
		{name: "unsupported kind", kind: "other-bench", config: configuredWorkload, engine: "vllm", wantError: "unsupported benchmark kind"},
		{name: "conflicting kinds", kind: "vllm-bench", declaredKind: "vllm-omni-bench", config: configuredWorkload, engine: "vllm", wantError: "conflicting benchmark kinds"},
		{name: "missing engine", kind: "vllm-bench", config: configuredWorkload, wantError: "missing engine.type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			benchmarkPath := filepath.Join(t.TempDir(), "benchmark.yaml")
			if tc.config != "" {
				if err := os.WriteFile(benchmarkPath, []byte(tc.config), 0644); err != nil {
					t.Fatal(err)
				}
			}
			provider := "aibrix"
			testCase := resolver.Test{
				Name: "text", Provider: &provider, Version: "v0.6.0",
				BenchmarkKind: firstNonEmpty(tc.declaredKind, tc.kind), Benchmark: benchmarkPath,
				Engine: resolver.Engine{Type: tc.engine},
			}
			scenario := &resolver.Scenario{Name: "text", Tests: []resolver.Test{testCase}}
			var metrics map[string]any
			if tc.resultModel != "" {
				metrics = map[string]any{"model_id": tc.resultModel}
			}
			summary := scenarioSummary{Results: []scenarioCaseResult{{
				TestCase: testCase.Name, BenchmarkKind: tc.kind,
				Status: "failed", Metrics: metrics,
			}}}
			rows, err := buildAggregateRows(scenario, summary, "text-run", publishConfig{}, time.Now(), time.Now())
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), testCase.Name) {
					t.Fatalf("error=%v, want %q and testcase name", err, tc.wantError)
				}
				if rows != nil {
					t.Fatalf("invalid metadata produced rows: %v", rows)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows=%d, want 1", len(rows))
			}
			engine := strings.TrimSpace(tc.engine)
			engineColumn, engineVersion, label := engine, "", "Aibrix v0.6.0 + "+engine
			if engine == "vllm" {
				engineColumn, engineVersion, label = "vllm-0.22.0", "0.22.0", "Aibrix v0.6.0 + vllm 0.22.0"
			}
			for key, want := range map[string]string{
				"model": tc.model, "workload": tc.workload, "engine": engineColumn,
				"engine_version": engineVersion, "series_label": label,
			} {
				if got := rows[0][key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestBuildAggregateRowsMissingTestCase(t *testing.T) {
	scenario := &resolver.Scenario{Name: "video"}
	summary := scenarioSummary{Results: []scenarioCaseResult{{TestCase: "unknown"}}}
	rows, err := buildAggregateRows(scenario, summary, "run", publishConfig{}, time.Now(), time.Now())
	if err == nil || !strings.Contains(err.Error(), `testcase "unknown"`) {
		t.Fatalf("error=%v, want missing testcase configuration", err)
	}
	if rows != nil {
		t.Fatalf("missing testcase configuration produced rows: %v", rows)
	}
}

func TestMaybeUpdateAggregateCSVInvalidMetadata(t *testing.T) {
	scenario := &resolver.Scenario{Name: "video", Tests: []resolver.Test{
		{Name: "valid", BenchmarkKind: "vllm-omni-bench", Engine: resolver.Engine{Type: "vllm-omni"}},
		{Name: "invalid", Engine: resolver.Engine{Type: "vllm-omni"}},
	}}
	summary := scenarioSummary{Results: []scenarioCaseResult{
		{TestCase: "valid", BenchmarkKind: "vllm-omni-bench", Status: "failed"},
		{TestCase: "invalid", Status: "failed"},
	}}
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			uploader := &fakeTOSUploader{}
			config := publishConfig{strict: strict}
			err := maybeUpdateAggregateCSV(t, uploader, config, scenario, summary, "run", time.Now(), time.Now())
			if strict {
				if err == nil || !strings.Contains(err.Error(), `missing benchmark kind for testcase "invalid"`) {
					t.Fatalf("error=%v, want missing benchmark kind", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(uploader.appends) != 0 {
				t.Fatalf("invalid metadata appended partial CSV rows: %v", uploader.appends)
			}
		})
	}
}

func TestBuildAggregateRowsVideoMetadataAndMetrics(t *testing.T) {
	const singleSpec = `[{"width":512,"height":480,"num_frames":17,"num_inference_steps":20,"fps":16,"completed_requests":2,"failed_requests":0}]`
	const mixedSpecs = `[{"width":512,"height":480,"num_frames":17,"num_inference_steps":20,"fps":16,"completed_requests":1,"failed_requests":0},{"width":832,"height":480,"num_frames":81,"num_inference_steps":20,"fps":16,"completed_requests":0,"failed_requests":1}]`
	for _, tc := range []struct {
		name, engine, groups, workload string
	}{
		{"same specs", "vllm-omni", singleSpec, "homogeneous_video"},
		{"mixed specs including failed requests", "vllm-omni", mixedSpecs, "heterogeneous_video"},
		{"different declared engine", "sglang", singleSpec, "homogeneous_video"},
		{"whitespace in declaration", " vllm ", singleSpec, "homogeneous_video"},
		{"missing groups", "vllm", "", ""},
		{"empty groups", "vllm", "[]", ""},
		{"null groups", "vllm", "null", ""},
		{"invalid groups type", "vllm", "{}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use JSON-decoded values, as CollectMetrics does for actual runs.
			var metrics map[string]any
			if err := json.Unmarshal([]byte(`{
				"model":"served-video","completed_requests":2,"failed_requests":1,
				"latency_mean":1.25,"latency_p99":2.0,"throughput_qps":0.5,
				"upstream_revision":"client-revision"
			}`), &metrics); err != nil {
				t.Fatal(err)
			}
			if tc.groups != "" {
				var groups any
				if err := json.Unmarshal([]byte(tc.groups), &groups); err != nil {
					t.Fatal(err)
				}
				metrics["groups"] = groups
			}
			provider := "aibrix"
			testCase := resolver.Test{
				Name: "video-round-robin", Provider: &provider, Version: "v0.6.0",
				BenchmarkKind: "vllm-omni-bench", Engine: resolver.Engine{Type: tc.engine},
				Gateway: resolver.Gateway{Env: map[string]string{"ROUTING_ALGORITHM": "round-robin"}},
			}
			scenario := &resolver.Scenario{Name: "video", Tests: []resolver.Test{testCase}}
			summary := scenarioSummary{Results: []scenarioCaseResult{{
				TestCase: testCase.Name, BenchmarkKind: testCase.BenchmarkKind,
				Status: "failed", Metrics: metrics,
			}}}
			rows, err := buildAggregateRows(scenario, summary, "video-run", publishConfig{}, time.Now(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows=%d, want 1", len(rows))
			}
			engine := strings.TrimSpace(tc.engine)
			label := "Aibrix v0.6.0 + round-robin"
			if engine != "" {
				label = "Aibrix v0.6.0 + " + engine + " + round-robin"
			}
			for key, want := range map[string]string{
				"model": "served-video", "workload": tc.workload, "engine": engine,
				"engine_version": "", "series_label": label, "completed": "2", "failed": "1",
				"e2el_mean_ms": "1250", "e2el_p99_ms": "2000", "request_throughput": "0.5",
				"ttft_mean_ms": "",
			} {
				if got := rows[0][key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}

			// A failed run with no metrics must not manufacture a workload/model.
			summary.Results[0].Metrics = nil
			rows, err = buildAggregateRows(scenario, summary, "video-run", publishConfig{}, time.Now(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows=%d, want 1 for failed run without metrics", len(rows))
			}
			row := rows[0]
			for _, key := range []string{"model", "workload", "engine_version", "completed", "e2el_mean_ms"} {
				if row[key] != "" {
					t.Errorf("missing metrics produced %s=%q", key, row[key])
				}
			}
			if row["engine"] != engine || row["series_label"] != label {
				t.Fatalf("declared deployment metadata lost after failure: %v", row)
			}
		})
	}
}

func TestBuildAggregateRowsVideoRouter(t *testing.T) {
	const prefixCache = "spec:\n  containers:\n    - env:\n        - name: ROUTING_ALGORITHM\n          value: prefix-cache\n"
	const random = "spec:\n  containers:\n    - env:\n        - name: ROUTING_ALGORITHM\n          value: random\n"
	for _, tc := range []struct {
		name, declared, want string
		snapshots            []string
	}{
		{name: "declared routing", declared: " random ", want: "random"},
		{name: "recorded routing", snapshots: []string{prefixCache}, want: "prefix-cache"},
		{name: "matching gateway replicas", snapshots: []string{prefixCache, prefixCache}, want: "prefix-cache"},
		{name: "missing routing"},
		{name: "conflicting gateway replicas", snapshots: []string{prefixCache, random}},
		{name: "invalid snapshot", snapshots: []string{"spec: ["}},
		{name: "missing environment", snapshots: []string{"spec:\n  containers: []\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resultPath := filepath.Join(t.TempDir(), "bench_results.json")
			resourceDir := filepath.Join(filepath.Dir(resultPath), "resource-yaml")
			if err := os.MkdirAll(resourceDir, 0755); err != nil {
				t.Fatal(err)
			}
			for index, snapshot := range tc.snapshots {
				path := filepath.Join(resourceDir, fmt.Sprintf("gateway-pod-%d.yaml", index))
				if err := os.WriteFile(path, []byte(snapshot), 0644); err != nil {
					t.Fatal(err)
				}
			}
			provider := "aibrix"
			testCase := resolver.Test{
				Name: "video-pd", Provider: &provider, BenchmarkKind: "vllm-omni-bench",
				Engine:  resolver.Engine{Type: "vllm-omni"},
				Gateway: resolver.Gateway{Env: map[string]string{"ROUTING_ALGORITHM": tc.declared}},
			}
			scenario := &resolver.Scenario{Name: "video", Tests: []resolver.Test{testCase}}
			summary := scenarioSummary{Results: []scenarioCaseResult{{
				TestCase: testCase.Name, BenchmarkKind: testCase.BenchmarkKind,
				ResultPath: resultPath, Status: "passed",
			}}}
			rows, err := buildAggregateRows(scenario, summary, "video-run", publishConfig{}, time.Now(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows=%d, want 1", len(rows))
			}
			if rows[0]["router"] != tc.want {
				t.Fatalf("router=%q, want %q", rows[0]["router"], tc.want)
			}
			label := "Aibrix main + vllm-omni"
			if tc.want != "" {
				label += " + " + tc.want
			}
			if rows[0]["series_label"] != label {
				t.Fatalf("series_label=%q, want %q", rows[0]["series_label"], label)
			}
		})
	}
}
