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

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
)

func TestSetStormServiceRoleSetsClampsUnavailable(t *testing.T) {
	t.Cleanup(func() { ClearStormService("ns", "svc") })

	SetStormServiceRoleSets("ns", "svc", 3, 1)
	assert.Equal(t, 3.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "svc", StateDesired)))
	assert.Equal(t, 1.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "svc", StateReady)))
	assert.Equal(t, 2.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "svc", StateUnavailable)))

	// Scaling in leaves more ready RoleSets than desired for a while.
	SetStormServiceRoleSets("ns", "svc", 1, 3)
	assert.Equal(t, 0.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "svc", StateUnavailable)))
}

func TestClearStormServiceDropsOnlyItsSeries(t *testing.T) {
	t.Cleanup(func() {
		ClearStormService("ns", "gone")
		ClearStormService("ns", "kept")
	})

	SetStormServiceRoleSets("ns", "gone", 2, 2)
	SetStormServiceRoleSets("ns", "kept", 2, 1)

	ClearStormService("ns", "gone")

	assert.Equal(t, 3, testutil.CollectAndCount(StormServiceRoleSetReplicas))
	assert.Equal(t, 1.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "kept", StateUnavailable)))
}

func TestSetRoleSetRoleMovesSeriesWhenTheStormServiceLabelChanges(t *testing.T) {
	t.Cleanup(func() { ClearRoleSet("ns", "rs") })

	SetRoleSetRole("ns", "svc", "rs", "prefill", 1, 1)
	SetRoleSetRole("ns", "svc", "rs", "decode", 2, 2)
	// The RoleSet lost its storm-service-name label.
	SetRoleSetRole("ns", "", "rs", "decode", 2, 1)

	assert.Equal(t, 3, testutil.CollectAndCount(RoleSetRoleReplicas))
	assert.Equal(t, 1.0, testutil.ToFloat64(RoleSetRoleReplicas.WithLabelValues("ns", "", "rs", "decode", StateUnavailable)))
}

func TestPruneRoleSetRolesDropsRemovedRoles(t *testing.T) {
	t.Cleanup(func() { ClearRoleSet("ns", "rs") })

	SetRoleSetRole("ns", "svc", "rs", "prefill", 2, 2)
	SetRoleSetRole("ns", "svc", "rs", "decode", 4, 1)
	assert.Equal(t, 3.0, testutil.ToFloat64(RoleSetRoleReplicas.WithLabelValues("ns", "svc", "rs", "decode", StateUnavailable)))

	// decode was removed from the spec.
	PruneRoleSetRoles("ns", "rs", []string{"prefill"})

	assert.Equal(t, 3, testutil.CollectAndCount(RoleSetRoleReplicas))
	assert.Equal(t, 2.0, testutil.ToFloat64(RoleSetRoleReplicas.WithLabelValues("ns", "svc", "rs", "prefill", StateReady)))
}

func TestClearRoleSetDropsOnlyItsSeries(t *testing.T) {
	t.Cleanup(func() {
		ClearRoleSet("ns", "gone")
		ClearRoleSet("ns", "kept")
	})

	SetRoleSetRole("ns", "svc", "gone", "decode", 1, 1)
	SetRoleSetRole("ns", "", "kept", "decode", 1, 0)

	ClearRoleSet("ns", "gone")

	assert.Equal(t, 3, testutil.CollectAndCount(RoleSetRoleReplicas))
	assert.Equal(t, 1.0, testutil.ToFloat64(RoleSetRoleReplicas.WithLabelValues("ns", "", "kept", "decode", StateUnavailable)))
}
