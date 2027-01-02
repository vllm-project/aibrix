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
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
)

// Use population statistics as the reference for the optimized calculation.
func meanStdDev(values []float64) (mean, stddev float64) {
	n := float64(len(values))
	if n == 0 {
		return 0, 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	mean = sum / n

	var variance float64
	for _, v := range values {
		d := v - mean
		variance += d * d
	}
	variance /= n
	return mean, math.Sqrt(variance)
}

func TestLoadStatsMatchesLeaveOneOut(t *testing.T) {
	fleet := make([]float64, 256)
	for i := range fleet {
		fleet[i] = float64(i * i % 83)
	}
	for _, loads := range [][]float64{
		{20, 25, 100}, {5, 5, 5}, {0, 0, 16}, {0, 20, 30},
		{1e9, 1e9 + 1, 1e9 + 2, 1e9 + 100}, fleet,
	} {
		stats := summarizeLoads(loads)
		for i, load := range loads {
			peers := append(append([]float64{}, loads[:i]...), loads[i+1:]...)
			wantMean, wantStdDev := meanStdDev(peers)
			mean, stddev := stats.without(load)
			require.InDelta(t, wantMean, mean, 1e-9)
			require.InDelta(t, wantStdDev, stddev, 1e-9)
		}
	}
}

// Missing entries represent unmeasured queues.
type loadTable map[string]float64

func (l loadTable) depth(pod *v1.Pod, model string) (float64, bool) {
	load, ok := l[model+"/"+pod.Name]
	return load, ok
}

func TestSweepLoadOutliers_BlacklistsStatisticalOutlier(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}

	// Pod 3 exceeds both the relative and absolute thresholds.
	loads := loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 100}

	b.sweepLoadOutliers(src, loads.depth, nil)

	assert.False(t, b.IsBlacklisted(pod1))
	assert.False(t, b.IsBlacklisted(pod2))
	assert.True(t, b.IsBlacklisted(pod3), "pod3's load is >2 stddev above the mean and should be excluded")
}

func TestSweepLoadOutliers_ReincludesOnceConverged(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}
	var recovered []string
	onRecovered := func(pod *v1.Pod) { recovered = append(recovered, pod.Name) }

	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 100}.depth, onRecovered)
	assert.True(t, b.IsBlacklisted(pod3))
	assert.Empty(t, recovered, "nothing has recovered yet")

	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 22}.depth, onRecovered)
	assert.False(t, b.IsBlacklisted(pod3), "pod3 should be un-blacklisted once its load converges")
	assert.Equal(t, []string{"3"}, recovered, "the recovery callback fires once, for the pod that left exclusion")

	// Report recovery only on the transition.
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 22}.depth, onRecovered)
	assert.Equal(t, []string{"3"}, recovered)
}

func TestSweepLoadOutliers_RecoveryCallbackIsOptional(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}

	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 100}.depth, nil)
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 22}.depth, nil)

	assert.False(t, b.IsBlacklisted(pod3))
}

