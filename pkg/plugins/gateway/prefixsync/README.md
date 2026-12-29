# Prefix cache synchronization

Set `AIBRIX_PREFIX_CACHE_SYNC_ENABLED=true` to share the prefix hash table across gateway
replicas. Prefix-cache and PD routing use this table. KV event processing uses a
separate index. Replicas must agree on block size and hash seed. The seed defaults
to zero when synchronization is enabled. If Redis is unavailable at startup in
standalone mode, the gateway skips synchronization and keeps its local index.

Each cycle pulls remote blocks before publishing local changes. The base period
is `AIBRIX_PREFIX_CACHE_SYNC_PERIOD` (default `10s`). The worker staggers startup,
adds jitter to each interval, and backs off on errors up to one minute. Both
operations share a 30-second deadline. After draining gRPC requests, the gateway
allows up to 90 seconds for the worker to stop.

## Redis compatibility

The worker uses the same format as earlier gateway releases. Each key is
`aibrix:{prefixcache}:e:<decimal uint64 hash>`. Its JSON value contains the last
access time in Unix nanoseconds for each model and pod.

```json
{"model_to_pods":{"model":{"namespace/pod":1700000000000000000}}}
```

- The worker uses `SCAN` and batched `MGET` to read all live keys. It merges the
  latest timestamp per holder. Remote observations alone never trigger a write.
- Each local `AddPrefix` marks the touched blocks dirty. Pipelined `SETEX` writes
  the full contents of each dirty block with a two-minute TTL. Concurrent writers
  can still overwrite one another between pulls.
- A successful push acknowledges only changes through the batch's sequence
  number. Failed batches remain pending for retry. Local eviction leaves the
  corresponding Redis key to expire.
