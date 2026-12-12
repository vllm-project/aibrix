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

package utils

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestServingConfigFromArgs_FlagSpellingsAndAllowlist(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		tokens []string
		want   string
		wantOK bool
	}{
		{
			name:   "no args returns unavailable",
			engine: "vllm",
			tokens: nil,
			want:   "",
			wantOK: false,
		},
		{
			name:   "parsed args without allowlisted flags return default",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "meta-llama/Llama-3.1-8B-Instruct", "--port", "8000", "--max-model-len", "8192"},
			want:   "default",
			wantOK: true,
		},
		{
			name:   "vLLM short aliases, underscore spelling, and equals syntax",
			engine: "vllm",
			tokens: []string{"python3", "-m", "vllm.entrypoints.openai.api_server", "-tp", "2", "--pipeline_parallel_size=2", "--data-parallel-size", "1", "-q", "AWQ", "--kv_cache_dtype=fp8_e4m3"},
			want:   "tp2-pp2-awq-kv-fp8-e4m3",
			wantOK: true,
		},
		{
			name:   "default parallelisms and auto kv-cache omitted",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "--tensor-parallel-size", "1", "--pipeline-parallel-size", "1", "--data-parallel-size", "1", "--quantization", "none", "--kv-cache-dtype", "auto"},
			want:   "default",
			wantOK: true,
		},
		{
			name:   "SGLang flags with speculative decoding",
			engine: "sglang",
			tokens: []string{"python3", "-m", "sglang.launch_server", "--tp-size", "4", "--dp-size=2", "--quantization", "fp8", "--speculative-algorithm", "EAGLE", "--kv-cache-dtype", "fp8_e5m2"},
			want:   "tp4-dp2-fp8-kv-fp8-e5m2-spec",
			wantOK: true,
		},
		{
			name:   "unknown quantization and unknown kv-cache-dtype collapse to other",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "--tp", "2", "--quantization", "my-custom-experimental-quant", "--kv-cache-dtype", "custom_fp6"},
			want:   "other-kv-other", // "--tp" is SGLang-only; vLLM uses "-tp" or "--tensor-parallel-size"
			wantOK: true,
		},
		{
			name:   "unknown quantization with valid -tp flag",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "-tp", "2", "--quantization", "my-custom-quant"},
			want:   "tp2-other",
			wantOK: true,
		},
		{
			name:   "repeated flags keep last value",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "-tp", "2", "--tensor-parallel-size", "4", "--quantization", "awq", "--quantization=fp8"},
			want:   "tp4-fp8",
			wantOK: true,
		},
		{
			name:   "vLLM speculative config JSON",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "-tp", "2", "--speculative-config", `{"method":"ngram","num_speculative_tokens":5}`},
			want:   "tp2-spec",
			wantOK: true,
		},
		{
			name:   "empty speculative config JSON is not enabled",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "--speculative-config", "{}"},
			want:   "default",
			wantOK: true,
		},
		{
			name:   "unlabeled SGLang pod detects SGLang flags without engine label",
			engine: "unknown",
			tokens: []string{"python3", "-m", "sglang.launch_server", "--tp-size", "4", "--speculative-algorithm", "EAGLE"},
			want:   "tp4-spec",
			wantOK: true,
		},
		{
			name:   "unlabeled SGLang pod infers sglang for --tp flag",
			engine: "",
			tokens: []string{"python3", "-m", "sglang.launch_server", "--tp", "4"},
			want:   "tp4",
			wantOK: true,
		},
		{
			name:   "dangling value-taking flags do not emit false quantization or spec",
			engine: "vllm",
			tokens: []string{"vllm", "serve", "m", "--quantization", "--port", "8000", "--speculative-config"},
			want:   "default",
			wantOK: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ServingConfigFromArgs(tc.tokens, tc.engine)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestServingConfigFromArgsMap_ModelClaim(t *testing.T) {
	got, ok := ServingConfigFromArgsMap(map[string]string{
		"-tp":                 "2",
		"--quantization":      "awq_marlin",
		"--max-model-len":     "16384",
		"--speculative_model": "org/draft-model",
	}, "vllm")
	require.True(t, ok)
	require.Equal(t, "tp2-awq-marlin-spec", got)

	// Empty ModelClaim engineConfig.args returns "default" (distinguished from unavailable).
	got, ok = ServingConfigFromArgsMap(nil, "vllm")
	require.True(t, ok)
	require.Equal(t, "default", got)

	// SGLang ModelClaim args.
	got, ok = ServingConfigFromArgsMap(map[string]string{
		"--tp-size":               "4",
		"--speculative-algorithm": "EAGLE",
	}, "sglang")
	require.True(t, ok)
	require.Equal(t, "tp4-spec", got)
}

func TestServingConfigFromPod_MultiContainerShellAndNoArgs(t *testing.T) {
	t.Run("multi-container pod skips sidecars and picks engine container", func(t *testing.T) {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "llama-0",
				Labels: map[string]string{"model.aibrix.ai/port": "8000"},
			},
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:    "istio-proxy",
						Command: []string{"pilot-agent", "proxy", "sidecar"},
					},
					{
						Name:    "aibrix-runtime",
						Command: []string{"aibrix-runtime", "--port", "8080"},
					},
					{
						Name:    "vllm-openai",
						Command: []string{"vllm", "serve", "meta-llama/Llama-3.1-8B-Instruct"},
						Args:    []string{"--tensor-parallel-size", "2", "--quantization", "awq"},
						Ports:   []v1.ContainerPort{{ContainerPort: 8000}},
					},
				},
			},
		}
		got, ok := ServingConfigFromPod(pod, "vllm")
		require.True(t, ok)
		require.Equal(t, "tp2-awq", got)
	})

	t.Run("shell-wrapped engine command is parsed", func(t *testing.T) {
		pod := &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:    "engine",
						Command: []string{"/bin/bash", "-c", `vllm serve m --tensor-parallel-size 4 --speculative-config '{"method":"ngram"}'`},
					},
				},
			},
		}
		got, ok := ServingConfigFromPod(pod, "vllm")
		require.True(t, ok)
		require.Equal(t, "tp4-spec", got)
	})

	t.Run("pod with no container command or args returns unavailable", func(t *testing.T) {
		pod := &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{{Name: "engine", Image: "vllm/vllm-openai:latest"}},
			},
		}
		got, ok := ServingConfigFromPod(pod, "vllm")
		require.False(t, ok)
		require.Equal(t, "", got)
	})

	t.Run("sidecar args do not mask empty engine container", func(t *testing.T) {
		pod := &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{Name: "istio-proxy", Command: []string{"pilot-agent", "proxy", "sidecar"}},
					{Name: "vllm-openai", Image: "vllm/vllm-openai:latest"},
				},
			},
		}
		got, ok := ServingConfigFromPod(pod, "vllm")
		require.False(t, ok)
		require.Equal(t, "", got)
	})

	t.Run("single aibrix-runtime sidecar container returns unavailable", func(t *testing.T) {
		pod := &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{Name: "aibrix-runtime", Command: []string{"aibrix-runtime", "--port", "8080"}},
				},
			},
		}
		got, ok := ServingConfigFromPod(pod, "")
		require.False(t, ok)
		require.Equal(t, "", got)
	})

	t.Run("compound shell wrapper isolates engine command segment", func(t *testing.T) {
		pod := &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{
						Name:    "engine",
						Command: []string{"/bin/bash", "-e", "-c", "pip install -q foo && vllm serve m -tp 2"},
					},
				},
			},
		}
		got, ok := ServingConfigFromPod(pod, "vllm")
		require.True(t, ok)
		require.Equal(t, "tp2", got)
	})
}

