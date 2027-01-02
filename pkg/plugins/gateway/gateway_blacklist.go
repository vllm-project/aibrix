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

package gateway

import (
	"net/http"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	pdrouter "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/router"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/blacklist"
	"github.com/vllm-project/aibrix/pkg/types"
)

// Server-side glue for the pod blacklist. The breaker and its background
// sweeps live in the blacklist package; what stays here is what needs the
// Server's own state: the cache and the PodLifecycleListener registration.

// startBlacklistSweeps starts the blacklist's background goroutines: pruning
// of untouched entries, the load-outlier sweep and the proactive probe sweep.
// When AIBRIX_POD_BLACKLIST_ENABLED is off (the default) it returns without
// starting any work, so a healthy fleet pays nothing for the feature.
func (s *Server) startBlacklistSweeps(stopCh <-chan struct{}) {
	if !blacklist.Enabled {
		klog.InfoS("pod blacklist disabled; set AIBRIX_POD_BLACKLIST_ENABLED=true to enable",
			"env", blacklist.EnvPodBlacklistEnabled)
		return
	}
	s.podBlacklist.StartSweep(stopCh)
	s.podBlacklist.StartLoadOutlierSweep(s.cache, s.podEngineQueueDepth, s.logPodUnBlacklisted, stopCh)
	s.podBlacklist.StartProbeSweep(s.cache, stopCh)
}

// registerPodLifecycle lets the cache tell the blacklist when a pod flaps back in.
// A cache that reports no pod lifecycle events simply does not implement
// cache.PodLifecycleRegistry. Skipped while the master switch is off.
func (s *Server) registerPodLifecycle() {
	if !blacklist.Enabled {
		return
	}
	if registry, ok := s.cache.(cache.PodLifecycleRegistry); ok {
		registry.RegisterPodLifecycleListener(s)
	}
}

// registerPodQuarantine lets the cache pause its metrics scrape and per-pod
// series for a pod the blacklist has quarantined (found dead by the probe
// sweep and blacklisted for an hour). A cache that does not do per-pod
// scraping simply does not implement cache.PodQuarantineRegistry. Skipped
// while the master switch is off.
func (s *Server) registerPodQuarantine() {
	if !blacklist.Enabled {
		return
	}
	if registry, ok := s.cache.(cache.PodQuarantineRegistry); ok {
		registry.SetPodQuarantineChecker(&s.podBlacklist)
	}
}

// unregisterFromCache undoes registerPodLifecycle and registerPodQuarantine when the
// server shuts down, so a cache that outlives it neither keeps it alive nor keeps
// asking its blacklist about pods. The quarantine slot is shared, so it is cleared
// only if it still holds this server's blacklist.
func (s *Server) unregisterFromCache() {
	if registry, ok := s.cache.(cache.PodLifecycleRegistry); ok {
		registry.UnregisterPodLifecycleListener(s)
	}
	if registry, ok := s.cache.(cache.PodQuarantineRegistry); ok {
		registry.ClearPodQuarantineChecker(&s.podBlacklist)
	}
}

// OnPodFlakyReAdd implements cache.PodLifecycleListener on *Server (registered via
// cache.PodLifecycleRegistry in NewServer), delegating to the pod blacklist. See
// blacklist.PodBlacklist.OnPodFlakyReAdd.
func (s *Server) OnPodFlakyReAdd(pod *v1.Pod) {
	s.podBlacklist.OnPodFlakyReAdd(pod)
}

