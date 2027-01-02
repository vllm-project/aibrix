# Scale Wan video servers with KPA

Use a fresh [Wan deployment](../wan2.1-t2v-1.3b.yaml) in the default namespace
with two available GPUs and an AIBrix controller that supports SGLang
Diffusion queues. Each Pod runs one monolithic scheduler. KPA reads
`num_requests_waiting` from each Pod, using `sglang:diffusion_num_queue_reqs`
when the standard SGLang queue gauge is absent.

Run from the repository root. The patch enables metrics and labels the
engine on the Pod template. Apply it only once, before submitting jobs.

```bash
sample=samples/sglang-diffusion
kubectl apply -f "$sample/wan2.1-t2v-1.3b.yaml"
kubectl -n default patch deployment wan21-t2v-13b --type=json \
  --patch-file "$sample/autoscaling/patch.yaml"
kubectl -n default rollout status deployment/wan21-t2v-13b --timeout=20m
kubectl -n default apply -f "$sample/autoscaling/kpa.yaml"
kubectl -n default port-forward deployment/wan21-t2v-13b 18000:30000
```

In another Bash terminal, check the gauge and submit a burst to the
forwarded Pod. Watch `kubectl -n default get pods -l model.aibrix.ai/name=wan21-t2v-13b -w`
in a separate terminal.

```bash
base=http://localhost:18000
curl -fsS "$base/metrics" | grep '^sglang:diffusion_num_queue_reqs'
for i in {1..12}; do
  curl -fsS "$base/v1/videos" -F model=wan21-t2v-13b -F size=832x480 \
    -F num_frames=17 -F num_inference_steps=12 \
    -F "prompt=A red sailboat on a lake, scene $i" | jq -er .id
done
kubectl -n default get podautoscaler wan-diffusion -w
```

Check `.status.scalingHistory` for a scale-out from one to two replicas
and a return to one after the queue drains and the cooldown expires.
If the queue drains before KPA observes it, increase the burst size.
The gauge can lag behind submissions while the scheduler is busy.

Queued jobs stay on the original Pod. To verify the second server,
port-forward its Pod on a different local port and [generate a video](../README.md#generate-a-video)
there. Keep polling that same endpoint.

`num_requests_waiting` excludes running jobs. A Pod with an empty queue
reports zero even while generating a video. After the 120-second cooldown,
KPA can scale in before the job finishes. Job state is local to each
process and can be lost on scale-in. Use disposable jobs for this test.

Stop the port-forwards and remove the test resources from the first terminal.

```bash
kubectl -n default delete -f "$sample/autoscaling/kpa.yaml"
kubectl delete -f "$sample/wan2.1-t2v-1.3b.yaml"
```
