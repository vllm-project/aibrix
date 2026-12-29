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

package prefixcacheindexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPendingDeltasRequireTracking(t *testing.T) {
	table := NewPrefixHashTable()
	table.AddPrefix([]uint64{1}, "model", "pod")
	table.EnableDeltaSync()
	batch, err := table.PendingDeltas(context.Background())
	require.NoError(t, err)
	assert.Empty(t, batch.Blocks)

	table.AddPrefix([]uint64{2}, "model", "pod")
	table.EnableDeltaSync()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = table.PendingDeltas(ctx)
	require.ErrorIs(t, err, context.Canceled)
	batch, err = table.PendingDeltas(context.Background())
	require.NoError(t, err)
	require.Len(t, batch.Blocks, 1)
	assert.Equal(t, uint64(2), batch.Blocks[0].Hash)
}

func TestAckDeltasPreservesLaterChanges(t *testing.T) {
	ctx := context.Background()
	table := NewPrefixHashTable()
	table.EnableDeltaSync()
	table.now = func() time.Time { return time.Unix(0, 123) }
	table.AddPrefix([]uint64{1, 2}, "model", "pod1")
	first, err := table.PendingDeltas(ctx)
	require.NoError(t, err)

	// A new block and a new holder for an existing block arrive during push.
	table.AddPrefix([]uint64{1, 3}, "model", "pod2")
	overlap, err := table.PendingDeltas(ctx)
	require.NoError(t, err)
	require.Len(t, overlap.Blocks, 3)
	assert.ElementsMatch(t, []BlockDelta{
		{Hash: 1, ModelToPods: map[string]map[string]int64{"model": {"pod1": 123}}},
		{Hash: 2, ModelToPods: map[string]map[string]int64{"model": {"pod1": 123}}},
	}, first.Blocks)

	table.AckDeltas(first)
	pending, err := table.PendingDeltas(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []BlockDelta{
		{Hash: 1, ModelToPods: map[string]map[string]int64{"model": {"pod1": 123, "pod2": 123}}},
		{Hash: 3, ModelToPods: map[string]map[string]int64{"model": {"pod2": 123}}},
	}, pending.Blocks)
	table.AckDeltas(pending)
	empty, err := table.PendingDeltas(ctx)
	require.NoError(t, err)
	assert.Empty(t, empty.Blocks)
}

func TestPendingDeltasSkipEvictedBlocks(t *testing.T) {
	original := prefixCacheBlockNumber
	t.Cleanup(func() { prefixCacheBlockNumber = original })
	prefixCacheBlockNumber = 1
	table := NewPrefixHashTable()
	table.EnableDeltaSync()
	table.AddPrefix([]uint64{1, 2}, "model", "pod")
	batch, err := table.PendingDeltas(context.Background())
	require.NoError(t, err)
	require.Len(t, batch.Blocks, 1)
	assert.Equal(t, uint64(2), batch.Blocks[0].Hash)
	table.AckDeltas(batch)
	assert.Empty(t, table.dirtyBlocks)
}

func TestApplyRemoteMergesLatestObservationWithoutRepublishing(t *testing.T) {
	table := NewPrefixHashTable()
	table.EnableDeltaSync()
	table.ApplyRemote(BlockDelta{Hash: 1, ModelToPods: map[string]map[string]int64{
		"model": {"pod1": 100, "pod2": 200},
	}})
	table.ApplyRemote(BlockDelta{Hash: 1, ModelToPods: map[string]map[string]int64{
		"model": {"pod1": 200, "pod2": 100},
		"other": {"pod3": 300},
	}})
	block, ok := table.store.Get(1)
	require.True(t, ok)
	assert.Equal(t, map[string]map[string]time.Time{
		"model": {"pod1": time.Unix(0, 200), "pod2": time.Unix(0, 200)},
		"other": {"pod3": time.Unix(0, 300)},
	}, block.modelToPods)
	batch, err := table.PendingDeltas(context.Background())
	require.NoError(t, err)
	assert.Empty(t, batch.Blocks)
}

// TestCrossReplicaPrefixCacheLookupAfterSync verifies that a second gateway instance
// can match a prefix after receiving synced block data, as long as both use the same hash seed.
func TestCrossReplicaPrefixCacheLookupAfterSync(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	t.Cleanup(func() { prefixCacheBlockSize = originalBlockSize })
	prefixCacheBlockSize = 4

	t.Setenv(envPrefixCacheHashSeed, "42")

	gatewayA := NewPrefixHashTable()
	gatewayA.EnableDeltaSync()
	gatewayB := NewPrefixHashTable()

	tokens := []byte("prefix-cache state sync cross-replica test padding")
	model := "model1"
	readyPods := getReadyPods()

	hashes := gatewayA.GetPrefixHashes(tokens)
	gatewayA.AddPrefix(hashes, model, "p1")

	batch, err := gatewayA.PendingDeltas(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, batch.Blocks, "warm gateway should have dirty blocks to sync")
	for _, delta := range batch.Blocks {
		gatewayB.ApplyRemote(delta)
	}

	matched, _ := gatewayB.MatchPrefix(tokens, model, readyPods)
	require.Len(t, matched, 1)
	assert.Equal(t, "p1", getFirstKey(matched))
	assert.Equal(t, 100, matched["p1"])
}

// TestCrossReplicaPrefixCacheLookupRequiresSharedSeed verifies mismatched seeds break lookup
// even when block payloads are synced under the writer's hash IDs.
func TestCrossReplicaPrefixCacheLookupRequiresSharedSeed(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	t.Cleanup(func() { prefixCacheBlockSize = originalBlockSize })
	prefixCacheBlockSize = 4

	t.Setenv(envPrefixCacheHashSeed, "1")
	gatewayA := NewPrefixHashTable()
	gatewayA.EnableDeltaSync()

	tokens := []byte("prefix-cache state sync cross-replica test padding")
	model := "model1"
	readyPods := getReadyPods()

	hashes := gatewayA.GetPrefixHashes(tokens)
	gatewayA.AddPrefix(hashes, model, "p1")

	batch, err := gatewayA.PendingDeltas(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, batch.Blocks)

	t.Setenv(envPrefixCacheHashSeed, "2")
	gatewayB := NewPrefixHashTable()
	for _, delta := range batch.Blocks {
		gatewayB.ApplyRemote(delta)
	}

	matched, _ := gatewayB.MatchPrefix(tokens, model, readyPods)
	assert.Empty(t, matched, "different hash seeds must not produce cross-replica prefix hits")
}
