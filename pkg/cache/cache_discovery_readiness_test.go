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

package cache

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"k8s.io/client-go/rest"

	"github.com/vllm-project/aibrix/pkg/cache/discovery"
)

func TestReadinessCapHolds(t *testing.T) {
	cases := []struct {
		live, fresh int
		want        bool
	}{
		{live: 3, fresh: 2, want: true},  // 1 of 3 stale
		{live: 3, fresh: 1, want: false}, // 2 of 3 stale
		{live: 3, fresh: 0, want: false}, // 3 of 3 stale
		{live: 2, fresh: 1, want: true},  // 1 of 2 stale: half is enough
		{live: 1, fresh: 0, want: false}, // a lone replica
		{live: 4, fresh: 2, want: true},
		{live: 0, fresh: 0, want: false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d_of_%d_fresh", tc.fresh, tc.live), func(t *testing.T) {
			assert.Equal(t, tc.want, readinessCapHolds(readinessPeers{live: tc.live, fresh: tc.fresh}))
		})
	}
}

func TestNextReadiness(t *testing.T) {
	redisDown := errors.New("redis down")
	oneOfThree := readinessPeers{live: 3, fresh: 2}
	twoOfThree := readinessPeers{live: 3, fresh: 1}
	cases := []struct {
		name string
		from readinessState
		in   readinessInput
		want readinessState
	}{
		{
			name: "in rotation, reachable",
			in:   readinessInput{passed: true, peers: oneOfThree},
			want: readinessState{},
		},
		{
			name: "1 of 3 stale leaves",
			in:   readinessInput{unreachable: true, peers: oneOfThree},
			want: readinessState{withheld: true},
		},
		{
			name: "2 of 3 stale stay",
			in:   readinessInput{unreachable: true, peers: twoOfThree},
			want: readinessState{},
		},
		{
			name: "3 of 3 stale stay",
			in:   readinessInput{unreachable: true, peers: readinessPeers{live: 3}},
			want: readinessState{},
		},
		{
			name: "1 of 2 stale leaves",
			in:   readinessInput{unreachable: true, peers: readinessPeers{live: 2, fresh: 1}},
			want: readinessState{withheld: true},
		},
		{
			name: "a lone stale replica stays",
			in:   readinessInput{unreachable: true, peers: readinessPeers{live: 1}},
			want: readinessState{},
		},
		{
			name: "a failed check below the threshold stays",
			in:   readinessInput{passed: false, unreachable: false, peers: oneOfThree},
			want: readinessState{},
		},
		{
			name: "Redis down keeps a stale replica in rotation",
			in:   readinessInput{unreachable: true, peers: oneOfThree, peersErr: redisDown},
			want: readinessState{},
		},
		{
			name: "withheld, still failing",
			from: readinessState{withheld: true, passes: 1},
			in:   readinessInput{unreachable: true, peers: oneOfThree},
			want: readinessState{withheld: true},
		},
		{
			name: "withheld, first pass waits",
			from: readinessState{withheld: true},
			in:   readinessInput{passed: true, peers: oneOfThree},
			want: readinessState{withheld: true, passes: 1},
		},
		{
			name: "withheld, second pass returns",
			from: readinessState{withheld: true, passes: 1},
			in:   readinessInput{passed: true, peers: oneOfThree},
			want: readinessState{},
		},
		{
			name: "withheld, the cap stops holding: return at once",
			from: readinessState{withheld: true},
			in:   readinessInput{unreachable: true, peers: twoOfThree},
			want: readinessState{},
		},
		{
			name: "withheld, Redis fails: return at once",
			from: readinessState{withheld: true},
			in:   readinessInput{unreachable: true, peers: oneOfThree, peersErr: redisDown},
			want: readinessState{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nextReadiness(tc.from, tc.in))
		})
	}
}

