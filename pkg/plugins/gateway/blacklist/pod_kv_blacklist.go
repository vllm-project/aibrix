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
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	kvCacheCheckInterval = 100 * time.Millisecond
	// A pod is excluded above 90% and removed from the blacklist only at or below
	// 80%. The 80% recovery threshold is there to prevent fast flipping.
	kvPressureThreshold = 0.90
	kvRecoveryThreshold = 0.80
)

// KVUsageFunc reads a cached GPU KV fraction and the sample's original
// expiry. A zero expiry means the measurement is unavailable.
type KVUsageFunc func(pod *v1.Pod, model string) (float64, time.Time)

// StartKVCacheSweep checks the cached GPU KV measurements every 100 ms.
func (b *PodBlacklist) StartKVCacheSweep(src PodSource, usage KVUsageFunc, stopCh <-chan struct{}) {
	startMetricSweep("KV cache", kvCacheCheckInterval, stopCh, func() {
		b.sweepKVCache(src, usage)
	})
}

func (b *PodBlacklist) sweepKVCache(src PodSource, usage KVUsageFunc) {
	defer b.publishExcludedPods()
	for _, model := range src.ListModels() {
		list, err := src.ListPodsByModel(model)
		if err != nil || list == nil {
			continue
		}
		var pods []*v1.Pod
		if snapshot, ok := list.(*utils.PodArray); ok {
			pods = snapshot.Routable().All()
		} else {
			pods = utils.FilterRoutablePods(list.All())
		}
		// The snapshot is shared with routing. Skip ineligible pods in place
		// without compacting or cloning its backing array.
		for _, pod := range pods {
			if pod == nil || !loadScored(pod) || b.IsQuarantined(pod) {
				continue
			}
			// The same pod can appear under adapters. Read its base model once.
			if base, ok := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations); !ok || model != base {
				continue
			}
			value, until := usage(pod, model)
			b.recordKVUsage(src, pod, value, until)
		}
	}
}

// RecordKVUsage updates only the KV exclusion from one fresh sample. Excluded
// pods keep being scraped, so a later sweep can observe their recovery.
func (b *PodBlacklist) RecordKVUsage(pod *v1.Pod, usage float64, validUntil time.Time) {
	b.recordKVUsage(nil, pod, usage, validUntil)
}

func (b *PodBlacklist) recordKVUsage(src PodSource, pod *v1.Pod, usage float64, validUntil time.Time) {
	if !Enabled || pod == nil || !loadScored(pod) || !(usage >= 0 && usage <= 1) {
		return
	}
	now := time.Now()
	if !now.Before(validUntil) {
		return
	}
	high := usage > kvPressureThreshold
	key := PodKey(pod)
	var entry any
	if high {
		entry = b.entry(key)
	} else {
		// An ordinary scrape of a healthy pod should not create a breaker.
		entry, _ = b.pods.Load(key)
	}
	state, ok := entry.(*podFailureState)
	if !ok {
		return
	}
	// Re-reading the same cached sample changes neither the block nor its
	// expiry. Only a fresh deadline or a transition needs the write lock.
	state.mu.RLock()
	uid, until := state.uid, state.kvExcludedUntil
	state.mu.RUnlock()
	if uid == string(pod.UID) {
		if !high && until.IsZero() {
			return
		}
		if usage > kvRecoveryThreshold && until.Equal(validUntil) {
			return
		}
	} else if !high {
		return
	}
	state.mu.Lock()
	// Only a high sample can start an exclusion. A hold or recovery sample
	// must still belong to the same pod after upgrading the lock.
	if high && state.uid != string(pod.UID) {
		// A delayed high sample must not reset another incarnation's breaker.
		// Only on a UID conflict, check the live cache under the entry lock.
		if state.uid != "" && !currentKVPod(src, pod) {
			state.mu.Unlock()
			return
		}
		state.adoptLocked(pod)
	}
	if state.uid != string(pod.UID) {
		state.mu.Unlock()
		return
	}
	wasExcluded := now.Before(state.kvExcludedUntil)
	excluded := high || (wasExcluded && usage > kvRecoveryThreshold)
	if excluded {
		state.kvExcludedUntil = validUntil
		state.lastUpdated = now
	} else {
		state.kvExcludedUntil = time.Time{}
	}
	stillBlocked := state.blocksLocked(now)
	b.syncCountLocked(state)
	state.mu.Unlock()

	switch {
	case excluded && !wasExcluded:
		emitExclusion(pod, excludeKVPressure)
		klog.Warningf("pod %s blacklisted: GPU KV cache usage %.3f is above %.2f", podDesc(pod, "", ""), usage, kvPressureThreshold)
	case wasExcluded && !excluded:
		emitRecovery(pod, recoverKVNormal)
		msg := "pod un-blacklisted: GPU KV cache usage is back to normal"
		if stillBlocked {
			msg = "pod GPU KV cache usage is back to normal; still blacklisted for another reason"
		}
		klog.InfoS(msg, append(PodLogFields(pod), "usage", usage)...)
	}
}

func currentKVPod(src PodSource, pod *v1.Pod) bool {
	cache, ok := src.(interface {
		GetPod(name, namespace string) (*v1.Pod, error)
	})
	if !ok {
		return false
	}
	current, err := cache.GetPod(pod.Name, pod.Namespace)
	return err == nil && current != nil && current.UID == pod.UID
}
