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
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// Tests exercise the enabled path unless they explicitly disable it.
func TestMain(m *testing.M) {
	Enabled = true
	m.Run()
}

func blacklistTestPod(name string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{constants.ModelLabelName: "test-model"}},
		Status: v1.PodStatus{
			PodIP:      "10.0.0." + name,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

// The engine label determines whether probes check model identity.
func blacklistTestEnginePod(name, engine string) *v1.Pod {
	pod := blacklistTestPod(name)
	pod.Labels = map[string]string{constants.ModelLabelEngine: engine}
	return pod
}

func alwaysUnhealthy(string) bool { return false }
func alwaysHealthy(string) bool   { return true }

// Degraded probes trigger ordinary backoff without quarantine.
func tripBreaker(b *PodBlacklist, pod *v1.Pod) {
	for i := 0; i < podProbeFailureIterations; i++ {
		b.RecordProbeResult(pod, ProbeDegraded, "GET /v1/models did not list the model")
	}
}

func failureStateFor(t *testing.T, b *PodBlacklist, pod *v1.Pod) *podFailureState {
	t.Helper()
	v, ok := b.pods.Load(podID(pod))
	if !ok {
		t.Fatalf("no failure state tracked for pod %s", pod.Name)
	}
	return v.(*podFailureState)
}

// Expire the probe block without sleeping.
func lapseBlock(t *testing.T, b *PodBlacklist, pod *v1.Pod) *podFailureState {
	t.Helper()
	state := failureStateFor(t, b, pod)
	state.mu.Lock()
	state.probe.openUntil = time.Now().Add(-time.Second)
	state.mu.Unlock()
	return state
}

func TestPodBlacklist_DisabledIsNoOp(t *testing.T) {
	prev := Enabled
	Enabled = false
	t.Cleanup(func() { Enabled = prev })

	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	pod := blacklistTestPod("1")
	other := blacklistTestPod("2")
	pods := []*v1.Pod{pod, other}

	assert.False(t, b.IsBlacklisted(pod))
	assert.True(t, b.Allow(pod))
	assert.Equal(t, pods, b.FilterBlacklisted(pods))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = b.FilterBlacklisted(pods) }))

	assert.False(t, b.SetLoadExcluded(pod, true))
	assert.False(t, b.IsBlacklisted(pod))

	b.OnPodFlakyReAdd(pod)
	assert.False(t, b.IsBlacklisted(pod))

	for i := 0; i < podProbeFailureIterations; i++ {
		assert.False(t, b.RecordProbeResult(pod, ProbeDead, "GET /health failed"))
	}
	assert.False(t, b.IsQuarantined(pod))
	assert.False(t, b.IsBlacklisted(pod))
	assert.Zero(t, b.tracked.Load(), "disabled paths must not create entries")

	stop := make(chan struct{})
	close(stop)
	assert.NotPanics(t, func() {
		b.StartSweep(stop)
		b.StartLoadOutlierSweep(nil, nil, nil, stop)
		b.StartProbeSweep(nil, stop)
	})
}

func TestEnvPodBlacklistEnabled_DefaultsOff(t *testing.T) {
	t.Setenv(EnvPodBlacklistEnabled, "")
	assert.False(t, utils.LoadEnvBool(EnvPodBlacklistEnabled, false))

	t.Setenv(EnvPodBlacklistEnabled, "false")
	assert.False(t, utils.LoadEnvBool(EnvPodBlacklistEnabled, false))

	t.Setenv(EnvPodBlacklistEnabled, "0")
	assert.False(t, utils.LoadEnvBool(EnvPodBlacklistEnabled, false))

	t.Setenv(EnvPodBlacklistEnabled, "true")
	assert.True(t, utils.LoadEnvBool(EnvPodBlacklistEnabled, false))

	t.Setenv(EnvPodBlacklistEnabled, "1")
	assert.True(t, utils.LoadEnvBool(EnvPodBlacklistEnabled, false))
}

func TestPodBlacklist_OnlyTrippedPodIsBlacklisted(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	tripped := blacklistTestPod("1")
	other := blacklistTestPod("2")

	tripBreaker(&b, tripped)

	assert.True(t, b.IsBlacklisted(tripped))
	assert.False(t, b.IsBlacklisted(other))
}

func TestPodBlacklist_BlacklistReason(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	tripped := blacklistTestPod("1")
	loadExcluded := blacklistTestPod("2")
	both := blacklistTestPod("3")
	untouched := blacklistTestPod("4")

	assert.Equal(t, "", b.BlacklistReason(untouched), "a pod with no state at all has no reason")

	tripBreaker(&b, tripped)
	reason := b.BlacklistReason(tripped)
	assert.Contains(t, reason, "background probe failed")
	assert.NotContains(t, reason, "load outlier")

	b.SetLoadExcluded(loadExcluded, true)
	assert.Equal(t, "load outlier: running+waiting request count is a statistical outlier among its replicas", b.BlacklistReason(loadExcluded))

	tripBreaker(&b, both)
	b.SetLoadExcluded(both, true)
	combined := b.BlacklistReason(both)
	assert.Contains(t, combined, "load outlier")
	assert.Contains(t, combined, "background probe failed")

	names := b.BlacklistReasons([]*v1.Pod{tripped, loadExcluded, untouched})
	if assert.Len(t, names, 2) {
		assert.Contains(t, names[0], "1: ")
		assert.Contains(t, names[1], "2: load outlier")
	}
}

func TestActiveExclusionsExpireIndependently(t *testing.T) {
	now := time.Now()
	state := &podFailureState{
		counted: exclusionLoad,
		probe:   probeState{openUntil: now},
		request: requestFailureState{blockedUntil: now.Add(time.Second)},
	}
	assert.Equal(t, exclusionLoad|exclusionProbe|exclusionRequest, state.activeExclusionsLocked(now.Add(-time.Second)))
	assert.Equal(t, exclusionLoad|exclusionRequest, state.activeExclusionsLocked(now))
	assert.Equal(t, exclusionLoad, state.activeExclusionsLocked(now.Add(time.Second)))
}

