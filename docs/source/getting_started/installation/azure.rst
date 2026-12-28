.. _azure:

===============
Microsoft Azure
===============

Introduction
------------

This guide walks through deploying AIBrix on **Azure Kubernetes Service (AKS)**
with an NVIDIA GPU node pool, Envoy Gateway, and optional integration with
**Azure Container Registry** and **Azure Blob Storage** via Microsoft Entra
Workload Identity.

Prerequisites
-------------

- `Azure CLI <https://learn.microsoft.com/en-us/cli/azure/install-azure-cli>`_
  (``az``, version **2.85.0 or later** for AKS-managed GPU node pools) signed in
  with ``az login``.
- `kubectl <https://kubernetes.io/docs/tasks/tools/>`_ and
  `Helm <https://helm.sh/docs/intro/install/>`_.
- GPU quota for an NVIDIA GPU VM size in your target Azure region (for example
  ``Standard_NC24ads_A100_v4`` for 1x NVIDIA A100 80GB).

Create an AKS Cluster with a GPU Node Pool
------------------------------------------

1. Set environment variables for your deployment:

   .. code-block:: bash

       export RESOURCE_GROUP="aibrix-rg"
       export LOCATION="eastus2"
       export CLUSTER_NAME="aibrix-aks"
       export GPU_NODEPOOL="gpupool"
       export GPU_VM_SIZE="Standard_NC24ads_A100_v4"

2. Create a resource group and an AKS cluster with OIDC issuer and Workload
   Identity enabled (recommended for keyless access to Azure Blob Storage):

   .. code-block:: bash

       az group create --name "${RESOURCE_GROUP}" --location "${LOCATION}"

       az aks create \
         --resource-group "${RESOURCE_GROUP}" \
         --name "${CLUSTER_NAME}" \
         --node-count 2 \
         --node-vm-size Standard_D4s_v5 \
         --enable-oidc-issuer \
         --enable-workload-identity \
         --generate-ssh-keys

   To pull private container images from **Azure Container Registry**, attach an
   existing registry with ``--attach-acr myregistry`` or configure a Kubernetes
   ``imagePullSecrets`` secret using a scoped Azure Container Registry token.

3. Add an **AKS-managed NVIDIA GPU node pool** (recommended — AKS installs and
   manages the NVIDIA GPU driver, Kubernetes device plugin, DCGM metrics
   exporter, and GPU health signals so nodes advertise ``nvidia.com/gpu``
   automatically; see `AKS-managed GPU node pools <https://learn.microsoft.com/en-us/azure/aks/aks-managed-gpu-nodes?tabs=add-ubuntu-gpu-node-pool>`_):

   .. code-block:: bash

       az aks nodepool add \
         --resource-group "${RESOURCE_GROUP}" \
         --cluster-name "${CLUSTER_NAME}" \
         --name "${GPU_NODEPOOL}" \
         --node-count 1 \
         --node-vm-size "${GPU_VM_SIZE}" \
         --enable-managed-gpu=true \
         --node-taints sku=gpu:NoSchedule

   .. note::
      If you specifically need self-managed driver versions or the NVIDIA GPU
      Operator instead of AKS-managed GPU node pools, follow the
      `NVIDIA GPU Operator on AKS guide <https://learn.microsoft.com/en-us/azure/aks/nvidia-gpu-operator>`_
      (create the node pool with ``--gpu-driver none`` and pass a toleration for
      ``sku=gpu:NoSchedule`` when installing the chart, since the default chart
      tolerates only ``nvidia.com/gpu``).

4. Fetch cluster credentials, confirm ``kubectl`` points to the new AKS cluster,
   and verify the managed GPU node is ``Ready`` and advertising
   ``nvidia.com/gpu``:

   .. code-block:: bash

       az aks get-credentials \
         --resource-group "${RESOURCE_GROUP}" \
         --name "${CLUSTER_NAME}"

       kubectl config current-context
       kubectl get nodes -o custom-columns="NAME:.metadata.name,GPUS:.status.allocatable.nvidia\.com/gpu,DCGM:.metadata.labels.kubernetes\.azure\.com/dcgm-exporter"

Install AIBrix and Envoy Gateway
--------------------------------

Clone the AIBrix repository:

.. code-block:: bash

    git clone https://github.com/vllm-project/aibrix.git
    cd aibrix

Choose either Kustomize or Helm to install Envoy Gateway, CRDs, and AIBrix core
components:

- **Option A: Kustomize** (installs bundled dependencies including Envoy Gateway,
  CRDs, and core components):

  .. code-block:: bash

      kubectl apply -k config/dependency --server-side
      kubectl apply -k config/crd --server-side
      kubectl apply -k config/default

