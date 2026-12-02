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

package ratelimiter

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRedisForTest(t *testing.T) *redis.Client {
	t.Helper()

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
	})
	return client
}

func TestNoopRateLimiter(t *testing.T) {
	rl := NewNoopRateLimiter()

	got, err := rl.Get(context.Background(), "any")
	require.NoError(t, err)
	assert.Equal(t, int64(0), got)

	limit, err := rl.GetLimit(context.Background(), "any")
	require.NoError(t, err)
	assert.Equal(t, int64(9223372036854775807), limit)

	incr, err := rl.Incr(context.Background(), "any", 1)
	require.NoError(t, err)
	assert.Equal(t, int64(0), incr)
}

func TestNewRedisAccountRateLimiter_ClampsWindowToOneSecond(t *testing.T) {
	rl := NewRedisAccountRateLimiter("test", nil, 100*time.Millisecond)
	typed, ok := rl.(*redisRateLimiter)
	require.True(t, ok)
	assert.Equal(t, time.Second, typed.windowSize)
}

func TestRedisRateLimiter_WindowStartsWithFirstWrite(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		counterKey string
		windowSize time.Duration
		override   []time.Duration
		window     time.Duration
	}{
		{
			name:       "model RPS override",
			key:        "model_MODEL_RPS_CURRENT",
			counterKey: "test:model_MODEL_RPS_CURRENT:2000:counter",
			windowSize: time.Second,
			override:   []time.Duration{2 * time.Second},
			window:     2 * time.Second,
		},
		{
			name:       "user RPM default",
			key:        "user_RPM_CURRENT",
			counterKey: "test:user_RPM_CURRENT:60000:counter",
			windowSize: time.Minute,
			window:     time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			ctx := context.Background()
			rl := NewRedisAccountRateLimiter("test", client, tt.windowSize)
			counterKey := tt.counterKey

			first, err := rl.Incr(ctx, tt.key, 1, tt.override...)
			require.NoError(t, err)
			require.Equal(t, int64(1), first)
			require.True(t, mr.Exists(counterKey), "counter key must not depend on wall-clock buckets")

			mr.FastForward(tt.window / 2)
			second, err := rl.Incr(ctx, tt.key, 1, tt.override...)
			require.NoError(t, err)
			assert.Equal(t, int64(2), second, "requests within the first-write window share a counter")
			mr.FastForward(tt.window/2 + time.Millisecond)
			third, err := rl.Incr(ctx, tt.key, 1, tt.override...)
			require.NoError(t, err)
			assert.Equal(t, int64(1), third, "the next request starts a new window")
		})
	}
}

func TestRedisRateLimiter_DifferentWindowSizesUseSeparateCounters(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	rl := NewRedisAccountRateLimiter("aibrix_model_test", client, time.Second)
	ctx := context.Background()
	key := "model_MODEL_RPS_CURRENT"

	first, err := rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), first)
	second, err := rl.Incr(ctx, key, 1, 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, int64(1), second, "a new configured duration starts a separate counter")

	current, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(1), current, "the default-window counter remains available")
}

func TestRedisRateLimiter_IncrAndGetCurrentWindow(t *testing.T) {
	client := setupRedisForTest(t)
	rl := NewRedisAccountRateLimiter("ratelimiter_test", client, time.Second)

	ctx := context.Background()
	key := "userA_RPM_CURRENT"

	// Missing key should read as 0.
	initial, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(0), initial)

	afterIncr, err := rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(1), afterIncr)

	afterSecondIncr, err := rl.Incr(ctx, key, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), afterSecondIncr)

	current, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(3), current)
}

func TestRedisRateLimiter_GetLimitUsesStaticKey(t *testing.T) {
	client := setupRedisForTest(t)
	rl := NewRedisAccountRateLimiter("ratelimiter_test", client, time.Second)

	ctx := context.Background()
	limitKey := "alice_limit"
	fullKey := "ratelimiter_test:" + limitKey

	require.NoError(t, client.Set(ctx, fullKey, 42, time.Minute).Err())

	got, err := rl.GetLimit(ctx, limitKey)
	require.NoError(t, err)
	assert.Equal(t, int64(42), got)
}

func TestRedisRateLimiter_ConcurrentIncrements(t *testing.T) {
	client := setupRedisForTest(t)
	rl := NewRedisAccountRateLimiter("ratelimiter_test", client, 5*time.Second)

	ctx := context.Background()
	key := "burst_MODEL_RPS_CURRENT"

	const workers = 64
	var wg sync.WaitGroup
	wg.Add(workers)
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			_, err := rl.Incr(ctx, key, 1)
			if err != nil {
				errCh <- err
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	got, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(workers), got, "all concurrent increments should be reflected")
}

