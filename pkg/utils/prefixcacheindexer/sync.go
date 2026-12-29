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
	"sort"
	"time"
)

const (
	// pendingBucket groups accesses of one model and pod that are close in time.
	pendingBucket = 10 * time.Second
	// applyChunk bounds how many blocks one ApplyRemote lock hold covers.
	applyChunk = 1024
)

// PrefixUpdate reports that the blocks were routed to the pod around Seen.
type PrefixUpdate struct {
	Model  string
	Pod    string // namespace/name
	Seen   time.Time
	Hashes []uint64
}

// EvictionDuration is how long a pod keeps matching a block after its last access.
func EvictionDuration() time.Duration {
	return prefixCacheEvictionDuration
}

// Refresh hot prefixes at least once a minute, or sooner for short eviction windows.
func refreshInterval() time.Duration {
	return min(time.Minute, prefixCacheEvictionDuration/4)
}

type holder struct {
	model, pod string
}

// Keep insertion order for prefix chains, and one timestamp per hash even
// when a refresh or a retry crosses a time bucket.
type pendingHashes struct {
	order []uint64
	seen  map[uint64]int64
}

// pendingUpdates holds what peers have not been told yet, apart from the blocks themselves, so
// local eviction cannot lose it. It is guarded by the table's lock.
type pendingUpdates struct {
	holders map[holder]*pendingHashes
	count   int
	limit   int

	// New blocks on either gateway can evict a shared ancestor from a peer's LRU.
	// After half a table of insertions, refresh older ancestors on their next access.
	insertions    int
	refreshBefore int64
	firstSeen     int64
}

// Keep grouping accesses within a batch, but don't round a new batch back to
// the previous one's timestamp. A peer treats equal timestamps as duplicates.
func (p *pendingUpdates) begin(now int64, blocks int) int64 {
	if p == nil {
		return 0
	}
	if p.count == 0 {
		p.firstSeen = now
	}
	// Check every request, even mid-batch. A single large request can skip
	// past half a table and evict an ancestor before its next access.
	if p.insertions >= max(1, p.limit/2) || p.insertions+blocks > p.limit {
		// Only refresh prefixes older than this batch to avoid duplicates.
		p.refreshBefore = max(p.refreshBefore, p.firstSeen)
		// An early entry in this batch may still be displaced by its tail.
		// Start counting again only once the batch has drained.
		if p.count == 0 {
			p.insertions = 0
		}
	}
	return max(p.firstSeen, p.refreshBefore, now-now%int64(pendingBucket))
}

func (p *pendingUpdates) wants(access podAccess, now int64) bool {
	return p != nil && (access.published < p.refreshBefore || now-access.published >= int64(refreshInterval()))
}

// Look up the holder once per request, and only if it has updates to send.
func (p *pendingUpdates) group(model, pod string, hint int) *pendingHashes {
	key := holder{model, pod}
	if group := p.holders[key]; group != nil {
		return group
	}
	if p.count >= p.limit {
		return nil
	}
	n := min(hint, p.limit-p.count)
	group := &pendingHashes{order: make([]uint64, 0, n), seen: make(map[uint64]int64, n)}
	p.holders[key] = group
	return group
}

// Coalesce before checking capacity. A retry must never overwrite a newer observation.
func (p *pendingUpdates) queue(group *pendingHashes, hash uint64, seen int64) bool {
	if group == nil {
		return false
	}
	if prev, ok := group.seen[hash]; ok {
		if seen > prev {
			group.seen[hash] = seen
		}
		return true
	}
	if p.count >= p.limit {
		return false
	}
	group.seen[hash] = seen
	group.order = append(group.order, hash)
	p.count++
	return true
}

// EnableSync starts tracking local changes. Repeated calls preserve pending updates.
func (c *PrefixHashTable) EnableSync() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = &pendingUpdates{holders: make(map[holder]*pendingHashes), limit: prefixCacheBlockNumber}
	}
}

