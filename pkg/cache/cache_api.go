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

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

// Cache is the root interface aggregating caching functionalities
type Cache interface {
	PodCache
	ModelCache
	MetricCache
	RequestTracker
	RequestTrackerRegistry
	ProfileCache
	types.OutputPredictorProvider
	types.RouterProvider
}

// PodCache defines operations for pod information caching
type PodCache interface {
	// GetPod retrieves a Pod object by name
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	// Returns:
	//   *v1.Pod: Found pod object
	//   error: Error information if operation fails
	GetPod(podName, podNamespace string) (*v1.Pod, error)

	// ListPodsByModel gets pods associated with a model
	// Parameters:
	//   modelName: Name of the model
	// Returns:
	//   map[string]*v1.Pod: Pod objects matching the criteria
	//   error: Error information if operation fails
	ListPodsByModel(modelName string) (types.PodList, error)
}

// ModelCache defines operations for model information caching
type ModelCache interface {
	// HasModel checks existence of a model
	// Parameters:
	//   modelName: Name of the model
	// Returns:
	//   bool: True if model exists, false otherwise
	HasModel(modelName string) bool

	// ListModels gets all model names
	// Returns:
	//   []string: List of model names
	ListModels() []string

	// ListModelsByPod gets models associated with a pod
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	// Returns:
	//   map[string]struct{}: Set of model names
	//   error: Error information if operation fails
	ListModelsByPod(podName, podNamespace string) ([]string, error)

	// ModelBaseModel returns the base-model name a LoRA adapter is attached to
	// (ModelAdapter spec.baseModel, or the host pod's model label as fallback).
	// Returns ("", false) for base models and for adapters with no known base.
	ModelBaseModel(modelName string) (string, bool)
}

// ReadyModelCache is an optional model-list extension. It returns model names
// with at least one Pod passing the gateway's Pod readiness predicate in one
// cache snapshot.
type ReadyModelCache interface {
	ListModelsWithReadyPods() []string
}

// VerifiedModelCache is an optional gateway extension. It obtains a bounded
// discovery proof before returning a model list when verification is enabled.
type VerifiedModelCache interface {
	ListModelsVerified(ctx context.Context, readyPods bool) ([]string, error)
}

// ModelConfigCache is an optional model extension. It returns the config that
// discovery supplied for a model as a whole, as the JSON the
// model.aibrix.ai/config pod annotation holds. Only the static provider
// supplies one today, from the config field of a local-mode endpoints file, so
// the gateway reads it ahead of pod annotations and falls back to them when
// found is false.
type ModelConfigCache interface {
	ModelConfig(modelName string) (config string, found bool)
}

// ModelClaimBindingProvider is an optional cache extension used by the
// gateway when a ModelClaim is known but intentionally non-routable. Dormant
// bindings stay separate from ModelCache so normal routing never sees port 0.
type ModelClaimBindingProvider interface {
	ModelClaimBinding(modelName string) (pod *v1.Pod, binding utils.ModelClaimBinding, found bool)
}

// ModelClaimStatusProvider is implemented by caches that watch ModelClaim
// objects themselves. It lets the gateway tell a model that is claimed but not
// placed yet, which no pod advertises, from one that no claim serves.
type ModelClaimStatusProvider interface {
	ModelClaimStatus(modelName string) (phase, reason string, found bool)
}

// ApproxRunningRequestsProvider is an optional Cache capability: a running-request count for
// every pod that is read from process memory only. Callers type-assert for it, like
// PodReadySinceProvider, and treat a failed assertion as "no estimate".
type ApproxRunningRequestsProvider interface {
	// GetPodsRunningRequestsApprox returns, keyed by utils.GeneratePodKey, this gateway's own
	// running count of each pod (exact) plus the other gateways' counts from the latest
	// gateway snapshot (refreshed every 100ms when Redis is configured). It never calls Redis,
	// so it can be read for every ready pod on each request. Each other gateway's count of a
	// pod is added only while that snapshot was last actually read within one second; a stale
	// one (a sync that keeps missing that key) is left out on its own, and a pod whose snapshots
	// are all stale (a stalled sync) gets this gateway's own count only. Without Redis it equals
	// GetPodsRunningRequests. Pods not in the cache are omitted.
	GetPodsRunningRequestsApprox(pods []*v1.Pod) map[string]int64
}

