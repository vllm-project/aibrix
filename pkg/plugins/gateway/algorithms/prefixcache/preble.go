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

package prefixcache

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const RouterPrefixCachePreble types.RoutingAlgorithm = "prefix-cache-preble"

const (
	PREBLE_TARGET_GPU             = "AIBRIX_ROUTER_PREBLE_TARGET_GPU"
	PREBLE_DECODING_LENGTH        = "AIBRIX_ROUTER_PREBLE_DECODING_LENGTH"
	PREBLE_SLIDING_WINDOW_PERIOD  = "AIBRIX_ROUTER_PREBLE_SLIDING_WINDOW_PERIOD"
	PREBLE_EVICTION_LOOP_INTERVAL = "AIBRIX_ROUTER_PREBLE_EVICTION_LOOP_INTERVAL"
)

var (
	targetGPU            = utils.LoadEnv(PREBLE_TARGET_GPU, "V100")
	decodingLength       = utils.LoadEnvInt(PREBLE_DECODING_LENGTH, 45)
	slidingWindowPeriod  = time.Duration(utils.LoadEnvInt(PREBLE_SLIDING_WINDOW_PERIOD, 3)) * time.Minute
	evictionLoopInterval = time.Duration(utils.LoadEnvInt(PREBLE_EVICTION_LOOP_INTERVAL, 1000)) * time.Millisecond
)

type SlidingWindowHistogram struct {
	mu                         sync.RWMutex
	windowDuration             time.Duration
	histogram                  map[*prefixcacheindexer.TreeNode]int
	nodeToCount                map[*prefixcacheindexer.TreeNode]int
	hitTokens                  map[*prefixcacheindexer.TreeNode]int
	promptTokens               map[*prefixcacheindexer.TreeNode]int
	decodingSize               map[*prefixcacheindexer.TreeNode]int
	timestamps                 []histogramEntry
	numPods                    int
	podAllocations             map[*prefixcacheindexer.TreeNode]map[int]bool
	currentDecodeLengthsPerPod map[string]int       // pod key (namespace/name) -> total decode length
	avgTimePerTokenPerPod      map[string][]float64 // pod key (namespace/name) -> list of time/token measurements
	// currentPrefillCostPerPod   map[string]float64 // pod name -> prefill cost
	// perNodePrefillCost         map[*prefixcacheindexer.TreeNode]float64
}

type histogramEntry struct {
	timestamp time.Time
	node      *prefixcacheindexer.TreeNode
	leafNode  *prefixcacheindexer.TreeNode
}

type prefixCachePrebleRouter struct {
	cache          *prefixcacheindexer.LPRadixCache
	metricCache    cache.Cache
	histogram      *SlidingWindowHistogram
	numPods        int
	podAllocations map[*prefixcacheindexer.TreeNode]map[int]bool
	podsMu         sync.RWMutex
	// podKeys is the pod set last applied by syncPodSet.
	podKeys map[string]struct{}

	// startOnce starts the eviction loop on the first Route or PostRouteUpdate
	// call, so routers that never serve a Preble request run no background goroutine.
	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
	// loopStarts counts eviction loop launches; tests use it to check the loop
	// starts lazily and only once.
	loopStarts atomic.Int32
}

// Find all prefix matches with their depths
type prefixMatch struct {
	node        *prefixcacheindexer.TreeNode
	pods        []*v1.Pod
	matchLength int
	depth       int
}

type PrefillTimeParams struct {
	NumRequests      int
	NumBatchedTokens int
	TotalContext     int
	InputIDLens      []int
	NumUniqueKV      int
	SeqLens          []int
}

func mistral7BA6000LinearTime(numBatchedTokens int) float64 {
	if numBatchedTokens >= 384 {
		return (0.10842571*float64(numBatchedTokens) + 4.209777054806409) / 1000.0
	} else if numBatchedTokens >= 192 {
		return (-118 + 1.25*float64(numBatchedTokens) - 2.56e-3*math.Pow(float64(numBatchedTokens), 2)) / 1000.0
	}
	return 22.0 / 1000.0
}

func mistral7BA6000AttentionTime(numReqs, totalContext, numUniqueKV int) float64 {
	if numUniqueKV == 0 {
		numUniqueKV = totalContext
	}

	var forwardTime float64
	if totalContext <= 1024 {
		forwardTime = 0.32
	} else {
		forwardTime = 1.86e-4*float64(totalContext) + 0.159
		if float64(numUniqueKV)/float64(numReqs) <= 1024 && numReqs*numUniqueKV <= 32*256*2048 {
			forwardTime /= 2
		}
	}
	return forwardTime / 1000.0
}

