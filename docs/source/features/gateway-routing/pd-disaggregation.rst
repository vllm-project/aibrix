.. _pd_disaggregation:

=====================================
Prefill-Decode Disaggregation (PD)
=====================================

Modern LLM inference workloads are rarely uniform. Some requests contain long prompts that benefit from specialized execution pipelines, while others are short and interactive. Designing infrastructure that efficiently handles both types of requests can be challenging.

AIBrix addresses this with intelligent routing across different types of inference pods within the same deployment. Instead of forcing operators to choose one architecture or maintain separate deployments, AIBrix runs both approaches together and automatically decides which pod should handle each request.

LLM inference has two distinct phases. **Prefill** processes the entire input prompt in one shot — it is compute-intensive and fast. **Decode** generates output tokens one at a time — it is memory-bandwidth-bound and slow. In a standard deployment, both phases run on the same GPU, causing them to compete for resources.

**PD disaggregation** separates these phases onto dedicated pods, so each can be sized, tuned, and scaled independently. The result is higher GPU utilization and lower latency at scale.

**Standard inference pods** run both phases end-to-end on a single GPU. They handle short interactive requests efficiently and absorb overflow traffic when PD resources are busy.

.. contents:: On this page
   :local:
   :depth: 2


Intelligent Routing Across Pod Types
--------------------------------------

Each pod type serves a different role:

- **Prefill/Decode pods** — Designed for workloads where separating prefill and decode stages improves efficiency. Particularly effective for long prompts or workloads dominated by heavy prompt processing.
- **Standard inference pods** — Execute the entire request lifecycle within a single process. Well suited for short prompts and interactive requests, and act as a safety valve when PD resources are saturated.

The AIBrix gateway continuously evaluates system conditions and routes each request to the best available pod:

.. code-block:: text

                      +---------------------------+
                      |         Client            |
                      +-------------+-------------+
                                    |
                                    ▼
                        Routing Algorithm (Gateway)
                                    |
          +-------------------------+------------------------+
          |                                                  |
          ▼                                                  ▼
 +------------------------+                    +------------------------+
 |  Prefill/Decode Pods   |                    | Standard Inference Pods|
 | (Disaggregated Stages) |                    | (Single Execution Path)|
 +------------------------+                    +------------------------+
        ▲                                                 ▲
        |  Selected for long prompts or                   |  Selected for short prompts
        |  prefill-heavy workloads                        |  or when PD capacity is busy

The routing decision incorporates several signals: current pod load, queue depth, pod availability, and scoring logic used to rank candidate pods. This allows AIBrix to distribute traffic efficiently while maintaining stable latency.

**Key benefits:**

- **Optimized handling of mixed workloads** — Long prompts are routed to prefill/decode pods; short requests are handled efficiently by standard inference pods.
- **Graceful handling of traffic spikes** — Standard inference pods absorb overflow traffic when PD resources are saturated.
- **Single deployment architecture** — Run multiple execution models for the same model without managing separate clusters.
- **Dynamic routing decisions** — Traffic is distributed based on real-time system conditions instead of static configuration.
- **Improved GPU utilization** — Requests are balanced across available pods to maximize throughput and efficiency.


How PD Disaggregation Works
-----------------------------

.. code-block:: text

    ┌──────────────────────────────────────────────────────────┐
    │                     Incoming request                     │
    └──────────────────────────┬───────────────────────────────┘
                               │
                               ▼
                    ┌──────────────────────┐
                    │   PD Router (gateway)│
                    └──────┬───────────────┘
                           │
            ┌──────────────┴──────────────┐
            ▼                             ▼
    ┌───────────────┐           ┌──────────────────┐
    │  Prefill pod  │  ──KV──▶  │   Decode pod     │
    │ (processes    │  transfer  │  (generates      │
    │  the prompt)  │           │   output tokens)  │
    └───────────────┘           └──────────────────┘

1. The gateway routes the request to a **prefill pod**, which processes the prompt and computes the KV cache.
2. The KV cache is transferred to a **decode pod** via a high-speed interconnect (SHFS for GPU, NIXL for Neuron).
3. The decode pod streams the generated tokens back to the client.

If no complete prefill/decode pair is available for the request's prompt length — for example the prompt is outside all configured buckets, or the matching roleset is incomplete because a decode pod is down — the request falls back to a **standard inference pod** (``combined: true``) that runs both phases locally, when one is configured and its prompt-length range matches.

Prefill Engine Errors
---------------------

With vLLM and TensorRT-LLM, the prefill request is synchronous: the gateway
sends it to the prefill pod before any decode pod runs. A request the prefill
engine refuses therefore never reaches the decode pod, and its rejection is not
a routing failure: the prefill pod was selected and reachable, and the engine
rejected the request body itself — a sampling parameter outside its range, or
media the model cannot accept.

Such a rejection is returned to the client unchanged: the prefill pod's HTTP
status and its error payload (``message``, ``type``, ``param``, ``code``) reach
the client as they were sent. No ``x-error-pd-prefill`` marker is added: the
payload is the engine's own answer, so a disaggregated request fails with the
same error and status a standard inference pod would have returned.

A ``5xx`` from the prefill engine keeps the engine's status and message and
carries the ``x-error-pd-prefill: true`` marker, because a server-side error
says nothing about the request and the status alone cannot tell which leg
failed. A standard inference pod instead answers an engine ``500`` with a
fixed ``Internal server error`` body.

A prefill pod the gateway cannot reach (connection refused or reset, or a
timeout on the call) keeps the ``503`` status but carries the marker and the
transport error in its message. This describes the HTTP call only: a KV
transfer failing inside the engine, as with a push-based connector such as
NIXL or Mooncake, surfaces as the engine's own ``5xx``, and a pull-based
handoff such as SGLang fails on the decode side.


Supported Engines
-----------------

.. list-table::
   :header-rows: 1
   :widths: 20 20 60

   * - Engine
     - Label value
     - Notes
   * - vLLM
     - ``vllm``
     - Default. No extra labels required.
   * - SGLang
     - ``sglang``
     - Requires ``model.aibrix.ai/sglang-bootstrap-port`` annotation (default: ``8998``).
   * - TensorRT-LLM
     - ``trtllm``
     - Supports ``context_first`` (default) and opt-in ``generation_first`` dispatch. KV transfer is configured on the TRT-LLM workers.

Set the engine on each pod with the ``model.aibrix.ai/engine`` label.

Supported APIs
--------------

PD routing supports ``/v1/chat/completions``, ``/v1/completions``, and
``/v1/responses``. The Responses API requires vLLM 0.19.0+ or SGLang 0.5.22+.

When using PD with the Responses API, set the engine label explicitly. If it
is unset, PD defaults to vLLM. SGLang also overwrites any client-supplied
``request_id``; the response id is ``resp_<gateway-request-id>-<nonce>``.

E+PD is not supported for the Responses API: the encode stage is skipped, so
requests follow the normal PD path to prefill/decode pods (or the usual
combined-pod fallback), never to encode pods. Stateful Responses features
(``previous_response_id`` and ``background: true``) are not supported with PD
because that state lives only on the pod that served the previous request.

TensorRT-LLM Parallel Scheduling
--------------------------------

By default the gateway waits for the context (prefill) response before forwarding
the generation (decode) request. To run both legs concurrently, set
``AIBRIX_TRT_SCHEDULE_STYLE=generation_first`` on the **gateway plugin**
Deployment and restart its pods:

.. code-block:: yaml

    env:
      - name: AIBRIX_TRT_SCHEDULE_STYLE
        value: "generation_first"

