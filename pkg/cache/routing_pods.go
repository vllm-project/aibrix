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

package cache

import (
	"sync"
	"sync/atomic"
	"time"

	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// RoutingPods is a pod list resolved against the store once, so the stages of one routing
// decision that read the same list (the candidate stage, the load-imbalance gate and each
// strategy) do not each look every pod up again. Entry i belongs to pod i of the list. It is
// safe for concurrent use.
//
// It shares lookups, not verdicts: each reader still applies its own freshness check to a
// record's timestamp.
type RoutingPods struct {
	store   *Store
	model   string
	entries []routingPod

	// gpuKV is read on the first GPUKVRecord call: several strategies need it, but not every
	// stage that resolves a list does.
	gpuKVOnce sync.Once
	gpuKV     []kvRecord
}

type routingPod struct {
	pod          *v1.Pod
	key          string
	tracked      *Pod // nil when the store does not track the pod
	modelMetrics *utils.SyncMap[string, MetricRecord]
}

type kvRecord struct {
	MetricRecord
	ok bool
}

// ResolveRoutingPods looks up each of pods, and its metrics for model.
func (c *Store) ResolveRoutingPods(pods []*v1.Pod, model string) *RoutingPods {
	p := &RoutingPods{store: c, model: model, entries: make([]routingPod, len(pods))}
	for i, pod := range pods {
		e := &p.entries[i]
		e.pod = pod
		e.key = utils.GeneratePodKey(pod.Namespace, pod.Name)
		if tracked, ok := c.metaPods.Load(e.key); ok {
			e.tracked = tracked
			e.modelMetrics = tracked.modelMetricStore(model)
		}
	}
	return p
}

// ResolvedFor reports whether p holds exactly pods, in this order, resolved by c for model.
func (p *RoutingPods) ResolvedFor(c *Store, pods []*v1.Pod, model string) bool {
	if p == nil || p.store != c || p.model != model || len(p.entries) != len(pods) {
		return false
	}
	for i, pod := range pods {
		if p.entries[i].pod != pod {
			return false
		}
	}
	return true
}

// Key returns pod i's key, as utils.GeneratePodKey builds it.
func (p *RoutingPods) Key(i int) string { return p.entries[i].key }

// Tracked reports whether the store had pod i when the list was resolved.
func (p *RoutingPods) Tracked(i int) bool { return p.entries[i].tracked != nil }

// ModelMetricKey returns the key ModelRecord takes for metricName, so a caller reading one
// metric of every pod builds it once.
func (p *RoutingPods) ModelMetricKey(metricName string) string {
	return p.store.getPodModelMetricName(p.model, metricName)
}

// ModelRecord reads pod i's record of a model metric, by its ModelMetricKey. ok is false when
// the pod is not tracked or never reported the metric.
func (p *RoutingPods) ModelRecord(i int, metricKey string) (record MetricRecord, ok bool) {
	if p.entries[i].modelMetrics == nil {
		return MetricRecord{}, false
	}
	return p.entries[i].modelMetrics.Load(metricKey)
}

// PodRecord reads pod i's record of a metric that is not per model. ok is false when the pod is
// not tracked or has no value for the metric.
func (p *RoutingPods) PodRecord(i int, metricName string) (record MetricRecord, ok bool) {
	tracked := p.entries[i].tracked
	if tracked == nil {
		return MetricRecord{}, false
	}
	return tracked.Metrics.Load(metricName)
}

// GPUKVRecord returns pod i's GPU KV usage record. The records of the whole list are read on the
// first call and shared after that.
func (p *RoutingPods) GPUKVRecord(i int) (record MetricRecord, ok bool) {
	p.gpuKVOnce.Do(func() {
		key := p.ModelMetricKey(metrics.KVCacheUsagePerc)
		p.gpuKV = make([]kvRecord, len(p.entries))
		for i := range p.gpuKV {
			p.gpuKV[i].MetricRecord, p.gpuKV[i].ok = p.ModelRecord(i, key)
		}
	})
	return p.gpuKV[i].MetricRecord, p.gpuKV[i].ok
}

// RunningRequestsApprox is GetPodsRunningRequestsApprox for the resolved list.
func (p *RoutingPods) RunningRequestsApprox() map[string]int64 {
	reader := p.store.remoteRunningReader.Load()
	now := p.store.now()
	result := make(map[string]int64, len(p.entries))
	for i := range p.entries {
		if e := &p.entries[i]; e.tracked != nil {
			result[e.key] = approxRunningRequests(reader, e.key, e.tracked, now)
		}
	}
	return result
}

// approxRunningRequests is this gateway's own running count of the pod plus the other gateways'
// last known share. reader is nil without Redis.
func approxRunningRequests(reader *remoteRunningReader, podKey string, pod *Pod, now time.Time) int64 {
	count := int64(atomic.LoadInt32(&pod.runningRequests))
	if reader != nil {
		remote, _ := reader.freshCount(podKey, now)
		count = addSaturatedInt64(count, remote)
	}
	return count
}
