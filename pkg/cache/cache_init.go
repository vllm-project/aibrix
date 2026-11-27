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
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/client_golang/prometheus"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
)

var (
	store = &Store{} // Global cache store instance
	once  sync.Once  // Singleton pattern control lock
)

// InitOptions configures the cache initialization behavior
type InitOptions struct {
	// IsGateway marks the caller as the gateway-plugins service.
	IsGateway bool

	// EnableKVSync configures whether to start the ZMQ KV event sync
	EnableKVSync bool

	// RedisClient is required for KVSync and other features. Can be nil.
	RedisClient *redis.Client

	// ModelRouterProvider is needed only by the gateway. Can be nil.
	ModelRouterProvider ModelRouterProviderFunc

	// DiscoveryProvider is an optional service discovery provider.
	// If set, it will be used instead of Kubernetes informers.
	// This enables standalone/development mode without Kubernetes.
	DiscoveryProvider discovery.Provider

	// DisableModelClaimPodBindings omits models advertised only through
	// ModelClaim runtime annotations on Pods. Use with a provider that does
	// not watch ModelClaims when claim discovery is disabled.
	DisableModelClaimPodBindings bool

	// ModelListMaxAge enables on-demand Kubernetes discovery verification for
	// the gateway model list when positive. Zero preserves the existing behavior.
	ModelListMaxAge time.Duration

	// DiscoveryCheckInterval enables the gateway's periodic discovery check
	// (see DiscoveryChecker) when positive. It applies only to Kubernetes
	// discovery; standalone mode has no API server to check.
	DiscoveryCheckInterval time.Duration

	// DiscoveryUnreachableThreshold is the age of the last successful discovery
	// check at which the gateway reports the API server unreachable.
	DiscoveryUnreachableThreshold time.Duration

	// SetDiscoveryReadiness, when set, makes readiness follow the discovery
	// check (--readiness-follows-discovery): it is called with false when this
	// replica leaves rotation and with true when it returns. It needs the
	// discovery check and Redis; without either it is never called.
	SetDiscoveryReadiness func(serving bool)
}

const (
	// For output predictor
	maxInputTokens  = 1024 * 1024       // 1M
	maxOutputTokens = 1024 * 1024       // 1M
	movingWindow    = 240 * time.Second // keep window same with window size of GPU optimizer.
)

