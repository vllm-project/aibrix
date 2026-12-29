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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSyncTable returns a table that tracks updates, on a clock the test controls. The clock starts
// on a pendingBucket boundary.
func newSyncTable(t *testing.T) (*PrefixHashTable, *time.Time) {
	t.Helper()
	clock := time.Unix(1_700_000_000, 0)
	table := NewPrefixHashTable()
	table.now = func() time.Time { return clock }
	table.EnableSync()
	return table, &clock
}

func setBlockNumber(t *testing.T, n int) {
	t.Helper()
	original := prefixCacheBlockNumber
	t.Cleanup(func() { prefixCacheBlockNumber = original })
	prefixCacheBlockNumber = n
}

func podsOf(t *testing.T, table *PrefixHashTable, hash uint64, model string) []string {
	t.Helper()
	block, _ := table.store.Get(hash)
	var pods []string
	for pod := range block.modelToPods[model] {
		pods = append(pods, pod)
	}
	return pods
}

func TestUpdatesAreTrackedOnlyWhenSyncIsEnabled(t *testing.T) {
	table := NewPrefixHashTable()
	table.AddPrefix([]uint64{1}, "model", "pod")
	assert.Empty(t, table.DrainUpdates())
	table.RestoreUpdates([]PrefixUpdate{{Model: "model", Pod: "pod", Seen: time.Now(), Hashes: []uint64{1}}})
	assert.Empty(t, table.DrainUpdates())

	table.EnableSync()
	table.AddPrefix([]uint64{2}, "model", "pod")
	table.EnableSync()
	updates := table.DrainUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []uint64{2}, updates[0].Hashes)
}

func TestDrainUpdatesGroupsByModelPodAndTime(t *testing.T) {
	table, clock := newSyncTable(t)
	start := *clock
	table.AddPrefix([]uint64{1, 2}, "m", "a")
	table.AddPrefix([]uint64{1}, "m", "b")
	table.AddPrefix([]uint64{1}, "other", "a")
	*clock = start.Add(pendingBucket - 1)
	table.AddPrefix([]uint64{1, 2, 3}, "m", "a")
	*clock = start.Add(pendingBucket)
	table.AddPrefix([]uint64{4}, "m", "a")

	assert.Equal(t, []PrefixUpdate{
		{Model: "m", Pod: "a", Seen: start, Hashes: []uint64{1, 2, 3}},
		{Model: "m", Pod: "b", Seen: start, Hashes: []uint64{1}},
		{Model: "other", Pod: "a", Seen: start, Hashes: []uint64{1}},
		{Model: "m", Pod: "a", Seen: start.Add(pendingBucket), Hashes: []uint64{4}},
	}, table.DrainUpdates())
	assert.Empty(t, table.DrainUpdates(), "drained updates are no longer pending")
}

// A hot block is published once per refresh interval by all gateways together, not on each access.
func TestHotBlockIsRefreshedOncePerInterval(t *testing.T) {
	table, clock := newSyncTable(t)
	published := 0
	for elapsed := time.Duration(0); elapsed < prefixCacheEvictionDuration; elapsed += 10 * time.Second {
		table.AddPrefix([]uint64{1}, "m", "p")
		published += len(table.DrainUpdates())
		*clock = clock.Add(10 * time.Second)
	}
	assert.Equal(t, time.Minute, refreshInterval())
	assert.Equal(t, int(prefixCacheEvictionDuration/time.Minute), published)

	*clock = clock.Add(refreshInterval())
	table.ApplyRemote(PrefixUpdate{Model: "m", Pod: "p", Seen: *clock, Hashes: []uint64{1}})
	table.AddPrefix([]uint64{1}, "m", "p")
	assert.Empty(t, table.DrainUpdates(), "a peer has just published the same access")
	table.AddPrefix([]uint64{1}, "m", "other")
	assert.Len(t, table.DrainUpdates(), 1)
}

func TestLocalEvictionKeepsPendingUpdates(t *testing.T) {
	setBlockNumber(t, 2)
	table, clock := newSyncTable(t)
	table.AddPrefix([]uint64{1, 2}, "m", "local")
	table.ApplyRemote(PrefixUpdate{Model: "m", Pod: "remote", Seen: *clock, Hashes: []uint64{3, 4, 5}})
	assert.Empty(t, podsOf(t, table, 1, "m"), "the peer's blocks evicted the local ones")

	updates := table.DrainUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []uint64{1, 2}, updates[0].Hashes)
}

