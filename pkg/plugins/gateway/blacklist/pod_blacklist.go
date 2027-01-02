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

package blacklist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	// EnvPodBlacklistEnabled toggles all blacklist policies and sweeps.
	EnvPodBlacklistEnabled = "AIBRIX_POD_BLACKLIST_ENABLED"

	// EnvPodBlacklistRequestFailureThreshold sets the consecutive failure limit. Zero disables it.
	EnvPodBlacklistRequestFailureThreshold = "AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD"
	defaultRequestFailureThreshold         = 0

	// EnvPodBlacklistProbeInterval sets the time between health sweeps.
	EnvPodBlacklistProbeInterval = "AIBRIX_POD_BLACKLIST_PROBE_INTERVAL"
	defaultPodProbeSweepInterval = 300 * time.Second
	// Keep probe streaks from expiring between sweeps.
	maxPodProbeSweepInterval = podBlacklistEntryTTL / 2

	// EnvPodBlacklistProbeDeadDuration sets the quarantine period.
	// A short quarantine can expire before the next run of dead probes renews it.
	EnvPodBlacklistProbeDeadDuration     = "AIBRIX_POD_BLACKLIST_PROBE_DEAD_DURATION"
	defaultPodProbeDeadBlacklistDuration = time.Hour

	// EnvPodBlacklistRequestFailureStreakGap sets the maximum gap between consecutive failures.
	EnvPodBlacklistRequestFailureStreakGap = "AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_STREAK_GAP"
	defaultRequestFailureStreakGap         = 1 * time.Minute

	// EnvPodBlacklistBaseDuration sets the initial backoff for degraded probes and request failures.
	EnvPodBlacklistBaseDuration     = "AIBRIX_POD_BLACKLIST_BASE_DURATION"
	defaultPodBlacklistBaseDuration = 1 * time.Minute

	podBlacklistMaxDuration = 10 * time.Minute
	// The TTL starts at the latest of the last update and both block deadlines.
	podBlacklistEntryTTL      = 30 * time.Minute
	podBlacklistSweepInterval = 5 * time.Minute
	podHealthCheckPath        = "/health"
	podModelsCheckPath        = "/v1/models"
	// A reappearing pod gets a short hold because failure is unconfirmed.
	flakyReAddOpenDuration = 3 * time.Second
	// Consecutive failed sweeps required to exclude a pod.
	podProbeFailureIterations = 3
	// Consecutive healthy sweeps required to lift a probe block early.
	podProbeRecoveryIterations = 2
	// Only consecutive non-failing responses end probation early.
	podRequestRecoverySuccesses = 10
	// Limit probation for pods that receive little traffic.
	requestTripDecay    = 2 * podBlacklistMaxDuration
	podProbeConcurrency = 16
	// Allow for slow health checks. Some SGLang pods take over a second.
	podProbeTimeout = 5 * time.Second
)

var (
	// Enabled controls pod blacklisting for this process. It defaults to false.
	Enabled = utils.LoadEnvBool(EnvPodBlacklistEnabled, false)

	requestFailureThreshold       = utils.LoadEnvNonNegativeInt(EnvPodBlacklistRequestFailureThreshold, defaultRequestFailureThreshold)
	podProbeSweepInterval         = loadProbeSweepInterval()
	podProbeDeadBlacklistDuration = utils.LoadEnvDuration(EnvPodBlacklistProbeDeadDuration, defaultPodProbeDeadBlacklistDuration)
	requestFailureStreakGap       = utils.LoadEnvDuration(EnvPodBlacklistRequestFailureStreakGap, defaultRequestFailureStreakGap)
	podBlacklistBaseDuration      = loadBaseDuration()
)

func loadBaseDuration() time.Duration {
	d := utils.LoadEnvDuration(EnvPodBlacklistBaseDuration, defaultPodBlacklistBaseDuration)
	if d > podBlacklistMaxDuration {
		klog.Warningf("invalid %s: %v is above the maximum %v, falling back to default: %v",
			EnvPodBlacklistBaseDuration, d, podBlacklistMaxDuration, defaultPodBlacklistBaseDuration)
		return defaultPodBlacklistBaseDuration
	}
	return d
}

