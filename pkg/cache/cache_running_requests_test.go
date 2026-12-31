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
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestRunningRequestsClient(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func runningRequestsKey(namespace, name string) string {
	return runningRequestsKeyForPodKey(utils.GeneratePodKey(namespace, name))
}

// readTestPodRunningRequests reads the test pod's live count; ok is false when the read has no
// count for it and callers would use the local one.
func readTestPodRunningRequests(store *Store) (count int64, ok bool) {
	count, ok = store.readPodsRunningRequests([]*v1.Pod{newTestPod(0).Pod})[utils.GeneratePodKey(testNamespace, testPodName)]
	return count, ok
}

type admitScriptHook struct {
	run     bool // let the script run before process picks the reply
	process func(*redis.Cmd) error
}

func (h admitScriptHook) DialHook(next redis.DialHook) redis.DialHook { return next }

// isScriptCall reports whether cmd runs script: its EVALSHA, or the EVAL that Script.Run falls
// back to when Redis answers NOSCRIPT.
func isScriptCall(cmd redis.Cmder, script *redis.Script, src string) bool {
	args := cmd.Args()
	if len(args) < 2 {
		return false
	}
	switch cmd.Name() {
	case "evalsha":
		return args[1] == script.Hash()
	case "eval":
		return args[1] == src
	}
	return false
}

func (h admitScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if isScriptCall(cmd, runningRequestsAdmit, runningRequestsAdmitScript) {
			if h.run {
				if err := next(ctx, cmd); err != nil {
					return err
				}
			}
			return h.process(cmd.(*redis.Cmd))
		}
		return next(ctx, cmd)
	}
}

func (h admitScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// failAdmitScript fails the admit before it is sent, as a refused connection does.
func failAdmitScript(*redis.Cmd) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
}

// loseAdmitReply reports a timeout for an admit script that already ran.
func loseAdmitReply(*redis.Cmd) error { return context.DeadlineExceeded }

type testRedisError string

func (e testRedisError) Error() string { return string(e) }
func (testRedisError) RedisError()     {}

// A negative delta against a hash key that does not exist must be a no-op: it must
// not resurrect the key holding a lying zero for this gateway's field (see
// runningRequestsIncrDecrScript's doc comment).
func TestRunningRequestsIncrDecrScript_NegativeDeltaNoOpOnMissingKey(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	key := runningRequestsKey(testNamespace, testPodName)

	res, err := client.Eval(ctx, runningRequestsIncrDecrScript, []string{key},
		"gw-1", "-1", "60000").Result()
	require.NoError(t, err)
	require.EqualValues(t, -1, res)

	exists, err := client.Exists(ctx, key).Result()
	require.NoError(t, err)
	require.Zero(t, exists, "negative delta on a missing key must not create it")
}

// A positive delta on a missing key legitimately creates it -- only negative deltas
// are guarded.
func TestRunningRequestsIncrDecrScript_PositiveDeltaCreatesKey(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	key := runningRequestsKey(testNamespace, testPodName)

	res, err := client.Eval(ctx, runningRequestsIncrDecrScript, []string{key},
		"gw-1", "1", "60000").Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, res)

	ttl, err := client.TTL(ctx, key).Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Duration(0))
}

// Defense in depth: even if a field goes negative (e.g. an unpaired decrement slips
// through), the script clamps it at zero instead of letting the hash go negative.
func TestRunningRequestsIncrDecrScript_ClampsFieldAtZero(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	key := runningRequestsKey(testNamespace, testPodName)

	// Create the key via a different field so EXISTS is already true when our
	// field takes its first, negative delta.
	require.NoError(t, client.HSet(ctx, key, "gw-other", 5).Err())

	res, err := client.Eval(ctx, runningRequestsIncrDecrScript, []string{key},
		"gw-1", "-1", "60000").Result()
	require.NoError(t, err)
	require.EqualValues(t, 0, res)

	val, err := client.HGet(ctx, key, "gw-1").Result()
	require.NoError(t, err)
	require.Equal(t, "0", val)
}

func TestIncrDecrPodRunningRequests_RoundTrip(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	require.True(t, store.incrPodRunningRequests(testNamespace, testPodName))
	key := runningRequestsKey(testNamespace, testPodName)
	val, err := client.HGet(ctx, key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "1", val)

	store.decrPodRunningRequests(testNamespace, testPodName)
	val, err = client.HGet(ctx, key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "0", val)
}

// decrPodRunningRequests is fire-and-forget; calling it against a pod with no prior
// increment (missing hash key) must not create the key.
func TestDecrPodRunningRequests_NoOpWhenKeyMissing(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	store.decrPodRunningRequests(testNamespace, testPodName)

	exists, err := client.Exists(ctx, runningRequestsKey(testNamespace, testPodName)).Result()
	require.NoError(t, err)
	require.Zero(t, exists)
}

// seedLiveGateway marks runningRequestsGatewayInstanceID (this test process's own
// identity) as live in the liveness ZSET for tests verifying gateway liveness tracking.
// Note that runningRequestsAdmitScript always considers selfField live regardless of
// whether it is in the ZSET, as sumLiveRunningRequests does on the read side for a cached pod.
func seedLiveGateway(t *testing.T, client *redis.Client) {
	t.Helper()
	require.NoError(t, client.ZAdd(context.Background(), runningRequestsGatewaysKey,
		redis.Z{Score: float64(time.Now().UnixMilli()), Member: runningRequestsGatewayInstanceID}).Err())
}

// admitRunningRequest must admit while the live sum is under limit and increment this
// gateway's field as it goes, then reject once the sum reaches limit -- without ever
// incrementing on the rejected call (that call never actually got in).
func TestAdmitRunningRequest_AdmitsUnderLimitThenRejects(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	seedLiveGateway(t, client)

	admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 2, 0)
	require.True(t, admitted)
	require.True(t, counted)

	admitted, counted = store.admitRunningRequest(testNamespace, testPodName, 2, 0)
	require.True(t, admitted)
	require.True(t, counted)

	admitted, counted = store.admitRunningRequest(testNamespace, testPodName, 2, 0)
	require.False(t, admitted, "a request must be rejected once the live sum reaches the limit")
	require.False(t, counted)

	key := runningRequestsKey(testNamespace, testPodName)
	val, err := client.HGet(ctx, key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "2", val, "the rejected call must not have incremented the field")
}

// A dead gateway's leaked field must not count against the cap -- same live-only
// summing semantics as readPodsRunningRequests.
func TestAdmitRunningRequest_OnlyCountsLiveGateways(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	key := runningRequestsKey(testNamespace, testPodName)

	require.NoError(t, client.HSet(context.Background(), key, "gw-dead", 10).Err())
	seedLiveGateway(t, client)

	admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 1, 0)
	require.True(t, admitted, "a dead gateway's leaked count must not block admission")
	require.True(t, counted)
}

// When Redis is unavailable, admission must fail open to comparing the caller's local
// atomic count against limit rather than blocking routing.
func TestAdmitRunningRequest_FailsOpenToLocalCountWhenRedisNil(t *testing.T) {
	store := &Store{}

	admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 2, 1)
	require.True(t, admitted)
	require.False(t, counted)

	admitted, counted = store.admitRunningRequest(testNamespace, testPodName, 2, 2)
	require.False(t, admitted)
	require.False(t, counted)
}

func TestAdmitRunningRequest_FailsOpenToLocalCountWhenEvalFails(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		didNotRun bool
	}{
		{"dial error", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, true},
		{"Redis error reply", testRedisError("ERR Error running script"), false},
		{"closed client", redis.ErrClosed, true},
		{"deadline", context.DeadlineExceeded, false},
		{"read timeout", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("i/o timeout")}, false},
		{"dropped connection", io.ErrUnexpectedEOF, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestRunningRequestsClient(t)
			client.AddHook(admitScriptHook{process: func(*redis.Cmd) error { return tt.err }})
			store := &Store{redisClient: client}
			for _, local := range []int64{1, 2} {
				admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 2, local)
				require.Equal(t, local < 2, admitted)
				require.Equal(t, admitted && !tt.didNotRun, counted,
					"only an error that shows the script never ran leaves the +1 to normal tracking")
			}
		})
	}
}

