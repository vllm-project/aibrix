// Copyright 2025 AIBrix Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build zmq
// +build zmq

package kvevent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
)

// Manager manages KV event subscriptions for vLLM pods
type Manager struct {
	// Dependencies injected via interfaces
	podProvider  PodProvider
	syncProvider SyncIndexProvider

	// startSubscriber optionally supplies the client startup operation. Set before use.
	startSubscriber func(*kvcache.ZMQClientConfig, kvcache.EventHandler) (*kvcache.ZMQClient, error)

	// Subscriber management
	subscribers utils.SyncMap[string, *kvcache.ZMQClient]

	// sleepStateAwake is the last observed engine_sleep_state "awake" reading
	// per (pod, model), keyed by sleepStateAwakeKey. Backs
	// CheckSleepStateBackstop's edge trigger.
	sleepStateAwake utils.SyncMap[string, bool]

	// Configuration
	enabled bool

	// Lifecycle management
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.RWMutex
	stopped bool
}

// NewManager creates a new KV event manager
func NewManager(podProvider PodProvider, syncProvider SyncIndexProvider) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	// Check configuration
	enabled := validateConfiguration()
	if enabled {
		// The aibrix_kvcache_zmq_* metrics exist only with KV event sync on.
		// They are registered here, before any pod event can create a ZMQ client,
		// because a client binds to them when it is created. InitializeMetrics
		// logs a registration failure; the clients then use no-op metrics and
		// sync carries on.
		_ = kvcache.InitializeMetrics()
	}

	return &Manager{
		podProvider:  podProvider,
		syncProvider: syncProvider,
		enabled:      enabled,
		ctx:          ctx,
		cancel:       cancel,
	}
}

// Start initializes the manager and begins processing
func (m *Manager) Start() error {
	if !m.enabled {
		klog.Info("KV event sync is disabled")
		return nil
	}

	// Verify dependencies with retry logic
	// Use 30s timeout for initialization as sync indexer startup can be slow
	// during controller bootstrap when many resources are being initialized
	initCtx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()

	// Wait for sync indexer to be ready with polling
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

IndexerReadyLoop:
	for {
		select {
		case <-initCtx.Done():
			return fmt.Errorf("sync indexer not available after timeout: %w", initCtx.Err())
		case <-ticker.C:
			_, err := m.syncProvider.GetSyncIndexer(initCtx)
			if err != nil {
				if errors.Is(err, ErrIndexerNotInitialized) {
					klog.V(2).Info("Sync indexer not yet available, waiting...")
					continue // Keep polling
				}
				return fmt.Errorf("failed to get sync indexer: %w", err)
			}
			// Success - indexer is ready
			break IndexerReadyLoop
		}
	}

	// Process existing pods
	err := m.podProvider.RangePods(initCtx, func(key string, podInfo *PodInfo) bool {
		if canSubscribeToPod(podInfo) {
			// Use anonymous function to properly scope the defer
			func() {
				// Use 5s timeout for individual pod subscriptions as ZMQ
				// connection establishment should be quick for healthy pods
				subCtx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
				defer cancel() // Now properly scoped to this function

				if err := m.subscribeToPod(subCtx, key, podInfo); err != nil {
					klog.Errorf("Failed to subscribe to pod %s: %v", key, err)
				}
			}()
		}
		return true // Continue iteration
	})

	if err != nil {
		return fmt.Errorf("failed to process existing pods: %w", err)
	}

	klog.Info("KV event manager started successfully")
	return nil
}

// Stop gracefully shuts down the manager
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	m.mu.Unlock()

	klog.Info("Stopping KV event manager")

	// Cancel context to signal shutdown
	if m.cancel != nil {
		m.cancel()
	}

	// Stop all subscribers
	m.subscribers.Range(func(key string, client *kvcache.ZMQClient) bool {
		client.Stop()
		return true
	})

	klog.Info("KV event manager stopped")
}

// OnPodAdd handles new pod additions
func (m *Manager) OnPodAdd(pod *v1.Pod) {
	if !m.enabled || !isPodReadyToSubscribe(pod) {
		return
	}

	// Check if manager is stopped before using its context
	m.mu.RLock()
	stopped := m.stopped
	m.mu.RUnlock()

	if stopped {
		return
	}

	// Use 5s timeout for pod operations as they involve simple ZMQ ops
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	// Get pod info
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	podInfo, exists := m.podProvider.GetPod(ctx, podKey)
	if !exists {
		klog.Warningf("Pod %s not found in provider", podKey)
		return
	}

	if err := m.subscribeToPod(ctx, podKey, podInfo); err != nil {
		klog.Errorf("Failed to subscribe to pod %s: %v", podKey, err)
	}
}