func TestProbeLoggingReleasesPodLock(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	state := b.entry(pod, true)
	captureKlog(t)
	written := false
	klog.SetOutput(writerFunc(func(line []byte) (int, error) {
		if bytes.Contains(line, []byte("background probe")) {
			written = true
			if state.mu.TryRLock() {
				state.mu.RUnlock()
			} else {
				t.Error("probe log emitted under the pod write lock")
			}
		}
		return len(line), nil
	}))
	failDead(&b, pod, podProbeFailureIterations)
	assert.True(t, written)
}

func TestPodBlacklist_FilterBlacklisted(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	tripped := blacklistTestPod("1")
	other := blacklistTestPod("2")

	tripBreaker(&b, tripped)

	filtered := b.FilterBlacklisted([]*v1.Pod{tripped, other})
	assert.Equal(t, []*v1.Pod{other}, filtered)
}

// A replacement can take the same key while cleanup waits for the old entry lock.
func TestPodBlacklist_SweepStaleNeverDeletesAReplacementEntry(t *testing.T) {
	var b PodBlacklist
	key := podID(blacklistTestPod("1"))
	stale := &podFailureState{} // Past the TTL.
	b.pods.Store(key, stale)
	b.tracked.Add(1)

	stale.mu.Lock() // Block cleanup on this entry.
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		b.sweepStale(time.Now())
	}()
	time.Sleep(100 * time.Millisecond) // Let cleanup reach the lock.
	fresh := &podFailureState{lastUpdated: time.Now()}
	b.pods.Store(key, fresh)
	stale.mu.Unlock()
	<-swept

	got, ok := b.pods.Load(key)
	require.True(t, ok, "the replacement entry must survive the sweep")
	assert.Same(t, fresh, got)
	assert.Equal(t, int64(1), b.tracked.Load())
}

// Concurrent creation and cleanup must keep the tracked count exact.
func TestPodBlacklist_TrackedStaysExactWhileSweepRacesWithWriters(t *testing.T) {
	var b PodBlacklist
	pods := make([]*v1.Pod, 8)
	for i := range pods {
		pods[i] = blacklistTestPod(strconv.Itoa(i + 1))
	}
	everythingIsStale := time.Now().Add(2 * podBlacklistEntryTTL)

	var writers sync.WaitGroup
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			for i := 0; i < 500; i++ {
				b.SetLoadExcluded(pods[(w+i)%len(pods)], i%2 == 0)
			}
		}(w)
	}
	stop := make(chan struct{})
	sweeper := make(chan struct{})
	go func() {
		defer close(sweeper)
		for {
			select {
			case <-stop:
				return
			default:
				b.sweepStale(everythingIsStale)
			}
		}
	}()
	writers.Wait()
	close(stop)
	<-sweeper

	var stored int64
	b.pods.Range(func(_, _ any) bool { stored++; return true })
	assert.Equal(t, stored, b.tracked.Load())
}

func TestPodBlacklist_FilterBlacklisted_NothingTrackedAllocatesNothing(t *testing.T) {
	var b PodBlacklist
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}

	assert.Equal(t, pods, b.FilterBlacklisted(pods))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = b.FilterBlacklisted(pods) }))
}

func TestPodBlacklist_TrackedCountsEntriesThroughCreationAndPruning(t *testing.T) {
	var b PodBlacklist
	pod1, pod2 := blacklistTestPod("1"), blacklistTestPod("2")

	b.RecordProbeResult(pod1, ProbeDegraded, "x")
	b.RecordProbeResult(pod1, ProbeDegraded, "x")
	b.SetLoadExcluded(pod2, true)
	b.SetLoadExcluded(pod2, false)
	b.SetLoadExcluded(blacklistTestPod("3"), false) // No entry to clear.
	assert.Equal(t, int64(2), b.tracked.Load())
	assert.Equal(t, []*v1.Pod{pod2}, b.FilterBlacklisted([]*v1.Pod{pod2}), "a tracked pod goes through Allow, not the fast path")

	b.sweepStale(time.Now())
	assert.Equal(t, int64(2), b.tracked.Load(), "fresh entries are not pruned")

	b.sweepStale(time.Now().Add(2 * podBlacklistEntryTTL))
	assert.Zero(t, b.tracked.Load())
	pods := []*v1.Pod{pod1, pod2}
	assert.Equal(t, pods, b.FilterBlacklisted(pods))
}

// Recount the stored entries, including expired blocks awaiting a sweep.
func recountExcluded(b *PodBlacklist) int64 {
	var n int64
	b.pods.Range(func(_, v any) bool {
		state := v.(*podFailureState)
		state.mu.RLock()
		if state.counted != 0 {
			n++
		}
		state.mu.RUnlock()
		return true
	})
	return n
}

// An undercount could let routing skip an active exclusion.
func TestPodBlacklist_ExcludedCountFollowsEveryTransition(t *testing.T) {
	var b PodBlacklist
	loaded, probed, flapped := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	check := func(want int64, when string) {
		t.Helper()
		assert.Equal(t, want, b.excluded.Load(), when)
		assert.Equal(t, recountExcluded(&b), b.excluded.Load(), when+" (against a recount)")
	}
	check(0, "nothing tracked")

	b.RecordProbeResult(probed, ProbeDegraded, "x")
	check(0, "an entry that excludes nothing is not counted")

	b.SetLoadExcluded(loaded, true)
	check(1, "load-excluded")
	b.SetLoadExcluded(loaded, true)
	check(1, "flagging again counts nothing more")

	tripBreaker(&b, probed)
	check(2, "breaker opened by the sweep")
	b.OnPodFlakyReAdd(flapped)
	check(3, "flaky re-add")

	b.SetLoadExcluded(loaded, false)
	check(2, "load exclusion cleared")

	lapseBlock(t, &b, probed)
	check(2, "a block that has ended stays counted until a deadline check")
	b.SetLoadExcluded(probed, true)
	b.SetLoadExcluded(probed, false)
	assert.True(t, b.Allow(probed), "the probe deadline has passed")
	check(2, "load updates leave the expired probe counted until the next sweep")
	b.RecordProbeResult(probed, ProbeHealthy, "")
	check(1, "a healthy sweep closes a lapsed breaker")

	for i := 0; i < podProbeRecoveryIterations; i++ {
		b.RecordProbeResult(flapped, ProbeHealthy, "")
	}
	check(0, "healthy sweeps lift a running block")

	b.SetLoadExcluded(loaded, true)
	tripBreaker(&b, probed)
	check(2, "excluded again")
	b.sweepStale(time.Now().Add(2 * podBlacklistEntryTTL))
	check(0, "pruned entries are taken off")
	assert.Zero(t, b.tracked.Load())
}

