/*
Copyright 2025 The Aibrix Team.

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

package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orchestrationapi "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	controllerutils "github.com/vllm-project/aibrix/test/utils/controller"
	"github.com/vllm-project/aibrix/test/utils/validation"
	"github.com/vllm-project/aibrix/test/utils/wrapper"
)

var _ = ginkgo.Describe("StormService controller test", func() {
	var ns *corev1.Namespace

	// update represents a test step: optional mutation + validation
	type update struct {
		updateFunc func(*orchestrationapi.StormService)
		checkFunc  func(context.Context, client.Client, *orchestrationapi.StormService)
	}

	ginkgo.BeforeEach(func() {
		ns = nil
		ns = controllerutils.CreateNamespace(ctx, k8sClient, "test-stormservice-", 3*time.Second)
	})

	ginkgo.AfterEach(func() {
		controllerutils.DeleteNamespace(ctx, k8sClient, ns)
	})

	makeProgressDeadlineStormService := func(name string, replicas int32) *orchestrationapi.StormService {
		matchLabel := map[string]string{"app": name}
		roleSetSpec := &orchestrationapi.RoleSetSpec{
			Roles: []orchestrationapi.RoleSpec{
				{
					Name:     "vllm",
					Replicas: ptr.To(int32(1)),
					Template: validation.MakePodTemplate("vllm-openai:v0.10.0-cu128-nixl-v0.4.1-lmcache-0.3.2"),
				},
			},
		}
		return wrapper.MakeStormService(name).
			Namespace(ns.Name).
			Replicas(ptr.To(replicas)).
			Selector(metav1.SetAsLabelSelector(matchLabel)).
			UpdateStrategyType(orchestrationapi.RollingUpdateStormServiceStrategyType).
			RoleSetTemplateMeta(metav1.ObjectMeta{Labels: matchLabel}, roleSetSpec).
			Obj()
	}

	// testValidatingCase defines a test case with initial setup and a series of updates
	type testValidatingCase struct {
		makeStormService func() *orchestrationapi.StormService
		updates          []*update
	}

	ginkgo.DescribeTable("test StormService creation and reconciliation",
		func(tc *testValidatingCase) {
			stormservice := tc.makeStormService()
			for _, update := range tc.updates {
				if update.updateFunc != nil {
					update.updateFunc(stormservice)
				}
				// Fetch the latest StormService after update
				fetched := &orchestrationapi.StormService{}
				gomega.Eventually(func(g gomega.Gomega) {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(stormservice), fetched)
					g.Expect(err).ToNot(gomega.HaveOccurred())
				}, time.Second*5, time.Millisecond*250).Should(gomega.Succeed())

				// Run validation check
				if update.checkFunc != nil {
					update.checkFunc(ctx, k8sClient, fetched)
				}
			}
		},

		ginkgo.Entry("normal StormService create and update replicas with rolling update strategy",
			&testValidatingCase{
				makeStormService: func() *orchestrationapi.StormService {
					matchLabel := map[string]string{"app": "vllm-1p1d"}
					podTemplate := corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: matchLabel,
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:    "vllm-pd-container",
									Image:   "vllm-openai:v0.10.0-cu128-nixl-v0.4.1-lmcache-0.3.2",
									Command: []string{"sh", "-c"},
									Args: []string{
										`vllm serve \
--host "0.0.0.0" \
--port "8000" \
--uvicorn-log-level warning \
--model /models/Qwen3-8B \
--served-model-name qwen3-8B \
--kv-transfer-config '{"kv_connector":"NixlConnector","kv_role":"kv_both"}'`,
									},
								},
							},
						},
					}
					// Create a RoleSet spec for template
					roleSetSpec := &orchestrationapi.RoleSetSpec{
						Roles: []orchestrationapi.RoleSpec{
							{
								Name:     "prefill",
								Replicas: func() *int32 { i := int32(3); return &i }(),
								Template: podTemplate,
								Stateful: false,
							},
							{
								Name:     "decode",
								Replicas: func() *int32 { i := int32(2); return &i }(),
								Template: podTemplate,
								Stateful: true,
							},
						},
					}
					return wrapper.MakeStormService("stormservice-normal").
						Namespace(ns.Name).
						Replicas(ptr.To(int32(5))).
						Selector(metav1.SetAsLabelSelector(matchLabel)).
						UpdateStrategyType(orchestrationapi.RollingUpdateStormServiceStrategyType).
						RoleSetTemplateMeta(metav1.ObjectMeta{Labels: matchLabel}, roleSetSpec).
						Obj()
				},
				updates: []*update{
					{
						updateFunc: func(ss *orchestrationapi.StormService) {
							gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
							// Wait for 5 RoleSets to be created (3 prefill + 2 decode roles)
							validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 5)
							// Wait for 25 Pods (5 roles × 5 replicas each role)
							validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 25)
							// Mark all Pods as Ready
							validation.MarkPodsReady(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name)
						},
						checkFunc: func(ctx context.Context, k8sClient client.Client, ss *orchestrationapi.StormService) {
							// Validate Spec
							validation.ValidateStormServiceSpec(ss, 5, orchestrationapi.RollingUpdateStormServiceStrategyType)
							// Validate Status
							validation.ValidateStormServiceStatus(
								ctx, k8sClient, ss,
								5, 5, 0,
								5, 5, 5,
								true, // Check revisions
							)
						},
					},
					{
						updateFunc: func(ss *orchestrationapi.StormService) {

							// Step 4: Update replicas to test scaling (scale down)
							validation.UpdateStormServiceReplicas(ctx, k8sClient, ss, 3)

						},
						checkFunc: func(ctx context.Context, k8sClient client.Client, ss *orchestrationapi.StormService) {

							// Validate scaling down
							validation.ValidateStormServiceReplicas(ctx, k8sClient, ss, 3)
						},
					},
					{
						updateFunc: func(ss *orchestrationapi.StormService) {

							// Step 5: Update replicas to test scaling (scale up)
							validation.UpdateStormServiceReplicas(ctx, k8sClient, ss, 6)

						},
						checkFunc: func(ctx context.Context, k8sClient client.Client, ss *orchestrationapi.StormService) {
							// Validate scaling up
							validation.ValidateStormServiceReplicas(ctx, k8sClient, ss, 6)
						},
					},
				},
			},
		),
		ginkgo.Entry("scale-in deletes not-ready RoleSet before ready RoleSet in same revision",
			func() *testValidatingCase {
				var readyRoleSetName string
				return &testValidatingCase{
					makeStormService: func() *orchestrationapi.StormService {
						matchLabel := map[string]string{"app": "scale-in-order"}
						podTemplate := validation.MakePodTemplate("scale-in-order:test")
						roleSetSpec := &orchestrationapi.RoleSetSpec{
							Roles: []orchestrationapi.RoleSpec{
								{
									Name:     "worker",
									Replicas: ptr.To(int32(1)),
									Template: podTemplate,
								},
							},
						}
						return wrapper.MakeStormService("stormservice-scalein-order").
							Namespace(ns.Name).
							Replicas(ptr.To(int32(2))).
							Selector(metav1.SetAsLabelSelector(matchLabel)).
							UpdateStrategyType(orchestrationapi.RollingUpdateStormServiceStrategyType).
							RoleSetTemplateMeta(metav1.ObjectMeta{Labels: matchLabel}, roleSetSpec).
							Obj()
					},
					updates: []*update{
						{
							updateFunc: func(ss *orchestrationapi.StormService) {
								gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
								validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 2)
								validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 2)

								roleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
								gomega.Expect(roleSets).To(gomega.HaveLen(2))
								readyRoleSetName = roleSets[0].Name
								markRoleSetPodsReady(ctx, k8sClient, ns.Name, readyRoleSetName)
								waitForRoleSetReady(ctx, k8sClient, ns.Name, readyRoleSetName)
							},
							checkFunc: func(ctx context.Context, k8sClient client.Client, ss *orchestrationapi.StormService) {
								waitForStormServiceReplicaStatus(ctx, k8sClient, ss, 2, 1, 1, 2, 2, 1)
							},
						},
						{
							updateFunc: func(ss *orchestrationapi.StormService) {
								validation.UpdateStormServiceReplicas(ctx, k8sClient, ss, 1)
							},
							checkFunc: func(ctx context.Context, k8sClient client.Client, ss *orchestrationapi.StormService) {
								gomega.Eventually(func() ([]string, error) {
									roleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
									if len(roleSets) != 1 {
										return nil, fmt.Errorf("expected 1 RoleSet, got %d", len(roleSets))
									}
									return []string{roleSets[0].Name}, nil
								}, time.Second*10, time.Millisecond*250).Should(gomega.Equal([]string{readyRoleSetName}))
							},
						},
					},
				}
			}(),
		),
		// TODO: add more test cases for different update strategies, stateful services, etc.
	)

	ginkgo.DescribeTable("updates role pod image in place without replacing the pod",
		func(nameSuffix string, roleUpdateStrategy orchestrationapi.RoleUpdateStrategyType) {
			int32Ptr := func(i int32) *int32 { return &i }
			maxSurge := intstr.FromInt32(0)
			maxUnavailable := intstr.FromInt32(1)
			matchLabel := map[string]string{"app": fmt.Sprintf("stormservice-%s", nameSuffix)}
			role := orchestrationapi.RoleSpec{
				Name:     prefill,
				Replicas: int32Ptr(1),
				Template: validation.MakePodTemplate(prefillImageVersionV1),
				UpdateStrategy: orchestrationapi.RoleUpdateStrategy{
					Type:           roleUpdateStrategy,
					MaxSurge:       &maxSurge,
					MaxUnavailable: &maxUnavailable,
				},
			}
			roleSetSpec := &orchestrationapi.RoleSetSpec{
				UpdateStrategy: orchestrationapi.ParallelRoleSetUpdateStrategyType,
				Roles:          []orchestrationapi.RoleSpec{role},
			}
			ss := wrapper.MakeStormService(fmt.Sprintf("stormservice-%s", nameSuffix)).
				Namespace(ns.Name).
				Replicas(ptr.To(int32(1))).
				Selector(metav1.SetAsLabelSelector(matchLabel)).
				UpdateStrategyType(orchestrationapi.InPlaceUpdateStormServiceStrategyType).
				RoleSetTemplateMeta(metav1.ObjectMeta{Labels: matchLabel}, roleSetSpec).
				Obj()

			gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
			validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)

			initialPod := waitForSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
			initialName := initialPod.Name
			initialUID := initialPod.UID
			initialHash := initialPod.Labels[constants.RoleTemplateHashLabelKey]
			initialRoleRevision := initialPod.Labels[constants.RoleRevisionLabelKey]
			markPodReadyWithRuntimeImage(ctx, k8sClient, initialPod, prefillImageVersionV1)

			validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)

			gomega.Eventually(func(g gomega.Gomega) {
				latest := &orchestrationapi.StormService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
				latest.Spec.Template.Spec.Roles[0].Template.Spec.Containers[0].Image = prefillImageVersionV2
				g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
			}, time.Second*5, time.Millisecond*250).Should(gomega.Succeed())

			var targetHash string
			gomega.Eventually(func(g gomega.Gomega) {
				pod, err := getSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(pod.Name).To(gomega.Equal(initialName))
				g.Expect(pod.UID).To(gomega.Equal(initialUID))
				g.Expect(pod.Spec.Containers[0].Image).To(gomega.Equal(prefillImageVersionV2))
				g.Expect(pod.Labels[constants.RoleTemplateHashLabelKey]).To(gomega.Equal(initialHash))
				g.Expect(pod.Labels[constants.RoleRevisionLabelKey]).To(gomega.Equal(initialRoleRevision))
				g.Expect(pod.Annotations).To(gomega.HaveKey(constants.RoleInPlaceUpdateTargetHashAnnotationKey))
				targetHash = pod.Annotations[constants.RoleInPlaceUpdateTargetHashAnnotationKey]
			}, time.Second*15, time.Millisecond*250).Should(gomega.Succeed())

			patchedPod := waitForSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
			markPodReadyWithRuntimeImage(ctx, k8sClient, patchedPod, prefillImageVersionV2)

			gomega.Eventually(func(g gomega.Gomega) {
				pod, err := getSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(pod.Name).To(gomega.Equal(initialName))
				g.Expect(pod.UID).To(gomega.Equal(initialUID))
				g.Expect(pod.Labels[constants.RoleTemplateHashLabelKey]).To(gomega.Equal(targetHash))
				g.Expect(pod.Labels[constants.RoleRevisionLabelKey]).To(gomega.Equal("2"))
				g.Expect(pod.Annotations).NotTo(gomega.HaveKey(constants.RoleInPlaceUpdateTargetHashAnnotationKey))
			}, time.Second*15, time.Millisecond*250).Should(gomega.Succeed())

			validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)
		},
		ginkgo.Entry("InPlaceIfPossible", "in-place-if-possible", orchestrationapi.InPlaceIfPossibleRoleUpdateStrategyType),
	)

	ginkgo.It("falls back to replacing the pod when InPlaceIfPossible cannot update in place", func() {
		int32Ptr := func(i int32) *int32 { return &i }
		maxSurge := intstr.FromInt32(0)
		maxUnavailable := intstr.FromInt32(1)
		matchLabel := map[string]string{"app": "stormservice-in-place-fallback"}
		role := orchestrationapi.RoleSpec{
			Name:     prefill,
			Replicas: int32Ptr(1),
			Template: validation.MakePodTemplate(prefillImageVersionV1),
			UpdateStrategy: orchestrationapi.RoleUpdateStrategy{
				Type:           orchestrationapi.InPlaceIfPossibleRoleUpdateStrategyType,
				MaxSurge:       &maxSurge,
				MaxUnavailable: &maxUnavailable,
			},
		}
		role.Template.Spec.Containers[0].Command = []string{"serve", "--version=v1"}
		roleSetSpec := &orchestrationapi.RoleSetSpec{
			UpdateStrategy: orchestrationapi.ParallelRoleSetUpdateStrategyType,
			Roles:          []orchestrationapi.RoleSpec{role},
		}
		ss := wrapper.MakeStormService("stormservice-in-place-fallback").
			Namespace(ns.Name).
			Replicas(ptr.To(int32(1))).
			Selector(metav1.SetAsLabelSelector(matchLabel)).
			UpdateStrategyType(orchestrationapi.InPlaceUpdateStormServiceStrategyType).
			RoleSetTemplateMeta(metav1.ObjectMeta{Labels: matchLabel}, roleSetSpec).
			Obj()

		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)

		initialPod := waitForSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
		initialUID := initialPod.UID
		markPodReadyWithRuntimeImage(ctx, k8sClient, initialPod, prefillImageVersionV1)

		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			latest.Spec.Template.Spec.Roles[0].Template.Spec.Containers[0].Command = []string{"serve", "--version=v2"}
			g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
		}, time.Second*5, time.Millisecond*250).Should(gomega.Succeed())

		var replacementPod *corev1.Pod
		gomega.Eventually(func(g gomega.Gomega) {
			pod, err := getSingleStormServiceRolePod(ctx, k8sClient, ns.Name, ss.Name, prefill)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(pod.UID).NotTo(gomega.Equal(initialUID))
			g.Expect(pod.Spec.Containers[0].Command).To(gomega.Equal([]string{"serve", "--version=v2"}))
			g.Expect(pod.Labels[constants.RoleRevisionLabelKey]).To(gomega.Equal("2"))
			g.Expect(pod.Annotations).NotTo(gomega.HaveKey(constants.RoleInPlaceUpdateTargetHashAnnotationKey))
			replacementPod = pod
		}, time.Second*15, time.Millisecond*250).Should(gomega.Succeed())

		markPodReadyWithRuntimeImage(ctx, k8sClient, replacementPod, prefillImageVersionV1)
		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)
	})

	ginkgo.It("defaults the progress deadline and refreshes it when a vLLM rollout progresses", func() {
		ss := makeProgressDeadlineStormService("stormservice-progress-refresh", 2)
		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 2)
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 2)

		var progressStartedAt time.Time
		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			g.Expect(latest.Spec.ProgressDeadlineSeconds).NotTo(gomega.BeNil())
			g.Expect(*latest.Spec.ProgressDeadlineSeconds).To(gomega.Equal(int32(600)))
			condition := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(condition).NotTo(gomega.BeNil())
			g.Expect(condition.Status).To(gomega.Equal(corev1.ConditionTrue))
			g.Expect(condition.LastUpdateTime).NotTo(gomega.BeNil())
			progressStartedAt = condition.LastUpdateTime.Time
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())

		if wait := time.Until(progressStartedAt.Add(time.Second)); wait > 0 {
			time.Sleep(wait + 100*time.Millisecond)
		}
		roleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(roleSets).To(gomega.HaveLen(2))
		markRoleSetPodsReady(ctx, k8sClient, ns.Name, roleSets[0].Name)
		waitForRoleSetReady(ctx, k8sClient, ns.Name, roleSets[0].Name)

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			condition := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(condition).NotTo(gomega.BeNil())
			g.Expect(condition.Status).To(gomega.Equal(corev1.ConditionTrue))
			g.Expect(latest.Status.ReadyReplicas).To(gomega.Equal(int32(1)))
			g.Expect(condition.LastUpdateTime).NotTo(gomega.BeNil())
			g.Expect(condition.LastUpdateTime.Time).To(gomega.BeTemporally(">", progressStartedAt))
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())
	})

	ginkgo.It("preserves other conditions while updating rollout progress", func() {
		ss := makeProgressDeadlineStormService("stormservice-progress-preserve-conditions", 1)
		ss.Spec.Paused = true

		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 1)
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			progressing := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(progressing).NotTo(gomega.BeNil())
			g.Expect(progressing.Reason).To(gomega.Equal("DeploymentPaused"))
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())

		externalUpdated := metav1.NewTime(time.Date(2026, 8, 26, 1, 2, 3, 0, time.UTC))
		externalCondition := orchestrationapi.Condition{
			Type:               orchestrationapi.ConditionType("ExternalHealth"),
			Status:             corev1.ConditionFalse,
			Reason:             "ProbeUnavailable",
			Message:            "External health probe is unavailable.",
			LastUpdateTime:     &externalUpdated,
			LastTransitionTime: &externalUpdated,
		}
		gomega.Eventually(func() error {
			latest := &orchestrationapi.StormService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest); err != nil {
				return err
			}
			conditions := make(orchestrationapi.Conditions, 0, len(latest.Status.Conditions)+1)
			for _, condition := range latest.Status.Conditions {
				if condition.Type != externalCondition.Type {
					conditions = append(conditions, condition)
				}
			}
			latest.Status.Conditions = append(conditions, externalCondition)
			if err := k8sClient.Status().Update(ctx, latest); err != nil {
				return err
			}
			latest.Spec.Paused = false
			return k8sClient.Update(ctx, latest)
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			progressing := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(progressing).NotTo(gomega.BeNil())
			g.Expect(progressing.Reason).To(gomega.Equal("DeploymentResumed"))
			external := validation.FindCondition(string(externalCondition.Type), latest.Status.Conditions)
			g.Expect(external).NotTo(gomega.BeNil())
			g.Expect(external.Type).To(gomega.Equal(externalCondition.Type))
			g.Expect(external.Status).To(gomega.Equal(externalCondition.Status))
			g.Expect(external.Reason).To(gomega.Equal(externalCondition.Reason))
			g.Expect(external.Message).To(gomega.Equal(externalCondition.Message))
			g.Expect(external.LastUpdateTime.Time).To(gomega.BeTemporally("==", externalCondition.LastUpdateTime.Time))
			g.Expect(external.LastTransitionTime.Time).To(gomega.BeTemporally("==", externalCondition.LastTransitionTime.Time))
			g.Expect(external.LastUpdateMicroTime).To(gomega.BeNil())
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())
	})

	ginkgo.It("excludes time spent paused from the progress deadline", func() {
		ss := makeProgressDeadlineStormService("stormservice-progress-paused", 1)
		ss.Spec.Paused = true
		ss.Spec.ProgressDeadlineSeconds = ptr.To(int32(2))

		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 1)
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)

		gomega.Eventually(func() bool {
			latest := &orchestrationapi.StormService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest); err != nil {
				return false
			}
			condition := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			return condition != nil && condition.Status == corev1.ConditionUnknown && condition.Reason == "DeploymentPaused"
		}, time.Second*10, time.Millisecond*100).Should(gomega.BeTrue())

		gomega.Consistently(func() bool {
			latest := &orchestrationapi.StormService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest); err != nil {
				return false
			}
			condition := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			return condition != nil && condition.Status == corev1.ConditionUnknown && condition.Reason == "DeploymentPaused"
		}, 3*time.Second, time.Millisecond*100).Should(gomega.BeTrue())
	})

	ginkgo.It("clears Ready when a completed StormService starts a stalled rollout", func() {
		ss := makeProgressDeadlineStormService("stormservice-ready-rollout-deadline", 1)
		ss.Spec.ProgressDeadlineSeconds = ptr.To(int32(2))

		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 1)
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)
		validation.MarkPodsReady(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name)
		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)

		initialRoleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(initialRoleSets).To(gomega.HaveLen(1))
		initialRoleSetUID := initialRoleSets[0].UID

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			ready := validation.FindCondition(
				string(orchestrationapi.StormServiceReady),
				latest.Status.Conditions,
			)
			g.Expect(ready).NotTo(gomega.BeNil())
			g.Expect(ready.Status).To(gomega.Equal(corev1.ConditionTrue))
			latest.Spec.Template.Spec.Roles[0].Template.Spec.Containers[0].Image = "vllm-openai:stalled-rollout"
			g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())

		var rolloutRoleSetUID types.UID
		gomega.Eventually(func(g gomega.Gomega) {
			roleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
			g.Expect(roleSets).To(gomega.HaveLen(1))
			g.Expect(roleSets[0].UID).NotTo(gomega.Equal(initialRoleSetUID))
			rolloutRoleSetUID = roleSets[0].UID
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			progressing := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(progressing).NotTo(gomega.BeNil())
			g.Expect(progressing.Status).To(gomega.Equal(corev1.ConditionFalse))
			g.Expect(progressing.Reason).To(gomega.Equal("ProgressDeadlineExceeded"))
		}, time.Second*15, time.Millisecond*100).Should(gomega.Succeed())

		timedOut := &orchestrationapi.StormService{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), timedOut)).To(gomega.Succeed())
		ready := validation.FindCondition(
			string(orchestrationapi.StormServiceReady),
			timedOut.Status.Conditions,
		)
		ginkgo.GinkgoWriter.Printf("timed-out StormService conditions: %#v\n", timedOut.Status.Conditions)
		gomega.Expect(ready == nil || ready.Status != corev1.ConditionTrue).To(gomega.BeTrue())

		timedOutRoleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(timedOutRoleSets).To(gomega.HaveLen(1))
		gomega.Expect(timedOutRoleSets[0].UID).To(gomega.Equal(rolloutRoleSetUID))
	})

	ginkgo.It("is not Ready while the surge pod of an in-place rollout is stuck", func() {
		ss := makeProgressDeadlineStormService("stormservice-stuck-surge", 1)
		ss.Spec.Mode = orchestrationapi.StormServicePooledMode
		ss.Spec.UpdateStrategy.Type = orchestrationapi.InPlaceUpdateStormServiceStrategyType
		ss.Spec.ProgressDeadlineSeconds = ptr.To(int32(2))
		ss.Spec.Template.Spec.Roles[0].UpdateStrategy = orchestrationapi.RoleUpdateStrategy{
			MaxSurge:       ptr.To(intstr.FromInt32(1)),
			MaxUnavailable: ptr.To(intstr.FromInt32(0)),
		}

		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)
		validation.MarkPodsReady(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name)
		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)

		// The new pod is created next to the old one and never becomes ready.
		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			latest.Spec.Template.Spec.Roles[0].Template.Spec.Containers[0].Image = "vllm-openai:stuck-surge"
			g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
		}, time.Second*10, time.Millisecond*100).Should(gomega.Succeed())
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 2)

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			ready := validation.FindCondition(string(orchestrationapi.StormServiceReady), latest.Status.Conditions)
			g.Expect(ready).To(gomega.BeNil())
			progressing := validation.FindCondition(string(orchestrationapi.StormServiceProgressing), latest.Status.Conditions)
			g.Expect(progressing).NotTo(gomega.BeNil())
			g.Expect(progressing.Reason).To(gomega.Equal("ProgressDeadlineExceeded"))
			g.Expect(latest.Status.RoleStatuses).To(gomega.Equal([]orchestrationapi.RoleStatus{{
				Name: "vllm", Replicas: 2, ReadyReplicas: 1, NotReadyReplicas: 1, UpdatedReplicas: 1,
			}}))
		}, time.Second*15, time.Millisecond*100).Should(gomega.Succeed())

		// Once the new pod is ready the rollout finishes and Ready comes back.
		validation.MarkPodsReady(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name)
		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)
	})

	ginkgo.It("reports a stalled vLLM rollout deadline and recovers without replacing the RoleSet", func() {
		ss := makeProgressDeadlineStormService("stormservice-progress-deadline", 1)
		ss.Spec.ProgressDeadlineSeconds = ptr.To(int32(2))

		startedAt := time.Now()
		gomega.Expect(k8sClient.Create(ctx, ss)).To(gomega.Succeed())
		validation.WaitForRoleSetsCreated(ctx, k8sClient, ns.Name, ss.Name, 1)
		validation.WaitForPodsCreated(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name, 1)
		initialRoleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(initialRoleSets).To(gomega.HaveLen(1))
		initialRoleSetUID := initialRoleSets[0].UID

		gomega.Eventually(func(g gomega.Gomega) {
			latest := &orchestrationapi.StormService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), latest)).To(gomega.Succeed())
			condition := validation.FindCondition(
				string(orchestrationapi.StormServiceProgressing),
				latest.Status.Conditions,
			)
			g.Expect(condition).NotTo(gomega.BeNil())
			g.Expect(condition.Status).To(gomega.Equal(corev1.ConditionFalse))
			g.Expect(condition.Reason).To(gomega.Equal("ProgressDeadlineExceeded"))
		}, time.Second*15, time.Millisecond*100).Should(gomega.Succeed())
		gomega.Expect(time.Since(startedAt)).To(gomega.BeNumerically(">=", 2*time.Second))
		timedOutRoleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(timedOutRoleSets).To(gomega.HaveLen(1))
		gomega.Expect(timedOutRoleSets[0].UID).To(gomega.Equal(initialRoleSetUID))

		validation.MarkPodsReady(ctx, k8sClient, ns.Name, constants.StormServiceNameLabelKey, ss.Name)
		validation.ValidateStormServiceStatus(ctx, k8sClient, ss, 1, 1, 0, 1, 1, 1, true)
		recoveredRoleSets := listStormServiceRoleSets(ctx, k8sClient, ns.Name, ss.Name)
		gomega.Expect(recoveredRoleSets).To(gomega.HaveLen(1))
		gomega.Expect(recoveredRoleSets[0].UID).To(gomega.Equal(initialRoleSetUID))
	})

	ginkgo.It("creates a role Service per annotation entry and deletes it on opt-out", func() {
		labels := map[string]string{"app": "role-services"}
		stormService := &orchestrationapi.StormService{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "role-services-storm",
				Namespace: ns.Name,
				Annotations: map[string]string{
					constants.RoleServicesAnnotationKey: `[{"role": "worker", "name": "http", "port": 8000}]`,
				},
			},
			Spec: orchestrationapi.StormServiceSpec{
				Mode:     orchestrationapi.StormServicePooledMode,
				Replicas: ptr.To(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: orchestrationapi.RoleSetTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: &orchestrationapi.RoleSetSpec{
						Roles: []orchestrationapi.RoleSpec{{
							Name:     "worker",
							Replicas: ptr.To(int32(1)),
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "worker", Image: "busybox"}},
								},
							},
						}},
					},
				},
			},
		}
		gomega.Expect(k8sClient.Create(ctx, stormService)).To(gomega.Succeed())

		serviceKey := client.ObjectKey{Namespace: ns.Name, Name: "role-services-storm-worker-http"}
		gomega.Eventually(func(g gomega.Gomega) {
			service := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, serviceKey, service)).To(gomega.Succeed())
			g.Expect(service.Spec.Selector).To(gomega.Equal(map[string]string{
				constants.StormServiceNameLabelKey: stormService.Name,
				constants.RoleNameLabelKey:         "worker",
			}))
			g.Expect(service.Spec.PublishNotReadyAddresses).To(gomega.BeFalse())
			g.Expect(service.Spec.Ports).To(gomega.HaveLen(1))
			g.Expect(service.Spec.Ports[0].Port).To(gomega.Equal(int32(8000)))
			g.Expect(metav1.IsControlledBy(service, stormService)).To(gomega.BeTrue())
		}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())

		ginkgo.By("removing the role-services annotation to opt out of exposure")
		latest := &orchestrationapi.StormService{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(stormService), latest)).To(gomega.Succeed())
		delete(latest.Annotations, constants.RoleServicesAnnotationKey)
		gomega.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, serviceKey, &corev1.Service{}))).To(gomega.BeTrue())
		}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())
	})

	ginkgo.It("deletes role Services when the StormService switches from Pooled to Replica mode", func() {
		labels := map[string]string{"app": "role-services-mode"}
		stormService := &orchestrationapi.StormService{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "role-services-mode-storm",
				Namespace: ns.Name,
				Annotations: map[string]string{
					constants.RoleServicesAnnotationKey: `[{"role": "worker", "port": 8000}]`,
				},
			},
			Spec: orchestrationapi.StormServiceSpec{
				Mode:     orchestrationapi.StormServicePooledMode,
				Replicas: ptr.To(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: orchestrationapi.RoleSetTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: &orchestrationapi.RoleSetSpec{
						Roles: []orchestrationapi.RoleSpec{{
							Name:     "worker",
							Replicas: ptr.To(int32(1)),
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "worker", Image: "busybox"}},
								},
							},
						}},
					},
				},
			},
		}
		gomega.Expect(k8sClient.Create(ctx, stormService)).To(gomega.Succeed())

		serviceKey := client.ObjectKey{Namespace: ns.Name, Name: "role-services-mode-storm-worker"}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, serviceKey, &corev1.Service{})).To(gomega.Succeed())
		}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())

		ginkgo.By("switching to Replica mode")
		latest := &orchestrationapi.StormService{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(stormService), latest)).To(gomega.Succeed())
		latest.Spec.Mode = orchestrationapi.StormServiceReplicaMode
		latest.Spec.Replicas = ptr.To(int32(2))
		gomega.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, serviceKey, &corev1.Service{}))).To(gomega.BeTrue())
		}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())
	})
})

func waitForSingleStormServiceRolePod(
	ctx context.Context,
	k8sClient client.Client,
	namespace, stormServiceName, roleName string,
) *corev1.Pod {
	var pod *corev1.Pod
	gomega.Eventually(func(g gomega.Gomega) {
		var err error
		pod, err = getSingleStormServiceRolePod(ctx, k8sClient, namespace, stormServiceName, roleName)
		g.Expect(err).ToNot(gomega.HaveOccurred())
	}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())
	return pod
}

func getSingleStormServiceRolePod(
	ctx context.Context,
	k8sClient client.Client,
	namespace, stormServiceName, roleName string,
) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := k8sClient.List(ctx, pods,
		client.InNamespace(namespace),
		client.MatchingLabels{
			constants.StormServiceNameLabelKey: stormServiceName,
			constants.RoleNameLabelKey:         roleName,
		}); err != nil {
		return nil, err
	}
	if len(pods.Items) != 1 {
		return nil, fmt.Errorf("expected 1 pod for StormService %q role %q, got %d",
			stormServiceName, roleName, len(pods.Items))
	}
	return pods.Items[0].DeepCopy(), nil
}

func listStormServiceRoleSets(ctx context.Context, k8sClient client.Client,
	ns, ssName string,
) []orchestrationapi.RoleSet {
	roleSetList := &orchestrationapi.RoleSetList{}
	gomega.Expect(k8sClient.List(ctx, roleSetList,
		client.InNamespace(ns),
		client.MatchingLabels{constants.StormServiceNameLabelKey: ssName},
	)).To(gomega.Succeed())
	sort.Slice(roleSetList.Items, func(i, j int) bool {
		return roleSetList.Items[i].Name < roleSetList.Items[j].Name
	})
	return roleSetList.Items
}

func markRoleSetPodsReady(ctx context.Context, k8sClient client.Client, ns, roleSetName string) {
	gomega.Eventually(func(g gomega.Gomega) {
		podList := &corev1.PodList{}
		g.Expect(k8sClient.List(ctx, podList,
			client.InNamespace(ns),
			client.MatchingLabels{constants.RoleSetNameLabelKey: roleSetName},
		)).To(gomega.Succeed())
		g.Expect(podList.Items).NotTo(gomega.BeEmpty())

		for i := range podList.Items {
			pod := &podList.Items[i]
			if pod.DeletionTimestamp != nil {
				continue
			}
			validation.MakePodReady(pod)
			g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
		}
	}, time.Second*5, time.Millisecond*250).Should(gomega.Succeed())
}

func waitForRoleSetReady(ctx context.Context, k8sClient client.Client, ns, roleSetName string) {
	gomega.Eventually(func() error {
		roleSet := &orchestrationapi.RoleSet{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: roleSetName}, roleSet); err != nil {
			return err
		}
		condition := validation.FindCondition(string(orchestrationapi.RoleSetReady), roleSet.Status.Conditions)
		if condition == nil {
			return fmt.Errorf("RoleSetReady condition not found")
		}
		if condition.Status != corev1.ConditionTrue {
			return fmt.Errorf("expected RoleSetReady=True, got %s", condition.Status)
		}
		return nil
	}, time.Second*10, time.Millisecond*250).Should(gomega.Succeed())
}

func waitForStormServiceReplicaStatus(ctx context.Context, k8sClient client.Client,
	stormService *orchestrationapi.StormService,
	replicas, ready, notReady, current, updated, updatedReady int32) {
	gomega.Eventually(func() error {
		latest := &orchestrationapi.StormService{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(stormService), latest); err != nil {
			return err
		}
		if latest.Status.Replicas != replicas {
			return fmt.Errorf("expected status.replicas=%d, got %d", replicas, latest.Status.Replicas)
		}
		if latest.Status.ReadyReplicas != ready {
			return fmt.Errorf("expected status.readyReplicas=%d, got %d", ready, latest.Status.ReadyReplicas)
		}
		if latest.Status.NotReadyReplicas != notReady {
			return fmt.Errorf("expected status.notReadyReplicas=%d, got %d", notReady, latest.Status.NotReadyReplicas)
		}
		if latest.Status.CurrentReplicas != current {
			return fmt.Errorf("expected status.currentReplicas=%d, got %d", current, latest.Status.CurrentReplicas)
		}
		if latest.Status.UpdatedReplicas != updated {
			return fmt.Errorf("expected status.updatedReplicas=%d, got %d", updated, latest.Status.UpdatedReplicas)
		}
		if latest.Status.UpdatedReadyReplicas != updatedReady {
			return fmt.Errorf("expected status.updatedReadyReplicas=%d, got %d",
				updatedReady, latest.Status.UpdatedReadyReplicas)
		}
		return nil
	}, time.Second*30, time.Millisecond*250).Should(gomega.Succeed())
}
