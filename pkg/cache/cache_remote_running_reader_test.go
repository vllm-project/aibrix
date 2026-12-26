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
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const testReaderInterval = time.Second

// commandCounter counts the Redis commands a client sends, by name, whether alone or pipelined.
type commandCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (h *commandCounter) add(cmds ...redis.Cmder) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counts == nil {
		h.counts = map[string]int{}
	}
	for _, cmd := range cmds {
		h.counts[cmd.Name()]++
	}
}

func (h *commandCounter) snapshot() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]int, len(h.counts))
	for k, v := range h.counts {
		out[k] = v
	}
	return out
}

// since is the commands sent since before, a snapshot taken earlier.
func (h *commandCounter) since(before map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range h.snapshot() {
		if d := v - before[k]; d > 0 {
			out[k] = d
		}
	}
	return out
}

func (h *commandCounter) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *commandCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { h.add(cmd); return next(ctx, cmd) }
}

func (h *commandCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error { h.add(cmds...); return next(ctx, cmds) }
}

// pipelineHook runs before for every pipeline the client sends; before returns an error to fail
// the pipeline without sending it, as a timeout does.
type pipelineHook struct {
	before func(ctx context.Context, cmds []redis.Cmder) error
}

func (h *pipelineHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *pipelineHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *pipelineHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if err := h.before(ctx, cmds); err != nil {
			for _, c := range cmds {
				c.SetErr(err)
			}
			return err
		}
		return next(ctx, cmds)
	}
}

// cmdHook runs before for every non-pipelined command the client sends.
type cmdHook struct {
	before func(ctx context.Context, cmd redis.Cmder) error
}

func (h *cmdHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *cmdHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := h.before(ctx, cmd); err != nil {
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (h *cmdHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// isSweepBatch tells a sweep batch (HGETALLs only) from a request-path read, which starts with
// ZRANGEBYSCORE.
func isSweepBatch(cmds []redis.Cmder) bool { return len(cmds) > 0 && cmds[0].Name() == "hgetall" }

type readerUnderTest struct {
	store  *Store
	client *redis.Client
	clk    *fakeClock
	reader *remoteRunningReader
}

// newReaderUnderTest builds a store on miniredis with a reader and fake clock, and marks
// gw-a and gw-b live. The tests drive sweeps by calling sweep, so nothing runs in the background.
func newReaderUnderTest(t *testing.T) *readerUnderTest {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	clk := newFakeClock()
	store := &Store{redisClient: client, clock: clk.now}
	r := newRemoteRunningReader(store, testReaderInterval)
	store.remoteRunningReader.Store(r)
	u := &readerUnderTest{store: store, client: client, clk: clk, reader: r}
	u.heartbeat(t, "gw-a", "gw-b")
	return u
}

// heartbeat marks gateways live now, on the clock liveGatewaysCutoffMillis uses.
func (u *readerUnderTest) heartbeat(t *testing.T, gateways ...string) {
	t.Helper()
	for _, gw := range gateways {
		require.NoError(t, u.client.ZAdd(context.Background(), runningRequestsGatewaysKey,
			redis.Z{Score: float64(time.Now().UnixMilli()), Member: gw}).Err())
	}
}

func (u *readerUnderTest) setRRQ(t *testing.T, pod string, fields map[string]any) {
	t.Helper()
	require.NoError(t, u.client.HSet(context.Background(), runningRequestsKey(testNamespace, pod), fields).Err())
}

func (u *readerUnderTest) entry(pod string) (*remoteRunningEntry, bool) {
	return u.reader.entries.Load(utils.GeneratePodKey(testNamespace, pod))
}

func readerPodName(i int) string { return fmt.Sprintf("pod-%03d", i) }

// addTestReadyMetaPod registers a routable ready pod in store.metaPods for remote reader sweep tests.
func addTestReadyMetaPod(t *testing.T, store *Store, name string) *v1.Pod {
	t.Helper()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Status: v1.PodStatus{
			PodIP: "10.0.0.1",
			Conditions: []v1.PodCondition{{
				Type:   v1.PodReady,
				Status: v1.ConditionTrue,
			}},
		},
	}
	store.metaPods.Store(utils.GeneratePodKey(testNamespace, name), &Pod{Pod: pod})
	return pod
}

func TestRemoteRunningReader_DefaultEnablesReader(t *testing.T) {
	t.Run("starts with default interval when unset", func(t *testing.T) {
		t.Setenv(remoteRunningReaderIntervalEnv, "")

		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := &Store{redisClient: client}

		pod := addTestReadyMetaPod(t, store, testPodName)
		metaPod, _ := store.metaPods.Load(utils.GeneratePodKey(testNamespace, testPodName))
		atomic.StoreInt32(&metaPod.runningRequests, 1)

		require.NoError(t, client.ZAdd(context.Background(), runningRequestsGatewaysKey,
			redis.Z{Score: float64(time.Now().UnixMilli()), Member: "gw-a"}).Err())
		require.NoError(t, client.HSet(context.Background(), runningRequestsKey(testNamespace, testPodName), "gw-a", "40").Err())

		stopCh := make(chan struct{})
		t.Cleanup(func() { close(stopCh) })
		initRemoteRunningReader(store, stopCh)

		r := store.remoteRunningReader.Load()
		require.NotNil(t, r, "the reader must start by default when Redis is configured")
		require.Equal(t, defaultRemoteRunningReaderInterval, r.interval)
		require.Equal(t, remoteRunningReaderMaxAgeIntervals*defaultRemoteRunningReaderInterval, r.maxAge)

		require.Eventually(t, func() bool {
			return approxRunning(store, pod) == 41
		}, 2*time.Second, 20*time.Millisecond, "default reader must populate remote running counts from aibrix:rrq")
	})

	t.Run("no-op without redis", func(t *testing.T) {
		store := &Store{}
		initRemoteRunningReader(store, nil)
		require.Nil(t, store.remoteRunningReader.Load())
	})
}

func TestRemoteRunningReader_ReadsInterval(t *testing.T) {
	for _, tc := range []struct {
		interval string
		want     time.Duration
	}{
		{"", time.Second},
		{"250ms", 250 * time.Millisecond},
		{"100ms", 100 * time.Millisecond},
		{"99ms", minRemoteRunningReaderInterval},
		{"1ms", minRemoteRunningReaderInterval},
		{"0s", time.Second},
		{"250", time.Second},
	} {
		t.Run(tc.interval, func(t *testing.T) {
			t.Setenv(remoteRunningReaderIntervalEnv, tc.interval)
			store := &Store{redisClient: newTestRunningRequestsClient(t)}
			stopCh := make(chan struct{})
			t.Cleanup(func() { close(stopCh) })
			initRemoteRunningReader(store, stopCh)
			r := store.remoteRunningReader.Load()
			require.NotNil(t, r)
			require.Equal(t, tc.want, r.interval)
			require.Equal(t, 3*tc.want, r.maxAge)
		})
	}

	storeNoRedis := &Store{}
	initRemoteRunningReader(storeNoRedis, nil)
	require.Nil(t, storeNoRedis.remoteRunningReader.Load(), "no reader without Redis")
}

// A sweep sums, per pod, the live gateways' positive integer counts other than this gateway's,
// and stamps the entry with the start of the read that produced it.
func TestRemoteRunningReader_SweepSumsLiveOtherPositiveFields(t *testing.T) {
	u := newReaderUnderTest(t)
	require.NoError(t, u.client.ZAdd(context.Background(), runningRequestsGatewaysKey,
		redis.Z{Score: 1, Member: "gw-dead"}).Err())
	addTestReadyMetaPod(t, u.store, "mixed")
	addTestReadyMetaPod(t, u.store, "saturated")
	addTestReadyMetaPod(t, u.store, "no-hash")
	u.setRRQ(t, "mixed", map[string]any{
		"gw-a":                           "3",
		"gw-b":                           "4",
		"gw-dead":                        "100",
		runningRequestsGatewayInstanceID: "50",
		"gw-unknown":                     "7",
	})
	u.heartbeat(t, runningRequestsGatewayInstanceID, "gw-c", "gw-d", "gw-e", "gw-f", "gw-g")
	u.setRRQ(t, "mixed", map[string]any{"gw-c": "x", "gw-d": "-2", "gw-e": "1.5", "gw-f": "NaN", "gw-g": ""})
	max := strconv.FormatInt(math.MaxInt64, 10)
	u.setRRQ(t, "saturated", map[string]any{"gw-a": max, "gw-b": max})

	// The clock moves while a batch is in flight: the read time is when the read started.
	start := u.clk.now()
	u.client.AddHook(&pipelineHook{before: func(context.Context, []redis.Cmder) error {
		u.clk.advance(10 * time.Millisecond)
		return nil
	}})
	u.reader.sweep()

	for pod, want := range map[string]int64{"mixed": 7, "saturated": math.MaxInt64, "no-hash": 0} {
		e, ok := u.entry(pod)
		require.True(t, ok, pod)
		require.Equal(t, want, e.count, pod)
		require.Equal(t, start, e.readAt, pod)
	}
}

// A pod's remote count is used while it was read within 3 x the interval, the limit included,
// and not after that: the pod then falls back to this gateway's own count, in the estimate and
// in the gauge alike.
func TestRemoteRunningReader_AgeLimit(t *testing.T) {
	u := newReaderUnderTest(t)
	pod := addTestReadyMetaPod(t, u.store, testPodName)
	metaPod, _ := u.store.metaPods.Load(utils.GeneratePodKey(testNamespace, testPodName))
	atomic.StoreInt32(&metaPod.runningRequests, 1)
	u.setRRQ(t, testPodName, map[string]any{"gw-a": "5"})
	u.reader.sweep()
	gauge := func() float64 {
		u.store.syncRunningRequestsGlobally(metaPod)
		got, ok := metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
		require.True(t, ok)
		return got.Value.GetSimpleValue()
	}

	require.Equal(t, int64(6), approxRunning(u.store, pod))
	u.clk.advance(3 * testReaderInterval)
	require.Equal(t, int64(6), approxRunning(u.store, pod), "a count exactly at the limit still counts")
	require.Equal(t, 6.0, gauge())
	u.clk.advance(time.Nanosecond)
	require.Equal(t, int64(1), approxRunning(u.store, pod), "a count past the limit must not be added")
	require.Equal(t, 1.0, gauge())
}

// A sweep that runs out of time publishes the batches it read; the pods it did not reach keep
// their previous entry and read time, and age out.
func TestRemoteRunningReader_PartialSweepKeepsUnreadPodsAging(t *testing.T) {
	u := newReaderUnderTest(t)
	// A short interval, so the timed-out batch waits only briefly for the sweep's deadline. The
	// age limit is judged on the fake clock.
	u.reader.interval = 50 * time.Millisecond
	n := 2*remoteRunningReaderBatchSize + 50
	pods := make([]*v1.Pod, n)
	for i := range n {
		pods[i] = addTestReadyMetaPod(t, u.store, readerPodName(i))
		u.setRRQ(t, readerPodName(i), map[string]any{"gw-a": "3"})
	}
	u.reader.sweep()
	t0 := u.clk.now()
	for i := range n {
		e, ok := u.entry(readerPodName(i))
		require.True(t, ok)
		require.Equal(t, int64(3), e.count)
	}

	// The second batch runs into the deadline; the batch before it is read.
	tail := remoteRunningReaderBatchSize + 50
	tailKey := runningRequestsKey(testNamespace, readerPodName(tail))
	u.client.AddHook(&pipelineHook{before: func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if cmd.Name() == "hgetall" && len(cmd.Args()) > 1 && cmd.Args()[1] == tailKey {
				<-ctx.Done()
				return ctx.Err()
			}
		}
		return nil
	}})
	for i := range n {
		u.setRRQ(t, readerPodName(i), map[string]any{"gw-a": "0"})
	}
	u.clk.advance(u.reader.interval / 2)
	t1 := u.clk.now()
	u.reader.sweep()

	for i := range n {
		e, ok := u.entry(readerPodName(i))
		require.True(t, ok)
		if i < remoteRunningReaderBatchSize {
			require.Equal(t, remoteRunningEntry{count: 0, readAt: t1}, *e, "a batch that was read is published")
		} else {
			require.Equal(t, remoteRunningEntry{count: 3, readAt: t0}, *e, "an unread pod keeps its previous read time")
		}
	}
	u.clk.advance(u.reader.maxAge - t1.Sub(t0))
	require.Equal(t, int64(3), approxRunning(u.store, pods[n-1]), "an unread pod's count is used up to the limit")
	u.clk.advance(time.Nanosecond)
	require.Equal(t, int64(0), approxRunning(u.store, pods[n-1]), "an unread pod must age out")
	require.Equal(t, int64(0), approxRunning(u.store, pods[0]))
}