// Adjusted for V100 characteristics
func mistral7BV100LinearTime(numBatchedTokens int) float64 {
	if numBatchedTokens >= 384 {
		// Increased coefficient due to lower compute power
		// ~2.5x increase for linear component due to slower tensor cores
		return (0.27106428*float64(numBatchedTokens) + 10.52444263) / 1000.0
	} else if numBatchedTokens >= 192 {
		// Adjusted quadratic coefficient to reflect V100's architecture
		return (-295 + 3.125*float64(numBatchedTokens) - 6.4e-3*math.Pow(float64(numBatchedTokens), 2)) / 1000.0
	}
	// Base latency increased
	return 55.0 / 1000.0
}

func mistral7BV100AttentionTime(numReqs, totalContext, numUniqueKV int) float64 {
	if numUniqueKV == 0 {
		numUniqueKV = totalContext
	}

	var forwardTime float64
	if totalContext <= 1024 {
		// Increased base attention time for shorter sequences
		forwardTime = 0.80
	} else {
		// Increased linear coefficient and base time for attention
		// Memory bandwidth is better but compute is slower
		forwardTime = 4.65e-4*float64(totalContext) + 0.398
		if float64(numUniqueKV)/float64(numReqs) <= 1024 && numReqs*numUniqueKV <= 32*256*2048 {
			forwardTime /= 2
		}
	}
	return forwardTime / 1000.0
}

func calculateAttnQuadA6000(numTokens int, seqLen *int) float64 {
	var attnQuad float64
	if seqLen == nil {
		// Case 1: No sequence length provided
		if numTokens >= 4096 {
			attnQuad += -7.37 + 3.86e-3*float64(numTokens) + 2.16e-6*math.Pow(float64(numTokens), 2)
		}
	} else {
		// Case 2: Sequence length provided
		if numTokens*(*seqLen) > 1024*1024 {
			attnQuad += 1.13e-3*float64(numTokens) +
				1.75e-3*float64(*seqLen) +
				2.19e-6*float64(numTokens)*float64(*seqLen)
		}
	}
	return attnQuad / 1000.0
}

func calculateAttnQuadV100(numTokens int, seqLen *int) float64 {
	var attnQuad float64
	if seqLen == nil {
		// Case 1: No sequence length provided
		if numTokens >= 4096 {
			// ~2.5x slower for quadratic costs due to older tensor cores and memory architecture
			attnQuad += -18.425 + // from -7.37
				9.65e-3*float64(numTokens) + // from 3.86e-3
				5.4e-6*math.Pow(float64(numTokens), 2) // from 2.16e-6
		}
	} else {
		// Case 2: Sequence length provided
		if numTokens*(*seqLen) > 1024*1024 {
			attnQuad += 2.825e-3*float64(numTokens) + // from 1.13e-3
				4.375e-3*float64(*seqLen) + // from 1.75e-3
				5.475e-6*float64(numTokens)*float64(*seqLen) // from 2.19e-6
		}
	}
	return attnQuad / 1000.0
}

// getPrefillCost estimates the prefill time of one prefix-cache node under the
// GPU model this request assumes. gpu is the environment default unless the
// request's model config profile overrides it. numHolderPods is the number of
// pods of the node's model that hold the node: the prefill work would run once
// on any of them, so each holder is charged its share, as Preble divides the
// cost by the number of GPUs the node is allocated to.
func (h *SlidingWindowHistogram) getPrefillCost(node *prefixcacheindexer.TreeNode, gpu string, numHolderPods int) float64 {
	missRate := 1.0
	if h.promptTokens[node] > 0 {
		missRate = 1.0 - (float64(h.hitTokens[node]) / float64(h.promptTokens[node]))
	}
	numTokens := node.NumTokens()
	contextLength := node.ContextLength()
	baseTime := 0.0
	switch gpu {
	case "A6000":
		baseTime = mistral7BA6000LinearTime(numTokens) + mistral7BA6000AttentionTime(1, contextLength, numTokens)
	case "V100":
		baseTime = mistral7BV100LinearTime(numTokens) + mistral7BV100AttentionTime(1, contextLength, numTokens)
	default:
		klog.Warningf("Unknown target GPU: %s. Assume V100 as default", gpu)
		baseTime = mistral7BV100LinearTime(numTokens) + mistral7BV100AttentionTime(1, contextLength, numTokens)
	}

	attnQuad := 0.0
	switch gpu {
	case "A6000":
		attnQuad = calculateAttnQuadA6000(numTokens, nil)
	case "V100":
		attnQuad = calculateAttnQuadV100(numTokens, nil)
	default:
		klog.Warningf("Unknown target GPU: %s. Assume V100 as default", gpu)
		attnQuad = calculateAttnQuadV100(numTokens, nil)
	}
	prefillTime := (baseTime + attnQuad) / 0.9
	totalPrefillCost := missRate * float64(h.nodeToCount[node]) * prefillTime / float64(numHolderPods)
	return totalPrefillCost
}

