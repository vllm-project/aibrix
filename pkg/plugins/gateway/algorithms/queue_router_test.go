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

package routingalgorithms

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeRouterQueue is a minimal types.RouterQueue used to drive queueRouter.
type fakeRouterQueue struct {
	mu    sync.Mutex
	items []*types.QueueEntry
}

func (q *fakeRouterQueue) Enqueue(entry *types.QueueEntry, _ time.Time) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ahead := len(q.items)
	q.items = append(q.items, entry)
	return ahead, nil
}

func (q *fakeRouterQueue) Peek(_ time.Time, _ types.PodList) (*types.QueueEntry, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil, types.ErrQueueEmpty
	}
	return q.items[0], nil
}

func (q *fakeRouterQueue) Dequeue(_ time.Time) (*types.QueueEntry, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil, types.ErrQueueEmpty
	}
	entry := q.items[0]
	q.items = q.items[1:]
	return entry, nil
}

func (q *fakeRouterQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// fakeBackendRouter either completes the route by setting a target pod, or
// fails with the configured error so outcome classification can be exercised.
type fakeBackendRouter struct {
	err error
}

func (r fakeBackendRouter) Route(ctx *types.RoutingContext, _ types.PodList) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	ctx.SetTargetPod(newQueueTestPod())
	return "10.0.0.1:8000", nil
}

// gatedBackendRouter fails every request with err, but holds the second Route
// call until releaseAll: a test can pin a queued entry mid-drain while an arrival
// behind it is bucketed.
type gatedBackendRouter struct {
	err     error
	calls   atomic.Int32
	release chan struct{}
}

func newGatedBackendRouter(err error) *gatedBackendRouter {
	return &gatedBackendRouter{err: err, release: make(chan struct{})}
}

func (r *gatedBackendRouter) Route(_ *types.RoutingContext, _ types.PodList) (string, error) {
	if r.calls.Add(1) == 2 {
		<-r.release
	}
	return "", r.err
}

// releaseAll unblocks the held Route call; idempotent so a deferred call after a
// failed assertion cannot hang the serve goroutine.
func (r *gatedBackendRouter) releaseAll() {
	select {
	case <-r.release:
	default:
		close(r.release)
	}
}

func newQueueTestPod() *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "queue-test-pod", Namespace: "default"},
		Status:     v1.PodStatus{PodIP: "10.0.0.1"},
	}
}

type metricEmission struct {
	name        string
	value       float64
	labelNames  []string
	labelValues []string
}

// metricCapture records counter and gauge emissions while the hooks are installed.
type metricCapture struct {
	mu       sync.Mutex
	counters []metricEmission
	gauges   []metricEmission
	restore  func()
}

// metricHook is the signature shared by the gauge and counter emission hooks.
type metricHook func(name string, help string, value float64, labelNames []string, labelValues ...string)

// The metrics.*FnForTest hooks are plain package variables, and a queueRouter's serve
// goroutine keeps reading them for as long as the process lives: routers are never
// stopped, including the ones the Ginkgo SLO suite creates through the cache. A test that
// reassigned the variable would therefore race with a router left over from an earlier
// test. Instead, init installs one dispatching hook per variable, before any goroutine
// exists, and tests retarget it through these atomic pointers; nil falls through to the
// hook that was in place at startup.
var (
	activeGaugeHook   atomic.Pointer[metricHook]
	activeCounterHook atomic.Pointer[metricHook]
)

func init() {
	defaultGauge := metrics.SetGaugeMetricFnForTest
	metrics.SetGaugeMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		if hook := activeGaugeHook.Load(); hook != nil {
			(*hook)(name, help, value, labelNames, labelValues...)
			return
		}
		defaultGauge(name, help, value, labelNames, labelValues...)
	}
	defaultCounter := metrics.IncrementCounterMetricFnForTest
	metrics.IncrementCounterMetricFnForTest = func(name string, help string, value float64, labelNames []string, labelValues ...string) {
		if hook := activeCounterHook.Load(); hook != nil {
			(*hook)(name, help, value, labelNames, labelValues...)
			return
		}
		defaultCounter(name, help, value, labelNames, labelValues...)
	}
}

// setGaugeMetricHook routes gauge emissions to hook and returns the function that puts
// the previous target back.
func setGaugeMetricHook(hook metricHook) (restore func()) {
	previous := activeGaugeHook.Swap(&hook)
	return func() { activeGaugeHook.Store(previous) }
}

// setCounterMetricHook routes counter emissions to hook and returns the function that
// puts the previous target back.
func setCounterMetricHook(hook metricHook) (restore func()) {
	previous := activeCounterHook.Swap(&hook)
	return func() { activeCounterHook.Store(previous) }
}

func startMetricCapture() *metricCapture {
	capture := &metricCapture{}
	restoreCounter := setCounterMetricHook(func(name string, _ string, value float64, labelNames []string, labelValues ...string) {
		capture.mu.Lock()
		defer capture.mu.Unlock()
		capture.counters = append(capture.counters, newMetricEmission(name, value, labelNames, labelValues))
	})
	restoreGauge := setGaugeMetricHook(func(name string, _ string, value float64, labelNames []string, labelValues ...string) {
		capture.mu.Lock()
		defer capture.mu.Unlock()
		capture.gauges = append(capture.gauges, newMetricEmission(name, value, labelNames, labelValues))
	})
	capture.restore = func() {
		restoreCounter()
		restoreGauge()
	}
	return capture
}

func newMetricEmission(name string, value float64, labelNames []string, labelValues []string) metricEmission {
	return metricEmission{
		name:        name,
		value:       value,
		labelNames:  append([]string(nil), labelNames...),
		labelValues: append([]string(nil), labelValues...),
	}
}

func (c *metricCapture) countersFor(metricName string) []metricEmission {
	c.mu.Lock()
	defer c.mu.Unlock()
	return filterEmissions(c.counters, metricName)
}

func (c *metricCapture) gaugesFor(metricName string) []metricEmission {
	c.mu.Lock()
	defer c.mu.Unlock()
	return filterEmissions(c.gauges, metricName)
}

func filterEmissions(emissions []metricEmission, metricName string) []metricEmission {
	var out []metricEmission
	for _, e := range emissions {
		if e.name == metricName {
			out = append(out, e)
		}
	}
	return out
}

