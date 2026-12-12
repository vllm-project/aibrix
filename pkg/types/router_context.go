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

package types

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

var (
	// trackerKeyNonceBase/Seq produce the per-request suffix for TrackerKey. See newTrackerKey.
	trackerKeyNonceBase = rand.Uint32()
	trackerKeyNonceSeq  atomic.Uint32
)

// newTrackerKey derives a process-unique key for a request's gateway-internal load trackers from
// its requestID. requestID is NOT guaranteed unique: when the client sends a traceparent,
// RequestID is the 32-hex trace id, which a retrying or fan-out client reuses, so two concurrent
// requests can share it. A fixed-width nonce suffix (process-random high half, monotonic counter
// low half) makes every request distinct while keeping requestID as the human-readable, greppable
// prefix. This mirrors the engine rid hardening in algorithms/pd/engine/request_id.go.
func newTrackerKey(requestID string) string {
	return fmt.Sprintf("%s-%08x%08x", requestID, trackerKeyNonceBase, trackerKeyNonceSeq.Add(1))
}

var (
	nilPod     = &v1.Pod{}
	ErrUnknown = errors.New("unknown error")
	// ErrTargetReplicaInflightExceeded is returned through AdmitTarget when the chosen
	// target is already at its config profile's requestsInflight cap.
	ErrTargetReplicaInflightExceeded = errors.New("target replica has reached inflight limit")
)

const (
	statusInitial = iota // 0: initial state
	statusAdded          // 1: added
	statusDone           // 2: done
)

type RequestFeatures []float64

// ResolvedConfigProfile holds the resolved model config profile for a request.
// Populated from model.aibrix.ai/config annotation based on config-profile header or defaultProfile.
// Nil when no config is present;
type ResolvedConfigProfile struct {
	// LockedRoutingStrategy pins the routing strategy model-wide when set.
	// It takes precedence over the routing-strategy request header, the profile
	// RoutingStrategy and the ROUTING_ALGORITHM environment variable.
	LockedRoutingStrategy string
	// AuthoritativeRoutingPolicy records that routing diagnostics must be omitted
	// from the client response. Client routing inputs are cleared before the
	// resolved profile is stored here.
	AuthoritativeRoutingPolicy bool
	RoutingStrategy            string
	RoutingConfig              json.RawMessage
	// Routing is RoutingConfig in its typed form, parsed once when this profile
	// is resolved. Nil when the profile sets no routingConfig or it does not
	// parse; routingalgorithms.ResolveRoutingOverrides turns it into the
	// request's concrete overrides.
	Routing *RoutingConfig
	// ProfileName is the name of the profile the request resolved to, empty when no
	// profile was resolved. enforceModelRPS keeps one counter per model and ProfileName.
	ProfileName string
	// RequestsPerSecond is the profile's request-rate limit enforced by enforceModelRPS,
	// resolved from the profile's requestsPerSecond or from its requestsPerSecondPerReplica
	// (which takes precedence and scales it by the model's current routable replica count).
	// Zero means unset/unlimited.
	RequestsPerSecond int64
	// RateWindowSeconds is the window size, in seconds, that RequestsPerSecond is enforced
	// over. Defaults to a 1s window (0 or 1 both mean "1s") when unset; set above 1 for
	// sub-1 RPS values expressed as "1 request every N seconds".
	RateWindowSeconds int64
	// RequestsInflight is the maximum number of concurrent (in-flight) requests allowed on
	// a single replica, enforced per pod rather than as an aggregate. Zero means unset.
	RequestsInflight int64
	// TTFTThresholdS is the per-model time-to-first-token threshold in seconds, resolved
	// from the profile's ttftThresholdS. Zero means unset, in which case the response-body
	// path keeps using the process-wide AIBRIX_TTFT_THRESHOLD_S default.
	TTFTThresholdS int64
}

// RoutingAlgorithm defines the routing algorithms
type RoutingAlgorithm string

// Polarity indicates whether a higher or lower score is better for a routing strategy
type Polarity int

const (
	PolarityLeast Polarity = iota // Lower score is better
	PolarityMost                  // Higher score is better
)

