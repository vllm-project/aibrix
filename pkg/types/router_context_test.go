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
	"context"
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func getBlockChannel(cb func(), duration time.Duration) chan bool {
	block := make(chan bool)
	go func() {
		cb()
		block <- false
	}()
	return block
}

func shouldBlock(cb func(), duration time.Duration) {
	block := getBlockChannel(cb, duration)
	Consistently(block, duration).ShouldNot(Receive(BeFalse()))
}

func shouldNotBlock(cb func(), duration time.Duration) {
	block := getBlockChannel(cb, duration)
	Eventually(block, duration).Should(Receive(BeFalse()))
}

type testOutputPredictor struct {
}

func (p *testOutputPredictor) AddTrace(inputTokens, outputTokens int, cnt int32) {
	// Do nothing
}

func (p *testOutputPredictor) Predict(promptLen int) (outputLen int) {
	return promptLen
}

var _ = Describe("RouterContext", func() {
	It("should initialize correctly", func() {
		predictor := &testOutputPredictor{}
		ctx := context.Background()
		rctx := NewRoutingContext(ctx, "algorithm", "model", "message", "r1", "")
		rctx.SetOutputPredictor(predictor)
		Expect(rctx.Context).To(BeIdenticalTo(ctx))
		Expect(rctx.Algorithm).To(Equal(RoutingAlgorithm("algorithm")))
		Expect(rctx.RequestID).To(Equal("r1"))
		Expect(rctx.Model).To(Equal("model"))
		Expect(rctx.Message).To(Equal("message"))
		Expect(rctx.prediction).NotTo(BeNil())
		Expect(rctx.prediction.predictor).To(BeIdenticalTo(predictor))
		shouldBlock(func() { rctx.TargetPod() }, 100*time.Millisecond)
		Expect(rctx.decision.targetPod.Load()).To(BeIdenticalTo(nilPod))
		Expect(rctx.getError()).To(BeNil())

		rctx.SetError(fmt.Errorf("error"))
		Expect(rctx.decision.targetPod.Load()).To(BeNil()) // target pod set
		Expect(rctx.getError()).ToNot(BeNil())             // No blocking

		rctx.BaseModel = "stale-base"
		rctx.Delete()
		ctx2 := context.Background()
		rctx2 := NewRoutingContext(ctx2, "algorithm2", "model2", "message2", "r2", "")
		// sync.Pool makes no identity promise: Get may return the context
		// Delete just released or a fresh one, and may do so on another P, so
		// assert the reset on rctx2 rather than that rctx2 is rctx.
		Expect(rctx2.Context).To(BeIdenticalTo(ctx2))
		Expect(rctx2.Algorithm).To(Equal(RoutingAlgorithm("algorithm2")))
		Expect(rctx2.RequestID).To(Equal("r2"))
		Expect(rctx2.Model).To(Equal("model2"))
		Expect(rctx2.BaseModel).To(Equal(""))
		Expect(rctx2.Message).To(Equal("message2"))
		// A reused context may keep the allocation, but never the predictor.
		if rctx2.prediction != nil {
			Expect(rctx2.prediction.predictor).To(BeNil())
		}
		shouldBlock(func() { rctx2.TargetPod() }, 100*time.Millisecond)
		Expect(rctx2.decision.targetPod.Load()).To(BeIdenticalTo(nilPod))
		Expect(rctx2.getError()).To(BeNil()) // No blocking

		rctx2.Delete()
	})

	It("should MetricModel use the base model for LoRA requests", func() {
		lora := &RoutingContext{Model: "hip-adapter", BaseModel: "qwen3-8b"}
		Expect(lora.MetricModel()).To(Equal("qwen3-8b"))
		Expect(lora.MetricLoraAdapter()).To(Equal("hip-adapter"))

		plain := &RoutingContext{Model: "qwen3-8b"}
		Expect(plain.MetricModel()).To(Equal("qwen3-8b"))
		Expect(plain.MetricLoraAdapter()).To(Equal(""))
	})

	It("should PrefixText fall back to Message and reset PrefixMatchText", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		Expect(ctx.PrefixText()).To(Equal("message"))

		ctx.PrefixMatchText = "tools message"
		Expect(ctx.PrefixText()).To(Equal("tools message"))
		Expect(ctx.Message).To(Equal("message"))

		// A context reused from the pool must not carry the previous prefix text.
		ctx.reset(context.Background(), "algorithm", "model", "message2", "r2", "")
		Expect(ctx.PrefixMatchText).To(BeEmpty())
		Expect(ctx.PrefixText()).To(Equal("message2"))
		ctx.Delete()
	})

	It("should isolate and reset trusted policy attributes", func() {
		ctx := NewRoutingContext(context.Background(), "external", "model", "message", "r1", "")
		ctx.SetTrustedPolicyAttribute("tenantTier", "gold")
		ctx.SetTrustedPolicyAttribute("internalOnly", "secret")

		attributes := ctx.TrustedPolicyAttributes([]string{"tenantTier", "missing"})
		Expect(attributes).To(Equal(map[string]string{"tenantTier": "gold"}))
		attributes["tenantTier"] = "mutated"
		Expect(ctx.TrustedPolicyAttributes([]string{"tenantTier"})).To(Equal(map[string]string{"tenantTier": "gold"}))

		ctx.reset(context.Background(), "external", "model", "message", "r2", "")
		Expect(ctx.TrustedPolicyAttributes([]string{"tenantTier", "internalOnly"})).To(BeEmpty())
		ctx.Delete()
	})

	It("should SetTargetPod accept nil", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		ctx.SetTargetPod(nil)
		shouldNotBlock(func() { ctx.TargetPod() }, 100*time.Millisecond)
		Expect(ctx.TargetPod()).To(BeNil())
	})

	It("should HasRouted() indicate correctly", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		Expect(ctx.HasRouted()).To(BeFalse())

		ctx.SetTargetPod(&v1.Pod{})
		Expect(ctx.HasRouted()).To(BeTrue())
	})

	It("should reset without SetTargetPod()", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		ctx.Delete()
		shouldNotBlock(func() { ctx.TargetPod() }, 100*time.Millisecond)
		Expect(ctx.TargetPod()).To(BeNil())
	})

	It("should reset target port when reused", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		ctx.SetTargetPort(8001)
		Expect(ctx.TargetPort()).To(Equal(8001))

		ctx.Delete()
		ctx2 := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r2", "")
		Expect(ctx2).To(BeIdenticalTo(ctx))
		Expect(ctx2.TargetPort()).To(Equal(0))

		ctx2.Delete()
	})

	It("should reset traceAdded when reused", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		// First trace attempt on a fresh context must succeed.
		Expect(ctx.CanAddTrace()).To(BeTrue())
		// A second attempt on the same request must fail (trace already added).
		Expect(ctx.CanAddTrace()).To(BeFalse())

		ctx.Delete()
		ctx2 := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r2", "")
		Expect(ctx2).To(BeIdenticalTo(ctx))
		// After recycling from the pool, the new request must be able to add
		// its trace again; otherwise pendingRequests +1 is silently skipped.
		Expect(ctx2.CanAddTrace()).To(BeTrue())

		ctx2.Delete()
	})

	It("should SetTargetPod twice ok but will not change original value", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		pod := &v1.Pod{}
		ctx.SetTargetPod(pod)
		Expect(ctx.TargetPod()).To(BeIdenticalTo(pod))

		Expect(func() {
			ctx.SetTargetPod(&v1.Pod{})
		}).ToNot(Panic())
		Expect(ctx.TargetPod()).To(BeIdenticalTo(pod))
	})

	It("should SetError also SetTargetPod", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		err := fmt.Errorf("test error")
		ctx.SetError(err)
		shouldNotBlock(func() { ctx.TargetPod() }, 100*time.Millisecond)
		Expect(ctx.TargetPod()).To(BeNil())
		Expect(ctx.GetError()).To(BeIdenticalTo(err))
	})

	It("should HasRouted() indicate correctly", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		Expect(ctx.HasRouted()).To(BeFalse())

		ctx.SetTargetPod(&v1.Pod{})
		Expect(ctx.HasRouted()).To(BeTrue())

		ctx = NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		ctx.SetTargetPod(nil)
		Expect(ctx.HasRouted()).To(BeFalse())
	})

	It("should reset without SetTargetPod()", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		ctx.Delete()
		shouldNotBlock(func() { ctx.TargetPod() }, 100*time.Millisecond)
	})

	It("should TargetPod block and unblock successfully", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		waiter := getBlockChannel(func() { ctx.TargetPod() }, 30*time.Millisecond)
		Consistently(waiter, 30*time.Millisecond).ShouldNot(Receive(BeFalse()))

		ctx.SetTargetPod(&v1.Pod{})

		// The call that was already waiting is released, and a later call does not block.
		Eventually(waiter, 100*time.Millisecond).Should(Receive(BeFalse()))
		shouldNotBlock(func() { ctx.TargetPod() }, 100*time.Millisecond)
	})

	It("should GetError block and unblock successfully", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		// nolint: errcheck
		waiter := getBlockChannel(func() { ctx.GetError() }, 30*time.Millisecond)
		Consistently(waiter, 30*time.Millisecond).ShouldNot(Receive(BeFalse()))

		ctx.SetError(fmt.Errorf("test error"))

		// The call that was already waiting is released, and a later call does not block.
		Eventually(waiter, 100*time.Millisecond).Should(Receive(BeFalse()))
		// nolint: errcheck
		shouldNotBlock(func() { ctx.GetError() }, 100*time.Millisecond)
	})

	It("should track ReqBody mutation via InitReqBody/SetReqBody and reset across pool reuse", func() {
		ctx := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r1", "")
		Expect(ctx.ReqBodyMutated()).To(BeFalse())

		orig := []byte(`{"model":"m"}`)
		ctx.InitReqBody(orig)
		Expect(ctx.ReqBody).To(Equal(orig))
		Expect(ctx.ReqBodyMutated()).To(BeFalse())

		// Even an in-place edit that keeps the same backing array and length
		// is reported as mutated once SetReqBody is called.
		orig[10] = 'x'
		ctx.SetReqBody(orig)
		Expect(ctx.ReqBodyMutated()).To(BeTrue())

		// InitReqBody clears the flag on a reused context.
		ctx.InitReqBody([]byte(`{"model":"m2"}`))
		Expect(ctx.ReqBodyMutated()).To(BeFalse())

		// Returning a mutated context to the pool must not leak the flag.
		ctx.SetReqBody([]byte(`{"model":"m2","priority":1}`))
		Expect(ctx.ReqBodyMutated()).To(BeTrue())
		ctx.Delete()

		reused := NewRoutingContext(context.Background(), "algorithm", "model", "message", "r2", "")
		Expect(reused.ReqBodyMutated()).To(BeFalse())
		reused.Delete()
	})
})

