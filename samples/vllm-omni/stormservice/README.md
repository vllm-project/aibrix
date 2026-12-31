# Serve Qwen2.5-Omni with StormService

This example runs a `Pooled` StormService with one RoleSet and three roles. Thinker hosts the HTTP API and OmniMaster. Talker and Code2Wav run as headless workers. A dedicated master Service publishes the Thinker address during startup, while the HTTP Service selects a Ready Thinker. The workers wait for the master port before starting.

Use an [AIBrix installation](https://aibrix.readthedocs.io/latest/getting_started/installation/installation.html) with StormService and ModelRouter support for the `gateway` field and a GPU node that can accommodate all three Pods. Each Pod requests one `nvidia.com/gpu`, and Pod affinity places all roles on the same node. If your cluster exposes GPU support through a RuntimeClass, set `runtimeClassName` in each role's Pod template. The namespace must allow `hostIPC: true` because the stages exchange payloads through `/dev/shm`. The Pods download the pinned model revision when they first start.

For queue-based Talker scaling, see the [Talker autoscaling example](../autoscaling/README.md).

## Upgrading an existing deployment

For an existing StormService with one replica and no explicit mode, set
`spec.mode: Pooled` before enabling Gateway access. Internal Services keep
their DNS names. With inferred Pooled mode and rolling updates, their selectors
can span revisions, so ModelRouter skips Gateway routing.

If you are moving a model from a Deployment to a StormService, check the
existing HTTPRoute before retiring the Deployment. Older ModelRouter versions
created routes without ownership labels. Verify the route's origin and backend
against your deployment records. Only for a confirmed ModelRouter route, opt
in to management using the actual route name and Gateway namespace.

```bash
kubectl -n aibrix-system get httproute qwen2-5-omni-3b-router -o yaml
kubectl -n aibrix-system label httproute qwen2-5-omni-3b-router model.aibrix.ai/managed-route=true
```

This permits ModelRouter to update the route and remove it on opt-out.
Leave manual routes and routes of uncertain origin unlabeled. Deploy the
StormService and wait for its HTTP endpoint before removing the old Deployment.
After the handoff, check the backend and confirm `Accepted=True` and
`ResolvedRefs=True`.

## Deploy the pipeline

From the repository root, apply the StormService in the `default` namespace.

```bash
SAMPLE=samples/vllm-omni/stormservice

kubectl apply --dry-run=server -f "$SAMPLE/qwen2-5-omni-3b.yaml"
kubectl apply -f "$SAMPLE/qwen2-5-omni-3b.yaml"
kubectl -n default get stormservice,roleset,pod,svc
```

StormService creates both Services. ModelRouter reads the model name from the StormService and routes requests to the single entry with `gateway: true`. Its ReferenceGrant allows the Gateway namespace to reference the Thinker HTTP Service. Removing `gateway` keeps both Services for internal use. ModelRouter uses its configured model paths and Gateway timeout.

When migrating from the manual example, upgrade the controllers first. Older parsers reject the entire annotation if it contains `gateway`. Remove the previous sample's manual Gateway resources using its original `gateway.yaml` before applying the new manifest. Retire the old Services only after all workers have switched to the generated master address.

```bash
kubectl -n default get referencegrant
kubectl -n aibrix-system describe httproute qwen2-5-omni-3b-router
```

Once the Thinker Pod exists, wait for its HTTP readiness probe and confirm that its logs show both remote stage registrations. The two workers have no HTTP server. Their Pod status indicates that the container is running, and the registration logs and successful audio request verify pipeline availability.

```bash
HEAD_SELECTOR='storm-service-name=qwen2-5-omni-stages,role-name=thinker'
kubectl -n default wait --for=condition=Ready pod -l "$HEAD_SELECTOR" --timeout=35m
kubectl -n default logs -l "$HEAD_SELECTOR" -c omni --tail=250 \
  | grep -E 'OmniMasterServer|Orchestrator ready'
```

## Call the OpenAI-compatible API

In separate terminals, start port forwards for the model Service and AIBrix Gateway. The Gateway command finds the proxy Service for the default `aibrix-eg` Gateway.

```bash
kubectl -n default port-forward svc/qwen2-5-omni-stages-thinker-http 18000:8000
```

```bash
GATEWAY_SELECTOR='gateway.envoyproxy.io/owning-gateway-name=aibrix-eg,gateway.envoyproxy.io/owning-gateway-namespace=aibrix-system'
GATEWAY_SERVICE=$(kubectl -n envoy-gateway-system get svc -l "$GATEWAY_SELECTOR" \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n envoy-gateway-system port-forward "svc/$GATEWAY_SERVICE" 18888:80
```

Send a chat request with `modalities: ["audio"]`. Run it with `BASE=http://127.0.0.1:18000` to call the head directly, or `BASE=http://127.0.0.1:18888` to use the Gateway. The examples send the model name in the HTTP header as well as the body so the generated route also works with a standalone Envoy Gateway. Use an authorization header when required by your Gateway.

```bash
BASE=http://127.0.0.1:18888
curl --fail-with-body --silent --show-error --max-time 90 \
  "$BASE/v1/chat/completions" \
  -H 'model: qwen2-5-omni-3b' \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "qwen2-5-omni-3b",
    "messages": [{"role": "user", "content": "In one sentence, what is speech synthesis?"}],
    "modalities": ["audio"],
    "stream": false
  }' -o response.json

python3 - <<'PY'
import base64
import json
from pathlib import Path

response = json.loads(Path("response.json").read_text())
audio = response["choices"][0]["message"]["audio"]["data"]
Path("audio.wav").write_bytes(base64.b64decode(audio, validate=True))
PY
```

Run the smoke check against each address to save both JSON responses and verify the returned WAV frames. Set `AIBRIX_API_KEY` in the environment if the Gateway expects a bearer token.

```bash
RESULTS=$(mktemp -d)
python3 "$SAMPLE/smoke.py" http://127.0.0.1:18000 "$RESULTS/direct"
python3 "$SAMPLE/smoke.py" http://127.0.0.1:18888 "$RESULTS/gateway"
```

### Python OpenAI SDK

Install the `openai` package in the same Python environment that runs your client script. If you need a new environment, create one locally.

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install openai
```

Point `base_url` at the Gateway with the `/v1` suffix. Set `AIBRIX_API_KEY` if your Gateway requires authentication.

```python
import base64
import os
from pathlib import Path

from openai import OpenAI

client = OpenAI(
    base_url=os.environ.get("AIBRIX_BASE_URL", "http://127.0.0.1:18888/v1"),
    api_key=os.environ.get("AIBRIX_API_KEY", "unused"),
    timeout=90,
    max_retries=0,
)
response = client.chat.completions.create(
    model="qwen2-5-omni-3b",
    messages=[{"role": "user", "content": "In one sentence, what is speech synthesis?"}],
    extra_headers={"model": "qwen2-5-omni-3b"},
    extra_body={"modalities": ["audio"]},
)
audio = response.choices[0].message.audio
Path("audio.wav").write_bytes(base64.b64decode(audio.data, validate=True))
```

Use `extra_body={"modalities": ["text"]}` and read `response.choices[0].message.content` for text output.

## Clean up

Deleting the StormService also removes its generated Services, route and grant when no other workload uses them.

```bash
kubectl delete -f "$SAMPLE/qwen2-5-omni-3b.yaml"
```
