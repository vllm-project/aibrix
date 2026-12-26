.. _deploying-gateway:

===================
Deploying Gateway
===================

This guide covers production deployment configuration for the AIBrix gateway components.

Configuring Resources and Replica Count
----------------------------------------

For production deployments, we recommend tuning replica counts and resource allocations for both
the **Gateway Plugin** and the **Envoy Proxy** data plane.

The default manifests and chart ship a single replica with ``maxUnavailable: 1``
for both components. That is a development setting: a rollout removes the old
Pod as the new one starts and fails requests until the replacement is ready.
Use the settings in this guide for production.

Gateway Plugin
~~~~~~~~~~~~~~

The gateway plugin (``gatewayPlugin``) handles request routing logic and external processing.
Set ``replicaCount`` and container resources in your ``values.yaml`` override:

.. code-block:: yaml

    gatewayPlugin:
      replicaCount: 3
      container:
        resources:
          limits:
            cpu: "16"
            memory: 32Gi
          requests:
            cpu: "16"
            memory: 32Gi

Gateway Plugin Kubernetes API Throttling
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Configure the gateway plugin's API server request rate using container arguments
in ``config/gateway/gateway-plugin/gateway-plugin.yaml``:

.. code-block:: yaml

    containers:
      - name: gateway-plugin
        args:
          - --kube-api-qps=5
          - --kube-api-burst=10

``--kube-api-qps`` defaults to ``rest.DefaultQPS`` (5 requests per second), and
``--kube-api-burst`` defaults to ``rest.DefaultBurst`` (10 requests). Both must be
greater than zero; QPS must also be finite and remain positive when represented
as a float32. Invalid values cause the plugin to exit during startup.

The plugin applies these values to its shared Kubernetes REST configuration
before creating the core Kubernetes and Gateway API clients. Each client uses
the same settings with its own rate limiter; this is not a combined request
budget. This configuration is also used when initializing the plugin's Kubernetes
caches. These flags control API server traffic, not inference request QPS.

Gateway Plugin Graceful Shutdown
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

On SIGTERM or SIGINT, the plugin marks gRPC health as ``NOT_SERVING`` and drains
existing gRPC streams before stopping gateway services, state synchronization,
and cache workers. ``--graceful-shutdown-timeout`` bounds this drain and forces
remaining RPCs to stop at its deadline. It defaults to ``20s`` and must be
positive, leaving 10 seconds for cleanup within the default Kubernetes
30-second termination grace period.

For longer streams, enable ``gatewayPlugin.gracefulShutdown.enabled`` in the
Helm chart and set ``gateway.envoyAsSideCar=false``. This requires a rebuilt
gateway image containing the standalone ``/prestop`` binary. This command waits for
endpoint propagation, then polls the Pod-local ``gateway_in_flight_requests``
metric until three consecutive valid zero samples or its deadline. The plugin
initializes the metric to zero so a Pod that has never served a request can
drain. Missing or invalid samples and fetch failures reset the zero count.

The command accepts ``--metrics-url``, ``--propagation-delay``, ``--timeout``,
and ``--poll-interval``. The last three flags accept Go durations such as ``10s``;
the Helm values remain integer seconds. Each fetch bypasses proxies, rejects
redirects, and is limited to 5 seconds and the remaining hook budget. Responses
larger than 8 MiB are treated as failed fetches. Upgrade the image and chart
together; custom hooks invoking ``/prestop.sh`` must switch to ``/prestop``.
The image no longer includes the shell hook or BusyBox. The existing
``/gateway-plugins prestop`` subcommand remains available for custom hooks;
the chart uses the smaller binary to avoid gateway package initialization.

