import csv
import json
import math
import os
import random
import tempfile
import unittest

from generator.workload_generator import trace_profiler as tp


class ParseTimestampTest(unittest.TestCase):
    def test_every_iso_spelling_in_the_public_traces(self):
        for raw in ("2023-11-16 18:15:46.6805900",        # 7 fractional digits
                    "2024-05-12 00:00:00.001163+00:00",   # 6 digits and an offset
                    "2024-10-15T12:00:00.269Z",           # T separator, Z suffix
                    "2024-10-15 13:20:48.76+00:00",       # 2 digits: rejected before padding
                    "2024-10-15 13:20:48+00:00"):         # no fraction
            self.assertGreater(tp.parse_timestamp(raw), 1.0e9, raw)

    def test_a_bare_number_is_seconds(self):
        self.assertEqual(tp.parse_timestamp("5"), 5.0)


class ChooseBinTest(unittest.TestCase):
    def test_a_sparse_trace_widens_the_bin(self):
        # 0.04 req/s would put about one arrival in a 30 s bin
        wide = tp.choose_bin(duration_s=86400, n_requests=3109, requested_bin_s=30.0)
        self.assertGreater(wide, 30.0)

    def test_a_busy_trace_keeps_the_requested_bin(self):
        narrow = tp.choose_bin(duration_s=86400, n_requests=2480669, requested_bin_s=30.0)
        self.assertAlmostEqual(narrow, 30.0, places=6)

    def test_the_bin_never_leaves_fewer_than_the_minimum_number_of_bins(self):
        bin_s = tp.choose_bin(duration_s=3600, n_requests=10, requested_bin_s=30.0)
        self.assertLessEqual(bin_s, 3600 / tp.MIN_BINS + 1e-6)


class FindBurstsTest(unittest.TestCase):
    def test_a_square_wave_gives_one_burst_with_its_height_and_length(self):
        rate = [1.0] * 30 + [8.0] * 12 + [1.0] * 30
        bursts = tp.find_bursts(rate, 10.0, 1.0)
        self.assertEqual(len(bursts), 1)
        self.assertAlmostEqual(bursts[0].hold_s, 120.0)
        self.assertAlmostEqual(bursts[0].peak_rate, 8.0)

    def test_a_bump_below_the_multiple_is_not_a_burst(self):
        self.assertEqual(tp.find_bursts([2.0] * 20 + [3.0] * 10 + [2.0] * 20, 10.0, 2.0), [])

    def test_two_separated_bursts_stay_separate(self):
        rate = [1.0] * 10 + [6.0] * 5 + [1.0] * 20 + [6.0] * 5 + [1.0] * 10
        bursts = tp.find_bursts(rate, 10.0, 1.0)
        self.assertEqual(len(bursts), 2)
        self.assertAlmostEqual(bursts[1].start_s - bursts[0].end_s, 200.0)

    def test_a_zero_base_falls_back_to_the_mean_rate(self):
        # Idle in most bins: 2 x base is 0, which would admit one stray arrival as a burst
        rate = [0.0] * 100 + [0.01] + [0.0] * 100 + [5.0] * 5
        self.assertEqual(len(tp.find_bursts(rate, 10.0, 0.0)), 2)
        self.assertEqual(
            len(tp.find_bursts(rate, 10.0, 0.0, mean_rate=sum(rate) / len(rate))), 1)

    def test_a_real_base_is_unchanged_by_the_fallback(self):
        rate = [2.0] * 30 + [9.0] * 6 + [2.0] * 30
        mean = sum(rate) / len(rate)
        self.assertEqual(tp.find_bursts(rate, 10.0, 2.0),
                         tp.find_bursts(rate, 10.0, 2.0, mean_rate=mean))


class LengthMixTest(unittest.TestCase):
    def test_lognormal_sigma_is_recovered(self):
        rng = random.Random(7)
        values = [max(1, int(math.exp(rng.gauss(math.log(500), 0.8)))) for _ in range(20000)]
        mean, sigma = tp.lognormal_stats(values)
        self.assertAlmostEqual(sigma, 0.8, delta=0.05)
        self.assertAlmostEqual(mean, 500 * math.exp(0.8 ** 2 / 2), delta=0.1 * mean)


def write_trace(arrivals, path, input_tokens=400, output_tokens=120):
    with open(path, "w", encoding="utf-8", newline="") as f:
        writer = csv.writer(f)
        writer.writerow(["timestamp", "input_tokens", "output_tokens"])
        for t in arrivals:
            writer.writerow([f"{t:.4f}", input_tokens, output_tokens])


def poisson_arrivals(rate_fn, duration_s, seed):
    """Thinning: arrivals at the local rate, independent of any generator in this repo."""
    rng = random.Random(seed)
    peak = max(rate_fn(t) for t in range(int(duration_s)))
    out, t = [], 0.0
    while t < duration_s:
        t += rng.expovariate(peak)
        if t < duration_s and rng.random() < rate_fn(t) / peak:
            out.append(t)
    return out