// A late writer must not restore the count for a deleted entry.
func TestPodBlacklist_ExcludedCountIgnoresAWriterHoldingADeletedEntry(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	b.SetLoadExcluded(pod, true)
	orphan := failureStateFor(t, &b, pod)
	require.Equal(t, int64(1), b.excluded.Load())

	b.sweepStale(time.Now().Add(2 * podBlacklistEntryTTL))
	require.Zero(t, b.excluded.Load())

	orphan.mu.Lock()
	b.setLoadExcludedLocked(orphan, true)
	orphan.mu.Unlock()

	assert.Zero(t, b.excluded.Load(), "a deleted entry is never counted again")
	assert.Zero(t, recountExcluded(&b))
}

func TestPodBlacklist_ExcludedCountStaysExactWhileSweepRacesWithWriters(t *testing.T) {
	var b PodBlacklist
	pods := make([]*v1.Pod, 8)
	for i := range pods {
		pods[i] = blacklistTestPod(strconv.Itoa(i + 1))
	}
	everythingIsStale := time.Now().Add(2 * podBlacklistEntryTTL)

	var writers sync.WaitGroup
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			for i := 0; i < 400; i++ {
				pod := pods[(w+i)%len(pods)]
				switch i % 5 {
				case 0:
					b.SetLoadExcluded(pod, true)
				case 1:
					b.SetLoadExcluded(pod, false)
				case 2:
					b.OnPodFlakyReAdd(pod)
				case 3:
					b.RecordProbeResult(pod, ProbeDead, "x")
				default:
					b.RecordProbeResult(pod, ProbeHealthy, "")
				}
			}
		}(w)
	}
	stop := make(chan struct{})
	sweeper := make(chan struct{})
	go func() {
		defer close(sweeper)
		for {
			select {
			case <-stop:
				return
			default:
				b.sweepStale(everythingIsStale)
			}
		}
	}()
	writers.Wait()
	close(stop)
	<-sweeper

	assert.Equal(t, recountExcluded(&b), b.excluded.Load())
}

// One failed probe creates an entry without excluding the pod.
func TestPodBlacklist_FilterBlacklisted_AClosedEntryKeepsTheFastPath(t *testing.T) {
	var b PodBlacklist
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}
	b.RecordProbeResult(pods[0], ProbeDegraded, "x")
	require.Equal(t, int64(1), b.tracked.Load())

	assert.Equal(t, pods, b.FilterBlacklisted(pods))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = b.FilterBlacklisted(pods) }))
}

func TestPodBlacklist_FilterBlacklisted_AllocatesOnlyToDropAPod(t *testing.T) {
	var b PodBlacklist
	excluded := blacklistTestPod("x")
	b.SetLoadExcluded(excluded, true)
	healthy := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}
	// Register keys as the cache does so race builds measure filtering alone.
	for _, pod := range append([]*v1.Pod{excluded}, healthy...) {
		utils.RegisterPodKey(pod.Namespace, pod.Name)
		t.Cleanup(func() { utils.UnregisterPodKey(pod.Namespace, pod.Name) })
	}

	assert.Equal(t, healthy, b.FilterBlacklisted(healthy))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = b.FilterBlacklisted(healthy) }))

	mixed := []*v1.Pod{healthy[0], excluded, healthy[1], healthy[2]}
	assert.Equal(t, healthy, b.FilterBlacklisted(mixed), "order is kept")
	assert.Equal(t, []*v1.Pod{healthy[0], healthy[1]}, b.FilterBlacklisted([]*v1.Pod{healthy[0], healthy[1], excluded}))
	assert.Equal(t, []*v1.Pod{healthy[0], healthy[1]}, b.FilterBlacklisted([]*v1.Pod{excluded, healthy[0], healthy[1]}))
	assert.Empty(t, b.FilterBlacklisted([]*v1.Pod{excluded}))
	assert.EqualValues(t, 1, testing.AllocsPerRun(100, func() { _ = b.FilterBlacklisted(mixed) }))
}

// Repeated routing reads must not extend the entry lifetime.
func TestPodBlacklist_Allow_DoesNotKeepAnEntryFromAgingOut(t *testing.T) {
	var b PodBlacklist
	inspected, untouched := blacklistTestPod("inspected"), blacklistTestPod("untouched")
	b.RecordProbeResult(inspected, ProbeDegraded, "x")
	b.RecordProbeResult(untouched, ProbeDegraded, "x")
	for _, pod := range []*v1.Pod{inspected, untouched} {
		state := failureStateFor(t, &b, pod)
		state.mu.Lock()
		state.lastUpdated = time.Now().Add(-podBlacklistEntryTTL + 5*time.Minute)
		state.mu.Unlock()
	}

	assert.True(t, b.Allow(inspected))
	b.sweepStale(time.Now().Add(10 * time.Minute))

	_, inspectedKept := b.pods.Load(podID(inspected))
	_, untouchedKept := b.pods.Load(podID(untouched))
	assert.False(t, untouchedKept)
	assert.False(t, inspectedKept, "looking at an entry does not keep it")
	assert.Zero(t, b.tracked.Load())
}

