# PD Disaggregation Router

`pd/router/router.go` implements the **prefill-decode (PD) disaggregated routing algorithm** (`RouterPD = "pd"`). **This file (`pd_readme.md`) is the canonical documentation** for PD: request flow, scoring, engine behavior, metrics, and environment variables. PD-only settings are under **Environment Variables**; variables shared with the prefix-cache router (tokenizer, stddev factor, and related `AIBRIX_PREFIX_CACHE_*` knobs) are listed in **Inherited from Prefix Cache Router** in the same section.

In PD disaggregation, inference is split across two specialized pod roles:

- **Prefill pod** — processes the prompt (context), builds the KV-cache, then transfers it.
- **Decode pod** — generates tokens using the KV-cache transferred from the prefill pod.

The router is responsible for selecting one prefill pod and one decode pod per request, executing the prefill HTTP request synchronously (vLLM/TRT-LLM context-first) or asynchronously (SGLang/TRT-LLM generation-first), and routing the decode request through Envoy to the selected decode pod.

---

## High-Level Request Flow

```
Client Request
     │
     ▼
Route(ctx, readyPodList)
     │
     ├─► ValidateAndGetLLMEngine()
     │        Ensure all pods use the same engine (vllm / sglang / trtllm)
     │
     ├─► filterPrefillDecodePods()
     │        ┌─────────────────────────────────────────────────────┐
     │        │  collectAndBucketPods()                             │
     │        │    Phase 1: group by roleset (prefill / decode)     │
     │        │    Phase 2: apply prompt-length bucketing filter    │
     │        └─────────────────────────────────────────────────────┘
     │        │
     │        ├─► [Prompt-length bucketing ON]
     │        │       → combined pod path  (see Combined Pod section)
     │        │
     │        ├─► loadImbalanceSelectPrefillPod()   (fast path)
     │        ├─► loadImbalanceSelectDecodePod()    (fast path)
     │        ├─► scorePrefillPods()
     │        ├─► scoreDecodePods()
     │        └─► selectFinalPDPair()  →  (prefillPod, decodePod)
     │
     ├─► AddPendingDecode() + defer RemovePendingDecode()  (all paths)
     │
     ├─► [prefillPod != nil]
     │        AddPrefillRequest()
     │        doPrefillRequest(ctx, prefillPod, handler)
     │              ├─ SGLang   → async goroutine (bootstrap handshake; Route does not wait for completion)
     │              ├─ vLLM     → sync, extract kv_transfer_params from response
     │              └─ TRT-LLM  → context_first: sync, merge response params
     │                            generation_first: prepare both bodies, async prefill
     │
     └─► ctx.SetTargetPod(decodePod)
         return decodePod address
```

---

## Pod Classification

Pods are grouped using Kubernetes labels:

| Label | Values | Purpose |
|-------|--------|---------|
| `roleset-name` | any string | Groups prefill+decode pairs into a "roleset" |
| `role-name` | `prefill` / `decode` / `encode` / other | Pod's role in PD disaggregation. `encode` pods are optional and only take the encode stage (see [vLLM encode stage (EPD)](#vllm-encode-stage-epd)) |
| `stormservice.orchestration.aibrix.ai/pod-group-index` | `"0"` or absent | Only pods with index `"0"` (or no label) host the HTTP server (multi-node TP) |
| `stormservice.orchestration.aibrix.ai/role-replica-index` | any string | Distinct replica index within a role; used by `roleReplicaCardinality` to count unique replicas across multi-node TP groups. When absent, each routable pod counts as its own replica. |
| `model.aibrix.ai/engine` | `vllm` / `sglang` / `trtllm` | LLM engine type |

