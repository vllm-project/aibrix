.. _canary-routing:

===============
Canary Routing
===============

Canary routing sends a controlled slice of traffic to pods that run a new model
version, engine version, or engine flags, and guarantees that this traffic never
lands on a production pod. Production traffic keeps using every healthy pod,
canary pods included, so canary capacity is not wasted.

v1 supports one canary group per model. Weighted splitting of production
traffic, automatic promotion or rollback, and production-only exclusion are not
supported.

Mark canary pods
----------------

Label the pods of the canary deployment:

.. code-block:: yaml

   metadata:
     labels:
       model.aibrix.ai/name: my-model
       model.aibrix.ai/canary: "true"

Pods without the label, or with any other value, are production pods.

Mark canary requests
--------------------

Send a normal chat completions request with the canary header:

.. code-block:: bash

   curl -v http://${ENDPOINT}/v1/chat/completions \
   -H "x-aibrix-canary: true" \
   -H "Content-Type: application/json" \
   -d '{
       "model": "your-model-name",
       "messages": [
           {"role": "user", "content": "Tell me about AIBrix"}
       ]
   }'

A routed response reports the selected pod in ``target-pod`` and its address in
``target-pod-ip``, which confirms that the request was served by a canary pod:

.. code-block:: text

   HTTP/1.1 200 OK
   content-type: application/json
   target-pod: my-model-canary-6d9f7c8b5-x2k4p
   target-pod-ip: 10.0.0.23:8000

Only ``true`` is accepted. Any other value, including ``false``, is rejected
with ``400`` and the ``invalid_canary_header`` error code, so a later meaning
for ``false`` or for a named canary group cannot arrive silently. The match is
exact: ``TRUE`` is rejected. Optional whitespace around an HTTP field value is
removed before the gateway sees it, so `` true `` is treated as ``true``. A
request without the header is production traffic. While the feature is enabled,
the header is removed before the request reaches the engine.

Enable the feature
------------------

.. code-block:: text

   AIBRIX_GATEWAY_CANARY_ROUTING_ENABLED=true

The feature defaults to ``false``. While it is off the header is ignored and
routing costs nothing extra.

Routing rules
-------------

.. list-table::
   :header-rows: 1
   :widths: 40 60

   * - Request
     - Candidate pods
   * - Production (no header)
     - All routable pods for the model
   * - Canary (``x-aibrix-canary: true``)
     - Routable pods carrying ``model.aibrix.ai/canary: "true"`` only
   * - Canary, no routable canary pod
     - ``503`` with the ``x-aibrix-error-no-canary-backends`` header

A canary request never falls back to a production pod. The filter is applied
before pod selection, so session affinity, prefix-cache and least-request
scoring, the replica-inflight filter, PD selection and retries all see canary
pods only. A rejected canary request is answered before the model RPS charge, so
it does not consume an RPS slot.

When a canary request resolves to no routing strategy (``RouterNotSet``, the
default of many deployments), the gateway routes it with ``least-request`` over
the canary pods and logs that it did so. Without this, the request would be
delegated to the HTTPRoute, which does not pin a pod.

Interaction with existing features
----------------------------------

**Engine detection and path rewriting.** For a canary request, the engine label
and any engine-specific path rewrite are read from the canary pods, so a canary
that changes the engine behaves as that engine. Production traffic can land on
canary pods, so a model must not mix engine types between production and canary
pods in v1.

**Config profiles.** The model config profile is resolved from the full pod
list, before the canary filter. A canary pod cannot carry a config profile of
its own in v1; use the model-wide profile.

**External routing.** The ``external`` strategy receives the canary-filtered
candidate list, and a decision that names a pod outside it is rejected. When the
external router falls back, the fallback router receives the same filtered list.

**Video jobs.** A follow-up to an asynchronous video job is pinned to the pod
that created the job. A canary job's follow-ups stay on its canary pod, and a
follow-up that carries the canary header for a production job still goes to the
job's pod instead of returning the canary ``503``.

**Prefill/decode (PD).** Canary filtering happens before PD selection, so a
canary request never reaches a production pod. A canary request whose canary
pods cannot form a complete prefill/decode roleset gets the generic not-ready
error rather than the canary ``503``.

**Rate limits.** ``requestsPerSecondPerReplica`` still counts every routable
replica, canary included.

**Session affinity.** ``x-session-id`` stays a single header: a canary request
that carries a production pod's session id does not find that pod in the
canary-filtered list, so affinity re-routes it to a canary pod and rewrites the
header. The server-side pin for ``x-aibrix-session-key`` is scoped by the canary
marker, so a canary request never overwrites the production pin (or the reverse)
and the production key keeps its historical shape.

Metrics
-------

While the feature is enabled, the post-routing request counters
``gateway_request_model_success_total`` and ``gateway_request_model_fail_total``
carry a ``canary`` label with the value ``true`` or ``false``, so canary and
production outcomes can be compared.
