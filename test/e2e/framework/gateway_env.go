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

package e2eframework

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	// GatewayPluginsDeployment is the gateway-plugins Deployment config/test installs.
	GatewayPluginsDeployment = "aibrix-gateway-plugins"
	gatewayPluginsContainer  = "gateway-plugin"
	gatewayRolloutTimeout    = 5 * time.Minute
)

// SetGatewayEnvForTest sets env on the gateway-plugins container for the rest of the test and
// waits for the rollout. When the test ends it puts the container's env back as it was and
// waits for that rollout too, including the old replicas' exit, so the gateway's in-memory state
// (a pod blacklist, say) does not outlive the test. The new replicas may still be warming up their
// pod caches and routes when it returns: a test that is followed by one with no warmup of its own
// registers a routing wait with t.Cleanup before calling this, so it runs after the restore.
//
// It restarts every gateway replica, so it must not run alongside another e2e test: the suite
// runs its packages one at a time, and a test that calls it must not be parallel.
func SetGatewayEnvForTest(t *testing.T, client kubernetes.Interface, env map[string]string) {
	t.Helper()
	namespace := LoadConfig().GatewayNamespace
	original, err := updateGatewayEnv(context.Background(), client, namespace,
		func(current []corev1.EnvVar) []corev1.EnvVar {
			return MergeEnv(current, env)
		})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := updateGatewayEnv(context.Background(), client, namespace, func([]corev1.EnvVar) []corev1.EnvVar {
			return original
		})
		if err != nil {
			t.Errorf("restore gateway env: %v", err)
			return
		}
		if err := waitForDeploymentRollout(context.Background(), client, namespace, GatewayPluginsDeployment); err != nil {
			t.Errorf("wait for gateway rollout after restoring its env: %v", err)
		}
	})
	require.NoError(t, waitForDeploymentRollout(context.Background(), client, namespace, GatewayPluginsDeployment))
}

// MergeEnv returns current with every variable of set given its value: an existing entry is
// replaced in place, a new one is appended, in name order so the pod template is stable.
func MergeEnv(current []corev1.EnvVar, set map[string]string) []corev1.EnvVar {
	out := slices.Clone(current)
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := corev1.EnvVar{Name: name, Value: set[name]}
		if i := slices.IndexFunc(out, func(e corev1.EnvVar) bool { return e.Name == name }); i >= 0 {
			out[i] = v
		} else {
			out = append(out, v)
		}
	}
	return out
}

// updateGatewayEnv rewrites the gateway-plugins container's env with update and returns the env
// it had before.
func updateGatewayEnv(
	ctx context.Context, client kubernetes.Interface, namespace string, update func([]corev1.EnvVar) []corev1.EnvVar,
) ([]corev1.EnvVar, error) {
	deployments := client.AppsV1().Deployments(namespace)
	var before []corev1.EnvVar
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := deployments.Get(ctx, GatewayPluginsDeployment, metav1.GetOptions{})
		if err != nil {
			return err
		}
		containers := deployment.Spec.Template.Spec.Containers
		i := slices.IndexFunc(containers, func(c corev1.Container) bool { return c.Name == gatewayPluginsContainer })
		if i < 0 {
			return fmt.Errorf("deployment %s has no container %q", GatewayPluginsDeployment, gatewayPluginsContainer)
		}
		before = slices.Clone(containers[i].Env)
		containers[i].Env = update(slices.Clone(containers[i].Env))
		_, err = deployments.Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	})
	return before, err
}

// waitForDeploymentRollout waits until every replica of the deployment runs its current pod
// template and is available, and no pod of an older template is left, not even one that is
// still terminating: a pod stops counting in the deployment's status as soon as its deletion
// starts, but it goes on serving, and holding its own state, until it is gone.
func waitForDeploymentRollout(ctx context.Context, client kubernetes.Interface, namespace, name string) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, gatewayRolloutTimeout, true,
		func(ctx context.Context) (bool, error) {
			deployment, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil || !deploymentRolledOut(deployment) {
				return false, nil
			}
			pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
				LabelSelector: metav1.FormatLabelSelector(deployment.Spec.Selector),
			})
			if err != nil {
				return false, nil
			}
			return !anyTerminating(pods.Items), nil
		})
}

// anyTerminating reports whether a pod has been deleted but is not gone yet.
func anyTerminating(pods []corev1.Pod) bool {
	return slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
}

func deploymentRolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedReplicas == want &&
		d.Status.Replicas == want &&
		d.Status.AvailableReplicas == want
}