Prerequisites:

* Workers implementing the TRT-LLM ``1.3.0rc8`` OpenAI disaggregation protocol
  (the version in the TensorRT quickstart). P/D must use matching model, tokenizer
  and chat template, because this mode cannot wait for CTX's returned
  ``prompt_token_ids``.
* Both roles must run TRT-LLM's **Python** KV-cache transceiver
  (``cache_transceiver_config: {backend: DEFAULT|NIXL, transceiver_runtime: PYTHON}``).
  Only it reports the generation-first metadata; a worker with the default C++
  transceiver answers ``/server_info`` with an empty ``disaggregated_params``. The
  quickstart's ``tensor-rt-pd.yaml`` ships with this line commented out for
  context-first, so uncomment it on both roles before enabling the mode.
* Keep Envoy ``failure_mode_allow=false`` so context failures reset the upstream
  stream and the engine cancels the generation leg.
* Assign different ``AIBRIX_TRT_MACHINE_ID`` values to gateway processes sharing
  TRT workers, as with context-first routing.

The gateway loads the selected CTX worker's ``/server_info`` lazily (3-second
lookup timeout, 1-minute TTL), prepares a shared ``disagg_request_id`` and
``schedule_style=1`` on both legs, sends CTX in a goroutine, and immediately lets
Envoy forward GEN. The KV transfer stays between the engines; the gateway neither
transfers KV nor sends a duplicate GEN HTTP request. Missing or invalid metadata
fails routing before either inference request is sent. See
``pkg/plugins/gateway/algorithms/pd_readme.md`` for the request sequence and
failure handling.

Begin with text-only 1P1D; ``samples/quickstart/tensorrt/README.md`` carries the
smoke test. Set ``AIBRIX_TRT_SCHEDULE_STYLE=context_first`` and restart the gateway
to roll back. Other engines and combined-pod routing are unaffected, and an
unrecognized value is logged and leaves the router on ``context_first``.


SGLang Decode Watchdog
----------------------

With SGLang, the prefill request only returns once the decode pod has taken the KV
transfer, so from then on the decode pod owes the client a response. If the decode
pod stops answering (for example its scheduler crashed or hung), the gateway fails
the request instead of leaving the client waiting for Envoy's route timeout, and
asks the decode pod to drop the request through ``/abort_request``. If no response
headers have reached the client yet, it answers ``504`` with the
``x-error-pd-decode: true`` header. Otherwise it cuts the stream short: the client
sees a ``200`` with a truncated body and a stream error, not an error body.
A failed prefill leg similarly answers with ``x-error-pd-prefill: true``, so a
5xx from the decode pod itself is distinguishable from a gateway-generated PD
failure.

* ``AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT`` (default ``60``): seconds a streaming
  request waits for the decode pod's first token (its first response body chunk)
  after the prefill succeeded. SGLang sends the response headers of a stream
  before the first token, so the headers alone do not stop this timer.
* ``AIBRIX_DECODE_RESPONSE_TIMEOUT`` (default ``0``, disabled): the same bound for a
  non-streaming request. The decode pod only answers such a request when the whole
  generation is done, so a safe value depends on ``max_tokens`` and decode throughput.
* ``AIBRIX_DECODE_STREAM_IDLE_TIMEOUT`` (default ``120``): streaming requests only.
  Once the first token arrived, the longest gap allowed between two chunks before
  the gateway cuts the stream short and aborts the decode request.

``gateway_request_model_fail_total{status="pd_decode_watchdog"}`` counts every
request the watchdog failed, with ``status_code="504"`` even when the client saw a
cut ``200`` stream.

``0`` disables any of them. All three can also be set per config profile (see below).


Step 1 — Label Your Pods
------------------------

The gateway identifies the role of each pod using two labels:

.. list-table::
   :header-rows: 1
   :widths: 22 30 48

   * - Label
     - Value
     - Purpose
   * - ``role-name``
     - ``prefill``, ``decode``, ``encode``, or another value (e.g. ``all``)
     - Tells the gateway which phase this pod handles. Standard inference pods use a role other than ``prefill``/``decode`` (or omit ``role-name``) and set ``combined: true`` in ``routingConfig``.
   * - ``roleset-name``
     - any string (e.g. ``group-0``)
     - Groups a prefill pod and a decode pod into a **pair**. The gateway only uses pairs where both prefill and decode pods are present.

A prefill pod template looks like this:

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
        role-name: prefill
        roleset-name: group-0

A decode pod template looks like this:

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
        role-name: decode
        roleset-name: group-0

.. note::
    Both pods in a pair must share the same ``roleset-name``. If a roleset has only a prefill pod or only a decode pod, the gateway skips that entire roleset.


Step 2 — Enable PD Routing
---------------------------

Set ``routing-strategy: pd`` on individual requests, or configure it as the default via the model config annotation (recommended for production):

.. code-block:: bash

    # Per-request override
    curl http://${ENDPOINT}/v1/chat/completions \
      -H "routing-strategy: pd" \
      -H "Content-Type: application/json" \
      -d '{"model": "my-model", "messages": [{"role": "user", "content": "Hello"}]}'

To make ``pd`` the default for a model, add the config annotation to the pod template (see :ref:`config_profiles` in the Gateway Routing guide):

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": { "routingStrategy": "pd" }
          }
        }

To prevent clients from overriding ``pd`` with a ``routing-strategy`` header (e.g.
``random``), pin it model-wide with ``lockedRoutingStrategy``:

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "lockedRoutingStrategy": "pd",
          "defaultProfile": "default",
          "profiles": {
            "default": { "routingStrategy": "pd" }
          }
        }


Step 3 — Add Standard Inference Pods (Optional)
-------------------------------------------------

.. note::
    Standard inference pods are entirely optional. A pure prefill/decode deployment works without them. Think of them as a power-up: they unlock a second execution path that the gateway can exploit to absorb overflow, handle workloads outside your configured prompt-length buckets, and smooth out traffic spikes — all without spinning up a separate deployment or changing a single line of client code.

Adding standard inference pods turns a rigid two-tier pipeline into a self-healing, adaptive system. When PD capacity is saturated or a request falls outside the bucket ranges you've configured, the gateway automatically falls back to a standard inference pod and keeps the request moving rather than rejecting it or queueing indefinitely. The result is higher effective throughput, more consistent tail latency, and a gentler on-ramp for teams migrating incrementally from a standard deployment to full PD disaggregation.

Standard inference pods run both prefill and decode on a single GPU. They serve as overflow capacity when:

- The request's prompt length falls outside all configured PD buckets.
- The matching PD roleset is incomplete (for example, a decode pod is unavailable).
- All prefill/decode pairs are at capacity (load-imbalance routing may select a combined pod).
- You want a gradual migration path (run standard inference pods alongside disaggregated pairs).

**To configure a standard inference pod**, set ``combined: true`` in the pod's ``routingConfig`` annotation and enable prompt-length bucketing on the gateway:

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
        # No role-name: prefill/decode — this is a standard inference pod
      annotations:
        model.aibrix.ai/config: |
          {
            "profiles": {
              "default": {
                "routingStrategy": "pd",
                "routingConfig": { "combined": true }
              }
            }
          }

Enable prompt-length bucketing on the gateway plugin (add to its Deployment environment, or set ``gatewayPlugin.container.envs.AIBRIX_PROMPT_LENGTH_BUCKETING`` in Helm values):

.. code-block:: yaml

    env:
      - name: AIBRIX_PROMPT_LENGTH_BUCKETING
        value: "true"

