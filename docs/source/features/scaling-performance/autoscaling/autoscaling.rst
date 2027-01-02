===========
Autoscaling
===========

Autoscaling is crucial for deploying Large Language Model (LLM) services on Kubernetes (K8s), as timely scaling up handles peaks in request traffic, and scaling down conserves resources when demand wanes.

AIBrix ships one custom resource for this, ``PodAutoscaler`` in the ``autoscaling.aibrix.ai/v1alpha1``
API group, and several algorithms behind it. This page explains how the pieces fit together and
which page to read next. The child pages hold the full configuration and examples.

.. toctree::
   :maxdepth: 1

   metric-based-autoscaling
   predictive-autoscaling
   optimizer-based-autoscaling

How it works
------------

.. mermaid::

   graph LR
       PA["PodAutoscaler CR"] --> C["PodAutoscaler controller"]
       C -->|"pod source"| P["Engine pods<br/>/metrics"]
       C -->|"external source"| O["GPU optimizer<br/>/metrics/ns/deployment"]
       C -->|"HPA / KPA / APA"| D["desired replicas"]
       D -->|updates| T["scaleTargetRef<br/>Deployment, StormService role,<br/>RayClusterFleet"]

1. You create a ``PodAutoscaler`` that points at a workload through ``scaleTargetRef``. The
   target can be a ``Deployment``, a ``StormService`` (optionally one role of it, through
   ``subTargetSelector.roleName``), or a ``RayClusterFleet``.
2. The controller collects the metric named in ``metricsSources``. With ``metricSourceType: pod``
   it scrapes every pod of the target at the given ``port`` and ``path``. With
   ``metricSourceType: external`` it reads a single HTTP endpoint instead, which is how the GPU
   optimizer hands its recommendation to the autoscaler.
3. The algorithm selected by ``scalingStrategy`` (``HPA``, ``KPA`` or ``APA``) turns the observed
   value and ``targetValue`` into a desired replica count, using ``observeWindowSeconds`` and,
   for KPA, ``panicWindowSeconds`` as its windows.
4. The result is clamped to ``minReplicas`` and ``maxReplicas``, or to the bounds of a matching
   entry in ``schedules`` when one is active, and written to the target.

Choosing a strategy
-------------------

.. list-table::
   :header-rows: 1
   :widths: 18 44 38

   * - Strategy
     - How it decides
     - Use it when
   * - ``HPA``
     - Same algorithm as the Kubernetes HorizontalPodAutoscaler, applied to the metric you
       choose.
     - Traffic is steady and you want the most familiar behaviour.
   * - ``KPA``
     - Knative-style: a long stable window plus a short panic window that scales up fast when
       the panic window crosses the threshold. Metrics are fetched by AIBrix directly rather
       than through Prometheus, which shortens reaction time.
     - Bursty or unpredictable traffic where scale-up latency matters most.
   * - ``APA``
     - AIBrix's own algorithm. Like HPA but with a fluctuation tolerance that must be exceeded
       before any scaling happens, which suppresses oscillation.
     - Latency-sensitive services that must not thrash between replica counts.
   * - Optimizer-based
     - Not a ``scalingStrategy`` value. The GPU optimizer computes the replica count from
       offline benchmark profiles and an SLO, then exposes it as a metric that a ``KPA``
       PodAutoscaler consumes through an ``external`` metric source.
     - You have benchmark data per GPU type, an explicit latency SLO, or a mix of GPU types to
       balance for cost. See :doc:`optimizer-based-autoscaling` and
       :doc:`../../model-serving/heterogeneous-gpu`.

Metric sources
--------------

``metricSourceType`` accepts ``pod``, ``external``, ``resource`` and ``custom``. ``domain`` is
a deprecated alias of ``external`` kept for manifests written before the rename. The two the
documentation and samples use are:

* ``pod``: KPA and APA scrape each target pod over HTTP at the configured ``port`` and ``path``.
  Validation requires both fields and ``protocolType``. Set ``path`` to the endpoint your engine
  exposes, typically ``/metrics`` or ``/prometheus/metrics`` for ``trtllm``. A leading slash is
  optional, so ``metrics`` and ``/metrics`` select the same endpoint. Set
  ``targetMetric`` to one of AIBrix's engine-neutral metric names, such as
  ``num_requests_waiting`` or ``gpu_cache_usage_perc``. AIBrix translates the name to what the
  pod's engine actually exports (``vllm:num_requests_waiting`` for vLLM, ``sglang:num_queue_reqs``
  for SGLang), so do not use the raw engine names here.
