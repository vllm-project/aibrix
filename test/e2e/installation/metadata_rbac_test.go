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

// metadataServiceBatchJobPermissions lists the API calls K8sJobRuntime
// (python/aibrix/aibrix/batch/job_driver/runtime/k8s_job.py) makes as the
// metadata service. read_namespaced_job_status needs the jobs/status
// subresource, which a rule on jobs alone does not cover.
var metadataServiceBatchJobPermissions = []struct{ resource, verb string }{
	{"jobs", "create"},
	{"jobs", "patch"},
	{"jobs", "delete"},
	{"jobs/status", "get"},
}

func TestMetadataServiceBatchJobRBAC(t *testing.T) {
	t.Run("kustomize", func(t *testing.T) {
		if _, err := exec.LookPath("kubectl"); err != nil {
			t.Skip("kubectl not found in PATH, skipping Kustomize render test")
		}
		checkMetadataServiceBatchJobRBAC(t, renderKustomize(t, "../../../config/metadata"))
	})
	t.Run("helm", func(t *testing.T) {
		if _, err := exec.LookPath("helm"); err != nil {
			t.Skip("helm not found in PATH, skipping Helm render test")
		}
		output, err := exec.Command("helm", "template", "aibrix", "../../../dist/chart",
			"--namespace", "aibrix-system", "--show-only", "templates/metadata-service/rbac.yaml").CombinedOutput()
		require.NoError(t, err, "%s", output)
		checkMetadataServiceBatchJobRBAC(t, decodeObjects(t, output))
	})
}

func checkMetadataServiceBatchJobRBAC(t *testing.T, objects []unstructured.Unstructured) {
	t.Helper()
	var role rbacv1.ClusterRole
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(
		objectOfKind(t, objects, "ClusterRole").Object, &role))
	for _, p := range metadataServiceBatchJobPermissions {
		require.True(t, ruleAllows(role.Rules, "batch", p.resource, p.verb),
			"ClusterRole %s must allow %s on batch %s", role.Name, p.verb, p.resource)
	}
}

func ruleAllows(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, rule := range rules {
		if matches(rule.APIGroups, group) && matches(rule.Resources, resource) && matches(rule.Verbs, verb) {
			return true
		}
	}
	return false
}

func matches(values []string, want string) bool {
	for _, v := range values {
		if v == want || v == rbacv1.ResourceAll {
			return true
		}
	}
	return false
}
