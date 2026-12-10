"""Step-level mock of a continuous-batching LLM engine (vLLM v1 style).

The engine runs on CPU and does no model work: each scheduler step only
computes how long the step would take on an accelerator, from the tokens it
schedules, and emits tokens when the step ends. The same object is driven by
a virtual clock (an offline simulator) or by the wall clock (engine_server.py).

Scheduling follows the vLLM v1 scheduler at the level that matters for
latency: a per-step token budget, running requests first (decode or prefill
chunks), then FCFS admission from the waiting queue, prefix-cache hits that
skip compute, KV blocks allocated on demand, and recompute preemption of the
most recently admitted request when blocks run out.

Step time model (all coefficients are assumptions until calibrated):

    t_step = c0
           + sum over prefill chunks   a*n + b*(n*ctx + n*(n+1)/2)
           + sum over decode requests  c1 + c2*(ctx + 1)

where n is the chunk length and ctx the tokens already computed.
"""

from __future__ import annotations

import bisect
import math
import random
from collections import deque
from dataclasses import dataclass, field
from typing import Callable, Deque, Dict, List, Optional, Tuple


@dataclass(frozen=True)
class EngineProfile:
    name: str
    c0: float  # s per step
    a: float  # s per computed prefill token
    b: float  # s per prefill token pair (attention)
    c1: float  # s per decode request per step
    c2: float  # s per context token read by a decode request per step
    num_kv_blocks: int
    block_size: int = 16
    max_num_seqs: int = 256
    max_num_batched_tokens: int = 8192
    jitter_sigma: float = 0.0  # lognormal multiplicative noise on step time
    gpus: int = 1  # accelerators per instance, used only for cost accounting

    @property
    def kv_tokens(self) -> int:
        return self.num_kv_blocks * self.block_size

    def with_overrides(self, **kwargs) -> "EngineProfile":
        values = dict(self.__dict__)
        values.update(kwargs)
        return EngineProfile(**values)


# Unless a profile's comment says it was measured, every number below is an
# estimate. See "Batching mock engine" in README.md for how each was derived
# and for the calibration plan.
PROFILES: Dict[str, EngineProfile] = {
    # Round numbers for hand-checked unit tests.
    "toy": EngineProfile(
        name="toy",
        c0=0.010,
        a=0.0001,
        b=0.0,
        c1=0.001,
        c2=0.0,
        num_kv_blocks=1024,
        block_size=16,
        max_num_seqs=64,
        max_num_batched_tokens=1024,
    ),
    # Fast, deterministic profile for functional tests over HTTP.
    "fast": EngineProfile(
        name="fast",
        c0=0.002,
        a=0.000002,
        b=0.0,
        c1=0.0001,
        c2=0.0,
        num_kv_blocks=8192,
    ),
    # 8B dense, GQA (32 layers, 8 KV heads), one 80GB H100. Roofline estimate.
    "dense-8b-h100-roofline": EngineProfile(
        name="dense-8b-h100-roofline",
        c0=0.006,
        a=27e-6,
        b=0.9e-9,
        c1=0.05e-3,
        c2=0.04e-6,
        num_kv_blocks=25000,
        gpus=1,
    ),
    # Qwen3-8B bf16 on one A100-SXM4-40GB, vLLM v0.32.0. Measured, not a roofline
    # estimate: fitted to a per-request ITL sweep of 7804 requests, mean relative
    # error 12%. KV blocks are the engine's own reported capacity for that run.
    "qwen3-8b-a100-measured": EngineProfile(
        name="qwen3-8b-a100-measured",
        c0=0.011250450144008096,
        a=6.203211704160517e-05,
        b=0.0,
        c1=4.808747133580867e-05,
        c2=2.4291019784604644e-07,
        num_kv_blocks=8362,
        block_size=16,
        max_num_seqs=256,
        max_num_batched_tokens=8192,
        gpus=1,
    ),
    # 70B dense, GQA (80 layers, 8 KV heads), TP=4 on 80GB H100s. Roofline estimate.
    "dense-70b-4xh100-roofline": EngineProfile(
        name="dense-70b-4xh100-roofline",
        c0=0.012,
        a=60e-6,
        b=1.1e-9,
        c1=0.1e-3,
        c2=0.025e-6,
        num_kv_blocks=24000,
        gpus=4,
    ),
}