// recordPodResponse reports the upstream status of st's request to the pod blacklist, which
// blocks a pod after enough failing statuses in a row (see blacklist.PodBlacklist.RecordResponse).
// It is called once, when the response headers arrive, and it is the only place the gateway
// reports a request's outcome.
//
// The stream's own ending is deliberately not reported (handleRecvError records nothing): Envoy
// half-closes and resets the ext_proc stream together when a downstream client leaves, so an EOF
// or a cancel cannot be told from an upstream failure. A response that began with 200 and then
// broke mid-body is therefore counted as the success its headers said it was.
//
// This sees only the response headers Envoy sends to ext_proc. That needs the response header
// mode to be SEND, which is Envoy's default and what the shipped manifests leave in place (the
// Helm Envoy config sets it explicitly, the EnvoyExtensionPolicies set only body modes); a custom
// chain that sets SKIP turns this source off without an error. It also means a response Envoy
// generates itself, a connect failure, a reset before any response or a timeout, is not seen on
// the pinned Envoy, which skips ext_proc for its own local replies: only a status the engine, or
// a proxy in front of it, sent counts.
//
// Only a request routed to a pod is reported; one whose routing has not finished, or that
// failed before it, has no pod to blame. HasRouted is what guards TargetPod, which would
// otherwise wait for a pod that is never set.
func (s *Server) recordPodResponse(st *processState) {
	if !blacklist.Enabled || st.routerCtx == nil || !st.routerCtx.HasRouted() {
		return
	}
	code := http.StatusOK
	if st.isRespError {
		code = st.respErrorCode
	}
	s.podBlacklist.RecordResponse(st.routerCtx.TargetPod(), code)
}

// podEngineTotal uses the same base model as the load sweep.
func (s *Server) podEngineTotal(pod *v1.Pod) float64 {
	model, ok := s.podBlacklist.MetricModel(pod)
	if !ok {
		return 0
	}
	total, _ := s.podEngineQueueDepth(pod, model)
	return total
}

// logPodUnBlacklisted reports the cached engine queue depth on load recovery.
func (s *Server) logPodUnBlacklisted(pod *v1.Pod) {
	if pod == nil {
		return
	}
	s.podBlacklist.LogRecovery(pod, "running+waiting request count has converged back to normal range",
		"engine_total", s.podEngineTotal(pod))
}

const fallbackLogInterval = 10 * time.Second

// All fallback reasons share the same log interval for a model.
func (s *Server) allowFallbackLog(model string, now time.Time) bool {
	s.fallbackLogMu.Lock()
	defer s.fallbackLogMu.Unlock()
	if last, ok := s.lastFallbackLog[model]; ok && now.Sub(last) < fallbackLogInterval {
		return false
	}
	if s.lastFallbackLog == nil {
		s.lastFallbackLog = make(map[string]time.Time)
	}
	s.lastFallbackLog[model] = now
	return true
}

// The reasons routing ignores the blacklist for a request, the reason label of
// metrics.GatewayPodBlacklistFallbackTotal.
const (
	fallbackAllExcluded = "all_excluded"
	// fallbackRolesetIncomplete: a PD request whose non-excluded pods leave the PD router
	// nothing to route to (no RoleSet with a prefill and a decode pod, or, under prompt-length
	// bucketing, none that covers the prompt and no combined pod), while the pods as a whole do.
	fallbackRolesetIncomplete = "roleset_incomplete"
)

// An empty input is not a fallback. Only dropping the last pod triggers one.
func (s *Server) filterAndCheckFallback(pods []*v1.Pod) ([]*v1.Pod, string) {
	kept := s.podBlacklist.FilterBlacklisted(pods)
	if len(pods) > 0 && len(kept) == 0 {
		return kept, fallbackAllExcluded
	}
	return kept, ""
}

func (s *Server) excludeBlacklisted(routeCtx *types.RoutingContext, pods []*v1.Pod) []*v1.Pod {
	filtered, reason := s.filterAndCheckFallback(pods)
	if reason == "" {
		return filtered
	}
	s.logBlacklistFallback(routeCtx, pods, len(filtered), reason)
	return pods
}

// excludeBlacklistedExclusive filters the ready pods of a request routed by an exclusive
// strategy, which sees every ready pod: excludeBlacklistedPD for PD, excludeBlacklisted for
// the others.
func (s *Server) excludeBlacklistedExclusive(routeCtx *types.RoutingContext, pods []*v1.Pod, isPD bool) []*v1.Pod {
	if isPD {
		return s.excludeBlacklistedPD(routeCtx, pods)
	}
	return s.excludeBlacklisted(routeCtx, pods)
}