The Helm hook defaults to a 300-second total budget, including a 10-second
propagation delay, and polls every 2 seconds. When enabled, the chart sets
``--graceful-shutdown-timeout`` from ``grpcDrainTimeoutSeconds`` (30 seconds by
default). Set ``terminationGracePeriodSeconds`` to at least ``timeoutSeconds +
grpcDrainTimeoutSeconds + 10``. The 10-second cleanup reserve is a minimum:
with ``AIBRIX_STATESYNC_ENABLED=true``, state synchronization alone can wait up
to 90 seconds, while HTTP shutdown and the OpenTelemetry flush can each take
another 5 seconds. Increase the Pod grace period to cover the enabled services.

The hook and its rollout settings are disabled by default. Enabling the hook
sets ``maxUnavailable: 0``, ``maxSurge: 1``, and ``minReadySeconds: 10``; reserve
capacity for the extra Pod. The bounded gRPC drain and shutdown ordering apply
to rebuilt gateway images even when the Helm hook is disabled.

Configure separately deployed Envoy proxies with
``gateway.envoyProxy.gracefulShutdown.enabled``. This requires Envoy Gateway
v1.2.0 or later with matching ``EnvoyProxy`` CRDs, uses its native shutdown
manager, and preserves its generated lifecycle hooks. Upgrade the controller
and CRDs together: older CRDs may prune ``spec.shutdown`` without enabling
draining. Recheck the generated hooks and shutdown-manager arguments when
upgrading Envoy Gateway. See the
`Helm chart shutdown settings <https://github.com/vllm-project/aibrix/blob/main/dist/chart/README.md#gateway-plugin-graceful-shutdown>`_
for configuration examples and budget constraints. Validate plugin and Envoy
rolling updates separately with long SSE streams, including an idle Pod and
an over-budget stream; keep the other gateway components and model backends
available during each test.

Even with the hook and multiple replicas, a rollout remains best-effort: a
handful of requests can still fail and streams can be cut at the moment new
gateway policies are applied to the running proxy, and when the old plugin Pod
is removed after its replacement is ready. Budget for this in upgrade windows.

Gateway Plugin Model Discovery and Listing
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

The plugin can omit Kubernetes resource types that it does not serve. The
following options keep Pod discovery and select a list containing only models
with a ready Pod:

.. code-block:: yaml

    containers:
      - name: gateway-plugin
        args:
          - --watch-model-adapters=false
          - --watch-model-claims=false
          - --model-list-mode=ready-pods

Adapter and ModelClaim watching both default to ``true``. Disabling adapter
watching avoids listing or watching its CRD and removes it from required cache
sync. Disabling claim watching also ignores ModelClaim runtime annotations on
Pods when building the model cache. These options do not remove either feature
from deployments that leave it enabled.

``--model-list-mode`` defaults to ``known``, which retains the existing cached
model-name list. ``ready-pods`` includes a name when at least one associated
Pod has an IP, is Ready, and is neither terminating nor draining. This Pod
check does not verify an adapter's load status, HTTPRoute acceptance, or a
complete prefill/decode pair. An empty cache returns an empty list.

To require a recent Kubernetes discovery snapshot before returning the list,
set a positive ``--model-list-discovery-max-age`` duration. For example:

.. code-block:: yaml

    containers:
      - name: gateway-plugin
        args:
          - --model-list-mode=ready-pods
          - --model-list-discovery-max-age=5m

The duration is the maximum age of a successful verification, not a polling
interval; zero (the default) preserves the existing behavior. The first list
request, and the first request after that age expires, obtains a current,
paginated Kubernetes LIST of Pods and enabled ModelAdapters and compares it
with events already applied to the gateway cache. Only one verification runs
at a time. A failed or mismatched LIST, a request timeout, or a reported watch
error invalidates the previous proof. The endpoint returns HTTP 503 with a
``service_unavailable`` error until a later verification succeeds; retries
after failure are limited to once every five seconds. A healthy installation
with no models still returns HTTP 200 with an empty list. Each gateway replica
performs its own verification, so choose the duration with API-server load in
mind. The verification request has a ten-second timeout.

