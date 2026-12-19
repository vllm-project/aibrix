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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func runningRequestsTestPod(namespace, name string) *Pod {
	return &Pod{Pod: requestTrackerTestPod(name, namespace, "", "10.0.0.1")}
}

func runningRequestsMetricsHandler(t *testing.T, store *Store) http.Handler {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	require.NoError(t, initPodGatewayMetricsCollector(store, registry, nil))
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

func runningRequestGaugeSamples(t *testing.T, handler http.Handler, namespace, podName string) map[string]float64 {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(response.Body)
	require.NoError(t, err)
	values := make(map[string]float64)
	for _, sample := range families[metrics.RealtimeNumRequestsRunning].GetMetric() {
		name, _ := metrics.GetLabelValueForKey(sample, "pod")
		ns, _ := metrics.GetLabelValueForKey(sample, "namespace")
		if name == podName && ns == namespace {
			model, err := metrics.GetLabelValueForKey(sample, "model")
			require.NoError(t, err)
			require.NotNil(t, sample.Gauge)
			_, duplicate := values[model]
			require.False(t, duplicate, "duplicate series for model %q", model)
			values[model] = sample.Gauge.GetValue()
		}
	}
	return values
}

func TestPodGatewayMetricsCollector_PodEligibility(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*v1.Pod)
		quarantine bool
	}{
		{name: "unready", mutate: func(pod *v1.Pod) { pod.Status.Conditions[0].Status = v1.ConditionFalse }},
		{name: "no-ready-condition", mutate: func(pod *v1.Pod) { pod.Status.Conditions = nil }},
		{name: "no-ip", mutate: func(pod *v1.Pod) { pod.Status.PodIP = "" }},
		{name: "terminating", mutate: func(pod *v1.Pod) {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}},
		{name: "draining", mutate: func(pod *v1.Pod) {
			pod.Annotations = map[string]string{constants.PodDrainingAnnotationKey: "true"}
		}},
		{name: "quarantined", quarantine: true},
	}
	for _, source := range []string{"snapshot", "reader"} {
		for _, tt := range tests {
			t.Run(source+"/"+tt.name, func(t *testing.T) {
				now := time.Now()
				store := NewForTest()
				store.snapshotClock = func() time.Time { return now }
				original := requestTrackerTestPod("eligible", "inference", "model", "10.0.0.1")
				store.addPod(original)
				const key = "inference/eligible"
				pod, ok := store.metaPods.Load(key)
				require.True(t, ok)
				atomic.StoreInt32(&pod.runningRequests, 2)
				maxAge := remoteRunningMaxAge
				store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{
					entries: map[string][]remoteRunningEntry{key: {{count: 5, readAt: now}}},
				})
				if source == "reader" {
					reader := newRemoteRunningReader(store, time.Second)
					reader.publish(key, 5, now)
					store.remoteRunningReader.Store(reader)
					maxAge = reader.maxAge
				}
				handler := runningRequestsMetricsHandler(t, store)
				scrape := func() map[string]float64 {
					return runningRequestGaugeSamples(t, handler, original.Namespace, original.Name)
				}
				require.Equal(t, map[string]float64{"model": 7}, scrape())

				updated := original.DeepCopy()
				if tt.mutate != nil {
					tt.mutate(updated)
					store.updatePod(original, updated)
				}
				checker := &pointerQuarantine{quarantined: tt.quarantine}
				store.SetPodQuarantineChecker(checker)
				require.Empty(t, scrape(), "ineligible pods must not look like idle or loaded routing candidates")
				now = now.Add(maxAge + time.Nanosecond)
				require.Empty(t, scrape(), "remote expiry must not bring an ineligible pod back as a local-only sample")

				store.ClearPodQuarantineChecker(checker)
				if tt.mutate != nil {
					store.updatePod(updated, original)
				}
				pod, ok = store.metaPods.Load(key)
				require.True(t, ok)
				atomic.StoreInt32(&pod.runningRequests, 0)
				require.Equal(t, map[string]float64{"model": 0}, scrape(), "a recovered pod exports a valid local zero without another sync")
			})
		}
	}
}

func TestRunningRequestsGauge_RequestInterleaving(t *testing.T) {
	for _, source := range []string{"snapshot", "reader"} {
		t.Run(source, func(t *testing.T) {
			const modelName = "model"
			now := time.Now()
			store := NewForTest()
			store.snapshotClock = func() time.Time { return now }
			original := requestTrackerTestPod("interleaved", "inference", modelName, "10.0.0.1")
			store.addPod(original)
			podKey := "inference/interleaved"
			pod, ok := store.metaPods.Load(podKey)
			require.True(t, ok)
			publish := func(count int64) {
				store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{
					entries: map[string][]remoteRunningEntry{podKey: {{count: count, readAt: now}}},
				})
			}
			if source == "reader" {
				reader := newRemoteRunningReader(store, time.Second)
				store.remoteRunningReader.Store(reader)
				publish = func(count int64) { reader.publish(podKey, count, now) }
			}
			publish(5)
			handler := runningRequestsMetricsHandler(t, store)
			check := func(want float64) {
				t.Helper()
				require.Equal(t, map[string]float64{modelName: want},
					runningRequestGaugeSamples(t, handler, original.Namespace, original.Name))
			}

			store.syncRunningRequestsGlobally(pod)
			check(5)
			ctx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", "request", "")
			ctx.SetTargetPod(original)
			term := store.AddRequestCount(ctx, "request", modelName)
			check(6)
			store.syncRunningRequestsGlobally(pod)
			check(6)
			store.DoneRequestCount(ctx, "request", modelName, term)
			check(5)

			// No engine metrics fetch or estimate sync runs from here on. The
			// record ages out, but a newly read remote count must still be visible.
			now = now.Add(10 * time.Second)
			publish(7)
			check(7)
			ctx = types.NewRoutingContext(context.Background(), "least-request", modelName, "", "later-request", "")
			ctx.SetTargetPod(original)
			term = store.AddRequestCount(ctx, "later-request", modelName)
			check(8)
			store.DoneRequestCount(ctx, "later-request", modelName, term)
			check(7)
		})
	}
}

func TestRunningRequestsGauge_RequestBeforeRemoteInitialization(t *testing.T) {
	for _, source := range []string{"snapshot", "reader"} {
		t.Run(source, func(t *testing.T) {
			const modelName = "model"
			store := NewForTest()
			pod := requestTrackerTestPod("uninitialized", "inference", modelName, "10.0.0.1")
			store.addPod(pod)
			if source == "reader" {
				// An unread active reader must not fall back to this snapshot.
				store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
				store.remoteRunningReader.Store(newRemoteRunningReader(store, time.Second))
			}
			handler := runningRequestsMetricsHandler(t, store)
			ctx := types.NewRoutingContext(context.Background(), "least-request", modelName, "", "request", "")
			ctx.SetTargetPod(pod)
			term := store.AddRequestCount(ctx, "request", modelName)
			require.Empty(t, runningRequestGaugeSamples(t, handler, pod.Namespace, pod.Name))
			store.DoneRequestCount(ctx, "request", modelName, term)
			require.Empty(t, runningRequestGaugeSamples(t, handler, pod.Namespace, pod.Name))
		})
	}
}

func TestRunningRequestsGauge_PodLifecycle(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("running-lifecycle", "inference", "old-model", "10.0.0.1")
	updated := original.DeepCopy()
	updated.Labels[constants.ModelLabelName] = "new-model"
	store.addPod(original)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	pod, ok := store.metaPods.Load("inference/running-lifecycle")
	require.True(t, ok)
	atomic.StoreInt32(&pod.runningRequests, 7)
	store.syncRunningRequestsGlobally(pod)
	handler := runningRequestsMetricsHandler(t, store)
	scrape := func() map[string]float64 {
		return runningRequestGaugeSamples(t, handler, original.Namespace, original.Name)
	}
	require.Equal(t, map[string]float64{"old-model": 7}, scrape())

	store.updatePod(original, updated)
	require.Equal(t, map[string]float64{"new-model": 7}, scrape(), "relabeling must not wait for another metric sync")
	pod, ok = store.metaPods.Load("inference/running-lifecycle")
	require.True(t, ok)

	store.deletePod(updated)
	store.syncRunningRequestsGlobally(pod)
	require.Empty(t, scrape())
	store.addPod(requestTrackerTestPod(original.Name, original.Namespace, "new-model", "10.0.0.2"))
	store.syncRunningRequestsGlobally(pod)
	require.Equal(t, map[string]float64{"new-model": 0}, scrape(), "syncing the old pod must not affect its replacement")
}