func loadProbeSweepInterval() time.Duration {
	interval := utils.LoadEnvDuration(EnvPodBlacklistProbeInterval, defaultPodProbeSweepInterval)
	if interval > maxPodProbeSweepInterval {
		klog.Warningf("invalid %s: %v is above the maximum %v, falling back to default: %v",
			EnvPodBlacklistProbeInterval, interval, maxPodProbeSweepInterval, defaultPodProbeSweepInterval)
		return defaultPodProbeSweepInterval
	}
	return interval
}

// podFailureState holds the independent exclusion sources for one pod UID.
// mu protects all mutable fields. Routing only needs a read lock.
type podFailureState struct {
	mu     sync.RWMutex
	podKey string // immutable namespace/name for logging and replacement checks

	probe   probeState
	request requestFailureState

	// Routing reads leave lastUpdated unchanged.
	lastUpdated time.Time
	// Load persists until the next verdict. Timed blocks can expire before the count updates.
	counted exclusions
	removed bool // a late writer must not count a detached entry again
}

// probeState tracks health checks and short holds after flaky re-adds.
type probeState struct {
	openUntil        time.Time
	quarantinedUntil time.Time // dead pods also stop metric scrapes during quarantine
	reason           string
	trips            int // backoff across consecutive blocks
	failures         int // consecutive failures while closed
	deadSweeps       int // consecutive dead results even while open
	healthySweeps    int // consecutive successes toward early recovery
}

func (p *probeState) open(now time.Time) bool {
	return now.Before(p.openUntil)
}

// requestFailureState tracks inference failures independently of health checks.
// Keep the expired deadline for probation and cleanup.
type requestFailureState struct {
	blockedUntil time.Time
	lastFailure  time.Time
	reason       string
	trips        int // on probation, one failure starts another request block
	failures     int // consecutive failures toward the threshold
	successes    int // consecutive successes toward ending probation
}

type exclusions uint8

const (
	exclusionLoad exclusions = 1 << iota
	exclusionProbe
	exclusionRequest
)

// activeExclusionsLocked uses one instant for both routing and diagnostics.
// Caller holds state.mu for reading or writing.
func (state *podFailureState) activeExclusionsLocked(now time.Time) exclusions {
	active := state.counted & exclusionLoad
	if state.probe.open(now) {
		active |= exclusionProbe
	}
	if now.Before(state.request.blockedUntil) {
		active |= exclusionRequest
	}
	return active
}

func (state *podFailureState) blocksLocked(now time.Time) bool {
	return state.activeExclusionsLocked(now) != 0
}

// Only response timestamps affect streaks and probation.
func (r *requestFailureState) expireLocked(now time.Time) {
	if r.failures > 0 && now.Sub(r.lastFailure) > requestFailureStreakGap {
		r.failures = 0
	}
	if r.trips > 0 && now.Sub(r.blockedUntil) > requestTripDecay {
		r.trips, r.successes = 0, 0
	}
}

// PodBlacklist tracks exclusions by pod UID. Its zero value is ready to use.
type PodBlacklist struct {
	pods    sync.Map // podID -> *podFailureState
	tracked atomic.Int64
	// Zero lets routing skip all per-pod lookups.
	excluded atomic.Int64

	requestFailureThresholdOverride atomic.Pointer[int]

	// Nil hooks use real HTTP probes.
	HealthCheck   func(addr string) bool
	IdentityCheck func(addr, model string) bool
}

// SetRequestFailureThreshold overrides the consecutive failure limit for this blacklist.
// A nonpositive limit disables request-based exclusion.
func (b *PodBlacklist) SetRequestFailureThreshold(threshold int) {
	b.requestFailureThresholdOverride.Store(&threshold)
}

func (b *PodBlacklist) requestThreshold() int {
	if p := b.requestFailureThresholdOverride.Load(); p != nil {
		return *p
	}
	return requestFailureThreshold
}

// PodSource supplies cached pods to the background sweeps.
type PodSource interface {
	ListModels() []string
	ListPodsByModel(modelName string) (types.PodList, error)
}

