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
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	atomic_ext "go.uber.org/atomic"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

type Pod struct {
	*v1.Pod
	Models       *utils.Registry[string]             // Model/adapter names that the pod is running
	Metrics      utils.SyncMap[string, MetricRecord] // Pod metrics (metric_name -> record)
	ModelMetrics utils.SyncMap[string, MetricRecord] // Pod-model metrics (model_name/metric_name -> record)

	// claimMetrics is immutable after publication. A non-nil map marks a warm Pod,
	// including when it has no active engines. Unchanged targets survive Pod updates.
	claimMetrics map[string]*modelClaimMetricsTarget

	// Shared gateway labels are immutable for this Pod object and rebuilt on update.
	gatewayMetricLabelsOnce sync.Once
	gatewayMetricLabels     []string

	// Serializes queue-pair reads with publication of a typed scrape.
	// Ordinary single-metric readers still access the sync maps directly.
	modelScrapeMu sync.Mutex

	// The last parsed scrape of this Pod object; an updated Pod starts without one.
	scrapeCache metrics.ScrapeCache

	// Telemetry metadata derived once from the Pod spec on add/update.
	baseEngine            string
	servingConfig         string
	specGPUType           string
	requestDeploymentMode string

	// Realtime statstistic
	runningRequests        int32 // Realtime running requests counter.
	completedRequests      int64 // Monotonically increasing count of finished requests (gateway-tracked).
	completedOutputTokens  int64 // Monotonically increasing count of output tokens of finished requests (gateway-tracked; 0 added when usage is unavailable).
	pendingLoadUtilization atomic_ext.Float64

	// runningRequestsVersion changes on each Redis write completion. Zero makes a
	// new or re-added pod eligible for a first check, even if a write returned
	// while the pod was absent from metaPods.
	runningRequestsVersion atomic.Int64

	// completedOutputBusyNanos is the monotonically increasing sum of the time, from addPodStats
	// to donePodStats, that finished requests with known output tokens spent on this pod. It covers
	// the same requests as completedOutputTokens' non-zero additions, so their ratio is a per-request
	// decode rate (see RealtimeOutputTokensPerRequestSecondEWMA).
	completedOutputBusyNanos int64
	// completedOutputRequests counts the finished requests behind the two counters above: those
	// with known output tokens. A rate window updates the estimate only if it holds at least
	// minOutputRateSamples of them (see updateRealtimeOutputTokensPerRequestSecondEWMA).
	completedOutputRequests int64

	// statsGeneration identifies this cache object's request-tracking counters.
	// Copied on a same-IP resume (see addPodLocked) so in-flight Add/Done can
	// follow the live object across a flap; incremented on a fresh add so a
	// stale completion cannot bleed into a new generation after grace expiry.
	statsGeneration int64

	// Log frenquency control
	lastTraceLogTimestamp int64

	// readySince is the UnixNano time this gateway first saw the pod routable
	// (utils.FilterReadyPod), not when it was added, so time spent Pending or NotReady doesn't
	// count against the ramp. 0 means never routable yet. It is kept across same-IP re-adds and
	// NotReady flaps (see addPodLocked) and restarts on a new IP. Read by
	// LeastRequestTopKRouter's ramp and by the load-balance capacity warm-up.
	readySince atomic.Int64
}

func (pod *Pod) CanLogPodTrace(level klog.Level) bool {
	// Skip log throttling for greater log level.
	if klog.V(level).Enabled() {
		return true
	}

	lastTs := atomic.LoadInt64(&pod.lastTraceLogTimestamp)
	ts := time.Now().UnixNano()
	if ts-lastTs < int64(traceLogInterval) {
		return false
	}

	// Ensure only one attempt pass.
	return atomic.CompareAndSwapInt64(&pod.lastTraceLogTimestamp, lastTs, ts)
}

