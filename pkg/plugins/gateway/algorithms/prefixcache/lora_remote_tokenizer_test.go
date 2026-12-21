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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
)

func newMockVLLMTokenizeServer(t *testing.T, tokens []int, healthCalls, tokenizeCalls *atomic.Int32, lastModel *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "" {
			lastModel.Store(body.Model)
		}
		if body.Prompt == "" {
			healthCalls.Add(1)
		} else {
			tokenizeCalls.Add(1)
		}
		resp, _ := json.Marshal(map[string]any{
			"tokens": tokens,
			"count":  len(tokens),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	}))
}

func TestKVSyncLoRAUsesBaseModelRemoteTokenizer(t *testing.T) {
	bpeTokensA := []int{1001, 1002, 1003, 1004, 1005, 1006, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014, 1015, 1016}
	bpeTokensB := []int{2001, 2002, 2003, 2004, 2005, 2006, 2007, 2008, 2009, 2010, 2011, 2012, 2013, 2014, 2015, 2016}

	var healthCallsA, tokenizeCallsA atomic.Int32
	var healthCallsB, tokenizeCallsB atomic.Int32
	var lastModelA, lastModelB atomic.Value

	serverA := newMockVLLMTokenizeServer(t, bpeTokensA, &healthCallsA, &tokenizeCallsA, &lastModelA)
	defer serverA.Close()
	serverB := newMockVLLMTokenizeServer(t, bpeTokensB, &healthCallsB, &tokenizeCallsB, &lastModelB)
	defer serverB.Close()

	// sql-lora is hosted on podA and code-lora is hosted on podB; both pods carry base-model labels.
	podA := createTestPod("pod-a", "base-model", "vllm", true)
	podA.Namespace = "default"
	podA.Status.PodIP = serverA.URL
	podB := createTestPod("pod-b", "base-model", "vllm", true)
	podB.Namespace = "default"
	podB.Status.PodIP = serverB.URL
	allPods := []*v1.Pod{&podA, &podB}

	adapterCache := adapterBaseCache{
		Cache: cache.NewWithPodsForTest(allPods, "base-model"),
		bases: map[string]string{
			"sql-lora":  "base-model",
			"code-lora": "base-model",
		},
	}

	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "%s",
		MaxTokenizersPerPool: 10,
		DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
		Timeout:              time.Second,
	}, adapterCache)
	defer func() { assert.NoError(t, pool.Close()) }()

	k := &kvSyncPrefixCacheRouter{
		cache:         adapterCache,
		tokenizerPool: pool,
		syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
	}
	t.Cleanup(k.syncIndexer.Close)

	// Index BPE blocks for sql-lora on pod-a and code-lora on pod-b.
	require.NoError(t, k.syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{7777},
		Tokens:      [][]byte{tokenizer.IntToByteArray(bpeTokensA)},
		ModelName:   "base-model",
		LoraID:      -1,
		LoraName:    "sql-lora",
		SourcePod:   "default/pod-a",
	}))
	require.NoError(t, k.syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{8888},
		Tokens:      [][]byte{tokenizer.IntToByteArray(bpeTokensB)},
		ModelName:   "base-model",
		LoraID:      -1,
		LoraName:    "code-lora",
		SourcePod:   "default/pod-b",
	}))

	// Alternate requests across disjoint adapter pods: neither adapter should evict the other's tokenizer.
	for i := 0; i < 4; i++ {
		sqlCtx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sql-lora", "select top 5 orders", "req-sql", "")
		scoresA, _, err := k.ScoreAll(sqlCtx, &utils.PodArray{Pods: []*v1.Pod{&podA}})
		require.NoError(t, err)
		assert.Equal(t, 100.0, scoresA[0], "pod-a holds the BPE block for sql-lora and must get a 100% prefix-cache match")

		codeCtx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "code-lora", "write a go function", "req-code", "")
		scoresB, _, err := k.ScoreAll(codeCtx, &utils.PodArray{Pods: []*v1.Pod{&podB}})
		require.NoError(t, err)
		assert.Equal(t, 100.0, scoresB[0], "pod-b holds the BPE block for code-lora and must get a 100% prefix-cache match")
	}

	assert.Equal(t, "base-model", lastModelA.Load(), "remote tokenizer must send base model name in /tokenize")
	assert.Equal(t, "base-model", lastModelB.Load(), "remote tokenizer must send base model name in /tokenize")
	assert.Equal(t, int32(1), healthCallsA.Load(), "alternating requests must not recreate sql-lora tokenizer or re-probe pod-a")
	assert.Equal(t, int32(1), healthCallsB.Load(), "alternating requests must not recreate code-lora tokenizer or re-probe pod-b")

	pool.mu.RLock()
	poolSize := len(pool.tokenizers)
	entryA := pool.tokenizers[podTokenizerKey("base-model", serverA.URL)]
	entryB := pool.tokenizers[podTokenizerKey("base-model", serverB.URL)]
	pool.mu.RUnlock()
	assert.Equal(t, 2, poolSize, "pod-discovered LoRA adapters must be keyed by (baseModel, podIP) to avoid thrashing across disjoint pods")
	require.NotNil(t, entryA)
	require.NotNil(t, entryB)
	assert.Equal(t, serverA.URL, entryA.endpoint)
	assert.Equal(t, serverB.URL, entryB.endpoint)

	// Non-KV-sync prefixCacheRouter must reuse the same adapter-keyed remote tokenizer without re-probing.
	p := &prefixCacheRouter{
		cache:         adapterCache,
		tokenizerPool: pool,
	}
	sqlCtx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sql-lora", "select top 5 orders", "req-sql-prefix", "")
	tokFromPrefixRouter := p.getTokenizerForRequest(sqlCtx, &utils.PodArray{Pods: []*v1.Pod{&podA}})
	assert.Equal(t, entryA.tokenizer, tokFromPrefixRouter)
	assert.Equal(t, int32(1), healthCallsA.Load())
}

