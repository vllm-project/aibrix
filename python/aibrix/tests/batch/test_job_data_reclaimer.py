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

from datetime import datetime, timedelta, timezone
from types import SimpleNamespace
from typing import Optional

import pytest

from aibrix.batch import job_data_reclaimer as reclaimer_module
from aibrix.batch.job_data_reclaimer import JobDataReclaimer
from aibrix.batch.job_entity import BatchJobState


def _stored(
    state: BatchJobState, finalized_ago: Optional[float] = None, total: int = 3
):
    finalized_at = (
        None
        if finalized_ago is None
        else datetime.now(timezone.utc) - timedelta(seconds=finalized_ago)
    )
    return SimpleNamespace(
        status=SimpleNamespace(
            state=state,
            finalized_at=finalized_at,
            temp_output_file_id="temp-out",
            temp_error_file_id="temp-err",
            request_counts=SimpleNamespace(total=total),
        )
    )


class _FakeStore:
    def __init__(self, jobs, header_listed=True, fail_release=()):
        self.jobs = jobs
        self.markers = set(jobs)
        self.header_listed = header_listed
        self.fail_release = set(fail_release)
        self.header_puts = 0
        self.released: list[tuple] = []

    async def list_gc_markers(self):
        return sorted(self.markers), self.header_listed

    async def put_gc_header(self):
        self.header_puts += 1

    async def get_stored_batch_job(self, job_id):
        return self.jobs[job_id]

    async def release_job_temp_data(self, job_id, temp_out, temp_err, index_end):
        if job_id in self.fail_release:
            raise TimeoutError("release failed")
        self.released.append((job_id, temp_out, temp_err, index_end))

    async def delete_gc_marker(self, job_id):
        self.markers.discard(job_id)


@pytest.fixture
def store(monkeypatch):
    def install(*args, **kwargs):
        fake = _FakeStore(*args, **kwargs)
        monkeypatch.setattr(reclaimer_module, "storage", fake)
        monkeypatch.setattr(reclaimer_module, "GC_RELEASE_GRACE", 120)
        return fake

    return install


@pytest.mark.asyncio
async def test_sweep_releases_finalized_jobs_after_grace(store):
    fake = store(
        {
            "done": _stored(BatchJobState.FINALIZED, finalized_ago=121, total=5),
            "recent": _stored(BatchJobState.FINALIZED, finalized_ago=10),
            "finalizing": _stored(BatchJobState.FINALIZING),
            "gone": None,
        }
    )

    stats = await JobDataReclaimer().sweep()

    assert fake.released == [("done", "temp-out", "temp-err", 5)]
    assert fake.markers == {"recent", "finalizing", "gone"}
    assert stats == {
        "markers": 4,
        "released": 1,
        "unfinished": 1,
        "grace": 1,
        "missing_doc": 1,
        "errors": 0,
    }


@pytest.mark.asyncio
async def test_sweep_keeps_marker_when_release_fails(store):
    fake = store(
        {
            "fails": _stored(BatchJobState.FINALIZED, finalized_ago=300),
            "ok": _stored(BatchJobState.FINALIZED, finalized_ago=300),
        },
        fail_release={"fails"},
    )

    stats = await JobDataReclaimer().sweep()

    assert fake.markers == {"fails"}
    assert stats["errors"] == 1
    assert stats["released"] == 1

    fake.fail_release.clear()
    await JobDataReclaimer().sweep()
    assert fake.markers == set()


@pytest.mark.asyncio
@pytest.mark.parametrize("header_listed", [True, False])
async def test_sweep_puts_header_only_when_not_listed(store, header_listed):
    fake = store({}, header_listed=header_listed)

    await JobDataReclaimer().sweep()

    assert fake.header_puts == (0 if header_listed else 1)
