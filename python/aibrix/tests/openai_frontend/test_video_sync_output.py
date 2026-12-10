# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Validation and persistence boundaries for staged synchronous video uploads."""

import asyncio
import json
import tempfile
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest
import pytest_asyncio
from starlette.requests import Request

from aibrix.openai_frontend.engine import proxy_engine
from aibrix.openai_frontend.engine.proxy_engine import EngineState, ProxyEngine
from aibrix.openai_frontend.frontend.fastapi_frontend import FastApiFrontend
from aibrix.openai_frontend.proxy.output import multipart_output, output_writer
from aibrix.openai_frontend.proxy.output.output_writer import OutputWriter
from aibrix.openai_frontend.proxy.runtime import video_sync
from aibrix.openai_frontend.proxy.runtime.engine_spec import VLLM_OMNI_SPEC
from aibrix.openai_frontend.utils.utils import ClientError
from aibrix.storage.types import StorageType

PATH = "/v1/videos/sync?flag=a%2Fb&flag=c"
VIDEO = b"\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\xffvideo"


@pytest_asyncio.fixture
async def harness(monkeypatch, tmp_path, request):
    h = SimpleNamespace(
        video_id="video_gen_1",
        file_name="download-label.mp4",
        file_state="regular",
        complete_on_create=False,
        job_metadata={},
        storage_type=StorageType.TOS,
        bucket="bucket",
        storage_error=None,
        storage_calls=0,
        reject_create=False,
        content=VIDEO,
        pause_upload=False,
        pause_forwarding=False,
        reject_upload=False,
        forwarded=bytearray(),
        posts=0,
        created=0,
        deleted=[],
        objects={},
        uploads=[],
        forwarding=asyncio.Event(),
        uploading=asyncio.Event(),
        release_upload=asyncio.Event(),
        release_forwarding=asyncio.Event(),
        reader_stopped=asyncio.Event(),
    )
    monkeypatch.setattr(video_sync, "VIDEO_POLL_INTERVAL_SECONDS", 0)
    monkeypatch.setattr(
        proxy_engine, "DEFAULT_VIDEO_STORAGE_PATH", str(tmp_path / "omni")
    )

    def temporary_upload(*args, **kwargs):
        upload = tempfile.NamedTemporaryFile(*args, dir=tmp_path, **kwargs)
        h.uploads.append(upload)
        return upload

    monkeypatch.setattr(
        multipart_output,
        "tempfile",
        SimpleNamespace(TemporaryFile=temporary_upload),
    )

    async def put_object(key, data, **kwargs):
        h.uploading.set()
        if h.pause_upload:
            await h.release_upload.wait()
        if h.reject_upload:
            return False

        def read_content():
            content = bytearray()
            while chunk := data.read(1024):
                content.extend(chunk)
            return bytes(content)

        content = (
            data if isinstance(data, bytes) else await asyncio.to_thread(read_content)
        )
        h.objects[key] = (content, kwargs["content_type"])
        return True

    store = SimpleNamespace(
        get_type=lambda: h.storage_type,
        put_object=put_object,
    )

    def storage_factory():
        h.storage_calls += 1
        if h.storage_error is not None:
            raise h.storage_error
        store.bucket_name = h.bucket
        return store

    h.engine = ProxyEngine(
        ["unused"],
        spec=VLLM_OMNI_SPEC,
        media_dir=None if getattr(request, "param", False) else str(tmp_path / "omni"),
        fetch_media=False,
        output_writer=OutputWriter(storage_factory=storage_factory),
    )
    h.storage_path = Path(h.engine._media_dir)
    assert h.engine._owned_media_dir is None
    h.source = h.storage_path / h.video_id
    h.engine._set_state(EngineState.READY)

    class Transport(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request):
            if request.method == "POST":
                h.posts += 1
                assert (
                    request.url.query == b"flag=a%2Fb&flag=c" or not request.url.query
                )
                h.forwarded_headers = request.headers
                async for chunk in request.stream:
                    h.forwarded.extend(chunk)
                    h.forwarding.set()
                    if h.pause_forwarding:
                        try:
                            await h.release_forwarding.wait()
                        finally:
                            assert not h.uploads[-1].closed
                            h.reader_stopped.set()
                if h.reject_create:
                    return httpx.Response(422, json={"detail": "invalid engine input"})
                h.created += 1
                if h.file_state == "unsafe":
                    h.video_id = "../outside"
                if not h.complete_on_create:
                    return httpx.Response(
                        200, json={"id": h.video_id, "status": "queued"}
                    )
            elif request.method == "DELETE":
                h.deleted.append(request.url.path)
                h.source.unlink(missing_ok=True)
                return httpx.Response(200, json={"deleted": True})
            else:
                assert not request.url.path.endswith("/content")
            if h.file_state == "symlink":
                target = tmp_path / "outside.mp4"
                target.write_bytes(VIDEO)
                h.source.symlink_to(target)
            elif h.file_state != "missing":
                h.source.write_bytes(h.content)
            h.completed_job = {
                "id": h.video_id,
                "status": "completed",
                "model": "engine-model",
                "file_name": h.file_name,
                **h.job_metadata,
            }
            return httpx.Response(200, json=h.completed_job)

    h.engine._subprocess._client = httpx.AsyncClient(
        transport=Transport(), base_url="http://inner"
    )

    def set_form(output='{"url":"tos://bucket/run"}', *, output_is_file=False):
        upload = httpx.Request(
            "POST",
            f"http://frontend{PATH}",
            files=[
                ("model", (None, "minimax-h3")),
                ("prompt", (None, "生成视频。")),
                ("input_references", ("first.png", b"image\x00\xff", "image/png")),
                ("output", ("output.json" if output_is_file else None, output)),
            ],
        )
        h.body = upload.read()
        h.headers = {
            "content-type": upload.headers["content-type"],
            "content-length": upload.headers["content-length"],
        }
        h.expected = httpx.Request(
            "POST",
            f"http://frontend{PATH}",
            headers={"content-type": h.headers["content-type"]},
            files=[
                ("model", (None, "minimax-h3")),
                ("prompt", (None, "生成视频。")),
                ("input_references", ("first.png", b"image\x00\xff", "image/png")),
            ],
        ).read()

    h.set_form = set_form
    h.set_form()
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(FastApiFrontend(h.engine).app),
        base_url="http://frontend",
    ) as h.client:
        try:
            yield h
            assert not h.engine._in_flight
            assert len(h.deleted) == h.created
            assert not h.source.exists()
            assert all(upload.closed for upload in h.uploads)
            assert not list(tmp_path.glob("aibrix-video-upload-*"))
        finally:
            h.release_upload.set()
            h.release_forwarding.set()
            await h.engine.aclose()


