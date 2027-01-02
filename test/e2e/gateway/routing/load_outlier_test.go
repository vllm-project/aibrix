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

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/vllm-project/aibrix/pkg/metrics"
	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

// TestLoadOutlierRouting uses three ready mock pods. Two always have a queue
// depth of 20, so the third enters exclusion at 36 and leaves it below 28.
func TestLoadOutlierRouting(t *testing.T) {
	ctx := context.Background()
	client := framework.InitializeKubernetesClient(t)
	pods := discoverRoutablePods(t)
	require.Len(t, pods, 3)
	target := pods[0]
	t.Cleanup(func() { waitForBlacklistRouting(t, ctx) })
	t.Cleanup(func() {
		for _, pod := range pods {
			for _, key := range []string{"running", "waiting"} {
				err := client.CoreV1().RESTClient().Delete().Namespace(e2eConfig.Namespace).
					Resource("pods").Name(pod).SubResource("proxy").Suffix("set_metrics", key).Do(ctx).Error()
				if err != nil {
					t.Errorf("restore %s on %s: %v", key, pod, err)
				}
			}
		}
	})
	setQueue := func(pod string, running, waiting any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"running": running, "waiting": waiting})
		require.NoError(t, err)
		_, err = client.CoreV1().RESTClient().Post().Namespace(e2eConfig.Namespace).
			Resource("pods").Name(pod).SubResource("proxy").Suffix("set_metrics").
			SetHeader("Content-Type", "application/json").Body(body).Do(ctx).Raw()
		require.NoError(t, err)
	}
	// Pin all three before enabling the sweep so random mock data cannot trip it.
	setQueue(target, 0, 30)
	for _, pod := range pods[1:] {
		setQueue(pod, 20, 0)
	}
	env := maps.Clone(podBlacklistGatewayEnv)
	env["AIBRIX_LOAD_OUTLIER_MIN_GAP"] = "16"
	env["AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS"] = "250"
	env["AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS"] = "8000"
	framework.SetGatewayEnvForTest(t, client, env)
	waitForBlacklistRouting(t, ctx)
	gateways := framework.GatewayPluginPods(t, ctx, client)
	exclusions := blacklistSeries(metrics.GatewayPodBlacklistExclusionsTotal, "load_outlier")
	recoveries := blacklistSeries(metrics.GatewayPodBlacklistRecoveriesTotal, "load_recovered")
	counts := func(series framework.CounterSeries) map[string]float64 {
		return framework.GatewayCounters(t, ctx, client, gateways, series)
	}
	waitForChange := func(series framework.CounterSeries, before map[string]float64) {
		t.Helper()
		framework.WaitForCounterOnEveryReplica(t, ctx, client, gateways, series, before, 1, blacklistWaitTimeout, nil)
	}
	traffic := func(phase string, eligible []string) {
		t.Helper()
		served := requestsServedBy(t, ctx, phase, blacklistCheckRequests)
		t.Logf("%s: %v", phase, served)
		require.Len(t, served, len(eligible))
		for _, pod := range eligible {
			require.Positive(t, served[pod])
		}
	}

	// The earlier waiting=30 is still fresh. Combining it with the new
	// running=30 would falsely exclude the target even though neither
	// complete scrape has more than 30 requests.
	waitForQueueGauge(t, ctx, client, gateways, target, metrics.NumRequestsWaiting, 30)
	before := counts(exclusions)
	setQueue(target, 30, nil)
	waitForQueueGauge(t, ctx, client, gateways, target, metrics.NumRequestsRunning, 30)
	time.Sleep(2 * time.Second) // span a full sweep before the old waiting count expires
	traffic("partial-scrape", pods)
	require.Equal(t, before, counts(exclusions))

	recovered := counts(recoveries)
	setQueue(target, 30, 30)
	waitForChange(exclusions, before)
	traffic("overloaded", pods[1:])
	setQueue(target, 28, 0)
	waitForQueueGauge(t, ctx, client, gateways, target, metrics.NumRequestsRunning, 28)
	time.Sleep(2 * time.Second)
	traffic("held", pods[1:])
	require.Equal(t, recovered, counts(recoveries))
	setQueue(target, 27, 0)
	waitForChange(recoveries, recovered)
	traffic("recovered", pods)

	before = counts(exclusions)
	recovered = counts(recoveries)
	setQueue(target, 30, 30)
	waitForChange(exclusions, before)
	setQueue(target, nil, nil)
	for _, gw := range gateways {
		options := &corev1.PodLogOptions{Container: "gateway-plugin"}
		var log string
		err := wait.PollUntilContextTimeout(ctx, time.Second, blacklistWaitTimeout, true,
			func(ctx context.Context) (bool, error) {
				logs, err := client.CoreV1().Pods(gw.Namespace).GetLogs(gw.Name, options).DoRaw(ctx)
				if err != nil {
					return false, err
				}
				var events []string
				for _, line := range strings.Split(string(logs), "\n") {
					if strings.Contains(line, target) {
						events = append(events, line)
					}
				}
				log = strings.Join(events, "\n")
				return strings.Contains(log, "load exclusion cleared without enough fresh"), nil
			})
		require.NoError(t, err, "waiting for expiry on %s", gw.Name)
		require.Equal(t, 2, strings.Count(log, "blacklisted: running+waiting request count is a statistical outlier"))
		require.Equal(t, 1, strings.Count(log, "pod un-blacklisted: running+waiting request count has converged"))
		require.NotContains(t, log, "pod flagged as a load outlier")
	}
	traffic("expired", pods)
	require.Equal(t, recovered, counts(recoveries), "expiry must not count as a measured recovery")
}

func waitForQueueGauge(
	t *testing.T, ctx context.Context, client kubernetes.Interface, gateways []corev1.Pod,
	target, metric string, usage float64,
) {
	t.Helper()
	for _, gw := range gateways {
		err := wait.PollUntilContextTimeout(ctx, time.Second, blacklistWaitTimeout, true,
			func(ctx context.Context) (bool, error) {
				raw, err := client.CoreV1().Pods(gw.Namespace).ProxyGet("http", gw.Name, "8080", "metrics", nil).DoRaw(ctx)
				if err != nil {
					return false, err
				}
				families, err := metrics.ParseMetricsFromReader(bytes.NewReader(raw))
				if err != nil {
					return false, err
				}
				for _, sample := range families[metric].GetMetric() {
					pod, _ := metrics.GetLabelValueForKey(sample, "pod")
					model, _ := metrics.GetLabelValueForKey(sample, "model")
					if pod == target && model == modelName && sample.GetGauge().GetValue() == usage {
						return true, nil
					}
				}
				return false, nil
			})
		require.NoError(t, err, "waiting for %s to observe %s=%v on %s", gw.Name, metric, usage, target)
	}
}