func TestRunningRequestsGauge_Freshness(t *testing.T) {
	for _, source := range []string{"snapshot", "reader"} {
		t.Run(source, func(t *testing.T) {
			now := time.Now()
			store := NewForTest()
			store.snapshotClock = func() time.Time { return now }
			pod := runningRequestsTestPod("inference", "freshness")
			pod.Labels = map[string]string{constants.ModelLabelName: "model"}
			atomic.StoreInt32(&pod.runningRequests, 2)
			const podKey = "inference/freshness"
			store.metaPods.Store(podKey, pod)
			handler := runningRequestsMetricsHandler(t, store)
			scrape := func() map[string]float64 {
				return runningRequestGaugeSamples(t, handler, pod.Namespace, pod.Name)
			}
			require.Empty(t, scrape(), "an uninitialized remote source withholds the estimate")

			maxAge := remoteRunningMaxAge
			publish := func(count int64) {
				store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{
					entries: map[string][]remoteRunningEntry{podKey: {
						{count: count, readAt: now},
						{count: 99, readAt: now.Add(-maxAge - time.Nanosecond)},
					}},
				})
			}
			if source == "reader" {
				reader := newRemoteRunningReader(store, 2*time.Second)
				store.remoteRunningReader.Store(reader)
				maxAge = reader.maxAge
				publish = func(count int64) { reader.publish(podKey, count, now) }
			}
			publish(5)
			require.Equal(t, map[string]float64{"model": 7}, scrape(), "no engine fetch or metric record is needed")

			// Request-path writes, including an old record or a nil value, must
			// neither replace the estimate nor determine whether it is fresh.
			for _, record := range []MetricRecord{
				{Timestamp: now},
				{Value: &metrics.SimpleMetricValue{Value: 99}},
				{Value: &metrics.SimpleMetricValue{Value: 99}, Timestamp: now.Add(-time.Hour)},
				{Value: &metrics.SimpleMetricValue{Value: 99}, Timestamp: now},
			} {
				pod.Metrics.Store(metrics.RealtimeNumRequestsRunning, record)
				require.Equal(t, map[string]float64{"model": 7}, scrape())
			}

			now = now.Add(maxAge)
			require.Equal(t, map[string]float64{"model": 7}, scrape(), "the remote age boundary is inclusive")
			now = now.Add(time.Nanosecond)
			require.Equal(t, map[string]float64{"model": 2}, scrape(), "expired remote contributions fall back to local")
			atomic.StoreInt32(&pod.runningRequests, 0)
			require.Equal(t, map[string]float64{"model": 0}, scrape(), "a local zero remains visible after remote expiry")
			publish(3)
			require.Equal(t, map[string]float64{"model": 3}, scrape(), "a fresh remote read is visible without a metric sync")
		})
	}
}

func TestPodGatewayMetricsCollector_SharedLabels(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("decode-0", "inference", "model", "10.0.0.1")
	original.Labels = map[string]string{constants.ModelLabelName: "model", constants.ModelLabelEngine: "sglang", "role-name": "decode"}
	original.Spec.Containers = []v1.Container{{Env: []v1.EnvVar{
		{Name: "ROLESET_NAME", Value: "group-a"},
		{Name: "ROLE_NAME", Value: "prefill"},
		{Name: "ROLE_REPLICA_INDEX", Value: "2"},
	}}}
	store.addPod(original)
	pod, ok := store.metaPods.Load("inference/decode-0")
	require.True(t, ok)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	atomic.StoreInt32(&pod.runningRequests, 8)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodGatewayMetricsCollector(store))
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.NotEmpty(t, families[0].GetHelp())
	require.Equal(t, "This gateway's estimate of in-flight requests for the target pod, including recent counts from other gateways", families[0].GetHelp())
	require.Len(t, families[0].Metric, 1)
	sample := families[0].Metric[0]
	labels := make(map[string]string)
	for _, label := range sample.Label {
		labels[label.GetName()] = label.GetValue()
	}
	require.Equal(t, map[string]string{
		"namespace": "inference", "pod": "decode-0", "model": "model", "lora_adapter": "",
		"engine_type": "sglang", "roleset": "group-a", "role": "decode", "role_replica_index": "2",
		"gateway_pod": metrics.GatewayPodName(),
	}, labels)
	require.Equal(t, float64(8), sample.GetGauge().GetValue())

	updated := original.DeepCopy()
	updated.Labels[constants.ModelLabelName] = "updated-model"
	updated.Labels[constants.ModelLabelEngine] = "vllm"
	updated.Labels["role-name"] = "prefill"
	updated.Spec.Containers[0].Env = []v1.EnvVar{
		{Name: "ROLESET_NAME", Value: "group-b"},
		{Name: "ROLE_REPLICA_INDEX", Value: "3"},
	}
	store.updatePod(original, updated)
	families, err = registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Len(t, families[0].Metric, 1, "old label combinations must disappear")
	sample = families[0].Metric[0]
	labels = make(map[string]string)
	for _, label := range sample.Label {
		labels[label.GetName()] = label.GetValue()
	}
	require.Equal(t, map[string]string{
		"namespace": "inference", "pod": "decode-0", "model": "updated-model", "lora_adapter": "",
		"engine_type": "vllm", "roleset": "group-b", "role": "prefill", "role_replica_index": "3",
		"gateway_pod": metrics.GatewayPodName(),
	}, labels, "pod replacement must rebuild all cached metadata labels without another sync")
	require.Equal(t, float64(8), sample.GetGauge().GetValue())
}

func TestPodGatewayMetricsCollector_InvalidPods(t *testing.T) {
	store := NewForTest()
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	store.metaPods.Store("inference/nil", nil)
	store.metaPods.Store("inference/empty", &Pod{})
	pod := runningRequestsTestPod("inference", "invalid-model")
	pod.Annotations = map[string]string{constants.ModelLabelName: "bad\xffname"}
	store.metaPods.Store("inference/invalid-model", pod)
	valid := runningRequestsTestPod("inference", "valid")
	valid.Labels = map[string]string{constants.ModelLabelName: "model"}
	atomic.StoreInt32(&valid.runningRequests, 2)
	store.metaPods.Store("inference/valid", valid)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodGatewayMetricsCollector(store))
	handler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	require.Empty(t, runningRequestGaugeSamples(t, handler, pod.Namespace, pod.Name))
	require.Equal(t, map[string]float64{"model": 2},
		runningRequestGaugeSamples(t, handler, valid.Namespace, valid.Name), "one invalid pod must not fail the whole scrape")
}

func TestPodGatewayMetricsCollector_ConcurrentUpdatesAndScrapes(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("concurrent", "inference", "model", "10.0.0.1")
	original.Spec.Containers = []v1.Container{{Env: []v1.EnvVar{{Name: "ROLESET_NAME", Value: "group-0"}}}}
	store.addPod(original)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodGatewayMetricsCollector(store))
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		current := original
		for i := 0; i < 100; i++ {
			requestID := strconv.Itoa(i)
			ctx := types.NewRoutingContext(context.Background(), "least-request", "model", "", requestID, "")
			ctx.SetTargetPod(current)
			term := store.AddRequestCount(ctx, requestID, "model")
			pod, ok := store.metaPods.Load("inference/concurrent")
			if !ok {
				t.Error("pod missing before update")
				return
			}
			store.syncRunningRequestsGlobally(pod)
			updated := current.DeepCopy()
			updated.Spec.Containers[0].Env[0].Value = "group-" + strconv.Itoa(i%2)
			updated.Status.Conditions[0].Status = v1.ConditionFalse
			store.updatePod(current, updated)
			ready := updated.DeepCopy()
			ready.Status.Conditions[0].Status = v1.ConditionTrue
			store.updatePod(updated, ready)
			store.DoneRequestCount(ctx, requestID, "model", term)
			current = ready
		}
	}()
	defer wg.Wait()
	close(start)
	for i := 0; i < 100; i++ {
		families, err := registry.Gather()
		require.NoError(t, err)
		for _, family := range families {
			for _, sample := range family.Metric {
				require.GreaterOrEqual(t, sample.GetGauge().GetValue(), float64(0))
				require.LessOrEqual(t, sample.GetGauge().GetValue(), float64(1))
				roleset, err := metrics.GetLabelValueForKey(sample, "roleset")
				require.NoError(t, err)
				require.Contains(t, []string{"group-0", "group-1"}, roleset)
			}
		}
	}
}

