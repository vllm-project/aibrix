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
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/trace"
	v1 "k8s.io/api/core/v1"
)

func TestCheckRPM(t *testing.T) {
	t.Run("get failure returns internal server error", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(0), errors.New("redis down")).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkRPM(context.Background(), "alice", 10)

		assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, code)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "fail to get RPM for user: alice")
		rl.AssertExpectations(t)
	})

	t.Run("exceeding limit returns too many requests", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(10), nil).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkRPM(context.Background(), "alice", 10)

		assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, code)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "has exceeded RPM")
		rl.AssertExpectations(t)
	})

	t.Run("below limit returns ok", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(9), nil).Once()

		s := &Server{ratelimiter: rl}
		code, err := s.checkRPM(context.Background(), "alice", 10)

		assert.Equal(t, envoyTypePb.StatusCode_OK, code)
		assert.NoError(t, err)
		rl.AssertExpectations(t)
	})
}

func TestIncrRPM(t *testing.T) {
	t.Run("increment failure returns internal server error", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(1)).Return(int64(0), errors.New("redis down")).Once()

		s := &Server{ratelimiter: rl}
		rpm, code, err := s.incrRPM(context.Background(), "alice")

		assert.Equal(t, int64(0), rpm)
		assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, code)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "fail to increment RPM for user: alice")
		rl.AssertExpectations(t)
	})

	t.Run("increment success returns updated rpm", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(1)).Return(int64(7), nil).Once()

		s := &Server{ratelimiter: rl}
		rpm, code, err := s.incrRPM(context.Background(), "alice")

		assert.Equal(t, int64(7), rpm)
		assert.Equal(t, envoyTypePb.StatusCode_OK, code)
		assert.NoError(t, err)
		rl.AssertExpectations(t)
	})
}

