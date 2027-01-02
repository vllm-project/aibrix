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

package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	reflection "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	"github.com/vllm-project/aibrix/apps/console/api/config"
	pb "github.com/vllm-project/aibrix/apps/console/api/gen/console/v1"
)

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func startErrors(t *testing.T, name string) chan<- error {
	t.Helper()
	errc := make(chan error, 1)
	t.Cleanup(func() {
		select {
		case err := <-errc:
			t.Errorf("start %s: %v", name, err)
		default:
		}
	})
	return errc
}

func consoleConfig(mode string) *config.Config {
	return &config.Config{
		StoreURI: "memory://", AuthMode: mode, BasicUsername: "tester", BasicPassword: "example",
		SessionSecret: strings.Repeat("s", 32), SecretsEncryptionKey: strings.Repeat("a", 64),
		Provisioner: "kubernetes", PlanningPolicy: "simple", PlannerWorkerCount: 1, PlannerWorkerQueueSize: 10,
	}
}

func cleanupConsole(t *testing.T, s *Server) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Shutdown(ctx)
	})
}

func startConsole(t *testing.T) (*Server, string) {
	t.Helper()
	s := New(consoleConfig("basic"))
	errc := startErrors(t, "gRPC")
	cleanupConsole(t, s)
	addr := freeAddress(t)
	go func() {
		if err := s.StartGRPC(addr); err != nil {
			errc <- err
		}
	}()
	return s, addr
}

func checkReflection(t *testing.T, addr string) {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	stream, err := reflection.NewServerReflectionClient(conn).ServerReflectionInfo(ctx, grpc.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	req := &reflection.ServerReflectionRequest{MessageRequest: &reflection.ServerReflectionRequest_ListServices{}}
	if err := stream.Send(req); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	if got := status.Code(err); got != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, observed %v", got)
	}
}

func TestBasicReflectionRequiresGateway(t *testing.T) {
	_, addr := startConsole(t)
	checkReflection(t, addr)
}

