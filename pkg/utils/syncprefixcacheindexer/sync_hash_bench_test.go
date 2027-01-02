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

package syncprefixcacheindexer

import (
	crand "crypto/rand"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkMatchPrefix measures read performance
func BenchmarkMatchPrefix(b *testing.B) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Setup test data
	numContexts := 100
	numPrefixesPerContext := 100
	tokenSize := 1024 // 1KB tokens

	// Pre-populate table
	for i := 0; i < numContexts; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		loraID := int64(i)
		podName := fmt.Sprintf("pod-%d", i)

		tokens := make([]byte, tokenSize)
		_, _ = crand.Read(tokens)
		hashes := table.GetPrefixHashes(tokens)

		// Use all hashes if we have fewer than numPrefixesPerContext
		if len(hashes) < numPrefixesPerContext {
			_ = table.AddPrefix(modelName, loraID, podName, hashes)
		} else {
			_ = table.AddPrefix(modelName, loraID, podName, hashes[:numPrefixesPerContext])
		}
	}

	// Benchmark concurrent reads
	benchmarks := []struct {
		name       string
		numReaders int
	}{
		{"1Reader", 1},
		{"10Readers", 10},
		{"100Readers", 100},
		{"1000Readers", 1000},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			b.ResetTimer()

			var wg sync.WaitGroup
			numOpsPerReader := b.N / bm.numReaders
			if numOpsPerReader == 0 {
				numOpsPerReader = 1
			}

			for i := 0; i < bm.numReaders; i++ {
				wg.Add(1)
				go func(readerID int) {
					defer wg.Done()

					modelName := fmt.Sprintf("model-%d", readerID%numContexts)
					loraID := int64(readerID % numContexts)
					podName := fmt.Sprintf("pod-%d", readerID%numContexts)
					readyPods := map[string]struct{}{podName: {}}

					tokens := make([]byte, tokenSize)
					_, _ = crand.Read(tokens)

					for j := 0; j < numOpsPerReader; j++ {
						table.MatchPrefix(modelName, loraID, tokens, readyPods)
					}
				}(i)
			}

			wg.Wait()
		})
	}
}

// BenchmarkMatchPrefixSharedPrefix measures MatchPrefix when every candidate pod
// holds the full prompt prefix, the worst case for the per-block walk over pods.
// BenchmarkMatchPrefix gives each pod its own context, so it never exercises
// that path.
func BenchmarkMatchPrefixSharedPrefix(b *testing.B) {
	const (
		promptTokens = 240000
		bytesPerTok  = 4   // tokens are encoded as big-endian int32
		blockBytes   = 256 // 64 tokens per block, 3,750 blocks for this prompt
	)

	for _, numPods := range []int{8, 96} {
		b.Run(fmt.Sprintf("pods=%d", numPods), func(b *testing.B) {
			table := NewSyncPrefixHashTable()
			defer table.Close()
			table.blockSize = blockBytes

			tokens := make([]byte, promptTokens*bytesPerTok)
			_, _ = crand.Read(tokens)
			hashes := table.GetPrefixHashes(tokens)

			readyPods := make(map[string]struct{}, numPods)
			for i := 0; i < numPods; i++ {
				podName := fmt.Sprintf("default/pod-%d", i)
				readyPods[podName] = struct{}{}
				if err := table.AddPrefix("model", -1, podName, hashes); err != nil {
					b.Fatal(err)
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				matched, _ := table.MatchPrefix("model", -1, tokens, readyPods)
				if len(matched) != numPods {
					b.Fatalf("matched %d pods, want %d", len(matched), numPods)
				}
			}
		})
	}
}

// BenchmarkAddPrefix measures write performance
func BenchmarkAddPrefix(b *testing.B) {
	benchmarks := []struct {
		name       string
		numWriters int
	}{
		{"1Writer", 1},
		{"10Writers", 10},
		{"100Writers", 100},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			table := NewSyncPrefixHashTable()
			defer table.Close()

			b.ResetTimer()

			var wg sync.WaitGroup
			numOpsPerWriter := b.N / bm.numWriters
			if numOpsPerWriter == 0 {
				numOpsPerWriter = 1
			}

			for i := 0; i < bm.numWriters; i++ {
				wg.Add(1)
				go func(writerID int) {
					defer wg.Done()

					for j := 0; j < numOpsPerWriter; j++ {
						modelName := fmt.Sprintf("model-%d", writerID)
						loraID := int64(writerID)
						podName := fmt.Sprintf("pod-%d-%d", writerID, j)

						tokens := make([]byte, 1024)
						_, _ = crand.Read(tokens)
						hashes := table.GetPrefixHashes(tokens)

						_ = table.AddPrefix(modelName, loraID, podName, hashes)
					}
				}(i)
			}

			wg.Wait()
		})
	}
}