func TestInitWithOptions_PodGatewayMetricsCollector(t *testing.T) {
	// InitWithOptions is a process singleton. Exercise the actual production
	// registration in a child process without resetting globals used by other tests.
	const childEnv = "AIBRIX_TEST_POD_GATEWAY_METRICS_INIT"
	if os.Getenv(childEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInitWithOptions_PodGatewayMetricsCollector$", "-test.count=1")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	t.Setenv("PROMETHEUS_ENDPOINT", "")
	t.Setenv("PROMETHEUS_BASIC_AUTH_SECRET_NAME", "")
	enableModelGPUProfileCaching = false
	enableGPUOptimizerTracing = false
	podMetricRefreshInterval = time.Hour
	registry := prometheus.NewPedanticRegistry()
	prometheus.DefaultRegisterer = registry
	prometheus.DefaultGatherer = registry
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopCollector := func() { stopOnce.Do(func() { close(stop) }) }
	t.Cleanup(stopCollector)
	store := InitWithOptions(nil, stop, InitOptions{
		IsGateway: true,
		DiscoveryProvider: &mockProvider{events: []discovery.WatchEvent{{
			Type: discovery.EventAdd, Object: requestTrackerTestPod("registered", "inference", "model", "10.0.0.1"),
		}}},
	})
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	handler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	require.Equal(t, map[string]float64{"model": 0},
		runningRequestGaugeSamples(t, handler, "inference", "registered"))
	stopCollector()
	require.Eventually(t, func() bool {
		families, err := registry.Gather()
		if err != nil {
			return false
		}
		for _, family := range families {
			if family.GetName() == metrics.RealtimeNumRequestsRunning {
				return false
			}
		}
		return true
	}, time.Second, time.Millisecond)
}

func TestInitPodGatewayMetricsCollector_RegistrationLifecycle(t *testing.T) {
	store := NewForTest()
	pod := runningRequestsTestPod("inference", "registration")
	store.metaPods.Store("inference/registration", pod)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{})
	atomic.StoreInt32(&pod.runningRequests, 3)
	registry := prometheus.NewPedanticRegistry()
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopCollector := func() { stopOnce.Do(func() { close(stop) }) }
	t.Cleanup(stopCollector)
	require.NoError(t, initPodGatewayMetricsCollector(store, registry, stop))
	require.Error(t, initPodGatewayMetricsCollector(store, registry, nil))
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)

	stopCollector()
	require.Eventually(t, func() bool {
		families, err := registry.Gather()
		return err == nil && len(families) == 0
	}, time.Second, time.Millisecond)
	require.NoError(t, initPodGatewayMetricsCollector(NewForTest(), registry, nil))
}

// A drain-rate series must not survive the pod that produced it (#3505).
func TestPodGatewayMetricsCollector_DrainRateDropsOnPodDelete(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("drain-delete", "inference", "test-model", "10.0.0.1")
	store.addPod(original)

	pod, ok := store.metaPods.Load(utils.GeneratePodKey(original.Namespace, original.Name))
	require.True(t, ok)
	seedCompletedRequestsHistory(t, pod, 0, 30*time.Second)
	atomic.StoreInt64(&pod.completedRequests, 30)
	store.updateRealtimeRunningRequestsDrainRate1m(pod)

	handler := runningRequestsMetricsHandler(t, store)
	family := metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	_, ok = gaugeValueForLabels(family, map[string]string{
		"namespace": original.Namespace,
		"pod":       original.Name,
		"model":     "test-model",
	})
	require.True(t, ok, "the drain-rate series must be exported before the pod is deleted")

	store.deletePod(original)
	family = metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	require.Nil(t, family, "a deleted pod must not leave a drain-rate series")
}

// A relabel replaces the pod object, so only the new model's series is exported (#3505).
func TestPodGatewayMetricsCollector_DrainRateRelabelKeepsOnlyNewSeries(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("drain-relabel", "inference", "old-model", "10.0.0.1")
	store.addPod(original)

	pod, ok := store.metaPods.Load(utils.GeneratePodKey(original.Namespace, original.Name))
	require.True(t, ok)
	seedCompletedRequestsHistory(t, pod, 0, 30*time.Second)
	atomic.StoreInt64(&pod.completedRequests, 30)
	store.updateRealtimeRunningRequestsDrainRate1m(pod)

	handler := runningRequestsMetricsHandler(t, store)
	family := metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	_, ok = gaugeValueForLabels(family, map[string]string{
		"namespace": original.Namespace,
		"pod":       original.Name,
		"model":     "old-model",
	})
	require.True(t, ok, "the old model's series must be exported before the relabel")

	updated := original.DeepCopy()
	updated.Labels[constants.ModelLabelName] = "new-model"
	store.updatePod(original, updated)

	pod, ok = store.metaPods.Load(utils.GeneratePodKey(updated.Namespace, updated.Name))
	require.True(t, ok)
	seedCompletedRequestsHistory(t, pod, 0, 30*time.Second)
	atomic.StoreInt64(&pod.completedRequests, 30)
	store.updateRealtimeRunningRequestsDrainRate1m(pod)

	family = metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	_, ok = gaugeValueForLabels(family, map[string]string{
		"namespace": original.Namespace,
		"pod":       original.Name,
		"model":     "old-model",
	})
	require.False(t, ok, "the old model's series must be gone after a relabel")
	_, ok = gaugeValueForLabels(family, map[string]string{
		"namespace": updated.Namespace,
		"pod":       updated.Name,
		"model":     "new-model",
	})
	require.True(t, ok, "the new model's series must be exported")
}

// The collector keeps the same eligibility filter as the running-request gauge (#3505).
func TestPodGatewayMetricsCollector_DrainRateSkipsUnreadyPods(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("drain-unready", "inference", "test-model", "10.0.0.1")
	store.addPod(original)

	updated := original.DeepCopy()
	updated.Status.Conditions[0].Status = v1.ConditionFalse
	store.updatePod(original, updated)

	pod, ok := store.metaPods.Load(utils.GeneratePodKey(updated.Namespace, updated.Name))
	require.True(t, ok)
	seedCompletedRequestsHistory(t, pod, 0, 30*time.Second)
	atomic.StoreInt64(&pod.completedRequests, 30)
	store.updateRealtimeRunningRequestsDrainRate1m(pod)

	handler := runningRequestsMetricsHandler(t, store)
	family := metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	require.Nil(t, family, "an unready pod must not export the drain-rate series")
}

// No computed rate means no series, rather than a zero (#3505).
func TestPodGatewayMetricsCollector_DrainRateNoRecordNoSeries(t *testing.T) {
	store := NewForTest()
	original := requestTrackerTestPod("drain-norecord", "inference", "test-model", "10.0.0.1")
	store.addPod(original)

	handler := runningRequestsMetricsHandler(t, store)
	family := metricFamilyFromHTTP(t, scrapeHandler(t, handler).Body, metrics.RealtimeRunningRequestsDrainRate1m)
	require.Nil(t, family, "a pod without a computed drain rate must not export the series")
}

