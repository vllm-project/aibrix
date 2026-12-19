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
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	testGatewaySelf = "gw-self"
	testPodName     = "pod-a"
	testNamespace   = "default"
)

func TestGatewayPodSnapshotKeyAndPattern(t *testing.T) {
	key := gatewayPodSnapshotKey("gw-1", testNamespace, testPodName)
	require.Equal(t, "aibrix:pod:gw-1:default:pod-a", key)

	pattern := gatewayPodSnapshotPattern(testNamespace, testPodName)
	require.Equal(t, "aibrix:pod:*:default:pod-a", pattern)
}

func TestUpsertAndGetGatewayPodSnapshot(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	oldGatewayPodName := gatewayPodName
	gatewayPodName = testGatewaySelf
	t.Cleanup(func() { gatewayPodName = oldGatewayPodName })

	pod := &Pod{
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testPodName,
				Namespace: testNamespace,
				UID:       types.UID("uid-a"),
			},
			Spec: v1.PodSpec{
				NodeName: "node-a",
			},
		},
	}
	atomic.StoreInt32(&pod.runningRequests, 7)
	atomic.StoreInt64(&pod.completedRequests, 11)

	store := &Store{redisClient: client}
	require.NoError(t, store.UpsertGatewayPodSnapshot(ctx, pod))

	got, err := store.GetGatewayPodSnapshot(ctx, pod)
	require.NoError(t, err)
	require.Equal(t, testGatewaySelf, got["gateway_instance_id"])
	require.Equal(t, "uid-a", got["pod_uid"])
	require.Equal(t, testPodName, got["pod_name"])
	require.Equal(t, testNamespace, got["namespace"])
	require.Equal(t, "node-a", got["node_name"])
	require.Equal(t, "7", got["requests_running"])
	require.Equal(t, "11", got["seq"])
	require.NotEmpty(t, got["update_time"])
}

func TestGetAllGatewayPodSnapshots(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store := &Store{redisClient: client}
	pod := &Pod{
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testPodName,
				Namespace: testNamespace,
			},
		},
	}

	require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey("gw-1", testNamespace, testPodName),
		map[string]any{"gateway_instance_id": "gw-1", "requests_running": "3"}).Err())
	require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey("gw-2", testNamespace, testPodName),
		map[string]any{"gateway_instance_id": "gw-2", "requests_running": "5"}).Err())
	require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey("gw-9", testNamespace, "pod-b"),
		map[string]any{"gateway_instance_id": "gw-9", "requests_running": "9"}).Err())

	snapshots, err := store.GetAllGatewayPodSnapshots(ctx, pod)
	require.NoError(t, err)
	require.Len(t, snapshots, 2)

	found := map[string]bool{}
	for _, snapshot := range snapshots {
		found[snapshot["gateway_instance_id"]] = true
	}
	require.True(t, found["gw-1"])
	require.True(t, found["gw-2"])
}

func TestInitGatewaySnapshotSyncRefreshesCache(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	oldGatewayPodName := gatewayPodName
	gatewayPodName = testGatewaySelf
	t.Cleanup(func() { gatewayPodName = oldGatewayPodName })

	store := &Store{redisClient: client}
	pod := &Pod{
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testPodName,
				Namespace: testNamespace,
				UID:       types.UID("uid-a"),
			},
			Spec: v1.PodSpec{
				NodeName: "node-a",
			},
		},
	}
	atomic.StoreInt32(&pod.runningRequests, 4)
	atomic.StoreInt64(&pod.completedRequests, 12)
	store.metaPods.Store(testNamespace+"/"+testPodName, pod)

	// Seed one remote gateway snapshot so sync reads cross-gateway keys too.
	require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey("gw-remote", testNamespace, testPodName),
		map[string]any{
			"gateway_instance_id": "gw-remote",
			"namespace":           testNamespace,
			"pod_name":            testPodName,
			"requests_running":    "2",
		}).Err())

	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })

	var cache map[string][]map[string]string
	require.Eventually(t, func() bool {
		cache = groupedSnapshotCache(store)
		return len(cache[utils.GeneratePodKey(testNamespace, testPodName)]) >= 2
	}, 2*time.Second, 50*time.Millisecond)

	entries := cache[utils.GeneratePodKey(testNamespace, testPodName)]
	require.Len(t, entries, 2)

	var foundSelf, foundRemote bool
	for _, fields := range entries {
		switch fields["gateway_instance_id"] {
		case testGatewaySelf:
			foundSelf = true
			require.Equal(t, "4", fields["requests_running"])
			require.Equal(t, "12", fields["seq"])
		case "gw-remote":
			foundRemote = true
			require.Equal(t, "2", fields["requests_running"])
		}
	}
	require.True(t, foundSelf)
	require.True(t, foundRemote)

	// The tick that published the snapshot also published the other gateways' sums.
	require.Eventually(t, func() bool { return store.gatewayRemoteRunning.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(2), store.gatewayRemoteRunning.Load().freshCount(utils.GeneratePodKey(testNamespace, testPodName), time.Now()))
	// End to end through the tick: the estimate the candidate stage reads adds the remote
	// gateway's 2 to this gateway's own 4. A tick that published a stale or zero read time
	// would make the estimate drop the remote count and report 4.
	assert.Equal(t, int64(6), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})[utils.GeneratePodKey(testNamespace, testPodName)])
}

