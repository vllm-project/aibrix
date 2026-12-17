# Trace analysis

Tools for characterising the traffic shape of LLM-inference request traces, and a reference set of measurements on three public traces.

Use these when you need to choose or defend a workload: which trace exercises cold start, which one has a real diurnal cycle, which one can test scale-to-zero, and at what aggregation window a quoted peak ratio actually holds. The companion `../generator/workload_generator` turns a trace into a replayable `workload.jsonl`; the tools here describe what is in the trace before you replay it.

Nothing here writes to the trace files, and no trace data is stored in this repository.

| Tool | Scope | Output | Dependencies |
|---|---|---|---|
| `analyze_trace.py` | one trace | statistics as JSON on stdout | standard library only |
| `plot_traces.py` | several traces side by side | figures (PNG) and `trace_stats.json` | `numpy`, `matplotlib` |
| `fetch_chutes.py` | slice models/windows from Chutes Parquet | filtered `chutes` CSV (`.csv` / `.csv.gz`) | `duckdb` (optional; `--print-sql` needs none) |

## Supported formats

Detected from the file name and CSV header, so you normally pass only the path:

| Format | Files |
|---|---|
| `burstgpt` | BurstGPT `*.csv` (`Timestamp`, `Request tokens`, `Response tokens`) |
| `azure_llm` | Azure LLM Inference 2023 / 2024 `*.csv` (`TIMESTAMP`, `ContextTokens`, `GeneratedTokens`) |
| `azure_lmm` | Azure LMM Inference 2025 `*.csv.gz` (adds `NumImages`) |
| `alibaba_genai` | Alibaba `cluster-trace-v2026-GenAI` (`gmt_create`) |
| `chutes` | Chutes CSV slices (`started_at`, `it`, `ot`) exported from `harvardMadsys/chutes_metadata` |
| `mooncake_jsonl` | Mooncake `*.jsonl` (`timestamp` in ms, `input_length`, `output_length`) |
| `csv` | anything else, via `--format csv --timestamp-col ... --input-col ... --output-col ...` |

## Getting the traces

The traces are public but large, and they are not in this repository. Download what you need:

```sh
T=~/.cache/aibrix-traces
mkdir -p "$T"

# Azure LLM Inference 2024, conversation subset - 1.1 GB, 27.3 M requests, 7 days.
# A release asset, not a file in the repository tree.
curl -L --fail -o "$T/AzureLLMInferenceTrace_conv_1week.csv" \
  https://github.com/Azure/AzurePublicDataset/releases/download/dataset-llm-2024/AzureLLMInferenceTrace_conv_1week.csv

# BurstGPT - 52 MB, 1.43 M requests, 61 days.
curl -L --fail -o "$T/BurstGPT_1.csv" \
  https://github.com/HPMLL/BurstGPT/releases/download/v1.1/BurstGPT_1.csv

# Mooncake arxiv trace - 4.4 MB, 23.6 k requests, 1 hour.
curl -L --fail -o "$T/mooncake_trace.jsonl" \
  https://raw.githubusercontent.com/kvcache-ai/Mooncake/main/FAST25-release/arxiv-trace/mooncake_trace.jsonl
```

Verify a download by row count rather than by byte size, because `BurstGPT_1.csv` ships with CRLF line endings and a checkout or editor that normalises them changes the file size without changing the data:

| File | Data rows | Bytes as served |
|---|---|---|
| `AzureLLMInferenceTrace_conv_1week.csv` | 27,303,999 | 1,135,195,393 |
| `BurstGPT_1.csv` | 1,429,737 | 52,283,111 (CRLF) |
| `mooncake_trace.jsonl` | 23,608 | 4,446,104 |