func TestPodBlacklist_Allow_ReadersDoNotBlockEachOther(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	b.RecordProbeResult(pod, ProbeDegraded, "x")
	state := failureStateFor(t, &b, pod)

	state.mu.RLock() // Simulate a concurrent reader.
	defer state.mu.RUnlock()
	done := make(chan bool, 1)
	go func() { done <- b.Allow(pod) }()

	select {
	case allowed := <-done:
		assert.True(t, allowed)
	case <-time.After(2 * time.Second):
		t.Fatal("Allow waited for another reader of the same entry")
	}
}

func TestPodBlacklist_SetLoadExcluded(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	other := blacklistTestPod("2")

	assert.False(t, b.IsBlacklisted(pod))
	assert.True(t, b.Allow(pod))

	b.SetLoadExcluded(pod, true)
	assert.True(t, b.IsBlacklisted(pod), "pod flagged as a load outlier should be blacklisted")
	assert.False(t, b.Allow(pod), "a load-excluded pod should not be admitted into routing")
	assert.False(t, b.IsBlacklisted(other), "an unrelated pod must be unaffected")

	filtered := b.FilterBlacklisted([]*v1.Pod{pod, other})
	assert.Equal(t, []*v1.Pod{other}, filtered)

	b.SetLoadExcluded(pod, false)
	assert.False(t, b.IsBlacklisted(pod), "pod should be un-blacklisted once its load converges back to normal")
	assert.True(t, b.Allow(pod))
}

func TestPodBlacklist_LoadExcludedIndependentOfTheBreaker(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	pod := blacklistTestPod("1")

	tripBreaker(&b, pod)
	assert.True(t, b.IsBlacklisted(pod))

	b.SetLoadExcluded(pod, true)
	assert.True(t, b.IsBlacklisted(pod))

	// Clearing one exclusion leaves the other active.
	b.SetLoadExcluded(pod, false)
	assert.True(t, b.IsBlacklisted(pod), "pod should remain blacklisted while its breaker is still open")
}

func TestEngineListsModels(t *testing.T) {
	for engine, want := range map[string]bool{
		"vllm":      true,
		"VLLM":      true,
		"sglang":    true,
		"":          false,
		"xdit":      false,
		"vllm-omni": false,
	} {
		assert.Equal(t, want, engineListsModels(engine), "engine %q", engine)
	}
}

func TestPodBlacklist_BackoffDurationDoublesAndCaps(t *testing.T) {
	assert.Equal(t, podBlacklistBaseDuration, backoffDuration(1))
	assert.Equal(t, 2*podBlacklistBaseDuration, backoffDuration(2))
	assert.Equal(t, 4*podBlacklistBaseDuration, backoffDuration(3))
	assert.Equal(t, podBlacklistMaxDuration, backoffDuration(100), "backoff must cap at podBlacklistMaxDuration")
}

func TestPodBlacklist_BlockLapsesWithoutAProbeRequest(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	require.False(t, b.Allow(pod))

	state := lapseBlock(t, &b, pod)

	assert.True(t, b.Allow(pod), "a pod whose block has ended is a candidate again")
	assert.False(t, b.IsBlacklisted(pod))
	assert.Empty(t, b.BlacklistReason(pod))
	assert.Equal(t, []*v1.Pod{pod}, b.FilterBlacklisted([]*v1.Pod{pod}))
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.Equal(t, 1, state.probe.trips, "Allow neither reads nor changes the trip count")
}

// One healthy sweep resets backoff only after the deadline.
func TestPodBlacklist_ASingleHealthySweepRestartsTheBackoffOnlyOnceTheBlockHasEnded(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	state := failureStateFor(t, &b, pod)

	b.RecordProbeResult(pod, ProbeHealthy, "")
	assert.True(t, b.IsBlacklisted(pod), "one healthy probe must not lift a running block")
	state.mu.Lock()
	assert.Equal(t, 1, state.probe.trips)
	state.mu.Unlock()

	lapseBlock(t, &b, pod)
	b.RecordProbeResult(pod, ProbeHealthy, "")

	state.mu.Lock()
	defer state.mu.Unlock()
	assert.False(t, state.probe.open(time.Now()))
	assert.Equal(t, 0, state.probe.trips, "a pod that probes healthy after its block is not punished for the earlier one")
}

func TestPodBlacklist_HealthySweepsInARowLiftARunningBlock(t *testing.T) {
	t.Run("a quarantine ends and the cache sees it", func(t *testing.T) {
		var b PodBlacklist
		pod := blacklistTestPod("1")
		for i := 0; i < podProbeFailureIterations; i++ {
			b.RecordProbeResult(pod, ProbeDead, "GET /health failed")
		}
		require.True(t, b.IsQuarantined(pod))
		require.False(t, b.Allow(pod))

		for i := 0; i < podProbeRecoveryIterations-1; i++ {
			b.RecordProbeResult(pod, ProbeHealthy, "")
			assert.True(t, b.IsQuarantined(pod), "still quarantined after %d healthy sweeps", i+1)
		}
		b.RecordProbeResult(pod, ProbeHealthy, "")

		assert.False(t, b.IsQuarantined(pod), "the cache scrapes the pod again")
		assert.False(t, b.IsBlacklisted(pod))
		assert.True(t, b.Allow(pod))
		state := failureStateFor(t, &b, pod)
		state.mu.Lock()
		defer state.mu.Unlock()
		assert.False(t, state.probe.open(time.Now()))
		assert.Zero(t, state.probe.trips, "a recovered pod is not punished for its earlier block")
		assert.True(t, state.probe.quarantinedUntil.IsZero())
	})

	t.Run("a degraded backoff ends too", func(t *testing.T) {
		var b PodBlacklist
		pod := blacklistTestPod("1")
		tripBreaker(&b, pod)
		require.True(t, b.IsBlacklisted(pod))

		for i := 0; i < podProbeRecoveryIterations; i++ {
			b.RecordProbeResult(pod, ProbeHealthy, "")
		}

		assert.False(t, b.IsBlacklisted(pod))
		assert.True(t, b.Allow(pod))
	})

	t.Run("a failing sweep in between starts the count over", func(t *testing.T) {
		var b PodBlacklist
		pod := blacklistTestPod("1")
		for i := 0; i < podProbeFailureIterations; i++ {
			b.RecordProbeResult(pod, ProbeDead, "GET /health failed")
		}

		for i := 0; i < podProbeRecoveryIterations-1; i++ {
			b.RecordProbeResult(pod, ProbeHealthy, "")
		}
		b.RecordProbeResult(pod, ProbeDead, "GET /health failed")
		b.RecordProbeResult(pod, ProbeHealthy, "")

		assert.True(t, b.IsQuarantined(pod), "a flapping pod does not leave on one healthy sweep after a failing one")
	})

	t.Run("a load exclusion is not a sweep block", func(t *testing.T) {
		var b PodBlacklist
		pod := blacklistTestPod("1")
		b.SetLoadExcluded(pod, true)

		for i := 0; i < 2*podProbeRecoveryIterations; i++ {
			b.RecordProbeResult(pod, ProbeHealthy, "")
		}

		assert.True(t, b.IsBlacklisted(pod), "only the next load sweep lifts a load exclusion")
	})
}