func labelValue(e metricEmission, labelName string) string {
	for i, name := range e.labelNames {
		if name == labelName && i < len(e.labelValues) {
			return e.labelValues[i]
		}
	}
	return ""
}

// waitForEmissions polls until at least want emissions were recorded, so the
// test can observe emissions made by queueRouter's serve goroutine.
func waitForEmissions(t *testing.T, get func() []metricEmission, want int) []metricEmission {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	got := get()
	for len(got) < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		got = get()
	}
	return got
}

// waitForSignal fails the test if sig is not closed within the same 5s budget
// waitForEmissions uses, so a serve goroutine that never gets there reports a clean
// failure instead of hanging the test binary.
func waitForSignal(t *testing.T, sig <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-sig:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

var queueWaitBucketPattern = regexp.MustCompile(`^\d+(-\d+)?ms(\+)?$`)

func TestQueueWaitBucketLabel(t *testing.T) {
	cases := []struct {
		wait time.Duration
		want string
	}{
		{0, "0-10ms"},
		{-time.Second, "0-10ms"},
		{9 * time.Millisecond, "0-10ms"},
		{10 * time.Millisecond, "10-50ms"},
		{49 * time.Millisecond, "10-50ms"},
		{50 * time.Millisecond, "50-100ms"},
		{1500 * time.Millisecond, "1000-5000ms"},
		{9 * time.Second, "5000-10000ms"},
		{10 * time.Second, "10000-30000ms"},
		{30 * time.Second, "30000-60000ms"},
		{60 * time.Second, "60000ms+"},
		{5 * time.Minute, "60000ms+"},
	}
	for _, tc := range cases {
		if got := queueWaitBucketLabel(tc.wait); got != tc.want {
			t.Errorf("queueWaitBucketLabel(%v) = %q, want %q", tc.wait, got, tc.want)
		}
	}
}

func TestQueueOutcomeLabel(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"routed", nil, "routed"},
		{"slo failure", cache.ErrorSLOFailureRequest, "slo_failure"},
		{"wrapped slo failure", fmt.Errorf("route: %w", cache.ErrorSLOFailureRequest), "slo_failure"},
		{"capacity reached", cache.ErrorLoadCapacityReached, "capacity_reached"},
		{"unexpected error", errors.New("no candidate"), "error"},
	}
	for _, tc := range cases {
		if got := queueOutcomeLabel(tc.err); got != tc.want {
			t.Errorf("%s: queueOutcomeLabel(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestQueueMetricsRegistered(t *testing.T) {
	for _, name := range []string{
		metrics.GatewayQueueWaitTimeBucketTotal,
		metrics.GatewayQueuePendingRequests,
		metrics.GatewayQueueOutcomeTotal,
		metrics.GatewayQueueFIFOFallbackTotal,
		metrics.GatewayQueueEstimatedWaitBucketTotal,
	} {
		if _, ok := metrics.Metrics[name]; !ok {
			t.Errorf("gateway queue metric %s is not registered", name)
		}
	}
}

func TestQueueRouterEmitsQueueMetricsByOutcome(t *testing.T) {
	cases := []struct {
		name     string
		routeErr error
		want     string
	}{
		{"routed", nil, "routed"},
		{"slo failure", cache.ErrorSLOFailureRequest, "slo_failure"},
		{"capacity reached", cache.ErrorLoadCapacityReached, "capacity_reached"},
		{"unexpected error", errors.New("backend selection failed"), "error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache.InitForTest()
			capture := startMetricCapture()
			defer capture.restore()

			router, err := NewQueueRouter(fakeBackendRouter{err: tc.routeErr}, &fakeRouterQueue{})
			if err != nil {
				t.Fatalf("NewQueueRouter() error = %v", err)
			}

			ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-"+tc.name, "")
			pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)

			if _, err := router.Route(ctx, pods); !errors.Is(err, tc.routeErr) {
				t.Fatalf("Route() error = %v, want %v", err, tc.routeErr)
			}

			outcomes := waitForEmissions(t, func() []metricEmission {
				return capture.countersFor(metrics.GatewayQueueOutcomeTotal)
			}, 1)
			if len(outcomes) != 1 {
				t.Fatalf("expected 1 outcome emission, got %d", len(outcomes))
			}
			if got := labelValue(outcomes[0], "outcome"); got != tc.want {
				t.Fatalf("outcome label = %q, want %q", got, tc.want)
			}
			if got := labelValue(outcomes[0], "model"); got != "test-model" {
				t.Fatalf("model label = %q, want %q", got, "test-model")
			}

			waits := waitForEmissions(t, func() []metricEmission {
				return capture.countersFor(metrics.GatewayQueueWaitTimeBucketTotal)
			}, 1)
			if len(waits) != 1 {
				t.Fatalf("expected 1 wait bucket emission, got %d", len(waits))
			}
			if bucket := labelValue(waits[0], "bucket"); !queueWaitBucketPattern.MatchString(bucket) {
				t.Fatalf("wait bucket label = %q, want a low-highms bucket", bucket)
			}

			pending := waitForEmissions(t, func() []metricEmission {
				return capture.gaugesFor(metrics.GatewayQueuePendingRequests)
			}, 2)
			if len(pending) != 2 {
				t.Fatalf("expected 2 pending gauge emissions, got %d", len(pending))
			}
			if pending[0].value != 1 || pending[1].value != 0 {
				t.Fatalf("pending gauge values = [%v %v], want [1 0]", pending[0].value, pending[1].value)
			}
		})
	}
}

// scriptedLenQueue reports a strictly increasing depth on every Len() call so tests
// can check the order in which samples are published.
type scriptedLenQueue struct {
	fakeRouterQueue
	calls atomic.Int64
}

func (q *scriptedLenQueue) Len() int {
	return int(q.calls.Add(1))
}

