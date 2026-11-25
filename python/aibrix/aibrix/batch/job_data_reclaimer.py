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
"""Release the temp data of finalized batch jobs.

Finalization keeps its inputs (multipart staging and per-request done keys)
until the job's terminal state is saved, so a stopped finalize can run again.
Just before the terminal save it writes a marker under ``batchjob_gc/``. This
loop finds the markers, releases the inputs of finalized jobs and then deletes
the marker. Recovery never revisits finished jobs, so the marker is what keeps
an interrupted release from leaking.
"""

import asyncio
from datetime import datetime, timedelta, timezone
from typing import Dict, Optional

import aibrix.batch.storage as storage
from aibrix.batch.constant import GC_RELEASE_GRACE, GC_SWEEP_INTERVAL
from aibrix.batch.job_entity import BatchJobState
from aibrix.logger import init_logger

logger = init_logger(__name__)


class JobDataReclaimer:
    """Periodically release the temp data of jobs that have a marker."""

    def __init__(self) -> None:
        self._task: Optional[asyncio.Task] = None

    async def start(self) -> None:
        if self._task is None:
            self._task = asyncio.get_running_loop().create_task(self._loop())

    async def stop(self) -> None:
        task, self._task = self._task, None
        if task is not None and not task.done():
            task.cancel()
            try:
                await task
            except asyncio.CancelledError:
                pass

    async def _loop(self) -> None:
        while True:
            try:
                await self.sweep()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.error("Job data reclaimer sweep failed", exc_info=True)  # type: ignore[call-arg]
            await asyncio.sleep(GC_SWEEP_INTERVAL)

    async def sweep(self) -> Dict[str, int]:
        """Run one pass over the markers and return per-outcome counts."""
        stats = {"markers": 0, "released": 0, "unfinished": 0, "grace": 0}
        stats.update({"missing_doc": 0, "errors": 0})
        job_ids, header_listed = await storage.list_gc_markers()
        if not header_listed:
            await storage.put_gc_header()
        stats["markers"] = len(job_ids)
        now = datetime.now(timezone.utc)
        for job_id in job_ids:
            try:
                job = await storage.get_stored_batch_job(job_id)
                if job is None:
                    logger.warning("Cleanup marker without a job doc", job_id=job_id)  # type: ignore[call-arg]
                    stats["missing_doc"] += 1
                    continue
                status = job.status
                if status.state != BatchJobState.FINALIZED:
                    # A finalize or a resumed finalize still owns the inputs.
                    stats["unfinished"] += 1
                    continue
                finalized_at = status.finalized_at
                if finalized_at is None or now < finalized_at + timedelta(
                    seconds=GC_RELEASE_GRACE
                ):
                    stats["grace"] += 1
                    continue
                await storage.release_job_temp_data(
                    job_id,
                    status.temp_output_file_id,
                    status.temp_error_file_id,
                    status.request_counts.total,
                )
                await storage.delete_gc_marker(job_id)
                stats["released"] += 1
            except asyncio.CancelledError:
                raise
            except Exception:
                stats["errors"] += 1
                logger.error(  # type: ignore[call-arg]
                    "Failed to release job temp data", job_id=job_id, exc_info=True
                )
        return stats
