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

package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/prefill"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/selector"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/prefixcache"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// gatedTransport answers every prefill POST with an empty JSON object (a valid
// no-op vLLM prefill reply) but only after gate is closed. While the gate is
// shut every in-flight prefill stays registered in PrefillRequestTracker, so
// the tracker state observed by later selections is exactly the set of
// decisions made so far.
type gatedTransport struct {
	gate <-chan struct{}
}

func (tr *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	select {
	case <-tr.gate:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    req,
	}, nil
}

func burstPod(name, role string, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{PDRoleSetIdentifier: "burst-rs", PDRoleIdentifier: role},
		},
		Status: v1.PodStatus{
			PodIP:      ip,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

// burstPodKey returns the tracker key, utils.GeneratePodKey, of the burstPod
// named name.
func burstPodKey(name string) string {
	return utils.GeneratePodKey("", name)
}

// TestPDRouter_ConcurrentBurstSeesPriorSelections drives a burst of concurrent
// Route calls at idle prefill pods with the least_request policy and holds
// every prefill HTTP call open until the whole burst has been routed.
//
// Selection and tracker registration must be one atomic step: the k-th
// decision has to see the k-1 registrations made before it. When that holds,
// least_request keeps the per-pod counts within one of each other and a burst
// divisible by the pod count lands exactly evenly. When selection reads the
// tracker and registration happens later, without a lock, concurrent decisions
// read the same stale snapshot and the burst piles unevenly onto whichever
// pods looked idle at read time.
func TestPDRouter_ConcurrentBurstSeesPriorSelections(t *testing.T) {
	const (
		prefillCount = 4
		requests     = 256 // divisible by prefillCount
	)

	prefillPods := make([]*v1.Pod, 0, prefillCount)
	for i := 0; i < prefillCount; i++ {
		prefillPods = append(prefillPods, burstPod(fmt.Sprintf("prefill-%d", i), "prefill", fmt.Sprintf("127.0.0.%d", i+1)))
	}
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	readyPods := append(append([]*v1.Pod{}, prefillPods...), decodePod)

	gate := make(chan struct{})
	tracker := pd.NewPrefillRequestTracker()
	pending := pd.NewPendingDecodeTracker()
	client := &http.Client{Transport: &gatedTransport{gate: gate}}
	r := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pending,
		httpClient:            client,
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)

	ctxs := make([]*types.RoutingContext, requests)
	errs := make([]error, requests)
	for i := range ctxs {
		ctx := types.NewRoutingContext(context.Background(), "pd", "burst-model", "hello", fmt.Sprintf("burst-%d", i), "user")
		ctx.Engine = "vllm"
		ctx.ReqPath = testChatCompletionsPath
		ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctxs[i] = ctx
	}

	podList := &utils.PodArray{Pods: readyPods}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range ctxs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = r.Route(ctxs[i], podList)
		}(i)
	}
	close(start)

	// Wait until every request has been routed and parked on the gate, i.e.
	// every prefill registration is in the tracker at once.
	deadline := time.Now().Add(20 * time.Second)
	for {
		total := int32(0)
		for _, cnt := range tracker.GetPrefillRequestCountsForPods(prefillPods) {
			total += cnt
		}
		if total == requests {
			break
		}
		require.True(t, time.Now().Before(deadline), "only %d of %d prefill requests registered before deadline", total, requests)
		time.Sleep(5 * time.Millisecond)
	}
	heldCounts := tracker.GetPrefillRequestCountsForPods(prefillPods)
	heldPending := pending.GetPendingDecodeCount(utils.GeneratePodKey(decodePod.Namespace, decodePod.Name))

	close(gate)
	wg.Wait()

	for i, err := range errs {
		require.NoErrorf(t, err, "Route for request %d failed", i)
	}

	// Decisions as reported to the client must agree with the tracker ledger
	// observed while the burst was held, and both must be exactly even.
	selected := map[string]int{}
	for _, ctx := range ctxs {
		selected[ctx.RespHeaders[HeaderPrefillTargetPod]]++
	}
	want := requests / prefillCount
	for _, pod := range prefillPods {
		assert.Equalf(t, want, selected[pod.Name], "%s selections (all: %v)", pod.Name, selected)
		assert.Equalf(t, int32(want), heldCounts[utils.GeneratePodKey(pod.Namespace, pod.Name)], "%s tracked prefill count while held (all: %v)", pod.Name, heldCounts)
	}
	assert.Equal(t, float64(requests), heldPending, "pending decode count while held")

	// Every registration is released once its prefill call returns.
	for _, cnt := range tracker.GetPrefillRequestCountsForPods(prefillPods) {
		assert.Equal(t, int32(0), cnt)
	}
	assert.Equal(t, float64(0), pending.GetPendingDecodeCount(utils.GeneratePodKey(decodePod.Namespace, decodePod.Name)))
}

// barrierRunningCache blocks every GetPodsRunningRequests (and shared decode
// ledger read) until expected callers are inside the read simultaneously,
// proving Redis I/O runs concurrently outside selectMu without relying on
// wall-clock timing thresholds.
type barrierRunningCache struct {
	cache.Cache
	expected    int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int64
	counts      map[string]int64
	remote      map[string]cache.RemoteDecodeLoad
	release     chan struct{}
	releaseOnce sync.Once
	timeout     time.Duration
}

func newBarrierRunningCache(expected int32, timeout time.Duration) *barrierRunningCache {
	return &barrierRunningCache{
		Cache:    cache.NewForTest(),
		expected: expected,
		release:  make(chan struct{}),
		timeout:  timeout,
	}
}

func (b *barrierRunningCache) waitBarrier() error {
	b.calls.Add(1)
	cur := b.inFlight.Add(1)
	defer b.inFlight.Add(-1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if cur >= b.expected {
		b.releaseOnce.Do(func() { close(b.release) })
	}
	select {
	case <-b.release:
		return nil
	case <-time.After(b.timeout):
		return fmt.Errorf("timed out waiting for %d concurrent Redis reads (peak in-flight=%d)", b.expected, b.maxInFlight.Load())
	}
}

func (b *barrierRunningCache) GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error) {
	if err := b.waitBarrier(); err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(pods))
	for _, p := range pods {
		key := utils.GeneratePodKey(p.Namespace, p.Name)
		out[key] = b.counts[key]
	}
	return out, nil
}

func (b *barrierRunningCache) SharedDecodeLedgerAvailable() bool { return true }

func (b *barrierRunningCache) PublishDecodeLedger(_ cache.DecodeLedgerProvider) func(string) {
	return func(string) {}
}

func (b *barrierRunningCache) GetPodsRunningRequestsAndDecodeLedger(pods []*v1.Pod) (map[string]int64, map[string]cache.RemoteDecodeLoad, error) {
	counts, err := b.GetPodsRunningRequests(pods)
	if err != nil {
		return nil, nil, err
	}
	return counts, b.remote, nil
}

func (b *barrierRunningCache) GetPodsDecodeLedger(_ []*v1.Pod) map[string]cache.RemoteDecodeLoad {
	if err := b.waitBarrier(); err != nil {
		return nil
	}
	return b.remote
}

// TestPDRouter_ConcurrentRedisReadsDoNotSerializeOnSelectMu verifies that
// concurrent filterPrefillDecodePods calls execute their cross-gateway Redis
// reads in parallel before acquiring selectMu, for both default load_balancing
// and token_load with a shared decode ledger.
func TestPDRouter_ConcurrentRedisReadsDoNotSerializeOnSelectMu(t *testing.T) {
	const workers = 16
	prefillPods := []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
	}
	decodePods := []*v1.Pod{
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
	}
	readyPods := append(append([]*v1.Pod{}, prefillPods...), decodePods...)

	cases := []struct {
		name             string
		decodePolicy     pd.DecodeScorePolicy
		sharedLedger     bool
		populateSnapshot bool
	}{
		{name: "load_balancing", decodePolicy: nil, sharedLedger: false},
		{name: "token_load_shared_ledger", decodePolicy: pd.TokenLoadDecodePolicy{}, sharedLedger: true},
		{name: "token_load_shared_ledger_with_snapshot", decodePolicy: pd.TokenLoadDecodePolicy{}, sharedLedger: true, populateSnapshot: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bc := newBarrierRunningCache(workers, 3*time.Second)
			r := &pdRouter{
				cache:                 bc,
				prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
				decodePolicy:          tc.decodePolicy,
				prefillRequestTracker: pd.NewPrefillRequestTracker(),
				pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
				tokenLoadTracker:      pd.NewTokenLoadTracker(),
				prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
				selectionCounts:       map[string]int64{},
			}
			if tc.sharedLedger {
				r.sharedDecodeLedger = bc
			}

			start := make(chan struct{})
			errs := make([]error, workers)
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					reqID := fmt.Sprintf("concurrent-%s-%d", tc.name, i)
					ctx := types.NewRoutingContext(context.Background(), "pd", "model-a", "hello", reqID, "user")
					ctx.Engine = "vllm"
					ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hello"}],"stream":true}`)
					if tc.populateSnapshot {
						ctx.StartRunningRequestsSnapshot()
						defer ctx.StopRunningRequestsSnapshot()
						_, _ = ctx.RunningRequests(readyPods, func(pods []*v1.Pod) (map[string]int64, error) {
							out := make(map[string]int64, len(pods))
							for _, p := range pods {
								out[utils.GeneratePodKey(p.Namespace, p.Name)] = 0
							}
							return out, nil
						})
					}
					<-start
					p, d, err := r.filterPrefillDecodePods(ctx, readyPods)
					errs[i] = err
					if err == nil {
						assert.NotNil(t, p)
						assert.NotNil(t, d)
						r.pendingDecodeTracker.RemovePendingDecode(reqID)
						r.prefillRequestTracker.RemovePrefillRequest(reqID)
						r.releaseTokenLoad(reqID)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			for i, err := range errs {
				require.NoErrorf(t, err, "worker %d failed", i)
			}
			assert.Equal(t, int32(workers), bc.maxInFlight.Load(), "all workers must execute Redis reads concurrently outside selectMu")
			assert.Equal(t, int64(workers), bc.calls.Load())
		})
	}
}