// TestQueuePendingGaugeSamplesAreSerialized pins the contract that sampling the depth
// and publishing it is one atomic pair. The publication hook holds the first sample
// briefly, which gives an unserialized pair time to overtake it: a later sample then
// lands first and the earlier one is published last, so the order stops increasing.
func TestQueuePendingGaugeSamplesAreSerialized(t *testing.T) {
	cache.InitForTest()

	var mu sync.Mutex
	var published []float64
	restore := setGaugeMetricHook(func(name string, _ string, value float64, _ []string, _ ...string) {
		if name != metrics.GatewayQueuePendingRequests {
			return
		}
		if value == 1 {
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		published = append(published, value)
	})
	defer restore()

	router := &queueRouter{queue: &scriptedLenQueue{}}
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-serialized", "")
	entry := types.NewQueueEntry(ctx, time.Now())

	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			router.updateQueuePendingMetric(entry)
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(published) != workers {
		t.Fatalf("published %d samples, want %d", len(published), workers)
	}
	for i := 1; i < len(published); i++ {
		if published[i] <= published[i-1] {
			t.Fatalf("depth samples were published out of order: %v then %v", published[i-1], published[i])
		}
	}
}

// failingOnceDequeueQueue fails the first Dequeue, leaving the request enqueued the way
// the queue's fail-closed "subqueue not found" path does, and succeeds afterwards.
type failingOnceDequeueQueue struct {
	fakeRouterQueue
	dequeues int
}

func (q *failingOnceDequeueQueue) Dequeue(ts time.Time) (*types.QueueEntry, error) {
	q.mu.Lock()
	q.dequeues++
	attempt := q.dequeues
	q.mu.Unlock()
	if attempt == 1 {
		return nil, errors.New("subqueue not found")
	}
	return q.fakeRouterQueue.Dequeue(ts)
}

// TestQueueRouterDoesNotCountFailedDequeues pins the departure metrics to successful
// dequeues: when Dequeue fails the request stays queued, the next Peek routes the same
// context again, and only its eventual successful dequeue may count as a departure.
func TestQueueRouterDoesNotCountFailedDequeues(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	backendErr := errors.New("backend selection failed")
	router, err := NewQueueRouter(fakeBackendRouter{err: backendErr}, &failingOnceDequeueQueue{})
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-failed-dequeue", "")
	pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)

	if _, err := router.Route(ctx, pods); !errors.Is(err, backendErr) {
		t.Fatalf("Route() error = %v, want %v", err, backendErr)
	}

	// Three gauge reports: the enqueue, the failed dequeue, and the successful retry.
	pending := waitForEmissions(t, func() []metricEmission {
		return capture.gaugesFor(metrics.GatewayQueuePendingRequests)
	}, 3)
	if len(pending) != 3 {
		t.Fatalf("expected 3 pending gauge emissions, got %d", len(pending))
	}

	outcomes := capture.countersFor(metrics.GatewayQueueOutcomeTotal)
	if len(outcomes) != 1 {
		t.Fatalf("expected 1 outcome emission, got %d", len(outcomes))
	}
	if got := labelValue(outcomes[0], "outcome"); got != "error" {
		t.Fatalf("outcome label = %q, want %q", got, "error")
	}
	if waits := capture.countersFor(metrics.GatewayQueueWaitTimeBucketTotal); len(waits) != 1 {
		t.Fatalf("expected 1 wait bucket emission, got %d", len(waits))
	}
}

// gatedDequeueQueue holds the serve goroutine between routing an entry and dequeuing
// it, so a test can recycle the entry's routing context inside that window. The
// started channel fires once serve has reached Dequeue, i.e. after the router has
// already handled the entry.
type gatedDequeueQueue struct {
	fakeRouterQueue
	gate    chan struct{}
	started chan struct{}
	once    sync.Once
}

func newGatedDequeueQueue() *gatedDequeueQueue {
	return &gatedDequeueQueue{
		gate:    make(chan struct{}),
		started: make(chan struct{}),
	}
}

func (q *gatedDequeueQueue) Dequeue(ts time.Time) (*types.QueueEntry, error) {
	q.once.Do(func() { close(q.started) })
	<-q.gate
	return q.fakeRouterQueue.Dequeue(ts)
}

// silentBackendRouter leaves the request blocked: it neither sets a target pod nor
// sets an error, so only a cancellation can unblock the requester while serve is
// held at Dequeue.
type silentBackendRouter struct{}

func (silentBackendRouter) Route(_ *types.RoutingContext, _ types.PodList) (string, error) {
	return "", nil
}

// TestQueueDepartureMetricsSurviveContextRecycle pins the regression reported in
// review: serve may still be between routing an entry and dequeuing it when the
// requester it just unblocked finishes, returns its context to the pool and the next
// request resets that same object. The departure metrics must be attributed to the
// entry that left the queue, not to whichever request the context was recycled for.
func TestQueueDepartureMetricsSurviveContextRecycle(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	queue := newGatedDequeueQueue()
	router, err := NewQueueRouter(fakeBackendRouter{}, queue)
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "original-model", "hello world", "req-recycled", "")
	pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)

	routeDone := make(chan error, 1)
	go func() {
		_, err := router.Route(ctx, pods)
		routeDone <- err
	}()

	// Wait for serve to route the entry (which unblocks Route) and reach Dequeue.
	waitForSignal(t, queue.started, "serve to reach Dequeue")
	if err := <-routeDone; err != nil {
		t.Fatalf("Route() error = %v", err)
	}

	// Replay what requestPool does between two requests: the same object is reset for
	// a different request while the entry is still queued.
	types.RecycleRoutingContextForTest(ctx, context.Background(), types.RoutingAlgorithm("slo"), "recycled-model", "hello world", "req-recycled-next", "")

	close(queue.gate)

	outcomes := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayQueueOutcomeTotal)
	}, 1)
	if len(outcomes) != 1 {
		t.Fatalf("expected 1 outcome emission, got %d", len(outcomes))
	}
	if got := labelValue(outcomes[0], "model"); got != "original-model" {
		t.Fatalf("outcome model label = %q, want %q", got, "original-model")
	}
	if got := labelValue(outcomes[0], "outcome"); got != "routed" {
		t.Fatalf("outcome label = %q, want %q", got, "routed")
	}

	waits := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayQueueWaitTimeBucketTotal)
	}, 1)
	if len(waits) != 1 {
		t.Fatalf("expected 1 wait bucket emission, got %d", len(waits))
	}
	if got := labelValue(waits[0], "model"); got != "original-model" {
		t.Fatalf("wait bucket model label = %q, want %q", got, "original-model")
	}

	pending := waitForEmissions(t, func() []metricEmission {
		return capture.gaugesFor(metrics.GatewayQueuePendingRequests)
	}, 2)
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending gauge emissions, got %d", len(pending))
	}
	for _, e := range pending {
		if got := labelValue(e, "model"); got != "original-model" {
			t.Fatalf("pending gauge model label = %q, want %q", got, "original-model")
		}
	}
}