func TestAdmitRunningRequestsClient_DisablesRetries(t *testing.T) {
	require.Nil(t, admitRunningRequestsClient(nil))
	shared := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 5})
	t.Cleanup(func() { _ = shared.Close() })
	admit := admitRunningRequestsClient(utils.NewDirectRedisClients(shared))
	t.Cleanup(func() { _ = admit.Close() })
	require.Zero(t, admit.Options().MaxRetries, "go-redis normalises -1 to 0, meaning no retries")
	require.Equal(t, 5, shared.Options().MaxRetries, "the shared client keeps its retries")
	require.Equal(t, shared.Options().Addr, admit.Options().Addr)
	require.True(t, admit.Options().ContextTimeoutEnabled)
	require.False(t, shared.Options().ContextTimeoutEnabled, "the shared client's deadline behavior is unchanged")
}

func TestAdmitRunningRequestsClient_DirectClientsBoundsStalledEval(t *testing.T) {
	mr := miniredis.RunT(t)
	host, port, err := net.SplitHostPort(mr.Addr())
	require.NoError(t, err)
	t.Setenv("REDIS_SENTINEL_ENABLED", "false")
	t.Setenv("REDIS_HOST", host)
	t.Setenv("REDIS_PORT", port)
	t.Setenv("REDIS_PASSWORD", "")
	clients := utils.GetRedisClients()
	shared := clients.Shared()
	require.NotNil(t, shared)
	t.Cleanup(func() { _ = shared.Close() })
	previous := store
	testStore := newStore(clients, nil, nil)
	t.Cleanup(func() {
		testStore.Close()
		close(testStore.podMetricsJobs)
		store = previous
	})
	require.False(t, shared.Options().ContextTimeoutEnabled)
	require.True(t, testStore.admitRedisClient.Options().ContextTimeoutEnabled)
	require.Zero(t, testStore.admitRedisClient.Options().MaxRetries)
	require.NoError(t, testStore.admitRedisClient.Ping(context.Background()).Err())
	var evals atomic.Int32
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "EVAL") {
			evals.Add(1)
			return true // Consume EVAL without replying; initialization commands still work.
		}
		return false
	})
	start := time.Now()
	admitted, counted := testStore.admitRunningRequest(testNamespace, testPodName, 1, 0)
	elapsed := time.Since(start)
	t.Logf("stalled EVAL returned in %s with budget %s", elapsed, runningRequestsReadTimeout)
	require.Less(t, elapsed, runningRequestsReadTimeout+time.Second)
	require.EqualValues(t, 1, evals.Load(), "a non-idempotent EVAL must never be retried")
	require.True(t, admitted)
	require.True(t, counted, "a lost reply cannot prove EVAL did not run")
}

func TestAdmitRunningRequestsClient_SentinelSwitchWithReachableOldMaster(t *testing.T) {
	ctx := context.Background()
	oldMaster, newMaster, sentinel := miniredis.RunT(t), miniredis.RunT(t), miniredis.RunT(t)
	oldMaster.RequireAuth("data-password")
	newMaster.RequireAuth("data-password")
	sentinel.RequireAuth("sentinel-password")
	var address atomic.Value
	address.Store(oldMaster.Addr())
	require.NoError(t, sentinel.Server().Register("SENTINEL", func(c *server.Peer, _ string, args []string) {
		if len(args) != 2 || args[1] != "mymaster" {
			c.WriteError("ERR unknown master")
			return
		}
		switch strings.ToLower(args[0]) {
		case "get-master-addr-by-name":
			host, port, _ := net.SplitHostPort(address.Load().(string))
			c.WriteStrings([]string{host, port})
		case "sentinels":
			c.WriteLen(0)
		default:
			c.WriteError("ERR unsupported Sentinel command")
		}
	}))
	for key, value := range map[string]string{
		"REDIS_SENTINEL_ENABLED":     "true",
		"REDIS_SENTINEL_MASTER_NAME": "mymaster",
		"REDIS_SENTINEL_ADDRESSES":   sentinel.Addr(),
		"REDIS_SENTINEL_USERNAME":    "",
		"REDIS_SENTINEL_PASSWORD":    "sentinel-password",
		"REDIS_PASSWORD":             "data-password",
	} {
		t.Setenv(key, value)
	}
	clients := utils.GetRedisClients()
	shared := clients.Shared()
	require.NotNil(t, shared)
	t.Cleanup(func() { _ = shared.Close() })
	t.Setenv("REDIS_SENTINEL_ENABLED", "false")
	t.Setenv("REDIS_PASSWORD", "wrong-password")
	previousStore := store
	t.Cleanup(func() { store = previousStore })
	testStore := newStore(clients, nil, nil)
	t.Cleanup(func() { close(testStore.podMetricsJobs) })
	admit := testStore.admitRedisClient
	t.Cleanup(func() { _ = admit.Close() })
	read := testStore.readRedisClient
	t.Cleanup(func() { _ = read.Close() })
	require.NoError(t, oldMaster.Set("marker", "old"))
	require.NoError(t, newMaster.Set("marker", "new"))
	require.Equal(t, "old", shared.Get(ctx, "marker").Val())
	require.Equal(t, "old", admit.Get(ctx, "marker").Val())
	require.Equal(t, "old", read.Get(ctx, "marker").Val())

	key := runningRequestsKey(testNamespace, testPodName)
	newClient := redis.NewClient(&redis.Options{Addr: newMaster.Addr(), Password: "data-password"})
	t.Cleanup(func() { _ = newClient.Close() })
	require.NoError(t, newClient.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(time.Now().UnixMilli()), Member: "other-gateway"}).Err())
	require.NoError(t, newClient.HSet(ctx, key, "other-gateway", 1).Err())
	oldHost, oldPort, _ := net.SplitHostPort(oldMaster.Addr())
	newHost, newPort, _ := net.SplitHostPort(newMaster.Addr())
	address.Store(newMaster.Addr())
	// Re-publish until all pools observe the switch; neither data server is closed.
	require.Eventually(t, func() bool {
		sentinel.Publish("+switch-master", fmt.Sprintf("mymaster %s %s %s %s", oldHost, oldPort, newHost, newPort))
		return shared.Get(ctx, "marker").Val() == "new" &&
			admit.Get(ctx, "marker").Val() == "new" &&
			read.Get(ctx, "marker").Val() == "new"
	}, time.Second, 10*time.Millisecond, "all pools must discard old-master connections")

	admitted, counted := testStore.admitRunningRequest(testNamespace, testPodName, 1, 0)
	require.False(t, admitted, "the new master is already at capacity")
	require.False(t, counted)
	reserved, err := newClient.HExists(ctx, key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.False(t, reserved, "rejection must not add a reservation")
	admitted, counted = testStore.admitRunningRequest(testNamespace, testPodName, 2, 0)
	require.True(t, admitted)
	require.True(t, counted)
	require.Equal(t, "1", newMaster.HGet(key, runningRequestsGatewayInstanceID))
	require.False(t, oldMaster.Exists(key), "admissions must not write to the old master")
	require.Zero(t, admit.Options().MaxRetries)
	require.True(t, admit.Options().ContextTimeoutEnabled)
	require.True(t, read.Options().ContextTimeoutEnabled)
	require.Equal(t, shared.Options().MaxRetries, read.Options().MaxRetries)
}