// TestPDRouter_ReusesRoutingContextRunningRequestsSnapshot verifies that
// filterPrefillDecodePods reuses a per-decision RoutingContext.RunningRequests
// snapshot (such as one already populated by narrowToInflightCapacity) instead
// of issuing a second Redis read, and uses those counts for decode selection.
func TestPDRouter_ReusesRoutingContextRunningRequestsSnapshot(t *testing.T) {
	prefill0 := burstPod("prefill-0", "prefill", "127.0.0.1")
	decodeHot := burstPod("decode-hot", "decode", "127.0.0.100")
	decodeIdle := burstPod("decode-idle", "decode", "127.0.0.101")
	readyPods := []*v1.Pod{prefill0, decodeHot, decodeIdle}

	bc := newBarrierRunningCache(1, time.Second)
	bc.counts = map[string]int64{
		utils.GeneratePodKey(prefill0.Namespace, prefill0.Name):     0,
		utils.GeneratePodKey(decodeHot.Namespace, decodeHot.Name):   25,
		utils.GeneratePodKey(decodeIdle.Namespace, decodeIdle.Name): 0,
	}
	r := &pdRouter{
		cache:                 bc,
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}

	ctx := types.NewRoutingContext(context.Background(), "pd", "model-a", "hello", "req-snapshot", "user")
	ctx.Engine = "vllm"
	ctx.StartRunningRequestsSnapshot()
	defer ctx.StopRunningRequestsSnapshot()

	// Simulate narrowToInflightCapacity populating the decision snapshot on all ready pods.
	_, err := ctx.RunningRequests(readyPods, bc.GetPodsRunningRequests)
	require.NoError(t, err)
	require.Equal(t, int64(1), bc.calls.Load())

	_, decodePod, err := r.filterPrefillDecodePods(ctx, readyPods)
	require.NoError(t, err)
	require.NotNil(t, decodePod)
	assert.Equal(t, decodeIdle.Name, decodePod.Name, "decode selection must observe the snapshot running counts")
	assert.Equal(t, int64(1), bc.calls.Load(), "PD selection must reuse the RoutingContext snapshot instead of reading Redis again")

	r.pendingDecodeTracker.RemovePendingDecode(ctx.RequestID)
	r.prefillRequestTracker.RemovePrefillRequest(ctx.RequestID)
}

// TestPDRouter_PrefetchThenPrefillImbalanceNarrowDoesNotRereadRedis verifies
// that when prefill load-imbalance fires under selectMu and narrows decodePods
// to a single roleset, decode scoring reuses the counts already prefetched
// before selectMu instead of issuing a second Redis read.
func TestPDRouter_PrefetchThenPrefillImbalanceNarrowDoesNotRereadRedis(t *testing.T) {
	prefillHot := burstPod("prefill-rs0", "prefill", "127.0.0.1")
	prefillHot.Labels[PDRoleSetIdentifier] = "rs-0"
	decodeRS0 := burstPod("decode-rs0", "decode", "127.0.0.100")
	decodeRS0.Labels[PDRoleSetIdentifier] = "rs-0"

	prefillIdle := burstPod("prefill-rs1", "prefill", "127.0.0.2")
	prefillIdle.Labels[PDRoleSetIdentifier] = "rs-1"
	decodeRS1 := burstPod("decode-rs1", "decode", "127.0.0.101")
	decodeRS1.Labels[PDRoleSetIdentifier] = "rs-1"

	readyPods := []*v1.Pod{prefillHot, decodeRS0, prefillIdle, decodeRS1}

	bc := newBarrierRunningCache(1, time.Second)
	bc.counts = map[string]int64{
		utils.GeneratePodKey(decodeRS0.Namespace, decodeRS0.Name): 0,
		utils.GeneratePodKey(decodeRS1.Namespace, decodeRS1.Name): 3,
	}
	prefillTracker := pd.NewPrefillRequestTracker()
	// Create a prefill spread above default PrefillLoadImbalanceMinSpread (16) so
	// step 4 narrows prefillPods to prefillIdle and aligns decodePods to rs-1.
	for i := 0; i < 20; i++ {
		prefillTracker.AddPrefillRequest(fmt.Sprintf("hot-%d", i), utils.GeneratePodKey(prefillHot.Namespace, prefillHot.Name))
	}

	r := &pdRouter{
		cache:                 bc,
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		prefillRequestTracker: prefillTracker,
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}

	ctx := types.NewRoutingContext(context.Background(), "pd", "model-a", "hello", "req-narrow", "user")
	ctx.Engine = "vllm"

	prefillPod, decodePod, err := r.filterPrefillDecodePods(ctx, readyPods)
	require.NoError(t, err)
	require.NotNil(t, prefillPod)
	require.NotNil(t, decodePod)
	assert.Equal(t, prefillIdle.Name, prefillPod.Name, "prefill imbalance fast path must pick idle prefill pod")
	assert.Equal(t, decodeRS1.Name, decodePod.Name, "decode selection must stay aligned to narrowed roleset rs-1")
	assert.Equal(t, int64(1), bc.calls.Load(), "narrowing decodePods under the selection lock must reuse the prefetched counts without re-reading Redis")

	r.pendingDecodeTracker.RemovePendingDecode(ctx.RequestID)
	r.prefillRequestTracker.RemovePrefillRequest(ctx.RequestID)
}

// TestSelectStripeIndex_DeterministicAndBounded verifies selectStripeIndex
// handles empty and arbitrary model names deterministically within bounds and
// spreads distinct model names across multiple stripes.
func TestSelectStripeIndex_DeterministicAndBounded(t *testing.T) {
	seen := make(map[uint32]struct{})
	for i := 0; i < 64; i++ {
		model := fmt.Sprintf("pd-model-%d", i)
		idx := selectStripeIndex(model)
		assert.Less(t, idx, uint32(pdSelectLockStripes))
		assert.Equal(t, idx, selectStripeIndex(model), "stripe index must be deterministic")
		seen[idx] = struct{}{}
	}
	assert.Less(t, selectStripeIndex(""), uint32(pdSelectLockStripes), "empty model name must map to a valid stripe")
	assert.GreaterOrEqual(t, len(seen), 16, "distinct model names should spread across multiple stripes")
}

