// Copyright 2025 AIBrix Authors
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
	"encoding/binary"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vllm-project/aibrix/pkg/cache/kvcache"
)

// Helper function to convert int32 slice to bytes (big-endian)
func int32SliceToBytes(tokens []int32) []byte {
	result := make([]byte, len(tokens)*4)
	for i, token := range tokens {
		binary.BigEndian.PutUint32(result[i*4:], uint32(token))
	}
	return result
}

// removePrefixCall records the arguments of a RemovePrefix invocation.
type removePrefixCall struct {
	modelName string
	loraID    int64
	podKey    string
}

// mockSyncIndexerWithErrors allows simulating errors
type mockSyncIndexerWithErrors struct {
	blockStoredErr    error
	blockRemovedErr   error
	removePrefixErr   error // returned by RemovePrefix and RemoveSource
	storedEvents      []BlockStoredEvent
	removedEvents     []BlockRemovedEvent
	removePrefixCalls []removePrefixCall
	removeSourceCalls []removePrefixCall
}

func (m *mockSyncIndexerWithErrors) ProcessBlockStored(ctx context.Context, event BlockStoredEvent) error {
	m.storedEvents = append(m.storedEvents, event)
	return m.blockStoredErr
}

func (m *mockSyncIndexerWithErrors) ProcessBlockRemoved(ctx context.Context, event BlockRemovedEvent) error {
	m.removedEvents = append(m.removedEvents, event)
	return m.blockRemovedErr
}

func (m *mockSyncIndexerWithErrors) RemovePrefix(ctx context.Context, modelName string, loraID int64, podKey string) error {
	m.removePrefixCalls = append(m.removePrefixCalls, removePrefixCall{modelName, loraID, podKey})
	return m.removePrefixErr
}

func (m *mockSyncIndexerWithErrors) RemoveSource(ctx context.Context, modelName string, loraID int64, source string) error {
	m.removeSourceCalls = append(m.removeSourceCalls, removePrefixCall{modelName, loraID, source})
	return m.removePrefixErr
}

// mockSyncProvider for testing
type mockSyncProvider struct {
	indexer SyncIndexer
	err     error
}

func (m *mockSyncProvider) GetSyncIndexer(ctx context.Context) (SyncIndexer, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.indexer, nil
}

// Test HandleEvent with BlockStoredEvent
func TestHandleBlockStoredEvent(t *testing.T) {
	syncIndexer := &mockSyncIndexerWithErrors{}
	syncProvider := &mockSyncProvider{
		indexer: syncIndexer,
	}

	// Create a real manager with mock providers
	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    123,
	}

	event := &kvcache.BlockStoredEvent{
		BlockHashes:     []int64{1001, 1002, 1003},
		ParentBlockHash: &[]int64{1000}[0],
		TokenIDs: [][]byte{
			int32SliceToBytes([]int32{1, 2, 3}),
			int32SliceToBytes([]int32{4, 5, 6}),
		},
	}

	err := handler.HandleEvent(event)
	if err != nil {
		t.Errorf("HandleEvent failed: %v", err)
	}

	// Verify the event was processed
	if len(syncIndexer.storedEvents) != 1 {
		t.Fatalf("Expected 1 stored event, got %d", len(syncIndexer.storedEvents))
	}

	storedEvent := syncIndexer.storedEvents[0]
	if len(storedEvent.BlockHashes) != 3 {
		t.Errorf("Expected 3 block hashes, got %d", len(storedEvent.BlockHashes))
	}
	if storedEvent.ModelName != "test-model" {
		t.Errorf("Expected model name 'test-model', got %s", storedEvent.ModelName)
	}
	if storedEvent.LoraID != 123 {
		t.Errorf("Expected LoraID 123, got %d", storedEvent.LoraID)
	}
	if storedEvent.SourcePod != "default/test-pod" {
		t.Errorf("Expected pod key 'default/test-pod', got %s", storedEvent.SourcePod)
	}
	if len(storedEvent.Tokens) != 2 {
		t.Errorf("Expected 2 token arrays, got %d", len(storedEvent.Tokens))
	}
}