func NewPrefixCachePrebleRouter() (types.Router, error) {
	metricCache, err := cache.Get()
	if err != nil {
		klog.Error("fail to get cache store in prefix-cache-preble router")
		return nil, err
	}

	numPods := 0 // NOTE: it will be initialized in Route function. This number can change dynamically due to scaling or failure.
	histogram := &SlidingWindowHistogram{
		windowDuration:             slidingWindowPeriod,
		histogram:                  make(map[*prefixcacheindexer.TreeNode]int),
		nodeToCount:                make(map[*prefixcacheindexer.TreeNode]int),
		hitTokens:                  make(map[*prefixcacheindexer.TreeNode]int),
		promptTokens:               make(map[*prefixcacheindexer.TreeNode]int),
		decodingSize:               make(map[*prefixcacheindexer.TreeNode]int),
		numPods:                    numPods,
		podAllocations:             make(map[*prefixcacheindexer.TreeNode]map[int]bool),
		currentDecodeLengthsPerPod: make(map[string]int),
		avgTimePerTokenPerPod:      make(map[string][]float64),
	}

	router := &prefixCachePrebleRouter{
		cache:          prefixcacheindexer.NewLPRadixCache(numPods),
		metricCache:    metricCache,
		histogram:      histogram,
		numPods:        numPods,
		podAllocations: make(map[*prefixcacheindexer.TreeNode]map[int]bool),
	}

	return router, nil
}

func (h *SlidingWindowHistogram) removeEvictedNodes(nodes []*prefixcacheindexer.TreeNode) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Create a map for faster lookup
	nodeMap := make(map[*prefixcacheindexer.TreeNode]bool)
	for _, node := range nodes {
		nodeMap[node] = true
	}

	// Filter timestamps
	newTimestamps := make([]histogramEntry, 0)
	for _, entry := range h.timestamps {
		if !nodeMap[entry.node] {
			newTimestamps = append(newTimestamps, entry)
		}
	}
	h.timestamps = newTimestamps

	// Remove from all maps
	for node := range nodeMap {
		delete(h.histogram, node)
		delete(h.nodeToCount, node)
		delete(h.hitTokens, node)
		delete(h.promptTokens, node)
		delete(h.decodingSize, node)
		delete(h.podAllocations, node)
	}
}

func (h *SlidingWindowHistogram) removeOldEntries(currentTime time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	windowStart := currentTime.Add(-h.windowDuration)
	newTimestamps := make([]histogramEntry, 0, len(h.timestamps))
	for _, entry := range h.timestamps {
		if entry.timestamp.After(windowStart) {
			newTimestamps = append(newTimestamps, entry)
			continue
		}
		h.removeEntryLocked(entry)
	}
	h.timestamps = newTimestamps
}

// removeEntryLocked subtracts one timestamp entry from the sliding-window
// aggregates and drops the node's maps once its window holds no entries.
// Callers hold h.mu.
func (h *SlidingWindowHistogram) removeEntryLocked(entry histogramEntry) {
	node := entry.node
	if node == nil || entry.leafNode == nil {
		return
	}
	h.histogram[node] -= entry.leafNode.ContextLength()
	h.nodeToCount[node]--
	h.hitTokens[node] -= entry.leafNode.ContextLength() - entry.leafNode.NumTokens()
	h.promptTokens[node] -= entry.leafNode.ContextLength()
	if h.histogram[node] <= 0 {
		delete(h.histogram, node)
		delete(h.nodeToCount, node)
		delete(h.hitTokens, node)
		delete(h.promptTokens, node)
		delete(h.decodingSize, node)
		delete(h.podAllocations, node)
	}
}

