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

"""Protocol tests use the actual pinned upstream client, without a GPU."""

import asyncio
from email import policy
from email.parser import BytesParser
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import aiohttp
import pytest

CLIENT = Path(__file__).with_name("vllm_omni_benchmark.py")
spec = importlib.util.spec_from_file_location("video_benchmark", CLIENT)
client = importlib.util.module_from_spec(spec)
spec.loader.exec_module(client)


def row(prompt="small", **changes):
    return dict(prompt=prompt, width=32, height=32, num_frames=3,
                num_inference_steps=2, fps=8, seed=1, **changes)


def write_trace(path, rows):
    path.write_text("".join(json.dumps(item) + "\n" for item in rows))


@pytest.mark.parametrize("changes", [
    {"width": None}, {"height": True}, {"num_frames": 0},
    {"num_inference_steps": 2.5}, {"fps": -1}, {"seed": None},
    {"prompt": ""}, {"model": "different"}, {"timestamp": 1},
])
def test_invalid_trace(tmp_path, changes):
    path = tmp_path / "trace.jsonl"
    write_trace(path, [{**row(), **changes}])
    with pytest.raises(ValueError):
        client.load_trace(path)


def test_trace_ids_counts_and_literal_prompts(tmp_path):
    path = tmp_path / "trace.jsonl"
    prompt = "Clouds\n'quotes', ) $HOME $(touch never) `literal`"
    write_trace(path, [row(prompt), row("second")])
    assert client.load_trace(path, 1)[0]["prompt"] == prompt
    assert client.load_trace(path)[1]["request_id"] == "request-000002"
    with pytest.raises(ValueError, match="trace length"):
        client.load_trace(path, 3)
    write_trace(path, [row(request_id="same"), row(request_id="same")])
    with pytest.raises(ValueError, match="unique"):
        client.load_trace(path)
    path.write_text("")
    with pytest.raises(ValueError, match="empty"):
        client.load_trace(path)


@pytest.fixture(scope="module")
def upstream_dir():
    directory = Path(os.getenv("VLLM_OMNI_BENCH_DIR", "/opt/vllm-omni"))
    if not (directory / "diffusion_benchmark_serving.py").exists():
        pytest.skip("set VLLM_OMNI_BENCH_DIR to the pinned official benchmarks/diffusion directory")
    client.load_upstream(directory)
    return directory