With bucketing enabled, the gateway considers a standard inference pod as a candidate only when the request's prompt length falls within the pod's configured range (see below). Without a range configured, a standard inference pod accepts any prompt length.


Encode Pods for Multimodal Requests (EPD)
-----------------------------------------

With vLLM, a roleset can also run the vision or audio encoder on its own pods, labeled ``role-name: encode`` with the same ``roleset-name`` as the prefill and decode pods. For a ``/v1/chat/completions`` request that carries ``image_url``, ``audio_url``, ``input_audio`` or ``video_url`` items, the gateway first sends each item to one of the selected roleset's encode pods, in parallel, and waits for them before the prefill request. Text-only requests, other endpoints and rolesets without encode pods route exactly as before. Encode pods are never picked as prefill, decode or standard inference pods.

The media items stay on the request. The encode pods store their output through vLLM's EC connector, keyed by the hash of each media item, and the prefill pod finds it under the same hash. The gateway drops any ``ec_transfer_params`` the client sent and sets the ones the encode responses carry, if any, on the prefill request. If an item's output is not there, for example because its encode request failed, the prefill pod encodes the item itself, so a failed encode costs latency but not the request. Each encode request uses the prefill request timeout, and ``gateway_pd_encode_request_total`` counts them by ``status``.

By default the gateway sends the items to the selected roleset's encode pods in turn. With ``AIBRIX_ENCODE_SELECTION_POLICY=least_request`` it sends each item to the encode pod with the fewest items it has in flight, so an encode pod that is still working on large images does not receive the next ones while others are idle. Each gateway replica counts separately, and within a replica the ``pd`` routing strategy and the other strategies keep separate counts.

Start the encode pods as encoder-only producers and the prefill pods as consumers of the same EC connector. With ``ECExampleConnector``, the encode and prefill pods must mount the same volume, such as a ``ReadWriteMany`` PVC or a ``hostPath`` on one node. Otherwise the prefill pod never finds the encoder output and encodes every item itself. ``samples/disaggregation/vllm/1e1p1d.yaml`` is a complete example:

.. code-block:: bash

    # encode pod
    vllm serve my-vl-model --enforce-eager --no-enable-prefix-caching --mm-encoder-only \
      --ec-transfer-config '{"ec_connector": "ECExampleConnector", "ec_role": "ec_producer",
        "ec_connector_extra_config": {"shared_storage_path": "/ec-cache"}}'

    # prefill pod: add to its usual --kv-transfer-config flags
      --ec-transfer-config '{"ec_connector": "ECExampleConnector", "ec_role": "ec_consumer",
        "ec_connector_extra_config": {"shared_storage_path": "/ec-cache"}}'

With ``ECCPUConnector`` and ``"ec_enable_nixl": true``, the prefill pod pulls each output from the encode pod over NIXL instead, so no shared volume is needed. Set ``VLLM_EC_SIDE_CHANNEL_HOST`` on the encode pods to the pod IP, since that is the address they hand out in ``ec_transfer_params``. ``ECCPUConnector`` needs vLLM 0.32.0 or later and ``VLLM_USE_V2_MODEL_RUNNER=1`` on both sides. ``samples/disaggregation/vllm/1e1p1d-ec-nixl.yaml`` is an example.

Encode pods can also sit in front of pods that serve the whole request, with no prefill/decode split (E+PD). With any routing strategy other than ``pd``, the gateway never routes a request to an encode pod, and when the pod it picks has encode pods in its roleset, it runs the same encode stage before forwarding the request. With ``pd`` routing, the same happens when the router picks a standard inference pod instead of a prefill/decode pair. That pod is then the EC consumer. The encode stage runs before the request is forwarded, so an encode pod that stops responding delays each multimodal request by up to the prefill request timeout (``AIBRIX_PREFILL_REQUEST_TIMEOUT``, 30 seconds by default). ``samples/disaggregation/vllm/1e1pd.yaml`` is an example.

See vLLM's `disaggregated encoder <https://docs.vllm.ai/en/latest/features/disagg_encoder/>`_ documentation for the encoder flags. Connectors that need the gateway to pick the consumer before encoding, such as ``ECMooncakeConnector``, are not supported yet.


Prompt-Length Bucketing
------------------------

Bucketing lets you assign different pods to different prompt-length ranges. This is useful when:

- Short prompts are compute-cheap and can share a pod.
- Long prompts need dedicated resources.
- You want to prevent long-prompt requests from starving short-prompt traffic.

Configure the range in the pod's ``routingConfig``:

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": {
              "routingStrategy": "pd",
              "routingConfig": {
                "promptLenBucketMinLength": 0,
                "promptLenBucketMaxLength": 2048
              }
            }
          }
        }

.. list-table::
   :header-rows: 1
   :widths: 32 68

   * - Field (inside ``routingConfig``)
     - Description
   * - ``promptLenBucketMinLength``
     - Minimum prompt token length (inclusive) this pod handles. Default: ``0``.
   * - ``promptLenBucketMaxLength``
     - Maximum prompt token length (inclusive) this pod handles. Default: unlimited. Set to ``0`` for unlimited.
   * - ``combined``
     - ``true`` = this pod is a standard inference pod (runs both prefill and decode). Default: ``false``.
   * - ``prefillScorePolicy``
     - How to score prefill pods. ``prefix_cache`` (default), ``least_request``, ``conductor``, ``token_load``, ``hybrid_cache_load``, or a scorer list.
   * - ``decodeScorePolicy``
     - How to score decode pods. ``load_balance`` (default), ``least_request``, ``conductor``, ``token_load``, ``cache_load``, or a scorer list.

The same ``routingConfig`` object also carries the prefill/decode routing thresholds of a
profile's requests, flat under ``pd``: ``prefillRequestTimeout``, the spread thresholds
(``prefillLoadImbalanceMinSpread``, ``decodeLoadImbalanceMinSpread``,
``decodeThroughputImbalanceMinSpread``, ``decodeScoreRatioThreshold``), the decode load-balance
weights (``decodeLBWeightRunning``, ``decodeLBWeightThroughput``), the token-load charge knobs
(``tokenLoadKVWeight``, ``tokenLoadRequestCost``, ``tokenLoadTTLSeconds``,
``tokenLoadSessionTTLSeconds``), ``hybridCacheLoadFactor``, ``minMatchPct``, the abort
timeout and retry delay (``decodeAbortTimeout``, ``decodeAbortRetryDelay``), and the decode
watchdog timeouts (``decodeFirstResponseTimeout``, ``decodeResponseTimeout``,
``decodeStreamIdleTimeout``). Each one overrides
the matching gateway environment variable for that profile only; unset fields keep the
environment default. See :ref:`per_request_routing_knobs` in :doc:`gateway-plugins`
for the full list.

.. note::
    Bucketing only takes effect when ``AIBRIX_PROMPT_LENGTH_BUCKETING=true`` is set on the gateway plugin.


Adaptive Bucket Serving
------------------------

``AIBRIX_BUCKET_SERVE=true`` adds an adaptive plan on top of bucketing, which must also be on. Plain
bucketing keeps every roleset whose declared range covers the request as a candidate and lets the
scoring decide among them. With adaptive bucket serving, the gateway keeps a per-model picture of
the prompt lengths it routes, charges every roleset the traffic only it can serve, and splits a
range that several rolesets still need into one band per roleset. Each band is debited against one
replica-proportional share, so a roleset carrying several overlaps draws against a single share
instead of one per range, and cut points sit at quantiles of the observed traffic instead of at
hand-written boundaries.

