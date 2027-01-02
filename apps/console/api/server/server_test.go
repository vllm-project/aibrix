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
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/vllm-project/aibrix/apps/console/api/config"
	pb "github.com/vllm-project/aibrix/apps/console/api/gen/console/v1"
	"github.com/vllm-project/aibrix/apps/console/api/middleware"
)

// metadataRecorder is a JobService that hands out the metadata of each GetJob call.
type metadataRecorder struct {
	pb.UnimplementedJobServiceServer
	received chan metadata.MD
}

func (r *metadataRecorder) GetJob(ctx context.Context, _ *pb.GetJobRequest) (*pb.Job, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	r.received <- md
	return &pb.Job{}, nil
}

// TestStartHTTPGatewayMetadata sends HTTP requests to the gateway and checks
// the metadata that arrives at the gRPC server behind it.
func TestStartHTTPGatewayMetadata(t *testing.T) {
	grpcListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	recorder := &metadataRecorder{received: make(chan metadata.MD, 1)}
	grpcServer := grpc.NewServer()
	pb.RegisterJobServiceServer(grpcServer, recorder)
	go func() { _ = grpcServer.Serve(grpcListener) }()
	defer grpcServer.Stop()

	// Dev mode signs every request in as DevUserEmail with the ID "dev-user".
	auth, err := middleware.NewAuthMiddleware(middleware.AuthConfig{
		Mode:          config.AuthModeDev,
		SessionSecret: "test",
		DevUserEmail:  "user@example.com",
	})
	require.NoError(t, err)

	// StartHTTP takes an address, not a listener, so pick a free port first.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpAddr := free.Addr().String()
	require.NoError(t, free.Close())

	s := &Server{cfg: &config.Config{}, auth: auth}
	stopped := make(chan error, 1)
	go func() { stopped <- s.StartHTTP(httpAddr, grpcListener.Addr().String()) }()
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + httpAddr + "/api/v1/health")
		if err != nil {
			return false
		}
		return resp.Body.Close() == nil && resp.StatusCode == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond)
	defer func() {
		assert.NoError(t, s.httpServer.Close())
		assert.ErrorIs(t, <-stopped, http.ErrServerClosed)
	}()

	const includeDeployment = "x-aibrix-include-deployment"
	tests := []struct {
		name   string
		query  string
		header http.Header
		want   metadata.MD // in addition to the identity of the signed-in user
	}{
		{
			name: "no extra header",
			want: metadata.MD{includeDeployment: nil},
		},
		{
			name: "client identity is dropped",
			header: http.Header{
				"Grpc-Metadata-X-Aibrix-User-Email": {"other@example.com"},
				"Grpc-Metadata-X-Aibrix-User-Id":    {"other"},
			},
		},
		{
			name: "client identity in lower case is dropped",
			header: http.Header{
				"grpc-metadata-x-aibrix-user-email": {"other@example.com"},
				"grpc-metadata-x-aibrix-user-id":    {"other"},
			},
		},
		{
			name:   "repeated client identity is dropped",
			header: http.Header{"Grpc-Metadata-X-Aibrix-User-Email": {"", "other@example.com"}},
		},
		{
			name:  "include_deployment query is forwarded",
			query: "?include_deployment=true",
			want:  metadata.MD{includeDeployment: {"true"}},
		},
		{
			name:   "include_deployment header is dropped",
			header: http.Header{"Grpc-Metadata-X-Aibrix-Include-Deployment": {"true"}},
			want:   metadata.MD{includeDeployment: nil},
		},
		{
			name: "other headers are forwarded",
			header: http.Header{
				"Authorization":            {"Bearer test"},
				"Grpc-Metadata-X-Trace-Id": {"a", "b"},
			},
			want: metadata.MD{
				"authorization":             {"Bearer test"},
				"grpcgateway-authorization": {"Bearer test"},
				"x-trace-id":                {"a", "b"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+httpAddr+"/api/v1/jobs/job-1"+tt.query, nil)
			require.NoError(t, err)
			if tt.header != nil {
				req.Header = tt.header // assigned directly, so names are sent as written
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)

			got := <-recorder.received
			assert.Equal(t, []string{"user@example.com"}, got.Get(middleware.MetadataUserEmail))
			assert.Equal(t, []string{"dev-user"}, got.Get(middleware.MetadataUserID))
			for key, values := range tt.want {
				assert.Equal(t, values, got.Get(key), key)
			}
		})
	}
}
