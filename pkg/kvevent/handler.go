// Copyright 2025 AIBrix Authors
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

//go:build zmq
// +build zmq

package kvevent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

// eventHandler implements kvcache.EventHandler interface
type eventHandler struct {
	manager   *Manager
	podKey    string
	modelName string
	loraID    int64
}

// HandleEvent processes KV cache events
func (h *eventHandler) HandleEvent(event kvcache.KVEvent) error {
	// Check if manager is stopped before using its context
	h.manager.mu.RLock()
	stopped := h.manager.stopped
	h.manager.mu.RUnlock()

	if stopped {
		return ErrManagerStopped
	}

	// Create context with timeout
	// Use 10s timeout for event processing as sync indexer operations
	// may involve Redis calls and network I/O under high load
	ctx, cancel := context.WithTimeout(h.manager.ctx, 10*time.Second)
	defer cancel()

	switch e := event.(type) {
	case *kvcache.BlockStoredEvent:
		return h.handleBlockStored(ctx, e)
	case *kvcache.BlockRemovedEvent:
		return h.handleBlockRemoved(ctx, e)
	case *kvcache.AllBlocksClearedEvent:
		return h.handleAllBlocksCleared(ctx, e)
	default:
		klog.Warningf("Unknown event type: %T", event)
		return nil
	}
}

// publishedByBackend reports whether a storage backend, not the engine's own
// GPU and host memory, published the event: an SGLang L3 storage backend or a
// vLLM secondary offload tier, which name themselves in ownership. The index
// tracks only the engine's own copies, so these events are skipped: a backend
// store would be credited as the pod's host memory, and a backend removal
// would clear the pod's own host copy.
func publishedByBackend(ownership *string) bool {
	return ownership != nil && strings.TrimSpace(*ownership) != ""
}

// eventMedium returns the storage tier the index records for an event. Blocks
// a vLLM offload tier holds in REMOTE storage, outside the publishing pod, are
// credited to that pod like its storage tier, whatever medium they name.
func eventMedium(medium, locality *string) string {
	if locality != nil && strings.EqualFold(strings.TrimSpace(*locality), "REMOTE") {
		return "STORAGE"
	}
	if medium != nil {
		return *medium
	}
	return ""
}

func (h *eventHandler) handleBlockStored(ctx context.Context, event *kvcache.BlockStoredEvent) error {
	if publishedByBackend(event.Ownership) {
		klog.V(5).Infof("Skipping BlockStored event published by storage backend %s for pod %s",
			*event.Ownership, h.podKey)
		return nil
	}

	// Get sync indexer
	syncIndexer, err := h.manager.syncProvider.GetSyncIndexer(ctx)
	if err != nil {
		if IsTemporaryError(err) {
			klog.V(4).Infof("Temporary error getting sync indexer: %v", err)
			return nil // Don't fail on temporary errors
		}
		return fmt.Errorf("failed to get sync indexer: %w", err)
	}

	// Convert to sync event
	// Note: BlockHashes are already []int64 after msgpack decoding
	var groupIdx int64 = -1
	if event.GroupIdx != nil {
		groupIdx = *event.GroupIdx
	}
	medium := eventMedium(event.Medium, event.Locality)
	var loraName string
	if event.LoraName != nil {
		loraName = *event.LoraName
	}
	var cacheSalt string
	if event.CacheSalt != nil {
		cacheSalt = *event.CacheSalt
	}
	syncEvent := BlockStoredEvent{
		BlockHashes:     event.BlockHashes,
		ModelName:       h.modelName,
		LoraID:          h.loraID,
		SourcePod:       h.podKey,
		ParentBlockHash: event.ParentBlockHash,
		Tokens:          event.TokenIDs,
		Medium:          medium,
		LoraName:        loraName,
		CacheSalt:       cacheSalt,
		ExtraKeys:       event.ExtraKeys,
		GroupIdx:        groupIdx,
	}

	// Process event
	if err := syncIndexer.ProcessBlockStored(ctx, syncEvent); err != nil {
		klog.Errorf("Failed to process BlockStored event for pod %s: %v", h.podKey, err)
		return err
	}

	if klog.V(4).Enabled() {
		logEventTokens(h.podKey, h.modelName, event)
		klog.InfoS("Processed BlockStored event", "pod", h.podKey, "block_count", len(event.BlockHashes))
	}

	return nil
}