// Sweeps that each run out of time after one batch still read every pod, because each starts
// where the last one stopped. With a fixed start, the same tail would be missed every time.
func TestRemoteRunningReader_RotatingStartReadsEveryPod(t *testing.T) {
	u := newReaderUnderTest(t)
	n := 3 * remoteRunningReaderBatchSize
	for i := range n {
		addTestReadyMetaPod(t, u.store, readerPodName(i))
		u.setRRQ(t, readerPodName(i), map[string]any{"gw-a": "1"})
	}
	// Each sweep has time for one batch: later batches fail as if the deadline had passed.
	var batches atomic.Int32
	u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		if isSweepBatch(cmds) && batches.Add(1) > 1 {
			return context.DeadlineExceeded
		}
		return nil
	}})
	for range 3 {
		batches.Store(0)
		u.reader.sweep()
	}
	for i := range n {
		_, ok := u.entry(readerPodName(i))
		require.True(t, ok, "%s was never read", readerPodName(i))
	}
}

// A batch that fails on every sweep must not stop the sweeps from reading the other pods.
func TestRemoteRunningReader_FailingBatchDoesNotStallSweep(t *testing.T) {
	u := newReaderUnderTest(t)
	n := 3 * remoteRunningReaderBatchSize
	for i := range n {
		addTestReadyMetaPod(t, u.store, readerPodName(i))
	}
	poison := runningRequestsKey(testNamespace, readerPodName(remoteRunningReaderBatchSize))
	u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			if len(c.Args()) > 1 && c.Args()[1] == poison {
				return context.DeadlineExceeded
			}
		}
		return nil
	}})
	for range 4 {
		u.reader.sweep()
	}
	for _, i := range []int{0, 2*remoteRunningReaderBatchSize + 1, n - 1} {
		_, ok := u.entry(readerPodName(i))
		require.True(t, ok, "%s was never read", readerPodName(i))
	}
}