// The collector exports a pod's estimate, its age and the fraction once the pod has them, with
// the labels of gateway_pod_outstanding_requests. A pod without an estimate, and a deleted pod,
// have no series.
func TestPodOutputRateCollector(t *testing.T) {
	cache := NewForTest()
	cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
	cache.addPod(requestTrackerTestPod("model-1", "inference", "model", "10.0.0.2")) // no estimate yet
	cache.addPod(requestTrackerTestPod("model-2", "inference", "model", "10.0.0.3"))
	cache.metaPods.Store("inference/invalid", &Pod{})

	now := time.Now()
	collector := newPodOutputRateCollector(cache, "coord-a")
	collector.now = func() time.Time { return now }
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)

	record := func(podName, metric string, value float64, age time.Duration) {
		pod, ok := cache.metaPods.Load("inference/" + podName)
		require.True(t, ok)
		require.NoError(t, cache.updatePodRecordAt(pod, "", metric, metrics.PodMetricScope, &metrics.SimpleMetricValue{Value: value}, now.Add(-age)))
	}
	record("model-0", metrics.RealtimeOutputTokensPerRequestSecondEWMA, 46.5, 90*time.Second)
	record("model-0", metrics.RealtimeRequestsWithoutOutputTokensFraction1m, 0.25, 90*time.Second)
	record("model-2", metrics.RealtimeRequestsWithoutOutputTokensFraction1m, 1, time.Second) // only failures so far

	const labels0 = `{gateway_pod="coord-a",model="model",target_namespace="inference",target_pod="model-0"}`
	const labels2 = `{gateway_pod="coord-a",model="model",target_namespace="inference",target_pod="model-2"}`
	expected := `# HELP gateway_pod_output_rate_age_seconds Seconds since gateway_pod_output_tokens_per_request_second was last updated for the pod.
# TYPE gateway_pod_output_rate_age_seconds gauge
gateway_pod_output_rate_age_seconds` + labels0 + ` 90
# HELP gateway_pod_output_tokens_per_request_second Output tokens per second of one request's time on the pod, over requests this gateway routed (EWMA of ~1-minute windows). Not updated while the pod completes too few requests; see gateway_pod_output_rate_age_seconds.
# TYPE gateway_pod_output_tokens_per_request_second gauge
gateway_pod_output_tokens_per_request_second` + labels0 + ` 46.5
# HELP gateway_pod_requests_without_output_tokens_fraction Share of the requests this gateway routed to the pod that finished without output tokens (aborted, failed, or streamed without stream_options.include_usage), in the last ~1-minute window in which any finished. Not a failure rate. They are not part of gateway_pod_output_tokens_per_request_second. Keeps its last value while the pod is idle; see gateway_pod_requests_without_output_tokens_fraction_age_seconds.
# TYPE gateway_pod_requests_without_output_tokens_fraction gauge
gateway_pod_requests_without_output_tokens_fraction` + labels0 + ` 0.25
gateway_pod_requests_without_output_tokens_fraction` + labels2 + ` 1
# HELP gateway_pod_requests_without_output_tokens_fraction_age_seconds Seconds since gateway_pod_requests_without_output_tokens_fraction was last updated for the pod.
# TYPE gateway_pod_requests_without_output_tokens_fraction_age_seconds gauge
gateway_pod_requests_without_output_tokens_fraction_age_seconds` + labels0 + ` 90
gateway_pod_requests_without_output_tokens_fraction_age_seconds` + labels2 + ` 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))

	// A deleted pod leaves no series.
	cache.metaPods.Delete("inference/model-0")
	cache.metaPods.Delete("inference/model-2")
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Empty(t, families)
}

// The collector registers and, once stopped, unregisters.
func TestInitPodOutputRateCollector(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	stop := make(chan struct{})
	require.NoError(t, initPodOutputRateCollector(NewForTest(), registry, stop))
	require.Error(t, initPodOutputRateCollector(NewForTest(), registry, nil), "a second registration is refused")

	// Only a collector with the same descriptors is refused while the first is registered, so
	// this succeeds only once the first one is gone.
	close(stop)
	require.Eventually(t, func() bool {
		return registry.Register(newPodOutputRateCollector(NewForTest(), gatewayPodName)) == nil
	}, time.Second, 10*time.Millisecond)
}

func assertOutstandingMetrics(t *testing.T, registry *prometheus.Registry, samples string) {
	t.Helper()
	if samples == "" {
		families, err := registry.Gather()
		require.NoError(t, err)
		require.Empty(t, families)
		return
	}
	expected := "# HELP gateway_pod_outstanding_requests Requests routed by this gateway to a pod that have not completed.\n" +
		"# TYPE gateway_pod_outstanding_requests gauge\n" + samples
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected), "gateway_pod_outstanding_requests"))
}

func TestPodOutstandingCollector_SkipsInvalidPods(t *testing.T) {
	for _, tt := range []struct {
		name string
		pod  *Pod
	}{
		{name: "nil pod"},
		{name: "nil underlying pod", pod: &Pod{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewForTest()
			cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
			cache.metaPods.Store("inference/invalid", tt.pod)
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))

			assertOutstandingMetrics(t, registry,
				"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} 0\n")
		})
	}
}

func TestPodOutstandingCollector_ModelNameMetadata(t *testing.T) {
	for _, tt := range []struct {
		name       string
		label      string
		annotation string
		want       string
	}{
		{name: "label", label: "base-model", want: "base-model"},
		{name: "annotation", annotation: "org/model", want: "org/model"},
		{name: "label takes precedence", label: "base-model", annotation: "org/model", want: "base-model"},
		{name: "missing metadata", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewForTest()
			// Multiple served models must not duplicate the pod's total count.
			pod := warmModelClaimPod("model-0", "inference", map[string]int{"model-a": 9001, "model-b": 9002})
			pod.Labels[constants.ModelLabelName] = tt.label
			pod.Annotations[constants.ModelLabelName] = tt.annotation
			cache.addPod(pod)
			metaPod, ok := cache.metaPods.Load("inference/model-0")
			require.True(t, ok)
			atomic.StoreInt32(&metaPod.runningRequests, 3)
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))

			assertOutstandingMetrics(t, registry, fmt.Sprintf(
				"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=%q,namespace=\"inference\",pod=\"model-0\"} 3\n", tt.want))
		})
	}
}

func TestPodOutstandingCollector_ModelNameUpdate(t *testing.T) {
	cache := NewForTest()
	pod := requestTrackerTestPod("model-0", "inference", "old-model", "10.0.0.1")
	cache.addPod(pod)
	metaPod, ok := cache.metaPods.Load("inference/model-0")
	require.True(t, ok)
	atomic.StoreInt32(&metaPod.runningRequests, 3)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))
	sample := "gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=%q,namespace=\"inference\",pod=\"model-0\"} 3\n"
	assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, "old-model"))

	updated := pod.DeepCopy()
	delete(updated.Labels, constants.ModelLabelName)
	updated.Annotations = map[string]string{constants.ModelLabelName: "org/new-model"}
	cache.updatePod(pod, updated)
	assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, "org/new-model"))
}

func TestPodOutstandingCollector_InvalidModelName(t *testing.T) {
	for _, source := range []string{"label", "annotation"} {
		t.Run(source, func(t *testing.T) {
			cache := NewForTest()
			cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
			pod := requestTrackerTestPod("invalid-0", "inference", "bad\xffname", "10.0.0.2")
			if source == "annotation" {
				delete(pod.Labels, constants.ModelLabelName)
				pod.Annotations = map[string]string{constants.ModelLabelName: "bad\xffname"}
			}
			cache.addPod(pod)
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))

			// Gather runs Collect in a worker goroutine. Invalid metadata must
			// report a collection error rather than panic and exit the process.
			families, err := registry.Gather()
			require.ErrorContains(t, err, "not valid UTF-8")
			require.Len(t, families, 1)
			require.Len(t, families[0].Metric, 1, "valid pods must still be collected")
			labels := make(map[string]string)
			for _, label := range families[0].Metric[0].Label {
				labels[label.GetName()] = label.GetValue()
			}
			require.Equal(t, "model-0", labels["pod"])

			cache.deletePod(pod)
			assertOutstandingMetrics(t, registry,
				"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} 0\n")
		})
	}
}

func TestPodOutstandingCollector_RequestLifecycle(t *testing.T) {
	for _, completion := range []string{"count", "trace", "nil-context"} {
		t.Run(completion, func(t *testing.T) {
			cache := NewForTest()
			cache.enableTracing = false
			pod := requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1")
			cache.addPod(pod)
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))
			sample := "gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} %d\n"
			assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 0))

			ctx := types.NewRoutingContext(context.Background(), "least-request", "model", "", "req-1", "")
			defer ctx.Delete()
			ctx.SetTargetPod(pod)
			term := cache.AddRequestCount(ctx, "req-1", "model")

			// The log/cache slot may contain a global estimate. The collector must read
			// the local request ledger even without Redis or an engine metrics fetch.
			metaPod, ok := cache.metaPods.Load("inference/model-0")
			require.True(t, ok)
			metaPod.Metrics.Store(metrics.RealtimeNumRequestsRunning, MetricRecord{
				Value:     &metrics.SimpleMetricValue{Value: 99},
				Timestamp: time.Now(),
			})
			cache.gatewaySnapshotCache.Store(map[string][]map[string]string{
				"inference/model-0": {{"gateway_instance_id": "coord-b", "requests_running": "20"}},
			})
			assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 1))

			switch completion {
			case "count":
				cache.DoneRequestCount(ctx, "req-1", "model", term)
			case "trace":
				cache.DoneRequestTrace(ctx, "req-1", "model", 10, 20, term)
			case "nil-context":
				cache.DoneRequestCount(nil, "req-1", "model", term)
			}
			cache.DoneRequestCount(ctx, "req-1", "model", term)
			assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 0))
		})
	}
}

func TestPodOutstandingCollector_PodDeletionAndRecreation(t *testing.T) {
	cache := NewForTest()
	cache.enableTracing = false
	pod := requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1")
	cache.addPod(pod)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))
	sample := "gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} %d\n"
	ctx := types.NewRoutingContext(context.Background(), "least-request", "model", "", "req-1", "")
	defer ctx.Delete()
	ctx.SetTargetPod(pod)
	term := cache.AddRequestCount(ctx, "req-1", "model")
	assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 1))

	cache.deletePod(pod)
	assertOutstandingMetrics(t, registry, "")
	cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.2"))
	cache.DoneRequestCount(ctx, "req-1", "model", term)
	assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 0))

	cache.addPod(requestTrackerTestPod("model-0", "other", "model", "10.0.0.3"))
	assertOutstandingMetrics(t, registry, fmt.Sprintf(sample, 0)+
		"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"other\",pod=\"model-0\"} 0\n")
}

func TestPodOutstandingCollector_GatewayReplicas(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	for _, gateway := range []struct {
		name  string
		count int32
	}{{"coord-a", 3}, {"coord-b", 5}} {
		cache := NewForTest()
		cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
		pod, ok := cache.metaPods.Load("inference/model-0")
		require.True(t, ok)
		atomic.StoreInt32(&pod.runningRequests, gateway.count)
		registry.MustRegister(newPodOutstandingCollector(cache, gateway.name))
	}
	assertOutstandingMetrics(t, registry,
		"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} 3\n"+
			"gateway_pod_outstanding_requests{gateway_pod=\"coord-b\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} 5\n")
}

func TestPodOutstandingCollector_ConcurrentRequestsAndScrapes(t *testing.T) {
	cache := NewForTest()
	cache.enableTracing = false
	pod := requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1")
	cache.addPod(pod)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newPodOutstandingCollector(cache, "coord-a"))
	const workers = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < 100; i++ {
				id := fmt.Sprintf("%d-%d", worker, i)
				ctx := types.NewRoutingContext(context.Background(), "least-request", "model", "", id, "")
				ctx.SetTargetPod(pod)
				term := cache.AddRequestCount(ctx, id, "model")
				cache.DoneRequestCount(ctx, id, "model", term)
				ctx.Delete()
			}
		}(worker)
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 100; j++ {
				families, err := registry.Gather()
				if !assert.NoError(t, err) {
					return
				}
				for _, family := range families {
					for _, metric := range family.Metric {
						assert.GreaterOrEqual(t, metric.GetGauge().GetValue(), float64(0))
						assert.LessOrEqual(t, metric.GetGauge().GetValue(), float64(workers))
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	assertOutstandingMetrics(t, registry,
		"gateway_pod_outstanding_requests{gateway_pod=\"coord-a\",model=\"model\",namespace=\"inference\",pod=\"model-0\"} 0\n")
}

func TestInitPodOutstandingCollector_WrappedRegisterer(t *testing.T) {
	for _, tt := range []struct {
		name    string
		labels  prometheus.Labels
		wantErr bool
	}{
		{
			name:   "non-conflicting label",
			labels: prometheus.Labels{"cluster": "cluster-a"},
		},
		{
			name:    "gateway pod label",
			labels:  prometheus.Labels{"pod": "coord-a"},
			wantErr: true,
		},
		{
			name:    "gateway namespace label",
			labels:  prometheus.Labels{"namespace": "aibrix-system"},
			wantErr: true,
		},
		{
			name:    "gateway namespace and pod labels",
			labels:  prometheus.Labels{"namespace": "aibrix-system", "pod": "coord-a"},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cache := NewForTest()
			cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
			registry := prometheus.NewPedanticRegistry()
			registerer := prometheus.WrapRegistererWith(tt.labels, registry)

			err := initPodOutstandingCollector(cache, registerer, nil)
			if tt.wantErr {
				// Registerer const labels cannot duplicate the collector's inference
				// namespace or pod label; scrape-time honor_labels cannot resolve this.
				require.ErrorContains(t, err, "duplicate label names in constant and variable labels")
				assertOutstandingMetrics(t, registry, "")
				return
			}
			require.NoError(t, err)
			assertOutstandingMetrics(t, registry, fmt.Sprintf(
				"gateway_pod_outstanding_requests{cluster=\"cluster-a\",gateway_pod=%q,model=\"model\",namespace=\"inference\",pod=\"model-0\"} 0\n", gatewayPodName))
		})
	}
}

func TestInitPodOutstandingCollector_RegistrationLifecycle(t *testing.T) {
	cache := NewForTest()
	cache.addPod(requestTrackerTestPod("model-0", "inference", "model", "10.0.0.1"))
	registry := prometheus.NewPedanticRegistry()
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopCollector := func() { stopOnce.Do(func() { close(stop) }) }
	t.Cleanup(stopCollector)
	require.NoError(t, initPodOutstandingCollector(cache, registry, stop))
	require.Error(t, initPodOutstandingCollector(cache, registry, nil), "duplicate registration must be reported")
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)

	stopCollector()
	require.Eventually(t, func() bool {
		families, err := registry.Gather()
		return err == nil && len(families) == 0
	}, time.Second, time.Millisecond)
	// A stopped store must not leave a collector pointing at its old ledger.
	require.NoError(t, initPodOutstandingCollector(NewForTest(), registry, nil))
}

type testQuarantineChecker struct {
	quarantined map[string]bool
}

func (q testQuarantineChecker) IsQuarantined(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	return q.quarantined[pod.Name]
}

func makeReadyReplicasPod(name, model, ip string, ready bool, labels map[string]string) *v1.Pod {
	pod := requestTrackerTestPod(name, "inference", model, ip)
	if !ready {
		pod.Status.Conditions = []v1.PodCondition{
			{Type: v1.PodReady, Status: v1.ConditionFalse},
		}
	}
	for k, v := range labels {
		pod.Labels[k] = v
	}
	return pod
}

func TestReadyReplicasCollector_DerivedServingConfigNodeGPUTypeRolesQuarantineAndLoRA(t *testing.T) {
	store := NewForTest()
	stop := make(chan struct{})
	defer close(stop)

	// Fake K8s client serving GPU product labels on scheduled Nodes.
	kubeClient := fake.NewSimpleClientset(
		&v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "gpu-node-h100",
				Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3"},
			},
		},
		&v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "gpu-node-l4",
				Labels: map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"},
			},
		},
	)
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)
	store.SetPodQuarantineChecker(testQuarantineChecker{
		quarantined: map[string]bool{"llama-q": true},
	})

	// 2 ready + 1 quarantined + 1 NotReady aggregated pods deriving serving_config="tp2-awq"
	// from container args and gpu_type="nvidia-h100-80gb-hbm3" from scheduled Node.
	aggLabels := map[string]string{
		constants.ModelLabelEngine: "vllm",
	}
	makeVLLMPod := func(name, ip string, ready bool, extraLabels map[string]string) *v1.Pod {
		p := makeReadyReplicasPod(name, "llama-8b", ip, ready, aggLabels)
		for k, v := range extraLabels {
			p.Labels[k] = v
		}
		p.Spec.NodeName = "gpu-node-h100"
		p.Spec.Containers = []v1.Container{
			{
				Name:    "vllm",
				Command: []string{"vllm", "serve", "llama-8b"},
				Args:    []string{"-tp", "2", "--quantization", "awq"},
			},
		}
		return p
	}
	store.addPod(makeVLLMPod("llama-0", "10.0.0.1", true, nil))
	store.addPod(makeVLLMPod("llama-1", "10.0.0.2", true, nil))
	store.addPod(makeVLLMPod("llama-q", "10.0.0.3", true, nil))
	store.addPod(makeVLLMPod("llama-nr", "10.0.0.4", false, nil))
	// Multi-node worker (pod-group-index=1) has no HTTP server and must not be counted.
	store.addPod(makeVLLMPod("llama-worker", "10.0.0.5", true, map[string]string{podGroupIndex: "1"}))

	// Disaggregated PD + E+PD pods with no container args -> fallback to storm-service-name.
	for _, tc := range []struct {
		name string
		ip   string
		role string
	}{
		{"ss-p-0", "10.0.1.1", "prefill"},
		{"ss-d-0", "10.0.1.2", "decode"},
		{"ss-e-0", "10.0.1.3", "encode"},
	} {
		p := makeReadyReplicasPod(tc.name, "qwen-pd", tc.ip, true, map[string]string{
			stormServiceNameLabel:      "qwen-ss",
			constants.ModelLabelEngine: "sglang",
			pdRoleIdentifier:           tc.role,
		})
		p.Spec.NodeName = "gpu-node-l4"
		store.addPod(p)
	}

	// Pod named "text-encoder" with container args (no allowlisted flags -> "default")
	// and Pod NodeSelector fallback (unscheduled, no NodeName).
	embedPod := makeReadyReplicasPod("text-encoder-0", "text-encoder", "10.0.2.1", true, map[string]string{
		"app.kubernetes.io/name": "embed-deploy",
	})
	embedPod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-tesla-t4"}
	embedPod.Spec.Containers = []v1.Container{
		{Name: "engine", Command: []string{"vllm", "serve", "text-encoder", "--port", "8000"}},
	}
	store.addPod(embedPod)

	// Pod with no args and Deployment fallback.
	deployFallbackPod := makeReadyReplicasPod("fallback-0", "fallback-m", "10.0.2.2", true, map[string]string{
		"app.kubernetes.io/name": "fallback-deploy",
	})
	store.addPod(deployFallbackPod)

	// NotReady-only pod with no args and no workload label -> "unattributed" / "unknown", gauge = 0.
	store.addPod(makeReadyReplicasPod("down-0", "down-model", "10.0.3.1", false, nil))

	// LoRA ModelAdapter pointing to llama-8b must NOT emit a separate replica series.
	llamaBase := "llama-8b"
	store.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "lora-finance", Namespace: "inference"},
		Spec: modelv1alpha1.ModelAdapterSpec{
			BaseModel: &llamaBase,
		},
		Status: modelv1alpha1.ModelAdapterStatus{
			Instances: []string{"llama-0"},
		},
	})
	base, ok := store.ModelBaseModel("lora-finance")
	require.True(t, ok)
	require.Equal(t, "llama-8b", base)

	// Wait for the async Node GPU prefetches to populate the cache.
	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.Lookup("gpu-node-h100") == "nvidia-h100-80gb-hbm3" &&
			store.nodeGPUTypes.Lookup("gpu-node-l4") == "nvidia-l4"
	}, 2*time.Second, 10*time.Millisecond)

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))

	expected := `# HELP aibrix_gateway_ready_replicas Pre-aggregated count of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode (no per-pod label; use model_replicas for per-pod joins).
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="nvidia-tesla-t4",model="text-encoder",serving_config="default"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="down-model",serving_config="unattributed"} 0
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="unknown",model="fallback-m",serving_config="fallback-deploy"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="nvidia-h100-80gb-hbm3",model="llama-8b",serving_config="tp2-awq"} 2
aibrix_gateway_ready_replicas{deployment_mode="decode",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="encode",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
aibrix_gateway_ready_replicas{deployment_mode="prefill",engine="sglang",gpu_type="nvidia-l4",model="qwen-pd",serving_config="qwen-ss"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))

	require.Equal(t, TelemetryDeploymentModeAggregated, PodRequestDeploymentMode(makeReadyReplicasPod("agg-0", "m", "10.0.0.1", true, nil)))
	require.Equal(t, TelemetryDeploymentModeDisaggregated, PodRequestDeploymentMode(makeReadyReplicasPod("pd-0", "m", "10.0.0.2", true, map[string]string{
		"roleset-name": "qwen-pd",
		"role-name":    "prefill",
	})))
	require.Equal(t, TelemetryDeploymentModeDisaggregated, PodRequestDeploymentMode(makeReadyReplicasPod("epd-0", "m", "10.0.0.3", true, map[string]string{
		"role-name": "encode",
	})))
}

