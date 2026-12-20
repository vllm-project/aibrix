.. _quickstart:

==========
Quickstart
==========

Installing AIBrix in your Kubernetes Cluster
----------------------------------------------

Install AIBrix Components
~~~~~~~~~~~~~~~~~~~~~~~~~

Get your kubernetes cluster ready, run following commands to install aibrix components in your cluster.

.. note::
    If you just want to install specific components or specific version, please check installation guidance for more installation options.
    AIBrix also provides the helm chart way, check installation guidance for more details.

.. code-block:: bash

    kubectl apply -f https://github.com/vllm-project/aibrix/releases/download/v0.8.0/aibrix-dependency-v0.8.0.yaml --server-side
    kubectl apply -f https://github.com/vllm-project/aibrix/releases/download/v0.8.0/aibrix-core-crds-v0.8.0.yaml --server-side
    kubectl apply -f https://github.com/vllm-project/aibrix/releases/download/v0.8.0/aibrix-core-v0.8.0.yaml

Wait for few minutes and run `kubectl get pods -n aibrix-system` to check pod status util they are ready.

.. code-block:: bash

    NAME                                         READY   STATUS    RESTARTS   AGE
    aibrix-controller-manager-56576666d6-gsl8s   1/1     Running   0          5h24m
    aibrix-gateway-plugins-c6cb7545-r4xwj        1/1     Running   0          5h24m
    aibrix-gpu-optimizer-89b9d9895-t8wnq         1/1     Running   0          5h24m
    aibrix-kuberay-operator-6dcf94b49f-l4522     1/1     Running   0          5h24m
    aibrix-metadata-service-6b4d44d5bd-h5g2r     1/1     Running   0          5h24m
    aibrix-redis-master-84769768cb-fsq45         1/1     Running   0          5h24m


Deploy base model
~~~~~~~~~~~~~~~~~

Save yaml as `model.yaml` and run `kubectl apply -f model.yaml`.

.. literalinclude:: ../../../samples/quickstart/model.yaml
   :language: yaml

Ensure that:

1. The `Service` name matches the `model.aibrix.ai/name` label value in the `Deployment`.
2. The `--served-model-name` argument value in the `Deployment` command is also consistent with the `Service` name and `model.aibrix.ai/name` label.

Deploy Prefill-Decode (PD) Disaggregation Model
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Save yaml as `pd-model.yaml` and run `kubectl apply -f pd-model.yaml`.

.. literalinclude:: ../../../samples/quickstart/pd-model.yaml
   :language: yaml


.. note::
   We use an AIBrix-enhanced vLLM image with KVCache and NIXL support for disaggregated inference. For detailed information about available images, compatibility, and build instructions, see :ref:`container-images`.

Invoke the model endpoint using gateway API
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Choose one of the following options to export the gateway address as ``ENDPOINT`` (``host:port``).
Run the curl, Python, and Go examples below from the same shell.

**Use a LoadBalancer**

.. code-block:: bash

    LB_IP=$(kubectl get svc/envoy-aibrix-system-aibrix-eg-903790dc -n envoy-gateway-system -o=jsonpath='{.status.loadBalancer.ingress[0].ip}')
    export ENDPOINT="${LB_IP}:80"

**Use port forwarding (for clusters without LoadBalancer support)**

.. code-block:: bash

    kubectl -n envoy-gateway-system port-forward service/envoy-aibrix-system-aibrix-eg-903790dc 8888:80 &
    export ENDPOINT="localhost:8888"

.. attention::

    Some cloud provider like AWS EKS expose the endpoint at hostname field, if that case, you should use ``.status.loadBalancer.ingress[0].hostname`` instead.

