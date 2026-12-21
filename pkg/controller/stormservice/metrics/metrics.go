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
	// StormServiceRoleSetReplicas counts a StormService's RoleSets by state.
	StormServiceRoleSetReplicas = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "stormservice_roleset_replicas",
			Help:      "RoleSets of a StormService by state: desired (spec.replicas), ready, and unavailable (desired minus ready, at least 0)",
		},
		[]string{"namespace", "name", "state"},
	)

	// RoleSetRoleReplicas counts the replicas of one role in a RoleSet by
	// state. A replica is a Pod, or a PodSet when the role's podGroupSize is
	// above 1. stormservice is empty for a RoleSet that no StormService owns.
	RoleSetRoleReplicas = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "roleset_role_replicas",
			Help:      "Replicas (Pods, or PodSets when podGroupSize > 1) of a role in a RoleSet by state: desired (the role's replicas), ready, and unavailable (desired minus ready, at least 0)",
		},
		[]string{"namespace", "stormservice", "roleset", "role", "state"},
	)
)

// roleSetSeries is what the role gauge holds for one RoleSet: the stormservice
// label value and the roles with series.
type roleSetSeries struct {
	stormService string
	roles        map[string]struct{}
}

var (
	roleSetsMu sync.Mutex
	roleSets   = map[string]*roleSetSeries{}
)

func init() {
	metrics.Registry.MustRegister(
		StormServiceRoleSetReplicas,
		RoleSetRoleReplicas,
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

// ClearStormService drops the series of a StormService that no longer exists.
func ClearStormService(namespace, name string) {
	StormServiceRoleSetReplicas.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
}

func roleSetKey(namespace, roleSet string) string {
	return namespace + "/" + roleSet
}

// SetRoleSetRole sets the replica series of one role in a RoleSet. stormService
// is the RoleSet's StormService, or "" for a standalone RoleSet.
func SetRoleSetRole(namespace, stormService, roleSet, role string, desired, ready int32) {
	roleSetsMu.Lock()
	defer roleSetsMu.Unlock()
	key := roleSetKey(namespace, roleSet)
	s := roleSets[key]
	if s != nil && s.stormService != stormService {
		// The RoleSet's StormService label changed: drop the series that
		// carry the old value.
		RoleSetRoleReplicas.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "roleset": roleSet})
		s = nil
	}
	if s == nil {
		s = &roleSetSeries{stormService: stormService, roles: map[string]struct{}{}}
		roleSets[key] = s
	}
	s.roles[role] = struct{}{}

	RoleSetRoleReplicas.WithLabelValues(namespace, stormService, roleSet, role, StateDesired).Set(float64(desired))
	RoleSetRoleReplicas.WithLabelValues(namespace, stormService, roleSet, role, StateReady).Set(float64(ready))
	RoleSetRoleReplicas.WithLabelValues(namespace, stormService, roleSet, role, StateUnavailable).Set(float64(unavailable(desired, ready)))
}

// PruneRoleSetRoles drops the series of roles that are no longer in the
// RoleSet's spec. roles is the full list of role names in the spec.
func PruneRoleSetRoles(namespace, roleSet string, roles []string) {
	keep := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		keep[role] = struct{}{}
	}

	roleSetsMu.Lock()
	defer roleSetsMu.Unlock()
	s := roleSets[roleSetKey(namespace, roleSet)]
	if s == nil {
		return
	}
	for role := range s.roles {
		if _, ok := keep[role]; ok {
			continue
		}
		RoleSetRoleReplicas.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "roleset": roleSet, "role": role})
		delete(s.roles, role)
	}
}

// ClearRoleSet drops every series of a RoleSet that no longer exists.
func ClearRoleSet(namespace, roleSet string) {
	roleSetsMu.Lock()
	defer roleSetsMu.Unlock()
	RoleSetRoleReplicas.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "roleset": roleSet})
	delete(roleSets, roleSetKey(namespace, roleSet))
}