func TestCheckLimitsRPMAdmission(t *testing.T) {
	user := utils.User{Name: "alice", Rpm: 1, Tpm: 100}

	t.Run("request within the limit is admitted", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(0), nil).Once()
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(1)).Return(int64(1), nil).Once()
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(0), nil).Once()

		s := &Server{ratelimiter: rl}
		rpm, resp, err := s.checkLimits(context.Background(), user)

		assert.NoError(t, err)
		assert.Nil(t, resp)
		assert.Equal(t, int64(1), rpm)
		rl.AssertExpectations(t)
	})

	t.Run("increment past the limit returns 429 and refunds it", func(t *testing.T) {
		rl := &mockRateLimiter{}
		// Another request incremented the counter after this one read it.
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(0), nil).Once()
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(1)).Return(int64(2), nil).Once()
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(-1)).Return(int64(1), nil).Once()
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(0), nil).Maybe()

		s := &Server{ratelimiter: rl}
		rpm, resp, err := s.checkLimits(context.Background(), user)

		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "has exceeded RPM")
		}
		assert.Equal(t, int64(0), rpm)
		assertRPMExceeded(t, resp)
		rl.AssertExpectations(t)
	})

	t.Run("failed refund still returns 429", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(0), nil).Once()
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(1)).Return(int64(2), nil).Once()
		rl.On("Incr", mock.Anything, "alice_RPM_CURRENT", int64(-1)).Return(int64(0), errors.New("redis down")).Once()
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(0), nil).Maybe()

		s := &Server{ratelimiter: rl}
		rpm, resp, err := s.checkLimits(context.Background(), user)

		assert.Error(t, err)
		assert.Equal(t, int64(0), rpm)
		assertRPMExceeded(t, resp)
		rl.AssertExpectations(t)
	})

	t.Run("request rejected for TPM keeps no RPM slot", func(t *testing.T) {
		redisServer := miniredis.RunT(t)
		redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
		t.Cleanup(func() { _ = redisClient.Close() })
		rl := ratelimiter.NewRedisAccountRateLimiter("aibrix", redisClient, time.Minute)
		_, err := rl.Incr(context.Background(), "alice_TPM_CURRENT", user.Tpm)
		require.NoError(t, err)
		s := &Server{ratelimiter: rl}

		for range 3 {
			rpm, resp, err := s.checkLimits(context.Background(), user)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "has exceeded TPM")
			}
			assert.Equal(t, int64(0), rpm)
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
			assert.Contains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
			if assert.NotEmpty(t, imm.GetHeaders().GetSetHeaders()) {
				assert.Equal(t, HeaderErrorTPMExceeded, imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
				assert.Equal(t, "true", string(imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetRawValue()))
			}
		}
		usage, err := rl.Get(context.Background(), "alice_RPM_CURRENT")
		require.NoError(t, err)
		assert.Equal(t, int64(0), usage, "a request rejected for TPM must not use up the user's RPM")
	})

	t.Run("TPM read failure takes no RPM slot", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(0), nil).Once()
		rl.On("Get", mock.Anything, "alice_TPM_CURRENT").Return(int64(0), errors.New("redis down")).Once()

		s := &Server{ratelimiter: rl}
		rpm, resp, err := s.checkLimits(context.Background(), user)

		assert.Error(t, err)
		assert.Equal(t, int64(0), rpm)
		require.NotNil(t, resp.GetImmediateResponse())
		assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, resp.GetImmediateResponse().GetStatus().GetCode())
		rl.AssertExpectations(t)
		rl.AssertNotCalled(t, "Incr", mock.Anything, "alice_RPM_CURRENT", int64(1))
	})

	t.Run("request already over RPM is told so", func(t *testing.T) {
		rl := &mockRateLimiter{}
		rl.On("Get", mock.Anything, "alice_RPM_CURRENT").Return(int64(1), nil).Once()

		s := &Server{ratelimiter: rl}
		_, resp, err := s.checkLimits(context.Background(), user)

		assert.Error(t, err)
		assertRPMExceeded(t, resp)
		rl.AssertExpectations(t)
	})

	// A failed counter read is an outage, not a rate limit: the client must not
	// be told it exceeded a limit, or it may back off as if it had.
	for _, tt := range []struct {
		name       string
		failKey    string
		wantHeader string
	}{
		{name: "RPM", failKey: "alice_RPM_CURRENT", wantHeader: HeaderErrorGetRPM},
		{name: "TPM", failKey: "alice_TPM_CURRENT", wantHeader: HeaderErrorGetTPM},
	} {
		t.Run(tt.name+" read failure is not reported as over the limit", func(t *testing.T) {
			rl := &mockRateLimiter{}
			for _, key := range []string{"alice_RPM_CURRENT", "alice_TPM_CURRENT"} {
				if key == tt.failKey {
					rl.On("Get", mock.Anything, key).Return(int64(0), errors.New("redis down")).Maybe()
				} else {
					rl.On("Get", mock.Anything, key).Return(int64(0), nil).Maybe()
				}
			}

			s := &Server{ratelimiter: rl}
			_, resp, err := s.checkLimits(context.Background(), user)

			assert.Error(t, err)
			imm := resp.GetImmediateResponse()
			require.NotNil(t, imm)
			assert.Equal(t, envoyTypePb.StatusCode_InternalServerError, imm.GetStatus().GetCode())
			assert.NotContains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
			keys := []string{}
			for _, h := range imm.GetHeaders().GetSetHeaders() {
				keys = append(keys, h.GetHeader().GetKey())
			}
			assert.Contains(t, keys, tt.wantHeader)
			assert.NotContains(t, keys, HeaderErrorRPMExceeded)
			assert.NotContains(t, keys, HeaderErrorTPMExceeded)
			rl.AssertNotCalled(t, "Incr", mock.Anything, "alice_RPM_CURRENT", int64(1))
		})
	}

	t.Run("concurrent requests admit no more than the limit", func(t *testing.T) {
		redisServer := miniredis.RunT(t)
		redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
		t.Cleanup(func() { _ = redisClient.Close() })

		const callers = 4
		rl := &rpmReadBarrier{RateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix", redisClient, time.Minute)}
		rl.reads.Add(callers)
		s := &Server{ratelimiter: rl}

		var admitted, rejected atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, resp, err := s.checkLimits(context.Background(), user)
				switch {
				case err == nil && resp == nil:
					admitted.Add(1)
				case resp.GetImmediateResponse().GetStatus().GetCode() == envoyTypePb.StatusCode_TooManyRequests:
					rejected.Add(1)
				}
			}()
		}
		wg.Wait()

		assert.Equal(t, int32(1), admitted.Load())
		assert.Equal(t, int32(callers-1), rejected.Load())
		usage, err := rl.RateLimiter.Get(context.Background(), "alice_RPM_CURRENT")
		require.NoError(t, err)
		assert.Equal(t, int64(1), usage)
	})
}

func assertRPMExceeded(t *testing.T, resp *extProcPb.ProcessingResponse) {
	t.Helper()
	if !assert.NotNil(t, resp) {
		return
	}
	imm := resp.GetImmediateResponse()
	require.NotNil(t, imm)
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
	assert.Contains(t, imm.GetBody(), ErrorCodeRateLimitExceeded)
	if assert.NotEmpty(t, imm.GetHeaders().GetSetHeaders()) {
		assert.Equal(t, HeaderErrorRPMExceeded, imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetKey())
		assert.Equal(t, "true", string(imm.GetHeaders().GetSetHeaders()[0].GetHeader().GetRawValue()))
	}
}