func TestCountReadinessPeers(t *testing.T) {
	const now = int64(1_000_000)
	z := func(member string, ageMillis int64) redis.Z {
		return redis.Z{Member: member, Score: float64(now - ageMillis)}
	}
	live := []redis.Z{
		z("a", 0),
		z("b", 29_000),
		z("gone", 31_000), // older than the live window
	}
	fresh := []redis.Z{
		z("a", 0),
		z("b", 40_000),    // older than the fresh window
		z("gone", 1_000),  // fresh but not live: it stopped writing
		z("never", 1_000), // fresh but absent from live
	}
	got := countReadinessPeers("self", live, fresh, now, 30*time.Second, 30*time.Second)
	assert.Equal(t, readinessPeers{live: 3, fresh: 1}, got, "live: self, a, b; fresh: a")
}

// readinessFleet is several replicas sharing one miniredis and one clock, with
// reachability set by hand.
type readinessFleet struct {
	t        *testing.T
	mr       *miniredis.Miniredis
	now      int64
	interval time.Duration
	names    []string
	replicas map[string]*DiscoveryReadiness
	reach    map[string]bool
	lastPass map[string]int64
	serving  map[string]bool
}

func newReadinessFleet(t *testing.T, names ...string) *readinessFleet {
	t.Helper()
	f := &readinessFleet{
		t:        t,
		mr:       miniredis.RunT(t),
		now:      1_700_000_000_000,
		interval: 10 * time.Second,
		names:    names,
		replicas: map[string]*DiscoveryReadiness{},
		reach:    map[string]bool{},
		lastPass: map[string]int64{},
		serving:  map[string]bool{},
	}
	client := redis.NewClient(&redis.Options{Addr: f.mr.Addr(), MaxRetries: -1, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	for _, name := range names {
		f.reach[name] = true
		f.lastPass[name] = f.now
		f.serving[name] = true
		r, err := NewDiscoveryReadiness(DiscoveryReadinessOptions{
			Client:               client,
			Self:                 name,
			NowMillis:            func() int64 { return f.now },
			Interval:             f.interval,
			UnreachableThreshold: 3 * f.interval,
			// Like DiscoveryChecker.Unreachable: the last pass is at least
			// the threshold old.
			Unreachable: func() bool { return f.now-f.lastPass[name] >= (3 * f.interval).Milliseconds() },
			SetServing:  func(serving bool) { f.serving[name] = serving },
		})
		require.NoError(t, err)
		f.replicas[name] = r
	}
	return f
}

// tick runs one check on every replica, in order, then advances the clock.
func (f *readinessFleet) tick() {
	for _, name := range f.names {
		if f.reach[name] {
			f.lastPass[name] = f.now
		}
		f.replicas[name].OnCheck(context.Background(), f.reach[name], 0)
	}
	f.now += f.interval.Milliseconds()
}

// tickStaggered runs one interval in which each replica checks offsets[name]
// into it, in name order.
func (f *readinessFleet) tickStaggered(offsets map[string]time.Duration) {
	base := f.now
	for _, name := range f.names {
		f.now = base + offsets[name].Milliseconds()
		if f.reach[name] {
			f.lastPass[name] = f.now
		}
		f.replicas[name].OnCheck(context.Background(), f.reach[name], 0)
	}
	f.now = base + f.interval.Milliseconds()
}

// ticksToUnreachable is how many failing checks make a replica unreachable
// with a 30 s threshold and a 10 s interval.
const ticksToUnreachable = 3

func (f *readinessFleet) ticks(n int) {
	for range n {
		f.tick()
	}
}

func (f *readinessFleet) servingSet() []string {
	var out []string
	for _, name := range f.names {
		if f.serving[name] {
			out = append(out, name)
		}
	}
	return out
}

func TestDiscoveryReadinessFleet(t *testing.T) {
	t.Run("1 of 3 stale leaves and returns after two passes", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		f.tick()
		f.reach["c"] = false
		f.ticks(ticksToUnreachable - 1)
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet(), "below the threshold")
		f.tick()
		assert.Equal(t, []string{"a", "b"}, f.servingSet())
		assert.True(t, f.replicas["c"].Withheld())

		f.reach["c"] = true
		f.tick()
		assert.Equal(t, []string{"a", "b"}, f.servingSet(), "one pass is not enough")
		f.tick()
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
	})

	t.Run("2 of 3 stale stay", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		f.tick()
		f.reach["b"], f.reach["c"] = false, false
		f.ticks(2 * ticksToUnreachable)
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
	})

	t.Run("3 of 3 stale stay", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		f.tick()
		for _, name := range f.names {
			f.reach[name] = false
		}
		f.ticks(2 * ticksToUnreachable)
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
	})

	t.Run("a withheld replica returns at once when its peers go stale", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		f.tick()
		f.reach["c"] = false
		f.ticks(ticksToUnreachable)
		require.Equal(t, []string{"a", "b"}, f.servingSet())
		f.reach["a"], f.reach["b"] = false, false
		f.tick()
		require.Equal(t, []string{"a", "b"}, f.servingSet(), "a and b are still fresh")
		// Fresh lasts the threshold minus one interval (20 s), so c returns
		// before a and b become unreachable, and neither of them leaves.
		f.tick()
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
		for range 2 * ticksToUnreachable {
			f.tick()
			assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
		}
	})

	t.Run("a full outage with staggered checks takes nobody out", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		// Checks run 0, 5 and 9 s into each interval, as replicas' tickers
		// start at different moments.
		offsets := map[string]time.Duration{"a": 0, "b": 5 * time.Second, "c": 9 * time.Second}
		f.tickStaggered(offsets)
		f.tickStaggered(offsets)
		for _, name := range f.names {
			f.reach[name] = false
		}
		for range 3 * ticksToUnreachable {
			f.tickStaggered(offsets)
			assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
		}
	})

	t.Run("one stale replica leaves with staggered checks", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		offsets := map[string]time.Duration{"a": 0, "b": 5 * time.Second, "c": 9 * time.Second}
		f.tickStaggered(offsets)
		f.reach["a"] = false
		for range ticksToUnreachable + 1 {
			f.tickStaggered(offsets)
		}
		assert.Equal(t, []string{"b", "c"}, f.servingSet())
	})

	t.Run("a withheld replica does not count itself fresh", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c", "d")
		f.tick()
		f.reach["d"] = false
		f.ticks(ticksToUnreachable)
		require.True(t, f.replicas["d"].Withheld())
		f.reach["d"] = true
		f.tick() // d's first pass: still withheld
		require.True(t, f.replicas["d"].Withheld())
		fresh, err := f.mr.ZMembers(discoveryReadinessFreshKey)
		require.NoError(t, err)
		score, err := f.mr.ZScore(discoveryReadinessFreshKey, "d")
		require.NoError(t, err, "d has an old fresh entry from before it left: %v", fresh)
		assert.Less(t, score, float64(f.now-2*f.interval.Milliseconds()),
			"d must not refresh its fresh entry while withheld")
	})

	t.Run("Redis down keeps or returns replicas to rotation", func(t *testing.T) {
		f := newReadinessFleet(t, "a", "b", "c")
		f.tick()
		f.reach["c"] = false
		f.ticks(ticksToUnreachable)
		require.Equal(t, []string{"a", "b"}, f.servingSet())
		f.mr.Close()
		f.tick()
		assert.Equal(t, []string{"a", "b", "c"}, f.servingSet())
	})
}

