# Prefix Cache Aware Routing

Prefix Cache Aware routing improves KV cache reuse across GPU pods by steering requests whose
prompt shares a common prefix to the pod that already has those KV blocks cached. Pod selection
among prefix-matched candidates is still load-aware (see Step 2 below), and this router itself
is purely about prefix caching — it does not gate or restrict candidates based on cluster-wide
load imbalance. That concern is instead handled centrally by the gateway: `selectTargetPod` in
`gateway.go` applies the [load-balance router](load_balance.go)'s `ApplyLoadImbalanceGate` once,
ahead of whichever strategy actually routes the request (prefix-cache included), narrowing
`readyPods` before this router ever sees them. This replaced an older prefix-cache-specific gate
that lived in this file; see [ENV_VARS.md](../ENV_VARS.md#variable-dependency-notes) for the
migration note. The gate applies the same way when combining strategies via multi-strategy
soft-scoring (`ROUTING_ALGORITHM=prefix-cache:W1,load-balance:W2`, see
[multi_router_readme.md](multi_router_readme.md)): `selectTargetPod` narrows `readyPods` once,
before resolving and calling into the multi-strategy router, so every sub-strategy's `ScoreAll`
— this one included — only ever sees the already-gated pod list. It is skipped only for
exclusive strategies (`pd`, `slo*`), which manage their own pod subsets.

Two routing modes are supported, selected automatically at startup:

| Mode | When active | Prefix index |
|------|-------------|--------------|
| **Standard** | `AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=false` (default) | Local hash table updated by the router after each request |
| **KV Sync** | `AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED=true` | Distributed sync indexer fed by real-time block-stored/removed events from vLLM pods |

Both modes share the same stddev-based pod selection logic described below.

In Standard mode the block hashes include the request's `cache_salt`, so a request matches only
prefixes routed under its own salt, as engines share no KV blocks across salts.

When the optional candidate stage estimates prefix-cache scores over every ready
pod, it retains the raw match percentages and prefix hashes for that routing decision. Scoring, standalone
routing and post-route updates reuse this result for covered pod subsets in the
same index/model partition, including pods that had no prefix match. Blended
scores are still normalized on the final candidate pool. Index changes during
the decision are observed by the next decision; retries and pooled context reuse
clear the retained result. Tokenization or index errors are not cached, and
ordinary routing without the candidate stage does not retain a match snapshot.

The index contract requires each pod's raw match to be independent of the other
queried pods, and the ready-set input map to remain unchanged. Hash elements
returned by the router are read-only; slice capacity is restricted so an append
cannot overwrite the array retained by the decision.

### Observing match reuse

`aibrix_prefix_cache_match_operations_total{model,result}` records each prefix
matching operation. The fixed `result` values are:

| Result | Meaning |
| --- | --- |
| `lookup` | Read the index without a retained result, including the candidate-stage estimate. |
| `reuse` | Project a retained result onto a covered subset. |
| `fallback_identity` | Read the index because its identity, model or adapter changed. |
| `fallback_uncovered` | Read the index because the requested set contains an uncovered pod. |

All results except `reuse` perform an index lookup. Ordinary routing with the
candidate stage disabled also reports `lookup`; compare reuse rates only for
traffic where the candidate stage is enabled. Replacing prefix tokens clears the
snapshot, so subsequent operations report `lookup` until the candidate stage runs again.
Identity and coverage fallbacks also emit a V(4) log with the request ID and
reason, without logging prompt contents.

## Routing Flow

```
      Incoming Request
             │
             ▼
┌─────────────────────────────┐
│  Tokenize & hash prompt     │  splits prompt into fixed-size blocks,
│  into prefix blocks         │  computes hash per block
└────────────┬────────────────┘
             │
             ▼
┌─────────────────────────────┐
│  Match prefix hashes        │
│  against ready pods         │
└────────────┬────────────────┘
             │
    ┌────────┴────────┐
    │ match_pods      │ NO match_pods
    │ found?          │──────────────────────────────────────────────┐
    └────────┬────────┘                                              │
             │ YES                                                   │
┌─────────────────────────────┐                                      │
│  Sort match_pods by:        │                                      │
│  1. prefix_match% DESC      │                                      │
│  2. running_requests ASC    │                                      │
└────────────┬────────────────┘                                      │
             │                                                       │
┌─────────────────────────────┐          NO pod within threshold     │
│  Select first pod where:    │─────────────────────────────────────►│
│  running_req <=             │                                      │
│  mean + load_factor * σ     │                                      │
└────────────┬────────────────┘                                      │
             │                                                       │
             │                                                       ▼
             │                                Least-request fallback among all ready pods
             │                                                       │
             ▼                                                       ▼
                                Target Pod Selected
```

## Algorithm Details

### Step 1 — Tokenize & Hash

The prompt is tokenized and split into fixed-size blocks. A hash is computed for each block.
Two tokenizer backends are supported:

| Tokenizer  | How it works                                          |
|------------|-------------------------------------------------------|
| `character`| Splits raw text into individual characters (default)  |
| `tiktoken` | Uses the OpenAI [tiktoken](https://github.com/openai/tiktoken) BPE tokenizer |

Block hashes are used as cache keys — a pod that has processed a request with an identical
prefix will have those KV blocks hot in GPU memory.

### Step 2 — Prefix Match & Pod Selection

Each candidate pod is scored by how many of the request's prefix blocks it already holds
(`prefix_match_percent`). Matched pods are sorted:

1. **Descending** by `prefix_match_percent` — prefer higher cache hit rate.
2. **Ascending** by `running_requests` — break ties by choosing the less loaded pod.

The first pod in this sorted list that satisfies the load threshold is selected:

```
pod.running_requests <= mean_running_requests + load_factor × std_dev
pod.running_requests <= max(load_cap_factor, 1) × (mean_running_requests + 1)
```

`load_factor` (= `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR`) controls how aggressively
the router skips overloaded cache-holding pods. If no matched pod is within the threshold, the
router falls back to the global least-loaded pod across all ready pods. `load_cap_factor`
(= `AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR`) bounds load directly: no value in n pods sits more than
(n−1)/√n standard deviations above the mean, so at `load_factor` 2 the first check cannot skip
any pod in a pool of five or fewer.

### Media URL weighting

By default a chat request's `image_url`, `audio_url` and `video_url` parts in
`messages[].content[]` are matched as units, each with weight `0.90`.
The URL is only a few dozen characters of the key, though the engine renders the media as hundreds
or thousands of tokens. `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_IMAGE`, `_AUDIO` and `_VIDEO` override
the weights; unset or empty values keep the defaults. Set a weight to `0` to match that part type
as text, or set all three to `0` to disable media weighting.

- **Identity.** A part matches only as a whole: its type, its normalized URL, its other
  members, such as `detail`, and the request's media processing options for its modality (so
  the same video sampled at another frame count is other media, while an image in the same
  request is not). An image takes `media_io_kwargs.image` and `mm_processor_kwargs` without
  `videos_kwargs` and `audio_kwargs`, and likewise for audio and video. Every member counts,
  `null` and empty values included. Normalization lower-cases the
  scheme and host, drops the default port, the fragment and the signature parameters of a
  recognized signed URL (S3 SigV4/V2, GCS V4/V2, CloudFront, and Azure SAS when its service
  version is a date and it has an expiry), and sorts the remaining query parameters. Other
  parameters are kept, since they may select different content, and http and https stay apart.
  A URL longer than 8 KiB is matched as sent, which bounds the work on an untrusted body. Only
  the match uses the normalized URL; the request is forwarded as sent. Inline media (`data:`
  URIs, base64) is matched as before.
- **Score.** All the text together weighs 1 and a part of weight `w` adds `w / (1 − w)`, so a
  single image of weight 0.25 takes 25% of the match score and two take 20% each. A part counts
  only once all of it matches, so a URL that shares only its host earns nothing.
- **Blocks.** A part ends on a block boundary, and its first block also holds the end of the text
  before it, which counts only with the part. So the JSON that opens a request cannot match on
  its own at the shipped block size of 128. The text after the last part is padded to a block, so
  a short question counts.

The key text other policies read is unchanged. It applies only with a local tokenizer, so
neither the remote tokenizer nor KV event sync mode uses it: the key is split at the media parts
and each text segment is tokenized on its own, which would mean one remote call per segment. With
either of them on, the gateway does not look for media parts at all.

`prefix_cache_route`, the per-request routing decision, logs at `-v=4`, one line per request. It
carries `media_weighted` and `media_parts`, the weighted media parts of the request. Two more
lines, also at `-v=4`, show how a media request was matched:

- `prefix_cache_media_weighted` lists the request's media parts: each one's identity hash (not its
  URL), the blocks it occupies and its weight, with the `text_blocks` and `blocks` of the key.
- `prefix_cache_media_match` gives, for the chosen pod, `matched_media_parts`, `matched_blocks` and
  `blocks`, so text affinity and media affinity can be told apart. `match_ended` says where the
  match stopped: `text_before_media_N`, `media_N_missed` (every block before part N matched but
  its first, which also holds the end of the text before it, did not), `inside_media_N`,
  `text_after_media_N`, `full` or `none`. `top_holders` lists up to
  eight pods holding the longest prefixes with the same detail, and `pods_holding_prefix` counts
  them.

`prefix_cache_media_match` also looks every ready pod up a second time, on top of the V(4) gate
every line here shares, since weighting is on by default and every multimodal request would
otherwise pay for it.

## Configuration

| Environment Variable | Description | Default |
|---|---|---|
| `AIBRIX_PREFIX_CACHE_TOKENIZER_TYPE` | Tokenizer used to split the prompt. Options: `character`, `tiktoken`. | `character` |
| `AIBRIX_PREFIX_CACHE_BLOCK_SIZE` | Size of a prefix block, in bytes of the tokenized prompt (each `tiktoken` token counts as 4 bytes). Smaller blocks = finer-grained matching but more hash overhead. The shipped gateway manifest sets `128`. | `4` |
| `AIBRIX_PREFIX_CACHE_BLOCK_NUMBER` | Maximum number of prefix cache blocks tracked per pod. | `200000` |
| `AIBRIX_PREFIX_CACHE_STANDARD_DEVIATION_FACTOR` | `load_factor` in `mean + load_factor × σ`. Higher value tolerates more load on a high-cache-hit pod. | `1` |
| `AIBRIX_PREFIX_CACHE_LOAD_CAP_FACTOR` | `load_cap_factor` in `max(load_cap_factor, 1) × (mean + 1)`. Higher value tolerates more load on a high-cache-hit pod; set a large value such as `100` to effectively disable it. Applies only when `prefix-cache` routes on its own, with the auto-blend off (`AIBRIX_ROUTING_AUTO_BLEND_LOAD_BALANCE_WEIGHT=0`). | `1.5` |
| `AIBRIX_PREFIX_CACHE_KV_EVENT_SYNC_ENABLED` | Enable KV sync routing mode (requires remote tokenizer). | `false` |
| `AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS` | Keep the request's `tools`, and the legacy `functions`, in the prompt text before hashing, so requests that share messages but carry different tools do not look like a full prefix match. KV-sync mode tokenizing through the remote chat template forwards the raw `tools` to the tokenizer regardless of this flag, so the template places them. Set to `false` to leave both out. On SGLang pods, `tool_choice` is applied the way SGLang renders it: `"none"` leaves the tools out and a named function keeps only that tool. | `true` |
| `AIBRIX_PREFIX_CACHE_ROUTING_PROMPT_FIELDS` | Top-level fields kept in the prompt text whatever their size. Setting it replaces the default list. Fields in `AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS` are kept anyway, so a custom list still keeps the default conversation fields and drops `system`, `instructions` and `instruct` unless it names them. The prompt text is read from every request body by shape; every other field is dropped, whatever its type or size, so a parameter that only later turns carry, such as `stop_token_ids` or `guided_grammar`, cannot break the prefix between turns. `images`, `audio` and `videos` are kept as prompt media when they hold an array or a string; an object there, such as OpenAI chat's `audio` voice settings, is dropped. The same fields, as plain text (`RoutingContext.Message`), feed prompt-size estimates (VTC, `PromptTokens`, config-profile `promptTokensGte`/`promptTokensLt`). They count `system`, `instructions`, role names and, while `AIBRIX_PREFIX_CACHE_INCLUDE_TOOLS` is on, tool definitions as well as the messages, so a request with large tool schemas estimates more prompt tokens than the per-API extraction did. | `messages,input,prompt,contents,system,instructions,instruct,query,documents,questions,state,items` |
| `AIBRIX_PREFIX_CACHE_ROUTING_TRAILING_FIELDS` | Top-level fields placed last in the prompt text, in this order, so a later turn extends an earlier one. `query` and `documents` come before the conversation, where RAG chat templates render documents. | `query,documents,messages,input,prompt,contents,state,questions,items` |
| `AIBRIX_PREFIX_CACHE_ROUTING_IGNORED_FIELDS` | Top-level fields left out even when a prompt, trailing or media list would keep them. Unlisted fields are already dropped. | `(empty)` |
| `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_IMAGE`, `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_AUDIO`, `AIBRIX_PREFIX_CACHE_MEDIA_WEIGHT_VIDEO` | Share of the match score one `image_url`, `audio_url` or `video_url` chat part takes when it is the request's only media, in `[0, 0.95]` (see [Media URL weighting](#media-url-weighting)). Unset or empty values keep the defaults. `0` matches that part type as text. Malformed, negative or non-finite values are `0`; values above `0.95` are capped. Local tokenizer only. | `0.90` for all three |
| `AIBRIX_PREFIX_CACHE_MEDIA_URL_SORT_QUERY` | Sort the query parameters of a weighted media URL by name before matching. Parameters with the same name keep their order. | `true` |
| `AIBRIX_PREFIX_CACHE_MEDIA_URL_DROP_QUERY` | Drop the whole query string of a weighted media URL before matching. Merges URLs whose query selects different content, such as a resize width, so enable it only when the query never does. | `false` |

See [ENV_VARS.md](../ENV_VARS.md#load-balance-router-algorithmsload_balancego) for the
load-imbalance gate's `AIBRIX_LOAD_BALANCE_IMBALANCE_FACTOR` /
`AIBRIX_LOAD_BALANCE_IMBALANCE_MIN_GAP` variables — they belong to the load-balance router, not
this one.

### Tuning guidance

- **Block size**: use `128` for `character` tokenizer and `16` for `tiktoken`. Larger blocks
  reduce hash overhead but require longer identical prefixes for a match.
- **Standard deviation factor**: `1` (default) keeps all pods within one stddev of mean load.
  Increase to `2` to allow higher-loaded pods to still be selected for cache-hit requests.