// A failed listing makes the snapshot incomplete. Missing pods may still be active.
func visitModelPods(src PodSource, visit func(string, types.PodList)) bool {
	complete := true
	for _, model := range src.ListModels() {
		list, err := src.ListPodsByModel(model)
		if err != nil || list == nil {
			complete = false
			continue
		}
		visit(model, list)
	}
	return complete
}

// Routing shares this snapshot. Never modify the returned slice.
func routablePods(list types.PodList) []*v1.Pod {
	if snapshot, ok := list.(*utils.PodArray); ok {
		return snapshot.Routable().All()
	}
	return utils.FilterRoutablePods(list.All())
}

// Synthetic pods without a UID fall back to namespace/name.
func podID(pod *v1.Pod) string {
	if pod.UID != "" {
		return string(pod.UID)
	}
	return PodKey(pod)
}

// PodKey returns the namespace/name used in logs.
func PodKey(pod *v1.Pod) string {
	return utils.GeneratePodKey(pod.Namespace, pod.Name)
}

// Refresh timed exclusions at the same instant used for the state transition.
func (b *PodBlacklist) syncCountLocked(state *podFailureState, now time.Time) {
	b.setExclusionsLocked(state, state.activeExclusionsLocked(now))
}

// setExclusionsLocked counts each pod once, even when multiple sources
// exclude it. A late writer cannot count a detached entry again.
func (b *PodBlacklist) setExclusionsLocked(state *podFailureState, next exclusions) {
	if state.removed || next == state.counted {
		return
	}
	if state.counted == 0 {
		b.excluded.Add(1)
	} else if next == 0 {
		b.excluded.Add(-1)
	}
	state.counted = next
}

func (state *podFailureState) loadExcludedLocked() bool {
	return state.counted&exclusionLoad != 0
}

// Load updates leave the timed exclusions counted until the next deadline check.
func (b *PodBlacklist) setLoadExcludedLocked(state *podFailureState, excluded bool) {
	next := state.counted &^ exclusionLoad
	if excluded {
		next |= exclusionLoad
	}
	b.setExclusionsLocked(state, next)
}

// Only failures and exclusions create entries.
func (b *PodBlacklist) entry(pod *v1.Pod, create bool) *podFailureState {
	id := podID(pod)
	v, loaded := b.pods.Load(id)
	if !loaded {
		if !create {
			return nil
		}
		v, loaded = b.pods.LoadOrStore(id, &podFailureState{podKey: PodKey(pod)})
		if !loaded {
			b.tracked.Add(1)
		}
	}
	state, ok := v.(*podFailureState)
	if !ok {
		klog.Errorf("PodBlacklist: unexpected type %T stored for pod %s; treating as allowed", v, podDesc(pod, "", ""))
	}
	return state
}

func (b *PodBlacklist) checkPodHealthyWithin(addr, engine string, timeout time.Duration) bool {
	if b.HealthCheck != nil {
		return b.HealthCheck(addr)
	}
	if !engineServesHealthRoute(engine) {
		return httpListenerCheckWithin(addr, timeout)
	}
	return httpHealthCheckWithin(addr, timeout)
}

// Require 2xx only for engines known to support /health.
// Other engines can serve inference while returning 404 here.
func engineServesHealthRoute(engine string) bool {
	return engineListsModels(engine)
}

// ProbeResult classifies a background health check.
type ProbeResult int

const (
	// ProbeHealthy means the pod passed all applicable checks.
	ProbeHealthy ProbeResult = iota
	// ProbeDegraded means the pod responded but model identity was unconfirmed.
	ProbeDegraded
	// ProbeDead means the health check failed or a 2xx model list was malformed.
	ProbeDead
)