// TestQueueDepartureMetricsSurviveCancellationRecycle covers the wider window the
// review called out: a cancellation can unblock the requester - and let it recycle
// its context - even though the entry it left behind is still queued and has not
// reached the departure emission yet.
func TestQueueDepartureMetricsSurviveCancellationRecycle(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	queue := newGatedDequeueQueue()
	router, err := NewQueueRouter(silentBackendRouter{}, queue)
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}

	requestCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := types.NewRoutingContext(requestCtx, types.RoutingAlgorithm("slo"), "original-model", "hello world", "req-canceled", "")
	pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)

	routeDone := make(chan error, 1)
	go func() {
		_, err := router.Route(ctx, pods)
		routeDone <- err
	}()

	// The backend never sets a target pod, so only the cancellation unblocks Route.
	waitForSignal(t, queue.started, "serve to reach Dequeue")
	cancel()
	if err := <-routeDone; err == nil {
		t.Fatal("Route() error = nil, want a cancellation error")
	}

	types.RecycleRoutingContextForTest(ctx, context.Background(), types.RoutingAlgorithm("slo"), "recycled-model", "hello world", "req-canceled-next", "")

	close(queue.gate)

	outcomes := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayQueueOutcomeTotal)
	}, 1)
	if len(outcomes) != 1 {
		t.Fatalf("expected 1 outcome emission, got %d", len(outcomes))
	}
	if got := labelValue(outcomes[0], "model"); got != "original-model" {
		t.Fatalf("outcome model label = %q, want %q", got, "original-model")
	}
}

// errTestRouteRejected is what panicRecoveryRouter fails a request with.
var errTestRouteRejected = errors.New("router rejected the request")

// errTestDequeueFailed is what panicRecoveryQueue fails a Dequeue with when it is told to.
var errTestDequeueFailed = errors.New("dequeue failed")

// panicRecoveryQueue is a minimal RouterQueue that can be made to panic inside Peek or
// Dequeue, or fail a Dequeue, so the serve loop's recovery is exercised without a full SLO
// queue setup.
type panicRecoveryQueue struct {
	mu              sync.Mutex
	entries         []*types.QueueEntry
	peeks           int
	dequeues        int
	peekPanics      bool
	dequeuePanics   bool
	dequeueErrors   bool
	dequeueMismatch bool
}

func (q *panicRecoveryQueue) Enqueue(entry *types.QueueEntry, _ time.Time) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ahead := len(q.entries)
	q.entries = append(q.entries, entry)
	return ahead, nil
}

func (q *panicRecoveryQueue) Peek(_ time.Time, _ types.PodList) (*types.QueueEntry, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.peeks++
	if q.peekPanics {
		panic("peek exploded")
	}
	if len(q.entries) == 0 {
		return nil, types.ErrQueueEmpty
	}
	return q.entries[0], nil
}

func (q *panicRecoveryQueue) Dequeue(_ time.Time) (*types.QueueEntry, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dequeues++
	if q.dequeuePanics {
		panic("dequeue exploded")
	}
	if q.dequeueErrors {
		return nil, errTestDequeueFailed
	}
	if q.dequeueMismatch {
		// A drifted queue hands back an entry the loop never peeked, and leaves the
		// candidate where it is.
		return &types.QueueEntry{EnqueuedAt: time.Now()}, nil
	}
	if len(q.entries) == 0 {
		return nil, types.ErrQueueEmpty
	}
	entry := q.entries[0]
	q.entries = q.entries[1:]
	return entry, nil
}

func (q *panicRecoveryQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.entries)
}

func (q *panicRecoveryQueue) counts() (peeks, dequeues int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.peeks, q.dequeues
}

func (q *panicRecoveryQueue) setPeekPanics(panics bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.peekPanics = panics
}

// panicRecoveryRouter panics on the request named by panicRequestID and fails every
// other request, so tests can observe how far the serve loop got without reaching the
// cache.
type panicRecoveryRouter struct {
	mu             sync.Mutex
	calls          []string
	panicRequestID string
}

func (r *panicRecoveryRouter) Route(ctx *types.RoutingContext, _ types.PodList) (string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, ctx.RequestID)
	r.mu.Unlock()
	if ctx.RequestID == r.panicRequestID {
		panic("router exploded")
	}
	return "", errTestRouteRejected
}

func (r *panicRecoveryRouter) routedRequests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// newRecoveryTestRouter wires a queueRouter by hand: the tests route failing requests,
// so the cache is never reached and can stay nil.
func newRecoveryTestRouter(queue types.RouterQueue[*types.QueueEntry], backend types.Router) *queueRouter {
	return &queueRouter{
		router:         backend,
		queue:          queue,
		chRouteTrigger: make(chan types.PodList, 1),
	}
}

func newRecoveryTestEntry(requestID string) *types.QueueEntry {
	ctx := RouterSLO.NewContext(context.Background(), "test-model", "hello", requestID, "")
	return types.NewQueueEntry(ctx, time.Now())
}

// TestServeRecoversRoutePanicAndKeepsDraining covers the panic that starts on the serve
// goroutine while a candidate is routed: the request behind it fails, the candidate is
// dropped instead of being routed again, and the entries behind it still go through.
func TestServeRecoversRoutePanicAndKeepsDraining(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{}
	poisoned := newRecoveryTestEntry("req-poisoned")
	followUp := newRecoveryTestEntry("req-follow-up")
	_, err := testQueue.Enqueue(poisoned, time.Now())
	require.NoError(t, err)
	_, err = testQueue.Enqueue(followUp, time.Now())
	require.NoError(t, err)

	backend := &panicRecoveryRouter{panicRequestID: "req-poisoned"}
	router := newRecoveryTestRouter(testQueue, backend)
	go router.serve()
	router.chRouteTrigger <- nil

	require.Eventually(t, func() bool {
		return len(backend.routedRequests()) == 2 && testQueue.Len() == 0
	}, 5*time.Second, 5*time.Millisecond, "the drain loop must move on to the next candidate")

	assert.Equal(t, []string{"req-poisoned", "req-follow-up"}, backend.routedRequests())
	assert.True(t, poisoned.HasError(), "the request behind the panic must be failed")
	assert.ErrorIs(t, poisoned.GetError(), errRouteRecovered)
	assert.ErrorIs(t, followUp.GetError(), errTestRouteRejected)

	panics := capture.countersFor(metrics.GatewayRequestPanicTotal)
	require.Len(t, panics, 1, "the recovered panic must be counted once")
	assert.Equal(t, 1.0, panics[0].value)
	assert.Equal(t, metrics.GatewayPodName(), labelValue(panics[0], "pod_name"))

	// The dropped candidate and the follow-up both left the queue through an error.
	outcomes := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayQueueOutcomeTotal)
	}, 2)
	require.Len(t, outcomes, 2)
	for _, outcome := range outcomes {
		assert.Equal(t, queueOutcomeError, labelValue(outcome, "outcome"))
	}

	pending := waitForEmissions(t, func() []metricEmission {
		return capture.gaugesFor(metrics.GatewayQueuePendingRequests)
	}, 2)
	require.Len(t, pending, 2)
	assert.Equal(t, 1.0, pending[0].value, "the depth is sampled again after the candidate is dropped")
	assert.Equal(t, 0.0, pending[1].value, "the depth is 0 once the follow-up leaves the queue")
}