// PodScorer defines the interface for strategies that support batch soft-scoring
type PodScorer interface {
	ScoreAll(ctx *RoutingContext, readyPodList PodList) (scores []float64, scored []bool, err error)
	Polarity() Polarity
}

// PostRouteUpdater defines the interface for strategies that need to update
// internal state after a target pod has been selected.
// readyPodList may wrap a shared read-only snapshot (for example on the
// single-candidate fast path); implementations must not mutate or append to it.
type PostRouteUpdater interface {
	PostRouteUpdate(ctx *RoutingContext, readyPodList PodList, targetPod *v1.Pod) error
}

// RoutingContext encapsulates the context information required for routing.
// It can be extended with more fields as needed in the future.
type RoutingContext struct {
	context.Context
	Algorithm RoutingAlgorithm
	// ResolvedStrategy is the actual multi-strategy composite RouterManager.Select
	// constructed for this request, including the silent load-balance/least-request-top-k
	// auto-blend when one was added (see appendLoadBalanceBlend) -- e.g.
	// "least-kv-cache,load-balance:1,least-request-top-k:1" for a plain "least-kv-cache"
	// Algorithm. Equal to string(Algorithm) when nothing was blended in, and empty until
	// Select runs (RouterNotSet requests, or a request that errors before selectTargetPod).
	// Algorithm itself is never rewritten to this -- headers, Validate(), and error
	// messages must keep reflecting exactly what the caller asked for.
	ResolvedStrategy string
	Model            string
	// BaseModel is the served base-model name when Model is a LoRA adapter.
	// Empty for base-model requests.
	BaseModel string
	Engine    string
	// Canary records that the request asked for canary routing
	// (x-aibrix-canary: true) while canary routing is enabled on this gateway.
	// The gateway then routes it against canary pods only, and never falls back
	// to production pods.
	Canary    bool
	Stream    bool
	Message   string
	RequestID string
	// trackerKey is a process-unique key for this request's gateway-internal PD load trackers.
	// Unlike RequestID (which equals the client traceparent trace id when one is sent), it is
	// always unique, so a shared trace id cannot collide one request's load accounting with
	// another's. Set once in reset; read via TrackerKey.
	trackerKey     string
	User           *string
	Span           trace.Span // record attrs for main span
	RequestTime    time.Time  // Time when the routing context is created.
	RequestEndTime time.Time  // Time when the routing is done and sent to inference engine.
	PendingLoad    float64    // Normalized pending load of request, available after AddRequestCount call. See cache.PendingLoadProvider
	TraceTerm      int64      // Trace term identifier, available after AddRequestCount call.
	// Deprecated: use GetRoutingDelay instead; RoutedTime is written without
	// synchronization in SetTargetPod and kept only for struct compatibility.
	RoutedTime       time.Time
	routedDelayNanos atomic.Int64 // Encoded routing delay: 0 = unset, v > 0 = time.Duration(v - 1).

	// N and BestOf capture the request's optional candidate-count parameters (`n`,
	// `best_of`) for text-generation endpoints, or 0 when omitted/invalid.
	N      int
	BestOf int

	// RespError is true when upstream response headers or response-body processing
	// failed. Kept on RoutingContext (in addition to gateway-private
	// processState.isRespError) because cache/RequestTracker callbacks such as
	// DoneRequestTrace only receive *RoutingContext, and body-phase errors after
	// 200 headers (malformed SSE, fake-200 error payloads) set RespError without
	// flipping processState.isRespError.
	RespError bool

	// PrefixMatchText is the prefix-match key prefix-matching policies hash: the
	// prompt fields of a JSON body as canonical text (util.PromptText.Key). The gateway
	// sets it for every JSON request, alongside Message, which holds the same prompt as
	// plain text (util.PromptText.Plain) for prompt-size estimates. Both are empty for a
	// multipart upload or a body with no prompt text. Read it through PrefixText, which
	// falls back to Message when it is empty.
	PrefixMatchText string

	ReqHeaders map[string]string
	// ReqBody holds the request body bytes received from Envoy (initialized via
	// InitReqBody in HandleRequestBody). Any gateway stage that modifies the
	// forwarded request body must update it via SetReqBody so HandleRequestBody
	// emits a BodyMutation; leaving it unmodified lets Envoy forward its
	// buffered body without an extra gRPC echo.
	ReqBody          []byte
	reqBodyMutated   bool
	ReqPath          string
	ReqConfigProfile string
	// ModelConfig is the model config JSON that discovery supplied for Model as
	// a whole (the config field of a local-mode endpoints file), or empty. The
	// gateway sets it from the cache before it resolves ConfigProfile, and
	// profile resolution reads it ahead of pod annotations.
	ModelConfig string
	// AsyncJobBackendID is the backend-private identifier used for a pinned
	// asynchronous job request. It is retained only for the lifetime of this
	// routing context so gateway error processing can replace it with the public
	// ID in an upstream error body.
	AsyncJobBackendID string

	PrefillStartTime time.Time // Time when prefill request is started.
	PrefillEndTime   time.Time // Time consumed during prefill.

	// FirstTokenTime records the arrival time of the first response body chunk.
	// Used to compute TTFT/KV-transfer time for streaming responses, where
	// request_end metrics are only emitted on the final chunk.
	FirstTokenTime time.Time

	// RespHeaders holds response headers that the router intends to set.
	// These are typically used to propagate control information back to the client,
	// such as session affinity id.
	// The router implementation (e.g., sessionAffinityRouter) may populate this field
	// during the Route() call.
	RespHeaders map[string]string

	// ConfigProfile holds the resolved model config profile for this request.
	// Set in HandleRequestBody from ModelConfig, or else the
	// model.aibrix.ai/config pod annotation, based on the config-profile
	// header. Nil when no config is present.
	ConfigProfile *ResolvedConfigProfile

	// ReplicaInflightAdmitted tells request tracking to skip its Redis increment and keep the
	// completion decrement. The gateway's replica-inflight admission check (enforceReplicaInflight,
	// backed by cache.Store.AdmitPodRunningRequest) sets it once it has admitted this request
	// and this gateway's own +1 was confirmed, or may already be applied, on the target pod's
	// cross-gateway running-requests counter. Consumers that also increment
	// that counter (addPodStats) must check this first and skip their own increment, or the
	// pod's count would be inflated by an extra, never-decremented +1 for this request.
	ReplicaInflightAdmitted bool
	// ReplicaInflightChecked records that the replica-inflight admission already ran for this
	// request, through AdmitTarget, before the router returned its target. The gateway's
	// post-routing check (enforceReplicaInflight) must then not admit the request a second time.
	ReplicaInflightChecked bool
	// ReplicaInflightReserved tells request tracking to skip its local running-requests
	// increment: the admission check (cache.Store.AdmitPodRunningRequest) already claimed
	// this request's slot on the target pod's local counter before its Redis round trip,
	// so that a concurrent admission's Redis-unavailable fallback could not admit a second
	// request past the cap while neither request's increment had landed. Consumers that
	// also increment the local counter (addPodStats) must check this first and skip their
	// own increment, or the pod's count would be inflated by one extra, never-matched +1
	// per admitted request. Set together with ReplicaInflightAdmitted whenever admission
	// admitted the request; a request that failed open (pod missing from the cache) holds
	// no reservation and leaves it false, so tracking behaves exactly as it did before.
	// Stamped by the cache, which owns reservation bookkeeping -- do not set it by hand
	// except to simulate a completed admission in tests.
	ReplicaInflightReserved bool
	// ReplicaInflightReservedGen is the statsGeneration of the cache pod object on which
	// ReplicaInflightReserved's slot was claimed. addPodStats uses it to detect a
	// delete/re-add flap between admission and tracking: if the request ends up being
	// tracked under a different generation (resumed-generation re-adds recreate the
	// counter from the deleted pod's snapshot, which already carries the reservation, so
	// there the reservation and the skip stay in sync; fresh-generation objects never
	// saw the claim), skipping would leave the new counter permanently one short of
	// reality, so such a request is tracked with a normal increment instead.
	// 0 means no reservation was claimed on any generation-identified object.
	ReplicaInflightReservedGen int64

	// targetAdmitter is the gateway's replica-inflight admission, installed for routers that
	// start work on a request's behalf before returning its target. See AdmitTarget.
	targetAdmitter func(pod *v1.Pod) error

	targetPodSet chan struct{}
	targetPod    atomic.Pointer[v1.Pod]
	targetPort   atomic.Int32
	lastError    atomic.Pointer[error]

	// routingOverrides holds the resolved routing overrides of this request's
	// model config profile. The gateway's routing entry resolves them once per
	// request so every strategy on the routing path reads the same validated
	// values. Nil when the profile sets none, and reads then fall back to the
	// process defaults. Written on the request goroutine before routing starts
	// and read by that same goroutine, so no atomic is needed here (the PD leg
	// keeps one for the async prefill and abort paths).
	routingOverrides *RoutingOverrides
	// runningRequests holds the running-request counts read during the current routing
	// decision, shared by every reader in it. Nil outside a decision. See RunningRequests.
	runningRequests   atomic.Pointer[runningRequestsSnapshot]
	seededPrefixMatch atomic.Pointer[SeededPrefixMatch]
	// trustedPolicyAttributes contains request policy inputs populated by trusted
	// in-process producers. External routers must still apply their operator
	// allowlist before serializing any entry.
	trustedPolicyAttributes map[string]string
	tokens                  []int           // Cache of tokenized prompts
	prefixTokens            []byte          // Cache of the prefix-cache router's tokens, see PrefixTokens
	predictor               OutputPredictor // OutputPredictor gained from cache
	statsUpdated            int32           // Use to flag if in-memory realtime statistics has been updated for the request.
	statsMu                 sync.Mutex      // Held by WithStatsUpdate; reused across pool tenants, not reset.
	traceAdded              int32           // Use to flag if trace has been added to cache

	predictedOutputTokens int
	hasOutputPrediction   bool

	// pdLeg holds the prefill/decode leg state of the current incarnation of
	// this request. It is a separate heap object, replaced wholesale on reset,
	// because the async prefill leg outlives the client stream and must not
	// report onto whichever request next takes this pooled object. See
	// PDLegState.
	pdLeg atomic.Pointer[PDLegState]

	// Fields for unit tests
	debugDelay time.Duration
}

