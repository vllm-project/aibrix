//go:build zmq

// Copyright 2025 The AIBrix Authors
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

package kvcache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	zmq "github.com/pebbe/zmq4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockEventHandler implements EventHandler for testing
type MockEventHandler struct {
	mu           sync.Mutex
	events       []KVEvent
	handleErrors map[int]error // Map of call index to error
	handleDelay  time.Duration
	callCount    int
}

func NewMockEventHandler() *MockEventHandler {
	return &MockEventHandler{
		events:       []KVEvent{},
		handleErrors: make(map[int]error),
		callCount:    0,
	}
}

func (m *MockEventHandler) HandleEvent(event KVEvent) error {
	if m.handleDelay > 0 {
		time.Sleep(m.handleDelay)
	}

	m.mu.Lock()
	callIndex := m.callCount
	m.callCount++
	err, hasError := m.handleErrors[callIndex]

	if !hasError {
		// Only add event if no error is configured
		m.events = append(m.events, event)
	}
	m.mu.Unlock()

	if hasError {
		return err
	}
	return nil
}

func (m *MockEventHandler) GetEvents() []KVEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := make([]KVEvent, len(m.events))
	copy(events, m.events)
	return events
}

func (m *MockEventHandler) SetHandleError(callIndex int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handleErrors[callIndex] = err
}

func TestZMQClientConfig(t *testing.T) {
	config := DefaultZMQClientConfig("test-pod", "10.0.0.1", "test-model")

	assert.Equal(t, "test-pod", config.PodKey)
	assert.Equal(t, "10.0.0.1", config.PodIP)
	assert.Equal(t, "test-model", config.ModelName)
	assert.Equal(t, DefaultPubPort, config.PubPort)
	assert.Equal(t, DefaultRouterPort, config.RouterPort)
	assert.Equal(t, DefaultPollTimeout, config.PollTimeout)
	assert.Equal(t, DefaultReplayTimeout, config.ReplayTimeout)
	assert.Equal(t, DefaultReconnectInterval, config.ReconnectDelay)
}

func TestNewZMQClient(t *testing.T) {
	config := DefaultZMQClientConfig("test-pod", "10.0.0.1", "test-model")
	handler := NewMockEventHandler()

	client := NewZMQClient(config, handler)

	assert.NotNil(t, client)
	assert.Equal(t, config, client.config)
	assert.Equal(t, handler, client.eventHandler)
	assert.Equal(t, int64(-1), client.lastSeq)
	assert.False(t, client.connected)
	assert.NotNil(t, client.ctx)
	assert.NotNil(t, client.cancel)
	assert.NotNil(t, client.metrics)
}

func TestZMQClientLifecycle(t *testing.T) {
	config := DefaultZMQClientConfig("test-pod", "10.0.0.1", "test-model")
	handler := NewMockEventHandler()

	client := NewZMQClient(config, handler)

	// Test initial state
	assert.False(t, client.IsConnected())
	assert.Equal(t, int64(-1), client.GetLastSequence())

	// Test Stop without Start
	client.Stop()

	// Verify clean shutdown
	select {
	case <-client.ctx.Done():
		// Context should be cancelled
	default:
		t.Fatal("Context should be cancelled after Stop")
	}
}

func TestZMQClientReconnectDelay(t *testing.T) {
	config := DefaultZMQClientConfig("test-pod", "10.0.0.1", "test-model")
	config.ReconnectDelay = 100 * time.Millisecond
	handler := NewMockEventHandler()

	client := NewZMQClient(config, handler)

	// Test exponential backoff
	assert.Equal(t, config.ReconnectDelay, client.reconnectDelay)

	// Simulate failed reconnection
	client.mu.Lock()
	client.reconnectDelay = time.Duration(float64(client.reconnectDelay) * ReconnectBackoffFactor)
	client.mu.Unlock()

	assert.Equal(t, 200*time.Millisecond, client.reconnectDelay)

	// Test max reconnect interval
	client.mu.Lock()
	client.reconnectDelay = MaxReconnectInterval * 2
	if client.reconnectDelay > MaxReconnectInterval {
		client.reconnectDelay = MaxReconnectInterval
	}
	client.mu.Unlock()

	assert.Equal(t, MaxReconnectInterval, client.reconnectDelay)
}

// TestMockZMQPublisher tests with a mock ZMQ publisher
func TestMockZMQPublisher(t *testing.T) {
	// Skip if ZMQ is not available
	ctx, err := zmq.NewContext()
	if err != nil {
		t.Skip("ZMQ not available:", err)
	}
	defer func() { _ = ctx.Term() }()

	// Create mock publisher
	publisher, err := zmq.NewSocket(zmq.PUB)
	require.NoError(t, err)
	defer func() { _ = publisher.Close() }()

	// Enable IPv6 for dual-stack support
	err = publisher.SetIpv6(true)
	require.NoError(t, err)

	err = publisher.Bind("tcp://127.0.0.1:5557")
	require.NoError(t, err)

	// Allow time for binding
	time.Sleep(100 * time.Millisecond)

	// Create client
	config := DefaultZMQClientConfig("test-pod", "127.0.0.1", "test-model")
	config.PollTimeout = 50 * time.Millisecond
	handler := NewMockEventHandler()
	client := NewZMQClient(config, handler)

	// Connect should work
	require.NoError(t, client.Connect())
	assert.True(t, client.IsConnected())

	// Prepare test event
	now := time.Now().UTC().Truncate(time.Second)
	testEvent := &BlockStoredEvent{
		Type:        EventTypeBlockStored,
		BlockHashes: []int64{123, 456},
		TokenIDs: [][]byte{
			tokenIDsToBytes([]uint32{1, 2}),
			tokenIDsToBytes([]uint32{3, 4}),
		},
	}

	testBatch := &EventBatch{
		Timestamp: now,
		Events:    []KVEvent{testEvent},
	}

	// Encode batch
	payload, err := EncodeEventBatch(testBatch)
	require.NoError(t, err)

	// Start client before publishing to avoid race condition
	require.NoError(t, client.Start())

	// Wait for client to start consuming
	time.Sleep(100 * time.Millisecond)

	// Publish message after client has started
	seq := make([]byte, 8)
	binary.BigEndian.PutUint64(seq, 0)
	_, err = publisher.SendBytes([]byte("test-topic"), zmq.SNDMORE)
	require.NoError(t, err)
	_, err = publisher.SendBytes(seq, zmq.SNDMORE)
	require.NoError(t, err)
	_, err = publisher.SendBytes(payload, 0)
	require.NoError(t, err)

	// Wait for event to be processed
	time.Sleep(200 * time.Millisecond)

	// Stop client
	client.Stop()

	// Check received events
	events := handler.GetEvents()
	require.Len(t, events, 1, "expected exactly one event")

	receivedEvent, ok := events[0].(*BlockStoredEvent)
	require.True(t, ok, "event type mismatch")

	fmt.Println("Type:", receivedEvent.Type)
	fmt.Println("BlockHashes:", receivedEvent.BlockHashes)
	fmt.Println("TokenIDs:", receivedEvent.TokenIDs)
	fmt.Println("Timestamp:", receivedEvent.Timestamp)

	assert.Equal(t, testEvent.Type, receivedEvent.Type)
	assert.Equal(t, testEvent.BlockHashes, receivedEvent.BlockHashes)
	assert.Equal(t, testEvent.TokenIDs, receivedEvent.TokenIDs)
	assert.Equal(t, now, receivedEvent.Timestamp)
	assert.Equal(t, "test-model", receivedEvent.ModelName)
	assert.Equal(t, "test-pod", receivedEvent.PodName)
}