// TestServeRecoversDequeuePanicWithoutRetrying pins that a panic inside Dequeue stops the
// drain: the queue is at an unknown position, so the entry is not dequeued twice.
func TestServeRecoversDequeuePanicWithoutRetrying(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{dequeuePanics: true}
	request := newRecoveryTestEntry("req-1")
	_, err := testQueue.Enqueue(request, time.Now())
	require.NoError(t, err)

	router := newRecoveryTestRouter(testQueue, &panicRecoveryRouter{})
	go router.serve()
	router.chRouteTrigger <- nil

	panics := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayRequestPanicTotal)
	}, 1)
	require.Len(t, panics, 1)

	// Give an implementation that advances after the panic time to run the Dequeue it
	// would then attempt.
	time.Sleep(50 * time.Millisecond)
	peeks, dequeues := testQueue.counts()
	assert.Equal(t, 1, peeks, "draining must stop after a panic inside Dequeue")
	assert.Equal(t, 1, dequeues, "a panic inside Dequeue must not trigger another Dequeue")
	assert.Equal(t, 1, testQueue.Len(), "the entry stays queued when Dequeue panics")
	assert.True(t, request.HasError())
	assert.Empty(t, capture.countersFor(metrics.GatewayQueueOutcomeTotal),
		"an entry that did not verifiably leave the queue is not reported as a departure")
}

// TestServeRecoversPeekPanicAndStopsDraining also checks that the goroutine survives: the
// same serve loop routes the request once the queue stops panicking.
func TestServeRecoversPeekPanicAndStopsDraining(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{peekPanics: true}
	request := newRecoveryTestEntry("req-1")
	require.NoError(t, enqueueNoErr(testQueue, request, time.Now()))

	backend := &panicRecoveryRouter{}
	router := newRecoveryTestRouter(testQueue, backend)
	go router.serve()
	router.chRouteTrigger <- nil

	panics := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayRequestPanicTotal)
	}, 1)
	require.Len(t, panics, 1)

	time.Sleep(50 * time.Millisecond)
	peeks, dequeues := testQueue.counts()
	assert.Equal(t, 1, peeks, "draining must stop when Peek panics")
	assert.Equal(t, 0, dequeues, "nothing is dequeued when Peek panics")
	assert.False(t, request.HasError(), "the request was never peeked, so it stays queued")
	assert.Equal(t, 1, testQueue.Len())

	testQueue.setPeekPanics(false)
	router.chRouteTrigger <- nil
	require.Eventually(t, func() bool { return testQueue.Len() == 0 }, 5*time.Second, 5*time.Millisecond,
		"the serve goroutine must survive a panic that it recovered from")
	assert.Equal(t, []string{"req-1"}, backend.routedRequests())
}

// TestServeStopsDrainingWhenTheCandidateCannotBeDropped covers the recovery failing to
// drop the candidate that panicked: the entry stays queued, nothing is reported for a
// departure that did not happen, and the loop waits for the next trigger. Dropping it can
// fail with an error, or raise a second panic that is recovered as well.
func TestServeStopsDrainingWhenTheCandidateCannotBeDropped(t *testing.T) {
	cases := []struct {
		name       string
		queue      *panicRecoveryQueue
		wantPanics int
	}{
		{"dequeue returns an error", &panicRecoveryQueue{dequeueErrors: true}, 1},
		{"dequeue panics again", &panicRecoveryQueue{dequeuePanics: true}, 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := startMetricCapture()
			defer capture.restore()

			poisoned := newRecoveryTestEntry("req-poisoned")
			require.NoError(t, enqueueNoErr(tc.queue, poisoned, time.Now()))

			backend := &panicRecoveryRouter{panicRequestID: "req-poisoned"}
			router := newRecoveryTestRouter(tc.queue, backend)
			go router.serve()
			router.chRouteTrigger <- nil

			panics := waitForEmissions(t, func() []metricEmission {
				return capture.countersFor(metrics.GatewayRequestPanicTotal)
			}, tc.wantPanics)
			require.Len(t, panics, tc.wantPanics)

			time.Sleep(50 * time.Millisecond)
			peeks, dequeues := tc.queue.counts()
			assert.Equal(t, 1, peeks, "draining stops when the candidate cannot be dropped")
			assert.Equal(t, 1, dequeues, "a failed drop is not retried")
			assert.Equal(t, 1, tc.queue.Len(), "the entry stays queued")
			assert.True(t, poisoned.HasError())
			assert.Empty(t, capture.countersFor(metrics.GatewayQueueOutcomeTotal),
				"a departure that did not happen is not reported")
		})
	}
}