// The timeout applies separately to the health and model identity checks.
func (b *PodBlacklist) probe(addr, model, engine string, timeout time.Duration) (ProbeResult, string) {
	if !b.checkPodHealthyWithin(addr, engine, timeout) {
		return ProbeDead, "GET " + podHealthCheckPath + " failed"
	}
	if model == "" || !engineListsModels(engine) {
		return ProbeHealthy, ""
	}
	notListed := "GET " + podModelsCheckPath + " did not return a JSON list naming " + model
	if b.IdentityCheck != nil {
		// The boolean hook cannot distinguish a malformed response.
		if b.IdentityCheck(addr, model) {
			return ProbeHealthy, ""
		}
		return ProbeDegraded, notListed
	}
	switch fetchModelListWithin(addr, model, timeout) {
	case modelListServed:
		return ProbeHealthy, ""
	case modelListUnparseable:
		return ProbeDead, "GET " + podModelsCheckPath + " answered 2xx with an empty or non-JSON body"
	default:
		return ProbeDegraded, notListed
	}
}

// Check model identity only for engines with a known /v1/models format.
// A different process on a recycled port can also pass /health.
func engineListsModels(engine string) bool {
	switch strings.ToLower(engine) {
	case metrics.EngineNameVLLM, metrics.EngineNameSGLang:
		return true
	}
	return false
}

// Bypass environment proxies. A proxy without pod access could make every
// pod appear dead. Each request context sets its own deadline.
var podHealthHTTPClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

func httpHealthCheckWithin(addr string, timeout time.Duration) bool {
	return httpGetHealthWithin(addr, timeout, func(status int) bool { return status >= 200 && status < 300 })
}

// Any HTTP response proves a listener is present, even if /health is unsupported.
func httpListenerCheckWithin(addr string, timeout time.Duration) bool {
	return httpGetHealthWithin(addr, timeout, func(int) bool { return true })
}

func httpGetHealthWithin(addr string, timeout time.Duration, healthy func(status int) bool) bool {
	if addr == "" {
		return true // No address to probe.
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+podHealthCheckPath, nil)
	if err != nil {
		return true
	}
	resp, err := podHealthHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	return healthy(resp.StatusCode)
}

type modelListState int

const (
	// The model is listed, or the check was skipped.
	modelListServed modelListState = iota
	// Transport error, non-2xx response or missing model.
	modelListNotServed
	// The 2xx response contained an empty or malformed model list.
	modelListUnparseable
)

// Timeouts and interrupted reads do not establish that the model list is malformed.
func isMalformedModelList(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	return errors.Is(err, io.EOF) || errors.As(err, &syntax) || errors.As(err, &typed)
}

// An empty address or model skips the identity check.
func fetchModelListWithin(addr, model string, timeout time.Duration) modelListState {
	if addr == "" || model == "" {
		return modelListServed
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+podModelsCheckPath, nil)
	if err != nil {
		return modelListServed
	}
	resp, err := podHealthHTTPClient.Do(req)
	if err != nil {
		return modelListNotServed
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return modelListNotServed
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		if !isMalformedModelList(ctx, err) {
			return modelListNotServed
		}
		return modelListUnparseable
	}
	for _, m := range body.Data {
		if m.ID == model {
			return modelListServed
		}
	}
	return modelListNotServed
}

// Fill missing log fields from the pod metadata.
func podTarget(pod *v1.Pod, addr, model string) (string, string) {
	if model == "" {
		model, _ = constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	}
	if addr == "" {
		addr = types.PodTargetAddress(pod, model, "")
	}
	return addr, model
}

func podDesc(pod *v1.Pod, addr, model string) string {
	addr, model = podTarget(pod, addr, model)
	return fmt.Sprintf("%s (addr=%s, model=%s)", PodKey(pod), addr, model)
}

// PodLogFields returns the pod key, address and model for structured logs.
func PodLogFields(pod *v1.Pod) []interface{} {
	if pod == nil {
		return nil
	}
	addr, model := podTarget(pod, "", "")
	return []interface{}{"pod", PodKey(pod), "addr", addr, "model", model}
}

// LogRecovery reports whether clearing one exclusion actually readmits the
// pod. Call after releasing the entry lock, only on a recovery transition.
func (b *PodBlacklist) LogRecovery(pod *v1.Pod, event string, fields ...any) {
	msg := "pod un-blacklisted: "
	if remaining := b.BlacklistReason(pod); remaining != "" {
		msg = "pod still blacklisted: "
		fields = append(fields, "reason", remaining)
	}
	klog.InfoS(msg+event, append(PodLogFields(pod), fields...)...)
}

