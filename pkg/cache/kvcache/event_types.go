// Copyright 2025 The AIBrix Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kvcache

import (
	"time"
)

// vLLM encodes KV cache events as lists of values in msgpack.
// In each list, the first entry is the event type as string.
// The remaining entries depend on the event type.
//
// [
//   "BlockStored",      # <- tag (string)
//   [123, 567, 999],    # block_hashes
//   None,               # parent_block_hash
//   [55, 11, 22],       # token_ids
//   32,                 # block_size
//   None,               # lora_id (deprecated)
//   "GPU",              # medium
//   "adapter-a",        # lora_name
//   None,               # extra_keys (may be omitted)
//   0                   # group_idx (may be omitted)
// ]
//
// [
//   "BlockRemoved",
//   [555, 666],
//   "cpu"
// ]
//
// [
//   "AllBlocksCleared"
// ]

// EventType represents the type of KV cache event
type EventType string

// Note on Token Representation:
// - vLLM sends token IDs as []int32 arrays
// - Gateway expects tokens as []byte for hashing
// - Conversion: Each int32 is encoded as 4 bytes in big-endian format
// - Example: []int32{1, 2} becomes []byte{0, 0, 0, 1, 0, 0, 0, 2}

const (
	// EventTypeBlockStored indicates that blocks have been stored in the KV cache
	EventTypeBlockStored EventType = "BlockStored"
	// EventTypeBlockRemoved indicates that blocks have been removed from the KV cache
	EventTypeBlockRemoved EventType = "BlockRemoved"
	// EventTypeAllCleared indicates that all blocks have been cleared from the cache
	EventTypeAllCleared EventType = "AllBlocksCleared"
)

// KVEvent is the base interface for all KV cache events
type KVEvent interface {
	GetType() EventType
	// Timestamp of a KV event is shared among all events in the same EventBatch
	GetTimestamp() time.Time
	setTimestamp(time.Time)
	GetModelName() string
	setModelName(string)
	GetPodName() string
	setPodName(string)
}

// BlockStoredEvent represents blocks being stored in KV cache
// ------------------------------------------------------------
// BlockStored (msgspec encoding order, vllm/distributed/kv_events.py)
// Python fields, positions after the tag:
//
//	[tag, block_hashes, parent_block_hash, token_ids, block_size,
//	 lora_id, medium, lora_name, extra_keys, group_idx, ...]
//
// The struct is msgspec array_like with omit_defaults, so trailing fields that
// equal their default (extra_keys, group_idx and newer spec fields) may be
// omitted from the wire array. The decoder therefore reads positions 5+ by
// index with bounds checks and tolerates shorter arrays from older vLLM builds.
// ------------------------------------------------------------
//
// Note: BlockHashes are converted at decode time:
// - vLLM legacy format (int64) → stored as-is
// - vLLM new format (32-byte SHA-256 from PR #23673) → first 8 bytes converted to int64
// This ensures internal consistency and compatibility with existing code.
type BlockStoredEvent struct {
	_               struct{}  `msgpack:",array"` // msgspec array encoding
	Type            EventType `msgpack:"-"`
	BlockHashes     []int64   // Decoded from vLLM, supports both old and new formats
	ParentBlockHash *int64    // Decoded from vLLM, supports both old and new formats
	TokenIDs        [][]byte

	// Optional fields carried by newer vLLM builds. Decoded best-effort; nil
	// when the connected vLLM does not emit them. These are exposed here so
	// prefix-cache routing can key and score on them; see issue #2285.
	// Consumption is handled separately.
	LoraID   *int64  // deprecated upstream in favor of LoraName
	Medium   *string // storage tier, e.g. "GPU"/"CPU"/"STORAGE" (nil = unspecified)
	LoraName *string // canonical adapter id
	// CacheSalt is the cache namespace SGLang stored the blocks under (nil =
	// none). Only map-encoded events carry it.
	CacheSalt *string
	// ExtraKeys carries one entry per block in BlockHashes (may be nil per
	// block). It is used for block-hash reconstruction on the KV-event
	// consumer side; retained here instead of being dropped at decode time.
	ExtraKeys [][]interface{}
	GroupIdx  *int64 // KV-cache group for hybrid-attention models

	// Cache-spec metadata (hybrid attention: sliding window info).
	KVCacheSpecKind          *string
	KVCacheSpecSlidingWindow *int64
	// Locality of the blocks relative to the publisher ("LOCAL"/"REMOTE").
	Locality *string
	// Ownership names the storage backend that published the event (an
	// SGLang L3 backend, a vLLM secondary offload tier); nil for the engine's
	// own GPU and host memory.
	Ownership *string

	// NOTE: These are NOT part of msgpack
	Timestamp time.Time `msgpack:"-"`
	ModelName string    `msgpack:"-"`
	PodName   string    `msgpack:"-"`
}

