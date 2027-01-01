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

package routingalgorithms

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSessionAffinityRouter(t *testing.T) {
	tests := []struct {
		name                string
		reqHeaders          map[string]string
		readyPods           []*v1.Pod
		expectErr           bool
		expectPossibleAddrs []string // all valid target addresses (IP:port) that may be selected
	}{
		{
			name: "valid session ID matches ready pod",
			reqHeaders: map[string]string{
				constants.HeaderSessionID: base64.StdEncoding.EncodeToString([]byte("10.0.0.2:8000")),
			},
			readyPods: []*v1.Pod{
				newPod("pod1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("pod2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("pod3", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"}),
			},
			expectErr:           false,
			expectPossibleAddrs: []string{"10.0.0.2:8000"},
		},
		{
			name:       "no session ID → fallback to any ready pod",
			reqHeaders: nil,
			readyPods: []*v1.Pod{
				newPod("pod1", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("pod2", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
			},
			expectErr:           false,
			expectPossibleAddrs: []string{"10.0.0.1:8000", "10.0.0.2:8000"},
		},
		{
			name: "invalid base64 session ID → fallback",
			reqHeaders: map[string]string{
				constants.HeaderSessionID: "%%%INVALID_BASE64%%%",
			},
			readyPods: []*v1.Pod{
				newPod("a", "192.168.1.10", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("b", "192.168.1.11", true, map[string]string{"model.aibrix.ai/port": "8000"}),
			},
			expectErr:           false,
			expectPossibleAddrs: []string{"192.168.1.10:8000", "192.168.1.11:8000"},
		},
		{
			name: "session ID points to non-existent address → fallback",
			reqHeaders: map[string]string{
				constants.HeaderSessionID: base64.StdEncoding.EncodeToString([]byte("10.99.99.99:8000")), // non-existent IP
			},
			readyPods: []*v1.Pod{
				newPod("x", "10.1.1.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("y", "10.1.1.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
			},
			expectErr:           false,
			expectPossibleAddrs: []string{"10.1.1.1:8000", "10.1.1.2:8000"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := &sessionAffinityRouter{}

			ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
			ctx.ReqHeaders = tt.reqHeaders

			podList := newMockPodList(tt.readyPods, nil)

			addr, err := router.Route(ctx, podList)

			if tt.expectErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, ctx.RespHeaders, "RespHeaders should not be nil")
			assert.Contains(t, ctx.RespHeaders, constants.HeaderSessionID, "Response must include session ID header")

			// verify the returned address is one of the expected ready pod addresses
			assert.Contains(t, tt.expectPossibleAddrs, addr, "selected address must be one of the ready pods' IP:port")

			// verify that the session ID in the response decodes to the same address
			sessionB64 := ctx.RespHeaders[constants.HeaderSessionID]
			sessionBytes, decodeErr := base64.StdEncoding.DecodeString(sessionB64)
			assert.NoError(t, decodeErr, "session ID must be valid base64")
			actualSessionAddr := string(sessionBytes)

			assert.Equal(t, addr, actualSessionAddr, "session ID must encode the same address as returned by Route()")
		})
	}
}

func TestSessionAffinity_ScoreAll(t *testing.T) {
	podA := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pA", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status:     v1.PodStatus{PodIP: "1.1.1.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}
	podB := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pB", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status:     v1.PodStatus{PodIP: "2.2.2.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}

	podList := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router, _ := NewSessionAffinityRouter()

	// Need to assert router satisfies types.PodScorer interface
	scorer, ok := router.(types.PodScorer)
	assert.True(t, ok)

	// 1. Without session ID
	ctx1 := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	scores, scored, err := scorer.ScoreAll(ctx1, podList)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(scores))
	assert.Equal(t, 2, len(scored))
	for _, s := range scores {
		assert.Equal(t, float64(0), s)
	}

	// 2. With session ID targeting pA
	ctx2 := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	ctx2.ReqHeaders = make(map[string]string)
	ctx2.ReqHeaders[constants.HeaderSessionID] = base64.StdEncoding.EncodeToString([]byte("1.1.1.1:8000"))

	scores, _, err = scorer.ScoreAll(ctx2, podList)
	assert.NoError(t, err)
	assert.Equal(t, float64(1), scores[0]) // pA score should be 1
	assert.Equal(t, float64(0), scores[1]) // pB score should be 0

	// Check polarity
	assert.Equal(t, types.PolarityMost, scorer.Polarity())
}

func TestSessionAffinityPostRouteUpdateFollowsFinalTargetPod(t *testing.T) {
	podA := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pA", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status:     v1.PodStatus{PodIP: "1.1.1.1", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}
	podB := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pB", Labels: map[string]string{"model.aibrix.ai/port": "8000"}},
		Status:     v1.PodStatus{PodIP: "2.2.2.2", Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}
	podList := newMockPodList([]*v1.Pod{podA, podB}, nil)
	router := &sessionAffinityRouter{}
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	ctx.ReqHeaders = map[string]string{
		constants.HeaderSessionID: base64.StdEncoding.EncodeToString([]byte("1.1.1.1:8000")),
	}

	err := router.PostRouteUpdate(ctx, podList, podB)
	assert.NoError(t, err)

	sessionBytes, decodeErr := base64.StdEncoding.DecodeString(ctx.RespHeaders[constants.HeaderSessionID])
	assert.NoError(t, decodeErr)
	assert.Equal(t, "2.2.2.2:8000", string(sessionBytes))
}

func TestSessionAffinityOpaqueKeyIsDeterministic(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podC := newPod("pod-c", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"})
	router := &sessionAffinityRouter{}

	route := func(pods []*v1.Pod) string {
		ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
		ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: "agent-session-42"}
		addr, err := router.Route(ctx, newMockPodList(pods, nil))
		assert.NoError(t, err)
		assert.NotEmpty(t, ctx.RespHeaders[constants.HeaderSessionID])
		assert.NotContains(t, ctx.RespHeaders, constants.HeaderSessionKey)
		return addr
	}

	first := route([]*v1.Pod{podA, podB, podC})
	assert.Equal(t, first, route([]*v1.Pod{podC, podA, podB}))
	assert.Equal(t, first, route([]*v1.Pod{podB, podC, podA}))
}

func TestSessionAffinityCookieTakesPrecedenceOverOpaqueKey(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	router := &sessionAffinityRouter{}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{
		constants.HeaderSessionID:  base64.StdEncoding.EncodeToString([]byte("10.0.0.2:8000")),
		constants.HeaderSessionKey: "agent-session-42",
	}

	addr, err := router.Route(ctx, newMockPodList([]*v1.Pod{podA, podB}, nil))
	assert.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", addr)
}

func TestSessionAffinityOpaqueKeyScoreAll(t *testing.T) {
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	pods := []*v1.Pod{podA, podB}
	router := &sessionAffinityRouter{}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: "agent-session-42"}

	scores, scored, err := router.ScoreAll(ctx, newMockPodList(pods, nil))
	assert.NoError(t, err)
	assert.Equal(t, []bool{true, true}, scored)
	assert.Equal(t, 1, int(scores[0]+scores[1]))

	selected := rendezvousPod(ctx, pods, "agent-session-42")
	if selected == podA {
		assert.Equal(t, []float64{1, 0}, scores)
	} else {
		assert.Equal(t, []float64{0, 1}, scores)
	}
}

func TestSessionAffinityRejectsOversizedOpaqueKey(t *testing.T) {
	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	assert.Nil(t, rendezvousPod(ctx, []*v1.Pod{pod}, string(make([]byte, maxSessionKeyLen+1))))
}

// rendezvousSplit counts how many of keys sessions each pod wins.
func rendezvousSplit(t *testing.T, pods []*v1.Pod, keys int) map[string]int {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	defer ctx.Delete()
	wins := make(map[string]int, len(pods))
	for i := 0; i < keys; i++ {
		pod := rendezvousPod(ctx, pods, fmt.Sprintf("agent-session-%d", i))
		require.NotNil(t, pod)
		wins[pod.Name]++
	}
	return wins
}

// Addresses that differ only in their last character must still share sessions
// evenly. Consecutive ports on one host (a local or standalone setup) used to
// give a 25/12.5/12.5/50 percent split across four pods.
func TestRendezvousPodSpreadsConsecutiveAddresses(t *testing.T) {
	const (
		keys = 20000
		// A uniform hash varies by about 0.3 points over this many keys. The
		// bound is loose on purpose: the old hash was off by 4 to 37 points.
		tolerance = 0.02
	)
	portPod := func(name string, port int) *v1.Pod {
		return newPod(name, "127.0.0.1", true, map[string]string{"model.aibrix.ai/port": fmt.Sprint(port)})
	}
	ipPod := func(name, ip string) *v1.Pod {
		return newPod(name, ip, true, map[string]string{"model.aibrix.ai/port": "8000"})
	}
	// 8001 to 8008 cross a bit boundary in the last character. 8000 to 8007 do
	// not and were already even, so only this range fails without the mixing.
	eightPorts := make([]*v1.Pod, 0, 8)
	for i := 0; i < 8; i++ {
		eightPorts = append(eightPorts, portPod(fmt.Sprintf("pod-%d", i), 8001+i))
	}
	tests := []struct {
		name string
		pods []*v1.Pod
	}{
		{"four consecutive ports on one host", []*v1.Pod{
			portPod("pod-0", 8001), portPod("pod-1", 8002), portPod("pod-2", 8003), portPod("pod-3", 8004),
		}},
		{"eight consecutive ports on one host, 8001 to 8008", eightPorts},
		{"four consecutive pod IPs", []*v1.Pod{
			ipPod("pod-0", "10.244.1.17"), ipPod("pod-1", "10.244.1.18"),
			ipPod("pod-2", "10.244.1.19"), ipPod("pod-3", "10.244.1.20"),
		}},
		{"two consecutive ports on one host", []*v1.Pod{
			portPod("pod-0", 8001), portPod("pod-1", 8002),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wins := rendezvousSplit(t, tt.pods, keys)
			want := 1 / float64(len(tt.pods))
			for _, pod := range tt.pods {
				share := float64(wins[pod.Name]) / keys
				assert.InDelta(t, want, share, tolerance, "%s took %.1f%% of sessions", pod.Name, share*100)
			}
		})
	}
}

// Removing a pod must only move the sessions that were on it.
func TestRendezvousPodRemovalOnlyMovesItsSessions(t *testing.T) {
	pods := make([]*v1.Pod, 0, 4)
	for i := 0; i < 4; i++ {
		pods = append(pods, newPod(fmt.Sprintf("pod-%d", i), "127.0.0.1", true,
			map[string]string{"model.aibrix.ai/port": fmt.Sprint(8001 + i)}))
	}
	removed := pods[1]
	remaining := []*v1.Pod{pods[0], pods[2], pods[3]}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	defer ctx.Delete()
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("agent-session-%d", i)
		before := rendezvousPod(ctx, pods, key)
		after := rendezvousPod(ctx, remaining, key)
		require.NotNil(t, before)
		require.NotNil(t, after)
		if before == removed {
			assert.NotEqual(t, removed, after, "key %s must leave the removed pod", key)
			continue
		}
		assert.Equal(t, before.Name, after.Name, "key %s moved although its pod stayed", key)
	}
}

