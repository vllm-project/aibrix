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
	"strconv"
	"time"

	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
)

// Exclusion reasons for GatewayPodBlacklistExclusionsTotal.
const (
	excludeProbeDead       = "probe_dead"
	excludeProbeDegraded   = "probe_degraded"
	excludeLoadOutlier     = "load_outlier"
	excludeFlakyReAdd      = "flaky_readd"
	excludeRequestFailures = "request_failures"
	// Track repeat blocks separately because one failure during probation blocks the pod again.
	excludeRequestFailuresProbation = "request_failures_probation"
)

// Outcomes for GatewayPodBlacklistRequestFailuresTotal.
const (
	failureCounted = "counted"
	// Ignore in-flight failures from an already excluded pod.
	failureIgnored = "ignored"
)

// Recovery reasons for GatewayPodBlacklistRecoveriesTotal.
const (
	recoverProbeHealthy = "probe_healthy"
	recoverLoadNormal   = "load_recovered"
)

// Label by model to avoid creating new time series on pod churn.
func emitPodBlacklistCounter(metric string, pod *v1.Pod, label, value string) {
	model := pod.Labels[constants.ModelLabelName]
	metrics.EmitMetricToPrometheus(&types.RoutingContext{Model: model}, nil, metric,
		&metrics.SimpleMetricValue{Value: 1}, map[string]string{label: value})
}

func emitExclusion(pod *v1.Pod, reason string) {
	emitPodBlacklistCounter(metrics.GatewayPodBlacklistExclusionsTotal, pod, "reason", reason)
}

// Only emit statuses accepted by IsPodFailureStatus.
func emitRequestFailure(pod *v1.Pod, status int, outcome string) {
	model := pod.Labels[constants.ModelLabelName]
	metrics.EmitMetricToPrometheus(&types.RoutingContext{Model: model}, nil, metrics.GatewayPodBlacklistRequestFailuresTotal,
		&metrics.SimpleMetricValue{Value: 1}, map[string]string{"status": strconv.Itoa(status), "outcome": outcome})
}

func emitRecovery(pod *v1.Pod, reason string) {
	emitPodBlacklistCounter(metrics.GatewayPodBlacklistRecoveriesTotal, pod, "reason", reason)
}

func emitProbeVerdict(pod *v1.Pod, result ProbeResult) {
	verdict := "healthy"
	switch result {
	case ProbeDegraded:
		verdict = "degraded"
	case ProbeDead:
		verdict = "dead"
	}
	emitPodBlacklistCounter(metrics.GatewayPodBlacklistProbeTotal, pod, "verdict", verdict)
}

// The gauge excludes expired blocks even if the routing counter still counts them.
func (b *PodBlacklist) countExcludedNow(now time.Time) int64 {
	var n int64
	b.pods.Range(func(_, v any) bool {
		state, ok := v.(*podFailureState)
		if !ok {
			return true
		}
		state.mu.RLock()
		if state.blocksLocked(now) {
			n++
		}
		state.mu.RUnlock()
		return true
	})
	return n
}

func (b *PodBlacklist) publishExcludedPods() {
	metrics.EmitMetricToPrometheus(&types.RoutingContext{}, nil, metrics.GatewayPodBlacklistExcludedPods,
		&metrics.SimpleMetricValue{Value: float64(b.countExcludedNow(time.Now()))}, nil)
}