// TestPDRouter_DistinctModelStripesDoNotBlockEachOther proves deterministically
// that holding one model's selection stripe lock does not block selection for a
// model on a different stripe, while a second request for the held model still
// waits until the stripe is released.
func TestPDRouter_DistinctModelStripesDoNotBlockEachOther(t *testing.T) {
	modelA := "model-alpha"
	modelB := "model-beta"
	for i := 0; selectStripeIndex(modelA) == selectStripeIndex(modelB); i++ {
		modelB = fmt.Sprintf("model-beta-%d", i)
	}
	require.NotEqual(t, selectStripeIndex(modelA), selectStripeIndex(modelB))

	podsA := []*v1.Pod{
		burstPod("a-prefill-0", "prefill", "127.0.1.1"),
		burstPod("a-decode-0", "decode", "127.0.1.100"),
	}
	podsB := []*v1.Pod{
		burstPod("b-prefill-0", "prefill", "127.0.2.1"),
		burstPod("b-decode-0", "decode", "127.0.2.100"),
	}

	r := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}

	// Hold modelA's stripe lock directly.
	lockA := r.selectLock(modelA)
	lockA.Lock()
	unlockedA := false
	defer func() {
		if !unlockedA {
			lockA.Unlock()
		}
	}()

	// A selection for modelB (on a distinct stripe) must complete while modelA's stripe is held.
	ctxB := types.NewRoutingContext(context.Background(), "pd", modelB, "hello", "req-b", "user")
	ctxB.Engine = "vllm"
	doneB := make(chan error, 1)
	go func() {
		p, d, err := r.filterPrefillDecodePods(ctxB, podsB)
		if err == nil && (p == nil || d == nil) {
			err = fmt.Errorf("unexpected nil pod selection")
		}
		doneB <- err
	}()

	select {
	case err := <-doneB:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("selection for modelB blocked while modelA's stripe lock was held")
	}
	r.pendingDecodeTracker.RemovePendingDecode(ctxB.RequestID)
	r.prefillRequestTracker.RemovePrefillRequest(ctxB.RequestID)

	// Meanwhile, a selection for modelA must block until lockA is released.
	ctxA := types.NewRoutingContext(context.Background(), "pd", modelA, "hello", "req-a", "user")
	ctxA.Engine = "vllm"
	doneA := make(chan error, 1)
	go func() {
		p, d, err := r.filterPrefillDecodePods(ctxA, podsA)
		if err == nil && (p == nil || d == nil) {
			err = fmt.Errorf("unexpected nil pod selection")
		}
		doneA <- err
	}()

	select {
	case err := <-doneA:
		t.Fatalf("selection for modelA completed while its own stripe lock was held (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
		// Expected: blocked on modelA's stripe.
	}

	lockA.Unlock()
	unlockedA = true

	select {
	case err := <-doneA:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("selection for modelA did not resume after its stripe lock was released")
	}
	r.pendingDecodeTracker.RemovePendingDecode(ctxA.RequestID)
	r.prefillRequestTracker.RemovePrefillRequest(ctxA.RequestID)
}

