# AIBrix

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License"></a>
  <a href="website/content/docs/en/index.mdx"><img src="https://img.shields.io/badge/docs-latest-brightgreen.svg" alt="Documentation"></a>
  <a href="https://github.com/vllm-project/aibrix/releases/latest"><img src="https://img.shields.io/github/v/release/vllm-project/aibrix?label=release" alt="Release"></a>
  <a href="https://vllm-dev.slack.com/archives/C08EQ883CSV"><img src="https://img.shields.io/badge/slack-%23aibrix-4A154B.svg" alt="Slack"></a>
</p>

<p align="center">
  <a href="website/content/docs/en/index.mdx"><b>Documentation</b></a> ·
  <a href="website/content/blog/"><b>Blog</b></a> ·
  <a href="https://arxiv.org/abs/2504.03648"><b>White paper</b></a> ·
  <a href="https://x.com/vllm_project"><b>X</b></a> ·
  <a href="https://vllm-dev.slack.com/archives/C08EQ883CSV"><b>Slack</b></a>
</p>

AIBrix is a Kubernetes control plane for production LLM inference. You bring the engine — vLLM, SGLang, or TensorRT-LLM — and AIBrix routes each request from live engine state, scales on inference metrics, and manages models, LoRA adapters, and KV cache.

Use it when you run many models or replicas, mix GPU types, or need to hold cost and latency targets.

## Features

| Capability | What it does |
| --- | --- |
| [Gateway and routing](website/content/docs/en/features/gateway-routing/gateway-plugins.mdx) | OpenAI-compatible API. Picks a pod from live engine state, including prefix-cache, load, and [prefill/decode](website/content/docs/en/features/gateway-routing/pd-disaggregation.mdx) placement, with session affinity for agentic workloads. |
| [Multi-engine](website/content/docs/en/features/model-serving/multi-engine.mdx) | Serve vLLM, SGLang, and TensorRT-LLM behind one gateway. |
| [LoRA](website/content/docs/en/features/model-serving/lora-dynamic-loading.mdx) | Pack many low-rank adapters onto shared base-model pods. |
| [Model lifecycle](website/content/docs/en/features/model-serving/model-claim.mdx) | Declare models with ModelClaim, and [preload images and weights](website/content/docs/en/features/model-serving/model-warmup.mdx) with ModelWarmup so scale-up is faster. |
| [Autoscaling](website/content/docs/en/features/scaling-performance/autoscaling/autoscaling.mdx) | Scale replicas on engine metrics such as queue depth, KV cache, and tokens. |
| [Distributed inference](website/content/docs/en/features/model-serving/multi-node-inference.mdx) | Run multi-node and multi-role deployments, including prefill/decode, with StormService. |
| [Distributed KV cache](website/content/docs/en/features/scaling-performance/kvcache-offloading.mdx) | Offload KV cache and reuse it across engines. |
| [Heterogeneous GPUs](website/content/docs/en/features/model-serving/heterogeneous-gpu.mdx) | Mix GPU types and still target cost and SLO. Experimental. |
| [Runtime](website/content/docs/en/features/model-serving/runtime.mdx) | Sidecar that downloads weights, loads and unloads adapters, and normalizes engine metrics. |

## Architecture

![AIBrix architecture: a data plane that routes requests to engine pods, and a Kubernetes control plane for model lifecycle, warmup, multi-node serving, autoscaling, and observability](website/public/images/docs/aibrix-architecture-v2.png)

Requests hit an OpenAI-compatible gateway and go straight to an engine pod. Kubernetes controllers decide what should be running: model lifecycle, warmup, multi-node topology, autoscaling, and observability. The [architecture guide](website/content/docs/en/designs/architecture.mdx) walks through both planes.

## Quick start

These commands install AIBrix, including its Envoy Gateway dependency, into the cluster your current `kubectl` context points at. KubeRay is included and is only required for Ray-based multi-node inference.