@pytest.mark.asyncio
@pytest.mark.parametrize("destination", ["local", "tos", "s3"])
@pytest.mark.parametrize(
    "file_name, content, suffix, media_type",
    [
        ("download-label.mp4", VIDEO, ".mp4", "video/mp4"),
        (
            "download-label.webm",
            b"\x1a\x45\xdf\xa3webm-video",
            ".webm",
            "video/webm",
        ),
    ],
)
async def test_video_sync_persists_declared_video_format(
    harness, tmp_path, destination, file_name, content, suffix, media_type
):
    h = harness
    h.file_name = file_name
    h.content = content
    output = (
        str(tmp_path / "out")
        if destination == "local"
        else f"{destination}://bucket/run"
    )
    if destination == "s3":
        h.storage_type = StorageType.S3
    h.set_form(json.dumps({"url": output}))

    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 200, response.text
    receipt = response.json()
    assert receipt["id"].startswith("video-")
    assert receipt["id"] != h.video_id
    assert receipt["status"] == "completed"
    assert receipt["model"] == "engine-model"
    assert isinstance(receipt["created_at"], int)
    assert receipt["output"]["url"] == output
    (artifact,) = receipt["output"]["artifacts"]
    assert artifact == f"{receipt['id']}-0{suffix}"
    assert receipt["url"] == f"{output}/{artifact}"
    assert receipt["urls"] == [receipt["url"]]
    assert "file_path" not in receipt and "file_paths" not in receipt
    if destination == "local":
        assert (tmp_path / "out" / artifact).read_bytes() == content
        assert h.storage_calls == 0
    else:
        assert h.objects == {f"run/{artifact}": (content, media_type)}
        # Preflight and persistence share the same initialized storage backend.
        assert h.storage_calls == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("complete_on_create", [False, True], ids=["poll", "create"])