- **Option B: Stable Helm** (see the *Stable Version Using Helm* prerequisites in
  :doc:`installation` — ``dist/chart`` does not bundle Gateway API or Envoy
  Gateway, so install Envoy Gateway and the AIBrix CRDs first):

  .. code-block:: bash

      # 1. Install Envoy Gateway (includes Gateway API CRDs)
      helm install eg oci://docker.io/envoyproxy/gateway-helm --version v1.2.8 \
        -n envoy-gateway-system --create-namespace \
        --set config.envoyGateway.extensionApis.enableEnvoyPatchPolicy=true

      # 2. Install AIBrix CRDs and core chart
      kubectl apply -f dist/chart/crds/
      helm install aibrix dist/chart -f dist/chart/stable.yaml \
        -n aibrix-system --create-namespace

Verify that the AIBrix control plane and Envoy Gateway pods are running and that
AKS provisioned a LoadBalancer IP for Envoy Gateway:

.. code-block:: bash

    kubectl get pods -n aibrix-system
    kubectl get pods -n envoy-gateway-system
    kubectl get svc -n envoy-gateway-system

Deploy and Query a Model
------------------------

1. Deploy a vLLM model following :doc:`../quickstart`. If your GPU node pool was
   created with ``--node-taints sku=gpu:NoSchedule``, add the matching
   toleration to the model ``Deployment`` pod spec:

   .. code-block:: yaml

       tolerations:
         - key: "sku"
           operator: "Equal"
           value: "gpu"
           effect: "NoSchedule"

2. Query the model through the AKS Envoy Gateway LoadBalancer IP:

   .. code-block:: bash

       LB_IP=$(kubectl get svc -n envoy-gateway-system \
         -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg \
         -o jsonpath='{.items[0].status.loadBalancer.ingress[0].ip}')
       ENDPOINT="${LB_IP}:80"

       curl "http://${ENDPOINT}/v1/chat/completions" \
         -H "Content-Type: application/json" \
         -d '{
             "model": "deepseek-r1-distill-llama-8b",
             "messages": [
                 {"role": "system", "content": "You are a helpful assistant."},
                 {"role": "user", "content": "help me write a random generator in python"}
             ]
         }'

Using Azure Blob Storage for Model Weights
------------------------------------------

To load model weights from **Azure Blob Storage** without storing account keys
or SAS tokens on AKS, use Microsoft Entra Workload Identity:

1. Create a user-assigned managed identity, grant it ``Storage Blob Data Reader``
   on your Azure Blob Storage account or container, and establish a federated
   credential matching your pod's Kubernetes ``ServiceAccount``.
2. Annotate the ``ServiceAccount`` with
   ``azure.workload.identity/client-id`` and label model pods with
   ``azure.workload.identity/use: "true"``.
3. Choose how to load weights from Azure Blob Storage into vLLM:

   - **Direct streaming (vLLM >= v0.18.0):** The Quickstart manifest linked
     above uses ``vllm/vllm-openai:v0.11.0``, which does not recognize ``az://``
     URIs. Use a vLLM image ``>= v0.18.0`` (for example,
     ``vllm/vllm-openai:v0.23.0`` from the `AKS Run:ai Model Streamer
     walkthrough <https://blog.aks.azure.com/2026/07/13/runai-streamer-vllm>`_)
     with ``--load-format runai_streamer``, ``--served-model-name`` matching
     the ``model.aibrix.ai/name`` pod label and the ``model`` field in the
     ``curl`` example above, and ``AZURE_STORAGE_ACCOUNT_NAME``:

     .. code-block:: yaml

         containers:
           - name: vllm-openai
             image: vllm/vllm-openai:v0.23.0
             args:
               - az://mycontainer/my-model/
               - --served-model-name
               - deepseek-r1-distill-llama-8b
               - --load-format
               - runai_streamer
               - --port
               - "8000"
             env:
               - name: AZURE_STORAGE_ACCOUNT_NAME
                 value: "myaccount"

   - **Init-container staging (any vLLM version, including the Quickstart image):**
     Download weights from Azure Blob Storage into a shared volume
     (``emptyDir`` or PVC) in an init container before starting vLLM, and point
     ``--model`` at the mounted local directory.

Cleanup
-------

When finished testing, delete the resource group to remove the AKS cluster and
avoid ongoing GPU charges:

.. code-block:: bash

    az group delete --name "${RESOURCE_GROUP}" --yes --no-wait
