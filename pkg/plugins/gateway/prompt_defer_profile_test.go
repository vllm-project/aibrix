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
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	configPb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

type failingRunningRequestsCache struct {
	cache.Cache
}

func (f failingRunningRequestsCache) GetPodsRunningRequests([]*v1.Pod) (map[string]int64, error) {
	return nil, errors.New("simulated running-request read failure")
}

func makeChatBodyOfApproxSize(model string, targetBytes int) []byte {
	prefix := fmt.Sprintf(`{"model":%q,"messages":[{"role":"system","content":"be concise"},{"role":"user","content":"`, model)
	suffix := `"}]}`
	contentLen := targetBytes - len(prefix) - len(suffix)
	if contentLen < 16 {
		contentLen = 16
	}
	unit := "alpha beta gamma delta "
	repeats := (contentLen / len(unit)) + 1
	content := strings.Repeat(unit, repeats)[:contentLen]
	return []byte(prefix + content + suffix)
}

func readyTestPod(name, ip, model, deployment string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName:   model,
				constants.ModelLabelEngine: "vllm",
				constants.ModelLabelPort:   "8000",
				utils.DeploymentIdentifier: deployment,
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: ip,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
}

func testMatchingGPUProfile(deployment string) *cache.ModelGPUProfile {
	return &cache.ModelGPUProfile{
		Deployment: deployment,
		Indexes:    [][]float64{{0, 4, 8}, {0, 4, 8}},
		Tputs:      [][]float64{{10, 10, 10}, {10, 10, 10}, {10, 10, 10}},
		E2E:        [][]float64{{0.5, 0.5, 0.5}, {0.5, 0.5, 0.5}, {0.5, 0.5, 0.5}},
		SLOs:       cache.ModelSLOs{E2E: 1.0},
	}
}

func findSetHeaderValue(headers []*configPb.HeaderValueOption, key string) string {
	for _, h := range headers {
		if h.GetHeader() != nil && strings.EqualFold(h.GetHeader().GetKey(), key) {
			if len(h.GetHeader().GetRawValue()) > 0 {
				return string(h.GetHeader().GetRawValue())
			}
			return h.GetHeader().GetValue()
		}
	}
	return ""
}

