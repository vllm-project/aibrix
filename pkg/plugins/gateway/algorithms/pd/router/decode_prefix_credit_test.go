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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	v1 "k8s.io/api/core/v1"
)

func decodeCreditPodList() *utils.PodArray {
	return &utils.PodArray{Pods: []*v1.Pod{
		burstPod("prefill-0", "prefill", "127.0.0.1"),
		burstPod("decode-0", "decode", "127.0.0.100"),
		burstPod("decode-1", "decode", "127.0.0.101"),
	}}
}

// enableDecodePrefixAffinity turns the flag on for the test and gives the
// router a fresh decode-side table, mirroring the production singleton.
func enableDecodePrefixAffinity(t *testing.T, r *pdRouter, prefillTable *prefixcacheindexer.PrefixHashTable) *prefixcacheindexer.PrefixHashTable {
	t.Helper()
	old := aibrixDecodePrefixAffinity
	aibrixDecodePrefixAffinity = true
	t.Cleanup(func() { aibrixDecodePrefixAffinity = old })
	// The router's prefix hashes are computed with the prefill table's seed,
	// so the decode table must share it.
	table := prefixcacheindexer.NewPrefixHashTableWithSeed(prefillTable.Seed())
	r.decodePrefixCacheIndexer = table
	return table
}

func decodeCreditReadyPods() map[string]struct{} {
	return map[string]struct{}{
		burstPodKey("prefill-0"): {},
		burstPodKey("decode-0"):  {},
		burstPodKey("decode-1"):  {},
	}
}

// queuedPrefixJobs drains the prefix updates Route enqueued and returns the
// full jobs, so tests can see which table each credit targets.
func queuedPrefixJobs(r *pdRouter) []prefixUpdateJob {
	var jobs []prefixUpdateJob
	for {
		select {
		case job := <-r.prefixUpdateCh:
			jobs = append(jobs, job)
		default:
			return jobs
		}
	}
}

// decodePickKey maps the address Route returned to the decode pod's tracker key.
func decodePickKey(t *testing.T, addr string) string {
	t.Helper()
	ip, _, found := strings.Cut(addr, ":")
	require.True(t, found, "Route must return host:port, got %q", addr)
	switch ip {
	case "127.0.0.100":
		return burstPodKey("decode-0")
	case "127.0.0.101":
		return burstPodKey("decode-1")
	default:
		t.Fatalf("Route returned an address outside the fixture: %q", addr)
		return ""
	}
}

// With affinity on, an admitted request credits the decode pod it was routed
// to as well as the prefill pod, into a separate table.
func TestDecodePrefixAffinity_AdmittedRequestCreditsDecodePod(t *testing.T) {
	r, _, prefillTable := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	enableDecodePrefixAffinity(t, r, prefillTable)
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	jobs := queuedPrefixJobs(r)
	require.Len(t, jobs, 1, "prefill and decode credits must travel on one job")
	job := jobs[0]
	assert.Equal(t, burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod]), job.pod)
	assert.Equal(t, decodePickKey(t, addr), job.decodePod,
		"the decode credit must name the decode pod the request was routed to")
	assert.NotEmpty(t, job.prefixHashes, "both pods are credited with the same prefix blocks")
}

// With affinity on, the decode credit lands in a separate table: matching
// against each table never mixes prefill and decode pods.
func TestDecodePrefixAffinity_TablesStaySeparate(t *testing.T) {
	r, _, prefillTable := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	decodeTable := enableDecodePrefixAffinity(t, r, prefillTable)
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	// Apply the queued credits through the real updater.
	r.prefixCacheIndexer = prefillTable
	applyQueuedPrefixJobs(t, r)

	decodeMatches, _ := decodeTable.MatchPrefix([]byte(hybridTestMessage), ctx.Model, decodeCreditReadyPods())
	require.NotEmpty(t, decodeMatches, "decode table must match the session prefix")
	assert.Contains(t, decodeMatches, decodePickKey(t, addr))
	assert.NotContains(t, decodeMatches, burstPodKey("prefill-0"),
		"decode table must not learn prefill pods")

	prefillMatches, _ := prefillTable.MatchPrefix([]byte(hybridTestMessage), ctx.Model, decodeCreditReadyPods())
	require.NotEmpty(t, prefillMatches, "prefill table must match the session prefix")
	assert.Contains(t, prefillMatches, burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod]))
	assert.NotContains(t, prefillMatches, decodePickKey(t, addr),
		"prefill table must not learn decode pods")
}

