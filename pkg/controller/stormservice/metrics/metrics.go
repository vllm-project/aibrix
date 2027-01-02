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
	"k8s.io/apimachinery/pkg/types"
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

// states are the values of the state label.
var states = []string{StateDesired, StateReady, StateUnavailable}

// ReplicaCounts are the desired and the ready replicas of a role.
type ReplicaCounts struct {
	Desired int32
	Ready   int32
}

// roleSetSeries is what the role gauge holds for one RoleSet: the stormservice
// label value and the roles with series.
type roleSetSeries struct {
	stormService string
	roles        map[string]ReplicaCounts
}

var (
	roleSetsMu sync.Mutex
	roleSets   = map[types.NamespacedName]roleSetSeries{}
)

func init() {
	metrics.Registry.MustRegister(
		StormServiceRoleSetReplicas,
		RoleSetRoleReplicas,
	)
}

// setStates sets the series of every state. labels are the values of the labels
// before state.
func setStates(gauge *prometheus.GaugeVec, counts ReplicaCounts, labels ...string) {
	gauge.WithLabelValues(append(labels, StateDesired)...).Set(float64(counts.Desired))
	gauge.WithLabelValues(append(labels, StateReady)...).Set(float64(counts.Ready))
	gauge.WithLabelValues(append(labels, StateUnavailable)...).Set(float64(max(counts.Desired-counts.Ready, 0)))
}

// deleteStates drops the series that setStates sets for the same labels.
func deleteStates(gauge *prometheus.GaugeVec, labels ...string) {
	for _, state := range states {
		gauge.DeleteLabelValues(append(labels, state)...)
	}
}

// SetStormServiceRoleSets sets the replica series of one StormService.
func SetStormServiceRoleSets(namespace, name string, desired, ready int32) {
	setStates(StormServiceRoleSetReplicas, ReplicaCounts{Desired: desired, Ready: ready}, namespace, name)
}

// ClearStormService drops the series of a StormService that no longer exists.
func ClearStormService(namespace, name string) {
	deleteStates(StormServiceRoleSetReplicas, namespace, name)
}

// SetRoleSetRoles sets the replica series of a RoleSet. roles holds every role
// in its spec; the series of other roles are dropped. stormService is the
// RoleSet's StormService, or "" for a standalone RoleSet.
func SetRoleSetRoles(namespace, stormService, roleSet string, roles map[string]ReplicaCounts) {
	roleSetsMu.Lock()
	defer roleSetsMu.Unlock()
	key := types.NamespacedName{Namespace: namespace, Name: roleSet}
	last := roleSets[key]
	for role := range last.roles {
		if _, ok := roles[role]; !ok || last.stormService != stormService {
			deleteStates(RoleSetRoleReplicas, namespace, last.stormService, roleSet, role)
		}
	}
	for role, counts := range roles {
		setStates(RoleSetRoleReplicas, counts, namespace, stormService, roleSet, role)
	}
	roleSets[key] = roleSetSeries{stormService: stormService, roles: roles}
}

// ClearRoleSet drops every series of a RoleSet that no longer exists.
func ClearRoleSet(namespace, roleSet string) {
	roleSetsMu.Lock()
	defer roleSetsMu.Unlock()
	key := types.NamespacedName{Namespace: namespace, Name: roleSet}
	last := roleSets[key]
	for role := range last.roles {
		deleteStates(RoleSetRoleReplicas, namespace, last.stormService, roleSet, role)
	}
	delete(roleSets, key)
}
