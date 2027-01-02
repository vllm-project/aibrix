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

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
)

// meanStdDev returns the population mean and standard deviation of values.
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

// loadTable maps "model/pod" to a pod's engine running+waiting request count. A pod
// with no entry is unmeasured.
type loadTable map[string]float64

func (l loadTable) depth(pod *v1.Pod, model string) (float64, bool) {
	load, ok := l[model+"/"+pod.Name]
	return load, ok
}

func TestSweepLoadOutliers_BlacklistsStatisticalOutlier(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}

	// pod1: 20, pod2: 25, pod3: 100 -- pod3 is more than 2 standard
	// deviations above the mean of the other two, and well past the
	// absolute gap floor too.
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

	// pod3's load converges back down on the next tick.
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 25, "test-model/3": 22}.depth, onRecovered)
	assert.False(t, b.IsBlacklisted(pod3), "pod3 should be un-blacklisted once its load converges")
	assert.Equal(t, []string{"3"}, recovered, "the recovery callback fires once, for the pod that left exclusion")

	// A tick that changes nothing must not report a recovery again.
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

// A flagged pod is held to half of both thresholds, so one hovering at the bar does not flap.
func TestSweepLoadOutliers_ReadmitsUnderHalfEitherThreshold(t *testing.T) {
	// Peers at 20/20 have no spread, so the min gap decides. Peers at 100/140 have a
	// mean of 120 and a stddev of 20, so the stddev threshold decides.
	tied, spread := [2]float64{20, 20}, [2]float64{100, 140}
	for _, tc := range []struct {
		name    string
		peers   [2]float64
		flagged bool
		load    float64
		want    bool
	}{
		{"unflagged, under the min gap", tied, false, 35, false},
		{"flagged, under the min gap", tied, true, 35, true},
		{"flagged, at half the min gap", tied, true, 28, true},
		{"flagged, under half the min gap", tied, true, 27, false},
		{"unflagged, under two stddevs", spread, false, 141, false},
		{"flagged, over one stddev", spread, true, 141, true},
		{"flagged, within one stddev", spread, true, 140, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b PodBlacklist
			pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
			src := fakePods{"test-model": {pod1, pod2, pod3}}
			loads := loadTable{"test-model/1": tc.peers[0], "test-model/2": tc.peers[1]}
			if tc.flagged {
				loads["test-model/3"] = 1000
				b.sweepLoadOutliers(src, loads.depth, nil)
				require.True(t, b.IsBlacklisted(pod3))
			}
			loads["test-model/3"] = tc.load

			// Twice: a pod that is held keeps the same bar on later ticks.
			b.sweepLoadOutliers(src, loads.depth, nil)
			b.sweepLoadOutliers(src, loads.depth, nil)

			assert.Equal(t, tc.want, b.IsBlacklisted(pod3))
		})
	}
}

func TestSweepLoadOutliers_RecreatedPodNeedsTheFullThresholds(t *testing.T) {
	var b PodBlacklist
	oldPod, newPod := blacklistTestPodWithUID("3", "uid-old"), blacklistTestPodWithUID("3", "uid-new")
	b.SetLoadExcluded(oldPod, true)
	src := fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), newPod}}

	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 30}.depth, nil)

	assert.False(t, b.IsBlacklisted(newPod))
}

// A pod with no measurement (just scaled out, or its scrape is failing) is not idle. Read as
// load 0 it would be the baseline the one pod that is serving the traffic is scored against:
// [20, 0, 0, 0] flags the busy one, and its traffic, and its prefix cache, would move to
// replicas that have never been measured.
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
		// Pod 4 is unmeasured, so pods 1-3 are scored among themselves: 60 against peers at
		// 40 and 40 is an outlier. Counting pod 4 as load 0 would make its peers [40, 40, 0],
		// a mean of 26.7 and a stddev of 18.9, and 60 would no longer clear two of them.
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

