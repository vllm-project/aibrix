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
	"fmt"
	"strings"
	"testing"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Kept in package variables so that the compiler cannot drop the builds.
var benchmarkLabelNames, benchmarkLabelValues []string

// benchmarkEnv returns count environment variables, numbered from first. The
// name of variable k is "V", k in two digits, "_" and as many "X" as make it
// 5+(7k mod 20) characters long: every length from 5 to 24 occurs, among them
// 9, 12 and 18, the lengths of ROLE_NAME, ROLESET_NAME and ROLE_REPLICA_INDEX.
func benchmarkEnv(first, count int) []v1.EnvVar {
	env := make([]v1.EnvVar, 0, count)
	for k := first; k < first+count; k++ {
		name := fmt.Sprintf("V%02d_", k)
		name += strings.Repeat("X", 5+(7*k)%20-len(name))
		env = append(env, v1.EnvVar{Name: name, Value: "value"})
	}
	return env
}

// benchmarkPod returns the pod of BenchmarkPodMetricsScrape with containers
// that hold the given numbers of environment variables, each after the
// variables of roleEnv.
func benchmarkPod(labels map[string]string, roleEnv []v1.EnvVar, counts ...int) *v1.Pod {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bench", Namespace: "default", Labels: labels}}
	first := 0
	for i, count := range counts {
		env := append(append([]v1.EnvVar(nil), roleEnv...), benchmarkEnv(first, count)...)
		pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Name: fmt.Sprintf("c%d", i), Env: env})
		first += count
	}
	return pod
}

// BenchmarkBuildMetricLabels builds the labels of one export, with a model in
// the routing context and one extra, as most exports of a scrape have, on pods
// with and without an environment for the lookups of DefaultMetricLabels.
func BenchmarkBuildMetricLabels(b *testing.B) {
	modelLabel := map[string]string{constants.ModelLabelName: "model"}
	roleSetLabels := map[string]string{constants.ModelLabelName: "model", "role-name": "decode"}
	// The variables the RoleSet controller writes first into every container,
	// in its order.
	roleSetEnv := []v1.EnvVar{
		{Name: "STORM_SERVICE_NAME", Value: "storm"},
		{Name: "ROLESET_NAME", Value: "storm-roleset"},
		{Name: "ROLESET_INDEX", Value: "0"},
		{Name: "ROLE_NAME", Value: "decode"},
		{Name: "ROLE_TEMPLATE_HASH", Value: "5d8f7c9b6"},
		{Name: "ROLE_REPLICA_INDEX", Value: "0"},
	}
	ctx := &types.RoutingContext{Model: "model"}
	extras := map[string]string{"model_name": "model"}
	for _, bm := range []struct {
		name string
		pod  *v1.Pod
	}{
		{"no_containers", benchmarkPod(modelLabel, nil)},
		{"plain_50_env", benchmarkPod(modelLabel, nil, 17, 17, 16)},
		{"plain_100_env", benchmarkPod(modelLabel, nil, 34, 33, 33)},
		{"roleset_100_env", benchmarkPod(roleSetLabels, roleSetEnv, 34, 33, 33)},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchmarkLabelNames, benchmarkLabelValues = buildMetricLabels(bm.pod, ctx, extras)
			}
		})
	}
}
