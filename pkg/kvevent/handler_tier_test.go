// Copyright 2026 AIBrix Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build zmq
// +build zmq

package kvevent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
)

func newTierTestHandler() (*eventHandler, *mockSyncIndexerWithErrors) {
	syncIndexer := &mockSyncIndexerWithErrors{}
	return &eventHandler{
		manager:   &Manager{syncProvider: &mockSyncProvider{indexer: syncIndexer}, ctx: context.Background()},
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    -1,
	}, syncIndexer
}

func strPtr(s string) *string { return &s }

// Events a storage backend publishes about its own copies are not the pod's
// GPU or host memory, so the index skips them.
func TestHandlerSkipsBackendPublishedEvents(t *testing.T) {
	handler, syncIndexer := newTierTestHandler()

	require.NoError(t, handler.HandleEvent(&kvcache.BlockStoredEvent{
		BlockHashes: []int64{1}, TokenIDs: [][]byte{int32SliceToBytes([]int32{1})},
		Medium: strPtr("CPU_PINNED"), Ownership: strPtr("mooncake"),
	}))
	require.NoError(t, handler.HandleEvent(&kvcache.BlockRemovedEvent{
		BlockHashes: []int64{1}, Medium: strPtr("CPU_PINNED"), Ownership: strPtr("mooncake"),
	}))
	assert.Empty(t, syncIndexer.storedEvents)
	assert.Empty(t, syncIndexer.removedEvents)

	// The engine's own events, with no or an empty ownership, are kept.
	require.NoError(t, handler.HandleEvent(&kvcache.BlockStoredEvent{
		BlockHashes: []int64{2}, TokenIDs: [][]byte{int32SliceToBytes([]int32{2})},
		Medium: strPtr("CPU_PINNED"), Ownership: strPtr(""),
	}))
	require.NoError(t, handler.HandleEvent(&kvcache.BlockRemovedEvent{
		BlockHashes: []int64{2}, Medium: strPtr("GPU"),
	}))
	require.Len(t, syncIndexer.storedEvents, 1)
	assert.Equal(t, "CPU_PINNED", syncIndexer.storedEvents[0].Medium)
	require.Len(t, syncIndexer.removedEvents, 1)
	assert.Equal(t, "GPU", syncIndexer.removedEvents[0].Medium)
}

// Blocks vLLM reports in REMOTE storage are credited to the publishing pod as
// its storage tier, on store and on removal alike.
func TestHandlerRecordsRemoteLocalityAsStorage(t *testing.T) {
	handler, syncIndexer := newTierTestHandler()

	require.NoError(t, handler.HandleEvent(&kvcache.BlockStoredEvent{
		BlockHashes: []int64{1}, TokenIDs: [][]byte{int32SliceToBytes([]int32{1})},
		Medium: strPtr("CPU"), Locality: strPtr("REMOTE"),
	}))
	require.NoError(t, handler.HandleEvent(&kvcache.BlockRemovedEvent{
		BlockHashes: []int64{1}, Medium: strPtr("CPU"), Locality: strPtr("remote"),
	}))
	require.NoError(t, handler.HandleEvent(&kvcache.BlockStoredEvent{
		BlockHashes: []int64{2}, TokenIDs: [][]byte{int32SliceToBytes([]int32{2})},
		Medium: strPtr("CPU"), Locality: strPtr("LOCAL"),
	}))

	require.Len(t, syncIndexer.storedEvents, 2)
	assert.Equal(t, "STORAGE", syncIndexer.storedEvents[0].Medium)
	assert.Equal(t, "CPU", syncIndexer.storedEvents[1].Medium, "LOCAL keeps the medium it names")
	require.Len(t, syncIndexer.removedEvents, 1)
	assert.Equal(t, "STORAGE", syncIndexer.removedEvents[0].Medium)
}
