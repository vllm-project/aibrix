/*
Copyright 2024 The Aibrix Team.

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

package webhook

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	autoscalingv1alpha1 "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	scalingctx "github.com/vllm-project/aibrix/pkg/controller/podautoscaler/context"
	"github.com/vllm-project/aibrix/pkg/utils/pametrics"
	"github.com/vllm-project/aibrix/pkg/utils/paschedules"
)

// nolint:unused
// log is for logging in this package.
var podautoscalerlog = logf.Log.WithName("podautoscaler-resource")

const (
	maxMetricWindowSeconds      = int64(3600)
	defaultObserveWindowSeconds = int64(180)
	defaultPanicWindowSeconds   = int64(60)
)

// SetupPodAutoscalerWebhookWithManager registers the webhook for PodAutoscaler in the manager.
func SetupPodAutoscalerWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).For(&autoscalingv1alpha1.PodAutoscaler{}).
		WithValidator(&PodAutoscalerCustomValidator{}).
		WithDefaulter(&PodAutoscalerCustomDefaulter{}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// +kubebuilder:webhook:path=/mutate-autoscaling-aibrix-ai-v1alpha1-podautoscaler,mutating=true,failurePolicy=ignore,sideEffects=None,groups=autoscaling.aibrix.ai,resources=podautoscalers,verbs=create;update,versions=v1alpha1,name=mpodautoscaler-v1alpha1.kb.io,admissionReviewVersions=v1

// PodAutoscalerCustomDefaulter struct is responsible for setting default values on the custom resource of the
// Kind PodAutoscaler when those are created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type PodAutoscalerCustomDefaulter struct {
}

var _ webhook.CustomDefaulter = &PodAutoscalerCustomDefaulter{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the Kind PodAutoscaler.
func (d *PodAutoscalerCustomDefaulter) Default(_ context.Context, obj runtime.Object) error {
	podautoscaler, ok := obj.(*autoscalingv1alpha1.PodAutoscaler)

	if !ok {
		return fmt.Errorf("expected an PodAutoscaler object but got %T", obj)
	}
	podautoscalerlog.Info("Defaulting for PodAutoscaler", "name", podautoscaler.GetName())
	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: The 'path' attribute must follow a specific pattern and should not be modified directly here.
// Modifying the path for an invalid path can cause API server errors; failing to locate the webhook.
// +kubebuilder:webhook:path=/validate-autoscaling-aibrix-ai-v1alpha1-podautoscaler,mutating=false,failurePolicy=ignore,sideEffects=None,groups=autoscaling.aibrix.ai,resources=podautoscalers,verbs=create;update,versions=v1alpha1,name=vpodautoscaler-v1alpha1.kb.io,admissionReviewVersions=v1

// PodAutoscalerCustomValidator struct is responsible for validating the PodAutoscaler resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type PodAutoscalerCustomValidator struct {
}

var _ webhook.CustomValidator = &PodAutoscalerCustomValidator{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type PodAutoscaler.
func (v *PodAutoscalerCustomValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	podautoscaler, ok := obj.(*autoscalingv1alpha1.PodAutoscaler)
	if !ok {
		return nil, fmt.Errorf("expected a PodAutoscaler object but got %T", obj)
	}
	podautoscalerlog.Info("Validation for PodAutoscaler upon creation", "name", podautoscaler.GetName())
	return nil, v.validatePodAutoscaler(podautoscaler)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type PodAutoscaler.
func (v *PodAutoscalerCustomValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	podautoscaler, ok := newObj.(*autoscalingv1alpha1.PodAutoscaler)
	if !ok {
		return nil, fmt.Errorf("expected a PodAutoscaler object for the newObj but got %T", newObj)
	}
	podautoscalerlog.Info("Validation for PodAutoscaler upon update", "name", podautoscaler.GetName())

	// A nil old object only disables the ratchets, so every value is checked.
	oldPodAutoscaler, _ := oldObj.(*autoscalingv1alpha1.PodAutoscaler)
	return nil, v.validatePodAutoscalerUpdate(oldPodAutoscaler, podautoscaler)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type PodAutoscaler.
func (v *PodAutoscalerCustomValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	podautoscaler, ok := obj.(*autoscalingv1alpha1.PodAutoscaler)
	if !ok {
		return nil, fmt.Errorf("expected a PodAutoscaler object but got %T", obj)
	}
	podautoscalerlog.Info("Validation for PodAutoscaler upon deletion", "name", podautoscaler.GetName())
	return nil, nil
}

// validatePodAutoscaler performs all validations for a new PodAutoscaler.
func (v *PodAutoscalerCustomValidator) validatePodAutoscaler(pa *autoscalingv1alpha1.PodAutoscaler) error {
	return v.validatePodAutoscalerUpdate(nil, pa)
}

// validatePodAutoscalerUpdate performs all validations for pa. old is the
// stored object on update and nil on create.
func (v *PodAutoscalerCustomValidator) validatePodAutoscalerUpdate(old, pa *autoscalingv1alpha1.PodAutoscaler) error {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	allErrs = append(allErrs, validateAnnotations(old, pa)...)

	allErrs = append(allErrs, validateScaleTargetRef(old, pa, specPath)...)
	allErrs = append(allErrs, validateReplicaBounds(pa, specPath)...)
	allErrs = append(allErrs, validateMetricWindows(pa, specPath)...)
	allErrs = append(allErrs, validateSchedules(pa, specPath)...)
	allErrs = append(allErrs, validateScalingStrategy(pa, specPath)...)
	allErrs = append(allErrs, validateMetricsSources(pa, specPath)...)
	allErrs = append(allErrs, validatePredictive(pa, specPath)...)

	if len(allErrs) == 0 {
		return nil
	}

	return apierrors.NewInvalid(
		schema.GroupKind{Group: autoscalingv1alpha1.GroupVersion.Group, Kind: "PodAutoscaler"},
		pa.Name,
		allErrs,
	)
}

// validateAnnotations rejects autoscaling annotations whose value the
// controller cannot use, such as a scale rate below 1 or a non-finite number.
//
// These values were accepted before this check existed, so an update only
// fails on a value it adds or changes. An object that already carries an
// unusable value can still be updated; the controller ignores that value and
// keeps the default for the setting.
func validateAnnotations(old, pa *autoscalingv1alpha1.PodAutoscaler) field.ErrorList {
	var errs field.ErrorList
	annotationsPath := field.NewPath("metadata", "annotations")
	for _, annotationErr := range scalingctx.ValidateAnnotations(pa.Annotations) {
		if old != nil {
			if oldValue, ok := old.Annotations[annotationErr.Key]; ok && oldValue == annotationErr.Value {
				continue
			}
		}
		errs = append(errs, field.Invalid(annotationsPath.Key(annotationErr.Key), annotationErr.Value, annotationErr.Err.Error()))
	}
	return errs
}

func validateScaleTargetRef(old, pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	targetRef := pa.Spec.ScaleTargetRef
	targetRefPath := specPath.Child("scaleTargetRef")
	if targetRef.Name == "" {
		errs = append(errs, field.Required(targetRefPath.Child("name"), "must be set"))
	}
	if targetRef.Kind == "" {
		errs = append(errs, field.Required(targetRefPath.Child("kind"), "must be set"))
	}
	// Another namespace was accepted before this check existed, so an update
	// only fails when it adds or changes one.
	unchanged := old != nil && old.Spec.ScaleTargetRef.Namespace == targetRef.Namespace
	if targetRef.Namespace != "" && targetRef.Namespace != pa.Namespace && !unchanged {
		errs = append(errs, field.Invalid(targetRefPath.Child("namespace"), targetRef.Namespace,
			"must be empty or the namespace of the PodAutoscaler"))
	}
	return errs
}

func validateReplicaBounds(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if pa.Spec.MinReplicas != nil && *pa.Spec.MinReplicas < 0 {
		errs = append(errs, field.Invalid(specPath.Child("minReplicas"), pa.Spec.MinReplicas, "must not be negative"))
	}
	if pa.Spec.MaxReplicas <= 0 {
		errs = append(errs, field.Invalid(specPath.Child("maxReplicas"), pa.Spec.MaxReplicas, "must be positive"))
	}
	if pa.Spec.MinReplicas != nil && pa.Spec.MaxReplicas < *pa.Spec.MinReplicas {
		minPath := specPath.Child("minReplicas")
		maxPath := specPath.Child("maxReplicas")
		errs = append(errs,
			field.Invalid(minPath, pa.Spec.MinReplicas, "cannot be greater than maxReplicas"),
			field.Invalid(maxPath, pa.Spec.MaxReplicas, "cannot be less than minReplicas"),
		)
	}
	return errs
}

func validateScalingStrategy(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	validStrategies := map[autoscalingv1alpha1.ScalingStrategyType]bool{
		autoscalingv1alpha1.HPA: true,
		autoscalingv1alpha1.KPA: true,
		autoscalingv1alpha1.APA: true,
	}
	if !validStrategies[pa.Spec.ScalingStrategy] {
		strategyPath := specPath.Child("scalingStrategy")
		errs = append(errs, field.NotSupported(strategyPath, pa.Spec.ScalingStrategy, []string{
			string(autoscalingv1alpha1.HPA),
			string(autoscalingv1alpha1.KPA),
			string(autoscalingv1alpha1.APA),
		}))
	}
	if err := validateHPARoleSubtarget(pa, specPath); err != nil {
		errs = append(errs, err)
	}
	if err := validateRoleSubtargetKind(pa, specPath); err != nil {
		errs = append(errs, err)
	}
	return errs
}

func validateMetricsSources(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	metricsPath := specPath.Child("metricsSources")
	if len(pa.Spec.MetricsSources) < 1 {
		errs = append(
			errs,
			field.Invalid(metricsPath, pa.Spec.MetricsSources, "at least one metricsSource is required"),
		)
	}
	for i := range pa.Spec.MetricsSources {
		ms := &pa.Spec.MetricsSources[i]
		errs = append(errs, validateMetricSource(ms, pa.Spec.ScalingStrategy, metricsPath.Index(i))...)
	}
	return errs
}

func validateMetricSource(ms *autoscalingv1alpha1.MetricSource, strategy autoscalingv1alpha1.ScalingStrategyType, msPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if ms.TargetMetric == "" {
		errs = append(errs, field.Required(msPath.Child("targetMetric"), "must be set"))
	}
	errs = append(errs, validateMetricTargetValue(ms, strategy, msPath)...)

	switch ms.MetricSourceType {
	case autoscalingv1alpha1.POD:
		errs = append(errs, validatePodMetricSource(ms, msPath)...)
	case autoscalingv1alpha1.EXTERNAL, autoscalingv1alpha1.DOMAIN:
		errs = append(errs, validateEndpointMetricSource(ms, msPath)...)
	case autoscalingv1alpha1.RESOURCE:
		errs = append(errs, validateResourceMetricSource(ms, msPath)...)
	case autoscalingv1alpha1.CUSTOM:
		// No required fields for custom metrics.
	default:
		errs = append(errs, field.NotSupported(msPath.Child("metricSourceType"), ms.MetricSourceType, []string{
			string(autoscalingv1alpha1.POD),
			string(autoscalingv1alpha1.EXTERNAL),
			string(autoscalingv1alpha1.DOMAIN),
			string(autoscalingv1alpha1.RESOURCE),
			string(autoscalingv1alpha1.CUSTOM),
		}))
	}
	return errs
}

func validateMetricTargetValue(ms *autoscalingv1alpha1.MetricSource, strategy autoscalingv1alpha1.ScalingStrategyType, msPath *field.Path) field.ErrorList {
	if ms.TargetValue == "" {
		return field.ErrorList{field.Required(msPath.Child("targetValue"), "must be set")}
	}

	var err error
	if strategy == autoscalingv1alpha1.HPA {
		_, err = pametrics.ParseHPATargetValue(ms.TargetValue, ms.TargetMetric)
	} else {
		_, err = pametrics.ParseTargetValue(ms.TargetValue)
	}
	if err != nil {
		return field.ErrorList{field.Invalid(msPath.Child("targetValue"), ms.TargetValue, err.Error())}
	}
	return nil
}

func validatePodMetricSource(ms *autoscalingv1alpha1.MetricSource, msPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if ms.ProtocolType == "" {
		errs = append(errs, field.Required(msPath.Child("protocolType"), "required for metricSourceType=pod"))
	}
	if ms.Port == "" {
		errs = append(errs, field.Required(msPath.Child("port"), "required for metricSourceType=pod"))
	}
	if ms.Path == "" {
		errs = append(errs, field.Required(msPath.Child("path"), "required for metricSourceType=pod"))
	}
	return errs
}

func validateEndpointMetricSource(ms *autoscalingv1alpha1.MetricSource, msPath *field.Path) field.ErrorList {
	if ms.Endpoint == "" {
		return nil
	}

	var errs field.ErrorList
	if ms.ProtocolType == "" {
		errs = append(
			errs,
			field.Required(msPath.Child("protocolType"), "required for metricSourceType=external/domain"),
		)
	}
	if ms.Path == "" {
		errs = append(errs, field.Required(msPath.Child("path"), "required for metricSourceType=external/domain"))
	}
	return errs
}

func validateResourceMetricSource(ms *autoscalingv1alpha1.MetricSource, msPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	validMetrics := map[string]bool{"cpu": true, "memory": true}
	if !validMetrics[ms.TargetMetric] {
		errs = append(
			errs,
			field.NotSupported(msPath.Child("targetMetric"), ms.TargetMetric, []string{"cpu", "memory"}),
		)
	}
	if ms.Port != "" {
		errs = append(errs, field.Forbidden(msPath.Child("port"), "not allowed for metricSourceType=resource"))
	}
	if ms.Endpoint != "" {
		errs = append(errs, field.Forbidden(msPath.Child("endpoint"), "not allowed for metricSourceType=resource"))
	}
	if ms.Path != "" {
		errs = append(errs, field.Forbidden(msPath.Child("path"), "not allowed for metricSourceType=resource"))
	}
	if ms.ProtocolType != "" {
		errs = append(
			errs,
			field.Forbidden(msPath.Child("protocolType"), "not allowed for metricSourceType=resource"),
		)
	}
	return errs
}

// validatePredictive checks the predictive block. The mode and horizon bounds
// are also enforced by the CRD schema; validating them here keeps the error
// messages consistent with the rest of the spec validation.
func validatePredictive(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	spec := pa.Spec.Predictive
	if spec == nil {
		return nil
	}

	var errs field.ErrorList
	predictivePath := specPath.Child("predictive")

	if pa.Spec.ScalingStrategy == autoscalingv1alpha1.HPA {
		errs = append(errs, field.Forbidden(predictivePath,
			"not supported with scalingStrategy=HPA; the HPA strategy delegates the decision to the native HPA resource"))
	}

	if spec.Mode != "" &&
		spec.Mode != autoscalingv1alpha1.PredictiveModePreview &&
		spec.Mode != autoscalingv1alpha1.PredictiveModeAuto {
		errs = append(errs, field.NotSupported(predictivePath.Child("mode"), spec.Mode, []string{
			string(autoscalingv1alpha1.PredictiveModePreview),
			string(autoscalingv1alpha1.PredictiveModeAuto),
		}))
	}

	if spec.HorizonSeconds != nil && (*spec.HorizonSeconds < 1 || *spec.HorizonSeconds > maxMetricWindowSeconds) {
		errs = append(errs, field.Invalid(predictivePath.Child("horizonSeconds"), *spec.HorizonSeconds,
			fmt.Sprintf("must be between 1 and %d", maxMetricWindowSeconds)))
	}

	return errs
}

func validateSchedules(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	for _, err := range paschedules.Validate(pa) {
		errs = append(errs, field.Invalid(specPath.Child("schedules"), pa.Spec.Schedules, err.Error()))
	}
	return errs
}

func validateHPARoleSubtarget(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) *field.Error {
	if pa.Spec.ScalingStrategy != autoscalingv1alpha1.HPA ||
		pa.Spec.SubTargetSelector == nil ||
		pa.Spec.SubTargetSelector.RoleName == "" {
		return nil
	}

	return field.Forbidden(
		specPath.Child("subTargetSelector").Child("roleName"),
		"not supported with scalingStrategy=HPA; use APA or KPA for StormService role-level autoscaling",
	)
}

func validateRoleSubtargetKind(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) *field.Error {
	if pa.Spec.SubTargetSelector == nil || pa.Spec.SubTargetSelector.RoleName == "" {
		return nil
	}
	if pa.Spec.ScaleTargetRef.Kind == "" || pa.Spec.ScaleTargetRef.Kind == "StormService" {
		return nil
	}
	return field.Forbidden(
		specPath.Child("subTargetSelector").Child("roleName"),
		"only supported for StormService",
	)
}

func validateMetricWindows(pa *autoscalingv1alpha1.PodAutoscaler, specPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	observeWindow := defaultObserveWindowSeconds
	if pa.Spec.ObserveWindowSeconds != nil {
		observeWindow = *pa.Spec.ObserveWindowSeconds
		if observeWindow <= 0 {
			allErrs = append(allErrs, field.Invalid(specPath.Child("observeWindowSeconds"), observeWindow, "must be greater than 0"))
		}
		if observeWindow > maxMetricWindowSeconds {
			allErrs = append(allErrs, field.Invalid(specPath.Child("observeWindowSeconds"), observeWindow, fmt.Sprintf("must be less than or equal to %d", maxMetricWindowSeconds)))
		}
	}

	panicWindow := defaultPanicWindowSeconds
	if pa.Spec.PanicWindowSeconds != nil {
		panicWindow = *pa.Spec.PanicWindowSeconds
		if panicWindow <= 0 {
			allErrs = append(allErrs, field.Invalid(specPath.Child("panicWindowSeconds"), panicWindow, "must be greater than 0"))
		}
		if panicWindow > maxMetricWindowSeconds {
			allErrs = append(allErrs, field.Invalid(specPath.Child("panicWindowSeconds"), panicWindow, fmt.Sprintf("must be less than or equal to %d", maxMetricWindowSeconds)))
		}
	}
	if panicWindow > observeWindow {
		allErrs = append(allErrs, field.Invalid(specPath.Child("panicWindowSeconds"), panicWindow, "must be less than or equal to observeWindowSeconds"))
	}

	return allErrs
}
