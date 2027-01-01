"""Measure a real inference trace's arrival shape, and fit a traffic config to it.

``workload_generator.py --trace-type synthetic`` needs a traffic pattern: either one of the
named presets (``quick_rising``, ``severe_fluctuation``, ...) or a hand-written
``{"fluctuate", "mean", "noise", "period_len_ms", "only_rise"}``. Both are picked by hand, so
a synthetic workload's burstiness is an assumption rather than a measurement.

This module measures it instead: point it at a real trace and it reports the arrival shape and
emits the traffic config that reproduces it. It also says when the synthetic model *cannot*
reproduce the trace, which matters because the model is a sine,

    rate(t) = A sin(w t) + B + N(0, sigma^2)        (see distribution.sine_fluctuation)

and a sine has two hard properties that real traces often violate:

  * it needs ``A <= B`` to stay non-negative, so its **peak is at most 2x its mean**;
  * it is **above its mean half the time** (duty cycle 0.5).

A trace whose peak is 10x its mean, or which is idle 80% of the time, is not a sine at any
(A, B, period). Fitting one anyway yields a workload that is smoother than production, which
is the optimistic direction for anything being benchmarked -- so the profiler reports the
mismatch rather than quietly returning parameters.

Reading is streaming and stops at ``--hours``, so profiling one day of a multi-GB trace costs
one day of parsing. The heavier loaders in ``workload_generator`` are not reused here because
they tokenize and build prompts; profiling needs only (timestamp, input, output).

CLI (from the benchmarks directory):

    python -m generator.workload_generator.trace_profiler <trace> [--hours H] [--bin S]
    python -m generator.workload_generator.trace_profiler <trace> --emit traffic-config.json

Supported layouts, detected from the header:

    TIMESTAMP, ContextTokens, GeneratedTokens     Azure LLM / LMM inference traces
    Timestamp, Request tokens, Response tokens    BurstGPT
    timestamp, input_length, output_length        Mooncake (jsonl, ms timestamps)
    timestamp, input_tokens, output_tokens        the generator's own jsonl output
"""
import argparse
import csv
import gzip
import json
import math
import os
import statistics as st
from dataclasses import dataclass, asdict, field
from datetime import datetime
from typing import Dict, List, Optional, Tuple

BASE_QUANTILE = 0.25     # "base rate" = this quantile of the binned arrival rate
BURST_MULTIPLE = 2.0     # a burst is a run of bins above this multiple of the base rate
MIN_ARRIVALS_PER_BIN = 20.0
MIN_BINS = 50
MIN_BURSTS = 3           # below this, hold/gap quantiles are not meaningful
MICRO_CV = 2.0           # no burst at bin scale but this much CV = clustering below the bin
SINE_MAX_PEAK_OVER_MEAN = 2.0   # A <= B implies peak <= 2B
SINE_DUTY = 0.5                 # a sine is above its mean half the time
DUTY_TOLERANCE = 0.15

COLUMNS = [  # (timestamp, input, output); matched on all three so layouts cannot collide
    ("TIMESTAMP", "ContextTokens", "GeneratedTokens"),
    ("Timestamp", "Request tokens", "Response tokens"),
    ("timestamp", "input_length", "output_length"),
    ("timestamp", "input_tokens", "output_tokens"),
]


# --------------------------------------------------------------------------- reading

def parse_timestamp(value: str) -> float:
    """Seconds. Accepts epoch numbers and the ISO spellings the public traces use."""
    try:
        return float(value)
    except ValueError:
        pass
    text = value.strip().replace("Z", "+00:00").replace("T", " ")
    if "." in text:
        # Fractional digits run from 2 to 7 across the public traces, and
        # datetime.fromisoformat accepts exactly 3 or 6 before Python 3.11.
        head, _, rest = text.partition(".")
        digits = ""
        while rest and rest[0].isdigit():
            digits, rest = digits + rest[0], rest[1:]
        text = f"{head}.{digits[:6].ljust(6, '0')}{rest}"
    return datetime.fromisoformat(text).timestamp()


