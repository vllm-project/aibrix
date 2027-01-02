# Storage-agnostic shared vLLM compile cache and `startup_plan` reuse

This opt-in sample speeds up the engine-initialization half of vLLM scale-out
cold starts by seeding Triton, TorchInductor, FlashInfer, and vLLM
`startup_plan` artifacts **once** onto any `ReadWriteMany` PVC (NFS, AWS EFS,
Lustre, CephFS, or JuiceFS) and reusing them across all scaled-out inference
replicas.

Pair this pattern with [`ModelWarmup`](../modelwarmup/README.md) (which handles
per-node container image preloading and model weight caching) to compress both
weight loading and engine initialization during autoscaling.

## Why a `~1 s` same-path `tmpfs` pre-copy instead of mounting the PVC directly

Two storage-agnostic issues occur when mounting a shared `ReadWriteMany` PVC
directly into vLLM serving Pods:

1. **Direct `readOnly: true` mounts crash vLLM with `EROFS`**: Even when every
   kernel is already compiled, FlashInfer opens `flashinfer_jit.log` for writing
   during startup (`OSError: [Errno 30] Read-only file system`). Mounting the
   shared PVC read-write across many autoscaling replicas risks concurrent write
   contention and exposes shared artifacts to serving Pods.
2. **Changing the cache mount path triggers partial recompilation**: Copying
   seeded caches into a Pod-local directory at a *different* path than the seed
   path causes Triton/vLLM cache misses and tens of seconds of hidden
   recompilation.

To avoid both issues, [deployment.yaml](deployment.yaml) mounts the shared RWX
PVC `readOnly: true` at `/seed-cache`, copies the compact cache (~70 MiB for
`Qwen/Qwen3.5-4B`) via a `~1 s` `initContainer` into a Pod-local
`emptyDir: {medium: Memory}` mounted at the **exact same canonical path**
(`/compile-cache/<cache-key>`) used by [seed-job.yaml](seed-job.yaml), and then
starts `vllm serve` against `/compile-cache/<cache-key>`.

## Prerequisites