// The in-memory estimate is this gateway's live count plus the other gateways' last snapshot.
func TestGetPodsRunningRequestsApproxAddsRemoteSnapshot(t *testing.T) {
	store := &Store{}
	pod := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&pod.runningRequests, 4)
	store.metaPods.Store("ns/a", pod)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{
		"ns/a": {{count: 2, readAt: time.Now()}}}})
	assert.Equal(t, int64(6), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
	// This gateway's own count is read live, not from what it last wrote to Redis.
	atomic.StoreInt32(&pod.runningRequests, 9)
	assert.Equal(t, int64(11), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
	// A count last read longer ago than remoteRunningMaxAge is ignored.
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{
		"ns/a": {{count: 2, readAt: time.Now().Add(-remoteRunningMaxAge - time.Millisecond)}}}})
	assert.Equal(t, int64(9), store.GetPodsRunningRequestsApprox([]*v1.Pod{pod.Pod})["ns/a"])
}

func TestGetPodRunningRequestsApproxMatchesBatch(t *testing.T) {
	store := &Store{}
	pod := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&pod.runningRequests, 4)
	store.metaPods.Store("ns/a", pod)
	store.gatewayRemoteRunning.Store(&remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{
		"ns/a": {{count: 2, readAt: time.Now()}}}})

	got, ok := store.GetPodRunningRequestsApprox(pod.Pod)
	assert.True(t, ok)
	assert.Equal(t, int64(6), got)

	gotByKey, ok := store.GetPodRunningRequestsApproxByKey("ns/a")
	assert.True(t, ok)
	assert.Equal(t, int64(6), gotByKey)

	_, ok = store.GetPodRunningRequestsApproxByKey("")
	assert.False(t, ok)
	_, ok = store.GetPodRunningRequestsApproxByKey("ns/missing")
	assert.False(t, ok)

	_, ok = store.GetPodRunningRequestsApprox(nil)
	assert.False(t, ok)
	_, ok = store.GetPodRunningRequestsApprox(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "ns"}})
	assert.False(t, ok)
}

func TestRemoteRunningByPodSkipsSelfAndSumsOthers(t *testing.T) {
	snapshot := func(gw, pod, running string) map[string]string {
		return map[string]string{"gateway_instance_id": gw, "namespace": "ns", "pod_name": pod, "requests_running": running}
	}
	raw := map[string]map[string]string{
		"self/a": snapshot("self", "a", "5"),
		"gw-1/a": snapshot("gw-1", "a", "2"),
		"gw-2/a": snapshot("gw-2", "a", "3"),
		"self/b": snapshot("self", "b", "7"),
		"gw-1/c": snapshot("gw-1", "c", "not a number"),
		"gw-1/?": {"gateway_instance_id": "gw-1", "requests_running": "4"},
	}
	now := time.Now()
	fresh, stale := now, now.Add(-remoteRunningMaxAge-time.Millisecond)
	readAt := map[string]time.Time{"self/a": stale, "gw-1/a": fresh, "gw-2/a": fresh, "self/b": fresh, "gw-1/c": fresh, "gw-1/?": fresh}
	snap := remoteRunningByPod(raw, readAt, "self")
	// Only the other gateways' snapshots of pods with an identity and a positive count are kept,
	// each with its own read time.
	assert.ElementsMatch(t, []remoteRunningEntry{{count: 2, readAt: fresh}, {count: 3, readAt: fresh}}, snap.entries["ns/a"])
	assert.Len(t, snap.entries, 1)
	assert.Equal(t, int64(5), snap.freshCount("ns/a", now))
}

// requests_running is written with strconv.Itoa. A value that is not an int64 (from another writer
// or a corrupt hash) must be skipped, not converted: int64(NaN) or int64(+Inf) is a huge negative
// number that would make the pod look like the emptiest candidate (#3448 review).
func TestRemoteRunningByPodSkipsCountsThatAreNotPositiveIntegers(t *testing.T) {
	now := time.Now()
	raw := map[string]map[string]string{}
	readAt := map[string]time.Time{}
	for i, v := range []string{"NaN", "+Inf", "-Inf", "1e30", "9223372036854775808", "2.5", "-3", "0", "", "2"} {
		key := fmt.Sprintf("gw-%d/a", i)
		raw[key] = map[string]string{"gateway_instance_id": fmt.Sprintf("gw-%d", i), "namespace": "ns", "pod_name": "a", "requests_running": v}
		readAt[key] = now
	}
	snap := remoteRunningByPod(raw, readAt, "self")
	assert.Equal(t, []remoteRunningEntry{{count: 2, readAt: now}}, snap.entries["ns/a"], "only the integer 2 is a count")
	assert.Equal(t, int64(2), snap.freshCount("ns/a", now))
}

// freshCount saturates instead of wrapping when the counts it sums exceed int64.
func TestRemoteRunningSnapshotFreshCountSaturates(t *testing.T) {
	now := time.Now()
	snap := &remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{
		"ns/a": {{count: math.MaxInt64, readAt: now}, {count: 1, readAt: now}},
	}}
	assert.Equal(t, int64(math.MaxInt64), snap.freshCount("ns/a", now))
}