func newTestSessionAffinityRedis(t testing.TB) (*sessionAffinityRouter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return &sessionAffinityRouter{redisClient: client}, mr
}

func waitSessionKeyInRedis(t *testing.T, mr *miniredis.Miniredis, cacheKey, wantAddr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := mr.Get(sessionAffinityRedisKey(cacheKey))
		return err == nil && got == wantAddr
	}, 2*time.Second, 10*time.Millisecond)
}

func sessionAffinityRoute(t *testing.T, router *sessionAffinityRouter, sessionKey string, pods []*v1.Pod) string {
	t.Helper()
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	addr, err := router.Route(ctx, newMockPodList(pods, nil))
	require.NoError(t, err)
	return addr
}

func TestSessionAffinityRedisPinIsHonoredByAnotherReplica(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	pods := []*v1.Pod{
		newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	const sessionKey = "agent-run-shared"

	addr := sessionAffinityRoute(t, routerA, sessionKey, pods)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model1", sessionKey, false), addr)

	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	assert.Equal(t, addr, sessionAffinityRoute(t, routerB, sessionKey, pods))
	cached, _, ok := routerB.loadCachedAddr(sessionCacheKey("model1", sessionKey, false))
	assert.True(t, ok)
	assert.Equal(t, addr, cached)
}

// A canary request and a production request may carry the same caller-owned session key.
// Their server-side pins must live under separate cache keys, so one cannot overwrite the
// other and route the other request across the canary boundary.
func TestSessionAffinityPinsAreScopedByCanary(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	prodPods := []*v1.Pod{newPod("pod-prod", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})}
	canaryPods := []*v1.Pod{newPod("pod-canary", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})}
	const sessionKey = "shared-session"

	prodCtx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	prodCtx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	prodAddr, err := router.Route(prodCtx, newMockPodList(prodPods, nil))
	require.NoError(t, err)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model1", sessionKey, false), prodAddr)

	canaryCtx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	canaryCtx.Canary = true
	canaryCtx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	canaryAddr, err := router.Route(canaryCtx, newMockPodList(canaryPods, nil))
	require.NoError(t, err)
	require.NotEqual(t, prodAddr, canaryAddr)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model1", sessionKey, true), canaryAddr)

	// The canary pin must not have replaced the production pin: a production request still
	// resolves to its own pod even though the canary pod is not in its candidate list.
	again, err := router.Route(prodCtx, newMockPodList(prodPods, nil))
	require.NoError(t, err)
	assert.Equal(t, prodAddr, again)
	redisProd, err := mr.Get(sessionAffinityRedisKey(sessionCacheKey("model1", sessionKey, false)))
	require.NoError(t, err)
	assert.Equal(t, prodAddr, redisProd)
}

// A request its pod has no room for is rejected by the gateway's requestsInflight cap. It
// must not pin its session to that pod first: the pin would outlive the 429 and keep
// sending the session to the pod that turned it away.
func TestSessionAffinityRouteDoesNotPinARejectedRequest(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	pods := []*v1.Pod{newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})}
	const sessionKey = "agent-run-rejected"
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	ctx.SetTargetAdmitter(func(*v1.Pod) error { return types.ErrTargetReplicaInflightExceeded })

	_, err := router.Route(ctx, newMockPodList(pods, nil))
	require.ErrorIs(t, err, types.ErrTargetReplicaInflightExceeded)
	_, _, ok := router.loadCachedAddr(sessionCacheKey("model1", sessionKey, false))
	assert.False(t, ok, "a rejected request must not pin its session")
	time.Sleep(50 * time.Millisecond)
	assert.False(t, mr.Exists(sessionAffinityRedisKey(sessionCacheKey("model1", sessionKey, false))))
}

func TestSessionAffinityRedisCacheHitSurvivesPodSetChange(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podC := newPod("pod-c", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")

	sessionKey, original, afterScale := sessionKeyWhoseRendezvousMoves(t, ctx, []*v1.Pod{podA, podB}, podC)
	addr := sessionAffinityRoute(t, router, sessionKey, []*v1.Pod{podA, podB})
	assert.Equal(t, original, addr)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model1", sessionKey, false), addr)

	assert.Equal(t, original, sessionAffinityRoute(t, router, sessionKey, []*v1.Pod{podA, podB, podC}),
		"local pin must survive a pod-set change that would move rendezvous to %s", afterScale)
}

// TestSessionAffinityScopesCacheKeyByModel is a regression test for two models sharing one
// Redis instance (or a caller re-using the same x-aibrix-session-key value across models):
// before cache keys were scoped to ctx.Model, both models' pinnings raced to overwrite the
// same Redis entry, so neither model's session ever stabilized.
func TestSessionAffinityScopesCacheKeyByModel(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "shared-session-key"
	modelAPod := newPod("model-a-pod", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	modelBPod := newPod("model-b-pod", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	routeFor := func(model string, pods []*v1.Pod) string {
		ctx := types.NewRoutingContext(context.Background(), "test", model, "", "", "")
		ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
		addr, err := router.Route(ctx, newMockPodList(pods, nil))
		require.NoError(t, err)
		return addr
	}

	addrA := routeFor("model-a", []*v1.Pod{modelAPod})
	assert.Equal(t, "10.0.0.1:8000", addrA)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model-a", sessionKey, false), addrA)

	addrB := routeFor("model-b", []*v1.Pod{modelBPod})
	assert.Equal(t, "10.0.0.2:8000", addrB)
	waitSessionKeyInRedis(t, mr, sessionCacheKey("model-b", sessionKey, false), addrB)

	got, err := mr.Get(sessionAffinityRedisKey(sessionCacheKey("model-a", sessionKey, false)))
	require.NoError(t, err)
	assert.Equal(t, addrA, got, "model-b routing must not overwrite model-a's Redis entry for the same caller session key")

	assert.Equal(t, addrA, routeFor("model-a", []*v1.Pod{modelAPod}), "model-a session must still resolve to its own pinned pod")
}

// TestSessionAffinityLocalCacheHasHardCapacityBound is a regression test for the
// sessionKeyPods size cap: since x-aibrix-session-key is entirely caller-controlled, a client
// cycling through high-cardinality session keys must not be able to grow the local cache (and
// the periodic Redis sync work that scans it) without bound.
func TestSessionAffinityLocalCacheHasHardCapacityBound(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)

	const limit = 5
	original := maxSessionKeyPodsEntries
	maxSessionKeyPodsEntries = limit
	t.Cleanup(func() { maxSessionKeyPodsEntries = original })

	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	for i := 0; i < limit*20; i++ {
		sessionAffinityRoute(t, router, fmt.Sprintf("high-cardinality-%d", i), []*v1.Pod{pod})
	}

	size := 0
	router.sessionKeyPods.Range(func(_, _ any) bool {
		size++
		return true
	})
	assert.LessOrEqual(t, size, limit, "local session-key cache must not grow past the configured limit")
	assert.LessOrEqual(t, atomic.LoadInt64(&router.sessionKeyPodsSize), int64(limit))
}

func TestSessionAffinityNoRedisDoesNotPinLocally(t *testing.T) {
	router := &sessionAffinityRouter{}
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podC := newPod("pod-c", "10.0.0.3", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")

	sessionKey, original, afterScale := sessionKeyWhoseRendezvousMoves(t, ctx, []*v1.Pod{podA, podB}, podC)
	assert.Equal(t, original, sessionAffinityRoute(t, router, sessionKey, []*v1.Pod{podA, podB}))
	_, cached := router.sessionKeyPods.Load(sessionKey)
	assert.False(t, cached, "without Redis the local map must stay empty so replicas keep agreeing via rendezvous")
	assert.Equal(t, afterScale, sessionAffinityRoute(t, router, sessionKey, []*v1.Pod{podA, podB, podC}))
}

func sessionKeyWhoseRendezvousMoves(t *testing.T, ctx *types.RoutingContext, original []*v1.Pod, extra *v1.Pod) (sessionKey, beforeAddr, afterAddr string) {
	t.Helper()
	scaled := append(append([]*v1.Pod{}, original...), extra)
	for i := 0; i < 256; i++ {
		key := fmt.Sprintf("move-%d", i)
		before := rendezvousPod(ctx, original, key)
		after := rendezvousPod(ctx, scaled, key)
		require.NotNil(t, before)
		require.NotNil(t, after)
		beforeAddr = net.JoinHostPort(before.Status.PodIP, "8000")
		afterAddr = net.JoinHostPort(after.Status.PodIP, "8000")
		if beforeAddr != afterAddr {
			return key, beforeAddr, afterAddr
		}
	}
	t.Fatal("could not find a session key whose rendezvous winner moves when a pod is added")
	return "", "", ""
}

func TestSyncSessionKeyPodsFromRedis_SelfHealsUnconfirmedEntry(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "unconfirmed-pin"
	const addr = "10.0.0.1:8000"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{addr: addr, confirmed: false, storedAt: time.Now()})
	_, err := mr.Get(sessionAffinityRedisKey(sessionKey))
	require.Error(t, err, "precondition: redis must not already have this key")

	router.syncSessionKeyPodsFromRedis()

	cached, _, ok := router.loadCachedAddr(sessionKey)
	require.True(t, ok, "unconfirmed entry must survive a redis miss, not be treated as an authoritative deletion")
	assert.Equal(t, addr, cached)
	item, _ := router.sessionKeyPods.Load(sessionKey)
	assert.True(t, item.(sessionKeyCacheItem).confirmed, "sync must retry the write and mark the entry confirmed once it lands")
	got, err := mr.Get(sessionAffinityRedisKey(sessionKey))
	require.NoError(t, err)
	assert.Equal(t, addr, got)
}

func TestSyncSessionKeyPodsFromRedis_EvictsConfirmedMiss(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	const sessionKey = "confirmed-gone"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{addr: "10.0.0.1:8000", confirmed: true, storedAt: time.Now()})

	router.syncSessionKeyPodsFromRedis()

	_, found := router.sessionKeyPods.Load(sessionKey)
	assert.False(t, found, "confirmed local entry must be evicted once Redis no longer has it")
}

func TestSyncSessionKeyPodsFromRedis_RefreshesChangedEntry(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "re-pinned"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{addr: "10.0.0.1:8000", confirmed: true, storedAt: time.Now()})
	require.NoError(t, mr.Set(sessionAffinityRedisKey(sessionKey), "10.0.0.2:8000"))

	router.syncSessionKeyPodsFromRedis()

	cached, _, ok := router.loadCachedAddr(sessionKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.2:8000", cached)
	item, _ := router.sessionKeyPods.Load(sessionKey)
	assert.True(t, item.(sessionKeyCacheItem).confirmed)
}

func TestSyncSessionKeyPodsFromRedis_EvictsIdleEntry(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "idle-pin"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{
		addr:      "10.0.0.1:8000",
		confirmed: true,
		storedAt:  time.Now().Add(-sessionAffinityTTL - time.Second),
	})
	require.NoError(t, mr.Set(sessionAffinityRedisKey(sessionKey), "10.0.0.1:8000"))

	router.syncSessionKeyPodsFromRedis()

	_, found := router.sessionKeyPods.Load(sessionKey)
	assert.False(t, found, "idle local entry must be dropped even if Redis still has it")
}