// A successful exact read refreshes the entries of the pods it read with the other gateways'
// share, at no extra Redis command. A failed read publishes nothing.
func TestRemoteRunningReader_RequestPathRefreshesWithoutExtraCommands(t *testing.T) {
	u := newReaderUnderTest(t)
	counter := &commandCounter{}
	u.client.AddHook(counter)
	pods := []*v1.Pod{addTestReadyMetaPod(t, u.store, "a"), addTestReadyMetaPod(t, u.store, "b"), addTestReadyMetaPod(t, u.store, "c")}
	metaPod, _ := u.store.metaPods.Load(utils.GeneratePodKey(testNamespace, "a"))
	atomic.StoreInt32(&metaPod.runningRequests, 2)
	u.setRRQ(t, "a", map[string]any{"gw-a": "3", "gw-b": "4", runningRequestsGatewayInstanceID: "9"})
	u.setRRQ(t, "b", map[string]any{"gw-a": "1"})

	readAt := u.clk.now()
	before := counter.snapshot()
	counts, _ := u.store.readPodsSharedRoutingState(pods, true)
	require.Equal(t, int64(9), counts[utils.GeneratePodKey(testNamespace, "a")], "the exact total is unchanged")
	// One ZRANGEBYSCORE plus an rrq and a decode-ledger HGETALL per pod.
	require.Equal(t, map[string]int{"zrangebyscore": 1, "hgetall": 6}, counter.since(before))
	for pod, want := range map[string]int64{"a": 7, "b": 1, "c": 0} {
		e, ok := u.entry(pod)
		require.True(t, ok, pod)
		require.Equal(t, remoteRunningEntry{count: want, readAt: readAt}, *e, pod)
	}

	// A failed read leaves every entry as it was.
	u.setRRQ(t, "a", map[string]any{"gw-a": "30"})
	u.clk.advance(time.Millisecond)
	u.client.AddHook(&pipelineHook{before: func(context.Context, []redis.Cmder) error { return context.DeadlineExceeded }})
	counts, _ = u.store.readPodsSharedRoutingState(pods, false)
	require.Nil(t, counts)
	e, _ := u.entry("a")
	require.Equal(t, remoteRunningEntry{count: 7, readAt: readAt}, *e, "a failed read must publish nothing")
}

// Reads with the same start time have no ordering: retain the entry already published.
func TestRemoteRunningReader_EqualReadTimeKeepsExistingEntry(t *testing.T) {
	u := newReaderUnderTest(t)
	podKey := utils.GeneratePodKey(testNamespace, testPodName)
	readAt := u.clk.now()
	u.reader.publish(podKey, 3, readAt)
	u.reader.publish(podKey, 5, readAt)

	e, ok := u.entry(testPodName)
	require.True(t, ok)
	require.Equal(t, remoteRunningEntry{count: 3, readAt: readAt}, *e)
}

// Newest read wins: a sweep batch that started before a request-path read must not overwrite
// it when it finishes later, and the other way round.
func TestRemoteRunningReader_NewestReadWins(t *testing.T) {
	t.Run("older sweep batch, newer request read", func(t *testing.T) {
		u := newReaderUnderTest(t)
		pod := addTestReadyMetaPod(t, u.store, testPodName)
		u.setRRQ(t, testPodName, map[string]any{"gw-a": "3"})
		sweepStart := u.clk.now()
		var once sync.Once
		u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
			if isSweepBatch(cmds) {
				// The batch is in flight: a request reads a newer value and finishes first.
				once.Do(func() {
					u.clk.advance(time.Millisecond)
					u.setRRQ(t, testPodName, map[string]any{"gw-a": "5"})
					u.store.readPodsRunningRequests([]*v1.Pod{pod})
				})
			}
			return nil
		}})
		u.reader.sweep()
		e, _ := u.entry(testPodName)
		require.Equal(t, remoteRunningEntry{count: 5, readAt: sweepStart.Add(time.Millisecond)}, *e)
	})

	t.Run("older request read, newer sweep batch", func(t *testing.T) {
		u := newReaderUnderTest(t)
		pod := addTestReadyMetaPod(t, u.store, testPodName)
		u.setRRQ(t, testPodName, map[string]any{"gw-a": "3"})
		readStart := u.clk.now()
		var once sync.Once
		u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
			if !isSweepBatch(cmds) {
				once.Do(func() {
					u.clk.advance(time.Millisecond)
					u.setRRQ(t, testPodName, map[string]any{"gw-a": "5"})
					u.reader.sweep()
				})
			}
			return nil
		}})
		u.store.readPodsRunningRequests([]*v1.Pod{pod})
		e, _ := u.entry(testPodName)
		require.Equal(t, remoteRunningEntry{count: 5, readAt: readStart.Add(time.Millisecond)}, *e)
	})
}

// Entries of pods this gateway no longer knows are dropped at the next sweep, and the freshness
// gauges count the known pods by state.
func TestRemoteRunningReader_PrunesDeletedPodsAndRecordsFreshness(t *testing.T) {
	u := newReaderUnderTest(t)
	addTestReadyMetaPod(t, u.store, "kept")
	addTestReadyMetaPod(t, u.store, "deleted")
	u.reader.sweep()
	u.store.metaPods.Delete(utils.GeneratePodKey(testNamespace, "deleted"))
	u.reader.publish(utils.GeneratePodKey(testNamespace, "stale"), 1, u.clk.now().Add(-time.Hour))
	addTestReadyMetaPod(t, u.store, "stale")
	addTestReadyMetaPod(t, u.store, "unread")
	// The second sweep reads nothing: "kept" keeps its first read, 2 s old, within the limit.
	u.client.AddHook(&pipelineHook{before: func(context.Context, []redis.Cmder) error { return context.DeadlineExceeded }})
	u.clk.advance(2 * time.Second)
	u.reader.sweep()

	_, ok := u.entry("deleted")
	require.False(t, ok, "a deleted pod's entry must be dropped")
	require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
	require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodStale)))
	require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodUnread)))
	require.InDelta(t, (time.Hour + 2*time.Second).Seconds(), testutil.ToFloat64(remoteRunningReaderOldestAge), 1e-6)
}

// A pod deleted after the sweep snapshots its keys must not appear in its freshness gauges,
// whether or not that sweep's read succeeds.
func TestRemoteRunningReader_SweepSkipsPodsDeletedDuringRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
		wantAge float64
	}{
		{name: "successful read"},
		{name: "failed read", readErr: context.DeadlineExceeded, wantAge: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newReaderUnderTest(t)
			addTestReadyMetaPod(t, u.store, "kept")
			addTestReadyMetaPod(t, u.store, "deleted")
			u.reader.sweep()
			u.clk.advance(time.Second)
			u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
				if isSweepBatch(cmds) {
					u.store.metaPods.Delete(utils.GeneratePodKey(testNamespace, "deleted"))
					return tc.readErr
				}
				return nil
			}})
			u.reader.sweep()

			_, ok := u.entry("deleted")
			require.False(t, ok)
			require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
			require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodStale)))
			require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodUnread)))
			require.Equal(t, tc.wantAge, testutil.ToFloat64(remoteRunningReaderOldestAge))
		})
	}
}