// BenchmarkMixedOperations measures mixed read/write performance
func BenchmarkMixedOperations(b *testing.B) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	// Pre-populate with some data
	for i := 0; i < 50; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		loraID := int64(i)
		podName := fmt.Sprintf("pod-%d", i)

		tokens := make([]byte, 1024)
		_, _ = crand.Read(tokens)
		hashes := table.GetPrefixHashes(tokens)

		_ = table.AddPrefix(modelName, loraID, podName, hashes)
	}

	b.ResetTimer()

	var wg sync.WaitGroup
	numWorkers := 100
	numOpsPerWorker := b.N / numWorkers
	if numOpsPerWorker == 0 {
		numOpsPerWorker = 1
	}

	// 80% reads, 20% writes
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			for j := 0; j < numOpsPerWorker; j++ {
				if rand.Float32() < 0.8 {
					// Read operation
					modelName := fmt.Sprintf("model-%d", rand.Intn(50))
					loraID := int64(rand.Intn(50))
					podName := fmt.Sprintf("pod-%d", rand.Intn(50))
					readyPods := map[string]struct{}{podName: {}}

					tokens := make([]byte, 1024)
					_, _ = crand.Read(tokens)

					table.MatchPrefix(modelName, loraID, tokens, readyPods)
				} else {
					// Write operation
					modelName := fmt.Sprintf("model-%d", workerID)
					loraID := int64(workerID)
					podName := fmt.Sprintf("pod-%d-%d", workerID, j)

					tokens := make([]byte, 1024)
					_, _ = crand.Read(tokens)
					hashes := table.GetPrefixHashes(tokens)

					_ = table.AddPrefix(modelName, loraID, podName, hashes)
				}
			}
		}(i)
	}

	wg.Wait()
}

// BenchmarkProcessBlockStored measures event processing performance
func BenchmarkProcessBlockStored(b *testing.B) {
	benchmarks := []struct {
		name           string
		numProcessors  int
		blocksPerEvent int
	}{
		{"1Proc_10Blocks", 1, 10},
		{"10Proc_10Blocks", 10, 10},
		{"100Proc_10Blocks", 100, 10},
		{"10Proc_100Blocks", 10, 100},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			table := NewSyncPrefixHashTable()
			defer table.Close()

			b.ResetTimer()

			var wg sync.WaitGroup
			numOpsPerProcessor := b.N / bm.numProcessors
			if numOpsPerProcessor == 0 {
				numOpsPerProcessor = 1
			}

			for i := 0; i < bm.numProcessors; i++ {
				wg.Add(1)
				go func(procID int) {
					defer wg.Done()

					for j := 0; j < numOpsPerProcessor; j++ {
						modelName := fmt.Sprintf("model-%d", procID)
						loraID := int64(procID)
						sourcePod := fmt.Sprintf("pod-%d", procID)

						// Create event with multiple blocks
						blockHashes := make([]int64, bm.blocksPerEvent)
						tokens := make([][]byte, bm.blocksPerEvent)

						for k := 0; k < bm.blocksPerEvent; k++ {
							blockHashes[k] = int64(procID*1000000 + j*1000 + k)
							blockTokens := make([]byte, prefixCacheBlockSize)
							_, _ = crand.Read(blockTokens)
							tokens[k] = blockTokens
						}

						event := BlockStored{
							BlockHashes: blockHashes,
							Tokens:      tokens,
							ModelName:   modelName,
							LoraID:      loraID,
							SourcePod:   sourcePod,
						}

						_ = table.ProcessBlockStored(event)
					}
				}(i)
			}

			wg.Wait()
		})
	}
}

// BenchmarkGetPrefixHashes measures hash computation performance
func BenchmarkGetPrefixHashes(b *testing.B) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	sizes := []int{
		100,    // 100 bytes
		1024,   // 1 KB
		10240,  // 10 KB
		102400, // 100 KB
	}

	for _, size := range sizes {
		b.Run(fmt.Sprintf("Size_%d", size), func(b *testing.B) {
			tokens := make([]byte, size)
			_, _ = crand.Read(tokens)

			b.ResetTimer()
			b.SetBytes(int64(size))

			for i := 0; i < b.N; i++ {
				_ = table.GetPrefixHashes(tokens)
			}
		})
	}
}

// BenchmarkContextCreation measures context creation overhead
func BenchmarkContextCreation(b *testing.B) {
	table := NewSyncPrefixHashTable()
	defer table.Close()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		loraID := int64(i)
		podName := fmt.Sprintf("pod-%d", i)

		tokens := []byte{1, 2, 3, 4}
		hashes := table.GetPrefixHashes(tokens)

		_ = table.AddPrefix(modelName, loraID, podName, hashes)
	}
}

