#!/usr/bin/env python3
"""Autoscaling-oriented statistics for an LLM request-arrival trace.

Reads one trace file and reports the properties that decide whether a trace can
discriminate between autoscaling policies: duration, per-bin arrival rate
quantiles, peak-to-trough ratio, longest quiet stretch, the distribution of the
bin-to-bin first difference (how steep the ramps are), and per-request
input/output token quantiles when the trace carries them.

Standard library only. Streams the file, so a 1 GB / 27 M-row CSV needs only a
few MB of RAM: arrival counts go into a sparse per-bin dict and token values
into exact integer histograms.

Usage:
    python3 analyze_trace.py TRACE [options]

    --format {auto,burstgpt,azure_llm,azure_lmm,alibaba_genai,chutes,mooncake_jsonl,csv}
    --bin SECONDS        arrival bin width (default 60)
    --cold-start SECONDS cold-start time used for the ramp metric (default 250)
    --time-unit {s,ms}   only for numeric timestamps (jsonl default ms)
    --timestamp-col NAME --input-col NAME --output-col NAME   for --format csv
    --limit N            stop after N data rows (quick look at a huge file)
    --json PATH          also write the metrics as JSON
    --quiet-threshold N   a bin with <= N requests counts as quiet (default 0)
    --day-profile        per-day totals + hour-of-day (UTC) shape, for window selection
    --from-offset S --to-offset S   analyse only a window, in seconds from the first row

Covers: BurstGPT CSV, Azure LLM Inference 2023/2024 CSV, Azure LMM 2025
(.csv.gz), Alibaba cluster-trace-v2026-GenAI lora_request_trace.csv, Chutes
CSV slices (from harvardMadsys/chutes_metadata), Mooncake JSONL, and any other
CSV via explicit column names.
"""

from __future__ import annotations

import argparse
import gzip
import io
import json
import math
import os
import sys

# ---------------------------------------------------------------- timestamps

_CUM_DAYS = (0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334)


