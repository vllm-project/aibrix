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
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// mockPodLifecycleListener records every OnPodFlakyReAdd call for assertions. An
// optional onCall hook runs synchronously inside OnPodFlakyReAdd, e.g. to inspect
// cache state at the exact moment the listener fires.
type mockPodLifecycleListener struct {
	mu     sync.Mutex
	calls  []*v1.Pod
	onCall func(pod *v1.Pod)
}

func (m *mockPodLifecycleListener) OnPodFlakyReAdd(pod *v1.Pod) {
	m.mu.Lock()
	m.calls = append(m.calls, pod)
	m.mu.Unlock()
	if m.onCall != nil {
		m.onCall(pod)
	}
}

func (m *mockPodLifecycleListener) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// backdateDeletedPod ages a pod's deletedPodSnapshot to simulate a real gap having
// elapsed (avoids a real sleep) -- comfortably past flakyReAddMinObservedGap,
// comfortably under recentlyDeletedPodGracePeriod.
func backdateDeletedPod(t *testing.T, c *Store, namespace, podName string) {
	t.Helper()
	key := namespace + "/" + podName
	snap, ok := c.recentlyDeletedPods.Load(key)
	assert.True(t, ok)
	snap.deletedAt = snap.deletedAt.Add(-2 * flakyReAddMinObservedGap)
	c.recentlyDeletedPods.Store(key, snap)
}

// TestFlakyReAddNotifiesListenerAfterRealGap covers the core case
// OnPodFlakyReAdd exists for: a pod is genuinely absent from the cache for a
// measurable amount of time (a watch gap or service-discovery blip, not the
// synchronous delete-then-add pair updatePod performs for every in-place K8s pod
// update) and then reappears at the same IP. This is exactly the scenario that
// let requests route to a just-reappeared, unconfirmed-healthy pod with no
// proactive gate.
func TestFlakyReAddNotifiesListenerAfterRealGap(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	listener := &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(listener)

	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	assert.Equal(t, 0, listener.callCount(), "the initial add is not a re-add and must not notify")

	cache.deletePod(pod)
	backdateDeletedPod(t, cache, namespace, podName)

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))

	assert.Equal(t, 1, listener.callCount(), "a re-add after a real gap must notify listeners exactly once")
}

// A listener that unregisters is no longer notified, the others still are, and
// unregistering one that is not registered (or twice) does nothing.
func TestUnregisteredListenerIsNotNotified(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	gone, kept := &mockPodLifecycleListener{}, &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(gone)
	cache.RegisterPodLifecycleListener(kept)
	cache.UnregisterPodLifecycleListener(gone)
	cache.UnregisterPodLifecycleListener(gone)
	cache.UnregisterPodLifecycleListener(&mockPodLifecycleListener{})

	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	cache.deletePod(pod)
	backdateDeletedPod(t, cache, namespace, podName)
	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))

	assert.Equal(t, 0, gone.callCount(), "an unregistered listener must not be notified")
	assert.Equal(t, 1, kept.callCount(), "the other listener is unaffected")
}

// TestFlakyReAddViaUpdatePodNotifiesListener is the updatePod counterpart of the
// test above: a pod that was genuinely absent and then comes back through an
// update event (an informer relist can deliver the first sight of a pod as an
// update) is a flaky re-add too.
func TestFlakyReAddViaUpdatePodNotifiesListener(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	listener := &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(listener)

	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	cache.deletePod(pod)
	backdateDeletedPod(t, cache, namespace, podName)

	newPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.updatePod(pod, newPod)

	assert.Equal(t, 1, listener.callCount(), "a re-add after a real gap must notify through updatePod as well")
	assert.Same(t, newPod, listener.calls[0], "the listener is given the pod that came back")
}

// TestInPlaceUpdateDoesNotNotifyListener covers the failure mode a naive
// implementation (notifying on every recentlyDeletedPods resume, regardless of
// elapsed time) would hit: updatePod performs its own delete-then-add pair for
// every in-place K8s pod update (see addPodLocked's resume branch), microseconds
// apart. Without flakyReAddMinObservedGap, this would fire OnPodFlakyReAdd -- and
// therefore proactively exclude the pod from routing -- on every single routine
// status update to a perfectly healthy, continuously-serving pod.
func TestInPlaceUpdateDoesNotNotifyListener(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	listener := &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(listener)

	oldPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(oldPod)
	assert.Equal(t, 0, listener.callCount())

	newPod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	newPod.Status.Phase = v1.PodRunning // an arbitrary in-place field change
	cache.updatePod(oldPod, newPod)

	assert.Equal(t, 0, listener.callCount(),
		"updatePod's own synchronous delete+add for an in-place update must not be mistaken for a flaky re-add")
}