// Test HandleEvent with BlockRemovedEvent
func TestHandleBlockRemovedEvent(t *testing.T) {
	syncIndexer := &mockSyncIndexerWithErrors{}
	syncProvider := &mockSyncProvider{
		indexer: syncIndexer,
	}

	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    456,
	}

	event := &kvcache.BlockRemovedEvent{
		BlockHashes: []int64{2001, 2002},
	}

	err := handler.HandleEvent(event)
	if err != nil {
		t.Errorf("HandleEvent failed: %v", err)
	}

	// Verify the event was processed
	if len(syncIndexer.removedEvents) != 1 {
		t.Fatalf("Expected 1 removed event, got %d", len(syncIndexer.removedEvents))
	}

	removedEvent := syncIndexer.removedEvents[0]
	if len(removedEvent.BlockHashes) != 2 {
		t.Errorf("Expected 2 block hashes, got %d", len(removedEvent.BlockHashes))
	}
	if removedEvent.ModelName != "test-model" {
		t.Errorf("Expected model name 'test-model', got %s", removedEvent.ModelName)
	}
}

// Test HandleEvent with AllBlocksClearedEvent.
// The engine wiped its whole prefix cache (e.g. /reset_prefix_cache, OOM reset,
// /sleep), so the pod must be purged from the cross-pod prefix index. Otherwise
// the prefix router keeps routing to a pod whose cache is now cold (#2287).
func TestHandleAllBlocksClearedEvent(t *testing.T) {
	// Rank 0's source is the pod key; rank 1's is its own.
	for _, source := range []string{"default/test-pod", "default/test-pod@dp1"} {
		t.Run(source, func(t *testing.T) {
			syncIndexer := &mockSyncIndexerWithErrors{}
			syncProvider := &mockSyncProvider{
				indexer: syncIndexer,
			}

			manager := &Manager{
				syncProvider: syncProvider,
				ctx:          context.Background(),
			}

			handler := &eventHandler{
				manager:   manager,
				podKey:    source,
				modelName: "test-model",
				loraID:    789,
			}

			event := &kvcache.AllBlocksClearedEvent{
				ModelName: "test-model",
			}

			err := handler.HandleEvent(event)
			if err != nil {
				t.Errorf("HandleEvent failed: %v", err)
			}

			// The rank's prefix entries must be removed exactly once, scoped to
			// the handler's model/lora/source, and the pod's other ranks kept.
			if len(syncIndexer.removePrefixCalls) != 0 {
				t.Errorf("Expected no pod-wide RemovePrefix call, got %v", syncIndexer.removePrefixCalls)
			}
			if len(syncIndexer.removeSourceCalls) != 1 {
				t.Fatalf("Expected 1 RemoveSource call, got %d", len(syncIndexer.removeSourceCalls))
			}
			call := syncIndexer.removeSourceCalls[0]
			if call.modelName != "test-model" {
				t.Errorf("Expected model name 'test-model', got %s", call.modelName)
			}
			if call.loraID != 789 {
				t.Errorf("Expected LoraID 789, got %d", call.loraID)
			}
			if call.podKey != source {
				t.Errorf("Expected source %q, got %s", source, call.podKey)
			}
		})
	}
}

// A temporary error fetching the sync indexer must be swallowed (no error
// returned, no RemoveSource call), matching the BlockStored/BlockRemoved paths.
func TestHandleAllBlocksClearedTemporaryError(t *testing.T) {
	syncIndexer := &mockSyncIndexerWithErrors{}
	syncProvider := &mockSyncProvider{
		indexer: syncIndexer,
		err:     ErrIndexerNotInitialized,
	}

	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    789,
	}

	err := handler.HandleEvent(&kvcache.AllBlocksClearedEvent{ModelName: "test-model"})
	if err != nil {
		t.Errorf("Expected nil on temporary error, got %v", err)
	}
	if len(syncIndexer.removeSourceCalls) != 0 {
		t.Errorf("Expected no RemoveSource calls on temporary error, got %d", len(syncIndexer.removeSourceCalls))
	}
}

