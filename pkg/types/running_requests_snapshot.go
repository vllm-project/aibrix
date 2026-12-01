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

package types

import (
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/utils"
)

// runningRequestsSnapshot holds the running-request counts of the first read in one routing
// decision. With Redis, every read of a pod list is a pipelined HGETALL per pod, and the
// inflight filter, the load-imbalance gate, the strategy and its auto-blend each read the same
// ready pods or a subset of them, so sharing the first read turns three or four fleet-wide
// reads into one.
//
// A snapshot is never changed once it is published: the first read publishes a new one in
// place of the empty one Start put there. With RoutingContext.runningRequests an atomic
// pointer, a reader on another goroutine (e.g. a queue router's serve loop routing a waiting
// request) sees either no snapshot or a complete one, without a lock.
type runningRequestsSnapshot struct {
	// counts is the first read's result, nil until a read succeeds.
	counts map[string]int64
}

// StartRunningRequestsSnapshot makes RunningRequests share the first read until
// StopRunningRequestsSnapshot. The gateway brackets one routing decision with the pair, so
// reads after the decision see live counts. The admission that reserves the chosen pod
// (cache.AdmitPodRunningRequest) is not a read and always goes to the live counter.
//
// The snapshot spans all of the decision, including any time a queue router holds the
// request before routing it, so counts read before such a wait would be stale after it. A
// queued strategy must therefore not read through RunningRequests before it waits. Today
// only the slo* strategies queue, and their backends do not read running-request counts.
func (r *RoutingContext) StartRunningRequestsSnapshot() {
	if r == nil {
		return
	}
	r.runningRequests.Store(&runningRequestsSnapshot{})
}

// StopRunningRequestsSnapshot drops the shared counts, so later reads see live values again.
func (r *RoutingContext) StopRunningRequestsSnapshot() {
	if r == nil {
		return
	}
	r.runningRequests.Store(nil)
}

// RunningRequests returns the running-request count of pods, keyed by utils.GeneratePodKey,
// as read returns it. Outside a snapshot it calls read. Inside one, the first successful read
// is kept, and a later call whose pods all have a count in it is answered from it, so every
// reader in one routing decision sees the same value for a pod. Any other call reads live and
// is not kept. The first read is lazy, so a decision that reads no counts pays nothing. The
// result must not be modified, and inside a snapshot it can hold pods besides the ones asked
// for, so look pods up by key rather than ranging over it.
func (r *RoutingContext) RunningRequests(pods []*v1.Pod, read func(pods []*v1.Pod) (map[string]int64, error)) (map[string]int64, error) {
	if r == nil {
		return read(pods)
	}
	if r.ActiveJobCounts != nil {
		read = withActiveJobs(read, r.ActiveJobCounts)
	}
	s := r.runningRequests.Load()
	if s == nil {
		return read(pods)
	}
	if s.counts == nil {
		counts, err := read(pods)
		if err != nil || counts == nil {
			return counts, err
		}
		// Publish only over the snapshot this call started from, so a Stop in the meantime
		// is not undone.
		r.runningRequests.CompareAndSwap(s, &runningRequestsSnapshot{counts: counts})
		return counts, nil
	}
	if !s.covers(pods) {
		return read(pods)
	}
	return s.counts, nil
}

// withActiveJobs adds the active jobs of each pod to the running-request counts read returns.
// Only a pod with a running-request count gets one, so a pod the read could not count stays
// unknown to its callers. A failed jobs read leaves the counts as read returned them: routing
// on running requests alone is what the gateway did before it counted jobs.
func withActiveJobs(read, jobs func(pods []*v1.Pod) (map[string]int64, error)) func(pods []*v1.Pod) (map[string]int64, error) {
	return func(pods []*v1.Pod) (map[string]int64, error) {
		counts, err := read(pods)
		if err != nil || len(counts) == 0 {
			return counts, err
		}
		active, err := jobs(pods)
		if err != nil || len(active) == 0 {
			return counts, nil
		}
		// read's result may be shared, so sum into a new map.
		sum := make(map[string]int64, len(counts))
		for key, n := range counts {
			sum[key] = n + active[key]
		}
		return sum, nil
	}
}

// CachedRunningRequests returns the running-request counts from an active,
// populated decision snapshot when it covers every non-nil pod in pods, without
// invoking any reader. Callers that need extra per-pod state (such as the
// shared decode ledger) can check this first to reuse the snapshot's counts and
// read only the extra state.
//
// The result must not be modified, and can hold pods besides the ones asked
// for, so look pods up by key rather than ranging over it.
func (r *RoutingContext) CachedRunningRequests(pods []*v1.Pod) (map[string]int64, bool) {
	if r == nil {
		return nil, false
	}
	s := r.runningRequests.Load()
	if !s.covers(pods) {
		return nil, false
	}
	return s.counts, true
}

func (s *runningRequestsSnapshot) covers(pods []*v1.Pod) bool {
	if s == nil || s.counts == nil {
		return false
	}
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		if _, ok := s.counts[utils.GeneratePodKey(pod.Namespace, pod.Name)]; !ok {
			return false
		}
	}
	return true
}