// TestGenuineRecreationDoesNotNotifyListener covers a same-named pod recreated as
// a genuinely different backend (a new IP): addPodLocked's resume condition
// itself does not fire for an IP mismatch (see
// TestDoneRequestCountAfterSameNamePodRecreationDoesNotDecrementNewPod), so there
// is no flaky-re-add signal to report -- a fresh backend has no history to be
// proactively suspicious of.
func TestGenuineRecreationDoesNotNotifyListener(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
	)

	cache := NewForTest()
	listener := &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(listener)

	oldPod := requestTrackerTestPod(podName, namespace, modelName, "10.0.0.1")
	cache.addPod(oldPod)
	cache.deletePod(oldPod)
	backdateDeletedPod(t, cache, namespace, podName)

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, "10.0.0.2"))

	assert.Equal(t, 0, listener.callCount())
}

// TestFlakyReAddBelowMinGapDoesNotNotifyListener is the boundary check for
// flakyReAddMinObservedGap itself: a re-add whose observed gap is under the
// threshold must not notify, regardless of how it got there.
func TestFlakyReAddBelowMinGapDoesNotNotifyListener(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()
	listener := &mockPodLifecycleListener{}
	cache.RegisterPodLifecycleListener(listener)

	pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
	cache.addPod(pod)
	cache.deletePod(pod)

	cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))

	assert.Equal(t, 0, listener.callCount(),
		"a re-add with no real observed gap (the common case for this test's own execution speed) must not notify")

	// Sanity check on the threshold's own scale: it must be small enough for the
	// gap check above to be meaningful in a fast unit test, but not zero.
	assert.Greater(t, flakyReAddMinObservedGap, time.Duration(0))
}

// TestFlakyReAddListenerFiresAfterCacheLockReleased guards the contract that
// OnPodFlakyReAdd runs only once c.mu is released, on both the addPod and the
// updatePod path. A listener fired under c.mu would block every other pod/model
// event behind it, and would deadlock the moment it called back into the Cache.
//
// go test -race cannot catch this class of bug on its own: every individual
// access is already properly synchronized, so nothing trips the low-level race
// detector. This test instead directly checks the property the contract
// requires -- that c.mu is not held at the instant the listener runs -- via
// TryLock, which fails immediately (rather than deadlocking the test process)
// if the lock is still held.
func TestFlakyReAddListenerFiresAfterCacheLockReleased(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	for name, reAdd := range map[string]func(c *Store, oldPod *v1.Pod){
		"addPod": func(c *Store, _ *v1.Pod) {
			c.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
		},
		"updatePod": func(c *Store, oldPod *v1.Pod) {
			c.updatePod(oldPod, requestTrackerTestPod(podName, namespace, modelName, podIP))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache := NewForTest()
			var lockHeldDuringCallback bool
			listener := &mockPodLifecycleListener{
				onCall: func(*v1.Pod) {
					if !cache.mu.TryLock() {
						lockHeldDuringCallback = true
						return
					}
					cache.mu.Unlock()
				},
			}
			cache.RegisterPodLifecycleListener(listener)

			pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
			cache.addPod(pod)
			cache.deletePod(pod)
			backdateDeletedPod(t, cache, namespace, podName)

			reAdd(cache, pod)

			assert.Equal(t, 1, listener.callCount(), "sanity check: the listener must actually have run")
			assert.False(t, lockHeldDuringCallback,
				"OnPodFlakyReAdd must fire only after c.mu is released, per PodLifecycleListener's contract")
		})
	}
}