func TestReadyReplicasCollector_ModelClaimRealScrapeAndEngineResolution(t *testing.T) {
	store := newModelClaimMetricsTestStore()
	stop := make(chan struct{})
	defer close(stop)

	kubeClient := fake.NewSimpleClientset(&v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pool-node-0",
			Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100"},
		},
	})
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)

	// 1. Real vLLM /metrics scrape detects engine="vllm" on an unlabeled ModelClaim pod.
	vllmPort := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"claimed-vllm\"} 1\n")
	})
	// 2. Empty /metrics on a watched SGLang ModelClaim preserves Spec.Engine="sglang" and serving_config="tp4".
	emptyPort := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// 3. Real SGLang /metrics on a watched SGLang ModelClaim detects engine="sglang" on first scrape.
	sglangPort := modelClaimMetricsTestPort(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "# TYPE sglang:num_running_reqs gauge\nsglang:num_running_reqs{model_name=\"claimed-sglang-live\"} 2\n")
	})

	vllmModel := "claimed-vllm"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-vllm", Namespace: "default"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &vllmModel,
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"-tp": "2", "--quantization": "fp8"},
			},
		},
	})
	sglangEmptyModel := "claimed-sglang-empty"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-sglang-empty", Namespace: "default"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &sglangEmptyModel,
			Engine:    "sglang",
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"--tp": "4"},
			},
		},
	})
	sglangLiveModel := "claimed-sglang-live"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-sglang-live", Namespace: "default"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &sglangLiveModel,
			Engine:    "sglang",
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"--tp": "8"},
			},
		},
	})

	claimPod := newModelClaimMetricsTestPod("pool-pod-0")
	claimPod.Spec.NodeName = "pool-node-0"
	setMetricsTestBinding(claimPod, "claim-vllm", vllmModel, vllmPort, "active")
	setMetricsTestBinding(claimPod, "claim-sglang-empty", sglangEmptyModel, emptyPort, "active")
	setMetricsTestBinding(claimPod, "claim-sglang-live", sglangLiveModel, sglangPort, "active")
	setMetricsTestBinding(claimPod, "claim-unwatched", "unwatched-empty", emptyPort, "active")
	store.addPod(claimPod)

	metaPod, ok := store.metaPods.Load(utils.GeneratePodKey(claimPod.Namespace, claimPod.Name))
	require.True(t, ok)

	// Before first scrape: watched SGLang claims already resolve engine="sglang" and "tp4"/"tp8";
	// claims without Spec.Engine resolve "unknown".
	require.Equal(t, TelemetryUnknownLabel, store.ResolvedPodEngine(claimPod, vllmModel))
	require.Equal(t, "sglang", store.ResolvedPodEngine(claimPod, sglangEmptyModel))
	require.Equal(t, "tp4", store.ResolvedPodServingConfig(claimPod, sglangEmptyModel, store.ResolvedPodEngine(claimPod, sglangEmptyModel)))
	require.Equal(t, TelemetryUnknownLabel, store.ResolvedPodEngine(claimPod, "unwatched-empty"))

	// Execute real HTTP scrapes through scrapeModelClaimMetrics.
	for _, model := range []string{vllmModel, sglangEmptyModel, sglangLiveModel, "unwatched-empty"} {
		target := metaPod.claimMetrics[model]
		require.NotNil(t, target)
		store.scrapeModelClaimMetrics(metaPod, target)
	}

	// After real scrapes:
	// - vLLM /metrics detected engine="vllm"
	// - empty /metrics on watched SGLang claim kept engine="sglang" and serving_config="tp4" (never corrupted to "vllm"/"default")
	// - SGLang /metrics detected engine="sglang"
	// - empty /metrics on unwatched claim stayed engine="unknown" (consistent with regular unlabeled pods)
	require.Equal(t, "vllm", store.ResolvedPodEngine(claimPod, vllmModel))
	require.Equal(t, "sglang", store.ResolvedPodEngine(claimPod, sglangEmptyModel))
	require.Equal(t, "tp4", store.ResolvedPodServingConfig(claimPod, sglangEmptyModel, store.ResolvedPodEngine(claimPod, sglangEmptyModel)))
	require.Equal(t, "sglang", store.ResolvedPodEngine(claimPod, sglangLiveModel))
	require.Equal(t, TelemetryUnknownLabel, store.ResolvedPodEngine(claimPod, "unwatched-empty"))

	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.Lookup("pool-node-0") == "nvidia-h100"
	}, 2*time.Second, 10*time.Millisecond)

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newReadyReplicasCollector(store))
	expected := `# HELP aibrix_gateway_ready_replicas Pre-aggregated count of ready, non-quarantined HTTP-serving backend replicas per model, serving config, GPU type, engine, and deployment mode (no per-pod label; use model_replicas for per-pod joins).
# TYPE aibrix_gateway_ready_replicas gauge
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="sglang",gpu_type="nvidia-h100",model="claimed-sglang-empty",serving_config="tp4"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="sglang",gpu_type="nvidia-h100",model="claimed-sglang-live",serving_config="tp8"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="unknown",gpu_type="nvidia-h100",model="unwatched-empty",serving_config="unattributed"} 1
aibrix_gateway_ready_replicas{deployment_mode="aggregated",engine="vllm",gpu_type="nvidia-h100",model="claimed-vllm",serving_config="tp2-fp8"} 1
`
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected)))

	// Mixed-engine warm pool pod carrying pod-level model.aibrix.ai/engine=vllm while
	// serving an SGLang ModelClaim binding must resolve engine="sglang" and "tp4"
	// rather than letting the pod-level label mask the per-binding claim engine.
	mixedModel := "mixed-sglang"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-mixed-sglang", Namespace: "default"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &mixedModel,
			Engine:    "sglang",
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"--tp": "4"},
			},
		},
	})
	mixedPod := newModelClaimMetricsTestPod("mixed-pool-pod")
	mixedPod.Labels[constants.ModelLabelEngine] = "vllm"
	setMetricsTestBinding(mixedPod, "claim-mixed-sglang", mixedModel, emptyPort, "active")
	store.addPod(mixedPod)

	mixedMeta, ok := store.metaPods.Load(utils.GeneratePodKey(mixedPod.Namespace, mixedPod.Name))
	require.True(t, ok)
	require.Equal(t, "sglang", store.ResolvedPodEngine(mixedPod, mixedModel))
	require.Equal(t, "tp4", store.ResolvedPodServingConfig(mixedPod, mixedModel, store.ResolvedPodEngine(mixedPod, mixedModel)))
	store.scrapeModelClaimMetrics(mixedMeta, mixedMeta.claimMetrics[mixedModel])
	require.Equal(t, "sglang", store.ResolvedPodEngine(mixedPod, mixedModel))
	require.Equal(t, "tp4", store.ResolvedPodServingConfig(mixedPod, mixedModel, store.ResolvedPodEngine(mixedPod, mixedModel)))
}