func backoffDuration(tripCount int) time.Duration {
	if tripCount < 1 {
		tripCount = 1
	}
	const maxShift = 6 // Bound the shift before multiplying the base duration.
	shift := min(tripCount-1, maxShift)
	d := podBlacklistBaseDuration * time.Duration(int64(1)<<uint(shift))
	if d > podBlacklistMaxDuration {
		d = podBlacklistMaxDuration
	}
	return d
}

// Allow reports whether the pod can receive traffic. Expired blocks lift
// immediately, without a probe or a write to the entry.
func (b *PodBlacklist) Allow(pod *v1.Pod) bool {
	if !Enabled || pod == nil {
		return true
	}
	state := b.entry(pod, false)
	if state == nil {
		return true
	}
	state.mu.RLock()
	defer state.mu.RUnlock()
	return !state.blocksLocked(time.Now())
}

// IsBlacklisted reports whether the pod is currently excluded from routing.
func (b *PodBlacklist) IsBlacklisted(pod *v1.Pod) bool {
	return !b.Allow(pod)
}

// IsQuarantined reports whether dead probes have suspended metric scraping.
// Other exclusions affect routing only.
func (b *PodBlacklist) IsQuarantined(pod *v1.Pod) bool {
	if !Enabled || pod == nil {
		return false
	}
	state := b.entry(pod, false)
	if state == nil {
		return false
	}
	state.mu.RLock()
	defer state.mu.RUnlock()
	// Quarantine never outlasts the probe block. Early recovery clears both.
	return time.Now().Before(state.probe.quarantinedUntil)
}

// BlacklistReason lists all active exclusions, or returns an empty string.
func (b *PodBlacklist) BlacklistReason(pod *v1.Pod) string {
	if pod == nil {
		return ""
	}
	state := b.entry(pod, false)
	if state == nil {
		return ""
	}
	state.mu.RLock()
	defer state.mu.RUnlock()

	active := state.activeExclusionsLocked(time.Now())
	var reasons []string
	if active&exclusionLoad != 0 {
		reasons = append(reasons, "load outlier: running+waiting request count is a statistical outlier among its replicas")
	}
	if active&exclusionProbe != 0 {
		if state.probe.reason != "" {
			reasons = append(reasons, state.probe.reason)
		} else {
			reasons = append(reasons, "circuit breaker open")
		}
	}
	if active&exclusionRequest != 0 {
		reasons = append(reasons, state.request.reason)
	}
	return strings.Join(reasons, "; ")
}

// BlacklistReasons returns reasons for excluded pods in input order.
func (b *PodBlacklist) BlacklistReasons(pods []*v1.Pod) []string {
	reasons := make([]string, 0, len(pods))
	for _, pod := range pods {
		reason := b.BlacklistReason(pod)
		if reason == "" {
			continue
		}
		reasons = append(reasons, pod.Name+": "+reason)
	}
	return reasons
}

// SetLoadExcluded reports whether the pod's load exclusion changed.
// Clearing it preserves probe and request deadlines.
func (b *PodBlacklist) SetLoadExcluded(pod *v1.Pod, excluded bool) bool {
	if !Enabled || eligibility(pod) != allPolicies {
		return false
	}
	if excluded {
		return b.applyLoadVerdict(pod, loadOutlier)
	}
	return b.applyLoadVerdict(pod, loadNormal)
}