func TestPowerOfTwoRoutesAndFallbacksWithoutBuildingPrompt(t *testing.T) {
	const (
		model      = "po2-model"
		deployment = "po2-dep"
	)

	t.Run("single pod bypass, multi-pod load comparison, and multi-port selection", func(t *testing.T) {
		pod1 := readyTestPod("pod-1", "10.0.0.1", model, deployment)
		pod2 := readyTestPod("pod-2", "10.0.0.2", model, deployment)
		pod2.Spec.Containers = []v1.Container{{
			Name: "vllm",
			Env:  []v1.EnvVar{{Name: "data-parallel-size", Value: "2"}},
		}}

		store := cache.InitForTest()
		store = cache.InitWithPods(store, []*v1.Pod{pod1}, model)
		routing.Init()

		rm := routing.NewRouterManagerWithCache(store)
		rm.Register(routing.RouterPowerOfTwo, func() (types.Router, error) {
			return routing.NewPowerOfTwoRouterWithCache(store), nil
		})
		rm.Init()
		srv := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: store, RouterManager: rm, DisableRateLimiting: true})

		// 1. Single-pod bypass path.
		raw1 := makeChatBodyOfApproxSize(model, 1024)
		bodyCopy1 := bytes.Clone(raw1)
		rctx1 := types.NewRoutingContext(context.Background(), "", "", "", "req-po2-single", "")
		defer rctx1.Delete()
		rctx1.ReqPath = PathChatCompletions
		rctx1.ReqHeaders = map[string]string{
			contentTypeKey:        "application/json",
			HeaderRoutingStrategy: string(routing.RouterPowerOfTwo),
		}
		resp1, gotModel, _, term1 := srv.HandleRequestBody(context.Background(), rctx1, "req-po2-single", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: bodyCopy1}},
		}, utils.User{})
		require.Nil(t, resp1.GetImmediateResponse())
		assert.Equal(t, model, gotModel)
		assert.Empty(t, rctx1.Message, "prompt must remain deferred through single-pod power-of-two routing")
		srv.cache.DoneRequestTrace(rctx1, "req-po2-single", model, 12, 4, term1)

		// Clearing bodyCopy1 after HandleRequestBody + DoneRequestTrace proves the lazy sync.OnceValues builder never executed.
		clear(bodyCopy1)
		assert.Empty(t, rctx1.PromptText(), "deferred prompt builder must not have executed during routing or trace completion")

		// 2. Multi-pod + multi-port path with pod1 artificially loaded so pod2 (multi-port) wins.
		store = cache.InitWithPods(store, []*v1.Pod{pod2}, model)
		store = cache.InitWithPodsMetrics(store, map[string]map[string]metrics.MetricValue{
			"pod-2": {
				metrics.RealtimeNumRequestsRunning + "/8000": &metrics.SimpleMetricValue{Value: 5},
				metrics.RealtimeNumRequestsRunning + "/8001": &metrics.SimpleMetricValue{Value: 0},
			},
		})

		busyCtx := types.NewRoutingContext(context.Background(), routing.RouterPowerOfTwo, model, "", "req-busy", "")
		defer busyCtx.Delete()
		busyCtx.SetTargetPod(pod1)
		busyTerm := store.AddRequestCount(busyCtx, "req-busy", model)
		defer store.DoneRequestCount(busyCtx, "req-busy", model, busyTerm)

		raw2 := makeChatBodyOfApproxSize(model, 8192)
		want2 := util.BuildPromptTextForEngine("req-po2-multi", raw2, "vllm")
		bodyCopy2 := bytes.Clone(raw2)
		rctx2 := types.NewRoutingContext(context.Background(), "", "", "", "req-po2-multi", "")
		defer rctx2.Delete()
		rctx2.ReqPath = PathChatCompletions
		rctx2.ReqHeaders = map[string]string{
			contentTypeKey:        "application/json",
			HeaderRoutingStrategy: string(routing.RouterPowerOfTwo),
		}
		resp2, _, _, term2 := srv.HandleRequestBody(context.Background(), rctx2, "req-po2-multi", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: bodyCopy2}},
		}, utils.User{})
		require.Nil(t, resp2.GetImmediateResponse())
		setHeaders := resp2.GetRequestBody().GetResponse().GetHeaderMutation().GetSetHeaders()
		assert.Equal(t, "10.0.0.2:8001", findSetHeaderValue(setHeaders, HeaderTargetPod))
		assert.Empty(t, rctx2.Message)
		// Verify on-demand evaluation still produces exact prompt and prefix key before body is cleared.
		assert.Equal(t, want2.Plain, rctx2.PromptText())
		assert.Equal(t, want2.Key, rctx2.PrefixText())
		srv.cache.DoneRequestTrace(rctx2, "req-po2-multi", model, 32, 8, term2)
	})

	t.Run("running-request read error fallback does not read prompt", func(t *testing.T) {
		pod1 := readyTestPod("pod-a", "10.0.0.10", model, deployment)
		pod2 := readyTestPod("pod-b", "10.0.0.11", model, deployment)
		baseStore := cache.NewWithPodsForTest([]*v1.Pod{pod1, pod2}, model)
		errCache := failingRunningRequestsCache{Cache: baseStore}

		po2 := routing.NewPowerOfTwoRouterWithCache(errCache)
		raw := makeChatBodyOfApproxSize(model, 2048)
		bodyCopy := bytes.Clone(raw)
		rctx := types.NewRoutingContext(context.Background(), routing.RouterPowerOfTwo, model, "", "req-po2-fallback", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		rctx.Engine = "vllm"
		rctx.InitReqBody(bodyCopy)
		setPromptText(rctx, "req-po2-fallback", bodyCopy, false, routing.RouterPowerOfTwo)

		addr, err := po2.Route(rctx, &utils.PodArray{Pods: []*v1.Pod{pod1, pod2}})
		require.NoError(t, err)
		assert.Contains(t, []string{"10.0.0.10:8000", "10.0.0.11:8000"}, addr)
		clear(bodyCopy)
		assert.Empty(t, rctx.PromptText(), "fallback path on count-read error must not evaluate deferred prompt")
	})
}

