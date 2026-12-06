# Copyright 2024 The Aibrix Team.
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

"""Tests for the alternative BaseStorage2 aggregation path."""

import asyncio
from io import BytesIO
from types import SimpleNamespace
from typing import Union
from unittest.mock import AsyncMock, Mock

import pytest
import tos

from aibrix.storage import base as base_module
from aibrix.storage import base2 as base2_module
from aibrix.storage.base import (
    LOCAL_PART_PROVIDER_MARKER,
    LOCAL_PART_PROVIDER_MARKER_VALUE,
    BaseStorage,
    StorageConfig,
)
from aibrix.storage.base2 import BaseStorage2
from aibrix.storage.reader import Reader
from aibrix.storage.s3 import S3Storage
from aibrix.storage.tos import TOSStorage
from tests.storage.conftest import NativeMultipartTestStorage


class FakeS3Client:
    def __init__(self, responses: list[dict] | None = None) -> None:
        self.responses = responses or [{}]
        self.calls: list[dict] = []

    def delete_objects(self, **kwargs):
        self.calls.append(kwargs)
        return self.responses.pop(0)


class FakeTOSClient:
    def __init__(self, responses: list[object] | None = None) -> None:
        self.responses = responses or [SimpleNamespace(error=[])]
        self.calls: list[dict] = []

    def delete_multi_objects(self, **kwargs):
        self.calls.append(kwargs)
        return self.responses.pop(0)


class DelayedMultipartTestStorage(NativeMultipartTestStorage):
    """Storage double that delays staged part reads to expose concurrency."""

    def __init__(
        self,
        multipart_threshold: int = 8,
        max_session_concurrency: int = 3,
        part_delays: dict[int, float] | None = None,
    ) -> None:
        super().__init__(multipart_threshold=multipart_threshold)
        self.config.max_session_concurrency = max_session_concurrency
        # Per part-number read delay; parts without an entry use 0.01s.
        self.part_delays = part_delays or {}
        self.active_part_gets = 0
        self.max_parallel_part_gets = 0
        # Part numbers in the order their reads started and finished.
        self.part_get_starts: list[int] = []
        self.part_get_finishes: list[int] = []

    async def get_object(
        self,
        key: str,
        range_start: int | None = None,
        range_end: int | None = None,
    ) -> bytes:
        is_staged_part = ".multipart/" in key and "/part_" in key
        part_number = int(key.rsplit("/part_", 1)[1]) if is_staged_part else 0
        if is_staged_part:
            self.part_get_starts.append(part_number)
            self.active_part_gets += 1
            self.max_parallel_part_gets = max(
                self.max_parallel_part_gets, self.active_part_gets
            )
            await asyncio.sleep(self.part_delays.get(part_number, 0.01))
        try:
            return await super().get_object(key, range_start, range_end)
        finally:
            if is_staged_part:
                self.active_part_gets -= 1
                self.part_get_finishes.append(part_number)


