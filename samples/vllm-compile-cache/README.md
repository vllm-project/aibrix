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

1. A Kubernetes cluster with at least one NVIDIA GPU node (tested with NVIDIA
   L4 24 GB and `vllm/vllm-openai:v0.35.0`).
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

Apply [seed-job.yaml](seed-job.yaml) to populate `/compile-cache/qwen35-4b-v0.35.0`
on `vllm-compile-cache-pvc` and wait for completion:

```sh
kubectl apply -f samples/vllm-compile-cache/seed-job.yaml
kubectl wait --for=condition=Complete --timeout=900s job/vllm-compile-cache-seed
kubectl logs job/vllm-compile-cache-seed
```

The Job starts `vllm serve`, waits for `/health` (`200`), sends one minimal
`/v1/completions` request, gracefully stops `vllm` so compiled artifacts and
`startup_plan` flush cleanly, verifies
`$VLLM_CACHE_ROOT/startup_plan/startup_plan_*.json`, and atomically writes
`.cache-ready`.

### 2. Deploy vLLM serving Pods reusing the seeded cache

```sh
kubectl apply -f samples/vllm-compile-cache/deployment.yaml
kubectl rollout status deployment/qwen35-4b-vllm-cached
```

If you apply `deployment.yaml` before `seed-job.yaml` completes, the
`copy-compile-cache` `initContainer` detects that `.cache-ready` is missing,
logs a fallback notice, and exits `0` so the Deployment starts cold cleanly
rather than entering `CrashLoopBackOff`.

### 3. Verify cache reuse

Inspect both the `initContainer` and `vllm-openai` logs:

```sh
pod=$(kubectl get pod -l model.aibrix.ai/name=qwen35-4b -o jsonpath='{.items[0].metadata.name}')
kubectl logs "$pod" -c copy-compile-cache
kubectl logs "$pod" -c vllm-openai | grep -E "startup plan|init engine"
```

Expected signals:

- `copy-compile-cache` logs `Copied compile cache from /seed-cache/... in ~1s`
  (roughly `69 MiB` / `1,408` files for `Qwen/Qwen3.5-4B` on L4).
- `vllm-openai` logs `Applying persisted startup plan (...). Memory profiling will be skipped.`
- `init engine (profile, create kv cache, warmup model) took ...` drops from
  ~140–160 s cold to ~11–14 s warm (over 11× faster engine initialization).

## Immutable cache keys and zero-downtime upgrades

Treat every `/compile-cache/<cache-key>` directory as **immutable**. Include all
inputs that affect compiled kernels or memory profiling in `<cache-key>`:

- Model name / revision
- GPU SKU and CUDA / driver major version
- Pinned vLLM container image tag or digest
- Serving flags that alter graph shapes or precision (for example,
  `--max-model-len`, `--max-num-seqs`, `--kv-cache-dtype`, tensor parallelism)

`seed-job.yaml` refuses to overwrite a directory that already contains
`.cache-ready` so a re-seed never races with live autoscaling Pods copying from
the same path. To upgrade any input:

1. Run a new `seed-job.yaml` targeting a new `<cache-key>` directory.
2. Update the `<cache-key>` paths in `deployment.yaml` and roll out with
   `RollingUpdate` (`maxUnavailable: 0`).
3. Roll back immediately by pointing `deployment.yaml` back to the previous
   `<cache-key>` if needed, and prune unused `<cache-key>` directories offline.

## Operational notes

- **`VLLM_ENABLE_STARTUP_PLAN` behavior**: Available in vLLM `v0.35.0+` (opt-in
  toggle). If a replica's available GPU memory baseline or startup fingerprint
  differs from the recorded plan, vLLM falls back to `profile_run` while still
  reusing the Triton/Inductor/FlashInfer kernel caches. You can set
  `VLLM_ENABLE_STARTUP_PLAN="0"` to reuse only the JIT compile caches without
  startup plans.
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
  [Production Model Deployments](../../docs/source/production/model-deployment.rst)
  for `/health_generate` readiness probe guidance on vLLM `v0.35.0+`.

## Security notes

- Both manifests set `automountServiceAccountToken: false`, run non-privileged
  containers, and require no `hostPath` volumes for the compile cache.
- Restrict permission to create write-capable seed Jobs against
  `vllm-compile-cache-pvc` to trusted operators via RBAC. Serving Pods only
  mount `vllm-compile-cache-pvc` with `readOnly: true` inside the short-lived
  `initContainer`; the `vllm-openai` container never mounts the shared PVC.
- The `initContainer` uses `cp -r` (instead of `cp -a`) so copying from
  `root_squash` NFS exports or non-root Pod security contexts does not fail on
  ownership preservation (`chown`).