Only rolesets with **both** at least one prefill replica and one decode replica are eligible. Incomplete rolesets are excluded. See [Roleset Eligibility Utilities](#roleset-eligibility-utilities) for diagnostic functions.

---

## Roleset Eligibility Utilities

`pd/router/roleset.go` provides helper functions used by both the router and the gateway's pod-readiness logic.

### Replica cardinality

A roleset's replica count is the number of **distinct** values of `stormservice.orchestration.aibrix.ai/role-replica-index`. When that label is absent on all pods of a role, each routable pod counts as its own replica. This correctly handles multi-node tensor-parallel groups where multiple pods share one logical replica slot.

```
roleReplicaCardinality(pods):
  if any pod has role-replica-index label:
    count distinct index values
  else:
    count routable pods
```

### Eligibility checks

A roleset is **eligible** when it has ≥1 prefill replica **and** ≥1 decode replica.

| Function | Use |
|----------|-----|
| `HasEligibleRoleset(readyPods)` | Gateway check: at least one roleset is fully ready for PD routing |
| `eligiblePDRolesets(readyPods)` | Internal: returns only complete rolesets for scoring |
| `DescribePDRolesetEligibility(readyPods)` | Diagnostics: per-roleset replica counts and eligibility flag |

`ValidateAndGetLLMEngine` (called from the gateway before `Route`) checks that all ready pods for the model share the same `model.aibrix.ai/engine` label.

---

## Pod Selection Flow

```
collectAndBucketPods()
        │
        ▼
┌───────────────────────────────┐
│  prefillPods / decodePods     │
│  (grouped by eligible         │
│   rolesets only)              │
└───────────────────────────────┘
        │
        ▼
loadImbalanceSelectPrefillPod()
  ┌─────────────────────────────────────────────────────────┐
  │  max(outstanding_prefill_reqs) - min > MIN_SPREAD?      │
  │  → YES: narrow to single least-loaded prefill pod       │
  │         align decodePods to selected pod's roleset      │
  │         (continues to decode fast path below)           │
  │  → NO:  continue with all prefill pods                  │
  └─────────────────────────────────────────────────────────┘
        │
        │  NOTE: the two fast paths are independent. Both can fire on the
        │  same request if both sides are imbalanced: prefill narrows first,
        │  then decode narrows within the already-aligned decode set.
        │
        ▼
loadImbalanceSelectDecodePod()  (3 ordered checks, metrics-bearing pods only)
  ┌──────────────────────────────────────────────────────────────────┐
  │  Effective request count = RealtimeNumRequestsRunning            │
  │                          + PendingDecodeTracker count            │
  │  Pending counts bridge the gap between pod selection and the     │
  │  first metric update, preventing thundering-herd on a newly      │
  │  selected pod whose running count has not yet ticked up.         │
  │                                                                  │
  │  Check 1 – Request count spread                                  │
  │    Only pods with RealtimeNumRequestsRunning metric participate  │
  │    (pods without the metric are excluded from spread; their      │
  │     pending count is still stored for scoring — prevents         │
  │     thundering-herd on freshly restarted pods)                   │
  │    max(observed running+pending) - min >= DECODE_LOAD_SPREAD?    │
  │    → YES: return least-loaded observed pod;                      │
  │           align prefillPods to selected pod's roleset            │
  │                                                                  │
  │  Check 2 – Throughput spread                                     │
  │    Only pods with AvgGenerationThroughputToksPerS participate    │
  │    max(observed throughput) - min > THROUGHPUT_SPREAD?           │
  │    → YES: return lowest-throughput observed pod                  │
  │                                                                  │
  │  Check 3 – Drain rate score (soft path)                          │
  │    all pods have drain_rate > 0?                                 │
  │    score = effective_running_reqs / drain_rate                   │
  │    max_score / min_score > DECODE_SCORE_RATIO?                   │
  │    → YES: return pod with lowest drain-rate score                │
  └──────────────────────────────────────────────────────────────────┘
        │
        ▼
scorePrefillPods()              (per roleset, best pod wins)
  ┌──────────────────────────────────────────────────────────────────┐
  │  Skip pods with req_count > mean + N * stddev                    │
  │  (N = AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR)            │
  │  Skip pods with req_count > max(c, 1) * (mean + 1)               │
  │  (c = AIBRIX_PREFILL_LOAD_CAP_FACTOR)                            │
  │  When all pods in a roleset are filtered, that roleset has no    │
  │  entry in the output map and selectFinalPDPair cannot select it. │
  │                                                                  │
  │  Policy: prefix_cache (default)                                  │
  │    score = (100 - match_pct) * 0.1  +  req_cnt / max_req_cnt    │
  │                                                                  │
  │  Policy: least_request                                           │
  │    score = req_cnt                                               │
  └──────────────────────────────────────────────────────────────────┘
        │
        ▼
scoreDecodePods()  →  pd.DecodeScoreRun (per roleset best pod + MaxScore + policy metadata)
  ┌──────────────────────────────────────────────────────────────────┐
  │  Cold-start (if some pods have metrics but this pod does not):   │
  │    score = 1.0 + pending_decode_count                            │
  │    (neutral idle-warm score; pod competes but is not favored)    │
  │                                                                  │
  │  Policy: load_balance (default)                                  │
  │    norm_reqs     = running_reqs / max_running_reqs               │
  │    norm_thru     = 1 - throughput / max_throughput               │
  │    norm_free_gpu = free_gpu_pct / max_free_gpu_pct               │
  │    score = (w_run*norm_reqs + w_thru*norm_thru) / norm_free_gpu   │
  │    (w_run, w_thru from AIBRIX_DECODE_LB_WEIGHT_*, default 1)      │
  │    NaN scores: skip; non-NaN Inf possible if norm_free_gpu = 0   │
  │                                                                  │
  │  Policy: least_request                                           │
  │    score = running_reqs (with pending)                           │
  │                                                                  │
  │  If primary policy yields NaN, one load_balance retry per pod    │
  │                     lower is better                              │
  └──────────────────────────────────────────────────────────────────┘
        │
        ▼
selectFinalPDPair()
  ┌──────────────────────────────────────────────────────────────────┐
  │  For each roleset with both prefill and decode scores:           │
  │    final = norm_prefill_score + norm_decode_score                │
  │  Pick roleset with minimum final score                           │
  │  → selectedPrefillPod, selectedDecodePod                         │
  │                                                                  │
  │  Errors:                                                         │
  │  • prefillScores nil          → Prepare failed in scorer         │
  │  • prefillScores empty        → all prefill pods filtered by     │
  │                                 stddev or cap (no candidate)     │
  │  • no roleset intersection    → load-imbalance alignment left    │
  │                                 prefill/decode on different sets │
  └──────────────────────────────────────────────────────────────────┘
```

---

## Prefill Score Policies

Controlled by `AIBRIX_PREFILL_SCORE_POLICY`, or overridden per request via the model **`routingConfig`** in `model.aibrix.ai/config` (see [Config profile overrides](#config-profile-overrides-for-pd-score-policies)).

### `prefix_cache` (default)

Uses the shared `PrefixHashTable` to find how much of the request's token prefixes are already cached on each prefill pod.

```
tokens = tokenize(request.message)
matchedPods, hashes = prefixCacheIndexer.MatchPrefixScored(tokens, model, routeutil.RequestCacheSalt(routingCtx), readyPodsMap, nil)

score = (100 - match_percent) * 0.1  +  req_count / max_req_count
```

- Lower score = better (more cache hits, fewer outstanding requests).
- Lookups and asynchronous `prefixUpdateCh` indexer updates are scoped by top-level `cache_salt` (matching the `prefix-cache` router over the shared `PrefixHashTable`).
- Tokenizer is selected by `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE` (same as the prefix-cache router): `tiktoken` or `character` (default).

### `least_request`

No prefix cache consultation. Score equals the raw running request count on the pod.

```
score = req_count
```

---

## Decode Score Policies

Implementation lives in `algorithms/pd/decode_scorer.go` (`package pd`). Policies are selected by **`pd.ResolveDecodePolicy`** from `AIBRIX_DECODE_SCORE_POLICY`. Extra names can be registered at init time with **`pd.RegisterDecodePolicy`**. Per-pass results use **`pd.DecodeScoreRun`** (map of roleset → best pod/score, `MaxScore` for normalization, optional `Err`, `FallbackUsed`, `Policy`).

Metrics are passed per pod via **`pd.DecodePodInput`** (running/throughput/free GPU and batch maxima). The router guarantees positive maxima from `loadImbalanceSelectDecodePod` as today.

Controlled by `AIBRIX_DECODE_SCORE_POLICY`, or overridden per request via **`routingConfig`** in the model config profile (see [Config profile overrides](#config-profile-overrides-for-pd-score-policies)).

Metrics are pulled from the cache per pod (same maps as `loadImbalanceSelectDecodePod`):
- `RealtimeNumRequestsRunning` + `PendingDecodeTracker` count
- `AvgGenerationThroughputToksPerS` (per model)
- `KVCacheUsagePerc` (free = 100 − usage%)

**Cold-start gate**: if at least one pod has `RealtimeNumRequestsRunning`, pods that lack it are given a neutral **cold-start score** (`1.0 + pending_decode_count`) rather than full policy scoring. When *no* pod has that metric yet, all pods are scored normally.

### `load_balance` (default)

Formerly named `load_balancing`, which is still accepted. It is not the formula of the `load-balance` routing strategy.

Balances normalized queue depth, inverse throughput, and free GPU headroom:

```
norm_running_reqs  = running_reqs_with_pending / max_running_reqs
norm_throughput    = 1 - avg_gen_throughput_tok_s / max_throughput
norm_free_gpu      = free_gpu_percent / max_free_gpu_percent

decode_score = (w_run * norm_running_reqs + w_thru * norm_throughput) / norm_free_gpu
```

`w_run` and `w_thru` default to `1` (historical equal weighting). Lower score is better (fewer outstanding requests, higher throughput, more free GPU).

### `least_request`

No throughput or GPU terms. Score equals raw running decode request count (including pending decode), same units as `RealtimeNumRequestsRunning` + pending.

```
decode_score = running_reqs_with_pending
```

### `token_load`

Scores from the gateway's decode ledger in `pd.TokenLoadTracker` rather than from request counts or scraped KV usage. Each request is charged its `prompt_tokens` to the selected decode pod, under the model's selection lock (`selectStripes`) together with the other selection bookkeeping, and released on request completion or prefill failure (`releaseTokenLoad`, or the prefill executor for a terminal async failure). The whole prompt is charged because the decode pod receives all of its KV; there is no fixed per-request cost (`AIBRIX_TOKEN_LOAD_REQUEST_COST` is prefill-only).

```
decode_score = decode_tokens + generated_tokens
generated_tokens = rate × Σ over outstanding charges (now − routed_at)
rate = AvgGenerationThroughputToksPerS / running requests   (mean of the other pods if unknown)
```

Before a prefill response arrives, `prompt_tokens` is estimated as one token per four request-body bytes for text, with chat media URL/base64 payloads removed from that byte count and a configurable surcharge added per part: `AIBRIX_TOKEN_LOAD_IMAGE_TOKENS` (default `1024`), `AIBRIX_TOKEN_LOAD_AUDIO_TOKENS` (`1024`), `AIBRIX_TOKEN_LOAD_VIDEO_TOKENS` (`2048`), and `AIBRIX_TOKEN_LOAD_FILE_TOKENS` (`2048`). The recognized chat part types are `image_url`, `audio_url`, `input_audio`, and `video_url`; Responses API `input_image` and `input_file` are also supported, both as direct `input` items and inside a message's `content` array. For `input_file`, the surcharge always applies (including `file_id`-only references), and any `file_data` / `file_url` payload bytes are excluded before it is added. vLLM `image_embeds` / `image_pil` keep the original body-byte estimate. Set any surcharge to `0` to disable it. When the prefill response carries `usage.prompt_tokens`, the prefill executor replaces the decode charge with it (`TokenLoadTracker.CorrectDecodeCost`). `generated_tokens` estimates the output the pod's outstanding requests have produced so far (it sits in the decode KV too); `pd.TokenLoadTracker.DecodeGrowth` computes it in O(1) per pod from the count and the summed charge times of the outstanding charges. `AIBRIX_DECODE_TOKEN_LOAD_OUTPUT_GROWTH=false` scores prompt tokens only. The cold-start score does not apply to `token_load`: a pod without metrics is scored from the ledger like any other. The decode load-imbalance fast path is skipped under `token_load` (it still runs to fill the metric maps): it picks by request count, throughput or drain rate, and the pod holding one long prompt has the fewest requests. With Redis configured, the decode ledger is shared across gateway replicas (`AIBRIX_TOKEN_LOAD_SHARED_LEDGER`, default on): each replica publishes its per-pod charges, count and summed charge times under its instance ID (`cache.Store.PublishDecodeLedger`), and `scoreDecodePods` adds the other live replicas' values, read with the running-request counts (`GetPodsRunningRequestsAndDecodeLedger`). Without Redis the ledger is local to each replica. Each decode pod's `token_load` score is then multiplied by the candidates' mean KV capacity over its own (`decodeKVCapacities`, `AIBRIX_DECODE_TOKEN_LOAD_CAPACITY_AWARE`, default on), with capacities from the scraped `kv_cache_num_gpu_blocks` × `kv_cache_block_size` (vLLM `vllm:cache_config_info` labels) or `kv_cache_capacity_tokens` (SGLang); unknown capacities count as the mean.

### `cache_load` (opt-in decode prefix affinity)

Least-loaded decode scoring with a bounded preference for the pod that already holds the request's prefix (issue #3696). The gateway credits each admitted request's prefix hashes to its decode pod when decode prefix crediting is active, which is when `AIBRIX_DECODE_PREFIX_AFFINITY=true` **or** the decode policy is `cache_load` (via `AIBRIX_DECODE_SCORE_POLICY` or the `decodeScorePolicy` routing config): the policy reads those credits, so selecting it also writes them. With neither set, no decode pod key is written and blocks carry no extra pod key.

The decode credit lives in the same shared prefix index as the prefill credit, on one queued job, applied in a single `AddPrefixPods` pass (one lock hold and one write per block), so a rejected request credits neither pod and a full `prefixUpdateCh` drops both credits together. The roles stay apart through the ready-set filter every lookup already applies: prefill scoring passes the prefill pod set, decode matching passes the decode pod set, and a pod key from the other role is never returned. A combined-role pod (prefill and decode in one) is in both ready sets, so its decode credit is also visible to prefill scoring and vice versa; that cross-visibility only affects pods that genuinely serve both roles. With `AIBRIX_PREFIX_CACHE_SYNC_ENABLED`, the decode credit is published to peers as its own update through the existing prefix sync - no new namespace or wiring - and a replica running with crediting off still ingests the decode keys harmlessly (it never matches against them, since its decode lookups do not run).

```
decode_score = running_requests / max_running_requests + (1 - matchPct/100) * weight
```

`weight` is `AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT` (default `0.25`, range [0, 1]); the lowest score wins. With the default, a full match beats a 10% load gap and loses to a 60% gap, so affinity nudges the pick and never overrides a hot pod. `0` makes `cache_load` purely least-loaded. Matches below `AIBRIX_DECODE_MIN_MATCH_PCT` (default `10`) count as no match, so a small shared prefix cannot pull every session onto one decode pod. An invalid value falls back to `10`. The floor is the request's effective `MinMatchPct` when that is above 0 (`AIBRIX_MIN_MATCH_PCT`, which the prefill scorers also read, or a profile `minMatchPct`); otherwise this decode default applies, so the decode floor is not fully independent of the prefill setting.

Why the default is cautious: the weight decides how much load a prefix match may override, and a heavier discount concentrates sessions on the pod that holds the prefix. At `0.25` a full match breaks a near tie and still loses to a 60% load gap, so on a fleet that is already busy the policy follows the least-loaded pick. The cluster runs on #3696 and #3701 measured the saving where the discount binds, at `0.8`: 33 of 36 follow-up turns stayed on the same decode pod against 13 of 36 with affinity off, ~26% less NIXL transfer, no overlap between the arms; at `0.25` the discount rarely changed the pick. Raising the default would trade load spread for stickiness on every workload, including short prompts with no reuse, so it stays cautious until production-shaped TPOT evidence (the 4P8D matrix on #3701) shows when that trade pays. Long multi-turn sessions on a decode fleet with headroom are where raising it toward `0.5`-`0.8` is worth measuring: compare the `pd_decode_prefix_match_total{result="hit"}` rate and the NIXL transfer against affinity off before changing it fleet-wide.

Guards: a decode pod gets no match credit when its request count is above the load cap (the same `AIBRIX_PREFILL_LOAD_CAP_FACTOR` the prefill side uses, not a separate decode knob), when its free KV is under 10% (a fixed threshold, not configurable), or when its KV usage metric was not scraped (a scrape gap must not let a KV-full pod keep affinity).

Fast path: under `cache_load` the decode load-imbalance fast path is skipped (it still runs to fill the metric maps). It narrows to one pod by request count before prefix matches exist, so a mid-load pod holding the prefix could otherwise never win.

Metrics: `pd_decode_prefix_match_total{result="hit|miss"}` counts decode picks made while affinity was active, by whether the selected pod held a match (a miss includes the case where every pod was withheld by a guard). Both vLLM (`vllm:kv_cache_usage_perc`) and SGLang (`sglang:token_usage`) map to the KV usage metric the unknown-KV rule reads. `pd_prefix_update_dropped_total` counts prefix credits dropped because the update channel was full (the prefill and decode credits drop together).

SGLang decode reuse: the gateway's prefix credit only steers a session back to the decode pod that holds its KV prefix. For that pod to reuse the prefix, SGLang's decode server must run with `--disaggregation-decode-enable-radix-cache` (SGLang v1.0.0, default off). The sample manifests under `samples/disaggregation/sglang/` do not set it, so with them affinity keeps sessions on one pod but the decode side does not reuse the cached prefix. In a one-prefill, one-decode kind run, enabling the flag cut the prompt tokens prefill sent over 8 follow-up turns from 7,572 to 124 (one decode pod, so this shows engine-side reuse, not the choice between decode pods).

### Scorer lists

Either side can blend several scorers, written like a multi-strategy routing string: comma-separated `name:weight` entries, the weight defaulting to `1` and a weight of `0` skipping the entry. Lists are opt-in: each side scores with a single policy unless configured otherwise. For example:

```json
"routingConfig": {
  "prefillScorePolicy": "prefix_cache:5,least_request:4",
  "decodeScorePolicy": "load_balance:2,least_request:1"
}
```

The environment variables take the same values. To score with one policy, name it alone, for example `prefix_cache` or `load_balance`.

Each scorer scores a roleset's pods with that roleset's own maxima (running requests, throughput, free KV cache) in place of the batch-wide ones, and its scores are min-max normalized across that roleset's pods (the multi-strategy router's normalization) and averaged by weight. The blended score picks the pod within the roleset, so another roleset's load does not change which pod a roleset picks. Of two pods of a roleset with equal blended scores, the one with fewer requests wins. With only two candidate pods, normalization keeps just which pod each scorer prefers: when two scorers disagree, the heavier one wins, and at equal weights the two tie.

**Rolesets are compared by the first listed scorer, not by the blend.** `selectFinalPDPair` uses the first scorer's own score of each roleset's picked pods, as when that scorer is configured alone. Unlike in a multi-strategy routing string, the order of a list therefore matters: list first the scorer that should decide between rolesets (an entry with weight `0` is skipped). A blended score would not do here, because normalization can turn a difference of one request into the whole range, enough to outweigh a prefix-cache match.

| Side | Scorers a list takes |
|------|----------------------|
| Prefill | `prefix_cache`, `least_request` |
| Decode | `load_balance`, `least_request`, `cache_load` and policies registered via `pd.RegisterDecodePolicy` |

A list naming anything else is handled like any unknown value (see below). A prefill list with `prefix_cache` seeds and warms the prefix index as `prefix_cache` alone does. A decode pod without metrics gets the cold-start score as every listed scorer's raw score.

### Config profile overrides for PD score policies

When the gateway resolves a model config profile (`routingCtx.ConfigProfile` from `model.aibrix.ai/config` and the `config-profile` header), the **`routingConfig`** JSON may include:

| Field | Values | Effect |
|-------|--------|--------|
| `prefillScorePolicy` | `prefix_cache`, `least_request`, `conductor`, `token_load`, `hybrid_cache_load`, or a [scorer list](#scorer-lists) | Overrides `AIBRIX_PREFILL_SCORE_POLICY` for that request |
| `decodeScorePolicy` | `load_balance`, `least_request`, `conductor`, `token_load`, `cache_load` (or any name registered via `pd.RegisterDecodePolicy`), or a [scorer list](#scorer-lists) | Overrides `AIBRIX_DECODE_SCORE_POLICY` for that request |

Example fragment inside a profile:

```json
"routingConfig": {
  "promptLenBucketMinLength": 0,
  "promptLenBucketMaxLength": 8192,
  "prefillScorePolicy": "prefix_cache",
  "decodeScorePolicy": "least_request"
}
```

Omitted fields keep the gateway defaults from environment variables.

---


## Engine-Specific Prefill Behaviour

### vLLM encode stage (EPD)

When the selected prefill pod's roleset has `role-name: encode` pods and a vLLM `/v1/chat/completions` request carries media items (`image_url`, `audio_url`, `input_audio`, `video_url`), `Route` runs an encode stage before the prefill call:

```
Gateway ──POST /v1/chat/completions {messages:[{role:user, content:[item i]}]}──► Encode Pod   (one per item, in parallel)
         ◄── 200 {ec_transfer_params?} ────────────────────────────────────────── Encode Pod   (output stored by the EC connector)

Gateway ──prefill as below, plus the encoders' ec_transfer_params──────────────► Prefill Pod  (finds the output by the item's hash, or pulls it)
```

Items are spread round-robin over the roleset's encode pods. The media items are not rewritten: the encoder and the prefill pod hash the same item bytes, so the prefill pod's EC connector finds the output, and encodes the item itself when it can't. Any `ec_transfer_params` the client sent are dropped. When the encode responses carry them (`ECCPUConnector` with NIXL), they are merged and set on the prefill body, so the prefill pod can pull the output from the encoder. A failed encode is therefore logged and counted, not returned. Each call uses the prefill request timeout. Rewriting items to `*_embeds` (the default of vLLM's `disagg_epd_proxy.py`) and connectors that need the consumer picked before encoding (`ECMooncakeConnector`) are not supported.

When bucketing routes the request to a combined pod instead, `Route` runs the same stage on the combined pod's roleset. For E+PD rolesets, where encode pods sit in front of pods that serve the whole request, the gateway runs it outside the PD router: with any other routing strategy, `selectTargetPod` drops encode pods from the candidates and encodes on the chosen pod's roleset before returning it.

### vLLM (`AIBRIX_KV_CONNECTOR_TYPE=shfs`, default)

```
Gateway ──POST /v1/... (max_tokens=1, kv_transfer_params={do_remote_decode:true, transfer_id})──► Prefill Pod
         ◄── response {kv_transfer_params: {remote_block_ids, ...}} ──────────────── Prefill Pod

Gateway updates ReqBody:
  kv_transfer_params.remote_host = prefill_pod_ip
  kv_transfer_params.transfer_id = the id sent to the prefill pod
  (unchanged when the response has no kv_transfer_params, or null)

Gateway ──POST /v1/... (with kv_transfer_params)──────────────────────────────────► Decode Pod
```

### vLLM (`AIBRIX_KV_CONNECTOR_TYPE=nixl`, Neuron)

```
Gateway ──POST /v1/... (max_tokens=1)──────────────────────────────────────────────► Prefill Pod
         ◄── response { entire prefill response } ──────────────────────────────── Prefill Pod

Gateway updates ReqBody:
  disagg_prefill_resp = <entire prefill response>

Gateway ──POST /v1/... (with disagg_prefill_resp)──────────────────────────────────► Decode Pod
```

### SGLang (async)

```
Gateway modifies ReqBody:
  bootstrap_host = prefill_pod_ip
  bootstrap_port = pod annotation / default 8998
  bootstrap_room = random int63
  rid            = <gateway request id>-<16 hex nonce>   (identical on both legs)

Gateway ──POST (async goroutine)──────────────────────────────────────────────────► Prefill Pod
         (no wait; prefill/decode coordinate via bootstrap protocol)

Gateway ──POST /v1/... (updated body)─────────────────────────────────────────────► Decode Pod
```

For SGLang, `Route()` returning a decode pod means the gateway has dispatched
the asynchronous prefill worker, not that the prefill HTTP request has already
completed. Prefill success/failure metrics are emitted by the async worker after
the prefill HTTP request returns.

For SGLang, the async prefill HTTP call retains the request's ext_proc stream
cancellation and deadline. The pending prefill HTTP request is cancelled when
that stream ends, either because the client disconnects or because the response
finishes normally, rather than waiting for `AIBRIX_PREFILL_REQUEST_TIMEOUT`.
If decode has already responded, cancellation leaves the late prefill outcome
unobserved: the gateway logs it at verbosity 4, skips prefill failure handling,
and emits neither a prefill success nor a failure metric. Deadlines and other
HTTP failures still follow the failure path. The prefill timeout (or the model
profile override) still bounds calls whose streams remain active.
Cancellation closes the prefill connection; stopping engine work and
releasing KV resources depend on the deployed SGLang version's disconnect
handling. The gateway does not send a separate prefill `/abort_request`.

This async cancellation policy is specific to async handlers. vLLM already
retains client cancellation through synchronous prefill: `IsAsync()` is false,
so the executor passes the original routing context to the HTTP call. The
SGLang policy change does not change vLLM's cancellation behavior.

`rid` is the engine-visible request id of the attempt. SGLang reads it from the
request body (the `X-Request-Id` header is ignored) and its `/abort_request`
endpoint matches live requests by rid alone, so injecting the same gateway-owned
rid into both legs is what makes the decode leg cancellable. The rid always ends
with a fixed-width nonce so that no gateway rid can be a proper prefix of
another - SGLang aborts by rid prefix - and so that a client retrying with the
same request id (or the same traceparent) still gets a distinct rid per attempt.
See [PD Prefill Fail-Fast](#pd-prefill-fail-fast).

### TensorRT-LLM

`AIBRIX_TRT_SCHEDULE_STYLE=context_first` (default) preserves the sequential flow:

```
Gateway adds disaggregated_params to prefill request:
  { request_type: "context_only", disagg_request_id: <snowflake_id> }

Gateway ──POST (sync)──────────────────────────────────────────────────────────────► Prefill Pod
         ◄── response { disaggregated_params: {...}, prompt_token_ids: [...] } ── Prefill Pod

Gateway updates ReqBody:
  disaggregated_params.request_type = "generation_only"
  prompt / prompt_token_ids from prefill response

Gateway ──POST /v1/... (with disaggregated_params)─────────────────────────────────► Decode Pod
```

TRT-LLM uses a Snowflake-style `disagg_request_id` (63-bit) to correlate prefill and decode:

```
[41-bit timestamp ms since 2023-01-01] [10-bit machine_id] [12-bit counter]
```

Machine ID is set via `AIBRIX_TRT_MACHINE_ID` (must be in `[0, 1024)`). Assign different machine IDs to gateway processes sharing the same TRT workers.

#### Generation-first (parallel)

Set `AIBRIX_TRT_SCHEDULE_STYLE=generation_first` **on the gateway plugin**, not on
CTX/GEN workers. The setting is fixed when the PD router is constructed; an
unknown value is logged and leaves the router on `context_first`. It does not
affect other engines or combined pods. No automatic fallback or retry occurs after
either leg has been dispatched.

Prerequisites (TRT-LLM `1.3.0rc8`, the Python KV-cache transceiver on both roles,
matching model/tokenizer/chat-template) are listed in
`docs/source/features/gateway-routing/pd-disaggregation.rst`.

```
Gateway selects CTX + GEN
  ├─ GET CTX /server_info (cached)
  ├─ prepare both bodies with the same integer disagg_request_id
  ├─ goroutine: POST context_only, schedule_style=1, stream=false, max_tokens=1
  └─ return GEN address and generation_only body to Envoy immediately
       disagg_request_id = ctx_request_id = shared ID
       ctx_info_endpoint, ctx_dp_rank, optional encoded_opaque_state = CTX metadata
       schedule_style = 1 (TRT-LLM GENERATION_FIRST wire enum)
       original prompt/messages, sampling settings and stream mode preserved

CTX <── engine-managed coordination / KV transfer ──> GEN
Envoy <──────────────────── response / SSE ────────── GEN
```

There is no second Go-issued decode POST. GEN can initialize while CTX is still
working; it cannot generate without the required KV. The CTX response is not merged
back into the already-dispatched GEN request. Both endpoints must therefore use
matching model/tokenizer/chat-template configuration, since GEN cannot reuse
`prompt_token_ids` from the CTX HTTP response in this mode.

**Worker discovery:** each router loads the selected CTX worker's `/server_info`
lazily before either leg is dispatched, so newly discovered or autoscaled pods work
without a gateway restart. Concurrent misses for one incarnation are coalesced;
lookups have a 3-second timeout and a 1-minute TTL, and responses are capped at
1 MiB. Pod UID, address and restart count identify an incarnation. A missing or
invalid `/server_info` fails routing before dispatch, and failed lookups are not
cached.

The expected HTTP response follows TRT-LLM's `1.3.0rc8` OpenAI server schema:

```json
{"disaggregated_params":{"ctx_info_endpoint":"tcp://<CTX-address>:<port>","ctx_dp_rank":0}}
```

`ctx_info_endpoint` must be a single string, which is what the Python transceiver
returns; any other JSON shape fails the lookup.

`encoded_opaque_state` is also propagated when present. Only these fields are copied
from `/server_info`: other keys are ignored so worker metadata can never overwrite
the gateway-owned `request_type`, IDs or `schedule_style`. A field the handshake
requires but this allowlist does not carry must be added to the handler explicitly.
The endpoint must be reachable from GEN. `ctx_dp_rank` must be explicitly present and nonnegative; it is **attention
DP rank**, not TP rank, replica index, or Pod number. Rank zero is valid but is never
substituted for missing data. Metadata is taken from the exact selected Pod. A
front-end that distributes requests across multiple DP ranks without stable
worker/rank affinity is not supported by this Pod-level cache: expose rank-affine
workers or retain `context_first`. Validate nonzero-rank deployments against the
actual engine before enabling this mode.

**Failure handling:** the CTX HTTP call retains client cancellation and the existing
prefill timeout. Failure wakes the gateway through the per-incarnation PD leg state,
never through a recycled RoutingContext. TRT-LLM has no SGLang `rid`/`/abort_request`
contract; the gateway instead fails/resets the Envoy stream, relying on TRT-LLM's
HTTP-disconnect cancellation. Keep Envoy `failure_mode_allow=false`. TRT's SSE headers
can precede KV arrival, so a terminal CTX failure after response headers resets the
stream rather than being ignored. This can also truncate an already-generating
response; it never attempts to rewrite headers already sent to the client.

Start validation with text-only 1P1D using the sample under
`samples/quickstart/tensorrt/`; its README carries the smoke test and the rollback
command.

---

## PD Prefill Fail-Fast

Only asynchronous modes (SGLang and TRT generation-first) can fail their prefill leg after `Route()`
has already returned a decode pod. Without fail-fast the client waits for the
decode leg to give up on a KV transfer that will never arrive - 300s in SGLang -
and the decode pod holds its pre-allocated KV pages for that whole window.

```
Prefill leg fails (async worker)
   │
   ├─► record failure on the RoutingContext's PD leg state (first failure wins)
   │
   ├─► SGLang: POST /abort_request {"rid": ...} to decode   (goroutine, twice)
   │   TRT: no abort POST; reset Envoy upstream on failure
   │
   └─► wake the ext_proc stream ──► 5xx ImmediateResponse to the client
                                    header x-error-pd-prefill: true
```

Failure classes, as reported in the metrics and in the client error message:

| Class | Meaning | Terminal |
|-------|---------|----------|
| `request_setup` | The prefill HTTP request could not be built or the body could not be prepared | yes |
| `timeout` | `AIBRIX_PREFILL_REQUEST_TIMEOUT` elapsed | yes |
| `canceled` | The client or the gateway canceled the prefill request | yes |
| `transport` | Connection refused, reset, DNS failure, ... | yes |
| `http_status` | The prefill engine answered a non-2xx status | yes |
| `bad_response` | The prefill engine answered 2xx with a body the gateway could not parse | engine-dependent |

`bad_response` is terminal only for engines whose KV transfer is out of band
(TRT generation-first): there the HTTP body is not the KV handshake, so an
unparseable 2xx leaves the gateway unable to tell whether context processing
succeeded. For SGLang, whose handshake completes in the body, it is not terminal:
the prefill leg did run, so the decode leg is left alone and the client keeps
whatever the decode leg produces.

The client status code is the prefill engine's own status for `http_status`, and
`503` for every other terminal class, since those have no upstream status. The
response body is an OpenAI-shaped error carrying the class and a truncated
upstream message, and it is sent even while the gateway is still waiting for the
decode leg's response headers. For SGLang, once the decode leg has started answering the client, the failure is
only recorded and logged. TRT generation-first instead resets the stream even
after headers, because TRT can send SSE headers before KV is available; it does not
attempt to replace the already-started response.

### PD Decode Watchdog

Fail-fast covers a prefill leg that dies. The opposite case is a prefill leg
that *succeeds* and a decode pod that then never answers: in SGLang the prefill
call only returns once the decode pod has taken the KV transfer, so from that
point the decode pod owes the client a response. If its scheduler dies or wedges,
the client would otherwise hang until Envoy's route timeout.

```
Prefill leg succeeds (async worker)
   │
   └─► mark the PD leg state (MarkPrefillSucceeded) ──► wake the ext_proc stream
                                                        │
                                  arm a timer: FIRST_RESPONSE (stream) / RESPONSE (non-stream)
                                                        │
          response headers ──► no change (sent before the first token)
          first body chunk ──► switch to STREAM_IDLE    │ (streaming only)
          every later chunk ──► re-arm STREAM_IDLE      │
                                                        ▼ timer fires
             before any headers:  504 ImmediateResponse, header x-error-pd-decode: true
                                  + gRPC DeadlineExceeded close
             after the headers:   gRPC DeadlineExceeded close only (Envoy resets
                                  the response the client already started reading)
             always:              POST /abort_request {"rid": ...} to decode (goroutine, once)
```

The watchdog runs only for requests with a gateway-owned `rid` (SGLang). Its
timeouts are `AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT` (streaming, default `60`) and
`AIBRIX_DECODE_RESPONSE_TIMEOUT` (non-streaming, default `0`, i.e. off, since the
decode pod only answers a non-streaming request once the whole generation is
done). Both run until the first response body chunk: SGLang's streaming
endpoint sends its headers before the first token, so the headers prove nothing.
From the first chunk of a streaming response on,
`AIBRIX_DECODE_STREAM_IDLE_TIMEOUT` (default `120`) bounds the gap between two
chunks.

---

## Request Trackers

### PrefillRequestTracker

Tracks active **prefill** request counts per pod using `sync.Map` and `atomic.Int32`. Used by both prefill load-imbalance detection and `scorePrefillPods` (mean/stddev filter and load cap).

Both request trackers are shared by every model the router serves, so pods are identified by their pod key, `namespace/name` (`utils.GeneratePodKey(pod.Namespace, pod.Name)`), not by bare pod name.

```
AddPrefillRequest(requestID, podKey)    // in Route(), after PD pod selection, before prefill HTTP
RemovePrefillRequest(requestID)         // on prefill end (executor defer) or Route error
GetPrefillRequestCountsForPods(pods)    // for scoring
```

### PendingDecodeTracker

Bridges the gap between **decode pod selection** and the actual decode request starting. Without this, concurrent requests could all route to the same decode pod (since `RealtimeNumRequestsRunning` hasn't updated yet).

```
AddPendingDecode(requestID, podKey)     // in Route(), immediately after pod selection
RemovePendingDecode(requestID)          // deferred in Route()
GetPendingDecodeCount(podKey)           // added to running reqs in decode scoring
```

Timeline:
```
Route() called
  │
  ├─ filterPrefillDecodePods() → (prefillPod, decodePod)
  │     └─ [combined path] returns prefillPod=nil
  │
  ├─ AddPendingDecode(requestID, decodePodKey)
  ├─ defer RemovePendingDecode(requestID)
  │
  ├─ [PD path] AddPrefillRequest(requestID, prefillPodKey)
  ├─ [PD path] doPrefillRequest()              (may take seconds)
  │     └─ on error: RemovePrefillRequest(requestID) called immediately
  ├─ ctx.SetTargetPod(decodePod)
  └─ return address to caller
```

---

## Prompt Length Bucketing

Enabled by `AIBRIX_PROMPT_LENGTH_BUCKETING=true`.

Each pod can declare a prompt-length range via its config profile (`promptLenBucketMinLength` / `promptLenBucketMaxLength`). A pod is eligible only when the request's prompt length falls within its range.

```
collectAndBucketPods()
    ├─ Combined pass: collect combined-role pods (role-name is not prefill/decode)
    │                 with combined=true and a prompt-length match
    ├─ Eligible rolesets: group by roleset-name (prefill + decode both present)
    └─ Bucket pass: per roleset, keep pods whose bucket covers promptLength
                    only when BOTH prefill and decode sides match (half-pairs excluded)

If both bucket-filtered lists are non-empty, they replace the unfiltered prefill/decode lists atomically so the sides stay roleset-aligned.
```

### No-match guard and combined fallback

When `AIBRIX_PROMPT_LENGTH_BUCKETING=true`, a roleset enters the bucket-filtered lists only when **both** its prefill and decode pods match the request's prompt length. A roleset with only one matching side (misconfigured bucket or a missing decode pod) is excluded from the bucket lists.

If no complete bucket-matched prefill/decode pair exists for the request — including when the prompt length is outside every declared range, or when the matching roleset is incomplete (e.g. decode pod is down) — the router falls back to a combined pod when one is available. Otherwise it returns an error rather than cross-routing to a different bucket's PD pair:

```
if AIBRIX_PROMPT_LENGTH_BUCKETING &&
   (bucketPrefills == 0 || bucketDecodes == 0):
     if combined pods available for this prompt length → route to combined (random pick)
     else → error: "no prompt-length bucket matches prompt length N and no combined pods available"
```

Pods without a `model.aibrix.ai/config` annotation are treated as suitable for any prompt length. With bucketing enabled globally, models that do not declare explicit bucket ranges still participate using those default bounds.

### Combined Pods

When bucketing is enabled, pods with `combined=true` in their config profile can act as both prefill and decode. Combined pods use a `role-name` other than `prefill` or `decode` (for example `all`). The router falls back to a combined pod when:

1. No complete bucket-matched prefill/decode pair exists for the request's prompt length (prompt outside all buckets, incomplete roleset, or decode pod unavailable), **or**
2. `shouldPickCombined()` returns `true`:
   - At least one combined pod has queue-drain score < `0.25` (low load), **and**
   - At least one prefill pod **or** decode pod has queue-drain score > `1.0` (high load).

Queue-drain score is `(waiting_reqs + prealloc_queues) / drain_rate_1m` (see `calculatePodScoreBasedOffRequestRate`).

```
shouldPickCombined():
    combinedLowLoad  = any combined pod score < 0.25
    prefillHighLoad  = any prefill pod score > 1.0
    decodeHighLoad   = any decode pod score > 1.0  (skipped if prefillHighLoad)
    return (prefillHighLoad OR decodeHighLoad) AND combinedLowLoad
```

When a combined pod is selected for load imbalance, `scoreCombinedPods()` picks the lowest-score combined pod. The no-match path picks a combined pod at random.

When a combined pod is selected, `prefillPod` is `nil` (no prefill HTTP call) and `decodePod` is the selected combined pod.

### Adaptive Bucket Serving

Enabled by `AIBRIX_BUCKET_SERVE=true`, which requires `AIBRIX_PROMPT_LENGTH_BUCKETING=true` as well: the plan only re-orders the rolesets that bucketing already filtered to.

Plain bucketing keeps every roleset whose range covers the request as a candidate, and the scoring decides among them. Adaptive bucket serving narrows that choice. The gateway keeps a per-model picture of the prompt lengths it routes, charges every roleset the traffic only it can serve, and splits each range that several rolesets still need into one band per roleset, drawing each band against one replica-proportional share so a roleset carrying several overlaps does not draw a fresh share from each. The cut points sit at quantiles of the observed traffic. The picture is an EWMA with a 30s half-life, a model's plan is recomputed at most once every 5s, and one plan holds at most 16 affinity bands. A shared range needs a meaningful share of the model's traffic before it is split at all, and a range that cannot afford one band per needing roleset splits into as many bands as the budget left allows; an interval that is not split keeps every covering roleset a candidate.

```
bucketServeBand()   (before the model's selection lock, one call per request)
    ├─ observe promptLength for the model
    ├─ groups: one per eligible roleset, with the range its profile declares and its prefill replica count
    ├─ plan: shared ranges split at mode quantiles in replica proportion, light ones kept whole
    └─ band for promptLength → banded roleset and band upper bound

filterPrefillDecodePods()
    ├─ steps 1-5: bucket filtering and the load-imbalance fast paths
    ├─ banded roleset still has prefill and decode candidates
    │     → narrow both sides to that roleset (step 6)
    └─ otherwise keep the load fast paths' choice
```

`AIBRIX_BUCKET_SERVE_MODE` picks the unit the cut points are measured in: `throughput` (default) balances prompt-token mass, while `rps` balances request counts. Within a shared range the bands divide the observed traffic in proportion to the replica share each roleset still needs, counted in that unit. Both are per-model: a profile that selects another mode re-plans only the models it routes.

The plan is advisory. It never widens a choice, only prefers one of the rolesets that already cover the request's length. Wherever the plan holds no band, the scoring considers every covering roleset, and when the banded roleset has no candidate left after the load fast paths, the request routes exactly as it would without the plan. The steady state does narrow the choice, which is the feature, and a stale or wrong plan costs balance, not correctness. With the feature off the planner records and publishes nothing.

Metrics: `pd_bucket_serve_band_total` and `pd_bucket_serve_prompt_tokens_total` count the requests and prompt tokens each banded roleset carried (label `roleset`), so a counter joins the pods that received the band, and the `pd_bucket_serve_band_max` gauge holds the highest upper prompt-length bound among the bands a roleset currently holds (a roleset can hold two bands when its range overlaps two others), deleted when no live plan holds the roleset.

---

## Environment Variables

### Core Behaviour

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_PREFILL_SCORE_POLICY` | `prefix_cache` | Prefill pod scoring: `prefix_cache`, `least_request`, `conductor`, `token_load`, `hybrid_cache_load` or a [scorer list](#scorer-lists). Any other value logs a warning and falls back to `prefix_cache`. |
| `AIBRIX_DECODE_SCORE_POLICY` | `load_balance` | Decode pod scoring for `selectFinalPDPair`: `load_balance` (formerly `load_balancing`, still accepted), `least_request`, `conductor`, `token_load`, `cache_load` or a [scorer list](#scorer-lists). Any other value logs a warning and falls back to `load_balance`. |
| `AIBRIX_DECODE_PREFIX_AFFINITY` | `false` | Credit each admitted request's prefix hashes to its selected decode pod, alongside the prefill credit in the shared prefix index (issue #3696). One queued job carries both credits, so a full `prefixUpdateCh` drops both together. Decode pod choice only uses the credits under the `cache_load` policy, which also turns this crediting on by itself. With `AIBRIX_PREFIX_CACHE_SYNC_ENABLED`, the credits replicate through the existing prefix sync. |
| `AIBRIX_DECODE_PREFIX_AFFINITY_WEIGHT` | `0.25` | `cache_load` weight on the unmatched share of the prefix, range [0, 1]. See [`cache_load`](#cache_load-opt-in-decode-prefix-affinity). |
| `AIBRIX_DECODE_MIN_MATCH_PCT` | `10` | `cache_load` ignores decode prefix matches below this percentage (0 disables). An effective `MinMatchPct` above 0 (`AIBRIX_MIN_MATCH_PCT` or profile `minMatchPct`) wins. Invalid values fall back to 10. |
| `AIBRIX_KV_CONNECTOR_TYPE` | `shfs` | KV transfer backend: `shfs` (GPU/SHFS), `nixl` (Neuron/NIXL), or `mooncake` (Mooncake) |
| `AIBRIX_PREFILL_REQUEST_TIMEOUT` | `30` | Prefill HTTP request timeout in seconds. Exceeding it is a terminal `timeout` prefill failure. |
| `AIBRIX_PROMPT_LENGTH_BUCKETING` | `false` | Enable prompt-length-based pod bucketing |
| `AIBRIX_BUCKET_SERVE` | `false` | Enable adaptive bucket serving on top of prompt-length bucketing |
| `AIBRIX_BUCKET_SERVE_MODE` | `throughput` | The unit the adaptive cut points are measured in: `throughput` (prompt token mass) or `rps` (request counts) |

### Token Load Estimation

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_TOKEN_LOAD_IMAGE_TOKENS` | `1024` | Per-image token estimate for `token_load`, added after the image URL or inline payload is excluded from the body-byte count. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_AUDIO_TOKENS` | `1024` | Per-audio-part token estimate for `token_load`. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_VIDEO_TOKENS` | `2048` | Per-video-part token estimate for `token_load`. `0` disables the surcharge. Environment-only. |
| `AIBRIX_TOKEN_LOAD_FILE_TOKENS` | `2048` | Per-file token estimate for Responses `input_file`, including `file_id`-only references, added after any `file_data` / `file_url` payload bytes are excluded. `0` disables the surcharge. Environment-only. |

### Prefill Load Balancing

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_PREFILL_LOAD_IMBALANCE_MIN_SPREAD` | `16` | Min `(max − min)` outstanding prefill request count to trigger imbalance routing |
| `AIBRIX_PREFILL_LOAD_CAP_FACTOR` | `1.5` | Factor `c`: prefill pods with `req_count > max(c, 1) * (mean + 1)` are skipped from per-roleset selection. Unlike the stddev skip, it fires in pools of five or fewer pods. Environment-only |

### Decode Load Balancing

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_DECODE_LB_WEIGHT_RUNNING` | `1.0` | Multiplier on normalized running-request term in `load_balance` numerator |
| `AIBRIX_DECODE_LB_WEIGHT_THROUGHPUT` | `1.0` | Multiplier on normalized inverse-throughput term in `load_balance` numerator |
| `AIBRIX_DECODE_LOAD_IMBALANCE_MIN_SPREAD` | `16.0` | Min `(max − min)` running request count spread to trigger decode imbalance routing |
| `AIBRIX_DECODE_THROUGHPUT_IMBALANCE_MIN_SPREAD` | `2048.0` | Min `(max − min)` token throughput spread (tok/s) to trigger throughput-based routing |
| `AIBRIX_DECODE_SCORE_RATIO_THRESHOLD` | `1.5` | `max_drain_score / min_drain_score` ratio threshold to trigger drain-rate routing |

### PD Prefill Fail-Fast

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_DECODE_ABORT_TIMEOUT` | `3` | Per-attempt timeout in seconds of the `/abort_request` call to the decode pod. `0` disables decode aborts; the client is still failed fast |
| `AIBRIX_DECODE_ABORT_RETRY_DELAY` | `2` | Delay in seconds before the second abort attempt. `0` sends a single attempt |

### PD Decode Watchdog

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_DECODE_FIRST_RESPONSE_TIMEOUT` | `60` | Seconds a streaming SGLang request waits, after its prefill leg succeeded, for the first response body chunk (first token) from the decode pod. `0` disables |
| `AIBRIX_DECODE_RESPONSE_TIMEOUT` | `0` | Same for a non-streaming request, where the first body chunk is the finished answer. `0` (default) disables |
| `AIBRIX_DECODE_STREAM_IDLE_TIMEOUT` | `120` | Longest gap allowed between two body chunks of a streaming response once the first one arrived. `0` disables |

### TensorRT-LLM

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_TRT_MACHINE_ID` | `0` | 10-bit machine ID used in Snowflake disagg request ID generation (range: `[0, 1024)`); distinct per gateway process sharing TRT workers |
| `AIBRIX_TRT_SCHEDULE_STYLE` | `context_first` | TRT-only dispatch mode: `context_first` (sequential) or `generation_first` (parallel). Read at router initialization; unknown values are logged and fall back to `context_first` |

### Inherited from Prefix Cache Router

| Variable | Default | Description |
|----------|---------|-------------|
| `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE` | `character` | Tokenizer for prefix-cache prefill scoring: `tiktoken` or `character` |
| `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` | `1` | Multiplier N: prefill pods with `req_count > mean + N*stddev` are skipped from per-roleset selection |

---

## SGLang Bootstrap Port

SGLang uses a bootstrap mechanism for prefill/decode coordination. The port is resolved in order:

1. Pod annotation `model.aibrix.ai/sglang-bootstrap-port`
2. Default: `8998`

---

## Metrics Emitted

| Metric | When |
|--------|------|
| `GatewayPrefillRequestFailTotal` | Engine validation fail, pod filter fail, prefill HTTP error |
| `GatewayPrefillRequestSuccessTotal` | Prefill HTTP succeeded. For SGLang and TRT generation-first, emitted asynchronously after the background prefill request completes, not when `Route()` returns. |
| `gateway_pd_encode_request_total{status,status_code}` | One media item sent to an encode pod. `status` is `success`, or the failure class (`http_error`, `deadline_exceeded`, ...) |
| `PDSelectedPrefillPodTotal` | Prefill pod selected (per pod label) |
| `PDSelectedDecodePodTotal` | Decode pod selected (per pod label) |
| `gateway_pd_prefill_failure_total{class,stage}` | A terminal prefill failure reached the client-facing handler. `stage` is `before_response` (the client was failed fast) or `after_response` (the decode leg had already started answering) |
| `gateway_pd_decode_abort_total{prefill_failure_class,result}` | One decode abort attempt. `result` is `ok`, `error`, `skipped_streaming`, `skipped_disabled`, `skipped_no_rid` or `skipped_no_target`. `prefill_failure_class` is `watchdog_first_response` or `watchdog_stream_idle` for an abort sent by the decode watchdog |
| `gateway_pd_decode_watchdog_total{phase}` | The decode watchdog failed a request whose decode pod stopped responding. `phase` is `first_response` or `stream_idle` |

---

## Response Headers Set

| Header | Value |
|--------|-------|
| `prefill-target-pod` | Name of the selected prefill pod |
| `prefill-target-pod-ip` | IP of the selected prefill pod |
| `x-error-pd-prefill` | `true`, on the error response the gateway generates when the PD prefill leg failed |
| `x-error-pd-decode` | `true`, on the error response the gateway generates when the decode watchdog fired |

---

## Prefix Cache Update Pipeline

After a prefill pod is selected, its prefix hashes are enqueued asynchronously to avoid blocking the routing path:

```
recordPDSelection()  →  pendingPrefixCredits   (credit stored with the selection)
    └─ Route(), once the decode pod admits the request:
       enqueuePrefixUpdate(hashes, model, pod)
              │
              ▼  (non-blocking send; dropped if channel full)
        prefixUpdateCh  (buffered, capacity 1024)
              │
              ▼  (single background goroutine)
        prefixCacheIndexer.AddPrefix(hashes, model, pod)
```

---

## Initialization

```go
NewPDRouter()
  │
  ├─ cache.Get()                          // shared metrics cache
  ├─ prefixcacheindexer.GetSharedPrefixHashTable()
  ├─ prefillScorePolicy from AIBRIX_PREFILL_SCORE_POLICY:
  │     least_request → LeastRequestPrefillPolicy
  │     prefix_cache  → PrefixCachePrefillPolicy (shared tokenizer + PrefixHashTable)
  │     scorer list   → pd.ResolvePrefillScorerList
  │     (other)       → log warning, same as prefix_cache
  ├─ decode score policy (package algorithms/pd, decode_scorer.go) from AIBRIX_DECODE_SCORE_POLICY:
  │     least_request   → pd.LeastRequestDecodePolicy
  │     load_balance    → pd.LoadBalancingDecodePolicy
  │     scorer list     → blend of the listed policies
  │     (other)         → log warning, same as load_balance
  ├─ create HTTP client with connection pool
  │     MaxIdleConns=1024, MaxIdleConnsPerHost=128, IdleConnTimeout=90s
  ├─ TRT handler from AIBRIX_TRT_SCHEDULE_STYLE (immutable, router-scoped)
  │     owns a lazily populated /server_info cache for generation_first
  ├─ NewPrefillRequestTracker()
  ├─ NewPendingDecodeTracker()
  └─ startPrefixUpdater()                 // background goroutine

// pd/router/roleset.go (no per-router state; pure functions called on each request)
HasEligibleRoleset(readyPods)             // gateway: skip PD when no complete roleset
eligiblePDRolesets(readyPods)             // internal: filter to complete rolesets only
DescribePDRolesetEligibility(readyPods)   // diagnostics: per-roleset replica counts
```
