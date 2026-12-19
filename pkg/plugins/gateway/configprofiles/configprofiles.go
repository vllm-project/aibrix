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

// Package configprofiles parses the model.aibrix.ai/config annotation (or ConfigMap)
// and supports multiple named profiles selectable at runtime via config-profile header.
// See docs/source/designs/model-config-profiles.rst for the design.
package configprofiles

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
)

const (
	// DefaultProfileName is used when defaultProfile is not set in the JSON.
	DefaultProfileName = "default"
)

// ModelConfigProfile holds gateway options for a single profile.
type ModelConfigProfile struct {
	RoutingStrategy string          `json:"routingStrategy"`
	RoutingConfig   json.RawMessage `json:"routingConfig,omitempty"`
	// RequestsPerSecond caps the aggregate request rate for the model across all
	// replicas. Superseded by RequestsPerSecondPerReplica when both are set.
	RequestsPerSecond int64 `json:"requestsPerSecond,omitempty"`
	// RequestsPerSecondPerReplica sets a per-replica request-per-second limit; the gateway
	// multiplies it by the model's current routable replica count to derive the effective
	// aggregate rate, so throughput scales automatically with replica count. Takes
	// precedence over RequestsPerSecond when both are set. Supports fractional values
	// (e.g. 0.5) for sub-1 rps limits, expressed as "1 request every N seconds".
	RequestsPerSecondPerReplica float64 `json:"requestsPerSecondPerReplica,omitempty"`
	// RequestsInflight caps the number of concurrent (in-flight) requests allowed on a
	// single replica. Unlike RequestsPerSecond this is enforced per pod, not as an
	// aggregate, so it needs no replica-count scaling.
	RequestsInflight int64 `json:"requestsInflight,omitempty"`
	// RequestsPerSecondPerSession caps the request rate of a single session key
	// for this model and profile. Zero means unset. Supports fractional values
	// (e.g. 0.5), like RequestsPerSecondPerReplica. When RequestsPerSecond is also
	// set, this must be <= RequestsPerSecond at config load.
	RequestsPerSecondPerSession float64 `json:"requestsPerSecondPerSession,omitempty"`
	// RequestsInflightPerSession caps the number of concurrent (in-flight) requests
	// a single session key may have for this model and profile. Zero means unset.
	// When RequestsInflight is also set, this must be <= RequestsInflight at config load.
	RequestsInflightPerSession int64 `json:"requestsInflightPerSession,omitempty"`
	// TTFTThresholdS overrides AIBRIX_TTFT_THRESHOLD_S for requests routed with this
	// profile: the time-to-first-token threshold, in seconds, above which the gateway
	// classifies the first token as delayed. Zero or unset keeps the env default.
	TTFTThresholdS int64 `json:"ttftThresholdS,omitempty"`
}

// autoProfileRoutingConfig holds request-local profile selection hints embedded
// in each profile's routingConfig.
type autoProfileRoutingConfig struct {
	PromptTokensGte *int   `json:"promptTokensGte,omitempty"`
	PromptTokensLt  *int   `json:"promptTokensLt,omitempty"`
	MaxTokensGte    *int64 `json:"maxTokensGte,omitempty"`
	MaxTokensLt     *int64 `json:"maxTokensLt,omitempty"`
}

// RequestFeatures are the request attributes used by automatic profile selection.
type RequestFeatures struct {
	PromptTokens *int
	MaxTokens    *int64
}

// ModelConfigProfiles is the root JSON structure from model.aibrix.ai/config.
type ModelConfigProfiles struct {
	// LockedRoutingStrategy, when set, pins the routing strategy model-wide.
	// It takes precedence over the routing-strategy request header, the per-profile
	// routingStrategy and the ROUTING_ALGORITHM environment variable.
	LockedRoutingStrategy string `json:"lockedRoutingStrategy,omitempty"`
	// AuthoritativeRoutingPolicy makes model configuration authoritative for
	// request routing. When true, the gateway ignores application-supplied routing
	// controls and omits routing diagnostics from the client response while
	// preserving its internally generated routing headers.
	AuthoritativeRoutingPolicy bool                          `json:"authoritativeRoutingPolicy,omitempty"`
	DefaultProfile             string                        `json:"defaultProfile"`
	Profiles                   map[string]ModelConfigProfile `json:"profiles"`
}

// GetProfile returns the profile for the given name, or the default profile.
// Falls back to defaultProfile/"default" when the requested profile does not exist.
// Returns nil only if no default profile exists.
func (c *ModelConfigProfiles) GetProfile(name string) *ModelConfigProfile {
	if name != "" {
		if p := c.GetProfileExact(name); p != nil {
			return p
		}
	}
	// Fall back to default
	if name = c.DefaultProfile; name == "" {
		name = DefaultProfileName
	}
	return c.GetProfileExact(name)
}