func TestHandleRequestBody_ProfileCachingAndAccountingMatrix(t *testing.T) {
	const (
		model      = "matrix-model"
		deployment = "matrix-dep"
	)

	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })

	for _, cachingEnabled := range []bool{false, true} {
		for _, withProfile := range []bool{false, true} {
			caseName := fmt.Sprintf("caching=%t/matchingProfile=%t", cachingEnabled, withProfile)
			t.Run(caseName, func(t *testing.T) {
				podA := readyTestPod("pod-a", "10.0.0.1", model, deployment)
				podB := readyTestPod("pod-b", "10.0.0.2", model, deployment)

				store := cache.InitForTest()
				if cachingEnabled {
					store = cache.InitWithProfileCache(store)
				}
				store = cache.InitWithPods(store, []*v1.Pod{podA, podB}, model)
				if withProfile {
					store.UpdateModelProfile(cache.ModelGPUProfileKey(model, deployment), testMatchingGPUProfile(deployment), true)
				}

				rm := routing.NewRouterManagerWithCache(store)
				rm.Register(routing.RouterPowerOfTwo, func() (types.Router, error) {
					return routing.NewPowerOfTwoRouterWithCache(store), nil
				})
				rm.Init()
				srv := NewServerWithOptions(redisClient, nil, nil, ServerOptions{
					Cache:               store,
					RouterManager:       rm,
					DisableRateLimiting: true,
				})
				t.Cleanup(srv.Shutdown)

				for _, size := range []int{512, 8192} {
					for _, strategy := range []types.RoutingAlgorithm{
						routing.RouterSessionAffinity,
						routing.RouterPowerOfTwo,
						routing.RouterLeastRequest,
						"least-latency:2,least-request:1",
					} {
						t.Run(fmt.Sprintf("%s/%dB", strategy, size), func(t *testing.T) {
							var pinnedTarget string
							turns := 1
							if strategy == routing.RouterSessionAffinity {
								turns = 3
							}
							sessionKey := fmt.Sprintf("sess-%t-%t-%d", cachingEnabled, withProfile, size)

							for turn := 0; turn < turns; turn++ {
								reqID := fmt.Sprintf("req-%s-%d-turn-%d", strategy, size, turn)
								rawBody := makeChatBodyOfApproxSize(model, size)
								bodyCopy := bytes.Clone(rawBody)

								rctx := types.NewRoutingContext(context.Background(), "", "", "", reqID, "")
								rctx.ReqPath = PathChatCompletions
								rctx.ReqHeaders = map[string]string{
									contentTypeKey:        "application/json",
									HeaderRoutingStrategy: string(strategy),
								}
								if strategy == routing.RouterSessionAffinity {
									rctx.ReqHeaders[constants.HeaderSessionKey] = sessionKey
								}

								resp, gotModel, _, term := srv.HandleRequestBody(context.Background(), rctx, reqID, &extProcPb.ProcessingRequest{
									Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: bodyCopy}},
								}, utils.User{})
								require.Nil(t, resp.GetImmediateResponse())
								assert.Equal(t, model, gotModel)
								assert.Empty(t, rctx.Message, "prompt must not be built eagerly")
								assert.Empty(t, rctx.PrefixMatchText, "prefix key must not be built eagerly")

								target := rctx.TargetPod()
								require.NotNil(t, target)
								if strategy == routing.RouterSessionAffinity {
									if turn == 0 {
										pinnedTarget = target.Name
									} else {
										assert.Equal(t, pinnedTarget, target.Name, "session-affinity must keep stable pod pinning across turns")
									}
								}

								// Inflight running count must be 1 while active, with no pending-load estimate recorded.
								counts, err := store.GetPodsRunningRequests([]*v1.Pod{target})
								require.NoError(t, err)
								assert.Equal(t, int64(1), counts[utils.GeneratePodKey(target.Namespace, target.Name)])
								_, pendingErr := store.GetMetricValueByPod(target.Name, target.Namespace, metrics.RealtimeNormalizedPendings)
								assert.Error(t, pendingErr, "non-SLO requests must not record pending-load utilization")

								// Complete request and verify running count returns to 0 with zero prompt builds or tokenizations.
								store.DoneRequestTrace(rctx, reqID, model, 24, 12, term)
								countsAfter, err := store.GetPodsRunningRequests([]*v1.Pod{target})
								require.NoError(t, err)
								assert.Zero(t, countsAfter[utils.GeneratePodKey(target.Namespace, target.Name)])

								clear(bodyCopy)
								assert.Empty(t, rctx.PromptText(), "zero prompt builds or tokenizations should occur across HandleRequestBody and accounting")
								rctx.Delete()
							}
						})
					}
				}
			})
		}
	}
}

