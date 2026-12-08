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

package types

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRoutingContext_GetRoutingDelay_ResetAndPoolReuse(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "random", "m1", "hi", "req-1", "")
	require.Equal(t, time.Duration(0), ctx.GetRoutingDelay(), "unset before SetTargetPod")

	ctx.N = 3
	ctx.BestOf = 5
	ctx.RespError = true
	ctx.ResponseOverflowed = true

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}
	time.Sleep(time.Millisecond)
	ctx.SetTargetPod(pod)

	delay := ctx.GetRoutingDelay()
	require.Greater(t, delay, time.Duration(0))
	require.False(t, ctx.RoutedTime.IsZero())

	// Simulate pool reuse directly via reset: all PR0b-1 fields must clear so a
	// reused context never leaks stale flags or returns a negative routing delay.
	ctx.reset(context.Background(), "random", "m2", "hello", "req-2", "")
	require.Equal(t, time.Duration(0), ctx.GetRoutingDelay())
	require.True(t, ctx.RoutedTime.IsZero())
	require.Equal(t, 0, ctx.N)
	require.Equal(t, 0, ctx.BestOf)
	require.False(t, ctx.RespError)
	require.False(t, ctx.ResponseOverflowed)
	ctx.Delete()
}

func TestRoutingContext_GetRoutingDelay_StructLiteralAndBounds(t *testing.T) {
	var nilCtx *RoutingContext
	require.Equal(t, time.Duration(0), nilCtx.GetRoutingDelay())

	t0 := time.Now()
	literal := &RoutingContext{
		RequestTime: t0,
		RoutedTime:  t0.Add(25 * time.Millisecond),
	}
	require.Equal(t, 25*time.Millisecond, literal.GetRoutingDelay())

	// Negative RoutedTime - RequestTime on a literal must clamp to 0.
	negative := &RoutingContext{
		RequestTime: t0,
		RoutedTime:  t0.Add(-10 * time.Millisecond),
	}
	require.Equal(t, time.Duration(0), negative.GetRoutingDelay())

	// Zeroed RequestTime on a pooled context reports 0 instead of overflowing int64(delay)+1.
	zeroReq := NewRoutingContext(context.Background(), "random", "m1", "hi", "req-zero", "")
	zeroReq.RequestTime = time.Time{}
	zeroReq.SetTargetPod(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}})
	require.Equal(t, time.Duration(0), zeroReq.GetRoutingDelay())
	zeroReq.Delete()

	// Future RequestTime on a pooled context clamps negative delay to 0.
	futureReq := NewRoutingContext(context.Background(), "random", "m1", "hi", "req-future", "")
	futureReq.RequestTime = time.Now().Add(time.Minute)
	futureReq.SetTargetPod(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}})
	require.Equal(t, time.Duration(0), futureReq.GetRoutingDelay())
	futureReq.Delete()
}

func TestRoutingContext_ConcurrentSetTargetPodGetRoutingDelayAndDelete(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}
	for i := 0; i < 200; i++ {
		rctx := NewRoutingContext(context.Background(), "queue", "m1", "hi", "req-race", "")
		rctx.RequestTime = time.Now().Add(-time.Millisecond)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			rctx.SetTargetPod(pod)
		}()
		go func() {
			defer wg.Done()
			assert.GreaterOrEqual(t, rctx.GetRoutingDelay(), time.Duration(0))
		}()
		go func() {
			defer wg.Done()
			got := rctx.TargetPod()
			// Once TargetPod returns, SetTargetPod has finished publishing routedDelayNanos.
			assert.Greater(t, rctx.GetRoutingDelay(), time.Duration(0))
			if got != nil {
				assert.False(t, rctx.RoutedTime.IsZero())
			}
		}()
		wg.Wait()
		rctx.Delete()
	}
}

func TestRoutingContext_ConcurrentSetTargetPodAndDeleteRecycleRace(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}
	for i := 0; i < 200; i++ {
		rctx := NewRoutingContext(context.Background(), "queue", "m1", "hi", "req-recycle", "")
		rctx.RequestTime = time.Now().Add(-time.Millisecond)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			rctx.SetTargetPod(pod)
		}()
		go func() {
			defer wg.Done()
			// Wait until SetTargetPod has won the CAS so Delete enters the exact
			// in-flight window between CAS and close(targetPodSet), then immediately
			// allocate from requestPool to prove Delete synchronized before recycling.
			for rctx.targetPod.Load() == nilPod {
				runtime.Gosched()
			}
			rctx.Delete()
			reused := NewRoutingContext(context.Background(), "queue", "m2", "hi", "req-reused", "")
			assert.Equal(t, time.Duration(0), reused.GetRoutingDelay())
			reused.Delete()
		}()
		wg.Wait()
	}
}

func TestRoutingContext_ConcurrentCancelAndSetTargetPodTargetPodSync(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}
	for i := 0; i < 200; i++ {
		baseCtx, cancel := context.WithCancel(context.Background())
		rctx := NewRoutingContext(baseCtx, "queue", "m1", "hi", "req-cancel-race", "")
		rctx.RequestTime = time.Now().Add(-time.Millisecond)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			rctx.SetTargetPod(pod)
		}()
		go func() {
			defer wg.Done()
			cancel()
		}()
		go func() {
			defer wg.Done()
			_ = rctx.TargetPod()
			// Whether SetTargetPod or SetError won the CAS, TargetPod must wait for
			// targetPodSet to close so RoutedTime and routedDelayNanos are published.
			assert.False(t, rctx.RoutedTime.IsZero())
			assert.Greater(t, rctx.GetRoutingDelay(), time.Duration(0))
		}()
		wg.Wait()
		cancel()
		rctx.Delete()
	}
}