// Store contains core data structures and components of the caching system
type Store struct {
	mu                  sync.RWMutex            // Read-write lock for concurrency safety
	initialized         bool                    // Initialization status flag
	redisClient         *redis.Client           // Shared client; context deadlines are off by default. The derived clients below enable them.
	admitRedisClient    *redis.Client           // Context deadlines and no retries for admission; hooks added with AddHook are not inherited.
	readRedisClient     *redis.Client           // Context deadlines for routing reads; hooks added with AddHook are not inherited.
	prometheusApi       prometheusv1.API        // Prometheus API client
	modelRouterProvider ModelRouterProviderFunc // Function to get model router

	disableModelClaimBindings bool // Whether to ignore ModelClaim Pod annotations

	// outputRateMinSamples overrides AIBRIX_OUTPUT_RATE_MIN_SAMPLES for this store when set
	// (see minOutputRateSamples).
	outputRateMinSamples *int

	// Metrics related fields
	subscribers          []metrics.MetricSubscriber    // List of metric subscribers
	metrics              map[string]any                // Generic metric storage
	pendingLoadProvider  CappedLoadProvider            // Provider that defines load in terms of pending requests.
	numRequestsTraces    int32                         // Request trace counter
	engineMetricsFetcher *metrics.EngineMetricsFetcher // Centralized typed metrics fetcher

	// Request trace fields
	enableTracing bool                                   // Default to load from enableGPUOptimizerTracing, can be configured.
	requestTrace  *utils.SyncMap[string, *RequestTrace]  // Request trace data (model_name -> *RequestTrace)
	podStats      utils.SyncMap[string, *podStatsRecord] // Request stats data bound to request completion, not pod lifetime.

	// Pod related storage
	metaPods utils.SyncMap[string, *Pod] // pod_namespace/pod_name -> *Pod

	// recentlyDeletedPods holds realtime-counter snapshots for pods just removed
	// from metaPods, keyed the same way, so a fast re-add of the same pod key
	// (see deletedPodSnapshot in informers.go) can resume its request-tracking
	// counters instead of restarting at zero.
	recentlyDeletedPods utils.SyncMap[string, *deletedPodSnapshot]
	// nextStatsGeneration issues statsGeneration values for freshly added
	// cache pods (not resumes). Never reused for the process lifetime so a
	// stale completion cannot match a later generation of the same pod key.
	nextStatsGeneration atomic.Int64

	// lastPodReadySince is the running max of Pod.readySince (see storeIfGreater), which backs
	// LatestPodReadySince's O(1) check for whether any pod can still be ramping.
	lastPodReadySince atomic.Int64

	// podStatsMu stripes per-pod-key locks (see podStatsLockFor in cache_trace.go),
	// synchronizing running-request counter mutations (addPodStats/donePodStats) against
	// the pod delete/re-add resume cycle (deletePodLocked/addPodLocked in informers.go)
	// for the same pod identity. A fixed-size stripe -- rather than a lock per pod key --
	// avoids unbounded growth as distinct pod keys accumulate over the process lifetime.
	podStatsMu [podStatsLockStripes]sync.Mutex

	// Model related storage
	metaModels utils.SyncMap[string, *Model] // model_name -> *Model
	// ModelClaim advertisements include non-routable port-0 states and are kept
	// separate from metaModels by construction.
	modelClaims modelClaimState
	// modelConfigs holds the model config JSON that discovery supplied per
	// model (model_name -> config), read through ModelConfigCache.
	modelConfigs utils.SyncMap[string, string]

	// Deploymnent related storage
	enableProfileCaching bool                                    // Default to load from enableModelGPUProfileCaching, can be configured.
	deploymentProfiles   utils.SyncMap[string, *ModelGPUProfile] // aibrix:profile_[model_name]_[deployment_name] -> *ModelGPUProfile

	// buffer for sync map operations
	bufferPod   *Pod
	bufferModel *Model

	// podMetricsWorkerCount
	// Number of concurrent workers used to update Pod metrics
	podMetricsWorkerCount int

	// podMetricsJobs shares the bounded worker pool between pods and ModelClaim endpoints.
	podMetricsJobs chan podMetricsJob

	// podMetricsBackoff tracks per-pod fetch failure backoff for metrics collection.
	podMetricsBackoff utils.SyncMap[string, *podMetricsBackoffState]

	// podMetricsScheduling tracks queued or in-flight pod metrics jobs.
	podMetricsScheduling utils.SyncMap[string, *podMetricsSchedulingState]

	// nodeGPUTypes lazily resolves and caches standard GPU SKU labels from
	// scheduled Kubernetes Nodes via least-privilege Nodes().Get(nodeName).
	nodeGPUTypes *nodeGPUTypeResolver

	// Sync prefix indexer - only created when KV sync is enabled
	syncPrefixIndexer *syncindexer.SyncPrefixHashTable

	// KV event management - optional enhancement
	kvEventManager *KVEventManager

	// Prometheus event queue
	promqlJobs chan *Pod

	// Copy-on-write list of registered request trackers: RegisterRequestTracker
	// serializes mutations under requestTrackersMu while request hot paths read
	// requestTrackers lock-free.
	requestTrackersMu sync.Mutex
	requestTrackers   atomic.Pointer[[]RequestTracker]

	// List of registered pod lifecycle listeners (see PodLifecycleListener).
	podLifecycleListeners []PodLifecycleListener

	// podQuarantine, when set, names pods whose scrape and series are paused
	// (see PodQuarantineChecker). Read by the metrics loops, set at startup.
	podQuarantine atomic.Pointer[PodQuarantineChecker]

	// gatewaySnapshotCache holds the last published snapshot of all gateway pod entries from
	// Redis, keyed by Redis key → fields. Swapped atomically by initGatewaySnapshotSync; Load()
	// returns map[string]map[string]string, the map the tick reads anyway, so storing it costs
	// nothing. Production code reads gatewayRemoteRunning instead, which carries read times; this
	// raw view is kept for tests and debugging until the snapshot sync is replaced (#3442).
	gatewaySnapshotCache atomic.Value
	// gatewayRemoteRunning holds, for each pod key, the requests_running that the other gateway
	// instances reported in the latest snapshot, each with when it was read. It is
	// derived from the same read as gatewaySnapshotCache when that is swapped, so
	// GetPodsRunningRequestsApprox and syncRunningRequestsGlobally answer with one map lookup
	// per pod instead of parsing every gateway's fields.
	gatewayRemoteRunning atomic.Pointer[remoteRunningSnapshot]
	// snapshotClock is the clock the snapshot sync stamps read times with and that
	// GetPodsRunningRequestsApprox and syncRunningRequestsGlobally judge their age by. Nil means
	// time.Now; tests set it, before starting the sync, to age counts without sleeping.
	snapshotClock func() time.Time
	// remoteRunningReader, when set, is where GetPodsRunningRequestsApprox and
	// syncRunningRequestsGlobally take the other gateways' counts from instead of
	// gatewayRemoteRunning, and what readPodsSharedRoutingState refreshes. Set once at startup
	// when Redis is configured and AIBRIX_REMOTE_RUNNING_READER_ENABLED is enabled (default true, #3442).
	remoteRunningReader atomic.Pointer[remoteRunningReader]
	// gatewaySnapshotErrorLog rate-limits the Error-level log of failing snapshot ticks. Nil
	// means initGatewaySnapshotSync creates one; tests set it to capture lines.
	gatewaySnapshotErrorLog *rateLimitedErrorLog

	// modelReplicaEmitted tracks pods currently exported via model_replicas for stale-series cleanup.
	modelReplicaEmitted utils.SyncMap[string, modelReplicaState]

	// modelListHealth is set only for opt-in Kubernetes model-list verification.
	modelListHealth *discovery.ModelListHealth

	// runningRequestsPendingPrunes is Redis hash key -> gateway IDs that a read
	// excluded from a live sum. Reads only enqueue; heartbeat hygiene drains this
	// (see enqueueDeadRunningRequestsPrune / flushPendingRunningRequestsPrunes).
	runningRequestsPendingPrunes utils.SyncMap[string, []string]
	// runningRequestsHygieneBusy is true while one coalesced async hygiene pass
	// (PEXPIRE in-flight hashes + drain pending prunes + repair drifted own fields) is
	// running. Extra heartbeat ticks skip rather than stacking goroutines.
	runningRequestsHygieneBusy atomic.Bool
	// runningRequestsDrift is, per pod hash key, how long this gateway's own Redis
	// field has disagreed with its local running count (see reconcileOwnRunningRequests).
	// Only the hygiene pass touches it, and runningRequestsHygieneBusy keeps that to one
	// at a time, so it needs no lock.
	runningRequestsDrift map[string]runningRequestsDriftState
	// runningRequestsClockOffsetMillis is (Redis server time - this process's local
	// time), in milliseconds, as of the most recent successful liveness heartbeat.
	// Every gateway instance stamps its heartbeat and computes liveness cutoffs from
	// time.Now().UnixMilli()+offset instead of raw time.Now() -- see
	// writeRunningRequestsLivenessHeartbeat / redisNowMillis -- so that clock skew
	// between gateway pods' local clocks cannot make one instance look live or dead
	// to another under the tight runningRequestsLivenessWindow. Zero until the first
	// heartbeat completes, which just reproduces pre-sync (assume-synced) behavior
	// for that one tick.
	runningRequestsClockOffsetMillis atomic.Int64
	// decodeLedger publishes this gateway's token_load decode ledger to Redis once
	// a router registers it (see PublishDecodeLedger); nil until then.
	decodeLedger atomic.Pointer[decodeLedgerPublisher]
}

