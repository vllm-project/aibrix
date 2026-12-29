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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
)

type gateway struct {
	*PrefixCacheSync
	table *prefixcacheindexer.PrefixHashTable
}

func newGateway(t *testing.T, mr *miniredis.Miniredis) gateway {
	t.Helper()
	t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_ENABLED", "true") // for the shared hash seed
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	table := prefixcacheindexer.NewPrefixHashTable()
	return gateway{New(client, table), table}
}

func (g gateway) route(prompt, pod string) {
	g.table.AddPrefix(g.table.GetPrefixHashes([]byte(prompt)), "m", pod)
}

func (g gateway) match(prompt string, pods ...string) map[string]int {
	ready := make(map[string]struct{})
	for _, pod := range pods {
		ready[pod] = struct{}{}
	}
	matched, _ := g.table.MatchPrefix([]byte(prompt), "m", ready)
	return matched
}

// prompt returns text of several blocks. All prompts share their first blocks.
func prompt(name string) string {
	return strings.Repeat("shared ", prefixcacheindexer.BlockSize()) + strings.Repeat(name+" ", prefixcacheindexer.BlockSize())
}

func failCommand(mr *miniredis.Miniredis, name string, fail *atomic.Bool) {
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if fail.Load() && strings.EqualFold(cmd, name) {
			peer.WriteError("ERR injected failure")
			return true
		}
		return false
	})
}

// recordingTransport exercises synchronization without a Redis client or stream IDs.
type recordingTransport struct {
	messages []Message
	err      error
}

func (r *recordingTransport) Publish(_ context.Context, source string, payloads [][]byte) error {
	if r.err != nil {
		return r.err
	}
	for _, payload := range payloads {
		r.messages = append(r.messages, Message{Source: source, Payload: payload})
	}
	return nil
}

func (r *recordingTransport) Read(context.Context) ([]Message, error) {
	return r.messages, r.err
}

func TestCustomTransport(t *testing.T) {
	t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_ENABLED", "true")
	out, in := &recordingTransport{}, &recordingTransport{}
	newPeer := func(transport Transport) gateway {
		table := prefixcacheindexer.NewPrefixHashTable()
		return gateway{NewWithTransport(transport, table), table}
	}
	a, b := newPeer(out), newPeer(in)
	a.route(prompt("one"), "ns/a")
	out.err = fmt.Errorf("publish failed")
	require.ErrorIs(t, a.publish(), out.err)
	out.err = nil
	require.NoError(t, a.publish())
	require.Len(t, out.messages, 1)
	require.Equal(t, a.source, out.messages[0].Source)

	ctx := context.Background()
	in.err = fmt.Errorf("read failed")
	require.ErrorIs(t, b.read(ctx), in.err)
	in.err = nil
	in.messages = []Message{{Source: b.source, Payload: out.messages[0].Payload}}
	require.NoError(t, b.read(ctx))
	assert.Empty(t, b.match(prompt("one"), "ns/a"), "ignore the reader's own messages")

	in.messages = out.messages
	require.NoError(t, b.read(ctx))
	assert.Equal(t, 100, b.match(prompt("one"), "ns/a")["ns/a"])
	require.NoError(t, b.publish())
	assert.Len(t, in.messages, 1, "remote updates must not be republished")
}

func TestSyncPeriodFromEnv(t *testing.T) {
	mr := miniredis.RunT(t)
	for value, want := range map[string]time.Duration{
		"": 10 * time.Second, "250ms": 250 * time.Millisecond, "0s": 10 * time.Second,
	} {
		t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_PERIOD", value)
		assert.Equal(t, want, newGateway(t, mr).syncPeriod, "period %q", value)
	}
}

// Two gateways that route prompts with a common first block at the same time must both learn
// both pods. Values that hold a whole block would let the later write drop the earlier one.
func TestConcurrentPublishersKeepEachOthersUpdates(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newGateway(t, mr), newGateway(t, mr)
	a.route(prompt("one"), "ns/a")
	b.route(prompt("two"), "ns/b")
	require.NoError(t, a.publish())
	require.NoError(t, b.publish())
	late := newGateway(t, mr)
	for _, g := range []gateway{a, b, late} {
		require.NoError(t, g.read(context.Background()))
		assert.Equal(t, 100, g.match(prompt("one"), "ns/a", "ns/b")["ns/a"])
		assert.Equal(t, 100, g.match(prompt("two"), "ns/a", "ns/b")["ns/b"])
	}
}