func TestLoRASharesTokenizerWithFixedOrServiceEndpoint(t *testing.T) {
	bpeTokens := []int{1001, 1002, 1003, 1004}
	var healthCalls, tokenizeCalls atomic.Int32
	var lastModel atomic.Value

	server := newMockVLLMTokenizeServer(t, bpeTokens, &healthCalls, &tokenizeCalls, &lastModel)
	defer server.Close()

	adapterCache := adapterBaseCache{
		Cache: cache.NewWithPodsForTest(nil, "base-model"),
		bases: map[string]string{
			"sql-lora":  "base-model",
			"code-lora": "base-model",
		},
	}

	t.Run("FixedEndpoint", func(t *testing.T) {
		healthCalls.Store(0)
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			FixedEndpoint:        server.URL,
			MaxTokenizersPerPool: 10,
			DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
			Timeout:              time.Second,
		}, adapterCache)
		defer func() { assert.NoError(t, pool.Close()) }()

		tok1 := pool.GetTokenizer("sql-lora", nil)
		tok2 := pool.GetTokenizer("code-lora", nil)
		assert.Same(t, tok1, tok2, "LoRA adapters sharing FixedEndpoint should share one base-model pool entry")
		assert.Equal(t, int32(1), healthCalls.Load())
		pool.mu.RLock()
		_, hasBase := pool.tokenizers["base-model"]
		poolSize := len(pool.tokenizers)
		pool.mu.RUnlock()
		assert.Equal(t, 1, poolSize)
		assert.True(t, hasBase)
	})

	t.Run("BaseModelServiceMap", func(t *testing.T) {
		healthCalls.Store(0)
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			ModelServiceMap:      map[string]string{"base-model": server.URL},
			MaxTokenizersPerPool: 10,
			DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
			Timeout:              time.Second,
		}, adapterCache)
		defer func() { assert.NoError(t, pool.Close()) }()

		tok1 := pool.GetTokenizer("sql-lora", nil)
		tok2 := pool.GetTokenizer("code-lora", nil)
		assert.Same(t, tok1, tok2, "LoRA adapters sharing a base-model ModelServiceMap entry should share one pool entry")
		assert.Equal(t, int32(1), healthCalls.Load())
	})
}

