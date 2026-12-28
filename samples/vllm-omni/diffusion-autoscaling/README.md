# Scale the Wan diffusion transformer with KPA

This overlay scales only the `dit` role of the [Wan text-to-video pipeline](../diffusion-disaggregation/).
The encoder and VAE each keep one Pod. The DiT starts with one Pod and can grow to two.

The exporter reads `vllm_omni:stage_waiting_requests{stage="1"}` from the encoder's
`/metrics` endpoint and exposes it as `wan_dit_waiting`. In vLLM-Omni v0.32.0 this
gauge already sums the latest queue snapshots across DiT replicas. Snapshots
update when diffusion outputs arrive. During a long denoising step, requests
can queue before the gauge rises, so KPA may take longer to scale out.

In a six-client run with 25 denoising steps, the first nonzero DiT sample
appeared about six seconds into the burst, just before the first video
completed. The exporter poll first saw the backlog about two seconds after
that video completed. Timing depends on step duration and polling intervals.

A missing, invalid or duplicate DiT series returns HTTP 503 so a failed scrape cannot be mistaken for an idle queue.

## Deploy

Follow [Prepare the node](../diffusion-disaggregation/#prepare-the-node) first.
Reserve four GPU allocations on the same node for the three stages and the
extra DiT Pod. NVIDIA time-slicing can provide these allocations on one GPU
for functional tests. It shares GPU memory and compute across Pods.

Enable the AIBrix StormService and PodAutoscaler controllers.
Use the `default` namespace. This overlay includes the base workload, so
apply it once from the repository root.

```bash
BASE=samples/vllm-omni/diffusion-disaggregation
SAMPLE=samples/vllm-omni/diffusion-autoscaling
kubectl apply -k "$SAMPLE"
kubectl -n default wait --for=condition=Ready stormservice/wan-egd --timeout=35m
kubectl -n default rollout status deployment/wan-dit-metrics --timeout=3m
```

In two separate terminals, forward the HTTP and metrics Services. Keep the
forwards running until the test finishes.

```bash
kubectl -n default port-forward svc/wan-egd-encoder-http 18000:8000
```

```bash
kubectl -n default port-forward svc/wan-dit-metrics 19090:9090
```

Back in the first terminal, run a warm-up request with Bash, curl and ffprobe.
Check that the UID list contains one encoder and one VAE before applying load.
The stage metric may be absent until the first video completes. Confirm that
`wan_dit_waiting` is zero before applying the [KPA policy](podautoscaler.yaml).

```bash
export URL=http://127.0.0.1:18000
export RESULTS=$(mktemp -d)
fixed_stage_uids() {
  kubectl -n default get pods -l 'storm-service-name=wan-egd,role-name in (encoder,vae)' \
    -o custom-columns=NAME:.metadata.name,UID:.metadata.uid --no-headers | sort
}
fixed_stage_uids | tee "$RESULTS/before.uids"
bash "$BASE/smoke.sh" "$URL" "$RESULTS/before.mp4"
curl -fsS http://127.0.0.1:19090/metrics | grep -x 'wan_dit_waiting 0' &&
  kubectl apply -f "$SAMPLE/podautoscaler.yaml"
```

## Drive the DiT queue

Watch the Pods in another terminal with
`kubectl -n default get pods -l storm-service-name=wan-egd -w`.
Run 36 requests at concurrency six. The longer denoising step count keeps
the DiT busy while the second replica loads its weights. Adjust the load if
the queue drains too quickly on your hardware.

```bash
seq 1 36 | xargs -P 6 -I '{}' sh -ec '
  curl --fail --silent --show-error --max-time 600 \
    "$URL/v1/videos/sync" -F model=wan-t2v \
    -F "prompt=A red sailboat glides across a blue mountain lake in morning sunlight." \
    -F width=320 -F height=192 -F num_frames=17 -F fps=8 \
    -F num_inference_steps=25 -F guidance_scale=5 -F seed=42 \
    -o "$RESULTS/$1.mp4"
  frames=$(ffprobe -v error -select_streams v:0 -count_frames \
    -show_entries stream=nb_read_frames -of csv=p=0 "$RESULTS/$1.mp4")
  test "$frames" = 17
' _ '{}'
```

## Verify scale-out and scale-in

KPA targets one waiting request. Check the encoder logs for the second
stage 1 replica attaching. A Running Pod can still be loading weights.
After the queue drains, allow time for the observation window, the 60-second
scale-down cooldown and Pod termination. Confirm that the scaling history
shows 1 → 2 → 1 and the encoder logs show the replica detaching.
Check that the encoder and VAE UIDs are unchanged, then run the smoke test
again with one DiT Pod.

```bash
curl -fsS http://127.0.0.1:19090/metrics
kubectl -n default get podautoscaler wan-dit -o jsonpath='{.status.scalingHistory}{"\n"}'
kubectl -n default logs -l storm-service-name=wan-egd,role-name=encoder -c omni --tail=2000 \
  | grep -E 'attached remote replica stage=1|detached replica stage=1'
fixed_stage_uids > "$RESULTS/after.uids"
diff -u "$RESULTS/before.uids" "$RESULTS/after.uids"
bash "$BASE/smoke.sh" "$URL" "$RESULTS/after.mp4"
```

## Clean up

Stop both port forwards. Deleting the overlay also deletes the base Wan
workload. The checkpoint and the videos in `$RESULTS` remain on disk.

```bash
kubectl delete -f "$SAMPLE/podautoscaler.yaml"
kubectl delete -k "$SAMPLE"
```
