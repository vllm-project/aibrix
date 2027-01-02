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
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splitRaceDuration is how long the request path and the pod sync run side by
// side. It is long enough to hit the race on most runs before the fix.
const splitRaceDuration = 2 * time.Second

// TestSplitNodeRacesPodSync runs AddPrefix calls that split nodes alongside the
// background pod sync of the preble router (updatePodSet), which calls
// RemovePodsNotInSet and the three reset methods on every node without holding
// the cache lock. Run it with -race.
func TestSplitNodeRacesPodSync(t *testing.T) {
	c := NewLPRadixCache(2)
	base := make([]int, 64)
	for i := range base {
		base[i] = i + 1
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // request path: Route -> AddPrefix
		defer wg.Done()
		for k := 0; ; k++ {
			select {
			case <-stop:
				return
			default:
			}
			// A long prefix for two pods, then a diverging one that splits it.
			seq := append([]int{100000 + k}, base...)
			c.AddPrefix(seq, "m", "ns/pod-a")
			c.AddPrefix(seq, "m", "ns/pod-b")
			div := append([]int{100000 + k}, base[:32]...)
			div = append(div, -1)
			c.AddPrefix(div, "m", "ns/pod-a")
		}
	}()
	go func() { // pod sync: updatePodSet
		defer wg.Done()
		sets := []map[string]bool{{"ns/pod-a": true}, {"ns/pod-b": true}}
		for k := 0; ; k++ {
			select {
			case <-stop:
				return
			default:
			}
			set := sets[k%2]
			for _, n := range c.GetAllNodes() {
				n.RemovePodsNotInSet(set)
				n.ResetEvictedPods()
				n.ResetCachedPods()
				n.ResetRefCounter(len(set))
			}
		}
	}()
	time.Sleep(splitRaceDuration)
	close(stop)
	wg.Wait()
}

// TestSplitNodeKeepsSurvivingPodMapping checks that a pod that survives the
// pod sync keeps its prefix mapping on both halves of a later split.
func TestSplitNodeKeepsSurvivingPodMapping(t *testing.T) {
	c := NewLPRadixCache(2)
	seq := []int{1, 2, 3, 4, 5, 6, 7, 8}
	c.AddPrefix(seq, "m", "ns/pod-a")
	c.AddPrefix(seq, "m", "ns/pod-b")

	keep := map[string]bool{"ns/pod-a": true}
	for _, n := range c.GetAllNodes() {
		n.RemovePodsNotInSet(keep)
		n.ResetEvictedPods()
		n.ResetCachedPods()
		n.ResetRefCounter(len(keep))
	}

	// Diverge after 4 tokens so the node for seq splits into [1..4] and [5..8].
	split, _, _ := c.AddPrefix([]int{1, 2, 3, 4, 9}, "m", "")
	assert.NotNil(t, split)
	prefix := split.GetParent()
	assert.Equal(t, []int{1, 2, 3, 4}, prefix.GetKey())

	tail := c.GetNode(seq)
	assert.NotNil(t, tail)
	assert.Equal(t, []int{5, 6, 7, 8}, tail.GetKey())

	for name, n := range map[string]*TreeNode{"prefix": prefix, "tail": tail} {
		assert.True(t, n.HasPodForModel("m", "ns/pod-a"), "%s node lost the surviving pod", name)
		assert.False(t, n.HasPodForModel("m", "ns/pod-b"), "%s node kept the removed pod", name)
	}
}

// Only the middle reads can overlap the write.
func raceTreeReaders(read, write func()) {
	const readers, lookups = 4, 16
	updated := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(readers)
	done.Add(readers)
	for range readers {
		go func() {
			defer done.Done()
			read()
			ready.Done()
			ready.Wait()
			for range lookups - 2 {
				read()
				runtime.Gosched()
			}
			<-updated
			read()
		}()
	}
	ready.Wait()
	runtime.Gosched()
	write()
	close(updated)
	done.Wait()
}

func TestSplitNodePublishesFullyInitializedParent(t *testing.T) {
	const numPods = 16
	full := []int{1, 2, 3, 4}
	diverging := []int{1, 2, 3, 5}
	podKeys := make([]string, numPods)
	for i := range podKeys {
		podKeys[i] = "ns/pod-" + string(rune('a'+i))
	}

	for range 32 {
		c := NewLPRadixCache(numPods)
		var leaf *TreeNode
		for _, key := range podKeys {
			leaf, _, _ = c.AddPrefix(full, "m", key)
		}
		root := leaf.GetParent()
		require.Same(t, leaf, root.GetChildren()[1])
		require.Equal(t, full, leaf.GetKey())
		wantPods := leaf.GetModelToPods()
		require.Len(t, wantPods["m"], numPods)

		checkParent := func(parent *TreeNode) {
			if !assert.NotNil(t, parent) {
				return
			}
			assert.Equal(t, wantPods, parent.GetModelToPods())
			assert.Equal(t, full[:3], parent.GetKey())
			assert.Equal(t, 3, parent.ContextLength())
			assert.Same(t, leaf, parent.GetChildren()[4])
		}
		var path []PrefixNodePods
		raceTreeReaders(func() {
			if p := leaf.GetParent(); p != root {
				checkParent(p)
			}
			if p := root.GetChildren()[1]; p != leaf {
				checkParent(p)
			}
			_ = leaf.GetKey()
			_ = leaf.GetValue()
			_ = leaf.NumTokens()
			_ = root.GetLoad()
			_ = root.GetLastAccess()
		}, func() {
			_, _, _, path = c.AddPrefixWithAncestors(diverging, "m", "", 3)
		})

		parent := leaf.GetParent()
		require.NotSame(t, root, parent)
		require.Same(t, parent, root.GetChildren()[1])
		checkParent(parent)
		assert.Equal(t, full[3:], leaf.GetKey())
		assert.Equal(t, full[3:], leaf.GetValue())
		require.Len(t, path, 2)
		assert.Same(t, parent, path[0].Node)
		assert.Equal(t, 3, path[0].ContextLength)
		assert.ElementsMatch(t, podKeys, path[0].PodKeys)
		assert.Same(t, root, path[1].Node)
	}
}