func TestSyncSessionKeyPodsFromRedis_EvictsIdleUnconfirmedEntry(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	const sessionKey = "idle-unconfirmed"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{
		addr:      "10.0.0.1:8000",
		confirmed: false,
		storedAt:  time.Now().Add(-sessionAffinityTTL - time.Second),
	})

	router.syncSessionKeyPodsFromRedis()

	_, found := router.sessionKeyPods.Load(sessionKey)
	assert.False(t, found, "expired unconfirmed entry must not be retried indefinitely")
}

func TestSyncSessionKeyPodsFromRedis_LeavesLocalCacheUntouchedOnRedisError(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "outage-pin"
	router.sessionKeyPods.Store(sessionKey, sessionKeyCacheItem{addr: "10.0.0.1:8000", confirmed: true, storedAt: time.Now()})
	require.NoError(t, mr.Set(sessionAffinityRedisKey(sessionKey), "10.0.0.1:8000"))
	mr.Close()

	router.syncSessionKeyPodsFromRedis()

	cached, _, ok := router.loadCachedAddr(sessionKey)
	require.True(t, ok, "local entry must survive a whole-batch redis error")
	assert.Equal(t, "10.0.0.1:8000", cached)
}

func TestSessionAffinityOversizedKeyIsNotPinned(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	oversized := string(make([]byte, maxSessionKeyLen+1))

	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: oversized}
	_, err := router.Route(ctx, newMockPodList([]*v1.Pod{pod}, nil))
	require.NoError(t, err)
	_, cached := router.sessionKeyPods.Load(oversized)
	assert.False(t, cached)
	_, redisErr := mr.Get(sessionAffinityRedisKey(oversized))
	assert.Error(t, redisErr)

	ctx2 := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx2.ReqHeaders = map[string]string{constants.HeaderSessionKey: oversized}
	require.NoError(t, router.PostRouteUpdate(ctx2, newMockPodList([]*v1.Pod{pod}, nil), pod))
	_, cached = router.sessionKeyPods.Load(oversized)
	assert.False(t, cached, "PostRouteUpdate (auto-blend commit path) must honor maxSessionKeyLen")
	_, redisErr = mr.Get(sessionAffinityRedisKey(oversized))
	assert.Error(t, redisErr)
}

func TestSessionAffinityPostRouteUpdateNilHeaders(t *testing.T) {
	router := &sessionAffinityRouter{}
	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	ctx.ReqHeaders = nil
	assert.NoError(t, router.PostRouteUpdate(ctx, newMockPodList([]*v1.Pod{pod}, nil), pod))
}

// TestSessionAffinityPostRouteUpdateNoRedisDoesNotPanic guards the repin path added for the
// bypass-Route case: without Redis configured, PostRouteUpdate must stay a no-op for the
// session-key pinning (as it always has) rather than dereferencing a nil redisClient from the
// background repin goroutine.
func TestSessionAffinityPostRouteUpdateNoRedisDoesNotPanic(t *testing.T) {
	router := &sessionAffinityRouter{}
	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "m1", "", "req", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: "no-redis-post-route"}
	assert.NoError(t, router.PostRouteUpdate(ctx, newMockPodList([]*v1.Pod{pod}, nil), pod))
}

func TestSessionAffinityStartNilRedisIsNoop(t *testing.T) {
	router := &sessionAffinityRouter{}
	router.Start(make(chan struct{}), nil)
	assert.Nil(t, router.redisClient)
}

func TestSessionAffinityStartWiresClient(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Password: "s3cret", DB: 2})
	t.Cleanup(func() { _ = client.Close() })
	router := &sessionAffinityRouter{}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	router.Start(stop, client)
	wired := router.redisClient
	require.NotNil(t, wired)
	t.Cleanup(func() { _ = wired.Close() })
	assert.Equal(t, client.Options().Addr, wired.Options().Addr)
	assert.Equal(t, client.Options().Password, wired.Options().Password, "the derived client must keep the shared credentials")
	assert.Equal(t, client.Options().DB, wired.Options().DB, "the derived client must keep the shared database")
	assert.True(t, wired.Options().ContextTimeoutEnabled, "the router's client must honor the context deadline")
	router.Start(stop, &redis.Client{})
	assert.Same(t, wired, router.redisClient, "Start is idempotent")
}

func TestSessionAffinityStartClosesDerivedClientOnStop(t *testing.T) {
	mr := miniredis.RunT(t)
	shared := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = shared.Close() })
	router := &sessionAffinityRouter{}
	stop := make(chan struct{})
	router.Start(stop, shared)
	derived := router.redisClient
	require.NoError(t, derived.Ping(context.Background()).Err())

	close(stop)

	require.Eventually(t, func() bool {
		return errors.Is(derived.Ping(context.Background()).Err(), redis.ErrClosed)
	}, time.Second, 5*time.Millisecond, "the derived client's pool must be released when the router stops")
	assert.NoError(t, shared.Ping(context.Background()).Err(), "the shared client belongs to the gateway and must stay usable")
}

func TestSessionAffinitySentinelSwitchWithReachableOldMaster(t *testing.T) {
	oldMaster, newMaster, sentinel := miniredis.RunT(t), miniredis.RunT(t), miniredis.RunT(t)
	oldMaster.RequireAuth("data-password")
	newMaster.RequireAuth("data-password")
	var address atomic.Value
	address.Store(oldMaster.Addr())
	require.NoError(t, sentinel.Server().Register("SENTINEL", func(c *server.Peer, _ string, args []string) {
		if len(args) != 2 || args[1] != "mymaster" {
			c.WriteError("ERR unknown master")
			return
		}
		switch strings.ToLower(args[0]) {
		case "get-master-addr-by-name":
			host, port, _ := net.SplitHostPort(address.Load().(string))
			c.WriteStrings([]string{host, port})
		case "sentinels":
			c.WriteLen(0)
		default:
			c.WriteError("ERR unsupported Sentinel command")
		}
	}))
	for key, value := range map[string]string{
		"REDIS_SENTINEL_ENABLED": "true", "REDIS_SENTINEL_MASTER_NAME": "mymaster",
		"REDIS_SENTINEL_ADDRESSES": sentinel.Addr(), "REDIS_PASSWORD": "data-password",
		"REDIS_SENTINEL_USERNAME": "", "REDIS_SENTINEL_PASSWORD": "",
	} {
		t.Setenv(key, value)
	}
	clients := utils.GetRedisClients()
	shared := clients.Shared()
	require.NotNil(t, shared)
	t.Cleanup(func() { _ = shared.Close() })
	t.Setenv("REDIS_PASSWORD", "wrong-password")
	t.Setenv("REDIS_SENTINEL_ENABLED", "false")
	router := &sessionAffinityRouter{}
	stop := make(chan struct{})
	router.StartWithRedisClients(stop, clients)
	t.Cleanup(func() {
		close(stop)
		_ = router.redisClient.Close()
	})
	cacheKey := sessionCacheKey("model", "session", false)
	require.NoError(t, oldMaster.Set(sessionAffinityRedisKey(cacheKey), "old-pod"))
	require.NoError(t, newMaster.Set(sessionAffinityRedisKey(cacheKey), "new-pod"))
	ctx := &types.RoutingContext{Model: "model", RequestID: "failover-test"}
	got, ok := router.readSessionKeyFromRedis(ctx, cacheKey)
	require.True(t, ok)
	require.Equal(t, "old-pod", got)
	router.storeSessionKeyLocal(cacheKey, got, true)
	oldHost, oldPort, _ := net.SplitHostPort(oldMaster.Addr())
	newHost, newPort, _ := net.SplitHostPort(newMaster.Addr())
	address.Store(newMaster.Addr())
	require.Eventually(t, func() bool {
		sentinel.Publish("+switch-master", fmt.Sprintf("mymaster %s %s %s %s", oldHost, oldPort, newHost, newPort))
		value, found := router.readSessionKeyFromRedis(ctx, cacheKey)
		return found && value == "new-pod"
	}, 2*time.Second, 10*time.Millisecond)
	router.syncSessionKeyPodsFromRedis()
	cached, found := router.sessionKeyPods.Load(cacheKey)
	require.True(t, found)
	require.Equal(t, "new-pod", cached.(sessionKeyCacheItem).addr)
	require.NoError(t, router.redisClient.Set(context.Background(), "after-switch", "new", 0).Err())
	require.True(t, newMaster.Exists("after-switch"))
	require.False(t, oldMaster.Exists("after-switch"))
}