const (
	// TelemetryUnattributedServingConfig is used when neither engine flags nor a
	// recognized workload owner name can be derived for a pod.
	TelemetryUnattributedServingConfig = "unattributed"
	// TelemetryUnknownLabel is the bounded fallback for unknown gpu_type or engine.
	TelemetryUnknownLabel = "unknown"
	// TelemetryDeploymentModeAggregated marks standard non-PD replicas.
	TelemetryDeploymentModeAggregated = "aggregated"
	// TelemetryDeploymentModeDisaggregated marks PD / E+PD replicas on request metrics.
	TelemetryDeploymentModeDisaggregated = "disaggregated"

	stormServiceNameLabel = "storm-service-name"

	nodeGPUTypeCacheTTL       = 30 * time.Minute
	nodeGPUTypeErrorBackoff   = 2 * time.Minute
	nodeGPUTypeFetchTimeout   = 5 * time.Second
	nodeGPUTypeMaxConcurrency = 4
)

// PodServingConfig resolves the bounded serving_config label for a pod:
// canonical allowlisted engine flags from container command/args ->
// Deployment/RayCluster workload name -> StormService name -> "unattributed".
func PodServingConfig(pod *v1.Pod, engine string) string {
	if pod == nil {
		return TelemetryUnattributedServingConfig
	}
	if cfg, ok := utils.ServingConfigFromPod(pod, engine); ok {
		return cfg
	}
	return podServingConfigFallback(pod)
}

func podServingConfigFallback(pod *v1.Pod) string {
	if pod == nil {
		return TelemetryUnattributedServingConfig
	}
	if cfg := utils.DeploymentNameFromPod(pod); cfg != "" {
		return cfg
	}
	if cfg := pod.Labels[stormServiceNameLabel]; cfg != "" {
		return cfg
	}
	return TelemetryUnattributedServingConfig
}

// PodGPUType resolves the bounded gpu_type label from a pod's own scheduling
// spec (NodeSelector / required NodeAffinity standard GPU keys), falling back
// to "unknown". Callers with a *Store should prefer (*Store).ResolvedPodGPUType
// to also resolve the scheduled Node's standard GPU product labels.
func PodGPUType(pod *v1.Pod) string {
	if gpu := utils.PodGPUTypeFromSpec(pod); gpu != "" {
		return gpu
	}
	return TelemetryUnknownLabel
}

func explicitPodEngine(pod *v1.Pod) string {
	if pod == nil {
		return ""
	}
	if engine := pod.Labels[constants.ModelLabelEngine]; engine != "" {
		return engine
	}
	if engine := pod.Annotations[constants.ModelLabelEngine]; engine != "" {
		return engine
	}
	return ""
}

// PodEngineType resolves the bounded engine label for a pod, preferring a
// caller-supplied resolved engine (e.g. from ModelClaim Spec.Engine or a
// confirmed /metrics exposition), then pod label/annotation
// model.aibrix.ai/engine, falling back to "unknown".
func PodEngineType(pod *v1.Pod, resolvedOverride string) string {
	if resolvedOverride != "" {
		return resolvedOverride
	}
	if engine := explicitPodEngine(pod); engine != "" {
		return engine
	}
	return TelemetryUnknownLabel
}

// PodReplicaDeploymentMode returns the replica-level deployment_mode label:
// "prefill", "decode", "encode", or "aggregated".
//
// Aggregated deployments match request-level telemetry on deployment_mode directly.
// Disaggregated PD/E+PD pools emit per-role replica counts here while request
// metrics emit "disaggregated" because a single request spans multiple roles; join
// disaggregated capacity on (model, serving_config, gpu_type, engine) by role or
// relabel prefill|decode|encode -> disaggregated.
func PodReplicaDeploymentMode(pod *v1.Pod) string {
	if role := pdRole(pod); role != "" {
		return role
	}
	return TelemetryDeploymentModeAggregated
}

// PodRequestDeploymentMode returns the request-level deployment_mode label:
// "disaggregated" for PD/E+PD pods, or "aggregated" otherwise.
// See PodReplicaDeploymentMode for the replica-level mapping.
func PodRequestDeploymentMode(pod *v1.Pod) string {
	if pdRole(pod) != "" {
		return TelemetryDeploymentModeDisaggregated
	}
	return TelemetryDeploymentModeAggregated
}

var _ PodTelemetryResolver = (*Store)(nil)

