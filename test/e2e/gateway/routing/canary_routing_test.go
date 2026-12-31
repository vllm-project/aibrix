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
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

const (
	canaryModelName      = "canary-e2e"
	canaryProdDeployment = "canary-e2e-prod"
	canaryDeployment     = "canary-e2e-canary"
	canaryServiceName    = "canary-e2e"

	canaryProdApp = "canary-e2e-prod"
	canaryApp     = "canary-e2e-canary"
)

const canaryTestdataDir = "testdata/canary"

// TestCanaryRouting covers the canary contract from #3690 against the mock
// engines in the e2e cluster. Every assertion reads the target-pod response
// header the gateway sets after routing, so it checks where the request
// actually landed rather than only the status code.
func TestCanaryRouting(t *testing.T) {
	ctx := context.Background()
	client := framework.InitializeKubernetesClient(t)
	namespace := e2eConfig.Namespace

	applyCanaryFixture(t, ctx, client, namespace)
	t.Cleanup(func() {
		deleteCanaryFixture(t, ctx, client, namespace)
	})

	readyPod := func(app string) string {
		return waitForDeploymentPods(t, ctx, client, namespace, app, 1)[0]
	}
	prodPod := readyPod(canaryProdApp)
	canaryPod := readyPod(canaryApp)
	// The gateway refreshes model pods asynchronously. Wait until it has observed
	// the new fixture, otherwise a fast prod pod can make the first canary
	// request fail with 503 before the canary pod is in the candidate list.
	require.Equal(t, http.StatusOK, waitForCanaryStatus(t, http.StatusOK).StatusCode)

	t.Run("canary request with an explicit strategy lands on a canary pod", func(t *testing.T) {
		resp := doCanaryChat(t, map[string]string{
			"x-aibrix-canary":  "true",
			"routing-strategy": "least-request",
		})
		require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", resp.Body)
		assert.Equal(t, canaryPod, resp.Header.Get("target-pod"))
	})

	t.Run("canary request without a routing strategy falls back to least-request", func(t *testing.T) {
		resp := doCanaryChat(t, map[string]string{"x-aibrix-canary": "true"})
		require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", resp.Body)
		assert.Equal(t, canaryPod, resp.Header.Get("target-pod"),
			"RouterNotSet must fall back to least-request over the canary pods")
	})

	t.Run("production requests can land on both kinds of pod", func(t *testing.T) {
		seen := map[string]struct{}{}
		for i := 0; i < 20; i++ {
			resp := doCanaryChat(t, map[string]string{"routing-strategy": "random"})
			require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", resp.Body)
			seen[resp.Header.Get("target-pod")] = struct{}{}
		}
		assert.Contains(t, seen, prodPod, "production traffic must still reach production pods")
		assert.Contains(t, seen, canaryPod, "production traffic must still reach canary pods")
		t.Logf("production requests reached pods: %v", seen)
	})

	t.Run("a canary header value other than true is rejected", func(t *testing.T) {
		for _, value := range []string{"false", "True"} {
			resp := doCanaryChat(t, map[string]string{"x-aibrix-canary": value})
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "value %q", value)
			assert.Contains(t, string(resp.Body), "invalid_canary_header", "value %q", value)
		}
	})

	t.Run("a canary request with no canary backend is rejected", func(t *testing.T) {
		scaleDeployment(t, ctx, client, namespace, canaryDeployment, 0)
		waitForDeploymentPods(t, ctx, client, namespace, canaryApp, 0)
		t.Cleanup(func() {
			scaleDeployment(t, ctx, client, namespace, canaryDeployment, 1)
			waitForDeploymentPods(t, ctx, client, namespace, canaryApp, 1)
			// The restored pod is routable again only after the gateway refreshes
			// its cache; wait here so the next subtest does not race it.
			waitForCanaryStatus(t, http.StatusOK)
		})

		// The gateway's pod cache is refreshed asynchronously, so poll until the
		// removed canary pod is gone from the candidate list.
		var last canaryHTTPResponse
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			last = doCanaryChat(t, map[string]string{
				"x-aibrix-canary":  "true",
				"routing-strategy": "least-request",
			})
			if last.StatusCode == http.StatusServiceUnavailable {
				break
			}
			time.Sleep(time.Second)
		}
		require.Equal(t, http.StatusServiceUnavailable, last.StatusCode, "body: %s", last.Body)
		assert.Equal(t, "true", last.Header.Get("x-aibrix-error-no-canary-backends"))
		assert.Contains(t, string(last.Body), "no_canary_backends")
	})

	t.Run("a canary session does not overwrite the production pin", func(t *testing.T) {
		sessionKey := fmt.Sprintf("canary-e2e-%d", time.Now().UnixNano())
		canaryPod := readyPod(canaryApp)
		require.Equal(t, http.StatusOK, waitForCanaryStatus(t, http.StatusOK).StatusCode)

		// Production traffic may legitimately land on a canary pod, so exclude
		// canary pods on the pinning request to make the production pin
		// deterministic. The follow-up requests below do not carry the filter.
		prodResp := doCanaryChat(t, map[string]string{
			"routing-strategy":     "session-affinity",
			"x-aibrix-session-key": sessionKey,
			"external-filter":      "!model.aibrix.ai/canary",
		})
		require.Equal(t, http.StatusOK, prodResp.StatusCode, "body: %s", prodResp.Body)
		require.Equal(t, prodPod, prodResp.Header.Get("target-pod"))
		prodSessionID := prodResp.Header.Get("x-session-id")
		require.NotEmpty(t, prodSessionID)

		canaryResp := doCanaryChat(t, map[string]string{
			"x-aibrix-canary":      "true",
			"routing-strategy":     "session-affinity",
			"x-aibrix-session-key": sessionKey,
		})
		require.Equal(t, http.StatusOK, canaryResp.StatusCode, "body: %s", canaryResp.Body)
		assert.Equal(t, canaryPod, canaryResp.Header.Get("target-pod"),
			"a canary request sharing a production session key must still land on a canary pod")

		prodAgain := doCanaryChat(t, map[string]string{
			"routing-strategy":     "session-affinity",
			"x-aibrix-session-key": sessionKey,
		})
		require.Equal(t, http.StatusOK, prodAgain.StatusCode, "body: %s", prodAgain.Body)
		assert.Equal(t, prodPod, prodAgain.Header.Get("target-pod"),
			"the production pin must still point at its original pod")

		// A canary request carrying the production x-session-id must be
		// re-routed to a canary pod and get a rewritten session id.
		rewriteResp := doCanaryChat(t, map[string]string{
			"x-aibrix-canary":  "true",
			"routing-strategy": "session-affinity",
			"x-session-id":     prodSessionID,
		})
		require.Equal(t, http.StatusOK, rewriteResp.StatusCode, "body: %s", rewriteResp.Body)
		assert.Equal(t, canaryPod, rewriteResp.Header.Get("target-pod"))
		assert.NotEqual(t, prodSessionID, rewriteResp.Header.Get("x-session-id"),
			"the production session id must be rewritten to the canary pod")

		prodAfterRewrite := doCanaryChat(t, map[string]string{
			"routing-strategy": "session-affinity",
			"x-session-id":     prodSessionID,
		})
		require.Equal(t, http.StatusOK, prodAfterRewrite.StatusCode, "body: %s", prodAfterRewrite.Body)
		assert.Equal(t, prodPod, prodAfterRewrite.Header.Get("target-pod"),
			"the production session id must still route to the production pod")
	})
}

type canaryHTTPResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// doCanaryChat sends one chat completion for canaryModelName. It uses a fresh
// connection so Envoy load-balances production requests instead of reusing a
// pinned upstream connection.
func doCanaryChat(t *testing.T, headers map[string]string) canaryHTTPResponse {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"canary e2e"}],"max_tokens":8}`, canaryModelName)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gatewayURL+"/v1/chat/completions", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	client := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			MaxIdleConns:      0,
		},
	}
	resp, err := client.Do(req)
	require.NoError(t, err, "canary chat completion failed")
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return canaryHTTPResponse{StatusCode: resp.StatusCode, Header: resp.Header, Body: respBody}
}

// waitForCanaryStatus polls a canary chat request until it returns want, which
// absorbs the gateway's asynchronous pod-cache refresh around fixture changes.
func waitForCanaryStatus(t *testing.T, want int) canaryHTTPResponse {
	t.Helper()
	var last canaryHTTPResponse
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		last = doCanaryChat(t, map[string]string{
			"x-aibrix-canary":  "true",
			"routing-strategy": "least-request",
		})
		if last.StatusCode == want {
			return last
		}
		time.Sleep(time.Second)
	}
	return last
}

func applyCanaryFixture(t *testing.T, ctx context.Context, client *kubernetes.Clientset, namespace string) {
	t.Helper()
	prod := decodeDeployment(t, canaryTestdataDir+"/prod-deployment.yaml")
	canary := decodeDeployment(t, canaryTestdataDir+"/canary-deployment.yaml")
	service := decodeService(t, canaryTestdataDir+"/service.yaml")

	upsertDeployment(t, ctx, client, namespace, prod)
	upsertDeployment(t, ctx, client, namespace, canary)
	upsertService(t, ctx, client, namespace, service)
}

func deleteCanaryFixture(t *testing.T, ctx context.Context, client *kubernetes.Clientset, namespace string) {
	t.Helper()
	grace := int64(0)
	for _, name := range []string{canaryDeployment, canaryProdDeployment} {
		err := client.AppsV1().Deployments(namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Logf("cleanup deployment %s: %v", name, err)
		}
	}
	err := client.CoreV1().Services(namespace).Delete(ctx, canaryServiceName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Logf("cleanup service %s: %v", canaryServiceName, err)
	}
}

func decodeDeployment(t *testing.T, path string) *appsv1.Deployment {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var deployment appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(raw, &deployment))
	return &deployment
}

func decodeService(t *testing.T, path string) *corev1.Service {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var service corev1.Service
	require.NoError(t, yaml.Unmarshal(raw, &service))
	return &service
}

func upsertDeployment(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset,
	namespace string, deployment *appsv1.Deployment,
) {
	t.Helper()
	deployment.Namespace = namespace
	existing, err := client.AppsV1().Deployments(namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = client.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{})
		require.NoError(t, err)
		return
	}
	require.NoError(t, err)
	deployment.ResourceVersion = existing.ResourceVersion
	_, err = client.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func upsertService(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset,
	namespace string, service *corev1.Service,
) {
	t.Helper()
	service.Namespace = namespace
	existing, err := client.CoreV1().Services(namespace).Get(ctx, service.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = client.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{})
		require.NoError(t, err)
		return
	}
	require.NoError(t, err)
	service.ResourceVersion = existing.ResourceVersion
	service.Spec.ClusterIP = existing.Spec.ClusterIP
	_, err = client.CoreV1().Services(namespace).Update(ctx, service, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func scaleDeployment(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset,
	namespace, name string, replicas int32,
) {
	t.Helper()
	// The Deployment controller keeps writing status right after a scale change,
	// so a bare Get+Update can lose the race with a 409 conflict. Retry from a
	// fresh Get; otherwise a failed scale-up in a t.Cleanup leaves the fixture at
	// zero replicas and breaks every later subtest.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		deployment.Spec.Replicas = ptr.To(replicas)
		_, err = client.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	})
	require.NoError(t, err)
}

func waitForDeploymentPods(
	t *testing.T, ctx context.Context, client *kubernetes.Clientset,
	namespace, app string, want int,
) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var last []string
	for time.Now().Before(deadline) {
		pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + app})
		require.NoError(t, err)
		last = last[:0]
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.DeletionTimestamp == nil && podReady(pod) {
				last = append(last, pod.Name)
			}
		}
		if len(last) == want {
			return last
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("timed out waiting for %d ready pods with app=%s, last seen: %v", want, app, last)
	return nil
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
