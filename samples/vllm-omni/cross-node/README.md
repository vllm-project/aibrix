# Run Qwen2.5-Omni-3B across three GPU nodes

This manifest places Thinker, Talker and Code2Wav on different
hosts. Both stage transfers use NIXL over UCX TCP. Each Pod has a private
`/dev/shm` volume. Only Thinker serves HTTP.

Use a cluster with the [StormService and Gateway prerequisites](../stormservice/),
three schedulable nodes with one available NVIDIA GPU each, and direct Pod IP
connectivity between the nodes. Allow traffic between the three Pods, including
the master port (26000), NIXL handshakes and dynamically allocated transport
ports. The Pods need access to download the model at startup.

The manifest uses the same StormService and generated Services as the
[single-node example](../stormservice/). Choose one deployment per namespace.
The Talker autoscaling example uses the single-node configuration.

## Deploy and verify

Run from the repository root in a test cluster. Check the current context
before applying the manifests.

```bash
SAMPLE=samples/vllm-omni/cross-node/qwen2-5-omni-3b-nixl.yaml
kubectl apply --dry-run=server -f "$SAMPLE"
kubectl apply -f "$SAMPLE"
kubectl -n default get pods -l storm-service-name=qwen2-5-omni-stages -o wide
```

Check for three distinct nodes. Wait for both workers to register with
Thinker. If a Pod stays Pending, check GPU availability and the required
hostname anti-affinity.

```bash
kubectl -n default logs -l storm-service-name=qwen2-5-omni-stages \
  -c omni --prefix --tail=-1 | grep -E 'registered from host|NixlConnector|Orchestrator ready'
```

Start the [Thinker and Gateway port forwards](../stormservice/#call-the-openai-compatible-api)
in separate terminals. A text response only exercises Thinker. Request audio
to check both transfers and verify that the returned WAV contains non-silent samples.

```bash
RESULTS=$(mktemp -d)
python3 samples/vllm-omni/stormservice/smoke.py http://127.0.0.1:18000 "$RESULTS/direct"
python3 samples/vllm-omni/stormservice/smoke.py http://127.0.0.1:18888 "$RESULTS/gateway"
```

If audio times out, compare the NIXL listener addresses in the logs with the
Pod IPs and check network policies between stages. The Head health endpoint
can succeed even when a transfer fails.

## Clean up

```bash
kubectl delete -f samples/vllm-omni/cross-node/qwen2-5-omni-3b-nixl.yaml
```