func (p *prefixCachePrebleRouter) startEvictionLoop() {
	p.startOnce.Do(func() {
		p.stopCh = make(chan struct{})
		p.doneCh = make(chan struct{})
		p.loopStarts.Add(1)
		go p.evictionLoop()
	})
}

// stopEvictionLoop waits for maintenance to finish and prevents future starts.
func (p *prefixCachePrebleRouter) stopEvictionLoop() {
	p.stopOnce.Do(func() {
		// Wait for a concurrent start or claim startOnce if the router is idle.
		p.startOnce.Do(func() {})
		if p.stopCh != nil {
			close(p.stopCh)
			<-p.doneCh
		}
	})
}

func (p *prefixCachePrebleRouter) evictionLoop() {
	defer close(p.doneCh)
	ticker := time.NewTicker(evictionLoopInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.maintain()
		case <-p.stopCh:
			return
		}
	}
}

// maintain runs one pass of periodic upkeep: it syncs pod membership, evicts
// expired prefix nodes and trims the sliding-window histogram.
func (p *prefixCachePrebleRouter) maintain() {
	p.syncPodSet()
	evictedNodes := p.cache.Evict(time.Now())
	if len(evictedNodes) > 0 {
		p.histogram.removeEvictedNodes(evictedNodes)
	}
	p.histogram.removeOldEntries(time.Now())
}

func (h *SlidingWindowHistogram) getNodeCost(node *prefixcacheindexer.TreeNode, podKey string, gpu string, numHolderPods int) float64 {
	prefillCost := h.getPrefillCost(node, gpu, numHolderPods)
	// Get median time per token for the pod
	timePerToken := 0.15 // default value
	if times, ok := h.avgTimePerTokenPerPod[podKey]; ok && len(times) > 0 {
		sort.Float64s(times)
		timePerToken = times[len(times)/2] // median
	}
	outputLen := h.decodingSize[node]
	decodeCost := float64(outputLen) * timePerToken
	return prefillCost + decodeCost
}

// getCurrentAllocationCostPerPod estimates the current allocation cost of every
// pod, keyed by pod key (namespace/name). gpu is the GPU model the cost estimator assumes, as passed to
// getPrefillCost.
func (h *SlidingWindowHistogram) getCurrentAllocationCostPerPod(gpu string) map[string]float64 {
	h.mu.RLock()
	defer h.mu.RUnlock()

	costs := make(map[string]float64)
	for node := range h.histogram {
		// Iterate through all models and their pods for this node. len(modelPods)
		// matches Preble: the pods of one model that hold the node share its
		// prefill. The histogram's request count is per node rather than per
		// model, so when several models share a prefix node the cost stays
		// over-attributed across models; per-model counts would be the durable fix.
		for _, modelPods := range node.GetModelToPods() {
			for podKey := range modelPods {
				costs[podKey] += h.getNodeCost(node, podKey, gpu, len(modelPods))
			}
		}
	}
	return costs
}