func TestNodeGPUTypeResolver_ForbiddenDisablesAndFallsBackToPodSpec(t *testing.T) {
	store := NewForTest()
	stop := make(chan struct{})
	defer close(stop)

	var getCalls atomic.Int32
	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls.Add(1)
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node-1", nil)
	})
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)

	pod := makeReadyReplicasPod("p-forbid", "m1", "10.0.0.9", true, nil)
	pod.Spec.NodeName = "node-1"
	pod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
	store.addPod(pod)

	require.Eventually(t, func() bool {
		return store.nodeGPUTypes.disabled.Load()
	}, 2*time.Second, 10*time.Millisecond)

	// Subsequent lookups do not issue further Node Get calls and fall back to Pod NodeSelector.
	callsAfterDisable := getCalls.Load()
	require.Equal(t, "nvidia-l4", store.ResolvedPodGPUType(pod))
	require.Equal(t, "nvidia-l4", store.ResolvedPodGPUType(pod))
	require.Equal(t, callsAfterDisable, getCalls.Load())
}

func TestNodeGPUTypeResolver_TransientErrorBackoffAndRecovery(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)

	var getCalls atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)

	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls.Add(1)
		if failFirst.Load() {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "node-flaky")
		}
		return true, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-flaky",
				Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H200"},
			},
		}, nil
	})

	resolver := newNodeGPUTypeResolver(kubeClient, stop)
	var clockMu sync.Mutex
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	resolver.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Eventually(t, func() bool {
		resolver.mu.RLock()
		_, cached := resolver.entries["node-flaky"]
		resolver.mu.RUnlock()
		return cached
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), getCalls.Load())

	// Repeated lookups within error backoff do not trigger additional API calls.
	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Equal(t, int32(1), getCalls.Load())

	// Advance clock past error backoff and verify recovery caches the Node label.
	failFirst.Store(false)
	clockMu.Lock()
	now = now.Add(nodeGPUTypeErrorBackoff + time.Second)
	clockMu.Unlock()

	require.Equal(t, "", resolver.Lookup("node-flaky"))
	require.Eventually(t, func() bool {
		return resolver.Lookup("node-flaky") == "nvidia-h200"
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(2), getCalls.Load())
}

