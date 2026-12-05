#!/usr/bin/env python3
# Copyright 2026 The Aibrix Team.
# SPDX-License-Identifier: Apache-2.0

import argparse
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import sys
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen
import wave

ASR_CLIP = (
    "https://raw.githubusercontent.com/sgl-project/sglang-omni/"
    "7fc1a31850efbc1138e1895b5a3bcbeecf3a8481/tests/data/query_to_cars.wav",
    "b81f2f54222ff93c6a12000b2a98056543478af77b4d0772d78419f3095f7f7b",
)
TTS_CLIP = (
    "https://huggingface.co/datasets/zhaochenyang20/seed-tts-eval-mini/resolve/"
    "0df0b57b45253d5a9fa0b0e98846642f235f828e/en/prompt-wavs/common_voice_en_10119832.wav",
    "af3ac928e98cdb171c9abdc611813f2cc40c52b71167790b785628104f81f389",
)
RED_IMAGE = (
    "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAIAAAAlC+aJAAAAb0lEQVR4n"
    "O3PAQkAAAyEwO9feoshgnABdLep8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8"
    "QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3I8QUNyPEFDcjxBQ3IPanc8OLDQitx"
    "AAAAAElFTkSuQmCC"
)


def require(condition, message):
    if not condition:
        raise ValueError(message)


def fixture(source):
    url, expected_sha = source
    with urlopen(url, timeout=45) as response:
        data = response.read()
    require(hashlib.sha256(data).hexdigest() == expected_sha, "audio fixture checksum mismatch")
    return data


def post(args, endpoint, payload, content_type="application/json"):
    headers = {"Content-Type": content_type}
    if key := os.environ.get("AIBRIX_API_KEY"):
        headers["Authorization"] = f"Bearer {key}"
    body = json.dumps(payload).encode() if content_type == "application/json" else payload
    request = Request(args.base_url.rstrip("/") + endpoint, data=body, headers=headers)
    return urlopen(request, timeout=args.timeout)


def check_wav(data, rate=None, channels=None):
    with wave.open(io.BytesIO(data), "rb") as wav:
        actual_rate = wav.getframerate()
        actual_channels = wav.getnchannels()
        frames = wav.getnframes()
        require(frames > 0, "WAV contains no samples")
        require(
            len(wav.readframes(frames)) == frames * actual_channels * wav.getsampwidth(),
            "truncated WAV",
        )
    require(rate is None or rate == actual_rate, f"unexpected WAV sample rate: {actual_rate}")
    require(channels is None or channels == actual_channels, f"unexpected WAV channels: {actual_channels}")
    return f"{actual_rate} Hz, {actual_channels} channel(s), {frames / actual_rate:.2f}s"


def save_wav(args, name, data, rate=None, channels=None):
    info = check_wav(data, rate, channels)
    args.output_dir.mkdir(parents=True, exist_ok=True)
    path = args.output_dir / f"{name}.wav"
    path.write_bytes(data)
    print(f"{path} ({info})")


def check_asr(args):
    boundary = "aibrix-sglang-omni-smoke-boundary"
    parts = [
        f'--{boundary}\r\nContent-Disposition: form-data; name="model"\r\n\r\nqwen3-asr\r\n'.encode(),
        f'--{boundary}\r\nContent-Disposition: form-data; name="response_format"\r\n\r\njson\r\n'.encode(),
        (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="cars.wav"\r\n'
         "Content-Type: audio/wav\r\n\r\n").encode(),
        fixture(ASR_CLIP),
        f"\r\n--{boundary}--\r\n".encode(),
    ]
    with post(args, "/v1/audio/transcriptions", b"".join(parts), f"multipart/form-data; boundary={boundary}") as response:
        text = json.load(response)["text"]
    require("cars" in text.casefold() and "picture" in text.casefold(), f"unexpected transcript: {text!r}")
    print(text)


