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

package gateway

import (
	"context"
	"net"
	"testing"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// bodySizeProcessor answers the first ProcessingRequest it receives, so a send
// that the server's MaxRecvMsgSize rejects surfaces as a stream error instead.
type bodySizeProcessor struct {
	extProcPb.UnimplementedExternalProcessorServer
}

func (bodySizeProcessor) Process(stream extProcPb.ExternalProcessor_ProcessServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	return stream.Send(&extProcPb.ProcessingResponse{
		Response: &extProcPb.ProcessingResponse_RequestBody{RequestBody: &extProcPb.BodyResponse{}},
	})
}

// sendBody sends one buffered request body of n bytes to a server whose
// MaxRecvMsgSize is maxRecv and returns the error from the first reply.
func sendBody(t *testing.T, maxRecv, n int) error {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(maxRecv))
	extProcPb.RegisterExternalProcessorServer(srv, bodySizeProcessor{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(1<<30)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := extProcPb.NewExternalProcessorClient(conn).Process(ctx)
	require.NoError(t, err)
	if err := stream.Send(&extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: make([]byte, n), EndOfStream: true},
		},
	}); err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

func TestGRPCMaxRecvMsgSizeAcceptsBodyAtLimit(t *testing.T) {
	for _, limit := range []int{DefaultGRPCMaxBodyBytes, 16 * 1024 * 1024} {
		maxRecv := GRPCMaxRecvMsgSize(limit)
		require.Equal(t, limit+GRPCFramingMarginBytes, maxRecv)

		// A body of exactly the limit is accepted once the margin is added.
		require.NoError(t, sendBody(t, maxRecv, limit), "limit %d", limit)

		// The old setting (receive limit == body limit) rejects the same body:
		// this is the #3703 band, and the margin is what removes it.
		err := sendBody(t, limit, limit)
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "limit %d: %v", limit, err)

		// A message one byte over limit + margin is still rejected.
		over := maxRecv + 1 - framingOverhead(limit)
		err = sendBody(t, maxRecv, over)
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "limit %d body %d: %v", limit, over, err)
	}
}

func TestGRPCMaxRecvMsgSizeDefaultsNonPositive(t *testing.T) {
	require.Equal(t, DefaultGRPCMaxBodyBytes+GRPCFramingMarginBytes, GRPCMaxRecvMsgSize(0))
	require.Equal(t, DefaultGRPCMaxBodyBytes+GRPCFramingMarginBytes, GRPCMaxRecvMsgSize(-1))
}

// framingOverhead is the encoded ProcessingRequest size minus the body size for
// a body of about n bytes, so the over-limit case lands exactly one byte past.
func framingOverhead(n int) int {
	msg := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{Body: make([]byte, n), EndOfStream: true},
		},
	}
	return proto.Size(msg) - n
}