// TestPDRouter_ConcurrentMultiModelBurstsPreservePerModelAtomicity drives
// simultaneous bursts across multiple independent PD models sharing one
// pdRouter and verifies that each model's prefill pods still receive exact
// even distribution under -race.
func TestPDRouter_ConcurrentMultiModelBurstsPreservePerModelAtomicity(t *testing.T) {
	const (
		modelCount      = 4
		prefillPerModel = 4
		reqsPerModel    = 64 // divisible by prefillPerModel
	)

	modelNames := make([]string, modelCount)
	modelPrefills := make([][]*v1.Pod, modelCount)
	modelPodLists := make([]*utils.PodArray, modelCount)
	for m := 0; m < modelCount; m++ {
		modelNames[m] = fmt.Sprintf("burst-model-%d", m)
		prefills := make([]*v1.Pod, 0, prefillPerModel)
		for i := 0; i < prefillPerModel; i++ {
			p := burstPod(fmt.Sprintf("m%d-prefill-%d", m, i), "prefill", fmt.Sprintf("127.0.%d.%d", m+1, i+1))
			p.Labels[PDRoleSetIdentifier] = fmt.Sprintf("rs-%d", m)
			prefills = append(prefills, p)
		}
		dec := burstPod(fmt.Sprintf("m%d-decode-0", m), "decode", fmt.Sprintf("127.0.%d.100", m+1))
		dec.Labels[PDRoleSetIdentifier] = fmt.Sprintf("rs-%d", m)
		modelPrefills[m] = prefills
		modelPodLists[m] = &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefills...), dec)}
	}

	gate := make(chan struct{})
	tracker := pd.NewPrefillRequestTracker()
	pending := pd.NewPendingDecodeTracker()
	client := &http.Client{Transport: &gatedTransport{gate: gate}}
	r := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pending,
		httpClient:            client,
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)

	totalReqs := modelCount * reqsPerModel
	ctxs := make([]*types.RoutingContext, totalReqs)
	errs := make([]error, totalReqs)
	for m := 0; m < modelCount; m++ {
		for j := 0; j < reqsPerModel; j++ {
			idx := m*reqsPerModel + j
			ctx := types.NewRoutingContext(context.Background(), "pd", modelNames[m], "hello", fmt.Sprintf("mm-%d-%d", m, j), "user")
			ctx.Engine = "vllm"
			ctx.ReqPath = testChatCompletionsPath
			ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hello"}],"stream":true}`)
			ctxs[idx] = ctx
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for m := 0; m < modelCount; m++ {
		for j := 0; j < reqsPerModel; j++ {
			idx := m*reqsPerModel + j
			wg.Add(1)
			go func(m, idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = r.Route(ctxs[idx], modelPodLists[m])
			}(m, idx)
		}
	}
	close(start)

	allPrefills := make([]*v1.Pod, 0, modelCount*prefillPerModel)
	for _, ps := range modelPrefills {
		allPrefills = append(allPrefills, ps...)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		total := int32(0)
		for _, cnt := range tracker.GetPrefillRequestCountsForPods(allPrefills) {
			total += cnt
		}
		if int(total) == totalReqs {
			break
		}
		require.True(t, time.Now().Before(deadline), "only %d of %d prefill requests registered before deadline", total, totalReqs)
		time.Sleep(5 * time.Millisecond)
	}
	heldCounts := tracker.GetPrefillRequestCountsForPods(allPrefills)

	close(gate)
	wg.Wait()

	for i, err := range errs {
		require.NoErrorf(t, err, "Route for request %d failed", i)
	}

	wantPerPod := reqsPerModel / prefillPerModel
	for m := 0; m < modelCount; m++ {
		selected := map[string]int{}
		for j := 0; j < reqsPerModel; j++ {
			selected[ctxs[m*reqsPerModel+j].RespHeaders[HeaderPrefillTargetPod]]++
		}
		for _, pod := range modelPrefills[m] {
			assert.Equalf(t, wantPerPod, selected[pod.Name], "model %s pod %s selections (all: %v)", modelNames[m], pod.Name, selected)
			assert.Equalf(t, int32(wantPerPod), heldCounts[utils.GeneratePodKey(pod.Namespace, pod.Name)], "model %s pod %s tracked count", modelNames[m], pod.Name)
		}
	}
}

// TestPDRouter_CrossStripeTokenLoadAndPrefixCacheRaceFree exercises concurrent
// selections across distinct model stripes (including two model names sharing
// the exact same base PD pods, as in multi-LoRA deployments) under
// hybrid_cache_load prefill + token_load decode with the prefix-cache updater
// active. This verifies under -race that all shared trackers (prefixCacheIndexer,
// tokenLoadTracker, pendingPrefixCredits, countersMu, prefillRequestTracker,
// pendingDecodeTracker) remain race-free and drain cleanly without a single
// global lock.
func TestPDRouter_CrossStripeTokenLoadAndPrefixCacheRaceFree(t *testing.T) {
	// Pick two model names guaranteed to hash to distinct stripes that share
	// the same base pods, plus two disjoint models on distinct stripes.
	loraA := "lora-adapter-a"
	loraB := "lora-adapter-b"
	for i := 0; selectStripeIndex(loraA) == selectStripeIndex(loraB); i++ {
		loraB = fmt.Sprintf("lora-adapter-b-%d", i)
	}
	require.NotEqual(t, selectStripeIndex(loraA), selectStripeIndex(loraB))

	sharedPods := []*v1.Pod{
		burstPod("shared-prefill-0", "prefill", "127.0.10.1"),
		burstPod("shared-prefill-1", "prefill", "127.0.10.2"),
		burstPod("shared-decode-0", "decode", "127.0.10.100"),
		burstPod("shared-decode-1", "decode", "127.0.10.101"),
	}
	disjointC := []*v1.Pod{
		burstPod("c-prefill-0", "prefill", "127.0.11.1"),
		burstPod("c-prefill-1", "prefill", "127.0.11.2"),
		burstPod("c-decode-0", "decode", "127.0.11.100"),
		burstPod("c-decode-1", "decode", "127.0.11.101"),
	}
	disjointD := []*v1.Pod{
		burstPod("d-prefill-0", "prefill", "127.0.12.1"),
		burstPod("d-prefill-1", "prefill", "127.0.12.2"),
		burstPod("d-decode-0", "decode", "127.0.12.100"),
		burstPod("d-decode-1", "decode", "127.0.12.101"),
	}

	type modelSpec struct {
		name      string
		baseModel string
		podList   *utils.PodArray
	}
	models := []modelSpec{
		{name: loraA, baseModel: "shared-base-model", podList: &utils.PodArray{Pods: sharedPods}},
		{name: loraB, baseModel: "shared-base-model", podList: &utils.PodArray{Pods: sharedPods}},
		{name: "disjoint-model-c", podList: &utils.PodArray{Pods: disjointC}},
		{name: "disjoint-model-d", podList: &utils.PodArray{Pods: disjointD}},
	}

	gate := make(chan struct{})
	close(gate) // let prefill requests complete immediately while selections overlap
	prefixTable := prefixcacheindexer.NewPrefixHashTable()
	tokenLoad := pd.NewTokenLoadTracker()
	tracker := pd.NewPrefillRequestTracker()
	pending := pd.NewPendingDecodeTracker()
	client := &http.Client{Transport: &gatedTransport{gate: gate}}

	r := &pdRouter{
		cache:                 cache.NewForTest(),
		prefillPolicy:         newHybridCacheLoadPrefillPolicy(prefixTable, tokenLoad),
		decodePolicy:          pd.TokenLoadDecodePolicy{},
		prefixCacheIndexer:    prefixTable,
		prefillRequestTracker: tracker,
		pendingDecodeTracker:  pending,
		tokenLoadTracker:      tokenLoad,
		httpClient:            client,
		prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
		selectionCounts:       map[string]int64{},
	}
	r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
	r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker, prefill.WithTokenLoadTracker(tokenLoad))
	r.startPrefixUpdater()
	t.Cleanup(func() { close(r.prefixUpdateCh) })

	const reqsPerModel = 32
	prompt := strings.Repeat("shared prefix prompt for cross-stripe race check ", 16)
	body := []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}],"stream":true}`, prompt))

	start := make(chan struct{})
	errCh := make(chan error, len(models)*reqsPerModel)
	var wg sync.WaitGroup
	for mIdx, spec := range models {
		for j := 0; j < reqsPerModel; j++ {
			wg.Add(1)
			go func(mIdx, j int, spec modelSpec) {
				defer wg.Done()
				reqID := fmt.Sprintf("xstripe-%d-%d", mIdx, j)
				ctx := types.NewRoutingContext(context.Background(), "pd", spec.name, prompt, reqID, "user")
				defer ctx.Delete()
				ctx.BaseModel = spec.baseModel
				ctx.Engine = "vllm"
				ctx.ReqPath = testChatCompletionsPath
				ctx.ReqBody = body
				ctx.ReqHeaders = map[string]string{
					constants.HeaderSessionKey: fmt.Sprintf("sess-%d-%d", mIdx, j%4),
				}
				<-start
				if _, err := r.Route(ctx, spec.podList); err != nil {
					errCh <- fmt.Errorf("model=%s req=%s: %w", spec.name, reqID, err)
					return
				}
				r.DoneRequestCount(ctx, reqID, spec.name, 0)
			}(mIdx, j, spec)
		}
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}

	// Verify all trackers drained cleanly after all requests completed.
	allPods := append(append(append([]*v1.Pod{}, sharedPods...), disjointC...), disjointD...)
	for _, cnt := range tracker.GetPrefillRequestCountsForPods(allPods) {
		assert.Equal(t, int32(0), cnt)
	}
	for _, pod := range allPods {
		key := utils.GeneratePodKey(pod.Namespace, pod.Name)
		assert.Equal(t, float64(0), pending.GetPendingDecodeCount(key))
		assert.Equal(t, float64(0), tokenLoad.GetDecodeLoad(key))
	}
	r.countersMu.RLock()
	totalSelections := int64(0)
	for _, cnt := range r.selectionCounts {
		totalSelections += cnt
	}
	r.countersMu.RUnlock()
	// Each Route increments selectionCounts for both prefill and decode pods.
	assert.Equal(t, int64(len(models)*reqsPerModel*2), totalSelections)
}

// TestPDRouter_LoRAAdaptersSharingBaseModelSerializeOnSameStripe verifies that
// two LoRA adapter names whose raw model names hash to different stripes share
// a single selection lock stripe via RoutingContext.BaseModel: holding the base
// model's stripe blocks both adapters (while an unrelated base model proceeds),
// and a concurrent mixed-adapter burst against shared pods splits evenly.
func TestPDRouter_LoRAAdaptersSharingBaseModelSerializeOnSameStripe(t *testing.T) {
	const baseModel = "qwen3-8b"
	loraA := "adapter-a"
	loraB := "adapter-b"
	for i := 0; selectStripeIndex(loraA) == selectStripeIndex(loraB); i++ {
		loraB = fmt.Sprintf("adapter-b-%d", i)
	}
	require.NotEqual(t, selectStripeIndex(loraA), selectStripeIndex(loraB),
		"adapter names must map to distinct stripes so the test proves BaseModel drives the key")

	otherBase := "llama3-70b"
	for i := 0; selectStripeIndex(otherBase) == selectStripeIndex(baseModel); i++ {
		otherBase = fmt.Sprintf("llama3-70b-%d", i)
	}
	require.NotEqual(t, selectStripeIndex(otherBase), selectStripeIndex(baseModel))

	t.Run("deterministic_lock_hold", func(t *testing.T) {
		sharedPods := []*v1.Pod{
			burstPod("shared-prefill-0", "prefill", "127.0.20.1"),
			burstPod("shared-decode-0", "decode", "127.0.20.100"),
		}
		otherPods := []*v1.Pod{
			burstPod("other-prefill-0", "prefill", "127.0.21.1"),
			burstPod("other-decode-0", "decode", "127.0.21.100"),
		}
		r := &pdRouter{
			cache:                 cache.NewForTest(),
			prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
			prefillRequestTracker: pd.NewPrefillRequestTracker(),
			pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
			prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
			selectionCounts:       map[string]int64{},
		}

		// Hold the base model's stripe lock.
		baseLock := r.selectLock(baseModel)
		baseLock.Lock()
		unlocked := false
		defer func() {
			if !unlocked {
				baseLock.Unlock()
			}
		}()

		// Unrelated base model must complete immediately.
		ctxOther := types.NewRoutingContext(context.Background(), "pd", otherBase, "hello", "req-other", "user")
		ctxOther.Engine = "vllm"
		doneOther := make(chan error, 1)
		go func() {
			_, _, err := r.filterPrefillDecodePods(ctxOther, otherPods)
			doneOther <- err
		}()
		select {
		case err := <-doneOther:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("unrelated base model blocked while baseModel stripe was held")
		}
		r.pendingDecodeTracker.RemovePendingDecode(ctxOther.RequestID)
		r.prefillRequestTracker.RemovePrefillRequest(ctxOther.RequestID)

		// Both LoRA adapters sharing baseModel must block until baseLock is released.
		startAdapter := func(adapter, reqID string) chan error {
			ctx := types.NewRoutingContext(context.Background(), "pd", adapter, "hello", reqID, "user")
			ctx.BaseModel = baseModel
			ctx.Engine = "vllm"
			done := make(chan error, 1)
			go func() {
				_, _, err := r.filterPrefillDecodePods(ctx, sharedPods)
				done <- err
			}()
			return done
		}
		doneA := startAdapter(loraA, "req-lora-a")
		doneB := startAdapter(loraB, "req-lora-b")

		select {
		case err := <-doneA:
			t.Fatalf("adapter %s completed while baseModel stripe was held (err=%v)", loraA, err)
		case err := <-doneB:
			t.Fatalf("adapter %s completed while baseModel stripe was held (err=%v)", loraB, err)
		case <-time.After(50 * time.Millisecond):
			// Expected: both adapters wait on baseModel's stripe.
		}

		baseLock.Unlock()
		unlocked = true

		for name, ch := range map[string]chan error{loraA: doneA, loraB: doneB} {
			select {
			case err := <-ch:
				require.NoError(t, err, "adapter %s failed after unlock", name)
			case <-time.After(2 * time.Second):
				t.Fatalf("adapter %s did not resume after baseModel stripe unlock", name)
			}
		}
		r.pendingDecodeTracker.RemovePendingDecode("req-lora-a")
		r.prefillRequestTracker.RemovePrefillRequest("req-lora-a")
		r.pendingDecodeTracker.RemovePendingDecode("req-lora-b")
		r.prefillRequestTracker.RemovePrefillRequest("req-lora-b")
	})

	t.Run("mixed_adapter_burst_splits_evenly", func(t *testing.T) {
		const (
			prefillCount = 4
			requests     = 64 // 32 loraA + 32 loraB across 4 shared pods -> 16 each
		)
		prefillPods := make([]*v1.Pod, 0, prefillCount)
		for i := 0; i < prefillCount; i++ {
			prefillPods = append(prefillPods, burstPod(fmt.Sprintf("lora-prefill-%d", i), "prefill", fmt.Sprintf("127.0.22.%d", i+1)))
		}
		decodePod := burstPod("lora-decode-0", "decode", "127.0.22.100")
		podList := &utils.PodArray{Pods: append(append([]*v1.Pod{}, prefillPods...), decodePod)}

		gate := make(chan struct{})
		tracker := pd.NewPrefillRequestTracker()
		pending := pd.NewPendingDecodeTracker()
		client := &http.Client{Transport: &gatedTransport{gate: gate}}
		r := &pdRouter{
			cache:                 cache.NewForTest(),
			prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
			prefillRequestTracker: tracker,
			pendingDecodeTracker:  pending,
			httpClient:            client,
			prefixUpdateCh:        make(chan prefixUpdateJob, 1024),
			selectionCounts:       map[string]int64{},
		}
		r.podSelector = selector.NewDefaultSelector(r.filterPrefillDecodePods)
		r.prefillExecutor = prefill.NewDefaultExecutor(client, tracker)

		ctxs := make([]*types.RoutingContext, requests)
		errs := make([]error, requests)
		for i := range ctxs {
			model := loraA
			if i%2 == 1 {
				model = loraB
			}
			ctx := types.NewRoutingContext(context.Background(), "pd", model, "hello", fmt.Sprintf("lora-burst-%d", i), "user")
			ctx.BaseModel = baseModel
			ctx.Engine = "vllm"
			ctx.ReqPath = testChatCompletionsPath
			ctx.ReqBody = []byte(`{"messages":[{"role":"user","content":"hello"}],"stream":true}`)
			ctxs[i] = ctx
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range ctxs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = r.Route(ctxs[i], podList)
			}(i)
		}
		close(start)

		deadline := time.Now().Add(20 * time.Second)
		for {
			total := int32(0)
			for _, cnt := range tracker.GetPrefillRequestCountsForPods(prefillPods) {
				total += cnt
			}
			if int(total) == requests {
				break
			}
			require.True(t, time.Now().Before(deadline), "only %d of %d requests registered before deadline", total, requests)
			time.Sleep(5 * time.Millisecond)
		}

		close(gate)
		wg.Wait()

		for i, err := range errs {
			require.NoErrorf(t, err, "request %d failed", i)
		}
		selected := map[string]int{}
		for _, ctx := range ctxs {
			selected[ctx.RespHeaders[HeaderPrefillTargetPod]]++
		}
		want := requests / prefillCount
		for _, pod := range prefillPods {
			assert.Equalf(t, want, selected[pod.Name], "shared pod %s selections (all: %v)", pod.Name, selected)
		}
	})
}

type lockCheckingCache struct {
	cache.Cache
	lock                  *sync.Mutex
	readsWhileLocked      atomic.Int64
	drainRateLookupsByPod sync.Map // podName -> *atomic.Int64
}

func (c *lockCheckingCache) checkLock() {
	if c.lock == nil {
		return
	}
	if c.lock.TryLock() {
		c.lock.Unlock()
		return
	}
	c.readsWhileLocked.Add(1)
}

func (c *lockCheckingCache) GetMetricValueByPod(podName, podNamespace, metricName string) (metrics.MetricValue, error) {
	c.checkLock()
	if metricName == metrics.RealtimeRunningRequestsDrainRate1m {
		val, _ := c.drainRateLookupsByPod.LoadOrStore(podName, &atomic.Int64{})
		val.(*atomic.Int64).Add(1)
	}
	return c.Cache.GetMetricValueByPod(podName, podNamespace, metricName)
}

func (c *lockCheckingCache) GetMetricValueByPodModel(podName, podNamespace, modelName, metricName string) (metrics.MetricValue, error) {
	c.checkLock()
	return c.Cache.GetMetricValueByPodModel(podName, podNamespace, modelName, metricName)
}

// TestFilterPrefillDecodePods_NoCacheReadsUnderSelectLock verifies Phase 1 of
// #3620: every read-only scraped metric lookup (decode throughput, KV usage,
// drain rate, readiness, KV capacity, and conductor prefill histogram) runs
// before selectStripe.Lock() is acquired, across all major policy pairings.
func TestFilterPrefillDecodePods_NoCacheReadsUnderSelectLock(t *testing.T) {
	const model = "lock-isolation-model"
	prefillPods := benchmarkPDPods(VLLMEngine, "prefill", 4, 3)
	decodePods := benchmarkPDPods(VLLMEngine, "decode", 4, 3)
	readyPods := append(append([]*v1.Pod{}, prefillPods...), decodePods...)

	podMetrics := make(map[string]map[string]metrics.MetricValue, len(readyPods))
	for _, pod := range prefillPods {
		podMetrics[pod.Name] = map[string]metrics.MetricValue{
			metrics.RequestPrefillTimeSeconds: &metrics.HistogramMetricValue{
				Sum:   0.5,
				Count: 10,
			},
		}
	}
	for i, pod := range decodePods {
		podMetrics[pod.Name] = map[string]metrics.MetricValue{
			metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: float64(1 + i%2)},
			metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 512},
			metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.25},
			metrics.KVCacheCapacityTokens:           &metrics.SimpleMetricValue{Value: float64(32768 * (1 + i%2))},
		}
	}
	baseCache := cache.NewWithPodsMetricsForTest(readyPods, model, podMetrics)
	prefixTable := prefixcacheindexer.NewPrefixHashTable()
	tokenTracker := pd.NewTokenLoadTracker()

	cases := []struct {
		name    string
		prefill func(c cache.Cache) pd.PrefillScorePolicy
		decode  pd.DecodeScorePolicy
	}{
		{
			name:    "prefix_cache+load_balancing",
			prefill: func(_ cache.Cache) pd.PrefillScorePolicy { return newPrefixCachePrefillPolicy(prefixTable) },
			decode:  pd.LoadBalancingDecodePolicy{},
		},
		{
			name: "hybrid_cache_load+token_load",
			prefill: func(_ cache.Cache) pd.PrefillScorePolicy {
				return newHybridCacheLoadPrefillPolicy(prefixTable, tokenTracker)
			},
			decode: pd.TokenLoadDecodePolicy{},
		},
		{
			name:    "conductor+conductor",
			prefill: func(c cache.Cache) pd.PrefillScorePolicy { return newConductorPrefillPolicy(prefixTable, c) },
			decode:  pd.ConductorDecodePolicy{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := &lockCheckingCache{Cache: baseCache}
			r := &pdRouter{
				cache:                 spy,
				prefillPolicy:         tc.prefill(spy),
				decodePolicy:          tc.decode,
				prefixCacheIndexer:    prefixTable,
				prefillRequestTracker: pd.NewPrefillRequestTracker(),
				pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
				tokenLoadTracker:      tokenTracker,
				prefixUpdateCh:        make(chan prefixUpdateJob, 64),
				selectionCounts:       map[string]int64{},
			}
			spy.lock = r.selectLock(model)

			ctx := types.NewRoutingContext(context.Background(), RouterPD, model,
				strings.Repeat("lock isolation prompt ", 16), "req-"+tc.name, "user")
			t.Cleanup(ctx.Delete)
			ctx.Engine = VLLMEngine
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = randReqBody(1024)

			p, d, err := r.filterPrefillDecodePods(ctx, readyPods)
			require.NoError(t, err)
			require.NotNil(t, p)
			require.NotNil(t, d)
			assert.Zero(t, spy.readsWhileLocked.Load(),
				"no r.cache metric lookups may execute while holding selectStripe.Lock()")
			// Confirm post-unlock bookkeeping still ran cleanly.
			r.countersMu.RLock()
			assert.EqualValues(t, 1, r.selectionCounts[utils.GeneratePodKey(p.Namespace, p.Name)])
			assert.EqualValues(t, 1, r.selectionCounts[utils.GeneratePodKey(d.Namespace, d.Name)])
			r.countersMu.RUnlock()
		})
	}
}

// TestPrefetchDecodeMetrics_DrainRateSubsetEquivalence verifies that per-roleset
// drain-rate short-circuiting skips redundant lookups for rolesets missing drain
// rates while still preserving exact drain-rate fast-path behavior when prefill
// imbalance narrows decodePods to a roleset that DOES report drain rates.
func TestPrefetchDecodeMetrics_DrainRateSubsetEquivalence(t *testing.T) {
	const model = "drain-subset-model"
	prefillPods := benchmarkPDPods(VLLMEngine, "prefill", 2, 3)
	decodePods := benchmarkPDPods(VLLMEngine, "decode", 2, 3)
	readyPods := append(append([]*v1.Pod{}, prefillPods...), decodePods...)

	// rs-0: NO drain rates on any decode pod.
	// rs-1: positive drain rates with >1.5 score ratio (fast pod vs slow pod).
	podMetrics := make(map[string]map[string]metrics.MetricValue, len(decodePods))
	for _, pod := range decodePods {
		rs := pod.Labels[PDRoleSetIdentifier]
		m := map[string]metrics.MetricValue{
			metrics.RealtimeNumRequestsRunning:      &metrics.SimpleMetricValue{Value: 4},
			metrics.AvgGenerationThroughputToksPerS: &metrics.SimpleMetricValue{Value: 500},
			metrics.KVCacheUsagePerc:                &metrics.SimpleMetricValue{Value: 0.2},
		}
		if rs == "vllm-rs-1" {
			// Make rep0 have a much higher drain rate (lower score = 4/10 = 0.4) than rep1/rep2 (4/1 = 4.0).
			if strings.HasSuffix(pod.Name, "rep0") {
				m[metrics.RealtimeRunningRequestsDrainRate1m] = &metrics.SimpleMetricValue{Value: 10}
			} else {
				m[metrics.RealtimeRunningRequestsDrainRate1m] = &metrics.SimpleMetricValue{Value: 1}
			}
		}
		podMetrics[pod.Name] = m
	}

	baseCache := cache.NewWithPodsMetricsForTest(readyPods, model, podMetrics)
	spy := &lockCheckingCache{Cache: baseCache}
	r := &pdRouter{
		cache:                 spy,
		prefillPolicy:         pd.NewLeastRequestPrefillPolicy(),
		decodePolicy:          pd.LoadBalancingDecodePolicy{},
		prefillRequestTracker: pd.NewPrefillRequestTracker(),
		pendingDecodeTracker:  pd.NewPendingDecodeTracker(),
		prefixUpdateCh:        make(chan prefixUpdateJob, 64),
		selectionCounts:       map[string]int64{},
	}

	ctx := types.NewRoutingContext(context.Background(), RouterPD, model, "hello", "req-drain", "user")
	t.Cleanup(ctx.Delete)
	ctx.Engine = VLLMEngine

	snaps := r.prefetchDecodeMetrics(ctx, decodePods, false, true)

	// In rs-0 (3 pods, all missing drain rate), short-circuiting must stop after 1 lookup.
	var rs0DrainLookups int64
	for _, pod := range decodePods {
		if pod.Labels[PDRoleSetIdentifier] == "vllm-rs-0" {
			if v, ok := spy.drainRateLookupsByPod.Load(pod.Name); ok {
				rs0DrainLookups += v.(*atomic.Int64).Load()
			}
		}
	}
	assert.EqualValues(t, 1, rs0DrainLookups, "missing drain rate in a roleset should short-circuit remaining pods in that roleset")

	runningCounts := make(map[string]int64, len(decodePods))
	for _, pod := range decodePods {
		runningCounts[utils.GeneratePodKey(pod.Namespace, pod.Name)] = 4
	}

	// Full fleet includes rs-0 (no drain rates), so drain-rate fast path must NOT fire.
	pickedFull, _, _, _, _, _, _ := r.loadImbalanceSelectDecodePodFromSnapshots(ctx, append([]*v1.Pod(nil), decodePods...), snaps, runningCounts, nil)
	assert.Nil(t, pickedFull, "full fleet with missing drain rates in rs-0 must not trigger drain-rate fast path")

	// Narrowed to rs-1 (all have drain rates), drain-rate fast path MUST pick rep0.
	rs1Decodes := utils.FilterPodsByLabel(decodePods, PDRoleSetIdentifier, "vllm-rs-1")
	pickedRS1, _, _, _, _, _, _ := r.loadImbalanceSelectDecodePodFromSnapshots(ctx, rs1Decodes, snaps, runningCounts, nil)
	require.NotNil(t, pickedRS1, "narrowing to rs-1 with complete drain rates must still trigger drain-rate fast path")
	assert.True(t, strings.HasSuffix(pickedRS1.Name, "rep0"), "expected highest-drain-rate pod rep0, got %s", pickedRS1.Name)
}

// TestDecodeKVCapacitiesFromSnapshots_MatchesDirect ensures prefetched raw KV
// capacities produce identical mean/capacity scaling factors to decodeKVCapacities
// even after decodePods is narrowed to a subset.
func TestDecodeKVCapacitiesFromSnapshots_MatchesDirect(t *testing.T) {
	const model = "kv-cap-subset-model"
	decodePods := benchmarkPDPods(VLLMEngine, "decode", 2, 2)
	podMetrics := map[string]map[string]metrics.MetricValue{
		decodePods[0].Name: {metrics.KVCacheCapacityTokens: &metrics.SimpleMetricValue{Value: 10000}},
		decodePods[1].Name: {metrics.KVCacheCapacityTokens: &metrics.SimpleMetricValue{Value: 30000}},
		decodePods[2].Name: {metrics.KVCacheCapacityTokens: &metrics.SimpleMetricValue{Value: 50000}},
		// decodePods[3] intentionally omits capacity to exercise mean fallback (factor = 1).
	}
	c := cache.NewWithPodsMetricsForTest(decodePods, model, podMetrics)
	r := &pdRouter{cache: c}
	ctx := types.NewRoutingContext(context.Background(), RouterPD, model, "", "req-cap", "user")
	t.Cleanup(ctx.Delete)

	snaps := r.prefetchDecodeMetrics(ctx, decodePods, true, false)

	// Full set equivalence.
	assert.Equal(t, r.decodeKVCapacities(true, decodePods), decodeKVCapacitiesFromSnapshots(true, decodePods, snaps))

	// Narrowed subset (rs-1 only: 50000 + unknown) must recompute mean over rs-1, not the full fleet.
	rs1 := utils.FilterPodsByLabel(decodePods, PDRoleSetIdentifier, "vllm-rs-1")
	assert.Equal(t, r.decodeKVCapacities(true, rs1), decodeKVCapacitiesFromSnapshots(true, rs1, snaps))
}

// TestKeyedPrefillScorers_MatchScorePod verifies every built-in prefill scorer's
// ScorePodByKey matches ScorePod identically.
func TestKeyedPrefillScorers_MatchScorePod(t *testing.T) {
	const model = "keyed-scorer-model"
	pods := benchmarkPDPods(VLLMEngine, "prefill", 2, 2)
	podMetrics := map[string]map[string]metrics.MetricValue{
		pods[0].Name: {metrics.RequestPrefillTimeSeconds: &metrics.HistogramMetricValue{Sum: 0.4, Count: 8}},
	}
	c := cache.NewWithPodsMetricsForTest(pods, model, podMetrics)
	prefixTable := prefixcacheindexer.NewPrefixHashTable()
	tok := prefixcache.NewTokenizer()
	tokenTracker := pd.NewTokenLoadTracker()

	prompt := "keyed scorer parity prompt"
	tokens, err := tok.TokenizeInputText(prompt)
	require.NoError(t, err)
	prefixTable.AddPrefix(prefixTable.GetPrefixHashes(tokens), model, utils.GeneratePodKey(pods[0].Namespace, pods[0].Name))
	tokenTracker.AcquirePrefill("seed", utils.GeneratePodKey(pods[1].Namespace, pods[1].Name), 1200)

	readyMap := make(map[string]struct{}, len(pods))
	for _, p := range pods {
		readyMap[utils.GeneratePodKey(p.Namespace, p.Name)] = struct{}{}
	}
	ctx := types.NewRoutingContext(context.Background(), RouterPD, model, prompt, "req-keyed", "user")
	t.Cleanup(ctx.Delete)

	policies := []pd.PrefillScorePolicy{
		pd.NewPrefixCachePrefillPolicy(tok, prefixTable),
		pd.NewLeastRequestPrefillPolicy(),
		pd.NewConductorPrefillPolicy(tok, prefixTable, c, pd.NewConductorPrefillPolicyConfig()),
		pd.NewTokenLoadPrefillPolicy(tokenTracker),
		pd.NewHybridCacheLoadPrefillPolicy(tok, prefixTable, tokenTracker),
	}

	for _, pol := range policies {
		t.Run(pol.Name(), func(t *testing.T) {
			scorer, err := pol.Prepare(ctx, pods, readyMap)
			require.NoError(t, err)
			keyed, ok := scorer.(pd.KeyedPrefillScorer)
			require.True(t, ok, "policy %s scorer must implement KeyedPrefillScorer", pol.Name())
			for i, p := range pods {
				key := utils.GeneratePodKey(p.Namespace, p.Name)
				reqCnt := float64(i + 1)
				assert.InDelta(t, scorer.ScorePod(p, reqCnt, 4), keyed.ScorePodByKey(p, key, reqCnt, 4), 1e-12)
			}
		})
	}
}

// countingGatedTransport counts prefill calls and holds each one open until gate closes.
type countingGatedTransport struct {
	calls atomic.Int32
	gate  <-chan struct{}
}

func (tr *countingGatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	if req.Body != nil {
		_ = req.Body.Close()
	}
	select {
	case <-tr.gate:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    req,
	}, nil
}

// capOneAdmitter stands in for the gateway's requestsInflight admission with a cap of one
// running request per pod.
func capOneAdmitter(running *sync.Map) func(pod *v1.Pod) error {
	return func(pod *v1.Pod) error {
		count, _ := running.LoadOrStore(pod.Name, new(atomic.Int32))
		if !count.(*atomic.Int32).CompareAndSwap(0, 1) {
			return types.ErrTargetReplicaInflightExceeded
		}
		return nil
	}
}

// TestPDRouter_FullDecodePodRejectsBeforePrefill is the reproduction from the issue: with a
// cap of one on the decode pod, a request that arrives while another request's prefill is
// still running must be rejected without sending a prefill of its own. Admitting the decode
// pod only after Route returns let both requests run a prefill before one was rejected.
func TestPDRouter_FullDecodePodRejectsBeforePrefill(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	podList := &utils.PodArray{Pods: []*v1.Pod{prefillPod, decodePod}}

	gate := make(chan struct{})
	transport := &countingGatedTransport{gate: gate}
	r, tokenLoad := newTokenLoadTestRouter(t, &http.Client{Transport: transport})

	var running sync.Map
	first := tokenLoadRequest(t, "first", 4000)
	first.SetTargetAdmitter(capOneAdmitter(&running))
	second := tokenLoadRequest(t, "second", 4000)
	second.SetTargetAdmitter(capOneAdmitter(&running))

	firstDone := make(chan error, 1)
	go func() {
		_, err := r.Route(first, podList)
		firstDone <- err
	}()
	require.Eventually(t, func() bool { return transport.calls.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the first request's prefill should be in flight")

	secondDone := make(chan error, 1)
	go func() {
		_, err := r.Route(second, podList)
		secondDone <- err
	}()
	var secondErr error
	select {
	case secondErr = <-secondDone:
	case <-time.After(time.Second):
		// The second request reached its own prefill instead of being rejected; let both
		// finish so the assertions below report it.
		close(gate)
		secondErr = <-secondDone
		gate = nil
	}
	assert.True(t, errors.Is(secondErr, types.ErrTargetReplicaInflightExceeded), "got %v", secondErr)
	assert.Equal(t, int32(1), transport.calls.Load(), "a rejected request must not send a prefill")
	assert.Equal(t, 1, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)),
		"only the admitted request should count against the prefill pod")

	if gate != nil {
		close(gate)
	}
	require.NoError(t, <-firstDone)
	assert.Equal(t, decodePod.Name, first.TargetPod().Name)

	// The rejected request released everything Select registered for it.
	active, _ := tokenLoad.GetLoad(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name))
	assert.Equal(t, float64(0), active)
	assert.Equal(t, 0, r.prefillRequestTracker.GetPrefillRequestCountsForPod(utils.GeneratePodKey(prefillPod.Namespace, prefillPod.Name)))
}

// TestPDRouter_AdmitsDecodePodBeforePrefill checks the order for an admitted request: the
// decode pod is admitted once, before the prefill leg is sent, and stays the target.
func TestPDRouter_AdmitsDecodePodBeforePrefill(t *testing.T) {
	prefillPod := burstPod("prefill-0", "prefill", "127.0.0.1")
	decodePod := burstPod("decode-0", "decode", "127.0.0.100")
	podList := &utils.PodArray{Pods: []*v1.Pod{prefillPod, decodePod}}

	gate := make(chan struct{})
	close(gate)
	transport := &countingGatedTransport{gate: gate}
	r, _ := newTokenLoadTestRouter(t, &http.Client{Transport: transport})

	ctx := tokenLoadRequest(t, "admitted", 4000)
	var admitted []string
	var prefillsAtAdmission int32 = -1
	ctx.SetTargetAdmitter(func(pod *v1.Pod) error {
		admitted = append(admitted, pod.Name)
		prefillsAtAdmission = transport.calls.Load()
		return nil
	})

	_, err := r.Route(ctx, podList)
	require.NoError(t, err)
	assert.Equal(t, []string{decodePod.Name}, admitted)
	assert.Equal(t, int32(0), prefillsAtAdmission, "the decode pod must be admitted before the prefill is sent")
	assert.Equal(t, int32(1), transport.calls.Load())
	assert.Equal(t, decodePod.Name, ctx.TargetPod().Name)
}

// queuedPrefixCredits drains the prefix updates Route enqueued and returns the pods they
// credit. Nothing else drains prefixUpdateCh in these fixtures.
func queuedPrefixCredits(r *pdRouter) []string {
	var pods []string
	for {
		select {
		case job := <-r.prefixUpdateCh:
			pods = append(pods, job.pod)
		default:
			return pods
		}
	}
}

func prefixCreditPodList() *utils.PodArray {
	return &utils.PodArray{Pods: []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("prefill-1", "prefill", "127.0.0.2"),
		burstPod("decode-0", "decode", "127.0.0.100"),
	}}
}

// A request whose decode pod rejects it (the gateway's requestsInflight cap) sends no
// prefill, so it must not credit the prefill pod with its prompt either: the credit would
// draw the next requests with that prefix to a pod that never computed it.
func TestPDRouter_RejectedRequestCreditsNoPrefillPod(t *testing.T) {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	ctx := hybridRequest(t, "rejected", 4000, "")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := r.Route(ctx, prefixCreditPodList())
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.Empty(t, queuedPrefixCredits(r), "a rejected request must not credit a prefill pod")
	_, pending := r.pendingPrefixCredits.Load(ctx.TrackerKey())
	assert.False(t, pending, "Route must take the request's pending credit")
}

// An admitted request credits its prefill pod before the prefill leg is sent, as before,
// so requests with the same prefix that arrive while that prefill runs follow it there.
func TestPDRouter_AdmittedRequestCreditsPrefillPodBeforePrefill(t *testing.T) {
	gate := make(chan struct{})
	transport := &countingGatedTransport{gate: gate}
	r, _, _ := newHybridCacheLoadTestRouter(t, &http.Client{Transport: transport}, pd.HybridCacheLoadConfig{Factor: 0.5})
	ctx := hybridRequest(t, "admitted", 4000, "")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	done := make(chan error, 1)
	go func() {
		_, err := r.Route(ctx, prefixCreditPodList())
		done <- err
	}()
	require.Eventually(t, func() bool { return transport.calls.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the prefill should be in flight")
	credited := queuedPrefixCredits(r)
	close(gate)
	require.NoError(t, <-done)
	assert.Equal(t, []string{burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod])}, credited,
		"the prefill pod is credited while its prefill is still running")
}

type selectiveFailingTransport struct {
	failingHost  string
	statusCode   int
	failingCalls atomic.Int32
	healthyCalls atomic.Int32
}

func (tr *selectiveFailingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if strings.Contains(req.URL.Host, tr.failingHost) {
		tr.failingCalls.Add(1)
		return &http.Response{
			StatusCode: tr.statusCode,
			Status:     http.StatusText(tr.statusCode),
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"pod failing"}`)),
			Request:    req,
		}, nil
	}
	tr.healthyCalls.Add(1)
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Request:    req,
	}, nil
}

