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

package routeutil

import (
	"errors"
	"time"

	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

var (
	errPodNotTracked = errors.New("pod does not exist in the cache")
	errMissingGPUKV  = &cache.MetricNotFoundError{CacheError: cache.ErrorTypeMetricNotFound, MetricName: metrics.KVCacheUsagePerc}
)

// KVReader reads the KV usage of the pods of one scoring pass, with one clock reading and one
// freshness limit for all of them. Against the gateway's store it shares the pod lookups with
// the other strategies scoring the same pod list in the same routing decision; any other cache,
// including one that wraps the store, is read pod by pod through ReadKVUsage.
type KVReader struct {
	cache     cache.Cache
	pods      []*v1.Pod
	model     string
	now       time.Time
	threshold time.Duration
	shared    *cache.RoutingPods // see ResolvePods
	gpuMetric string             // the GPU KV metric's key in shared
	cpuMetric string             // the CPU KV metric's key in shared
}

// NewKVReader returns a reader over pods for ctx's model.
func NewKVReader(ctx *types.RoutingContext, c cache.Cache, pods []*v1.Pod, now time.Time, threshold time.Duration) KVReader {
	return NewKVReaderWithPods(ctx, c, pods, ResolvePods(ctx, c, pods), now, threshold)
}

// NewKVReaderWithPods is NewKVReader for a caller that already has ResolvePods' result for pods.
func NewKVReaderWithPods(ctx *types.RoutingContext, c cache.Cache, pods []*v1.Pod, shared *cache.RoutingPods, now time.Time, threshold time.Duration) KVReader {
	r := KVReader{cache: c, pods: pods, model: ctx.Model, now: now, threshold: threshold, shared: shared}
	if r.shared != nil {
		r.gpuMetric = r.shared.ModelMetricKey(metrics.KVCacheUsagePerc)
		r.cpuMetric = r.shared.ModelMetricKey(metrics.CPUCacheUsagePerc)
	}
	return r
}

// ResolvePods looks pods up in the gateway's store, or returns the lookup an earlier stage of
// ctx's routing decision made for the same list. It is nil for any other cache, including one
// that wraps the store; the caller then reads pod by pod.
func ResolvePods(ctx *types.RoutingContext, c cache.Cache, pods []*v1.Pod) *cache.RoutingPods {
	// The concrete type, not an optional interface: a wrapper embedding *cache.Store would
	// inherit the method and have its own metric reads bypassed.
	store, ok := c.(*cache.Store)
	if !ok || store == nil || ctx == nil {
		return nil
	}
	// Taken before resolving: if the decision ends meanwhile, the result must not reach the next.
	lookup := ctx.PodLookup()
	if shared, ok := lookup.Load().(*cache.RoutingPods); ok && shared.ResolvedFor(store, pods, ctx.Model) {
		return shared
	}
	resolved := store.ResolveRoutingPods(pods, ctx.Model)
	lookup.Store(resolved)
	return resolved
}

// PodKey returns pod i's key (namespace/name).
func (r *KVReader) PodKey(i int) string {
	if r.shared != nil {
		return r.shared.Key(i)
	}
	return utils.GeneratePodKey(r.pods[i].Namespace, r.pods[i].Name)
}

// GPU is ReadKVUsage of pod i's GPU KV usage.
func (r *KVReader) GPU(i int) (value float64, ok bool, reason string) {
	if r.shared == nil {
		return ReadKVUsage(r.cache, r.pods[i], r.model, metrics.KVCacheUsagePerc, r.now, r.threshold)
	}
	record, found := r.shared.ModelRecord(i, r.gpuMetric)
	return r.check(i, metrics.KVCacheUsagePerc, record, found, errMissingGPUKV)
}

// CPU is ReadKVUsage of pod i's CPU KV usage.
func (r *KVReader) CPU(i int) (value float64, ok bool, reason string) {
	if r.shared == nil {
		return ReadKVUsage(r.cache, r.pods[i], r.model, metrics.CPUCacheUsagePerc, r.now, r.threshold)
	}
	record, found := r.shared.ModelRecord(i, r.cpuMetric)
	if !found && r.shared.Tracked(i) {
		return 0, true, "" // never reported: the engine has no CPU offload
	}
	return r.check(i, metrics.CPUCacheUsagePerc, record, found, errPodNotTracked)
}

// check applies ReadKVUsage's checks to a shared record. missing is the error for a tracked pod
// that has none.
func (r *KVReader) check(i int, metric string, record cache.MetricRecord, found bool, missing error) (float64, bool, string) {
	var err error
	switch {
	case found:
	case r.shared.Tracked(i):
		err = missing
	default:
		err = errPodNotTracked
	}
	return checkKVRecord(r.pods[i], metric, record, err, r.now, r.threshold)
}
