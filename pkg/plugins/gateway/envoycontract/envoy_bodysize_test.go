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

package envoycontract

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway"
)

// #3703: with Envoy's bufferLimit equal to the plugin's body limit, a buffered
// body within the ext_proc framing overhead of the limit passed Envoy and then
// failed the plugin's gRPC MaxRecvMsgSize with a 500. With the framing margin,
// a body of exactly bufferLimit must be served, and bufferLimit + 1 must still
// be Envoy's 413.
func TestEnvoyBufferedBodyAtBufferLimit(t *testing.T) {
	runEnvoyBodySizeContract(t, "1.39.6")
}

// The same contract on the previous default Envoy, so the fix is not tied to
// one Envoy version.
func TestEnvoyBufferedBodyAtBufferLimitBaseline(t *testing.T) {
	binary := os.Getenv("AIBRIX_ENVOY_BASELINE_TEST_BINARY")
	if binary == "" {
		t.Skip("set AIBRIX_ENVOY_BASELINE_TEST_BINARY to an Envoy 1.33.2 executable")
	}
	t.Setenv("AIBRIX_ENVOY_TEST_BINARY", binary)
	t.Setenv("AIBRIX_ENVOY_TEST_IMAGE", "")
	runEnvoyBodySizeContract(t, "1.33.2")
}

// envoyChatRequestOfSize builds a chat completion request whose body is exactly n bytes.
func envoyChatRequestOfSize(t *testing.T, endpoint string, n int) *http.Request {
	t.Helper()
	pre := `{"model":"test-model","messages":[{"role":"user","content":"`
	post := `"}],"max_tokens":8,"stream":false}`
	require.Greater(t, n, len(pre)+len(post))
	body := pre + strings.Repeat("a", n-len(pre)-len(post)) + post
	require.Len(t, body, n)
	req, err := http.NewRequest(http.MethodPost, endpoint+gateway.PathChatCompletions, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gateway.HeaderRoutingStrategy, "random")
	return req
}

func runEnvoyBodySizeContract(t *testing.T, version string) {
	image := os.Getenv("AIBRIX_ENVOY_TEST_IMAGE")
	if image == "" && os.Getenv("AIBRIX_ENVOY_TEST_BINARY") == "" {
		t.Skip("set AIBRIX_ENVOY_TEST_IMAGE or AIBRIX_ENVOY_TEST_BINARY to run against real Envoy")
	}
	limit := gateway.DefaultGRPCMaxBodyBytes
	for _, tc := range []struct {
		name     string
		maxRecv  int
		body     int
		status   int
		priority bool // send a priority tier, so the plugin rewrites the body larger
		// overLimit marks a body Envoy 1.33.2 may serve or reject with 413.
		overLimit bool
	}{
		// The fix: plugin receive limit is the body limit plus the framing margin.
		{"at_limit", gateway.GRPCMaxRecvMsgSize(limit), limit, http.StatusOK, false, false},
		// Envoy 1.39.6 rejects a buffered body over the listener's bufferLimit with
		// 413. Envoy 1.33.2 does not enforce it reliably for buffered ext_proc
		// request bodies (the same body got 413 on one run and passed on another),
		// so there it may reach the plugin and, inside the framing margin, be served.
		{"one_over_limit", gateway.GRPCMaxRecvMsgSize(limit), limit + 1, overLimitStatus(version), false, true},
		// The bug, kept as a control: an equal receive limit fails the same body.
		{"at_limit_without_margin", limit, limit, http.StatusInternalServerError, false, false},
		// A body of exactly bufferLimit that the plugin enlarges (the priority
		// tier adds a "priority" field) must not turn into a 500. Envoy 1.39.6
		// checks the mutated body against bufferLimit again and answers 413;
		// Envoy 1.33.2 does not enforce the limit reliably and may serve it.
		{"at_limit_enlarged_by_plugin", gateway.GRPCMaxRecvMsgSize(limit), limit, overLimitStatus(version), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processor := &envoyObservedProcessor{}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "envoy-bodysize-test", Namespace: "default"}, Status: corev1.PodStatus{PodIP: "127.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			store := cache.NewWithPodsForTest([]*corev1.Pod{pod}, "test-model")
			t.Cleanup(store.Close)
			processor.gateway = gateway.NewServerWithOptions(nil, nil, nil, gateway.ServerOptions{Cache: store, DisableRateLimiting: true, PriorityTier: tc.priority})
			t.Cleanup(processor.gateway.Shutdown)
			processor.current.Store(newEnvoyExchange(200, []string{`{"id":"chatcmpl-envoy-bodysize","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`}, "application/json", true))

			upstream := httptest.NewServer(http.HandlerFunc(processor.serveUpstream))
			t.Cleanup(upstream.Close)
			ports := newEnvoyPortSet()
			listener := ports.listen(t)
			server := grpc.NewServer(grpc.MaxRecvMsgSize(tc.maxRecv))
			extProcPb.RegisterExternalProcessorServer(server, processor)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			endpoint := startTestEnvoyWithBufferLimit(t, ports, image, listener.Addr().(*net.TCPAddr).Port,
				upstream.Listener.Addr().(*net.TCPAddr).Port, version, limit)

			client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}
			t.Cleanup(client.CloseIdleConnections)
			req := envoyChatRequestOfSize(t, endpoint, tc.body)
			if tc.priority {
				req.Header.Set(gateway.HeaderPriorityTier, "batch")
			}
			resp, err := client.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)
			t.Logf("envoy=%s receive_limit=%d body=%d status=%d response=%q", version, tc.maxRecv, tc.body, resp.StatusCode, truncate(string(body), 200))
			if tc.overLimit && version == "1.33.2" {
				require.Contains(t, []int{http.StatusOK, http.StatusRequestEntityTooLarge}, resp.StatusCode,
					fmt.Sprintf("response %q", truncate(string(body), 200)))
				return
			}
			require.Equal(t, tc.status, resp.StatusCode, fmt.Sprintf("response %q", truncate(string(body), 200)))
		})
	}
}

// overLimitStatus is the status once a body is over bufferLimit, sent that way
// or grown by the plugin; see the one_over_limit and enlarged cases. On Envoy
// 1.33.2 the test accepts 200 or 413 there, never 500.
func overLimitStatus(version string) int {
	if version == "1.33.2" {
		return http.StatusOK
	}
	return http.StatusRequestEntityTooLarge
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