// Get retrieves the cache instance
// Returns:
//
//	Cache: Cache interface instance
//	error: Returns error if cache is not initialized
func Get() (Cache, error) {
	if !store.initialized {
		return nil, errors.New("cache is not initialized")
	}
	return store, nil
}

// New creates a new cache store instance
// Parameters:
//
//	redisClient: Redis client instance
//	prometheusApi: Prometheus API client
//
// Returns:
//
//	Store: Initialized cache store instance
func New(redisClient *redis.Client, prometheusApi prometheusv1.API, modelRouterProvider ModelRouterProviderFunc) *Store {
	podMetricsWorkerCount := loadPodMetricsWorkerCount()
	podMetricsJobQueueSize := loadPodMetricsJobQueueSize(podMetricsWorkerCount)

	var readRedisClient *redis.Client
	if redisClient != nil {
		readRedisClient = utils.NewRedisClientWithContextTimeout(redisClient.Options())
	}
	store = &Store{
		initialized:           true,
		redisClient:           redisClient,
		admitRedisClient:      admitRunningRequestsClient(redisClient),
		readRedisClient:       readRedisClient,
		prometheusApi:         prometheusApi,
		enableTracing:         enableGPUOptimizerTracing,
		requestTrace:          &utils.SyncMap[string, *RequestTrace]{},
		modelRouterProvider:   modelRouterProvider,
		podMetricsWorkerCount: podMetricsWorkerCount,
		podMetricsJobs:        make(chan podMetricsJob, podMetricsJobQueueSize),
		engineMetricsFetcher:  metrics.NewEngineMetricsFetcher(), // Initialize centralized typed metrics fetcher
		enableProfileCaching:  enableModelGPUProfileCaching,
	}

	// Start podMetrics worker pool
	for w := 0; w < store.podMetricsWorkerCount; w++ {
		go store.worker(store.podMetricsJobs)
	}

	return store
}

func (c *Store) readClient() *redis.Client {
	if c.readRedisClient != nil {
		return c.readRedisClient
	}
	return c.redisClient // Test stores built without New may supply their own client and hooks.
}

// NewForTest initializes the cache store for testing purposes, it can be repeated call for reset.
func NewForTest() *Store {
	store := &Store{
		initialized:          true,
		enableTracing:        enableGPUOptimizerTracing,
		enableProfileCaching: enableModelGPUProfileCaching,
		engineMetricsFetcher: metrics.NewEngineMetricsFetcher(), // Initialize centralized typed metrics fetcher
	}
	if store.enableTracing {
		store.requestTrace = &utils.SyncMap[string, *RequestTrace]{}
	}
	if store.enableProfileCaching {
		initProfileCache(store, nil, true)
	}
	return store
}

func NewWithPodsForTest(pods []*v1.Pod, model string) *Store {
	return InitWithPods(NewForTest(), pods, model)
}

func NewWithPodsMetricsForTest(pods []*v1.Pod, model string, podMetrics map[string]map[string]metrics.MetricValue) *Store {
	cache := InitWithPodsMetrics(InitWithPods(NewForTest(), pods, model), podMetrics)
	return InitWithPodsModelMetrics(cache, podMetrics)
}

