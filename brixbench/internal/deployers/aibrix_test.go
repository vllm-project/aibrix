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

package deployers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const probeTraceRow = `{"request_id":"first","prompt":"A boat & a lake","width":512,"height":480,"num_frames":17,"num_inference_steps":20,"fps":16,"seed":0}`

func writeProbeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayDevOverlayCanBeSkipped(t *testing.T) {
	dir := t.TempDir()
	overlayPath := filepath.Join(dir, "config", "overlays", "vke-dev", "gateway-plugin")
	if err := os.MkdirAll(overlayPath, 0755); err != nil {
		t.Fatal(err)
	}
	writeProbeFile(t, filepath.Join(overlayPath, "kustomization.yaml"), "resources: []\n")
	kubectlPath := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(kubectlPath, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$KUBECTL_CALLS\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := &AIBrixDeployer{workspacePath: dir, logDir: dir}
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprint(skip), func(t *testing.T) {
			callsPath := filepath.Join(t.TempDir(), "kubectl-calls")
			t.Setenv("KUBECTL_CALLS", callsPath)
			t.Setenv("BENCHMARK_SKIP_GATEWAY_DEV_OVERLAY", fmt.Sprint(skip))
			applied, err := d.applyGatewayDevOverlay(context.Background())
			if err != nil || applied == skip {
				t.Fatalf("applied=%t, error=%v, skip=%t", applied, err, skip)
			}
			calls, err := os.ReadFile(callsPath)
			if skip {
				if !os.IsNotExist(err) {
					t.Fatalf("skip invoked kubectl: %s, error=%v", calls, err)
				}
			} else if err != nil || string(calls) != "apply\n-k\n"+overlayPath+"\n" {
				t.Fatalf("unexpected kubectl call: %s, error=%v", calls, err)
			}
		})
	}
}

