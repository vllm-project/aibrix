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
  (``az``) signed in with ``az login``.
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

3. Add an NVIDIA GPU node pool:

   .. code-block:: bash

       az aks nodepool add \
         --resource-group "${RESOURCE_GROUP}" \
         --cluster-name "${CLUSTER_NAME}" \
         --name "${GPU_NODEPOOL}" \
         --node-count 1 \
         --node-vm-size "${GPU_VM_SIZE}" \
         --node-taints sku=gpu:NoSchedule

   .. note::
      By default, AKS installs NVIDIA GPU drivers and the device plugin on
      supported GPU VM sizes. If you prefer to manage drivers with the
      `NVIDIA GPU Operator <https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/index.html>`_,
      pass ``--skip-gpu-driver-install`` when adding the node pool and then
      install the GPU Operator via Helm:

      .. code-block:: bash

          helm repo add nvidia https://helm.ngc.nvidia.com/nvidia && helm repo update
          helm install --wait --generate-name \
            -n gpu-operator --create-namespace \
            nvidia/gpu-operator

4. Fetch cluster credentials and verify the GPU node is ready and advertising
   ``nvidia.com/gpu``:

   .. code-block:: bash

       az aks get-credentials \
         --resource-group "${RESOURCE_GROUP}" \
         --name "${CLUSTER_NAME}"

       kubectl get nodes -o custom-columns="NAME:.metadata.name,GPUS:.status.allocatable.nvidia\.com/gpu"

Install AIBrix and Envoy Gateway
--------------------------------

Clone the AIBrix repository:

.. code-block:: bash

    git clone https://github.com/vllm-project/aibrix.git
    cd aibrix

Choose either Kustomize or Helm to install AIBrix dependencies (including Envoy
Gateway), CRDs, and core components:

- **Option A: Kustomize**

  .. code-block:: bash

      kubectl apply -k config/dependency --server-side
      kubectl apply -k config/crd --server-side
      kubectl apply -k config/default

- **Option B: Helm**

  .. code-block:: bash

      helm install aibrix dist/chart -f dist/chart/stable.yaml -n aibrix-system --create-namespace

Verify that the AIBrix control plane and Envoy Gateway pods are running and that
AKS provisioned a LoadBalancer IP for Envoy Gateway:

.. code-block:: bash

    kubectl get pods -n aibrix-system
    kubectl get pods -n envoy-gateway-system
    kubectl get svc -n envoy-gateway-system

Deploy and Query a Model
------------------------

1. Deploy a vLLM model following :doc:`../quickstart`. Ensure the serving pod
   spec includes the GPU toleration matching your node pool taint
   (``sku=gpu:NoSchedule``) if tainted above.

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

When using Microsoft Entra Workload Identity on AKS:

1. Create a user-assigned managed identity, grant it ``Storage Blob Data Reader``
   on your Azure Blob Storage account or container, and establish a federated
   credential matching your pod's Kubernetes ``ServiceAccount``.
2. Annotate the ``ServiceAccount`` with
   ``azure.workload.identity/client-id`` and label pods with
   ``azure.workload.identity/use: "true"``.
3. Set ``AZURE_STORAGE_ACCOUNT_NAME="myaccount"`` on your serving or downloader
   container to access ``az://mycontainer/my-model/`` without storing account
   keys or SAS tokens.

Cleanup
-------

When finished testing, delete the resource group to remove the AKS cluster and
avoid ongoing GPU charges:

.. code-block:: bash

    az group delete --name "${RESOURCE_GROUP}" --yes --no-wait
