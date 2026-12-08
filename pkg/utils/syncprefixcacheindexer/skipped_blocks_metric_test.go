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

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A replay that starts after a block's parent was stored, as after a gateway
// restart, cannot index the block; the skipped blocks are counted per model.
func TestProcessBlockStoredCountsUnknownParentBlocks(t *testing.T) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	model := "skipped-blocks-model"
	counter := blocksSkippedUnknownParent.WithLabelValues(model)
	before := testutil.ToFloat64(counter)

	block := make([]byte, 64)
	known := int64(1)
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{1}, Tokens: [][]byte{block},
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before, testutil.ToFloat64(counter), "a block chained from a known parent is not counted")

	unknown := int64(99)
	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{2, 3}, Tokens: [][]byte{block, block}, ParentBlockHash: &unknown,
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before+2, testutil.ToFloat64(counter), "both blocks under the unknown parent are counted")

	require.NoError(t, table.ProcessBlockStored(BlockStored{
		BlockHashes: []int64{4}, Tokens: [][]byte{block}, ParentBlockHash: &known,
		ModelName: model, LoraID: -1, SourcePod: "p",
	}))
	assert.Equal(t, before+2, testutil.ToFloat64(counter))
}