// TestPDRouter_FailedPrefillRemovesPrefixCredit verifies that when a prefill request fails,
// any prefix credit enqueued during selection is followed by a removal update so the failing
// pod does not retain unearned prefix cache credit.
func TestPDRouter_FailedPrefillRemovesPrefixCredit(t *testing.T) {
	transport := &selectiveFailingTransport{failingHost: "127.0.0.1", statusCode: http.StatusServiceUnavailable}
	r, _, _ := newHybridCacheLoadTestRouter(t, &http.Client{Transport: transport}, pd.HybridCacheLoadConfig{Factor: 0.5})

	singlePodList := &utils.PodArray{Pods: []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("decode-0", "decode", "127.0.0.100"),
	}}
	ctx := hybridRequest(t, "failed-prefill", 4000, "")

	_, err := r.Route(ctx, singlePodList)
	require.Error(t, err)

	// Collect the jobs Route enqueued
	var jobs []prefixUpdateJob
	for {
		select {
		case job := <-r.prefixUpdateCh:
			jobs = append(jobs, job)
		default:
			goto drained
		}
	}
drained:
	require.Len(t, jobs, 2, "must enqueue both initial credit and rollback removal on failure")
	assert.False(t, jobs[0].remove, "first job was credit")
	assert.Equal(t, burstPodKey("prefill-0"), jobs[0].pod)
	assert.True(t, jobs[1].remove, "second job was removal rollback")
	assert.Equal(t, burstPodKey("prefill-0"), jobs[1].pod)
}