func TestStreamIsBoundedAndExpires(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGateway(t, mr)
	expired := fmt.Sprintf("%d-0", time.Now().Add(-prefixcacheindexer.EvictionDuration()-time.Minute).UnixMilli())
	_, err := mr.XAdd(streamKey, expired, []string{sourceField, "old"})
	require.NoError(t, err)

	hashes := make([]uint64, maxHashesPerEntry*(entriesPerFlush+1)+1)
	for i := range hashes {
		hashes[i] = uint64(i)
	}
	g.table.AddPrefix(hashes, "m", "p")
	require.NoError(t, g.publish())
	entries, err := mr.Stream(streamKey)
	require.NoError(t, err)
	assert.Len(t, entries, entriesPerFlush+2)
	assert.NotEqual(t, expired, entries[0].ID)
	assert.Equal(t, prefixcacheindexer.EvictionDuration(), mr.TTL(streamKey))

	require.NoError(t, g.publish(), "nothing to publish")
	entries, err = mr.Stream(streamKey)
	require.NoError(t, err)
	assert.Len(t, entries, entriesPerFlush+2)
}

func TestStreamTrimsOldestEntriesAtLengthLimit(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGateway(t, mr)
	// All entries are fresh, so age-based trimming cannot remove them.
	for i := 0; i < maxStreamEntries; i++ {
		_, err := mr.XAdd(streamKey, "*", []string{sourceField, "old"})
		require.NoError(t, err)
	}
	before, err := mr.Stream(streamKey)
	require.NoError(t, err)
	secondID := before[1].ID
	g.route(prompt("new"), "ns/a")
	require.NoError(t, g.publish())

	entries, err := mr.Stream(streamKey)
	require.NoError(t, err)
	// Miniredis trims MAXLEN exactly even with ~. Real Redis may retain extra entries.
	require.Equal(t, maxStreamEntries, len(entries))
	assert.Equal(t, secondID, entries[0].ID, "only the oldest entry should be trimmed")
	assert.Contains(t, entries[len(entries)-1].Values, g.source)
}

func TestFailedPublishIsRetried(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newGateway(t, mr), newGateway(t, mr)
	var fail atomic.Bool
	fail.Store(true)
	failCommand(mr, "xadd", &fail)
	a.route(prompt("one"), "ns/a")
	require.ErrorContains(t, a.publish(), "injected failure")
	fail.Store(false)
	require.NoError(t, a.publish())
	require.NoError(t, b.read(context.Background()))
	assert.Equal(t, 100, b.match(prompt("one"), "ns/a")["ns/a"])
}

func TestLaterFlushFailureRetriesWholeBatch(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newGateway(t, mr), newGateway(t, mr)
	// Force one update per payload so the batch spans three pipeline flushes.
	model := strings.Repeat("m", maxPayloadBytes/2)
	tokens := []byte(prompt("retry"))
	hashes := a.table.GetPrefixHashes(tokens)
	ready := make(map[string]struct{})
	for i := 0; i < 2*entriesPerFlush+1; i++ {
		pod := fmt.Sprintf("ns/pod-%d", i)
		ready[pod] = struct{}{}
		a.table.AddPrefix(hashes, model, pod)
	}

	// Only the first XADD in the second flush fails. Redis still executes the
	// other commands in that pipeline, but the third flush never starts.
	var calls atomic.Int64
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "xadd") && calls.Add(1) == entriesPerFlush+1 {
			peer.WriteError("ERR injected failure")
			return true
		}
		return false
	})
	require.ErrorContains(t, a.publish(), "injected failure")
	require.Equal(t, int64(2*entriesPerFlush), calls.Load())
	require.NoError(t, b.read(context.Background()))
	partial, _ := b.table.MatchPrefix(tokens, model, ready)
	require.Len(t, partial, 2*entriesPerFlush-1)

	require.NoError(t, a.publish())
	assert.Equal(t, int64(2*entriesPerFlush+len(ready)), calls.Load(), "retry the entire drained batch")
	require.NoError(t, b.read(context.Background()))
	matches, _ := b.table.MatchPrefix(tokens, model, ready)
	for pod := range ready {
		assert.Equal(t, 100, matches[pod], pod)
	}
}