Other traces these tools read: Azure LLM 2023 and LMM 2025 under [`AzurePublicDataset`](https://github.com/Azure/AzurePublicDataset), `BurstGPT_without_fails_1.csv` from the BurstGPT v2.0 release, Mooncake's `conversation_trace.jsonl` / `toolagent_trace.jsonl` / `synthetic_trace.jsonl`, Alibaba's `cluster-trace-v2026-GenAI/lora_request_trace.csv`, and per-model CSV slices from Chutes ([`harvardMadsys/chutes_metadata`](https://huggingface.co/datasets/harvardMadsys/chutes_metadata)).

### Slicing Chutes traces

Chutes ships as 45 Parquet shards (~91 GB, 6.12 B requests across 9,174 models) rather than a single-model CSV. Use `fetch_chutes.py` (requires `pip install duckdb`) to inspect models and export a per-model or multi-model slice directly from Hugging Face (or a local mirror via `--source`) into a CSV that `analyze_trace.py` and `plot_traces.py` auto-detect as `chutes`:

```sh
# 1. Inspect top models (or search by substring)
python3 benchmarks/traces/fetch_chutes.py list-models --limit 20
python3 benchmarks/traces/fetch_chutes.py list-models --search DeepSeek

# 2. Export a slice from selected shards (0..44) into a local CSV
python3 benchmarks/traces/fetch_chutes.py extract \
  --model "Qwen/Qwen3-32B" \
  --shards 0-2 \
  --function chat --function chat_stream \
  --out "$T/chutes_qwen3_32b.csv"
```

Chutes timestamps (`started_at`) are normalized starting from `1970-01-01T00:00:00`, preserving relative timing without an absolute calendar/timezone origin (so `analyze_trace.py` and `plot_traces.py` treat them as relative time). Token columns (`it`, `ot`) are stored as floats upstream and rows with null/NaN tokens are dropped by default during `extract` (pass `--include-null-tokens` to retain them). Pass `--print-sql` to inspect the DuckDB query without running it.

## analyze_trace.py

```bash
python benchmarks/traces/analyze_trace.py ~/.cache/aibrix-traces/BurstGPT_1.csv
```

Streams the file, so a 1 GB / 27 M-row CSV needs a few MB of RAM: arrival counts go into a sparse per-bin dict and token values into exact integer histograms. The 1.1 GB Azure file takes about 90 s.

Reports, as one JSON object: span and request count, per-bin arrival-rate quantiles, peak-to-mean and peak-to-trough ratios, the longest quiet stretch, the distribution of the bin-to-bin first difference (how steep the ramps are), the largest rise across one cold-start window, and per-request input/output token quantiles when the trace carries them.

Useful options:

| Option | Meaning |
|---|---|
| `--bin SECONDS` | arrival bin width, default 60 |
| `--cold-start SECONDS` | window for the ramp metric, default 250 |
| `--day-profile` | per-day totals and hour-of-day shape, for picking a replay window |
| `--from-offset S` / `--to-offset S` | analyse one window, in seconds from the first row |
| `--limit N` | stop after N rows, for a quick look at a huge file |
| `--json PATH` | also write the JSON to a file |
| `--quiet-threshold N` | a bin with at most N requests counts as quiet, default 0 |

## plot_traces.py

Each trace is given as `LABEL=PATH`. The label appears in legends and names the output files, so it is the one thing you choose:

```bash
T=~/.cache/aibrix-traces
python benchmarks/traces/plot_traces.py \
  --trace "Azure 2024 conv=$T/AzureLLMInferenceTrace_conv_1week.csv" \
  --trace "BurstGPT=$T/BurstGPT_1.csv" \
  --trace "Mooncake arxiv=$T/mooncake_trace.jsonl" \
  --out-dir /tmp/trace-figures
```

The first pass streams each trace into 10 s arrival bins and exact token histograms, cached as `.npz` under `~/.cache/aibrix-trace-analysis` (a few hundred KB per trace). Later runs read the cache in seconds. The cache key includes the trace file's size and mtime, so editing or swapping a file invalidates its entry instead of silently reusing stale bins; `--refresh` forces a re-read. `--no-plots` writes only `trace_stats.json`.

Figures written to `--out-dir`:

| Figure | Shows |
|---|---|
| `fig01_arrival_aligned_1h` | arrival rate for every trace at one identical span and window — absolute req/s, and each trace divided by its own mean so the shapes are comparable |
| `fig02<n>_<label>_full_span` | one panel per trace over its own full span, at two bin widths chosen from the span |
| `fig03_peak_ratios_vs_window` | peak/mean and peak/p5 as curves against the aggregation window |
| `fig04_first_difference` | distribution of the per-minute first difference, and the largest rise within one cold-start window |
| `fig05_diurnal` | hour-of-day folded arrival rate, and the length of the rising edge |
| `fig06_token_lengths` | input and output token distributions |
| `fig07_burst_trough_structure` | burst duration, inter-burst gap, and trough (low-water) run lengths |

Figures and `trace_stats.json` are generated artifacts and are not committed.

## Reading the numbers

A few conventions decide whether two people's numbers can be compared at all. These tools make each one explicit, and so should any report built on them.

**Always name the window.** "Peak-to-trough 625x" is not a number anyone can reuse. Every peak ratio is a function of the aggregation window, and on a bursty trace it moves by a factor of four across the windows people routinely use: BurstGPT's peak/mean is 130.9x at 10 s and 34.1x at 1 h. Figure 03 is that point drawn. An autoscaler reacting on a 15 s signal and a capacity plan written against hourly averages are looking at different traces.

**Complete bins only, for any ratio.** The last partial bin at each end of a trace is an artefact. Keeping it, Mooncake's 1 h peak/p50 reads 1179x — because its second "hour" contains 20 requests. `trace_stats.json` carries both: `by_window` keeps every bin, `by_window_complete_bins` drops the bins not fully covered by the trace. The reference table below uses complete bins, and a window with too few complete bins is reported as `n/a` rather than as a ratio.

**Say whether you are counting requests or tokens.** Request-rate and token-rate peak ratios differ substantially, and not by a constant factor: BurstGPT's peak bins hold shorter requests, so its token-rate ratios fall off faster with the window than its request-rate ratios. Everything here is request-count unless stated otherwise.

**Say how the window is aligned.** These tools align to absolute time (`floor(ts / w)`). Aligning to the first request instead gives a different measured maximum, because an unaligned window can straddle a burst. The gap is widest when the window is comparable to the burst duration: measured on BurstGPT, any-phase versus aligned maxima differ by 2.1% at 60 s, **7.3% at 300 s**, and 1.7% at 3600 s — 300 s is worst because it sits near that trace's median burst length. Before comparing bin-for-bin with someone else's tool, agree on the alignment.

**Quantiles are nearest-rank.** Rank `ceil(q * n)`, no interpolation, in both tools. The test suite pins this.

**Where `*` marks a ratio, the reference quantile was 0 req/bin** and the ratio is a floor taken against 1, not a measurement.

**Check `skipped_rows` before quoting anything.** A row that cannot be parsed is skipped rather than being made fatal, because one truncated line should not make a 27 M-row trace unusable. Both tools report how many rows that was, and on the three traces above it is 0. A non-zero count means every statistic was computed over a subset, so find out why before using the numbers. `out_of_order_rows` is reported the same way: these traces are sorted by timestamp, and a non-zero count means the file you have is not.

## Reference measurements

Measured with the commands above over each full file, no slicing or filtering. Reproduce with `plot_traces.py --no-plots` and read `trace_stats.json`.

| | Azure LLM 2024 conv | BurstGPT_1 | Mooncake (arxiv) |
|---|---|---|---|
| Requests | 27,303,999 | 1,429,737 | 23,608 |
| Span | 7.000 d | 60.995 d | 1.00 h |
| Mean arrival rate | 45.15 req/s | 0.271 req/s | 6.56 req/s |
| Request-weighted rate (60 s) | 49.22 req/s | 2.57 req/s | 6.61 req/s |
| Burst concentration (weighted / mean) | 1.09 | **9.49** | 1.03 |
| peak/mean @ 10 s | 2.04 | 130.85 | 1.80 |
| peak/mean @ 1 min | 1.89 | 76.79 | 1.17 |
| peak/mean @ 5 min | 1.79 | 66.55 | 1.09 |
| peak/mean @ 1 h | 1.65 | 34.10 | n/a |
| peak/p5 @ 10 s | 3.89 | 355.0* | 2.68 |
| peak/p5 @ 1 min | 3.56 | 1250.0* | 1.47 |
| peak/p5 @ 5 min | 3.33 | 5417.0* | 1.29 |
| peak/p5 @ 1 h | 2.97 | 11114.7 | n/a |
| Zero-request minutes | **0.0%** | **30.7%** | 0.0% |
| Longest trough run | 714 min (but at 2021 req/min) | **253 min at zero** | 3 min |
| First difference p99 @ 60 s | +533 req/min (+19% of p50) | +35 req/min (17.5x p50) | +110 req/min (+28%) |
| Largest 1-min rise | +1114 req/min | +980 req/min | +110 req/min |
| **Largest rise over 240 s** | **+1337 req/min** (0.49x p50) | **+1088 req/min** (544x p50) | +158 req/min (0.40x p50) |
| Largest rise over 250 s (10 s bins) | +335 req/10 s | +354 req/10 s | +55 req/10 s |
| Bursts / median length / median gap | 244 / 2 min / 2 min | 941 / 3 min / 5 min | 6 / 1 min / 7 min |
| Diurnal cycle | **yes, in UTC** | shape present, origin undeclared | no (61 min span) |
| Hourly peak/trough | **3.56** | 33,344 (quietest hour: 1 request) | n/a |
| Hour-of-day fold | 1.78x, trough 22 UTC, peak 14 UTC | 11.7x, but daily totals swing 95x | n/a |
| Rising edge | 16 h for +78% | n/a | n/a |
| Input tokens p50 / p90 / p99 | 928 / 3,830 / 6,683 | 251 / 1,796 / 3,387 | 6,345 / 16,794 / 61,623 |
| Output tokens p50 / p90 / p99 | 41 / 342 / 694 | 34 / 272 / 1,491 | 30 / 507 / 898 |

Azure's token columns are capped upstream (input at 7999, output at 1500), so its tail quantiles are a floor, not a measurement.

### What each trace can and cannot test

**Azure LLM 2024 conv** — the only one of the three with a real, timezone-anchored diurnal cycle, and it never goes idle: its 25th percentile minute still carries 2021 req/min. Good for diurnal scale-down, capacity planning, and steady-state routing at a realistic request-length mix. Its 714-minute "trough" is a busy service at low tide, not an idle one, so it cannot test scale-to-zero. Its diurnal rising edge takes 16 hours to gain 78% — two orders of magnitude slower than a 250 s cold start, so the day curve alone will not stress a cold start either. For that, cut its minute-level burst segments (first difference above p99 = +533 req/min) rather than replaying the day shape.

**BurstGPT_1** — the bursty one, and the only one that can test scale-to-zero: 30.7% of minutes are empty and the longest true zero run is 253 minutes. Its burst dose over a cold-start window (+1088 req/min) is comparable to Azure's in absolute terms but 544x its own median rate, which is what makes it hard. Two cautions. Its timestamps have no absolute origin, so its hour-of-day fold is relative to an undeclared midnight and cannot be read as a timezone. And its daily totals swing 95x (1,576 to 149,520 requests), so the fold is dominated by a handful of large days and is not a stable envelope. Quote its hourly peak/trough of 33,344x only with the note that the quietest hour holds a single request.

**Mooncake (arxiv)** — 61 minutes long and almost flat (peak/mean 1.17 at one minute). It cannot discriminate between autoscaling policies; nothing in it requires scaling. What it does carry is by far the longest requests of the three (input p50 6,345 tokens, p99 61,623), which makes it the right choice for prefix-cache and KV-cache work, and a useful contrast case for request-length sensitivity.

Note that `BurstGPT_1.csv` and `BurstGPT_without_fails_1.csv` are not interchangeable: their peak/mean differs by about 12% at 60 s (76.8 vs 68.5) but only 2% at 3600 s (34.1 vs 34.7), and the direction flips. Do not fold a measurement from one file to the other across windows; measure the file you are using.

## Tests

No trace files are stored in the repository. Each test synthesises a trace with a known arrival pattern and asserts the reported statistics against values derived from that pattern by hand, so a regression in the binning, the quantile definition or the ramp metric fails here instead of silently changing a number in a report.

```bash
python -m unittest discover -s benchmarks/traces/tests -t benchmarks/traces
```

```bash
python -m pytest benchmarks/traces/tests
```

## Datasets, licences and citation

Cite the dataset, not this tooling, when you report numbers from a trace.

| Dataset | Licence | Source | Cite |
|---|---|---|---|
| Azure LLM Inference 2024 | CC BY 4.0 | [AzureLLMInferenceDataset2024](https://github.com/Azure/AzurePublicDataset/blob/master/AzureLLMInferenceDataset2024.md) | Stojkovic et al., *DynamoLLM*, HPCA 2025 (arXiv:2408.00741) |
| Azure LLM Inference 2023 | CC BY 4.0 | [AzureLLMInferenceDataset2023](https://github.com/Azure/AzurePublicDataset/blob/master/AzureLLMInferenceDataset2023.md) | Patel et al., *Splitwise*, ISCA 2024 |
| Azure LMM Inference 2025 | CC BY 4.0 | [AzureLMMInferenceDataset2025](https://github.com/Azure/AzurePublicDataset/blob/master/AzureLMMInferenceDataset2025.md) | Qiu et al., *ModServe*, SoCC 2025 |
| BurstGPT | CC BY 4.0 | [HPMLL/BurstGPT](https://github.com/HPMLL/BurstGPT) | Wang et al., *BurstGPT*, KDD 2025, doi:10.1145/3711896.3737413 |
| Mooncake traces | Apache-2.0 | [kvcache-ai/Mooncake](https://github.com/kvcache-ai/Mooncake/tree/main/FAST25-release) | Qin et al., *Mooncake*, FAST 2025 |
| Alibaba `clusterdata` GenAI 2026 | no licence declared; README states "for study or research purposes" | [alibaba/clusterdata](https://github.com/alibaba/clusterdata) | *Model-as-a-Service in the Wild*, ATC 2026 |
| Chutes Production Trace | CC BY 4.0 | [harvardMadsys/chutes_metadata](https://huggingface.co/datasets/harvardMadsys/chutes_metadata) | Nixon et al., *A Year in LLM Serving: Workload Evolution, Caching and Load-Balancing*, arXiv:2608.13573 (2026) |

Two upstream inconsistencies worth knowing, both resolved in favour of the files:

- The Azure 2023 dataset page says the trace was collected on 11 November 2023, but the timestamps in the file run from 2023-11-16 18:15:46 to 19:14:08 — about one hour.
- The Azure 2024 dataset page gives 10-19 May 2024, which is the union of the `code` and `conv` files. Each file is exactly 7 days: `code` 05-10 to 05-16, `conv` 05-12 to 05-18.