With verification enabled, the plugin opens its HTTP listener before initial
discovery completes and returns the same 503 while its cache is unavailable.
This only covers requests that reach the plugin; when no gateway process or
ready Service endpoint is reachable, the front proxy controls the response.

The gateway plugin serves both ``GET /v1/models`` and ``GET /v1/models/`` on
its HTTP port, including query strings, through the same handler without
redirects. The standard Kubernetes Envoy route still sends model-list requests
to the metadata service; route them to the plugin HTTP port if clients should
receive the plugin's list. For the default Kustomize installation, this optional
HTTPRoute sends both ``/v1/models`` and ``/v1/models/`` to the plugin Service on
port 8080. These exact matches take precedence over the existing metadata
route's prefix match, while ``/v1/files`` and
``/v1/batches`` keep their existing destination:

.. code-block:: yaml

    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    metadata:
      name: gateway-plugin-model-list
      namespace: aibrix-system
    spec:
      parentRefs:
        - name: aibrix-eg
      rules:
        - matches:
            - path:
                type: Exact
                value: /v1/models
            - path:
                type: Exact
                value: /v1/models/
          backendRefs:
            - name: aibrix-gateway-plugins
              port: 8080

Apply the route only when you intend to expose the plugin's list. Confirm its
``Accepted`` and ``ResolvedRefs`` conditions before relying on it. The route
does not change whether the plugin returns ``known`` or ``ready-pods``; that
choice comes from ``--model-list-mode``.

Gateway Plugin Discovery Staleness
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Each gateway replica keeps its own copy of the Pod list, fed by a Kubernetes
watch. If one replica loses its connection to the API server, the watch is
retried in the background and the replica keeps routing on the Pod list it had,
including Pods that have since been deleted. Its health status does not change,
and at the default log level nothing is logged.

To make this visible, every replica checks the API server independently of
watch events:

- **Reachability** (always on): one ``LIST pods`` with ``limit=1`` every
  interval, as a consistent read (the API server confirms etcd's current
  revision). Each check is bounded by half the interval, so checks never
  overlap. It costs one small request per interval per replica and needs no
  permission beyond what the gateway role already has.
- **Consistency** (only with ``--model-list-discovery-max-age``): the
  verification described in the previous section, run on its own schedule
  instead of only when ``/v1/models`` is called. It makes a full LIST at most
  once per max age, now even when nobody calls ``/v1/models``, and keeps that
  verification's ten-second timeout. After a failure it waits twice as long
  before the next attempt, up to five minutes, so a LIST that is too slow for a
  large cluster is not repeated every interval. When reachability recovers
  after a failure, the wait starts over at one interval plus a random delay of
  up to one interval, so replicas do not all send a full LIST at once.

.. code-block:: yaml

    containers:
      - name: gateway-plugin
        args:
          - --discovery-check-interval=10s   # default; 0 disables the check
          - --discovery-unreachable-threshold=30s  # default; at least twice the interval

The check exports these metrics:

- ``aibrix_gateway_discovery_reachability_age_seconds``: seconds since the
  reachability check last succeeded.
- ``aibrix_gateway_discovery_unreachable``: 1 once that age reaches
  ``--discovery-unreachable-threshold``, otherwise 0.
- ``aibrix_gateway_discovery_consistency_last_verified_age_seconds``: seconds
  since the cache last matched a full LIST, whether this check or a
  ``/v1/models`` request ran it. Only with the consistency check.
- ``aibrix_gateway_discovery_watch_progress_age_seconds``: seconds since the
  Pod informer's resource version last moved, whether by a watch event, a watch
  bookmark, or a relist. It is sampled once per interval, so it can read up to
  one interval high. It covers the Pod watch only, not ModelAdapters. Exported
  only when the API server is Kubernetes 1.31 or newer (see below).
- ``aibrix_gateway_discovery_watch_progress_supported``: 1 when the watch
  progress age is exported, 0 when it is not.