func TestUnusableEntriesAreSkipped(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newGateway(t, mr), newGateway(t, mr)
	other := newGateway(t, mr)
	other.config.seed++
	other.route(prompt("other"), "ns/other")
	require.NoError(t, other.publish())
	_, err := mr.XAdd(streamKey, "*", []string{sourceField, "x", payloadField, "garbage"})
	require.NoError(t, err)
	_, err = mr.XAdd(streamKey, "*", []string{"unknown", "field"})
	require.NoError(t, err)
	a.route(prompt("one"), "ns/a")
	require.NoError(t, a.publish())

	require.NoError(t, b.read(context.Background()))
	assert.Equal(t, 100, b.match(prompt("one"), "ns/a")["ns/a"])
	assert.Empty(t, b.match(prompt("other"), "ns/other"))
	assert.Len(t, b.warned, 3)
}

func TestReaderStartsOverWhenRedisClockWentBack(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newGateway(t, mr), newGateway(t, mr)
	stream := b.transport.(*redisStream)
	stream.cursor = fmt.Sprintf("%d-0", time.Now().Add(time.Hour).UnixMilli())
	require.NoError(t, stream.checkCursor(context.Background()), "the stream does not exist yet")
	assert.NotEqual(t, streamStart, stream.cursor)

	a.route(prompt("one"), "ns/a")
	require.NoError(t, a.publish())
	cursor := stream.cursor
	require.NoError(t, b.read(context.Background()))
	assert.Equal(t, cursor, stream.cursor, "the check is not due yet")
	stream.checked = time.Now().Add(-cursorCheckPeriod)
	require.NoError(t, b.read(context.Background()))
	assert.Equal(t, streamStart, stream.cursor)
	require.NoError(t, b.read(context.Background()))
	assert.Equal(t, 100, b.match(prompt("one"), "ns/a")["ns/a"])
	cursor = stream.cursor
	require.NoError(t, stream.checkCursor(context.Background()))
	assert.Equal(t, cursor, stream.cursor, "an up-to-date cursor stays")
}

func TestReaderReplaysRecreatedStreamSpanningCursor(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse_cursor=%t", reuse), func(t *testing.T) {
			mr := miniredis.RunT(t)
			stream := newGateway(t, mr).transport.(*redisStream)
			ctx := context.Background()
			add := func(id, data string) {
				_, err := mr.XAdd(streamKey, id, []string{sourceField, "peer", payloadField, data})
				require.NoError(t, err)
			}
			add("10000-0", "old")
			_, err := stream.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, "10000-0", stream.cursor)

			// XREAD succeeds immediately, before the idle cursor check is due.
			mr.Del(streamKey)
			add("9900-0", "earlier")
			want := []string{"earlier"}
			if reuse {
				add("10000-0", "replacement")
				want = append(want, "replacement")
			}
			add("10100-0", "later")
			messages, err := stream.Read(ctx)
			require.NoError(t, err)
			var got []string
			for _, message := range messages {
				got = append(got, string(message.Payload))
			}
			assert.Equal(t, append(want, "later"), got)
			assert.Equal(t, "10100-0", stream.cursor)

			add("10200-0", "next")
			messages, err = stream.Read(ctx)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "10200-0", messages[0].ID)
		})
	}
}

func TestCursorCheckFailurePreservesUnreadEntries(t *testing.T) {
	mr := miniredis.RunT(t)
	stream := newGateway(t, mr).transport.(*redisStream)
	ctx := context.Background()
	add := func(id string) {
		_, err := mr.XAdd(streamKey, id, []string{sourceField, "peer", payloadField, id})
		require.NoError(t, err)
	}
	add("1-0")
	_, err := stream.Read(ctx)
	require.NoError(t, err)
	add("2-0")
	var fail atomic.Bool
	fail.Store(true)
	failCommand(mr, "xrevrange", &fail)
	_, err = stream.Read(ctx)
	require.ErrorContains(t, err, "injected failure")
	require.Equal(t, "1-0", stream.cursor)

	// Normal trimming can remove the cursor before the next read.
	fail.Store(false)
	require.NoError(t, stream.client.XTrimMaxLen(ctx, streamKey, 1).Err())
	messages, err := stream.Read(ctx)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "2-0", messages[0].ID)
	assert.Equal(t, "2-0", stream.cursor)
}

