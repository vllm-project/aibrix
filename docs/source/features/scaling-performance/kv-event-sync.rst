===============================
KV Cache Events Synchronization
===============================

Overview
--------

KV Cache Event Synchronization is a feature that enables multiple vLLM instances to share key-value cache states through ZMQ-based event publishing. This improves prefix cache hit rates and reduces redundant computation by allowing the AIBrix gateway to make intelligent routing decisions based on real-time cache state.

Architecture
------------

The KV event synchronization system consists of:

1. **vLLM Instances**: Publish KV cache events via ZMQ pub/sub pattern
2. **AIBrix Cache**: Manages subscriptions and processes events
3. **Sync Prefix Cache Indexer**: Maintains global prefix cache state
4. **Gateway Router**: Uses cache state for intelligent routing decisions

Event Flow
~~~~~~~~~~

.. code-block:: text

   vLLM Pod 1 ─────┐
                    ├─── ZMQ Events ───► KV Event Manager ───► Sync Indexer ───► Gateway Router
   vLLM Pod N ─────┘                         (in Cache)

The system uses a two-stage initialization:

1. **Cache Initialization**: Using ``InitWithOptions`` pattern with ``EnableKVSync=true``
2. **KV Event Manager**: Automatically created when conditions are met

Requirements
------------

- vLLM version 0.7.0 or later with KV cache events support, or SGLang 0.5.20 or later
- AIBrix gateway-plugins built with ZMQ support (``-tags="zmq"``)
- ZMQ library (libzmq3-dev) installed on gateway nodes
- Remote tokenizer enabled (strict prerequisite)
- Redis client configured (for production deployments)

.. important::
   KV event sync has a strict dependency on remote tokenizer to ensure consistent tokenization between gateway and vLLM instances. The system will not initialize if remote tokenizer is disabled.

Configuration
-------------

Environment Variables
~~~~~~~~~~~~~~~~~~~~~

.. list-table::
   :header-rows: 1
   :widths: 40 20 40

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED``
     - ``false``
     - Enable KV event synchronization
   * - ``AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER``
     - ``false``
     - Must be ``true`` for KV sync
   * - ``AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE``
     - ``character``
     - Must be ``remote`` for KV sync
   * - ``AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT``
     - -
     - Optional fixed remote tokenizer endpoint for all models. Takes precedence over per-pod discovery; point it at a Service to load-balance tokenize calls across replicas. Global: only set when all models share one tokenizer endpoint.
   * - ``AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENGINE``
     - -
     - Optional tokenize API, ``vllm`` or ``sglang``, of the fixed endpoint and per-model service endpoints. Unset, they use the engine of the model's ready pods, and ``vllm`` when no ready pod shows its engine.

Pod Labels
~~~~~~~~~~

.. list-table::
   :header-rows: 1
   :widths: 40 20 40

   * - Label
     - Value
     - Description
   * - ``model.aibrix.ai/kv-events-enabled``
     - ``true``
     - Enable KV events for this pod
   * - ``model.aibrix.ai/lora-id``
     - string
     - LoRA adapter ID (optional)

vLLM Configuration
~~~~~~~~~~~~~~~~~~

Add these arguments to your vLLM container:

.. code-block:: yaml

   args:
     - --kv-events-config
     - '{"enable_kv_cache_events":true,"publisher":"zmq","endpoint":"tcp://*:5557","replay_endpoint":"tcp://*:5558"}'

Add corresponding ports:

.. code-block:: yaml

   ports:
     - name: kv-events
       containerPort: 5557
       protocol: TCP
     - name: kv-replay
       containerPort: 5558
       protocol: TCP

With ``--data-parallel-size`` above 1, vLLM rank ``r`` publishes on the event port plus ``r`` and serves replays on the replay port plus ``r``. Set the replay port to 5557 plus the number of ranks or more, so that the two ranges do not overlap, and give the pod the labels in :ref:`kv-event-sync-dp-ranks`.

SGLang Configuration
~~~~~~~~~~~~~~~~~~~~

SGLang takes the publisher settings as one JSON argument. Use the same ports, and set the page size to 16 or more:

.. code-block:: yaml

   args:
     - --kv-events-config
     - '{"publisher":"zmq","endpoint":"tcp://*:5557","replay_endpoint":"tcp://*:5558"}'
     - --page-size=16

SGLang publishes one KV block per page, and the gateway indexes and matches prefixes in blocks of the size the events carry. With a page size of 1, SGLang's default on CUDA, every token becomes its own block in the index. Pods that serve the same model should use the same block or page size.

