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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	routing "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/encode"
	pdrouter "github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd/router"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/configprofiles"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/ratelimiter"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSelectTargetPod_RedisCommandsPerDecision counts the Redis commands one routing decision
// sends over a large ready set, for each combination of the per-replica inflight cap
// (requestsInflight) and the candidate stage (AIBRIX_ROUTING_CANDIDATE_K). It is the code-path
// check for #3463, which measured the same ordering against one Redis node: the cap's saturation
// filter runs over every ready pod before SelectCandidates, its read fills the per-decision
// running-request snapshot, and the candidate stage is left with nothing to save.
//
// Measured numbers are logged rather than only asserted, so the table in #3463 can be
// reproduced from the test output. The bounds below are the behavior this commit pins: without
// the cap the decision is bounded by K, with the cap and no candidate stage it is bounded by the
// ready set, and with both it is bounded by K because the filter now runs on the candidate set.
//
// The ready set here is 1,000 pods, not the 5,000 used in #3463: a 5,000-pod read can overrun the
// 100 ms bound on one running-request read (pkg/cache/cache_running_requests.go) under the race
// detector, which CI runs, and the test would then measure that timeout rather than the ordering.
// The counts scale with the ready set, so the comparison between the four cases is unaffected.
func TestSelectTargetPod_RedisCommandsPerDecision(t *testing.T) {
	// Pin the process default K=64 so the default rows do not depend on
	// AIBRIX_ROUTING_CANDIDATE_K in the caller's environment.
	restoreDefaults := types.DefaultRoutingOverrides()
	pinned := *restoreDefaults
	pinned.Candidate.K = 64
	types.SetDefaultRoutingOverrides(&pinned)
	t.Cleanup(func() { types.SetDefaultRoutingOverrides(restoreDefaults) })

	const n = 1000
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())

	pods := make([]*v1.Pod, n)
	for i := range pods {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%05d", i), Namespace: "ns"},
			Status: v1.PodStatus{
				PodIP:      fmt.Sprintf("10.%d.%d.%d", i/(256*256), (i/256)%256, i%256),
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	store := cache.InitWithPods(cache.New(client, nil, nil), pods, "m")
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	s := &Server{cache: store, routerManager: rm}

	route := func(name string, inflight int64, routingConfig string) int {
		t.Helper()
		ctx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "req-"+name, "")
		t.Cleanup(ctx.Delete)
		cp := &types.ResolvedConfigProfile{}
		if routingConfig != "" {
			raw := json.RawMessage(routingConfig)
			cp.RoutingConfig = raw
			cp.Routing = configprofiles.ParseRoutingConfig(raw)
		}
		// requestsInflight is set on the model config profile, not in the routing config JSON,
		// so the test sets the resolved field the same way applyConfigProfile does.
		cp.RequestsInflight = inflight
		ctx.ConfigProfile = cp
		before := mr.CommandCount()
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err)
		require.NotEmpty(t, addr)
		return mr.CommandCount() - before
	}

	// A cap far above the fleet's load, so the filter keeps every pod and only costs reads.
	const limit = 100000

	// The store builds a separate read client and a separate admit client, and the first command
	// on each opens a new connection, which the counter sees as three setup commands. Warm both
	// paths once so the rows below are the steady-state cost of a decision, which is what the
	// table in #3463 quotes, rather than a first-call artifact.
	route("warmup", 0, `{"candidate":{"k":0}}`)
	route("warmup-cap", limit, `{"candidate":{"k":0}}`)

	baseline := route("baseline", 0, `{"candidate":{"k":0}}`)
	defaultOnly := route("default", 0, "")
	sampled := route("candidate", 0, `{"candidate":{"k":16}}`)
	inflight := route("inflight", limit, `{"candidate":{"k":0}}`)
	defaultBoth := route("default-both", limit, "")
	both := route("both", limit, `{"candidate":{"k":16}}`)

	t.Logf("Redis commands for one decision over %d ready pods:", n)
	t.Logf("  k=0 opt-out                %5d", baseline)
	t.Logf("  default (k=64) only        %5d", defaultOnly)
	t.Logf("  candidate k=16 only        %5d", sampled)
	t.Logf("  requestsInflight (k=0)     %5d", inflight)
	t.Logf("  requestsInflight + default %5d", defaultBoth)
	t.Logf("  both (k=16)                %5d", both)

	assert.GreaterOrEqual(t, baseline, n, "with k=0 opt-out every ready pod is read")
	assert.Less(t, baseline, 2*n, "one read of the ready set, not two")
	assert.LessOrEqual(t, defaultOnly, 64+24, "the default candidate stage (K=64) bounds the read")
	assert.LessOrEqual(t, sampled, 40, "the candidate stage alone bounds the read")
	assert.GreaterOrEqual(t, inflight, n,
		"with k=0 opt-out the inflight filter reads every ready pod")
	// The upper bound is what catches a filter that reads Redis itself instead of through the
	// per-decision snapshot: that doubles the read, so the count would land near 2n.
	assert.Less(t, inflight, 2*n, "the filter shares the snapshot instead of reading twice")
	assert.LessOrEqual(t, defaultBoth, 64+24,
		"with requestsInflight and default K=64 the filter runs on the candidate set")
	// The reason #3463 exists, now fixed: the cap's filter used to read the full ready set
	// first, which filled the snapshot the candidate stage would have read, so the two
	// settings did not compose. It runs on the candidate set now, so this is bounded by K
	// (22 commands) instead of the ready set (5,006).
	assert.LessOrEqual(t, both, 40,
		"with requestsInflight the filter runs on the candidate set, so the candidate stage "+
			"still bounds the read")
}

// inflightProfile returns the resolved config profile a capped request carries: the per-replica
// cap, plus the candidate stage when k is positive. requestsInflight has no environment-variable
// form and lives on the model profile, so the tests set the resolved fields directly, the same
// way applyConfigProfile does.
func inflightProfile(inflight int64, k int) *types.ResolvedConfigProfile {
	cp := &types.ResolvedConfigProfile{RequestsInflight: inflight}
	if k > 0 {
		raw := json.RawMessage(fmt.Sprintf(`{"candidate":{"k":%d}}`, k))
		cp.RoutingConfig = raw
		cp.Routing = configprofiles.ParseRoutingConfig(raw)
	}
	return cp
}

// TestSelectTargetPod_AllCandidatesSaturated pins the rejection rule for this change: the cap is
// checked on the candidate set, and when every candidate is at the cap the request gets the
// existing 429 rather than a fallback read of the full ready set.
//
// The read size is the assertion that matters. Before this change the filter ran over all ready
// pods, so a saturated fleet issued one read of every pod per decision. Here the filter must see
// only the K candidates, and the router must never run.
func TestSelectTargetPod_AllCandidatesSaturated(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
		podWithReplicaInflight("d", 1),
	}
	saturated := map[string]int64{"ns/a": 1, "ns/b": 1, "ns/c": 1, "ns/d": 1}

	var readSizes []int
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.MatchedBy(func(read []*v1.Pod) bool {
		readSizes = append(readSizes, len(read))
		return true
	})).Return(saturated, nil)

	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(*types.RoutingContext, types.PodList) (string, error) {
			t.Error("the router must not run when every candidate is at the cap")
			return "", errors.New("unexpected route call")
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r1", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 2)

	before := inflightRejectionCount(t, "m", util.InflightScopeCandidates)
	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.True(t, errors.Is(err, errReplicaInflightExceeded),
		"every candidate is at the cap, so the request is rejected with the existing overload error")
	assert.Equal(t, before+1, inflightRejectionCount(t, "m", util.InflightScopeCandidates),
		"the rejection is counted against the candidate set")
	require.Len(t, readSizes, 1, "the decision reads the running counts once")
	assert.LessOrEqual(t, readSizes[0], 2,
		"the filter reads the candidate set, not the ready set: got %d pods of %d", readSizes[0], len(pods))
}

// TestSelectTargetPod_PartialSaturationKeepsAdmissiblePods covers the ordinary case: one pod is at
// the cap, the rest are not, and only the pods with room reach the router.
func TestSelectTargetPod_PartialSaturationKeepsAdmissiblePods(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 0, "ns/c": 0}, nil)

	var routed int
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(ctx *types.RoutingContext, list types.PodList) (string, error) {
			routed = list.Len()
			ctx.SetTargetPod(list.All()[0])
			return ctx.TargetAddress(), nil
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r2", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 0)

	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	assert.Equal(t, 2, routed, "the pod at the cap is dropped before the router sees the set")
	assert.NotEqual(t, "a", routeCtx.TargetPod().Name, "the saturated pod is not chosen")
}

// TestSelectTargetPod_PDSaturatedRejectsBeforeEngineValidation is the regression test for the
// ordering this change had to preserve in the exclusive branch. PD validates that every pod
// speaks the same engine, and that validation used to run before the cap filter. With the filter
// first, a request that is about to be rejected for saturation is not failed on a pod it never
// uses, so the error is the overload error and not an engine mismatch.
func TestSelectTargetPod_PDSaturatedRejectsBeforeEngineValidation(t *testing.T) {
	podA := podWithReplicaInflight("a", 1)
	podB := podWithReplicaInflight("b", 1)
	podB.Labels = map[string]string{constants.ModelLabelEngine: "sglang"}
	pods := []*v1.Pod{podA, podB}

	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 1}, nil)

	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterPD, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(*types.RoutingContext, types.PodList) (string, error) {
			t.Error("the router must not run when every replica is at the cap")
			return "", errors.New("unexpected route call")
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m", "hello", "r3", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 0)

	before := inflightRejectionCount(t, "m", util.InflightScopeFleet)
	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.True(t, errors.Is(err, errReplicaInflightExceeded),
		"the cap is checked before engine validation, so mixed engines do not mask the 429: %v", err)
	assert.Equal(t, before+1, inflightRejectionCount(t, "m", util.InflightScopeFleet),
		"an exclusive strategy checks the cap on the ready set, so the rejection is fleet scoped")
	assert.NotContains(t, err.Error(), "inconsistent LLM engines")
}

// TestSelectTargetPod_CandidateReadErrorFailsOpen pins the failure mode of the bounded read: a
// Redis error must not turn into a rejection. The filter keeps the candidate set it was given and
// routing continues, which is what the full-fleet filter already did.
func TestSelectTargetPod_CandidateReadErrorFailsOpen(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(nil, errors.New("redis: connection refused"))

	var routed int
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(ctx *types.RoutingContext, list types.PodList) (string, error) {
			routed = list.Len()
			ctx.SetTargetPod(list.All()[0])
			return ctx.TargetAddress(), nil
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r4", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 2)

	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err, "a failed running-request read fails open, it does not reject the request")
	assert.Equal(t, 2, routed, "the candidate set reaches the router unchanged")
}

