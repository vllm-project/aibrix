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

// Package prefixsync synchronizes the gateway's prefix hash table across replicas.
package prefixsync

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"k8s.io/klog/v2"
)

const (
	defaultKeyPrefix       = "aibrix"
	defaultSyncPeriod      = 10 * time.Second
	defaultRecordTTL       = 2 * time.Minute  // default TTL per block key (SETEX); override with withRecordTTL
	defaultStopWaitTimeout = 90 * time.Second // max time Stop() waits for syncLoop to exit after signaling stop
	setexChunkSize         = 25               // batch size for pipeline SETEX (~20-30)
	mgetBatchSize          = 200              // batch size for MGET when pulling
	scanCount              = 500              // SCAN COUNT hint per iteration
	opTimeout              = 30 * time.Second
	maxBackoff             = 1 * time.Minute
)

// PrefixCacheSync periodically merges remote blocks and publishes local changes.
type PrefixCacheSync struct {
	client          *redis.Client
	table           *prefixcacheindexer.PrefixHashTable
	keyPrefix       string
	syncPeriod      time.Duration
	opTimeout       time.Duration
	recordTTL       time.Duration
	stopWaitTimeout time.Duration
	setexChunkSize  int
	mgetBatchSize   int
	stopCh          chan struct{}
	startOnce       sync.Once
	stopOnce        sync.Once
	done            chan struct{}
}

// option configures PrefixCacheSync.
type option func(*PrefixCacheSync)

// withKeyPrefix sets the Redis key prefix (default "aibrix").
func withKeyPrefix(prefix string) option {
	return func(r *PrefixCacheSync) {
		r.keyPrefix = prefix
	}
}

// withSyncPeriod sets the interval for periodic sync (default 10s).
func withSyncPeriod(d time.Duration) option {
	return func(r *PrefixCacheSync) {
		r.syncPeriod = d
	}
}

// withSetexChunkSize sets the pipeline chunk size for SETEX writes; if <=0, default is used.
func withSetexChunkSize(n int) option {
	return func(r *PrefixCacheSync) {
		if n > 0 {
			r.setexChunkSize = n
		}
	}
}

// withMGetBatchSize sets the batch size for MGET during Pull; if <=0, default is used.
func withMGetBatchSize(n int) option {
	return func(r *PrefixCacheSync) {
		if n > 0 {
			r.mgetBatchSize = n
		}
	}
}

// withRecordTTL sets the per-block SETEX TTL (default 2 minutes). Values <= 0 are ignored.
func withRecordTTL(d time.Duration) option {
	return func(r *PrefixCacheSync) {
		if d > 0 {
			r.recordTTL = d
		}
	}
}

// withStopWaitTimeout sets how long Stop() waits for the background sync loop to exit
// after closing the stop channel (default 90s). Values <= 0 use the default.
func withStopWaitTimeout(d time.Duration) option {
	return func(r *PrefixCacheSync) {
		if d > 0 {
			r.stopWaitTimeout = d
		}
	}
}

// New enables dirty tracking on the shared prefix table before routing starts.
func New(client *redis.Client, table *prefixcacheindexer.PrefixHashTable, opts ...option) *PrefixCacheSync {
	table.EnableDeltaSync()
	r := &PrefixCacheSync{
		client:          client,
		table:           table,
		keyPrefix:       defaultKeyPrefix,
		syncPeriod:      utils.LoadEnvDuration("AIBRIX_PREFIX_CACHE_SYNC_PERIOD", defaultSyncPeriod),
		opTimeout:       opTimeout,
		recordTTL:       defaultRecordTTL,
		stopWaitTimeout: defaultStopWaitTimeout,
		setexChunkSize:  setexChunkSize,
		mgetBatchSize:   mgetBatchSize,
		stopCh:          make(chan struct{}),
		done:            make(chan struct{}),
	}
	for _, opt := range opts {
		opt(r)
	}
	// Keep the hash tag and decimal block IDs compatible with older gateways.
	r.keyPrefix += ":{prefixcache}:e:"
	return r
}

func (r *PrefixCacheSync) pullBatch(ctx context.Context, keys []string) error {
	values, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return fmt.Errorf("prefix cache MGET: %w", err)
	}
	for i, value := range values {
		data, ok := value.(string)
		if !ok {
			continue // key expired between SCAN and MGET
		}
		id := strings.TrimPrefix(keys[i], r.keyPrefix)
		hash, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			klog.V(4).InfoS("Invalid prefix cache block ID", "id", id, "err", err)
			continue
		}
		var delta prefixcacheindexer.BlockDelta
		if err := json.Unmarshal([]byte(data), &delta); err != nil {
			klog.V(4).InfoS("Invalid prefix cache block", "id", id, "err", err)
			continue
		}
		delta.Hash = hash
		r.table.ApplyRemote(delta)
	}
	return nil
}

