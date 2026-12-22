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
	"sort"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

var podGatewayMetricLabelNames = func() []string {
	labels := metrics.DefaultMetricLabels(&v1.Pod{
		Spec: v1.PodSpec{
			Containers: []v1.Container{{}},
		},
	}, &types.RoutingContext{})
	labelNames := make([]string, 0, len(labels))
	for name := range labels {
		labelNames = append(labelNames, name)
	}
	sort.Strings(labelNames)
	return labelNames
}()

// gatewayMetricLabelValues caches labels on the immutable Pod metadata. Pod
// updates replace the cache object, so model, engine and role changes get new
// labels without retaining historical series. The once also supports concurrent
// first scrapes of pods constructed directly rather than through addPodLocked.
func (pod *Pod) gatewayMetricLabelValues() []string {
	pod.gatewayMetricLabelsOnce.Do(func() {
		modelName, _ := getModelNameFromPod(pod.Pod)
		labels := metrics.DefaultMetricLabels(pod.Pod, &types.RoutingContext{Model: modelName})
		pod.gatewayMetricLabels = make([]string, len(podGatewayMetricLabelNames))
		for i, name := range podGatewayMetricLabelNames {
			pod.gatewayMetricLabels[i] = labels[name]
		}
	})
	return pod.gatewayMetricLabels
}

// podGatewayMetricsCollector exports this gateway's per-pod gauges at scrape
// time: the running-request estimate and the 1-minute drain rate. It derives
// the series from the pods currently in the cache, so a deleted or relabeled
// pod retains no historical series.
type podGatewayMetricsCollector struct {
	store         *Store
	runningDesc   *prometheus.Desc
	drainRateDesc *prometheus.Desc
}

func newPodGatewayMetricsCollector(store *Store) *podGatewayMetricsCollector {
	return &podGatewayMetricsCollector{
		store: store,
		runningDesc: prometheus.NewDesc(metrics.RealtimeNumRequestsRunning,
			"This gateway's estimate of in-flight requests for the target pod, including recent counts from other gateways",
			podGatewayMetricLabelNames, nil),
		drainRateDesc: prometheus.NewDesc(metrics.RealtimeRunningRequestsDrainRate1m,
			"1-minute rolling rate of requests completed per second on an inference pod, as tracked by the gateway",
			podGatewayMetricLabelNames, nil),
	}
}

func (c *podGatewayMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.runningDesc
	ch <- c.drainRateDesc
}

func (c *podGatewayMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	now := c.store.snapshotNow()
	c.store.metaPods.Range(func(_ string, pod *Pod) bool {
		if pod == nil || pod.Pod == nil || !utils.FilterReadyPod(pod.Pod) || c.store.isPodQuarantined(pod.Pod) {
			return true
		}
		labelValues := pod.gatewayMetricLabelValues()
		if value, ready := c.store.runningRequestsEstimate(pod, now); ready {
			c.emit(ch, c.runningDesc, value, labelValues)
		}
		if record, ok := pod.Metrics.Load(metrics.RealtimeRunningRequestsDrainRate1m); ok {
			if value, ok := record.Value.(*metrics.SimpleMetricValue); ok && value != nil {
				c.emit(ch, c.drainRateDesc, value.Value, labelValues)
			}
		}
		return true
	})
}

func (c *podGatewayMetricsCollector) emit(ch chan<- prometheus.Metric, desc *prometheus.Desc, value float64, labelValues []string) {
	metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, value, labelValues...)
	if err != nil {
		klog.ErrorS(err, "Skipping pod gauge with invalid labels", "metric", desc, "labels", labelValues)
		return
	}
	ch <- metric
}

