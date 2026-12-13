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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
)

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

// A vLLM pod names a request's cache_salt in the first block's extra keys and
// chains later blocks from it. The pod scores only for requests with that salt,
// over the whole prompt.
func TestKVSyncVLLMCacheSalt(t *testing.T) {
	ids := []int{2001, 2002, 2003, 2004, 2005, 2006, 2007, 2008}
	vllmPod := func(name, ip string) *v1.Pod {
		pod := sglangPod(name, ip, "8000")
		pod.Labels = map[string]string{constants.ModelLabelEngine: "vllm"}
		return pod
	}
	readyPods := []*v1.Pod{vllmPod("pod1", "10.0.0.1"), vllmPod("pod2", "10.0.0.2")}
	store := cache.NewWithPodsForTest(readyPods, "vllm-model")

	syncIndexer := syncindexer.NewSyncPrefixHashTable()
	t.Cleanup(syncIndexer.Close)
	require.NoError(t, syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{9000},
		Tokens:      [][]byte{tokenizer.IntToByteArray(ids[:4])},
		ModelName:   "vllm-model",
		LoraID:      -1,
		GroupIdx:    -1,
		SourcePod:   "default/pod1",
		ExtraKeys:   [][]interface{}{{"tenant-a"}},
	}))
	parent := int64(9000)
	require.NoError(t, syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes:     []int64{9001},
		ParentBlockHash: &parent,
		Tokens:          [][]byte{tokenizer.IntToByteArray(ids[4:])},
		ModelName:       "vllm-model",
		LoraID:          -1,
		GroupIdx:        -1,
		SourcePod:       "default/pod1",
	}))

	k := &kvSyncPrefixCacheRouter{cache: store, syncIndexer: syncIndexer}
	score := func(body string) float64 {
		ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "vllm-model", "", "req", "")
		t.Cleanup(ctx.Delete)
		ctx.ReqPath = "/v1/completions"
		ctx.ReqBody = []byte(body)
		ctx.SetPrefixTokens(tokenizer.IntToByteArray(ids))
		scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
		require.NoError(t, err)
		return scores[0]
	}

	assert.InDelta(t, 100.0, score(`{"model":"vllm-model","prompt":"x","cache_salt":"tenant-a"}`), 0.01)
	assert.Equal(t, 0.0, score(`{"model":"vllm-model","prompt":"x"}`))
	assert.Equal(t, 0.0, score(`{"model":"vllm-model","prompt":"x","cache_salt":"tenant-b"}`))
}