// A RemoveSource failure must propagate so the subscriber can react.
func TestHandleAllBlocksClearedProcessingError(t *testing.T) {
	syncIndexer := &mockSyncIndexerWithErrors{
		removePrefixErr: errors.New("indexer down"),
	}
	syncProvider := &mockSyncProvider{
		indexer: syncIndexer,
	}

	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    789,
	}

	err := handler.HandleEvent(&kvcache.AllBlocksClearedEvent{ModelName: "test-model"})
	if err == nil {
		t.Error("Expected error to propagate from RemoveSource, got nil")
	}
}

// Test HandleEvent with unknown event type
func TestHandleUnknownEvent(t *testing.T) {
	manager := &Manager{
		ctx: context.Background(),
	}

	handler := &eventHandler{
		manager: manager,
	}

	// Create a mock unknown event
	type unknownEvent struct {
		kvcache.KVEvent
	}

	err := handler.HandleEvent(&unknownEvent{})
	if err != nil {
		t.Errorf("HandleEvent should not error on unknown event type: %v", err)
	}
}

// Test HandleEvent when manager is stopped
func TestHandleEventManagerStopped(t *testing.T) {
	manager := &Manager{
		stopped: true,
		ctx:     context.Background(),
	}

	handler := &eventHandler{
		manager: manager,
	}

	event := &kvcache.BlockStoredEvent{}
	err := handler.HandleEvent(event)

	if !errors.Is(err, ErrManagerStopped) {
		t.Errorf("Expected ErrManagerStopped, got: %v", err)
	}
}

// Test HandleEvent with temporary error
func TestHandleEventTemporaryError(t *testing.T) {
	syncProvider := &mockSyncProvider{
		err: ErrIndexerNotInitialized,
	}

	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    123,
	}

	event := &kvcache.BlockStoredEvent{
		BlockHashes: []int64{1001},
	}

	// Should not return error for temporary errors
	err := handler.HandleEvent(event)
	if err != nil {
		t.Errorf("HandleEvent should not fail on temporary error: %v", err)
	}
}

// Test HandleEvent with processing error
func TestHandleEventProcessingError(t *testing.T) {
	expectedErr := errors.New("processing failed")
	syncIndexer := &mockSyncIndexerWithErrors{
		blockStoredErr: expectedErr,
	}
	syncProvider := &mockSyncProvider{
		indexer: syncIndexer,
	}

	manager := &Manager{
		syncProvider: syncProvider,
		ctx:          context.Background(),
	}

	handler := &eventHandler{
		manager:   manager,
		podKey:    "default/test-pod",
		modelName: "test-model",
		loraID:    123,
	}

	event := &kvcache.BlockStoredEvent{
		BlockHashes: []int64{1001},
	}

	err := handler.HandleEvent(event)
	if err == nil {
		t.Error("Expected error from processing")
	}
	if !errors.Is(err, expectedErr) {
		t.Errorf("Expected %v, got %v", expectedErr, err)
	}
}

// Test binary encoding is correct
func TestBinaryEncoding(t *testing.T) {
	// Test that our encoding matches the expected format
	tokenID := int32(12345)
	bytes := make([]byte, 4)
	binary.BigEndian.PutUint32(bytes, uint32(tokenID))

	expected := []byte{0, 0, 48, 57}
	for i := range bytes {
		if bytes[i] != expected[i] {
			t.Errorf("Byte %d: expected %d, got %d", i, expected[i], bytes[i])
		}
	}
}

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

// The index keeps blocks the engine keyed by an image, cache_salt or prompt
// embeds apart, so the handler hands it each block's extra keys.
func TestHandlerForwardsExtraKeys(t *testing.T) {
	handler, syncIndexer := newTierTestHandler()
	extraKeys := [][]interface{}{nil, {"tenant-a"}}

	require.NoError(t, handler.HandleEvent(&kvcache.BlockStoredEvent{
		BlockHashes: []int64{1, 2},
		TokenIDs:    [][]byte{int32SliceToBytes([]int32{1}), int32SliceToBytes([]int32{2})},
		ExtraKeys:   extraKeys,
	}))

	require.Len(t, syncIndexer.storedEvents, 1)
	assert.Equal(t, extraKeys, syncIndexer.storedEvents[0].ExtraKeys)
}
