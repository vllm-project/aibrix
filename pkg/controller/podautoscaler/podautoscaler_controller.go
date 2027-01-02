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

// Package podautoscaler provides controllers for managing PodAutoscaler resources.
// The controller supports three scaling strategies:
// - HPA: Creates and manages Kubernetes HorizontalPodAutoscaler resources (KEDA-like wrapper)
// - KPA: Knative-style Pod Autoscaling with panic/stable windows
// - APA: Application-specific Pod Autoscaling with custom metrics
//
// Architecture:
// - Stateless autoscaler management: AutoScalers are created on-demand for each reconciliation
// - HPA wrapper: For HPA strategy, we create and manage actual K8s HPA resources
// - Custom scaling: For KPA/APA, we directly compute and apply scaling decisions
package podautoscaler

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"time"

	autoscalingv1alpha1 "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/config"
	scalingctx "github.com/vllm-project/aibrix/pkg/controller/podautoscaler/context"
	"github.com/vllm-project/aibrix/pkg/controller/podautoscaler/metrics"
	"github.com/vllm-project/aibrix/pkg/controller/podautoscaler/monitor"
	podutils "github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/pametrics"
	"github.com/vllm-project/aibrix/pkg/utils/paschedules"
	"k8s.io/apimachinery/pkg/labels"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/discovery"
	memcache "k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/metrics/pkg/client/clientset/versioned"
	custommetrics "k8s.io/metrics/pkg/client/custom_metrics"
	externalmetrics "k8s.io/metrics/pkg/client/external_metrics"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	RayClusterFleet = "RayClusterFleet"
	StormService    = "StormService"
)

const (
	ConditionPaused        = "Paused"
	ConditionReady         = "Ready"
	ConditionValidSpec     = "ValidSpec"
	ConditionConflict      = "MultiPodAutoscalerConflict"
	ConditionScalingActive = "ScalingActive"
	ConditionAbleToScale   = "AbleToScale"

	ReasonPaused                    = "PausedByUser"
	ReasonAsExpected                = "AsExpected"
	ReasonReconcilingScaleDiff      = "ReconcilingScaleDiff"
	ReasonStable                    = "Stable"
	ReasonInvalidScalingStrategy    = "InvalidScalingStrategy"
	ReasonInvalidBounds             = "InvalidBounds"
	ReasonMissingTargetRef          = "MissingScaleTargetRef"
	ReasonMetricsConfigError        = "MetricsConfigError"
	ReasonInvalidSpec               = "InvalidSpec"
	ReasonConfigured                = "Configured"
	ReasonPendingReplicas           = "PendingReplicas"
	ReasonFailedComputeScale        = "FailedComputeScale"
	ReasonFailedGetMetrics          = "FailedGetMetrics"
	ReasonRecoveredMetrics          = "RecoveredMetrics"
	ReasonScaleDownHeld             = "ScaleDownHeld"
	maxScalingHistorySize           = 5
	minScalingHistoryRecordInterval = 5 * time.Second
	maxMetricWindowSeconds          = int64(3600)
)

var (
	DefaultResyncInterval           = 10 * time.Second
	DefaultRequeueDuration          = 10 * time.Second
	DefaultReconcileTimeoutDuration = 10 * time.Second
)

// Add creates a new PodAutoscaler Controller and adds it to the Manager with default RBAC.
// The Manager will set fields on the Controller and Start it when the Manager is Started.
func Add(mgr manager.Manager, runtimeConfig config.RuntimeConfig) error {
	r, err := newReconciler(mgr, runtimeConfig)
	if err != nil {
		return err
	}
	return add(mgr, r)
}

// newReconciler returns a new reconcile.Reconciler
func newReconciler(mgr manager.Manager, runtimeConfig config.RuntimeConfig) (reconcile.Reconciler, error) {
	// Create Kubernetes metrics clients
	restConfig := mgr.GetConfig()

	// Resource metrics client (for cpu, memory metrics from metrics.k8s.io)
	resourceClient, err := versioned.NewForConfig(restConfig)
	if err != nil {
		klog.Warningf("Failed to create resource metrics client: %v. Resource metrics will be unavailable.", err)
		resourceClient = nil
	}

	// Custom metrics client (for custom.metrics.k8s.io API)
	// Requires proper AvailableAPIsGetter implementation
	disc, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("discovery client: %w", err)
	}
	cached := memcache.NewMemCacheClient(disc)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(cached)
	apis := custommetrics.NewAvailableAPIsGetter(disc)
	customClient := custommetrics.NewForConfig(restConfig, mapper, apis)
	externalClient, err := externalmetrics.NewForConfig(restConfig)
	if err != nil {
		klog.Warningf("Failed to create external metrics client: %v. Kubernetes external metrics will be unavailable.", err)
		externalClient = nil
	}

	workloadScaleClient := NewWorkloadScale(mgr.GetClient(), mgr.GetRESTMapper())

	// Create factory with all metric fetcher types
	factory := metrics.NewDefaultMetricFetcherFactory(resourceClient, customClient, externalClient)

	// Create a unified autoscaler that can handle all strategies
	// It will be configured per-request based on PodAutoscaler spec
	autoScaler := NewDefaultAutoScaler(factory, mgr.GetClient())

	// Instantiate a new PodAutoscalerReconciler with the given manager's client and scheme
	reconciler := &PodAutoscalerReconciler{
		Client:              mgr.GetClient(),
		apiReader:           mgr.GetAPIReader(),
		Scheme:              mgr.GetScheme(),
		EventRecorder:       mgr.GetEventRecorderFor("PodAutoscaler"),
		Mapper:              mgr.GetRESTMapper(),
		workloadScaleClient: workloadScaleClient,
		resyncInterval:      DefaultResyncInterval,
		eventCh:             make(chan event.GenericEvent),
		autoScaler:          autoScaler,
		RuntimeConfig:       runtimeConfig,
		recommendations:     make(map[string][]timestampedRecommendation),
		monitor:             monitor.New(),
		scalingTargetToPA:   make(map[string]ktypes.NamespacedName),
		paToScalingKey:      make(map[ktypes.NamespacedName]string),
	}

	return reconciler, nil
}

// for hpa related changes, let's make sure we only enqueue related PodAutoscaler objects
func filterHPAObject(ctx context.Context, object client.Object) []reconcile.Request {
	hpa, ok := object.(*autoscalingv2.HorizontalPodAutoscaler)
	if !ok {
		klog.Warningf("unexpected object type: %T, %s:%s, HPA object is expected here.", object, object.GetNamespace(), object.GetName())
		return nil
	}

	// Iterate through ownerReferences to find the PodAutoscaler.
	// if found, enqueue the managing PodAutoscaler object
	for _, ownerRef := range hpa.OwnerReferences {
		if ownerRef.Kind == podAutoscalerKind && ownerRef.Controller != nil && *ownerRef.Controller {
			// Enqueue the managing PodAutoscaler object
			return []reconcile.Request{
				{
					NamespacedName: ktypes.NamespacedName{
						Namespace: hpa.Namespace,
						Name:      ownerRef.Name,
					},
				},
			}
		}
	}

	// no managed pod autoscaler found, no need to enqueue original object.
	return []reconcile.Request{}
}

// add adds a new Controller to mgr with r as the reconcile.Reconciler
func add(mgr manager.Manager, r reconcile.Reconciler) error {
	// Build raw source for periodical requeue events from event channel
	reconciler := r.(*PodAutoscalerReconciler)
	src := source.Channel(reconciler.eventCh, &handler.EnqueueRequestForObject{})

	// Create a new controller managed by AIBrix manager, watching for changes to PodAutoscaler objects
	// and HorizontalPodAutoscaler objects.
	err := ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.PodAutoscaler{}).
		Watches(&autoscalingv2.HorizontalPodAutoscaler{}, handler.EnqueueRequestsFromMapFunc(filterHPAObject)).
		WatchesRawSource(src).
		Complete(r)
	if err != nil {
		return err
	}

	klog.InfoS("Added AIBrix pod-autoscaler-controller successfully")

	// Register the periodical sync loop as a manager Runnable so that it shares
	// the manager's lifecycle: controller-runtime supplies a context that is
	// cancelled on shutdown, and the manager waits for this goroutine to exit
	// before returning from Start. This avoids leaking the previously used
	// errChan + background goroutine pair that could block forever if the
	// channel was never closed.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		klog.InfoS("Run pod-autoscaler-controller periodical syncs successfully")
		reconciler.Run(ctx)
		return nil
	})); err != nil {
		return err
	}

	return nil
}

var _ reconcile.Reconciler = &PodAutoscalerReconciler{}

// timestampedRecommendation stores a scaling recommendation with its timestamp
type timestampedRecommendation struct {
	recommendation int32
	timestamp      time.Time
}

// PodAutoscalerReconciler reconciles a PodAutoscaler object.
// It uses stateless autoscaler management where AutoScalers are created
// on-demand for each reconciliation cycle, avoiding memory leaks and
// stale state issues.
type PodAutoscalerReconciler struct {
	client.Client
	apiReader           client.Reader
	Scheme              *runtime.Scheme
	EventRecorder       record.EventRecorder
	Mapper              apimeta.RESTMapper
	autoScaler          AutoScaler
	workloadScaleClient WorkloadScale
	resyncInterval      time.Duration
	eventCh             chan event.GenericEvent
	RuntimeConfig       config.RuntimeConfig

	// Recommendation history for cooldown windows (key: namespace/name)
	recommendationsMu sync.RWMutex
	recommendations   map[string][]timestampedRecommendation

	monitor monitor.Monitor
	now     func() time.Time

	// Last reported metric source health per PodAutoscaler, so its events are
	// raised when it changes instead of on every reconcile.
	metricHealthMu sync.Mutex
	metricHealth   map[ktypes.NamespacedName]metricSourceHealth

	scalingTargetMu   sync.RWMutex
	scalingTargetToPA map[string]ktypes.NamespacedName // keyStr → PA
	paToScalingKey    map[ktypes.NamespacedName]string // PA → keyStr (for cleanup)
}