// BenchmarkSessionAffinityRouterConcurrent hammers one router instance from many goroutines at
// once -- Route and PostRouteUpdate (the two paths that write into sessionKeyPods and Redis),
// running concurrently with the background Redis sync loop that also walks sessionKeyPods --
// while mixing a small pool of "hot" session keys (repeated pins/refreshes, exercising the CAS
// loops in storeSessionKeyLocal and markSessionKeyConfirmed) with unique, ever-growing keys
// (exercising the capacity-bound new-key path added for the sessionKeyPodsSize cap) across a
// few different models (exercising sessionCacheKey's model scoping). It exists to catch data
// races in that concurrent bookkeeping, not to produce a stable throughput number:
//
//	go test ./pkg/plugins/gateway/algorithms/ -run '^$' -bench BenchmarkSessionAffinityRouterConcurrent -race
//
// A clean run (no "WARNING: DATA RACE" output, no fatal errors) is the pass condition.
func BenchmarkSessionAffinityRouterConcurrent(b *testing.B) {
	router, _ := newTestSessionAffinityRedis(b)

	pods := make([]*v1.Pod, 8)
	for i := range pods {
		pods[i] = newPod(fmt.Sprintf("pod-%d", i), fmt.Sprintf("10.0.0.%d", i+1), true, map[string]string{"model.aibrix.ai/port": "8000"})
	}
	podList := newMockPodList(pods, nil)

	stop := make(chan struct{})
	b.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				router.syncSessionKeyPodsFromRedis()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var errCount int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			i++
			var sessionKey string
			if i%3 == 0 {
				sessionKey = fmt.Sprintf("hot-%d", i%16)
			} else {
				sessionKey = fmt.Sprintf("unique-%d-%d", i, time.Now().UnixNano())
			}
			model := fmt.Sprintf("model-%d", i%3)

			ctx := types.NewRoutingContext(context.Background(), "test", model, "", "", "")
			ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
			if _, err := router.Route(ctx, podList); err != nil {
				atomic.AddInt64(&errCount, 1)
			}

			ctx2 := types.NewRoutingContext(context.Background(), "test", model, "", "", "")
			ctx2.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
			if err := router.PostRouteUpdate(ctx2, podList, pods[i%len(pods)]); err != nil {
				atomic.AddInt64(&errCount, 1)
			}
		}
	})

	if n := atomic.LoadInt64(&errCount); n > 0 {
		b.Fatalf("%d unexpected errors from Route/PostRouteUpdate under concurrent load", n)
	}
}

// TestSessionAffinityClaimDoesNotOverwriteExistingPin is a regression test for the
// initial-claim race described in the #2742 review: two replicas that both miss Redis and
// resolve different pods for the same session must not overwrite each other's pin. With a
// plain SET the second replica's claim silently replaced the first one.
func TestSessionAffinityClaimDoesNotOverwriteExistingPin(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	const sessionKey = "claim-race"
	cacheKey := sessionCacheKey("model1", sessionKey, false)

	require.True(t, routerA.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))
	assert.False(t, routerB.persistSessionKeyToRedis(cacheKey, "10.0.0.2:8000", writeClaim, ""),
		"the losing claim must report that Redis was not written")

	got, err := mr.Get(sessionAffinityRedisKey(cacheKey))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got,
		"a second replica must not overwrite a pin that is already claimed")
}

// TestSessionAffinitySyncRetryDoesNotClobberAnotherReplicasPin covers the same race on the
// sync-pass retry path: an unconfirmed local entry whose write never landed must not replace
// a pin that another replica owns by the time the retry runs.
func TestSessionAffinitySyncRetryDoesNotClobberAnotherReplicasPin(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	const sessionKey = "sync-retry-race"
	cacheKey := sessionCacheKey("model1", sessionKey, false)

	require.True(t, routerA.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))
	routerB.storeSessionKeyLocal(cacheKey, "10.0.0.2:8000", false)
	observed, _ := routerB.sessionKeyPods.Load(cacheKey)
	routerB.handleSessionKeyCacheSyncMiss(cacheKey, observed.(sessionKeyCacheItem))

	got, err := mr.Get(sessionAffinityRedisKey(cacheKey))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got,
		"the sync retry must not overwrite a pin that another replica owns")

	cached, confirmed, ok := routerB.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1:8000", cached, "the losing replica must converge on the winner")
	assert.True(t, confirmed)
}

// TestSessionAffinityRouteConvergesLostClaimToWinner covers the request path end to end: a
// replica whose local pin lost the claim race must not turn its unconfirmed entry into an
// unconditional refresh, and it must converge on the winner instead of waiting for the next
// sync pass.
func TestSessionAffinityRouteConvergesLostClaimToWinner(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	const sessionKey = "route-lost-claim"
	cacheKey := sessionCacheKey("model1", sessionKey, false)

	pods := []*v1.Pod{
		newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
	}
	require.True(t, routerA.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))

	// Replica B holds an unconfirmed local pin for pod-b: its own claim never landed.
	routerB.storeSessionKeyLocal(cacheKey, "10.0.0.2:8000", false)
	assert.Equal(t, "10.0.0.2:8000", sessionAffinityRoute(t, routerB, sessionKey, pods),
		"the in-flight request itself still follows this replica's local pick")

	require.Eventually(t, func() bool {
		cached, confirmed, ok := routerB.loadCachedAddr(cacheKey)
		return ok && confirmed && cached == "10.0.0.1:8000"
	}, 2*time.Second, 10*time.Millisecond,
		"the losing replica must adopt the winner after reading it back")

	assert.Equal(t, "10.0.0.1:8000", sessionAffinityRoute(t, routerB, sessionKey, pods),
		"the next request must follow the winning pin")
	got, err := mr.Get(sessionAffinityRedisKey(cacheKey))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got, "the losing claim must never overwrite the winner")
}

// TestSessionAffinityPostRouteUpdateRepinsExistingPin is a regression test for the bug where
// the paths that bypass Route (the single-ready-pod fast path and blended commits) always
// wrote through the non-destructive claim (SET NX): since the session key already existed,
// that write was silently rejected and Redis kept the stale pod even though this request
// already committed to, and returned a token for, the new one. PostRouteUpdate must instead
// observe the existing pinning and repin it to the final target.
func TestSessionAffinityPostRouteUpdateRepinsExistingPin(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	const sessionKey = "post-route-repin"
	cacheKey := sessionCacheKey("model1", sessionKey, false)
	require.True(t, routerA.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))

	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	require.NoError(t, routerB.PostRouteUpdate(ctx, newMockPodList([]*v1.Pod{podB}, nil), podB))

	require.Eventually(t, func() bool {
		cached, confirmed, ok := routerB.loadCachedAddr(cacheKey)
		return ok && confirmed && cached == "10.0.0.2:8000"
	}, 2*time.Second, 10*time.Millisecond,
		"a bypass path must converge its local cache on the pod it just committed to")

	got, err := mr.Get(sessionAffinityRedisKey(cacheKey))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", got, "PostRouteUpdate must repin Redis to the final target pod")
}

// TestSessionAffinityRepinLeavesFresherConcurrentWinnerAlone covers the compare-and-swap gate
// on the repin itself: if Redis already holds a value that is neither the observed old address
// nor the final target -- a concurrent repin by another replica landed in between -- the CAS
// must leave that winner untouched instead of clobbering it with a now-stale decision, and this
// replica's local cache must converge onto the winner.
func TestSessionAffinityRepinLeavesFresherConcurrentWinnerAlone(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "repin-race", false)
	key := sessionAffinityRedisKey(cacheKey)

	require.NoError(t, mr.Set(key, "10.0.0.3:8000"))
	mr.SetTTL(key, 30*time.Minute)

	router.storeSessionKeyLocal(cacheKey, "10.0.0.2:8000", false)
	router.persistSessionKeyToRedis(cacheKey, "10.0.0.2:8000", writeRepin, "10.0.0.1:8000")

	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.3:8000", got, "a repin must not overwrite a fresher concurrent winner")
	assert.Equal(t, 30*time.Minute, mr.TTL(key), "a rejected repin must not touch the winner's TTL")

	cached, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.True(t, confirmed)
	assert.Equal(t, "10.0.0.3:8000", cached, "the local cache must converge on the concurrent winner")
}

// TestSessionAffinityRepinAttachesExpiredKey covers the other repin outcome: if the pinning
// expired (or was evicted) between the observed old address and the write, the key is missing
// rather than holding a different winner, and the repin must still attach the final target
// instead of leaving the session unpinned.
func TestSessionAffinityRepinAttachesExpiredKey(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "repin-expired", false)
	key := sessionAffinityRedisKey(cacheKey)

	router.storeSessionKeyLocal(cacheKey, "10.0.0.2:8000", false)
	router.persistSessionKeyToRedis(cacheKey, "10.0.0.2:8000", writeRepin, "10.0.0.1:8000")

	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", got, "a repin against a missing key must attach the final target")
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key))

	cached, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.True(t, confirmed)
	assert.Equal(t, "10.0.0.2:8000", cached)
}

