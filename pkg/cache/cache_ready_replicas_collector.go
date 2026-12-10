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
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
)

const (
	// TelemetryUnattributedServingConfig is used when a pod carries neither an
	// explicit serving-config label nor a recognized workload owner name, or when
	// a request completed under RouterNotSet with no attributed target pod.
	TelemetryUnattributedServingConfig = "unattributed"
	// TelemetryUnknownLabel is the bounded fallback for unknown gpu_type or engine.
	TelemetryUnknownLabel = "unknown"
	// TelemetryDeploymentModeAggregated marks standard non-PD replicas.
	TelemetryDeploymentModeAggregated = "aggregated"

	stormServiceNameLabel = "storm-service-name"
)

// PodServingConfig resolves the bounded serving_config label for a pod:
// model.aibrix.ai/serving-config -> Deployment/RayCluster workload name ->
// StormService name -> "unattributed".
func PodServingConfig(pod *v1.Pod) string {
	if pod == nil {
		return TelemetryUnattributedServingConfig
	}
	if cfg := pod.Labels[constants.ModelLabelServingConfig]; cfg != "" {
		return cfg
	}
	if cfg := utils.DeploymentNameFromPod(pod); cfg != "" {
		return cfg
	}
	if cfg := pod.Labels[stormServiceNameLabel]; cfg != "" {
		return cfg
	}
	return TelemetryUnattributedServingConfig
}

// PodGPUType resolves the bounded gpu_type label for a pod:
// model.aibrix.ai/gpu-sku -> "unknown".
func PodGPUType(pod *v1.Pod) string {
	if pod == nil {
		return TelemetryUnknownLabel
	}
	if sku := pod.Labels[constants.ModelLabelGPUSKU]; sku != "" {
		return sku
	}
	return TelemetryUnknownLabel
}

// PodEngineType resolves the bounded engine label for a pod, preferring a
// caller-supplied resolved engine (e.g. from ModelClaim scrape detection), then
// pod label/annotation model.aibrix.ai/engine, falling back to "unknown".
func PodEngineType(pod *v1.Pod, resolvedOverride string) string {
	if resolvedOverride != "" {
		return resolvedOverride
	}
	if pod == nil {
		return TelemetryUnknownLabel
	}
	if engine := pod.Labels[constants.ModelLabelEngine]; engine != "" {
		return engine
	}
	if engine := pod.Annotations[constants.ModelLabelEngine]; engine != "" {
		return engine
	}
	return TelemetryUnknownLabel
}

// PodReplicaDeploymentMode returns the replica-level deployment_mode label:
// "prefill", "decode", "encode", or "aggregated".
func PodReplicaDeploymentMode(pod *v1.Pod) string {
	if role := pdRole(pod); role != "" {
		return role
	}
	return TelemetryDeploymentModeAggregated
}

// ResolvedPodEngine returns the resolved engine type for (pod, modelName),
// including scrape-detected engines on ModelClaim pods.
func (c *Store) ResolvedPodEngine(pod *v1.Pod, modelName string) string {
	var override string
	if pod != nil && modelName != "" {
		if metaPod, ok := c.metaPods.Load(utils.GeneratePodKey(pod.Namespace, pod.Name)); ok && metaPod != nil {
			if target := metaPod.claimMetrics[modelName]; target != nil {
				override = target.resolvedEngineType()
			}
		}
	}
	return PodEngineType(pod, override)
}

type readyReplicasKey struct {
	model          string
	servingConfig  string
	gpuType        string
	engine         string
	deploymentMode string
}

// readyReplicasCollector exports aibrix_gateway_ready_replicas at Prometheus
// scrape time with zero request hot-path overhead. Each gateway replica emits
// its own view; PromQL queries aggregate across M > 1 gateways with max by (...).
type readyReplicasCollector struct {
	store *Store
	desc  *prometheus.Desc
}

func newReadyReplicasCollector(store *Store) *readyReplicasCollector {
	return &readyReplicasCollector{
		store: store,
		desc: prometheus.NewDesc(
			"aibrix_gateway_ready_replicas",
			"Number of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode as observed by this gateway.",
			[]string{"model", "serving_config", "gpu_type", "engine", "deployment_mode"},
			nil,
		),
	}
}

func (c *readyReplicasCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *readyReplicasCollector) Collect(ch chan<- prometheus.Metric) {
	counts := make(map[readyReplicasKey]float64)

	c.store.mu.RLock()
	c.store.metaModels.Range(func(modelName string, meta *Model) bool {
		// LoRA ModelAdapter entries share their host base-model pods; skip them so
		// capacity is counted once under the base model (matching ctx.MetricModel()).
		if meta == nil || meta.BaseModel != "" || meta.Pods == nil {
			return true
		}
		for _, pod := range meta.Pods.Array().All() {
			if pod == nil || !isPodWithHTTPServer(pod) {
				continue
			}
			key := readyReplicasKey{
				model:          modelName,
				servingConfig:  PodServingConfig(pod),
				gpuType:        PodGPUType(pod),
				engine:         c.store.ResolvedPodEngine(pod, modelName),
				deploymentMode: PodReplicaDeploymentMode(pod),
			}
			if _, exists := counts[key]; !exists {
				// Emit 0 while known pods are NotReady or quarantined so capacity
				// dashboards drop cleanly to zero instead of holding stale samples.
				counts[key] = 0
			}
			if utils.FilterReadyPod(pod) && !c.store.isPodQuarantined(pod) {
				counts[key]++
			}
		}
		return true
	})
	c.store.mu.RUnlock()

	for key, count := range counts {
		metric, err := prometheus.NewConstMetric(
			c.desc,
			prometheus.GaugeValue,
			count,
			key.model,
			key.servingConfig,
			key.gpuType,
			key.engine,
			key.deploymentMode,
		)
		if err != nil {
			ch <- prometheus.NewInvalidMetric(c.desc, err)
			continue
		}
		ch <- metric
	}
}

func initReadyReplicasCollector(store *Store, registerer prometheus.Registerer, stopCh <-chan struct{}) error {
	collector := newReadyReplicasCollector(store)
	if err := registerer.Register(collector); err != nil {
		return err
	}
	if stopCh != nil {
		go func() {
			<-stopCh
			registerer.Unregister(collector)
		}()
	}
	return nil
}
