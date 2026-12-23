/*
Copyright 2025 The Aibrix Team.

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
	"encoding/binary"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vmihailenco/msgpack/v5"
	"k8s.io/klog/v2"
)

// blocksSkippedUnknownParent counts the stored blocks the index could not add
// because their parent block was never indexed. The index hashes each block
// from its parent's hash, so such a block, and every block chained under it,
// stays out of the index until the engine stores it again. It rises after a
// gateway restart whose replay could not reach back to the parents, and when
// events are lost.
var blocksSkippedUnknownParent = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "aibrix_kvcache_sync_blocks_skipped_unknown_parent_total",
	Help: "Stored KV blocks not indexed because their parent block is not in the sync index.",
}, []string{"model"})

const (
	defaultMaxContexts             = 1000
	defaultMaxPrefixesPerContext   = 10000
	defaultEvictionIntervalSeconds = 60
	defaultEvictionDurationMinutes = 20
	defaultPrefixCacheBlockSize    = 16
	evictionBatchSize              = 100 // Process contexts in batches
)

// Storage tier constants mirroring vLLM's kv_events.py (MEDIUM_GPU/CPU/STORAGE).
// A prefix held only on a slower tier is a weaker routing signal than one on
// GPU, so match scores are weighted by tier (see mediumWeight).
const (
	MediumGPU     = "GPU"
	MediumCPU     = "CPU"
	MediumStorage = "STORAGE"
)

// A pod can hold a prefix on several tiers at once: with CPU offloading, vLLM
// copies a block to CPU while the GPU copy stays cached, and it publishes
// stores and removals per tier and per KV-cache group. PodInfo.tiers keeps one
// bit per (group, tier) holding the prefix, so a removal only clears its own
// tier and group (see tierBit).
const (
	tierGPU     = iota // also an empty medium, from GPU-only vLLM builds and AddPrefix
	tierCPU            // MediumCPU
	tierStorage        // MediumStorage
	tierOther          // a medium this version does not know, weighted like GPU
	numTiers

	// maxTrackedGroups is how many KV-cache groups get their own bits. Higher
	// group indexes share them (group % maxTrackedGroups).
	maxTrackedGroups = 64 / numTiers

	// tierMask sets the tierGPU bit of every group (one nibble per group).
	// Shifted left by a tier, it selects that tier in all groups.
	tierMask uint64 = 0x1111111111111111
)

var (
	maxContexts           = utils.LoadEnvInt("AIBRIX_SYNC_MAX_CONTEXTS", defaultMaxContexts)
	maxPrefixesPerContext = utils.LoadEnvInt("AIBRIX_SYNC_MAX_PREFIXES_PER_CONTEXT", defaultMaxPrefixesPerContext)
	evictionInterval      = time.Duration(utils.LoadEnvInt("AIBRIX_SYNC_EVICTION_INTERVAL_SECONDS", defaultEvictionIntervalSeconds)) * time.Second
	evictionDuration      = time.Duration(utils.LoadEnvInt("AIBRIX_SYNC_EVICTION_DURATION_MINUTES", defaultEvictionDurationMinutes)) * time.Minute
	prefixCacheBlockSize  = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_BLOCK_SIZE", defaultPrefixCacheBlockSize)

	// Singleton pattern for shared SyncPrefixHashTable instance
	sharedSyncOnce     sync.Once
	sharedSyncInstance *SyncPrefixHashTable
)

// GetSharedSyncPrefixHashTable returns the shared singleton instance of SyncPrefixHashTable.
// This ensures that all components (Store, kvSyncRouter, etc.) use the same indexer instance.
// This follows the same pattern as GetSharedPrefixHashTable for consistency.
func GetSharedSyncPrefixHashTable() *SyncPrefixHashTable {
	sharedSyncOnce.Do(func() {
		sharedSyncInstance = NewSyncPrefixHashTable()
	})
	return sharedSyncInstance
}

// ModelContext represents the first-level hash key
type ModelContext struct {
	ModelName string
	LoraID    int64 // -1 represents no LoRA adapter
}

// LoraIDFromName returns the LoraID that indexes a LoRA adapter's blocks.
// vLLM names the adapter in BlockStored events, and the gateway routes it by
// the same name, so both sides derive the ID from it. "" is the base model.
func LoraIDFromName(name string) int64 {
	if name == "" {
		return -1
	}
	return int64(xxhash.Sum64String(name) >> 1)
}

// CacheSaltedLoraID returns the LoraID that indexes blocks an engine cached
// under a cache_salt. SGLang keys its radix tree by the request's cache_salt and
// names it in each BlockStored event, so a prefix stored under one salt is not
// reusable by requests with another salt or none. Folding the salt into the
// LoraID gives each (adapter, salt) pair its own context, on the event side and
// on the routing side alike. An empty salt keeps loraID unchanged.
func CacheSaltedLoraID(loraID int64, salt string) int64 {
	if salt == "" {
		return loraID
	}
	var id [8]byte
	binary.LittleEndian.PutUint64(id[:], uint64(loraID))
	digest := xxhash.New()
	_, _ = digest.Write(id[:])
	_, _ = digest.WriteString("\x00cache_salt\x00")
	_, _ = digest.WriteString(salt)
	return int64(digest.Sum64() >> 1)
}

// dpRankSeparator joins a pod key and an engine data-parallel rank in an index
// source. Pod keys are "namespace/name", and Kubernetes names cannot hold "@".
const dpRankSeparator = "@dp"

// DPRankSource returns the source the index attributes the blocks of one
// data-parallel rank of a pod to. SGLang with --dp or --enable-dp-attention runs
// a KV cache per rank and publishes each rank's events on its own port, so each
// rank is a source of its own: a rank evicting a block must not clear the
// credit of another rank that still holds it. Rank 0 is the pod itself.
// MatchPrefix and RemovePrefix fold a pod's ranks back into the pod;
// RemoveSource drops one rank alone.
func DPRankSource(podKey string, rank int) string {
	if rank <= 0 {
		return podKey
	}
	return podKey + dpRankSeparator + strconv.Itoa(rank)
}

// PodOfSource returns the pod key of an index source (see DPRankSource).
func PodOfSource(source string) string {
	if i := strings.LastIndex(source, dpRankSeparator); i >= 0 {
		return source[:i]
	}
	return source
}

// PodInfo stores pod access information
type PodInfo struct {
	LastAccessTime atomic.Int64 // Unix timestamp (lock-free update)
	SourcePod      string
	// tiers has a bit for each (KV-cache group, storage tier) holding the
	// prefix on this pod, see tierBit. Guarded by the context's prefixMu.
	tiers uint64
	// reported is set once a BlockStored event names this prefix on this pod.
	// Until then only routing vouches for the entry, and the engine evicting any
	// block with the same tokens drops it. Guarded by prefixMu.
	reported bool
}

// PrefixStore manages prefix hashes for a specific (model, lora_id) context
type PrefixStore struct {
	// Second-level hash: prefixHash → pods
	prefixMap map[uint64]map[string]*PodInfo

	// salted maps the hash of a prefix's tokens alone to the salted hashes that
	// routing recorded for the same tokens, so an eviction can find them. Made
	// on first use.
	salted map[uint64]map[uint64]struct{}

	// Metadata
	createTime    time.Time
	lastAccess    atomic.Int64 // Unix timestamp (lock-free update)
	totalPrefixes int64
}

// EngineHashMapping maintains unidirectional mapping
type EngineHashMapping struct {
	engineToAibrix map[int64]uint64 // engine block hash → aibrix prefix hash
	// tokenHashes holds the hash of the tokens alone up to a block, extra keys
	// left out, for the blocks where it differs from engineToAibrix.
	tokenHashes map[int64]uint64
}

// tokenHash returns the hash of the tokens alone up to a block, which is what
// routing records for it, salt aside.
func (m *EngineHashMapping) tokenHash(engineBlockHash int64) (uint64, bool) {
	if hash, ok := m.tokenHashes[engineBlockHash]; ok {
		return hash, true
	}
	hash, ok := m.engineToAibrix[engineBlockHash]
	return hash, ok
}

// record maps a block to its index hash, noting its tokens-only hash if extra
// keys set the two apart.
func (m *EngineHashMapping) record(engineBlockHash int64, aibrixHash, tokenHash uint64) {
	m.engineToAibrix[engineBlockHash] = aibrixHash
	if tokenHash != aibrixHash {
		m.tokenHashes[engineBlockHash] = tokenHash
	}
}

func (m *EngineHashMapping) forget(engineBlockHash int64) {
	delete(m.engineToAibrix, engineBlockHash)
	delete(m.tokenHashes, engineBlockHash)
}

// ContextData holds all data for a specific context with separate locks
type ContextData struct {
	// Separate locks for different data structures
	prefixMu  sync.RWMutex // Protects prefixStore
	mappingMu sync.RWMutex // Protects hashMapping

	// Data structures
	prefixStore *PrefixStore
	hashMapping *EngineHashMapping

	// Eviction tracking (lock-free)
	markedForEviction atomic.Bool

	// blockSize is the byte length of the engine's KV blocks, learned from
	// BlockStored events; 0 until one arrives. Requests must be split into
	// blocks of this size to hash like the engine's blocks.
	blockSize atomic.Int64
	// blockSizeFromMulti is set once blockSize comes from a multi-block event.
	// Guarded by mappingMu.
	blockSizeFromMulti bool
}

// SyncPrefixHashTable is the main structure
type SyncPrefixHashTable struct {
	// Lock-free context map
	contextMap sync.Map // ModelContext → *ContextData

	// Global configuration (read-only after init)
	seed                  uint64
	maxContexts           int
	maxPrefixesPerContext int
	blockSize             int
	evictionInterval      time.Duration
	evictionDuration      time.Duration

	// Global state
	contextCount    atomic.Int32
	evictionRunning atomic.Bool
	evictionNeeded  atomic.Bool // Flag to trigger eviction
	stopCh          chan struct{}
	wg              sync.WaitGroup

	// Reverse index for efficient block removal
	blockIndexMu sync.RWMutex
	blockIndex   map[int64][]ModelContext // engine block hash → contexts using it
}

// NewSyncPrefixHashTable creates a new sync prefix hash table
func NewSyncPrefixHashTable() *SyncPrefixHashTable {
	r := rand.New(rand.NewSource(time.Now().Unix()))
	seed := r.Uint64()

	klog.InfoS("sync_prefix_hash_table_configurations",
		"max_contexts", maxContexts,
		"max_prefixes_per_context", maxPrefixesPerContext,
		"eviction_interval_seconds", evictionInterval,
		"eviction_duration_minutes", evictionDuration,
		"prefix_cache_block_size", prefixCacheBlockSize,
		"seed", seed)

	s := &SyncPrefixHashTable{
		seed:                  seed,
		maxContexts:           maxContexts,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      evictionInterval,
		evictionDuration:      evictionDuration,
		stopCh:                make(chan struct{}),
		blockIndex:            make(map[int64][]ModelContext),
	}

	// Start eviction worker
	s.wg.Add(1)
	go s.evictionWorker()

	return s
}

// Close stops the eviction worker and cleans up resources
func (s *SyncPrefixHashTable) Close() {
	close(s.stopCh)

	// Wait for eviction worker with timeout
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Clean shutdown
	case <-time.After(5 * time.Second):
		klog.Warning("eviction worker shutdown timeout")
	}
}

// MatchPrefix matches the input token prefix if already cached
// returns map[podname]%prefixmatch along with all prefix hashes.
// readyPods may be a shared read-only map (such as PodArray.KeySet) and must not
// be modified.
func (s *SyncPrefixHashTable) MatchPrefix(modelName string, loraID int64, tokens []byte, readyPods map[string]struct{}) (map[string]int, []uint64) {
	return s.MatchPrefixWithCacheSalt(modelName, loraID, "", tokens, readyPods)
}

// MatchPrefixWithCacheSalt is MatchPrefix for a request carrying a cache_salt
// that the engine keys its first block by (vLLM). The salt is folded into the
// first block's hash as ProcessBlockStored does for that block's extra keys, so
// the request matches only blocks stored under the same salt. "" is no salt.
func (s *SyncPrefixHashTable) MatchPrefixWithCacheSalt(modelName string, loraID int64, cacheSalt string, tokens []byte, readyPods map[string]struct{}) (map[string]int, []uint64) {
	ctx := ModelContext{
		ModelName: modelName,
		LoraID:    loraID,
	}

	// Lock-free context lookup
	value, exists := s.contextMap.Load(ctx)
	if !exists {
		return map[string]int{}, s.prefixHashes(tokens, s.blockSize, cacheSalt)
	}

	contextData := value.(*ContextData)

	// Compute hashes outside any lock
	blockSize := int(contextData.blockSize.Load())
	if blockSize == 0 {
		blockSize = s.blockSize
	}
	prefixHashes := s.prefixHashes(tokens, blockSize, cacheSalt)

	// Check if marked for eviction (lock-free)
	if contextData.markedForEviction.Load() {
		return map[string]int{}, prefixHashes
	}

	// Acquire read lock only for prefixStore
	contextData.prefixMu.RLock()
	defer contextData.prefixMu.RUnlock()

	// Sequential prefix matching. A pod scores the share of the prompt's blocks
	// it holds from the start, each block weighted by the fastest tier holding
	// it (issue #2285): a block on GPU counts fully, one only on CPU or STORAGE
	// counts less. A pod stops counting at the first block it lacks, since the
	// engine can only reuse a prefix.
	type podMatch struct {
		blocks int
		weight float64
	}
	matches := map[string]podMatch{}
	prefixStore := contextData.prefixStore
	now := time.Now().Unix()

	for i, prefixHash := range prefixHashes {
		pods, exists := prefixStore.prefixMap[prefixHash]
		if !exists || len(pods) == 0 {
			break
		}

		hasMatch := false
		for podName, podInfo := range pods {
			// Readiness only needs checking at block 0: matches holds just the
			// ready pods that reached this block, and a pod absent from it at a
			// later block reads back as zero blocks, so the check below skips it.
			if i == 0 {
				if _, isReady := readyPods[PodOfSource(podName)]; !isReady {
					continue
				}
			}
			match := matches[podName]
			if match.blocks != i {
				continue
			}
			match.blocks++
			match.weight += podInfo.weight()
			matches[podName] = match
			hasMatch = true
			// A match is genuine use of this pod's cached block: refresh
			// its own access time too, not just the context's. Nothing
			// else does, since a KV event only fires on store/remove, not
			// on every subsequent hit, so without this a pod holding a
			// long-lived, heavily matched block would still look expired
			// to evictExpiredPodsInBatch.
			podInfo.LastAccessTime.Store(now)
		}

		if !hasMatch {
			break
		}
	}

	// Update access time (lock-free)
	prefixStore.lastAccess.Store(now)

	// A pod scores its best data-parallel rank (see DPRankSource). The engine
	// picks the rank, so this is the score of the rank that holds the most.
	prefixMatchPods := make(map[string]int, len(matches))
	for source, match := range matches {
		pod := PodOfSource(source)
		score := int(match.weight * 100 / float64(len(prefixHashes)))
		if current, seen := prefixMatchPods[pod]; !seen || score > current {
			prefixMatchPods[pod] = score
		}
	}

	return prefixMatchPods, prefixHashes
}

// ProcessBlockStored handles BlockStored events
func (s *SyncPrefixHashTable) ProcessBlockStored(event BlockStored) error {
	// Validate input
	if len(event.BlockHashes) == 0 {
		return nil
	}
	if len(event.Tokens) == 0 {
		s.addTierToKnownBlocks(event)
		return nil
	}
	if len(event.BlockHashes) != len(event.Tokens) {
		return fmt.Errorf("block hashes and tokens length mismatch: %d vs %d", len(event.BlockHashes), len(event.Tokens))
	}

	// Validate before creating a context or changing its block size. MessagePack
	// keeps binary prompt embeddings distinct from string cache salts.
	var encodedExtraKeys [][]byte
	n := min(len(event.ExtraKeys), len(event.BlockHashes))
	for i := 0; i < n; i++ {
		keys := blockExtraKeys(event, i)
		if len(keys) == 0 {
			continue
		}
		encoded, err := msgpack.Marshal(keys)
		if err != nil {
			return fmt.Errorf("encode extra keys of engine block %d: %w", event.BlockHashes[i], err)
		}
		if encodedExtraKeys == nil {
			encodedExtraKeys = make([][]byte, n)
		}
		encodedExtraKeys[i] = encoded
	}

	ctx := ModelContext{
		ModelName: event.ModelName,
		LoraID:    event.LoraID,
	}
	if event.LoraName != "" {
		ctx.LoraID = LoraIDFromName(event.LoraName)
	}
	ctx.LoraID = CacheSaltedLoraID(ctx.LoraID, event.CacheSalt)

	// Get or create context data
	contextData := s.getOrCreateContextData(ctx)

	// First, acquire mapping lock to check what needs to be done
	contextData.mappingMu.Lock()
	defer contextData.mappingMu.Unlock()

	// Eviction marks the context before snapshotting its block mappings.
	// A late store must not add reverse-index entries after that snapshot;
	// the context will be deleted, leaving those entries without an owner.
	if contextData.markedForEviction.Load() {
		klog.V(4).InfoS("Skipping block stored event for evicted context",
			"model", ctx.ModelName, "loraID", ctx.LoraID, "blocks", len(event.BlockHashes))
		return nil
	}

	// Only GPU blocks set the size: offload tiers can use larger chunks. Partial-block
	// events (vLLM hybrid models) carry a single short block, so a multi-block
	// event's size wins, and the smaller one if groups differ. Until then the
	// longest single block wins, as a partial block is never the longer one.
	if size := int64(len(event.Tokens[0])); size > 0 && tierOf(event.Medium) == tierGPU {
		current := contextData.blockSize.Load()
		multi := len(event.Tokens) > 1
		fromMulti := contextData.blockSizeFromMulti
		if current == 0 || (multi && (!fromMulti || size < current)) || (!multi && !fromMulti && size > current) {
			contextData.blockSize.Store(size)
			contextData.blockSizeFromMulti = fromMulti || multi
			// Prefixes added with the old size can't match any more; eviction drops them.
			if size != current {
				klog.InfoS("sync prefix index uses the engine block size", "model", event.ModelName,
					"lora_id", event.LoraID, "block_size_bytes", size, "configured_bytes", s.blockSize)
			}
		}
	}

	hashMapping := contextData.hashMapping
	prefixUpdates := make([]struct {
		hash uint64
		pod  string
	}, 0)

	// ParentBlockHash is the parent of the first block only; each later block
	// chains from the one before it, matching GetPrefixHashes. parentTokenHash is
	// the same chain without extra keys.
	parentAibrixHash, parentTokenHash := s.seed, s.seed
	if event.ParentBlockHash != nil {
		ph, exists := hashMapping.engineToAibrix[*event.ParentBlockHash]
		if !exists {
			// Chaining from the seed would index this suffix as a full prefix, so skip it.
			blocksSkippedUnknownParent.WithLabelValues(event.ModelName).Add(float64(len(event.BlockHashes)))
			klog.Warningf("block stored event has unknown parent, skipping: model=%s, lora_id=%d, pod=%s, parent=%d, blocks=%d",
				event.ModelName, event.LoraID, event.SourcePod, *event.ParentBlockHash, len(event.BlockHashes))
			return nil
		}
		parentAibrixHash = ph
		parentTokenHash, _ = hashMapping.tokenHash(*event.ParentBlockHash)
	}

	for i, engineBlockHash := range event.BlockHashes {
		// Check if already exists (idempotent)
		if existingHash, exists := hashMapping.engineToAibrix[engineBlockHash]; exists {
			// Just need to update pod info
			prefixUpdates = append(prefixUpdates, struct {
				hash uint64
				pod  string
			}{existingHash, event.SourcePod})
			parentAibrixHash = existingHash
			parentTokenHash, _ = hashMapping.tokenHash(engineBlockHash)
			continue
		}

		// Compute AIBrix hash
		blockTokens := s.getBlockTokens(event, i)
		aibrixHash, tokenHash := s.chainHashes(parentAibrixHash, parentTokenHash, blockTokens)
		if i < len(encodedExtraKeys) && encodedExtraKeys[i] != nil {
			aibrixHash = s.computeExtraKeysHash(aibrixHash, encodedExtraKeys[i])
		}
		parentAibrixHash, parentTokenHash = aibrixHash, tokenHash

		// Store mapping
		hashMapping.record(engineBlockHash, aibrixHash, tokenHash)

		// Need to update prefix cache
		prefixUpdates = append(prefixUpdates, struct {
			hash uint64
			pod  string
		}{aibrixHash, event.SourcePod})

		// Update reverse index
		s.updateBlockIndex(engineBlockHash, ctx, true)
	}

	// Now update prefix store if needed
	if len(prefixUpdates) > 0 {
		contextData.prefixMu.Lock()
		defer contextData.prefixMu.Unlock()

		prefixStore := contextData.prefixStore
		tier := tierBit(event.Medium, event.GroupIdx)
		for _, update := range prefixUpdates {
			s.addPrefixToPodLocked(prefixStore, update.hash, update.pod, tier)
		}
		// A context fed only by KV events (no AddPrefix/MatchPrefix caller)
		// still needs its own lastAccess refreshed, or enforceContextLimit
		// ranks it as idle since creation and evicts it first regardless of
		// how much real traffic it is carrying.
		prefixStore.lastAccess.Store(time.Now().Unix())
	}

	return nil
}

// addTierToKnownBlocks handles a BlockStored event that carries no tokens, as
// vLLM's offloading connector sends for a block it copies to CPU or storage
// unless self_describing_kv_events is set: only the block hash and the tier.
// Without tokens the block's prefix hash cannot be computed, so the tier is
// added only to blocks the index already holds, typically from the GPU store
// of the same block; other blocks are left out. Like BlockRemoved, the event
// does not name the adapter, so each block is found in every context of the
// model that indexed it.
func (s *SyncPrefixHashTable) addTierToKnownBlocks(event BlockStored) {
	byContext := make(map[ModelContext][]int64)
	s.blockIndexMu.RLock()
	for _, engineBlockHash := range event.BlockHashes {
		for _, ctx := range s.blockIndex[engineBlockHash] {
			if ctx.ModelName == event.ModelName {
				byContext[ctx] = append(byContext[ctx], engineBlockHash)
			}
		}
	}
	s.blockIndexMu.RUnlock()

	tier := tierBit(event.Medium, event.GroupIdx)
	for ctx, blockHashes := range byContext {
		value, exists := s.contextMap.Load(ctx)
		if !exists {
			continue
		}
		contextData := value.(*ContextData)
		if contextData.markedForEviction.Load() {
			continue
		}

		contextData.mappingMu.Lock()
		contextData.prefixMu.Lock()
		prefixStore := contextData.prefixStore
		for _, engineBlockHash := range blockHashes {
			if aibrixHash, ok := contextData.hashMapping.engineToAibrix[engineBlockHash]; ok {
				s.addPrefixToPodLocked(prefixStore, aibrixHash, event.SourcePod, tier)
			}
		}
		prefixStore.lastAccess.Store(time.Now().Unix())
		contextData.prefixMu.Unlock()
		contextData.mappingMu.Unlock()
	}
}

// ProcessBlockRemoved handles BlockRemoved events
func (s *SyncPrefixHashTable) ProcessBlockRemoved(event BlockRemoved) error {
	if len(event.BlockHashes) == 0 {
		return nil
	}

	// BlockRemoved does not name the adapter, so remove each block from every
	// context of the model that indexed it: the base model and its adapters.
	byContext := make(map[ModelContext][]int64)
	s.blockIndexMu.RLock()
	for _, engineBlockHash := range event.BlockHashes {
		for _, ctx := range s.blockIndex[engineBlockHash] {
			if ctx.ModelName == event.ModelName {
				byContext[ctx] = append(byContext[ctx], engineBlockHash)
			}
		}
	}
	s.blockIndexMu.RUnlock()

	for ctx, blockHashes := range byContext {
		s.removeBlocksFromContext(ctx, blockHashes, event)
	}
	return nil
}

func (s *SyncPrefixHashTable) removeBlocksFromContext(ctx ModelContext, blockHashes []int64, event BlockRemoved) {
	value, exists := s.contextMap.Load(ctx)
	if !exists {
		return
	}

	contextData := value.(*ContextData)
	if contextData.markedForEviction.Load() {
		return
	}

	// First, resolve the affected prefixes using the mapping lock. The mapping
	// can only be dropped once no pod holds the block, so resolve without
	// mutating here.
	contextData.mappingMu.Lock()
	defer contextData.mappingMu.Unlock()

	toRemove := make(map[uint64][]int64) // aibrix prefix hash → engine block hashes
	for _, engineBlockHash := range blockHashes {
		if aibrixHash, exists := contextData.hashMapping.engineToAibrix[engineBlockHash]; exists {
			toRemove[aibrixHash] = append(toRemove[aibrixHash], engineBlockHash)
		}
	}
	if len(toRemove) == 0 {
		return
	}

	// Then update prefix store, clearing only the tier and KV-cache group the
	// removal names on the pod that reported it. The pod keeps the prefix while
	// another tier or group still holds it, e.g. the CPU copy after the GPU one
	// is evicted. An empty SourcePod means the caller did not scope the event,
	// so drop the whole entry as before.
	if event.SourcePod == "" {
		klog.Warningf("block removed event has no source pod, evicting prefixes for every pod: model=%s, lora_id=%d, block_hashes=%d",
			ctx.ModelName, ctx.LoraID, len(blockHashes))
	}
	orphaned := make([]int64, 0, len(blockHashes))
	tier := tierBit(event.Medium, event.GroupIdx)
	contextData.prefixMu.Lock()
	prefixStore := contextData.prefixStore
	prefixStore.lastAccess.Store(time.Now().Unix())
	for aibrixHash, engineBlockHashes := range toRemove {
		pods, exists := prefixStore.prefixMap[aibrixHash]
		if exists && event.SourcePod != "" {
			if podInfo, ok := pods[event.SourcePod]; ok {
				podInfo.tiers &^= tier
				if podInfo.tiers == 0 {
					delete(pods, event.SourcePod)
				}
			}
			if len(pods) > 0 {
				continue
			}
		}
		if exists {
			delete(prefixStore.prefixMap, aibrixHash)
			prefixStore.totalPrefixes--
		}
		orphaned = append(orphaned, engineBlockHashes...)
	}
	// The pod is done with these blocks, so what only routing recorded for their
	// tokens is stale too: routing does not see the images or prompt embeds the
	// engine keys a block by, and older engines do not publish cache_salt.
	for _, engineBlockHash := range blockHashes {
		tokenHash, exists := contextData.hashMapping.tokenHash(engineBlockHash)
		if !exists {
			continue
		}
		prefixStore.dropRoutedLocked(tokenHash, event.SourcePod, tier)
		for salted := range prefixStore.salted[tokenHash] {
			prefixStore.dropRoutedLocked(salted, event.SourcePod, tier)
		}
	}
	contextData.prefixMu.Unlock()

	// Finally drop the mappings no pod references any more
	for _, engineBlockHash := range orphaned {
		contextData.hashMapping.forget(engineBlockHash)
		// Update reverse index
		s.updateBlockIndex(engineBlockHash, ctx, false)
	}
}

// dropRoutedLocked removes one tier from source's entry for a prefix only
// routing recorded; an entry an engine reported is left to its own removal. An
// empty source drops every such entry of the prefix. Callers hold prefixMu.
func (p *PrefixStore) dropRoutedLocked(prefixHash uint64, source string, tier uint64) {
	pods, exists := p.prefixMap[prefixHash]
	if !exists {
		return
	}
	for podName, podInfo := range pods {
		if podInfo.reported || (source != "" && podName != source) {
			continue
		}
		if source != "" {
			podInfo.tiers &^= tier
			if podInfo.tiers != 0 {
				continue
			}
		}
		delete(pods, podName)
	}
	if len(pods) == 0 {
		delete(p.prefixMap, prefixHash)
		p.totalPrefixes--
	}
}

// ProcessAllBlocksCleared handles AllBlocksCleared events (placeholder implementation)
func (s *SyncPrefixHashTable) ProcessAllBlocksCleared(event AllBlocksCleared) error {
	// Empty implementation as per requirements
	return nil
}

// AddPrefix adds prefix hashes for a specific model/lora context and pod.
// The medium is unknown here (callers without tier information), so entries
// are stored as unspecified, which scores as a full-strength GPU hit for
// backward compatibility.
func (s *SyncPrefixHashTable) AddPrefix(modelName string, loraID int64, podName string, prefixHashes []uint64) error {
	return s.AddPrefixWithMedium(modelName, loraID, podName, "", prefixHashes)
}

// AddPrefixWithMedium is AddPrefix with the storage tier the pod holds the
// prefixes on. The tier is added to the ones recorded per (prefix, pod) so
// MatchPrefix can score non-GPU prefixes lower.
func (s *SyncPrefixHashTable) AddPrefixWithMedium(modelName string, loraID int64, podName, medium string, prefixHashes []uint64) error {
	ctx := ModelContext{
		ModelName: modelName,
		LoraID:    loraID,
	}

	// Get or create context (mostly lock-free)
	contextData := s.getOrCreateContextData(ctx)

	// Lock only prefixStore
	contextData.prefixMu.Lock()
	defer contextData.prefixMu.Unlock()

	prefixStore := contextData.prefixStore
	now := time.Now().Unix()
	tier := tierBit(medium, -1)

	// Update access time
	prefixStore.lastAccess.Store(now)

	// Batch update prefixes
	for _, prefixHash := range prefixHashes {
		pods, exists := prefixStore.prefixMap[prefixHash]
		if !exists {
			if prefixStore.totalPrefixes >= int64(s.maxPrefixesPerContext) {
				continue
			}
			pods = make(map[string]*PodInfo)
			prefixStore.prefixMap[prefixHash] = pods
			prefixStore.totalPrefixes++
		}

		// Update pod info
		if podInfo, exists := pods[podName]; exists {
			podInfo.LastAccessTime.Store(now)
			podInfo.tiers |= tier
		} else {
			pods[podName] = &PodInfo{
				SourcePod: podName,
				tiers:     tier,
			}
			pods[podName].LastAccessTime.Store(now)
		}
	}

	return nil
}

// AddRoutedPrefix is AddPrefix for the pod a request was routed to. cacheSalt is
// the salt hashed into prefixHashes (see MatchPrefixWithCacheSalt), "" for none,
// and tokens are the request's. A salted entry is also linked to the hash of its
// tokens alone, which is how a BlockRemoved finds it when the engine does not
// publish the salt (vLLM before 0.17.0) or keyed the block by more than the salt.
func (s *SyncPrefixHashTable) AddRoutedPrefix(modelName string, loraID int64, podName, cacheSalt string, tokens []byte, prefixHashes []uint64) error {
	if err := s.AddPrefix(modelName, loraID, podName, prefixHashes); err != nil || cacheSalt == "" {
		return err
	}

	contextData := s.getOrCreateContextData(ModelContext{ModelName: modelName, LoraID: loraID})
	blockSize := int(contextData.blockSize.Load())
	if blockSize == 0 {
		blockSize = s.blockSize
	}
	tokenHashes := s.prefixHashes(tokens, blockSize, "")

	contextData.prefixMu.Lock()
	defer contextData.prefixMu.Unlock()
	prefixStore := contextData.prefixStore
	for i, salted := range prefixHashes[:min(len(prefixHashes), len(tokenHashes))] {
		if podInfo, ok := prefixStore.prefixMap[salted][podName]; !ok || podInfo.reported {
			continue
		}
		if prefixStore.salted == nil {
			prefixStore.salted = make(map[uint64]map[uint64]struct{})
		}
		if prefixStore.salted[tokenHashes[i]] == nil {
			prefixStore.salted[tokenHashes[i]] = make(map[uint64]struct{})
		}
		prefixStore.salted[tokenHashes[i]][salted] = struct{}{}
	}
	return nil
}

// RemovePrefix removes a pod, and each of its data-parallel ranks (see
// DPRankSource), from all prefix entries of the model. Callers drop a pod whose
// whole cache is gone, so the pod is removed from the model's adapter contexts
// too, whatever loraID is passed.
func (s *SyncPrefixHashTable) RemovePrefix(modelName string, loraID int64, podName string) error {
	s.pruneModel(modelName, func(source string) bool { return PodOfSource(source) == podName })
	return nil
}

// RemoveSource removes one index source, a pod's data-parallel rank (see
// DPRankSource), from all prefix entries of the model, as RemovePrefix does for
// a whole pod. The pod's other ranks keep their entries, so a rank that cleared
// its cache does not take the credit of its siblings with it. Rank 0's source
// is the pod key, which here means rank 0 alone.
func (s *SyncPrefixHashTable) RemoveSource(modelName string, loraID int64, source string) error {
	s.pruneModel(modelName, func(held string) bool { return held == source })
	return nil
}

// pruneModel runs pruneSourcesFromContext on every context of the model.
func (s *SyncPrefixHashTable) pruneModel(modelName string, drop func(source string) bool) {
	s.contextMap.Range(func(key, value any) bool {
		ctx := key.(ModelContext)
		if ctx.ModelName == modelName {
			s.pruneSourcesFromContext(ctx, value.(*ContextData), drop)
		}
		return true
	})
}

// pruneSourcesFromContext removes the sources drop selects from every prefix of
// one context and drops the engine-block mappings of the prefixes they were the
// last holders of.
// The mapping and reverse index are part of the same invariant as
// ProcessBlockRemoved: once no pod holds a block, no context block entry may
// keep referencing it.
func (s *SyncPrefixHashTable) pruneSourcesFromContext(ctx ModelContext, contextData *ContextData, drop func(source string) bool) {
	contextData.mappingMu.Lock()
	defer contextData.mappingMu.Unlock()

	orphaned := make(map[uint64]struct{})
	contextData.prefixMu.Lock()
	prefixStore := contextData.prefixStore
	for prefixHash, pods := range prefixStore.prefixMap {
		held := false
		for source := range pods {
			if drop(source) {
				delete(pods, source)
				held = true
			}
		}
		if !held {
			continue
		}
		if len(pods) == 0 {
			delete(prefixStore.prefixMap, prefixHash)
			prefixStore.totalPrefixes--
			orphaned[prefixHash] = struct{}{}
		}
	}
	contextData.prefixMu.Unlock()

	s.dropOrphanedBlocks(ctx, contextData, orphaned)
}

// dropOrphanedBlocks deletes the engine-to-aibrix mappings whose aibrix prefix
// no pod holds any more, and mirrors that removal into the reverse index.
// Callers hold mappingMu.
func (s *SyncPrefixHashTable) dropOrphanedBlocks(
	ctx ModelContext,
	contextData *ContextData,
	orphaned map[uint64]struct{},
) {
	if len(orphaned) == 0 {
		return
	}
	blocks := make([]int64, 0)
	for engineBlockHash, aibrixHash := range contextData.hashMapping.engineToAibrix {
		if _, gone := orphaned[aibrixHash]; !gone {
			continue
		}
		contextData.hashMapping.forget(engineBlockHash)
		blocks = append(blocks, engineBlockHash)
	}
	s.removeBlockIndexEntries(ctx, blocks)
}

// removeBlockIndexEntries deletes ctx from the reverse-index entries of blocks
// under a single lock acquisition, so a bulk pod or context removal does not
// take and release blockIndexMu once per block.
func (s *SyncPrefixHashTable) removeBlockIndexEntries(ctx ModelContext, blocks []int64) {
	if len(blocks) == 0 {
		return
	}
	s.blockIndexMu.Lock()
	defer s.blockIndexMu.Unlock()
	for _, blockHash := range blocks {
		contexts := s.blockIndex[blockHash]
		for i, existingCtx := range contexts {
			if existingCtx != ctx {
				continue
			}
			contexts = append(contexts[:i], contexts[i+1:]...)
			if len(contexts) == 0 {
				delete(s.blockIndex, blockHash)
			} else {
				s.blockIndex[blockHash] = contexts
			}
			break
		}
	}
}

// GetPrefixHashes computes prefix hashes for given tokens
func (s *SyncPrefixHashTable) GetPrefixHashes(tokens []byte) []uint64 {
	return s.prefixHashes(tokens, s.blockSize, "")
}

func (s *SyncPrefixHashTable) prefixHashes(tokens []byte, blockSize int, cacheSalt string) []uint64 {
	numBlocks := len(tokens) / blockSize
	prefixHashes := make([]uint64, 0, numBlocks)
	digest := xxhash.NewWithSeed(s.seed)

	// Use seed as the initial parent hash (equivalent to NONE_HASH in Python)
	parentHash := s.seed

	var parentHashBytes [8]byte

	for i := 0; i < len(tokens); i += blockSize {
		end := i + blockSize
		if end > len(tokens) {
			// Don't hash incomplete blocks
			break
		}

		// Reset digest for new block
		digest.ResetWithSeed(s.seed)

		// Write parent hash first (as 8 bytes)
		binary.LittleEndian.PutUint64(parentHashBytes[:], parentHash)
		_, _ = digest.Write(parentHashBytes[:])

		// Write current block tokens
		_, _ = digest.Write(tokens[i:end])

		// Compute hash for this block
		currentHash := digest.Sum64()
		if i == 0 && cacheSalt != "" {
			encoded, _ := msgpack.Marshal([]interface{}{cacheSalt}) // a string always encodes
			currentHash = s.computeExtraKeysHash(currentHash, encoded)
		}
		prefixHashes = append(prefixHashes, currentHash)

		// Update parent hash for next iteration
		parentHash = currentHash
	}
	return prefixHashes
}

// Helper methods

// getOrCreateContextData returns existing or creates new context data
func (s *SyncPrefixHashTable) getOrCreateContextData(ctx ModelContext) *ContextData {
	// Fast path: load existing
	if value, exists := s.contextMap.Load(ctx); exists {
		return value.(*ContextData)
	}

	// Slow path: create new
	newContextData := &ContextData{
		prefixStore: &PrefixStore{
			prefixMap:     make(map[uint64]map[string]*PodInfo),
			createTime:    time.Now(),
			totalPrefixes: 0,
		},
		hashMapping: &EngineHashMapping{
			engineToAibrix: make(map[int64]uint64),
			tokenHashes:    make(map[int64]uint64),
		},
	}
	newContextData.prefixStore.lastAccess.Store(time.Now().Unix())

	// LoadOrStore ensures only one creation succeeds
	actual, loaded := s.contextMap.LoadOrStore(ctx, newContextData)
	if !loaded {
		// We created it
		currentCount := s.contextCount.Add(1)

		// Check limit
		if int(currentCount) > s.maxContexts {
			// Mark for eviction in background
			s.scheduleEviction()
		}
	}

	return actual.(*ContextData)
}

// computeHash computes hash given parent hash and tokens
func (s *SyncPrefixHashTable) computeHash(parentHash uint64, blockTokens []byte) uint64 {
	digest := xxhash.NewWithSeed(s.seed)
	var parentHashBytes [8]byte
	binary.LittleEndian.PutUint64(parentHashBytes[:], parentHash)
	_, _ = digest.Write(parentHashBytes[:])
	_, _ = digest.Write(blockTokens)
	return digest.Sum64()
}

// chainHashes hashes a block's tokens onto both parent chains, the index's and
// the tokens-only one, which part at the first block with extra keys.
func (s *SyncPrefixHashTable) chainHashes(parentHash, parentTokenHash uint64, blockTokens []byte) (uint64, uint64) {
	hash := s.computeHash(parentHash, blockTokens)
	if parentTokenHash == parentHash {
		return hash, hash
	}
	return hash, s.computeHash(parentTokenHash, blockTokens)
}

// blockExtraKeys returns the inputs the engine hashed into block i besides its
// tokens, without the adapter name (vLLM lists it first): adapter blocks are
// already indexed in their own context.
func blockExtraKeys(event BlockStored, i int) []interface{} {
	if i >= len(event.ExtraKeys) {
		return nil
	}
	keys := event.ExtraKeys[i]
	if event.LoraName != "" && len(keys) > 0 && keys[0] == event.LoraName {
		keys = keys[1:]
	}
	return keys
}

// computeExtraKeysHash folds a block's MessagePack-encoded extra keys into its hash, so
// blocks the engine keyed by a multimodal item, cache_salt or prompt embeds are
// not found by tokens alone. Later blocks chain from the result, as they do in
// the engine.
func (s *SyncPrefixHashTable) computeExtraKeysHash(blockHash uint64, encodedExtraKeys []byte) uint64 {
	digest := xxhash.NewWithSeed(s.seed)
	var blockHashBytes [8]byte
	binary.LittleEndian.PutUint64(blockHashBytes[:], blockHash)
	_, _ = digest.Write(blockHashBytes[:])
	_, _ = digest.Write(encodedExtraKeys)
	return digest.Sum64()
}

// addPrefixToPodLocked adds or updates pod info for a prefix an engine event
// reported and records that the given tier bit holds it (caller must hold lock)
func (s *SyncPrefixHashTable) addPrefixToPodLocked(prefixStore *PrefixStore, prefixHash uint64, podName string, tier uint64) {
	now := time.Now().Unix()

	pods, exists := prefixStore.prefixMap[prefixHash]
	if !exists {
		pods = make(map[string]*PodInfo)
		prefixStore.prefixMap[prefixHash] = pods
		prefixStore.totalPrefixes++
	}

	if podInfo, exists := pods[podName]; exists {
		podInfo.LastAccessTime.Store(now)
		podInfo.tiers |= tier
		podInfo.reported = true
	} else {
		pods[podName] = &PodInfo{
			SourcePod: podName,
			tiers:     tier,
			reported:  true,
		}
		pods[podName].LastAccessTime.Store(now)
	}
}

// tierBit returns the PodInfo.tiers bit of a storage tier in a KV-cache
// group. An unspecified group (-1) is group 0.
func tierBit(medium string, groupIdx int64) uint64 {
	tier := tierOf(medium)
	var group int64
	if groupIdx > 0 {
		group = groupIdx % maxTrackedGroups
	}
	return uint64(1) << (uint(group)*numTiers + uint(tier))
}

// tierOf returns the tier of a medium name, ignoring case: publishers do not
// all spell it in upper case.
func tierOf(medium string) int {
	switch strings.ToUpper(strings.TrimSpace(medium)) {
	case "", MediumGPU:
		return tierGPU
	case MediumCPU, "CPU_PINNED": // SGLang's name for host memory
		return tierCPU
	case MediumStorage, "DISK", "EXTERNAL": // SGLang's disk tier and its shared/remote pool
		return tierStorage
	}
	return tierOther
}

// weight returns the routing score weight of the fastest tier holding the
// prefix on this pod, in any KV-cache group.
func (p *PodInfo) weight() float64 {
	switch {
	case p.tiers&(tierMask<<tierGPU|tierMask<<tierOther) != 0:
		return mediumWeight(MediumGPU)
	case p.tiers&(tierMask<<tierCPU) != 0:
		return mediumWeight(MediumCPU)
	case p.tiers&(tierMask<<tierStorage) != 0:
		return mediumWeight(MediumStorage)
	default:
		return 0
	}
}

// mediumWeight returns the routing score weight for a storage tier. Entries
// without tier information (empty medium, e.g. from older vLLM or the plain
// AddPrefix path) score at full strength to preserve legacy behavior.
func mediumWeight(medium string) float64 {
	switch tierOf(medium) {
	case tierCPU:
		return 0.5
	case tierStorage:
		return 0.25
	default:
		return 1.0
	}
}

// getBlockTokens extracts tokens for a specific block
func (s *SyncPrefixHashTable) getBlockTokens(event BlockStored, index int) []byte {
	if index < len(event.Tokens) {
		return event.Tokens[index]
	}
	return []byte{}
}

// scheduleEviction triggers an eviction check
func (s *SyncPrefixHashTable) scheduleEviction() {
	// Set flag to trigger immediate eviction
	s.evictionNeeded.Store(true)
}

// Eviction methods

// evictionWorker runs the background eviction process
func (s *SyncPrefixHashTable) evictionWorker() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.evictionInterval)
	defer ticker.Stop()

	checkTicker := time.NewTicker(1 * time.Second) // Check for immediate eviction
	defer checkTicker.Stop()

	for {
		select {
		case <-ticker.C:
			s.performEviction()
		case <-checkTicker.C:
			// Check if immediate eviction needed
			if s.evictionNeeded.CompareAndSwap(true, false) {
				s.performEviction()
			}
		case <-s.stopCh:
			return
		}
	}
}

// performEviction executes the eviction logic
func (s *SyncPrefixHashTable) performEviction() {
	// Skip if already running
	if !s.evictionRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.evictionRunning.Store(false)

	now := time.Now().Unix()
	expiredBefore := now - int64(s.evictionDuration.Seconds())

	// Phase 1: Mark contexts for eviction (lock-free)
	type evictionCandidate struct {
		key         ModelContext
		contextData *ContextData
	}
	evictionCandidates := make([]evictionCandidate, 0)

	s.contextMap.Range(func(key, value interface{}) bool {
		ctx := key.(ModelContext)
		contextData := value.(*ContextData)
		lastAccess := contextData.prefixStore.lastAccess.Load()

		if lastAccess < expiredBefore {
			contextData.markedForEviction.Store(true)
			evictionCandidates = append(evictionCandidates, evictionCandidate{key: ctx, contextData: contextData})
		}

		return true
	})

	// Phase 2: Remove marked contexts
	for _, candidate := range evictionCandidates {
		s.dropContextBlockIndex(candidate.key, candidate.contextData)
		s.contextMap.Delete(candidate.key)
		s.contextCount.Add(-1)
	}

	// Phase 2.5: enforce the context count cap on whatever remains. Phase 1/2
	// only remove contexts that have been idle past evictionDuration, so a
	// count over maxContexts made entirely of active contexts is otherwise
	// never trimmed.
	if excess := int(s.contextCount.Load()) - s.maxContexts; excess > 0 {
		s.enforceContextLimit(excess)
	}

	// Phase 3: clean up expired pods within active (non-evicted) contexts, in
	// batches so one eviction pass does not hold every context's prefixMu at
	// once.
	activeContexts := make([]evictionContext, 0, evictionBatchSize)
	s.contextMap.Range(func(key, value interface{}) bool {
		contextData := value.(*ContextData)
		if contextData.markedForEviction.Load() {
			return true // Skip contexts Phase 2 already removed.
		}

		activeContexts = append(activeContexts, evictionContext{
			ctx:  key.(ModelContext),
			data: contextData,
		})
		if len(activeContexts) >= evictionBatchSize {
			s.evictExpiredPodsInBatch(activeContexts, expiredBefore)
			activeContexts = activeContexts[:0]
		}
		return true
	})
	if len(activeContexts) > 0 {
		s.evictExpiredPodsInBatch(activeContexts, expiredBefore)
	}
}

// evictionContext identifies a context included in a pod eviction batch.
type evictionContext struct {
	ctx  ModelContext
	data *ContextData
}

// evictExpiredPodsInBatch removes idle routing entries. Idle time does not
// prove that the engine released a block: the router may AddPrefix again
// without a new BlockStored event. Keep its engine mapping so a later
// BlockRemoved can still find it; confirmed removals and context eviction
// reclaim those mappings.
func (s *SyncPrefixHashTable) evictExpiredPodsInBatch(contexts []evictionContext, expiredBefore int64) {
	for _, entry := range contexts {
		contextData := entry.data
		contextData.prefixMu.Lock()
		prefixStore := contextData.prefixStore

		for prefixHash, pods := range prefixStore.prefixMap {
			for podName, podInfo := range pods {
				if podInfo.LastAccessTime.Load() < expiredBefore {
					delete(pods, podName)
				}
			}
			if len(pods) == 0 {
				delete(prefixStore.prefixMap, prefixHash)
				prefixStore.totalPrefixes--
			}
		}
		// Links to salted entries that are gone, by expiry or removal.
		for tokenHash, salted := range prefixStore.salted {
			for hash := range salted {
				if _, held := prefixStore.prefixMap[hash]; !held {
					delete(salted, hash)
				}
			}
			if len(salted) == 0 {
				delete(prefixStore.salted, tokenHash)
			}
		}
		contextData.prefixMu.Unlock()
	}
}

// enforceContextLimit removes oldest contexts to stay within limit
func (s *SyncPrefixHashTable) enforceContextLimit(excess int) {
	type contextAge struct {
		key         ModelContext
		contextData *ContextData
		lastAccess  int64
	}

	// contextCount is maintained separately from contextMap (Add/-1 pairs
	// around each insert/delete), so it can be briefly out of step with the
	// map's actual size, and a negative value would panic make's cap
	// argument. A nil slice growing through append sidesteps both: it never
	// panics, and it costs no more than a correctly-sized preallocation would
	// have, since every active context is appended before any are dropped.
	var ages []contextAge

	// Collect context ages
	s.contextMap.Range(func(key, value interface{}) bool {
		ctx := key.(ModelContext)
		contextData := value.(*ContextData)
		if !contextData.markedForEviction.Load() {
			ages = append(ages, contextAge{
				key:         ctx,
				contextData: contextData,
				lastAccess:  contextData.prefixStore.lastAccess.Load(),
			})
		}
		return true
	})

	// Sort by age (oldest first)
	sort.Slice(ages, func(i, j int) bool {
		return ages[i].lastAccess < ages[j].lastAccess
	})

	// Remove oldest contexts
	removed := 0
	for _, age := range ages {
		if removed >= excess {
			break
		}
		age.contextData.markedForEviction.Store(true)
		s.dropContextBlockIndex(age.key, age.contextData)
		s.contextMap.Delete(age.key)
		s.contextCount.Add(-1)
		removed++
	}
}

// dropContextBlockIndex removes every blockIndex entry that points at ctx, as
// ProcessBlockRemoved already does per block when a pod's last hold on it is
// released. A whole-context eviction (idle Phase 2, or the maxContexts cap in
// enforceContextLimit) skipped this before, so blockIndex kept a ctx entry
// for every engine block hash the context had ever seen, and repeated
// evict-recreate churn on one (model, lora) pair grew it without bound.
func (s *SyncPrefixHashTable) dropContextBlockIndex(ctx ModelContext, contextData *ContextData) {
	contextData.mappingMu.RLock()
	engineBlockHashes := make([]int64, 0, len(contextData.hashMapping.engineToAibrix))
	for engineBlockHash := range contextData.hashMapping.engineToAibrix {
		engineBlockHashes = append(engineBlockHashes, engineBlockHash)
	}
	contextData.mappingMu.RUnlock()

	for _, engineBlockHash := range engineBlockHashes {
		s.updateBlockIndex(engineBlockHash, ctx, false)
	}
}

// updateBlockIndex updates the reverse index for block to context mapping
func (s *SyncPrefixHashTable) updateBlockIndex(blockHash int64, ctx ModelContext, add bool) {
	s.blockIndexMu.Lock()
	defer s.blockIndexMu.Unlock()

	if add {
		contexts := s.blockIndex[blockHash]
		// Check if already exists
		for _, existingCtx := range contexts {
			if existingCtx == ctx {
				return
			}
		}
		s.blockIndex[blockHash] = append(contexts, ctx)
	} else {
		contexts := s.blockIndex[blockHash]
		for i, existingCtx := range contexts {
			if existingCtx == ctx {
				// Remove this context
				s.blockIndex[blockHash] = append(contexts[:i], contexts[i+1:]...)
				if len(s.blockIndex[blockHash]) == 0 {
					delete(s.blockIndex, blockHash)
				}
				break
			}
		}
	}
}
