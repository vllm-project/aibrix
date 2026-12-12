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
	"sort"
	"strconv"
	"strings"

	"github.com/vllm-project/aibrix/pkg/constants"
	v1 "k8s.io/api/core/v1"
)

const (
	// ServingConfigDefault is emitted when container or ModelClaim engine args
	// were inspected and no non-default performance-affecting allowlisted flags
	// were configured. This distinguishes "default serving settings" from
	// "args unavailable" (which falls back to workload name / unattributed).
	ServingConfigDefault = "default"
	// ServingConfigOther collapses unknown non-default quantization values so
	// arbitrary CLI strings never cause unbounded Prometheus label cardinality.
	ServingConfigOther = "other"
)

// knownQuantizations is the bounded allowlist of quantization methods emitted
// verbatim (after lowercasing and "_" -> "-" normalization) in serving_config.
// Unrecognized non-empty values collapse to ServingConfigOther ("other").
var knownQuantizations = map[string]struct{}{
	"aqlm":               {},
	"awq":                {},
	"awq-marlin":         {},
	"bitsandbytes":       {},
	"compressed-tensors": {},
	"cpu-awq":            {},
	"deepspeedfp":        {},
	"experts-int8":       {},
	"fbgemm-fp8":         {},
	"fp8":                {},
	"fp8-marlin":         {},
	"gguf":               {},
	"gptq":               {},
	"gptq-marlin":        {},
	"hqq":                {},
	"int4":               {},
	"int8":               {},
	"marlin":             {},
	"modelopt":           {},
	"modelopt-fp4":       {},
	"mxfp4":              {},
	"nvfp4":              {},
	"ptpc-fp8":           {},
	"quark":              {},
	"smoothquant":        {},
	"squeezellm":         {},
	"torchao":            {},
	"w8a8-fp8":           {},
	"w8a8-int8":          {},
}

// knownKVCacheDtypes is the bounded allowlist of non-default KV-cache dtypes.
var knownKVCacheDtypes = map[string]struct{}{
	"bf16":       {},
	"fp16":       {},
	"fp8":        {},
	"fp8-e4m3":   {},
	"fp8-e4m3fn": {},
	"fp8-e5m2":   {},
	"int4":       {},
	"int8":       {},
}

// unambiguousSGLangFlagAliases are SGLang-only flag names that never collide
// with vLLM flags, so they can be normalized even when model.aibrix.ai/engine
// is omitted on the pod.
var unambiguousSGLangFlagAliases = map[string]string{
	"--tp-size": "--tensor-parallel-size",
	"--pp-size": "--pipeline-parallel-size",
	"--dp-size": "--data-parallel-size",
}

// sglangShortEngineFlagAliases are SGLang-specific double-dash short aliases
// applied when the engine is explicitly or inferred to be SGLang.
var sglangShortEngineFlagAliases = map[string]string{
	"--tp": "--tensor-parallel-size",
	"--pp": "--pipeline-parallel-size",
	"--dp": "--data-parallel-size",
}

// knownSidecarContainerNames are skipped when picking the inference engine
// container on a multi-container pod unless no other container exists.
var knownSidecarContainerNames = map[string]struct{}{
	"aibrix-runtime": {},
	"envoy":          {},
	"fluent-bit":     {},
	"fluentbit":      {},
	"istio-proxy":    {},
	"linkerd-proxy":  {},
	"metrics":        {},
	"prometheus":     {},
	"sidecar":        {},
	"telegraf":       {},
}

// explicitAcceleratorLabelKeys lists standard Kubernetes / cloud / device-plugin
// label keys that unambiguously identify an accelerator SKU.
var explicitAcceleratorLabelKeys = []string{
	"nvidia.com/gpu.product",
	"cloud.google.com/gke-accelerator",
	"karpenter.k8s.aws/instance-gpu-name",
	"amd.com/gpu.product-name",
	"alibabacloud.com/gpu-model",
	"accelerator/huawei-npu",
}

