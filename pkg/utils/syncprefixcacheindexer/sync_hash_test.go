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

import (
	"bytes"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test constants
const (
	testModelName = "test-model"
	testPod1Name  = "pod1"
)

// makeTokens creates a byte slice of the specified length filled with sequential values
func makeTokens(length int) []byte {
	tokens := make([]byte, length)
	for i := 0; i < length; i++ {
		tokens[i] = byte(i % 256)
	}
	return tokens
}

func TestNewSyncPrefixHashTable(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	if table.seed == 0 {
		t.Error("seed should not be zero")
	}

	if table.maxContexts != maxContexts {
		t.Errorf("expected maxContexts %d, got %d", maxContexts, table.maxContexts)
	}

	if table.contextCount.Load() != 0 {
		t.Error("initial context count should be 0")
	}
}

func TestGetPrefixHashes(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	testCases := []struct {
		name     string
		tokens   []byte
		expected int
	}{
		{
			name:     "empty tokens",
			tokens:   []byte{},
			expected: 0,
		},
		{
			name:     "single block",
			tokens:   makeTokens(16), // 16 bytes = 1 block with default block size
			expected: 1,
		},
		{
			name:     "multiple blocks",
			tokens:   makeTokens(48), // 48 bytes = 3 blocks with block size 16
			expected: 3,
		},
		{
			name:     "incomplete last block",
			tokens:   makeTokens(23), // 23 bytes = 1 complete block, incomplete block ignored
			expected: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hashes := table.GetPrefixHashes(tc.tokens)
			if len(hashes) != tc.expected {
				t.Errorf("expected %d hashes, got %d", tc.expected, len(hashes))
			}

			// Verify hashes are deterministic
			hashes2 := table.GetPrefixHashes(tc.tokens)
			if !reflect.DeepEqual(hashes, hashes2) {
				t.Error("hashes should be deterministic")
			}
		})
	}
}

func TestPrefixHashChaining(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Test that prefix hashes are chained correctly
	// With block size 16, we need 32 bytes for 2 blocks
	tokens := makeTokens(32)
	hashes := table.GetPrefixHashes(tokens)

	if len(hashes) != 2 {
		t.Fatalf("expected 2 hashes, got %d", len(hashes))
	}

	// Verify that changing early tokens affects all subsequent hashes
	tokens2 := make([]byte, 32)
	copy(tokens2, tokens)
	tokens2[0] = tokens2[0] + 1 // Changed first byte
	hashes2 := table.GetPrefixHashes(tokens2)

	if hashes[0] == hashes2[0] {
		t.Error("changing first block should change its hash")
	}

	if hashes[1] == hashes2[1] {
		t.Error("changing first block should affect second block hash due to chaining")
	}
}

func TestMatchPrefix(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(-1)
	tokens := makeTokens(32) // 32 bytes = 2 blocks with block size 16
	podName := testPod1Name

	// Initially, no matches
	readyPods := map[string]struct{}{podName: {}}
	matches, hashes := table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if len(matches) != 0 {
		t.Error("should have no matches initially")
	}
	if len(hashes) != 2 {
		t.Errorf("expected 2 hashes, got %d", len(hashes))
	}

	// Add prefixes
	err := table.AddPrefix(modelName, loraID, podName, hashes)
	if err != nil {
		t.Fatalf("failed to add prefix: %v", err)
	}

	// Now should match
	matches, _ = table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if len(matches) != 1 {
		t.Errorf("expected 1 match, got %d", len(matches))
	}
	if matches[podName] != 100 {
		t.Errorf("expected 100%% match, got %d%%", matches[podName])
	}

	// Test partial match - first block only
	partialTokens := makeTokens(16) // 16 bytes = 1 block
	partialHashes := table.GetPrefixHashes(partialTokens)
	matches, returnedHashes := table.MatchPrefix(modelName, loraID, partialTokens, readyPods)

	// Debug output
	t.Logf("Original tokens: %v (len=%d), hashes: %v", tokens, len(tokens), hashes)
	t.Logf("Partial tokens: %v (len=%d), hashes: %v", partialTokens, len(partialTokens), partialHashes)
	t.Logf("Returned hashes from MatchPrefix: %v", returnedHashes)
	t.Logf("Match percentage: %d%%", matches[podName])

	// Since partialTokens is 16 bytes (1 block) and that block is stored,
	// we expect 100% match (all blocks in the partial request matched)
	if matches[podName] != 100 {
		t.Errorf("expected 100%% match for partial tokens (all blocks matched), got %d%%", matches[podName])
	}
}

func TestProcessBlockStored(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(123)
	sourcePod := testPod1Name

	// Test validation
	t.Run("empty event", func(t *testing.T) {
		err := table.ProcessBlockStored(BlockStored{})
		if err != nil {
			t.Error("should handle empty event gracefully")
		}
	})

	t.Run("mismatched lengths", func(t *testing.T) {
		event := BlockStored{
			BlockHashes: []int64{1, 2},
			Tokens:      [][]byte{{1, 2, 3, 4}},
		}
		err := table.ProcessBlockStored(event)
		if err == nil {
			t.Error("should return error for mismatched lengths")
		}
	})

	// Create test event
	tokens1 := []byte{1, 2, 3, 4}
	tokens2 := []byte{5, 6, 7, 8}

	event := BlockStored{
		BlockHashes: []int64{1001, 1002},
		Tokens:      [][]byte{tokens1, tokens2},
		ModelName:   modelName,
		LoraID:      loraID,
		SourcePod:   sourcePod,
	}

	// Process event
	err := table.ProcessBlockStored(event)
	if err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	// Verify context was created
	if table.contextCount.Load() != 1 {
		t.Error("context count should be 1")
	}

	// Verify blocks were stored
	ctx := ModelContext{ModelName: modelName, LoraID: loraID}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist")
	}

	contextData := value.(*ContextData)

	// Check hash mapping
	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 2 {
		t.Errorf("expected 2 hash mappings, got %d", len(contextData.hashMapping.engineToAibrix))
	}
	contextData.mappingMu.RUnlock()

	// Check prefix store
	contextData.prefixMu.RLock()
	if contextData.prefixStore.totalPrefixes != 2 {
		t.Errorf("expected 2 prefixes, got %d", contextData.prefixStore.totalPrefixes)
	}
	contextData.prefixMu.RUnlock()

	// Test idempotency - process same event again
	err = table.ProcessBlockStored(event)
	if err != nil {
		t.Fatalf("failed to process block stored again: %v", err)
	}

	// Should still have same counts
	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 2 {
		t.Error("hash mapping count should remain 2")
	}
	contextData.mappingMu.RUnlock()
}

func TestProcessBlockStoredMultiBlockChain(t *testing.T) {
	bs := prefixCacheBlockSize
	tokens := makeTokens(3 * bs)
	parent := int64(1)
	blocks := [][]byte{tokens[:bs], tokens[bs : 2*bs], tokens[2*bs:]}
	readyPods := map[string]struct{}{testPod1Name: {}}

	tests := []struct {
		name   string
		events []BlockStored
	}{
		{
			name: "one event with all blocks",
			events: []BlockStored{
				{BlockHashes: []int64{1, 2, 3}, Tokens: blocks},
			},
		},
		{
			name: "first block already known",
			events: []BlockStored{
				{BlockHashes: []int64{1}, Tokens: blocks[:1]},
				{BlockHashes: []int64{1, 2, 3}, Tokens: blocks},
			},
		},
		{
			name: "event continuing from a parent block",
			events: []BlockStored{
				{BlockHashes: []int64{1}, Tokens: blocks[:1]},
				{BlockHashes: []int64{2, 3}, ParentBlockHash: &parent, Tokens: blocks[1:]},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()

			for _, ev := range tt.events {
				ev.ModelName = testModelName
				ev.LoraID = -1
				ev.SourcePod = testPod1Name
				if err := table.ProcessBlockStored(ev); err != nil {
					t.Fatalf("failed to process block stored: %v", err)
				}
			}

			matches, _ := table.MatchPrefix(testModelName, -1, tokens, readyPods)
			if matches[testPod1Name] != 100 {
				t.Errorf("expected 100%% match, got %d%%", matches[testPod1Name])
			}
		})
	}
}

