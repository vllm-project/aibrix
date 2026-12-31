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

package e2eframework

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	gatewayPluginsLabelSelector = "app=gateway-plugins"
	gatewayPluginsMetricsPort   = "8080"
	gatewayPluginsMetricsPath   = "metrics"
)

// CounterSeries names the series of a gateway counter to read: the metric, the model it is
// reported for, and the value of one of its labels. Series that differ only in other labels are
// added together.
type CounterSeries struct {
	Metric string
	Model  string
	Label  string
	Value  string
}

// GatewayPluginPods returns the gateway-plugins pods that are running and not on their way out,
// as after a rollout an old replica can still be terminating. The e2e deployment runs more than
// one replica and each keeps its own state (a pod blacklist, say), so a check on that state has
// to look at all of them.
func GatewayPluginPods(t *testing.T, ctx context.Context, client kubernetes.Interface) []corev1.Pod {
	t.Helper()
	pods, err := client.CoreV1().Pods(LoadConfig().GatewayNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: gatewayPluginsLabelSelector,
	})
	require.NoError(t, err)
	current := make([]corev1.Pod, 0, len(pods.Items))
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
			current = append(current, pod)
		}
	}
	require.NotEmpty(t, current, "no running gateway-plugins pods found in namespace %s", LoadConfig().GatewayNamespace)
	return current
}

// GatewayCounters reads series on each gateway replica, by replica name. A series not emitted
// yet reads as 0.
func GatewayCounters(
	t *testing.T, ctx context.Context, client kubernetes.Interface, gateways []corev1.Pod, series CounterSeries,
) map[string]float64 {
	t.Helper()
	counters, err := ScrapeGatewayCounters(ctx, client, gateways, series)
	require.NoError(t, err)
	return counters
}

// ScrapeGatewayCounters is GatewayCounters that returns the error, for polling.
func ScrapeGatewayCounters(
	ctx context.Context, client kubernetes.Interface, gateways []corev1.Pod, series CounterSeries,
) (map[string]float64, error) {
	counters := make(map[string]float64, len(gateways))
	for _, gw := range gateways {
		raw, err := client.CoreV1().Pods(LoadConfig().GatewayNamespace).ProxyGet(
			"http", gw.Name, gatewayPluginsMetricsPort, gatewayPluginsMetricsPath, nil,
		).DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("scrape %s: %w", gw.Name, err)
		}
		sum, err := counterSum(raw, series)
		if err != nil {
			return nil, fmt.Errorf("parse metrics from %s: %w", gw.Name, err)
		}
		counters[gw.Name] = sum
	}
	return counters, nil
}

// counterSum adds up the series of the Prometheus text exposition raw.
func counterSum(raw []byte, series CounterSeries) (float64, error) {
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	family, ok := families[series.Metric]
	if !ok {
		return 0, nil
	}
	var sum float64
	for _, m := range family.GetMetric() {
		labels := map[string]string{}
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["model"] == series.Model && labels[series.Label] == series.Value {
			sum += m.GetCounter().GetValue()
		}
	}
	return sum, nil
}

// WaitForCounterOnEveryReplica polls until series has grown by at least delta from baseline on
// every gateway replica, running tick (when set) before each look, and fails the test after
// timeout.
func WaitForCounterOnEveryReplica(
	t *testing.T, ctx context.Context, client kubernetes.Interface, gateways []corev1.Pod, series CounterSeries,
	baseline map[string]float64, delta float64, timeout time.Duration, tick func(),
) {
	t.Helper()
	var last map[string]float64
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			if tick != nil {
				tick()
			}
			counters, err := ScrapeGatewayCounters(ctx, client, gateways, series)
			if err != nil {
				t.Logf("%v", err)
				return false, nil
			}
			last = counters
			for _, gw := range gateways {
				if counters[gw.Name]-baseline[gw.Name] < delta {
					return false, nil
				}
			}
			return true, nil
		})
	require.NoError(t, err, "%s{%s=%q} did not grow by %v on every gateway replica: baseline %v, last %v",
		series.Metric, series.Label, series.Value, delta, baseline, last)
}

// SumCounters adds the per-replica values GatewayCounters returns.
func SumCounters(counters map[string]float64) float64 {
	var sum float64
	for _, v := range counters {
		sum += v
	}
	return sum
}