def get_profile(name: str, **overrides) -> EngineProfile:
    if name not in PROFILES:
        raise ValueError(f"unknown engine profile {name!r}; known: {sorted(PROFILES)}")
    profile = PROFILES[name]
    return profile.with_overrides(**overrides) if overrides else profile


class LogHistogram:
    """Sparse log-bucketed histogram with weights (about 0.6% resolution)."""

    BINS_PER_DECADE = 400

    def __init__(self):
        self.counts: Dict[int, float] = {}
        self.total = 0.0
        self.sum = 0.0

    def observe(self, value: float, weight: float = 1.0) -> None:
        if weight <= 0:
            return
        key = -10**9 if value <= 0 else math.floor(math.log10(value) * self.BINS_PER_DECADE)
        self.counts[key] = self.counts.get(key, 0.0) + weight
        self.total += weight
        self.sum += value * weight

    def observe_linear(self, first: float, slope: float, n: int, weight: float = 1.0) -> None:
        """Observe first + slope*i for i in [0, n), each with ``weight``."""
        if n <= 0 or weight <= 0:
            return
        last = first + slope * (n - 1)
        if slope <= 0 or first <= 0 or self._key(first) == self._key(last):
            if slope <= 0 or first <= 0:
                for i in range(n):
                    self.observe(first + slope * i, weight)
                return
            key = self._key(first)
            self.counts[key] = self.counts.get(key, 0.0) + n * weight
        else:
            below = 0  # samples already assigned to lower bins
            key = self._key(first)
            last_key = self._key(last)
            while key < last_key:
                upper = 10 ** ((key + 1) / self.BINS_PER_DECADE)
                lt = min(n, max(0, math.ceil((upper - first) / slope - 1e-12)))
                if lt > below:
                    self.counts[key] = self.counts.get(key, 0.0) + (lt - below) * weight
                    below = lt
                key += 1
            if n > below:
                self.counts[last_key] = self.counts.get(last_key, 0.0) + (n - below) * weight
        self.total += n * weight
        self.sum += weight * (n * first + slope * n * (n - 1) / 2)

    def _key(self, value: float) -> int:
        return math.floor(math.log10(value) * self.BINS_PER_DECADE)

    def merge(self, other: "LogHistogram") -> None:
        for key, count in other.counts.items():
            self.counts[key] = self.counts.get(key, 0.0) + count
        self.total += other.total
        self.sum += other.sum

    def quantile(self, q: float) -> Optional[float]:
        if self.total <= 0:
            return None
        target = q * self.total
        seen = 0.0
        for key in sorted(self.counts):
            seen += self.counts[key]
            if seen >= target - 1e-9:
                if key == -10**9:
                    return 0.0
                return 10 ** ((key + 0.5) / self.BINS_PER_DECADE)
        return 10 ** ((max(self.counts) + 0.5) / self.BINS_PER_DECADE)

    def mean(self) -> Optional[float]:
        return self.sum / self.total if self.total > 0 else None


class PromHistogram:
    """Histogram with fixed Prometheus buckets (``le`` upper bounds)."""

    def __init__(self, buckets: Tuple[float, ...]):
        self.buckets = buckets
        self._per_bucket = [0.0] * (len(buckets) + 1)  # last slot: above every bound
        self.count = 0.0
        self.sum = 0.0

    @property
    def counts(self) -> List[float]:
        """Cumulative counts per bucket, as Prometheus exposes them."""
        out, running = [], 0.0
        for c in self._per_bucket[:-1]:
            running += c
            out.append(running)
        return out

    def observe(self, value: float, weight: float = 1.0) -> None:
        self._per_bucket[bisect.bisect_left(self.buckets, value)] += weight
        self.count += weight
        self.sum += value * weight

    def observe_linear(self, first: float, slope: float, n: int, weight: float = 1.0) -> None:
        """Observe first + slope*i for i in [0, n), each with ``weight``."""
        if n <= 0 or weight <= 0:
            return
        if slope <= 0:
            for i in range(n):
                self.observe(first + slope * i, weight)
            return
        below = 0
        for idx, upper in enumerate(self.buckets):
            le = min(n, max(0, math.floor((upper - first) / slope + 1e-12) + 1))
            if le > below:
                self._per_bucket[idx] += (le - below) * weight
                below = le
            if below >= n:
                break
        if n > below:
            self._per_bucket[-1] += (n - below) * weight
        self.count += n * weight
        self.sum += weight * (n * first + slope * n * (n - 1) / 2)


