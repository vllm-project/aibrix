import math
import random

import pytest

from mock_engine import (
    Engine,
    EngineRequest,
    get_profile,
    render_prometheus,
    run_to_completion,
)


def req(rid, inp, out, group=None, prefix=0):
    return EngineRequest(rid, inp, out, prefix_group=group, prefix_len=prefix)


def drive(engine, arrivals, allow_macro):
    """Minimal event loop: arrivals [(t, request)] sorted by t."""
    arrivals = list(arrivals)
    idx = 0
    now = 0.0
    end = None
    while True:
        next_t = arrivals[idx][0] if idx < len(arrivals) else math.inf
        if end is None:
            if idx >= len(arrivals):
                return now
            now = max(now, next_t)
            while idx < len(arrivals) and arrivals[idx][0] <= now:
                engine.add_request(arrivals[idx][1], now)
                idx += 1
            end = engine.begin(now, allow_macro=allow_macro)
        elif next_t < end:
            if allow_macro:
                end = engine.interrupt(next_t)
            engine.add_request(arrivals[idx][1], next_t)
            idx += 1
            if end is None:  # a macro step boundary fell exactly on the arrival
                now = next_t
                end = engine.begin(now, allow_macro=allow_macro)
        else:
            engine.complete(end)
            now = end
            end = engine.begin(now, allow_macro=allow_macro)


def test_single_request_matches_formula():
    p = get_profile("toy")
    e = Engine(p)
    r = req("r", 100, 5)
    e.add_request(r, 0.0)
    run_to_completion(e)
    prefill = p.c0 + p.a * 100
    decode = p.c0 + p.c1
    assert r.ttft == pytest.approx(prefill)
    assert r.mean_itl == pytest.approx(decode)
    assert r.finish == pytest.approx(prefill + 4 * decode)
    assert e.stats.generation_tokens == 5
    assert e.stats.prompt_tokens == 100


def test_chunked_prefill_uses_token_budget():
    p = get_profile("toy")  # budget 1024
    e = Engine(p)
    r = req("r", 2500, 1)
    e.add_request(r, 0.0)
    run_to_completion(e)
    expected = 2 * (p.c0 + p.a * 1024) + (p.c0 + p.a * (2500 - 2048))
    assert r.ttft == pytest.approx(expected)
    assert e.stats.steps == 3


def test_prefill_attention_term_matches_quadratic_form():
    p = get_profile("toy").with_overrides(b=1e-8, max_num_batched_tokens=100000)
    e = Engine(p)
    r = req("r", 3000, 1)
    e.add_request(r, 0.0)
    run_to_completion(e)
    m = 3000
    assert r.ttft == pytest.approx(p.c0 + p.a * m + p.b * m * (m + 1) / 2)


def test_decode_step_time_with_context():
    p = get_profile("toy").with_overrides(c2=1e-6)
    e = Engine(p)
    reqs = [req("a", 100, 3), req("b", 300, 3)]
    for r in reqs:
        e.add_request(r, 0.0)
    run_to_completion(e)
    # second step: both decode, contexts 100+1 and 300+1
    expected_step = p.c0 + 2 * p.c1 + p.c2 * (101 + 301)
    first = p.c0 + p.a * 400
    assert reqs[0].first_token == pytest.approx(first)
    assert reqs[0].finish - reqs[0].first_token == pytest.approx(
        expected_step + (p.c0 + 2 * p.c1 + p.c2 * (102 + 302))
    )


def test_prefill_in_same_step_slows_decode():
    p = get_profile("toy")
    e = Engine(p)
    a = req("a", 10, 50)
    e.add_request(a, 0.0)
    end = e.begin(0.0)
    e.complete(end)  # a emitted its first token
    b = req("b", 800, 2)
    e.add_request(b, end)
    step_end = e.begin(end)
    e.complete(step_end)
    assert step_end - end == pytest.approx(p.c0 + p.c1 + p.a * 800)
    assert a.max_itl == pytest.approx(p.c0 + p.c1 + p.a * 800)


