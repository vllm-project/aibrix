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

package prefixcacheindexer

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrefixHashTableLen(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 1

	cache := NewPrefixHashTable()
	assert.Equal(t, 0, cache.Len())

	tokens := []byte{1, 2, 3}
	hashes := cache.GetPrefixHashes(tokens)
	cache.AddPrefix(hashes, "m", "ns/pod")
	assert.Equal(t, len(hashes), cache.Len())
}

func Test_PrefixHashTableE2E(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	model := "m1"
	model2 := "m2"
	targetPod := "p1"
	targetPod2 := "p2"

	matchedPods, prefixHashes := cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}, model, getReadyPods())
	assert.Equal(t, 0, len(matchedPods))
	assert.Equal(t, 2, len(prefixHashes))

	// add unmatched prefix hashes
	cache.AddPrefix(prefixHashes, model, targetPod)

	// run match prefix will different combinations
	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7}, model, getReadyPods())
	assert.Equal(t, 1, len(matchedPods))
	assert.Equal(t, targetPod, getFirstKey(matchedPods))
	assert.Equal(t, 1, len(prefixHashes))

	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8}, model, getReadyPods())
	assert.Equal(t, 1, len(matchedPods))
	assert.Equal(t, targetPod, getFirstKey(matchedPods))
	assert.Equal(t, 2, len(prefixHashes))

	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}, model, getReadyPods())
	assert.Equal(t, 1, len(matchedPods))
	assert.Equal(t, targetPod, getFirstKey(matchedPods))
	assert.Equal(t, 2, len(prefixHashes))

	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, model, getReadyPods())
	assert.Equal(t, 1, len(matchedPods))
	assert.Equal(t, targetPod, getFirstKey(matchedPods))
	assert.Equal(t, 3, len(prefixHashes))

	// there is no way to match prefix, even same block has been added
	matchedPods, prefixHashes = cache.MatchPrefix([]byte{5, 6, 7, 8, 9, 10, 11, 12, 13}, model, getReadyPods())
	assert.Equal(t, 0, len(matchedPods))
	assert.Equal(t, 2, len(prefixHashes))

	// different model sharing same prefix
	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, model2, getReadyPods())
	assert.Equal(t, 0, len(matchedPods))
	assert.Equal(t, 3, len(prefixHashes))

	cache.AddPrefix(prefixHashes, model2, targetPod)
	cache.AddPrefix(prefixHashes[0:2], model2, targetPod2)

	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8}, model2, getReadyPods())
	assert.Equal(t, 2, len(matchedPods))
	assert.Equal(t, 2, len(prefixHashes))

	matchedPods, prefixHashes = cache.MatchPrefix([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, model2, getReadyPods())
	assert.Equal(t, 2, len(matchedPods))
	assert.Equal(t, 100, matchedPods[targetPod])
	assert.Equal(t, 66, matchedPods[targetPod2])
	assert.Equal(t, 3, len(prefixHashes))
}

func Test_PrefixHashTableConcurrency(t *testing.T) {
	prefixHashTable := NewPrefixHashTable()
	model := "m1"
	targetPod := "p1"
	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tokens := []byte(fmt.Sprintf("this is %v message", rand.Intn(10)))
			_, prefixHashes := prefixHashTable.MatchPrefix(tokens, model, getReadyPods())
			prefixHashTable.AddPrefix(prefixHashes, model, targetPod)
		}()
	}
	wg.Wait()
}

func getFirstKey(matchedPods map[string]int) string {
	var targetPod string
	for pod := range matchedPods {
		targetPod = pod
		break
	}
	return targetPod
}

func getReadyPods() map[string]struct{} {
	return map[string]struct{}{
		"p1": {},
		"p2": {},
		"p3": {},
	}
}

func TestHashChaining(t *testing.T) {
	// Test that hash chaining works correctly
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4
	cache := NewPrefixHashTable()

	// Same prefix should produce same hashes
	tokens1 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	tokens2 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	hashes1 := cache.GetPrefixHashes(tokens1)
	hashes2 := cache.GetPrefixHashes(tokens2)
	assert.Equal(t, hashes1, hashes2)

	// Different prefixes should produce different hashes
	tokens3 := []byte{1, 2, 3, 4, 5, 6, 7, 9} // Last byte different
	hashes3 := cache.GetPrefixHashes(tokens3)
	assert.NotEqual(t, hashes1[1], hashes3[1]) // Second block should be different

	// First block same, but second block different should affect all subsequent
	tokens4 := []byte{1, 2, 3, 4, 9, 10, 11, 12} // Second block different
	hashes4 := cache.GetPrefixHashes(tokens4)
	assert.Equal(t, hashes1[0], hashes4[0])    // First block should be same
	assert.NotEqual(t, hashes1[1], hashes4[1]) // Second block should be different

	// Verify hash chaining - changing early blocks affects later ones
	tokens5 := []byte{0, 2, 3, 4, 5, 6, 7, 8} // First byte different
	hashes5 := cache.GetPrefixHashes(tokens5)
	assert.NotEqual(t, hashes1[0], hashes5[0]) // First block different
	assert.NotEqual(t, hashes1[1], hashes5[1]) // Second block also different due to chaining
}

