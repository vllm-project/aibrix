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

package modelwarmup

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	model "github.com/vllm-project/aibrix/api/model/v1alpha1"
)

func TestWarmupCollector(t *testing.T) {
	w, _, _, scheme := reconcileTestObjects(t, 1)
	w.Spec.Mode = ""
	w.Status = model.ModelWarmupStatus{Phase: model.ModelWarmupDegraded, DesiredNodes: 9, SucceededNodes: 1, FailedNodes: 8, OmittedTargetDetails: 8}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).Build()
	elected := make(chan struct{})
	c := &warmupCollector{reader: reader, elected: elected}
	require.Zero(t, testutil.CollectAndCount(c))
	close(elected)
	require.Zero(t, testutil.CollectAndCount(c, "aibrix_modelwarmup_start_timestamp_seconds", "aibrix_modelwarmup_completion_timestamp_seconds", "aibrix_modelwarmup_last_converged_timestamp_seconds"))
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(`
# HELP aibrix_modelwarmup_nodes Target nodes by status count. Desired includes all targets.
# TYPE aibrix_modelwarmup_nodes gauge
aibrix_modelwarmup_nodes{mode="Once",state="desired",warmup="warmup",workload_namespace="tenant"} 9
aibrix_modelwarmup_nodes{mode="Once",state="succeeded",warmup="warmup",workload_namespace="tenant"} 1
aibrix_modelwarmup_nodes{mode="Once",state="failed",warmup="warmup",workload_namespace="tenant"} 8
aibrix_modelwarmup_nodes{mode="Once",state="active",warmup="warmup",workload_namespace="tenant"} 0
`), "aibrix_modelwarmup_nodes"))
	ctx := context.Background()
	require.NoError(t, reader.Delete(ctx, w))
	require.Equal(t, 1, testutil.CollectAndCount(c))
	w.ResourceVersion = ""
	w.Spec.Mode = model.ModelWarmupModeContinuous
	now := metav1.Now()
	w.Status = model.ModelWarmupStatus{Phase: model.ModelWarmupReady, LastConvergedTime: &now}
	require.NoError(t, reader.Create(ctx, w))
	require.Equal(t, 1, testutil.CollectAndCount(c, "aibrix_modelwarmup_last_converged_timestamp_seconds"))
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(`
# HELP aibrix_modelwarmup_phase Current ModelWarmup phase (1 for the active phase).
# TYPE aibrix_modelwarmup_phase gauge
aibrix_modelwarmup_phase{mode="Continuous",phase="Ready",warmup="warmup",workload_namespace="tenant"} 1
`), "aibrix_modelwarmup_phase"))
}