// OnPodUpdate handles pod updates
func (m *Manager) OnPodUpdate(oldPod, newPod *v1.Pod) {
	if !m.enabled {
		return
	}

	podKey := utils.GeneratePodKey(newPod.Namespace, newPod.Name)

	oldSubscribable := isPodSubscribable(oldPod)
	newSubscribable := isPodSubscribable(newPod)
	oldModel, oldLora := podEventIdentity(oldPod)
	newModel, newLora := podEventIdentity(newPod)
	// A new rank layout changes which sources the index holds for the pod.
	identityChanged := oldModel != newModel || oldLora != newLora ||
		podDPLayout(podKey, oldPod.Labels) != podDPLayout(podKey, newPod.Labels)
	cacheMoved := !isSamePod(oldPod, newPod)

	// A subscription is stale when the pod, its KV attribution (model/lora), or
	// its subscription state changed.
	stale := cacheMoved || oldSubscribable != newSubscribable || identityChanged
	// A pod that turns Ready gets its first subscription here. A pod that was
	// subscribed before a NotReady flap still has it, and subscribeToPod
	// returns at once.
	newReady := newSubscribable && utils.IsPodReady(newPod)
	becameReady := newReady && !utils.IsPodReady(oldPod)
	if !stale && !becameReady {
		return
	}

	if stale && oldSubscribable {
		m.unsubscribeFromPod(podKey)
	}
	// A restarted pod, a new attribution, or a pod that can no longer report
	// events owns this podKey now; entries from the previous state must not
	// stay in the index under the same key.
	if oldModel != "" && (cacheMoved || identityChanged || (oldSubscribable && !newSubscribable)) {
		m.purgePodPrefixCache(oldModel, oldLora, podKey)
	}
	// Not subscribable, or not Ready yet: the update that makes it Ready
	// subscribes it.
	if !newReady {
		return
	}

	// Check if manager is stopped before using its context
	m.mu.RLock()
	stopped := m.stopped
	m.mu.RUnlock()
	if stopped {
		return
	}

	// Build the subscription from the updated pod: the provider may still hold
	// the previous labels, and the handler pins the model/lora it subscribed
	// with for the lifetime of the client.
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	if err := m.subscribeToPod(ctx, podKey, podInfoFromPod(newPod)); err != nil {
		klog.Errorf("Failed to subscribe to pod %s: %v", podKey, err)
	}

	// Stop may have ranged over subscribers before this client was stored;
	// close it here so the subscription cannot outlive the manager.
	m.mu.RLock()
	stopped = m.stopped
	m.mu.RUnlock()
	if stopped {
		m.unsubscribeFromPod(podKey)
	}
}

// OnPodDelete handles pod deletion
func (m *Manager) OnPodDelete(pod *v1.Pod) {
	if !m.enabled {
		return
	}

	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	m.unsubscribeFromPod(podKey)

	modelName, loraID := podEventIdentity(pod)
	m.purgePodPrefixCache(modelName, loraID, podKey)
}

// podEventIdentity returns the model and LoRA the pod's KV events must be
// attributed to. A change means the existing subscription writes into the
// wrong context.
func podEventIdentity(pod *v1.Pod) (modelName string, loraID int64) {
	modelName, _ = constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	loraID = -1
	if loraStr := constants.GetLoraID(pod.Labels); loraStr != "" {
		if parsed, err := strconv.ParseInt(loraStr, 10, 64); err == nil {
			loraID = parsed
		}
	}
	return modelName, loraID
}

// podInfoFromPod builds the subscription info from the pod itself rather than
// from the provider cache, which can still hold the previous labels on update.
func podInfoFromPod(pod *v1.Pod) *PodInfo {
	modelName, _ := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	return &PodInfo{
		Name:      pod.Name,
		Namespace: pod.Namespace,
		PodIP:     pod.Status.PodIP,
		ModelName: modelName,
		Labels:    pod.Labels,
		Ready:     utils.IsPodReady(pod),
	}
}

// purgePodPrefixCache drops every prefix the sync index attributes to podKey
// under modelName, then updates the reverse index. It is a no-op when the
// manager is stopped or the pod carries no model.
func (m *Manager) purgePodPrefixCache(modelName string, loraID int64, podKey string) {
	if modelName == "" {
		return
	}
	m.mu.RLock()
	stopped := m.stopped
	m.mu.RUnlock()
	if stopped {
		return
	}

	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	syncIndexer, err := m.syncProvider.GetSyncIndexer(ctx)
	if err != nil {
		klog.Errorf("Failed to get sync indexer: %v", err)
		return
	}
	if err := syncIndexer.RemovePrefix(ctx, modelName, loraID, podKey); err != nil {
		klog.Errorf("Failed to remove prefix for pod %s: %v", podKey, err)
	}
}