// TestSelectTargetPod_PartialSaturationOnCandidateSet covers the narrowing path rather than the
// plain filter: with K=2 the stage keeps one ranked pod and one random pod. The pod at the cap is
// also the best estimated pod, so it takes the ranked slot and must be dropped by the filter,
// leaving exactly one admissible pod for the router.
func TestSelectTargetPod_PartialSaturationOnCandidateSet(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
		podWithReplicaInflight("d", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 0, "ns/c": 0, "ns/d": 0}, nil)

	var routed []string
	estimates := estimateRouter{scores: map[string]float64{"a": 100, "b": 1, "c": 0, "d": 0},
		route: func(ctx *types.RoutingContext, list types.PodList) (string, error) {
			for _, pod := range list.All() {
				routed = append(routed, pod.Name)
			}
			ctx.SetTargetPod(list.All()[0])
			return ctx.TargetAddress(), nil
		}}
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return estimates, nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r5", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 2)

	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	require.Len(t, routed, 1, "the ranked slot was the pod at the cap, so one pod is left")
	assert.NotEqual(t, "a", routed[0], "a saturated pod never reaches the router")
	assert.NotEqual(t, "a", routeCtx.TargetPod().Name)
}

// TestSelectTargetPod_StaleApproxCountsDoNotReject covers the false-429 path the pre-exclusion
// must not create. The candidate stage's in-memory counts are a hint, not the decision: when they
// say every candidate is at the cap but the Redis counts still show room, the request must route,
// because the filter is the source of truth. This pins the soft fallback across the stage
// boundary.
func TestSelectTargetPod_StaleApproxCountsDoNotReject(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
		podWithReplicaInflight("d", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequestsApprox", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 1, "ns/c": 1, "ns/d": 1})
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 0, "ns/b": 0, "ns/c": 0, "ns/d": 0}, nil)

	var routed []string
	estimates := estimateRouter{scores: map[string]float64{"a": 100, "b": 1, "c": 0, "d": 0},
		route: func(ctx *types.RoutingContext, list types.PodList) (string, error) {
			for _, pod := range list.All() {
				routed = append(routed, pod.Name)
				if pod.Name == "a" {
					ctx.SetTargetPod(pod)
				}
			}
			return ctx.TargetAddress(), nil
		}}
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return estimates, nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r6", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 2)

	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err, "stale in-memory counts must not turn room in Redis into a 429")
	require.Contains(t, routed, "a", "the best estimate survives the filter")
	assert.Equal(t, "a", routeCtx.TargetPod().Name, "the best estimate still routes")
	mockCache.AssertCalled(t, "GetPodsRunningRequestsApprox", mock.Anything)
}

// TestSelectTargetPod_GateRunsAfterFilter pins the order the gate depends on. The saturated pod
// also carries the highest count, so a gate placed before the filter would see a spread of 1 over
// the ready set, record a load-imbalance event, and trim the set. After the filter it sees two
// idle pods, which is not imbalanced, and the counter stays put. The profile lowers
// imbalanceFactor so a spread of 1 counts as imbalanced for the three-pod comparison.
func TestSelectTargetPod_GateRunsAfterFilter(t *testing.T) {
	const model = "gate-order-test"
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 0, "ns/c": 0}, nil)

	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(ctx *types.RoutingContext, list types.PodList) (string, error) {
			ctx.SetTargetPod(list.All()[0])
			return ctx.TargetAddress(), nil
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, model, "hello", "r6", "")
	t.Cleanup(routeCtx.Delete)
	profile := inflightProfile(1, 0)
	raw := json.RawMessage(`{"loadBalance":{"imbalanceFactor":0.5,"imbalanceMinGap":1}}`)
	profile.RoutingConfig = raw
	profile.Routing = configprofiles.ParseRoutingConfig(raw)
	routeCtx.ConfigProfile = profile

	before := loadImbalanceCount(t, model)
	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	assert.Equal(t, before, loadImbalanceCount(t, model),
		"the gate compares only the pods that can still admit, so the saturated pod cannot trigger it")
}

// inflightRejectionCount reads aibrix_routing_inflight_rejections_total for one model and scope
// out of the default registry, and reports 0 when it has never been recorded.
func inflightRejectionCount(t *testing.T, model, scope string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "aibrix_routing_inflight_rejections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["model"] == model && labels["scope"] == scope {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// loadImbalanceCount reads aibrix_load_imbalance_total for one model out of the default
// registry, and reports 0 when the metric has never been recorded.
func loadImbalanceCount(t *testing.T, model string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "aibrix_load_imbalance_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "model" && label.GetValue() == model {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// estimateRouter routes to the first pod it is handed and reports a fixed estimate per pod name,
// so the candidate stage's ranked slot is deterministic.
type estimateRouter struct {
	scores map[string]float64
	route  func(ctx *types.RoutingContext, pods types.PodList) (string, error)
}

func (r estimateRouter) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	return r.route(ctx, pods)
}

func (r estimateRouter) ScoreAll(_ *types.RoutingContext, pods types.PodList) ([]float64, []bool, error) {
	scores := make([]float64, pods.Len())
	scored := make([]bool, pods.Len())
	for i, pod := range pods.All() {
		scores[i] = r.scores[pod.Name]
		scored[i] = true
	}
	return scores, scored, nil
}

func (r estimateRouter) CandidateScores(ctx *types.RoutingContext, pods types.PodList) ([]float64, []bool, error) {
	return r.ScoreAll(ctx, pods)
}

func (r estimateRouter) Polarity() types.Polarity { return types.PolarityMost }

// The single-candidate fast path would skip Route for a one-pod set, and this test needs the
// router to see the filtered set.
func (r estimateRouter) BypassSingleCandidate() bool { return false }

// TestSelectTargetPod_RejectionSpanAttributes pins the two attributes the rejection writes. They
// are the per-request detail behind the scope counter: with a trace in hand, the cap and the
// number of pods the filter considered say whether the sampled set or the fleet was exhausted.
func TestSelectTargetPod_RejectionSpanAttributes(t *testing.T) {
	pods := []*v1.Pod{
		podWithReplicaInflight("a", 1),
		podWithReplicaInflight("b", 1),
		podWithReplicaInflight("c", 1),
		podWithReplicaInflight("d", 1),
	}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).
		Return(map[string]int64{"ns/a": 1, "ns/b": 1, "ns/c": 1, "ns/d": 1}, nil)

	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterLeastRequest, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(*types.RoutingContext, types.PodList) (string, error) {
			return "", errors.New("unexpected route call")
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(recorder),
	)
	_, span := provider.Tracer("test").Start(context.Background(), "rejection")

	routeCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "hello", "r7", "")
	t.Cleanup(routeCtx.Delete)
	routeCtx.ConfigProfile = inflightProfile(1, 2)
	routeCtx.Span = span

	_, err := s.selectTargetPod(context.Background(), routeCtx, &utils.PodArray{Pods: pods}, "")
	require.True(t, errors.Is(err, errReplicaInflightExceeded))
	span.End()

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	attrs := make(map[string]int64, len(ended[0].Attributes()))
	for _, kv := range ended[0].Attributes() {
		if kv.Value.Type() == attribute.INT64 {
			attrs[string(kv.Key)] = kv.Value.AsInt64()
		}
	}
	assert.Equal(t, int64(1), attrs["inflight_cap"])
	assert.Equal(t, int64(2), attrs["inflight_considered_pods"],
		"the attribute records the candidate set the filter read, not the ready set")
}