func TestPodBlacklist_DegradedSweepsAfterTheBlockEscalateTheBackoff(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	state := lapseBlock(t, &b, pod)

	for i := 0; i < podProbeFailureIterations-1; i++ {
		assert.False(t, b.RecordProbeResult(pod, ProbeDegraded, "x"))
		assert.True(t, b.Allow(pod), "a lapsed pod stays routable while the sweeps build their count (i=%d)", i)
	}
	require.True(t, b.RecordProbeResult(pod, ProbeDegraded, "x"))

	assert.False(t, b.Allow(pod))
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.Equal(t, 2, state.probe.trips)
	assert.WithinDuration(t, time.Now().Add(backoffDuration(2)), state.probe.openUntil, 2*time.Second)
}

func TestOnPodFlakyReAdd_ProactivelyOpensBreakerAndRecovers(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	pod := blacklistTestPod("1")

	assert.True(t, b.Allow(pod), "pod has no entry yet and should be routable")

	b.OnPodFlakyReAdd(pod)
	assert.False(t, b.Allow(pod), "pod should be proactively excluded right after a flaky re-add")
	assert.True(t, b.IsBlacklisted(pod))

	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	assert.True(t, state.probe.open(time.Now()))
	assert.Equal(t, 0, state.probe.trips, "a proactive flaky-re-add open must not count as a trip")
	openUntil := state.probe.openUntil
	state.mu.Unlock()
	assert.WithinDuration(t, time.Now().Add(flakyReAddOpenDuration), openUntil, time.Second)

	lapseBlock(t, &b, pod)

	assert.True(t, b.Allow(pod), "the pod is a candidate again once the window elapses")
	assert.False(t, b.IsBlacklisted(pod))
}

func TestOnPodFlakyReAdd_AfterALapsedBlockIsAFreshExclusion(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	state := lapseBlock(t, &b, pod)

	b.OnPodFlakyReAdd(pod)

	assert.False(t, b.Allow(pod))
	assert.Contains(t, b.BlacklistReason(pod), "flaky delete/re-add")
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.Equal(t, 1, state.probe.trips, "a flap leaves the trip count alone")
	assert.WithinDuration(t, time.Now().Add(flakyReAddOpenDuration), state.probe.openUntil, time.Second)
}

func TestOnPodFlakyReAdd_DoesNotShortenExistingExclusion(t *testing.T) {
	b := PodBlacklist{HealthCheck: alwaysUnhealthy}
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod) // The probe block outlasts the re-add hold.

	state := failureStateFor(t, &b, pod)
	state.mu.Lock()
	longOpenUntil := state.probe.openUntil
	state.mu.Unlock()

	b.OnPodFlakyReAdd(pod)

	state.mu.Lock()
	afterOpenUntil := state.probe.openUntil
	afterTripCount := state.probe.trips
	state.mu.Unlock()
	assert.Equal(t, longOpenUntil, afterOpenUntil, "a shorter proactive window must not shorten an existing, longer exclusion")
	assert.Equal(t, 1, afterTripCount, "an already-tripped pod's trip count must be untouched by a flaky-re-add signal")
}

func blacklistTestPodWithUID(name, uid string) *v1.Pod {
	pod := blacklistTestPod(name)
	pod.UID = k8stypes.UID(uid)
	return pod
}

func TestPodBlacklist_NoUIDFallsBackToNamespaceAndName(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("1")
	b.SetLoadExcluded(pod, true)
	assert.False(t, b.Allow(pod.DeepCopy()))
	other := pod.DeepCopy()
	other.Namespace = "other"
	assert.True(t, b.Allow(other))
	assert.True(t, b.Allow(blacklistTestPodWithUID("1", "uid-new")))
}

func TestPodBlacklist_RecreatedPodDoesNotInheritTheBlock(t *testing.T) {
	var b PodBlacklist
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	failDead(&b, oldPod, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(oldPod))

	newPod := blacklistTestPodWithUID("1", "uid-new")
	assert.True(t, b.Allow(newPod))
	assert.False(t, b.IsBlacklisted(newPod))
	assert.False(t, b.IsQuarantined(newPod), "the cache must scrape the new pod")
	assert.Empty(t, b.BlacklistReason(newPod))
	assert.Equal(t, []*v1.Pod{newPod}, b.FilterBlacklisted([]*v1.Pod{newPod}))
	assert.False(t, b.Allow(oldPod), "the old pod is still blocked")
}

