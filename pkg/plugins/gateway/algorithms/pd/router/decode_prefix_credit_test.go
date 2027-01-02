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

// enableDecodePrefixAffinity turns the flag on for the test.
func enableDecodePrefixAffinity(t *testing.T) {
	t.Helper()
	old := aibrixDecodePrefixAffinity
	aibrixDecodePrefixAffinity = true
	t.Cleanup(func() { aibrixDecodePrefixAffinity = old })
}

// queuedPrefixJobs drains the prefix updates Route enqueued and returns the
// full jobs, so tests can see which pods each credit targets.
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
// to as well as the prefill pod, on one job.
func TestDecodePrefixAffinity_AdmittedRequestCreditsDecodePod(t *testing.T) {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	enableDecodePrefixAffinity(t)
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

// Selecting the cache_load decode policy also activates the decode credit,
// with the flag off: the policy reads those credits, so selecting it must
// write them.
func TestDecodePrefixAffinity_CacheLoadPolicyActivatesDecodeCredit(t *testing.T) {
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	r.decodePolicy = pd.CacheLoadDecodePolicy{}
	require.False(t, aibrixDecodePrefixAffinity, "this test covers the flag-off path")
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	jobs := queuedPrefixJobs(r)
	require.Len(t, jobs, 1)
	assert.Equal(t, decodePickKey(t, addr), jobs[0].decodePod,
		"cache_load reads the decode credits, so selecting it must write them")
}

// Both credits land in the one shared table; the ready-set filter is what
// keeps the roles apart: decode pods never match a prefill lookup and prefill
// pods never match a decode lookup.
func TestDecodePrefixAffinity_RolesStaySeparateInOneTable(t *testing.T) {
	r, _, table := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	enableDecodePrefixAffinity(t)
	ctx := hybridRequest(t, "turn1", 4000, "session-A")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return nil })

	addr, err := r.Route(ctx, decodeCreditPodList())
	require.NoError(t, err)

	// Apply the queued credits through the real updater.
	applyQueuedPrefixJobs(t, r)

	text := []byte(hybridTestMessage)
	hashes := table.GetPrefixHashes(text)
	require.NotEmpty(t, hashes)
	prefillKey := burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod])
	decodeKey := decodePickKey(t, addr)

	decodeMatches := table.MatchPrefixHashes(hashes, ctx.Model, map[string]struct{}{
		burstPodKey("decode-0"): {}, burstPodKey("decode-1"): {},
	})
	assert.Contains(t, decodeMatches, decodeKey, "the decode lookup must find the credited decode pod")
	assert.NotContains(t, decodeMatches, prefillKey,
		"a prefill pod key in the table must never surface in a decode lookup")

	prefillMatches := table.MatchPrefixHashes(hashes, ctx.Model, map[string]struct{}{
		prefillKey: {},
	})
	assert.Contains(t, prefillMatches, prefillKey, "the prefill lookup must find the credited prefill pod")
	assert.NotContains(t, prefillMatches, decodeKey,
		"a decode pod key in the table must never surface in a prefill lookup")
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
	r, _, _ := newHybridCacheLoadTestRouter(t, openGateClient(), pd.HybridCacheLoadConfig{Factor: 0.5})
	enableDecodePrefixAffinity(t)
	ctx := hybridRequest(t, "rejected", 4000, "")
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := r.Route(ctx, decodeCreditPodList())
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	assert.Empty(t, queuedPrefixJobs(r), "a rejected request must not credit any pod")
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

// The updater applies both pods of one job to the shared table in a single
// AddPrefixPods pass, and each pod is published to peers as its own update
// carrying every block once.
func TestDecodePrefixAffinity_UpdaterAppliesBothPodsInOnePass(t *testing.T) {
	table := prefixcacheindexer.NewPrefixHashTable()
	table.EnableSync()
	r := &pdRouter{
		prefixCacheIndexer: table,
		prefixUpdateCh:     make(chan prefixUpdateJob, 8),
	}
	r.startPrefixUpdater()
	t.Cleanup(func() { close(r.prefixUpdateCh) })
	text := []byte(hybridTestMessage)
	hashes := table.GetPrefixHashes(text)
	r.enqueuePrefixUpdate(prefixUpdateJob{prefixHashes: hashes, model: "m", pod: "ns/p", decodePod: "ns/d"})

	ready := map[string]struct{}{"ns/p": {}, "ns/d": {}}
	require.Eventually(t, func() bool {
		m := table.MatchPrefixHashes(hashes, "m", ready)
		return m["ns/p"] > 0 && m["ns/d"] > 0
	}, 2*time.Second, 5*time.Millisecond)

	updates := table.DrainUpdates()
	require.Len(t, updates, 2, "one update per credited pod")
	assert.Equal(t, "ns/d", updates[0].Pod)
	assert.Equal(t, "ns/p", updates[1].Pod)
	for _, u := range updates {
		assert.Equal(t, hashes, u.Hashes, "pod %s carries each block once, in chain order", u.Pod)
	}
}
