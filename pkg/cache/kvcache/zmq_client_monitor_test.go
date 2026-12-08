//go:build zmq

// Copyright 2026 The AIBrix Authors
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
	"net"
	"strconv"
	"testing"
	"time"

	zmq "github.com/pebbe/zmq4"
	"github.com/stretchr/testify/require"
)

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

func monitorStoredHashes(events []KVEvent) map[int64]bool {
	hashes := map[int64]bool{}
	for _, event := range events {
		if stored, ok := event.(*BlockStoredEvent); ok {
			for _, h := range stored.BlockHashes {
				hashes[h] = true
			}
		}
	}
	return hashes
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

	require.Eventually(t, func() bool { return monitorStoredHashes(handler.GetEvents())[9002] },
		5*time.Second, 20*time.Millisecond, "the new publisher's batch must apply")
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
