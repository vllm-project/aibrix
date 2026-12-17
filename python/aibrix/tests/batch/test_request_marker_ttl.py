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
"""unlock_request dates the completion marker it leaves behind.

The marker is normally deleted when the job finalizes, so the TTL only
matters for a job that never gets there: without it such a job leaves one
undated key per request in the metastore for good.
"""

import os
from typing import Any, Optional

import pytest

os.environ.setdefault("SECRET_KEY", "test-secret-key-for-testing")

from aibrix.batch.storage import batch_metastore
from aibrix.batch.storage.batch_metastore import (
    REQUEST_RESULT_TTL_SECONDS,
    unlock_request,
)


class _RecordingMetastore:
    """Records what put_object was asked to write, and whether it has TTLs."""

    def __init__(self, ttl_supported: bool) -> None:
        self._ttl_supported = ttl_supported
        self.puts: list[tuple[str, str, Optional[Any]]] = []

    def is_ttl_supported(self) -> bool:
        return self._ttl_supported

    async def put_object(
        self, key: str, value: str, options: Optional[Any] = None
    ) -> bool:
        self.puts.append((key, value, options))
        return True


@pytest.mark.asyncio
async def test_unlock_request_dates_the_marker_when_the_backend_has_ttls(monkeypatch):
    store = _RecordingMetastore(ttl_supported=True)
    monkeypatch.setattr(batch_metastore, "p_metastore", store)

    assert await unlock_request("job-1/request-1", "completed") is True

    key, value, options = store.puts[0]
    assert (key, value) == ("job-1/request-1", "completed")
    assert options is not None
    assert options.ttl_seconds == REQUEST_RESULT_TTL_SECONDS
    # 7x the longest completion window the API offers, so a running job
    # cannot lose a marker it still needs.
    assert REQUEST_RESULT_TTL_SECONDS == 7 * 24 * 3600


@pytest.mark.asyncio
async def test_unlock_request_writes_the_marker_undated_without_ttl_support(
    monkeypatch,
):
    store = _RecordingMetastore(ttl_supported=False)
    monkeypatch.setattr(batch_metastore, "p_metastore", store)

    assert await unlock_request("job-1/request-1", "completed") is True

    key, value, options = store.puts[0]
    assert (key, value) == ("job-1/request-1", "completed")
    # Backends without TTLs write the marker as they did before.
    assert options is None


@pytest.mark.asyncio
async def test_unlock_request_reports_an_uninitialized_metastore(monkeypatch):
    monkeypatch.setattr(batch_metastore, "p_metastore", None)

    with pytest.raises(RuntimeError, match="not initialized"):
        await unlock_request("job-1/request-1", "completed")