// Internal methods

func canSubscribeToPod(podInfo *PodInfo) bool {
	return podInfo.Labels[constants.KVEventsEnabledLabel] == "true" &&
		podInfo.PodIP != "" &&
		podInfo.ModelName != "" &&
		podInfo.Ready
}

// Check if the pod can be subscribed
func isPodSubscribable(pod *v1.Pod) bool {
	_, hasModelName := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	return constants.IsKVEventsEnabled(pod.Labels) &&
		pod.Status.Phase == v1.PodRunning &&
		pod.Status.PodIP != "" &&
		hasModelName
}

// isPodReadyToSubscribe reports whether a subscription to the pod can start.
// A pod is first subscribed once it is Ready, not as soon as it is Running:
// vLLM binds its KV event sockets only after loading the model, before its API
// server accepts connections, so with a readiness probe on the API server the
// startup replay is answered at once instead of timing out. A pod without a
// readiness probe is Ready as soon as its containers start. A subscribed pod
// that later loses readiness keeps its subscription (see OnPodUpdate).
func isPodReadyToSubscribe(pod *v1.Pod) bool {
	return isPodSubscribable(pod) && utils.IsPodReady(pod)
}

// isSamePod reports whether two updates of a pod show the same engine, whose KV
// cache the index still describes. A container that restarts in place keeps
// the pod and its IP, but the restarted engine starts with an empty KV cache
// (issue #3728), so each container's restart count must match too. Every
// container counts, since none is known to be the engine, and a change in
// either direction counts: the count may be reset to 0 when a node restart
// clears the container runtime's state. A container is compared only when both
// updates carry its status.
func isSamePod(pod1 *v1.Pod, pod2 *v1.Pod) bool {
	if pod1.Status.PodIP != pod2.Status.PodIP {
		return false
	}
	restarts := make(map[string]int32, len(pod1.Status.ContainerStatuses))
	for _, status := range pod1.Status.ContainerStatuses {
		restarts[status.Name] = status.RestartCount
	}
	for _, status := range pod2.Status.ContainerStatuses {
		if count, ok := restarts[status.Name]; ok && count != status.RestartCount {
			return false
		}
	}
	return true
}

func (m *Manager) subscribeToPod(ctx context.Context, podKey string, podInfo *PodInfo) error {
	// Check if already subscribed
	if _, exists := m.subscribers.Load(podKey); exists {
		return nil
	}

	start := m.startSubscriber
	if start == nil {
		start = startZMQSubscriber
	}

	// One subscription per data-parallel rank, each attributing its blocks to
	// its own index source (see syncindexer.DPRankSource). Rank 0's source and
	// subscriber key are the pod key itself.
	layout := podDPLayout(podKey, podInfo.Labels)
	for rank := 0; rank < layout.size; rank++ {
		source := syncindexer.DPRankSource(podKey, rank)
		handler := &eventHandler{
			manager:   m,
			podKey:    source,
			modelName: podInfo.ModelName,
			loraID:    extractLoraID(podInfo.Labels),
		}
		config := kvcache.DefaultZMQClientConfig(source, podInfo.PodIP, podInfo.ModelName)
		config.PubPort = kvcache.DefaultPubPort + rank
		config.RouterPort = layout.replayBase + rank
		client, err := start(config, handler)
		if err != nil {
			// All or nothing: rank 0 stored would mark the pod subscribed, and
			// the next attempt would skip the ranks that failed.
			m.unsubscribeFromPod(podKey)
			return fmt.Errorf("failed to start ZMQ client for rank %d: %w", rank, err)
		}
		m.subscribers.Store(source, client)
	}

	klog.Infof("Subscribed to KV events for pod %s (model: %s, IP: %s, dp ranks: %d)",
		podKey, podInfo.ModelName, podInfo.PodIP, layout.size)

	return nil
}

// maxKVEventsDPSize caps the data-parallel ranks the gateway subscribes to per
// pod, one ZMQ client each, so a mistyped label cannot start thousands.
const maxKVEventsDPSize = 64

// dpLayout is how a pod's data-parallel ranks publish KV events.
type dpLayout struct {
	size       int // ranks, each on publisher port 5557 + rank
	replayBase int // replay port of rank 0; rank r uses replayBase + r
}

