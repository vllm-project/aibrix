#!/usr/bin/env python3
# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Run the pinned official vLLM-Omni benchmark with validated video traces."""

import argparse
import asyncio
import hashlib
import importlib.util
import json
import math
import os
from pathlib import Path
import random
import shutil
import subprocess
import sys
import tempfile
import time
from dataclasses import replace
from urllib.parse import parse_qsl, urlsplit

import aiohttp

UPSTREAM_REVISION = "24df9bfceaec10c876237234934a55af9c00085a"
UPSTREAM_FILES = {
    "diffusion_benchmark_serving.py":
        "e08d75782863754494b1b4a87c1f4714e8573a72a7d658756489f6f93e0f5cb9",
    "backends.py":
        "a357196a423ec7287ac0db606c3c5715cce66788cb16f8c2cdebfded8fd9313a",
}
SPEC_FIELDS = ("width", "height", "num_frames", "num_inference_steps", "fps")
TRACE_FIELDS = {"request_id", "prompt", "seed", *SPEC_FIELDS}


def load_upstream(directory):
    directory = Path(directory).resolve()
    for name, expected in UPSTREAM_FILES.items():
        if hashlib.sha256((directory / name).read_bytes()).hexdigest() != expected:
            raise ValueError(f"{name} does not match pinned vLLM-Omni {UPSTREAM_REVISION}")
    sys.path.insert(0, str(directory))
    spec = importlib.util.spec_from_file_location(
        "omni_diffusion_benchmark", directory / "diffusion_benchmark_serving.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def load_trace(path, num_prompts=None):
    rows = []
    ids = set()
    for line_number, line in enumerate(Path(path).read_text().splitlines(), 1):
        if not line.strip():
            continue
        row = json.loads(line)
        if not isinstance(row, dict) or set(row) - TRACE_FIELDS:
            raise ValueError(f"trace line {line_number}: expected an object with {sorted(TRACE_FIELDS)}")
        if not isinstance(row.get("prompt"), str) or not row["prompt"].strip():
            raise ValueError(f"trace line {line_number}: prompt must be nonempty")
        for field in SPEC_FIELDS:
            if type(row.get(field)) is not int or row[field] <= 0:
                raise ValueError(f"trace line {line_number}: {field} must be a positive integer")
        if "seed" in row and (type(row["seed"]) is not int or row["seed"] < 0):
            raise ValueError(f"trace line {line_number}: seed must be a nonnegative integer")
        row.setdefault("seed", 1)
        row.setdefault("request_id", f"request-{len(rows) + 1:06d}")
        if not isinstance(row["request_id"], str) or not row["request_id"] or row["request_id"] in ids:
            raise ValueError(f"trace line {line_number}: request_id must be a unique nonempty string")
        ids.add(row["request_id"])
        rows.append(row)
    if not rows:
        raise ValueError("trace is empty")
    if num_prompts is not None:
        if not 0 < num_prompts <= len(rows):
            raise ValueError(f"--num-prompts must be between 1 and trace length {len(rows)}")
        rows = rows[:num_prompts]
    return rows


def inspect_video(content, request, ffprobe):
    """Decode/count frames after the timed run; do not trust job metadata."""
    if not isinstance(content, bytes) or not content:
        raise ValueError("empty video content")
    with tempfile.NamedTemporaryFile(suffix=".mp4") as video:
        video.write(content)
        video.flush()
        result = subprocess.run(
            [ffprobe, "-v", "error", "-select_streams", "v:0", "-count_frames",
             "-show_entries", "stream=width,height,nb_read_frames", "-of", "json", video.name],
            capture_output=True, text=True, timeout=120, check=True,
        )
    if result.stderr.strip():
        raise ValueError(f"video decode error: {result.stderr.strip()[:500]}")
    streams = json.loads(result.stdout).get("streams") or []
    if not streams:
        raise ValueError("no decodable video stream")
    stream = streams[0]
    actual = {key: int(stream[source]) for key, source in (
        ("width", "width"), ("height", "height"), ("num_frames", "nb_read_frames")
    )}
    expected = {key: getattr(request, key) for key in actual}
    if actual != expected:
        raise ValueError(f"video specification mismatch: expected {expected}, decoded {actual}")
    return actual


def collect_metrics(original, outputs, duration, requests, args, ffprobe):
    records = []
    groups = {}
    for request, output in zip(requests, outputs, strict=True):
        actual = None
        if output.success:
            try:
                actual = inspect_video(output.response_body, request, ffprobe)
            except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
                output.success = False
                output.slo_achieved = False
                output.error = f"Video validation failed: {exc}"
        spec = {field: getattr(request, field) for field in SPEC_FIELDS}
        records.append({
            "request_id": request.request_id, **spec, "seed": request.seed,
            "success": output.success, "latency_s": output.latency,
            "error": output.error, "decoded": actual,
        })
        group = groups.setdefault(tuple(spec.values()), ([], []))
        group[0].append(request)
        group[1].append(output)
        # The official client retains all downloaded bytes until metrics collection.
        output.response_body = {}
    metrics = original(outputs, duration, requests, args, False)
    metrics["groups"] = [
        {**dict(zip(SPEC_FIELDS, key)),
         **original(group_outputs, duration, group_requests, args, False)}
        for key, (group_requests, group_outputs) in groups.items()
    ]
    metrics["requests"] = records
    return metrics


class _MultipartVideoSession:
    """Keep upstream's async job lifecycle while encoding its POST as multipart."""

    def __init__(self, session):
        self.session = session

    def __getattr__(self, name):
        return getattr(self.session, name)

    def post(self, url, *, data, **kwargs):
        if isinstance(data, aiohttp.FormData) and not data.is_multipart:
            # The pinned backend creates a text-only FormData. Rebuild its fields
            # through public APIs, preserving empty values and literal text.
            fields = parse_qsl(data().decode(), keep_blank_values=True)
            data = aiohttp.FormData(fields, default_to_multipart=True)
        return self.session.post(url, data=data, **kwargs)


async def request_async_video(request, session, pbar=None):
    from backends import async_request_v1_videos

    return await async_request_v1_videos(request, _MultipartVideoSession(session), pbar)


async def request_sync_video(request, session, pbar=None):
    """Supply the sync protocol missing from the pinned upstream backend map."""
    # Imported only after load_upstream verifies the pinned backend.
    from backends import RequestFuncOutput

    fields = {**request.extra_body, "model": request.model, "prompt": request.prompt}
    fields.update({field: getattr(request, field) for field in (*SPEC_FIELDS, "seed")})
    form = aiohttp.FormData(
        {key: str(value) for key, value in fields.items()}, default_to_multipart=True
    )
    timeout = aiohttp.ClientTimeout(
        total=request.video_job_timeout, connect=min(20, request.video_job_timeout)
    )
    output = RequestFuncOutput(start_time=time.perf_counter())
    try:
        async with session.post(
            request.api_url, data=form,
            timeout=timeout, allow_redirects=False,
        ) as response:
            if response.status == 200:
                output.response_body = await response.read()
                output.success = bool(output.response_body)
                if not output.success:
                    output.error = "empty video content"
            else:
                output.error = f"HTTP {response.status}: {await response.text()}"
    except Exception as exc:
        output.error = f"{type(exc).__name__}: {exc}"
    finally:
        output.latency = time.perf_counter() - output.start_time
        if pbar is not None:
            pbar.update(1)
    return output


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--upstream-dir", default=os.getenv("VLLM_OMNI_BENCH_DIR", "/opt/vllm-omni"))
    parser.add_argument("--base-url", required=True, help="Gateway or engine URL, without /v1.")
    parser.add_argument(
        "--endpoint", default="/v1/videos",
        help="Video API: /v1/videos (async) or /v1/videos/sync (raw video response).",
    )
    parser.add_argument("--model", required=True, help="Served model name (one model per run).")
    parser.add_argument("--trace-file", required=True, help="Ordered JSONL video workload.")
    parser.add_argument("--output-file", default="bench_results.json")
    parser.add_argument("--num-prompts", type=int, help="Use the first N rows; default: all rows.")
    parser.add_argument("--request-rate", type=float, default=float("inf"))
    parser.add_argument("--max-concurrency", type=int, default=1)
    parser.add_argument("--arrival-seed", type=int, default=1)
    parser.add_argument("--warmup-requests", type=int, default=1)
    parser.add_argument(
        "--video-job-timeout", type=float, default=900,
        help="Seconds allowed for async polling or the complete sync HTTP request.",
    )
    parser.add_argument("--video-poll-interval", type=float, default=2)
    parser.add_argument("--extra-body", default="{}", help="Additional form fields, e.g. guidance_scale.")
    parser.add_argument("--ffprobe", default="ffprobe")
    return parser


def run(options):
    endpoint = "/" + options.endpoint.strip().lstrip("/")
    if endpoint not in {"/v1/videos", "/v1/videos/sync"}:
        raise ValueError("endpoint must be /v1/videos or /v1/videos/sync")
    for field in ("video_job_timeout", "video_poll_interval"):
        value = getattr(options, field)
        if not math.isfinite(value) or value <= 0:
            raise ValueError(f"{field} must be positive and finite")
    if math.isnan(options.request_rate) or options.request_rate <= 0:
        raise ValueError("request-rate must be positive or inf")
    if options.max_concurrency <= 0 or options.warmup_requests < 0:
        raise ValueError("max-concurrency must be positive; warmup-requests must be nonnegative")
    base_url = options.base_url.rstrip("/")
    parsed_url = urlsplit(base_url)
    if parsed_url.scheme not in {"http", "https"} or not parsed_url.netloc or parsed_url.path:
        raise ValueError("base-url must be an HTTP(S) origin without /v1 or another path")
    if parsed_url.query or parsed_url.fragment or not options.model.strip():
        raise ValueError("base-url must not have a query/fragment; model must be nonempty")
    extra = json.loads(options.extra_body)
    managed = TRACE_FIELDS | {"model", "size", "seconds", "timestamp", "image_paths", "video_paths"}
    if not isinstance(extra, dict) or managed.intersection(extra):
        raise ValueError("extra-body must be an object and cannot override model or trace fields")
    if any(
        not isinstance(value, (str, int, float, bool))
        or isinstance(value, float) and not math.isfinite(value)
        for value in extra.values()
    ):
        raise ValueError("extra-body values must be strings, booleans, or finite numbers")
    ffprobe = shutil.which(options.ffprobe)
    if not ffprobe:
        raise ValueError("ffprobe is required to validate decoded videos; install ffmpeg")
    rows = load_trace(options.trace_file, options.num_prompts)
    upstream = load_upstream(options.upstream_dir)
    upstream.backends_function_mapping["2v"]["/v1/videos"] = (
        request_async_video, "/v1/videos"
    )
    upstream.backends_function_mapping["2v"]["/v1/videos/sync"] = (
        request_sync_video, "/v1/videos/sync"
    )
    args = upstream.build_parser().parse_args([])
    for field in ("model", "request_rate", "max_concurrency", "warmup_requests",
                  "video_job_timeout", "video_poll_interval"):
        setattr(args, field, getattr(options, field))
    args.base_url = base_url
    args.endpoint, args.task, args.dataset = endpoint, "t2v", "trace"
    args.num_prompts = len(rows)
    args.disable_tqdm = True
    # The pinned official video backend forwards extra_body but omits input.model.
    args.extra_body = json.dumps({**extra, "model": options.model})
    random.seed(options.arrival_seed)
    original_metrics = upstream.calculate_metrics
    metrics = {}

    def measured_metrics(outputs, duration, requests, args, slo_enabled):
        metrics.update(collect_metrics(
            original_metrics, outputs, duration, requests, args, ffprobe
        ))
        metrics.update({
            "benchmark_kind": "vllm-omni-bench",
            "upstream_revision": UPSTREAM_REVISION,
            "base_url": base_url,
            "video_job_timeout": options.video_job_timeout,
            "num_prompts": len(rows),
            "request_rate": options.request_rate if math.isfinite(options.request_rate) else "inf",
            "max_concurrency": options.max_concurrency,
            "arrival_seed": options.arrival_seed,
            "warmup_requests": options.warmup_requests,
            "trace_sha256": hashlib.sha256(
                json.dumps(rows, sort_keys=True).encode()
            ).hexdigest(),
            "workload": rows,
            "extra_body": extra,
        })
        return metrics

    upstream.calculate_metrics = measured_metrics
    # Preserve full video specs during warmup; the upstream t2v default forces 1 frame.
    upstream._make_warmup_request = lambda requests, index, args: replace(
        requests[index % len(requests)], extra_body=dict(requests[index % len(requests)].extra_body)
    )
    with tempfile.TemporaryDirectory(prefix="omni-trace-") as directory:
        trace = Path(directory) / "requests.txt"
        trace.write_text("".join(
            "Request(" + ", ".join(f"{key}={value!r}" for key, value in row.items()) + ")\n"
            for row in rows
        ))
        args.dataset_path = str(trace)
        asyncio.run(upstream.benchmark(args))
    output = Path(options.output_file)
    output.parent.mkdir(parents=True, exist_ok=True)
    serialized = json.dumps(metrics, indent=2, allow_nan=False)
    output.write_text(serialized + "\n")
    print("__AIBRIX_BENCH_RESULTS_BEGIN__")
    print(serialized)
    print("__AIBRIX_BENCH_RESULTS_END__", flush=True)
    # Like the official benchmark, a completed run reports request failures in
    # its metrics. Preparation/runtime exceptions still make the process fail.
    return 0


if __name__ == "__main__":
    try:
        sys.exit(run(build_parser().parse_args()))
    except (ValueError, OSError, RuntimeError) as error:
        sys.exit(str(error))
