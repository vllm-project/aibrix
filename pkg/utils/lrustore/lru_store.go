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

package cache

import (
	"sync"
	"time"
)

const defaultEvictBatchSize = 256

type getCurrentTime func() time.Time

var DefaultGetCurrentTime = func() time.Time {
	return time.Now()
}

type LRUStore[K comparable, V any] struct {
	sync.RWMutex
	freeTable map[K]*entry[K, V]
	lruList   *list[K, V]
	cap       int

	getCurrentTime
	interval  time.Duration
	ttl       time.Duration
	stop      chan struct{}
	closeOnce sync.Once

	lastPutTime time.Time
	hasLastPut  bool
	ordered     bool
}

// NewLRUStore creates a thread-safe LRUStore with the given capacity, TTL,
// background eviction interval, and clock function f. Supplying a monotonic
// clock (such as DefaultGetCurrentTime / time.Now) keeps eviction on the
// O(1)/O(expired) tail-walk path; non-monotonic clocks fall back to scanning
// until surviving entries are ordered again.
func NewLRUStore[K comparable, V any](cap int, ttl, interval time.Duration, f getCurrentTime) *LRUStore[K, V] {
	store := &LRUStore[K, V]{
		freeTable:      make(map[K]*entry[K, V]),
		lruList:        &list[K, V]{head: &entry[K, V]{}, tail: &entry[K, V]{}},
		cap:            cap,
		ttl:            ttl,
		interval:       interval,
		getCurrentTime: f,
		stop:           make(chan struct{}),
		ordered:        true,
	}
	store.lruList.head.next = store.lruList.tail
	store.lruList.tail.prev = store.lruList.head

	// time.NewTicker panics when the interval is not positive. A
	// non-positive interval disables background eviction. Put and Get
	// still work, and they do not check TTL, so entries do not expire.
	if interval > 0 {
		go store.startEviction()
	}
	return store
}

// Close stops the background eviction goroutine. It is safe to call more than once.
func (e *LRUStore[K, V]) Close() {
	e.closeOnce.Do(func() {
		close(e.stop)
	})
}

func (e *LRUStore[K, V]) startEviction() {
	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			e.evict(e.getCurrentTime())
		case <-e.stop:
			return
		}
	}
}

func (e *LRUStore[K, V]) Put(key K, value V) bool {
	e.Lock()
	defer e.Unlock()

	now := e.getCurrentTime()
	if e.ordered {
		if e.hasLastPut && now.Before(e.lastPutTime) {
			e.ordered = false
		} else {
			e.lastPutTime = now
			e.hasLastPut = true
		}
	}

	if ent, exists := e.freeTable[key]; exists {
		ent.lastAccessTime = now
		ent.Value = value
		e.lruList.moveToHead(ent)
		return false
	}

	ent := &entry[K, V]{Key: key, Value: value, lastAccessTime: now}
	e.lruList.addToHead(ent)
	e.freeTable[key] = ent
	if len(e.freeTable) > e.cap {
		removed := e.lruList.removeTail()
		if removed == nil {
			return false
		}
		delete(e.freeTable, removed.Key)
		return true
	}
	return false
}

func (e *LRUStore[K, V]) Get(key K) (V, bool) {
	e.RLock()
	defer e.RUnlock()

	if entry, exists := e.freeTable[key]; exists {
		return entry.Value, true
	}
	var zero V
	return zero, false
}

func (e *LRUStore[K, V]) Len() int {
	e.RLock()
	defer e.RUnlock()
	return len(e.freeTable)
}

// Range calls f for each key-value pair in the store; iteration stops if f returns false.
func (e *LRUStore[K, V]) Range(f func(key K, value V) bool) {
	e.RLock()
	defer e.RUnlock()
	for k, ent := range e.freeTable {
		if !f(k, ent.Value) {
			return
		}
	}
}