// GetProfileExact returns the named profile without falling back.
func (c *ModelConfigProfiles) GetProfileExact(name string) *ModelConfigProfile {
	if p, ok := c.Profiles[name]; ok {
		return &p
	}
	return nil
}

// DefaultProfileOrName returns defaultProfile, or "default" when it is not set.
func (c *ModelConfigProfiles) DefaultProfileOrName() string {
	if c.DefaultProfile != "" {
		return c.DefaultProfile
	}
	return DefaultProfileName
}

// ResolveAutoProfileName resolves config-profile: auto to a concrete profile name.
func (c *ModelConfigProfiles) ResolveAutoProfileName(features RequestFeatures) string {
	if c == nil {
		return DefaultProfileName
	}
	if name, ok := c.bestAutoProfileName(features); ok {
		return name
	}
	return c.DefaultProfileOrName()
}

func (c *ModelConfigProfiles) bestAutoProfileName(features RequestFeatures) (string, bool) {
	names := make([]string, 0, len(c.Profiles))
	for name := range c.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)

	var bestName string
	var best autoProfileRoutingConfig
	bestSet := false
	for _, name := range names {
		profile := c.Profiles[name]
		criteria, ok := parseAutoProfileRoutingConfig(profile.RoutingConfig)
		if !ok || !criteria.matches(features) {
			continue
		}
		if !bestSet || criteria.moreSpecificThan(best) {
			bestName = name
			best = criteria
			bestSet = true
		}
	}
	return bestName, bestSet
}

func parseAutoProfileRoutingConfig(raw json.RawMessage) (autoProfileRoutingConfig, bool) {
	if len(raw) == 0 {
		return autoProfileRoutingConfig{}, false
	}
	var cfg autoProfileRoutingConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return autoProfileRoutingConfig{}, false
	}
	return cfg, cfg.hasAutoSelectionHints()
}

func (c autoProfileRoutingConfig) hasAutoSelectionHints() bool {
	return c.PromptTokensGte != nil || c.PromptTokensLt != nil || c.MaxTokensGte != nil || c.MaxTokensLt != nil
}

func (c autoProfileRoutingConfig) matches(features RequestFeatures) bool {
	if c.PromptTokensGte != nil || c.PromptTokensLt != nil {
		if features.PromptTokens == nil {
			return false
		}
		if c.PromptTokensGte != nil && *features.PromptTokens < *c.PromptTokensGte {
			return false
		}
		if c.PromptTokensLt != nil && *features.PromptTokens >= *c.PromptTokensLt {
			return false
		}
	}
	if c.MaxTokensGte != nil {
		if features.MaxTokens == nil || *features.MaxTokens < *c.MaxTokensGte {
			return false
		}
	}
	if c.MaxTokensLt != nil {
		if features.MaxTokens == nil || *features.MaxTokens >= *c.MaxTokensLt {
			return false
		}
	}
	return true
}

func (c autoProfileRoutingConfig) moreSpecificThan(other autoProfileRoutingConfig) bool {
	if c.hintCount() != other.hintCount() {
		return c.hintCount() > other.hintCount()
	}
	if c.promptTokensGteValue() != other.promptTokensGteValue() {
		return c.promptTokensGteValue() > other.promptTokensGteValue()
	}
	if c.promptTokensLtValue() != other.promptTokensLtValue() {
		return c.promptTokensLtValue() < other.promptTokensLtValue()
	}
	if c.maxTokensGteValue() != other.maxTokensGteValue() {
		return c.maxTokensGteValue() > other.maxTokensGteValue()
	}
	if c.maxTokensLtValue() != other.maxTokensLtValue() {
		return c.maxTokensLtValue() < other.maxTokensLtValue()
	}
	return false
}

func (c autoProfileRoutingConfig) hintCount() int {
	count := 0
	if c.PromptTokensGte != nil {
		count++
	}
	if c.PromptTokensLt != nil {
		count++
	}
	if c.MaxTokensGte != nil {
		count++
	}
	if c.MaxTokensLt != nil {
		count++
	}
	return count
}

func (c autoProfileRoutingConfig) promptTokensGteValue() int {
	if c.PromptTokensGte == nil {
		return 0
	}
	return *c.PromptTokensGte
}

func (c autoProfileRoutingConfig) promptTokensLtValue() int {
	if c.PromptTokensLt == nil {
		return int(^uint(0) >> 1)
	}
	return *c.PromptTokensLt
}

func (c autoProfileRoutingConfig) maxTokensGteValue() int64 {
	if c.MaxTokensGte == nil {
		return 0
	}
	return *c.MaxTokensGte
}