// TestServeStopsDrainingWhenTheQueueHandsBackAnotherEntry covers a Dequeue that returns an
// entry other than the candidate the loop peeked: the queue no longer matches what the
// loop acted on, so draining stops, the candidate stays queued, and its departure is not
// reported as one that verifiably happened.
func TestServeStopsDrainingWhenTheQueueHandsBackAnotherEntry(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{dequeueMismatch: true}
	poisoned := newRecoveryTestEntry("req-poisoned")
	require.NoError(t, enqueueNoErr(testQueue, poisoned, time.Now()))

	backend := &panicRecoveryRouter{panicRequestID: "req-poisoned"}
	router := newRecoveryTestRouter(testQueue, backend)
	go router.serve()
	router.chRouteTrigger <- nil

	panics := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayRequestPanicTotal)
	}, 1)
	require.Len(t, panics, 1)

	time.Sleep(50 * time.Millisecond)
	peeks, dequeues := testQueue.counts()
	assert.Equal(t, 1, peeks, "draining stops when the queue disagrees with the peeked candidate")
	assert.Equal(t, 1, dequeues, "the mismatched dequeue is not retried")
	assert.Equal(t, 1, testQueue.Len(), "the candidate stays queued")
	assert.True(t, poisoned.HasError())
	assert.Empty(t, capture.countersFor(metrics.GatewayQueueOutcomeTotal),
		"the candidate did not verifiably leave the queue, so no departure is reported")

	pending := waitForEmissions(t, func() []metricEmission {
		return capture.gaugesFor(metrics.GatewayQueuePendingRequests)
	}, 1)
	require.Len(t, pending, 1)
	assert.Equal(t, 1.0, pending[0].value, "the depth is sampled again for the stopped drain")
}

// TestServeRecoversPanicOnAnEntryWithoutRoutingContext covers the guard around failing the
// request: a queue may hand back an entry that carries no routing context, and failing it
// must not raise a second panic while the first one is being handled.
func TestServeRecoversPanicOnAnEntryWithoutRoutingContext(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{}
	entry := &types.QueueEntry{EnqueuedAt: time.Now()}
	require.NoError(t, enqueueNoErr(testQueue, entry, time.Now()))

	// The stub router reads the context it is handed, so an entry without one raises the
	// panic this test recovers from.
	router := newRecoveryTestRouter(testQueue, &panicRecoveryRouter{})
	go router.serve()
	router.chRouteTrigger <- nil

	panics := waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayRequestPanicTotal)
	}, 1)
	require.Len(t, panics, 1)

	// Give a nested panic time to show up before pinning that there was none.
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, capture.countersFor(metrics.GatewayRequestPanicTotal), 1,
		"the recovery must not raise a panic of its own")

	_, dequeues := testQueue.counts()
	assert.Equal(t, 1, dequeues)
	assert.Equal(t, 0, testQueue.Len(), "the entry is dropped like any other recovered candidate")
}

func TestServeRoutesRequestsWithoutPanic(t *testing.T) {
	capture := startMetricCapture()
	defer capture.restore()

	testQueue := &panicRecoveryQueue{}
	request := newRecoveryTestEntry("req-1")
	require.NoError(t, enqueueNoErr(testQueue, request, time.Now()))

	backend := &panicRecoveryRouter{}
	router := newRecoveryTestRouter(testQueue, backend)
	go router.serve()
	router.chRouteTrigger <- nil

	require.Eventually(t, func() bool { return testQueue.Len() == 0 }, 5*time.Second, 5*time.Millisecond)

	assert.Equal(t, []string{"req-1"}, backend.routedRequests())
	assert.True(t, request.HasError(), "the router rejected the request")
	assert.Empty(t, capture.countersFor(metrics.GatewayRequestPanicTotal))
}

// failingQueue is a RouterQueue whose Enqueue or Peek fail with a set error.
type failingQueue struct {
	panicRecoveryQueue
	enqueueErr error
	peekErr    error
}

func (q *failingQueue) Enqueue(entry *types.QueueEntry, now time.Time) (int, error) {
	if q.enqueueErr != nil {
		return 0, q.enqueueErr
	}
	return q.panicRecoveryQueue.Enqueue(entry, now)
}

func (q *failingQueue) Peek(now time.Time, pods types.PodList) (*types.QueueEntry, error) {
	if q.peekErr != nil {
		return nil, q.peekErr
	}
	return q.panicRecoveryQueue.Peek(now, pods)
}

// A Peek that fails (other than on an empty queue) stops the drain without routing anything.
func TestRouteNextStopsOnPeekError(t *testing.T) {
	testQueue := &failingQueue{peekErr: errors.New("peek failed")}
	require.NoError(t, enqueueNoErr(&testQueue.panicRecoveryQueue, newRecoveryTestEntry("req-1"), time.Now()))
	backend := &panicRecoveryRouter{}
	router := newRecoveryTestRouter(testQueue, backend)

	assert.False(t, router.routeNext(nil))
	assert.Empty(t, backend.routedRequests())
	assert.Equal(t, 1, router.Len())
}

// A Dequeue that fails, or hands back a different entry than the one just routed, leaves the
// candidate queued and reports no departure: reporting one would count it twice once the
// candidate is dequeued for real.
func TestRouteNextDoesNotReportDepartureWithoutVerifiedDequeue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		queue *panicRecoveryQueue
	}{
		{name: "dequeue error", queue: &panicRecoveryQueue{dequeueErrors: true}},
		{name: "dequeue mismatch", queue: &panicRecoveryQueue{dequeueMismatch: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := startMetricCapture()
			defer capture.restore()

			entry := newRecoveryTestEntry("req-1")
			require.NoError(t, enqueueNoErr(tc.queue, entry, time.Now()))
			backend := &panicRecoveryRouter{}
			router := newRecoveryTestRouter(tc.queue, backend)

			assert.True(t, router.routeNext(nil), "the drain loop may continue after a non-panicking dequeue failure")
			assert.Equal(t, []string{"req-1"}, backend.routedRequests())
			assert.Equal(t, 1, tc.queue.Len(), "the candidate stays queued")
			assert.ErrorIs(t, entry.GetError(), errTestRouteRejected)
			assert.Empty(t, capture.countersFor(metrics.GatewayQueueOutcomeTotal))
		})
	}
}

func TestQueueRouterRouteRejectsBeforeEnqueueing(t *testing.T) {
	t.Run("no pods", func(t *testing.T) {
		router := newRecoveryTestRouter(&panicRecoveryQueue{}, &panicRecoveryRouter{})
		ctx := RouterSLO.NewContext(context.Background(), "test-model", "hello", "req-no-pods", "")
		_, err := router.Route(ctx, newMockPodList(nil, nil))
		require.Error(t, err)
		assert.Zero(t, router.Len())
	})
	t.Run("nil context only triggers a drain", func(t *testing.T) {
		router := newRecoveryTestRouter(&panicRecoveryQueue{}, &panicRecoveryRouter{})
		pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)
		addr, err := router.Route(nil, pods)
		require.NoError(t, err)
		assert.Empty(t, addr)
		select {
		case got := <-router.chRouteTrigger:
			assert.Equal(t, pods, got)
		default:
			t.Fatal("a nil-context Route must trigger the serve loop")
		}
	})
}