The snippet installs the latest release, [v0.8.0](https://github.com/vllm-project/aibrix/releases/tag/v0.8.0). Change `VERSION` to install a different release.

### Install a release

```shell
VERSION=v0.8.0

# Dependencies (Envoy Gateway, KubeRay, and friends)
kubectl apply -f "https://github.com/vllm-project/aibrix/releases/download/${VERSION}/aibrix-dependency-${VERSION}.yaml" --server-side

# CRDs ship separately so uninstalling the operator does not delete user resources
kubectl apply -f "https://github.com/vllm-project/aibrix/releases/download/${VERSION}/aibrix-core-crds-${VERSION}.yaml" --server-side

# Controllers, gateway plugins, and supporting services
kubectl apply -f "https://github.com/vllm-project/aibrix/releases/download/${VERSION}/aibrix-core-${VERSION}.yaml"

kubectl get pods -n aibrix-system
```

When the pods are ready, deploy a model and call the gateway. The [quickstart](website/content/docs/en/getting_started/quickstart.mdx) has a base-model manifest and the OpenAI-compatible curl commands. Helm install steps are in the [installation guide](website/content/docs/en/getting_started/installation/installation.mdx).

### Install from this checkout

Images in `config/default` are tagged `nightly`.

```shell
git clone https://github.com/vllm-project/aibrix.git
cd aibrix

kubectl apply -k config/dependency --server-side
kubectl apply -k config/crd --server-side
kubectl apply -k config/default
```

## Documentation

Full guides live at [AIBrix documentation](website/content/docs/en/index.mdx).

| You want to | Start here |
| --- | --- |
| Serve a first model | [Overview](website/content/docs/en/getting_started/overview.mdx), then the [quickstart](website/content/docs/en/getting_started/quickstart.mdx) |
| Make a running deployment cheaper | [Autoscaling](website/content/docs/en/features/scaling-performance/autoscaling/autoscaling.mdx), [LoRA](website/content/docs/en/features/model-serving/lora-dynamic-loading.mdx), [KV cache](website/content/docs/en/features/scaling-performance/kvcache-offloading.mdx), [observability](website/content/docs/en/production/observability.mdx) |
| Hit scale or latency targets | [Prefill/decode](website/content/docs/en/features/gateway-routing/pd-disaggregation.mdx), [multi-node inference](website/content/docs/en/features/model-serving/multi-node-inference.mdx), [heterogeneous GPUs](website/content/docs/en/features/model-serving/heterogeneous-gpu.mdx) |

## News

### Releases

- **[2026-10-09]** [v0.8.0](https://github.com/vllm-project/aibrix/releases/tag/v0.8.0)
- **[2026-06-16]** [v0.7.0](https://github.com/vllm-project/aibrix/releases/tag/v0.7.0) · [blog](website/content/blog/2026-06-16-v0.7.0-release.mdx)
- **[2026-03-05]** [v0.6.0](https://github.com/vllm-project/aibrix/releases/tag/v0.6.0) · [blog](website/content/blog/2026-03-03-v0.6.0-release.mdx)
- **[2025-11-10]** [v0.5.0](https://github.com/vllm-project/aibrix/releases/tag/v0.5.0) · [blog](website/content/blog/2025-11-10-v0.5.0-release.mdx)

<details>
<summary>Older releases</summary>

- **[2025-08-05]** [v0.4.0](https://github.com/vllm-project/aibrix/releases/tag/v0.4.0) · [blog](website/content/blog/2025-08-04-v0.4.0-release.mdx)
- **[2025-05-21]** [v0.3.0](https://github.com/vllm-project/aibrix/releases/tag/v0.3.0) · [blog](website/content/blog/2025-05-21-v0.3.0-release.mdx)
- **[2025-03-09]** [v0.2.1](https://github.com/vllm-project/aibrix/releases/tag/v0.2.1) adds DeepSeek-R1 full-weight deployment and gateway stability fixes. [Blog](website/content/blog/2025-03-10-deepseek-r1.mdx)
- **[2025-02-19]** [v0.2.0](https://github.com/vllm-project/aibrix/releases/tag/v0.2.0) · [blog](website/content/blog/2025-02-05-v0.2.0-release.mdx)
- **[2024-11-13]** [v0.1.0](https://github.com/vllm-project/aibrix/releases/tag/v0.1.0) · [blog](website/content/blog/2024-11-12-v0.1.0-release.mdx)

</details>

### Talks

- **[2025-11-12]** KubeCon North America keynote: [Kubernetes-native GenAI Inference Infrastructure](https://www.youtube.com/watch?v=7KHenRXNGAw&t=875s)
- **[2025-06-10]** KubeCon China: [Cost-effective Kubernetes control plane for vLLM](https://kccncchn2025.sched.com/event/1x5im/introducing-aibrix-cost-effective-and-scalable-kubernetes-control-plane-for-vllm-jiaxin-shan-liguang-xie-bytedance)
- **[2025-04-04]** KubeCon EU keynote, with Google: [LLM-aware load balancing in Kubernetes](https://kccnceu2025.sched.com/event/1txC7/keynote-llm-aware-load-balancing-in-kubernetes-a-new-era-of-efficiency-clayton-coleman-distinguished-engineer-google-jiaxin-shan-software-engineer-bytedance)
- **[2025-03-30]** ASPLOS'25 workshop: [Large-scale LLM inference infrastructure for systems research](https://docs.google.com/presentation/d/1YDVsPFTIgGXnROGaJ1VKuDDAB4T5fzpE/edit)

## Community

Contributions are welcome. Read the [contributing guide](./CONTRIBUTING.md), talk in [#aibrix](https://vllm-dev.slack.com/archives/C08EQ883CSV) on the vLLM Slack, or email [maintainers@aibrix.ai](mailto:maintainers@aibrix.ai).

Bugs and feature requests go on [GitHub Issues](https://github.com/vllm-project/aibrix/issues). AIBrix is licensed under [Apache 2.0](LICENSE).