func TestRoutingContext_GetRoutingDelay_ResetAndPoolReuse(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "random", "m1", "hi", "req-1", "")
	require.Equal(t, time.Duration(0), ctx.GetRoutingDelay(), "unset before SetTargetPod")

	ctx.MultiCandidate = true
	ctx.RespError = true

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}
	time.Sleep(time.Millisecond)
	ctx.SetTargetPod(pod)

	delay := ctx.GetRoutingDelay()
	require.Greater(t, delay, time.Duration(0))

	// Simulate pool reuse directly via reset: all routing and telemetry fields must clear
	// so a reused context never leaks stale flags or returns a negative routing delay.
	ctx.reset(context.Background(), "random", "m2", "hello", "req-2", "")
	require.Equal(t, time.Duration(0), ctx.GetRoutingDelay())
	require.False(t, ctx.MultiCandidate)
	require.False(t, ctx.RespError)
	ctx.Delete()
}

func TestRoutingContext_GetRoutingDelay_StructLiteralAndBounds(t *testing.T) {
	var nilCtx *RoutingContext
	require.Equal(t, time.Duration(0), nilCtx.GetRoutingDelay())

	// A struct literal never went through reset, so SetTargetPod cannot publish a
	// delay on it and it reports 0.
	literal := &RoutingContext{RequestTime: time.Now()}
	literal.SetTargetPod(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}})
	require.Equal(t, time.Duration(0), literal.GetRoutingDelay())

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