// PodApproxRunningRequestsProvider is an optional zero-allocation single-pod
// extension of ApproxRunningRequestsProvider for hot-path telemetry snapshots.
type PodApproxRunningRequestsProvider interface {
	GetPodRunningRequestsApprox(pod *v1.Pod) (int64, bool)
}

// PodReadySinceProvider is an optional cache extension exposing when this gateway first saw each
// pod routable (see readySince in pod.go). Callers type-assert for it, like
// ModelClaimBindingProvider, and treat a failed assertion as "no ramp info"; it stays off Cache
// so test fakes that implement Cache directly don't have to add it.
type PodReadySinceProvider interface {
	// GetPodsReadySince returns readySince (UnixNano; 0 if never routable) keyed by
	// utils.GeneratePodKey. Pods not in the cache are omitted. Missing or 0 means "no penalty",
	// the opposite default to GetPodsRunningRequests. A local read, never shared across gateways.
	GetPodsReadySince(pods []*v1.Pod) (map[string]int64, error)

	// LatestPodReadySince returns the newest readySince across all pods, or 0, in one atomic
	// load. If now minus it is already past the ramp window, no pod can be ramping, so callers
	// can skip GetPodsReadySince on every routing decision once the fleet is warm.
	LatestPodReadySince() int64
}

// MetricCache defines operations for metric data caching. Value getters do not
// enforce age; freshness-sensitive consumers should use MetricRecordCache.
type MetricCache interface {
	// GetMetricValueByPod returns the last-written metric slot for a pod (scraped engine
	// gauges, PromQL results, or gateway-derived values such as RealtimeNumRequestsRunning).
	// This is NOT the live cross-gateway running-request count -- use GetPodRunningRequests
	// / GetPodsRunningRequests for routing and MODEL_REPLICA_REQUESTS_INFLIGHT.
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	//   metricName: Name of the metric
	// Returns:
	//   metrics.MetricValue: Retrieved metric value
	//   error: Error information if operation fails
	GetMetricValueByPod(podName, podNamespace, metricName string) (metrics.MetricValue, error)

	// GetMetricValueByPodModel gets metric value for pod-model pair
	// Parameters:
	//   ctx: Routing context
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	//   modelName: Name of the model
	//   metricName: Name of the metric
	// Returns:
	//   metrics.MetricValue: Retrieved metric value
	//   error: Error information if operation fails
	GetMetricValueByPodModel(podName, podNamespace, modelName string, metricName string) (metrics.MetricValue, error)

	// AddSubscriber adds a metric subscriber
	// Parameters:
	//   subscriber: Metric subscriber implementation
	AddSubscriber(subscriber metrics.MetricSubscriber)

	// AdmitPodRunningRequest is the hard-cap counterpart of GetPodRunningRequests: with Redis, it
	// atomically checks the pod's live cross-gateway running-request count against limit
	// and, only if still under it, includes this request's own contribution in that count
	// from this call onward -- so concurrent callers cannot all observe the same
	// pre-increment count and all be admitted past limit, unlike a plain
	// GetPodRunningRequests read followed by a later, separate increment.
	// Before the Redis round trip it also claims one slot on the pod's local
	// running-requests counter, which both is the fallback's admission decision under a
	// Redis outage and makes this gateway's just-committed admission visible
	// synchronously to concurrent callers admitting against the same pod. On success it
	// stamps the reservation's tracking state on routingCtx for addPodStats to respect.
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	//   limit: Maximum concurrent live requests to admit
	//   routingCtx: This request's routing context, to stamp the reservation on; nil, or
	//   a ctx whose stats were already added, makes no reservation and decides from the
	//   live local count, as before
	// Returns:
	//   admitted: Whether this request was admitted (Redis or local fallback)
	//   counted: Whether this request's own increment is, or may be, already applied
	//   error: Error information if the pod is not found
	AdmitPodRunningRequest(podName, podNamespace string, limit int64, routingCtx *types.RoutingContext) (admitted, counted bool, err error)

	// ReleasePodRunningRequest undoes a counted AdmitPodRunningRequest (counted=true) for a
	// request that ends before request tracking takes it over (AddRequestCount), for
	// example because work the router started after admitting it failed. Request tracking's
	// completion decrement never runs for such a request, so its +1 would otherwise stay.
	// The admission's local running-requests slot claim (see reserveLocalRunningSlot in
	// cache_running_requests.go) is unclaimed here too, for the same reason.
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	//   counted: Whether AdmitPodRunningRequest reported counted=true (decrements Redis)
	//   reservedGen: statsGeneration for the admission reservation, or 0 if not claimed
	ReleasePodRunningRequest(podName, podNamespace string, counted bool, reservedGen int64)

	// GetPodRunningRequests is the single-pod live cross-gateway running-request count
	// (Redis, falling back to this gateway's local atomic). Use GetPodsRunningRequests
	// for a pod list -- looping this is N Redis round trips. Do not use
	// GetMetricValueByPod(RealtimeNumRequestsRunning) for routing or inflight; that slot
	// is a periodically synced cache and can reflect this gateway's local view between ticks.
	// Returns an error if the pod is not in the cache.
	// Parameters:
	//   podName: Name of the pod
	//   podNamespace: Namespace of the pod
	// Returns:
	//   int64: Best-effort running request count
	//   error: Error information if the pod is not found
	GetPodRunningRequests(podName, podNamespace string) (int64, error)

	// GetPodsRunningRequests is GetPodRunningRequests for a pod list in one Redis pipeline.
	// Use this from routers (least-request, load-balance, prefix-cache) and the inflight
	// saturation filter. The map is keyed by utils.GeneratePodKey(namespace, name).
	// Local-atomic fallback is already applied; a missing key means the pod was not in
	// the cache -- treat as 0. Do not treat a missing key as "read the local counter again."
	// Parameters:
	//   pods: Pods to resolve
	// Returns:
	//   map[string]int64: Running request count keyed by utils.GeneratePodKey(pod.Namespace, pod.Name).
	//     A pod is present with either its live Redis-backed count or, if that isn't
	//     available, its local atomic counter. Only pods not found in the cache at all
	//     are omitted; treat those as 0.
	//   error: Error information if the batch operation itself fails
	GetPodsRunningRequests(pods []*v1.Pod) (map[string]int64, error)
}

