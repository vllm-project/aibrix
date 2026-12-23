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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const extraKeysModel = "m"

// extraKeysBlock returns a 4-token block; blocks with equal n hold equal tokens.
func extraKeysBlock(n byte) []byte {
	return []byte{0, 0, 0, n, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4}
}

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

func score(table *SyncPrefixHashTable, loraID int64, pod string, blocks ...[]byte) int {
	var tokens []byte
	for _, b := range blocks {
		tokens = append(tokens, b...)
	}
	matches, _ := table.MatchPrefix(extraKeysModel, loraID, tokens, map[string]struct{}{pod: {}})
	return matches[pod]
}

// A block vLLM keyed by an image, a cache_salt or prompt embeds is not found by
// a lookup that has only the tokens. The adapter name is the exception: the
// index already keeps adapter blocks in their own context.
func TestExtraKeysBlocksDoNotMatchByTokensAlone(t *testing.T) {
	adapterID := LoraIDFromName("adapter")
	tests := []struct {
		name      string
		loraName  string
		extraKeys [][]interface{}
		want      int
	}{
		{"no extra keys", "", nil, 100},
		{"nil entry", "", [][]interface{}{nil}, 100},
		{"empty entry", "", [][]interface{}{{}}, 100},
		{"adapter name", "adapter", [][]interface{}{{"adapter"}}, 100},
		{"image", "", [][]interface{}{{image("img-a")}}, 0},
		{"cache_salt", "", [][]interface{}{{"tenant-a"}}, 0},
		{"prompt embeds", "", [][]interface{}{{[]byte{1, 2, 3}}}, 0},
		{"adapter name and image", "adapter", [][]interface{}{{"adapter", image("img-a")}}, 0},
		{"cache_salt spelled like an adapter", "", [][]interface{}{{"adapter"}}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			loraID := int64(-1)
			if tt.loraName != "" {
				loraID = adapterID
			}
			require.NoError(t, table.ProcessBlockStored(BlockStored{
				BlockHashes: []int64{100}, Tokens: [][]byte{extraKeysBlock(1)}, ExtraKeys: tt.extraKeys,
				ModelName: extraKeysModel, LoraID: -1, LoraName: tt.loraName, SourcePod: "ns/pod-a", GroupIdx: -1,
			}))
			assert.Equal(t, tt.want, score(table, loraID, "ns/pod-a", extraKeysBlock(1)))
		})
	}
}

// Different images that expand to the same tokens get different index entries;
// the same image stored by two pods shares one.
func TestExtraKeysKeepDifferentImagesApart(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := [][]byte{extraKeysBlock(1)}

	storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, block, [][]interface{}{{image("img-a")}})
	storeKeyed(t, table, "ns/pod-b", []int64{101}, nil, block, [][]interface{}{{image("img-b")}})
	storeKeyed(t, table, "ns/pod-c", []int64{100}, nil, block, [][]interface{}{{image("img-a")}})

	value, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: -1})
	require.True(t, ok)
	contextData := value.(*ContextData)
	contextData.prefixMu.RLock()
	defer contextData.prefixMu.RUnlock()
	contextData.mappingMu.RLock()
	defer contextData.mappingMu.RUnlock()

	assert.Len(t, contextData.prefixStore.prefixMap, 2)
	assert.NotEqual(t, contextData.hashMapping.engineToAibrix[100], contextData.hashMapping.engineToAibrix[101])
	assert.Len(t, contextData.prefixStore.prefixMap[contextData.hashMapping.engineToAibrix[100]], 2)
	assert.Len(t, contextData.prefixStore.prefixMap[contextData.hashMapping.engineToAibrix[101]], 1)
}