func TestMetricsTracking(t *testing.T) {
	config := DefaultZMQClientConfig("test-metrics-pod", "10.0.0.1", "test-model")
	handler := NewMockEventHandler()

	client := NewZMQClient(config, handler)

	// Test connection metrics
	client.mu.Lock()
	client.connected = true
	client.mu.Unlock()
	client.metrics.IncrementConnectionCount()

	// Test disconnection metrics
	client.markDisconnected()
	assert.False(t, client.IsConnected())

	// Test event metrics
	client.metrics.IncrementEventCount(string(EventTypeBlockStored))
	client.metrics.RecordEventProcessingLatency(1 * time.Millisecond)

	// Test error metrics
	client.metrics.IncrementErrorCount("test_error")

	// Test missed events
	client.metrics.IncrementMissedEvents(5)

	// Cleanup metrics
	client.metrics.Delete()
}

func TestEventHandlerErrors(t *testing.T) {
	handler := NewMockEventHandler()

	// Configure error for the first call (when events array is empty)
	handler.SetHandleError(0, errors.New("test error"))

	event := &BlockStoredEvent{
		Type:      EventTypeBlockStored,
		Timestamp: time.Now(),
	}

	// First event should return error
	err := handler.HandleEvent(event)
	assert.Error(t, err)
	assert.Equal(t, "test error", err.Error())

	// Check that event was NOT added due to error
	events := handler.GetEvents()
	assert.Len(t, events, 0)

	// Second event should succeed (no error configured for index 0 when events is still empty)
	// The index is still 0 because no events were added
	err = handler.HandleEvent(event)
	assert.NoError(t, err)

	events = handler.GetEvents()
	assert.Len(t, events, 1)
}

// TestZMQClientEventProcessingFull tests complete event processing flow
func TestZMQClientEventProcessingFull(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25557, 25558)
	defer publisher.Close()

	// Give publisher time to bind
	time.Sleep(100 * time.Millisecond)

	handler := NewMockEventHandler()
	config := &ZMQClientConfig{
		PodKey:         "test-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        25557,
		RouterPort:     25558,
		PollTimeout:    100 * time.Millisecond,
		ReplayTimeout:  1 * time.Second,
		ReconnectDelay: 100 * time.Millisecond,
	}
	client := NewZMQClient(config, handler)
	defer client.Stop()

	// Start client
	err := client.Start()
	require.NoError(t, err)

	// Give client time to connect and request replay
	time.Sleep(200 * time.Millisecond)

	// Test various event types
	parentHash := int64(9999)
	events := []KVEvent{
		&BlockStoredEvent{
			Type:        EventTypeBlockStored,
			BlockHashes: []int64{1234, 5678},
			TokenIDs: [][]byte{
				tokenIDsToBytes([]uint32{1, 2, 3}),
				tokenIDsToBytes([]uint32{4, 5, 6}),
			},
			ParentBlockHash: &parentHash,
		},
		&BlockRemovedEvent{
			Type:        EventTypeBlockRemoved,
			BlockHashes: []int64{1234},
		},
		&AllBlocksClearedEvent{
			Type: EventTypeAllCleared,
		},
	}

	// Publish events
	for _, event := range events {
		err = publisher.PublishEvent(event)
		require.NoError(t, err)
		time.Sleep(50 * time.Millisecond)
	}

	// Wait for processing
	time.Sleep(300 * time.Millisecond)

	// Verify all events were received
	receivedEvents := handler.GetEvents()
	assert.Len(t, receivedEvents, 3)

	// Verify pod name was set on all events
	for _, event := range receivedEvents {
		switch e := event.(type) {
		case *BlockStoredEvent:
			assert.Equal(t, []int64{1234, 5678}, e.BlockHashes)
			assert.Equal(t, parentHash, *e.ParentBlockHash)
			assert.Equal(t, "test-pod", e.PodName)
		case *BlockRemovedEvent:
			assert.Equal(t, "test-pod", e.PodName)
			assert.Equal(t, []int64{1234}, e.BlockHashes)
		case *AllBlocksClearedEvent:
			assert.Equal(t, "test-pod", e.PodName)
		}
	}
}

// TestZMQClientReconnectionFlow tests complete reconnection flow
func TestZMQClientReconnectionFlow(t *testing.T) {
	skipIfZMQUnavailable(t)

	// Start publisher
	publisher := createMockPublisher(t, 25559, 25560)

	handler := NewMockEventHandler()
	config := &ZMQClientConfig{
		PodKey:         "test-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        25559,
		RouterPort:     25560,
		PollTimeout:    100 * time.Millisecond,
		ReplayTimeout:  1 * time.Second,
		ReconnectDelay: 100 * time.Millisecond,
	}
	client := NewZMQClient(config, handler)
	defer client.Stop()

	// Start client
	err := client.Start()
	require.NoError(t, err)

	// Give client time to connect
	time.Sleep(200 * time.Millisecond)
	assert.True(t, client.IsConnected())

	// Publish first event
	testEvent1 := &BlockStoredEvent{
		Type:        EventTypeBlockStored,
		BlockHashes: []int64{1000},
		TokenIDs: [][]byte{
			tokenIDsToBytes([]uint32{10}),
		},
	}
	err = publisher.PublishEvent(testEvent1)
	require.NoError(t, err)

	// Wait for processing
	time.Sleep(200 * time.Millisecond)

	// Stop publisher to simulate connection loss
	publisher.Close()
	time.Sleep(100 * time.Millisecond)

	// Client should detect disconnection
	time.Sleep(500 * time.Millisecond)

	// Restart publisher
	publisher = createMockPublisher(t, 25559, 25560)
	defer publisher.Close()

	// Wait for reconnection
	time.Sleep(1 * time.Second)

	// Should be reconnected
	assert.True(t, client.IsConnected())

	// Publish second event
	testEvent2 := &BlockRemovedEvent{
		Type:        EventTypeBlockRemoved,
		BlockHashes: []int64{1000},
	}
	err = publisher.PublishEvent(testEvent2)
	require.NoError(t, err)

	// Wait for processing
	time.Sleep(300 * time.Millisecond)

	// The restarted publisher reuses sequence 0, so the client clears the old
	// pod view before applying the new event.
	events := handler.GetEvents()
	require.Len(t, events, 3)
	_, cleared := events[1].(*AllBlocksClearedEvent)
	assert.True(t, cleared, "a publisher restart must clear the stale pod view")
	_, stored := events[2].(*BlockRemovedEvent)
	assert.True(t, stored)
}