// freshCount judges each other-gateway snapshot of a pod on its own read time: a tick that runs
// out of time leaves a scattered share of keys unread, and dropping a pod's whole remote count
// because one of its G-1 snapshots is stale would drop most pods once there are several gateways
// (#3448 review). Only a pod whose snapshots are all stale falls back to 0.
func TestRemoteRunningSnapshotFreshCountJudgesEachSnapshot(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-remoteRunningMaxAge)                    // still within the limit
	stale := now.Add(-remoteRunningMaxAge - time.Millisecond) // just past it
	snap := &remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{
		"ns/mixed":     {{count: 2, readAt: fresh}, {count: 3, readAt: stale}, {count: 4, readAt: now}},
		"ns/all-stale": {{count: 5, readAt: stale}, {count: 6, readAt: stale}},
	}}
	assert.Equal(t, int64(6), snap.freshCount("ns/mixed", now), "the stale snapshot alone is left out")
	assert.Equal(t, int64(0), snap.freshCount("ns/all-stale", now), "a pod with no fresh snapshot falls back to 0")
	assert.Equal(t, int64(0), snap.freshCount("ns/unknown", now))
}

func TestGetPodsRunningRequestsApproxWithoutSnapshot(t *testing.T) {
	store := &Store{}
	known := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&known.runningRequests, 3)
	store.metaPods.Store("ns/a", known)
	unknown := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	assert.Equal(t, map[string]int64{"ns/a": 3}, store.GetPodsRunningRequestsApprox([]*v1.Pod{known.Pod, unknown, nil}),
		"without a snapshot it is this gateway's own count; pods the cache does not know are omitted")
}

func TestInitGatewaySnapshotSyncHGetAllBatchingLoadsAllKeys(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	oldGatewayPodName := gatewayPodName
	gatewayPodName = testGatewaySelf
	t.Cleanup(func() { gatewayPodName = oldGatewayPodName })

	store := &Store{redisClient: client}
	n := gatewaySnapshotHGetAllBatchSize + 50
	for i := range n {
		podName := fmt.Sprintf("pod-batch-%d", i)
		gw := fmt.Sprintf("gw-batch-%d", i)
		require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey(gw, testNamespace, podName),
			map[string]any{
				"gateway_instance_id": gw,
				"namespace":           testNamespace,
				"pod_name":            podName,
				"requests_running":    "1",
			}).Err())
	}

	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })

	require.Eventually(t, func() bool { return len(groupedSnapshotCache(store)) >= n }, 3*time.Second, 50*time.Millisecond)

	cache := groupedSnapshotCache(store)
	require.Len(t, cache, n)
	for i := range n {
		pk := utils.GeneratePodKey(testNamespace, fmt.Sprintf("pod-batch-%d", i))
		require.Len(t, cache[pk], 1)
		require.Equal(t, "1", cache[pk][0]["requests_running"])
	}
}

// snapshotFaultHook injects Redis failures into the snapshot sync: SCAN fails while failScan
// is set, and any pipeline carrying an HGETALL fails while failReads is set.
type snapshotFaultHook struct {
	failScan  atomic.Bool
	failReads atomic.Bool
}

func (h *snapshotFaultHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *snapshotFaultHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "scan" && h.failScan.Load() {
			return errors.New("injected scan failure")
		}
		return next(ctx, cmd)
	}
}

func (h *snapshotFaultHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.failReads.Load() {
			for _, cmd := range cmds {
				if cmd.Name() == "hgetall" {
					return errors.New("injected read failure")
				}
			}
		}
		return next(ctx, cmds)
	}
}

// newSnapshotSyncUnderTest starts the snapshot sync against a miniredis holding one remote
// gateway's snapshot of testPodName, with failures injectable through the returned hook.
func newSnapshotSyncUnderTest(t *testing.T) (store *Store, client *redis.Client, hook *snapshotFaultHook, remoteKey string) {
	t.Helper()
	return newSnapshotSyncUnderTestWithClock(t, nil)
}

// newSnapshotSyncUnderTestWithClock is newSnapshotSyncUnderTest with the store's snapshot clock
// set before the sync starts (nil keeps time.Now).
func newSnapshotSyncUnderTestWithClock(t *testing.T, clock func() time.Time) (store *Store, client *redis.Client, hook *snapshotFaultHook, remoteKey string) {
	t.Helper()
	mr := miniredis.RunT(t)
	client = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook = &snapshotFaultHook{}
	client.AddHook(hook)

	oldGatewayPodName := gatewayPodName
	gatewayPodName = testGatewaySelf
	t.Cleanup(func() { gatewayPodName = oldGatewayPodName })

	remoteKey = gatewayPodSnapshotKey("gw-remote", testNamespace, testPodName)
	setRemoteRunning(t, client, remoteKey, "2")

	store = &Store{redisClient: client, snapshotClock: clock}
	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })
	return store, client, hook, remoteKey
}

func setRemoteRunning(t *testing.T, client *redis.Client, key, running string) {
	t.Helper()
	require.NoError(t, client.HSet(context.Background(), key, map[string]any{
		"gateway_instance_id": "gw-remote",
		"namespace":           testNamespace,
		"pod_name":            testPodName,
		"requests_running":    running,
	}).Err())
}

// groupedSnapshotCache groups the published raw snapshot (Redis key -> fields) by pod key, the view
// most of these tests assert on; nil while nothing has been published.
func groupedSnapshotCache(store *Store) map[string][]map[string]string {
	raw := store.gatewaySnapshotCache.Load()
	if raw == nil {
		return nil
	}
	return groupSnapshotsByPod(raw.(map[string]map[string]string))
}

