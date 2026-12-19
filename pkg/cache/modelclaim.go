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

package cache

import (
	"context"
	"maps"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

type modelClaimBinding struct {
	podKey  string
	binding utils.ModelClaimBinding
}

// modelClaimRecord is what the gateway knows of one ModelClaim object: the
// name it serves, its phase, why it does not serve yet, its engine, and args.
type modelClaimRecord struct {
	model      string
	phase      string
	reason     string
	engine     string
	engineArgs map[string]string
}

// modelClaimState tracks all ModelClaim advertisements, including port-0
// bindings. It never participates in normal model-to-pod routing.
//
// It also tracks the ModelClaim objects themselves. A claim that is not placed
// yet has no pod to advertise it, and is known only there.
type modelClaimState struct {
	mu       sync.RWMutex
	bindings map[string]map[string]modelClaimBinding
	// claims holds each ModelClaim object by namespace/name.
	claims map[string]modelClaimRecord
}

func (s *modelClaimState) set(podKey, model string, binding utils.ModelClaimBinding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bindings == nil {
		s.bindings = make(map[string]map[string]modelClaimBinding)
	}
	byPod := s.bindings[model]
	if byPod == nil {
		byPod = make(map[string]modelClaimBinding)
		s.bindings[model] = byPod
	}
	byPod[podKey] = modelClaimBinding{podKey: podKey, binding: binding}
}

func (s *modelClaimState) clearPod(podKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for model, byPod := range s.bindings {
		delete(byPod, podKey)
		if len(byPod) == 0 {
			delete(s.bindings, model)
		}
	}
}

func (s *modelClaimState) get(model string) []modelClaimBinding {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byPod := s.bindings[model]
	out := make([]modelClaimBinding, 0, len(byPod))
	for _, binding := range byPod {
		out = append(out, binding)
	}
	sort.Slice(out, func(i, j int) bool {
		leftPriority := modelClaimBindingPriority(out[i].binding.State)
		rightPriority := modelClaimBindingPriority(out[j].binding.State)
		if leftPriority != rightPriority {
			return leftPriority > rightPriority
		}
		return out[i].podKey < out[j].podKey
	})
	return out
}

func modelClaimBindingPriority(state string) int {
	switch state {
	case constants.ModelClaimRoutingStateActive:
		return 4
	case constants.ModelClaimRoutingStateActivating:
		return 3
	case constants.ModelClaimRoutingStateSleeping:
		return 2
	case constants.ModelClaimRoutingStateFailed:
		return 1
	default:
		return 0
	}
}

// setClaim records a claim, in place of what was known of it before. A claim
// that now serves another name no longer answers for the old one.
func (s *modelClaimState) setClaim(key string, record modelClaimRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claims == nil {
		s.claims = make(map[string]modelClaimRecord)
	}
	s.claims[key] = record
}

func (s *modelClaimState) clearClaim(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.claims, key)
}

func (s *modelClaimState) claimEngineConfig(claimKey string) (engine string, args map[string]string, found bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.claims[claimKey]
	if !ok {
		return "", nil, false
	}
	return record.engine, record.engineArgs, true
}

// claim returns the record of the first claim, by namespace and name, that
// serves a model. A claim that waits while another claim keeps its model name
// answers only when no other claim serves the name. It walks every claim. It is
// asked only about a model that no pod advertises.
func (s *modelClaimState) claim(model string) (modelClaimRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var first string
	var record modelClaimRecord
	found, firstWaits := false, false
	for key, candidate := range s.claims {
		if candidate.model != model {
			continue
		}
		waits := candidate.reason == constants.ModelClaimReasonModelNameInUse
		if !found || (firstWaits && !waits) || (waits == firstWaits && key < first) {
			first, record, found, firstWaits = key, candidate, true, waits
		}
	}
	return record, found
}

// ModelClaimBinding skips inactive Pods and prefers dormant bindings in the order
// activating > sleeping > failed, with Pod key order breaking ties.
func (c *Store) ModelClaimBinding(modelName string) (*v1.Pod, utils.ModelClaimBinding, bool) {
	for _, known := range c.modelClaims.get(modelName) {
		metaPod, found := c.metaPods.Load(known.podKey)
		if !found || metaPod == nil || metaPod.Pod == nil {
			continue
		}
		pod := metaPod.Pod
		if !utils.IsPodActive(pod) {
			continue
		}
		return pod, known.binding, true
	}
	return nil, utils.ModelClaimBinding{}, false
}