// Removing the last pods clears every freshness state and the oldest age without reading Redis.
func TestRemoteRunningReader_EmptySweepClearsFreshness(t *testing.T) {
	u := newReaderUnderTest(t)
	for _, name := range []string{"fresh", "stale", "unread"} {
		addTestReadyMetaPod(t, u.store, name)
	}
	u.reader.publish(utils.GeneratePodKey(testNamespace, "fresh"), 1, u.clk.now())
	u.reader.publish(utils.GeneratePodKey(testNamespace, "stale"), 1, u.clk.now().Add(-time.Hour))
	u.client.AddHook(&pipelineHook{before: func(context.Context, []redis.Cmder) error {
		return context.DeadlineExceeded
	}})
	u.reader.sweep()
	for _, state := range []string{remoteRunningPodFresh, remoteRunningPodStale, remoteRunningPodUnread} {
		require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(state)))
	}
	require.Equal(t, time.Hour.Seconds(), testutil.ToFloat64(remoteRunningReaderOldestAge))

	for _, podKey := range u.store.metaPods.Keys() {
		u.store.metaPods.Delete(podKey)
	}
	counter := &commandCounter{}
	u.client.AddHook(counter)
	u.reader.sweep()

	require.Zero(t, u.reader.entries.Len())
	require.Empty(t, counter.snapshot(), "an empty sweep must not send Redis commands")
	for _, state := range []string{remoteRunningPodFresh, remoteRunningPodStale, remoteRunningPodUnread} {
		require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(state)))
	}
	require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderOldestAge))
}

// The reader, the request path and the consumers run at once; run with -race.
func TestRemoteRunningReader_Concurrent(t *testing.T) {
	u := newReaderUnderTest(t)
	pods := make([]*v1.Pod, 50)
	for i := range pods {
		pods[i] = addTestReadyMetaPod(t, u.store, readerPodName(i))
		u.setRRQ(t, readerPodName(i), map[string]any{"gw-a": strconv.Itoa(i)})
	}
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				f()
			}
		}()
	}
	run(u.reader.sweep)
	run(func() { u.store.readPodsRunningRequests(pods[:10]) })
	run(func() { u.store.readPodsRunningRequests(pods[40:]) })
	run(func() { u.store.GetPodsRunningRequestsApprox(pods) })
	run(func() {
		metaPod, _ := u.store.metaPods.Load(utils.GeneratePodKey(testNamespace, readerPodName(1)))
		u.store.syncRunningRequestsGlobally(metaPod)
	})
	run(func() { u.clk.advance(time.Millisecond) })
	wg.Wait()
	require.Equal(t, int64(49), approxRunning(u.store, pods[49]))
}

// Before the first sweep reaches a pod, the reader has no remote sample yet: GetPodsRunningRequestsApprox
// still answers with the local count, while syncRunningRequestsGlobally skips emitting the gauge
// (#3325 parity) until the pod has been read. Once read (even as 0), the gauge emits; once stale,
// both fall back to the local count.
func TestRemoteRunningReader_StartupBeforeFirstSweep(t *testing.T) {
	u := newReaderUnderTest(t)
	pod := addTestReadyMetaPod(t, u.store, testPodName)
	podKey := utils.GeneratePodKey(testNamespace, testPodName)
	metaPod, ok := u.store.metaPods.Load(podKey)
	require.True(t, ok)
	atomic.StoreInt32(&metaPod.runningRequests, 2)

	const sentinel = 99.0
	metaPod.Metrics.Store(metrics.RealtimeNumRequestsRunning, MetricRecord{
		Value:     &metrics.SimpleMetricValue{Value: sentinel},
		Timestamp: time.Now(),
	})

	require.Equal(t, int64(2), approxRunning(u.store, pod), "approx estimate falls back to local before first sweep")
	u.store.syncRunningRequestsGlobally(metaPod)
	got, ok := metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.True(t, ok)
	require.Equal(t, sentinel, got.Value.GetSimpleValue(), "gauge must hold back before first read (#3325)")

	// First sweep reads even an empty aibrix:rrq hash (remote=0); the pod is now seen.
	u.reader.sweep()
	u.store.syncRunningRequestsGlobally(metaPod)
	got, ok = metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.True(t, ok)
	require.Equal(t, 2.0, got.Value.GetSimpleValue())

	// Populate a newer entry with remote=4, verify local+remote, then let it age out.
	u.clk.advance(time.Second)
	u.setRRQ(t, testPodName, map[string]any{"gw-a": "4"})
	u.reader.sweep()
	require.Equal(t, int64(6), approxRunning(u.store, pod))
	u.store.syncRunningRequestsGlobally(metaPod)
	got, _ = metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.Equal(t, 6.0, got.Value.GetSimpleValue())

	u.clk.advance(u.reader.maxAge + time.Nanosecond)
	require.Equal(t, int64(2), approxRunning(u.store, pod))
	u.store.syncRunningRequestsGlobally(metaPod)
	got, _ = metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.Equal(t, 2.0, got.Value.GetSimpleValue())
}

func TestRemoteRunningReader_IgnoresLegacySnapshots(t *testing.T) {
	u := newReaderUnderTest(t)
	pod := addTestReadyMetaPod(t, u.store, testPodName)
	u.setRRQ(t, testPodName, map[string]any{"gw-a": 4})
	require.NoError(t, u.client.HSet(context.Background(), "aibrix:pod:gw-a:default:pod-a", "requests_running", 99).Err())
	counter := &commandCounter{}
	u.client.AddHook(counter)
	u.reader.sweep()
	require.Equal(t, int64(4), approxRunning(u.store, pod))
	require.Equal(t, map[string]int{"zrangebyscore": 1, "hgetall": 1}, counter.snapshot())
}

// The gateway no longer writes the legacy aibrix:pod:* snapshot hashes (#3442). Run the reader, the
// liveness heartbeat and one request's increment and decrement against Redis, and check that no
// such key appears while the aibrix:rrq:* keys do.
func TestRemoteRunningReader_GatewayWritesNoLegacySnapshotKeys(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		requestID = "req-no-legacy-snapshot"
	)
	t.Setenv(remoteRunningReaderIntervalEnv, "100ms")
	client := newTestRunningRequestsClient(t)
	cache := NewForTest()
	cache.redisClient = client
	pod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(pod)

	stopCh := make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopCh) })
	t.Cleanup(stop) // the reader also exits when an assertion below fails
	initRemoteRunningReader(cache, stopCh)
	cache.heartbeatRunningRequestsLiveness()

	routingCtx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", requestID, "")
	routingCtx.SetTargetPod(pod)
	traceTerm := cache.AddRequestCount(routingCtx, requestID, modelName)
	key := runningRequestsKey(namespace, podName)
	require.Eventually(t, func() bool {
		v, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
		return err == nil && v == "1"
	}, time.Second, 5*time.Millisecond)
	cache.DoneRequestCount(routingCtx, requestID, modelName, traceTerm)
	require.Eventually(t, func() bool {
		v, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
		return err == nil && v == "0"
	}, time.Second, 5*time.Millisecond)

	// Wait for the reader to read the pod, and then to refresh it, so that a sweep has run in full.
	reader := cache.remoteRunningReader.Load()
	require.NotNil(t, reader)
	podKey := utils.GeneratePodKey(namespace, podName)
	var first *remoteRunningEntry
	require.Eventually(t, func() bool {
		first, _ = reader.entries.Load(podKey)
		return first != nil
	}, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		e, ok := reader.entries.Load(podKey)
		return ok && e.readAt.After(first.readAt)
	}, 2*time.Second, 10*time.Millisecond)
	stop()

	legacy, err := client.Keys(context.Background(), "aibrix:pod:*").Result()
	require.NoError(t, err)
	require.Empty(t, legacy)
	live, err := client.Keys(context.Background(), runningRequestsKeyPrefix+":*").Result()
	require.NoError(t, err)
	require.Contains(t, live, key, "the request path still keeps the aibrix:rrq hash")
	require.Contains(t, live, runningRequestsGatewaysKey, "the heartbeat still keeps the live gateway set")
}