// instanceTypeLabelKeys are cloud instance-type labels used as a secondary GPU
// fallback only when the node or pod explicitly advertises/requests an
// accelerator resource (so CPU nodes like m5.large are never reported as GPU SKUs).
var instanceTypeLabelKeys = []string{
	"node.kubernetes.io/instance-type",
	"beta.kubernetes.io/instance-type",
}

// NormalizeServingEngineFlag normalizes an engine CLI flag key using
// ModelClaimEngineFlag, plus "-q" -> "--quantization", unambiguous SGLang flags
// (--tp-size/--pp-size/--dp-size), and SGLang short aliases (--tp/--pp/--dp)
// when engine is "sglang".
func NormalizeServingEngineFlag(key, engine string) (flag, value string, hasValue bool) {
	flag, value, hasValue = ModelClaimEngineFlag(key)
	if flag == "-q" {
		flag = "--quantization"
	}
	if canonical, ok := unambiguousSGLangFlagAliases[flag]; ok {
		flag = canonical
	} else if strings.EqualFold(strings.TrimSpace(engine), "sglang") {
		if canonical, ok := sglangShortEngineFlagAliases[flag]; ok {
			flag = canonical
		}
	}
	return flag, value, hasValue
}

// ServingConfigFromPod derives a bounded canonical serving_config string from
// the pod's inference engine container command/args. Returns ("", false) when
// no container command/args can be inspected so callers can apply their
// fallback chain (workload name -> StormService name -> "unattributed").
func ServingConfigFromPod(pod *v1.Pod, engine string) (string, bool) {
	if pod == nil || len(pod.Spec.Containers) == 0 {
		return "", false
	}
	container := selectEngineContainer(pod, engine)
	if container == nil {
		return "", false
	}
	tokens := extractContainerTokens(container)
	if len(tokens) == 0 {
		return "", false
	}
	return ServingConfigFromArgs(tokens, engine)
}

// ServingConfigFromArgs parses an ordered CLI token slice (command + args) into
// a bounded canonical serving_config string. Repeated flags keep their last
// value, matching vLLM/SGLang CLI semantics.
func ServingConfigFromArgs(tokens []string, engine string) (string, bool) {
	if len(tokens) == 0 {
		return "", false
	}
	if strings.TrimSpace(engine) == "" || strings.EqualFold(strings.TrimSpace(engine), "unknown") {
		if tokensMentionSGLang(tokens) {
			engine = "sglang"
		}
	}
	normalized := parseTokenSliceToFlagMap(tokens, engine)
	return canonicalServingConfigFromNormalizedMap(normalized), true
}

func tokensMentionSGLang(tokens []string) bool {
	for _, tok := range tokens {
		if strings.Contains(strings.ToLower(tok), "sglang") {
			return true
		}
	}
	return false
}

// ServingConfigFromArgsMap derives a bounded canonical serving_config string
// from a ModelClaim's spec.engineConfig.args map. Passing a non-nil or watched
// claim map returns (ServingConfigDefault, true) when no allowlisted flags are
// configured.
func ServingConfigFromArgsMap(args map[string]string, engine string) (string, bool) {
	normalized := make(map[string]string, len(args))
	if len(args) > 0 {
		// Sort keys for deterministic resolution if duplicate flag spellings appear.
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			flag, value, hasValue := NormalizeServingEngineFlag(k, engine)
			if !strings.HasPrefix(flag, "-") {
				continue
			}
			if !hasValue {
				value = args[k]
			}
			normalized[flag] = strings.TrimSpace(value)
		}
	}
	return canonicalServingConfigFromNormalizedMap(normalized), true
}

func canonicalServingConfigFromNormalizedMap(args map[string]string) string {
	var parts []string

	if tp := positiveIntFlag(args, "--tensor-parallel-size"); tp > 1 {
		parts = append(parts, "tp"+strconv.FormatInt(tp, 10))
	}
	if pp := positiveIntFlag(args, "--pipeline-parallel-size"); pp > 1 {
		parts = append(parts, "pp"+strconv.FormatInt(pp, 10))
	}
	if dp := positiveIntFlag(args, "--data-parallel-size"); dp > 1 {
		parts = append(parts, "dp"+strconv.FormatInt(dp, 10))
	}

	if quant := canonicalQuantization(args["--quantization"]); quant != "" {
		parts = append(parts, quant)
	}
	if kv := canonicalKVCacheDtype(args["--kv-cache-dtype"]); kv != "" {
		parts = append(parts, "kv-"+kv)
	}
	if hasSpeculativeDecoding(args) {
		parts = append(parts, "spec")
	}

	if len(parts) == 0 {
		return ServingConfigDefault
	}
	return strings.Join(parts, "-")
}