var requestPool = sync.Pool{
	New: func() any { return &RoutingContext{} },
}

// NewContext gets a RoutingContext with current RoutingAlgorithm.
func (alg RoutingAlgorithm) NewContext(ctx context.Context, model, message, requestID, user string) *RoutingContext {
	request := requestPool.Get().(*RoutingContext)
	request.reset(ctx, alg, model, message, requestID, user)
	return request
}

// NewRoutingContext gets a RoutingContext from a context pool.
func NewRoutingContext(ctx context.Context, algorithms RoutingAlgorithm, model, message, requestID, user string) *RoutingContext {
	request := requestPool.Get().(*RoutingContext)
	request.reset(ctx, algorithms, model, message, requestID, user)
	return request
}

// SetOutputPredictor enables RoutingContext to use existing OutputPredictor to predict output length.
// Attaching a predictor starts a new prediction for subsequent feature reads.
func (r *RoutingContext) SetOutputPredictor(predictor OutputPredictor) (old OutputPredictor) {
	old = r.predictor
	r.predictor = predictor
	r.predictedOutputTokens = 0
	r.hasOutputPrediction = false
	return
}

// Delete resolves all waiting TargetPod() calls and releases the RoutingContext to the pool.
func (r *RoutingContext) Delete() {
	r.SetTargetPod(nil) // Unblock waiting TargetPod() call
	if r.targetPodSet != nil {
		// Wait for any concurrent SetTargetPod that won the CAS to finish
		// publishing RoutedTime and routedDelayNanos before recycling to the pool.
		<-r.targetPodSet
	}
	requestPool.Put(r)
}

