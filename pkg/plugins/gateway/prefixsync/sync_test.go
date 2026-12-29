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

package prefixsync

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
)

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return mr, client
}

func TestSyncPeriodFromEnv(t *testing.T) {
	_, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 10 * time.Second},
		{"250ms", 250 * time.Millisecond},
		{"0s", 10 * time.Second},
	} {
		t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_PERIOD", tc.value)
		assert.Equal(t, tc.want, New(client, table).syncPeriod, "period %q", tc.value)
	}
}

func TestCyclePreservesRedisFormatAndMergesBeforePush(t *testing.T) {
	mr, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	worker := New(client, table)

	const key = "aibrix:{prefixcache}:e:18446744073709551615"
	const legacy = `{"model_to_pods":{"model":{"ns/remote":1672531200123456789}}}`
	require.NoError(t, mr.Set(key, legacy))
	table.AddPrefix([]uint64{math.MaxUint64}, "model", "ns/local")
	batch, err := table.PendingDeltas(context.Background())
	require.NoError(t, err)
	require.Len(t, batch.Blocks, 1)
	local := batch.Blocks[0].ModelToPods["model"]["ns/local"]
	require.Positive(t, local)

	require.NoError(t, worker.runOneSyncCycle())
	raw, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, `{"model_to_pods":{"model":{"ns/local":`+strconv.FormatInt(local, 10)+`,"ns/remote":1672531200123456789}}}`, raw)
	assert.Equal(t, 2*time.Minute, mr.TTL(key))
	mr.FastForward(time.Minute)
	require.NoError(t, worker.runOneSyncCycle())
	assert.Equal(t, time.Minute, mr.TTL(key), "pulling a clean block must not renew it")
}

func TestCrossReplicaBatches(t *testing.T) {
	mr, client := newTestRedis(t)
	t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_ENABLED", "true")
	a := prefixcacheindexer.NewPrefixHashTable()
	b := prefixcacheindexer.NewPrefixHashTable()
	writer := New(client, a, withSetexChunkSize(2))
	reader := New(client, b, withMGetBatchSize(3))
	tokens := []byte(strings.Repeat("x", 7*prefixcacheindexer.BlockSize()))
	hashes := a.GetPrefixHashes(tokens)
	require.Len(t, hashes, 7)
	a.AddPrefix(hashes, "model", "ns/pod")
	require.NoError(t, writer.push(context.Background()))

	require.NoError(t, mr.Set("aibrix:{prefixcache}:e:invalid", `{}`))
	require.NoError(t, mr.Set("aibrix:{prefixcache}:e:1", "bad-json"))
	require.NoError(t, mr.Set("aibrix:{other}:e:2", `{}`))
	require.NoError(t, reader.pull(context.Background()))
	assert.Equal(t, len(hashes), b.Len())
	hits, _ := b.MatchPrefix(tokens, "model", map[string]struct{}{"ns/pod": {}})
	assert.Equal(t, 100, hits["ns/pod"])
}

func TestPartialPushFailureRetriesWholeBatch(t *testing.T) {
	mr, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	worker := New(client, table, withSetexChunkSize(1))
	table.AddPrefix([]uint64{1, 2}, "m", "p")
	writes := 0
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "setex") {
			writes++
			if writes == 2 {
				peer.WriteError("ERR injected write failure")
				return true
			}
		}
		return false
	})
	ctx := context.Background()
	require.ErrorContains(t, worker.push(ctx), "injected write failure")
	require.Len(t, mr.Keys(), 1)
	pending, err := table.PendingDeltas(ctx)
	require.NoError(t, err)
	require.Len(t, pending.Blocks, 2)
	require.NoError(t, worker.runOneSyncCycle())
	assert.Len(t, mr.Keys(), 2)
	pending, err = table.PendingDeltas(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending.Blocks)
}

func TestPullFailureStillPushes(t *testing.T) {
	mr, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	worker := New(client, table, withKeyPrefix("custom"), withRecordTTL(time.Minute))
	table.AddPrefix([]uint64{42}, "m", "p")
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if strings.EqualFold(cmd, "scan") {
			peer.WriteError("ERR injected read failure")
			return true
		}
		return false
	})
	require.ErrorContains(t, worker.runOneSyncCycle(), "injected read failure")
	assert.Equal(t, time.Minute, mr.TTL("custom:{prefixcache}:e:42"))
}

func TestBackgroundSyncLifecycle(t *testing.T) {
	mr, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	worker := New(client, table, withSyncPeriod(10*time.Millisecond))
	defer worker.Stop()
	worker.Start()
	worker.Start()
	table.AddPrefix([]uint64{1}, "m", "p")
	require.Eventually(t, func() bool {
		return mr.Exists("aibrix:{prefixcache}:e:1")
	}, time.Second, 5*time.Millisecond)
	worker.Stop()
	select {
	case <-worker.done:
	default:
		t.Fatal("Stop returned before the worker exited")
	}
	worker.Stop()
}

func TestStopDrainsInFlightCycle(t *testing.T) {
	mr, client := newTestRedis(t)
	table := prefixcacheindexer.NewPrefixHashTable()
	worker := New(client, table, withSyncPeriod(10*time.Millisecond), withStopWaitTimeout(3*time.Second))
	table.AddPrefix([]uint64{42}, "m", "p")

	pulling := make(chan struct{})
	resume := make(chan struct{})
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "scan") {
			close(pulling)
			<-resume
		}
		return false
	})
	worker.Start()
	defer worker.Stop()
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	select {
	case <-pulling:
	case <-time.After(time.Second):
		t.Fatal("sync cycle did not start")
	}

	stopped := make(chan struct{})
	go func() {
		worker.Stop()
		close(stopped)
	}()
	<-worker.stopCh
	select {
	case <-stopped:
		t.Fatal("Stop returned while the pull was in flight")
	default:
	}
	unblock()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after the cycle drained")
	}
	assert.True(t, mr.Exists("aibrix:{prefixcache}:e:42"))
}