func positiveIntFlag(args map[string]string, name string) int64 {
	raw, ok := args[name]
	if !ok {
		return 1
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 1 {
		return 1
	}
	return v
}

func canonicalQuantization(raw string) string {
	v := normalizeFlagToken(raw)
	if v == "" || v == "none" || v == "null" {
		return ""
	}
	if _, ok := knownQuantizations[v]; ok {
		return v
	}
	return ServingConfigOther
}

func canonicalKVCacheDtype(raw string) string {
	v := normalizeFlagToken(raw)
	if v == "" || v == "auto" || v == "none" || v == "null" {
		return ""
	}
	if _, ok := knownKVCacheDtypes[v]; ok {
		return v
	}
	return ServingConfigOther
}

func hasSpeculativeDecoding(args map[string]string) bool {
	if isNonEmptyConfigValue(args["--speculative-config"]) {
		return true
	}
	if isNonEmptyConfigValue(args["--speculative-model"]) {
		return true
	}
	if positiveIntOrZero(args["--num-speculative-tokens"]) > 0 {
		return true
	}
	if positiveIntOrZero(args["--ngram-prompt-lookup-max"]) > 0 {
		return true
	}
	if isNonEmptyConfigValue(args["--speculative-algorithm"]) {
		return true
	}
	if isNonEmptyConfigValue(args["--speculative-draft-model-path"]) {
		return true
	}
	if positiveIntOrZero(args["--speculative-num-steps"]) > 0 {
		return true
	}
	return false
}

func isNonEmptyConfigValue(raw string) bool {
	v := strings.TrimSpace(raw)
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "none", "null", "false", "0", "{}":
		return false
	default:
		return true
	}
}

func positiveIntOrZero(raw string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func normalizeFlagToken(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.ReplaceAll(v, "_", "-")
	return v
}

func parseTokenSliceToFlagMap(tokens []string, engine string) map[string]string {
	out := make(map[string]string)
	for i := 0; i < len(tokens); i++ {
		tok := strings.TrimSpace(tokens[i])
		if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" {
			continue
		}
		flag, value, hasValue := NormalizeServingEngineFlag(tok, engine)
		if hasValue {
			out[flag] = strings.TrimSpace(value)
			continue
		}
		if i+1 < len(tokens) {
			next := strings.TrimSpace(tokens[i+1])
			if !strings.HasPrefix(next, "-") {
				out[flag] = next
				i++
				continue
			}
		}
		// Flag without explicit value (e.g. boolean switch or dangling flag).
		// Leave empty so value-taking allowlisted flags are never misclassified.
		out[flag] = ""
	}
	return out
}

func silentModelPortForPod(pod *v1.Pod) int32 {
	if pod != nil && pod.Labels != nil {
		if raw := strings.TrimSpace(pod.Labels[constants.ModelLabelPort]); raw != "" {
			if port, err := strconv.ParseInt(raw, 10, 32); err == nil && port > 0 {
				return int32(port)
			}
		}
	}
	return 8000
}

func selectEngineContainer(pod *v1.Pod, engine string) *v1.Container {
	modelPort := silentModelPortForPod(pod)
	var best *v1.Container
	bestScore := 0

	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		tokens := extractContainerTokens(c)
		if len(tokens) == 0 {
			continue
		}
		score := scoreEngineContainer(c, tokens, engine, modelPort)
		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	return best
}