// Treating missing measurements as zero could penalize the only busy replica.
func TestSweepLoadOutliers_UnmeasuredPodsAreNotLoadZeroPeers(t *testing.T) {
	busy, fresh1, fresh2, fresh3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3"), blacklistTestPod("4")
	src := fakePods{"test-model": {busy, fresh1, fresh2, fresh3}}

	t.Run("a scale-out does not flag the pod carrying the traffic", func(t *testing.T) {
		var b PodBlacklist
		b.sweepLoadOutliers(src, loadTable{"test-model/1": 20}.depth, nil)

		assert.False(t, b.IsBlacklisted(busy))
		assert.Zero(t, b.tracked.Load(), "with one measured pod there is nothing to score and nothing to track")
	})

	t.Run("the same loads, measured, do flag it", func(t *testing.T) {
		var b PodBlacklist
		b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 0, "test-model/3": 0, "test-model/4": 0}.depth, nil)

		assert.True(t, b.IsBlacklisted(busy), "control: a real [20, 0, 0, 0] is an outlier")
	})

	t.Run("unmeasured pods do not count toward the minimum", func(t *testing.T) {
		var b PodBlacklist
		loads := loadTable{"test-model/1": 100, "test-model/2": 0}
		b.sweepLoadOutliers(src, loads.depth, nil)

		assert.False(t, b.IsBlacklisted(busy), "two measured pods are fewer than loadOutlierMinPods")
	})

	t.Run("unmeasured pods are not part of the baseline", func(t *testing.T) {
		var b PodBlacklist
		// Counting pod 4 as idle would inflate the peer variance enough to hide pod 3.
		loads := loadTable{"test-model/1": 60, "test-model/2": 40, "test-model/3": 40}
		b.sweepLoadOutliers(src, loads.depth, nil)

		assert.True(t, b.IsBlacklisted(busy))
		assert.False(t, b.IsBlacklisted(fresh3), "the unmeasured pod is not flagged either")
	})

	t.Run("a pod that loses its measurement is no longer load-excluded", func(t *testing.T) {
		var b PodBlacklist
		c := captureMetrics(t)
		b.sweepLoadOutliers(src, loadTable{"test-model/1": 100, "test-model/2": 20, "test-model/3": 20, "test-model/4": 20}.depth, nil)
		require.True(t, b.IsBlacklisted(busy))

		unexpected := func(*v1.Pod) { t.Error("missing measurements cannot establish recovery") }
		b.sweepLoadOutliers(src, loadTable{"test-model/2": 20, "test-model/3": 20, "test-model/4": 20}.depth, unexpected)

		assert.False(t, b.IsBlacklisted(busy), "no data is no reason to keep excluding a pod")
		assert.Zero(t, c.count(metrics.GatewayPodBlacklistRecoveriesTotal, map[string]string{"reason": recoverLoadNormal}))
	})
}

func TestSweepLoadOutliers_SkipsModelsWithTooFewPods(t *testing.T) {
	var b PodBlacklist
	pod1, pod2 := blacklistTestPod("1"), blacklistTestPod("2")
	src := fakePods{"test-model": {pod1, pod2}}

	b.sweepLoadOutliers(src, func(*v1.Pod, string) (float64, bool) {
		t.Error("load must not be read for a model with too few replicas")
		return 0, false
	}, nil)

	assert.False(t, b.IsBlacklisted(pod1))
	assert.False(t, b.IsBlacklisted(pod2))
}

func sweepScoringTest(loads [3]float64) (*PodBlacklist, PodSource, QueueDepthFunc, [3]*v1.Pod) {
	pods := [3]*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}
	table := loadTable{}
	for i, pod := range pods {
		table["test-model/"+pod.Name] = loads[i]
	}
	return &PodBlacklist{}, fakePods{"test-model": {pods[0], pods[1], pods[2]}}, table.depth, pods
}

// Tied peers have zero variance but can still reveal a large queue gap.
func TestSweepLoadOutliers_TiedPeersWithClearOutlier_Excludes(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 20, 100})
	b.sweepLoadOutliers(src, depth, nil)

	assert.False(t, b.IsBlacklisted(pods[0]))
	assert.False(t, b.IsBlacklisted(pods[1]))
	assert.True(t, b.IsBlacklisted(pods[2]), "a pod 80 requests above two tied peers must be excluded even though the peers' stddev is 0")
}

// The absolute floor protects idle peers from single-request spikes.
func TestSweepLoadOutliers_SmallBlipOffIdleBaseline_NotExcluded(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{0, 0, 1})
	b.sweepLoadOutliers(src, depth, nil)

	for _, pod := range pods {
		assert.False(t, b.IsBlacklisted(pod), "a single request above an idle baseline must not be flagged as an outlier")
	}
}

// A gap of 5.5 exceeds two standard deviations here but falls below the absolute floor.
func TestSweepLoadOutliers_SmallGapAtThreePods_NotExcluded(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 25, 28})
	b.sweepLoadOutliers(src, depth, nil)

	for _, pod := range pods {
		assert.False(t, b.IsBlacklisted(pod), "an ordinary 3-pod variance must not be flagged as a 2-sigma outlier")
	}
}

// Repeated sweeps of ordinary variation should never start a cascade of exclusions.
func TestSweepLoadOutliers_NoCascadeAcrossRepeatedTicks(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 25, 28})

	for tick := 0; tick < 3; tick++ {
		b.sweepLoadOutliers(src, depth, nil)

		for i, pod := range pods {
			assert.False(t, b.IsBlacklisted(pod), "tick %d: pod%d must not cascade into exclusion", tick, i+1)
		}
	}
}

