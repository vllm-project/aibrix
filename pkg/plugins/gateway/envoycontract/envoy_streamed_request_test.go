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
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// streamedRequestConfig switches the generated bootstrap to the streamed
// request exchange, with the 4 MiB buffer limit AIBrix deploys.
func streamedRequestConfig(config string) string {
	config = strings.Replace(config, "request_body_mode: BUFFERED", "request_body_mode: STREAMED", 1)
	config = strings.Replace(config, "              processing_mode:\n",
		"              send_body_without_waiting_for_header_response: true\n              processing_mode:\n", 1)
	return bufferLimitConfig(config)
}

func bufferLimitConfig(config string) string {
	return strings.Replace(config, "  - name: http\n", "  - name: http\n    per_connection_buffer_limit_bytes: 4194304\n", 1)
}

type streamedRequestEnv struct {
	endpoint string
	client   *http.Client
	active   atomic.Int64
	upstream atomic.Pointer[http.Request]
	body     atomic.Pointer[[]byte]
	reply    atomic.Pointer[string] // overrides the upstream's successful reply
}

func newStreamedRequestEnv(t *testing.T, editConfig func(string) string) *streamedRequestEnv {
	t.Helper()
	image := os.Getenv("AIBRIX_ENVOY_TEST_IMAGE")
	if image == "" && os.Getenv("AIBRIX_ENVOY_TEST_BINARY") == "" {
		t.Skip("set AIBRIX_ENVOY_TEST_IMAGE or AIBRIX_ENVOY_TEST_BINARY to run against real Envoy")
	}
	env := &streamedRequestEnv{client: &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}}}
	t.Cleanup(env.client.CloseIdleConnections)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		env.upstream.Store(r)
		env.body.Store(&body)
		w.Header().Set("Content-Type", "application/json")
		if reply := env.reply.Load(); reply != nil {
			w.Header().Set("Content-Length", strconv.Itoa(len(*reply)))
			_, _ = io.WriteString(w, *reply)
			return
		}
		_, _ = io.WriteString(w, `{"id":"x","model":"test-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "envoy-streamed", Namespace: "default"},
		Status: corev1.PodStatus{PodIP: "127.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	server := gateway.NewServerWithOptions(nil, nil, nil, gateway.ServerOptions{
		Cache: cache.NewWithPodsForTest([]*corev1.Pod{pod}, "test-model"), DisableRateLimiting: true, PriorityTier: true,
		InFlightObserver: func(delta int) { env.active.Add(int64(delta)) },
	})
	t.Cleanup(server.Shutdown)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// One chunk can hold everything Envoy may buffer. Without headroom for the
	// framing, gRPC fails the stream (500) before the gateway can answer 413.
	grpcServer := grpc.NewServer(grpc.MaxRecvMsgSize(gateway.DefaultGRPCMaxMessageSizeBytes))
	extProcPb.RegisterExternalProcessorServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	env.endpoint = startTestEnvoyWithConfig(t, newEnvoyPortSet(), image, listener.Addr().(*net.TCPAddr).Port,
		upstream.Listener.Addr().(*net.TCPAddr).Port, "", editConfig)
	return env
}

func sizedChatBody(model string, size int) []byte {
	prefix := fmt.Sprintf(`{"model":%q,"max_tokens":8,"messages":[{"role":"user","content":"`, model)
	const suffix = `"}]}`
	var b bytes.Buffer
	b.WriteString(prefix)
	// Position-dependent filler: lost, repeated or reordered chunks change it.
	for i := 0; b.Len() < size-len(suffix); i++ {
		fmt.Fprintf(&b, "%d ", i)
	}
	b.Truncate(size - len(suffix))
	b.WriteString(suffix)
	return b.Bytes()
}

// do posts body and returns the status and response body. A chunked request
// announces no Content-Length.
func (env *streamedRequestEnv) do(t *testing.T, body []byte, chunked bool, headers ...string) (int, string) {
	t.Helper()
	var reader io.Reader = bytes.NewReader(body)
	if chunked {
		reader = io.MultiReader(reader)
	}
	req, err := http.NewRequest(http.MethodPost, env.endpoint+gateway.PathChatCompletions, reader)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gateway.HeaderRoutingStrategy, "random")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := env.client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(got)
}

func (env *streamedRequestEnv) requireDrained(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return env.active.Load() == 0 }, 5*time.Second, 10*time.Millisecond, "every ext_proc stream must end")
}