// Only a measured normal sample counts as recovery.
func (b *PodBlacklist) applyLoadVerdict(pod *v1.Pod, verdict loadStatus) bool {
	excluded := verdict == loadOutlier
	state := b.entry(pod, excluded)
	if state == nil {
		return false
	}
	// Renew sustained exclusions but let idle entries expire.
	state.mu.RLock()
	unchanged := state.loadExcludedLocked() == excluded
	renew := excluded && time.Since(state.lastUpdated) >= podBlacklistEntryTTL/2
	state.mu.RUnlock()
	if unchanged && !renew {
		return false
	}
	state.mu.Lock()
	changed := state.loadExcludedLocked() != excluded
	b.setLoadExcludedLocked(state, excluded)
	state.lastUpdated = time.Now()
	state.mu.Unlock()
	if changed && excluded {
		emitExclusion(pod, excludeLoadOutlier)
		klog.Warningf("pod %s blacklisted: running+waiting request count is a statistical outlier among its replicas", podDesc(pod, "", ""))
	} else if changed && verdict == loadNormal {
		emitRecovery(pod, recoverLoadNormal)
	} else if changed {
		klog.InfoS("load exclusion cleared without enough fresh queue measurements", "pod", PodKey(pod))
	}
	return changed
}

// OnPodFlakyReAdd briefly holds a returning ordinary pod without changing
// its backoff or shortening an existing block. A new UID starts fresh.
func (b *PodBlacklist) OnPodFlakyReAdd(pod *v1.Pod) {
	if !Enabled || eligibility(pod) != allPolicies {
		return
	}
	state := b.entry(pod, true)
	if state == nil {
		return
	}
	state.mu.Lock()
	now := time.Now()
	state.lastUpdated = now
	until := now.Add(flakyReAddOpenDuration)
	newlyExcluded := !state.probe.open(now)
	changed := until.After(state.probe.openUntil)
	if newlyExcluded {
		state.probe.reason = "flaky delete/re-add reappearance"
	}
	if changed {
		state.probe.openUntil = until
	}
	b.syncCountLocked(state, now)
	state.mu.Unlock()

	// The informer calls this synchronously, so log only changes.
	if newlyExcluded {
		emitExclusion(pod, excludeFlakyReAdd)
	}
	if changed {
		klog.InfoS("pod briefly excluded after a flaky delete/re-add",
			append(PodLogFields(pod), "duration", flakyReAddOpenDuration)...)
	}
}

// IsPodFailureStatus counts upstream 502, 503 and 504 responses.
// A 500 can be request-specific, and a 429 can reflect shared load.
// Envoy local replies that bypass ext_proc never reach this check.
func IsPodFailureStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// RecordResponse reports whether an upstream status newly blocked the target pod.
// For split inference, the target is the decode pod. Stream termination alone
// cannot distinguish client cancellation from upstream failure.
//
// A non-failing response or a long gap resets the failure streak. During
// probation, one failure triggers the next backoff. Ignore responses during
// any exclusion so in-flight requests cannot extend a block or end probation.
func (b *PodBlacklist) RecordResponse(pod *v1.Pod, status int) (blocked bool) {
	threshold := b.requestThreshold()
	if !Enabled || threshold <= 0 || pod == nil {
		return false
	}
	failed := IsPodFailureStatus(status)
	if !failed && b.tracked.Load() == 0 {
		// Skip key construction when there is no failure streak to reset.
		return false
	}
	if failed && eligibility(pod) == skipPod {
		return false
	}
	state := b.entry(pod, failed)
	if state == nil {
		return false
	}

	if !failed {
		// Avoid a write lock when the request state is idle.
		state.mu.RLock()
		idle := state.request.failures == 0 && state.request.trips == 0
		state.mu.RUnlock()
		if idle {
			return false
		}
	}

	var failures, trips int
	var duration time.Duration
	var probation, ignored bool
	state.mu.Lock()
	func() {
		defer state.mu.Unlock()
		now := time.Now()
		defer b.syncCountLocked(state, now)
		if state.blocksLocked(now) {
			ignored = true
			return
		}
		request := &state.request
		request.expireLocked(now)
		state.lastUpdated = now
		if !failed {
			request.failures = 0
			if request.trips > 0 {
				request.successes++
				if request.successes >= podRequestRecoverySuccesses {
					request.trips, request.successes = 0, 0
				}
			}
			return
		}
		request.failures++
		request.lastFailure = now
		request.successes = 0
		limit := threshold
		if request.trips > 0 {
			limit = 1 // probation
		}
		if request.failures < limit {
			return
		}
		probation = request.trips > 0
		failures = request.failures
		request.trips++
		trips = request.trips
		duration = backoffDuration(trips)
		request.blockedUntil = now.Add(duration)
		request.failures = 0
		request.reason = fmt.Sprintf("%d upstream failures in a row, last status %d; blocked for %s (request trip #%d)", failures, status, duration, trips)
		blocked = true
	}()

	if failed {
		outcome := failureCounted
		if ignored {
			outcome = failureIgnored
		}
		emitRequestFailure(pod, status, outcome)
	}
	if blocked {
		reason := excludeRequestFailures
		if probation {
			reason = excludeRequestFailuresProbation
		}
		emitExclusion(pod, reason)
		klog.Warningf("pod %s blacklisted for %s: %d upstream failures in a row, last status %d (request trip #%d)",
			podDesc(pod, "", ""), duration, failures, status, trips)
	}
	return blocked
}

