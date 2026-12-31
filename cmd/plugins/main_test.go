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

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/cache/discovery"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

func TestResolveGatewayHTTPAddress(t *testing.T) {
	for _, tc := range []struct {
		name              string
		address           string
		deprecatedAddress string
		want              string
	}{
		{name: "default", want: ":8080"},
		{name: "explicit HTTP address", address: ":8081", want: ":8081"},
		{name: "deprecated metrics address", deprecatedAddress: ":9090", want: ":9090"},
		{name: "HTTP takes precedence", address: ":8081", deprecatedAddress: ":9090", want: ":8081"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resolveGatewayHTTPAddress(tc.address, tc.deprecatedAddress))
		})
	}
}

func TestReceiveWindowConfig(t *testing.T) {
	for _, tc := range []struct {
		key      string
		fallback int32
	}{
		{envGRPCInitialWindowSizeBytes, 4 << 20},
		{envGRPCInitialConnWindowSizeBytes, 16 << 20},
	} {
		for _, v := range []string{"", "bad", "-1", "1", "65534", "2147483648", "9999999999999999999999"} {
			t.Setenv(tc.key, v)
			if got := grpcWindowSize(tc.key, tc.fallback); got != tc.fallback {
				t.Fatalf("%s=%s got %d", tc.key, v, got)
			}
		}
		for _, v := range []int32{0, 65535, 65536, 2 << 20, math.MaxInt32} {
			t.Setenv(tc.key, strconv.Itoa(int(v)))
			if got := grpcWindowSize(tc.key, tc.fallback); got != v {
				t.Fatalf("%s=%d got %d", tc.key, v, got)
			}
		}
	}
}

func TestCheckRedisConnectivityInvalidSentinelPort(t *testing.T) {
	t.Setenv("REDIS_SENTINEL_ENABLED", "true")
	t.Setenv("REDIS_SENTINEL_MASTER_NAME", "mymaster")
	t.Setenv("REDIS_SENTINEL_ADDRESSES", "sentinel:65536")
	// Shorter than the retry interval: entering the loop would return a
	// deadline error instead of the configuration error.
	require.ErrorContains(t, runRedisConnectivityCheck(500*time.Millisecond), "invalid port")
}

func TestCheckRedisConnectivityRetriesUntilReady(t *testing.T) {
	mr := miniredis.RunT(t)
	t.Setenv("REDIS_SENTINEL_ENABLED", "false")
	t.Setenv("REDIS_HOST", mr.Host())
	t.Setenv("REDIS_PORT", mr.Port())
	t.Setenv("REDIS_PASSWORD", "")
	check, err := utils.NewRedisConnectivityCheck()
	require.NoError(t, err)
	mr.Close()
	// Changing the environment after validation must not change later probes.
	t.Setenv("REDIS_SENTINEL_ENABLED", "invalid")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	attempts := 0
	err = checkRedisConnectivity(ctx, time.Millisecond, func(ctx context.Context) error {
		require.NoError(t, ctx.Err())
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		attempts++
		probeErr := check(ctx)
		if attempts == 1 {
			require.Error(t, probeErr)
			require.NoError(t, mr.Restart())
		}
		return probeErr
	})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
}

func TestCheckRedisConnectivityRejectsInvalidPassword(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("expected")
	t.Setenv("REDIS_SENTINEL_ENABLED", "false")
	t.Setenv("REDIS_HOST", mr.Host())
	t.Setenv("REDIS_PORT", mr.Port())
	t.Setenv("REDIS_PASSWORD", "incorrect")
	require.ErrorContains(t, runRedisConnectivityCheck(time.Second), "WRONGPASS")
}