- ``aibrix_gateway_discovery_verification_failures_total``: failed checks, by
  ``check`` (``reachability`` or ``consistency``).

Only reachability drives the unreachable gauge. The consistency check requires
an exact match, so a Pod or ModelAdapter change during its LIST fails it on a
healthy replica; a single failure is expected during rollouts. A consistency
age that keeps rising, while reachability succeeds, means the cache is not
converging. Because failed checks back off for up to five minutes, a few
failures in a row can raise the age to about five minutes plus the max age on a
healthy replica, so set any alert on it above that.

The watch progress age is the signal for a watch that is connected but stuck,
and it costs no request: the check reads how far the informer has got. Every
Pod change resets it. With no Pod changes, it moves only on watch bookmarks,
which the API server sends about once a minute, and a bookmark carries a newer
resource version only if something advanced the API server's Pod watch cache
since the last one. On idle test API servers running Kubernetes 1.31 and 1.37,
the reachability LIST did that: the version moved about every 60 seconds while
the check ran and never stood still for more than about 61 seconds. Without the
check, an idle Pod watch on 1.31 stopped moving: in one run it stood still for
300 seconds, and in another it moved once, after about a minute, and then stood
still for 310 seconds. That is why the gauge exists only when the check runs.

On Kubernetes 1.29 the check did not help: an idle Pod watch got no advancing
bookmark in 300 seconds, with or without it, so the age would keep rising on a
healthy replica. The gateway therefore reads the API server version once at
startup and exports the age only on 1.31 or newer. On older versions, and when
the version cannot be read, it exports no age, sets
``aibrix_gateway_discovery_watch_progress_supported`` to 0, and logs the
detected version. 1.30 was not measured and counts as older. The 1.31 floor
comes from behaviour observed on test API servers, not from a known mechanism.
If a newer cluster shows a rising age while Pods are quiet, treat the signal as
unsupported there. The version is read only at startup, so after upgrading the
API server to 1.31, restart the gateway to start exporting the age.

Alert when it exceeds three minutes, about three bookmark periods, while the
replica still reaches the API server:

.. code-block:: yaml

    - alert: AIBrixGatewayDiscoveryWatchStalled
      expr: |
        max by (pod) (aibrix_gateway_discovery_watch_progress_age_seconds) > 180
          and on (pod) max by (pod) (aibrix_gateway_discovery_unreachable) == 0

The bookmark period is internal to the API server and cannot be configured, so
keep the threshold a multiple of it rather than tightening it. Below 1.31 the
age is not exported, so this alert never fires there; check the supported gauge
to tell that apart from a healthy watch.

Before you turn the alert on in production, watch the gauge for a while on your
own API server version, with the reachability check on and Pods quiet, and
confirm that its peaks stay near one bookmark period (about 60 to 70 seconds).
The numbers above come from test API servers, not from production clusters.

Alert on the unreachable gauge. One replica reporting it while others do not
has lost its own connection; every replica at once points at the API server:

.. code-block:: yaml

    - alert: AIBrixGatewayDiscoveryUnreachable
      expr: max by (pod) (aibrix_gateway_discovery_unreachable) == 1
      for: 1m

The threshold absorbs a normal watch reconnect, so keep it above the time one
takes. The ``for`` clause then requires it to stay unreachable, so with the
defaults the alert fires after about 90 seconds without a successful check.

What the check does not prove:

- Reachability proves the API server answers this replica. It does not prove
  the watch is delivering events. A watch that is connected but stuck shows in
  the watch progress age, and in the consistency age when that check is on.
- A watch progress age that stays low proves the Pod watch delivered at least
  a bookmark recently, not that every Pod event arrived. Only the consistency
  check compares the cache with the API server. A stuck watch on a reachable
  API server could not be reproduced in testing, so the alert above has not
  been seen to fire on one.
- Reporting unreachable does not change routing, and does not change
  readiness unless ``--readiness-follows-discovery`` is set (see below).
  Without it, the replica stays in the Service endpoints and keeps routing on
  its last known Pod list.

