# Scale the vLLM-Omni Talker role with KPA

This example scales the Talker role of the [Qwen2.5-Omni-3B StormService](../stormservice/README.md) on its own queue. Use AIBrix v0.8.0 or later and a node with four allocatable GPU resources for the three initial workers and the extra Talker replica.

The overlay enables scheduler statistics on the headless Talker and sets its `max_num_seqs` to 1 so the load below creates a backlog. The metrics Service reads the Head's `vllm:num_requests_waiting{stage="1"}` samples and publishes their sum as one external gauge. KPA scales the `talker` role on that gauge, with a range of one to two replicas.

## Deploy

From the repository root, run these commands in a cluster with AIBrix and Gateway installed.

```bash
NS=omni-storm-poc
BASE_SAMPLE=samples/vllm-omni/stormservice
SAMPLE=samples/vllm-omni/autoscaling

kubectl create namespace "$NS"
kubectl apply -k "$SAMPLE"
kubectl apply -f "$BASE_SAMPLE/gateway.yaml"
kubectl -n "$NS" wait --for=create pod \
  -l storm-service-name=qwen2-5-omni-stages,role-name=thinker --timeout=2m
kubectl -n "$NS" wait --for=condition=Ready pod \
  -l storm-service-name=qwen2-5-omni-stages,role-name=thinker --timeout=35m
kubectl -n "$NS" rollout status deployment/omni-stage-metrics --timeout=3m
kubectl -n "$NS" apply -f "$SAMPLE/podautoscaler.yaml"
```

In separate terminals, forward the Gateway and metrics Services.

```bash
GW_SVC=$(kubectl -n envoy-gateway-system get svc \
  -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg,gateway.envoyproxy.io/owning-gateway-namespace=aibrix-system \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n envoy-gateway-system port-forward "svc/$GW_SVC" 18888:80
```

```bash
kubectl -n omni-storm-poc port-forward svc/omni-stage-metrics 19090:9090
```

## Verify with audio requests

Use the existing smoke test to verify Gateway audio and confirm that the queue starts at zero. In separate terminals, watch the PodAutoscaler and the Talker Pods with `kubectl -n omni-storm-poc get podautoscaler -w` and `kubectl -n omni-storm-poc get pods -l role-name=talker -w`.

```bash
export BASE=http://127.0.0.1:18888
RESULTS=$(mktemp -d)
python3 "$BASE_SAMPLE/smoke.py" "$BASE" "$RESULTS/before"
curl -fsS http://127.0.0.1:19090/metrics
kubectl -n "$NS" get podautoscaler,stormservice,pod
```

Send text-to-audio requests at concurrency six. A cold Talker has to load the checkpoint before it can serve, so repeat the burst if it is still starting. If your Gateway uses authentication, include its authorization header.

```bash
seq 1 36 | xargs -P 6 -I '{}' sh -c '
  curl --fail-with-body --silent --show-error --max-time 115 \
    "$BASE/v1/chat/completions" \
    -H "Content-Type: application/json" \
    -d '"'"'{"model":"qwen2-5-omni-3b","messages":[{"role":"user","content":"In one sentence, what is speech synthesis?"}],"modalities":["audio"],"stream":false}'"'"' \
    -o /dev/null
' _ '{}'
```

During the burst, the Talker queue should rise and the Head should log a second Talker registration. Thinker and Code2Wav should each stay at one replica. Run the smoke test again while the second Talker is serving. After requests finish, wait for the queue to return to zero and KPA to scale Talker back to one. Verify audio again and inspect the scale decisions.

```bash
python3 "$BASE_SAMPLE/smoke.py" "$BASE" "$RESULTS/after"
kubectl -n "$NS" get podautoscaler qwen2-5-omni-talker \
  -o jsonpath='{.status.scalingHistory}{"\n"}'
```

The queue gauge is the input to this example. An unavailable scrape or absent Talker series makes the exporter return an error. The KPA policy uses a 60-second scale-down cooldown.

## Clean up

```bash
kubectl -n "$NS" delete -f "$SAMPLE/podautoscaler.yaml"
kubectl delete -f "$BASE_SAMPLE/gateway.yaml"
kubectl delete -k "$SAMPLE"
```