def _open(path: str):
    if path.endswith(".gz"):
        return gzip.open(path, "rt", encoding="utf-8", newline="")
    return open(path, encoding="utf-8", newline="")


def read_arrivals(path: str, hours: Optional[float] = None, skip_hours: float = 0.0
                  ) -> Tuple[List[float], List[int], List[int], bool]:
    """Stream (arrival seconds relative to the first kept row, input tokens, output tokens).

    The fourth element is True when the read stopped at ``hours`` rather than at end of file,
    which means the profile describes a window and not the whole trace.
    """
    times: List[float] = []
    inputs: List[int] = []
    outputs: List[int] = []
    first = None
    truncated = False
    is_jsonl = path.endswith(".jsonl") or path.endswith(".jsonl.gz")
    with _open(path) as handle:
        # A trailing or blank line is common in published jsonl traces, and
        # json.loads would raise on it.
        rows = ((json.loads(line) for line in handle if line.strip()) if is_jsonl
                else csv.DictReader(handle))
        cols = None
        milliseconds = False
        for row in rows:
            if cols is None:
                cols = next((c for c in COLUMNS if all(k in row for k in c)), None)
                if cols is None:
                    raise ValueError(
                        f"{path}: no supported column triple in {list(row)[:6]}; "
                        f"expected one of {[c[0] for c in COLUMNS]}")
                milliseconds = is_jsonl and "hash_ids" in row     # Mooncake
            stamp = parse_timestamp(str(row[cols[0]]))
            if first is None:
                first = stamp
            offset = (stamp - first) / (1000.0 if milliseconds else 1.0)
            if offset < skip_hours * 3600:
                continue
            offset -= skip_hours * 3600
            if hours is not None and offset >= hours * 3600:
                truncated = True
                break
            times.append(offset)
            inputs.append(max(1, int(float(row[cols[1]]))))
            outputs.append(max(1, int(float(row[cols[2]]))))
    return times, inputs, outputs, truncated


# --------------------------------------------------------------------------- features

@dataclass
class Burst:
    start_s: float
    end_s: float
    peak_rate: float

    @property
    def hold_s(self) -> float:
        return self.end_s - self.start_s


@dataclass
class TraceProfile:
    name: str
    duration_s: float
    bin_s: float
    n_requests: int
    mean_rate: float
    base_rate: float
    n_bursts: int
    peak_p50: Optional[float] = None
    peak_p90: Optional[float] = None
    hold_p50: Optional[float] = None
    hold_p90: Optional[float] = None
    gap_p10: Optional[float] = None
    gap_p50: Optional[float] = None
    ramp_p50: Optional[float] = None
    arrival_cv: float = 1.0
    duty_cycle: float = 0.0          # fraction of bins above the mean rate
    swing_ratio: Optional[float] = None   # p90/p10 of the hour-smoothed rate
    input_mean: float = 0.0
    input_sigma: float = 0.0
    output_mean: float = 0.0
    output_sigma: float = 0.0
    truncated: bool = False          # the read stopped at --hours, not at end of file
    shape_class: str = ""
    notes: List[str] = field(default_factory=list)


def quantile(values: List[float], p: float) -> Optional[float]:
    if not values:
        return None
    ordered = sorted(values)
    if len(ordered) == 1:
        return ordered[0]
    pos = p * (len(ordered) - 1)
    low = int(pos)
    return ordered[low] + (ordered[min(low + 1, len(ordered) - 1)] - ordered[low]) * (pos - low)


def lognormal_stats(values: List[int]) -> Tuple[float, float]:
    """Mean, and the standard deviation of log(value) -- the shape parameter a lognormal takes."""
    if not values:
        return 0.0, 0.0
    logs = [math.log(max(1, v)) for v in values]
    return st.mean(values), (st.stdev(logs) if len(logs) > 1 else 0.0)