// Requests are split by the engine's block size, which need not match
// AIBRIX_PREFIX_CACHE_BLOCK_SIZE: vLLM's default 16-token blocks are 64 bytes.
func TestMatchPrefixUsesEngineBlockSize(t *testing.T) {
	engineBlock := 4 * 16
	tokens := makeTokens(3 * engineBlock)
	blocks := [][]byte{tokens[:engineBlock], tokens[engineBlock : 2*engineBlock], tokens[2*engineBlock:]}
	full := BlockStored{BlockHashes: []int64{1, 2, 3}, Tokens: blocks}
	// A hybrid model's partial block: one short block continuing a prefix.
	one, two, parent := int64(1), int64(2), int64(3)
	partial := BlockStored{BlockHashes: []int64{4}, ParentBlockHash: &parent, Tokens: [][]byte{makeTokens(8)}}
	readyPods := map[string]struct{}{testPod1Name: {}}

	tests := []struct {
		name   string
		events []BlockStored
	}{
		{name: "full blocks", events: []BlockStored{full}},
		{name: "partial block after full blocks", events: []BlockStored{full, partial}},
		{name: "single short block first", events: []BlockStored{
			{BlockHashes: []int64{9}, Tokens: [][]byte{makeTokens(8)}}, full}},
		{name: "single short block, then one block per step", events: []BlockStored{
			{BlockHashes: []int64{9}, Tokens: [][]byte{makeTokens(8)}},
			{BlockHashes: []int64{1}, Tokens: blocks[:1]},
			{BlockHashes: []int64{2}, ParentBlockHash: &one, Tokens: blocks[1:2]},
			{BlockHashes: []int64{3}, ParentBlockHash: &two, Tokens: blocks[2:]}}},
		{name: "one block per step after offloaded blocks", events: []BlockStored{
			{BlockHashes: []int64{21, 22}, Tokens: [][]byte{makeTokens(2 * engineBlock), makeTokens(2 * engineBlock)}, Medium: MediumCPU},
			{BlockHashes: []int64{1}, Tokens: blocks[:1]},
			{BlockHashes: []int64{2}, ParentBlockHash: &one, Tokens: blocks[1:2]},
			{BlockHashes: []int64{3}, ParentBlockHash: &two, Tokens: blocks[2:]}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			if table.blockSize == engineBlock {
				t.Fatalf("test needs a block size other than %d", engineBlock)
			}
			for _, ev := range tt.events {
				ev.ModelName = testModelName
				ev.LoraID = -1
				ev.SourcePod = testPod1Name
				if err := table.ProcessBlockStored(ev); err != nil {
					t.Fatalf("failed to process block stored: %v", err)
				}
			}

			matches, hashes := table.MatchPrefix(testModelName, -1, tokens, readyPods)
			if matches[testPod1Name] != 100 || len(hashes) != 3 {
				t.Errorf("expected a 100%% match over 3 blocks, got %d%% over %d", matches[testPod1Name], len(hashes))
			}
		})
	}
}

func TestProcessBlockStoredUnknownParent(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	bs := prefixCacheBlockSize
	tokens := makeTokens(3 * bs)
	parent := int64(999)
	ev := BlockStored{
		BlockHashes:     []int64{2, 3},
		ParentBlockHash: &parent,
		Tokens:          [][]byte{tokens[bs : 2*bs], tokens[2*bs:]},
		ModelName:       testModelName,
		LoraID:          -1,
		SourcePod:       testPod1Name,
	}
	if err := table.ProcessBlockStored(ev); err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	matches, _ := table.MatchPrefix(testModelName, -1, tokens[bs:], map[string]struct{}{testPod1Name: {}})
	if matches[testPod1Name] != 0 {
		t.Errorf("expected 0%% match on a suffix with an unknown parent, got %d%%", matches[testPod1Name])
	}
}

func TestProcessBlockRemoved(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(-1)
	sourcePod := testPod1Name

	// First, store some blocks
	storeEvent := BlockStored{
		BlockHashes: []int64{2001, 2002, 2003},
		Tokens:      [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}, {9, 10, 11, 12}},
		ModelName:   modelName,
		LoraID:      loraID,
		SourcePod:   sourcePod,
	}

	err := table.ProcessBlockStored(storeEvent)
	if err != nil {
		t.Fatalf("failed to store blocks: %v", err)
	}

	// Now remove some blocks
	removeEvent := BlockRemoved{
		BlockHashes: []int64{2001, 2003},
		ModelName:   modelName,
		LoraID:      loraID,
	}

	err = table.ProcessBlockRemoved(removeEvent)
	if err != nil {
		t.Fatalf("failed to remove blocks: %v", err)
	}

	// Verify blocks were removed
	ctx := ModelContext{ModelName: modelName, LoraID: -1}
	value, _ := table.contextMap.Load(ctx)
	contextData := value.(*ContextData)

	contextData.mappingMu.RLock()

	// Should have only 1 block left (2002)
	if len(contextData.hashMapping.engineToAibrix) != 1 {
		t.Errorf("expected 1 hash mapping, got %d", len(contextData.hashMapping.engineToAibrix))
	}

	_, exists := contextData.hashMapping.engineToAibrix[2002]
	if !exists {
		t.Error("block 2002 should still exist")
	}

	contextData.mappingMu.RUnlock()
}

func TestConcurrentOperations(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	numGoroutines := 10
	numOperations := 100
	var wg sync.WaitGroup

	// Concurrent writes to different contexts
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			modelName := fmt.Sprintf("model-%d", id)
			loraID := int64(id)
			podName := fmt.Sprintf("pod-%d", id)

			for j := 0; j < numOperations; j++ {
				tokens := []byte{byte(j), byte(j + 1), byte(j + 2), byte(j + 3)}
				hashes := table.GetPrefixHashes(tokens)

				err := table.AddPrefix(modelName, loraID, podName, hashes)
				if err != nil {
					t.Errorf("goroutine %d: failed to add prefix: %v", id, err)
				}
			}
		}(i)
	}

	// Concurrent reads
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			modelName := fmt.Sprintf("model-%d", id)
			loraID := int64(id)
			podName := fmt.Sprintf("pod-%d", id)
			readyPods := map[string]struct{}{podName: {}}

			for j := 0; j < numOperations; j++ {
				tokens := []byte{byte(j), byte(j + 1), byte(j + 2), byte(j + 3)}
				table.MatchPrefix(modelName, loraID, tokens, readyPods)
			}
		}(i)
	}

	wg.Wait()

	// Verify all contexts were created
	expectedContexts := int32(numGoroutines)
	if table.contextCount.Load() != expectedContexts {
		t.Errorf("expected %d contexts, got %d", expectedContexts, table.contextCount.Load())
	}
}

func TestEviction(t *testing.T) {
	// Create table with short eviction settings
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           maxContexts,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      100 * time.Millisecond,
		evictionDuration:      200 * time.Millisecond,
		stopCh:                make(chan struct{}),
	}

	// Start eviction worker
	table.wg.Add(1)
	go table.evictionWorker()
	defer table.Close()

	// Add a context
	modelName := testModelName
	loraID := int64(-1)
	podName := testPod1Name
	tokens := []byte{1, 2, 3, 4}
	hashes := table.GetPrefixHashes(tokens)

	err := table.AddPrefix(modelName, loraID, podName, hashes)
	if err != nil {
		t.Fatalf("failed to add prefix: %v", err)
	}

	// Context should exist
	if table.contextCount.Load() != 1 {
		t.Error("context count should be 1")
	}

	// Manually set the last access time to be expired
	ctx := ModelContext{ModelName: modelName, LoraID: loraID}
	if value, exists := table.contextMap.Load(ctx); exists {
		contextData := value.(*ContextData)
		// Set last access to 5 minutes ago (well beyond eviction duration)
		contextData.prefixStore.lastAccess.Store(time.Now().Add(-5 * time.Minute).Unix())
	}

	// Force eviction
	table.performEviction()

	// Context should be evicted
	if table.contextCount.Load() != 0 {
		t.Errorf("context should have been evicted, but count is %d", table.contextCount.Load())

		// Debug: check if context still exists
		if _, exists := table.contextMap.Load(ctx); exists {
			t.Error("context still exists in map")
		}
	}
}

func TestMaxContextsLimit(t *testing.T) {
	// Create table with low limit
	table := NewSyncPrefixHashTable()
	table.maxContexts = 5
	defer table.Close()

	// Add more contexts than the limit
	for i := 0; i < 10; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		loraID := int64(i)
		podName := fmt.Sprintf("pod-%d", i)
		tokens := []byte{1, 2, 3, 4}
		hashes := table.GetPrefixHashes(tokens)

		err := table.AddPrefix(modelName, loraID, podName, hashes)
		if err != nil {
			t.Fatalf("failed to add prefix: %v", err)
		}
	}

	// Should have created all contexts (eviction is async)
	if table.contextCount.Load() != 10 {
		t.Errorf("expected 10 contexts, got %d", table.contextCount.Load())
	}
}

