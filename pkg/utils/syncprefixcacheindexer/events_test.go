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

package syncprefixcacheindexer

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const extraKeysModel = "m"

// image is the extra key vLLM publishes for a block holding an image: the
// image's identifier and its offset in the block.
func image(id string) []interface{} {
	return []interface{}{id, int8(0)}
}

func storeKeyed(t *testing.T, table *SyncPrefixHashTable, pod string, hashes []int64, parent *int64,
	blocks [][]byte, extraKeys [][]interface{}) {
	t.Helper()
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: hashes, ParentBlockHash: parent, Tokens: blocks, ExtraKeys: extraKeys,
		ModelName: extraKeysModel, LoraID: -1, SourcePod: pod, GroupIdx: -1,
	}))
}

func scoreSalted(table *SyncPrefixHashTable, loraID int64, salt, pod string, blocks ...[]byte) int {
	ready := map[string]struct{}{pod: {}}
	matches, _ := table.MatchPrefixWithCacheSalt(extraKeysModel, loraID, salt, bytes.Join(blocks, nil), ready)
	return matches[pod]
}

// Adapter names already scope the index. Only the remaining keys affect matching.
func TestExtraKeysBlocksDoNotMatchByTokensAlone(t *testing.T) {
	block := tierTestBlock(1)
	for _, tt := range []struct {
		name, adapter string
		keys          [][]interface{}
		plain, salted int
	}{
		{"no extra keys", "", nil, 100, 0},
		{"nil entry", "", [][]interface{}{nil}, 100, 0},
		{"empty entry", "", [][]interface{}{{}}, 100, 0},
		{"adapter name", "adapter", [][]interface{}{{"adapter"}}, 100, 0},
		{"image", "", [][]interface{}{{image("img-a")}}, 0, 0},
		{"cache_salt", "", [][]interface{}{{"tenant-a"}}, 0, 100},
		{"prompt embeds", "", [][]interface{}{{[]byte{1, 2, 3}}}, 0, 0},
		{"adapter and image", "adapter", [][]interface{}{{"adapter", image("img-a")}}, 0, 0},
		{"salt named like an adapter", "", [][]interface{}{{"adapter"}}, 0, 0},
		{"adapter and salt", "adapter", [][]interface{}{{"adapter", "tenant-a"}}, 0, 100},
		{"image and salt", "", [][]interface{}{{image("img-a"), "tenant-a"}}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			loraID := int64(-1)
			if tt.adapter != "" {
				loraID = LoraIDFromName(tt.adapter)
			}
			require.NoError(t, table.ProcessBlockStored(BlockStored{
				BlockHashes: []int64{100}, Tokens: [][]byte{block}, ExtraKeys: tt.keys,
				ModelName: extraKeysModel, LoraID: -1, LoraName: tt.adapter, SourcePod: "ns/pod-a", GroupIdx: -1,
			}))
			assert.Equal(t, tt.plain, scoreSalted(table, loraID, "", "ns/pod-a", block))
			assert.Equal(t, tt.salted, scoreSalted(table, loraID, "tenant-a", "ns/pod-a", block))
			assert.Zero(t, scoreSalted(table, loraID, "tenant-b", "ns/pod-a", block))
		})
	}
}

// Different images that expand to the same tokens get different index entries;
// the same image stored by two pods shares one.
func TestExtraKeysKeepDifferentImagesApart(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := [][]byte{tierTestBlock(1)}

	storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, block, [][]interface{}{{image("img-a")}})
	storeKeyed(t, table, "ns/pod-b", []int64{101}, nil, block, [][]interface{}{{image("img-b")}})
	storeKeyed(t, table, "ns/pod-c", []int64{100}, nil, block, [][]interface{}{{image("img-a")}})

	value, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: -1})
	require.True(t, ok)
	contextData := value.(*ContextData)
	contextData.mappingMu.RLock()
	defer contextData.mappingMu.RUnlock()
	contextData.prefixMu.RLock()
	defer contextData.prefixMu.RUnlock()

	assert.Len(t, contextData.prefixStore.prefixMap, 2)
	assert.NotEqual(t, contextData.hashMapping.engineToAibrix[100], contextData.hashMapping.engineToAibrix[101])
	assert.Len(t, contextData.prefixStore.prefixMap[contextData.hashMapping.engineToAibrix[100]], 2)
	assert.Len(t, contextData.prefixStore.prefixMap[contextData.hashMapping.engineToAibrix[101]], 1)
}

// Text before the first keyed block still matches. Omitted trailing keys are empty.
func TestExtraKeysChainToLaterBlocks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	text, picture, answer := tierTestBlock(1), tierTestBlock(2), tierTestBlock(3)
	storeKeyed(t, table, "ns/pod-a", []int64{100, 101, 102}, nil, [][]byte{text, picture, answer},
		[][]interface{}{nil, {image("img-a")}})
	assert.Equal(t, 33, scoreSalted(table, -1, "", "ns/pod-a", text, picture, answer))
	assert.Equal(t, 100, scoreSalted(table, -1, "", "ns/pod-a", text))
}

