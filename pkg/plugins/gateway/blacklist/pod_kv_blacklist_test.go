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

package blacklist

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
)

func TestKVCacheExclusion(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	pod.UID = "first"
	until := time.Now().Add(time.Minute)
	b.RecordKVUsage(pod, .90, until)
	require.Zero(t, b.tracked.Load(), "a healthy sample should not allocate an entry")
	b.RecordKVUsage(pod, .90001, until)
	b.RecordKVUsage(pod, .98, until)
	require.True(t, b.IsBlacklisted(pod))
	require.False(t, b.IsQuarantined(pod))
	require.Contains(t, b.BlacklistReason(pod), "KV")
	require.EqualValues(t, 1, b.excluded.Load())
	require.Empty(t, b.FilterBlacklisted([]*v1.Pod{pod}))
	b.RecordKVUsage(pod, .80, until)
	require.True(t, b.Allow(pod))
	require.False(t, b.HasExcluded())

	b.SetLoadExcluded(pod, true)
	b.RecordKVUsage(pod, .96, until)
	b.SetLoadExcluded(pod, false)
	require.False(t, b.Allow(pod), "the queue sweep must not lift the KV exclusion")
	b.SetLoadExcluded(pod, true)
	b.RecordKVUsage(pod, .75, until)
	require.False(t, b.Allow(pod), "KV recovery must not clear the queue exclusion")
	b.SetLoadExcluded(pod, false)
	require.True(t, b.Allow(pod))

	b.RecordKVUsage(pod, .98, until)
	next := pod.DeepCopy()
	next.UID = "second"
	require.True(t, b.Allow(next))
	b.SetLoadExcluded(next, true)
	b.SetLoadExcluded(next, false)
	require.True(t, b.Allow(next))
}

func TestKVCacheRepeatedSampleSkipsWrite(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	until := time.Now().Add(time.Minute)
	b.RecordKVUsage(pod, .95, until)
	state := failureStateFor(t, &b, pod)
	// A repeated sample must finish even while routing holds a read lock.
	state.mu.RLock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.RecordKVUsage(pod, .95, until)
		b.RecordKVUsage(pod, .85, until)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("a repeated sample waited for the write lock")
	}
	state.mu.RUnlock()
	<-done
	b.RecordKVUsage(pod, .85, until.Add(time.Minute))
	require.Equal(t, until.Add(time.Minute), state.kvExcludedUntil)
	b.RecordKVUsage(pod, .80, until.Add(time.Minute))
	require.True(t, b.Allow(pod), "recovery still applies at the same expiry")
}

func TestKVCacheExclusionExpires(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	now := time.Now()
	b.RecordKVUsage(pod, 1, now.Add(time.Minute))
	require.EqualValues(t, 1, b.countExcludedNow(now))
	later := now.Add(2 * time.Minute)
	require.Zero(t, b.countExcludedNow(later), "a stale sample cannot block even before pruning")
	b.sweepStale(later)
	require.False(t, b.HasExcluded())
	require.True(t, b.Allow(pod))

	before := Enabled
	t.Cleanup(func() { Enabled = before })
	Enabled = false
	b.RecordKVUsage(pod, 1, later)
	Enabled = true
	require.True(t, b.Allow(pod))
}

func TestKVCacheSweepReadsOnlyBaseModel(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	pod.Annotations = map[string]string{constants.ModelLabelName: "base"}
	src := fakePods{"adapter": {pod}, "base": {pod}}
	until := time.Now().Add(time.Minute)
	var reads []string
	sweep := func(value float64, expiry time.Time) {
		reads = nil
		b.sweepKVCache(src, func(_ *v1.Pod, model string) (float64, time.Time) {
			reads = append(reads, model)
			return value, expiry
		})
		require.Equal(t, []string{"base"}, reads)
	}

	sweep(.95, time.Now().Add(-time.Second))
	sweep(1.1, until)
	require.True(t, b.Allow(pod), "stale and invalid samples must not exclude a pod")
	sweep(.95, until)
	require.True(t, b.IsBlacklisted(pod))
	sweep(.80, until)
	require.True(t, b.Allow(pod))
}

func TestKVCacheSweepPreservesSnapshot(t *testing.T) {
	var b PodBlacklist
	dead, ready := blacklistTestPod("1"), blacklistTestPod("2")
	dead.Labels = map[string]string{constants.ModelLabelName: "model"}
	ready.Labels = map[string]string{constants.ModelLabelName: "model"}
	failDead(&b, dead, podProbeFailureIterations)
	src := fakePods{"model": {dead, ready}}
	b.sweepKVCache(src, func(p *v1.Pod, _ string) (float64, time.Time) {
		require.Same(t, ready, p, "quarantined pods have frozen metrics")
		return .95, time.Now().Add(time.Minute)
	})
	require.True(t, b.IsBlacklisted(ready))
	b.sweepLoadOutliers(src, loadTable{}.depth, nil)
	assert.Same(t, dead, src["model"][0], "filters must leave the shared snapshot untouched")
	assert.True(t, b.IsBlacklisted(ready), "the load sweep cannot lift a KV exclusion")
}

