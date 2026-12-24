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

package installation

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestControllerManagerResourceMetricsRBAC(t *testing.T) {
	t.Run("kustomize", func(t *testing.T) {
		if _, err := exec.LookPath("kubectl"); err != nil {
			t.Skip("kubectl not found in PATH")
		}
		checkResourceMetricsRBAC(t, renderKustomize(t, "../../../config/rbac/controller-manager"))
	})
	t.Run("helm", func(t *testing.T) {
		if _, err := exec.LookPath("helm"); err != nil {
			t.Skip("helm not found in PATH")
		}
		output, err := exec.Command("helm", "template", "aibrix", "../../../dist/chart",
			"--namespace", "aibrix-system", "--show-only", "templates/controller-manager/rbac.yaml").CombinedOutput()
		require.NoError(t, err, "%s", output)
		checkResourceMetricsRBAC(t, decodeObjects(t, output))
	})
}

func checkResourceMetricsRBAC(t *testing.T, objects []unstructured.Unstructured) {
	t.Helper()
	var role rbacv1.ClusterRole
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(
		objectOfKind(t, objects, "ClusterRole").Object, &role))
	require.True(t, ruleAllows(role.Rules, "metrics.k8s.io", "pods", "get"),
		"ClusterRole %s must allow KPA and APA to get pods.metrics.k8s.io", role.Name)
}
