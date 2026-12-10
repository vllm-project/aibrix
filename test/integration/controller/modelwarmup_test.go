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

package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	modelapi "github.com/vllm-project/aibrix/api/model/v1alpha1"
	modelwarmup "github.com/vllm-project/aibrix/pkg/controller/modelwarmup"
	controllerutils "github.com/vllm-project/aibrix/test/utils/controller"
)

var _ = Describe("ModelWarmup controller", func() {
	const timeout = 20 * time.Second
	const interval = 100 * time.Millisecond

	It("creates a safe node-pinned Job and reports Running", func() {
		ns := newModelWarmupNamespace("template")
		node := newModelWarmupNode("template", map[string]string{"pool": "warm"})
		warmup := controllerutils.NewModelWarmup(ns.Name, "template", node.Name)
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{
			{Nodes: &modelapi.ModelWarmupNodesTarget{Names: []string{node.Name}}},
			{NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "warm"}}},
		}
		warmup.Spec.ImagePreload.PullSecrets = []corev1.LocalObjectReference{{Name: "pull-secret"}}
		warmup.Spec.ImagePreload.Images[0].Command = []string{"sh"}
		warmup.Spec.ImagePreload.Images[0].Args = []string{"-c", "exit 0"}
		warmup.Spec.Policies = &modelapi.ModelWarmupPolicies{
			Parallelism: ptr.To[int32](1), JobTimeoutSeconds: ptr.To[int64](31),
			RetryLimit: ptr.To[int32](3), TTLSecondsAfterFinished: ptr.To[int32](41),
		}
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		var job batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			job = jobs[0]
			g.Expect(job.OwnerReferences).To(HaveLen(1))
			g.Expect(job.OwnerReferences[0].UID).To(Equal(warmup.UID))
		}, timeout, interval).Should(Succeed())
		Expect(job.Spec.Template.Spec.NodeName).To(BeEmpty())
		Expect(controllerutils.ModelWarmupJobNode(&job)).To(Equal(node.Name))
		Expect(job.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.
			NodeSelectorTerms[0].MatchFields[0].Values).To(Equal([]string{node.Name}))
		Expect(job.Spec.BackoffLimit).To(Equal(ptr.To[int32](3)))
		Expect(job.Spec.ActiveDeadlineSeconds).To(Equal(ptr.To[int64](31)))
		Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())
		Expect(job.Labels[modelwarmup.WarmupLabelKey]).To(Equal(string(warmup.UID)))
		Expect(job.Annotations[modelwarmup.WarmupNameAnnotationKey]).To(Equal(warmup.Name))
		Expect(job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(job.Spec.Template.Spec.AutomountServiceAccountToken).To(Equal(ptr.To(false)))
		Expect(job.Spec.Template.Spec.ImagePullSecrets).To(Equal(warmup.Spec.ImagePreload.PullSecrets))
		Expect(job.Spec.Template.Spec.Tolerations).To(BeEmpty())
		Expect(job.Spec.Template.Spec.Volumes).To(BeEmpty())
		Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(job.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation).To(Equal(ptr.To(false)))
		Expect(job.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
		Expect(job.Spec.Template.Spec.Containers[0].Resources.Requests).To(BeEmpty())

		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupRunning))
			g.Expect(latest.Status.DesiredNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.ActiveNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.Targets[0].Source).To(Equal("target[0]"))
			g.Expect(latest.Status.Targets[0].SourceCount).To(Equal(int32(2)))
			g.Expect(condition(latest, "Progressing").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition(latest, "Complete").Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition(latest, "Degraded").Status).To(Equal(metav1.ConditionFalse))
		}, timeout, interval).Should(Succeed())
	})

	It("runs combined image and custom actions in one safe Job and reports success", func() {
		ns := newModelWarmupNamespace("custom")
		node := newModelWarmupNode("custom", nil)
		warmup := controllerutils.NewModelWarmup(ns.Name, "custom", node.Name)
		warmup.Spec.Policies.JobTimeoutSeconds = ptr.To[int64](45)
		warmup.Spec.ImagePreload.PullSecrets = []corev1.LocalObjectReference{{Name: "shared"}, {Name: "images"}}
		custom := &modelapi.ModelWarmupCustomAction{
			InitContainers: []corev1.Container{{
				Name: "prepare", Image: "busybox:1.36", Command: []string{"sh", "-c", "touch /cache/ready"},
				VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache"}},
			}},
			Containers: []corev1.Container{{
				Name: "warm", Image: "busybox:1.36", Command: []string{"sh"}, Args: []string{"-c", "test -f /cache/ready"},
				Env: []corev1.EnvVar{{Name: "MODEL", Value: "example"}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: ptr.To[int64](1000), AllowPrivilegeEscalation: ptr.To(false),
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache"}},
			}},
			Volumes: []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("128Mi"))},
			}}},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "shared"}, {Name: "custom"}},
		}
		warmup.Spec.Custom = custom
		expectedCustom := custom.DeepCopy()
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		Expect(warmup.Spec.Custom).To(Equal(expectedCustom))

		var job batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			job = jobs[0]
		}, timeout, interval).Should(Succeed())
		pod := job.Spec.Template.Spec
		Expect(pod.Containers).To(HaveLen(2))
		Expect(pod.Containers[0].Name).To(Equal("image-0"))
		Expect(pod.Containers[0].Image).To(Equal(warmup.Spec.ImagePreload.Images[0].Image))
		Expect(pod.Containers[1].Name).To(Equal(expectedCustom.Containers[0].Name))
		Expect(pod.Containers[1].Image).To(Equal(expectedCustom.Containers[0].Image))
		Expect(pod.Containers[1].Command).To(Equal(expectedCustom.Containers[0].Command))
		Expect(pod.Containers[1].Args).To(Equal(expectedCustom.Containers[0].Args))
		Expect(pod.Containers[1].Env).To(Equal(expectedCustom.Containers[0].Env))
		Expect(pod.Containers[1].Resources).To(Equal(expectedCustom.Containers[0].Resources))
		Expect(pod.Containers[1].SecurityContext).To(Equal(expectedCustom.Containers[0].SecurityContext))
		Expect(pod.Containers[1].VolumeMounts).To(Equal(expectedCustom.Containers[0].VolumeMounts))
		Expect(pod.InitContainers).To(HaveLen(1))
		Expect(pod.InitContainers[0].Name).To(Equal(expectedCustom.InitContainers[0].Name))
		Expect(pod.InitContainers[0].Image).To(Equal(expectedCustom.InitContainers[0].Image))
		Expect(pod.InitContainers[0].Command).To(Equal(expectedCustom.InitContainers[0].Command))
		Expect(pod.InitContainers[0].VolumeMounts).To(Equal(expectedCustom.InitContainers[0].VolumeMounts))
		Expect(pod.Volumes).To(Equal(expectedCustom.Volumes))
		Expect(pod.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{
			{Name: "shared"}, {Name: "images"}, {Name: "custom"},
		}))
		Expect(pod.NodeName).To(BeEmpty())
		Expect(pod.Affinity).To(Equal(&corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name},
				}},
			}}},
		}}))
		Expect(job.Spec.ActiveDeadlineSeconds).To(Equal(ptr.To[int64](45)))
		Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(pod.AutomountServiceAccountToken).To(Equal(ptr.To(false)))

		setJobSucceeded(job)
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupSucceeded))
			g.Expect(condition(latest, "Complete").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition(latest, "Complete").Reason).To(Equal("WarmupSucceeded"))
		}, timeout, interval).Should(Succeed())
	})

	It("does not reopen a terminal Once warmup for a newly matching node", func() {
		ns := newModelWarmupNamespace("selector")
		firstNode := newModelWarmupNode("selector-a", map[string]string{"pool": "selector"})
		warmup := controllerutils.NewModelWarmup(ns.Name, "selector", firstNode.Name)
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{{
			NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "selector"}},
		}}
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		var oldJob batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			oldJob = jobs[0]
		}, timeout, interval).Should(Succeed())
		setJobSucceeded(oldJob)
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupSucceeded))
			g.Expect(condition(latest, "Complete").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition(latest, "Progressing").Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition(latest, "Degraded").Status).To(Equal(metav1.ConditionFalse))
		}, timeout, interval).Should(Succeed())

		_ = newModelWarmupNode("selector-b", map[string]string{"pool": "selector"})
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			for _, job := range jobs {
				if controllerutils.ModelWarmupJobNode(&job) == firstNode.Name {
					g.Expect(job.Name).To(Equal(oldJob.Name))
				}
			}
		}, timeout, interval).Should(Succeed())
	})

	It("adds a newly matching node while Once is still running", func() {
		ns := newModelWarmupNamespace("active-selector")
		firstNode := newModelWarmupNode("active-selector-a", map[string]string{"pool": "active-selector"})
		warmup := controllerutils.NewModelWarmup(ns.Name, "active-selector", firstNode.Name)
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{{
			NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "active-selector"}},
		}}
		warmup.Spec.Policies.Parallelism = ptr.To[int32](2)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
		}, timeout, interval).Should(Succeed())

		secondNode := newModelWarmupNode("active-selector-b", map[string]string{"pool": "active-selector"})
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(2))
			nodes := []string{controllerutils.ModelWarmupJobNode(&jobs[0]), controllerutils.ModelWarmupJobNode(&jobs[1])}
			g.Expect(nodes).To(ConsistOf(firstNode.Name, secondNode.Name))
		}, timeout, interval).Should(Succeed())
	})

	It("rejects a node outside the namespace resource pool", func() {
		ns := newModelWarmupNamespace("unauthorized")
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "modelwarmup-unauthorized", Labels: map[string]string{
			modelwarmup.ResourcePoolLabelKey:  "other",
			modelwarmup.WarmupEnabledLabelKey: modelwarmup.WarmupEnabledLabelValue,
		}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		warmup := controllerutils.NewModelWarmup(ns.Name, "unauthorized", node.Name)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupFailed))
			g.Expect(latest.Status.Targets).To(HaveLen(1))
			g.Expect(latest.Status.Targets[0].Reason).To(Equal("NodeNotAuthorized"))
			g.Expect(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)).To(BeEmpty())
		}, timeout, interval).Should(Succeed())
	})

	It("revokes an active Once warmup when only the Namespace pool changes", func() {
		ns := newModelWarmupNamespace("once-namespace-pool")
		node := newModelWarmupNode("once-namespace-pool", nil)
		warmup := controllerutils.NewModelWarmup(ns.Name, "once-namespace-pool", node.Name)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupRunning))
			g.Expect(latest.Status.ActiveNodes).To(Equal(int32(1)))
		}, timeout, interval).Should(Succeed())

		latestNamespace := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), latestNamespace)).To(Succeed())
		latestNamespace.Labels[modelwarmup.ResourcePoolLabelKey] = "other-pool"
		Expect(k8sClient.Update(ctx, latestNamespace)).To(Succeed())

		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupFailed))
			g.Expect(latest.Status.DesiredNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.ActiveNodes).To(BeZero())
			g.Expect(latest.Status.FailedNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.Targets).To(HaveLen(1))
			g.Expect(latest.Status.Targets[0].Reason).To(Equal("NodeNotAuthorized"))
			jobs := nonDeletingJobs(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name))
			g.Expect(jobs).To(BeEmpty())
		}, timeout, interval).Should(Succeed())
	})

	It("aggregates partial success and failure with target diagnostics", func() {
		ns := newModelWarmupNamespace("status")
		successNode := newModelWarmupNode("status-success", nil)
		failedNode := newModelWarmupNode("status-failed", nil)
		warmup := controllerutils.NewModelWarmup(ns.Name, "status", successNode.Name)
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{{
			Nodes: &modelapi.ModelWarmupNodesTarget{Names: []string{successNode.Name, failedNode.Name}},
		}}
		warmup.Spec.Policies.Parallelism = ptr.To[int32](2)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		var jobs []batchv1.Job
		Eventually(func(g Gomega) {
			jobs = controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(2))
		}, timeout, interval).Should(Succeed())
		for _, job := range jobs {
			if controllerutils.ModelWarmupJobNode(&job) == successNode.Name {
				setJobSucceeded(job)
			} else {
				setJobFailed(job, "image pull failed")
			}
		}
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupDegraded))
			g.Expect(latest.Status.DesiredNodes).To(Equal(int32(2)))
			g.Expect(latest.Status.SucceededNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.FailedNodes).To(Equal(int32(1)))
			g.Expect(condition(latest, "Degraded").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition(latest, "Degraded").Reason).To(Equal("NodeFailed"))
			var failedTarget modelapi.ModelWarmupTargetStatus
			for _, target := range latest.Status.Targets {
				if target.NodeName == failedNode.Name {
					failedTarget = target
				}
			}
			g.Expect(failedTarget.Phase).To(Equal(modelapi.ModelWarmupTargetFailed))
			g.Expect(failedTarget.Reason).To(Equal("Failed"))
			g.Expect(failedTarget.Message).To(Equal("image pull failed"))
			g.Expect(failedTarget.LastTransitionTime).NotTo(BeNil())
			for _, job := range controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name) {
				g.Expect(job.Spec.TTLSecondsAfterFinished).To(Equal(ptr.To[int32](60)))
			}
		}, timeout, interval).Should(Succeed())
	})

	It("reports missing nodes and carries per-Job timeout and retry settings", func() {
		ns := newModelWarmupNamespace("missing")
		warmup := controllerutils.NewModelWarmup(ns.Name, "missing", "node-not-present")
		warmup.Spec.Policies.JobTimeoutSeconds = ptr.To[int64](1)
		warmup.Spec.Policies.RetryLimit = ptr.To[int32](4)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupFailed))
			g.Expect(latest.Status.DesiredNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.FailedNodes).To(Equal(int32(1)))
			g.Expect(latest.Status.Targets[0].Reason).To(Equal("NodeNotFound"))
			g.Expect(latest.Status.Targets[0].Message).NotTo(BeEmpty())
			g.Expect(condition(latest, "Degraded").Status).To(Equal(metav1.ConditionTrue))
		}, timeout, interval).Should(Succeed())
	})

	It("waits with a clear status when a selector resolves no nodes", func() {
		ns := newModelWarmupNamespace("empty-selector")
		warmup := controllerutils.NewModelWarmup(ns.Name, "empty-selector", "unused")
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{{
			NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
				"pool": "not-present",
			}},
		}}
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupPending))
			g.Expect(latest.Status.DesiredNodes).To(BeZero())
			g.Expect(condition(latest, "Progressing").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(condition(latest, "Progressing").Reason).To(Equal("NoTargetsResolved"))
		}, timeout, interval).Should(Succeed())
	})

	It("tracks Continuous membership by Node UID across join leave rejoin and replacement", func() {
		ns := newModelWarmupNamespace("continuous-membership")
		first := newModelWarmupNode("continuous-membership-a", map[string]string{"continuous-pool": "member"})
		warmup := newContinuousModelWarmup(ns.Name, "continuous-membership", first.Name)
		warmup.Spec.Targets = []modelapi.ModelWarmupTarget{{
			NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"continuous-pool": "member"}},
		}}
		warmup.Spec.Policies.Parallelism = ptr.To[int32](2)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		var firstJob batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			firstJob = jobs[0]
			g.Expect(firstJob.Annotations[modelwarmup.TargetNodeUIDAnnotationKey]).To(Equal(string(first.UID)))
			g.Expect(firstJob.Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("1"))
		}, timeout, interval).Should(Succeed())
		setJobSucceeded(firstJob)
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupReady))
			g.Expect(latest.Status.LastConvergedTime).NotTo(BeNil())
		}, timeout, interval).Should(Succeed())

		second := newModelWarmupNode("continuous-membership-b", map[string]string{"continuous-pool": "member"})
		var secondJob batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(2))
			for _, job := range jobs {
				if controllerutils.ModelWarmupJobNode(&job) == second.Name {
					secondJob = job
				}
			}
			g.Expect(secondJob.Name).NotTo(BeEmpty())
			g.Expect(getModelWarmup(g, warmup).Status.Phase).To(Equal(modelapi.ModelWarmupRunning))
		}, timeout, interval).Should(Succeed())
		setJobSucceeded(secondJob)
		Eventually(func(g Gomega) {
			g.Expect(getModelWarmup(g, warmup).Status.Phase).To(Equal(modelapi.ModelWarmupReady))
		}, timeout, interval).Should(Succeed())

		latestFirst := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(first), latestFirst)).To(Succeed())
		delete(latestFirst.Labels, "continuous-pool")
		Expect(k8sClient.Update(ctx, latestFirst)).To(Succeed())
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			g.Expect(controllerutils.ModelWarmupJobNode(&jobs[0])).To(Equal(second.Name))
			g.Expect(getModelWarmup(g, warmup).Status.DesiredNodes).To(Equal(int32(1)))
		}, timeout, interval).Should(Succeed())

		latestFirst.Labels["continuous-pool"] = "member"
		Expect(k8sClient.Update(ctx, latestFirst)).To(Succeed())
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(2))
			for _, job := range jobs {
				if controllerutils.ModelWarmupJobNode(&job) == first.Name {
					g.Expect(job.Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("1"))
				}
			}
		}, timeout, interval).Should(Succeed())

		oldUID := latestFirst.UID
		Expect(k8sClient.Delete(ctx, latestFirst)).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(latestFirst), &corev1.Node{})
		}, timeout, interval).Should(HaveOccurred())
		replacement := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: latestFirst.Name, Labels: map[string]string{
			"continuous-pool":                 "member",
			modelwarmup.ResourcePoolLabelKey:  "integration",
			modelwarmup.WarmupEnabledLabelKey: modelwarmup.WarmupEnabledLabelValue,
		}}}
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, replacement) })
		Expect(replacement.UID).NotTo(Equal(oldUID))
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			found := false
			for _, job := range jobs {
				if controllerutils.ModelWarmupJobNode(&job) == replacement.Name {
					g.Expect(job.Annotations[modelwarmup.TargetNodeUIDAnnotationKey]).To(Equal(string(replacement.UID)))
					g.Expect(job.Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("1"))
					found = true
				}
			}
			g.Expect(found).To(BeTrue())
		}, timeout, interval).Should(Succeed())
	})

	It("bounds Continuous retries and lets manual Job deletion start a new cycle", func() {
		ns := newModelWarmupNamespace("continuous-retry")
		node := newModelWarmupNode("continuous-retry", nil)
		warmup := newContinuousModelWarmup(ns.Name, "continuous-retry", node.Name)
		warmup.Spec.Policies.ContinuousRetryLimit = ptr.To[int32](1)
		warmup.Spec.Policies.ContinuousRetryIntervalSeconds = ptr.To[int64](1)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		var first batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			first = jobs[0]
		}, timeout, interval).Should(Succeed())
		setJobFailed(first, "first failure")

		var second batchv1.Job
		Eventually(func(g Gomega) {
			jobs := nonDeletingJobs(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name))
			g.Expect(jobs).To(HaveLen(1))
			second = jobs[0]
			g.Expect(second.Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("2"))
		}, timeout, interval).Should(Succeed())
		setJobFailed(second, "second failure")
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupDegraded))
			g.Expect(condition(latest, "Progressing").Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition(latest, "Degraded").Status).To(Equal(metav1.ConditionTrue))
			g.Expect(latest.Status.Targets).To(HaveLen(1))
			g.Expect(latest.Status.Targets[0].Attempt).To(Equal(int32(2)))
		}, timeout, interval).Should(Succeed())

		Expect(k8sClient.Delete(ctx, &second,
			client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
		Eventually(func(g Gomega) {
			jobs := nonDeletingJobs(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name))
			g.Expect(jobs).To(HaveLen(1))
			g.Expect(jobs[0].Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("1"))
			g.Expect(jobs[0].Name).NotTo(HaveSuffix("-a2"))
		}, timeout, interval).Should(Succeed())
	})

	It("reconciles Continuous authorization when only the Namespace pool changes", func() {
		ns := newModelWarmupNamespace("continuous-namespace-pool")
		node := newModelWarmupNode("continuous-namespace-pool", nil)
		warmup := newContinuousModelWarmup(ns.Name, "continuous-namespace-pool", node.Name)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())

		var original batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			original = jobs[0]
		}, timeout, interval).Should(Succeed())
		setJobSucceeded(original)
		Eventually(func(g Gomega) {
			g.Expect(getModelWarmup(g, warmup).Status.Phase).To(Equal(modelapi.ModelWarmupReady))
		}, timeout, interval).Should(Succeed())

		latestNamespace := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), latestNamespace)).To(Succeed())
		delete(latestNamespace.Labels, modelwarmup.ResourcePoolLabelKey)
		Expect(k8sClient.Update(ctx, latestNamespace)).To(Succeed())
		Eventually(func(g Gomega) {
			latest := getModelWarmup(g, warmup)
			g.Expect(latest.Status.Phase).To(Equal(modelapi.ModelWarmupPending))
			g.Expect(latest.Status.DesiredNodes).To(BeZero())
			g.Expect(condition(latest, "Ready").Reason).To(Equal("NamespacePoolNotConfigured"))
			jobs := nonDeletingJobs(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name))
			g.Expect(jobs).To(BeEmpty())
		}, timeout, interval).Should(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), latestNamespace)).To(Succeed())
		latestNamespace.Labels[modelwarmup.ResourcePoolLabelKey] = "integration"
		Expect(k8sClient.Update(ctx, latestNamespace)).To(Succeed())
		Eventually(func(g Gomega) {
			jobs := nonDeletingJobs(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name))
			g.Expect(jobs).To(HaveLen(1))
			g.Expect(jobs[0].UID).NotTo(Equal(original.UID))
			g.Expect(jobs[0].Annotations[modelwarmup.AttemptAnnotationKey]).To(Equal("1"))
			g.Expect(getModelWarmup(g, warmup).Status.Phase).To(Equal(modelapi.ModelWarmupRunning))
		}, timeout, interval).Should(Succeed())
	})

	It("keeps multiple Once and Continuous ModelWarmups isolated while coexisting", func() {
		ns := newModelWarmupNamespace("coexist")
		first := newModelWarmupNode("coexist-a", map[string]string{"coexist-pool": "member"})
		onceExplicit := controllerutils.NewModelWarmup(ns.Name, "once-explicit", first.Name)
		onceSelector := controllerutils.NewModelWarmup(ns.Name, "once-selector", first.Name)
		onceSelector.Spec.Targets = []modelapi.ModelWarmupTarget{{
			NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"coexist-pool": "member"}},
		}}
		continuousExplicit := newContinuousModelWarmup(ns.Name, "continuous-explicit", first.Name)
		continuousSelector := newContinuousModelWarmup(ns.Name, "continuous-selector", first.Name)
		continuousSelector.Spec.Targets = onceSelector.Spec.Targets
		warmups := []*modelapi.ModelWarmup{onceExplicit, onceSelector, continuousExplicit, continuousSelector}
		for _, warmup := range warmups {
			Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		}
		for _, warmup := range warmups {
			var job batchv1.Job
			Eventually(func(g Gomega) {
				jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
				g.Expect(jobs).To(HaveLen(1))
				job = jobs[0]
				g.Expect(job.Labels[modelwarmup.WarmupLabelKey]).To(Equal(string(warmup.UID)))
			}, timeout, interval).Should(Succeed())
			setJobSucceeded(job)
		}
		Eventually(func(g Gomega) {
			g.Expect(getModelWarmup(g, onceExplicit).Status.Phase).To(Equal(modelapi.ModelWarmupSucceeded))
			g.Expect(getModelWarmup(g, onceSelector).Status.Phase).To(Equal(modelapi.ModelWarmupSucceeded))
			g.Expect(getModelWarmup(g, continuousExplicit).Status.Phase).To(Equal(modelapi.ModelWarmupReady))
			g.Expect(getModelWarmup(g, continuousSelector).Status.Phase).To(Equal(modelapi.ModelWarmupReady))
		}, timeout, interval).Should(Succeed())

		second := newModelWarmupNode("coexist-b", map[string]string{"coexist-pool": "member"})
		var newContinuousJob batchv1.Job
		Eventually(func(g Gomega) {
			g.Expect(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, onceExplicit.Name)).To(HaveLen(1))
			g.Expect(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, onceSelector.Name)).To(HaveLen(1))
			g.Expect(controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, continuousExplicit.Name)).To(HaveLen(1))
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, continuousSelector.Name)
			g.Expect(jobs).To(HaveLen(2))
			for _, job := range jobs {
				if controllerutils.ModelWarmupJobNode(&job) == second.Name {
					newContinuousJob = job
				}
			}
			g.Expect(newContinuousJob.Name).NotTo(BeEmpty())
			g.Expect(getModelWarmup(g, continuousSelector).Status.Phase).To(Equal(modelapi.ModelWarmupRunning))
		}, timeout, interval).Should(Succeed())
		setJobSucceeded(newContinuousJob)
		Eventually(func(g Gomega) {
			g.Expect(getModelWarmup(g, continuousSelector).Status.Phase).To(Equal(modelapi.ModelWarmupReady))
			g.Expect(getModelWarmup(g, onceSelector).Status.Phase).To(Equal(modelapi.ModelWarmupSucceeded))
		}, timeout, interval).Should(Succeed())
	})

	It("sets the owner reference used to garbage-collect Jobs", func() {
		ns := newModelWarmupNamespace("gc")
		node := newModelWarmupNode("gc", nil)
		warmup := controllerutils.NewModelWarmup(ns.Name, "gc", node.Name)
		Expect(k8sClient.Create(ctx, warmup)).To(Succeed())
		var job batchv1.Job
		Eventually(func(g Gomega) {
			jobs := controllerutils.ListModelWarmupJobs(g, ctx, k8sClient, ns.Name, warmup.Name)
			g.Expect(jobs).To(HaveLen(1))
			job = jobs[0]
		}, timeout, interval).Should(Succeed())
		Expect(job.OwnerReferences).To(HaveLen(1))
		Expect(job.OwnerReferences[0].UID).To(Equal(warmup.UID))
		Expect(job.OwnerReferences[0].Controller).To(Equal(ptr.To(true)))
		Expect(k8sClient.Delete(ctx, warmup)).To(Succeed())
		Eventually(func(g Gomega) {
			latest := &modelapi.ModelWarmup{}
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(warmup), latest)
			g.Expect(client.IgnoreNotFound(err)).To(Succeed())
			g.Expect(err).To(HaveOccurred())
		}, timeout, interval).Should(Succeed())
	})
})