// Publishing keeps working while reads fail, and the reader catches up afterwards.
func TestLoopsRunIndependently(t *testing.T) {
	mr := miniredis.RunT(t)
	t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_PERIOD", "10ms")
	a, b := newGateway(t, mr), newGateway(t, mr)
	var fail atomic.Bool
	fail.Store(true)
	failCommand(mr, "xread", &fail)
	for _, g := range []gateway{a, b} {
		g.Start()
		g.Start()
		defer g.Stop()
	}
	a.route(prompt("one"), "ns/a")
	b.route(prompt("two"), "ns/b")
	require.Eventually(t, func() bool {
		entries, _ := mr.Stream(streamKey)
		return len(entries) == 2
	}, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, b.match(prompt("one"), "ns/a"))

	fail.Store(false)
	require.Eventually(t, func() bool {
		return b.match(prompt("one"), "ns/a")["ns/a"] == 100 && a.match(prompt("two"), "ns/b")["ns/b"] == 100
	}, 10*time.Second, 10*time.Millisecond)

	a.Stop()
	a.Stop()
	a.route(prompt("late"), "ns/a")
	time.Sleep(50 * time.Millisecond)
	entries, err := mr.Stream(streamKey)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "a stopped gateway does not publish")
}

func TestStopBeforeStart(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGateway(t, mr)
	g.Stop()
	g.Start()
	g.Stop()
}

// A transport that fails partway returns what it already read, and must not be asked for it again.
func TestMessagesReturnedWithAnErrorAreApplied(t *testing.T) {
	t.Setenv("AIBRIX_PREFIX_CACHE_SYNC_ENABLED", "true")
	transport := &recordingTransport{}
	table := prefixcacheindexer.NewPrefixHashTable()
	a := gateway{NewWithTransport(transport, table), table}
	table = prefixcacheindexer.NewPrefixHashTable()
	b := gateway{NewWithTransport(transport, table), table}
	a.route(prompt("one"), "ns/a")
	require.NoError(t, a.publish())
	transport.err = fmt.Errorf("read failed partway")
	require.ErrorIs(t, b.read(context.Background()), transport.err)
	assert.Equal(t, 100, b.match(prompt("one"), "ns/a")["ns/a"])
}

type eagerTransport struct {
	recordingTransport
	reads atomic.Int64
}

func (e *eagerTransport) Read(context.Context) ([]Message, error) {
	e.reads.Add(1)
	return nil, nil
}

func TestIdleTransportDoesNotSpin(t *testing.T) {
	transport := &eagerTransport{}
	s := NewWithTransport(transport, prefixcacheindexer.NewPrefixHashTable())
	s.Start()
	time.Sleep(3 * minIdleRead)
	s.Stop()
	assert.LessOrEqual(t, transport.reads.Load(), int64(4))
	assert.Positive(t, transport.reads.Load())
}

type blockingTransport struct {
	recordingTransport
	reading chan struct{}
}

func (b *blockingTransport) Read(ctx context.Context) ([]Message, error) {
	close(b.reading)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestStopCancelsTransportRead(t *testing.T) {
	transport := &blockingTransport{reading: make(chan struct{})}
	s := NewWithTransport(transport, prefixcacheindexer.NewPrefixHashTable())
	s.Start()
	select {
	case <-transport.reading:
	case <-time.After(5 * time.Second):
		t.Fatal("transport never started reading")
	}
	done := make(chan struct{})
	go func() {
		s.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not interrupt the pending read")
	}
}

func TestPartialPublishStillExpires(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGateway(t, mr)
	var calls atomic.Int64
	mr.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "xadd") && calls.Add(1) == 2 {
			peer.WriteError("ERR injected failure")
			return true
		}
		return false
	})
	payloads := make([][]byte, entriesPerFlush+1)
	for i := range payloads {
		payloads[i] = []byte("data")
	}
	require.ErrorContains(t, g.transport.Publish(context.Background(), g.source, payloads), "injected failure")
	require.True(t, mr.Exists(streamKey))
	mr.FastForward(prefixcacheindexer.EvictionDuration() + time.Second)
	assert.False(t, mr.Exists(streamKey))
}

// Even when the hash table is almost empty, other publishers can fill a
// bounded stream faster than the usual refresh interval.
func TestHotPrefixSurvivesStreamTurnover(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGateway(t, mr)
	g.route(prompt("hot"), "ns/hot")
	require.NoError(t, g.publish())
	require.NoError(t, g.read(context.Background()))

	// Unrelated traffic advances the stream without filling the local LRU.
	for i := 0; i < maxStreamEntries/2; i++ {
		_, err := mr.XAdd(streamKey, "*", []string{sourceField, g.source, payloadField, "other"})
		require.NoError(t, err)
	}
	for i := 0; i < maxStreamEntries/2; i += readCount {
		require.NoError(t, g.read(context.Background()))
	}
	g.route(prompt("hot"), "ns/hot")
	require.NotEmpty(t, g.table.DrainUpdates(), "refresh before the original entry is trimmed")
}