func scoreEngineContainer(c *v1.Container, tokens []string, engine string, modelPort int32) int {
	score := 1
	nameLower := strings.ToLower(c.Name)
	if _, isSidecar := knownSidecarContainerNames[nameLower]; isSidecar {
		return 0
	}
	if strings.Contains(nameLower, "vllm") || strings.Contains(nameLower, "sglang") ||
		strings.Contains(nameLower, "engine") || strings.Contains(nameLower, "model") {
		score += 4
	}
	for _, p := range c.Ports {
		if p.ContainerPort == modelPort {
			score += 3
			break
		}
	}
	for _, tok := range tokens {
		low := strings.ToLower(tok)
		if strings.Contains(low, "vllm") || strings.Contains(low, "sglang") ||
			strings.Contains(low, "trtllm") || strings.Contains(low, "launch_server") ||
			strings.Contains(low, "api_server") {
			score += 8
			break
		}
	}
	// Extra weight if the container carries any recognized performance flag.
	flags := parseTokenSliceToFlagMap(tokens, engine)
	if canonicalServingConfigFromNormalizedMap(flags) != ServingConfigDefault {
		score += 6
	}
	return score
}

func extractContainerTokens(c *v1.Container) []string {
	if c == nil || (len(c.Command) == 0 && len(c.Args) == 0) {
		return nil
	}
	raw := make([]string, 0, len(c.Command)+len(c.Args))
	raw = append(raw, c.Command...)
	raw = append(raw, c.Args...)

	// Unwrap common shell wrappers such as ["sh", "-c", "vllm serve ..."] or
	// ["/bin/bash", "-e", "-c", "pip install -q ... && vllm serve ..."].
	if len(raw) >= 3 && isShellExecutable(raw[0]) {
		for i := 1; i+1 < len(raw); i++ {
			if raw[i] == "-c" || raw[i] == "-lc" || raw[i] == "-ec" {
				if split := splitShellWords(raw[i+1]); len(split) > 0 {
					return selectEngineShellSegment(split)
				}
				break
			}
		}
	}
	return raw
}

// selectEngineShellSegment isolates the engine command segment inside a
// compound shell script (e.g. "pip install -q foo && vllm serve m -tp 2") so
// flags from setup commands never pollute serving_config.
func selectEngineShellSegment(words []string) []string {
	var segments [][]string
	start := 0
	for i, w := range words {
		if w == "&&" || w == "||" || w == ";" {
			if i > start {
				segments = append(segments, words[start:i])
			}
			start = i + 1
		}
	}
	if start < len(words) {
		segments = append(segments, words[start:])
	}
	if len(segments) <= 1 {
		return words
	}
	for _, seg := range segments {
		for _, tok := range seg {
			low := strings.ToLower(tok)
			if strings.Contains(low, "vllm") || strings.Contains(low, "sglang") ||
				strings.Contains(low, "trtllm") || strings.Contains(low, "launch_server") ||
				strings.Contains(low, "api_server") {
				return seg
			}
		}
	}
	return segments[len(segments)-1]
}

func isShellExecutable(cmd string) bool {
	base := cmd
	if idx := strings.LastIndexByte(cmd, '/'); idx >= 0 {
		base = cmd[idx+1:]
	}
	switch base {
	case "sh", "bash", "ash", "dash":
		return true
	default:
		return false
	}
}