func TestAdmitRunningRequest_MalformedRepliesFallBackToLocalCount(t *testing.T) {
	for _, tt := range []struct {
		name  string
		reply interface{}
	}{
		{"nil", nil},
		{"array", []interface{}{int64(1), int64(9)}},
		{"string", "1"},
		{"wrong integer type", 1},
		{"negative", int64(-1)},
		{"above one", int64(2)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestRunningRequestsClient(t)
			client.AddHook(admitScriptHook{process: func(cmd *redis.Cmd) error {
				cmd.SetVal(tt.reply)
				return nil
			}})
			store := &Store{redisClient: client}
			for _, local := range []int64{1, 2} {
				admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 2, local)
				require.Equal(t, local < 2, admitted)
				require.False(t, counted)
			}
		})
	}
}

func TestAdmitPodRunningRequest_MissingPod(t *testing.T) {
	store := NewForTest()
	admitted, counted, err := store.AdmitPodRunningRequest(testPodName, testNamespace, 2)
	require.ErrorContains(t, err, "key does not exist in the cache")
	require.False(t, admitted)
	require.False(t, counted)
}

// TestAdmitRunningRequest_ConcurrentCallsNeverExceedLimit is the regression this whole
// mechanism exists for: a plain read (the live sum) followed by a later, separately-fired
// increment -- what enforceReplicaInflight used to do -- lets any number of concurrent
// requests to the same pod all observe the same pre-increment sum and all get admitted,
// however tight the limit, because none of their increments have landed by the time the
// others check. admitRunningRequest folds the check and the increment into one atomic
// Redis script specifically so this cannot happen. Fire far more concurrent callers than
// the limit and assert that exactly limit of them get in, not more.
func TestAdmitRunningRequest_ConcurrentCallsNeverExceedLimit(t *testing.T) {
	// admitRunningRequest falls back to a local-only decision when its Redis round trip
	// errors (see its doc comment). That fail-open path is not what this test is about,
	// and with every caller reporting localRunning=0 it admits every caller that hits
	// it, so a single expired round trip turns this assertion into a flake. The
	// production budget is short enough that 50 concurrent callers against one Redis
	// can exhaust it whenever the rest of the suite competes for CPU -- widen it here
	// to keep the test about the script's atomicity, which is what it documents.
	oldReadTimeout := runningRequestsReadTimeout
	runningRequestsReadTimeout = 30 * time.Second
	t.Cleanup(func() { runningRequestsReadTimeout = oldReadTimeout })

	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	seedLiveGateway(t, client)

	const (
		limit       = 5
		concurrency = 50
	)
	var admittedCount int32
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			if admitted, _ := store.admitRunningRequest(testNamespace, testPodName, limit, 0); admitted {
				atomic.AddInt32(&admittedCount, 1)
			}
		}()
	}
	wg.Wait()

	require.EqualValues(t, limit, admittedCount,
		"exactly limit of the concurrent callers must be admitted -- this is what makes requestsInflight a hard cap")

	key := runningRequestsKey(testNamespace, testPodName)
	val, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(limit), val, "the field must reflect exactly the admitted count, never more")
}

// TestAdmitRunningRequest_SelfAlwaysLiveWithoutHeartbeat verifies that the executing gateway's
// own field is always treated as live by runningRequestsAdmitScript, even if its heartbeat in
// runningRequestsGatewaysKey has not landed yet or was delayed. Without liveSet[selfField] = true,
// the script would treat its own hash field as dead, sum to 0, and admit all callers beyond the limit.
func TestAdmitRunningRequest_SelfAlwaysLiveWithoutHeartbeat(t *testing.T) {
	oldReadTimeout := runningRequestsReadTimeout
	runningRequestsReadTimeout = 30 * time.Second
	t.Cleanup(func() { runningRequestsReadTimeout = oldReadTimeout })

	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	// Intentionally DO NOT call seedLiveGateway: runningRequestsGatewaysKey is completely empty.

	const (
		limit       = 3
		concurrency = 20
	)
	var admittedCount int32
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			if admitted, _ := store.admitRunningRequest(testNamespace, testPodName, limit, 0); admitted {
				atomic.AddInt32(&admittedCount, 1)
			}
		}()
	}
	wg.Wait()

	require.EqualValues(t, limit, admittedCount,
		"exactly limit callers must be admitted even when no gateway heartbeat is present in Redis")

	key := runningRequestsKey(testNamespace, testPodName)
	val, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(limit), val, "the field must reflect exactly the admitted count")
}

// TestAdmitRunningRequest_SelfLiveWithOtherGateways verifies that when another gateway
// is live in Redis and self is absent from runningRequestsGatewaysKey, both the other
// gateway's running count and self's count are correctly summed together.
func TestAdmitRunningRequest_SelfLiveWithOtherGateways(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	key := runningRequestsKey(testNamespace, testPodName)

	// Seed another gateway as live in the gateways ZSET and with in-flight requests in the hash.
	const otherGatewayID = "gw-other-live"
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(time.Now().UnixMilli()), Member: otherGatewayID}).Err())
	require.NoError(t, client.HSet(ctx, key, otherGatewayID, 2).Err())
	// Self is intentionally absent from runningRequestsGatewaysKey.

	// Limit is 3. Other gateway has 2.
	// First call from self should observe sum = 2, so it is admitted (limit 3 > 2), bringing total to 3.
	admitted, counted := store.admitRunningRequest(testNamespace, testPodName, 3, 0)
	require.True(t, admitted)
	require.True(t, counted)

	// Second call from self should observe sum = 3 (2 from other + 1 from self) and be rejected.
	admitted, counted = store.admitRunningRequest(testNamespace, testPodName, 3, 0)
	require.False(t, admitted)
	require.False(t, counted)

	val, err := client.HGet(ctx, key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "1", val, "self field in hash should be incremented exactly once")
}

// writeRunningRequestsLivenessHeartbeat must sync this process's clock-offset
// estimate from Redis's own TIME, not trust the local clock -- otherwise a gateway
// pod whose clock has drifted from Redis's would stamp its heartbeat (and later
// compute liveness cutoffs) on the wrong timeline relative to every other gateway
// pod, which under the tight runningRequestsLivenessWindow can make a live instance
// look dead (undercount) or vice versa.
func TestWriteRunningRequestsLivenessHeartbeat_SyncsClockOffsetFromRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := &Store{redisClient: client}

	const skew = 30 * time.Second
	redisTime := time.Now().Add(skew)
	mr.SetTime(redisTime)

	store.writeRunningRequestsLivenessHeartbeat()

	offset := store.runningRequestsClockOffsetMillis.Load()
	require.InDelta(t, skew.Milliseconds(), offset, float64((2 * time.Second).Milliseconds()),
		"offset should track Redis's skew from this process's local clock")
}