func TestGPUTypeFromLabelsNodeAndPodSpec(t *testing.T) {
	require.Equal(t, "nvidia-h100-80gb-hbm3", GPUTypeFromLabels(map[string]string{
		"nvidia.com/gpu.product":           "NVIDIA-H100-80GB-HBM3",
		"node.kubernetes.io/instance-type": "p5.48xlarge",
	}))
	require.Equal(t, "nvidia-l4", GPUTypeFromLabels(map[string]string{
		"cloud.google.com/gke-accelerator": "nvidia-l4",
	}))
	// Explicit-only GPUTypeFromLabels does not treat bare instance-type as a GPU SKU.
	require.Equal(t, "", GPUTypeFromLabels(map[string]string{
		"node.kubernetes.io/instance-type": "m5.large",
	}))
	require.Equal(t, "", GPUTypeFromLabels(map[string]string{"kubernetes.io/os": "linux"}))

	// CPU node with instance-type only -> "" (never mislabeled as a GPU SKU).
	cpuNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "cpu-node",
			Labels: map[string]string{"node.kubernetes.io/instance-type": "m5.large"},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("4"),
			},
		},
	}
	require.Equal(t, "", GPUTypeFromNode(cpuNode))

	// GPU node without NFD/GFD labels falls back to instance-type because it advertises nvidia.com/gpu.
	gpuInstanceNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-node",
			Labels: map[string]string{"node.kubernetes.io/instance-type": "g2-standard-8"},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
			},
		},
	}
	require.Equal(t, "g2-standard-8", GPUTypeFromNode(gpuInstanceNode))

	// NVIDIA MIG node without GFD labels also advertises an accelerator resource.
	migNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "mig-node",
			Labels: map[string]string{"node.kubernetes.io/instance-type": "a3-highgpu-8g"},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName("nvidia.com/mig-3g.40gb"): resource.MustParse("2"),
			},
		},
	}
	require.Equal(t, "a3-highgpu-8g", GPUTypeFromNode(migNode))

	// Pod NodeSelector fallback: explicit GPU key works without resource request;
	// instance-type selector only applies when the pod requests an accelerator.
	podSel := &v1.Pod{
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-tesla-t4"},
		},
	}
	require.Equal(t, "nvidia-tesla-t4", PodGPUTypeFromSpec(podSel))

	cpuPodSel := &v1.Pod{
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{"node.kubernetes.io/instance-type": "m5.large"},
			Containers:   []v1.Container{{Name: "app"}},
		},
	}
	require.Equal(t, "", PodGPUTypeFromSpec(cpuPodSel))

	gpuPodSel := &v1.Pod{
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{"node.kubernetes.io/instance-type": "p5.48xlarge"},
			Containers: []v1.Container{{
				Name: "vllm",
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{v1.ResourceName("nvidia.com/gpu"): resource.MustParse("8")},
				},
			}},
		},
	}
	require.Equal(t, "p5.48xlarge", PodGPUTypeFromSpec(gpuPodSel))

	// Explicit GPU key in required NodeAffinity beats instance-type in NodeSelector.
	migPodBoth := &v1.Pod{
		Spec: v1.PodSpec{
			NodeSelector: map[string]string{"node.kubernetes.io/instance-type": "a3-highgpu-8g"},
			Affinity: &v1.Affinity{
				NodeAffinity: &v1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
						NodeSelectorTerms: []v1.NodeSelectorTerm{
							{
								MatchExpressions: []v1.NodeSelectorRequirement{
									{
										Key:      "nvidia.com/gpu.product",
										Operator: v1.NodeSelectorOpIn,
										Values:   []string{"NVIDIA-H100-80GB-HBM3"},
									},
								},
							},
						},
					},
				},
			},
			Containers: []v1.Container{{
				Name: "vllm",
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{v1.ResourceName("nvidia.com/mig-1g.5gb"): resource.MustParse("1")},
				},
			}},
		},
	}
	require.Equal(t, "nvidia-h100-80gb-hbm3", PodGPUTypeFromSpec(migPodBoth))

	// Pod required NodeAffinity single-value In term.
	podAff := &v1.Pod{
		Spec: v1.PodSpec{
			Affinity: &v1.Affinity{
				NodeAffinity: &v1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
						NodeSelectorTerms: []v1.NodeSelectorTerm{
							{
								MatchExpressions: []v1.NodeSelectorRequirement{
									{
										Key:      "nvidia.com/gpu.product",
										Operator: v1.NodeSelectorOpIn,
										Values:   []string{"NVIDIA A100-SXM4-80GB"},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	require.Equal(t, "nvidia-a100-sxm4-80gb", PodGPUTypeFromSpec(podAff))

	// Multi-value In term does not pin a single GPU type -> "".
	podMulti := &v1.Pod{
		Spec: v1.PodSpec{
			Affinity: &v1.Affinity{
				NodeAffinity: &v1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
						NodeSelectorTerms: []v1.NodeSelectorTerm{
							{
								MatchExpressions: []v1.NodeSelectorRequirement{
									{
										Key:      "nvidia.com/gpu.product",
										Operator: v1.NodeSelectorOpIn,
										Values:   []string{"NVIDIA-H100", "NVIDIA-L4"},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	require.Equal(t, "", PodGPUTypeFromSpec(podMulti))
}
