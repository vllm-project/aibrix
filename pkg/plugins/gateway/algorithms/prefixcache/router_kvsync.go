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

// tokenizeInputText tokenizes the request's prefix-match key (ctx.PrefixText()). It preserves
// local and legacy tokenizers while allowing remote tokenization to follow the request lifetime.
// Reasons a request is routed without prefix matching, the label of
// aibrix_prefix_cache_tokenize_skipped_total.
const (
	// skipReasonTokenizerUnsupported: the pool returned a tokenizer that cannot apply the chat
	// template, such as its local default when the remote endpoint is missing, unhealthy or full.
	skipReasonTokenizerUnsupported = "tokenizer_unsupported"
	// skipReasonInvalidRequest: the body did not parse as a chat request, had no messages, or
	// could not be turned into tokenizer input.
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

// jsonBody reports whether body is a JSON value. Multipart form bodies open with the boundary
// delimiter, not with '{' or '['.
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
// syncindexer.CacheSaltedLoraID). vLLM carries the salt only inside its
// extra_keys, which the index does not read yet, so its requests keep the
// unsalted context rather than never matching.
func (k *kvSyncPrefixCacheRouter) requestIndexContext(ctx *types.RoutingContext, model string, readyPodList types.PodList) (string, int64) {
	indexModel, loraID := k.indexContext(model)
	if salt := requestCacheSalt(ctx.ReqBody); salt != "" && k.runsOnSGLang(ctx.Model, readyPodList.All()) {
		loraID = syncindexer.CacheSaltedLoraID(loraID, salt)
	}
	return indexModel, loraID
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

// requestCacheSalt returns the top-level "cache_salt" string of a request body,
// or "" when it has none.
func requestCacheSalt(body []byte) string {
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

// ScoreAll traverses the Radix Tree to calculate the prefix match ratio (matched tokens / total tokens) for all ready pods.
// Unlike simple metric fetching, this dynamically calculates the score based on the specific request's input tokens.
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

// Cleanup gracefully shuts down the TokenizerPool if it exists
// A value receiver supports the router value returned by the constructors.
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

// chatTokenizeExtras carries optional request fields that change the chat
// template rendering when forwarded to the engine's tokenize endpoint. Each
// engine adapter sends the ones its tokenize API takes.
type chatTokenizeExtras struct {
	ToolChoice           json.RawMessage
	ReasoningEffort      json.RawMessage
	ResponseFormat       json.RawMessage
	ContinueFinalMessage *bool
	ChatTemplate         *string
	ChatTemplateKwargs   json.RawMessage
	MMProcessorKwargs    json.RawMessage
	Documents            json.RawMessage
}

// buildTokenizeInputFromChatRequest converts ChatCompletionRequest to TokenizeInput
// using rawMsgs and tools byte slices when available to forward unmodelled fields verbatim
// and preserve wire fidelity (#3307).
func buildTokenizeInputFromChatRequest(chatReq *types.ChatCompletionRequest, rawMsgs json.RawMessage, tools json.RawMessage, extras chatTokenizeExtras) (*tokenizer.TokenizeInput, error) {
	if len(rawMsgs) == 0 && (chatReq == nil || len(chatReq.Messages) == 0) {
		return nil, fmt.Errorf("no messages in chat completion request")
	}

	if len(rawMsgs) == 0 {
		var err error
		rawMsgs, err = json.Marshal(chatReq.Messages)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal messages: %w", err)
		}
	}

	var validationMsgs []rawChatMessageValidation
	if err := json.Unmarshal(rawMsgs, &validationMsgs); err != nil {
		return nil, fmt.Errorf("failed to parse messages: %w", err)
	}

	if len(validationMsgs) == 0 {
		return nil, fmt.Errorf("no messages in chat completion request")
	}

	for i, msg := range validationMsgs {
		if msg.Role == "" {
			return nil, fmt.Errorf("message at index %d has no role", i)
		}
		hasContent := len(bytes.TrimSpace(msg.Content)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Content), []byte("null"))
		hasToolCalls := hasPayload(msg.ToolCalls, true, '[', ']')
		hasFunctionCall := hasPayload(msg.FunctionCall, true, '{', '}')
		if !hasContent && !hasToolCalls && !hasFunctionCall {
			return nil, fmt.Errorf("message at index %d has nil content", i)
		}
	}

	if chatReq != nil && len(chatReq.Messages) > 0 && len(validationMsgs) != len(chatReq.Messages) {
		return nil, fmt.Errorf("message count mismatch: %d in raw payload vs %d in parsed request", len(validationMsgs), len(chatReq.Messages))
	}

	// Extract vLLM-specific parameters with defaults matching vLLM behavior
	addSpecialTokens := false
	if chatReq != nil && chatReq.AddSpecialTokens != nil {
		addSpecialTokens = *chatReq.AddSpecialTokens
	}

	// Left unset when the request leaves it unset, so the engine defaults it as
	// it does for the request: vLLM rejects an explicit true next to
	// continue_final_message, but not its own default.
	var addGenerationPrompt *bool
	if chatReq != nil {
		addGenerationPrompt = chatReq.AddGenerationPrompt
	}

	returnTokenStrings := false
	if chatReq != nil && chatReq.ReturnTokenStrings != nil {
		returnTokenStrings = *chatReq.ReturnTokenStrings
	}

	return &tokenizer.TokenizeInput{
		Type:                 tokenizer.ChatInput,
		Messages:             rawMsgs,
		AddSpecialTokens:     addSpecialTokens,
		AddGenerationPrompt:  addGenerationPrompt,
		ReturnTokenStrings:   returnTokenStrings,
		Tools:                tools,
		ChatTemplate:         extras.ChatTemplate,
		ChatTemplateKwargs:   extras.ChatTemplateKwargs,
		MMProcessorKwargs:    extras.MMProcessorKwargs,
		Documents:            extras.Documents,
		ToolChoice:           extras.ToolChoice,
		ReasoningEffort:      extras.ReasoningEffort,
		ResponseFormat:       extras.ResponseFormat,
		ContinueFinalMessage: extras.ContinueFinalMessage,
	}, nil
}

// optionalBool renders an optional request flag for logging.
func optionalBool(v *bool) string {
	if v == nil {
		return "unset"
	}
	return strconv.FormatBool(*v)
}

// rawChatTokenizePayload extracts the "messages" and "tools" arrays of a chat
// request body, and the optional fields that change the tokens the engine
// produces for it, in a single unmarshal pass, preserving unmodelled fields and
// exact wire bytes (#3307). messages and tools are nil when absent, null or not
// an array.
func rawChatTokenizePayload(body []byte) (messages json.RawMessage, tools json.RawMessage, extras chatTokenizeExtras) {
	if len(body) == 0 {
		return nil, nil, extras
	}
	var req struct {
		Messages             json.RawMessage `json:"messages"`
		Tools                json.RawMessage `json:"tools"`
		ToolChoice           json.RawMessage `json:"tool_choice"`
		ReasoningEffort      json.RawMessage `json:"reasoning_effort"`
		ResponseFormat       json.RawMessage `json:"response_format"`
		ContinueFinalMessage *bool           `json:"continue_final_message"`
		ChatTemplate         *string         `json:"chat_template"`
		ChatTemplateKwargs   json.RawMessage `json:"chat_template_kwargs"`
		MMProcessorKwargs    json.RawMessage `json:"mm_processor_kwargs"`
		Documents            json.RawMessage `json:"documents"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, extras
	}
	messages = rawJSONArray(req.Messages)
	tools = rawJSONArray(req.Tools)
	extras.Documents = rawJSONArray(req.Documents)
	extras.ToolChoice = bytes.TrimSpace(req.ToolChoice)
	extras.ReasoningEffort = bytes.TrimSpace(req.ReasoningEffort)
	extras.ResponseFormat = rawJSONObject(req.ResponseFormat)
	extras.ContinueFinalMessage = req.ContinueFinalMessage
	extras.ChatTemplate = req.ChatTemplate
	// The kwargs objects are forwarded as sent: decoding them into Go values
	// would turn integers above 2^53 into floats.
	extras.ChatTemplateKwargs = rawJSONObject(req.ChatTemplateKwargs)
	extras.MMProcessorKwargs = rawJSONObject(req.MMProcessorKwargs)
	return messages, tools, extras
}

// rawJSONObject returns raw if it is a JSON object, and nil otherwise.
func rawJSONObject(raw json.RawMessage) json.RawMessage {
	return rawJSONOpenedBy(raw, '{')
}

// rawJSONArray returns raw if it is a JSON array, and nil otherwise.
func rawJSONArray(raw json.RawMessage) json.RawMessage {
	return rawJSONOpenedBy(raw, '[')
}

func rawJSONOpenedBy(raw json.RawMessage, open byte) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == open {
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

	// Parse request body as ChatCompletionRequest
	var chatReq types.ChatCompletionRequest
	if err := json.Unmarshal(ctx.ReqBody, &chatReq); err != nil {
		klog.V(4).InfoS("failed to parse chat request, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	if len(chatReq.Messages) == 0 {
		klog.V(4).InfoS("no messages in chat request, skipping prefix matching",
			"request_id", ctx.RequestID)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	// Build TokenizeInput from request. The tokenizer's engine adapter forwards
	// the fields its tokenize API takes, so the engine renders the chat template
	// as it does for the request itself (SGLang applies tool_choice there).
	rawMsgs, tools, extras := rawChatTokenizePayload(ctx.ReqBody)
	input, err := buildTokenizeInputFromChatRequest(&chatReq, rawMsgs, tools, extras)
	if err != nil {
		klog.V(4).InfoS("failed to build tokenize input, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonInvalidRequest)
		return nil
	}

	// Perform tokenization with chat template. A legacy RoutingContext may carry no request
	// context, and the tokenizer's HTTP request cannot be built without one.
	reqCtx := ctx.Context
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	result, err := extTokenizer.TokenizeWithOptions(reqCtx, *input)
	if err != nil {
		klog.V(4).InfoS("chat tokenization failed, skipping prefix matching",
			"request_id", ctx.RequestID,
			"error", err)
		recordTokenizeSkipped(ctx, skipReasonTokenizeError)
		return nil
	}

	// Success - log and return tokens
	tokens := tokenizer.IntToByteArray(result.Tokens)
	klog.V(4).InfoS("tokenized using chat template",
		"request_id", ctx.RequestID,
		"message_count", len(chatReq.Messages),
		"tools_included", len(input.Tools) > 0,
		"token_count", len(result.Tokens),
		"add_generation_prompt", optionalBool(input.AddGenerationPrompt),
		"add_special_tokens", input.AddSpecialTokens)
	return tokens
}

// tokenize renders chat requests through the chat template, as the engine does,
// so the hashes line up with the blocks it reports in KV events. Route, ScoreAll
// and PostRouteUpdate must all tokenize this way. A failed attempt caches an empty
// result and the request is routed without prefix matching: a tokenizer that failed
// once is not asked again, and plain-text tokens cannot match the engine's
// chat-template blocks. Only cancellation of the client request is an error.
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
		if utils.PathWithoutQuery(ctx.ReqPath) == "/v1/chat/completions" {
			tokens := k.tokenizeChatRequest(ctx, tok)
			// A tokenizer failure must not hide cancellation of the client request.
			if ctx.Context != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return tokens, nil
		}
		// Other paths tokenize the plain prompt text, not the prefix-match key: the engine
		// reports blocks of the prompt it tokenized, which has no JSON syntax. For a plain
		// completions prompt the two are the same text. Only the engine's tokenizer gives
		// tokens that can match those blocks, as for chat requests.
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
		return tokens, nil
	})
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

// getTargetPodFromMatchedPods selects among matchedPods, keyed by pod key (namespace/name).
// stdDevFactor is how many standard deviations above the mean replica request count a candidate
// may sit before it is skipped: the environment default, or the request profile's override.