// A heartbeat's ZADD score must reflect Redis's clock (via the offset synced by the
// prior tick), not this process's raw, possibly-skewed local clock -- see
// redisNowMillis.
func TestWriteRunningRequestsLivenessHeartbeat_ScoreUsesSyncedRedisClock(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := &Store{redisClient: client}

	const skew = 30 * time.Second
	redisTime := time.Now().Add(skew)
	mr.SetTime(redisTime)

	// First tick only syncs the offset; the second tick's score is the one that
	// benefits from it.
	store.writeRunningRequestsLivenessHeartbeat()
	store.writeRunningRequestsLivenessHeartbeat()

	score, err := client.ZScore(context.Background(), runningRequestsGatewaysKey, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.InDelta(t, float64(redisTime.UnixMilli()), score, float64((2 * time.Second).Milliseconds()),
		"score should track Redis's clock")
	require.Greater(t, score, float64(time.Now().UnixMilli()),
		"score must not have been stamped from raw local time, which lags Redis's clock by the simulated skew")
}

func TestSumLiveRunningRequests(t *testing.T) {
	// gw-bad is live but has a malformed value: it must be silently skipped, neither
	// summed nor reported as a dead-gateway prune candidate (it isn't dead -- its
	// value is just bad).
	live := map[string]struct{}{"gw-live": {}, "gw-bad": {}}
	fields := map[string]string{
		"gw-live": "3",
		"gw-dead": "4",
		"gw-bad":  "not-a-number",
	}

	total, _, excluded := (&Store{}).sumLiveRunningRequests(testPodName, fields, live)
	require.EqualValues(t, 3, total, "only the live, well-formed field should be summed")
	require.ElementsMatch(t, []string{"gw-dead"}, excluded, "only the non-live gateway is a prune candidate")
}

func TestSumLiveRunningRequests_ClampsNegativeAtZero(t *testing.T) {
	live := map[string]struct{}{"gw-live": {}}
	fields := map[string]string{"gw-live": "-2"}

	total, _, excluded := (&Store{}).sumLiveRunningRequests(testPodName, fields, live)
	require.Zero(t, total)
	require.Empty(t, excluded)
}

func TestSumLiveRunningRequests_SaturatesTotal(t *testing.T) {
	fields := map[string]string{
		runningRequestsGatewayInstanceID: "2",
		"gw-live":                        strconv.FormatInt(math.MaxInt64-1, 10),
		"gw-dead":                        "5",
	}
	live := map[string]struct{}{runningRequestsGatewayInstanceID: {}, "gw-live": {}}

	total, others, excluded := (&Store{}).sumLiveRunningRequests(testPodName, fields, live)
	require.Equal(t, int64(math.MaxInt64), total)
	require.Equal(t, int64(math.MaxInt64-1), others)
	require.Equal(t, []string{"gw-dead"}, excluded)
}

func TestSumLiveRunningRequests_SaturatesOthers(t *testing.T) {
	remoteCount := strconv.FormatInt(math.MaxInt64-1, 10)
	fields := map[string]string{
		runningRequestsGatewayInstanceID: "2",
		"gw-a":                           remoteCount,
		"gw-b":                           remoteCount,
	}
	live := map[string]struct{}{runningRequestsGatewayInstanceID: {}, "gw-a": {}, "gw-b": {}}

	total, others, _ := (&Store{}).sumLiveRunningRequests(testPodName, fields, live)
	require.Equal(t, int64(math.MaxInt64), total)
	require.Equal(t, int64(math.MaxInt64), others)
}

// The short liveness window drives fast exclusion from a sum, but must not be
// mistaken for the much longer window that gates actually deleting a field: a
// gateway missing only from the short window is a prune *candidate*, not yet safe
// to delete.
func TestFlushPendingRunningRequestsPrunes_RespectsLongerPruneWindow(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	key := runningRequestsKey(testNamespace, testPodName)
	require.NoError(t, client.HSet(ctx, key, map[string]any{
		"gw-recent-blip": "3", // heartbeated recently enough to still be protected
		"gw-long-dead":   "2", // last heartbeat older than the prune window
		"gw-alive":       "1", // currently live, never a candidate
	}).Err())

	now := time.Now()
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(now.Add(-1 * time.Second).UnixMilli()), Member: "gw-recent-blip"},
		redis.Z{Score: float64(now.Add(-(runningRequestsFieldPruneWindow + time.Minute)).UnixMilli()), Member: "gw-long-dead"},
		redis.Z{Score: float64(now.UnixMilli()), Member: "gw-alive"},
	).Err())

	// Simulate what a read would have enqueued: both non-live-within-the-short-window
	// gateways were excluded from the sum.
	store.enqueueDeadRunningRequestsPrune(key, []string{"gw-recent-blip", "gw-long-dead"})

	store.flushPendingRunningRequestsPrunes()

	fields, err := client.HGetAll(ctx, key).Result()
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"gw-recent-blip": "3",
		"gw-alive":       "1",
	}, fields, "only the field whose gateway is absent from the long prune window should be deleted")

	_, pending := store.runningRequestsPendingPrunes.Load(key)
	require.False(t, pending, "the queue must be drained after a flush")
}

func TestEnqueueDeadRunningRequestsPrune_EmptyCandidatesIsNoOp(t *testing.T) {
	store := &Store{}
	store.enqueueDeadRunningRequestsPrune("some-key", nil)
	_, ok := store.runningRequestsPendingPrunes.Load("some-key")
	require.False(t, ok)
}

func TestGetPodsRunningRequests_PartialBatch(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	local, remote := newTestPod(3), newTestPod(1)
	remote.Name = "remote"
	localKey := utils.GeneratePodKey(local.Namespace, local.Name)
	remoteKey := utils.GeneratePodKey(remote.Namespace, remote.Name)
	store.metaPods.Store(localKey, local)
	store.metaPods.Store(remoteKey, remote)

	ctx := context.Background()
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey, redis.Z{
		Score: float64(time.Now().UnixMilli()), Member: "gw",
	}).Err())
	require.NoError(t, client.HSet(ctx, runningRequestsKeyForPodKey(remoteKey), "gw", 4).Err())

	// A nil or repeated pod must not shift the pipeline results. Only the
	// missing hash uses the local count alone.
	counts, err := store.GetPodsRunningRequests([]*v1.Pod{nil, local.Pod, remote.Pod, remote.Pod})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{localKey: 3, remoteKey: 5}, counts)
}

// A hash that doesn't exist yet (never routed to, or idled out) must report ok=false
// so callers fall back to the local atomic counter -- distinct from a hash that DOES
// exist but sums to zero, which is a real answer (see next test).
func TestReadPodsRunningRequests_MissingHashIsNotOk(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	count, ok := readTestPodRunningRequests(store)
	require.False(t, ok)
	require.Zero(t, count)
}

// A hash that exists but whose only contributor(s) are no longer live sums to a
// genuine zero -- ok must be true, not a signal to fall back locally.
func TestReadPodsRunningRequests_PresentButAllDeadIsValidZero(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	key := runningRequestsKey(testNamespace, testPodName)
	require.NoError(t, client.HSet(ctx, key, "gw-dead", "3").Err())
	// No entries in runningRequestsGatewaysKey at all -- nothing is "live".

	count, ok := readTestPodRunningRequests(store)
	require.True(t, ok)
	require.Zero(t, count)

	_, pending := store.runningRequestsPendingPrunes.Load(key)
	require.True(t, pending, "the dead field should have been enqueued as a prune candidate")
}

func TestReadPodsRunningRequests_SumsOnlyLiveGateways(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}

	key := runningRequestsKey(testNamespace, testPodName)
	require.NoError(t, client.HSet(ctx, key, map[string]any{
		"gw-live": "5",
		"gw-dead": "7",
	}).Err())
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(time.Now().UnixMilli()), Member: "gw-live"}).Err())

	count, ok := readTestPodRunningRequests(store)
	require.True(t, ok)
	require.EqualValues(t, 5, count)
}

// This gateway's own field must be overlaid with its local atomic even when the hash
// already exists and sums to a nonzero value without it -- addPodStats increments the
// local atomic synchronously but fires the Redis write from a detached goroutine (see
// sumLiveRunningRequests), so a concurrent admission check on this same gateway
// must never see a stale (here: absent) value for a request this process just started.
func TestReadPodsRunningRequests_OverlaysSelfFromLocalAtomicWhenHashExists(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	pod := newTestPod(2)
	store.metaPods.Store(testNamespace+"/"+testPodName, pod)

	// Hash already exists (another gateway's traffic), but has no field for this
	// gateway yet -- its own increment hasn't landed in Redis.
	key := runningRequestsKey(testNamespace, testPodName)
	require.NoError(t, client.HSet(ctx, key, "gw-other", "4").Err())
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(time.Now().UnixMilli()), Member: "gw-other"}).Err())

	count, ok := readTestPodRunningRequests(store)
	require.True(t, ok)
	require.EqualValues(t, 6, count, "self's local count (2) must be added on top of the other live gateway's (4)")
}