func TestReadyReplicasCollector_InitUnregisterAndConcurrentBaseModelRace(t *testing.T) {
	store := NewForTest()
	store.addPod(makeReadyReplicasPod("p-0", "base-m", "10.0.0.1", true, nil))

	registry := prometheus.NewPedanticRegistry()
	stop := make(chan struct{})
	require.NoError(t, initReadyReplicasCollector(store, registry, stop))
	require.Error(t, initReadyReplicasCollector(store, registry, nil))

	baseName := "base-m"
	store.addModelAdapter(&modelv1alpha1.ModelAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "lora-race", Namespace: "inference"},
		Spec:       modelv1alpha1.ModelAdapterSpec{BaseModel: &baseName},
		Status:     modelv1alpha1.ModelAdapterStatus{Instances: []string{"p-0"}},
	})
	// Exercise concurrent Collect() and ModelAdapter BaseModel writes under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, err := registry.Gather()
			require.NoError(t, err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			baseName := "base-m"
			store.mu.Lock()
			store.setModelBaseModelLocked(&modelv1alpha1.ModelAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "lora-race", Namespace: "inference"},
				Spec:       modelv1alpha1.ModelAdapterSpec{BaseModel: &baseName},
			})
			store.mu.Unlock()
		}
	}()
	wg.Wait()

	close(stop)
	require.Eventually(t, func() bool {
		return registry.Register(newReadyReplicasCollector(NewForTest())) == nil
	}, time.Second, 10*time.Millisecond)
}