func TestQueueRouterRouteReturnsEnqueueError(t *testing.T) {
	enqueueErr := errors.New("queue full")
	router := newRecoveryTestRouter(&failingQueue{enqueueErr: enqueueErr}, &panicRecoveryRouter{})
	router.cache = &requestCountCache{}
	ctx := RouterSLO.NewContext(context.Background(), "test-model", "hello", "req-full", "")

	_, err := router.Route(ctx, newMockPodList([]*v1.Pod{newQueueTestPod()}, nil))
	assert.ErrorIs(t, err, enqueueErr)
	assert.Zero(t, router.Len())
	select {
	case <-router.chRouteTrigger:
		t.Fatal("a rejected request must not trigger the serve loop")
	default:
	}
}

// requestCountCache accepts AddRequestCount and nothing else: any other cache call panics
// through the nil embedded interface.
type requestCountCache struct {
	cache.Cache
}

func (c *requestCountCache) AddRequestCount(*types.RoutingContext, string, string) int64 { return 0 }

// enqueueNoErr adapts the two-value Enqueue for require.NoError call sites.
func enqueueNoErr(q types.RouterQueue[*types.QueueEntry], entry *types.QueueEntry, now time.Time) error {
	_, err := q.Enqueue(entry, now)
	return err
}

// newQueuedTestEntry builds a queued entry the way Route does, so tests can preload a
// queue before an arrival without going through the router.
func newQueuedTestEntry(requestID string) *types.QueueEntry {
	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", requestID, "")
	return types.NewQueueEntry(ctx, time.Now())
}

func TestDrainRateTracker(t *testing.T) {
	now := time.Now()
	tracker := &drainRateTracker{}

	if rate, ok := tracker.rate(now); ok || rate != 0 {
		t.Fatalf("rate() = (%v, %v) with no departures, want (0, false)", rate, ok)
	}

	// One departure is a point, not a rate: no interval has been observed, so the
	// estimate stays unknown instead of being fabricated from the fixed window.
	single := &drainRateTracker{}
	single.record(now)
	if rate, ok := single.rate(now); ok || rate != 0 {
		t.Fatalf("rate() = (%v, %v) with one departure, want (0, false)", rate, ok)
	}

	// Departures must be recorded oldest-first: record assumes appends arrive in
	// time order so the slice stays sorted and prune can cut from the front.
	for i := 4; i >= 0; i-- {
		tracker.record(now.Add(-time.Duration(i) * time.Second))
	}
	// 5 departures spanning 4s carry 4 intervals: the rate is 4/4s = 1 per second,
	// measured over the observed span rather than the fixed window.
	rate, ok := tracker.rate(now)
	if !ok {
		t.Fatal("rate() reported no departures after 5 records")
	}
	if want := 1.0; rate != want {
		t.Fatalf("rate() = %v, want %v", rate, want)
	}

	// Departures at the same instant have no span between them: still unknown.
	flat := &drainRateTracker{}
	flat.record(now)
	flat.record(now)
	if rate, ok := flat.rate(now); ok || rate != 0 {
		t.Fatalf("rate() = (%v, %v) with a zero span, want (0, false)", rate, ok)
	}

	// A departure older than the window must not count.
	stale := &drainRateTracker{}
	stale.record(now.Add(-estimatedWaitWindow - time.Second))
	if rate, ok := stale.rate(now); ok || rate != 0 {
		t.Fatalf("rate() = (%v, %v) with only an expired departure, want (0, false)", rate, ok)
	}
}

// TestDrainRateTrackerPruneReleasesBuffer pins that once every departure has
// expired, prune drops the backing array instead of pinning the peak a burst grew.
func TestDrainRateTrackerPruneReleasesBuffer(t *testing.T) {
	now := time.Now()
	tracker := &drainRateTracker{}
	for i := 0; i < 8; i++ {
		tracker.record(now.Add(-estimatedWaitWindow - time.Minute + time.Duration(i)*time.Second))
	}
	if cap(tracker.departures) == 0 {
		t.Fatal("expected a backing array while departures are tracked")
	}
	if _, ok := tracker.rate(now); ok {
		t.Fatal("rate() reported departures after all of them expired")
	}
	if tracker.departures != nil {
		t.Fatalf("departures = %v after full expiry, want nil so the peak array is released", tracker.departures)
	}

	// A partial prune keeps the live entries in order.
	live := &drainRateTracker{}
	live.record(now.Add(-estimatedWaitWindow - time.Second)) // expires
	for i := 2; i >= 0; i-- {
		live.record(now.Add(-time.Duration(i) * time.Second))
	}
	rate, ok := live.rate(now)
	if !ok {
		t.Fatal("rate() reported no departures after a partial prune")
	}
	// 3 live departures spanning 2s: 2 intervals / 2s = 1 per second.
	if want := 1.0; rate != want {
		t.Fatalf("rate() = %v, want %v", rate, want)
	}
	if len(live.departures) != 3 || live.departures[0] != now.Add(-2*time.Second) {
		t.Fatalf("departures = %v after partial prune, want the 3 live entries oldest-first", live.departures)
	}
}

// TestQueueEstimatedWaitMetricEmptyQueue pins that an arrival at an empty queue counts
// as no wait, whatever the drain rate would say.
func TestQueueEstimatedWaitMetricEmptyQueue(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	router, err := NewQueueRouter(fakeBackendRouter{}, &fakeRouterQueue{})
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-empty", "")
	if _, err := router.Route(ctx, newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)); err != nil {
		t.Fatalf("Route() error = %v", err)
	}

	estimates := capture.countersFor(metrics.GatewayQueueEstimatedWaitBucketTotal)
	if len(estimates) != 1 {
		t.Fatalf("expected 1 estimated-wait emission, got %d", len(estimates))
	}
	if got := labelValue(estimates[0], "bucket"); got != "0-10ms" {
		t.Fatalf("bucket = %q, want %q for an empty queue", got, "0-10ms")
	}
	if got := labelValue(estimates[0], "model"); got != "test-model" {
		t.Fatalf("model label = %q, want %q", got, "test-model")
	}
}