// sweepScoringTest sets up a single model with 3 pods reporting the given
// running+waiting loads, so the calibration tests below can focus on just the
// numbers.
func sweepScoringTest(loads [3]float64) (*PodBlacklist, PodSource, QueueDepthFunc, [3]*v1.Pod) {
	pods := [3]*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")}
	table := loadTable{}
	for i, pod := range pods {
		table["test-model/"+pod.Name] = loads[i]
	}
	return &PodBlacklist{}, fakePods{"test-model": {pods[0], pods[1], pods[2]}}, table.depth, pods
}

// TestSweepLoadOutliers_TiedPeersWithClearOutlier_Excludes covers the case a
// bare "stddev == 0 means skip" guard used to miss: two peers tied at the
// exact same load give a reference stddev of 0, but a third pod wildly above
// them (gap of 80, well past loadOutlierMinGap) is still a real outlier and
// must be excluded.
func TestSweepLoadOutliers_TiedPeersWithClearOutlier_Excludes(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 20, 100})
	b.sweepLoadOutliers(src, depth, nil)

	assert.False(t, b.IsBlacklisted(pods[0]))
	assert.False(t, b.IsBlacklisted(pods[1]))
	assert.True(t, b.IsBlacklisted(pods[2]), "a pod 80 requests above two tied peers must be excluded even though the peers' stddev is 0")
}

// TestSweepLoadOutliers_SmallBlipOffIdleBaseline_NotExcluded covers the flip
// side: with an idle-fleet baseline of 0,0 the stddev-scaled threshold alone
// is 0, so without an absolute floor any positive gap -- including a single
// request -- would qualify. loadOutlierMinGap exists so this trivial blip
// isn't flagged.
func TestSweepLoadOutliers_SmallBlipOffIdleBaseline_NotExcluded(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{0, 0, 1})
	b.sweepLoadOutliers(src, depth, nil)

	for _, pod := range pods {
		assert.False(t, b.IsBlacklisted(pod), "a single request above an idle baseline must not be flagged as an outlier")
	}
}

// TestSweepLoadOutliers_SmallGapAtThreePods_NotExcluded covers small-n
// miscalibration: at n=3, leave-one-out scores each pod against just 2
// peers, whose population stddev is |a-b|/2 -- so the 2-sigma threshold
// alone sits only ~|a-b| above their mean, and ordinary variance between two
// healthy pods can cross it. loadOutlierMinGap keeps this gap (5.5) from
// being flagged.
func TestSweepLoadOutliers_SmallGapAtThreePods_NotExcluded(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 25, 28})
	b.sweepLoadOutliers(src, depth, nil)

	for _, pod := range pods {
		assert.False(t, b.IsBlacklisted(pod), "an ordinary 3-pod variance must not be flagged as a 2-sigma outlier")
	}
}

// TestSweepLoadOutliers_NoCascadeAcrossRepeatedTicks guards against a
// miscalibrated detector's cascade failure mode: excluding one pod piles its
// share of traffic onto its peers, which (if the detector is too sensitive)
// makes one of *them* look like the next outlier, and so on until the whole
// replica set is excluded. Running the same borderline, ordinary-variance
// loads across several consecutive sweeps must never start that cascade.
func TestSweepLoadOutliers_NoCascadeAcrossRepeatedTicks(t *testing.T) {
	b, src, depth, pods := sweepScoringTest([3]float64{20, 25, 28})

	for tick := 0; tick < 3; tick++ {
		b.sweepLoadOutliers(src, depth, nil)

		for i, pod := range pods {
			assert.False(t, b.IsBlacklisted(pod), "tick %d: pod%d must not cascade into exclusion", tick, i+1)
		}
	}
}

// quarantinedPod is a pod the probe sweep found dead, so the cache no longer
// scrapes it and its last-reported load is frozen.
func quarantinedPod(t *testing.T, b *PodBlacklist, name string) *v1.Pod {
	t.Helper()
	pod := blacklistTestPod(name)
	failDead(b, pod, podProbeFailureIterations)
	assert.True(t, b.IsQuarantined(pod))
	return pod
}

// A quarantined pod's frozen load must not be one of the peers the live pods are
// scored against. Here pod3 is 40 above two idle peers, a clear outlier, but the
// 400 the dead pod last reported would pull its peer mean to ~133 and hide it.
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

// Outlier detection needs loadOutlierMinPods replicas to mean anything. A dead pod
// is not one of them, so two live pods and a quarantined one are not scored.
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

