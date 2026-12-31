# Prefix cache synchronization

Set `AIBRIX_PREFIX_CACHE_SYNC_ENABLED=true` to share the prefix hash table across gateway
replicas through a Redis stream. Prefix-cache and PD routing use this table. KV event processing
uses a separate index. If Redis is unavailable at startup in standalone mode, the gateway skips
synchronization and keeps its local index.

## How it works

- **Tracking** — `AddPrefix` queues each new (block, model, pod) combination. The next access
  can refresh a prefix early when insertions reach half the table capacity or the reader
  processes half the stream capacity. The half-table threshold is a heuristic. Hits on other
  blocks can push a shared prefix down a peer's LRU, so the peer may evict it sooner and
  temporarily miss a match. As a fallback, the first access after the refresh interval
  queues the prefix again. The interval is one minute or a quarter of
  `AIBRIX_PREFIX_CACHE_EVICTION_DURATION_MINS`, whichever is shorter. Newer observations
  from peers restart the interval.
- **Publishing** — each gateway publishes every `AIBRIX_PREFIX_CACHE_SYNC_PERIOD` (default
  `10s`, with jitter). Failed writes back off to one minute. The pending queue holds up to
  `AIBRIX_PREFIX_CACHE_BLOCK_NUMBER` distinct (block, model, pod) combinations. Refreshes and
  retries share a slot and keep the newest queued timestamp. If a failed batch no longer fits,
  the gateway can queue the discarded hashes on their next access.
- **Reading** — a separate loop waits on `XREAD` and applies other gateways' updates as they
  arrive. Each gateway keeps its own cursor in memory. New gateways replay the retained history.
  Before advancing an existing cursor, the reader checks one entry with `XREVRANGE`. If Redis
  recreated the stream with earlier IDs, the reader replays the retained entries from the start.

Replicas must agree on block size and hash seed. The seed defaults to zero when synchronization
is enabled. A gateway logs an error once per peer whose settings or payload version differ, and
ignores its updates.

## Redis usage

The stream is `aibrix:{prefixcache}:updates`. Each entry has the publishing gateway in `src` and a
binary payload in `data`, described in [codec.go](codec.go). It needs Redis 6.2 or later.

Each pipeline flush trims old entries and renews the stream's expiry. Age-based trimming
assumes roughly synchronized gateway and Redis clocks. Each binary payload is at most 32 KiB
including its metadata. The stream targets 4,096 entries, or about 128 MiB of payload data
when entries are full. Redis uses additional memory for the stream and its allocator.
For example, Redis 7.4 reported about 162 MiB for 4,096 entries with 32,753-byte payloads
in a local test. Approximate trimming can temporarily retain more than 4,096 entries.

At high write rates the entry limit can shorten the replay window below the eviction
duration. A new or lagging reader may miss entries that were already trimmed. If the stream
turns over within a single publish period, even active prefixes can be missed.

## Using another transport

`New(client, table)` uses Redis Streams. To supply another backend, pass one
[Transport](transport.go) per gateway to `NewWithTransport(transport, table)` before routing
starts. The transport stores the source and binary payloads unchanged, retains recent batches,
and tracks its own read position. Order and duplicates do not matter, but each replica must
receive all publishers' updates. A shared work queue that distributes messages among replicas
would miss updates.

Publishing and reading run concurrently. The sync loops handle retries, ignore their own
messages, and merge peer updates. Call `Stop` before closing the transport's connections.