@pytest.fixture
def server(tmp_path):
    if not shutil.which("ffmpeg") or not shutil.which("ffprobe"):
        pytest.skip("ffmpeg and ffprobe are required for protocol tests")
    videos = {}
    for label, width, height, frames in [("small", 32, 32, 3), ("large", 48, 32, 5)]:
        target = tmp_path / f"{label}.mp4"
        subprocess.run(
            ["ffmpeg", "-v", "error", "-f", "lavfi", "-i",
             f"color=c=blue:s={width}x{height}:r=8", "-frames:v", str(frames),
             "-c:v", "mpeg4", "-y", str(target)],
            check=True, capture_output=True,
        )
        videos[label] = target.read_bytes()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def send(self, data, status=200, slow_body=False, truncated=False):
            payload = data if isinstance(data, bytes) else json.dumps(data).encode()
            self.send_response(status)
            self.send_header("Content-Type", "video/mp4" if isinstance(data, bytes) else "application/json")
            self.send_header("Content-Length", str(len(payload) + (10 if truncated else 0)))
            self.end_headers()
            try:
                if slow_body:
                    self.wfile.write(payload[:1])
                    self.wfile.flush()
                    httpd.body_started.set()
                    time.sleep(0.3)
                    payload = payload[1:]
                self.wfile.write(payload)
            except (BrokenPipeError, ConnectionResetError):
                pass  # The timeout/cancellation tests intentionally disconnect.

        def do_POST(self):
            httpd.calls.append(("POST", self.path))
            assert self.path in {"/v1/videos", "/v1/videos/sync"}
            content_type = self.headers.get("Content-Type", "")
            httpd.content_types.append(content_type)
            body = self.rfile.read(int(self.headers["Content-Length"]))
            if not content_type.startswith("multipart/form-data;"):
                return self.send({"error": "multipart/form-data is required"}, 415)
            message = BytesParser(policy=policy.default).parsebytes(
                f"Content-Type: {content_type}\r\n\r\n".encode() + body
            )
            assert message.is_multipart()
            form = {}
            for part in message.iter_parts():
                assert part.get_content_disposition() == "form-data"
                assert part.get_filename() is None
                name = part.get_param("name", header="content-disposition")
                assert name and name not in form
                form[name] = part.get_payload(decode=True).decode(
                    part.get_content_charset() or "utf-8"
                )
            httpd.forms.append(form)
            httpd.received.set()
            if form["prompt"] == "create_error":
                return self.send({"error": "rejected"}, 400)
            if self.path == "/v1/videos/sync":
                with httpd.lock:
                    httpd.active += 1
                    httpd.max_active = max(httpd.max_active, httpd.active)
                try:
                    prompt = form["prompt"]
                    time.sleep(0.3 if prompt == "slow_headers" else 0.02)
                    if prompt == "lost_response":
                        self.close_connection = True
                        return
                    if prompt == "redirect":
                        self.send_response(307)
                        self.send_header("Location", "/v1/videos")
                        self.end_headers()
                        return
                    if prompt == "empty":
                        return self.send(b"")
                    if prompt == "corrupt":
                        return self.send(b"this is not a video")
                    if prompt == "binary_error":
                        return self.send(b"\xff\xfe", 500)
                    return self.send(
                        videos["large" if prompt == "large" else "small"],
                        slow_body=prompt == "slow_body", truncated=prompt == "truncated",
                    )
                finally:
                    with httpd.lock:
                        httpd.active -= 1
            if form["prompt"] == "missing_id":
                return self.send({"status": "queued"})
            job_id = str(len(httpd.forms))
            httpd.jobs[job_id] = form
            httpd.max_active = max(httpd.max_active, len(httpd.jobs) - len(httpd.deleted))
            self.send({"id": job_id, "status": "queued"})

        def do_GET(self):
            httpd.calls.append(("GET", self.path))
            job_id = self.path.split("/")[3]
            form = httpd.jobs[job_id]
            prompt = form["prompt"]
            if self.path.endswith("/content"):
                httpd.downloads.append(job_id)
                if prompt == "download_error":
                    return self.send({"error": "missing content"}, 404)
                if prompt == "corrupt":
                    return self.send(b"this is not a video")
                return self.send(videos["large" if prompt == "large" else "small"])
            httpd.polls.append(job_id)
            if prompt == "poll_error":
                return self.send({"error": "lost job"}, 503)
            status = "failed" if prompt == "failed" else "queued" if prompt == "timeout" else "completed"
            self.send({"id": job_id, "status": status})

        def do_DELETE(self):
            httpd.calls.append(("DELETE", self.path))
            httpd.deleted.append(self.path.split("/")[3])
            self.send({"deleted": True})

    httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    httpd.forms, httpd.jobs, httpd.polls, httpd.downloads, httpd.deleted = [], {}, [], [], []
    httpd.calls = []
    httpd.content_types = []
    httpd.active = httpd.max_active = 0
    httpd.lock = threading.Lock()
    httpd.received, httpd.body_started = threading.Event(), threading.Event()
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    try:
        yield httpd
    finally:
        httpd.shutdown()
        httpd.server_close()
        thread.join()


