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

package syncprefixcacheindexer

// BlockStored represents an event when blocks are stored
type BlockStored struct {
	// BlockHashes contains the engine block hashes that were stored
	BlockHashes []int64

	// ParentBlockHash is the optional parent block hash
	// nil means this is the first block in the sequence
	ParentBlockHash *int64

	// Tokens contains the token data for each block
	// The length should match BlockHashes
	Tokens [][]byte

	// Context information
	ModelName string
	LoraID    int64 // -1 for no adapter

	// Medium is the storage tier the blocks live on: "GPU"/"CPU"/"STORAGE".
	// Empty when the connected vLLM does not emit it. Used to score pods with
	// non-GPU prefixes lower during routing (see issue #2285).
	Medium string
	// LoraName is the canonical adapter id ("" = base model). When set, the
	// blocks are indexed under the adapter (see LoraIDFromName), not LoraID.
	LoraName string
	// CacheSalt is the cache namespace the engine stored the blocks under (""
	// = none). SGLang names it in every BlockStored; the blocks are indexed
	// under it (see CacheSaltedLoraID).
	CacheSalt string
	// GroupIdx is the KV-cache group for hybrid-attention models (-1 when
	// unspecified). The index tracks each group separately.
	GroupIdx int64
	// ExtraKeys holds vLLM's per-block extra hash keys (nil per block when
	// absent): multimodal item identifiers, the request's cache_salt on the
	// first block, prompt-embeds digests and the LoRA name. The engine folds
	// them into the block hash, so blocks that share tokens but not extra keys
	// are different cache entries. The salt scopes the context like CacheSalt
	// (later blocks inherit it through ParentBlockHash); the other keys, bar
	// the LoRA name, are mixed into the block hash.
	ExtraKeys [][]interface{}

	// Source pod that stored these blocks
	SourcePod string
}

// BlockRemoved represents an event when blocks are removed
type BlockRemoved struct {
	// BlockHashes contains the engine block hashes that were removed
	BlockHashes []int64

	// Context information
	ModelName string
	LoraID    int64 // -1 for no adapter

	// Medium is the storage tier the blocks were removed from
	// ("GPU"/"CPU"/"STORAGE"). Copies on other tiers stay indexed.
	Medium string
	// GroupIdx is the KV-cache group for hybrid-attention models (-1 when
	// unspecified). Other groups holding the blocks stay indexed.
	GroupIdx int64

	// Source pod that removed these blocks (optional)
	SourcePod string
}

// AllBlocksCleared represents an event when all blocks are cleared
// This is currently not implemented as per requirements
type AllBlocksCleared struct {
	// Placeholder for future implementation
}
