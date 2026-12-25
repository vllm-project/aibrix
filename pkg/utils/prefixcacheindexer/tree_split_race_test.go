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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