// BenchmarkEviction measures eviction performance
func BenchmarkEviction(b *testing.B) {
	// Create table with custom eviction settings
	table := &SyncPrefixHashTable{
		seed:                  12345,
		maxContexts:           maxContexts,
		maxPrefixesPerContext: maxPrefixesPerContext,
		blockSize:             prefixCacheBlockSize,
		evictionInterval:      1 * time.Hour, // Disable automatic eviction
		evictionDuration:      1 * time.Minute,
		stopCh:                make(chan struct{}),
	}

	// Start eviction worker
	table.wg.Add(1)
	go table.evictionWorker()
	defer table.Close()

	// Pre-populate with many contexts
	numContexts := 1000
	for i := 0; i < numContexts; i++ {
		modelName := fmt.Sprintf("model-%d", i)
		loraID := int64(i)
		podName := fmt.Sprintf("pod-%d", i)

		tokens := make([]byte, 1024)
		_, _ = crand.Read(tokens)
		hashes := table.GetPrefixHashes(tokens)

		_ = table.AddPrefix(modelName, loraID, podName, hashes)
	}

	// Make half of them expired
	halfContexts := numContexts / 2
	table.contextMap.Range(func(key, value interface{}) bool {
		if halfContexts <= 0 {
			return false
		}
		contextData := value.(*ContextData)
		contextData.prefixStore.lastAccess.Store(time.Now().Add(-2 * time.Minute).Unix())
		halfContexts--
		return true
	})

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		table.performEviction()
	}
}

// BenchmarkMatchPrefixDuringSweep measures how long lookups wait while the
// periodic sweep walks a large context, for several batch sizes and pods per
// prefix. The index always holds 1,024,000 (prefix, pod) entries and none are
// expired, so every sweep checks all of them. batch=all never releases the
// lock. Run it with a fixed count, for example -benchtime=20x.
func BenchmarkMatchPrefixDuringSweep(b *testing.B) {
	const (
		entries      = 1024000
		readers      = 8
		readInterval = 2 * time.Millisecond
		promptBlocks = 64
	)
	for _, podsPerPrefix := range []int{1, 10, 100} {
		table := NewSyncPrefixHashTable()
		data := table.getOrCreateContextData(ModelContext{ModelName: testModelName, LoraID: -1})

		tokens := make([]byte, promptBlocks*table.blockSize)
		hashes := table.GetPrefixHashes(tokens)
		ready := make(map[string]struct{}, podsPerPrefix)
		for pod := 0; pod < podsPerPrefix; pod++ {
			ready[fmt.Sprintf("default/pod-%d", pod)] = struct{}{}
		}
		prefixes := entries / podsPerPrefix
		now := time.Now().Unix()
		for i := 0; i < prefixes; i++ {
			hash := uint64(i)
			if i < len(hashes) {
				hash = hashes[i]
			}
			pods := make(map[string]*PodInfo, podsPerPrefix)
			for pod := range ready {
				info := &PodInfo{SourcePod: pod}
				info.LastAccessTime.Store(now)
				pods[pod] = info
			}
			data.prefixStore.prefixMap[hash] = pods
		}
		data.prefixStore.totalPrefixes = int64(prefixes)

		for _, batch := range []int{prefixes + 1, 256, 1024, 8192} {
			name := fmt.Sprintf("podsPerPrefix=%d/batch=%d", podsPerPrefix, batch)
			if batch > prefixes {
				name = fmt.Sprintf("podsPerPrefix=%d/batch=all", podsPerPrefix)
			}
			b.Run(name, func(b *testing.B) {
				var sweeping, stop atomic.Bool
				waits := make([][]time.Duration, readers)
				var wg sync.WaitGroup
				for r := 0; r < readers; r++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for !stop.Load() {
							during := sweeping.Load()
							start := time.Now()
							table.MatchPrefix(testModelName, -1, tokens, ready)
							if during {
								waits[r] = append(waits[r], time.Since(start))
							}
							time.Sleep(readInterval)
						}
					}()
				}

				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					time.Sleep(10 * readInterval) // let readers drain the last sweep
					b.StartTimer()
					sweeping.Store(true)
					sweepExpiredPods(data, now-1, batch, nil)
					sweeping.Store(false)
				}
				b.StopTimer()
				stop.Store(true)
				wg.Wait()

				all := slices.Concat(waits...)
				if len(all) == 0 {
					return
				}
				slices.Sort(all)
				b.ReportMetric(float64(all[len(all)*99/100].Microseconds())/1000, "p99-wait-ms")
				b.ReportMetric(float64(all[len(all)-1].Microseconds())/1000, "max-wait-ms")
				b.ReportMetric(float64(len(all)), "lookups")
			})
		}
		table.Close()
	}
}