``AIBRIX_BUCKET_SERVE_MODE`` picks the unit those cut points are measured in: ``throughput``
(default) balances prompt-token mass, while ``rps`` balances request counts. Within a shared range
the bands divide the observed traffic in proportion to the replica share each roleset still needs,
counted in that unit.

The plan is advisory. It narrows the rolesets a request may reach only when the banded roleset
still has both prefill and decode candidates after the load-imbalance fast paths; wherever the plan
holds no band, or the banded roleset has no candidate left, the request routes exactly as it would
without the plan. With the feature off, the planner records and publishes nothing.


Conductor Scoring Policy
-------------------------

The ``conductor`` scoring policy selects pods by estimating latency for both prefill and decode phases, combining real-time metrics with workload characteristics.

**Prefill Scoring**

Estimates Time To First Token (TTFT) by considering:

- **Queue time** — Time waiting behind currently running requests
- **Prefix time** — Time to process tokens already in the KV prefix cache
- **Prefill time** — Time to compute tokens that do not match the cache (accounts for attention complexity)

**Decode Scoring**

Estimates Time Between Tokens (TBT) by considering:

- **Current throughput** — Derived from real-time generation metrics
- **Batch scaling** — TBT increases as batch size grows
- **GPU pressure** — Applies a penalty when cache usage exceeds 90%

**Configuration**

Enable conductor via the routing config:

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": {
              "routingStrategy": "pd",
              "routingConfig": {
                "prefillScorePolicy": "conductor",
                "decodeScorePolicy": "conductor"
              }
            }
          }
        }

Or set gateway-wide via ``AIBRIX_PREFILL_SCORE_POLICY`` and ``AIBRIX_DECODE_SCORE_POLICY``.

**When to use conductor:**

- You want routing based on predicted latency rather than just request count
- Your workload has variable prompt lengths and mixed cache-hit patterns
- You need to account for GPU memory pressure in decode routing


.. _pd-token-load-policy:

Token Load Scoring Policy
-------------------------

The ``token_load`` prefill scoring policy spreads prefill work by prompt size instead of by request count. ``least_request`` treats a 100-token prompt and a 30,000-token prompt as the same unit of load, so a pod that drew a few long prompts keeps receiving new requests until its count catches up with its neighbours. Under a mix of short and long prompts this shows up as a long TTFT tail on the pods that hold the long prompts. ``token_load`` charges each request by its estimated prompt tokens, so one long prompt counts as much as many short ones.

**Scoring**

The router keeps two per-pod counters and scores each prefill pod as (lower is better):

.. code-block:: text

    score = active_tokens + kv_weight × kv_tokens

- ``active_tokens`` — prompt tokens of the prefill requests the pod is computing right now.
- ``kv_tokens`` — prompt tokens whose KV cache is still resident on the pod because the decode pod has not finished with the request yet. Weighted by ``kv_weight`` (``AIBRIX_TOKEN_LOAD_KV_WEIGHT``, default ``0.3``) since resident KV costs the pod less than active compute.

Each request is charged ``request_cost + new_tokens``, where ``request_cost`` (``AIBRIX_TOKEN_LOAD_REQUEST_COST``, default ``3500``) models the fixed scheduling and KV-transfer work that does not scale with prompt length, and ``new_tokens`` is the part of the prompt the pod actually has to compute. For text-only requests, ``prompt_tokens`` is estimated as one token per four bytes of request body. For chat content parts, the media URL or inline payload is removed from that byte count and a configurable per-part estimate is added instead: ``AIBRIX_TOKEN_LOAD_IMAGE_TOKENS`` (default ``1024``) per image, ``AIBRIX_TOKEN_LOAD_AUDIO_TOKENS`` (default ``1024``) per audio part, and ``AIBRIX_TOKEN_LOAD_VIDEO_TOKENS`` (default ``2048``) per video part. ``new_tokens`` is derived from it by the first rule that applies:

1. **Session delta.** If the request carries an ``x-aibrix-session-key`` header (the caller-owned opaque key also used by ``session-affinity`` routing; not the gateway-issued ``x-session-id``) and the gateway has seen a shorter prompt for that key (and model) recently, the charge is the growth since that prompt. Each turn of a chat resends the whole history, but an engine that still holds the conversation's KV cache only computes the new turn: charging the whole prompt again would make a long conversation look several times more expensive than it is. The rule assumes the earlier turns are reachable from whichever prefill pod is selected, through a shared or tiered KV store, sticky routing or the pod's own prefix cache; if your prefill pods only have a local prefix cache and the router may move a conversation between them, do not send the key, or set ``AIBRIX_TOKEN_LOAD_SESSION_TTL_SECONDS=0`` to turn the rule off, and rely on rule 2. The last prompt size of a key is kept for ``AIBRIX_TOKEN_LOAD_SESSION_TTL_SECONDS`` (default ``1800``); keys longer than 256 bytes are ignored, and at most ``AIBRIX_TOKEN_LOAD_MAX_SESSIONS`` (default ``100000``) keys are remembered at once, so a client cannot grow the table without bound. Once the table is full, new keys are charged by rules 2 and 3 until the janitor forgets idle ones.
2. **Prefix match.** If the scoring policy looked the prompt up in the prefix cache (``hybrid_cache_load``), the charge is ``prompt_tokens × (1 − match_percent / 100)``.
3. **Whole prompt.** Otherwise the whole prompt is charged. ``token_load`` itself does not consult the prefix cache, so without a session header this is what it charges.

The media-aware estimate recognizes the chat content-part types ``image_url``, ``audio_url``, ``input_audio``, and ``video_url``, plus Responses API ``input_image`` and ``input_file`` parts (both direct ``input`` items and message-wrapped ``content`` arrays). ``input_file`` always adds ``AIBRIX_TOKEN_LOAD_FILE_TOKENS`` (default ``2048``), including when it references an uploaded file only by ``file_id``; any ``file_data`` / ``file_url`` payload bytes are excluded before the surcharge is applied. vLLM's ``image_embeds`` / ``image_pil`` keep the original body-byte estimate until explicit support is added.

**Charge lifecycle**

1. The request is charged to the selected prefill pod in the same critical section as the selection itself, so concurrent selections see each other's charges.
2. When the prefill HTTP call returns, the ``active_tokens`` part is released; ``kv_tokens`` stays.
3. When the request completes (or the prefill call fails), the ``kv_tokens`` part is released too.

Pods are tracked by ``namespace/name``, so deployments in different namespaces whose prefill pods share a name keep separate ledgers.

A charge whose release never arrives is force-released after ``AIBRIX_TOKEN_LOAD_TTL_SECONDS`` (default ``3600``) with a warning log, so a leaked entry cannot pin load on a pod indefinitely. Releases are idempotent and the counters never go below zero. The same janitor, which runs once a minute, drops the counters and metric series of any pod that has been at zero load and untouched for a whole minute, so prefill pods that come and go under autoscaling or rollouts do not accumulate on the gateway; the next charge re-creates the pod from zero.

**Metrics**

The gateway exports the two counters per prefill pod as gauges labelled by ``namespace`` and ``pod_name``:

- ``pd_token_load_active_tokens``
- ``pd_token_load_kv_tokens``

and, under the decode policy below, the decode ledger per decode pod:

- ``pd_token_load_decode_tokens``

**Decode side**

