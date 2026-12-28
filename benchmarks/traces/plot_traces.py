"""Descriptive statistics and figures for LLM-inference arrival traces.

Characterises the traffic shape of one or more request traces: arrival rate over
time, how the measured peak depends on the aggregation window, ramp steepness,
diurnal shape, request-length distributions, and burst/trough run lengths.
Read-only: nothing here writes to the trace files.

Every figure states its aggregation window in the title, because "the peak" is a
function of the window. A peak-to-trough ratio quoted without naming a window is
not a number anyone can reuse; figure 03 makes that point explicit.

Trace formats are auto-detected by `analyze_trace.py`, which this script imports
for timestamp parsing and row reading, so bin assignment is identical between
the two tools. Supported: BurstGPT, Azure LLM Inference 2023/2024, Azure LMM
2025, Alibaba GenAI, Chutes CSV slices, and Mooncake JSONL.

Pipeline
    stage 1  stream each trace once -> 10 s arrival bins + exact token
             histograms, cached as .npz outside the repo (a few hundred KB)
    stage 2  derive every statistic from the cache and draw the figures

The traces are large public datasets and are not in this repository. See
README.md for the download commands.

Usage:
    python plot_traces.py --trace "Azure 2024 conv=/data/azure_conv.csv"

    python plot_traces.py \
        --trace "Azure 2024 conv=/data/AzureLLMInferenceTrace_conv.csv" \
        --trace "BurstGPT=/data/BurstGPT_1.csv" \
        --trace "Mooncake=/data/mooncake_trace.jsonl" \
        --out-dir figures

    python plot_traces.py --trace ... --refresh    # re-read the raw files
    python plot_traces.py --trace ... --no-plots   # statistics only

Outputs <out-dir>/fig*.png and <out-dir>/trace_stats.json. The first pass over a
multi-GB trace takes a few minutes at constant memory; later runs read the cache
in seconds.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import sys
import time
from types import SimpleNamespace

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import analyze_trace as at  # noqa: E402  (timestamp parsing + row readers, unmodified)

CACHE_DEFAULT = os.path.expanduser("~/.cache/aibrix-trace-analysis")

BASE_BIN = 10          # finest arrival bin, seconds
WINDOWS = (10, 60, 300, 3600)
COLD_START_S = 250.0   # replica cold start assumed when measuring reachable ramps
TOKEN_CAP = 1 << 18

PALETTE = ("#1f77b4", "#d62728", "#2ca02c", "#9467bd", "#ff7f0e",
           "#8c564b", "#17becf", "#bcbd22")


# ------------------------------------------------------------ trace specs


def slug(text: str) -> str:
    out = "".join(c if c.isalnum() else "_" for c in text.lower())
    while "__" in out:
        out = out.replace("__", "_")
    return out.strip("_") or "trace"


def make_spec(label: str, path: str, color: str) -> dict:
    """Resolve one trace, detecting its format the way analyze_trace.py does."""
    path = os.path.abspath(os.path.expanduser(path))
    if not os.path.isfile(path):
        raise SystemExit(f"trace file not found: {path}")
    header = None
    if not path.endswith((".jsonl", ".jsonl.gz")):
        with at._open(path) as fh:
            header = fh.readline().rstrip("\r\n")
    fmt = at.detect_format(path, header)
    st = os.stat(path)
    # The cache key tracks the file's identity, so swapping or editing a trace
    # invalidates its cache instead of silently reusing stale bins.
    tag = f"{path}|{st.st_size}|{int(st.st_mtime)}".encode("utf-8")
    key = slug(label)
    return dict(key=key, label=label, short=label, path=path, fmt=fmt,
                color=color, cache_key=f"{key}-{hashlib.sha1(tag).hexdigest()[:10]}")


def parse_trace_arg(arg: str, index: int) -> dict:
    """Parse one --trace LABEL=PATH argument."""
    label, _, path = arg.partition("=")
    label, path = label.strip(), path.strip()
    if not label or not path:
        raise SystemExit(f"--trace expects LABEL=PATH, got {arg!r}")
    return make_spec(label, path, PALETTE[index % len(PALETTE)])


# ------------------------------------------------------------- stage 1: read


def extract(spec: dict) -> dict:
    """Stream one trace into 10 s arrival bins and exact token histograms."""
    path = spec["path"]
    if not os.path.exists(path):
        raise SystemExit(f"missing trace file: {path}")
    args = SimpleNamespace(
        time_unit="ms" if path.endswith((".jsonl", ".jsonl.gz")) else "s",
        time_kind="iso",
        timestamp_col=None, input_col=None, output_col=None,
        from_offset=0.0, to_offset=None, limit=0,
    )
    bins: dict[int, int] = {}
    hin = [0] * TOKEN_CAP
    hout = [0] * TOKEN_CAP
    in_n = in_sum = out_n = out_sum = 0
    n = 0
    t_min, t_max = math.inf, -math.inf
    prev = None
    out_of_order = 0
    max_gap = 0.0
    counters: dict = {}

    t0 = time.time()
    for ts, inp, out in at.iter_rows(path, spec["fmt"], args, counters):
        n += 1
        if ts < t_min:
            t_min = ts
        if ts > t_max:
            t_max = ts
        b = int(ts // BASE_BIN)
        bins[b] = bins.get(b, 0) + 1
        if prev is not None:
            d = ts - prev
            if d < 0:
                out_of_order += 1
            elif d > max_gap:
                max_gap = d
        prev = ts
        if inp is not None and 0 <= inp < TOKEN_CAP:
            hin[inp] += 1
            in_n += 1
            in_sum += inp
        if out is not None and 0 <= out < TOKEN_CAP:
            hout[out] += 1
            out_n += 1
            out_sum += out
    if n == 0:
        raise SystemExit(f"no rows parsed from {path}")

    # Dense 10 s series, element 0 aligned to an absolute hour boundary so that
    # every window in WINDOWS aggregates exactly (360 base bins per hour).
    lo = (min(bins) // 360) * 360
    hi = max(bins)
    length = int(math.ceil((hi - lo + 1) / 360.0) * 360)
    counts = np.zeros(length, dtype=np.int64)
    for b, c in bins.items():
        counts[b - lo] = c

    def trim_hist(h: list[int]) -> np.ndarray:
        top = 0
        for v in range(len(h) - 1, -1, -1):
            if h[v]:
                top = v
                break
        return np.asarray(h[: top + 1], dtype=np.int64)

    return dict(
        key=spec["key"], path=path, fmt=spec["fmt"],
        size_bytes=os.path.getsize(path),
        counts10=counts, base10=np.int64(lo),
        requests=np.int64(n),
        t_min=np.float64(t_min), t_max=np.float64(t_max),
        out_of_order=np.int64(out_of_order),
        skipped=np.int64(counters.get("skipped", 0)),
        max_gap=np.float64(max_gap),
        in_hist=trim_hist(hin), out_hist=trim_hist(hout),
        in_n=np.int64(in_n), in_sum=np.int64(in_sum),
        out_n=np.int64(out_n), out_sum=np.int64(out_sum),
        extract_seconds=np.float64(time.time() - t0),
    )


def load(spec: dict, cache_dir: str, refresh: bool) -> dict:
    os.makedirs(cache_dir, exist_ok=True)
    cf = os.path.join(cache_dir, spec["cache_key"] + ".npz")
    if os.path.exists(cf) and not refresh:
        z = np.load(cf, allow_pickle=False)
        d = {k: z[k] for k in z.files}
        d["key"] = spec["key"]
        d["path"] = spec["path"]
        print(f"  cache  {spec['key']:16s} {cf}")
        return d
    print(f"  read   {spec['key']:16s} {spec['path']} ...", flush=True)
    d = extract(spec)
    np.savez_compressed(cf, **{k: v for k, v in d.items() if not isinstance(v, str)})
    print(f"         {int(d['requests']):,} rows in {float(d['extract_seconds']):.1f} s")
    return d


# ------------------------------------------------------- stage 2: statistics


def nr_q(srt: np.ndarray, q: float):
    """Nearest-rank quantile, identical to analyze_trace.quantiles_of."""
    n = len(srt)
    if n == 0:
        return 0
    return srt[min(n - 1, max(0, math.ceil(q * n) - 1))]


def agg(counts10: np.ndarray, base10: int, width: int):
    """Aggregate 10 s bins to `width` seconds. Returns (series, first_bin_index)."""
    f = width // BASE_BIN
    assert 360 % f == 0, width
    a = counts10.reshape(-1, f).sum(1) if f > 1 else counts10.copy()
    return a, (int(base10) * BASE_BIN) // width


def trim(a: np.ndarray, base: int):
    nz = np.nonzero(a)[0]
    if len(nz) == 0:
        return a, base
    return a[nz[0]: nz[-1] + 1], base + int(nz[0])


def hist_stats(h: np.ndarray, n: int, s: int) -> dict:
    if n == 0:
        return {}
    c = np.cumsum(h)
    out = {"count": int(n), "mean": round(s / n, 2),
           "min": int(np.nonzero(h)[0][0]), "max": int(len(h) - 1)}
    for q in (0.01, 0.05, 0.5, 0.9, 0.99):
        tgt = max(1, math.ceil(q * n))
        out[f"p{q * 100:g}"] = int(np.searchsorted(c, tgt, side="left"))
    return out


def window_stats(a: np.ndarray, width: int) -> dict:
    """Arrival-rate statistics for one aggregation window."""
    n = int(a.sum())
    srt = np.sort(a)
    nb = len(a)
    p = {f"p{q * 100:g}": int(nr_q(srt, q)) for q in (0.01, 0.05, 0.5, 0.9, 0.99)}
    mx = int(srt[-1])
    mn = int(srt[0])
    nzmin = int(next((v for v in srt if v > 0), 0))
    p50 = p["p50"] or 1
    mean = n / nb
    return dict(
        window_s=width, bins=nb, requests=n,
        mean=round(mean, 4),
        # None, not 0.0: with no requests there is no "rate the average
        # request sees", and 0.0 would read as a measured zero.
        request_weighted_mean=(round(float((a.astype(float) ** 2).sum()) / n, 2)
                               if n else None),
        max=mx, min=mn, min_nonzero=nzmin, **p,
        peak_over_mean=round(mx / mean, 3) if mean else None,
        peak_over_p50=round(mx / p50, 3),
        peak_over_p5=round(mx / (p["p5"] or 1), 3),
        peak_over_min_nonzero=round(mx / (nzmin or 1), 3),
        zero_bins=int((a == 0).sum()),
        zero_bin_fraction=round(float((a == 0).mean()), 5),
    )


def longest_run(a: np.ndarray, thr) -> int:
    best = cur = 0
    for v in a <= thr:
        cur = cur + 1 if v else 0
        if cur > best:
            best = cur
    return best


def runs(mask: np.ndarray) -> list[int]:
    """Lengths of maximal True runs."""
    out = []
    cur = 0
    for v in mask:
        if v:
            cur += 1
        elif cur:
            out.append(cur)
            cur = 0
    if cur:
        out.append(cur)
    return out


def diff_stats(a: np.ndarray, width: int) -> dict:
    d = np.diff(a.astype(np.int64))
    if len(d) == 0:
        return {}
    srt = np.sort(d)
    p50 = window_stats(a, width)["p50"] or 1
    res = {f"p{q * 100:g}": int(nr_q(srt, q)) for q in (0.01, 0.05, 0.5, 0.9, 0.99)}
    res.update(max_rise=int(srt[-1]), max_fall=int(srt[0]),
               mean_abs=round(float(np.abs(d).mean()), 2),
               p99_over_p50_rate=round(int(nr_q(srt, 0.99)) / p50, 3))
    return res


def ramp(a: np.ndarray, width: int, cold_start: float) -> dict:
    w = max(1, int(round(cold_start / width)))
    out = {"cold_start_s": cold_start, "window_bins": w, "window_s": w * width}
    if len(a) > w:
        d = a[w:].astype(np.int64) - a[:-w].astype(np.int64)
        p50 = window_stats(a, width)["p50"] or 1
        out["max_rise"] = int(d.max())
        out["max_fall"] = int(d.min())
        out["max_rise_over_p50_rate"] = round(int(d.max()) / p50, 3)
    return out


def complete_window(counts10: np.ndarray, base10: int, width: int,
                    t_min: float, t_max: float):
    """Aggregate to `width`, keeping only bins fully covered by [t_min, t_max].

    `agg` and analyze_trace.py keep the partial first and last bin, which is
    harmless at 60 s on a 7-day trace but produces pure artefacts on a
    61-minute trace at a 1 h window: the trailing bin holding a handful of
    requests becomes the measured trough. Any ratio should therefore come from
    this variant, which is what fig 03 and `by_window_complete_bins` use.
    """
    a, base = agg(counts10, base10, width)
    keep = [i for i in range(len(a))
            if (base + i) * width >= t_min and (base + i + 1) * width <= t_max]
    if not keep:
        return np.asarray([], dtype=a.dtype), base
    return a[keep[0]: keep[-1] + 1], base + keep[0]


def compute(d: dict, spec: dict) -> dict:
    counts10, base10 = d["counts10"], int(d["base10"])
    n = int(d["requests"])
    dur = float(d["t_max"]) - float(d["t_min"])
    res = dict(
        key=spec["key"], label=spec["label"],
        # Only the basename: the statistics are shareable, local paths are not.
        file=os.path.basename(str(d["path"])),
        size_bytes=int(d["size_bytes"]), format=spec["fmt"],
        requests=n, duration_seconds=round(dur, 3),
        duration_hours=round(dur / 3600, 3), duration_days=round(dur / 86400, 3),
        mean_rps=round(n / dur, 4) if dur > 0 else None,
        # Same heuristic analyze_trace.py uses: a first timestamp past 1e8
        # is a real epoch, anything smaller is an offset from an unknown origin.
        absolute_time=bool(float(d["t_min"]) > 1e8),
        out_of_order_rows=int(d["out_of_order"]),
        # .get: a cache written before this field existed is still usable.
        skipped_rows=int(d.get("skipped", 0)),
        max_interarrival_gap_s=round(float(d["max_gap"]), 3),
        by_window={}, first_difference={}, cold_start_ramp={},
    )
    series = {}
    res["by_window_complete_bins"] = {}
    for w in WINDOWS:
        a, base = trim(*agg(counts10, base10, w))
        series[w] = (a, base)
        res["by_window"][str(w)] = window_stats(a, w)
        res["first_difference"][str(w)] = diff_stats(a, w)
        res["cold_start_ramp"][str(w)] = ramp(a, w, COLD_START_S)
        ac, _ = complete_window(counts10, base10, w,
                               float(d["t_min"]), float(d["t_max"]))
        res["by_window_complete_bins"][str(w)] = (
            window_stats(ac, w) if len(ac) else {"window_s": w, "bins": 0})

    a60, _ = series[60]
    res["quiet"] = {
        "threshold_bins_60s": {
            "zero": longest_run(a60, 0),
            "le_p5": longest_run(a60, res["by_window"]["60"]["p5"]),
            "le_p10": longest_run(a60, int(nr_q(np.sort(a60), 0.10))),
            "le_p25": longest_run(a60, int(nr_q(np.sort(a60), 0.25))),
        }
    }
    res["quiet"]["longest_zero_minutes"] = res["quiet"]["threshold_bins_60s"]["zero"]

    # burst / trough structure at 60 s, thresholds from the trace's own quantiles
    hw = res["by_window"]["60"]["p90"]
    lw = int(nr_q(np.sort(a60), 0.25))
    bmask = a60 > hw
    tmask = a60 <= lw
    bl = runs(bmask)
    tl = runs(tmask)
    idx = np.nonzero(bmask)[0]
    gaps = []
    if len(idx):
        edges = np.nonzero(np.diff(idx) > 1)[0]
        starts = np.concatenate(([idx[0]], idx[edges + 1]))
        ends = np.concatenate((idx[edges], [idx[-1]]))
        gaps = (starts[1:] - ends[:-1] - 1).tolist()
    res["structure_60s"] = {
        "high_water_req_per_min": hw, "low_water_req_per_min": lw,
        "burst_count": len(bl),
        "burst_minutes": {"mean": round(float(np.mean(bl)), 2) if bl else 0,
                          "p50": int(nr_q(np.sort(np.array(bl)), 0.5)) if bl else 0,
                          "p90": int(nr_q(np.sort(np.array(bl)), 0.9)) if bl else 0,
                          "max": int(max(bl)) if bl else 0},
        "burst_gap_minutes": {"mean": round(float(np.mean(gaps)), 2) if gaps else 0,
                              "p50": int(nr_q(np.sort(np.array(gaps)), 0.5)) if gaps else 0,
                              "p90": int(nr_q(np.sort(np.array(gaps)), 0.9)) if gaps else 0,
                              "max": int(max(gaps)) if gaps else 0},
        "trough_count": len(tl),
        "trough_minutes": {"mean": round(float(np.mean(tl)), 2) if tl else 0,
                           "p50": int(nr_q(np.sort(np.array(tl)), 0.5)) if tl else 0,
                           "p90": int(nr_q(np.sort(np.array(tl)), 0.9)) if tl else 0,
                           "max": int(max(tl)) if tl else 0},
        "_runs": {"burst": bl, "gap": gaps, "trough": tl},
    }

    # diurnal shape from hourly bins; hour index 0 of the array is an absolute
    # hour boundary (UTC for Azure; unknown origin for BurstGPT/Mooncake)
    ah, bh = agg(counts10, base10, 3600)
    hod = np.zeros(24)
    cnt = np.zeros(24)
    for i, v in enumerate(ah):
        h = (bh + i) % 24
        hod[h] += v
        cnt[h] += 1
    with np.errstate(invalid="ignore"):
        hod_mean = np.where(cnt > 0, hod / np.maximum(cnt, 1), np.nan)
    hv = np.sort(ah[ah > 0]) if (ah > 0).any() else np.array([0])
    res["diurnal"] = {
        "hour_of_day_mean_req_per_hour": [round(float(x), 1) for x in hod_mean],
        "hours_covered": int(len(ah)),
        "hourly_min": int(hv[0]), "hourly_max": int(hv[-1]),
        "hourly_p50": int(nr_q(hv, 0.5)),
        "hourly_peak_over_trough": round(float(hv[-1] / (hv[0] or 1)), 2),
        "peak_hour": int(np.nanargmax(hod_mean)), "trough_hour": int(np.nanargmin(hod_mean)),
    }
    if len(ah) >= 48:
        ad = agg(counts10, base10, 3600)[0]
        days = len(ad) // 24
        res["diurnal"]["requests_per_day"] = [int(ad[i * 24:(i + 1) * 24].sum()) for i in range(days)]

    res["input_tokens"] = hist_stats(d["in_hist"], int(d["in_n"]), int(d["in_sum"]))
    res["output_tokens"] = hist_stats(d["out_hist"], int(d["out_n"]), int(d["out_sum"]))
    res["burstiness"] = {
        "request_weighted_over_arithmetic_60s": round(
            res["by_window"]["60"]["request_weighted_mean"] / res["by_window"]["60"]["mean"], 3),
        "request_weighted_rps": round(res["by_window"]["60"]["request_weighted_mean"] / 60, 3),
    }
    res["_series"] = series
    return res


# ----------------------------------------------------------------- plotting


def _mpl():
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams.update({
        "figure.dpi": 130, "savefig.dpi": 130, "font.size": 9,
        "axes.grid": True, "grid.alpha": 0.25, "axes.titlesize": 10,
        "legend.frameon": False, "figure.autolayout": False,
    })
    return plt


def ecdf(vals: np.ndarray):
    v = np.sort(np.asarray(vals, dtype=float))
    return v, np.arange(1, len(v) + 1) / len(v)


def hist_ecdf(h: np.ndarray):
    x = np.nonzero(h)[0]
    y = np.cumsum(h[x]) / h.sum()
    return x, y


def pick_hours(d: dict, s: dict):
    ah, base = agg(d["counts10"], int(d["base10"]), 3600)
    ah, base = trim(ah, base)
    tot = ah.astype(float)
    med = np.argsort(np.abs(tot - np.median(tot[tot > 0])))[0]
    a10, b10 = trim(*agg(d["counts10"], int(d["base10"]), 10))
    peak10 = int(np.argmax(a10))
    peak_hour = ((b10 + peak10) * 10) // 3600 - base
    return int(med), int(max(0, min(len(ah) - 1, peak_hour))), base


def slice_hour(d: dict, hour_idx_rel: int, base_hour: int) -> np.ndarray:
    """360 ten-second bins of the given hour (index relative to the trimmed start)."""
    abs_hour = base_hour + hour_idx_rel
    start10 = abs_hour * 360 - int(d["base10"])
    c = d["counts10"]
    if start10 < 0 or start10 + 360 > len(c):
        start10 = max(0, min(len(c) - 360, start10))
    return c[start10:start10 + 360]


def fig01(data, stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(2, 2, figsize=(11, 6.4))
    for row, which in enumerate(("median", "peak")):
        for col, mode in enumerate(("abs", "norm")):
            ax = axes[row][col]
            for sp in specs:
                k = sp["key"]
                d, s = data[k], stats[k]
                med, pk, base = pick_hours(d, s)
                h = slice_hour(d, med if which == "median" else pk, base)
                rate = h / 10.0
                x = np.arange(360) * 10 / 60.0
                y = rate if mode == "abs" else rate / s["mean_rps"]
                ax.step(x, y, where="post", lw=1.0, color=sp["color"],
                        label=f"{sp['label']} (mean {s['mean_rps']:.3g} req/s)")
            ax.set_xlim(0, 60)
            ax.set_xlabel("minutes into the hour")
            if mode == "abs":
                ax.set_yscale("log")
                ax.set_ylabel("arrival rate (req/s, log)")
            else:
                ax.set_yscale("symlog", linthresh=0.5)
                ax.set_ylabel("rate / own full-trace mean (symlog)")
                ax.set_ylim(bottom=0)
                ax.axhline(1.0, color="k", lw=0.7, ls=":")
            ax.set_title(f"{'Median-volume' if which == 'median' else 'Peak'} hour "
                         f"- {'absolute' if mode == 'abs' else 'normalised to own mean'}")

    hs, ls_ = axes[0][0].get_legend_handles_labels()
    fig.legend(hs, ls_, loc="upper center", ncol=len(specs), fontsize=7.5,
               bbox_to_anchor=(0.5, 0.925))
    fig.suptitle("Fig 01  Arrival rate, same span (1 h) and same window (10 s bins)\n"
                 "left: absolute req/s, log scale   right: each trace divided by its own mean rate",
                 fontsize=10)
    fig.tight_layout(rect=(0, 0, 1, 0.88))
    fig.savefig(os.path.join(out, "fig01_arrival_aligned_1h.png"))
    plt.close(fig)


def fig02(data, stats, specs, out):
    plt = _mpl()
    for idx, sp in enumerate(specs):
        k = sp["key"]
        d, s = data[k], stats[k]
        dur = float(s["duration_seconds"])
        # Two bin widths per trace: one fine enough to show the structure, one
        # coarse enough to read the envelope. Picked from the span so that a
        # one-hour trace and a two-month trace both get a readable step count.
        if dur <= 2 * 3600:
            wfine, wcoarse = BASE_BIN, 60
        elif dur <= 2 * 86400:
            wfine, wcoarse = 60, 3600
        else:
            wfine, wcoarse = 300, 3600
        if dur >= 2 * 86400:
            span = f"{dur / 86400:.0f} days"
        elif dur >= 2 * 3600:
            span = f"{dur / 3600:.1f} hours"
        else:
            span = f"{dur / 60:.0f} minutes"
        span += " (UTC)" if s["absolute_time"] else " (relative time, no absolute origin)"
        fname = f"fig02{chr(ord('a') + idx)}_{k}_full_span.png"
        fig, ax = plt.subplots(figsize=(11, 3.6))
        for w, alpha, lw, lab in ((wfine, 0.45, 0.6, f"{wfine} s bins"),
                                  (wcoarse, 1.0, 1.1, f"{wcoarse} s bins")):
            a, base = trim(*agg(d["counts10"], int(d["base10"]), w))
            t = (np.arange(len(a)) * w) / 3600.0
            ax.step(t, a / float(w), where="post", lw=lw, alpha=alpha,
                    color=sp["color"] if w == wcoarse else "gray", label=lab)
        ax.axhline(s["mean_rps"], color="k", ls="--", lw=0.8,
                   label=f"mean {s['mean_rps']:.3g} req/s")
        ax.set_xlabel("hours from first request")
        ax.set_ylabel("arrival rate (req/s)")
        w60 = s["by_window"]["60"]
        ax.set_title(f"Fig 02  {sp['label']} - full span, {span}\n"
                     f"{s['requests']:,} requests | mean {s['mean_rps']:.3g} req/s | "
                     f"60 s window: peak/p50 {w60['peak_over_p50']:.2f}x, "
                     f"peak/p5 {w60['peak_over_p5']:.2f}x, "
                     f"zero-minutes {w60['zero_bin_fraction'] * 100:.1f}%")
        ax.legend(fontsize=8)
        ax.set_xlim(0, (s["duration_seconds"]) / 3600.0)
        fig.tight_layout()
        fig.savefig(os.path.join(out, fname))
        plt.close(fig)


def fig03(stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(1, 3, figsize=(12, 4.0))
    metrics = [("peak_over_mean", "peak / mean"),
               ("peak_over_p50", "peak / p50  (peak-to-trough, p50 ref)"),
               ("peak_over_p5", "peak / p5  (peak-to-trough, p5 ref)")]
    degenerate = False
    for ax, (m, title) in zip(axes, metrics):
        for sp in specs:
            s = stats[sp["key"]]
            xs, ys, flag = [], [], []
            for w in WINDOWS:
                b = s["by_window_complete_bins"][str(w)]
                if b.get("bins", 0) < 8:
                    continue
                ref = {"peak_over_mean": b.get("mean"), "peak_over_p50": b.get("p50"),
                       "peak_over_p5": b.get("p5")}[m]
                xs.append(w)
                ys.append(b[m])
                flag.append(not ref)
            ax.plot(xs, ys, "o-", color=sp["color"], lw=1.4, ms=4, label=sp["label"])
            for x, y, f in zip(xs, ys, flag):
                if f:
                    degenerate = True
                    ax.plot([x], [y], "o", ms=9, mfc="none", mec=sp["color"], mew=1.2)
                ax.annotate(f"{y:.2f}" + ("*" if f else ""), (x, y),
                            textcoords="offset points", xytext=(0, 6), fontsize=6.5,
                            ha="center", color=sp["color"])
        ax.set_xscale("log")
        ax.set_yscale("log")
        ax.set_xticks(WINDOWS)
        ax.set_xticklabels(["10 s", "1 min", "5 min", "1 h"])
        ax.set_xlabel("aggregation window")
        ax.set_ylabel("ratio (log)")
        ax.set_title(title)
    axes[0].legend(fontsize=7.5, loc="upper right")
    note = []
    for sp in specs:
        s = stats[sp["key"]]
        w = s["by_window"]["60"]
        note.append(f"{sp['short']}: 1-min peak/min_nonzero = {w['peak_over_min_nonzero']:.3g}x")
    sub = ("Fig 03  Peak-to-mean and peak-to-trough as a function of the aggregation window\n"
           "unit: REQUESTS per bin (a token-rate version of these ratios differs by ~2x on BurstGPT)\n"
           "complete bins only (partial first/last bin dropped); windows with < 8 complete bins omitted\n"
           + ";  ".join(note))
    if degenerate:
        sub += "\n* hollow marker: the reference quantile is 0 req/bin, so the ratio is taken against 1 - a floor artefact, not a measured range"
    fig.suptitle(sub, fontsize=8.5)
    fig.tight_layout(rect=(0, 0, 1, 0.83))
    fig.savefig(os.path.join(out, "fig03_peak_ratios_vs_window.png"))
    plt.close(fig)


def fig04(stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(1, 3, figsize=(13, 4.2))

    ax = axes[0]
    for sp in specs:
        s = stats[sp["key"]]
        a, _ = s["_series"][60]
        d = np.diff(a.astype(float))
        p50 = s["by_window"]["60"]["p50"] or 1
        x, y = ecdf(d / p50)
        ax.plot(x, y, lw=1.3, color=sp["color"], label=sp["label"])
    ax.set_xscale("symlog", linthresh=0.05)
    ax.axvline(0, color="k", lw=0.7, ls=":")
    ax.set_xlabel("1-min first difference / own p50 rate")
    ax.set_ylabel("ECDF")
    ax.set_title("Per-minute change in arrival count\n(window: 60 s bins; x normalised by own p50)")
    ax.legend(fontsize=7.5, loc="upper left")

    ax = axes[1]
    for sp in specs:
        s = stats[sp["key"]]
        a, _ = s["_series"][60]
        d = np.sort(np.diff(a.astype(float)))
        x, y = ecdf(d)
        ax.plot(x, y, lw=1.3, color=sp["color"], label=sp["label"])
        for q, mk in ((0.5, "o"), (0.9, "s"), (0.99, "^")):
            ax.plot([nr_q(d, q)], [q], mk, ms=4, color=sp["color"])
        v99 = nr_q(d, 0.99)
        ax.annotate(f"{sp['short']} p99 = {v99:+.0f}", (v99, 0.99),
                    textcoords="offset points",
                    xytext=(6, -6 - 11 * specs.index(sp)), fontsize=7, color=sp["color"])
    ax.set_xscale("symlog", linthresh=10)
    ax.set_xlabel("1-min first difference (req/min)")
    ax.set_ylabel("ECDF")
    ax.set_title("Same, in absolute req/min\n(markers: p50 / p90 / p99)")

    ax = axes[2]
    labels, v250_10, v240_60 = [], [], []
    for sp in specs:
        s = stats[sp["key"]]
        labels.append(sp["short"])
        r10 = s["cold_start_ramp"]["10"]
        r60 = s["cold_start_ramp"]["60"]
        p50_10 = s["by_window"]["10"]["p50"] or 1
        p50_60 = s["by_window"]["60"]["p50"] or 1
        v250_10.append(r10.get("max_rise", 0) / p50_10)
        v240_60.append(r60.get("max_rise", 0) / p50_60)
    xi = np.arange(len(labels))
    b1 = ax.bar(xi - 0.2, v240_60, 0.38, label="240 s window, 60 s bins", color="#4c72b0")
    b2 = ax.bar(xi + 0.2, v250_10, 0.38, label="250 s window, 10 s bins", color="#dd8452")
    for sp, r1, r2 in zip(specs, b1, b2):
        s = stats[sp["key"]]
        ax.annotate(f"+{s['cold_start_ramp']['60'].get('max_rise', 0):,}\nreq/min",
                    (r1.get_x() + r1.get_width() / 2, r1.get_height()),
                    textcoords="offset points", xytext=(0, 3), fontsize=6.5, ha="center")
        ax.annotate(f"+{s['cold_start_ramp']['10'].get('max_rise', 0):,}\nreq/10s",
                    (r2.get_x() + r2.get_width() / 2, r2.get_height()),
                    textcoords="offset points", xytext=(0, 3), fontsize=6.5, ha="center")
    ax.set_yscale("log")
    ax.set_ylim(top=max(max(v240_60), max(v250_10)) * 12)
    ax.set_xticks(xi)
    ax.set_xticklabels(labels)
    ax.set_ylabel("max rise over one cold start / own p50 rate")
    ax.set_title(f"Worst demand growth inside one {COLD_START_S:.0f} s cold start\n"
                 "(ratio to the trace's own p50 rate at that window)")
    ax.legend(fontsize=7, loc="upper left")

    fig.suptitle("Fig 04  First-difference distribution and cold-start ramp - "
                 "can the trace actually stress a 250 s cold start?", fontsize=10)
    fig.tight_layout(rect=(0, 0, 1, 0.91))
    fig.savefig(os.path.join(out, "fig04_first_difference.png"))
    plt.close(fig)


def fig05(data, stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(1, 3, figsize=(13, 4.0))

    ax = axes[0]
    for sp in specs:
        s = stats[sp["key"]]
        if s["diurnal"]["hours_covered"] < 24:
            continue
        v = np.array(s["diurnal"]["hour_of_day_mean_req_per_hour"], dtype=float)
        lab = sp["label"] + (" (UTC)" if stats[sp["key"]]["absolute_time"] else " (relative hour, origin unknown)")
        ax.plot(np.arange(24), v / np.nanmax(v), "o-", ms=3, lw=1.3, color=sp["color"], label=lab)
    ax.set_xticks(range(0, 24, 2))
    ax.set_xlabel("hour of day")
    ax.set_ylabel("mean req/h, normalised to own max")
    ax.set_title("Hour-of-day fold\n(1 h bins, averaged over all days)", fontsize=9)
    ax.legend(fontsize=7)
    ax.set_ylim(0, 1.08)

    ax = axes[1]
    dk = next((sp["key"] for sp in specs
               if stats[sp["key"]]["diurnal"]["hours_covered"] >= 48
                 and stats[sp["key"]]["absolute_time"]), None)
    if dk is None:
        ax.set_axis_off()
        ax.set_title("no trace with absolute timestamps and >= 48 h selected")
    else:
      s = stats[dk]
      a, base = trim(*agg(data[dk]["counts10"], int(data[dk]["base10"]), 3600))
      ax.plot(np.arange(len(a)) / 24.0, a / 3600.0, lw=1.0, color="#1f77b4")
      hod = np.array(s["diurnal"]["hour_of_day_mean_req_per_hour"])
      th, ph = int(np.argmin(hod)), int(np.argmax(hod))
      for d_ in range(len(a) // 24 + 1):
          for h, c in ((th, "#999999"), (ph, "#cc3311")):
              x = (d_ * 24 + h) / 24.0
              if x <= len(a) / 24.0:
                  ax.axvline(x, color=c, lw=0.6, ls=":")
      ax.set_xlabel("days from first request")
      ax.set_ylabel("arrival rate (req/s)")
      # Rising edge measured from the folded minimum to the folded maximum:
      # how long the day curve alone takes to gain that much, which is what an
      # autoscaler following the diurnal shape would have to track.
      ax.set_title(f"{s['label']}, hourly rate, {len(a) / 24:.0f} days\n"
                   f"rising edge {(ph - th) % 24} h / "
                   f"+{(hod[ph] / hod[th] - 1) * 100:.0f}% "
                   f"(fold min hour {th:02d} -> peak hour {ph:02d})", fontsize=9)

    ax = axes[2]
    for sp in specs:
        s = stats[sp["key"]]
        rpd = s["diurnal"].get("requests_per_day")
        if not rpd or len(rpd) < 2:
            continue
        v = np.array(rpd, dtype=float)
        ax.plot(np.arange(1, len(v) + 1), v / v.mean(), "o-", ms=3, lw=1.1,
                color=sp["color"], label=f"{sp['label']} ({len(v)} full days)")
    ax.axhline(1.0, color="k", lw=0.7, ls=":")
    ax.set_xlabel("day index (full 24 h days only)")
    ax.set_ylabel("daily total / mean day")
    ax.set_title("Day-to-day variation\n(24 h bins)", fontsize=9)
    ax.legend(fontsize=7)

    fig.suptitle("Fig 05  Diurnal structure - is there a day/night shape, and how long is the rising edge?",
                 fontsize=10)
    fig.tight_layout(rect=(0, 0, 1, 0.9), w_pad=2.2)
    fig.savefig(os.path.join(out, "fig05_diurnal.png"))
    plt.close(fig)


def fig06(data, stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(1, 3, figsize=(13, 4.0))
    for ax, fld, name in ((axes[0], "in_hist", "input (prompt) tokens"),
                          (axes[1], "out_hist", "output (generated) tokens")):
        for sp in specs:
            k = sp["key"]
            h = data[k][fld]
            if h.sum() == 0:
                continue
            x, y = hist_ecdf(h)
            ax.plot(np.maximum(x, 1), y, lw=1.3, color=sp["color"], label=sp["label"])
            st = stats[k]["input_tokens" if fld == "in_hist" else "output_tokens"]
            for q in (0.5, 0.9, 0.99):
                ax.plot([max(st[f"p{q * 100:g}"], 1)], [q], "o", ms=3, color=sp["color"])
        ax.set_xscale("log")
        ax.set_xlabel(f"{name} per request (log)")
        ax.set_ylabel("ECDF")
        ax.set_title(f"{name}\n(per-request values, markers at p50/p90/p99)")
    axes[0].legend(fontsize=7, loc="lower right")
    axes[0].annotate("Azure input capped at 7999\n(upstream redaction)", (7999, 0.55),
                     xytext=(900, 0.25), fontsize=6.5, color="#1f77b4",
                     arrowprops=dict(arrowstyle="->", color="#1f77b4", lw=0.7))
    axes[1].annotate("Azure output capped at 1500", (1500, 0.98), xytext=(90, 0.75),
                     fontsize=6.5, color="#1f77b4",
                     arrowprops=dict(arrowstyle="->", color="#1f77b4", lw=0.7))

    ax = axes[2]
    xi = np.arange(len(specs))
    ratio, labels = [], []
    for sp in specs:
        st = stats[sp["key"]]
        i50 = st["input_tokens"].get("p50", 0)
        o50 = st["output_tokens"].get("p50", 0)
        ratio.append(i50 / max(o50, 1))
        labels.append(sp["short"])
    bars = ax.bar(xi, ratio, 0.5, color=[sp["color"] for sp in specs])
    for sp, b in zip(specs, bars):
        st = stats[sp["key"]]
        ax.annotate(f"in p50 {st['input_tokens'].get('p50', 0):,}\nout p50 {st['output_tokens'].get('p50', 0):,}",
                    (b.get_x() + b.get_width() / 2, b.get_height()),
                    textcoords="offset points", xytext=(0, 3), fontsize=6.5, ha="center")
    ax.set_xticks(xi)
    ax.set_xticklabels(labels)
    ax.set_ylim(top=max(ratio) * 1.22)
    ax.set_ylabel("p50 input / p50 output tokens")
    ax.set_title("Prefill-vs-decode mix (p50 ratio)\ndrives SLO capacity vs saturation throughput")

    fig.suptitle("Fig 06  Per-request token length distributions (all three traces carry them)", fontsize=10)
    fig.tight_layout(rect=(0, 0, 1, 0.9))
    fig.savefig(os.path.join(out, "fig06_token_lengths.png"))
    plt.close(fig)


def fig07(stats, specs, out):
    plt = _mpl()
    fig, axes = plt.subplots(2, 2, figsize=(11, 7.0))

    panels = [(axes[0][0], "burst", "burst duration (min)",
               "Burst duration\nrun of 1-min bins above own p90"),
              (axes[0][1], "gap", "gap between bursts (min)",
               "Gap between bursts\n1-min bins at or below own p90"),
              (axes[1][0], "trough", "trough duration (min)",
               "Trough duration\nrun of 1-min bins at or below own p25")]
    for ax, fld, xl, title in panels:
        for sp in specs:
            s = stats[sp["key"]]
            v = s["structure_60s"]["_runs"][fld]
            if not v:
                continue
            x, y = ecdf(np.array(v, dtype=float))
            ax.step(np.maximum(x, 0.9), y, where="post", lw=1.3, color=sp["color"],
                    label=f"{sp['label']} (n={len(v)}, max {max(v)} min)")
        ax.set_xscale("log")
        ax.set_xlabel(xl)
        ax.set_ylabel("ECDF")
        ax.set_title(title + "   (window: 60 s bins)")
        ax.legend(fontsize=7, loc="lower right")

    ax = axes[1][1]
    thr = ["zero", "le_p5", "le_p10", "le_p25"]
    tl = ["= 0 req/min", "<= own p5", "<= own p10", "<= own p25"]
    xi = np.arange(len(thr))
    wdt = 0.8 / len(specs)
    for i, sp in enumerate(specs):
        s = stats[sp["key"]]
        v = [max(s["quiet"]["threshold_bins_60s"][t], 0.3) for t in thr]
        b = ax.bar(xi + (i - (len(specs) - 1) / 2) * wdt, v, wdt * 0.92,
                   color=sp["color"], label=sp["label"])
        for r, t in zip(b, thr):
            ax.annotate(f"{s['quiet']['threshold_bins_60s'][t]}",
                        (r.get_x() + r.get_width() / 2, r.get_height()),
                        textcoords="offset points", xytext=(0, 2), fontsize=6.5, ha="center")
    ax.set_yscale("log")
    ax.set_ylim(0.2, max(max(s["quiet"]["threshold_bins_60s"].values())
                         for s in (stats[sp["key"]] for sp in specs)) * 14)
    ax.set_xticks(xi)
    ax.set_xticklabels(tl, fontsize=8)
    ax.set_ylabel("longest continuous run (minutes, log)")
    ax.set_title("Longest low-water stretch vs low-water definition   (window: 60 s bins)\n"
                 "the numerator in a scale-to-zero / scale-down criterion")
    ax.legend(fontsize=7)

    fig.suptitle("Fig 07  Burst and trough structure at 1-minute resolution\n"
                 "thresholds are each trace's own quantiles, so the shapes are comparable "
                 "even though the rates differ by 170x", fontsize=10)
    fig.tight_layout(rect=(0, 0, 1, 0.91))
    fig.savefig(os.path.join(out, "fig07_burst_trough_structure.png"))
    plt.close(fig)



# --------------------------------------------------------------------- main


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--trace", action="append", default=[], metavar="LABEL=PATH",
                   help="a trace to include; repeat the flag for each trace. The "
                        "label appears in figure legends and names output files.")
    p.add_argument("--out-dir", default="figures",
                   help="where to write the figures and trace_stats.json "
                        "(default: ./figures)")
    p.add_argument("--cache-dir", default=CACHE_DEFAULT,
                   help=f"where to keep the extracted arrival bins "
                        f"(default: {CACHE_DEFAULT})")
    p.add_argument("--refresh", action="store_true",
                   help="re-read the raw trace files instead of using the cache")
    p.add_argument("--no-plots", action="store_true",
                   help="write trace_stats.json only, no figures")
    a = p.parse_args()

    if not a.trace:
        p.error('at least one --trace is required, e.g. --trace "BurstGPT=/data/BurstGPT_1.csv"')
    specs = [parse_trace_arg(t, i) for i, t in enumerate(a.trace)]
    keys = [sp["key"] for sp in specs]
    dupes = sorted({k for k in keys if keys.count(k) > 1})
    if dupes:
        raise SystemExit(f"--trace labels must stay distinct once slugged; collides: {dupes}")
    os.makedirs(a.out_dir, exist_ok=True)

    print("stage 1: arrival bins + token histograms")
    data = {sp["key"]: load(sp, a.cache_dir, a.refresh) for sp in specs}
    print("stage 2: statistics")
    stats = {sp["key"]: compute(data[sp["key"]], sp) for sp in specs}

    if not a.no_plots:
        print("stage 3: figures")
        fig01(data, stats, specs, a.out_dir)
        fig02(data, stats, specs, a.out_dir)
        fig03(stats, specs, a.out_dir)
        fig04(stats, specs, a.out_dir)
        fig05(data, stats, specs, a.out_dir)
        fig06(data, stats, specs, a.out_dir)
        fig07(stats, specs, a.out_dir)
        for f in sorted(os.listdir(a.out_dir)):
            if f.endswith(".png"):
                print(f"  {os.path.join(a.out_dir, f)}")

    dump = {k: {kk: vv for kk, vv in v.items() if not kk.startswith("_")}
            for k, v in stats.items()}
    for k in dump:
        st = dump[k].get("structure_60s")
        if st:
            dump[k]["structure_60s"] = {kk: vv for kk, vv in st.items() if kk != "_runs"}
    out = {
        "generated_by": "plot_traces.py",
        "generated_at": time.strftime("%Y-%m-%dT%H:%M:%S"),
        "base_bin_seconds": BASE_BIN,
        "windows_seconds": list(WINDOWS),
        "cold_start_seconds": COLD_START_S,
        "traces": dump,
    }
    jp = os.path.join(a.out_dir, "trace_stats.json")
    with open(jp, "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2, ensure_ascii=False)
    print(f"\nwrote {jp}")


if __name__ == "__main__":
    main()