def invoke(tmp_path, server, upstream_dir, rows, *extra):
    trace = tmp_path / "trace.jsonl"
    output = tmp_path / "results.json"
    write_trace(trace, rows)
    command = [
        sys.executable, str(CLIENT), "--upstream-dir", str(upstream_dir),
        "--base-url", f"http://127.0.0.1:{server.server_port}/", "--model", "served-video",
        "--trace-file", str(trace), "--output-file", str(output),
        "--warmup-requests", "0", "--video-poll-interval", "0.01",
        "--video-job-timeout", "0.04", "--max-concurrency", "2",
        *extra,
    ]
    result = subprocess.run(command, capture_output=True, text=True, timeout=30)
    (tmp_path / "client.log").write_text(result.stdout + result.stderr)
    assert output.exists(), result.stdout + result.stderr
    metrics = json.loads(output.read_text())
    marker_json = result.stdout.split("__AIBRIX_BENCH_RESULTS_BEGIN__\n")[1].split(
        "__AIBRIX_BENCH_RESULTS_END__"
    )[0]
    assert json.loads(marker_json) == metrics
    return result, metrics


@pytest.mark.parametrize("endpoint", ["/v1/videos", "/v1/videos/sync"])
def test_mixed_specs_model_warmup_and_cleanup(tmp_path, server, upstream_dir, endpoint):
    small = row("small & + = 中文\nliteral", request_id="small")
    large = {**row("large", request_id="large"), "width": 48, "num_frames": 5,
             "num_inference_steps": 4}
    result, metrics = invoke(tmp_path, server, upstream_dir, [small, large],
                             "--warmup-requests", "2", "--extra-body",
                             '{"guidance_scale": 3, "negative_prompt": ""}',
                             "--endpoint", endpoint, "--video-job-timeout", "1")
    assert result.returncode == 0, result.stderr
    assert metrics["completed_requests"] == 2
    assert metrics["failed_requests"] == 0
    assert metrics["num_prompts"] == 2
    assert metrics["workload"] == [small, large]
    assert metrics["upstream_revision"] == client.UPSTREAM_REVISION
    assert metrics["endpoint"] == endpoint
    assert metrics["video_job_timeout"] == 1
    assert len(metrics["groups"]) == 2
    assert sum(group["throughput_qps"] for group in metrics["groups"]) == pytest.approx(metrics["throughput_qps"])
    for group in metrics["groups"]:
        assert group["completed_requests"] == 1
        assert group["latency_p99"] > 0
    assert [record["decoded"]["num_frames"] for record in metrics["requests"]] == [3, 5]
    assert len(server.forms) == 4
    assert len(server.content_types) == 4
    assert all(value.startswith("multipart/form-data; boundary=") for value in server.content_types)
    if endpoint == "/v1/videos":
        assert len(server.deleted) == len(server.downloads) == 4
    else:
        assert server.calls == [("POST", endpoint)] * 4
        assert not server.jobs and not server.deleted
    assert 1 < server.max_active <= 2
    for form in server.forms:
        expected = small if form["prompt"] == small["prompt"] else large
        assert form["prompt"] == expected["prompt"]
        assert form["model"] == "served-video"
        assert form["guidance_scale"] == "3"
        assert form["negative_prompt"] == ""
        for field in (*client.SPEC_FIELDS, "seed"):
            assert form[field] == str(expected[field])


def test_failures_excluded_from_success_and_group_metrics(tmp_path, server, upstream_dir):
    rows = [row()] + [row(prompt) for prompt in (
        "create_error", "missing_id", "failed", "poll_error", "download_error", "corrupt", "timeout"
    )] + [{**row("wrong_size"), "width": 48}, {**row("wrong_frames"), "num_frames": 5}]
    result, metrics = invoke(tmp_path, server, upstream_dir, rows)
    assert result.returncode == 0
    assert metrics["completed_requests"] == 1
    assert metrics["failed_requests"] == 9
    assert metrics["latency_mean"] == metrics["requests"][0]["latency_s"]
    assert metrics["throughput_qps"] == pytest.approx(1 / metrics["duration"])
    assert sum(group["completed_requests"] for group in metrics["groups"]) == 1
    assert len(metrics["request_errors"]) == 9
    assert all(record["error"] for record in metrics["requests"][1:])
    assert "Timed out" in metrics["requests"][7]["error"]
    assert "validation failed" in metrics["requests"][6]["error"]
    assert "specification mismatch" in metrics["requests"][-1]["error"]
    assert len(server.deleted) == len(server.jobs) == 8


