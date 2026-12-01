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

package asyncjob

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

const testActiveJobHold = 30 * time.Minute

func activeJobTestPod(name, uid string) *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: k8stypes.UID(uid)}}
}

type activeJobRegistryFixture struct {
	name     string
	registry AsyncJobRegistry
	clock    *fakeClock
	advance  func(time.Duration)
}

// activeJobRegistries runs each hold test against both stores through the
// registry API, with the clock the store compares deadlines against.
func activeJobRegistries(t *testing.T) []activeJobRegistryFixture {
	t.Helper()
	var out []activeJobRegistryFixture
	for _, f := range asyncJobStoreFixtures(t) {
		out = append(out, activeJobRegistryFixture{f.name, newTestAsyncJobRegistryWithStore(f.store, nil), f.clock, f.advance})
	}
	return out
}

func TestActiveJobHolds_CountPerPodAndOnlyOncePerJob(t *testing.T) {
	ctx := context.Background()
	podA, podB := activeJobTestPod("a", "uid-a"), activeJobTestPod("b", "uid-b")
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			until := f.clock.Now().Add(testActiveJobHold)
			require.NoError(t, f.registry.HoldActiveJob(ctx, podA, "job-1", until))
			require.NoError(t, f.registry.HoldActiveJob(ctx, podA, "job-2", until))
			require.NoError(t, f.registry.HoldActiveJob(ctx, podA, "job-2", until)) // a retry must not count twice
			require.NoError(t, f.registry.HoldActiveJob(ctx, podB, "job-3", until))

			counts, _, err := f.registry.ActiveJobCounts(ctx, []*v1.Pod{podA, podB, activeJobTestPod("idle", "uid-idle")})
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"default/a": 2, "default/b": 1}, counts)
		})
	}
}

func TestActiveJobHolds_ReleaseIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pod := activeJobTestPod("a", "uid-a")
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "job-1", f.clock.Now().Add(testActiveJobHold)))
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "job-2", f.clock.Now().Add(testActiveJobHold)))

			// Every poll after completion and then the DELETE all release the same job;
			// only the first one finds it held.
			for i, want := range []bool{true, false, false} {
				released, err := f.registry.ReleaseActiveJob(ctx, pod, "job-1")
				require.NoError(t, err)
				assert.Equal(t, want, released, "release %d", i)
			}
			released, err := f.registry.ReleaseActiveJob(ctx, pod, "never-held")
			require.NoError(t, err)
			assert.False(t, released)

			counts, _, err := f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"default/a": 1}, counts)
		})
	}
}

func TestActiveJobHolds_StopCountingAtDeadline(t *testing.T) {
	ctx := context.Background()
	pod := activeJobTestPod("a", "uid-a")
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "polled", f.clock.Now().Add(testActiveJobHold)))
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "never-polled", f.clock.Now().Add(testActiveJobHold)))

			// Re-holding before the deadline moves it.
			f.advance(20 * time.Minute)
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "polled", f.clock.Now().Add(testActiveJobHold)))

			f.advance(10 * time.Minute) // exactly the first deadline: expired
			counts, expired, err := f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Equal(t, map[string]int64{"default/a": 1}, counts, "only the moved hold is left")
			assert.Equal(t, map[string]int64{"default/a": 1}, expired)

			// An expired hold is reported by the read that removes it, and only by it.
			_, expired, err = f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Empty(t, expired)

			f.advance(testActiveJobHold)
			counts, expired, err = f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Empty(t, counts)
			assert.Equal(t, map[string]int64{"default/a": 1}, expired)

			// A released hold is never also reported expired.
			require.NoError(t, f.registry.HoldActiveJob(ctx, pod, "released", f.clock.Now().Add(testActiveJobHold)))
			released, err := f.registry.ReleaseActiveJob(ctx, pod, "released")
			require.NoError(t, err)
			require.True(t, released)
			f.advance(testActiveJobHold)
			_, expired, err = f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Empty(t, expired)
		})
	}
}

func TestActiveJobHolds_ReplacedPodStartsEmpty(t *testing.T) {
	ctx := context.Background()
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			require.NoError(t, f.registry.HoldActiveJob(ctx, activeJobTestPod("a", "uid-old"), "job-1", f.clock.Now().Add(testActiveJobHold)))

			counts, _, err := f.registry.ActiveJobCounts(ctx, []*v1.Pod{activeJobTestPod("a", "uid-new")})
			require.NoError(t, err)
			assert.Empty(t, counts)
		})
	}
}

