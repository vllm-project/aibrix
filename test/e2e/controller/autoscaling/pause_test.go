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

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	paapi "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	"github.com/vllm-project/aibrix/test/utils/wrapper"
)

func TestPodAutoscalerPause(t *testing.T) {
	if envOrDefault("AIBRIX_PAUSE_E2E", "false") != e2eEnabledValue {
		t.Skip("set AIBRIX_PAUSE_E2E=true to run the pause test")
	}
	kube, aibrix := autoscalingClients(t)
	for _, strategy := range []paapi.ScalingStrategyType{paapi.HPA, paapi.KPA, paapi.APA} {
		t.Run(string(strategy), func(t *testing.T) {
			t.Parallel()
			g := gomega.NewWithT(t)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			namespaces := kube.CoreV1().Namespaces()
			ns, err := namespaces.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "pa-pause-"},
			}, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			defer func() {
				cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				if err := namespaces.Delete(cleanup, ns.Name, metav1.DeleteOptions{}); err != nil {
					t.Errorf("cleanup: %v", err)
				}
			}()
			deployments := kube.AppsV1().Deployments(ns.Name)
			pas := aibrix.AutoscalingV1alpha1().PodAutoscalers(ns.Name)
			labels := map[string]string{"app": "target"}
			target, err := deployments.Create(ctx, &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "target"},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To[int32](3),
					Selector: &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{
							Name: "target", Image: "busybox:1.36", Command: []string{"sleep", "3600"},
						}}},
					},
				},
			}, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			// Fixed bounds exercise real scale writes without a metrics server.
			pa := wrapper.MakePodAutoscaler("autoscaler").Namespace(ns.Name).ScalingStrategy(strategy).
				MinReplicas(2).MaxReplicas(2).ScaleTargetRefWithKind("Deployment", "apps/v1", target.Name).
				MetricSource(wrapper.MakeMetricSourceResource("cpu", "50")).Obj()
			_, err = pas.Create(ctx, pa, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			ready := func(want int32) func(gomega.Gomega) {
				return func(g gomega.Gomega) {
					d, err := deployments.Get(ctx, target.Name, metav1.GetOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(*d.Spec.Replicas).To(gomega.Equal(want))
					g.Expect(d.Status.ObservedGeneration).To(gomega.Equal(d.Generation))
					g.Expect(d.Status.UpdatedReplicas).To(gomega.Equal(want))
					g.Expect(d.Status.AvailableReplicas).To(gomega.Equal(want))
					g.Expect(d.Status.Replicas).To(gomega.Equal(want))
				}
			}
			setPause := func(value bool) {
				patch := fmt.Sprintf(`{"spec":{"paused":%t}}`, value)
				_, err := pas.Patch(ctx, pa.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Eventually(func(g gomega.Gomega) {
					current, err := pas.Get(ctx, pa.Name, metav1.GetOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(apimeta.IsStatusConditionTrue(current.Status.Conditions, "Paused")).To(gomega.Equal(value))
				}, 30*time.Second, time.Second).Should(gomega.Succeed())
			}
			g.Eventually(ready(2), time.Minute, time.Second).Should(gomega.Succeed())
			setPause(true)
			patch := []byte(`{"spec":{"replicas":3,"template":{"metadata":{"annotations":{"rollout":"new"}}}}}`)
			_, err = deployments.Patch(ctx, target.Name, types.MergePatchType, patch, metav1.PatchOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Eventually(ready(3), time.Minute, time.Second).Should(gomega.Succeed())
			g.Eventually(func(g gomega.Gomega) {
				current, err := pas.Get(ctx, pa.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(current.Status.ActualScale).To(gomega.Equal(int32(3)))
				g.Expect(apimeta.IsStatusConditionTrue(current.Status.Conditions, "Ready")).To(gomega.BeTrue())
				g.Expect(apimeta.IsStatusConditionTrue(current.Status.Conditions, "Paused")).To(gomega.BeTrue())
			}, 30*time.Second, time.Second).Should(gomega.Succeed())
			// Cover at least one PA resync and one default native HPA sync.
			g.Consistently(ready(3), 20*time.Second, time.Second).Should(gomega.Succeed())
			setPause(false)
			g.Eventually(ready(2), time.Minute, time.Second).Should(gomega.Succeed())
		})
	}
}
