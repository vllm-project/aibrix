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

package gateway

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/least"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/blacklist"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

func silenceGatewayBenchKlog(b *testing.B) {
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	_ = fs.Set("alsologtostderr", "false")
	_ = fs.Set("stderrthreshold", "FATAL")
	klog.SetOutput(io.Discard)
	b.Cleanup(func() {
		_ = fs.Set("logtostderr", "true")
		_ = fs.Set("stderrthreshold", "ERROR")
		klog.SetOutput(os.Stderr)
	})
}

// BenchmarkSelectTargetPod_PrefixCache measures validateModelAvailability +
// selectTargetPod for prefix-cache routing across N={50, 500, 2000} and
// K={0, 16}. Comparing K=0 and K=16 isolates the per-K gain from PodArray's
// cached KeySet/ByKey index and the O(holders + K) FindCandidates path.
func BenchmarkSelectTargetPod_PrefixCache(b *testing.B) {
	silenceGatewayBenchKlog(b)
	prompts := make([]string, 32)
	for i := range prompts {
		prompts[i] = fmt.Sprintf("session %d: ", i) + strings.Repeat("shared prefix prompt text ", 32)
	}

	for _, k := range []int{0, 16} {
		for _, n := range []int{50, 500, 2000} {
			b.Run(fmt.Sprintf("K=%d/N=%d", k, n), func(b *testing.B) {
				pods := make([]*v1.Pod, n)
				for i := range pods {
					pods[i] = &v1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("pod-%04d", i),
							Namespace: "ns",
							Labels:    map[string]string{constants.ModelLabelPort: "8000"},
						},
						Status: v1.PodStatus{
							PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
							Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
						},
					}
				}
				store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
				rm := routing.NewRouterManagerWithCache(store)
				rm.Init()
				b.Cleanup(func() { _ = rm.Close() })
				s := &Server{cache: store, routerManager: rm}

				var profile *types.ResolvedConfigProfile
				if k > 0 {
					raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, k))
					profile = &types.ResolvedConfigProfile{
						RoutingConfig: raw,
						Routing:       configprofiles.ParseRoutingConfig(raw),
					}
				}

				// Warm the prefix index with all 32 prompts so requests hit holders.
				podsArr, errRes := s.validateModelAvailability("warm", "m")
				if errRes != nil {
					b.Fatalf("warm validateModelAvailability failed: %v", errRes)
				}
				for i, prompt := range prompts {
					ctx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompt, fmt.Sprintf("warm-%d", i), "")
					ctx.ConfigProfile = profile
					if _, err := s.selectTargetPod(context.Background(), ctx, podsArr, ""); err != nil {
						b.Fatal(err)
					}
					ctx.Delete()
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					podsArr, errRes := s.validateModelAvailability("req-bench", "m")
					if errRes != nil {
						b.Fatalf("validateModelAvailability failed: %v", errRes)
					}
					ctx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", prompts[i%len(prompts)], "req-bench", "")
					ctx.ConfigProfile = profile
					if _, err := s.selectTargetPod(context.Background(), ctx, podsArr, ""); err != nil {
						b.Fatal(err)
					}
					ctx.Delete()
				}
			})
		}
	}
}

// BenchmarkSelectTargetPod_RoutableSnapshot measures validateModelAvailability +
// selectTargetPod over a shared model snapshot across fleet sizes N={50, 500, 2000}
// and candidate-stage settings K={0, 16}. At K=0 the shuffle still needs a private
// slice copy, so caching PodArray.Routable() saves the per-request readiness scans
// (CountRoutablePods + FilterRoutablePods); at K=16 the candidate stage returns a
// fresh K-pod slice, so caching also eliminates the O(N) ready-pod slice allocation.
func BenchmarkSelectTargetPod_RoutableSnapshot(b *testing.B) {
	for _, k := range []int{0, 16} {
		for _, n := range []int{50, 500, 2000} {
			b.Run(fmt.Sprintf("K=%d/N=%d", k, n), func(b *testing.B) {
				pods := make([]*v1.Pod, n)
				for i := range pods {
					pods[i] = &v1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("pod-%04d", i),
							Namespace: "ns",
							Labels:    map[string]string{constants.ModelLabelPort: "8000"},
						},
						Status: v1.PodStatus{
							PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
							Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
						},
					}
				}
				store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
				rm := routing.NewRouterManagerWithCache(store)
				rm.Init()
				b.Cleanup(func() { _ = rm.Close() })
				s := &Server{cache: store, routerManager: rm}

				var profile *types.ResolvedConfigProfile
				if k > 0 {
					raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, k))
					profile = &types.ResolvedConfigProfile{
						RoutingConfig: raw,
						Routing:       configprofiles.ParseRoutingConfig(raw),
					}
				}

				// Warm the snapshot lookup once before timing.
				if _, errRes := s.validateModelAvailability("warm", "m"); errRes != nil {
					b.Fatalf("warm validateModelAvailability failed: %v", errRes)
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					podsArr, errRes := s.validateModelAvailability("req-bench", "m")
					if errRes != nil {
						b.Fatalf("validateModelAvailability failed: %v", errRes)
					}
					ctx := types.NewRoutingContext(context.Background(), least.RouterLeastRequest, "m", "hello world", "req-bench", "")
					ctx.ConfigProfile = profile
					if _, err := s.selectTargetPod(context.Background(), ctx, podsArr, ""); err != nil {
						b.Fatal(err)
					}
					ctx.Delete()
				}
			})
		}
	}
}