func TestHandleRequestBody_PreservesSLOLoadLoggingAutoProfileAndPromptReaders(t *testing.T) {
	const (
		model      = "preserve-model"
		deployment = "preserve-dep"
	)

	t.Run("SLO routing with profile caching enabled preserves exact pending-load estimate", func(t *testing.T) {
		podA := readyTestPod("pod-a", "10.0.0.1", model, deployment)
		podB := readyTestPod("pod-b", "10.0.0.2", model, deployment)

		store := cache.InitWithProfileCache(cache.InitForTest())
		routing.Init()
		store = cache.InitWithPods(cache.InitWithModelRouterProvider(store, routing.NewSLORouter), []*v1.Pod{podA, podB}, model)
		store.UpdateModelProfile(cache.ModelGPUProfileKey(model, deployment), testMatchingGPUProfile(deployment), true)

		srv := NewServerWithOptions(nil, nil, nil, ServerOptions{
			Cache:               store,
			RouterManager:       routing.DefaultRouterManager(),
			DisableRateLimiting: true,
		})

		raw := makeChatBodyOfApproxSize(model, 1024)
		want := util.BuildPromptTextForEngine("req-slo-e2e", raw, "vllm")
		rctx := types.NewRoutingContext(context.Background(), "", "", "", "req-slo-e2e", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		rctx.ReqHeaders = map[string]string{
			contentTypeKey:        "application/json",
			HeaderRoutingStrategy: string(routing.RouterSLOPackLoad),
		}

		resp, _, _, term := srv.HandleRequestBody(context.Background(), rctx, "req-slo-e2e", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: raw}},
		}, utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.Equal(t, want.Plain, rctx.Message, "SLO routing must build prompt eagerly")
		assert.True(t, rctx.HasOutputPredictor(), "SLOQueue must attach an OutputPredictor")

		target := rctx.TargetPod()
		require.NotNil(t, target)
		qr, err := store.GetRouter(rctx)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return qr.(types.QueueRouter).Len() == 0
		}, time.Second, time.Millisecond)

		pendingVal, err := store.GetMetricValueByPod(target.Name, target.Namespace, metrics.RealtimeNormalizedPendings)
		require.NoError(t, err)
		assert.InDelta(t, 1.0/10.0/0.5, pendingVal.GetSimpleValue(), 1e-9, "SLO pending load estimate must remain unchanged")

		store.DoneRequestTrace(rctx, "req-slo-e2e", model, 32, 16, term)
		pendingAfter, err := store.GetMetricValueByPod(target.Name, target.Namespace, metrics.RealtimeNormalizedPendings)
		require.NoError(t, err)
		assert.InDelta(t, 0.0, pendingAfter.GetSimpleValue(), 1e-9)
	})

	t.Run("klog V(4)/V(6) builds and logs prompt eagerly even for prompt-free strategies", func(t *testing.T) {
		fs := flag.NewFlagSet("klog-test", flag.ContinueOnError)
		klog.InitFlags(fs)
		prev := fs.Lookup("v").Value.String()
		require.NoError(t, fs.Set("v", "6"))
		t.Cleanup(func() { _ = fs.Set("v", prev) })
		require.True(t, klog.V(4).Enabled())

		pod := readyTestPod("pod-log", "10.0.0.1", model, deployment)
		store := cache.NewWithPodsForTest([]*v1.Pod{pod}, model)
		srv := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: store, DisableRateLimiting: true})

		raw := makeChatBodyOfApproxSize(model, 1024)
		want := util.BuildPromptTextForEngine("req-v6", raw, "vllm")
		rctx := types.NewRoutingContext(context.Background(), "", "", "", "req-v6", "")
		defer rctx.Delete()
		rctx.ReqPath = PathChatCompletions
		rctx.ReqHeaders = map[string]string{
			contentTypeKey:        "application/json",
			HeaderRoutingStrategy: string(routing.RouterSessionAffinity),
		}

		resp, _, _, term := srv.HandleRequestBody(context.Background(), rctx, "req-v6", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: raw}},
		}, utils.User{})
		require.Nil(t, resp.GetImmediateResponse())
		assert.Equal(t, want.Plain, rctx.Message, "V(4)/V(6) logging must build prompt eagerly")
		assert.Equal(t, want.Key, rctx.PrefixMatchText)
		store.DoneRequestCount(rctx, "req-v6", model, term)
	})

	t.Run("prefix-cache and mixed weighted routing build exact prompt and prefix keys", func(t *testing.T) {
		podA := readyTestPod("pod-a", "10.0.0.1", model, deployment)
		podB := readyTestPod("pod-b", "10.0.0.2", model, deployment)
		store := cache.NewWithPodsForTest([]*v1.Pod{podA, podB}, model)
		srv := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: store, DisableRateLimiting: true})

		raw := makeChatBodyOfApproxSize(model, 2048)
		for _, strategy := range []string{
			string(routing.RouterPrefixCache),
			"session-affinity:1,prefix-cache:1",
			"least-request:1,prefix-cache:1",
		} {
			reqID := "req-mix-" + strategy
			want := util.BuildPromptTextForEngine(reqID, raw, "vllm")
			rctx := types.NewRoutingContext(context.Background(), "", "", "", reqID, "")
			rctx.ReqPath = PathChatCompletions
			rctx.ReqHeaders = map[string]string{
				contentTypeKey:        "application/json",
				HeaderRoutingStrategy: strategy,
			}
			resp, _, _, term := srv.HandleRequestBody(context.Background(), rctx, reqID, &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: raw}},
			}, utils.User{})
			require.Nil(t, resp.GetImmediateResponse())
			assert.Equal(t, want.Plain, rctx.Message)
			assert.Equal(t, want.Key, rctx.PrefixMatchText)
			store.DoneRequestCount(rctx, reqID, model, term)
			rctx.Delete()
		}
	})

	t.Run("automatic profile selection (config-profile: auto) builds prompt early and selects expected profile", func(t *testing.T) {
		profileJSON := `{
			"defaultProfile":"short",
			"profiles":{
				"short":{"routingStrategy":"least-request"},
				"long":{"routingStrategy":"session-affinity","routingConfig":{"promptTokensGte":32}}
			}
		}`
		pod := readyTestPod("pod-auto", "10.0.0.1", model, deployment)
		pod.Annotations = map[string]string{constants.ModelAnnoConfig: profileJSON}
		store := cache.NewWithPodsForTest([]*v1.Pod{pod}, model)
		srv := NewServerWithOptions(nil, nil, nil, ServerOptions{Cache: store, DisableRateLimiting: true})

		// Short body -> "short" profile ("least-request").
		shortRaw := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
		shortCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-auto-short", "")
		defer shortCtx.Delete()
		shortCtx.ReqPath = PathChatCompletions
		shortCtx.ReqConfigProfile = "auto"
		shortCtx.ReqHeaders = map[string]string{contentTypeKey: "application/json"}
		respShort, _, _, termShort := srv.HandleRequestBody(context.Background(), shortCtx, "req-auto-short", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: shortRaw}},
		}, utils.User{})
		require.Nil(t, respShort.GetImmediateResponse())
		assert.Equal(t, "short", shortCtx.ReqConfigProfile)
		assert.Equal(t, routing.RouterLeastRequest, shortCtx.Algorithm)
		assert.NotEmpty(t, shortCtx.Message)
		store.DoneRequestCount(shortCtx, "req-auto-short", model, termShort)

		// Long body (>= 32 prompt tokens) -> "long" profile ("session-affinity").
		longRaw := makeChatBodyOfApproxSize(model, 2048)
		longCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-auto-long", "")
		defer longCtx.Delete()
		longCtx.ReqPath = PathChatCompletions
		longCtx.ReqConfigProfile = "auto"
		longCtx.ReqHeaders = map[string]string{contentTypeKey: "application/json"}
		respLong, _, _, termLong := srv.HandleRequestBody(context.Background(), longCtx, "req-auto-long", &extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: longRaw}},
		}, utils.User{})
		require.Nil(t, respLong.GetImmediateResponse())
		assert.Equal(t, "long", longCtx.ReqConfigProfile)
		assert.Equal(t, routing.RouterSessionAffinity, longCtx.Algorithm)
		assert.NotEmpty(t, longCtx.Message)
		store.DoneRequestCount(longCtx, "req-auto-long", model, termLong)
	})
}