func BenchmarkGetPrefixHashes(b *testing.B) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	tokens := make([]byte, 1024)
	for i := range tokens {
		tokens[i] = byte(i % 256)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = cache.GetPrefixHashes(tokens)
	}
}

func BenchmarkPrefixHashTableAddPrefix(b *testing.B) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	model := "m1"
	podPrefix := "pod-"
	tokens := make([]byte, 1024)
	for i := range tokens {
		tokens[i] = byte((i * 31) % 256)
	}
	prefixHashes := cache.GetPrefixHashes(tokens)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.AddPrefix(prefixHashes, model, fmt.Sprintf("%s%d", podPrefix, i))
	}
}

func BenchmarkPrefixHashTableMatchPrefix(b *testing.B) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	model := "m1"
	tokens := make([]byte, 1024)
	for i := range tokens {
		tokens[i] = byte((i * 17) % 256)
	}
	prefixHashes := cache.GetPrefixHashes(tokens)

	for i := 0; i < 16; i++ {
		cache.AddPrefix(prefixHashes, model, fmt.Sprintf("p%d", i))
	}

	readyPods := make(map[string]struct{}, 24)
	for i := 0; i < 16; i++ {
		readyPods[fmt.Sprintf("p%d", i)] = struct{}{}
	}
	for i := 0; i < 8; i++ {
		readyPods[fmt.Sprintf("other-%d", i)] = struct{}{}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pods := make(map[string]struct{}, len(readyPods))
		for k := range readyPods {
			pods[k] = struct{}{}
		}
		_, _ = cache.MatchPrefix(tokens, model, pods)
	}
}

// BenchmarkPrefixHashTableMatchPrefixFleet matches a prompt held by 16 pods against a ready set
// of N pods, as the gateway does for every prefix-cache request. Each iteration builds the ready
// set afresh, as the routers do.
func BenchmarkPrefixHashTableMatchPrefixFleet(b *testing.B) {
	cache := NewPrefixHashTable()
	model := "m1"
	tokens := make([]byte, 4096)
	for i := range tokens {
		tokens[i] = byte((i * 17) % 256)
	}
	prefixHashes := cache.GetPrefixHashes(tokens)
	for i := 0; i < 16; i++ {
		cache.AddPrefix(prefixHashes, model, fmt.Sprintf("pod-%d", i))
	}

	for _, n := range []int{50, 500, 2000} {
		ready := make([]string, n)
		for i := range ready {
			ready[i] = fmt.Sprintf("pod-%d", i)
		}
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pods := make(map[string]struct{}, n)
				for _, pod := range ready {
					pods[pod] = struct{}{}
				}
				_, _ = cache.MatchPrefix(tokens, model, pods)
			}
		})
	}
}

func BenchmarkPrefixHashTableAddAndMatchParallel(b *testing.B) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	model := "m1"
	seedTokens := make([]byte, 1024)
	for i := range seedTokens {
		seedTokens[i] = byte((i * 29) % 256)
	}
	seedHashes := cache.GetPrefixHashes(seedTokens)

	// Seed cache with a baseline pod so MatchPrefix can observe hits.
	cache.AddPrefix(seedHashes, model, "p0")

	allReadyPods := make(map[string]struct{}, 24)
	for i := 0; i < 16; i++ {
		allReadyPods[fmt.Sprintf("p%d", i)] = struct{}{}
	}
	for i := 0; i < 8; i++ {
		allReadyPods[fmt.Sprintf("other-%d", i)] = struct{}{}
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		localIter := 0
		for pb.Next() {
			pod := fmt.Sprintf("p%d", localIter%16)
			cache.AddPrefix(seedHashes, model, pod)

			// MatchPrefix only reads readyPods, so the goroutines can share one map.
			_, _ = cache.MatchPrefix(seedTokens, model, allReadyPods)

			localIter++
		}
	})
}

