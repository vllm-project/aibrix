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
	"math/rand"
	"strconv"
	"sync"
	"time"

	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"k8s.io/klog/v2"
)

const (
	defaultSyncPeriod = 10 * time.Second
	publishTimeout    = 10 * time.Second
	maxBackoff        = 1 * time.Minute
	readBackoff       = 1 * time.Second
	minIdleRead       = 100 * time.Millisecond // keeps a transport that does not wait when idle from spinning
	maxHashesPerEntry = 4096
	stopTimeout       = 30 * time.Second
)

// PrefixCacheSync publishes local updates and applies updates from other gateways.
// Publishing and reading run independently so neither holds up the other.
type PrefixCacheSync struct {
	transport  Transport
	table      *prefixcacheindexer.PrefixHashTable
	config     hashConfig
	source     string // identifies this gateway's own entries, which it does not apply
	syncPeriod time.Duration
	warned     map[string]struct{}
	// For a bounded log, refresh active prefixes before the reader has
	// advanced by a whole log. Only the read loop updates this counter.
	historyLimit int
	messagesRead int
	cancel       context.CancelFunc
	startOnce    sync.Once
	loops        sync.WaitGroup
}

// NewWithTransport enables update tracking on the table before routing starts.
// The caller owns the transport's underlying connections.
func NewWithTransport(transport Transport, table *prefixcacheindexer.PrefixHashTable) *PrefixCacheSync {
	table.EnableSync()
	return &PrefixCacheSync{
		transport:  transport,
		table:      table,
		config:     hashConfig{seed: table.Seed(), blockSize: uint64(prefixcacheindexer.BlockSize())},
		source:     strconv.FormatUint(rand.Uint64(), 36),
		syncPeriod: utils.LoadEnvDuration("AIBRIX_PREFIX_CACHE_SYNC_PERIOD", defaultSyncPeriod),
		warned:     make(map[string]struct{}),
	}
}

// Start starts the background loops once, even if called repeatedly.
func (r *PrefixCacheSync) Start() {
	r.startOnce.Do(func() {
		klog.InfoS("prefix cache sync started", "syncPeriod", r.syncPeriod, "source", r.source)
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		r.loops.Add(2)
		go func() {
			defer r.loops.Done()
			r.publishLoop(ctx)
		}()
		go func() {
			defer r.loops.Done()
			r.readLoop(ctx)
		}()
	})
}

// Stop signals the background loops to exit and waits for them, up to stopTimeout. It is safe to
// call more than once, and before Start, which then does nothing.
func (r *PrefixCacheSync) Stop() {
	r.startOnce.Do(func() {})
	if r.cancel != nil {
		r.cancel()
	}
	done := make(chan struct{})
	go func() {
		r.loops.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopTimeout):
		klog.Warningf("prefix cache sync loops did not exit within %v", stopTimeout)
	}
}

// sleep waits for d and reports whether to continue: false means Stop was called.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// publishLoop publishes every syncPeriod, with jitter to spread the replicas, and backs off on
// errors.
func (r *PrefixCacheSync) publishLoop(ctx context.Context) {
	wait := r.syncPeriod
	for sleep(ctx, jitter(wait)) {
		if err := r.publish(); err != nil {
			klog.ErrorS(err, "prefix cache sync publish failed")
			wait = max(r.syncPeriod, min(2*wait, maxBackoff))
		} else {
			wait = r.syncPeriod
		}
	}
}

// jitter returns d changed by up to 10% either way.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64()))
}

// publish restores failed updates up to the queue limit. Retries may deliver duplicates.
func (r *PrefixCacheSync) publish() error {
	updates := r.table.DrainUpdates()
	if len(updates) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()
	payloads := encodeUpdates(r.config, updates, maxHashesPerEntry)
	if len(payloads) == 0 {
		return nil
	}
	if err := r.transport.Publish(ctx, r.source, payloads); err != nil {
		r.table.RestoreUpdates(updates)
		return err
	}
	klog.V(4).InfoS("prefix cache sync published", "updates", len(updates), "entries", len(payloads))
	return nil
}

func (r *PrefixCacheSync) readLoop(ctx context.Context) {
	wait := readBackoff
	for ctx.Err() == nil {
		if err := r.read(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			klog.ErrorS(err, "prefix cache sync read failed")
			if !sleep(ctx, jitter(wait)) {
				return
			}
			wait = min(2*wait, maxBackoff)
		} else {
			wait = readBackoff
		}
	}
}

func (r *PrefixCacheSync) read(ctx context.Context) error {
	started := time.Now()
	messages, err := r.transport.Read(ctx)
	// The transport may have moved past these before it failed, so they would not come again.
	for _, message := range messages {
		r.apply(message)
	}
	if r.historyLimit > 0 {
		r.messagesRead += len(messages)
		if r.messagesRead >= r.historyLimit/2 {
			r.table.RefreshOnNextAccess()
			r.messagesRead = 0
		}
	}
	if err != nil {
		return err
	}
	if remaining := minIdleRead - time.Since(started); len(messages) == 0 && remaining > 0 {
		sleep(ctx, remaining)
	}
	return nil
}

func (r *PrefixCacheSync) apply(message Message) {
	if message.Source == r.source {
		return
	}
	updates, err := decodeUpdates(r.config, message.Payload)
	if err != nil {
		// Such a gateway keeps publishing, so warn about it once.
		if _, ok := r.warned[message.Source]; !ok {
			r.warned[message.Source] = struct{}{}
			klog.ErrorS(err, "prefix cache sync cannot use updates from another gateway", "source", message.Source, "id", message.ID)
		}
		return
	}
	for _, u := range updates {
		r.table.ApplyRemote(u)
	}
}