// groupSnapshotsByPod keys the per-gateway snapshots by pod key (namespace/name) so tests can
// look up all snapshots for a pod in O(1) without scanning the full cache. A hash under the
// snapshot prefix that lacks either field was not written by a gateway (or is malformed); it has
// no pod to attach to, so grouping it would only add a bogus key such as "/".
func groupSnapshotsByPod(raw map[string]map[string]string) map[string][]map[string]string {
	grouped := make(map[string][]map[string]string, len(raw))
	for _, fields := range raw {
		namespace, podName := fields["namespace"], fields["pod_name"]
		if namespace == "" || podName == "" {
			continue
		}
		pKey := utils.GeneratePodKey(namespace, podName)
		grouped[pKey] = append(grouped[pKey], fields)
	}
	return grouped
}

// cachedRemoteRunning is the requests_running the sync cache currently holds for the remote
// gateway's snapshot of testPodName; ok is false when the cache or that entry is absent.
func cachedRemoteRunning(store *Store) (running string, ok bool) {
	cache := groupedSnapshotCache(store)
	if cache == nil {
		return "", false
	}
	entries := cache[utils.GeneratePodKey(testNamespace, testPodName)]
	if len(entries) != 1 {
		return "", false
	}
	return entries[0]["requests_running"], true
}

// A scan that fails used to break out of the scan loop and replace the cache with an empty (or
// partial) map, dropping every other gateway's contribution until the next successful tick.
func TestInitGatewaySnapshotSync_KeepsPreviousSnapshotWhenScanFails(t *testing.T) {
	store, client, hook, remoteKey := newSnapshotSyncUnderTest(t)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond, "sync must populate the remote snapshot before the failure")

	hook.failScan.Store(true)
	// Change the value behind the failure so a cache that merely happens to equal "2" cannot pass.
	setRemoteRunning(t, client, remoteKey, "9")
	require.Never(t, func() bool { v, ok := cachedRemoteRunning(store); return !ok || v != "2" },
		10*gatewaySnapshotSyncInterval, 20*time.Millisecond, "a failed scan must keep the last known snapshot")

	hook.failScan.Store(false)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "9" },
		2*time.Second, 20*time.Millisecond, "the next successful tick must pick up the new value")
}

// A failed HGETALL batch keeps only those keys' last known values; it must not blank them.
func TestInitGatewaySnapshotSync_KeepsPreviousValuesWhenReadFails(t *testing.T) {
	store, client, hook, remoteKey := newSnapshotSyncUnderTest(t)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond)

	hook.failReads.Store(true)
	setRemoteRunning(t, client, remoteKey, "9")
	require.Never(t, func() bool { v, ok := cachedRemoteRunning(store); return !ok || v != "2" },
		10*gatewaySnapshotSyncInterval, 20*time.Millisecond, "a failed read must keep the key's last known value")

	hook.failReads.Store(false)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "9" },
		2*time.Second, 20*time.Millisecond)
}

// Carrying a value over is only for a failed scan or read. A key the scan no longer returns is
// really gone (the gateway's snapshot expired) and must leave the cache.
func TestInitGatewaySnapshotSync_DropsKeyThatLeftRedis(t *testing.T) {
	store, client, _, remoteKey := newSnapshotSyncUnderTest(t)
	require.Eventually(t, func() bool { _, ok := cachedRemoteRunning(store); return ok },
		2*time.Second, 20*time.Millisecond)

	require.NoError(t, client.Del(context.Background(), remoteKey).Err())

	require.Eventually(t, func() bool {
		cache := groupedSnapshotCache(store)
		return cache != nil && len(cache) == 0
	}, 2*time.Second, 20*time.Millisecond, "a key absent from a successful scan must not be carried over")
}

// Before any scan has succeeded there is no snapshot to keep. Publishing an empty one would
// read as "no other gateway has requests running", so the cache and gatewayRemoteRunning stay
// unset instead (syncRunningRequestsGlobally skips the update while gatewayRemoteRunning is nil).
func TestInitGatewaySnapshotSync_PublishesNothingBeforeFirstSuccessfulScan(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &snapshotFaultHook{}
	hook.failScan.Store(true)
	client.AddHook(hook)

	store := &Store{redisClient: client}
	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })

	require.Never(t, func() bool {
		return store.gatewaySnapshotCache.Load() != nil || store.gatewayRemoteRunning.Load() != nil
	}, 10*gatewaySnapshotSyncInterval, 20*time.Millisecond)

	hook.failScan.Store(false)
	require.Eventually(t, func() bool { return store.gatewaySnapshotCache.Load() != nil },
		2*time.Second, 20*time.Millisecond)
}