func NewWithPodsModelMetricsForTest(pods []*v1.Pod, model string, podMetrics map[string]map[string]metrics.MetricValue) *Store {
	return InitWithPodsModelMetrics(InitWithPods(NewForTest(), pods, model), podMetrics)
}

// InitWithModelRouterProvider initializes the cache store with model router provider for testing purposes, it can be repeated call for reset.
// Call this function before InitWithPods for expected behavior.
func InitWithModelRouterProvider(st *Store, modelRouterProvider ModelRouterProviderFunc) *Store {
	st.modelRouterProvider = modelRouterProvider
	return st
}

// InitWithRequestTrace initializes the cache store with request trace.
func InitWithRequestTrace(st *Store) *Store {
	if !st.enableTracing {
		st.enableTracing = true
		st.requestTrace = &utils.SyncMap[string, *RequestTrace]{}
	}
	return st
}

// InitWithProfileCache initializes the cache store with request trace.
func InitWithProfileCache(st *Store) *Store {
	if !st.enableProfileCaching {
		st.enableProfileCaching = true
		initProfileCache(st, nil, true)
	}
	return st
}

// InitWithPods initializes the cache store with pods for testing purposes, it can be repeated call for reset.
func InitWithPods(st *Store, pods []*v1.Pod, model string) *Store {
	for _, pod := range pods {
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		pod.Labels[modelIdentifier] = model
		st.addPod(pod)
	}
	return st
}

// InitWithAsyncPods initializes the cache store with pods initialized in an async way, this simulate the timeline of how store initializes
func InitWithAsyncPods(st *Store, pods []*v1.Pod, model string) <-chan *Store {
	ret := make(chan *Store, 1)
	var wait sync.WaitGroup
	for _, pod := range pods {
		wait.Add(1)
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		pod.Labels[modelIdentifier] = model
		go func() {
			st.addPod(pod)
			wait.Done()
		}()
	}
	go func() {
		wait.Wait()
		ret <- st
		close(ret)
	}()
	return ret
}

// InitWithPodsMetrics initializes the cache store with pods metrics for testing purposes, it can be repeated call for reset.
func InitWithPodsMetrics(st *Store, podMetrics map[string]map[string]metrics.MetricValue) *Store {
	st.metaPods.Range(func(key string, metaPod *Pod) bool {
		_, podName, ok := utils.ParsePodKey(key)
		if !ok {
			return true
		}
		if podmetrics, ok := podMetrics[podName]; ok {
			for metricName, metric := range podmetrics {
				if err := st.updatePodRecord(metaPod, "", metricName, metrics.PodMetricScope, metric); err != nil {
					return false
				}
				// Keep the local running-requests atomic in sync with any
				// RealtimeNumRequestsRunning value tests configure here: it's the
				// source of truth for GetPodRunningRequests/GetPodsRunningRequests
				// (the cross-gateway aggregate's local fallback), which routing code
				// reads instead of this metric map -- see cache_running_requests.go.
				if metricName == metrics.RealtimeNumRequestsRunning {
					atomic.StoreInt32(&metaPod.runningRequests, int32(metric.GetSimpleValue()))
				}
			}
		}
		return true
	})
	return st
}

// InitWithPodsModelMetrics initializes the cache store with pods modelMetrics for testing purposes, it can be repeated call for reset.
func InitWithPodsModelMetrics(st *Store, podMetrics map[string]map[string]metrics.MetricValue) *Store {
	st.metaPods.Range(func(key string, metaPod *Pod) bool {
		_, podName, ok := utils.ParsePodKey(key)
		if !ok {
			return true
		}
		if podmetrics, ok := podMetrics[podName]; ok {
			modelName, _ := constants.ModelNameFromMetadata(metaPod.Labels, metaPod.Annotations)
			for metricName, metric := range podmetrics {
				if err := st.updatePodRecord(metaPod, modelName, metricName, metrics.PodModelMetricScope, metric); err != nil {
					return false
				}
			}
		}
		return true
	})
	return st
}

// InitForTest initialize the global store object for testing.
func InitForTest() *Store {
	store = NewForTest()
	return store
}