func TestRecordProbeResult_RecreatedPodStartsTheCountsOver(t *testing.T) {
	var b PodBlacklist
	failDead(&b, blacklistTestPodWithUID("1", "uid-old"), podProbeFailureIterations-1)

	newPod := blacklistTestPodWithUID("1", "uid-new")
	assert.False(t, b.RecordProbeResult(newPod, ProbeDead, probeFailure), "one dead sweep of the new pod is not enough")
	assert.False(t, b.IsQuarantined(newPod))
}

func TestRecordProbeResult_RecreatedPodStartsTheBackoffOver(t *testing.T) {
	var b PodBlacklist
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	tripBreaker(&b, oldPod)
	lapseBlock(t, &b, oldPod)

	newPod := blacklistTestPodWithUID("1", "uid-new")
	tripBreaker(&b, newPod)

	state := failureStateFor(t, &b, newPod)
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, 1, state.probe.trips)
}

func TestPodBlacklist_LateEventsCannotResetReplacement(t *testing.T) {
	var b PodBlacklist
	b.SetRequestFailureThreshold(1)
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	newPod := blacklistTestPodWithUID("1", "uid-new")
	require.True(t, b.RecordResponse(newPod, 503))
	b.RecordResponse(oldPod, 200)
	require.False(t, b.Allow(newPod))
	b.RecordResponse(oldPod, 503)
	assert.Contains(t, b.BlacklistReason(newPod), "request trip #1")
	assert.Equal(t, int64(2), b.excluded.Load())
	assert.Equal(t, recountExcluded(&b), b.excluded.Load())
}

func TestRecordProbeResult_LateProbePreservesReplacementLoad(t *testing.T) {
	var b PodBlacklist
	oldPod := blacklistTestPodWithUID("1", "uid-old")
	newPod := blacklistTestPodWithUID("1", "uid-new")
	require.True(t, b.SetLoadExcluded(newPod, true))
	b.RecordProbeResult(oldPod, ProbeHealthy, "")
	assert.False(t, b.Allow(newPod))
	assert.Equal(t, int64(1), b.tracked.Load())
	assert.Equal(t, int64(1), b.excluded.Load())
}

func TestPodBlacklist_RecreatedPodIsExcludedForItsOwnReason(t *testing.T) {
	for name, write := range map[string]func(*PodBlacklist, *v1.Pod){
		"load outlier": func(b *PodBlacklist, pod *v1.Pod) { b.SetLoadExcluded(pod, true) },
		"flaky re-add": func(b *PodBlacklist, pod *v1.Pod) { b.OnPodFlakyReAdd(pod) },
	} {
		t.Run(name, func(t *testing.T) {
			var b PodBlacklist
			failDead(&b, blacklistTestPodWithUID("1", "uid-old"), podProbeFailureIterations)
			newPod := blacklistTestPodWithUID("1", "uid-new")

			write(&b, newPod)

			assert.True(t, b.IsBlacklisted(newPod))
			assert.False(t, b.IsQuarantined(newPod))
			assert.NotContains(t, b.BlacklistReason(newPod), "dead")
			assert.Equal(t, int64(2), b.excluded.Load(), "each UID counts until the sweep retires the old one")
		})
	}
}

// A watch reconnect can deliver the same UID again.
func TestOnPodFlakyReAdd_SameUIDKeepsTheQuarantine(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPodWithUID("1", "uid-a")
	failDead(&b, pod, podProbeFailureIterations)

	b.OnPodFlakyReAdd(blacklistTestPodWithUID("1", "uid-a"))

	assert.True(t, b.IsQuarantined(pod))
	assert.Contains(t, b.BlacklistReason(pod), "dead")
}

func TestPodBlacklist_SweepStale_RemovesOnlyOldEntries(t *testing.T) {
	var b PodBlacklist
	stalePod := blacklistTestPod("stale")
	freshPod := blacklistTestPod("fresh")

	b.RecordProbeResult(stalePod, ProbeDegraded, "x")
	b.RecordProbeResult(freshPod, ProbeDegraded, "x")

	staleState := failureStateFor(t, &b, stalePod)
	staleState.mu.Lock()
	staleState.lastUpdated = time.Now().Add(-podBlacklistEntryTTL - time.Minute)
	staleState.mu.Unlock()

	b.sweepStale(time.Now())

	_, staleStillPresent := b.pods.Load(podID(stalePod))
	_, freshStillPresent := b.pods.Load(podID(freshPod))
	assert.False(t, staleStillPresent, "an entry untouched for longer than podBlacklistEntryTTL should be pruned")
	assert.True(t, freshStillPresent, "a recently touched entry should survive the sweep")
}

// Check exact deadlines and retain them for probation and cleanup.
func TestPodFailureState_BlockingImpliesCounting(t *testing.T) {
	now := time.Now()
	deadlines := []time.Time{{}, now.Add(-time.Second), now, now.Add(time.Minute)}
	for _, probe := range deadlines {
		for _, request := range deadlines {
			for _, load := range []bool{false, true} {
				var b PodBlacklist
				state := &podFailureState{
					probe:   probeState{openUntil: probe},
					request: requestFailureState{blockedUntil: request},
				}
				want := load || probe.After(now) || request.After(now)
				b.setLoadExcludedLocked(state, load)
				b.syncCountLocked(state, now)
				assert.Equal(t, want, state.blocksLocked(now))
				assert.Equal(t, want, b.HasExcluded())
				b.syncCountLocked(state, now.Add(time.Minute))
				assert.Equal(t, load, b.HasExcluded())
				assert.Equal(t, probe, state.probe.openUntil)
				assert.Equal(t, request, state.request.blockedUntil)
			}
		}
	}
}

