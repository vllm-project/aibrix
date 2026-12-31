.. _prefix_cache_aware_routing:

==========================
Prefix-Cache Aware Routing
==========================

Many LLM requests share a long prompt prefix: a system prompt, a shared document, or the earlier turns of a conversation. An engine that has already processed that prefix still holds its KV cache blocks, so it can skip most of the prefill work. Prefix-cache aware routing sends each request to a pod that already holds the longest matching prefix. This lowers time to first token and saves GPU compute.

The ``prefix-cache`` strategy is built into the AIBrix gateway. In its default mode it needs no changes to your engines, but each engine must have its own prefix caching enabled for the routing to pay off.

.. contents:: On this page
   :local:
   :depth: 2

How it works
------------

For each request, the gateway does the following:

1. Builds the prompt text from the request body by its shape, the same way for every API. It keeps the prompt fields, such as ``messages``, ``input``, ``prompt``, ``system``, ``instructions`` and ``tools``, and drops sampling parameters and identifiers. It writes them in a canonical form with the conversation last, so a later turn extends an earlier one, and it replaces images and other binary data with a short hash. The canonical form ignores how a client rebuilds the history it resends: null members, empty strings and empty arrays, the spacing and key order of tool-call ``arguments``, and the ``reasoning`` or ``reasoning_content`` of earlier turns.
2. Tokenizes the text and splits the result into fixed-size blocks. Each block's hash includes the hash of the block before it, so a block matches only when everything before it matches too. A trailing partial block is ignored.
3. Looks the blocks up in a per-model prefix index, in order, and stops at the first block that no ready pod holds. A pod's prefix match is the percentage of the request's blocks, counted from the start, that it holds.
4. Chooses a pod from the prefix match and the pods' load, as described in :ref:`Choosing the pod <prefix_cache_choosing_pod>`.
5. Records the chosen pod as holding the request's blocks, so later requests with the same prefix follow it.

Engines do not share cache blocks between requests with different ``cache_salt`` values. In the standard mode below, the gateway therefore includes a request's ``cache_salt`` in its block hashes: a request matches only prefixes routed with the same salt, and a request without a salt matches only prefixes routed without one. For KV event sync mode, see :doc:`../scaling-performance/kv-event-sync`.

The gateway also writes the same prompt fields as plain text, without JSON syntax, for prompt-size estimates: VTC, the ``promptTokens*`` hints of config profiles, and the prompt length used by the SLO queue, in-flight tracking and PD routing. These estimates count the system prompt, instructions, role names and, while ``AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS`` is on, tool definitions, as well as the messages. In KV event sync mode, requests other than chat completions and completions are tokenized from this plain text; those two are tokenized by the engine from the request's own fields, forwarded as sent.

Routing modes
-------------

.. list-table::
   :header-rows: 1
   :widths: 18 40 42

   * - Mode
     - Prefix index
     - Notes
   * - Standard (default)
     - A hash table in each gateway replica. A pod is added to it each time the gateway routes a prefix to that pod.
     - Works with any engine and needs no extra setup. The index reflects where the gateway sent requests, not what the engine still has cached, so it can lag behind cache evictions in the engine.
   * - KV event sync
     - An index fed by the engines' own block-stored and block-removed events. Enabled with ``AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true``.
     - Follows the real cache state of each engine. It requires engines that publish KV cache events and turns on the remote tokenizer automatically. See :doc:`../scaling-performance/kv-event-sync`.

Both modes use the same pod selection.

Enabling the strategy
---------------------

Select it for a single request with the ``routing-strategy`` header:

.. code-block:: bash

    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "routing-strategy: prefix-cache" \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant. Answer using the attached policy document."},
            {"role": "user", "content": "Summarize section 3."}
        ]
    }'

To make it the default for a model, set ``routingStrategy`` in the model's config profile (see :ref:`config_profiles`), or set the gateway's ``ROUTING_ALGORITHM`` environment variable to ``prefix-cache``. See :doc:`gateway-plugins` for the order in which these apply.

.. _prefix_cache_choosing_pod:

Choosing the pod
----------------

By default the gateway does not route on prefix match alone. It scores every ready pod on two signals, normalizes each score to the range 0 to 1, and sends the request to the pod with the highest weighted total:

* the pod's prefix match, with weight 5, and
* the pod's capacity-aware ``load-balance`` score, with weight 4.

The weights lean toward cache affinity, but load still counts, so the pod with the best prefix match does not always win. Before any strategy runs, the gateway's load-imbalance gate can also narrow the candidates when load across the pods is severely skewed.

If you disable the blend by setting ``AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0``, ``prefix-cache`` routes by itself:

1. It sorts the pods that hold a match by prefix match, highest first, and then by running requests, fewest first.
2. It picks the first pod whose running requests are no higher than ``mean + factor × σ``, where the mean and the standard deviation σ are taken over the candidate pods and ``factor`` is ``AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR``. It also skips a pod with more than ``c × (mean + 1)`` running requests, where ``c`` is ``AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR``. At the shipped factor of ``2`` the standard-deviation check cannot skip any pod in a pool of five or fewer; the cap applies at any pool size.
3. If no pod holds a match, or none passes the threshold, it falls back to the pod with the fewest running requests.

``prefix-cache-preble`` is a separate strategy that weighs prefix hits against load using the Preble cost model. See :doc:`gateway-plugins` for all strategies.

Configuration
-------------

Set these variables on the gateway plugin deployment. The defaults are the built-in ones.

.. list-table::
   :header-rows: 1
   :widths: 40 12 48

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE``
     - ``character``
     - Local tokenizer: ``character`` (the UTF-8 bytes of the text) or ``tiktoken``.
   * - ``AIBRIX_PREFIX_CACHE_BLOCK_SIZE``
     - ``4``
     - Size of a prefix block, in bytes of the tokenized prompt. With ``tiktoken`` each token counts as 4 bytes. Smaller blocks match finer prefixes but create more blocks to hash and store. With KV event sync, it only applies until a model's first KV event; after that the engine's block size is used.
   * - ``AIBRIX_PREFIX_CACHE_BLOCK_NUMBER``
     - ``200000``
     - Maximum number of blocks in the index. The least recently updated blocks are evicted first.
   * - ``AIBRIX_PREFIX_CACHE_EVICTION_DURATION_MINS``
     - ``20``
     - A block that has not been refreshed for this long expires. A block is refreshed each time the gateway routes a request that contains it. The same duration applies to each pod within a block: a pod that has not been routed the block for this long no longer counts as a match, even while the block stays cached for other pods.
   * - ``AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR``
     - ``1``
     - The ``factor`` in the standalone selection above. A model config profile can override it per request with ``routingConfig.prefixCache.standardDeviationFactor``.
   * - ``AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR``
     - ``1.5``
     - Matched pods with more than ``max(c, 1) × (mean + 1)`` running requests are skipped, where ``c`` is this factor. Applies only when ``prefix-cache`` routes on its own, with the auto-blend off (``AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0``). Unlike the standard-deviation check, it applies to pools of any size. A factor between ``0`` and ``1`` is treated as ``1``; ``0``, negative or unparsable values use the default ``1.5``. To effectively disable the cap, set a large value such as ``100``. Lower values give up more prefix-cache affinity for a more even load. Set by environment only.
   * - ``AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS``
     - ``true``
     - Include the request's ``tools``, and the legacy ``functions``, in the hashed text, so requests with the same messages but different tools do not look like a full match. On SGLang pods (``model.aibrix.ai/engine: sglang``), ``tool_choice`` is applied the way SGLang renders it: ``"none"`` leaves the tools out and a named function keeps only that tool. vLLM renders every tool, so its requests keep them all.
   * - ``AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS``
     - ``messages,input,prompt,contents,system,instructions,instruct,query,documents,questions,state,items``
     - Comma-separated top-level fields kept in the prompt text whatever their size. Setting this variable replaces the default list. Fields in ``AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS`` are kept as well, and that list defaults to the conversation (``messages``, ``input``, ``prompt`` and the rest), so a custom prompt list still keeps those and drops ``system``, ``instructions`` and ``instruct`` unless they are named. Every other field is dropped, whatever its type or size, so a parameter that only later turns carry, such as ``stop_token_ids`` or ``guided_grammar``, cannot break the prefix between turns. ``images``, ``audio`` and ``videos`` are kept as prompt media when they hold an array or a string; an object there, such as OpenAI chat's ``audio`` voice settings, is dropped.
   * - ``AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS``
     - ``query,documents,messages,input,prompt,contents,state,questions,items``
     - Comma-separated top-level fields placed last in the prompt text, in this order: the parts an engine renders ahead of the conversation, such as chat ``documents``, then the conversation fields that grow with every turn, then the parts an engine renders after them.
   * - ``AIBRIX_PREFIX_CACHE_ROUTING_IGNORED_FIELDS``
     - ``(empty)``
     - Comma-separated top-level fields left out even when a prompt, trailing or media list would keep them. Unlisted fields are already dropped, so the default is empty. For this and the other two field lists, an unset or empty value keeps the default: a list can be replaced, not cleared.
   * - ``AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_IMAGE``, ``AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_AUDIO`` and ``AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_VIDEO``
     - ``0.90`` for all three
     - Share of the match score one ``image_url``, ``audio_url`` or ``video_url`` chat part takes when it is the request's only media, between ``0`` and ``0.95``. All the text together weighs 1 and a part of weight ``w`` adds ``w / (1 - w)``, so one image at ``0.25`` takes 25% and two take 20% each. A weighted part matches only as a whole, by its type, its URL, its other members such as ``detail``, and the request's ``mm_processor_kwargs`` and ``media_io_kwargs`` settings for its modality, so a URL that shares only its host earns nothing and a video sampled at another frame count is other media. Before matching, the URL's scheme and host are lower-cased, the default port and fragment dropped, and the signature of a recognized signed URL (S3, GCS, CloudFront, Azure SAS) removed, so a re-signed URL for the same file still matches; a URL longer than 8 KiB is matched as sent, and the request is forwarded as sent. ``0`` matches the part as text, as before. Applies only with a local tokenizer, not with the remote tokenizer or KV event sync.

       Media weighting is enabled by default. Unset or empty values keep the defaults. Set all three weights to ``0`` to restore unweighted text matching.
   * - ``AIBRIX_PREFIX_CACHE_MEDIA_URL_SORT_QUERY``
     - ``true``
     - Sort the remaining query parameters of a weighted media URL by name before matching.
   * - ``AIBRIX_PREFIX_CACHE_MEDIA_URL_DROP_QUERY``
     - ``false``
     - Drop the whole query string of a weighted media URL before matching. This merges URLs whose query selects different content, such as a resize width, so enable it only when the query never does.
   * - ``AIBRIX_PREFIX_CACHE_USE_REMOTE_TOKENIZER``
     - ``false``
     - Tokenize with the engines' own tokenizer service instead of a local tokenizer.
   * - ``AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED``
     - ``false``
     - Use KV event sync mode.
   * - ``AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_WEIGHT`` and ``AIBRIX_ROUTING_AUTO_BLEND_PREFIX_CACHE_LOAD_BALANCE_WEIGHT``
     - ``5`` and ``4``
     - The weights of the prefix match and of ``load-balance`` in the default blend.
   * - ``AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT``
     - ``1``
     - Set to ``0`` to turn the auto-blend off.

