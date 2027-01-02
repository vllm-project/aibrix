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
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/vllm-project/aibrix/pkg/metrics"
	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

// The gateway env the ordinary-model pod blacklist test runs under: the blacklist is on, 3 failing
// responses in a row block a pod on a gateway replica, and the exclusion cap is spelled out, so
// the over-cap scenario does not follow a change of its default.
//
// A block lasts 10 minutes, the longest there is, so the first pod's block from one subtest is
// still in place when a later one checks it: a request-failure block is not renewed by the
// failures a blocked pod answers with, and at the default minute a slow runner could see it run
// out between two subtests.
//
// The load-outlier sweep is turned off, by a minimum gap no pod can reach. The mock reports random
// running and waiting counts for its llama2-7b pods, so left on the sweep would exclude pods the
// test did not fail, and that changes how many of the three are excluded.
var podBlacklistGatewayEnv = map[string]string{
	"AIBRIX_POD_BLACKLIST_ENABLED":                   "true",
	"AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD": "3",
	"AIBRIX_POD_BLACKLIST_MAX_EXCLUDED_PERCENT":      "50",
	"AIBRIX_POD_BLACKLIST_BASE_DURATION":             "10m",
	"AIBRIX_LOAD_OUTLIER_MIN_GAP":                    "100000",
}

const (
	blacklistWaitTimeout = 3 * time.Minute
	// blacklistCheckRequests is how many requests a scenario sends to show where traffic goes.
	// Routing is random, so with 30 a pod that is eligible and never chosen is a 1-in-billions event.
	blacklistCheckRequests = 30
	// blacklistDriveRequests is how many requests go out before each look at a counter, to give a
	// pod's failures the chance to add up to a block.
	blacklistDriveRequests = 6
	// blacklistReadySuccesses is how many requests in a row must succeed after a gateway restart.
	blacklistReadySuccesses = 3
)