// The sweep has nothing current to say about a quarantined pod, so it neither
// sets nor clears its load exclusion, and does not report a recovery for it.
func TestSweepLoadOutliers_QuarantinedPodGetsNoVerdict(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	dead := blacklistTestPod("dead")
	b.SetLoadExcluded(dead, true)
	failDead(&b, dead, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(dead))
	src := fakePods{"test-model": {pod1, pod2, pod3, dead}}
	// Its frozen load would read as perfectly ordinary, which would lift the exclusion.
	loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20, "test-model/dead": 20}
	var recovered []string

	b.sweepLoadOutliers(src, loads.depth, func(pod *v1.Pod) { recovered = append(recovered, pod.Name) })

	state := failureStateFor(t, &b, dead)
	state.mu.Lock()
	defer state.mu.Unlock()
	assert.True(t, state.loadExcluded, "a verdict from frozen metrics must not lift the load exclusion")
	assert.Empty(t, recovered)
}

// Only quarantine is left out. A load-excluded pod is still scraped and has to stay
// scored, or nothing would ever lift its exclusion.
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

// TestSweepLoadOutliers_ExclusionIsORAcrossModels covers a pod that belongs
// to more than one model's replica set (e.g. a base model and a LoRA adapter
// sharing the same pods). It is a clear outlier under model-a but reports a
// perfectly ordinary, tied load under model-b. Because SetLoadExcluded has
// no model of its own, the final verdict must be the OR of both -- applying
// each model's verdict as it's processed (last-write-wins) would let
// model-b's later "not an outlier" call silently clear the exclusion
// model-a's outlier verdict just set.
func TestSweepLoadOutliers_ExclusionIsORAcrossModels(t *testing.T) {
	shared := blacklistTestPod("shared")
	a2, a3 := blacklistTestPod("a2"), blacklistTestPod("a3")
	b2, b3 := blacklistTestPod("b2"), blacklistTestPod("b3")
	src := fakePods{
		"model-a": {shared, a2, a3},
		"model-b": {shared, b2, b3},
	}
	loads := loadTable{
		// Under model-a, shared is a clear outlier against a2/a3.
		"model-a/shared": 100, "model-a/a2": 20, "model-a/a3": 25,
		// Under model-b, shared is perfectly ordinary -- tied with its peers.
		"model-b/shared": 20, "model-b/b2": 20, "model-b/b3": 20,
	}

	var bl PodBlacklist
	bl.sweepLoadOutliers(src, loads.depth, nil)

	assert.True(t, bl.IsBlacklisted(shared), "shared pod is overloaded for model-a and must stay excluded regardless of model-b's ordinary verdict")
	assert.False(t, bl.IsBlacklisted(a2))
	assert.False(t, bl.IsBlacklisted(a3))
	assert.False(t, bl.IsBlacklisted(b2))
	assert.False(t, bl.IsBlacklisted(b3))
}

// A pod that is deleted while load-excluded is never scored again, so the sweep has to lift
// its exclusion itself: left alone it holds excluded above zero, and with it every request off
// the no-lookup path, until the entry's TTL runs out.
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

	// pod3 is scaled down.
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

// A pod recreated under the name of a quarantined, load-excluded one is a new pod: the sweep
// scores it, and its first verdict takes the old pod's exclusion off the count without
// reporting a recovery.
func TestSweepLoadOutliers_RecreatedPodIsScoredAndTheOldExclusionCleared(t *testing.T) {
	var b PodBlacklist
	oldPod := blacklistTestPodWithUID("4", "uid-old")
	b.SetLoadExcluded(oldPod, true)
	failDead(&b, oldPod, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(oldPod))
	newPod := blacklistTestPodWithUID("4", "uid-new")
	src := fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3"), newPod}}
	loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20, "test-model/4": 20}
	var recovered []string

	b.sweepLoadOutliers(src, loads.depth, func(pod *v1.Pod) { recovered = append(recovered, pod.Name) })

	assert.True(t, b.Allow(newPod))
	assert.Zero(t, b.excluded.Load())
	assert.Zero(t, b.countExcludedNow(time.Now()))
	assert.Empty(t, recovered, "the old pod did not recover")
}

