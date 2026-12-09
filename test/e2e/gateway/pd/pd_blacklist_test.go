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
	"fmt"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/vllm-project/aibrix/pkg/metrics"
	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

// The gateway env the pod blacklist test runs under. The probe sweep runs every few seconds
// so a pod is found dead in about 10 s (3 sweeps) and recovers in about 6 s (2 sweeps); a
// decode pod is blocked after 3 failing responses on a gateway replica; and the exclusion cap
// is off, so the RoleSet-incomplete fallback is not hidden behind the over-cap one.
//
// A pod found dead is blocked for 30 s, not the default hour, and each further 3 dead sweeps
// renew that, so it stays out while it fails. Failing responses count as in a row when no two
// are more than 5 s apart (the default is a minute), so a few seconds of other traffic ends a streak.
//
// Prefill scoring is least_request. The default prefix_cache policy hashes a canonical prompt
// key that, for every request here, starts with `"messages":[{"content":"`. At the e2e block
// size of 4 that shared stem is several blocks, and any such match outranks load, so after a
// prefill pod recovers the gateway would keep the RoleSet that served the earlier requests.
// least_request scores in-flight count only, so where a request goes says which pods are eligible.
var blacklistGatewayEnv = map[string]string{
	"AIBRIX_POD_BLACKLIST_ENABLED":                    "true",
	"AIBRIX_POD_BLACKLIST_PROBE_INTERVAL":             "3s",
	"AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_THRESHOLD":  "3",
	"AIBRIX_POD_BLACKLIST_MAX_EXCLUDED_PERCENT":       "100",
	"AIBRIX_POD_BLACKLIST_PROBE_DEAD_DURATION":        "30s",
	"AIBRIX_POD_BLACKLIST_REQUEST_FAILURE_STREAK_GAP": "5s",
	"AIBRIX_PREFILL_SCORE_POLICY":                     "least_request",
}

const (
	blacklistWaitTimeout = 3 * time.Minute
	// blacklistCheckRequests is how many requests a scenario sends to show where traffic goes.
	blacklistCheckRequests = 10
)

// blacklistRequestBody is a PD chat request. The request id is in the prompt so logs can be
// joined to the request; routing does not use it (see blacklistGatewayEnv).
func blacklistRequestBody(requestID string) []byte {
	return []byte(fmt.Sprintf(`{
	"model":%q,
	"messages":[{"role":"user","content":"%s pod blacklist e2e"}],
	"max_tokens":8,
	"stream":false
}`, modelNameVLLM, requestID))
}

// pdRoleSetPods is the vLLM PD fixture (2x1P1D) by RoleSet: a and b each have one prefill and
// one decode pod.
type pdRoleSetPods struct {
	prefillA, decodeA, prefillB, decodeB string
}

func (p pdRoleSetPods) all() []string {
	return []string{p.prefillA, p.decodeA, p.prefillB, p.decodeB}
}