class RoundTripTest(unittest.TestCase):
    """Feed in a known shape, check the measurement recovers it.

    The arrival generator here is deliberately independent of workload_generator, so the test
    checks the profiler and not a shared convention.
    """

    @classmethod
    def setUpClass(cls):
        base, peak, hold, gap, count = 2.0, 12.0, 300.0, 900.0, 4

        def rate_fn(t):
            for i in range(count):
                start = 600.0 + i * (hold + gap)
                if start <= t < start + hold:
                    return peak
            return base

        cls.temp_dir = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.temp_dir.cleanup)
        path = os.path.join(cls.temp_dir.name, "rt.csv")
        write_trace(poisson_arrivals(rate_fn, 7200.0, seed=11), path)
        cls.profile = tp.profile(path, name="rt", hours=None, bin_s=30.0)
        cls.expected = dict(base=base, peak=peak, hold=hold, count=count)

    def test_recovers_the_base_rate(self):
        self.assertAlmostEqual(self.profile.base_rate, self.expected["base"], delta=0.6)

    def test_recovers_the_peak_rate(self):
        self.assertAlmostEqual(self.profile.peak_p50, self.expected["peak"],
                               delta=0.3 * self.expected["peak"])

    def test_recovers_the_burst_count(self):
        self.assertEqual(self.profile.n_bursts, self.expected["count"])

    def test_recovers_the_hold_length(self):
        self.assertAlmostEqual(self.profile.hold_p50, self.expected["hold"], delta=90.0)

    def test_recovers_the_length_mix(self):
        self.assertAlmostEqual(self.profile.input_mean, 400.0, delta=1.0)
        self.assertAlmostEqual(self.profile.input_sigma, 0.0, delta=1e-6)

    def test_a_poisson_trace_reads_back_as_cv_about_one(self):
        self.assertAlmostEqual(self.profile.arrival_cv, 1.0, delta=0.3)


class JsonlTest(unittest.TestCase):
    def test_blank_and_trailing_lines_do_not_raise(self):
        """Published jsonl traces routinely end with a newline."""
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        path = os.path.join(temp_dir.name, "t.jsonl")
        with open(path, "w", encoding="utf-8") as f:
            for i in range(0, 600, 2):
                f.write(json.dumps({"timestamp": float(i), "input_tokens": 400,
                                    "output_tokens": 120}) + "\n")
            f.write("\n   \n")
        p = tp.profile(path, hours=None, bin_s=10.0)
        self.assertEqual(p.n_requests, 300)


class TruncationTest(unittest.TestCase):
    """A window is not a characterisation of the trace, and the profile must say so."""

    def setUp(self):
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        self.path = os.path.join(temp_dir.name, "long.csv")
        write_trace([float(i) for i in range(0, 7200, 2)], self.path)

    def test_a_window_shorter_than_the_trace_is_flagged(self):
        p = tp.profile(self.path, hours=0.5, bin_s=10.0)
        self.assertTrue(p.truncated)
        self.assertTrue(any("not all of it" in n for n in p.notes))

    def test_reading_the_whole_trace_is_not_flagged(self):
        p = tp.profile(self.path, hours=None, bin_s=10.0)
        self.assertFalse(p.truncated)
        self.assertFalse(any("not all of it" in n for n in p.notes))


class RateConditionalCvTest(unittest.TestCase):
    def test_a_two_rate_poisson_trace_still_reads_about_one(self):
        """The whole point of conditioning: a slow stretch followed by a fast one is Poisson
        throughout, so the burstiness estimate must not pick up the rate change."""
        def rate_fn(t):
            return 2.0 if t < 1800 else 12.0
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        path = os.path.join(temp_dir.name, "two.csv")
        write_trace(poisson_arrivals(rate_fn, 3600.0, seed=5), path)
        p = tp.profile(path, hours=None, bin_s=30.0)
        self.assertAlmostEqual(p.arrival_cv, 1.0, delta=0.3)


def make_profile(**kw):
    base = dict(name="x", duration_s=7200.0, bin_s=30.0, n_requests=1000, mean_rate=3.0,
                base_rate=2.0, n_bursts=4, peak_p50=6.0, peak_p90=7.0, hold_p50=600.0,
                hold_p90=700.0, gap_p10=800.0, gap_p50=900.0, ramp_p50=60.0, arrival_cv=1.0,
                duty_cycle=0.5, swing_ratio=None, input_mean=400.0, input_sigma=0.5,
                output_mean=120.0, output_sigma=0.5)
    base.update(kw)
    return tp.TraceProfile(**base)


