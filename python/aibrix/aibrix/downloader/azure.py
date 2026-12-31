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

import os
from pathlib import Path
from typing import Any, ClassVar, List, Optional, Tuple
from urllib.parse import urlparse

from aibrix import envs
from aibrix.common.errors import ArgNotCongiuredError, ModelNotFoundError
from aibrix.downloader.base import (
    DEFAULT_DOWNLOADER_EXTRA_CONFIG,
    BaseDownloader,
    DownloadExtraConfig,
)
from aibrix.downloader.entity import RemoteSource, get_local_download_paths
from aibrix.downloader.utils import (
    infer_model_name,
    meta_file,
    need_to_download,
    save_meta_data,
)
from aibrix.logger import init_logger

logger = init_logger(__name__)


def _parse_container_info_from_uri(uri: str) -> Tuple[str, str]:
    parsed = urlparse(uri)
    container_name = parsed.netloc
    blob_path = parsed.path.lstrip("/")
    return container_name, blob_path


def _create_blob_service_client(
    download_extra_config: DownloadExtraConfig,
    pool_maxsize: int,
) -> Any:
    """Build a BlobServiceClient matching runai-model-streamer-azure env conventions.

    Priority:
    1. Explicit ``download_extra_config`` settings (``endpoint`` and/or ``sk``;
       when explicit settings are supplied, ambient environment connection
       strings, SAS tokens, and account keys are not mixed in, falling back to
       ``DefaultAzureCredential`` if ``sk`` is omitted).
    2. ``AZURE_STORAGE_CONNECTION_STRING``
    3. ``AZURE_STORAGE_ACCOUNT_NAME`` with ``AZURE_STORAGE_SAS_TOKEN``,
       ``AZURE_STORAGE_ACCOUNT_KEY``, or ``DefaultAzureCredential`` (AKS
       Workload Identity / Managed Identity).
    """
    try:
        from azure.core.pipeline.transport import RequestsTransport
        from azure.identity import DefaultAzureCredential
        from azure.storage.blob import BlobServiceClient
    except ImportError as exc:
        raise ImportError(
            "azure-storage-blob and azure-identity are required for az:// downloads. "
            "Install with: pip install azure-storage-blob azure-identity"
        ) from exc

    transport = RequestsTransport(connection_pool_maxsize=max(pool_maxsize, 10))
    explicit_endpoint = download_extra_config.endpoint
    explicit_sk = download_extra_config.sk
    has_explicit_config = bool(explicit_endpoint or explicit_sk)

    if not has_explicit_config:
        conn_str = (
            os.getenv("AZURE_STORAGE_CONNECTION_STRING")
            or envs.DOWNLOADER_AZURE_STORAGE_CONNECTION_STRING
        )
        if conn_str:
            return BlobServiceClient.from_connection_string(
                conn_str, transport=transport
            )

    if explicit_endpoint and explicit_endpoint.startswith(("http://", "https://")):
        account_url = explicit_endpoint.rstrip("/")
    else:
        account_name = (
            explicit_endpoint
            or os.getenv("AZURE_STORAGE_ACCOUNT_NAME")
            or envs.DOWNLOADER_AZURE_STORAGE_ACCOUNT_NAME
        )
        if not account_name:
            raise ValueError(
                "Azure Blob credentials required: set AZURE_STORAGE_ACCOUNT_NAME "
                "or AZURE_STORAGE_CONNECTION_STRING"
            )
        suffix = (
            os.getenv("AZURE_STORAGE_ENDPOINT_SUFFIX")
            or envs.DOWNLOADER_AZURE_STORAGE_ENDPOINT_SUFFIX
            or "blob.core.windows.net"
        )
        account_url = f"https://{account_name}.{suffix}"

    if has_explicit_config:
        credential: Any = (
            explicit_sk.lstrip("?") if explicit_sk else DefaultAzureCredential()
        )
    else:
        sas_token = (
            os.getenv("AZURE_STORAGE_SAS_TOKEN")
            or envs.DOWNLOADER_AZURE_STORAGE_SAS_TOKEN
        )
        account_key = (
            os.getenv("AZURE_STORAGE_ACCOUNT_KEY")
            or envs.DOWNLOADER_AZURE_STORAGE_ACCOUNT_KEY
        )
        credential = (
            (sas_token.lstrip("?") if sas_token else None)
            or account_key
            or DefaultAzureCredential()
        )

    return BlobServiceClient(
        account_url=account_url,
        credential=credential,
        transport=transport,
    )


