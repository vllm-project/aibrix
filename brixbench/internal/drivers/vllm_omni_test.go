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

package drivers

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOmniConfigResolvesTraceAndRuntimeEndpoint(t *testing.T) {
	t.Setenv("BASE_URL", "http://resolved-gateway:10080")
	t.Setenv("BENCHMARK_NAMESPACE", "video-case")
	t.Setenv("BENCHMARK_POD_NAME", "video-client")
	dir := t.TempDir()
	trace := []byte("{\"prompt\":\"literal $(touch never)\"}\n")
	if err := os.WriteFile(filepath.Join(dir, "trace.jsonl"), trace, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "workload.yaml")
	configYAML := "kind: vllm-omni-bench\nimage: omni:test\nwarmupRequests: 2\nartifacts:\n  resultFilename: video.json\n  logDir: logs\nvllmArgs:\n  model: video\n  base-url: http://old-gateway:10080\n  trace-file: trace.jsonl\n"
	if err := os.WriteFile(path, []byte(configYAML), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := loadBenchmarkConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	applyRuntimeOverrides(config)
	if config.VLLMArgs["base-url"] != "http://resolved-gateway:10080" || config.Namespace != "video-case" || config.PodName != "video-client" {
		t.Fatalf("runtime overrides not applied: %+v", config)
	}
	if config.VLLMArgs["trace-file"] != filepath.Join(dir, "trace.jsonl") {
		t.Fatalf("trace path not relative to config: %v", config.VLLMArgs["trace-file"])
	}
	if config.Artifacts.ResultFilename != "video.json" || config.Artifacts.LogDir != "logs" || config.WarmupRequests != 2 {
		t.Fatalf("shared artifact/warmup settings lost: %+v", config)
	}
	if _, exists := config.VLLMArgs["random-input-len"]; exists {
		t.Fatal("video workload inherited text defaults")
	}
	if _, err := buildPodManifest(config); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BENCHMARK_NAMESPACE", "$(touch never)")
	applyRuntimeOverrides(config)
	if _, err := buildPodManifest(config); err == nil {
		t.Fatal("invalid namespace accepted")
	}
}

func TestOmniManifestTransportsTraceAndArgsWithoutShell(t *testing.T) {
	extra := `{"negative_prompt":"$HOME $(touch never) ` + "`literal`" + `"}`
	trace := "{\"prompt\":\"quotes ' \\\" and $(literal)\"}\n"
	tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
	if err := os.WriteFile(tracePath, []byte(trace), 0600); err != nil {
		t.Fatal(err)
	}
	config := &vllmBenchConfig{
		Kind: "vllm-omni-bench", Image: "omni:test", Namespace: "case", PodName: "client",
		WarmupRequests: 3,
		VLLMArgs: map[string]any{"model": "video", "base-url": "http://gateway:10080",
			"endpoint": "/v1/videos/sync", "extra-body": extra, "max-concurrency": 4, "trace-file": tracePath},
	}
	config.applyDefaults()
	config.Artifacts.ResultFilename = "video.json"
	data, err := buildPodManifest(config)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind string            `yaml:"kind"`
			Data map[string]string `yaml:"data"`
			Spec struct {
				Containers []struct {
					Command []string `yaml:"command"`
					Args    []string `yaml:"args"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"items"`
	}
	if err := yaml.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || list.Items[0].Kind != "ConfigMap" || list.Items[0].Data["trace.jsonl"] != trace {
		t.Fatalf("unexpected workload transport:\n%s", data)
	}
	container := list.Items[1].Spec.Containers[0]
	if !reflect.DeepEqual(container.Command, []string{"python"}) {
		t.Fatalf("unexpected command: %v", container.Command)
	}
	found := map[string]bool{}
	expected := map[string]string{"--extra-body": extra, "--output-file": "/tmp/video.json",
		"--warmup-requests": "3", "--trace-file": "/workload/trace.jsonl", "--endpoint": "/v1/videos/sync"}
	for i, arg := range container.Args {
		if value, ok := expected[arg]; ok {
			found[arg] = container.Args[i+1] == value
		}
	}
	if len(found) != len(expected) || strings.Contains(string(data), "hostPath:") {
		t.Fatalf("unexpected args or mounts:\n%s", data)
	}
	for arg, valid := range found {
		if !valid {
			t.Errorf("incorrect argument %s", arg)
		}
	}
	config.VLLMArgs["width"] = 999
	if _, err := buildPodManifest(config); err == nil {
		t.Fatal("accepted global override of heterogeneous request widths")
	}
}

func TestOmniCollectsFailedRunResults(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "client.log")
	log := "error quoting __AIBRIX_BENCH_RESULTS_BEGIN__\n__AIBRIX_BENCH_RESULTS_BEGIN__\n{\"completed_requests\":1,\"failed_requests\":2,\"prompt\":\"__AIBRIX_BENCH_RESULTS_END__\"}\n__AIBRIX_BENCH_RESULTS_END__\n"
	if err := os.WriteFile(logPath, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	driver := NewVLLMBenchDriver()
	driver.resultsPath = filepath.Join(dir, "bench_results.json")
	if err := persistBenchResultsFromLog(logPath, driver.ResultPath()); err != nil {
		t.Fatal(err)
	}
	metrics, err := driver.CollectMetrics()
	if err != nil || metrics["failed_requests"] != float64(2) {
		t.Fatalf("lost partial results: %v, %v", metrics, err)
	}
}
