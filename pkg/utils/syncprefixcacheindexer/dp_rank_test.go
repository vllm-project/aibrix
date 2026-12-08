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