// Elapsed returns the elapsed time since the request was created.
func (r *RoutingContext) Elapsed(currentTime time.Time) time.Duration {
	return currentTime.Sub(r.RequestTime)
}

// PrefixText returns the text prefix-matching policies should hash: PrefixMatchText
// when set, Message otherwise.
func (r *RoutingContext) PrefixText() string {
	if r.PrefixMatchText != "" {
		return r.PrefixMatchText
	}
	return r.Message
}

// SetTrustedPolicyAttribute records a policy attribute produced by trusted
// Gateway code. It is intentionally separate from ReqHeaders so external
// routing can never treat arbitrary client headers as trusted policy input.
func (r *RoutingContext) SetTrustedPolicyAttribute(key, value string) {
	if r.trustedPolicyAttributes == nil {
		r.trustedPolicyAttributes = make(map[string]string)
	}
	r.trustedPolicyAttributes[key] = value
}

// TrustedPolicyAttributes returns a defensive copy containing only allowlisted
// names. An empty result is returned when no trusted producer populated a name.
func (r *RoutingContext) TrustedPolicyAttributes(allowlist []string) map[string]string {
	attributes := make(map[string]string)
	for _, key := range allowlist {
		if value, ok := r.trustedPolicyAttributes[key]; ok {
			attributes[key] = value
		}
	}
	return attributes
}

