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
	require.Len(t, jobs, 2, "admitted request must credit prefill and decode pods")
	var prefillJob, decodeJob *prefixUpdateJob
	for i := range jobs {
		if jobs[i].forDecode {
			decodeJob = &jobs[i]
		} else {
			prefillJob = &jobs[i]
		}
	}
	require.NotNil(t, prefillJob, "prefill credit missing")
	require.NotNil(t, decodeJob, "decode credit missing")
	assert.Equal(t, burstPodKey(ctx.RespHeaders[HeaderPrefillTargetPod]), prefillJob.pod)
	assert.Equal(t, decodePickKey(t, addr), decodeJob.pod,
		"the decode credit must name the decode pod the request was routed to")
	assert.Equal(t, prefillJob.prefixHashes, decodeJob.prefixHashes,
		"both pods are credited with the same prefix blocks")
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

	// Apply the queued credits the way startPrefixUpdater would.
	for _, job := range queuedPrefixJobs(r) {
		if job.forDecode {
			decodeTable.AddPrefix(job.prefixHashes, job.model, job.pod)
		} else {
			prefillTable.AddPrefix(job.prefixHashes, job.model, job.pod)
		}
	}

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
	assert.False(t, jobs[0].forDecode)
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