func TestLoRAReplacesTokenizerWhenBaseModelMappingAppears(t *testing.T) {
	bpeTokens := []int{1001, 1002, 1003, 1004}
	var healthCalls, tokenizeCalls atomic.Int32
	var lastModel atomic.Value

	server := newMockVLLMTokenizeServer(t, bpeTokens, &healthCalls, &tokenizeCalls, &lastModel)
	defer server.Close()

	bases := map[string]string{}
	adapterCache := adapterBaseCache{
		Cache: cache.NewWithPodsForTest(nil, "base-model"),
		bases: bases,
	}

	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		ModelServiceMap:      map[string]string{"sql-lora": server.URL},
		MaxTokenizersPerPool: 10,
		DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
		Timeout:              time.Second,
	}, adapterCache)
	defer func() { assert.NoError(t, pool.Close()) }()

	// First request before ModelAdapter base-model mapping syncs: client is created with model="sql-lora".
	tok1 := pool.GetTokenizer("sql-lora", nil)
	_, err := tok1.TokenizeInputText("select 1")
	require.NoError(t, err)
	assert.Equal(t, "sql-lora", lastModel.Load())

	// Once ModelAdapter syncs sql-lora -> base-model, pool must replace the stale client instead of reusing it.
	bases["sql-lora"] = "base-model"
	tok2 := pool.GetTokenizer("sql-lora", nil)
	assert.NotSame(t, tok1, tok2, "cached tokenizer with stale /tokenize model must be replaced when base-model mapping updates")
	_, err = tok2.TokenizeInputText("select 1")
	require.NoError(t, err)
	assert.Equal(t, "base-model", lastModel.Load())
	assert.Equal(t, int32(2), healthCalls.Load())
}

func TestLoRAPodDiscoveryScalesWithPodsNotAdapters(t *testing.T) {
	bpeTokens := []int{1001, 1002, 1003, 1004}
	var healthCallsA, tokenizeCallsA atomic.Int32
	var healthCallsB, tokenizeCallsB atomic.Int32
	var lastModelA, lastModelB atomic.Value

	serverA := newMockVLLMTokenizeServer(t, bpeTokens, &healthCallsA, &tokenizeCallsA, &lastModelA)
	defer serverA.Close()
	serverB := newMockVLLMTokenizeServer(t, bpeTokens, &healthCallsB, &tokenizeCallsB, &lastModelB)
	defer serverB.Close()

	podA := createTestPod("pod-a", "base-model", "vllm", true)
	podA.Namespace = "default"
	podA.Status.PodIP = serverA.URL
	podB := createTestPod("pod-b", "base-model", "vllm", true)
	podB.Namespace = "default"
	podB.Status.PodIP = serverB.URL

	// 150 distinct LoRA adapters sharing 2 base-model pods, with MaxTokenizersPerPool=4.
	bases := make(map[string]string, 150)
	for i := 0; i < 150; i++ {
		bases["lora-"+string(rune('a'+(i%26)))+"-"+time.Duration(i).String()] = "base-model"
	}
	adapterCache := adapterBaseCache{
		Cache: cache.NewWithPodsForTest([]*v1.Pod{&podA, &podB}, "base-model"),
		bases: bases,
	}

	fallback := tokenizer.NewCharacterTokenizer()
	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "%s",
		MaxTokenizersPerPool: 4,
		DefaultTokenizer:     fallback,
		Timeout:              time.Second,
	}, adapterCache)
	defer func() { assert.NoError(t, pool.Close()) }()

	idx := 0
	for adapter := range bases {
		var pods []*v1.Pod
		if idx%2 == 0 {
			pods = []*v1.Pod{&podA}
		} else {
			pods = []*v1.Pod{&podB}
		}
		tok := pool.GetTokenizer(adapter, pods)
		assert.NotSame(t, fallback, tok, "adapter %s must reuse pod-keyed remote tokenizer instead of hitting pool cap", adapter)
		idx++
	}

	pool.mu.RLock()
	poolSize := len(pool.tokenizers)
	pool.mu.RUnlock()
	assert.Equal(t, 2, poolSize, "150 LoRA adapters across 2 pods should occupy only 2 pool entries")
	assert.Equal(t, int32(1), healthCallsA.Load())
	assert.Equal(t, int32(1), healthCallsB.Load())
}