// PromptTokens returns the tokenized prompt of the request.
func (r *RoutingContext) PromptTokens() ([]int, error) {
	if r.tokens == nil {
		var err error
		r.tokens, err = utils.TokenizeInputText(r.Message)
		if err != nil {
			return nil, err
		}
	}
	return r.tokens, nil
}

// PrefixTokens returns the tokens stored by SetPrefixTokens. A blended route
// scores, routes and indexes one request through the prefix-cache router, and
// every step needs the same tokens.
func (r *RoutingContext) PrefixTokens() []byte {
	return r.prefixTokens
}

func (r *RoutingContext) SetPrefixTokens(tokens []byte) {
	// A new tokenization invalidates any match computed from the previous tokens.
	r.SetSeededPrefixMatch(nil)
	r.prefixTokens = tokens
}

// PromptLength returns the length of the prompt of the request.
func (r *RoutingContext) PromptLength() (int, error) {
	tokens, err := r.PromptTokens()
	if err != nil {
		return 0, err
	}
	return len(tokens), nil
}

// TokenLength returns one sampled output length until the predictor or request is reset.
func (r *RoutingContext) TokenLength() (int, error) {
	promptLen, err := r.PromptLength()
	if err != nil {
		return 0, err
	}

	if r.predictor == nil {
		return 0, fmt.Errorf("output predictor not set")
	}

	// Keep the sampled workload stable while the queue and candidate profiles
	// evaluate this request. Resampling would compare different workloads.
	if !r.hasOutputPrediction {
		r.predictedOutputTokens = r.predictor.Predict(promptLen)
		r.hasOutputPrediction = true
	}
	return r.predictedOutputTokens, nil
}

// Features returns the features corresponding to the request.
// The feature of a request is defined by the output length and prompt length.
func (r *RoutingContext) Features() (RequestFeatures, error) {
	promptLen, err := r.PromptLength()
	if err != nil {
		return nil, err
	}

	outputLen, err := r.TokenLength()
	if err != nil {
		return nil, err
	}

	return RequestFeatures{float64(outputLen), float64(promptLen)}, nil
}

// SetTargetAdmitter installs the gateway's replica-inflight admission, which AdmitTarget runs.
func (r *RoutingContext) SetTargetAdmitter(admit func(pod *v1.Pod) error) {
	r.targetAdmitter = admit
}

// AdmitTarget admits pod as this request's target against the gateway's per-replica
// in-flight cap, and returns nil when no admission is installed. A router that starts work
// or records state on the request's behalf before it returns (the PD prefill leg, a
// prefix-cache index entry) calls it as soon as the target is chosen, so a request the
// target has no room for is rejected before any of that happens. The error wraps
// ErrTargetReplicaInflightExceeded when the target is full.
func (r *RoutingContext) AdmitTarget(pod *v1.Pod) error {
	if r.targetAdmitter == nil {
		return nil
	}
	return r.targetAdmitter(pod)
}

