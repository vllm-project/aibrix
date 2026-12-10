# Scale SGLang-Omni on scheduler queue depth

The PodAutoscaler's `pod` source reads registered native SGLang gauges from
the model server's `/metrics` when the server exposes them for one SGLang-Omni
scheduler stage.
Set `model.aibrix.ai/engine: sglang-omni` on the Deployment's Pods.

| PodAutoscaler target | SGLang-Omni gauge | Measurement |
| --- | --- | --- |
| `num_requests_waiting` | `sglang:num_queue_reqs` | Waiting requests at the selected scheduler stage |
| `num_requests_running` | `sglang:num_running_reqs` | Running requests at the selected scheduler stage |
| `kv_cache_usage_perc` | `sglang:token_usage` | KV cache fraction at the selected stage, where 1 means 100 percent |
| `avg_generation_throughput_toks_per_s` | `sglang:gen_throughput` | Tokens generated per second at the selected stage |

## Deploy Qwen3-TTS CustomVoice

The [Deployment](qwen3-tts.yaml) uses
`Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice` at revision
`85e237c12c027371202489a0ec509ded67b5e4b5`. It serves on port `8000` and
enables metrics on `tts_engine` with one running request at a time to create
a backlog during the test. Allow one GPU allocation per replica. The live
KPA and APA runs used two time-sliced allocations on one A100.

The stable PyPI release `sglang-omni==0.2.0` does not export these
[stage-labeled gauges](https://github.com/sgl-project/sglang-omni/blob/de9722c4062643c59e9ca06d4d600692d86008d0/tests/unit_test/cli/test_serve_metrics.py#L24-L54).
Build a CUDA image on Linux amd64 from the tested source revision
`de9722c4062643c59e9ca06d4d600692d86008d0`. The tag below identifies that
checkout. Use its Dockerfile for the runtime dependencies and install the
pinned source into the image.

```sh
omni_source="$(mktemp -d)/sglang-omni"
git clone --depth 1 --branch voxt-v2.1.5-beta.20261206.183 \
  https://github.com/sgl-project/sglang-omni.git "$omni_source"
docker build -f "$omni_source/docker/Dockerfile" \
  -t sglang-omni-runtime:de9722c4 "$omni_source"
docker build -f - -t sglang-omni:de9722c4 "$omni_source" <<'DOCKERFILE'
FROM sglang-omni-runtime:de9722c4
ENV SGLANG_OMNI_AUTO_CLONE=0
COPY . /opt/sglang-omni
RUN uv pip install --python /opt/sglang/bin/python3 --no-deps /opt/sglang-omni
DOCKERFILE
```

Make the image available on the GPU nodes. If using a registry, replace the
image in `qwen3-tts.yaml` with the pushed digest. From this sample directory,
apply the Deployment, Service, and policy in a test namespace with no existing
`qwen3-tts` resources.

```sh
kubectl apply -f qwen3-tts.yaml
kubectl rollout status deployment/qwen3-tts --timeout=30m
```

## Stage and metric requirements

Enable metrics for only the chosen scheduler stage. Use one instance of that
stage per Pod and keep SGLang's default reporting ranks. The direct `pod`
source expects one stage and one value per gauge after SGLang rank
aggregation. For queue depth, zero means an empty queue. A missing gauge or
several stage values produce a collection error. The selected stage counts
its own requests.
Whole-pipeline queue depth would require request deduplication across stages
at the model server. To monitor several stages and scale on just one,
configure Prometheus Adapter to expose a scalar per Pod for that stage and
use a `custom` metric source.

The [dual-GPU Qwen3-Omni serving example](../../sglang-omni/qwen3-omni-30b-a3b.yaml)
is an alternative pending autoscaling verification. For that experiment,
replace the serving sample's `sglang-omni==0.2.0` installation with a
metrics-capable build. Add `--thinker.engine.enable_metrics=true`, label the
Pods `model.aibrix.ai/engine: sglang-omni`, and set the policy's
`spec.scaleTargetRef.name` to `qwen3-omni`. Allow two GPUs per replica and use
the Qwen3-Omni chat request for load.

## Verify collection and scaling

1. Start with one Ready replica. Set `base` to the Gateway URL or the
   Service URL from inside the cluster. Send one warm-up request and confirm
   it returns a WAV. Port-forward the model server to inspect its metrics.

   ```sh
   cat >request.json <<'JSON'
   {
     "model": "qwen3-tts",
     "input": "This is a scheduler validation request. The queue grows while concurrent requests wait for the speech model.",
     "voice": "vivian",
     "language": "English",
     "response_format": "wav"
   }
   JSON
   curl -fsS --max-time 180 "$base/v1/audio/speech" \
     -H 'Content-Type: application/json' --data-binary @request.json -o warmup.wav
   kubectl port-forward deployment/qwen3-tts 18000:8000
   ```

   In another terminal, confirm both raw gauges share the expected `stage`
   label and the waiting gauge is zero at idle before creating these
   queue-based policies. Verify the running gauge's idle behavior separately
   before using it as a scaling target.

   ```sh
   curl -fsS http://localhost:18000/metrics |
     grep -E '^sglang:num_(queue|running)_reqs\{'
   ```

2. Apply `kpa.yaml` or `apa.yaml`. Both target an average of one waiting
   request per replica. Wait for the Deployment and the autoscaler to report
   one replica.
3. Send concurrent requests. Repeat the burst while the second replica
   starts. Check that `sglang:num_queue_reqs` rises above the policy target,
   both replicas become Ready, and the responses contain playable audio.

   ```sh
   seq 1 16 | xargs -P 8 -I '{}' curl -fsS --max-time 300 \
     "$base/v1/audio/speech" -H 'Content-Type: application/json' \
     --data-binary @request.json -o "response-{}.wav"
   ```

4. Stop the load. Confirm the raw stage queue returns to zero and the
   Deployment returns to one Ready replica after the scale-down window.
   If the raw gauge is missing or retains its last value after the queue
   drains, record the engine build and the raw series as a verification
   failure for the engine exporter.
5. In a separate run, reach two Ready replicas and point the test
   PodAutoscaler's metrics source to an unused Pod port before stopping the
   load. Confirm a new `FailedComputeScale` event and that the two replicas
   hold. Restore the source port and verify the Deployment returns to one
   Ready replica.

   ```sh
   kubectl patch podautoscaler sglang-omni --type=json -p \
     '[{"op":"replace","path":"/spec/metricsSources/0/port","value":"1"}]'
   kubectl describe podautoscaler sglang-omni
   kubectl patch podautoscaler sglang-omni --type=json -p \
     '[{"op":"replace","path":"/spec/metricsSources/0/port","value":"8000"}]'
   ```
6. Delete the applied policy before testing the other strategy. Record the
   engine image digest, model revision, AIBrix commit, GPU type, load settings,
   raw gauge samples, and replica changes for each run.