// Cleanup must retire expired counts even when a pod stops receiving probes.
func TestPodBlacklist_SweepStale_StopsCountingABlockThatHasEnded(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("gone")
	tripBreaker(&b, pod)
	require.True(t, b.IsBlacklisted(pod))
	require.Equal(t, int64(1), b.excluded.Load())

	state := lapseBlock(t, &b, pod)
	assert.True(t, b.Allow(pod), "a block that has ended admits the pod")
	assert.Equal(t, int64(1), b.excluded.Load(), "but nothing has written the entry, so it is still counted")

	b.sweepStale(time.Now())

	assert.Equal(t, int64(0), b.excluded.Load(), "the prune closes the block and takes it off the count")
	assert.True(t, b.Allow(pod))
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.False(t, state.probe.open(time.Now()))
	assert.Equal(t, 1, state.probe.trips, "closing the block keeps the trip count")
}

func TestPodBlacklist_SweepStale_KeepsCountingWhatStillExcludes(t *testing.T) {
	var b PodBlacklist
	blocked, loaded := blacklistTestPod("blocked"), blacklistTestPod("loaded")
	tripBreaker(&b, blocked)
	require.True(t, b.SetLoadExcluded(loaded, true))
	require.Equal(t, int64(2), b.excluded.Load())

	b.sweepStale(time.Now())

	assert.Equal(t, int64(2), b.excluded.Load())
	assert.True(t, b.IsBlacklisted(blocked), "a block that is still running stays")
	assert.True(t, b.IsBlacklisted(loaded), "a load exclusion is the load sweep's to lift")
	assert.False(t, b.Allow(blocked))
	assert.False(t, b.Allow(loaded))
}

func TestPodBlacklist_HasExcluded(t *testing.T) {
	var b PodBlacklist
	pod := blacklistTestPod("p1")

	assert.False(t, b.HasExcluded(), "empty blacklist has no exclusions")

	b.RecordProbeResult(pod, ProbeDegraded, "503")
	assert.False(t, b.HasExcluded(), "tracked entry that does not exclude must stay on the fast path")

	tripBreaker(&b, pod)
	assert.True(t, b.HasExcluded())

	prev := Enabled
	Enabled = false
	assert.False(t, b.HasExcluded(), "disabled blacklist reports no exclusions")
	Enabled = prev
	assert.True(t, b.HasExcluded())

	for i := 0; i < podProbeRecoveryIterations; i++ {
		b.RecordProbeResult(pod, ProbeHealthy, "")
	}
	assert.False(t, b.HasExcluded(), "recovered pod returns to the fast path")

	require.True(t, b.SetLoadExcluded(pod, true))
	assert.True(t, b.HasExcluded())
	require.True(t, b.SetLoadExcluded(pod, false))
	assert.False(t, b.HasExcluded())
}

func TestHTTPHealthCheckWithin(t *testing.T) {
	t.Run("2xx response is healthy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, podHealthCheckPath, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		assert.True(t, httpHealthCheckWithin(strings.TrimPrefix(srv.URL, "http://"), time.Second))
	})

	t.Run("non-2xx response is unhealthy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		assert.False(t, httpHealthCheckWithin(strings.TrimPrefix(srv.URL, "http://"), time.Second))
	})

	t.Run("connection failure is unhealthy", func(t *testing.T) {
		assert.False(t, httpHealthCheckWithin("127.0.0.1:1", time.Second))
	})

	t.Run("empty address fails open (not blacklisted)", func(t *testing.T) {
		assert.True(t, httpHealthCheckWithin("", time.Second))
	})
}

func TestHTTPListenerCheck(t *testing.T) {
	addrOf := func(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }

	t.Run("any HTTP status shows a listener", func(t *testing.T) {
		for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusServiceUnavailable} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			assert.True(t, httpListenerCheckWithin(addrOf(srv), time.Second), "status %d", status)
			srv.Close()
		}
	})

	t.Run("connection failure is not a listener", func(t *testing.T) {
		assert.False(t, httpListenerCheckWithin("127.0.0.1:1", time.Second))
	})

	t.Run("empty address fails open (not blacklisted)", func(t *testing.T) {
		assert.True(t, httpListenerCheckWithin("", time.Second))
	})
}

// Engines without a /health route can serve inference while returning 404.
func TestProbe_EngineWithoutHealthRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	b := &PodBlacklist{}
	for _, engine := range []string{"xllm", "XLLM", "xdit", "trtllm", ""} {
		result, failure := b.probe(addr, "m", engine, time.Second)
		assert.Equal(t, ProbeHealthy, result, "engine %q answers, so it is alive: %s", engine, failure)
	}
	for _, engine := range []string{"vllm", "VLLM", "sglang"} {
		result, _ := b.probe(addr, "", engine, time.Second)
		assert.Equal(t, ProbeDead, result, "engine %q must still need a 2xx /health", engine)
	}

	for _, engine := range []string{"xllm", "xdit", "", "vllm"} {
		result, _ := b.probe("127.0.0.1:1", "m", engine, time.Second)
		assert.Equal(t, ProbeDead, result, "engine %q", engine)
	}
}

// Go bypasses proxies on loopback, so inspect the transport directly.
func TestPodHealthHTTPClient_DoesNotUseTheEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	transport, ok := podHealthHTTPClient.Transport.(*http.Transport)
	require.True(t, ok, "the probe client has a transport of its own, not http.DefaultTransport")

	req, err := http.NewRequest(http.MethodGet, "http://10.1.2.3:8000/health", nil)
	require.NoError(t, err)
	if transport.Proxy != nil {
		proxy, err := transport.Proxy(req)
		require.NoError(t, err)
		assert.Nil(t, proxy, "no proxy is used for a probe")
	}
	assert.NotSame(t, http.DefaultTransport, podHealthHTTPClient.Transport)
}

func TestProbe_ASlowModelListIsDegradedNotDead(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == podHealthCheckPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	var b PodBlacklist
	result, failure := b.probe(strings.TrimPrefix(srv.URL, "http://"), "test-model", "vllm", 150*time.Millisecond)

	assert.Equal(t, ProbeDegraded, result, failure)
}

