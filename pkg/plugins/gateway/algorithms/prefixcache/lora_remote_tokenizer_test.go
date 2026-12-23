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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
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

type lockCheckingCloseTokenizer struct {
	*mockTokenizer
	onClose func()
}

func (l *lockCheckingCloseTokenizer) Close() error {
	if l.onClose != nil {
		l.onClose()
	}
	return l.mockTokenizer.Close()
}

func newBlockingTokenizerServer(t *testing.T, tokens []int, probes *atomic.Int32) (server *httptest.Server, entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh := make(chan struct{}, 32)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() {
		releaseOnce.Do(func() { close(releaseCh) })
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes != nil {
			probes.Add(1)
		}
		select {
		case enteredCh <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens})
	}))
	// Release before closing so blocked handlers exit cleanly on test failure.
	t.Cleanup(func() {
		releaseFn()
		srv.Close()
	})
	return srv, enteredCh, releaseFn
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestTokenizerPoolEvictsUnhealthyEntryWhenFull(t *testing.T) {
	bpeTokens := []int{101, 202, 303, 404}

	t.Run("replaces_unhealthy_pod_keyed_entry_after_pod_rollout", func(t *testing.T) {
		var hA, tA, hB, tB atomic.Int32
		var mA, mB atomic.Value

		serverA := newMockVLLMTokenizeServer(t, bpeTokens, &hA, &tA, &mA)
		t.Cleanup(serverA.Close)
		serverB := newMockVLLMTokenizeServer(t, bpeTokens, &hB, &tB, &mB)
		t.Cleanup(serverB.Close)

		podA := createTestPod("pod-a", "base-model", "vllm", true)
		podA.Status.PodIP = serverA.URL
		podB := createTestPod("pod-b", "base-model", "vllm", true)
		podB.Status.PodIP = serverB.URL

		adapterCache := adapterBaseCache{
			Cache: cache.NewWithPodsForTest([]*v1.Pod{&podA, &podB}, "base-model"),
			bases: map[string]string{"sql-lora": "base-model"},
		}
		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			EndpointTemplate:     "%s",
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, adapterCache)
		defer func() { assert.NoError(t, pool.Close()) }()

		tokA := pool.GetTokenizer("sql-lora", []*v1.Pod{&podA})
		require.NotSame(t, fallback, tokA)

		serverA.Close()
		pool.performHealthCheck()

		tokB := pool.GetTokenizer("sql-lora", []*v1.Pod{&podB})
		require.NotSame(t, fallback, tokB, "full pool should evict unhealthy entry for replacement pod")
		assert.NotSame(t, tokA, tokB)
		assert.Same(t, tokB, pool.GetTokenizer("base-model", []*v1.Pod{&podB}))

		pool.mu.RLock()
		poolSize := len(pool.tokenizers)
		_, hasOld := pool.tokenizers[podTokenizerKey("base-model", podA.Status.PodIP)]
		_, hasNew := pool.tokenizers[podTokenizerKey("base-model", podB.Status.PodIP)]
		pool.mu.RUnlock()
		assert.Equal(t, 1, poolSize)
		assert.False(t, hasOld)
		assert.True(t, hasNew)
	})

	t.Run("does_not_evict_healthy_entry_when_full", func(t *testing.T) {
		var hA, tA, hB, tB atomic.Int32
		var mA, mB atomic.Value

		serverA := newMockVLLMTokenizeServer(t, bpeTokens, &hA, &tA, &mA)
		t.Cleanup(serverA.Close)
		serverB := newMockVLLMTokenizeServer(t, bpeTokens, &hB, &tB, &mB)
		t.Cleanup(serverB.Close)

		podA := createTestPod("pod-a", "model-a", "vllm", true)
		podA.Status.PodIP = serverA.URL
		podB := createTestPod("pod-b", "model-b", "vllm", true)
		podB.Status.PodIP = serverB.URL

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			EndpointTemplate:     "%s",
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)
		defer func() { assert.NoError(t, pool.Close()) }()

		require.NotSame(t, fallback, pool.GetTokenizer("model-a", []*v1.Pod{&podA}))
		assert.Same(t, fallback, pool.GetTokenizer("model-b", []*v1.Pod{&podB}))
		assert.Equal(t, int32(0), hB.Load(), "should not probe new endpoint when no unhealthy entry exists")
	})

	t.Run("evicts_lru_unhealthy_and_closes_outside_lock_via_get_tokenizer", func(t *testing.T) {
		var hC, tC atomic.Int32
		var mC atomic.Value
		serverC := newMockVLLMTokenizeServer(t, bpeTokens, &hC, &tC, &mC)
		t.Cleanup(serverC.Close)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			FixedEndpoint:        serverC.URL,
			MaxTokenizersPerPool: 2,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)

		olderInner := &mockTokenizer{}
		olderInner.On("Close").Return(nil).Once()
		var closedUnderLock atomic.Bool
		olderMock := &lockCheckingCloseTokenizer{
			mockTokenizer: olderInner,
			onClose: func() {
				// Production GetTokenizer must release p.mu before closing evicted victim.
				if !pool.mu.TryRLock() {
					closedUnderLock.Store(true)
					return
				}
				pool.mu.RUnlock()
			},
		}
		newerMock := &mockTokenizer{}
		newerMock.On("Close").Return(nil).Once()
		now := time.Now()

		pool.mu.Lock()
		pool.tokenizers["model-old"] = &tokenizerEntry{
			tokenizer:    olderMock,
			model:        "model-old",
			lastUsed:     now.Add(-2 * time.Minute),
			healthStatus: false,
		}
		pool.tokenizers["model-new"] = &tokenizerEntry{
			tokenizer:    newerMock,
			model:        "model-new",
			lastUsed:     now.Add(-1 * time.Minute),
			healthStatus: false,
		}
		pool.mu.Unlock()

		got := pool.GetTokenizer("model-c", nil)
		require.NotSame(t, fallback, got)

		pool.mu.RLock()
		poolSize := len(pool.tokenizers)
		_, hasOlder := pool.tokenizers["model-old"]
		_, hasNewer := pool.tokenizers["model-new"]
		_, hasNew := pool.tokenizers["model-c"]
		pool.mu.RUnlock()

		assert.Equal(t, 2, poolSize)
		assert.False(t, hasOlder, "oldest unhealthy entry should be evicted")
		assert.True(t, hasNewer, "newer unhealthy entry should remain")
		assert.True(t, hasNew)
		assert.False(t, closedUnderLock.Load(), "evicted tokenizer must be closed outside p.mu")
		olderInner.AssertNumberOfCalls(t, "Close", 1)
		newerMock.AssertNotCalled(t, "Close")

		require.NoError(t, pool.Close())
		olderInner.AssertExpectations(t)
		newerMock.AssertExpectations(t)
	})

	t.Run("multiple_unhealthy_entries_bound_concurrent_probes", func(t *testing.T) {
		cases := []struct {
			name      string
			maxSize   int
			healthy   int
			unhealthy int
			wantProbe int32
		}{
			{name: "1_unhealthy_allows_1_probe", maxSize: 1, healthy: 0, unhealthy: 1, wantProbe: 1},
			{name: "2_unhealthy_allows_2_probes", maxSize: 2, healthy: 0, unhealthy: 2, wantProbe: 2},
			{name: "2_healthy_1_unhealthy_allows_1_probe", maxSize: 3, healthy: 2, unhealthy: 1, wantProbe: 1},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var probes atomic.Int32
				server, entered, release := newBlockingTokenizerServer(t, bpeTokens, &probes)

				fallback := tokenizer.NewCharacterTokenizer()
				pool := NewTokenizerPool(TokenizerPoolConfig{
					EnableVLLMRemote:     true,
					FixedEndpoint:        server.URL,
					MaxTokenizersPerPool: tc.maxSize,
					DefaultTokenizer:     fallback,
					Timeout:              time.Second,
				}, nil)
				var mocks []*mockTokenizer
				defer func() {
					assert.NoError(t, pool.Close())
					for _, m := range mocks {
						m.AssertExpectations(t)
					}
				}()

				pool.mu.Lock()
				for i := 0; i < tc.healthy; i++ {
					m := &mockTokenizer{}
					m.On("Close").Return(nil).Once()
					mocks = append(mocks, m)
					pool.tokenizers["healthy-"+string(rune('a'+i))] = &tokenizerEntry{
						tokenizer: m, model: "healthy-" + string(rune('a'+i)), healthStatus: true, lastUsed: time.Now(),
					}
				}
				for i := 0; i < tc.unhealthy; i++ {
					m := &mockTokenizer{}
					m.On("Close").Return(nil).Once()
					mocks = append(mocks, m)
					pool.tokenizers["unhealthy-"+string(rune('a'+i))] = &tokenizerEntry{
						tokenizer: m, model: "unhealthy-" + string(rune('a'+i)), healthStatus: false, lastUsed: time.Now().Add(-time.Duration(i+1) * time.Minute),
					}
				}
				pool.mu.Unlock()

				winners := int(tc.wantProbe)
				const extraContenders = 6
				winnerResults := make([]tokenizer.Tokenizer, winners)
				var winnerWG sync.WaitGroup
				for i := 0; i < winners; i++ {
					idx := i
					winnerWG.Add(1)
					go func() {
						defer winnerWG.Done()
						winnerResults[idx] = pool.GetTokenizer("winner-"+string(rune('a'+idx)), nil)
					}()
				}
				for i := 0; i < winners; i++ {
					waitSignal(t, entered, "winner probe to start")
				}

				// All extra contenders must fall back immediately without starting a probe.
				extraResults := make([]tokenizer.Tokenizer, extraContenders)
				var extraWG sync.WaitGroup
				for i := 0; i < extraContenders; i++ {
					idx := i
					extraWG.Add(1)
					go func() {
						defer extraWG.Done()
						extraResults[idx] = pool.GetTokenizer("extra-"+string(rune('a'+idx)), nil)
					}()
				}
				extrasDone := make(chan struct{})
				go func() {
					extraWG.Wait()
					close(extrasDone)
				}()
				waitSignal(t, extrasDone, "extra contenders to fall back before release")

				assert.Equal(t, tc.wantProbe, probes.Load(), "in-flight probes must equal evictable unhealthy slots")
				for _, tok := range extraResults {
					assert.Same(t, fallback, tok)
				}

				release()
				winnerWG.Wait()

				for _, tok := range winnerResults {
					assert.NotSame(t, fallback, tok)
				}
				pool.mu.RLock()
				poolSize := len(pool.tokenizers)
				inFlight := pool.evictionsInFlight
				pool.mu.RUnlock()
				assert.Equal(t, tc.maxSize, poolSize)
				assert.Equal(t, 0, inFlight)
			})
		}
	})

	t.Run("same_key_waiters_coalesce_at_capacity_with_unhealthy_slot", func(t *testing.T) {
		var probes atomic.Int32
		server, entered, release := newBlockingTokenizerServer(t, bpeTokens, &probes)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			FixedEndpoint:        server.URL,
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)
		defer func() { assert.NoError(t, pool.Close()) }()

		staleMock := &mockTokenizer{}
		staleMock.On("Close").Return(nil).Once()
		pool.mu.Lock()
		pool.tokenizers["model-stale"] = &tokenizerEntry{
			tokenizer: staleMock, model: "model-stale", endpoint: server.URL,
			lastUsed: time.Now().Add(-time.Minute), healthStatus: false,
		}
		pool.mu.Unlock()

		var wg sync.WaitGroup
		results := make([]tokenizer.Tokenizer, 2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[0] = pool.GetTokenizer("model-new", nil)
		}()
		waitSignal(t, entered, "first probe to start")

		waiterStarted := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			close(waiterStarted)
			results[1] = pool.GetTokenizer("model-new", nil)
		}()
		waitSignal(t, waiterStarted, "same-key waiter goroutine to start")
		// Release the probe after starting the same-key contender.
		release()
		wg.Wait()

		require.NotSame(t, fallback, results[0])
		assert.Same(t, results[0], results[1], "same-key waiter must share the created tokenizer")
		assert.Equal(t, int32(1), probes.Load())
		staleMock.AssertExpectations(t)
	})

	t.Run("full_healthy_pool_does_not_wait_for_unadmittable_creation", func(t *testing.T) {
		var probesA atomic.Int32
		serverA, enteredA, releaseA := newBlockingTokenizerServer(t, bpeTokens, &probesA)

		var hB, tB atomic.Int32
		var mB atomic.Value
		serverB := newMockVLLMTokenizeServer(t, bpeTokens, &hB, &tB, &mB)
		t.Cleanup(serverB.Close)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote: true,
			ModelServiceMap: map[string]string{
				"model-a": serverA.URL,
				"model-b": serverB.URL,
			},
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)
		defer func() { assert.NoError(t, pool.Close()) }()

		// 1. Model A starts a slow probe while the pool is empty.
		doneA1 := make(chan tokenizer.Tokenizer, 1)
		go func() { doneA1 <- pool.GetTokenizer("model-a", nil) }()
		waitSignal(t, enteredA, "model-a probe to start")

		// 2. Model B fills the single slot and is healthy.
		require.NotSame(t, fallback, pool.GetTokenizer("model-b", nil))

		// 3. A second request for model-a must fall back immediately without waiting for serverA.
		doneA2 := make(chan tokenizer.Tokenizer, 1)
		go func() { doneA2 <- pool.GetTokenizer("model-a", nil) }()
		select {
		case gotA2 := <-doneA2:
			assert.Same(t, fallback, gotA2, "full healthy pool must fall back immediately")
		case <-time.After(2 * time.Second):
			t.Fatal("model-a waiter blocked on unadmittable in-flight creation while pool is full and healthy")
		}

		releaseA()
		assert.Same(t, fallback, <-doneA1)
	})

	t.Run("does_not_evict_entry_being_recreated", func(t *testing.T) {
		var probesA, probesB atomic.Int32
		serverA, enteredA, releaseA := newBlockingTokenizerServer(t, bpeTokens, &probesA)
		serverB, _, _ := newBlockingTokenizerServer(t, bpeTokens, &probesB)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote: true,
			ModelServiceMap: map[string]string{
				"model-a": serverA.URL,
				"model-b": serverB.URL,
			},
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)
		defer func() { assert.NoError(t, pool.Close()) }()

		staleA := &mockTokenizer{}
		staleA.On("Close").Return(nil).Once()
		pool.mu.Lock()
		pool.tokenizers["model-a"] = &tokenizerEntry{
			tokenizer: staleA, model: "model-a", endpoint: serverA.URL,
			lastUsed: time.Now().Add(-time.Minute), healthStatus: false,
		}
		pool.mu.Unlock()

		// Model A starts in-place recreation (sets creating["model-a"]).
		doneA := make(chan tokenizer.Tokenizer, 1)
		go func() { doneA <- pool.GetTokenizer("model-a", nil) }()
		waitSignal(t, enteredA, "model-a in-place recreation to start")

		// Model B must not preempt model-a while it is actively recreating.
		assert.Same(t, fallback, pool.GetTokenizer("model-b", nil))
		assert.Equal(t, int32(0), probesB.Load(), "model-b should not probe when sole unhealthy entry is in creating")

		releaseA()
		require.NotSame(t, fallback, <-doneA)
		staleA.AssertExpectations(t)
	})

	t.Run("recovered_victim_is_not_evicted", func(t *testing.T) {
		serverB, entered, release := newBlockingTokenizerServer(t, bpeTokens, nil)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			FixedEndpoint:        serverB.URL,
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)

		victimMock := &mockTokenizer{}
		victimMock.On("Close").Return(nil).Once()
		pool.mu.Lock()
		pool.tokenizers["model-a"] = &tokenizerEntry{
			tokenizer: victimMock, model: "model-a", endpoint: "http://10.0.0.1:8000",
			lastUsed: time.Now().Add(-time.Minute), healthStatus: false,
		}
		pool.mu.Unlock()

		done := make(chan tokenizer.Tokenizer, 1)
		go func() { done <- pool.GetTokenizer("model-b", nil) }()
		waitSignal(t, entered, "model-b probe to start")

		// Model A recovers while model B is probing.
		pool.mu.Lock()
		pool.tokenizers["model-a"].healthStatus = true
		pool.mu.Unlock()

		release()
		gotB := <-done

		assert.Same(t, fallback, gotB, "recovered victim must not be evicted")
		victimMock.AssertNotCalled(t, "Close")
		pool.mu.RLock()
		_, hasA := pool.tokenizers["model-a"]
		_, hasB := pool.tokenizers["model-b"]
		inFlight := pool.evictionsInFlight
		pool.mu.RUnlock()
		assert.True(t, hasA)
		assert.False(t, hasB)
		assert.Equal(t, 0, inFlight)

		require.NoError(t, pool.Close())
		victimMock.AssertExpectations(t)
	})

	t.Run("failed_probe_preserves_unhealthy_victim_and_releases_reservation", func(t *testing.T) {
		var failFirst atomic.Bool
		failFirst.Store(true)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failFirst.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"tokens": bpeTokens})
		}))
		t.Cleanup(server.Close)

		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			FixedEndpoint:        server.URL,
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
			Timeout:              time.Second,
		}, nil)
		defer func() { assert.NoError(t, pool.Close()) }()

		victimMock := &mockTokenizer{}
		victimMock.On("Close").Return(nil).Once()
		pool.mu.Lock()
		pool.tokenizers["model-a"] = &tokenizerEntry{
			tokenizer: victimMock, model: "model-a", endpoint: "http://10.0.0.1:8000",
			lastUsed: time.Now().Add(-time.Minute), healthStatus: false,
		}
		pool.mu.Unlock()

		assert.Same(t, fallback, pool.GetTokenizer("model-b", nil))
		victimMock.AssertNotCalled(t, "Close")
		pool.mu.RLock()
		_, hasA := pool.tokenizers["model-a"]
		inFlight := pool.evictionsInFlight
		pool.mu.RUnlock()
		assert.True(t, hasA)
		assert.Equal(t, 0, inFlight)

		failFirst.Store(false)
		pool.mu.Lock()
		pool.retryAt[server.URL] = time.Now().Add(-time.Second)
		pool.mu.Unlock()
		require.NotSame(t, fallback, pool.GetTokenizer("model-b", nil))
		victimMock.AssertExpectations(t)
	})

	t.Run("over_capacity_does_not_evict_or_drift_gauge", func(t *testing.T) {
		fallback := tokenizer.NewCharacterTokenizer()
		pool := NewTokenizerPool(TokenizerPoolConfig{
			EnableVLLMRemote:     true,
			MaxTokenizersPerPool: 1,
			DefaultTokenizer:     fallback,
		}, nil)
		if pool.metrics == nil {
			pool.metrics = createTokenizerPoolMetrics()
		}

		m1 := &mockTokenizer{}
		m1.On("Close").Return(nil).Once()
		m2 := &mockTokenizer{}
		m2.On("Close").Return(nil).Once()
		candidate := &mockTokenizer{}
		candidate.On("Close").Return(nil).Once()

		pool.mu.Lock()
		pool.tokenizers["m1"] = &tokenizerEntry{tokenizer: m1, model: "m1", healthStatus: false}
		pool.tokenizers["m2"] = &tokenizerEntry{tokenizer: m2, model: "m2", healthStatus: false}
		pool.setActiveTokenizers(2)
		assert.False(t, pool.canAdmitCreationLocked(false))
		assert.False(t, pool.canAdmitCreationLocked(true))
		got, outcome, discarded := pool.addTokenizerEntryLocked("m3", "m3", "http://10.0.0.3:8000", "10.0.0.3", "vllm", true, candidate, nil)
		poolSize := len(pool.tokenizers)
		pool.mu.Unlock()
		closeTokenizer(discarded)

		assert.Equal(t, tokenizerPoolFull, outcome)
		assert.Same(t, fallback, got)
		assert.Equal(t, 2, poolSize)
		assert.Equal(t, float64(2), testutil.ToFloat64(pool.metrics.activeTokenizers), "active_tokenizers gauge must match pool size")
		candidate.AssertNumberOfCalls(t, "Close", 1)
		m1.AssertNotCalled(t, "Close")
		m2.AssertNotCalled(t, "Close")

		require.NoError(t, pool.Close())
		m1.AssertExpectations(t)
		m2.AssertExpectations(t)
		candidate.AssertExpectations(t)
	})
}
