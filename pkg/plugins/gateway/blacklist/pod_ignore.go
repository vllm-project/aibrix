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
	"strings"

	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	ctrlconstants "github.com/vllm-project/aibrix/pkg/controller/constants"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
)

// ignoredPod reports whether the blacklist leaves pod alone. Three kinds of pod
// are left alone, because a pod-level verdict about them would be wrong:
//
//   - A pod with no HTTP server: a worker of a multi-node tensor-parallel group
//     (a stormservice.orchestration.aibrix.ai/pod-group-index other than "0").
//     Nothing is routed to it, and a probe would find it dead.
//   - A pod that carries a ModelClaim binding (a route.claim.model.aibrix.ai/
//     annotation). A warm pod runs one engine per claimed model, each on its
//     own port, so a verdict about the pod would mix engines: one dead engine
//     would take the healthy ones on the same pod out of routing.
//   - A pod created by a StormService (the storm-service-name label the
//     StormService controller puts on every pod it renders) that is not a
//     prefill, decode or encode pod.
//
// The prefill, decode and encode pods of a disaggregated deployment (PD or
// E+PD) are tracked, whoever created them, but only by the probe sweep and the
// request-failure source: the load-outlier sweep and the flaky re-add hold leave
// them alone (loadScored, OnPodFlakyReAdd). Routing keeps the RoleSets whole:
// a PD request ignores the blacklist when the pods it leaves give the PD router
// no RoleSet to route to (the gateway's excludeBlacklistedPD), and an excluded
// encoder only means the serving pod encodes the media itself.
//
// The blacklist never records a verdict for an ignored pod, never creates an
// entry for it, and the background sweeps neither probe nor score it. Allow
// therefore always admits it. A nil pod is not ignored; callers guard nil
// themselves.
func ignoredPod(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	if !pd.IsPodWithHTTPServer(pod) {
		return true
	}
	for key := range pod.Annotations {
		if strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			return true
		}
	}
	if isPDRolePod(pod) {
		return false
	}
	_, storm := pod.Labels[ctrlconstants.StormServiceNameLabelKey]
	return storm
}

// isPDRolePod reports whether pod is the prefill, decode or encode leg of a
// disaggregated (PD, or E+PD) deployment, by the same role label the PD router
// groups pods by.
func isPDRolePod(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	switch pod.Labels[pd.RoleLabel] {
	case pd.RolePrefill, pd.RoleDecode, encode.Role:
		return true
	}
	return false
}

// withoutIgnored drops the pods ignoredPod reports. The result shares pods'
// backing array; pods must not be used afterwards, and must not be a slice
// another reader holds (the sweeps pass a freshly filtered copy).
func withoutIgnored(pods []*v1.Pod) []*v1.Pod {
	kept := pods[:0]
	for _, pod := range pods {
		if !ignoredPod(pod) {
			kept = append(kept, pod)
		}
	}
	return kept
}

// loadScored reports whether the load-outlier sweep scores pod: every pod the
// blacklist tracks except the prefill, decode and encode pods of a disaggregated
// deployment. Their loads follow their role and the prompt-length bucket their
// RoleSet is sized for, not their health, so a running+waiting count well above
// their peers is not a sign of a sick pod. They are not peers either.
func loadScored(pod *v1.Pod) bool {
	return !ignoredPod(pod) && !isPDRolePod(pod)
}

// withoutLoadUnscored drops the pods loadScored rejects. The result shares pods'
// backing array, as withoutIgnored's does.
func withoutLoadUnscored(pods []*v1.Pod) []*v1.Pod {
	kept := pods[:0]
	for _, pod := range pods {
		if loadScored(pod) {
			kept = append(kept, pod)
		}
	}
	return kept
}
