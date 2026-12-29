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

package prefixcache

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
)

// TestPrefixCache_SameNamedPodsInTwoNamespaces checks that a prefix cached on one
// pod is not credited to a same-named pod in another namespace.
func TestPrefixCache_SameNamedPodsInTwoNamespaces(t *testing.T) {
	teamA := sameNamedPod("team-a", "10.0.0.1")
	teamB := sameNamedPod("team-b", "10.0.0.2")
	// team-b is listed first, so resolving the matched pod by name alone would pick it.
	pods := []*v1.Pod{teamB, teamA}
	c := cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
		"worker-0": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
	})
	podList := &utils.PodArray{Pods: pods}

	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	router := prefixCacheRouter{
		cache:              c,
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	message := strings.Repeat("shared conversation ", 8)
	newCtx := func(requestID string) *types.RoutingContext {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", message, requestID, "")
		t.Cleanup(ctx.Delete)
		return ctx
	}

	require.NoError(t, router.PostRouteUpdate(newCtx("seed"), podList, teamA))

	scores, scored, err := router.ScoreAll(newCtx("score"), podList)
	require.NoError(t, err)
	require.Equal(t, []bool{true, true}, scored)
	assert.Equal(t, 0.0, scores[0], "team-b/worker-0 does not hold the prefix")
	assert.Equal(t, 100.0, scores[1], "team-a/worker-0 holds the prefix")

	ctx := newCtx("route")
	_, err = router.Route(ctx, podList)
	require.NoError(t, err)
	require.NotNil(t, ctx.TargetPod())
	assert.Equal(t, "team-a", ctx.TargetPod().Namespace, "the request must go to the pod that holds the prefix")
}

// TestPrefixHashTable_BareNameAndPodKeyDoNotMatch checks the rolling-upgrade case: an entry
// written under a bare pod name by an older gateway never matches a pod key, and the reverse.
func TestPrefixHashTable_BareNameAndPodKeyDoNotMatch(t *testing.T) {
	tokens := []byte(strings.Repeat("shared conversation ", 8))
	podKey := utils.GeneratePodKey("team-a", "worker-0")

	for _, tc := range []struct{ stored, ready string }{
		{stored: "worker-0", ready: podKey},
		{stored: podKey, ready: "worker-0"},
	} {
		table := prefixcacheindexer.NewPrefixHashTable()
		table.AddPrefix(table.GetPrefixHashes(tokens), "m1", tc.stored)

		matched, _ := table.MatchPrefix(tokens, "m1", map[string]struct{}{tc.ready: {}})
		assert.Empty(t, matched, "stored %q must not match ready pod %q", tc.stored, tc.ready)

		// The same spelling on both sides still matches.
		matched, _ = table.MatchPrefix(tokens, "m1", map[string]struct{}{tc.stored: {}})
		assert.Equal(t, map[string]int{tc.stored: 100}, matched)
	}
}

