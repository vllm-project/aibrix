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
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/metrics"
)

// Return the number of new blocks across n responses.
func failTimes(b *PodBlacklist, pod *v1.Pod, status, n int) (blocks int) {
	for i := 0; i < n; i++ {
		if b.RecordResponse(pod, status) {
			blocks++
		}
	}
	return blocks
}

// Advance past the request deadline without sleeping.
func endRequestBlock(t *testing.T, b *PodBlacklist, pod *v1.Pod) *podFailureState {
	t.Helper()
	state := failureStateFor(t, b, pod)
	state.mu.Lock()
	state.request.blockedUntil = time.Now().Add(-time.Second)
	state.mu.Unlock()
	return state
}

func TestIsPodFailureStatus(t *testing.T) {
	failing := []int{502, 503, 504}
	for _, code := range failing {
		assert.True(t, IsPodFailureStatus(code), "%d says the pod, or what is in front of it, could not serve the request", code)
	}
	// Clients can trigger 500s, and 429s may reflect load shared across replicas.
	passing := []int{100, 200, 204, 206, 301, 304, 400, 401, 403, 404, 408, 409, 413, 422, 429, 499, 500, 501, 505, 507, 511, 599}
	for _, code := range passing {
		assert.False(t, IsPodFailureStatus(code), "%d does not count against the pod", code)
	}
}

func TestRecordResponse_BlocksAfterThresholdConsecutiveFailures(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod, other := blacklistTestPod("1"), blacklistTestPod("2")
	pods := []*v1.Pod{pod, other}

	assert.Zero(t, failTimes(&b, pod, http.StatusServiceUnavailable, 4))
	assert.True(t, b.Allow(pod), "one failure short of the threshold")
	assert.Equal(t, pods, b.FilterBlacklisted(pods))

	assert.True(t, b.RecordResponse(pod, http.StatusBadGateway), "the fifth failure in a row blocks it")
	assert.False(t, b.Allow(pod))
	assert.True(t, b.IsBlacklisted(pod))
	assert.True(t, b.Allow(other), "only the pod that failed is excluded")
	assert.Equal(t, []*v1.Pod{other}, b.FilterBlacklisted(pods))
	assert.EqualValues(t, 1, b.excluded.Load())
	assert.Contains(t, b.BlacklistReason(pod), "5 upstream failures in a row, last status 502")
	assert.Contains(t, b.BlacklistReason(pod), "request trip #1")

	state := failureStateFor(t, &b, pod)
	assert.InDelta(t, podBlacklistBaseDuration.Seconds(), time.Until(state.request.blockedUntil).Seconds(), 2,
		"the first block lasts the base backoff")
	assert.False(t, b.IsQuarantined(pod), "a pod that answers is not quarantined: the cache keeps scraping it")
	assert.False(t, state.probe.open(time.Now()), "the request source does not touch the probe breaker")
}

func TestRecordResponse_AnyAttributableStatusCountsTowardsTheSameStreak(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(4)
	pod := blacklistTestPod("1")
	for _, code := range []int{502, 503, 504} {
		assert.False(t, b.RecordResponse(pod, code))
	}
	assert.True(t, b.RecordResponse(pod, 503))
	assert.False(t, b.Allow(pod))
}

func TestRecordResponse_AnyOtherResponseStartsTheStreakOver(t *testing.T) {
	for _, reset := range []int{200, 204, 400, 404, 429, 500, 501} {
		var b PodBlacklist
		b.SetRequestFailureThreshold(3)
		pod := blacklistTestPod("1")
		for round := 0; round < 10; round++ {
			assert.Zero(t, failTimes(&b, pod, 503, 2), "status %d between failures", reset)
			assert.False(t, b.RecordResponse(pod, reset))
		}
		assert.True(t, b.Allow(pod), "failures that never reach the threshold in a row do not block (reset by %d)", reset)
		assert.Zero(t, b.excluded.Load())
	}
}

func TestRecordResponse_NonAttributableStatusesNeverBlock(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := blacklistTestPod("1")
	for i := 0; i < 100; i++ {
		for _, code := range []int{400, 404, 408, 413, 422, 429, 500, 501} {
			assert.False(t, b.RecordResponse(pod, code))
		}
	}
	assert.True(t, b.Allow(pod))
	assert.Zero(t, b.tracked.Load(), "no failure, no entry")
}