// TestPDRouter_FailingPrefillPodEjectedDivertsTraffic reproduces Issue #3222:
// When prefill-1 fails every prefill, consecutive failure tracking ejects prefill-1
// after the threshold, diverting all subsequent requests to healthy prefill-0 instead
// of prefill-1 drawing 39/40 requests due to zero load.
func TestPDRouter_FailingPrefillPodEjectedDivertsTraffic(t *testing.T) {
	transport := &selectiveFailingTransport{failingHost: "127.0.0.2", statusCode: http.StatusServiceUnavailable}
	r, _, _ := newHybridCacheLoadTestRouter(t, &http.Client{Transport: transport}, pd.HybridCacheLoadConfig{Factor: 0.5})
	r.prefillRequestTracker.SetFailureEjectionConfig(3, 10*time.Second, 60*time.Second)

	podList := prefixCreditPodList() // prefill-0 on 127.0.0.1, prefill-1 on 127.0.0.2, decode-0 on 127.0.0.100

	var prefill1Attempts int
	var prefill0Successes int

	// Run 20 requests sharing the same prompt
	for i := 0; i < 20; i++ {
		reqID := fmt.Sprintf("req-%d", i)
		ctx := hybridRequest(t, reqID, 4000, "")
		_, err := r.Route(ctx, podList)
		targetPrefill := ctx.RespHeaders[HeaderPrefillTargetPod]
		switch targetPrefill {
		case "prefill-1":
			prefill1Attempts++
			assert.Error(t, err)
		case "prefill-0":
			prefill0Successes++
			assert.NoError(t, err)
		}
	}

	// prefill-1 should fail exactly 3 times (the consecutive failure threshold),
	// after which it is ejected and all remaining 17 requests go to healthy prefill-0.
	assert.Equal(t, 3, prefill1Attempts, "failing pod must be ejected after reaching the threshold")
	assert.Equal(t, 17, prefill0Successes, "all subsequent requests must route to the healthy pod")
	assert.True(t, r.prefillRequestTracker.IsPrefillPodEjected(burstPodKey("prefill-1"), time.Now()))
}

