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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	ctrlconstants "github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
)

func stormServiceTestPod(name string) *v1.Pod {
	pod := blacklistTestPod(name)
	pod.Labels[ctrlconstants.StormServiceNameLabelKey] = "svc"
	return pod
}

func pdRoleTestPod(role string) func(name string) *v1.Pod {
	return func(name string) *v1.Pod {
		pod := blacklistTestPod(name)
		pod.Labels[pd.RoleLabel] = role
		return pod
	}
}

func modelClaimTestPod(name string) *v1.Pod {
	pod := blacklistTestPod(name)
	pod.Annotations = map[string]string{
		constants.ModelClaimPodAnnotationPrefix + "claim-a": `{"model":"test-model","port":9001,"state":"active"}`,
	}
	return pod
}

// Only the first node in a tensor-parallel group serves HTTP.
func tpWorkerTestPod(name string) *v1.Pod {
	pod := pdRoleTestPod(pd.RoleDecode)(name)
	pod.Labels[pd.PodGroupIndexLabel] = "1"
	return pod
}

func stormServicePDRoleTestPod(role string) func(name string) *v1.Pod {
	return func(name string) *v1.Pod {
		pod := pdRoleTestPod(role)(name)
		pod.Labels[ctrlconstants.StormServiceNameLabelKey] = "svc"
		return pod
	}
}

type podKind struct {
	name string
	pod  func(name string) *v1.Pod
}

// Use ordinary pods as controls for these skipped pod types.
var ignoredPodKinds = []podKind{
	{"stormservice", stormServiceTestPod},
	{"modelclaim", modelClaimTestPod},
	{"tp-worker", tpWorkerTestPod},
}

// PD roles follow the same policy regardless of their controller.
var pdRolePodKinds = []podKind{
	{"pd-prefill", pdRoleTestPod(pd.RolePrefill)},
	{"pd-decode", pdRoleTestPod(pd.RoleDecode)},
	{"pd-encode", pdRoleTestPod(encode.Role)},
	{"stormservice-prefill", stormServicePDRoleTestPod(pd.RolePrefill)},
	{"stormservice-decode", stormServicePDRoleTestPod(pd.RoleDecode)},
	{"stormservice-encode", stormServicePDRoleTestPod(encode.Role)},
}

func TestPodEligibility(t *testing.T) {
	withAnnotation := blacklistTestPod("1")
	withAnnotation.Annotations = map[string]string{"example.com/other": "x"}
	emptyStormLabel := blacklistTestPod("2")
	emptyStormLabel.Labels = map[string]string{ctrlconstants.StormServiceNameLabelKey: ""}

	assert.Equal(t, skipPod, eligibility(nil))
	assert.Equal(t, allPolicies, eligibility(blacklistTestPod("1")), "a plain pod is tracked")
	assert.Equal(t, allPolicies, eligibility(blacklistTestEnginePod("1", "vllm")), "an engine label alone does not make a pod ignored")
	assert.Equal(t, allPolicies, eligibility(withAnnotation), "an unrelated annotation does not make a pod ignored")
	assert.Equal(t, skipPod, eligibility(stormServiceTestPod("1")))
	assert.Equal(t, skipPod, eligibility(emptyStormLabel), "the label's presence marks the pod, whatever its value")
	assert.Equal(t, skipPod, eligibility(modelClaimTestPod("1")))
	assert.Equal(t, skipPod, eligibility(tpWorkerTestPod("1")), "a pod with no HTTP server is ignored")
	for _, kind := range pdRolePodKinds {
		assert.Equal(t, healthOnly, eligibility(kind.pod("1")), "%s: a prefill, decode or encode pod is tracked whoever created it", kind.name)
	}
	assert.Equal(t, allPolicies, eligibility(pdRoleTestPod("other")("1")), "a pod of another role is tracked")
	otherStormRole := stormServicePDRoleTestPod("other")("1")
	assert.Equal(t, skipPod, eligibility(otherStormRole), "a StormService pod of another role is still ignored")
	claimedDecode := pdRoleTestPod(pd.RoleDecode)("1")
	claimedDecode.Annotations = modelClaimTestPod("1").Annotations
	assert.Equal(t, skipPod, eligibility(claimedDecode), "a ModelClaim binding wins over a PD role")
}