// TestMaxContextsLimitEnforcedOnEviction reproduces the maxContexts cap being a
// no-op: getOrCreateContextData schedules eviction once the count exceeds the
// cap, but performEviction never trimmed to the cap, only expired contexts
// that had been idle past evictionDuration. All 11 contexts here are fresh, so
// only the explicit cap enforcement can bring the count back down.
func TestMaxContextsLimitEnforcedOnEviction(t *testing.T) {
	// Construct the table without starting the background eviction worker
	// (unlike NewSyncPrefixHashTable): its 1-second check ticker could race
	// with the manual performEviction() call below and make this test flaky.
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           5,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      time.Hour,
		evictionDuration:      20 * time.Minute,
		stopCh:                make(chan struct{}),
	}
	defer table.Close()

	for i := 0; i < table.maxContexts+6; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		tokens := []byte{1, 2, 3, 4}
		hashes := table.GetPrefixHashes(tokens)
		if err := table.AddPrefix(modelName, -1, fmt.Sprintf("pod-%d", i), hashes); err != nil {
			t.Fatalf("failed to add prefix: %v", err)
		}
	}

	table.performEviction()

	if got := int(table.contextCount.Load()); got > table.maxContexts {
		t.Errorf("expected contextCount <= %d after performEviction, got %d", table.maxContexts, got)
	}
}

// TestPerformEvictionRemovesExpiredPodsFromActiveContext reproduces
// performEviction's Phase 3 doing nothing: evictExpiredPodsInBatch existed but
// was never called, so a pod that stopped sending traffic stayed in the
// prefix map of a context that itself is still active (recently touched by
// another pod).
func TestPerformEvictionRemovesExpiredPodsFromActiveContext(t *testing.T) {
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           maxContexts,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      time.Hour,
		evictionDuration:      20 * time.Minute,
		stopCh:                make(chan struct{}),
	}

	tokens := makeTokens(16) // one full block at the default block size
	hashes := table.GetPrefixHashes(tokens)
	if len(hashes) == 0 {
		t.Fatal("test setup produced no prefix hashes")
	}
	if err := table.AddPrefix(testModelName, -1, "stale-pod", hashes); err != nil {
		t.Fatalf("failed to add prefix: %v", err)
	}
	if err := table.AddPrefix(testModelName, -1, "fresh-pod", hashes); err != nil {
		t.Fatalf("failed to add prefix: %v", err)
	}

	// Back-date stale-pod's own entry, as if it stopped serving this context
	// well before evictionDuration ago, while fresh-pod (and the context
	// itself) stay recently touched so Phase 1/2 do not evict the context.
	ctx := ModelContext{ModelName: testModelName, LoraID: -1}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist after AddPrefix")
	}
	contextData := value.(*ContextData)
	staleTime := time.Now().Add(-time.Hour).Unix()
	contextData.prefixMu.RLock()
	for _, pods := range contextData.prefixStore.prefixMap {
		if podInfo, ok := pods["stale-pod"]; ok {
			podInfo.LastAccessTime.Store(staleTime)
		}
	}
	contextData.prefixMu.RUnlock()

	table.performEviction()

	if _, stillExists := table.contextMap.Load(ctx); !stillExists {
		t.Fatal("context should still exist: a fresh pod touched it after the stale one")
	}
	contextData.prefixMu.RLock()
	defer contextData.prefixMu.RUnlock()
	for _, pods := range contextData.prefixStore.prefixMap {
		if _, staleStillPresent := pods["stale-pod"]; staleStillPresent {
			t.Error("stale-pod's entry should have been evicted from the active context")
		}
		if _, freshPresent := pods["fresh-pod"]; !freshPresent {
			t.Error("fresh-pod's entry should not have been evicted")
		}
	}
}

func TestRemovePrefix(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(-1)
	pod1 := "pod1"
	pod2 := "pod2"
	tokens := makeTokens(32) // 32 bytes = 2 blocks with block size 16
	hashes := table.GetPrefixHashes(tokens)

	// Add prefixes for two pods
	_ = table.AddPrefix(modelName, loraID, pod1, hashes)
	_ = table.AddPrefix(modelName, loraID, pod2, hashes)

	// Both pods should match
	readyPods := map[string]struct{}{pod1: {}, pod2: {}}
	matches, _ := table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if len(matches) != 2 {
		t.Errorf("expected 2 matches, got %d", len(matches))
	}

	// Remove pod1
	err := table.RemovePrefix(modelName, loraID, pod1)
	if err != nil {
		t.Fatalf("failed to remove prefix: %v", err)
	}

	// Only pod2 should match now
	matches, _ = table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if len(matches) != 1 {
		t.Errorf("expected 1 match, got %d", len(matches))
	}
	if _, exists := matches[pod2]; !exists {
		t.Error("pod2 should still match")
	}
}

// TestRemovePrefixDropsReverseIndex checks that dropping a pod also removes the
// engine block mappings only that pod held, and their reverse index entries.
func TestRemovePrefixDropsReverseIndex(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	ctx := ModelContext{ModelName: testModelName, LoraID: int64(123)}
	event := BlockStored{
		BlockHashes: []int64{2001, 2002},
		Tokens:      [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}},
		ModelName:   ctx.ModelName,
		LoraID:      ctx.LoraID,
		SourcePod:   testPod1Name,
	}
	if err := table.ProcessBlockStored(event); err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	value, ok := table.contextMap.Load(ctx)
	if !ok {
		t.Fatal("context should exist")
	}
	contextData := value.(*ContextData)
	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 2 {
		t.Fatalf("expected 2 engine block mappings, got %d",
			len(contextData.hashMapping.engineToAibrix))
	}
	contextData.mappingMu.RUnlock()

	if err := table.RemovePrefix(ctx.ModelName, ctx.LoraID, testPod1Name); err != nil {
		t.Fatalf("failed to remove prefix: %v", err)
	}

	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 0 {
		t.Errorf("expected no engine block mappings, got %d",
			len(contextData.hashMapping.engineToAibrix))
	}
	contextData.mappingMu.RUnlock()

	table.blockIndexMu.RLock()
	if len(table.blockIndex) != 0 {
		t.Errorf("expected an empty reverse index, got %d entries", len(table.blockIndex))
	}
	table.blockIndexMu.RUnlock()
}

// TestEvictExpiredPodsKeepsEngineLookup checks that idle routing eviction
// retains the engine lookup needed for later removal events.
func TestEvictExpiredPodsKeepsEngineLookup(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	ctx := ModelContext{ModelName: testModelName, LoraID: int64(456)}
	event := BlockStored{
		BlockHashes: []int64{3001, 3002},
		Tokens:      [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}},
		ModelName:   ctx.ModelName,
		LoraID:      ctx.LoraID,
		SourcePod:   testPod1Name,
	}
	if err := table.ProcessBlockStored(event); err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	value, ok := table.contextMap.Load(ctx)
	if !ok {
		t.Fatal("context should exist")
	}
	contextData := value.(*ContextData)

	// Every pod in this context is now expired.
	table.evictExpiredPodsInBatch(
		[]evictionContext{{ctx: ctx, data: contextData}},
		time.Now().Unix()+1,
	)

	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 2 {
		t.Errorf("expected 2 retained engine block mappings, got %d",
			len(contextData.hashMapping.engineToAibrix))
	}
	contextData.mappingMu.RUnlock()

	table.blockIndexMu.RLock()
	if len(table.blockIndex) != 2 {
		t.Errorf("expected 2 retained reverse-index entries, got %d", len(table.blockIndex))
	}
	table.blockIndexMu.RUnlock()
}

func TestProcessAllBlocksCleared(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Test empty implementation
	event := AllBlocksCleared{}
	err := table.ProcessAllBlocksCleared(event)
	if err != nil {
		t.Errorf("ProcessAllBlocksCleared should not return error: %v", err)
	}
}

