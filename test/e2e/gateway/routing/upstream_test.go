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
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	framework "github.com/vllm-project/aibrix/test/e2e/framework"
)

const (
	routingRecorderTimeout = 5 * time.Second
	routingFaultLabel      = "e2e.aibrix.ai/backend-fault"
	routingFaultValue      = "connection"
	routingSentinelHeader  = "x-aibrix-e2e-sentinel"
	routingSentinelValue   = "ordinary-backend"
)

var ordinaryRequestBody = []byte(
	`{"model":"llama2-7b","messages":[{"role":"user",` +
		`"content":"gateway ordinary backend e2e"}],"max_tokens":9,"stream":false}`,
)

type routedGatewayResponse struct {
	status int
	header http.Header
	body   []byte
}

func newRoutingRecorderRequestID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

func postOrdinaryChat(
	t *testing.T,
	ctx context.Context,
	requestID string,
	extraHeaders map[string]string,
) routedGatewayResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		gatewayURL+"/v1/chat/completions",
		bytes.NewReader(ordinaryRequestBody),
	)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("routing-strategy", "least-request")
	req.Header.Set("traceparent", "00-"+requestID+"-0000000000000001-01")
	req.Header.Set(routingSentinelHeader, routingSentinelValue)
	for key, value := range extraHeaders {
		req.Header.Set(key, value)
	}

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() {
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return routedGatewayResponse{status: resp.StatusCode, header: resp.Header, body: body}
}

func ordinaryRecordHeader(headers map[string]string, key string) string {
	for name, value := range headers {
		if strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func TestOrdinaryBackendReceivesGatewayBodyHeadersAndTarget(t *testing.T) {
	ctx := context.Background()
	client, _ := framework.InitializeClient(ctx, t)
	requestID := newRoutingRecorderRequestID()

	response := postOrdinaryChat(t, ctx, requestID, nil)
	require.Equal(t, http.StatusOK, response.status, "body=%s", response.body)
	targetPod := response.header.Get("target-pod")
	require.NotEmpty(t, targetPod)
	require.NotEmpty(t, response.header.Get("target-pod-ip"))

	records, err := framework.WaitForMockRequestCount(
		ctx,
		client,
		e2eConfig.Namespace,
		targetPod,
		requestID,
		1,
		routingRecorderTimeout,
	)
	require.NoError(t, err)
	record := records[0]
	rawBody, err := base64.StdEncoding.DecodeString(record.RawBodyBase64)
	require.NoError(t, err)

	assert.Equal(t, targetPod, record.Pod, "the gateway-selected pod must receive the request")
	assert.Equal(t, ordinaryRequestBody, rawBody, "ordinary inference body must reach the backend byte-for-byte")
	assert.Equal(t, requestID, ordinaryRecordHeader(record.Headers, "x-request-id"))
	assert.Equal(t, "least-request", ordinaryRecordHeader(record.Headers, "routing-strategy"))
	assert.Equal(t, response.header.Get("target-pod-ip"), ordinaryRecordHeader(record.Headers, "target-pod"))
	assert.Equal(t, "true", ordinaryRecordHeader(record.Headers, "x-went-into-req-headers"))
	assert.Equal(t, routingSentinelValue, ordinaryRecordHeader(record.Headers, routingSentinelHeader))
}

func TestOrdinaryBackendErrorStatusIsPropagated(t *testing.T) {
	ctx := context.Background()
	client, _ := framework.InitializeClient(ctx, t)
	requestID := newRoutingRecorderRequestID()

	response := postOrdinaryChat(t, ctx, requestID, map[string]string{
		"x-aibrix-mock-fail": "backend",
	})
	require.Equal(t, http.StatusInternalServerError, response.status, "body=%s", response.body)
	assert.Contains(t, string(response.body), "Internal server error")
	targetPod := response.header.Get("target-pod")
	require.NotEmpty(t, targetPod)

	records, err := framework.WaitForMockRequestCount(
		ctx,
		client,
		e2eConfig.Namespace,
		targetPod,
		requestID,
		1,
		routingRecorderTimeout,
	)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, records[0].StatusCode)
	assert.Equal(t, "failed", records[0].Outcome)
}

func TestOrdinaryBackendConnectionFailureIsPropagated(t *testing.T) {
	ctx := context.Background()
	client, _ := framework.InitializeClient(ctx, t)
	pod := selectOrdinaryBackendPod(t, ctx, client)

	framework.UpdatePodLabels(t, ctx, client, e2eConfig.Namespace, pod.Name, map[string]string{
		routingFaultLabel: routingFaultValue,
	})

	// Confirm the gateway has observed the unique selector before changing the
	// selected backend's port. This separates a connection error from cache lag.
	require.Eventually(t, func() bool {
		response := postOrdinaryChat(t, ctx, newRoutingRecorderRequestID(), map[string]string{
			"external-filter": routingFaultLabel + "=" + routingFaultValue,
		})
		return response.status == http.StatusOK && response.header.Get("target-pod") == pod.Name
	}, 30*time.Second, 100*time.Millisecond, "gateway did not observe the selected ordinary backend")

	framework.UpdatePodLabels(t, ctx, client, e2eConfig.Namespace, pod.Name, map[string]string{
		"model.aibrix.ai/port": "1",
	})
	var requestID string
	require.Eventually(t, func() bool {
		candidateID := newRoutingRecorderRequestID()
		candidate := postOrdinaryChat(t, ctx, candidateID, map[string]string{
			"external-filter": routingFaultLabel + "=" + routingFaultValue,
		})
		if candidate.status != http.StatusServiceUnavailable {
			return false
		}
		requestID = candidateID
		return true
	}, 30*time.Second, 100*time.Millisecond, "gateway did not propagate the ordinary backend connection failure")

	records, err := framework.QueryMockRequests(ctx, client, e2eConfig.Namespace, pod.Name, requestID)
	require.NoError(t, err)
	assert.Empty(t, records, "a refused connection must not reach the backend recorder")
}

func selectOrdinaryBackendPod(t *testing.T, ctx context.Context, client *kubernetes.Clientset) corev1.Pod {
	t.Helper()
	pods, err := client.CoreV1().Pods(e2eConfig.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "model.aibrix.ai/name=" + modelName + ",app=mock-llama2-7b",
	})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items, "no ordinary mock backend found")
	return pods.Items[0]
}