func quarantinedPod(t *testing.T, b *PodBlacklist, name string) *v1.Pod {
	t.Helper()
	pod := blacklistTestPod(name)
	failDead(b, pod, podProbeFailureIterations)
	assert.True(t, b.IsQuarantined(pod))
	return pod
}

// A stale load of 400 would hide the live outlier.
func TestSweepLoadOutliers_QuarantinedPodIsNotAPeer(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	dead := quarantinedPod(t, &b, "dead")
	src := fakePods{"test-model": {pod1, pod2, pod3, dead}}
	loads := loadTable{"test-model/1": 0, "test-model/2": 0, "test-model/3": 40, "test-model/dead": 400}

	b.sweepLoadOutliers(src, loads.depth, nil)

	assert.True(t, b.IsBlacklisted(pod3), "the dead pod's frozen load must not mask a real outlier among the live pods")
	assert.False(t, b.IsBlacklisted(pod1))
	assert.False(t, b.IsBlacklisted(pod2))
}

func TestSweepLoadOutliers_QuarantinedPodDoesNotCountTowardTheMinimumReplicas(t *testing.T) {
	var b PodBlacklist
	pod1, pod2 := blacklistTestPod("1"), blacklistTestPod("2")
	dead := quarantinedPod(t, &b, "dead")
	src := fakePods{"test-model": {pod1, pod2, dead}}

	b.sweepLoadOutliers(src, func(*v1.Pod, string) (float64, bool) {
		t.Error("load must not be read for a model with too few live replicas")
		return 0, false
	}, nil)

	assert.False(t, b.IsBlacklisted(pod1))
	assert.False(t, b.IsBlacklisted(pod2))
}

// Quarantine freezes queue metrics, so there is no new load verdict.
func TestSweepLoadOutliers_QuarantinedPodGetsNoVerdict(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	dead := blacklistTestPod("dead")
	b.SetLoadExcluded(dead, true)
	failDead(&b, dead, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(dead))
	src := fakePods{"test-model": {pod1, pod2, pod3, dead}}
	loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20, "test-model/dead": 20}
	var recovered []string

	b.sweepLoadOutliers(src, loads.depth, func(pod *v1.Pod) { recovered = append(recovered, pod.Name) })

	state := failureStateFor(t, &b, dead)
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.True(t, state.loadExcludedLocked(), "a verdict from frozen metrics must not lift the load exclusion")
	assert.Empty(t, recovered)
}

// Load-excluded pods need fresh scores to recover.
func TestSweepLoadOutliers_LoadExcludedPodStaysScored(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	require.True(t, b.IsBlacklisted(pod3))
	require.False(t, b.IsQuarantined(pod3))

	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20}.depth, nil)

	assert.False(t, b.IsBlacklisted(pod3), "a load-excluded pod must still be scored so it can recover")
}

func TestSweepLoadOutliers_BaseModelOnly(t *testing.T) {
	var b PodBlacklist
	pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}
	pods[2].Annotations, pods[2].Labels = pods[2].Labels, nil
	unknown := blacklistTestPod("4")
	unknown.Labels = nil
	src := fakePods{"test-model": append(pods, unknown, modelClaimTestPod("5")), "adapter": pods}
	for _, load := range []float64{20, 100, 20} {
		reads := map[string]int{}
		b.sweepLoadOutliers(src, func(pod *v1.Pod, model string) (float64, bool) {
			reads[model+"/"+pod.Name]++
			if pod == pods[2] {
				return load, true
			}
			return 20, true
		}, nil)
		assert.Equal(t, map[string]int{"test-model/1": 1, "test-model/2": 1, "test-model/3": 1}, reads)
		assert.Equal(t, load == 100, b.IsBlacklisted(pods[2]))
		if load == 100 {
			b.sweepLoadOutliers(fakePods{"adapter": pods}, func(*v1.Pod, string) (float64, bool) {
				t.Fatal("adapter-only listing must not read queue metrics")
				return 0, false
			}, nil)
			assert.True(t, b.IsBlacklisted(pods[2]), "an adapter listing cannot clear the base exclusion")
		}
	}
}