// TestPodBlacklistRouting runs the gateway with the pod blacklist on and makes pods of the ordinary
// llama2-7b mock Deployment (three replicas) answer every request with 503, leaving them failing,
// to check what routing does as more of the model's pods are excluded:
//
//   - one pod blocked by the request-failure source: requests go to the other two;
//   - two blocked, which is more than half, over the exclusion cap: the blacklist is ignored and
//     requests go to all three;
//   - all three blocked, so nothing is left: the blacklist is ignored and requests go to all three.
//
// The mock pods stay Ready in Kubernetes throughout: the fault is on completion requests, not on
// the readiness route, so only the blacklist keeps traffic off them.
//
// The probe sweep is not covered here. These pods carry no model.aibrix.ai/engine label, so the
// sweep only checks that something answers on the pod's port, and a /health that fails is not
// found; TestPDBlacklistVLLM covers the sweep on pods that are labelled.
//
// The test restarts the gateway twice, to turn the blacklist on and back off, so its state does
// not outlive the test; the subtests share it and run in order.
func TestPodBlacklistRouting(t *testing.T) {
	ctx := context.Background()
	k8sClient := framework.InitializeKubernetesClient(t)
	pods := discoverRoutablePods(t)
	require.Len(t, pods, 3, "the scenarios need the three llama2-7b mock pods: with two, one excluded pod "+
		"is already half of them, and with four, two excluded are not over the cap")
	t.Logf("llama2-7b pods: %v", pods)

	// Registered before the gateway env, so it runs after the env is restored: the tests that
	// follow in the package send requests without a warmup of their own.
	t.Cleanup(func() { waitForBlacklistRouting(t, ctx) })
	framework.SetGatewayEnvForTest(t, k8sClient, podBlacklistGatewayEnv)
	clearFaults := func() {
		for _, pod := range pods {
			if err := framework.ClearMockFault(context.Background(), k8sClient, e2eConfig.Namespace, pod); err != nil {
				t.Errorf("%v", err)
			}
		}
	}
	clearFaults()
	// Registered after the gateway env, so it runs first: the pods are healthy again before
	// the gateway restarts with the blacklist off.
	t.Cleanup(clearFaults)
	waitForBlacklistRouting(t, ctx)

	t.Run("a pod answering requests with 503 is blocked and avoided", func(t *testing.T) {
		gateways := framework.GatewayPluginPods(t, ctx, k8sClient)
		blocked := framework.GatewayCounters(t, ctx, k8sClient, gateways,
			blacklistSeries(metrics.GatewayPodBlacklistExclusionsTotal, "request_failures"))

		failRequests(t, ctx, k8sClient, pods[0])
		// Each replica blocks the pod on its own traffic, so keep sending until all of them have.
		framework.WaitForCounterOnEveryReplica(t, ctx, k8sClient, gateways,
			blacklistSeries(metrics.GatewayPodBlacklistExclusionsTotal, "request_failures"),
			blocked, 1, blacklistWaitTimeout, driveRequests(ctx))

		// The pod still fails every request it gets, so a request that reaches it fails the test.
		served := requestsServedBy(t, ctx, "avoid", blacklistCheckRequests)
		require.NotContains(t, served, pods[0], "the failing pod is blocked: %v", served)
		require.Len(t, served, 2, "requests go to the two pods left: %v", served)
	})

	t.Run("with two of three pods blocked the blacklist is ignored", func(t *testing.T) {
		gateways := framework.GatewayPluginPods(t, ctx, k8sClient)
		overCap := blacklistSeries(metrics.GatewayPodBlacklistFallbackTotal, "over_cap")
		before := framework.GatewayCounters(t, ctx, k8sClient, gateways, overCap)

		// The first pod is still failing and blocked. Failing a second makes two of three, so every
		// replica starts routing across all three; wait for that, which also shows the first block
		// has not run out.
		failRequests(t, ctx, k8sClient, pods[1])
		framework.WaitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, overCap,
			before, 1, blacklistWaitTimeout, driveRequests(ctx))

		// Heal both, so the requests that now reach them succeed. The blocks stay until they run out.
		healPods(t, ctx, k8sClient, pods[0], pods[1])
		before = framework.GatewayCounters(t, ctx, k8sClient, gateways, overCap)
		served := requestsServedBy(t, ctx, "over-cap", blacklistCheckRequests)
		require.Len(t, served, 3, "the blacklist is ignored, so every pod is routed to, the blocked ones too: %v", served)
		after := framework.GatewayCounters(t, ctx, k8sClient, gateways, overCap)
		require.GreaterOrEqual(t, framework.SumCounters(after)-framework.SumCounters(before),
			float64(blacklistCheckRequests), "every request was routed with the blacklist ignored as over_cap")
	})

	t.Run("with every pod blocked the blacklist is ignored", func(t *testing.T) {
		gateways := framework.GatewayPluginPods(t, ctx, k8sClient)
		allExcluded := blacklistSeries(metrics.GatewayPodBlacklistFallbackTotal, "all_excluded")
		before := framework.GatewayCounters(t, ctx, k8sClient, gateways, allExcluded)

		// Fail all three, the first two again: they are still blocked, and the failures the
		// blocked pods answer with leave those blocks as they are.
		failRequests(t, ctx, k8sClient, pods...)
		framework.WaitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, allExcluded,
			before, 1, blacklistWaitTimeout, driveRequests(ctx))

		healPods(t, ctx, k8sClient, pods...)
		before = framework.GatewayCounters(t, ctx, k8sClient, gateways, allExcluded)
		// Without the fallback the gateway would have no pod to route to and fail every request.
		served := requestsServedBy(t, ctx, "all-excluded", blacklistCheckRequests)
		require.Len(t, served, 3, "the blacklist is ignored, so every pod is routed to: %v", served)
		after := framework.GatewayCounters(t, ctx, k8sClient, gateways, allExcluded)
		require.GreaterOrEqual(t, framework.SumCounters(after)-framework.SumCounters(before),
			float64(blacklistCheckRequests), "every request was routed with the blacklist ignored as all_excluded")
	})
}