type externalE2EMode struct {
	Mode        string `json:"mode"`
	TargetID    string `json:"targetId,omitempty"`
	DelayMillis int    `json:"delayMillis,omitempty"`
}

func externalAdminURL(t *testing.T) string {
	t.Helper()
	value := os.Getenv("AIBRIX_E2E_EXTERNAL_ROUTER_ADMIN_URL")
	if value == "" {
		t.Skip("AIBRIX_E2E_EXTERNAL_ROUTER_ADMIN_URL is not configured")
	}
	return strings.TrimSuffix(value, "/")
}

func resetExternalFixture(t *testing.T) {
	t.Helper()
	url := externalAdminURL(t) + "/__test/state"
	require.Eventually(t, func() bool {
		request, err := http.NewRequest(http.MethodDelete, url, nil)
		if err != nil {
			return false
		}
		response, err := (&http.Client{Timeout: time.Second}).Do(request)
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusNoContent
	}, 30*time.Second, 200*time.Millisecond, "external router fixture did not become ready")
}

func setExternalFixtureMode(t *testing.T, mode externalE2EMode) {
	t.Helper()
	resetExternalFixture(t)
	t.Cleanup(func() { resetExternalFixture(t) })
	body, err := json.Marshal(mode)
	require.NoError(t, err)
	request, err := http.NewRequest(http.MethodPut, externalAdminURL(t)+"/__test/mode", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusNoContent, response.StatusCode)
}

func getExternalLastRequest(t *testing.T) map[string]any {
	t.Helper()
	return getExternalFixtureDocument(t, "/__test/last-request")
}

func getExternalFixtureDocument(t *testing.T, path string) map[string]any {
	t.Helper()
	response, err := (&http.Client{Timeout: 3 * time.Second}).Get(externalAdminURL(t) + path)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(body, &document))
	return document
}

