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
"""BatchScheduler: the scheduling routine for the in-process / standalone path.

A scheduler is *mechanism* + *policy*. This class is the mechanism: it holds the
queue, admits jobs (``validate_job`` -> in-progress), expires past-due jobs, and
runs the perpetual loop that picks the next job and dispatches it to that job's
driver. The *ordering* — which job goes next — is delegated to a pluggable
``SchedulingPolicy`` (FIFO now, prefix-aware / priority later).

Dispatching a picked job to its driver is a scheduler's job (pick + dispatch,
like an OS scheduler); the per-job execution itself lives in the JobDriver.
"""

import asyncio
import time
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Optional

import aibrix.batch.constant as constant
from aibrix import envs
from aibrix.batch.job_entity import BatchJobState
from aibrix.batch.metrics import (
    tags_for_execution_phase,
    tags_for_job_latency_log,
    tags_from_job,
)
from aibrix.batch.metrics.common import metric_duration_ms
from aibrix.batch.scheduling_policy import FIFOScheduling, SchedulingPolicy
from aibrix.batch.state import SchedulableJobs
from aibrix.context import InfrastructureContext
from aibrix.logger import init_logger
from aibrix.metadata.core.metrics import Emitter, T, metrics_names

if TYPE_CHECKING:
    from aibrix.batch.job_driver import JobDriver

# BatchManager will be passed as parameter to avoid circular import

logger = init_logger(__name__)


