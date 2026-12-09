"""OpenAI-compatible mock server backed by the batching mock engine.

A thin HTTP shell around ``mock_engine.Engine`` driven by the wall clock.
Latency comes from the engine's step model, so TTFT and inter-token latency
respond to load, prompt/output length, prefix hits and KV pressure. Use
``app.py`` for gateway feature tests (auth, PD contracts, LoRA, recorder);
use this server when latency and metrics must behave like a real engine.

Request lengths are exact, with no tokenizer:
  * /v1/completions: ``prompt`` as a list of token ids (its length is the
    input length), or a string (length // 4, an approximation).
  * /v1/chat/completions: message text length // 4, or the extension field
    ``input_tokens``.
  * Output length: ``max_tokens`` (or ``max_completion_tokens``); generation
    never stops early, as with ``ignore_eos``.
  * Optional extension fields ``prefix_group`` / ``prefix_len`` describe a
    shared prompt prefix for the prefix cache.

Environment:
  ENGINE_PROFILE            profile name in mock_engine.PROFILES (default "fast")
  ENGINE_PROFILE_OVERRIDES  JSON object overriding profile fields
  ENGINE_INIT_SECONDS       wall seconds before /ready succeeds (default 0)
  TIME_SCALE                engine seconds per wall second (default 1.0)
  DEFAULT_MAX_TOKENS        output length when the request sets none (default 16)
  MODEL_NAME, SERVER_PORT, ENGINE_SEED
"""

import json
import os
import queue
import threading
import time
import uuid

from flask import Flask, Response, jsonify, request

from mock_engine import Engine, EngineRequest, get_profile, render_prometheus

MODEL_NAME = os.getenv("MODEL_NAME", "mock-model")
SERVER_PORT = int(os.getenv("SERVER_PORT", "8000"))
TIME_SCALE = float(os.getenv("TIME_SCALE", "1.0"))
ENGINE_INIT_SECONDS = float(os.getenv("ENGINE_INIT_SECONDS", "0"))
DEFAULT_MAX_TOKENS = int(os.getenv("DEFAULT_MAX_TOKENS", "16"))

_DONE = object()


class EngineLoop:
    """Runs engine steps in a background thread on the (scaled) wall clock."""

    def __init__(self, engine: Engine, time_scale: float = 1.0):
        self.engine = engine
        self.time_scale = time_scale
        self.t0 = time.monotonic()
        self.cond = threading.Condition()
        self.queues = {}
        engine.on_token = self._on_token
        engine.on_finish = self._on_finish
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()

    def now(self) -> float:
        return (time.monotonic() - self.t0) * self.time_scale

    def _on_token(self, req, t):
        q = self.queues.get(req.rid)
        if q is not None:
            q.put(("token", t))

    def _on_finish(self, req, t):
        q = self.queues.pop(req.rid, None)
        if q is not None:
            q.put(_DONE)

    def submit(self, req: EngineRequest) -> "queue.Queue":
        q = queue.Queue()
        with self.cond:
            self.queues[req.rid] = q
            if not self.engine.add_request(req, self.now()):
                self.queues.pop(req.rid, None)
            self.cond.notify()
        return q

    def cancel(self, req: EngineRequest) -> None:
        with self.cond:
            self.queues.pop(req.rid, None)
            self.engine.abort(req, self.now())

    def _run(self):
        last_end = None
        while True:
            with self.cond:
                while not self.engine.has_work:
                    self.cond.wait()
                    last_end = None
                now = self.now()
                # Back-to-back steps start at the previous planned end so that
                # sleep overshoot and thread wake-up do not inflate step times.
                start = last_end if last_end is not None and now - last_end < 0.05 * self.time_scale else now
                end = self.engine.begin(start)
            delay = (end - self.now()) / self.time_scale
            if delay > 0:
                time.sleep(delay)
            with self.cond:
                self.engine.complete(end)
            last_end = end

    def metrics(self) -> str:
        with self.cond:
            return render_prometheus(self.engine, MODEL_NAME)


def _build_engine() -> Engine:
    overrides = json.loads(os.getenv("ENGINE_PROFILE_OVERRIDES", "") or "{}")
    profile = get_profile(os.getenv("ENGINE_PROFILE", "fast"), **overrides)
    return Engine(profile, seed=int(os.getenv("ENGINE_SEED", "0")))


app = Flask(__name__)
loop = EngineLoop(_build_engine(), TIME_SCALE)
_ready_at = time.monotonic() + ENGINE_INIT_SECONDS


def _is_ready() -> bool:
    return time.monotonic() >= _ready_at