In standalone mode there is no API server, so no check runs and no discovery
metric is reported.

Taking a Stale Replica Out of Rotation
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

With ``--readiness-follows-discovery`` (off by default), a replica that cannot
read from the API server reports the ``gateway-plugin`` gRPC health service
``NOT_SERVING``, so Kubernetes removes it from the Service endpoints, but only
while enough of its peers can still read from the API server. If every
replica is cut off, for example during an API server outage, all of them stay
ready, because removing them all would fail every request.

.. code-block:: yaml

    containers:
      - name: gateway-plugin
        args:
          - --readiness-follows-discovery
        readinessProbe:
          grpc:
            port: 50052
            service: gateway-plugin   # the chart and manifests set this
        livenessProbe:
          grpc:
            port: 50052               # liveness stays on the default service

The readiness probe checks ``gateway-plugin``, and the liveness probe the
default service, so a stale replica leaves rotation without being restarted.
Without the flag the two services report the same status, so the probe change
alone changes nothing.

How a replica decides:

- After each discovery check, every replica records itself in Redis as live,
  and, if the check passed and it is in rotation, as fresh. Scores use the
  same Redis-corrected clock as the running-requests heartbeat, so clock skew
  between gateway Pods does not decide who is stale.
- A replica is live for three check intervals after its last entry, and
  fresh for one interval less than ``--discovery-unreachable-threshold``
  after its last passing check started. Replicas check at different moments
  within each interval, so when every replica is cut off at once, the first
  to become unreachable already sees no fresh peer and stays in rotation.
- A replica leaves rotation when ``aibrix_gateway_discovery_unreachable`` is
  1 and fresh replicas are at least half of the live ones, counting itself as
  live.
- It returns after two reachability checks in a row pass, or at once if fewer
  than half of the live replicas are fresh, or if Redis cannot be read.

With three replicas, one stale replica leaves, while two or three stale
replicas all stay. With two replicas, one stale replica leaves and the other
takes all traffic. A single replica never leaves. The chart runs one replica
by default, so the flag has an effect only with two or more.

``aibrix_gateway_discovery_readiness_withheld`` is 1 while the flag holds a
replica out of rotation. Each change is logged at the default level with the
fresh and live counts.

What it does not do:

- It acts on reachability only. A replica whose watch is connected but stuck
  stays in rotation.
- It does not change routing on stale data, and it does not help a replica
  that never synced: the gRPC listener still opens only after the first sync.
- It relies on Redis. When Redis cannot be read, replicas stay in rotation.
- Staying ready does not mean every request succeeds during an outage. A
  request that names no routing strategy also checks the model's HTTPRoute,
  and once the cached result expires (30 seconds by default,
  ``AIBRIX_HTTPROUTE_CACHE_TTL``) that check needs the API server, so such
  requests fail with 503. Requests that name a routing strategy are routed on
  the last known Pod list.
- After SIGTERM the health status stays ``NOT_SERVING``; a passing check does
  not bring it back.

Envoy Proxy
~~~~~~~~~~~

The Envoy proxy (``gateway.envoyProxy``) is the data-plane component managed by Envoy Gateway.
Set ``replicas`` and per-container resources as follows:

.. code-block:: yaml

    gateway:
      envoyProxy:
        replicas: 3
        container:
          envoy:
            resources:
              limits:
                cpu: "8"
                memory: 16Gi
              requests:
                cpu: "8"
                memory: 16Gi

Enabling Redis for Multi-Replica Deployments
---------------------------------------------

When running more than one gateway plugin replica, shared state is required so that all
instances agree on routing decisions (e.g. prefix-cache block assignments, rate-limit counters).
Two settings must both be configured:

1. **Connect to Redis** — the gateway plugin reads the ``REDIS_HOST`` environment variable at
   startup. If the variable is unset or Redis is unreachable, each replica operates with
   in-process state only, which causes inconsistent routing across pods.