func TestRoutingDelayIncludesEnvoyIngress(t *testing.T) {
	r := NewRoutingContext(context.Background(), "", "", "", "id", "")
	defer r.Delete()
	if r.RoutingStart() != r.RequestTime {
		t.Fatal("missing ingress time should use the request clock")
	}
	start := r.RequestTime
	r.RoutingStartTime = start.Add(-125 * time.Millisecond)
	r.SetTargetPod(&v1.Pod{})
	if r.GetRoutingDelay() < 125*time.Millisecond || r.RequestTime != start {
		t.Fatalf("routing delay %v, request time shifted by %v", r.GetRoutingDelay(), r.RequestTime.Sub(start))
	}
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
			_ = rctx.TargetPod()
			// Once TargetPod returns, SetTargetPod has finished publishing routedDelayNanos.
			assert.Greater(t, rctx.GetRoutingDelay(), time.Duration(0))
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
			for rctx.decision.targetPod.Load() == nilPod {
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
			// targetPodSet to close so routedDelayNanos is published.
			assert.Greater(t, rctx.GetRoutingDelay(), time.Duration(0))
		}()
		wg.Wait()
		cancel()
		rctx.Delete()
	}
}

func TestRoutingContext_GatewayQueueWaitAndReset(t *testing.T) {
	var nilCtx *RoutingContext
	nilCtx.SetGatewayQueueWait(time.Second)
	d, ok := nilCtx.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.False(t, ok)

	// Zero-valued struct literal must report unset.
	literal := &RoutingContext{}
	d, ok = literal.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.False(t, ok)

	rctx := NewRoutingContext(context.Background(), "queue", "m1", "hi", "req-reset", "")
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.False(t, ok)

	// Explicit 0ns and negative durations both record as observed 0ns.
	rctx.SetGatewayQueueWait(0)
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.True(t, ok)

	rctx.SetGatewayQueueWait(-5 * time.Millisecond)
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.True(t, ok)

	// MaxInt64 clamps safely without int64 wraparound.
	rctx.SetGatewayQueueWait(time.Duration(math.MaxInt64))
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, time.Duration(math.MaxInt64-1), d)
	assert.True(t, ok)

	rctx.SetGatewayQueueWait(25 * time.Millisecond)
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, 25*time.Millisecond, d)
	assert.True(t, ok)

	// Pool reuse via reset must clear the recorded queue wait.
	rctx.reset(context.Background(), "queue", "m2", "hi", "req-reused", "")
	d, ok = rctx.GatewayQueueWait()
	assert.Equal(t, time.Duration(0), d)
	assert.False(t, ok)
	rctx.Delete()
}