Setting ``decodeScorePolicy`` (or ``AIBRIX_DECODE_SCORE_POLICY``) to ``token_load`` applies the same idea to decode pods. A decode pod receives the whole prompt's KV from the prefill pod and holds it until the request finishes, but the other decode policies count requests and read KV usage from the scraped engine metrics, which refresh once per ``AIBRIX_POD_METRIC_REFRESH_INTERVAL_MS``, so every selection within one refresh sees the same value. ``token_load`` keeps a gateway-side ledger instead, and scores each decode pod as (lower is better):

.. code-block:: text

    score = decode_tokens + generated_tokens

Each request is charged its ``prompt_tokens`` to its decode pod: the whole prompt, not the prefix-matched remainder, since the decode pod receives all of the prompt's KV. When the prefill response reports ``usage.prompt_tokens``, the decode charge is replaced with that count once prefill returns. Before that response arrives, the body estimate excludes media payloads and adds the per-part estimates above, so inline images are no longer charged by their base64 size and URL-referenced media is not treated as free. There is no fixed per-request cost; ``AIBRIX_TOKEN_LOAD_REQUEST_COST`` applies to the prefill charge only. The charge is made in the same critical section as the selection and released when the request completes or its prefill call fails terminally, with the same TTL, janitor and ``namespace/name`` keying as the prefill ledger. Decode pods whose metrics have not arrived yet are scored from the ledger like any other rather than given the cold-start score. The decode load-imbalance fast path is skipped under ``token_load``: it picks by request count, throughput or drain rate, which is what this policy replaces, and a pod holding one long prompt has the fewest requests. Other decode policies keep it.

``generated_tokens`` estimates the output the pod's outstanding requests have produced so far, which also sits in its KV cache: every outstanding request adds ``rate × (now − routed_at)``, where ``rate`` is the pod's scraped generation throughput divided by its running requests, or the mean of the other decode pods' rates when the pod has none yet. The router does not need to know a request's output length; the term grows while the request decodes and goes away when it completes. Without it the score counts prompts only, which suits short outputs but undercounts decode pods serving long outputs (reasoning models, long-form generation), where most of the KV is output. Set ``AIBRIX_DECODE_TOKEN_LOAD_OUTPUT_GROWTH=false`` to score prompts only. A decode pod's own prefix reuse is not modelled.

``token_load`` helps most when decode KV, not compute, is what runs out, and when requests arrive in bursts shorter than the metric refresh interval, where the scraped KV usage is stale. At low decode KV utilization it behaves like the other policies. With Redis configured, the decode ledger is shared across gateway replicas: each replica publishes its own charges and adds the other live replicas' charges, read in the same Redis round trip as the running-request counts, to its score. Without Redis, or with ``AIBRIX_TOKEN_LOAD_SHARED_LEDGER=false``, the ledger is local to each replica, and with several replicas each scores only the requests it routed itself. The prefill ledger is always local.

Decode pods can have different KV capacities, for example on different GPU types or with different ``gpu_memory_utilization``. ``token_load`` then compares how full each pod is rather than its token count: each pod's score is multiplied by the mean capacity of the candidates divided by its own capacity, so it stays in tokens and is unchanged when all capacities are equal. The capacity comes from the scraped engine metrics: ``num_gpu_blocks`` × ``block_size`` from vLLM's ``vllm:cache_config_info``, or SGLang's ``sglang:max_total_num_tokens``. A pod whose capacity isn't known counts as the mean; when no candidate reports one, scores stay in tokens. Set ``AIBRIX_DECODE_TOKEN_LOAD_CAPACITY_AWARE=false`` to compare token counts.

**Configuration**

Enable ``token_load`` via the routing config:

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": {
              "routingStrategy": "pd",
              "routingConfig": {
                "prefillScorePolicy": "token_load"
              }
            }
          }
        }

Or set gateway-wide via ``AIBRIX_PREFILL_SCORE_POLICY=token_load``. The tunables are gateway-wide environment variables:

.. list-table::
   :header-rows: 1
   :widths: 36 12 52

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_TOKEN_LOAD_KV_WEIGHT``
     - ``0.3``
     - Weight of resident KV tokens in the score.
   * - ``AIBRIX_TOKEN_LOAD_REQUEST_COST``
     - ``3500``
     - Fixed per-request cost added to every charge, in tokens.
   * - ``AIBRIX_TOKEN_LOAD_IMAGE_TOKENS``
     - ``1024``
     - Per-image token estimate added after the image URL or inline payload is excluded from the body-byte count. ``0`` disables the surcharge.
   * - ``AIBRIX_TOKEN_LOAD_AUDIO_TOKENS``
     - ``1024``
     - Per-audio-part token estimate. ``0`` disables the surcharge.
   * - ``AIBRIX_TOKEN_LOAD_VIDEO_TOKENS``
     - ``2048``
     - Per-video-part token estimate. ``0`` disables the surcharge.
   * - ``AIBRIX_TOKEN_LOAD_FILE_TOKENS``
     - ``2048``
     - Per-file token estimate for Responses ``input_file`` after ``file_data`` / ``file_url`` payload bytes are excluded from the body count. ``0`` disables the surcharge.
   * - ``AIBRIX_TOKEN_LOAD_TTL_SECONDS``
     - ``3600``
     - Maximum age of an outstanding charge before it is force-released.
   * - ``AIBRIX_TOKEN_LOAD_SESSION_TTL_SECONDS``
     - ``1800``
     - How long the last prompt size of a session is remembered for the session-delta charge. ``0`` turns the session-delta rule off.
   * - ``AIBRIX_TOKEN_LOAD_MAX_SESSIONS``
     - ``100000``
     - Maximum number of sessions remembered at once; new sessions beyond it are charged without a delta.

**When to use token_load:**

- Your prompt lengths vary widely (for example agentic or RAG traffic mixed with short chat) and you see a TTFT tail on some prefill pods under ``least_request``
- Prefix-cache locality matters less than balancing prefill compute, or your prefix cache hit rate is low

If prefix-cache locality does matter, use :ref:`hybrid_cache_load <pd-hybrid-cache-load-policy>` instead, which keeps this ledger and adds the cache lookup on top.

.. _pd-decode-prefix-affinity:

Decode Prefix Affinity (``cache_load``)
---------------------------------------

Multi-turn sessions resend a growing prompt. When a decode pod already holds the KV for an earlier turn, sending the next turn to the same pod saves KV transfer and decode-side recompute. The ``cache_load`` decode policy adds that preference on top of least-loaded scoring. It is opt-in and changes nothing unless you select it.

1. Select the policy with ``decodeScorePolicy: "cache_load"`` in ``routingConfig``, or gateway-wide with ``AIBRIX_DECODE_SCORE_POLICY=cache_load``.
2. Optionally set ``AIBRIX_DECODE_PREFIX_AFFINITY=true`` to start crediting decode pods before you select the policy. Selecting ``cache_load`` turns the crediting on by itself, so the flag is only a pre-warm switch.

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": {
              "routingStrategy": "pd",
              "routingConfig": {
                "decodeScorePolicy": "cache_load"
              }
            }
          }
        }

When crediting is active, the gateway records each admitted request's prefix hashes against its selected decode pod in the shared prefix index, on the same queued job as the prefill credit, applied in one pass. The two roles share one index; the ready-pod set each lookup already filters by keeps a decode pod key out of prefill scoring and a prefill pod key out of decode matching. A rejected request credits neither pod. A combined-role pod (one pod running both prefill and decode) is in both ready sets, so its credits are visible to both lookups. With crediting off, blocks carry no decode pod key and nothing extra is allocated.

Each decode pod is scored by load, discounted by how much of the prompt prefix it likely holds:

.. code-block:: text

    score = running_requests / max_running_requests + (1 - match_pct / 100) * weight

The lowest score wins. ``weight`` is ``AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT`` (default ``0.25``, range 0 to 1). With the default, a full prefix match beats a 10% load gap but loses to a 60% gap, so affinity nudges the choice and never overrides a hot pod. A decode match below ``AIBRIX_DECODE_MIN_MATCH_PCT`` (default ``10``, 0 disables, invalid values fall back to 10) counts as no match, unless the effective ``MinMatchPct`` (``AIBRIX_MIN_MATCH_PCT`` or a profile ``minMatchPct``) is above 0, which then replaces it, so a small shared prefix cannot pull every session onto one pod. A pod above the load cap, with under 10% free KV cache, or without a scraped KV usage metric gets no match credit. Under ``cache_load`` the decode load-imbalance fast path is skipped so the prefix match is always scored. The gateway exports ``pd_decode_prefix_match_total{result="hit|miss"}`` for decode picks made under affinity, and ``pd_prefix_update_dropped_total`` for prefix credits dropped when the update channel is full.

Why the default is cautious: the weight decides how much load a prefix match may override, and a heavier discount concentrates sessions on the pod that holds the prefix. At ``0.25`` a full match breaks a near tie and still loses to a 60% load gap, so on a fleet that is already busy the policy follows the least-loaded pick. The cluster runs on #3696 and #3701 measured the saving where the discount binds, at ``0.8``: 33 of 36 follow-up turns stayed on the same decode pod against 13 of 36 with affinity off, with ~26% less NIXL transfer and no overlap between the arms, while at ``0.25`` the discount rarely changed the pick. Raising the default would trade load spread for stickiness on every workload, including the ones with short prompts and no reuse, so it stays at the cautious weight until production-shaped TPOT evidence (the 4P8D matrix tracked on #3701) shows when that trade pays. Long multi-turn sessions on a decode fleet with headroom are the case where raising it toward ``0.5``-``0.8`` is worth measuring: compare the ``pd_decode_prefix_match_total{result="hit"}`` rate and the NIXL transfer against affinity off before changing it fleet-wide. The load cap, the free-KV withhold and the min-match floor below, not a small weight, are what keep affinity off an overloaded pod.

With ``AIBRIX_STATESYNC_ENABLED=true`` the decode credits replicate through the existing ``prefixcache`` sync; no extra namespace or wiring is needed. Every gateway replica should run with the same crediting setting; a replica with crediting off still ingests the decode keys but never matches against them.

For SGLang decode pods to actually reuse the prefix the gateway steered back to them, the decode server must run with ``--disaggregation-decode-enable-radix-cache`` (SGLang v1.0.0, default off); the sample manifests under ``samples/disaggregation/sglang/`` do not set it.

.. _pd-hybrid-cache-load-policy:

Hybrid Cache-Load Scoring Policy
--------------------------------

``hybrid_cache_load`` combines the prefix-cache lookup of ``prefix_cache`` with the token ledger of ``token_load``. ``prefix_cache`` always prefers the pod that holds the prompt's prefix, even when that pod is buried under long prompts and an idle neighbour would answer sooner; ``token_load`` ignores the cache and recomputes prefixes another pod already holds. The hybrid policy lets the cache decide between idle pods and the load decide between busy ones.

.. code-block:: text

    r        = match_percent / 100        (0 when below AIBRIX_MIN_MATCH_PCT)
    discount = 1 − r² × factor
    score    = load × discount            when load ≥ 1
    score    = discount                   when load < 1 (idle pod)

where ``load = active_tokens + kv_weight × kv_tokens`` is the same ledger ``token_load`` reads and ``factor`` is ``AIBRIX_HYBRID_CACHE_LOAD_FACTOR`` (default ``0.5``). Lower is better.

- On idle pods every score is a bare discount below 1, so the pod with the best prefix match wins outright.
- On busy pods the match only discounts the load. With the default factor a full match halves a pod's load, so a pod holding the prefix loses once it carries more than twice the load of an idle neighbour.
- The square keeps small matches from moving the decision: a 30 % match discounts by 4.5 %, a 70 % match by 24.5 %.

**Minimum match.** Prompts that share only a system prompt or a few template tokens would otherwise all attract to the pod that served the first of them. ``AIBRIX_MIN_MATCH_PCT`` (default ``0``, i.e. off) treats any match below the threshold as no match, both in the score and in the ``new_tokens`` charge. A value between ``30`` and ``60`` is a reasonable starting point when your system prompt is a small part of a typical request. The same variable also applies to ``prefix_cache`` scoring (there is no ``new_tokens`` charge there), where the effect is larger: its cache term spans ``10.0`` against a load term of ``1.0``, so without a threshold a 1 % incidental match outweighs the whole load range and the pod that served the first of a burst of cold prompts attracts the rest of the burst.

The charge lifecycle, the metrics and the ``AIBRIX_TOKEN_LOAD_*`` tunables are those of :ref:`token_load <pd-token-load-policy>`; the prefix-match rule of the ``new_tokens`` estimate applies, so a pod that already holds most of the prompt is charged only for the rest. Like ``prefix_cache``, the policy needs a tokenizer (``AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE``) and warms the prefix index with the selected pod after each request.

**Configuration**

.. code-block:: yaml

    annotations:
      model.aibrix.ai/config: |
        {
          "profiles": {
            "default": {
              "routingStrategy": "pd",
              "routingConfig": {
                "prefillScorePolicy": "hybrid_cache_load"
              }
            }
          }
        }

Or set gateway-wide via ``AIBRIX_PREFILL_SCORE_POLICY=hybrid_cache_load``.

.. list-table::
   :header-rows: 1
   :widths: 36 12 52

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_HYBRID_CACHE_LOAD_FACTOR``
     - ``0.5``
     - Discount a full prefix match applies to a pod's load, ``0`` to ``1``. Higher values favour cache affinity over balance; at ``1`` a fully matched pod scores ``0`` and always wins.
   * - ``AIBRIX_MIN_MATCH_PCT``
     - ``0``
     - Prefix-match percentage below which a match is ignored, ``0`` to ``100``. ``0`` disables the threshold. Also honoured by ``prefix_cache``.

**When to use hybrid_cache_load:**

- Multi-turn or shared-prefix traffic where prefix-cache hits are worth chasing, but prompt lengths vary enough that ``prefix_cache`` leaves some pods with a TTFT tail
- You already run ``token_load`` and want cache affinity back without giving up the load balance


Complete Example
----------------

This example shows a three-tier setup: prefill + decode pods for short prompts, and standard inference pods for long prompts or overflow.

**Prefill pod** (short prompts: 0–2048 tokens):

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
        role-name: prefill
        roleset-name: group-0
      annotations:
        model.aibrix.ai/config: |
          {
            "profiles": {
              "default": {
                "routingStrategy": "pd",
                "routingConfig": {
                  "promptLenBucketMinLength": 0,
                  "promptLenBucketMaxLength": 2048
                }
              }
            }
          }

**Decode pod** (paired with the prefill pod above):

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
        role-name: decode
        roleset-name: group-0
      annotations:
        model.aibrix.ai/config: |
          {
            "profiles": {
              "default": {
                "routingStrategy": "pd",
                "routingConfig": {
                  "promptLenBucketMinLength": 0,
                  "promptLenBucketMaxLength": 2048
                }
              }
            }
          }

**Standard inference pod** (long prompts: 2048+ tokens, and overflow):