// TestZMQClientBuffersOutOfOrderBatches checks that a batch ahead of the next
// expected sequence is held, not applied, until the gap is filled.
func TestZMQClientBuffersOutOfOrderBatches(t *testing.T) {
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), false)
		require.NoError(t, err)
	}

	apply(0, 100)
	apply(2, 300) // held: sequence 1 is missing
	require.Equal(t, int64(0), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 1)

	apply(1, 200) // fills the gap and drains the held batch in order
	require.Equal(t, int64(2), client.GetLastSequence())

	events := handler.GetEvents()
	require.Len(t, events, 3)
	assert.Equal(t, []int64{100}, events[0].(*BlockStoredEvent).BlockHashes)
	assert.Equal(t, []int64{200}, events[1].(*BlockStoredEvent).BlockHashes)
	assert.Equal(t, []int64{300}, events[2].(*BlockStoredEvent).BlockHashes)
}

// TestZMQClientResetsViewWhenPendingOverflows checks the bound on held
// batches: when the gap outgrows it, the untrusted view is cleared and the
// stream continues from the newest batch instead of stalling.
func TestZMQClientResetsViewWhenPendingOverflows(t *testing.T) {
	oldLimit := maxPendingBatches
	maxPendingBatches = 2
	defer func() { maxPendingBatches = oldLimit }()

	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), false)
		require.NoError(t, err)
	}

	apply(0, 100)
	apply(2, 300)
	apply(3, 400)
	apply(4, 500) // the buffer is full now: clear and continue from 4
	require.Equal(t, int64(4), client.GetLastSequence())

	events := handler.GetEvents()
	require.Len(t, events, 3)
	_, cleared := events[1].(*AllBlocksClearedEvent)
	assert.True(t, cleared, "an overflowing gap must clear the stale view")
	assert.Equal(t, []int64{500}, events[2].(*BlockStoredEvent).BlockHashes)
}

// TestZMQClientDropsStaleReplayBatch checks a replayed batch at sequence 0 is
// dropped as stale instead of being mistaken for a publisher restart.
func TestZMQClientDropsStaleReplayBatch(t *testing.T) {
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64, replay bool) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), replay)
		require.NoError(t, err)
	}

	apply(0, 100, false)
	apply(1, 200, false)
	apply(0, 999, true) // a replay must not restart the sequence space
	require.Equal(t, int64(1), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 2)
}

// TestZMQClientSequenceHandling tests sequence number tracking and gap detection
func TestZMQClientSequenceHandling(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25561, 25562)
	defer publisher.Close()

	// Give publisher time to bind
	time.Sleep(100 * time.Millisecond)

	handler := NewMockEventHandler()
	config := &ZMQClientConfig{
		PodKey:         "test-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        25561,
		RouterPort:     25562,
		PollTimeout:    100 * time.Millisecond,
		ReplayTimeout:  1 * time.Second,
		ReconnectDelay: 100 * time.Millisecond,
	}
	client := NewZMQClient(config, handler)
	defer client.Stop()

	// Start client
	err := client.Start()
	require.NoError(t, err)

	// Give client time to connect
	time.Sleep(200 * time.Millisecond)

	// Publish events with gaps in sequence
	for i := 0; i < 10; i++ {
		if i == 5 || i == 6 {
			// Skip sequences 5 and 6 to create a gap
			publisher.mu.Lock()
			publisher.sequence++
			publisher.mu.Unlock()
			continue
		}

		testEvent := &BlockStoredEvent{
			Type:        EventTypeBlockStored,
			BlockHashes: []int64{int64(i * 100)},
			TokenIDs: [][]byte{
				tokenIDsToBytes([]uint32{uint32(i)}),
			},
		}
		err = publisher.PublishEvent(testEvent)
		require.NoError(t, err)
		time.Sleep(50 * time.Millisecond)
	}

	// Wait for processing
	time.Sleep(300 * time.Millisecond)

	// The skipped sequences cannot be replayed, so the client drops the
	// untrusted view and continues from the first buffered batch. It receives
	// the 5 batches before the gap, one clear, and the 3 batches after it.
	events := handler.GetEvents()
	require.Len(t, events, 9)
	_, cleared := events[5].(*AllBlocksClearedEvent)
	assert.True(t, cleared, "an unrecoverable gap must clear the stale view")

	// Verify sequence tracking.
	lastSeq := client.GetLastSequence()
	assert.Equal(t, int64(9), lastSeq)
}

// TestZMQClientStartAppliesReplayedBatches tests that a client that subscribes
// after the engine has published batches gets them from the initial replay
func TestZMQClientStartAppliesReplayedBatches(t *testing.T) {
	skipIfZMQUnavailable(t)

	tests := []struct {
		name         string
		pubPort      int
		routerPort   int
		withoutTopic bool
	}{
		{name: "vLLM v0.26+ framing", pubPort: 25581, routerPort: 25582},
		{name: "vLLM v0.25 and earlier framing", pubPort: 25583, routerPort: 25584, withoutTopic: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := createMockPublisher(t, tt.pubPort, tt.routerPort)
			defer publisher.Close()
			publisher.mu.Lock()
			publisher.replayWithoutTopic = tt.withoutTopic
			publisher.mu.Unlock()

			// Published before the client connects, so they only reach it by replay
			publishBlockStored(t, publisher, 100, 200, 300)

			client, handler := newReplayTestClient(tt.pubPort, tt.routerPort, time.Second)
			defer client.Stop()

			// Start returns without waiting for the replay from seq 0, which
			// runs in the background
			require.NoError(t, client.Start())
			client.replayWg.Wait()

			assert.Equal(t, []int64{100, 200, 300}, storedHashes(handler))
			assert.Equal(t, int64(2), client.GetLastSequence())
			requireNoPendingReplayFrames(t, client)
		})
	}
}

// TestZMQClientReplaySkipsAppliedBatches tests that replayed batches at or
// below lastSeq are not applied again
func TestZMQClientReplaySkipsAppliedBatches(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25585, 25586)
	defer publisher.Close()
	publishBlockStored(t, publisher, 100, 200, 300)

	client, handler := newReplayTestClient(25585, 25586, time.Second)
	defer client.Stop()
	require.NoError(t, client.Connect())

	client.mu.Lock()
	client.lastSeq = 1
	client.mu.Unlock()

	_, replayErr := client.requestReplay(0)
	require.NoError(t, replayErr)

	assert.Equal(t, []int64{300}, storedHashes(handler))
	assert.Equal(t, int64(2), client.GetLastSequence())
	requireNoPendingReplayFrames(t, client)
}