// rpmReadBarrier holds every RPM read until all callers have read, so all of them
// pass the pre-check before any of them increments the counter.
type rpmReadBarrier struct {
	ratelimiter.RateLimiter
	reads sync.WaitGroup
}

func (l *rpmReadBarrier) Get(ctx context.Context, key string) (int64, error) {
	v, err := l.RateLimiter.Get(ctx, key)
	if strings.HasSuffix(key, "_RPM_CURRENT") {
		l.reads.Done()
		l.reads.Wait()
	}
	return v, err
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

func TestApplyDefaultUserLimits(t *testing.T) {
	tests := []struct {
		name    string
		user    utils.User
		wantRPM int64
		wantTPM int64
	}{
		{
			name:    "no stored limits",
			user:    utils.User{Name: "alice"},
			wantRPM: int64(DefaultRPM),
			wantTPM: int64(DefaultRPM) * int64(DefaultTPMMultiplier),
		},
		{
			name:    "rpm only",
			user:    utils.User{Name: "bob", Rpm: 10},
			wantRPM: 10,
			wantTPM: 10 * int64(DefaultTPMMultiplier),
		},
		{
			name:    "tpm only",
			user:    utils.User{Name: "carol", Tpm: 500},
			wantRPM: int64(DefaultRPM),
			wantTPM: 500,
		},
		{
			name:    "explicit limits",
			user:    utils.User{Name: "dave", Rpm: 5, Tpm: 2000},
			wantRPM: 5,
			wantTPM: 2000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyDefaultUserLimits(tt.user)
			assert.EqualValues(t, tt.wantRPM, got.Rpm)
			assert.EqualValues(t, tt.wantTPM, got.Tpm)
		})
	}
}

// TestResolveUserForRequestAppliesDefaultLimits is the end-to-end regression:
// the user record has no rpm or tpm, but the resolved user must carry the
// quotas checkLimits enforces, so the streaming validator rejects a request
// that would never report usage.
func TestResolveUserForRequestAppliesDefaultLimits(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	require.NoError(t, client.Ping(ctx).Err())

	require.NoError(t, utils.SetUser(ctx, utils.User{Name: "alice"}, client))

	server := &Server{
		redisClient: client,
		ratelimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_default_limits_test", client, time.Minute),
	}

	user, rpm, errRes := server.resolveUserForRequest(ctx, "req", "alice")
	require.Nil(t, errRes)
	assert.EqualValues(t, DefaultRPM, user.Rpm)
	assert.EqualValues(t, DefaultRPM*DefaultTPMMultiplier, user.Tpm)
	assert.EqualValues(t, 1, rpm)

	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	_, _, errRes = validateChatRequest("req", PathChatCompletions, body, user)
	require.NotNil(t, errRes)
	assert.Equal(t, envoyTypePb.StatusCode_BadRequest, errRes.GetImmediateResponse().GetStatus().GetCode())
}

// Users whose stored record omits tpm are still subject to the default TPM.
// The request-body validation must see that effective limit, otherwise a
// stream without stream_options.include_usage is accepted and never metered.
func TestDefaultTPMRequiresStreamUsage(t *testing.T) {
	user := applyDefaultUserLimits(utils.User{Name: "alice"})
	require.Positive(t, user.Tpm)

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

			assert.Same(t, redisClient, server.redisClient)
			assert.Equal(t, tt.disableRateLimiting, server.disableRateLimiting)
			_, routingAvailable := server.routerManager.Validate("least-request")
			assert.True(t, routingAvailable)

			userUsage, err := server.ratelimiter.Incr(context.Background(), "user_RPM_CURRENT", 1)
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

	resp, user, rpm, routingCtx, _ := server.HandleRequestHeaders(
		context.Background(), "request-1", trace.SpanFromContext(context.Background()), req,
	)

	require.NotNil(t, resp.GetRequestHeaders())
	assert.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, utils.User{}, user)
	assert.Zero(t, rpm)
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