.. code-block:: yaml

    metadata:
      labels:
        model.aibrix.ai/name: my-model
        model.aibrix.ai/port: "8000"
        model.aibrix.ai/engine: vllm
      annotations:
        model.aibrix.ai/config: |
          {
            "profiles": {
              "default": {
                "routingStrategy": "pd",
                "routingConfig": {
                  "combined": true,
                  "promptLenBucketMinLength": 2048
                }
              }
            }
          }

**Gateway plugin** (enable bucketing):

.. code-block:: yaml

    gatewayPlugin:
      container:
        envs:
          AIBRIX_PROMPT_LENGTH_BUCKETING: "true"


Pod Selection Algorithm
-----------------------

Once pods are partitioned into prefill, decode, and combined slices, the gateway selects the best target through a cascade of checks. Bucketing (when ``AIBRIX_PROMPT_LENGTH_BUCKETING=true``) runs first; load-imbalance and scoring steps run only when a PD pair is still in play.

**Step 0 — Prompt-length bucketing (optional)**

When bucketing is enabled, each roleset contributes to the bucket-filtered pool only when **both** its prefill and decode pods declare a range that includes the request's prompt length. Incomplete rolesets (missing decode or prefill) are skipped. If no complete bucket-matched pair exists — including when a decode pod is down in the matching bucket — the gateway routes to a ``combined: true`` pod whose range includes the prompt, or returns an error if none is available. When a bucket match exists but PD pods are heavily loaded while a combined pod is idle, ``shouldPickCombined()`` may select the combined pod instead.

**Step 1 — Prefill load-imbalance fast path**

If the difference between the maximum and minimum number of outstanding prefill requests across prefill pods exceeds ``AIBRIX_PREFILL_LOAD_IMBALANCE_MIN_SPREAD``, the gateway routes the prefill phase to the single least-loaded prefill pod and aligns the decode candidates to the same roleset.

**Step 2 — Decode load-imbalance fast path**

Three ordered checks run against decode pods. The first that fires selects a single decode pod and aligns the prefill candidates to its roleset. Steps 1 and 2 are independent: both can fire on the same request if both sides are imbalanced.

1. *Request count spread* — If ``max(running + pending) − min`` across metric-bearing pods ≥ ``AIBRIX_DECODE_LOAD_IMBALANCE_MIN_SPREAD``, route to the least-loaded pod. Pods without ``RealtimeNumRequestsRunning`` are excluded from the spread to avoid thundering-herd on freshly restarted pods; their pending-decode count is still tracked for the scoring step.

2. *Throughput spread* — If ``max(throughput) − min`` across metric-bearing pods > ``AIBRIX_DECODE_THROUGHPUT_IMBALANCE_MIN_SPREAD``, route to the lowest-throughput pod.

3. *Drain-rate score* — If all pods report a positive ``drain_rate``, score each pod as ``effective_running_reqs / drain_rate``. If ``max_score / min_score`` exceeds ``AIBRIX_DECODE_SCORE_RATIO_THRESHOLD``, route to the pod with the lowest score (fastest estimated queue drain).

**Step 2b — Adaptive bucket serving (optional)**

When ``AIBRIX_BUCKET_SERVE=true`` and bucketing is on, the gateway prefers the roleset a request
length is banded to (see `Adaptive Bucket Serving`_). The preference only applies when that roleset
still has both prefill and decode candidates after steps 1 and 2; otherwise the fast paths' choice
stands.

**Step 3 — Prefill scoring**

Each prefill pod is scored by the selected policy. Pods with a request count more than ``N`` standard deviations above the mean are skipped (``N = AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR``), and so are pods with a request count above ``c × (mean + 1)`` (``c = AIBRIX_PREFILL_LOAD_CAP_FACTOR``). The standard-deviation check cannot skip any pod in a pool of five or fewer prefill pods at ``N = 2``; the cap applies at any pool size. The lowest-scoring pod per roleset is kept as the roleset's prefill candidate.

- ``prefix_cache`` (default): ``score = (100 − prefix_match_percent) × 0.1 + req_count / max_req_count`` — lower score means more cache hits and less load. Matches below ``AIBRIX_MIN_MATCH_PCT`` count as ``0``.
- ``least_request``: ``score = req_count``.
- ``conductor``: estimates TTFT from queue time, cached prefix time, and unmatched prefill time; see `Conductor Scoring Policy`_.
- ``token_load``: ``score = active_tokens + kv_weight × kv_tokens`` — the token-weighted load the router has charged to the pod; see :ref:`Token Load Scoring Policy <pd-token-load-policy>`.
- ``hybrid_cache_load``: ``score = load × (1 − (prefix_match_percent / 100)² × factor)``, or just the discount when the pod is idle — cache affinity decides between idle pods, load between busy ones; see :ref:`Hybrid Cache-Load Scoring Policy <pd-hybrid-cache-load-policy>`.

**Step 4 — Decode scoring**

Each decode pod is scored by the selected policy. Pods without ``RealtimeNumRequestsRunning`` receive a cold-start score (``1.0 + pending_decode_count``) when at least one sibling pod already has metrics, so they compete fairly without attracting all traffic immediately.

- ``load_balance`` (default): ``score = (w_run × norm_reqs + w_thru × (1 − norm_throughput)) / norm_free_gpu``, where norms are relative to the batch maximum; lower is better. Its former name, ``load_balancing``, is still accepted.
- ``least_request``: ``score = running_reqs + pending_decode_count``.
- ``conductor``: estimates TBT from current throughput, batch scaling, and GPU pressure; see `Conductor Scoring Policy`_.
- ``token_load``: ``score = decode_tokens + generated_tokens``; see :ref:`Token Load Scoring Policy <pd-token-load-policy>`.

**Scorer lists**

Either side can blend several scorers, written like a multi-strategy routing string: comma-separated ``name:weight`` entries, with the weight defaulting to ``1``. Lists are opt-in: each side scores with a single policy unless configured otherwise. For example:

.. code-block:: json

    "routingConfig": {
      "prefillScorePolicy": "prefix_cache:5,least_request:4",
      "decodeScorePolicy": "load_balance:2,least_request:1"
    }

``AIBRIX_PREFILL_SCORE_POLICY`` and ``AIBRIX_DECODE_SCORE_POLICY`` take the same values. A prefill list takes ``prefix_cache`` and ``least_request``; a decode list takes ``load_balance``, ``least_request`` and custom registered policies.

Each scorer scores a roleset's pods with that roleset's own maxima (running requests, throughput, free KV cache), and its scores are normalized across that roleset's pods and averaged by weight. The blended score picks the pod within the roleset, so another roleset's load does not change which pod a roleset picks. Of two pods of a roleset with equal blended scores, the one with fewer requests wins. With only two candidate pods, normalization keeps just which pod each scorer prefers: when two scorers disagree, the heavier one wins, and at equal weights the two tie.

Step 5 does not compare rolesets by the blended score: it uses the first listed scorer's own score of each roleset's picked pods, as when that scorer is configured alone. The order of a list therefore matters, unlike in a multi-strategy routing string: list first the scorer that should decide between rolesets. A blended score would not do here, because normalization can turn a difference of one request into the whole range, enough to outweigh a prefix-cache match.

**Step 5 — Final pair selection**

For each roleset with both a prefill and decode candidate, the gateway computes:

.. code-block:: text

    final_score = prefill_score / max_prefill_score + decode_score / max_decode_score

The roleset with the lowest combined score wins. The selected prefill and decode pods always come from the same roleset.


Environment Variables
---------------------

These are set on the **gateway plugin** deployment.