func TestBaseModelAndLoRASymmetricalReuseInPodDiscovery(t *testing.T) {
	bpeTokens := []int{1001, 1002, 1003, 1004, 1005, 1006, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014, 1015, 1016}

	cases := []struct {
		name      string
		maxPool   int
		firstReq  string
		secondReq string
	}{
		{name: "cap1_lora_then_base", maxPool: 1, firstReq: "sql-lora", secondReq: "base-model"},
		{name: "cap1_base_then_lora", maxPool: 1, firstReq: "base-model", secondReq: "sql-lora"},
		{name: "cap2_lora_then_base", maxPool: 2, firstReq: "sql-lora", secondReq: "base-model"},
		{name: "cap2_base_then_lora", maxPool: 2, firstReq: "base-model", secondReq: "sql-lora"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var healthCallsA, tokenizeCallsA atomic.Int32
			var healthCallsB, tokenizeCallsB atomic.Int32
			var lastModelA, lastModelB atomic.Value

			serverA := newMockVLLMTokenizeServer(t, bpeTokens, &healthCallsA, &tokenizeCallsA, &lastModelA)
			defer serverA.Close()
			serverB := newMockVLLMTokenizeServer(t, bpeTokens, &healthCallsB, &tokenizeCallsB, &lastModelB)
			defer serverB.Close()

			podA := createTestPod("pod-a", "base-model", "vllm", true)
			podA.Namespace = "default"
			podA.Status.PodIP = serverA.URL
			podB := createTestPod("pod-b", "base-model", "vllm", true)
			podB.Namespace = "default"
			podB.Status.PodIP = serverB.URL
			pods := []*v1.Pod{&podA, &podB}

			adapterCache := adapterBaseCache{
				Cache: cache.NewWithPodsForTest(pods, "base-model"),
				bases: map[string]string{"sql-lora": "base-model"},
			}

			fallback := tokenizer.NewCharacterTokenizer()
			pool := NewTokenizerPool(TokenizerPoolConfig{
				EnableVLLMRemote:     true,
				EndpointTemplate:     "%s",
				MaxTokenizersPerPool: tc.maxPool,
				DefaultTokenizer:     fallback,
				Timeout:              time.Second,
			}, adapterCache)
			defer func() { assert.NoError(t, pool.Close()) }()

			router := &kvSyncPrefixCacheRouter{
				syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
				cache:         adapterCache,
				tokenizerPool: pool,
			}
			t.Cleanup(router.syncIndexer.Close)

			// Index a base-model BPE block on pod-a only.
			require.NoError(t, router.syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
				BlockHashes: []int64{9999},
				Tokens:      [][]byte{tokenizer.IntToByteArray(bpeTokens)},
				ModelName:   "base-model",
				LoraID:      -1,
				SourcePod:   "default/pod-a",
			}))

			podList := &utils.PodArray{Pods: pods}

			firstTok := pool.GetTokenizer(tc.firstReq, pods)
			require.NotSame(t, fallback, firstTok)
			secondTok := pool.GetTokenizer(tc.secondReq, pods)
			require.NotSame(t, fallback, secondTok)
			assert.Same(t, firstTok, secondTok, "second request must reuse the same remote tokenizer")

			pool.mu.RLock()
			poolSize := len(pool.tokenizers)
			pool.mu.RUnlock()
			assert.Equal(t, 1, poolSize, "both orders must occupy only 1 pool slot")
			assert.Equal(t, int32(1), healthCallsA.Load()+healthCallsB.Load(), "only 1 health probe should run")

			// Verify base-model KV-sync ScoreAll hits pod-a (100) and not pod-b (0).
			baseCtx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "base-model", "hello world", "req-base", "")
			scores, _, err := router.ScoreAll(baseCtx, podList)
			require.NoError(t, err)
			assert.Equal(t, []float64{100.0, 0.0}, scores)
		})
	}
}