// Each side has one busier and one idler pod, too close to trip the imbalance
// fast paths or overload filters, so the blended scores make the pick.
func TestPDRouter_ScorerListsPickIdlerPods(t *testing.T) {
	readyPods := []*v1.Pod{
		burstPod("prefill-busy", "prefill", "127.0.0.1"),
		burstPod("prefill-idle", "prefill", "127.0.0.2"),
		burstPod("decode-busy", "decode", "127.0.0.100"),
		burstPod("decode-idle", "decode", "127.0.0.101"),
	}
	const routingConfig = `{"prefillScorePolicy":"prefix_cache:5,least_request:4","decodeScorePolicy":"load_balance:2,least_request:1"}`
	for i := range 20 {
		r, _ := newTokenLoadTestRouter(t, &http.Client{})
		r.prefixCacheIndexer = prefixcacheindexer.NewPrefixHashTable()
		r.prefillRequestTracker.AddPrefillRequest("earlier", burstPodKey("prefill-busy"))
		r.pendingDecodeTracker.AddPendingDecode("earlier", burstPodKey("decode-busy"))

		prefillPod, decodePod, err := r.filterPrefillDecodePods(scorerListRequest(t, "next", routingConfig), readyPods)
		require.NoError(t, err)
		require.Equal(t, "prefill-idle", prefillPod.Name, "iteration %d", i)
		require.Equal(t, "decode-idle", decodePod.Name, "iteration %d", i)
	}
}