// Same as above but for the all-dead-except-self case: a hash summing to zero from
// Redis's perspective must still surface this gateway's own live local count.
func TestReadPodsRunningRequests_OverlaysSelfEvenWhenOthersAreDead(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	pod := newTestPod(3)
	store.metaPods.Store(testNamespace+"/"+testPodName, pod)

	key := runningRequestsKey(testNamespace, testPodName)
	require.NoError(t, client.HSet(ctx, key, "gw-dead", "9").Err())
	// No entries in runningRequestsGatewaysKey -- gw-dead is not live, and this
	// gateway's own field isn't in the hash at all yet.

	count, ok := readTestPodRunningRequests(store)
	require.True(t, ok)
	require.EqualValues(t, 3, count, "self's local count must surface even though the only hash field is dead")
}

// Reading a cached pod must not make this gateway count as live for the other pods of the
// batch: with an expired heartbeat, its field on a pod missing from the cache is stale
// wherever that pod is in the list.
func TestReadPodsRunningRequests_ExpiredSelfHeartbeatIgnoresPodOrder(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	cached, missing := newTestPod(2), newTestPod(0)
	missing.Name = "missing-pod"
	cachedKey := utils.GeneratePodKey(testNamespace, testPodName)
	missingKey := utils.GeneratePodKey(testNamespace, missing.Name)
	store.metaPods.Store(cachedKey, cached)

	expired := time.Now().Add(-2 * runningRequestsLivenessWindow).UnixMilli()
	require.NoError(t, client.ZAdd(ctx, runningRequestsGatewaysKey,
		redis.Z{Score: float64(expired), Member: runningRequestsGatewayInstanceID}).Err())
	for _, podKey := range []string{cachedKey, missingKey} {
		require.NoError(t, client.HSet(ctx, runningRequestsKeyForPodKey(podKey), runningRequestsGatewayInstanceID, "5").Err())
	}

	want := map[string]int64{cachedKey: 2, missingKey: 0}
	require.Equal(t, want, store.readPodsRunningRequests([]*v1.Pod{cached.Pod, missing.Pod}), "cached pod first")
	require.Equal(t, want, store.readPodsRunningRequests([]*v1.Pod{missing.Pod, cached.Pod}), "missing pod first")
}

func newTestPod(runningRequests int32) *Pod {
	return &Pod{
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testPodName,
				Namespace: testNamespace,
			},
		},
		runningRequests: runningRequests,
	}
}

// realtimeRunningRequests must fall back to the local atomic counter when Redis has
// no hash for the pod yet.
func TestRealtimeRunningRequests_FallsBackToLocalWhenHashMissing(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	pod := newTestPod(5)

	require.EqualValues(t, 5, store.realtimeRunningRequests(pod))
}

// When Redis DOES have a hash for the pod, its (possibly zero) answer is
// authoritative -- realtimeRunningRequests must not fall back to the local atomic
// counter just because the live sum came back zero.
func TestRealtimeRunningRequests_TrustsRedisZeroOverLocalCounter(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	pod := newTestPod(9) // local counter disagrees with Redis on purpose

	require.NoError(t, client.HSet(ctx, runningRequestsKey(testNamespace, testPodName), "gw-dead", "3").Err())

	require.EqualValues(t, 0, store.realtimeRunningRequests(pod))
	_ = atomic.LoadInt32(&pod.runningRequests) // sanity: local counter is untouched
}

// observe must stay silent until a gap has held in one direction for
// runningRequestsDriftConfirmPasses passes, and then correct only the part of the gap that
// never closed.
func TestRunningRequestsDriftState_Observe(t *testing.T) {
	type sample struct{ redis, local int64 }
	repeat := func(n int, s sample) []sample {
		out := make([]sample, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	join := func(parts ...[]sample) []sample {
		var out []sample
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	n := runningRequestsDriftConfirmPasses

	tests := []struct {
		name    string
		samples []sample
		// wantDeltas maps a 0-based sample index to the correction expected there; every
		// other sample must return zero.
		wantDeltas map[int]int64
	}{
		{name: "matching counts never correct", samples: repeat(3*n, sample{2, 2})},
		{name: "idle pod with no field never corrects", samples: repeat(3*n, sample{0, 0})},
		{
			name:       "excess that persists is removed once confirmed",
			samples:    repeat(n, sample{2, 0}),
			wantDeltas: map[int]int64{n - 1: -2},
		},
		{
			name:       "shortfall that persists is added back once confirmed",
			samples:    repeat(n, sample{0, 2}),
			wantDeltas: map[int]int64{n - 1: 2},
		},
		{
			name:    "gap that closes in time starts over",
			samples: join(repeat(n-1, sample{1, 0}), repeat(1, sample{0, 0}), repeat(n-1, sample{1, 0})),
		},
		{
			name:    "gap that flips direction starts over",
			samples: join(repeat(n-1, sample{1, 0}), repeat(n-1, sample{0, 1})),
		},
		{
			name:       "only the part of the gap that never closed is corrected",
			samples:    join(repeat(2, sample{3, 0}), repeat(1, sample{2, 0}), repeat(n-3, sample{3, 0})),
			wantDeltas: map[int]int64{n - 1: -2},
		},
		{
			name:       "confirmation restarts after a correction",
			samples:    repeat(2*n, sample{1, 0}),
			wantDeltas: map[int]int64{n - 1: -1, 2*n - 1: -1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var state runningRequestsDriftState
			for i, s := range tt.samples {
				var delta int64
				state, delta = state.observe(s.redis, s.local)
				require.Equal(t, tt.wantDeltas[i], delta, "sample %d (redis=%d local=%d)", i, s.redis, s.local)
			}
		})
	}
}

// A confirmed correction is applied as a plain delta (runningRequestsIncrDecrScript), the
// same script and semantics as an ordinary +1/-1: no guard on the field still holding a
// previously observed value and an arbitrary magnitude allowed.
func TestRunningRequestsIncrDecrScript_AppliesAMultiUnitCorrectionDelta(t *testing.T) {
	ctx := context.Background()
	client := newTestRunningRequestsClient(t)
	key := runningRequestsKey(testNamespace, testPodName)
	ttl := strconv.FormatInt(runningRequestsTTL.Milliseconds(), 10)
	require.NoError(t, client.HSet(ctx, key, "gw-1", "3").Err())

	res, err := client.Eval(ctx, runningRequestsIncrDecrScript, []string{key}, "gw-1", "-2", ttl).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, res)

	field, err := client.HGet(ctx, key, "gw-1").Result()
	require.NoError(t, err)
	require.Equal(t, "1", field)
}

func newTestReconcileStore(t *testing.T, local int32) (*Store, *redis.Client, string) {
	t.Helper()
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	store.metaPods.Store(testNamespace+"/"+testPodName, newTestPod(local))
	return store, client, runningRequestsKey(testNamespace, testPodName)
}

func reconcilePasses(store *Store, n int) {
	for i := 0; i < n; i++ {
		store.reconcileOwnRunningRequests()
	}
}

// The bug this exists for: a decrement that never lands leaves this gateway's field above
// its local count, and other gateways sum that field as-is.
func TestReconcileOwnRunningRequests_RemovesLeakedCountOnceConfirmed(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, map[string]interface{}{own: "2", "gw-other": "1"}).Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "2", got, "a gap that has not persisted long enough must be left alone")

	reconcilePasses(store, 1)
	fields, err := client.HGetAll(ctx, key).Result()
	require.NoError(t, err)
	require.Equal(t, map[string]string{own: "0", "gw-other": "1"}, fields,
		"only this gateway's own field is corrected; other gateways' fields are theirs to keep")
	ttlLeft, err := client.PTTL(ctx, key).Result()
	require.NoError(t, err)
	require.Positive(t, ttlLeft)
}