def test_prefix_cache_hit_skips_compute():
    p = get_profile("toy")
    e = Engine(p)
    first = req("1", 600, 1, group="sys", prefix=512)
    e.add_request(first, 0.0)
    t = run_to_completion(e)
    second = req("2", 600, 1, group="sys", prefix=512)
    e.add_request(second, t)
    run_to_completion(e, start=t)
    assert first.ttft == pytest.approx(p.c0 + p.a * 600)
    assert second.cached_tokens == 512
    assert second.ttft == pytest.approx(p.c0 + p.a * 88)
    assert e.stats.prefix_hits == 512


def test_kv_exhaustion_preempts_and_recovers():
    p = get_profile("toy").with_overrides(num_kv_blocks=20)  # 320 tokens
    e = Engine(p)
    reqs = [req(str(i), 100, 120) for i in range(3)]
    for r in reqs:
        e.add_request(r, 0.0)
    run_to_completion(e)
    assert e.stats.preemptions > 0
    assert all(r.done and r.num_output == 120 for r in reqs)
    assert e.stats.generation_tokens >= 360
    assert e.free_blocks + e.evictable_blocks == p.num_kv_blocks
    assert max(r.max_itl for r in reqs) > 2 * (p.c0 + 3 * p.c1)


def test_kv_admission_blocks_until_space():
    p = get_profile("toy").with_overrides(num_kv_blocks=10)  # 160 tokens
    e = Engine(p)
    big = req("big", 150, 5)
    small = req("small", 100, 5)
    e.add_request(big, 0.0)
    e.add_request(small, 0.0)
    run_to_completion(e)
    assert small.first_scheduled >= big.finish - 1e-12 or e.stats.preemptions > 0
    assert big.done and small.done


@pytest.mark.parametrize("seed", [1, 2, 3])
def test_macro_steps_match_stepwise(seed):
    rng = random.Random(seed)
    p = get_profile("dense-8b-h100-roofline")
    arrivals = []
    t = 0.0
    for i in range(60):
        t += rng.expovariate(8.0)
        arrivals.append((t, i, rng.randint(50, 3000), rng.randint(1, 400), rng.choice([None, "g1", "g2"])))

    def build():
        return [(t, req(str(i), inp, out, group=g, prefix=256 if g else 0)) for t, i, inp, out, g in arrivals]

    slow, fast = Engine(p), Engine(p)
    slow_reqs, fast_reqs = build(), build()
    drive(slow, slow_reqs, allow_macro=False)
    drive(fast, fast_reqs, allow_macro=True)
    assert fast.stats.steps == slow.stats.steps
    assert fast.stats.generation_tokens == slow.stats.generation_tokens
    for (_, a), (_, b) in zip(slow_reqs, fast_reqs):
        assert b.first_token == pytest.approx(a.first_token, abs=1e-9)
        assert b.finish == pytest.approx(a.finish, abs=1e-9)
        assert b.max_itl == pytest.approx(a.max_itl, abs=1e-9)
    assert fast.stats.itl.count == slow.stats.itl.count
    assert fast.stats.itl.sum == pytest.approx(slow.stats.itl.sum)


def test_macro_steps_match_stepwise_under_kv_pressure():
    rng = random.Random(7)
    p = get_profile("toy").with_overrides(num_kv_blocks=200, c2=1e-6)
    spec = [(i * 0.05, i, rng.randint(50, 500), rng.randint(20, 300)) for i in range(40)]
    slow_reqs = [(t, req(str(i), a, b)) for t, i, a, b in spec]
    fast_reqs = [(t, req(str(i), a, b)) for t, i, a, b in spec]
    slow, fast = Engine(p), Engine(p)
    drive(slow, slow_reqs, allow_macro=False)
    drive(fast, fast_reqs, allow_macro=True)
    assert slow.stats.preemptions > 0
    assert fast.stats.preemptions == slow.stats.preemptions
    for (_, a), (_, b) in zip(slow_reqs, fast_reqs):
        assert b.finish == pytest.approx(a.finish, abs=1e-9)