// InitWithOptions initializes the cache store with configurable behavior
// Parameters:
//
//	config: Kubernetes configuration
//	stopCh: Stop signal channel
//	opts: Configuration options for initialization
//
// Returns:
//
//	*Store: Pointer to initialized store instance
func InitWithOptions(config *rest.Config, stopCh <-chan struct{}, opts InitOptions) *Store {
	once.Do(func() {
		// Log initialization based on configuration
		service := serviceIdentity(opts)

		klog.InfoS("initialize cache",
			"service", service,
			"enableKVSync", opts.EnableKVSync,
			"hasRedisClient", opts.RedisClient != nil,
			"hasModelRouterProvider", opts.ModelRouterProvider != nil,
			"enableModelGPUProfileCaching", enableModelGPUProfileCaching,
			"enableGPUOptimizerTracing", enableGPUOptimizerTracing)

		// Configure cache components based on service needs
		if service == "metadata" || service == "controllers" {
			enableGPUOptimizerTracing = false
			enableModelGPUProfileCaching = false
		}

		// Create store with provided dependencies
		store = New(opts.RedisClient, initPrometheusAPI(config), opts.ModelRouterProvider)
		store.disableModelClaimBindings = opts.DisableModelClaimPodBindings

		// Initialize service discovery — all modes go through the Provider interface
		provider := opts.DiscoveryProvider
		if provider == nil {
			// Default: Kubernetes informer-based discovery. Only the gateway
			// watches ModelClaims, to answer for a claimed model that no pod
			// advertises yet.
			kubernetesProvider := discovery.NewKubernetesProvider(config)
			if opts.IsGateway {
				kubernetesProvider.WithModelClaims()
			}
			provider = kubernetesProvider
		}
		if opts.ModelListMaxAge > 0 {
			switch selected := provider.(type) {
			case *discovery.KubernetesProvider:
				selected.WithModelListHealth(opts.ModelListMaxAge)
			case *discovery.StaticProvider:
				// Static discovery has no continuing watch after its file is loaded.
			default:
				klog.Fatalf("Model-list verification is unsupported by discovery provider %q", provider.Type())
			}
		}
		if opts.IsGateway && config != nil {
			if kubeClient, err := kubernetes.NewForConfig(config); err != nil {
				klog.V(2).InfoS("Skipping node GPU SKU resolver: failed to create Kubernetes client", "err", err)
			} else {
				// Initialize before initDiscoveryProvider so initial informer pod
				// callbacks see nodeGPUTypes without racing and prefetch GPU SKUs.
				store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stopCh)
			}
		}
		if err := initDiscoveryProvider(store, provider, stopCh); err != nil {
			klog.Fatalf("Failed to initialize discovery provider: %v", err)
		}
		klog.InfoS("Using discovery provider", "type", provider.Type())
		if opts.IsGateway {
			startDiscoveryChecker(store, config, provider, opts, prometheus.DefaultRegisterer, stopCh)
			if err := initPodOutstandingCollector(store, prometheus.DefaultRegisterer, stopCh); err != nil {
				klog.ErrorS(err, "Failed to register pod outstanding requests collector")
			}
			if err := initPodGatewayMetricsCollector(store, prometheus.DefaultRegisterer, stopCh); err != nil {
				klog.ErrorS(err, "Failed to register pod gateway metrics collector")
			}
			if err := initPodOutputRateCollector(store, prometheus.DefaultRegisterer, stopCh); err != nil {
				klog.ErrorS(err, "Failed to register pod output rate collector")
			}
			if err := initReadyReplicasCollector(store, prometheus.DefaultRegisterer, stopCh); err != nil {
				klog.ErrorS(err, "Failed to register ready replicas collector")
			}
		}
		initMetricsCache(store, stopCh)

		// Initialize profile cache if enabled
		if store.enableProfileCaching {
			initProfileCache(store, stopCh, false)
		}

		// Initialize trace cache if enabled and Redis is available
		if store.enableTracing && opts.RedisClient != nil {
			initTraceCache(opts.RedisClient, stopCh)
		}

		// Initialize gateway snapshot sync if Redis is available.
		// Start the remote running reader first so snapshot sync sees whether it is active and
		// skips its SCAN + cross-gateway read phase.
		if opts.RedisClient != nil {
			initRemoteRunningReader(store, stopCh)
			klog.Info("Initializing gateway snapshot sync")
			initGatewaySnapshotSync(store, stopCh)
		}

		// Initialize the real-time running-requests liveness heartbeat if Redis is
		// available -- see cache_running_requests.go.
		if opts.RedisClient != nil {
			klog.Info("Initializing running-requests liveness heartbeat")
			initRunningRequestsLiveness(store, stopCh)
		}

		// Initialize KV event sync if enabled
		if opts.EnableKVSync {
			if opts.RedisClient == nil {
				klog.Fatalf("InitOptions: EnableKVSync is true but RedisClient is nil")
			}
			if err := store.initKVEventSync(); err != nil {
				klog.Errorf("Failed to initialize KV event sync: %v", err)
				// Continue without KV sync - this is not a fatal error
			}
		}
	})

	return store
}

// serviceIdentity returns the component identity implied by opts.
func serviceIdentity(opts InitOptions) string {
	switch {
	case opts.IsGateway:
		return "gateway"
	case opts.RedisClient != nil:
		return "metadata"
	default:
		return "controllers"
	}
}

// initMetricsCache initializes metrics cache update loop
// Parameters:
//
//	store: Cache store instance
//	stopCh: Stop signal channel
func initMetricsCache(store *Store, stopCh <-chan struct{}) {
	ticker := time.NewTicker(podMetricRefreshInterval)
	store.initPromQLWorker(stopCh)
	go func() {
		for {
			select {
			case <-ticker.C:
				// Periodically update metrics
				store.updatePodMetrics()
				store.updateModelMetrics()
				if klog.V(5).Enabled() {
					store.debugInfo()
				}
			case <-stopCh:
				ticker.Stop()
				return
			}
		}
	}()
}