// Default off: routing is unchanged, only the prefill pod is credited.
func TestDecodePrefixAffinity_DisabledCreditsPrefillOnly(t *testing.T) {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	_, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	jobs := queuedPrefixJobs(r)
	require.Len(t, jobs, 1, "with affinity off only the prefill pod is credited")
	assert.Empty(t, jobs[0].decodePod)
	assert.Equal(t, burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod]), jobs[0].pod)
}

// A request its decode pod rejects credits neither pod, affinity on or off.
func TestDecodePrefixAffinity_RejectedRequestCreditsNoPod(t *testing.T) {
	r, _, prefillTable := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	enableDecodePrefixAffinity(t, r, prefillTable)
	ctx := hybridRequest(t, "rejected", 4000, "")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := r.Route(ctx, decodeCreditPodList())
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.Empty(t, queuedPrefixJobs(r), "a rejected request must not credit any pod")
}

// applyQueuedPrefixJobs runs the queued jobs through startPrefixUpdater and
// waits for the worker to drain them.
func applyQueuedPrefixJobs(t *testing.T, r *pdRouter) {
	t.Helper()
	jobs := queuedPrefixJobs(r)
	r.startPrefixUpdater()
	for _, j := range jobs {
		r.prefixUpdateCh <- j
	}
	require.Eventually(t, func() bool { return len(r.prefixUpdateCh) == 0 }, 2*time.Second, 5*time.Millisecond)
	// The worker pops a job before applying it; give the last one time to land.
	time.Sleep(50 * time.Millisecond)
}

// One job carries both credits, so a free slot takes both and a full channel
// takes neither. A split send (prefill and decode as separate messages) would
// grow the queue by two, or leave a decode credit queued without its prefill
// credit when one slot is free.
func TestDecodePrefixAffinity_CreditsAreEnqueuedAndDroppedAsOneJob(t *testing.T) {
	r := &pdRouter{prefixUpdateCh: make(chan prefixUpdateJob, 2)}
	r.prefixUpdateCh <- prefixUpdateJob{model: "m", pod: "ns/first"} // one slot left
	job := prefixUpdateJob{prefixHashes: []uint64{1, 2}, model: "m", pod: "ns/p", decodePod: "ns/d"}

	r.enqueuePrefixUpdate(job) // takes the last free slot
	require.Len(t, r.prefixUpdateCh, 2, "one job must use exactly one slot")
	<-r.prefixUpdateCh
	got := <-r.prefixUpdateCh
	assert.Equal(t, "ns/p", got.pod)
	assert.Equal(t, "ns/d", got.decodePod, "the decode credit rides on the same job as the prefill credit")

	// Full channel: the whole job is dropped, nothing is queued alone.
	r.prefixUpdateCh <- prefixUpdateJob{model: "m", pod: "ns/a"}
	r.prefixUpdateCh <- prefixUpdateJob{model: "m", pod: "ns/b"}
	r.enqueuePrefixUpdate(job)
	require.Len(t, r.prefixUpdateCh, 2)
	for i := 0; i < 2; i++ {
		queued := <-r.prefixUpdateCh
		assert.NotEqual(t, "ns/d", queued.decodePod, "a dropped job must not leave its decode credit behind")
		assert.NotEqual(t, "ns/p", queued.pod)
	}
}