// syncPodSet drops pods that no longer exist or are no longer routable from the
// prefix tree and the histogram. The pod set comes from the metric cache, across all
// models, not from the pods a request is routed among: the gateway narrows those per
// request (the external-filter header, the per-replica in-flight cap, the
// load-imbalance gate, the single-candidate fast path) and they only cover the
// request's model. Treating them as the pod set erased the cached prefixes of every
// pod that was merely filtered out, and of every other model's pods.
func (p *prefixCachePrebleRouter) syncPodSet() {
	var readyPods []*v1.Pod
	for _, model := range p.metricCache.ListModels() {
		modelPods, err := p.metricCache.ListPodsByModel(model)
		if err != nil || modelPods == nil {
			continue
		}
		readyPods = append(readyPods, utils.FilterRoutablePods(modelPods.All())...)
	}
	podKeys := make(map[string]struct{}, len(readyPods))
	for _, pod := range readyPods {
		podKeys[utils.GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
	}

	p.podsMu.Lock()
	defer p.podsMu.Unlock()
	if p.podKeys != nil && maps.Equal(podKeys, p.podKeys) {
		return
	}
	p.updatePodSet(readyPods)
	p.podKeys = podKeys
}

// updatePodSet drops pods that are not in readyPods from the prefix tree and the
// histogram. The tree and the histogram identify pods by pod key (namespace/name).
// Callers hold podsMu.
func (p *prefixCachePrebleRouter) updatePodSet(readyPods []*v1.Pod) {
	currentPodSet := make(map[string]bool)
	for _, pod := range readyPods {
		currentPodSet[utils.GeneratePodKey(pod.Namespace, pod.Name)] = true
	}
	allNodes := p.cache.GetAllNodes()
	podsChanged := false
	// Update cache structures
	for _, node := range allNodes {
		// 1. Update ModelToPods
		if node.RemovePodsNotInSet(currentPodSet) {
			podsChanged = true
		}
		// 2. Update node's pod-specific data structures
		node.ResetEvictedPods()                  // Reset as pod IDs might change
		node.ResetCachedPods()                   // Reset as pod IDs might change
		node.ResetRefCounter(len(currentPodSet)) // Resize for new pod count
	}

	// Update router and histogram if pods changed
	if podsChanged || len(currentPodSet) != p.numPods {
		klog.InfoS("Pod set updated", "currentPodSet", currentPodSet, "numPods", len(currentPodSet))
		// Update router structures
		p.numPods = len(currentPodSet)
		p.podAllocations = make(map[*prefixcacheindexer.TreeNode]map[int]bool)

		// Update histogram structures
		h := p.histogram
		h.mu.Lock()
		defer h.mu.Unlock()

		h.numPods = len(currentPodSet)

		// Clean up pod-specific maps
		for podKey := range h.currentDecodeLengthsPerPod {
			if !currentPodSet[podKey] {
				delete(h.currentDecodeLengthsPerPod, podKey)
				delete(h.avgTimePerTokenPerPod, podKey)
			}
		}

		// Reset pod allocation maps
		h.podAllocations = make(map[*prefixcacheindexer.TreeNode]map[int]bool)

		// No need to clean up these as they're node-based, not pod-based:
		// - histogram
		// - nodeToCount
		// - hitTokens
		// - promptTokens
		// - decodingSize

		// Filter timestamps entries for nodes that still have valid pods.
		// Dropped entries must also leave the aggregates, or a node reused by a
		// surviving pod keeps the departed pod's history forever. HasValidPods
		// takes the node lock, so cache it per node instead of re-checking it
		// once per timestamp entry on hot nodes.
		newTimestamps := make([]histogramEntry, 0, len(h.timestamps))
		nodeHasValidPods := make(map[*prefixcacheindexer.TreeNode]bool)
		for _, entry := range h.timestamps {
			if entry.node == nil {
				continue
			}
			hasValidPods, checked := nodeHasValidPods[entry.node]
			if !checked {
				hasValidPods = entry.node.HasValidPods(currentPodSet)
				nodeHasValidPods[entry.node] = hasValidPods
			}
			if hasValidPods {
				newTimestamps = append(newTimestamps, entry)
				continue
			}
			h.removeEntryLocked(entry)
		}
		h.timestamps = newTimestamps
	}
}

// collectMatchedReadyPods returns the ready pods among modelPods, a tree node's
// pods for one model keyed by pod key, together with their pod keys.
func collectMatchedReadyPods(modelPods map[string]time.Time, readyPodsByKey map[string]*v1.Pod) ([]*v1.Pod, []string) {
	matchedPods := make([]*v1.Pod, 0, len(modelPods))
	matchedPodKeys := make([]string, 0, len(modelPods))
	for podKey := range modelPods {
		if pod, exists := readyPodsByKey[podKey]; exists {
			matchedPods = append(matchedPods, pod)
			matchedPodKeys = append(matchedPodKeys, podKey)
		}
	}
	return matchedPods, matchedPodKeys
}

func (p *prefixCachePrebleRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	p.startEvictionLoop()

	readyPods := readyPodList.All()

	tokens, err := utils.TokenizeInputText(ctx.PrefixText())
	if err != nil {
		klog.Errorf("requestID: %s, Tokenization failed: %v", ctx.RequestID, err)
		return "", err
	}

	// Inserting with no pod only builds the tree nodes for the lookup; it
	// credits no pod, so a request rejected later pulls nothing toward its
	// target. The pod is recorded in PostRouteUpdate, after admission.
	node, matchedTokens, _ := p.cache.AddPrefix(tokens, ctx.Model, "")
	readyPodsMap := routeutil.PodsByKey(readyPods)

	var matchedPods []*v1.Pod
	var matchedPodKeys []string
	if modelPods, ok := node.GetModelToPods()[ctx.Model]; ok {
		matchedPods, matchedPodKeys = collectMatchedReadyPods(modelPods, readyPodsMap)
	}

	var targetPod *v1.Pod
	matchRatio := 0.0
	if len(tokens) > 0 {
		matchRatio = float64(len(matchedTokens)) / float64(len(tokens))
	}
	prefixRoutingThreshold := 0.5
	klog.InfoS("Prefix cache match statistics", "requestID", ctx.RequestID, "matchedTokens", len(matchedTokens), "totalTokens", len(tokens), "matchingRatio", matchRatio*100, "matchedPodsCount", len(matchedPods), "matchedPodKeys", matchedPodKeys)

	if matchRatio > prefixRoutingThreshold {
		klog.InfoS("Do prefix-aware routing", "requestID", ctx.RequestID, "matchRatio", matchRatio, "threshold", prefixRoutingThreshold)
		var prefixMatches []prefixMatch

		currentNode := node
		for currentNode != nil {
			if modelPods, ok := currentNode.GetModelToPods()[ctx.Model]; ok {
				nodePods, _ := collectMatchedReadyPods(modelPods, readyPodsMap)
				if len(nodePods) > 0 {
					prefixMatches = append(prefixMatches, prefixMatch{
						node:        currentNode,
						pods:        nodePods,
						depth:       currentNode.GetDepth(),
						matchLength: currentNode.ContextLength(),
					})
				}
			}
			currentNode = currentNode.GetParent()
		}

		sort.Slice(prefixMatches, func(i, j int) bool {
			return prefixMatches[i].matchLength > prefixMatches[j].matchLength
		})

		if len(prefixMatches) > 0 {
			longestMatch := prefixMatches[0]
			minLoad := -1
			for _, pod := range longestMatch.pods {
				load := p.histogram.getPodLoad(pod)
				if minLoad == -1 || load < minLoad {
					minLoad = load
					targetPod = pod
				}
			}
			klog.InfoS("Selected pod from longest matching node", "requestID", ctx.RequestID, "podName", targetPod.Name, "matchLength", longestMatch.matchLength)
		} else {
			klog.InfoS("No matched pods found", "requestID", ctx.RequestID, "totalTokens", len(tokens), "matchedTokens", len(matchedTokens), "model", ctx.Model)
		}
	}

	if targetPod == nil {
		klog.InfoS("Do cost model based routing", "requestID", ctx.RequestID, "matchRatio", matchRatio*100, "matchedPodsCount", len(matchedPods))
		gpu := ctx.RoutingOverrides().Preble.TargetGPU
		podCosts := p.histogram.getCurrentAllocationCostPerPod(gpu)
		minCost := math.MaxFloat64
		for _, pod := range readyPods {
			cost := podCosts[utils.GeneratePodKey(pod.Namespace, pod.Name)]
			klog.InfoS("Pod cost", "podName", pod.Name, "cost", cost)
			if cost < minCost {
				minCost = cost
				targetPod = pod
			}
		}
		if targetPod != nil {
			klog.InfoS("Lowest cost pod selected", "podName", targetPod.Name)
		}
	}

	if targetPod == nil {
		klog.ErrorS(fmt.Errorf("no suitable pod found"), "After all routing logic, no suitable pod found", "requestID", ctx.RequestID, "readyPods", readyPods)
		return "", fmt.Errorf("no suitable pod found")
	}
	// Record the prompt and its load only on a pod that admitted the request.
	if err := ctx.AdmitTarget(targetPod); err != nil {
		return "", err
	}

	if err := p.PostRouteUpdate(ctx, readyPodList, targetPod); err != nil {
		return "", err
	}

	ctx.SetTargetPod(targetPod)
	return ctx.TargetAddress(), nil
}

func (p *prefixCachePrebleRouter) PostRouteUpdate(ctx *types.RoutingContext, readyPodList types.PodList, targetPod *v1.Pod) error {
	p.startEvictionLoop()

	tokens, err := utils.TokenizeInputText(ctx.PrefixText())
	if err != nil {
		return err
	}

	targetPodKey := utils.GeneratePodKey(targetPod.Namespace, targetPod.Name)
	node, _, _ := p.cache.AddPrefix(tokens, ctx.Model, targetPodKey)

	decodeLen := ctx.RoutingOverrides().Preble.DecodingLength
	p.histogram.update(time.Now(), node, node, targetPodKey, decodeLen)
	return nil
}

// ScoreAll traverses the prefix cache tree to find pods holding matching KV-cache blocks.
// It assigns scores based on the match ratio and depth, allowing the multi-strategy aggregator to factor in data locality.
func (p *prefixCachePrebleRouter) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	readyPods := readyPodList.All()
	scores := make([]float64, len(readyPods))
	scored := make([]bool, len(readyPods))

	tokens, err := utils.TokenizeInputText(ctx.PrefixText())
	if err != nil {
		return nil, nil, err
	}

	node, matchedTokens := p.cache.MatchPrefixNodeReadOnly(tokens)
	matchRatio := 0.0
	if len(tokens) > 0 {
		matchRatio = float64(len(matchedTokens)) / float64(len(tokens))
	}
	prefixRoutingThreshold := 0.5
	readyPodsMap := routeutil.PodsByKey(readyPods)

	if matchRatio > prefixRoutingThreshold {
		var prefixMatches []prefixMatch
		currentNode := node
		for currentNode != nil {
			if modelPods, ok := currentNode.GetModelToPods()[ctx.Model]; ok {
				nodePods, _ := collectMatchedReadyPods(modelPods, readyPodsMap)
				if len(nodePods) > 0 {
					prefixMatches = append(prefixMatches, prefixMatch{
						node:        currentNode,
						pods:        nodePods,
						depth:       currentNode.GetDepth(),
						matchLength: currentNode.ContextLength(),
					})
				}
			}
			currentNode = currentNode.GetParent()
		}

		sort.Slice(prefixMatches, func(i, j int) bool {
			return prefixMatches[i].matchLength > prefixMatches[j].matchLength
		})

		if len(prefixMatches) > 0 {
			longestMatch := prefixMatches[0]
			matchedPodsSet := make(map[*v1.Pod]bool)
			for _, pod := range longestMatch.pods {
				matchedPodsSet[pod] = true
			}

			for i, pod := range readyPods {
				if matchedPodsSet[pod] {
					load := p.histogram.getPodLoad(pod)
					// Smaller load is better, so we use load as score (polarity is least)
					scores[i] = float64(load)
					scored[i] = true
				} else {
					scored[i] = false
				}
			}
			return scores, scored, nil
		}
	}

	// Cost model based routing
	gpu := ctx.RoutingOverrides().Preble.TargetGPU
	podCosts := p.histogram.getCurrentAllocationCostPerPod(gpu)
	for i, pod := range readyPods {
		cost := podCosts[utils.GeneratePodKey(pod.Namespace, pod.Name)]
		scores[i] = cost
		scored[i] = true
	}

	return scores, scored, nil
}