With ``--dp-size`` or ``--attn-dp-size`` above 1, rank ``r`` binds the event port plus ``r`` and the replay port plus ``r``. Set the replay port to 5557 plus the number of ranks or more, so that the two ranges do not overlap, and give the pod the labels in :ref:`kv-event-sync-dp-ranks`.

.. _kv-event-sync-dp-ranks:

Data-parallel ranks
^^^^^^^^^^^^^^^^^^^

Each data-parallel rank keeps its own KV cache and publishes its own events. Tell the gateway how many ranks a pod runs and where their replay ports start:

.. code-block:: yaml

   metadata:
     labels:
       model.aibrix.ai/kv-events-dp-size: "8"
       model.aibrix.ai/kv-events-replay-port: "5600"

The gateway then subscribes to ports 5557 to 5557 plus the number of ranks minus one, and requests replays from the replay port plus the rank. It indexes each rank's blocks separately, so a rank that evicts a block does not clear the copy another rank holds, and scores the pod by the rank that holds the longest prefix. The engine, not the gateway, picks the rank that serves a request. Without the labels, when the two port ranges overlap, or with more than 64 ranks, the gateway subscribes to rank 0 only.

The gateway tokenizes a model's requests with the engine its ready pods run. Label SGLang pods ``model.aibrix.ai/engine: sglang``, or set ``INFERENCE_ENGINE=sglang`` in the container, and set ``model.aibrix.ai/port`` to the SGLang port; without that label the gateway uses port 8000. Without ``AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT``, the gateway calls SGLang's ``/tokenize`` on that port of one of the model's pods. You can instead set that variable to the SGLang Service, for example ``http://sglang-service:30000``. The gateway sends a chat request's ``messages``, ``tools``, ``tool_choice``, ``reasoning_effort``, ``response_format`` and ``chat_template_kwargs``, so SGLang renders them as it does for the request itself. Chat requests match SGLang's blocks only if SGLang's ``/tokenize`` accepts ``messages``. A model with no SGLang or vLLM pod and no configured endpoint gets the gateway's local tokenizer, whose tokens never match SGLang's blocks. If a model's ready pods run both engines, the gateway tokenizes with the engine that has more of them.

SGLang caches a request that sets ``cache_salt`` apart from requests with another salt or none, and names the salt in its events. The gateway indexes SGLang's blocks under their salt and matches a request only against blocks of its own salt. vLLM keys the first block of such a request by the salt and, from v0.17.0, publishes it in that block's ``extra_keys``. The gateway hashes the salt into that block, so a request matches only blocks cached under its salt. vLLM also keys blocks that hold a multimodal item or prompt embeds by them. The gateway does not hash those, so the blocks that vLLM's events report under such keys, and the blocks after them, are not matched.

When the gateway routes a request, it also records the request's prefix against the chosen pod, using only its tokens and salt, so a later request with the same tokens and a different multimodal item can match that pod. Until a ``BlockStored`` event from the pod confirms such a record, the gateway drops it when the pod reports removing a block with the same tokens. A record that goes unused also expires.

vLLM versions earlier than v0.17.0 publish no ``extra_keys``, so the gateway indexes their blocks by tokens alone. A request that sets ``cache_salt`` never matches a block their events report, only what the gateway recorded when it routed such requests.

For vLLM pods, the gateway sends a chat request's ``messages``, ``tools``, ``chat_template``, ``chat_template_kwargs``, ``mm_processor_kwargs``, ``continue_final_message``, ``reasoning_effort`` and ``documents``, so vLLM renders them as it does for the request itself. vLLM's ``/tokenize`` renders ``reasoning_effort`` and ``documents`` from v0.35.0. Earlier versions ignore them, so a request whose template renders them, such as gpt-oss with a non-default ``reasoning_effort`` or a RAG template with ``documents``, does not match vLLM's blocks.

Deployment
----------

Quick Start
~~~~~~~~~~~

1. **Enable Remote Tokenizer** (mandatory prerequisite)::

      kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
        AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER=true \
        AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE=remote

   The gateway then tokenizes a request with one of the model's ready pods.

2. **Enable KV Event Sync**::

      kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
        AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true

3. **Deploy vLLM with KV Events**:

   .. code-block:: yaml

      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: vllm-model
      spec:
        template:
          metadata:
            labels:
              model.aibrix.ai/name: "llama-7b"
              model.aibrix.ai/kv-events-enabled: "true"
          spec:
            containers:
            - name: vllm
              args:
              - --kv-events-config
              - '{"enable_kv_cache_events":true,"publisher":"zmq","endpoint":"tcp://*:5557","replay_endpoint":"tcp://*:5558"}'

`samples/kv-event-sync <https://github.com/vllm-project/aibrix/tree/main/samples/kv-event-sync>`_ deploys two vLLM CPU replicas this way, on any cluster including Kind, and checks that the gateway receives their events.

