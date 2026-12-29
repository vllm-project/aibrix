# KV event sync with vLLM on CPU

`vllm-cpu.yaml` runs two vLLM v0.35.0 CPU replicas of `facebook/opt-125m` that
publish their KV cache events over ZMQ. They need no GPU, so the steps below
also work on Kind. The gateway plugin subscribes to every Ready pod labeled
`model.aibrix.ai/kv-events-enabled: "true"`: it reads events from port 5557 of
the pod IP and asks port 5558 for replays, and prefix-cache routing then
scores pods by the blocks the engines report. The
[KV event sync guide](https://aibrix.readthedocs.io/latest/features/scaling-performance/kv-event-sync.html)
describes the settings.

`vke-vllm.yaml` and `vke-sglang.yaml` deploy vLLM and SGLang on VKE with GPUs
and the model in TOS.

You need AIBrix with its default gateway plugin image, which is built with ZMQ
support. Each replica requests 1 CPU and 3 GiB of memory.

## Deploy

1. Turn on KV event sync in the gateway. The gateway starts the subscriber
   only when all three variables are set. `RESTORE` keeps what they were, for
   the clean-up:

   ```bash
   RESTORE=()
   for V in KV_EVENT_SYNC_ENABLED USE_REMOTE_TOKENIZER TOKENIZER_TYPE; do
     V=AIBRIX_PREFIX_CACHE_$V
     RESTORE+=("$(kubectl set env deployment/aibrix-gateway-plugins \
       -n aibrix-system --list | grep "^$V=" || echo "$V-")")
   done
   kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
     AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true \
     AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true \
     AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE=remote
   kubectl rollout status deployment/aibrix-gateway-plugins -n aibrix-system
   ```

2. Deploy the model and wait until both pods are Ready. Each pod downloads the
   model from Hugging Face, so the first start can take 10 minutes or more on
   a laptop. The image is for x86_64 nodes; on arm64 nodes, such as Kind on
   Apple silicon, change its tag to `v0.35.0-arm64` first.

   ```bash
   MODEL=opt-125m-kv
   kubectl apply -f vllm-cpu.yaml
   kubectl rollout status deployment/$MODEL --timeout=30m
   ```

## Check the event flow

1. The first pod reads the event settings and starts the publisher:

   ```bash
   POD=$(kubectl get pod -l model.aibrix.ai/name=$MODEL \
     -o jsonpath='{.items[0].metadata.name}')
   kubectl logs "$POD" | grep -E 'kv_events_config|Starting ZMQ publisher'
   ```

2. The gateway starts the subscriber and subscribes to each pod:

   ```bash
   kubectl logs deployment/aibrix-gateway-plugins -n aibrix-system \
     | grep -E 'KV event synchronization initialized|Subscribed to KV events'
   ```

   If the log shows `Failed to initialize KV event sync` instead, the rest of
   that line names the variable to fix.

3. Send a request straight to `$POD`, past the gateway:

   ```bash
   kubectl port-forward "pod/$POD" 8000:8000 >/dev/null &
   PF=$!; sleep 2
   PREFIX=$(printf 'Routing follows the cached prefix. %.0s' {1..100})
   curl -s localhost:8000/v1/completions -H 'Content-Type: application/json' \
     -d "{\"model\": \"$MODEL\", \"prompt\": \"$PREFIX One?\"}"
   kill $PF
   ```

4. `$POD` published the blocks of that request. vLLM logs no line per event,
   so read them back from the pod's replay port:

   ```bash
   kubectl exec "$POD" -- python3 -c '
   import msgspec, zmq
   s = zmq.Context().socket(zmq.DEALER)
   s.connect("tcp://127.0.0.1:5558")
   s.send_multipart([b"", (0).to_bytes(8, "big")])
   while True:
       _, _, seq, payload = s.recv_multipart()
       if seq == (-1).to_bytes(8, "big", signed=True):
           break
       for e in msgspec.msgpack.decode(payload)[1]:
           n = len(e.get("block_hashes", []))
           print(int.from_bytes(seq, "big"), e["type"], n)
   '
   ```

   Each line is a batch number, an event type and its block count. The
   request adds `BlockStored` lines.

5. The gateway received the events:

   ```bash
   kubectl port-forward -n aibrix-system \
     deployment/aibrix-gateway-plugins 8080:8080 >/dev/null &
   PF=$!; sleep 2
   curl -s localhost:8080/metrics | grep zmq_events_received_total \
     | grep "$POD"
   kill $PF
   ```

   `aibrix_kvcache_zmq_events_received_total` with `event_type="BlockStored"`
   and `pod_key="default/$POD"` is above 0.

6. Send a request with the same prefix through the gateway. The gateway has
   not routed this prefix before, so it can match it only through the events
   of `$POD`:

   ```bash
   kubectl port-forward -n envoy-gateway-system \
     svc/envoy-aibrix-system-aibrix-eg-903790dc 8888:80 >/dev/null &
   PF=$!; sleep 2
   curl -s -D - -o /dev/null localhost:8888/v1/completions \
     -H 'Content-Type: application/json' -H 'routing-strategy: prefix-cache' \
     -d "{\"model\": \"$MODEL\", \"prompt\": \"$PREFIX Two?\"}" \
     | grep -i '^target-pod:'
   kill $PF
   ```

   The `target-pod` header names `$POD`. With two pods that can also happen by
   chance, so repeat steps 3 and 6 with the other pod in `POD` and another
   prefix.

## Clean up

```bash
kubectl delete -f vllm-cpu.yaml
kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
  "${RESTORE[@]}"
```