The gateway manifest shipped in ``config/gateway/gateway-plugin`` sets ``AIBRIX_PREFIX_CACHE_BLOCK_SIZE`` to ``128`` and ``AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR`` to ``2``, so a default installation runs with those values.

Things to know
--------------

* In standard mode the index is an estimate built from the gateway's own routing decisions. Use KV event sync if you need it to follow the engines' real cache state.
* Each gateway replica keeps its own index. With ``AIBRIX_PREFIX_CACHE_SYNC_ENABLED=true``, replicas publish changes to a Redis stream every 10 seconds by default and apply updates from peers as they arrive. Replicas must use the same block size and hash seed (``0`` unless you set ``AIBRIX_PREFIX_CACHE_HASH_SEED``).
* The index is kept per model name. In standard mode it is bounded by the block limit and the expiry time above.
* A prompt prefix shorter than one block cannot match.

Observability
-------------

The strategy exports these Prometheus metrics:

* ``aibrix_prefix_cache_routing_decisions_total``, by prefix-match bucket
* ``aibrix_prefix_cache_routing_selection_total``, by outcome: ``prefix_match``, ``prefix_match_skipped`` or ``least_request_fallback``
* ``aibrix_prefix_cache_routing_latency_seconds``
* ``aibrix_prefix_cache_routing_errors_total``
* ``aibrix_prefix_cache_indexer_status``
* ``aibrix_prefix_cache_routing_text_fallback_total``, by reason ``empty_routing_text``: a prefix-cache route whose JSON body gave no prompt text. Multipart uploads are not counted.
* ``aibrix_prefix_cache_tokenize_skipped_total``, by reason ``tokenizer_unsupported``, ``invalid_request`` or ``tokenize_error``: a KV-sync request, chat or any other, routed without prefix matching because its tokenization was unavailable or failed. Requests whose client cancelled are not counted.

The decision, selection, latency and error series are recorded by the standalone selection described above. While the default auto-blend is active, those series stay unchanged. ``aibrix_prefix_cache_indexer_status``, ``aibrix_prefix_cache_routing_text_fallback_total`` and ``aibrix_prefix_cache_tokenize_skipped_total`` are still updated, because scoring tokenizes the prompt.

Related pages
-------------

- :doc:`gateway-plugins`: all routing strategies and how to select them.
- :doc:`pd-disaggregation`: PD prefill scoring that reuses this prefix index.
- :doc:`agentic-routing`: keeping the requests of one agent run on the same pod.
- :doc:`../scaling-performance/kv-event-sync`: feeding the prefix index from engine cache events.
- :doc:`../../production/gateway`: Redis and ``AIBRIX_PREFIX_CACHE_SYNC_ENABLED`` for multi-replica indexes.
- :doc:`../../designs/aibrix-gateway`: how the gateway selects a pod.