func TestPrefixCacheHashSeed(t *testing.T) {
	t.Run("sync_enabled_defaults_to_zero", func(t *testing.T) {
		t.Setenv(envPrefixCacheSyncEnabled, "true")
		t.Setenv(envPrefixCacheHashSeed, "")
		assert.Equal(t, uint64(0), prefixCacheHashSeed(SyncEnabled()))
	})

	t.Run("sync_enabled_uses_env", func(t *testing.T) {
		t.Setenv(envPrefixCacheSyncEnabled, "true")
		t.Setenv(envPrefixCacheHashSeed, "42")
		assert.Equal(t, uint64(42), prefixCacheHashSeed(SyncEnabled()))
	})

	t.Run("sync_disabled_uses_env", func(t *testing.T) {
		t.Setenv(envPrefixCacheSyncEnabled, "false")
		t.Setenv(envPrefixCacheHashSeed, "99")
		assert.Equal(t, uint64(99), prefixCacheHashSeed(SyncEnabled()))
	})

	t.Run("sync_disabled_random_when_unset", func(t *testing.T) {
		t.Setenv(envPrefixCacheSyncEnabled, "false")
		t.Setenv(envPrefixCacheHashSeed, "")
		a := prefixCacheHashSeed(SyncEnabled())
		b := prefixCacheHashSeed(SyncEnabled())
		assert.NotEqual(t, a, b)
	})
}

func TestMatchPercentDoesNotDropToZero(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 1

	cache := NewPrefixHashTable()
	tokens := make([]byte, 101)
	for i := range tokens {
		tokens[i] = byte(i)
	}
	hashes := cache.GetPrefixHashes(tokens)
	assert.Len(t, hashes, 101)

	const pod = "ns/pod-a"
	cache.AddPrefix(hashes[:1], "m", pod)
	matched, _ := cache.MatchPrefix(tokens, "m", map[string]struct{}{pod: {}})
	assert.Equal(t, 1, matched[pod])
}

// A block that stays hot is refreshed by every AddPrefix, so it never expires.
// A pod that has not been routed the prefix for the eviction duration must
// still stop matching it, and be dropped from the block, rather than tie with
// the pod that actually holds the prefix.
func TestStalePodStopsMatchingHotPrefix(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	clock := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return clock }

	const model, hot, stale = "m", "ns/pod-hot", "ns/pod-stale"
	tokens := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	hashes := cache.GetPrefixHashes(tokens)
	cache.AddPrefix(hashes, model, stale)
	cache.AddPrefix(hashes, model, hot)

	// The prefix keeps being routed to the hot pod, past the eviction duration.
	for elapsed := time.Duration(0); elapsed <= prefixCacheEvictionDuration; elapsed += time.Minute {
		clock = clock.Add(time.Minute)
		cache.AddPrefix(hashes, model, hot)
	}

	matched, _ := cache.MatchPrefix(tokens, model, map[string]struct{}{hot: {}, stale: {}})
	assert.Equal(t, map[string]int{hot: 100}, matched)

	block, ok := cache.store.Get(hashes[0])
	assert.True(t, ok)
	assert.NotContains(t, block.modelToPods[model], stale)
	assert.Contains(t, block.modelToPods[model], hot)
}

// A pod routed the prefix within the eviction duration still matches it.
func TestRecentPodStillMatches(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	clock := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return clock }

	const model, pod = "m", "ns/pod-a"
	tokens := []byte{1, 2, 3, 4}
	cache.AddPrefix(cache.GetPrefixHashes(tokens), model, pod)

	clock = clock.Add(prefixCacheEvictionDuration)
	matched, _ := cache.MatchPrefix(tokens, model, map[string]struct{}{pod: {}})
	assert.Equal(t, map[string]int{pod: 100}, matched)
}

// The block can outlive one of its pods without another AddPrefix: a later
// AddPrefix for a different pod keeps the block cached, and the stale pod must
// stop matching once its own access time passes the eviction duration.
func TestStalePodStopsMatchingWithoutAnotherAdd(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	clock := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return clock }

	const model, recent, stale = "m", "ns/pod-recent", "ns/pod-stale"
	tokens := []byte{1, 2, 3, 4}
	hashes := cache.GetPrefixHashes(tokens)
	cache.AddPrefix(hashes, model, stale)
	clock = clock.Add(prefixCacheEvictionDuration / 2)
	cache.AddPrefix(hashes, model, recent)
	clock = clock.Add(prefixCacheEvictionDuration/2 + time.Minute)

	matched, _ := cache.MatchPrefix(tokens, model, map[string]struct{}{recent: {}, stale: {}})
	assert.Equal(t, map[string]int{recent: 100}, matched)
}