//+kubebuilder:rbac:groups=autoscaling.aibrix.ai,resources=podautoscalers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=autoscaling.aibrix.ai,resources=podautoscalers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=autoscaling.aibrix.ai,resources=podautoscalers/finalizers,verbs=update
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=metrics.k8s.io,resources=pods,verbs=get
//+kubebuilder:rbac:groups=external.metrics.k8s.io,resources=*,verbs=get;list
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=orchestration.aibrix.ai,resources=stormservices,verbs=get;list;watch;patch

func (r *PodAutoscalerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultReconcileTimeoutDuration)
	defer cancel()

	var pa autoscalingv1alpha1.PodAutoscaler
	if err := r.Get(ctx, req.NamespacedName, &pa); err != nil {
		if apierrors.IsNotFound(err) {
			// Object might have been deleted after reconcile request
			r.cleanupDeletedPA(req.NamespacedName)
			klog.Infof("PodAutoscaler resource not found. Object %s must have been deleted", req.NamespacedName)
			return ctrl.Result{}, nil
		}
		klog.ErrorS(err, "Failed to get PodAutoscaler", "obj", req.NamespacedName)
		return ctrl.Result{}, err
	}
	// Deterministic spec failures are terminal for the current generation. A
	// status update also enqueues the object, so honor the recorded generation
	// instead of briefly reporting the same unchanged spec as valid again.
	if hasObservedInvalidSpec(&pa) {
		return ctrl.Result{}, nil
	}

	// validate spec; if invalid, write conditions and exit without requeue
	specVR := r.validateSpec(&pa)
	// conflict: Ensure no other PA controls the same target
	conflictVR := r.checkNoMultiPodAutoscalerConflict(&pa)

	newStatus := computeStatus(ctx, pa, specVR, conflictVR)
	paCopy := pa.DeepCopy()
	paCopy.Status = *newStatus
	if pa.Spec.Paused {
		return r.reconcilePaused(ctx, paCopy, &pa.Status, specVR.Valid && conflictVR.Valid)
	}
	if err := r.updateStatusIfNeeded(ctx, &pa.Status, paCopy); err != nil {
		return ctrl.Result{}, err
	}
	// The strategy path below continues from the status that is now stored, so
	// its own status write does not put back the conditions replaced above.
	pa.Status = *newStatus

	// if invalid, skip reconciliation (no scaling)
	if !specVR.Valid || !conflictVR.Valid {
		return ctrl.Result{}, nil
	}

	switch pa.Spec.ScalingStrategy {
	case autoscalingv1alpha1.HPA:
		return r.reconcileHPA(ctx, pa)
	case autoscalingv1alpha1.KPA, autoscalingv1alpha1.APA:
		return r.reconcileCustomPA(ctx, pa)
	default:
		// Status already updated above; nothing more to do
		return ctrl.Result{}, nil
	}
}

func (r *PodAutoscalerReconciler) reconcilePaused(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler, old *autoscalingv1alpha1.PodAutoscalerStatus, valid bool) (ctrl.Result, error) {
	previous := apimeta.FindStatusCondition(old.Conditions, ConditionPaused)
	// Confirm the transition against the API server. The informer might not
	// have seen a recently created HPA yet.
	reader := client.Reader(r.Client)
	if r.apiReader != nil && (previous == nil || previous.ObservedGeneration != pa.Generation) {
		reader = r.apiReader
	}
	pending, err := r.removeOwnedHPA(ctx, reader, pa)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pending {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if previous == nil || previous.Status != metav1.ConditionTrue {
		r.resetScalingState(client.ObjectKeyFromObject(pa))
	}

	conditions := &pa.Status.Conditions
	for _, typ := range []string{ConditionPaused, ConditionScalingActive, ConditionAbleToScale} {
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type: typ, Status: boolToCond(typ == ConditionPaused), Reason: ReasonPaused,
			ObservedGeneration: pa.Generation, Message: "Automatic scaling is paused.",
		})
	}
	// Invalid specs and target conflicts keep their original Ready reason.
	if valid {
		var counts ReplicaCounts
		scale, _, readErr := r.getScaleResource(ctx, pa)
		if readErr == nil {
			counts, readErr = r.workloadScaleClient.GetCurrentReplicasFromScale(ctx, pa, scale)
		}
		ready := metav1.Condition{Type: ConditionReady, Status: metav1.ConditionTrue,
			Reason: ReasonPaused, ObservedGeneration: pa.Generation, Message: "Automatic scaling is paused."}
		if readErr != nil {
			ready.Status = metav1.ConditionFalse
			ready.Reason = "FailedGetScale"
			ready.Message = readErr.Error()
			err = readErr
		} else {
			pa.Status.ActualScale = counts.Observed
			pa.Status.DesiredScale = counts.Configured
		}
		apimeta.SetStatusCondition(conditions, ready)
	}
	return ctrl.Result{}, stderrors.Join(err, r.updateStatusIfNeeded(ctx, old, pa))
}

// A native HPA scales independently. Check ownership even if the current
// strategy no longer references it, and wait until deletion completes.
func (r *PodAutoscalerReconciler) removeOwnedHPA(ctx context.Context, reader client.Reader, pa *autoscalingv1alpha1.PodAutoscaler) (bool, error) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	key := client.ObjectKey{Namespace: pa.Namespace, Name: hpaNameForPA(pa)}
	if err := reader.Get(ctx, key, hpa); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(hpa, pa) {
		return false, nil
	}
	if hpa.DeletionTimestamp.IsZero() {
		preconditions := client.Preconditions{UID: &hpa.UID, ResourceVersion: &hpa.ResourceVersion}
		if err := client.IgnoreNotFound(r.Delete(ctx, hpa, preconditions)); err != nil {
			return false, err
		}
	}
	return true, nil
}

type ScalingTargetKey struct {
	Namespace     string
	APIVersion    string
	Kind          string
	Name          string
	SubTargetRole string // from SubTargetSelector.RoleName
}

func (r *PodAutoscalerReconciler) buildScalingTargetKey(pa *autoscalingv1alpha1.PodAutoscaler) string {
	ref := pa.Spec.ScaleTargetRef
	ns := pa.Namespace
	name := ref.Name

	// Base: <apiVersion>.<Kind>/<namespace>/<name>
	base := fmt.Sprintf("%s.%s/%s/%s", ref.APIVersion, ref.Kind, ns, name)

	// Only StormService supports sub-targeting by roleName
	if ref.APIVersion == orchestrationv1alpha1.GroupVersion.String() && ref.Kind == orchestrationv1alpha1.StormServiceKind {
		if sel := pa.Spec.SubTargetSelector; sel != nil && sel.RoleName != "" {
			return base + "/" + sel.RoleName
		}
	}

	return base
}

// withFailedMetrics appends the metric sources that could not be read to a
// scaling reason, so a rescale made while they fail still names them.
func withFailedMetrics(reason string, failedMetrics []string) string {
	if len(failedMetrics) == 0 {
		return reason
	}
	return fmt.Sprintf("%s (%s could not be read)", reason, strings.Join(failedMetrics, ", "))
}

// heldReason explains why a scale-down was held: a metric source could not be read, or a Ready
// pod's metric sample was dropped (its scrape timed out), either of which leaves the decision on
// partial data.
func heldReason(failedMetrics []string, droppedReadyPods int) string {
	switch {
	case len(failedMetrics) > 0:
		return fmt.Sprintf("Scale-down held (%s could not be read)", strings.Join(failedMetrics, ", "))
	case droppedReadyPods > 0:
		return fmt.Sprintf("Scale-down held (%d ready pod metric sample(s) missing)", droppedReadyPods)
	default:
		return "Scale-down held"
	}
}

// metricSourceHealth is what was last reported for a PodAutoscaler's metric
// sources: which failed, and whether a scale-down was held because of them.
type metricSourceHealth struct {
	failed []string
	held   bool
}

// reportMetricSourceHealth exports the failed metric sources and the hold on
// every reconcile, but raises events only when they change. The event recorder
// rate-limits per object, so a warning on every pass during an outage would
// crowd out the PodAutoscaler's other events.
func (r *PodAutoscalerReconciler) reportMetricSourceHealth(pa *autoscalingv1alpha1.PodAutoscaler, decision *ScaleDecision) {
	if r.monitor != nil {
		r.monitor.RecordMetricSourceHealth(pa.Namespace, pa.Name, len(decision.FailedMetrics), decision.ScaleDownHeld)
	}

	key := ktypes.NamespacedName{Namespace: pa.Namespace, Name: pa.Name}
	current := metricSourceHealth{failed: decision.FailedMetrics, held: decision.ScaleDownHeld}
	r.metricHealthMu.Lock()
	if r.metricHealth == nil {
		r.metricHealth = make(map[ktypes.NamespacedName]metricSourceHealth)
	}
	previous := r.metricHealth[key]
	if len(current.failed) == 0 && !current.held {
		delete(r.metricHealth, key)
	} else {
		r.metricHealth[key] = current
	}
	r.metricHealthMu.Unlock()

	wasFailing := sets.New(previous.failed...)
	failing := sets.New(current.failed...)
	configured := sets.New[string]()
	for _, source := range pa.Spec.MetricsSources {
		configured.Insert(source.TargetMetric)
	}
	if newlyFailing := failing.Difference(wasFailing); newlyFailing.Len() > 0 {
		r.EventRecorder.Eventf(pa, corev1.EventTypeWarning, ReasonFailedGetMetrics,
			"metric sources %s could not be read; scaling on the remaining sources", strings.Join(sets.List(newlyFailing), ", "))
	}
	// A source removed from the spec stops being tracked, but it did not recover.
	if recovered := wasFailing.Difference(failing).Intersection(configured); recovered.Len() > 0 {
		r.EventRecorder.Eventf(pa, corev1.EventTypeNormal, ReasonRecoveredMetrics,
			"metric sources %s can be read again", strings.Join(sets.List(recovered), ", "))
	}
	if current.held && !previous.held {
		r.EventRecorder.Eventf(pa, corev1.EventTypeWarning, ReasonScaleDownHeld,
			"holding %d replicas: %s", decision.DesiredReplicas, decision.Reason)
	}
}