func BenchmarkHandleRequestBody_PromptFree(b *testing.B) {
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	b.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})

	const (
		model      = "bench-model"
		deployment = "bench-dep"
	)

	sizes := []struct {
		name  string
		bytes int
	}{
		{"512B", 512},
		{"1KiB", 1 << 10},
		{"2KiB", 2 << 10},
		{"8KiB", 8 << 10},
		{"32KiB", 32 << 10},
		{"64KiB", 64 << 10},
		{"128KiB", 128 << 10},
		{"4MiB", 4 << 20},
	}

	modes := []struct {
		name           string
		profileCaching bool
		withProfile    bool
	}{
		{"default_no_profile", false, false},
		{"caching_on_with_profile", true, true},
	}

	strategies := []types.RoutingAlgorithm{
		routing.RouterSessionAffinity,
		routing.RouterPowerOfTwo,
	}

	for _, strategy := range strategies {
		for _, mode := range modes {
			podA := readyTestPod("pod-a", "10.0.0.1", model, deployment)
			podB := readyTestPod("pod-b", "10.0.0.2", model, deployment)

			store := cache.NewForTest()
			if mode.profileCaching {
				store = cache.InitWithProfileCache(store)
			}
			store = cache.InitWithPods(store, []*v1.Pod{podA, podB}, model)
			if mode.withProfile {
				store.UpdateModelProfile(cache.ModelGPUProfileKey(model, deployment), testMatchingGPUProfile(deployment), true)
			}

			rm := routing.NewRouterManagerWithCache(store)
			rm.Register(routing.RouterPowerOfTwo, func() (types.Router, error) {
				return routing.NewPowerOfTwoRouterWithCache(store), nil
			})
			rm.Init()
			srv := NewServerWithOptions(nil, nil, nil, ServerOptions{
				Cache:               store,
				RouterManager:       rm,
				DisableRateLimiting: true,
			})
			b.Cleanup(srv.Shutdown)

			for _, sz := range sizes {
				body := makeChatBodyOfApproxSize(model, sz.bytes)
				req := &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_RequestBody{
						RequestBody: &extProcPb.HttpBody{Body: body},
					},
				}
				b.Run(fmt.Sprintf("%s/%s/%s", strategy, mode.name, sz.name), func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						rctx := types.NewRoutingContext(context.Background(), "", "", "", "bench-req", "")
						rctx.ReqPath = PathChatCompletions
						rctx.ReqHeaders[contentTypeKey] = "application/json"
						rctx.ReqHeaders[HeaderRoutingStrategy] = string(strategy)
						if strategy == routing.RouterSessionAffinity {
							rctx.ReqHeaders[constants.HeaderSessionKey] = "bench-sess"
						}
						_, _, _, term := srv.HandleRequestBody(context.Background(), rctx, "bench-req", req, utils.User{})
						store.DoneRequestTrace(rctx, "bench-req", model, 32, 16, term)
						rctx.Delete()
					}
				})
			}
		}
	}
}