// startDiscoveryChecker starts the periodic discovery check for Kubernetes
// discovery and returns it, or returns nil when the check is disabled or there
// is no API server to check. Its metrics are registered only when it starts.
func startDiscoveryChecker(store *Store, config *rest.Config, provider discovery.Provider, opts InitOptions,
	reg prometheus.Registerer, stopCh <-chan struct{}) *DiscoveryChecker {
	if opts.DiscoveryCheckInterval <= 0 {
		return nil
	}
	kubernetesProvider, ok := provider.(*discovery.KubernetesProvider)
	if !ok || config == nil {
		klog.InfoS("Discovery check disabled: discovery does not use the Kubernetes API server", "provider", provider.Type())
		return nil
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.ErrorS(err, "Discovery check disabled: cannot create a Kubernetes client")
		return nil
	}
	checkOpts := DiscoveryCheckOptions{
		Interval:             opts.DiscoveryCheckInterval,
		UnreachableThreshold: opts.DiscoveryUnreachableThreshold,
		Reachability:         PodListReachability(client),
		// Read once, before Run, bounded like a reachability check.
		WatchResourceVersion: KubernetesWatchProgress(config, kubernetesProvider, opts.DiscoveryCheckInterval/2),
	}
	if health := store.modelListHealth; health != nil {
		checkOpts.Consistency = health
	}
	checker, err := NewDiscoveryChecker(checkOpts)
	if err != nil {
		klog.ErrorS(err, "Discovery check disabled")
		return nil
	}
	if err := checker.Register(reg); err != nil {
		klog.ErrorS(err, "Discovery check disabled: cannot register its metrics")
		return nil
	}
	startDiscoveryReadiness(store, checker, opts, reg)
	go checker.Run(stopCh)
	klog.InfoS("Discovery check started", "interval", opts.DiscoveryCheckInterval,
		"unreachableThreshold", opts.DiscoveryUnreachableThreshold, "consistency", checkOpts.Consistency != nil)
	return checker
}

// startDiscoveryReadiness attaches readiness to the checker when
// opts.SetDiscoveryReadiness is set. It must run before checker.Run.
func startDiscoveryReadiness(store *Store, checker *DiscoveryChecker, opts InitOptions, reg prometheus.Registerer) {
	if opts.SetDiscoveryReadiness == nil {
		return
	}
	if store.redisClient == nil {
		klog.ErrorS(nil, "Readiness does not follow discovery: it needs Redis to count gateway peers")
		return
	}
	readiness, err := NewDiscoveryReadiness(DiscoveryReadinessOptions{
		// The shared client ignores context deadlines; this one honours them
		// and does not retry, so each exchange ends within its timeout.
		Client:               store.readClient(),
		Self:                 runningRequestsGatewayInstanceID,
		NowMillis:            store.redisNowMillis,
		Interval:             opts.DiscoveryCheckInterval,
		UnreachableThreshold: opts.DiscoveryUnreachableThreshold,
		Unreachable:          checker.Unreachable,
		SetServing:           opts.SetDiscoveryReadiness,
	})
	if err == nil {
		err = readiness.Register(reg)
	}
	if err != nil {
		klog.ErrorS(err, "Readiness does not follow discovery")
		return
	}
	checker.onCheck = readiness.OnCheck
	klog.InfoS("Readiness follows discovery: this replica leaves rotation while it cannot read from the API server and at least half of the live gateway replicas can")
}

// initDiscoveryProvider initializes the cache using a discovery provider.
// All initial state and ongoing changes are delivered through Watch().
func initDiscoveryProvider(store *Store, provider discovery.Provider, stopCh <-chan struct{}) error {
	apply := func(ev discovery.WatchEvent) bool {
		return handleDiscoveryObject(store, ev.Type, ev.Object, ev.OldObject)
	}
	var err error
	if kubernetesProvider, ok := provider.(*discovery.KubernetesProvider); ok && kubernetesProvider.ModelListHealth() != nil {
		err = kubernetesProvider.WatchApplied(apply, stopCh)
		if err == nil {
			store.modelListHealth = kubernetesProvider.ModelListHealth()
		}
	} else {
		err = provider.Watch(func(ev discovery.WatchEvent) { apply(ev) }, stopCh)
	}
	if err != nil {
		return fmt.Errorf("failed to initialize discovery provider: %w", err)
	}
	return nil
}

