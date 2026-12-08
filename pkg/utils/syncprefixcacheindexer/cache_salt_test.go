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