func (c autoProfileRoutingConfig) maxTokensLtValue() int64 {
	if c.MaxTokensLt == nil {
		return int64(^uint64(0) >> 1)
	}
	return *c.MaxTokensLt
}

// ResolveProfileFromPod resolves the model config from a single pod annotation and
// returns the selected profile. The profile is selected by headerProfile; an empty
// headerProfile falls back to the default profile. Returns nil when the pod has no
// config annotation, the config is invalid, or no selectable profile exists.
func ResolveProfileFromPod(pod *v1.Pod, headerProfile string) *ModelConfigProfile {
	cfg := parseConfigFromPod(pod)
	if cfg == nil {
		return nil
	}
	return cfg.GetProfile(headerProfile)
}

// ResolveProfileFrom is ResolveProfileFromPod with a model-level config
// consulted first: when modelConfig is set and valid, the profile comes from it
// and the pod annotation is not read. See ResolveModelConfigFrom.
func ResolveProfileFrom(modelConfig string, pod *v1.Pod, headerProfile string) *ModelConfigProfile {
	cfg := parseModelLevelConfig(modelConfig)
	if cfg == nil {
		cfg = parseConfigFromPod(pod)
	}
	if cfg == nil {
		return nil
	}
	return cfg.GetProfile(headerProfile)
}

// ResolveConfig resolves the model config from the first pod carrying a
// model.aibrix.ai/config annotation. It returns the profile selected by
// headerProfile (nil when no selectable profile exists) together with the
// model-wide locked routing strategy ("" when unset). The locked strategy applies
// even when no profile resolves.
func ResolveConfig(pods []*v1.Pod, headerProfile string) (*ModelConfigProfile, string) {
	profile, _, locked := ResolveConfigForRequest(pods, headerProfile, RequestFeatures{})
	return profile, locked
}

// ResolveModelConfig returns the model config from the first pod carrying a
// valid model.aibrix.ai/config annotation. It returns nil when no pod has a
// valid config.
func ResolveModelConfig(pods []*v1.Pod) *ModelConfigProfiles {
	for _, pod := range pods {
		if cfg := parseConfigFromPod(pod); cfg != nil {
			return cfg
		}
	}
	return nil
}

// ResolveModelConfigFrom returns the config parsed from modelConfig, the JSON
// that discovery supplied for the model as a whole (the config field of a
// local-mode endpoints file), and falls back to ResolveModelConfig(pods) when
// modelConfig is empty or invalid. A model-level config is used as a whole:
// it is not merged with pod annotations.
func ResolveModelConfigFrom(modelConfig string, pods []*v1.Pod) *ModelConfigProfiles {
	if cfg := parseModelLevelConfig(modelConfig); cfg != nil {
		return cfg
	}
	return ResolveModelConfig(pods)
}

// ResolveConfigForRequest resolves the model config from the first pod carrying a
// model.aibrix.ai/config annotation. If headerProfile is "auto", request-local
// hints in each profile's routingConfig are evaluated and the returned
// profileName is the concrete profile selected for this request.
func ResolveConfigForRequest(pods []*v1.Pod, headerProfile string, features RequestFeatures) (*ModelConfigProfile, string, string) {
	return ResolveModelConfig(pods).ResolveForRequest(headerProfile, features)
}

// ResolveForRequest selects a profile from c for one request. An empty profile
// name selects defaultProfile (or "default"). The authoritative routing policy
// is enforced by the caller clearing client routing inputs before calling this
// method; profile resolution itself retains the standard selection semantics.
func (c *ModelConfigProfiles) ResolveForRequest(headerProfile string, features RequestFeatures) (*ModelConfigProfile, string, string) {
	if c == nil {
		return nil, "", ""
	}
	profileName := strings.TrimSpace(headerProfile)
	if strings.EqualFold(profileName, "auto") {
		selectedName := c.ResolveAutoProfileName(features)
		if profile := c.GetProfileExact(selectedName); profile != nil {
			return profile, selectedName, c.LockedRoutingStrategy
		}
		fallbackName := c.DefaultProfileOrName()
		klog.Warningf("auto profile selection referenced missing profile %q; falling back to %q", selectedName, fallbackName)
		return c.GetProfileExact(fallbackName), fallbackName, c.LockedRoutingStrategy
	}
	if profile := c.GetProfileExact(profileName); profile != nil {
		return profile, profileName, c.LockedRoutingStrategy
	}
	fallbackName := c.DefaultProfileOrName()
	return c.GetProfileExact(fallbackName), fallbackName, c.LockedRoutingStrategy
}

