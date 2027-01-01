/*
Copyright 2024 The Aibrix Team.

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
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

func TestLegacyUserRequestLimitIgnored(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, mr.Set("aibrix-users/alice", `{"name":"alice","rpm":1}`))
	server := &Server{
		redisClients: utils.NewDirectRedisClients(client),
		ratelimiter:  ratelimiter.NewRedisAccountRateLimiter("aibrix", client, time.Minute),
	}
	req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extProcPb.HttpHeaders{Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
			{Key: userKey, RawValue: []byte("alice")},
			{Key: pathKey, RawValue: []byte(PathChatCompletions)},
		}}},
	}}
	for range 2 {
		resp, user, _, _, _ := server.HandleRequestHeaders(ctx, "req", trace.SpanFromContext(ctx), req)
		require.Nil(t, resp.GetImmediateResponse())
		assert.EqualValues(t, 100_000, user.Tpm)
	}
	assert.Equal(t, []string{"aibrix-users/alice"}, mr.Keys())
}

func TestResolveUserForRequestDefaultsNegativeTPM(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	// SetUser rejects negative limits, so seed the invalid record directly.
	require.NoError(t, mr.Set("aibrix-users/alice", `{"name":"alice","tpm":-1}`))
	server := &Server{
		redisClients: utils.NewDirectRedisClients(client),
		ratelimiter:  ratelimiter.NewRedisAccountRateLimiter("aibrix", client, time.Minute),
	}

	user, resp := server.resolveUserForRequest(context.Background(), "req", "alice")
	require.Nil(t, resp)
	assert.EqualValues(t, DefaultTPM, user.Tpm)
}

func TestResolveUserForRequestTPMErrors(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, utils.SetUser(ctx, utils.User{Name: "alice", Tpm: 100}, client))
	for _, tt := range []struct {
		name   string
		usage  int64
		err    error
		status envoyTypePb.StatusCode
		header string
	}{
		{"at limit", 100, nil, envoyTypePb.StatusCode_TooManyRequests, HeaderErrorTPMExceeded},
		{"read failure", 0, errors.New("redis down"), envoyTypePb.StatusCode_InternalServerError, HeaderErrorGetTPM},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rl := &mockRateLimiter{}
			rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(tt.usage, tt.err).Once()
			s := &Server{redisClients: utils.NewDirectRedisClients(client), ratelimiter: rl}
			_, resp := s.resolveUserForRequest(ctx, "req", "alice")
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, tt.status, imm.GetStatus().GetCode())
			headers := imm.GetHeaders().GetSetHeaders()
			require.NotEmpty(t, headers)
			assert.Equal(t, tt.header, headers[0].GetHeader().GetKey())
			assert.Equal(t, "true", string(headers[0].GetHeader().GetRawValue()))
			if tt.err != nil {
				assert.NotContains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
			} else {
				assert.Contains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
			}
			rl.AssertExpectations(t)
		})
	}
}

func TestCheckTPM(t *testing.T) {
	t.Run("get failure returns internal server error", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(0), errors.New("redis down")).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkTPM(context.Background(), "alice", 100)

		assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, code)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "fail to get TPM for user: alice")
		rl.AssertExpectations(t)
	})

	t.Run("exceeding limit returns too many requests", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(100), nil).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkTPM(context.Background(), "alice", 100)

		assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, code)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "has exceeded TPM")
		rl.AssertExpectations(t)
	})

	t.Run("below limit returns ok", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(99), nil).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkTPM(context.Background(), "alice", 100)

		assert.Equal(t, envoyTypePb.StatusCode_OK, code)
		assert.NoError(t, err)
		rl.AssertExpectations(t)
	})
}

func TestEnforceModelRPS(t *testing.T) {
	t.Run("nil config profile skips check", func(t *testing.T) {
		rl := &mockRateLimiter{}
		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		assert.Nil(t, resp)
		rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("non-positive rps skips check", func(t *testing.T) {
		rl := &mockRateLimiter{}
		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 0}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		assert.Nil(t, resp)
		rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("negative rps skips check", func(t *testing.T) {
		rl := &mockRateLimiter{}
		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: -1}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		assert.Nil(t, resp)
		rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("incr failure returns 500 with incr header", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(1)).Return(int64(0), errors.New("redis down")).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		if assert.NotNil(t, resp) {
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, imm.GetStatus().GetCode())
			assert.Contains(t, imm.GetBody(), "fail to increment RPS for model: llama")
			if assert.NotEmpty(t, imm.GetHeaders().GetSetHeaders()) {
				assert.Equal(t, HeaderErrorIncrModelRPS, imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
				assert.Equal(t, "true", string(imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetRawValue()))
			}
		}
		rl.AssertExpectations(t)
	})

	t.Run("exceeding limit returns 429 and refunds the rejected increment", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(1)).Return(int64(3), nil).Once()
		// The overflowing increment never admitted a request, so it must be refunded
		// immediately -- not left for HandleRequestBody's needsRollback defer, which is
		// never registered because this call returns before reaching it (see
		// TestHandleRequestBody in gateway_req_body_test.go for the end-to-end case).
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(-1)).Return(int64(2), nil).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		if assert.NotNil(t, resp) {
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
			assert.Contains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
			assert.Contains(t, imm.GetBody(), "model: llama has exceeded RPS: 2")
			if assert.NotEmpty(t, imm.GetHeaders().GetSetHeaders()) {
				assert.Equal(t, HeaderErrorModelRPSExceeded, imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
				assert.Equal(t, "true", string(imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetRawValue()))
			}
		}
		rl.AssertExpectations(t)
	})

	t.Run("exceeding limit still returns 429 even if the refund itself fails", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(1)).Return(int64(3), nil).Once()
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(-1)).Return(int64(0), errors.New("redis down")).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		if assert.NotNil(t, resp) {
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
		}
		rl.AssertExpectations(t)
	})

	t.Run("below limit increments and returns nil", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(1)).Return(int64(2), nil).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		assert.Nil(t, resp)
		rl.AssertExpectations(t)
	})

	t.Run("profile name selects the profile's counter", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT:batch", int64(1)).Return(int64(3), nil).Once()
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT:batch", int64(-1)).Return(int64(2), nil).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{ProfileName: "batch", RequestsPerSecond: 2}}

		resp := s.enforceModelRPS(context.Background(), "llama", rc)
		assert.NotNil(t, resp)
		rl.AssertExpectations(t)
	})
}

// TestEnforceModelRPS_RejectDoesNotPostponeNextWindow is the end-to-end regression test for
// the TTL bug: a 429 inside a window (here 2s, the kind of long window
// requestsPerSecondPerReplica can produce for sub-1 rps limits, see rpsToLimitWindow) must
// not push that window's expiry back out. If it did, a client that retries immediately after
// being rejected would keep the model rate-limited long after the window should have reset.
func TestEnforceModelRPS_RejectDoesNotPostponeNextWindow(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	s := &Server{modelRateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_model_test", client, time.Second)}
	rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 1, RateWindowSeconds: 2}}

	require.Nil(t, s.enforceModelRPS(context.Background(), "m", rc), "first request should be admitted")

	mr.FastForward(500 * time.Millisecond)
	resp := s.enforceModelRPS(context.Background(), "m", rc)
	require.NotNil(t, resp, "immediate retry should be rejected by the still-open window")

	// Advance to just past the *original* 2-second window. If the reject above had reset the
	// TTL, the window would still be open here and this request would also be rejected.
	mr.FastForward(1600 * time.Millisecond)
	assert.Nil(t, s.enforceModelRPS(context.Background(), "m", rc),
		"the original window must have expired on schedule despite the earlier reject")
}

func TestDecrModelRPS(t *testing.T) {
	t.Run("nil config profile skips decrement", func(t *testing.T) {
		rl := &mockRateLimiter{}
		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{}

		s.decrModelRPS(context.Background(), "llama", rc)
		rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("non-positive rps skips decrement", func(t *testing.T) {
		rl := &mockRateLimiter{}
		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 0}}

		s.decrModelRPS(context.Background(), "llama", rc)
		rl.AssertNotCalled(t, "Incr", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("decrement calls incr with -1", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(-1)).Return(int64(0), nil).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		s.decrModelRPS(context.Background(), "llama", rc)
		rl.AssertExpectations(t)
	})

	t.Run("decrement uses the profile's counter", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT:batch", int64(-1)).Return(int64(0), nil).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{ProfileName: "batch", RequestsPerSecond: 2}}

		s.decrModelRPS(context.Background(), "llama", rc)
		rl.AssertExpectations(t)
	})

	t.Run("decrement failure is logged and does not panic", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "llama_MODEL_RPS_CURRENT", int64(-1)).Return(int64(0), errors.New("redis down")).Once()

		s := &Server{modelRateLimiter: rl}
		rc := &types.RoutingContext{ConfigProfile: &types.ResolvedConfigProfile{RequestsPerSecond: 2}}

		s.decrModelRPS(context.Background(), "llama", rc)
		rl.AssertExpectations(t)
	})
}

// The resolved user must carry the effective TPM limit into streaming validation.
func TestDefaultTPMRequiresStreamUsage(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, client.Ping(ctx).Err())

	require.NoError(t, utils.SetUser(ctx, utils.User{Name: "alice"}, client))

	server := &Server{
		redisClients: utils.NewDirectRedisClients(client),
		ratelimiter:  ratelimiter.NewRedisAccountRateLimiter("aibrix_default_limits_test", client, time.Minute),
	}

	user, errRes := server.resolveUserForRequest(ctx, "req", "alice")
	require.Nil(t, errRes)
	assert.EqualValues(t, 100_000, user.Tpm)

	t.Run("chat completions", func(t *testing.T) {
		body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		_, _, errRes := validateChatRequest("req", PathChatCompletions, body, user)
		require.NotNil(t, errRes)
		assert.Equal(t, envoyTypePb.StatusCode_BadRequest, errRes.GetImmediateResponse().GetStatus().GetCode())
		assert.Equal(t, HeaderErrorStreamOptionsIncludeUsage, errRes.GetImmediateResponse().GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
	})

	t.Run("completions", func(t *testing.T) {
		body := []byte(`{"model":"m","stream":true,"prompt":"hi"}`)
		_, _, errRes := validateCompletionRequest("req", body, user)
		require.NotNil(t, errRes)
		assert.Equal(t, envoyTypePb.StatusCode_BadRequest, errRes.GetImmediateResponse().GetStatus().GetCode())
		assert.Equal(t, HeaderErrorStreamOptionsIncludeUsage, errRes.GetImmediateResponse().GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
	})
}

func TestRpsToLimitWindow(t *testing.T) {
	tests := []struct {
		name          string
		rps           float64
		wantLimit     int64
		wantWindowSec int64
	}{
		{"zero disables", 0, 0, 0},
		{"negative disables", -5, 0, 0},
		{"rps at or above 1 uses a 1s window", 5, 5, 1},
		{"exactly 1 rps uses a 1s window", 1, 1, 1},
		{"1.6 rps floors down to 1 request per second, never up to 2", 1.6, 1, 1},
		{"0.18 rps ceils to 1 request every 6s, never the faster every-5s", 0.18, 1, 6},
		{"0.5 rps ceils to 1 request every 2s", 0.5, 1, 2},
		{"0.99 rps ceils to 1 request every 2s, never the faster every-1s", 0.99, 1, 2},
		{"tiny rps clamps to the max window", 0.0001, 1, maxRateWindowSeconds},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, window := rpsToLimitWindow(tt.rps)
			assert.Equal(t, tt.wantLimit, limit)
			assert.Equal(t, tt.wantWindowSec, window)
		})
	}
}

// podWithReplicaRPS returns a pod whose model.aibrix.ai/config annotation sets
// requestsPerSecondPerReplica on its default profile.
func podWithReplicaRPS(name string, rps float64) *v1.Pod {
	return podWithReplicaLimits(name, rps, 0)
}

func TestApplyConfigProfile_FractionalModelReplicaRPS(t *testing.T) {
	// 0.18 replica rps * 1 routable replica = 0.18 aggregate rps -> 1 request every 6s
	// (ceil, not floor, so the derived rate never exceeds the configured 0.18 rps).
	pods := []*v1.Pod{podWithReplicaRPS("a", 0.18)}
	routingCtx := &types.RoutingContext{}

	applyConfigProfile(routingCtx, pods)

	assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
	assert.Equal(t, int64(6), routingCtx.ConfigProfile.RateWindowSeconds)
	assert.Equal(t, string(routing.RouterLeastRequest), routingCtx.ConfigProfile.RoutingStrategy)
}

func TestApplyConfigProfile_IntegerModelReplicaRPSUnchanged(t *testing.T) {
	// 5 replica rps * 2 routable replicas = 10 aggregate rps, still a 1s window.
	pods := []*v1.Pod{podWithReplicaRPS("a", 5), podWithReplicaRPS("b", 5)}
	routingCtx := &types.RoutingContext{}

	applyConfigProfile(routingCtx, pods)

	assert.Equal(t, int64(10), routingCtx.ConfigProfile.RequestsPerSecond)
	assert.Equal(t, int64(1), routingCtx.ConfigProfile.RateWindowSeconds)
}

// TestModelReplicaRPS_Half_AllowsOneRequestEveryTwoSeconds exercises the full
// requestsPerSecondPerReplica=0.5 path end to end against a real (miniredis-backed) rate
// limiter: applyConfigProfile resolves it to "1 request per 2s", and enforceModelRPS should
// then admit one request, reject an immediate second one, and admit a third only once the
// 2-second window has actually elapsed.
func TestModelReplicaRPS_Half_AllowsOneRequestEveryTwoSeconds(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	pods := []*v1.Pod{podWithReplicaRPS("a", 0.5)}
	routingCtx := &types.RoutingContext{}
	applyConfigProfile(routingCtx, pods)
	require.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
	require.Equal(t, int64(2), routingCtx.ConfigProfile.RateWindowSeconds)

	s := &Server{modelRateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_model_test", client, time.Second)}
	ctx := context.Background()
	const model = "half-rps-model"

	assert.Nil(t, s.enforceModelRPS(ctx, model, routingCtx), "first request in the window should be allowed")

	resp := s.enforceModelRPS(ctx, model, routingCtx)
	if assert.NotNil(t, resp, "a second request within the same 2s window should be rejected") {
		imm := resp.GetImmediateResponse()
		require.NotNil(t, imm)
		assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
	}

	// miniredis TTLs advance only when its clock is fast-forwarded.
	mr.FastForward(2100 * time.Millisecond)
	assert.Nil(t, s.enforceModelRPS(ctx, model, routingCtx), "a request after the 2s window elapses should be allowed again")
}

func TestNewServerWithOptionsConfiguresRateLimiting(t *testing.T) {
	for _, tt := range []struct {
		name                string
		disableRateLimiting bool
		wantUsage           int64
		wantKeys            int
	}{
		{name: "enabled by default", wantUsage: 1, wantKeys: 2},
		{name: "disabled", disableRateLimiting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			redisServer := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			t.Cleanup(func() { _ = redisClient.Close() })

			server := NewServerWithOptions(redisClient, nil, nil, ServerOptions{
				Cache:               &MockCache{},
				DisableRateLimiting: tt.disableRateLimiting,
			})
			t.Cleanup(server.Shutdown)

			assert.Same(t, redisClient, server.redisClients.Shared())
			assert.Equal(t, tt.disableRateLimiting, server.disableRateLimiting)
			_, routingAvailable := server.routerManager.Validate("least-request")
			assert.True(t, routingAvailable)

			userUsage, err := server.ratelimiter.Incr(context.Background(), "user_TPM_CURRENT", 1)
			require.NoError(t, err)
			modelUsage, err := server.modelRateLimiter.Incr(context.Background(), "model_MODEL_RPS_CURRENT", 1)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUsage, userUsage)
			assert.Equal(t, tt.wantUsage, modelUsage)
			assert.Len(t, redisServer.Keys(), tt.wantKeys)
		})
	}
}

func TestHandleRequestHeadersSkipsUnknownUserWhenRateLimitingDisabled(t *testing.T) {
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	server := NewServerWithOptions(redisClient, nil, nil, ServerOptions{
		Cache:               &MockCache{},
		DisableRateLimiting: true,
	})
	t.Cleanup(server.Shutdown)

	userHeader := &configPb.HeaderValue{Key: userKey, RawValue: []byte("unknown-user")}
	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcPb.HttpHeaders{
				Headers: &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					userHeader,
					{Key: pathKey, RawValue: []byte(PathChatCompletions)},
				}},
			},
		},
	}

	resp, user, _, routingCtx, _ := server.HandleRequestHeaders(
		context.Background(), "request-1", trace.SpanFromContext(context.Background()), req,
	)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, utils.User{}, user)
	require.NotNil(t, routingCtx)
	assert.Nil(t, routingCtx.User)
	assert.Equal(t, "unknown-user", string(userHeader.RawValue))
	assert.Empty(t, redisServer.Keys())
}

func TestRateLimitingDisabledKeepsReplicaInflight(t *testing.T) {
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	mockCache := &MockCache{}
	server := NewServerWithOptions(redisClient, nil, nil, ServerOptions{
		Cache:               mockCache,
		DisableRateLimiting: true,
	})
	t.Cleanup(server.Shutdown)

	pod := podWithReplicaLimits("a", 1, 1)
	routingCtx := types.NewRoutingContext(context.Background(), "", "model", "", "request-1", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	require.NotNil(t, routingCtx.ConfigProfile)
	assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
	assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsInflight)

	assert.Nil(t, server.enforceModelRPS(context.Background(), "model", routingCtx))
	assert.Nil(t, server.enforceModelRPS(context.Background(), "model", routingCtx))
	assert.Empty(t, redisServer.Keys())

	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1)).Return(false, false, nil).Once()
	routingCtx.SetTargetPod(pod)
	resp := server.enforceReplicaInflight(context.Background(), "model", routingCtx)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeReplicaInflightExceeded)
	mockCache.AssertExpectations(t)
}