// loadMatchingMetaPod loads cached Pod metadata for pod, ignoring any
// replacement entry that reuses the same namespace/name with a different UID
// (for example, a StatefulSet pod recreated while a long stream is in flight).
func (c *Store) loadMatchingMetaPod(pod *v1.Pod, podKey string) *Pod {
	if c == nil || pod == nil {
		return nil
	}
	if podKey == "" {
		podKey = utils.GeneratePodKey(pod.Namespace, pod.Name)
	}
	metaPod, ok := c.metaPods.Load(podKey)
	if !ok || metaPod == nil {
		return nil
	}
	if pod.UID != "" && metaPod.Pod != nil && metaPod.UID != "" && metaPod.UID != pod.UID {
		return nil
	}
	return metaPod
}

func (c *Store) lookupClaimEngineConfig(pod *v1.Pod, target *modelClaimMetricsTarget) (claimEngine string, claimArgs map[string]string, watched bool) {
	if c == nil || pod == nil || target == nil || target.binding.Claim == "" {
		return "", nil, false
	}
	return c.modelClaims.claimEngineConfig(pod.Namespace + "/" + target.binding.Claim)
}

func resolvePodEngineFromMeta(pod *v1.Pod, metaPod *Pod, detectedEngine, claimEngine string, claimWatched bool) string {
	if detectedEngine != "" {
		return detectedEngine
	}
	if claimWatched && claimEngine != "" {
		return claimEngine
	}
	if metaPod != nil && metaPod.baseEngine != "" {
		return metaPod.baseEngine
	}
	return PodEngineType(pod, "")
}

func resolvePodServingConfigFromMeta(pod *v1.Pod, metaPod *Pod, engine, claimEngine string, claimArgs map[string]string, claimWatched bool) string {
	if claimWatched {
		effectiveEngine := engine
		if effectiveEngine == "" || effectiveEngine == TelemetryUnknownLabel {
			effectiveEngine = claimEngine
		}
		if cfg, ok := utils.ServingConfigFromArgsMap(claimArgs, effectiveEngine); ok {
			return cfg
		}
	}
	if metaPod != nil && metaPod.servingConfig != "" {
		baseEngine := metaPod.baseEngine
		if baseEngine == "" {
			baseEngine = PodEngineType(pod, "")
		}
		if engine == "" || engine == baseEngine {
			return metaPod.servingConfig
		}
	}
	return PodServingConfig(pod, engine)
}

// ResolvePodTelemetry resolves (engine, servingConfig, gpuType, deploymentMode)
// for (pod, modelName) in a single cache lookup using a precomputed podKey
// (from utils.GeneratePodKey), avoiding repeated key allocations and pod-label
// scans on the per-request completion hot path.
func (c *Store) ResolvePodTelemetry(pod *v1.Pod, podKey, modelName string) (engine, servingConfig, gpuType, deploymentMode string) {
	if pod == nil {
		return TelemetryUnknownLabel, TelemetryUnattributedServingConfig, TelemetryUnknownLabel, TelemetryDeploymentModeAggregated
	}
	if c == nil {
		engine = PodEngineType(pod, "")
		return engine, PodServingConfig(pod, engine), PodGPUType(pod), PodRequestDeploymentMode(pod)
	}
	metaPod := c.loadMatchingMetaPod(pod, podKey)
	engine, servingConfig = c.resolvePodEngineAndConfig(pod, metaPod, modelName)
	gpuType = c.resolvePodGPUType(pod, metaPod)
	if metaPod != nil && metaPod.requestDeploymentMode != "" {
		deploymentMode = metaPod.requestDeploymentMode
	} else {
		deploymentMode = PodRequestDeploymentMode(pod)
	}
	return engine, servingConfig, gpuType, deploymentMode
}

func (c *Store) resolvePodEngineAndConfig(pod *v1.Pod, metaPod *Pod, modelName string) (engine, servingConfig string) {
	var (
		target         *modelClaimMetricsTarget
		detectedEngine string
	)
	if metaPod != nil && modelName != "" {
		target = metaPod.claimMetrics[modelName]
		if target != nil {
			detectedEngine = target.detectedEngineType()
		}
	}
	claimEngine, claimArgs, claimWatched := c.lookupClaimEngineConfig(pod, target)
	engine = resolvePodEngineFromMeta(pod, metaPod, detectedEngine, claimEngine, claimWatched)
	servingConfig = resolvePodServingConfigFromMeta(pod, metaPod, engine, claimEngine, claimArgs, claimWatched)
	return engine, servingConfig
}