1. A Kubernetes cluster with at least one NVIDIA GPU node (single-node L4 24 GB
   verified with `vllm/vllm-openai:v0.35.0`; zero-downtime rolling upgrades
   require at least one spare matching GPU—see [Upgrades and GPU capacity](#upgrades-and-gpu-capacity)).
2. A `ReadWriteMany` PVC named `vllm-compile-cache-pvc` in the `default`
   namespace backed by any RWX storage class or static PV (NFSv4.1, AWS EFS,
   Lustre, CephFS, or JuiceFS CSI). For NFS exports with `root_squash`, ensure
   the exported directory is writable by the seed Job's mapped UID/GID (or
   configure matching `fsGroup` / directory permissions).
3. On heterogeneous GPU clusters, uncomment and set matching `nodeSelector`
   (or `nodeAffinity`) entries in both [seed-job.yaml](seed-job.yaml) and
   [deployment.yaml](deployment.yaml) so seeding and serving run on the same
   GPU SKU and CUDA architecture.

## Run the sample

### 1. Seed the compile cache once

Apply [seed-job.yaml](seed-job.yaml) to atomically claim and populate
`/compile-cache/qwen35-4b-l4-v0.35.0-e9bf8c47` on `vllm-compile-cache-pvc`,
then wait for completion:

```sh
kubectl apply -f samples/vllm-compile-cache/seed-job.yaml
kubectl wait --for=condition=Complete --timeout=900s job/vllm-compile-cache-seed-e9bf8c47
kubectl logs job/vllm-compile-cache-seed-e9bf8c47
```

The Job claims exclusive ownership of `$CACHE_ROOT` with `mkdir "$CACHE_ROOT"`
(without `-p`), starts `vllm serve`, waits for `/health` (`200`), sends one
minimal `/v1/completions` request, gracefully stops `vllm` so compiled
artifacts and `startup_plan` flush cleanly, verifies
`$VLLM_CACHE_ROOT/startup_plan/startup_plan_*.json`, and atomically writes
`.cache-ready`.

### 2. Deploy vLLM serving Pods reusing the seeded cache

```sh
kubectl apply -f samples/vllm-compile-cache/deployment.yaml
kubectl rollout status deployment/qwen35-4b-vllm-cached
```

If you apply `deployment.yaml` before `seed-job.yaml` completes—or against a
directory left behind by an interrupted seed—the `copy-compile-cache`
`initContainer` clears `$DST`, detects that `.cache-ready` is missing, logs a
fallback notice, and exits `0` so the Deployment starts cold cleanly rather
than copying partial files or entering `CrashLoopBackOff`.

### 3. Verify cache reuse

Inspect both the `initContainer` and `vllm-openai` logs:

```sh
pod=$(kubectl get pod -l model.aibrix.ai/name=qwen35-4b -o jsonpath='{.items[0].metadata.name}')
kubectl logs "$pod" -c copy-compile-cache
kubectl logs "$pod" -c vllm-openai | grep -E "startup plan|init engine"
```

Expected signals (measured on a single NVIDIA L4 24 GB node):

- `copy-compile-cache` logs `Copied compile cache from /seed-cache/... in ~0s`
  or `~1s` (roughly `69 MiB` / `1,408` files for `Qwen/Qwen3.5-4B` on L4).
- `vllm-openai` logs `Applying persisted startup plan (...). Memory profiling will be skipped.`
- `init engine (profile, create kv cache, warmup model) took ...` drops from
  ~140–160 s cold to ~11–14 s warm (over 11× faster engine initialization).

## Immutable cache keys and exclusive seeding

Treat every `/compile-cache/<cache-key>` directory as **immutable and
single-writer**. Include a short configuration hash covering every input that
affects compiled kernels or memory profiling:

- Model ID and revision/commit
- GPU SKU and CUDA / driver major version
- Pinned vLLM container image tag or digest
- Serving flags that alter graph shapes or precision (for example,
  `--max-model-len`, `--max-num-seqs`, `--gpu-memory-utilization`,
  `--kv-cache-dtype`, `--language-model-only`, tensor parallelism)

For example, the sample key `qwen35-4b-l4-v0.35.0-e9bf8c47` combines the model,
GPU SKU, vLLM version, and an 8-character SHA-256 hash of the configuration:

```sh
HASH=$(printf '%s\n' \
  'model=Qwen/Qwen3.5-4B' \
  'gpu=NVIDIA-L4' \
  'image=vllm/vllm-openai:v0.35.0' \
  'flags=--max-model-len=4096 --max-num-seqs=64 --gpu-memory-utilization=0.85 --kv-cache-dtype=fp8 --language-model-only' \
  | sha256sum | cut -c1-8)
CACHE_KEY="qwen35-4b-l4-v0.35.0-${HASH}"
echo "$CACHE_KEY"   # qwen35-4b-l4-v0.35.0-e9bf8c47
```

In production, also include `revision=<model-commit>`, `driver=<cuda-or-driver-major>`,
and the pinned image `@sha256:...` digest in the hashed input above whenever you
pin or rotate those values.

When creating a new versioned key (for example, after changing `--max-model-len`
to `8192`, upgrading vLLM, or after an interrupted seed), update these exact
locations in both manifests:

- In [seed-job.yaml](seed-job.yaml):
  - `metadata.name`: `vllm-compile-cache-seed-<new-hash>` (unique Job name so
    the new Job can run while the previous finished Job is still retained under
    `ttlSecondsAfterFinished: 3600`)
  - All five `env` paths: `CACHE_ROOT`, `VLLM_CACHE_ROOT`, `TRITON_CACHE_DIR`,
    `TORCHINDUCTOR_CACHE_DIR`, and `FLASHINFER_WORKSPACE_BASE`
  - Any updated model, image, or `vllm serve` flag
- In [deployment.yaml](deployment.yaml):
  - `SRC` and `DST` in the `copy-compile-cache` `initContainer`
  - All four `env` paths on `vllm-openai`: `VLLM_CACHE_ROOT`,
    `TRITON_CACHE_DIR`, `TORCHINDUCTOR_CACHE_DIR`, and
    `FLASHINFER_WORKSPACE_BASE`
  - Any matching model, image, or `vllm serve` flag

Because `seed-job.yaml` claims `$CACHE_ROOT` atomically with
`mkdir "$CACHE_ROOT"` (without `-p`), two concurrent seed Pods targeting the
same key cannot both write to it, and re-running against a completed or
interrupted directory fails fast. After an interrupted seed, always switch to a
fresh `<cache-key>` (for example, appending `-r2`) and prune the incomplete
directory offline once no Jobs reference it.

## Upgrades and GPU capacity

### Zero-downtime rolling upgrade (requires at least one spare matching GPU)

With `replicas: 1`, `maxUnavailable: 0`, and `maxSurge: 1`, the existing
serving Pod holds its GPU until the replacement Pod becomes Ready. Therefore,
zero-downtime seeding and rollout require **at least one spare GPU of the same
SKU** so the new seed Job and then the surge replacement Pod can schedule while
traffic stays online.

Because `seed-job.yaml` retains finished Jobs for 1 hour
(`ttlSecondsAfterFinished: 3600`) and Kubernetes Job Pod templates are
immutable, either give the new seed a fresh Job name (recommended, as shown
below) or explicitly delete the previous Job first
(`kubectl delete job vllm-compile-cache-seed-e9bf8c47`):

```sh
# Seed the new versioned key with a fresh Job name, then roll out the Deployment.
# If the upgrade also changes the model, image, or vllm serve flags, update those
# fields in both manifests first before substituting the key and Job name below.
OLD_KEY="qwen35-4b-l4-v0.35.0-e9bf8c47"
NEW_KEY="qwen35-4b-l4-v0.35.0-new12345"
NEW_HASH="new12345"

# Chain with && so the Deployment is updated only after the seed Job succeeds.
sed -e "s/vllm-compile-cache-seed-e9bf8c47/vllm-compile-cache-seed-${NEW_HASH}/g" \
    -e "s/${OLD_KEY}/${NEW_KEY}/g" \
    samples/vllm-compile-cache/seed-job.yaml | kubectl apply -f - && \
kubectl wait --for=condition=Complete --timeout=900s "job/vllm-compile-cache-seed-${NEW_HASH}" && \
sed "s/${OLD_KEY}/${NEW_KEY}/g" \
    samples/vllm-compile-cache/deployment.yaml | kubectl apply -f - && \
kubectl rollout status deployment/qwen35-4b-vllm-cached
```

If seeding fails or times out, the `&&` chain stops before updating the
Deployment, so existing replicas keep serving `$OLD_KEY` with zero downtime.
Inspect `kubectl logs "job/vllm-compile-cache-seed-${NEW_HASH}"`, delete the
failed Job (`kubectl delete job "vllm-compile-cache-seed-${NEW_HASH}" --ignore-not-found`),
and retry with a fresh `<cache-key>` and Job name. To roll back after a
rollout, re-apply `deployment.yaml` pointing back to `$OLD_KEY`, and prune
unused `<cache-key>` directories offline.

### Single-GPU cluster upgrade (with brief downtime)

On a single-GPU cluster (such as a one-L4 test node), there is no spare GPU for
a concurrent seed Job or `maxSurge: 1` replacement Pod. Scale the Deployment to
`0` before seeding the new key (update any changed model, image, or `vllm serve`
flags in both manifests first):

```sh
OLD_KEY="qwen35-4b-l4-v0.35.0-e9bf8c47"
NEW_KEY="qwen35-4b-l4-v0.35.0-new12345"
NEW_HASH="new12345"

# Chain with && so the Deployment is updated only after the seed Job succeeds.
kubectl scale deployment/qwen35-4b-vllm-cached --replicas=0 && \
kubectl wait --for=delete pod -l model.aibrix.ai/name=qwen35-4b --timeout=120s && \
sed -e "s/vllm-compile-cache-seed-e9bf8c47/vllm-compile-cache-seed-${NEW_HASH}/g" \
    -e "s/${OLD_KEY}/${NEW_KEY}/g" \
    samples/vllm-compile-cache/seed-job.yaml | kubectl apply -f - && \
kubectl wait --for=condition=Complete --timeout=900s "job/vllm-compile-cache-seed-${NEW_HASH}" && \
sed "s/${OLD_KEY}/${NEW_KEY}/g" \
    samples/vllm-compile-cache/deployment.yaml | kubectl apply -f - && \
kubectl rollout status deployment/qwen35-4b-vllm-cached
```

If seeding fails or times out after the Deployment was scaled down, the `&&`
chain prevents applying the new manifest so the Deployment still points at
`$OLD_KEY`. Delete the failed or timed-out Job first to release the single GPU,
then scale the previous Deployment back up:

```sh
kubectl logs "job/vllm-compile-cache-seed-${NEW_HASH}"
kubectl delete job "vllm-compile-cache-seed-${NEW_HASH}" --ignore-not-found
kubectl scale deployment/qwen35-4b-vllm-cached --replicas=1
kubectl rollout status deployment/qwen35-4b-vllm-cached
```

Once the root cause is resolved, retry the upgrade with a fresh `<cache-key>`
and Job name so the new seed does not collide with the incomplete directory.

## Operational notes

- **`VLLM_ENABLE_STARTUP_PLAN` behavior**: Available in vLLM `v0.35.0+` (opt-in
  toggle). If the startup fingerprint differs or a replica's available GPU
  memory is below the recorded free-memory baseline, vLLM falls back to
  `profile_run` while still reusing the Triton/Inductor/FlashInfer kernel
  caches; higher available GPU memory still permits reuse when the fingerprint
  matches. You can set `VLLM_ENABLE_STARTUP_PLAN="0"` to reuse only the JIT
  compile caches without startup plans.
- **Pairing with pre-warmed model weights**: Replace `Qwen/Qwen3.5-4B` in both
  manifests with a read-only model path prepared by
  [`ModelWarmup`](../modelwarmup/README.md) (for example, `/models/Qwen3.5-4B`
  on a warmed `hostPath` or JuiceFS PVC) so weight loading and engine
  initialization are accelerated together.
- **Memory sizing for `emptyDir`**: Keep `copy-compile-cache`'s
  `resources.limits.memory` greater than or equal to `compile-cache-local`'s
  `emptyDir.sizeLimit` (both `1Gi` in this sample) because Kubernetes accounts
  `emptyDir: {medium: Memory}` usage against the container's memory cgroup. For
  larger models with bigger compile caches or memory-constrained nodes, raise
  both values or switch `compile-cache-local` to a disk-backed `emptyDir: {}`.
- **Readiness probes**: See
  [Production Model Deployments](https://aibrix.readthedocs.io/latest/production/model-deployment.html)
  for `/health_generate` readiness probe guidance on vLLM `v0.35.0+`.

## Security notes

- Both manifests set `automountServiceAccountToken: false`, run non-privileged
  containers, and require no `hostPath` volumes for the compile cache.
- Restrict permission to create write-capable seed Jobs against
  `vllm-compile-cache-pvc` to trusted operators via RBAC. Serving Pods only
  mount `vllm-compile-cache-pvc` with `readOnly: true` inside the short-lived
  `initContainer`; the `vllm-openai` container never mounts the shared PVC.
- The `initContainer` clears `$DST` before copying and uses `cp -r` (instead of
  `cp -a`) so container restarts remain idempotent and copying from
  `root_squash` NFS exports or non-root Pod security contexts does not fail on
  ownership preservation (`chown`).
