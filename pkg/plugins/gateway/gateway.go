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

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/config"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	pdrouter "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/router"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/asyncjob"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/auth"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/blacklist"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/modelclaim"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/telemetry"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayapi "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

const (
	metricHeaderErr    = "metric-header-err"
	gatewayRespBody    = "gateway_rsp_body"
	gatewayRespHeaders = "gateway_rsp_headers"
	gatewayReqBody     = "gateway_req_body"
	// Keep error normalization bounded even when an upstream emits a large body.
	maxUpstreamErrorBodySize = 64 * 1024
	defaultHTTPRouteCacheTTL = 30 * time.Second
	defaultHTTPRouteErrorTTL = 2 * time.Second
	httpRouteLookupTimeout   = 5 * time.Second
	envHTTPRouteCacheTTL     = "AIBRIX_HTTPROUTE_CACHE_TTL"
)

type httpRouteCacheEntry struct {
	err       error
	expiresAt time.Time
}

type Server struct {
	redisClient         *redis.Client
	ratelimiter         ratelimiter.RateLimiter
	modelRateLimiter    ratelimiter.RateLimiter
	disableRateLimiting bool
	priorityTier        bool
	// canaryRouting enables the x-aibrix-canary contract: canary requests are
	// routed only to pods labeled model.aibrix.ai/canary=true. Off by default.
	canaryRouting       bool
	apiKeyAuth          *auth.APIKeyAuthConfig
	client              kubernetes.Interface
	gatewayClient       gatewayapi.Interface
	gatewayNamespace    string
	requestCountTracker map[string]int
	cache               cache.Cache
	modelListMode       ModelListMode
	verifyModelList     bool
	routerManager       *routing.RouterManager
	inFlightObserver    func(int)
	wakeRequester       modelclaim.ModelWakeRequester
	httpServer          *http.Server
	httprouteCache      sync.Map
	httprouteCacheTTL   time.Duration
	httprouteErrorTTL   time.Duration
	httprouteSFGroup    singleflight.Group
	// httprouteStaleLogged maps model -> last HTTPRoute generation logged as stale.
	httprouteStaleLogged sync.Map
	// asyncJobs resolves the public job ids handed out for asynchronous APIs
	// (currently vLLM-Omni's Videos API) back to the pod that owns the job. It
	// reads and writes its store directly on every operation: there is no
	// per-replica job cache, so any replica can answer a follow-up for a job
	// another replica created, with no reconciliation window. Built lazily by
	// asyncJobRegistry() when not injected.
	asyncJobs     asyncjob.AsyncJobRegistry
	asyncJobsOnce sync.Once
	// videoCompensatingDeleteClient sends best-effort DELETE requests to the
	// creating pod when async video job registration fails. Nil falls back to
	// defaultVideoCompensatingDeleteClient.
	videoCompensatingDeleteClient *http.Client
	// videoCompensatingDeleteTimeout overrides the per-attempt deadline for
	// compensating DELETE calls when positive.
	videoCompensatingDeleteTimeout time.Duration
	// encodeExecutor runs the encode stage for E+PD rolesets. nil skips it.
	encodeExecutor *encode.Executor
	// podBlacklist is the per-pod exclusion list (probe sweep, load-outlier flag,
	// flaky re-add, upstream failure statuses) that selectTargetPod consults before routing (see the blacklist package). Its
	// zero value is ready to use.
	podBlacklist blacklist.PodBlacklist
	// allBlacklistedLog throttles the "every ready pod is blacklisted" line per model.
	allBlacklistedLog allBlacklistedLogThrottle
	// perfCollector is the optional strategy-independent Phase 0 performance
	// telemetry collector. Nil when AIBRIX_PERF_COLLECTOR_ENABLED is false.
	perfCollector *telemetry.PerformanceCollector
	// Broadcast channel for server-initiated shutdown
	shutdownCh   <-chan struct{}
	shutdown     chan struct{}
	shutdownOnce sync.Once
}

// HasRequestBuffers is a test-observation API: it reports whether an in-flight
// request retains state in the request buffer, the stream buffer or the running
// stream usage. sync.Map makes the point-in-time lookup safe concurrently with
// Process cleanup; callers should invoke it after Process returns when asserting
// terminal cleanup.
func HasRequestBuffers(requestID string) bool {
	_, requestPresent := requestBuffers.Load(requestID)
	_, streamPresent := streamBuffers.Load(requestID)
	_, usagePresent := streamUsage.Load(requestID)
	return requestPresent || streamPresent || usagePresent
}

// recvResult is one (message, error) pair produced by a stream's srv.Recv().
type recvResult struct {
	req *extProcPb.ProcessingRequest
	err error
}

type processState struct {
	ctx                context.Context
	requestID          string
	user               utils.User
	rpm                int64
	traceTerm          int64
	respErrorCode      int
	respErrorBody      []byte
	respErrorTruncated bool
	model              string
	metricLabel        string
	routerCtx          *types.RoutingContext
	lastRespHeaders    []*configPb.HeaderValueOption
	stream             bool
	isRespError        bool
	isGatewayRspDone   bool // A response outcome was recorded, including an ImmediateResponse failure.
	completed          bool
	trackedModel       string
	arrivalRecorded    bool
	arrivedModel       string
	arrivedLoraAdapter string
	completionStatus   telemetry.CompletionStatus
	tokenPresence      tokenPresence
	perfRecorded       bool
	// recvCh carries the result of the srv.Recv() this stream already has in
	// flight. It is kept across processOnce calls because a call can return
	// without consuming its message (PD fail-fast), and ext_proc requires that
	// exactly one Recv be outstanding on a stream at a time.
	recvCh chan recvResult
	// prefillFailFastDone records that the PD prefill failure has been handled
	// - not merely that the wakeup fired. The wakeup is a closed channel,
	// which stays ready forever, so the loop must stop selecting on it once it
	// has decided what to do, or a failure it deliberately ignored
	// (bad_response) would spin. Until then it stays armed, so a wakeup that
	// loses the tie to a message Envoy is waiting on fires again next time
	// round.
	prefillFailFastDone bool
	requestDone         sync.Once
	rootSpan            trace.Span // main span
	inferenceSpan       trace.Span // inference start to request completion
	firstRespSpan       trace.Span // inference start to first response body chunk
	toLastRespSpan      trace.Span // first response body chunk to stream completion

	// prefillSucceededSeen records that the PD prefill-success wakeup has been
	// observed. Same closed-channel hazard as prefillFailFastDone: the edge is
	// only needed to make the loop arm its decode watchdog once, after which
	// the success is readable from the leg's timestamp.
	prefillSucceededSeen bool
	// watchdog is the stream's one-shot decode watchdog timer, re-armed on
	// every pass of the loop from decodeWatchdogDeadline. Nil until a stream
	// arms one, which only an SGLang PD request ever does.
	watchdog *time.Timer
	// emptyRespBodyResp is this stream's reusable pass-through ProcessingResponse
	// for ResponseBody chunks that require no header or body mutations. Kept per
	// stream (never shared across streams) and initialized lazily on first
	// pass-through chunk.
	emptyRespBodyResp *extProcPb.ProcessingResponse
}

var podName = os.Getenv("POD_NAME")
var tracer = otel.Tracer("envoy-ext-proc-server")

func (st *processState) latchCompletionStatus(status telemetry.CompletionStatus) {
	if st.completionStatus == "" {
		st.completionStatus = status
	}
}

func (st *processState) markError() {
	st.latchCompletionStatus(telemetry.CompletionError)
}

func (st *processState) trackModelInFlight() {
	if st.model == "" || st.trackedModel == st.model {
		return
	}
	if st.trackedModel != "" {
		st.releaseModelInFlight()
	}
	st.trackedModel = st.model
	labelNames, labelValues := st.modelInFlightLabels()
	metrics.IncGaugeMetric(
		metrics.GatewayModelInFlight,
		metrics.GetMetricHelp(metrics.GatewayModelInFlight),
		labelNames,
		labelValues...,
	)
}

func (s *Server) trackModelInFlight(st *processState) {
	st.trackModelInFlight()
	if s.perfCollector != nil && st.model != "" && !st.arrivalRecorded {
		arrivedModel, arrivedLora := s.resolveArrivalModelLabels(st)
		if arrivedModel != "" {
			st.arrivedModel = arrivedModel
			st.arrivedLoraAdapter = arrivedLora
			st.arrivalRecorded = true
			s.perfCollector.RecordArrival(arrivedModel, arrivedLora)
		}
	}
}

func (s *Server) isKnownTelemetryModel(model string) bool {
	if model == "" {
		return false
	}
	if s.cache == nil {
		return true
	}
	if s.cache.HasModel(model) {
		return true
	}
	if base, ok := s.cache.ModelBaseModel(model); ok && base != "" {
		return true
	}
	if provider, ok := s.cache.(cache.ModelClaimBindingProvider); ok {
		if _, _, found := provider.ModelClaimBinding(model); found {
			return true
		}
	}
	if provider, ok := s.cache.(cache.ModelClaimStatusProvider); ok {
		if _, _, found := provider.ModelClaimStatus(model); found {
			return true
		}
	}
	return false
}