func handleDiscoveryObject(store *Store, evType discovery.EventType, obj, oldObj any) bool {
	switch o := obj.(type) {
	case *v1.Pod:
		switch evType {
		case discovery.EventAdd:
			store.addPod(o)
		case discovery.EventUpdate:
			oldPod, ok := oldObj.(*v1.Pod)
			if !ok {
				klog.Errorf("Pod update event for %s/%s with incorrect old object type: %T", o.Namespace, o.Name, oldObj)
				return false
			}
			store.updatePod(oldPod, o)
		case discovery.EventDelete:
			store.deletePod(o)
		}
	case *modelv1alpha1.ModelAdapter:
		switch evType {
		case discovery.EventAdd:
			store.addModelAdapter(o)
		case discovery.EventUpdate:
			oldAdapter, ok := oldObj.(*modelv1alpha1.ModelAdapter)
			if !ok {
				klog.Errorf("ModelAdapter update event for %s/%s with incorrect old object type: %T", o.Namespace, o.Name, oldObj)
				return false
			}
			store.updateModelAdapter(oldAdapter, o)
		case discovery.EventDelete:
			store.deleteModelAdapter(o)
		}
	case *modelv1alpha1.ModelClaim:
		switch evType {
		case discovery.EventAdd, discovery.EventUpdate:
			store.setModelClaim(o)
		case discovery.EventDelete:
			store.deleteModelClaim(o)
		}
	case *discovery.ModelConfig:
		switch evType {
		case discovery.EventAdd, discovery.EventUpdate:
			store.setModelConfig(o)
		case discovery.EventDelete:
			store.deleteModelConfig(o)
		}
	default:
		klog.Warningf("Discovery event with unknown object type: %T", obj)
		return false
	}
	return true
}

// initMetricsCache initializes metrics cache update loop
// Parameters:
//
//	store: Cache store instance
//	stopCh: Stop signal channel
func initProfileCache(store *Store, stopCh <-chan struct{}, forTesting bool) {
	store.pendingLoadProvider = newPendingLoadProvider(store)
	if forTesting {
		return
	}
	// Skip initialization below during testing
	if store.redisClient == nil {
		// Deployment profiles are stored in Redis by the GPU optimizer.
		// Without Redis (e.g. gateway-plugin standalone mode) there is
		// nothing to sync, so skip the refresh loop instead of crashing
		// on the first tick in updateDeploymentProfiles.
		klog.Warning("Redis client is nil, skipping deployment profile cache updates")
		return
	}
	ticker := time.NewTicker(defaultModelGPUProfileRefreshInterval)
	go func() {
		for {
			select {
			case <-ticker.C:
				// Periodically update metrics
				store.updateDeploymentProfiles(context.Background())
			case <-stopCh:
				ticker.Stop()
				return
			}
		}
	}()
}

// initTraceCache initializes request tracing cache
// Parameters:
//
//	redisClient: Redis client instance
//	stopCh: Stop signal channel
func initTraceCache(redisClient *redis.Client, stopCh <-chan struct{}) {
	// Calculate time offset for window alignment
	tickerOffset := time.Duration(time.Now().UnixNano()) % RequestTraceWriteInterval
	var traceAlignmentTimer *time.Timer
	var traceTicker *time.Ticker

	// Select alignment method based on offset
	if tickerOffset > MaxRequestTraceIntervalOffset {
		traceAlignmentTimer = time.NewTimer(RequestTraceWriteInterval - tickerOffset)
	} else {
		traceTicker = time.NewTicker(RequestTraceWriteInterval)
	}

	go func() {
		if redisClient == nil {
			return
		}
		if traceAlignmentTimer != nil {
			// Wait for time window alignment, but bail out early if shutdown is
			// requested during the alignment phase to avoid leaking the Timer.
			select {
			case <-traceAlignmentTimer.C:
			case <-stopCh:
				traceAlignmentTimer.Stop()
				return
			}
			traceAlignmentTimer = nil
			traceTicker = time.NewTicker(RequestTraceWriteInterval)
		}
		klog.Infof("trace ticker start at %s", time.Now())
		for {
			select {
			case <-traceTicker.C:
				// Periodically write trace data to storage
				if atomic.LoadInt32(&store.numRequestsTraces) == 0 {
					continue
				}
				t := time.Now().Unix()
				roundT := t - t%int64(RequestTraceWriteInterval/time.Second)
				store.writeRequestTraceToStorage(roundT)
			case <-stopCh:
				traceTicker.Stop()
				return
			}
		}
	}()
}

// initKVEventSync initializes the KV event synchronization system
func (s *Store) initKVEventSync() error {
	klog.Info("Initializing KV event synchronization")

	// Check if KV sync should be enabled
	kvSyncEnabled := utils.LoadEnvBool(constants.EnvPrefixCacheKVEventSyncEnabled, false)
	remoteTokenizerEnabled := utils.LoadEnvBool(constants.EnvPrefixCacheUseRemoteTokenizer, false)

	// Early return if not enabled
	if !kvSyncEnabled {
		klog.Info("KV event sync is disabled")
		return nil
	}

	if !remoteTokenizerEnabled {
		klog.Warning("KV sync requires remote tokenizer, feature disabled")
		return nil
	}

	// Track initialization state for cleanup
	var initialized bool
	defer func() {
		if !initialized {
			s.cleanupKVEventSync()
		}
	}()

	// Create and validate event manager first
	s.kvEventManager = NewKVEventManager(s)
	if s.kvEventManager == nil {
		return fmt.Errorf("failed to create KV event manager")
	}

	// Validate configuration before allocating more resources
	//nolint:staticcheck // SA4023: always true in non-ZMQ build, but required for ZMQ build
	if err := s.kvEventManager.validateConfiguration(); err != nil {
		return fmt.Errorf("invalid KV event sync configuration: %w", err)
	}

	// Create sync indexer after validation passes - use shared singleton
	s.syncPrefixIndexer = syncindexer.GetSharedSyncPrefixHashTable()
	if s.syncPrefixIndexer == nil {
		return fmt.Errorf("failed to create sync prefix indexer")
	}

	// Start event manager
	if err := s.kvEventManager.Start(); err != nil {
		return fmt.Errorf("failed to start KV event sync: %w", err)
	}

	// Mark as successfully initialized
	initialized = true
	klog.Info("KV event synchronization initialized successfully")

	return nil
}