func TestRPMRefundOnBodyRejection(t *testing.T) {
	for _, scenario := range []string{"model RPS", "no ready pod", "success", "not charged"} {
		t.Run(scenario, func(t *testing.T) {
			mr := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = rdb.Close() })
			ctx := context.Background()
			require.NoError(t, utils.SetUser(ctx, utils.User{Name: "alice", Rpm: 1, Tpm: 10000}, rdb))
			require.NoError(t, utils.SetUser(ctx, utils.User{Name: "default"}, rdb))
			pod := makePDInflightTestPod("pod-a", "", "", "1.2.3.4", "8000", nil)
			pod.Annotations = map[string]string{constants.ModelAnnoConfig: `{"defaultProfile":"default","profiles":{"default":{"requestsPerSecond":1}}}`}
			c := &MockCache{Cache: cache.NewForTest()}
			c.On("HasModel", "test-model").Return(true)
			list := c.On("ListPodsByModel", "test-model").Return(&utils.PodArray{Pods: []*v1.Pod{pod}}, nil)
			c.On("AddRequestCount", mock.Anything, mock.Anything, mock.Anything).Return(int64(1))
			s := &Server{cache: c, redisClient: rdb,
				ratelimiter:      ratelimiter.NewRedisAccountRateLimiter("aibrix", rdb, time.Minute),
				modelRateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_model", rdb, time.Second)}

			var rc *types.RoutingContext
			var u utils.User
			start := func(user string) bool {
				h := &configPb.HeaderMap{Headers: []*configPb.HeaderValue{
					{Key: pathKey, RawValue: []byte(PathChatCompletions)}, {Key: userKey, RawValue: []byte(user)}}}
				req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcPb.HttpHeaders{Headers: h}}}
				resp, userInfo, _, routingCtx, _ := s.HandleRequestHeaders(ctx, "req", trace.SpanFromContext(ctx), req)
				rc, u = routingCtx, userInfo
				return resp.GetImmediateResponse() == nil
			}
			finish := func(payload string) int {
				req := &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: []byte(payload), EndOfStream: true}}}
				resp, _, _, _ := s.HandleRequestBody(ctx, rc, "req", req, u)
				if im := resp.GetImmediateResponse(); im != nil {
					return int(im.GetStatus().GetCode())
				}
				return 200
			}
			const valid = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
			send := func(user, payload string) int {
				if !start(user) {
					return -1
				}
				return finish(payload)
			}
			check := func(user, want string) {
				t.Helper()
				got, _ := mr.Get("aibrix:" + user + "_RPM_CURRENT:60000:counter")
				require.Equal(t, want, got)
			}

			switch scenario {
			case "model RPS":
				require.Equal(t, 200, send("", valid))
				require.Equal(t, 429, send("alice", valid))
				check("alice", "0")
				mr.FastForward(time.Second)
				require.Equal(t, 200, send("alice", valid))
			case "no ready pod":
				pod.Status.Conditions[0].Status = v1.ConditionFalse
				require.True(t, start("alice"))
				require.Equal(t, 503, finish(valid))
				check("alice", "0")
				require.NoError(t, mr.Set("aibrix:alice_RPM_CURRENT:60000:counter", "1"))
				require.Equal(t, 503, finish(valid))
				check("alice", "1") // No double refund.
				mr.Del("aibrix:alice_RPM_CURRENT:60000:counter")
				pod.Status.Conditions[0].Status = v1.ConditionTrue
				list.ReturnArguments[0] = &utils.PodArray{Pods: []*v1.Pod{pod}}
				require.Equal(t, 200, send("alice", valid))
				check("alice", "1")
			case "success":
				require.Equal(t, 200, send("alice", valid))
				require.Equal(t, 400, finish("{"))
				mr.FastForward(time.Second)
				require.False(t, start("alice"))
				check("alice", "1")
			case "not charged":
				require.Equal(t, 400, send("default", "{"))
				check("default", "0")
				require.True(t, start("default"))
				mr.FastForward(time.Minute)
				require.Equal(t, 400, finish("{"))
				check("default", "")

				rc = types.NewRoutingContext(ctx, "", "", "", "req", "alice")
				rc.ReqPath = PathChatCompletions
				u = utils.User{Name: "alice"}
				require.Equal(t, 400, finish("{"))
				check("alice", "")
				require.NoError(t, mr.Set("aibrix:alice_RPM_CURRENT:60000:counter", "1"))
				require.Equal(t, 400, finish("{"))
				check("alice", "1")

				s.disableRateLimiting = true
				require.Equal(t, 400, send("alice", "{"))
				check("alice", "1")
				s.redisClient, s.ratelimiter = nil, nil
				s.disableRateLimiting = false
				u = utils.User{}
				require.Equal(t, 400, finish("{"))
				u = utils.User{Name: "alice"}
				require.Equal(t, 400, finish("{"))
			}
		})
	}
}
