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

## Enable one scheduler stage

Use a SGLang-Omni build with
[stage-labeled Prometheus export](https://github.com/sgl-project/sglang-omni/blob/de9722c4062643c59e9ca06d4d600692d86008d0/tests/unit_test/cli/test_serve_metrics.py#L24-L54).
Pin the engine build and model revision when collecting results. The
`sglang-omni==0.2.0` serving configuration used in the deployment example needs
a metrics-capable build for this test.

Add the dotted stage setting to the existing model server arguments. Use the
stage for the scheduler whose load should drive scaling.

| Deployment | Stage | Server argument |
| --- | --- | --- |
| `qwen3-omni` | `thinker` | `--thinker.engine.enable_metrics=true` |
| `qwen3-tts` | `tts_engine` | `--tts_engine.engine.enable_metrics=true` |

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

## Verify collection and scaling

Run on a GPU cluster with enough free GPUs for two Ready replicas. Use one
GPU per replica for [Qwen3-TTS](https://github.com/sgl-project/sglang-omni/blob/de9722c4062643c59e9ca06d4d600692d86008d0/docs/cookbook/qwen3_tts.md)
and two for the [Qwen3-Omni speech example](../../sglang-omni/qwen3-omni-30b-a3b.yaml).
These policies target the sample Deployment `qwen3-omni` on port `8000`.
For the single-GPU run, deploy the TTS model as `qwen3-tts` and set
`spec.scaleTargetRef.name` to that name.

1. Start with one Ready replica. Send a warm-up request through the Gateway
   and wait for it to finish. Port-forward the model server.

   ```sh
   deployment=qwen3-omni # Use qwen3-tts for the single-GPU run.
   kubectl port-forward "deployment/$deployment" 18000:8000
   ```

   In another terminal, confirm both raw gauges share the expected `stage`
   label and the waiting gauge is zero at idle before creating these
   queue-based policies. Verify the running gauge's idle behavior separately
   before using it as a scaling target.

   ```sh
   curl -fsS http://localhost:18000/metrics |
     grep -E '^sglang:num_(queue|running)_reqs\{'
   ```

2. Apply `kpa.yaml` or `apa.yaml`. The examples target an average of two waiting
   requests per replica. Wait for the Deployment and the autoscaler to report
   one replica.
3. Send concurrent requests through the Gateway using the model's serving
   example. For a controlled backlog, set `max_running_requests` to one on the
   chosen stage for this test (for TTS, use
   `--tts_engine.engine.max_running_requests=1`). Save the serving
   example's request body as `request.json`. For TTS, with `base` set to the
   Gateway URL, run the following burst. Repeat while the second replica
   starts, check the responses, and confirm that the new replica serves
   requests.

   ```sh
   seq 1 12 | xargs -P 6 -I '{}' curl -fsS --max-time 300 \
     "$base/v1/audio/speech" -H 'Content-Type: application/json' \
     --data-binary @request.json -o "response-{}.wav"
   ```

   Use the matching Gateway endpoint and request body for the dual-GPU run.
   Check that `sglang:num_queue_reqs` rises above the policy target.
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