func TestReverseIndex(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Add blocks to multiple contexts
	sharedBlock := int64(5000)
	for i := 0; i < 3; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		event := BlockStored{
			BlockHashes: []int64{sharedBlock, int64(1000 + i)},
			Tokens:      [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}},
			ModelName:   modelName,
			LoraID:      -1,
			SourcePod:   "pod1",
		}
		err := table.ProcessBlockStored(event)
		if err != nil {
			t.Fatalf("failed to process block: %v", err)
		}
	}

	// Verify reverse index
	table.blockIndexMu.RLock()
	contexts := table.blockIndex[sharedBlock]
	if len(contexts) != 3 {
		t.Errorf("expected 3 contexts for shared block, got %d", len(contexts))
	}
	table.blockIndexMu.RUnlock()

	// Remove shared block from each context separately
	for i := 0; i < 3; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		removeEvent := BlockRemoved{
			BlockHashes: []int64{sharedBlock},
			ModelName:   modelName,
			LoraID:      -1,
		}
		err := table.ProcessBlockRemoved(removeEvent)
		if err != nil {
			t.Fatalf("failed to remove block: %v", err)
		}
	}

	// Verify block was removed from all contexts
	for i := 0; i < 3; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		ctx := ModelContext{ModelName: modelName, LoraID: -1}
		value, _ := table.contextMap.Load(ctx)
		contextData := value.(*ContextData)

		contextData.mappingMu.RLock()
		if _, exists := contextData.hashMapping.engineToAibrix[sharedBlock]; exists {
			t.Errorf("shared block should be removed from context %s", modelName)
		}
		contextData.mappingMu.RUnlock()
	}
}

func TestScheduleEviction(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Set eviction flag
	table.scheduleEviction()

	// Verify flag is set
	if !table.evictionNeeded.Load() {
		t.Error("eviction flag should be set")
	}

	// Wait for eviction to be triggered (1 second check interval + buffer)
	time.Sleep(1500 * time.Millisecond)

	// Flag should be cleared after eviction runs
	if table.evictionNeeded.Load() {
		t.Error("eviction flag should be cleared after eviction")
	}

	// Additionally verify eviction can run
	if table.evictionRunning.Load() {
		t.Error("eviction should not still be running")
	}
}

func TestGracefulShutdown(t *testing.T) {
	table := NewSyncPrefixHashTable()

	// Add some contexts
	for i := 0; i < 5; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		tokens := []byte{1, 2, 3, 4}
		hashes := table.GetPrefixHashes(tokens)
		_ = table.AddPrefix(modelName, int64(i), "pod1", hashes)
	}

	// Close should complete within timeout
	start := time.Now()
	table.Close()
	elapsed := time.Since(start)

	if elapsed > 6*time.Second {
		t.Errorf("shutdown took too long: %v", elapsed)
	}
}

// TestConcurrentEventProcessingFromMultiplePods tests processing events from multiple pods concurrently
func TestConcurrentEventProcessingFromMultiplePods(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(-1)
	numPods := 10
	numEventsPerPod := 100
	var wg sync.WaitGroup

	// Concurrent event processing from multiple pods
	for i := 0; i < numPods; i++ {
		wg.Add(1)
		go func(podID int) {
			defer wg.Done()

			podName := fmt.Sprintf("pod-%d", podID)

			for j := 0; j < numEventsPerPod; j++ {
				// Mix of store and remove events
				if j%3 == 0 {
					// Store event
					blockHash := int64(podID*1000 + j)
					event := BlockStored{
						BlockHashes: []int64{blockHash},
						Tokens:      [][]byte{{byte(j), byte(j), byte(j), byte(j)}},
						ModelName:   modelName,
						LoraID:      loraID,
						SourcePod:   podName,
					}

					err := table.ProcessBlockStored(event)
					if err != nil {
						t.Errorf("pod %d: failed to process block stored: %v", podID, err)
					}
				} else if j%3 == 1 && j > 0 {
					// Remove event for previously stored block
					blockHash := int64(podID*1000 + j - 1)
					event := BlockRemoved{
						BlockHashes: []int64{blockHash},
						ModelName:   modelName,
						LoraID:      loraID,
					}

					err := table.ProcessBlockRemoved(event)
					if err != nil {
						t.Errorf("pod %d: failed to process block removed: %v", podID, err)
					}
				}
			}
		}(i)
	}

	wg.Wait()

	// Verify context exists
	ctx := ModelContext{ModelName: modelName, LoraID: loraID}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist after concurrent operations")
	}

	contextData := value.(*ContextData)

	// Check that we have some blocks remaining
	contextData.mappingMu.RLock()
	blockCount := len(contextData.hashMapping.engineToAibrix)
	contextData.mappingMu.RUnlock()

	if blockCount == 0 {
		t.Error("should have some blocks after concurrent operations")
	}

	t.Logf("Final block count after concurrent operations: %d", blockCount)
}

// TestEventValidation tests validation of events
func TestEventValidation(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	testCases := []struct {
		name      string
		event     BlockStored
		wantError bool
	}{
		{
			name: "valid event",
			event: BlockStored{
				BlockHashes: []int64{1, 2, 3},
				Tokens:      [][]byte{{1}, {2}, {3}},
				ModelName:   "model",
				LoraID:      -1,
				SourcePod:   "pod1",
			},
			wantError: false,
		},
		{
			name: "empty block hashes",
			event: BlockStored{
				BlockHashes: []int64{},
				Tokens:      [][]byte{},
				ModelName:   "model",
				LoraID:      -1,
				SourcePod:   "pod1",
			},
			wantError: false, // Empty is allowed
		},
		{
			name: "mismatched lengths",
			event: BlockStored{
				BlockHashes: []int64{1, 2},
				Tokens:      [][]byte{{1}}, // Length mismatch
				ModelName:   "model",
				LoraID:      -1,
				SourcePod:   "pod1",
			},
			wantError: true,
		},
		{
			// vLLM's offloading connector sends only hashes and the tier;
			// the tier is added to blocks already indexed, not an error.
			name: "nil tokens",
			event: BlockStored{
				BlockHashes: []int64{1, 2},
				Tokens:      nil,
				ModelName:   "model",
				LoraID:      -1,
				SourcePod:   "pod1",
			},
			wantError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := table.ProcessBlockStored(tc.event)
			if tc.wantError && err == nil {
				t.Error("expected error but got none")
			}
			if !tc.wantError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// TestMemoryCleanup tests that memory is properly cleaned up
func TestMemoryCleanup(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	modelName := testModelName
	loraID := int64(-1)

	// Add and remove many blocks
	for i := 0; i < 1000; i++ {
		// Store block
		storeEvent := BlockStored{
			BlockHashes: []int64{int64(i)},
			Tokens:      [][]byte{{byte(i), byte(i), byte(i), byte(i)}},
			ModelName:   modelName,
			LoraID:      loraID,
			SourcePod:   "pod1",
		}

		err := table.ProcessBlockStored(storeEvent)
		if err != nil {
			t.Fatalf("failed to store block %d: %v", i, err)
		}

		// Immediately remove it
		removeEvent := BlockRemoved{
			BlockHashes: []int64{int64(i)},
			ModelName:   modelName,
			LoraID:      loraID,
		}

		err = table.ProcessBlockRemoved(removeEvent)
		if err != nil {
			t.Fatalf("failed to remove block %d: %v", i, err)
		}
	}

	// Verify context still exists but is empty
	ctx := ModelContext{ModelName: modelName, LoraID: loraID}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should still exist")
	}

	contextData := value.(*ContextData)

	// Check that no blocks remain
	contextData.mappingMu.RLock()
	if len(contextData.hashMapping.engineToAibrix) != 0 {
		t.Errorf("expected 0 blocks, got %d", len(contextData.hashMapping.engineToAibrix))
	}
	contextData.mappingMu.RUnlock()

	// Check reverse index is clean
	table.blockIndexMu.RLock()
	for blockHash, contexts := range table.blockIndex {
		if len(contexts) > 0 {
			t.Errorf("block %d still has %d contexts in reverse index", blockHash, len(contexts))
		}
	}
	table.blockIndexMu.RUnlock()
}

// blockTracked reports whether an engine block hash still has an entry in the
// engine-to-aibrix mapping and in the reverse block index for ctx. Both must
// survive for as long as any pod holds the block, otherwise a later replica's
// BlockRemoved for the same block can no longer be resolved.
func blockTracked(t *testing.T, table *SyncPrefixHashTable, ctx ModelContext, engineBlockHash int64) (mapped bool, indexed bool) {
	t.Helper()

	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatalf("context %v should exist", ctx)
	}
	contextData := value.(*ContextData)

	contextData.mappingMu.RLock()
	_, mapped = contextData.hashMapping.engineToAibrix[engineBlockHash]
	contextData.mappingMu.RUnlock()

	table.blockIndexMu.RLock()
	for _, indexedCtx := range table.blockIndex[engineBlockHash] {
		if indexedCtx == ctx {
			indexed = true
			break
		}
	}
	table.blockIndexMu.RUnlock()

	return mapped, indexed
}

// TestProcessBlockRemovedOnlyEvictsSourcePod verifies that a BlockRemoved event
// drops only the pod that reported it, so replicas that still hold the block
// keep matching.
func TestProcessBlockRemovedOnlyEvictsSourcePod(t *testing.T) {
	modelName := testModelName
	loraID := int64(-1)
	pod1 := testPod1Name
	pod2 := "pod2"
	tokens := makeTokens(16) // 16 bytes = 1 block with block size 16
	blockHash := int64(7001)

	testCases := []struct {
		name        string
		removedBy   []string // SourcePod of each BlockRemoved event, in order
		wantMatches []string
		wantTracked bool // mapping and reverse index still hold the block
	}{
		{
			name:        "one of two pods evicts the block",
			removedBy:   []string{pod1},
			wantMatches: []string{pod2},
			wantTracked: true,
		},
		{
			name:        "both pods evict the block",
			removedBy:   []string{pod1, pod2},
			wantMatches: nil,
			wantTracked: false,
		},
		{
			name:        "event without a source pod clears the entry",
			removedBy:   []string{""},
			wantMatches: nil,
			wantTracked: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()

			for _, pod := range []string{pod1, pod2} {
				storeEvent := BlockStored{
					BlockHashes: []int64{blockHash},
					Tokens:      [][]byte{tokens},
					ModelName:   modelName,
					LoraID:      loraID,
					SourcePod:   pod,
				}
				if err := table.ProcessBlockStored(storeEvent); err != nil {
					t.Fatalf("failed to store block for %s: %v", pod, err)
				}
			}

			readyPods := map[string]struct{}{pod1: {}, pod2: {}}
			if matches, _ := table.MatchPrefix(modelName, loraID, tokens, readyPods); len(matches) != 2 {
				t.Fatalf("expected both pods to match before removal, got %v", matches)
			}

			for _, sourcePod := range tc.removedBy {
				removeEvent := BlockRemoved{
					BlockHashes: []int64{blockHash},
					ModelName:   modelName,
					LoraID:      loraID,
					SourcePod:   sourcePod,
				}
				if err := table.ProcessBlockRemoved(removeEvent); err != nil {
					t.Fatalf("failed to remove block: %v", err)
				}
			}

			matches, _ := table.MatchPrefix(modelName, loraID, tokens, readyPods)
			if len(matches) != len(tc.wantMatches) {
				t.Fatalf("expected %d matches, got %v", len(tc.wantMatches), matches)
			}
			for _, pod := range tc.wantMatches {
				if _, exists := matches[pod]; !exists {
					t.Errorf("%s still holds the block and should match, got %v", pod, matches)
				}
			}

			ctx := ModelContext{ModelName: modelName, LoraID: loraID}
			mapped, indexed := blockTracked(t, table, ctx, blockHash)
			if mapped != tc.wantTracked {
				t.Errorf("engine-to-aibrix mapping for block %d: got present=%t, want %t", blockHash, mapped, tc.wantTracked)
			}
			if indexed != tc.wantTracked {
				t.Errorf("reverse block index for block %d: got present=%t, want %t", blockHash, indexed, tc.wantTracked)
			}
		})
	}
}