// TestZMQClientReplayEndMarkerOnly tests a replay with nothing to resend
func TestZMQClientReplayEndMarkerOnly(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25587, 25588)
	defer publisher.Close()

	client, handler := newReplayTestClient(25587, 25588, time.Second)
	defer client.Stop()
	require.NoError(t, client.Connect())

	_, replayErr := client.requestReplay(0)
	require.NoError(t, replayErr)

	assert.Empty(t, handler.GetEvents())
	assert.Equal(t, int64(-1), client.GetLastSequence())
	requireNoPendingReplayFrames(t, client)
}

// TestZMQClientReplayTimeoutRecreatesSocket tests that a reply cut off by
// ReplayTimeout keeps the batches applied so far, and that its late frames are
// not read as the reply to the next request
func TestZMQClientReplayTimeoutRecreatesSocket(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25589, 25590)
	defer publisher.Close()
	publishBlockStored(t, publisher, 100, 200, 300)

	// Hold the first reply after its first batch until the client gave up
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseReply := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseReply()
	stalled := false
	publisher.mu.Lock()
	publisher.beforeReplayBatch = func(n int) {
		if n == 1 && !stalled {
			stalled = true
			<-release
		}
	}
	publisher.mu.Unlock()

	client, handler := newReplayTestClient(25589, 25590, 500*time.Millisecond)
	defer client.Stop()
	require.NoError(t, client.Connect())
	firstSocket := replaySocketOf(client)

	_, err := client.requestReplay(0)
	require.Error(t, err, "requestReplay returned before the end of the replay")
	assert.Contains(t, err.Error(), "timed out")
	assert.Equal(t, []int64{100}, storedHashes(handler), "the batch received before the timeout stays applied")
	assert.Equal(t, int64(0), client.GetLastSequence())
	assert.NotSame(t, firstSocket, replaySocketOf(client), "replay socket was not recreated after the timeout")

	// The rest of the first reply now goes to the closed socket
	releaseReply()

	_, replayErr := client.requestReplay(client.GetLastSequence() + 1)
	require.NoError(t, replayErr)
	assert.Equal(t, []int64{100, 200, 300}, storedHashes(handler))
	assert.Equal(t, int64(2), client.GetLastSequence())
	requireNoPendingReplayFrames(t, client)
}

// TestZMQClientReplayAfterFailedSocketRecreate tests that a replay socket
// that could not be recreated after a timeout does not stop replay: the next
// replay opens it again, and if that fails too, the gap fails open and the
// view is cleared, as after a replay that cannot fill the gap (#3363)
func TestZMQClientReplayAfterFailedSocketRecreate(t *testing.T) {
	skipIfZMQUnavailable(t)

	tests := []struct {
		name        string
		pubPort     int
		routerPort  int
		reopenFails bool
		want        []string
		// the timed-out replay, plus the failed reopen if there is one
		replayFailures float64
	}{
		{
			name:           "reopen fails: the gap fails open",
			pubPort:        25831,
			routerPort:     25832,
			reopenFails:    true,
			want:           []string{"stored 100", "cleared", "stored 300"},
			replayFailures: 2,
		},
		{
			name:           "reopen works: the gap is replayed",
			pubPort:        25833,
			routerPort:     25834,
			want:           []string{"stored 100", "stored 200", "stored 300"},
			replayFailures: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := createMockPublisher(t, tt.pubPort, tt.routerPort)
			defer publisher.Close()
			publishBlockStored(t, publisher, 100, 200, 300)

			// Hold the first reply until the client gave up on it
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseReply := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseReply()
			held := false
			publisher.mu.Lock()
			publisher.beforeReplayBatch = func(int) {
				if !held {
					held = true
					<-release
				}
			}
			publisher.mu.Unlock()

			client, handler := newReplayTestClient(tt.pubPort, tt.routerPort, 200*time.Millisecond)
			defer client.Stop()
			failures := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_replay_failures_total"}, []string{"pod"})
			client.metrics = &ZMQClientMetrics{
				podKey:         client.config.PodKey,
				replayFailures: failures.WithLabelValues(client.config.PodKey),
			}
			require.NoError(t, client.Connect())

			// From here on a new replay socket cannot be opened, as when
			// zmq.NewSocket fails for lack of file descriptors
			client.mu.Lock()
			client.config.RouterPort = -1
			client.mu.Unlock()
			if socket, err := client.newReplaySocket(); err == nil {
				_ = socket.Close()
				t.Fatal("this libzmq accepts port -1, so the recreate cannot be made to fail this way")
			}

			_, ran, err := client.runReplay(0)
			require.True(t, ran)
			require.ErrorContains(t, err, "timed out")
			require.Nil(t, replaySocketOf(client), "the replay socket was recreated on an invalid port")
			require.True(t, client.IsConnected())
			releaseReply()

			if !tt.reopenFails {
				client.mu.Lock()
				client.config.RouterPort = tt.routerPort
				client.mu.Unlock()
			}

			// A gap: batch 0 is applied, live batch 2 arrives before batch 1
			_, err = client.applyEventBatch(0, encodeBlockStored(t, 100), true)
			require.NoError(t, err)
			_, err = client.applyEventBatch(2, encodeBlockStored(t, 300), false)
			require.NoError(t, err)
			client.replayWg.Wait()

			var got []string
			for _, event := range handler.GetEvents() {
				switch e := event.(type) {
				case *BlockStoredEvent:
					got = append(got, fmt.Sprintf("stored %d", e.BlockHashes[0]))
				case *AllBlocksClearedEvent:
					got = append(got, "cleared")
				}
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, int64(2), client.GetLastSequence(), "the gap was neither replayed nor failed open")
			client.applyMu.Lock()
			assert.Empty(t, client.pending)
			client.applyMu.Unlock()
			if tt.reopenFails {
				assert.Nil(t, replaySocketOf(client))
			} else {
				requireNoPendingReplayFrames(t, client)
			}
			replayFailures, err := getMetricValue(failures, client.config.PodKey)
			require.NoError(t, err)
			assert.Equal(t, tt.replayFailures, replayFailures, "replay failures counted")
		})
	}
}

// TestZMQClientNoReplaySocketReopenWhileStopping tests that a stopping client
// does not reopen a lost replay socket, which Stop would close right after
func TestZMQClientNoReplaySocketReopenWhileStopping(t *testing.T) {
	skipIfZMQUnavailable(t)

	client, _ := newReplayTestClient(25835, 25836, 200*time.Millisecond)
	defer client.Stop()
	require.NoError(t, client.Connect())

	// Connected, the replay socket lost in a failed recreate, and Stop
	// already called
	client.mu.Lock()
	socket := client.replaySocket
	client.replaySocket = nil
	client.stopped = true
	client.mu.Unlock()
	require.NoError(t, socket.Close())

	_, ran, err := client.runReplay(0)
	assert.False(t, ran)
	assert.NoError(t, err)
	assert.Nil(t, replaySocketOf(client), "the replay socket was reopened while stopping")
}