// An untracked fleet skips the key lookup on success.
func TestRecordResponse_SuccessCreatesNoEntryAndAllocatesNothing(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2")}
	for i := 0; i < 50; i++ {
		for _, pod := range pods {
			b.RecordResponse(pod, 200)
		}
	}
	assert.Zero(t, b.tracked.Load())
	assert.Equal(t, pods, b.FilterBlacklisted(pods))
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		b.RecordResponse(pods[0], 200)
		_ = b.FilterBlacklisted(pods)
	}))

	// An unrelated entry forces a lookup but should leave the successful pod untracked.
	b.RecordProbeResult(pods[0], ProbeDegraded, "x")
	for i := 0; i < 50; i++ {
		b.RecordResponse(pods[1], 200)
		b.RecordResponse(pods[0], 200)
	}
	assert.EqualValues(t, 1, b.tracked.Load())
	assert.LessOrEqual(t, testing.AllocsPerRun(100, func() { b.RecordResponse(pods[0], 200) }), 1.0)
}

func TestRecordResponse_FailuresWhileBlockedDoNotStack(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 3))
	state := failureStateFor(t, &b, pod)
	until := state.request.blockedUntil

	// In-flight failures belong to the same incident.
	assert.Zero(t, failTimes(&b, pod, 503, 50))

	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, 1, state.request.trips, "in-flight failures do not escalate the backoff")
	assert.Equal(t, until, state.request.blockedUntil, "or extend the block")
	assert.Zero(t, state.request.failures)
}

// In-flight successes precede probation and cannot shorten it.
func TestRecordResponse_SuccessesWhileBlockedDoNotCountTowardsRecovery(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(2)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 2))
	for i := 0; i < 5*podRequestRecoverySuccesses; i++ {
		b.RecordResponse(pod, 200)
	}
	state := failureStateFor(t, &b, pod)
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, 1, state.request.trips)
	assert.Zero(t, state.request.successes)
}

func TestRecordResponse_BlockEndsOnItsDeadlineAndPodIsOnProbation(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 5))
	require.False(t, b.Allow(pod))

	endRequestBlock(t, &b, pod)
	assert.True(t, b.Allow(pod), "no probe request: the pod is routable again when the block ends")
	assert.False(t, b.IsBlacklisted(pod))
	assert.Empty(t, b.BlacklistReason(pod))

	// One failure during probation triggers the next backoff.
	assert.True(t, b.RecordResponse(pod, 503))
	assert.False(t, b.Allow(pod))
	state := failureStateFor(t, &b, pod)
	assert.Equal(t, 2, state.request.trips)
	assert.InDelta(t, (2 * podBlacklistBaseDuration).Seconds(), time.Until(state.request.blockedUntil).Seconds(), 2)
	assert.Contains(t, b.BlacklistReason(pod), "request trip #2")
}

func TestRecordResponse_RecreatedPodIsNotBlockedByTheOldPod(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	require.Equal(t, 1, failTimes(&b, oldPod, 503, 5))

	newPod := blacklistTestPodWithUID("1", "uid-new")
	assert.True(t, b.Allow(newPod))
	assert.Empty(t, b.BlacklistReason(newPod))
	assert.Zero(t, failTimes(&b, newPod, 503, 4))
	assert.True(t, b.RecordResponse(newPod, 503), "the fifth failure of the new pod blocks it")
	assert.Contains(t, b.BlacklistReason(newPod), "request trip #1")
}

func TestRecordResponse_RecreatedPodIsNotOnTheOldPodsProbation(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	require.Equal(t, 1, failTimes(&b, oldPod, 503, 5))
	endRequestBlock(t, &b, oldPod)

	newPod := blacklistTestPodWithUID("1", "uid-new")
	assert.False(t, b.RecordResponse(newPod, 503), "one failure does not block a pod that was never blocked")
	assert.True(t, b.Allow(newPod))
}