// A sweep that cannot read the live gateways, or cannot read every pod, logs it at Error level
// through the rate-limited log: once per interval for each kind of failure, with the number of
// repeats it swallowed.
func TestRemoteRunningReader_SweepLogsFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(u *readerUnderTest)
		want string
	}{
		{
			name: "live gateways",
			fail: func(u *readerUnderTest) {
				u.client.AddHook(&cmdHook{before: func(_ context.Context, cmd redis.Cmder) error {
					if cmd.Name() == "zrangebyscore" {
						return errors.New("redis down")
					}
					return nil
				}})
			},
			want: "cannot read the live gateways",
		},
		{
			name: "pod read",
			fail: func(u *readerUnderTest) {
				u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
					if isSweepBatch(cmds) {
						return errors.New("i/o timeout")
					}
					return nil
				}})
			},
			want: "cannot read every pod",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newReaderUnderTest(t)
			addTestReadyMetaPod(t, u.store, testPodName)
			var captured *capturedErrorLog
			u.reader.errLog, captured = newCapturingErrorLog(remoteRunningReaderErrorLogInterval)
			u.reader.errLog.now = u.clk.now
			tc.fail(u)

			u.reader.sweep()
			lines := captured.snapshot()
			require.Len(t, lines, 1)
			require.Contains(t, lines[0].msg, tc.want)
			require.Zero(t, lines[0].suppressed)

			u.reader.sweep()
			require.Len(t, captured.snapshot(), 1, "a repeat inside the interval is counted, not logged")

			u.clk.advance(remoteRunningReaderErrorLogInterval)
			u.reader.sweep()
			lines = captured.snapshot()
			require.Len(t, lines, 2)
			require.Equal(t, 1, lines[1].suppressed, "the next line counts the repeat it swallowed")
		})
	}
}

// Closing stopCh during an in-flight sweep lets the sweep finish and exits run without waiting for
// the next interval tick.
func TestRemoteRunningReader_StopsCleanlyOnStopCh(t *testing.T) {
	u := newReaderUnderTest(t)
	addTestReadyMetaPod(t, u.store, testPodName)
	r := newRemoteRunningReader(u.store, time.Hour)

	started := make(chan struct{})
	unblock := make(chan struct{})
	var startedOnce sync.Once
	u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		if isSweepBatch(cmds) {
			startedOnce.Do(func() { close(started) })
			<-unblock
		}
		return nil
	}})

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		r.run(stopCh)
		close(done)
	}()

	<-started
	close(stopCh)
	close(unblock)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reader goroutine did not exit after stopCh closed")
	}
}

// Both subtests hold the startup timer until the initial sweep has published.
func TestRemoteRunningReader_RunWithStartupJitter(t *testing.T) {
	for _, tc := range []struct {
		name string
		fire bool
	}{
		{name: "second sweep waits for the startup timer", fire: true},
		{name: "stop cancels the pending startup timer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newReaderUnderTest(t)
			addTestReadyMetaPod(t, u.store, testPodName)
			u.setRRQ(t, testPodName, map[string]any{"gw-a": "3"})
			// Keep the periodic ticker idle while the fake startup timer drives the second sweep.
			u.reader = newRemoteRunningReader(u.store, time.Hour)
			u.reader.startupJitter = 15 * time.Minute
			u.store.remoteRunningReader.Store(u.reader)

			fired := make(chan time.Time, 1)
			timerStarted := make(chan time.Duration, 1)
			timerStopped := make(chan struct{})
			startTimer := func(delay time.Duration) (<-chan time.Time, func() bool) {
				timerStarted <- delay
				return fired, func() bool {
					close(timerStopped)
					return true
				}
			}

			stopCh, done := make(chan struct{}), make(chan struct{})
			stop := sync.OnceFunc(func() { close(stopCh) })
			waitForExit := func() {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("reader goroutine did not exit after stopCh closed")
				}
			}
			t.Cleanup(func() {
				stop()
				waitForExit()
			})
			go func() {
				defer close(done)
				u.reader.runWithStartupTimer(stopCh, startTimer)
			}()

			const wantDelay = 45 * time.Minute
			select {
			case delay := <-timerStarted:
				require.Equal(t, wantDelay, delay)
			case <-time.After(5 * time.Second):
				t.Fatal("reader did not start its jitter timer after the initial sweep")
			}
			initial, ok := u.entry(testPodName)
			require.True(t, ok)
			require.Equal(t, int64(3), initial.count)

			u.setRRQ(t, testPodName, map[string]any{"gw-a": "9"})
			u.clk.advance(wantDelay)
			if tc.fire {
				fired <- u.clk.now()
				require.Eventually(t, func() bool {
					e, ok := u.entry(testPodName)
					return ok && e.count == 9 && e.readAt.Equal(u.clk.now())
				}, 5*time.Second, 5*time.Millisecond)
				return
			}

			stop()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("reader goroutine did not exit during startup jitter wait")
			}
			select {
			case <-timerStopped:
			default:
				t.Fatal("reader exited with the startup timer still running")
			}
			got, ok := u.entry(testPodName)
			require.True(t, ok)
			require.Same(t, initial, got, "canceling the timer must leave the initial entry in place")
		})
	}
}

func BenchmarkReadPodsSharedRoutingState(b *testing.B) {
	mr, err := miniredis.Run()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	b.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	for _, n := range []int{16, 2000} {
		pods := make([]*v1.Pod, n)
		for i := range pods {
			pods[i] = &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%04d", i), Namespace: testNamespace},
			}
		}
		nowMs := float64(time.Now().UnixMilli() + int64(time.Hour/time.Millisecond))
		for g := 0; g < 4; g++ {
			gw := fmt.Sprintf("gw-%d", g)
			if err := client.ZAdd(ctx, runningRequestsGatewaysKey, redis.Z{Score: nowMs, Member: gw}).Err(); err != nil {
				b.Fatal(err)
			}
			pipe := client.Pipeline()
			for i, pod := range pods {
				pipe.HSet(ctx, runningRequestsKey(pod.Namespace, pod.Name), gw, (i+g)%5+1)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				b.Fatal(err)
			}
		}

		for _, readerOn := range []bool{false, true} {
			name := fmt.Sprintf("pods=%d/reader=%v", n, readerOn)
			b.Run(name, func(b *testing.B) {
				store := NewWithPodsForTest(pods, "m")
				store.redisClient = client
				if readerOn {
					r := newRemoteRunningReader(store, time.Second)
					store.remoteRunningReader.Store(r)
					// Warm one read so subsequent iterations measure steady-state request-path work.
					store.readPodsSharedRoutingState(pods, false)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					counts, _ := store.readPodsSharedRoutingState(pods, false)
					if len(counts) != n {
						b.Fatalf("got %d counts, want %d", len(counts), n)
					}
				}
			})
		}
	}
}

func BenchmarkRemoteRunningReader_PublishAlreadyFresh(b *testing.B) {
	store := &Store{}
	r := newRemoteRunningReader(store, time.Second)
	now := time.Now()
	podKey := utils.GeneratePodKey(testNamespace, testPodName)
	r.publish(podKey, 3, now)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.publish(podKey, 3, now)
	}
}

