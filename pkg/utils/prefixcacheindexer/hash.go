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
	"encoding/binary"
	"math/rand"
	"strconv"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/vllm-project/aibrix/pkg/utils"
	lrustore "github.com/vllm-project/aibrix/pkg/utils/lrustore"
	"k8s.io/klog/v2"
)

const (
	defaultPrefixCacheBlockNumber            = 200000
	defaultPrefixCacheBlockSize              = 4
	defaultPrefixCacheEvictionInternalInSec  = 1  // 1 second
	defaultPrefixCacheEvictionDurationInMins = 20 // 20 minutes
	defaultPrefixCacheHashSeed               = uint64(0)
	envPrefixCacheHashSeed                   = "AIBRIX_PREFIX_CACHE_HASH_SEED"
	envPrefixCacheSyncEnabled                = "AIBRIX_PREFIX_CACHE_SYNC_ENABLED"
)

var (
	prefixCacheBlockNumber      = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_BLOCK_NUMBER", defaultPrefixCacheBlockNumber)
	prefixCacheBlockSize        = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_BLOCK_SIZE", defaultPrefixCacheBlockSize)
	prefixCacheEvictionInterval = time.Duration(utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_EVICTION_INTERVAL_SECONDS", defaultPrefixCacheEvictionInternalInSec)) * time.Second
	prefixCacheEvictionDuration = time.Duration(utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_EVICTION_DURATION_MINS", defaultPrefixCacheEvictionDurationInMins)) * time.Minute
)

var (
	sharedOnce     sync.Once
	sharedInstance *PrefixHashTable
)

func GetSharedPrefixHashTable() *PrefixHashTable {
	sharedOnce.Do(func() {
		sharedInstance = NewPrefixHashTable()
	})
	return sharedInstance
}

type PrefixHashTable struct {
	mu      sync.RWMutex
	seed    uint64
	store   lrustore.Store[uint64, Block]
	pending *pendingUpdates // local changes to publish; nil unless sync is enabled
	// now is the clock for pod access times; tests replace it.
	now func() time.Time
}

type Block struct {
	modelToPods map[string]map[string]podAccess // model_name: map[pod_key]access, pod_key is namespace/name
}

// podAccess holds times in Unix nanoseconds.
type podAccess struct {
	seen int64 // last time the block was routed to the pod
	// published is the newest access queued locally or received from a peer.
	published int64
}

func randomPrefixCacheHashSeed() uint64 {
	return rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()
}

// SyncEnabled controls both the gateway sync worker and the shared hash seed.
func SyncEnabled() bool {
	return utils.LoadEnvBool(envPrefixCacheSyncEnabled, false)
}

func prefixCacheHashSeed(syncEnabled bool) uint64 {
	seedStr, ok := utils.LookupEnv(envPrefixCacheHashSeed)
	if ok && seedStr != "" {
		seed, err := strconv.ParseUint(seedStr, 10, 64)
		if err != nil {
			if syncEnabled {
				klog.Warningf("invalid %s=%q with prefix cache sync enabled, using default %d: %v",
					envPrefixCacheHashSeed, seedStr, defaultPrefixCacheHashSeed, err)
				return defaultPrefixCacheHashSeed
			}
			klog.Warningf("invalid %s=%q, using random seed: %v", envPrefixCacheHashSeed, seedStr, err)
			return randomPrefixCacheHashSeed()
		}
		return seed
	}

	if syncEnabled {
		return defaultPrefixCacheHashSeed
	}
	return randomPrefixCacheHashSeed()
}

func NewPrefixHashTable() *PrefixHashTable {
	syncEnabled := SyncEnabled()
	seed := prefixCacheHashSeed(syncEnabled)
	klog.InfoS("prefix_cache_hash_table_configurations",
		"prefix_cache_hash_seed", seed,
		"prefix_cache_sync_enabled", syncEnabled,
		"prefix_cache_block_number", prefixCacheBlockNumber,
		"prefix_cache_block_size", prefixCacheBlockSize,
		"prefix_cache_block_eviction_interval_seconds", prefixCacheEvictionInterval,
		"prefix_cache_block_eviction_duration_minutes", prefixCacheEvictionDuration)
	instance := &PrefixHashTable{
		seed:  seed,
		now:   time.Now,
		store: lrustore.NewLRUStore[uint64, Block](prefixCacheBlockNumber, prefixCacheEvictionDuration, prefixCacheEvictionInterval, func() time.Time { return time.Now() }),
	}
	return instance
}

// MatchPrefix matches the input token prefix's if already cached
// returns map[podkey]%prefixmatch along with all prefix hashes. readyPods and the
// returned map use the same pod keys that AddPrefix stored, namespace/name
// (utils.GeneratePodKey), so same-named pods in different namespaces stay apart.
// readyPods may be a shared read-only map (such as PodArray.KeySet) and must not
// be modified.
func (c *PrefixHashTable) MatchPrefix(tokens []byte, model string, readyPods map[string]struct{}) (map[string]int, []uint64) {
	prefixHashes := getPrefixHashes(c.seed, "", tokens)
	return c.seqSearchPrefix(prefixHashes, model, readyPods, nil)
}

// MatchPrefixScored is MatchPrefix for a request with a cache_salt ("" for none), with the
// percentage of a match chosen by percent, from the number of blocks matched (1 to the number of
// complete blocks). The returned hashes carry the salt, so adding them to a pod makes it match
// only requests with the same salt. percent runs under the read lock, so it must be fast and must
// not call back into the table. A nil percent scores by the share of blocks matched.
func (c *PrefixHashTable) MatchPrefixScored(tokens []byte, model, cacheSalt string, readyPods map[string]struct{}, percent func(depth int) int) (map[string]int, []uint64) {
	prefixHashes := getPrefixHashes(c.seed, cacheSalt, tokens)
	return c.seqSearchPrefix(prefixHashes, model, readyPods, percent)
}

// BlockSize returns the number of token bytes hashed into one block (AIBRIX_PREFIX_CACHE_BLOCK_SIZE).
// An incomplete trailing block is not hashed.
func BlockSize() int {
	return prefixCacheBlockSize
}

func (c *PrefixHashTable) seqSearchPrefix(prefixHashes []uint64, model string, readyPods map[string]struct{}, percent func(depth int) int) (map[string]int, []uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// A pod that has not been routed this prefix for the eviction duration has
	// most likely evicted it, even if the block stays cached for other pods.
	staleBefore := c.now().Add(-prefixCacheEvictionDuration).UnixNano()
	// podkey -> %prefixmatch
	prefixMatchPods := make(map[string]int)
	alive := readyPods
	for i := 0; i < len(prefixHashes); i++ {
		prefixHash := prefixHashes[i]
		block, ok := c.store.Get(prefixHash)
		if !ok {
			break
		}

		blockPods := block.modelToPods[model]
		if len(blockPods) == 0 {
			break
		}

		var prefixMatchPercent int
		if percent != nil {
			prefixMatchPercent = percent(i + 1)
		} else {
			prefixMatchPercent = (i + 1) * 100 / len(prefixHashes)
		}
		// Integer division drops a real hit on a long prompt to 0, which then
		// ties with pods that matched nothing. Keep the hit visible.
		if prefixMatchPercent <= 0 {
			prefixMatchPercent = 1
		}
		if alive = matchPods(blockPods, alive, i > 0, prefixMatchPods, prefixMatchPercent, staleBefore); len(alive) == 0 {
			break
		}
	}
	return prefixMatchPods, prefixHashes
}

// MatchPrefixHashes matches precomputed prefix block hashes against this table
// and returns per-pod match percentages, scored by the share of blocks matched.
// Reuse the hashes MatchPrefix or MatchPrefixScored returned, so they carry the
// table's seed and the request's cache_salt.
func (c *PrefixHashTable) MatchPrefixHashes(prefixHashes []uint64, model string, readyPods map[string]struct{}) map[string]int {
	matched, _ := c.seqSearchPrefix(prefixHashes, model, readyPods, nil)
	return matched
}

// AddPrefix add prefix hashes for input tokens. pod is the pod key, namespace/name.
func (c *PrefixHashTable) AddPrefix(prefixHashes []uint64, model, pod string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now().UnixNano()
	staleBefore := now - int64(prefixCacheEvictionDuration)
	seen := c.pending.begin(now, len(prefixHashes))
	var group *pendingHashes
	for i, prefixHash := range prefixHashes {
		block, blockPods := c.blockPods(prefixHash, model, staleBefore)
		access := blockPods[pod]
		access.seen = now
		if c.pending.wants(access, now) {
			if group == nil {
				group = c.pending.group(model, pod, len(prefixHashes)-i)
			}
			if c.pending.queue(group, prefixHash, seen) {
				access.published = seen
			}
		}
		blockPods[pod] = access
		c.store.Put(prefixHash, block)
	}
}

// AddPrefixPods credits two pods with the same prefix in one pass: one lock
// hold and one store write per block, so a request credited to its prefill and
// decode pods together (issue #3696) does not walk the table twice. Each pod
// is still published to peers as its own update. Pods are pod keys,
// namespace/name.
func (c *PrefixHashTable) AddPrefixPods(prefixHashes []uint64, model, podA, podB string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now().UnixNano()
	staleBefore := now - int64(prefixCacheEvictionDuration)
	seen := c.pending.begin(now, len(prefixHashes))
	pods := [2]string{podA, podB}
	var groups [2]*pendingHashes
	for i, prefixHash := range prefixHashes {
		block, blockPods := c.blockPods(prefixHash, model, staleBefore)
		for j, pod := range pods {
			access := blockPods[pod]
			access.seen = now
			if c.pending.wants(access, now) {
				if groups[j] == nil {
					groups[j] = c.pending.group(model, pod, len(prefixHashes)-i)
				}
				if c.pending.queue(groups[j], prefixHash, seen) {
					access.published = seen
				}
			}
			blockPods[pod] = access
		}
		c.store.Put(prefixHash, block)
	}
}

// blockPods returns the block, new if it is not cached, and its pods for model without the ones
// last routed before staleBefore. Each Put refreshes the whole block, so a block that stays hot
// would otherwise keep every pod it was ever routed to. The caller holds the write lock.
func (c *PrefixHashTable) blockPods(prefixHash uint64, model string, staleBefore int64) (Block, map[string]podAccess) {
	block, ok := c.store.Get(prefixHash)
	if !ok {
		if c.pending != nil {
			c.pending.insertions++
		}
		block = Block{modelToPods: make(map[string]map[string]podAccess, 1)}
	}
	pods, ok := block.modelToPods[model]
	if !ok {
		pods = make(map[string]podAccess, 1)
		block.modelToPods[model] = pods
		return block, pods
	}
	for pod, access := range pods {
		if access.seen < staleBefore {
			delete(pods, pod)
		}
	}
	return block, pods
}

// matchPods records prefixMatchPercent for the pods in alive that also hold this block, and
// returns them: only they can match the next block. A pod last routed the block before
// staleBefore does not count. It walks the smaller of the block's holders and alive, so a block
// costs O(min(holders, alive)) instead of O(ready pods). alive is narrowed in place only when
// owned, i.e. when an earlier call built it; the caller's ready-pod set is never modified.
func matchPods(blockPods map[string]podAccess, alive map[string]struct{}, owned bool, prefixMatchPods map[string]int, prefixMatchPercent int, staleBefore int64) map[string]struct{} {
	if owned && len(alive) <= len(blockPods) {
		for pod := range alive {
			if access, ok := blockPods[pod]; ok && access.seen >= staleBefore {
				prefixMatchPods[pod] = prefixMatchPercent
			} else {
				delete(alive, pod)
			}
		}
		return alive
	}
	next := make(map[string]struct{}, min(len(blockPods), len(alive)))
	keep := func(pod string, access podAccess) {
		if access.seen >= staleBefore {
			prefixMatchPods[pod] = prefixMatchPercent
			next[pod] = struct{}{}
		}
	}
	if len(blockPods) < len(alive) {
		for pod, access := range blockPods {
			if _, ok := alive[pod]; ok {
				keep(pod, access)
			}
		}
	} else {
		for pod := range alive {
			if access, ok := blockPods[pod]; ok {
				keep(pod, access)
			}
		}
	}
	return next
}

// getPrefixHashes returns the chained hashes of the complete blocks of tokens. Engines share no
// KV blocks between requests with different cache_salts, so a salt starts a chain of its own and
// no block of it equals a block of another salt or of none. Without a salt the hashes depend on
// the seed and tokens alone, which gateway replicas that sync their tables rely on.
func getPrefixHashes(seed uint64, cacheSalt string, tokens []byte) []uint64 {
	numBlocks := len(tokens) / prefixCacheBlockSize
	prefixHashes := make([]uint64, 0, numBlocks)
	digest := xxhash.NewWithSeed(seed)

	// Use seed as the initial parent hash (equivalent to NONE_HASH in Python)
	parentHash := seed
	if cacheSalt != "" {
		_, _ = digest.WriteString(cacheSalt)
		parentHash = digest.Sum64()
	}

	var parentHashBytes [8]byte

	for i := 0; i < len(tokens); i += prefixCacheBlockSize {
		end := i + prefixCacheBlockSize
		if end > len(tokens) {
			// Don't hash incomplete blocks
			break
		}

		// Reset digest for new block
		digest.ResetWithSeed(seed)

		// Write parent hash first (as 8 bytes)
		binary.LittleEndian.PutUint64(parentHashBytes[:], parentHash)
		_, _ = digest.Write(parentHashBytes[:])

		// Write current block tokens
		_, _ = digest.Write(tokens[i:end])

		// Compute hash for this block
		currentHash := digest.Sum64()
		prefixHashes = append(prefixHashes, currentHash)

		// Update parent hash for next iteration
		parentHash = currentHash
	}
	return prefixHashes
}

// GetPrefixHashes returns the prefix hashes of tokens for a request without a cache_salt.
func (c *PrefixHashTable) GetPrefixHashes(tokens []byte) []uint64 {
	return getPrefixHashes(c.seed, "", tokens)
}

// Len returns the number of cached prefix blocks.
func (c *PrefixHashTable) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.store.Len()
}