func (s *Server) resolveArrivalModelLabels(st *processState) (model, loraAdapter string) {
	if st.model == "" || !s.isKnownTelemetryModel(st.model) {
		return "", ""
	}
	if st.routerCtx != nil {
		if m := st.routerCtx.MetricModel(); m != "" {
			return m, st.routerCtx.MetricLoraAdapter()
		}
	}
	model = st.model
	// Early validation errors return before HandleRequestBody sets routerCtx.BaseModel;
	// resolve via the cache so LoRA arrival and completion labels stay conserved.
	if s.cache != nil {
		if base, ok := s.cache.ModelBaseModel(model); ok && base != "" && base != model {
			return base, model
		}
	}
	return model, ""
}

func (s *Server) recordPerfCompletionOnce(st *processState, usage TokenUsage, hasInputTokens, hasOutputTokens bool) {
	if s.perfCollector == nil || !st.arrivalRecorded || st.perfRecorded {
		return
	}
	st.perfRecorded = true

	status := st.completionStatus
	if status == "" {
		if st.isRespError || (st.routerCtx != nil && st.routerCtx.RespError) {
			status = telemetry.CompletionError
		} else if st.completed {
			status = telemetry.CompletionSuccess
		} else {
			status = telemetry.CompletionError
		}
	}

	s.perfCollector.RecordCompletion(telemetry.CompletionInput{
		RouterCtx:       st.routerCtx,
		Model:           st.arrivedModel,
		LoraAdapter:     st.arrivedLoraAdapter,
		Status:          status,
		InputTokens:     usage.PromptTokens,
		OutputTokens:    usage.CompletionTokens,
		HasInputTokens:  hasInputTokens,
		HasOutputTokens: hasOutputTokens,
	})
}

func (st *processState) releaseModelInFlight() {
	if st.trackedModel == "" {
		return
	}
	modelToRelease := st.trackedModel
	st.trackedModel = ""
	labelNames, labelValues := st.modelInFlightLabelsFor(modelToRelease)
	metrics.DecGaugeMetric(
		metrics.GatewayModelInFlight,
		metrics.GetMetricHelp(metrics.GatewayModelInFlight),
		labelNames,
		labelValues...,
	)
}

func (st *processState) modelInFlightLabels() ([]string, []string) {
	return st.modelInFlightLabelsFor(st.model)
}

func (st *processState) modelInFlightLabelsFor(model string) ([]string, []string) {
	loraAdapter := ""
	if st.routerCtx != nil {
		if m := st.routerCtx.MetricModel(); m != "" {
			model = m
		}
		loraAdapter = st.routerCtx.MetricLoraAdapter()
	}
	return []string{"gateway_pod", "model", "lora_adapter"},
		[]string{podName, model, loraAdapter}
}

// finishRequestCount and finishRequestTrace are the only production lifecycle
// completion points. A request can reach several terminal paths in quick
// succession (for example, response completion followed by EOF), so cache
// bookkeeping must be finalized exactly once while routerCtx is still owned by
// this processState.
func (s *Server) finishRequestCount(st *processState) {
	st.requestDone.Do(func() {
		if st.completed && !st.isRespError && (st.routerCtx == nil || !st.routerCtx.RespError) {
			st.latchCompletionStatus(telemetry.CompletionSuccess)
		}
		s.recordPerfCompletionOnce(st, TokenUsage{}, false, false)
		s.cache.DoneRequestCount(st.routerCtx, st.requestID, st.model, st.traceTerm)
	})
}

func (s *Server) perfPresence(st *processState) *tokenPresence {
	if s.perfCollector == nil {
		return nil
	}
	return &st.tokenPresence
}

func (s *Server) finishRequestTrace(st *processState, usage TokenUsage) {
	st.requestDone.Do(func() {
		isErr := st.isRespError || st.completionStatus == telemetry.CompletionError || (st.routerCtx != nil && st.routerCtx.RespError)
		if isErr {
			st.latchCompletionStatus(telemetry.CompletionError)
		} else {
			st.latchCompletionStatus(telemetry.CompletionSuccess)
		}
		var hasInput, hasOutput bool
		if !isErr {
			hasInput = st.tokenPresence.hasInput
			hasOutput = st.tokenPresence.hasOutput
		}
		s.recordPerfCompletionOnce(st, usage, hasInput, hasOutput)
		s.cache.DoneRequestTrace(
			st.routerCtx,
			st.requestID,
			st.model,
			usage.PromptTokens,
			usage.CompletionTokens,
			st.traceTerm,
		)
	})
}

func httpRouteCacheTTL() time.Duration {
	if v := os.Getenv(envHTTPRouteCacheTTL); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultHTTPRouteCacheTTL
}

// ModelListMode selects which models the gateway HTTP endpoint lists.
type ModelListMode string

const (
	// ModelListKnown preserves the existing behavior: every name in the cache.
	ModelListKnown ModelListMode = "known"
	// ModelListReadyPods includes names with at least one ready Pod.
	ModelListReadyPods ModelListMode = "ready-pods"
)

// ServerOptions configures optional dependencies for a Server.
type ServerOptions struct {
	Cache         cache.Cache
	RouterManager *routing.RouterManager
	// ModelListMode defaults to ModelListKnown.
	ModelListMode ModelListMode
	// VerifyModelList returns 503 when a current discovery snapshot cannot be
	// established. Off by default for compatibility.
	VerifyModelList bool
	// DisableRateLimiting disables AIBrix user and model quota enforcement while
	// leaving Redis available to other gateway features.
	DisableRateLimiting bool
	// PriorityTier forwards the tier a request declares through the
	// x-aibrix-priority-tier header as the priority on the upstream vLLM
	// request. Off by default: requests are forwarded unchanged unless a
	// deployment opts in. See util/req_priority.go.
	PriorityTier bool
	// CanaryRouting enables canary routing: a request carrying
	// x-aibrix-canary: true is routed only to pods labeled
	// model.aibrix.ai/canary=true, and gets a 503 instead of falling back to
	// production pods. Off by default, and then the header is ignored.
	CanaryRouting bool
	// InFlightObserver receives test/diagnostic lifecycle deltas (+1/-1). The
	// callback must be non-blocking and non-panicking because it runs on the
	// request processing path and is not recovered by Gateway.
	InFlightObserver func(int)
	// PerformanceCollectorConfig enables opt-in strategy-independent Phase 0
	// performance telemetry (default disabled).
	PerformanceCollectorConfig telemetry.Config
}

func NewServer(redisClient *redis.Client, client kubernetes.Interface, gatewayClient gatewayapi.Interface) *Server {
	return NewServerWithOptions(redisClient, client, gatewayClient, ServerOptions{})
}

// NewServerWithOptions constructs a Gateway server with optional dependencies.
// A supplied Cache without a RouterManager creates an isolated cache-aware
// manager; with no options, production global cache and routing behavior apply.
func NewServerWithOptions(redisClient *redis.Client, client kubernetes.Interface, gatewayClient gatewayapi.Interface, options ServerOptions) *Server {
	c := options.Cache
	if c == nil {
		var err error
		c, err = cache.Get()
		if err != nil {
			panic(err)
		}
	}
	mode := options.ModelListMode
	if mode == "" {
		mode = ModelListKnown
	}
	switch mode {
	case ModelListKnown:
	case ModelListReadyPods:
		if _, ok := c.(cache.ReadyModelCache); !ok {
			panic("ready-pods model listing requires a cache that supports ready model snapshots")
		}
	default:
		panic(fmt.Sprintf("unsupported model list mode %q", mode))
	}
	if options.VerifyModelList {
		if _, ok := c.(cache.VerifiedModelCache); !ok {
			panic("verified model listing requires a cache that supports discovery verification")
		}
	}
	var r ratelimiter.RateLimiter
	var mr ratelimiter.RateLimiter
	if redisClient != nil && !options.DisableRateLimiting {
		r = ratelimiter.NewRedisAccountRateLimiter("aibrix", redisClient, 1*time.Minute)
		mr = ratelimiter.NewRedisAccountRateLimiter("aibrix_model", redisClient, 1*time.Second)
	} else {
		r = ratelimiter.NewNoopRateLimiter()
		mr = ratelimiter.NewNoopRateLimiter()
	}

	routerManager := options.RouterManager
	if routerManager == nil {
		if options.Cache != nil {
			routerManager = routing.NewRouterManagerWithCache(c)
		} else {
			routerManager = routing.DefaultRouterManager()
		}
	}
	// Init constructs every registered router; it runs once, for whichever
	// manager the server uses.
	routerManager.Init()
	if err := routerManager.InitializationError(routing.RouterExternal); err != nil && !errors.Is(err, routing.ErrExternalRouterDisabled) {
		panic(fmt.Errorf("invalid external router configuration: %w", err))
	}

	shutdown := make(chan struct{})
	s := &Server{
		redisClient:         redisClient,
		ratelimiter:         r,
		modelRateLimiter:    mr,
		disableRateLimiting: options.DisableRateLimiting,
		priorityTier:        options.PriorityTier,
		canaryRouting:       options.CanaryRouting,
		apiKeyAuth:          auth.LoadAPIKeyAuthConfig(),
		client:              client,
		gatewayClient:       gatewayClient,
		gatewayNamespace:    config.LoadGatewayNamespace(),
		requestCountTracker: map[string]int{},
		cache:               c,
		modelListMode:       mode,
		verifyModelList:     options.VerifyModelList,
		routerManager:       routerManager,
		inFlightObserver:    options.InFlightObserver,
		wakeRequester:       modelclaim.NewRuntimeModelWakeRequester(nil, modelclaim.DefaultModelClaimRuntimePort, client),
		httprouteCacheTTL:   httpRouteCacheTTL(),
		httprouteErrorTTL:   defaultHTTPRouteErrorTTL,
		encodeExecutor:      newEncodeExecutor(),
		perfCollector:       telemetry.NewPerformanceCollector(options.PerformanceCollectorConfig, c),
		shutdownCh:          shutdown,
		shutdown:            shutdown,
	}
	klog.InfoS("HTTPRoute lookup namespace configured", "namespace", s.gatewayNamespace)
	s.asyncJobs = asyncjob.NewAsyncJobRegistryForClient(redisClient, c)
	s.startBlacklistSweeps(shutdown)
	if sar, err := routerManager.Lookup(routing.RouterSessionAffinity); err == nil {
		if rb, ok := sar.(routing.RedisBackedRouter); ok {
			rb.Start(shutdown, redisClient)
		}
	}
	s.registerPodLifecycle()
	s.registerPodQuarantine()
	return s
}

