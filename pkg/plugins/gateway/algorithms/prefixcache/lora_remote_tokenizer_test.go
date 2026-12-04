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

func TestKVSyncLoRAUsesBaseModelRemoteTokenizer(t *testing.T) {
	bpeTokens := []int{1001, 1002, 1003, 1004, 1005, 1006, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014, 1015, 1016}
	var tokenizeCalls atomic.Int32
	var lastRequestedModel atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "" {
			lastRequestedModel.Store(body.Model)
		}
		tokenizeCalls.Add(1)
		resp, _ := json.Marshal(map[string]any{
			"tokens": bpeTokens,
			"count":  len(bpeTokens),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	}))
	defer server.Close()

	pod1 := createTestPod("pod1", "base-model", "vllm", true)
	pod1.Namespace = "default"
	pod1.Status.PodIP = server.URL
	pod2 := createTestPod("pod2", "base-model", "vllm", true)
	pod2.Namespace = "default"
	pod2.Status.PodIP = server.URL
	readyPods := []*v1.Pod{&pod1, &pod2}

	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "%s",
		MaxTokenizersPerPool: 10,
		DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
		Timeout:              time.Second,
	}, nil)
	defer func() { assert.NoError(t, pool.Close()) }()

	adapterCache := adapterBaseCache{
		Cache: cache.NewWithPodsForTest(readyPods, "base-model"),
		bases: map[string]string{
			"sql-lora":  "base-model",
			"code-lora": "base-model",
		},
	}

	k := &kvSyncPrefixCacheRouter{
		cache:         adapterCache,
		tokenizerPool: pool,
		syncIndexer:   syncindexer.NewSyncPrefixHashTable(),
	}
	t.Cleanup(k.syncIndexer.Close)

	// Index a real vLLM BPE block for sql-lora on pod1.
	blockBytes := tokenizer.IntToByteArray(bpeTokens)
	require.NoError(t, k.syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: []int64{7777},
		Tokens:      [][]byte{blockBytes},
		ModelName:   "base-model",
		LoraID:      -1,
		LoraName:    "sql-lora",
		SourcePod:   "default/pod1",
	}))

	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sql-lora", "select top 5 orders", "req-1", "")
	scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
	require.NoError(t, err)

	assert.Greater(t, tokenizeCalls.Load(), int32(0), "LoRA request must call remote vLLM /tokenize instead of falling back to character tokenizer")
	assert.Equal(t, "base-model", lastRequestedModel.Load(), "remote tokenizer must resolve LoRA adapter to its base model")
	assert.Equal(t, 100.0, scores[0], "pod1 holds the BPE block for sql-lora and must get a 100% prefix-cache match")
	assert.Equal(t, 0.0, scores[1], "pod2 does not hold the block")

	// A second LoRA adapter on the same base model must reuse the single cached base-model tokenizer entry.
	ctx2 := types.NewRoutingContext(context.Background(), RouterPrefixCache, "code-lora", "write a go function", "req-2", "")
	tok2 := k.getTokenizerForRequest(ctx2, &utils.PodArray{Pods: readyPods})
	require.NotNil(t, tok2)
	pool.mu.RLock()
	poolSize := len(pool.tokenizers)
	_, hasBase := pool.tokenizers["base-model"]
	pool.mu.RUnlock()
	assert.Equal(t, 1, poolSize, "multiple LoRA adapters on the same base model should share one TokenizerPool entry")
	assert.True(t, hasBase)

	// Non-KV-sync prefixCacheRouter with remote TokenizerPool must also resolve LoRA to base model.
	p := &prefixCacheRouter{
		cache:         adapterCache,
		tokenizerPool: pool,
	}
	tokFromPrefixRouter := p.getTokenizerForRequest(ctx, &utils.PodArray{Pods: readyPods})
	assert.Equal(t, tok2, tokFromPrefixRouter, "prefixCacheRouter must also reuse the base-model remote tokenizer for LoRA adapters")
}