func TestActiveJobHolds_RejectsInvalidHolds(t *testing.T) {
	ctx := context.Background()
	pod := activeJobTestPod("a", "uid-a")
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			until := f.clock.Now().Add(testActiveJobHold)
			for name, err := range map[string]error{
				"nil pod":          f.registry.HoldActiveJob(ctx, nil, "job-1", until),
				"pod without uid":  f.registry.HoldActiveJob(ctx, activeJobTestPod("a", ""), "job-1", until),
				"id with ':'":      f.registry.HoldActiveJob(ctx, pod, "job:1", until),
				"elapsed deadline": f.registry.HoldActiveJob(ctx, pod, "job-1", f.clock.Now()),
				"release nil pod":  releaseErr(f.registry.ReleaseActiveJob(ctx, nil, "job-1")),
			} {
				assert.ErrorIs(t, err, ErrAsyncJobInvalidRecord, name)
			}

			counts, _, err := f.registry.ActiveJobCounts(ctx, []*v1.Pod{pod})
			require.NoError(t, err)
			assert.Empty(t, counts)
		})
	}
}

func releaseErr(_ bool, err error) error { return err }

func TestActiveJobCounts_NoPods(t *testing.T) {
	for _, f := range activeJobRegistries(t) {
		t.Run(f.name, func(t *testing.T) {
			counts, _, err := f.registry.ActiveJobCounts(context.Background(), []*v1.Pod{nil})
			require.NoError(t, err)
			assert.Empty(t, counts)
		})
	}
}

// The count read runs on a create's routing path; a dead store must return an
// error for the caller to fail open on, not hang.
func TestActiveJobCounts_RedisDownReturnsError(t *testing.T) {
	client, mr := newTestAsyncJobRedisClient(t)
	registry := newRedisAsyncJobRegistry(client, nil)
	mr.Close()

	started := time.Now()
	_, _, err := registry.ActiveJobCounts(context.Background(), []*v1.Pod{activeJobTestPod("a", "uid-a")})
	require.Error(t, err)
	assert.Less(t, time.Since(started), time.Second)
}

// The Redis key outlives every hold in it by the grace a count read needs to
// report the expired ones.
func TestActiveJobHolds_RedisKeyTTLCoversLatestDeadline(t *testing.T) {
	ctx := context.Background()
	client, mr := newTestAsyncJobRedisClient(t)
	clock := newFakeClock()
	store := newRedisAsyncJobStore(client)
	store.now = clock.Now
	registry := newTestAsyncJobRegistryWithStore(store, nil)
	pod := activeJobTestPod("a", "uid-a")

	require.NoError(t, registry.HoldActiveJob(ctx, pod, "long", clock.Now().Add(time.Hour)))
	require.NoError(t, registry.HoldActiveJob(ctx, pod, "short", clock.Now().Add(time.Minute)))

	assert.Equal(t, time.Hour+activeJobHoldKeyGrace, mr.TTL(asyncJobHoldKey(asyncJobPodTargetOf(pod))))
}

// Gateway replicas read the same pod at once; between them, each expired hold is
// reported once, so the release counter does not double-count it.
func TestActiveJobCounts_ConcurrentReadsReportExpiryOnce(t *testing.T) {
	ctx := context.Background()
	client, _ := newTestAsyncJobRedisClient(t)
	clock := newFakeClock()
	pod := activeJobTestPod("a", "uid-a")

	replicas := make([]AsyncJobRegistry, 8)
	for i := range replicas {
		store := newRedisAsyncJobStore(client)
		store.now = clock.Now
		replicas[i] = newTestAsyncJobRegistryWithStore(store, nil)
	}
	for i := 0; i < 5; i++ {
		require.NoError(t, replicas[0].HoldActiveJob(ctx, pod, fmt.Sprintf("job-%d", i), clock.Now().Add(time.Minute)))
	}
	clock.advance(time.Minute)

	var wg sync.WaitGroup
	var total atomic.Int64
	for _, r := range replicas {
		wg.Add(1)
		go func(r AsyncJobRegistry) {
			defer wg.Done()
			_, expired, err := r.ActiveJobCounts(ctx, []*v1.Pod{pod})
			assert.NoError(t, err)
			total.Add(expired["default/a"])
		}(r)
	}
	wg.Wait()
	assert.EqualValues(t, 5, total.Load())
}
