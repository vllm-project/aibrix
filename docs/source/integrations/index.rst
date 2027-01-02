Integration Examples
====================

Find deployment guides and Kubernetes manifests for using AIBrix with external projects.

Gateway and routing
-------------------

- **Envoy AI Gateway** uses the Kubernetes Gateway API Inference Extension to route requests to model backends.
  See the `multi-model routing sample <https://github.com/vllm-project/aibrix/tree/main/samples/ai-gateway-integration>`__
  and the `prefill/decode disaggregation sample <https://github.com/vllm-project/aibrix/tree/main/samples/ai-gateway-integration/disaggregation>`__.
- **vLLM Semantic Router** selects a model based on the prompt before AIBrix selects a replica.
  See the :doc:`configuration guide </features/gateway-routing/semantic-router>`
  and the `semantic routing sample <https://github.com/vllm-project/aibrix/tree/main/samples/semantic-router>`__.
- **Jev-compatible decision service** selects a replica from candidates supplied by the AIBrix gateway through its experimental external routing strategy.
  See the :doc:`external replica routing guide </features/gateway-routing/external-replica-routing>`
  and the `Jev adapter sample <https://github.com/vllm-project/aibrix/tree/main/samples/external-replica-router/jev-decision-service>`__.

Inference engines
-----------------

- **vLLM-GR** serves OneRec generative recommendations through the AIBrix gateway at ``/v1/completions``.
  The `OneRec deployment and self-test <https://github.com/vllm-project/aibrix/tree/main/samples/vllm-gr>`__
  shows how to deploy a single-GPU server, send a request, and verify the returned semantic IDs.
- **vLLM-Omni** serves multimodal models through the AIBrix gateway.
  See the :doc:`multimodal serving guide </features/gateway-routing/omni>`
  and the `Qwen2.5-Omni StormService sample <https://github.com/vllm-project/aibrix/tree/main/samples/vllm-omni/stormservice>`__.
- **SGLang-Omni** serves transcription, speech synthesis, multimodal chat, and music generation models.
  See the `serving samples <https://github.com/vllm-project/aibrix/tree/main/samples/sglang-omni>`__
  and the `speech autoscaling sample <https://github.com/vllm-project/aibrix/tree/main/samples/autoscaling/sglang-omni>`__.
- **SGLang Diffusion** serves image and video generation models.
  See the :doc:`multimodal serving guide </features/gateway-routing/omni>`
  and the `diffusion manifests <https://github.com/vllm-project/aibrix/tree/main/samples/sglang-diffusion>`__.
- **TensorRT-LLM** serves text models with separate prefill and decode workers managed by StormService.
  See the :doc:`multi-engine guide </features/model-serving/multi-engine>`
  and the `TensorRT-LLM quickstart <https://github.com/vllm-project/aibrix/tree/main/samples/quickstart/tensorrt>`__.
- **vLLM Ascend** serves models on Ascend NPUs.
  See the `vLLM Ascend deployment sample <https://github.com/vllm-project/aibrix/tree/main/samples/vllm-ascend>`__.
- **vLLM on Hygon HCU** serves models on Hygon HCUs managed by HAMi.
  See the `Hygon HCU (HAMi) sample <https://github.com/vllm-project/aibrix/tree/main/samples/vllm-hygon>`__,
  which also compares prefix-cache routing with direct Service access.
- **SGLang on Hygon HCU** serves DeepSeek-V4-Flash on two Hygon BW1000 nodes managed by HAMi.
  The `prefill/decode disaggregation sample <https://github.com/vllm-project/aibrix/tree/main/samples/disaggregation/sglang/hygon>`__
  uses the AIBrix gateway for routing and Mooncake for cross-node KV cache transfer.
- **xDiT** serves image and video generation models using a patched xDiT build.
  See the `xDiT deployment sample <https://github.com/vllm-project/aibrix/tree/main/samples/multimodality/xDiT>`__.

Model warmup
------------

- **ModelWarmup with Dragonfly** downloads model weights to selected nodes through an existing Dragonfly deployment.
  It can also preload container images through a Dragonfly-backed containerd registry mirror.
  See the :doc:`ModelWarmup guide </features/model-serving/model-warmup>`
  and the `Dragonfly P2P example <https://github.com/vllm-project/aibrix/blob/main/samples/modelwarmup/README.md#optional-p2p-distribution-with-dragonfly>`__.
- **ModelWarmup with JuiceFS** pre-populates node-local JuiceFS caches on selected nodes through an existing JuiceFS CSI ``ReadWriteMany`` PVC before inference scale-out.
  See the :doc:`ModelWarmup guide </features/model-serving/model-warmup>`
  and the `JuiceFS distributed cache example <https://github.com/vllm-project/aibrix/blob/main/samples/modelwarmup/README.md#optional-distributed-cache-warmup-with-juicefs>`__.

Observability
-------------

- **model-serving-signals** exports queue depth and time to first token from vLLM and SGLang for Prometheus.
  See the :doc:`observability guide </production/observability>`
  and the `exporter sample <https://github.com/vllm-project/aibrix/tree/main/samples/observability/model-serving-signals>`__.