class BatchScheduler:
    def __init__(
        self,
        context: InfrastructureContext,
        job_progress_manager: SchedulableJobs,
        pool_size: int = constant.DEFAULT_JOB_POOL_SIZE,
        policy: Optional[SchedulingPolicy] = None,
    ) -> None:
        """
        self._policy owns the ordering of queued jobs (FIFO by default).
        Expiry is derived from the registry's pending pool (see expire_jobs);
        the scheduler keeps no duplicated due-time / inactive bookkeeping — the
        registry is the single source of truth for job state.

        ``pool_size`` caps the number of jobs being admitted or executed while
        the policy still decides which pending job is admitted next.
        """
        self._context = context
        self._job_progress_manager = job_progress_manager
        self._pool_size = max(1, pool_size)
        self._policy: SchedulingPolicy = policy or FIFOScheduling()
        self._idle_interval = constant.SCHEDULE_IDLE_INTERVAL
        self._expire_interval = constant.EXPIRE_INTERVAL

        # Set by start(); declared here (not just in start()) so a
        # stop()-before-start() is well-defined.
        self._serve_loop: Optional[asyncio.AbstractEventLoop] = None
        self._jobs_running_task: Optional[asyncio.Task] = None
        self._jobs_cleanup_task: Optional[asyncio.Task] = None
        self._job_execution_tasks: dict[str, asyncio.Task[None]] = {}
        # Drivers of admitted jobs, so shutdown can detach their runtimes.
        self._job_drivers: dict[str, "JobDriver"] = {}

    def append_job(self, job_id: str):
        # Enqueue a job for scheduling; the policy owns the ordering. Expiry is
        # derived from the registry's pending pool, so no due-time is tracked.
        self._policy.add(job_id)

    async def _emit_scheduling_metric(
        self,
        job_id: str,
        *,
        scheduling_ended_at: datetime,
    ) -> None:
        try:
            job = await self._job_progress_manager.get_job(job_id)
            if job is None:
                return
            scheduling_started_at = getattr(job, "scheduling_started_at", None)
            phase_ms = metric_duration_ms(scheduling_started_at, scheduling_ended_at)
            if phase_ms is None or phase_ms < 0:
                return
            phase = "scheduling"
            Emitter.timer(
                f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_PHASE_TIME}.ms",
                phase_ms,
                *tags_from_job(job),
                *tags_for_job_latency_log(job),
                *tags_for_execution_phase(phase),
                T("log_map", "phase_duration_ms"),
                T("log_key", phase),
            )
        except Exception:
            logger.warning(
                "Failed to emit scheduling phase metric",
                job_id=job_id,
                exc_info=True,
            )  # type: ignore[call-arg]

    async def schedule_next_job(self) -> Optional[str]:
        # Pop the next job without awaiting admission so validation can run in
        # the pool alongside other jobs.
        if self._policy.empty():
            logger.debug("Job scheduler is waiting jobs coming")
            await asyncio.sleep(self._idle_interval)

        job_id = self._policy.next()
        if job_id is not None:
            logger.info("Job scheduler is scheduling job", job_id=job_id)  # type: ignore[call-arg]
        return job_id

    async def _admit_and_execute_scheduled_job(self, job_id: str) -> None:
        try:
            scheduling_ended_at = datetime.now(timezone.utc)
            await self._emit_scheduling_metric(
                job_id,
                scheduling_ended_at=scheduling_ended_at,
            )
            driver = await self._job_progress_manager.admit(job_id)
        except asyncio.CancelledError:
            logger.warning(
                "Scheduled batch job task cancelled",
                job_id=job_id,
            )  # type: ignore[call-arg]
            raise
        except Exception as e:
            logger.error(
                "Failed to admit job",
                job_id=job_id,
                error=str(e),
            )  # type: ignore[call-arg]
            return

        if driver is None:
            logger.warning(
                "Scheduler skipped job: admit() declined (expired or no longer pending)",
                job_id=job_id,
            )  # type: ignore[call-arg]
            return
        self._job_drivers[job_id] = driver
        try:
            await self._execute_scheduled_job(job_id, driver)
        finally:
            self._job_drivers.pop(job_id, None)

    async def expire_jobs(self):
        # Derive past-due jobs from schedulable pools rather than a duplicated
        # due-time list. Each job resolves its resource deadline first and
        # falls back to created_at + completion_window when none was provided.
        now = time.time()
        seen_job_ids = set()
        schedulable_jobs = list(await self._job_progress_manager.list_pending())
        schedulable_jobs.extend(await self._job_progress_manager.list_in_progress())
        for job in schedulable_jobs:
            if job.job_id in seen_job_ids:
                continue
            seen_job_ids.add(job.job_id)
            # FINALIZING jobs are already on the terminalization path, so the
            # cleanup loop should stop retrying expiry checks for them.
            if job.status.state == BatchJobState.FINALIZING:
                continue
            due_time = job.expiration_timestamp()
            if due_time <= now:
                try:
                    await self._job_progress_manager.expire_job(job.job_id)
                except asyncio.CancelledError:
                    raise
                except Exception:
                    # One job failing to finish must not end the cleanup loop;
                    # the next pass retries it.
                    logger.error(  # type: ignore[call-arg]
                        "Failed to expire job", job_id=job.job_id, exc_info=True
                    )

    async def start(self):
        self._serve_loop = asyncio.get_running_loop()
        logger.info("in start")
        self._jobs_running_task = self._serve_loop.create_task(self.jobs_running_loop())
        logger.info("running loop set up")
        self._jobs_cleanup_task = self._serve_loop.create_task(self.jobs_cleanup_loop())
        logger.info("cleanup loop set up")

    async def _execute_scheduled_job(
        self, job_id: str, job_driver: "JobDriver"
    ) -> None:
        try:
            await job_driver.execute(job_id)
        except asyncio.CancelledError:
            logger.warning(
                "Scheduled batch job task cancelled",
                job_id=job_id,
            )  # type: ignore[call-arg]
            raise
        except Exception as e:
            # Since _job_progress_manager(SchedulableJobs) not support mark_job_failed anymore,
            # It is expected that job_driver mark_job_failed using RunningJobs protocol
            # The exception here is for guardian purpose and should not be reached.
            logger.error(
                "Failed to execute job",
                job_id=job_id,
                error=str(e),
            )  # type: ignore[call-arg]

    def _prune_execution_tasks(self) -> None:
        finished_job_ids = [
            job_id for job_id, task in self._job_execution_tasks.items() if task.done()
        ]
        for job_id in finished_job_ids:
            del self._job_execution_tasks[job_id]

    async def jobs_running_loop(self) -> None:
        """Pop the next due, valid job (FIFO) and dispatch up to pool_size."""
        if self._serve_loop is None:
            self._serve_loop = asyncio.get_running_loop()
        logger.info("Starting scheduling...")
        while True:
            self._prune_execution_tasks()
            if len(self._job_execution_tasks) >= self._pool_size:
                await asyncio.wait(
                    self._job_execution_tasks.values(),
                    return_when=asyncio.FIRST_COMPLETED,
                )
                continue

            job_id: Optional[str] = None
            try:
                job_id = await self.schedule_next_job()
            except Exception as e:
                logger.error(
                    "Failed to schedule job",
                    error=str(e),
                )  # type: ignore[call-arg]

            if job_id is not None:
                if job_id in self._job_execution_tasks:
                    logger.warning(
                        "Job is already being admitted or executed, skipping duplicate scheduling",
                        job_id=job_id,
                    )  # type: ignore[call-arg]
                else:
                    task = self._serve_loop.create_task(
                        self._admit_and_execute_scheduled_job(job_id)
                    )
                    self._job_execution_tasks[job_id] = task
            # yield loop
            await asyncio.sleep(0)

    async def jobs_cleanup_loop(self):
        """
        This is a long-running process to check if jobs have expired or not.
        """
        while True:
            start_time = time.time()  # Record start time
            await self.expire_jobs()  # Run the process
            elapsed_time = time.time() - start_time  # Calculate elapsed time
            time_to_next_run = max(
                0, self._expire_interval - elapsed_time
            )  # Calculate remaining time
            await asyncio.sleep(time_to_next_run)  # Wait for the remaining time

    async def stop(self):
        """Properly shutdown the driver and cancel running tasks"""
        if self._serve_loop is None:
            # never started; nothing to stop
            return
        assert self._serve_loop == asyncio.get_running_loop()
        # Cancel running loop
        if self._jobs_running_task is not None:
            if not self._jobs_running_task.done():
                self._jobs_running_task.cancel()
            # wait _jobs_running_task for capturing any exception
            try:
                await self._jobs_running_task
            except asyncio.CancelledError:
                pass
        # Cancel cleanup loop
        if self._jobs_cleanup_task is not None and not self._jobs_cleanup_task.done():
            self._jobs_cleanup_task.cancel()
            try:
                await self._jobs_cleanup_task
            except asyncio.CancelledError:
                pass

        # When opt-in detach-on-shutdown is enabled, detach active runtimes
        # before cancelling job tasks so session cleanup releases the lease
        # and leaves provisioned workloads for the next metadata service to
        # reconnect, instead of deleting them.
        if envs.BATCH_DETACH_RUNTIME_ON_SHUTDOWN:
            for driver in list(self._job_drivers.values()):
                detach = getattr(driver, "detach_runtime_on_cancel", None)
                if detach is not None:
                    detach()
        running_tasks = list(self._job_execution_tasks.values())
        for task in running_tasks:
            if not task.done():
                task.cancel()
        if running_tasks:
            await asyncio.gather(*running_tasks, return_exceptions=True)
        self._job_execution_tasks.clear()
        self._job_drivers.clear()

    def reset_runtime_state(self) -> None:
        self._policy.reset_runtime_state()
        self._job_execution_tasks.clear()
        self._job_drivers.clear()