// setModelClaim records a ModelClaim object as the gateway sees it. A claim
// being deleted is forgotten at once, since the model it serves is going away.
func (c *Store) setModelClaim(claim *modelv1alpha1.ModelClaim) {
	key := claim.Namespace + "/" + claim.Name
	if !claim.DeletionTimestamp.IsZero() {
		c.modelClaims.clearClaim(key)
		return
	}
	var engineArgs map[string]string
	if claim.Spec.EngineConfig != nil && len(claim.Spec.EngineConfig.Args) > 0 {
		engineArgs = maps.Clone(claim.Spec.EngineConfig.Args)
	}
	c.modelClaims.setClaim(key, modelClaimRecord{
		model:      modelClaimServedName(claim),
		phase:      string(claim.Status.Phase),
		reason:     modelClaimReason(claim),
		engine:     claim.Spec.Engine,
		engineArgs: engineArgs,
	})
}

func (c *Store) deleteModelClaim(claim *modelv1alpha1.ModelClaim) {
	c.modelClaims.clearClaim(claim.Namespace + "/" + claim.Name)
}

// ModelClaimStatus reports the phase of the ModelClaim that serves a model,
// and why it does not serve yet, whether or not a pod advertises it. With
// several claims for one name, the first by namespace and name answers, as for
// bindings, passing over a claim that waits for the name.
func (c *Store) ModelClaimStatus(modelName string) (string, string, bool) {
	record, found := c.modelClaims.claim(modelName)
	return record.phase, record.reason, found
}

// modelClaimServedName is the name clients address a claim's model by, as the
// controller advertises it: its modelName, or else the claim's own name. It has
// to agree with servedModelName in the ModelClaim controller.
func modelClaimServedName(claim *modelv1alpha1.ModelClaim) string {
	if claim.Spec.ModelName != nil && *claim.Spec.ModelName != "" {
		return *claim.Spec.ModelName
	}
	return claim.Name
}

// modelClaimReason is why a claim does not serve yet, in the controller's own
// word. A claim that waits for a card says why on its Scheduled condition, and
// one that failed says why on its Ready condition. Only the condition its phase
// is about is read, since the other can be stale: the controller leaves
// Scheduled False from an earlier refusal after the claim moves on.
func modelClaimReason(claim *modelv1alpha1.ModelClaim) string {
	conditionType := modelv1alpha1.ModelClaimConditionReady
	switch claim.Status.Phase {
	case "", modelv1alpha1.ModelClaimPending, modelv1alpha1.ModelClaimScheduling:
		conditionType = modelv1alpha1.ModelClaimConditionTypeScheduled
	}
	condition := meta.FindStatusCondition(claim.Status.Conditions, string(conditionType))
	if condition == nil || condition.Status != metav1.ConditionFalse {
		return ""
	}
	return condition.Reason
}

var _ ModelClaimBindingProvider = (*Store)(nil)
var _ ModelClaimStatusProvider = (*Store)(nil)

// A target's identity is its pointer. Recreating it on binding changes fences off
// old work even when an engine wakes at the same address.
type modelClaimMetricsTarget struct {
	pod     *v1.Pod
	binding utils.ModelClaimBinding
	records utils.SyncMap[string, MetricRecord]

	mu             sync.Mutex // Serializes publication with retirement. Never held during a scrape.
	retired        bool
	scheduled      bool
	failures       int
	nextFetchAt    time.Time
	metricPod      *v1.Pod // Pod metadata with the engine type resolved for this binding.
	detectedEngine string  // Last engine unambiguously identified by a /metrics scrape (vllm: or sglang:).
	emitted        map[string]map[string]string
}

