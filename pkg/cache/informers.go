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
package cache

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	crdinformers "github.com/vllm-project/aibrix/pkg/client/informers/externalversions"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	atomic_ext "go.uber.org/atomic"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	v1alpha1 "github.com/vllm-project/aibrix/pkg/client/clientset/versioned"
	v1alpha1scheme "github.com/vllm-project/aibrix/pkg/client/clientset/versioned/scheme"
	"k8s.io/client-go/kubernetes/scheme"
)

const (
	modelIdentifier = constants.ModelLabelName
	nodeType        = "ray.io/node-type"
	nodeWorker      = "worker"
	podGroupIndex   = "stormservice.orchestration.aibrix.ai/pod-group-index"
)

var (
	modelAdapterResyncMaxRetries    = 30
	modelAdapterResyncRetryInterval = 1 * time.Second
)

func initCacheInformers(instance *Store, config *rest.Config, stopCh <-chan struct{}) error {
	if err := v1alpha1scheme.AddToScheme(scheme.Scheme); err != nil {
		return err
	}

	k8sClientSet, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	crdClientSet, err := v1alpha1.NewForConfig(config)
	if err != nil {
		return err
	}

	factory := informers.NewSharedInformerFactoryWithOptions(k8sClientSet, 0)
	crdFactory := crdinformers.NewSharedInformerFactoryWithOptions(crdClientSet, 0)

	podInformer := factory.Core().V1().Pods().Informer()
	if _, err := podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    instance.addPod,
		UpdateFunc: instance.updatePod,
		DeleteFunc: instance.deletePod,
	}); err != nil {
		return err
	}

	modelInformer := crdFactory.Model().V1alpha1().ModelAdapters().Informer()
	if _, err = modelInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    instance.addModelAdapter,
		UpdateFunc: instance.updateModelAdapter,
		DeleteFunc: instance.deleteModelAdapter,
	}); err != nil {
		return err
	}

	factory.Start(stopCh)
	crdFactory.Start(stopCh)

	if !cache.WaitForCacheSync(stopCh, podInformer.HasSynced, modelInformer.HasSynced) {
		return errors.New("timed out waiting for caches to sync")
	}

	// After cache sync, resync all ModelAdapters to ensure pod mappings are correct
	// This handles the case where ModelAdapters were processed before their pods were cached
	instance.resyncModelAdapters(modelInformer.GetStore(), stopCh)

	// Log cache state after initialization
	klog.Infof("Cache initialization completed. Models: %v", instance.ListModels())

	return nil
}

// getModelNameFromPod retrieves model name from pod labels first, then annotations.
// This supports cases where model names contain characters invalid for K8s labels (e.g., '/').
func getModelNameFromPod(pod *v1.Pod) (string, bool) {
	return constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
}

func (c *Store) modelClaimBindingsFromPod(pod *v1.Pod) map[string]utils.ModelClaimBinding {
	if c.disableModelClaimBindings {
		return nil
	}
	return utils.ModelClaimBindingsFromPod(pod)
}

func (c *Store) addPod(obj interface{}) {
	pod := obj.(*v1.Pod)
	// Track pods that serve a model either through the standard deployment label
	// or through ModelClaim runtime annotations.
	modelName, ok := getModelNameFromPod(pod)
	modelClaims := c.modelClaimBindingsFromPod(pod)
	if !ok && len(modelClaims) == 0 {
		klog.V(4).InfoS("ignored pod without model label or annotation", "name", pod.Name)
		return
	}

	// ignore worker pod
	if isWorkerPod(pod) {
		return
	}

	// Lifecycle listeners are told after c.mu is released: this defer is registered
	// before the Lock below, so it runs after the deferred Unlock. A listener call
	// made under the lock would block every other pod/model event behind the
	// listener, and would deadlock if the listener called back into the Cache.
	var listeners []PodLifecycleListener
	defer func() {
		for _, l := range listeners {
			l.OnPodFlakyReAdd(pod)
		}
		if pod.Spec.NodeName != "" {
			c.prefetchNodeGPUType(pod.Spec.NodeName)
		}
	}()

	c.mu.Lock()
	defer c.mu.Unlock()

	metaPod, flakyReAdd := c.addPodLocked(pod, c.reconcileModelClaimMetrics(nil, pod, modelClaims))
	if flakyReAdd {
		listeners = c.podLifecycleListenersLocked()
	}
	if ok {
		c.addPodAndModelMappingLocked(metaPod, modelName)
	}
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	for servedModel, binding := range modelClaims {
		c.modelClaims.set(podKey, servedModel, binding)
		if binding.Port > 0 {
			c.addPodAndModelMappingLocked(metaPod, servedModel)
		}
	}

	// Restore the adapter edges that cached ModelAdapters list for this pod. A pod
	// recreated under the same name can be routed to for an adapter before the
	// controller reloads the adapter there; that is accepted, because dropping
	// the edge instead could lose the mapping until the next ModelAdapter status
	// change, which may never come.
	c.linkModelAdaptersLocked(metaPod)

	klog.V(4).Infof("POD CREATED: %s/%s", pod.Namespace, pod.Name)
	c.debugInfo()

	// Notify KV event manager
	if c.kvEventManager != nil {
		c.kvEventManager.OnPodAdd(pod)
	}
}

