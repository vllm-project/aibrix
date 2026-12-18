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

// Package metrics holds the Prometheus metrics of the stormservice and roleset
// controllers. It imports neither controller package, so both can import it.
package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/vllm-project/aibrix/pkg/constants"
)

// State label values shared by the replica gauges.
const (
	StateDesired     = "desired"
	StateReady       = "ready"
	StateUnavailable = "unavailable"
)

var (
	// StormServiceRoleSetReplicas counts a StormService's RoleSets by state. It
	// counts RoleSets, not Pods; RoleSetRolePodReplicas counts the replicas of
	// one role inside a RoleSet.
	StormServiceRoleSetReplicas = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "stormservice_roleset_replicas",
			Help:      "RoleSets of a StormService by state: desired (spec.replicas), ready, and unavailable (desired minus ready, at least 0)",
		},
		[]string{"namespace", "name", "state"},
	)

	// RoleSetRolePodReplicas counts the replicas of one role in a RoleSet by
	// state: Pods, or PodSets for a role whose podGroupSize is above 1.
	RoleSetRolePodReplicas = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "roleset_role_pod_replicas",
			Help:      "Replicas of a role in a RoleSet by state: desired (the role's replicas), ready, and unavailable (desired minus ready, at least 0)",
		},
		[]string{"namespace", "roleset", "role", "state"},
	)

	// RoleSetRoleInPlaceFallbackTotal counts in-place rollouts that fell back to
	// recreating Pods. reason_class is one of a fixed set of values, never the
	// free-text reason, which can contain Pod names.
	RoleSetRoleInPlaceFallbackTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "roleset_role_inplace_fallback_total",
			Help:      "In-place rollouts of a role that fell back to Pod recreation, by reason class",
		},
		[]string{"namespace", "roleset", "role", "reason_class"},
	)

	// StormServiceRolloutDuration observes how long a StormService took to
	// become Ready again after it stopped being Ready.
	StormServiceRolloutDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "stormservice_rollout_duration_seconds",
			Help:      "Seconds from a StormService leaving the Ready condition until it is Ready again",
			Buckets:   prometheus.DefBuckets,
		},
		[]string{"namespace", "name", "strategy"},
	)
)

// roleSetRoles remembers which roles of each RoleSet have replica series, so
// that a role removed from the spec loses its series.
var (
	roleSetRolesMu sync.Mutex
	roleSetRoles   = map[string]map[string]struct{}{}
)

func init() {
	metrics.Registry.MustRegister(
		StormServiceRoleSetReplicas,
		RoleSetRolePodReplicas,
		RoleSetRoleInPlaceFallbackTotal,
		StormServiceRolloutDuration,
	)
}

func unavailable(desired, ready int32) int32 {
	if ready >= desired {
		return 0
	}
	return desired - ready
}

// SetStormServiceRoleSets sets the replica series of one StormService.
func SetStormServiceRoleSets(namespace, name string, desired, ready int32) {
	StormServiceRoleSetReplicas.WithLabelValues(namespace, name, StateDesired).Set(float64(desired))
	StormServiceRoleSetReplicas.WithLabelValues(namespace, name, StateReady).Set(float64(ready))
	StormServiceRoleSetReplicas.WithLabelValues(namespace, name, StateUnavailable).Set(float64(unavailable(desired, ready)))
}

// ClearStormService drops every series of a StormService that no longer exists.
func ClearStormService(namespace, name string) {
	labels := prometheus.Labels{"namespace": namespace, "name": name}
	StormServiceRoleSetReplicas.DeletePartialMatch(labels)
	StormServiceRolloutDuration.DeletePartialMatch(labels)
}

func roleSetKey(namespace, roleSet string) string {
	return namespace + "/" + roleSet
}

// SetRoleSetRolePods sets the replica series of one role in a RoleSet.
func SetRoleSetRolePods(namespace, roleSet, role string, desired, ready int32) {
	RoleSetRolePodReplicas.WithLabelValues(namespace, roleSet, role, StateDesired).Set(float64(desired))
	RoleSetRolePodReplicas.WithLabelValues(namespace, roleSet, role, StateReady).Set(float64(ready))
	RoleSetRolePodReplicas.WithLabelValues(namespace, roleSet, role, StateUnavailable).Set(float64(unavailable(desired, ready)))

	roleSetRolesMu.Lock()
	defer roleSetRolesMu.Unlock()
	key := roleSetKey(namespace, roleSet)
	if roleSetRoles[key] == nil {
		roleSetRoles[key] = map[string]struct{}{}
	}
	roleSetRoles[key][role] = struct{}{}
}

// PruneRoleSetRoles drops the series of roles that are no longer in the
// RoleSet's spec. roles is the full list of role names in the spec.
func PruneRoleSetRoles(namespace, roleSet string, roles []string) {
	keep := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		keep[role] = struct{}{}
	}

	roleSetRolesMu.Lock()
	defer roleSetRolesMu.Unlock()
	key := roleSetKey(namespace, roleSet)
	for role := range roleSetRoles[key] {
		if _, ok := keep[role]; ok {
			continue
		}
		labels := prometheus.Labels{"namespace": namespace, "roleset": roleSet, "role": role}
		RoleSetRolePodReplicas.DeletePartialMatch(labels)
		RoleSetRoleInPlaceFallbackTotal.DeletePartialMatch(labels)
		delete(roleSetRoles[key], role)
	}
}

// ClearRoleSet drops every series of a RoleSet that no longer exists.
func ClearRoleSet(namespace, roleSet string) {
	labels := prometheus.Labels{"namespace": namespace, "roleset": roleSet}
	RoleSetRolePodReplicas.DeletePartialMatch(labels)
	RoleSetRoleInPlaceFallbackTotal.DeletePartialMatch(labels)

	roleSetRolesMu.Lock()
	defer roleSetRolesMu.Unlock()
	delete(roleSetRoles, roleSetKey(namespace, roleSet))
}
