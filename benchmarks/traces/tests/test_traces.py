"""Tests for the trace analysis tools.

No trace files are stored in the repository. Each test synthesises a trace with
a known arrival pattern, then asserts the reported statistics against values
derived from that pattern by hand, so a regression in the binning, the quantile
definition or the ramp metric fails here rather than silently changing a number
in a report.

Run:
    python -m unittest discover -s benchmarks/traces -t .
    python -m pytest benchmarks/traces/tests
"""

from __future__ import annotations

import datetime
import json
import os
import subprocess
import sys
import tempfile
import unittest

TOOLS = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

# Requests per 60 s bin. Chosen so that every quantity asserted below has one
# unambiguous answer: a run of empty bins, a sharp rise, a sharper fall, and
# non-zero counts in both the first and the last bin so the span is well defined.
BIN_COUNTS = [3, 0, 0, 0, 5, 1, 7, 7, 0, 2, 4, 4]
BIN_S = 60
N_REQUESTS = sum(BIN_COUNTS)                       # 33
N_BINS = len(BIN_COUNTS)                           # 12

# Derived by hand from BIN_COUNTS, not from the implementation:
MAX_PER_BIN = 7
ZERO_BINS = 4
LONGEST_QUIET_BINS = 3                             # bins 1, 2, 3
MAX_RISE = 6                                       # bin 5 -> 6, 1 -> 7
MAX_FALL = -7                                      # bin 7 -> 8, 7 -> 0
# sum(c^2) / sum(c) = 169 / 33, the arrival rate the average request sees
REQUEST_WEIGHTED_MEAN = 5.12

# Token values, one per request in file order. Inputs are 33 distinct values so
# the nearest-rank quantiles are pinned exactly; outputs repeat so the integer
# histogram path is exercised with ties.
INPUT_TOKENS = [100 * (i + 1) for i in range(N_REQUESTS)]       # 100 .. 3300
OUTPUT_TOKENS = [(i % 4) + 1 for i in range(N_REQUESTS)]        # 1,2,3,4 ...

# Nearest-rank: rank = ceil(q * n), value = sorted[rank - 1].
INPUT_EXPECT = {"min": 100, "max": 3300, "mean": 1700.0,
                "p1": 100, "p50": 1700, "p99": 3300}
# sorted outputs are 1x9, 2x8, 3x8, 4x8; cumulative 9, 17, 25, 33
OUTPUT_EXPECT = {"min": 1, "max": 4, "mean": 2.45,
                 "p1": 1, "p50": 2, "p99": 4}


def arrival_times() -> list[float]:
    """Timestamps in seconds, spread inside each bin so none lands on an edge."""
    out = []
    for b, count in enumerate(BIN_COUNTS):
        for j in range(count):
            out.append(b * BIN_S + BIN_S * (j + 1) / (count + 1))
    return out


TIMES = arrival_times()
DURATION = TIMES[-1] - TIMES[0]                    # 708 - 15 = 693 s


def write_burstgpt(path: str) -> None:
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("Timestamp,Model,Request tokens,Response tokens,Total tokens,Log Type\n")
        for i, t in enumerate(TIMES):
            fh.write(f"{t:g},test-model,{INPUT_TOKENS[i]},{OUTPUT_TOKENS[i]},"
                     f"{INPUT_TOKENS[i] + OUTPUT_TOKENS[i]},Conversation log\n")


def write_mooncake(path: str) -> None:
    """Same arrivals as the CSV, in Mooncake JSONL with millisecond timestamps."""
    with open(path, "w", encoding="utf-8") as fh:
        for i, t in enumerate(TIMES):
            fh.write(json.dumps({"timestamp": round(t * 1000),
                                 "input_length": INPUT_TOKENS[i],
                                 "output_length": OUTPUT_TOKENS[i],
                                 "hash_ids": [i]}) + "\n")


def write_chutes(path: str) -> None:
    """Same arrivals in Chutes CSV schema: normalized 1970 ISO timestamps and float tokens."""
    epoch = datetime.datetime(1970, 1, 1, tzinfo=datetime.timezone.utc)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("invocation_id,function_name,chute_id,user_id,rehash_round,"
                 "instance_id,started_at,completed_at,it,ot,ct,ttft\n")
        for i, t in enumerate(TIMES):
            ts = (epoch + datetime.timedelta(seconds=t)).replace(tzinfo=None).isoformat()
            fh.write(f"{i + 1},chat_stream,chute-test-1,u1_0001,1,i0001,"
                     f"{ts},{ts},{float(INPUT_TOKENS[i]):.1f},{float(OUTPUT_TOKENS[i]):.1f},,\n")