func TestRecordResponse_BackoffDoublesAndIsCapped(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := blacklistTestPod("1")
	want := []time.Duration{1 * time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, d := range want {
		require.True(t, b.RecordResponse(pod, 503), "trip %d", i+1)
		state := failureStateFor(t, &b, pod)
		state.mu.RLock()
		assert.InDelta(t, d.Seconds(), time.Until(state.request.blockedUntil).Seconds(), 2, "trip %d", i+1)
		state.mu.RUnlock()
		endRequestBlock(t, &b, pod)
	}
}

func TestRecordResponse_ResponsesInARowEndTheProbation(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 3))
	endRequestBlock(t, &b, pod)

	for i := 0; i < podRequestRecoverySuccesses-1; i++ {
		b.RecordResponse(pod, 200)
	}
	assert.True(t, b.RecordResponse(pod, 503), "still on probation one short of the recovery count")

	// The latest failure resets the recovery streak.
	endRequestBlock(t, &b, pod)
	for i := 0; i < podRequestRecoverySuccesses; i++ {
		b.RecordResponse(pod, 200)
	}
	state := failureStateFor(t, &b, pod)
	state.mu.RLock()
	assert.Zero(t, state.request.trips, "a recovered pod is not punished for its earlier blocks")
	state.mu.RUnlock()

	assert.Zero(t, failTimes(&b, pod, 503, 2), "off probation it takes the full threshold again")
	assert.True(t, b.RecordResponse(pod, 503))
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, 1, state.request.trips)
	assert.InDelta(t, podBlacklistBaseDuration.Seconds(), time.Until(state.request.blockedUntil).Seconds(), 2,
		"and the backoff starts over")
}

// Health checks can pass while inference fails.
func TestRecordResponse_HealthyProbeSweepsDoNotLiftTheBlockOrResetTheBackoff(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(2)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 2))

	for i := 0; i < 5*podProbeRecoveryIterations; i++ {
		b.RecordProbeResult(pod, ProbeHealthy, "")
	}
	assert.False(t, b.Allow(pod), "probes that pass do not lift a block requests put on the pod")

	endRequestBlock(t, &b, pod)
	b.RecordProbeResult(pod, ProbeHealthy, "") // Reset probe backoff.
	assert.True(t, b.RecordResponse(pod, 503))
	assert.Equal(t, 2, failureStateFor(t, &b, pod).request.trips, "but not the request backoff")
}

func TestRecordResponse_IsIndependentOfTheProbeBreaker(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(2)
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	state := failureStateFor(t, &b, pod)
	require.False(t, b.Allow(pod))
	tripsBefore := state.probe.trips

	assert.Zero(t, failTimes(&b, pod, 503, 20), "responses to a pod already excluded by another source are ignored")
	state.mu.RLock()
	assert.Zero(t, state.request.trips)
	assert.Zero(t, state.request.failures)
	state.mu.RUnlock()

	lapseBlock(t, &b, pod)
	require.True(t, b.Allow(pod))
	assert.Equal(t, 1, failTimes(&b, pod, 503, 2))
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, tripsBefore, state.probe.trips, "the probe backoff is not escalated by requests")
	assert.Equal(t, 1, state.request.trips)
}

func TestRecordResponse_NonPositiveThresholdTurnsTheSourceOff(t *testing.T) {
	// The setter accepts negative thresholds and treats them as disabled.
	for _, threshold := range []int{0, -1} {
		t.Run(fmt.Sprintf("threshold=%d", threshold), func(t *testing.T) {
			var b PodBlacklist
			b.SetRequestFailureThreshold(threshold)
			pod := blacklistTestPod("1")
			assert.Zero(t, failTimes(&b, pod, 503, 100))
			assert.True(t, b.Allow(pod))
			assert.Zero(t, b.tracked.Load(), "off means off: no entry either")

			tripBreaker(&b, pod)
			assert.False(t, b.Allow(pod))
		})
	}
}

func TestRecordResponse_DisabledAndNilAreNoOps(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := blacklistTestPod("1")

	assert.False(t, b.RecordResponse(nil, 503))

	prev := Enabled
	Enabled = false
	defer func() { Enabled = prev }()
	assert.False(t, b.RecordResponse(pod, 503))
	assert.Zero(t, b.tracked.Load())
	Enabled = true
	assert.True(t, b.RecordResponse(pod, 503), "and it works once the switch is on")
}

func TestRecordResponse_IgnoredPodsAreNeverRecorded(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	for _, kind := range ignoredPodKinds {
		pod := kind.pod("1")
		assert.False(t, b.RecordResponse(pod, 503), kind.name)
		assert.True(t, b.Allow(pod), kind.name)
	}
	assert.Zero(t, b.tracked.Load(), "an ignored pod gets no entry")

	control := blacklistTestPod("control")
	assert.True(t, b.RecordResponse(control, 503), "a plain pod, same threshold, is blocked")
}

// In split inference, the decode pod receives the upstream status.
func TestRecordResponse_PDRolePodsAreRecorded(t *testing.T) {
	for _, kind := range pdRolePodKinds {
		var b PodBlacklist
		b.SetRequestFailureThreshold(2)
		pod := kind.pod("1")
		assert.False(t, b.RecordResponse(pod, 503), "%s: one failure is under the threshold", kind.name)
		assert.True(t, b.RecordResponse(pod, 503), "%s: the second blocks it", kind.name)
		assert.False(t, b.Allow(pod), kind.name)
	}
}