// asyncJobRegistry returns the Server's registry, building it on first use. The
// lazy path exists for Servers assembled as struct literals (tests, and any
// caller that does not go through NewServerWithOptions).
func (s *Server) asyncJobRegistry() asyncjob.AsyncJobRegistry {
	s.asyncJobsOnce.Do(func() {
		if s.asyncJobs == nil {
			s.asyncJobs = asyncjob.NewAsyncJobRegistryForClient(s.redisClient, s.cache)
		}
	})
	return s.asyncJobs
}

func (s *Server) Process(srv extProcPb.ExternalProcessor_ProcessServer) (err error) {
	// Process is also reachable without the server's stream interceptor, so it
	// recovers panics on its own as well.
	defer func() {
		if r := recover(); r != nil {
			err = util.RecoverStreamPanic(r, util.ProcessFullMethod)
		}
	}()

	rootSpan := trace.SpanFromContext(srv.Context())
	requestID := uuid.New().String()
	if rootSpan.SpanContext().HasTraceID() {
		requestID = rootSpan.SpanContext().TraceID().String()
	}

	st := &processState{
		ctx:       srv.Context(),
		requestID: requestID,
		rootSpan:  rootSpan,
	}

	metrics.IncGaugeMetric(metrics.GatewayInFlight, metrics.GetMetricHelp(metrics.GatewayInFlight), []string{"gateway_pod"}, podName)
	if s.inFlightObserver != nil {
		s.inFlightObserver(1)
	}
	defer func() {
		// This is a fallback for any terminal path that did not explicitly finish
		// bookkeeping. A non-empty model and routing context mean request-body
		// processing progressed far enough that AddRequestCount may have run.
		if !st.completed {
			st.latchCompletionStatus(telemetry.CompletionError)
		}
		if st.model != "" && st.routerCtx != nil {
			s.finishRequestCount(st)
		}
		// Fallback for arrivals that ended before finishRequestCount (e.g. early
		// rejections or nil routerCtx). Must run before st.routerCtx.Delete().
		s.recordPerfCompletionOnce(st, TokenUsage{}, false, false)
		requestBuffers.Delete(st.requestID)
		streamBuffers.Delete(st.requestID)
		streamUsage.Delete(st.requestID)
		// end spans created by this server
		for _, span := range []trace.Span{st.toLastRespSpan, st.firstRespSpan, st.inferenceSpan} {
			if span != nil {
				span.End()
			}
		}
		st.releaseModelInFlight()
		metrics.DecGaugeMetric(metrics.GatewayInFlight, metrics.GetMetricHelp(metrics.GatewayInFlight), []string{"gateway_pod"}, podName)
		if s.inFlightObserver != nil {
			s.inFlightObserver(-1)
		}
		// routerCtx must remain valid until every completion path above has
		// returned. Returning it to the pool earlier lets another request reset
		// the same object while this Process still holds the pointer.
		if st.routerCtx != nil {
			st.routerCtx.Delete()
			st.routerCtx = nil
		}
	}()

	// Every return from the loop, terminal or not, leaves at most one armed
	// decode watchdog timer behind, and a pending timer keeps its entry in the
	// runtime's timer heap until it fires. Idempotent and nil-safe, so streams
	// that never armed one pay nothing.
	defer st.stopDecodeWatchdog()

	klog.InfoS("processing request", "requestID", st.requestID)
	labels := map[string]string{"pod_name": podName}
	metrics.EmitMetricToPrometheus(&types.RoutingContext{}, nil, metrics.GatewayRequestTotal, &metrics.SimpleMetricValue{Value: 1.0}, labels)

	for {
		if err := s.processOnce(srv, st); err != nil {
			return err
		}
		// Proactively break the loop if the response is fully processed.
		// This allows Envoy to gracefully close the stream and send 0\r\n\r\n.
		if st.completed {
			if st.toLastRespSpan != nil {
				st.toLastRespSpan.End()
				st.toLastRespSpan = nil
			}
			klog.V(4).InfoS("request actively finished, breaking ext_proc stream", "requestID", st.requestID)
			if st.model != "" && !st.isGatewayRspDone {
				st.isGatewayRspDone = true
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, st.model, "gateway_request_success", "200", st.routerCtx)
			}
			s.finishRequestCount(st)
			return nil
		}
	}
}

func (s *Server) processOnce(srv extProcPb.ExternalProcessor_ProcessServer, st *processState) error {
	if err := s.preRecvCheck(st); err != nil {
		return err
	}

	// Run Recv in a goroutine so we can interrupt it if shutdown or context
	// cancellation arrives while the stream is idle. Envoy keeps ext_proc
	// streams open indefinitely between requests, so a bare srv.Recv() would
	// block GracefulStop() forever on rollout.
	//
	// The channel outlives the call: a PD fail-fast that decides not to end the
	// stream returns without consuming the message, and the next iteration must
	// wait on the same in-flight Recv rather than start a second one.
	if st.recvCh == nil {
		ch := make(chan recvResult, 1)
		st.recvCh = ch
		go func() {
			req, err := srv.Recv()
			ch <- recvResult{req, err}
		}()
	}

	// Arm the PD prefill-failure wakeup only once the routing context exists -
	// it is assigned while handling RequestHeaders, and the prefill goroutine
	// that records the failure is only started later, from RequestBody - and
	// only until the failure has been acted on. PrefillFailed() is nil-safe and
	// a nil channel blocks forever, so a non-PD stream selects on exactly the
	// two cases it had before. A failure recorded before this point is not
	// missed either: it closes the channel, and a receive on an already-closed
	// channel is ready immediately.
	var prefillFailed <-chan struct{}
	if !st.prefillFailFastDone {
		prefillFailed = st.routerCtx.PrefillFailed()
	}

	// Arm the prefill-success wakeup on the same terms. It carries no decision
	// of its own: it exists so that the loop, parked on Envoy's messages, wakes
	// up at the instant the decode watchdog becomes armable and re-enters the
	// select with its timer running.
	var prefillSucceeded <-chan struct{}
	if !st.prefillSucceededSeen {
		prefillSucceeded = st.routerCtx.PrefillSucceeded()
	}

	// And the watchdog itself, recomputed from the leg on every pass so that
	// every chunk from the decode pod moves it and the completed response
	// disarms it. A nil channel when nothing is armed - the non-PD case, and every PD request
	// before its prefill leg has finished.
	var decodeWatchdog <-chan time.Time
	deadline, _ := st.decodeWatchdogDeadline()
	if deadline.IsZero() {
		st.stopDecodeWatchdog()
	} else {
		decodeWatchdog = st.armDecodeWatchdog(time.Until(deadline))
	}

	// ctx.Done() is intentionally omitted here: gRPC unblocks Recv when the
	// stream context is cancelled, so handleRecvError handles that path.
	// preRecvCheck covers the case where ctx is already done before we spawn.
	var req *extProcPb.ProcessingRequest
	select {
	case r := <-st.recvCh:
		st.recvCh = nil
		if r.err != nil {
			return s.handleRecvError(st, r.err)
		}
		req = r.req
	case <-prefillFailed:
		// A message that has already arrived wins the tie: Envoy is waiting on
		// a reply for it, and it may be the decode leg's response headers,
		// which change which half of the fail-fast handling applies.
		select {
		case r := <-st.recvCh:
			st.recvCh = nil
			if r.err != nil {
				return s.handleRecvError(st, r.err)
			}
			req = r.req
		default:
			// Disarmed only here, where the failure is actually handled.
			// Setting it for the branch above would drop the wakeup on the
			// floor: the failure would never be acted on, and the stream
			// would go back to waiting out the decode pod's bootstrap
			// timeout - the hang this whole path exists to prevent. Losing
			// the tie costs nothing instead: the wakeup channel is closed,
			// so the next iteration sees it ready again and fires fail-fast
			// then, by which time a decode response among those buffered
			// messages has been recorded and the after_response half applies.
			st.prefillFailFastDone = true
			return s.handlePrefillFailFast(srv, st)
		}
	case <-prefillSucceeded:
		// The prefill leg landed, so the decode pod now owes this request a
		// response. Nothing to decide here: returning re-enters processOnce,
		// which arms the watchdog deadline computed from the leg.
		st.prefillSucceededSeen = true
		return nil
	case <-decodeWatchdog:
		// A message that has already arrived wins the tie, for the same reason
		// it does on a prefill failure: it is the decode pod answering, which
		// is exactly what the watchdog was waiting for.
		select {
		case r := <-st.recvCh:
			st.recvCh = nil
			if r.err != nil {
				return s.handleRecvError(st, r.err)
			}
			req = r.req
		default:
			// Recheck the deadline against the clock before acting. A timer
			// that fired between Stop() and its (non-blocking) drain on an
			// earlier pass would otherwise kill a healthy stream early; here
			// it costs one extra pass of the loop, which re-arms for the
			// remaining time. The phase is taken from the same recheck, so
			// the kill is reported for the deadline that actually expired.
			fresh, freshPhase := st.decodeWatchdogDeadline()
			if fresh.IsZero() || time.Now().Before(fresh) {
				return nil
			}
			return s.handleDecodeWatchdog(srv, st, freshPhase)
		}
	case <-s.shutdownCh:
		st.markError()
		if st.model != "" {
			s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "aibrix_gateway_server_shutdown", "503", st.routerCtx)
			s.finishRequestCount(st)
		}
		klog.ErrorS(nil, "server shutdown requested; aborting blocked Recv", "request_id", st.requestID, "model", st.model)
		return status.Error(codes.Unavailable, "server shutdown in progress")
	}

	resp, err := s.handleProcessingRequest(st, req)
	if err != nil {
		return err
	}
	return s.sendProcessingResponse(srv, st, resp)
}