// Unready (`Ready=False`), no-IP (`Ready=True` without IP), pending, terminating, and pods that
// flip Unready mid-sweep are skipped/omitted by sweeps and freshness gauges so unready churn pods do
// not consume Redis HGETALL bandwidth or report stale readiness counts.
func TestRemoteRunningReader_SweepSkipsUnreadyPods(t *testing.T) {
	u := newReaderUnderTest(t)
	counter := &commandCounter{}
	u.client.AddHook(counter)

	ready := addTestReadyMetaPod(t, u.store, "ready")
	pending := addTestMetaPod(t, u.store, "pending")
	unreadyWithIP := addTestReadyMetaPod(t, u.store, "unready-ip")
	unreadyWithIP.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	readyNoIP := addTestReadyMetaPod(t, u.store, "ready-no-ip")
	readyNoIP.Status.PodIP = ""
	flipsUnready := addTestReadyMetaPod(t, u.store, "flips-unready")
	_ = ready
	_ = pending

	terminating := addTestReadyMetaPod(t, u.store, "terminating")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	draining := addTestReadyMetaPod(t, u.store, "draining")
	draining.Annotations = map[string]string{constants.PodDrainingAnnotationKey: "true"}

	u.setRRQ(t, "ready", map[string]any{"gw-a": "4"})
	u.setRRQ(t, "pending", map[string]any{"gw-a": "9"})
	u.setRRQ(t, "unready-ip", map[string]any{"gw-a": "9"})
	u.setRRQ(t, "ready-no-ip", map[string]any{"gw-a": "9"})
	u.setRRQ(t, "terminating", map[string]any{"gw-a": "9"})
	u.setRRQ(t, "draining", map[string]any{"gw-a": "9"})
	u.setRRQ(t, "flips-unready", map[string]any{"gw-a": "6"})

	u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		if isSweepBatch(cmds) {
			flipsUnready.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
		}
		return nil
	}})

	before := counter.snapshot()
	u.reader.sweep()
	require.Equal(t, map[string]int{"zrangebyscore": 1, "hgetall": 2}, counter.since(before))

	e, ok := u.entry("ready")
	require.True(t, ok)
	require.Equal(t, int64(4), e.count)
	for _, skipped := range []string{"pending", "unready-ip", "ready-no-ip", "terminating", "draining"} {
		_, ok = u.entry(skipped)
		require.False(t, ok, "pod %s must not be swept", skipped)
	}

	// Only "ready" remains ready at the end of the sweep, so flips-unready is not counted.
	require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
	require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodUnread)))
}

// GetPodsRunningRequestsApprox must saturate instead of wrapping int64 when remote is math.MaxInt64
// and local runningRequests is positive.
func TestGetPodsRunningRequestsApprox_SaturatesOverflow(t *testing.T) {
	clk := newFakeClock()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: testNamespace}}
	store := &Store{clock: clk.now}
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	mp := &Pod{Pod: pod, runningRequests: 1}
	store.metaPods.Store(podKey, mp)

	r := newRemoteRunningReader(store, time.Second)
	r.publish(podKey, math.MaxInt64, clk.now())
	store.remoteRunningReader.Store(r)

	got := store.GetPodsRunningRequestsApprox([]*v1.Pod{pod})
	require.Equal(t, int64(math.MaxInt64), got[podKey])
}

// When a sweep skips recently refreshed pods and then times out after k batches, resumeAt must
// index into toRead (starting the next sweep at the first unread pod) rather than keys, and no
// ready pod may age past maxAge across two sweeps.
func TestRemoteRunningReader_TimedOutSweepWithSkippedPodsResumesAtFirstUnread(t *testing.T) {
	u := newReaderUnderTest(t)
	const totalPods = 105
	pods := make([]*v1.Pod, totalPods)
	for i := 0; i < totalPods; i++ {
		name := readerPodName(i)
		pods[i] = addTestReadyMetaPod(t, u.store, name)
		u.setRRQ(t, name, map[string]any{"gw-a": strconv.Itoa(i + 1)})
	}

	// Seed every entry at t=0.
	u.reader.sweep()

	// At t=600ms (> interval/2 from t=0), refresh 3 pods in the first 100 (pod-000, pod-001, pod-002)
	// via the request path so they are < interval/2 old when sweep 1 runs at t=1000ms.
	u.clk.advance(600 * time.Millisecond)
	_, _ = u.store.readPodsSharedRoutingState(pods[:3], false)

	// At t=1000ms: pod-000..002 are 400ms old (< 500ms halfInterval) and skipped.
	// toRead has 102 pods: batch 1 reads pod-003..pod-102 (100 pods), batch 2 has pod-103..pod-104.
	// Fail batch 2 with DeadlineExceeded.
	u.clk.advance(400 * time.Millisecond)
	sweepBatches := 0
	failSecondBatch := true
	var firstResumedKey string
	u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		if !isSweepBatch(cmds) {
			return nil
		}
		if failSecondBatch {
			sweepBatches++
			if sweepBatches == 2 {
				return context.DeadlineExceeded
			}
		} else if firstResumedKey == "" {
			firstResumedKey = fmt.Sprint(cmds[0].Args()[1])
		}
		return nil
	}})

	u.reader.sweep()
	// With toRead indexing, advance=100 points to toRead[100] = default/pod-103 (the first unread pod).
	// Indexing keys[100] instead would point to default/pod-100 (which was already read in batch 1).
	require.Equal(t, utils.GeneratePodKey(testNamespace, readerPodName(103)), u.reader.resumeAt,
		"resumeAt must be the first unread pod in toRead, not keys[100]")

	// Pod-103 and pod-104 were not reached in sweep 1 (still carry t=0 readAt, age=1s <= 3s maxAge).
	e103, ok := u.entry(readerPodName(103))
	require.True(t, ok)
	require.Equal(t, time.Second, u.clk.now().Sub(e103.readAt))

	// Observe the first Redis read on the succeeding sweep, then verify each entry was replaced.
	failSecondBatch = false
	u.clk.advance(time.Second)
	u.reader.sweep()
	require.Equal(t, runningRequestsKey(testNamespace, readerPodName(103)), firstResumedKey)
	for i := 0; i < totalPods; i++ {
		e, ok := u.entry(readerPodName(i))
		require.True(t, ok, "pod %d missing", i)
		require.Equal(t, u.clk.now(), e.readAt, "pod %d was not refreshed on the resumed sweep", i)
	}
	require.Equal(t, float64(totalPods), testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
	require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodStale)))
}

// Redis errors during ZRANGEBYSCORE or during a batch with skipped pods must preserve already
// fresh skipped entries, leave unread pods untouched, and advance resumeAt so the sweep cannot stall.
func TestRemoteRunningReader_ErrorDuringZRangeByScoreAndSkippedBatch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failLiveLookup bool
	}{
		{name: "zrangebyscore error with skipped pods", failLiveLookup: true},
		{name: "batch error with skipped pods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newReaderUnderTest(t)
			const totalPods = remoteRunningReaderBatchSize + 2
			skipped := addTestReadyMetaPod(t, u.store, readerPodName(0))
			for i := 1; i < totalPods; i++ {
				addTestReadyMetaPod(t, u.store, readerPodName(i))
			}
			u.setRRQ(t, skipped.Name, map[string]any{"gw-a": "3"})
			_, _ = u.store.readPodsSharedRoutingState([]*v1.Pod{skipped}, false)
			original, ok := u.entry(skipped.Name)
			require.True(t, ok)
			u.clk.advance(100 * time.Millisecond)

			injected := false
			if tc.failLiveLookup {
				u.client.AddHook(&cmdHook{before: func(_ context.Context, cmd redis.Cmder) error {
					if cmd.Name() == "zrangebyscore" {
						injected = true
						return context.DeadlineExceeded
					}
					return nil
				}})
			} else {
				u.client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
					if isSweepBatch(cmds) {
						injected = true
						return context.DeadlineExceeded
					}
					return nil
				}})
			}
			u.reader.sweep()

			require.True(t, injected)
			got, ok := u.entry(skipped.Name)
			require.True(t, ok)
			require.Same(t, original, got)
			for i := 1; i < totalPods; i++ {
				_, ok = u.entry(readerPodName(i))
				require.False(t, ok, "unreached pod %d must remain unread", i)
			}
			wantResume := utils.GeneratePodKey(testNamespace, readerPodName(remoteRunningReaderBatchSize+1))
			require.Equal(t, wantResume, u.reader.resumeAt, "zero progress must advance past the first eligible batch")
			require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
			require.Equal(t, float64(totalPods-1), testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodUnread)))
		})
	}
}