// RefreshOnNextAccess lets active prefixes be published again when the
// transport is running out of history. Cold prefixes stay off the queue.
func (c *PrefixHashTable) RefreshOnNextAccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending
	if p == nil {
		return
	}
	if p.count > 0 {
		// This batch will publish its own hashes. Only refresh older observations
		// so duplicates cannot crowd new blocks out of the bounded queue.
		p.refreshBefore = p.firstSeen
	} else {
		p.refreshBefore = c.now().UnixNano()
	}
}

// Seed returns the hash seed. Only tables with the same seed and block size can share updates.
func (c *PrefixHashTable) Seed() uint64 {
	return c.seed
}

// DrainUpdates removes and returns the pending updates, oldest first. Hand them back with
// RestoreUpdates if they could not be published.
func (c *PrefixHashTable) DrainUpdates() []PrefixUpdate {
	c.mu.Lock()
	if c.pending == nil || c.pending.count == 0 {
		c.mu.Unlock()
		return nil
	}
	drained := c.pending.holders
	c.pending.holders = make(map[holder]*pendingHashes)
	c.pending.count = 0
	staleBefore := c.now().Add(-prefixCacheEvictionDuration).UnixNano()
	c.mu.Unlock()

	updates := make([]PrefixUpdate, 0, len(drained))
	// Group by the final timestamp outside the routing lock.
	for key, group := range drained {
		buckets := make(map[int64][]uint64)
		for _, hash := range group.order {
			seen := group.seen[hash]
			if seen < staleBefore {
				continue
			}
			// Reuse the slice for the first live bucket. Writes never
			// overtake the read position, even with interleaved buckets.
			if len(buckets) == 0 {
				buckets[seen] = group.order[:0]
			}
			buckets[seen] = append(buckets[seen], hash)
		}
		for seen, hashes := range buckets {
			updates = append(updates, PrefixUpdate{Model: key.model, Pod: key.pod, Seen: time.Unix(0, seen), Hashes: hashes})
		}
	}
	sort.Slice(updates, func(i, j int) bool {
		a, b := updates[i], updates[j]
		if !a.Seen.Equal(b.Seen) {
			return a.Seen.Before(b.Seen)
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Pod < b.Pod
	})
	return updates
}

// RestoreUpdates makes drained updates pending again. Updates over the limit are dropped; peers
// learn about those blocks on their next access.
func (c *PrefixHashTable) RestoreUpdates(updates []PrefixUpdate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		return
	}
	// Newest first, so that the oldest updates are the ones dropped.
	for i := len(updates) - 1; i >= 0; i-- {
		u := updates[i]
		seen := u.Seen.UnixNano()
		if len(u.Hashes) == 0 {
			continue
		}
		group := c.pending.group(u.Model, u.Pod, len(u.Hashes))
		for _, hash := range u.Hashes {
			if c.pending.queue(group, hash, seen) {
				continue
			}
			// Release only the discarded update's suppression marker.
			block, ok := c.store.Get(hash)
			if !ok {
				continue
			}
			pods := block.modelToPods[u.Model]
			if access, ok := pods[u.Pod]; ok && access.published == seen {
				access.published = 0
				pods[u.Pod] = access
			}
		}
	}
}

// ApplyRemote merges an update from another gateway. It does not become a local change, and it
// refreshes only blocks for which it is news.
func (c *PrefixHashTable) ApplyRemote(u PrefixUpdate) {
	for start := 0; start < len(u.Hashes); start += applyChunk {
		c.applyRemoteChunk(u, u.Hashes[start:min(start+applyChunk, len(u.Hashes))])
	}
}

func (c *PrefixHashTable) applyRemoteChunk(u PrefixUpdate, hashes []uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now().UnixNano()
	staleBefore := now - int64(prefixCacheEvictionDuration)
	// A peer whose clock runs ahead must not keep a pod matching for longer.
	seen := min(u.Seen.UnixNano(), now)
	if seen < staleBefore {
		return
	}
	for _, hash := range hashes {
		block, pods := c.blockPods(hash, u.Model, staleBefore)
		access, known := pods[u.Pod]
		access.published = max(access.published, seen)
		news := !known || seen > access.seen
		access.seen = max(access.seen, seen)
		pods[u.Pod] = access
		if news {
			c.store.Put(hash, block)
		}
	}
}
