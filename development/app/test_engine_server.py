"""Wall-clock checks: latency measured over HTTP matches the engine model."""

import json
import os
import socket
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest
import requests

APP_DIR = Path(__file__).parent

# Slow, round-number profile so scheduling noise is small relative to steps.
OVERRIDES = {"c0": 0.02, "a": 0.0001, "b": 0.0, "c1": 0.002, "c2": 0.0}
C0, A, C1 = OVERRIDES["c0"], OVERRIDES["a"], OVERRIDES["c1"]


def _free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@pytest.fixture(scope="module")
def server():
    port = _free_port()
    env = dict(os.environ)
    env.update({
        "SERVER_PORT": str(port),
        "ENGINE_PROFILE": "toy",
        "ENGINE_PROFILE_OVERRIDES": json.dumps(OVERRIDES),
        "ENGINE_INIT_SECONDS": "1.0",
        "MODEL_NAME": "m",
        "NO_PROXY": "127.0.0.1,localhost",
    })
    proc = subprocess.Popen([sys.executable, "engine_server.py"], cwd=APP_DIR, env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    base = f"http://127.0.0.1:{port}"
    session = requests.Session()
    session.trust_env = False
    deadline = time.time() + 15
    while time.time() < deadline:
        try:
            session.get(base + "/health", timeout=0.5)
            break
        except requests.ConnectionError:
            time.sleep(0.05)
    else:
        proc.kill()
        pytest.fail("engine_server did not start")
    yield base, session
    proc.kill()
    proc.wait()


def _stream(session, base, input_len, output_len, out):
    body = {"model": "m", "prompt": list(range(input_len)), "max_tokens": output_len, "stream": True}
    start = time.monotonic()
    times, final = [], None
    with session.post(base + "/v1/completions", json=body, stream=True, timeout=30) as resp:
        resp.raise_for_status()
        for line in resp.iter_lines():
            if not line or line == b"data: [DONE]":
                continue
            chunk = json.loads(line[len(b"data: "):])
            if chunk["choices"][0]["finish_reason"] is None:
                times.append(time.monotonic() - start)
            else:
                final = chunk
    out.append((times, final))


def test_readiness_gate(server):
    base, session = server
    # The fixture returns as soon as /health answers, well within ENGINE_INIT_SECONDS.
    assert session.get(base + "/ready").status_code == 503
    assert session.post(base + "/v1/completions", json={"prompt": [1, 2], "max_tokens": 1}).status_code == 503
    deadline = time.time() + 5
    while session.get(base + "/ready").status_code != 200:
        assert time.time() < deadline
        time.sleep(0.05)


def test_single_stream_matches_model(server):
    base, session = server
    out = []
    _stream(session, base, 500, 20, out)
    times, final = out[0]
    assert len(times) == 20
    expected_ttft = C0 + A * 500
    expected_itl = C0 + C1
    timing = final["timing"]
    # Engine-side timing is exact; client-side adds HTTP and scheduling noise.
    assert timing["ttft_s"] == pytest.approx(expected_ttft, rel=0.05)
    assert timing["mean_itl_s"] == pytest.approx(expected_itl, rel=0.10)
    assert times[0] == pytest.approx(expected_ttft, abs=0.03)
    client_itl = (times[-1] - times[0]) / (len(times) - 1)
    assert client_itl == pytest.approx(expected_itl, rel=0.15)


def test_concurrent_streams_batch_together(server):
    base, session = server
    out = []
    threads = [threading.Thread(target=_stream, args=(_session(), base, 200, 30, out)) for _ in range(8)]
    for s in threads:
        s.start()
    for s in threads:
        s.join()
    assert len(out) == 8
    # Decode steps carry several requests, so ITL reflects batch size (c1 per request).
    itls = [final["timing"]["mean_itl_s"] for _, final in out]
    assert max(itls) > C0 + 2 * C1
    assert max(itls) < C0 + 8 * C1 + 0.02


def test_metrics_follow_traffic(server):
    base, session = server
    text = session.get(base + "/metrics").text
    assert 'vllm:num_requests_running{model_name="m"} 0' in text
    gen = [line for line in text.splitlines() if line.startswith("vllm:generation_tokens_total")]
    assert gen and float(gen[0].split()[-1]) >= 20 + 8 * 30


def test_chat_non_stream_with_explicit_length(server):
    base, session = server
    body = {"model": "m", "messages": [{"role": "user", "content": "hi"}], "input_tokens": 300, "max_tokens": 5}
    resp = session.post(base + "/v1/chat/completions", json=body, timeout=30)
    assert resp.status_code == 200
    data = resp.json()
    assert data["usage"] == {"prompt_tokens": 300, "completion_tokens": 5, "total_tokens": 305}
    assert data["timing"]["ttft_s"] == pytest.approx(C0 + A * 300, rel=0.05)


@pytest.mark.parametrize("messages", ["hi", ["hi"]])
def test_chat_rejects_malformed_messages(server, messages):
    base, session = server
    body = {"model": "m", "messages": messages, "max_tokens": 5}
    assert session.post(base + "/v1/chat/completions", json=body, timeout=30).status_code == 400


def _session():
    s = requests.Session()
    s.trust_env = False
    return s