// prefixHolderRouter returns a router whose index says pod holds ctx's prompt.
func prefixHolderRouter(t *testing.T, ctx *types.RoutingContext, pod string) *pdRouter {
	t.Helper()
	r, _ := newTokenLoadTestRouter(t, &http.Client{})
	r.prefixCacheIndexer = prefixcacheindexer.NewPrefixHashTable()
	tokens, err := prefixcache.NewTokenizer().TokenizeInputText(ctx.PrefixText())
	require.NoError(t, err)
	r.prefixCacheIndexer.AddPrefix(r.prefixCacheIndexer.GetPrefixHashes(tokens), ctx.Model, burstPodKey(pod))
	return r
}

// Rolesets are compared by the first listed scorer, not by the blend: blended,
// one pending decode request on the holder's roleset would outweigh the whole
// prefix match.
func TestPDRouter_ScorerListsKeepPrefixAffinityAcrossRolesets(t *testing.T) {
	readyPods := []*v1.Pod{
		burstPod("prefill-a", "prefill", "127.0.0.1"),
		burstPod("prefill-b", "prefill", "127.0.0.2"),
		burstPod("decode-a", "decode", "127.0.0.100"),
		burstPod("decode-b", "decode", "127.0.0.101"),
	}
	for i, pod := range readyPods {
		pod.Labels[PDRoleSetIdentifier] = []string{"rs-a", "rs-b"}[i%2]
	}
	ctx := scorerListRequest(t, "next", `{"prefillScorePolicy":"prefix_cache:5,least_request:4","decodeScorePolicy":"load_balance:2,least_request:1"}`)
	ctx.Message = strings.Repeat("shared system prompt ", 100)

	for i := range 20 {
		r := prefixHolderRouter(t, ctx, "prefill-a")
		r.pendingDecodeTracker.AddPendingDecode("earlier", burstPodKey("decode-a"))

		prefillPod, decodePod, err := r.filterPrefillDecodePods(ctx, readyPods)
		require.NoError(t, err)
		require.Equal(t, "prefill-a", prefillPod.Name, "iteration %d", i)
		require.Equal(t, "decode-a", decodePod.Name, "iteration %d", i)
		r.pendingPrefixCredits.Delete(ctx.TrackerKey())
	}
}

// Within a roleset the blend decides: here prefix_cache outweighs the first
// listed least_request, which alone would take the idle pod.
func TestPDRouter_ScorerListBlendPicksWithinRoleset(t *testing.T) {
	readyPods := []*v1.Pod{
		burstPod("prefill-holder", "prefill", "127.0.0.1"),
		burstPod("prefill-idle", "prefill", "127.0.0.2"),
		burstPod("decode", "decode", "127.0.0.100"),
	}
	for policy, want := range map[string]string{
		"least_request:4,prefix_cache:5": "prefill-holder",
		"least_request":                  "prefill-idle",
	} {
		ctx := scorerListRequest(t, "next", fmt.Sprintf(`{"prefillScorePolicy":%q}`, policy))
		ctx.Message = strings.Repeat("shared system prompt ", 100)
		r := prefixHolderRouter(t, ctx, "prefill-holder")
		r.prefillRequestTracker.AddPrefillRequest("earlier", burstPodKey("prefill-holder"))

		prefillPod, _, err := r.filterPrefillDecodePods(ctx, readyPods)
		require.NoError(t, err)
		assert.Equal(t, want, prefillPod.Name, policy)
	}
}

type tiedPrefillScorer struct{ pd.PrefillScorer }

func (tiedPrefillScorer) ScorePods(pods []*v1.Pod, _ []string, _ []float64, _ float64) (blended, pairing []float64) {
	return make([]float64, len(pods)), make([]float64, len(pods))
}

type tiedDecodePolicy struct{ pd.LeastRequestDecodePolicy }

func (tiedDecodePolicy) ScoreDecodePods(_ *types.RoutingContext, pods []*v1.Pod, _ []pd.DecodePodInput) (blended, pairing []float64) {
	return make([]float64, len(pods)), make([]float64, len(pods))
}

// Pods are shuffled before scoring, so only the load tie-break makes the pick
// the same on every pass.
func TestPDRouter_EqualBatchScoresGoToTheIdlerPod(t *testing.T) {
	r, _ := newTokenLoadTestRouter(t, &http.Client{})
	busy := burstPod("busy", "decode", "127.0.0.1")
	idle := burstPod("idle", "decode", "127.0.0.2")
	counts := map[string]float64{burstPodKey("busy"): 1, burstPodKey("idle"): 0}
	leastRequest, err := pd.NewLeastRequestPrefillPolicy().Prepare(nil, nil, nil)
	require.NoError(t, err)

	for i := range 20 {
		ctx := tokenLoadRequest(t, "tie", 400)
		prefillScores, _, _ := r.scorePreparedPrefillPodsWithKeys(ctx, []*v1.Pod{busy, idle}, nil,
			map[string]int32{burstPodKey("busy"): 1}, tiedPrefillScorer{leastRequest})
		require.Equal(t, "idle", prefillScores["burst-rs"].Pod.Name, "iteration %d", i)

		run := r.scoreDecodePods(ctx, []*v1.Pod{busy, idle}, 1, 1, 100, counts,
			map[string]float64{}, map[string]float64{}, tiedDecodePolicy{})
		require.Equal(t, "idle", run.PerRoleset["burst-rs"].Pod.Name, "iteration %d", i)
	}
}