class AzureBlobDownloader(BaseDownloader):
    """Download a model or adapter from Azure Blob Storage (``az://``).

    Credentials come from ``AZURE_STORAGE_CONNECTION_STRING``, or
    ``AZURE_STORAGE_ACCOUNT_NAME`` paired with ``AZURE_STORAGE_SAS_TOKEN``,
    ``AZURE_STORAGE_ACCOUNT_KEY``, or ``DefaultAzureCredential`` (such as
    Azure Kubernetes Service Workload Identity or Managed Identity).
    """

    _source: ClassVar[RemoteSource] = RemoteSource.AZURE

    def __init__(
        self,
        model_uri: str,
        model_name: Optional[str] = None,
        download_extra_config: DownloadExtraConfig = DEFAULT_DOWNLOADER_EXTRA_CONFIG,
        enable_progress_bar: bool = False,
    ):
        if model_name is None:
            model_name = infer_model_name(model_uri)
            logger.info(f"model_name is not set, using `{model_name}` as model_name")

        self.download_extra_config = download_extra_config
        container_name, blob_path = _parse_container_info_from_uri(model_uri)

        num_threads = (
            self.download_extra_config.num_threads or envs.DOWNLOADER_NUM_THREADS
        )
        try:
            self.client = _create_blob_service_client(
                self.download_extra_config, pool_maxsize=num_threads
            )
        except ValueError as e:
            raise ModelNotFoundError(model_uri=model_uri, detail_msg=str(e))

        self.container_client = self.client.get_container_client(container_name)
        self._is_dir: Optional[bool] = None

        super().__init__(
            model_uri=model_uri,
            model_name=model_name,
            bucket_path=blob_path,
            bucket_name=container_name,
            download_extra_config=download_extra_config,
            enable_progress_bar=enable_progress_bar,
        )  # type: ignore

    def _valid_config(self):
        if not self.model_name:
            raise ArgNotCongiuredError(arg_name="model_name", arg_source="--model-name")

        if not self.bucket_name:
            raise ArgNotCongiuredError(arg_name="bucket_name", arg_source="--model-uri")

        if not self.bucket_path:
            raise ArgNotCongiuredError(arg_name="bucket_path", arg_source="--model-uri")

        # For non-directory paths, probe the exact blob first so single-blob
        # read-only SAS tokens (sp=r) work without container-list permission.
        if not self.bucket_path.endswith("/"):
            try:
                self.container_client.get_blob_client(
                    self.bucket_path
                ).get_blob_properties()
                return
            except Exception:
                pass

        # Fall back to listing for prefix paths and read-only RBAC roles
        # (Storage Blob Data Reader) without container-properties permission.
        try:
            next(
                iter(
                    self.container_client.list_blobs(
                        name_starts_with=self.bucket_path, results_per_page=1
                    )
                ),
                None,
            )
        except Exception as e:
            logger.error(
                f"Failed to access Azure Blob container {self.bucket_name} "
                f"in {self.model_uri}: {e}"
            )
            raise ModelNotFoundError(model_uri=self.model_uri, detail_msg=str(e))

    def _is_directory(self) -> bool:
        """Check if model_uri is a directory prefix."""
        if self._is_dir is None:
            self._is_dir = self._check_is_directory()
        return self._is_dir

    def _check_is_directory(self) -> bool:
        if self.bucket_path.endswith("/"):
            return True
        blob_client = self.container_client.get_blob_client(self.bucket_path)
        key_exists = False
        try:
            blob_client.get_blob_properties()
            key_exists = True
        except Exception:
            key_exists = False

        prefix = self.bucket_path + "/"
        try:
            children = self.container_client.list_blobs(
                name_starts_with=prefix, results_per_page=1
            )
            if next(iter(children), None) is not None:
                return True
        except Exception:
            # Blob-scoped read-only SAS tokens cannot list the container;
            # if the exact blob is readable, treat it as a single file.
            if key_exists:
                return False
            raise
        return not key_exists

    def _directory_list(self, path: str) -> List[str]:
        prefix = path if path.endswith("/") else f"{path}/"
        return [
            blob.name
            for blob in self.container_client.list_blobs(name_starts_with=prefix)
        ]

    def _support_range_download(self) -> bool:
        return False

    def download(
        self,
        local_path: Path,
        bucket_path: str,
        bucket_name: Optional[str] = None,
        enable_range: bool = True,
    ):
        container_client = (
            self.client.get_container_client(bucket_name)
            if bucket_name and bucket_name != self.bucket_name
            else self.container_client
        )
        blob_client = container_client.get_blob_client(bucket_path)
        try:
            props = blob_client.get_blob_properties()
        except Exception as e:
            raise ValueError(f"Azure blob path {bucket_path} does not exist: {e}")

        if self._is_directory():
            prefix = self.bucket_path.rstrip("/") + "/"
            relative_path = (
                bucket_path[len(prefix) :]
                if bucket_path.startswith(prefix)
                else bucket_path
            )
        else:
            relative_path = bucket_path.split("/")[-1]

        base_real = os.path.realpath(str(local_path))
        dest_real = os.path.realpath(os.path.join(base_real, relative_path))
        if os.path.commonpath([base_real, dest_real]) != base_real:
            raise ValueError(
                f"Refusing to write blob outside target directory: {bucket_path!r}"
            )

        local_file = Path(dest_real)
        local_file.parent.mkdir(parents=True, exist_ok=True)
        tmp_file = (
            local_file.with_suffix(local_file.suffix + ".part")
            if local_file.suffix
            else Path(str(local_file) + ".part")
        )

        etag = (getattr(props, "etag", None) or "").strip('"')
        file_size = getattr(props, "size", 0) or 0
        meta_data_file = meta_file(
            local_path=local_path, file_name=relative_path, source=self._source.value
        )

        if not need_to_download(
            local_file, meta_data_file, file_size, etag, self.force_download
        ):
            return

        download_file = get_local_download_paths(
            local_path, relative_path, self._source
        )
        with download_file.download_lock():
            with open(tmp_file, "wb") as fh:
                blob_client.download_blob().readinto(fh)
            tmp_file.replace(local_file)
            save_meta_data(meta_data_file, etag)