// TestSessionAffinityRepinSwapsObservedOldAddr covers the main repin outcome shared by
// resolveSessionPod and PostRouteUpdate: while Redis still holds the address the caller
// observed, the repin replaces it with a fresh TTL and confirms the local entry.
func TestSessionAffinityRepinSwapsObservedOldAddr(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "repin-swap", false)
	key := sessionAffinityRedisKey(cacheKey)

	require.NoError(t, mr.Set(key, "10.0.0.1:8000"))
	mr.SetTTL(key, time.Minute)
	router.storeSessionKeyLocal(cacheKey, "10.0.0.2:8000", false)

	assert.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.2:8000", writeRepin, "10.0.0.1:8000"))
	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", got)
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key), "the repinned value gets the full TTL")

	cached, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.True(t, confirmed)
	assert.Equal(t, "10.0.0.2:8000", cached)
}

// TestSessionAffinityResolveRepinDoesNotClobberFresherClaim covers the delayed repin from
// resolveSessionPod: between the Redis read that found a stale pod and the background write,
// another replica claims the key for a different pod. The repin must leave that claim alone
// and converge this replica on it, rather than overwriting it as a plain SET would.
func TestSessionAffinityResolveRepinDoesNotClobberFresherClaim(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const sessionKey = "resolve-repin-race"
	cacheKey := sessionCacheKey("model1", sessionKey, false)
	key := sessionAffinityRedisKey(cacheKey)
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	require.NoError(t, mr.Set(key, "10.0.0.9:8000"))
	pod, _, via, mode, staleAddr := router.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "rendezvous", via)
	require.Equal(t, writeRepin, mode)
	addr := pod.Status.PodIP + ":8000"
	winner := "10.0.0.1:8000"
	if addr == winner {
		winner = "10.0.0.2:8000"
	}
	router.storeSessionKeyLocal(cacheKey, addr, false)

	require.NoError(t, mr.Set(key, winner))
	mr.SetTTL(key, 30*time.Minute)

	assert.False(t, router.persistSessionKeyToRedis(cacheKey, addr, mode, staleAddr))
	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, winner, got, "a delayed repin must not overwrite a fresher claim")
	assert.Equal(t, 30*time.Minute, mr.TTL(key))

	cached, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.True(t, confirmed)
	assert.Equal(t, winner, cached)
}

// TestSessionAffinityPostRouteUpdateSlidesTTL covers the steady state of the post-route
// paths: each commit finds this replica's own pin and goes through the gated write with
// old == new, which must slide the TTL, or an actively used session expires on the idle clock.
func TestSessionAffinityPostRouteUpdateSlidesTTL(t *testing.T) {
	routerA, mr := newTestSessionAffinityRedis(t)
	routerB := &sessionAffinityRouter{redisClient: routerA.redisClient}
	const sessionKey = "post-route-ttl"
	cacheKey := sessionCacheKey("model1", sessionKey, false)

	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	require.True(t, routerA.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))

	// Let the pin age halfway to expiry, then run one request through the post-route path.
	mr.FastForward(sessionAffinityTTL / 2)

	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: sessionKey}
	require.NoError(t, routerB.PostRouteUpdate(ctx, newMockPodList([]*v1.Pod{podA}, nil), podA))

	require.Eventually(t, func() bool {
		return mr.TTL(sessionAffinityRedisKey(cacheKey)) > 3*sessionAffinityTTL/4
	}, 2*time.Second, 10*time.Millisecond,
		"an actively used pin must not age out on the idle clock")
}

// TestSessionAffinityResolveReportsPersistIntent pins the write intent resolveSessionPod reports
// for each case, since Route uses it to pick between the claim write, the gated refresh, and the
// repin compare-and-swap (which also needs the stale address it replaces).
func TestSessionAffinityResolveReportsPersistIntent(t *testing.T) {
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: "write-intent"}
	cacheKey := sessionCacheKey("model1", "write-intent", false)

	podA := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	podB := newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"})

	router, mr := newTestSessionAffinityRedis(t)

	// Nothing pinned anywhere: the rendezvous pick creates a new pinning.
	_, _, via, mode, _ := router.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "rendezvous", via)
	assert.Equal(t, writeClaim, mode)

	// Redis already pins a ready pod: the resolve re-affirms it.
	require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.1:8000"))
	_, _, via, mode, _ = router.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "session-key-redis", via)
	assert.Equal(t, writeRefresh, mode)

	// Redis pins a pod that is gone from this replica's ready view: the rendezvous pick replaces it.
	fresh := &sessionAffinityRouter{redisClient: router.redisClient}
	require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.9:8000"))
	_, _, via, mode, staleAddr := fresh.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "rendezvous", via)
	assert.Equal(t, writeRepin, mode)
	assert.Equal(t, "10.0.0.9:8000", staleAddr, "a repin must carry the pinning it replaces")

	// A local hit whose Redis write is not known to have landed is still a claim: persisting
	// it must not take the refresh or repin path.
	localLoser := &sessionAffinityRouter{redisClient: router.redisClient}
	localLoser.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)
	_, _, via, mode, _ = localLoser.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "session-key-cache", via)
	assert.Equal(t, writeClaim, mode)

	// A confirmed local hit persists as a refresh; the gated Lua script is what keeps
	// that write safe now.
	localWinner := &sessionAffinityRouter{redisClient: router.redisClient}
	localWinner.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", true)
	_, _, via, mode, _ = localWinner.resolveSessionPod(ctx, []*v1.Pod{podA, podB})
	require.Equal(t, "session-key-cache", via)
	assert.Equal(t, writeRefresh, mode)
}

// TestSessionAffinityRefreshDoesNotRevertNewerRepin is a regression test for the second race
// in the #2742 review: a TTL refresh for an old address that lands after another replica has
// repinned the session must not write the old address back. It must also leave a value it
// does not own alone -- neither its value nor its TTL -- and converge this replica on the
// newer pin instead of keeping the stale one.
func TestSessionAffinityRefreshDoesNotRevertNewerRepin(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "refresh-repin-race", false)
	key := sessionAffinityRedisKey(cacheKey)

	// This replica carries the session on pod-a and would slide its pin...
	require.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))
	router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", true)

	// ...but another replica repinned the session to pod-b while the refresh was in flight.
	require.NoError(t, mr.Set(key, "10.0.0.2:8000"))
	mr.SetTTL(key, 30*time.Minute)

	assert.False(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeRefresh, ""),
		"a refresh that no longer matches the stored value must report that Redis was not written")

	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2:8000", got, "a delayed refresh must not revert a newer repin")
	assert.Equal(t, 30*time.Minute, mr.TTL(key),
		"a refresh that lost the race must not extend the newer pin TTL")

	cached, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.True(t, confirmed)
	assert.Equal(t, "10.0.0.2:8000", cached, "the stale replica must adopt the newer pin")
}

// TestSessionAffinityRefreshReattachesLostPin covers the idle-expiry edge of a refresh: when
// the pin expired (or was evicted) while the session stayed active, the refresh re-attaches
// it with a fresh TTL instead of leaving the session unpinned until some later request
// re-claims it. Nothing is overwritten: the attach only happens on a missing key.
func TestSessionAffinityRefreshReattachesLostPin(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "refresh-reattach", false)
	key := sessionAffinityRedisKey(cacheKey)

	require.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))
	mr.FastForward(sessionAffinityTTL + time.Minute)

	assert.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeRefresh, ""),
		"a refresh of an expired pin must re-attach it")
	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got)
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key), "the re-attached pin gets the full TTL")
}

// TestSessionAffinityRefreshExtendsMatchingPin keeps the sliding-expiry contract from
// regressing under the gated refresh: while the stored value still matches, the TTL is
// pushed back out on every refresh.
func TestSessionAffinityRefreshExtendsMatchingPin(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "refresh-extend", false)
	key := sessionAffinityRedisKey(cacheKey)

	require.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))
	mr.FastForward(sessionAffinityTTL / 2)

	assert.True(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeRefresh, ""))
	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got)
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key), "a matching refresh slides the TTL back out")
}

// TestSessionAffinityRefreshScriptReply locks the gated refresh script's reply contract:
// {2} on a re-attach, {1} on an extended match, and {0, stored-value} on a mismatch, so
// the caller can converge on the value that rejected the refresh without a second read.
func TestSessionAffinityRefreshScriptReply(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "refresh-script-reply", false)
	key := sessionAffinityRedisKey(cacheKey)
	run := func() []interface{} {
		reply, err := sessionKeyRefreshScript.Run(context.Background(), router.redisClient,
			[]string{key}, "10.0.0.1:8000", sessionAffinityTTL.Milliseconds()).Slice()
		require.NoError(t, err)
		return reply
	}

	// Missing key: re-attach with the full TTL.
	reply := run()
	require.Len(t, reply, 1)
	assert.EqualValues(t, sessionKeyRefreshReattached, reply[0])
	got, err := mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got)

	// Matching value: extend the TTL.
	mr.FastForward(sessionAffinityTTL / 2)
	reply = run()
	require.Len(t, reply, 1)
	assert.EqualValues(t, sessionKeyRefreshExtended, reply[0])
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key), "an extension slides the TTL back out")

	// Different writer: nothing is written, and its value is carried back.
	require.NoError(t, mr.Set(key, "10.0.0.9:8000"))
	reply = run()
	require.Len(t, reply, 2)
	assert.EqualValues(t, sessionKeyRefreshMismatched, reply[0])
	assert.Equal(t, "10.0.0.9:8000", reply[1])
	got, err = mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.9:8000", got, "a mismatched refresh must write nothing")

	// Repin: the observed old value is replaced by the new address.
	reply, err = sessionKeyRefreshScript.Run(context.Background(), router.redisClient,
		[]string{key}, "10.0.0.1:8000", sessionAffinityTTL.Milliseconds(), "10.0.0.9:8000").Slice()
	require.NoError(t, err)
	require.Len(t, reply, 1)
	assert.EqualValues(t, sessionKeyRepinSwapped, reply[0])
	got, err = mr.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8000", got)
}