// A deleted pod would otherwise keep routing on the per-pod lookup path until cleanup.
func TestSweepLoadOutliers_DepartedPodsLoadExclusionIsLifted(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	require.True(t, b.IsBlacklisted(pod3))
	require.Equal(t, int64(1), b.excluded.Load())
	state := failureStateFor(t, &b, pod3)
	state.mu.RLock()
	updated := state.lastUpdated
	state.mu.RUnlock()
	var recovered []string

	remaining := fakePods{"test-model": {pod1, pod2}}
	b.sweepLoadOutliers(remaining, loadTable{"test-model/1": 20, "test-model/2": 20}.depth,
		func(pod *v1.Pod) { recovered = append(recovered, pod.Name) })

	assert.Zero(t, b.excluded.Load(), "a pod that left no longer keeps requests off the no-lookup path")
	assert.False(t, b.IsBlacklisted(pod3))
	assert.Equal(t, []*v1.Pod{pod1, pod2}, b.FilterBlacklisted([]*v1.Pod{pod1, pod2}))
	assert.Empty(t, recovered, "a pod that left did not recover")
	state.mu.RLock()
	defer state.mu.RUnlock()
	assert.Equal(t, updated, state.lastUpdated, "the entry still ages out on its own")
}

// The model snapshot can lag behind a replacement in the pod cache.
type replacementSource struct {
	fakePods
	current *v1.Pod
}

func (s replacementSource) GetPod(name, namespace string) (*v1.Pod, error) {
	if name != s.current.Name || namespace != s.current.Namespace {
		return nil, errors.New("unknown pod")
	}
	return s.current, nil
}

func TestSweepLoadOutliers_RetiresReplacedUIDWithoutRecovery(t *testing.T) {
	var b PodBlacklist
	captured := captureMetrics(t)
	oldPod := blacklistTestPodWithUID("4", "uid-old")
	b.SetLoadExcluded(oldPod, true)
	failDead(&b, oldPod, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(oldPod))

	newPod := blacklistTestPodWithUID("4", "uid-new")
	b.RecordProbeResult(newPod, ProbeHealthy, "")
	require.Equal(t, int64(1), b.excluded.Load(), "a probe can only update its own UID")
	src := replacementSource{fakePods{"test-model": {newPod}}, newPod}
	b.sweepLoadOutliers(src, loadTable{}.depth, func(*v1.Pod) { t.Error("unexpected recovery") })

	assert.True(t, b.Allow(newPod))
	assert.Zero(t, b.tracked.Load())
	assert.Zero(t, b.excluded.Load())
	assert.Zero(t, b.countExcludedNow(time.Now()))
	assert.Zero(t, captured.count(metrics.GatewayPodBlacklistRecoveriesTotal, nil))
}

func TestSweepLoadOutliers_ReplacementHasItsOwnVerdict(t *testing.T) {
	var b PodBlacklist
	failDead(&b, blacklistTestPodWithUID("3", "uid-old"), podProbeFailureIterations)
	newPod := blacklistTestPodWithUID("3", "uid-new")
	src := replacementSource{fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), newPod}}, newPod}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	assert.False(t, b.IsQuarantined(newPod))
	assert.Contains(t, b.BlacklistReason(newPod), "load outlier")
	assert.Equal(t, int64(1), b.excluded.Load())
	assert.Equal(t, int64(1), b.tracked.Load())
}

func TestSweepLoadOutliers_StaleSnapshotPreservesReplacement(t *testing.T) {
	var b PodBlacklist
	oldPod := blacklistTestPodWithUID("3", "uid-old")
	newPod := blacklistTestPodWithUID("3", "uid-new")
	b.SetLoadExcluded(newPod, true)
	failDead(&b, newPod, podProbeFailureIterations)
	src := replacementSource{fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), oldPod}}, newPod}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20}.depth, nil)

	assert.True(t, b.IsQuarantined(newPod))
	assert.Contains(t, b.BlacklistReason(newPod), "load outlier")
	assert.Equal(t, int64(1), b.excluded.Load())
}

func TestSweepLoadOutliers_PodOfARemovedModelIsLifted(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	require.Equal(t, int64(1), b.excluded.Load())

	b.sweepLoadOutliers(fakePods{}, loadTable{}.depth, nil)

	assert.Zero(t, b.excluded.Load())
}