// TestZMQClientReplayRejectsMalformedReply tests that a malformed replay
// message fails the replay without applying it or anything after it
func TestZMQClientReplayRejectsMalformedReply(t *testing.T) {
	skipIfZMQUnavailable(t)

	end := replayMessage(mockReplayEndSeq, []byte{})
	tests := []struct {
		name        string
		routerPort  int
		reply       [][][]byte
		wantHashes  []int64
		wantLastSeq int64
	}{
		{
			name:       "undecodable payload",
			routerPort: 25591,
			reply: [][][]byte{
				replayMessage(0, encodeBlockStored(t, 100)),
				replayMessage(1, []byte{0xc1}), // 0xc1 is never used in msgpack
				replayMessage(2, encodeBlockStored(t, 300)),
				end,
			},
			wantHashes:  []int64{100},
			wantLastSeq: 0,
		},
		{
			name:        "too few frames",
			routerPort:  25592,
			reply:       [][][]byte{{{}, encodeSeq(1)}, end},
			wantLastSeq: -1,
		},
		{
			name:        "short sequence frame",
			routerPort:  25593,
			reply:       [][][]byte{{{}, {}, {0, 0, 0, 1}, encodeBlockStored(t, 100)}, end},
			wantLastSeq: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveReplayOnce(t, tt.routerPort, tt.reply...)

			client, handler := newReplayTestClient(25599, tt.routerPort, time.Second)
			defer client.Stop()
			require.NoError(t, client.Connect())
			firstSocket := replaySocketOf(client)

			_, err := client.requestReplay(0)
			require.Error(t, err, "malformed replay reply was accepted")
			assert.Equal(t, tt.wantHashes, storedHashes(handler))
			assert.Equal(t, tt.wantLastSeq, client.GetLastSequence())
			assert.NotSame(t, firstSocket, replaySocketOf(client), "replay socket was not recreated after the error")
		})
	}
}

// Match vLLM's ZmqEventPublisher: the default buffer_steps and END_SEQ
const (
	mockReplayBufferSteps       = 10000
	mockReplayEndSeq      int64 = -1
)

// Mock publisher helper implementation
type mockPublisher struct {
	ctx      context.Context
	cancel   context.CancelFunc
	pubSock  *zmq.Socket
	repSock  *zmq.Socket
	sequence int64
	// buffer holds the published batches for replay, oldest first
	buffer []bufferedBatch
	// replayWithoutTopic makes replay replies use the framing of vLLM v0.25
	// and earlier, which had no topic frame
	replayWithoutTopic bool
	// beforeReplayBatch, if set, runs before each batch of a replay reply is
	// sent; n is the number of batches already sent in that reply
	beforeReplayBatch func(n int)
	// replayDone is closed when handleReplay returns
	replayDone chan struct{}
	mu         sync.Mutex
}

type bufferedBatch struct {
	seq     int64
	payload []byte
}

func createMockPublisher(t testing.TB, pubPort, repPort int) *mockPublisher {
	ctx, cancel := context.WithCancel(context.Background())

	// Create PUB socket
	pubSock, err := zmq.NewSocket(zmq.PUB)
	require.NoError(t, err)

	// Enable IPv6 for dual-stack support
	err = pubSock.SetIpv6(true)
	require.NoError(t, err)

	// Use IPv6 wildcard :: which also listens on IPv4
	err = pubSock.Bind(formatZMQBindEndpoint("::", pubPort))
	require.NoError(t, err)

	// Create ROUTER socket for replay
	repSock, err := zmq.NewSocket(zmq.ROUTER)
	require.NoError(t, err)

	// Enable IPv6 for dual-stack support
	err = repSock.SetIpv6(true)
	require.NoError(t, err)

	// Use IPv6 wildcard :: which also listens on IPv4
	err = repSock.Bind(formatZMQBindEndpoint("::", repPort))
	require.NoError(t, err)

	mp := &mockPublisher{
		ctx:        ctx,
		cancel:     cancel,
		pubSock:    pubSock,
		repSock:    repSock,
		replayDone: make(chan struct{}),
	}

	// Start replay handler
	go mp.handleReplay()

	return mp
}

func (mp *mockPublisher) PublishEvent(event KVEvent) error {
	// Encode event
	batch := &EventBatch{Events: []KVEvent{event}}
	data, err := EncodeEventBatch(batch)
	if err != nil {
		return err
	}

	// Send multipart message
	mp.mu.Lock()
	seq := mp.sequence
	mp.sequence++
	mp.mu.Unlock()

	seqBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(seqBytes, uint64(seq))

	_, err = mp.pubSock.SendMessage("", seqBytes, data)

	mp.mu.Lock()
	mp.buffer = append(mp.buffer, bufferedBatch{seq: seq, payload: data})
	if len(mp.buffer) > mockReplayBufferSteps {
		mp.buffer = mp.buffer[1:]
	}
	mp.mu.Unlock()
	return err
}

func (mp *mockPublisher) Close() {
	mp.cancel()
	// ZMQ sockets are not thread safe: let handleReplay stop using repSock
	// before it is closed
	<-mp.replayDone
	_ = mp.pubSock.Close()
	_ = mp.repSock.Close()
}

func (mp *mockPublisher) handleReplay() {
	defer close(mp.replayDone)
	for {
		select {
		case <-mp.ctx.Done():
			return
		default:
			// Handle replay requests with non-blocking receive
			msg, err := mp.repSock.RecvMessageBytes(zmq.DONTWAIT)
			if err != nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}

			mp.serviceReplay(msg)
		}
	}
}

// serviceReplay answers a replay request the way vLLM's
// ZmqEventPublisher._service_replay (vllm/distributed/kv_events.py) does: one
// [identity, "", topic, seq, payload] message per buffered batch with
// seq >= the requested start, then [identity, "", "", END_SEQ, ""]. vLLM v0.25
// and earlier sent the same messages without the topic frame.
func (mp *mockPublisher) serviceReplay(frame [][]byte) {
	if len(frame) != 3 {
		// vLLM logs "Invalid replay request" and sends nothing
		return
	}
	clientID := frame[0]
	startSeq := int64(binary.BigEndian.Uint64(frame[2]))

	mp.mu.Lock()
	buffer := append([]bufferedBatch(nil), mp.buffer...)
	hook := mp.beforeReplayBatch
	withoutTopic := mp.replayWithoutTopic
	mp.mu.Unlock()

	// The mock publishes with an empty topic, so the topic frame is empty
	send := func(seq int64, payload []byte) {
		if withoutTopic {
			_, _ = mp.repSock.SendMessage(clientID, []byte{}, encodeSeq(seq), payload)
		} else {
			_, _ = mp.repSock.SendMessage(clientID, []byte{}, []byte{}, encodeSeq(seq), payload)
		}
	}

	sent := 0
	for _, b := range buffer {
		if b.seq >= startSeq {
			if hook != nil {
				hook(sent)
			}
			send(b.seq, b.payload)
			sent++
		}
	}
	send(mockReplayEndSeq, []byte{})
}