// A hash under the snapshot prefix that lacks its namespace or pod_name (written by another
// tool, or malformed) has no pod to attach to; grouping it would put keys like "/" in the cache.
func TestInitGatewaySnapshotSync_SkipsSnapshotsMissingPodIdentity(t *testing.T) {
	ctx := context.Background()
	store, client, _, remoteKey := newSnapshotSyncUnderTest(t)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond)

	for gw, fields := range map[string]map[string]any{
		"gw-bad-none":      {"gateway_instance_id": "gw-bad-none", "requests_running": "1"},
		"gw-bad-no-pod":    {"gateway_instance_id": "gw-bad-no-pod", "namespace": testNamespace, "requests_running": "1"},
		"gw-bad-no-ns":     {"gateway_instance_id": "gw-bad-no-ns", "pod_name": testPodName, "requests_running": "1"},
		"gw-bad-empty-val": {"gateway_instance_id": "gw-bad-empty-val", "namespace": "", "pod_name": "", "requests_running": "1"},
	} {
		require.NoError(t, client.HSet(ctx, gatewayPodSnapshotKey(gw, testNamespace, testPodName), fields).Err())
	}
	// The scan that sees this value also sees every malformed hash above, written before it.
	setRemoteRunning(t, client, remoteKey, "3")
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "3" },
		2*time.Second, 20*time.Millisecond)

	cache := groupedSnapshotCache(store)
	require.Len(t, cache, 1, "only the well-formed snapshot is grouped; got keys %v", cache)
	require.Contains(t, cache, utils.GeneratePodKey(testNamespace, testPodName))
	require.Len(t, cache[utils.GeneratePodKey(testNamespace, testPodName)], 1)
	// The remote counts are built from the same raw read and must skip the same hashes.
	entries := store.gatewayRemoteRunning.Load().entries
	require.Len(t, entries, 1, "only the well-formed snapshot is counted; got pods %v", entries)
	require.Equal(t, int64(3), store.gatewayRemoteRunning.Load().freshCount(utils.GeneratePodKey(testNamespace, testPodName), time.Now()))
}

// The scan-failure twin of PublishesNothingBeforeFirstSuccessfulScan: when every read fails on the
// first tick there is no earlier value to fall back to, so the keys simply vanish from the result.
// Publishing that would be an empty map -- which, unlike nil, syncRunningRequestsGlobally treats as
// "no other gateway has requests running".
func TestInitGatewaySnapshotSync_PublishesNothingBeforeFirstSuccessfulRead(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &snapshotFaultHook{}
	hook.failReads.Store(true)
	client.AddHook(hook)
	setRemoteRunning(t, client, gatewayPodSnapshotKey("gw-remote", testNamespace, testPodName), "2")

	store := &Store{redisClient: client}
	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })

	require.Never(t, func() bool {
		return store.gatewaySnapshotCache.Load() != nil || store.gatewayRemoteRunning.Load() != nil
	}, 10*gatewaySnapshotSyncInterval, 20*time.Millisecond, "an unread first snapshot must not be published")

	hook.failReads.Store(false)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond, "the first tick that reads every key must publish")
}

// A key Redis rejects outright (here a string under the snapshot prefix, so HGETALL answers
// WRONGTYPE) fails the same way every tick. It must be skipped, not treated as unread: otherwise it
// would hold back the first snapshot forever, and in steady state pin every key sharing its pipeline
// to a stale value.
func TestInitGatewaySnapshotSync_SkipsKeysRedisRejects(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Set(ctx, "aibrix:pod:not-a-snapshot", "x", 0).Err())
	remoteKey := gatewayPodSnapshotKey("gw-remote", testNamespace, testPodName)
	setRemoteRunning(t, client, remoteKey, "2")

	store := &Store{redisClient: client}
	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })

	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond, "a rejected key must not block the first snapshot")

	setRemoteRunning(t, client, remoteKey, "9")
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "9" },
		2*time.Second, 20*time.Millisecond, "nor may it freeze the keys read in the same pipeline")
	cache := store.gatewaySnapshotCache.Load().(map[string]map[string]string)
	require.Len(t, cache, 1, "the rejected key is not a snapshot and must not appear in the cache")
}

// capturedErrorLog records what a rateLimitedErrorLog would have written at Error level.
type capturedErrorLog struct {
	mu    sync.Mutex
	lines []capturedErrorLine
}

type capturedErrorLine struct {
	msg        string
	suppressed int
}

func (c *capturedErrorLog) emit(_ error, msg string, keysAndValues ...interface{}) {
	line := capturedErrorLine{msg: msg}
	for i := 0; i+1 < len(keysAndValues); i += 2 {
		if keysAndValues[i] == "suppressedSinceLastLog" {
			line.suppressed, _ = keysAndValues[i+1].(int)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *capturedErrorLog) snapshot() []capturedErrorLine {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedErrorLine(nil), c.lines...)
}

func newCapturingErrorLog(interval time.Duration) (*rateLimitedErrorLog, *capturedErrorLog) {
	captured := &capturedErrorLog{}
	l := newRateLimitedErrorLog(interval)
	l.emit = captured.emit
	return l, captured
}

// A failure that recurs every tick is logged once per interval, with a count of what it
// stands for; different kinds of failure are limited independently, so one cannot hide another.
func TestRateLimitedErrorLog(t *testing.T) {
	now := time.Unix(1000, 0)
	l, captured := newCapturingErrorLog(30 * time.Second)
	l.now = func() time.Time { return now }
	err := errors.New("boom")

	l.log("scan", err, "scan failed")
	l.log("scan", err, "scan failed")
	l.log("scan", err, "scan failed")
	l.log("read", err, "read failed")
	require.Equal(t, []capturedErrorLine{{"scan failed", 0}, {"read failed", 0}}, captured.snapshot(),
		"the first occurrence of each event is logged; repeats within the interval are not")

	now = now.Add(29 * time.Second)
	l.log("scan", err, "scan failed")
	require.Len(t, captured.snapshot(), 2, "still inside the interval")

	now = now.Add(time.Second)
	l.log("scan", err, "scan failed")
	lines := captured.snapshot()
	require.Len(t, lines, 3)
	require.Equal(t, capturedErrorLine{"scan failed", 3}, lines[2],
		"the next line says how many occurrences were swallowed since the last one")
}

// startSnapshotSyncWithErrorLog starts the sync over a miniredis holding one remote snapshot,
// with its Error log captured. The interval is long enough that a test sees at most one line per
// kind of failure, however many 100ms ticks it runs for.
func startSnapshotSyncWithErrorLog(t *testing.T, hook *snapshotFaultHook) (*Store, *capturedErrorLog) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(hook)
	setRemoteRunning(t, client, gatewayPodSnapshotKey("gw-remote", testNamespace, testPodName), "2")

	errLog, captured := newCapturingErrorLog(time.Hour)
	store := &Store{redisClient: client, gatewaySnapshotErrorLog: errLog}
	stopCh := make(chan struct{})
	initGatewaySnapshotSync(store, stopCh)
	t.Cleanup(func() { close(stopCh) })
	return store, captured
}

