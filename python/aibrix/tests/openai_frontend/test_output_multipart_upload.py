# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#       http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Exercise real storage chunking without retaining uploaded video in the SDK."""

import asyncio
import hashlib
import io
import os
import threading
import tracemalloc
from types import SimpleNamespace

import pytest

from aibrix.openai_frontend.proxy.output.output_writer import (
    OutputWriteError,
    OutputWriter,
)
from aibrix.openai_frontend.schemas.output import OutputRequest
from aibrix.storage.base import StorageConfig
from aibrix.storage.s3 import S3Storage
from aibrix.storage.tos import TOSStorage

PART_SIZE = StorageConfig().multipart_threshold


class DigestClient:
    """Hash each part and record ordering; never retain a whole output."""

    def __init__(self, backend, fail_part=None):
        self.backend = backend
        self.fail_part = fail_part
        self.uploads = {}
        self.completed = []
        self.aborted = []

    def create_multipart_upload(self, **kwargs):
        key = kwargs["Key" if self.backend == "s3" else "key"]
        self.uploads[key] = SimpleNamespace(
            digest=hashlib.sha256(), sizes=[], numbers=[]
        )
        return (
            {"UploadId": key}
            if self.backend == "s3"
            else SimpleNamespace(upload_id=key)
        )

    def upload_part(self, **kwargs):
        if self.backend == "s3":
            key, number, body = kwargs["Key"], kwargs["PartNumber"], kwargs["Body"]
        else:
            key, number = kwargs["key"], kwargs["part_number"]
            body = kwargs["content"].read(PART_SIZE + 1)
        assert 0 < len(body) <= PART_SIZE
        if number == self.fail_part:
            raise OSError("part upload failed")
        upload = self.uploads[key]
        upload.digest.update(body)
        upload.sizes.append(len(body))
        upload.numbers.append(number)
        return (
            {"ETag": f"etag-{number}"}
            if self.backend == "s3"
            else SimpleNamespace(etag=f"etag-{number}")
        )

    def complete_multipart_upload(self, **kwargs):
        if self.backend == "s3":
            key = kwargs["Key"]
            numbers = [
                part["PartNumber"] for part in kwargs["MultipartUpload"]["Parts"]
            ]
        else:
            key = kwargs["key"]
            numbers = [part.part_number for part in kwargs["parts"]]
        assert numbers == self.uploads[key].numbers
        self.completed.append(key)

    def abort_multipart_upload(self, **kwargs):
        self.aborted.append(kwargs["Key" if self.backend == "s3" else "key"])

    def put_object(self, **kwargs):
        pytest.fail("Large video must use multipart upload")


def storage_with_client(backend, client):
    # Use the real storage methods, skipping credential/network initialization.
    storage = object.__new__(S3Storage if backend == "s3" else TOSStorage)
    storage.config = StorageConfig()
    storage.bucket_name = "bucket"
    storage.client = client
    return storage


