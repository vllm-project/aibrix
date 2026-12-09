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

package constants

// KV Event Sync specific constants introduced in the feature/kv-event-pub-sub branch

// Label keys for KV Event Sync
const (
	// KVEventsEnabledLabel indicates if KV events are enabled for this pod
	// This label was introduced specifically for KV Event Sync feature
	// Example: "model.aibrix.ai/kv-events-enabled": "true"
	KVEventsEnabledLabel = "model.aibrix.ai/kv-events-enabled"

	// LoraIDLabel specifies the LoRA adapter ID for KV sync
	// This label is used by KV Event Sync to track LoRA-specific caches
	// Example: "model.aibrix.ai/lora-id": "123"
	LoraIDLabel = "model.aibrix.ai/lora-id"

	// KVEventsDPSizeLabel is the number of data-parallel ranks that publish KV
	// events, each with its own KV cache: SGLang with --dp or
	// --enable-dp-attention binds rank r's publisher on the base port + r and its
	// replay endpoint on the replay base port + r. Unset means 1; above 64, the
	// gateway subscribes to rank 0 only.
	// Example: "model.aibrix.ai/kv-events-dp-size": "8"
	KVEventsDPSizeLabel = "model.aibrix.ai/kv-events-dp-size"

	// KVEventsReplayPortLabel is the base port of the engine's replay endpoint
	// when it is not the default 5558. With more than one data-parallel rank it
	// must be set: the ranks' publisher ports start at 5557, so a replay range
	// from 5558 would overlap them.
	// Example: "model.aibrix.ai/kv-events-replay-port": "5600"
	KVEventsReplayPortLabel = "model.aibrix.ai/kv-events-replay-port"
)

// Environment variable names for KV Event Sync
const (
	// EnvPrefixCacheKVEventSyncEnabled enables KV event synchronization
	// When true, enables ZMQ-based cache event synchronization
	EnvPrefixCacheKVEventSyncEnabled = "AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED"

	// EnvPrefixCacheKVEventPublishAddr specifies ZMQ publish address
	// Format: "tcp://*:5555" or similar ZMQ address
	EnvPrefixCacheKVEventPublishAddr = "AIBRIX_PREFIX_CACHE_KV_EVENT_PUBLISH_ADDR"

	// EnvPrefixCacheKVEventSubscribeAddrs specifies ZMQ subscribe addresses
	// Comma-separated list of ZMQ addresses to subscribe to
	EnvPrefixCacheKVEventSubscribeAddrs = "AIBRIX_PREFIX_CACHE_KV_EVENT_SUBSCRIBE_ADDRS"

	// EnvPrefixCacheUseRemoteTokenizer enables remote tokenizer usage
	// When true, uses remote tokenizer service instead of local tokenization
	EnvPrefixCacheUseRemoteTokenizer = "AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER"

	// EnvPrefixCacheTokenizerType specifies the tokenizer type for prefix cache
	// Options: "character", "tiktoken", "remote"
	EnvPrefixCacheTokenizerType = "AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE"

	// EnvPrefixCacheRemoteTokenizerEndpoint specifies the remote tokenizer service endpoint
	// Format: "http://service:port" - required when using remote tokenizer
	EnvPrefixCacheRemoteTokenizerEndpoint = "AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT"

	// EnvPrefixCacheRemoteTokenizerEngine sets the tokenize API, "vllm" or
	// "sglang", used with the fixed remote tokenizer endpoint and per-model
	// service endpoints. Unset, they follow the engine of the model's pods.
	EnvPrefixCacheRemoteTokenizerEngine = "AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENGINE"

	// EnvPrefixCacheIncludeTools controls whether a request's "tools" field is part of
	// the prompt text used for prefix matching. Defaults to true.
	EnvPrefixCacheIncludeTools = "AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS"

	// EnvPrefixCacheRoutingPromptFields lists the top-level request fields the prompt text
	// keeps. Setting it replaces the default list. Comma-separated.
	EnvPrefixCacheRoutingPromptFields = "AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS"

	// EnvPrefixCacheRoutingTrailingFields lists the top-level fields the prompt text places
	// after all others, in this order: the conversation fields that grow with every turn and
	// the parts an engine renders after them. Comma-separated.
	EnvPrefixCacheRoutingTrailingFields = "AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS"

	// EnvPrefixCacheRoutingIgnoredFields lists top-level fields the prompt text drops even
	// when a prompt, trailing or media list would keep them. The default is empty.
	// Comma-separated.
	EnvPrefixCacheRoutingIgnoredFields = "AIBRIX_PREFIX_CACHE_ROUTING_IGNORED_FIELDS"
)

// Helper functions for KV Event Sync labels

// IsKVEventsEnabled checks if KV events are enabled for the pod
func IsKVEventsEnabled(labels map[string]string) bool {
	return labels[KVEventsEnabledLabel] == "true"
}

// GetLoraID retrieves the LoRA adapter ID from pod labels
func GetLoraID(labels map[string]string) string {
	if id, ok := labels[LoraIDLabel]; ok {
		return id
	}
	return ""
}