// While Redis is down, pending updates stay within the limit and expired ones are not published.
func TestPendingUpdatesAreBoundedDuringAnOutage(t *testing.T) {
	setBlockNumber(t, 100)
	table, clock := newSyncTable(t)
	for i := uint64(0); i < 1000; i++ {
		table.AddPrefix([]uint64{i}, "m", "p")
		if i%50 == 0 {
			table.RestoreUpdates(table.DrainUpdates())
		}
	}
	assert.Equal(t, 100, table.pending.count)

	drained := table.DrainUpdates()
	require.Len(t, drained, 1)
	require.Len(t, drained[0].Hashes, 100)
	table.AddPrefix([]uint64{999}, "m", "p")
	assert.Equal(t, 1, table.pending.count, "a declined block is offered again on its next access")

	table.RestoreUpdates(drained)
	assert.Equal(t, 100, table.pending.count, "restoring respects the limit too")

	*clock = clock.Add(prefixCacheEvictionDuration + time.Second)
	table.AddPrefix([]uint64{2000}, "m", "p")
	table.DrainUpdates()
	assert.Zero(t, table.pending.count)
}

func TestExpiredUpdatesAreNotPublished(t *testing.T) {
	table, clock := newSyncTable(t)
	table.AddPrefix([]uint64{1}, "m", "p")
	*clock = clock.Add(prefixCacheEvictionDuration + time.Second)
	table.AddPrefix([]uint64{2}, "m", "p")
	updates := table.DrainUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []uint64{2}, updates[0].Hashes)
}

func TestApplyRemoteKeepsTheLatestAccess(t *testing.T) {
	table, clock := newSyncTable(t)
	now := *clock
	apply := func(pod string, seen time.Time) {
		table.ApplyRemote(PrefixUpdate{Model: "m", Pod: pod, Seen: seen, Hashes: []uint64{1}})
	}
	apply("a", now.Add(-time.Minute))
	apply("a", now.Add(-2*time.Minute))
	apply("ahead", now.Add(time.Hour))
	apply("expired", now.Add(-prefixCacheEvictionDuration-time.Second))

	block, ok := table.store.Get(1)
	require.True(t, ok)
	assert.Equal(t, map[string]podAccess{
		"a":     {seen: now.Add(-time.Minute).UnixNano(), published: now.Add(-time.Minute).UnixNano()},
		"ahead": {seen: now.UnixNano(), published: now.UnixNano()},
	}, block.modelToPods["m"])
	assert.Empty(t, table.DrainUpdates(), "remote updates are not published again")
}

// A pod that is gone must not come back through peers while its blocks stay hot elsewhere.
func TestDeadPodLeavesHotBlockOnEveryGateway(t *testing.T) {
	a, clockA := newSyncTable(t)
	b, clockB := newSyncTable(t)
	exchange := func() {
		fromA, fromB := a.DrainUpdates(), b.DrainUpdates()
		for _, u := range fromA {
			b.ApplyRemote(u)
		}
		for _, u := range fromB {
			a.ApplyRemote(u)
		}
	}
	a.AddPrefix([]uint64{1}, "m", "dead")
	exchange()
	for elapsed := time.Duration(0); elapsed <= 2*prefixCacheEvictionDuration; elapsed += 10 * time.Second {
		*clockA, *clockB = clockA.Add(10*time.Second), clockB.Add(10*time.Second)
		a.AddPrefix([]uint64{1}, "m", "live")
		exchange()
	}
	assert.Equal(t, []string{"live"}, podsOf(t, a, 1, "m"))
	assert.Equal(t, []string{"live"}, podsOf(t, b, 1, "m"))
}