class TestBaseStorage2:
    @pytest.mark.asyncio
    @pytest.mark.parametrize("strategy", [{"byline": 1}, {"bysize": 4}, {"bysize": 8}])
    @pytest.mark.parametrize("fail_create", [True, False])
    async def test_multipart_upload_failure_cleanup(
        self, monkeypatch, strategy, fail_create
    ):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        error = RuntimeError("multipart upload failed")
        create = AsyncMock(
            return_value="upload", side_effect=error if fail_create else None
        )
        abort = AsyncMock()
        native_abort = AsyncMock()
        monkeypatch.setattr(storage, "create_multipart_upload", create)
        monkeypatch.setattr(storage, "abort_multipart_upload", abort)
        monkeypatch.setattr(storage, "_native_abort_multipart_upload", native_abort)
        monkeypatch.setattr(storage, "_upload_by_lines", AsyncMock(side_effect=error))
        monkeypatch.setattr(storage, "_upload_by_size", AsyncMock(side_effect=error))

        with pytest.raises(RuntimeError) as raised:
            await storage.multipart_upload("key", b"data", **strategy)

        assert raised.value is error
        if fail_create:
            abort.assert_not_awaited()
            native_abort.assert_not_awaited()
        elif strategy.get("bysize", 0) >= 8:
            native_abort.assert_awaited_once_with("key", "upload")
            abort.assert_not_awaited()
        else:
            abort.assert_awaited_once_with("key", "upload")
            native_abort.assert_not_awaited()

    @pytest.mark.asyncio
    async def test_small_parts_completion_uses_native_buffered_aggregation(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        key = "test/native_small_parts.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate((b"abc", b"def", b"ghi", b"jk"), start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"abcdefghijk"
        assert key not in storage.put_object_calls
        assert len(storage.native_create_calls) == 1
        assert [call["size"] for call in storage.native_upload_part_calls] == [8, 3]

        final_metadata = await storage.head_object(key)
        assert final_metadata.content_type == "text/plain"
        assert final_metadata.metadata == {"source": "batch"}

        multipart_prefix = storage._multipart_upload_key(upload_id, "")
        assert storage.list_objects_calls == [multipart_prefix]
        assert not [
            obj_key
            for obj_key in storage.objects
            if obj_key.startswith(multipart_prefix)
        ]
        assert storage.delete_object_calls == [
            storage._multipart_upload_key(upload_id),
            storage._multipart_upload_part_key(upload_id, 1),
            storage._multipart_upload_part_key(upload_id, 2),
            storage._multipart_upload_part_key(upload_id, 3),
            storage._multipart_upload_part_key(upload_id, 4),
        ]

    @pytest.mark.asyncio
    @pytest.mark.parametrize("part_count", [900, 999, 1000, 1205, 5000])
    async def test_small_parts_completion_cleans_all_listing_pages(self, part_count):
        storage = NativeMultipartTestStorage(multipart_threshold=64)
        key = "test/paginated_small_parts.txt"
        upload_id = await storage.create_multipart_upload(key, small_parts=True)
        payloads = [f"part-{number}\n".encode() for number in range(part_count)]
        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate(payloads, start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        failed_parts = await storage.complete_multipart_upload(key, upload_id, parts)

        assert failed_parts == []
        assert await storage.get_object(key) == b"".join(payloads)
        assert not any(obj_key.startswith(".multipart/") for obj_key in storage.objects)
        multipart_prefix = storage._multipart_upload_key(upload_id, "")
        assert storage.list_objects_calls == [multipart_prefix] * (
            part_count // 1000 + 1
        )
        assert storage.native_abort_calls == []

    @pytest.mark.asyncio
    @pytest.mark.parametrize(
        "abort_upload",
        [BaseStorage.abort_multipart_upload, BaseStorage2.abort_multipart_upload],
        ids=["legacy", "base2"],
    )
    async def test_abort_multipart_upload_cleans_collected_keys_on_listing_failure(
        self, monkeypatch, abort_upload
    ):
        storage = NativeMultipartTestStorage()
        key = "test/listing_failure.txt"
        upload_id = await storage.create_multipart_upload(key, small_parts=True)
        part_keys = [
            storage._multipart_upload_part_key(upload_id, number)
            for number in range(1, 1206)
        ]
        storage.objects.update(dict.fromkeys(part_keys, b"part"))
        first_page = part_keys[:1000]
        listing = AsyncMock(
            side_effect=[(first_page, "1000"), OSError("listing failed")]
        )
        monkeypatch.setattr(storage, "list_objects", listing)

        await abort_upload(storage, key, upload_id)

        assert listing.await_count == 2
        assert not any(obj_key in storage.objects for obj_key in first_page)
        assert storage._multipart_upload_key(upload_id) not in storage.objects
        assert set(storage.objects) == set(part_keys[1000:])
        assert storage.native_abort_calls == []

    @pytest.mark.asyncio
    @pytest.mark.parametrize(
        "abort_upload",
        [BaseStorage.abort_multipart_upload, BaseStorage2.abort_multipart_upload],
        ids=["legacy", "base2"],
    )
    @pytest.mark.parametrize("metadata_delete_fails", [False, True])
    async def test_abort_multipart_upload_falls_back_when_first_listing_fails(
        self, monkeypatch, abort_upload, metadata_delete_fails
    ):
        storage = NativeMultipartTestStorage()
        key = "test/first_listing_failure.txt"
        upload_id = "upload-id"
        metadata_key = storage._multipart_upload_key(upload_id)
        deletion = AsyncMock(side_effect=OSError() if metadata_delete_fails else None)
        monkeypatch.setattr(storage, "list_objects", AsyncMock(side_effect=OSError()))
        monkeypatch.setattr(storage, "delete_object", deletion)

        await abort_upload(storage, key, upload_id)

        deletion.assert_awaited_once_with(metadata_key)
        assert storage.native_abort_calls == (
            [{"key": key, "upload_id": upload_id}] if metadata_delete_fails else []
        )

    @pytest.mark.asyncio
    @pytest.mark.parametrize(
        "abort_upload",
        [BaseStorage.abort_multipart_upload, BaseStorage2.abort_multipart_upload],
        ids=["legacy", "base2"],
    )
    async def test_abort_multipart_upload_uses_native_abort_for_empty_listing(
        self, abort_upload
    ):
        storage = NativeMultipartTestStorage()
        key = "test/native_abort.txt"
        upload_id = await storage.create_multipart_upload(key)

        await abort_upload(storage, key, upload_id)

        assert storage.native_abort_calls == [{"key": key, "upload_id": upload_id}]
        assert storage.delete_object_calls == []

    @pytest.mark.asyncio
    async def test_abort_multipart_upload_falls_back_after_batch_delete_failure(
        self, monkeypatch
    ):
        storage = NativeMultipartTestStorage()
        key = "test/batch_delete_failure.txt"
        upload_id = await storage.create_multipart_upload(key, small_parts=True)
        part_keys = [
            storage._multipart_upload_part_key(upload_id, number)
            for number in range(1, 1206)
        ]
        storage.objects.update(dict.fromkeys(part_keys, b"part"))
        objects_to_delete = sorted(storage.objects)
        batch_delete = AsyncMock(side_effect=OSError("batch delete failed"))
        delete_object = storage.delete_object

        async def fail_one_delete(obj_key):
            if obj_key == part_keys[0]:
                raise OSError("part delete failed")
            await delete_object(obj_key)

        monkeypatch.setattr(storage, "delete_objects", batch_delete)
        monkeypatch.setattr(storage, "delete_object", fail_one_delete)

        await storage.abort_multipart_upload(key, upload_id)

        batch_delete.assert_awaited_once_with(objects_to_delete)
        assert set(storage.objects) == {part_keys[0]}
        assert storage.native_abort_calls == []

    @pytest.mark.asyncio
    async def test_small_parts_native_completion_failure_preserves_staged_parts(self):
        storage = NativeMultipartTestStorage(
            multipart_threshold=8, fail_native_complete=True
        )
        key = "test/native_small_parts_failure.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate((b"abc", b"def", b"ghi", b"jk"), start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        with pytest.raises(ValueError, match="native completion failed"):
            await storage.complete_multipart_upload(key, upload_id, parts)

        assert not await storage.object_exists(key)
        assert storage.native_abort_calls == [
            {
                "key": key,
                "upload_id": storage.native_create_calls[0]["upload_id"],
            }
        ]
        assert storage.delete_object_calls == []
        assert await storage.object_exists(storage._multipart_upload_key(upload_id))
        assert await storage.object_exists(
            storage._multipart_upload_part_key(upload_id, 1)
        )
        assert await storage.object_exists(
            storage._multipart_upload_part_key(upload_id, 2)
        )
        assert await storage.object_exists(
            storage._multipart_upload_part_key(upload_id, 3)
        )
        assert await storage.object_exists(
            storage._multipart_upload_part_key(upload_id, 4)
        )

    @pytest.mark.asyncio
    async def test_small_parts_completion_prefetches_staged_part_reads(
        self, monkeypatch
    ):
        # Prefetch is bounded by its own setting, not max_session_concurrency.
        monkeypatch.setattr(base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", 3)
        storage = DelayedMultipartTestStorage(
            multipart_threshold=64, max_session_concurrency=1
        )
        key = "test/native_small_parts_prefetch.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate((b"ab", b"cd", b"ef", b"gh"), start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"abcdefgh"
        assert storage.max_parallel_part_gets == 3

    async def _stage_parts(self, storage, key, payloads):
        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )
        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate(payloads, start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})
        return upload_id, parts

    @pytest.mark.asyncio
    @pytest.mark.parametrize("prefetch", [1, 3, 64])
    async def test_staged_part_prefetch_concurrency_follows_its_own_setting(
        self, monkeypatch, prefetch
    ):
        monkeypatch.setattr(
            base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", prefetch
        )
        storage = DelayedMultipartTestStorage(
            multipart_threshold=1024, max_session_concurrency=10
        )
        key = f"test/native_small_parts_window_{prefetch}.txt"
        payloads = [f"p{index:02d};".encode() for index in range(12)]
        upload_id, parts = await self._stage_parts(storage, key, payloads)

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"".join(payloads)
        assert storage.max_parallel_part_gets == min(prefetch, len(parts))
        # Reads start in part order whatever the window size.
        assert storage.part_get_starts == list(range(1, len(parts) + 1))

    @pytest.mark.asyncio
    async def test_staged_part_prefetch_of_one_reads_parts_serially(self, monkeypatch):
        monkeypatch.setattr(base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", 1)
        storage = DelayedMultipartTestStorage(
            multipart_threshold=1024, max_session_concurrency=10
        )
        key = "test/native_small_parts_serial.txt"
        payloads = [b"aa", b"bb", b"cc", b"dd"]
        upload_id, parts = await self._stage_parts(storage, key, payloads)

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"aabbccdd"
        assert storage.max_parallel_part_gets == 1
        # One read at a time, each finishing before the next starts.
        assert storage.part_get_starts == [1, 2, 3, 4]
        assert storage.part_get_finishes == [1, 2, 3, 4]

    @pytest.mark.asyncio
    async def test_staged_part_prefetch_keeps_order_when_reads_finish_out_of_order(
        self, monkeypatch
    ):
        monkeypatch.setattr(base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", 4)
        # Part 1 is the slowest, so parts 2-4 finish before it.
        storage = DelayedMultipartTestStorage(
            multipart_threshold=1024,
            part_delays={1: 0.08, 2: 0.04, 3: 0.02, 4: 0.01},
        )
        key = "test/native_small_parts_out_of_order.txt"
        payloads = [b"one;", b"two;", b"three;", b"four;"]
        upload_id, parts = await self._stage_parts(storage, key, payloads)

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert storage.part_get_finishes == [4, 3, 2, 1]
        assert await storage.get_object(key) == b"one;two;three;four;"

    @pytest.mark.asyncio
    async def test_staged_part_prefetch_tolerates_unreadable_part_in_window(
        self, monkeypatch
    ):
        monkeypatch.setattr(base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", 4)
        storage = DelayedMultipartTestStorage(multipart_threshold=1024)
        key = "test/native_small_parts_window_tolerant.txt"
        payloads = [b"aa", b"bb", b"cc", b"dd", b"ee"]
        upload_id, parts = await self._stage_parts(storage, key, payloads)
        await storage.delete_object(storage._multipart_upload_part_key(upload_id, 3))

        failed_parts = await storage.complete_multipart_upload(
            key,
            upload_id,
            parts,
            tolerate_part_get_error=True,
        )

        assert failed_parts == [{"part_number": 3, "etag": parts[2]["etag"]}]
        assert await storage.get_object(key) == b"aabbddee"

    @pytest.mark.asyncio
    async def test_staged_part_prefetch_stops_reading_after_fatal_part_error(
        self, monkeypatch
    ):
        monkeypatch.setattr(base2_module.envs, "STORAGE_PART_PREFETCH_CONCURRENCY", 2)
        storage = DelayedMultipartTestStorage(multipart_threshold=1024)
        key = "test/native_small_parts_window_fatal.txt"
        payloads = [b"aa", b"bb", b"cc", b"dd", b"ee", b"ff"]
        upload_id, parts = await self._stage_parts(storage, key, payloads)
        await storage.delete_object(storage._multipart_upload_part_key(upload_id, 2))

        with pytest.raises(ValueError, match="Failed to retrieve part 2"):
            await storage.complete_multipart_upload(key, upload_id, parts)

        # The window never ran ahead to the parts after the failure.
        assert storage.part_get_starts == [1, 2]
        assert storage.active_part_gets == 0

    @pytest.mark.asyncio
    async def test_strict_small_parts_completion_avoids_small_final_native_part(self):
        storage = NativeMultipartTestStorage(
            multipart_threshold=8, strict_multipart_min_part_size=True
        )
        key = "test/native_small_parts_strict.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate(
            (b"abc", b"def", b"ghi", b"jklmno", b"pq"),
            start=1,
        ):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"abcdefghijklmnopq"
        assert [call["size"] for call in storage.native_upload_part_calls] == [8, 9]
        assert key not in storage.put_object_calls

    @pytest.mark.asyncio
    async def test_strict_small_parts_completion_falls_back_to_put_object(self):
        storage = NativeMultipartTestStorage(
            multipart_threshold=8, strict_multipart_min_part_size=True
        )
        key = "test/native_small_parts_strict_fallback.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate((b"ab", b"cd", b"efg"), start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        await storage.complete_multipart_upload(key, upload_id, parts)

        assert await storage.get_object(key) == b"abcdefg"
        assert storage.put_object_calls[-1] == key
        assert storage.native_create_calls == []
        assert storage.native_upload_part_calls == []
        assert storage.native_complete_calls == []
        assert storage.native_abort_calls == []

    @pytest.mark.asyncio
    async def test_complete_multipart_upload_tolerates_missing_staged_parts(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        key = "test/native_small_parts_tolerant.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        parts: list[dict[str, Union[str, int]]] = []
        for part_number, payload in enumerate((b"abc", b"def", b"ghi"), start=1):
            etag = await storage.upload_part(key, upload_id, part_number, payload)
            parts.append({"part_number": part_number, "etag": etag})

        await storage.delete_object(storage._multipart_upload_part_key(upload_id, 2))

        failed_parts = await storage.complete_multipart_upload(
            key,
            upload_id,
            parts,
            tolerate_part_get_error=True,
        )

        assert failed_parts == [{"part_number": 2, "etag": parts[1]["etag"]}]
        assert await storage.get_object(key) == b"abcghi"
        assert await storage.object_exists(storage._multipart_upload_key(upload_id))
        assert await storage.object_exists(
            storage._multipart_upload_part_key(upload_id, 1)
        )

    @pytest.mark.asyncio
    async def test_complete_multipart_upload_uses_local_part_provider(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        key = "test/native_small_parts_local_provider.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        etag = await storage.upload_part(key, upload_id, 1, b"provider-part")
        parts: list[dict[str, Union[str, int]]] = [
            {
                "part_number": 1,
                "etag": etag,
                LOCAL_PART_PROVIDER_MARKER: LOCAL_PART_PROVIDER_MARKER_VALUE,
            }
        ]
        await storage.delete_object(storage._multipart_upload_part_key(upload_id, 1))

        async def local_part_provider(
            part: dict[str, Union[str, int]],
        ) -> bytes | None:
            if int(part["part_number"]) == 1:
                return b"provider-part"
            return None

        failed_parts = await storage.complete_multipart_upload(
            key,
            upload_id,
            parts,
            local_part_provider=local_part_provider,
        )

        assert failed_parts == []
        assert await storage.get_object(key) == b"provider-part"

    @pytest.mark.asyncio
    async def test_complete_multipart_upload_ignores_provider_without_marker(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        key = "test/native_small_parts_unmarked_provider.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        etag = await storage.upload_part(key, upload_id, 1, b"stored-part")
        parts: list[dict[str, Union[str, int]]] = [{"part_number": 1, "etag": etag}]

        async def local_part_provider(
            part: dict[str, Union[str, int]],
        ) -> bytes | None:
            _ = part
            return b"provider-part"

        failed_parts = await storage.complete_multipart_upload(
            key,
            upload_id,
            parts,
            local_part_provider=local_part_provider,
        )

        assert failed_parts == []
        assert await storage.get_object(key) == b"stored-part"

    @pytest.mark.asyncio
    async def test_complete_multipart_upload_uses_provider_as_fallback_on_read_error(
        self,
    ):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        key = "test/native_small_parts_provider_fallback.txt"

        upload_id = await storage.create_multipart_upload(
            key,
            content_type="text/plain",
            metadata={"source": "batch"},
            small_parts=True,
        )

        etag = await storage.upload_part(key, upload_id, 1, b"stored-part")
        parts: list[dict[str, Union[str, int]]] = [
            {"part_number": 1, "etag": etag, "custom_id": "request-1"}
        ]
        await storage.delete_object(storage._multipart_upload_part_key(upload_id, 1))

        async def local_part_provider(
            part: dict[str, Union[str, int]],
        ) -> bytes | None:
            if int(part["part_number"]) == 1:
                return b"provider-fallback"
            return None

        failed_parts = await storage.complete_multipart_upload(
            key,
            upload_id,
            parts,
            tolerate_part_get_error=True,
            local_part_provider=local_part_provider,
        )

        assert failed_parts == []
        assert await storage.get_object(key) == b"provider-fallback"

    @pytest.mark.asyncio
    async def test_complete_multipart_upload_reads_from_source_upload_id(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)
        output_key = "test/output.jsonl"
        error_key = "test/error.jsonl"

        output_upload_id = await storage.create_multipart_upload(
            output_key,
            content_type="application/jsonl",
            metadata={"source": "output"},
            small_parts=True,
        )
        error_upload_id = await storage.create_multipart_upload(
            error_key,
            content_type="application/jsonl",
            metadata={"source": "error"},
            small_parts=True,
        )

        output_etag = await storage.upload_part(
            output_key,
            output_upload_id,
            1,
            b'{"id":"rerouted"}\n',
        )

        failed_parts = await storage.complete_multipart_upload(
            error_key,
            error_upload_id,
            [
                {
                    "part_number": 1,
                    "etag": output_etag,
                    "source_upload_id": output_upload_id,
                }
            ],
        )

        assert failed_parts == []
        assert await storage.get_object(error_key) == b'{"id":"rerouted"}\n'

    @pytest.mark.asyncio
    async def test_base_storage_complete_multipart_upload_fails_fast(self):
        storage = NativeMultipartTestStorage(multipart_threshold=8)

        with pytest.raises(
            NotImplementedError,
            match="BaseStorage.complete_multipart_upload\\(\\) must not be called",
        ):
            await BaseStorage.complete_multipart_upload(
                storage,
                "test/fail-fast.txt",
                "upload-id",
                [],
            )


class TestTOSStorageConfig:
    @pytest.mark.parametrize("threshold", [0, -1])
    def test_tos_storage_rejects_nonpositive_multipart_threshold(
        self, monkeypatch, threshold
    ):
        client_factory = Mock()
        monkeypatch.setattr(tos, "TosClientV2", client_factory)

        with pytest.raises(
            ValueError, match="multipart_threshold must be greater than 0"
        ):
            TOSStorage(
                "bucket",
                "ak",
                "sk",
                "https://tos.example.com",
                "cn-beijing",
                config=StorageConfig(multipart_threshold=threshold),
            )

        client_factory.assert_not_called()

    def test_tos_storage_enables_strict_min_part_size_by_default(self, monkeypatch):
        mock_client = object()
        monkeypatch.setattr(tos, "TosClientV2", lambda *args: mock_client)

        storage = TOSStorage(
            bucket_name="bucket",
            access_key="ak",
            secret_key="sk",
            endpoint="https://tos.example.com",
            region="cn-beijing",
        )

        assert storage.config.strict_multipart_min_part_size is True

    def test_tos_storage_preserves_explicit_strict_override(self, monkeypatch):
        mock_client = object()
        monkeypatch.setattr(tos, "TosClientV2", lambda *args: mock_client)

        storage = TOSStorage(
            bucket_name="bucket",
            access_key="ak",
            secret_key="sk",
            endpoint="https://tos.example.com",
            region="cn-beijing",
            config=StorageConfig(strict_multipart_min_part_size=False),
        )

        assert storage.config.strict_multipart_min_part_size is False


@pytest.mark.asyncio
@pytest.mark.parametrize("size_delta", [-1, 0, 1])
async def test_tos_put_object_at_multipart_threshold(monkeypatch, size_delta):
    client = Mock()
    chunks: list[bytes] = []

    def upload_part(**kwargs):
        chunks.append(kwargs["content"].read())
        return SimpleNamespace(etag="etag")

    client.create_multipart_upload.return_value = SimpleNamespace(upload_id="upload")
    client.upload_part.side_effect = upload_part
    monkeypatch.setattr(tos, "TosClientV2", lambda *args: client)
    storage = TOSStorage("bucket", "ak", "sk", "https://tos.example.com", "cn-beijing")
    threshold = storage.config.multipart_threshold
    data = b"x" * (threshold + size_delta)

    assert await storage.put_object("key", data) is True

    if size_delta < 0:
        client.put_object.assert_called_once()
        assert client.put_object.call_args.kwargs["content"].getvalue() == data
        client.create_multipart_upload.assert_not_called()
    else:
        client.put_object.assert_not_called()
        client.create_multipart_upload.assert_called_once()
        assert b"".join(chunks) == data
        assert [len(chunk) for chunk in chunks] == [threshold] + (
            [1] if size_delta > 0 else []
        )
        client.complete_multipart_upload.assert_called_once()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "failure_stage",
    ["create_multipart_upload", "upload_part", "complete_multipart_upload"],
)
async def test_tos_put_object_multipart_failure_does_not_fall_back(
    monkeypatch, failure_stage
):
    client = Mock()
    client.create_multipart_upload.return_value = SimpleNamespace(upload_id="upload")
    client.upload_part.return_value = SimpleNamespace(etag="etag")
    error = tos.exceptions.TosClientError("injected multipart failure")
    getattr(client, failure_stage).side_effect = error
    monkeypatch.setattr(tos, "TosClientV2", lambda *args: client)
    storage = TOSStorage("bucket", "ak", "sk", "https://tos.example.com", "cn-beijing")
    data = b"x" * storage.config.multipart_threshold + b"TAIL"

    with pytest.raises(ValueError, match="injected multipart failure") as raised:
        await storage.put_object("key", data)

    assert raised.value.__context__ is error
    client.put_object.assert_not_called()
    if failure_stage == "create_multipart_upload":
        client.abort_multipart_upload.assert_not_called()
    else:
        client.abort_multipart_upload.assert_called_once_with(
            bucket="bucket", key="key", upload_id="upload"
        )


@pytest.mark.asyncio
@pytest.mark.parametrize("input_kind", ["bytes", "stream", "reader"])
@pytest.mark.parametrize("multipart", [False, True], ids=["single-put", "multipart"])
@pytest.mark.parametrize("fail_upload", [False, True], ids=["success", "failure"])
async def test_tos_put_object_reader_ownership(
    monkeypatch, input_kind, multipart, fail_upload
):
    client = Mock()
    client.create_multipart_upload.return_value = SimpleNamespace(upload_id="upload")
    client.upload_part.return_value = SimpleNamespace(etag="etag")
    upload = client.upload_part if multipart else client.put_object
    if fail_upload:
        upload.side_effect = tos.exceptions.TosClientError("injected upload failure")
    monkeypatch.setattr(tos, "TosClientV2", lambda *args: client)
    storage = TOSStorage(
        "bucket",
        "ak",
        "sk",
        "https://tos.example.com",
        "cn-beijing",
        config=StorageConfig(multipart_threshold=8),
    )

    payload = b"payload!" if multipart else b"data"
    stream = BytesIO(payload) if input_kind != "bytes" else None
    data = payload
    if stream is not None:
        # A caller-owned Reader must stay open even when it owns its stream.
        data = Reader(stream, cascade_close=True) if input_kind == "reader" else stream

    readers: list[Reader] = []
    closed_readers: list[Reader] = []
    original_wrap_data = storage._wrap_data
    original_close = Reader.close

    def track_wrap_data(data):
        reader = original_wrap_data(data)
        readers.append(reader)
        return reader

    def track_close(reader):
        closed_readers.append(reader)
        original_close(reader)

    monkeypatch.setattr(storage, "_wrap_data", track_wrap_data)
    monkeypatch.setattr(Reader, "close", track_close)

    if fail_upload:
        with pytest.raises(ValueError, match="injected upload failure"):
            await storage.put_object("key", data)
    else:
        assert await storage.put_object("key", data) is True
    upload.assert_called_once()
    if multipart:
        client.put_object.assert_not_called()
    else:
        client.create_multipart_upload.assert_not_called()

    # Multipart part uploads create their own wrappers; check the input wrapper.
    reader = readers[0]
    close_count = sum(closed_reader is reader for closed_reader in closed_readers)
    if input_kind == "reader":
        assert reader is data
        assert close_count == 0
        assert not reader.closed
        reader.seek(0)
        assert reader.read_all() == payload
    else:
        assert close_count == 1
        assert reader.closed

    if stream is not None:
        assert not stream.closed
        stream.seek(0)
        assert stream.read() == payload


class TestBackendBulkDelete:
    @pytest.mark.asyncio
    async def test_s3_delete_objects_uses_native_batch_request(self):
        storage = object.__new__(S3Storage)
        storage.config = StorageConfig()
        storage.bucket_name = "bucket"
        storage.client = FakeS3Client()

        await storage.delete_objects(["a", "b"])

        assert storage.client.calls == [
            {
                "Bucket": "bucket",
                "Delete": {
                    "Objects": [{"Key": "a"}, {"Key": "b"}],
                    "Quiet": False,
                },
            }
        ]

    @pytest.mark.asyncio
    async def test_s3_delete_objects_raises_on_batch_errors(self):
        storage = object.__new__(S3Storage)
        storage.config = StorageConfig()
        storage.bucket_name = "bucket"
        storage.client = FakeS3Client(
            responses=[{"Errors": [{"Key": "b", "Code": "AccessDenied"}]}]
        )

        with pytest.raises(ValueError, match="Failed to delete S3 objects"):
            await storage.delete_objects(["a", "b"])

    @pytest.mark.asyncio
    async def test_tos_delete_objects_uses_native_batch_request(self):
        storage = object.__new__(TOSStorage)
        storage.config = StorageConfig()
        storage.bucket_name = "bucket"
        storage.client = FakeTOSClient()

        await storage.delete_objects(["a", "b"])

        assert len(storage.client.calls) == 1
        call = storage.client.calls[0]
        assert call["bucket"] == "bucket"
        assert call["quiet"] is False
        assert [obj.key for obj in call["objects"]] == ["a", "b"]
        assert all(
            isinstance(obj, tos.models2.ObjectTobeDeleted) for obj in call["objects"]
        )

    @pytest.mark.asyncio
    async def test_tos_delete_objects_raises_on_batch_errors(self):
        storage = object.__new__(TOSStorage)
        storage.config = StorageConfig()
        storage.bucket_name = "bucket"
        storage.client = FakeTOSClient(
            responses=[
                SimpleNamespace(
                    error=[
                        tos.models2.DeleteError(
                            key="b",
                            version_id=None,
                            code="AccessDenied",
                            message="denied",
                        )
                    ]
                )
            ]
        )

        with pytest.raises(ValueError, match="Failed to delete TOS objects"):
            await storage.delete_objects(["a", "b"])


class CountingExistsStorage(NativeMultipartTestStorage):
    """Records every existence check, which is what upload_part used to repeat."""

    def __init__(self, **kwargs) -> None:
        super().__init__(**kwargs)
        self.object_exists_calls: list[str] = []

    async def object_exists(self, key: str) -> bool:
        self.object_exists_calls.append(key)
        return await super().object_exists(key)


def _marker_checks(storage: CountingExistsStorage, upload_id: str) -> list[str]:
    return [
        key
        for key in storage.object_exists_calls
        if key == storage._multipart_upload_key(upload_id)
    ]


@pytest.mark.asyncio
async def test_upload_part_asks_once_which_mode_an_upload_is_in():
    """One part per batch request, so this check used to be a HEAD per request."""
    storage = CountingExistsStorage(multipart_threshold=1024)
    upload_id = await storage.create_multipart_upload("out.jsonl", small_parts=True)

    for part_number in range(1, 9):
        await storage.upload_part("out.jsonl", upload_id, part_number, b"line\n")

    assert len(_marker_checks(storage, upload_id)) == 1
    # Every part still landed as its own object, which is the emulated path.
    assert storage.native_upload_part_calls == []
    for part_number in range(1, 9):
        assert (
            storage._multipart_upload_part_key(upload_id, part_number)
            in storage.objects
        )


@pytest.mark.asyncio
async def test_upload_part_remembers_a_native_upload_too():
    storage = CountingExistsStorage(multipart_threshold=1024)
    upload_id = await storage.create_multipart_upload("out.jsonl")

    for part_number in range(1, 5):
        await storage.upload_part("out.jsonl", upload_id, part_number, b"line\n")

    assert len(_marker_checks(storage, upload_id)) == 1
    # Remembering the answer must not move the upload off the native path.
    assert len(storage.native_upload_part_calls) == 4


@pytest.mark.asyncio
async def test_two_uploads_do_not_share_a_remembered_mode():
    storage = CountingExistsStorage(multipart_threshold=1024)
    emulated = await storage.create_multipart_upload("a.jsonl", small_parts=True)
    native = await storage.create_multipart_upload("b.jsonl")

    await storage.upload_part("a.jsonl", emulated, 1, b"a\n")
    await storage.upload_part("b.jsonl", native, 1, b"b\n")
    await storage.upload_part("a.jsonl", emulated, 2, b"a\n")
    await storage.upload_part("b.jsonl", native, 2, b"b\n")

    assert len(_marker_checks(storage, emulated)) == 1
    assert len(_marker_checks(storage, native)) == 1
    assert storage._multipart_upload_part_key(emulated, 2) in storage.objects
    assert len(storage.native_upload_part_calls) == 2


@pytest.mark.asyncio
async def test_aborting_an_upload_forgets_its_mode():
    storage = CountingExistsStorage(multipart_threshold=1024)
    upload_id = await storage.create_multipart_upload("out.jsonl", small_parts=True)
    await storage.upload_part("out.jsonl", upload_id, 1, b"line\n")

    await storage.abort_multipart_upload("out.jsonl", upload_id)

    assert upload_id not in storage._multipart_modes


@pytest.mark.asyncio
async def test_remembered_modes_stay_bounded():
    storage = CountingExistsStorage(multipart_threshold=1024)
    limit = base_module._MULTIPART_MODE_MEMORY

    for index in range(limit + 10):
        await storage._is_emulated_multipart_upload(f"upload-{index}")

    assert len(storage._multipart_modes) == limit
    # The oldest went first.
    assert "upload-0" not in storage._multipart_modes
    assert f"upload-{limit + 9}" in storage._multipart_modes
