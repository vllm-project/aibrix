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

// FilterIgnoringKV is FilterBlacklisted without the KV exclusions. Routing uses
// it when a request's pods are over the exclusion cap, all excluded or leave the
// PD router no RoleSet, so that pods excluded for other reasons stay excluded.
func (b *PodBlacklist) FilterIgnoringKV(pods []*v1.Pod) []*v1.Pod {
	return b.filter(pods, func(pod *v1.Pod) bool {
		return b.allow(pod, (*podFailureState).blocksBesidesKVLocked)
	})
}

type kvSample struct {
	pod       *v1.Pod
	usage     float64
	until     time.Time
	highUntil time.Time // Only readings above 90% can extend this deadline.
}

// Any model above 90% can start an exclusion. Once started, every fresh
// sample above 80% can keep it alive, even if the hottest sample expires first.
func (b *PodBlacklist) sweepKVCache(src PodSource, usage KVUsageFunc) {
	defer b.publishExcludedPods()
	byPod := make(map[string]kvSample)
	now := time.Now()
	for _, model := range src.ListModels() {
		list, err := src.ListPodsByModel(model)
		if err != nil || list == nil {
			continue
		}
		for _, pod := range b.metricSweepPods(list) {
			value, until := usage(pod, model)
			if !now.Before(until) || !(value >= 0 && value <= 1) {
				continue
			}
			key := string(pod.UID)
			if key == "" {
				key = PodKey(pod)
			}
			s := byPod[key]
			if value > kvPressureThreshold && until.After(s.highUntil) {
				s.highUntil = until
			}
			// Once any model is above 80%, only those readings count toward expiry.
			holds, held := value > kvRecoveryThreshold, s.usage > kvRecoveryThreshold
			if (holds && !held) || (holds == held && until.After(s.until)) {
				s.until = until
			}
			s.pod = pod
			s.usage = max(value, s.usage)
			byPod[key] = s
		}
	}
	for _, s := range byPod {
		b.recordKVUsage(s)
	}
	b.expireKVExclusions(time.Now())
}

// RecordKVUsage updates only the KV exclusion from one fresh sample. Excluded
// pods keep being scraped, so a later sweep can observe their recovery.
func (b *PodBlacklist) RecordKVUsage(pod *v1.Pod, usage float64, validUntil time.Time) {
	b.recordKVUsage(kvSample{pod, usage, validUntil, validUntil})
}

func (b *PodBlacklist) recordKVUsage(s kvSample) {
	pod, usage := s.pod, s.usage
	if !Enabled || pod == nil || !loadScored(pod) || !(usage >= 0 && usage <= 1) {
		return
	}
	now := time.Now()
	if !now.Before(s.until) {
		return
	}
	high := usage > kvPressureThreshold && now.Before(s.highUntil)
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
		if usage > kvRecoveryThreshold && until.Equal(s.until) {
			return
		}
	} else if !high || (uid != "" && b.LookupPod == nil) {
		return
	}
	if !b.lockForPod(state, pod) {
		return
	}
	wasExcluded := now.Before(state.kvExcludedUntil)
	excluded := high || (wasExcluded && usage > kvRecoveryThreshold)
	if excluded {
		state.kvExcludedUntil = s.until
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

// expireKVExclusions clears the KV exclusions whose samples stopped arriving, so
// they no longer count toward excluded and keep requests on the per-pod path.
// RecordKVUsage cannot reach them, as it needs a fresh sample.
func (b *PodBlacklist) expireKVExclusions(now time.Time) {
	if b.excluded.Load() == 0 {
		return
	}
	expired := func(state *podFailureState) bool {
		return !state.kvExcludedUntil.IsZero() && !now.Before(state.kvExcludedUntil)
	}
	b.pods.Range(func(_, v any) bool {
		state, ok := v.(*podFailureState)
		if !ok {
			return true
		}
		state.mu.RLock()
		stale := expired(state)
		state.mu.RUnlock()
		if stale {
			state.mu.Lock()
			if expired(state) {
				state.kvExcludedUntil = time.Time{}
				b.syncCountLocked(state)
			}
			state.mu.Unlock()
		}
		return true
	})
}
