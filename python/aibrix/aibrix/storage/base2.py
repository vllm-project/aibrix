import ast
import asyncio
from collections import deque
from io import BytesIO
from typing import AsyncIterator, Awaitable, Callable, Union

from aibrix import envs
from aibrix.storage.base import (
    LOCAL_PART_PROVIDER_MARKER,
    LOCAL_PART_PROVIDER_MARKER_VALUE,
    BaseStorage,
)


class BaseStorage2(BaseStorage):
    """Alternative BaseStorage with bounded-buffer small-part aggregation."""

    def _is_strict_multipart_min_part_size_enabled(self) -> bool:
        """Return whether native multipart uploads must avoid undersized tails."""
        return bool(self.config.strict_multipart_min_part_size)

    async def _iter_prefetched_staged_parts(
        self,
        upload_id: str,
        parts: list[dict[str, Union[str, int]]],
        staged_part_keys: list[str],
        *,
        tolerate_part_get_error: bool = False,
        failed_parts: list[dict[str, Union[str, int]]] | None = None,
        local_part_provider: Callable[
            [dict[str, Union[str, int]]], Awaitable[bytes | str | None]
        ]
        | None = None,
    ) -> AsyncIterator[tuple[dict[str, Union[str, int]], bytes]]:
        prefetch_concurrency = self._staged_part_prefetch_concurrency(len(parts))

        async def _load_part(
            part: dict[str, Union[str, int]], staged_part_key: str
        ) -> tuple[dict[str, Union[str, int]], bytes]:
            part_number = int(part["part_number"])
            # Only explicitly tagged internal parts may bypass remote reads via
            # the local provider. Unmarked parts still use the staged-object
            # contract first, but tolerant callers may ask the provider for a
            # local fallback body if the staged read fails.
            if (
                local_part_provider is not None
                and part.get(LOCAL_PART_PROVIDER_MARKER)
                == LOCAL_PART_PROVIDER_MARKER_VALUE
            ):
                provided_part = await local_part_provider(part)
                if isinstance(provided_part, str):
                    return part, provided_part.encode("utf-8")
                if isinstance(provided_part, bytes):
                    return part, provided_part
            try:
                return part, await self.get_object(staged_part_key)
            except Exception as exc:
                if local_part_provider is not None and tolerate_part_get_error:
                    provided_part = await local_part_provider(part)
                    if isinstance(provided_part, str):
                        return part, provided_part.encode("utf-8")
                    if isinstance(provided_part, bytes):
                        return part, provided_part
                raise ValueError(
                    f"Failed to retrieve part {part_number} for upload {upload_id}"
                ) from exc

        # Sliding window: keep ``prefetch_concurrency`` reads in flight and
        # yield in part order. A fixed-size chunk would instead stall on the
        # slowest read in every chunk before starting the next one.
        pending: deque[
            tuple[
                dict[str, Union[str, int]],
                asyncio.Task[tuple[dict[str, Union[str, int]], bytes]],
            ]
        ] = deque()
        next_index = 0
        try:
            while pending or next_index < len(parts):
                while len(pending) < prefetch_concurrency and next_index < len(parts):
                    part = parts[next_index]
                    pending.append(
                        (
                            part,
                            asyncio.create_task(
                                _load_part(part, staged_part_keys[next_index])
                            ),
                        )
                    )
                    next_index += 1
                part, task = pending.popleft()
                try:
                    loaded_part = await task
                except Exception:
                    # TODO: Add a config option to allow faulty aggregation so
                    # callers can choose whether failed staged-part reads should
                    # fail the whole upload or be tolerated best-effort.
                    if not tolerate_part_get_error:
                        raise
                    if failed_parts is not None:
                        failed_parts.append(dict(part))
                    continue
                yield loaded_part
        finally:
            for _, task in pending:
                if not task.done():
                    task.cancel()
            # Drain cancelled siblings so they do not keep running or surface
            # unhandled exceptions after the first error is re-raised.
            await asyncio.gather(*(task for _, task in pending), return_exceptions=True)
            pending.clear()

    def _staged_part_prefetch_concurrency(self, part_count: int) -> int:
        """How many staged part reads may be in flight while completing."""
        configured = max(1, int(envs.STORAGE_PART_PREFETCH_CONCURRENCY))
        return max(1, min(configured, part_count))

    async def complete_multipart_upload(
        self,
        key: str,
        upload_id: str,
        parts: list[dict[str, Union[str, int]]],
        *,
        tolerate_part_get_error: bool = False,
        local_part_provider: Callable[
            [dict[str, Union[str, int]]], Awaitable[bytes | str | None]
        ]
        | None = None,
    ) -> list[dict[str, Union[str, int]]]:
        """Complete small-parts uploads using bounded native multipart reassembly."""
        try:
            metadata_data = await self.get_object(self._multipart_upload_key(upload_id))
            upload_metadata = ast.literal_eval(metadata_data.decode("utf-8"))
        except Exception:
            if self.is_native_multipart_supported():
                await self._native_complete_multipart_upload(key, upload_id, parts)
                return []
            raise ValueError(f"Upload ID {upload_id} not found or corrupted")

        content_type = upload_metadata.get("content_type")
        metadata = upload_metadata.get("metadata", {})
        sorted_parts = sorted(parts, key=lambda p: p["part_number"])
        staged_part_keys: list[str] = []
        for part in sorted_parts:
            source_upload_id = part.get("source_upload_id")
            part_upload_id = (
                source_upload_id if isinstance(source_upload_id, str) else upload_id
            )
            staged_part_keys.append(
                self._multipart_upload_part_key(
                    part_upload_id, int(part["part_number"])
                )
            )
        failed_parts: list[dict[str, Union[str, int]]] = []

        if not sorted_parts:
            await self.put_object(key, b"", content_type, metadata)
            await self.abort_multipart_upload(key, upload_id)
            return []

        if self.is_native_multipart_supported():
            strict_min_part_size = self._is_strict_multipart_min_part_size_enabled()
            threshold = max(self.config.multipart_threshold, 1)
            native_upload_id: str | None = None
            aggregated_parts: list[dict[str, Union[str, int]]] = []
            buffer = bytearray()
            native_part_number = 1

            try:
                async for _, part_data in self._iter_prefetched_staged_parts(
                    upload_id,
                    sorted_parts,
                    staged_part_keys,
                    tolerate_part_get_error=tolerate_part_get_error,
                    failed_parts=failed_parts,
                    local_part_provider=local_part_provider,
                ):
                    buffer.extend(part_data)
                    flush_threshold = (
                        threshold * 2 if strict_min_part_size else threshold
                    )
                    while len(buffer) >= flush_threshold:
                        if native_upload_id is None:
                            native_upload_id = (
                                await self._native_create_multipart_upload(
                                    key, content_type, metadata
                                )
                            )
                        native_part_number = await self._flush_native_aggregate_part(
                            key,
                            native_upload_id,
                            buffer,
                            native_part_number,
                            aggregated_parts,
                            flush_size=threshold,
                        )

                if strict_min_part_size and len(buffer) < threshold:
                    if aggregated_parts:
                        raise ValueError(
                            "Strict multipart aggregation produced an undersized "
                            "final part"
                        )
                    await self.put_object(key, bytes(buffer), content_type, metadata)
                    if not failed_parts:
                        await self.abort_multipart_upload(key, upload_id)
                    return failed_parts

                if buffer or not aggregated_parts:
                    if native_upload_id is None:
                        native_upload_id = await self._native_create_multipart_upload(
                            key, content_type, metadata
                        )
                    await self._flush_native_aggregate_part(
                        key,
                        native_upload_id,
                        buffer,
                        native_part_number,
                        aggregated_parts,
                    )

                if native_upload_id is None:
                    raise ValueError("Native upload ID was not initialized")
                await self._native_complete_multipart_upload(
                    key, native_upload_id, aggregated_parts
                )
            except Exception:
                if native_upload_id is not None:
                    await self._native_abort_multipart_upload(key, native_upload_id)
                raise

            if not failed_parts:
                await self.abort_multipart_upload(key, upload_id)
            return failed_parts

        aggregated_data = BytesIO()
        async for _, part_data in self._iter_prefetched_staged_parts(
            upload_id,
            sorted_parts,
            staged_part_keys,
            tolerate_part_get_error=tolerate_part_get_error,
            failed_parts=failed_parts,
            local_part_provider=local_part_provider,
        ):
            aggregated_data.write(part_data)

        aggregated_data.seek(0)
        await self.put_object(key, aggregated_data, content_type, metadata)
        if not failed_parts:
            await self.abort_multipart_upload(key, upload_id)
        return failed_parts

    async def abort_multipart_upload(
        self,
        key: str,
        upload_id: str,
    ) -> None:
        """Abort multipart upload with best-effort cleanup for base2 small parts."""
        self._forget_multipart_mode(upload_id)
        prefix = self._multipart_upload_key(upload_id, "")
        no_multipart_data = True
        objects_to_delete: list[str] = []
        try:
            await self._collect_multipart_upload_objects(prefix, objects_to_delete)
        except Exception:
            try:
                await self.delete_object(self._multipart_upload_key(upload_id))
                no_multipart_data = False
            except Exception:
                pass

        if objects_to_delete:
            no_multipart_data = False
            try:
                await self.delete_objects(objects_to_delete)
            except Exception:
                for obj_key in objects_to_delete:
                    try:
                        await self.delete_object(obj_key)
                    except Exception:
                        pass

        if no_multipart_data and self.is_native_multipart_supported():
            await self._native_abort_multipart_upload(key, upload_id)

    async def _flush_native_aggregate_part(
        self,
        key: str,
        upload_id: str,
        buffer: bytearray,
        part_number: int,
        parts: list[dict[str, Union[str, int]]],
        flush_size: int | None = None,
    ) -> int:
        if not buffer:
            return part_number

        if flush_size is None:
            flush_size = len(buffer)
        chunk = bytes(buffer[:flush_size])
        etag = await self._native_upload_part(key, upload_id, part_number, chunk)
        del buffer[:flush_size]
        parts.append({"part_number": part_number, "etag": etag})
        return part_number + 1
