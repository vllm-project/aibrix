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

from typing import TYPE_CHECKING

from .base import BaseStorage, StorageConfig
from .factory import create_storage, create_storage_from_env
from .local import LocalStorage
from .reader import Reader, SizeExceededError
from .s3 import S3Storage
from .tos import TOSStorage
from .types import StorageListOrdering, StorageType
from .utils import ObjectMetadata, generate_filename

if TYPE_CHECKING:
    from .azure import AzureBlobStorage
    from .redis import RedisStorage

__all__ = [
    "AzureBlobStorage",
    "BaseStorage",
    "StorageConfig",
    "StorageListOrdering",
    "StorageType",
    "create_storage",
    "create_storage_from_env",
    "LocalStorage",
    "RedisStorage",
    "S3Storage",
    "TOSStorage",
    "Reader",
    "ObjectMetadata",
    "SizeExceededError",
    "generate_filename",
]


def __getattr__(name: str):
    if name == "AzureBlobStorage":
        from .azure import AzureBlobStorage

        return AzureBlobStorage
    if name == "RedisStorage":
        from .redis import RedisStorage

        return RedisStorage
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")