// detectedEngineType returns the last engine type unambiguously identified by a
// /metrics scrape for this ModelClaim binding, or "" if none has been observed.
func (target *modelClaimMetricsTarget) detectedEngineType() string {
	if target == nil {
		return ""
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	return target.detectedEngine
}

func (pod *Pod) modelMetricStore(model string) *utils.SyncMap[string, MetricRecord] {
	if target := pod.claimMetrics[model]; target != nil {
		return &target.records
	}
	return &pod.ModelMetrics
}

func (c *Store) isModelClaimMetricsPod(pod *v1.Pod) bool {
	if pod == nil || c.disableModelClaimBindings {
		return false
	}
	for key := range pod.Annotations {
		if strings.HasPrefix(key, constants.ModelClaimPodAnnotationPrefix) {
			return true
		}
	}
	if pod.Labels[constants.ModelPoolLabelEnabled] != constants.ModelPoolLabelEnabledValue {
		return false
	}
	// Pool membership alone does not replace a statically advertised model's
	// metrics endpoint.
	_, hasServingModel := getModelNameFromPod(pod)
	return !hasServingModel
}

// reconcileModelClaimMetrics runs under the informer lock before publishing the
// new cache Pod. Preserve sibling targets during routine Pod and binding updates.
func (c *Store) reconcileModelClaimMetrics(old *Pod, pod *v1.Pod, bindings map[string]utils.ModelClaimBinding) map[string]*modelClaimMetricsTarget {
	var targets map[string]*modelClaimMetricsTarget
	if c.isModelClaimMetricsPod(pod) {
		targets = make(map[string]*modelClaimMetricsTarget, len(bindings))
		samePod := old != nil && old.UID == pod.UID && old.Status.PodIP == pod.Status.PodIP &&
			maps.Equal(metrics.DefaultMetricLabels(old.Pod, nil), metrics.DefaultMetricLabels(pod, nil))
		for model, binding := range bindings {
			if binding.State != constants.ModelClaimRoutingStateActive || binding.Port <= 0 {
				continue
			}
			if samePod {
				previous := old.claimMetrics[model]
				if previous != nil && previous.binding.Claim == binding.Claim && previous.binding.Port == binding.Port {
					targets[model] = previous
					continue
				}
			}
			targets[model] = &modelClaimMetricsTarget{
				pod:       pod,
				binding:   binding,
				metricPod: pod,
				emitted:   make(map[string]map[string]string),
			}
		}
	}
	if old != nil {
		for model, target := range old.claimMetrics {
			if targets[model] != target {
				target.retire()
			}
		}
	}
	return targets
}

func (target *modelClaimMetricsTarget) retire() {
	target.mu.Lock()
	defer target.mu.Unlock()

	target.retired = true
	target.clearMetrics()
}

// clearMetrics is called with the target locked.
func (target *modelClaimMetricsTarget) clearMetrics() {
	ctx := &types.RoutingContext{Model: target.binding.Model}
	for name, labels := range target.emitted {
		metrics.DeleteEngineMetricFromPrometheus(ctx, target.metricPod, name, labels)
	}
	clear(target.emitted)
	target.records.Range(func(key string, _ MetricRecord) bool {
		target.records.Delete(key)
		return true
	})

	// Only these engine series are used as inputs to rolling model metrics.
	// History for gateway traffic and other bindings on the pod stays intact.
	prefix := rateHistoryPodPrefix(target.pod.Namespace, target.pod.Name) + target.binding.Model + "/"
	rateCalculator.mu.Lock()
	for name := range recentMeanHistograms {
		delete(rateCalculator.history, prefix+RecentMeanMetricName(name))
	}
	delete(rateCalculator.history, prefix+PrefixCacheHitRatio1m)
	delete(rateCalculator.history, prefix+metrics.PromptTokenTotal)
	delete(rateCalculator.history, prefix+metrics.GenerationTokenTotal)
	rateCalculator.mu.Unlock()
}

func (target *modelClaimMetricsTarget) emitMetric(name string, value metrics.MetricValue, labels map[string]string) {
	ctx := &types.RoutingContext{Model: target.binding.Model}
	previousLabels, emitted := target.emitted[name]
	sameSeries := emitted && maps.Equal(previousLabels, labels)
	if emitted && !sameSeries {
		metrics.DeleteEngineMetricFromPrometheus(ctx, target.metricPod, name, previousLabels)
	}
	if metrics.Metrics[name].MetricType.Raw == metrics.Counter {
		// Engine counters are snapshots. The exporter adds increments, so use
		// the previous raw sample from this binding before the cache is updated.
		increment := value.GetSimpleValue()
		previous, sampled := target.records.Load(target.binding.Model + "/" + name)
		if sameSeries && sampled && increment >= previous.Value.GetSimpleValue() {
			increment -= previous.Value.GetSimpleValue()
		} else {
			// Start the series at the current value after a counter reset or
			// when the binding first publishes this series.
			metrics.DeleteEngineMetricFromPrometheus(ctx, target.metricPod, name, labels)
		}
		value = &metrics.SimpleMetricValue{Value: increment}
	}
	metrics.EmitMetricToPrometheus(ctx, target.metricPod, name, value, labels)
	target.emitted[name] = labels
}

func (c *Store) enqueueModelClaimMetrics(pod *Pod, target *modelClaimMetricsTarget, now time.Time) {
	target.mu.Lock()
	defer target.mu.Unlock()

	switch {
	case target.retired || pod.Status.PodIP == "":
		return
	case now.Before(target.nextFetchAt):
		metrics.IncrementPodMetricsEnqueueDropped(metrics.PodMetricsDropReasonBackoff)
	case target.scheduled:
		metrics.IncrementPodMetricsEnqueueDropped(metrics.PodMetricsDropReasonAlreadyQueued)
	default:
		select {
		case c.podMetricsJobs <- podMetricsJob{Pod: pod, target: target}:
			target.scheduled = true
		default:
			metrics.IncrementPodMetricsEnqueueDropped(metrics.PodMetricsDropReasonQueueFull)
		}
	}
}

func (c *Store) currentModelClaimMetricsPod(target *modelClaimMetricsTarget) *Pod {
	pod, ok := c.metaPods.Load(utils.GeneratePodKey(target.pod.Namespace, target.pod.Name))
	if !ok || pod.claimMetrics[target.binding.Model] != target ||
		!utils.FilterReadyPod(pod.Pod) || c.isPodQuarantined(pod.Pod) {
		return nil
	}
	return pod
}

func (c *Store) scrapeModelClaimMetrics(queuedPod *Pod, target *modelClaimMetricsTarget) {
	var result *metrics.EngineMetricsResult
	var err error
	target.mu.Lock()
	metricPod := target.metricPod
	metricPodEngine := metrics.GetEngineType(*metricPod)
	detected := target.detectedEngine
	target.mu.Unlock()
	engineHint := detected
	if engineHint == "" && target.binding.Claim != "" && target.pod != nil {
		claimKey := target.pod.Namespace + "/" + target.binding.Claim
		if claimEngine, _, watched := c.modelClaims.claimEngineConfig(claimKey); watched && claimEngine != "" {
			engineHint = claimEngine
		}
	}
	if engineHint == "" {
		engineHint = explicitPodEngine(metricPod)
	}
	if engineHint == "" {
		engineHint = metricPodEngine
	}
	if c.currentModelClaimMetricsPod(target) != nil {
		ctx, cancel := context.WithTimeout(context.Background(), podMetricsFetchTimeout)
		defer cancel()
		endpoint := net.JoinHostPort(queuedPod.Status.PodIP, strconv.Itoa(target.binding.Port))
		result, err = c.engineMetricsFetcher.FetchModelTypedMetrics(ctx, endpoint, engineHint, queuedPod.Name,
			target.binding.Model, c.getAllAvailableMetrics())
	}
	fetchedAt := time.Now()

	target.mu.Lock()
	defer target.mu.Unlock()
	target.scheduled = false
	pod := c.currentModelClaimMetricsPod(target)
	if target.retired || pod == nil {
		return
	}
	if err != nil {
		target.failures++
		target.nextFetchAt = fetchedAt.Add(podMetricsBackoffDelay(target.failures))
		metrics.IncrementPodMetricsFetchFailure(engineHint, metrics.PodMetricsFetchFailureReasonFetchError)
		klog.V(4).InfoS("Failed to fetch ModelClaim engine metrics", "pod", klog.KObj(pod.Pod),
			"model", target.binding.Model, "port", target.binding.Port, "error", err)
		return
	}
	if result == nil {
		return
	}
	target.failures = 0
	target.nextFetchAt = time.Time{}
	if result.EngineDetected && result.EngineType != "" {
		target.detectedEngine = result.EngineType
	}
	if result.EngineType != "" && result.EngineType != metricPodEngine {
		target.clearMetrics()
		target.metricPod = target.pod.DeepCopy()
		if target.metricPod.Labels == nil {
			target.metricPod.Labels = make(map[string]string)
		}
		target.metricPod.Labels[constants.ModelLabelEngine] = result.EngineType
	}

	// Binding lifecycle events retire claim metrics as soon as the route stops
	// serving. The ordinary worker's KV-event sleep backstop uses the model
	// identity in Pod metadata, which does not identify a bound engine.
	for metricName, value := range result.Metrics {
		if value == nil {
			continue
		}
		sanitizeMetricValueLabels(pod, value)
		if !shouldSkipMetric(pod.Pod, metricName) {
			c.updateThroughputToksPerS(pod, target.binding.Model, metricName, value)
			c.updateRecentMean(pod, target.binding.Model, metricName, value)
			if !shouldSkipPrometheusExport(metricName) {
				target.emitMetric(metricName, value, value.GetLabelValues())
			}
		}
		target.records.Store(target.binding.Model+"/"+metricName, MetricRecord{Value: value, Timestamp: fetchedAt})
	}
	for key, value := range result.ModelMetrics {
		if value == nil {
			continue
		}
		model, name := parseModelMetricKey(key)
		sanitizeMetricValueLabels(pod, value)
		if !shouldSkipMetric(pod.Pod, name) {
			c.updateThroughputToksPerS(pod, model, name, value)
			c.updateRecentMean(pod, model, name, value)
			if !shouldSkipPrometheusExport(name) {
				target.emitMetric(name, value, value.GetLabelValues())
			}
		}
		target.records.Store(key, MetricRecord{Value: value, Timestamp: fetchedAt})
	}
	c.updateRecentPrefixCacheHitRatio(pod, result.ModelMetrics, fetchedAt, false)
	for _, err := range result.Errors {
		klog.V(4).InfoS("ModelClaim metric parsing error", "pod", klog.KObj(pod.Pod),
			"model", target.binding.Model, "error", err)
	}
}