func encodeSeq(seq int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(seq))
	return b
}

// replayMessage is one message of a vLLM replay reply as the DEALER receives
// it: [empty_delimiter, topic, sequence, payload]
func replayMessage(seq int64, payload []byte) [][]byte {
	return [][]byte{{}, {}, encodeSeq(seq), payload}
}

// serveReplayOnce binds a ROUTER that answers the first replay request with
// the given messages, for replies the mock publisher does not produce
func serveReplayOnce(t *testing.T, port int, messages ...[][]byte) {
	t.Helper()

	sock, err := zmq.NewSocket(zmq.ROUTER)
	require.NoError(t, err)
	require.NoError(t, sock.SetIpv6(true))
	require.NoError(t, sock.Bind(formatZMQBindEndpoint("::", port)))

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sock.SetRcvtimeo(5 * time.Second)
		request, err := sock.RecvMessageBytes(0)
		if err != nil {
			return
		}
		for _, message := range messages {
			_, _ = sock.SendMessage(request[0], message)
		}
	}()
	t.Cleanup(func() {
		<-done
		_ = sock.Close()
	})
}

func newReplayTestClient(pubPort, routerPort int, replayTimeout time.Duration) (*ZMQClient, *MockEventHandler) {
	handler := NewMockEventHandler()
	config := &ZMQClientConfig{
		PodKey:         "test-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        pubPort,
		RouterPort:     routerPort,
		PollTimeout:    100 * time.Millisecond,
		ReplayTimeout:  replayTimeout,
		ReconnectDelay: 100 * time.Millisecond,
	}
	return NewZMQClient(config, handler), handler
}

func blockStoredEvent(hash int64) *BlockStoredEvent {
	return &BlockStoredEvent{
		Type:        EventTypeBlockStored,
		BlockHashes: []int64{hash},
		TokenIDs:    [][]byte{tokenIDsToBytes([]uint32{uint32(hash)})},
	}
}

func encodeBlockStored(t *testing.T, hash int64) []byte {
	payload, err := EncodeEventBatch(&EventBatch{Events: []KVEvent{blockStoredEvent(hash)}})
	require.NoError(t, err)
	return payload
}

// publishBlockStored publishes one batch per hash, with seq 0, 1, ...
func publishBlockStored(t *testing.T, publisher *mockPublisher, hashes ...int64) {
	for _, hash := range hashes {
		require.NoError(t, publisher.PublishEvent(blockStoredEvent(hash)))
	}
}

// storedHashes returns the block hashes of the BlockStored events the
// handler received, in order
func storedHashes(handler *MockEventHandler) []int64 {
	var hashes []int64
	for _, event := range handler.GetEvents() {
		if e, ok := event.(*BlockStoredEvent); ok {
			hashes = append(hashes, e.BlockHashes...)
		}
	}
	return hashes
}

func replaySocketOf(client *ZMQClient) *zmq.Socket {
	client.mu.RLock()
	defer client.mu.RUnlock()
	return client.replaySocket
}

// requireNoPendingReplayFrames fails if a message is left in the replay
// socket, where the next replay request would read it as its reply
func requireNoPendingReplayFrames(t *testing.T, client *ZMQClient) {
	t.Helper()
	socket := replaySocketOf(client)
	require.NotNil(t, socket)

	// Give frames still in flight time to arrive
	time.Sleep(100 * time.Millisecond)
	frames, err := socket.RecvMessageBytes(zmq.DONTWAIT)
	require.Error(t, err, "replay socket holds an unread message: %q", frames)
}

// Helper function to skip tests if ZMQ is not available
func skipIfZMQUnavailable(t testing.TB) {
	ctx, err := zmq.NewContext()
	if err != nil {
		t.Skip("ZMQ not available:", err)
	}
	defer func() { _ = ctx.Term() }()
}

// Benchmark tests
func BenchmarkZMQClientEventProcessing(b *testing.B) {
	skipIfZMQUnavailable(b)

	publisher := createMockPublisher(b, 25571, 25572)
	defer publisher.Close()

	time.Sleep(100 * time.Millisecond)

	handler := &benchmarkHandler{
		count: new(int32),
	}

	config := &ZMQClientConfig{
		PodKey:         "bench-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "bench-model",
		PubPort:        25571,
		RouterPort:     25572,
		PollTimeout:    10 * time.Millisecond,
		ReplayTimeout:  1 * time.Second,
		ReconnectDelay: 100 * time.Millisecond,
	}
	client := NewZMQClient(config, handler)
	defer client.Stop()

	err := client.Start()
	require.NoError(b, err)

	time.Sleep(200 * time.Millisecond)

	b.ResetTimer()

	// Publish events
	for i := 0; i < b.N; i++ {
		testEvent := &BlockStoredEvent{
			Type:        EventTypeBlockStored,
			BlockHashes: []int64{int64(i)},
			TokenIDs: [][]byte{
				tokenIDsToBytes([]uint32{uint32(i)}),
			},
		}
		err := publisher.PublishEvent(testEvent)
		if err != nil {
			b.Fatal(err)
		}
	}

	// Wait for all events to be processed
	deadline := time.Now().Add(30 * time.Second)
	for atomic.LoadInt32(handler.count) < int32(b.N) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	processed := atomic.LoadInt32(handler.count)
	if processed < int32(b.N) {
		b.Fatalf("Only processed %d/%d events", processed, b.N)
	}
}

type benchmarkHandler struct {
	count *int32
}

func (h *benchmarkHandler) HandleEvent(event KVEvent) error {
	atomic.AddInt32(h.count, 1)
	return nil
}

// MockHandlerWithAssertions implements EventHandler with mock.Mock for testing
type MockHandlerWithAssertions struct {
	mock.Mock
}

func (m *MockHandlerWithAssertions) HandleEvent(event KVEvent) error {
	args := m.Called(event)
	return args.Error(0)
}