// A real request landing between the second-to-last and the confirming pass must not
// throw away the confirmation or leave the correction wrong: the confirming pass reads
// the field fresh, so it folds the new write into what it corrects rather than acting on
// a cached value from an earlier pass.
//
// This does not exercise a write landing between reconcileOwnRunningRequests' own HMGET
// and its own Eval, an interior gap of one Redis round trip within a single pass. That
// gap is not deterministically reproducible against an in-process fake Redis with no
// simulated latency. What guarantees against it is structural: the Eval call passes no
// previously-observed value for the script to compare against (see
// TestRunningRequestsIncrDecrScript_AppliesAMultiUnitCorrectionDelta), so there is
// nothing for a write landing in that gap to invalidate.
func TestReconcileOwnRunningRequests_CorrectionLandsDespiteConcurrentRealWrite(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "2").Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)

	// A real request starts on this pod right as the confirming pass is about to run.
	require.NoError(t, client.HIncrBy(ctx, key, own, 1).Err())

	reconcilePasses(store, 1)

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "1", got,
		"the confirmed -2 correction must land on top of the real +1, leaving local(0) + the new real request(1)")
}

func TestReconcileOwnRunningRequests_LeavesFieldThatMatchesLocalCount(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 3)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "3").Err())

	reconcilePasses(store, 3*runningRequestsDriftConfirmPasses)

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "3", got)
}

// Requests coming and going keep the field briefly apart from the local count; that must
// never be mistaken for drift.
func TestReconcileOwnRunningRequests_IgnoresGapThatCloses(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "1").Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	// The request this gateway's field was counting is now reflected locally too.
	pod, ok := store.metaPods.Load(testNamespace + "/" + testPodName)
	require.True(t, ok)
	atomic.StoreInt32(&pod.runningRequests, 1)
	reconcilePasses(store, 2*runningRequestsDriftConfirmPasses)

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "1", got)
}

// The other direction: a field below the local count hides real load from every other
// gateway.
func TestReconcileOwnRunningRequests_RaisesUndercountedField(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 2)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, "gw-other", "1").Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses)

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "2", got)
}

// A pod this gateway has no requests for and no field for must not get a hash created.
func TestReconcileOwnRunningRequests_DoesNotCreateHashForIdlePod(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)

	reconcilePasses(store, 3*runningRequestsDriftConfirmPasses)

	exists, err := client.Exists(ctx, key).Result()
	require.NoError(t, err)
	require.Zero(t, exists)
}

func TestReconcileOwnRunningRequests_ForgetsPodsThatLeftTheCache(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	require.NoError(t, client.HSet(ctx, key, runningRequestsGatewayInstanceID, "1").Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	require.Len(t, store.runningRequestsDrift, 1)

	store.metaPods.Delete(testNamespace + "/" + testPodName)
	reconcilePasses(store, 1)
	require.Empty(t, store.runningRequestsDrift)
}

// driftFaultHook watches the HMGET pipelines reconcileOwnRunningRequests sends: it records the
// largest one, runs onRead (if set) as the read goes out -- after the pass has sampled the
// local count, before Redis answers, which is where real traffic lands on a slow Redis -- and
// fails the next failNext of them. While failEval is set it also fails the correction script.
type driftFaultHook struct {
	maxPipelineLen atomic.Int64
	failNext       atomic.Int64
	failEval       atomic.Bool
	onRead         func()
}

func (h *driftFaultHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *driftFaultHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if isScriptCall(cmd, runningRequestsIncrDecr, runningRequestsIncrDecrScript) && h.failEval.Load() {
			return errors.New("injected eval failure")
		}
		return next(ctx, cmd)
	}
}

func (h *driftFaultHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) > 0 && cmds[0].Name() == "hmget" {
			if n := int64(len(cmds)); n > h.maxPipelineLen.Load() {
				h.maxPipelineLen.Store(n)
			}
			if h.onRead != nil {
				h.onRead()
			}
			if h.failNext.Load() > 0 {
				h.failNext.Add(-1)
				return errors.New("injected read failure")
			}
		}
		return next(ctx, cmds)
	}
}

// newTestDriftedFleet is a store with n pods, each holding a Redis field of 2 against a local
// count of 0 -- a leaked count on every pod -- behind a driftFaultHook.
func newTestDriftedFleet(t *testing.T, n int) (*Store, *redis.Client, *driftFaultHook) {
	t.Helper()
	client := newTestRunningRequestsClient(t)
	hook := &driftFaultHook{}
	client.AddHook(hook)
	store := &Store{redisClient: client}
	for i := 0; i < n; i++ {
		pod := newTestPod(0)
		pod.Name = fmt.Sprintf("pod-drift-%d", i)
		store.metaPods.Store(testNamespace+"/"+pod.Name, pod)
		require.NoError(t, client.HSet(context.Background(),
			runningRequestsKey(testNamespace, pod.Name), runningRequestsGatewayInstanceID, "2").Err())
	}
	return store, client, hook
}

// countDriftedFields is how many of the n pods' own fields still hold the leaked count.
func countDriftedFields(t *testing.T, client *redis.Client, n int) int {
	t.Helper()
	drifted := 0
	for i := 0; i < n; i++ {
		got, err := client.HGet(context.Background(),
			runningRequestsKey(testNamespace, fmt.Sprintf("pod-drift-%d", i)), runningRequestsGatewayInstanceID).Result()
		require.NoError(t, err)
		if got == "2" {
			drifted++
		}
	}
	return drifted
}

// A large pod set must be read in bounded pipelines, and every batch's pods must still be
// corrected, not only the first.
func TestReconcileOwnRunningRequests_ReadsPodsInBoundedBatches(t *testing.T) {
	n := runningRequestsDriftReadBatchSize + 50
	store, client, hook := newTestDriftedFleet(t, n)

	reconcilePasses(store, runningRequestsDriftConfirmPasses)

	require.EqualValues(t, runningRequestsDriftReadBatchSize, hook.maxPipelineLen.Load())
	require.Zero(t, countDriftedFields(t, client, n))
}

// A batch whose read fails says nothing about whether its pods' gaps closed, so those pods
// keep the confirmation progress they had instead of starting over -- while the other
// batch carries on.
func TestReconcileOwnRunningRequests_FailedBatchKeepsDriftState(t *testing.T) {
	n := runningRequestsDriftReadBatchSize + 50
	store, client, hook := newTestDriftedFleet(t, n)

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	require.Len(t, store.runningRequestsDrift, n)

	// The confirming pass loses one batch (which one depends on map iteration order).
	hook.failNext.Store(1)
	reconcilePasses(store, 1)
	left := countDriftedFields(t, client, n)
	require.Contains(t, []int{50, runningRequestsDriftReadBatchSize}, left,
		"exactly the failed batch's pods stay uncorrected")
	require.Len(t, store.runningRequestsDrift, left,
		"the failed batch's pods keep their progress; the corrected ones are done")

	// One clean pass finishes them; restarting the confirmation would take five.
	reconcilePasses(store, 1)
	require.Zero(t, countDriftedFields(t, client, n))
	require.Empty(t, store.runningRequestsDrift)
}

