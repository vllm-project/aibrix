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

package syncprefixcacheindexer

import "testing"

var extraKeysTestBlock = []byte{0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4}

func storeOneBlock(t *testing.T, table *SyncPrefixHashTable, pod string, hash int64, loraName string, extra [][]interface{}) {
	t.Helper()
	err := table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{hash},
		Tokens:      [][]byte{extraKeysTestBlock},
		ModelName:   "m",
		LoraID:      -1,
		LoraName:    loraName,
		GroupIdx:    -1,
		SourcePod:   pod,
		ExtraKeys:   extra,
	})
	if err != nil {
		t.Fatalf("ProcessBlockStored: %v", err)
	}
}

// vLLM folds a block's multimodal items and the request's cache_salt into its
// hash. A request with another image (or another salt) renders to the same
// tokens, which is all the gateway hashes, but cannot reuse that block.
func TestExtraKeysBlocksDoNotMatchByTokensAlone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extra     [][]interface{}
		wantMatch bool
	}{
		{name: "no extra keys", wantMatch: true},
		{name: "nil per block", extra: [][]interface{}{nil}, wantMatch: true},
		{name: "image item", extra: [][]interface{}{{[]interface{}{"img-sha-a", int64(0)}}}},
		{name: "prompt embeds", extra: [][]interface{}{{[]byte{0xde, 0xad}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			storeOneBlock(t, table, "ns/pod-a", 101, "", tc.extra)

			matches, _ := table.MatchPrefix("m", -1, extraKeysTestBlock, map[string]struct{}{"ns/pod-a": {}})
			if got := matches["ns/pod-a"] > 0; got != tc.wantMatch {
				t.Fatalf("pod-a matched=%v (%v), want %v", got, matches, tc.wantMatch)
			}
		})
	}
}

