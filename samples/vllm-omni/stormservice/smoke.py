#!/usr/bin/env python3
"""Exercise Qwen2.5-Omni chat and verify that its audio is decodable."""

import argparse
import base64
import io
import json
import os
import time
import wave
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen

MODEL = "qwen2-5-omni-3b"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base_url", help="HTTP address without /v1")
    parser.add_argument("output_dir", type=Path)
    parser.add_argument("--timeout", type=float, default=90)
    args = parser.parse_args()
    args.output_dir.mkdir(parents=True, exist_ok=True)

    headers = {"Content-Type": "application/json", "model": MODEL}
    if api_key := os.environ.get("AIBRIX_API_KEY"):
        headers["Authorization"] = f"Bearer {api_key}"

    for modality in ("text", "audio"):
        payload = {
            "model": MODEL,
            "messages": [
                {"role": "user", "content": "In one sentence, what is speech synthesis?"}
            ],
            "modalities": [modality],
            "stream": False,
        }
        request = Request(
            args.base_url.rstrip("/") + "/v1/chat/completions",
            data=json.dumps(payload).encode(),
            headers=headers,
        )
        started = time.monotonic()
        try:
            with urlopen(request, timeout=args.timeout) as response:
                status = response.status
                body = response.read()
        except HTTPError as error:
            body = error.read()
            (args.output_dir / f"{modality}.json").write_bytes(body)
            raise SystemExit(f"{modality}: HTTP {error.code}: {body[:400]!r}") from error

        elapsed = time.monotonic() - started
        (args.output_dir / f"{modality}.json").write_bytes(body)
        if status != 200:
            raise SystemExit(f"{modality}: expected HTTP 200, received {status}")
        result = json.loads(body)
        response_model = result.get("model")
        if response_model != MODEL:
            raise SystemExit(f"{modality}: unexpected response model {response_model!r}")
        choice = result["choices"][0]
        finish_reason = choice.get("finish_reason")
        if finish_reason != "stop":
            raise SystemExit(f"{modality}: unexpected finish reason {finish_reason!r}")
        message = choice["message"]
        if modality == "text":
            if not (message.get("content") or "").strip():
                raise SystemExit("text: empty message")
            print(f"text: HTTP {status}, {elapsed:.2f} s, nonempty message", flush=True)
            continue

        wav = base64.b64decode(message["audio"]["data"], validate=True)
        with wave.open(io.BytesIO(wav), "rb") as audio:
            frame_count = audio.getnframes()
            sample_rate = audio.getframerate()
            channels = audio.getnchannels()
            width = audio.getsampwidth()
            frames = audio.readframes(frame_count)
        if (sample_rate, channels, width) != (24000, 1, 2):
            raise SystemExit(
                f"audio: expected 24 kHz mono PCM16, received {sample_rate} Hz, "
                f"{channels} channel(s), {width * 8}-bit samples"
            )
        if frame_count == 0 or len(frames) != frame_count * channels * width:
            raise SystemExit("audio: empty or truncated WAV")
        if not any(frames):
            raise SystemExit("audio: silent WAV")
        (args.output_dir / "audio.wav").write_bytes(wav)
        print(
            f"audio: HTTP {status}, {elapsed:.2f} s, {len(wav)} bytes, "
            f"{sample_rate} Hz, {channels} channel(s), {frame_count / sample_rate:.2f} s",
            flush=True,
        )


if __name__ == "__main__":
    main()