// TestFlakyReAddConcurrentListenerRegistrationDoesNotRace guards against a data
// race between RegisterPodLifecycleListener (append) and the flaky-re-add
// notification path (addPod/updatePod iterate their copy of the listeners only
// after c.mu is released, per PodLifecycleListener's contract). Without
// RegisterPodLifecycleListener taking c.mu and the notification path copying the
// slice under c.mu before that unlock (podLifecycleListenersLocked), a
// concurrent Register call reallocating the backing array races with the
// unlocked range over c.podLifecycleListeners. Run with -race.
func TestFlakyReAddConcurrentListenerRegistrationDoesNotRace(t *testing.T) {
	const (
		modelName = "test-model"
		namespace = "default"
		podName   = "decode-0"
		podIP     = "10.0.0.1"
	)

	cache := NewForTest()

	// Bounded, not "spin until told to stop": an unbounded registration loop
	// would keep growing c.podLifecycleListeners for as long as it's scheduled,
	// which is unbounded CPU/memory work under -race's instrumentation. A fixed
	// count run concurrently with the loop below is enough to give the race
	// detector many chances to observe an overlap.
	const registrations = 200
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < registrations; i++ {
			cache.RegisterPodLifecycleListener(&mockPodLifecycleListener{})
		}
	}()
	defer wg.Wait()

	// Drive several genuine flaky re-adds while registration is racing above,
	// to give the race detector many chances to observe an overlap between
	// the append and the post-unlock notification loop.
	for i := 0; i < 20; i++ {
		pod := requestTrackerTestPod(podName, namespace, modelName, podIP)
		cache.addPod(pod)
		cache.deletePod(pod)
		backdateDeletedPod(t, cache, namespace, podName)

		cache.addPod(requestTrackerTestPod(podName, namespace, modelName, podIP))
	}
}

// The shared lookup omits the pods GetPodsRunningRequestsApprox omits, nil ones included.
func TestResolveRoutingPodsSkipsNilAndUnknownPods(t *testing.T) {
	store := &Store{}
	known := &Pod{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}}
	atomic.StoreInt32(&known.runningRequests, 3)
	store.metaPods.Store("ns/a", known)
	unknown := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	pods := []*v1.Pod{nil, known.Pod, unknown}

	resolved := store.ResolveRoutingPods(pods, "m1")
	require.True(t, resolved.ResolvedFor(store, pods, "m1"))
	require.Equal(t, map[string]int64{"ns/a": 3}, resolved.RunningRequestsApprox())
	require.Equal(t, store.GetPodsRunningRequestsApprox(pods), resolved.RunningRequestsApprox())
	require.False(t, resolved.Tracked(0))
	require.True(t, resolved.Tracked(1))
	require.False(t, resolved.Tracked(2))
}

// A warm-pool pod keeps each claimed model's metrics apart from its own, so the shared lookup
// must read the store the per-pod read picks for the model.
func TestRoutingPodsReadsModelClaimMetrics(t *testing.T) {
	store := &Store{}
	warm := &Pod{
		Pod:          &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: "ns"}},
		claimMetrics: map[string]*modelClaimMetricsTarget{"claimed-a": {}, "claimed-b": {}},
	}
	store.metaPods.Store("ns/warm", warm)
	for model, usage := range map[string]float64{"claimed-a": 0.2, "claimed-b": 0.4, "own": 0.6} {
		require.NoError(t, store.updatePodRecord(warm, model, metrics.KVCacheUsagePerc,
			metrics.PodModelMetricScope, &metrics.SimpleMetricValue{Value: usage}))
	}
	// The pod's own store also has a record for a claimed model; it must not be the one read.
	warm.ModelMetrics.Store(store.getPodModelMetricName("claimed-a", metrics.KVCacheUsagePerc),
		MetricRecord{Value: &metrics.SimpleMetricValue{Value: 0.9}})

	for model, usage := range map[string]float64{"claimed-a": 0.2, "claimed-b": 0.4, "own": 0.6} {
		want, err := store.GetMetricRecordByPodModel("warm", "ns", model, metrics.KVCacheUsagePerc)
		require.NoError(t, err)
		resolved := store.ResolveRoutingPods([]*v1.Pod{warm.Pod}, model)
		got, ok := resolved.ModelRecord(0, resolved.ModelMetricKey(metrics.KVCacheUsagePerc))
		require.True(t, ok, model)
		require.Equal(t, want, got, model)
		require.Equal(t, usage, got.Value.GetSimpleValue(), model)
	}
}

// newPodChurnFleet returns 100 pods for each of n/100 models, named as a ReplicaSet names them.
func newPodChurnFleet(n int) []*v1.Pod {
	pods := make([]*v1.Pod, n)
	for i := range pods {
		model := fmt.Sprintf("model-%03d", i/100)
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-56f768fbcc-%05d", model, i),
				Namespace: "default",
				Labels:    map[string]string{constants.ModelLabelName: model},
			},
			Status: v1.PodStatus{PodIP: fmt.Sprintf("10.0.%d.%d", i/256, i%256)},
		}
	}
	return pods
}