// slowGetHook delays GET by delay, or until the command's context ends, as a slow Redis would.
type slowGetHook struct{ delay time.Duration }

func (h slowGetHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h slowGetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" {
			// A Timer, not time.After: when ctx ends first, the timer is stopped instead of
			// lingering for the rest of h.delay.
			timer := time.NewTimer(h.delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		return next(ctx, cmd)
	}
}

func (h slowGetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// pinnedAwayFromRendezvous pins a session in Redis to the pod rendezvous hashing would not pick, so
// the route's answer shows which source resolved it: the pin's address, or the rendezvous fallback.
func pinnedAwayFromRendezvous(t *testing.T, mr *miniredis.Miniredis, sessionKey string) (pods []*v1.Pod, pinnedAddr, rendezvousAddr string) {
	t.Helper()
	labels := map[string]string{"model.aibrix.ai/port": "8000"}
	pods = []*v1.Pod{newPod("pod-a", "10.0.0.1", true, labels), newPod("pod-b", "10.0.0.2", true, labels)}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	picked := rendezvousPod(ctx, pods, sessionKey)
	require.NotNil(t, picked)
	rendezvousAddr = picked.Status.PodIP + ":8000"
	pinnedAddr = "10.0.0.1:8000"
	if rendezvousAddr == pinnedAddr {
		pinnedAddr = "10.0.0.2:8000"
	}
	require.NoError(t, mr.Set(sessionAffinityRedisKey(sessionCacheKey("model1", sessionKey, false)), pinnedAddr))
	return pods, pinnedAddr, rendezvousAddr
}

// A miss on this read silently reroutes a session another replica already pinned, so its bound is
// wider than the 100ms the running-requests read uses on the same hot path: a Redis that answers in
// 200ms must still have its pin honored.
func TestSessionAffinityRedisReadToleratesLatencyBeyondTheHotPathBound(t *testing.T) {
	const delay = 200 * time.Millisecond
	require.Less(t, delay, sessionKeyRedisReadTimeout)
	router, mr := newTestSessionAffinityRedis(t)
	pods, pinnedAddr, rendezvousAddr := pinnedAwayFromRendezvous(t, mr, "agent-run-slow-redis")
	require.NotEqual(t, pinnedAddr, rendezvousAddr)
	router.redisClient.AddHook(slowGetHook{delay: delay})

	assert.Equal(t, pinnedAddr, sessionAffinityRoute(t, router, "agent-run-slow-redis", pods),
		"a pin that Redis returns within sessionKeyRedisReadTimeout must be honored")
}

// The bound still holds: a Redis slower than sessionKeyRedisReadTimeout degrades to rendezvousPod
// instead of stalling the request for as long as Redis takes.
func TestSessionAffinityRedisReadGivesUpAtItsTimeout(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	pods, pinnedAddr, rendezvousAddr := pinnedAwayFromRendezvous(t, mr, "agent-run-stalled-redis")
	require.NotEqual(t, pinnedAddr, rendezvousAddr)
	router.redisClient.AddHook(slowGetHook{delay: 10 * time.Second})

	start := time.Now()
	got := sessionAffinityRoute(t, router, "agent-run-stalled-redis", pods)
	elapsed := time.Since(start)

	assert.Equal(t, rendezvousAddr, got, "an unanswered read must fall back to rendezvous")
	assert.Less(t, elapsed, sessionKeyRedisReadTimeout+time.Second, "the request must not wait on Redis past its timeout")
}

// A Redis that accepts the connection but never answers must not hold a
// request past sessionKeyRedisReadTimeout. The shared client leaves
// ContextTimeoutEnabled off, so only the client Start derives bounds the
// socket read by the context deadline.
func TestSessionKeyReadBudgetOnSilentTCPConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stop := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		close(stop)
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				<-stop
				_ = c.Close()
			}(conn)
		}
	}()

	shared := redis.NewClient(&redis.Options{Addr: ln.Addr().String()})
	t.Cleanup(func() { _ = shared.Close() })
	router := &sessionAffinityRouter{}
	router.Start(stop, shared)
	t.Cleanup(func() { _ = router.redisClient.Close() })

	labels := map[string]string{"model.aibrix.ai/port": "8000"}
	pods := []*v1.Pod{
		newPod("pod-a", "10.0.0.1", true, labels),
		newPod("pod-b", "10.0.0.2", true, labels),
	}
	start := time.Now()
	sessionAffinityRoute(t, router, "silent-redis", pods)
	assert.Less(t, time.Since(start), sessionKeyRedisReadTimeout+time.Second,
		"the request must degrade to rendezvousPod once the read budget is spent")
}

// failCommandHook fails every command named in fail (lower-case Redis command names) with err,
// as a Redis that drops or rejects those commands would.
type failCommandHook struct {
	fail map[string]bool
	err  error
}

func (h failCommandHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h failCommandHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.fail[cmd.Name()] {
			cmd.SetErr(h.err)
			return h.err
		}
		return next(ctx, cmd)
	}
}

func (h failCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// scriptReplyHook replaces the reply of the refresh script (EVAL or EVALSHA) with reply, so
// the caller's handling of replies the real script never emits can be exercised.
type scriptReplyHook struct{ reply interface{} }

func (h scriptReplyHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h scriptReplyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if c, ok := cmd.(*redis.Cmd); ok && (cmd.Name() == "evalsha" || cmd.Name() == "eval") && err == nil {
			c.SetVal(h.reply)
		}
		return err
	}
}

func (h scriptReplyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestSessionKeyRefreshReplyRejectsMalformedReplies(t *testing.T) {
	tests := []struct {
		name        string
		reply       []interface{}
		wantOK      bool
		wantOutcome int64
		wantWinner  string
	}{
		{name: "empty", reply: nil},
		{name: "non-integer outcome", reply: []interface{}{"1"}},
		{name: "mismatch without winner", reply: []interface{}{int64(sessionKeyRefreshMismatched)}},
		{name: "mismatch with non-string winner", reply: []interface{}{int64(sessionKeyRefreshMismatched), int64(5)}},
		{name: "mismatch with empty winner", reply: []interface{}{int64(sessionKeyRefreshMismatched), ""}},
		{name: "extended", reply: []interface{}{int64(sessionKeyRefreshExtended)}, wantOK: true, wantOutcome: sessionKeyRefreshExtended},
		{name: "mismatch with winner", reply: []interface{}{int64(sessionKeyRefreshMismatched), "10.0.0.9:8000"},
			wantOK: true, wantOutcome: sessionKeyRefreshMismatched, wantWinner: "10.0.0.9:8000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outcome, winner, ok := sessionKeyRefreshReply(tt.reply)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantOutcome, outcome)
			assert.Equal(t, tt.wantWinner, winner)
		})
	}
}

// A refresh whose script reply cannot be parsed, or carries an outcome the script never emits,
// must fail closed: the local entry stays unconfirmed instead of being vouched for by Redis.
func TestSessionAffinityRefreshFailsClosedOnUnexpectedReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply interface{}
	}{
		{name: "unknown outcome", reply: []interface{}{int64(7)}},
		{name: "malformed mismatch", reply: []interface{}{int64(sessionKeyRefreshMismatched)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := newTestSessionAffinityRedis(t)
			router.redisClient.AddHook(scriptReplyHook{reply: tc.reply})
			cacheKey := sessionCacheKey("model1", "unexpected-reply", false)
			router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)

			assert.False(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeRefresh, ""))

			addr, confirmed, ok := router.loadCachedAddr(cacheKey)
			require.True(t, ok)
			assert.Equal(t, "10.0.0.1:8000", addr)
			assert.False(t, confirmed, "Redis did not vouch for the pin, so it must stay unconfirmed")
		})
	}
}

// A failed refresh round trip is not a mismatch: the local entry is left as it was.
func TestSessionAffinityRefreshRedisErrorLeavesEntry(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	router.redisClient.AddHook(failCommandHook{fail: map[string]bool{"evalsha": true, "eval": true}, err: errors.New("boom")})
	cacheKey := sessionCacheKey("model1", "refresh-error", false)
	router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)

	assert.False(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeRefresh, ""))

	addr, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1:8000", addr)
	assert.False(t, confirmed)
}

// A lost claim whose read-back finds this replica's own address means an earlier claim from this
// replica landed after all: the entry is confirmed and the pin's TTL slides back out.
func TestSessionAffinityLostClaimToOwnAddressConfirmsAndSlidesTTL(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "lost-claim-own-addr", false)
	key := sessionAffinityRedisKey(cacheKey)
	require.NoError(t, mr.Set(key, "10.0.0.1:8000"))
	mr.SetTTL(key, time.Minute)
	router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)

	assert.False(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""),
		"SET NX must report the claim as lost when the key exists")

	addr, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1:8000", addr)
	assert.True(t, confirmed, "Redis holds this replica's own address, so the entry is confirmed")
	assert.Equal(t, sessionAffinityTTL, mr.TTL(key), "the read-back must slide the TTL back out")
}

// A lost claim leaves the local entry alone when the read-back fails: the sync pass converges it.
func TestSessionAffinityLostClaimReadErrorLeavesEntry(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "lost-claim-read-error", false)
	require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
	router.redisClient.AddHook(failCommandHook{fail: map[string]bool{"get": true}, err: errors.New("boom")})
	router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)

	assert.False(t, router.persistSessionKeyToRedis(cacheKey, "10.0.0.1:8000", writeClaim, ""))

	addr, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1:8000", addr, "a failed read-back must not replace the local pick")
	assert.False(t, confirmed)
}