func (r *PrefixCacheSync) pull(ctx context.Context) error {
	batch := make([]string, 0, r.mgetBatchSize)
	pullStart := time.Now()
	totalKeys := 0
	iter := r.client.Scan(ctx, 0, r.keyPrefix+"*", scanCount).Iterator()
	for iter.Next(ctx) {
		batch = append(batch, iter.Val())
		if len(batch) == r.mgetBatchSize {
			if err := r.pullBatch(ctx, batch); err != nil {
				return err
			}
			totalKeys += len(batch)
			batch = batch[:0]
		}
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("prefix cache SCAN: %w", err)
	}
	if len(batch) > 0 {
		totalKeys += len(batch)
		if err := r.pullBatch(ctx, batch); err != nil {
			return err
		}
	}
	klog.V(4).InfoS("prefix cache sync pull complete", "keys", totalKeys, "duration", time.Since(pullStart))
	return nil
}

func (r *PrefixCacheSync) push(ctx context.Context) error {
	batch, err := r.table.PendingDeltas(ctx)
	if err != nil {
		return err
	}
	if len(batch.Blocks) > 0 {
		pipe := r.client.Pipeline()
		for i, block := range batch.Blocks {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := json.Marshal(block)
			if err != nil {
				return fmt.Errorf("encode prefix block %d: %w", block.Hash, err)
			}
			key := r.keyPrefix + strconv.FormatUint(block.Hash, 10)
			pipe.SetEx(ctx, key, data, r.recordTTL)
			if pipe.Len() == r.setexChunkSize || i == len(batch.Blocks)-1 {
				if _, err := pipe.Exec(ctx); err != nil {
					return fmt.Errorf("prefix cache SETEX: %w", err)
				}
			}
		}
		klog.V(4).InfoS("prefix cache sync pushed delta", "updated", len(batch.Blocks))
	}
	r.table.AckDeltas(batch)
	return nil
}

// Start starts one background loop, even if called repeatedly.
func (r *PrefixCacheSync) Start() {
	r.startOnce.Do(func() {
		klog.InfoS("prefix cache sync started", "syncPeriod", r.syncPeriod)
		go func() {
			defer close(r.done)
			r.syncLoop()
		}()
	})
}

// syncLoop staggers startup across replicas and backs off on failed cycles.
func (r *PrefixCacheSync) syncLoop() {
	if jitterRange := int64(r.syncPeriod) / 2; jitterRange > 0 {
		select {
		case <-r.stopCh:
			return
		case <-time.After(time.Duration(rand.Int63n(jitterRange))):
		}
	}
	backoff := r.syncPeriod
	for {
		if err := r.runOneSyncCycle(); err == nil {
			backoff = r.syncPeriod
		} else if backoff < maxBackoff {
			backoff = min(2*backoff, maxBackoff)
		}
		// Next run after period + jitter (±10%), or backoff on error.
		interval := backoff
		var jitter time.Duration
		if jitterRange := int64(r.syncPeriod) / 5; jitterRange > 0 {
			jitter = time.Duration(rand.Int63n(jitterRange)) - r.syncPeriod/10
		}
		interval += jitter
		if interval < r.syncPeriod/2 {
			interval = r.syncPeriod / 2
		}
		select {
		case <-r.stopCh:
			return
		case <-time.After(interval):
		}
	}
}

// Pull before pushing to merge peer observations into dirty blocks. A failed pull
// still allows a push attempt, unless the pull used up their shared deadline.
func (r *PrefixCacheSync) runOneSyncCycle() error {
	ctx, cancel := context.WithTimeout(context.Background(), r.opTimeout)
	defer cancel()
	pullErr := r.pull(ctx)
	if pullErr != nil {
		klog.ErrorS(pullErr, "prefix cache sync pull failed")
	}
	if err := r.push(ctx); err != nil {
		klog.ErrorS(err, "prefix cache sync push failed")
		return err
	}
	return pullErr
}

// Stop signals the background sync loop to exit and blocks until it finishes or
// stopWaitTimeout elapses (default 90s). Safe to call more than once; each call waits
// for the loop goroutine if Start was used.
func (r *PrefixCacheSync) Stop() {
	r.stopOnce.Do(func() { close(r.stopCh) })
	// Stop may run before Start. In that case there is no loop to wait for.
	r.startOnce.Do(func() { close(r.done) })
	select {
	case <-r.done:
	case <-time.After(r.stopWaitTimeout):
		klog.Warningf("prefix cache sync loop did not exit within %v", r.stopWaitTimeout)
	}
}
