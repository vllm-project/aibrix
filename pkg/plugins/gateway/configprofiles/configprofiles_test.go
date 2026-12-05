/*
Copyright 2025 The Aibrix Team.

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

package configprofiles

import (
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func int64Ptr(v int64) *int64 {
	return &v
}

func intPtr(v int) *int {
	return &v
}

const randomRoutingStrategy = "random"

func TestParseModelConfig(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantErr bool
	}{
		{
			name: "empty",
			json: "",
		},
		{
			name: "single profile",
			json: `{"profiles":{"default":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":2048}}}}`,
		},
		{
			name: "multiple profiles with defaultProfile",
			json: `{"defaultProfile":"pd","profiles":{"default":{"routingStrategy":"random","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096}},"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":2048}}}}`,
		},
		{
			name: "with routingConfig",
			json: `{"profiles":{"default":{"routingStrategy":"pd","routingConfig":{"key":"value"}}}}`,
		},
		{
			name: "with auto profile hints in routingConfig",
			json: `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"random"},"large":{"routingStrategy":"pd","routingConfig":{"promptTokensGte":8192}}}}`,
		},
		{
			name:    "invalid json",
			json:    `{`,
			wantErr: true,
		},
		{
			name:    "no profiles",
			json:    `{}`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseModelConfig(tt.json)
			if tt.wantErr {
				if err == nil || cfg != nil {
					t.Errorf("ParseModelConfig() expected error, got cfg=%v err=%v", cfg, err)
				}
				return
			}
			if err != nil {
				t.Errorf("ParseModelConfig() err=%v", err)
				return
			}
			if tt.json != "" && cfg == nil {
				t.Errorf("ParseModelConfig() expected config for non-empty input")
			}
		})
	}
}

func TestResolveConfigForRequestAutoProfileRoutingConfigHints(t *testing.T) {
	configJSON := `{
		"defaultProfile":"default",
		"profiles":{
			"default":{"routingStrategy":"random"},
			"large-input":{"routingStrategy":"pd","routingConfig":{"promptTokensGte":8192}},
			"offline-generation":{"routingStrategy":"throughput","routingConfig":{"maxTokensGte":2048}},
			"combined":{"routingStrategy":"least-request","routingConfig":{"promptTokensGte":8192,"maxTokensGte":2048}},
			"broad-short-input":{"routingStrategy":"least-request","routingConfig":{"promptTokensLt":2048}},
			"narrow-short-input":{"routingStrategy":"least-latency","routingConfig":{"promptTokensLt":512}},
			"broad-short-output":{"routingStrategy":"least-request","routingConfig":{"maxTokensLt":4096}},
			"narrow-short-output":{"routingStrategy":"random","routingConfig":{"maxTokensLt":1024}}
		}
	}`
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod1",
			Namespace:   "default",
			Annotations: map[string]string{constants.ModelAnnoConfig: configJSON},
		},
	}

	tests := []struct {
		name          string
		headerProfile string
		features      RequestFeatures
		wantProfile   string
		wantName      string
	}{
		{
			name:          "concrete profile bypasses auto selection",
			headerProfile: "offline-generation",
			features:      RequestFeatures{PromptTokens: intPtr(9000)},
			wantProfile:   "throughput",
			wantName:      "offline-generation",
		},
		{
			name:          "auto selects prompt token profile",
			headerProfile: "auto",
			features:      RequestFeatures{PromptTokens: intPtr(9000)},
			wantProfile:   "pd",
			wantName:      "large-input",
		},
		{
			name:          "auto selects max token profile",
			headerProfile: "auto",
			features:      RequestFeatures{MaxTokens: int64Ptr(2048)},
			wantProfile:   "throughput",
			wantName:      "offline-generation",
		},
		{
			name:          "auto selects more specific matching profile",
			headerProfile: "auto",
			features:      RequestFeatures{PromptTokens: intPtr(9000), MaxTokens: int64Ptr(2048)},
			wantProfile:   "least-request",
			wantName:      "combined",
		},
		{
			name:          "auto falls back when no profile hints match",
			headerProfile: "auto",
			features:      RequestFeatures{PromptTokens: intPtr(2048)},
			wantProfile:   randomRoutingStrategy,
			wantName:      "default",
		},
		{
			name:          "auto selects narrower prompt token upper bound",
			headerProfile: "auto",
			features:      RequestFeatures{PromptTokens: intPtr(100)},
			wantProfile:   "least-latency",
			wantName:      "narrow-short-input",
		},
		{
			name:          "auto selects narrower max token upper bound",
			headerProfile: "auto",
			features:      RequestFeatures{MaxTokens: int64Ptr(512)},
			wantProfile:   randomRoutingStrategy,
			wantName:      "narrow-short-output",
		},
		{
			name:          "auto does not match prompt token hint when prompt tokens are unknown",
			headerProfile: "auto",
			features:      RequestFeatures{},
			wantProfile:   randomRoutingStrategy,
			wantName:      "default",
		},
		{
			name:          "case insensitive auto value",
			headerProfile: " AUTO ",
			features:      RequestFeatures{PromptTokens: intPtr(9000)},
			wantProfile:   "pd",
			wantName:      "large-input",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile, name, locked := ResolveConfigForRequest([]*v1.Pod{pod}, tt.headerProfile, tt.features)
			if profile == nil {
				t.Fatal("ResolveConfigForRequest() profile = nil")
			}
			if profile.RoutingStrategy != tt.wantProfile {
				t.Errorf("ResolveConfigForRequest().RoutingStrategy = %s, want %s", profile.RoutingStrategy, tt.wantProfile)
			}
			if name != tt.wantName {
				t.Errorf("ResolveConfigForRequest() name = %q, want %q", name, tt.wantName)
			}
			if locked != "" {
				t.Errorf("ResolveConfigForRequest() locked = %q, want empty", locked)
			}
		})
	}
}

func TestResolveConfigForRequestConcreteProfileFallbackName(t *testing.T) {
	configJSON := `{
		"defaultProfile":"default",
		"profiles":{
			"default":{"routingStrategy":"random"},
			"pd":{"routingStrategy":"pd"}
		}
	}`
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{constants.ModelAnnoConfig: configJSON}}}

	profile, name, _ := ResolveConfigForRequest([]*v1.Pod{pod}, "missing", RequestFeatures{})
	if profile == nil {
		t.Fatal("ResolveConfigForRequest() profile = nil")
	}
	if profile.RoutingStrategy != randomRoutingStrategy {
		t.Errorf("ResolveConfigForRequest().RoutingStrategy = %s, want %s", profile.RoutingStrategy, randomRoutingStrategy)
	}
	if name != "default" {
		t.Errorf("ResolveConfigForRequest() name = %q, want default", name)
	}
}

func TestResolveConfigForRequestAutoFallbacks(t *testing.T) {
	tests := []struct {
		name        string
		configJSON  string
		wantProfile string
		wantName    string
	}{
		{
			name:        "missing auto selection hints use default profile",
			configJSON:  `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd"}}}`,
			wantProfile: randomRoutingStrategy,
			wantName:    "default",
		},
		{
			name:        "invalid routingConfig hint is ignored",
			configJSON:  `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd","routingConfig":"invalid"}}}`,
			wantProfile: randomRoutingStrategy,
			wantName:    "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{constants.ModelAnnoConfig: tt.configJSON}}}
			profile, name, _ := ResolveConfigForRequest([]*v1.Pod{pod}, "auto", RequestFeatures{PromptTokens: intPtr(2)})
			if profile == nil {
				t.Fatal("ResolveConfigForRequest() profile = nil")
			}
			if profile.RoutingStrategy != tt.wantProfile {
				t.Errorf("ResolveConfigForRequest().RoutingStrategy = %s, want %s", profile.RoutingStrategy, tt.wantProfile)
			}
			if name != tt.wantName {
				t.Errorf("ResolveConfigForRequest() name = %q, want %q", name, tt.wantName)
			}
		})
	}
}

func TestResolveConfigForRequestDoesNotApplyAuthoritativePolicy(t *testing.T) {
	configJSON := `{
		"authoritativeRoutingPolicy":true,
		"defaultProfile":"default",
		"profiles":{
			"default":{"routingStrategy":"least-request","routingConfig":{"marker":"default"}},
			"batch":{"routingStrategy":"throughput","routingConfig":{"promptTokensGte":1,"marker":"batch"}}
		}
	}`
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{constants.ModelAnnoConfig: configJSON}}}

	cfg := ResolveModelConfig([]*v1.Pod{pod})
	if cfg == nil {
		t.Fatal("ResolveModelConfig() = nil")
	}
	if !cfg.AuthoritativeRoutingPolicy {
		t.Fatal("ResolveModelConfig().AuthoritativeRoutingPolicy = false, want true")
	}

	profile, name, locked := ResolveConfigForRequest([]*v1.Pod{pod}, "batch", RequestFeatures{PromptTokens: intPtr(100)})
	if profile == nil {
		t.Fatal("ResolveForRequest() profile = nil")
	}
	if profile.RoutingStrategy != "throughput" {
		t.Errorf("ResolveForRequest().RoutingStrategy = %s, want throughput", profile.RoutingStrategy)
	}
	if !strings.Contains(string(profile.RoutingConfig), `"marker":"batch"`) {
		t.Errorf("ResolveForRequest().RoutingConfig = %s, want batch profile config", profile.RoutingConfig)
	}
	if name != "batch" {
		t.Errorf("ResolveForRequest() name = %q, want batch", name)
	}
	if locked != "" {
		t.Errorf("ResolveForRequest() locked = %q, want empty", locked)
	}
}

func TestGetProfile(t *testing.T) {
	json := `{"defaultProfile":"pd","profiles":{"default":{"routingStrategy":"random","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096}},"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":2048}}}}`

	cfg, err := ParseModelConfig(json)
	if err != nil || cfg == nil {
		t.Fatalf("ParseModelConfig failed: %v", err)
	}

	if p := cfg.GetProfile("pd"); p == nil || p.RoutingStrategy != "pd" {
		t.Errorf("GetProfile(pd) = %v, want routingStrategy=pd", p)
	}
	if p := cfg.GetProfile(""); p == nil || p.RoutingStrategy != "pd" {
		t.Errorf("GetProfile(\"\") should use defaultProfile, got %v", p)
	}
	if p := cfg.GetProfile("default"); p == nil || p.RoutingStrategy != "random" {
		t.Errorf("GetProfile(default) = %v", p)
	}
	// nonexistent profile falls back to defaultProfile
	if p := cfg.GetProfile("nonexistent"); p == nil || p.RoutingStrategy != "pd" {
		t.Errorf("GetProfile(nonexistent) should fall back to default, got %v", p)
	}
}

func TestGetProfile_NoDefault(t *testing.T) {
	// No defaultProfile set; falls back to "default"
	json := `{"profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd"}}}`

	cfg, err := ParseModelConfig(json)
	if err != nil || cfg == nil {
		t.Fatalf("ParseModelConfig failed: %v", err)
	}

	// Empty/unknown name should use "default" (implied default)
	if p := cfg.GetProfile(""); p == nil || p.RoutingStrategy != "random" {
		t.Errorf("GetProfile(\"\") with no defaultProfile should use \"default\", got %v", p)
	}
}

func TestResolveProfileFromPod(t *testing.T) {
	configJSON := `{"defaultProfile":"pd","profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMaxLength":2048}}}}`

	podWithAnno := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod1",
			Namespace:   "default",
			Annotations: map[string]string{constants.ModelAnnoConfig: configJSON},
		},
	}
	podNoAnno := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default"},
	}

	tests := []struct {
		name          string
		pod           *v1.Pod
		headerProfile string
		wantProfile   string
	}{
		{"nil pod", nil, "", ""},
		{"pod without anno", podNoAnno, "", ""},
		{"pod with anno, no header", podWithAnno, "", "pd"},
		{"pod with anno, header pd", podWithAnno, "pd", "pd"},
		{"pod with anno, header default", podWithAnno, "default", "random"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := ResolveProfileFromPod(tt.pod, tt.headerProfile)
			if tt.wantProfile == "" {
				if p != nil {
					t.Errorf("ResolveProfileFromPod() = %v, want nil", p)
				}
				return
			}
			if p == nil {
				t.Errorf("ResolveProfileFromPod() = nil, want profile with routingStrategy=%s", tt.wantProfile)
				return
			}
			if p.RoutingStrategy != tt.wantProfile {
				t.Errorf("ResolveProfileFromPod().RoutingStrategy = %s, want %s", p.RoutingStrategy, tt.wantProfile)
			}
		})
	}
}

func TestResolveProfileFrom(t *testing.T) {
	modelConfig := `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request"},"cache-friendly":{"routingStrategy":"prefix-cache"}}}`
	annoConfig := `{"defaultProfile":"pd","profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd"}}}`
	podWithAnno := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        "pod1",
		Annotations: map[string]string{constants.ModelAnnoConfig: annoConfig},
	}}
	podNoAnno := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}}

	tests := []struct {
		name          string
		modelConfig   string
		pod           *v1.Pod
		headerProfile string
		wantProfile   string
	}{
		{"model config, no header", modelConfig, podNoAnno, "", "least-request"},
		{"model config, header picks a profile", modelConfig, podNoAnno, "cache-friendly", "prefix-cache"},
		{"model config, unknown header falls back to its default", modelConfig, podNoAnno, "missing", "least-request"},
		{"model config is not merged with the pod annotation", modelConfig, podWithAnno, "pd", "least-request"},
		{"model config wins over the pod annotation", modelConfig, podWithAnno, "", "least-request"},
		{"model config without a pod", modelConfig, nil, "cache-friendly", "prefix-cache"},
		{"no model config uses the pod annotation", "", podWithAnno, "", "pd"},
		{"invalid model config uses the pod annotation", "{", podWithAnno, "default", "random"},
		{"no config anywhere", "", podNoAnno, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := ResolveProfileFrom(tt.modelConfig, tt.pod, tt.headerProfile)
			if tt.wantProfile == "" {
				if p != nil {
					t.Errorf("ResolveProfileFrom() = %v, want nil", p)
				}
				return
			}
			if p == nil {
				t.Fatalf("ResolveProfileFrom() = nil, want profile with routingStrategy=%s", tt.wantProfile)
			}
			if p.RoutingStrategy != tt.wantProfile {
				t.Errorf("ResolveProfileFrom().RoutingStrategy = %s, want %s", p.RoutingStrategy, tt.wantProfile)
			}
		})
	}
}

func TestResolveModelConfigFrom(t *testing.T) {
	modelConfig := `{"lockedRoutingStrategy":"random","defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request"}}}`
	podWithAnno := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        "pod1",
		Annotations: map[string]string{constants.ModelAnnoConfig: `{"defaultProfile":"pd","profiles":{"pd":{"routingStrategy":"pd"}}}`},
	}}
	podNoAnno := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}}

	tests := []struct {
		name         string
		modelConfig  string
		pods         []*v1.Pod
		wantStrategy string // routingStrategy of the default profile; "" wants no config
		wantLocked   string
	}{
		{"model config without annotated pods", modelConfig, []*v1.Pod{podNoAnno}, "least-request", "random"},
		{"model config wins over pod annotations", modelConfig, []*v1.Pod{podNoAnno, podWithAnno}, "least-request", "random"},
		{"model config without pods", modelConfig, nil, "least-request", "random"},
		{"no model config uses the first annotated pod", "", []*v1.Pod{podNoAnno, podWithAnno}, "pd", ""},
		{"blank model config uses pod annotations", "  ", []*v1.Pod{podWithAnno}, "pd", ""},
		{"invalid model config uses pod annotations", `{"profiles":`, []*v1.Pod{podWithAnno}, "pd", ""},
		{"no config anywhere", "", []*v1.Pod{podNoAnno}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := ResolveModelConfigFrom(tt.modelConfig, tt.pods)
			if tt.wantStrategy == "" {
				if cfg != nil {
					t.Errorf("ResolveModelConfigFrom() = %v, want nil", cfg)
				}
				return
			}
			if cfg == nil {
				t.Fatal("ResolveModelConfigFrom() = nil, want a config")
			}
			if p := cfg.GetProfile(""); p == nil || p.RoutingStrategy != tt.wantStrategy {
				t.Errorf("ResolveModelConfigFrom() default profile = %v, want routingStrategy=%s", p, tt.wantStrategy)
			}
			if cfg.LockedRoutingStrategy != tt.wantLocked {
				t.Errorf("ResolveModelConfigFrom().LockedRoutingStrategy = %q, want %q", cfg.LockedRoutingStrategy, tt.wantLocked)
			}
		})
	}
}

// The gateway resolves a model-level config for every pod of every request in
// the PD router, so the same config JSON is parsed once and then shared.
func TestModelLevelConfigIsParsedOnce(t *testing.T) {
	modelConfig := `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request"}}}`
	first := ResolveModelConfigFrom(modelConfig, nil)
	if first == nil {
		t.Fatal("ResolveModelConfigFrom() = nil, want a config")
	}
	if again := ResolveModelConfigFrom(modelConfig, nil); again != first {
		t.Error("ResolveModelConfigFrom() parsed the same config again")
	}
	if p := ResolveProfileFrom(modelConfig, nil, ""); p == nil || p.RoutingStrategy != "least-request" {
		t.Errorf("ResolveProfileFrom() = %v, want routingStrategy=least-request", p)
	}
}

func BenchmarkResolveProfileFromModelConfig(b *testing.B) {
	modelConfig := `{"defaultProfile":"pd","profiles":{"pd":{"routingStrategy":"pd","routingConfig":` +
		`{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096,"combined":true}}}}`
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if ResolveProfileFrom(modelConfig, nil, "") == nil {
			b.Fatal("no profile")
		}
	}
}

func TestParseModelConfigWithRoutingConfig(t *testing.T) {
	jsonStr := `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"pd","routingConfig":{"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096,"combined":true,"prefillScorePolicy":"least_request","decodeScorePolicy":"least_request"}}}}`
	cfg, err := ParseModelConfig(jsonStr)
	if err != nil {
		t.Fatalf("ParseModelConfig() err=%v", err)
	}
	profile := cfg.GetProfile("default")
	if profile == nil {
		t.Fatal("GetProfile(default) = nil")
	}
	if profile.RoutingStrategy != "pd" {
		t.Errorf("RoutingStrategy = %s, want pd", profile.RoutingStrategy)
	}
	if profile.RoutingConfig == nil {
		t.Fatal("RoutingConfig = nil, want non-nil")
	}
	if !strings.Contains(string(profile.RoutingConfig), "promptLenBucketMaxLength") {
		t.Errorf("RoutingConfig should contain promptLenBucketMaxLength, got %s", string(profile.RoutingConfig))
	}
	if !strings.Contains(string(profile.RoutingConfig), "prefillScorePolicy") || !strings.Contains(string(profile.RoutingConfig), "decodeScorePolicy") {
		t.Errorf("RoutingConfig should carry PD score policy fields, got %s", string(profile.RoutingConfig))
	}
}

func TestParseModelConfigWithTTFTThreshold(t *testing.T) {
	jsonStr := `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"least-request","ttftThresholdS":3}}}`
	cfg, err := ParseModelConfig(jsonStr)
	if err != nil {
		t.Fatalf("ParseModelConfig() err=%v", err)
	}
	profile := cfg.GetProfile("default")
	if profile == nil {
		t.Fatal("GetProfile(default) = nil")
	}
	if profile.TTFTThresholdS != 3 {
		t.Errorf("TTFTThresholdS = %d, want 3", profile.TTFTThresholdS)
	}
}

func TestParseModelConfigWithoutRoutingConfig(t *testing.T) {
	// Profiles without routingConfig still work
	jsonStr := `{"defaultProfile":"default","profiles":{"default":{"routingStrategy":"pd"}}}`
	cfg, err := ParseModelConfig(jsonStr)
	if err != nil {
		t.Fatalf("ParseModelConfig() err=%v", err)
	}
	profile := cfg.GetProfile("default")
	if profile == nil {
		t.Fatal("GetProfile(default) = nil")
	}
	if profile.RoutingStrategy != "pd" {
		t.Errorf("RoutingStrategy = %s, want pd", profile.RoutingStrategy)
	}
	if profile.RoutingConfig != nil {
		t.Errorf("RoutingConfig = %s, want nil", string(profile.RoutingConfig))
	}
}

func TestResolveConfig(t *testing.T) {
	podWithAnno := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod1",
			Namespace:   "default",
			Annotations: map[string]string{constants.ModelAnnoConfig: `{"defaultProfile":"pd","profiles":{"default":{"routingStrategy":"random"},"pd":{"routingStrategy":"pd"}}}`},
		},
	}
	podWithLock := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod2",
			Namespace:   "default",
			Annotations: map[string]string{constants.ModelAnnoConfig: `{"lockedRoutingStrategy":"pd","profiles":{"burst":{"routingStrategy":"random"}}}`},
		},
	}
	podWithBoth := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod3",
			Namespace:   "default",
			Annotations: map[string]string{constants.ModelAnnoConfig: `{"lockedRoutingStrategy":"pd","defaultProfile":"default","profiles":{"default":{"routingStrategy":"random"}}}`},
		},
	}
	podNoAnno := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod4", Namespace: "default"}}
	podInvalid := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod5", Namespace: "default", Annotations: map[string]string{constants.ModelAnnoConfig: `{`}}}

	tests := []struct {
		name          string
		pods          []*v1.Pod
		headerProfile string
		wantProfile   string
		wantLocked    string
	}{
		{"no pods", nil, "", "", ""},
		{"pod without annotation", []*v1.Pod{podNoAnno}, "", "", ""},
		{"profile only", []*v1.Pod{podWithAnno}, "", "pd", ""},
		{"profile selected by header", []*v1.Pod{podWithAnno}, "default", "random", ""},
		{"lock without resolvable profile", []*v1.Pod{podWithLock}, "", "", "pd"},
		{"profile and lock together", []*v1.Pod{podWithBoth}, "", "random", "pd"},
		{"invalid config skipped", []*v1.Pod{podInvalid, podWithAnno}, "", "pd", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile, locked := ResolveConfig(tt.pods, tt.headerProfile)
			if tt.wantProfile == "" {
				if profile != nil {
					t.Errorf("ResolveConfig() profile = %v, want nil", profile)
				}
			} else {
				if profile == nil {
					t.Fatalf("ResolveConfig() profile = nil, want routingStrategy=%s", tt.wantProfile)
				}
				if profile.RoutingStrategy != tt.wantProfile {
					t.Errorf("ResolveConfig().profile.RoutingStrategy = %s, want %s", profile.RoutingStrategy, tt.wantProfile)
				}
			}
			if locked != tt.wantLocked {
				t.Errorf("ResolveConfig() locked = %q, want %q", locked, tt.wantLocked)
			}
		})
	}
}

func TestParseModelConfigSessionLimits(t *testing.T) {
	tests := []struct {
		name         string
		json         string
		wantErr      string
		wantRPS      float64
		wantInflight int64
	}{
		{
			name:    "session rps only, including a fractional value",
			json:    `{"profiles":{"default":{"requestsPerSecondPerSession":0.5}}}`,
			wantRPS: 0.5,
		},
		{
			name:         "session inflight only",
			json:         `{"profiles":{"default":{"requestsInflightPerSession":2}}}`,
			wantInflight: 2,
		},
		{
			name:         "both session fields without model limits",
			json:         `{"profiles":{"default":{"requestsPerSecondPerSession":5,"requestsInflightPerSession":3}}}`,
			wantRPS:      5,
			wantInflight: 3,
		},
		{
			name:         "both bounds: session limits at or under the model limits",
			json:         `{"profiles":{"default":{"requestsPerSecond":10,"requestsPerSecondPerSession":10,"requestsInflight":4,"requestsInflightPerSession":2}}}`,
			wantRPS:      10,
			wantInflight: 2,
		},
		{
			name:    "session rps above model rps is rejected",
			json:    `{"profiles":{"default":{"requestsPerSecond":5,"requestsPerSecondPerSession":5.1,"requestsInflight":4}}}`,
			wantErr: `profile "default": requestsPerSecondPerSession (5.1) must be <= requestsPerSecond (5)`,
		},
		{
			name:    "session inflight above model inflight is rejected",
			json:    `{"profiles":{"default":{"requestsInflight":2,"requestsInflightPerSession":3}}}`,
			wantErr: `profile "default": requestsInflightPerSession (3) must be <= requestsInflight (2)`,
		},
		{
			name:    "both session limits above the model limits are rejected",
			json:    `{"profiles":{"default":{"requestsPerSecond":5,"requestsPerSecondPerSession":10,"requestsInflight":2,"requestsInflightPerSession":4}}}`,
			wantErr: `profile "default": requestsPerSecondPerSession (10) must be <= requestsPerSecond (5); profile "default": requestsInflightPerSession (4) must be <= requestsInflight (2)`,
		},
		{
			name:    "replica-rps-only profile has no load-time clamp",
			json:    `{"profiles":{"default":{"requestsPerSecondPerReplica":2,"requestsPerSecondPerSession":5}}}`,
			wantRPS: 5,
		},
		{
			name:    "negative session rps is rejected",
			json:    `{"profiles":{"default":{"requestsPerSecondPerSession":-1}}}`,
			wantErr: `profile "default": requestsPerSecondPerSession (-1) must be >= 0`,
		},
		{
			name:    "negative session inflight is rejected",
			json:    `{"profiles":{"default":{"requestsInflightPerSession":-1}}}`,
			wantErr: `profile "default": requestsInflightPerSession (-1) must be >= 0`,
		},
		{
			name:    "one invalid profile rejects the whole config",
			json:    `{"profiles":{"default":{"requestsPerSecondPerSession":5},"strict":{"requestsInflightPerSession":-1}}}`,
			wantErr: `profile "strict": requestsInflightPerSession (-1) must be >= 0`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseModelConfig(tt.json)
			if tt.wantErr != "" {
				if err == nil || cfg != nil {
					t.Fatalf("ParseModelConfig() expected error, got cfg=%v err=%v", cfg, err)
				}
				if err.Error() != tt.wantErr {
					t.Fatalf("ParseModelConfig() err=%q, want %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseModelConfig() err=%v", err)
			}
			profile := cfg.GetProfile("default")
			if profile == nil {
				t.Fatal("GetProfile(default) = nil")
			}
			if profile.RequestsPerSecondPerSession != tt.wantRPS {
				t.Errorf("RequestsPerSecondPerSession = %g, want %g", profile.RequestsPerSecondPerSession, tt.wantRPS)
			}
			if profile.RequestsInflightPerSession != tt.wantInflight {
				t.Errorf("RequestsInflightPerSession = %d, want %d", profile.RequestsInflightPerSession, tt.wantInflight)
			}
		})
	}
}