func TestCheckRedisConnectivityStops(t *testing.T) {
	t.Run("cancel during retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		err := checkRedisConnectivity(ctx, time.Hour, func(context.Context) error {
			attempts++
			cancel()
			return fmt.Errorf("not ready")
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, attempts)
	})
	t.Run("deadline during ping", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		err := checkRedisConnectivity(ctx, time.Hour, func(attemptCtx context.Context) error {
			<-attemptCtx.Done()
			return attemptCtx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestStartGatewayHTTPServerExposesIdleGauge(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("early model list=%t", early), func(t *testing.T) {
			labels := []string{"gateway_pod"}
			podName := metrics.GatewayPodName()
			metrics.DeleteGaugeMetric(metrics.GatewayInFlight, labels, podName)
			t.Cleanup(func() { metrics.DeleteGaugeMetric(metrics.GatewayInFlight, labels, podName) })
			gw := gateway.NewServerWithOptions(nil, nil, nil, gateway.ServerOptions{
				Cache: cache.NewWithPodsForTest(nil, "test-model"),
			})
			t.Cleanup(gw.Shutdown)
			gate, err := startEarlyModelListGate(early, "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(gate.Shutdown)
			require.NoError(t, startGatewayHTTPServer(gate, gw, "127.0.0.1:0"))
			expected := fmt.Sprintf("# HELP %s %s\n# TYPE %s gauge\n%s{gateway_pod=%q} 0\n",
				metrics.GatewayInFlight, metrics.GetMetricHelp(metrics.GatewayInFlight),
				metrics.GatewayInFlight, metrics.GatewayInFlight, podName)
			require.NoError(t, testutil.GatherAndCompare(prometheus.DefaultGatherer,
				strings.NewReader(expected), metrics.GatewayInFlight))
		})
	}
}

func TestModelDiscoveryFlags(t *testing.T) {
	for _, tc := range []struct {
		name         string
		args         []string
		wantAdapters bool
		wantClaims   bool
		wantMode     gateway.ModelListMode
		wantMaxAge   time.Duration
		wantError    string
	}{
		{name: "defaults", wantAdapters: true, wantClaims: true, wantMode: gateway.ModelListKnown},
		{
			name: "pods only", args: []string{
				"--watch-model-adapters=false", "--watch-model-claims=false", "--model-list-mode=ready-pods",
			}, wantMode: gateway.ModelListReadyPods,
		},
		{
			name: "adapters disabled", args: []string{"--watch-model-adapters=false"},
			wantClaims: true, wantMode: gateway.ModelListKnown,
		},
		{
			name: "claims disabled", args: []string{"--watch-model-claims=false"},
			wantAdapters: true, wantMode: gateway.ModelListKnown,
		},
		{
			name: "invalid mode", args: []string{"--model-list-mode=unavailable"},
			wantAdapters: true, wantClaims: true, wantError: "invalid --model-list-mode",
		},
		{
			name: "verified list", args: []string{"--model-list-discovery-max-age=5m"},
			wantAdapters: true, wantClaims: true, wantMode: gateway.ModelListKnown, wantMaxAge: 5 * time.Minute,
		},
		{
			name: "negative verification age", args: []string{"--model-list-discovery-max-age=-1s"},
			wantAdapters: true, wantClaims: true, wantError: "--model-list-discovery-max-age must be nonnegative",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var options modelDiscoveryOptions
			fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			options.addFlags(fs)
			require.NoError(t, fs.Parse(tc.args))
			if tc.wantError != "" {
				require.ErrorContains(t, options.validate(), tc.wantError)
				return
			}
			require.NoError(t, options.validate())
			require.Equal(t, tc.wantAdapters, options.watchModelAdapters)
			require.Equal(t, tc.wantClaims, options.watchModelClaims)
			require.Equal(t, tc.wantMode, gateway.ModelListMode(options.listMode))
			require.Equal(t, tc.wantMaxAge, options.maxAge)
		})
	}
}

func TestPodsOnlyFlagsStartDiscoveryWithoutCRDAccess(t *testing.T) {
	var options modelDiscoveryOptions
	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	options.addFlags(fs)
	require.NoError(t, fs.Parse([]string{
		"--watch-model-adapters=false", "--watch-model-claims=false", "--model-list-mode=ready-pods",
	}))
	require.NoError(t, options.validate())

	var crdRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/pods") {
			crdRequests.Add(1)
			http.Error(w, "custom resources are unavailable", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode(&v1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
			ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		})
	}))
	stopCh := make(chan struct{})
	t.Cleanup(func() {
		close(stopCh)
		server.CloseClientConnections()
		server.Close()
	})

	result := make(chan error, 1)
	go func() {
		result <- options.kubernetesProvider(&rest.Config{Host: server.URL}).Watch(func(discovery.WatchEvent) {}, stopCh)
	}()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pods-only discovery did not finish initial sync")
	}
	require.Zero(t, crdRequests.Load(), "pods-only mode must not query custom resources")
}

func TestKubeAPIFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantQPS   float64
		wantBurst int
		parseErr  bool
		wantErr   string
	}{
		{name: "defaults", wantQPS: float64(rest.DefaultQPS), wantBurst: rest.DefaultBurst},
		{name: "custom", args: []string{"--kube-api-qps=25.5", "--kube-api-burst=50"}, wantQPS: 25.5, wantBurst: 50},
		{name: "QPS only", args: []string{"--kube-api-qps=0.5"}, wantQPS: 0.5, wantBurst: rest.DefaultBurst},
		{name: "burst only", args: []string{"--kube-api-burst=1"}, wantQPS: float64(rest.DefaultQPS), wantBurst: 1},
		{name: "zero QPS", args: []string{"--kube-api-qps=0"}, wantErr: "--kube-api-qps"},
		{name: "negative QPS", args: []string{"--kube-api-qps=-1"}, wantErr: "--kube-api-qps"},
		{name: "zero burst", args: []string{"--kube-api-burst=0"}, wantErr: "--kube-api-burst"},
		{name: "negative burst", args: []string{"--kube-api-burst=-1"}, wantErr: "--kube-api-burst"},
		{name: "NaN QPS", args: []string{"--kube-api-qps=NaN"}, wantErr: "--kube-api-qps"},
		{name: "infinite QPS", args: []string{"--kube-api-qps=+Inf"}, wantErr: "--kube-api-qps"},
		{name: "overflow QPS", args: []string{"--kube-api-qps=1e39"}, wantErr: "--kube-api-qps"},
		{name: "underflow QPS", args: []string{"--kube-api-qps=1e-50"}, wantErr: "--kube-api-qps"},
		{name: "malformed QPS", args: []string{"--kube-api-qps=invalid"}, parseErr: true},
		{name: "fractional burst", args: []string{"--kube-api-burst=1.5"}, parseErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var options kubeAPIOptions
			fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			options.addFlags(fs)
			err := fs.Parse(tt.args)
			if tt.parseErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.wantErr != "" {
				require.ErrorContains(t, options.validate(), tt.wantErr)
				return
			}
			require.NoError(t, options.validate())
			require.Equal(t, tt.wantQPS, options.qps)
			require.Equal(t, tt.wantBurst, options.burst)
		})
	}
}