// MatchPrefix walks whichever set is smaller: the block's holders when the request has many
// ready pods, or the ready pods when only a few remain. Both must give the same result: a
// pod matches only the blocks it holds without a gap from the first one, a stale holder never
// matches, and pods that are not ready never match.
func TestMatchPrefixWalksTheSmallerSet(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	clock := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return clock }

	const model = "m"
	tokens := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	hashes := cache.GetPrefixHashes(tokens)
	cache.AddPrefix(hashes[:1], model, "ns/stale")
	clock = clock.Add(prefixCacheEvictionDuration + time.Minute)
	cache.AddPrefix(hashes, model, "ns/full")
	cache.AddPrefix(hashes[:2], model, "ns/two-thirds")
	cache.AddPrefix(hashes[:1], model, "ns/one-third")
	cache.AddPrefix(hashes, model, "ns/not-ready")
	cache.AddPrefix(hashes[1:], model, "ns/gap") // holds the later blocks but not the first

	want := map[string]int{"ns/full": 100, "ns/two-thirds": 66, "ns/one-third": 33}
	ready := []string{"ns/full", "ns/two-thirds", "ns/one-third", "ns/stale", "ns/gap"}

	large := map[string]struct{}{}
	for _, pod := range ready {
		large[pod] = struct{}{}
	}
	for i := 0; i < 100; i++ {
		large[fmt.Sprintf("ns/idle-%d", i)] = struct{}{}
	}
	matched, _ := cache.MatchPrefix(tokens, model, large)
	assert.Equal(t, want, matched, "many ready pods: walk the block's holders")
	assert.Len(t, large, len(ready)+100, "the caller's ready-pod set must not be modified")

	small := map[string]struct{}{}
	for _, pod := range ready {
		small[pod] = struct{}{}
	}
	matched, _ = cache.MatchPrefix(tokens, model, small)
	assert.Equal(t, want, matched, "few ready pods: walk the ready pods")
	assert.Len(t, small, len(ready), "the caller's ready-pod set must not be modified")
}

func TestMatchPrefixInPlaceBranch(t *testing.T) {
	originalBlockSize := prefixCacheBlockSize
	defer func() { prefixCacheBlockSize = originalBlockSize }()
	prefixCacheBlockSize = 4

	cache := NewPrefixHashTable()
	clock := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return clock }

	const model = "m"
	tokens := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	hashes := cache.GetPrefixHashes(tokens)
	// ns/late-stale cached the whole prompt long ago and only refreshed the first block since,
	// so by the time of the match it is fresh on block 0 and stale on the later blocks.
	cache.AddPrefix(hashes, model, "ns/late-stale")
	clock = clock.Add(prefixCacheEvictionDuration / 2)
	cache.AddPrefix(hashes, model, "ns/full")
	cache.AddPrefix(hashes, model, "ns/full-2")
	cache.AddPrefix(hashes[:1], model, "ns/late-stale")
	cache.AddPrefix(hashes[:1], model, "ns/one-third")
	cache.AddPrefix(hashes[:1], model, "ns/not-ready")
	clock = clock.Add(prefixCacheEvictionDuration/2 + time.Minute)

	// No more ready pods than holders on any block, so every block walks the ready pods.
	ready := map[string]struct{}{"ns/full": {}, "ns/late-stale": {}, "ns/one-third": {}, "ns/idle": {}}
	matched, _ := cache.MatchPrefix(tokens, model, ready)
	assert.Equal(t, map[string]int{"ns/full": 100, "ns/late-stale": 33, "ns/one-third": 33}, matched,
		"a holder that is stale on a later block stops matching there")
	assert.Len(t, ready, 4, "the caller's ready-pod set must not be modified at block 0")
}

// AddPrefixPods credits two pods in one pass: both end up on every block, and
// each is published as its own update carrying every block once, so crediting a
// request's prefill and decode pods together (issue #3696) matches two AddPrefix
// calls without walking the table twice.
func TestAddPrefixPodsCreditsBothPods(t *testing.T) {
	cache := NewPrefixHashTable()
	cache.EnableSync()
	const model = "m"
	tokens := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	hashes := cache.GetPrefixHashes(tokens)
	require.NotEmpty(t, hashes)

	cache.AddPrefixPods(hashes, model, "ns/prefill", "ns/decode")

	ready := map[string]struct{}{"ns/prefill": {}, "ns/decode": {}, "ns/other": {}}
	matched := cache.MatchPrefixHashes(hashes, model, ready)
	assert.Equal(t, map[string]int{"ns/prefill": 100, "ns/decode": 100}, matched,
		"both pods must hold every block after one pass")

	updates := cache.DrainUpdates()
	require.Len(t, updates, 2, "one update per credited pod")
	assert.Equal(t, "ns/decode", updates[0].Pod)
	assert.Equal(t, "ns/prefill", updates[1].Pod)
	for _, u := range updates {
		assert.Equal(t, hashes, u.Hashes, "pod %s carries each block once", u.Pod)
	}

	// The same result as two AddPrefix calls on a second table.
	twice := NewPrefixHashTable()
	twice.EnableSync()
	twice.AddPrefix(hashes, model, "ns/prefill")
	twice.AddPrefix(hashes, model, "ns/decode")
	assert.Equal(t, matched, twice.MatchPrefixHashes(hashes, model, ready))
	assert.Len(t, twice.DrainUpdates(), 2)
}