func TestRecordResponse_EntryIsKeptAliveByTheBlockAndPrunedAfterwards(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := blacklistTestPod("1")
	require.True(t, b.RecordResponse(pod, 503))
	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	state.lastUpdated = time.Now().Add(-2 * podBlacklistEntryTTL) // The block still runs.
	state.mu.Unlock()

	b.sweepStale(time.Now())
	assert.EqualValues(t, 1, b.tracked.Load(), "a running block is never pruned however quiet the pod is")
	assert.False(t, b.Allow(pod))

	// Expiry clears the count before cleanup removes the entry.
	endRequestBlock(t, &b, pod)
	b.sweepStale(time.Now())
	assert.Zero(t, b.excluded.Load(), "an ended block stops keeping requests off the fast path")
	assert.EqualValues(t, 1, b.tracked.Load(), "the entry carries the probation, so it stays for the TTL")

	b.sweepStale(time.Now().Add(podBlacklistEntryTTL + time.Minute))
	assert.Zero(t, b.tracked.Load())
}

func TestRecordResponse_EndedBlockStopsCountingOnTheNextResponse(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := blacklistTestPod("1")
	require.True(t, b.RecordResponse(pod, 503))
	require.EqualValues(t, 1, b.excluded.Load())

	endRequestBlock(t, &b, pod)
	assert.EqualValues(t, 1, b.excluded.Load(), "counted until something closes it: it can only over-count")
	b.RecordResponse(pod, 200)
	assert.Zero(t, b.excluded.Load())
}

func TestRecordResponse_ExcludedCountAndGaugeTrackRequestBlocks(t *testing.T) {
	captured := captureMetrics(t)
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := modelPod("1")
	require.True(t, b.RecordResponse(pod, 503))

	assert.EqualValues(t, 1, b.countExcludedNow(time.Now()))
	b.publishExcludedPods()
	got, ok := captured.last(metrics.GatewayPodBlacklistExcludedPods)
	require.True(t, ok)
	assert.Equal(t, 1.0, got)
}

func TestRecordResponse_CountsTheExclusionOnceByReason(t *testing.T) {
	captured := captureMetrics(t)
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := modelPod("1")

	failTimes(&b, pod, 503, 40) // Only the first failure opens a block.
	assert.Equal(t, 1, captured.count(metrics.GatewayPodBlacklistExclusionsTotal, map[string]string{"reason": excludeRequestFailures}))
	assert.Zero(t, captured.count(metrics.GatewayPodBlacklistExclusionsTotal, map[string]string{"reason": excludeProbeDead}))

	endRequestBlock(t, &b, pod)
	b.RecordResponse(pod, 503) // Probation has a separate exclusion reason.
	assert.Equal(t, 1, captured.count(metrics.GatewayPodBlacklistExclusionsTotal, map[string]string{"reason": excludeRequestFailures}),
		"first blocks are counted apart, so the threshold can be tuned on them alone")
	assert.Equal(t, 1, captured.count(metrics.GatewayPodBlacklistExclusionsTotal, map[string]string{"reason": excludeRequestFailuresProbation}))
}

func TestRecordResponse_CountsFailuresByStatusAndOutcome(t *testing.T) {
	captured := captureMetrics(t)
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := modelPod("1")

	b.RecordResponse(pod, 502)
	b.RecordResponse(pod, 503)
	b.RecordResponse(pod, 503) // Threshold reached.
	b.RecordResponse(pod, 504) // Already in flight.
	b.RecordResponse(pod, 200)
	b.RecordResponse(pod, 500)
	b.RecordResponse(pod, 429)

	failures := func(status, outcome string) int {
		return captured.count(metrics.GatewayPodBlacklistRequestFailuresTotal,
			map[string]string{"status": status, "outcome": outcome, "model": "test-model"})
	}
	assert.Equal(t, 1, failures("502", failureCounted))
	assert.Equal(t, 2, failures("503", failureCounted))
	assert.Equal(t, 1, failures("504", failureIgnored))
	assert.Zero(t, failures("504", failureCounted))
	assert.Zero(t, captured.count(metrics.GatewayPodBlacklistRequestFailuresTotal, map[string]string{"status": "500"}),
		"a status that does not count is not emitted")
	assert.Equal(t, 4, captured.count(metrics.GatewayPodBlacklistRequestFailuresTotal, nil), "and neither is a success")
}