// evict removes entries expired at now (now.Sub(lastAccessTime) > ttl) and
// returns the number removed. Under monotonic Put timestamps, the recency list
// is oldest-at-tail, so steady-state sweeps finish with an O(1) tail peek under
// RLock and expired entries are popped from the tail in bounded write-lock
// batches. Non-monotonic clocks fall back to scanning freeTable and re-arm the
// fast path once a full fallback sweep leaves an ordered list.
func (e *LRUStore[K, V]) evict(now time.Time) int {
	e.RLock()
	if !e.hasExpiredLocked(now) {
		e.RUnlock()
		return 0
	}
	// Cap total evictions to the store's current size so concurrent writers
	// inserting already-expired entries cannot keep one sweep looping.
	limit := len(e.freeTable)
	e.RUnlock()

	total := 0
	for total < limit {
		batch := defaultEvictBatchSize
		if rem := limit - total; rem < batch {
			batch = rem
		}
		e.Lock()
		evicted, more := e.evictBatchLocked(now, batch)
		e.Unlock()
		total += evicted
		if !more || evicted == 0 {
			break
		}
	}
	return total
}

func (e *LRUStore[K, V]) hasExpiredLocked(now time.Time) bool {
	if e.ordered {
		tail := e.lruList.tail.prev
		return tail != e.lruList.head && now.Sub(tail.lastAccessTime) > e.ttl
	}
	for _, ent := range e.freeTable {
		if now.Sub(ent.lastAccessTime) > e.ttl {
			return true
		}
	}
	return false
}

func (e *LRUStore[K, V]) evictBatchLocked(now time.Time, maxBatch int) (evicted int, more bool) {
	if e.ordered {
		for evicted < maxBatch {
			tail := e.lruList.tail.prev
			if tail == e.lruList.head || now.Sub(tail.lastAccessTime) <= e.ttl {
				break
			}
			e.lruList.remove(tail)
			delete(e.freeTable, tail.Key)
			evicted++
		}
		tail := e.lruList.tail.prev
		if tail == e.lruList.head {
			e.hasLastPut = false
			e.lastPutTime = time.Time{}
			return evicted, false
		}
		return evicted, evicted >= maxBatch && now.Sub(tail.lastAccessTime) > e.ttl
	}

	for key, ent := range e.freeTable {
		if now.Sub(ent.lastAccessTime) > e.ttl {
			e.lruList.remove(ent)
			delete(e.freeTable, key)
			evicted++
			if evicted >= maxBatch {
				if len(e.freeTable) == 0 {
					e.tryRearmOrderedLocked()
					return evicted, false
				}
				return evicted, true
			}
		}
	}
	e.tryRearmOrderedLocked()
	return evicted, false
}

func (e *LRUStore[K, V]) tryRearmOrderedLocked() {
	cur := e.lruList.tail.prev
	if cur == e.lruList.head {
		e.ordered = true
		e.hasLastPut = false
		e.lastPutTime = time.Time{}
		return
	}
	prevTime := cur.lastAccessTime
	for cur = cur.prev; cur != e.lruList.head; cur = cur.prev {
		if cur.lastAccessTime.Before(prevTime) {
			return
		}
		prevTime = cur.lastAccessTime
	}
	e.ordered = true
	e.lastPutTime = prevTime
	e.hasLastPut = true
}

type entry[K comparable, V any] struct {
	Key            K
	Value          V
	prev           *entry[K, V]
	next           *entry[K, V]
	lastAccessTime time.Time
}

type list[K comparable, V any] struct {
	head *entry[K, V]
	tail *entry[K, V]
}

func (l *list[K, V]) addToHead(e *entry[K, V]) {
	e.prev = l.head
	e.next = l.head.next
	l.head.next.prev = e
	l.head.next = e
}

func (l *list[K, V]) moveToHead(e *entry[K, V]) {
	l.remove(e)
	l.addToHead(e)
}

func (l *list[K, V]) remove(e *entry[K, V]) {
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (l *list[K, V]) removeTail() *entry[K, V] {
	if l.tail.prev == l.head {
		return nil
	}
	entry := l.tail.prev
	l.remove(entry)
	return entry
}