@pytest.mark.asyncio
@pytest.mark.parametrize("backend", ["s3", "tos"])
@pytest.mark.parametrize("size_mib", [48, 96])
async def test_concurrent_video_upload_memory_is_bounded(
    tmp_path, backend, size_mib, record_property
):
    size = size_mib * 1024 * 1024 + 17
    sources = [tmp_path / f"video-{index}.mp4" for index in range(2)]
    expected = []
    for source in sources:
        with source.open("wb") as stream:
            stream.write(b"video-start")
            stream.truncate(size)
            stream.seek(size - 9)
            stream.write(b"video-end")
        digest = hashlib.sha256()
        with source.open("rb") as stream:
            while chunk := stream.read(PART_SIZE):
                digest.update(chunk)
        expected.append(digest.hexdigest())
    client = DigestClient(backend)
    writer = OutputWriter(lambda: storage_with_client(backend, client))
    spec = OutputRequest(url=f"{backend}://bucket/out")
    await writer.validate_destination(spec)

    tracemalloc.start()
    try:
        results = await asyncio.gather(
            *(
                writer.write_bundle(spec, None, f"job-{index}.json", [str(source)])
                for index, source in enumerate(sources)
            )
        )
        _, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    record_property("peak_upload_bytes", peak)

    for index, (receipt, total) in enumerate(results):
        key = f"out/job-{index}-0.mp4"
        upload = client.uploads[key]
        assert receipt.artifacts == [f"job-{index}-0.mp4"]
        assert total == size
        assert upload.digest.hexdigest() == expected[index]
        assert upload.sizes == [PART_SIZE] * (size // PART_SIZE) + [size % PART_SIZE]
        assert upload.numbers == list(range(1, len(upload.sizes) + 1))
        assert not sources[index].exists()
    assert set(client.completed) == set(client.uploads)
    assert not client.aborted
    # Allow SDK wrappers plus overlapping reads for both concurrent requests.
    # A whole-file allocation exceeds this budget even for the smaller video.
    assert peak < 8 * PART_SIZE, f"video upload allocated {peak / 1024**2:.1f} MiB"


@pytest.mark.asyncio
@pytest.mark.parametrize("backend", ["s3", "tos"])
@pytest.mark.parametrize("outcome", ["success", "read_error", "upload_error", "cancel"])
async def test_multipart_read_finishes_before_source_cleanup(
    monkeypatch, tmp_path, backend, outcome
):
    main_thread = threading.get_ident()
    entered, release, finished = (threading.Event() for _ in range(3))
    readers = []
    fdopen = os.fdopen

    class BlockingReader(io.BufferedReader):
        def read(self, size=-1):
            assert threading.get_ident() != main_thread, "read blocked event loop"
            assert 0 < size <= PART_SIZE, "video was read without a chunk limit"
            if not entered.is_set():
                entered.set()
                try:
                    assert release.wait(5)
                    if outcome == "read_error":
                        raise OSError("video read failed")
                    return super().read(size)
                finally:
                    finished.set()
            return super().read(size)

    def open_reader(fd, *args, **kwargs):
        reader = BlockingReader(fdopen(fd, *args, **kwargs).detach())
        readers.append(reader)
        return reader

    source = tmp_path / "video.mp4"
    with source.open("wb") as stream:
        stream.truncate(2 * PART_SIZE + 17)
    client = DigestClient(backend, fail_part=2 if outcome == "upload_error" else None)
    writer = OutputWriter(lambda: storage_with_client(backend, client))
    monkeypatch.setattr(os, "fdopen", open_reader)
    task = asyncio.create_task(
        writer.write_bundle(
            OutputRequest(url=f"{backend}://bucket/out"),
            None,
            "job.json",
            [str(source)],
        )
    )
    try:
        assert await asyncio.to_thread(entered.wait, 2)
        if outcome == "cancel":
            task.cancel()
            await asyncio.sleep(0)
            task.cancel()
        await asyncio.sleep(0)
        assert not task.done() and source.exists() and not readers[0].closed
        release.set()
        if outcome == "success":
            receipt, total = await asyncio.wait_for(task, 5)
            assert receipt.artifacts == ["job-0.mp4"]
            assert total == 2 * PART_SIZE + 17
        else:
            with pytest.raises(
                asyncio.CancelledError if outcome == "cancel" else OutputWriteError
            ):
                await asyncio.wait_for(task, 5)
        assert finished.is_set() and readers[0].closed and not source.exists()
        if outcome in ("success", "cancel"):
            # Existing cancellation semantics settle the protected SDK upload,
            # then propagate cancellation without returning a success receipt.
            assert client.completed == ["out/job-0.mp4"]
            assert not client.aborted
        else:
            assert client.aborted == ["out/job-0.mp4"]
            assert not client.completed
    finally:
        release.set()
        await asyncio.gather(task, return_exceptions=True)
