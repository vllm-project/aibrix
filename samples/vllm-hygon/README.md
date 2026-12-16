# Deploying AIBrix with vLLM on Hygon HCU (HAMi)

This sample serves Qwen3-8B with the Hygon HCU build of vLLM on HCUs managed by
[HAMi](https://github.com/Project-HAMi/HAMi), routes requests through the AIBrix
gateway, and compares `prefix-cache` routing with direct Kubernetes Service
access and two other gateway strategies on a shared-prefix workload.

## Tested versions

| Component | Version |
| :--- | :--- |
| AIBrix | v0.8.0 |
| Kubernetes | v1.32.8, containerd 1.7.13 |
| HAMi | v2.11.0, with `hcu-device-plugin` v3.0.2 |
| Accelerator | Hygon BW1000, 64 GB, driver 6.3.30-V1.4.1a; 8 HCUs on one node |
| vLLM | Hygon HCU build of vLLM 0.28.1 (DTK 26.10, Python 3.12) |
| Model | Qwen3-8B, BF16 |

## Prerequisites

1. Install AIBrix. See the
   [installation guide](https://aibrix.readthedocs.io/latest/getting_started/installation/installation.html).
   The results below were collected with the v0.8.0 release manifests.
2. Install HAMi with the Hygon [HCU device plugin](https://github.com/HYGON-AI/k8s-hcu-device-plugin). The nodes must expose
   `hygon.com/hcunum`, `hygon.com/hcucores`, and `hygon.com/hcumem`. In this
   sample a whole HCU is `hcunum: 1`, `hcucores: 100`, and `hcumem: 65520`
   (MiB).
3. Make sure the nodes can pull the Hygon HCU build of vLLM 0.28.1 that both
   manifests use:
   `harbor.sourcefind.cn:5443/hcu/admin/base/vllm:0.28.1-ubuntu22.04-dtk2610-py3.12`.
   If the nodes cannot reach this registry, push the image to a registry they
   can reach and change `image` in `model.yaml` and `bench-client.yaml`.
4. Put the [Qwen3-8B](https://huggingface.co/Qwen/Qwen3-8B) weights in a
   directory on every node that may run the model or the benchmark client. The
   manifests mount it with `hostPath`.

## Files

| File | Purpose |
| :--- | :--- |
| `model.yaml` | Deployment with two vLLM replicas, each holding one whole HCU, and their Service |
| `bench-client.yaml` | Pod that runs `vllm bench serve` |
| `benchmark/bench.sh` | Runs one benchmark round and records per-replica prefix-cache metrics |
| `benchmark/run-compare.sh` | Switches the gateway routing strategy and runs all comparison rounds |
| `benchmark/report.py` | Summarizes latency, hit rate, and goodput per round |

## Deploy the model

Fill in the model directory and apply the manifest:

```bash
export MODEL_DIR=<directory that contains Qwen3-8B>

kubectl create namespace aibrix-bench
sed "s#<MODEL_DIR>#${MODEL_DIR}#" model.yaml | kubectl apply -f -
kubectl -n aibrix-bench get pod -l model.aibrix.ai/name=qwen3-8b -w
```

Each replica took about 6.5 minutes to become ready: about 2.3 minutes to load
the weights and about 1.7 minutes to initialize the engine. Read the KV-cache
capacity of a replica from its log; you need it to size the workload:

```bash
kubectl -n aibrix-bench logs deploy/qwen3-8b | grep "GPU KV cache size"
# GPU KV cache size: 597,632 tokens
```

`--kv-cache-dtype fp8_e5m2` stores the KV cache in FP8, which doubles the
capacity compared with BF16.

`model.yaml` sets `VLLM_SERVER_DEV_MODE=1` so that the benchmark can clear the
prefix cache through `POST /reset_prefix_cache`. Remove it when you serve the
model for anything other than benchmarking.

## Invoke the model through the gateway

```bash
GW_SVC=$(kubectl get svc -n envoy-gateway-system \
  -l gateway.envoyproxy.io/owning-gateway-name=aibrix-eg \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n envoy-gateway-system port-forward svc/${GW_SVC} 8888:80 &

curl -i http://localhost:8888/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "routing-strategy: prefix-cache" \
  -d '{
    "model": "qwen3-8b",
    "messages": [{"role": "user", "content": "Say this is a test /no_think"}],
    "max_tokens": 32
  }'
```

The `target-pod` response header shows which replica served the request.

## Benchmark prefix-cache routing

### Comparison

| Round | Request path |
| :--- | :--- |
| `direct` | Client → Kubernetes Service `qwen3-8b:8000` |
| `random` | Client → Envoy → AIBrix gateway, `random` |
| `least-request` | Client → Envoy → AIBrix gateway, `least-request` |
| `prefix-cache` | Client → Envoy → AIBrix gateway, `prefix-cache` |

Every round uses the same workload and seed, and clears the prefix cache on
every replica first. `run-compare.sh` selects a strategy with the gateway's
`ROUTING_ALGORITHM` environment variable and verifies it with a probe request
before the rounds of that strategy.

### Size the workload

The workload uses the `prefix_repetition` dataset of `vllm bench serve`:
`NUM_PREFIXES` distinct prefixes of `PREFIX_LEN` tokens, each reused by
`PROMPTS_PER_PREFIX` requests, with a 200-token suffix and 128 output tokens.

The total prefix length must exceed the KV-cache capacity of one replica. If a
single replica can hold every prefix, random distribution eventually caches all
of them on every replica, and the comparison shows nothing. Size it as follows:

1. Read the KV-cache capacity `KV` of one replica from its log.
2. Choose `NUM_PREFIXES × PREFIX_LEN ≈ 1.4 × KV`, which must stay between `KV`
   and `replicas × KV`.
3. Keep `PREFIX_LEN + 200 + 128` below `--max-model-len` (40,960 by default for
   Qwen3-8B).
4. Prefer long prefixes. Prefill is the bottleneck on this hardware: with
   12,000-token prefixes, 700 requests finish in about 6 minutes, while
   2,000-token prefixes would need 280 prefixes and 2,800 requests.

The scripts default to the tested workload: 70 prefixes of 12,000 tokens
(840,000 tokens, about 1.41 × 597,632) and 10 requests per prefix, 700
requests in total. The highest achievable hit rate is
`12000 / 12200 × 9 / 10 ≈ 88.5%`, because the first request for each prefix
cannot hit.

### Deploy the benchmark client

```bash
sed "s#<MODEL_DIR>#${MODEL_DIR}#" bench-client.yaml | kubectl apply -f -
kubectl -n aibrix-bench wait --for=condition=ready pod/bench-client --timeout=10m

# Must print "True 1".
kubectl exec -n aibrix-bench bench-client -- python3 -c \
  "import torch; print(torch.cuda.is_available(), torch.cuda.device_count())"
```

The client holds a whole HCU even though it sends requests from the CPU. This
vLLM build initializes the device when it is imported, and with a sliced HCU
(for example `hcucores: 10`) `vllm bench serve` fails with
`RuntimeError: No CUDA GPUs are available`.

### Run

The scripts call `kubectl` from your workstation and run the benchmark inside
`bench-client`. Results are written to `benchmark/results/`.

```bash
cd benchmark

# Smoke test, about 1 minute.
NUM_PREFIXES=4 PROMPTS_PER_PREFIX=4 PREFIX_LEN=2000 ./bench.sh smoke direct 4
rm -f results/smoke.*

# Verify that the gateway switches to each strategy, about 4 minutes.
./run-compare.sh check
# strategy=random probe=[random qwen3-8b-...]
# strategy=least-request probe=[least-request qwen3-8b-...]
# strategy=prefix-cache probe=[prefix-cache qwen3-8b-...]
# CHECK_OK
```

Choose a request rate that queues without collapsing. Sweep the direct path
first:

```bash
for r in 1 2 3 4; do ./bench.sh sweep-direct-r$r direct $r; done
python3 report.py
```

On the tested setup, rate 1 showed no queueing, rate 2 queued without
collapsing, and rates 3 and 4 were overloaded; direct throughput topped out at
about 2.3 requests/s. Under overload every strategy is limited by queueing
rather than routing. The comparison used rate 2:

```bash
REPEATS=1 ./run-compare.sh 2     # 4 rounds, about 30 minutes

# The first round after the strategy check runs slower than later rounds.
# Record a second direct round and use it as the baseline.
./bench.sh sp-direct-r2-2 direct 2

grep -h "^Failed requests" results/sp-*.log
python3 report.py
```

`results/<round>.cache.txt` lists the requests and the prefix-cache token hit
rate of each replica.

## Results

Rate 2 requests/s, 700 requests per round, one round per request path, plus a
repeat of the direct path. The comparison below uses the repeat
(`sp-direct-r2-2`): the first direct round runs right after the strategy check
and is slower. All 3,500 requests succeeded.

| Request path | Prefix-cache hit rate | TTFT mean / P50 / P99 (ms) | TPOT mean / P50 / P99 (ms) | E2E P50 / P99 (s) | Output tok/s |
| :--- | ---: | ---: | ---: | ---: | ---: |
| Direct Kubernetes Service, round 1 | 57.3% | 1,948 / 1,381 / 8,484 | 124.4 / 52.3 / 456.6 | 8.1 / 63.0 | 253.3 |
| Direct Kubernetes Service, repeat | 57.7% | 1,167 / 1,011 / 3,913 | 54.6 / 40.0 / 177.3 | 6.3 / 24.0 | 253.3 |
| AIBrix `random` | 58.5% | 1,032 / 940 / 3,623 | 61.4 / 42.6 / 217.8 | 6.2 / 29.6 | 253.2 |
| AIBrix `least-request` | 57.7% | 1,044 / 921 / 4,429 | 52.0 / 37.5 / 192.7 | 5.5 / 26.2 | 254.1 |
| AIBrix `prefix-cache` | 88.2% | 442 / 252 / 2,436 | 27.1 / 23.9 / 63.5 | 3.3 / 11.8 | 253.9 |

Goodput, in successful requests per second that meet both targets:

| Request path | TTFT ≤ 1 s, TPOT ≤ 100 ms | TTFT ≤ 2 s, TPOT ≤ 150 ms | TTFT ≤ 3 s, TPOT ≤ 200 ms |
| :--- | ---: | ---: | ---: |
| Direct Kubernetes Service, round 1 | 0.741 | 1.233 | 1.391 |
| Direct Kubernetes Service, repeat | 0.902 | 1.625 | 1.899 |
| AIBrix `random` | 0.986 | 1.685 | 1.888 |
| AIBrix `least-request` | 1.120 | 1.716 | 1.889 |
| AIBrix `prefix-cache` | 1.788 | 1.918 | 1.978 |

Requests and hit rate per replica:

| Request path | Replica A | Replica B |
| :--- | ---: | ---: |
| Direct Kubernetes Service, round 1 | 357 / 59.4% | 343 / 55.1% |
| Direct Kubernetes Service, repeat | 323 / 55.1% | 377 / 59.9% |
| AIBrix `random` | 341 / 58.7% | 359 / 58.3% |
| AIBrix `least-request` | 362 / 59.7% | 338 / 55.6% |
| AIBrix `prefix-cache` | 330 / 88.2% | 370 / 88.2% |

- Compared with the direct repeat, `prefix-cache` raised the hit rate by
  30.5 percentage points, close to the 88.5% ceiling, and reduced mean TTFT by
  62%, P50 TTFT by 75%, mean TPOT by 50%, and P99 end-to-end latency by 51%.
  Goodput at TTFT ≤ 1 s and TPOT ≤ 100 ms went from 0.902 to 1.788 requests/s.
  It kept the replicas balanced (330 and 370 requests).
- Output throughput did not change, because the request rate is fixed. The
  benefit shows up as latency and goodput.
- `random` changed mean TTFT by −12% and mean TPOT by +13% against the direct
  repeat, so it does not gain from the shared prefixes. The gain therefore
  comes from the routing algorithm rather than from the path through Envoy.
  Gateway overhead was not measured separately.
- `least-request` changed mean TTFT by −10% and mean TPOT by −5% against the
  direct repeat, far less than `prefix-cache`. With one round per path this
  difference may be noise.
- P99 TTFT improved less than P50 TTFT (38% compared with 75%). The tail is set
  by the first, necessarily cold request for each prefix and by queueing;
  prefix-aware routing removes only the extra cold prefills caused by the same
  prefix landing on different replicas.
- The first direct round is the first round run after the strategy-switch
  check, and it came out much worse than every other direct measurement (mean
  TTFT 1,948 ms against 1,163–1,167 ms). The repeat agrees with the first
  measurement from an earlier run of the same setup, so the round 1 numbers are
  reported for completeness but are not used for the comparison above.
- `prefix-cache` reproduced across runs: mean TTFT 442–448 ms, mean TPOT
  27.0–27.1 ms, and an 88.2% hit rate in every round.

## Clean up

`run-compare.sh` leaves `ROUTING_ALGORITHM` set on `aibrix-gateway-plugins`.
Remove it to restore the default:

```bash
kubectl -n aibrix-system set env deploy/aibrix-gateway-plugins ROUTING_ALGORITHM-
kubectl delete namespace aibrix-bench
```
