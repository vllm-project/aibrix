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

import asyncio
from dataclasses import replace
from datetime import timezone
from io import BytesIO
from typing import BinaryIO, Optional, TextIO, Union

import tos
from tos.exceptions import TosClientError, TosServerError

from aibrix.runtime.downloaders import await_thread_completion
from aibrix.storage.base import PutObjectOptions, StorageConfig, StorageType
from aibrix.storage.base2 import BaseStorage2
from aibrix.storage.reader import Reader
from aibrix.storage.utils import ObjectMetadata

TOS_LIST_OBJECTS_DEFAULT_LIMIT = 1000


class TOSPart:
    """Simple wrapper for TOS multipart upload part data."""

    def __init__(self, part_number: int, etag: str):
        self.part_number = part_number
        self.etag = etag


class TOSStorage(BaseStorage2):
    """TOS (Volcano Object Storage) implementation with multipart upload and range get support."""

    def __init__(
        self,
        bucket_name: str,
        access_key: str,
        secret_key: str,
        endpoint: str,
        region: str,
        config: Optional[StorageConfig] = None,
    ):
        resolved_config = config or StorageConfig()
        # A nonpositive chunk size would re-enter the base class's fallback.
        if resolved_config.multipart_threshold <= 0:
            raise ValueError("multipart_threshold must be greater than 0")
        if resolved_config.strict_multipart_min_part_size is None:
            resolved_config = replace(
                resolved_config, strict_multipart_min_part_size=True
            )
        super().__init__(resolved_config)
        self.bucket_name = bucket_name

        try:
            self.client = tos.TosClientV2(access_key, secret_key, endpoint, region)
        except (TosClientError, TosServerError) as e:
            raise ValueError(f"Failed to create TOS client: {e}")

    def get_type(self) -> StorageType:
        """Get the type of storage.

        Returns:
            Type of storage, set to StorageType.TOS
        """
        return StorageType.TOS

    async def put_object(
        self,
        key: str,
        data: Union[bytes, str, BinaryIO, TextIO, Reader],
        content_type: Optional[str] = None,
        metadata: Optional[dict[str, str]] = None,
        options: Optional[PutObjectOptions] = None,
    ) -> bool:
        """Put an object to TOS."""
        # Validate options (TOS doesn't support advanced options)
        self._validate_put_options(options)

        # Unify all data types using Reader wrapper
        reader = self._wrap_data(data)

        try:
            # Check if we should use multipart upload
            try:
                size = reader.get_size()
            except (OSError, IOError, ValueError):
                # Can't determine size, give up multipart upload
                pass
            else:
                if size >= self.config.multipart_threshold:
                    # Explicit chunking avoids the base class's fallback to put_object.
                    await self.multipart_upload(
                        key,
                        reader,
                        content_type,
                        metadata,
                        bysize=self.config.multipart_threshold,
                    )
                    return True

            # For small files, read all data and upload directly as BytesIO
            # TOS client has issues with custom file-like objects for CRC calculation
            file_content = await await_thread_completion(
                asyncio.to_thread(reader.read_all)
            )
        finally:
            # Close only the wrapper we created, including on multipart failures.
            if not isinstance(data, Reader):
                reader.close()

        tos_content = BytesIO(file_content)

        put_kwargs = {
            "bucket": self.bucket_name,
            "key": key,
            "content": tos_content,
        }

        if content_type:
            put_kwargs["content_type"] = content_type

        if metadata:
            put_kwargs["meta"] = metadata  # type: ignore

        def _put_object():
            try:
                self.client.put_object(**put_kwargs)
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to put object {key}: {e}")

        await asyncio.get_event_loop().run_in_executor(None, _put_object)

        return True  # TOS storage always succeeds

    async def get_object(
        self,
        key: str,
        range_start: Optional[int] = None,
        range_end: Optional[int] = None,
    ) -> bytes:
        """Get an object from TOS with optional range support."""
        kwargs: dict[str, Union[str, int]] = {
            "bucket": self.bucket_name,
            "key": key,
        }

        if range_start is not None:
            kwargs["range_start"] = range_start
            if range_end is not None:
                kwargs["range_end"] = range_end

        def _get_object():
            try:
                response = self.client.get_object(**kwargs)
                return response.read()
            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" in str(e) or "404" in str(e):
                    raise FileNotFoundError(f"Object not found: {key}")
                raise ValueError(f"Failed to get object {key}: {e}")

        return await asyncio.get_event_loop().run_in_executor(None, _get_object)

    async def delete_object(self, key: str) -> None:
        """Delete an object from TOS."""

        def _delete_object():
            try:
                self.client.delete_object(bucket=self.bucket_name, key=key)
            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" not in str(e) and "404" not in str(e):
                    raise ValueError(f"Failed to delete object {key}: {e}")

        await asyncio.get_event_loop().run_in_executor(None, _delete_object)

    async def delete_objects(self, keys: list[str]) -> None:
        """Delete multiple objects from TOS using native batch delete."""
        if not keys:
            return
        delete_limit = max(1, min(self.config.multi_object_delete_limit, len(keys)))

        def _delete_chunk(chunk: list[str]) -> None:
            try:
                result = self.client.delete_multi_objects(
                    bucket=self.bucket_name,
                    objects=[tos.models2.ObjectTobeDeleted(key=key) for key in chunk],
                    quiet=False,
                )
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to delete TOS objects: {e}")

            errors = [
                {
                    "key": error.key,
                    "code": error.code,
                    "message": error.message,
                }
                for error in (result.error or [])
                if error.code not in {"NoSuchKey", "404", "NotFound"}
            ]
            if errors:
                raise ValueError(f"Failed to delete TOS objects: {errors}")

        for chunk_start in range(0, len(keys), delete_limit):
            chunk = keys[chunk_start : chunk_start + delete_limit]
            await asyncio.get_event_loop().run_in_executor(None, _delete_chunk, chunk)

    async def list_objects(
        self,
        prefix: str = "",
        delimiter: Optional[str] = None,
        limit: Optional[int] = None,
        continuation_token: Optional[str] = None,
        after_key: Optional[str] = None,
    ) -> tuple[list[str], Optional[str]]:
        """List one TOS page with given prefix using native continuation tokens."""

        def _list_objects():
            objects = []

            kwargs = {
                "bucket": self.bucket_name,
                "prefix": prefix,
            }

            if delimiter:
                kwargs["delimiter"] = delimiter

            # Use native TOS continuation token (marker) for pagination
            if continuation_token:
                kwargs["continuation_token"] = continuation_token
            if after_key:
                kwargs["start_after"] = after_key

            # The TOS SDK defaults max_keys to 1000. Set it explicitly so
            # limit=None means "use backend default page size", not
            # "return everything".
            kwargs["max_keys"] = (
                min(limit, TOS_LIST_OBJECTS_DEFAULT_LIMIT)
                if limit is not None
                else TOS_LIST_OBJECTS_DEFAULT_LIMIT
            )

            try:
                # Use list_objects_type2 for hierarchical listing
                response = self.client.list_objects_type2(**kwargs)

                # Add files
                for obj in response.contents:
                    objects.append(obj.key)

                # Add "directories" (common prefixes)
                for prefix_info in getattr(response, "common_prefixes", []):
                    objects.append(prefix_info.prefix)

                # Get next continuation token
                next_token = (
                    response.next_continuation_token if response.is_truncated else None
                )
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to list objects with prefix {prefix}: {e}")

            return objects, next_token

        return await asyncio.get_event_loop().run_in_executor(None, _list_objects)

    async def object_exists(self, key: str) -> bool:
        """Check if object exists in TOS."""

        def _head_object():
            try:
                self.client.head_object(bucket=self.bucket_name, key=key)
                return True
            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" in str(e) or "404" in str(e):
                    return False
                raise ValueError(f"Failed to check object existence {key}: {e}")

        return await asyncio.get_event_loop().run_in_executor(None, _head_object)

    async def get_object_size(self, key: str) -> int:
        """Get object size in bytes."""

        def _head_object():
            try:
                response = self.client.head_object(bucket=self.bucket_name, key=key)
                return response.content_length
            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" in str(e) or "404" in str(e):
                    raise FileNotFoundError(f"Object not found: {key}")
                raise ValueError(f"Failed to get object size {key}: {e}")

        return await asyncio.get_event_loop().run_in_executor(None, _head_object)

    async def head_object(self, key: str) -> ObjectMetadata:
        """Get object metadata without downloading the object content."""

        def _head_object():
            try:
                response = self.client.head_object(bucket=self.bucket_name, key=key)

                # Parse last modified time from TOS response
                last_modified = None
                if hasattr(response, "last_modified") and response.last_modified:
                    last_modified = response.last_modified
                    if hasattr(last_modified, "replace"):
                        # SDK timestamps without a timezone come from an HTTP date in GMT.
                        if last_modified.tzinfo is None:
                            last_modified = last_modified.replace(tzinfo=timezone.utc)
                        else:
                            last_modified = last_modified.astimezone(timezone.utc)

                # Extract user metadata from TOS headers (x-tos-meta-* headers)
                user_metadata = {}
                if hasattr(response, "meta") and response.meta:
                    user_metadata = response.meta

                # Extract TOS-specific fields
                storage_class = getattr(response, "storage_class", None)
                version_id = getattr(response, "version_id", None)
                encryption = getattr(response, "server_side_encryption", None)
                checksum = getattr(response, "hash_crc64_ecma", None)

                return ObjectMetadata(
                    content_length=response.content_length,
                    content_type=getattr(response, "content_type", None),
                    etag=response.etag.strip('"')
                    if response.etag
                    else "",  # Remove quotes from ETag
                    last_modified=last_modified,
                    metadata=user_metadata,
                    storage_class=storage_class,
                    version_id=version_id,
                    encryption=encryption,
                    checksum=checksum,
                    cache_control=getattr(response, "cache_control", None),
                    content_disposition=getattr(response, "content_disposition", None),
                    content_encoding=getattr(response, "content_encoding", None),
                    content_language=getattr(response, "content_language", None),
                    expires=getattr(response, "expires", None),
                )

            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" in str(e) or "404" in str(e):
                    raise FileNotFoundError(f"Object not found: {key}")
                raise ValueError(f"Failed to get object metadata {key}: {e}")

        return await asyncio.get_event_loop().run_in_executor(None, _head_object)

    def is_native_multipart_supported(self) -> bool:
        """Check if native multipart upload is supported.

        Returns:
            True for TOS Storage
        """
        return True

    async def _native_create_multipart_upload(
        self,
        key: str,
        content_type: Optional[str] = None,
        metadata: Optional[dict[str, str]] = None,
    ) -> str:
        """Create a multipart upload session."""

        def _create_multipart_upload():
            kwargs = {
                "bucket": self.bucket_name,
                "key": key,
            }

            if content_type:
                kwargs["content_type"] = content_type

            if metadata:
                kwargs["meta"] = metadata  # type: ignore

            try:
                response = self.client.create_multipart_upload(**kwargs)
                return response.upload_id
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to create multipart upload for {key}: {e}")

        return await asyncio.get_event_loop().run_in_executor(
            None, _create_multipart_upload
        )

    async def _native_upload_part(
        self,
        key: str,
        upload_id: str,
        part_number: int,
        data: Union[str, bytes, BinaryIO, TextIO, Reader],
    ) -> str:
        """Upload a part in a multipart upload."""

        # Unify all data types using Reader wrapper
        reader = self._wrap_data(data)

        def _upload_part():
            try:
                part_response = self.client.upload_part(
                    bucket=self.bucket_name,
                    key=key,
                    part_number=part_number,
                    upload_id=upload_id,
                    content=reader,
                )
                return part_response.etag
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to upload part {part_number} for {key}: {e}")

        try:
            return await asyncio.get_event_loop().run_in_executor(None, _upload_part)
        finally:
            # Close the reader if we created it
            if not isinstance(data, Reader):
                reader.close()

    async def _native_complete_multipart_upload(
        self,
        key: str,
        upload_id: str,
        parts: list[dict[str, Union[str, int]]],
    ) -> None:
        """Complete a multipart upload."""

        def _complete_multipart_upload():
            # Convert parts to TOS format with objects
            tos_parts = []
            for part in parts:
                tos_parts.append(
                    TOSPart(
                        part_number=part["part_number"],
                        etag=part["etag"],
                    )
                )

            try:
                self.client.complete_multipart_upload(
                    bucket=self.bucket_name,
                    key=key,
                    upload_id=upload_id,
                    parts=tos_parts,
                )
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to complete multipart upload for {key}: {e}")

        await asyncio.get_event_loop().run_in_executor(None, _complete_multipart_upload)

    async def _native_abort_multipart_upload(
        self,
        key: str,
        upload_id: str,
    ) -> None:
        """Abort a multipart upload."""

        def _abort_multipart_upload():
            try:
                self.client.abort_multipart_upload(
                    bucket=self.bucket_name,
                    key=key,
                    upload_id=upload_id,
                )
            except (TosClientError, TosServerError) as e:
                raise ValueError(f"Failed to abort multipart upload for {key}: {e}")

        await asyncio.get_event_loop().run_in_executor(None, _abort_multipart_upload)

    async def copy_object(self, source_key: str, dest_key: str) -> None:
        """Copy an object within TOS."""

        def _copy_object():
            try:
                self.client.copy_object(
                    bucket=self.bucket_name,
                    key=dest_key,
                    src_bucket=self.bucket_name,
                    src_key=source_key,
                )
            except (TosClientError, TosServerError) as e:
                if "NoSuchKey" in str(e) or "404" in str(e):
                    raise FileNotFoundError(f"Source object not found: {source_key}")
                raise ValueError(
                    f"Failed to copy object {source_key} to {dest_key}: {e}"
                )

        await asyncio.get_event_loop().run_in_executor(None, _copy_object)
