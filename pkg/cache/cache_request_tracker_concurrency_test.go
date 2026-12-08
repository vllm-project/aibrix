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

package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
)

type countingRequestTracker struct {
	addCalls   atomic.Int64
	doneCalls  atomic.Int64
	traceCalls atomic.Int64
}

func (c *countingRequestTracker) AddRequestCount(*types.RoutingContext, string, string) int64 {
	c.addCalls.Add(1)
	return 0
}

func (c *countingRequestTracker) DoneRequestCount(*types.RoutingContext, string, string, int64) {
	c.doneCalls.Add(1)
}

func (c *countingRequestTracker) DoneRequestTrace(*types.RoutingContext, string, string, int64, int64, int64) {
	c.traceCalls.Add(1)
}

type uncomparableRequestTrackerAdapter struct {
	fn func()
}

func (u uncomparableRequestTrackerAdapter) AddRequestCount(*types.RoutingContext, string, string) int64 {
	return 0
}
func (u uncomparableRequestTrackerAdapter) DoneRequestCount(*types.RoutingContext, string, string, int64) {
}
func (u uncomparableRequestTrackerAdapter) DoneRequestTrace(*types.RoutingContext, string, string, int64, int64, int64) {
}

type recordingOutputPredictor struct {
	mu     sync.Mutex
	traces [][2]int
}

func (p *recordingOutputPredictor) Predict(int) int { return 1 }

func (p *recordingOutputPredictor) AddTrace(inputTokens, outputTokens int, _ int32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.traces = append(p.traces, [2]int{inputTokens, outputTokens})
}

func TestStore_RequestTrackers_RegisterUnregisterAndConcurrency(t *testing.T) {
	store := &Store{}

	var unreg RequestTrackerUnregistry = store
	t1 := &countingRequestTracker{}
	t2 := &countingRequestTracker{}

	// Nil registrations/unregistrations are safe no-ops.
	store.RegisterRequestTracker(nil)
	unreg.UnregisterRequestTracker(nil)
	unreg.UnregisterRequestTracker(t1)

	store.RegisterRequestTracker(t1)
	store.RegisterRequestTracker(t2)

	store.AddRequestCount(nil, "r1", "m1")
	require.Equal(t, int64(1), t1.addCalls.Load())
	require.Equal(t, int64(1), t2.addCalls.Load())

	// Unregistering t1 stops future deliveries to t1 while keeping t2 intact.
	unreg.UnregisterRequestTracker(t1)
	store.DoneRequestCount(nil, "r1", "m1", 0)
	store.DoneRequestTrace(nil, "r2", "m1", 10, 20, 0)
	require.Equal(t, int64(0), t1.doneCalls.Load())
	require.Equal(t, int64(0), t1.traceCalls.Load())
	require.Equal(t, int64(1), t2.doneCalls.Load())
	require.Equal(t, int64(1), t2.traceCalls.Load())

	// Removing the last tracker clears the atomic pointer to nil without retaining backing storage.
	unreg.UnregisterRequestTracker(t2)
	require.Nil(t, store.requestTrackers.Load())

	// Uncomparable value-receiver tracker must not panic on UnregisterRequestTracker.
	store.RegisterRequestTracker(uncomparableRequestTrackerAdapter{fn: func() {}})
	require.NotPanics(t, func() {
		unreg.UnregisterRequestTracker(uncomparableRequestTrackerAdapter{fn: func() {}})
	})
	store.requestTrackers.Store(nil)

	// Concurrent Register/Unregister alongside hot-path Add/Done calls must be -race clean.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			tmp := &countingRequestTracker{}
			store.RegisterRequestTracker(tmp)
			unreg.UnregisterRequestTracker(tmp)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			store.AddRequestCount(nil, "r-conc", "m1")
			store.DoneRequestCount(nil, "r-conc", "m1", 0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			store.DoneRequestTrace(nil, "r-trace", "m1", 10, 20, 0)
		}
	}()
	wg.Wait()
}

func TestStore_DoneRequestTrace_OutputPredictorGuard(t *testing.T) {
	store := &Store{}
	predictor := &recordingOutputPredictor{}
	store.metaModels.Store("m1", &Model{OutputPredictor: predictor})

	// (0, 0): streaming without include_usage / overflowed response -> skipped.
	store.DoneRequestTrace(nil, "r-zero", "m1", 0, 0, 0)
	// Embeddings / zero output -> skipped.
	store.DoneRequestTrace(nil, "r-no-out", "m1", 120, 0, 0)
	// Missing input / partial Anthropic delta -> skipped.
	store.DoneRequestTrace(nil, "r-no-in", "m1", 0, 40, 0)
	// Bogus negative usage -> skipped.
	store.DoneRequestTrace(nil, "r-neg-out", "m1", 50, -5, 0)
	store.DoneRequestTrace(nil, "r-neg-in", "m1", -1, 50, 0)

	// Mid-stream SSE error with partial usage (RespError == true) -> skipped.
	errCtx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "r-err", "")
	errCtx.RespError = true
	store.DoneRequestTrace(errCtx, "r-err", "m1", 100, 25, 0)
	errCtx.Delete()

	require.Empty(t, predictor.traces, "zero, negative, partial, or errored traces must not poison OutputPredictor")

	// Valid positive usage on non-error context and nil context -> recorded.
	okCtx := types.NewRoutingContext(context.Background(), "random", "m1", "hi", "r-ok", "")
	store.DoneRequestTrace(okCtx, "r-ok", "m1", 128, 64, 0)
	okCtx.Delete()
	store.DoneRequestTrace(nil, "r-ok-nil", "m1", 32, 16, 0)

	require.Equal(t, [][2]int{{128, 64}, {32, 16}}, predictor.traces)
}
