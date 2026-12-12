/*
Copyright 2024 The Aibrix Team.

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
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/metrics"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
)

func Test_PrefixCacheE2E(t *testing.T) {
	readyPods := getReadyPods()
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	podList := podsFromCache(c)

	// Create tokenizer using factory method
	tokenizerObj, err := tokenizer.NewTokenizer("character", nil)
	assert.NoError(t, err)

	prefixCacheRouter := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
		// No KV sync router, uses original implementation
	}

	const testInputStr = "abcdegfh"

	// no prefix match -> select least request pod
	input := testInputStr
	// pre_request_count: [p1: 0, p2: 0, p3: 0, p4: 0]
	// post_request_count: [p1: 0, p2: 0, p3: 0, p4: 1(abcdefgh)]
	t.Log(input)
	ctx1 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r1", "")
	p4, err := prefixCacheRouter.Route(ctx1, podList)
	assert.NoError(t, err)

	c.AddRequestCount(ctx1, ctx1.RequestID, ctx1.Model)
	t.Log(p4)

	// no prefix match -> select least request pod
	input = "wxyz"
	// pre_request_count: [p1: 0, p2: 0, p3: 0, p4: 1(abcdefgh)]
	// post_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 1(abcdefgh)]
	t.Log(input)
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r2", "")
	p3, err := prefixCacheRouter.Route(ctx2, podList)
	assert.NoError(t, err)
	assert.NotEqual(t, p4, p3)

	c.AddRequestCount(ctx2, ctx2.RequestID, ctx2.Model)
	t.Log(p3)

	// prefix match, load balanced -> select cached pod
	input = testInputStr
	// pre_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 1(abcdefgh)]
	// post_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx3 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r3", "")
	targetPod, err := prefixCacheRouter.Route(ctx3, podList)
	assert.NoError(t, err)
	assert.Equal(t, p4, targetPod)

	c.AddRequestCount(ctx3, ctx3.RequestID, ctx3.Model)
	t.Log(targetPod)

	// prefix match, load imbalanced -> select least request pod, p1 or p2 both are available
	input = "abcd"
	// pre_request_count: [p1: 0, p2: 0, p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0, p2: 1 (abcd), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx4 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r4", "")
	p2, err := prefixCacheRouter.Route(ctx4, podList)
	assert.NoError(t, err)
	assert.NotEqual(t, p4, p2)

	c.AddRequestCount(ctx4, ctx4.RequestID, ctx4.Model)
	t.Log(p2)

	// prefix match, load imbalanced -> selects p2 with lower prefix match
	input = "abcdefghijkl"
	// pre_request_count: [p1: 0, p2: 1 (abcd), p3: 1 (wxyz), p4: 2 (abcdefgh)]
	// post_request_count: [p1: 0, p2: 2 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx5 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r5", "")
	targetPod, err = prefixCacheRouter.Route(ctx5, podList)
	assert.NoError(t, err)
	assert.Equal(t, p2, targetPod)

	c.AddRequestCount(ctx5, ctx5.RequestID, ctx5.Model)
	t.Log(targetPod)

	// prefix match, load balanced -> selects p2 or p4
	input = "abcdefgh"
	// pre_request_count: [p1: 0, p2: 2 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0, p2: 3 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	ctx6 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r6", "")
	targetPod, err = prefixCacheRouter.Route(ctx6, podList)
	assert.NoError(t, err)
	assert.True(t, slices.Contains([]string{p2, p4}, targetPod))
	c.AddRequestCount(ctx6, ctx6.RequestID, ctx6.Model)
	t.Log(targetPod)

	// prefix match, one cached pod severely overloaded -> stddev filter skips it,
	// selects the other prefix-cached pod within threshold (the load-imbalance gate
	// that used to force a global fallback here now lives in the load-balance router,
	// not prefix-cache; see Test_LoadBalanceRouter_LoadImbalanceGate).
	input = "abcdefgh"
	// pre_request_count: [p1: 0, p2: 3 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	// post_request_count: [p1: 0 , p2: 9 (abcdefghijkl), p3: 1 (wxyz), p4: 2(abcdefgh)]
	t.Log(input)
	for i := 0; i < 6; i++ {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r7-12", "")
		ctx.SetTargetPod(ctx6.TargetPod())
		c.AddRequestCount(ctx, ctx.RequestID, ctx.Model)
	}
	ctx7 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r7", "")
	targetPod, err = prefixCacheRouter.Route(ctx7, podList)
	t.Log(p2, p3, p4)
	t.Log(targetPod)
	assert.NoError(t, err)
	assert.True(t, slices.Contains([]string{p2, p4}, targetPod), "should still select a prefix-cached pod; prefix-cache no longer applies a load-imbalance gate")
}

func TestPrefixCache_ScoreAll(t *testing.T) {
	readyPods := getReadyPods()
	c := cache.NewWithPodsMetricsForTest(
		readyPods,
		"m1",
		map[string]map[string]metrics.MetricValue{
			"p1": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p2": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p3": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
			"p4": {metrics.RealtimeNumRequestsRunning: &metrics.SimpleMetricValue{Value: 0}},
		})
	podList := podsFromCache(c)

	tokenizerObj, err := tokenizer.NewTokenizer("character", nil)
	assert.NoError(t, err)

	prefixCacheRouter := prefixCacheRouter{
		cache:              c,
		tokenizer:          tokenizerObj,
		prefixCacheIndexer: prefixcacheindexer.NewPrefixHashTable(),
	}

	// Make an initial request to route to p1 so that it caches the prefix
	const testInputStr2 = "abcdegfh"
	input := testInputStr2
	ctx1 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r1", "")
	_, err = prefixCacheRouter.Route(ctx1, podList)
	assert.NoError(t, err)

	// Now try ScoreAll with the same input, p1 should have higher score (or the selected pod)
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m1", input, "r2", "")
	scores, scored, err := prefixCacheRouter.ScoreAll(ctx2, podList)

	assert.NoError(t, err)
	assert.Equal(t, 4, len(scores))
	assert.Equal(t, 4, len(scored))

	// All should be scored
	for _, s := range scored {
		assert.True(t, s)
	}

	// At least one pod should have a score > 0 (the one that matched the prefix)
	hasPositiveScore := false
	for _, s := range scores {
		if s > 0 {
			hasPositiveScore = true
			break
		}
	}
	assert.True(t, hasPositiveScore)

	// Check polarity
	assert.Equal(t, types.PolarityMost, prefixCacheRouter.Polarity())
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
		assert.Equal(t, want, requestCacheSalt([]byte(body)), body)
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

func vllmPod(name, ip string) *v1.Pod {
	pod := sglangPod(name, ip, "8000")
	pod.Labels[constants.ModelLabelName] = "vllm-model"
	pod.Labels[constants.ModelLabelEngine] = "vllm"
	return pod
}

// vLLM salts the hash of a prompt's first block, which the index mirrors, so the
// salt goes to the index with the tokens and the SGLang context scoping is left
// to SGLang.
func TestHashedCacheSalt(t *testing.T) {
	k := &kvSyncPrefixCacheRouter{}
	vllm := []*v1.Pod{vllmPod("a", "10.0.0.1")}
	sglang := []*v1.Pod{sglangPod("b", "10.0.0.2", "30000")}
	salt := func(body string, pods []*v1.Pod) string {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "m", "", "req", "")
		t.Cleanup(ctx.Delete)
		ctx.ReqBody = []byte(body)
		return k.hashedCacheSalt(ctx, pods)
	}

	assert.Equal(t, "tenant-a", salt(`{"model":"m","cache_salt":"tenant-a"}`, vllm))
	assert.Equal(t, "", salt(`{"model":"m"}`, vllm))
	assert.Equal(t, "", salt(`{"model":"m","cache_salt":"tenant-a"}`, sglang))
}

// A vLLM pod that cached a prompt under a cache_salt scores only for requests
// with that salt, and a pod that cached it without one only for requests with
// none.
func TestKVSyncVLLMCacheSalt(t *testing.T) {
	ids := []int{2001, 2002, 2003, 2004}
	readyPods := []*v1.Pod{vllmPod("pod1", "10.0.0.1"), vllmPod("pod2", "10.0.0.2")}
	store := cache.NewWithPodsForTest(readyPods, "vllm-model")

	syncIndexer := syncindexer.NewSyncPrefixHashTable()
	t.Cleanup(syncIndexer.Close)
	for _, event := range []syncindexer.BlockStored{
		{BlockHashes: []int64{9000}, SourcePod: "default/pod1", ExtraKeys: [][]interface{}{{"tenant-a"}}},
		{BlockHashes: []int64{9001}, SourcePod: "default/pod2"},
	} {
		event.Tokens = [][]byte{tokenizer.IntToByteArray(ids)}
		event.ModelName, event.LoraID, event.GroupIdx = "vllm-model", -1, -1
		require.NoError(t, syncIndexer.ProcessBlockStored(event))
	}

	k := &kvSyncPrefixCacheRouter{cache: store, syncIndexer: syncIndexer}
	scores := func(body string) []float64 {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "vllm-model", "", "req", "")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/completions"
		ctx.ReqBody = []byte(body)
		// The tokens are given, as the tokenizer pool is not under test here.
		ctx.SetPrefixTokens(tokenizer.IntToByteArray(ids))
		scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
		require.NoError(t, err)
		return scores
	}

	assert.InDeltaSlice(t, []float64{100, 0}, scores(`{"model":"vllm-model","prompt":"x","cache_salt":"tenant-a"}`), 0.01)
	assert.InDeltaSlice(t, []float64{0, 100}, scores(`{"model":"vllm-model","prompt":"x"}`), 0.01)
	assert.InDeltaSlice(t, []float64{0, 0}, scores(`{"model":"vllm-model","prompt":"x","cache_salt":"tenant-b"}`), 0.01)
}