func TestFetchModelListWithin(t *testing.T) {
	const model = "test-model"

	serve := func(t *testing.T, h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://")
	}
	fetch := func(addr string) modelListState { return fetchModelListWithin(addr, model, time.Second) }

	t.Run("model present in /v1/models is served", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, podModelsCheckPath, r.URL.Path)
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"other"},{"id":"test-model"}]}`))
		})
		assert.Equal(t, modelListServed, fetch(addr))
	})

	t.Run("model absent is not served", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"other-model"}]}`))
		})
		assert.Equal(t, modelListNotServed, fetch(addr))
	})

	// Simulate a recycled port that returns an empty 200.
	t.Run("empty 2xx body is another listener", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		})
		assert.Equal(t, modelListUnparseable, fetch(addr))
	})

	t.Run("non-JSON 2xx body is another listener", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		})
		assert.Equal(t, modelListUnparseable, fetch(addr))
	})

	t.Run("non-2xx response is not served", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		assert.Equal(t, modelListNotServed, fetch(addr))
	})

	t.Run("connection failure is not served", func(t *testing.T) {
		assert.Equal(t, modelListNotServed, fetch("127.0.0.1:1"))
	})

	// A timeout during the body read must not trigger quarantine.
	t.Run("a body that does not arrive in time is not another listener", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "64")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		assert.Equal(t, modelListNotServed, fetchModelListWithin(addr, model, 150*time.Millisecond))
	})

	t.Run("a body cut off by a broken connection is not another listener", func(t *testing.T) {
		addr := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "64")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-m`))
		})
		assert.Equal(t, modelListNotServed, fetch(addr))
	})

	t.Run("empty address or model fails open", func(t *testing.T) {
		assert.Equal(t, modelListServed, fetch(""))
		assert.Equal(t, modelListServed, fetchModelListWithin("127.0.0.1:8000", "", time.Second))
	})
}

func captureKlog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(io.Discard)
		klog.LogToStderr(true)
	})
	return func() string {
		klog.Flush()
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestPodBlacklist_LogLinesNameTheAddressAndModel(t *testing.T) {
	const model = "test-model"
	newPod := func() *v1.Pod {
		pod := blacklistTestPod("1")
		pod.Labels = map[string]string{constants.ModelLabelName: model, constants.ModelLabelPort: "8000"}
		return pod
	}
	wantTarget := "(addr=10.0.0.1:8000, model=" + model + ")"

	t.Run("degraded for several sweeps", func(t *testing.T) {
		logs := captureKlog(t)
		var b PodBlacklist
		pod := newPod()

		tripBreaker(&b, pod)

		assert.Contains(t, logs(), "pod ns/1 "+wantTarget+" blacklisted for")
		assert.Contains(t, logs(), "background probe failed 3 sweeps in a row")
	})

	t.Run("dead for several sweeps", func(t *testing.T) {
		logs := captureKlog(t)
		var b PodBlacklist
		pod := newPod()

		for i := 0; i < podProbeFailureIterations; i++ {
			b.RecordProbeResult(pod, ProbeDead, "GET /health failed")
		}

		assert.Contains(t, logs(), "pod ns/1 "+wantTarget+" blacklisted for 1h0m0s: background probe found it dead")
	})

	t.Run("load outlier", func(t *testing.T) {
		logs := captureKlog(t)
		var b PodBlacklist
		pod := newPod()

		b.SetLoadExcluded(pod, true)

		assert.Contains(t, logs(), "pod ns/1 "+wantTarget+" blacklisted: running+waiting request count")
	})

	t.Run("flaky re-add", func(t *testing.T) {
		logs := captureKlog(t)
		var b PodBlacklist
		pod := newPod()

		b.OnPodFlakyReAdd(pod)

		assert.Regexp(t, `addr="10\.0\.0\.1:8000" model="test-model"`, logs())
	})
}

// Keep structured fields consistent with the text logs.
func TestPodLogFields(t *testing.T) {
	pod := blacklistTestPodWithUID("1", "uid-1")
	pod.Labels = map[string]string{constants.ModelLabelName: "test-model", constants.ModelLabelPort: "8000"}

	assert.Equal(t, []interface{}{"pod", "ns/1", "addr", "10.0.0.1:8000", "model", "test-model"}, PodLogFields(pod))
}

func TestPodLogFields_NilPod(t *testing.T) {
	assert.NotPanics(t, func() { assert.Nil(t, PodLogFields(nil)) })
}

func TestPodBlacklist_UnexpectedTypeLogNamesTheAddressAndModel(t *testing.T) {
	logs := captureKlog(t)
	var b PodBlacklist
	pod := blacklistTestPod("1")
	pod.Labels = map[string]string{constants.ModelLabelName: "test-model", constants.ModelLabelPort: "8000"}
	b.pods.Store(podID(pod), "not a *podFailureState")

	assert.True(t, b.Allow(pod))

	assert.Contains(t, logs(), "unexpected type string stored for pod ns/1 (addr=10.0.0.1:8000, model=test-model); treating as allowed")
}

func TestSweepContinuesAfterPanic(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	retried := make(chan struct{}, 1)
	first := true
	startSweep("test", time.Millisecond, stop, func() {
		if first {
			first = false
			panic("failed sweep")
		}
		select {
		case retried <- struct{}{}:
		default:
		}
	})
	select {
	case <-retried:
	case <-time.After(time.Second):
		t.Fatal("sweep stopped after a panic")
	}
}

func TestHealthyProbeLogsRemainingLoadExclusion(t *testing.T) {
	logs := captureKlog(t)
	var b PodBlacklist
	pod := blacklistTestPod("1")
	tripBreaker(&b, pod)
	b.SetLoadExcluded(pod, true)
	for i := 0; i < podProbeRecoveryIterations; i++ {
		b.RecordProbeResult(pod, ProbeHealthy, "")
	}
	out := logs()
	assert.Contains(t, out, "pod still blacklisted: background probes found it healthy")
	assert.Contains(t, out, `reason="load outlier:`)
	assert.NotContains(t, out, "pod un-blacklisted")
}
