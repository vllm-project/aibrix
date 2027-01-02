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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DefaultModelWarmupParallelism                int32 = 8
	DefaultModelWarmupJobTimeoutSeconds          int64 = 1800
	DefaultModelWarmupRetryLimit                 int32 = 2
	DefaultModelWarmupTTLSecondsAfterFinished    int32 = 3600
	DefaultModelWarmupContinuousRetryLimit       int32 = 2
	DefaultModelWarmupContinuousRetryInterval    int64 = 300
	MaxModelWarmupContinuousRetryLimit           int32 = 10
	MaxModelWarmupContinuousRetryIntervalSeconds int64 = 604800
	MaxModelWarmupTargets                              = 1000
	MaxModelWarmupTargetDetails                        = 256
	MaxModelWarmupDiagnosticLength                     = 1024
	MaxModelWarmupTargetEntries                        = 32
	MaxModelWarmupImages                               = 32
	MaxModelWarmupPullSecrets                          = 32
	MaxModelWarmupCommandElements                      = 64
	MaxModelWarmupArgElements                          = 64
	MaxModelWarmupCustomInitContainers                 = 32
	MaxModelWarmupCustomContainers                     = 32
	MaxModelWarmupCustomVolumes                        = 32
	MaxModelWarmupCustomPullSecrets                    = 32
)

type ModelWarmupMode string

const (
	ModelWarmupModeOnce       ModelWarmupMode = "Once"
	ModelWarmupModeContinuous ModelWarmupMode = "Continuous"
)

type ModelWarmupSpec struct {
	// Mode controls the warmup lifecycle. Omission means Once. Continuous keeps
	// reconciling the current authorized target set as Node membership changes.
	// +optional
	Mode ModelWarmupMode `json:"mode,omitempty"`

	// Paused stops new Jobs, including Continuous retries. Existing Jobs may
	// still create Pods. Set to false to resume under the original policies.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Targets declares explicit node names and label selectors. The controller
	// resolves and deduplicates their union.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Targets []ModelWarmupTarget `json:"targets"`

	// +optional
	ImagePreload ModelWarmupImagePreload `json:"imagePreload,omitempty"`

	// +optional
	Custom *ModelWarmupCustomAction `json:"custom,omitempty"`

	// +optional
	Policies *ModelWarmupPolicies `json:"policies,omitempty"`
}

type ModelWarmupTarget struct {
	// Nodes lists explicitly selected node names.
	// +optional
	Nodes *ModelWarmupNodesTarget `json:"nodes,omitempty"`

	// NodeSelector selects nodes by labels. Empty selectors are rejected by admission.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
}

type ModelWarmupNodesTarget struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	Names []string `json:"names"`
}

type ModelWarmupImagePreload struct {
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Images []ModelWarmupImage `json:"images,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=32
	PullSecrets []corev1.LocalObjectReference `json:"pullSecrets,omitempty"`
}

type ModelWarmupImage struct {
	Image string `json:"image"`

	// Command must name an executable present in the image and exit zero
	// without starting the inference server. There is no portable default.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Command []string `json:"command"`

	// +optional
	// +kubebuilder:validation:MaxItems=64
	Args []string `json:"args,omitempty"`

	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
}

type ModelWarmupCustomAction struct {
	// +optional
	// +kubebuilder:validation:MaxItems=32
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=32
	Containers []corev1.Container `json:"containers,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=32
	Volumes []corev1.Volume `json:"volumes,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=32
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

type ModelWarmupPolicies struct {
	// +optional
	// +kubebuilder:validation:Minimum=1
	Parallelism *int32 `json:"parallelism,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	JobTimeoutSeconds *int64 `json:"jobTimeoutSeconds,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	RetryLimit *int32 `json:"retryLimit,omitempty"`
	// ContinuousRetryLimit is the number of additional Jobs allowed after the
	// first Job reaches terminal failure in Continuous mode.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	ContinuousRetryLimit *int32 `json:"continuousRetryLimit,omitempty"`
	// ContinuousRetryIntervalSeconds is the fixed delay between terminally
	// failed Job attempts in Continuous mode.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=604800
	ContinuousRetryIntervalSeconds *int64 `json:"continuousRetryIntervalSeconds,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

type ModelWarmupPhase string

const (
	ModelWarmupPending   ModelWarmupPhase = "Pending"
	ModelWarmupRunning   ModelWarmupPhase = "Running"
	ModelWarmupSucceeded ModelWarmupPhase = "Succeeded"
	ModelWarmupFailed    ModelWarmupPhase = "Failed"
	ModelWarmupDegraded  ModelWarmupPhase = "Degraded"
	ModelWarmupReady     ModelWarmupPhase = "Ready"
)

type ModelWarmupTargetPhase string

const (
	ModelWarmupTargetPending   ModelWarmupTargetPhase = "Pending"
	ModelWarmupTargetRunning   ModelWarmupTargetPhase = "Running"
	ModelWarmupTargetSucceeded ModelWarmupTargetPhase = "Succeeded"
	ModelWarmupTargetFailed    ModelWarmupTargetPhase = "Failed"
)

type ModelWarmupTargetStatus struct {
	NodeName string `json:"nodeName"`
	// +optional
	Source string `json:"source,omitempty"`
	// +optional
	SourceCount int32 `json:"sourceCount,omitempty"`
	// +optional
	Revision string `json:"revision,omitempty"`
	// +optional
	JobName string `json:"jobName,omitempty"`
	// Attempt is one-based for Jobs managed in Continuous mode.
	// +optional
	Attempt int32 `json:"attempt,omitempty"`
	// +optional
	Phase ModelWarmupTargetPhase `json:"phase,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
}

type ModelWarmupStatus struct {
	// +optional
	Phase ModelWarmupPhase `json:"phase,omitempty"`
	// +optional
	ObservedRevision string `json:"observedRevision,omitempty"`
	// +optional
	DesiredNodes int32 `json:"desiredNodes,omitempty"`
	// +optional
	ActiveNodes int32 `json:"activeNodes,omitempty"`
	// +optional
	SucceededNodes int32 `json:"succeededNodes,omitempty"`
	// +optional
	FailedNodes int32 `json:"failedNodes,omitempty"`
	// OmittedTargetDetails is the number of pending or failed target details
	// omitted to keep the status object bounded.
	// +optional
	OmittedTargetDetails int32 `json:"omittedTargetDetails,omitempty"`
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// LastConvergedTime records the most recent transition into Ready for a
	// Continuous ModelWarmup.
	// +optional
	LastConvergedTime *metav1.Time `json:"lastConvergedTime,omitempty"`
	// +optional
	Targets []ModelWarmupTargetStatus `json:"targets,omitempty"`
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=mw
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.status.desiredNodes`
// +kubebuilder:printcolumn:name="Succeeded",type=integer,JSONPath=`.status.succeededNodes`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failedNodes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelWarmup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelWarmupSpec   `json:"spec,omitempty"`
	Status ModelWarmupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelWarmupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelWarmup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ModelWarmup{}, &ModelWarmupList{})
}