If all models share one dedicated tokenizer, you can send every tokenize call there instead::

      kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
        AIBRIX_PREFIX_CACHE_REMOTE_TOKENIZER_ENDPOINT=http://vllm-tokenizer:8000

Build Considerations
~~~~~~~~~~~~~~~~~~~~

AIBrix uses conditional compilation to manage ZMQ dependencies:

**Components requiring ZMQ support:**

- ``gateway-plugins``: Main component for KV event sync
- ``kvcache-watcher``: Optional component for cache monitoring

**Build from the repository root:**

.. code-block:: bash

   # Build with ZMQ support
   go build -tags="zmq" ./cmd/plugins
   
   # Docker build with ZMQ
   make docker-build-gateway-plugins  # Automatically includes ZMQ

**Components that do NOT require ZMQ:**

- ``controller-manager``: Uses default build
- ``metadata-service``: Uses default build
- ``runtime``: Python component, no ZMQ needed

Routing Behavior
----------------

The KV sync router applies the same prefix-match-with-stddev-filter selection logic as the
standard prefix-cache router. It does not apply a load-imbalance gate itself — that concern is
handled centrally by the gateway, which applies the load-balance router's
(``algorithms/load_balance.go``) ``ApplyLoadImbalanceGate`` once ahead of whichever strategy
actually routes the request, KV sync included.

**Prefix match with stddev filter**

Pods are matched against the sync indexer and sorted by prefix-match percentage
(descending), then by running requests (ascending). The first pod satisfying:

.. code-block:: text

   running_requests ≤ mean + STANDARD_DEVIATION_FACTOR × σ
   running_requests ≤ max(LOAD_CAP_FACTOR, 1) × (mean + 1)

is selected. If no matched pod meets the threshold, the router falls back to the globally
least-loaded ready pod.

Relevant environment variables:

.. list-table::
   :header-rows: 1
   :widths: 45 15 40

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR``
     - ``1``
     - Controls how aggressively overloaded cache-holding pods are skipped during selection.
   * - ``AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR``
     - ``1.5``
     - Matched pods with more than ``max(c, 1) × (mean + 1)`` running requests are skipped, where ``c`` is this factor. Applies only when ``prefix-cache`` routes on its own, with the auto-blend off (``AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0``). Unlike the standard-deviation check, it applies to pools of any size. A factor between ``0`` and ``1`` is treated as ``1``; ``0``, negative or unparsable values use the default ``1.5``. To effectively disable the cap, set a large value such as ``100``. Lower values give up more prefix-cache affinity for a more even load. Set by environment only.

Restarts and Replay
-------------------

The gateway keeps the sync index in memory. When the gateway starts, or another gateway replica starts, it subscribes to each Ready pod and asks the engine's replay endpoint for every batch the engine still buffers. The engine keeps only its last ``buffer_steps`` batches, 10000 by default in vLLM. After a gateway restart, the index therefore lacks the blocks stored before that window, and every block stored under one of them, until the engine stores them again. Requests for those prefixes are routed as misses. Configure the replay endpoint, and size the buffer to cover how long blocks stay in the engine's cache. ``aibrix_kvcache_sync_blocks_skipped_unknown_parent_total``, labeled by ``model``, counts the blocks left out because their parent block is not in the index. It rises after a gateway restart whose replay could not reach back far enough, and when events are lost.

When an engine restarts, the gateway drops the pod's entries and rebuilds them from the new engine's events. It detects a container restart from the pod's restart count. It detects an engine restart within the container from its connection to the engine's event port closing, after which a batch numbered at or below the last one received starts a new stream, and from a batch numbered 0 or more than 1024 batches behind the last one received.

Offloaded Blocks
----------------