// TestPDBlacklistVLLM runs the gateway with the pod blacklist on and makes pods of the vLLM PD
// fixture fail, leaving them failing, to check what PD routing does:
//
//   - a prefill pod whose /health fails is found dead by the probe sweep, and requests go to the
//     other RoleSet until it is healthy again;
//   - a decode pod that answers requests with 503 is blocked by the request-failure source, and
//     requests go to the other RoleSet;
//   - with every prefill pod found dead no RoleSet is complete, so the blacklist is ignored and
//     requests are still served (the prefill pods answer requests; only their /health fails).
//
// The mock pods stay Ready in Kubernetes throughout: the fault is on /health and on completion
// requests, not on the readiness route, so only the blacklist keeps traffic off them.
//
// The test restarts the gateway twice, to turn the blacklist on and back off, so its state does
// not outlive the test; the subtests share it and run in order.
func TestPDBlacklistVLLM(t *testing.T) {
	ctx := context.Background()
	k8sClient, _ := initializeClient(ctx, t)
	pods := vllmPDRoleSetPods(t, ctx, k8sClient)
	t.Logf("RoleSet a: prefill %s, decode %s; RoleSet b: prefill %s, decode %s",
		pods.prefillA, pods.decodeA, pods.prefillB, pods.decodeB)

	framework.SetGatewayEnvForTest(t, k8sClient, blacklistGatewayEnv)
	clearFaults := func() {
		for _, pod := range pods.all() {
			if err := framework.ClearMockFault(context.Background(), k8sClient, e2eConfig.Namespace, pod); err != nil {
				t.Errorf("%v", err)
			}
		}
	}
	clearFaults()
	// Registered after the gateway env, so it runs first: the pods are healthy again before
	// the gateway restarts with the blacklist off.
	t.Cleanup(clearFaults)
	waitForPDDisaggregationRouting(t, modelNameVLLM)

	t.Run("a prefill pod found dead by the probe sweep is avoided until it recovers", func(t *testing.T) {
		gateways := currentGatewayPods(t, ctx, k8sClient)
		dead := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistExclusionsTotal, "reason", "probe_dead")
		recovered := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistRecoveriesTotal, "reason", "probe_healthy")

		setFault(t, ctx, k8sClient, pods.prefillA, framework.MockFault{
			HealthStatus: framework.Status(http.StatusServiceUnavailable),
		})
		waitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, metrics.GatewayPodBlacklistExclusionsTotal,
			"reason", "probe_dead", dead, 1, nil)

		for i := 0; i < blacklistCheckRequests; i++ {
			prefill, decode := sendBlacklistPDRequest(t, ctx, "prefill-dead", true)
			require.Equal(t, pods.prefillB, prefill, "request %d: RoleSet a has no live prefill pod", i)
			require.Equal(t, pods.decodeB, decode, "request %d: RoleSet a cannot be paired", i)
		}

		require.NoError(t, framework.ClearMockFault(ctx, k8sClient, e2eConfig.Namespace, pods.prefillA))
		waitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, metrics.GatewayPodBlacklistRecoveriesTotal,
			"reason", "probe_healthy", recovered, 1, nil)
		waitForPrefillPod(t, ctx, pods.prefillA)
	})

	t.Run("a decode pod answering requests with 503 is blocked", func(t *testing.T) {
		gateways := currentGatewayPods(t, ctx, k8sClient)
		blocked := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistExclusionsTotal, "reason", "request_failures")

		setFault(t, ctx, k8sClient, pods.decodeA, framework.MockFault{
			RequestStatus: framework.Status(http.StatusServiceUnavailable),
		})
		// Each replica blocks the pod on its own traffic, so keep sending until all of them have.
		waitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, metrics.GatewayPodBlacklistExclusionsTotal,
			"reason", "request_failures", blocked, 1, func() {
				for i := 0; i < 4; i++ {
					sendBlacklistPDRequest(t, ctx, "decode-503", false)
				}
			})

		for i := 0; i < blacklistCheckRequests; i++ {
			prefill, decode := sendBlacklistPDRequest(t, ctx, "decode-blocked", true)
			require.Equal(t, pods.decodeB, decode, "request %d: the failing decode pod is blocked", i)
			require.Equal(t, pods.prefillB, prefill, "request %d: RoleSet a cannot be paired", i)
		}
		// The block runs out on its own deadline (1 minute); the next subtest does not need it gone.
		require.NoError(t, framework.ClearMockFault(ctx, k8sClient, e2eConfig.Namespace, pods.decodeA))
	})

	t.Run("with no RoleSet complete the blacklist is ignored", func(t *testing.T) {
		gateways := currentGatewayPods(t, ctx, k8sClient)
		dead := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistExclusionsTotal, "reason", "probe_dead")
		fallbacks := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistFallbackTotal, "reason", "roleset_incomplete")

		for _, pod := range []string{pods.prefillA, pods.prefillB} {
			setFault(t, ctx, k8sClient, pod, framework.MockFault{
				HealthStatus: framework.Status(http.StatusServiceUnavailable),
			})
		}
		waitForCounterOnEveryReplica(t, ctx, k8sClient, gateways, metrics.GatewayPodBlacklistExclusionsTotal,
			"reason", "probe_dead", dead, 2, nil)

		// Without the fallback the PD router would have no prefill pod and fail every request.
		for i := 0; i < blacklistCheckRequests; i++ {
			sendBlacklistPDRequest(t, ctx, "no-complete-roleset", true)
		}
		after := gatewayCounters(t, ctx, k8sClient, gateways,
			metrics.GatewayPodBlacklistFallbackTotal, "reason", "roleset_incomplete")
		require.GreaterOrEqual(t, sumCounters(after)-sumCounters(fallbacks), float64(blacklistCheckRequests),
			"every request was routed with the blacklist ignored as roleset_incomplete")
	})
}

// vllmPDRoleSetPods returns the vLLM PD fixture's pods by RoleSet. It needs exactly two
// RoleSets with one prefill and one decode pod each.
func vllmPDRoleSetPods(t *testing.T, ctx context.Context, client kubernetes.Interface) pdRoleSetPods {
	t.Helper()
	byRoleSet := map[string]map[string]string{}
	for _, role := range []string{"prefill", "decode"} {
		list, err := client.CoreV1().Pods(e2eConfig.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "role-name=" + role + ",model.aibrix.ai/name=" + modelNameVLLM,
		})
		require.NoError(t, err)
		for _, pod := range list.Items {
			if pod.DeletionTimestamp != nil {
				continue
			}
			roleSet := pod.Labels["roleset-name"]
			require.NotEmpty(t, roleSet, "pod %s has no roleset-name label", pod.Name)
			if byRoleSet[roleSet] == nil {
				byRoleSet[roleSet] = map[string]string{}
			}
			require.Empty(t, byRoleSet[roleSet][role], "RoleSet %s has more than one %s pod", roleSet, role)
			byRoleSet[roleSet][role] = pod.Name
		}
	}
	require.Len(t, byRoleSet, 2, "the vLLM PD fixture is two RoleSets (2x1P1D)")
	names := make([]string, 0, len(byRoleSet))
	for name, roles := range byRoleSet {
		require.NotEmpty(t, roles["prefill"], "RoleSet %s has no prefill pod", name)
		require.NotEmpty(t, roles["decode"], "RoleSet %s has no decode pod", name)
		names = append(names, name)
	}
	sort.Strings(names)
	a, b := byRoleSet[names[0]], byRoleSet[names[1]]
	return pdRoleSetPods{prefillA: a["prefill"], decodeA: a["decode"], prefillB: b["prefill"], decodeB: b["decode"]}
}