def _days_from_civil(y: int, m: int, d: int) -> int:
    """Days since 1970-01-01 for a proleptic-Gregorian date."""
    days = 365 * (y - 1970) + ((y - 1969) // 4) - ((y - 1901) // 100) + ((y - 1601) // 400)
    days += _CUM_DAYS[m - 1]
    if m > 2 and (y % 4 == 0 and (y % 100 != 0 or y % 400 == 0)):
        days += 1
    return days + (d - 1)


def parse_iso(s: str) -> float:
    """Epoch seconds from an ISO-8601-ish timestamp, by slicing rather than
    strptime (roughly 10x faster, which matters at 27 M rows).

    Handles '2024-05-12 00:00:00.001163+00:00', '2024-05-12 00:00:00+00:00',
    '2023-11-16 18:15:46.6805900' (naive, 7 fractional digits) and
    '2024-10-15T12:00:00.269Z'. A trailing offset is applied; naive timestamps
    are treated as UTC.
    """
    base = (
        _days_from_civil(int(s[0:4]), int(s[5:7]), int(s[8:10])) * 86400
        + int(s[11:13]) * 3600
        + int(s[14:16]) * 60
        + int(s[17:19])
    )
    rest = s[19:]
    if not rest:
        return float(base)

    frac = 0.0
    off = 0
    i = 0
    if rest[0] == ".":
        i = 1
        while i < len(rest) and rest[i].isdigit():
            i += 1
        digits = rest[1:i]
        if digits:
            frac = int(digits) / (10.0 ** len(digits))
    tz = rest[i:]
    if tz and tz[0] in "+-":
        sign = 1 if tz[0] == "+" else -1
        hh = int(tz[1:3])
        mm = int(tz[4:6]) if len(tz) >= 6 else 0
        off = -sign * (hh * 3600 + mm * 60)  # convert to UTC
    return base + frac + off


# ------------------------------------------------------------------- readers

# name -> (timestamp column, input column, output column, timestamp kind)
PRESETS = {
    "burstgpt": ("Timestamp", "Request tokens", "Response tokens", "numeric"),
    "azure_llm": ("TIMESTAMP", "ContextTokens", "GeneratedTokens", "iso"),
    "azure_lmm": ("TIMESTAMP", "ContextTokens", "GeneratedTokens", "iso"),
    "alibaba_genai": ("gmt_create", "prompt_length", None, "iso"),
    "chutes": ("started_at", "it", "ot", "iso"),
}


def _parse_token_count(raw: str) -> int | None:
    """Parse a non-negative token count from an integer or float string.

    Most traces store integer token counts; Chutes stores float columns
    (`it`, `ot`) that serialize as e.g. '43.0' or empty/NaN when exported.
    """
    try:
        v = int(raw)
        return v if v >= 0 else None
    except ValueError:
        pass
    try:
        f = float(raw)
    except ValueError:
        return None
    if not math.isfinite(f) or f < 0:
        return None
    return int(f)


def detect_format(path: str, header: str | None) -> str:
    if path.endswith(".jsonl") or path.endswith(".jsonl.gz"):
        return "mooncake_jsonl"
    if header is None:
        raise SystemExit("cannot detect format: empty file")
    cols = [c.strip() for c in header.split(",")]
    cs = set(cols)
    if {"Timestamp", "Request tokens", "Response tokens"} <= cs:
        return "burstgpt"
    if {"TIMESTAMP", "ContextTokens", "GeneratedTokens"} <= cs:
        return "azure_lmm" if "NumImages" in cs else "azure_llm"
    if "gmt_create" in cs:
        return "alibaba_genai"
    if {"started_at", "it", "ot"} <= cs:
        return "chutes"
    raise SystemExit(f"cannot detect format from header: {header!r}; pass --format csv with explicit columns")


def _open(path: str):
    if path.endswith(".gz"):
        return io.TextIOWrapper(gzip.open(path, "rb"), encoding="utf-8", errors="replace")
    return open(path, "r", encoding="utf-8", errors="replace")


def iter_rows(path: str, fmt: str, args, counters: dict | None = None):
    """Yield (timestamp_seconds, input_tokens_or_None, output_tokens_or_None).

    A row that cannot be parsed is skipped, not fatal: a trace of tens of
    millions of rows should not be unusable because one line is truncated.
    Skipping silently would be worse than crashing, though, because every
    statistic would then be computed over an unknown subset. So each skip is
    counted in `counters["skipped"]` and both CLIs report the total, which is
    what makes the rest of the numbers safe to quote.
    """
    def skip():
        if counters is not None:
            counters["skipped"] = counters.get("skipped", 0) + 1

    with _open(path) as fh:
        if fmt == "mooncake_jsonl":
            scale = 0.001 if args.time_unit == "ms" else 1.0
            for line in fh:
                line = line.strip()
                if not line:
                    continue
                try:
                    r = json.loads(line)
                    ts = r["timestamp"]
                    ts = float(ts) * scale
                except (ValueError, TypeError, KeyError):
                    skip()
                    continue
                yield ts, r.get("input_length"), r.get("output_length")
            return

        header = fh.readline().rstrip("\n").rstrip("\r")
        cols = [c.strip() for c in header.split(",")]
        if fmt == "csv":
            ts_col, in_col, out_col = args.timestamp_col, args.input_col, args.output_col
            if not ts_col:
                raise SystemExit("--format csv requires --timestamp-col")
            kind = args.time_kind
        else:
            ts_col, in_col, out_col, kind = PRESETS[fmt]
        try:
            ti = cols.index(ts_col)
        except ValueError:
            raise SystemExit(f"timestamp column {ts_col!r} not in header {cols}")
        ii = cols.index(in_col) if in_col and in_col in cols else None
        oi = cols.index(out_col) if out_col and out_col in cols else None
        need = max(x for x in (ti, ii, oi) if x is not None)

        if kind == "iso":
            conv = parse_iso
        else:
            scale = 0.001 if args.time_unit == "ms" else 1.0
            conv = lambda s: float(s) * scale  # noqa: E731

        for line in fh:
            f = line.rstrip("\n").rstrip("\r").split(",")
            if len(f) <= need:
                if f != [""]:
                    skip()
                continue
            try:
                ts = conv(f[ti])
            except (ValueError, IndexError):
                skip()
                continue
            inp = _parse_token_count(f[ii]) if ii is not None else None
            out = _parse_token_count(f[oi]) if oi is not None else None
            yield ts, inp, out


# ---------------------------------------------------------------- histograms

CAP = 1 << 18  # exact histogram for token counts below this


class Hist:
    """Exact quantiles for non-negative integers, O(1) memory below CAP."""

    def __init__(self) -> None:
        self.h = [0] * CAP
        self.over: list[int] = []
        self.n = 0
        self.total = 0

    def add(self, v: int) -> None:
        self.n += 1
        self.total += v
        if 0 <= v < CAP:
            self.h[v] += 1
        else:
            self.over.append(v)

    def quantiles(self, qs) -> dict:
        if self.n == 0:
            return {}
        targets = sorted((max(1, math.ceil(q * self.n)), q) for q in qs)
        out: dict[str, float] = {}
        run = 0
        k = 0
        for v, c in enumerate(self.h):
            if not c:
                continue
            run += c
            while k < len(targets) and run >= targets[k][0]:
                out[f"p{targets[k][1] * 100:g}"] = v
                k += 1
            if k == len(targets):
                break
        if k < len(targets):
            ov = sorted(self.over)
            for idx, (tgt, q) in enumerate(targets[k:]):
                j = tgt - run - 1
                out[f"p{q * 100:g}"] = ov[min(max(j, 0), len(ov) - 1)] if ov else 0
        res = {
            "count": self.n,
            "mean": round(self.total / self.n, 2),
            "max": max(self.over) if self.over else self._top(),
            "min": self._bottom(),
        }
        res.update(out)
        return res

    def _top(self) -> int:
        for v in range(CAP - 1, -1, -1):
            if self.h[v]:
                return v
        return 0

    def _bottom(self) -> int:
        for v in range(CAP):
            if self.h[v]:
                return v
        # Nothing landed under CAP, so every value is in `over` and the
        # smallest of those is the minimum.
        return min(self.over) if self.over else 0


def quantiles_of(sorted_vals, qs) -> dict:
    """Nearest-rank quantiles of an already sorted list."""
    n = len(sorted_vals)
    if n == 0:
        return {}
    return {f"p{q * 100:g}": sorted_vals[min(n - 1, max(0, math.ceil(q * n) - 1))] for q in qs}


# -------------------------------------------------------------------- driver


def analyze(path: str, args) -> dict:
    header = None
    if not (path.endswith(".jsonl") or path.endswith(".jsonl.gz")):
        with _open(path) as fh:
            header = fh.readline().rstrip("\n").rstrip("\r")
    fmt = args.format if args.format != "auto" else detect_format(path, header)

    bin_s = args.bin
    bins: dict[int, int] = {}
    hin, hout = Hist(), Hist()
    n = 0
    t_min = math.inf
    t_max = -math.inf
    prev = None
    out_of_order = 0
    max_gap = 0.0
    counters: dict = {}

    t_first = None
    for ts, inp, out in iter_rows(path, fmt, args, counters):
        if t_first is None:
            t_first = ts
        if args.from_offset or args.to_offset is not None:
            rel = ts - t_first
            if rel < args.from_offset:
                continue
            if args.to_offset is not None and rel >= args.to_offset:
                continue
        n += 1
        if ts < t_min:
            t_min = ts
        if ts > t_max:
            t_max = ts
        b = int(ts // bin_s)
        bins[b] = bins.get(b, 0) + 1
        if prev is not None:
            d = ts - prev
            if d < 0:
                out_of_order += 1
            elif d > max_gap:
                max_gap = d
        prev = ts
        if inp is not None:
            hin.add(inp)
        if out is not None:
            hout.add(out)
        if args.limit and n >= args.limit:
            break

    if n == 0:
        raise SystemExit("no data rows parsed")

    lo, hi = min(bins), max(bins)
    nbins = hi - lo + 1
    dense = [0] * nbins
    for b, c in bins.items():
        dense[b - lo] = c

    duration = t_max - t_min
    qs = (0.01, 0.05, 0.5, 0.9, 0.99)

    srt = sorted(dense)
    rate = {
        "bins": nbins,
        "mean": round(n / nbins, 2),
        # The arrival rate the *average request* sees, sum(c^2)/sum(c). Higher
        # than the plain mean because peak bins carry more requests. This is the
        # operating point at which per-replica capacity should be calibrated:
        # most requests are served while the cluster is near this rate.
        "request_weighted_mean": round(sum(v * v for v in dense) / n, 2),
        "max": srt[-1],
        "min": srt[0],
        "min_nonzero": next((v for v in srt if v > 0), 0),
    }
    rate.update(quantiles_of(srt, qs))

    p50 = rate["p50"] or 1
    peak = {
        "max_over_p50": round(rate["max"] / p50, 2),
        "max_over_p5": round(rate["max"] / (rate["p5"] or 1), 2),
        "max_over_min_nonzero": round(rate["max"] / (rate["min_nonzero"] or 1), 2),
        "zero_bins": sum(1 for v in dense if v == 0),
    }

    # longest quiet stretch, in bins
    thr = args.quiet_threshold
    longest = cur = 0
    for v in dense:
        cur = cur + 1 if v <= thr else 0
        longest = max(longest, cur)

    # first difference: how steep are the ramps
    diffs = [dense[i + 1] - dense[i] for i in range(nbins - 1)]
    dsrt = sorted(diffs)
    diff = {
        "max_rise": dsrt[-1] if dsrt else 0,
        "max_fall": dsrt[0] if dsrt else 0,
        "mean_abs": round(sum(abs(d) for d in diffs) / len(diffs), 2) if diffs else 0,
    }
    diff.update(quantiles_of(dsrt, qs))
    diff["max_rise_over_p50_rate"] = round(diff["max_rise"] / p50, 2)

    # ramp over one cold-start window: worst-case demand growth the autoscaler
    # must absorb while a new replica is still booting
    w = max(1, int(round(args.cold_start / bin_s)))
    ramp = {"window_bins": w, "window_s": w * bin_s}
    if nbins > w:
        best = max(dense[i + w] - dense[i] for i in range(nbins - w))
        worst = min(dense[i + w] - dense[i] for i in range(nbins - w))
        ramp["max_rise_per_window"] = best
        ramp["max_fall_per_window"] = worst
        ramp["max_rise_over_p50_rate"] = round(best / p50, 2)

    res = {
        # Basename only: these statistics are meant to be shared, local paths
        # are not. The caller passed the path, so nothing is lost here.
        "file": os.path.basename(path),
        "size_bytes": os.path.getsize(path),
        "format": fmt,
        "requests": n,
        "bin_seconds": bin_s,
        "duration_seconds": round(duration, 3),
        "duration_hours": round(duration / 3600, 3),
        "duration_days": round(duration / 86400, 3),
        "mean_rps": round(n / duration, 4) if duration > 0 else None,
        "out_of_order_rows": out_of_order,
        "skipped_rows": counters.get("skipped", 0),
        "max_interarrival_gap_s": round(max_gap, 3),
        "requests_per_bin": rate,
        "peak_to_trough": peak,
        "longest_quiet_bins": longest,
        "longest_quiet_minutes": round(longest * bin_s / 60, 2),
        "first_difference": diff,
        "cold_start_ramp": ramp,
    }
    if args.timestamps_absolute and t_min > 1e8:
        import datetime as _dt

        def _utc(t: float) -> str:
            return _dt.datetime.fromtimestamp(t, _dt.timezone.utc).replace(tzinfo=None).isoformat() + "Z"

        res["t_start_utc"] = _utc(t_min)
        res["t_end_utc"] = _utc(t_max)
    else:
        res["t_start_raw"] = round(t_min, 3)
        res["t_end_raw"] = round(t_max, 3)
    if hin.n:
        res["input_tokens"] = hin.quantiles(qs)
    if hout.n:
        res["output_tokens"] = hout.quantiles(qs)

    if args.day_profile:
        # Where the diurnal peaks and troughs sit, so a replay window can be
        # cut deliberately rather than by taking the first N hours.
        per_day: dict[int, int] = {}
        per_hour: dict[int, int] = {}
        per_hod: dict[int, int] = {}
        for b, c in bins.items():
            t = b * bin_s
            per_day[int(t // 86400)] = per_day.get(int(t // 86400), 0) + c
            per_hour[int(t // 3600)] = per_hour.get(int(t // 3600), 0) + c
            per_hod[int(t // 3600) % 24] = per_hod.get(int(t // 3600) % 24, 0) + c
        hv = sorted(per_hour.values())
        res["day_profile"] = {
            "requests_per_day": [per_day[k] for k in sorted(per_day)],
            "requests_per_hour_of_day_utc": [per_hod.get(h, 0) for h in range(24)],
            "hourly": {
                "min": hv[0],
                "max": hv[-1],
                "p50": hv[len(hv) // 2],
                "peak_over_trough": round(hv[-1] / (hv[0] or 1), 2),
            },
            "peak_hour_utc": max(per_hour, key=lambda k: per_hour[k]) % 24,
            "trough_hour_utc": min(per_hour, key=lambda k: per_hour[k]) % 24,
        }
    return res


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("trace")
    p.add_argument(
        "--format",
        default="auto",
        choices=["auto", "burstgpt", "azure_llm", "azure_lmm", "alibaba_genai", "chutes", "mooncake_jsonl", "csv"],
    )
    p.add_argument("--bin", type=float, default=60.0, help="arrival bin width in seconds (default 60)")
    p.add_argument("--cold-start", type=float, default=250.0, help="cold-start seconds for the ramp metric")
    p.add_argument("--time-unit", default=None, choices=["s", "ms"], help="unit of numeric timestamps")
    p.add_argument("--time-kind", default="iso", choices=["iso", "numeric"], help="for --format csv")
    p.add_argument("--timestamp-col")
    p.add_argument("--input-col")
    p.add_argument("--output-col")
    p.add_argument("--limit", type=int, default=0)
    p.add_argument(
        "--from-offset",
        type=float,
        default=0.0,
        help="keep only rows at least this many seconds after the first row (window slicing)",
    )
    p.add_argument("--to-offset", type=float, default=None, help="keep only rows before this offset in seconds")
    p.add_argument("--quiet-threshold", type=int, default=0)
    p.add_argument(
        "--day-profile",
        action="store_true",
        help="also report per-day totals and the hour-of-day (UTC) shape, to pick a replay window",
    )
    p.add_argument("--json")
    p.add_argument(
        "--relative-time",
        dest="timestamps_absolute",
        action="store_false",
        default=True,
        help="do not render timestamps as UTC even if they look absolute",
    )
    args = p.parse_args()

    if args.time_unit is None:
        args.time_unit = "ms" if args.trace.endswith((".jsonl", ".jsonl.gz")) else "s"

    res = analyze(args.trace, args)
    print(json.dumps(res, indent=2, ensure_ascii=False))
    if args.json:
        with open(args.json, "w", encoding="utf-8") as fh:
            json.dump(res, fh, indent=2, ensure_ascii=False)
        print(f"\nwrote {args.json}", file=sys.stderr)


if __name__ == "__main__":
    main()