// SetTargetPod sets the target pod of the routing context. All routers call this to set the target pod.
func (r *RoutingContext) SetTargetPod(pod *v1.Pod) {
	if r.targetPod.CompareAndSwap(nilPod, pod) { // Use CompareAndSwap to ensure close channel only once
		now := time.Now()
		r.RoutedTime = now
		var delay time.Duration
		if !r.RequestTime.IsZero() {
			delay = now.Sub(r.RequestTime)
			if delay < 0 {
				delay = 0
			} else if delay == math.MaxInt64 {
				delay = math.MaxInt64 - 1
			}
		}
		r.routedDelayNanos.Store(int64(delay) + 1)
		close(r.targetPodSet)
	}
}

// SetError sets the error of the routing context asynchronously.
// Do not call this function from synchronize routers. Asynchronize routers call this to set an error.
func (r *RoutingContext) SetError(err error) {
	if err == nil {
		r.lastError.Store(&ErrUnknown)
	} else {
		r.lastError.Store(&err)
	}
	r.SetTargetPod(nil)
}

// TargetPod returns the routing target pod of the request.
// TargetPod blocks until the target pod is set or an error is set.
func (r *RoutingContext) TargetPod() *v1.Pod {
	targetPod := r.targetPod.Load()
	if targetPod == nilPod {
		r.debugWait()
		select {
		case <-r.Done():
			r.SetError(r.Err())
		case <-r.targetPodSet: // No blocking if targetPod is set after last "targetPod == nil"
		}
	}
	if r.targetPodSet != nil {
		// Synchronize with SetTargetPod so RoutedTime and routedDelayNanos are
		// visible once TargetPod returns even on the fast path or CAS-loss path.
		<-r.targetPodSet
	}
	return r.targetPod.Load()
}

func (r *RoutingContext) TargetPort() int {
	return int(r.targetPort.Load())
}

func (r *RoutingContext) SetTargetPort(port int) {
	r.targetPort.Store(int32(port))
}

// GetError returns the error of the routing context.
func (r *RoutingContext) GetError() error {
	if r.TargetPod() == nil {
		return r.getError()
	}
	return nil
}

// TargetAddress returns the routing target address of the request.
func (r *RoutingContext) TargetAddress() string {
	pod := r.TargetPod()
	if pod == nil {
		return ""
	}

	port := r.TargetPort()
	if port != 0 {
		return r.targetAddressWithPort(pod.Status.PodIP, port)
	}
	return r.targetAddress(r.TargetPod())
}

// HasRouted returns true if the request has been routed or an error has been set.
func (r *RoutingContext) HasRouted() bool {
	pod := r.targetPod.Load()
	return pod != nilPod && pod != nil
}

// HasError returns true if the request has an error.
func (r *RoutingContext) HasError() bool {
	pod := r.targetPod.Load()
	return pod == nil && r.getError() != nil
}

// CanAddStats returns true if the first time trying update in-memory realtime statistics.
func (r *RoutingContext) CanAddStats() bool {
	return atomic.CompareAndSwapInt32(&r.statsUpdated, statusInitial, statusAdded)
}

// StatsAdded reports whether request tracking has already added this request's
// realtime in-memory statistics (addPodStats has run or is running).
func (r *RoutingContext) StatsAdded() bool {
	return atomic.LoadInt32(&r.statsUpdated) != statusInitial
}

// WithStatsUpdate runs fn while holding the request's statistics lock, so a caller that
// loses CanAddStats inside fn returns only after the winner's update has finished.
func (r *RoutingContext) WithStatsUpdate(fn func()) {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	fn()
}

func (r *RoutingContext) CanDoneStats() bool {
	return atomic.CompareAndSwapInt32(&r.statsUpdated, statusAdded, statusDone)
}

// CanAddTrace returns true if the first time trying add trace to cache.
func (r *RoutingContext) CanAddTrace() bool {
	return atomic.CompareAndSwapInt32(&r.traceAdded, statusInitial, statusAdded)
}