// podDPLayout reads the rank layout of the pod podKey from its labels (see
// constants.KVEventsDPSizeLabel). A size above maxKVEventsDPSize, or a layout
// whose publisher and replay port ranges overlap, cannot be what the engine
// bound, so the pod is then read as a single rank on the default ports, with a
// warning.
func podDPLayout(podKey string, labels map[string]string) dpLayout {
	layout := dpLayout{size: 1, replayBase: kvcache.DefaultRouterPort}
	if v := labels[constants.KVEventsReplayPortLabel]; v != "" {
		port, err := strconv.Atoi(v)
		if err != nil || port <= 0 || port > 65535 {
			klog.Warningf("Pod %s: ignoring %s=%q: not a port", podKey, constants.KVEventsReplayPortLabel, v)
		} else {
			layout.replayBase = port
		}
	}
	if v := labels[constants.KVEventsDPSizeLabel]; v != "" {
		size, err := strconv.Atoi(v)
		switch {
		case err != nil || size < 1:
			klog.Warningf("Pod %s: ignoring %s=%q: not a positive integer", podKey, constants.KVEventsDPSizeLabel, v)
		case size > maxKVEventsDPSize:
			klog.Warningf("Pod %s: ignoring %s=%q: more than %d ranks. Subscribing to rank 0 only.",
				podKey, constants.KVEventsDPSizeLabel, v, maxKVEventsDPSize)
		default:
			layout.size = size
		}
	}
	pub := kvcache.DefaultPubPort
	overlap := pub < layout.replayBase+layout.size && layout.replayBase < pub+layout.size
	if overlap || layout.replayBase+layout.size-1 > 65535 || pub+layout.size-1 > 65535 {
		klog.Warningf("Pod %s: KV event ports of %d ranks overlap or overflow (publisher from %d, replay from %d); "+
			"set %s to the engine's replay port. Subscribing to rank 0 only.",
			podKey, layout.size, pub, layout.replayBase, constants.KVEventsReplayPortLabel)
		layout.size = 1
		if layout.replayBase == pub {
			layout.replayBase = kvcache.DefaultRouterPort
		}
	}
	return layout
}

func startZMQSubscriber(config *kvcache.ZMQClientConfig, handler kvcache.EventHandler) (*kvcache.ZMQClient, error) {
	client := kvcache.NewZMQClient(config, handler)
	if err := client.Start(); err != nil {
		return nil, err
	}
	return client, nil
}

// PurgePodPrefixCache removes the cached prefix entries of source, one
// data-parallel rank of a pod (see syncindexer.DPRankSource), for
// (modelName, loraID) from the sync indexer, so a rank that wiped its KV cache
// stops being preferred by the prefix router (see issue #2287). The pod's other
// ranks keep theirs: each publishes its own AllBlocksCleared, and a client
// resets the view of its own rank alone. The AllBlocksCleared event handler
// calls it; CheckSleepStateBackstop does not, see its comment. A temporary
// sync-indexer error is swallowed as nil, since the event path has nothing to
// retry with.
func (m *Manager) PurgePodPrefixCache(ctx context.Context, modelName string, loraID int64, source string) error {
	syncIndexer, err := m.syncProvider.GetSyncIndexer(ctx)
	if err != nil {
		if IsTemporaryError(err) {
			klog.V(4).Infof("Temporary error getting sync indexer: %v", err)
			return nil
		}
		return fmt.Errorf("failed to get sync indexer: %w", err)
	}
	return syncIndexer.RemoveSource(ctx, modelName, loraID, source)
}

// sleepStateAwakeKey builds the CheckSleepStateBackstop tracker key. A pod
// serving several models is tracked per model, since RemovePrefix itself is
// scoped to one (modelName, loraID, podKey).
func sleepStateAwakeKey(podKey, modelName string) string {
	return podKey + "|" + modelName
}