def check_tts(args):
    reference = base64.b64encode(fixture(TTS_CLIP)).decode()
    with post(args, "/v1/audio/speech", {
        "model": "qwen3-tts",
        "input": "This is a speech synthesis test for A I Brix.",
        "references": [{
            "audio_path": "data:audio/wav;base64," + reference,
            "text": "We asked over twenty different people, and they all said it was his.",
        }],
        "response_format": "wav",
    }) as response:
        save_wav(args, "qwen3-tts", response.read(), rate=24000, channels=1)


def check_music(args):
    with post(args, "/v1/audio/speech", {
        "model": "minimax-music3",
        "input": "[Verse]\nClouds above, and stars below\nFollow where the evening goes",
        "instructions": "Gentle folk with acoustic guitar",
        "seed": 42,
        "max_new_tokens": 100,
        "response_format": "wav",
    }) as response:
        save_wav(args, "minimax-music3", response.read(), rate=32000, channels=2)


def check_chat_stream(args, request, expect_audio):
    text = []
    audio_chunks = 0
    finished = False
    done = False
    with post(args, "/v1/chat/completions", {**request, "stream": True}) as response:
        require(response.headers.get_content_type() == "text/event-stream", "expected text/event-stream")
        for line in response:
            if not line.startswith(b"data:"):
                continue
            data = line[5:].strip()
            if data == b"[DONE]":
                done = True
                break
            event = json.loads(data)
            require("error" not in event, f"SSE error: {event.get('error')}")
            for choice in event.get("choices", []):
                finished = finished or bool(choice.get("finish_reason"))
                delta = choice.get("delta", {})
                text.append(delta.get("content") or "")
                if audio := (delta.get("audio") or {}).get("data"):
                    check_wav(base64.b64decode(audio, validate=True))
                    audio_chunks += 1
    require(done and finished and "".join(text).strip(), "incomplete SSE response")
    require(not expect_audio or audio_chunks > 0, "SSE response has no audio")
    print(f"SSE: {''.join(text)} ({audio_chunks} audio chunks)")


def check_omni(args, empty_messages=False):
    request = {"model": "qwen3-omni", "max_tokens": 40}
    if empty_messages:
        clip = base64.b64encode(fixture(ASR_CLIP)).decode()
        request.update(messages=[], audios=["data:audio/wav;base64," + clip], modalities=["text"])
    else:
        request.update(
            messages=[{"role": "user", "content": "What color is the image? Answer in one short sentence."}],
            images=[RED_IMAGE],
            modalities=["text", "audio"],
            audio={"format": "wav"},
        )
    with post(args, "/v1/chat/completions", request) as response:
        message = json.load(response)["choices"][0]["message"]
    text = message.get("content") or ""
    require(text.strip(), "chat response has no text")
    print(text)
    if not empty_messages:
        require("red" in text.casefold(), f"unexpected image description: {text!r}")
        save_wav(args, "qwen3-omni", base64.b64decode(message["audio"]["data"], validate=True), rate=24000)
    check_chat_stream(args, request, expect_audio=not empty_messages)


def main():
    cases = {
        "asr": check_asr,
        "tts": check_tts,
        "omni": check_omni,
        "music": check_music,
        "omni-empty": lambda args: check_omni(args, empty_messages=True),
    }
    parser = argparse.ArgumentParser(description="Check an SGLang-Omni sample.")
    parser.add_argument("case", choices=cases)
    parser.add_argument("--base-url", required=True, help="Service port-forward or Gateway URL, without /v1")
    parser.add_argument("--timeout", type=float, default=300, help="HTTP timeout in seconds")
    parser.add_argument("--output-dir", type=Path, default=Path("sglang-omni-results"))
    args = parser.parse_args()
    try:
        cases[args.case](args)
    except HTTPError as exc:
        print(f"HTTP {exc.code}: {exc.read(512).decode(errors='replace')}", file=sys.stderr)
        return 1
    except (URLError, TimeoutError, ValueError, KeyError, IndexError, wave.Error, EOFError) as exc:
        print(f"{args.case}: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