func unregisterPodKeys(pods []*v1.Pod) {
	for _, pod := range pods {
		utils.UnregisterPodKey(pod.Namespace, pod.Name)
	}
}

// BenchmarkStorePodColdStart is the initial informer sync: an empty store adds every pod.
func BenchmarkStorePodColdStart(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			pods := newPodChurnFleet(n)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				store := NewForTest()
				for _, pod := range pods {
					store.addPod(pod)
				}
				b.StopTimer()
				unregisterPodKeys(pods)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkStorePodStatusUpdate is one status update of a tracked pod, which the store handles
// as a delete and re-add.
func BenchmarkStorePodStatusUpdate(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("pods=%d", n), func(b *testing.B) {
			pods := newPodChurnFleet(n)
			store := NewForTest()
			for _, pod := range pods {
				store.addPod(pod)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pod := pods[i%n]
				store.updatePod(pod, pod)
			}
			b.StopTimer()
			unregisterPodKeys(pods)
		})
	}
}

// BenchmarkPodMetricsScrape runs one metrics worker scrape of a vLLM v1 /metrics
// response, which the gateway repeats for every ready pod on each refresh.
func BenchmarkPodMetricsScrape(b *testing.B) {
	payload, err := os.ReadFile("../metrics/testdata/vllm_metrics.txt")
	require.NoError(b, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(b, err)

	pod := newReadyMetricsPod("bench", "uid-bench")
	pod.Status.PodIP = "127.0.0.1"
	pod.Labels[MetricPortLabel] = port
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}
	c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	scrape := func() {
		jobs := make(chan podMetricsJob, 1)
		jobs <- podMetricsJob{Pod: pod}
		close(jobs)
		c.worker(jobs)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scrape()
	}
}