func hasSamePodMetricIdentity(oldPod, newPod *v1.Pod) bool {
	oldModelName, oldOk := getModelNameFromPod(oldPod)
	newModelName, newOk := getModelNameFromPod(newPod)
	return oldPod.Namespace == newPod.Namespace && oldPod.Name == newPod.Name && oldPod.UID == newPod.UID &&
		oldModelName == newModelName && oldOk == newOk && isWorkerPod(oldPod) == isWorkerPod(newPod)
}

func (c *Store) updatePod(oldObj interface{}, newObj interface{}) {
	oldPod := oldObj.(*v1.Pod)
	newPod := newObj.(*v1.Pod)

	// calculate early to avoid unnecessary lock
	oldIsWorker := isWorkerPod(oldPod)
	newIsWorker := isWorkerPod(newPod)
	if oldIsWorker && newIsWorker {
		klog.InfoS("ignore worker pod update:", "old pod", oldPod.Name, "new pod", newPod.Name)
		return
	}

	_, oldOk := getModelNameFromPod(oldPod)
	_, existed := c.metaPods.Load(utils.GeneratePodKey(oldPod.Namespace, oldPod.Name)) // Make sure nothing left.
	newModelName, newOk := getModelNameFromPod(newPod)
	newModelClaims := c.modelClaimBindingsFromPod(newPod)
	newHasModelInfo := newOk || len(newModelClaims) > 0
	sameMetricIdentity := hasSamePodMetricIdentity(oldPod, newPod)

	if !oldOk && !existed && !newHasModelInfo {
		return // No model information to track in either old or new pod
	}

	// See the matching defer in addPod: it runs after the Unlock below, on every
	// return path, so listeners never run under c.mu.
	var listeners []PodLifecycleListener
	defer func() {
		for _, l := range listeners {
			l.OnPodFlakyReAdd(newPod)
		}
		if newHasModelInfo && !newIsWorker && newPod.Spec.NodeName != "" {
			c.prefetchNodeGPUType(newPod.Spec.NodeName)
		}
	}()

	c.mu.Lock()
	defer c.mu.Unlock()

	// TODO: No in place update is handled here

	// Remove old mappings if present. Adapter edges are not inherited from the old
	// pod: the ModelAdapter informer does not re-add them, because it fires only
	// when a ModelAdapter changes, so they are rebuilt below from the cached
	// ModelAdapters that list the pod (see linkModelAdaptersLocked). As in addPod,
	// a pod recreated under the same name can be routed to for an adapter before
	// the controller reloads the adapter there; that is accepted, because the
	// previous behavior could lose the mapping permanently.
	// A model that loses its only pod stays in the cache until the new mappings are
	// added below, so a status update of that pod does not reset the model's
	// pending count and output predictor. An adapter served only by this pod is
	// kept the same way while its edge is restored.
	var emptiedModels []string
	defer func() {
		for _, modelName := range emptiedModels {
			c.dropModelIfEmptyLocked(modelName)
		}
	}()
	var oldMetaPod *Pod
	if oldOk || existed {
		oldMetaPod = c.deletePodLocked(oldPod.Name, oldPod.Namespace)
		if !sameMetricIdentity {
			c.deletePodGaugeMetrics(oldMetaPod)
		}
		if oldMetaPod != nil {
			for _, modelName := range oldMetaPod.Models.Array() {
				if c.removePodModelMappingLocked(oldMetaPod.Name, oldMetaPod.Namespace, modelName, 1) {
					emptiedModels = append(emptiedModels, modelName)
				}
			}
		}
		c.modelClaims.clearPod(utils.GeneratePodKey(oldPod.Namespace, oldPod.Name))
	}

	// ignore worker pods
	oldNodeType := oldPod.Labels[nodeType]
	newNodeType := newPod.Labels[nodeType]
	if oldNodeType == nodeWorker || newNodeType == nodeWorker {
		c.reconcileModelClaimMetrics(oldMetaPod, nil, nil)
		c.clearPodMetricsBackoff(oldPod.Namespace, oldPod.Name)
		c.clearPodMetricsScheduling(oldPod.Namespace, oldPod.Name)
		klog.InfoS("ignored ray worker pod", "old pod", oldPod.Name, "new pod", newPod.Name)
		return
	}

	// Add new mappings if present
	if newHasModelInfo && !newIsWorker {
		metaPod, flakyReAdd := c.addPodLocked(newPod, c.reconcileModelClaimMetrics(oldMetaPod, newPod, newModelClaims))
		if oldMetaPod != nil && sameMetricIdentity {
			copyPodMetricInventory(oldMetaPod, metaPod)
		}
		if flakyReAdd {
			listeners = c.podLifecycleListenersLocked()
		}
		if newOk {
			c.addPodAndModelMappingLocked(metaPod, newModelName)
		}
		newPodKey := utils.GeneratePodKey(newPod.Namespace, newPod.Name)
		for servedModel, binding := range newModelClaims {
			c.modelClaims.set(newPodKey, servedModel, binding)
			if binding.Port > 0 {
				c.addPodAndModelMappingLocked(metaPod, servedModel)
			}
		}
		c.linkModelAdaptersLocked(metaPod)
	} else {
		c.reconcileModelClaimMetrics(oldMetaPod, nil, nil)
		c.clearPodMetricsBackoff(oldPod.Namespace, oldPod.Name)
		c.clearPodMetricsScheduling(oldPod.Namespace, oldPod.Name)
	}

	klog.V(4).Infof("POD UPDATED: %s/%s %s", newPod.Namespace, newPod.Name, newPod.Status.Phase)
	c.debugInfo()

	// Notify KV event manager
	if c.kvEventManager != nil {
		c.kvEventManager.OnPodUpdate(oldPod, newPod)
	}
}