// Quarantined and unready pods remain present even when scoring skips them.
func TestSweepLoadOutliers_PodsStillInTheFleetKeepTheirLoadExclusion(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	quarantined := blacklistTestPod("quarantined")
	notReady := blacklistTestPod("not-ready")
	shared := blacklistTestPod("shared")
	shared.Labels[constants.ModelLabelName] = "model-b"
	for _, pod := range []*v1.Pod{quarantined, notReady, shared} {
		b.SetLoadExcluded(pod, true)
	}
	failDead(&b, quarantined, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(quarantined))
	notReady.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	require.Equal(t, int64(3), b.excluded.Load())
	// Model B has too few replicas, so its only pod gets an unmeasured verdict.
	src := fakePods{
		"test-model": {pod1, pod2, pod3, quarantined, notReady},
		"model-b":    {shared},
	}

	b.sweepLoadOutliers(src, func(pod *v1.Pod, _ string) (float64, bool) { return 20, true }, nil)

	assert.Equal(t, int64(2), b.excluded.Load(), "only shared, which has a verdict, is lifted")
	for _, pod := range []*v1.Pod{quarantined, notReady} {
		state := failureStateFor(t, &b, pod)
		state.mu.RLock()
		assert.True(t, state.loadExcludedLocked(), pod.Name)
		state.mu.RUnlock()
	}
}

type brokenPods struct {
	fakePods
	broken string
}

func (f brokenPods) ListPodsByModel(model string) (types.PodList, error) {
	if model == f.broken {
		return nil, errors.New("model not found")
	}
	return f.fakePods.ListPodsByModel(model)
}

// A failed listing cannot establish that a pod has departed.
func TestSweepLoadOutliers_UnlistedModelDoesNotMakePodsDeparted(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}, "model-b": {}}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	require.True(t, b.IsBlacklisted(pod3))

	// The failed listing might still contain pod 3.
	b.sweepLoadOutliers(brokenPods{fakePods: fakePods{"test-model": {pod1, pod2}, "model-b": {pod3}}, broken: "model-b"},
		loadTable{"test-model/1": 20, "test-model/2": 20}.depth, nil)
	assert.True(t, b.IsBlacklisted(pod3), "pod3 may be among model-b's pods")

	// The complete snapshot confirms departure.
	b.sweepLoadOutliers(fakePods{"test-model": {pod1, pod2}, "model-b": {}}, loadTable{"test-model/1": 20, "test-model/2": 20}.depth, nil)
	assert.False(t, b.IsBlacklisted(pod3))
}

func TestUnchangedLoadVerdict(t *testing.T) {
	var b PodBlacklist
	p := blacklistTestPodWithUID("1", "a")
	require.True(t, b.SetLoadExcluded(p, true))
	state := failureStateFor(t, &b, p)
	last := state.lastUpdated
	require.False(t, b.SetLoadExcluded(p, true))
	require.Equal(t, last, state.lastUpdated)

	state.lastUpdated = time.Now().Add(-podBlacklistEntryTTL)
	require.False(t, b.SetLoadExcluded(p, true))
	b.sweepStale(time.Now())
	require.True(t, b.IsBlacklisted(p), "a sustained exclusion survives pruning")

	require.True(t, b.SetLoadExcluded(p, false))
	state.lastUpdated = time.Now().Add(-2 * podBlacklistEntryTTL)
	require.False(t, b.SetLoadExcluded(p, false))
	b.sweepStale(time.Now())
	require.Zero(t, b.tracked.Load(), "repeated healthy verdicts do not pin entries")
}

func TestLoadSweepPreservesSharedSnapshot(t *testing.T) {
	var b PodBlacklist
	ignored := modelClaimTestPod("1")
	pods := []*v1.Pod{ignored, blacklistTestPod("2"), blacklistTestPod("3"), blacklistTestPod("4")}
	want := append([]*v1.Pod(nil), pods...)
	b.sweepLoadOutliers(fakePods{"test-model": pods}, loadTable{"test-model/2": 20, "test-model/3": 20, "test-model/4": 100}.depth, nil)
	require.True(t, b.IsBlacklisted(want[3]))
	require.Equal(t, want, pods)
}