// RequestTracker defines operations for track workload statistics
//
// Contract: ctx may be nil (e.g. a request cancelled before routing completes).
// The registry passes ctx through to every tracker unfiltered, so all
// implementations MUST guard against a nil ctx (and a cancelled ctx.Context).
type RequestTracker interface {
	// AddRequestCount tracks the start of a request after routing.
	// To support realtime statistics update and access, AddRequestCount can be called multiple times for a request.
	// As the result, implementation should ensure thread-safe access to the counterm and idempotency.
	//
	// Parameters:
	//   ctx: Routing context
	//   requestID: Unique request identifier
	//   modelName: Name of the model
	// Returns:
	//   int64: Trace term identifier
	AddRequestCount(ctx *types.RoutingContext, requestID string, modelName string) (traceTerm int64)

	// DoneRequestCount tracks the completion of a request without usage information like inputTokens and outputTokens.
	// Only one DoneRequestXXX should be called for a request. Idemptency is not required.
	//
	// Parameters:
	//   requestID: Unique request identifier
	//   modelName: Name of the model
	//   traceTerm: Trace term identifier
	DoneRequestCount(ctx *types.RoutingContext, requestID string, modelName string, traceTerm int64)

	// DoneRequestTrace tracks the completion of a request with usage information like inputTokens and outputTokens.
	// Only one DoneRequestXXX should be called for a request. Idemptency is not required.
	//
	// Parameters:
	//   ctx: Routing context
	//   requestID: Unique request identifier
	//   modelName: Name of the model
	//   inputTokens: Number of input tokens
	//   outputTokens: Number of output tokens
	//   traceTerm: Trace term identifier
	DoneRequestTrace(ctx *types.RoutingContext, requestID string, modelName string, inputTokens, outputTokens, traceTerm int64)
}