@pytest.mark.parametrize("created_at", [123.5, None])
async def test_video_sync_receipt_preserves_completed_job_metadata(
    harness, complete_on_create, created_at
):
    h = harness
    h.complete_on_create = complete_on_create
    h.job_metadata = {
        "created_at": created_at,
        "completed_at": 124.5,
        "inference_time_s": 1.25,
        "stage_durations": {"diffusion": 1.1, "decode": 0.0},
        "peak_memory_mb": 2000.0,
        "progress": {"frames": 8},
        "seconds": "vendor-duration",
        "error": None,
        "data": {"vendor_metadata": [None, False, 0]},
        "extension": {"nested": ["kept", {"value": 1.2345678901234567}]},
        "file_path": str(h.source),
        "file_paths": [str(h.source)],
        "url": h.source.as_uri(),
        "urls": [h.source.as_uri()],
    }
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 200, response.text
    receipt = response.json()
    artifact = f"{receipt['id']}-0.mp4"
    location = f"tos://bucket/run/{artifact}"
    assert receipt == {
        **h.completed_job,
        "id": receipt["id"],
        "output": receipt["output"],
        "file_path": location,
        "file_paths": [location],
        "url": location,
        "urls": [location],
    }
    assert receipt["id"].startswith("video-") and receipt["id"] != h.video_id
    assert receipt["output"] == {"url": "tos://bucket/run", "artifacts": [artifact]}
    # Completed-job metadata stays in HTTP; persistence contains only the video.
    assert h.objects == {f"run/{artifact}": (VIDEO, "video/mp4")}


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "file_name", [None, 123, "download-label.unknown", "download-label.txt"]
)
async def test_video_sync_unrecognized_format_never_defaults_to_mp4(harness, file_name):
    h = harness
    h.file_name = file_name
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 500, response.text
    assert "output" not in response.json() and not h.objects


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "file_name, content, media_type",
    [
        ("download-label.mp4", VIDEO, "video/mp4"),
        ("download-label.webm", b"\x1a\x45\xdf\xa3webm-video", "video/webm"),
    ],
)
async def test_video_sync_presigned_url_only_reaches_output_writer(
    harness, monkeypatch, file_name, content, media_type
):
    h = harness
    h.file_name = file_name
    h.content = content
    url = "https://uploads.example/video.mp4?signature=frontend-only-token&expires=123"
    h.set_form(json.dumps({"url": url}))
    uploads = []

    async def put(request):
        uploads.append(
            (
                request.method,
                str(request.url),
                await request.aread(),
                request.headers["content-type"],
            )
        )
        return httpx.Response(200)

    monkeypatch.setattr(
        output_writer,
        "httpx",
        SimpleNamespace(
            AsyncClient=lambda **kwargs: httpx.AsyncClient(
                transport=httpx.MockTransport(put), **kwargs
            )
        ),
    )
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 200, response.text
    assert uploads == [("PUT", url, content, media_type)]
    assert response.json()["output"] == {"url": url, "artifacts": [url]}
    assert response.json()["url"] == url
    assert response.json()["urls"] == [url]
    assert h.forwarded == h.expected
    assert "content-length" not in h.forwarded_headers
    assert h.forwarded_headers["transfer-encoding"] == "chunked"
    assert url.encode() not in h.forwarded
    assert b'name="output"' not in h.forwarded
    assert h.storage_calls == 0


@pytest.mark.asyncio
async def test_video_sync_waits_for_upload_and_uses_unique_names(harness):
    h = harness
    h.pause_upload = True
    task = asyncio.create_task(h.client.post(PATH, content=h.body, headers=h.headers))
    try:
        await asyncio.wait_for(h.uploading.wait(), 2)
        assert not task.done() and h.engine._in_flight
        assert h.source.read_bytes() == VIDEO and not h.deleted
        h.release_upload.set()
        first = await asyncio.wait_for(task, 2)
        second = await h.client.post(PATH, content=h.body, headers=h.headers)
        assert first.status_code == second.status_code == 200
        assert first.json()["id"] != second.json()["id"]
        assert len(h.objects) == 2
    finally:
        h.release_upload.set()
        await asyncio.gather(task, return_exceptions=True)