// TestProcessBlockRemovedMixedEvent covers the realistic vLLM eviction shape: one
// BlockRemoved carrying several block hashes where the reporting pod is the last
// holder of only some of them.
func TestProcessBlockRemovedMixedEvent(t *testing.T) {
	modelName := testModelName
	loraID := int64(-1)
	pod1 := testPod1Name
	pod2 := "pod2"
	tokens := makeTokens(32) // 32 bytes = 2 blocks with block size 16
	sharedBlock := int64(9001)
	pod1OnlyBlock := int64(9002)

	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Both pods hold the first block, only pod1 holds the second.
	for _, pod := range []string{pod1, pod2} {
		storeEvent := BlockStored{
			BlockHashes: []int64{sharedBlock},
			Tokens:      [][]byte{tokens[:16]},
			ModelName:   modelName,
			LoraID:      loraID,
			SourcePod:   pod,
		}
		if err := table.ProcessBlockStored(storeEvent); err != nil {
			t.Fatalf("failed to store shared block for %s: %v", pod, err)
		}
	}
	storeEvent := BlockStored{
		BlockHashes:     []int64{pod1OnlyBlock},
		ParentBlockHash: &sharedBlock,
		Tokens:          [][]byte{tokens[16:]},
		ModelName:       modelName,
		LoraID:          loraID,
		SourcePod:       pod1,
	}
	if err := table.ProcessBlockStored(storeEvent); err != nil {
		t.Fatalf("failed to store second block for %s: %v", pod1, err)
	}

	readyPods := map[string]struct{}{pod1: {}, pod2: {}}
	matches, _ := table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if matches[pod1] != 100 || matches[pod2] != 50 {
		t.Fatalf("expected %s at 100%% and %s at 50%% before removal, got %v", pod1, pod2, matches)
	}

	// pod1 evicts both blocks at once, but is the last holder of the second only.
	removeEvent := BlockRemoved{
		BlockHashes: []int64{sharedBlock, pod1OnlyBlock},
		ModelName:   modelName,
		LoraID:      loraID,
		SourcePod:   pod1,
	}
	if err := table.ProcessBlockRemoved(removeEvent); err != nil {
		t.Fatalf("failed to remove blocks: %v", err)
	}

	ctx := ModelContext{ModelName: modelName, LoraID: loraID}
	if mapped, indexed := blockTracked(t, table, ctx, sharedBlock); !mapped || !indexed {
		t.Errorf("block %d is still held by %s, want it kept (mapped=%t, indexed=%t)", sharedBlock, pod2, mapped, indexed)
	}
	if mapped, indexed := blockTracked(t, table, ctx, pod1OnlyBlock); mapped || indexed {
		t.Errorf("block %d lost its last pod, want it dropped (mapped=%t, indexed=%t)", pod1OnlyBlock, mapped, indexed)
	}

	matches, _ = table.MatchPrefix(modelName, loraID, tokens, readyPods)
	if len(matches) != 1 || matches[pod2] != 50 {
		t.Errorf("expected only %s to match the first block at 50%%, got %v", pod2, matches)
	}
}

// TestTotalPrefixesStaysConsistentAfterRemove verifies that the prefix counter
// used to enforce maxPrefixesPerContext tracks the actual prefix map.
func TestTotalPrefixesStaysConsistentAfterRemove(t *testing.T) {
	modelName := testModelName
	loraID := int64(-1)
	pod1 := testPod1Name
	pod2 := "pod2"
	tokens := makeTokens(16) // 16 bytes = 1 block with block size 16
	blockHash := int64(8001)

	store := func(t *testing.T, table *SyncPrefixHashTable, pod string) {
		t.Helper()
		storeEvent := BlockStored{
			BlockHashes: []int64{blockHash},
			Tokens:      [][]byte{tokens},
			ModelName:   modelName,
			LoraID:      loraID,
			SourcePod:   pod,
		}
		if err := table.ProcessBlockStored(storeEvent); err != nil {
			t.Fatalf("failed to store block for %s: %v", pod, err)
		}
	}
	remove := func(t *testing.T, table *SyncPrefixHashTable, pod string) {
		t.Helper()
		removeEvent := BlockRemoved{
			BlockHashes: []int64{blockHash},
			ModelName:   modelName,
			LoraID:      loraID,
			SourcePod:   pod,
		}
		if err := table.ProcessBlockRemoved(removeEvent); err != nil {
			t.Fatalf("failed to remove block: %v", err)
		}
	}

	testCases := []struct {
		name      string
		run       func(t *testing.T, table *SyncPrefixHashTable)
		wantTotal int64
	}{
		{
			name: "one of two pods evicts the block",
			run: func(t *testing.T, table *SyncPrefixHashTable) {
				store(t, table, pod1)
				store(t, table, pod2)
				remove(t, table, pod1)
			},
			wantTotal: 1,
		},
		{
			name: "removal event arrives after the pod was unsubscribed",
			run: func(t *testing.T, table *SyncPrefixHashTable) {
				store(t, table, pod1)
				if err := table.RemovePrefix(modelName, loraID, pod1); err != nil {
					t.Fatalf("failed to remove prefix: %v", err)
				}
				remove(t, table, pod1)
			},
			wantTotal: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()

			tc.run(t, table)

			ctx := ModelContext{ModelName: modelName, LoraID: loraID}
			value, exists := table.contextMap.Load(ctx)
			if !exists {
				t.Fatal("context should exist")
			}
			contextData := value.(*ContextData)

			contextData.prefixMu.RLock()
			totalPrefixes := contextData.prefixStore.totalPrefixes
			prefixMapSize := int64(len(contextData.prefixStore.prefixMap))
			contextData.prefixMu.RUnlock()

			if totalPrefixes != tc.wantTotal {
				t.Errorf("expected totalPrefixes %d, got %d", tc.wantTotal, totalPrefixes)
			}
			if totalPrefixes != prefixMapSize {
				t.Errorf("totalPrefixes %d disagrees with prefix map size %d", totalPrefixes, prefixMapSize)
			}
		})
	}
}

