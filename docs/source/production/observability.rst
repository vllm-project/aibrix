.. _observability:

=============
Observability
=============

To enable observability for your AIBrix deployment, we provide **Built-in Grafana Dashboards** that cover the key system components:

1. **Control Plane Runtime Dashboard**
    - Monitors controller runtime performance, reconciliation behavior, and health status of the control plane.

2. **Envoy Gateway Dashboard**
    - Visualizes traffic metrics including request counts, latencies, and external processing statistics.

3. **Model Service Dashboard**
    - Tracks per-model service metrics such as request QPS, prompt and output length, TTFT/TPOT, and stop reasons etc.

4. **ModelClaim Runtime Dashboard**
    - Tracks ModelClaim desired/ready/activating lifecycle, warm-pool resident density, kvcached KV use/capacity, and HBM peak per co-resident model.

5. **Phase 0 Performance Baseline Dashboard**
    - Strategy-independent gateway performance telemetry (traffic demand vs. ready capacity, daily/weekly peak patterns, separate gateway vs. engine queue wait percentiles, TTFT/TPOT percentiles and SLO attainment by provenance source, outcome rates and shares, model-level replica load imbalance with single-model drill-down, optional Gateway workload CPU/RSS, concurrency curves, token length distributions, GPU/replica efficiency, P/D breakdown, unbiased prefix cache efficiency, and collector data quality). Requires ``AIBRIX_PERF_COLLECTOR_ENABLED=true``.

Prerequisites
-------------

Before enabling metrics and dashboards, make sure the `kube-prometheus-stack <https://github.com/prometheus-community/helm-charts/blob/main/charts/kube-prometheus-stack/README.md>`_ is installed in your cluster. This provides Prometheus, Grafana, and CRDs like `ServiceMonitor` required for scraping metrics.

.. code-block:: bash

    helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
    helm repo update
    helm install prometheus prometheus-community/kube-prometheus-stack --namespace prometheus

Metric Enablement Steps
-----------------------

To activate metric collection for each component:

1. **Control Plane Runtime**
   - The default controller manager installation already expose the metrics.

.. literalinclude:: ../../../observability/monitor/service_monitor_controller_manager.yaml
   :language: yaml

3. **Envoy Gateway**
   - In addition to a `ServiceMonitor`, you must deploy an **auxiliary metrics service** that exposes Envoy's admin interface metrics (e.g., `/stats/prometheus`) to Prometheus.

.. literalinclude:: ../../../observability/monitor/envoy_metrics_service.yaml
   :language: yaml

.. literalinclude:: ../../../observability/monitor/service_monitor_gateway.yaml
   :language: yaml


3. **Model Service**
   - We provides a sample `ServiceMonitor` as a reference, you can change the definition based on your model setups.

.. literalinclude:: ../../../observability/monitor/service_monitor_vllm.yaml
   :language: yaml

4. **ModelClaim Runtime**
   - Scrapes the warm-pool `aibrix-runtime` sidecar `/metrics` endpoint. Services must be labeled ``aibrix.ai/metrics: modelclaim-runtime`` (see ``samples/modelclaim/warm-runtime-pool.yaml``). The monitor attaches a bounded ``pool`` label from ``claim.model.aibrix.ai/pool``.

.. literalinclude:: ../../../observability/monitor/service_monitor_modelclaim_runtime.yaml
   :language: yaml

5. **Phase 0 Performance Telemetry (opt-in)**

   - Use a ``gateway-plugins`` image that includes the Phase 0 performance collector (AIBrix ``v0.8.0`` predates the collector).
   - Set ``AIBRIX_PERF_COLLECTOR_ENABLED=true`` on ``gateway-plugins`` and scrape its ``/metrics`` endpoint via ``service_monitor_gateway_plugin.yaml``. Apply ``observability/monitor/prometheus_rules_phase0.yaml`` for multi-resolution ``1m``/``5m``/``1h``/``1d`` Prometheus recording rules (required by the dashboard's daily/weekly traffic, peak/off-peak, and model-level replica load imbalance panels) and see ``observability/monitor/prometheus_remote_write_phase0.example.yaml`` for long-term retention.
   - See ``observability/grafana/README.md`` for optional vLLM/DCGM/``kube-state-metrics`` scrapes and historical retention setup.

.. literalinclude:: ../../../observability/monitor/service_monitor_gateway_plugin.yaml
   :language: yaml

Model-serving signals (opt-in)
------------------------------

The `model-serving-signals sample <https://github.com/vllm-project/aibrix/tree/main/samples/observability/model-serving-signals>`_
uses the upstream exporter and a shared ``ServiceMonitor`` to collect queue
depth and time to first token (TTFT) from vLLM and SGLang with the same Prometheus
queries. It includes installation and validation steps and shows how to scrape
the prefill and decode roles separately for both engines.

Import Grafana Dashboard
------------------------

For a single dashboard, upload its JSON in Grafana and select your Prometheus data source. To install all ten dashboards, set ``GRAFANA_URL`` and ``GRAFANA_TOKEN`` in your environment. From the repository root, run the following command with your Prometheus data source UID.

.. code-block:: bash

    python3 observability/grafana/install.py --datasource PROMETHEUS_UID --folder aibrix --create-folder AIBrix --all --apply

Omit ``--apply`` to preview changes. Use ``--group workloads`` or ``--group inference`` in place of ``--all`` for a smaller installation. The installer leaves existing dashboards unchanged by default. See ``observability/grafana/README.md`` for permissions, upgrades and metric requirements.

- `AIBrix Model Serving Overview <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Model_Serving_Overview_Dashboard.json>`_
- `AIBrix Workload Overview <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Workload_Overview_Dashboard.json>`_
- `AIBrix ModelWarmup <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_ModelWarmup_Dashboard.json>`_
- `AIBrix Orchestration <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Orchestration_Dashboard.json>`_
- `AIBrix Gateway Plugins <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Envoy_Gateway_Plugins_Dashboard.json>`_
- `AIBrix Control Plane Runtime Dashboard <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Control_Plane_Runtime_Dashboard.json>`_
- `AIBrix Envoy Gateway Dashboard <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Envoy_Gateway_Dashboard.json>`_
- `AIBrix vLLM Engine Dashboard <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_vLLM_Engine_Dashboard.json>`_
- `AIBrix ModelClaim Runtime Dashboard <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_ModelClaim_Runtime_Dashboard.json>`_
- `AIBrix Phase 0 Performance Baseline Dashboard <https://raw.githubusercontent.com/vllm-project/aibrix/main/observability/grafana/AIBrix_Phase0_Performance_Baseline_Dashboard.json>`_

Production Monitoring
---------------------

Start with **Model Serving Overview** for request rates and failures. Open **Workload Overview** to inspect ModelWarmup, StormService, RoleSet and PodSet status. Check the controller scrape targets before interpreting an empty table. Installing dashboards does not enable controllers or install recording rules.

OpenTelemetry
-------------

To enable the telemetry components, please refer to :ref:`observability_telemetry` for details.

.. card:: What's next?
   :class-card: sd-border-1

   * :doc:`gateway`: gateway configuration that produces these metrics
   * :doc:`model-deployment`: the signals worth alerting on
   * :doc:`../features/benchmark/benchmark-and-generator`: generate load to exercise them
