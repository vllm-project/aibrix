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

from enum import Enum


class StorageType(Enum):
    """Supported storage types."""

    LOCAL = "local"
    S3 = "s3"
    AZURE = "azure"
    TOS = "tos"
    REDIS = "redis"
    AUTO = "auto"


class StorageListOrdering(str, Enum):
    """Ordering contract for ``list_objects`` results."""

    LEXICOGRAPHIC_ASC = "lexicographic_asc"
    CREATED_AT_ASC = "created_at_asc"
    CREATED_AT_DESC = "created_at_desc"