func makePDInflightTestPod(name, roleset, role, host, port string, extraLabels map[string]string) *v1.Pod {
	labels := map[string]string{
		pdrouter.LLMEngineIdentifier: pdrouter.VLLMEngine,
		pd.RoleSetLabel:              roleset,
		pd.RoleLabel:                 role,
		constants.ModelLabelPort:     port,
	}
	for k, v := range extraLabels {
		labels[k] = v
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "ns",
			Labels:    labels,
		},
		Status: v1.PodStatus{
			PodIP:      host,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func newPDInflightPrefillServer(t *testing.T) (host, port string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Hostname(), u.Port()
}

// TestSelectTargetPod_PDInflightAllDecodeSaturatedReturns429 verifies the core
// #3619 regression end-to-end against miniredis and the real pdRouter:
// once every routable decode pod hits requestsInflight, the next request is
// rejected with errReplicaInflightExceeded (HTTP 429) and records an inflight
// rejection rather than leaking prefill/encode/non-rank-0 workers into pdRouter
// for a spurious 503. It also verifies that Redis aibrix:rrq:* HGETALLs are
// issued only for routable decode pods.
func TestSelectTargetPod_PDInflightAllDecodeSaturatedReturns429(t *testing.T) {
	mr := miniredis.RunT(t)
	reads := &fleetReadCounter{}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())

	host, port := newPDInflightPrefillServer(t)
	prefillPod := makePDInflightTestPod("prefill-0", "rs-a", pd.RolePrefill, host, port, nil)
	decodePod := makePDInflightTestPod("decode-0", "rs-a", pd.RoleDecode, host, port, map[string]string{
		pd.PodGroupIndexLabel: "0",
	})
	decodeWorkerPod := makePDInflightTestPod("decode-0-worker-1", "rs-a", pd.RoleDecode, host, port, map[string]string{
		pd.PodGroupIndexLabel: "1",
	})
	encodePod := makePDInflightTestPod("encode-0", "rs-a", encode.Role, host, port, nil)
	pods := []*v1.Pod{prefillPod, decodePod, decodeWorkerPod, encodePod}

	const model = "pd-inflight-429-model"
	store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
	t.Cleanup(store.Close)
	rm := routing.NewRouterManagerWithCache(store)
	rm.Init()
	s := &Server{cache: store, routerManager: rm}

	newCtx := func(reqID string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello world", reqID, "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"pd-inflight-429-model","messages":[{"role":"user","content":"hello world"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{RequestsInflight: 1}
		return ctx
	}

	// Request 1: decode-0 is admissible; Redis rrq HGETALL must query only decode-0 (1 pod, not 4).
	rrqBefore := reads.rrqHGetAlls.Load()
	ctx1 := newCtx("req-pd-1")
	addr, err := s.selectTargetPod(context.Background(), ctx1, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	require.NotEmpty(t, addr)
	require.Equal(t, decodePod.Name, ctx1.TargetPod().Name)
	assert.EqualValues(t, 1, reads.rrqHGetAlls.Load()-rrqBefore,
		"inflight filter must read aibrix:rrq:* only for the 1 routable decode pod, skipping prefill/encode/rank-1 worker")

	// Simulate HandleRequestBody recording the active request on decode-0.
	store.AddRequestCount(ctx1, ctx1.RequestID, model)

	// Request 2: decode-0 is now at cap (1/1). Prefill, encode, and rank-1 TP worker
	// remain at 0, but must not keep the request from returning HTTP 429.
	beforeRejections := inflightRejectionCount(t, model, util.InflightScopeFleet)
	rrqBefore = reads.rrqHGetAlls.Load()
	ctx2 := newCtx("req-pd-2")
	_, err = s.selectTargetPod(context.Background(), ctx2, &utils.PodArray{Pods: pods}, "")
	require.ErrorIs(t, err, errReplicaInflightExceeded, "all routable decode pods saturated must return errReplicaInflightExceeded, not a downstream PD not-ready error")
	assert.EqualValues(t, 1, reads.rrqHGetAlls.Load()-rrqBefore,
		"saturated PD rejection must still query aibrix:rrq:* only for the 1 routable decode pod")
	assert.Equal(t, beforeRejections+1, inflightRejectionCount(t, model, util.InflightScopeFleet),
		"saturated PD rejection must increment the fleet inflight rejection counter")

	resp := buildTargetSelectionErrorResponse(ctx2, ctx2.RequestID, model, err)
	require.NotNil(t, resp)
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode(),
		"saturated PD request must map to HTTP 429 Too Many Requests, not 503")
}

// TestSelectTargetPod_PDInflightPreservesHelpersAndDropsOrphanDecode verifies
// two boundary invariants of partitionPDInflightTargets:
//  1. When a routable decode pod has capacity, prefill, encode, and non-rank-0 TP
//     workers are reattached and reach the PD router intact.
//  2. An idle orphan decode pod in a roleset without any prefill pod is excluded
//     from inflight target checks so it neither triggers a Redis read nor masks
//     the 429 when all prefill-backed decode pods are saturated.
func TestSelectTargetPod_PDInflightPreservesHelpersAndDropsOrphanDecode(t *testing.T) {
	t.Run("reattaches non-target helpers when decode has capacity", func(t *testing.T) {
		prefill := makePDInflightTestPod("prefill-0", "rs-a", pd.RolePrefill, "10.0.0.1", "8000", nil)
		decode := makePDInflightTestPod("decode-0", "rs-a", pd.RoleDecode, "10.0.0.2", "8000", map[string]string{
			pd.PodGroupIndexLabel: "0",
		})
		worker := makePDInflightTestPod("decode-0-w1", "rs-a", pd.RoleDecode, "10.0.0.3", "8000", map[string]string{
			pd.PodGroupIndexLabel: "1",
		})
		enc := makePDInflightTestPod("encode-0", "rs-a", encode.Role, "10.0.0.4", "8000", nil)
		pods := []*v1.Pod{prefill, decode, worker, enc}

		var queried []*v1.Pod
		mockCache := &MockCache{}
		mockCache.On("GetPodsRunningRequests", mock.Anything).Run(func(args mock.Arguments) {
			queried = append([]*v1.Pod(nil), args.Get(0).([]*v1.Pod)...)
		}).Return(map[string]int64{"ns/decode-0": 0}, nil)

		var routedNames []string
		rm := routing.NewRouterManager()
		rm.RegisterProvider(routing.RouterPD, func(*types.RoutingContext) (types.Router, error) {
			return routeFunc(func(ctx *types.RoutingContext, list types.PodList) (string, error) {
				for _, p := range list.All() {
					routedNames = append(routedNames, p.Name)
				}
				ctx.SetTargetPod(decode)
				return ctx.TargetAddress(), nil
			}), nil
		})
		s := &Server{cache: mockCache, routerManager: rm}

		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m-epd", "hi", "req-epd", "")
		t.Cleanup(ctx.Delete)
		ctx.ConfigProfile = inflightProfile(2, 0)

		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err)
		require.NotEmpty(t, addr)
		require.Len(t, queried, 1)
		assert.Equal(t, "decode-0", queried[0].Name, "only routable decode pod is queried")
		assert.ElementsMatch(t, []string{"prefill-0", "decode-0", "decode-0-w1", "encode-0"}, routedNames,
			"prefill, encode, and TP worker helpers must be reattached before entering PD router")
	})

	t.Run("idle orphan decode pod does not mask 429 on saturated complete roleset", func(t *testing.T) {
		prefillA := makePDInflightTestPod("prefill-a", "rs-a", pd.RolePrefill, "10.0.0.1", "8000", nil)
		decodeA := makePDInflightTestPod("decode-a", "rs-a", pd.RoleDecode, "10.0.0.2", "8000", nil)
		orphanDecodeB := makePDInflightTestPod("decode-b", "rs-b", pd.RoleDecode, "10.0.0.3", "8000", nil)
		pods := []*v1.Pod{prefillA, decodeA, orphanDecodeB}

		var queried []*v1.Pod
		mockCache := &MockCache{}
		mockCache.On("GetPodsRunningRequests", mock.Anything).Run(func(args mock.Arguments) {
			queried = append([]*v1.Pod(nil), args.Get(0).([]*v1.Pod)...)
		}).Return(map[string]int64{"ns/decode-a": 1, "ns/decode-b": 0}, nil)

		rm := routing.NewRouterManager()
		rm.RegisterProvider(routing.RouterPD, func(*types.RoutingContext) (types.Router, error) {
			return routeFunc(func(*types.RoutingContext, types.PodList) (string, error) {
				t.Error("PD router must not run when every prefill-backed decode pod is saturated")
				return "", errors.New("unexpected route call")
			}), nil
		})
		s := &Server{cache: mockCache, routerManager: rm}

		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m-orphan", "hi", "req-orphan", "")
		t.Cleanup(ctx.Delete)
		ctx.ConfigProfile = inflightProfile(1, 0)

		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.ErrorIs(t, err, errReplicaInflightExceeded)
		require.Len(t, queried, 1)
		assert.Equal(t, "decode-a", queried[0].Name, "orphan decode pod without prefill peer must not be queried")
	})
}

// TestSelectTargetPod_PDInflightNotReadyFleetPreservesNotReadyError ensures
// that an unready PD fleet (no decode pods or no prefill pods) does not return
// a false HTTP 429 or issue wasted Redis reads, and instead reaches pdRouter to
// report its genuine not-ready error (HTTP 503).
func TestSelectTargetPod_PDInflightNotReadyFleetPreservesNotReadyError(t *testing.T) {
	host, port := newPDInflightPrefillServer(t)
	cases := []struct {
		name       string
		pods       []*v1.Pod
		wantErrSub string
	}{
		{
			name:       "prefill only (no decode pods)",
			pods:       []*v1.Pod{makePDInflightTestPod("prefill-0", "rs-a", pd.RolePrefill, host, port, nil)},
			wantErrSub: "prefill pods are not ready",
		},
		{
			name:       "decode only (no prefill pods)",
			pods:       []*v1.Pod{makePDInflightTestPod("decode-0", "rs-a", pd.RoleDecode, host, port, nil)},
			wantErrSub: "prefill pods are not ready",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := "m-not-ready-" + tc.name
			mr := miniredis.RunT(t)
			reads := &fleetReadCounter{}
			client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
			t.Cleanup(func() { _ = client.Close() })
			require.NoError(t, client.Ping(context.Background()).Err())

			store := cache.InitWithPods(cache.New(client, nil, nil), tc.pods, model)
			t.Cleanup(store.Close)
			rm := routing.NewRouterManagerWithCache(store)
			rm.Init()
			s := &Server{cache: store, routerManager: rm}

			ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello", "req-not-ready", "user")
			t.Cleanup(ctx.Delete)
			ctx.ReqPath = "/v1/chat/completions"
			ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"stream":true}`)
			ctx.ConfigProfile = inflightProfile(1, 0)

			beforeRejections := inflightRejectionCount(t, model, util.InflightScopeFleet)
			rrqBefore := reads.rrqHGetAlls.Load()

			_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: tc.pods}, "")
			require.Error(t, err)
			assert.False(t, errors.Is(err, errReplicaInflightExceeded), "unready PD fleet must not report 429 overload")
			assert.Contains(t, err.Error(), tc.wantErrSub)
			assert.Nil(t, buildTargetSelectionErrorResponse(ctx, ctx.RequestID, model, err),
				"not-ready error should remain unmapped so HandleRequestBody returns HTTP 503")
			assert.EqualValues(t, 0, reads.rrqHGetAlls.Load()-rrqBefore, "no inflight Redis reads when no admissible PD target exists")
			assert.Equal(t, beforeRejections, inflightRejectionCount(t, model, util.InflightScopeFleet),
				"not-ready PD fleet must not increment inflight rejection metrics")
		})
	}
}

// TestSelectTargetPod_PDInflightCombinedSpillover verifies PromptLengthBucketing
// with combined pods:
//  1. When all decode pods are saturated but a combined pod still has capacity,
//     the combined pod is kept as an inflight target and serves the request.
//  2. When both decode pods and combined pods are saturated, the request returns
//     errReplicaInflightExceeded (HTTP 429).
func TestSelectTargetPod_PDInflightCombinedSpillover(t *testing.T) {
	host, port := newPDInflightPrefillServer(t)

	pdBucketRaw := json.RawMessage(`{"promptLengthBucketing":true,"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096}`)
	pdBucketAnno := `{"defaultProfile":"pd-bucket","profiles":{"pd-bucket":{"routingConfig":{"promptLengthBucketing":true,"promptLenBucketMinLength":0,"promptLenBucketMaxLength":4096}}}}`
	combinedAnno := `{"defaultProfile":"combined-profile","profiles":{"combined-profile":{"routingConfig":{"promptLengthBucketing":true,"combined":true}}}}`

	prefillPod := makePDInflightTestPod("prefill-0", "rs-a", pd.RolePrefill, host, port, nil)
	prefillPod.Annotations = map[string]string{constants.ModelAnnoConfig: pdBucketAnno}
	decodePod := makePDInflightTestPod("decode-0", "rs-a", pd.RoleDecode, host, port, nil)
	decodePod.Annotations = map[string]string{constants.ModelAnnoConfig: pdBucketAnno}
	combinedPod := makePDInflightTestPod("combined-0", "rs-c", "combined", host, port, nil)
	combinedPod.Annotations = map[string]string{constants.ModelAnnoConfig: combinedAnno}
	pods := []*v1.Pod{prefillPod, decodePod, combinedPod}

	newBucketCtx := func(model, reqID string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "hello world", reqID, "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello world"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    pdBucketRaw,
			Routing:          configprofiles.ParseRoutingConfig(pdBucketRaw),
		}
		return ctx
	}

	t.Run("spills over to idle combined pod when decode is saturated", func(t *testing.T) {
		const model = "pd-combined-spillover"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		// Saturate decode-0 via a real prior request count.
		satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "req-seed-dec", "user")
		t.Cleanup(satCtx.Delete)
		satCtx.SetTargetPod(decodePod)
		store.AddRequestCount(satCtx, satCtx.RequestID, model)

		rrqBefore := reads.rrqHGetAlls.Load()
		ctx := newBucketCtx(model, "req-spillover")
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.NoError(t, err, "idle combined pod must stay eligible when decode pod is saturated")
		require.NotEmpty(t, addr)
		require.Equal(t, combinedPod.Name, ctx.TargetPod().Name)
		assert.EqualValues(t, 2, reads.rrqHGetAlls.Load()-rrqBefore,
			"inflight filter must read aibrix:rrq:* for decode-0 and combined-0 only (skipping prefill-0)")
	})

	t.Run("returns 429 when both decode and combined pods are saturated", func(t *testing.T) {
		const model = "pd-combined-both-saturated"
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		for _, target := range []*v1.Pod{decodePod, combinedPod} {
			satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "req-seed-"+target.Name, "user")
			t.Cleanup(satCtx.Delete)
			satCtx.SetTargetPod(target)
			store.AddRequestCount(satCtx, satCtx.RequestID, model)
		}

		ctx := newBucketCtx(model, "req-both-saturated")
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.ErrorIs(t, err, errReplicaInflightExceeded,
			"when both decode and combined pods are saturated, request must fail with 429")
	})
}

// TestSelectTargetPod_PDInflightMultiBucketSuitability verifies that under
// multi-bucket PromptLengthBucketing, inflight checks only consider decode and
// combined pods whose prompt-length range covers the request:
//  1. When the matching short-prompt bucket is saturated, an idle decode pod in
//     another bucket and an idle combined pod restricted to another range must
//     neither trigger Redis reads nor mask HTTP 429.
//  2. When a request falls outside every bucket and no suitable combined pod
//     exists, the inflight filter bypasses Redis (0 reads) so pdRouter returns
//     its genuine bucket-mismatch error (503) rather than a false 429.
func TestSelectTargetPod_PDInflightMultiBucketSuitability(t *testing.T) {
	host, port := newPDInflightPrefillServer(t)

	shortBucketRaw := json.RawMessage(`{"promptLengthBucketing":true,"promptLenBucketMinLength":1,"promptLenBucketMaxLength":100}`)
	shortBucketAnno := `{"defaultProfile":"short","profiles":{"short":{"routingConfig":{"promptLengthBucketing":true,"promptLenBucketMinLength":1,"promptLenBucketMaxLength":100}}}}`
	longBucketAnno := `{"defaultProfile":"long","profiles":{"long":{"routingConfig":{"promptLengthBucketing":true,"promptLenBucketMinLength":101,"promptLenBucketMaxLength":4096}}}}`
	longCombinedAnno := `{"defaultProfile":"long-combined","profiles":{"long-combined":{"routingConfig":{"promptLengthBucketing":true,"combined":true,"promptLenBucketMinLength":101,"promptLenBucketMaxLength":4096}}}}`

	shortPrefill := makePDInflightTestPod("prefill-short", "rs-short", pd.RolePrefill, host, port, nil)
	shortPrefill.Annotations = map[string]string{constants.ModelAnnoConfig: shortBucketAnno}
	shortDecode := makePDInflightTestPod("decode-short", "rs-short", pd.RoleDecode, host, port, nil)
	shortDecode.Annotations = map[string]string{constants.ModelAnnoConfig: shortBucketAnno}

	longPrefill := makePDInflightTestPod("prefill-long", "rs-long", pd.RolePrefill, host, port, nil)
	longPrefill.Annotations = map[string]string{constants.ModelAnnoConfig: longBucketAnno}
	longDecode := makePDInflightTestPod("decode-long", "rs-long", pd.RoleDecode, host, port, nil)
	longDecode.Annotations = map[string]string{constants.ModelAnnoConfig: longBucketAnno}

	longCombined := makePDInflightTestPod("combined-long", "rs-combined", "combined", host, port, nil)
	longCombined.Annotations = map[string]string{constants.ModelAnnoConfig: longCombinedAnno}

	pods := []*v1.Pod{shortPrefill, shortDecode, longPrefill, longDecode, longCombined}

	t.Run("saturated matching bucket returns 429 despite idle other bucket and unsuitable combined pod", func(t *testing.T) {
		const model = "pd-multibucket-429"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		// Saturate only decode-short (1/1); decode-long and combined-long remain idle (0/1).
		satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "req-seed-short", "user")
		t.Cleanup(satCtx.Delete)
		satCtx.SetTargetPod(shortDecode)
		store.AddRequestCount(satCtx, satCtx.RequestID, model)

		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "short prompt", "req-short", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"short prompt"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    shortBucketRaw,
			Routing:          configprofiles.ParseRoutingConfig(shortBucketRaw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.ErrorIs(t, err, errReplicaInflightExceeded,
			"saturated matching bucket must return 429 rather than being masked by idle non-matching bucket or unsuitable combined pod")
		assert.EqualValues(t, 1, reads.rrqHGetAlls.Load()-rrqBefore,
			"inflight filter must query only the 1 matching-bucket decode pod")
	})

	t.Run("unmatched prompt length bypasses inflight filter and preserves bucket mismatch 503", func(t *testing.T) {
		const model = "pd-multibucket-unmatched"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		store := cache.InitWithPods(cache.New(client, nil, nil), pods, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		// Empty message gives prompt length 0, outside [1, 100] and [101, 4096].
		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "", "req-unmatched", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":""}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    shortBucketRaw,
			Routing:          configprofiles.ParseRoutingConfig(shortBucketRaw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: pods}, "")
		require.Error(t, err)
		assert.False(t, errors.Is(err, errReplicaInflightExceeded), "unmatched prompt length must not report 429 overload")
		assert.Contains(t, err.Error(), "no prompt-length bucket matches")
		assert.EqualValues(t, 0, reads.rrqHGetAlls.Load()-rrqBefore,
			"no Redis inflight reads when no pod matches the request's prompt-length bucket")
	})

	t.Run("routes to suitable combined pod while ignoring unsuitable combined and mismatched-prefill roleset", func(t *testing.T) {
		const model = "pd-multibucket-suitable-combined"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		shortCombinedAnno := `{"defaultProfile":"short-combined","profiles":{"short-combined":{"routingConfig":{"promptLengthBucketing":true,"combined":true,"promptLenBucketMinLength":1,"promptLenBucketMaxLength":100}}}}`
		shortCombined := makePDInflightTestPod("combined-short", "rs-combined-short", "combined", host, port, nil)
		shortCombined.Annotations = map[string]string{constants.ModelAnnoConfig: shortCombinedAnno}

		// Mismatched roleset: prefill is long-only [101,4096], decode is short [1,100].
		// Must NOT count as a short-bucket target because its prefill peer cannot serve short prompts.
		mismatchPrefill := makePDInflightTestPod("prefill-mismatch", "rs-mismatch", pd.RolePrefill, host, port, nil)
		mismatchPrefill.Annotations = map[string]string{constants.ModelAnnoConfig: longBucketAnno}
		mismatchDecode := makePDInflightTestPod("decode-mismatch", "rs-mismatch", pd.RoleDecode, host, port, nil)
		mismatchDecode.Annotations = map[string]string{constants.ModelAnnoConfig: shortBucketAnno}

		fleet := append(append([]*v1.Pod{}, pods...), shortCombined, mismatchPrefill, mismatchDecode)
		store := cache.InitWithPods(cache.New(client, nil, nil), fleet, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		// Saturate decode-short (1/1); combined-short remains idle (0/1).
		satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "req-seed-short-2", "user")
		t.Cleanup(satCtx.Delete)
		satCtx.SetTargetPod(shortDecode)
		store.AddRequestCount(satCtx, satCtx.RequestID, model)

		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "short prompt", "req-short-combined", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"short prompt"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    shortBucketRaw,
			Routing:          configprofiles.ParseRoutingConfig(shortBucketRaw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		addr, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: fleet}, "")
		require.NoError(t, err)
		require.NotEmpty(t, addr)
		require.Equal(t, shortCombined.Name, ctx.TargetPod().Name)
		assert.EqualValues(t, 2, reads.rrqHGetAlls.Load()-rrqBefore,
			"inflight filter must query only decode-short and combined-short, skipping decode-long, combined-long, and decode-mismatch")
	})

	t.Run("same roleset with suitable prefill and unsuitable idle decode still returns 429", func(t *testing.T) {
		const model = "pd-multibucket-mixed-roleset-429"
		mr := miniredis.RunT(t)
		reads := &fleetReadCounter{}
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: reads.dial})
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.Ping(context.Background()).Err())

		// Same roleset rs-short holds both a suitable short decode (saturated) and an
		// unsuitable long decode (idle). Because rs-short is in prefillRolesets, only
		// the per-decode suitability check excludes the idle long decode.
		unsuitableDecodeInSameRS := makePDInflightTestPod("decode-short-rs-long-bucket", "rs-short", pd.RoleDecode, host, port, nil)
		unsuitableDecodeInSameRS.Annotations = map[string]string{constants.ModelAnnoConfig: longBucketAnno}
		fleet := []*v1.Pod{shortPrefill, shortDecode, unsuitableDecodeInSameRS}

		store := cache.InitWithPods(cache.New(client, nil, nil), fleet, model)
		t.Cleanup(store.Close)
		rm := routing.NewRouterManagerWithCache(store)
		rm.Init()
		s := &Server{cache: store, routerManager: rm}

		satCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "seed", "req-seed-mixed-rs", "user")
		t.Cleanup(satCtx.Delete)
		satCtx.SetTargetPod(shortDecode)
		store.AddRequestCount(satCtx, satCtx.RequestID, model)

		ctx := types.NewRoutingContext(context.Background(), routing.RouterPD, model, "short prompt", "req-mixed-rs", "user")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/chat/completions"
		ctx.ReqBody = []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"short prompt"}],"stream":true}`)
		ctx.ConfigProfile = &types.ResolvedConfigProfile{
			RequestsInflight: 1,
			RoutingConfig:    shortBucketRaw,
			Routing:          configprofiles.ParseRoutingConfig(shortBucketRaw),
		}

		rrqBefore := reads.rrqHGetAlls.Load()
		_, err := s.selectTargetPod(context.Background(), ctx, &utils.PodArray{Pods: fleet}, "")
		require.ErrorIs(t, err, errReplicaInflightExceeded,
			"idle unsuitable decode pod in the same roleset must not mask 429 when suitable decode is saturated")
		assert.EqualValues(t, 1, reads.rrqHGetAlls.Load()-rrqBefore,
			"inflight filter must query only the 1 suitable decode pod in rs-short")
	})
}

// podWithReplicaInflight returns a pod whose model.aibrix.ai/config annotation sets
// requestsInflight on its default profile.
func podWithReplicaInflight(name string, inflight int64) *v1.Pod {
	return podWithReplicaLimits(name, 0, inflight)
}

// podWithReplicaLimits returns a pod whose model.aibrix.ai/config annotation sets
// requestsPerSecondPerReplica and/or requestsInflight on its default profile. Neither field
// has an env-var form: both are configured directly in the profile.
func podWithReplicaLimits(name string, rps float64, inflight int64) *v1.Pod {
	profile := map[string]any{}
	if rps > 0 {
		profile["requestsPerSecondPerReplica"] = rps
	}
	if inflight > 0 {
		profile["requestsInflight"] = inflight
	}
	var annotations map[string]string
	if len(profile) > 0 {
		cfg, err := json.Marshal(map[string]any{
			"defaultProfile": "default",
			"profiles":       map[string]any{"default": profile},
		})
		if err != nil {
			panic(err)
		}
		annotations = map[string]string{constants.ModelAnnoConfig: string(cfg)}
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Annotations: annotations},
		Status: v1.PodStatus{
			PodIP:      "10.0.0." + name,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
		},
	}
}

func TestApplyConfigProfile_ReplicaInflight(t *testing.T) {
	t.Run("inflight only", func(t *testing.T) {
		routingCtx := &types.RoutingContext{}
		applyConfigProfile(routingCtx, []*v1.Pod{podWithReplicaInflight("a", 4)})
		assert.Equal(t, int64(4), routingCtx.ConfigProfile.RequestsInflight)
		assert.Equal(t, int64(0), routingCtx.ConfigProfile.RequestsPerSecond)
		// Regression: without a forced routing strategy, HandleRequestBody resolves
		// RouterNotSet and never calls selectTargetPod, so the cap set above would
		// never actually be enforced. least-request must be forced here exactly as
		// it is for requestsPerSecondPerReplica.
		assert.Equal(t, string(routing.RouterLeastRequest), routingCtx.ConfigProfile.RoutingStrategy)
	})

	t.Run("inflight below replica rps is kept as configured, not raised", func(t *testing.T) {
		// Regression: requestsInflight and requestsPerSecondPerReplica are independent
		// limits (e.g. "at most 3 concurrent, and also no more than 5 rps"). Raising
		// inflight to make the RPS ceiling reachable would silently delete the
		// concurrency cap the user configured.
		routingCtx := &types.RoutingContext{}
		applyConfigProfile(routingCtx, []*v1.Pod{podWithReplicaLimits("a", 5, 3)})
		assert.Equal(t, int64(3), routingCtx.ConfigProfile.RequestsInflight)
		assert.Equal(t, int64(5), routingCtx.ConfigProfile.RequestsPerSecond)
		assert.Equal(t, string(routing.RouterLeastRequest), routingCtx.ConfigProfile.RoutingStrategy)
	})

	t.Run("inflight at or above replica rps is kept", func(t *testing.T) {
		routingCtx := &types.RoutingContext{}
		applyConfigProfile(routingCtx, []*v1.Pod{podWithReplicaLimits("a", 5, 8)})
		assert.Equal(t, int64(8), routingCtx.ConfigProfile.RequestsInflight)
		assert.Equal(t, int64(5), routingCtx.ConfigProfile.RequestsPerSecond)
	})

	t.Run("fractional replica rps does not affect inflight of 1", func(t *testing.T) {
		routingCtx := &types.RoutingContext{}
		applyConfigProfile(routingCtx, []*v1.Pod{podWithReplicaLimits("a", 0.5, 1)})
		assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsInflight)
		assert.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsPerSecond)
		assert.Equal(t, int64(2), routingCtx.ConfigProfile.RateWindowSeconds)
	})
}

// TestWarnIfReplicaInflightBelowRPS only exercises the non-mutating paths directly; the
// "does not mutate" guarantee itself is covered by TestApplyConfigProfile_ReplicaInflight
// above, which is what would break if a future change reintroduced clamping.
func TestWarnIfReplicaInflightBelowRPS(t *testing.T) {
	rc := &types.RoutingContext{}
	assert.NotPanics(t, func() { warnIfReplicaInflightBelowRPS(rc, 0, 5) })
	assert.NotPanics(t, func() { warnIfReplicaInflightBelowRPS(rc, 3, 0) })
	assert.NotPanics(t, func() { warnIfReplicaInflightBelowRPS(rc, 5, 5) })
	assert.NotPanics(t, func() { warnIfReplicaInflightBelowRPS(rc, 3, 5) })
}

func TestEnforceReplicaInflight_AdmitThenReject(t *testing.T) {
	mockCache := &MockCache{}
	s := &Server{cache: mockCache}
	pod := podWithReplicaInflight("a", 1)

	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()
	routingCtx := types.NewRoutingContext(context.Background(), "", "m", "", "r1", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	routingCtx.SetTargetPod(pod)
	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	assert.True(t, routingCtx.ReplicaInflightAdmitted,
		"a successful admission must be recorded so addPodStats does not double-increment")

	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(false, false, nil).Once()
	routingCtx2 := types.NewRoutingContext(context.Background(), "", "m", "", "r2", "")
	applyConfigProfile(routingCtx2, []*v1.Pod{pod})
	routingCtx2.SetTargetPod(pod)
	resp := s.enforceReplicaInflight(context.Background(), "m", routingCtx2)
	require.NotNil(t, resp)
	imm := resp.GetImmediateResponse()
	require.NotNil(t, imm)
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
	assert.Contains(t, imm.GetBody(), util.ErrorTypeOverloaded)
	assert.Contains(t, imm.GetBody(), ErrorCodeReplicaInflightExceeded)
	assert.False(t, routingCtx2.ReplicaInflightAdmitted)
	mockCache.AssertExpectations(t)
}

func TestEnforceReplicaInflight_NilRedisAdmissionIsNotCounted(t *testing.T) {
	pod := podWithReplicaInflight("a", 4)
	store := cache.NewWithPodsForTest([]*v1.Pod{pod}, "m")
	s := &Server{cache: store}
	routingCtx := types.NewRoutingContext(context.Background(), "", "m", "", "fallback", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	routingCtx.SetTargetPod(pod)
	require.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	require.False(t, routingCtx.ReplicaInflightAdmitted, "a local admission has no confirmed Redis increment")
}

func TestEnforceReplicaInflight_RedisFailureUsesNormalTracking(t *testing.T) {
	mr := miniredis.RunT(t)
	var refuseDials atomic.Bool
	client := redis.NewClient(&redis.Options{
		Addr: mr.Addr(),
		// The admit script runs on its own client and connection pool, so refusing new dials
		// while it runs fails only the admit, before anything is sent.
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if refuseDials.Load() {
				return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(context.Background()).Err())
	pod := podWithReplicaInflight("a", 4)
	store := cache.InitWithPods(cache.New(client, nil, nil), []*v1.Pod{pod}, "m")
	s := &Server{cache: store}
	routingCtx := types.NewRoutingContext(context.Background(), "", "m", "", "fallback", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	routingCtx.SetTargetPod(pod)
	refuseDials.Store(true)
	require.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	refuseDials.Store(false)
	require.False(t, routingCtx.ReplicaInflightAdmitted)

	term := store.AddRequestCount(routingCtx, routingCtx.RequestID, "m")
	key := "aibrix:rrq:" + utils.GeneratePodKey(pod.Namespace, pod.Name)
	var field string
	require.Eventually(t, func() bool {
		fields, err := mr.HKeys(key)
		if err != nil || len(fields) != 1 {
			return false
		}
		field = fields[0]
		return mr.HGet(key, field) == "1"
	}, 5*time.Second, 10*time.Millisecond, "normal tracking must increment after fallback admission")
	store.DoneRequestCount(routingCtx, routingCtx.RequestID, "m", term)
	require.Eventually(t, func() bool {
		return mr.HGet(key, field) == "0"
	}, 5*time.Second, 10*time.Millisecond, "completion must restore the baseline")
}

func TestEnforceReplicaInflight_TwoPodsIndependent(t *testing.T) {
	mockCache := &MockCache{}
	s := &Server{cache: mockCache}
	podA := podWithReplicaInflight("a", 1)
	podB := podWithReplicaInflight("b", 1)
	pods := []*v1.Pod{podA, podB}

	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()
	ctxA := types.NewRoutingContext(context.Background(), "", "m", "", "r1", "")
	applyConfigProfile(ctxA, pods)
	ctxA.SetTargetPod(podA)
	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", ctxA))

	mockCache.On("AdmitPodRunningRequest", "b", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()
	ctxB := types.NewRoutingContext(context.Background(), "", "m", "", "r2", "")
	applyConfigProfile(ctxB, pods)
	ctxB.SetTargetPod(podB)
	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", ctxB))

	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(false, false, nil).Once()
	ctxA2 := types.NewRoutingContext(context.Background(), "", "m", "", "r3", "")
	applyConfigProfile(ctxA2, pods)
	ctxA2.SetTargetPod(podA)
	assert.NotNil(t, s.enforceReplicaInflight(context.Background(), "m", ctxA2))

	mockCache.On("AdmitPodRunningRequest", "b", "ns", int64(1), mock.Anything).Return(false, false, nil).Once()
	ctxB2 := types.NewRoutingContext(context.Background(), "", "m", "", "r4", "")
	applyConfigProfile(ctxB2, pods)
	ctxB2.SetTargetPod(podB)
	assert.NotNil(t, s.enforceReplicaInflight(context.Background(), "m", ctxB2))
	mockCache.AssertExpectations(t)
}

// TestEnforceReplicaInflight_MetricLookupErrorFailsOpen covers the benign race where
// the target pod (just selected from the same cache) can't be resolved for a live
// running-request count -- there is no external dependency to fail closed on, so this
// admits the request.
func TestEnforceReplicaInflight_MetricLookupErrorFailsOpen(t *testing.T) {
	mockCache := &MockCache{}
	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(false, false, assert.AnError)
	s := &Server{cache: mockCache}
	pod := podWithReplicaInflight("a", 1)
	routingCtx := types.NewRoutingContext(context.Background(), "", "m", "", "r1", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	routingCtx.SetTargetPod(pod)

	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	assert.False(t, routingCtx.ReplicaInflightAdmitted,
		"failing open on a lookup error must not be confused with a real, already-counted admission")
}

func TestFilterSaturatedReplicaInflight(t *testing.T) {
	mockCache := &MockCache{}
	podA := podWithReplicaInflight("a", 1)
	podB := podWithReplicaInflight("b", 1)
	mockCache.On("GetPodsRunningRequests", []*v1.Pod{podA, podB}).
		Return(map[string]int64{"ns/a": 1, "ns/b": 0}, nil)
	s := &Server{cache: mockCache}

	kept := s.filterSaturatedReplicaInflight(nil, []*v1.Pod{podA, podB}, 1)
	require.Len(t, kept, 1)
	assert.Equal(t, "b", kept[0].Name)
}

// Test_selectTargetPod_ReplicaInflightSaturated verifies the pre-routing gate wired into
// selectTargetPod: when every ready replica is already at requestsInflight's cap,
// selectTargetPod must fail with errReplicaInflightExceeded before a router is ever
// consulted, rather than routing to (and further overloading) a saturated pod.
// routeFunc is a types.Router backed by a function, for driving routeWithEarlyAdmission.
type routeFunc func(ctx *types.RoutingContext, pods types.PodList) (string, error)

func (f routeFunc) Route(ctx *types.RoutingContext, pods types.PodList) (string, error) {
	return f(ctx, pods)
}

func earlyAdmissionContext(pod *v1.Pod, requestID string) *types.RoutingContext {
	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m", "", requestID, "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	return routingCtx
}

// A router that admits its target and returns it must not be admitted a second time by
// the gateway's post-routing check: the mock allows exactly one admission.
func TestRouteWithEarlyAdmission_AdmitsOnce(t *testing.T) {
	mockCache := &MockCache{}
	s := &Server{cache: mockCache}
	pod := podWithReplicaInflight("a", 1)
	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()

	routingCtx := earlyAdmissionContext(pod, "r1")
	router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
		if err := ctx.AdmitTarget(pod); err != nil {
			return "", err
		}
		ctx.SetTargetPod(pod)
		return ctx.TargetAddress(), nil
	})
	_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{pod}}, 1)
	require.NoError(t, err)
	assert.True(t, routingCtx.ReplicaInflightAdmitted)
	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	mockCache.AssertExpectations(t)
}

// A full target fails Route with ErrTargetReplicaInflightExceeded, which the gateway turns
// into the same 429 as its own check, and nothing is released since nothing was counted.
func TestRouteWithEarlyAdmission_FullTargetIs429(t *testing.T) {
	mockCache := &MockCache{}
	s := &Server{cache: mockCache}
	pod := podWithReplicaInflight("a", 1)
	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(false, false, nil).Once()

	routingCtx := earlyAdmissionContext(pod, "r1")
	routed := false
	router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
		if err := ctx.AdmitTarget(pod); err != nil {
			return "", fmt.Errorf("wrapped: %w", err)
		}
		routed = true
		return "", nil
	})
	_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{pod}}, 1)
	require.True(t, errors.Is(err, types.ErrTargetReplicaInflightExceeded))
	assert.False(t, routed)

	resp := buildTargetSelectionErrorResponse(routingCtx, "r1", "m", err)
	require.NotNil(t, resp)
	imm := resp.GetImmediateResponse()
	require.NotNil(t, imm)
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, imm.GetStatus().GetCode())
	assert.Contains(t, imm.GetBody(), ErrorCodeReplicaInflightExceeded)
	mockCache.AssertNotCalled(t, "ReleasePodRunningRequest", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	mockCache.AssertExpectations(t)
}

// A counted admission whose Route then fails (the prefill leg failed) never reaches
// AddRequestCount, so the gateway has to release it itself.
func TestRouteWithEarlyAdmission_ReleasesWhenRouteFails(t *testing.T) {
	for _, tc := range []struct {
		name        string
		counted     bool
		wantRelease bool
	}{
		{name: "counted", counted: true, wantRelease: true},
		{name: "not counted", counted: false, wantRelease: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCache := &MockCache{}
			s := &Server{cache: mockCache}
			pod := podWithReplicaInflight("a", 1)
			mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, tc.counted, nil).Once()
			if tc.wantRelease {
				mockCache.On("ReleasePodRunningRequest", "a", "ns", mock.Anything, mock.Anything).Return().Once()
			} else {
				// Without an expectation the mock returns before recording the call, and
				// AssertNotCalled below could never fail.
				mockCache.On("ReleasePodRunningRequest", "a", "ns", mock.Anything, mock.Anything).Return().Maybe()
			}

			routingCtx := earlyAdmissionContext(pod, "r1")
			prefillErr := errors.New("prefill request failed")
			router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
				if err := ctx.AdmitTarget(pod); err != nil {
					return "", err
				}
				return "", prefillErr
			})
			_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{pod}}, 1)
			require.ErrorIs(t, err, prefillErr)
			assert.False(t, routingCtx.ReplicaInflightAdmitted)
			if !tc.wantRelease {
				mockCache.AssertNotCalled(t, "ReleasePodRunningRequest", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
			mockCache.AssertExpectations(t)
		})
	}
}

// A router that admits a second target must not leak the first one's slot: only the last
// admitted target keeps one, whether or not the second admission succeeds.
func TestRouteWithEarlyAdmission_ReadmitReleasesPrevious(t *testing.T) {
	for _, tc := range []struct {
		name         string
		secondAdmits bool
	}{
		{name: "second admitted", secondAdmits: true},
		{name: "second full", secondAdmits: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCache := &MockCache{}
			s := &Server{cache: mockCache}
			first, second := podWithReplicaInflight("a", 1), podWithReplicaInflight("b", 1)
			mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()
			mockCache.On("ReleasePodRunningRequest", "a", "ns", mock.Anything, mock.Anything).Return().Once()
			mockCache.On("AdmitPodRunningRequest", "b", "ns", int64(1), mock.Anything).Return(tc.secondAdmits, tc.secondAdmits, nil).Once()

			routingCtx := earlyAdmissionContext(first, "r1")
			router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
				require.NoError(t, ctx.AdmitTarget(first))
				if err := ctx.AdmitTarget(second); err != nil {
					return "", err
				}
				ctx.SetTargetPod(second)
				return ctx.TargetAddress(), nil
			})
			_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{first, second}}, 1)
			if tc.secondAdmits {
				require.NoError(t, err)
				assert.True(t, routingCtx.ReplicaInflightAdmitted, "the second target keeps its slot")
			} else {
				require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
				assert.False(t, routingCtx.ReplicaInflightAdmitted)
			}
			mockCache.AssertNumberOfCalls(t, "ReleasePodRunningRequest", 1)
			mockCache.AssertExpectations(t)
		})
	}
}

// The release must take the +1 the admission put on the shared counter back off.
func TestRouteWithEarlyAdmission_ReleaseRestoresRedisCount(t *testing.T) {
	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	pod := podWithReplicaInflight("a", 1)
	require.NoError(t, redisClient.Ping(context.Background()).Err())
	store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
	s := &Server{cache: store}
	key := "aibrix:rrq:" + utils.GeneratePodKey(pod.Namespace, pod.Name)

	router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
		if err := ctx.AdmitTarget(pod); err != nil {
			return "", err
		}
		fields, err := mr.HKeys(key)
		require.NoError(t, err)
		require.Len(t, fields, 1)
		require.Equal(t, "1", mr.HGet(key, fields[0]), "the admission holds a slot while the prefill runs")
		return "", errors.New("prefill request failed")
	})
	routingCtx := earlyAdmissionContext(pod, "r1")
	_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{pod}}, 1)
	require.Error(t, err)

	fields, err := mr.HKeys(key)
	require.NoError(t, err)
	require.Len(t, fields, 1)
	assert.Equal(t, "0", mr.HGet(key, fields[0]), "the failed request must not keep its slot")

	// The slot is free again: the next request is admitted.
	admitted, _, err := store.AdmitPodRunningRequest("a", "ns", 1, nil)
	require.NoError(t, err)
	assert.True(t, admitted)
}

// TestRouteWithEarlyAdmission_ReleaseUnclaimsAdmissionReservation is the local-counter
// half of TestRouteWithEarlyAdmission_ReleaseRestoresRedisCount: a released early
// admission must also free the slot that admission claimed on the pod's local
// running-requests counter (cache.Store.AdmitPodRunningRequest's reservation), for both
// a confirmed (counted) admission and one that fell back to the local decision. Until
// release guarded only counted admissions, a request whose prefill failed after a
// failed-over admit consumed cap on every route retry and nothing ever undid it --
// request tracking, whose completion decrement releases a tracked request, never runs
// for a routing failure. GetPodRunningRequests observes the count either way: the live
// Redis sum while Redis answers, the local counter fallback once it does not.
func TestRouteWithEarlyAdmission_ReleaseUnclaimsAdmissionReservation(t *testing.T) {
	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	pod := podWithReplicaInflight("a", 1)
	require.NoError(t, redisClient.Ping(context.Background()).Err())
	store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
	s := &Server{cache: store}
	podCount := func() int64 {
		count, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
		require.NoError(t, err)
		return count
	}

	routeFailingPrefill := func(requestID string, wantCounted, wantReserved bool) *types.RoutingContext {
		router := routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
			if err := ctx.AdmitTarget(pod); err != nil {
				return "", err
			}
			require.EqualValues(t, int64(1), podCount(),
				"the admitted request holds its slot while the prefill runs")
			require.Equal(t, wantCounted, ctx.ReplicaInflightAdmitted, "the counted stamp mid-route")
			require.Equal(t, wantReserved, ctx.ReplicaInflightReserved, "the reservation stamp mid-route")
			return "", errors.New("prefill request failed")
		})
		routingCtx := earlyAdmissionContext(pod, requestID)
		_, err := s.routeWithEarlyAdmission(routingCtx, router, &utils.PodArray{Pods: []*v1.Pod{pod}}, 1)
		require.Error(t, err)
		return routingCtx
	}

	// A confirmed admission: the script committed the +1 to the hash as well, both halves
	// of the slot must release.
	routingCtx := routeFailingPrefill("r1", true, true)
	require.False(t, routingCtx.ReplicaInflightReserved,
		"the release must have reset the reservation stamp for the next target")
	require.False(t, routingCtx.ReplicaInflightAdmitted)
	require.EqualValues(t, int64(0), podCount(),
		"the released request must not keep a slot on the pod's live count")

	// A failed-over admission with Redis ALIVE: close only the derived admit client,
	// so the admit script fails (closed client) and falls back locally with counted=false,
	// while the shared client and Redis server remain fully operational.
	store.CloseAdmitRedisClientForTest()
	routingCtx = routeFailingPrefill("r2", false, true)
	require.False(t, routingCtx.ReplicaInflightReserved)
	require.False(t, routingCtx.ReplicaInflightAdmitted)
	require.EqualValues(t, int64(0), podCount(),
		"the released fallback admission must not keep a slot on the pod's local count")
	require.NoError(t, redisClient.Ping(context.Background()).Err(), "Redis must remain alive")
}

// TestReplicaInflight_Lifecycle asserts that for both counted and uncounted admissions,
// as well as the admit-after-track ordering (queue router / SLO path),
// the full admit -> AddRequestCount -> DoneRequestCount lifecycle returns both the
// local counter and the Redis hash to their baseline.
func TestReplicaInflight_Lifecycle(t *testing.T) {
	t.Run("counted_lifecycle", func(t *testing.T) {
		mr := miniredis.RunT(t)
		redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = redisClient.Close() })
		pod := podWithReplicaInflight("a", 2)
		store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
		s := &Server{cache: store}

		ctx := earlyAdmissionContext(pod, "req-counted")
		require.True(t, s.admitReplicaInflight(ctx, pod, 2))
		require.True(t, ctx.ReplicaInflightAdmitted)
		require.True(t, ctx.ReplicaInflightReserved)

		// AddRequestCount: skips Redis increment because ReplicaInflightAdmitted=true
		ctx.SetTargetPod(pod)
		store.AddRequestCount(ctx, ctx.RequestID, "m")
		count, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)

		// DoneRequestCount: decrements both local and Redis
		store.DoneRequestCount(ctx, ctx.RequestID, "m", 0)
		countAfter, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
		require.NoError(t, err)
		require.EqualValues(t, 0, countAfter, "both local and Redis must return to 0")
	})

	t.Run("uncounted_fallback_lifecycle", func(t *testing.T) {
		mr := miniredis.RunT(t)
		redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = redisClient.Close() })
		pod := podWithReplicaInflight("a", 2)
		store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
		s := &Server{cache: store}

		store.CloseAdmitRedisClientForTest()
		ctx := earlyAdmissionContext(pod, "req-uncounted")
		require.True(t, s.admitReplicaInflight(ctx, pod, 2))
		require.False(t, ctx.ReplicaInflightAdmitted)
		require.True(t, ctx.ReplicaInflightReserved)

		// AddRequestCount: increments Redis because ReplicaInflightAdmitted=false,
		// but skips local increment because ReplicaInflightReserved=true
		ctx.SetTargetPod(pod)
		store.AddRequestCount(ctx, ctx.RequestID, "m")
		time.Sleep(50 * time.Millisecond) // wait for async redis incr

		// DoneRequestCount: decrements both local and Redis
		store.DoneRequestCount(ctx, ctx.RequestID, "m", 0)
		time.Sleep(50 * time.Millisecond) // wait for async redis decr

		countAfter, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
		require.NoError(t, err)
		require.EqualValues(t, 0, countAfter, "both local and Redis must return to 0")
	})

	t.Run("admit_after_track_ordering", func(t *testing.T) {
		mr := miniredis.RunT(t)
		redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = redisClient.Close() })
		pod := podWithReplicaInflight("a", 2)
		store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
		s := &Server{cache: store}

		ctx := earlyAdmissionContext(pod, "req-slo")
		ctx.SetTargetPod(pod)

		// 1. Initial track before admission (e.g. queueRouter.Route)
		store.AddRequestCount(ctx, ctx.RequestID, "m")
		time.Sleep(50 * time.Millisecond)

		// 2. Admission runs after track: skips reservation because StatsAdded() is true
		require.True(t, s.admitReplicaInflight(ctx, pod, 2))
		require.False(t, ctx.ReplicaInflightReserved, "must skip reservation when stats already added")

		// 3. Downstream AddRequestCount is a no-op dedup
		store.AddRequestCount(ctx, ctx.RequestID, "m")

		// 4. DoneRequestCount returns counters to baseline
		store.DoneRequestCount(ctx, ctx.RequestID, "m", 0)
		time.Sleep(50 * time.Millisecond)

		countAfter, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
		require.NoError(t, err)
		require.EqualValues(t, 0, countAfter, "both local and Redis must return to baseline 0")
	})
}

// selectTargetPod gives a PD request with a requestsInflight cap the early admission, so the
// router admits its decode pod before the prefill and the post-routing check is skipped.
func Test_selectTargetPod_PDAdmitsTargetInsideRoute(t *testing.T) {
	podA := podWithReplicaInflight("a", 1)
	podB := podWithReplicaInflight("b", 1)
	pods := []*v1.Pod{podA, podB}
	mockCache := &MockCache{}
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0, "ns/b": 0}, nil)
	mockCache.On("AdmitPodRunningRequest", "b", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()

	var admitErr error
	manager := routing.NewRouterManager()
	manager.RegisterProvider(routing.RouterPD, func(*types.RoutingContext) (types.Router, error) {
		return routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
			admitErr = ctx.AdmitTarget(podB)
			ctx.SetTargetPod(podB)
			return ctx.TargetAddress(), nil
		}), nil
	})
	s := &Server{cache: mockCache, routerManager: manager}

	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m", "", "r1", "")
	applyConfigProfile(routingCtx, pods)
	_, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: pods}, "")
	require.NoError(t, err)
	require.NoError(t, admitErr)
	assert.True(t, routingCtx.ReplicaInflightChecked, "the PD router should have admitted its target")
	assert.Nil(t, s.enforceReplicaInflight(context.Background(), "m", routingCtx))
	mockCache.AssertExpectations(t)
}

func Test_selectTargetPod_ReplicaInflightSaturated(t *testing.T) {
	mockCache := &MockCache{}
	pod := podWithReplicaInflight("a", 1)
	mockCache.On("GetPodsRunningRequests", []*v1.Pod{pod}).
		Return(map[string]int64{"ns/a": 1}, nil)
	// The saturation filter now runs after routerManager.Select, so this test needs a manager
	// that resolves least-request the same way production does, rather than the default one,
	// which only knows the strategies some other test happened to register.
	manager := routing.NewRouterManagerWithCache(mockCache)
	manager.Init()
	s := &Server{cache: mockCache, routerManager: manager}

	routingCtx := types.NewRoutingContext(context.Background(), routing.RouterLeastRequest, "m", "", "r1", "")
	applyConfigProfile(routingCtx, []*v1.Pod{pod})
	require.Equal(t, int64(1), routingCtx.ConfigProfile.RequestsInflight)

	_, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: []*v1.Pod{pod}}, "")
	require.True(t, errors.Is(err, errReplicaInflightExceeded))
}

func TestHandleRequestBody_ReplicaInflightAdmitThenReject(t *testing.T) {
	mockCache := &MockCache{}
	registerTestRouter(new(mockRouter))

	pod := podWithReplicaInflight("a", 1)
	podList := &utils.PodArray{Pods: []*v1.Pod{pod}}

	mockCache.On("HasModel", "test-model").Return(true)
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1)).Once()
	// First request: filterSaturatedReplicaInflight's pre-routing check (batched,
	// GetPodsRunningRequests) sees the pod below the limit, and enforceReplicaInflight's
	// post-routing atomic admission (AdmitPodRunningRequest) admits it; the request_start
	// log reads the unrelated local metric slot. Second request: filterSaturatedReplicaInflight
	// now sees the pod at the limit and rejects it before enforceReplicaInflight or
	// request_start is ever reached.
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0}, nil).Once()
	mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(true, true, nil).Once()
	mockCache.On("GetMetricValueByPod", "a", "ns", metrics.RealtimeNumRequestsRunning).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil).Once()
	mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 1}, nil).Once()

	s := &Server{
		cache:            mockCache,
		modelRateLimiter: ratelimiter.NewNoopRateLimiter(),
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
			},
		},
	}

	first := types.NewRoutingContext(context.Background(), "", "", "", "req-1", "u")
	first.ReqPath = PathChatCompletions
	first.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)
	resp, _, _, term := s.HandleRequestBody(context.Background(), first, "req-1", req, utils.User{Name: "u"})
	require.Nil(t, resp.GetImmediateResponse())
	assert.Equal(t, int64(1), term)

	second := types.NewRoutingContext(context.Background(), "", "", "", "req-2", "u")
	second.ReqPath = PathChatCompletions
	second.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)
	resp, _, _, term = s.HandleRequestBody(context.Background(), second, "req-2", req, utils.User{Name: "u"})
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, int64(0), term)
	assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeReplicaInflightExceeded)
	mockCache.AssertExpectations(t)
}

func TestHandleRequestBody_ReplicaInflightNotConsumedOnRoutingFailure(t *testing.T) {
	mockCache := &MockCache{}
	mockRouter := new(mockRouter)
	registerTestRouter(mockRouter)

	pods := []*v1.Pod{podWithReplicaInflight("a", 2), podWithReplicaInflight("b", 2)}
	podList := &utils.PodArray{Pods: pods}
	mockCache.On("HasModel", "test-model").Return(true).Once()
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil).Once()
	// filterSaturatedReplicaInflight (pre-routing) and the load-imbalance gate (both inside
	// selectTargetPod) read running-request counts even though the router itself will fail
	// to pick a target below; neither call count nor per-pod value matters for this test, so
	// GetPodsRunningRequests is left unstubbed and falls back to MockCache's lenient default.
	mockRouter.On("Route", mock.Anything, mock.Anything).Return("", errors.New("route selection failed")).Once()

	s := &Server{
		cache:            mockCache,
		modelRateLimiter: ratelimiter.NewNoopRateLimiter(),
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
			},
		},
	}
	routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-1", "u")
	routingCtx.ReqPath = PathChatCompletions
	routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)

	resp, _, _, term := s.HandleRequestBody(context.Background(), routingCtx, "req-1", req, utils.User{Name: "u"})
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_ServiceUnavailable, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Equal(t, int64(0), term)
	mockCache.AssertNotCalled(t, "AddRequestCount", mock.Anything, mock.Anything, mock.Anything)
	mockRouter.AssertExpectations(t)
}

func TestHandleRequestBody_ReplicaInflightCoexistsWithReplicaRPS(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	registerTestRouter(new(mockRouter))
	mockCache := &MockCache{}
	pod := podWithReplicaLimits("a", 1, 2)
	podList := &utils.PodArray{Pods: []*v1.Pod{pod}}
	mockCache.On("HasModel", "test-model").Return(true)
	mockCache.On("ListPodsByModel", "test-model").Return(podList, nil)
	mockCache.On("AddRequestCount", mock.Anything, mock.Anything, "test-model").Return(int64(1)).Once()
	// Inflight cap is 2 and stays well under it on both requests -- the second request
	// must be rejected by replica RPS (cap 1), not by inflight. GetPodsRunningRequests /
	// AdmitPodRunningRequest are left unstubbed and fall back to MockCache's lenient
	// admit-by-default, which is comfortably under the cap of 2 either way.
	mockCache.On("GetMetricValueByPod", "a", "ns", metrics.RealtimeNumRequestsRunning).
		Return(&metrics.SimpleMetricValue{Value: 0}, nil)

	s := &Server{
		cache:            mockCache,
		modelRateLimiter: ratelimiter.NewRedisAccountRateLimiter("aibrix_model_test", client, time.Second),
	}

	req := &extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestBody{
			RequestBody: &extProcPb.HttpBody{
				Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
			},
		},
	}

	first := types.NewRoutingContext(context.Background(), "", "", "", "req-1", "u")
	first.ReqPath = PathChatCompletions
	first.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)
	resp, _, _, term := s.HandleRequestBody(context.Background(), first, "req-1", req, utils.User{Name: "u"})
	require.Nil(t, resp.GetImmediateResponse(), "first request should pass both RPS and inflight")
	assert.Equal(t, int64(1), term)

	second := types.NewRoutingContext(context.Background(), "", "", "", "req-2", "u")
	second.ReqPath = PathChatCompletions
	second.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)
	resp, _, _, _ = s.HandleRequestBody(context.Background(), second, "req-2", req, utils.User{Name: "u"})
	require.NotNil(t, resp.GetImmediateResponse())
	assert.Equal(t, envoyTypePb.StatusCode_TooManyRequests, resp.GetImmediateResponse().GetStatus().GetCode())
	assert.Contains(t, resp.GetImmediateResponse().GetBody(), ErrorCodeRateLimitExceeded,
		"aggregate replica RPS of 1 should reject the second request even though inflight cap is 2")
}

// TestHandleRequestBody_ReplicaInflight429RoutingHeaders checks that every requestsInflight
// 429 carries the routing response headers the other routing errors carry: request-id always,
// and x-aibrix-config-profile when config-profile: auto picked the profile.
func TestHandleRequestBody_ReplicaInflight429RoutingHeaders(t *testing.T) {
	// auto picks batch for this prompt (promptTokensGte 1); batch's cap is 1, default's is 100.
	const profiles = `"defaultProfile":"default","profiles":{"default":{"requestsInflight":100},` +
		`"batch":{"requestsInflight":1,"routingConfig":{"promptTokensGte":1}}}`
	pod := func(name, config string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns",
				Annotations: map[string]string{constants.ModelAnnoConfig: config}},
			Status: v1.PodStatus{
				PodIP:      "10.0.0." + name,
				Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			},
		}
	}
	newCache := func(pods ...*v1.Pod) *MockCache {
		mockCache := &MockCache{}
		mockCache.On("HasModel", "test-model").Return(true)
		mockCache.On("ListPodsByModel", "test-model").Return(&utils.PodArray{Pods: pods}, nil)
		return mockCache
	}
	// atCap: the pre-routing filter sees the pod at the cap of either profile, so selection
	// fails with errReplicaInflightExceeded.
	atCap := func(config string) func(t *testing.T) (*MockCache, *mockRouter) {
		return func(t *testing.T) (*MockCache, *mockRouter) {
			mockCache := newCache(pod("a", config))
			mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 100}, nil)
			return mockCache, new(mockRouter)
		}
	}
	twoProfiles := "{" + profiles + "}"
	authoritative := `{"authoritativeRoutingPolicy":true,` + profiles + "}"
	// fullAtAdmission: the filter still sees room on the only pod, then admission finds it full.
	fullAtAdmission := func(t *testing.T) (*MockCache, *mockRouter) {
		mockCache := newCache(pod("a", twoProfiles))
		mockCache.On("GetPodsRunningRequests", mock.Anything).Return(map[string]int64{"ns/a": 0}, nil)
		mockCache.On("AdmitPodRunningRequest", "a", "ns", int64(1), mock.Anything).Return(false, false, nil).Once()
		return mockCache, new(mockRouter)
	}

	cases := []struct {
		name          string
		configProfile string
		setup         func(t *testing.T) (*MockCache, *mockRouter)
		// leastRequest routes with a manager that resolves least-request, the strategy
		// requestsInflight forces when the client's routing-strategy header is ignored.
		leastRequest bool
		// postRoute routes with a router that has PostRouteUpdate, the only kind the
		// single-candidate fast path admits itself.
		postRoute   bool
		wantProfile string
	}{
		{
			name:          "auto, every replica already at the cap",
			configProfile: "auto",
			setup:         atCap(twoProfiles),
			wantProfile:   "batch",
		},
		{
			// enforceReplicaInflight, after the single-candidate fast path picked the pod: the
			// filter still sees room, then admission finds the replica full.
			name:          "auto, selected replica fills up before admission",
			configProfile: "auto",
			setup:         fullAtAdmission,
			wantProfile:   "batch",
		},
		{
			// types.ErrTargetReplicaInflightExceeded from a router that admits its target
			// while routing.
			name:          "auto, router's early admission refuses the target",
			configProfile: "auto",
			setup: func(t *testing.T) (*MockCache, *mockRouter) {
				router := new(mockRouter)
				router.On("Route", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					ctx := args.Get(0).(*types.RoutingContext)
					target := args.Get(1).(types.PodList).All()[0]
					require.True(t, errors.Is(ctx.AdmitTarget(target), types.ErrTargetReplicaInflightExceeded))
				}).Return("", types.ErrTargetReplicaInflightExceeded).Once()
				mockCache := newCache(pod("a", twoProfiles), pod("b", twoProfiles))
				mockCache.On("AdmitPodRunningRequest", mock.Anything, "ns", int64(1), mock.Anything).Return(false, false, nil).Once()
				return mockCache, router
			},
			wantProfile: "batch",
		},
		{
			// types.ErrTargetReplicaInflightExceeded from the single-candidate fast path,
			// which admits the pod before it runs the router's PostRouteUpdate.
			name:          "auto, single-candidate fast path refuses the pod before PostRouteUpdate",
			configProfile: "auto",
			setup:         fullAtAdmission,
			postRoute:     true,
			wantProfile:   "batch",
		},
		{
			name:          "explicit profile gets no profile header",
			configProfile: "batch",
			setup:         atCap(twoProfiles),
		},
		{
			name:          "authoritativeRoutingPolicy ignores auto and gets no profile header",
			configProfile: "auto",
			setup:         atCap(authoritative),
			leastRequest:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockCache, router := tc.setup(t)
			registerTestRouter(router)
			s := &Server{cache: mockCache, modelRateLimiter: ratelimiter.NewNoopRateLimiter()}
			if tc.leastRequest {
				s.routerManager = routing.NewRouterManagerWithCache(mockCache)
				s.routerManager.Init()
			}
			routingCtx := types.NewRoutingContext(context.Background(), "", "", "", "req-1", "u")
			routingCtx.ReqPath = PathChatCompletions
			routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(TestRouterAlgorithm)
			var updater *postRouteFunc
			if tc.postRoute {
				updater = &postRouteFunc{routeFunc: func(*types.RoutingContext, types.PodList) (string, error) {
					t.Fatal("the single-candidate fast path must not call Route")
					return "", nil
				}}
				s.routerManager = prefixCacheManager(updater)
				routingCtx.ReqHeaders[HeaderRoutingStrategy] = string(routing.RouterPrefixCache)
			}
			routingCtx.ReqConfigProfile = tc.configProfile
			req := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{
						Body: []byte(`{"model":"test-model","messages":[{"role":"user","content":"test"}]}`),
					},
				},
			}

			resp, _, _, _ := s.HandleRequestBody(context.Background(), routingCtx, "req-1", req, utils.User{Name: "u"})
			refused := resp.GetImmediateResponse()
			require.NotNil(t, refused)
			require.Equal(t, envoyTypePb.StatusCode_TooManyRequests, refused.GetStatus().GetCode())
			require.Contains(t, refused.GetBody(), ErrorCodeReplicaInflightExceeded)
			mockCache.AssertExpectations(t)
			router.AssertExpectations(t)
			if updater != nil {
				assert.Empty(t, updater.updated, "a refused request must not reach PostRouteUpdate")
				assert.True(t, routingCtx.ReplicaInflightChecked, "the fast path, not enforceReplicaInflight, must refuse the pod")
			}

			headers := map[string]string{}
			for _, h := range refused.GetHeaders().GetSetHeaders() {
				key := h.GetHeader().GetKey()
				require.NotContains(t, headers, key, "duplicate header %s", key)
				headers[key] = string(h.GetHeader().GetRawValue())
			}
			assert.Equal(t, "req-1", headers[HeaderRequestID])
			assert.Equal(t, "true", headers[HeaderErrorReplicaInflightExceeded])
			if tc.wantProfile == "" {
				assert.NotContains(t, headers, HeaderAIBrixConfigProfile)
			} else {
				assert.Equal(t, tc.wantProfile, headers[HeaderAIBrixConfigProfile])
			}
		})
	}
}

// TestSelectTargetPod_SingleCandidateEmptyAddressReleasesAdmission verifies that in the single-candidate
// fast path, when a pod is admitted but its target address evaluates to empty (e.g. ModelClaim pod with
// port 0), the admission is released and both counters and routing context flags return to baseline.
func TestSelectTargetPod_SingleCandidateEmptyAddressReleasesAdmission(t *testing.T) {
	for _, tc := range []struct {
		name         string
		simulateDown bool
	}{
		{name: "counted", simulateDown: false},
		{name: "reserved_only", simulateDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = redisClient.Close() })

			pod := podWithReplicaInflight("a", 2)
			pod.Annotations[constants.ModelClaimPodAnnotationPrefix+"m"] = `{"model":"m","port":0}`

			store := cache.InitWithPods(cache.New(redisClient, nil, nil), []*v1.Pod{pod}, "m")
			if tc.simulateDown {
				store.CloseAdmitRedisClientForTest()
			}

			router := &postRouteFunc{routeFunc: func(*types.RoutingContext, types.PodList) (string, error) {
				t.Fatal("the single-candidate fast path must not call Route")
				return "", nil
			}}
			manager := routing.NewRouterManager()
			manager.RegisterProvider(routing.RouterPrefixCache, func(*types.RoutingContext) (types.Router, error) {
				return router, nil
			})
			s := &Server{cache: store, routerManager: manager}

			routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPrefixCache, "m", "", "r1", "")
			applyConfigProfile(routingCtx, []*v1.Pod{pod})

			addr, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: []*v1.Pod{pod}}, "")
			require.NoError(t, err)
			assert.Equal(t, "", addr, "target address should be empty")

			assert.False(t, routingCtx.ReplicaInflightAdmitted, "ReplicaInflightAdmitted should be reset")
			assert.False(t, routingCtx.ReplicaInflightReserved, "ReplicaInflightReserved should be reset")
			assert.EqualValues(t, 0, routingCtx.ReplicaInflightReservedGen, "ReplicaInflightReservedGen should be reset to 0")

			count, err := store.GetPodRunningRequests(pod.Name, pod.Namespace)
			require.NoError(t, err)
			assert.EqualValues(t, 0, count, "local counter should return to 0")

			key := "aibrix:rrq:" + utils.GeneratePodKey(pod.Namespace, pod.Name)
			if mr.Exists(key) {
				fields, err := mr.HKeys(key)
				require.NoError(t, err)
				if len(fields) > 0 {
					assert.Equal(t, "0", mr.HGet(key, fields[0]), "redis field should be 0")
				}
			}
		})
	}
}

// TestSelectTargetPod_EarlyAdmissionEmptyAddressReleasesAdmission verifies that in early admission,
// when a target pod is admitted by the router but its target address evaluates to empty
// (e.g. ModelClaim pod with port 0), selectTargetPod unwinds the admission and resets both counters
// and routing context flags.
func TestSelectTargetPod_EarlyAdmissionEmptyAddressReleasesAdmission(t *testing.T) {
	for _, tc := range []struct {
		name         string
		simulateDown bool
	}{
		{name: "counted", simulateDown: false},
		{name: "reserved_only", simulateDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = redisClient.Close() })

			// Two pods so single-candidate bypass is not taken
			podA := podWithReplicaInflight("a", 2)
			podA.Annotations[constants.ModelClaimPodAnnotationPrefix+"m"] = `{"model":"m","port":0}`
			podB := podWithReplicaInflight("b", 2)
			pods := []*v1.Pod{podA, podB}

			store := cache.InitWithPods(cache.New(redisClient, nil, nil), pods, "m")
			if tc.simulateDown {
				store.CloseAdmitRedisClientForTest()
			}

			manager := routing.NewRouterManager()
			manager.RegisterProvider(routing.RouterPD, func(*types.RoutingContext) (types.Router, error) {
				return routeFunc(func(ctx *types.RoutingContext, _ types.PodList) (string, error) {
					if err := ctx.AdmitTarget(podA); err != nil {
						return "", err
					}
					ctx.SetTargetPod(podA)
					return ctx.TargetAddress(), nil
				}), nil
			})
			s := &Server{cache: store, routerManager: manager}

			routingCtx := types.NewRoutingContext(context.Background(), routing.RouterPD, "m", "", "r1", "")
			applyConfigProfile(routingCtx, pods)

			addr, err := s.selectTargetPod(context.Background(), routingCtx, &utils.PodArray{Pods: pods}, "")
			require.NoError(t, err)
			assert.Equal(t, "", addr, "target address should be empty")

			assert.False(t, routingCtx.ReplicaInflightAdmitted, "ReplicaInflightAdmitted should be reset")
			assert.False(t, routingCtx.ReplicaInflightReserved, "ReplicaInflightReserved should be reset")
			assert.EqualValues(t, 0, routingCtx.ReplicaInflightReservedGen, "ReplicaInflightReservedGen should be reset to 0")

			count, err := store.GetPodRunningRequests(podA.Name, podA.Namespace)
			require.NoError(t, err)
			assert.EqualValues(t, 0, count, "local counter should return to 0")

			key := "aibrix:rrq:" + utils.GeneratePodKey(podA.Namespace, podA.Name)
			if mr.Exists(key) {
				fields, err := mr.HKeys(key)
				require.NoError(t, err)
				if len(fields) > 0 {
					assert.Equal(t, "0", mr.HGet(key, fields[0]), "redis field should be 0")
				}
			}
		})
	}
}