def test_abort_releases_blocks():
    p = get_profile("toy")
    e = Engine(p)
    for i in range(3):
        e.add_request(req(str(i), 200, 100), 0.0)
    end = e.begin(0.0)
    e.complete(end)
    dropped = e.abort_all(end)
    assert len(dropped) == 3
    assert e.free_blocks == p.num_kv_blocks
    assert not e.has_work


def test_prometheus_output_reflects_state():
    p = get_profile("toy")
    e = Engine(p)
    e.add_request(req("a", 100, 3), 0.0)
    e.add_request(req("b", 100, 3), 0.0)
    end = e.begin(0.0)
    e.complete(end)
    text = render_prometheus(e, "m")
    assert 'vllm:num_requests_running{model_name="m"} 2' in text
    assert 'vllm:num_requests_waiting{model_name="m"} 0' in text
    assert 'vllm:generation_tokens_total{model_name="m"} 2' in text
    assert 'vllm:time_to_first_token_seconds_count{model_name="m"} 2' in text
    assert "vllm:kv_cache_usage_perc" in text


def test_jitter_is_seeded():
    p = get_profile("toy").with_overrides(jitter_sigma=0.2)
    ends = []
    for _ in range(2):
        e = Engine(p, seed=5)
        r = req("r", 100, 20)
        e.add_request(r, 0.0)
        ends.append(run_to_completion(e))
    assert ends[0] == ends[1]


def test_prefix_hit_never_exceeds_request_prefix():
    p = get_profile("toy")
    e = Engine(p)
    first = req("1", 600, 1, group="g", prefix=512)
    e.add_request(first, 0.0)
    t = run_to_completion(e)
    short = req("2", 600, 1, group="g", prefix=96)
    e.add_request(short, t)
    run_to_completion(e, start=t)
    assert short.cached_tokens == 0


def test_oversized_request_is_rejected():
    p = get_profile("toy")
    e = Engine(p)
    r = req("big", p.kv_tokens, 1)
    assert e.add_request(r, 0.0) is False
    assert r.rejected and not e.has_work


def test_arrival_exactly_on_macro_boundary_joins_next_step():
    p = get_profile("toy")
    e = Engine(p)
    a = req("a", 10, 50)
    e.add_request(a, 0.0)
    t = e.begin(0.0)
    e.complete(t)  # first token; a is now pure decode
    assert e.begin(t, allow_macro=True) is not None
    boundary = e._macro_end(t, 3)
    assert e.interrupt(boundary) is None  # no step in flight at an exact boundary
    b = req("b", 100, 1)
    e.add_request(b, boundary)
    end = e.begin(boundary)
    e.complete(end)
    assert b.ttft == pytest.approx(p.c0 + p.c1 + p.a * 100)
    assert a.num_output == 1 + 3 + 1


@pytest.mark.parametrize("first,slope,n", [(0.012, 1e-6, 5000), (0.009, 3e-4, 700), (0.05, 0.0, 30), (0.02, 2e-3, 1)])
def test_linear_histogram_observe_matches_pointwise(first, slope, n):
    from mock_engine import ITL_BUCKETS, LogHistogram, PromHistogram
    a, b = PromHistogram(ITL_BUCKETS), PromHistogram(ITL_BUCKETS)
    la, lb = LogHistogram(), LogHistogram()
    for i in range(n):
        a.observe(first + slope * i, 3)
        la.observe(first + slope * i, 3)
    b.observe_linear(first, slope, n, 3)
    lb.observe_linear(first, slope, n, 3)
    assert b.counts == pytest.approx(a.counts)
    assert b.sum == pytest.approx(a.sum) and b.count == a.count
    assert lb.total == la.total and lb.sum == pytest.approx(la.sum)
    for q in (0.01, 0.5, 0.9, 0.99):
        assert lb.quantile(q) == pytest.approx(la.quantile(q), rel=0.01)