func TestRecordResponse_ConcurrentFailuresMakeOneBlock(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod := blacklistTestPod("1")

	var wg sync.WaitGroup
	var mu sync.Mutex
	blocks := 0
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if b.RecordResponse(pod, 503) {
					mu.Lock()
					blocks++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, blocks)
	assert.Equal(t, 1, failureStateFor(t, &b, pod).request.trips)
	assert.False(t, b.Allow(pod))
	assert.EqualValues(t, 1, b.excluded.Load())
}

// Check the counter against stored entries after concurrent writes and cleanup.
func TestRecordResponse_RaceWithReadersAndTheSweep(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(2)
	pods := make([]*v1.Pod, 8)
	for i := range pods {
		pods[i] = blacklistTestPod(string(rune('a' + i)))
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				pod := pods[(g+i)%len(pods)]
				switch i % 4 {
				case 0, 1:
					b.RecordResponse(pod, 503)
				case 2:
					b.RecordResponse(pod, 200)
				default:
					_ = b.FilterBlacklisted(pods)
					_ = b.BlacklistReason(pod)
				}
				if i%50 == 0 {
					b.sweepStale(time.Now())
				}
			}
		}(g)
	}
	wg.Wait()

	var counted int64
	b.pods.Range(func(_, v any) bool {
		state := v.(*podFailureState)
		state.mu.RLock()
		if state.blocksLocked(time.Now()) {
			counted++
		}
		state.mu.RUnlock()
		return true
	})
	assert.Equal(t, counted, b.excluded.Load(), "excluded matches a recount of the entries")
}

func TestRecordResponse_IsOffUnlessTheThresholdIsSet(t *testing.T) {
	assert.Zero(t, defaultRequestFailureThreshold, "the shipped default leaves the source off")
	if _, set := os.LookupEnv(EnvPodBlacklistRequestFailureThreshold); set {
		t.Skipf("%s is set in this environment", EnvPodBlacklistRequestFailureThreshold)
	}

	var b PodBlacklist // Use the process default.
	pod := blacklistTestPod("1")
	assert.Zero(t, failTimes(&b, pod, 503, 1000))
	assert.True(t, b.Allow(pod))
	assert.Zero(t, b.tracked.Load(), "off means no entry either")
}

func TestRecordResponse_ThresholdIsPerBlacklist(t *testing.T) {
	var low, high PodBlacklist
	low.SetRequestFailureThreshold(1)
	high.SetRequestFailureThreshold(1000)
	pod := blacklistTestPod("1")

	assert.True(t, low.RecordResponse(pod, 503))
	assert.False(t, high.RecordResponse(pod, 503))
	assert.True(t, high.Allow(pod))
	assert.Zero(t, requestFailureThreshold, "the process-wide value is untouched")
}

func TestRecordResponse_APauseBetweenFailuresStartsTheCountOver(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod := blacklistTestPod("1")

	require.Zero(t, failTimes(&b, pod, 503, 4))
	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	state.request.lastFailure = time.Now().Add(-2 * requestFailureStreakGap)
	state.mu.Unlock()

	assert.False(t, b.RecordResponse(pod, 503), "the fifth failure, but the fourth was too long ago")
	state.mu.RLock()
	assert.Equal(t, 1, state.request.failures, "it is the first of a new streak")
	state.mu.RUnlock()
	assert.True(t, b.Allow(pod))

	// The gap applies between adjacent failures, regardless of total streak duration.
	for i := 0; i < 3; i++ {
		state.mu.Lock()
		state.request.lastFailure = time.Now().Add(-requestFailureStreakGap / 2)
		state.mu.Unlock()
		assert.False(t, b.RecordResponse(pod, 503))
	}
	state.mu.Lock()
	state.request.lastFailure = time.Now().Add(-requestFailureStreakGap / 2)
	state.mu.Unlock()
	assert.True(t, b.RecordResponse(pod, 503), "five in a row, none further than the gap from the one before")
}

func TestRecordResponse_StreakGapFollowsTheConfiguredValue(t *testing.T) {
	configured := requestFailureStreakGap
	requestFailureStreakGap = 10 * time.Second
	t.Cleanup(func() { requestFailureStreakGap = configured })

	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod := blacklistTestPod("1")

	require.Zero(t, failTimes(&b, pod, 503, 4))
	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	// Only the configured gap has elapsed.
	state.request.lastFailure = time.Now().Add(-15 * time.Second)
	state.mu.Unlock()

	assert.False(t, b.RecordResponse(pod, 503), "the fifth failure, but the fourth was past the gap")
	state.mu.RLock()
	assert.Equal(t, 1, state.request.failures, "it is the first of a new streak")
	state.mu.RUnlock()
	assert.True(t, b.Allow(pod))
}

