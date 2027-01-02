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
	"math"
	"slices"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	loadOutlierCheckInterval = 30 * time.Second
	// Measure the gap in standard deviations above the peer mean.
	loadOutlierStdDevThreshold = 2.0
	// Each candidate needs at least two peers.
	loadOutlierMinPods = 3
)

// An absolute gap prevents small fluctuations from triggering exclusions
// when peers have similar or identical loads.
var loadOutlierMinGap = float64(utils.LoadEnvInt("AIBRIX_LOAD_OUTLIER_MIN_GAP", 16))

// QueueDepthFunc returns running plus waiting requests. A missing sample
// excludes the pod from scoring and from the peer baseline.
type QueueDepthFunc func(pod *v1.Pod, model string) (load float64, ok bool)

// StartLoadOutlierSweep periodically compares each replica with its base model peers.
// Engine queues capture work that gateway in-flight counts can miss.
// The optional callback runs only when a measured load returns to normal.
func (b *PodBlacklist) StartLoadOutlierSweep(src PodSource, depth QueueDepthFunc, onRecovered func(*v1.Pod), stopCh <-chan struct{}) {
	startSweep("load outlier", loadOutlierCheckInterval, stopCh, func() {
		b.sweepLoadOutliers(src, depth, onRecovered)
	})
}

type loadStatus uint8

const (
	loadUnmeasured loadStatus = iota
	loadNormal
	loadOutlier
)

// Track presence independently of scoring so skipped pods keep their state.
func (b *PodBlacklist) sweepLoadOutliers(src PodSource, depth QueueDepthFunc, onRecovered func(*v1.Pod)) {
	if !Enabled {
		return
	}
	defer b.publishExcludedPods()
	var present map[string]struct{}
	trackDepartures := b.excluded.Load() > 0
	listed := visitModelPods(src, func(model string, list types.PodList) {
		if trackDepartures {
			if present == nil {
				present = make(map[string]struct{}, len(list.All()))
			}
			for _, pod := range list.All() {
				if pod != nil {
					present[podID(pod)] = struct{}{}
				}
			}
		}
		b.scoreModelLoad(model, list, depth, onRecovered)
	})
	if trackDepartures && listed {
		b.clearDepartedLoadExclusions(src, present)
	}
}

func (b *PodBlacklist) scoreModelLoad(model string, list types.PodList, depth QueueDepthFunc, onRecovered func(*v1.Pod)) {
	pods := routablePods(list)
	var eligible []*v1.Pod
	for _, pod := range pods {
		if base, ok := b.MetricModel(pod); !ok || base != model {
			continue
		}
		if eligible == nil {
			eligible = make([]*v1.Pod, 0, len(pods))
		}
		eligible = append(eligible, pod)
	}

	// Compact only the private slice. Routing shares the original snapshot.
	var loads []float64
	if len(eligible) >= loadOutlierMinPods {
		loads = make([]float64, 0, len(eligible))
		scored := eligible[:0]
		for _, pod := range eligible {
			if load, ok := depth(pod, model); ok {
				scored = append(scored, pod)
				loads = append(loads, load)
			} else {
				b.applyLoadVerdict(pod, loadUnmeasured)
			}
		}
		eligible = scored
	}
	if len(eligible) < loadOutlierMinPods {
		for _, pod := range eligible {
			b.applyLoadVerdict(pod, loadUnmeasured)
		}
		return
	}

	// An outlier would inflate its own threshold if included in the baseline.
	stats := summarizeLoads(loads)
	for i, pod := range eligible {
		mean, stddev := stats.without(loads[i])
		gap := loads[i] - mean
		verdict := loadNormal
		if gap > loadOutlierStdDevThreshold*stddev && gap >= loadOutlierMinGap {
			verdict = loadOutlier
			klog.V(4).InfoS("pod flagged as a load outlier: running+waiting request count is a statistical outlier among its replicas",
				"pod", pod.Name, "model", model, "load", loads[i], "peer_mean", mean, "peer_stddev", stddev, "gap", gap, "min_gap", loadOutlierMinGap)
		}
		if b.applyLoadVerdict(pod, verdict) && verdict == loadNormal && onRecovered != nil {
			onRecovered(pod)
		}
	}
}

// Discard all blocks only for a confirmed replacement. A discovery gap
// can clear the load verdict while timed blocks remain in force.
func (b *PodBlacklist) clearDepartedLoadExclusions(src PodSource, present map[string]struct{}) {
	cache, _ := src.(interface {
		GetPod(name, namespace string) (*v1.Pod, error)
	})
	b.pods.Range(func(key, value any) bool {
		if k, ok := key.(string); ok {
			if _, here := present[k]; here {
				return true
			}
		}
		state, ok := value.(*podFailureState)
		if !ok {
			return true
		}
		if cache != nil {
			ns, name, _ := strings.Cut(state.podKey, "/")
			if current, err := cache.GetPod(name, ns); err == nil && current != nil {
				// The snapshot may predate the replacement.
				if current.UID != "" && podID(current) != key {
					state.mu.Lock()
					b.removeLocked(key, state)
					state.mu.Unlock()
				}
				return true
			}
		}
		state.mu.Lock()
		if state.loadExcludedLocked() {
			b.setLoadExcludedLocked(state, false)
			klog.V(2).InfoS("load exclusion dropped for a pod that left the fleet", "pod", state.podKey)
		}
		state.mu.Unlock()
		return true
	})
}

// Center loads to preserve small differences and remove each candidate in O(1).
type loadStats struct {
	offset, sum, squares, peers float64
}

func summarizeLoads(loads []float64) loadStats {
	stats := loadStats{offset: slices.Min(loads), peers: float64(len(loads) - 1)}
	for _, load := range loads {
		d := load - stats.offset
		stats.sum += d
		stats.squares += d * d
	}
	return stats
}

func (s loadStats) without(load float64) (mean, stddev float64) {
	d := load - s.offset
	sum := s.sum - d
	squares := s.squares - d*d
	// Clamp small negative roundoff for identical peers.
	variance := max(0, s.peers*squares-sum*sum) / (s.peers * s.peers)
	return s.offset + sum/s.peers, math.Sqrt(variance)
}