func TestRequestCacheSalt(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"m","cache_salt":"tenant-a","messages":[]}`:           "tenant-a",
		`{"model":"m","messages":[{"role":"user","content":"x"}]}`:      "",
		`{"model":"m","cache_salt":null}`:                               "",
		`{"model":"m","cache_salt":42}`:                                 "",
		`{"model":"m","metadata":{"cache_salt":"nested"}}`:              "",
		`{"model":"m","messages":[{"content":"\"cache_salt\":\"x\""}]}`: "",
		``: "",
	} {
		assert.Equal(t, want, requestCacheSalt(&types.RoutingContext{ReqBody: []byte(body)}), body)
	}

	assert.Equal(t, "", requestCacheSalt(nil))

	// Once the gateway has parsed the request, its answer stands and the body is not searched
	// again, also when that answer is that the request has no salt.
	for _, parsed := range []string{"tenant-a", ""} {
		ctx := &types.RoutingContext{CacheSalt: &parsed, ReqBody: []byte(`{"cache_salt":"from-body"}`)}
		assert.Equal(t, parsed, requestCacheSalt(ctx))
	}
}

func TestRunsOnSGLang(t *testing.T) {
	sg := sglangPod("a", "10.0.0.1", "30000")
	vl := sglangPod("b", "10.0.0.2", "8000")
	vl.Labels = map[string]string{constants.ModelLabelEngine: "vllm"}
	assert.True(t, runsOnSGLang([]*v1.Pod{sg}))
	assert.False(t, runsOnSGLang([]*v1.Pod{vl}))
	assert.False(t, runsOnSGLang(nil))
	assert.False(t, runsOnSGLang([]*v1.Pod{sg, vl}), "a tie goes to vLLM, as in the tokenizer pool")
}

// An SGLang pod that cached a prompt under a cache_salt scores only for requests
// with that salt.
func TestKVSyncSGLangCacheSalt(t *testing.T) {
	ids := []int{2001, 2002, 2003, 2004}
	readyPods := []*v1.Pod{sglangPod("pod1", "10.0.0.1", "30000"), sglangPod("pod2", "10.0.0.2", "30000")}
	store := cache.NewWithPodsForTest(readyPods, "sglang-model")

	syncIndexer := syncindexer.NewSyncPrefixHashTable()
	t.Cleanup(syncIndexer.Close)
	require.NoError(t, syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{9000},
		Tokens:      [][]byte{tokenizer.IntToByteArray(ids)},
		ModelName:   "sglang-model",
		LoraID:      -1,
		SourcePod:   "default/pod1",
		CacheSalt:   "tenant-a",
	}))

	k := &kvSyncPrefixCacheRouter{cache: store, syncIndexer: syncIndexer}
	score := func(body string) float64 {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sglang-model", "", "req", "")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/completions"
		ctx.ReqBody = []byte(body)
		// The tokens are given, as the tokenizer pool is not under test here.
		ctx.SetPrefixTokens(tokenizer.IntToByteArray(ids))
		scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
		require.NoError(t, err)
		return scores[0]
	}

	assert.InDelta(t, 100.0, score(`{"model":"sglang-model","prompt":"x","cache_salt":"tenant-a"}`), 0.01)
	assert.Equal(t, 0.0, score(`{"model":"sglang-model","prompt":"x"}`))
	assert.Equal(t, 0.0, score(`{"model":"sglang-model","prompt":"x","cache_salt":"tenant-b"}`))
}

// The local prefix index is scoped by cache_salt: an engine shares no KV blocks across salts,
// so a pod that served a prompt under one salt is no match for the same prompt under another
// salt or none. Every step that reads or writes the index has to agree on the scope.
func TestPrefixCacheLocalIndexCacheSalt(t *testing.T) {
	const saltA, saltB, unsalted = `{"cache_salt":"tenant-a"}`, `{"cache_salt":"tenant-b"}`, `{}`
	prompt := strings.Repeat("shared conversation ", 8)
	newCtx := func(t *testing.T, body string) *types.RoutingContext {
		ctx := newFindCtx(t, "salt", prompt)
		ctx.ReqBody = []byte(body)
		return ctx
	}

	for _, tc := range []struct{ name, stored, other string }{
		{"another salt", saltA, saltB},
		{"salted then unsalted", saltA, unsalted},
		{"unsalted then salted", unsalted, saltA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, pods, podList := findCandidatesRouter(t, 3)
			holder := pods[1]
			require.NoError(t, router.PostRouteUpdate(newCtx(t, tc.stored), podList, holder))

			for _, req := range []struct {
				body string
				want []float64
			}{
				{tc.stored, []float64{0, 100, 0}},
				{tc.other, []float64{0, 0, 0}},
			} {
				scores, _, err := router.ScoreAll(newCtx(t, req.body), podList)
				require.NoError(t, err)
				assert.Equal(t, req.want, scores, "ScoreAll %s", req.body)

				estimates, _, err := router.CandidateScores(newCtx(t, req.body), podList)
				require.NoError(t, err)
				assert.Equal(t, req.want, estimates, "CandidateScores %s", req.body)
			}
			assert.Equal(t, []*v1.Pod{holder}, router.FindCandidates(newCtx(t, tc.stored), podList, 3))
			assert.Empty(t, router.FindCandidates(newCtx(t, tc.other), podList, 3))
		})
	}
}

// Routing on its own, a request follows the pod that served its own salt, and with another
// salt it is placed by load even though a busier pod served the same prompt.
func TestPrefixCacheRouteCacheSalt(t *testing.T) {
	busy, idle := sglangPod("busy", "10.0.0.1", "8000"), sglangPod("idle", "10.0.0.2", "8000")
	pods := []*v1.Pod{busy, idle}
	tok, err := tokenizer.NewTokenizer("character", nil)
	require.NoError(t, err)
	router := prefixCacheRouter{
		cache: cache.NewWithPodsMetricsForTest(pods, "m1", map[string]map[string]metrics.MetricValue{
			"busy": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 1}},
			"idle": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		}),
		tokenizer:          tok,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}
	podList := &utils.PodArray{Pods: pods}
	newCtx := func(salt string) *types.RoutingContext {
		ctx := newFindCtx(t, "salt", strings.Repeat("shared conversation ", 8))
		ctx.ReqBody = []byte(`{"model":"m1","prompt":"x","cache_salt":"` + salt + `"}`)
		return ctx
	}
	require.NoError(t, router.PostRouteUpdate(newCtx("tenant-a"), podList, busy))

	for _, tc := range []struct{ salt, want string }{
		{"tenant-a", "busy"}, // holds the prompt under this salt
		{"tenant-b", "idle"}, // no pod holds it under this salt, so the least loaded one
		{"tenant-b", "idle"}, // and Route recorded that placement under tenant-b
		{"tenant-a", "busy"},
	} {
		ctx := newCtx(tc.salt)
		_, err := router.Route(ctx, podList)
		require.NoError(t, err)
		assert.Equal(t, tc.want, ctx.TargetPod().Name, tc.salt)
	}
}