func (s *Server) preRecvCheck(st *processState) error {
	select {
	case <-s.shutdownCh:
		st.markError()
		if st.model != "" {
			s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "aibrix_gateway_server_shutdown", "503", st.routerCtx)
			s.finishRequestCount(st)
		}
		klog.ErrorS(nil, "server shutdown requested; draining request", "request_id", st.requestID, "model", st.model)
		return status.Error(codes.Unavailable, "server shutdown in progress")

	// Client cancelled or deadline exceeded
	case <-st.ctx.Done():
		st.latchCompletionStatus(telemetry.CompletionCancelled)
		if st.model != "" {
			if !st.isGatewayRspDone {
				st.isGatewayRspDone = true
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "context_cancelled", "499", st.routerCtx)
			}
			s.finishRequestCount(st)
		}
		klog.ErrorS(st.ctx.Err(), "context cancelled", "request_id", st.requestID, "model", st.model)
		return st.ctx.Err()

	default:
		return nil
	}
}

func (s *Server) handleRecvError(st *processState, err error) error {
	if err == io.EOF {
		select {
		// check for shutdown
		case <-s.shutdownCh:
			st.markError()
			if st.model != "" {
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "aibrix_gateway_server_shutdown", "503", st.routerCtx)
				s.finishRequestCount(st)
			}
			klog.ErrorS(nil, "server shutdown requested; stream closed (EOF) during shutdown drain", "requestID", st.requestID, "model", st.model)
			return status.Error(codes.Unavailable, "server shutdown in progress")

		default:
		}

		// Fallback: if proactive exit in Process was skipped (should not happen normally)
		if st.completed {
			if st.model != "" && !st.isGatewayRspDone {
				st.isGatewayRspDone = true
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, st.model, "gateway_request_success", "200", st.routerCtx)
			}
			klog.V(2).InfoS("stream closed (EOF): completed", "requestID", st.requestID, "model", st.model)
			s.finishRequestCount(st)
			return nil
		}

		// client closed stream (EOF)
		st.latchCompletionStatus(telemetry.CompletionCancelled)
		if st.model != "" && !st.isGatewayRspDone {
			st.isGatewayRspDone = true
			s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "client_cancelled_eof", "499", st.routerCtx)
		}
		klog.ErrorS(nil, "client closed stream (EOF) before completion", "requestID", st.requestID, "model", st.model)
		s.finishRequestCount(st)
		return io.EOF
	}

	// Envoy can also cancel after an ImmediateResponse without completing the request.
	stErr, ok := status.FromError(err)
	if ok && stErr.Code() == codes.Canceled {
		if !st.completed {
			st.latchCompletionStatus(telemetry.CompletionCancelled)
		}
		if st.model != "" && !st.isGatewayRspDone {
			st.isGatewayRspDone = true
			if st.completed {
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, st.model, "gateway_request_success", "200", st.routerCtx)
			} else {
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "client_cancelled", "499", st.routerCtx)
			}
		}
		s.finishRequestCount(st)
		return status.Error(codes.Canceled, "request canceled")
	}

	// Record failed request metric for other gRPC errors
	if ok {
		st.markError()
		if st.model != "" && !st.isGatewayRspDone {
			st.isGatewayRspDone = true
			s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "gateway_request_fail", strconv.FormatUint(uint64(stErr.Code()), 10), st.routerCtx)
		}
		klog.ErrorS(err, "error receiving stream from Envoy extproc", "requestID", st.requestID, "model", st.model, "grpc_code", stErr.Code(), "grpc_message", stErr.Message())
		s.finishRequestCount(st)
		return stErr.Err()
	}

	st.markError()
	if st.model != "" && st.routerCtx != nil {
		s.finishRequestCount(st)
	}
	klog.ErrorS(err, "error receiving stream from Envoy extproc (non-gRPC)", "requestID", st.requestID)
	return status.Errorf(codes.Unknown, "recv stream error: %v", err)
}