// A one-replica StatefulSet. The sweep does not score too few pods, but it
// still gives each one a verdict, which adopts the recreated pod's entry.
func TestSweepLoadOutliers_RecreatedSingleReplicaIsAdopted(t *testing.T) {
	var b PodBlacklist
	failDead(&b, blacklistTestPodWithUID("1", "uid-old"), podProbeFailureIterations)
	require.Equal(t, int64(1), b.excluded.Load())

	newPod := blacklistTestPodWithUID("1", "uid-new")
	b.sweepLoadOutliers(fakePods{"test-model": {newPod}}, loadTable{"test-model/1": 0}.depth, nil)

	assert.Zero(t, b.excluded.Load())
}

// The same when the pod's last model leaves the cache: the sweep no longer lists it anywhere.
func TestSweepLoadOutliers_PodOfARemovedModelIsLifted(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"test-model": {pod1, pod2, pod3}}
	b.sweepLoadOutliers(src, loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 100}.depth, nil)
	require.Equal(t, int64(1), b.excluded.Load())

	b.sweepLoadOutliers(fakePods{}, loadTable{}.depth, nil)

	assert.Zero(t, b.excluded.Load())
}

// Only a pod the cache no longer lists is lifted. One that is still there keeps its exclusion
// however the sweep treats it: a quarantined pod and a pod that is not ready are left out of
// scoring, but they have not left the fleet. A pod served under two models stays while either
// lists it.
func TestSweepLoadOutliers_PodsStillInTheFleetKeepTheirLoadExclusion(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	quarantined := blacklistTestPod("quarantined")
	notReady := blacklistTestPod("not-ready")
	shared := blacklistTestPod("shared")
	for _, pod := range []*v1.Pod{quarantined, notReady, shared} {
		b.SetLoadExcluded(pod, true)
	}
	failDead(&b, quarantined, podProbeFailureIterations)
	require.True(t, b.IsQuarantined(quarantined))
	notReady.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	require.Equal(t, int64(3), b.excluded.Load())
	// shared is served under model-b only, and model-b has too few pods to be scored.
	src := fakePods{
		"model-a": {pod1, pod2, pod3, quarantined, notReady},
		"model-b": {shared},
	}

	b.sweepLoadOutliers(src, func(pod *v1.Pod, _ string) (float64, bool) { return 20, true }, nil)

	assert.Equal(t, int64(2), b.excluded.Load(), "only shared, which has a verdict, is lifted")
	for _, pod := range []*v1.Pod{quarantined, notReady} {
		state := failureStateFor(t, &b, pod)
		state.mu.RLock()
		assert.True(t, state.loadExcluded, pod.Name)
		state.mu.RUnlock()
	}
}

// brokenPods lists its models but fails to list the pods of one of them.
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

// A model whose pods cannot be listed leaves those pods unknown, not departed: the sweep must
// not lift an exclusion on the strength of a listing that failed.
func TestSweepLoadOutliers_UnlistedModelDoesNotMakePodsDeparted(t *testing.T) {
	var b PodBlacklist
	pod1, pod2, pod3 := blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3")
	src := fakePods{"model-a": {pod1, pod2, pod3}, "model-b": {}}
	b.sweepLoadOutliers(src, loadTable{"model-a/1": 20, "model-a/2": 20, "model-a/3": 100}.depth, nil)
	require.True(t, b.IsBlacklisted(pod3))

	// pod3 is not listed under model-a any more, but model-b's listing fails this time.
	b.sweepLoadOutliers(brokenPods{fakePods: fakePods{"model-a": {pod1, pod2}, "model-b": {pod3}}, broken: "model-b"},
		loadTable{"model-a/1": 20, "model-a/2": 20}.depth, nil)
	assert.True(t, b.IsBlacklisted(pod3), "pod3 may be among model-b's pods")

	// The next sweep lists everything, and pod3 is still gone.
	b.sweepLoadOutliers(fakePods{"model-a": {pod1, pod2}, "model-b": {}}, loadTable{"model-a/1": 20, "model-a/2": 20}.depth, nil)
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