// cleanupDeletedPA releases everything the controller keeps in memory for a
// PodAutoscaler that no longer exists: its claim on the scaling target, its
// recommendation history, its metric windows and its exported metric series.
func (r *PodAutoscalerReconciler) cleanupDeletedPA(paKey ktypes.NamespacedName) {
	r.scalingTargetMu.Lock()
	if keyStr, exists := r.paToScalingKey[paKey]; exists {
		delete(r.scalingTargetToPA, keyStr)
	}
	delete(r.paToScalingKey, paKey)
	r.scalingTargetMu.Unlock()

	r.resetScalingState(paKey)
}

// Keep the target reservation during pause, but start fresh on resume.
func (r *PodAutoscalerReconciler) resetScalingState(paKey ktypes.NamespacedName) {
	// stabilizeRecommendation keys its history by "namespace/name".
	r.recommendationsMu.Lock()
	delete(r.recommendations, paKey.String())
	r.recommendationsMu.Unlock()

	r.metricHealthMu.Lock()
	delete(r.metricHealth, paKey)
	r.metricHealthMu.Unlock()

	if r.autoScaler != nil {
		r.autoScaler.ForgetPodAutoscaler(paKey.Namespace, paKey.Name)
	}
	if r.monitor != nil {
		r.monitor.ForgetScaleAction(paKey.Namespace, paKey.Name)
	}
}

// checkNoMultiPodAutoscalerConflict checks whether the PodAutoscaler's target is already controlled by another PA.
func (r *PodAutoscalerReconciler) checkNoMultiPodAutoscalerConflict(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	key := r.buildScalingTargetKey(pa)
	currentPAKey := ktypes.NamespacedName{Namespace: pa.Namespace, Name: pa.Name}

	r.scalingTargetMu.Lock()
	defer r.scalingTargetMu.Unlock()

	// Step 1: Check if target is claimed
	if existingPA, exists := r.scalingTargetToPA[key]; exists {
		if existingPA == currentPAKey {
			// Self-owned — OK
			r.paToScalingKey[currentPAKey] = key
			return validOK()
		}
		// Conflict with another PA
		errMsg := fmt.Sprintf("Scaling target %s is already controlled by PodAutoscaler %s/%s, "+
			"it will not take effect", key, existingPA.Namespace, existingPA.Name)
		return invalid(ConditionConflict, errMsg)
	}

	// Step 2: Claim the target
	if oldKey, exists := r.paToScalingKey[currentPAKey]; exists && oldKey != key {
		delete(r.scalingTargetToPA, oldKey)
	}
	r.scalingTargetToPA[key] = currentPAKey
	r.paToScalingKey[currentPAKey] = key

	return validOK()
}