func (s *Server) handleProcessingRequest(st *processState, req *extProcPb.ProcessingRequest) (*extProcPb.ProcessingResponse, error) {
	var resp *extProcPb.ProcessingResponse

	switch req.Request.(type) {
	case *extProcPb.ProcessingRequest_RequestHeaders:
		resp, st.user, st.rpm, st.routerCtx, st.traceTerm = s.HandleRequestHeaders(st.ctx, st.requestID, st.rootSpan, req)
		if st.routerCtx != nil {
			st.model = st.routerCtx.Model
			st.routerCtx.Span = st.rootSpan
			st.requestID = st.routerCtx.RequestID // sync requestID if it was overridden by traceparent header
		}
		st.metricLabel = "gateway_req_headers"

	case *extProcPb.ProcessingRequest_RequestBody:
		resp, st.model, st.stream, st.traceTerm = s.HandleRequestBody(st.ctx, st.routerCtx, st.requestID, req, st.user)
		st.metricLabel = gatewayReqBody
		// Start inference spans only for requests that Envoy will forward upstream.
		if resp != nil && resp.GetImmediateResponse() == nil {
			routeCtx := st.routerCtx
			var startOpts []trace.SpanStartOption
			// PD starts prefill inside Route for both synchronous and asynchronous dispatch.
			// Combined pods leave PrefillStartTime unset.
			if routeCtx.ResolvedStrategy == string(routing.RouterPD) && !routeCtx.PrefillStartTime.IsZero() {
				startOpts = []trace.SpanStartOption{trace.WithTimestamp(routeCtx.PrefillStartTime)}
			}
			_, st.inferenceSpan = tracer.Start(st.ctx, "llm.inference", startOpts...)
			if st.stream {
				_, st.firstRespSpan = tracer.Start(st.ctx, "llm.time_to_first_response_chunk", startOpts...)
			}
		}

	case *extProcPb.ProcessingRequest_ResponseHeaders:
		// The decode pod has started answering: from here on a late PD prefill
		// failure must not abort it, and must not fail a stream the client is
		// already being served on.
		st.routerCtx.MarkDecodeResponded()
		resp, st.isRespError, st.respErrorCode = s.HandleResponseHeaders(st.ctx, st.routerCtx, st.requestID, st.model, req)
		s.recordPodResponse(st)
		st.lastRespHeaders = resp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
		if st.isRespError {
			st.markError()
			s.finishRequestCount(st)
			resp = s.responseForResponseHeaderError(st, resp)
			if resp.GetImmediateResponse() == nil && req.GetResponseHeaders().GetEndOfStream() && st.respErrorCode >= http.StatusBadRequest {
				// No body callback will follow. A local reply is still safe before
				// acknowledging these response headers to Envoy.
				resp = s.responseErrorProcessingWithHeaders(st.ctx, st.routerCtx, st.lastRespHeaders,
					st.respErrorCode, st.model, st.requestID, "")
			}
			if resp.GetImmediateResponse() != nil {
				st.completed = true
				normalizeErrorHeaderMutation(resp.GetImmediateResponse().GetHeaders())
			} else {
				// Streamed body callbacks cannot reliably mutate headers later.
				mutation := resp.GetResponseHeaders().GetResponse().GetHeaderMutation()
				mutation.SetHeaders = append(mutation.SetHeaders, &configPb.HeaderValueOption{
					Header:       &configPb.HeaderValue{Key: HeaderErrorResponseUnknown, RawValue: []byte("true")},
					AppendAction: configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
				})
				st.lastRespHeaders = mutation.SetHeaders
			}
		} else if req.GetResponseHeaders().GetEndOfStream() {
			// A headers-only success (a 204, an empty-body 200): no body callback
			// will follow to mark it complete, and without this the stream closing
			// afterwards would be counted as a cancelled request (499).
			st.completed = true
		}
		st.metricLabel = gatewayRespHeaders

	case *extProcPb.ProcessingRequest_ResponseBody:
		// Also marked here, not only on response headers: a filter chain
		// configured without the response-header callback delivers body chunks
		// as the first sign of life from the decode pod.
		st.routerCtx.MarkDecodeResponded()
		// The decode watchdog's clock. Headers alone do not stop the first-
		// response phase, since an engine can flush them before its first
		// token; the first chunk does, and every chunk after it re-arms the
		// stream-idle deadline.
		st.routerCtx.MarkDecodeChunk()
		// Stop collecting on the first response body chunk.
		if st.firstRespSpan != nil {
			st.firstRespSpan.End()
			st.firstRespSpan = nil
			// after the first response body chunk arrives
			if st.stream && st.toLastRespSpan == nil {
				_, st.toLastRespSpan = tracer.Start(st.ctx, "llm.time_from_first_to_last_response_chunk")
			}
		}
		if st.isRespError {
			resp = s.handleErrorResponseBody(st, req.GetResponseBody())
		} else {
			var usage TokenUsage
			resp, st.completed, usage = s.handleResponseBody(st.ctx, st.routerCtx, st.requestID, req, st.user, st.rpm, st.model, st.stream, st.completed, &st.emptyRespBodyResp, s.perfPresence(st))
			if st.completed {
				latchResponseBodyErrorStatus(st, resp)
				s.finishRequestTrace(st, usage)
			}
		}
		st.metricLabel = gatewayRespBody

	default:
		klog.InfoS("unknown request type", "requestID", st.requestID, "msg_type", fmt.Sprintf("%T", req.Request))
	}

	s.trackModelInFlight(st)

	if resp == nil {
		st.markError()
		klog.ErrorS(nil, "no ProcessingResponse generated for message", "requestID", st.requestID, "msg_type", fmt.Sprintf("%T", req.Request))
		s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "no_response_err", "500", st.routerCtx)
		s.finishRequestCount(st)
		return nil, status.Errorf(codes.Internal, "no response generated for %T", req.Request)
	}

	if st.model == "" {
		return resp, nil
	}

	if resp.GetImmediateResponse() == nil {
		if st.metricLabel != gatewayRespBody {
			return resp, nil
		}
		if st.completed && !st.isGatewayRspDone {
			st.isGatewayRspDone = true
			if st.isRespError {
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, st.metricLabel+"_fail", strconv.Itoa(st.respErrorCode), st.routerCtx)
			} else {
				s.emitMetricsCounterHelper(metrics.GatewayRequestModelSuccessTotal, st.model, st.metricLabel+"_success", "200", st.routerCtx)
			}
		}
		return resp, nil
	}

	imm := resp.GetImmediateResponse()
	immCode := int(imm.GetStatus().GetCode())
	s.latchImmediateResponseStatus(st, imm, immCode)

	statusCode := strconv.Itoa(immCode)
	metricFail := getMetricErr(imm, st.metricLabel)
	s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, metricFail+"_fail", statusCode, st.routerCtx)
	st.isGatewayRspDone = true

	return resp, nil
}

func latchResponseBodyErrorStatus(st *processState, resp *extProcPb.ProcessingResponse) {
	if imm := resp.GetImmediateResponse(); imm != nil && int(imm.GetStatus().GetCode()) >= http.StatusBadRequest {
		st.markError()
	}
}

func (s *Server) latchImmediateResponseStatus(st *processState, imm *extProcPb.ImmediateResponse, immCode int) {
	if s.perfCollector == nil {
		return
	}
	if immCode < http.StatusBadRequest {
		st.latchCompletionStatus(telemetry.CompletionSuccess)
		return
	}
	if st.metricLabel == gatewayRespHeaders || st.metricLabel == gatewayRespBody ||
		hasImmediateResponseHeader(imm, HeaderErrorPDPrefill) ||
		(st.routerCtx != nil && !st.routerCtx.PrefillStartTime.IsZero()) {
		st.markError()
		return
	}
	st.latchCompletionStatus(telemetry.CompletionRejected)
}

func hasImmediateResponseHeader(imm *extProcPb.ImmediateResponse, key string) bool {
	if imm == nil || imm.GetHeaders() == nil {
		return false
	}
	for _, h := range imm.GetHeaders().GetSetHeaders() {
		if strings.EqualFold(h.GetHeader().GetKey(), key) {
			return true
		}
	}
	return false
}

func (s *Server) handleErrorResponseBody(st *processState, chunk *extProcPb.HttpBody) *extProcPb.ProcessingResponse {
	// In Streamed mode each acknowledgement releases that chunk downstream.
	// Clear intermediate chunks so only the complete, normalized error is sent.
	common := &extProcPb.CommonResponse{
		BodyMutation: &extProcPb.BodyMutation{Mutation: &extProcPb.BodyMutation_ClearBody{ClearBody: true}},
	}
	if !st.completed {
		data := chunk.GetBody()
		remaining := maxUpstreamErrorBodySize - len(st.respErrorBody)
		if len(data) > remaining {
			data = data[:remaining]
			st.respErrorTruncated = true
		}
		st.respErrorBody = append(st.respErrorBody, data...)
		if chunk.GetEndOfStream() {
			body := rewriteVideoJobErrorBody(st.routerCtx, st.respErrorBody)
			if st.respErrorTruncated {
				body = append(body, []byte(fmt.Sprintf("\n[upstream error body truncated after %d bytes]", maxUpstreamErrorBodySize))...)
			}
			errResp := s.responseErrorProcessingWithHeaders(st.ctx, st.routerCtx, st.lastRespHeaders,
				st.respErrorCode, st.model, st.requestID, string(body)).GetImmediateResponse()
			st.respErrorBody = nil
			st.completed = true
			common.BodyMutation = &extProcPb.BodyMutation{Mutation: &extProcPb.BodyMutation_Body{Body: []byte(errResp.GetBody())}}
			// Streamed responses normally rely on header-phase framing. Keep these
			// mutations valid for buffered responses and the empty-body case.
			common.HeaderMutation = errResp.GetHeaders()
			normalizeErrorHeaderMutation(common.HeaderMutation)
		}
	}
	// An ImmediateResponse after response headers have been released can reset
	// the HTTP stream. Replace the final body chunk within the existing response.
	return &extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_ResponseBody{
			ResponseBody: &extProcPb.BodyResponse{Response: common},
		},
	}
}

func normalizeErrorHeaderMutation(mutation *extProcPb.HeaderMutation) {
	// Envoy consumes RawValue for mutations. Buffered or empty responses may
	// also apply the body-phase mutations after the header-phase mutations.
	for _, header := range mutation.GetSetHeaders() {
		switch strings.ToLower(header.GetHeader().GetKey()) {
		case "content-type":
			header.Header.Value = ""
			header.Header.RawValue = []byte("application/json")
			header.AppendAction = configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD
		case HeaderErrorResponseUnknown:
			header.AppendAction = configPb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD
		}
	}
}

func (s *Server) responseForResponseHeaderError(st *processState, resp *extProcPb.ProcessingResponse) *extProcPb.ProcessingResponse {
	switch st.respErrorCode {
	case 500:
		return s.responseErrorProcessing(st.ctx, st.routerCtx, resp, st.respErrorCode, st.model, st.requestID, "Internal server error")
	case 401:
		return s.responseErrorProcessing(st.ctx, st.routerCtx, resp, st.respErrorCode, st.model, st.requestID, "Incorrect API key provided")
	default:
		return resp
	}
}

func (s *Server) sendProcessingResponse(srv extProcPb.ExternalProcessor_ProcessServer, st *processState, resp *extProcPb.ProcessingResponse) error {
	if err := srv.Send(resp); err != nil {
		klog.ErrorS(err, "gateway fail to send response to envoy-proxy", "requestID", st.requestID)
		if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled || strings.Contains(err.Error(), "EOF") {
			st.latchCompletionStatus(telemetry.CompletionCancelled)
		} else {
			st.markError()
		}
		if len(st.model) > 0 {
			s.emitMetricsCounterHelper(metrics.GatewayRequestModelFailTotal, st.model, "send_envoy_proxy", "499", st.routerCtx)
			s.finishRequestCount(st)
		}

		if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "EOF") {
			klog.Warning("Stream already closed by client", "requestID", st.requestID)
		}
		return err
	}
	return nil
}