// excludeBlacklistedPD is excludeBlacklisted for a PD request, whose ready pods mix the
// prefill, decode and combined pods the PD router pairs with the encoders it runs the encode
// stage on.
//
// Encoders are filtered on their own and never put back: a RoleSet left with no encoder is
// still served, with the serving pod encoding the media itself (encode.Executor.EncodeMedia),
// so an excluded encoder costs latency, never the request.
//
// Fall back when all serving pods are excluded or when filtering breaks
// the last usable RoleSet for this request.
func (s *Server) excludeBlacklistedPD(routeCtx *types.RoutingContext, pods []*v1.Pod) []*v1.Pod {
	if !s.podBlacklist.HasExcluded() {
		return pods
	}
	serving, encoders := encode.SplitEncoders(pods)
	if len(serving) == 0 {
		// Only encoders are ready: there is no serving pod to filter or fall back for, and the
		// PD router reports that no prefill pod is ready, which dropping the encoders too
		// would turn into "no pods provided".
		return pods
	}
	keptEncoders := s.podBlacklist.FilterBlacklisted(encoders)
	kept, reason := s.filterAndCheckFallback(serving)
	if reason == "" && !pdrouter.CanRoute(routeCtx, kept) && pdrouter.CanRoute(routeCtx, serving) {
		reason = fallbackRolesetIncomplete
	}
	if reason != "" {
		s.logBlacklistFallback(routeCtx, serving, len(kept), reason)
		kept = serving
	}
	if len(encoders) == len(keptEncoders) && len(serving) == len(kept) {
		return pods
	}
	out := make([]*v1.Pod, 0, len(kept)+len(keptEncoders))
	out = append(out, kept...)
	return append(out, keptEncoders...)
}

// The candidate stage retains the original scout if this filter drops
// every pod. The final candidate check below decides whether to reselect.
func (s *Server) scoutBlacklistFilter() func([]*v1.Pod) []*v1.Pod {
	if !s.podBlacklist.HasExcluded() {
		return nil
	}
	return s.podBlacklist.FilterBlacklisted
}

// Keep even a single eligible candidate. Only an entirely excluded sample
// needs a second look at the full fleet.
func (s *Server) excludeBlacklistedCandidates(routeCtx *types.RoutingContext, router types.Router, ready, candidates []*v1.Pod) []*v1.Pod {
	filtered, reason := s.filterAndCheckFallback(candidates)
	if reason == "" {
		return filtered
	}
	if len(candidates) < len(ready) {
		if allowed := s.podBlacklist.FilterBlacklisted(ready); len(allowed) > 0 {
			metrics.EmitMetricToPrometheus(routeCtx, nil, metrics.GatewayPodBlacklistReselectTotal,
				&metrics.SimpleMetricValue{Value: 1}, map[string]string{"reason": reason})
			return routing.ReselectCandidates(routeCtx, s.cache, router, allowed)
		}
	}
	s.logBlacklistFallback(routeCtx, ready, 0, reason)
	return candidates
}

// logBlacklistFallback counts every fallback and throttles logs by model.
func (s *Server) logBlacklistFallback(routeCtx *types.RoutingContext, pods []*v1.Pod, kept int, reason string) {
	metrics.EmitMetricToPrometheus(routeCtx, nil, metrics.GatewayPodBlacklistFallbackTotal,
		&metrics.SimpleMetricValue{Value: 1}, map[string]string{"reason": reason})
	if !s.allowFallbackLog(routeCtx.Model, time.Now()) {
		return
	}
	fields := []any{"requestID", routeCtx.RequestID, "model", routeCtx.Model,
		"reasons", s.podBlacklist.BlacklistReasons(pods)}
	msg := "all ready pods are blacklisted; routing anyway to avoid a full outage"
	if reason == fallbackRolesetIncomplete {
		msg = "no PD RoleSet is complete without blacklisted pods; ignoring the blacklist for this request"
		fields = append(fields, "pods", len(pods), "excluded", len(pods)-kept)
	} else {
		fields = append(fields, "readyPods", len(pods))
	}
	klog.InfoS(msg, fields...)
}

// The load sweep scores the combined queue. Other cache callers can use
// the two counts independently.
func (s *Server) podEngineQueueDepth(pod *v1.Pod, model string) (float64, bool) {
	running, waiting, ok := cache.ReadPodQueueDepth(s.cache, pod, model)
	return running + waiting, ok
}
