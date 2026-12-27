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
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/apps/console/api/config"
)

const gatewayHeader = "x-aibrix-console-gateway"

type gatewayKey string

func newGatewayKey() gatewayKey {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		klog.Fatalf("Failed to initialize gateway credentials: %v", err)
	}
	return gatewayKey(hex.EncodeToString(key[:]))
}

func (k gatewayKey) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{gatewayHeader: string(k)}, nil
}

// The REST gateway uses the console's existing plaintext gRPC transport.
func (k gatewayKey) RequireTransportSecurity() bool { return false }

func (s *Server) gatewayOptions(opts []grpc.DialOption) []grpc.DialOption {
	if s.cfg.AuthMode == config.AuthModeDev {
		return opts
	}
	return append(opts, grpc.WithPerRPCCredentials(s.gatewayKey))
}

func (s *Server) checkGateway(ctx context.Context) error {
	values := metadata.ValueFromIncomingContext(ctx, gatewayHeader)
	// Require one unambiguous value, even when repeated values agree.
	if len(values) != 1 || s.gatewayKey == "" ||
		subtle.ConstantTimeCompare([]byte(values[0]), []byte(s.gatewayKey)) != 1 {
		return status.Error(codes.Unauthenticated, "console gateway credentials required")
	}
	return nil
}

func (s *Server) grpcOptions() []grpc.ServerOption {
	if s.cfg.AuthMode == config.AuthModeDev {
		return nil
	}
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(
			ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler,
		) (any, error) {
			if err := s.checkGateway(ctx); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(
			srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler,
		) error {
			if err := s.checkGateway(stream.Context()); err != nil {
				return err
			}
			return next(srv, stream)
		}),
	}
}