// A lost claim adopts the winner only while the local entry is still the exact losing pick: a
// confirmed entry, or one for another address, is newer local state and is left alone.
func TestSessionAffinityLostClaimLeavesNewerLocalStateAlone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		localAddr string
		confirmed bool
	}{
		{name: "different address", localAddr: "10.0.0.3:8000"},
		{name: "already confirmed", localAddr: "10.0.0.1:8000", confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, mr := newTestSessionAffinityRedis(t)
			cacheKey := sessionCacheKey("model1", "lost-claim-newer-local", false)
			require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
			router.storeSessionKeyLocal(cacheKey, tc.localAddr, tc.confirmed)

			router.reconcileLostClaim(cacheKey, "10.0.0.1:8000")

			addr, confirmed, ok := router.loadCachedAddr(cacheKey)
			require.True(t, ok)
			assert.Equal(t, tc.localAddr, addr)
			assert.Equal(t, tc.confirmed, confirmed)
		})
	}

	t.Run("no local entry", func(t *testing.T) {
		router, mr := newTestSessionAffinityRedis(t)
		cacheKey := sessionCacheKey("model1", "lost-claim-no-local", false)
		require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))

		router.reconcileLostClaim(cacheKey, "10.0.0.1:8000")

		_, _, ok := router.loadCachedAddr(cacheKey)
		assert.False(t, ok, "a lost claim must not create a local entry")
	})
}

func TestSessionAffinityObserveSessionKeyAddr(t *testing.T) {
	cacheKey := sessionCacheKey("model1", "observe", false)

	t.Run("confirmed local entry wins without a Redis read", func(t *testing.T) {
		router, mr := newTestSessionAffinityRedis(t)
		require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
		router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", true)
		assert.Equal(t, "10.0.0.1:8000", router.observeSessionKeyAddr(cacheKey))
	})
	t.Run("unconfirmed local entry reads Redis", func(t *testing.T) {
		router, mr := newTestSessionAffinityRedis(t)
		require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
		router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)
		assert.Equal(t, "10.0.0.2:8000", router.observeSessionKeyAddr(cacheKey))
	})
	t.Run("Redis miss", func(t *testing.T) {
		router, _ := newTestSessionAffinityRedis(t)
		assert.Empty(t, router.observeSessionKeyAddr(cacheKey))
	})
	t.Run("Redis error", func(t *testing.T) {
		router, mr := newTestSessionAffinityRedis(t)
		require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
		router.redisClient.AddHook(failCommandHook{fail: map[string]bool{"get": true}, err: errors.New("boom")})
		assert.Empty(t, router.observeSessionKeyAddr(cacheKey))
	})
	t.Run("no Redis", func(t *testing.T) {
		router := &sessionAffinityRouter{}
		assert.Empty(t, router.observeSessionKeyAddr(cacheKey))
	})
}

// reconcileStaleRefresh and markSessionKeyConfirmed only act on the exact entry the write was
// for; anything else is newer local state that the write must not touch.
func TestSessionAffinityConvergenceSkipsOtherLocalState(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	cacheKey := sessionCacheKey("model1", "convergence", false)

	router.reconcileStaleRefresh(cacheKey, "10.0.0.1:8000", "10.0.0.2:8000")
	router.markSessionKeyConfirmed(cacheKey, "10.0.0.1:8000")
	_, _, ok := router.loadCachedAddr(cacheKey)
	assert.False(t, ok, "neither may create an entry")

	router.storeSessionKeyLocal(cacheKey, "10.0.0.3:8000", false)
	router.reconcileStaleRefresh(cacheKey, "10.0.0.1:8000", "10.0.0.2:8000")
	router.markSessionKeyConfirmed(cacheKey, "10.0.0.1:8000")
	addr, confirmed, ok := router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.3:8000", addr)
	assert.False(t, confirmed)

	// A stale refresh does replace a confirmed entry for the refreshed address.
	router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", true)
	router.reconcileStaleRefresh(cacheKey, "10.0.0.1:8000", "10.0.0.2:8000")
	addr, confirmed, ok = router.loadCachedAddr(cacheKey)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.2:8000", addr)
	assert.True(t, confirmed)
}

func TestSessionAffinityStoreSessionKeyLocal(t *testing.T) {
	cacheKey := sessionCacheKey("model1", "store", false)

	t.Run("same address never lowers confirmed", func(t *testing.T) {
		router, _ := newTestSessionAffinityRedis(t)
		router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", true)
		router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)
		_, confirmed, _ := router.loadCachedAddr(cacheKey)
		assert.True(t, confirmed)
	})
	t.Run("a foreign value is replaced", func(t *testing.T) {
		router, _ := newTestSessionAffinityRedis(t)
		router.sessionKeyPods.Store(cacheKey, "not-a-cache-item")
		router.storeSessionKeyLocal(cacheKey, "10.0.0.1:8000", false)
		addr, _, ok := router.loadCachedAddr(cacheKey)
		require.True(t, ok)
		assert.Equal(t, "10.0.0.1:8000", addr)
	})
	t.Run("loadCachedAddr forgets a foreign value", func(t *testing.T) {
		router, _ := newTestSessionAffinityRedis(t)
		router.sessionKeyPods.Store(cacheKey, "not-a-cache-item")
		atomic.AddInt64(&router.sessionKeyPodsSize, 1)
		_, _, ok := router.loadCachedAddr(cacheKey)
		assert.False(t, ok)
		assert.Zero(t, atomic.LoadInt64(&router.sessionKeyPodsSize))
	})
	t.Run("concurrent stores keep one entry and one count", func(t *testing.T) {
		router, _ := newTestSessionAffinityRedis(t)
		const writers = 16
		start := make(chan struct{})
		done := make(chan struct{}, writers)
		for i := 0; i < writers; i++ {
			go func(i int) {
				<-start
				for j := 0; j < 100; j++ {
					router.storeSessionKeyLocal(cacheKey, fmt.Sprintf("10.0.0.%d:8000", i%4+1), j%2 == 0)
				}
				done <- struct{}{}
			}(i)
		}
		close(start)
		for i := 0; i < writers; i++ {
			<-done
		}
		assert.EqualValues(t, 1, atomic.LoadInt64(&router.sessionKeyPodsSize))
		_, _, ok := router.loadCachedAddr(cacheKey)
		assert.True(t, ok)
	})
}

// The sync pass drops entries it cannot interpret instead of sending them to Redis.
func TestSyncSessionKeyPodsFromRedis_DropsForeignEntries(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	router.sessionKeyPods.Store(42, sessionKeyCacheItem{addr: "10.0.0.1:8000", storedAt: time.Now()})
	router.sessionKeyPods.Store("foreign-value", "not-a-cache-item")
	atomic.AddInt64(&router.sessionKeyPodsSize, 1)

	router.syncSessionKeyPodsFromRedis()

	_, ok := router.sessionKeyPods.Load(42)
	assert.False(t, ok, "a non-string key is dropped")
	_, ok = router.sessionKeyPods.Load("foreign-value")
	assert.False(t, ok, "a non-item value is dropped")
	assert.Zero(t, atomic.LoadInt64(&router.sessionKeyPodsSize))
}

func TestSessionAffinityRouteWithoutRoutablePod(t *testing.T) {
	router := &sessionAffinityRouter{}
	pods := []*v1.Pod{
		newPod("no-ip", "", true, map[string]string{"model.aibrix.ai/port": "8000"}),
		newPod("no-port", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "0"}),
	}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: "no-routable-pod"}

	_, err := router.Route(ctx, newMockPodList(pods, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fallback pod")
}

// Pods without an address are skipped by every resolution step, so a session never lands on one.
func TestSessionAffinitySkipsPodsWithoutAddress(t *testing.T) {
	labels := map[string]string{"model.aibrix.ai/port": "8000"}
	good := newPod("good", "10.0.0.3", true, labels)
	pods := []*v1.Pod{
		newPod("no-ip", "", true, labels),
		newPod("no-port", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "0"}),
		good,
	}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")

	assert.Same(t, good, rendezvousPod(ctx, pods, "any-key"))
	assert.Same(t, good, fallbackPod(ctx, append([]*v1.Pod(nil), pods...)))
	assert.Nil(t, findReadyPodByAddr(ctx, pods, "10.0.0.2:0"), "a pod with port 0 never matches")

	router := &sessionAffinityRouter{}
	ctx.ReqHeaders = map[string]string{
		constants.HeaderSessionID: base64.StdEncoding.EncodeToString([]byte("10.0.0.2:0")),
	}
	addr, err := router.Route(ctx, newMockPodList(pods, nil))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.3:8000", addr)
}

func TestSessionAffinityScoreAllWithoutHeaders(t *testing.T) {
	router := &sessionAffinityRouter{}
	pods := []*v1.Pod{newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")

	scores, scored, err := router.ScoreAll(ctx, newMockPodList(pods, nil))
	require.NoError(t, err)
	assert.Equal(t, []float64{0}, scores)
	assert.Equal(t, []bool{true}, scored)
}

func TestSessionAffinityPostRouteUpdateSkipsPodWithoutPort(t *testing.T) {
	router := &sessionAffinityRouter{}
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "", "")
	target := newPod("no-port", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "0"})

	require.NoError(t, router.PostRouteUpdate(ctx, newMockPodList([]*v1.Pod{target}, nil), target))
	assert.NotContains(t, ctx.RespHeaders, constants.HeaderSessionID)
}

// Apply a real route update after Redis has produced an MGET reply but before
// the sync loop can use it. No sleeps are needed to force the ordering.
type sessionSyncReadHook struct {
	once  sync.Once
	after func()
}

func (h *sessionSyncReadHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *sessionSyncReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *sessionSyncReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "mget" {
			h.once.Do(h.after)
		}
		return err
	}
}