// estimatedWaitBucketForPreload routes one request against a queue preloaded with
// ahead entries and returns the estimated-wait bucket it was counted under. seed
// controls how many successful departures the drain tracker is primed with.
func estimatedWaitBucketForPreload(t *testing.T, ahead int, seed int, backendErr error) string {
	t.Helper()
	queue := &fakeRouterQueue{}
	for i := 0; i < ahead; i++ {
		if _, err := queue.Enqueue(newQueuedTestEntry(fmt.Sprintf("req-pre-%d", i)), time.Now()); err != nil {
			t.Fatalf("preload Enqueue() error = %v", err)
		}
	}

	router, err := NewQueueRouter(fakeBackendRouter{err: backendErr}, queue)
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}
	tracker := &router.(*queueRouter).drain
	// The drain rate is measured over the observed departure span, so seed records
	// 2s apart: any seed > 1 yields a 0.5 departures/sec rate.
	seedStart := time.Now().Add(-time.Duration(seed-1) * 2 * time.Second)
	for i := 0; i < seed; i++ {
		tracker.record(seedStart.Add(time.Duration(i) * 2 * time.Second))
	}

	ctx := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-arrive", "")
	if _, err := router.Route(ctx, newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)); !errors.Is(err, backendErr) {
		t.Fatalf("Route() error = %v, want %v", err, backendErr)
	}
	return ""
}

// TestQueueEstimatedWaitMetricUnknownWithoutDepartures pins that a queued arrival with
// no observed departure in the window goes to the unknown bucket instead of getting a
// fabricated wait.
func TestQueueEstimatedWaitMetricUnknownWithoutDepartures(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	estimatedWaitBucketForPreload(t, 1, 0, nil)

	estimates := capture.countersFor(metrics.GatewayQueueEstimatedWaitBucketTotal)
	if len(estimates) != 1 {
		t.Fatalf("expected 1 estimated-wait emission, got %d", len(estimates))
	}
	if got := labelValue(estimates[0], "bucket"); got != queueEstimatedWaitUnknownBucket {
		t.Fatalf("bucket = %q, want %q with no departures in the window", got, queueEstimatedWaitUnknownBucket)
	}
}

// TestQueueEstimatedWaitMetricWithDrainRate pins that a queued arrival is bucketed by
// (queued + 1) / drain rate once departures have been observed, with the same bucket
// strings as the actual-wait series.
func TestQueueEstimatedWaitMetricWithDrainRate(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	estimatedWaitBucketForPreload(t, 1, 5, nil)

	estimates := capture.countersFor(metrics.GatewayQueueEstimatedWaitBucketTotal)
	if len(estimates) != 1 {
		t.Fatalf("expected 1 estimated-wait emission, got %d", len(estimates))
	}
	bucket := labelValue(estimates[0], "bucket")
	if !queueWaitBucketPattern.MatchString(bucket) {
		t.Fatalf("bucket = %q, want a low-highms bucket like the actual-wait series", bucket)
	}
	// 2 requests ahead-inclusive at 0.5 departures/sec estimates a 4s wait.
	if bucket != "1000-5000ms" {
		t.Fatalf("bucket = %q, want %q for (1+1) / 0.5 per second", bucket, "1000-5000ms")
	}
}

// TestQueueEstimatedWaitMetricErrorDeparturesExcluded pins that a request leaving the
// queue with a routing error does not feed the drain rate: it never occupied a
// backend, so counting it would overstate served capacity.
func TestQueueEstimatedWaitMetricErrorDeparturesExcluded(t *testing.T) {
	cache.InitForTest()
	capture := startMetricCapture()
	defer capture.restore()

	routeErr := errors.New("backend selection failed")
	queue := &fakeRouterQueue{}
	// The backend holds its second Route call until the test releases it: serve()
	// unblocks Route(ctx1) via SetError before it finishes Dequeue, so without the
	// gate the drain loop can already have routed and dequeued the preloaded entry
	// by the time ctx2 snapshots its queue position, and the second bucket below
	// flakes to the empty-queue bucket.
	backend := newGatedBackendRouter(routeErr)
	defer backend.releaseAll()
	router, err := NewQueueRouter(backend, queue)
	if err != nil {
		t.Fatalf("NewQueueRouter() error = %v", err)
	}
	pods := newMockPodList([]*v1.Pod{newQueueTestPod()}, nil)

	// The first request arrives at an empty queue and leaves with a routing error.
	// If that error departure fed the drain rate, the second, queued arrival below
	// would be bucketed by it instead of reporting unknown.
	ctx1 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-err", "")
	if _, err := router.Route(ctx1, pods); !errors.Is(err, routeErr) {
		t.Fatalf("Route() error = %v, want %v", err, routeErr)
	}

	if _, err := queue.Enqueue(newQueuedTestEntry("req-pre"), time.Now()); err != nil {
		t.Fatalf("preload Enqueue() error = %v", err)
	}
	// While the gate holds, the preloaded entry cannot leave the queue: whether or
	// not serve() has finished dequeuing ctx1, at least req-pre is ahead of ctx2.
	// Route blocks until the request is routed, so it runs in a goroutine; its
	// estimated-wait emission happens synchronously before that wait, and once it
	// has landed the drain can be released.
	ctx2 := types.NewRoutingContext(context.Background(), types.RoutingAlgorithm("slo"), "test-model", "hello world", "req-queued", "")
	route2Err := make(chan error, 1)
	go func() {
		_, err := router.Route(ctx2, pods)
		route2Err <- err
	}()
	waitForEmissions(t, func() []metricEmission {
		return capture.countersFor(metrics.GatewayQueueEstimatedWaitBucketTotal)
	}, 2)
	backend.releaseAll()
	if err := <-route2Err; !errors.Is(err, routeErr) {
		t.Fatalf("Route() error = %v, want %v", err, routeErr)
	}

	estimates := capture.countersFor(metrics.GatewayQueueEstimatedWaitBucketTotal)
	if len(estimates) != 2 {
		t.Fatalf("expected 2 estimated-wait emissions, got %d", len(estimates))
	}
	if got := labelValue(estimates[0], "bucket"); got != "0-10ms" {
		t.Fatalf("first bucket = %q, want %q for an empty queue", got, "0-10ms")
	}
	if got := labelValue(estimates[1], "bucket"); got != queueEstimatedWaitUnknownBucket {
		t.Fatalf("second bucket = %q, want %q: the error departure must not feed the drain rate", got, queueEstimatedWaitUnknownBucket)
	}
}