func TestDiscoveryReadinessWithheldGauge(t *testing.T) {
	f := newReadinessFleet(t, "a", "b", "c")
	reg := prometheus.NewRegistry()
	require.NoError(t, f.replicas["c"].Register(reg))
	f.tick()
	assert.Equal(t, 0.0, testutil.ToFloat64(f.replicas["c"].withheld))
	f.reach["c"] = false
	f.ticks(ticksToUnreachable)
	assert.Equal(t, 1.0, testutil.ToFloat64(f.replicas["c"].withheld))
}

// After Shutdown, readiness must not bring gateway-plugin back to SERVING.
func TestDiscoveryReadinessCannotUndoShutdown(t *testing.T) {
	f := newReadinessFleet(t, "a", "b", "c")
	hs := health.NewServer()
	hs.SetServingStatus("gateway-plugin", healthpb.HealthCheckResponse_SERVING)
	setServing := func(serving bool) {
		status := healthpb.HealthCheckResponse_NOT_SERVING
		if serving {
			status = healthpb.HealthCheckResponse_SERVING
		}
		hs.SetServingStatus("gateway-plugin", status)
	}
	f.replicas["c"].setServing = setServing
	status := func() healthpb.HealthCheckResponse_ServingStatus {
		resp, err := hs.Check(context.Background(), &healthpb.HealthCheckRequest{Service: "gateway-plugin"})
		require.NoError(t, err)
		return resp.Status
	}

	f.tick()
	f.reach["c"] = false
	f.ticks(ticksToUnreachable)
	require.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, status())

	hs.Shutdown()
	f.reach["c"] = true
	f.tick()
	f.tick()
	require.False(t, f.replicas["c"].Withheld(), "readiness itself decided to return")
	assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, status())
}