// logEventTokens logs the token ids of each block in a BlockStored event,
// to compare with the token ids the gateway gets from the engine's tokenize API.
func logEventTokens(podKey, modelName string, event *kvcache.BlockStoredEvent) {
	blocks := make([][]uint32, len(event.TokenIDs))
	tokenCount := 0
	for i, block := range event.TokenIDs {
		blocks[i] = tokenizer.ByteArrayToUint32(block)
		tokenCount += len(blocks[i])
	}
	var parentHash any
	if event.ParentBlockHash != nil {
		parentHash = *event.ParentBlockHash
	}
	klog.InfoS("kv_sync event",
		"pod", podKey,
		"model", modelName,
		"parent_block_hash", parentHash,
		"block_hashes", event.BlockHashes,
		"block_count", len(blocks),
		"token_count", tokenCount,
		"token_ids", blocks)
}

func (h *eventHandler) handleBlockRemoved(ctx context.Context, event *kvcache.BlockRemovedEvent) error {
	if publishedByBackend(event.Ownership) {
		klog.V(5).Infof("Skipping BlockRemoved event published by storage backend %s for pod %s",
			*event.Ownership, h.podKey)
		return nil
	}

	// Get sync indexer
	syncIndexer, err := h.manager.syncProvider.GetSyncIndexer(ctx)
	if err != nil {
		if IsTemporaryError(err) {
			klog.V(4).Infof("Temporary error getting sync indexer: %v", err)
			return nil // Don't fail on temporary errors
		}
		return fmt.Errorf("failed to get sync indexer: %w", err)
	}

	// Convert to sync event
	// Note: BlockHashes are already []int64 after msgpack decoding
	var groupIdx int64 = -1
	if event.GroupIdx != nil {
		groupIdx = *event.GroupIdx
	}
	medium := eventMedium(event.Medium, event.Locality)
	syncEvent := BlockRemovedEvent{
		BlockHashes: event.BlockHashes,
		ModelName:   h.modelName,
		LoraID:      h.loraID,
		SourcePod:   h.podKey,
		Medium:      medium,
		GroupIdx:    groupIdx,
	}

	// Process event
	if err := syncIndexer.ProcessBlockRemoved(ctx, syncEvent); err != nil {
		klog.Errorf("Failed to process BlockRemoved event for pod %s: %v", h.podKey, err)
		return err
	}

	klog.V(4).Infof("Processed BlockRemoved event: %d blocks for pod %s",
		len(event.BlockHashes), h.podKey)

	return nil
}

func (h *eventHandler) handleAllBlocksCleared(ctx context.Context, event *kvcache.AllBlocksClearedEvent) error {
	// The engine wiped its entire prefix cache (/reset_prefix_cache, OOM-driven
	// reset, or /sleep level>=1). The pod stays Running and /health still returns
	// 200, so the pod-unsubscribe path that normally calls RemovePrefix never
	// fires. If we don't purge the pod's entries here, the prefix router keeps
	// preferring this pod for prefixes whose blocks are now gone, turning every
	// such match into a cold miss. See issue #2287.
	//
	// h.podKey is the source of the one data-parallel rank this handler
	// subscribes to, so only that rank's entries are purged: the event, or the
	// client's reset of a view it can no longer trust, says nothing about the
	// pod's other ranks.
	//
	// Note: events alone are not a complete fix (vLLM only flushes queued KV
	// events from inside a scheduler step, so an idle/sleeping engine may never
	// emit this, and ZMQ delivery is lossy). Manager.CheckSleepStateBackstop
	// covers that gap from the engine's sleep-state metric.
	if err := h.manager.PurgePodPrefixCache(ctx, h.modelName, h.loraID, h.podKey); err != nil {
		klog.Errorf("Failed to process AllBlocksCleared event for pod %s: %v", h.podKey, err)
		return err
	}

	klog.V(4).Infof("Processed AllBlocksCleared event: purged prefix entries for pod %s", h.podKey)

	return nil
}