// cleanupKVEventSync cleans up partially initialized KV event sync resources
func (s *Store) cleanupKVEventSync() {
	klog.Info("Cleaning up KV event sync resources")

	// Stop event manager if it exists
	if s.kvEventManager != nil {
		s.kvEventManager.Stop()
		s.kvEventManager = nil
	}

	// Clear sync indexer reference
	// NOTE: Do NOT call Close() on the shared singleton instance
	// as it may still be used by other components (e.g., gateway router).
	// The singleton's lifecycle is managed globally and should only be
	// closed during process shutdown, not during Store cleanup.
	if s.syncPrefixIndexer != nil {
		s.syncPrefixIndexer = nil
	}
}

// GetSyncPrefixIndexer returns the sync prefix hash indexer
func (s *Store) GetSyncPrefixIndexer() *syncindexer.SyncPrefixHashTable {
	// Return sync indexer only if KV sync is enabled
	// Router will fall back to original indexer if this returns nil
	return s.syncPrefixIndexer
}

// Close gracefully shuts down the cache store
func (s *Store) Close() {
	klog.Info("Closing cache store")

	// Clean up KV event sync resources
	s.cleanupKVEventSync()

	// Stop publishing the decode ledger.
	if p := s.decodeLedger.Load(); p != nil {
		p.close()
	}

	// Close the derived clients owned by this store.
	if s.admitRedisClient != nil {
		_ = s.admitRedisClient.Close()
	}
	if s.readRedisClient != nil {
		_ = s.readRedisClient.Close()
	}

	// Other cleanup can be added here in the future
}

func (c *Store) enqueuePromQL(pod *Pod) {
	if c.promqlJobs == nil {
		return
	}
	// Non-blocking enqueue so slow PromQL queries do not affect the main path.
	select {
	case c.promqlJobs <- pod:
	default:
		// Drop when the queue is full (the next pod refresh cycle will enqueue again).
		klog.V(5).InfoS("PromQL queue full, dropping promql job", "pod", pod.Name)
	}
}

func (c *Store) initPromQLWorker(stopCh <-chan struct{}) {
	if c.prometheusApi == nil {
		klog.InfoS("Prometheus API is nil, skip initializing PromQL worker")
		return
	}
	c.promqlJobs = make(chan *Pod, 2*c.podMetricsWorkerCount)
	go c.promQueryLoop(stopCh)
}

func (c *Store) promQueryLoop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(promQueryInterval)
	defer ticker.Stop()

	// pendingPods keeps at most one pending job per pod key (ns/name).
	// If the same pod is enqueued multiple times, we overwrite with the latest *Pod.
	pendingPods := make(map[string]*Pod)

	// fifoKeys records the processing order of pending pod keys.
	// A key is appended only when it is first seen in pendingPods.
	fifoKeys := list.New()

	// Build stable key for dedupe/order.
	podKey := func(p *Pod) string {
		ns := p.Namespace
		if ns == "" && p.Pod != nil {
			ns = p.Namespace
		}
		return ns + "/" + p.Name
	}

	// Helper: enqueue into (pendingPods + fifoKeys) with dedupe.
	enqueuePending := func(key string, p *Pod) {
		if _, exists := pendingPods[key]; !exists {
			fifoKeys.PushBack(key) // first time seen: record order
		}
		pendingPods[key] = p // always keep latest pod pointer
	}

	for {
		select {
		case <-stopCh:
			return

		// Accept pods from worker and deduplicate.
		case p := <-c.promqlJobs:
			if p == nil || p.Pod == nil || !utils.FilterReadyPod(p.Pod) {
				continue
			}
			key := podKey(p)
			if key == "" || key == "/" {
				continue
			}
			enqueuePending(key, p)

		// Every tick, process exactly one pending pod to cap QPS.
		case <-ticker.C:
			if fifoKeys.Len() == 0 {
				continue
			}

			// Pop head key (FIFO).
			element := fifoKeys.Front()
			key := element.Value.(string)
			fifoKeys.Remove(element)

			// Get latest pod pointer and mark it as dequeued.
			p := pendingPods[key]
			delete(pendingPods, key)

			// Pod may become unready while waiting in queue.
			if p == nil || p.Pod == nil || !utils.FilterReadyPod(p.Pod) {
				continue
			}

			ctx, cancel := context.WithTimeout(context.Background(), promQueryTimeout)
			err := c.updateMetricFromPromQL(ctx, p)
			cancel()

			if err != nil {
				// Best-effort retry: put it back to the tail.
				enqueuePending(key, p)
			}
		}
	}
}