func newModelWarmupNamespace(prefix string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		GenerateName: "modelwarmup-" + prefix + "-",
		Labels:       map[string]string{modelwarmup.ResourcePoolLabelKey: "integration"},
	}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
	return ns
}

func newModelWarmupNode(name string, labels map[string]string) *corev1.Node {
	if labels == nil {
		labels = map[string]string{}
	}
	labels[modelwarmup.ResourcePoolLabelKey] = "integration"
	labels[modelwarmup.WarmupEnabledLabelKey] = modelwarmup.WarmupEnabledLabelValue
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "modelwarmup-" + name, Labels: labels}}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
	return node
}

func getModelWarmup(g Gomega, warmup *modelapi.ModelWarmup) *modelapi.ModelWarmup {
	latest := &modelapi.ModelWarmup{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(warmup), latest)).To(Succeed())
	return latest
}

func setJobSucceeded(job batchv1.Job) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job)).To(Succeed())
	job.Status.Succeeded = 1
	job.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
	}}
	Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())
}

func setJobFailed(job batchv1.Job, message string) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job)).To(Succeed())
	job.Status.Failed = 1
	failedAt := metav1.Now()
	job.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "Failed", Message: message,
		LastTransitionTime: failedAt,
	}}
	Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())
}

func newContinuousModelWarmup(namespace, name, node string) *modelapi.ModelWarmup {
	warmup := controllerutils.NewModelWarmup(namespace, name, node)
	warmup.Spec.Mode = modelapi.ModelWarmupModeContinuous
	warmup.Spec.Policies.TTLSecondsAfterFinished = nil
	warmup.Spec.Policies.ContinuousRetryLimit = ptr.To[int32](2)
	warmup.Spec.Policies.ContinuousRetryIntervalSeconds = ptr.To[int64](300)
	return warmup
}

func condition(warmup *modelapi.ModelWarmup, conditionType string) metav1.Condition {
	for _, item := range warmup.Status.Conditions {
		if item.Type == conditionType {
			return item
		}
	}
	return metav1.Condition{}
}

func nonDeletingJobs(jobs []batchv1.Job) []batchv1.Job {
	result := make([]batchv1.Job, 0, len(jobs))
	for _, job := range jobs {
		if job.DeletionTimestamp == nil {
			result = append(result, job)
		}
	}
	return result
}

func jobByName(jobs []batchv1.Job, name string) batchv1.Job {
	for _, job := range jobs {
		if job.Name == name {
			return job
		}
	}
	return batchv1.Job{}
}