func TestKubeAPIClientConfiguration(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--kube-api-qps=25.5", "--kube-api-burst=50"},
		{"--kube-api-qps=0.000001", "--kube-api-burst=3"},
	} {
		t.Run("flags="+strings.Join(args, ","), func(t *testing.T) {
			var options kubeAPIOptions
			fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			options.addFlags(fs)
			require.NoError(t, fs.Parse(args))
			require.NoError(t, options.validate())

			// Client construction does not contact the API server.
			config := &rest.Config{Host: "https://localhost", QPS: 99, Burst: 99}
			options.applyTo(config)
			coreClient, err := kubernetes.NewForConfig(config)
			require.NoError(t, err)
			gatewayClient, err := versioned.NewForConfig(config)
			require.NoError(t, err)
			require.Equal(t, float32(options.qps), config.QPS)
			require.Equal(t, options.burst, config.Burst)
			require.Equal(t, "https://localhost", config.Host)

			for name, client := range map[string]rest.Interface{
				"core":    coreClient.CoreV1().RESTClient(),
				"gateway": gatewayClient.GatewayV1().RESTClient(),
			} {
				t.Run(name, func(t *testing.T) {
					limiter := client.GetRateLimiter()
					require.NotNil(t, limiter)
					require.Equal(t, config.QPS, limiter.QPS())
					// A very low QPS prevents token refill during this burst check.
					if options.qps == 0.000001 {
						for i := 0; i < options.burst; i++ {
							require.True(t, limiter.TryAccept(), "burst token %d", i)
						}
						require.False(t, limiter.TryAccept(), "configured burst must be exhausted")
					}
				})
			}
		})
	}
}

func TestStartPprofServer(t *testing.T) {
	t.Run("serves the profiling endpoints", func(t *testing.T) {
		ln := startPprofServer("127.0.0.1:0")
		require.NotNil(t, ln)
		defer func() { _ = ln.Close() }()

		resp, err := http.Get("http://" + ln.Addr().String() + "/debug/pprof/")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("empty address disables it", func(t *testing.T) {
		require.Nil(t, startPprofServer(""))
	})

	// A second gateway on the same host finds the port taken: it must keep
	// starting instead of exiting.
	t.Run("address in use is not fatal", func(t *testing.T) {
		held, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = held.Close() }()

		require.Nil(t, startPprofServer(held.Addr().String()))
	})
}

func TestDiscoveryCheckFlags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantInterval  time.Duration
		wantThreshold time.Duration
		wantError     string
	}{
		{name: "defaults", wantInterval: 10 * time.Second, wantThreshold: 30 * time.Second},
		{name: "disabled", args: []string{"--discovery-check-interval=0", "--discovery-unreachable-threshold=0"}},
		{
			name: "custom", args: []string{"--discovery-check-interval=5s", "--discovery-unreachable-threshold=1m"},
			wantInterval: 5 * time.Second, wantThreshold: time.Minute,
		},
		{
			name: "negative interval", args: []string{"--discovery-check-interval=-1s"},
			wantError: "--discovery-check-interval must be nonnegative",
		},
		{
			name: "interval below a second", args: []string{"--discovery-check-interval=500ms"},
			wantError: "--discovery-check-interval must be 0 or at least 1s",
		},
		{
			name: "threshold equal to interval", args: []string{"--discovery-check-interval=30s"},
			wantError: "--discovery-unreachable-threshold (30s) must be at least twice --discovery-check-interval (30s)",
		},
		{
			name:      "threshold just above interval",
			args:      []string{"--discovery-check-interval=10s", "--discovery-unreachable-threshold=11s"},
			wantError: "must be at least twice",
		},
		{
			name:         "threshold exactly twice interval",
			args:         []string{"--discovery-check-interval=10s", "--discovery-unreachable-threshold=20s"},
			wantInterval: 10 * time.Second, wantThreshold: 20 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var options discoveryCheckOptions
			fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			options.addFlags(fs)
			require.NoError(t, fs.Parse(tc.args))
			if tc.wantError != "" {
				require.ErrorContains(t, options.validate(), tc.wantError)
				return
			}
			require.NoError(t, options.validate())
			require.Equal(t, tc.wantInterval, options.interval)
			require.Equal(t, tc.wantThreshold, options.unreachableThreshold)
		})
	}
}