// CanDoneTrace returns true only the first time a request finishes its trace
// bookkeeping. It pairs with CanAddTrace: the model-level pendingRequests
// counter is incremented once under CanAddTrace, so it must be decremented
// exactly once here, even though several completion paths (response headers,
// response body and the receive-error exits) may all call into DoneRequest*.
func (r *RoutingContext) CanDoneTrace() bool {
	return atomic.CompareAndSwapInt32(&r.traceAdded, statusAdded, statusDone)
}

// GetRoutingDelay returns the time duration used for routing the request.
// Returns 0 if routing did not complete (e.g., prefill failure before SetTargetPod was called).
func (r *RoutingContext) GetRoutingDelay() time.Duration {
	if r == nil {
		return 0
	}
	if encoded := r.routedDelayNanos.Load(); encoded > 0 {
		return time.Duration(encoded - 1)
	}
	// Contexts initialized by NewRoutingContext/reset publish routing delay via
	// routedDelayNanos; avoid reading RoutedTime there so concurrent SetTargetPod
	// cannot race with GetRoutingDelay.
	if r.targetPodSet != nil {
		return 0
	}
	if r.RoutedTime.IsZero() {
		return 0
	}
	if d := r.RoutedTime.Sub(r.RequestTime); d > 0 {
		return d
	}
	return 0
}

func (r *RoutingContext) targetAddress(pod *v1.Pod) string {
	return PodTargetAddress(pod, r.Model, r.RequestID)
}

// PodTargetAddress is the ip:port at which pod serves model, or "" when the pod
// is not yet routable for it. It is what RoutingContext.TargetAddress resolves
// to, exposed so background work can reach a pod exactly as a request would.
// requestID only tags log lines.
func PodTargetAddress(pod *v1.Pod, model, requestID string) string {
	if port, ok := utils.ModelClaimPortForPod(pod, model); ok {
		if port > 0 {
			return fmt.Sprintf("%v:%v", pod.Status.PodIP, port)
		}
		// Known ModelClaim model that is not yet routable (port 0). Do not fall
		// back to the default deployment port on this warm pool pod.
		return ""
	}
	return fmt.Sprintf("%v:%v", pod.Status.PodIP, utils.GetModelPortForPod(requestID, pod))
}

func (r *RoutingContext) targetAddressWithPort(podIP string, port int) string {
	return fmt.Sprintf("%v:%v", podIP, port)
}

// MetricModel returns the model name to emit on gateway metrics.
// For a LoRA request this is the attached base model; otherwise the requested name.
func (r *RoutingContext) MetricModel() string {
	if r == nil {
		return ""
	}
	if r.BaseModel != "" {
		return r.BaseModel
	}
	return r.Model
}

// MetricLoraAdapter returns the adapter name for gateway metrics.
// Empty for base-model requests.
func (r *RoutingContext) MetricLoraAdapter() string {
	if r == nil || r.BaseModel == "" || r.BaseModel == r.Model {
		return ""
	}
	return r.Model
}

func (r *RoutingContext) getError() (err error) {
	errAddr := r.lastError.Load()
	if errAddr != nil {
		return *errAddr
	}
	return
}