class ClassifyTest(unittest.TestCase):
    def test_no_burst_and_no_swing_is_flat(self):
        cls, _ = tp.classify(make_profile(n_bursts=0, peak_p50=None, arrival_cv=1.05))
        self.assertEqual(cls, "flat")

    def test_a_slow_swing_without_bursts_is_diurnal(self):
        cls, _ = tp.classify(make_profile(n_bursts=0, peak_p50=None, swing_ratio=1.6))
        self.assertEqual(cls, "diurnal")

    def test_flat_rate_with_high_inter_arrival_cv_is_micro_bursty(self):
        cls, notes = tp.classify(make_profile(n_bursts=0, peak_p50=None, arrival_cv=4.4))
        self.assertEqual(cls, "micro_bursty")
        self.assertTrue(any("finer than the bin" in n for n in notes))

    def test_a_near_zero_base_is_onoff(self):
        cls, _ = tp.classify(make_profile(base_rate=0.05, peak_p50=100.0))
        self.assertEqual(cls, "onoff")

    def test_short_bursts_between_long_quiet_stretches_are_spiky(self):
        cls, _ = tp.classify(make_profile(hold_p50=60.0, gap_p50=1800.0))
        self.assertEqual(cls, "spiky")

    def test_a_long_burst_is_a_plateau_not_a_spike(self):
        cls, _ = tp.classify(make_profile(hold_p50=5000.0, gap_p50=6000.0))
        self.assertEqual(cls, "plateau")

    def test_too_few_bursts_refuses_to_name_a_shape(self):
        cls, notes = tp.classify(make_profile(n_bursts=1))
        self.assertEqual(cls, "too_few_bursts")
        self.assertTrue(any("longer window" in n for n in notes))

    def test_an_undefined_peak_over_base_is_stated_not_printed_as_infinity(self):
        _, notes = tp.classify(make_profile(base_rate=0.0, peak_p50=5.0))
        self.assertTrue(any("undefined" in n for n in notes))
        self.assertFalse(any("inf" in n.lower() for n in notes))


class SineMismatchTest(unittest.TestCase):
    """A sine with A <= B peaks at 2B and sits above its mean half the time."""

    def test_a_sine_shaped_trace_reports_no_mismatch(self):
        self.assertEqual(tp.sine_mismatch(make_profile(mean_rate=3.0, peak_p50=5.0,
                                                       duty_cycle=0.5, base_rate=1.0)), [])

    def test_a_peak_above_twice_the_mean_is_flagged(self):
        reasons = tp.sine_mismatch(make_profile(mean_rate=3.0, peak_p50=30.0, duty_cycle=0.5))
        self.assertTrue(any("peaks at" in r for r in reasons))

    def test_a_low_duty_cycle_is_flagged(self):
        reasons = tp.sine_mismatch(make_profile(mean_rate=3.0, peak_p50=4.0, duty_cycle=0.1))
        self.assertTrue(any("above its own mean" in r for r in reasons))

    def test_a_fully_idle_trace_is_flagged(self):
        reasons = tp.sine_mismatch(make_profile(mean_rate=3.0, peak_p50=4.0, duty_cycle=0.5,
                                                base_rate=0.0))
        self.assertTrue(any("fully idle" in r for r in reasons))


class TrafficConfigTest(unittest.TestCase):
    def test_the_emitted_config_has_exactly_the_documented_keys(self):
        cfg = tp.to_traffic_config(make_profile())["traffic_config"]
        self.assertEqual(set(cfg), {"fluctuate", "mean", "noise", "period_len_ms", "only_rise"})

    def test_the_amplitude_never_exceeds_the_mean(self):
        """A > B would make the sine go negative."""
        cfg = tp.to_traffic_config(make_profile(mean_rate=3.0, peak_p50=100.0))["traffic_config"]
        self.assertLessEqual(cfg["fluctuate"], cfg["mean"])

    def test_measured_period_in_milliseconds_has_a_one_second_minimum(self):
        for hold_s, gap_s, expected_ms in (
            (0.25, 0.25, 1000),
            (0.5, 0.75, 1250),
            (30.0, 30.0, 60_000),
            (300.0, 900.0, 1_200_000),
        ):
            with self.subTest(hold_s=hold_s, gap_s=gap_s):
                p = make_profile(hold_p50=hold_s, gap_p50=gap_s)
                cfg = tp.to_traffic_config(p)["traffic_config"]
                self.assertEqual(cfg["period_len_ms"], expected_ms)

    def test_period_falls_back_to_one_day_for_a_slow_swing(self):
        p = make_profile(hold_p50=None, gap_p50=None, swing_ratio=1.6)
        cfg = tp.to_traffic_config(p)["traffic_config"]
        self.assertEqual(cfg["period_len_ms"], 86_400_000)

    def test_period_falls_back_to_trace_duration_without_a_gap_or_swing(self):
        p = make_profile(duration_s=360.0, hold_p50=30.0, gap_p50=None)
        cfg = tp.to_traffic_config(p)["traffic_config"]
        self.assertEqual(cfg["period_len_ms"], 360_000)

    def test_the_config_matches_the_example_in_the_repository(self):
        example = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(tp.__file__))),
                               "workload_generator", "config", "examples", "traffic-config.json")
        import json
        with open(example, encoding="utf-8") as f:
            keys = set(json.load(f))
        self.assertEqual(set(tp.to_traffic_config(make_profile())["traffic_config"]), keys)


if __name__ == "__main__":
    unittest.main()