// A request starting during the Redis read moves the local count and then the field, so the
// pass sees them apart by that request even though nothing has drifted. Sustained across the
// confirmation window (a load ramp) that gap used to survive and be "corrected" into a real
// error: the field ended one below the local count.
func TestReconcileOwnRunningRequests_IgnoresTrafficThatMovesDuringTheRead(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 5)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "5").Err()) // field == local: no drift
	pod, ok := store.metaPods.Load(testNamespace + "/" + testPodName)
	require.True(t, ok)
	hook := &driftFaultHook{onRead: func() {
		atomic.AddInt32(&pod.runningRequests, 1)
		require.NoError(t, client.HIncrBy(ctx, key, own, 1).Err())
	}}
	client.AddHook(hook)

	reconcilePasses(store, 3*runningRequestsDriftConfirmPasses)

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(int(atomic.LoadInt32(&pod.runningRequests))), got,
		"the field tracked the local count throughout; no correction should have been applied")
}

// A pass that could not take a clean sample neither advances nor resets a pod's confirmation:
// real drift keeps counting on the clean passes around it.
func TestReconcileOwnRunningRequests_UnsampledPassKeepsDriftProgress(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "2").Err()) // a leaked count
	pod, ok := store.metaPods.Load(testNamespace + "/" + testPodName)
	require.True(t, ok)
	hook := &driftFaultHook{}
	client.AddHook(hook)

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	require.Len(t, store.runningRequestsDrift, 1)

	// A request starts during the read, so this pass has no clean sample. It must not be the
	// confirming pass: counted, it would correct now, and against the moved local count.
	hook.onRead = func() { atomic.StoreInt32(&pod.runningRequests, 1) }
	reconcilePasses(store, 1)
	hook.onRead = nil
	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "2", got, "an unsampled pass must not count toward confirmation")
	require.Len(t, store.runningRequestsDrift, 1, "nor may it discard the progress made so far")

	// The request finishes. One clean pass is now the confirming one; had the unsampled pass
	// reset the state, it would take five more.
	atomic.StoreInt32(&pod.runningRequests, 0)
	reconcilePasses(store, 1)
	got, err = client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "0", got)
}

// A correction that fails to land is not retried on the spot: emitting it spent the confirmation,
// so the pod has to hold its gap for a full window again before the next attempt. That is a delay,
// not a loss -- the field is still corrected once Redis accepts the write.
func TestReconcileOwnRunningRequests_FailedCorrectionIsReconfirmedThenRetried(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "2").Err())
	hook := &driftFaultHook{}
	client.AddHook(hook)

	hook.failEval.Store(true)
	reconcilePasses(store, runningRequestsDriftConfirmPasses)
	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "2", got, "the confirming pass's correction was rejected")
	require.Empty(t, store.runningRequestsDrift, "emitting the correction restarts the confirmation")

	hook.failEval.Store(false)
	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	got, err = client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "2", got, "a full window must be held again before the retry")

	reconcilePasses(store, 1)
	got, err = client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "0", got)
}

// A field that does not parse as a count says nothing about whether the gap closed, so it
// neither advances the confirmation nor discards the progress made before it.
func TestReconcileOwnRunningRequests_UnparseableFieldKeepsDriftProgress(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "2").Err())

	reconcilePasses(store, runningRequestsDriftConfirmPasses-1)
	require.Len(t, store.runningRequestsDrift, 1)

	require.NoError(t, client.HSet(ctx, key, own, "garbage").Err())
	reconcilePasses(store, 1)
	require.Len(t, store.runningRequestsDrift, 1, "an unreadable pass must not discard the progress made so far")
	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "garbage", got, "and must not be mistaken for the confirming pass")

	require.NoError(t, client.HSet(ctx, key, own, "2").Err())
	reconcilePasses(store, 1)
	got, err = client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "0", got, "one readable pass completes the confirmation; a reset would need five more")
}

func TestReconcileOwnRunningRequests_NoRedisIsNoOp(t *testing.T) {
	store := &Store{}
	store.metaPods.Store(testNamespace+"/"+testPodName, newTestPod(1))
	require.NotPanics(t, func() { store.reconcileOwnRunningRequests() })
	require.Empty(t, store.runningRequestsDrift)
}

// The reconcile must actually run from the heartbeat's hygiene pass, not only when called
// directly.
func TestScheduleRunningRequestsHygiene_RepairsDriftedField(t *testing.T) {
	ctx := context.Background()
	store, client, key := newTestReconcileStore(t, 0)
	own := runningRequestsGatewayInstanceID
	require.NoError(t, client.HSet(ctx, key, own, "2").Err())

	for i := 0; i < runningRequestsDriftConfirmPasses; i++ {
		store.scheduleRunningRequestsHygiene()
		require.Eventually(t, func() bool { return !store.runningRequestsHygieneBusy.Load() },
			5*time.Second, time.Millisecond)
	}

	got, err := client.HGet(ctx, key, own).Result()
	require.NoError(t, err)
	require.Equal(t, "0", got)
}

// lostReplyHook runs script and then reports a failure: Redis applied it, but the reply was lost.
type lostReplyHook struct {
	script   *redis.Script
	src      string
	injected atomic.Int32 // replies lost so far
}

func (h *lostReplyHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *lostReplyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := next(ctx, cmd); err != nil || !isScriptCall(cmd, h.script, h.src) {
			return err
		}
		// The drift check's correction runs the same script; only the request's +1 is lost.
		if args := cmd.Args(); args[len(args)-2] != int64(1) {
			return nil
		}
		h.injected.Add(1)
		err := errors.New("injected timeout after the script ran")
		cmd.SetErr(err)
		return err
	}
}
func (h *lostReplyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// hmgetRecorder records the hash keys of the HMGETs the drift check sends.
type hmgetRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (r *hmgetRecorder) hook() *pipelineHook {
	return &pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, cmd := range cmds {
			if cmd.Name() == "hmget" {
				r.keys = append(r.keys, cmd.Args()[1].(string))
			}
		}
		return nil
	}}
}

// take returns the keys recorded since the last call.
func (r *hmgetRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := r.keys
	r.keys = nil
	return keys
}

// Check new pods once, then skip settled idle pods until the next write.
func TestReconcileOwnRunningRequests_ReadsOnlyPodsThatCanBeWrong(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	rec := &hmgetRecorder{}
	client.AddHook(rec.hook())
	store := &Store{redisClient: client}
	for name, local := range map[string]int32{"idle": 0, "idle-written": 0, "busy": 2} {
		pod := newTestPod(local)
		pod.Name = name
		store.metaPods.Store(testNamespace+"/"+name, pod)
	}
	written, busy := runningRequestsKey(testNamespace, "idle-written"), runningRequestsKey(testNamespace, "busy")

	reconcilePasses(store, 1)
	require.ElementsMatch(t, []string{runningRequestsKey(testNamespace, "idle"), written, busy}, rec.take(),
		"new pods must check for a field left by an earlier instance")

	reconcilePasses(store, 1)
	require.Equal(t, []string{busy}, rec.take(),
		"settled idle pods are skipped")

	require.True(t, store.incrPodRunningRequests(testNamespace, "idle-written"))
	reconcilePasses(store, 1)
	require.ElementsMatch(t, []string{written, busy}, rec.take(), "until this gateway writes to it again")
}