func TestDeferredPromptText(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "", "", "test", "")
	defer ctx.Delete()
	calls := 0
	ctx.DeferPromptText(func() (string, string) {
		calls++
		return "plain", "key"
	})
	require.Zero(t, calls)
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			assert.Equal(t, "key", ctx.PrefixText())
			assert.Equal(t, "plain", ctx.PromptText())
		}()
	}
	readers.Wait()
	require.Equal(t, 1, calls)
	ctx.reset(context.Background(), "", "", "next", "next-id", "")
	require.Equal(t, "next", ctx.PrefixText())
	require.Equal(t, "next", ctx.PromptText())
}

func TestDeleteDropsRequestReferences(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "model", "prompt", "test", "")
	ctx.ReqBody = []byte("body")
	ctx.ReqHeaders["x"] = "y"
	ctx.RespHeaders["x"] = "y"
	ctx.ConfigProfile = &ResolvedConfigProfile{}
	ctx.SetTrustedPolicyAttribute("tier", "gold")
	ctx.Delete()
	// Nothing else uses the pool between Delete and these reads.
	require.Nil(t, ctx.ReqBody)
	require.Nil(t, ctx.ReqHeaders)
	require.Nil(t, ctx.RespHeaders)
	require.Nil(t, ctx.ConfigProfile)
	require.Nil(t, ctx.trustedPolicyAttributes)
	require.Empty(t, ctx.Message)

	// A reused context starts with usable maps and no leftover policy attributes.
	next := NewRoutingContext(context.Background(), "", "model", "prompt", "next", "")
	defer next.Delete()
	next.ReqHeaders["x"] = "y"
	next.RespHeaders["x"] = "y"
	require.Empty(t, next.TrustedPolicyAttributes([]string{"tier"}))
}