Engines report blocks they copy out of GPU memory with the storage tier, the ``medium`` of the event. A pod's match on a block counts fully on GPU, half in host memory (``CPU``, or SGLang's ``CPU_PINNED``), and a quarter in storage (``STORAGE``, or SGLang's ``DISK`` and ``EXTERNAL``). Tier names are matched ignoring case; an unknown tier counts like GPU. A block vLLM reports in ``REMOTE`` storage counts as storage for the pod that reported it. Events a storage backend publishes about its own copies, which name the backend in ``ownership``, such as SGLang's L3 storage backends, are ignored.

vLLM's offloading connector reports an offloaded block with its tokens only when ``self_describing_kv_events`` is set in ``kv_connector_extra_config``. Without it, an event carries one block hash per offloaded chunk, and the gateway can record the tier only for a block it already indexed from its GPU event. When a chunk spans several GPU blocks, that is the chunk's last block alone, so the pod's match stops at the chunk's first block once its GPU copies are evicted. Set ``self_describing_kv_events`` to ``true`` when the offloaded block size is larger than the GPU block size.

Event Types
-----------

BlockStoredEvent
~~~~~~~~~~~~~~~~

Published when new KV cache blocks are stored:

.. code-block:: go

   type BlockStoredEvent struct {
       BlockHashes     []int64    // Hash values of stored blocks
       TokenIDs        [][]byte   // Token IDs for each block (each token is a big-endian uint32)
       ModelName       string     // Model identifier
       LoraID          int64      // LoRA adapter ID (-1 if none)
       SourcePod       string     // Source pod name
       ParentBlockHash *int64     // Hash value of the parent block or nil
   }

BlockRemovedEvent
~~~~~~~~~~~~~~~~~

Published when blocks are removed from cache:

.. code-block:: go

   type BlockRemovedEvent struct {
       BlockHashes  []int64    // Hash values of removed blocks
       ModelName    string     // Model identifier
       LoraID       int64      // LoRA adapter ID
       SourcePod    string     // Source pod name
   }

Troubleshooting
---------------

Initialization Failures
~~~~~~~~~~~~~~~~~~~~~~~

1. **Check initialization logs**::

      kubectl logs deployment/aibrix-gateway-plugins -n aibrix-system | grep -E "KV event|initialize cache"

2. **Verify remote tokenizer**::

      # KV_EVENT_SYNC_ENABLED and USE_REMOTE_TOKENIZER must be true, TOKENIZER_TYPE remote
      kubectl get deployment/aibrix-gateway-plugins -n aibrix-system -o yaml | grep -A2 "REMOTE_TOKENIZER\|KV_EVENT_SYNC\|TOKENIZER_TYPE"

Events Not Publishing
~~~~~~~~~~~~~~~~~~~~~

1. **Check vLLM logs**::

      kubectl logs deployment/vllm-model | grep "KV cache events"

2. **Verify ZMQ connectivity**::

      kubectl exec -it <gateway-pod> -n aibrix-system -- nc -zv <vllm-pod-ip> 5557

3. **Check ZMQ build support**::

      kubectl exec <gateway-pod> -n aibrix-system -- ldd /app/gateway-plugin | grep zmq

Connection Issues
~~~~~~~~~~~~~~~~~

1. **Verify pod labels**::

      kubectl get pods -l model.aibrix.ai/kv-events-enabled=true

2. **Check network policies**:

   - Ensure ports 5557-5558 are accessible
   - No blocking NetworkPolicies

3. **Validate tokenizer**::

      kubectl exec <gateway-pod> -- curl http://tokenizer:8080/health

Performance Tuning
~~~~~~~~~~~~~~~~~~

- **High Memory Usage**: Reduce buffer steps in vLLM
- **Event Processing Lag**: Adjust batch size and polling timeout
- **Network Overhead**: ~1MB/s per pod at high load

Migration from Existing Deployments
-----------------------------------

Enable on Existing vLLM
~~~~~~~~~~~~~~~~~~~~~~~

1. Add labels::

      kubectl label deployment vllm-model model.aibrix.ai/kv-events-enabled=true

2. Update deployment with KV event args (see Configuration section)

3. Restart pods::

      kubectl rollout restart deployment vllm-model

Rollback
~~~~~~~~

To disable KV event sync::

   # Disable in gateway
   kubectl set env deployment/aibrix-gateway-plugins -n aibrix-system \
     AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=false

   # Remove from vLLM deployments
   kubectl label deployment vllm-model model.aibrix.ai/kv-events-enabled-

Best Practices
--------------

1. **Deployment Order**: 
   
   - Enable remote tokenizer first and verify it's working
   - Deploy vLLM with KV events configuration
   - Enable KV sync in gateway last

2. **Monitoring**:
   
   - Enable prefix cache metrics for visibility
   - Watch the gateway's ``aibrix_kvcache_zmq_*`` metrics, labeled by ``pod_key``, such as ``aibrix_kvcache_zmq_connection_status`` and ``aibrix_kvcache_zmq_replay_failures_total``
   - Watch ``aibrix_kvcache_sync_blocks_skipped_unknown_parent_total`` after a gateway restart, as described in Restarts and Replay
   - Track prefix cache hit rates in Grafana

3. **Resource Planning**:
   
   - ZMQ traffic: ~1MB/s per vLLM pod at high load
   - Memory: Sync indexer uses ~64 bytes per prefix entry
   - CPU: Minimal overhead (<1% per pod)

4. **Production Considerations**:
   
   - Use dedicated network for ZMQ traffic if possible
   - Configure appropriate timeouts based on network latency
   - Plan for graceful degradation if KV sync fails
