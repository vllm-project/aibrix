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

// PD roles allow probes and request failures. Only ordinary pods use all policies.
type podScope uint8

const (
	skipPod podScope = iota
	healthOnly
	allPolicies
)

func eligibility(pod *v1.Pod) podScope {
	if pod == nil || !pd.IsPodWithHTTPServer(pod) {
		return skipPod
	}
	// ModelClaim pods can host independent engines with different health.
	for key := range pod.Annotations {
		if strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			return skipPod
		}
	}
	switch pod.Labels[pd.RoleLabel] {
	case pd.RolePrefill, pd.RoleDecode, encode.Role:
		return healthOnly
	}
	if _, storm := pod.Labels[ctrlconstants.StormServiceNameLabelKey]; storm {
		return skipPod
	}
	return allPolicies
}

// MetricModel returns the base model for metric sweeps. Adapter listings can
// share a pod, and quarantined pods have stale metrics.
func (b *PodBlacklist) MetricModel(pod *v1.Pod) (string, bool) {
	if eligibility(pod) != allPolicies || b.IsQuarantined(pod) {
		return "", false
	}
	return constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
}