func TestRoutingContextPodStatsLifecycle(t *testing.T) {
	var nilCtx *RoutingContext
	require.False(t, nilCtx.HasActivePodStats())
	require.False(t, nilCtx.HasDonePodStats())

	ctx := NewRoutingContext(context.Background(), "random", "model", "prompt", "req-stats-life", "")
	require.False(t, ctx.HasActivePodStats())
	require.False(t, ctx.HasDonePodStats())

	require.True(t, ctx.CanAddStats())
	require.True(t, ctx.HasActivePodStats())
	require.False(t, ctx.HasDonePodStats())

	require.True(t, ctx.CanDoneStats())
	require.False(t, ctx.HasActivePodStats())
	require.True(t, ctx.HasDonePodStats())

	ctx.Delete()
	reused := NewRoutingContext(context.Background(), "random", "model", "prompt", "req-stats-life-2", "")
	defer reused.Delete()
	require.False(t, reused.HasActivePodStats())
	require.False(t, reused.HasDonePodStats())
}

func TestRoutingContext_PrefixMediaAndScore(t *testing.T) {
	ctx := NewRoutingContext(context.Background(), "", "", "message", "id", "")
	media := []MediaRef{{Start: 1, End: 5, ID: 7, Weight: 0.25}}
	ctx.SetPrefixMedia(media)
	assert.Equal(t, media, ctx.PrefixMedia())

	scorers := 0
	score := func() func(int) int {
		scorers++
		return func(depth int) int { return depth }
	}
	ctx.SetPrefixTokensScored([]byte("abcd"), score)
	require.NotNil(t, ctx.PrefixMatchScore())
	assert.Equal(t, 3, ctx.PrefixMatchScore()(3))
	assert.Equal(t, 2, scorers, "each lookup gets its own scorer")
	ctx.SetPrefixScoreDetail("detail")
	assert.Equal(t, "detail", ctx.PrefixScoreDetail())

	// New tokens drop the score of the old ones, and its detail.
	ctx.SetPrefixTokens([]byte("efgh"))
	assert.Nil(t, ctx.PrefixMatchScore())
	assert.Nil(t, ctx.PrefixScoreDetail())

	// A reused context starts without the previous request's media or score.
	ctx.SetPrefixTokensScored([]byte("abcd"), score)
	ctx.reset(context.Background(), "", "", "next", "next-id", "")
	assert.Nil(t, ctx.PrefixMedia())
	assert.Nil(t, ctx.PrefixMatchScore())
	assert.Nil(t, ctx.PrefixTokens())
}
