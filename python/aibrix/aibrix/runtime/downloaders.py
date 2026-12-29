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

"""Artifact downloaders for different storage backends."""

import asyncio
import functools
import os
from abc import ABC, abstractmethod
from pathlib import Path
from typing import Awaitable, Dict, Optional, TypeVar
from urllib.parse import urljoin, urlparse

from aibrix.logger import init_logger
from aibrix.ssrf_guard import (
    BlockedURLError,
    assert_public_connection_string,
    assert_public_endpoint,
    assert_public_url,
)

logger = init_logger(__name__)

# Follow at most this many HTTP redirects, SSRF-validating each hop, before
# giving up — bounds redirect loops while still supporting hosts (GitHub
# releases, HuggingFace LFS) that legitimately 3xx to a CDN or bucket.
_MAX_DOWNLOAD_REDIRECTS = 5


def _http_origin(url):
    parsed = urlparse(url)
    return (parsed.scheme, parsed.hostname, parsed.port)


PART_SUFFIX = ".part"

_T = TypeVar("_T")


async def await_thread_completion(operation: Awaitable[_T]) -> _T:
    """Propagate cancellation only after a non-cancellable thread stops writing.

    Shield the worker future, not the caller. Repeated caller cancellations
    cannot abandon it, and a late worker error cannot replace CancelledError.
    """
    future = asyncio.ensure_future(operation)
    try:
        return await asyncio.shield(future)
    except asyncio.CancelledError:
        while not future.done():
            try:
                await asyncio.shield(future)
            except asyncio.CancelledError:
                continue
            except Exception:
                break
        if not future.cancelled():
            future.exception()  # Retrieve a late failure before propagating cancellation.
        raise