// A healthy sweep resets failure streaks. Consecutive healthy sweeps
// can also lift an active probe block, including quarantine.
func (b *PodBlacklist) recordHealthySweep(pod *v1.Pod, state *podFailureState) {
	state.mu.Lock()
	now := time.Now()
	probe := &state.probe
	probe.failures, probe.deadSweeps = 0, 0
	if probe.open(now) {
		probe.healthySweeps++
	} else {
		probe.trips, probe.healthySweeps = 0, 0
	}
	healthySweeps := probe.healthySweeps
	lifted := healthySweeps >= podProbeRecoveryIterations
	if lifted {
		*probe = probeState{}
		state.lastUpdated = now
	}
	b.syncCountLocked(state, now)
	state.mu.Unlock()
	if lifted {
		emitRecovery(pod, recoverProbeHealthy)
		b.LogRecovery(pod, "background probes found it healthy", "healthySweeps", healthySweeps)
	}
}

// RecordProbeResult reports whether the probe opened or renewed a block.
// Consecutive failures trigger backoff while the breaker is closed.
// Dead probes can also start or renew quarantine during an existing block.
func (b *PodBlacklist) RecordProbeResult(pod *v1.Pod, result ProbeResult, failure string) bool {
	if !Enabled || eligibility(pod) == skipPod {
		return false
	}
	state := b.entry(pod, result != ProbeHealthy)
	if state == nil {
		return false
	}
	if result == ProbeHealthy {
		b.recordHealthySweep(pod, state)
		return false
	}

	state.mu.Lock()
	now := time.Now()
	state.lastUpdated = now
	wasOpen := state.probe.open(now)
	block := state.probe.failedProbeLocked(now, wasOpen, result, failure)
	failures, dead, trips := state.probe.failures, state.probe.deadSweeps, state.probe.trips
	b.syncCountLocked(state, now)
	state.mu.Unlock()

	// Log the counters from this probe without holding up routing readers.
	if block != "" && !wasOpen {
		emitExclusion(pod, block)
	}
	switch block {
	case excludeProbeDead:
		klog.Warningf("pod %s blacklisted for %s: background probe found it dead %d sweeps in a row (%s)", podDesc(pod, "", ""), podProbeDeadBlacklistDuration, podProbeFailureIterations, failure)
	case excludeProbeDegraded:
		klog.Warningf("pod %s blacklisted for %s: background probe failed %d sweeps in a row (%s) (trip #%d)", podDesc(pod, "", ""), backoffDuration(trips), podProbeFailureIterations, failure, trips)
	default:
		if !wasOpen {
			klog.InfoS("pod failed a background probe; it will be re-checked on the next sweep",
				append(PodLogFields(pod), "failure", failures, "blacklistAfter", podProbeFailureIterations, "reason", failure)...)
		} else if result == ProbeDead {
			klog.InfoS("excluded pod failed a background probe as dead; it will be re-checked on the next sweep",
				append(PodLogFields(pod), "deadSweeps", dead, "blacklistAfter", podProbeFailureIterations, "reason", failure)...)
		}
	}
	return block != ""
}