def test_sync_failures_excluded_without_retry_or_job_requests(tmp_path, server, upstream_dir):
    rows = [row()] + [row(prompt) for prompt in (
        "create_error", "empty", "corrupt", "slow_headers", "slow_body",
        "lost_response", "truncated", "redirect", "binary_error",
    )] + [{**row("wrong_size"), "width": 48}, {**row("wrong_frames"), "num_frames": 5}]
    result, metrics = invoke(
        tmp_path, server, upstream_dir, rows,
        "--endpoint", " v1/videos/sync ", "--video-job-timeout", "0.15",
    )
    assert result.returncode == 0, result.stderr
    assert metrics["endpoint"] == "/v1/videos/sync"
    assert metrics["video_job_timeout"] == 0.15
    assert "video_poll_interval" not in metrics
    assert metrics["completed_requests"] == 1
    assert metrics["failed_requests"] == len(rows) - 1
    assert metrics["latency_mean"] == metrics["requests"][0]["latency_s"]
    assert metrics["throughput_qps"] == pytest.approx(1 / metrics["duration"])
    assert sum(group["completed_requests"] for group in metrics["groups"]) == 1
    errors = [record["error"] for record in metrics["requests"]]
    assert all(errors[1:])
    assert "empty video" in errors[2]
    assert "validation failed" in errors[3]
    assert all("TimeoutError" in errors[index] for index in (4, 5))
    assert all("specification mismatch" in error for error in errors[-2:])
    assert server.calls == [("POST", "/v1/videos/sync")] * len(rows)
    assert not server.jobs and not server.deleted


def test_sync_request_overrides_session_timeout_and_reads_full_body(server, upstream_dir):
    upstream = client.load_upstream(upstream_dir)
    request = upstream.RequestFuncInput(
        **row("slow_body"), model="served-video",
        api_url=f"http://127.0.0.1:{server.server_port}/v1/videos/sync",
        video_job_timeout=1,
    )

    async def run():
        # The request budget must replace aiohttp's shorter session default.
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=0.01)) as session:
            return await client.request_sync_video(request, session)

    output = asyncio.run(run())
    assert output.success, output.error
    assert output.latency >= 0.3  # Includes delayed body receipt, not just headers.
    assert client.inspect_video(output.response_body, request, "ffprobe")["num_frames"] == 3
    assert server.calls == [("POST", "/v1/videos/sync")]


@pytest.mark.parametrize("phase", ["headers", "body"])
def test_sync_request_propagates_cancellation(server, upstream_dir, phase):
    upstream = client.load_upstream(upstream_dir)
    request = upstream.RequestFuncInput(
        **row("slow_headers" if phase == "headers" else "slow_body"),
        model="served-video", api_url=f"http://127.0.0.1:{server.server_port}/v1/videos/sync",
        video_job_timeout=1,
    )

    async def run():
        async with aiohttp.ClientSession() as session:
            task = asyncio.create_task(client.request_sync_video(request, session))
            started = server.received if phase == "headers" else server.body_started
            assert await asyncio.to_thread(started.wait, 2)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task

    asyncio.run(run())
    assert server.calls == [("POST", "/v1/videos/sync")]


def test_invalid_endpoint_rejected_before_loading_workload():
    options = client.build_parser().parse_args([
        "--base-url", "http://gateway", "--model", "video", "--trace-file", "unused",
        "--endpoint", "/v1/chat/completions",
    ])
    with pytest.raises(ValueError, match="endpoint must be"):
        client.run(options)


def test_pin_mismatch_fails_before_import(tmp_path):
    (tmp_path / "diffusion_benchmark_serving.py").write_text("raise AssertionError('must not execute')")
    with pytest.raises(ValueError, match="does not match pinned"):
        client.load_upstream(tmp_path)
