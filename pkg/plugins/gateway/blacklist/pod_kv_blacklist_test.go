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

func TestKVCacheSweepSharedPod(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	src := fakePods{"adapter": {pod}, "base": {pod}}
	now := time.Now()
	until := now.Add(time.Minute)
	adapter, base := .96, .80
	read := func(_ *v1.Pod, model string) (float64, time.Time) {
		if model == "adapter" {
			return adapter, until
		}
		return base, until.Add(time.Minute)
	}

	b.sweepKVCache(src, read)
	require.True(t, b.IsBlacklisted(pod))
	assert.Equal(t, until, failureStateFor(t, &b, pod).kvExcludedUntil,
		"the healthy model cannot extend or lift the other model's exclusion")
	base = .85
	b.sweepKVCache(src, read)
	assert.Equal(t, until.Add(time.Minute), failureStateFor(t, &b, pod).kvExcludedUntil,
		"the 85% reading must keep the exclusion alive after the 96% reading expires")
	base = .91
	b.sweepKVCache(src, read)
	assert.Equal(t, until.Add(time.Minute), failureStateFor(t, &b, pod).kvExcludedUntil)
	adapter, base = .80, .80
	b.sweepKVCache(src, read)
	assert.True(t, b.Allow(pod))

	// The high reading expired between collecting and applying the samples.
	b.recordKVUsage(kvSample{pod: pod, usage: .96, highUntil: now, until: until})
	assert.True(t, b.Allow(pod), "a fresh 85% reading cannot start a new exclusion")

	until = now.Add(-time.Second)
	adapter, base = .97, 1.1
	b.sweepKVCache(src, read)
	assert.True(t, b.Allow(pod), "stale and invalid samples must not exclude a pod")
}

type kvSnapshot struct {
	fakePods
	current *v1.Pod
}

func (s kvSnapshot) GetPod(_, _ string) (*v1.Pod, error) { return s.current, nil }

func TestKVCacheSweepPodReplacement(t *testing.T) {
	old := blacklistTestPodWithUID("1", "old")
	next := blacklistTestPodWithUID("1", "new")
	until := time.Now().Add(time.Minute)
	for _, usage := range []float64{.10, .85, .95} {
		var b PodBlacklist
		b.SetRequestFailureThreshold(1)
		src := kvSnapshot{fakePods{"model": {old}}, next}
		b.LookupPod = src.GetPod
		b.sweepKVCache(src, func(*v1.Pod, string) (float64, time.Time) {
			require.True(t, b.RecordResponse(next, http.StatusServiceUnavailable))
			return usage, until
		})
		require.False(t, b.Allow(next), "old UID with usage %v erased the replacement's 503 block", usage)
	}

	var b PodBlacklist
	b.SetLoadExcluded(old, true)
	src := kvSnapshot{fakePods{"model": {next}}, next}
	b.LookupPod = src.GetPod
	b.sweepKVCache(src, func(*v1.Pod, string) (float64, time.Time) { return .95, until })
	require.Contains(t, b.BlacklistReason(next), "KV")
	require.True(t, b.Allow(old))
}

func TestKVCacheSweepPreservesSnapshot(t *testing.T) {
	var b PodBlacklist
	dead, ready := blacklistTestPod("1"), blacklistTestPod("2")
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

func TestFilterIgnoringKV(t *testing.T) {
	var b PodBlacklist
	hot, dead, healthy := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	b.RecordKVUsage(hot, .95, time.Now().Add(time.Minute))
	failDead(&b, dead, podProbeFailureIterations)
	pods := []*v1.Pod{hot, dead, healthy}
	assert.Equal(t, []*v1.Pod{healthy}, b.FilterBlacklisted(pods))
	assert.Equal(t, []*v1.Pod{hot, healthy}, b.FilterIgnoringKV(pods))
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