func TestResolvePodTelemetry_ParityWithIndividualResolvers(t *testing.T) {
	store := NewForTest()

	aggPod := makeReadyReplicasPod("agg-pod", "m-agg", "10.0.0.10", true, map[string]string{
		constants.ModelLabelEngine: "vllm",
	})
	aggPod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
	store.addPod(aggPod)

	pdPod := makeReadyReplicasPod("pd-pod", "m-pd", "10.0.0.11", true, map[string]string{
		constants.ModelLabelEngine: "sglang",
		"role-name":                "decode",
	})
	store.addPod(pdPod)

	claimModel := "claim-sglang"
	store.setModelClaim(&modelv1alpha1.ModelClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "mc-tp4", Namespace: "default"},
		Spec: modelv1alpha1.ModelClaimSpec{
			ModelName: &claimModel,
			Engine:    "sglang",
			EngineConfig: &modelv1alpha1.ModelClaimEngineConfig{
				Args: map[string]string{"--tp": "4"},
			},
		},
	})
	claimPod := newModelClaimMetricsTestPod("claim-bundle-pod")
	claimPod.Labels[constants.ModelLabelEngine] = "vllm"
	setMetricsTestBinding(claimPod, "mc-tp4", claimModel, 8000, "active")
	store.addPod(claimPod)

	// Scrape-confirmed detectedEngineType() path and unwatched ModelClaim path.
	unwatchedModel := "claim-unwatched"
	scrapePod := newModelClaimMetricsTestPod("claim-scrape-pod")
	scrapePod.Labels[constants.ModelLabelEngine] = "vllm"
	setMetricsTestBinding(scrapePod, "mc-tp4", claimModel, 8000, "active")
	setMetricsTestBinding(scrapePod, "mc-unwatched", unwatchedModel, 8001, "active")
	store.addPod(scrapePod)
	scrapeMeta, ok := store.metaPods.Load(utils.GeneratePodKey(scrapePod.Namespace, scrapePod.Name))
	require.True(t, ok)
	scrapeMeta.claimMetrics[claimModel].detectedEngine = "sglang"

	// Node GPU label resolver path.
	stop := make(chan struct{})
	defer close(stop)
	kubeClient := fake.NewSimpleClientset(&v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-node-bundle",
			Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3"},
		},
	})
	store.nodeGPUTypes = newNodeGPUTypeResolver(kubeClient, stop)
	nodePod := makeReadyReplicasPod("node-gpu-pod", "m-node", "10.0.0.13", true, map[string]string{
		constants.ModelLabelEngine: "vllm",
	})
	nodePod.Spec.NodeName = "gpu-node-bundle"
	store.addPod(nodePod)
	require.Eventually(t, func() bool {
		return store.ResolvedPodGPUType(nodePod) == "nvidia-h100-80gb-hbm3"
	}, 2*time.Second, 10*time.Millisecond)

	untrackedPod := makeReadyReplicasPod("untracked-pod", "m-untracked", "10.0.0.12", true, map[string]string{
		constants.ModelLabelEngine: "vllm",
	})

	cases := []struct {
		name  string
		pod   *v1.Pod
		key   string
		model string
	}{
		{name: "aggregated cached", pod: aggPod, key: utils.GeneratePodKey(aggPod.Namespace, aggPod.Name), model: "m-agg"},
		{name: "aggregated empty key", pod: aggPod, key: "", model: "m-agg"},
		{name: "pd disaggregated", pod: pdPod, key: utils.GeneratePodKey(pdPod.Namespace, pdPod.Name), model: "m-pd"},
		{name: "model claim override", pod: claimPod, key: utils.GeneratePodKey(claimPod.Namespace, claimPod.Name), model: claimModel},
		{name: "model claim scrape-confirmed", pod: scrapePod, key: utils.GeneratePodKey(scrapePod.Namespace, scrapePod.Name), model: claimModel},
		{name: "model claim unwatched", pod: scrapePod, key: utils.GeneratePodKey(scrapePod.Namespace, scrapePod.Name), model: unwatchedModel},
		{name: "node gpu resolver", pod: nodePod, key: utils.GeneratePodKey(nodePod.Namespace, nodePod.Name), model: "m-node"},
		{name: "untracked fallback", pod: untrackedPod, key: utils.GeneratePodKey(untrackedPod.Namespace, untrackedPod.Name), model: "m-untracked"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, sc, gpu, mode := store.ResolvePodTelemetry(tc.pod, tc.key, tc.model)
			wantEng := store.ResolvedPodEngine(tc.pod, tc.model)
			wantSC := store.ResolvedPodServingConfig(tc.pod, tc.model, wantEng)
			wantGPU := store.ResolvedPodGPUType(tc.pod)
			wantMode := PodRequestDeploymentMode(tc.pod)
			require.Equal(t, wantEng, eng)
			require.Equal(t, wantSC, sc)
			require.Equal(t, wantGPU, gpu)
			require.Equal(t, wantMode, mode)
		})
	}

	var nilStore *Store
	eng, sc, gpu, mode := nilStore.ResolvePodTelemetry(aggPod, "", "m-agg")
	require.Equal(t, "vllm", eng)
	require.Equal(t, PodServingConfig(aggPod, "vllm"), sc)
	require.Equal(t, "nvidia-l4", gpu)
	require.Equal(t, TelemetryDeploymentModeAggregated, mode)

	eng, sc, gpu, mode = store.ResolvePodTelemetry(nil, "", "m-agg")
	require.Equal(t, TelemetryUnknownLabel, eng)
	require.Equal(t, TelemetryUnattributedServingConfig, sc)
	require.Equal(t, TelemetryUnknownLabel, gpu)
	require.Equal(t, TelemetryDeploymentModeAggregated, mode)

	t.Run("same key different UID ignores replacement metaPod", func(t *testing.T) {
		oldPod := makeReadyReplicasPod("sts-0", "m-sts", "10.0.0.20", true, map[string]string{
			constants.ModelLabelEngine: "vllm",
		})
		oldPod.UID = "uid-old"
		oldPod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-a100-80gb"}
		oldPod.Spec.Containers = []v1.Container{{
			Name: "model",
			Args: []string{"--tensor-parallel-size=2"},
		}}

		newPod := makeReadyReplicasPod("sts-0", "m-sts", "10.0.0.21", true, map[string]string{
			constants.ModelLabelEngine: "sglang",
			"role-name":                "decode",
		})
		newPod.UID = "uid-new"
		newPod.Spec.NodeSelector = map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}
		newPod.Spec.Containers = []v1.Container{{
			Name: "model",
			Args: []string{"--tp=4"},
		}}
		store.addPod(newPod)

		key := utils.GeneratePodKey(oldPod.Namespace, oldPod.Name)
		eng, sc, gpu, mode := store.ResolvePodTelemetry(oldPod, key, "m-sts")
		require.Equal(t, "vllm", eng)
		require.Equal(t, PodServingConfig(oldPod, "vllm"), sc)
		require.Equal(t, "nvidia-a100-80gb", gpu)
		require.Equal(t, TelemetryDeploymentModeAggregated, mode)

		// Individual resolvers must apply the same UID guard (including specGPUType and empty-engine servingConfig).
		require.Equal(t, "vllm", store.ResolvedPodEngine(oldPod, "m-sts"))
		require.Equal(t, PodServingConfig(oldPod, "vllm"), store.ResolvedPodServingConfig(oldPod, "m-sts", "vllm"))
		require.Equal(t, PodServingConfig(oldPod, ""), store.ResolvedPodServingConfig(oldPod, "m-sts", ""))
		require.Equal(t, "nvidia-a100-80gb", store.ResolvedPodGPUType(oldPod))

		// Replacement pod with matching UID resolves its own cached metadata.
		newEng, newSC, newGPU, newMode := store.ResolvePodTelemetry(newPod, key, "m-sts")
		require.Equal(t, "sglang", newEng)
		require.Equal(t, PodServingConfig(newPod, "sglang"), newSC)
		require.Equal(t, "nvidia-l4", newGPU)
		require.Equal(t, TelemetryDeploymentModeDisaggregated, newMode)
	})
}