func requireOneErrorLine(t *testing.T, captured *capturedErrorLog, wantInMsg string) {
	t.Helper()
	require.Eventually(t, func() bool { return len(captured.snapshot()) >= 1 },
		2*time.Second, 20*time.Millisecond, "a failing sync must reach the Error log")
	require.Never(t, func() bool { return len(captured.snapshot()) > 1 },
		10*gatewaySnapshotSyncInterval, 20*time.Millisecond, "and only once, however many ticks fail")
	require.Contains(t, captured.snapshot()[0].msg, wantInMsg)
}

// Keep-last makes a failed scan invisible at V(4): the snapshot just stops refreshing. It has to
// surface at Error level, once per interval.
func TestInitGatewaySnapshotSync_LogsFailedScansAtErrorLevel(t *testing.T) {
	hook := &snapshotFaultHook{}
	hook.failScan.Store(true)
	_, captured := startSnapshotSyncWithErrorLog(t, hook)

	requireOneErrorLine(t, captured, "cannot scan Redis")
}

func TestInitGatewaySnapshotSync_LogsFailedFirstReadAtErrorLevel(t *testing.T) {
	hook := &snapshotFaultHook{}
	hook.failReads.Store(true)
	_, captured := startSnapshotSyncWithErrorLog(t, hook)

	requireOneErrorLine(t, captured, "not publishing the first snapshot")
}

// A healthy sync logs nothing at Error level, and a later read failure is reported as the
// snapshot holding its previous values.
func TestInitGatewaySnapshotSync_LogsReadFailureAfterHealthyTicks(t *testing.T) {
	hook := &snapshotFaultHook{}
	store, captured := startSnapshotSyncWithErrorLog(t, hook)
	require.Eventually(t, func() bool { v, ok := cachedRemoteRunning(store); return ok && v == "2" },
		2*time.Second, 20*time.Millisecond)
	require.Never(t, func() bool { return len(captured.snapshot()) > 0 },
		5*gatewaySnapshotSyncInterval, 20*time.Millisecond, "a healthy sync must not log at Error level")

	hook.failReads.Store(true)
	requireOneErrorLine(t, captured, "carrying their last values over")
}

// syncRunningRequestsGlobally reads gatewayRemoteRunning, and the first-tick fix depends on how
// it treats the two kinds of "no data": an unset snapshot must leave the metric alone, while a
// published empty one is a real answer (no other gateway has requests) and yields this gateway's
// local count alone. A remote count last read longer than remoteRunningMaxAge ago is left out,
// as the candidate stage leaves it out (#3441).
func TestSyncRunningRequestsGlobally_RemoteRunningContract(t *testing.T) {
	podKey := utils.GeneratePodKey(testNamespace, testPodName)
	const stale = 7.0 // what the metric held before the call
	now := time.Now()

	tests := []struct {
		name string
		snap *remoteRunningSnapshot // nil leaves gatewayRemoteRunning unset
		want float64
	}{
		{name: "unset snapshot leaves the metric alone", snap: nil, want: stale},
		{name: "published empty snapshot counts only the local requests", snap: &remoteRunningSnapshot{}, want: 3},
		{
			name: "adds other gateways' count read within remoteRunningMaxAge",
			snap: &remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{podKey: {{count: 5, readAt: now}}}},
			want: 8,
		},
		{
			name: "leaves out other gateways' count read longer than remoteRunningMaxAge ago",
			snap: &remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{podKey: {
				{count: 5, readAt: now.Add(-remoteRunningMaxAge - time.Millisecond)}}}},
			want: 3,
		},
		{
			name: "adds only the other gateways' snapshots read within remoteRunningMaxAge",
			snap: &remoteRunningSnapshot{entries: map[string][]remoteRunningEntry{podKey: {
				{count: 5, readAt: now.Add(-remoteRunningMaxAge - time.Millisecond)}, {count: 2, readAt: now}}}},
			want: 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &Store{}
			if tt.snap != nil {
				store.gatewayRemoteRunning.Store(tt.snap)
			}
			pod := newTestPod(3)
			pod.Metrics.Store(metrics.RealtimeNumRequestsRunning, MetricRecord{Value: &metrics.SimpleMetricValue{Value: stale}, Timestamp: time.Now()})

			store.syncRunningRequestsGlobally(pod)

			got, ok := pod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
			require.True(t, ok)
			require.Equal(t, tt.want, got.Value.GetSimpleValue())
		})
	}
}

