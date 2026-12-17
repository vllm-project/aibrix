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
	"context"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"k8s.io/klog/v2"
)

const servingSignalsScrapeTimeout = time.Second

var servingSignalsFetcher = metrics.NewEngineMetricsFetcherWithConfig(metrics.EngineMetricsFetcherConfig{
	Timeout: servingSignalsScrapeTimeout,
})

var servingSignalNames = []string{
	metrics.ModelServingRequestsQueued,
	metrics.ModelServingRequestsRunning,
	metrics.ModelServingRequestDurationSeconds,
	metrics.ModelServingTimeToFirstTokenSeconds,
	metrics.ModelServingTimePerOutputTokenSeconds,
}

func isServingSignal(name string) bool {
	return slices.Contains(servingSignalNames, name)
}

func (c *Store) clearServingSignals(pod *Pod) {
	modelName, ok := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	if !ok {
		return
	}
	store := pod.modelMetricStore(modelName)
	for _, name := range servingSignalNames {
		store.Delete(c.getPodModelMetricName(modelName, name))
	}
}

func (c *Store) scrapeServingSignals(pod *Pod) {
	rawPort := pod.Labels[constants.ModelLabelServingSignalsPort]
	if rawPort == "" || pod.Models.Len() != 1 || pdRole(pod.Pod) != "" {
		return
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return
	}
	engine := metrics.GetEngineType(*pod.Pod)
	if engine != metrics.EngineNameVLLM && engine != metrics.EngineNameSGLang {
		return
	}
	modelName, ok := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
	if !ok {
		return
	}

	startedAt := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), servingSignalsScrapeTimeout)
	defer cancel()
	endpoint := net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port))
	result, err := servingSignalsFetcher.FetchModelTypedMetrics(ctx, endpoint, engine, pod.Name, modelName, servingSignalNames)
	fetchedAt := time.Now()

	c.mu.RLock()
	defer c.mu.RUnlock()
	current, ok := c.metaPods.Load(podMetricsBackoffKey(pod))
	// A ModelAdapter can change the model count in place during the scrape.
	if !ok || current != pod || pod.Models.Len() != 1 {
		return
	}

	store := pod.modelMetricStore(modelName)
	for _, name := range servingSignalNames {
		key := c.getPodModelMetricName(modelName, name)
		if result != nil && err == nil {
			if value, ok := result.ModelMetrics[key]; ok {
				store.Store(key, MetricRecord{Value: value, Timestamp: fetchedAt})
				continue
			}
		}
		store.Delete(key)
	}
	if err != nil {
		klog.V(4).InfoS("Failed to collect model-serving signals", "pod", klog.KObj(pod.Pod), "error", err)
		return
	}
	klog.V(5).InfoS("Collected model-serving signals", "pod", klog.KObj(pod.Pod), "samples", len(result.ModelMetrics), "duration", fetchedAt.Sub(startedAt))
}