func TestExtraKeysBinaryIsNotStringSalt(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1 := tierTestBlock(1), tierTestBlock(2)
	blocks := [][]byte{b0, b1}
	// JSON encodes both keys as "AQID". The distinction must survive chaining.
	storeKeyed(t, table, "ns/embed", []int64{100, 101}, nil, blocks, [][]interface{}{{[]byte{1, 2, 3}}})
	storeKeyed(t, table, "ns/salt", []int64{200, 201}, nil, blocks, [][]interface{}{{"AQID"}})
	assert.Equal(t, 0, scoreSalted(table, -1, "AQID", "ns/embed", b0, b1))
	assert.Equal(t, 100, scoreSalted(table, -1, "AQID", "ns/salt", b0, b1))
}

// Encoding must fail before the event creates a context or changes its block size.
func TestInvalidExtraKeys(t *testing.T) {
	block := makeTokens(defaultPrefixCacheBlockSize)
	for _, bad := range []int{0, 1} {
		table := NewSyncPrefixHashTable()
		t.Cleanup(table.Close)
		event := BlockStored{
			BlockHashes: []int64{200, 201}, Tokens: [][]byte{block[:8], block[8:]},
			ExtraKeys: make([][]interface{}, 2), ModelName: extraKeysModel, LoraID: -1,
			SourcePod: "ns/pod-a", GroupIdx: -1,
		}
		event.ExtraKeys[bad] = []interface{}{make(chan int)}
		require.Error(t, table.ProcessBlockStored(event), "invalid key at block %d", bad)
		_, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: -1})
		assert.False(t, ok)
		table.blockIndexMu.RLock()
		assert.Empty(t, table.blockIndex)
		table.blockIndexMu.RUnlock()

		storeKeyed(t, table, event.SourcePod, []int64{100}, nil, [][]byte{block}, nil)
		require.Error(t, table.ProcessBlockStored(event))
		assert.Equal(t, 100, scoreSalted(table, -1, "", event.SourcePod, block))
	}
}

// vLLM keys a prompt's first block by its cache_salt, and later blocks chain
// from it. A request with the same salt matches them and nothing else does;
// unsalted blocks are not found by a salted request either.
func TestMatchPrefixWithCacheSalt(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1, b2 := tierTestBlock(1), tierTestBlock(2), tierTestBlock(3)

	// pod-a stores a salted prompt in two events, as chunked prefill does: only
	// the first block's keys name the salt.
	storeKeyed(t, table, "ns/pod-a", []int64{100, 101}, nil, [][]byte{b0, b1}, [][]interface{}{{"tenant-a"}, nil})
	parent := int64(101)
	storeKeyed(t, table, "ns/pod-a", []int64{102}, &parent, [][]byte{b2}, nil)
	storeKeyed(t, table, "ns/pod-b", []int64{200, 201, 202}, nil, [][]byte{b0, b1, b2}, nil)

	tokens := bytes.Join([][]byte{b0, b1, b2}, nil)
	ready := map[string]struct{}{"ns/pod-a": {}, "ns/pod-b": {}}
	scores := func(salt string) map[string]int {
		matches, _ := table.MatchPrefixWithCacheSalt(extraKeysModel, -1, salt, tokens, ready)
		return matches
	}
	assert.Equal(t, map[string]int{"ns/pod-a": 100}, scores("tenant-a"))
	assert.Empty(t, scores("tenant-b"))
	plain, _ := table.MatchPrefix(extraKeysModel, -1, tokens, ready)
	assert.Equal(t, map[string]int{"ns/pod-b": 100}, plain)
	assert.Equal(t, plain, scores(""))
}

// The hashes a salted request records for the pod it routed to are the ones the
// engine's events later produce, so the events add no second entry.
func TestCacheSaltedRequestHashesMatchEvents(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1 := tierTestBlock(1), tierTestBlock(2)
	tokens := bytes.Join([][]byte{b0, b1}, nil)

	_, requestHashes := table.MatchPrefixWithCacheSalt(extraKeysModel, -1, "tenant-a", tokens, nil)
	_, unsaltedHashes := table.MatchPrefix(extraKeysModel, -1, tokens, nil)
	require.Len(t, requestHashes, 2)
	assert.NotEqual(t, unsaltedHashes[0], requestHashes[0])
	assert.NotEqual(t, unsaltedHashes[1], requestHashes[1], "later blocks chain from the salted first block")

	require.NoError(t, table.AddPrefix(extraKeysModel, -1, "ns/pod-a", requestHashes))
	storeKeyed(t, table, "ns/pod-a", []int64{100, 101}, nil, [][]byte{b0, b1}, [][]interface{}{{"tenant-a"}, nil})

	value, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: -1})
	require.True(t, ok)
	contextData := value.(*ContextData)
	contextData.prefixMu.RLock()
	defer contextData.prefixMu.RUnlock()
	assert.Len(t, contextData.prefixStore.prefixMap, 2)
}