// snapshotFreshness feeds aibrix_gateway_snapshot_remote_keys and
// aibrix_gateway_snapshot_oldest_read_age_seconds: the other gateways' keys of a published tick,
// by whether the tick read them, carried them within remoteRunningMaxAge, or carried them past
// it, and the age of the least recently read one. This gateway's own keys and keys without pod
// identity are not counted, as remoteRunningByPod does not count them.
func TestSnapshotFreshnessCountsOtherGatewaysKeysByState(t *testing.T) {
	start := time.Now()
	snapshot := func(gw string) map[string]string {
		return map[string]string{"gateway_instance_id": gw, "namespace": "ns", "pod_name": "a", "requests_running": "1"}
	}
	raw := map[string]map[string]string{
		"fresh-1":    snapshot("gw-1"),
		"fresh-2":    snapshot("gw-2"),
		"carried":    snapshot("gw-3"),
		"at-limit":   snapshot("gw-4"),
		"stale":      snapshot("gw-5"),
		"self-stale": snapshot("self"),
		"no-pod":     {"gateway_instance_id": "gw-6", "requests_running": "1"},
	}
	readAt := map[string]time.Time{
		"fresh-1":    start,
		"fresh-2":    start,
		"carried":    start.Add(-300 * time.Millisecond),
		"at-limit":   start.Add(-remoteRunningMaxAge),
		"stale":      start.Add(-3 * time.Second),
		"self-stale": start.Add(-time.Hour),
		"no-pod":     start.Add(-time.Hour),
	}
	fresh, carried, stale, oldest := snapshotFreshness(raw, readAt, "self", start)
	assert.Equal(t, 2, fresh)
	assert.Equal(t, 2, carried, "a key exactly remoteRunningMaxAge old still counts, as in freshCount")
	assert.Equal(t, 1, stale)
	assert.Equal(t, 3*time.Second, oldest, "this gateway's own and malformed keys do not set the oldest age")

	fresh, carried, stale, oldest = snapshotFreshness(nil, nil, "self", start)
	assert.Equal(t, [4]any{0, 0, 0, time.Duration(0)}, [4]any{fresh, carried, stale, oldest}, "no other gateways' keys")
}

// A key of raw without a read time cannot be aged: read as the zero time it would report an
// oldest age of about two thousand years. It counts as stale and does not set the oldest age.
func TestSnapshotFreshnessCountsKeysWithoutReadTimeAsStale(t *testing.T) {
	start := time.Now()
	snapshot := map[string]string{"gateway_instance_id": "gw-1", "namespace": "ns", "pod_name": "a", "requests_running": "1"}
	raw := map[string]map[string]string{"read": snapshot, "unread": snapshot}
	readAt := map[string]time.Time{"read": start.Add(-300 * time.Millisecond)}

	fresh, carried, stale, oldest := snapshotFreshness(raw, readAt, "self", start)
	assert.Equal(t, [4]any{0, 1, 1, 300 * time.Millisecond}, [4]any{fresh, carried, stale, oldest},
		"the key without a read time is stale and the oldest age comes from the key that has one")
}

// These tests pin how old the other gateways' counts that GetPodsRunningRequestsApprox adds
// may be. remoteRunningMaxAge promises that a count older than it is dropped, so the candidate
// stage falls back to this gateway's own counts. A tick that cannot read some keys carries
// their last known values over, but publishes the result with that tick's start time, so a
// count that has not been read for any length of time still looks fresh.

// addTestMetaPod adds a pod to store.metaPods, so the sync also writes this gateway's snapshot of
// it and GetPodsRunningRequestsApprox reports it.
func addTestMetaPod(t *testing.T, store *Store, name string) *v1.Pod {
	t.Helper()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
	store.metaPods.Store(utils.GeneratePodKey(testNamespace, name), &Pod{Pod: pod})
	return pod
}

// fakeClock is a snapshot clock the test moves by hand, so counts can be aged past
// remoteRunningMaxAge without sleeping. Safe for the sync goroutine to read concurrently.
type fakeClock struct{ nanos atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.nanos.Store(time.Now().UnixNano())
	return c
}