// A pod that goes unready for longer than maxAge (3 × interval) is not swept while unready, so its
// cached remote entry expires; when it becomes ready again, GetPodsRunningRequestsApprox and
// syncRunningRequestsGlobally report only the local share until the next sweep refreshes it.
func TestRemoteRunningReader_UnreadyPastMaxAgeExpiresThenRefreshesOnRecovery(t *testing.T) {
	u := newReaderUnderTest(t)
	pod := addTestReadyMetaPod(t, u.store, testPodName)
	podKey := utils.GeneratePodKey(testNamespace, testPodName)
	metaPod, _ := u.store.metaPods.Load(podKey)
	atomic.StoreInt32(&metaPod.runningRequests, 1)
	u.setRRQ(t, testPodName, map[string]any{"gw-a": "5"})

	// Sweep while ready: local(1) + remote(5) = 6.
	u.reader.sweep()
	require.Equal(t, int64(6), approxRunning(u.store, pod))
	u.store.syncRunningRequestsGlobally(metaPod)
	got, ok := metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.True(t, ok)
	require.Equal(t, 6.0, got.Value.GetSimpleValue())

	// Pod becomes unready and stays unready past maxAge (4s > 3s); sweeps skip it.
	pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	for range 4 {
		u.clk.advance(time.Second)
		u.reader.sweep()
	}

	// Pod flips back to ready: before the next sweep runs, its old entry is > maxAge, so
	// approx and gauge both fall back to the local count (1).
	pod.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
	require.Equal(t, int64(1), approxRunning(u.store, pod))
	u.store.syncRunningRequestsGlobally(metaPod)
	got, _ = metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.Equal(t, 1.0, got.Value.GetSimpleValue())

	// The next sweep refreshes the recovered pod back to 6 (fresh=1).
	u.reader.sweep()
	require.Equal(t, int64(6), approxRunning(u.store, pod))
	u.store.syncRunningRequestsGlobally(metaPod)
	got, _ = metaPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.Equal(t, 6.0, got.Value.GetSimpleValue())
	require.Equal(t, 1.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
}

// Pods refreshed by the request path (or an earlier sweep) within the last half interval are skipped
// during sweep without dropping them from the fresh gauge; once half an interval elapses, sweeps
// read them again. When every ready pod is within half an interval, ZRANGEBYSCORE is also skipped.
func TestRemoteRunningReader_SweepSkipsRecentlyRefreshedPods(t *testing.T) {
	u := newReaderUnderTest(t)
	counter := &commandCounter{}
	u.client.AddHook(counter)

	podA := addTestReadyMetaPod(t, u.store, "a")
	addTestReadyMetaPod(t, u.store, "b")
	u.setRRQ(t, "a", map[string]any{"gw-a": "2"})
	u.setRRQ(t, "b", map[string]any{"gw-a": "5"})

	// Request-path read refreshes only pod "a".
	_, _ = u.store.readPodsSharedRoutingState([]*v1.Pod{podA}, false)
	u.setRRQ(t, "a", map[string]any{"gw-a": "99"})

	// Sweep within interval/2 skips "a" (preserving 2) and reads only "b".
	u.clk.advance(u.reader.interval/2 - 2*time.Millisecond)
	before := counter.snapshot()
	u.reader.sweep()
	require.Equal(t, map[string]int{"zrangebyscore": 1, "hgetall": 1}, counter.since(before))
	eA, ok := u.entry("a")
	require.True(t, ok)
	require.Equal(t, int64(2), eA.count, "recently refreshed pod must not be re-read before interval/2")
	eB, ok := u.entry("b")
	require.True(t, ok)
	require.Equal(t, int64(5), eB.count)
	require.Equal(t, 2.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))
	require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodStale)))
	require.Equal(t, 0.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodUnread)))

	// An immediate follow-up sweep sees both pods < interval/2 old and sends zero Redis commands.
	u.clk.advance(time.Millisecond)
	before = counter.snapshot()
	u.reader.sweep()
	require.Empty(t, counter.since(before), "sweep with all pods fresh within interval/2 must send zero Redis commands")
	require.Equal(t, 2.0, testutil.ToFloat64(remoteRunningReaderPods.WithLabelValues(remoteRunningPodFresh)))

	// Once pod "a" reaches interval/2 since its request read while "b" is 2ms old, sweep reads only "a".
	u.clk.advance(time.Millisecond)
	before = counter.snapshot()
	u.reader.sweep()
	require.Equal(t, map[string]int{"zrangebyscore": 1, "hgetall": 1}, counter.since(before))
	eA, ok = u.entry("a")
	require.True(t, ok)
	require.Equal(t, int64(99), eA.count)
}

func BenchmarkRemoteRunningReader_Sweep(b *testing.B) {
	mr, err := miniredis.Run()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	b.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	for _, n := range []int{16, 2000} {
		pods := make([]*v1.Pod, n)
		for i := range pods {
			pods[i] = &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%04d", i), Namespace: testNamespace},
				Status: v1.PodStatus{
					PodIP:      "10.0.0.1",
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			}
		}
		nowMs := float64(time.Now().UnixMilli() + int64(time.Hour/time.Millisecond))
		for g := 0; g < 4; g++ {
			gw := fmt.Sprintf("gw-%d", g)
			if err := client.ZAdd(ctx, runningRequestsGatewaysKey, redis.Z{Score: nowMs, Member: gw}).Err(); err != nil {
				b.Fatal(err)
			}
			pipe := client.Pipeline()
			for i, pod := range pods {
				pipe.HSet(ctx, runningRequestsKey(pod.Namespace, pod.Name), gw, (i+g)%5+1)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				b.Fatal(err)
			}
		}

		for _, refreshedPct := range []int{0, 50, 100} {
			b.Run(fmt.Sprintf("pods=%d/refreshed=%d%%", n, refreshedPct), func(b *testing.B) {
				subClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
				b.Cleanup(func() { _ = subClient.Close() })
				clk := newFakeClock()
				store := NewWithPodsForTest(pods, "m")
				store.redisClient = subClient
				store.clock = clk.now
				counter := &commandCounter{}
				subClient.AddHook(counter)

				r := newRemoteRunningReader(store, time.Second)
				store.remoteRunningReader.Store(r)
				refreshedCount := n * refreshedPct / 100

				b.ReportAllocs()
				b.ResetTimer()
				before := counter.snapshot()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					clk.advance(2 * time.Second)
					now := clk.now()
					for j := 0; j < refreshedCount; j++ {
						r.publish(utils.GeneratePodKey(testNamespace, pods[j].Name), int64(j), now)
					}
					b.StartTimer()
					r.sweep()
				}
				b.StopTimer()
				totalCmds := 0
				for _, c := range counter.since(before) {
					totalCmds += c
				}
				b.ReportMetric(float64(totalCmds)/float64(b.N), "redis-cmds/sweep")
			})
		}
	}
}

const (
	testPodName   = "pod-a"
	testNamespace = "default"
)