// Polarity returns whether higher or lower score is better.
func (p *prefixCachePrebleRouter) Polarity() types.Polarity {
	return types.PolarityLeast
}

// Compute the load in a pod fo a specific model based on the sliding window histogram
func (h *SlidingWindowHistogram) getPodLoad(pod *v1.Pod) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	load := 0
	podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
	for node, count := range h.nodeToCount {
		for _, podMap := range node.GetModelToPods() {
			if _, exists := podMap[podKey]; exists {
				load += count
				break // Found this pod in this node, no need to check other models
			}
		}
	}
	return load
}

// update records a request routed to the pod with podKey (namespace/name).
func (h *SlidingWindowHistogram) update(timestamp time.Time, node, leafNode *prefixcacheindexer.TreeNode, podKey string, decodingLength int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.timestamps = append(h.timestamps, histogramEntry{
		timestamp: timestamp,
		node:      node,
		leafNode:  leafNode,
	})

	h.histogram[node] += leafNode.ContextLength()
	h.nodeToCount[node]++
	h.decodingSize[node] = decodingLength
	h.hitTokens[node] += leafNode.ContextLength() - leafNode.NumTokens()
	h.promptTokens[node] += leafNode.ContextLength()

	// // Update costs
	// oldCost := h.perNodePrefillCost[node]
	// newCost := h.getPrefillCost(node)
	// h.currentPrefillCostPerPod[podName] -= oldCost
	// h.currentPrefillCostPerPod[podName] += newCost
	// h.perNodePrefillCost[node] = newCost

	h.currentDecodeLengthsPerPod[podKey] += decodingLength
}