// A pod hovering around one value must not move in and out of routing.
func TestKVCacheExclusionHysteresis(t *testing.T) {
	logs := captureKlog(t)
	var b PodBlacklist
	pod := blacklistTestPod("1")
	until := time.Now().Add(time.Minute)
	b.RecordKVUsage(pod, .88, until)
	require.True(t, b.Allow(pod), "below the exclusion threshold")

	b.RecordKVUsage(pod, .91, until)
	for _, usage := range []float64{.899, .901, .85, .801} {
		b.RecordKVUsage(pod, usage, until.Add(time.Minute))
		require.False(t, b.Allow(pod), "usage %v", usage)
	}
	assert.Equal(t, until.Add(time.Minute), failureStateFor(t, &b, pod).kvExcludedUntil,
		"a fresh sample in the band keeps the exclusion alive")
	b.RecordKVUsage(pod, .80, until)
	require.True(t, b.Allow(pod))

	out := logs()
	assert.Contains(t, out, "GPU KV cache usage 0.910 is above 0.90")
	assert.NotContains(t, out, "0.901 is above", "a pod that is already excluded is not logged again")
	assert.Equal(t, 1, strings.Count(out, "pod un-blacklisted: GPU KV cache usage is back to normal"))
}

func TestKVCacheRecoveryLogsSayWhenThePodIsStillExcluded(t *testing.T) {
	logs := captureKlog(t)
	var b PodBlacklist
	pod := blacklistTestPod("1")
	until := time.Now().Add(time.Minute)

	b.SetLoadExcluded(pod, true)
	b.RecordKVUsage(pod, .95, until)
	b.RecordKVUsage(pod, .5, until)
	assert.Contains(t, logs(), "pod GPU KV cache usage is back to normal; still blacklisted for another reason")
	b.SetLoadExcluded(pod, false)

	failDead(&b, pod, podProbeFailureIterations)
	b.RecordKVUsage(pod, .95, until)
	for i := 0; i < podProbeRecoveryIterations; i++ {
		b.RecordProbeResult(pod, ProbeHealthy, "")
	}
	assert.Contains(t, logs(), "background probes found pod healthy; still blacklisted for another reason")
}

// A pod whose samples stop must not keep requests on the per-pod path until the prune.
func TestKVCacheSweepExpiresStaleExclusions(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	b.RecordKVUsage(pod, .95, time.Now().Add(time.Minute))
	b.sweepKVCache(fakePods{}, nil)
	require.True(t, b.HasExcluded(), "a live exclusion stays")

	failureStateFor(t, &b, pod).kvExcludedUntil = time.Now().Add(-time.Second)
	b.sweepKVCache(fakePods{}, nil)
	require.False(t, b.HasExcluded())
}

func TestFilterWithKVFallback(t *testing.T) {
	var b PodBlacklist
	hot, dead, healthy := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	b.RecordKVUsage(hot, .95, time.Now().Add(time.Minute))
	failDead(&b, dead, podProbeFailureIterations)
	pods := []*v1.Pod{hot, dead, healthy}
	assert.Equal(t, []*v1.Pod{healthy}, b.FilterBlacklisted(pods))
	kept, fallback := b.FilterWithKVFallback(pods)
	assert.Equal(t, []*v1.Pod{healthy}, kept)
	assert.Equal(t, []*v1.Pod{hot, healthy}, fallback)
	assert.Equal(t, []*v1.Pod{hot, dead, healthy}, pods)

	// The two results already have a gap when they diverge. Appending to
	// either must not overwrite the other or the shared input.
	last := blacklistTestPod("4")
	pods = []*v1.Pod{dead, healthy, hot, last}
	kept, fallback = b.FilterWithKVFallback(pods)
	assert.Equal(t, []*v1.Pod{healthy, last}, kept)
	assert.Equal(t, []*v1.Pod{healthy, hot, last}, fallback)
	assert.Equal(t, []*v1.Pod{dead, healthy, hot, last}, pods)
}

// A pod under KV pressure can still be routed to (over the cap), so its failures must count.
func TestKVCacheExclusionDoesNotHideRequestFailures(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(2)
	pod := blacklistTestPod("1")
	b.RecordKVUsage(pod, .95, time.Now().Add(time.Minute))
	require.False(t, b.RecordResponse(pod, http.StatusServiceUnavailable))
	require.True(t, b.RecordResponse(pod, http.StatusServiceUnavailable))
}

type kvPodSource struct {
	fakePods
	current *v1.Pod
}

func (s kvPodSource) GetPod(_, _ string) (*v1.Pod, error) { return s.current, nil }

func TestKVCacheDelayedSampleCannotReplaceCurrentBreaker(t *testing.T) {
	var b PodBlacklist
	old := blacklistTestPodWithUID("1", "old")
	old.Labels = map[string]string{constants.ModelLabelName: "base"}
	next := old.DeepCopy()
	next.UID = "new"
	src := kvPodSource{fakePods{"base": {old}}, next}
	high := func(*v1.Pod, string) (float64, time.Time) { return .95, time.Now().Add(time.Minute) }

	b.SetLoadExcluded(old, true)
	src.fakePods["base"][0] = next
	b.sweepKVCache(src, high)
	require.False(t, b.Allow(next), "the live replacement can start a new KV exclusion")
	b.SetLoadExcluded(next, true)
	src.fakePods["base"][0] = old
	b.sweepKVCache(src, high)
	require.True(t, b.Allow(old))
	b.RecordKVUsage(next, .5, time.Now().Add(time.Minute))
	require.False(t, b.Allow(next), "a delayed old sample must not erase the load exclusion")
}
