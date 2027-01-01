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

package util

import (
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/constants"
)

// resetInflightRejections clears the package state and the default registry
// so each test registers the counter from scratch.
func resetInflightRejections(t *testing.T) {
	t.Helper()
	clear := func() {
		if inflightRejections != nil {
			prometheus.Unregister(inflightRejections)
		}
		inflightRejectionsOnce = sync.Once{}
		inflightRejections = nil
	}
	clear()
	t.Cleanup(clear)
}

func TestRecordInflightRejectionCountsByModelAndScope(t *testing.T) {
	resetInflightRejections(t)

	RecordInflightRejection("model-a", InflightScopeCandidates)
	RecordInflightRejection("model-a", InflightScopeCandidates)
	RecordInflightRejection("model-a", InflightScopeFleet)
	RecordInflightRejection("model-b", InflightScopeFleet)

	require.NotNil(t, inflightRejections)
	assert.Equal(t, 2.0, testutil.ToFloat64(inflightRejections.WithLabelValues("model-a", InflightScopeCandidates)))
	assert.Equal(t, 1.0, testutil.ToFloat64(inflightRejections.WithLabelValues("model-a", InflightScopeFleet)))
	assert.Equal(t, 1.0, testutil.ToFloat64(inflightRejections.WithLabelValues("model-b", InflightScopeFleet)))
	assert.Equal(t, 3, testutil.CollectAndCount(inflightRejections))
}

// If a counter with the same name and labels is already on the default
// registry, the existing collector is reused rather than dropping the metric.
func TestRecordInflightRejectionReusesAlreadyRegisteredCounter(t *testing.T) {
	resetInflightRejections(t)

	existing := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.AibrixSubsystemName,
			Name:      "routing_inflight_rejections_total",
			Help:      "Requests rejected because every pod considered was at the per-replica inflight cap, by whether the cap was checked on the candidate set or on every ready pod",
		},
		[]string{"model", "scope"},
	)
	require.NoError(t, prometheus.Register(existing))
	t.Cleanup(func() { prometheus.Unregister(existing) })

	RecordInflightRejection("model-a", InflightScopeFleet)
	RecordInflightRejection("model-a", InflightScopeFleet)

	assert.Same(t, existing, inflightRejections)
	assert.Equal(t, 2.0, testutil.ToFloat64(existing.WithLabelValues("model-a", InflightScopeFleet)))
}