// The streamed exchange has to be indistinguishable from the buffered one for
// the client and the backend, so both run the same cases.
func TestEnvoyStreamedRequestBody(t *testing.T) {
	for _, mode := range []struct {
		name string
		edit func(string) string
	}{{"buffered", bufferLimitConfig}, {"streamed", streamedRequestConfig}} {
		t.Run(mode.name, func(t *testing.T) {
			env := newStreamedRequestEnv(t, mode.edit)
			for _, size := range []int{200, 64 << 10, 300 << 10, 1 << 20, 4<<20 - 64<<10, 4 << 20} {
				for _, chunked := range []bool{false, true} {
					t.Run(fmt.Sprintf("size_%d_chunked_%t", size, chunked), func(t *testing.T) {
						body := sizedChatBody("test-model", size)
						code, got := env.do(t, body, chunked)
						require.Equal(t, http.StatusOK, code, got)
						require.True(t, bytes.Equal(body, *env.body.Load()), "upstream must receive the body unchanged")
						up := env.upstream.Load()
						assert.NotEmpty(t, up.Header.Get(gateway.HeaderTargetPod), "routing mutations must reach the upstream request")
						t.Logf("upstream content_length=%d transfer_encoding=%v", up.ContentLength, up.TransferEncoding)
					})
				}
			}
			t.Run("rewritten_body", func(t *testing.T) {
				code, got := env.do(t, sizedChatBody("test-model", 300<<10), false, gateway.HeaderPriorityTier, "batch")
				require.Equal(t, http.StatusOK, code, got)
				up := string(*env.body.Load())
				assert.Contains(t, up, `"priority":100`)
				assert.Equal(t, 1, strings.Count(up, `"messages"`), "the original chunks must not follow the rewritten body")
			})
			t.Run("unknown_model", func(t *testing.T) {
				code, got := env.do(t, sizedChatBody("missing", 300<<10), false)
				assert.GreaterOrEqual(t, code, 400)
				assert.Less(t, code, 500, got)
			})
			// Engines can report a failure in the body of a 200. The client must get
			// a complete error response, not a truncated 200.
			t.Run("error_in_a_200", func(t *testing.T) {
				defer env.reply.Store(nil)
				for reply, want := range map[string]int{
					`{"error":{"message":"engine failed","type":"server_error","code":503}}`: http.StatusServiceUnavailable,
					`{"id":"x","choices":[]}`: http.StatusInternalServerError,
					`not json`:                http.StatusInternalServerError,
				} {
					env.reply.Store(&reply)
					start := time.Now()
					code, got := env.do(t, sizedChatBody("test-model", 1024), false)
					assert.Equal(t, want, code, got)
					assert.Contains(t, got, `"error"`)
					assert.Less(t, time.Since(start), 500*time.Millisecond)
				}
			})
			t.Run("large_reply", func(t *testing.T) {
				defer env.reply.Store(nil)
				reply := fmt.Sprintf(`{"id":"x","model":"test-model","choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, strings.Repeat("0123456789", 600<<10))
				env.reply.Store(&reply)
				code, got := env.do(t, sizedChatBody("test-model", 1024), false)
				require.Equal(t, http.StatusOK, code)
				require.Equal(t, len(reply), len(got))
			})
			t.Run("one_byte_over_limit", func(t *testing.T) {
				for _, chunked := range []bool{false, true} {
					code, _ := env.do(t, sizedChatBody("test-model", (4<<20)+1), chunked)
					assert.Equal(t, http.StatusRequestEntityTooLarge, code, "chunked=%t", chunked)
				}
			})
			t.Run("oversized", func(t *testing.T) {
				start := time.Now()
				code, _ := env.do(t, sizedChatBody("test-model", 6<<20), false)
				assert.Equal(t, http.StatusRequestEntityTooLarge, code)
				assert.Less(t, time.Since(start), 1500*time.Millisecond, "must be rejected, not time out at message_timeout")
			})
			t.Run("client_disconnects_mid_body", func(t *testing.T) {
				conn, err := net.Dial("tcp", strings.TrimPrefix(env.endpoint, "http://"))
				require.NoError(t, err)
				_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{\"model\":", gateway.PathChatCompletions)
				require.NoError(t, err)
				require.Eventually(t, func() bool { return env.active.Load() == 1 }, 5*time.Second, time.Millisecond)
				require.NoError(t, conn.Close())
				env.requireDrained(t)
			})
			env.requireDrained(t)
		})
	}
}

func TestEnvoyStreamedRequestHeadersRejection(t *testing.T) {
	t.Setenv("AIBRIX_AUTH_BEARER_TOKEN", "secret")
	env := newStreamedRequestEnv(t, streamedRequestConfig)
	for i := 0; i < 20; i++ {
		code, got := env.do(t, sizedChatBody("test-model", 1<<20), false)
		require.Equal(t, http.StatusUnauthorized, code, got)
	}
	code, got := env.do(t, sizedChatBody("test-model", 1<<20), false, "Authorization", "Bearer secret")
	require.Equal(t, http.StatusOK, code, got)
	env.requireDrained(t)
}