@pytest.mark.asyncio
async def test_video_sync_stages_entire_upload_before_forwarding(harness):
    h = harness
    h.headers.pop("content-length")
    release = asyncio.Event()
    received = asyncio.Event()

    async def chunks():
        yield h.body[:100]
        received.set()
        await release.wait()
        for offset in range(100, len(h.body), 13):
            yield h.body[offset : offset + 13]

    task = asyncio.create_task(h.client.post(PATH, content=chunks(), headers=h.headers))
    try:
        await asyncio.wait_for(received.wait(), 2)
        assert not h.forwarded and not h.posts
        assert not task.done() and not h.created
        assert len(h.uploads) == 1 and not h.uploads[0].closed
        release.set()
        response = await asyncio.wait_for(task, 2)
        assert response.status_code == 200, response.text
        assert h.forwarded == h.expected
    finally:
        release.set()
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "output, output_is_file",
    [
        ("{", False),
        ("x" * (64 * 1024 + 1), False),
        ('{"url":"ftp://host/video"}', False),
        ('{"url":"tos://bucket/run","unexpected":true}', False),
        ('{"url":"tos://bucket/run"}', True),
    ],
    ids=["json", "oversized", "scheme", "schema", "file"],
)
@pytest.mark.parametrize("reject_create", [False, True])
async def test_video_sync_validates_trailing_output_before_forwarding(
    harness, output, output_is_file, reject_create
):
    h = harness
    h.reject_create = reject_create
    h.set_form(output, output_is_file=output_is_file)
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 400, response.text
    assert not h.forwarded and not h.posts and not h.objects


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", ["type", "bucket", "factory"])
async def test_video_sync_checks_storage_configuration_before_creating_job(
    harness, failure
):
    h = harness
    if failure == "type":
        h.storage_type = StorageType.S3
    elif failure == "bucket":
        h.bucket = "other-bucket"
    else:
        h.storage_error = RuntimeError("storage initialization failed")
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 500, response.text
    assert not h.forwarded and not h.posts and not h.objects
    assert h.storage_calls == 1


@pytest.mark.asyncio
async def test_video_sync_valid_output_preserves_engine_error(harness):
    h = harness
    h.reject_create = True
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 422, response.text
    assert response.json()["detail"] == "invalid engine input"
    assert h.forwarded == h.expected and h.posts == 1
    assert not h.created and not h.objects


@pytest.mark.asyncio
@pytest.mark.parametrize("interrupt", ["cancel", "disconnect", "shutdown"])
async def test_video_sync_interrupted_staging_cleans_upload_without_creating_job(
    harness, interrupt
):
    h = harness
    messages = asyncio.Queue()
    messages.put_nowait(
        {"type": "http.request", "body": h.body[:100], "more_body": True}
    )
    waiting = asyncio.Event()

    async def receive():
        if messages.empty():
            waiting.set()
        return await messages.get()

    request = Request(
        {
            "type": "http",
            "method": "POST",
            "path": "/v1/videos/sync",
            "query_string": b"",
            "headers": [
                (key.encode(), value.encode()) for key, value in h.headers.items()
            ],
        },
        receive,
    )
    task = asyncio.create_task(h.engine.forward_multipart(request.url.path, request))
    stopper = None
    try:
        await asyncio.wait_for(waiting.wait(), 2)
        assert len(h.uploads) == 1 and not h.uploads[0].closed
        if interrupt == "cancel":
            task.cancel()
        elif interrupt == "disconnect":
            messages.put_nowait({"type": "http.disconnect"})
        else:
            stopper = asyncio.create_task(h.engine.aclose())
        error = asyncio.CancelledError if interrupt == "cancel" else ClientError
        with pytest.raises(error):
            await asyncio.wait_for(task, 2)
        if stopper is not None:
            await asyncio.wait_for(stopper, 2)
        assert not h.posts and not h.forwarded
    finally:
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        if stopper is not None:
            await asyncio.gather(stopper, return_exceptions=True)


@pytest.mark.asyncio
async def test_video_sync_truncated_upload_never_reaches_engine(harness):
    h = harness
    response = await h.client.post(PATH, content=h.body[:-20], headers=h.headers)
    assert response.status_code == 400, response.text
    assert not h.posts and not h.forwarded


@pytest.mark.asyncio
async def test_video_sync_disconnect_during_destination_validation_stops_before_post(
    harness, monkeypatch
):
    h = harness
    validating = asyncio.Event()
    release = asyncio.Event()

    async def validate_destination(output):
        assert output.url == "tos://bucket/run"
        validating.set()
        await release.wait()

    monkeypatch.setattr(
        h.engine._output_writer, "validate_destination", validate_destination
    )
    messages = asyncio.Queue()
    messages.put_nowait({"type": "http.request", "body": h.body, "more_body": False})
    request = Request(
        {
            "type": "http",
            "method": "POST",
            "path": "/v1/videos/sync",
            "query_string": b"",
            "headers": [
                (key.encode(), value.encode()) for key, value in h.headers.items()
            ],
        },
        messages.get,
    )
    task = asyncio.create_task(h.engine.forward_multipart(request.url.path, request))
    try:
        await asyncio.wait_for(validating.wait(), 2)
        messages.put_nowait({"type": "http.disconnect"})
        with pytest.raises(ClientError, match="Client disconnected"):
            await asyncio.wait_for(task, 2)
        assert not h.posts and not h.forwarded
    finally:
        release.set()
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)