func TestEngineReadinessSelectsModelPods(t *testing.T) {
	dir := t.TempDir()
	enginePath := filepath.Join(dir, "engine.yaml")
	writeProbeFile(t, enginePath, "model.aibrix.ai/name: ready-model\n")
	callsPath := filepath.Join(dir, "kubectl-calls")
	kubectlPath := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(kubectlPath, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$KUBECTL_CALLS\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KUBECTL_CALLS", callsPath)
	d := &AIBrixDeployer{engineFile: enginePath, namespace: "test-namespace", logDir: dir}
	if err := d.waitForEnginePodsReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "wait\n--for=condition=ready\n--timeout=30s\npods\n-l\nmodel.aibrix.ai/name=ready-model\n-n\ntest-namespace\n"
	if string(calls) != want {
		t.Fatalf("unexpected readiness scope: %s", calls)
	}
}

func TestGatewayProbeConfigUsesWorkloadProtocolAndVideoParameters(t *testing.T) {
	dir := t.TempDir()
	writeProbeFile(t, filepath.Join(dir, "trace.jsonl"), "\n"+probeTraceRow+"\n"+strings.ReplaceAll(probeTraceRow, `"num_frames":17`, `"num_frames":81`))
	path := filepath.Join(dir, "workload.yaml")
	for _, tc := range []struct {
		name, kind, endpoint, want string
	}{
		{"chat default", "vllm-bench", "", "/v1/chat/completions"},
		{"video default", "vllm-omni-bench", "", "/v1/videos"},
		{"explicit chat", "vllm-omni-bench", "v1/chat/completions", "/v1/chat/completions"},
		{"legacy completions", "vllm-bench", "/v1/completions", "/v1/completions"},
		{"explicit video", "vllm-bench", "/v1/videos", "/v1/videos"},
		{"sync video", "vllm-omni-bench", "/v1/videos/sync", "/v1/videos/sync"},
		{"normalized sync video", "vllm-omni-bench", " v1/videos/sync ", "/v1/videos/sync"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workload := fmt.Sprintf(`kind: %s
vllmArgs:
  model: registered-video
  endpoint: %q
  trace-file: trace.jsonl
  video-job-timeout: 1800
  video-poll-interval: 0.25
  extra-body: '{"guidance_scale":5}'
`, tc.kind, tc.endpoint)
			writeProbeFile(t, path, workload)
			d := &AIBrixDeployer{benchmarkConfigPath: path}
			probe, err := d.loadGatewayProbeConfig()
			if err != nil {
				t.Fatal(err)
			}
			if probe.model != "registered-video" || probe.endpoint != tc.want {
				t.Fatalf("unexpected probe: %+v", probe)
			}
			if tc.want == "/v1/videos" || tc.want == "/v1/videos/sync" {
				if probe.timeout != 1800*time.Second || probe.pollInterval != 250*time.Millisecond {
					t.Fatalf("workload timeouts lost: %+v", probe)
				}
				for key, want := range map[string]string{
					"model": "registered-video", "prompt": "A boat & a lake",
					"width": "512", "height": "480", "num_frames": "17",
					"num_inference_steps": "20", "fps": "16", "seed": "0", "guidance_scale": "5",
				} {
					if got := probe.videoForm.Get(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				if probe.videoForm.Has("request_id") {
					t.Fatal("trace request_id must not be sent as a generation field")
				}
			}
		})
	}
}

func TestGatewayProbeConfigPreservesEngineModelFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.yaml")
	writeProbeFile(t, path, "model.aibrix.ai/name: existing-text-model\n")
	d := &AIBrixDeployer{engineFile: path}
	probe, err := d.loadGatewayProbeConfig()
	if err != nil || probe.model != "existing-text-model" || probe.endpoint != "/v1/chat/completions" {
		t.Fatalf("legacy probe fallback: %+v, %v", probe, err)
	}
}

func TestGatewayVideoProbeRejectsInvalidConfiguration(t *testing.T) {
	dir := t.TempDir()
	workloadPath, tracePath := filepath.Join(dir, "workload.yaml"), filepath.Join(dir, "trace.jsonl")
	for _, tc := range []struct {
		name, row, timeout, extra string
	}{
		{"empty trace", "", "1", "{}"},
		{"invalid JSON", "{", "1", "{}"},
		{"multiple objects on one line", probeTraceRow + " {}", "1", "{}"},
		{"missing frames", `{"prompt":"boat"}`, "1", "{}"},
		{"invalid frames", strings.ReplaceAll(probeTraceRow, `"num_frames":17`, `"num_frames":true`), "1", "{}"},
		{"invalid seed", strings.ReplaceAll(probeTraceRow, `"seed":0`, `"seed":null`), "1", "{}"},
		{"zero timeout", probeTraceRow, "0", "{}"},
		{"infinite timeout", probeTraceRow, ".inf", "{}"},
		{"overflow timeout", probeTraceRow, "1e30", "{}"},
		{"override model", probeTraceRow, "1", `{"model":"other"}`},
		{"override frames", probeTraceRow, "1", `{"num_frames":81}`},
		{"nested extra body", probeTraceRow, "1", `{"field":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeProbeFile(t, tracePath, tc.row)
			writeProbeFile(t, workloadPath, fmt.Sprintf("kind: vllm-omni-bench\nvllmArgs:\n  model: video\n  trace-file: trace.jsonl\n  video-job-timeout: %s\n  extra-body: '%s'\n", tc.timeout, tc.extra))
			d := &AIBrixDeployer{benchmarkConfigPath: workloadPath}
			if _, err := d.loadGatewayProbeConfig(); err == nil {
				t.Fatal("invalid probe configuration accepted")
			}
		})
	}
}

func TestGatewayChatProbePreservesRoutingAndSupportsCompletions(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/completions"} {
		t.Run(endpoint, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != endpoint || r.Method != http.MethodPost ||
					r.Host != "default.local" || r.Header.Get("model") != "text-model" {
					t.Errorf("wrong chat route: %s %s, host=%s, model=%s", r.Method, r.URL, r.Host, r.Header.Get("model"))
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					http.Error(w, "invalid body", 400)
					return
				}
				if payload["model"] != "text-model" || payload["max_tokens"] != float64(50) {
					t.Errorf("unexpected payload: %v", payload)
				}
				if endpoint == "/v1/completions" {
					if payload["prompt"] != "Hello!" || payload["messages"] != nil {
						t.Errorf("unexpected completion payload: %v", payload)
					}
				} else if payload["messages"] == nil || payload["prompt"] != nil {
					t.Errorf("unexpected chat payload: %v", payload)
				}
				fmt.Fprint(w, `{"choices":[{"text":"Hello"}]}`)
			}))
			defer server.Close()
			probe := gatewayProbeConfig{model: "text-model", endpoint: endpoint}
			if _, _, err := (&AIBrixDeployer{}).performGatewayChatProbe(context.Background(), server.URL, probe); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewayVideoProbeLifecycle(t *testing.T) {
	for _, mode := range []string{
		"complete", "already_complete", "transient_poll", "failed", "timeout",
		"create_rejected", "lost_create_response", "missing_id", "missing_status", "invalid_status_type",
		"invalid_poll", "wrong_job", "content_error", "empty_content", "slow_content", "cleanup_error",
	} {
		t.Run(mode, func(t *testing.T) {
			var creates, polls, downloads, deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Host != "default.local" || r.Header.Get("model") != "video-model" {
					t.Errorf("route headers lost on %s %s", r.Method, r.URL)
				}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
					creates.Add(1)
					if err := r.ParseMultipartForm(1024 * 1024); err != nil || r.Form.Get("model") != "video-model" ||
						r.Form.Get("num_frames") != "17" || r.Form.Get("prompt") != "A boat & a lake" {
						t.Errorf("invalid video form: %v, %v", r.Form, err)
					}
					switch mode {
					case "create_rejected":
						http.Error(w, "unavailable", 503)
					case "lost_create_response":
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
					case "missing_id":
						fmt.Fprint(w, `{"status":"queued"}`)
					case "missing_status":
						fmt.Fprint(w, `{"id":"job-1"}`)
					case "invalid_status_type":
						fmt.Fprint(w, `{"id":"job-1","status":123}`)
					case "already_complete":
						fmt.Fprint(w, `{"id":"job-1","status":"completed"}`)
					default:
						fmt.Fprint(w, `{"id":"job-1","status":"queued"}`)
					}
				case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/job-1":
					count := polls.Add(1)
					switch {
					case mode == "failed":
						fmt.Fprint(w, `{"id":"job-1","status":"failed","error":"engine error"}`)
					case mode == "timeout":
						fmt.Fprint(w, `{"id":"job-1","status":"queued"}`)
					case mode == "invalid_poll":
						fmt.Fprint(w, `{}`)
					case mode == "wrong_job":
						fmt.Fprint(w, `{"id":"another-job","status":"completed"}`)
					case mode == "transient_poll" && count <= 2:
						http.Error(w, "temporarily unavailable", 503)
					default:
						fmt.Fprint(w, `{"id":"job-1","status":"completed"}`)
					}
				case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/job-1/content":
					downloads.Add(1)
					switch mode {
					case "content_error":
						http.Error(w, "missing content", 404)
					case "empty_content":
						w.WriteHeader(200)
					case "slow_content":
						w.WriteHeader(200)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					default:
						fmt.Fprint(w, "video bytes")
					}
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/videos/job-1":
					deletes.Add(1)
					if r.Context().Err() != nil {
						t.Error("cleanup inherited canceled request context")
					}
					if mode == "cleanup_error" {
						http.Error(w, "cleanup unavailable", 503)
					} else {
						fmt.Fprint(w, `{"deleted":true}`)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			probe := gatewayProbeConfig{
				model: "video-model", endpoint: "/v1/videos", pollInterval: time.Millisecond,
				videoForm: url.Values{"model": {"video-model"}, "prompt": {"A boat & a lake"}, "num_frames": {"17"}},
			}
			timeout := 2 * time.Second
			if mode == "timeout" || mode == "slow_content" {
				timeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_, _, err := (&AIBrixDeployer{}).performGatewayVideoProbe(ctx, server.URL, probe)
			wantSuccess := mode == "complete" || mode == "already_complete" ||
				mode == "transient_poll" || mode == "cleanup_error"
			if (err == nil) != wantSuccess {
				t.Fatalf("unexpected probe result: %v", err)
			}
			if creates.Load() != 1 {
				t.Errorf("created %d jobs; want exactly one", creates.Load())
			}
			wantDeletes := int32(1)
			if mode == "create_rejected" || mode == "lost_create_response" || mode == "missing_id" {
				wantDeletes = 0
			}
			if deletes.Load() != wantDeletes {
				t.Errorf("cleanup count = %d, want %d", deletes.Load(), wantDeletes)
			}
			if mode == "already_complete" && polls.Load() != 0 {
				t.Error("polled an already completed job")
			}
			if mode == "transient_poll" && polls.Load() != 3 {
				t.Errorf("transient polling count = %d", polls.Load())
			}
			if wantSuccess && downloads.Load() != 1 {
				t.Error("success without downloading content")
			}
		})
	}
}

func TestGatewayProbeKeepsAdvisoryFailurePolicy(t *testing.T) {
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/videos", "/v1/videos/sync"} {
		t.Run(endpoint, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				http.Error(w, "unavailable", 503)
			}))
			defer server.Close()
			probe := gatewayProbeConfig{endpoint: endpoint, model: "model", timeout: 20 * time.Millisecond}
			err := (&AIBrixDeployer{}).runGatewayProbe(context.Background(), server.URL, probe)
			if err != nil {
				t.Fatalf("sanity failure should warn and continue: %v", err)
			}
			if calls.Load() != 1 {
				t.Errorf("unexpected retry after submission or total timeout: %d", calls.Load())
			}
		})
	}
}

func TestGatewaySyncVideoProbeReadsCompleteResponseWithoutJobRequests(t *testing.T) {
	for _, mode := range []string{
		"complete", "rejected", "lost_response", "empty", "truncated", "slow_headers", "slow_body",
	} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/v1/videos/sync" ||
					r.Host != "default.local" || r.Header.Get("model") != "video-model" {
					t.Errorf("unexpected sync request: %s %s, host=%s", r.Method, r.URL, r.Host)
					http.NotFound(w, r)
					return
				}
				if err := r.ParseMultipartForm(1024 * 1024); err != nil || r.Form.Get("model") != "video-model" ||
					r.Form.Get("num_frames") != "17" || r.Form.Get("prompt") != "A boat & a lake" {
					t.Errorf("invalid sync video form: %v, %v", r.Form, err)
				}
				switch mode {
				case "rejected":
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case "lost_response":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
				case "empty":
					w.WriteHeader(http.StatusOK)
				case "slow_headers":
					<-r.Context().Done()
				case "slow_body":
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				default:
					// Exceed the async job metadata limit and detect incomplete
					// downloads even when more than 1 MiB has already arrived.
					video := strings.Repeat("v", 2*1024*1024)
					if mode == "truncated" {
						w.Header().Set("Content-Length", fmt.Sprint(len(video)+10))
					}
					w.Header().Set("Content-Type", "video/mp4")
					fmt.Fprint(w, video)
				}
			}))
			defer server.Close()
			probe := gatewayProbeConfig{
				endpoint: "/v1/videos/sync", model: "video-model", timeout: 2 * time.Second,
				videoForm: url.Values{"model": {"video-model"}, "prompt": {"A boat & a lake"}, "num_frames": {"17"}},
			}
			if mode == "slow_headers" || mode == "slow_body" {
				probe.timeout = 100 * time.Millisecond
			}
			_, _, err := (&AIBrixDeployer{}).performGatewayVideoProbe(context.Background(), server.URL, probe)
			if (err == nil) != (mode == "complete") {
				t.Fatalf("unexpected sync probe result: %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("sync probe issued %d calls, want one POST", calls.Load())
			}
		})
	}
}

type probeRoundTripper func(*http.Request) (*http.Response, error)

func (fn probeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestGatewayVideoProbeHTTPTimeoutMatchesProtocol(t *testing.T) {
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	for _, endpoint := range []string{"/v1/videos", "/v1/videos/sync"} {
		t.Run(endpoint, func(t *testing.T) {
			http.DefaultTransport = probeRoundTripper(func(req *http.Request) (*http.Response, error) {
				body := "video bytes"
				if req.Method == http.MethodPost {
					deadline, ok := req.Context().Deadline()
					want := 20 * time.Second
					if endpoint == "/v1/videos/sync" {
						want = 90 * time.Second
					}
					if remaining := time.Until(deadline); !ok || remaining > want || remaining < want-time.Second {
						t.Errorf("POST deadline = %v (set=%v), want about %v", remaining, ok, want)
					}
					if endpoint == "/v1/videos" {
						body = `{"id":"job-1","status":"completed"}`
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			probe := gatewayProbeConfig{endpoint: endpoint, model: "video", timeout: 90 * time.Second}
			if _, _, err := (&AIBrixDeployer{}).performGatewayVideoProbe(context.Background(), "http://gateway", probe); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewaySyncVideoProbePropagatesCallerCancellation(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				// Read the form before waiting for the connection to close.
				if err := r.ParseMultipartForm(1024 * 1024); err != nil {
					t.Errorf("invalid video form: %v", err)
				}
				if phase == "body" {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				cancel()
				<-r.Context().Done()
			}))
			defer server.Close()
			probe := gatewayProbeConfig{endpoint: "/v1/videos/sync", model: "model", timeout: time.Second}
			err := (&AIBrixDeployer{}).runGatewayProbe(ctx, server.URL, probe)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller cancellation swallowed: %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("sync cancellation issued %d calls, want one POST", calls.Load())
			}
		})
	}
}

func TestGatewayProbeRetriesChatAndStopsOnSuccess(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "not ready", 503)
			return
		}
		fmt.Fprint(w, `{"choices":[]}`)
	}))
	defer server.Close()
	probe := gatewayProbeConfig{endpoint: "/v1/chat/completions", model: "model", timeout: 5 * time.Second}
	if err := (&AIBrixDeployer{}).runGatewayProbe(context.Background(), server.URL, probe); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("chat retry count = %d", calls.Load())
	}
}

func TestGatewayProbeCancellationStillCleansVideoAndPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var creates, deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			creates.Add(1)
			fmt.Fprint(w, `{"id":"job-1","status":"queued"}`)
		case http.MethodGet:
			cancel()
			fmt.Fprint(w, `{"id":"job-1","status":"queued"}`)
		case http.MethodDelete:
			deletes.Add(1)
			fmt.Fprint(w, `{"deleted":true}`)
		}
	}))
	defer server.Close()
	probe := gatewayProbeConfig{
		endpoint: "/v1/videos", model: "model", timeout: time.Second, pollInterval: time.Millisecond,
	}
	err := (&AIBrixDeployer{}).runGatewayProbe(ctx, server.URL, probe)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation swallowed: %v", err)
	}
	if creates.Load() != 1 || deletes.Load() != 1 {
		t.Fatalf("cancellation lifecycle: creates=%d deletes=%d", creates.Load(), deletes.Load())
	}
}

func TestGatewayProbeDoesNotFollowRedirectAwayFromGateway(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
	}))
	defer target.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer gateway.Close()
	probe := gatewayProbeConfig{endpoint: "/v1/chat/completions", model: "model"}
	if _, _, err := (&AIBrixDeployer{}).performGatewayChatProbe(context.Background(), gateway.URL, probe); err == nil {
		t.Fatal("redirect treated as a successful Gateway probe")
	}
	if redirected.Load() != 0 {
		t.Fatal("probe followed a redirect away from the selected Gateway")
	}
}