# analyze_trace.Hist keeps a dense array for values below this and a list above
# it, so a trace whose tokens all exceed it exercises only the overflow path.
TOKEN_CAP = 1 << 18


def write_over_cap(path: str) -> None:
    """Three requests whose token counts all sit above the histogram cap."""
    big = [TOKEN_CAP + 500, TOKEN_CAP + 100, TOKEN_CAP + 900]
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("Timestamp,Model,Request tokens,Response tokens,Total tokens,Log Type\n")
        for i, v in enumerate(big):
            fh.write(f"{i * 10},test-model,{v},{v},{2 * v},Conversation log\n")


def write_empty_middle_hour(path: str) -> None:
    """One request in hour 0 and one in hour 2, nothing in hour 1.

    At a 3600 s window the only fully covered bin is that empty hour, which is
    the case that made request_weighted_mean divide by a zero request count.
    """
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("Timestamp,Model,Request tokens,Response tokens,Total tokens,Log Type\n")
        for t in (3500, 7300):
            fh.write(f"{t},test-model,100,10,110,Conversation log\n")


def run(script: str, *args: str) -> subprocess.CompletedProcess:
    cmd = [sys.executable, os.path.join(TOOLS, script), *args]
    return subprocess.run(cmd, capture_output=True, text=True, check=True)