2. **Enable cross-replica state sync** — setting ``AIBRIX_STATESYNC_ENABLED=true`` activates
   the Redis-backed delta-sync mechanism that propagates prefix-cache state across replicas.
   Without this flag, the gateway connects to Redis for other purposes (e.g. rate limiting)
   but **does not** synchronize prefix-cache routing state between pods, so multi-replica
   ``prefix-cache`` routing will still produce inconsistent decisions.

Enable both by updating your ``values.yaml`` override:

.. code-block:: yaml

    gatewayPlugin:
      dependencies:
        redis:
          host: ""   # leave empty to use the chart-managed Redis (aibrix-redis-master)
          port: 6379
      container:
        envs:
          AIBRIX_STATESYNC_ENABLED: "true"

The Helm chart sets ``REDIS_HOST`` automatically from ``gatewayPlugin.dependencies.redis.host``,
defaulting to ``<release-name>-redis-master`` when the field is empty. For an external Redis
cluster, set ``host`` to the service hostname or IP of your Redis endpoint.

.. note::
    ``AIBRIX_STATESYNC_ENABLED`` defaults to ``false``. It must be explicitly set to ``true``
    for cross-replica state sync to activate. Omitting this flag is the most common cause of
    inconsistent ``prefix-cache`` routing when scaling the gateway plugin beyond one replica.

Sizing Redis
~~~~~~~~~~~~

The bundled Redis instance is deployed under ``metadata.redis``. For production workloads with
multiple gateway plugin replicas, increase its CPU, memory, and (if using persistence)
storage from the defaults:

.. code-block:: yaml

    metadata:
      redis:
        replicas: 1
        container:
          resources:
            requests:
              cpu: "1"
              memory: 2Gi
            limits:
              cpu: "2"
              memory: 4Gi

The right sizing depends on request throughput and the number of distinct prefix-cache keys
in flight. As a starting point, allocate roughly **1 GiB of memory per 1 000 concurrent
requests** and increase CPU if Redis becomes a latency bottleneck (monitor ``redis_commands_duration_seconds``).

.. note::
    If you are using an externally managed Redis (e.g. AWS ElastiCache, Google Memorystore),
    set ``gatewayPlugin.dependencies.redis.host`` to the external endpoint and remove the
    ``metadata.redis`` block from your override — the chart will not deploy its own Redis when
    a custom host is provided.

Disabling Gateway Rate Limiting
--------------------------------

Set ``AIBRIX_DISABLE_RATE_LIMITING=true`` on the gateway plugin to disable AIBrix user
RPM/TPM and model RPS quota enforcement. The setting defaults to ``false``. When disabled,
the gateway skips AIBrix user lookup and does not use the ``user`` header as routing identity,
but it forwards the header unchanged.

.. code-block:: yaml

    gatewayPlugin:
      container:
        envs:
          AIBRIX_DISABLE_RATE_LIMITING: "true"

The setting does not disable the per-replica ``requestsInflight`` guard or disconnect Redis.
Keep Redis configured when session affinity, asynchronous jobs, state synchronization, or other
gateway features require it. Because disabled mode leaves routing user identity empty,
asynchronous video jobs use the shared ownership scope. The unauthenticated ``user`` header
does not isolate one caller's video jobs from another caller's jobs in this mode.

Configuring Buffer Limits, Connections, and QPS
------------------------------------------------

AIBrix exposes three policy knobs under ``gateway`` to control how traffic flows between
clients, the Envoy proxy, and backend pods.

Client Traffic Policy
~~~~~~~~~~~~~~~~~~~~~

``clientTrafficPolicy`` governs connections and request sizes arriving from external clients:

- **bufferLimit** — maximum bytes buffered per request/response body (input/output size).
  The default ``4194304`` is 4 MiB. Increase this if your workloads send large prompts or
  receive large completions.