// validateSpec performs in-controller validation of the PodAutoscaler spec.
// This acts as a fallback safety net in case the validating admission webhook is bypassed.
func (r *PodAutoscalerReconciler) validateSpec(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	if vr := r.validateScaleTargetRef(pa); !vr.Valid {
		return vr
	}
	if vr := r.validateReplicaBounds(pa); !vr.Valid {
		return vr
	}
	if vr := r.validateScalingStrategy(pa); !vr.Valid {
		return vr
	}
	if vr := r.validateMetricWindows(pa); !vr.Valid {
		return vr
	}
	if vr := r.validateSchedules(pa); !vr.Valid {
		return vr
	}
	if vr := r.validateMetricsSources(pa); !vr.Valid {
		return vr
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateScaleTargetRef(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	if pa.Spec.ScaleTargetRef.Name == "" || pa.Spec.ScaleTargetRef.Kind == "" {
		return invalid(ReasonMissingTargetRef, "scaleTargetRef.kind and scaleTargetRef.name must be set.")
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateReplicaBounds(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	if pa.Spec.MinReplicas != nil && *pa.Spec.MinReplicas < 0 {
		return invalid(ReasonInvalidBounds, "minReplicas must not be negative.")
	}
	if pa.Spec.MaxReplicas <= 0 {
		return invalid(ReasonInvalidBounds, "maxReplicas must be positive.")
	}
	if pa.Spec.MinReplicas != nil && pa.Spec.MaxReplicas < *pa.Spec.MinReplicas {
		return invalid(ReasonInvalidBounds, "minReplicas cannot be greater than maxReplicas.")
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateSchedules(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	if errs := paschedules.Validate(pa); len(errs) > 0 {
		return invalid(ReasonInvalidSpec, errs[0].Error())
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateMetricWindows(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	observeWindow := int64(metrics.DefaultStableWindowDuration / time.Second)
	if pa.Spec.ObserveWindowSeconds != nil {
		observeWindow = *pa.Spec.ObserveWindowSeconds
		if observeWindow <= 0 {
			return invalid(ReasonInvalidSpec, "observeWindowSeconds must be greater than 0.")
		}
		if observeWindow > maxMetricWindowSeconds {
			return invalid(ReasonInvalidSpec, fmt.Sprintf("observeWindowSeconds must be less than or equal to %d.", maxMetricWindowSeconds))
		}
	}

	panicWindow := int64(metrics.DefaultPanicWindowDuration / time.Second)
	if pa.Spec.PanicWindowSeconds != nil {
		panicWindow = *pa.Spec.PanicWindowSeconds
		if panicWindow <= 0 {
			return invalid(ReasonInvalidSpec, "panicWindowSeconds must be greater than 0.")
		}
		if panicWindow > maxMetricWindowSeconds {
			return invalid(ReasonInvalidSpec, fmt.Sprintf("panicWindowSeconds must be less than or equal to %d.", maxMetricWindowSeconds))
		}
	}
	if panicWindow > observeWindow {
		return invalid(ReasonInvalidSpec, "panicWindowSeconds must be less than or equal to observeWindowSeconds.")
	}

	return validOK()
}

func (r *PodAutoscalerReconciler) validateScalingStrategy(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	if !checkValidAutoscalingStrategy(pa.Spec.ScalingStrategy) {
		return invalid(ReasonInvalidScalingStrategy, "Unsupported scalingStrategy; must be one of HPA/KPA/APA.")
	}
	if pa.Spec.SubTargetSelector != nil && pa.Spec.SubTargetSelector.RoleName != "" {
		if pa.Spec.ScalingStrategy == autoscalingv1alpha1.HPA {
			return invalid(ReasonInvalidScalingStrategy,
				"subTargetSelector.roleName is not supported with scalingStrategy=HPA; use APA or KPA for StormService role-level autoscaling.")
		}
		if pa.Spec.ScaleTargetRef.Kind != StormService {
			return invalid(ReasonInvalidSpec, "subTargetSelector.roleName is only supported for StormService.")
		}
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateMetricsSources(pa *autoscalingv1alpha1.PodAutoscaler) ValidationResult {
	metricsSources := pa.Spec.MetricsSources

	if len(metricsSources) == 0 {
		return invalid(ReasonMetricsConfigError, "at least one metricsSource is required.")
	}

	// Validate each metricsSource individually
	for i, ms := range metricsSources {
		if ms.TargetMetric == "" {
			return invalid(ReasonMetricsConfigError,
				fmt.Sprintf("metricsSource[%d]: targetMetric must be specified", i))
		}
		if ms.TargetValue == "" {
			return invalid(ReasonMetricsConfigError,
				fmt.Sprintf("metricsSource[%d]: targetValue must be specified", i))
		}
		var err error
		if pa.Spec.ScalingStrategy == autoscalingv1alpha1.HPA {
			_, err = pametrics.ParseHPATargetValue(ms.TargetValue, ms.TargetMetric)
		} else {
			_, err = pametrics.ParseTargetValue(ms.TargetValue)
		}
		if err != nil {
			return invalid(ReasonMetricsConfigError,
				fmt.Sprintf("metricsSource[%d]: targetValue %q %s", i, ms.TargetValue, err))
		}

		var result ValidationResult
		switch ms.MetricSourceType {
		case autoscalingv1alpha1.POD:
			result = r.validatePodMetricSource(&ms)
		case autoscalingv1alpha1.EXTERNAL, autoscalingv1alpha1.DOMAIN:
			result = r.validateExternalMetricSource(&ms)
		case autoscalingv1alpha1.RESOURCE:
			result = r.validateResourceMetricSource(&ms)
		case autoscalingv1alpha1.CUSTOM:
			result = r.validateCustomMetricSource(&ms)
		default:
			result = invalid(ReasonMetricsConfigError,
				fmt.Sprintf("metricsSource[%d]: unsupported metricSourceType: %s", i, ms.MetricSourceType))
		}

		if !result.Valid {
			return result
		}
	}

	return validOK()
}

func (r *PodAutoscalerReconciler) validatePodMetricSource(ms *autoscalingv1alpha1.MetricSource) ValidationResult {
	if ms.ProtocolType == "" {
		return invalid(ReasonMetricsConfigError, "protocolType is required for metricSourceType=pod.")
	}
	if ms.Port == "" {
		return invalid(ReasonMetricsConfigError, "port is required for metricSourceType=pod.")
	}
	if ms.Path == "" {
		return invalid(ReasonMetricsConfigError, "path is required for metricSourceType=pod.")
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateExternalMetricSource(ms *autoscalingv1alpha1.MetricSource) ValidationResult {
	// Empty endpoint selects the Kubernetes external.metrics API instead of an HTTP metrics endpoint.
	if ms.Endpoint == "" &&
		(ms.MetricSourceType == autoscalingv1alpha1.EXTERNAL || ms.MetricSourceType == autoscalingv1alpha1.DOMAIN) {
		return validOK()
	}
	if ms.ProtocolType == "" {
		return invalid(ReasonMetricsConfigError, "protocolType is required for metricSourceType=external.")
	}
	if ms.Endpoint == "" {
		return invalid(ReasonMetricsConfigError, "endpoint is required for metricSourceType=external.")
	}
	if ms.Path == "" {
		return invalid(ReasonMetricsConfigError, "path is required for metricSourceType=external.")
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateResourceMetricSource(ms *autoscalingv1alpha1.MetricSource) ValidationResult {
	validMetrics := map[string]bool{"cpu": true, "memory": true}
	if !validMetrics[ms.TargetMetric] {
		return invalid(ReasonMetricsConfigError, "for metricSourceType=resource, targetMetric must be 'cpu' or 'memory'.")
	}
	if ms.Port != "" || ms.Endpoint != "" || ms.Path != "" || ms.ProtocolType != "" {
		return invalid(ReasonMetricsConfigError, "port, endpoint, path, and protocolType are not allowed for metricSourceType=resource.")
	}
	return validOK()
}

func (r *PodAutoscalerReconciler) validateCustomMetricSource(_ *autoscalingv1alpha1.MetricSource) ValidationResult {
	// Custom metrics: no additional required fields
	// You may add format validation later if needed (e.g., must contain '/')
	return validOK()
}

// checkValidAutoscalingStrategy checks if a string is in a list of valid strategies
func checkValidAutoscalingStrategy(strategy autoscalingv1alpha1.ScalingStrategyType) bool {
	validStrategies := []autoscalingv1alpha1.ScalingStrategyType{autoscalingv1alpha1.HPA, autoscalingv1alpha1.APA, autoscalingv1alpha1.KPA}
	for _, v := range validStrategies {
		if v == strategy {
			return true
		}
	}
	return false
}

func (r *PodAutoscalerReconciler) setInvalidSpecStatus(
	ctx context.Context,
	pa *autoscalingv1alpha1.PodAutoscaler,
	reason, msg string,
) error {
	// SetStatusCondition updates existing entries in place. Work on a deep copy
	// so the old status remains an immutable baseline for updateStatusIfNeeded.
	paCopy := pa.DeepCopy()
	conds := paCopy.Status.Conditions
	now := metav1.Now()

	apimeta.SetStatusCondition(&conds, metav1.Condition{
		Type:               ConditionValidSpec,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: pa.Generation,
		LastTransitionTime: now,
	})
	apimeta.SetStatusCondition(&conds, metav1.Condition{
		Type:               ConditionAbleToScale,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonInvalidSpec,
		Message:            msg,
		ObservedGeneration: pa.Generation,
		LastTransitionTime: now,
	})
	apimeta.SetStatusCondition(&conds, metav1.Condition{
		Type:               ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonInvalidSpec,
		Message:            "Spec invalid; controller will not reconcile until fixed.",
		ObservedGeneration: pa.Generation,
		LastTransitionTime: now,
	})

	st := &autoscalingv1alpha1.PodAutoscalerStatus{
		LastScaleTime:   paCopy.Status.LastScaleTime,
		DesiredScale:    paCopy.Status.DesiredScale,
		ActualScale:     paCopy.Status.ActualScale,
		Conditions:      conds,
		ScalingHistory:  paCopy.Status.ScalingHistory,
		ScheduledBounds: scheduledBoundsStatus(paCopy, time.Now()),
	}
	paCopy.Status = *st
	return r.updateStatusIfNeeded(ctx, &pa.Status, paCopy)
}

// Run periodically enqueues all PodAutoscaler objects until ctx is cancelled.
// It is expected to be invoked by the controller-runtime manager via
// manager.RunnableFunc, so that ctx is tied to the manager lifecycle and the
// manager will wait for this function to return during shutdown.
func (r *PodAutoscalerReconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(r.resyncInterval)
	defer ticker.Stop()
	defer close(r.eventCh)

	for {
		select {
		case <-ticker.C:
			klog.V(4).Info("enqueue all autoscaler objects")
			// periodically sync all autoscaling objects
			if err := r.enqueuePodAutoscalers(ctx); err != nil {
				klog.ErrorS(err, "Failed to enqueue pod autoscaler objects")
			}
		case <-ctx.Done():
			klog.Info("context done, stopping running the loop")
			return
		}
	}
}

func (r *PodAutoscalerReconciler) enqueuePodAutoscalers(ctx context.Context) error {
	podAutoscalerLists := &autoscalingv1alpha1.PodAutoscalerList{}
	if err := r.List(ctx, podAutoscalerLists); err != nil {
		return err
	}
	for i := range podAutoscalerLists.Items {
		// Take the address of the slice element rather than the loop variable
		// so each enqueued event references a distinct object. Guard the send
		// with ctx.Done() so we cannot block forever during shutdown if the
		// source.Channel consumer has already stopped.
		e := event.GenericEvent{
			Object: &podAutoscalerLists.Items[i],
		}
		select {
		case r.eventCh <- e:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

func computeStatus(ctx context.Context, pa autoscalingv1alpha1.PodAutoscaler,
	specValidationResult, conflictValidationResult ValidationResult) *autoscalingv1alpha1.PodAutoscalerStatus {
	now := metav1.Now()
	// SetStatusCondition mutates existing entries in place, so the desired
	// status must not share the input status's Conditions backing array.
	conditions := pa.Status.DeepCopy().Conditions
	if !pa.Spec.Paused && apimeta.IsStatusConditionTrue(conditions, ConditionPaused) {
		apimeta.SetStatusCondition(&conditions, metav1.Condition{
			Type: ConditionPaused, Status: metav1.ConditionFalse, Reason: "Resumed",
			Message: "Automatic scaling has resumed.", ObservedGeneration: pa.Generation, LastTransitionTime: now,
		})
		apimeta.RemoveStatusCondition(&conditions, ConditionAbleToScale)
		apimeta.RemoveStatusCondition(&conditions, ConditionScalingActive)
	}
	st := &autoscalingv1alpha1.PodAutoscalerStatus{
		LastScaleTime:   pa.Status.LastScaleTime,
		DesiredScale:    pa.Status.DesiredScale,
		ActualScale:     pa.Status.ActualScale,
		Conditions:      conditions, // upsert onto an isolated copy
		ScalingHistory:  pa.Status.ScalingHistory,
		ScheduledBounds: scheduledBoundsStatus(&pa, now.Time),
	}

	// ValidSpec
	apimeta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type:               ConditionValidSpec,
		Status:             boolToCond(specValidationResult.Valid),
		Reason:             map[bool]string{true: ReasonAsExpected, false: specValidationResult.Reason}[specValidationResult.Valid],
		Message:            specValidationResult.Message,
		ObservedGeneration: pa.Generation,
		LastTransitionTime: now,
	})

	if !conflictValidationResult.Valid {
		// if conflictValidationResult is invalid, then we set condition
		apimeta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type:               ConditionConflict,
			Status:             boolToCond(conflictValidationResult.Valid),
			Reason:             map[bool]string{false: conflictValidationResult.Reason}[conflictValidationResult.Valid],
			Message:            conflictValidationResult.Message,
			LastTransitionTime: now,
		})
	} else {
		// Conflict is resolved: remove ConditionConflict if present
		if cond := apimeta.FindStatusCondition(st.Conditions, ConditionConflict); cond != nil {
			apimeta.RemoveStatusCondition(&st.Conditions, ConditionConflict)
		}
	}

	if pa.Spec.Paused && specValidationResult.Valid && conflictValidationResult.Valid {
		// reconcilePaused owns the scaling and readiness conditions.
		return st
	}

	scalingActive := st.DesiredScale != st.ActualScale
	specOK := specValidationResult.Valid
	noConflict := conflictValidationResult.Valid
	able := specOK && noConflict && pa.Spec.MaxReplicas > 0

	// ScalingActive and AbleToScale belong to the strategy path (reconcileCustomPA
	// or reconcileHPA), which runs whenever the spec is valid and unconflicted and
	// reports them with its own reason and message. Setting them here as well made
	// the two writers replace each other's text on every reconcile, and since a
	// status write enqueues the object again, the controller never went idle.
	scalingActiveCondition := metav1.Condition{
		Type:               ConditionScalingActive,
		Status:             boolToCond(scalingActive),
		Reason:             map[bool]string{true: ReasonReconcilingScaleDiff, false: ReasonStable}[scalingActive],
		Message:            fmt.Sprintf("desired=%d, actual=%d", st.DesiredScale, st.ActualScale),
		LastTransitionTime: now,
	}
	// AbleToScale (minimal; extend later with cooldown/limits applied)
	ableToScaleCondition := metav1.Condition{
		Type:               ConditionAbleToScale,
		Status:             boolToCond(able),
		Reason:             map[bool]string{true: ReasonConfigured, false: ReasonInvalidSpec}[able],
		LastTransitionTime: now,
	}
	if !specOK || !noConflict {
		// The strategy path will not run, so this is the only report.
		apimeta.SetStatusCondition(&st.Conditions, scalingActiveCondition)
		apimeta.SetStatusCondition(&st.Conditions, ableToScaleCondition)
	} else {
		// The strategy path can fail before it reports. Give both conditions a
		// starting value so that a new object is never left without them and a
		// repaired one does not keep the verdict of its invalid spec, but never
		// replace a value the strategy path reported. ReasonInvalidSpec is how
		// the leftover verdict is recognised, so it must stay the reason that
		// both the branch above and setInvalidSpecStatus write.
		if apimeta.FindStatusCondition(st.Conditions, ConditionScalingActive) == nil {
			apimeta.SetStatusCondition(&st.Conditions, scalingActiveCondition)
		}
		if cond := apimeta.FindStatusCondition(st.Conditions, ConditionAbleToScale); cond == nil || cond.Reason == ReasonInvalidSpec {
			apimeta.SetStatusCondition(&st.Conditions, ableToScaleCondition)
		}
	}

	apimeta.SetStatusCondition(&st.Conditions, readyCondition(st, able, now))
	return st
}

// readyCondition derives Ready from the scale and the other conditions. A
// failing strategy step holds the replica count, so desired == actual alone
// would report Ready=True while every reconcile fails. computeStatus and the
// strategy paths both use it, so they agree and never flip Ready between them.
func readyCondition(st *autoscalingv1alpha1.PodAutoscalerStatus, able bool, now metav1.Time) metav1.Condition {
	cond := metav1.Condition{Type: ConditionReady, LastTransitionTime: now}
	notReadyBecause := func(failure *metav1.Condition) metav1.Condition {
		cond.Status = metav1.ConditionFalse
		cond.Reason = failure.Reason
		cond.Message = failure.Message
		return cond
	}
	if able {
		if c := apimeta.FindStatusCondition(st.Conditions, ConditionAbleToScale); c != nil && c.Status == metav1.ConditionFalse {
			return notReadyBecause(c)
		}
		if c := apimeta.FindStatusCondition(st.Conditions, ConditionScalingActive); c != nil && c.Status == metav1.ConditionFalse && isScalingFailure(c.Reason) {
			return notReadyBecause(c)
		}
	} else {
		// Not reconciling at all: name the invalid spec or the conflict rather
		// than reporting a scale difference.
		if c := apimeta.FindStatusCondition(st.Conditions, ConditionValidSpec); c != nil && c.Status == metav1.ConditionFalse {
			return notReadyBecause(c)
		}
		if c := apimeta.FindStatusCondition(st.Conditions, ConditionConflict); c != nil && c.Status == metav1.ConditionFalse {
			return notReadyBecause(c)
		}
	}
	ready := able && st.DesiredScale == st.ActualScale
	cond.Status = boolToCond(ready)
	cond.Reason = map[bool]string{true: ReasonAsExpected, false: ReasonReconcilingScaleDiff}[ready]
	return cond
}

// isScalingFailure reports whether a ScalingActive=False reason means no
// recommendation could be computed. It covers ReasonFailedComputeScale and the
// HPA controller's reasons (FailedGetResourceMetric, InvalidSelector, ...),
// which follow the same Failed/Invalid naming, and leaves out the reasons for a
// deliberate hold such as Stable, PendingReplicas and the HPA's ScalingDisabled.
func isScalingFailure(reason string) bool {
	return strings.HasPrefix(reason, "Failed") || strings.HasPrefix(reason, "Invalid")
}

// reconcileHPA handles HPA strategy by creating and managing Kubernetes HorizontalPodAutoscaler resources.
// This provides KEDA-like functionality where we wrap standard K8s HPA with additional features.
func (r *PodAutoscalerReconciler) reconcileHPA(ctx context.Context, pa autoscalingv1alpha1.PodAutoscaler) (ctrl.Result, error) {
	paStatusOriginal := pa.Status.DeepCopy()
	now := r.nowTime()
	bounds, err := paschedules.Resolve(&pa, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Create ScalingContext as single source of truth for configuration
	scalingContext := r.createScalingContextWithBounds(pa, bounds)

	// Generate a corresponding HorizontalPodAutoscaler
	hpa, err := makeHPAWithBounds(&pa, scalingContext, bounds)
	if err != nil {
		klog.ErrorS(err, "Failed to generate a HPA object", "PA", ktypes.NamespacedName{Name: pa.Name, Namespace: pa.Namespace})
		// Surface the failure in the PodAutoscaler conditions so the resource
		// never keeps reporting Ready/ValidSpec while no HPA can be generated.
		if statusErr := r.setInvalidSpecStatus(ctx, &pa, reasonForHPAGenerationError(err), err.Error()); statusErr != nil {
			klog.ErrorS(statusErr, "Failed to update PodAutoscaler status after HPA generation failure", "PA", ktypes.NamespacedName{Name: pa.Name, Namespace: pa.Namespace})
			return ctrl.Result{}, stderrors.Join(err, statusErr)
		}
		return ctrl.Result{}, nil
	}
	hpaName := ktypes.NamespacedName{
		Name:      hpa.Name,
		Namespace: hpa.Namespace,
	}

	existingHPA := &autoscalingv2.HorizontalPodAutoscaler{}
	err = r.Get(ctx, hpaName, existingHPA)
	if err != nil && apierrors.IsNotFound(err) {
		// HPA does not exist, create a new one.
		klog.InfoS("Creating a new HPA", "HPA", hpaName)
		if err = r.Create(ctx, hpa); err != nil {
			klog.ErrorS(err, "Failed to create new HPA", "HPA", hpaName)
			return ctrl.Result{}, err
		}
	} else if err != nil {
		// Error occurred while fetching the existing HPA, report the error and requeue.
		klog.ErrorS(err, "Failed to get HPA", "HPA", hpaName)
		return ctrl.Result{}, err
	} else {
		// Update the existing HPA only when it differs from the desired state.
		// HPA objects are watched, so an update that changes nothing could still
		// enqueue this PodAutoscaler again.
		if !hpaMatchesDesired(existingHPA, hpa) {
			klog.V(4).InfoS("Updating existing HPA to desired state", "HPA", hpaName)

			err = r.Update(ctx, hpa)
			if err != nil {
				klog.ErrorS(err, "Failed to update HPA")
				return ctrl.Result{}, err
			}
		}
	}

	// Add status update. Sync actualScale, desireScale, conditions, and lastScaleTime from HPA to pa.
	pa.Status.ActualScale = existingHPA.Status.CurrentReplicas
	pa.Status.DesiredScale = existingHPA.Status.DesiredReplicas
	pa.Status.LastScaleTime = existingHPA.Status.LastScaleTime
	pa.Status.ScheduledBounds = scheduledBoundsStatus(&pa, now)
	reportedByHPA := make(map[string]bool, len(existingHPA.Status.Conditions))
	for _, condition := range existingHPA.Status.Conditions {
		reportedByHPA[string(condition.Type)] = true
		setCondition(&pa, string(condition.Type), metav1.ConditionStatus(condition.Status), condition.Reason, "%s", condition.Message)
	}
	// The HPA controller owns AbleToScale and ScalingActive once it reports them.
	// A new HPA has no conditions yet, so until then report the controller's own
	// view instead of leaving a value from an earlier invalid spec in place.
	if !reportedByHPA[ConditionAbleToScale] {
		setCondition(&pa, ConditionAbleToScale, metav1.ConditionTrue, ReasonConfigured, "")
	}
	if !reportedByHPA[ConditionScalingActive] {
		scalingActive := pa.Status.DesiredScale != pa.Status.ActualScale
		scalingReason := ReasonStable
		if scalingActive {
			scalingReason = ReasonReconcilingScaleDiff
		}
		setCondition(&pa, ConditionScalingActive, boolToCond(scalingActive), scalingReason,
			"desired=%d, actual=%d", pa.Status.DesiredScale, pa.Status.ActualScale)
	}
	apimeta.SetStatusCondition(&pa.Status.Conditions, readyCondition(&pa.Status, pa.Spec.MaxReplicas > 0, metav1.Now()))
	// Write only when something changed, against the latest stored object. A
	// plain Status().Update here used the object fetched at the start of
	// Reconcile, so it failed with a conflict whenever the status had already
	// been written in this reconcile.
	if err = r.updateStatusIfNeeded(ctx, paStatusOriginal, &pa); err != nil {
		klog.ErrorS(err, "Failed to update PodAutoscaler status")
		return ctrl.Result{}, err
	}
	return resultWithNextScheduleRequeue(&pa, now), nil
}

func reasonForHPAGenerationError(err error) string {
	if stderrors.Is(err, errInvalidHPABounds) {
		return ReasonInvalidBounds
	}
	return ReasonMetricsConfigError
}

func hasObservedInvalidSpec(pa *autoscalingv1alpha1.PodAutoscaler) bool {
	condition := apimeta.FindStatusCondition(pa.Status.Conditions, ConditionValidSpec)
	return pa.Generation > 0 &&
		condition != nil &&
		condition.Status == metav1.ConditionFalse &&
		condition.ObservedGeneration == pa.Generation
}

// reconcileCustomPA handles KPA and APA strategies using WorkloadScaler (generic /scale or StormService role-level).
func (r *PodAutoscalerReconciler) reconcileCustomPA(ctx context.Context, pa autoscalingv1alpha1.PodAutoscaler) (ctrl.Result, error) {
	paStatusOriginal := pa.Status.DeepCopy()
	result, err := r.scaleCustomPA(ctx, &pa)
	// Report Ready for the outcome of this pass instead of waiting for
	// computeStatus to see it on the next reconcile.
	apimeta.SetStatusCondition(&pa.Status.Conditions, readyCondition(&pa.Status, pa.Spec.MaxReplicas > 0, metav1.Now()))
	// Every outcome is written here, failures included, so a step that fails
	// cannot leave the conditions reported by the steps before it unsaved.
	if updateErr := r.updateStatusIfNeeded(ctx, paStatusOriginal, &pa); updateErr != nil {
		return ctrl.Result{}, updateErr
	}
	return result, err
}

// scaleCustomPA runs one scaling pass and records the outcome in pa.Status.
// The caller persists the status.
func (r *PodAutoscalerReconciler) scaleCustomPA(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) (ctrl.Result, error) {
	scaleReference := fmt.Sprintf("%s/%s/%s", pa.Spec.ScaleTargetRef.Kind, pa.Namespace, pa.Spec.ScaleTargetRef.Name)
	if pa.Spec.SubTargetSelector != nil && pa.Spec.SubTargetSelector.RoleName != "" {
		scaleReference = fmt.Sprintf("%s/%s/%s/%s", pa.Spec.ScaleTargetRef.Kind, pa.Namespace, pa.Spec.ScaleTargetRef.Name, pa.Spec.SubTargetSelector.RoleName)
	}

	// Step 1: Get scaleObj resource
	scaleObj, _, err := r.getScaleResource(ctx, pa)
	if err != nil {
		r.recordScaleError(pa, "FailedGetScale", err)
		setCondition(pa, "AbleToScale", metav1.ConditionFalse, "FailedGetScale", "unable to get target scaleObj: %v", err)
		return ctrl.Result{}, fmt.Errorf("failed to get scaleObj for %s: %w", scaleReference, err)
	}

	// Step 2: Get current replicas from scale object. Scaling decisions start from the
	// configured count, the one last written to the target, while status reports the
	// observed count. See ReplicaCounts.
	counts, err := r.workloadScaleClient.GetCurrentReplicasFromScale(ctx, pa, scaleObj)
	if err != nil {
		r.EventRecorder.Eventf(pa, corev1.EventTypeWarning, "FailedGetReplicas", "Error extracting replicas: %v", err)
		setCondition(pa, "AbleToScale", metav1.ConditionFalse, "FailedGetReplicas", "unable to get current replicas: %v", err)
		return ctrl.Result{}, fmt.Errorf("failed to get current replicas: %w", err)
	}
	// Reported only once both reads succeed. Setting it before the replicas
	// read would flip the condition to True and back to False on every failing
	// pass, and each flip moves its transition time and so rewrites status.
	setCondition(pa, "AbleToScale", metav1.ConditionTrue, "SucceededGetScale", "successfully retrieved target scale")

	// Step 3: Compute scaling decision with selector
	// Pass ScaleTargetRef to handle special cases like RayClusterFleet
	currentReplicas := counts.Configured
	scaleDecision, err := r.computeScaleDecision(ctx, *pa, scaleObj, currentReplicas)
	if err != nil {
		setStatus(pa, counts.Observed, currentReplicas, false, ReasonFailedComputeScale, false, false, false, err)
		// setStatus reports a held replica count as Stable. Say why it is held
		// instead: like the HPA, a failure to compute a recommendation is
		// ScalingActive=False, while AbleToScale keeps reporting the scale access.
		setCondition(pa, ConditionScalingActive, metav1.ConditionFalse, ReasonFailedComputeScale, "unable to compute the desired replicas: %v", err)
		r.EventRecorder.Event(pa, corev1.EventTypeWarning, ReasonFailedComputeScale, err.Error())
		if scaleDecision != nil {
			// Keep the failed-source gauge current when every source failed.
			r.reportMetricSourceHealth(pa, scaleDecision)
		}
		return ctrl.Result{}, fmt.Errorf("failed to compute scaling decision for %s: %w", scaleReference, err)
	}
	r.monitor.RecordScaleAction(pa.Namespace, pa.Name, scaleDecision.Algorithm, scaleDecision.Reason, scaleDecision.DesiredReplicas)
	r.reportMetricSourceHealth(pa, scaleDecision)

	// Only emit event if we should scale
	if scaleDecision.ShouldScale {
		r.EventRecorder.Eventf(pa, corev1.EventTypeNormal, "AlgorithmRun",
			"%s algorithm completed. currentReplicas: %d, desiredReplicas: %d, shouldScale: %t",
			pa.Spec.ScalingStrategy, currentReplicas, scaleDecision.DesiredReplicas, scaleDecision.ShouldScale)
	} else {
		klog.V(4).InfoS("Skipping event: no change in replica count", "replicas", currentReplicas)
	}

	// Step 4: Apply scaling if needed
	var scaleError error
	if scaleDecision.ShouldScale {
		scaleError = r.workloadScaleClient.SetDesiredReplicas(ctx, pa, scaleDecision.DesiredReplicas)
		if scaleError != nil {
			r.recordScaleError(pa, "FailedRescale", scaleError)
			setCondition(pa, "AbleToScale", metav1.ConditionFalse, "FailedUpdateScale", "unable to apply desired replicas: %v", scaleError)
			klog.ErrorS(scaleError, "Failed to apply scaling", "PodAutoscaler", klog.KObj(pa))
		} else {
			klog.InfoS("Successfully rescaled",
				"PodAutoscaler", klog.KObj(pa),
				"currentReplicas", currentReplicas,
				"desiredReplicas", scaleDecision.DesiredReplicas,
				"reason", scaleDecision.Reason)
			r.EventRecorder.Eventf(pa, corev1.EventTypeNormal, "SuccessfulRescale",
				"New size: %d; reason: %s", scaleDecision.DesiredReplicas, scaleDecision.Reason)
		}
	}

	// Step 5: Update status
	setStatus(pa, counts.Observed, scaleDecision.DesiredReplicas,
		scaleDecision.ShouldScale, scaleDecision.Reason, scaleDecision.PendingReplicaGuardActive,
		scaleDecision.ScaleDownHeld, scaleError == nil, scaleError)

	if scaleError != nil {
		return ctrl.Result{}, fmt.Errorf("failed to apply scaling for %s: %w", scaleReference, scaleError)
	}
	return resultWithNextScheduleRequeue(pa, r.nowTime()), nil
}

// scaleForResourceMappings attempts to fetch the scale for the resource with the given name and namespace,
// trying each RESTMapping in turn until a working one is found.  If none work, the first error is returned.
// It returns both the scale, as well as the group-resource from the working mapping.
func (r *PodAutoscalerReconciler) scaleForResourceMappings(ctx context.Context, namespace, name string, mappings []*apimeta.RESTMapping) (*unstructured.Unstructured, schema.GroupResource, error) {
	var firstErr error
	for i, mapping := range mappings {
		targetGR := mapping.Resource.GroupResource()

		gvk := schema.GroupVersionKind{
			Group:   mapping.GroupVersionKind.Group,
			Version: mapping.GroupVersionKind.Version,
			Kind:    mapping.GroupVersionKind.Kind,
		}
		scale := &unstructured.Unstructured{}
		scale.SetGroupVersionKind(gvk)
		scale.SetNamespace(namespace)
		scale.SetName(name)

		err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, scale)
		if err == nil {
			return scale, targetGR, nil
		}

		if firstErr == nil {
			firstErr = err
		}

		// if this is the first error, remember it,
		// then go on and try other mappings until we find a good one
		if i == 0 {
			firstErr = err
		}
	}

	// make sure we handle an empty set of mappings
	if firstErr == nil {
		firstErr = fmt.Errorf("unrecognized resource")
	}

	return nil, schema.GroupResource{}, firstErr
}

func (r *PodAutoscalerReconciler) updateScale(ctx context.Context, namespace string, targetGR schema.GroupResource, scale *unstructured.Unstructured, replicas int32) error {
	err := unstructured.SetNestedField(scale.Object, int64(replicas), "spec", "replicas")
	if err != nil {
		return err
	}

	// Update scale object
	err = r.Update(ctx, scale)
	if err != nil {
		return err
	}

	return nil
}

// setCondition sets the specific condition type on the given PA to the specified value with the given reason
// and message.  The message and args are treated like a format string.  The condition will be added if it is
// not present.
func setCondition(pa *autoscalingv1alpha1.PodAutoscaler, conditionType string, status metav1.ConditionStatus, reason, message string, args ...interface{}) {
	pa.Status.Conditions = podutils.SetConditionInList(pa.Status.Conditions, conditionType, status, reason, message, args...)
}

// setStatus recreates the status of the given PA, updating the current and
// desired replicas, as well as the metric statuses and optionally records a scaling decision
func setStatus(pa *autoscalingv1alpha1.PodAutoscaler, currentReplicas, desiredReplicas int32, rescale bool, reason string, pendingGuardActive, scaleDownHeld bool, success bool, err error) {
	pa.Status = autoscalingv1alpha1.PodAutoscalerStatus{
		ActualScale:     currentReplicas,
		DesiredScale:    desiredReplicas,
		LastScaleTime:   pa.Status.LastScaleTime,
		Conditions:      pa.Status.Conditions,
		ScalingHistory:  pa.Status.ScalingHistory, // preserve existing history
		ScheduledBounds: scheduledBoundsStatus(pa, time.Now()),
	}

	// A held scale-down is not scaling, even while observed replicas still
	// differ from the held count. The condition is set once, so an unchanged
	// held pass leaves its lastTransitionTime and the status alone.
	scalingActive := desiredReplicas != currentReplicas && !scaleDownHeld
	scalingMessage := fmt.Sprintf("desired=%d, actual=%d", desiredReplicas, currentReplicas)
	if reason != "" {
		scalingMessage = fmt.Sprintf("%s; reason=%s", scalingMessage, reason)
	}
	scalingReason := ReasonStable
	if scaleDownHeld {
		scalingReason = ReasonScaleDownHeld
	} else if scalingActive {
		scalingReason = ReasonReconcilingScaleDiff
	} else if pendingGuardActive {
		scalingReason = ReasonPendingReplicas
	}
	setCondition(pa, ConditionScalingActive, boolToCond(scalingActive), scalingReason, scalingMessage)

	if rescale || !success {
		now := metav1.NewTime(time.Now())

		// Check if this is a genuine scaling event or just a quick follow-up reconciliation
		var shouldRecordHistory bool
		if len(pa.Status.ScalingHistory) == 0 {
			shouldRecordHistory = true
		} else {
			lastScale := pa.Status.ScalingHistory[len(pa.Status.ScalingHistory)-1]
			// Only record if:
			// 1. More than minScalingHistoryRecordInterval have passed since last scaling decision, or
			// 2. The desired scale is different from the last recorded scale, or
			// 3. The success status has changed (success to failure or vice versa), or
			// 4. There's a different error message
			timeSinceLastScale := now.Sub(lastScale.Timestamp.Time)
			if timeSinceLastScale > minScalingHistoryRecordInterval ||
				lastScale.NewScale != desiredReplicas ||
				lastScale.Success != success ||
				(err != nil && lastScale.Error != err.Error()) {
				shouldRecordHistory = true
			}
		}
		if shouldRecordHistory {
			pa.Status.LastScaleTime = &now
			decision := autoscalingv1alpha1.ScalingDecision{
				Timestamp:     metav1.Now(),
				PreviousScale: currentReplicas,
				NewScale:      desiredReplicas,
				Reason:        reason,
				Success:       success,
			}
			if err != nil {
				decision.Error = err.Error()
			}
			// First trim if at maximum size
			if len(pa.Status.ScalingHistory) >= maxScalingHistorySize {
				pa.Status.ScalingHistory = pa.Status.ScalingHistory[1:]
			}

			// Then append the new decision
			pa.Status.ScalingHistory = append(pa.Status.ScalingHistory, decision)
		}

	}
}

func (r *PodAutoscalerReconciler) updateStatusIfNeeded(ctx context.Context, oldStatus *autoscalingv1alpha1.PodAutoscalerStatus, newPA *autoscalingv1alpha1.PodAutoscaler) error {
	// skip status update if the status is not exact same
	if apiequality.Semantic.DeepEqual(oldStatus, &newPA.Status) {
		return nil
	}
	// Use retry.RetryOnConflict to handle "object has been modified"
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &autoscalingv1alpha1.PodAutoscaler{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(newPA), latest); err != nil {
			return err
		}
		// second semantic equality check on the API server.
		// It's possible that another reconciler or controller
		// has already updated the status to the desired state while we were waiting.
		// If so, skip the update to avoid redundant writes and unnecessary resourceVersion bumps.
		if apiequality.Semantic.DeepEqual(&latest.Status, &newPA.Status) {
			return nil
		}
		latest.Status = newPA.Status
		return r.Status().Update(ctx, latest)
	})
}

// updateStatus actually does the update request for the status of the given PA
func (r *PodAutoscalerReconciler) updateStatus(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) error {
	if err := r.Status().Update(ctx, pa); err != nil {
		r.EventRecorder.Event(pa, corev1.EventTypeWarning, "FailedUpdateStatus", err.Error())
		return fmt.Errorf("failed to update status for %s: %v", pa.Name, err)
	}
	logger := klog.FromContext(ctx)
	logger.V(4).Info("Successfully updated status", "PodAutoscaler", klog.KObj(pa))
	return nil
}

// ScaleDecision represents a scaling decision made by the autoscaler
type ScaleDecision struct {
	DesiredReplicas           int32
	ShouldScale               bool
	Reason                    string
	Algorithm                 string
	PendingReplicaGuardActive bool
	// FailedMetrics names the metric sources that could not be read for this decision.
	FailedMetrics []string
	// ScaleDownHeld is set when hold-scale-down-on-metric-failure kept the
	// replicas from going down because a metric source failed.
	ScaleDownHeld bool
}

// getScaleResource retrieves the scale resource for the PodAutoscaler target
func (r *PodAutoscalerReconciler) getScaleResource(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) (*unstructured.Unstructured, schema.GroupResource, error) {
	targetGV, err := schema.ParseGroupVersion(pa.Spec.ScaleTargetRef.APIVersion)
	if err != nil {
		return nil, schema.GroupResource{}, fmt.Errorf("invalid API version in scale target reference: %w", err)
	}

	targetGK := schema.GroupKind{
		Group: targetGV.Group,
		Kind:  pa.Spec.ScaleTargetRef.Kind,
	}
	mappings, err := r.Mapper.RESTMappings(targetGK)
	if err != nil {
		return nil, schema.GroupResource{}, fmt.Errorf("unable to determine resource for scale target reference: %w", err)
	}

	scale, targetGR, err := r.scaleForResourceMappings(ctx, pa.Namespace, pa.Spec.ScaleTargetRef.Name, mappings)
	if err != nil {
		return nil, schema.GroupResource{}, fmt.Errorf("failed to query scale subresource: %w", err)
	}

	return scale, targetGR, nil
}

// computeScaleDecision determines if scaling is needed and what the target should be
func (r *PodAutoscalerReconciler) computeScaleDecision(
	ctx context.Context,
	pa autoscalingv1alpha1.PodAutoscaler,
	scaleObj *unstructured.Unstructured,
	currentReplicas int32,
) (*ScaleDecision, error) {
	bounds, err := paschedules.Resolve(&pa, r.nowTime())
	if err != nil {
		return nil, err
	}
	minReplicas := bounds.MinReplicas
	maxReplicas := bounds.MaxReplicas

	// Check if scaling should be disabled (replica is 0 and minReplicas != 0).
	// An active schedule with an explicit minReplicas is allowed to warm replicas
	// from zero during its window.
	if currentReplicas == 0 && minReplicas != 0 && !bounds.ActiveScheduleHasMinReplicas {
		return &ScaleDecision{
			DesiredReplicas: 0,
			ShouldScale:     false,
			Reason:          "scaling disabled: current replicas is 0",
			Algorithm:       "boundary-check",
		}, nil
	}

	if currentReplicas == 0 && minReplicas > 0 {
		return &ScaleDecision{
			DesiredReplicas: minReplicas,
			ShouldScale:     true,
			Reason:          "current replicas below minimum",
			Algorithm:       "boundary-check",
		}, nil
	}

	// Create scaling context as single source of truth for PA-level configuration
	scalingContext := r.createScalingContextWithBounds(pa, bounds)

	// Use autoscaler for metric-based scaling with provided selector
	replicaResult, err := r.computeMetricBasedReplicas(ctx, pa, scalingContext, scaleObj, currentReplicas)
	if err != nil {
		var failedMetrics []string
		if replicaResult != nil {
			failedMetrics = replicaResult.FailedMetrics
		}
		if currentReplicas > maxReplicas {
			return &ScaleDecision{
				DesiredReplicas: maxReplicas,
				ShouldScale:     true,
				Reason:          withFailedMetrics("current replicas above maximum", failedMetrics),
				Algorithm:       "boundary-check",
				FailedMetrics:   failedMetrics,
			}, nil
		}
		if currentReplicas < minReplicas {
			return &ScaleDecision{
				DesiredReplicas: minReplicas,
				ShouldScale:     true,
				Reason:          withFailedMetrics("current replicas below minimum", failedMetrics),
				Algorithm:       "boundary-check",
				FailedMetrics:   failedMetrics,
			}, nil
		}
		// The decision carries only the failed metric sources, so the caller
		// can still report them when every source failed.
		return &ScaleDecision{FailedMetrics: failedMetrics}, fmt.Errorf("failed to compute metric-based replicas: %w", err)
	}

	metricDesiredReplicas := replicaResult.DesiredReplicas
	metricName := replicaResult.Algorithm
	if metricName == "" {
		metricName = string(pa.Spec.ScalingStrategy)
	}

	// A scale-down the remaining sources ask for is held in two cases.
	//
	// A dropped Ready pod (its scrape did not return within the collection
	// deadline) holds the scale-down *by default*: before this collector added
	// a bounded deadline, that pod's sample was waited for and counted, so a
	// dropped sample now under-counts load and can ask for a spurious scale-down
	// that would not have happened. Holding it simply restores the prior
	// behavior, so it must not depend on an opt-in nobody has set.
	//
	// A failed metric *source* is the pre-existing case, governed by the opt-in
	// hold-scale-down-on-metric-failure (as Kubernetes HPA does): that failure
	// mode predates this change, so operators keep choosing whether to hold.
	//
	// Either way the held recommendation is not recorded for the cooldown
	// windows, so data the hold does not trust cannot delay a later scale-up,
	// and a scale-up from the samples we did collect still goes through. Bounds
	// still apply below.
	scaleDownHeld := pa.Spec.ScalingStrategy != autoscalingv1alpha1.HPA &&
		metricDesiredReplicas < currentReplicas &&
		(replicaResult.DroppedReadyPods > 0 ||
			(len(replicaResult.FailedMetrics) > 0 && scalingContext.GetHoldScaleDownOnMetricFailure()))

	// Apply cooldown window for KPA/APA (not for HPA which is managed by K8s)
	desiredReplicas := metricDesiredReplicas
	if scaleDownHeld {
		desiredReplicas = currentReplicas
	} else if pa.Spec.ScalingStrategy != autoscalingv1alpha1.HPA {
		desiredReplicas = r.stabilizeRecommendation(&pa, scalingContext, metricDesiredReplicas, currentReplicas)
	}

	reason := ""

	pendingGuardActive := replicaResult.PendingReplicaGuardActive

	// Hard replica bounds always take precedence over metric and pending-replica recommendations.
	if desiredReplicas > maxReplicas {
		klog.InfoS("Scaling adjustment: Algorithm recommended scaling above maximum limit",
			"recommendedReplicas", desiredReplicas, "adjustedTo", maxReplicas)
		desiredReplicas = maxReplicas
	} else if desiredReplicas < minReplicas {
		klog.InfoS("Scaling adjustment: Algorithm recommended scaling below minimum limit",
			"recommendedReplicas", desiredReplicas, "adjustedTo", minReplicas)
		desiredReplicas = minReplicas
	}

	shouldScale := desiredReplicas != currentReplicas
	if shouldScale {
		if scaleDownHeld && desiredReplicas > currentReplicas {
			// The hold kept the replicas, so only the bounds can move them.
			reason = withFailedMetrics("current replicas below minimum", replicaResult.FailedMetrics)
		} else if scaleDownHeld {
			reason = withFailedMetrics("current replicas above maximum", replicaResult.FailedMetrics)
		} else if desiredReplicas > currentReplicas {
			reason = fmt.Sprintf("%s above target", metricName)
		} else {
			reason = "All metrics below target"
			if len(replicaResult.FailedMetrics) > 0 {
				reason = fmt.Sprintf("Available metrics below target (%s could not be read)",
					strings.Join(replicaResult.FailedMetrics, ", "))
			}
		}
	} else if scaleDownHeld {
		reason = heldReason(replicaResult.FailedMetrics, replicaResult.DroppedReadyPods)
	} else if pendingGuardActive {
		reason = replicaResult.Reason
	} else {
		reason = "stable"
	}

	return &ScaleDecision{
		DesiredReplicas:           desiredReplicas,
		ShouldScale:               shouldScale,
		Reason:                    reason,
		Algorithm:                 metricName,
		PendingReplicaGuardActive: pendingGuardActive,
		FailedMetrics:             replicaResult.FailedMetrics,
		ScaleDownHeld:             scaleDownHeld && !shouldScale,
	}, nil
}

// applyScaling applies the scaling decision to the target resource
func (r *PodAutoscalerReconciler) applyScaling(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler, targetGR schema.GroupResource, scale *unstructured.Unstructured, decision *ScaleDecision) error {
	return r.updateScale(ctx, pa.Namespace, targetGR, scale, decision.DesiredReplicas)
}

// recordScaleError records scaling-related errors as events
func (r *PodAutoscalerReconciler) recordScaleError(pa *autoscalingv1alpha1.PodAutoscaler, reason string, err error) {
	r.EventRecorder.Event(pa, corev1.EventTypeWarning, reason, err.Error())
}

// computeMetricBasedReplicas uses the autoscaler to compute desired replicas based on metrics
func (r *PodAutoscalerReconciler) computeMetricBasedReplicas(
	ctx context.Context,
	pa autoscalingv1alpha1.PodAutoscaler,
	scalingContext scalingctx.ScalingContext,
	scaleObject *unstructured.Unstructured,
	currentReplicas int32,
) (*ReplicaComputeResult, error) {
	// Get pod selector - this handles both generic scaling and role-level scaling
	// Use the scale object we already have to avoid extra API call
	labelsSelector, err := r.workloadScaleClient.GetPodSelectorFromScale(ctx, &pa, scaleObject)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod selector: %w", err)
	}

	// Append ray head worker requirement for label selector if needed
	if scaleObject.GetAPIVersion() == orchestrationv1alpha1.GroupVersion.String() && scaleObject.GetKind() == RayClusterFleet {
		newRequirement, err := labels.NewRequirement("ray.io/node-type", selection.Equals, []string{"head"})
		if err != nil {
			return nil, fmt.Errorf("failed to add ray.io/node-type requirement to label selector: %w", err)
		}
		labelsSelector = labelsSelector.Add(*newRequirement)
	}

	podList, err := podutils.GetPodListByLabelSelector(ctx, r.Client, pa.Namespace, labelsSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod list: %w", err)
	}
	replicaState := replicaStateFromPods(podList.Items, currentReplicas)
	// Pods that are deleting or finished are not part of the scale; a draining
	// pod still serves its in-flight requests, and counting them would scale up
	// for load that leaves with the pod.
	metricPods := activeMetricPods(podList.Items)

	// Create request for autoscaler with ScalingContext
	replicaRequest := ReplicaComputeRequest{
		PodAutoscaler:   pa,
		ScalingContext:  scalingContext,
		CurrentReplicas: currentReplicas,
		ReplicaState:    replicaState,
		Pods:            metricPods,
		Timestamp:       r.nowTime(),
	}

	// Use autoscaler to compute desired replicas
	return r.autoScaler.ComputeDesiredReplicas(ctx, replicaRequest)
}

// stabilizeRecommendation applies cooldown window logic to smooth out replica recommendations.
// It keeps a history of recommendations and, like K8s HPA, clamps current replicas between the
// min recommendation over the scale-up window and the max recommendation over the scale-down
// window, so a brief spike or dip does not change replicas until it persists for the whole window.
func (r *PodAutoscalerReconciler) stabilizeRecommendation(
	pa *autoscalingv1alpha1.PodAutoscaler,
	scalingContext scalingctx.ScalingContext,
	recommendation,
	current int32,
) int32 {
	key := fmt.Sprintf("%s/%s", pa.Namespace, pa.Name)
	now := r.nowTime()

	// Get cooldown window durations from ScalingContext
	scaleUpWindow := scalingContext.GetScaleUpCooldownWindow()
	scaleDownWindow := scalingContext.GetScaleDownCooldownWindow()

	r.recommendationsMu.Lock()
	defer r.recommendationsMu.Unlock()

	// Initialize history if not exists
	if r.recommendations == nil {
		r.recommendations = make(map[string][]timestampedRecommendation)
	}

	// Clean recommendations outside both windows, then add the current one
	r.cleanOldRecommendations(key, now, scaleUpWindow, scaleDownWindow)
	r.recommendations[key] = append(r.recommendations[key], timestampedRecommendation{
		recommendation: recommendation,
		timestamp:      now,
	})

	// Scale up only to the lowest recommendation seen in the scale-up window and
	// scale down only to the highest recommendation seen in the scale-down window.
	upRecommendation := recommendation
	downRecommendation := recommendation
	upCutoff := now.Add(-scaleUpWindow)
	downCutoff := now.Add(-scaleDownWindow)
	for _, rec := range r.recommendations[key] {
		if rec.timestamp.After(upCutoff) && rec.recommendation < upRecommendation {
			upRecommendation = rec.recommendation
		}
		if rec.timestamp.After(downCutoff) && rec.recommendation > downRecommendation {
			downRecommendation = rec.recommendation
		}
	}

	// The first recommendation after a pause has no history. Use the
	// persisted resume time so retries and restarts cannot shorten the
	// scale-down window. Scale-up and hard bounds remain independent.
	if paused := apimeta.FindStatusCondition(pa.Status.Conditions, ConditionPaused); paused != nil &&
		paused.Status == metav1.ConditionFalse && scaleDownWindow > 0 && paused.LastTransitionTime.After(downCutoff) {
		downRecommendation = max(downRecommendation, current)
	}

	stabilized := current
	if stabilized < upRecommendation {
		stabilized = upRecommendation
	}
	if stabilized > downRecommendation {
		stabilized = downRecommendation
	}

	klog.V(4).InfoS("Stabilization applied",
		"pa", key,
		"recommendation", recommendation,
		"current", current,
		"stabilized", stabilized,
		"scaleUpWindow", scaleUpWindow,
		"scaleDownWindow", scaleDownWindow,
		"historyCount", len(r.recommendations[key]))

	return stabilized
}

func (r *PodAutoscalerReconciler) nowTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// cleanOldRecommendations removes recommendations older than the largest window
func (r *PodAutoscalerReconciler) cleanOldRecommendations(key string, now time.Time, scaleUpWindow, scaleDownWindow time.Duration) {
	maxWindow := scaleUpWindow
	if scaleDownWindow > maxWindow {
		maxWindow = scaleDownWindow
	}

	cutoff := now.Add(-maxWindow)
	history := r.recommendations[key]

	newHistory := history[:0]
	for _, rec := range history {
		if rec.timestamp.After(cutoff) {
			newHistory = append(newHistory, rec)
		}
	}
	r.recommendations[key] = newHistory
}

// createScalingContext creates a ScalingContext for the given PodAutoscaler
// This is the single source of truth for all PA-level configuration
func (r *PodAutoscalerReconciler) createScalingContext(pa autoscalingv1alpha1.PodAutoscaler) scalingctx.ScalingContext {
	return r.createScalingContextWithBounds(pa, paschedules.BaseBounds(&pa))
}

func (r *PodAutoscalerReconciler) createScalingContextWithBounds(pa autoscalingv1alpha1.PodAutoscaler, bounds paschedules.Bounds) scalingctx.ScalingContext {
	// Create base context with defaults
	ctx := scalingctx.NewBaseScalingContext()

	// Update with PA-specific values from annotations
	if err := ctx.UpdateByPaTypes(&pa); err != nil {
		// Log error but continue with defaults
		klog.ErrorS(err, "Failed to update scaling context from PodAutoscaler, using defaults",
			"namespace", pa.Namespace, "name", pa.Name)
	}

	ctx.SetMinReplicas(bounds.MinReplicas)
	ctx.SetMaxReplicas(bounds.MaxReplicas)

	return ctx
}

func scheduledBoundsStatus(pa *autoscalingv1alpha1.PodAutoscaler, now time.Time) *autoscalingv1alpha1.ScheduledBoundsStatus {
	bounds, err := paschedules.Resolve(pa, now)
	if err != nil {
		bounds = paschedules.BaseBounds(pa)
	}
	status := &autoscalingv1alpha1.ScheduledBoundsStatus{
		EffectiveMinReplicas: bounds.MinReplicas,
		EffectiveMaxReplicas: bounds.MaxReplicas,
	}
	if bounds.ActiveSchedule != "" {
		status.ActiveSchedule = bounds.ActiveSchedule
	}
	return status
}

func resultWithNextScheduleRequeue(pa *autoscalingv1alpha1.PodAutoscaler, now time.Time) ctrl.Result {
	next, ok, err := paschedules.NextTransition(pa, now)
	if err != nil || !ok {
		return ctrl.Result{}
	}
	return ctrl.Result{RequeueAfter: next}
}