// failedProbeLocked returns the kind of block opened or renewed by this probe.
func (p *probeState) failedProbeLocked(now time.Time, wasOpen bool, result ProbeResult, failure string) string {
	p.healthySweeps = 0
	if result == ProbeDead {
		p.deadSweeps++
	} else {
		p.deadSweeps = 0
	}
	if !wasOpen {
		p.failures++
	} else {
		p.failures = 0
	}
	if p.deadSweeps >= podProbeFailureIterations {
		until := now.Add(podProbeDeadBlacklistDuration)
		if !wasOpen {
			p.trips++
		}
		if until.After(p.openUntil) {
			p.openUntil = until
		}
		if until.After(p.quarantinedUntil) {
			p.quarantinedUntil = until
		}
		p.failures = 0
		p.deadSweeps = 0
		p.reason = fmt.Sprintf("background probe found it dead %d sweeps in a row (%s); blacklisted for %s", podProbeFailureIterations, failure, podProbeDeadBlacklistDuration)
		return excludeProbeDead
	}
	if p.failures < podProbeFailureIterations {
		return ""
	}
	p.trips++
	p.openUntil = now.Add(backoffDuration(p.trips))
	p.failures = 0
	p.reason = fmt.Sprintf("background probe failed %d sweeps in a row (%s, trip #%d)", podProbeFailureIterations, failure, p.trips)
	return excludeProbeDegraded
}

// HasExcluded reports whether routing needs to check individual pods.
// Expired blocks may still be counted until the next sweep or update.
func (b *PodBlacklist) HasExcluded() bool {
	return Enabled && b.excluded.Load() > 0
}

// FilterBlacklisted preserves pod order and may return the input slice.
// Callers must treat the result as read-only.
func (b *PodBlacklist) FilterBlacklisted(pods []*v1.Pod) []*v1.Pod {
	if !b.HasExcluded() {
		return pods
	}
	var out []*v1.Pod // allocated at the first pod to drop
	for i, pod := range pods {
		if b.Allow(pod) {
			if out != nil {
				out = append(out, pod)
			}
			continue
		}
		if out == nil {
			out = make([]*v1.Pod, i, len(pods))
			copy(out, pods[:i])
		}
	}
	if out == nil {
		return pods
	}
	return out
}

// StartSweep periodically prunes stale entries and publishes the exclusion count.
func (b *PodBlacklist) StartSweep(stopCh <-chan struct{}) {
	startSweep("prune", podBlacklistSweepInterval, stopCh, func() {
		b.sweepStale(time.Now())
		b.publishExcludedPods()
	})
}

// Each sweep has its own ticker. A failed iteration must not stop later ticks.
func startSweep(name string, interval time.Duration, stopCh <-chan struct{}, sweep func()) {
	if !Enabled {
		return
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				runSweep(name, sweep)
			case <-stopCh:
				return
			}
		}
	}()
}

func runSweep(name string, sweep func()) {
	defer func() {
		if r := recover(); r != nil {
			klog.Errorf("PodBlacklist: panic recovered during %s sweep: %v", name, r)
		}
	}()
	sweep()
}

func (b *PodBlacklist) sweepStale(now time.Time) {
	b.pods.Range(func(key, value any) bool {
		state, ok := value.(*podFailureState)
		if !ok {
			return true
		}
		state.mu.Lock()
		// Keep backoff and probation for a full TTL after the later block ends.
		last := state.lastUpdated
		if state.probe.openUntil.After(last) {
			last = state.probe.openUntil
		}
		if state.request.blockedUntil.After(last) {
			last = state.request.blockedUntil
		}
		// Hold the entry lock across the age check and deletion so a
		// concurrent refresh cannot be lost. CompareAndDelete protects replacements.
		if now.Sub(last) > podBlacklistEntryTTL {
			b.removeLocked(key, state)
		} else {
			// Departed pods may never receive another probe to refresh the count.
			b.syncCountLocked(state, now)
		}
		state.mu.Unlock()
		return true
	})
}

// removeLocked detaches exactly this entry. Late writers holding its pointer
// cannot change the exclusion count after removal.
func (b *PodBlacklist) removeLocked(key any, state *podFailureState) {
	if b.pods.CompareAndDelete(key, state) {
		b.tracked.Add(-1)
		b.setExclusionsLocked(state, 0)
		state.removed = true
	}
}