* ``external``: read one HTTP endpoint instead of the pods. ``endpoint`` is the host and port,
  and ``path`` and ``protocolType`` are required alongside it. The fetcher requests
  ``<protocolType>://<endpoint>/<path>`` and reads ``targetMetric`` from the response by its
  literal Prometheus name, with no registry translation. This is the shape the GPU optimizer
  sample uses; see :doc:`optimizer-based-autoscaling`. If ``endpoint`` is left empty, the
  controller queries the Kubernetes ``external.metrics`` API for ``targetMetric`` instead.

For the engine-neutral names and what each engine exports for them, see the table in
:doc:`../../model-serving/multi-engine`.

PodAutoscaler spec at a glance
------------------------------

.. list-table::
   :header-rows: 1
   :widths: 30 70

   * - Field
     - Meaning
   * - ``scaleTargetRef``
     - ``apiVersion``, ``kind`` and ``name`` of the workload to scale. The name must match the
       workload exactly.
   * - ``subTargetSelector.roleName``
     - When the target is a ``StormService``, scale only this role.
   * - ``scalingStrategy``
     - ``HPA``, ``KPA`` or ``APA``. It cannot be changed after creation; to switch, delete the
       ``PodAutoscaler`` and create it again.
   * - ``minReplicas`` / ``maxReplicas``
     - Hard bounds on the result. ``maxReplicas`` is required.
   * - ``metricsSources[]``
     - One or more of ``metricSourceType``, ``protocolType``, ``endpoint``, ``path``, ``port``,
       ``targetMetric``, ``targetValue``. Several sources can be combined; see
       *Multi-Metric Based Autoscaling* in :doc:`metric-based-autoscaling`.
   * - ``observeWindowSeconds`` / ``panicWindowSeconds``
     - Metric windows. ``panicWindowSeconds`` only applies to ``KPA``.
   * - ``schedules[]``
     - Time-boxed overrides of ``minReplicas`` and ``maxReplicas`` with ``name``, ``timezone``,
       ``daysOfWeek``, ``startTime`` and ``endTime``.
   * - ``predictive``
     - ``mode`` (``Preview`` or ``Auto``) and ``horizonSeconds``. Accepted and validated now;
       the projection and the scale-up floor land with the controller follow-up. See
       :doc:`predictive-autoscaling`.

Algorithm tunables that are not part of the spec, such as KPA's scale-down delay or APA's
tolerance, are set through annotations on the ``PodAutoscaler``. The full annotation list and
worked YAML examples for every strategy live in :doc:`metric-based-autoscaling`.

Scaling down without cutting long requests
------------------------------------------

When the autoscaler lowers the replica count, the controller that owns the target deletes pods.
On a deleted pod, Kubernetes runs each container's ``preStop`` hook, if it has one, then sends the
container ``SIGTERM``. Containers still running when the pod's ``terminationGracePeriodSeconds``
(30 seconds by default) has passed are killed, along with the requests they are serving; see
`Termination of Pods
<https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-termination>`_.
Under the default, a three-minute request is cut whatever the engine does.

The AIBrix gateway stops routing new requests to a pod once it is marked for deletion, so only the
requests already on the pod need the grace period. To let them finish:

1. Set ``terminationGracePeriodSeconds`` above the longest request you serve. A 32k-token answer
   at 30 tokens per second runs for about 18 minutes.
2. Add a ``preStop`` hook that waits until the engine has no running or waiting requests; the grace
   period bounds this wait. The hook in
   ``samples/heterogeneous/deepseek-coder-7b-v100-deployment.yaml`` polls the engine's metrics
   every 5 seconds and returns when the ``vllm:num_requests_running`` and
   ``vllm:num_requests_waiting`` series, matched by exact name, add up to 0. The same sample sets
   ``terminationGracePeriodSeconds: 300``.

   .. literalinclude:: ../../../../../samples/heterogeneous/deepseek-coder-7b-v100-deployment.yaml
      :language: yaml
      :start-at: lifecycle:
      :end-before: name: llm-engine
      :dedent: 8

Without such a hook, ``SIGTERM`` reaches the engine while requests are still running. vLLM's
``--shutdown-timeout`` defaults to ``0``, which aborts them; a positive value lets them run for up
to that many seconds, which must also fit within the grace period.

Two limits remain:

* A delete that sets its own grace period, through ``gracePeriodSeconds`` in the delete options
  or ``kubectl delete --grace-period``, overrides the pod's ``terminationGracePeriodSeconds``.
* A terminating pod keeps its GPU until its last request ends, although the replica count has
  already dropped, and it cannot take traffic back. If load returns while the GPU pool is full, a
  new pod waits for that GPU and then loads the model.

.. seealso::

   :doc:`../../../designs/aibrix-autoscaler`
       Internal design of the AIBrix autoscaler.