// TestKVCacheBlacklistRouting changes only the KV gauge on healthy mock pods.
// Each gateway sweeps independently, so check transitions on every replica as
// well as the target pods returned by chat completions through Envoy.
func TestKVCacheBlacklistRouting(t *testing.T) {
	ctx := context.Background()
	client := framework.InitializeKubernetesClient(t)
	pods := discoverRoutablePods(t)
	require.Len(t, pods, 3, "one exclusion must leave two routable pods under the exclusion cap")
	target := pods[0]

	const freshness = 6 * time.Second
	env := maps.Clone(podBlacklistGatewayEnv)
	env["AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS"] = "250"
	env["AIBRIX_ROUTING_METRIC_STALE_THRESHOLD_MS"] = strconv.FormatInt(freshness.Milliseconds(), 10)
	t.Cleanup(func() { waitForBlacklistRouting(t, ctx) })
	framework.SetGatewayEnvForTest(t, client, env)
	t.Cleanup(func() {
		// Restore the mock Deployment's pinned value before the gateway rolls back.
		for _, pod := range pods {
			if err := setMockKVUsage(ctx, client, pod, ptr.To(0.50)); err != nil {
				t.Errorf("restore KV usage on %s: %v", pod, err)
			}
		}
	})
	waitForBlacklistRouting(t, ctx)
	gateways := framework.GatewayPluginPods(t, ctx, client)
	pressure := blacklistSeries(metrics.GatewayPodBlacklistExclusionsTotal, "kv_pressure")
	recovered := blacklistSeries(metrics.GatewayPodBlacklistRecoveriesTotal, "kv_recovered")
	ignored := blacklistSeries(metrics.GatewayPodBlacklistFallbackTotal, "kv_ignored")
	counts := func(series framework.CounterSeries) map[string]float64 {
		t.Helper()
		return framework.GatewayCounters(t, ctx, client, gateways, series)
	}
	checkTraffic := func(phase string, eligible []string) {
		t.Helper()
		served := requestsServedBy(t, ctx, phase, blacklistCheckRequests)
		t.Logf("%s: %v", phase, served)
		require.Len(t, served, len(eligible))
		for _, pod := range eligible {
			require.Positive(t, served[pod], "expected traffic to %s during %s", pod, phase)
		}
	}
	exclude := func(hot ...string) {
		t.Helper()
		before := counts(pressure)
		for _, pod := range hot {
			require.NoError(t, setMockKVUsage(ctx, client, pod, ptr.To(0.95)))
		}
		framework.WaitForCounterOnEveryReplica(t, ctx, client, gateways, pressure,
			before, float64(len(hot)), blacklistWaitTimeout, nil)
	}

	before := counts(pressure)
	require.NoError(t, setMockKVUsage(ctx, client, target, ptr.To(0.90)))
	waitForKVSample(t, ctx, client, gateways, target, 0.90)
	checkTraffic("eligible-90", pods)
	require.Equal(t, before, counts(pressure))

	before = counts(recovered)
	exclude(target)
	checkTraffic("excluded-95", pods[1:])
	require.NoError(t, setMockKVUsage(ctx, client, target, ptr.To(0.85)))
	waitForKVSample(t, ctx, client, gateways, target, 0.85)
	// Outlive the last 95% sample. Only fresh 85% samples can keep the block.
	time.Sleep(freshness)
	checkTraffic("held-85", pods[1:])
	require.Equal(t, before, counts(recovered))

	require.NoError(t, setMockKVUsage(ctx, client, target, ptr.To(0.80)))
	framework.WaitForCounterOnEveryReplica(t, ctx, client, gateways, recovered,
		before, 1, blacklistWaitTimeout, nil)
	checkTraffic("recovered-80", pods)

	exclude(target)
	before = counts(recovered)
	fallback := counts(ignored)
	require.NoError(t, setMockKVUsage(ctx, client, target, nil))
	// Missing samples must neither clear the block immediately nor renew it.
	// Allow for scrape and sweep timing on either side of the last sample.
	missingSince := time.Now()
	err := wait.PollUntilContextTimeout(ctx, 150*time.Millisecond, 2*freshness, true,
		func(ctx context.Context) (bool, error) {
			pod, err := sendOrdinaryRequest(ctx, "waiting-for-expiry")
			return pod == target, err
		})
	require.NoError(t, err, "expected traffic to return to %s after KV samples stopped", target)
	require.GreaterOrEqual(t, time.Since(missingSince), freshness/2, "missing KV sample cleared the block early")
	checkTraffic("expired", pods)
	require.Equal(t, before, counts(recovered))
	require.Equal(t, fallback, counts(ignored))

	exclude(pods...)
	before = counts(ignored)
	checkTraffic("all-hot", pods)
	fallbacks := framework.SumCounters(counts(ignored)) - framework.SumCounters(before)
	t.Logf("all-hot: %.0f requests routed with kv_ignored", fallbacks)
	require.GreaterOrEqual(t, fallbacks, float64(blacklistCheckRequests),
		"every request must ignore KV exclusions when all pods are hot")
}

// At the boundary and in the hysteresis band there is no counter change
// to wait for. Verify the gateways actually collected the new value.
func waitForKVSample(
	t *testing.T, ctx context.Context, client kubernetes.Interface, gateways []corev1.Pod, target string, usage float64,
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
				for _, sample := range families[metrics.KVCacheUsagePerc].GetMetric() {
					pod, _ := metrics.GetLabelValueForKey(sample, "pod")
					model, _ := metrics.GetLabelValueForKey(sample, "model")
					if pod == target && model == modelName && sample.GetGauge().GetValue() == usage {
						return true, nil
					}
				}
				return false, nil
			})
		require.NoError(t, err, "waiting for %s to observe KV usage %v on %s", gw.Name, usage, target)
	}
}