class ArtifactDownloader(ABC):
    """Base class for artifact downloaders."""

    @abstractmethod
    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download artifact from source to local path.

        Args:
            source_url: Source URL (s3://, gs://, etc.)
            local_path: Local directory path
            credentials: Optional credentials dict

        Returns:
            Local path where artifact was downloaded

        Raises:
            Exception: If download fails
        """
        pass

    def _ensure_directory(self, path: str) -> None:
        """Ensure directory exists and is writable."""
        Path(path).mkdir(parents=True, exist_ok=True)


class S3ArtifactDownloader(ArtifactDownloader):
    """Download artifacts from AWS S3."""

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from S3 (Async wrapper).
        """
        loop = asyncio.get_running_loop()
        return await await_thread_completion(
            loop.run_in_executor(
                None,
                functools.partial(
                    self._download_sync, source_url, local_path, credentials
                ),
            )
        )

    def _download_sync(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from S3.

        Credentials dict should contain:
        - aws_access_key_id
        - aws_secret_access_key
        - aws_region (optional)
        """
        try:
            import boto3
            from botocore.exceptions import ClientError, NoCredentialsError
        except ImportError:
            raise ImportError(
                "boto3 is required for S3 downloads. Install with: pip install boto3"
            )

        parsed = urlparse(source_url)
        bucket_name = parsed.netloc
        object_key = parsed.path.lstrip("/")

        if not bucket_name or not object_key:
            raise ValueError(f"Invalid S3 URL: {source_url}")

        logger.info(
            f"Downloading from S3: bucket={bucket_name}, key={object_key}, "
            f"destination={local_path}"
        )

        # Create S3 client with credentials
        session_kwargs = {}
        if credentials:
            if "aws_access_key_id" in credentials:
                session_kwargs["aws_access_key_id"] = credentials["aws_access_key_id"]
            if "aws_secret_access_key" in credentials:
                session_kwargs["aws_secret_access_key"] = credentials[
                    "aws_secret_access_key"
                ]
            if "aws_region" in credentials:
                session_kwargs["region_name"] = credentials["aws_region"]

        try:
            s3_client = boto3.client("s3", **session_kwargs)

            # Ensure local directory exists
            self._ensure_directory(local_path)

            # Check if it's a directory (ends with /) or single file
            if object_key.endswith("/"):
                # Download directory
                self._download_s3_directory(
                    s3_client, bucket_name, object_key, local_path
                )
            else:
                # Download single file
                destination_file = os.path.join(
                    local_path, os.path.basename(object_key)
                )
                tmp_file = destination_file + PART_SUFFIX
                s3_client.download_file(bucket_name, object_key, tmp_file)
                os.replace(tmp_file, destination_file)
                logger.info(f"Downloaded S3 file to {destination_file}")

            return local_path

        except NoCredentialsError:
            raise ValueError(
                "AWS credentials not found. Please provide credentials in secret."
            )
        except ClientError as e:
            error_code = e.response["Error"]["Code"]
            if error_code == "404":
                raise FileNotFoundError(f"S3 object not found: {source_url}")
            elif error_code == "403":
                raise PermissionError(f"Access denied to S3 object: {source_url}")
            else:
                raise RuntimeError(f"S3 download error: {e}")

    def _download_s3_directory(
        self, s3_client, bucket_name: str, prefix: str, local_path: str
    ) -> None:
        """Download all objects under a prefix (directory)."""
        paginator = s3_client.get_paginator("list_objects_v2")
        downloaded = 0
        for page in paginator.paginate(Bucket=bucket_name, Prefix=prefix):
            if "Contents" not in page:
                continue

            for obj in page["Contents"]:
                key = obj["Key"]
                # Skip the prefix itself if it's a directory marker
                if key == prefix:
                    continue

                # Calculate relative path
                relative_path = key[len(prefix) :]
                local_file_path = os.path.join(local_path, relative_path)

                if key.endswith("/"):
                    self._ensure_directory(local_file_path)
                    continue

                # Ensure directory exists
                self._ensure_directory(os.path.dirname(local_file_path))

                # Download file atomically
                tmp_file = local_file_path + PART_SUFFIX
                s3_client.download_file(bucket_name, key, tmp_file)
                os.replace(tmp_file, local_file_path)
                downloaded += 1
                logger.debug(f"Downloaded {key} to {local_file_path}")

        if downloaded == 0:
            raise FileNotFoundError(
                f"No objects found under S3 prefix: s3://{bucket_name}/{prefix}"
            )

        logger.info(f"Downloaded S3 directory {prefix} to {local_path}")


class GCSArtifactDownloader(ArtifactDownloader):
    """Download artifacts from Google Cloud Storage."""

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from GCS (Async wrapper).
        """
        loop = asyncio.get_running_loop()
        return await await_thread_completion(
            loop.run_in_executor(
                None,
                functools.partial(
                    self._download_sync, source_url, local_path, credentials
                ),
            )
        )

    def _download_sync(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from GCS.

        Credentials dict should contain:
        - gcp_service_account_json: Service account JSON string
        """
        try:
            from google.cloud import storage
            from google.oauth2 import service_account
        except ImportError:
            raise ImportError(
                "google-cloud-storage is required for GCS downloads. "
                "Install with: pip install google-cloud-storage"
            )

        parsed = urlparse(source_url)
        bucket_name = parsed.netloc
        blob_name = parsed.path.lstrip("/")

        if not bucket_name or not blob_name:
            raise ValueError(f"Invalid GCS URL: {source_url}")

        logger.info(
            f"Downloading from GCS: bucket={bucket_name}, blob={blob_name}, "
            f"destination={local_path}"
        )

        # Create GCS client with credentials
        if credentials and "gcp_service_account_json" in credentials:
            import json

            service_account_info = json.loads(credentials["gcp_service_account_json"])
            credentials_obj = service_account.Credentials.from_service_account_info(
                service_account_info
            )
            client = storage.Client(credentials=credentials_obj)
        else:
            # Use default credentials
            client = storage.Client()

        try:
            bucket = client.bucket(bucket_name)

            # Ensure local directory exists
            self._ensure_directory(local_path)

            # Check if it's a directory (prefix) or single file
            if blob_name.endswith("/"):
                # Download directory
                blobs = list(bucket.list_blobs(prefix=blob_name))
                downloaded = 0
                for blob in blobs:
                    if blob.name == blob_name:  # Skip directory marker
                        continue

                    relative_path = blob.name[len(blob_name) :]
                    local_file_path = os.path.join(local_path, relative_path)

                    if blob.name.endswith("/"):
                        self._ensure_directory(local_file_path)
                        continue

                    # Ensure directory exists
                    self._ensure_directory(os.path.dirname(local_file_path))

                    # Download file atomically
                    tmp_file = local_file_path + PART_SUFFIX
                    blob.download_to_filename(tmp_file)
                    os.replace(tmp_file, local_file_path)
                    downloaded += 1
                    logger.debug(f"Downloaded {blob.name} to {local_file_path}")

                if downloaded == 0:
                    raise FileNotFoundError(
                        f"No objects found under GCS prefix: "
                        f"gs://{bucket_name}/{blob_name}"
                    )

                logger.info(f"Downloaded GCS directory {blob_name} to {local_path}")
            else:
                # Download single file
                blob = bucket.blob(blob_name)
                destination_file = os.path.join(local_path, os.path.basename(blob_name))
                tmp_file = destination_file + PART_SUFFIX
                blob.download_to_filename(tmp_file)
                os.replace(tmp_file, destination_file)
                logger.info(f"Downloaded GCS file to {destination_file}")

            return local_path

        except (FileNotFoundError, PermissionError):
            # Preserve precise exception types raised by our own validation
            # (e.g. zero-object prefix) rather than re-wrapping them.
            raise
        except Exception as e:
            if "404" in str(e):
                raise FileNotFoundError(f"GCS object not found: {source_url}")
            elif "403" in str(e):
                raise PermissionError(f"Access denied to GCS object: {source_url}")
            else:
                raise RuntimeError(f"GCS download error: {e}")


class TOSArtifactDownloader(ArtifactDownloader):
    """Download artifacts from Volcengine TOS."""

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from TOS.

        Credentials dict should contain:
        - ak: Access key
        - sk: Secret key
        - session_key: Session key (optional)
        - endpoint: TOS endpoint (optional)
        - region: TOS region (optional)
        - enable_crc: Whether to enable CRC check (optional)
        """
        try:
            import tos
            from tos.exceptions import TosClientError, TosServerError
        except ImportError:
            raise ImportError(
                "tos is required for TOS downloads. Install with: pip install tos"
            )

        parsed = urlparse(source_url)
        bucket_name = parsed.netloc
        object_key = parsed.path.lstrip("/")

        if not bucket_name or not object_key:
            raise ValueError(f"Invalid TOS URL: {source_url}")

        if not credentials:
            raise ValueError("TOS credentials are required in credentials dict.")

        ak = credentials.get("TOS_ACCESS_KEY")
        sk = credentials.get("TOS_SECRET_KEY")
        session_key = credentials.get("TOS_SESSION_KEY", None)
        if not ak or not sk:
            raise ValueError(
                "TOS access key/secret key must be provided in credentials dict., the name should be TOS_ACCESS_KEY, TOS_SECRET_KEY"
            )

        caller_endpoint = credentials.get("endpoint") or credentials.get("tos_endpoint")
        if caller_endpoint:
            # SSRF guard: validate only the caller-supplied endpoint, never the
            # operator's TOS_ENDPOINT default.
            # for more endpoint, please refer to https://www.volcengine.com/docs/6349/107356?lang=en
            assert_public_endpoint(caller_endpoint)
        endpoint = caller_endpoint or os.getenv(
            "TOS_ENDPOINT", "tos-cn-beijing.volces.com"
        )
        region = (
            credentials.get("region")
            or credentials.get("tos_region")
            # for more region, please refer to https://www.volcengine.com/docs/6349/107356?lang=en
            or os.getenv("TOS_REGION", "cn-beijing")
        )
        enable_crc_value = credentials.get("enable_crc") or credentials.get(
            "tos_enable_crc"
        )
        enable_crc = (
            str(enable_crc_value).strip().lower()
            in {"1", "true", "t", "yes", "y", "on"}
            if enable_crc_value is not None
            else False
        )

        client = tos.TosClientV2(
            ak=ak,
            sk=sk,
            security_token=session_key,
            endpoint=endpoint,
            region=region,
            enable_crc=enable_crc,
        )

        self._ensure_directory(local_path)

        try:
            if object_key.endswith("/"):
                await await_thread_completion(
                    asyncio.to_thread(
                        self._download_tos_directory,
                        client,
                        bucket_name,
                        object_key,
                        local_path,
                    )
                )
            else:
                destination_file = os.path.join(
                    local_path, os.path.basename(object_key)
                )
                tmp_file = destination_file + PART_SUFFIX
                await await_thread_completion(
                    asyncio.to_thread(
                        client.download_file,
                        bucket=bucket_name,
                        key=object_key,
                        file_path=tmp_file,
                    )
                )
                os.replace(tmp_file, destination_file)
                logger.info(f"Downloaded TOS file to {destination_file}")

            return local_path

        except (FileNotFoundError, PermissionError):
            # Preserve precise exception types raised by our own validation
            # (e.g. zero-object prefix) rather than re-wrapping them.
            raise
        except (TosClientError, TosServerError) as e:
            logger.error(f"TOS download error: {e}")
            status_code = getattr(e, "status_code", None)
            if status_code == 404 or "404" in str(e):
                raise FileNotFoundError(f"TOS object not found: {source_url}")
            if status_code == 403 or "403" in str(e):
                raise PermissionError(f"Access denied to TOS object: {source_url}")
            raise RuntimeError(f"TOS download error: {e}")

    def _download_tos_directory(
        self, client, bucket_name: str, prefix: str, local_path: str
    ) -> None:
        # NOTE: list_objects_type2 may paginate results (e.g., resp.is_truncated / continuation token).
        # We currently only fetch the first page. This is OK for small model artifacts, but may miss objects
        # if the prefix contains many keys.
        resp = client.list_objects_type2(bucket_name, prefix=prefix)
        downloaded = 0
        for obj in getattr(resp, "contents", []) or []:
            key = getattr(obj, "key", None)
            if not key or key == prefix:
                continue
            relative_path = key[len(prefix) :]
            if not relative_path:
                continue

            if key.endswith("/") or relative_path.endswith("/"):
                dir_path = os.path.join(local_path, relative_path.rstrip("/"))
                if dir_path:
                    os.makedirs(dir_path, exist_ok=True)
                continue

            local_file_path = os.path.join(local_path, relative_path)
            os.makedirs(os.path.dirname(local_file_path), exist_ok=True)

            tmp_file = local_file_path + PART_SUFFIX
            client.download_file(bucket=bucket_name, key=key, file_path=tmp_file)
            os.replace(tmp_file, local_file_path)
            downloaded += 1

        if downloaded == 0:
            raise FileNotFoundError(
                f"No objects found under TOS prefix: tos://{bucket_name}/{prefix}"
            )

        logger.info(f"Downloaded TOS directory {prefix} to {local_path}")


class HuggingFaceArtifactDownloader(ArtifactDownloader):
    """Download artifacts from HuggingFace Hub."""

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from HuggingFace Hub (Async wrapper).
        """
        loop = asyncio.get_running_loop()
        return await await_thread_completion(
            loop.run_in_executor(
                None,
                functools.partial(
                    self._download_sync, source_url, local_path, credentials
                ),
            )
        )

    def _download_sync(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from HuggingFace Hub.

        source_url format: huggingface://repo_id (e.g., huggingface://meta-llama/Llama-2-7b or huggingface://my-org/my-model)

        Credentials dict should contain:
        - huggingface_token: HF token for private models
        """
        try:
            from huggingface_hub import snapshot_download
        except ImportError:
            raise ImportError(
                "huggingface_hub is required for HuggingFace downloads. "
                "Install with: pip install huggingface_hub"
            )

        # Parse huggingface:// URL - the entire path is the repo_id
        parsed = urlparse(source_url)
        repo_id = (parsed.netloc + parsed.path).strip("/")

        if not repo_id:
            raise ValueError(f"Invalid HuggingFace URL: {source_url}")

        logger.info(
            f"Downloading from HuggingFace: repo_id={repo_id}, destination={local_path}"
        )

        # Get token from credentials
        token = credentials.get("huggingface_token") if credentials else None

        try:
            # Ensure local directory exists
            self._ensure_directory(local_path)

            # Download model/adapter. Use local_dir so the files land directly
            # in local_path, like the other downloaders. With cache_dir they
            # would sit under models--<org>--<name>/snapshots/<revision>/, a
            # path the artifact service does not return once the completion
            # marker exists.
            download_path = snapshot_download(
                repo_id=repo_id,
                local_dir=local_path,
                token=token,
            )

            logger.info(f"Downloaded HuggingFace model to {download_path}")
            return download_path

        except Exception as e:
            if "401" in str(e) or "403" in str(e):
                raise PermissionError(
                    f"Access denied to HuggingFace model: {repo_id}. "
                    f"Check token permissions."
                )
            elif "404" in str(e):
                raise FileNotFoundError(f"HuggingFace model not found: {repo_id}")
            else:
                raise RuntimeError(f"HuggingFace download error: {e}")


class HTTPArtifactDownloader(ArtifactDownloader):
    """Download artifacts from HTTP/HTTPS URLs."""

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """
        Download from HTTP/HTTPS.

        Credentials dict can contain:
        - headers: Dict of HTTP headers for authentication
        """
        import httpx

        logger.info(
            f"Downloading from HTTP: url={source_url}, destination={local_path}"
        )
        # SSRF guard: reject a caller-supplied URL that resolves to a non-public range.
        assert_public_url(source_url)

        # Prepare headers
        headers = {}
        if credentials and "headers" in credentials:
            headers = credentials["headers"]

        # Ensure local directory exists
        self._ensure_directory(local_path)

        # Determine filename from URL
        parsed = urlparse(source_url)
        filename = os.path.basename(parsed.path) or "downloaded_file"
        destination_file = os.path.join(local_path, filename)
        tmp_file = destination_file + PART_SUFFIX
        etag_file = tmp_file + ".etag"

        try:
            # Check for an existing partial download to resume.
            # Use try/except rather than exists()+getsize() to avoid TOCTOU races.
            try:
                existing_size = os.path.getsize(tmp_file)
            except FileNotFoundError:
                existing_size = 0

            request_headers = dict(headers)
            if existing_size > 0:
                request_headers["Range"] = f"bytes={existing_size}-"
                # If-Range ensures the server returns 200 (restart) if the
                # remote file has changed since the partial download began,
                # preventing corruption from appending mismatched data.
                try:
                    with open(etag_file, encoding="utf-8") as f:
                        stored_etag = f.read().strip()
                    if stored_etag:
                        request_headers["If-Range"] = stored_etag
                except FileNotFoundError:
                    pass

            # Allow brief stalls between chunks without delaying connection failures.
            timeout = httpx.Timeout(5.0, read=15.0)
            current_url = source_url
            async with httpx.AsyncClient(
                follow_redirects=False, timeout=timeout
            ) as client:
                for _hop in range(_MAX_DOWNLOAD_REDIRECTS + 1):
                    async with client.stream(
                        "GET", current_url, headers=request_headers
                    ) as response:
                        if 300 <= response.status_code < 400:
                            # Follow redirects manually so every hop is
                            # SSRF-validated before it is requested — an allowed
                            # host must not be able to bounce to a blocked one.
                            location = response.headers.get("Location")
                            if not location:
                                raise BlockedURLError(
                                    f"redirect with no Location: {current_url}"
                                )
                            next_url = urljoin(current_url, location)
                            assert_public_url(next_url)
                            if _http_origin(next_url) != _http_origin(current_url):
                                # Never forward credentials to a different origin.
                                for _h in list(request_headers):
                                    if _h.lower() in ("authorization", "cookie"):
                                        request_headers.pop(_h)
                            current_url = next_url
                            continue

                        if existing_size > 0 and response.status_code == 206:
                            # Server confirmed range is valid; append to partial file
                            open_mode = "ab"
                        else:
                            # Full download: either fresh start, server ignored Range,
                            # or If-Range mismatch (file changed on server)
                            response.raise_for_status()
                            open_mode = "wb"
                            # Store ETag so a future interrupted download can use If-Range
                            etag = response.headers.get("etag")
                            if etag:
                                with open(etag_file, "w", encoding="utf-8") as f:
                                    f.write(etag)
                            else:
                                try:
                                    os.remove(etag_file)
                                except FileNotFoundError:
                                    pass

                        with open(tmp_file, open_mode) as f:
                            async for chunk in response.aiter_bytes(chunk_size=8192):
                                f.write(chunk)
                        break
                else:
                    raise BlockedURLError(
                        f"too many redirects for artifact URL: {source_url}"
                    )

            os.replace(tmp_file, destination_file)
            try:
                os.remove(etag_file)
            except FileNotFoundError:
                pass
            logger.info(f"Downloaded HTTP file to {destination_file}")
            return local_path

        except httpx.HTTPStatusError as e:
            if e.response.status_code == 404:
                raise FileNotFoundError(f"HTTP resource not found: {source_url}")
            elif e.response.status_code == 403:
                raise PermissionError(f"Access denied to HTTP resource: {source_url}")
            else:
                raise RuntimeError(f"HTTP download error: {e}")
        except BlockedURLError:
            raise
        except Exception as e:
            raise RuntimeError(f"HTTP download error: {e}")


class AzureBlobArtifactDownloader(ArtifactDownloader):
    """Download artifacts from Azure Blob Storage (``az://``)."""

    @staticmethod
    def _create_client(
        blob_service_client_cls,
        default_credential_cls,
        creds: Dict,
    ):
        """Build a BlobServiceClient, preferring explicit request credentials over pod env."""
        explicit_conn_str = creds.get("azure_storage_connection_string")
        if explicit_conn_str:
            # SSRF guard: a caller connection string can carry an explicit
            # *Endpoint (e.g. BlobEndpoint) pointing at an internal host.
            assert_public_connection_string(explicit_conn_str)
            return blob_service_client_cls.from_connection_string(explicit_conn_str)

        explicit_account_auth = any(
            creds.get(k)
            for k in (
                "azure_storage_account_name",
                "azure_storage_account_url",
                "azure_storage_sas_token",
                "azure_storage_account_key",
            )
        )
        if not explicit_account_auth:
            env_conn_str = os.getenv("AZURE_STORAGE_CONNECTION_STRING")
            if env_conn_str:
                return blob_service_client_cls.from_connection_string(env_conn_str)

        account_url = (
            creds.get("azure_storage_account_url") if explicit_account_auth else None
        )
        if not account_url:
            account_name = (
                creds.get("azure_storage_account_name")
                or os.getenv("AZURE_STORAGE_ACCOUNT_NAME")
                if explicit_account_auth
                else os.getenv("AZURE_STORAGE_ACCOUNT_NAME")
            )
            if not account_name:
                raise ValueError(
                    "AZURE_STORAGE_ACCOUNT_NAME or AZURE_STORAGE_CONNECTION_STRING "
                    "must be set for Azure Blob downloads"
                )
            suffix = (
                creds.get("azure_storage_endpoint_suffix")
                if explicit_account_auth
                else None
            ) or os.getenv("AZURE_STORAGE_ENDPOINT_SUFFIX", "blob.core.windows.net")
            account_url = f"https://{account_name}.{suffix}"

        sas = (
            creds.get("azure_storage_sas_token")
            if explicit_account_auth
            else os.getenv("AZURE_STORAGE_SAS_TOKEN")
        )
        account_key = (
            creds.get("azure_storage_account_key")
            if explicit_account_auth
            else os.getenv("AZURE_STORAGE_ACCOUNT_KEY")
        )
        credential = (
            (sas.lstrip("?") if sas else None)
            or account_key
            or default_credential_cls()
        )
        caller_account_url = (
            creds.get("azure_storage_account_url") if explicit_account_auth else None
        )
        caller_suffix = (
            creds.get("azure_storage_endpoint_suffix")
            if explicit_account_auth
            else None
        )
        if caller_account_url or caller_suffix:
            # SSRF guard: the host is caller-controlled here (an explicit account URL,
            # or a caller-supplied endpoint suffix). A URL derived only from a caller
            # account name keeps the trusted default suffix (*.blob.core.windows.net)
            # and cannot point at an internal host, so it needs no resolution.
            assert_public_endpoint(account_url)
        return blob_service_client_cls(account_url=account_url, credential=credential)

    async def download(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        """Download from Azure Blob Storage (async wrapper)."""
        loop = asyncio.get_running_loop()
        return await await_thread_completion(
            loop.run_in_executor(
                None,
                functools.partial(
                    self._download_sync, source_url, local_path, credentials
                ),
            )
        )

    def _download_sync(
        self, source_url: str, local_path: str, credentials: Optional[Dict] = None
    ) -> str:
        try:
            from azure.core.exceptions import (
                HttpResponseError,
                ResourceNotFoundError,
            )
            from azure.identity import DefaultAzureCredential
            from azure.storage.blob import BlobServiceClient
        except ImportError:
            raise ImportError(
                "azure-storage-blob and azure-identity are required for Azure Blob "
                "downloads. Install with: pip install azure-storage-blob azure-identity"
            )

        def _is_not_found(exc: Exception) -> bool:
            return isinstance(exc, ResourceNotFoundError) or (
                isinstance(exc, HttpResponseError) and exc.status_code == 404
            )

        def _is_access_denied(exc: Exception) -> bool:
            return isinstance(exc, HttpResponseError) and exc.status_code in (401, 403)

        parsed = urlparse(source_url)
        container_name = parsed.netloc
        blob_name = parsed.path.lstrip("/")
        if not container_name or not blob_name:
            raise ValueError(f"Invalid Azure Blob URL: {source_url}")

        logger.info(
            f"Downloading from Azure Blob: container={container_name}, "
            f"blob={blob_name}, destination={local_path}"
        )

        creds = credentials or {}
        client = self._create_client(BlobServiceClient, DefaultAzureCredential, creds)

        def _download_prefix(prefix: str) -> None:
            downloaded = 0
            for blob in container_client.list_blobs(name_starts_with=prefix):
                if blob.name == prefix or blob.name.endswith("/"):
                    continue
                relative_path = blob.name[len(prefix) :]
                local_file_path = os.path.realpath(
                    os.path.join(base_real, relative_path)
                )
                if (
                    local_file_path == base_real
                    or os.path.commonpath([base_real, local_file_path]) != base_real
                ):
                    raise ValueError(
                        f"Refusing to write blob outside target directory: {blob.name!r}"
                    )
                self._ensure_directory(os.path.dirname(local_file_path))
                tmp_file = local_file_path + PART_SUFFIX
                with open(tmp_file, "wb") as fh:
                    container_client.get_blob_client(
                        blob.name
                    ).download_blob().readinto(fh)
                os.replace(tmp_file, local_file_path)
                downloaded += 1

            if downloaded == 0:
                raise FileNotFoundError(
                    f"No objects found under Azure Blob prefix: "
                    f"az://{container_name}/{prefix}"
                )

        try:
            container_client = client.get_container_client(container_name)
            self._ensure_directory(local_path)
            base_real = os.path.realpath(local_path)

            if blob_name.endswith("/"):
                _download_prefix(blob_name)
            else:
                basename = os.path.basename(blob_name)
                if not basename or basename in (".", ".."):
                    raise ValueError(
                        f"Refusing to write blob outside target directory: {blob_name!r}"
                    )
                destination_file = os.path.realpath(os.path.join(base_real, basename))
                if (
                    destination_file == base_real
                    or os.path.commonpath([base_real, destination_file]) != base_real
                ):
                    raise ValueError(
                        f"Refusing to write blob outside target directory: {blob_name!r}"
                    )
                tmp_file = destination_file + PART_SUFFIX
                try:
                    with open(tmp_file, "wb") as fh:
                        container_client.get_blob_client(
                            blob_name
                        ).download_blob().readinto(fh)
                    os.replace(tmp_file, destination_file)
                except Exception as exc:
                    try:
                        os.remove(tmp_file)
                    except FileNotFoundError:
                        pass
                    if _is_not_found(exc):
                        # Fall back to prefix download so directory URLs without a
                        # trailing slash (e.g. az://container/path/to/adapter) work.
                        _download_prefix(blob_name + "/")
                    else:
                        raise

            return local_path

        except (FileNotFoundError, PermissionError, ValueError):
            raise
        except Exception as e:
            if _is_not_found(e):
                raise FileNotFoundError(f"Azure Blob object not found: {source_url}")
            if _is_access_denied(e):
                raise PermissionError(
                    f"Access denied to Azure Blob object: {source_url}"
                )
            raise RuntimeError(f"Azure Blob download error: {e}")


def get_downloader(source_url: str) -> ArtifactDownloader:
    """
    Get appropriate downloader based on URL scheme.

    Args:
        source_url: Source URL

    Returns:
        ArtifactDownloader instance

    Raises:
        ValueError: If URL scheme is not supported
    """
    parsed = urlparse(source_url)
    scheme = parsed.scheme.lower()

    downloader_map = {
        "s3": S3ArtifactDownloader(),
        "gcs": GCSArtifactDownloader(),
        "gs": GCSArtifactDownloader(),
        "az": AzureBlobArtifactDownloader(),
        "tos": TOSArtifactDownloader(),
        "huggingface": HuggingFaceArtifactDownloader(),
        "hf": HuggingFaceArtifactDownloader(),
        "http": HTTPArtifactDownloader(),
        "https": HTTPArtifactDownloader(),
    }

    if scheme not in downloader_map:
        raise ValueError(
            f"Unsupported URL scheme: {scheme}. "
            f"Supported schemes: {', '.join(downloader_map.keys())}"
        )

    return downloader_map[scheme]
