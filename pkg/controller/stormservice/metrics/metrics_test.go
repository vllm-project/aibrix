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
	StormServiceRolloutDuration.WithLabelValues("ns", "gone", "RollingUpdate").Observe(4)
	StormServiceRolloutDuration.WithLabelValues("ns", "kept", "RollingUpdate").Observe(4)

	ClearStormService("ns", "gone")

	assert.Equal(t, 3, testutil.CollectAndCount(StormServiceRoleSetReplicas))
	assert.Equal(t, 1, testutil.CollectAndCount(StormServiceRolloutDuration))
	assert.Equal(t, 1.0, testutil.ToFloat64(StormServiceRoleSetReplicas.WithLabelValues("ns", "kept", StateUnavailable)))
}

func TestPruneRoleSetRolesDropsRemovedRoles(t *testing.T) {
	t.Cleanup(func() { ClearRoleSet("ns", "rs") })

	SetRoleSetRolePods("ns", "rs", "prefill", 2, 2)
	SetRoleSetRolePods("ns", "rs", "decode", 4, 1)
	RoleSetRoleInPlaceFallbackTotal.WithLabelValues("ns", "rs", "decode", "no_image_diff").Inc()
	RoleSetRoleInPlaceFallbackTotal.WithLabelValues("ns", "rs", "prefill", "no_image_diff").Inc()
	assert.Equal(t, 3.0, testutil.ToFloat64(RoleSetRolePodReplicas.WithLabelValues("ns", "rs", "decode", StateUnavailable)))

	// decode was removed from the spec.
	PruneRoleSetRoles("ns", "rs", []string{"prefill"})

	assert.Equal(t, 3, testutil.CollectAndCount(RoleSetRolePodReplicas))
	assert.Equal(t, 1, testutil.CollectAndCount(RoleSetRoleInPlaceFallbackTotal))
	assert.Equal(t, 2.0, testutil.ToFloat64(RoleSetRolePodReplicas.WithLabelValues("ns", "rs", "prefill", StateReady)))
}

func TestClearRoleSetDropsOnlyItsSeries(t *testing.T) {
	t.Cleanup(func() {
		ClearRoleSet("ns", "gone")
		ClearRoleSet("ns", "kept")
	})

	SetRoleSetRolePods("ns", "gone", "decode", 1, 1)
	SetRoleSetRolePods("ns", "kept", "decode", 1, 0)
	RoleSetRoleInPlaceFallbackTotal.WithLabelValues("ns", "gone", "decode", "other").Inc()

	ClearRoleSet("ns", "gone")

	assert.Equal(t, 3, testutil.CollectAndCount(RoleSetRolePodReplicas))
	assert.Equal(t, 0, testutil.CollectAndCount(RoleSetRoleInPlaceFallbackTotal))
	assert.Equal(t, 1.0, testutil.ToFloat64(RoleSetRolePodReplicas.WithLabelValues("ns", "kept", "decode", StateUnavailable)))
}