// BenchmarkPodMetricsScrapeChanging runs one metrics worker scrape as BenchmarkPodMetricsScrape
// does, against a server that alternates between two bodies made from the vLLM v1 sample, so
// that every scrape differs from the one before in the chosen families and in nothing else.
func BenchmarkPodMetricsScrapeChanging(b *testing.B) {
	payload, err := os.ReadFile("../metrics/testdata/vllm_metrics.txt")
	require.NoError(b, err)
	require.True(b, bytes.HasSuffix(payload, []byte("\n")),
		"the vLLM sample must end with a newline: the second body is built from whole lines")
	c := &Store{engineMetricsFetcher: metrics.NewEngineMetricsFetcher()}

	// The sample's families that the worker reads, with the bytes of their lines.
	read := map[string]bool{}
	for _, name := range c.getAllAvailableMetrics() {
		if def, ok := metrics.Metrics[name]; ok && def.MetricSource == metrics.PodRawMetrics {
			if raw, ok := def.EngineMetricsNameMapping["vllm"]; ok {
				read[raw] = true
			}
		}
	}
	readBytes := map[string]int{}
	total := 0
	forEachSampleLine(payload, func(family string, line []byte) []byte {
		if read[family] {
			readBytes[family] += len(line)
			total += len(line)
		}
		return line
	})
	all := make([]string, 0, len(readBytes))
	for family := range readBytes {
		all = append(all, family)
	}
	sort.Strings(all)
	generating := []string{"vllm:generation_tokens_total", "vllm:inter_token_latency_seconds", "vllm:iteration_tokens_total"}
	requestEnd := append([]string{"http_request_duration_highr_seconds", "http_request_duration_seconds",
		"vllm:e2e_request_latency_seconds", "vllm:kv_cache_usage_perc", "vllm:num_requests_running",
		"vllm:request_decode_time_seconds", "vllm:request_generation_tokens", "vllm:request_inference_time_seconds",
		"vllm:request_prefill_time_seconds", "vllm:request_prompt_tokens", "vllm:request_queue_time_seconds",
		"vllm:request_time_per_output_token_seconds"}, generating...)

	for _, pattern := range []struct {
		name     string
		families []string
	}{
		{"unchanged", nil},
		{"generating", generating},
		{"request_end", requestEnd},
		{"all", all},
	} {
		changed := map[string]bool{}
		var names []string
		bytesChanged := 0
		for _, family := range pattern.families {
			if n, ok := readBytes[family]; ok {
				changed[family] = true
				names = append(names, family)
				bytesChanged += n
			}
		}
		sort.Strings(names)
		// Every value of a changed family grows by 1, so a histogram's buckets stay
		// cumulative and agree with its count.
		second := forEachSampleLine(bytes.Clone(payload), func(family string, line []byte) []byte {
			if !changed[family] || line[0] == '#' {
				return line
			}
			space := bytes.LastIndexByte(line, ' ')
			value, err := strconv.ParseFloat(strings.TrimSpace(string(line[space+1:])), 64)
			require.NoError(b, err, "%s", line)
			return append(append(line[:space+1:space+1], strconv.FormatFloat(value+1, 'g', -1, 64)...), '\n')
		})
		lines := func(text []byte) map[string]string {
			byFamily := map[string]string{}
			forEachSampleLine(text, func(family string, line []byte) []byte {
				byFamily[family] += string(line)
				return line
			})
			return byFamily
		}
		before, after := lines(payload), lines(second)
		require.Equal(b, len(before), len(after))
		for family, text := range before {
			require.Equal(b, changed[family], text != after[family], "%s", family)
		}
		b.Logf("%s: %d of %d read families, %.1f%% of their %d bytes: %v",
			pattern.name, len(names), len(readBytes), 100*float64(bytesChanged)/float64(total), total, names)

		b.Run(pattern.name, func(b *testing.B) {
			bodies := [2][]byte{payload, second}
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(bodies[requests.Add(1)%2])
			}))
			defer server.Close()
			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(b, err)
			// Both bodies parse and convert with the same errors.
			endpoint := net.JoinHostPort("127.0.0.1", port)
			first, err := c.engineMetricsFetcher.FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "bench", c.getAllAvailableMetrics())
			require.NoError(b, err)
			next, err := c.engineMetricsFetcher.FetchAllTypedMetrics(context.Background(), endpoint, "vllm", "bench", c.getAllAvailableMetrics())
			require.NoError(b, err)
			require.Equal(b, len(first.Errors), len(next.Errors))
			require.Equal(b, len(first.ModelMetrics), len(next.ModelMetrics))

			pod := newReadyMetricsPod("bench", "uid-bench")
			pod.Status.PodIP = "127.0.0.1"
			pod.Labels[MetricPortLabel] = port
			c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
			scrape := func() {
				jobs := make(chan podMetricsJob, 1)
				jobs <- podMetricsJob{Pod: pod}
				close(jobs)
				c.worker(jobs)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				scrape()
			}
			b.ReportMetric(100*float64(bytesChanged)/float64(total), "%changed")
		})
	}
}

// forEachSampleLine calls f with each line of the vLLM sample, with its newline if it has one,
// and the family it belongs to there, and returns the lines f returns. Each family's lines
// follow its HELP and TYPE lines, and a histogram's series carry its name with a suffix.
func forEachSampleLine(text []byte, f func(family string, line []byte) []byte) []byte {
	var out []byte
	family := ""
	for len(text) > 0 {
		end := bytes.IndexByte(text, '\n') + 1
		if end == 0 {
			// A last line without a newline.
			end = len(text)
		}
		line := text[:end]
		text = text[end:]
		if fields := strings.Fields(string(line)); len(fields) >= 3 && fields[0] == "#" {
			family = fields[2]
		}
		out = append(out, f(family, line)...)
	}
	return out
}

// BenchmarkUpdatePodMetricsSaturated runs one tick of the scrape dispatcher
// (updatePodMetrics) over 1000 ready pods with a zero-capacity job queue, so
// every pod hits the "pool saturated" skip path every tick -- the regime a
// cluster with more pods than the worker pool can keep up with is in on most
// ticks (see AIBRIX_POD_METRICS_WORKER_COUNT, AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS).
func BenchmarkUpdatePodMetricsSaturated(b *testing.B) {
	const numPods = 1000
	c := NewForTest()
	c.podMetricsJobs = make(chan podMetricsJob) // zero-capacity: every send is dropped, never blocks
	for i := 0; i < numPods; i++ {
		pod := newReadyMetricsPod(fmt.Sprintf("bench-pod-%d", i), fmt.Sprintf("uid-bench-%d", i))
		c.metaPods.Store(utils.GeneratePodKey(pod.Namespace, pod.Name), pod)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.updatePodMetrics()
	}
}