# Bucket boundaries follow vLLM's own metric definitions.
TTFT_BUCKETS = (0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75,
                1.0, 2.5, 5.0, 7.5, 10.0, 20.0, 40.0, 80.0, 160.0, 640.0, 2560.0)
ITL_BUCKETS = (0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.3, 0.4, 0.5, 0.75, 1.0,
               2.5, 5.0, 7.5, 10.0, 20.0, 40.0, 80.0)
REQUEST_BUCKETS = (0.3, 0.5, 0.8, 1.0, 1.5, 2.0, 2.5, 5.0, 10.0, 15.0, 20.0, 30.0,
                   40.0, 50.0, 60.0, 120.0, 240.0, 480.0, 960.0, 1920.0, 7680.0)
ITERATION_BUCKETS = (1, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384)


@dataclass
class EngineRequest:
    rid: str
    input_len: int
    output_len: int
    prefix_group: Optional[str] = None
    prefix_len: int = 0
    # Filled in by the engine.
    arrival: float = math.nan
    first_scheduled: Optional[float] = None
    first_token: Optional[float] = None
    last_token: Optional[float] = None
    finish: Optional[float] = None
    num_output: int = 0
    num_computed: int = 0
    cached_tokens: int = 0
    preemptions: int = 0
    max_itl: float = 0.0
    aborted: bool = False
    rejected: bool = False
    track: bool = True  # include this request's ITLs in stats.itl_fine
    _own_blocks: int = 0
    _shared: Optional["_CacheEntry"] = None

    def __post_init__(self):
        if self.input_len < 1 or self.output_len < 1:
            raise ValueError("input_len and output_len must be >= 1")
        self.prefix_len = max(0, min(int(self.prefix_len), self.input_len))

    @property
    def known(self) -> int:
        """Tokens whose KV must exist before the next token can be sampled."""
        return self.input_len + self.num_output

    @property
    def done(self) -> bool:
        return self.finish is not None

    @property
    def ttft(self) -> Optional[float]:
        return None if self.first_token is None else self.first_token - self.arrival

    @property
    def mean_itl(self) -> Optional[float]:
        if self.first_token is None or self.last_token is None or self.num_output < 2:
            return None
        return (self.last_token - self.first_token) / (self.num_output - 1)


@dataclass
class _CacheEntry:
    group: str
    blocks: int
    refs: int = 0
    last_used: float = 0.0


@dataclass
class EngineStats:
    prompt_tokens: int = 0
    generation_tokens: int = 0
    success: int = 0
    aborted: int = 0
    preemptions: int = 0
    prefix_queries: int = 0
    prefix_hits: int = 0
    steps: int = 0
    busy_time: float = 0.0
    ttft: PromHistogram = field(default_factory=lambda: PromHistogram(TTFT_BUCKETS))
    itl: PromHistogram = field(default_factory=lambda: PromHistogram(ITL_BUCKETS))
    e2e: PromHistogram = field(default_factory=lambda: PromHistogram(REQUEST_BUCKETS))
    queue: PromHistogram = field(default_factory=lambda: PromHistogram(REQUEST_BUCKETS))
    iteration: PromHistogram = field(default_factory=lambda: PromHistogram(ITERATION_BUCKETS))
    itl_fine: LogHistogram = field(default_factory=LogHistogram)


TokenCallback = Callable[[EngineRequest, float], None]