// Request streaks and probation expire independently of load updates.
func TestRecordResponse_LoadSweepsDoNotKeepStaleRequestStateAlive(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(5)
	pod := blacklistTestPod("1")
	require.Zero(t, failTimes(&b, pod, 503, 4))
	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	state.request.lastFailure = time.Now().Add(-time.Hour)
	state.mu.Unlock()

	b.SetLoadExcluded(pod, false)
	state.mu.RLock()
	assert.WithinDuration(t, time.Now(), state.lastUpdated, time.Minute, "the sweep touched the entry")
	state.mu.RUnlock()
	assert.False(t, b.RecordResponse(pod, 503), "one failure after an hour is not the fifth of a streak")

	// Repeat with expired probation.
	var c PodBlacklist
	c.SetRequestFailureThreshold(3)
	require.Equal(t, 1, failTimes(&c, pod, 503, 3))
	endRequestBlock(t, &c, pod)
	cState := failureStateFor(t, &c, pod)
	cState.mu.Lock()
	cState.request.blockedUntil = time.Now().Add(-requestTripDecay - time.Minute)
	cState.mu.Unlock()

	c.SetLoadExcluded(pod, false)
	assert.False(t, c.RecordResponse(pod, 503), "off probation: it takes the full threshold again")
	cState.mu.RLock()
	defer cState.mu.RUnlock()
	assert.Zero(t, cState.request.trips)
	assert.Equal(t, 1, cState.request.failures)
}

// Low traffic can delay recovery by consecutive successes.
func TestRecordResponse_TripCountDecaysAfterTheBlockEnds(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(3)
	pod := blacklistTestPod("1")
	require.Equal(t, 1, failTimes(&b, pod, 503, 3))
	endRequestBlock(t, &b, pod)

	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	state.request.blockedUntil = time.Now().Add(-requestTripDecay / 2)
	state.mu.Unlock()
	assert.True(t, b.RecordResponse(pod, 503), "inside the decay window it is still on probation")
	state.mu.RLock()
	assert.Equal(t, 2, state.request.trips)
	state.mu.RUnlock()

	endRequestBlock(t, &b, pod)
	state.mu.Lock()
	state.request.blockedUntil = time.Now().Add(-requestTripDecay - time.Minute)
	state.mu.Unlock()
	assert.False(t, b.RecordResponse(pod, 503), "past it the pod is off probation: one failure is not enough")
	state.mu.RLock()
	assert.Zero(t, state.request.trips)
	assert.Equal(t, 1, state.request.failures)
	state.mu.RUnlock()

	// An expired probation also resets on success.
	require.Zero(t, failTimes(&b, pod, 503, 1))
	state.mu.Lock()
	state.request.trips, state.request.successes = 3, 4
	state.request.blockedUntil = time.Now().Add(-requestTripDecay - time.Minute)
	state.mu.Unlock()
	b.RecordResponse(pod, 200)
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Zero(t, state.request.trips)
	assert.Zero(t, state.request.successes)
}

func TestRecordResponse_EntryIsKeptForTheTTLAfterTheBlockEnds(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	pod := blacklistTestPod("1")
	require.True(t, b.RecordResponse(pod, 503))
	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	state.lastUpdated = time.Now().Add(-2 * podBlacklistEntryTTL)
	state.request.blockedUntil = time.Now().Add(-podBlacklistEntryTTL / 2)
	state.mu.Unlock()

	b.sweepStale(time.Now())
	assert.EqualValues(t, 1, b.tracked.Load(), "half a TTL after the block ended")
	b.sweepStale(time.Now().Add(podBlacklistEntryTTL))
	assert.Zero(t, b.tracked.Load(), "a TTL after it ended")
}

// One tracked pod forces a key lookup for successes on other pods.
func BenchmarkRecordResponse_SuccessWithOnePodTracked(b *testing.B) {
	var bl PodBlacklist
	bl.SetRequestFailureThreshold(5)
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2")}
	bl.RecordProbeResult(pods[1], ProbeDegraded, "x")
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			bl.RecordResponse(pods[0], 200)
		}
	})
}
