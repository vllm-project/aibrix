Welcome to AIBrix
=================

.. image:: ./assets/logos/aibrix-logo.jpeg
  :width: 40%
  :align: center
  :alt: AIBrix

AIBrix is an open-source initiative designed to provide essential building blocks to construct scalable GenAI inference infrastructure.
AIBrix delivers a cloud-native solution optimized for deploying, managing, and scaling large language model (LLM) inference, tailored specifically to enterprise needs.

Key features:

- **LLM Gateway and Routing**: Accept requests via an OpenAI-compatible API and route them by model name and policy.
- **Multi-Engine Support**: Serve vLLM, SGLang, TensorRT-LLM, and xLLM side by side behind one gateway.
- **High-Density LoRA Management**: Share one base model across tasks and load or unload LoRA adapters on demand.
- **Model Lifecycle**: Declare models with ModelClaim, and preload images and weights onto nodes with ModelWarmup for faster scale-up.
- **Distributed Inference**: Multi-node inference deployments with StormService, scaling large workloads across nodes.
- **LLM App-Tailored Autoscaler**: Scale inference replicas automatically based on queue depth or KV cache usage.
- **Unified AI Runtime**: A versatile sidecar enabling metric standardization, model downloading, and management.
- **Heterogeneous-GPU Inference**: Cost-effective SLO-driven LLM inference using heterogeneous GPUs.
- **GPU Hardware Failure Detection**: Proactive detection of GPU hardware issues.
- **KVCache Offloading and Cross-Engine KV Reuse**: Offload KV cache to host memory or distributed storage to reduce GPU memory pressure.
- **Prefill-Decode Disaggregation (PD)**: Deploy prefill and decode separately so each stage can scale independently.
- **Multi-Modal Serving**: Chat with text and images, convert between text and speech, and generate images and videos.
- **Benchmark Tool**: A tool for measuring inference performance and resource efficiency.

Where to start
==============

.. grid:: 1 1 3 3
   :gutter: 3

   .. grid-item-card:: Beginner
      :class-card: sd-border-1

      New to AIBrix. Get one model serving.

      1. :doc:`getting_started/overview`
      2. :doc:`getting_started/quickstart`
      3. :doc:`getting_started/installation/installation`
      4. :doc:`features/gateway-routing/gateway-plugins`

   .. grid-item-card:: Intermediate
      :class-card: sd-border-1

      Serving works. Make it efficient.

      1. :doc:`features/scaling-performance/autoscaling/autoscaling`
      2. :doc:`features/model-serving/lora-dynamic-loading`
      3. :doc:`features/scaling-performance/kvcache-offloading`
      4. :doc:`production/observability`

   .. grid-item-card:: Advanced
      :class-card: sd-border-1

      Scale, cost, and latency targets.

      1. :doc:`features/gateway-routing/pd-disaggregation`
      2. :doc:`features/model-serving/multi-node-inference`
      3. :doc:`features/model-serving/heterogeneous-gpu`
      4. :doc:`production/model-deployment`

Documentation
=============

.. toctree::
   :maxdepth: 1
   :caption: Getting Started

   getting_started/overview.rst
   getting_started/quickstart.rst
   getting_started/container-images.rst
   getting_started/installation/installation.rst
   getting_started/advanced-k8s-examples.rst
   getting_started/faq.rst

.. toctree::
   :maxdepth: 1
   :caption: Architecture

   designs/architecture.rst
   designs/aibrix-gateway.rst
   designs/aibrix-engine-runtime.rst
   designs/aibrix-autoscaler.rst
   designs/aibrix-kvcache-offloading-framework.rst
   designs/aibrix-stormservice.rst

.. toctree::
   :maxdepth: 1
   :caption: Request Routing

   features/gateway-routing/gateway-plugins.rst
   features/gateway-routing/prefix-cache-aware-routing.rst
   features/gateway-routing/pd-disaggregation.rst
   features/gateway-routing/agentic-routing.rst
   features/gateway-routing/semantic-router.rst
   features/gateway-routing/omni.rst
   features/gateway-routing/external-replica-routing.rst
   features/gateway-routing/canary-routing.rst

.. toctree::
   :maxdepth: 1
   :caption: Model Management

   features/model-serving/multi-engine.rst
   features/model-serving/multi-node-inference.rst
   features/model-serving/heterogeneous-gpu.rst
   features/model-serving/lora-dynamic-loading.rst
   features/model-serving/runtime.rst
   features/model-serving/model-claim.rst
   features/model-serving/model-warmup.rst

.. toctree::
   :maxdepth: 1
   :caption: Scaling & Efficiency

   features/scaling-performance/autoscaling/autoscaling.rst
   features/scaling-performance/kvcache-offloading.rst
   features/scaling-performance/kv-event-sync.rst

.. toctree::
   :maxdepth: 1
   :caption: Batch Inference

   features/batch-inference/batch-api.rst
   features/batch-inference/batch-model-deployment-templates.rst
   features/batch-inference/batch-resource-manager.rst

.. toctree::
   :maxdepth: 1
   :caption: Benchmark

   features/benchmark/brixbench.rst
   features/benchmark/benchmark-and-generator.rst

.. toctree::
   :maxdepth: 1
   :caption: Development

   development/development.rst
   development/release.rst

.. toctree::
   :maxdepth: 1
   :caption: Production Readiness

   production/gateway.rst
   production/model-deployment.rst
   production/console.rst
   production/observability.rst

.. toctree::
   :maxdepth: 1
   :caption: Integrations

   integrations/index.rst

.. toctree::
   :maxdepth: 1
   :caption: Community

   community/community.rst
   community/contribution.rst
   community/research.rst