func (c *Store) deletePod(obj interface{}) {
	var namespace, name string
	var hasModelInfo bool
	var pod *v1.Pod
	switch obj := obj.(type) {
	case *v1.Pod:
		pod = obj
		namespace, name = obj.Namespace, obj.Name
		_, hasModelInfo = getModelNameFromPod(obj)
		hasModelInfo = hasModelInfo || len(c.modelClaimBindingsFromPod(obj)) > 0
	case cache.DeletedFinalStateUnknown:
		if p, ok := obj.Obj.(*v1.Pod); ok {
			pod = p
			namespace, name = p.Namespace, p.Name
			_, hasModelInfo = getModelNameFromPod(p)
			hasModelInfo = hasModelInfo || len(c.modelClaimBindingsFromPod(p)) > 0
			break
		}

		// We can usually ignore cases where the object contained in the tombstone isn't a *v1.Pod. However,
		// since the following logic in this function still works fine with just the namespace and name,
		// let's try parsing the tombstone.Key here for added robustness.
		var err error
		namespace, name, err = cache.SplitMetaNamespaceKey(obj.Key)
		if err != nil {
			klog.ErrorS(err, "couldn't get pod's namespace and name from tombstone", "key", obj.Key)
			return
		}
	}
	_, existed := c.metaPods.Load(utils.GeneratePodKey(namespace, name))
	if !hasModelInfo && !existed {
		return
	}

	// Notify KV event manager first (before lock)
	if c.kvEventManager != nil && pod != nil {
		c.kvEventManager.OnPodDelete(pod)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// delete base model and associated lora models on this pod
	metaPod := c.deletePodLocked(name, namespace)
	c.deletePodGaugeMetrics(metaPod)
	c.reconcileModelClaimMetrics(metaPod, nil, nil)
	if metaPod != nil {
		for _, modelName := range metaPod.Models.Array() {
			c.deletePodAndModelMappingLocked(name, namespace, modelName, 1)
		}
	}
	c.modelClaims.clearPod(utils.GeneratePodKey(namespace, name))

	c.clearPodMetricsBackoff(namespace, name)
	c.clearPodMetricsScheduling(namespace, name)
	rateCalculator.PurgeEntriesForPod(namespace, name)

	klog.V(4).Infof("POD DELETED: %s/%s", namespace, name)
	c.debugInfo()
}

func (c *Store) addModelAdapter(obj interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	model := obj.(*modelv1alpha1.ModelAdapter)
	key := utils.GeneratePodKey(model.Namespace, model.Name)
	recorded, hasRecord := c.modelAdapters[key]
	emptied := false
	if hasRecord && recorded.UID == model.UID {
		// An Add for an already-recorded adapter is the post-sync re-emit of a List()
		// snapshot that may be older than the recorded Update, so apply the recorded
		// state. The re-emit can still replay an adapter deleted after its List()
		// snapshot; fixing that needs a discovery change and is out of scope.
		model = recorded
	} else {
		// A new UID is a recreated adapter, which replaces the record.
		if hasRecord {
			emptied = c.unlinkAdapterLocked(recorded, recorded.Status.Instances)
		}
		c.setModelAdapterRecordLocked(key, model)
	}
	for _, pod := range model.Status.Instances {
		c.addPodAndModelMappingLockedByName(pod, model.Namespace, model.Name)
	}
	if emptied {
		c.dropModelIfEmptyLocked(model.Name)
	}
	c.setModelBaseModelLocked(model)

	klog.V(4).Infof("MODELADAPTER CREATED: %s/%s", model.Namespace, model.Name)
	c.debugInfo()
}

func (c *Store) updateModelAdapter(oldObj interface{}, newObj interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	oldModel := oldObj.(*modelv1alpha1.ModelAdapter)
	newModel := newObj.(*modelv1alpha1.ModelAdapter)
	key := utils.GeneratePodKey(newModel.Namespace, newModel.Name)
	// Unlink the recorded state rather than oldObj, which a dropped event may have
	// left outdated.
	prev := c.modelAdapters[key]
	if prev == nil {
		prev = oldModel
	}
	c.setModelAdapterRecordLocked(key, newModel)
	// Keep the model while its instances are swapped, so an update that leaves the
	// instance list unchanged does not reset the model's pending count and predictor.
	emptied := c.unlinkAdapterLocked(prev, prev.Status.Instances)

	for _, pod := range newModel.Status.Instances {
		c.addPodAndModelMappingLockedByName(pod, newModel.Namespace, newModel.Name)
	}
	if emptied {
		c.dropModelIfEmptyLocked(prev.Name)
	}
	c.setModelBaseModelLocked(newModel)

	c.debugInfo()
}

// setModelBaseModelLocked records the adapter → base-model mapping on the cache
// entry. Caller must hold c.mu. Prefers spec.baseModel; falls back to the host
// pod's model.aibrix.ai/name label when spec is empty.
func (c *Store) setModelBaseModelLocked(model *modelv1alpha1.ModelAdapter) {
	meta, ok := c.metaModels.Load(model.Name)
	if !ok {
		return
	}
	base := ""
	if model.Spec.BaseModel != nil {
		base = strings.TrimSpace(*model.Spec.BaseModel)
	}
	if base == "" {
		for _, podName := range model.Status.Instances {
			metaPod, ok := c.metaPods.Load(utils.GeneratePodKey(model.Namespace, podName))
			if !ok || metaPod.Pod == nil || metaPod.Labels == nil {
				continue
			}
			if v := strings.TrimSpace(metaPod.Labels[constants.ModelLabelName]); v != "" {
				base = v
				break
			}
		}
	}
	meta.BaseModel = base
}

func (c *Store) deleteModelAdapter(obj interface{}) {
	var key string
	model, ok := obj.(*modelv1alpha1.ModelAdapter)
	if ok {
		key = utils.GeneratePodKey(model.Namespace, model.Name)
	} else {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		// The tombstone key is namespace/name, the same key as the record.
		key = tombstone.Key
		model, _ = tombstone.Obj.(*modelv1alpha1.ModelAdapter)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Unlink the union of the recorded and the observed instances, so an edge
	// survives neither a dropped event nor an outdated delete object. A key-only
	// tombstone has no object, so the record alone names the adapter.
	recorded := c.modelAdapters[key]
	owner := recorded
	if owner == nil {
		owner = model
	}
	c.setModelAdapterRecordLocked(key, nil)
	if owner == nil {
		return
	}
	var instances []string
	for _, m := range []*modelv1alpha1.ModelAdapter{recorded, model} {
		if m != nil {
			instances = append(instances, m.Status.Instances...)
		}
	}
	slices.Sort(instances)
	instances = slices.Compact(instances)
	if c.unlinkAdapterLocked(owner, instances) {
		c.dropModelIfEmptyLocked(owner.Name)
	}

	c.debugInfo()
}

// setModelAdapterRecordLocked replaces the record of the ModelAdapter at key with a
// deep copy of model, or deletes the record when model is nil. It is the only
// writer of modelAdapters and podAdapters. The old record's pods are unlinked from
// podAdapters first, and inner sets that become empty are removed, so podAdapters
// stays the inverse of the recorded status.instances with no empty sets. Duplicate
// instance names are tolerated. Caller must hold c.mu.
func (c *Store) setModelAdapterRecordLocked(key string, model *modelv1alpha1.ModelAdapter) {
	if old, ok := c.modelAdapters[key]; ok {
		for _, instance := range old.Status.Instances {
			podKey := utils.GeneratePodKey(old.Namespace, instance)
			delete(c.podAdapters[podKey], key)
			if len(c.podAdapters[podKey]) == 0 {
				delete(c.podAdapters, podKey)
			}
		}
	}
	if model == nil {
		delete(c.modelAdapters, key)
		return
	}
	if c.modelAdapters == nil {
		c.modelAdapters = make(map[string]*modelv1alpha1.ModelAdapter)
	}
	if c.podAdapters == nil {
		c.podAdapters = make(map[string]map[string]struct{})
	}
	record := model.DeepCopy()
	c.modelAdapters[key] = record
	for _, instance := range record.Status.Instances {
		podKey := utils.GeneratePodKey(record.Namespace, instance)
		adapters := c.podAdapters[podKey]
		if adapters == nil {
			adapters = make(map[string]struct{})
			c.podAdapters[podKey] = adapters
		}
		adapters[key] = struct{}{}
	}
}

// unlinkAdapterLocked removes the edge from each of instances to the adapter model,
// and reports whether the model is left with no pod. An emptied model stays cached,
// so the caller drops it with dropModelIfEmptyLocked once it knows no pod is
// re-added. Caller must hold c.mu.
func (c *Store) unlinkAdapterLocked(model *modelv1alpha1.ModelAdapter, instances []string) (emptied bool) {
	for _, pod := range instances {
		// the namespace of the pod is same as the namespace of model
		if c.removePodModelMappingLocked(pod, model.Namespace, model.Name, 0) {
			emptied = true
		}
	}
	return emptied
}

// linkModelAdaptersLocked links metaPod to each recorded ModelAdapter that lists
// it in status.instances, the same rule the adapter event path applies. The cost
// is O(adapters listing the pod) through podAdapters. Caller must hold c.mu.
func (c *Store) linkModelAdaptersLocked(metaPod *Pod) {
	for adapterKey := range c.podAdapters[utils.GeneratePodKey(metaPod.Namespace, metaPod.Name)] {
		model := c.modelAdapters[adapterKey]
		c.addPodAndModelMappingLocked(metaPod, model.Name)
		c.setModelBaseModelLocked(model)
	}
}

// addPodLocked adds/resumes pod into the cache. flakyReAdd reports whether this was
// a genuine flaky re-add (see flakyReAddMinObservedGap) worth notifying
// PodLifecycleListeners about; callers fire that notification themselves, after
// releasing c.mu -- see addPod/updatePod.
func (c *Store) addPodLocked(pod *v1.Pod, claimMetrics map[string]*modelClaimMetricsTarget) (metaPod *Pod, flakyReAdd bool) {
	key := utils.GeneratePodKey(pod.Namespace, pod.Name)
	if c.bufferPod == nil {
		c.bufferPod = &Pod{
			Pod:    pod,
			Models: utils.NewRegistry[string](),
		}
	} else {
		c.bufferPod.Pod = pod
	}

	c.bufferPod.claimMetrics = claimMetrics
	c.bufferPod.servingConfig = PodServingConfig(pod, PodEngineType(pod, ""))
	c.bufferPod.specGPUType = utils.PodGPUTypeFromSpec(pod)

	// A pod key that was deleted moments ago (a transient health-check flap on a
	// busy pod, or the delete+re-add updatePod does for every in-place K8s pod
	// update -- see deletePodLocked) gets its realtime counters resumed here
	// instead of restarting at zero. Without this, a pod that never actually
	// stopped serving would briefly look empty to least-request/load-balance
	// scoring right as it reappears, and get piled on with new requests on top
	// of whatever it was already running.
	//
	// Gated on the reappearing pod's IP matching the deleted one's: the same
	// name can legitimately be recreated as a genuinely different backend (e.g.
	// a StatefulSet pod restarted with a fresh process on a new IP), which must
	// start at zero rather than inherit a stale, unrelated count -- see
	// TestDoneRequestCountAfterSameNamePodRecreationDoesNotDecrementNewPod.
	//
	// podStatsLockFor(key) is held across the snapshot-resume-and-publish sequence
	// below so it can't interleave with a concurrent addPodStats/donePodStats for the
	// same key (which take the same lock around resolving and mutating the counters
	// this resumes) -- see podStatsLockFor's doc comment in cache_trace.go.
	mu := c.podStatsLockFor(key)
	mu.Lock()
	defer mu.Unlock()

	resumed := false
	if snap, ok := c.recentlyDeletedPods.LoadAndDelete(key); ok {
		gap := time.Since(snap.deletedAt)
		if gap < recentlyDeletedPodGracePeriod &&
			snap.podIP != "" && snap.podIP == pod.Status.PodIP {
			c.bufferPod.runningRequests = atomic.LoadInt32(&snap.runningRequests)
			c.bufferPod.completedRequests = atomic.LoadInt64(&snap.completedRequests)
			c.bufferPod.completedOutputTokens = atomic.LoadInt64(&snap.completedOutputTokens)
			c.bufferPod.completedOutputBusyNanos = atomic.LoadInt64(&snap.completedOutputBusyNanos)
			c.bufferPod.completedOutputRequests = atomic.LoadInt64(&snap.completedOutputRequests)
			c.bufferPod.pendingLoadUtilization.Store(snap.pendingLoadUtilization.Load())
			c.bufferPod.statsGeneration = snap.statsGeneration
			// A same-IP resume means the pod never stopped serving, so its ramp clock
			// (see readySince in pod.go) continues too.
			c.bufferPod.readySince.Store(snap.readySince.Load())
			resumed = true
			flakyReAdd = gap >= flakyReAddMinObservedGap
		}
	}
	if !resumed {
		c.bufferPod.statsGeneration = c.nextStatsGeneration.Add(1)
		c.bufferPod.readySince.Store(0)
	}
	// readySince starts when the pod is first seen routable, not when it is added: every update
	// (Pending -> Ready included) is a same-IP delete + re-add that resumes the snapshot above, so
	// stamping at add would let a pod that sat Pending longer than the ramp window arrive with the
	// ramp already spent. A not-yet-routable pod keeps 0 (routing never sees it); the stamp is kept
	// from then on, including across NotReady flaps on the same IP.
	if c.bufferPod.readySince.Load() == 0 && utils.FilterReadyPod(pod) {
		c.bufferPod.readySince.Store(time.Now().UnixNano())
	}
	// Running max for LatestPodReadySince. A resumed or not-yet-routable pod carries an old value
	// or 0, which storeIfGreater ignores. Safe before the LoadOrStore race below resolves.
	storeIfGreater(&c.lastPodReadySince, c.bufferPod.readySince.Load())

	metaPod, loaded := c.metaPods.LoadOrStore(key, c.bufferPod)
	if !loaded {
		c.bufferPod = nil
		metaPod.gatewayMetricLabelValues()
	} else {
		// An entry already existed, so this buffer wasn't consumed and will
		// be reused for an unrelated pod on some future call -- clear any
		// counters just seeded onto it so they don't leak into that pod.
		// lastPodReadySince is not rolled back: it reflects a genuine add attempt either way.
		c.bufferPod.claimMetrics = nil
		c.bufferPod.runningRequests = 0
		c.bufferPod.completedRequests = 0
		c.bufferPod.completedOutputTokens = 0
		c.bufferPod.completedOutputBusyNanos = 0
		c.bufferPod.completedOutputRequests = 0
		c.bufferPod.pendingLoadUtilization.Store(0)
		c.bufferPod.statsGeneration = 0
		c.bufferPod.readySince.Store(0)
	}
	return metaPod, flakyReAdd
}

// storeIfGreater raises *addr to val if val is larger. A plain Store could let an earlier
// timestamp overwrite a later one when addPodLocked calls for different pod keys race (each is
// serialized only by its own lock stripe). Maintains lastPodReadySince as a running max.
func storeIfGreater(addr *atomic.Int64, val int64) {
	for {
		cur := addr.Load()
		if val <= cur {
			return
		}
		if addr.CompareAndSwap(cur, val) {
			return
		}
	}
}

func (c *Store) addPodAndModelMappingLockedByName(podName, namespace, modelName string) {
	pod, ok := c.metaPods.Load(utils.GeneratePodKey(namespace, podName))
	if !ok {
		klog.Errorf("pod %s does not exist in internal-cache", podName)
		return
	}

	c.addPodAndModelMappingLocked(pod, modelName)
}

func (c *Store) addPodAndModelMappingLocked(metaPod *Pod, modelName string) {
	if c.bufferModel == nil {
		c.bufferModel = &Model{
			Pods:            utils.NewRegistryWithArrayProvider(func(arr []*v1.Pod) *utils.PodArray { return &utils.PodArray{Pods: arr} }),
			OutputPredictor: NewSimpleOutputPredictor(maxInputTokens, maxOutputTokens, movingWindow),
		}
	}
	metaModel, loaded := c.metaModels.LoadOrStore(modelName, c.bufferModel)
	if !loaded {
		c.bufferModel = nil
		if c.modelRouterProvider != nil {
			var err error
			metaModel.QueueRouter, err = c.modelRouterProvider(modelName)
			if err != nil {
				klog.Errorf("failed to initialize model-based queue router: %v", err)
			}
		}
		klog.V(4).Infof("MODEL(ADAPTER) CREATED: %s", modelName)
	}

	metaPod.Models.Store(modelName, modelName)
	podKey := utils.GeneratePodKey(metaPod.Namespace, metaPod.Name)
	metaModel.Pods.Store(podKey, metaPod.Pod)

	klog.V(4).InfoS("Pod added to model", "model", modelName, "pod", podKey, "pods", metaModel.Pods.Len())
}

// deletedPodSnapshot preserves a deleted pod's realtime request-tracking
// counters so a fast re-add of the same key (see addPodLocked) can resume
// from where they left off instead of restarting at zero.
//
// It is stored and shared by pointer (not by value): a request that started
// before the delete can still complete while the pod key is absent from
// metaPods entirely -- mid-flap, before any re-add happens (see
// donePodStats). Its counters must be mutable in place, atomically, so that
// completion is reflected in whatever a later re-add resumes from, rather
// than being silently lost.
type deletedPodSnapshot struct {
	pod                    *Pod   // Orphaned cache pod; same statsGeneration. addPodStats mid-gap stores this as podStats.pod so donePodStats can resolve back to this snapshot.
	podIP                  string // Guards against reuse across a genuine pod recreation; see addPodLocked.
	statsGeneration        int64  // Copied from pod at delete; resume copies it onto the new *Pod, fresh add does not.
	runningRequests        int32  // atomic
	completedRequests      int64  // atomic
	completedOutputTokens  int64  // atomic
	pendingLoadUtilization atomic_ext.Float64
	readySince             atomic.Int64 // see Pod.readySince
	deletedAt              time.Time

	completedOutputBusyNanos int64 // atomic; see Pod.completedOutputBusyNanos
	completedOutputRequests  int64 // atomic; see Pod.completedOutputRequests
}

// recentlyDeletedPodGracePeriod bounds how long a deletedPodSnapshot survives
// waiting for a matching re-add before it's dropped as a genuine deletion.
const recentlyDeletedPodGracePeriod = 60 * time.Second

// flakyReAddMinObservedGap is the minimum time a pod key must have actually been
// absent from metaPods before its reappearance is treated as a genuine flaky
// re-add worth notifying PodLifecycleListeners about (see addPodLocked). The pod
// informer's UpdateFunc handler (updatePod) performs its own delete-then-add pair
// for every in-place K8s pod update -- creating and consuming a deletedPodSnapshot
// within a single synchronous call, microseconds apart -- so without this floor
// every routine status update on a live, healthy pod would be misreported as a
// flap. A genuine flap (e.g. a watch gap or a service-discovery blip) necessarily
// spans a separate informer callback invocation, comfortably above this threshold.
const flakyReAddMinObservedGap = 250 * time.Millisecond

// podLifecycleListenersLocked returns a copy of the registered listeners. Caller
// must hold c.mu: RegisterPodLifecycleListener appends under it, and the copy is
// iterated after the lock is released, where reading the slice directly would
// race with a concurrent registration.
func (c *Store) podLifecycleListenersLocked() []PodLifecycleListener {
	return append([]PodLifecycleListener(nil), c.podLifecycleListeners...)
}

func (c *Store) deletePodLocked(podName, podNamespace string) *Pod {
	key := utils.GeneratePodKey(podNamespace, podName)

	// See the matching lock in addPodLocked and podStatsLockFor's doc comment
	// (cache_trace.go): held across the snapshot-take-and-publish sequence below so
	// it can't interleave with a concurrent addPodStats/donePodStats for this key.
	mu := c.podStatsLockFor(key)
	mu.Lock()
	defer mu.Unlock()

	metaPod, ok := c.metaPods.LoadAndDelete(key)
	if ok {
		snap := &deletedPodSnapshot{
			pod:               metaPod,
			podIP:             metaPod.Status.PodIP,
			statsGeneration:   metaPod.statsGeneration,
			runningRequests:   atomic.LoadInt32(&metaPod.runningRequests),
			completedRequests: atomic.LoadInt64(&metaPod.completedRequests),
			deletedAt:         time.Now(),
		}
		snap.completedOutputTokens = atomic.LoadInt64(&metaPod.completedOutputTokens)
		snap.completedOutputBusyNanos = atomic.LoadInt64(&metaPod.completedOutputBusyNanos)
		snap.completedOutputRequests = atomic.LoadInt64(&metaPod.completedOutputRequests)
		snap.pendingLoadUtilization.Store(metaPod.pendingLoadUtilization.Load())
		snap.readySince.Store(metaPod.readySince.Load())
		c.recentlyDeletedPods.Store(key, snap)
		c.pruneExpiredDeletedPodSnapshotsLocked()
	}
	return metaPod
}

// pruneExpiredDeletedPodSnapshotsLocked drops snapshots whose grace period has
// elapsed. Run from deletePodLocked (rather than a dedicated ticker) so pods
// that never come back don't leak an entry here forever, while staying
// bounded by delete frequency instead of needing its own background goroutine.
func (c *Store) pruneExpiredDeletedPodSnapshotsLocked() {
	now := time.Now()
	c.recentlyDeletedPods.Range(func(key string, snap *deletedPodSnapshot) bool {
		if now.Sub(snap.deletedAt) >= recentlyDeletedPodGracePeriod {
			c.recentlyDeletedPods.Delete(key)
		}
		return true
	})
}

// deletePodAndModelMapping delete mappings between pods and model by specified names.
// If ignoreMapping > 0, podToModel mapping will be ignored.
// If ignoreMapping < 0, modelToPod mapping will be ignored
func (c *Store) deletePodAndModelMappingLocked(podName, namespace, modelName string, ignoreMapping int) {
	if c.removePodModelMappingLocked(podName, namespace, modelName, ignoreMapping) {
		c.dropModelIfEmptyLocked(modelName)
	}
}

// removePodModelMappingLocked removes the mappings like deletePodAndModelMappingLocked
// but leaves a model that lost its last pod in the cache. It reports whether the
// model is now empty, so a caller that re-adds pods right away can drop the model
// afterwards only if nothing came back (see updatePod and updateModelAdapter).
func (c *Store) removePodModelMappingLocked(podName, namespace, modelName string, ignoreMapping int) (modelEmptied bool) {
	podKey := utils.GeneratePodKey(namespace, podName)
	if ignoreMapping <= 0 {
		if metaPod, ok := c.metaPods.Load(podKey); ok {
			metaPod.Models.Delete(modelName)
			// PodToModelMapping entry should only be deleted during pod deleting.
		}
	}

	if ignoreMapping >= 0 {
		if meta, ok := c.metaModels.Load(modelName); ok {
			meta.Pods.Delete(podKey)
			klog.V(4).InfoS("Pod removed from model", "model", modelName, "pod", podKey, "pods", meta.Pods.Len())
			return meta.Pods.Len() == 0
		}
	}
	return false
}

// dropModelIfEmptyLocked deletes the model when no pod serves it.
func (c *Store) dropModelIfEmptyLocked(modelName string) {
	if meta, ok := c.metaModels.Load(modelName); ok && meta.Pods.Len() == 0 {
		c.metaModels.Delete(modelName)
		klog.V(4).Infof("MODEL(ADAPTER) DELETED: %s", modelName)
	}
}

// resyncModelAdapters processes all ModelAdapters from the informer store to ensure
// all pod mappings are correctly established after cache initialization.
// It retries missing pod mappings in batches so startup delay is bounded by
// maxRetries * retryInterval regardless of the number of adapters.
func (c *Store) resyncModelAdapters(store cache.Store, stopCh <-chan struct{}) {
	klog.Info("Resyncing ModelAdapters to ensure pod mappings are correct")

	adapters := make([]*modelv1alpha1.ModelAdapter, 0)
	for _, obj := range store.List() {
		if modelAdapter, ok := obj.(*modelv1alpha1.ModelAdapter); ok {
			adapters = append(adapters, modelAdapter)
		}
	}

	lastMissing := make(map[string][]string)
	for i := 0; i < modelAdapterResyncMaxRetries; i++ {
		klog.V(4).Infof("resyncModelAdapters retry attempt %d/%d", i+1, modelAdapterResyncMaxRetries)

		incompleteModels := 0
		lastMissing = make(map[string][]string)
		for _, modelAdapter := range adapters {
			missingPods := []string{}

			c.mu.Lock()
			for _, podName := range modelAdapter.Status.Instances {
				podKey := utils.GeneratePodKey(modelAdapter.Namespace, podName)
				if metaPod, exists := c.metaPods.Load(podKey); exists {
					c.addPodAndModelMappingLocked(metaPod, modelAdapter.Name)
					klog.V(4).Infof("Resynced pod mapping for adapter %s, pod %s/%s",
						modelAdapter.Name, modelAdapter.Namespace, podName)
				} else {
					missingPods = append(missingPods, podName)
					klog.V(4).Infof("Pod %s/%s not found in cache for ModelAdapter %s during resync (attempt %d/%d)",
						modelAdapter.Namespace, podName, modelAdapter.Name, i+1, modelAdapterResyncMaxRetries)
				}
			}
			c.mu.Unlock()

			if len(missingPods) > 0 {
				incompleteModels++
				lastMissing[modelAdapter.Name] = missingPods
			}
		}

		if incompleteModels == 0 {
			break
		}

		if i == modelAdapterResyncMaxRetries-1 {
			break
		}

		if !waitForModelAdapterResyncRetry(stopCh, modelAdapterResyncRetryInterval) {
			klog.Warning("ModelAdapter resync interrupted by stop signal")
			return
		}
	}

	totalModels := len(adapters)
	completeModels := totalModels - len(lastMissing)
	for _, modelAdapter := range adapters {
		if missingPods, exists := lastMissing[modelAdapter.Name]; exists {
			klog.Errorf("Failed to find all pods for ModelAdapter %s after %d retries", modelAdapter.Name, modelAdapterResyncMaxRetries)
			klog.Errorf("Missing pods for ModelAdapter %s: %v", modelAdapter.Name, missingPods)
		} else {
			klog.V(4).Infof("ModelAdapter %s has all pod mappings established", modelAdapter.Name)
		}
	}
	klog.Infof("ModelAdapter mapping resync completed: %d total, %d complete, %d incomplete",
		totalModels, completeModels, len(lastMissing))
	klog.Info("ModelAdapter resync completed")
}

func waitForModelAdapterResyncRetry(stopCh <-chan struct{}, interval time.Duration) bool {
	if stopCh == nil {
		time.Sleep(interval)
		return true
	}

	timer := time.NewTimer(interval)
	defer timer.Stop()

	select {
	case <-stopCh:
		return false
	case <-timer.C:
		return true
	}
}

func isWorkerPod(pod *v1.Pod) bool {
	nodeTyp, ok := pod.Labels[nodeType]
	if ok && nodeTyp == nodeWorker {
		klog.V(4).InfoS("ignored ray worker pod", "name", pod.Name)
		return true
	}

	pgIndex, ok := pod.Labels[podGroupIndex]
	if ok {
		pgIndexNumber, err := strconv.Atoi(pgIndex)
		if err != nil {
			klog.V(4).InfoS("ignored pod:", "name", pod.Name, "err", err)
		}
		if pgIndexNumber > 0 {
			klog.V(4).InfoS("ignored pod: podGroupIndex > 0", "name", pod.Name, "index", pgIndex)
			return true
		}
	}
	return false
}