def choose_bin(duration_s: float, n_requests: int, requested_bin_s: float) -> float:
    """The bin cannot be a constant.

    A trace averaging 0.04 req/s puts ~1 arrival in a 30 s bin, so every bin is Poisson noise
    and burst detection returns one "burst" per active bin. A trace averaging 29 req/s puts
    ~900 in the same bin and smooths real bursts away. So widen the bin until a typical bin
    holds MIN_ARRIVALS_PER_BIN, while keeping at least MIN_BINS bins overall.
    """
    bin_s = requested_bin_s
    if duration_s > 0 and n_requests > 0:
        bin_s = max(bin_s, MIN_ARRIVALS_PER_BIN * duration_s / n_requests)
    if duration_s > MIN_BINS:
        bin_s = min(bin_s, duration_s / MIN_BINS)
    return max(bin_s, 1e-6)


def find_bursts(rate: List[float], bin_s: float, base_rate: float,
                mean_rate: float = 0.0) -> List[Burst]:
    """Contiguous runs above BURST_MULTIPLE x base_rate. One rule, no per-trace tuning.

    When a trace is idle in more than BASE_QUANTILE of its bins the base rate is exactly 0 and
    ``2 x base`` admits every non-empty bin, so the threshold falls back to the mean rate.
    For a trace with a real base, ``2 x base`` already exceeds the mean and nothing changes.
    """
    threshold = max(base_rate * BURST_MULTIPLE, mean_rate, 1e-9)
    bursts: List[Burst] = []
    i, n = 0, len(rate)
    while i < n:
        if rate[i] <= threshold:
            i += 1
            continue
        j = i
        while j < n and rate[j] > threshold:
            j += 1
        bursts.append(Burst(i * bin_s, j * bin_s, max(rate[i:j])))
        i = j
    return bursts


def rate_conditional_cv(times: List[float], rate: List[float], bin_s: float) -> float:
    """Burstiness measured conditional on the local rate: 1.0 for Poisson at any rate.

    The CV of raw inter-arrival times over a varying trace mixes a slow stretch with a fast one
    and reads above 1 even when every stretch is Poisson. Feeding that number into a synthetic
    config would put the same variance in twice -- once as noise and again as the pattern.
    """
    if len(times) < 3:
        return 1.0
    normalised = []
    origin = times[0]
    for i in range(len(times) - 1):
        k = min(len(rate) - 1, int((times[i] - origin) / bin_s))
        if rate[k] > 0:
            normalised.append((times[i + 1] - times[i]) * rate[k])
    if len(normalised) < 2:
        return 1.0
    mean = st.mean(normalised)
    return st.stdev(normalised) / mean if mean > 0 else 1.0