// The updater applies one job to both tables.
func TestDecodePrefixAffinity_UpdaterAppliesBothTables(t *testing.T) {
	prefillTable := prefixcacheindexer.NewPrefixHashTable()
	decodeTable := prefixcacheindexer.NewPrefixHashTableWithSeed(prefillTable.Seed())
	r := &pdRouter{
		prefixCacheIndexer:       prefillTable,
		decodePrefixCacheIndexer: decodeTable,
		prefixUpdateCh:           make(chan prefixUpdateJob, 8),
	}
	r.startPrefixUpdater()
	t.Cleanup(func() { close(r.prefixUpdateCh) })
	text := []byte(hybridTestMessage)
	r.enqueuePrefixUpdate(prefixUpdateJob{prefixHashes: prefillTable.GetPrefixHashes(text), model: "m", pod: "ns/p", decodePod: "ns/d"})
	ready := map[string]struct{}{"ns/p": {}, "ns/d": {}}
	require.Eventually(t, func() bool {
		p, _ := prefillTable.MatchPrefix(text, "m", ready)
		d, _ := decodeTable.MatchPrefix(text, "m", ready)
		return p["ns/p"] > 0 && d["ns/d"] > 0
	}, 2*time.Second, 5*time.Millisecond)
	p, _ := prefillTable.MatchPrefix(text, "m", ready)
	d, _ := decodeTable.MatchPrefix(text, "m", ready)
	assert.NotContains(t, p, "ns/d")
	assert.NotContains(t, d, "ns/p")
}

// A router built on a prefill table with a different seed than the shared
// decode table refuses decode affinity instead of recording credits that can
// never match.
func TestDecodeTableFor_RefusesSeedMismatch(t *testing.T) {
	shared := prefixcacheindexer.GetSharedPrefixHashTable()
	assert.Same(t, prefixcacheindexer.GetSharedDecodePrefixHashTable(), decodeTableFor(shared),
		"the shared prefill table pairs with the shared decode table")

	custom := prefixcacheindexer.NewPrefixHashTableWithSeed(shared.Seed() + 1)
	assert.Nil(t, decodeTableFor(custom), "a prefill table with another seed must disable decode affinity")
	assert.Nil(t, decodeTableFor(nil))
}

// With affinity off, a request its decode pod rejects credits no pod either.
func TestDecodePrefixAffinity_RejectedRequestCreditsNoPodFlagOff(t *testing.T) {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	ctx := hybridRequest(t, "rejected-off", 4000, "")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := r.Route(ctx, decodeCreditPodList())
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.Empty(t, queuedPrefixJobs(r), "a rejected request must not credit any pod")
}

// Through the real constructor: with affinity on, a router built on the shared
// prefill table gets the shared decode table, and one built on a table with a
// different seed refuses decode affinity. With affinity off it never allocates one.
func TestNewPDRouter_DecodeTableWiring(t *testing.T) {
	old := aibrixDecodePrefixAffinity
	t.Cleanup(func() { aibrixDecodePrefixAffinity = old })

	build := func(prefill *prefixcacheindexer.PrefixHashTable) *pdRouter {
		raw, err := NewPDRouterWithCacheAndPrefixIndexer(cache.NewForTest(), prefill)
		require.NoError(t, err)
		return raw.(*pdRouter)
	}

	aibrixDecodePrefixAffinity = true
	shared := prefixcacheindexer.GetSharedPrefixHashTable()
	assert.Same(t, prefixcacheindexer.GetSharedDecodePrefixHashTable(), build(shared).decodePrefixCacheIndexer)
	assert.Nil(t, build(prefixcacheindexer.NewPrefixHashTableWithSeed(shared.Seed()+1)).decodePrefixCacheIndexer,
		"a prefill table with another seed must leave decode affinity off")

	aibrixDecodePrefixAffinity = false
	assert.Nil(t, build(shared).decodePrefixCacheIndexer, "flag off must not wire a decode table")
}
