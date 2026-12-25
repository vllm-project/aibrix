# KV Cache Package

This package provides ZMQ-based client functionality for synchronizing KV cache events between vLLM pods and the AIBrix cache system.

## Overview

The kvcache package implements:
- ZMQ client for subscribing to vLLM KV cache events
- MessagePack encoding/decoding for efficient event serialization
- Event type definitions for block storage operations
- Metrics collection for monitoring

## Components

### ZMQ Client (`zmq_client.go`)

The ZMQ client connects to vLLM pods and subscribes to their KV cache event streams.
The client requires the `zmq` build tag (`//go:build zmq`). Build with `-tags=zmq`.
Default builds use `zmq_client_stub.go`, whose `Start()` returns an error.

**Key Features:**
- Automatic reconnection with exponential backoff
- Event replay support for reliability
- Sequence tracking to detect missed events
- Configurable ports and timeouts

**Usage:**
```go
func consumeEvents(handler kvcache.EventHandler, stopCh <-chan struct{}) error {
	config := kvcache.DefaultZMQClientConfig("default/vllm-pod-1", "10.0.0.1", "llama-2-7b")
	client := kvcache.NewZMQClient(config, handler)
	if err := client.Start(); err != nil {
		return err
	}
	defer client.Stop()

	// Start runs the event loop in a background goroutine.
	<-stopCh
	return nil
}
```

### Event Types (`event_types.go`)

Defines the event types for KV cache operations:

- **BlockStoredEvent**: Emitted when new KV cache blocks are stored
- **BlockRemovedEvent**: Emitted when blocks are removed
- **AllBlocksClearedEvent**: Emitted when all blocks are cleared

### MessagePack Codec (`msgpack_encoder.go`, `msgpack_decoder.go`)

Provides efficient serialization for events:

**Encoder:**
```go
data, err := EncodeEventBatch(eventBatch)
```

**Decoder:**
```go
events, err := DecodeEventBatch(data, modelName, podName)
```

### Metrics (`metrics.go`)

Prometheus metrics for monitoring:
- Events received/processed
- Connection status
- Error counts
- Processing latency

## Configuration

`DefaultZMQClientConfig` takes `PodKey` (`namespace/name`), `PodIP`, and `ModelName`.
The other `ZMQClientConfig` fields use defaults from `types.go`.

- `PubPort` and `RouterPort` use `DefaultPubPort` (5557) and `DefaultRouterPort` (5558).
- `PollTimeout` and `ReplayTimeout` use `DefaultPollTimeout` (100ms) and `DefaultReplayTimeout` (5s).
- `ReconnectDelay` starts at `DefaultReconnectInterval` (1s). Each failed reconnect
  multiplies the delay by `ReconnectBackoffFactor` (2.0) up to `MaxReconnectInterval` (30s).

## Dependencies

- `github.com/pebbe/zmq4`: ZMQ Go bindings
- `github.com/vmihailenco/msgpack/v5`: MessagePack serialization
- System requirement: libzmq3 or higher

## Testing

Run tests with ZMQ support:
```bash
go test -tags="zmq" ./pkg/cache/kvcache/
```

## Example

See `zmq_client_test.go` for comprehensive examples including mock publishers for testing.