func TestPDRolePods_AreJudgedByProbeAndRequestFailuresOnly(t *testing.T) {
	for _, kind := range pdRolePodKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Run("probe", func(t *testing.T) {
				b := &PodBlacklist{HealthCheck: alwaysUnhealthy}
				pod := kind.pod("1")
				for i := 0; i < podProbeFailureIterations && !b.IsBlacklisted(pod); i++ {
					b.RecordProbeResult(pod, ProbeDead, probeFailure)
				}
				assert.True(t, b.IsBlacklisted(pod))
				assert.Empty(t, b.FilterBlacklisted([]*v1.Pod{pod}))
			})
			t.Run("request failures", func(t *testing.T) {
				var b PodBlacklist
				b.SetRequestFailureThreshold(1)
				pod := kind.pod("1")
				assert.True(t, b.RecordResponse(pod, 503))
				assert.True(t, b.IsBlacklisted(pod))
			})
			t.Run("load", func(t *testing.T) {
				var b PodBlacklist
				pod := kind.pod("1")
				assert.False(t, b.SetLoadExcluded(pod, true), "a load verdict is not applied")
				assert.False(t, b.IsBlacklisted(pod))
				assert.Zero(t, b.tracked.Load())
			})
			t.Run("flaky re-add", func(t *testing.T) {
				var b PodBlacklist
				pod := kind.pod("1")
				b.OnPodFlakyReAdd(pod)
				assert.False(t, b.IsBlacklisted(pod), "a flaky re-add does not hold it")
				assert.Zero(t, b.tracked.Load())
			})
		})
	}
}

func TestFilterBlacklisted_KeepsIgnoredPods(t *testing.T) {
	b := &PodBlacklist{HealthCheck: alwaysUnhealthy}
	plain := blacklistTestPod("1")
	storm := stormServiceTestPod("2")
	claim := modelClaimTestPod("3")
	tripBreaker(b, plain)
	tripBreaker(b, storm)
	tripBreaker(b, claim)

	got := b.FilterBlacklisted([]*v1.Pod{plain, storm, claim})

	assert.Equal(t, []*v1.Pod{storm, claim}, got, "the tripped plain pod is dropped; the ignored pods are not")
	assert.Equal(t, int64(1), b.tracked.Load(), "only the plain pod has an entry")
}

func TestIgnoredPods_OtherEntryPointsCreateNoState(t *testing.T) {
	for _, kind := range ignoredPodKinds {
		t.Run(kind.name, func(t *testing.T) {
			b := &PodBlacklist{HealthCheck: alwaysUnhealthy}
			pod := kind.pod("1")

			assert.False(t, b.SetLoadExcluded(pod, true), "a load verdict is not applied")
			b.OnPodFlakyReAdd(pod)
			for i := 0; i < 2*podProbeFailureIterations; i++ {
				assert.False(t, b.RecordProbeResult(pod, ProbeDead, probeFailure), "a dead probe verdict is not applied")
			}

			assert.Zero(t, b.tracked.Load())
			assert.True(t, b.Allow(pod))
			assert.False(t, b.IsBlacklisted(pod))
			assert.False(t, b.IsQuarantined(pod))
		})
	}
}

func TestPodProbeTargets_SkipsIgnoredPods(t *testing.T) {
	plain := blacklistTestPod("1")
	src := fakePods{"test-model": {plain, stormServiceTestPod("2"), modelClaimTestPod("3"), tpWorkerTestPod("4")}}

	targets := (&PodBlacklist{}).podProbeTargets(src)

	require.Len(t, targets, 1)
	assert.Equal(t, plain, targets[0].pod)
}

func TestSweepPodProbes_NeverProbesOrBlacklistsIgnoredPods(t *testing.T) {
	plain := blacklistTestPod("1")
	storm := stormServiceTestPod("2")
	claim := modelClaimTestPod("3")
	var probesOfIgnored atomic.Int32
	b, src := newProbeSweep(func(addr string) bool {
		if !podIPIs("10.0.0.1")(addr) {
			probesOfIgnored.Add(1)
		}
		return false
	}, nil, map[string][]*v1.Pod{"test-model": {plain, storm, claim}})

	for i := 0; i < podProbeFailureIterations; i++ {
		b.sweepPodProbes(src)
	}

	assert.True(t, b.IsBlacklisted(plain), "control: the plain pod that stays dead is blacklisted")
	assert.True(t, b.IsQuarantined(plain))
	assert.Zero(t, probesOfIgnored.Load(), "no probe is sent to an ignored pod")
	for _, pod := range []*v1.Pod{storm, claim} {
		assert.True(t, b.Allow(pod))
		assert.False(t, b.IsBlacklisted(pod))
		assert.False(t, b.IsQuarantined(pod))
	}
}