func (s *Server) selectTargetPod(ctx context.Context, routeCtx *types.RoutingContext, pods types.PodList, externalFilterExpr string) (string, error) {
	var span trace.Span
	ctx, span = tracer.Start(ctx, "process.select_target_pod")
	defer span.End()

	// Seeding and scoring share prefix matches only within this decision. A retry
	// must see index updates made since the previous attempt.
	routeCtx.SetSeededPrefixMatch(nil)
	defer routeCtx.SetSeededPrefixMatch(nil)

	if pods.Len() == 0 {
		return "", fmt.Errorf("no pods for routing")
	}
	// The inflight filter, the load-imbalance gate, the strategy and its auto-blend each read
	// the running-request counts of the same pods. Share one read across this decision, so
	// with Redis it costs one pipelined read of the ready pods instead of up to four (#3322).
	routeCtx.StartRunningRequestsSnapshot()
	defer routeCtx.StopRunningRequestsSnapshot()
	readyPods, routableSnapshot := routablePodsFromList(pods)

	// Resolve the model config profile's routing knobs once per request: the
	// load-imbalance gate below and every strategy on the routing path read the
	// same values from the routing context (see
	// routingalgorithms.ResolveRoutingOverrides).
	routing.ResolveRoutingOverrides(routeCtx)

	if routeCtx.Span != nil {
		routeCtx.Span.SetAttributes(
			attribute.Int("candidate_pods", pods.Len()),
			attribute.Int("ready_pods", len(readyPods)),
			attribute.String("routing_strategy", string(routeCtx.Algorithm)),
		)
	}

	// filter pod by header 'external-filter'
	var err error
	readyPods, err = utils.FilterPodsByLabelSelector(readyPods, externalFilterExpr)
	if err != nil {
		return "", fmt.Errorf("filter pods by label selector failed: %v", err)
	}

	// Resolve exclusivity from the caller's raw algorithm string rather than comparing it
	// directly against "pd": the string may itself be a multi-strategy config that collapses
	// to a single exclusive strategy (e.g. "pd:1,least-request:1" resolves to "pd", and bare
	// "slo-pack-load"/"slo-least-load" are exclusive too), and a plain equality check would
	// miss those and wrongly narrow readyPods ahead of them.
	resolvedExclusive, isExclusive := routing.ResolveExclusiveStrategy(string(routeCtx.Algorithm))
	isPD := isExclusive && resolvedExclusive == string(routing.RouterPD)

	// Encoder pods only run the encode stage. The PD router picks them from
	// the roleset it routes to; every other strategy must not route to them.
	// The blacklist drops excluded encoders here with no fallback: with none
	// left, the serving pod encodes the media itself. The PD strategy filters
	// its encoders with the rest of its list (excludeBlacklistedPD).
	var encoders []*v1.Pod
	// hadEncoders: the deployment has encoders, whether or not the blacklist leaves any. The
	// encode stage still has to run without them, to drop the client's ec_transfer_params.
	var hadEncoders bool
	if !isPD {
		readyPods, encoders = encode.SplitEncoders(readyPods)
		hadEncoders = len(encoders) > 0
		encoders = s.podBlacklist.FilterBlacklisted(encoders)
	}

	if len(readyPods) == 0 {
		return "", fmt.Errorf("no ready pods for routing")
	}

	// Drop pods the blacklist currently excludes (a pod the probe sweep found dead or
	// degraded, a load outlier, or one that just flapped back in). If that empties the list,
	// route anyway rather than fail every request outright -- a blacklist is a
	// soft preference, not a hard exclusion. For PD the same holds per RoleSet: when no
	// RoleSet is left that the PD router can route to, the blacklist is ignored for the
	// request (excludeBlacklistedPD).
	//
	// The exclusive strategies see every ready pod, so the whole list is filtered here. Every
	// other request is filtered after the candidate stage, on its K candidates only (below):
	// filtering the ready list first costs a lookup per pod on every request. That holds with a
	// replica-inflight limit too, since its filter also runs on the candidates, after the
	// blacklist's (narrowToInflightCapacity).
	if isExclusive {
		readyPods = s.excludeBlacklistedExclusive(routeCtx, readyPods, isPD)
	}

	routerManager := s.routerManager
	if routerManager == nil {
		// Preserve compatibility for legacy tests that build Server literals. A local keeps
		// concurrent requests from writing the shared Server.
		routerManager = routing.DefaultRouterManager()
	}
	// Select depends only on the routing context, not on the pods, so it runs before the gate:
	// the candidate stage below needs the resolved strategy to know whether it applies.
	router, err := routerManager.Select(routeCtx)
	if err != nil {
		return "", err
	}

	if isExclusive {
		// For exclusive strategies the inflight filter runs before engine validation so a
		// request that will be rejected for saturation is not failed on a pod it never uses.
		// Under PD, first run PD's RoleSet-aligned candidate stage (RFC #3620 Phase 2) to
		// bound prefill and decode+combined targets to K without Redis reads, then filter
		// only routable decode/combined pods against aibrix:rrq:* (#3619) with
		// InflightScopeCandidates iff the candidate stage shrank readyPods.
		if readyPods, err = s.narrowExclusiveToInflightCapacity(routeCtx, router, readyPods, isPD); err != nil {
			return "", err
		}
		if isPD {
			engine, err := routing.ValidateAndGetLLMEngine(readyPods)
			if err != nil {
				return "", fmt.Errorf("engine validation failed for request %s: %w", routeCtx.RequestID, err)
			}
			routeCtx.Engine = engine
		}
	} else {
		// Narrow the pods to a bounded candidate set when AIBRIX_ROUTING_CANDIDATE_K is set, so
		// the filter, the gate and the router read running counts for those pods only (RFC #3188).
		// Pass a cap-aware blacklist filter for the 4K scout (nil when the blacklist is off or
		// empty) so drained excluded pods cannot steal the K/2 ranked slots (#3541), and pass the
		// cache so the stage skips pods already at the profile's inflight cap before ranking from
		// memory only; excludeBlacklistedCandidates and the Redis filter below stay authoritative.
		allReady := readyPods
		readyBeforeCandidates := len(readyPods)
		readyPods = selectStageCandidates(routeCtx, s.cache, router, routableSnapshot, readyPods, s.scoutBlacklistFilter())
		// The scope is what the filter actually ran on, not which branch ran: with the candidate
		// stage off, SelectCandidates returns the ready set unchanged and the cap is fleet-wide.
		// It is read before the blacklist drops pods, which says nothing about what was sampled.
		scope := util.InflightScopeFleet
		if len(readyPods) < readyBeforeCandidates {
			scope = util.InflightScopeCandidates
		}
		readyPods = s.excludeBlacklistedCandidates(routeCtx, router, allReady, readyPods)
		if readyPods, err = s.narrowToInflightCapacity(routeCtx, readyPods, scope); err != nil {
			return "", err
		}
		// Apply the load-imbalance hotspot gate ahead of whichever strategy actually routes
		// this request, after the filter so it compares pods that can still admit. Exclusive
		// strategies (pd, slo*) are exempted above: they manage their own pod subsets
		// (prefill/decode, SLO tiers), which a blanket running-request-count filter would
		// distort.
		//
		// The gate does not depend on the pod blacklist and runs with it on or off. Pods the
		// blacklist excluded are already out of readyPods here, and the gate narrows what is
		// left from the live counts, exactly as it does without a blacklist.
		readyPods = routing.ApplyLoadImbalanceGate(routeCtx, s.cache, readyPods)
	}

	bypassSingleCandidate := true
	if policy, ok := router.(types.SingleCandidateBypasser); ok {
		bypassSingleCandidate = policy.BypassSingleCandidate()
	}
	if len(readyPods) == 1 && len(utils.GetPortsForPod(readyPods[0])) <= 1 && !isExclusive && bypassSingleCandidate {
		routeCtx.SetTargetPod(readyPods[0])
		// This fast path skips router.Route() entirely, so a router with state to persist
		// once a target pod is picked (e.g. session-affinity's Redis pin, or a multi-strategy
		// blend wrapping it) never gets that chance unless we run its post-route hook here too.
		if updater, ok := router.(types.PostRouteUpdater); ok {
			// Admit the pod first, as routeWithEarlyAdmission does for Route: a request the
			// pod has no room for is rejected, and must not leave state behind for it (e.g.
			// a prefix-cache entry for a prompt the pod never received).
			if limit := replicaInflightLimit(routeCtx); limit > 0 {
				routeCtx.ReplicaInflightChecked = true
				if !s.admitReplicaInflight(routeCtx, readyPods[0], limit) {
					return "", types.ErrTargetReplicaInflightExceeded
				}
			}
			// readyPods may alias the shared snapshot here (the clone guard runs below);
			// PostRouteUpdate must treat readyPodList as read-only.
			podList := &utils.PodArray{Pods: readyPods}
			if err := updater.PostRouteUpdate(routeCtx, podList, readyPods[0]); err != nil {
				klog.Warningf("post-route update failed for request %s: %v", routeCtx.RequestID, err)
			}
		}
		s.encodeMedia(routeCtx, encoders, hadEncoders)
		return routeCtx.TargetAddress(), nil
	}
	// Clone unconditionally before shuffling and routing so that every
	// downstream mutator (utils.Shuffle and routers such as session-affinity's
	// fallbackPod) owns a private slice, regardless of which upstream stage
	// returned a shared snapshot.
	readyPods = slices.Clone(readyPods)
	// The order only breaks ties between equally scored pods, so it needs to be unbiased, not
	// unpredictable: crypto/rand here cost a syscall per pod on every request.
	utils.Shuffle(readyPods)
	// PD issues an additional HTTP request while routing. Pass the current span
	// to that request without changing Context semantics for other routers.
	if isPD {
		routeCtx.Context = ctx
	}
	var addr string
	if limit := replicaInflightLimit(routeCtx); limit > 0 {
		addr, err = s.routeWithEarlyAdmission(routeCtx, router, &utils.PodArray{Pods: readyPods}, limit)
	} else {
		addr, err = router.Route(routeCtx, &utils.PodArray{Pods: readyPods})
	}
	if err == nil {
		s.encodeMedia(routeCtx, encoders, hadEncoders)
	}
	return addr, err
}

