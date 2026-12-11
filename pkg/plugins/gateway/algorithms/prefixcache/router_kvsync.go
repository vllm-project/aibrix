/*
Copyright 2024 The Aibrix Team.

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

package prefixcache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/bytedance/sonic"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

// kvSyncPrefixCacheRouter handles routing when KV sync is enabled
type kvSyncPrefixCacheRouter struct {
	cache         cache.Cache
	tokenizerPool TokenizerPoolInterface
	syncIndexer   *syncindexer.SyncPrefixHashTable
}

func (k *kvSyncPrefixCacheRouter) getTokenizerForRequest(ctx *types.RoutingContext, readyPodList types.PodList) tokenizer.Tokenizer {
	if k.tokenizerPool != nil {
		return k.tokenizerPool.GetTokenizer(ctx.Model, readyPodList.All())
	}
	// This shouldn't happen as kvSyncRouter requires TokenizerPool
	return nil
}

// Reasons a request is routed without prefix matching, the label of
// aibrix_prefix_cache_tokenize_skipped_total.
const (
	// skipReasonTokenizerUnsupported: the pool returned a tokenizer that cannot apply the chat
	// template, such as its local default when the remote endpoint is missing, unhealthy or full.
	skipReasonTokenizerUnsupported = "tokenizer_unsupported"
	// skipReasonInvalidRequest: the body did not parse as a chat request, had no messages, or
	// could not be turned into tokenizer input, such as a completions prompt that is neither
	// one string nor token ids.
	skipReasonInvalidRequest = "invalid_request"
	// skipReasonTokenizeError: the tokenizer returned an error, from the chat template for a chat
	// request or from the plain prompt text for any other.
	skipReasonTokenizeError = "tokenize_error"
)

// recordTokenizeSkipped counts a request that is routed without prefix matching. A
// request whose client has gone is not counted: tokenize returns its error instead of routing.
func recordTokenizeSkipped(ctx *types.RoutingContext, reason string) {
	if ctx.Context != nil && ctx.Err() != nil {
		return
	}
	if metrics := getPrefixCacheMetrics(); metrics != nil {
		metrics.prefixCacheTokenizeSkips.WithLabelValues(ctx.Model, reason).Inc()
	}
}

// indexContext returns the sync index context a request's blocks are kept
// under. KV events index an adapter's blocks under its base model, keyed by
// the adapter name, which is also the model name the request uses. Events take
// the base model from the pod's model label, so the adapter's baseModel must
// match that label or its requests won't find any blocks.
func (k *kvSyncPrefixCacheRouter) indexContext(model string) (string, int64) {
	if k.cache != nil {
		if base, ok := k.cache.ModelBaseModel(model); ok {
			return base, syncindexer.LoraIDFromName(model)
		}
	}
	return model, -1
}

// requestIndexContext is indexContext for one request: it also scopes the
// context by the request's cache_salt when the model's pods run SGLang, which
// keys its radix tree by the salt and names it in each BlockStored event (see
// syncindexer.CacheSaltedLoraID). vLLM's salt is handled in the hash instead
// (see hashedCacheSalt), so its requests keep the unsalted context.
func (k *kvSyncPrefixCacheRouter) requestIndexContext(ctx *types.RoutingContext, model string, readyPodList types.PodList) (string, int64) {
	indexModel, loraID := k.indexContext(model)
	if salt := requestCacheSalt(ctx); salt != "" && k.runsOnSGLang(ctx.Model, readyPodList.All()) {
		loraID = syncindexer.CacheSaltedLoraID(loraID, salt)
	}
	return indexModel, loraID
}

// hashedCacheSalt returns the request's cache_salt when the model's pods are not
// SGLang, else "". vLLM keys a prompt's first block by the salt and publishes it
// in that block's extra_keys, where the index folds it into the block's hash, so
// the request's first block must be hashed with it too.
func (k *kvSyncPrefixCacheRouter) hashedCacheSalt(ctx *types.RoutingContext, pods []*v1.Pod) string {
	salt := requestCacheSalt(ctx.ReqBody)
	if salt == "" || k.runsOnSGLang(ctx.Model, pods) {
		return ""
	}
	return salt
}

// runsOnSGLang reports whether model runs on SGLang. A configured tokenizer
// endpoint with AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENGINE set names the
// engine for the model, as it does for the tokenizer pool; otherwise the
// pods' engines decide (see runsOnSGLang).
func (k *kvSyncPrefixCacheRouter) runsOnSGLang(model string, pods []*v1.Pod) bool {
	if pool, ok := k.tokenizerPool.(interface{ ConfiguredEngine(string) string }); ok {
		if engine := pool.ConfiguredEngine(model); engine != "" {
			return engine == sglangEngine
		}
	}
	return runsOnSGLang(pods)
}

// requestCacheSalt returns the request's cache_salt, or "" when it has none. The body
// is searched only when the gateway did not read the salt while parsing it.
func requestCacheSalt(ctx *types.RoutingContext) string {
	if ctx.CacheSalt != nil {
		return *ctx.CacheSalt
	}
	return bodyCacheSalt(ctx.ReqBody)
}

// bodyCacheSalt returns the top-level "cache_salt" string of a request body,
// or "" when it has none.
func bodyCacheSalt(body []byte) string {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"cache_salt"`)) {
		return ""
	}
	node, err := sonic.Get(body, "cache_salt")
	if err != nil {
		return ""
	}
	salt, err := node.StrictString()
	if err != nil {
		return ""
	}
	return salt
}

// runsOnSGLang reports whether most of the pods that run a known engine run
// SGLang, the same rule the tokenizer pool uses to pick the tokenize API.
func runsOnSGLang(pods []*v1.Pod) bool {
	var sglang, vllm int
	for _, pod := range pods {
		switch podEngine(pod) {
		case sglangEngine:
			sglang++
		case vllmEngine:
			vllm++
		}
	}
	return sglang > vllm
}

func (k *kvSyncPrefixCacheRouter) PostRouteUpdate(ctx *types.RoutingContext, readyPodList types.PodList, targetPod *v1.Pod) error {
	pods := readyPodList.All()
	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return err
	}

	if k.syncIndexer == nil {
		return fmt.Errorf("sync indexer not available for KV sync routing")
	}
	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)
	_, prefixHashes := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, false)
	if len(prefixHashes) == 0 {
		return nil
	}
	if publishesPerDPRank(targetPod) {
		return nil
	}
	selectedPodKey := fmt.Sprintf("%s/%s", targetPod.Namespace, targetPod.Name)
	return k.syncIndexer.AddPrefix(indexModel, loraID, selectedPodKey, prefixHashes)
}

// publishesPerDPRank reports whether pod's KV events come from more than one
// data-parallel rank (constants.KVEventsDPSizeLabel). The engine, not the
// gateway, picks the rank that serves a request, so the gateway cannot credit
// the right rank's source (syncindexer.DPRankSource) when it routes. Crediting
// the pod itself would leave an entry that only rank 0's events can clear: when
// another rank evicts or offloads the block, or clears its cache, the pod would
// still score as holding it on GPU. The ranks' own BlockStored events index
// such a pod instead.
func publishesPerDPRank(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	size, err := strconv.Atoi(pod.Labels[constants.KVEventsDPSizeLabel])
	return err == nil && size > 1
}

// ScoreAll computes the scores for all ready pods in a single batch operation for KV sync router.
func (k *kvSyncPrefixCacheRouter) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	return k.scoreAll(ctx, readyPodList, false)
}

func (k *kvSyncPrefixCacheRouter) matchForCandidates(ctx *types.RoutingContext, readyPodList types.PodList) (map[string]int, error) {
	pods := readyPodList.All()
	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, err
	}

	if k.syncIndexer == nil {
		return nil, fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, _ := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, true)
	return matchedPods, nil
}

func (k *kvSyncPrefixCacheRouter) scoreAll(ctx *types.RoutingContext, readyPodList types.PodList, remember bool) ([]float64, []bool, error) {
	pods := readyPodList.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))

	modelName := ctx.Model
	if modelName == "" && len(pods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(pods[0].Labels, pods[0].Annotations)
	}

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		return nil, nil, err
	}

	if k.syncIndexer == nil {
		return nil, nil, fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, _ := k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, remember)

	if len(matchedPods) > 0 {
		for i, pod := range pods {
			podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
			matchPercent := matchedPods[podKey]
			scores[i] = float64(matchPercent)
			scored[i] = true
		}
	} else {
		for i := range scored {
			scored[i] = true
		}
	}

	return scores, scored, nil
}

type rawChatMessageValidation struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    json.RawMessage `json:"tool_calls"`
	FunctionCall json.RawMessage `json:"function_call"`
}

func isEmptyJSONContainer(b []byte, open, close byte) bool {
	if len(b) < 2 || b[0] != open || b[len(b)-1] != close {
		return false
	}
	return len(bytes.TrimSpace(b[1:len(b)-1])) == 0
}

func hasPayload(raw json.RawMessage, isContainer bool, open, close byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if isContainer && isEmptyJSONContainer(trimmed, open, close) {
		return false
	}
	return true
}

// requestFields decodes the top-level fields of a request body in one pass, keeping
// each value's bytes as sent. The engine adapter forwards the ones its tokenize API
// takes. It returns nil when the body is not a JSON object.
func requestFields(body []byte) map[string]json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := sonic.Unmarshal(body, &fields); err != nil {
		return nil
	}
	return fields
}

// validateChatMessages checks the "messages" of a chat request before it is
// tokenized: a non-empty array whose messages each have a role and content, tool
// calls or a function call.
func validateChatMessages(raw json.RawMessage) error {
	rawMsgs := rawJSONArray(raw)
	if len(rawMsgs) == 0 {
		return fmt.Errorf("no messages in chat completion request")
	}

	var validationMsgs []rawChatMessageValidation
	if err := sonic.Unmarshal(rawMsgs, &validationMsgs); err != nil {
		return fmt.Errorf("failed to parse messages: %w", err)
	}

	if len(validationMsgs) == 0 {
		return fmt.Errorf("no messages in chat completion request")
	}

	for i, msg := range validationMsgs {
		if msg.Role == "" {
			return fmt.Errorf("message at index %d has no role", i)
		}
		hasContent := len(bytes.TrimSpace(msg.Content)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Content), []byte("null"))
		hasToolCalls := hasPayload(msg.ToolCalls, true, '[', ']')
		hasFunctionCall := hasPayload(msg.FunctionCall, true, '{', '}')
		if !hasContent && !hasToolCalls && !hasFunctionCall {
			return fmt.Errorf("message at index %d has nil content", i)
		}
	}
	return nil
}

// rawJSONArray returns raw if it is a JSON array, and nil otherwise.
func rawJSONArray(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		return raw
	}
	return nil
}

// skipUnsupportedTokenizer records a request routed without prefix matching because the pool
// gave only its local default tokenizer (the remote endpoint is unavailable). Its tokens are
// not the engine's, so their hashes cannot match the blocks the engine reports in KV events,
// and registering them would only leave speculative entries behind.
func skipUnsupportedTokenizer(ctx *types.RoutingContext) {
	klog.V(4).InfoS("tokenizer does not support ExtendedTokenizer, skipping prefix matching",
		"request_id", ctx.RequestID)
	recordTokenizeSkipped(ctx, skipReasonTokenizerUnsupported)
}

// tokenizeChatRequest attempts to tokenize a chat completion request using chat template.
// Returns the tokenized bytes on success, or nil to route without prefix matching.
// All errors are logged internally at V(4) level.
func (k *kvSyncPrefixCacheRouter) tokenizeChatRequest(ctx *types.RoutingContext, tokenizerToUse tokenizer.Tokenizer) []byte {
	// Check if tokenizer supports extended features
	extTokenizer, ok := tokenizerToUse.(tokenizer.ExtendedTokenizer)
	if !ok {
		skipUnsupportedTokenizer(ctx)
		return nil
	}

	// The body is read once. The engine adapter forwards the fields its tokenize API
	// takes, as the client sent them, so the engine renders the chat template as it
	// does for the request itself.
	fields := requestFields(ctx.ReqBody)
	if err := validateChatMessages(fields["messages"]); err != nil {
		klog.V(4).InfoS("invalid chat request, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	result, err := extTokenizer.TokenizeWithOptions(requestContext(ctx), tokenizer.TokenizeInput{
		Type:   tokenizer.ChatInput,
		Fields: fields,
	})
	if err != nil {
		klog.V(4).InfoS("chat tokenization failed, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonTokenizeError)
		return nil
	}

	klog.V(4).InfoS("tokenized using chat template",
		"request_id", ctx.RequestID,
		"tools_included", len(fields["tools"]) > 0,
		"token_count", len(result.Tokens))
	return tokenizer.IntToByteArray(result.Tokens)
}

// tokenizeCompletionRequest tokenizes a completions request as the engine does. A
// token-id prompt is used as given: those are the tokens the engine prefills. A
// string prompt is sent to the engine's tokenizer with the fields that engine's
// /tokenize renders the prompt from, as the client sent them (vLLM also takes
// add_special_tokens; SGLang's completions ignore it). Any other prompt, such as a list of
// prompts the engine serves separately, has no single prefix to match. Returns nil
// to route without prefix matching.
func (k *kvSyncPrefixCacheRouter) tokenizeCompletionRequest(ctx *types.RoutingContext, tokenizerToUse tokenizer.Tokenizer) []byte {
	fields := requestFields(ctx.ReqBody)
	prompt := bytes.TrimSpace(fields["prompt"])
	if len(prompt) > 0 && prompt[0] == '[' {
		var ids []int
		if err := sonic.Unmarshal(prompt, &ids); err == nil && len(ids) > 0 {
			return tokenizer.IntToByteArray(ids)
		}
	}

	extTokenizer, ok := tokenizerToUse.(tokenizer.ExtendedTokenizer)
	if !ok {
		skipUnsupportedTokenizer(ctx)
		return nil
	}
	if len(prompt) == 0 || prompt[0] != '"' {
		klog.V(4).InfoS("completions prompt is not one string or token ids, skipping prefix matching",
			"request_id", ctx.RequestID)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	result, err := extTokenizer.TokenizeWithOptions(requestContext(ctx), tokenizer.TokenizeInput{
		Type:   tokenizer.CompletionInput,
		Fields: fields,
	})
	if err != nil {
		klog.V(4).InfoS("prompt tokenization failed, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonTokenizeError)
		return nil
	}
	return tokenizer.IntToByteArray(result.Tokens)
}

// requestContext is the client request's context, for the tokenizer's HTTP request. A
// legacy RoutingContext may carry none, and the request cannot be built without one.
func requestContext(ctx *types.RoutingContext) context.Context {
	if ctx.Context == nil {
		return context.Background()
	}
	return ctx.Context
}

// tokenize gets the tokens the engine prefills for a request, so the hashes line up
// with the blocks it reports in KV events: chat requests through the chat template
// and completions from their own prompt, as the engine does. Route, ScoreAll and
// PostRouteUpdate must all tokenize this way. A failed attempt caches an empty result
// and the request is routed without prefix matching: a tokenizer that failed once is
// not asked again, and other tokens cannot match the engine's blocks. Only
// cancellation of the client request is an error.
func (k *kvSyncPrefixCacheRouter) tokenize(ctx *types.RoutingContext, readyPodList types.PodList) ([]byte, error) {
	if ctx.Context != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return cachedPrefixTokens(ctx, func() ([]byte, error) {
		recordEmptyPromptText(ctx)
		tok := k.getTokenizerForRequest(ctx, readyPodList)
		if tok == nil {
			return nil, fmt.Errorf("TokenizerPool not initialized for KV sync router")
		}
		var tokens []byte
		switch utils.PathWithoutQuery(ctx.ReqPath) {
		case "/v1/chat/completions":
			tokens = k.tokenizeChatRequest(ctx, tok)
		case "/v1/completions":
			tokens = k.tokenizeCompletionRequest(ctx, tok)
		default:
			return k.tokenizePromptText(ctx, tok)
		}
		// A tokenizer failure must not hide cancellation of the client request.
		if ctx.Context != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if klog.V(4).Enabled() {
			logRequestTokens(ctx, tokens)
		}
		return tokens, nil
	})
}

// tokenizePromptText tokenizes the plain prompt text of a request on any other path,
// not the prefix-match key: the engine reports blocks of the prompt it tokenized,
// which has no JSON syntax. Only the engine's tokenizer gives tokens that can match
// those blocks.
func (k *kvSyncPrefixCacheRouter) tokenizePromptText(ctx *types.RoutingContext, tok tokenizer.Tokenizer) ([]byte, error) {
	if _, ok := tok.(tokenizer.ExtendedTokenizer); !ok {
		skipUnsupportedTokenizer(ctx)
		return nil, nil
	}
	tokens, err := tokenizeText(ctx, tok, ctx.PromptText())
	if err != nil {
		// A tokenizer failure must not hide cancellation of the client request.
		if ctx.Context != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		klog.V(4).InfoS("prompt tokenization failed, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonTokenizeError)
		return nil, nil
	}
	if klog.V(4).Enabled() {
		logRequestTokens(ctx, tokens)
	}
	return tokens, nil
}

// logRequestTokens logs the token ids the gateway matches a request by, to
// compare with the token ids of the engine's BlockStored events.
func logRequestTokens(ctx *types.RoutingContext, tokens []byte) {
	if len(tokens) == 0 {
		return
	}
	klog.InfoS("kv_sync tokenize",
		"request_id", ctx.RequestID,
		"model", ctx.Model,
		"path", utils.PathWithoutQuery(ctx.ReqPath),
		"token_count", len(tokens)/4,
		"token_ids", tokenizer.ByteArrayToUint32(tokens))
}

// Route handles KV sync routing with clean implementation
func (k *kvSyncPrefixCacheRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	var prefixHashes []uint64
	var matchedPods map[string]int
	var targetPod *v1.Pod
	var selection string

	// Get model information from context
	modelName := ctx.Model
	allPods := readyPodList.All()
	if modelName == "" && len(allPods) > 0 {
		modelName, _ = constants.ModelNameFromMetadata(allPods[0].Labels, allPods[0].Annotations)
	}

	startTime := time.Now()
	defer func() {
		if metrics := getPrefixCacheMetrics(); metrics != nil {
			metrics.prefixCacheRoutingLatency.WithLabelValues(modelName, "true").Observe(time.Since(startTime).Seconds())
		}
	}()

	indexModel, loraID := k.requestIndexContext(ctx, modelName, readyPodList)

	tokens, err := k.tokenize(ctx, readyPodList)
	if err != nil {
		recordRoutingError(modelName, "tokenize_failed", true)
		return "", err
	}

	readyPods := readyPodList.All()

	// Match prefixes using sync indexer
	if k.syncIndexer == nil {
		recordRoutingError(modelName, "sync_indexer_unavailable", true)
		return "", fmt.Errorf("sync indexer not available for KV sync routing")
	}
	matchedPods, prefixHashes = k.matchPrefixList(ctx, readyPodList, tokens, indexModel, loraID, false)

	podRequestCount := routeutil.RequestCounts(ctx, k.cache, readyPods)

	if klog.V(4).Enabled() {
		klog.V(4).InfoS("prefix cache matching completed",
			"model", modelName,
			"lora_id", loraID,
			"matched_pods", len(matchedPods),
			"prefix_hashes", len(prefixHashes),
			"ready_pods", readyPodList.Len())
	}

	if len(matchedPods) > 0 {
		// The request's resolved overrides carry the profile's value on top of
		// the process default (see ResolveRoutingOverrides).
		sigma := ctx.RoutingOverrides().PrefixCache.StandardDeviationFactor
		targetPod = getTargetPodFromMatchedPodsFromCounts(podRequestCount, readyPods, matchedPods, sigma)
		if targetPod != nil {
			selection = selectionPrefixMatch
			klog.V(4).InfoS("prefix_cache_matched_pods",
				"request_id", ctx.RequestID,
				"target_pod", targetPod.Name,
				"target_pod_ip", targetPod.Status.PodIP,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		} else {
			klog.V(4).InfoS("prefix_cache_skip_matched_pods",
				"request_id", ctx.RequestID,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		}
	}

	// Fallback to least request count selection
	if len(matchedPods) == 0 || targetPod == nil {
		targetPod = routeutil.SelectTargetPodWithLeastRequestCountFromCounts(podRequestCount, readyPods)
		if targetPod != nil {
			if len(matchedPods) > 0 {
				selection = "prefix_match_skipped"
			} else {
				selection = selectionLeastRequestFallback
			}
			klog.V(4).InfoS("prefix_cache_fallback_least_request_count",
				"request_id", ctx.RequestID,
				"target_pod", targetPod.Name,
				"target_pod_ip", targetPod.Status.PodIP,
				"matched_pods", matchedPods,
				"pod_request_count", podRequestCount)
		}
	}

	// Handle case where no pods are available
	if targetPod == nil {
		recordRoutingError(modelName, "no_target_pod", true)
		return "", fmt.Errorf("no ready pods available for routing")
	}
	// Index the prompt only on a pod that admitted the request.
	if err := ctx.AdmitTarget(targetPod); err != nil {
		return "", err
	}

	selectedPodKey := fmt.Sprintf("%s/%s", targetPod.Namespace, targetPod.Name)

	// Add prefix to sync indexer if we have prefixes. A pod whose data-parallel
	// ranks publish their own events is indexed from those events only
	// (publishesPerDPRank).
	if len(prefixHashes) > 0 && !publishesPerDPRank(targetPod) {
		_ = k.syncIndexer.AddPrefix(indexModel, loraID, selectedPodKey, prefixHashes)
	}

	matchPercent := 0
	if len(matchedPods) > 0 {
		if percent, exists := matchedPods[selectedPodKey]; exists {
			matchPercent = percent
		}
	}
	recordRoutingDecision(modelName, matchPercent, true)
	if selection != "" {
		recordRoutingSelection(modelName, selection, true)
	}

	ctx.SetTargetPod(targetPod)
	return ctx.TargetAddress(), nil
}