def smoothed_swing(rate: List[float], bin_s: float) -> Optional[float]:
    """p90/p10 of the rate smoothed to one hour: catches a slow swing with no 2x burst in it."""
    window = max(1, int(3600.0 / bin_s))
    if len(rate) < 3 * window:
        return None
    step = max(1, window // 4)
    smooth = [st.mean(rate[i:i + window]) for i in range(0, len(rate) - window + 1, step)]
    low, high = quantile(smooth, 0.1), quantile(smooth, 0.9)
    return (high / low) if low and low > 0 else None


def _ramp_s(rate: List[float], bin_s: float, burst: Burst, base_rate: float) -> float:
    """Time from leaving the base band to reaching 90% of the burst peak."""
    start = int(burst.start_s / bin_s)
    end = int(burst.end_s / bin_s)
    target = base_rate + 0.9 * (burst.peak_rate - base_rate)
    for k in range(start, min(end + 1, len(rate))):
        if rate[k] >= target:
            return max(bin_s, (k - start + 1) * bin_s)
    return burst.hold_s


def profile(path: str, name: str = "", hours: Optional[float] = 24.0, bin_s: float = 30.0,
            skip_hours: float = 0.0) -> TraceProfile:
    times, inputs, outputs, truncated = read_arrivals(path, hours=hours, skip_hours=skip_hours)
    if len(times) < 2:
        raise ValueError(f"{path}: {len(times)} requests in the requested window")
    duration = times[-1] - times[0]
    bin_s = choose_bin(duration, len(times), bin_s)
    n_bins = max(1, int(duration / bin_s) + 1)
    counts = [0] * n_bins
    for t in times:
        counts[min(n_bins - 1, int((t - times[0]) / bin_s))] += 1
    rate = [c / bin_s for c in counts]

    mean_rate = len(times) / duration if duration else 0.0
    base_rate = quantile(rate, BASE_QUANTILE) or 0.0
    bursts = find_bursts(rate, bin_s, base_rate, mean_rate=mean_rate)
    holds = [b.hold_s for b in bursts]
    peaks = [b.peak_rate for b in bursts]
    ramps = [_ramp_s(rate, bin_s, b, base_rate) for b in bursts]
    gaps = [bursts[i + 1].start_s - bursts[i].end_s for i in range(len(bursts) - 1)]
    input_mean, input_sigma = lognormal_stats(inputs)
    output_mean, output_sigma = lognormal_stats(outputs)

    result = TraceProfile(
        name=name or os.path.basename(path), duration_s=duration, bin_s=bin_s,
        n_requests=len(times), mean_rate=mean_rate, base_rate=base_rate, n_bursts=len(bursts),
        peak_p50=quantile(peaks, 0.5), peak_p90=quantile(peaks, 0.9),
        hold_p50=quantile(holds, 0.5), hold_p90=quantile(holds, 0.9),
        gap_p10=quantile(gaps, 0.1), gap_p50=quantile(gaps, 0.5),
        ramp_p50=quantile(ramps, 0.5),
        arrival_cv=rate_conditional_cv(times, rate, bin_s),
        duty_cycle=(sum(1 for r in rate if r > mean_rate) / len(rate)) if rate else 0.0,
        swing_ratio=smoothed_swing(rate, bin_s),
        input_mean=input_mean, input_sigma=input_sigma,
        output_mean=output_mean, output_sigma=output_sigma,
    )
    result.truncated = truncated
    result.shape_class, result.notes = classify(result)
    if truncated:
        result.notes.append(
            f"this is the first {duration / 3600:.1f} h of the trace, not all of it: the read "
            f"stopped at --hours. A different window can have a different shape, and a window "
            f"much shorter than the trace is not a characterisation of it.")
    return result


# --------------------------------------------------------------------------- classification

def classify(p: TraceProfile) -> Tuple[str, List[str]]:
    """Name the arrival shape, and say what each name implies for a benchmark.

    Every boundary is a measurable property of the trace, not a cluster label, so the name
    carries the consequence with it.
    """
    notes: List[str] = []
    if p.n_bursts and p.n_bursts < MIN_BURSTS and (p.swing_ratio or 0) < 1.5:
        return "too_few_bursts", [
            f"only {p.n_bursts} burst(s) in {p.duration_s / 3600:.1f} h: too few to characterise "
            f"hold and gap. Profile a longer window before trusting any class."]

    if not p.n_bursts or p.peak_p50 is None:
        if p.swing_ratio is not None and p.swing_ratio >= 1.5:
            cls = "diurnal"
            notes.append(
                f"no run exceeds {BURST_MULTIPLE:g}x the base rate, but the hour-smoothed rate "
                f"swings {p.swing_ratio:.1f}x (p90/p10): a slow cycle, not spikes")
        elif p.arrival_cv >= MICRO_CV:
            cls = "micro_bursty"
            notes.append(
                f"flat at a {p.bin_s:.0f} s bin, yet the rate-conditional inter-arrival CV is "
                f"{p.arrival_cv:.2f}: the clustering is finer than the bin, so queueing can spike "
                f"while the per-second rate looks steady")
        else:
            cls = "flat"
            notes.append("no burst, no slow swing, and inter-arrival CV near 1: close to Poisson "
                         "at a constant rate")
    elif p.base_rate <= 0.02 * p.peak_p50:
        cls = "onoff"
        notes.append("the base rate is under 2% of the peak: long idle stretches, so a workload "
                     "built around a mean rate will not reproduce it")
    elif p.hold_p50 is not None and p.gap_p50 is not None and p.hold_p50 < 0.2 * p.gap_p50:
        cls = "spiky"
        notes.append(f"bursts ({p.hold_p50:.0f} s) are short relative to the quiet stretches "
                     f"between them ({p.gap_p50:.0f} s)")
    elif p.hold_p50 is not None and p.hold_p50 > 3600:
        cls = "plateau"
        notes.append("bursts last over an hour: a sustained step, not a spike")
    else:
        cls = "bursty"
        notes.append("repeated bursts with comparable busy and quiet stretches")

    if p.base_rate <= 0:
        notes.append(f"the base rate is exactly 0 (idle in over {BASE_QUANTILE:.0%} of bins), so "
                     f"peak-over-base is undefined; the burst threshold fell back to the mean rate")
    elif p.peak_p50 and p.peak_p50 / p.base_rate > 10:
        notes.append(f"peak is {p.peak_p50 / p.base_rate:.0f}x the base rate")
    if p.arrival_cv > 1.5 and cls != "micro_bursty":
        notes.append(f"rate-conditional inter-arrival CV {p.arrival_cv:.2f} is well above 1: "
                     f"arrivals are not Poisson even within a stretch of constant rate")
    return cls, notes


# --------------------------------------------------------------------------- fitting

def sine_mismatch(p: TraceProfile) -> List[str]:
    """Why ``--trace-type synthetic`` cannot reproduce this trace, if it cannot.

    ``distribution.sine_fluctuation`` generates ``A sin(w t) + B + noise``. Staying
    non-negative needs ``A <= B``, which bounds the peak at ``2B``, and a sine sits above its
    mean half the time. Those two are checkable against the trace directly.
    """
    reasons = []
    if p.mean_rate > 0 and p.peak_p50:
        ratio = p.peak_p50 / p.mean_rate
        if ratio > SINE_MAX_PEAK_OVER_MEAN:
            reasons.append(
                f"peak is {ratio:.1f}x the mean rate, but a sine with A <= B peaks at "
                f"{SINE_MAX_PEAK_OVER_MEAN:g}x its mean. A fitted sine will under-state the peak.")
    if abs(p.duty_cycle - SINE_DUTY) > DUTY_TOLERANCE:
        reasons.append(
            f"the rate is above its own mean {p.duty_cycle:.0%} of the time; a sine is above its "
            f"mean {SINE_DUTY:.0%} of the time. The busy/idle split will not match.")
    if p.base_rate <= 0:
        reasons.append("the trace goes fully idle, which a sine with non-zero mean never does.")
    return reasons


def to_traffic_config(p: TraceProfile) -> Dict:
    """The ``--traffic-pattern-config`` block that best fits this trace, plus its caveats.

    Shape of the emitted config matches config/examples/traffic-config.json, so it can be
    passed straight to workload_generator.py.
    """
    amplitude = 0.0
    if p.peak_p50 is not None:
        amplitude = max(0.0, min(p.peak_p50 - p.mean_rate, p.mean_rate))
    elif p.swing_ratio:
        amplitude = min(p.mean_rate * (p.swing_ratio - 1) / (p.swing_ratio + 1), p.mean_rate)
    period_s = p.duration_s
    if p.hold_p50 is not None and p.gap_p50 is not None:
        period_s = p.hold_p50 + p.gap_p50
    elif p.swing_ratio:
        period_s = 3600.0 * 24
    mismatch = sine_mismatch(p)
    return {
        "traffic_config": {
            "fluctuate": round(amplitude, 4),
            "mean": round(p.mean_rate, 4),
            "noise": round(max(0.0, p.arrival_cv - 1.0), 4),
            "period_len_ms": int(max(1000.0, period_s) * 1000),
            "only_rise": False,
        },
        "measured": {
            "source": p.name,
            "window_h": round(p.duration_s / 3600.0, 3),
            "window_is_a_prefix_of_the_trace": p.truncated,
            "requests": p.n_requests,
            "shape_class": p.shape_class,
            "mean_rate_rps": round(p.mean_rate, 4),
            "base_rate_rps": round(p.base_rate, 4),
            "peak_rate_rps": round(p.peak_p50, 4) if p.peak_p50 is not None else None,
            "duty_cycle": round(p.duty_cycle, 3),
            "arrival_cv": round(p.arrival_cv, 3),
            "bin_s": round(p.bin_s, 1),
        },
        "length_mix": {
            "input_mean_tokens": round(p.input_mean, 1),
            "input_log_sigma": round(p.input_sigma, 3),
            "output_mean_tokens": round(p.output_mean, 1),
            "output_log_sigma": round(p.output_sigma, 3),
        },
        "synthetic_model_mismatch": mismatch,
    }


# --------------------------------------------------------------------------- CLI

ROWS = [("window_h", "{:.2f}"), ("n_requests", "{:d}"), ("mean_rate", "{:.3f}"),
        ("base_rate", "{:.3f}"), ("peak_p50", "{:.3f}"), ("n_bursts", "{:d}"),
        ("hold_p50", "{:.0f}"), ("gap_p50", "{:.0f}"), ("ramp_p50", "{:.0f}"),
        ("duty_cycle", "{:.3f}"), ("arrival_cv", "{:.2f}"), ("swing_ratio", "{:.2f}"),
        ("input_mean", "{:.0f}"), ("output_mean", "{:.0f}"), ("bin_s", "{:.0f}")]


def format_profile(p: TraceProfile) -> str:
    lines = [f"{p.name}   class = {p.shape_class}"]
    for key, fmt in ROWS:
        value = p.duration_s / 3600.0 if key == "window_h" else getattr(p, key)
        lines.append(f"  {key:14s} {(fmt.format(value) if value is not None else '-'):>12s}")
    for note in p.notes:
        lines.append(f"  - {note}")
    return "\n".join(lines)


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("trace", help="path to an Azure/BurstGPT csv(.gz) or Mooncake jsonl")
    ap.add_argument("--hours", type=float, default=24.0,
                    help="profile this many hours from the start; 0 means the whole trace")
    ap.add_argument("--skip-hours", type=float, default=0.0)
    ap.add_argument("--bin", type=float, default=30.0,
                    help="lower bound on the bin width; widened automatically when too sparse")
    ap.add_argument("--emit", default=None,
                    help="write the fitted --traffic-pattern-config here")
    ap.add_argument("--json", default=None, help="write the full profile here")
    args = ap.parse_args(argv)

    p = profile(args.trace, hours=(args.hours or None), bin_s=args.bin,
                skip_hours=args.skip_hours)
    print(format_profile(p))

    config = to_traffic_config(p)
    if config["synthetic_model_mismatch"]:
        print("\n  the synthetic sine model cannot reproduce this trace:")
        for reason in config["synthetic_model_mismatch"]:
            print(f"    * {reason}")
        print("    a fitted config is still written, but it is smoother than the trace.")
    if args.emit:
        with open(args.emit, "w", encoding="utf-8") as f:
            json.dump(config["traffic_config"], f, indent=4)
        print(f"\nwrote {args.emit}")
        print(json.dumps(config["traffic_config"], indent=4))
    if args.json:
        with open(args.json, "w", encoding="utf-8") as f:
            json.dump({**asdict(p), **config}, f, indent=1)
        print(f"wrote {args.json}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