// TestRedisRateLimiter_RefundAfterWindowExpiryStaysAtZero reproduces #3672. enforceModelRPS
// refunds a rejected increment with Incr(key, -1). When the window expired before the
// refund, INCRBY created the counter with -1 and PTTL == -1 anchored a whole new window to
// it, so the next window started negative and needed extra requests before it reached its
// real limit. A refund now deletes a counter it drives to zero, so it can neither leave a
// negative value nor resurrect the expired window.
func TestRedisRateLimiter_RefundAfterWindowExpiryStaysAtZero(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	window := 2 * time.Second
	rl := NewRedisAccountRateLimiter("aibrix_model_test", client, window)
	typed := rl.(*redisRateLimiter)
	ctx := context.Background()
	key := "model_x_MODEL_RPS_CURRENT"
	redisKey := typed.genKey(key, typed.windowSize)

	admitted, err := rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), admitted)

	// The window expires before the refund arrives.
	mr.FastForward(window + time.Millisecond)
	require.False(t, mr.Exists(redisKey))

	refunded, err := rl.Incr(ctx, key, -1)
	require.NoError(t, err)
	assert.Equal(t, int64(0), refunded, "a refund must clamp at zero")
	assert.False(t, mr.Exists(redisKey), "a refund must not recreate the expired window")

	current, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(0), current)

	next, err := rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(1), next, "the next request starts a clean window")
}

// TestRedisRateLimiter_RefundsNeverGoBelowZero covers repeated refunds, which is what a
// client retrying after a 429 produces: the counter must stay at zero instead of going
// negative and handing the next window extra quota.
func TestRedisRateLimiter_RefundsNeverGoBelowZero(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	rl := NewRedisAccountRateLimiter("ratelimiter_test", client, time.Second)
	typed := rl.(*redisRateLimiter)
	ctx := context.Background()
	key := "userA_RPM_CURRENT"
	redisKey := typed.genKey(key, typed.windowSize)

	for i := 0; i < 5; i++ {
		val, err := rl.Incr(ctx, key, -1)
		require.NoError(t, err)
		assert.Equal(t, int64(0), val, "refund %d must clamp at zero", i+1)
	}
	assert.False(t, mr.Exists(redisKey), "refunds must not leave a counter behind")

	current, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(0), current)
}

// TestRedisRateLimiter_RefundKeepsLiveWindow checks that clamping does not disturb a refund
// inside a live window: the remaining count and the original deadline must both survive.
func TestRedisRateLimiter_RefundKeepsLiveWindow(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	rl := NewRedisAccountRateLimiter("ratelimiter_test", client, time.Minute)
	typed := rl.(*redisRateLimiter)
	ctx := context.Background()
	key := "userB_RPM_CURRENT"
	redisKey := typed.genKey(key, typed.windowSize)

	val, err := rl.Incr(ctx, key, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), val)
	initialTTL := mr.TTL(redisKey)
	require.Positive(t, initialTTL)

	refunded, err := rl.Incr(ctx, key, -1)
	require.NoError(t, err)
	assert.Equal(t, int64(1), refunded)
	require.True(t, mr.Exists(redisKey), "a positive count must keep the counter key")
	assert.LessOrEqual(t, mr.TTL(redisKey), initialTTL, "the refund must not extend the window")

	last, err := rl.Incr(ctx, key, -1)
	require.NoError(t, err)
	assert.Equal(t, int64(0), last)
	assert.False(t, mr.Exists(redisKey), "refunding the last request clears the counter")
}

// TestRedisRateLimiter_RejectedIncrementDoesNotExtendTTL guards against a regression where
// a rejected request (which enforceModelRPS refunds with a matching -1 Incr) or a client
// retrying after a 429 could keep resetting the window's expiry. incrAndExpire now uses
// ExpireNX, so only the increment that first creates the key in a window may set its TTL --
// every later call in the same window, whether it admits, rejects, or refunds, must leave
// the original deadline untouched. Without that, a long window (enforceModelRPS supports up
// to an hour for sub-1 rps limits) could be held open indefinitely by retries.
func TestRedisRateLimiter_RejectedIncrementDoesNotExtendTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	window := 2 * time.Second
	rl := NewRedisAccountRateLimiter("aibrix_model_test", client, window)
	typed := rl.(*redisRateLimiter)
	ctx := context.Background()
	key := "model_x_MODEL_RPS_CURRENT"
	redisKey := typed.genKey(key, typed.windowSize)

	// First increment (the admitted request) creates the key and sets its TTL.
	val, err := rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), val)
	initialTTL := mr.TTL(redisKey)
	require.Positive(t, initialTTL)

	mr.FastForward(500 * time.Millisecond)

	// A second increment (a rejected request) followed by its refund (-1, as
	// enforceModelRPS does on overflow) must not push the expiry back out.
	val, err = rl.Incr(ctx, key, 1)
	require.NoError(t, err)
	require.Equal(t, int64(2), val)
	val, err = rl.Incr(ctx, key, -1)
	require.NoError(t, err)
	require.Equal(t, int64(1), val, "the rejected increment must be fully refunded")

	ttlAfter := mr.TTL(redisKey)
	assert.Positive(t, ttlAfter, "key must still carry its original TTL, not have lost it")
	assert.LessOrEqual(t, ttlAfter, initialTTL, "TTL must not be extended by a rejected/refunded increment")

	// The window still expires on its original schedule: once it elapses, a fresh request
	// starts a brand new window rather than the retries having pinned the old one open.
	mr.FastForward(window)
	current, err := rl.Get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(0), current, "window must expire on schedule despite the earlier reject/refund")
}