// CheckSleepStateBackstop purges podKey's cached prefix entries for
// (modelName, loraID) on an awake-to-asleep transition of the engine's own
// sleep-state metric, backstopping the AllBlocksCleared event handler: an
// idle engine may never flush queued KV events (vLLM only does so from
// inside a scheduler step), and ZMQ delivery is lossy. See issue #2287.
// Callers pass awake as the engine_sleep_state{sleep_state="awake"} gauge
// value: nonzero means awake, zero means asleep at some level.
//
// Edge triggered, not level triggered: RemovePrefix takes the prefix
// router's write lock and is O(P) in cached prefixes for the model, so
// purging on every refresh tick a sleeping pod is observed would hold that
// lock once per refresh interval for as long as it stays asleep. The
// transition is the only interesting event.
//
// A (pod, model) pair not seen before is seeded as having been awake, so a
// gateway restart while a pod is already asleep still self-corrects: the
// first observation after restart reads as a transition and purges once,
// rather than leaving stale entries forever because no transition is ever
// observed.
//
// The tracked state only latches to asleep once RemovePrefix actually runs
// and succeeds. This deliberately does not go through PurgePodPrefixCache:
// that helper swallows a temporary indexer-not-ready error as nil for the
// AllBlocksCleared event handler, which has nothing to retry with. This
// caller does have a next observation to retry with, and needs to tell
// "purged" apart from "swallowed", or latching on either would mark the
// transition handled when nothing was purged, and no later asleep
// observation would ever retry it (review on #2735).
func (m *Manager) CheckSleepStateBackstop(ctx context.Context, podKey, modelName string, loraID int64, awake float64) {
	key := sleepStateAwakeKey(podKey, modelName)
	isAwake := awake != 0

	if isAwake {
		m.sleepStateAwake.Store(key, true)
		return
	}

	wasAwake, hadPrior := m.sleepStateAwake.Load(key)
	if hadPrior && !wasAwake {
		// Already latched asleep by an earlier successful purge.
		return
	}

	syncIndexer, err := m.syncProvider.GetSyncIndexer(ctx)
	if err != nil {
		if !IsTemporaryError(err) {
			klog.Errorf("Sleep-state backstop failed to get sync indexer for pod %s, model %s: %v", podKey, modelName, err)
		}
		// Do not latch asleep either way: leave the tracked state as it was
		// (unset, or awake from the last successful write) so the next
		// asleep observation retries instead of being silently dropped.
		return
	}
	if err := syncIndexer.RemovePrefix(ctx, modelName, loraID, podKey); err != nil {
		klog.Errorf("Sleep-state backstop failed to purge prefix cache for pod %s, model %s: %v", podKey, modelName, err)
		return
	}
	m.sleepStateAwake.Store(key, false)
	klog.V(4).Infof("Sleep-state backstop purged prefix entries for pod %s, model %s", podKey, modelName)
}

// forgetSleepState drops the tracked sleep state for podKey, called when the
// pod is unsubscribed so a future re-add of the same pod key is seeded as
// awake again instead of replaying whatever state it last held.
func (m *Manager) forgetSleepState(podKey string) {
	prefix := podKey + "|"
	for _, key := range m.sleepStateAwake.Keys() {
		if strings.HasPrefix(key, prefix) {
			m.sleepStateAwake.Delete(key)
		}
	}
}

func (m *Manager) unsubscribeFromPod(podKey string) {
	var clients []*kvcache.ZMQClient
	if client, ok := m.subscribers.LoadAndDelete(podKey); ok {
		clients = append(clients, client)
	}
	// The pod's other data-parallel ranks, which the labels may no longer list.
	var ranks []string
	m.subscribers.Range(func(key string, _ *kvcache.ZMQClient) bool {
		if key != podKey && syncindexer.PodOfSource(key) == podKey {
			ranks = append(ranks, key)
		}
		return true
	})
	for _, key := range ranks {
		if rankClient, ok := m.subscribers.LoadAndDelete(key); ok {
			clients = append(clients, rankClient)
		}
	}
	if len(clients) == 0 {
		return
	}
	// This runs in the pod informer's handlers, ahead of removing the pod
	// from routing. Each Stop waits up to a poll interval for its event loop,
	// so the clients of a pod's ranks, up to maxKVEventsDPSize, are stopped
	// together rather than one after another.
	stopClients(clients)

	m.forgetSleepState(podKey)
	klog.Infof("Unsubscribed from KV events for pod %s", podKey)
}

// stopClients stops clients concurrently and returns once all have stopped.
func stopClients(clients []*kvcache.ZMQClient) {
	if len(clients) == 1 {
		clients[0].Stop()
		return
	}
	var wg sync.WaitGroup
	for _, client := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client.Stop()
		}()
	}
	wg.Wait()
}

func validateConfiguration() bool {
	// Check if KV sync is enabled
	kvSyncRequested := utils.LoadEnvBool(constants.EnvPrefixCacheKVEventSyncEnabled, false)

	// Check remote tokenizer
	remoteTokenizerEnabled := utils.LoadEnvBool(constants.EnvPrefixCacheUseRemoteTokenizer, false)

	if kvSyncRequested && !remoteTokenizerEnabled {
		klog.Warning("KV event sync requires remote tokenizer. Disabling.")
		return false
	}

	return kvSyncRequested
}

func extractLoraID(labels map[string]string) int64 {
	if loraStr := constants.GetLoraID(labels); loraStr != "" {
		if parsed, err := strconv.ParseInt(loraStr, 10, 64); err == nil {
			return parsed
		}
	}
	return -1
}