func TestEvictNodeSynchronizesFieldCleanup(t *testing.T) {
	seq := []int{1, 2, 3, 4}

	t.Run("Readers", func(t *testing.T) {
		for range 32 {
			c := NewLPRadixCache(2)
			leaf, _, _ := c.AddPrefix(seq, "m", "ns/pod-a")
			c.AddPrefix(seq, "m", "ns/pod-b")
			before, size := leaf.GetModelToPodsAndNumTokens()
			require.Len(t, before["m"], 2)
			require.Equal(t, len(seq), size)
			expired := leaf.GetLastAccess().Add(2 * evictionDuration)

			var evicted []*TreeNode
			raceTreeReaders(func() {
				pods, count := leaf.GetModelToPodsAndNumTokens()
				if pods == nil {
					assert.Zero(t, count)
				} else {
					assert.Equal(t, before, pods)
					assert.Equal(t, size, count)
				}
				_ = leaf.GetParent()
				_ = leaf.GetChildren()
				_ = leaf.GetModelToPods()
				_ = leaf.NumTokens()
				_ = leaf.GetKey()
				_ = leaf.GetValue()
				_ = leaf.GetEvictedPods()
				_ = leaf.GetCachedPods()
				_ = leaf.GetRefCounter()
			}, func() {
				evicted = c.Evict(expired)
			})

			require.Len(t, evicted, 1)
			require.Same(t, leaf, evicted[0])
			after, count := leaf.GetModelToPodsAndNumTokens()
			assert.Nil(t, after)
			assert.Zero(t, count)
			assert.Nil(t, leaf.GetParent())
			assert.Nil(t, leaf.GetKey())
			assert.Nil(t, leaf.GetValue())
			assert.Nil(t, leaf.GetRefCounter())
		}
	})

	// Preble normally syncs pods before eviction. Stress stale node pointers
	// by running the same updates on a snapshot across eviction.
	t.Run("PodSync", func(t *testing.T) {
		keep := map[string]bool{"ns/pod-a": true}
		for range 32 {
			c := NewLPRadixCache(2)
			leaf, _, _ := c.AddPrefix(seq, "m", "ns/pod-a")
			c.AddPrefix(seq, "m", "ns/pod-b")
			root := leaf.GetParent()
			nodes := c.GetAllNodes()
			expired := leaf.GetLastAccess().Add(2 * evictionDuration)

			var evicted []*TreeNode
			raceTreeReaders(func() {
				for _, node := range nodes {
					node.RemovePodsNotInSet(keep)
					node.ResetEvictedPods()
					node.ResetCachedPods()
					node.ResetRefCounter(len(keep))
				}
			}, func() {
				evicted = c.Evict(expired)
			})
			require.Len(t, evicted, 1)
			require.Same(t, leaf, evicted[0])
			assert.Empty(t, root.GetChildren())
			assert.Empty(t, root.GetModelToPods())
			assert.Nil(t, leaf.GetParent())
			assert.Nil(t, leaf.GetModelToPods())
			assert.Zero(t, leaf.NumTokens())
		}
	})
}

func TestMatchPrefixAncestorsReadOnlyAtomicAcrossEvict(t *testing.T) {
	seq := []int{1, 2, 3, 4}

	for range 128 {
		c := NewLPRadixCache(2)
		ancestor, _, _ := c.AddPrefix(seq[:3], "m", "ns/pod-a")
		leaf, _, _ := c.AddPrefix(seq, "m", "ns/pod-b")
		root := ancestor.GetParent()
		lastAccess := ancestor.GetLastAccess()
		leaf.mu.Lock()
		leaf.lastAccess = lastAccess.Add(-2 * evictionDuration)
		leaf.mu.Unlock()

		check := func(matched []int, path []PrefixNodePods) {
			holders := []string{"ns/pod-a"}
			if len(matched) == len(seq) {
				if !assert.Len(t, path, 3) {
					return
				}
				assert.Same(t, leaf, path[0].Node)
				assert.Equal(t, 4, path[0].ContextLength)
				assert.Equal(t, []string{"ns/pod-b"}, path[0].PodKeys)
				path = path[1:]
				holders = append(holders, "ns/pod-b")
			} else {
				assert.Equal(t, seq[:3], matched)
			}
			if !assert.Len(t, path, 2) {
				return
			}
			assert.Same(t, ancestor, path[0].Node)
			assert.Equal(t, 3, path[0].ContextLength)
			assert.ElementsMatch(t, holders, path[0].PodKeys)
			assert.Same(t, root, path[1].Node)
			assert.ElementsMatch(t, holders, path[1].PodKeys)
		}

		before, snapshot := c.MatchPrefixAncestorsReadOnly(seq, "m", 3)
		require.Equal(t, seq, before)
		raceTreeReaders(func() {
			check(c.MatchPrefixAncestorsReadOnly(seq, "m", 3))
		}, func() {
			c.Evict(lastAccess)
		})
		check(before, snapshot)
		after, path := c.MatchPrefixAncestorsReadOnly(seq, "m", 3)
		require.Equal(t, seq[:3], after)
		check(after, path)
		assert.Equal(t, lastAccess, ancestor.GetLastAccess())
	}
}