@pytest.mark.asyncio
async def test_video_sync_cancel_during_engine_upload_drains_reader_before_closing_file(
    harness,
):
    h = harness
    h.pause_forwarding = True
    task = asyncio.create_task(h.client.post(PATH, content=h.body, headers=h.headers))
    try:
        await asyncio.wait_for(h.forwarding.wait(), 2)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await asyncio.wait_for(task, 2)
        assert h.reader_stopped.is_set()
        assert h.uploads[-1].closed
        assert h.posts == 1 and not h.created
    finally:
        h.release_forwarding.set()
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)


@pytest.mark.asyncio
@pytest.mark.parametrize("known_length", [False, True])
async def test_video_sync_staging_respects_input_size_limit(harness, known_length):
    h = harness
    headers = h.headers.copy()
    if not known_length:
        headers.pop("content-length")

    async def chunks():
        for offset in range(0, len(h.body), 100):
            yield h.body[offset : offset + 100]

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(
            FastApiFrontend(h.engine, http_max_input_size=len(h.body) - 10).app
        ),
        base_url="http://frontend",
    ) as client:
        response = await client.post(PATH, content=chunks(), headers=headers)
    assert response.status_code == 413, response.text
    assert not h.posts and not h.forwarded
    if known_length:
        # Rejection from headers happens before a temporary upload is needed.
        assert not h.uploads


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", ["empty", "upload"])
async def test_video_sync_failure_never_returns_a_receipt(harness, failure):
    h = harness
    if failure == "empty":
        h.content = b""
    else:
        h.reject_upload = True
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 500, response.text
    assert "output" not in response.json() and not h.objects


@pytest.mark.asyncio
@pytest.mark.parametrize("interrupt", ["cancel", "disconnect", "shutdown"])
@pytest.mark.parametrize(
    "harness", [False, True], indirect=True, ids=["explicit-dir", "default-dir"]
)
async def test_video_sync_interruption_waits_for_upload_before_deleting_source(
    harness, interrupt
):
    h = harness
    h.pause_upload = True
    messages = asyncio.Queue()
    messages.put_nowait({"type": "http.request", "body": h.body, "more_body": False})
    request = Request(
        {
            "type": "http",
            "method": "POST",
            "path": "/v1/videos/sync",
            "query_string": b"",
            "headers": [
                (key.encode(), value.encode()) for key, value in h.headers.items()
            ],
        },
        messages.get,
    )
    task = asyncio.create_task(h.engine.forward_multipart(request.url.path, request))
    stopper = None
    try:
        await asyncio.wait_for(h.uploading.wait(), 2)
        if interrupt == "cancel":
            task.cancel()
        elif interrupt == "disconnect":
            messages.put_nowait({"type": "http.disconnect"})
        else:
            stopper = asyncio.create_task(h.engine.aclose())
        await asyncio.sleep(0)
        await asyncio.sleep(0)
        if interrupt == "cancel":
            # Repeated cancellation must still wait while storage owns the source.
            task.cancel()
            await asyncio.sleep(0)
        assert not task.done() and h.engine._in_flight
        assert h.storage_path.is_dir() and h.source.exists() and not h.deleted
        if stopper is not None:
            assert not stopper.done()
        h.release_upload.set()
        error = asyncio.CancelledError if interrupt == "cancel" else ClientError
        with pytest.raises(error):
            await asyncio.wait_for(task, 2)
        if stopper is not None:
            await asyncio.wait_for(stopper, 2)
            assert h.storage_path.is_dir()
    finally:
        h.release_upload.set()
        await asyncio.gather(task, return_exceptions=True)
        if stopper is not None:
            await asyncio.gather(stopper, return_exceptions=True)


@pytest.mark.asyncio
@pytest.mark.parametrize("file_state", ["missing", "symlink", "unsafe"])
async def test_local_video_invalid_source_never_returns_a_receipt(harness, file_state):
    h = harness
    h.file_state = file_state
    response = await h.client.post(PATH, content=h.body, headers=h.headers)
    assert response.status_code == 500, response.text
    assert "output" not in response.json() and not h.objects