// Blocks after a keyed block chain from it, as in the engine, so a tokens-only
// request matches only the blocks before the first keyed one.
func TestExtraKeysChainToLaterBlocks(t *testing.T) {
	text, imageBlock, answer := extraKeysBlock(1), extraKeysBlock(2), extraKeysBlock(3)

	t.Run("text before the image still matches", func(t *testing.T) {
		table := NewSyncPrefixHashTable()
		defer table.Close()
		storeKeyed(t, table, "ns/pod-a", []int64{100, 101, 102}, nil, [][]byte{text, imageBlock, answer},
			[][]interface{}{nil, {image("img-a")}}) // shorter than BlockHashes: the rest has none

		assert.Equal(t, 33, score(table, -1, "ns/pod-a", text, imageBlock, answer))
		assert.Equal(t, 100, score(table, -1, "ns/pod-a", text))
	})

	t.Run("a later event continues the keyed chain", func(t *testing.T) {
		table := NewSyncPrefixHashTable()
		defer table.Close()
		storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, [][]byte{imageBlock}, [][]interface{}{{"tenant-a"}})
		parent := int64(100)
		storeKeyed(t, table, "ns/pod-a", []int64{101}, &parent, [][]byte{answer}, nil)
		storeKeyed(t, table, "ns/pod-b", []int64{200, 201}, nil, [][]byte{imageBlock, answer}, nil)

		assert.Equal(t, 0, score(table, -1, "ns/pod-a", imageBlock, answer))
		assert.Equal(t, 100, score(table, -1, "ns/pod-b", imageBlock, answer))
	})
}

// SGLang names its cache_salt on the event and sends no extra_keys: it keeps
// indexing under the salted context, with the same hashes as before.
func TestExtraKeysAbsentForSGLangEvents(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := extraKeysBlock(1)

	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{100}, Tokens: [][]byte{block}, ModelName: extraKeysModel, LoraID: -1,
		CacheSalt: "tenant-a", SourcePod: "ns/pod-a", GroupIdx: -1,
	}))

	assert.Equal(t, 100, score(table, CacheSaltedLoraID(-1, "tenant-a"), "ns/pod-a", block))
	assert.Equal(t, 0, score(table, -1, "ns/pod-a", block), "another salt's context stays apart")
	value, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: CacheSaltedLoraID(-1, "tenant-a")})
	require.True(t, ok)
	contextData := value.(*ContextData)
	assert.Equal(t, table.GetPrefixHashes(block), []uint64{contextData.hashMapping.engineToAibrix[100]})
}

func TestExtraKeysBinaryIsNotStringSalt(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1 := extraKeysBlock(1), extraKeysBlock(2)
	blocks := [][]byte{b0, b1}
	// JSON encodes both keys as "AQID". The distinction must survive chaining.
	storeKeyed(t, table, "ns/embed", []int64{100, 101}, nil, blocks, [][]interface{}{{[]byte{1, 2, 3}}})
	storeKeyed(t, table, "ns/salt", []int64{200, 201}, nil, blocks, [][]interface{}{{"AQID"}})
	assert.Equal(t, 0, scoreSalted(table, -1, "AQID", "ns/embed", b0, b1))
	assert.Equal(t, 100, scoreSalted(table, -1, "AQID", "ns/salt", b0, b1))
}

func TestInvalidExtraKeysPreserveBlockSize(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := extraKeysBlock(1)
	storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, [][]byte{block}, nil)
	require.Equal(t, 100, score(table, -1, "ns/pod-a", block))

	err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{200, 201}, Tokens: [][]byte{block[:8], block[8:]},
		ExtraKeys: [][]interface{}{nil, {make(chan int)}},
		ModelName: extraKeysModel, LoraID: -1, SourcePod: "ns/pod-a", GroupIdx: -1,
	})
	require.Error(t, err)
	assert.Equal(t, 100, score(table, -1, "ns/pod-a", block))
}

// A key that cannot be encoded fails the event and indexes nothing, rather than
// indexing the block as if it had none.
func TestExtraKeysUnencodableKeyFailsEvent(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{100}, Tokens: [][]byte{extraKeysBlock(1)}, ExtraKeys: [][]interface{}{{make(chan int)}},
		ModelName: extraKeysModel, LoraID: -1, SourcePod: "ns/pod-a", GroupIdx: -1,
	})

	require.Error(t, err)
	assert.Equal(t, 0, score(table, -1, "ns/pod-a", extraKeysBlock(1)))
}