// parseConfigFromPod parses the model config from a single pod annotation.
// Returns nil when the pod is nil, has no config annotation, or the config is invalid.
func parseConfigFromPod(pod *v1.Pod) *ModelConfigProfiles {
	if pod == nil {
		return nil
	}
	anno := pod.Annotations[constants.ModelAnnoConfig]
	if anno == "" {
		return nil
	}
	cfg, err := ParseModelConfig(anno)
	if err != nil {
		klog.V(4).InfoS("failed to parse model config from pod annotation", "pod", pod.Name, "err", err)
		return nil
	}
	return cfg
}

// modelLevelConfigs memoizes parseModelLevelConfig by the config JSON. The
// gateway resolves a model's config several times per request (twice per pod
// in the PD router), while discovery supplies each model-level config once, so
// this holds one entry per model that sets one.
var modelLevelConfigs sync.Map // string -> *ModelConfigProfiles

// parseModelLevelConfig parses a model-level config. It returns nil when the
// config is empty or invalid. The static provider rejects an invalid config
// when it loads, so a parse error here can only come from another source.
// Callers share the returned config and must not modify it.
func parseModelLevelConfig(modelConfig string) *ModelConfigProfiles {
	if modelConfig == "" {
		return nil
	}
	if cfg, ok := modelLevelConfigs.Load(modelConfig); ok {
		return cfg.(*ModelConfigProfiles)
	}
	cfg, err := ParseModelConfig(modelConfig)
	if err != nil {
		klog.V(4).InfoS("failed to parse model-level config", "err", err)
		return nil
	}
	if cfg != nil {
		modelLevelConfigs.Store(modelConfig, cfg)
	}
	return cfg
}

// ParseModelConfig parses the JSON from annotation data.
// Returns nil if jsonStr is empty or invalid.
func ParseModelConfig(jsonStr string) (*ModelConfigProfiles, error) {
	jsonStr = strings.TrimSpace(jsonStr)
	if jsonStr == "" {
		return nil, nil
	}
	var cfg ModelConfigProfiles
	if err := json.Unmarshal([]byte(jsonStr), &cfg); err != nil {
		return nil, fmt.Errorf("parse model config: %w", err)
	}
	if len(cfg.Profiles) == 0 {
		return nil, fmt.Errorf("model config has no profiles")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks load-time invariants on every profile. An invalid session
// limit rejects the whole config, the same way empty or invalid JSON does.
func (c *ModelConfigProfiles) Validate() error {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.Profiles))
	for name := range c.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := c.Profiles[name]
		if err := p.validateSessionLimits(name); err != nil {
			return err
		}
	}
	return nil
}

// validateSessionLimits enforces the load-time session-limit bounds: a
// negative session limit is rejected, and when both the session and model
// fields are set, the session limit must be <= the model limit. Either
// session field may be set alone. requestsPerSecondPerReplica is not checked
// here because the effective model RPS depends on replica count.
func (p *ModelConfigProfile) validateSessionLimits(profileName string) error {
	var errs []string
	if p.RequestsPerSecondPerSession < 0 {
		errs = append(errs, fmt.Sprintf("profile %q: requestsPerSecondPerSession (%g) must be >= 0",
			profileName, p.RequestsPerSecondPerSession))
	}
	if p.RequestsInflightPerSession < 0 {
		errs = append(errs, fmt.Sprintf("profile %q: requestsInflightPerSession (%d) must be >= 0",
			profileName, p.RequestsInflightPerSession))
	}
	if p.RequestsPerSecondPerSession > 0 && p.RequestsPerSecond > 0 &&
		p.RequestsPerSecondPerSession > float64(p.RequestsPerSecond) {
		errs = append(errs, fmt.Sprintf("profile %q: requestsPerSecondPerSession (%g) must be <= requestsPerSecond (%d)",
			profileName, p.RequestsPerSecondPerSession, p.RequestsPerSecond))
	}
	if p.RequestsInflightPerSession > 0 && p.RequestsInflight > 0 &&
		p.RequestsInflightPerSession > p.RequestsInflight {
		errs = append(errs, fmt.Sprintf("profile %q: requestsInflightPerSession (%d) must be <= requestsInflight (%d)",
			profileName, p.RequestsInflightPerSession, p.RequestsInflight))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(errs, "; "))
}

// ParseRoutingConfig parses a profile's routingConfig into its typed form. It
// returns nil when the raw config is empty or unparsable, which leaves every
// knob at its process default; a value the matching AIBRIX_* variable would
// reject is dropped later, when the routing algorithm package resolves the
// request's overrides (routingalgorithms.ResolveRoutingOverrides).
func ParseRoutingConfig(raw json.RawMessage) *types.RoutingConfig {
	if len(raw) == 0 {
		return nil
	}
	var cfg types.RoutingConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		klog.ErrorS(err, "failed to unmarshal routingConfig, using process defaults", "rawConfig", string(raw))
		return nil
	}
	return &cfg
}