- **connectionLimit** — maximum simultaneous TCP connections accepted by the proxy.
- **http2.maxConcurrentStreams** — maximum concurrent HTTP/2 streams per connection from a client.

.. code-block:: yaml

    gateway:
      clientTrafficPolicy:
        connection:
          bufferLimit: 4194304   # bytes; 4 MiB default
          connectionLimit:
            value: 1024
        http2:
          maxConcurrentStreams: 1024

Backend Traffic Policy
~~~~~~~~~~~~~~~~~~~~~~

``backendTrafficPolicy`` controls how Envoy distributes load across backend pods and
limits the blast radius of a single slow or failing pod:

- **circuitBreaker.maxConnections** — maximum TCP connections to a single backend pod.
- **circuitBreaker.maxParallelRequests** — maximum in-flight requests to a single backend pod (effective QPS cap when combined with latency).
- **circuitBreaker.maxPendingRequests** — maximum requests queued waiting for a connection to a backend pod.
- **circuitBreaker.maxParallelRetries** — maximum concurrent retries to a backend pod.
- **circuitBreaker.maxRequestsPerConnection** — maximum requests served on a single connection before it is recycled.
- **http2.maxConcurrentStreams** — maximum concurrent HTTP/2 streams per connection to a backend pod.

.. code-block:: yaml

    gateway:
      backendTrafficPolicy:
        circuitBreaker:
          maxConnections: 1024
          maxParallelRequests: 1024
          maxParallelRetries: 1024
          maxPendingRequests: 1024
          maxRequestsPerConnection: 1024
        http2:
          maxConcurrentStreams: 1024

Envoy Patch Policy
~~~~~~~~~~~~~~~~~~

``envoyPatchPolicy`` provides lower-level overrides applied directly to the Envoy xDS
configuration, covering route timeouts and the limits for the original-destination cluster:

- **route.timeout** — maximum duration Envoy waits for a backend response. Increase this
  for long-running inference requests.
- **route.connectTimeout** — maximum time to establish a TCP connection to a backend pod.
- **circuitBreakers.maxConnections / maxRequests / maxPendingRequests** — same semantics
  as the backend traffic policy above but applied at the Envoy cluster level.

.. code-block:: yaml

    gateway:
      envoyPatchPolicy:
        route:
          timeout: 120s
          connectTimeout: 6s
        circuitBreakers:
          maxConnections: 1024
          maxRequests: 1024
          maxPendingRequests: 1024

Choosing a Routing Strategy
----------------------------

If no ``routing-strategy`` header is provided, the gateway defaults to ``random`` routing.

External decision services
~~~~~~~~~~~~~~~~~~~~~~~~~~

For production ``external`` routing, run at least two decision-service replicas
behind a stable Kubernetes Service, budget its synchronous latency within the
Gateway request path, and alert on timeout, fallback, and circuit-open outcomes.
Use HTTPS or an appropriate cluster NetworkPolicy and store bearer tokens in a
mounted Secret file. Test Authoritative denial and service unavailability before
enabling fail-closed traffic. External business-policy state is owned by the
service; Gateway bulkhead and circuit state is local to each Gateway replica.
See :doc:`../features/gateway-routing/external-replica-routing`.

.. code-block:: bash

    # No routing-strategy header — gateway picks a random ready pod
    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [{"role": "user", "content": "Hello!"}],
        "temperature": 0.7
    }'

For production workloads we recommend selecting a strategy based on your traffic pattern:

**Multi-turn conversations or workloads with prompt prefix overlap — use** ``prefix-cache``

When requests share a common prompt prefix (e.g. a system prompt, few-shot examples, or
conversation history), ``prefix-cache`` routes each request to the pod that already holds the
matching KV-cache blocks in GPU memory, reducing redundant computation and improving latency.
See `prefix cache routing details <../../../pkg/plugins/gateway/algorithms/prefix_cache_readme.md>`_
for algorithm internals and configuration options.