func logExternalExchange(t *testing.T) map[string]any {
	t.Helper()
	request := getExternalLastRequest(t)
	response := getExternalFixtureDocument(t, "/__test/last-response")
	requestJSON, err := json.MarshalIndent(request, "", "  ")
	require.NoError(t, err)
	responseJSON, err := json.MarshalIndent(response, "", "  ")
	require.NoError(t, err)
	t.Logf("external router request JSON:\n%s", requestJSON)
	t.Logf("external router response JSON:\n%s", responseJSON)
	return request
}

func assertExternalRequestReachedNoBackend(t *testing.T, requestID string) {
	t.Helper()
	ctx := context.Background()
	client, _ := framework.InitializeClient(ctx, t)
	pods, err := client.CoreV1().Pods(e2eConfig.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "model.aibrix.ai/name=" + modelName,
	})
	require.NoError(t, err)
	for _, pod := range pods.Items {
		records, queryErr := framework.QueryMockRequests(ctx, client, e2eConfig.Namespace, pod.Name, requestID)
		require.NoError(t, queryErr)
		require.Empty(t, records, "backend %s unexpectedly received denied external request", pod.Name)
	}
}

func TestExternalRouterSelectedAndMinimalPayload(t *testing.T) {
	setExternalFixtureMode(t, externalE2EMode{Mode: "selected"})
	requestID := newRoutingRecorderRequestID()
	response := postOrdinaryChat(t, context.Background(), requestID, map[string]string{
		"routing-strategy": "external",
		"x-never-forward":  "secret-header",
	})
	require.Equal(t, http.StatusOK, response.status, "body=%s", response.body)
	require.NotEmpty(t, response.header.Get("target-pod"))

	document := logExternalExchange(t)
	encoded, err := json.Marshal(document)
	require.NoError(t, err)
	raw := string(encoded)
	require.Contains(t, raw, "routing.aibrix.ai/v1alpha1")
	require.Contains(t, raw, "ReplicaSelectionRequest")
	require.Contains(t, raw, "runningRequests")
	require.NotContains(t, raw, "gateway ordinary backend e2e")
	require.NotContains(t, raw, "Authorization")
	require.NotContains(t, raw, "secret-header")
	require.NotContains(t, raw, "address")
}

func TestExternalRouterDenied(t *testing.T) {
	setExternalFixtureMode(t, externalE2EMode{Mode: "denied"})
	requestID := newRoutingRecorderRequestID()
	response := postOrdinaryChat(t, context.Background(), requestID, map[string]string{"routing-strategy": "external"})
	logExternalExchange(t)
	require.Equal(t, http.StatusForbidden, response.status, "body=%s", response.body)
	require.Contains(t, string(response.body), "external_policy_denied")
	assertExternalRequestReachedNoBackend(t, requestID)
}

func TestExternalRouterInvalidTarget(t *testing.T) {
	setExternalFixtureMode(t, externalE2EMode{Mode: "invalid-target"})
	requestID := newRoutingRecorderRequestID()
	response := postOrdinaryChat(t, context.Background(), requestID, map[string]string{"routing-strategy": "external"})
	logExternalExchange(t)
	require.Equal(t, http.StatusServiceUnavailable, response.status, "body=%s", response.body)
	require.Contains(t, string(response.body), "external_router_unavailable")
	assertExternalRequestReachedNoBackend(t, requestID)
}

func TestExternalRouterTimeout(t *testing.T) {
	setExternalFixtureMode(t, externalE2EMode{Mode: "selected", DelayMillis: 1000})
	requestID := newRoutingRecorderRequestID()
	start := time.Now()
	response := postOrdinaryChat(t, context.Background(), requestID, map[string]string{"routing-strategy": "external"})
	logExternalExchange(t)
	require.Equal(t, http.StatusServiceUnavailable, response.status, "body=%s", response.body)
	require.Less(t, time.Since(start), 900*time.Millisecond)
	assertExternalRequestReachedNoBackend(t, requestID)
}
