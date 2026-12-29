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

package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkScrapeCacheMemory fills the kept scrapes of 100 pods from the vLLM sample through the
// fetcher and reports the heap that one holds: the heap after a collection with the kept
// scrapes, less the same reading after as many scrapes without them, per pod.
func BenchmarkScrapeCacheMemory(b *testing.B) {
	const pods = 100
	payload, err := os.ReadFile(vllmMetricsTestdata)
	require.NoError(b, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	endpoint := strings.TrimPrefix(server.URL, "http://")
	ef := NewEngineMetricsFetcher()
	requested := ef.getAvailableMetricsForEngine(EngineNameVLLM)
	sort.Strings(requested)
	heap := func() (alloc, inuse int64) {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc), int64(ms.HeapInuse)
	}
	scrapeAll := func(caches []ScrapeCache) {
		for i := 0; i < pods; i++ {
			var cache *ScrapeCache
			if caches != nil {
				cache = &caches[i]
			}
			_, err := ef.FetchAllTypedMetricsWithCache(context.Background(), endpoint, EngineNameVLLM, "pod", requested, cache)
			require.NoError(b, err)
		}
	}

	var alloc, inuse int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		caches := make([]ScrapeCache, pods)
		alloc0, inuse0 := heap()
		scrapeAll(nil)
		alloc1, inuse1 := heap()
		scrapeAll(caches)
		alloc2, inuse2 := heap()
		runtime.KeepAlive(caches)
		alloc += (alloc2 - alloc1) - (alloc1 - alloc0)
		inuse += (inuse2 - inuse1) - (inuse1 - inuse0)
	}
	b.ReportMetric(float64(alloc)/float64(b.N*pods), "heap-alloc-B/cache")
	b.ReportMetric(float64(inuse)/float64(b.N*pods), "heap-inuse-B/cache")
}