class Engine:
    """One engine instance. Not thread-safe; callers serialize access.

    Driving protocol: ``begin(now)`` plans the next step and returns its end
    time (None when idle); ``complete(end)`` applies it. Requests added in
    between join the following step, as in a real engine loop.
    """

    def __init__(
        self,
        profile: EngineProfile,
        seed: int = 0,
        on_token: Optional[TokenCallback] = None,
        on_finish: Optional[TokenCallback] = None,
    ):
        self.profile = profile
        self.rng = random.Random(seed)
        self.on_token = on_token
        self.on_finish = on_finish
        self.waiting: Deque[EngineRequest] = deque()
        self.running: List[EngineRequest] = []
        self.free_blocks = profile.num_kv_blocks
        self.evictable_blocks = 0
        self.cache: Dict[str, _CacheEntry] = {}
        self.stats = EngineStats()
        self._pending: Optional[tuple] = None  # ("step", start, end, plan) | ("macro", start, k)

    # ------------------------------------------------------------------ API
    def add_request(self, req: EngineRequest, now: float) -> bool:
        """Queue a request; reject it (return False) if it can never fit in KV."""
        req.arrival = now
        if req.input_len + req.output_len > self.profile.kv_tokens:
            req.rejected = True
            req.aborted = True
            self.stats.aborted += 1
            return False
        self.waiting.append(req)
        return True

    @property
    def has_work(self) -> bool:
        return bool(self.running or self.waiting)

    @property
    def num_unfinished(self) -> int:
        return len(self.running) + len(self.waiting)

    @property
    def pending_end(self) -> Optional[float]:
        if self._pending is None:
            return None
        if self._pending[0] == "step":
            return self._pending[2]
        _, start, k = self._pending
        return self._macro_end(start, k)

    def kv_usage(self) -> float:
        total = self.profile.num_kv_blocks
        return (total - self.free_blocks - self.evictable_blocks) / total

    def begin(self, now: float, allow_macro: bool = False) -> Optional[float]:
        """Plan the next step starting at ``now``; return when it ends."""
        if self._pending is not None:
            raise RuntimeError("previous step not completed")
        if not self.has_work:
            return None
        if allow_macro:
            k = self._macro_steps()
            if k >= 2:
                self._pending = ("macro", now, k)
                return self._macro_end(now, k)
        plan = self._schedule(now)
        duration = self._step_time(plan)
        self._pending = ("step", now, now + duration, plan)
        return now + duration

    def complete(self, now: float) -> None:
        """Apply the pending step (or the rest of a macro step) ending at ``now``."""
        pending = self._pending
        if pending is None:
            return
        self._pending = None
        if pending[0] == "step":
            _, start, end, plan = pending
            self._apply_step(plan, start, end)
        else:
            _, start, k = pending
            self._apply_decode_steps(start, k)

    def sync(self, now: float) -> None:
        """Apply decode steps of a pending macro step that ended by ``now``."""
        if self._pending is None or self._pending[0] != "macro":
            return
        _, start, k = self._pending
        j = self._macro_steps_done(start, k, now)
        if j <= 0:
            return
        if j >= k:
            j = k - 1  # the last one is applied by complete()
            if j <= 0:
                return
        new_start = self._macro_end(start, j)
        self._apply_decode_steps(start, j)
        self._pending = ("macro", new_start, k - j)

    def interrupt(self, now: float) -> Optional[float]:
        """New work arrived at ``now``: end a macro step at the step in flight.

        Returns the (possibly earlier) end time of the pending work.
        """
        self.sync(now)
        if self._pending is not None and self._pending[0] == "macro":
            _, start, k = self._pending
            if start >= now:
                self._pending = None  # a step boundary falls exactly at now
            elif k > 1:
                self._pending = ("macro", start, 1)
        return self.pending_end

    def abort(self, req: EngineRequest, now: float) -> None:
        """Drop one request (client went away). Safe while a single step is
        pending; not supported during a macro step (wall-clock callers do not
        use macro steps)."""
        if req.done or req.aborted:
            return
        self.sync(now)
        if req in self.waiting:
            self.waiting.remove(req)
        elif req in self.running:
            if self._pending is not None and self._pending[0] == "macro":
                raise RuntimeError("abort during a macro step is not supported")
            self.running.remove(req)
            self._release(req, now)
        req.aborted = True
        self.stats.aborted += 1

    def abort_all(self, now: float) -> List[EngineRequest]:
        """Drop every unfinished request (instance shut down)."""
        self.sync(now)
        self._pending = None
        dropped = list(self.running) + list(self.waiting)
        for req in self.running:
            self._release(req, now)
        self.running = []
        self.waiting.clear()
        for req in dropped:
            req.aborted = True
            self.stats.aborted += 1
        return dropped

    # ----------------------------------------------------------- KV blocks
    def _alloc(self, n: int, now: float) -> bool:
        if n <= self.free_blocks:
            self.free_blocks -= n
            return True
        if n > self.free_blocks + self.evictable_blocks:
            return False
        idle = sorted((e for e in self.cache.values() if e.refs == 0), key=lambda e: e.last_used)
        for entry in idle:
            if n <= self.free_blocks:
                break
            del self.cache[entry.group]
            self.evictable_blocks -= entry.blocks
            self.free_blocks += entry.blocks
        self.free_blocks -= n
        return True

    def _attach(self, req: EngineRequest, entry: _CacheEntry) -> None:
        if entry.refs == 0:
            self.evictable_blocks -= entry.blocks
        entry.refs += 1
        req._shared = entry

    def _detach(self, req: EngineRequest, now: float) -> None:
        entry = req._shared
        if entry is None:
            return
        req._shared = None
        entry.refs -= 1
        entry.last_used = now
        if entry.refs == 0:
            self.evictable_blocks += entry.blocks

    def _release(self, req: EngineRequest, now: float) -> None:
        self.free_blocks += req._own_blocks
        req._own_blocks = 0
        self._detach(req, now)

    def _held_blocks(self, req: EngineRequest) -> int:
        return req._own_blocks + (req._shared.blocks if req._shared else 0)

    def _blocks_needed(self, req: EngineRequest, tokens: int) -> int:
        return max(0, -(-tokens // self.profile.block_size) - self._held_blocks(req))

    # ---------------------------------------------------------- scheduling
    def _preempt(self, req: EngineRequest, now: float) -> None:
        self._release(req, now)
        req.num_computed = 0
        req.preemptions += 1
        self.stats.preemptions += 1
        self.waiting.appendleft(req)

    def _schedule(self, now: float) -> List[Tuple[EngineRequest, int, int]]:
        """Return [(request, tokens, ctx_before)] for one step."""
        p = self.profile
        budget = p.max_num_batched_tokens
        plan: List[Tuple[EngineRequest, int, int]] = []
        preempted = False
        i = 0
        while i < len(self.running) and budget > 0:
            req = self.running[i]
            n = min(req.known - req.num_computed, budget)
            need = self._blocks_needed(req, req.num_computed + n)
            scheduled = True
            while need > 0 and not self._alloc(need, now):
                victim = self.running.pop()
                self._preempt(victim, now)
                preempted = True
                if victim is req:
                    scheduled = False
                    break
            if not scheduled:
                break
            req._own_blocks += need
            plan.append((req, n, req.num_computed))
            budget -= n
            i += 1

        if preempted:
            return plan
        while self.waiting and budget > 0 and len(self.running) < p.max_num_seqs:
            req = self.waiting[0]
            hit = 0
            entry = None
            if req.prefix_group is not None and req.prefix_len >= p.block_size:
                candidate = self.cache.get(req.prefix_group)
                if (candidate is not None and candidate.blocks <= req.prefix_len // p.block_size
                        and candidate.blocks * p.block_size <= req.known - 1):
                    entry = candidate
                    hit = candidate.blocks * p.block_size
            n = min(req.known - hit, budget)
            if entry is not None:
                self._attach(req, entry)
            need = self._blocks_needed(req, hit + n)
            if not self._alloc(need, now):
                if entry is not None:
                    self._detach(req, now)
                break
            self.waiting.popleft()
            req._own_blocks += need
            req.num_computed = hit
            req.cached_tokens = hit
            if req.first_scheduled is None:
                req.first_scheduled = now
                self.stats.queue.observe(max(0.0, now - req.arrival))
            self.stats.prefix_queries += req.known
            self.stats.prefix_hits += hit
            self.running.append(req)
            plan.append((req, n, hit))
            budget -= n
        return plan

    def _is_decode(self, req: EngineRequest, n: int, ctx: int) -> bool:
        return n == 1 and req.num_output >= 1 and ctx >= req.input_len

    def _step_time(self, plan) -> float:
        p = self.profile
        t = p.c0
        for req, n, ctx in plan:
            if self._is_decode(req, n, ctx):
                t += p.c1 + p.c2 * (ctx + 1)
            else:
                t += p.a * n + p.b * (n * ctx + n * (n + 1) / 2)
        if p.jitter_sigma > 0:
            t *= math.exp(self.rng.gauss(0.0, p.jitter_sigma))
        return t

    def _emit(self, req: EngineRequest, now: float) -> None:
        req.num_output += 1
        self.stats.generation_tokens += 1
        if req.first_token is None:
            req.first_token = now
            self.stats.prompt_tokens += req.input_len
            self.stats.ttft.observe(now - req.arrival)
        else:
            gap = now - req.last_token
            req.max_itl = max(req.max_itl, gap)
            self.stats.itl.observe(gap)
            if req.track:
                self.stats.itl_fine.observe(gap)
        req.last_token = now
        if self.on_token is not None:
            self.on_token(req, now)

    def _maybe_cache_prefix(self, req: EngineRequest, now: float) -> None:
        p = self.profile
        if req.prefix_group is None or req._shared is not None:
            return
        blocks = req.prefix_len // p.block_size
        if blocks <= 0 or req.num_computed < blocks * p.block_size:
            return
        if req.prefix_group in self.cache or req._own_blocks < blocks:
            return
        entry = _CacheEntry(req.prefix_group, blocks, refs=1, last_used=now)
        self.cache[req.prefix_group] = entry
        req._own_blocks -= blocks
        req._shared = entry

    def _finish(self, req: EngineRequest, now: float) -> None:
        req.finish = now
        self._release(req, now)
        self.stats.success += 1
        self.stats.e2e.observe(now - req.arrival)
        if self.on_finish is not None:
            self.on_finish(req, now)

    def _apply_step(self, plan, start: float, end: float) -> None:
        self.stats.steps += 1
        self.stats.busy_time += end - start
        self.stats.iteration.observe(sum(n for _, n, _ in plan))
        finished = False
        for req, n, _ in plan:
            if req.aborted:
                continue  # client went away while the step was in flight
            req.num_computed += n
            self._maybe_cache_prefix(req, end)
            if req.num_computed == req.known:
                self._emit(req, end)
                if req.num_output >= req.output_len:
                    self._finish(req, end)
                    finished = True
        if finished:
            self.running = [r for r in self.running if not r.done]

    # ---------------------------------------------------------- macro steps
    def _macro_steps(self) -> int:
        """How many pure-decode steps can be applied in closed form (0 = none)."""
        p = self.profile
        if self.waiting or not self.running or p.jitter_sigma > 0:
            return 0
        if len(self.running) > p.max_num_batched_tokens:
            return 0
        k_fin = None
        for req in self.running:
            if req.known - req.num_computed != 1 or req.num_output < 1:
                return 0
            remaining = req.output_len - req.num_output
            k_fin = remaining if k_fin is None else min(k_fin, remaining)
        k = min(k_fin, 100000)
        avail = self.free_blocks + self.evictable_blocks
        if self._macro_blocks(k) <= avail:
            return k
        lo, hi = 0, k  # largest k with blocks(k) <= avail
        while lo < hi:
            mid = (lo + hi + 1) // 2
            if self._macro_blocks(mid) <= avail:
                lo = mid
            else:
                hi = mid - 1
        return lo

    def _macro_blocks(self, k: int) -> int:
        return sum(self._blocks_needed(r, r.num_computed + k) for r in self.running)

    def _macro_coeffs(self) -> Tuple[float, float]:
        p = self.profile
        batch = len(self.running)
        ctx = sum(r.num_computed for r in self.running)
        first = p.c0 + batch * p.c1 + p.c2 * (ctx + batch)
        return first, p.c2 * batch  # step i (0-based) takes first + slope*i

    def _macro_end(self, start: float, j: int) -> float:
        first, slope = self._macro_coeffs()
        return start + j * first + slope * j * (j - 1) / 2

    def _macro_steps_done(self, start: float, k: int, now: float) -> int:
        first, slope = self._macro_coeffs()
        elapsed = now - start
        if elapsed <= 0:
            return 0
        if slope > 0:
            # solve slope/2*j^2 + (first - slope/2)*j - elapsed = 0
            bq = first - slope / 2
            j = int((-bq + math.sqrt(bq * bq + 2 * slope * elapsed)) / slope)
        else:
            j = int(elapsed / first)
        j = max(0, min(j, k))
        while j < k and self._macro_end(start, j + 1) <= now:
            j += 1
        while j > 0 and self._macro_end(start, j) > now:
            j -= 1
        return j

    def _apply_decode_steps(self, start: float, j: int) -> None:
        """Apply j identical-composition decode steps starting at ``start``."""
        if j <= 0:
            return
        first, slope = self._macro_coeffs()
        batch = len(self.running)
        tracked = sum(1 for r in self.running if r.track)
        end = self._macro_end(start, j)
        if slope > 0:
            self.stats.itl.observe_linear(first, slope, j, batch)
            self.stats.itl_fine.observe_linear(first, slope, j, tracked)
        else:
            self.stats.itl.observe(first, batch * j)
            self.stats.itl_fine.observe(first, tracked * j)
        self.stats.iteration.observe(batch, j)
        self.stats.steps += j
        self.stats.busy_time += end - start
        self.stats.generation_tokens += batch * j
        last_step = first + slope * (j - 1)
        for req in self.running:
            need = self._blocks_needed(req, req.num_computed + j)
            if need and not self._alloc(need, end):
                raise RuntimeError("macro step ran out of KV blocks")
            req._own_blocks += need
            gap_first = start + first - req.last_token
            req.max_itl = max(req.max_itl, gap_first, last_step)
            req.num_computed += j
            req.num_output += j
            req.last_token = end
            if req.num_output >= req.output_len:
                self._finish(req, end)
        self.running = [r for r in self.running if not r.done]


def run_to_completion(engine: Engine, start: float = 0.0, allow_macro: bool = False) -> float:
    """Run an engine with no further arrivals until idle; return the end time."""
    now = start
    while True:
        end = engine.begin(now, allow_macro=allow_macro)
        if end is None:
            return now
        engine.complete(end)
        now = end


def render_prometheus(engine: Engine, model_name: str) -> str:
    """Render engine state as vLLM-compatible Prometheus text."""
    s = engine.stats
    label = f'model_name="{model_name}"'
    lines: List[str] = []

    def scalar(name, kind, value, help_text):
        lines.append(f"# HELP vllm:{name} {help_text}")
        lines.append(f"# TYPE vllm:{name} {kind}")
        lines.append(f"vllm:{name}{{{label}}} {value}")

    def histogram(name, hist: PromHistogram, help_text):
        lines.append(f"# HELP vllm:{name} {help_text}")
        lines.append(f"# TYPE vllm:{name} histogram")
        for upper, count in zip(hist.buckets, hist.counts):
            lines.append(f'vllm:{name}_bucket{{{label},le="{upper}"}} {count}')
        lines.append(f'vllm:{name}_bucket{{{label},le="+Inf"}} {hist.count}')
        lines.append(f"vllm:{name}_sum{{{label}}} {hist.sum}")
        lines.append(f"vllm:{name}_count{{{label}}} {hist.count}")

    usage = engine.kv_usage()
    scalar("num_requests_running", "gauge", len(engine.running), "Number of requests in model execution batches.")
    scalar("num_requests_waiting", "gauge", len(engine.waiting), "Number of requests waiting to be processed.")
    scalar("kv_cache_usage_perc", "gauge", usage, "KV-cache usage. 1 means 100 percent usage.")
    scalar("gpu_cache_usage_perc", "gauge", usage, "GPU KV-cache usage. 1 means 100 percent usage.")
    scalar("prompt_tokens_total", "counter", s.prompt_tokens, "Number of prefill tokens processed.")
    scalar("generation_tokens_total", "counter", s.generation_tokens, "Number of generation tokens processed.")
    scalar("request_success_total", "counter", s.success, "Count of successfully processed requests.")
    scalar("num_preemptions_total", "counter", s.preemptions, "Cumulative number of preemptions.")
    scalar("prefix_cache_queries_total", "counter", s.prefix_queries, "Prefix cache queries, in tokens.")
    scalar("prefix_cache_hits_total", "counter", s.prefix_hits, "Prefix cache hits, in tokens.")
    histogram("iteration_tokens_total", s.iteration, "Number of tokens per engine step.")
    histogram("time_to_first_token_seconds", s.ttft, "Histogram of time to first token in seconds.")
    histogram("inter_token_latency_seconds", s.itl, "Histogram of inter-token latency in seconds.")
    histogram("e2e_request_latency_seconds", s.e2e, "Histogram of end-to-end request latency in seconds.")
    histogram("request_queue_time_seconds", s.queue, "Histogram of time spent waiting in the queue.")
    return "\n".join(lines) + "\n"