// A nil usage omits just the KV sample from the mock's next scrapes.
func setMockKVUsage(ctx context.Context, client kubernetes.Interface, pod string, usage *float64) error {
	body, err := json.Marshal(map[string]*float64{metrics.KVCacheUsagePerc: usage})
	if err != nil {
		return err
	}
	_, err = client.CoreV1().RESTClient().Post().Namespace(e2eConfig.Namespace).
		Resource("pods").Name(pod).SubResource("proxy").Suffix("set_metrics").
		SetHeader("Content-Type", "application/json").Body(body).Do(ctx).Raw()
	return err
}

// blacklistSeries is the series of a pod blacklist counter for the model, by its reason label.
func blacklistSeries(metric, reason string) framework.CounterSeries {
	return framework.CounterSeries{Metric: metric, Model: modelName, Label: "reason", Value: reason}
}

// failRequests makes each pod answer every request with 503, and leaves it failing.
func failRequests(t *testing.T, ctx context.Context, client kubernetes.Interface, pods ...string) {
	t.Helper()
	for _, pod := range pods {
		fault := framework.MockFault{RequestStatus: framework.Status(http.StatusServiceUnavailable)}
		require.NoError(t, framework.SetMockFault(ctx, client, e2eConfig.Namespace, pod, fault))
		t.Logf("pod %s now answers every request with 503", pod)
	}
}

// healPods makes each pod answer requests normally again. A block the gateway put on it stays
// until its deadline.
func healPods(t *testing.T, ctx context.Context, client kubernetes.Interface, pods ...string) {
	t.Helper()
	for _, pod := range pods {
		require.NoError(t, framework.ClearMockFault(ctx, client, e2eConfig.Namespace, pod))
		t.Logf("pod %s answers requests normally again", pod)
	}
}

// driveRequests sends a few requests, for a poll to run before each look at a counter. The failing
// pods answer some with 503; only what the gateway makes of that matters here, so the errors are
// not looked at.
func driveRequests(ctx context.Context) func() {
	return func() {
		for i := 0; i < blacklistDriveRequests; i++ {
			_, _ = sendOrdinaryRequest(ctx, "drive")
		}
	}
}

// requestsServedBy sends n requests that must all succeed and counts them by the pod that
// served them.
func requestsServedBy(t *testing.T, ctx context.Context, prefix string, n int) map[string]int {
	t.Helper()
	served := map[string]int{}
	for i := 0; i < n; i++ {
		pod, err := sendOrdinaryRequest(ctx, prefix)
		require.NoError(t, err, "request %d of %d", i+1, n)
		served[pod]++
	}
	return served
}

// sendOrdinaryRequest sends one chat completion for the model through the gateway, routed at
// random, and returns the pod it went to. framework.SendPDRequest is the framework's plain request
// sender; nothing about it is specific to PD.
func sendOrdinaryRequest(ctx context.Context, prefix string) (string, error) {
	requestID := framework.NewRequestID("blacklist-" + prefix)
	body := []byte(fmt.Sprintf(`{
	"model":%q,
	"messages":[{"role":"user","content":"%s pod blacklist e2e"}],
	"max_tokens":8,
	"stream":false
}`, modelName, requestID))
	result, err := framework.SendPDRequest(ctx, e2eConfig, "random", requestID, body)
	if err != nil {
		return "", fmt.Errorf("request %s: %w", requestID, err)
	}
	pod := result.Headers.Get("target-pod")
	if pod == "" {
		return "", fmt.Errorf("request %s: no target-pod header in the response", requestID)
	}
	return pod, nil
}

// waitForBlacklistRouting waits until the gateway, just restarted, routes requests for the model.
// The e2e gateway has more than one replica and each has its own pod cache, so it takes several
// successes in a row to be sure of all of them.
func waitForBlacklistRouting(t *testing.T, ctx context.Context) {
	t.Helper()
	consecutive := 0
	err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true,
		func(ctx context.Context) (bool, error) {
			if _, err := sendOrdinaryRequest(ctx, "ready"); err != nil {
				t.Logf("waiting for routing for model %s: %v", modelName, err)
				consecutive = 0
				return false, nil
			}
			consecutive++
			return consecutive >= blacklistReadySuccesses, nil
		})
	require.NoError(t, err, "the gateway did not route requests for model %s", modelName)
}
