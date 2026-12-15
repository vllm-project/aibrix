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
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// buildOmniPodManifest supplies video inputs to the existing benchmark pod lifecycle.
func buildOmniPodManifest(config *vllmBenchConfig) ([]byte, error) {
	// Namespace creation uses the existing shell helper.
	labelName := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	for _, name := range []string{config.Namespace, config.PodName} {
		if len(name) > 63 || !labelName.MatchString(name) {
			return nil, fmt.Errorf("namespace and podName must be lowercase DNS labels of at most 63 characters")
		}
	}
	filename := config.Artifacts.ResultFilename
	if filename == "" || filename == "." || filename == ".." || filepath.Base(filename) != filename {
		return nil, fmt.Errorf("artifacts.resultFilename must be a filename without directories")
	}
	if strings.TrimSpace(config.Image) == "" {
		return nil, fmt.Errorf("vllm-omni-bench requires image")
	}
	tracePath, ok := config.VLLMArgs["trace-file"].(string)
	if !ok || tracePath == "" {
		return nil, fmt.Errorf("benchmark config requires vllmArgs.trace-file")
	}
	trace, err := os.ReadFile(tracePath)
	if err != nil {
		return nil, fmt.Errorf("read vllmArgs.trace-file: %w", err)
	}
	if len(bytes.TrimSpace(trace)) == 0 || len(trace) > 900*1024 {
		return nil, fmt.Errorf("vllmArgs.trace-file must be nonempty and at most 900 KiB for ConfigMap transport")
	}

	allowed := map[string]bool{
		"base-url": true, "endpoint": true, "model": true, "num-prompts": true, "request-rate": true,
		"max-concurrency": true, "arrival-seed": true, "trace-file": true,
		"video-job-timeout": true, "video-poll-interval": true, "extra-body": true,
	}
	keys := make([]string, 0, len(config.VLLMArgs))
	for key := range config.VLLMArgs {
		if !allowed[key] {
			return nil, fmt.Errorf("unsupported video benchmark argument vllmArgs.%s", key)
		}
		if key != "trace-file" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	args := []string{"/opt/benchmark/vllm_omni_benchmark.py",
		"--trace-file", "/workload/trace.jsonl",
		"--output-file", filepath.Join("/tmp", filename),
		"--warmup-requests", strconv.Itoa(config.WarmupRequests)}
	for _, key := range keys {
		value := config.VLLMArgs[key]
		switch value.(type) {
		case string, int, float64:
			args = append(args, "--"+key, fmt.Sprint(value))
		default:
			return nil, fmt.Errorf("vllmArgs.%s must be a scalar string or number (quote JSON values)", key)
		}
	}
	configMapName := config.PodName + "-input"
	container := map[string]any{
		"name": config.PodName, "image": config.Image,
		"command": []string{"python"}, "args": args,
		"env": []map[string]string{{"name": "PYTHONUNBUFFERED", "value": "1"}},
		"volumeMounts": []map[string]any{
			{"name": "workload", "mountPath": "/workload", "readOnly": true},
		},
	}
	if len(config.PodResources) > 0 {
		container["resources"] = config.PodResources
	}
	return yaml.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "List",
		"items": []map[string]any{
			{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]string{"name": configMapName, "namespace": config.Namespace},
				"data":     map[string]string{"trace.jsonl": string(trace)},
			},
			{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": map[string]string{"name": config.PodName, "namespace": config.Namespace},
				"spec": map[string]any{
					"restartPolicy": "Never",
					"hostNetwork":   true,
					"dnsPolicy":     "ClusterFirstWithHostNet",
					"containers":    []map[string]any{container},
					"volumes": []map[string]any{
						{"name": "workload", "configMap": map[string]string{"name": configMapName}},
					},
				},
			},
		},
	})
}
