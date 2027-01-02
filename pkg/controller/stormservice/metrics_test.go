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

package stormservice

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
)

func TestOrchestrationCollector(t *testing.T) {
	rs := &api.RoleSet{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "standalone"}}
	rs.Status.Roles = []api.RoleStatus{{Name: "prefill", UpdatedReplicas: 1, UpdatedReadyReplicas: 1}}
	service := &api.StormService{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "demo"}}
	group := &api.PodSet{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "pair", Labels: map[string]string{constants.RoleSetNameLabelKey: rs.Name, constants.RoleNameLabelKey: "prefill"}}}
	group.Status = api.PodSetStatus{Phase: api.PodSetPhaseReady, ReadyPods: 2, TotalPods: 2}
	elected := make(chan struct{})
	c := &orchestrationCollector{reader: fake.NewClientBuilder().WithScheme(newIndexTestScheme(t)).WithObjects(rs, service, group).Build(), elected: elected}
	require.Zero(t, testutil.CollectAndCount(c))
	close(elected)
	require.Equal(t, 11, testutil.CollectAndCount(c))
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(`
# HELP aibrix_workload_ready_condition Reported Ready condition (Unknown if absent).
# TYPE aibrix_workload_ready_condition gauge
aibrix_workload_ready_condition{kind="RoleSet",roleset="standalone",status="Unknown",stormservice="",workload_namespace="tenant"} 1
aibrix_workload_ready_condition{kind="StormService",roleset="",status="Unknown",stormservice="demo",workload_namespace="tenant"} 1
`), "aibrix_workload_ready_condition"))
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(`
# HELP aibrix_podset_pods Physical Pods reported by a PodSet.
# TYPE aibrix_podset_pods gauge
aibrix_podset_pods{phase="Ready",podset="pair",role="prefill",roleset="standalone",state="ready",stormservice="",workload_namespace="tenant"} 2
aibrix_podset_pods{phase="Ready",podset="pair",role="prefill",roleset="standalone",state="total",stormservice="",workload_namespace="tenant"} 2
`), "aibrix_podset_pods"))
}