func (c *Store) resolvePodGPUType(pod *v1.Pod, metaPod *Pod) string {
	if c != nil && pod.Spec.NodeName != "" && c.nodeGPUTypes != nil {
		if gpu := c.nodeGPUTypes.Lookup(pod.Spec.NodeName); gpu != "" {
			return gpu
		}
	}
	if metaPod != nil {
		if metaPod.specGPUType != "" {
			return metaPod.specGPUType
		}
		return TelemetryUnknownLabel
	}
	return PodGPUType(pod)
}

// ResolvedPodEngine returns the resolved engine type for (pod, modelName):
//  1. For a ModelClaim binding: scrape-confirmed engine (only when /metrics
//     unambiguously exposed vllm: or sglang: families), else the watched
//     ModelClaim's Spec.Engine (taking precedence over any pod-level engine
//     label on mixed-engine warm pool pods).
//  2. Explicit pod label/annotation model.aibrix.ai/engine.
//  3. "unknown" (never the backward-compatibility "vllm" scrape hint default).
func (c *Store) ResolvedPodEngine(pod *v1.Pod, modelName string) string {
	if pod == nil {
		return TelemetryUnknownLabel
	}
	var (
		metaPod        *Pod
		detectedEngine string
		claimEngine    string
		claimWatched   bool
	)
	if modelName != "" {
		metaPod = c.loadMatchingMetaPod(pod, "")
		if metaPod != nil {
			if target := metaPod.claimMetrics[modelName]; target != nil {
				detectedEngine = target.detectedEngineType()
				if detectedEngine == "" {
					claimEngine, _, claimWatched = c.lookupClaimEngineConfig(pod, target)
				}
			}
		}
	}
	return resolvePodEngineFromMeta(pod, metaPod, detectedEngine, claimEngine, claimWatched)
}

// ResolvedPodServingConfig returns the bounded serving_config label for
// (pod, modelName, engine). For a ModelClaim pod whose bound claim is watched,
// it derives serving_config from the claim's spec.engineConfig.args; otherwise
// it uses the value precomputed on pod add/update (recomputing if the resolved
// engine changed to sglang) with the workload -> StormService -> unattributed
// fallback chain.
func (c *Store) ResolvedPodServingConfig(pod *v1.Pod, modelName, engine string) string {
	if pod == nil {
		return TelemetryUnattributedServingConfig
	}
	metaPod := c.loadMatchingMetaPod(pod, "")
	var target *modelClaimMetricsTarget
	if metaPod != nil && modelName != "" {
		target = metaPod.claimMetrics[modelName]
	}
	claimEngine, claimArgs, claimWatched := c.lookupClaimEngineConfig(pod, target)
	return resolvePodServingConfigFromMeta(pod, metaPod, engine, claimEngine, claimArgs, claimWatched)
}

// ResolvedPodGPUType resolves the bounded gpu_type label for pod:
// 1. Standard GPU label on pod.Spec.NodeName via lazy cached Nodes().Get (when enabled).
// 2. Standard GPU label in pod.Spec.NodeSelector / required NodeAffinity (cached on Pod).
// 3. "unknown".
func (c *Store) ResolvedPodGPUType(pod *v1.Pod) string {
	if pod == nil {
		return TelemetryUnknownLabel
	}
	return c.resolvePodGPUType(pod, c.loadMatchingMetaPod(pod, ""))
}

func (c *Store) prefetchNodeGPUType(nodeName string) {
	if c == nil || c.nodeGPUTypes == nil || nodeName == "" {
		return
	}
	c.nodeGPUTypes.Prefetch(nodeName)
}

type nodeGPUEntry struct {
	gpuType   string
	expiresAt time.Time
}

