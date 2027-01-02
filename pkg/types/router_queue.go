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

package types

import (
	"errors"
	"sync"
	"time"
)

const DefaultQueueCapacity = 1024

var (
	ErrQueueEmpty = errors.New("queue is empty")
)

type RouterQueue[V comparable] interface {
	Enqueue(V, time.Time) error
	Peek(time.Time, PodList) (V, error)
	Dequeue(time.Time) (V, error)
	Len() int
}

// QueueEntry is one request's residency in a RouterQueue. Once enqueued, the
// worker may access the pooled RoutingContext only during a successful Borrow.
// The requester can recycle it as soon as Wait returns, even before Dequeue.
type QueueEntry struct {
	*RoutingContext

	// EnqueuedAt is when the request entered the queue; queue wait time is measured
	// from it.
	EnqueuedAt time.Time

	// Ordering, logging and metrics can use these snapshots outside a borrow.
	Model       string
	BaseModel   string
	RequestID   string
	RequestTime time.Time

	// OnEvict reports a depth change when Peek removes a canceled head itself.
	OnEvict func(*QueueEntry)

	// Holding mu is the borrow. Either channel closing permanently prevents
	// new borrows. Capture the original cancellation signal so even checking
	// whether to borrow never needs to read a recycled context.
	mu       sync.Mutex
	canceled <-chan struct{}
	finished chan struct{}
	routeErr error // published by closing finished
}

// NewQueueEntry freezes the metadata a queue reports from, before the requester can be
// unblocked and its context recycled.
func NewQueueEntry(ctx *RoutingContext, enqueuedAt time.Time) *QueueEntry {
	entry := &QueueEntry{
		RoutingContext: ctx,
		EnqueuedAt:     enqueuedAt,
		Model:          ctx.Model,
		BaseModel:      ctx.BaseModel,
		RequestID:      ctx.RequestID,
		RequestTime:    ctx.RequestTime,
		finished:       make(chan struct{}),
	}
	if ctx.Context != nil {
		entry.canceled = ctx.Done()
	}
	return entry
}

// Borrow grants the worker exclusive access until Release or Finish.
func (e *QueueEntry) Borrow() bool {
	e.mu.Lock()
	select {
	case <-e.canceled:
	case <-e.finished:
	default:
		// A pluggable queue may supply a zero-value entry.
		if e.finished == nil {
			e.finished = make(chan struct{})
		}
		return true
	}
	e.mu.Unlock()
	return false
}

// Release ends a temporary borrow, for example after ranking a candidate.
func (e *QueueEntry) Release() {
	e.mu.Unlock()
}

// Finish records the route outcome and ends the final borrow before Dequeue.
func (e *QueueEntry) Finish(err error) {
	e.routeErr = err
	close(e.finished)
	e.mu.Unlock()
}

// Outcome survives an unsuccessful Dequeue. A canceled, unrouted entry has
// no outcome, even if the requester has already reused its context.
func (e *QueueEntry) Outcome() (error, bool) {
	select {
	case <-e.finished:
		return e.routeErr, true
	default:
		return nil, false
	}
}

// Canceled reports a cancellation that prevented routing. Cancellation after
// Finish cannot change the outcome of an entry still awaiting Dequeue.
func (e *QueueEntry) Canceled() bool {
	select {
	case <-e.canceled:
		_, finished := e.Outcome()
		return !finished
	default:
		return false
	}
}

// Wait returns when the worker can no longer access the context. It reports
// whether cancellation left an unrouted entry for the worker to evict.
func (e *QueueEntry) Wait() bool {
	select {
	case <-e.finished:
		return false
	case <-e.canceled:
		// Cancellation already prevents new borrows. Join only the current
		// one, if any, without waiting for the queue to make progress.
		e.mu.Lock()
		defer e.mu.Unlock()
		_, finished := e.Outcome()
		return !finished
	}
}