// routablePodsFromList returns the routable pods from pods and, when pods is a
// *utils.PodArray, its cached Routable snapshot so downstream stages can reuse
// snapshot-level indexes (KeySet, ByKey). Other PodList implementations fall
// back to FilterRoutablePods with a nil snapshot. Callers must treat the
// returned slice as read-only because it may alias a shared snapshot.
func routablePodsFromList(pods types.PodList) ([]*v1.Pod, *utils.PodArray) {
	if pods == nil {
		return nil, nil
	}
	if arr, ok := pods.(*utils.PodArray); ok {
		routable := arr.Routable()
		return routable.All(), routable
	}
	return utils.FilterRoutablePods(pods.All()), nil
}

// isSnapshot reports whether ready is still the exact backing slice of snap
// (same length and same first element address), meaning no upstream stage
// narrowed or replaced it. Checking identity directly rather than enumerating
// upstream filters stays correct if another stage is added before the candidate
// stage in the future.
func isSnapshot(ready []*v1.Pod, snap *utils.PodArray) bool {
	if snap == nil {
		return false
	}
	all := snap.All()
	return len(ready) == len(all) && (len(all) == 0 || &ready[0] == &all[0])
}

// selectStageCandidates runs the candidate stage, reusing routableSnapshot only
// when readyPods still is that exact snapshot. Otherwise it falls back cleanly
// to readyPods so SeededPrefixMatch.Pods stays strictly scoped to the stage's
// input.
func selectStageCandidates(ctx *types.RoutingContext, c cache.Cache, router types.Router, routableSnapshot *utils.PodArray, readyPods []*v1.Pod, filterScout func([]*v1.Pod) []*v1.Pod) []*v1.Pod {
	if isSnapshot(readyPods, routableSnapshot) {
		return routing.SelectCandidatesFromPodList(ctx, c, router, routableSnapshot, filterScout)
	}
	return routing.SelectCandidates(ctx, c, router, readyPods, filterScout)
}

// countRoutablePodsFromList returns the number of routable pods in pods,
// reusing PodArray's cached Routable view when available.
func countRoutablePodsFromList(pods types.PodList) int {
	if pods == nil {
		return 0
	}
	if arr, ok := pods.(*utils.PodArray); ok {
		return arr.Routable().Len()
	}
	return utils.CountRoutablePods(pods.All())
}

func newEncodeExecutor() *encode.Executor {
	transport := pd.NewHTTPTransport()
	// No client timeout: every encode call carries its own deadline.
	return encode.NewExecutor(&http.Client{Transport: otelhttp.NewTransport(transport)})
}

// encodeMedia runs the encode stage for E+PD: when the pod picked to serve a
// vLLM request has encoders in its roleset, the request's media items are
// encoded on them first. The PD router runs the stage itself.
//
// hadEncoders says the deployment has encoders even if encoders, what the blacklist left of
// them, is empty. The stage then still runs, as it does in the PD router: with no encoder to
// send the media to, it drops the ec_transfer_params the client sent, which vLLM would
// otherwise read the producer's address from.
func (s *Server) encodeMedia(routeCtx *types.RoutingContext, encoders []*v1.Pod, hadEncoders bool) {
	if (len(encoders) == 0 && !hadEncoders) || s.encodeExecutor == nil {
		return
	}
	target := routeCtx.TargetPod()
	if target == nil {
		return
	}
	// Read the engine the way the PD router does, so a pod without the
	// engine label counts as vLLM here too.
	if engine, err := routing.ValidateAndGetLLMEngine([]*v1.Pod{target}); err != nil || engine != pdrouter.VLLMEngine {
		return
	}
	s.encodeExecutor.EncodeMedia(routeCtx, encoders, target, routeCtx.RoutingOverrides().PD.PrefillRequestTimeout)
}

// httpRouteStatusError checks both conditions on the same parent. Each parent
// reports independently and status.parents can be empty before reconciliation.
// Non-zero ObservedGeneration behind generation is skipped as stale (0 is
// accepted for controllers that omit it); when only stale conditions remain,
// stale=true lets the caller fail open under the short error TTL.
func httpRouteStatusError(namespace, name string, generation int64, parents []gatewayv1.RouteParentStatus) (stale bool, err error) {
	var reasons []string
	for _, parent := range parents {
		var accepted, resolved bool
		for _, condition := range parent.Conditions {
			condType := gatewayv1.RouteConditionType(condition.Type)
			if condType != gatewayv1.RouteConditionAccepted && condType != gatewayv1.RouteConditionResolvedRefs {
				continue
			}
			if condition.ObservedGeneration != 0 && condition.ObservedGeneration < generation {
				stale = true
				continue
			}
			switch condType {
			case gatewayv1.RouteConditionAccepted:
				accepted = condition.Status == metav1.ConditionTrue
				if !accepted {
					reasons = append(reasons, "route is not accepted: "+condition.Reason)
				}
			case gatewayv1.RouteConditionResolvedRefs:
				resolved = condition.Status == metav1.ConditionTrue
				if !resolved {
					reasons = append(reasons, "route's object references are not resolved: "+condition.Reason)
				}
			}
		}
		if accepted && resolved {
			return false, nil
		}
	}
	if len(reasons) > 0 {
		return false, fmt.Errorf("httproute: %s/%s, %s", namespace, name, strings.Join(reasons, ", "))
	}
	if stale {
		return true, nil
	}
	return false, fmt.Errorf("httproute: %s/%s, does not have valid status: no parent reports both Accepted=True and ResolvedRefs=True", namespace, name)
}

// shouldLogStaleHTTPRoute reports whether a stale status for this model and
// generation has not been logged yet, so a stuck reconcile is logged once per
// generation instead of on every error-TTL re-check.
func (s *Server) shouldLogStaleHTTPRoute(model string, generation int64) bool {
	prev, loaded := s.httprouteStaleLogged.Swap(model, generation)
	return !loaded || prev.(int64) != generation
}

// validateHTTPRouteStatus checks if httproute object exists and validates its conditions are true.
// Successful results are cached with a TTL (default 30s, configurable via
// AIBRIX_HTTPROUTE_CACHE_TTL). Transient errors and stale-generation statuses
// use a short TTL so route creation, updates, and recovery are observed quickly
// without hammering the API server. Note that an existing warm cache entry
// populated while its generation was current retains its normal expiry.
func (s *Server) validateHTTPRouteStatus(ctx context.Context, model string) error {
	// Skip validation in standalone mode (no gateway client)
	if s.gatewayClient == nil {
		return nil
	}

	if cached, ok := s.httprouteCache.Load(model); ok {
		entry := cached.(httpRouteCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return entry.err
		}
	}

	// Use singleflight to collapse concurrent cache-miss requests for the same
	// model into a single Kubernetes API call, preventing thundering herd on
	// cache expiry under high load.
	v, err, _ := s.httprouteSFGroup.Do(model, func() (interface{}, error) {
		// Re-check cache inside the group: a previous waiter may have already
		// populated it while we were queued.
		if cached, ok := s.httprouteCache.Load(model); ok {
			entry := cached.(httpRouteCacheEntry)
			if time.Now().Before(entry.expiresAt) {
				return entry.err, nil
			}
		}

		name := utils.ModelRouterName(model)
		// Tests may construct Server directly, bypassing the constructor default.
		namespace := s.gatewayNamespace
		if namespace == "" {
			namespace = config.DefaultGatewayNamespace
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), httpRouteLookupTimeout)
		defer cancel()
		httproute, err := s.gatewayClient.GatewayV1().HTTPRoutes(namespace).Get(lookupCtx, name, metav1.GetOptions{})
		if err != nil {
			err = fmt.Errorf("httproute %s/%s: %w", namespace, name, err)
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				ttl := s.httprouteErrorTTL
				if ttl <= 0 {
					ttl = defaultHTTPRouteErrorTTL
				}
				s.httprouteCache.Store(model, httpRouteCacheEntry{err: err, expiresAt: time.Now().Add(ttl)})
			}
			return nil, err
		}

		stale, result := httpRouteStatusError(namespace, name, httproute.Generation, httproute.Status.Parents)
		if !stale {
			s.httprouteStaleLogged.Delete(model)
		}
		ttl := s.httprouteCacheTTL
		if result != nil || stale {
			if stale && s.shouldLogStaleHTTPRoute(model, httproute.Generation) {
				klog.InfoS("HTTPRoute status has stale observedGeneration; skipping status check until the controller catches up",
					"namespace", namespace, "name", name, "generation", httproute.Generation)
			}
			ttl = s.httprouteErrorTTL
			if ttl <= 0 {
				ttl = defaultHTTPRouteErrorTTL
			}
		}
		s.httprouteCache.Store(model, httpRouteCacheEntry{err: result, expiresAt: time.Now().Add(ttl)})
		return result, nil
	})

	if err != nil {
		return err
	}
	if v != nil {
		return v.(error)
	}
	return nil
}

