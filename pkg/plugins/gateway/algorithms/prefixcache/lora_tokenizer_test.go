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
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
	syncindexer "github.com/vllm-project/aibrix/pkg/utils/syncprefixcacheindexer"
	"github.com/vllm-project/aibrix/pkg/utils/tokenizer"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTokenizerModelForRequest(t *testing.T) {
	assert.Equal(t, "sql-lora", tokenizerModelForRequest(nil, "sql-lora"))
	assert.Equal(t, "sql-lora", tokenizerModelForRequest(adapterBaseCache{bases: nil}, "sql-lora"))
	assert.Equal(t, "base-model", tokenizerModelForRequest(
		adapterBaseCache{bases: map[string]string{"sql-lora": "base-model"}}, "sql-lora"))
	assert.Equal(t, "sql-lora", tokenizerModelForRequest(
		adapterBaseCache{bases: map[string]string{"sql-lora": ""}}, "sql-lora"),
		"empty base must fall back to the request model")
}

// TestKVSyncLoRAUsesRemoteTokenizerViaBaseModel reproduces #3738: LoRA requests
// must resolve TokenizerPool discovery through the base model so pod labels
// match and BPE hashes line up with KV-event sync blocks.
func TestKVSyncLoRAUsesRemoteTokenizerViaBaseModel(t *testing.T) {
	bpeIDs := make([]int, 16)
	for i := range bpeIDs {
		bpeIDs[i] = 1001 + i
	}
	var tokenizeCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/tokenize", r.URL.Path)
		tokenizeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tokens": bpeIDs,
			"count":  len(bpeIDs),
		})
	}))
	t.Cleanup(server.Close)

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	// Both pods advertise the httptest host so TokenizerPool pod discovery
	// reaches the mock /tokenize server; EndpointTemplate carries its port.
	readyPods := []*v1.Pod{
		loraBasePod("pod1", u.Hostname()),
		loraBasePod("pod2", u.Hostname()),
	}

	store := cache.NewWithPodsForTest(readyPods, "base-model")
	adapterCache := adapterBaseCache{
		Cache: store,
		bases: map[string]string{"sql-lora": "base-model"},
	}

	pool := NewTokenizerPool(TokenizerPoolConfig{
		EnableVLLMRemote:     true,
		EndpointTemplate:     "http://%s:" + u.Port(),
		HealthCheckPeriod:    0,
		TokenizerTTL:         time.Minute,
		MaxTokenizersPerPool: 100,
		DefaultTokenizer:     tokenizer.NewCharacterTokenizer(),
		Timeout:              2 * time.Second,
	}, adapterCache)
	t.Cleanup(func() { _ = pool.Close() })

	syncIndexer := syncindexer.NewSyncPrefixHashTable()
	t.Cleanup(syncIndexer.Close)

	bpeTokens := tokenizer.IntToByteArray(bpeIDs)
	blockSize := 16
	var blocks [][]byte
	var hashes []int64
	for i := 0; i+blockSize <= len(bpeTokens); i += blockSize {
		blocks = append(blocks, bpeTokens[i:i+blockSize])
		hashes = append(hashes, int64(9000+i))
	}
	require.NotEmpty(t, blocks)
	require.NoError(t, syncIndexer.ProcessBlockStored(syncindexer.BlockStored{
		BlockHashes: hashes,
		Tokens:      blocks,
		ModelName:   "base-model",
		LoraID:      -1,
		LoraName:    "sql-lora",
		SourcePod:   "default/pod1",
	}))

	k := &kvSyncPrefixCacheRouter{
		cache:         adapterCache,
		tokenizerPool: pool,
		syncIndexer:   syncIndexer,
	}

	ctx := types.NewRoutingContext(context.Background(), RouterPrefixCache, "sql-lora", "select the five largest orders", "req-lora-remote", "")
	scores, _, err := k.ScoreAll(ctx, &utils.PodArray{Pods: readyPods})
	require.NoError(t, err)

	assert.Greater(t, tokenizeCalls.Load(), int32(0), "LoRA request must hit remote /tokenize via base-model discovery")
	pool.mu.RLock()
	_, hasBase := pool.tokenizers["base-model"]
	_, hasAdapter := pool.tokenizers["sql-lora"]
	pool.mu.RUnlock()
	assert.True(t, hasBase, "TokenizerPool must cache the base-model tokenizer")
	assert.False(t, hasAdapter, "LoRA adapter name must not create a separate pool entry")
	assert.InDelta(t, 100.0, scores[0], 0.01, "warm pod must fully match BPE blocks")
	assert.Equal(t, 0.0, scores[1])
}

func loraBasePod(name, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				constants.ModelLabelName:   "base-model",
				constants.ModelLabelEngine: "vllm",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name: "vllm",
				Env:  []v1.EnvVar{{Name: "INFERENCE_ENGINE", Value: "vllm"}},
				Ports: []v1.ContainerPort{
					{ContainerPort: 8000},
				},
			}},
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
