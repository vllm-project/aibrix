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
	"time"
)

// BlockDelta carries all known holders of a locally changed block. The hash
// belongs in the Redis key. The value stores access times in Unix nanoseconds.
type BlockDelta struct {
	Hash        uint64                      `json:"-"`
	ModelToPods map[string]map[string]int64 `json:"model_to_pods"`
}

// DeltaBatch ties a snapshot of dirty blocks to its acknowledgment boundary.
type DeltaBatch struct {
	Blocks  []BlockDelta
	through uint64
}

// PendingDeltas snapshots the dirty blocks without clearing them. Copy the
// nested maps under the read lock so encoding and Redis I/O can run unlocked.
func (c *PrefixHashTable) PendingDeltas(ctx context.Context) (DeltaBatch, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if len(c.dirtyBlocks) == 0 {
		return DeltaBatch{}, nil
	}
	batch := DeltaBatch{Blocks: make([]BlockDelta, 0, len(c.dirtyBlocks)), through: c.dirtySeq}
	for hash := range c.dirtyBlocks {
		if err := ctx.Err(); err != nil {
			return DeltaBatch{}, err
		}
		block, ok := c.store.Get(hash)
		if !ok {
			// Local eviction leaves the Redis record to expire on its own.
			continue
		}
		holders := make(map[string]map[string]int64, len(block.modelToPods))
		for model, pods := range block.modelToPods {
			timestamps := make(map[string]int64, len(pods))
			for pod, seen := range pods {
				timestamps[pod] = seen.UnixNano()
			}
			holders[model] = timestamps
		}
		batch.Blocks = append(batch.Blocks, BlockDelta{Hash: hash, ModelToPods: holders})
	}
	return batch, nil
}

// AckDeltas acknowledges a successful push. Updates made while the batch was
// in flight stay pending, even when the same block was updated again.
func (c *PrefixHashTable) AckDeltas(batch DeltaBatch) {
	if batch.through == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for hash, seq := range c.dirtyBlocks {
		if seq <= batch.through {
			delete(c.dirtyBlocks, hash)
		}
	}
}

// ApplyRemote merges each holder's latest observation without marking it dirty.
func (c *PrefixHashTable) ApplyRemote(delta BlockDelta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	block, ok := c.store.Get(delta.Hash)
	if !ok {
		block.modelToPods = make(map[string]map[string]time.Time, len(delta.ModelToPods))
	}
	for model, pods := range delta.ModelToPods {
		local := block.modelToPods[model]
		if local == nil {
			local = make(map[string]time.Time, len(pods))
			block.modelToPods[model] = local
		}
		for pod, nano := range pods {
			seen := time.Unix(0, nano)
			if cur, exists := local[pod]; !exists || seen.After(cur) {
				local[pod] = seen
			}
		}
	}
	c.store.Put(delta.Hash, block)
}