// TestMatchPrefixRefreshesPodLastAccessTime reproduces the regression Phase 3
// introduces once activated: a MatchPrefix hit is real use of a pod's cached
// block, but nothing recorded that on the pod's own PodInfo, only on the
// PodInfo.LastAccessTime.Store in AddPrefix/addPrefixToPodLocked. A pod whose
// block is heavily matched but never re-added would still look expired to
// evictExpiredPodsInBatch and be dropped out from under live traffic.
func TestMatchPrefixRefreshesPodLastAccessTime(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	tokens := makeTokens(16)
	hashes := table.GetPrefixHashes(tokens)
	if err := table.AddPrefix(testModelName, -1, testPod1Name, hashes); err != nil {
		t.Fatalf("failed to add prefix: %v", err)
	}

	ctx := ModelContext{ModelName: testModelName, LoraID: -1}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist after AddPrefix")
	}
	contextData := value.(*ContextData)

	var podInfo *PodInfo
	contextData.prefixMu.RLock()
	for _, pods := range contextData.prefixStore.prefixMap {
		if pi, ok := pods[testPod1Name]; ok {
			podInfo = pi
		}
	}
	contextData.prefixMu.RUnlock()
	if podInfo == nil {
		t.Fatal("pod info should exist after AddPrefix")
	}

	stale := time.Now().Add(-time.Hour).Unix()
	podInfo.LastAccessTime.Store(stale)

	readyPods := map[string]struct{}{testPod1Name: {}}
	matches, _ := table.MatchPrefix(testModelName, -1, tokens, readyPods)
	if matches[testPod1Name] != 100 {
		t.Fatalf("expected a full match, got %v", matches)
	}

	if got := podInfo.LastAccessTime.Load(); got <= stale {
		t.Errorf("expected the match to refresh LastAccessTime past %d, got %d", stale, got)
	}
}

// TestProcessBlockStoredRefreshesContextLastAccess reproduces the same class
// of regression at the context level: enforceContextLimit and Phase 1 both
// rank contexts by prefixStore.lastAccess, which used to be touched only by
// AddPrefix and MatchPrefix. A context fed purely by KV events (no gateway
// ever calls AddPrefix/MatchPrefix against it directly, which is the normal
// case for the sync indexer) kept the timestamp from its creation forever,
// so it looked like the oldest context in the table no matter how much event
// traffic it carried, and was the first to be evicted under the cap.
func TestProcessBlockStoredRefreshesContextLastAccess(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	block1 := int64(1001)
	event := BlockStored{
		BlockHashes: []int64{block1},
		Tokens:      [][]byte{makeTokens(16)},
		ModelName:   testModelName,
		LoraID:      -1,
		SourcePod:   testPod1Name,
	}
	if err := table.ProcessBlockStored(event); err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	ctx := ModelContext{ModelName: testModelName, LoraID: -1}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist after ProcessBlockStored")
	}
	contextData := value.(*ContextData)

	stale := time.Now().Add(-time.Hour).Unix()
	contextData.prefixStore.lastAccess.Store(stale)

	// A later block in the same sequence: genuine, ongoing KV event traffic.
	block2 := int64(1002)
	event2 := BlockStored{
		BlockHashes:     []int64{block2},
		Tokens:          [][]byte{makeTokens(16)},
		ModelName:       testModelName,
		LoraID:          -1,
		SourcePod:       testPod1Name,
		ParentBlockHash: &block1,
	}
	if err := table.ProcessBlockStored(event2); err != nil {
		t.Fatalf("failed to process second block stored: %v", err)
	}

	if got := contextData.prefixStore.lastAccess.Load(); got <= stale {
		t.Errorf("expected the event to refresh lastAccess past %d, got %d", stale, got)
	}
}

// TestProcessBlockRemovedRefreshesContextLastAccess covers the removal side
// of the same fix.
func TestProcessBlockRemovedRefreshesContextLastAccess(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	blockHash := int64(2001)
	if err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{blockHash},
		Tokens:      [][]byte{makeTokens(16)},
		ModelName:   testModelName,
		LoraID:      -1,
		SourcePod:   testPod1Name,
	}); err != nil {
		t.Fatalf("failed to process block stored: %v", err)
	}

	ctx := ModelContext{ModelName: testModelName, LoraID: -1}
	value, exists := table.contextMap.Load(ctx)
	if !exists {
		t.Fatal("context should exist after ProcessBlockStored")
	}
	contextData := value.(*ContextData)

	stale := time.Now().Add(-time.Hour).Unix()
	contextData.prefixStore.lastAccess.Store(stale)

	if err := table.ProcessBlockRemoved(BlockRemoved{
		BlockHashes: []int64{blockHash},
		ModelName:   testModelName,
		LoraID:      -1,
		SourcePod:   testPod1Name,
	}); err != nil {
		t.Fatalf("failed to process block removed: %v", err)
	}

	if got := contextData.prefixStore.lastAccess.Load(); got <= stale {
		t.Errorf("expected the removal to refresh lastAccess past %d, got %d", stale, got)
	}
}

// TestEnforceContextLimitDropsBlockIndex reproduces the blockIndex leak: an
// evicted context's engine block hashes stayed in the reverse index forever,
// because only per-block ProcessBlockRemoved cleaned it, never a whole-context
// eviction. Before this PR enforceContextLimit was dead code, so the leak was
// unreachable; activating it (this PR) makes evict-recreate churn on one
// (model, lora) pair grow blockIndex without bound unless eviction cleans up
// after itself the same way ProcessBlockRemoved does.
func TestEnforceContextLimitDropsBlockIndex(t *testing.T) {
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           1,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      time.Hour,
		evictionDuration:      20 * time.Minute,
		stopCh:                make(chan struct{}),
		blockIndex:            make(map[int64][]ModelContext),
	}
	defer table.Close()

	oldBlock := int64(3001)
	if err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{oldBlock},
		Tokens:      [][]byte{makeTokens(16)},
		ModelName:   "old-model",
		LoraID:      -1,
		SourcePod:   testPod1Name,
	}); err != nil {
		t.Fatalf("failed to process block stored for old-model: %v", err)
	}
	// Explicitly back-date old-model's lastAccess: real ProcessBlockStored
	// calls this close together land in the same wall-clock second, and a
	// sort on equal keys is not deterministic, so relying on call order alone
	// would make this test flaky.
	oldCtx := ModelContext{ModelName: "old-model", LoraID: -1}
	oldValue, exists := table.contextMap.Load(oldCtx)
	if !exists {
		t.Fatal("old-model's context should exist after ProcessBlockStored")
	}
	oldValue.(*ContextData).prefixStore.lastAccess.Store(time.Now().Add(-time.Hour).Unix())

	newBlock := int64(3002)
	if err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{newBlock},
		Tokens:      [][]byte{makeTokens(16)},
		ModelName:   "new-model",
		LoraID:      -1,
		SourcePod:   testPod1Name,
	}); err != nil {
		t.Fatalf("failed to process block stored for new-model: %v", err)
	}

	// old-model's lastAccess is an hour in the past, new-model's is "now", so
	// enforceContextLimit must pick old-model regardless of map/sort order.
	if excess := int(table.contextCount.Load()) - table.maxContexts; excess > 0 {
		table.enforceContextLimit(excess)
	}

	if _, stillExists := table.contextMap.Load(ModelContext{ModelName: "old-model", LoraID: -1}); stillExists {
		t.Fatal("old-model's context should have been evicted")
	}

	table.blockIndexMu.RLock()
	_, indexed := table.blockIndex[oldBlock]
	table.blockIndexMu.RUnlock()
	if indexed {
		t.Error("blockIndex should no longer reference the evicted context's block hash")
	}
}