func setFault(t *testing.T, ctx context.Context, client kubernetes.Interface, pod string, fault framework.MockFault) {
	t.Helper()
	require.NoError(t, framework.SetMockFault(ctx, client, e2eConfig.Namespace, pod, fault))
	t.Logf("pod %s now fails: %+v", pod, fault)
}

// sendBlacklistPDRequest sends one PD request and returns the prefill and decode pods it went
// to. With mustSucceed it fails the test on an error; otherwise the error is only logged, for a
// request sent to drive the request-failure source.
func sendBlacklistPDRequest(
	t *testing.T, ctx context.Context, prefix string, mustSucceed bool,
) (prefill, decode string) {
	t.Helper()
	requestID := newRequestID("blacklist-" + prefix)
	result, err := sendPDRequest(ctx, e2eConfig, "pd", requestID, blacklistRequestBody(requestID))
	if err != nil {
		if mustSucceed {
			require.NoError(t, err)
		}
		t.Logf("request %s: %v", result.RequestID, err)
		return "", ""
	}
	prefill, decode = result.Headers.Get("prefill-target-pod"), result.Headers.Get("target-pod")
	require.NotEmpty(t, prefill, "prefill-target-pod header must be set")
	require.NotEmpty(t, decode, "target-pod header must be set")
	return prefill, decode
}

// waitForPrefillPod sends requests until one is prefilled on pod, which shows the gateway
// routes to it again.
func waitForPrefillPod(t *testing.T, ctx context.Context, pod string) {
	t.Helper()
	err := wait.PollUntilContextTimeout(ctx, time.Second, blacklistWaitTimeout, true,
		func(ctx context.Context) (bool, error) {
			prefill, _ := sendBlacklistPDRequest(t, ctx, "recovered", false)
			return prefill == pod, nil
		})
	require.NoError(t, err, "the gateway never routed to prefill pod %s again", pod)
}

// currentGatewayPods is the gateway-plugins pods that are running and not on their way out, as
// after a rollout an old replica can still be terminating.
func currentGatewayPods(t *testing.T, ctx context.Context, client *kubernetes.Clientset) []corev1.Pod {
	t.Helper()
	var current []corev1.Pod
	for _, pod := range listGatewayPluginPods(t, ctx, client) {
		if pod.DeletionTimestamp == nil {
			current = append(current, pod)
		}
	}
	require.NotEmpty(t, current)
	return current
}

// gatewayCounters reads, on each gateway replica, the sum of the counter's series for the vLLM
// PD model whose label has the given value. A series not emitted yet reads as 0.
func gatewayCounters(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset, gateways []corev1.Pod, metric, label, value string,
) map[string]float64 {
	t.Helper()
	counters, err := scrapeGatewayCounters(ctx, client, gateways, metric, label, value)
	require.NoError(t, err)
	return counters
}

func scrapeGatewayCounters(
	ctx context.Context, client *kubernetes.Clientset, gateways []corev1.Pod, metric, label, value string,
) (map[string]float64, error) {
	counters := make(map[string]float64, len(gateways))
	for _, gw := range gateways {
		raw, err := client.CoreV1().Pods(gatewayNamespace).ProxyGet(
			"http", gw.Name, gatewayPluginsMetricsPort, gatewayPluginsMetricsPath, nil,
		).DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("scrape %s: %w", gw.Name, err)
		}
		var parser expfmt.TextParser
		families, err := parser.TextToMetricFamilies(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("parse metrics from %s: %w", gw.Name, err)
		}
		var sum float64
		if family, ok := families[metric]; ok {
			for _, m := range family.GetMetric() {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["model"] == modelNameVLLM && labels[label] == value {
					sum += m.GetCounter().GetValue()
				}
			}
		}
		counters[gw.Name] = sum
	}
	return counters, nil
}

// waitForCounterOnEveryReplica polls until the counter has grown by at least delta from
// baseline on every gateway replica, running tick (when set) before each look.
func waitForCounterOnEveryReplica(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset, gateways []corev1.Pod,
	metric, label, value string, baseline map[string]float64, delta float64, tick func(),
) {
	t.Helper()
	var last map[string]float64
	err := wait.PollUntilContextTimeout(ctx, time.Second, blacklistWaitTimeout, true,
		func(ctx context.Context) (bool, error) {
			if tick != nil {
				tick()
			}
			counters, err := scrapeGatewayCounters(ctx, client, gateways, metric, label, value)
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
		metric, label, value, delta, baseline, last)
}

func sumCounters(counters map[string]float64) float64 {
	var sum float64
	for _, v := range counters {
		sum += v
	}
	return sum
}