func TestNewDiscoveryReadinessValidates(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	valid := DiscoveryReadinessOptions{
		Client: client, Self: "a", NowMillis: func() int64 { return 0 },
		Interval: time.Second, UnreachableThreshold: 2 * time.Second,
		Unreachable: func() bool { return false }, SetServing: func(bool) {},
	}
	_, err := NewDiscoveryReadiness(valid)
	require.NoError(t, err)

	noClient := valid
	noClient.Client = nil
	_, err = NewDiscoveryReadiness(noClient)
	assert.Error(t, err)

	noSetter := valid
	noSetter.SetServing = nil
	_, err = NewDiscoveryReadiness(noSetter)
	assert.Error(t, err)

	noInterval := valid
	noInterval.Interval = 0
	_, err = NewDiscoveryReadiness(noInterval)
	assert.Error(t, err)
}

func TestRunCallsOnCheckWithEachResult(t *testing.T) {
	reach := &switchableCheck{}
	checker, err := NewDiscoveryChecker(DiscoveryCheckOptions{
		Interval: 20 * time.Millisecond, UnreachableThreshold: time.Second, Reachability: reach.check,
	})
	require.NoError(t, err)
	results := make(chan bool, 64)
	checker.onCheck = func(_ context.Context, passed bool, _ time.Duration) {
		select {
		case results <- passed:
		default:
		}
	}
	stopCh := make(chan struct{})
	defer close(stopCh)
	go checker.Run(stopCh)

	require.True(t, <-results)
	reach.set(errors.New("connection refused"))
	require.Eventually(t, func() bool { return !<-results }, 2*time.Second, time.Millisecond)
}

func TestStartDiscoveryReadinessNeedsRedisAndTheOption(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	config := &rest.Config{Host: "https://127.0.0.1:1"}
	setter := func(bool) {}
	for _, tc := range []struct {
		name     string
		store    *Store
		setter   func(bool)
		attached bool
	}{
		{"option and Redis", &Store{redisClient: client}, setter, true},
		{"option without Redis", &Store{}, setter, false},
		{"Redis without the option", &Store{redisClient: client}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopCh := make(chan struct{})
			defer close(stopCh)
			reg := prometheus.NewRegistry()
			checker := startDiscoveryChecker(tc.store, config, discovery.NewKubernetesProvider(config), InitOptions{
				DiscoveryCheckInterval: time.Second, DiscoveryUnreachableThreshold: 3 * time.Second,
				SetDiscoveryReadiness: tc.setter,
			}, reg, stopCh)
			require.NotNil(t, checker)
			n, err := testutil.GatherAndCount(reg, "aibrix_gateway_discovery_readiness_withheld")
			require.NoError(t, err)
			if tc.attached {
				assert.Equal(t, 1, n)
				assert.NotNil(t, checker.onCheck, "readiness runs after each check")
			} else {
				assert.Zero(t, n)
				assert.Nil(t, checker.onCheck)
			}
		})
	}
}

func TestDiscoveryReadinessScoresFreshByCheckStart(t *testing.T) {
	f := newReadinessFleet(t, "a")
	f.replicas["a"].OnCheck(context.Background(), true, 4*time.Second)
	live, err := f.mr.ZScore(discoveryReadinessLiveKey, "a")
	require.NoError(t, err)
	fresh, err := f.mr.ZScore(discoveryReadinessFreshKey, "a")
	require.NoError(t, err)
	assert.Equal(t, float64(f.now), live, "live is scored when written")
	assert.Equal(t, float64(f.now-4000), fresh, "fresh is scored when the check started")
}