.. code-block:: bash

    # list models
    curl -v http://${ENDPOINT}/v1/models/

    # completion api
    curl -v http://${ENDPOINT}/v1/completions \
        -H "Content-Type: application/json" \
        -H "routing-strategy: random" \
        -d '{
            "model": "deepseek-r1-distill-llama-8b",
            "prompt": "San Francisco is a",
            "max_tokens": 128,
            "temperature": 0
        }'

    # chat completion api
    curl http://${ENDPOINT}/v1/chat/completions \
    -H "Content-Type: application/json" \
    -H "routing-strategy: random" \
    -d '{
        "model": "deepseek-r1-distill-llama-8b",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "help me write a random generator in python"}
        ]
    }'

.. note::

    To test PD disaggregation, add the ``routing-strategy`` header to ``pd``. For example:

    .. code-block:: bash

        curl -v http://${ENDPOINT}/v1/chat/completions \
        -H "routing-strategy: pd" \
        -H "Content-Type: application/json" \
        -d '{
            "model": "deepseek-r1-distill-llama-8b",
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "help me write a random generator in python"}
            ],
            "temperature": 0.7
        }'


.. code-block:: python

    import os

    from openai import OpenAI

    endpoint = os.environ["ENDPOINT"]
    client = OpenAI(base_url=f"http://{endpoint}/v1", api_key="OPENAI_API_KEY",
                    default_headers={'routing-strategy': 'least-request'})

    completion = client.chat.completions.create(
        model="deepseek-r1-distill-llama-8b",
        messages=[
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "What is the capital of California?"}
        ]
    )
    print(completion.choices[0].message.content)

.. code-block:: go

    // multiturn conversation
    package main

    import (
        "context"
        "log"
        "os"

        "github.com/openai/openai-go"
        "github.com/openai/openai-go/option"
    )

    func main() {
        endpoint := os.Getenv("ENDPOINT")
        if endpoint == "" {
            log.Fatal("Set ENDPOINT to host:port in this shell before running the example")
        }

        client := openai.NewClient(
            option.WithBaseURL("http://" + endpoint + "/v1"),
            option.WithAPIKey("OPENAI_API_KEY"),
            option.WithHeader("routing-strategy", "prefix-cache"),
        )
        chatCompletion, err := client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
            Messages: []openai.ChatCompletionMessageParamUnion{
                openai.SystemMessage("You are a helpful assistant."),
                openai.UserMessage("What is the capital of California?"),
            },
            Model: "deepseek-r1-distill-llama-8b",
        })
        if err != nil {
            log.Fatalf("First chat completion failed: %v", err)
        }
        println(chatCompletion.Choices[0].Message.Content)

        chatCompletion, err = client.Chat.Completions.New(context.TODO(), openai.ChatCompletionNewParams{
            Messages: []openai.ChatCompletionMessageParamUnion{
                openai.SystemMessage("You are a helpful assistant."),
                openai.UserMessage("What is the capital of California?"),
                openai.AssistantMessage(chatCompletion.Choices[0].Message.Content),
                openai.UserMessage("What is the largest county of california?"),
            },
            Model: "deepseek-r1-distill-llama-8b",
        })
        if err != nil {
            log.Fatalf("Second chat completion failed: %v", err)
        }
        println(chatCompletion.Choices[0].Message.Content)
    }


If you meet problems exposing external IPs, feel free to debug with following commands. `101.18.0.4` is the ip of the gateway service.

.. code-block:: bash

    kubectl get svc -n envoy-gateway-system
    NAME                                     TYPE           CLUSTER-IP      EXTERNAL-IP   PORT(S)                                   AGE
    envoy-aibrix-system-aibrix-eg-903790dc   LoadBalancer   10.96.239.246   101.18.0.4    80:32079/TCP                              10d
    envoy-gateway                            ClusterIP      10.96.166.226   <none>        18000/TCP,18001/TCP,18002/TCP,19001/TCP   10d

For advanced development usage, please refer to the :ref:`development` section.

.. card:: What's next?
   :class-card: sd-border-1

   * :doc:`installation/installation`: production installation for your platform
   * :doc:`../features/gateway-routing/gateway-plugins`: choose a routing strategy for your workload
   * :doc:`../features/scaling-performance/autoscaling/autoscaling`: scale replicas on inference metrics
   * :doc:`../production/observability`: see what the system is doing