func TestGetPodsRunningRequestsApproxAddsRemoteCount(t *testing.T) {
	store := &Store{}
	pod := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&pod.runningRequests, 4)
	store.metaPods.Store("ns/a", pod)
	clk := newFakeClock()
	store.clock = clk.now
	reader := newRemoteRunningReader(store, time.Second)
	store.remoteRunningReader.Store(reader)
	reader.publish("ns/a", 2, clk.now())
	require.Equal(t, int64(6), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
	// This gateway's own count is read live, not from what it last wrote to Redis.
	atomic.StoreInt32(&pod.runningRequests, 9)
	require.Equal(t, int64(11), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
	clk.advance(reader.maxAge + time.Nanosecond)
	require.Equal(t, int64(9), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
}

func TestGetPodRunningRequestsApproxMatchesBatch(t *testing.T) {
	store := &Store{}
	pod := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&pod.runningRequests, 4)
	store.metaPods.Store("ns/a", pod)
	clk := newFakeClock()
	store.clock = clk.now
	reader := newRemoteRunningReader(store, time.Second)
	store.remoteRunningReader.Store(reader)
	reader.publish("ns/a", 2, clk.now())

	got, ok := store.GetPodRunningRequestsApprox(pod.Pod)
	require.True(t, ok)
	require.Equal(t, int64(6), got)

	gotByKey, ok := store.GetPodRunningRequestsApproxByKey("ns/a")
	require.True(t, ok)
	require.Equal(t, int64(6), gotByKey)

	_, ok = store.GetPodRunningRequestsApproxByKey("")
	require.False(t, ok)
	_, ok = store.GetPodRunningRequestsApproxByKey("ns/missing")
	require.False(t, ok)

	_, ok = store.GetPodRunningRequestsApprox(nil)
	require.False(t, ok)
	_, ok = store.GetPodRunningRequestsApprox(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "ns"}})
	require.False(t, ok)
}

func TestGetPodsRunningRequestsApproxWithoutReader(t *testing.T) {
	store := &Store{}
	known := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&known.runningRequests, 3)
	store.metaPods.Store("ns/a", known)
	unknown := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	require.Equal(t, map[string]int64{"ns/a": 3}, store.GetPodsRunningRequestsApprox([]*v1.Pod{known.Pod, unknown, nil}),
		"without a reader it is this gateway's own count; pods the cache does not know are omitted")
}

// capturedErrorLog records what a rateLimitedErrorLog would have written at Error level.
type capturedErrorLog struct {
	mu    sync.Mutex
	lines []capturedErrorLine
}

type capturedErrorLine struct {
	msg        string
	suppressed int
}

func (c *capturedErrorLog) emit(_ error, msg string, keysAndValues ...interface{}) {
	line := capturedErrorLine{msg: msg}
	for i := 0; i+1 < len(keysAndValues); i += 2 {
		if keysAndValues[i] == "suppressedSinceLastLog" {
			line.suppressed, _ = keysAndValues[i+1].(int)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *capturedErrorLog) snapshot() []capturedErrorLine {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedErrorLine(nil), c.lines...)
}

func newCapturingErrorLog(interval time.Duration) (*rateLimitedErrorLog, *capturedErrorLog) {
	captured := &capturedErrorLog{}
	l := newRateLimitedErrorLog(interval)
	l.emit = captured.emit
	return l, captured
}

// A failure that recurs every tick is logged once per interval, with a count of what it
// stands for; different kinds of failure are limited independently, so one cannot hide another.
func TestRateLimitedErrorLog(t *testing.T) {
	now := time.Unix(1000, 0)
	l, captured := newCapturingErrorLog(30 * time.Second)
	l.now = func() time.Time { return now }
	err := errors.New("boom")

	l.log("scan", err, "scan failed")
	l.log("scan", err, "scan failed")
	l.log("scan", err, "scan failed")
	l.log("read", err, "read failed")
	require.Equal(t, []capturedErrorLine{{"scan failed", 0}, {"read failed", 0}}, captured.snapshot(),
		"the first occurrence of each event is logged; repeats within the interval are not")

	now = now.Add(29 * time.Second)
	l.log("scan", err, "scan failed")
	require.Len(t, captured.snapshot(), 2, "still inside the interval")

	now = now.Add(time.Second)
	l.log("scan", err, "scan failed")
	lines := captured.snapshot()
	require.Len(t, lines, 3)
	require.Equal(t, capturedErrorLine{"scan failed", 3}, lines[2],
		"the next line says how many occurrences were swallowed since the last one")
}

// The log's events map is shared by every caller, so concurrent use must neither race nor lose an
// event: run it under -race, where an unguarded map write also crashes the test.
func TestRateLimitedErrorLog_ConcurrentUse(t *testing.T) {
	const (
		goroutines = 8
		events     = 5
	)
	l, captured := newCapturingErrorLog(time.Hour)
	err := errors.New("boom")

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				l.log(fmt.Sprintf("event-%d", i%events), err, "failed")
			}
		}()
	}
	wg.Wait()

	lines := captured.snapshot()
	require.Len(t, lines, events, "each event is logged once, however many goroutines raced to log it")
	suppressed := 0
	for _, line := range lines {
		suppressed += line.suppressed
	}
	require.Zero(t, suppressed, "the suppressed count is carried by the next line, which never came")
}

func addTestMetaPod(t *testing.T, store *Store, name string) *v1.Pod {
	t.Helper()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
	store.metaPods.Store(utils.GeneratePodKey(testNamespace, name), &Pod{Pod: pod})
	return pod
}

type fakeClock struct{ nanos atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.nanos.Store(time.Now().UnixNano())
	return c
}

func (c *fakeClock) now() time.Time          { return time.Unix(0, c.nanos.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.nanos.Add(int64(d)) }

func approxRunning(store *Store, pod *v1.Pod) int64 {
	return store.GetPodsRunningRequestsApprox([]*v1.Pod{pod})[utils.GeneratePodKey(pod.Namespace, pod.Name)]
}

func TestFreshRunningCountsRequiresEveryRemoteEntry(t *testing.T) {
	u := newReaderUnderTest(t)
	pods := []*v1.Pod{addTestReadyMetaPod(t, u.store, "a"), addTestReadyMetaPod(t, u.store, "b")}
	a := utils.GeneratePodKey(testNamespace, "a")
	b := utils.GeneratePodKey(testNamespace, "b")
	meta, _ := u.store.metaPods.Load(a)
	atomic.StoreInt32(&meta.runningRequests, 4)
	const age = 100 * time.Millisecond
	now := u.clk.now()
	u.reader.publish(a, 2, now)
	counts, _, _, ok := u.store.FreshRunningCounts(pods, age)
	require.False(t, ok, "unread is not a remote zero")
	require.Nil(t, counts)

	u.clk.advance(age)
	u.reader.publish(b, 0, u.clk.now())
	counts, low, high, ok := u.store.FreshRunningCounts(pods, age)
	require.True(t, ok)
	require.Equal(t, map[string]int64{a: 6, b: 0}, counts)
	require.Equal(t, int64(0), low)
	require.Equal(t, int64(6), high)

	u.clk.advance(time.Nanosecond)
	_, _, _, ok = u.store.FreshRunningCounts(pods, age)
	require.False(t, ok, "one stale entry invalidates the set")
	u.reader.publish(a, 2, u.clk.now())
	meta.readySince.Store(u.clk.now().UnixNano() + 1)
	_, _, _, ok = u.store.FreshRunningCounts(pods, age)
	require.False(t, ok, "remote sample predates readiness")
}