class AnalyzeTraceTest(unittest.TestCase):
    """analyze_trace.py: one trace in, one JSON of statistics out."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)

    def analyse(self, filename: str, writer, *extra: str) -> dict:
        trace = os.path.join(self.tmp.name, filename)
        writer(trace)
        out = os.path.join(self.tmp.name, "stats.json")
        run("analyze_trace.py", trace, "--json", out, *extra)
        with open(out, encoding="utf-8") as fh:
            return json.load(fh)

    def test_burstgpt_format_is_detected(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        self.assertEqual(res["format"], "burstgpt")

    def test_mooncake_format_is_detected(self) -> None:
        res = self.analyse("trace.jsonl", write_mooncake)
        self.assertEqual(res["format"], "mooncake_jsonl")

    def test_chutes_format_and_float_tokens(self) -> None:
        """Chutes CSV slices carry 1970-normalized ISO timestamps and float token counts."""
        csv = self.analyse("burstgpt.csv", write_burstgpt)
        chutes = self.analyse("chutes.csv", write_chutes)
        self.assertEqual(chutes["format"], "chutes")
        self.assertIn("t_start_raw", chutes)
        self.assertNotIn("t_start_utc", chutes)
        for field in ("requests", "duration_seconds", "mean_rps",
                      "longest_quiet_bins", "requests_per_bin",
                      "first_difference", "input_tokens", "output_tokens"):
            with self.subTest(field=field):
                self.assertEqual(chutes[field], csv[field])

    def test_chutes_empty_and_nan_tokens_do_not_drop_arrivals(self) -> None:
        trace = os.path.join(self.tmp.name, "chutes_nulls.csv")
        write_chutes(trace)
        with open(trace, "a", encoding="utf-8") as fh:
            fh.write("999,chat,chute-test-1,u1_0001,1,i0001,"
                     "1970-01-01T00:12:30,1970-01-01T00:12:31,,NaN,,\n")
            fh.write("1000,chat,chute-test-1,u1_0001,1,i0001,"
                     "1970-01-01T00:12:40,1970-01-01T00:12:41,-5.0,inf,,\n")
        out = os.path.join(self.tmp.name, "stats.json")
        run("analyze_trace.py", trace, "--json", out)
        with open(out, encoding="utf-8") as fh:
            res = json.load(fh)
        self.assertEqual(res["requests"], N_REQUESTS + 2)
        self.assertEqual(res["skipped_rows"], 0)
        self.assertEqual(res["input_tokens"]["count"], N_REQUESTS)
        self.assertEqual(res["output_tokens"]["count"], N_REQUESTS)

    def test_output_carries_no_local_path(self) -> None:
        """The JSON is meant to be shared; it must not leak the caller's paths."""
        res = self.analyse("trace.csv", write_burstgpt)
        self.assertEqual(res["file"], "trace.csv")
        self.assertNotIn(self.tmp.name, json.dumps(res))

    def test_span_and_request_count(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        self.assertEqual(res["requests"], N_REQUESTS)
        self.assertAlmostEqual(res["duration_seconds"], DURATION, places=3)
        self.assertAlmostEqual(res["mean_rps"], N_REQUESTS / DURATION, places=4)
        self.assertEqual(res["out_of_order_rows"], 0)

    def test_arrival_rate_per_bin(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        rate = res["requests_per_bin"]
        self.assertEqual(rate["bins"], N_BINS)
        self.assertEqual(rate["max"], MAX_PER_BIN)
        self.assertEqual(rate["min"], 0)
        self.assertEqual(rate["min_nonzero"], 1)
        self.assertAlmostEqual(rate["mean"], round(N_REQUESTS / N_BINS, 2), places=2)
        self.assertAlmostEqual(rate["request_weighted_mean"],
                               REQUEST_WEIGHTED_MEAN, places=2)

    def test_quiet_stretch_and_zero_bins(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        self.assertEqual(res["peak_to_trough"]["zero_bins"], ZERO_BINS)
        self.assertEqual(res["longest_quiet_bins"], LONGEST_QUIET_BINS)
        self.assertAlmostEqual(res["longest_quiet_minutes"],
                               LONGEST_QUIET_BINS * BIN_S / 60, places=2)

    def test_first_difference(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        diff = res["first_difference"]
        self.assertEqual(diff["max_rise"], MAX_RISE)
        self.assertEqual(diff["max_fall"], MAX_FALL)

    def test_token_quantiles_are_nearest_rank(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt)
        for field, expect in (("input_tokens", INPUT_EXPECT),
                              ("output_tokens", OUTPUT_EXPECT)):
            with self.subTest(field=field):
                got = res[field]
                self.assertEqual(got["count"], N_REQUESTS)
                for name, want in expect.items():
                    self.assertAlmostEqual(got[name], want, places=2,
                                           msg=f"{field}.{name}")

    def test_same_arrivals_give_same_statistics_in_either_format(self) -> None:
        """A CSV in seconds and a JSONL in milliseconds describe one trace."""
        csv = self.analyse("trace.csv", write_burstgpt)
        jsonl = self.analyse("trace.jsonl", write_mooncake)
        for field in ("requests", "duration_seconds", "mean_rps",
                      "longest_quiet_bins", "requests_per_bin",
                      "first_difference", "input_tokens", "output_tokens"):
            with self.subTest(field=field):
                self.assertEqual(csv[field], jsonl[field])

    def test_bin_width_changes_the_measured_peak(self) -> None:
        """The headline point of these tools: a peak ratio needs its window."""
        coarse = self.analyse("trace.csv", write_burstgpt, "--bin", "120")
        fine = self.analyse("trace.csv", write_burstgpt, "--bin", "10")
        self.assertEqual(coarse["requests_per_bin"]["bins"], 6)
        self.assertGreater(coarse["requests_per_bin"]["max"], MAX_PER_BIN)
        self.assertLessEqual(fine["requests_per_bin"]["max"], MAX_PER_BIN)

    def test_unparsable_rows_are_skipped_and_counted(self) -> None:
        """A bad line must not abort the run, nor vanish from the accounting.

        Silently dropping rows would leave every statistic computed over an
        unknown subset, so the count is part of the output.
        """
        trace = os.path.join(self.tmp.name, "trace.jsonl")
        write_mooncake(trace)
        with open(trace, "a", encoding="utf-8") as fh:
            fh.write('{"timestamp": 999000, "input_length": 5\n')       # truncated
            fh.write('{"input_length": 7, "output_length": 1}\n')       # no timestamp
            fh.write('{"timestamp": "not-a-number"}\n')                 # unusable
            fh.write("\n")                                              # blank, not a row
        out = os.path.join(self.tmp.name, "stats.json")
        run("analyze_trace.py", trace, "--json", out)
        with open(out, encoding="utf-8") as fh:
            res = json.load(fh)
        self.assertEqual(res["requests"], N_REQUESTS)
        self.assertEqual(res["skipped_rows"], 3)

    def test_unparsable_csv_rows_are_skipped_and_counted(self) -> None:
        trace = os.path.join(self.tmp.name, "trace.csv")
        write_burstgpt(trace)
        with open(trace, "a", encoding="utf-8") as fh:
            fh.write("not-a-timestamp,test-model,1,1,2,Conversation log\n")
            fh.write("too,few\n")
            fh.write("\n")                                              # blank, not a row
        out = os.path.join(self.tmp.name, "stats.json")
        run("analyze_trace.py", trace, "--json", out)
        with open(out, encoding="utf-8") as fh:
            res = json.load(fh)
        self.assertEqual(res["requests"], N_REQUESTS)
        self.assertEqual(res["skipped_rows"], 2)

    def test_clean_trace_reports_no_skips(self) -> None:
        self.assertEqual(self.analyse("trace.csv", write_burstgpt)["skipped_rows"], 0)

    def test_token_minimum_when_every_value_exceeds_the_cap(self) -> None:
        """With nothing under the cap the minimum comes from the overflow list.

        It has to be the smallest of those values; reporting the largest would
        make min exceed p1 and read as a wider spread than the trace has.
        """
        res = self.analyse("trace.csv", write_over_cap)
        tok = res["input_tokens"]
        self.assertEqual(tok["min"], TOKEN_CAP + 100)
        self.assertEqual(tok["max"], TOKEN_CAP + 900)
        self.assertLessEqual(tok["min"], tok["p1"])

    def test_limit_stops_early(self) -> None:
        res = self.analyse("trace.csv", write_burstgpt, "--limit", "10")
        self.assertEqual(res["requests"], 10)


class PlotTracesTest(unittest.TestCase):
    """plot_traces.py: several traces in, figures and one JSON out."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.cache = os.path.join(self.tmp.name, "cache")
        self.out = os.path.join(self.tmp.name, "figures")
        self.csv = os.path.join(self.tmp.name, "a.csv")
        self.jsonl = os.path.join(self.tmp.name, "b.jsonl")
        write_burstgpt(self.csv)
        write_mooncake(self.jsonl)

    def plot(self, *extra: str) -> dict:
        run("plot_traces.py",
            "--trace", f"CSV trace={self.csv}",
            "--trace", f"JSONL trace={self.jsonl}",
            "--out-dir", self.out, "--cache-dir", self.cache, *extra)
        with open(os.path.join(self.out, "trace_stats.json"), encoding="utf-8") as fh:
            return json.load(fh)

    def test_statistics_only(self) -> None:
        res = self.plot("--no-plots")
        self.assertEqual(sorted(res["traces"]), ["csv_trace", "jsonl_trace"])
        for key in ("csv_trace", "jsonl_trace"):
            with self.subTest(trace=key):
                s = res["traces"][key]
                self.assertEqual(s["requests"], N_REQUESTS)
                self.assertAlmostEqual(s["duration_seconds"], DURATION, places=3)
                # Relative timestamps: no absolute origin to fold a day onto.
                self.assertFalse(s["absolute_time"])
        self.assertFalse(os.path.exists(os.path.join(self.out, "fig01_arrival_aligned_1h.png")))

    def test_agrees_with_analyze_trace(self) -> None:
        """Both tools import the same readers, so the basics must not diverge."""
        stats = os.path.join(self.tmp.name, "single.json")
        run("analyze_trace.py", self.csv, "--json", stats)
        with open(stats, encoding="utf-8") as fh:
            single = json.load(fh)
        both = self.plot("--no-plots")["traces"]["csv_trace"]
        self.assertEqual(both["requests"], single["requests"])
        self.assertAlmostEqual(both["duration_seconds"], single["duration_seconds"], places=3)
        self.assertAlmostEqual(both["mean_rps"], single["mean_rps"], places=4)
        self.assertEqual(both["first_difference"]["60"]["max_rise"],
                         single["first_difference"]["max_rise"])

    def test_figures_are_written(self) -> None:
        self.plot()
        pngs = sorted(f for f in os.listdir(self.out) if f.endswith(".png"))
        self.assertIn("fig01_arrival_aligned_1h.png", pngs)
        self.assertIn("fig03_peak_ratios_vs_window.png", pngs)
        # One full-span panel per trace, named after its label.
        self.assertIn("fig02a_csv_trace_full_span.png", pngs)
        self.assertIn("fig02b_jsonl_trace_full_span.png", pngs)
        for name in pngs:
            with self.subTest(figure=name):
                self.assertGreater(os.path.getsize(os.path.join(self.out, name)), 1000)

    def test_output_carries_no_local_path(self) -> None:
        res = self.plot("--no-plots")
        self.assertNotIn(self.tmp.name, json.dumps(res))
        self.assertEqual(res["traces"]["csv_trace"]["file"], "a.csv")

    def test_cache_is_reused_then_invalidated(self) -> None:
        self.plot("--no-plots")
        cached = sorted(os.listdir(self.cache))
        self.assertEqual(len(cached), 2, cached)
        self.plot("--no-plots")
        self.assertEqual(sorted(os.listdir(self.cache)), cached,
                         "an unchanged trace must reuse its cache entry")
        # A changed trace must not be served from the stale entry.
        with open(self.csv, "a", encoding="utf-8") as fh:
            fh.write("800,test-model,100,1,101,Conversation log\n")
        os.utime(self.csv, (0, 0))   # mtime granularity can be coarse
        res = self.plot("--no-plots")
        self.assertEqual(len(os.listdir(self.cache)), 3,
                         "a changed trace must get a new cache entry")
        self.assertEqual(res["traces"]["csv_trace"]["requests"], N_REQUESTS + 1)

    def test_window_whose_complete_bins_hold_no_requests(self) -> None:
        """An all-empty span of complete bins must not divide by zero."""
        trace = os.path.join(self.tmp.name, "gap.csv")
        write_empty_middle_hour(trace)
        run("plot_traces.py", "--trace", f"gap={trace}",
            "--out-dir", self.out, "--cache-dir", self.cache, "--no-plots")
        with open(os.path.join(self.out, "trace_stats.json"), encoding="utf-8") as fh:
            s = json.load(fh)["traces"]["gap"]
        hour = s["by_window_complete_bins"]["3600"]
        self.assertEqual(hour["bins"], 1)
        self.assertEqual(hour["requests"], 0)
        # None rather than 0.0: with no requests there is no rate to report.
        self.assertIsNone(hour["request_weighted_mean"])

    def test_a_trace_argument_is_required(self) -> None:
        proc = subprocess.run(
            [sys.executable, os.path.join(TOOLS, "plot_traces.py")],
            capture_output=True, text=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("--trace", proc.stderr)

    def test_duplicate_labels_are_rejected(self) -> None:
        proc = subprocess.run(
            [sys.executable, os.path.join(TOOLS, "plot_traces.py"),
             "--trace", f"same={self.csv}", "--trace", f"SAME={self.jsonl}",
             "--out-dir", self.out, "--cache-dir", self.cache, "--no-plots"],
            capture_output=True, text=True)
        self.assertNotEqual(proc.returncode, 0)

    def test_missing_file_is_reported(self) -> None:
        proc = subprocess.run(
            [sys.executable, os.path.join(TOOLS, "plot_traces.py"),
             "--trace", f"gone={os.path.join(self.tmp.name, 'nope.csv')}",
             "--out-dir", self.out, "--cache-dir", self.cache, "--no-plots"],
            capture_output=True, text=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("not found", proc.stderr)

    def test_chutes_slice_works_end_to_end(self) -> None:
        chutes = os.path.join(self.tmp.name, "chutes.csv")
        write_chutes(chutes)
        run("plot_traces.py",
            "--trace", f"Chutes slice={chutes}",
            "--out-dir", self.out, "--cache-dir", self.cache, "--no-plots")
        with open(os.path.join(self.out, "trace_stats.json"), encoding="utf-8") as fh:
            s = json.load(fh)["traces"]["chutes_slice"]
        self.assertEqual(s["requests"], N_REQUESTS)
        self.assertFalse(s["absolute_time"])
        self.assertEqual(s["input_tokens"]["p50"], INPUT_EXPECT["p50"])
        self.assertEqual(s["output_tokens"]["p50"], OUTPUT_EXPECT["p50"])


class FetchChutesTest(unittest.TestCase):
    """fetch_chutes.py: SQL builder and shard-range validation (no DuckDB needed)."""

    def test_list_models_print_sql(self) -> None:
        proc = run("fetch_chutes.py", "list-models", "--search", "DeepSeek",
                   "--limit", "5", "--print-sql")
        self.assertIn("chute_models.parquet", proc.stdout)
        self.assertIn("lower(name) LIKE '%deepseek%'", proc.stdout)
        self.assertIn("LIMIT 5", proc.stdout)

    def test_extract_print_sql_with_shards_and_filters(self) -> None:
        proc = run("fetch_chutes.py", "extract",
                   "--shards", "0-1,44",
                   "--chute-id", "cid-a",
                   "--function", "chat",
                   "--function", "chat_stream",
                   "--start-day", "1",
                   "--end-day", "8",
                   "--print-sql")
        sql = proc.stdout
        self.assertIn("train-00000-of-00045.parquet", sql)
        self.assertIn("train-00001-of-00045.parquet", sql)
        self.assertIn("train-00044-of-00045.parquet", sql)
        self.assertIn("chute_id IN ('cid-a')", sql)
        self.assertIn("function_name IN ('chat', 'chat_stream')", sql)
        self.assertIn("it IS NOT NULL AND ot IS NOT NULL", sql)
        self.assertIn("ORDER BY started_at", sql)

    def test_extract_rejects_out_of_range_shard(self) -> None:
        proc = subprocess.run(
            [sys.executable, os.path.join(TOOLS, "fetch_chutes.py"),
             "extract", "--shards", "0-99", "--print-sql"],
            capture_output=True, text=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("out of range", proc.stderr)


if __name__ == "__main__":
    unittest.main()