func TestApplyRemoteRefreshesOnlyBlocksWithNews(t *testing.T) {
	setBlockNumber(t, 2)
	table, clock := newSyncTable(t)
	old := PrefixUpdate{Model: "m", Pod: "p", Seen: clock.Add(-time.Minute), Hashes: []uint64{1}}
	table.ApplyRemote(old)
	table.AddPrefix([]uint64{2}, "m", "p")
	table.ApplyRemote(old)
	table.AddPrefix([]uint64{3}, "m", "p")
	assert.Empty(t, podsOf(t, table, 1, "m"), "block 1 stayed the least recently used")
	assert.NotEmpty(t, podsOf(t, table, 2, "m"))
}

func TestApplyRemoteSpansChunks(t *testing.T) {
	table, clock := newSyncTable(t)
	hashes := make([]uint64, 2*applyChunk+1)
	for i := range hashes {
		hashes[i] = uint64(i)
	}
	table.ApplyRemote(PrefixUpdate{Model: "m", Pod: "p", Seen: *clock, Hashes: hashes})
	assert.Equal(t, len(hashes), table.Len())
}

// TestCrossReplicaPrefixCacheLookupAfterSync verifies that a second gateway instance
// can match a prefix after receiving synced block data, as long as both use the same hash seed.
func TestCrossReplicaPrefixCacheLookupAfterSync(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	t.Cleanup(func() { prefixCacheBlockSize = originalBlockSize })
	prefixCacheBlockSize = 4

	t.Setenv(envPrefixCacheHashSeed, "42")

	gatewayA := NewPrefixHashTable()
	gatewayA.EnableSync()
	gatewayB := NewPrefixHashTable()

	tokens := []byte("prefix-cache state sync cross-replica test padding")
	model := "model1"
	readyPods := getReadyPods()

	hashes := gatewayA.GetPrefixHashes(tokens)
	gatewayA.AddPrefix(hashes, model, "p1")

	updates := gatewayA.DrainUpdates()
	require.NotEmpty(t, updates, "warm gateway should have updates to sync")
	for _, u := range updates {
		gatewayB.ApplyRemote(u)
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
	gatewayA.EnableSync()

	tokens := []byte("prefix-cache state sync cross-replica test padding")
	model := "model1"
	readyPods := getReadyPods()

	hashes := gatewayA.GetPrefixHashes(tokens)
	gatewayA.AddPrefix(hashes, model, "p1")

	updates := gatewayA.DrainUpdates()
	require.NotEmpty(t, updates)

	t.Setenv(envPrefixCacheHashSeed, "2")
	gatewayB := NewPrefixHashTable()
	for _, u := range updates {
		gatewayB.ApplyRemote(u)
	}

	matched, _ := gatewayB.MatchPrefix(tokens, model, readyPods)
	assert.Empty(t, matched, "different hash seeds must not produce cross-replica prefix hits")
}

// Reusing the first block locally keeps it at the head of the writer's LRU.
// The reader must receive enough refreshes to keep matching the entire chain.
func TestSharedPrefixSurvivesTurnover(t *testing.T) {
	t.Setenv(envPrefixCacheSyncEnabled, "true")
	setBlockNumber(t, 8)
	a, now := newSyncTable(t)
	b, peerNow := newSyncTable(t)
	for i := byte(1); i <= 20; i++ {
		tokens := make([]byte, 2*BlockSize())
		tokens[len(tokens)-1] = i
		a.AddPrefix(a.GetPrefixHashes(tokens), "m", "p")
		for _, u := range a.DrainUpdates() {
			b.ApplyRemote(u)
		}
		matches, _ := b.MatchPrefix(tokens, "m", map[string]struct{}{"p": {}})
		require.Equal(t, 100, matches["p"], "request %d", i)
		*now = now.Add(time.Second)
		*peerNow = *now
	}
}

func TestRefreshIncludesPeerPrefixReceivedMidBatch(t *testing.T) {
	t.Setenv(envPrefixCacheSyncEnabled, "true")
	for _, trigger := range []string{"table turnover", "stream turnover"} {
		t.Run(trigger, func(t *testing.T) {
			setBlockNumber(t, 8)
			a, now := newSyncTable(t)
			b, peerNow := newSyncTable(t)
			tokens := make([]byte, 2*BlockSize())
			hashes := a.GetPrefixHashes(tokens)

			// A starts a batch before B publishes the shared ancestor.
			filler := []uint64{1, 2, 3, 4, 5, 6, 7}
			split := 6
			if trigger == "stream turnover" {
				split = 1 // Stay below the table refresh threshold.
			}
			a.AddPrefix(filler[:split], "m", "p")
			*now = now.Add(time.Second)
			*peerNow = *now
			b.AddPrefix(hashes[:1], "m", "p")
			for _, u := range b.DrainUpdates() {
				a.ApplyRemote(u)
			}
			// B will lose its oldest block if A sends only the suffix.
			b.AddPrefix(filler[split:], "m", "p")
			*now = now.Add(time.Second)
			*peerNow = *now
			if trigger == "stream turnover" {
				a.RefreshOnNextAccess()
			}
			a.AddPrefix(hashes, "m", "p")
			var sent []uint64
			for _, u := range a.DrainUpdates() {
				sent = append(sent, u.Hashes...)
				b.ApplyRemote(u)
			}
			assert.ElementsMatch(t, append(filler[:split], hashes...), sent)
			matches, _ := b.MatchPrefix(tokens, "m", map[string]struct{}{"p": {}})
			assert.Equal(t, 100, matches["p"])
		})
	}
}

func TestPendingHashesStayUnique(t *testing.T) {
	t.Setenv(envPrefixCacheSyncEnabled, "true")
	setBlockNumber(t, 10)
	for _, scenario := range []string{"stream refresh", "concurrent update during retry", "long batch", "retry backoff"} {
		t.Run(scenario, func(t *testing.T) {
			writer, now := newSyncTable(t)
			peer, peerNow := newSyncTable(t)
			tokens := make([]byte, 8*BlockSize())
			hashes := writer.GetPrefixHashes(tokens)

			// Requeueing the first four hashes leaves room for only two new ones.
			writer.AddPrefix(hashes[:4], "m", "p")
			*now = now.Add(time.Second)
			switch scenario {
			case "stream refresh":
				writer.RefreshOnNextAccess()
			case "concurrent update during retry":
				failed := writer.DrainUpdates()
				writer.AddPrefix(hashes[4:5], "m", "p")
				writer.RestoreUpdates(failed)
			case "long batch":
				*now = now.Add(refreshInterval())
			case "retry backoff":
				writer.RestoreUpdates(writer.DrainUpdates())
				*now = now.Add(refreshInterval())
			}
			writer.AddPrefix(hashes, "m", "p")

			*peerNow = *now
			var sent []uint64
			for _, u := range writer.DrainUpdates() {
				sent = append(sent, u.Hashes...)
				peer.ApplyRemote(u)
			}
			assert.ElementsMatch(t, hashes, sent)
			matches, _ := peer.MatchPrefix(tokens, "m", map[string]struct{}{"p": {}})
			assert.Equal(t, 100, matches["p"])
		})
	}
}

func TestRestoreKeepsNewerPendingAccessAtCapacity(t *testing.T) {
	setBlockNumber(t, 3)
	table, now := newSyncTable(t)
	first := *now
	table.AddPrefix([]uint64{1, 2}, "m", "p")
	failed := table.DrainUpdates()

	// A newer observation of hash 1 must not spend the last slot on retry.
	*now = now.Add(refreshInterval())
	table.AddPrefix([]uint64{1, 3}, "m", "p")
	table.RestoreUpdates(failed)
	assert.Equal(t, []PrefixUpdate{
		{Model: "m", Pod: "p", Seen: first, Hashes: []uint64{2}},
		{Model: "m", Pod: "p", Seen: *now, Hashes: []uint64{1, 3}},
	}, table.DrainUpdates())
}

func TestPendingRefreshAtCapacity(t *testing.T) {
	setBlockNumber(t, 3)
	table, now := newSyncTable(t)
	first := *now
	table.AddPrefix([]uint64{1, 2, 3}, "m", "p")
	*now = now.Add(refreshInterval())
	table.AddPrefix([]uint64{2}, "m", "p")
	assert.Equal(t, []PrefixUpdate{
		{Model: "m", Pod: "p", Seen: first, Hashes: []uint64{1, 3}},
		{Model: "m", Pod: "p", Seen: *now, Hashes: []uint64{2}},
	}, table.DrainUpdates())
}

func TestStreamRefreshStillQueuesOlderHashes(t *testing.T) {
	table, now := newSyncTable(t)
	table.AddPrefix([]uint64{1}, "m", "p")
	table.DrainUpdates()

	*now = now.Add(time.Second)
	table.AddPrefix([]uint64{2}, "m", "p")
	*now = now.Add(time.Second)
	table.RefreshOnNextAccess()
	table.AddPrefix([]uint64{1, 2}, "m", "p")

	updates := table.DrainUpdates()
	require.Len(t, updates, 1)
	assert.ElementsMatch(t, []uint64{1, 2}, updates[0].Hashes)
}

func TestSharedPrefixSurvivesUnevenBatches(t *testing.T) {
	t.Setenv(envPrefixCacheSyncEnabled, "true")
	setBlockNumber(t, 10)
	writer, now := newSyncTable(t)
	peer, peerNow := newSyncTable(t)
	tokens := make([]byte, 2*BlockSize())

	// The first batch inserts four blocks, just below the refresh threshold.
	// The second crosses it mid-batch and would evict the shared first block.
	// Refreshes split the second batch, but requests between them share a timestamp.
	for _, batch := range []struct{ requests, updates int }{{3, 1}, {7, 3}} {
		for i := 0; i < batch.requests; i++ {
			tokens[len(tokens)-1]++
			writer.AddPrefix(writer.GetPrefixHashes(tokens), "m", "p")
			*now = now.Add(time.Second)
		}
		*peerNow = *now
		sent := 0
		updates := writer.DrainUpdates()
		for _, u := range updates {
			sent += len(u.Hashes)
			peer.ApplyRemote(u)
		}
		matches, _ := peer.MatchPrefix(tokens, "m", map[string]struct{}{"p": {}})
		require.Equal(t, 100, matches["p"], "after %d requests in the batch", batch.requests)
		require.Equal(t, batch.requests+1, sent, "send the shared block once per batch")
		require.Len(t, updates, batch.updates, "requests between refreshes share an update")
	}
}

func TestSharedPrefixSurvivesOneLargeRequest(t *testing.T) {
	setBlockNumber(t, 10)
	writer, now := newSyncTable(t)
	peer, peerNow := newSyncTable(t)
	// The second request alone can take the table from below half full
	// to evicting the first block. There is no later access to refresh it.
	for _, hashes := range [][]uint64{{1, 2, 3, 4}, {1, 5, 6, 7, 8, 9, 10, 11}} {
		writer.AddPrefix(hashes, "m", "p")
		for _, u := range writer.DrainUpdates() {
			peer.ApplyRemote(u)
		}
		require.Equal(t, []string{"p"}, podsOf(t, peer, 1, "m"))
		*now = now.Add(time.Second)
		*peerNow = *now
	}
}

func TestDroppedRetryCanBeQueuedOnNextAccess(t *testing.T) {
	setBlockNumber(t, 8)
	table, now := newSyncTable(t)
	table.AddPrefix([]uint64{1, 2}, "m", "p")
	failed := table.DrainUpdates()
	*now = now.Add(time.Second)
	for _, pod := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		table.AddPrefix([]uint64{1}, "m", pod)
	}
	table.RestoreUpdates(failed)
	require.Equal(t, 8, table.pending.count)
	table.DrainUpdates()
	table.AddPrefix([]uint64{1, 2}, "m", "p")
	next := table.DrainUpdates()
	require.Len(t, next, 1)
	assert.Equal(t, []uint64{2}, next[0].Hashes, "only the dropped hash needs another attempt")
}

func TestDroppedRetryPreservesNewerPublication(t *testing.T) {
	setBlockNumber(t, 8)
	table, now := newSyncTable(t)
	table.AddPrefix([]uint64{1}, "m", "p")
	failed := table.DrainUpdates()
	*now = now.Add(time.Second)
	table.ApplyRemote(PrefixUpdate{Model: "m", Pod: "p", Seen: *now, Hashes: []uint64{1}})
	for _, pod := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		table.AddPrefix([]uint64{1}, "m", pod)
	}
	table.RestoreUpdates(failed)
	table.DrainUpdates()
	table.AddPrefix([]uint64{1}, "m", "p")
	assert.Empty(t, table.DrainUpdates(), "a peer published a newer access while the batch was in flight")
}
