/*
Copyright 2025 The Aibrix Team.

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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLRUStore_ZeroInterval(t *testing.T) {
	store := NewLRUStore[string, string](2, time.Second, 0, DefaultGetCurrentTime)
	t.Cleanup(func() { store.Close() })

	store.Put("key", "value")
	if val, ok := store.Get("key"); !ok || val != "value" {
		t.Fatalf("expected value, got %v ok=%v", val, ok)
	}
}

func TestLRUStore_PutAndGet(t *testing.T) {
	store := NewLRUStore[string, string](2, 5*time.Second, 1*time.Second, DefaultGetCurrentTime)
	t.Cleanup(func() { store.Close() })

	// Test adding and retrieving items
	store.Put("key1", "value1")
	store.Put("key2", "value2")

	if val, ok := store.Get("key1"); !ok || val != "value1" {
		t.Errorf("expected value1, got %v", val)
	}

	if val, ok := store.Get("key2"); !ok || val != "value2" {
		t.Errorf("expected value2, got %v", val)
	}

	store.Put("key3", "value3")
	if _, ok := store.Get("key1"); ok {
		t.Errorf("expected key1 to be evicted")
	}

	if val, ok := store.Get("key3"); !ok || val != "value3" {
		t.Errorf("expected value3, got %v", val)
	}
}

func TestLRUStore_TTL(t *testing.T) {
	// Use a fake clock so the test doesn't depend on wall time.
	var unixNano atomic.Int64
	unixNano.Store(time.Now().UnixNano())
	fakeClock := func() time.Time { return time.Unix(0, unixNano.Load()) }

	ttl := 2 * time.Second
	store := NewLRUStore[string, string](2, ttl, time.Hour, fakeClock)
	t.Cleanup(func() { store.Close() })

	store.Put("key1", "value1")

	// Advance fake time past the TTL and trigger eviction manually.
	unixNano.Add(int64(ttl + time.Millisecond))
	store.evict(fakeClock())

	if _, ok := store.Get("key1"); ok {
		t.Error("expected key1 to be expired after TTL")
	}
}

func TestLRUStore_UpdateExistingKey(t *testing.T) {
	store := NewLRUStore[string, string](2, 5*time.Second, 1*time.Second, DefaultGetCurrentTime)
	t.Cleanup(func() { store.Close() })

	// Test updating an existing key
	store.Put("key1", "value1")
	store.Put("key1", "value2")

	if val, ok := store.Get("key1"); !ok || val != "value2" {
		t.Errorf("expected value2, got %v", val)
	}
}

func TestLRUStore_ConcurrentEvictions(t *testing.T) {
	const cap = 5
	store := NewLRUStore[string, string](cap, 5*time.Second, 1*time.Second, DefaultGetCurrentTime)
	t.Cleanup(func() { store.Close() })

	const numGoroutines = 10
	const numOperations = 20
	done := make(chan error, numGoroutines)
	defer close(done)

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			for j := 0; j < numOperations; j++ {
				key := fmt.Sprintf("goroutine%d_key%d", id, j)
				value := fmt.Sprintf("value%d", j)

				store.Put(key, value)

				if n := store.Len(); n > cap {
					done <- fmt.Errorf("store exceeded capacity: expected at most %d, got %d", cap, n)
					return
				}
			}
			done <- nil
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func TestLRUStore_EvictPartialBoundaryAndZeroTTL(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := base
	ttl := 10 * time.Second
	store := NewLRUStore[string, int](16, ttl, 0, func() time.Time { return now })
	// Verify Close is idempotent.
	store.Close()
	store.Close()

	if got := store.evict(now); got != 0 {
		t.Fatalf("empty evict: got %d, want 0", got)
	}

	store.Put("refreshed", 1)
	store.Put("old-1", 2)
	store.Put("old-2", 3)

	// Refresh oldest key and add a fresh key at +8s.
	now = base.Add(8 * time.Second)
	store.Put("refreshed", 10)
	store.Put("fresh", 4)

	// Exact TTL boundary (elapsed == ttl) must NOT expire (strict > check).
	if got := store.evict(base.Add(ttl)); got != 0 {
		t.Fatalf("exact TTL boundary: got %d, want 0", got)
	}
	// Past boundary: only old-1 and old-2 expire; refreshed and fresh survive.
	if got := store.evict(base.Add(ttl + time.Nanosecond)); got != 2 || store.Len() != 2 {
		t.Fatalf("partial evict: got evicted=%d len=%d, want 2, 2", got, store.Len())
	}
	if v, ok := store.Get("refreshed"); !ok || v != 10 {
		t.Fatalf("expected refreshed=10, got %v ok=%v", v, ok)
	}
	// Drain all remaining entries and clear hasLastPut.
	if got := store.evict(base.Add(25 * time.Second)); got != 2 || store.Len() != 0 || store.hasLastPut {
		t.Fatalf("full drain: evicted=%d len=%d hasLastPut=%v", got, store.Len(), store.hasLastPut)
	}

	// Exact boundary inside an active eviction batch: ages ttl+1ns, ttl, ttl-1ns.
	// Only the ttl+1ns entry must be evicted; the exact-ttl entry sits behind it so
	// evictBatchLocked's inner <= check (not just hasExpiredLocked) is exercised.
	now = base
	store.Put("age-ttl-plus-1ns", 1)
	now = base.Add(time.Nanosecond)
	store.Put("age-ttl", 2)
	now = base.Add(2 * time.Nanosecond)
	store.Put("age-ttl-minus-1ns", 3)
	if got := store.evict(base.Add(ttl + time.Nanosecond)); got != 1 || store.Len() != 2 {
		t.Fatalf("in-batch boundary evict: evicted=%d len=%d, want 1, 2", got, store.Len())
	}
	if _, ok := store.Get("age-ttl-plus-1ns"); ok {
		t.Fatal("expected age-ttl-plus-1ns to be evicted")
	}
	if _, ok := store.Get("age-ttl"); !ok {
		t.Fatal("expected exact age-ttl entry behind expired tail to survive")
	}
	if _, ok := store.Get("age-ttl-minus-1ns"); !ok {
		t.Fatal("expected age-ttl-minus-1ns to survive")
	}

	// ttl == 0 preserves strict > check (0 > 0 is false; 1ns > 0 is true).
	zeroTTL := NewLRUStore[string, int](4, 0, 0, func() time.Time { return base })
	defer zeroTTL.Close()
	zeroTTL.Put("k", 1)
	if got := zeroTTL.evict(base); got != 0 {
		t.Fatalf("ttl=0 same timestamp: got %d, want 0", got)
	}
	if got := zeroTTL.evict(base.Add(time.Nanosecond)); got != 1 {
		t.Fatalf("ttl=0 +1ns: got %d, want 1", got)
	}
}

func TestLRUStore_EvictNonMonotonicClockFallbackAndRearm(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := base.Add(100 * time.Second)
	ttl := 30 * time.Second
	store := NewLRUStore[string, int](1024, ttl, 0, func() time.Time { return now })
	defer store.Close()

	// Insert newer entries at tail, then step clock backwards so older entries sit ahead.
	store.Put("tail-100s", 1)
	now = base.Add(110 * time.Second)
	store.Put("tail-110s", 2)
	now = base.Add(80 * time.Second)
	store.Put("mid-80s", 3)
	now = base.Add(10 * time.Second)
	store.Put("head-10s", 4)
	if store.ordered {
		t.Fatal("expected backwards Put to disable ordered fast path")
	}

	// At +50s: head-10s expires, but tail-100s -> tail-110s -> mid-80s is still out of order.
	if got := store.evict(base.Add(50 * time.Second)); got != 1 || store.ordered {
		t.Fatalf("first fallback sweep: evicted=%d ordered=%v, want 1, false", got, store.ordered)
	}
	// Another sweep at +50s finds 0 expired entries in non-monotonic mode.
	if got := store.evict(base.Add(50 * time.Second)); got != 0 || store.ordered {
		t.Fatalf("no-op fallback sweep: evicted=%d ordered=%v, want 0, false", got, store.ordered)
	}
	// At +115s: mid-80s expires via fallback scan, leaving monotonic tail-100s -> tail-110s -> re-arms.
	if got := store.evict(base.Add(115 * time.Second)); got != 1 || !store.ordered {
		t.Fatalf("re-arm sweep: evicted=%d ordered=%v, want 1, true", got, store.ordered)
	}
	if _, ok := store.Get("tail-100s"); !ok {
		t.Fatal("expected tail-100s to survive")
	}

	// Multi-batch non-monotonic fallback (> defaultEvictBatchSize) + drain-to-empty re-arm.
	now = base
	wantExpired := defaultEvictBatchSize*2 + 25
	for i := 0; i < wantExpired; i++ {
		store.Put(fmt.Sprintf("exp-%d", i), i)
	}
	if store.ordered {
		t.Fatal("expected backwards Put to disable ordered for multi-batch test")
	}
	if got := store.evict(base.Add(50 * time.Second)); got != wantExpired || !store.ordered || store.Len() != 2 {
		t.Fatalf("multi-batch fallback: evicted=%d ordered=%v len=%d", got, store.ordered, store.Len())
	}
	// Fallback drain to empty re-arms ordered and resets hasLastPut.
	now = base
	store.Put("last-old", 99)
	if got := store.evict(base.Add(200 * time.Second)); got != 3 || !store.ordered || store.hasLastPut {
		t.Fatalf("fallback drain: evicted=%d ordered=%v hasLastPut=%v", got, store.ordered, store.hasLastPut)
	}
}

func TestLRUStore_EvictBoundedBatchRace(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var unixNano atomic.Int64
	unixNano.Store(base.UnixNano())
	clock := func() time.Time { return time.Unix(0, unixNano.Load()) }

	ttl := 10 * time.Second
	store := NewLRUStore[int, int](2000, ttl, 5*time.Millisecond, clock)
	defer store.Close()

	const expiredCount = defaultEvictBatchSize*3 + 77
	for i := 0; i < expiredCount; i++ {
		store.Put(i, i)
	}
	unixNano.Store(base.Add(ttl + time.Second).UnixNano())
	for i := expiredCount; i < expiredCount+100; i++ {
		store.Put(i, i)
	}

	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store.evict(clock())
		}()
	}
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				k := expiredCount + (id*200+j)%100
				store.Put(k, j)
				store.Get(k)
				_ = store.Len()
				if j%50 == 0 {
					store.Range(func(_, _ int) bool { return false })
				}
			}
		}(g)
	}
	wg.Wait()

	if store.Len() != 100 {
		t.Fatalf("expected 100 fresh entries remaining, got %d", store.Len())
	}
	for i := 0; i < expiredCount; i++ {
		if _, ok := store.Get(i); ok {
			t.Fatalf("expected expired key %d to be evicted", i)
		}
	}
}

func appendExpiredAtTail(s *LRUStore[uint64, struct{}], expCount int, oldTime time.Time) {
	s.Lock()
	defer s.Unlock()
	for j := 0; j < expCount; j++ {
		k := uint64(10_000_000 + j)
		ent := &entry[uint64, struct{}]{Key: k, lastAccessTime: oldTime}
		ent.next = s.lruList.tail
		ent.prev = s.lruList.tail.prev
		s.lruList.tail.prev.next = ent
		s.lruList.tail.prev = ent
		s.freeTable[k] = ent
	}
}

func BenchmarkLRUStoreEvict(b *testing.B) {
	for _, n := range []int{50000, 100000, 200000} {
		b.Run(fmt.Sprintf("N=%d/expired=0", n), func(b *testing.B) {
			now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			s := NewLRUStore[uint64, struct{}](n, 20*time.Minute, 0, func() time.Time { return now })
			defer s.Close()
			for i := 0; i < n; i++ {
				s.Put(uint64(i), struct{}{})
			}
			checkAt := now.Add(5 * time.Minute)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.evict(checkAt)
			}
		})
	}

	const n = 200000
	for _, expCount := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("N=%d/expired=%d", n, expCount), func(b *testing.B) {
			base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			freshTime := base.Add(25 * time.Minute)
			s := NewLRUStore[uint64, struct{}](n+expCount, 20*time.Minute, 0, func() time.Time { return freshTime })
			defer s.Close()
			for i := 0; i < n-expCount; i++ {
				s.Put(uint64(i), struct{}{})
			}
			evictAt := freshTime.Add(time.Minute)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				appendExpiredAtTail(s, expCount, base)
				b.StartTimer()
				s.evict(evictAt)
			}
		})
	}
}