// nodeGPUTypeResolver lazily fetches and caches standard GPU SKU labels from
// Kubernetes Nodes hosting discovered model pods using least-privilege
// Nodes().Get(nodeName) — avoiding a cluster-wide Node watch over unrelated
// CPU nodes. On 403 Forbidden it logs once and disables further lookups so
// clusters without Node RBAC degrade cleanly to Pod spec / "unknown".
type nodeGPUTypeResolver struct {
	client   kubernetes.Interface
	stopCh   <-chan struct{}
	now      func() time.Time
	sem      chan struct{}
	disabled atomic.Bool

	mu       sync.RWMutex
	entries  map[string]nodeGPUEntry
	inFlight map[string]struct{}
}

func newNodeGPUTypeResolver(client kubernetes.Interface, stopCh <-chan struct{}) *nodeGPUTypeResolver {
	if client == nil {
		return nil
	}
	return &nodeGPUTypeResolver{
		client:   client,
		stopCh:   stopCh,
		now:      time.Now,
		sem:      make(chan struct{}, nodeGPUTypeMaxConcurrency),
		entries:  make(map[string]nodeGPUEntry),
		inFlight: make(map[string]struct{}),
	}
}

// Lookup returns the cached GPU type for nodeName if known and triggers an
// asynchronous refresh when uncached or expired. Never blocks on network I/O.
func (r *nodeGPUTypeResolver) Lookup(nodeName string) string {
	if r == nil || nodeName == "" {
		return ""
	}
	now := r.now()
	r.mu.RLock()
	entry, found := r.entries[nodeName]
	r.mu.RUnlock()

	if !found || !now.Before(entry.expiresAt) {
		r.Prefetch(nodeName)
	}
	return entry.gpuType
}

// Prefetch schedules a non-blocking Nodes().Get(nodeName) if the node is not
// freshly cached and no fetch is already in flight for it.
func (r *nodeGPUTypeResolver) Prefetch(nodeName string) {
	if r == nil || nodeName == "" || r.disabled.Load() {
		return
	}
	if r.stopCh != nil {
		select {
		case <-r.stopCh:
			return
		default:
		}
	}

	now := r.now()
	r.mu.Lock()
	if entry, found := r.entries[nodeName]; found && now.Before(entry.expiresAt) {
		r.mu.Unlock()
		return
	}
	if _, busy := r.inFlight[nodeName]; busy {
		r.mu.Unlock()
		return
	}
	r.inFlight[nodeName] = struct{}{}
	r.mu.Unlock()

	go r.fetch(nodeName)
}

func (r *nodeGPUTypeResolver) fetch(nodeName string) {
	defer func() {
		r.mu.Lock()
		delete(r.inFlight, nodeName)
		r.mu.Unlock()
	}()

	// Bound concurrent API calls without blocking shutdown.
	if r.stopCh != nil {
		select {
		case r.sem <- struct{}{}:
		case <-r.stopCh:
			return
		}
	} else {
		r.sem <- struct{}{}
	}
	defer func() { <-r.sem }()

	if r.disabled.Load() {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), nodeGPUTypeFetchTimeout)
	defer cancel()
	if r.stopCh != nil {
		go func() {
			select {
			case <-r.stopCh:
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	node, err := r.client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			if r.disabled.CompareAndSwap(false, true) {
				klog.InfoS("Disabling Node GPU SKU lookup: service account lacks nodes get permission; "+
					"falling back to Pod spec / unknown", "err", err)
			}
			return
		}
		klog.V(4).InfoS("Failed to fetch Node for GPU SKU lookup", "node", nodeName, "err", err)
		r.mu.Lock()
		prev := r.entries[nodeName]
		r.entries[nodeName] = nodeGPUEntry{
			gpuType:   prev.gpuType,
			expiresAt: r.now().Add(nodeGPUTypeErrorBackoff),
		}
		r.mu.Unlock()
		return
	}

	gpuType := utils.GPUTypeFromNode(node)
	r.mu.Lock()
	r.entries[nodeName] = nodeGPUEntry{
		gpuType:   gpuType,
		expiresAt: r.now().Add(nodeGPUTypeCacheTTL),
	}
	r.mu.Unlock()
}