func TestAdapterBlocksAreIndexedPerAdapter(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	tokens := makeTokens(32)
	ready := map[string]struct{}{testPod1Name: {}}
	adapter := LoraIDFromName("sql-lora")

	err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{3001, 3002},
		Tokens:      [][]byte{tokens[:16], tokens[16:]},
		ModelName:   testModelName,
		LoraID:      -1,
		LoraName:    "sql-lora",
		SourcePod:   testPod1Name,
	})
	if err != nil {
		t.Fatalf("failed to store blocks: %v", err)
	}

	if matches, _ := table.MatchPrefix(testModelName, -1, tokens, ready); len(matches) != 0 {
		t.Errorf("base model matched the adapter's blocks: %v", matches)
	}
	if matches, _ := table.MatchPrefix(testModelName, adapter, tokens, ready); matches[testPod1Name] != 100 {
		t.Errorf("adapter match = %v, want 100 for %s", matches, testPod1Name)
	}

	// vLLM's BlockRemoved does not name the adapter.
	err = table.ProcessBlockRemoved(BlockRemoved{
		BlockHashes: []int64{3002},
		ModelName:   testModelName,
		LoraID:      -1,
		SourcePod:   testPod1Name,
	})
	if err != nil {
		t.Fatalf("failed to remove blocks: %v", err)
	}
	if matches, _ := table.MatchPrefix(testModelName, adapter, tokens, ready); matches[testPod1Name] != 50 {
		t.Errorf("adapter match after removal = %v, want 50 for %s", matches, testPod1Name)
	}

	if err := table.RemovePrefix(testModelName, -1, testPod1Name); err != nil {
		t.Fatalf("failed to remove pod: %v", err)
	}
	if matches, _ := table.MatchPrefix(testModelName, adapter, tokens, ready); len(matches) != 0 {
		t.Errorf("adapter still matched a removed pod: %v", matches)
	}
}

func storeSaltedBlock(t *testing.T, table *SyncPrefixHashTable, pod, salt string, engineHash int64) {
	t.Helper()
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{engineHash},
		Tokens:      [][]byte{tierTestBlock(0)},
		ModelName:   tierTestModel,
		LoraID:      -1,
		SourcePod:   pod,
		CacheSalt:   salt,
	}))
}

func matchSalted(table *SyncPrefixHashTable, salt string) map[string]int {
	matched, _ := table.MatchPrefix(tierTestModel, CacheSaltedLoraID(-1, salt), tierTestBlock(0),
		map[string]struct{}{"p1": {}, "p2": {}})
	return matched
}

func TestCacheSaltedLoraID(t *testing.T) {
	assert.Equal(t, int64(-1), CacheSaltedLoraID(-1, ""), "no salt keeps the context")
	assert.Equal(t, int64(7), CacheSaltedLoraID(7, ""))
	a := CacheSaltedLoraID(-1, "a")
	assert.GreaterOrEqual(t, a, int64(0))
	assert.NotEqual(t, a, CacheSaltedLoraID(-1, "b"))
	assert.NotEqual(t, a, CacheSaltedLoraID(LoraIDFromName("adapter"), "a"), "the adapter stays part of the context")
}

// SGLang keys its radix tree by cache_salt: the same tokens cached under one salt
// are not reusable by a request with another salt or none.
func TestCacheSaltScopesBlocks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	storeSaltedBlock(t, table, "p1", "tenant-a", 1)
	storeSaltedBlock(t, table, "p2", "", 2)

	assert.Equal(t, map[string]int{"p1": 100}, matchSalted(table, "tenant-a"))
	assert.Equal(t, map[string]int{"p2": 100}, matchSalted(table, ""))
	assert.Empty(t, matchSalted(table, "tenant-b"))

	// SGLang scopes the context by salt and keeps the token hash unchanged.
	value, ok := table.contextMap.Load(ModelContext{ModelName: tierTestModel, LoraID: CacheSaltedLoraID(-1, "tenant-a")})
	require.True(t, ok)
	data := value.(*ContextData)
	data.mappingMu.RLock()
	defer data.mappingMu.RUnlock()
	assert.Equal(t, table.GetPrefixHashes(tierTestBlock(0))[0], data.hashMapping.engineToAibrix[1])
}

// BlockRemoved names neither the adapter nor the salt; the reverse index still
// finds the salted context.
func TestCacheSaltedBlockRemoved(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	storeSaltedBlock(t, table, "p1", "tenant-a", 1)
	require.NoError(t, table.ProcessBlockRemoved(BlockRemoved{
		BlockHashes: []int64{1},
		ModelName:   tierTestModel,
		LoraID:      -1,
		SourcePod:   "p1",
	}))
	assert.Empty(t, matchSalted(table, "tenant-a"))
}

func TestDPRankSource(t *testing.T) {
	assert.Equal(t, "ns/pod", DPRankSource("ns/pod", 0))
	assert.Equal(t, "ns/pod@dp3", DPRankSource("ns/pod", 3))
	assert.Equal(t, "ns/pod", PodOfSource("ns/pod@dp3"))
	assert.Equal(t, "ns/pod", PodOfSource("ns/pod"))
}

func matchRanks(table *SyncPrefixHashTable, n int) map[string]int {
	var tokens []byte
	for i := 0; i < n; i++ {
		tokens = append(tokens, tierTestBlock(i)...)
	}
	// Only pods are ready, never rank sources.
	matched, _ := table.MatchPrefix(tierTestModel, -1, tokens, map[string]struct{}{"p1": {}, "p2": {}})
	return matched
}

// Each data-parallel rank of a pod has its own KV cache: one rank evicting a
// block leaves the pod's credit for the copy another rank holds.
func TestDPRanksScoreAsTheirPod(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	storeTierBlock(t, table, "p1", MediumGPU, -1, 0)
	storeTierBlock(t, table, DPRankSource("p1", 1), MediumGPU, -1, 0)
	assert.Equal(t, map[string]int{"p1": 100}, matchRanks(table, 1))

	removeTierBlock(t, table, DPRankSource("p1", 1), MediumGPU, -1, 0)
	assert.Equal(t, map[string]int{"p1": 100}, matchRanks(table, 1), "rank 0 still holds the block")

	removeTierBlock(t, table, "p1", MediumGPU, -1, 0)
	assert.Empty(t, matchRanks(table, 1))
}

// A pod scores its best rank: the one holding the longest prefix.
func TestDPRanksPodScoresBestRank(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	storeTierBlock(t, table, "p1", MediumGPU, -1, 0)
	rank2 := DPRankSource("p1", 2)
	storeTierBlock(t, table, rank2, MediumGPU, -1, 0)
	storeTierBlock(t, table, rank2, MediumGPU, -1, 1)
	assert.Equal(t, map[string]int{"p1": 100}, matchRanks(table, 2))
}

// RemovePrefix of a pod drops every rank of it, and no other pod.
func TestRemovePrefixDropsAllRanks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	storeTierBlock(t, table, DPRankSource("p1", 1), MediumGPU, -1, 0)
	storeTierBlock(t, table, "p2", MediumGPU, -1, 0)
	require.NoError(t, table.RemovePrefix(tierTestModel, -1, "p1"))
	assert.Equal(t, map[string]int{"p2": 100}, matchRanks(table, 1))
}

// RemoveSource of a rank drops that rank alone: neither the pod's other ranks
// nor another pod.
func TestRemoveSourceDropsOneRank(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	rank1 := DPRankSource("p1", 1)
	storeTierBlock(t, table, rank1, MediumGPU, -1, 0)
	storeTierBlock(t, table, "p2", MediumGPU, -1, 0)
	require.NoError(t, table.RemoveSource(tierTestModel, -1, rank1))
	assert.Equal(t, map[string]int{"p2": 100}, matchRanks(table, 1))

	// Rank 0's source is the pod key, and clears rank 0 alone.
	storeTierBlock(t, table, "p1", MediumGPU, -1, 0)
	storeTierBlock(t, table, rank1, MediumGPU, -1, 0)
	storeTierBlock(t, table, rank1, MediumGPU, -1, 1)
	require.NoError(t, table.RemoveSource(tierTestModel, -1, "p1"))
	assert.Equal(t, map[string]int{"p1": 100, "p2": 50}, matchRanks(table, 2), "rank 1 keeps both blocks")

	require.NoError(t, table.RemoveSource(tierTestModel, -1, rank1))
	assert.Equal(t, map[string]int{"p2": 50}, matchRanks(table, 2))
}