func (e *BlockStoredEvent) GetType() EventType        { return e.Type }
func (e *BlockStoredEvent) GetTimestamp() time.Time   { return e.Timestamp }
func (e *BlockStoredEvent) setTimestamp(ts time.Time) { e.Timestamp = ts }
func (e *BlockStoredEvent) GetModelName() string      { return e.ModelName }
func (e *BlockStoredEvent) setModelName(name string)  { e.ModelName = name }
func (e *BlockStoredEvent) GetPodName() string        { return e.PodName }
func (e *BlockStoredEvent) setPodName(name string)    { e.PodName = name }

// BlockRemovedEvent represents blocks being removed from KV cache
// ------------------------------------------------------------
// BlockRemoved (msgspec order)
// Python: [tag, block_hashes, medium]
// ------------------------------------------------------------
//
// lora_id is unused for now.
//
// Note: BlockHashes are converted at decode time:
// - vLLM legacy format (int64) → stored as-is
// - vLLM new format (32-byte SHA-256 from PR #23673) → first 8 bytes converted to int64
type BlockRemovedEvent struct {
	_           struct{}  `msgpack:",array"`
	Type        EventType `msgpack:"-"`
	BlockHashes []int64   // Decoded from vLLM, supports both old and new formats

	// Optional fields carried by newer vLLM builds. Used to scope removals to
	// the correct storage tier / KV-cache group.
	Medium    *string
	GroupIdx  *int64
	Locality  *string
	Ownership *string // see BlockStoredEvent.Ownership

	// NOTE: These are NOT part of msgpack
	Timestamp time.Time `msgpack:"-"`
	ModelName string    `msgpack:"-"`
	PodName   string    `msgpack:"-"`
}

func (e *BlockRemovedEvent) GetType() EventType        { return e.Type }
func (e *BlockRemovedEvent) GetTimestamp() time.Time   { return e.Timestamp }
func (e *BlockRemovedEvent) setTimestamp(ts time.Time) { e.Timestamp = ts }
func (e *BlockRemovedEvent) GetModelName() string      { return e.ModelName }
func (e *BlockRemovedEvent) setModelName(name string)  { e.ModelName = name }
func (e *BlockRemovedEvent) GetPodName() string        { return e.PodName }
func (e *BlockRemovedEvent) setPodName(name string)    { e.PodName = name }

// AllBlocksClearedEvent represents all blocks being cleared
// ------------------------------------------------------------
// AllBlocksCleared (msgspec order)
// Python: [tag]
// ------------------------------------------------------------
type AllBlocksClearedEvent struct {
	_    struct{}  `msgpack:",array"`
	Type EventType `msgpack:"-"`

	// NOTE: These are NOT part of msgpack
	Timestamp time.Time `msgpack:"-"`
	ModelName string    `msgpack:"-"`
	PodName   string    `msgpack:"-"`
}

func (e *AllBlocksClearedEvent) GetType() EventType        { return e.Type }
func (e *AllBlocksClearedEvent) GetTimestamp() time.Time   { return e.Timestamp }
func (e *AllBlocksClearedEvent) setTimestamp(ts time.Time) { e.Timestamp = ts }
func (e *AllBlocksClearedEvent) GetModelName() string      { return e.ModelName }
func (e *AllBlocksClearedEvent) setModelName(name string)  { e.ModelName = name }
func (e *AllBlocksClearedEvent) GetPodName() string        { return e.PodName }
func (e *AllBlocksClearedEvent) setPodName(name string)    { e.PodName = name }

// EventBatch represents a batch of events from vLLM
// ------------------------------------------------------------
// Batch object
// Python msgspec.Struct(array_like=True):
//
// EventBatch encoded as:
//
//	[ ts, [<event1>, <event2>, ...] ]
//
// ------------------------------------------------------------
type EventBatch struct {
	Timestamp time.Time
	Events    []KVEvent
}