func (r *RoutingContext) reset(ctx context.Context, algorithms RoutingAlgorithm, model, message, requestID, user string) {
	r.Context = ctx
	r.Algorithm = algorithms
	// Select sets this only on success, so a pooled context must not hand the previous
	// request's composite to one that never reaches Select.
	r.ResolvedStrategy = ""
	r.Model = model
	r.BaseModel = ""
	r.Engine = ""
	r.Canary = false
	r.Stream = false
	r.Message = message
	r.PrefixMatchText = ""
	r.RequestID = requestID
	// Mint a process-unique tracker key from the (now final) requestID. Done here, after
	// RequestID is set and on every pool reuse, so each request gets its own key.
	r.trackerKey = newTrackerKey(requestID)
	if user != "" {
		r.User = &user
	} else {
		r.User = nil
	}
	r.RequestTime = time.Now()
	r.RequestEndTime = time.Time{}
	r.PendingLoad = 0
	r.TraceTerm = 0

	r.ReqHeaders = map[string]string{}
	r.ReqPath = ""
	r.ReqConfigProfile = ""
	r.ModelConfig = ""
	r.ReqBody = []byte{}
	r.reqBodyMutated = false
	r.AsyncJobBackendID = ""
	r.PrefillStartTime = time.Time{}
	r.PrefillEndTime = time.Time{}
	r.FirstTokenTime = time.Time{}
	r.RoutedTime = time.Time{}
	r.routedDelayNanos.Store(0)
	r.N = 0
	r.BestOf = 0
	r.RespError = false

	r.Span = nil
	r.RespHeaders = map[string]string{}
	r.ConfigProfile = nil
	// The profile is gone, so the overrides derived from it must go too: a
	// pooled context handed to the next request would otherwise steer models
	// the new profile never configured (ResolveRoutingOverrides sets them once
	// per request, and a request without a profile leaves them unset).
	r.ClearRoutingOverrides()
	r.StopRunningRequestsSnapshot()
	r.SetSeededPrefixMatch(nil)
	clear(r.trustedPolicyAttributes)
	r.ReplicaInflightAdmitted = false
	r.ReplicaInflightChecked = false
	r.ReplicaInflightReserved = false
	r.ReplicaInflightReservedGen = 0
	r.targetAdmitter = nil
	r.targetPodSet = make(chan struct{}) // Initialize channel
	r.targetPod.Store(nilPod)
	r.targetPort.Store(0)
	r.lastError.Store(nil)
	// debugDelay will be reset by tests.
	r.tokens = nil
	r.prefixTokens = nil
	r.predictor = nil
	r.predictedOutputTokens = 0
	r.hasOutputPrediction = false
	r.statsUpdated = statusInitial
	r.traceAdded = statusInitial
	// A fresh leg per incarnation: any prefill goroutine still holding the
	// previous one can then only mutate an object nothing reads any more.
	//
	// The retired leg is deliberately not cancelled here. Its decode abort is
	// exactly the work that has to outlive the client stream, and this object
	// can be handed to a new request microseconds after that stream ended, so
	// cancelling on reuse would routinely kill the abort that fail-fast exists
	// to send. It stops on its own: both the abort POST and the retry delay
	// are bounded, and the goroutine releases the leg's abort context when it
	// exits (PDLegState.FinishDecodeAbort).
	r.pdLeg.Store(newPDLegState())
}

// TrackerKey returns a process-unique key for this request's gateway-internal PD load trackers
// (the prefill/decode request trackers, the token-load ledger and the prefix credits). Callers
// must key those maps by this, not by RequestID: RequestID equals the client traceparent trace
// id when one is sent, so concurrent or retried requests can share it and corrupt one pod's load
// accounting. RequestID stays the client-facing/propagated id for logs, headers and the engine rid.
//
// It is valid only on a context built via NewRoutingContext (which mints the key in reset). A
// bare &RoutingContext{} -- e.g. the model-less contexts the metrics helpers construct -- has an
// empty key, which is unsafe to use as a tracker key; those contexts never reach the trackers.
func (r *RoutingContext) TrackerKey() string {
	return r.trackerKey
}

// InitReqBody stores the original request body received from Envoy and clears
// the mutated flag. Gateway stages that rewrite the forwarded body must call
// SetReqBody instead.
func (r *RoutingContext) InitReqBody(body []byte) {
	r.ReqBody = body
	r.reqBodyMutated = false
}

// SetReqBody replaces ReqBody and marks it as modified so the gateway emits a
// BodyMutation when forwarding the request upstream.
func (r *RoutingContext) SetReqBody(body []byte) {
	r.ReqBody = body
	r.reqBodyMutated = true
}

// ReqBodyMutated reports whether any gateway stage modified ReqBody via
// SetReqBody since InitReqBody or reset.
func (r *RoutingContext) ReqBodyMutated() bool {
	return r.reqBodyMutated
}

func (r *RoutingContext) debugWait() {
	if r.debugDelay > 0 {
		time.Sleep(r.debugDelay)
	}
}