// MatchPrefixHashes matches precomputed hashes, so the router can reuse the
// prefill scorer's hashes for the decode pod set without re-tokenizing.
func TestMatchPrefixHashesMatchesPrecomputedHashes(t *testing.T) {
	cache := NewPrefixHashTable()
	const model = "m"
	tokens := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	_, hashes := cache.MatchPrefix(tokens, model, nil)
	require.NotEmpty(t, hashes)
	cache.AddPrefix(hashes, model, "ns/p")

	matched := cache.MatchPrefixHashes(hashes, model, map[string]struct{}{"ns/p": {}})
	assert.Equal(t, map[string]int{"ns/p": 100}, matched)
	assert.Empty(t, cache.MatchPrefixHashes(hashes, model, map[string]struct{}{"ns/q": {}}),
		"a ready set without the holder matches nothing")
}

func TestMatchPrefixScored(t *testing.T) {
	cache := NewPrefixHashTable()
	tokens := []byte("abcdefghijklmnop") // four blocks of the default size
	hashes := cache.GetPrefixHashes(tokens)
	assert.Len(t, hashes, 4)
	cache.AddPrefix(hashes, "m", "ns/full")
	cache.AddPrefix(hashes[:2], "m", "ns/half")
	ready := map[string]struct{}{"ns/full": {}, "ns/half": {}}

	plain, plainHashes := cache.MatchPrefix(tokens, "m", ready)
	nilScored, nilHashes := cache.MatchPrefixScored(tokens, "m", "", ready, nil)
	assert.Equal(t, plain, nilScored, "a nil score is MatchPrefix")
	assert.Equal(t, plainHashes, nilHashes)
	assert.Equal(t, map[string]int{"ns/full": 100, "ns/half": 50}, plain)

	var depths []int
	scored, _ := cache.MatchPrefixScored(tokens, "m", "", ready, func(depth int) int {
		depths = append(depths, depth)
		return []int{0, 10, 20, 0, 90}[depth]
	})
	assert.Equal(t, []int{1, 2, 3, 4}, depths, "the score is asked for each matched depth, in order")
	// Depth 3 scores 0, which is kept at 1 so the pod still shows a hit; depth 4 scores 90.
	assert.Equal(t, map[string]int{"ns/full": 90, "ns/half": 20}, scored)
}

// A cache_salt gives a prompt a hash chain of its own, so pods recorded under one salt never
// match another salt or none, and an unsalted chain is the one GetPrefixHashes returns.
func TestMatchPrefixScoredCacheSalt(t *testing.T) {
	tokens := []byte("abcdefghijklmnop") // four blocks of the default size
	ready := map[string]struct{}{"ns/": {}, "ns/tenant-a": {}, "ns/tenant-b": {}}
	salts := []string{"", "tenant-a", "tenant-b"}

	cache := NewPrefixHashTable()
	seen := map[uint64]string{}
	for _, salt := range salts {
		_, hashes := cache.MatchPrefixScored(tokens, "m", salt, ready, nil)
		assert.Len(t, hashes, 4)
		for _, hash := range hashes {
			other, dup := seen[hash]
			assert.False(t, dup, "salts %q and %q share a block hash", salt, other)
			seen[hash] = salt
		}
		if salt == "" {
			assert.Equal(t, cache.GetPrefixHashes(tokens), hashes)
		}
		cache.AddPrefix(hashes, "m", "ns/"+salt)
	}
	for _, salt := range salts {
		matched, _ := cache.MatchPrefixScored(tokens, "m", salt, ready, nil)
		assert.Equal(t, map[string]int{"ns/" + salt: 100}, matched, "salt %q", salt)
	}
}

func TestBlockSize(t *testing.T) {
	assert.Equal(t, prefixCacheBlockSize, BlockSize())
}