// RequestTrackerRegistry can register multiple RequestTracker implementations
// When Track operations are called, it will be passed to the registered RequestTracker
type RequestTrackerRegistry interface {
	RequestTracker
	// the registered trackers are called before main tracker
	// Notice that the operations may be called multiple times for the same request, and the registered trackers are called in the order they are registered
	RegisterRequestTracker(tracker RequestTracker)
}

// PodLifecycleListener receives narrow, single-purpose notifications about pod
// lifecycle transitions that matter to routing but don't fit any existing
// PodCache/MetricCache operation -- mirrors the RequestTracker/RequestTrackerRegistry
// pattern rather than a general pod-watch callback, so an implementation only has to
// handle what it actually needs.
type PodLifecycleListener interface {
	// OnPodFlakyReAdd is called when a pod reappears in the cache at the same IP it
	// had before a delete (the same backend, not a genuine recreation) after being
	// genuinely absent for a measurable amount of time -- not the synchronous
	// delete-then-add pair the pod informer's UpdateFunc handler performs for
	// every in-place K8s pod update, which never leaves a real gap (see
	// flakyReAddMinObservedGap, addPodLocked/deletePodLocked in informers.go). The
	// pod was untracked for real (e.g. a watch gap or a transient service-discovery
	// blip) and is rejoining the ready set with no confirmation it's actually
	// healthy again.
	//
	// Called from the informer event handler after the cache's internal lock is
	// released, so an implementation may call back into the Cache. It still blocks
	// that handler, so it must return quickly and must not block on I/O.
	OnPodFlakyReAdd(pod *v1.Pod)
}

// PodLifecycleRegistry can register multiple PodLifecycleListener implementations.
// It is separate from Cache so a cache implementation that reports no pod lifecycle
// events need not provide it; callers type-assert. Registration is expected at
// startup, before traffic begins; a listener that stops running unregisters itself
// so the cache does not keep it alive. Unregistering a listener that is not
// registered does nothing.
type PodLifecycleRegistry interface {
	RegisterPodLifecycleListener(listener PodLifecycleListener)
	UnregisterPodLifecycleListener(listener PodLifecycleListener)
}

// PodQuarantineChecker reports pods that are parked for a long stretch because
// they were found dead (the gateway's pod blacklist quarantines a pod for an
// hour that way). The cache stops scraping a quarantined pod and stops emitting
// its per-pod series: there is nothing to see until the quarantine ends. The
// pod stays in the cache, so routing, the pod listings and the blacklist's own
// probes still see it. IsQuarantined is called from the metrics loops, so it
// must be cheap and must not call back into the Cache.
type PodQuarantineChecker interface {
	IsQuarantined(pod *v1.Pod) bool
}

// PodQuarantineRegistry sets the PodQuarantineChecker. It is separate from
// Cache so a cache implementation that does no per-pod scraping need not
// provide it; callers type-assert. Registration is expected at startup.
//
// There is a single slot: the last checker set wins. ClearPodQuarantineChecker
// empties it only if checker is still the one in it, so a checker that stops
// running cannot remove a later one's registration.
type PodQuarantineRegistry interface {
	SetPodQuarantineChecker(checker PodQuarantineChecker)
	ClearPodQuarantineChecker(checker PodQuarantineChecker)
}

// PodTelemetryResolver is an optional Cache capability exposing the resolved
// bounded telemetry labels for a (pod, model) pair.
type PodTelemetryResolver interface {
	ResolvedPodEngine(pod *v1.Pod, modelName string) string
	ResolvedPodServingConfig(pod *v1.Pod, modelName, engine string) string
	ResolvedPodGPUType(pod *v1.Pod) string
}

// ProfileCache defines operations for model profiles
type ProfileCache interface {
	// GetModelProfileByPod gets model profile for a pod
	// Parameters:
	//   pod: Pod object
	//   modelName: Name of the model
	GetModelProfileByPod(pod *v1.Pod, modelName string) (*ModelGPUProfile, error)

	// GetModelProfileByDeploymentName gets model profile for a deployment
	// Parameters:
	//   deploymentName: Name of the deployment
	//   modelName: Name of the model
	GetModelProfileByDeploymentName(deploymentName string, modelName string) (*ModelGPUProfile, error)
}