func initPodGatewayMetricsCollector(store *Store, registerer prometheus.Registerer, stopCh <-chan struct{}) error {
	collector := newPodGatewayMetricsCollector(store)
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

// podOutputRateCollector exports, at scrape time, the per-request output-token rate this gateway
// measured for each pod and the share of the pod's requests that finished without output tokens,
// each with the time since it was last updated: both keep their last value while the pod is idle.
// It reads the pod records, so a deleted pod leaves no series, and a pod without a value has
// none. The model label is the pod's, as on gateway_pod_outstanding_requests; the values are per
// pod, so on a pod that serves several models they cover all of them.
type podOutputRateCollector struct {
	store       *Store
	now         func() time.Time
	rate        *prometheus.Desc
	rateAge     *prometheus.Desc
	fraction    *prometheus.Desc
	fractionAge *prometheus.Desc
}

func newPodOutputRateCollector(store *Store, gatewayName string) *podOutputRateCollector {
	labels := []string{"target_namespace", "target_pod", "model"}
	constLabels := prometheus.Labels{"gateway_pod": gatewayName}
	return &podOutputRateCollector{
		store: store,
		now:   time.Now,
		rate: prometheus.NewDesc(
			"gateway_pod_output_tokens_per_request_second",
			"Output tokens per second of one request's time on the pod, over requests this gateway routed (EWMA of ~1-minute windows). Not updated while the pod completes too few requests; see gateway_pod_output_rate_age_seconds.",
			labels, constLabels),
		rateAge: prometheus.NewDesc(
			"gateway_pod_output_rate_age_seconds",
			"Seconds since gateway_pod_output_tokens_per_request_second was last updated for the pod.",
			labels, constLabels),
		fraction: prometheus.NewDesc(
			"gateway_pod_requests_without_output_tokens_fraction",
			"Share of the requests this gateway routed to the pod that finished without output tokens (aborted, failed, or streamed without stream_options.include_usage), in the last ~1-minute window in which any finished. Not a failure rate. They are not part of gateway_pod_output_tokens_per_request_second. Keeps its last value while the pod is idle; see gateway_pod_requests_without_output_tokens_fraction_age_seconds.",
			labels, constLabels),
		fractionAge: prometheus.NewDesc(
			"gateway_pod_requests_without_output_tokens_fraction_age_seconds",
			"Seconds since gateway_pod_requests_without_output_tokens_fraction was last updated for the pod.",
			labels, constLabels),
	}
}

func (c *podOutputRateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.rate
	ch <- c.rateAge
	ch <- c.fraction
	ch <- c.fractionAge
}

func (c *podOutputRateCollector) Collect(ch chan<- prometheus.Metric) {
	now := c.now()
	c.store.metaPods.Range(func(_ string, pod *Pod) bool {
		if pod == nil || pod.Pod == nil {
			return true
		}
		modelName, _ := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
		emit := func(desc *prometheus.Desc, value float64) {
			metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, value, pod.Namespace, pod.Name, modelName)
			if err != nil {
				ch <- prometheus.NewInvalidMetric(desc, err)
				return
			}
			ch <- metric
		}
		if record, ok := pod.Metrics.Load(metrics.RealtimeOutputTokensPerRequestSecondEWMA); ok {
			emit(c.rate, record.Value.GetSimpleValue())
			emit(c.rateAge, now.Sub(record.Timestamp).Seconds())
		}
		if record, ok := pod.Metrics.Load(metrics.RealtimeRequestsWithoutOutputTokensFraction1m); ok {
			emit(c.fraction, record.Value.GetSimpleValue())
			emit(c.fractionAge, now.Sub(record.Timestamp).Seconds())
		}
		return true
	})
}

func initPodOutputRateCollector(store *Store, registerer prometheus.Registerer, stopCh <-chan struct{}) error {
	collector := newPodOutputRateCollector(store, gatewayPodName)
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

// podOutstandingCollector reads the local request ledger at scrape time. It
// deliberately bypasses the metric cache, which can contain a cross-gateway
// estimate and stops refreshing when engine metric fetches fail.
type podOutstandingCollector struct {
	store *Store
	desc  *prometheus.Desc
}

func newPodOutstandingCollector(store *Store, gatewayName string) *podOutstandingCollector {
	return &podOutstandingCollector{
		store: store,
		desc: prometheus.NewDesc(
			"gateway_pod_outstanding_requests",
			"Requests routed by this gateway to a pod that have not completed.",
			[]string{"namespace", "pod", "model"},
			prometheus.Labels{"gateway_pod": gatewayName},
		),
	}
}

func (c *podOutstandingCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *podOutstandingCollector) Collect(ch chan<- prometheus.Metric) {
	c.store.metaPods.Range(func(_ string, pod *Pod) bool {
		if pod == nil || pod.Pod == nil {
			return true
		}
		modelName, _ := constants.ModelNameFromMetadata(pod.Labels, pod.Annotations)
		metric, err := prometheus.NewConstMetric(c.desc, prometheus.GaugeValue,
			float64(atomic.LoadInt32(&pod.runningRequests)), pod.Namespace, pod.Name, modelName)
		if err != nil {
			ch <- prometheus.NewInvalidMetric(c.desc, err)
			return true
		}
		ch <- metric
		return true
	})
}

func initPodOutstandingCollector(store *Store, registerer prometheus.Registerer, stopCh <-chan struct{}) error {
	collector := newPodOutstandingCollector(store, gatewayPodName)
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
			"Pre-aggregated count of ready, non-quarantined HTTP-serving backend replicas per model, "+
				"serving config, GPU type, engine, and deployment mode "+
				"(no per-pod label; use model_replicas for per-pod joins).",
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
		if meta == nil || meta.GetBaseModel() != "" || meta.Pods == nil {
			return true
		}
		for _, pod := range meta.Pods.Array().All() {
			if pod == nil || !isPodWithHTTPServer(pod) {
				continue
			}
			engine := c.store.ResolvedPodEngine(pod, modelName)
			key := readyReplicasKey{
				model:          modelName,
				servingConfig:  c.store.ResolvedPodServingConfig(pod, modelName, engine),
				gpuType:        c.store.ResolvedPodGPUType(pod),
				engine:         engine,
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