// BenchmarkSelectTargetPod_Redis measures one routing decision end to end, running-request
// reads included, against a real Redis (#3322). Set AIBRIX_BENCH_REDIS_ADDR (for example
// localhost:6379); the benchmark flushes that Redis's current database.
func BenchmarkSelectTargetPod_Redis(b *testing.B) {
	addr := os.Getenv("AIBRIX_BENCH_REDIS_ADDR")
	if addr == "" {
		b.Skip("set AIBRIX_BENCH_REDIS_ADDR to a Redis this benchmark may flush")
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	b.Cleanup(func() { _ = client.Close() })

	for _, n := range []int{500, 2000} {
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			b.Fatal(err)
		}
		pods := make([]*v1.Pod, n)
		for i := range pods {
			pods[i] = &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%04d", i), Namespace: "ns"},
				Status: v1.PodStatus{
					PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
				},
			}
		}
		store := cache.InitWithPods(cache.New(client, nil, nil), pods, "m")
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		b.Cleanup(func() { _ = rm.Close() })
		s := &Server{cache: store, routerManager: rm}

		for _, strategy := range []types.RoutingAlgorithm{least.RouterLeastRequest, routing.RouterLoadBalance, routing.RouterRandom} {
			b.Run(fmt.Sprintf("%s/N=%d", strategy, n), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					ctx := types.NewRoutingContext(context.Background(), strategy, "m", "hello world", "req-bench", "")
					if _, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, ""); err != nil {
						b.Fatal(err)
					}
					ctx.Delete()
				}
			})
		}
	}
}

// BenchmarkSelectTargetPod_BlacklistTracked measures one least-request routing decision over
// 5,000 ready pods with the candidate stage at K=8, as the blacklist tracks more of them. The
// blacklist filters the K candidates, not the fleet, so the cost of a decision must not grow with
// the number of tracked pods: a pod is tracked once a sweep has reported a failed probe for it, closed or not.
// None of the pods is excluded in any case, so every case routes over the same candidates.
func BenchmarkSelectTargetPod_BlacklistTracked(b *testing.B) {
	const n = 5000
	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("pod-%04d", i), Namespace: "ns",
				Labels: map[string]string{constants.ModelLabelPort: "8000"},
			},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	store := cache.InitWithPods(cache.New(nil, nil, nil), pods, "m")
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	b.Cleanup(func() { _ = rm.Close() })
	raw := json.RawMessage(`{"candidate":{"k":8}}`)
	profile := &types.ResolvedConfigProfile{RoutingConfig: raw, Routing: configprofiles.ParseRoutingConfig(raw)}

	for _, tc := range []struct {
		name    string
		tracked []*v1.Pod
	}{
		{"tracked=0_fastpath", nil},
		{"tracked=1_unrelated_pod", pods[:1]},
		{"tracked=all_5000_closed", pods},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := &Server{cache: store, routerManager: rm}
			for _, pod := range tc.tracked {
				// One failed sweep creates the entry and leaves the breaker closed: it takes
				// several in a row to open it.
				s.podBlacklist.RecordProbeResult(pod, blacklist.ProbeDegraded, "GET /v1/models did not list the model")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx := types.NewRoutingContext(context.Background(), least.RouterLeastRequest, "m", "hello world", "req-bench", "")
				ctx.ConfigProfile = profile
				if _, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, ""); err != nil {
					b.Fatal(err)
				}
				ctx.Delete()
			}
		})
	}
}