// A replay that starts after a block's parent was stored, as after a gateway
// restart, cannot index the block; the skipped blocks are counted per model.
func TestProcessBlockStoredCountsUnknownParentBlocks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	model := "skipped-blocks-model"
	counter := blocksSkippedUnknownParent.WithLabelValues(model)
	before := testutil.ToFloat64(counter)

	block := make([]byte, 64)
	known := int64(1)
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{1}, Tokens: [][]byte{block},
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before, testutil.ToFloat64(counter), "a block chained from a known parent is not counted")

	unknown := int64(99)
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{2, 3}, Tokens: [][]byte{block, block}, ParentBlockHash: &unknown,
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before+2, testutil.ToFloat64(counter), "both blocks under the unknown parent are counted")

	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{4}, Tokens: [][]byte{block}, ParentBlockHash: &known,
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before+2, testutil.ToFloat64(counter))
}

func TestAddPrefixWithMediumUpdatesExistingAtCapacity(t *testing.T) {
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           4,
		maxPrefixesPerContext: 1,
		blockSize:             16,
		evictionInterval:      time.Hour,
		evictionDuration:      20 * time.Minute,
		stopCh:                make(chan struct{}),
		blockIndex:            make(map[int64][]ModelContext),
	}

	tokens := makeTokens(32) // 2 blocks: hashes[0] fills the cap, hashes[1] exceeds it
	hashes := table.GetPrefixHashes(tokens)
	require.Len(t, hashes, 2)

	require.NoError(t, table.AddPrefixWithMedium(testModelName, -1, "pod1", MediumCPU, hashes[:1]))

	ctxData, ok := table.contextMap.Load(ModelContext{ModelName: testModelName, LoraID: -1})
	require.True(t, ok)
	store := ctxData.(*ContextData).prefixStore

	staleTime := time.Now().Add(-10 * time.Minute).Unix()
	store.prefixMap[hashes[0]]["pod1"].LastAccessTime.Store(staleTime)

	// Context is at maxPrefixesPerContext (1): adding another pod and refreshing
	// an existing pod on hashes[0] must succeed while new hash hashes[1] is dropped.
	require.NoError(t, table.AddPrefix(testModelName, -1, "pod2", hashes))
	require.NoError(t, table.AddPrefix(testModelName, -1, "pod1", hashes[:1]))

	assert.Greater(t, store.prefixMap[hashes[0]]["pod1"].LastAccessTime.Load(), staleTime)
	assert.Equal(t, int64(1), store.totalPrefixes)
	assert.Len(t, store.prefixMap, 1)
	assert.NotContains(t, store.prefixMap, hashes[1])

	readyPods := map[string]struct{}{"pod1": {}, "pod2": {}}
	matched, _ := table.MatchPrefix(testModelName, -1, tokens, readyPods)
	assert.Equal(t, map[string]int{"pod1": 50, "pod2": 50}, matched)

	// A missing prefix earlier in the batch must not skip updating an existing
	// prefix that appears later while at capacity.
	require.NoError(t, table.AddPrefix(testModelName, -1, "pod3", []uint64{hashes[1], hashes[0]}))
	assert.Equal(t, int64(1), store.totalPrefixes)
	assert.Contains(t, store.prefixMap[hashes[0]], "pod3")
	assert.NotContains(t, store.prefixMap, hashes[1])
}

// recordRouted records blocks for pod as routing does for a request with salt.
func recordRouted(t *testing.T, table *SyncPrefixHashTable, pod, salt string, blocks ...[]byte) {
	t.Helper()
	tokens := bytes.Join(blocks, nil)
	_, hashes := table.MatchPrefixWithCacheSalt(extraKeysModel, -1, salt, tokens, nil)
	require.NoError(t, table.AddRoutedPrefix(extraKeysModel, -1, pod, salt, tokens, hashes))
}

func removeBlocks(t *testing.T, table *SyncPrefixHashTable, pod string, hashes ...int64) {
	t.Helper()
	require.NoError(t, table.ProcessBlockRemoved(BlockRemoved{
		BlockHashes: hashes, ModelName: extraKeysModel, LoraID: -1, SourcePod: pod, Medium: MediumGPU, GroupIdx: -1,
	}))
}

// Routing records a request's tokens and salt, but not the images or prompt
// embeds the engine keys blocks by. Removing a block must still clear that record.
func TestBlockRemovedDropsRoutedRecords(t *testing.T) {
	b0, b1 := tierTestBlock(1), tierTestBlock(2)
	for _, tt := range []struct {
		name, salt    string
		first, second []interface{}
	}{
		{"image in the first block", "", []interface{}{image("img")}, nil},
		{"image in a later block", "", nil, []interface{}{image("img")}},
		{"prompt embeds", "", []interface{}{[]byte{1}}, []interface{}{[]byte{2}}},
		{"bare image identifier in vLLM 0.17", "", []interface{}{"img"}, nil},
		{"salt and a later image", "tenant-a", []interface{}{"tenant-a"}, []interface{}{image("img")}},
		{"salt the engine does not publish", "tenant-a", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			recordRouted(t, table, "ns/pod-a", tt.salt, b0, b1)
			// Two events, as chunked prefill sends, so the second chains by parent.
			storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, [][]byte{b0}, [][]interface{}{tt.first})
			parent := int64(100)
			storeKeyed(t, table, "ns/pod-a", []int64{101}, &parent, [][]byte{b1}, [][]interface{}{tt.second})
			require.Equal(t, 100, scoreSalted(table, -1, tt.salt, "ns/pod-a", b0, b1))

			removeBlocks(t, table, "ns/pod-a", 101)
			assert.Equal(t, 50, scoreSalted(table, -1, tt.salt, "ns/pod-a", b0, b1))
			removeBlocks(t, table, "ns/pod-a", 100)
			assert.Equal(t, 0, scoreSalted(table, -1, tt.salt, "ns/pod-a", b0, b1))
		})
	}
}

// Blocks the engine reports stay until their own removal, whatever other block
// with the same tokens the pod evicts.
func TestBlockRemovedKeepsReportedBlocks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := tierTestBlock(1)

	storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, [][]byte{block}, nil)
	storeKeyed(t, table, "ns/pod-a", []int64{101}, nil, [][]byte{block}, [][]interface{}{{"tenant-a"}})
	storeKeyed(t, table, "ns/pod-a", []int64{102}, nil, [][]byte{block}, [][]interface{}{{"tenant-b"}})
	storeKeyed(t, table, "ns/pod-a", []int64{103}, nil, [][]byte{block}, [][]interface{}{{image("img")}})
	for _, salt := range []string{"", "tenant-a", "tenant-b"} {
		recordRouted(t, table, "ns/pod-a", salt, block)
	}

	removeBlocks(t, table, "ns/pod-a", 101, 103)

	assert.Equal(t, 0, scoreSalted(table, -1, "tenant-a", "ns/pod-a", block))
	assert.Equal(t, 100, scoreSalted(table, -1, "tenant-b", "ns/pod-a", block))
	assert.Equal(t, 100, scoreSalted(table, -1, "", "ns/pod-a", block))
}

func TestBlockRemovedKeepsOtherPodsRoutedRecords(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := tierTestBlock(1)
	keys := [][]interface{}{{image("img")}}
	for _, pod := range []string{"ns/pod-a", "ns/pod-b"} {
		recordRouted(t, table, pod, "", block)
		storeKeyed(t, table, pod, []int64{100}, nil, [][]byte{block}, keys)
	}

	removeBlocks(t, table, "ns/pod-a", 100)

	assert.Equal(t, 0, scoreSalted(table, -1, "", "ns/pod-a", block))
	assert.Equal(t, 100, scoreSalted(table, -1, "", "ns/pod-b", block))
}

// The links from tokens to salted records go with the records.
func TestExpiryDropsSaltedRecordLinks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	recordRouted(t, table, "ns/pod-a", "tenant-a", tierTestBlock(1))

	key := ModelContext{ModelName: extraKeysModel, LoraID: -1}
	value, ok := table.contextMap.Load(key)
	require.True(t, ok)
	contextData := value.(*ContextData)
	require.Len(t, contextData.prefixStore.salted, 1)

	table.evictExpiredPodsInBatch([]evictionContext{{ctx: key, data: contextData}}, time.Now().Add(time.Minute).Unix())

	assert.Empty(t, contextData.prefixStore.prefixMap)
	assert.Empty(t, contextData.prefixStore.salted)
}