// TestZMQClientWithMockHandler tests using testify mock
func TestZMQClientWithMockHandler(t *testing.T) {
	skipIfZMQUnavailable(t)

	publisher := createMockPublisher(t, 25563, 25564)
	defer publisher.Close()

	// Give publisher time to bind
	time.Sleep(100 * time.Millisecond)

	handler := new(MockHandlerWithAssertions)
	config := &ZMQClientConfig{
		PodKey:         "test-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        25563,
		RouterPort:     25564,
		PollTimeout:    100 * time.Millisecond,
		ReplayTimeout:  1 * time.Second,
		ReconnectDelay: 100 * time.Millisecond,
	}
	client := NewZMQClient(config, handler)
	defer client.Stop()

	// Set up handler expectations
	handler.On("HandleEvent", mock.MatchedBy(func(e KVEvent) bool {
		bs, ok := e.(*BlockStoredEvent)
		return ok && len(bs.BlockHashes) == 2 && bs.PodName == "test-pod"
	})).Return(nil).Once()

	// Start client
	err := client.Start()
	require.NoError(t, err)

	// Give client time to connect
	time.Sleep(200 * time.Millisecond)

	testEvent := &BlockStoredEvent{
		Type:        EventTypeBlockStored,
		BlockHashes: []int64{1234, 5678},
		TokenIDs: [][]byte{
			tokenIDsToBytes([]uint32{1, 2, 3}),
			tokenIDsToBytes([]uint32{4, 5, 6}),
		},
	}

	err = publisher.PublishEvent(testEvent)
	require.NoError(t, err)

	// Wait for processing
	time.Sleep(300 * time.Millisecond)

	// Verify handler was called
	handler.AssertExpectations(t)
}

// TestZMQClientDropsDuplicateAndStaleBatches checks the sequence guard: a
// replayed or duplicated batch must not be applied twice, and lastSeq must
// never move backwards.
func TestZMQClientDropsDuplicateAndStaleBatches(t *testing.T) {
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), false)
		require.NoError(t, err)
	}

	// The publisher may have already evicted batches 0 and 1 from replay.
	_, err := client.applyEventBatch(2, encodeBlockStored(t, 100), true)
	require.NoError(t, err)
	require.Equal(t, int64(2), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 1)

	// The same batch delivered again (a live duplicate or a replay) is dropped.
	apply(2, 100)
	require.Equal(t, int64(2), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 1)

	// A stale batch below lastSeq is dropped instead of moving lastSeq back.
	apply(3, 300)
	require.Equal(t, int64(3), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 2)

	apply(2, 200)
	require.Equal(t, int64(3), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 2)
}

// TestZMQClientRecoversAfterPublisherRestart checks that a live batch at
// sequence 0 after the sequence space moved on is treated as a publisher
// restart: the stale cache view is cleared and the batch is applied.
func TestZMQClientRecoversAfterPublisherRestart(t *testing.T) {
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64, replay bool) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), replay)
		require.NoError(t, err)
	}

	apply(0, 100, false)
	apply(1, 200, false)
	require.Equal(t, int64(1), client.GetLastSequence())

	// The publisher restarted while the subscription stayed up: its sequence
	// space starts again at 0.
	apply(0, 300, false)
	require.Equal(t, int64(0), client.GetLastSequence())

	events := handler.GetEvents()
	require.Len(t, events, 4, "two stored events, one clear, one after the restart")
	_, cleared := events[2].(*AllBlocksClearedEvent)
	require.True(t, cleared, "the stale pod view must be cleared on restart")
	stored, ok := events[3].(*BlockStoredEvent)
	require.True(t, ok)
	require.Equal(t, []int64{300}, stored.BlockHashes)
}

// TestZMQClientDetectsRestartAfterMissedFirstBatches covers a publisher that
// restarted while the subscription stayed up, whose first batches were dropped
// while the subscriber reconnected: a live batch further below the last live
// sequence than the pending window starts a new sequence space, clears the
// stale view and asks for the batches before it. A batch within the window is
// still handled as stale.
func TestZMQClientDetectsRestartAfterMissedFirstBatches(t *testing.T) {
	oldLimit := maxPendingBatches
	maxPendingBatches = 2
	defer func() { maxPendingBatches = oldLimit }()

	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	defer client.Stop()

	apply := func(seq int64, hash int64, replay bool) {
		t.Helper()
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, hash), replay)
		require.NoError(t, err)
	}

	for seq := int64(0); seq <= 5; seq++ {
		apply(seq, 100+seq, false)
	}
	// Within the window below the last live batch: stale, not a restart.
	apply(3, 999, false)
	require.Len(t, handler.GetEvents(), 6)
	require.Equal(t, int64(5), client.GetLastSequence())

	// The restarted publisher's batches 0 and 1 were missed.
	apply(2, 300, false)
	events := handler.GetEvents()
	require.Len(t, events, 7, "only the clear: batch 2 waits for batches 0 and 1")
	_, cleared := events[6].(*AllBlocksClearedEvent)
	require.True(t, cleared, "the stale pod view must be cleared on restart")
	require.Equal(t, int64(-1), client.GetLastSequence())

	// The replay from the new publisher fills in 0 and 1, then 2 applies.
	apply(0, 301, true)
	apply(1, 302, true)
	require.Equal(t, int64(2), client.GetLastSequence())
	var hashes []int64
	for _, event := range handler.GetEvents()[7:] {
		stored, ok := event.(*BlockStoredEvent)
		require.True(t, ok)
		hashes = append(hashes, stored.BlockHashes...)
	}
	require.Equal(t, []int64{301, 302, 300}, hashes)
}

// newLoopbackPublisher binds a PUB socket on 127.0.0.1, on port when it is
// not 0, and returns it with its port.
func newLoopbackPublisher(t *testing.T, port int) (*zmq.Socket, int) {
	t.Helper()
	pub, err := zmq.NewSocket(zmq.PUB)
	require.NoError(t, err)
	require.NoError(t, pub.SetLinger(0))
	addr := "tcp://127.0.0.1:*"
	if port != 0 {
		addr = "tcp://127.0.0.1:" + strconv.Itoa(port)
	}
	require.NoError(t, pub.Bind(addr))
	endpoint, err := pub.GetLastEndpoint()
	require.NoError(t, err)
	_, portStr, err := net.SplitHostPort(endpoint[len("tcp://"):])
	require.NoError(t, err)
	port, err = strconv.Atoi(portStr)
	require.NoError(t, err)
	return pub, port
}

// unusedPort returns a loopback TCP port nothing listens on.
func unusedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// TestZMQClientMonitorDetectsPublisherRestart restarts the publisher behind a
// live subscription, as an engine restarting inside its container does. The
// new publisher's first batches are lost, and the first one seen is within
// the pending window below the old sequence, so only the closed connection
// shows the restart: the old view is cleared and the new batch is applied.
func TestZMQClientMonitorDetectsPublisherRestart(t *testing.T) {
	pub, port := newLoopbackPublisher(t, 0)

	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "default/restart-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        port,
		RouterPort:     unusedPort(t),
		PollTimeout:    20 * time.Millisecond,
		ReplayTimeout:  100 * time.Millisecond,
		ReconnectDelay: 20 * time.Millisecond,
	}, handler)
	require.NoError(t, client.Start())
	t.Cleanup(client.Stop)
	time.Sleep(300 * time.Millisecond) // let the SUB socket connect

	for seq := int64(0); seq <= 5; seq++ {
		_, err := pub.SendMessage("", encodeSeq(seq), encodeBlockStored(t, 100+seq))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return client.GetLastSequence() == 5 },
		3*time.Second, 10*time.Millisecond, "the first publisher's batches must apply")

	// The engine restarts: its socket closes and a new one binds the port.
	require.NoError(t, pub.Close())
	require.Eventually(t, client.publisherDropped.Load, 3*time.Second, 10*time.Millisecond,
		"the monitor must see the closed connection")
	pub2, _ := newLoopbackPublisher(t, port)
	t.Cleanup(func() { _ = pub2.Close() })
	time.Sleep(500 * time.Millisecond) // let the SUB socket reconnect

	// Batches 0 and 1 of the new publisher were lost; 2 is the first seen.
	_, err := pub2.SendMessage("", encodeSeq(2), encodeBlockStored(t, 9002))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		for _, h := range storedHashes(handler) {
			if h == 9002 {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "the new publisher's batch must apply")
	events := handler.GetEvents()
	cleared := false
	for _, event := range events {
		if _, ok := event.(*AllBlocksClearedEvent); ok {
			cleared = true
		}
		if stored, ok := event.(*BlockStoredEvent); ok && stored.BlockHashes[0] == 9002 {
			require.True(t, cleared, "the old view must be cleared before the new batch applies")
		}
	}
}