def _error(message, status=400):
    return jsonify({"error": {"message": message, "type": "invalid_request_error"}}), status


def _input_tokens(body, chat):
    if body.get("input_tokens") is not None:
        return int(body["input_tokens"])
    if chat:
        messages = body.get("messages") or []
        if not isinstance(messages, list) or not all(isinstance(m, dict) for m in messages):
            raise ValueError("messages must be a list of message objects")
        text = "".join(str(m.get("content", "")) for m in messages)
        return max(1, len(text) // 4)
    prompt = body.get("prompt")
    if isinstance(prompt, list) and prompt and all(isinstance(t, int) for t in prompt):
        return len(prompt)
    if isinstance(prompt, str) and prompt:
        return max(1, len(prompt) // 4)
    raise ValueError("prompt must be a non-empty string or a list of token ids")


def _timing(req):
    return {
        "ttft_s": req.ttft,
        "mean_itl_s": req.mean_itl,
        "max_itl_s": req.max_itl,
        "queue_s": None if req.first_scheduled is None else req.first_scheduled - req.arrival,
        "cached_tokens": req.cached_tokens,
        "preemptions": req.preemptions,
    }


def _serve(chat: bool):
    if not _is_ready():
        return _error("engine is starting", 503)
    body = request.get_json(silent=True) or {}
    try:
        input_len = _input_tokens(body, chat)
        output_len = int(body.get("max_tokens") or body.get("max_completion_tokens") or DEFAULT_MAX_TOKENS)
        req = EngineRequest(
            rid=uuid.uuid4().hex,
            input_len=input_len,
            output_len=output_len,
            prefix_group=body.get("prefix_group"),
            prefix_len=int(body.get("prefix_len") or 0),
        )
    except (TypeError, ValueError) as exc:
        return _error(str(exc))
    model = body.get("model") or MODEL_NAME
    created = int(time.time())
    rid = ("chatcmpl-" if chat else "cmpl-") + req.rid
    obj = "chat.completion" if chat else "text_completion"
    usage = {"prompt_tokens": input_len, "completion_tokens": output_len,
             "total_tokens": input_len + output_len}
    events = loop.submit(req)
    if req.rejected:
        return _error(f"request needs {input_len + output_len} tokens of KV cache; "
                      f"the engine has {loop.engine.profile.kv_tokens}")

    def choice(text, finish):
        if chat:
            return {"index": 0, "delta": {"content": text} if text else {}, "finish_reason": finish}
        return {"index": 0, "text": text, "logprobs": None, "finish_reason": finish}

    if body.get("stream"):
        def generate():
            try:
                while events.get() is not _DONE:
                    chunk = {"id": rid, "object": obj + (".chunk" if chat else ""), "created": created,
                             "model": model, "choices": [choice("x ", None)]}
                    yield f"data: {json.dumps(chunk)}\n\n"
                final = {"id": rid, "object": obj + (".chunk" if chat else ""), "created": created,
                         "model": model, "choices": [choice("", "length")], "usage": usage,
                         "timing": _timing(req)}
                yield f"data: {json.dumps(final)}\n\n"
                yield "data: [DONE]\n\n"
            finally:
                if not req.done:
                    loop.cancel(req)

        return Response(generate(), mimetype="text/event-stream",
                        headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"})

    while events.get() is not _DONE:
        pass
    text = "x " * output_len
    if chat:
        out_choice = {"index": 0, "message": {"role": "assistant", "content": text}, "finish_reason": "length"}
    else:
        out_choice = {"index": 0, "text": text, "logprobs": None, "finish_reason": "length"}
    return jsonify({"id": rid, "object": obj, "created": created, "model": model,
                    "choices": [out_choice], "usage": usage, "timing": _timing(req)})


@app.route("/v1/completions", methods=["POST"])
def completions():
    return _serve(chat=False)


@app.route("/v1/chat/completions", methods=["POST"])
def chat_completions():
    return _serve(chat=True)


@app.route("/v1/models", methods=["GET"])
def models():
    return jsonify({"object": "list", "data": [{"id": MODEL_NAME, "object": "model", "owned_by": "mock"}]})


@app.route("/health", methods=["GET"])
def health():
    return "", 200


@app.route("/ready", methods=["GET"])
def ready():
    return ("", 200) if _is_ready() else ("engine is starting", 503)


@app.route("/metrics", methods=["GET"])
def metrics():
    return Response(loop.metrics(), mimetype="text/plain; version=0.0.4")


if __name__ == "__main__":
    app.run(host="0.0.0.0", port=SERVER_PORT, threaded=True)