func TestSessionSyncPreservesConcurrentFinalTarget(t *testing.T) {
	for _, redisMiss := range []bool{false, true} {
		name := "stale-hit"
		if redisMiss {
			name = "stale-miss"
		}
		t.Run(name, func(t *testing.T) {
			router, mr := newTestSessionAffinityRedis(t)
			const key = "long-agent-session"
			const addrA, addrB = "10.0.0.1:8000", "10.0.0.2:8000"
			cacheKey := sessionCacheKey("model1", key, false)
			router.storeSessionKeyLocal(cacheKey, addrA, true)
			if !redisMiss {
				require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), addrA))
			}
			pods := newMockPodList([]*v1.Pod{
				newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"}),
				newPod("pod-b", "10.0.0.2", true, map[string]string{"model.aibrix.ai/port": "8000"}),
			}, nil)
			ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "sync-repin", "")
			t.Cleanup(ctx.Delete)
			ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: key}
			hook := &sessionSyncReadHook{after: func() {
				// The blended/fast-path router commits B while sync still holds A
				// (or a miss). Wait for its real background Redis write to finish.
				require.NoError(t, router.PostRouteUpdate(ctx, pods, pods.All()[1]))
				waitSessionKeyInRedis(t, mr, cacheKey, addrB)
				require.Eventually(t, func() bool {
					addr, confirmed, found := router.loadCachedAddr(cacheKey)
					return found && confirmed && addr == addrB
				}, time.Second, time.Millisecond)
			}}
			router.redisClient.AddHook(hook)
			router.syncSessionKeyPodsFromRedis()

			addr, confirmed, found := router.loadCachedAddr(cacheKey)
			assert.True(t, found, "an old Redis miss must not evict the newly committed pin")
			assert.True(t, confirmed)
			assert.Equal(t, addrB, addr, "an old Redis hit must not replace the newly committed pin")
			assert.Equal(t, int64(1), atomic.LoadInt64(&router.sessionKeyPodsSize))
			remote, err := mr.Get(sessionAffinityRedisKey(cacheKey))
			require.NoError(t, err)
			assert.Equal(t, addrB, remote, "Redis still has the new target")
			scores, scored, err := router.ScoreAll(ctx, pods)
			require.NoError(t, err)
			assert.Equal(t, []bool{true, true}, scored)
			assert.Equal(t, []float64{0, 1}, scores, "subsequent routing must keep the final target")
		})
	}
}

func TestSessionSyncDoesNotRestoreRemovedEntry(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const key, addr = "removed", "10.0.0.1:8000"
	router.storeSessionKeyLocal(key, addr, true)
	require.NoError(t, mr.Set(sessionAffinityRedisKey(key), addr))
	router.redisClient.AddHook(&sessionSyncReadHook{after: func() { router.forgetSessionKey(key) }})
	router.syncSessionKeyPodsFromRedis()
	_, _, found := router.loadCachedAddr(key)
	assert.False(t, found, "a delayed read must not restore an entry removed after the snapshot")
	assert.Zero(t, atomic.LoadInt64(&router.sessionKeyPodsSize))
}

func TestSessionSyncPreservesSameAddressUpdate(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const key, addr = "refreshed-session", "10.0.0.1:8000"
	cacheKey := sessionCacheKey("model1", key, false)
	router.storeSessionKeyLocal(cacheKey, addr, false)
	// Another replica had changed Redis. The local request repins to the same
	// local address while sync holds that other replica's older value.
	require.NoError(t, mr.Set(sessionAffinityRedisKey(cacheKey), "10.0.0.2:8000"))
	pod := newPod("pod-a", "10.0.0.1", true, map[string]string{"model.aibrix.ai/port": "8000"})
	pods := newMockPodList([]*v1.Pod{pod}, nil)
	ctx := types.NewRoutingContext(context.Background(), "test", "model1", "", "sync-refresh", "")
	t.Cleanup(ctx.Delete)
	ctx.ReqHeaders = map[string]string{constants.HeaderSessionKey: key}
	var refreshed any
	router.redisClient.AddHook(&sessionSyncReadHook{after: func() {
		require.NoError(t, router.PostRouteUpdate(ctx, pods, pod))
		waitSessionKeyInRedis(t, mr, cacheKey, addr)
		require.Eventually(t, func() bool {
			current, confirmed, found := router.loadCachedAddr(cacheKey)
			return found && confirmed && current == addr
		}, time.Second, time.Millisecond)
		refreshed, _ = router.sessionKeyPods.Load(cacheKey)
	}})
	router.syncSessionKeyPodsFromRedis()
	current, _ := router.sessionKeyPods.Load(cacheKey)
	assert.Equal(t, refreshed, current, "address equality alone cannot detect a concurrent refresh")
	scores, _, err := router.ScoreAll(ctx, pods)
	require.NoError(t, err)
	assert.Equal(t, []float64{1}, scores)
}

func TestSessionSyncConditionalEvictionPreservesRefresh(t *testing.T) {
	router, _ := newTestSessionAffinityRedis(t)
	const key, addr = "idle-then-active", "10.0.0.1:8000"
	router.storeSessionKeyLocal(key, addr, true)
	stale := sessionKeyCacheItem{addr: addr, confirmed: true, storedAt: time.Now().Add(-2 * sessionAffinityTTL)}
	router.sessionKeyPods.Store(key, stale)
	// This is the entry a Range callback saw before the request refreshed it.
	router.storeSessionKeyLocal(key, addr, true)
	router.forgetSessionKeyIfUnchanged(key, stale)
	current, found := router.sessionKeyPods.Load(key)
	require.True(t, found)
	assert.Equal(t, int64(1), atomic.LoadInt64(&router.sessionKeyPodsSize))
	router.forgetSessionKeyIfUnchanged(key, current.(sessionKeyCacheItem))
	router.forgetSessionKeyIfUnchanged(key, current.(sessionKeyCacheItem))
	assert.Zero(t, atomic.LoadInt64(&router.sessionKeyPodsSize), "only one deletion may decrement the count")
}

func TestSessionSyncRefreshesEveryBatch(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const oldAddr, newAddr = "10.0.0.1:8000", "10.0.0.2:8000"
	for i := 0; i < sessionKeyCacheSyncBatchSize+1; i++ {
		key := fmt.Sprint(i)
		router.storeSessionKeyLocal(key, oldAddr, true)
		require.NoError(t, mr.Set(sessionAffinityRedisKey(key), newAddr))
	}
	router.syncSessionKeyPodsFromRedis()
	for i := 0; i < sessionKeyCacheSyncBatchSize+1; i++ {
		addr, confirmed, found := router.loadCachedAddr(fmt.Sprint(i))
		assert.True(t, found)
		assert.True(t, confirmed)
		assert.Equal(t, newAddr, addr)
	}
	assert.Equal(t, int64(sessionKeyCacheSyncBatchSize+1), atomic.LoadInt64(&router.sessionKeyPodsSize))
}

func TestSessionSyncUnconfirmedMissUsesObservedEntry(t *testing.T) {
	const key, oldAddr, newAddr = "unconfirmed", "10.0.0.1:8000", "10.0.0.2:8000"
	for _, update := range []string{"unchanged", "repin", "refresh", "remove"} {
		t.Run(update, func(t *testing.T) {
			router, mr := newTestSessionAffinityRedis(t)
			router.storeSessionKeyLocal(key, oldAddr, false)
			// Distinguish a same-address refresh without depending on clock resolution.
			initial, _ := router.sessionKeyPods.Load(key)
			item := initial.(sessionKeyCacheItem)
			item.storedAt = item.storedAt.Add(-time.Second)
			router.sessionKeyPods.Store(key, item)
			var observed any
			read := false
			router.redisClient.AddHook(&sessionSyncReadHook{after: func() {
				read = true
				switch update {
				case "repin":
					router.storeSessionKeyLocal(key, newAddr, false)
				case "refresh":
					router.storeSessionKeyLocal(key, oldAddr, false)
				case "remove":
					router.forgetSessionKey(key)
				}
				observed, _ = router.sessionKeyPods.Load(key)
			}})
			router.syncSessionKeyPodsFromRedis()
			require.True(t, read, "the regression must go through MGET")
			if update == "unchanged" {
				remote, err := mr.Get(sessionAffinityRedisKey(key))
				require.NoError(t, err)
				assert.Equal(t, oldAddr, remote, "a still-current unconfirmed pin must be retried")
				_, confirmed, found := router.loadCachedAddr(key)
				assert.True(t, found && confirmed)
				return
			}
			assert.False(t, mr.Exists(sessionAffinityRedisKey(key)), "the stale snapshot must not claim the empty Redis key")
			current, _ := router.sessionKeyPods.Load(key)
			assert.Equal(t, observed, current)
		})
	}
}

func TestSessionSyncIdleExpiryPreservesConcurrentRefresh(t *testing.T) {
	router, mr := newTestSessionAffinityRedis(t)
	const key, addr = "idle-sync-refresh", "10.0.0.1:8000"
	require.NoError(t, mr.Set(sessionAffinityRedisKey(key), addr))
	start, finished, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for range start {
			router.syncSessionKeyPodsFromRedis()
			finished <- struct{}{}
		}
	}()
	t.Cleanup(func() {
		close(start)
		<-stopped
	})
	for i := 0; i < 4000; i++ {
		router.sessionKeyPods.Store(key, sessionKeyCacheItem{
			addr: addr, confirmed: true, storedAt: time.Now().Add(-2 * sessionAffinityTTL),
		})
		atomic.StoreInt64(&router.sessionKeyPodsSize, 1)
		start <- struct{}{}
		// Either sync deletes the old pin before this refresh, or its
		// conditional delete must preserve this new value. Redis retains the
		// pin, so a later MGET cannot legitimately expire the refresh.
		router.storeSessionKeyLocal(key, addr, true)
		<-finished
		current, confirmed, found := router.loadCachedAddr(key)
		require.True(t, found && confirmed, "refresh lost in iteration %d", i)
		require.Equal(t, addr, current)
		require.Equal(t, int64(1), atomic.LoadInt64(&router.sessionKeyPodsSize))
	}
}