// StartHTTPServer starts the gateway's HTTP server with metrics and API handlers.
// Both /v1/models and /v1/models/ use the same handler without redirects.
// In local/standalone mode, Envoy routes /v1/models here since there is no metadata service.
// In standard K8s deployment, Envoy routes /v1/models to the metadata service instead,
// so the /v1/models handler here is never reached — no conflict.
func (s *Server) StartHTTPServer(addr string) error {
	if s.httpServer != nil {
		return nil
	}
	server, err := startModelListHTTPServer(addr, s.handleListModels)
	if err != nil {
		return err
	}
	s.httpServer = server
	return nil
}

func startModelListHTTPServer(addr string, handler http.HandlerFunc) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/v1/models", handler)
	mux.HandleFunc("/v1/models/{$}", handler)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %v", addr, err)
	}

	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	klog.InfoS("Starting HTTP server", "address", addr)
	go func() {
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			klog.ErrorS(err, "Failed to start HTTP server")
		}
	}()

	return server, nil
}

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = fmt.Fprintf(w, `{"error":"method not allowed"}`)
		return
	}

	type modelObject struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	type modelListResponse struct {
		Object string        `json:"object"`
		Data   []modelObject `json:"data"`
	}

	var models []string
	if s.verifyModelList {
		var err error
		models, err = s.cache.(cache.VerifiedModelCache).ListModelsVerified(r.Context(), s.modelListMode == ModelListReadyPods)
		if err != nil {
			klog.ErrorS(err, "Model-list discovery verification failed")
			writeModelListUnavailable(w)
			return
		}
	} else if s.modelListMode == ModelListReadyPods {
		models = s.cache.(cache.ReadyModelCache).ListModelsWithReadyPods()
	} else {
		models = s.cache.ListModels()
	}
	data := make([]modelObject, len(models))
	for i, m := range models {
		data[i] = modelObject{ID: m, Object: "model", Created: 0, OwnedBy: "aibrix"}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(modelListResponse{Object: "list", Data: data}); err != nil {
		klog.ErrorS(err, "failed to encode model list response")
	}
}

// ModelListGate serves a 503 while the gateway cache is initially syncing,
// then delegates to the normal model-list handler. It is used only when
// discovery verification is explicitly enabled.
type ModelListGate struct {
	mu         sync.RWMutex
	server     *Server
	httpServer *http.Server
}

// SetServer publishes the ready gateway handler after cache initialization.
func (g *ModelListGate) SetServer(server *Server) {
	g.mu.Lock()
	g.server = server
	g.mu.Unlock()
}

// StartHTTPServer opens the model-list and metrics listener before discovery.
func (g *ModelListGate) StartHTTPServer(addr string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.httpServer != nil {
		return nil
	}
	server, err := startModelListHTTPServer(addr, g.handleListModels)
	if err != nil {
		return err
	}
	g.httpServer = server
	return nil
}

func (g *ModelListGate) handleListModels(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	server := g.server
	g.mu.RUnlock()
	if server != nil {
		server.handleListModels(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, `{"error":"method not allowed"}`)
		return
	}
	writeModelListUnavailable(w)
}

func writeModelListUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, util.GenerateErrorMessageWithHTTPCode(
		"model discovery is unavailable", http.StatusServiceUnavailable,
		ErrorCodeServiceUnavailable, ""))
}

// Shutdown stops the early listener after gateway shutdown.
func (g *ModelListGate) Shutdown() {
	if g == nil {
		return
	}
	g.mu.Lock()
	server := g.httpServer
	g.httpServer = nil
	g.mu.Unlock()
	if server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		klog.ErrorS(err, "Error stopping model-list HTTP server")
	}
}

func (s *Server) Shutdown() {
	if s.shutdown != nil {
		s.shutdownOnce.Do(func() {
			close(s.shutdown)
			s.unregisterFromCache()
		})
	}
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.httpServer.Shutdown(ctx); err != nil {
			klog.ErrorS(err, "Error stopping HTTP server")
		}
	}
	s.perfCollector.Close()
}

func (s *Server) responseErrorProcessing(ctx context.Context, routingCtx *types.RoutingContext, resp *extProcPb.ProcessingResponse, respErrorCode int,
	model, requestID, errMsg string) *extProcPb.ProcessingResponse {
	headers := resp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders()
	return s.responseErrorProcessingWithHeaders(ctx, routingCtx, headers, respErrorCode, model, requestID, errMsg)
}

func (s *Server) responseErrorProcessingWithHeaders(ctx context.Context, routingCtx *types.RoutingContext, headers []*configPb.HeaderValueOption, respErrorCode int,
	model, requestID, errMsg string) *extProcPb.ProcessingResponse {
	var httprouteErr error
	// Match HandleRequestBody: HTTPRoute is only used when no explicit routing algorithm is set.
	// Do not validate HTTPRoute on errors for least-request, pd, random, etc. (avoids misleading
	// "httproute not found" appended to real upstream errors like 404).
	if routingCtx == nil || routingCtx.Algorithm == routing.RouterNotSet {
		httprouteErr = s.validateHTTPRouteStatus(ctx, model)
	}

	_, span := tracer.Start(ctx, "process.response_error_processing_with_headers")
	defer span.End()

	if errMsg != "" && httprouteErr != nil {
		errMsg = fmt.Sprintf("%s. %s", errMsg, httprouteErr.Error())
	} else if errMsg == "" && httprouteErr != nil {
		errMsg = httprouteErr.Error()
	}
	klog.ErrorS(nil, "request end", "requestID", requestID, "errorCode", respErrorCode, "errorMessage", errMsg)

	// On a non-2xx upstream status the body often carries the engine's own OpenAI-style
	// error. Normalize it to a single envelope and pass it through verbatim instead of
	// re-wrapping the raw JSON into error.message. The HTTP status stays the
	// authoritative respErrorCode; the body's own code is preserved inside the body.
	if normalizedBody, code, ok := normalizeUpstreamErrorBody([]byte(errMsg), respErrorCode); ok {
		errHeaders := append(append([]*configPb.HeaderValueOption{}, headers...),
			util.BuildEnvoyProxyHeaders(nil, HeaderErrorResponseUnknown, "true")...)
		return util.BuildErrorResponseWithBody(code, normalizedBody, errHeaders)
	}

	// Determine appropriate error code based on HTTP status
	errorCode := ""
	switch respErrorCode {
	case 401:
		errorCode = ErrorCodeInvalidAPIKey
	case 503:
		errorCode = ErrorCodeServiceUnavailable
	}

	return util.GenerateErrorResponse(
		envoyTypePb.StatusCode(respErrorCode),
		headers,
		errMsg, errorCode, "")
}

func (s *Server) emitMetricsCounterHelper(metricName, model, status, statusCode string, routingCtx *types.RoutingContext) {
	if routingCtx == nil {
		routingCtx = &types.RoutingContext{Model: model}
	}
	labels := util.BuildGatewayPodMetricLabels(model, status, statusCode)
	if s.canaryRouting {
		// Same label set for every request while the feature is on, so the
		// counter's label schema never depends on which request arrives first.
		labels["canary"] = strconv.FormatBool(routingCtx.Canary)
	}
	metrics.EmitMetricToPrometheus(routingCtx, nil, metricName, &metrics.SimpleMetricValue{Value: 1.0}, labels)
}

func getMetricErr(resp *extProcPb.ImmediateResponse, metricLabel string) string {
	if resp == nil {
		return metricLabel
	}
	var headerValue string
	for _, opt := range resp.GetHeaders().GetSetHeaders() {
		if opt.Header != nil && opt.Header.Key == metricHeaderErr {
			if opt.Header.Value != "" {
				headerValue = opt.Header.Value
			} else {
				headerValue = string(opt.Header.RawValue)
			}
			break
		}
	}

	if headerValue != "" {
		return metricLabel + "_" + headerValue
	}
	return metricLabel
}
