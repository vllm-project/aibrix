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

package queue

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/pkg/types"
)

var (
	ErrZeroValueNotSupported = errors.New("zero value not supported")
)

type SimpleQueue[V comparable] struct {
	mu            sync.RWMutex
	queue         []V
	enqueueCursor int64 // Atomic, logic address
	dequeueCursor int64 // Atomic, logic address
	baseCursor    int64 // Used for logic <-> physical address mapping

	// expansion footprints
	zeroout []V
}

func NewSimpleQueue[V comparable](initialCapacity int) *SimpleQueue[V] {
	if initialCapacity < 1 {
		initialCapacity = types.DefaultQueueCapacity
	}
	queue := &SimpleQueue[V]{
		queue: make([]V, initialCapacity),
	}
	if initialCapacity >= types.DefaultQueueCapacity {
		queue.zeroout = make([]V, initialCapacity)
	}
	return queue
}

func (q *SimpleQueue[V]) Enqueue(value V, _ time.Time) (ahead int, err error) {
	var zero V
	if value == zero {
		return 0, ErrZeroValueNotSupported
	}

	// Hold the write lock for the full duration so the element store at
	// q.queue[pos] cannot race with a concurrent Peek or Dequeue reading the
	// same slot (which both hold RLock).  Concurrent Enqueues now serialize at
	// this lock, but that is correct: the previous RLock design allowed two
	// goroutines to concurrently write/read the same slot when the queue was
	// empty, which the race detector reports as a data race.
	q.mu.Lock()
	defer q.mu.Unlock()

	cursor := atomic.AddInt64(&q.enqueueCursor, 1) - 1
	// The write lock excludes concurrent enqueues and dequeues, so the pending
	// count at this instant is exactly how many entries are ahead of the new one.
	ahead = int(cursor - atomic.LoadInt64(&q.dequeueCursor))
	pos := q.physicalPosRLocked(cursor)
	if pos >= int64(len(q.queue)) {
		pos = q.expandLocked(cursor, pos)
	}
	q.queue[pos] = value
	return ahead, nil
}

func (q *SimpleQueue[V]) Peek(_ time.Time, _ types.PodList) (c V, err error) {
	q.mu.RLock()
	defer q.mu.RUnlock()

	nilVal := c
	for {
		dequeueCursor := atomic.LoadInt64(&q.dequeueCursor)
		enqueueCursor := atomic.LoadInt64(&q.enqueueCursor)

		if dequeueCursor >= enqueueCursor {
			return c, types.ErrQueueEmpty
		}

		c = q.queue[q.physicalPosRLocked(dequeueCursor)]
		if c == nilVal {
			// Must unlock to give expand() change to acquire lock.
			q.mu.RUnlock()
			runtime.Gosched()
			q.mu.RLock()
			continue
			// return c, types.ErrQueueEmpty
		}
		return c, nil
	}

}

func (q *SimpleQueue[V]) Dequeue(_ time.Time) (c V, err error) {
	q.mu.RLock()
	defer q.mu.RUnlock()

	nilVal := c
	for {
		dequeueCursor := atomic.LoadInt64(&q.dequeueCursor)
		enqueueCursor := atomic.LoadInt64(&q.enqueueCursor)

		if dequeueCursor >= enqueueCursor {
			return c, types.ErrQueueEmpty
		}

		// Like enqueue, dequeuePos can out of bound along with enqueuePos
		dequeuePos := q.physicalPosRLocked(dequeueCursor)
		if dequeuePos >= int64(len(q.queue)) {
			q.mu.RUnlock()
			dequeuePos = q.expand(dequeueCursor, dequeuePos)
			q.mu.RLock()
			// Note that two Dequeue() can run concurrently trying to dequeue the current one.
			// If the dequeue cursor was modified by another goroutine while we were unlocked,
			// our local state is stale. We must retry the loop to get the new state.
			if atomic.LoadInt64(&q.dequeueCursor) != dequeueCursor {
				continue
			}
		}

		// Make sure value was completely enqueued, wait if not.
		c = q.queue[dequeuePos]
		if c == nilVal {
			// Must unlock to give expand() change to acquire lock.
			q.mu.RUnlock()
			runtime.Gosched()
			q.mu.RLock()
			continue
			// return c, types.ErrQueueEmpty
		}
		// We must move dequeueCursor forward after the expand check and confirmed dequeue position, or we may lose the undequed value during expand check.
		if atomic.CompareAndSwapInt64(&q.dequeueCursor, dequeueCursor, dequeueCursor+1) {
			// We don't release reference here, leave expand clear them in the lock.
			// q.queue[dequeuePos] = nilVal
			return c, nil
		} else {
			// reset
			c = nilVal
		}
	}
}

func (q *SimpleQueue[V]) Len() int {
	q.mu.RLock()
	defer q.mu.RUnlock()

	return int(atomic.LoadInt64(&q.enqueueCursor) - atomic.LoadInt64(&q.dequeueCursor))
}

func (q *SimpleQueue[V]) Cap() int {
	q.mu.RLock()
	defer q.mu.RUnlock()

	return cap(q.queue)
}

func (q *SimpleQueue[V]) physicalPosRLocked(pos int64) int64 {
	return pos - q.baseCursor
}

// expand acquires the write lock and delegates to expandLocked.
// Called by Dequeue after dropping its RLock.
func (q *SimpleQueue[V]) expand(triggerCursor int64, triggerPos int64) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.expandLocked(triggerCursor, triggerPos)
}

// expandLocked performs the pack/grow operation. Callers must hold q.mu (Lock).
func (q *SimpleQueue[V]) expandLocked(triggerCursor int64, triggerPos int64) int64 {
	if triggerPos < int64(len(q.queue)) {
		return q.physicalPosRLocked(triggerCursor)
	}

	oldCapacity := int64(cap(q.queue))
	dequeuePos := q.physicalPosRLocked(q.dequeueCursor) // position before packing/expansion
	enqueuePos := q.physicalPosRLocked(q.enqueueCursor)
	// enqueuePos stores next position to the last one to be inserted, which is two more ahead
	// of needed space.
	used := enqueuePos - 1 - dequeuePos

	// Determine new capacity
	newQueue := q.queue
	if used > oldCapacity/2 {
		// Expand capacity
		newCapacity := oldCapacity << 1
		for newCapacity < used {
			newCapacity <<= 1
		}
		newQueue = make([]V, newCapacity)
		// Pack existing elements
		copy(newQueue, q.queue[dequeuePos:])
	} else {
		// Pack existing elements
		copy(newQueue, q.queue[dequeuePos:])
		// Zero out old elements
		start := len(q.queue) - int(dequeuePos)
		if q.zeroout != nil {
			for start < len(newQueue) {
				copy(newQueue[start:], q.zeroout)
				start += len(q.zeroout)
			}
		} else {
			var nilVal V
			for start < len(newQueue) {
				newQueue[start] = nilVal
				start++
			}
		}
	}
	q.queue, q.baseCursor = newQueue, q.baseCursor+dequeuePos
	return q.physicalPosRLocked(triggerCursor)
}
