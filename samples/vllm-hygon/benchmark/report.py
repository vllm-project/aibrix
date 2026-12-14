#!/usr/bin/env python3
"""Summarize benchmark rounds written by bench.sh.

Usage: python3 report.py [results-dir]

Prints two Markdown tables: latency and prefix-cache hit rate per round, and
goodput at several TTFT/TPOT SLOs. Goodput is recomputed from the per-request
TTFTs and inter-token latencies saved with --save-detailed: a request meets an
SLO when it succeeded, its TTFT is within the TTFT target, and its mean
inter-token latency is within the TPOT target.
"""
import glob
import json
import os
import sys

SLOS = [(1000, 100), (2000, 150), (3000, 200)]  # (TTFT ms, TPOT ms)


def hit_rate(results_dir, label):
    path = os.path.join(results_dir, label + ".cache.txt")
    if not os.path.exists(path):
        return ""
    with open(path) as f:
        lines = f.read().strip().splitlines()
    # An interrupted round can leave the file empty or truncated.
    if not lines or "=" not in lines[-1]:
        return ""
    return lines[-1].split("=")[-1].strip()


def goodput(r, ttft_ms, tpot_ms):
    good = 0
    for ttft, itls, err in zip(r["ttfts"], r["itls"], r["errors"]):
        if err or not itls:
            continue
        if ttft * 1000 <= ttft_ms and sum(itls) / len(itls) * 1000 <= tpot_ms:
            good += 1
    return good / r["duration"] if r["duration"] > 0 else 0.0


def main():
    default_dir = os.path.join(os.path.dirname(os.path.abspath(__file__)), "results")
    results_dir = sys.argv[1] if len(sys.argv) > 1 else default_dir
    rounds = []
    for path in sorted(glob.glob(os.path.join(results_dir, "*.json"))):
        with open(path) as f:
            rounds.append((os.path.basename(path)[: -len(".json")], json.load(f)))

    print("| Round | Failed | req/s | Output tok/s | TTFT mean / P50 / P99 (ms) "
          "| TPOT mean / P50 / P99 (ms) | E2E P50 / P99 (s) | Prefix-cache hit rate |")
    print("|---|---:|---:|---:|---:|---:|---:|---:|")
    for label, r in rounds:
        print(f"| {label} | {r['failed']} | {r['request_throughput']:.2f} "
              f"| {r['output_throughput']:.1f} "
              f"| {r['mean_ttft_ms']:.0f} / {r['p50_ttft_ms']:.0f} / {r['p99_ttft_ms']:.0f} "
              f"| {r['mean_tpot_ms']:.1f} / {r['p50_tpot_ms']:.1f} / {r['p99_tpot_ms']:.1f} "
              f"| {r['p50_e2el_ms'] / 1000:.1f} / {r['p99_e2el_ms'] / 1000:.1f} "
              f"| {hit_rate(results_dir, label)} |")

    print()
    print("| Round | " + " | ".join(
        f"Goodput TTFT <= {t / 1000:g} s, TPOT <= {p} ms (req/s)" for t, p in SLOS) + " |")
    print("|---" + "|---:" * len(SLOS) + "|")
    for label, r in rounds:
        print(f"| {label} | " + " | ".join(f"{goodput(r, t, p):.3f}" for t, p in SLOS) + " |")


if __name__ == "__main__":
    main()