.. list-table::
   :header-rows: 1
   :widths: 42 15 43

   * - Variable
     - Default
     - Description
   * - ``AIBRIX_PROMPT_LENGTH_BUCKETING``
     - ``false``
     - Enable prompt-length bucket matching for prefill, decode, and standard inference pods.
   * - ``AIBRIX_BUCKET_SERVE``
     - ``false``
     - Enable adaptive bucket serving on top of prompt-length bucketing.
   * - ``AIBRIX_BUCKET_SERVE_MODE``
     - ``throughput``
     - Objective of the adaptive cut points: ``throughput`` (prompt token mass) or ``rps`` (request counts). An unknown value keeps the default.
   * - ``AIBRIX_ENCODE_SELECTION_POLICY``
     - ``round_robin``
     - How the encode stage picks an encode pod for each media item: ``round_robin``, or ``least_request`` for the encode pod with the fewest items in flight. Environment only.
   * - ``AIBRIX_PREFILL_REQUEST_TIMEOUT``
     - ``30``
     - Seconds before a prefill request to a prefill pod times out.
   * - ``AIBRIX_PREFILL_SCORE_POLICY``
     - ``prefix_cache``
     - Default scoring policy for selecting prefill pods. ``prefix_cache``, ``least_request``, ``conductor``, ``token_load``, ``hybrid_cache_load``, or a scorer list.
   * - ``AIBRIX_TOKEN_LOAD_KV_WEIGHT``
     - ``0.3``
     - ``token_load`` and ``hybrid_cache_load``. Weight of resident KV tokens in the prefill score. Must be positive.
   * - ``AIBRIX_TOKEN_LOAD_REQUEST_COST``
     - ``3500``
     - ``token_load`` and ``hybrid_cache_load``. Fixed per-request cost, in tokens, added to every prefill charge. Must be positive.
   * - ``AIBRIX_TOKEN_LOAD_TTL_SECONDS``
     - ``3600``
     - ``token_load`` and ``hybrid_cache_load``. Charges older than this are force-released and logged; must exceed the longest legitimate request. Must be positive.
   * - ``AIBRIX_TOKEN_LOAD_SESSION_TTL_SECONDS``
     - ``1800``
     - ``token_load`` and ``hybrid_cache_load``. How long the last prompt size of an ``x-aibrix-session-key`` session is remembered for the session-delta charge. ``0`` turns the session-delta rule off; otherwise must be positive.
   * - ``AIBRIX_TOKEN_LOAD_MAX_SESSIONS``
     - ``100000``
     - ``token_load`` and ``hybrid_cache_load``. Maximum number of sessions remembered at once for the session-delta charge. Must be positive.
   * - ``AIBRIX_HYBRID_CACHE_LOAD_FACTOR``
     - ``0.5``
     - ``hybrid_cache_load`` only. Discount a full prefix match applies to a pod's token load, ``0`` to ``1``. ``1`` makes a fully matched pod always win; ``0`` turns the discount off.
   * - ``AIBRIX_MIN_MATCH_PCT``
     - ``0``
     - ``prefix_cache`` and ``hybrid_cache_load``. Prefix matches below this percentage are ignored, ``0`` to ``100``. ``0`` disables the threshold.
   * - ``AIBRIX_DECODE_TOKEN_LOAD_OUTPUT_GROWTH``
     - ``true``
     - ``token_load`` decode policy only. Adds an estimate of the output generated so far to the decode score. ``false`` scores prompt tokens only.
   * - ``AIBRIX_TOKEN_LOAD_SHARED_LEDGER``
     - ``true``
     - ``token_load`` decode policy only, with Redis configured. Shares the decode ledger across gateway replicas through Redis. ``false`` keeps it local to each replica.
   * - ``AIBRIX_DECODE_TOKEN_LOAD_CAPACITY_AWARE``
     - ``true``
     - ``token_load`` decode policy only. Scales each decode pod's score by its KV capacity, read from the engine metrics, so pods of different sizes are compared by how full they are. ``false`` compares token counts.
   * - ``AIBRIX_DECODE_SCORE_POLICY``
     - ``load_balance``
     - Default scoring policy for selecting decode pods. ``load_balance``, ``least_request``, ``conductor``, ``token_load``, or a scorer list.
   * - ``AIBRIX_KV_CONNECTOR_TYPE``
     - ``shfs``
     - vLLM KV transfer adapter. ``shfs`` for GPU (SHFS/KVCacheManager), ``nixl`` for Neuron. TRT-LLM transfer backends are configured on the workers.
   * - ``AIBRIX_PREFILL_LOAD_IMBALANCE_MIN_SPREAD``
     - ``16``
     - Minimum request-count spread between prefill pods before load-imbalance routing kicks in.
   * - ``AIBRIX_PREFILL_LOAD_CAP_FACTOR``
     - ``1.5``
     - Prefill pods with more than ``c × (mean + 1)`` in-flight prefill requests are skipped, where ``c`` is this factor. A factor between ``0`` and ``1`` is treated as ``1``; ``0``, negative or unparsable values use the default ``1.5``. To effectively disable the cap, set a large value such as ``100``. Lower values give up more prefix-cache affinity: with random (Poisson) load and no hot pod, ``1.5`` skips at least one pod on up to about 10% of requests with 4 prefill pods and about 20% with 6. ``2`` skips less often but cannot fire in a two-pod pool.
   * - ``AIBRIX_DECODE_LOAD_IMBALANCE_MIN_SPREAD``
     - ``16``
     - Minimum ``(max − min)`` running request count spread between decode pods before request-count load-imbalance routing kicks in.
   * - ``AIBRIX_DECODE_THROUGHPUT_IMBALANCE_MIN_SPREAD``
     - ``2048``
     - Minimum ``(max − min)`` token throughput spread (tok/s) between decode pods before throughput-based load-imbalance routing kicks in.
   * - ``AIBRIX_DECODE_SCORE_RATIO_THRESHOLD``
     - ``1.5``
     - ``max_drain_score / min_drain_score`` ratio above which the drain-rate routing fast path is triggered. Score for each pod is ``effective_running_reqs / drain_rate``.
   * - ``AIBRIX_DECODE_LB_WEIGHT_RUNNING``
     - ``1.0``
     - Weight applied to the normalized running-request term in the ``load_balance`` decode score numerator.
   * - ``AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT``
     - ``1.0``
     - Weight applied to the normalized inverse-throughput term in the ``load_balance`` decode score numerator.
   * - ``AIBRIX_TRT_MACHINE_ID``
     - ``0``
     - 10-bit machine ID used in Snowflake-style ``disagg_request_id`` generation for TensorRT-LLM (valid range: ``[0, 1024)``). Must differ between gateway processes sharing TRT workers.
   * - ``AIBRIX_TRT_SCHEDULE_STYLE``
     - ``context_first``
     - TRT-LLM dispatch mode: ``context_first`` or ``generation_first``. Set on the gateway plugin; read at PD router initialization. ``generation_first`` requires the Python KV-cache transceiver on both worker roles. An unrecognized value is logged and falls back to ``context_first``.

.. seealso::

   :doc:`gateway-plugins`
       Gateway routing reference, including config profiles and per-request PD knobs.
   :doc:`prefix-cache-aware-routing`
       Prefix index used by ``prefix_cache`` and ``hybrid_cache_load`` prefill scoring.
   :doc:`agentic-routing`
       ``x-aibrix-session-key`` for session-delta charging under ``token_load``.
   :doc:`../../designs/aibrix-stormservice`
       StormService, the orchestration layer behind PD disaggregation.