func TestSweepLoadOutliers_IgnoredPodIsNeverExcluded(t *testing.T) {
	loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20, "test-model/4": 100, "test-model/5": 100}

	t.Run("control: the same load on a plain pod is excluded", func(t *testing.T) {
		var b PodBlacklist
		plainOutlier := blacklistTestPod("4")
		src := fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3"), plainOutlier}}

		b.sweepLoadOutliers(src, loads.depth, nil)

		assert.True(t, b.IsBlacklisted(plainOutlier))
	})

	for _, kind := range ignoredPodKinds {
		t.Run(kind.name, func(t *testing.T) {
			var b PodBlacklist
			ignoredOutlier := kind.pod("4")
			pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), blacklistTestPod("3"), ignoredOutlier}

			b.sweepLoadOutliers(fakePods{"test-model": pods}, loads.depth, nil)

			assert.False(t, b.IsBlacklisted(ignoredOutlier), "an ignored pod is not excluded however high its load")
			assert.Zero(t, b.tracked.Load())
			for _, pod := range pods[:3] {
				assert.False(t, b.IsBlacklisted(pod), "its peers are scored without it")
			}
		})
	}
}

// Ignored pods must affect neither the replica minimum nor the peer baseline.
func TestSweepLoadOutliers_IgnoredPodsAreNotPeers(t *testing.T) {
	t.Run("not counted toward the minimum replica count", func(t *testing.T) {
		var b PodBlacklist
		src := fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), stormServiceTestPod("3")}}

		b.sweepLoadOutliers(src, func(*v1.Pod, string) (float64, bool) {
			t.Error("load must not be read: two scorable pods are fewer than loadOutlierMinPods")
			return 0, false
		}, nil)

		assert.Zero(t, b.tracked.Load())
	})

	t.Run("not part of the baseline", func(t *testing.T) {
		// Including the two loads of 100 would hide the outlier.
		var b PodBlacklist
		loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 40, "test-model/4": 100, "test-model/5": 100}
		outlier := blacklistTestPod("3")
		src := fakePods{"test-model": {blacklistTestPod("1"), blacklistTestPod("2"), outlier, stormServiceTestPod("4"), modelClaimTestPod("5")}}

		b.sweepLoadOutliers(src, loads.depth, nil)

		assert.True(t, b.IsBlacklisted(outlier))
	})
}

func TestSweepLoadOutliers_PDRolePodsAreNeitherScoredNorPeers(t *testing.T) {
	for _, kind := range pdRolePodKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Run("not excluded however high its load", func(t *testing.T) {
				var b PodBlacklist
				rolePod := kind.pod("4")
				pods := []*v1.Pod{kind.pod("1"), kind.pod("2"), kind.pod("3"), rolePod}
				loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 20, "test-model/4": 100}

				b.sweepLoadOutliers(fakePods{"test-model": pods}, loads.depth, nil)

				assert.False(t, b.IsBlacklisted(rolePod))
				assert.Zero(t, b.tracked.Load())
			})
			t.Run("not part of the baseline", func(t *testing.T) {
				// The role pods would mask the outlier if counted as peers.
				var b PodBlacklist
				outlier := blacklistTestPod("3")
				pods := []*v1.Pod{blacklistTestPod("1"), blacklistTestPod("2"), outlier, kind.pod("4"), kind.pod("5")}
				loads := loadTable{"test-model/1": 20, "test-model/2": 20, "test-model/3": 40, "test-model/4": 100, "test-model/5": 100}

				b.sweepLoadOutliers(fakePods{"test-model": pods}, loads.depth, nil)

				assert.True(t, b.IsBlacklisted(outlier))
			})
		})
	}
}