func TestConsoleMethodRequiresGateway(t *testing.T) {
	s, addr := startConsole(t)
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	tests := []struct {
		name string
		opts []grpc.DialOption
		want codes.Code
	}{
		{"no credential refused", opts, codes.Unauthenticated},
		{"gateway credential accepted", s.gatewayOptions(opts), codes.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := grpc.NewClient(addr, tt.opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			client := pb.NewModelServiceClient(conn)
			_, err = client.ListModels(ctx, &pb.ListModelsRequest{}, grpc.WaitForReady(true))
			if got := status.Code(err); got != tt.want {
				t.Fatalf("ListModels: got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGatewayKeys(t *testing.T) {
	first := New(consoleConfig("basic"))
	cleanupConsole(t, first)
	second := New(consoleConfig("basic"))
	cleanupConsole(t, second)

	t.Run("keys differ", func(t *testing.T) {
		if first.gatewayKey == second.gatewayKey {
			t.Fatal("two servers have the same gateway key")
		}
	})
	t.Run("lower-case hex", func(t *testing.T) {
		format := regexp.MustCompile("^[0-9a-f]{64}$")
		if !format.MatchString(string(first.gatewayKey)) || !format.MatchString(string(second.gatewayKey)) {
			t.Fatal("expected each gateway key to contain 64 lower-case hex characters")
		}
	})
	t.Run("empty in dev", func(t *testing.T) {
		dev := New(consoleConfig(config.AuthModeDev))
		cleanupConsole(t, dev)
		if dev.gatewayKey != "" {
			t.Fatal("expected an empty gateway key in dev mode")
		}
	})
}

type countingHealth struct {
	health.UnimplementedHealthServer
	calls atomic.Int32
}

func (h *countingHealth) Check(context.Context, *health.HealthCheckRequest) (*health.HealthCheckResponse, error) {
	h.calls.Add(1)
	return &health.HealthCheckResponse{}, nil
}

func (h *countingHealth) Watch(_ *health.HealthCheckRequest, stream health.Health_WatchServer) error {
	h.calls.Add(1)
	return stream.Send(&health.HealthCheckResponse{})
}

type healthFixture struct {
	health.HealthClient
	handler *countingHealth
	key     string
}

func startHealth(t *testing.T, gateway bool) healthFixture {
	t.Helper()
	return startHealthWithConfig(t, &config.Config{AuthMode: "basic"}, gateway)
}

func startHealthWithConfig(t *testing.T, cfg *config.Config, gateway bool) healthFixture {
	t.Helper()
	s := &Server{cfg: cfg, gatewayKey: newGatewayKey()}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(s.grpcOptions()...)
	h := &countingHealth{}
	health.RegisterHealthServer(srv, h)
	errc := startErrors(t, "health")
	go func() {
		if err := srv.Serve(lis); err != nil && err != grpc.ErrServerStopped {
			errc <- err
		}
	}()
	t.Cleanup(srv.Stop)
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if gateway {
		opts = s.gatewayOptions(opts)
	}
	conn, err := grpc.NewClient(lis.Addr().String(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return healthFixture{health.NewHealthClient(conn), h, string(s.gatewayKey)}
}

func (f healthFixture) expect(t *testing.T, streaming bool, want codes.Code, pairs ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, pairs...)
	req := &health.HealthCheckRequest{}
	var err error
	before := f.handler.calls.Load()
	if streaming {
		var stream health.Health_WatchClient
		stream, err = f.Watch(ctx, req)
		if err == nil {
			_, err = stream.Recv()
		}
	} else {
		_, err = f.Check(ctx, req)
	}
	if got := status.Code(err); got != want {
		t.Fatalf("expected %v, observed %v", want, got)
	}
	var calls int32
	if want == codes.OK {
		calls = 1
	}
	if got := f.handler.calls.Load() - before; got != calls {
		t.Fatalf("handler calls = %d, want %d", got, calls)
	}
}

func TestUnaryRequiresGateway(t *testing.T) {
	startHealth(t, false).expect(t, false, codes.Unauthenticated)
}

func TestStreamRequiresGateway(t *testing.T) {
	startHealth(t, false).expect(t, true, codes.Unauthenticated)
}

func TestInvalidGatewayKey(t *testing.T) {
	f := startHealth(t, false)
	key := f.key
	if len(key) <= 8 {
		t.Fatal("gateway key is too short for prefix checks")
	}
	last := "0"
	if strings.HasSuffix(key, last) {
		last = "1"
	}
	tests := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"filler", strings.Repeat("x", len(key))},
		{"last character changed", key[:len(key)-1] + last},
		{"first eight characters padded", key[:8] + strings.Repeat("x", len(key)-8)},
		{"one extra character", key + "0"},
		{"upper case", strings.ToUpper(key)},
		{"first character only", key[:1]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.expect(t, false, codes.Unauthenticated, gatewayHeader, tt.value)
			f.expect(t, true, codes.Unauthenticated, gatewayHeader, tt.value)
		})
	}
}

func TestGatewayCalls(t *testing.T) {
	f := startHealth(t, true)
	f.expect(t, false, codes.OK)
	f.expect(t, true, codes.OK)
}

func TestAuthModes(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
		want codes.Code
	}{
		{"dev mode is open", &config.Config{AuthMode: config.AuthModeDev}, codes.OK},
		{"unknown mode", &config.Config{AuthMode: "unknown"}, codes.Unauthenticated},
		{"empty mode", &config.Config{AuthMode: ""}, codes.Unauthenticated},
		{"oidc mode", &config.Config{AuthMode: "oidc"}, codes.Unauthenticated},
		{"DevMode set is checked", &config.Config{AuthMode: "basic", DevMode: true}, codes.Unauthenticated},
		{"mode letter case is checked", &config.Config{AuthMode: "Dev"}, codes.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := startHealthWithConfig(t, tt.cfg, false)
			f.expect(t, false, tt.want)
			f.expect(t, true, tt.want)
			f = startHealthWithConfig(t, tt.cfg, true)
			f.expect(t, false, codes.OK)
			f.expect(t, true, codes.OK)
		})
	}
}

func TestDuplicateGatewayKey(t *testing.T) {
	f := startHealth(t, true)
	f.expect(t, false, codes.Unauthenticated, gatewayHeader, f.key)
}

func TestBasicGateway(t *testing.T) {
	s, addr := startConsole(t)
	checkReflection(t, addr)
	httpAddr := freeAddress(t)
	errc := startErrors(t, "HTTP")
	go func() {
		if err := s.StartHTTP(httpAddr, addr); err != nil && err != http.ErrServerClosed {
			errc <- err
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	base := "http://" + httpAddr + "/api/v1/"
	var resp *http.Response
	for {
		resp, err = client.Get(base + "models")
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	checkHTTP(t, resp, http.StatusUnauthorized)
	body := strings.NewReader(`{"username":"tester","password":"example"}`)
	resp, err = client.Post(base+"auth/login", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, resp, http.StatusOK)
	resp, err = client.Get(base + "models")
	if err != nil {
		t.Fatal(err)
	}
	checkHTTP(t, resp, http.StatusOK)
}

func checkHTTP(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s: got %d, want %d", resp.Request.URL.Path, resp.StatusCode, want)
	}
}