.. code-block:: bash

    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "routing-strategy: prefix-cache" \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "What is the capital of France?"}
        ],
        "temperature": 0.7
    }'

**Independent requests with no prefix overlap — use** ``least-request``

When each request has a unique prompt and there is no KV-cache reuse benefit, ``least-request``
distributes load evenly by always routing to the pod with the fewest in-flight requests.

.. code-block:: bash

    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "routing-strategy: least-request" \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [{"role": "user", "content": "Summarize this document: ..."}],
        "temperature": 0.7
    }'

**High-throughput workloads requiring compute separation — use** ``pd``

Prefill-Decode (PD) disaggregation splits the two phases of LLM inference across dedicated
pods: prefill pods process the prompt and decode pods generate tokens. This allows each pod
type to be sized and scaled independently, improving GPU utilization at high request volumes.

.. code-block:: bash

    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "routing-strategy: pd" \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [{"role": "user", "content": "Explain quantum entanglement."}],
        "temperature": 0.7
    }'

See `prefill-decode disaggregation details <../../../pkg/plugins/gateway/algorithms/pd_readme.md>`_
for deployment requirements and configuration options.

.. note::
    ``random`` is suitable for testing and low-traffic scenarios where routing quality is not
    critical. For any production deployment, explicitly set ``routing-strategy`` to avoid
    relying on the default.

Draining Pods
-------------

The gateway excludes Pods annotated with ``aibrix.ai/draining=true`` from its
ready-pod routing candidates. RoleSet and PodSet controllers set this annotation
before deleting serving Pods when a role configures
``drain.timeoutSeconds > 0``. This gives the gateway time to stop assigning new
requests before the controller removes the Pod.

The gateway treats the drain annotation as a routing signal only:

.. code-block:: text

   RoleSet/PodSet controller
      -> patch Pod: aibrix.ai/draining=true
      -> patch Pod: aibrix.ai/drain-start-time=<RFC3339 UTC>
      -> patch Pod: aibrix.ai/drain-reason=scale-in|rollout
      -> patch Pod: aibrix.ai/drain-target-action=delete

   Gateway pod cache
      -> observes the Pod update
      -> filters the Pod out of ready routing candidates

   RoleSet/PodSet controller
      -> waits for drain.timeoutSeconds
      -> deletes the Pod

The controller owns the timeout and deletion decision. The gateway does not
parse ``drain-start-time`` and does not emit drain lifecycle events.

Per-Model Routing Configuration
---------------------------------

When a single gateway deployment serves multiple models, you may need different routing
strategies per model — for example, ``prefix-cache`` for a chat model and ``pd`` for a
batch-inference model. AIBrix supports this through **Model Config Profiles**, which let you
attach a routing configuration directly to each model's pods via an annotation and select a
profile at request time using the ``config-profile`` header.

.. code-block:: bash

    # Select the "low-latency" profile for this request
    curl -v http://${ENDPOINT}/v1/chat/completions \
    -H "config-profile: low-latency" \
    -H "Content-Type: application/json" \
    -d '{
        "model": "your-model-name",
        "messages": [{"role": "user", "content": "Hello!"}],
        "temperature": 0.7
    }'

If the ``config-profile`` header is omitted, the model's ``defaultProfile`` is used.
This allows the same gateway to enforce different routing strategies, prompt-length bucketing,
and PD modes per model without deploying separate gateway instances.

For config profile setup and the full annotation schema see :ref:`config_profiles` in the Gateway Routing guide. For production guidance including RPS limiting see :ref:`model_deployment_production`.

.. card:: What's next?
   :class-card: sd-border-1

   * :doc:`model-deployment`: deploy models behind this gateway
   * :doc:`observability`: gateway metrics and dashboards
   * :doc:`../features/gateway-routing/pd-disaggregation`: split prefill from decode
   * :doc:`../designs/aibrix-gateway`: how routing decisions are made