// A key that cannot be encoded in a later block fails the whole event before
// anything is indexed, so the blocks before it are not left half-applied.
func TestExtraKeysUnencodableLaterKeyIndexesNothing(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1 := extraKeysBlock(1), extraKeysBlock(2)

	err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{100, 101}, Tokens: [][]byte{b0, b1},
		ExtraKeys: [][]interface{}{nil, {make(chan int)}},
		ModelName: extraKeysModel, LoraID: -1, SourcePod: "ns/pod-a", GroupIdx: -1,
	})

	require.Error(t, err)
	assert.Equal(t, 0, score(table, -1, "ns/pod-a", b0))
	_, ok := table.contextMap.Load(ModelContext{ModelName: extraKeysModel, LoraID: -1})
	assert.False(t, ok)
	table.blockIndexMu.RLock()
	defer table.blockIndexMu.RUnlock()
	assert.Empty(t, table.blockIndex)
}

func scoreSalted(table *SyncPrefixHashTable, loraID int64, salt, pod string, blocks ...[]byte) int {
	var tokens []byte
	for _, b := range blocks {
		tokens = append(tokens, b...)
	}
	matches, _ := table.MatchPrefixWithCacheSalt(extraKeysModel, loraID, salt, tokens, map[string]struct{}{pod: {}})
	return matches[pod]
}

// vLLM keys a prompt's first block by its cache_salt, and later blocks chain
// from it. A request with the same salt matches them and nothing else does;
// unsalted blocks are not found by a salted request either.
func TestMatchPrefixWithCacheSalt(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1, b2 := extraKeysBlock(1), extraKeysBlock(2), extraKeysBlock(3)

	// pod-a stores a salted prompt in two events, as chunked prefill does: only
	// the first block's keys name the salt.
	storeKeyed(t, table, "ns/pod-a", []int64{100, 101}, nil, [][]byte{b0, b1}, [][]interface{}{{"tenant-a"}, nil})
	parent := int64(101)
	storeKeyed(t, table, "ns/pod-a", []int64{102}, &parent, [][]byte{b2}, nil)
	storeKeyed(t, table, "ns/pod-b", []int64{200, 201, 202}, nil, [][]byte{b0, b1, b2}, nil)

	assert.Equal(t, 100, scoreSalted(table, -1, "tenant-a", "ns/pod-a", b0, b1, b2))
	assert.Equal(t, 0, scoreSalted(table, -1, "tenant-b", "ns/pod-a", b0, b1, b2))
	assert.Equal(t, 0, scoreSalted(table, -1, "", "ns/pod-a", b0, b1, b2))
	assert.Equal(t, 0, scoreSalted(table, -1, "tenant-a", "ns/pod-b", b0, b1, b2))
	assert.Equal(t, 100, scoreSalted(table, -1, "", "ns/pod-b", b0, b1, b2))
	assert.Equal(t, score(table, -1, "ns/pod-b", b0, b1, b2), scoreSalted(table, -1, "", "ns/pod-b", b0, b1, b2),
		"MatchPrefix is MatchPrefixWithCacheSalt without a salt")
}

// An adapter request with a salt matches blocks stored under both.
func TestMatchPrefixWithCacheSaltAndAdapter(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := extraKeysBlock(1)
	adapterID := LoraIDFromName("adapter")

	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{100}, Tokens: [][]byte{block}, ExtraKeys: [][]interface{}{{"adapter", "tenant-a"}},
		ModelName: extraKeysModel, LoraID: -1, LoraName: "adapter", SourcePod: "ns/pod-a", GroupIdx: -1,
	}))

	assert.Equal(t, 100, scoreSalted(table, adapterID, "tenant-a", "ns/pod-a", block))
	assert.Equal(t, 0, scoreSalted(table, adapterID, "", "ns/pod-a", block))
	assert.Equal(t, 0, scoreSalted(table, adapterID, "tenant-b", "ns/pod-a", block))
}

// A block that holds an image besides the salt cannot be reproduced from the
// request's tokens and salt, so it is not matched.
func TestMatchPrefixWithCacheSaltAndImage(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	block := extraKeysBlock(1)

	storeKeyed(t, table, "ns/pod-a", []int64{100}, nil, [][]byte{block}, [][]interface{}{{image("img-a"), "tenant-a"}})

	assert.Equal(t, 0, scoreSalted(table, -1, "tenant-a", "ns/pod-a", block))
}

// The hashes a salted request records for the pod it routed to are the ones the
// engine's events later produce, so the events add no second entry.
func TestCacheSaltedRequestHashesMatchEvents(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	b0, b1 := extraKeysBlock(1), extraKeysBlock(2)
	tokens := append(append([]byte{}, b0...), b1...)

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