// splitShellWords splits a simple shell command string on whitespace while
// respecting single and double quotes (e.g. --speculative-config '{"method":"ngram"}').
func splitShellWords(s string) []string {
	var words []string
	var cur strings.Builder
	var quote byte
	inWord := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			inWord = true
		case ' ', '\t', '\n', '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// GPUTypeFromLabels extracts and normalizes the accelerator SKU from explicit
// standard Kubernetes / cloud / device-plugin accelerator labels. Returns ""
// when none of the explicit accelerator keys are present.
func GPUTypeFromLabels(labels map[string]string) string {
	return firstNormalizedLabelValue(labels, explicitAcceleratorLabelKeys)
}

// GPUTypeFromNode extracts the accelerator SKU from a Kubernetes Node. It
// prefers explicit accelerator labels and only falls back to instance-type
// labels when the Node advertises an accelerator resource in Allocatable or
// Capacity, preventing CPU nodes (e.g. m5.large) from being labeled as GPU SKUs.
func GPUTypeFromNode(node *v1.Node) string {
	if node == nil {
		return ""
	}
	if gpu := firstNormalizedLabelValue(node.Labels, explicitAcceleratorLabelKeys); gpu != "" {
		return gpu
	}
	if nodeHasAcceleratorResource(node) {
		return firstNormalizedLabelValue(node.Labels, instanceTypeLabelKeys)
	}
	return ""
}

func firstNormalizedLabelValue(labels map[string]string, keys []string) string {
	if len(labels) == 0 {
		return ""
	}
	for _, key := range keys {
		if raw := strings.TrimSpace(labels[key]); raw != "" {
			if normalized := NormalizeGPUType(raw); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

func nodeHasAcceleratorResource(node *v1.Node) bool {
	if node == nil {
		return false
	}
	return resourceListHasAccelerator(node.Status.Allocatable) ||
		resourceListHasAccelerator(node.Status.Capacity)
}

func podRequestsAccelerator(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Spec.Containers {
		res := pod.Spec.Containers[i].Resources
		if resourceListHasAccelerator(res.Limits) || resourceListHasAccelerator(res.Requests) {
			return true
		}
	}
	return false
}

// acceleratorResourceSubstrings matches standard Kubernetes extended resource
// names advertising GPU/NPU/TPU/MIG accelerators.
var acceleratorResourceSubstrings = []string{
	"/gpu",
	"/mig-",
	"/tpu",
	"/neuron",
	"/gaudi",
	"/ascend",
	"/npu",
	"/xpu",
	"/mlu",
	"/dcu",
	"/vgpu",
}

func resourceListHasAccelerator(list v1.ResourceList) bool {
	for name, qty := range list {
		if qty.Sign() <= 0 {
			continue
		}
		if isAcceleratorResourceName(string(name)) {
			return true
		}
	}
	return false
}

func isAcceleratorResourceName(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "gpu.") {
		return true
	}
	for _, token := range acceleratorResourceSubstrings {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// PodGPUTypeFromSpec derives the accelerator SKU from a pod's NodeSelector or
// required NodeAffinity terms without requiring any custom AIBrix pod label.
// Explicit accelerator keys are checked across both NodeSelector and required
// NodeAffinity before falling back to instance-type keys (and instance-type
// keys are only consulted when the pod requests an accelerator resource).
// Returns "" when no single GPU type is pinned.
func PodGPUTypeFromSpec(pod *v1.Pod) string {
	if pod == nil {
		return ""
	}
	if gpu := podGPUTypeForKeys(pod, explicitAcceleratorLabelKeys); gpu != "" {
		return gpu
	}
	if podRequestsAccelerator(pod) {
		return podGPUTypeForKeys(pod, instanceTypeLabelKeys)
	}
	return ""
}

func podGPUTypeForKeys(pod *v1.Pod, keys []string) string {
	if gpu := firstNormalizedLabelValue(pod.Spec.NodeSelector, keys); gpu != "" {
		return gpu
	}
	if pod.Spec.Affinity == nil ||
		pod.Spec.Affinity.NodeAffinity == nil ||
		pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return ""
	}
	for _, key := range keys {
		agreed := ""
		allAgree := true
		for _, term := range terms {
			val := singleInExpressionValue(term.MatchExpressions, key)
			if val == "" {
				allAgree = false
				break
			}
			if agreed == "" {
				agreed = val
			} else if agreed != val {
				allAgree = false
				break
			}
		}
		if allAgree && agreed != "" {
			return agreed
		}
	}
	return ""
}

func singleInExpressionValue(exprs []v1.NodeSelectorRequirement, key string) string {
	for _, expr := range exprs {
		if expr.Key == key && expr.Operator == v1.NodeSelectorOpIn && len(expr.Values) == 1 {
			return NormalizeGPUType(expr.Values[0])
		}
	}
	return ""
}

// NormalizeGPUType converts a raw node/cloud GPU product string (such as
// "NVIDIA-H100-80GB-HBM3" or "NVIDIA L4") into a bounded lowercase token.
func NormalizeGPUType(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevDash := false
	for i := 0; i < len(raw) && b.Len() < 64; i++ {
		ch := raw[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if isAlphaNum || ch == '.' {
			b.WriteByte(ch)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-.")
}