// newSeqTestClient returns a client with no sockets, for driving the sequence
// guard with applyEventBatch directly.
func newSeqTestClient(t *testing.T) (*ZMQClient, *MockEventHandler) {
	t.Helper()
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "test-pod",
		ModelName:      "test-model",
		ReconnectDelay: 10 * time.Millisecond,
	}, handler)
	t.Cleanup(client.Stop)
	return client, handler
}

func countCleared(events []KVEvent) int {
	n := 0
	for _, event := range events {
		if _, ok := event.(*AllBlocksClearedEvent); ok {
			n++
		}
	}
	return n
}

// A view filled by the startup replay, with no live batch seen yet, must still
// be reset when the publisher restarts and the first live batch of the new one
// is not 0: the drop is compared with the newest sequence seen, replayed or live.
func TestZMQClientDetectsRestartAfterReplayPopulatedView(t *testing.T) {
	client, handler := newSeqTestClient(t)
	for seq := int64(0); seq <= 9; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), true)
		require.NoError(t, err)
	}
	require.Equal(t, int64(9), client.GetLastSequence())

	client.markPublisherDropped()
	_, err := client.applyEventBatch(2, encodeBlockStored(t, 900), false)
	require.NoError(t, err)
	require.Equal(t, 1, countCleared(handler.GetEvents()), "the old engine's view must be cleared")
	require.Equal(t, int64(-1), client.GetLastSequence(), "batch 2 waits for 0 and 1 of the new publisher")

	epoch := client.streamEpoch.Load()
	for seq := int64(0); seq <= 1; seq++ {
		_, err := client.applyReplayBatch(seq, encodeBlockStored(t, 800+seq), epoch)
		require.NoError(t, err)
	}
	require.Equal(t, int64(2), client.GetLastSequence())
}

// Without a drop, a live batch further below a replay-filled view than the
// pending window still starts a new sequence space.
func TestZMQClientRestartWindowCoversReplayedView(t *testing.T) {
	oldLimit := maxPendingBatches
	maxPendingBatches = 2
	defer func() { maxPendingBatches = oldLimit }()

	client, handler := newSeqTestClient(t)
	for seq := int64(0); seq <= 9; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), true)
		require.NoError(t, err)
	}
	_, err := client.applyEventBatch(2, encodeBlockStored(t, 900), false)
	require.NoError(t, err)
	require.Equal(t, 1, countCleared(handler.GetEvents()))
}

// After a reconnect, the replay can apply batches the live stream delivers
// again afterwards. Those are duplicates of the same publisher, newer than
// anything seen before the drop, and must not be read as a restart.
func TestZMQClientReplayAheadOfLiveAfterReconnectIsNotARestart(t *testing.T) {
	client, handler := newSeqTestClient(t)
	for seq := int64(0); seq <= 5; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), false)
		require.NoError(t, err)
	}
	client.markPublisherDropped()
	for seq := int64(6); seq <= 9; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), true)
		require.NoError(t, err)
	}

	_, err := client.applyEventBatch(7, encodeBlockStored(t, 107), false)
	require.NoError(t, err)
	_, err = client.applyEventBatch(10, encodeBlockStored(t, 110), false)
	require.NoError(t, err)
	require.Zero(t, countCleared(handler.GetEvents()), "a duplicate after the reconnect replay is not a restart")
	require.Equal(t, int64(10), client.GetLastSequence())
	require.Len(t, handler.GetEvents(), 11)
}

// A replay requested before the publisher restarted must not fill the new
// sequence space with the old publisher's batches.
func TestZMQClientDropsReplayFromBeforeRestart(t *testing.T) {
	client, handler := newSeqTestClient(t)
	for seq := int64(0); seq <= 3; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), false)
		require.NoError(t, err)
	}
	staleEpoch := client.streamEpoch.Load()

	// The publisher restarts: its batch 0 resets the stream.
	_, err := client.applyEventBatch(0, encodeBlockStored(t, 500), false)
	require.NoError(t, err)
	require.Equal(t, int64(0), client.GetLastSequence())
	events := len(handler.GetEvents())

	_, err = client.applyReplayBatch(50, encodeBlockStored(t, 150), staleEpoch)
	require.ErrorIs(t, err, errStaleReplay)
	require.Len(t, handler.GetEvents(), events, "a stale replayed batch must not be applied")
	require.Equal(t, int64(0), client.GetLastSequence())

	_, err = client.applyReplayBatch(1, encodeBlockStored(t, 501), client.streamEpoch.Load())
	require.NoError(t, err)
	require.Equal(t, int64(1), client.GetLastSequence())
}

// A reconnect after a backoff can reach a publisher that restarted in the
// meantime, with no drop reported on the new socket. handleReconnect records
// the drop itself when there is sequence state to compare with.
func TestZMQClientReconnectMarksPublisherDropped(t *testing.T) {
	handler := NewMockEventHandler()
	client := NewZMQClient(&ZMQClientConfig{
		PodKey:         "default/reconnect-pod",
		PodIP:          "127.0.0.1",
		ModelName:      "test-model",
		PubPort:        unusedPort(t),
		RouterPort:     unusedPort(t),
		PollTimeout:    20 * time.Millisecond,
		ReplayTimeout:  50 * time.Millisecond,
		ReconnectDelay: time.Millisecond,
	}, handler)
	t.Cleanup(client.Stop)

	for seq := int64(0); seq <= 3; seq++ {
		_, err := client.applyEventBatch(seq, encodeBlockStored(t, 100+seq), false)
		require.NoError(t, err)
	}
	require.False(t, client.publisherDropped.Load())

	client.handleReconnect()
	require.True(t, client.IsConnected())
	require.True(t, client.publisherDropped.Load())
	require.Equal(t, int64(3), client.dropSeq.Load())
}