func (c *fakeClock) now() time.Time          { return time.Unix(0, c.nanos.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.nanos.Add(int64(d)) }

// waitForPublishes waits until the sync has published n more snapshots. Each publish swaps
// gatewayRemoteRunning for a new pointer, and loading it is what orders this goroutine after
// the tick that published it.
func waitForPublishes(t *testing.T, store *Store, n int) {
	t.Helper()
	for range n {
		prev := store.gatewayRemoteRunning.Load()
		require.Eventually(t, func() bool { return store.gatewayRemoteRunning.Load() != prev },
			2*time.Second, 5*time.Millisecond, "the sync must keep publishing")
	}
}

func approxRunning(store *Store, pod *v1.Pod) int64 {
	return store.GetPodsRunningRequestsApprox([]*v1.Pod{pod})[utils.GeneratePodKey(pod.Namespace, pod.Name)]
}

// Every read fails from some point on. A single failed read keeps the last value (#3325): the
// count read moments ago is still added. But it stops being refreshed, so once it is older than
// remoteRunningMaxAge it must no longer be added, even though every tick republishes it.
func TestRemoteRunningApprox_DropsCountsNotReadWithinMaxAge(t *testing.T) {
	clk := newFakeClock()
	store, client, hook, remoteKey := newSnapshotSyncUnderTestWithClock(t, clk.now)
	pod := addTestMetaPod(t, store, testPodName)
	require.Eventually(t, func() bool { return approxRunning(store, pod) == 2 },
		2*time.Second, 20*time.Millisecond, "the remote count must be read before the failure")

	hook.failReads.Store(true)
	// The clock has not moved, so the carried value is within remoteRunningMaxAge on every one
	// of these ticks and must still be added. The value in Redis stays 2 meanwhile, so a read
	// already in flight when the failure began cannot make this pass or fail for the wrong reason.
	waitForPublishes(t, store, 3)
	require.Equal(t, int64(2), approxRunning(store, pod), "a count read moments ago must still be added after a failed read")

	// The remote gateway's requests finish while this gateway cannot read them, and time passes
	// beyond the limit. Ticks after that republish the carried value with their own start; it
	// must be judged by when it was read.
	setRemoteRunning(t, client, remoteKey, "0")
	clk.advance(remoteRunningMaxAge + time.Millisecond)
	waitForPublishes(t, store, 2)
	require.Equal(t, int64(0), approxRunning(store, pod),
		"a remote count last read more than remoteRunningMaxAge ago must not be added")
}

// tailTimeoutHook makes the HGETALL batch holding tailKey run into the tick's deadline, as a
// tick that has more keys to read than its 100 ms allow does: the batches before it succeed and
// the rest fail with context.DeadlineExceeded. It is active between slow and release being
// closed. Closing release also ends the wait of a batch in flight, so ticks the sync still runs
// after the test are as quick as in any other test (it sees its stop channel only between
// ticks) instead of each lasting until its deadline.
type tailTimeoutHook struct {
	tailKey string
	slow    chan struct{}
	release chan struct{}
}

func (h *tailTimeoutHook) active() bool {
	select {
	case <-h.release:
		return false
	default:
	}
	select {
	case <-h.slow:
		return true
	default:
		return false
	}
}

func (h *tailTimeoutHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *tailTimeoutHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

func (h *tailTimeoutHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.active() {
			for _, cmd := range cmds {
				if cmd.Name() == "hgetall" && len(cmd.Args()) > 1 && cmd.Args()[1] == h.tailKey {
					select {
					case <-ctx.Done():
					case <-h.release:
						return next(ctx, cmds)
					}
					for _, c := range cmds {
						c.SetErr(ctx.Err())
					}
					return ctx.Err()
				}
			}
		}
		return next(ctx, cmds)
	}
}

// The realistic case: one batch of keys keeps running out of time on every tick while the
// batches before it are read. The pods in the timed-out batch keep the counts they had when the
// deadline was first missed, for as long as the tick stays too slow.
func TestRemoteRunningApprox_DropsCountsOfBatchThatKeepsTimingOut(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	// gatewayPodName is left as it is: the remote keys belong to "gw-remote", never to this
	// gateway, so the test has no reason to reassign it.

	// More remote keys than one HGETALL batch, so the first and the last pod are read in
	// different batches.
	n := gatewaySnapshotHGetAllBatchSize + 50
	podName := func(i int) string { return fmt.Sprintf("pod-%03d", i) }
	setRemote := func(i int, running string) {
		require.NoError(t, client.HSet(context.Background(), gatewayPodSnapshotKey("gw-remote", testNamespace, podName(i)),
			map[string]any{
				"gateway_instance_id": "gw-remote",
				"namespace":           testNamespace,
				"pod_name":            podName(i),
				"requests_running":    running,
			}).Err())
	}
	for i := range n {
		setRemote(i, "3")
	}

	hook := &tailTimeoutHook{
		tailKey: gatewayPodSnapshotKey("gw-remote", testNamespace, podName(n-1)),
		slow:    make(chan struct{}),
		release: make(chan struct{}),
	}
	client.AddHook(hook)

	clk := newFakeClock()
	store := &Store{redisClient: client, snapshotClock: clk.now}
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(hook.release); close(stopCh) })
	head, tail := addTestMetaPod(t, store, podName(0)), addTestMetaPod(t, store, podName(n-1))
	initGatewaySnapshotSync(store, stopCh)

	require.Eventually(t, func() bool { return approxRunning(store, head) == 3 && approxRunning(store, tail) == 3 },
		2*time.Second, 20*time.Millisecond, "every remote count must be read before the slowdown")

	close(hook.slow)
	for i := range n {
		setRemote(i, "0")
	}

	require.Eventually(t, func() bool { return approxRunning(store, head) == 0 },
		2*time.Second, 20*time.Millisecond, "the batches that still fit in the tick keep being refreshed")
	// Time passes beyond the limit while the tail batch keeps timing out; the ticks after that
	// republish the tail pod's carried count with their own start.
	clk.advance(remoteRunningMaxAge + time.Millisecond)
	waitForPublishes(t, store, 2)
	require.Equal(t, int64(0), approxRunning(store, tail),
		"a pod whose batch has not been read for more than remoteRunningMaxAge must not keep its old remote count")

	// The realtime_num_requests_running gauge takes its remote counts from the same snapshot, so
	// it must drop the frozen count too and report this gateway's own count (0) alone.
	tailPod, ok := store.metaPods.Load(utils.GeneratePodKey(testNamespace, tail.Name))
	require.True(t, ok)
	store.syncRunningRequestsGlobally(tailPod)
	got, ok := tailPod.Metrics.Load(metrics.RealtimeNumRequestsRunning)
	require.True(t, ok)
	require.Equal(t, 0.0, got.Value.GetSimpleValue(),
		"the gauge must not report a remote count that has not been read for more than remoteRunningMaxAge")
}