// vLLM names a request's cache_salt in the first block's extra keys. The index
// keeps such blocks under the salted context (CacheSaltedLoraID), the same one
// the gateway forms from a request's cache_salt, so only requests with that
// salt match them.
func TestExtraKeysCacheSaltScopesContext(t *testing.T) {
	pods := map[string]struct{}{"ns/pod-a": {}}
	for _, tc := range []struct {
		name     string
		loraName string
		extra    [][]interface{}
	}{
		{name: "salt only", extra: [][]interface{}{{"tenant-a"}}},
		{name: "adapter and salt", loraName: "adapter-1", extra: [][]interface{}{{"adapter-1", "tenant-a"}}},
		{name: "salt equal to the adapter name", loraName: "tenant-a", extra: [][]interface{}{{"tenant-a", "tenant-a"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			storeOneBlock(t, table, "ns/pod-a", 101, tc.loraName, tc.extra)

			base := LoraIDFromName(tc.loraName)
			match := func(loraID int64) int {
				matches, _ := table.MatchPrefix("m", loraID, extraKeysTestBlock, pods)
				return matches["ns/pod-a"]
			}
			if got := match(CacheSaltedLoraID(base, "tenant-a")); got != 100 {
				t.Fatalf("same-salt request scored %d, want 100", got)
			}
			if got := match(CacheSaltedLoraID(base, "tenant-b")); got != 0 {
				t.Fatalf("other-salt request scored %d, want 0", got)
			}
			if got := match(base); got != 0 {
				t.Fatalf("unsalted request scored %d, want 0", got)
			}
		})
	}
}

// vLLM sends the salt only with a request's first block. Blocks it stores
// later for the same request chain from a salted block, so they belong to the
// salted context too and extend the same-salt match.
func TestExtraKeysCacheSaltInheritedThroughParent(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	second := []byte{0, 0, 0, 5, 0, 0, 0, 6, 0, 0, 0, 7, 0, 0, 0, 8}
	storeOneBlock(t, table, "ns/pod-a", 101, "", [][]interface{}{{"tenant-a"}})
	parent := int64(101)
	if err := table.ProcessBlockStored(BlockStored{
		BlockHashes:     []int64{102},
		ParentBlockHash: &parent,
		Tokens:          [][]byte{second},
		ModelName:       "m",
		LoraID:          -1,
		GroupIdx:        -1,
		SourcePod:       "ns/pod-a",
	}); err != nil {
		t.Fatalf("ProcessBlockStored: %v", err)
	}

	prompt := append(append([]byte{}, extraKeysTestBlock...), second...)
	pods := map[string]struct{}{"ns/pod-a": {}}
	matches, _ := table.MatchPrefix("m", CacheSaltedLoraID(-1, "tenant-a"), prompt, pods)
	if matches["ns/pod-a"] != 100 {
		t.Fatalf("same-salt request over both blocks: %v, want 100", matches)
	}
	matches, _ = table.MatchPrefix("m", -1, prompt, pods)
	if matches["ns/pod-a"] != 0 {
		t.Fatalf("unsalted request matched salted blocks: %v", matches)
	}

	// Removing the child finds it in the salted context it was stored under.
	if err := table.ProcessBlockRemoved(BlockRemoved{BlockHashes: []int64{102}, ModelName: "m", SourcePod: "ns/pod-a"}); err != nil {
		t.Fatalf("ProcessBlockRemoved: %v", err)
	}
	matches, _ = table.MatchPrefix("m", CacheSaltedLoraID(-1, "tenant-a"), prompt, pods)
	if matches["ns/pod-a"] != 50 {
		t.Fatalf("after removing the second block: %v, want 50", matches)
	}
}

// An image in a salted first block still keeps the block apart from the same
// tokens with another image, under the same salt.
func TestExtraKeysCacheSaltWithImageStaysImageScoped(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	storeOneBlock(t, table, "ns/pod-a", 101, "", [][]interface{}{{[]interface{}{"img-a", int64(0)}, "tenant-a"}})

	matches, _ := table.MatchPrefix("m", CacheSaltedLoraID(-1, "tenant-a"), extraKeysTestBlock, map[string]struct{}{"ns/pod-a": {}})
	if matches["ns/pod-a"] != 0 {
		t.Fatalf("image block matched by tokens alone: %v", matches)
	}
	storeOneBlock(t, table, "ns/pod-b", 102, "", [][]interface{}{{[]interface{}{"img-b", int64(0)}, "tenant-a"}})
	value, ok := table.contextMap.Load(ModelContext{ModelName: "m", LoraID: CacheSaltedLoraID(-1, "tenant-a")})
	if !ok {
		t.Fatal("salted context not created")
	}
	mapping := value.(*ContextData).hashMapping.engineToAibrix
	if mapping[101] == mapping[102] {
		t.Fatalf("blocks for different images share index entry %d", mapping[101])
	}
}

// Two pods that cached the same placeholder tokens for two different images
// must keep separate entries, so removing one pod's block leaves the other's.
func TestExtraKeysKeepDifferentImagesApart(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	storeOneBlock(t, table, "ns/pod-a", 101, "", [][]interface{}{{[]interface{}{"img-a", int64(0)}}})
	storeOneBlock(t, table, "ns/pod-b", 102, "", [][]interface{}{{[]interface{}{"img-b", int64(0)}}})

	value, ok := table.contextMap.Load(ModelContext{ModelName: "m", LoraID: -1})
	if !ok {
		t.Fatal("context not created")
	}
	ctx := value.(*ContextData)
	ha := ctx.hashMapping.engineToAibrix[101]
	hb := ctx.hashMapping.engineToAibrix[102]
	if ha == hb {
		t.Fatalf("blocks for different images share index entry %d", ha)
	}
}

// The adapter name is part of every adapter block's extra keys, but the index
// already keys adapter blocks by that name, so adapter requests still match.
func TestExtraKeysLoRANameStillMatchesAdapterRequests(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()
	storeOneBlock(t, table, "ns/pod-a", 201, "adapter-1", [][]interface{}{{"adapter-1"}})

	matches, _ := table.MatchPrefix("m", LoraIDFromName("adapter-1"), extraKeysTestBlock, map[string]struct{}{"ns/pod-a": {}})
	if matches["ns/pod-a"] == 0 {
		t.Fatalf("adapter request did not match the adapter's block: %v", matches)
	}
}
