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

import asyncio
import base64
import uuid
from datetime import timezone
from io import BytesIO, TextIOBase
from typing import Any, BinaryIO, Optional, TextIO, Union

from aibrix.storage.base import PutObjectOptions, StorageConfig, StorageType
from aibrix.storage.base2 import BaseStorage2
from aibrix.storage.reader import Reader
from aibrix.storage.utils import ObjectMetadata

AZURE_LIST_OBJECTS_DEFAULT_LIMIT = 1000
AZURE_MAX_BATCH_DELETE_LIMIT = 256


def _is_not_found_error(exc: Exception) -> bool:
    status = getattr(exc, "status_code", None)
    error_code = getattr(exc, "error_code", None)
    return status == 404 or error_code in ("BlobNotFound", "ContainerNotFound")


def _is_conflict_error(exc: Exception) -> bool:
    status = getattr(exc, "status_code", None)
    error_code = getattr(exc, "error_code", None)
    return status == 409 or error_code == "BlobAlreadyExists"


def _is_precondition_error(exc: Exception) -> bool:
    status = getattr(exc, "status_code", None)
    return status in (404, 412)


class AzureBlobStorage(BaseStorage2):
    """Azure Blob Storage implementation with block-blob multipart and range get support."""

    def __init__(
        self,
        container_name: str,
        account_name: Optional[str] = None,
        account_url: Optional[str] = None,
        endpoint_suffix: str = "blob.core.windows.net",
        connection_string: Optional[str] = None,
        account_key: Optional[str] = None,
        sas_token: Optional[str] = None,
        credential: Optional[Any] = None,
        config: Optional[StorageConfig] = None,
    ):
        super().__init__(config)
        self.container_name = container_name
        self._multipart_meta: dict[
            str, tuple[Optional[str], Optional[dict[str, str]]]
        ] = {}

        try:
            from azure.core.pipeline.transport import RequestsTransport
            from azure.identity import DefaultAzureCredential
            from azure.storage.blob import BlobServiceClient
        except ImportError as exc:
            raise ImportError(
                "azure-storage-blob and azure-identity are required for AzureBlobStorage. "
                "Install with: pip install azure-storage-blob azure-identity"
            ) from exc

        transport = RequestsTransport(
            connection_pool_maxsize=max(self.config.max_concurrency, 10)
        )

        if connection_string:
            self.service_client = BlobServiceClient.from_connection_string(
                connection_string,
                transport=transport,
                retry_total=max(self.config.max_retries, 3),
            )
        else:
            resolved_url = account_url
            if not resolved_url:
                if not account_name:
                    raise ValueError(
                        "connection_string, account_url, or account_name is required "
                        "for AzureBlobStorage"
                    )
                resolved_url = f"https://{account_name}.{endpoint_suffix}"
            resolved_cred = (
                credential
                or (sas_token.lstrip("?") if sas_token else None)
                or account_key
                or DefaultAzureCredential()
            )
            self.service_client = BlobServiceClient(
                account_url=resolved_url,
                credential=resolved_cred,
                transport=transport,
                retry_total=max(self.config.max_retries, 3),
            )

        self.container_client = self.service_client.get_container_client(container_name)

        # Validate container accessibility via listing so RBAC roles without
        # container-metadata permissions (e.g. Storage Blob Data Contributor) succeed.
        try:
            next(iter(self.container_client.list_blobs(results_per_page=1)), None)
        except Exception as exc:
            raise ValueError(
                f"Container {container_name} not accessible: {exc}"
            ) from exc

    def get_type(self) -> StorageType:
        """Get the type of storage."""
        return StorageType.AZURE

    def is_set_if_not_exists_supported(self) -> bool:
        """Azure Blob Storage supports conditional overwrite=False."""
        return True

    def is_set_if_exists_supported(self) -> bool:
        """Azure Blob Storage supports conditional MatchConditions.IfPresent."""
        return True

    async def put_object(
        self,
        key: str,
        data: Union[bytes, str, BinaryIO, TextIO, Reader],
        content_type: Optional[str] = None,
        metadata: Optional[dict[str, str]] = None,
        options: Optional[PutObjectOptions] = None,
    ) -> bool:
        """Put an object to Azure Blob Storage."""
        self._validate_put_options(options)
        reader = self._wrap_azure_data(data)

        has_condition = bool(
            options and (options.set_if_not_exists or options.set_if_exists)
        )
        if not has_condition:
            try:
                size = reader.get_size() if isinstance(reader, Reader) else len(reader)
            except (OSError, IOError, ValueError):
                pass
            else:
                if size >= self.config.multipart_threshold:
                    try:
                        await self.multipart_upload(
                            key,
                            reader,
                            content_type,
                            metadata,
                            bysize=self.config.multipart_threshold,
                        )
                    finally:
                        if isinstance(reader, Reader) and not isinstance(data, Reader):
                            reader.close()
                    return True

        def _put_object() -> bool:
            from azure.core import MatchConditions
            from azure.storage.blob import ContentSettings

            body = reader.read_all() if isinstance(reader, Reader) else reader
            blob_client = self.container_client.get_blob_client(key)
            kwargs: dict[str, Any] = {"overwrite": True}
            if content_type:
                kwargs["content_settings"] = ContentSettings(content_type=content_type)
            if metadata:
                kwargs["metadata"] = metadata

            if options and options.set_if_not_exists:
                kwargs["overwrite"] = False
            elif options and options.set_if_exists:
                kwargs["match_condition"] = MatchConditions.IfPresent

            try:
                blob_client.upload_blob(body, **kwargs)
                return True
            except Exception as exc:
                if options and options.set_if_not_exists and _is_conflict_error(exc):
                    return False
                if options and options.set_if_exists and _is_precondition_error(exc):
                    return False
                raise

        try:
            return await asyncio.get_running_loop().run_in_executor(None, _put_object)
        finally:
            if isinstance(reader, Reader) and not isinstance(data, Reader):
                reader.close()

    async def get_object(
        self,
        key: str,
        range_start: Optional[int] = None,
        range_end: Optional[int] = None,
    ) -> bytes:
        """Get an object from Azure Blob Storage with optional inclusive range support."""

        def _get_object() -> bytes:
            blob_client = self.container_client.get_blob_client(key)
            kwargs: dict[str, Any] = {}
            if range_start is not None:
                kwargs["offset"] = range_start
                if range_end is not None:
                    kwargs["length"] = range_end - range_start + 1
            elif range_end is not None:
                kwargs["offset"] = 0
                kwargs["length"] = range_end + 1

            try:
                return blob_client.download_blob(**kwargs).readall()
            except Exception as exc:
                if _is_not_found_error(exc):
                    raise FileNotFoundError(f"Object not found: {key}") from exc
                raise

        return await asyncio.get_running_loop().run_in_executor(None, _get_object)

    async def delete_object(self, key: str) -> None:
        """Delete an object from Azure Blob Storage (idempotent on missing blobs)."""

        def _delete_object() -> None:
            blob_client = self.container_client.get_blob_client(key)
            try:
                blob_client.delete_blob()
            except Exception as exc:
                if _is_not_found_error(exc):
                    return
                raise

        await asyncio.get_running_loop().run_in_executor(None, _delete_object)

    async def delete_objects(self, keys: list[str]) -> None:
        """Delete multiple objects using Azure Blob batch delete (max 256/request)."""
        if not keys:
            return
        delete_limit = max(
            1,
            min(
                self.config.multi_object_delete_limit,
                AZURE_MAX_BATCH_DELETE_LIMIT,
                len(keys),
            ),
        )

        def _delete_chunk(chunk: list[str]) -> None:
            try:
                self.container_client.delete_blobs(*chunk)
            except Exception as exc:
                parts = getattr(exc, "parts", None)
                if parts is not None:
                    non_404 = [
                        part
                        for part in parts
                        if getattr(part, "status_code", 200) not in (200, 202, 404)
                    ]
                    if not non_404:
                        return
                raise

        loop = asyncio.get_running_loop()
        for start in range(0, len(keys), delete_limit):
            chunk = keys[start : start + delete_limit]
            await loop.run_in_executor(None, _delete_chunk, chunk)

    async def list_objects(
        self,
        prefix: str = "",
        delimiter: Optional[str] = None,
        limit: Optional[int] = None,
        continuation_token: Optional[str] = None,
        after_key: Optional[str] = None,
    ) -> tuple[list[str], Optional[str]]:
        """List one page of blobs with optional prefix, delimiter, and continuation token."""

        def _list_objects() -> tuple[list[str], Optional[str]]:
            page_size = limit if limit is not None else AZURE_LIST_OBJECTS_DEFAULT_LIMIT
            if delimiter:
                pager = self.container_client.walk_blobs(
                    name_starts_with=prefix,
                    delimiter=delimiter,
                    results_per_page=page_size,
                ).by_page(continuation_token=continuation_token)
            else:
                pager = self.container_client.list_blobs(
                    name_starts_with=prefix,
                    results_per_page=page_size,
                ).by_page(continuation_token=continuation_token)

            objects: list[str] = []
            next_token: Optional[str] = None

            for page in pager:
                for item in page:
                    name = item.name
                    if not continuation_token and after_key and name <= after_key:
                        continue
                    objects.append(name)
                next_token = getattr(pager, "continuation_token", None) or None
                if objects or not after_key or continuation_token:
                    break

            return objects, next_token

        return await asyncio.get_running_loop().run_in_executor(None, _list_objects)

    async def object_exists(self, key: str) -> bool:
        """Check if a blob exists."""

        def _exists() -> bool:
            blob_client = self.container_client.get_blob_client(key)
            try:
                blob_client.get_blob_properties()
                return True
            except Exception as exc:
                if _is_not_found_error(exc):
                    return False
                raise

        return await asyncio.get_running_loop().run_in_executor(None, _exists)

    async def get_object_size(self, key: str) -> int:
        """Get blob size in bytes."""

        def _size() -> int:
            blob_client = self.container_client.get_blob_client(key)
            try:
                props = blob_client.get_blob_properties()
                return int(props.size)
            except Exception as exc:
                if _is_not_found_error(exc):
                    raise FileNotFoundError(f"Object not found: {key}") from exc
                raise

        return await asyncio.get_running_loop().run_in_executor(None, _size)

    async def head_object(self, key: str) -> ObjectMetadata:
        """Get blob metadata without downloading content."""

        def _head() -> ObjectMetadata:
            blob_client = self.container_client.get_blob_client(key)
            try:
                props = blob_client.get_blob_properties()
            except Exception as exc:
                if _is_not_found_error(exc):
                    raise FileNotFoundError(f"Object not found: {key}") from exc
                raise

            last_modified = getattr(props, "last_modified", None)
            if last_modified and hasattr(last_modified, "replace"):
                if last_modified.tzinfo is None:
                    last_modified = last_modified.replace(tzinfo=timezone.utc)
                else:
                    last_modified = last_modified.astimezone(timezone.utc)

            content_settings = getattr(props, "content_settings", None)
            etag = (getattr(props, "etag", None) or "").strip('"')
            return ObjectMetadata(
                content_length=int(props.size),
                content_type=getattr(content_settings, "content_type", None),
                etag=etag,
                last_modified=last_modified,
                metadata=dict(getattr(props, "metadata", None) or {}),
                storage_class=getattr(props, "blob_tier", None),
                version_id=getattr(props, "version_id", None),
                encryption=(
                    "AES256" if getattr(props, "server_encrypted", False) else None
                ),
                cache_control=getattr(content_settings, "cache_control", None),
                content_disposition=getattr(
                    content_settings, "content_disposition", None
                ),
                content_encoding=getattr(content_settings, "content_encoding", None),
                content_language=getattr(content_settings, "content_language", None),
            )

        return await asyncio.get_running_loop().run_in_executor(None, _head)

    def is_native_multipart_supported(self) -> bool:
        """Azure Block Blobs natively support stage_block + commit_block_list."""
        return True

    async def _native_create_multipart_upload(
        self,
        key: str,
        content_type: Optional[str] = None,
        metadata: Optional[dict[str, str]] = None,
    ) -> str:
        upload_id = uuid.uuid4().hex
        self._multipart_meta[upload_id] = (content_type, metadata)
        return upload_id

    async def _native_upload_part(
        self,
        key: str,
        upload_id: str,
        part_number: int,
        data: Union[str, bytes, BinaryIO, TextIO, Reader],
    ) -> str:
        reader = self._wrap_azure_data(data)
        block_id = base64.b64encode(
            f"{upload_id}:{part_number:06d}".encode("ascii")
        ).decode("ascii")

        def _stage_block() -> str:
            body = reader.read_all() if isinstance(reader, Reader) else reader
            blob_client = self.container_client.get_blob_client(key)
            blob_client.stage_block(block_id=block_id, data=body)
            return block_id

        try:
            return await asyncio.get_running_loop().run_in_executor(None, _stage_block)
        finally:
            if isinstance(reader, Reader) and not isinstance(data, Reader):
                reader.close()

    async def _native_complete_multipart_upload(
        self,
        key: str,
        upload_id: str,
        parts: list[dict[str, Union[str, int]]],
    ) -> None:
        content_type, metadata = self._multipart_meta.pop(upload_id, (None, None))

        def _commit() -> None:
            from azure.storage.blob import BlobBlock, ContentSettings

            sorted_parts = sorted(parts, key=lambda p: int(p["part_number"]))
            block_list = [BlobBlock(block_id=str(p["etag"])) for p in sorted_parts]
            blob_client = self.container_client.get_blob_client(key)
            kwargs: dict[str, Any] = {}
            if content_type:
                kwargs["content_settings"] = ContentSettings(content_type=content_type)
            if metadata:
                kwargs["metadata"] = metadata
            blob_client.commit_block_list(block_list, **kwargs)

        await asyncio.get_running_loop().run_in_executor(None, _commit)

    async def _native_abort_multipart_upload(
        self,
        key: str,
        upload_id: str,
    ) -> None:
        # Uncommitted staged blocks are garbage-collected automatically by Azure.
        self._multipart_meta.pop(upload_id, None)

    async def copy_object(self, source_key: str, dest_key: str) -> None:
        """Copy a blob within the container (works with RBAC-only Entra ID auth)."""

        def _copy() -> None:
            src_client = self.container_client.get_blob_client(source_key)
            dst_client = self.container_client.get_blob_client(dest_key)
            try:
                props = src_client.get_blob_properties()
            except Exception as exc:
                if _is_not_found_error(exc):
                    raise FileNotFoundError(
                        f"Source object not found: {source_key}"
                    ) from exc
                raise

            kwargs: dict[str, Any] = {"overwrite": True}
            content_settings = getattr(props, "content_settings", None)
            if content_settings is not None:
                kwargs["content_settings"] = content_settings
            metadata = getattr(props, "metadata", None)
            if metadata:
                kwargs["metadata"] = dict(metadata)

            stream = src_client.download_blob()
            dst_client.upload_blob(stream.chunks(), **kwargs)

        await asyncio.get_running_loop().run_in_executor(None, _copy)

    def _wrap_azure_data(
        self, data: Union[bytes, str, BinaryIO, TextIO, Reader]
    ) -> Union[bytes, Reader]:
        if isinstance(data, str):
            return data.encode("utf-8")
        if isinstance(data, TextIOBase):
            reader = Reader(data)
            ret = reader.read_all()
            reader.close()
            return ret
        if isinstance(data, bytes):
            return Reader(BytesIO(data))
        if not isinstance(data, Reader):
            return Reader(data)
        return data