// An increment Redis applied but reported as failed (a timeout after the script ran) is never
// decremented, because completion skips the decrement of a failed increment. A drift check that
// runs while the request is in flight finds the field equal to the local count; the pod must
// still be read once it is idle.
func TestReconcileOwnRunningRequests_RepairsAppliedIncrementReportedFailed(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	hook := &lostReplyHook{script: runningRequestsIncrDecr, src: runningRequestsIncrDecrScript}
	client.AddHook(hook)
	store := &Store{redisClient: client}
	pod := newTestPod(0)
	podKey := testNamespace + "/" + testPodName
	store.metaPods.Store(podKey, pod)
	field := func() string {
		val, err := client.HGet(context.Background(), runningRequestsKey(testNamespace, testPodName),
			runningRequestsGatewayInstanceID).Result()
		require.NoError(t, err)
		return val
	}
	ctx := types.NewRoutingContext(context.Background(), "random", "model", "", "lost-reply", "")
	ctx.SetTargetPod(pod.Pod)

	store.addPodStats(ctx, ctx.RequestID, "model")
	require.Eventually(t, func() bool {
		return pod.runningRequestsVersion.Load() > 0
	}, 5*time.Second, time.Millisecond, "the increment did not return")
	require.Equal(t, int32(1), hook.injected.Load(), "the increment's reply must be lost exactly once")
	reconcilePasses(store, 1)
	require.Equal(t, "1", field(), "while in flight the field matches the local count")

	store.donePodStats(ctx, ctx.RequestID, "model", 0)
	require.Zero(t, atomic.LoadInt32(&pod.runningRequests))
	require.Equal(t, "1", field(), "no decrement follows an increment reported as failed")

	reconcilePasses(store, runningRequestsDriftConfirmPasses)
	require.Equal(t, "0", field())
	reconcilePasses(store, 1)
	require.Equal(t, runningRequestsSettled, pod.runningRequestsVersion.Load(), "once the field and the local count are both zero, the pod is left alone")
}

// A write that returns while the drift check reads its pod may have landed after the read, so a
// field read as zero must not clear the mark that write left.
func TestReconcileOwnRunningRequests_KeepsMarkOfWriteReturningDuringTheRead(t *testing.T) {
	store, client, _ := newTestReconcileStore(t, 0) // no field, matching the local 0
	podKey := testNamespace + "/" + testPodName
	pod, ok := store.metaPods.Load(podKey)
	require.True(t, ok)
	hook := &driftFaultHook{onRead: func() { store.noteOwnRunningRequestsWrite(podKey) }}
	client.AddHook(hook)

	reconcilePasses(store, 1)
	require.NotEqual(t, runningRequestsSettled, pod.runningRequestsVersion.Load(), "the pod must be read again on the next pass")

	hook.onRead = nil
	reconcilePasses(store, 1)
	require.Equal(t, runningRequestsSettled, pod.runningRequestsVersion.Load(), "with no write during the read, a zero field and count settle the pod")
}

// Every write to this gateway's own field marks the pod, whether it landed or not: a failed
// write may have left the field wrong.
func TestNoteOwnRunningRequestsWrite_MarksAfterEveryWrite(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	store := &Store{redisClient: client}
	podKey := testNamespace + "/" + testPodName
	pod := newTestPod(0)
	store.metaPods.Store(podKey, pod)
	settle := func() { pod.runningRequestsVersion.Store(runningRequestsSettled) }
	marked := func() bool { return pod.runningRequestsVersion.Load() != runningRequestsSettled }

	settle()
	require.True(t, store.incrPodRunningRequests(testNamespace, testPodName))
	require.True(t, marked(), "a write that landed")

	settle()
	admitted, _ := store.admitRunningRequest(testNamespace, testPodName, 10, 0)
	require.True(t, admitted)
	require.True(t, marked(), "an admission applies the same +1")

	settle()
	client.AddHook(&cmdHook{before: func(_ context.Context, cmd redis.Cmder) error {
		if isScriptCall(cmd, runningRequestsIncrDecr, runningRequestsIncrDecrScript) {
			return errors.New("injected write failure")
		}
		return nil
	}})
	store.decrPodRunningRequests(testNamespace, testPodName)
	require.True(t, marked(), "a write that failed")
}

// A write can complete between deletion and re-add. The replacement must
// reconcile the Redis field even if it never receives a request itself.
func TestReconcileOwnRunningRequests_WriteDuringPodReplacement(t *testing.T) {
	store, client, key := newTestReconcileStore(t, 0)
	podKey := testNamespace + "/" + testPodName
	reconcilePasses(store, 1)
	store.metaPods.Delete(podKey)
	require.True(t, store.incrPodRunningRequests(testNamespace, testPodName))

	replacement := newTestPod(0)
	store.metaPods.Store(podKey, replacement)
	reconcilePasses(store, runningRequestsDriftConfirmPasses)
	got, err := client.HGet(context.Background(), key, runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "0", got)
	reconcilePasses(store, 1)
	require.Equal(t, runningRequestsSettled, replacement.runningRequestsVersion.Load())
}

// A write is recorded twice per request, so recording one for a pod already known to be written
// must not allocate.
func TestNoteOwnRunningRequestsWrite_DoesNotAllocate(t *testing.T) {
	store := &Store{}
	podKey := testNamespace + "/" + testPodName
	store.metaPods.Store(podKey, newTestPod(0))

	require.Zero(t, testing.AllocsPerRun(100, func() { store.noteOwnRunningRequestsWrite(podKey) }))
}

// The TTL refresh runs once per runningRequestsTTLRefreshInterval, not on every hygiene pass;
// a failed refresh is retried on the next pass.
func TestScheduleRunningRequestsHygiene_RefreshesTTLsOncePerInterval(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	var attempts atomic.Int64
	var fail atomic.Bool
	client.AddHook(&pipelineHook{before: func(_ context.Context, cmds []redis.Cmder) error {
		if len(cmds) > 0 && cmds[0].Name() == "pexpire" {
			attempts.Add(1)
			if fail.Load() {
				return errors.New("injected refresh failure")
			}
		}
		return nil
	}})
	clk := newFakeClock()
	store := &Store{redisClient: client, clock: clk.now}
	store.metaPods.Store(testNamespace+"/"+testPodName, newTestPod(1))
	pass := func() {
		t.Helper()
		store.scheduleRunningRequestsHygiene()
		require.Eventually(t, func() bool { return !store.runningRequestsHygieneBusy.Load() },
			5*time.Second, time.Millisecond)
	}

	pass()
	require.EqualValues(t, 1, attempts.Load(), "the first pass refreshes")
	pass()
	require.EqualValues(t, 1, attempts.Load(), "not again within the interval")

	clk.advance(runningRequestsTTLRefreshInterval)
	fail.Store(true)
	pass()
	require.EqualValues(t, 2, attempts.Load(), "due again once the interval has passed")
	pass()
	require.EqualValues(t, 3, attempts.Load(), "a failed refresh is retried on the next pass")

	fail.Store(false)
	pass()
	require.EqualValues(t, 4, attempts.Load())
	pass()
	require.EqualValues(t, 4, attempts.Load(), "a refresh that succeeded waits for the interval again")
}

// The instance ID is the field name in every per-pod hash, so it is kept short, and it must be
// fresh for every process.
func TestNewRunningRequestsGatewayInstanceID_IsShortAndFresh(t *testing.T) {
	a, b := newRunningRequestsGatewayInstanceID(), newRunningRequestsGatewayInstanceID()
	require.NotEqual(t, a, b)
	require.LessOrEqual(t, len(a), 13)
	require.LessOrEqual(t, len(b), 13)
}

// The delta script is sent by SHA. Only the first call against a Redis that has not seen it
// falls back to sending the body.
func TestIncrPodRunningRequests_SendsScriptBySHA(t *testing.T) {
	client := newTestRunningRequestsClient(t)
	counter := &commandCounter{}
	client.AddHook(counter)
	store := &Store{redisClient: client}

	require.True(t, store.incrPodRunningRequests(testNamespace, testPodName))
	require.Equal(t, map[string]int{"evalsha": 1, "eval": 1}, counter.snapshot(),
		"Redis answers NOSCRIPT once, and the body is sent")

	before := counter.snapshot()
	store.decrPodRunningRequests(testNamespace, testPodName)
	require.Equal(t, map[string]int{"evalsha": 1}, counter.since(before))

	field, err := client.HGet(context.Background(), runningRequestsKey(testNamespace, testPodName),
		runningRequestsGatewayInstanceID).Result()
	require.NoError(t, err)
	require.Equal(t, "0", field)
}
