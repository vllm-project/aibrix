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
"""BaseJobDriver: the common job driver.

One lifecycle template, parameterized by a single seam — a ``Runtime``
The explicit phases are:

    validate -> [provision -> wait_ready -> connect] -> prepare -> run_job
             -> finalize -> [teardown]

The bracketed phases belong to the Runtime's ``session``; everything else —
``prepare`` / ``run_job`` / ``finalize`` plus the per-request bookkeeping
(resume, usage accounting, output writing, status sync) — lives here in
``BaseJobDriver`` and is shared by every backend.

This one template also covers the self-hosting shape (e.g. a k8s Job whose
worker dispatches inside its own compute) without a driver subclass. Two seams
make that work: when ``connect`` returns ``Endpoint(source=None)`` on a
provisioning runtime, ``run_job`` waits for the runtime to finish instead of
dispatching requests itself; and ``on_prepared`` lets the runtime start its
worker only after the output files it writes to exist.
"""

import asyncio
import contextlib
import os
import time
import uuid
from collections import Counter
from datetime import datetime, timezone
from math import isfinite
from typing import Any, Dict, Iterable, Mapping, Optional, Set, Tuple

import aibrix.batch.storage as storage
from aibrix import envs
from aibrix.batch.client import (
    DispatchEngine,
    DispatchStats,
    DispatchStatsSnapshot,
    InferenceError,
    InferenceRequest,
    RetryConfig,
)
from aibrix.batch.client.concurrency import (
    DEFAULT_ADAPTIVE_ADDITIVE_INCREASE,
    DEFAULT_ADAPTIVE_HEALTHY_WINDOW,
)
from aibrix.batch.constant import TERMINAL_SAVE_RETRY_DELAYS
from aibrix.batch.job_driver.driver import TerminateResult
from aibrix.batch.job_driver.error_injection import (
    ACTION_INTERRUPT_RUNTIME,
    BREAKPOINT_AFTER_N_REQUESTS,
    BREAKPOINT_PREPARATION,
    BREAKPOINT_VALIDATION,
    JobDriverErrorInjectionEvent,
    JobDriverErrorInjectionRaisedAction,
    JobDriverErrorInjector,
)
from aibrix.batch.job_driver.running_jobs import RunningJobs
from aibrix.batch.job_driver.runtime import Endpoint, NoopRuntime, Runtime
from aibrix.batch.job_entity import (
    BatchJob,
    BatchJobEndpoint,
    BatchJobError,
    BatchJobErrorCode,
    BatchJobSpec,
    BatchJobState,
    BatchUsage,
    Condition,
    ConditionStatus,
    ConditionType,
    RequestCountStats,
    ensure_batch_job_error,
)
from aibrix.batch.metrics import (
    tags_for_execution_phase,
    tags_for_job_latency_log,
    tags_from_job,
)
from aibrix.batch.metrics.common import metric_duration_ms
from aibrix.batch.storage.adapter import has_output_file_ids
from aibrix.context.infra import InfrastructureContext
from aibrix.logger import init_logger
from aibrix.metadata.core.metrics import Emitter, T, metrics_names

logger = init_logger(__name__)

_ADAPTIVE_MAX_FACTOR_ENV = "AIBRIX_BATCH_ADAPTIVE_MAX_FACTOR"
_ADAPTIVE_HEALTHY_WINDOW_ENV = "AIBRIX_BATCH_ADAPTIVE_HEALTHY_WINDOW"
_ADAPTIVE_ADDITIVE_INCREASE_ENV = "AIBRIX_BATCH_ADAPTIVE_ADDITIVE_INCREASE"
_INFERENCE_MAX_RETRIES_ENV = "AIBRIX_BATCH_INFERENCE_MAX_RETRIES"
_NO_ENDPOINT_MAX_RETRIES_ENV = "AIBRIX_BATCH_NO_ENDPOINT_MAX_RETRIES"
_RETRY_BASE_DELAY_ENV = "AIBRIX_BATCH_RETRY_BASE_DELAY_SECONDS"
_RETRY_MAX_DELAY_ENV = "AIBRIX_BATCH_RETRY_MAX_DELAY_SECONDS"
_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD_ENV = (
    "AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD"
)
_OUTPUT_PERSISTENCE_FAILURE_BUCKET_SECONDS_ENV = (
    "AIBRIX_BATCH_OUTPUT_PERSISTENCE_FAILURE_BUCKET_SECONDS"
)
_DEFAULT_ADAPTIVE_MAX_FACTOR = 8.0
_DEFAULT_INFERENCE_MAX_RETRIES = 5
_DEFAULT_RETRY_BASE_DELAY_SECONDS = 0.5
_DEFAULT_RETRY_MAX_DELAY_SECONDS = 5.0
_DEFAULT_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD = 3
_DEFAULT_OUTPUT_PERSISTENCE_FAILURE_BUCKET_SECONDS = 15
_DONE_RECONCILE_CHUNK_SIZE = 256
_RequestFailureMetricTags = tuple[str, str]
_CompletedRequestResult = (
    tuple[int, Optional[bool]]
    | tuple[int, Optional[bool], Optional[_RequestFailureMetricTags]]
)


def _adaptive_max_factor() -> float:
    return max(
        _float_env(_ADAPTIVE_MAX_FACTOR_ENV, _DEFAULT_ADAPTIVE_MAX_FACTOR),
        1.0,
    )


def _adaptive_healthy_window() -> int:
    return max(
        _int_env(
            _ADAPTIVE_HEALTHY_WINDOW_ENV,
            DEFAULT_ADAPTIVE_HEALTHY_WINDOW,
        ),
        1,
    )


def _adaptive_additive_increase() -> int:
    return max(
        _int_env(
            _ADAPTIVE_ADDITIVE_INCREASE_ENV,
            DEFAULT_ADAPTIVE_ADDITIVE_INCREASE,
        ),
        1,
    )


def _telemetry_interval_seconds() -> float:
    return envs.BATCH_DISPATCH_TELEMETRY_INTERVAL_SECONDS


def _dispatch_telemetry_enabled() -> bool:
    return envs.BATCH_DISPATCH_TELEMETRY_ENABLED


def _no_endpoint_max_retries() -> Optional[int]:
    raw = os.environ.get(_NO_ENDPOINT_MAX_RETRIES_ENV)
    if raw is None or raw == "":
        return None
    try:
        return max(int(raw), 0)
    except ValueError:
        logger.warning(
            "Invalid integer environment value; ignoring retry cap",
            name=_NO_ENDPOINT_MAX_RETRIES_ENV,
            value=raw,
        )  # type: ignore[call-arg]
        return None


def _inference_max_retries() -> int:
    return max(
        _int_env(
            _INFERENCE_MAX_RETRIES_ENV,
            _DEFAULT_INFERENCE_MAX_RETRIES,
        ),
        0,
    )


def _retry_base_delay_seconds() -> float:
    return max(
        _float_env(_RETRY_BASE_DELAY_ENV, _DEFAULT_RETRY_BASE_DELAY_SECONDS),
        0.0,
    )


def _retry_max_delay_seconds() -> float:
    return max(
        _float_env(_RETRY_MAX_DELAY_ENV, _DEFAULT_RETRY_MAX_DELAY_SECONDS),
        0.0,
    )


def _output_persistence_failure_threshold() -> int:
    return max(
        _int_env(
            _OUTPUT_PERSISTENCE_FAILURE_THRESHOLD_ENV,
            _DEFAULT_OUTPUT_PERSISTENCE_FAILURE_THRESHOLD,
        ),
        1,
    )


def _output_persistence_failure_bucket_seconds() -> int:
    return max(
        _int_env(
            _OUTPUT_PERSISTENCE_FAILURE_BUCKET_SECONDS_ENV,
            _DEFAULT_OUTPUT_PERSISTENCE_FAILURE_BUCKET_SECONDS,
        ),
        1,
    )


def _float_env(name: str, default: float) -> float:
    raw = os.environ.get(name)
    if raw is None or raw == "":
        return default
    try:
        value = float(raw)
    except ValueError:
        logger.warning(
            "Invalid float environment value; using default",
            name=name,
            value=raw,
            default=default,
        )  # type: ignore[call-arg]
        return default
    if not isfinite(value):
        logger.warning(
            "Invalid float environment value; using default",
            name=name,
            value=raw,
            default=default,
        )  # type: ignore[call-arg]
        return default
    return value


def _int_env(name: str, default: int) -> int:
    raw = os.environ.get(name)
    if raw is None or raw == "":
        return default
    try:
        value = int(raw)
    except ValueError:
        logger.warning(
            "Invalid int environment value; using default",
            name=name,
            value=raw,
            default=default,
        )  # type: ignore[call-arg]
        return default
    return value


class BaseJobDriver:
    def __init__(
        self,
        context: InfrastructureContext,
        progress_manager: RunningJobs,
        runtime: Optional[Runtime] = None,
        job: Optional[BatchJob] = None,
        *,
        reraise_on_failure: Optional[bool] = None,
        worker_mode: bool = False,
        default_failure_code: Optional[BatchJobErrorCode] = None,
    ) -> None:
        self._context = context
        self._progress_manager = progress_manager
        # The single seam. A provisioning runtime (Kubernetes / KubernetesJob /
        # cloud) is selected per-job; ``NoopRuntime`` is the prepare/finalize-
        # only default.
        self._runtime: Runtime = runtime or NoopRuntime(context)
        self._job_id = job.job_id if job is not None else None
        self._worker_token = uuid.uuid4().hex[:8]
        self._worker_id = self._worker_token

        # Three behaviors differ across backends and are derived from whether
        # the runtime provisions compute (a provisioning runtime owns the whole
        # run), with explicit overrides for tests / special cases:
        #   * reraise: the scheduler-driven inline path (no provisioning)
        #     re-raises so the scheduler loop observes the failure; a
        #     provisioning backend does not.
        #   * aggregate_always: a provisioning backend that owns the run always
        #     aggregates; the inline path defers aggregation to the coordinator
        #     when it did not create the temp files (a parallel worker).
        #   * default_failure_code: an unclassified failure is infra/internal
        #     for a provisioning backend, an inference error for inline dispatch.
        provisions = self._runtime.provisions
        self._reraise_on_failure: bool = (
            (not provisions) if reraise_on_failure is None else reraise_on_failure
        )
        self._worker_mode: bool = worker_mode
        self._default_failure_code: BatchJobErrorCode = default_failure_code or (
            BatchJobErrorCode.INTERNAL_ERROR
            if provisions
            else BatchJobErrorCode.INFERENCE_FAILED
        )

        # Engine is (re)built from the runtime's endpoint during a session; it
        # may stay None when the driver only prepares/finalizes (no inference).
        self._engine: Optional[DispatchEngine] = None
        self._active_model_name: Optional[str] = None

        # Driver-local execution state. Each driver instance only tracks one
        # job at a time, so usage/count accumulators no longer need per-job
        # maps after the job-bound driver refactor.
        self._state_job_id: Optional[str] = self._job_id
        self._usage: Optional[BatchUsage] = None
        self._usage_counted_ids: Set[str] = set()
        self._request_counts: Optional[RequestCountStats] = None
        self._launched_request_ids: Set[int] = set()
        self._output_persistence_consecutive_failed_buckets = 0
        self._output_persistence_last_failed_bucket: Optional[int] = None
        self._output_persistence_last_success_bucket: Optional[int] = None
        self._set_error_injector(job)
        self._usage_lock = asyncio.Lock()

    # ── protocol methods ──────────────────────────────────────────

    async def validate_job(self, job: BatchJob):
        validation_started_at = datetime.now(timezone.utc)
        self._ensure_error_injector(job)
        await self._apply_error_injector_breakpoint(job, BREAKPOINT_VALIDATION)
        logger.debug(
            "Validate local driver",
            job_id=job.job_id,
            input_file_id=job.spec.input_file_id,
        )  # type: ignore[call-arg]
        if not self._job_authentication(job):
            raise BatchJobError(
                code=BatchJobErrorCode.AUTHENTICATION_ERROR,
                message="authentication error",
            )

        _, exists = await storage.read_job_input_info(job)
        if not exists:
            raise BatchJobError(
                code=BatchJobErrorCode.INVALID_INPUT_FILE,
                message="input file not found",
            )

        total, validation_error = await storage.validate_job_input_file(
            job.spec.input_file_id,
            (
                job.spec.endpoint.value
                if isinstance(job.spec.endpoint, BatchJobEndpoint)
                else str(job.spec.endpoint)
            ),
        )
        if validation_error:
            raise BatchJobError(
                code=BatchJobErrorCode.VALIDATION_ERROR,
                message=validation_error,
            )
        if total == 0:
            raise BatchJobError(
                code=BatchJobErrorCode.EMPTY_INPUT_FILE,
                message="input file is empty",
            )
        validated_status = job.status.model_copy(deep=True)
        validated_status.request_counts.total = total
        self._emit_validation_phase_metric(
            job,
            validation_started_at=validation_started_at,
            validation_ended_at=datetime.now(timezone.utc),
        )
        await self._progress_manager.mark_job_validated(job.job_id, validated_status)

    async def execute(self, job_id) -> None:
        """Run the full lifecycle: session(provision/teardown) wraps
        prepare -> run_job -> finalize. Behavior matches the legacy inline
        driver; backends that need a different shape override this method.
        """
        job_id = self._resolve_job_id(job_id)
        job = await self._progress_manager.get_job(job_id)
        if job is None:
            self._log_missing_job(job_id)
            return
        self._ensure_error_injector(job)
        next_pass_start: Optional[int] = None

        if self._should_resume_finalizing_job(job):
            job = await self._resume_finalizing_job(job)
            self._log_completed(job)
            return

        if self._can_finalize_job(job) and self._should_finalize():
            next_pass_start = await self._get_next_pass_start(job)
            if next_pass_start < 0:
                job = await self._resume_finalizing_job(job)
                self._log_completed(job)
                return

        if job.status.state == BatchJobState.IN_PROGRESS:
            self._reset_execution_state(job)

        try:
            job = await self._execute_job_in_runtime(
                self._runtime,
                job,
                next_pass_start=next_pass_start,
            )
        except asyncio.CancelledError:
            # A provisioning runtime cancels the run when its job is deleted;
            # teardown already ran via the session. Conclude the accepted cancel
            # here only after reloading the shared job state.
            if self._runtime.cancelled():
                latest = await self._progress_manager.get_job(job_id)
                if latest is None:
                    return
                await self._finish_stopped_job(latest)
                self._log_cancelled(job_id)
                return
            raise
        except Exception as e:
            latest = await self._progress_manager.get_job(job_id)
            if latest is not None and latest.status.finished:
                logger.info(
                    "Ignoring late execution error because job already finished",
                    job_id=job_id,
                    state=latest.status.state.value,
                    error=str(e),
                )  # type: ignore[call-arg]
                self._log_completed(latest)
                return
            # Guard mark_job_failed: if it raises (e.g. the job is no
            # longer in_progress) the exception must not escape and tear
            # down the loop, stranding all future jobs.
            try:
                job = await self._progress_manager.mark_job_failed(
                    job_id,
                    self._make_failure_error(e, job=job),
                )
                if not job.status.finished:
                    job = await self._finish_stopped_job(job)
                state = job.status.state.value
            except Exception as me:
                state = "unknown"
                logger.error(
                    "Failed to mark job failed",
                    job_id=job_id,
                    error=str(me),
                )  # type: ignore[call-arg]
            logger.error(
                "Failed to execute job",
                job_id=job_id,
                status=state,
                error=str(e),
            )  # type: ignore[call-arg]

        # Re-raise only for worker-style execution. Coordinator-owned drivers
        # persist and finalize failures in shared state instead of surfacing the
        # exception back to the scheduler loop after cleanup has completed.
        if (
            self._reraise_on_failure
            and not self._should_finalize()
            and job.status.failed
        ):
            failed_condition = job.status.get_condition(ConditionType.FAILED)
            if failed_condition is None:
                raise RuntimeError("Job failed but no failure condition was set")
            raise RuntimeError(
                failed_condition.message or "Job failed with an unspecified error"
            )

    async def terminate(self, deleted_job: BatchJob) -> TerminateResult:
        if (
            deleted_job.status.finished
            or deleted_job.status.state == BatchJobState.FINALIZING
        ):
            return TerminateResult.REJECTED

        result = TerminateResult.ACCEPTED
        if self._runtime is not None:
            result = await self._runtime.terminate(
                deleted_job, progress_manager=self._progress_manager
            )

        # `deleted_job` carries the manager's optimistic cancelling status so
        # the live path can observe cancel intent early and, if accepted,
        # be persisted by the runtime directly. Once the runtime rejects
        # termination, that conflicts with the optimistic assumption and
        # `deleted_job` becomes obsolete.
        # and must not be reinterpreted as acceptance from the driver layer.
        return result

    async def cleanup(self, job: BatchJob) -> None:
        """Best-effort cleanup for a recovered or orphaned execution.

        Expiration/cancellation can discover durable execution metadata even
        when the original in-memory driver instance no longer exists. Recreated
        drivers use this hook to tear down any reachable runtime, clear the
        durable execution ref, and then continue the normal stopped-job finish
        path so recovery does not strand an expired/cancelled job in-progress.
        """
        await self._runtime.cleanup(job)

        current_job = job

        if job.status.execution is not None:
            cleared_status = job.status.model_copy(deep=True)
            cleared_status.execution = None
            current_job = await self._progress_manager.update_job_status(
                job.job_id, cleared_status
            )
        else:
            reloaded_job = await self._progress_manager.get_job(job.job_id)
            if reloaded_job is not None:
                current_job = reloaded_job

        if current_job.status.finished:
            return
        if not self._should_stop_before_proceed(current_job):
            return

        await self._finish_stopped_job(current_job)

    # ── overridable options ──────────────────────────────────────────

    def _should_resume_finalizing_job(self, job: BatchJob) -> bool:
        """Return True when a recovered job should jump straight to finalizing.

        Some runtimes persist enough metadata that, after restart, replaying
        worker execution is wrong and the driver should continue from the
        finalization phase instead.
        """
        return (
            (
                job.status.state == BatchJobState.FINALIZING
                or job.status.is_finalizing_required()
            )
            and self._can_finalize_job(job)
            and self._should_finalize()
        )

    def _can_finalize_job(self, job: BatchJob) -> bool:
        """Return True when finalize is safe to run for the current job state.

        This exists because runtime creation may fail before temp files or
        other finalize prerequisites are ready. Subclasses can narrow or relax
        the gate when their runtime lifecycle has different requirements.
        """
        return (
            job.status.temp_output_file_id is not None
            and job.status.temp_error_file_id is not None
        )

    async def _get_next_pass_start(self, job: BatchJob) -> int:
        if self._should_stop_before_proceed(job):
            return -1
        request_counts = job.status.request_counts
        if request_counts.total <= 0:
            return 0
        elif request_counts.completed + request_counts.failed >= request_counts.total:
            return -1

        for start in range(0, request_counts.total, _DONE_RECONCILE_CHUNK_SIZE):
            request_ids = range(
                start,
                min(start + _DONE_RECONCILE_CHUNK_SIZE, request_counts.total),
            )
            done_flags = await asyncio.gather(
                *[
                    storage.is_request_done(job, request_id)
                    for request_id in request_ids
                ]
            )
            for request_id, done in zip(request_ids, done_flags):
                if not done:
                    return request_id
        return -1

    # ── failure / error / log helpers ──────────────────────────────────────────

    @staticmethod
    def _ensure_batch_job_error(
        error: Exception,
        default_code: BatchJobErrorCode = BatchJobErrorCode.INTERNAL_ERROR,
        **kwargs,
    ) -> BatchJobError:
        return ensure_batch_job_error(error, default_code, **kwargs)

    @staticmethod
    def _error_code_from_reason(reason: Optional[str]) -> BatchJobErrorCode:
        if reason is None:
            return BatchJobErrorCode.INTERNAL_ERROR
        try:
            return BatchJobErrorCode(reason)
        except ValueError:
            return BatchJobErrorCode.INTERNAL_ERROR

    def _make_failure_error(
        self,
        error: Exception,
        *,
        job_id: Optional[str] = None,
        job: Optional[BatchJob] = None,
    ) -> BatchJobError:
        """Classify an uncaught run_job() failure. Preserve an already-classified
        BatchJobError (e.g. RESOURCE_CREATION_ERROR); default an unclassified one
        to the backend's default code (inference for inline dispatch, internal
        for a provisioning backend)."""
        resolved_job_id = job_id or getattr(job, "job_id", None) or self._job_id
        return self._ensure_batch_job_error(
            error,
            default_code=self._default_failure_code,
            job_id=resolved_job_id,
            job=job,
        )

    def _should_finalize(self) -> bool:
        """Whether this driver instance is responsible for finalization.

        Worker-style execution can defer finalization to a coordinating driver,
        so subclasses override this when ownership rules differ from the base
        executor-role model.
        """
        return not self._worker_mode

    def _resolve_job_id(self, job_id: Optional[str]) -> str:
        if job_id is None:
            raise ValueError("job_id is required")
        return job_id

    def _assign_worker_id(self, runtime_key: Optional[str]) -> str:
        normalized_runtime_key = (
            runtime_key.replace("/", "-") if runtime_key is not None else None
        )
        self._worker_id = (
            f"{normalized_runtime_key}-{self._worker_token}"
            if normalized_runtime_key is not None
            else self._worker_token
        )
        return self._worker_id

    def _log_missing_job(self, job_id: str) -> None:
        logger.warning("Job not found", job_id=job_id)  # type: ignore[call-arg]

    def _log_cancelled(self, job_id: str) -> None:
        logger.info("Execution interrupted by job deletion", job_id=job_id)  # type: ignore[call-arg]

    def _emit_request_completion_metrics(
        self,
        job: BatchJob,
        *,
        completed: int = 0,
        failed: int = 0,
    ) -> None:
        if completed > 0:
            Emitter.counter(
                metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_COMPLETED,
                completed,
                *tags_from_job(job),
                T("result", "success"),
            )
        if failed > 0:
            Emitter.counter(
                metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_COMPLETED,
                failed,
                *tags_from_job(job),
                T("result", "fail"),
            )

    @staticmethod
    def _request_failure_metric_tags(
        error: Optional[Exception],
    ) -> Optional[_RequestFailureMetricTags]:
        if error is None:
            return None
        if isinstance(error, InferenceError):
            return (
                error.code.value,
                str(error.status_code) if error.status_code is not None else "none",
            )
        return ("unknown", "none")

    @staticmethod
    def _normalize_completed_request_result(
        result: _CompletedRequestResult,
    ) -> tuple[int, Optional[bool], Optional[_RequestFailureMetricTags]]:
        if len(result) == 2:
            request_id, failed = result
            return request_id, failed, None
        request_id, failed, failure_tags = result
        return request_id, failed, failure_tags

    def _emit_request_failure_metrics(
        self,
        job: BatchJob,
        failure_tag_counts: Mapping[_RequestFailureMetricTags, int],
    ) -> None:
        for (error_code, status_code), count in failure_tag_counts.items():
            if count <= 0:
                continue
            Emitter.counter(
                metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_FAILURE,
                count,
                *tags_from_job(job),
                T("error_code", error_code),
                T("status_code", status_code),
            )

    def _emit_validation_phase_metric(
        self,
        job: BatchJob,
        *,
        validation_started_at: datetime,
        validation_ended_at: datetime,
    ) -> None:
        try:
            phase_ms = metric_duration_ms(validation_started_at, validation_ended_at)
            if phase_ms is None or not isfinite(phase_ms) or phase_ms < 0:
                return
            phase = "validation"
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
                "Failed to emit validation phase metric",
                job_id=job.job_id,
                exc_info=True,
            )  # type: ignore[call-arg]

    def _emit_finalization_phase_metric(
        self,
        job: BatchJob,
        *,
        finalization_started_at: Optional[datetime],
        finalization_ended_at: Optional[datetime],
    ) -> None:
        try:
            phase_ms = metric_duration_ms(
                finalization_started_at, finalization_ended_at
            )
            if phase_ms is None or not isfinite(phase_ms) or phase_ms < 0:
                return
            phase = "finalization"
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
                "Failed to emit finalization phase metric",
                job_id=job.job_id,
                exc_info=True,
            )  # type: ignore[call-arg]

    def _log_failed(self, job: BatchJob, error: BatchJobError) -> None:
        logger.error(
            "Failed to execute job",
            job_id=job.job_id,
            error_code=error.code,
            error=error.message,
            line=error.line,
            param=error.param,
        )  # type: ignore[call-arg]

    @staticmethod
    def _simplified_input_param(request_input: dict[str, Any]) -> Optional[str]:
        """Return a sanitized request identifier for persisted batch errors."""
        custom_id = request_input.get("custom_id")
        if isinstance(custom_id, str) and custom_id.strip():
            return f"custom_id={custom_id.strip()}"
        return None

    def _log_completed(self, job: BatchJob) -> None:
        logger.debug(
            "Completed job",
            job_id=job.job_id,
            status=job.status.state.value,
        )  # type: ignore[call-arg]

    def _emit_request_usage_metrics(
        self, job: BatchJob, usage: Optional[BatchUsage]
    ) -> None:
        if usage is None:
            return

        Emitter.counter(
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_USAGE_TOKENS,
            usage.input_tokens,
            *tags_from_job(job),
            T("token_type", "input_token"),
        )
        Emitter.counter(
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_USAGE_TOKENS,
            usage.output_tokens,
            *tags_from_job(job),
            T("token_type", "output_token"),
        )
        Emitter.counter(
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_CACHED_TOKENS,
            usage.input_tokens_details.cached_tokens,
            *tags_from_job(job),
        )
        Emitter.counter(
            metrics_names.METRIC_METADATA_BATCH_JOBDRIVER_REQUEST_REASONING_TOKENS,
            usage.output_tokens_details.reasoning_tokens,
            *tags_from_job(job),
        )

    def _should_stop_before_proceed(self, job: BatchJob, reload: bool = False) -> bool:
        """Check for interruption signal"""
        return (
            job.status.state == BatchJobState.CANCELLING
            or job.status.cancelled
            or job.status.check_condition(ConditionType.EXPIRED)
            or job.status.finished
        )

    async def _is_job_stopped(self, job_id: str) -> Tuple[BatchJob, bool]:
        """Check for interruption signal using reloaded job"""
        job = await self._progress_manager.get_job(job_id)
        if job is None:
            raise RuntimeError(f"Job metadata missing for {job_id}")

        return job, self._should_stop_before_proceed(job)

    async def _finish_stopped_job(
        self, job: BatchJob, require_finalize: bool = False
    ) -> BatchJob:
        """Conclude a cancelled job before request execution if this driver owns it."""
        if job.status.finished:
            return job
        if (
            (require_finalize or job.status.is_finalizing_required())
            and self._can_finalize_job(job)
            and self._should_finalize()
        ):
            logger.debug("Finalizing job", job_id=job.job_id)  # type: ignore[call-arg]
            return await self.finalize_job(job)

        # If finalizing is not needed, we still need to fill state gap between
        # in-progross and finalized manually
        # Keep using the finalizing snapshot returned by the progress manager.
        # Passing the pre-finalizing `job` object into mark_job_done() can race
        # with manager/store updates and lose newer cancel conditions or counts.
        job = await self._progress_manager.mark_job_finalizing(job.job_id)
        self._emit_finalization_phase_metric(
            job,
            finalization_started_at=job.status.finalizing_at,
            finalization_ended_at=datetime.now(timezone.utc),
        )
        synced = await self._progress_manager.mark_job_done(job)
        self._log_completed(synced)
        return synced

    def _mark_job_completed_when_fully_processed(self, job: BatchJob) -> BatchJob:
        """Add the completed condition once all requests are accounted for.

        Runtime-backed drivers share the same request-count semantics as the
        pure local driver, so the condition synthesis lives here instead of in
        only one execute_job implementation.
        """
        if (
            job.status.request_counts.total > 0
            and job.status.request_counts.completed + job.status.request_counts.failed
            == job.status.request_counts.total
            and job.status.condition is None
        ):
            job.status.add_condition(
                Condition(
                    type=ConditionType.COMPLETED,
                    status=ConditionStatus.TRUE,
                    lastTransitionTime=datetime.now(timezone.utc),
                )
            )
        return job

    def _mark_job_completed_when_reconciled(self, job: BatchJob) -> BatchJob:
        """Add the completed condition once durable done markers show no remaining work."""
        if job.status.request_counts.total > 0 and job.status.condition is None:
            job.status.add_condition(
                Condition(
                    type=ConditionType.COMPLETED,
                    status=ConditionStatus.TRUE,
                    lastTransitionTime=datetime.now(timezone.utc),
                )
            )
        return job

    async def _after_execute_worker(self, job: BatchJob) -> BatchJob:
        return job

    async def _prepare_execution_job(self, job: BatchJob) -> BatchJob:
        """Prepare the job immediately before worker execution starts.

        The default skips preparation when temp output files already exist, but
        runtime-backed drivers can override this if they need extra runtime
        bootstrap or resume-specific setup before worker execution.
        """
        has_temp_files = (
            job.status.temp_output_file_id is not None
            and job.status.temp_error_file_id is not None
        )
        if not has_temp_files:
            logger.debug("Temp files not created, creating...", job_id=job.job_id)  # type: ignore[call-arg]
            job = await self.prepare_job(job)
            # Release/start a self-hosting provisioned worker now that
            # the files it writes to exist (e.g. un-suspend a k8s Job).
            # NOOP for runtimes already serving by ``connect``.
            await self._runtime.on_prepared()

        return job

    def _reset_execution_state(self, job: BatchJob) -> None:
        self._ensure_local_job_state(job.job_id)
        self._request_counts = None
        self._usage = None
        self._usage_counted_ids.clear()
        self._launched_request_ids = set()
        self._output_persistence_consecutive_failed_buckets = 0
        self._output_persistence_last_failed_bucket = None
        self._output_persistence_last_success_bucket = None

    # ── usage accounting ─────────────────────────────────────────────────

    def _ensure_local_job_state(self, job_id: str) -> None:
        """Ensure local states get reset if JobDriver get reused."""
        if self._state_job_id == job_id:
            return
        if self._state_job_id is not None:
            # This path should not be touched if _drop_usage_state is called at the end of Job.
            # It is here for safety.
            self._drop_usage_state(self._state_job_id)
        self._state_job_id = job_id

    def _get_local_request_counts(
        self,
        job_id: str,
    ) -> RequestCountStats:
        """Return lazy initialized local RequestCountStats
        Note that local RequestCountStats.total is also used as a fallback
        "largest request id seen + 1" tracker. Validation should pre-seed the
        authoritative total, but if it did not, the driver still needs a moving
        upper bound so round-based worker execution can stop once all seen
        requests are drained instead of looping forever.
        """
        self._ensure_local_job_state(job_id)
        if self._request_counts is None:
            self._request_counts = RequestCountStats(total=0)
        return self._request_counts

    def _accumulate_dispatched_request(self, job_id: str, request_id: int) -> None:
        """Track dispatched requests and the largest request id seen so far."""
        request_counts = self._get_local_request_counts(job_id)
        if request_id in self._launched_request_ids:
            return
        self._launched_request_ids.add(request_id)
        request_counts.launched += 1
        if request_id >= request_counts.total:
            # When validation did not fix total up front, treat total as the
            # highest dispatched request id + 1. The progress tracker uses this
            # fallback bound to decide whether another execution round is still
            # needed for requests that have been seen but not yet completed.
            request_counts.total = request_id + 1

    def _accumulate_done_requests(
        self,
        job_id: str,
        completed_request_ids: list[int],
        failed_request_ids: Optional[list[int]] = None,
    ) -> None:
        """Track finished request counts for this job."""
        request_counts = self._get_local_request_counts(job_id)
        request_counts.completed += len(completed_request_ids)
        request_counts.failed += len(failed_request_ids or [])

    def _accumulate_usage(
        self, job_id: str, custom_id: Optional[str], raw_usage: Optional[dict]
    ) -> Optional[BatchUsage]:
        """Add a single response's usage to the running per-job total.

        Maps OpenAI Completions naming (``prompt_tokens`` /
        ``completion_tokens``) to OpenAI Batch naming (``input_tokens`` /
        ``output_tokens``). Responses without a ``usage`` block are skipped;
        a duplicate ``custom_id`` within the job (retry) is skipped too.
        """
        if not raw_usage or not isinstance(raw_usage, dict):
            return None

        self._ensure_local_job_state(job_id)
        seen = self._usage_counted_ids
        if custom_id is not None:
            if custom_id in seen:
                return None
            seen.add(custom_id)

        if self._usage is None:
            self._usage = BatchUsage()
        emitted_usage = BatchUsage()
        usage = self._usage
        prompt = int(raw_usage.get("prompt_tokens") or 0)
        completion = int(raw_usage.get("completion_tokens") or 0)
        usage.input_tokens += prompt
        usage.output_tokens += completion
        usage.total_tokens += prompt + completion
        emitted_usage.input_tokens = prompt
        emitted_usage.output_tokens = completion
        emitted_usage.total_tokens = prompt + completion

        prompt_details = raw_usage.get("prompt_tokens_details") or {}
        if isinstance(prompt_details, dict):
            cached_tokens = int(prompt_details.get("cached_tokens") or 0)
            usage.input_tokens_details.cached_tokens += cached_tokens
            emitted_usage.input_tokens_details.cached_tokens = cached_tokens
        completion_details = raw_usage.get("completion_tokens_details") or {}
        if isinstance(completion_details, dict):
            reasoning_tokens = int(completion_details.get("reasoning_tokens") or 0)
            usage.output_tokens_details.reasoning_tokens += reasoning_tokens
            emitted_usage.output_tokens_details.reasoning_tokens = reasoning_tokens
        return emitted_usage

    def _record_output_persistence_success(self) -> None:
        self._output_persistence_last_success_bucket = (
            self._current_output_persistence_failure_bucket()
        )

    def _current_output_persistence_failure_bucket(self) -> int:
        return int(time.monotonic() // _output_persistence_failure_bucket_seconds())

    def _should_defer_output_persistence_failure(
        self,
        *,
        job_id: str,
        request_id: int,
        custom_id: str,
        error: Exception,
    ) -> bool:
        threshold = _output_persistence_failure_threshold()
        bucket = self._current_output_persistence_failure_bucket()
        last_failed_bucket = self._output_persistence_last_failed_bucket
        last_success_bucket = self._output_persistence_last_success_bucket

        # Collapse bursts inside the same time bucket into one streak increment so
        # a transient concurrency spike does not look like multiple independent
        # storage outages.
        if last_failed_bucket == bucket:
            return self._output_persistence_consecutive_failed_buckets < threshold

        # Idle time between slow requests should not break the streak. Only a
        # successful persistence attempt clears the active-bucket failure run.
        success_cleared_streak = (
            last_success_bucket is not None
            and last_failed_bucket is not None
            and last_success_bucket >= last_failed_bucket
        )
        if last_failed_bucket is None or success_cleared_streak:
            self._output_persistence_consecutive_failed_buckets = 1
        else:
            self._output_persistence_consecutive_failed_buckets += 1
        self._output_persistence_last_failed_bucket = bucket

        consecutive_failed_buckets = self._output_persistence_consecutive_failed_buckets
        if consecutive_failed_buckets >= threshold:
            return False
        logger.warning(
            "Deferring batch request completion after output persistence error",
            job_id=job_id,
            request_id=request_id,
            custom_id=custom_id,
            bucket=bucket,
            bucket_seconds=_output_persistence_failure_bucket_seconds(),
            consecutive_failed_buckets=consecutive_failed_buckets,
            abort_after_failed_buckets=threshold,
            error=str(error),
            error_type=type(error).__name__,
        )  # type: ignore[call-arg]
        return True

    def _get_accumulated_usage(self, job_id: str) -> Optional[BatchUsage]:
        """Return the running token usage for a job, or None if no successful
        inference has been recorded yet."""
        if self._state_job_id != job_id or self._usage is None:
            return None
        # Hand out a copy so callers can't mutate the accumulator in place.
        return self._usage.model_copy(deep=True)

    def _retry_config_for_job(self, job: BatchJob) -> RetryConfig:
        policy = (
            job.spec.aibrix.client.retry_policy
            if job.spec.aibrix
            and job.spec.aibrix.client
            and job.spec.aibrix.client.retry_policy
            else None
        )
        return RetryConfig(
            max_retries=(
                policy.max_retries
                if policy is not None and policy.max_retries is not None
                else _inference_max_retries()
            ),
            base_delay_seconds=(
                policy.base_delay_seconds
                if policy is not None and policy.base_delay_seconds is not None
                else _retry_base_delay_seconds()
            ),
            max_delay_seconds=(
                policy.max_delay_seconds
                if policy is not None and policy.max_delay_seconds is not None
                else _retry_max_delay_seconds()
            ),
            no_endpoint_max_retries=(
                policy.no_endpoint_max_retries
                if policy is not None and policy.no_endpoint_max_retries is not None
                else _no_endpoint_max_retries()
            ),
            no_endpoint_deadline_epoch_seconds=job.expiration_timestamp(),
        )

    def _dispatch_run_kwargs_for_job(self, job: BatchJob) -> Dict[str, Any]:
        client = job.spec.aibrix.client if job.spec.aibrix else None
        adaptive = (
            client.adaptive_concurrency
            if client is not None and client.adaptive_concurrency is not None
            else True
        )
        adaptive_max_factor = (
            client.adaptive_max_factor
            if client is not None and client.adaptive_max_factor is not None
            else _adaptive_max_factor()
        )
        adaptive_healthy_window = (
            client.adaptive_healthy_window
            if client is not None and client.adaptive_healthy_window is not None
            else _adaptive_healthy_window()
        )
        adaptive_additive_increase = (
            client.adaptive_additive_increase
            if client is not None and client.adaptive_additive_increase is not None
            else _adaptive_additive_increase()
        )
        max_concurrency = client.max_concurrency if client is not None else None
        kwargs: Dict[str, Any] = {
            "adaptive_concurrency": adaptive,
            "adaptive_max_factor": adaptive_max_factor,
            "adaptive_healthy_window": adaptive_healthy_window,
            "adaptive_additive_increase": adaptive_additive_increase,
        }
        if max_concurrency is not None:
            if adaptive:
                kwargs["adaptive_max_concurrency"] = max_concurrency
            else:
                kwargs["max_concurrency"] = max_concurrency
        return kwargs

    def _request_timeout_seconds(self, job: BatchJob) -> Optional[float]:
        client = job.spec.aibrix.client if job.spec.aibrix else None
        return getattr(client, "request_timeout_seconds", None)

    def _pending_request_retry_poll_seconds(self, job: BatchJob) -> float:
        client = job.spec.aibrix.client if job.spec.aibrix else None
        request_timeout_seconds = getattr(client, "request_timeout_seconds", None)
        if request_timeout_seconds is None:
            return 0.1
        return min(max(float(request_timeout_seconds) / 10.0, 0.1), 1.0)

    def _drop_usage_state(self, job_id: str) -> None:
        """Release per-job usage state after terminal persistence.
        Subclasses override this when they aggregate usage differently or need
        to keep extra per-job in-memory state beyond the base token counters.
        """
        if self._state_job_id != job_id:
            return
        self._state_job_id = None
        self._usage = None
        self._usage_counted_ids.clear()
        self._request_counts = None
        self._launched_request_ids.clear()
        self._output_persistence_consecutive_failed_buckets = 0
        self._output_persistence_last_failed_bucket = None
        self._output_persistence_last_success_bucket = None

    async def _persist_worker_status(self, job: BatchJob) -> BatchJob:
        """Persist per-worker status after progress or failure updates.

        Subclasses override this when worker status copies need custom
        execution-ref handling or extra runtime-specific fields beyond usage.
        """
        status = job.status.model_copy(deep=True)
        self._runtime.touch_runtime_ref_heartbeat(
            job,
            status,
            worker_id=self._worker_id,
            now=datetime.now(timezone.utc),
        )
        status.request_counts = self._get_local_request_counts(job.job_id).model_copy(
            deep=True
        )
        status.usage = self._get_accumulated_usage(job.job_id)
        return await self._progress_manager.update_job_local_status(
            job.job_id, self._worker_id, status
        )

    async def _sync_completed_request_tasks(
        self,
        job: BatchJob,
        completed_request_results: Iterable[_CompletedRequestResult],
    ) -> tuple[BatchJob, int]:
        """Compatibility seam for tests and drivers that sync completions after
        a pass or request batch."""
        completed_results = [
            self._normalize_completed_request_result(result)
            for result in completed_request_results
        ]
        completed_request_ids = [
            result[0] for result in completed_results if result[1] is False
        ]
        failed_request_ids = [
            result[0] for result in completed_results if result[1] is True
        ]
        self._accumulate_done_requests(
            job.job_id,
            completed_request_ids,
            failed_request_ids,
        )
        self._emit_request_completion_metrics(
            job,
            completed=len(completed_request_ids),
            failed=len(failed_request_ids),
        )
        failure_tag_counts: Counter[_RequestFailureMetricTags] = Counter()
        for result in completed_results:
            failure_tags = result[2]
            if result[1] is True and failure_tags is not None:
                failure_tag_counts[failure_tags] += 1
        self._emit_request_failure_metrics(job, failure_tag_counts)
        job = await self._persist_worker_status(job)
        return job, len(completed_request_ids) + len(failed_request_ids)

    async def _execute_request(
        self,
        job: BatchJob,
        request_input: dict[str, Any],
    ) -> tuple[int, Optional[bool], Optional[_RequestFailureMetricTags]]:
        """Execute one request and persist its output record."""
        request_id = request_input.pop("_request_index")
        input_line_no = request_id
        input_line_data = self._simplified_input_param(request_input)
        self._accumulate_dispatched_request(job.job_id, request_id)
        custom_id = request_input.get("custom_id", "")

        try:
            if "body" not in request_input:
                raise BatchJobError(
                    code=BatchJobErrorCode.INVALID_INPUT_FILE,
                    message="Request missing 'body' field",
                    param=input_line_data,
                    line=input_line_no,
                )

            request_output, last_error = await self._send_one(
                job.spec.endpoint,
                request_input["body"],
                request_id,
                read_timeout=self._request_timeout_seconds(job),
            )

            if last_error is None and isinstance(request_output, dict):
                emitted_usage = self._accumulate_usage(
                    job.job_id,
                    custom_id,
                    request_output.get("usage"),
                )
                self._emit_request_usage_metrics(job, emitted_usage)

            response = self._build_response(
                custom_id,
                job.job_id,
                request_id,
                job.spec,
                request_output,
                last_error,
                request_payload=request_input.get("body"),
            )

            try:
                await storage.write_job_output_data(job, request_id, response)
            except Exception as exc:
                if self._should_defer_output_persistence_failure(
                    job_id=job.job_id,
                    request_id=request_id,
                    custom_id=custom_id,
                    error=exc,
                ):
                    return request_id, None, None
                raise
            self._record_output_persistence_success()
            return (
                request_id,
                last_error is not None,
                self._request_failure_metric_tags(last_error),
            )
        except Exception as exc:
            raise self._ensure_batch_job_error(
                exc,
                default_code=self._default_failure_code,
                job=job,
                line=input_line_no,
                param=input_line_data,
            ) from exc

    # ── lifecycle template ───────────────────────────────────────────────

    async def _resume_finalizing_job(self, job: BatchJob) -> BatchJob:
        """Resume a recovered job that is already in the finalizing phase.

        Subclasses override this when finalizing requires runtime-specific
        reattachment or cleanup before delegating to the normal finalize path.
        """
        await self._runtime.cleanup(job)
        job = await self.finalize_job(job)
        logger.info(
            "Runtime-backed job resumed directly into finalization.",
            job_id=job.job_id,
            state=job.status.state.value,
        )  # type: ignore[call-arg]
        return job

    async def _execute_job_in_runtime(
        self,
        runtime: Runtime,
        job: BatchJob,
        next_pass_start: Optional[int] = None,
    ) -> BatchJob:
        if self._should_stop_before_proceed(job):
            return await self._finish_stopped_job(job)

        async with runtime.session(
            job,
            job.job_id,
            progress_manager=self._progress_manager,
            worker_id_generator=self._assign_worker_id,
            error_injection=self._error_injector,
        ) as endpoint:
            self._engine = (
                DispatchEngine(
                    endpoint.source,
                    retry=self._retry_config_for_job(job),
                    job_id=job.job_id,
                    configured_capacity=getattr(endpoint, "configured_capacity", None),
                )
                if endpoint.source is not None
                else None
            )
            self._active_model_name = endpoint.model_name

            try:
                job = await self._prepare_execution_job(job)

                if self._should_stop_before_proceed(job):
                    return await self._finish_stopped_job(job)
                job = await self.run_job(
                    job.job_id,
                    endpoint,
                    next_pass_start=next_pass_start,
                )
            except asyncio.CancelledError:
                raise
            except Exception as ex:  # noqa: BLE001 - finalize must still run
                normalized_error = self._make_failure_error(
                    ex,
                    job=job,
                )
                self._log_failed(job, normalized_error)
                job = await self._progress_manager.mark_job_failed(
                    job.job_id, normalized_error
                )

            job = self._mark_job_completed_when_fully_processed(job)
            job = await self._after_execute_worker(job)

        return await self._finish_stopped_job(job)

    async def run_job(
        self,
        job_id: str,
        endpoint: Endpoint,
        next_pass_start: Optional[int] = None,
    ) -> BatchJob:
        """Run the job once provisioning is done. Two shapes:

        * dispatch (an endpoint exists): drive the per-request loop against it.
        * self-hosting (``endpoint.source is None`` and the runtime provisions):
          the worker dispatches inside its own compute (a k8s Job), so the
          control plane sends nothing and instead awaits the runtime to finish,
          then finalizes to aggregate the output the worker wrote.
        """
        if endpoint.source is None and self._runtime.provisions:
            return await self._await_self_hosted_run(job_id)
        return await self.execute_worker(job_id, next_pass_start=next_pass_start)

    async def _await_self_hosted_run(self, job_id: str) -> BatchJob:
        completion = await self._runtime.await_completion()
        job = await self._progress_manager.get_job(job_id)
        if job is None:
            raise BatchJobError(
                code=BatchJobErrorCode.INTERNAL_ERROR,
                message="job no longer exists after execution",
            )
        if not completion.succeeded:
            raise BatchJobError(
                code=BatchJobErrorCode.INFERENCE_FAILED,
                message=completion.message
                or completion.reason
                or "self-hosted job failed",
            )
        # The worker ran in worker_mode: it wrote its output parts and the
        # per-request done markers but did not finalize. This driver owns
        # aggregation, so finalize assembles the output/error files from the
        # surviving markers and records the real request_counts / usage before
        # marking the job done.
        return await self.finalize_job(job)

    # ── shared phases ────────────────────────────────────────────────────

    def _job_authentication(self, job: BatchJob) -> bool:
        return True

    async def prepare_job(self, job: BatchJob) -> BatchJob:
        """Prepare job output files by creating multipart uploads."""
        logger.debug("Preparing job output files")  # type: ignore[call-arg]
        self._ensure_error_injector(job)
        job, stopped = await self._is_job_stopped(job.job_id)
        if stopped:
            # Simply return and leave caller to handle interruption.
            return job

        # Handle preparation failure injection
        await self._apply_error_injector_breakpoint(
            job,
            BREAKPOINT_PREPARATION,
        )
        job = await storage.prepare_job_ouput_files(job)
        job = await self._progress_manager.update_job_status(job.job_id, job.status)
        logger.debug("Job output files prepared")  # type: ignore[call-arg]
        return job

    async def execute_worker(
        self,
        job_id,
        next_pass_start: Optional[int] = None,
    ) -> BatchJob:
        """Process requests without file preparation or finalization.

        Sending requests is delegated to the dispatch engine: the engine owns
        endpoint resolution, failover, and concurrency. Jobs with a known total
        use the concurrent engine loop so client concurrency settings are
        honored even when the source currently advertises one endpoint.
        Unknown-total jobs keep the serial cursor because input EOF discovery
        is part of that protocol.
        """
        if self._engine is None:
            raise RuntimeError(
                "JobDriver was constructed without an engine; run_job / "
                "execute_worker require one. Build the driver with an "
                "EndpointSource-backed DispatchEngine (NoopEndpointSource for "
                "--dry-run, GatewayEndpointSource(url) for a real engine). "
                "(prepare_job / finalize_job do not need an engine.)"
            )

        job, stopped = await self._is_job_stopped(job_id)
        self._ensure_error_injector(job)
        if stopped:
            return await self._finish_stopped_job(job)

        if job.status.request_counts.total > 0:
            return await self._execute_worker_concurrent(
                job,
                start_index=next_pass_start,
            )

        return await self._execute_worker_serial(job, start_index=next_pass_start)

    async def _execute_worker_serial(
        self,
        job: BatchJob,
        start_index: Optional[int] = None,
    ) -> BatchJob:
        """Compatibility path for unknown-total inputs.

        It is serial only because the old cursor protocol discovers EOF while
        advancing one request at a time. Transport still goes through
        DispatchEngine, so this is not a second inference client.
        """
        assert self._engine is not None  # guaranteed by execute_worker
        job_id = job.job_id
        assert job_id is not None

        if start_index is None:
            start_index = await self._get_next_pass_start(job)
        if start_index < 0:
            job = self._mark_job_completed_when_reconciled(job)
            logger.warning(
                "Job has something wrong with metadata in batch manager, nothing left to execute",
                job_id=job_id,
            )  # type: ignore[call-arg]

            # There could be request count leaks. We leave finalize to calibrate the counters.
            return await self._finish_stopped_job(job, require_finalize=True)

        if start_index == 0:
            logger.debug("Start processing job", job_id=job_id, opts=job.spec.opts)  # type: ignore[call-arg]
        else:
            logger.debug(
                "Resuming job",
                job_id=job_id,
                request_id=start_index,
                opts=job.spec.opts,
            )  # type: ignore[call-arg]

        processed_requests = 0
        # The loop is necessary in cases of job driver lock a request but unable to process it (complete or fail), e.g., server crash.
        while start_index >= 0:
            async for request_input in storage.read_job_next_request(job, start_index):
                # Before-task job interruption check, will reload job's up-to-date status..
                job, stopped = await self._is_job_stopped(job.job_id)
                if stopped:
                    return await self._finish_stopped_job(job)

                # Execute task with concurrency-ready helpers
                completed_task = asyncio.create_task(
                    self._execute_request(job, request_input)
                )
                await completed_task
                job, completed = await self._sync_completed_request_tasks(
                    job, [completed_task.result()]
                )
                processed_requests += completed
                await self._apply_error_injector_breakpoint(
                    job,
                    BREAKPOINT_AFTER_N_REQUESTS,
                    n=processed_requests,
                )

                # After-task job interruption check
                # Since job is reload during _sync_completed_request_tasks, no reloading neeaded.
                if self._should_stop_before_proceed(job):
                    return await self._finish_stopped_job(job)
            # End of ond round input scan

            reloaded_job = await self._progress_manager.get_job(job_id)
            if reloaded_job is None:
                raise RuntimeError(f"Job metadata missing for {job_id}")
            job = reloaded_job
            start_index = await self._get_next_pass_start(job)
            if start_index < 0 and job.status.request_counts.total > 0:
                job = self._mark_job_completed_when_reconciled(job)
                logger.info(
                    "Job completed, total requests are processed",
                    job_id=job_id,
                    total=job.status.request_counts.total,
                )  # type: ignore[call-arg]
                return job

        logger.debug(
            "Worker completed, job state:",
            job_id=job_id,
            total=job.status.request_counts.total if job else None,
            state=job.status.state.value if job else None,
        )  # type: ignore[call-arg]
        return job

    async def _execute_worker_concurrent(
        self,
        job: BatchJob,
        start_index: Optional[int] = None,
    ) -> BatchJob:
        """Known-total worker path backed by DispatchEngine.run().

        The request stream is storage-backed. Because DispatchEngine acquires a
        concurrency slot before pulling the next item, the worker only reads
        requests it can dispatch immediately.
        """
        assert self._engine is not None  # guaranteed by execute_worker
        job_id = job.job_id
        assert job_id is not None

        completed_request_ids: asyncio.Queue[Optional[_CompletedRequestResult]] = (
            asyncio.Queue()
        )
        if start_index is None:
            start_index = await self._get_next_pass_start(job)
        processed_requests = 0
        if start_index < 0:
            job = self._mark_job_completed_when_reconciled(job)
            logger.warning(
                "Job has something wrong with metadata in batch manager, nothing left to execute",
                job_id=job_id,
            )  # type: ignore[call-arg]

            # There could be request count leaks. We leave finalize to calibrate the counters.
            return await self._finish_stopped_job(job, require_finalize=True)

        pending_in_round = 0
        round_drained = asyncio.Event()
        round_drained.set()
        if start_index == 0:
            logger.debug(
                "Start processing job concurrently",
                job_id=job_id,
                total=job.status.request_counts.total,
                opts=job.spec.opts,
            )  # type: ignore[call-arg]
        else:
            logger.debug(
                "Resuming job concurrently",
                job_id=job_id,
                request_id=start_index,
                total=job.status.request_counts.total,
                opts=job.spec.opts,
            )  # type: ignore[call-arg]

        async def feed():
            nonlocal job, start_index, pending_in_round
            read_timeout = self._request_timeout_seconds(job)
            # The loop is necessary in cases of job driver lock a request but unable to process it (complete or fail), e.g., server crash.
            while start_index >= 0:
                dispatched_in_pass = False
                async for request_input in storage.read_job_next_request(
                    job, start_index
                ):
                    # Mirror the serial worker: before pulling the next request
                    # into dispatch, observe the latest persisted job state so
                    # cancel / expire / restart stop future scheduling promptly.
                    job, stopped = await self._is_job_stopped(job_id)
                    if stopped:
                        return

                    request_id = request_input.pop("_request_index", -1)
                    input_line_no = request_id
                    input_line_data = self._simplified_input_param(request_input)
                    if request_id < 0:
                        continue
                    self._accumulate_dispatched_request(job_id, request_id)
                    pending_in_round += 1
                    round_drained.clear()
                    dispatched_in_pass = True

                    if "body" not in request_input:
                        raise BatchJobError(
                            code=BatchJobErrorCode.INVALID_INPUT_FILE,
                            message="Request missing 'body' field",
                            param=input_line_data,
                            line=input_line_no,
                        )

                    custom_id = request_input.get("custom_id", "")
                    try:
                        payload = self._shape_payload(request_input["body"])
                    except Exception as exc:
                        raise self._ensure_batch_job_error(
                            exc,
                            default_code=self._default_failure_code,
                            job=job,
                            line=input_line_no,
                            param=input_line_data,
                        ) from exc
                    yield InferenceRequest(
                        path=job.spec.endpoint,
                        payload=payload,
                        ref=(request_id, custom_id, input_line_data),
                        read_timeout=read_timeout,
                    )

                await round_drained.wait()
                reloaded_job = await self._progress_manager.get_job(job_id)
                if reloaded_job is None:
                    raise RuntimeError(f"Job metadata missing for {job_id}")
                job = reloaded_job
                if self._should_stop_before_proceed(job):
                    return
                start_index = await self._get_next_pass_start(job)
                if start_index >= 0 and not dispatched_in_pass:
                    # Nothing was dispatchable in this pass, which usually means
                    # the next remaining request is still lock-held by an earlier
                    # timed-out/deferred attempt. Sleep briefly so we poll for
                    # lock expiry / external completion instead of hot-spinning.
                    await asyncio.sleep(self._pending_request_retry_poll_seconds(job))
                local_request_counts = self._get_local_request_counts(job_id)
                if start_index < 0 and local_request_counts.total > 0:
                    job = self._mark_job_completed_when_reconciled(job)
                    logger.info(
                        "Job completed, total requests are processed",
                        job_id=job_id,
                        total=local_request_counts.total,
                    )  # type: ignore[call-arg]
                    return

        async def sync_completed_requests() -> None:
            nonlocal job, pending_in_round

            async def sync_batch(
                request_results: list[_CompletedRequestResult],
            ) -> None:
                nonlocal job, pending_in_round
                if not request_results:
                    return
                job, _ = await self._sync_completed_request_tasks(
                    job,
                    request_results,
                )
                pending_in_round = max(0, pending_in_round - len(request_results))
                if pending_in_round == 0:
                    round_drained.set()

            while True:
                request_result = await completed_request_ids.get()
                if request_result is None:
                    return

                batch = [request_result]
                while True:
                    try:
                        next_request_result = completed_request_ids.get_nowait()
                    except asyncio.QueueEmpty:
                        break
                    if next_request_result is None:
                        await sync_batch(batch)
                        return
                    batch.append(next_request_result)

                await sync_batch(batch)

        async def on_result(
            request: InferenceRequest,
            response: Optional[dict[str, Any]],
            error: Optional[InferenceError],
        ) -> None:
            nonlocal job, processed_requests, pending_in_round
            request_id, custom_id, input_line_data = request.ref
            input_line_no = request_id
            try:
                emitted_usage = None
                if error is None and isinstance(response, dict):
                    async with self._usage_lock:
                        emitted_usage = self._accumulate_usage(
                            job_id, custom_id, response.get("usage")
                        )
                self._emit_request_usage_metrics(job, emitted_usage)

                record = self._build_response(
                    custom_id,
                    job_id,
                    request_id,
                    job.spec,
                    response,
                    error,
                    request_payload=request.payload,
                )
                try:
                    await storage.write_job_output_data(job, request_id, record)
                except Exception as exc:
                    if self._should_defer_output_persistence_failure(
                        job_id=job_id,
                        request_id=request_id,
                        custom_id=custom_id,
                        error=exc,
                    ):
                        pending_in_round = max(0, pending_in_round - 1)
                        if pending_in_round == 0:
                            round_drained.set()
                        return
                    raise
                self._record_output_persistence_success()
                await completed_request_ids.put(
                    (
                        request_id,
                        error is not None,
                        self._request_failure_metric_tags(error),
                    )
                )
                processed_requests += 1
                await self._apply_error_injector_breakpoint(
                    job,
                    BREAKPOINT_AFTER_N_REQUESTS,
                    n=processed_requests,
                )
            except Exception as exc:
                raise self._ensure_batch_job_error(
                    exc,
                    default_code=self._default_failure_code,
                    job=job,
                    line=input_line_no,
                    param=input_line_data,
                ) from exc

        stats = DispatchStats()
        telemetry_enabled = _dispatch_telemetry_enabled()
        telemetry_interval = _telemetry_interval_seconds()
        sync_task = asyncio.create_task(sync_completed_requests())
        telemetry_task = (
            asyncio.create_task(
                self._log_dispatch_telemetry(
                    job_id,
                    stats,
                    telemetry_interval,
                )
            )
            if telemetry_enabled and telemetry_interval > 0
            else None
        )
        try:
            run_kwargs = self._dispatch_run_kwargs_for_job(job)
            await self._engine.run(
                feed(),
                on_result,
                stats=stats,
                **run_kwargs,
            )
        finally:
            await completed_request_ids.put(None)
            if not sync_task.done():
                try:
                    await asyncio.wait_for(sync_task, timeout=2.0)
                except (asyncio.TimeoutError, asyncio.CancelledError):
                    sync_task.cancel()
                    with contextlib.suppress(asyncio.CancelledError):
                        await sync_task
            if telemetry_task is not None:
                telemetry_task.cancel()
                with contextlib.suppress(asyncio.CancelledError):
                    await telemetry_task
            if telemetry_enabled:
                self._emit_dispatch_telemetry(
                    job_id,
                    stats.snapshot(reset_window=True),
                    telemetry_interval if telemetry_interval > 0 else 1.0,
                    final=True,
                )

        reloaded_job = await self._progress_manager.get_job(job_id)
        if reloaded_job is None:
            raise RuntimeError(f"Job metadata missing for {job_id}")
        job = reloaded_job

        logger.debug(
            "Worker completed, job state:",
            job_id=job_id,
            total=job.status.request_counts.total if job else None,
            state=job.status.state.value if job else None,
        )  # type: ignore[call-arg]
        return job

    async def _log_dispatch_telemetry(
        self,
        job_id: str,
        stats: DispatchStats,
        interval: float,
    ) -> None:
        while True:
            started = asyncio.get_running_loop().time()
            await asyncio.sleep(interval)
            elapsed = max(asyncio.get_running_loop().time() - started, 1e-9)
            self._emit_dispatch_telemetry(
                job_id,
                stats.snapshot(reset_window=True),
                elapsed,
                final=False,
            )

    def _emit_dispatch_telemetry(
        self,
        job_id: str,
        snapshot: DispatchStatsSnapshot,
        window_seconds: float,
        *,
        final: bool,
    ) -> None:
        window_seconds = max(window_seconds, 1e-9)
        event = "Batch dispatch telemetry summary"
        base_tags = (
            T("event", event),
            T("job_id", job_id),
            T("log_context", "job_id"),
        )
        numeric_fields = {
            "started_qps": round(snapshot.window_started / window_seconds, 3),
            "completed_qps": round(snapshot.window_completed / window_seconds, 3),
            "failed_qps": round(snapshot.window_failed / window_seconds, 3),
            "inflight": snapshot.inflight,
            "concurrency_limit": snapshot.limit,
            "max_inflight": snapshot.max_inflight,
            "started": snapshot.started,
            "completed": snapshot.completed,
            "failed": snapshot.failed,
            "window_started": snapshot.window_started,
            "window_completed": snapshot.window_completed,
            "window_failed": snapshot.window_failed,
        }
        optional_fields = {
            "avg_latency_seconds": snapshot.avg_latency_seconds,
            "p90_latency_seconds": snapshot.p90_latency_seconds,
            "avg_queue_wait_seconds": snapshot.avg_queue_wait_seconds,
            "p90_queue_wait_seconds": snapshot.p90_queue_wait_seconds,
            "avg_qps_wait_seconds": snapshot.avg_qps_wait_seconds,
            "p90_qps_wait_seconds": snapshot.p90_qps_wait_seconds,
            "avg_send_latency_seconds": snapshot.avg_send_latency_seconds,
            "p90_send_latency_seconds": snapshot.p90_send_latency_seconds,
        }
        for metric_field, value in optional_fields.items():
            if value is not None:
                numeric_fields[metric_field] = round(value, 6)
        for metric_field, value in numeric_fields.items():
            Emitter.gauge(
                f"{metrics_names.METRIC_METADATA_BATCH_DISPATCH_TELEMETRY}.{metric_field}",
                float(value),
                *base_tags,
                T("log_field", metric_field),
            )
        Emitter.gauge(
            metrics_names.METRIC_METADATA_BATCH_DISPATCH_TELEMETRY_SUMMARY,
            1.0,
            *base_tags,
            T("final", str(final).lower()),
            T(
                "log_default_null",
                ",".join(optional_fields.keys()),
            ),
            T("flush", "true"),
        )

    async def _send_one(
        self,
        endpoint: str,
        body: Dict[str, Any],
        request_id: int,
        read_timeout: Optional[float] = None,
    ) -> tuple[Any, Optional[Exception]]:
        """Serial fallback adapter around DispatchEngine.send_one."""
        assert self._engine is not None  # guaranteed by execute_worker
        try:
            output = await self._engine.send_one(
                InferenceRequest(
                    path=endpoint,
                    payload=self._shape_payload(body),
                    ref=request_id,
                    read_timeout=read_timeout,
                )
            )
            return output, None
        except InferenceError as exc:
            logger.warning(
                f"Inference request failed: {exc}",
                request_id=request_id,
            )  # type: ignore[call-arg]
            return None, exc

    def _opt_enabled(self, job: BatchJob, opt_key: str) -> bool:
        """Parse a boolean-style batch option from job opts.

        This helper remains overridable because some backends may want custom
        truthiness or option parsing semantics.
        """
        if not job.spec.opts or opt_key not in job.spec.opts:
            return False
        value = job.spec.opts[opt_key]
        normalized = str(value).strip().lower()
        return normalized not in {"", "0", "false", "no", "off"}

    def _set_error_injector(self, job: Optional[BatchJob]) -> None:
        self._error_injector = JobDriverErrorInjector(
            job,
            progress_manager=self._progress_manager,
            raise_helpers={
                ACTION_INTERRUPT_RUNTIME: JobDriverErrorInjectionRaisedAction,
            },
        )

    def _ensure_error_injector(self, job: BatchJob) -> JobDriverErrorInjector:
        if self._error_injector.job_id != job.job_id:
            self._set_error_injector(job)
        return self._error_injector

    async def _apply_error_injector_breakpoint(
        self,
        job: BatchJob,
        breakpoint: str,
        **kwargs: Any,
    ) -> None:
        try:
            await self._error_injector.raise_for_breakpoint(
                self._context,
                job,
                breakpoint,
                **kwargs,
            )
        except JobDriverErrorInjectionRaisedAction as exc:
            await self._apply_error_injector_event(job, exc.event)

    async def _apply_error_injector_event(
        self,
        job: BatchJob,
        event: JobDriverErrorInjectionEvent,
    ) -> None:
        if event.action == ACTION_INTERRUPT_RUNTIME:
            await self._runtime.cleanup(job)
            return
        raise RuntimeError(
            f"Unexpected helper-raised error injection action {event.action} "
            f"for {event.opt_key}"
        )

    def _shape_payload(self, payload: Dict[str, Any]) -> Dict[str, Any]:
        """Adjust a request body before dispatch. Pins the request to the
        runtime's served model when one is known (single-model backends like a
        provisioned Deployment), so the input's ``model`` field can't misroute;
        identity otherwise."""
        if self._active_model_name is None:
            return payload
        shaped = dict(payload)
        shaped["model"] = self._active_model_name
        return shaped

    def _shape_output_payload(
        self, payload: Dict[str, Any], jobSpec: BatchJobSpec
    ) -> Dict[str, Any]:
        """Adjust a request body before dispatch. Pins the request to the
        runtime's served model when one is known (single-model backends like a
        provisioned Deployment), so the input's ``model`` field can't misroute;
        identity otherwise."""
        if jobSpec.model is None:
            return payload
        shaped = dict(payload)
        shaped["model"] = jobSpec.model
        return shaped

    async def _read_stored_job(
        self, job_id: str, reason: str
    ) -> Tuple[bool, Optional[BatchJob]]:
        """Read the stored job doc; return whether the read worked, and the doc."""
        try:
            return True, await storage.get_stored_batch_job(job_id)
        except Exception as e:
            logger.warning(
                "Failed to read stored job state",
                job_id=job_id,
                reason=reason,
                error=str(e),
            )  # type: ignore[call-arg]
            return False, None

    async def _adopt_if_finalized(
        self, job_id: str, stored: Optional[BatchJob], reason: str
    ) -> Optional[BatchJob]:
        """Adopt ``stored`` if another save already finalized the job."""
        if stored is None or stored.status.state != BatchJobState.FINALIZED:
            return None
        adopted = await self._progress_manager.adopt_stored_terminal_state(job_id)
        if adopted is not None:
            logger.info("Adopted stored terminal state", job_id=job_id, reason=reason)  # type: ignore[call-arg]
        return adopted

    async def _adopt_stored_terminal_state(
        self, job_id: str, reason: str
    ) -> Optional[BatchJob]:
        """Adopt the stored job doc if another save already finalized the job.

        A failed read adopts nothing, so finalize goes on as without the check.
        """
        _, stored = await self._read_stored_job(job_id, reason)
        return await self._adopt_if_finalized(job_id, stored, reason)

    async def _record_pending_cleanup(self, job_id: str) -> bool:
        """Write the job's cleanup marker, retrying like a terminal save."""
        delays = (0, *TERMINAL_SAVE_RETRY_DELAYS)
        for attempt, delay in enumerate(delays, start=1):
            await asyncio.sleep(delay)
            try:
                await storage.put_gc_marker(job_id)
                return True
            except Exception as e:
                logger.warning(
                    "Failed to record pending cleanup",
                    job_id=job_id,
                    attempt=attempt,
                    error=str(e),
                )  # type: ignore[call-arg]
        logger.error(
            "Pending cleanup not recorded; inputs are released after the terminal save",
            job_id=job_id,
        )  # type: ignore[call-arg]
        return False

    async def _release_after_commit(self, job: BatchJob, reclaimer_owned: bool) -> None:
        """Release the inputs of a finalized job that no finalizer needs.

        With a marker only the staging metadata goes now, so a late finalizer's
        re-check fails before it writes. The reclaimer releases the rest after
        the grace period. Without a marker everything goes now.
        """
        status = job.status
        try:
            if reclaimer_owned:
                await storage.release_staging_metadata(
                    status.temp_output_file_id, status.temp_error_file_id
                )
            else:
                await storage.release_job_temp_data(
                    job.job_id,
                    status.temp_output_file_id,
                    status.temp_error_file_id,
                    status.request_counts.total,
                )
        except Exception as e:
            logger.warning(
                "Failed to release job temp data after the terminal save",
                job_id=job.job_id,
                reclaimer_owned=reclaimer_owned,
                error=str(e),
            )  # type: ignore[call-arg]

    async def _save_terminal_state(self, job: BatchJob) -> BatchJob:
        """Save the terminal state, retrying while the save is unconfirmed.

        ``mark_job_done`` returns the unfinished job when ``conclude_job``
        fails, which can happen after the job doc is written. The stored state
        is read again before each retry.
        """
        synced = await self._progress_manager.mark_job_done(job)
        for delay in (*TERMINAL_SAVE_RETRY_DELAYS, None):
            if synced.status.state == BatchJobState.FINALIZED:
                return synced
            adopted = await self._adopt_stored_terminal_state(
                job.job_id, "unconfirmed_save"
            )
            if adopted is not None:
                return adopted
            if delay is None:
                break
            logger.warning(
                "Terminal save not confirmed; retrying", job_id=job.job_id, delay=delay
            )  # type: ignore[call-arg]
            await asyncio.sleep(delay)
            synced = await self._progress_manager.mark_job_done(job)
        logger.error(
            "Terminal save not confirmed; job stays finalizing until restart",
            job_id=job.job_id,
        )  # type: ignore[call-arg]
        return synced

    async def finalize_job(self, job: BatchJob) -> BatchJob:
        """Aggregate outputs (when this driver owns aggregation) and mark done.

        Assembly keeps its inputs, so a finalize that stops can run again from
        the same inputs. A marker written before the terminal save makes
        ``JobDataReclaimer`` release them once the job is finalized. Without a
        marker (no stored job doc, or the marker write failed) they are
        released right after the save. Restart recovery requires the preceding
        finalizer to have retained the staging metadata and parts for both
        uploads.
        """

        try:
            self._ensure_error_injector(job)
            adopted = await self._adopt_stored_terminal_state(job.job_id, "entry")
            if adopted is not None:
                return adopted
            try:
                job = await self._progress_manager.mark_job_finalizing(job.job_id)
                job = await storage.finalize_job_output_data(job)
                self._emit_finalization_phase_metric(
                    job,
                    finalization_started_at=job.status.finalizing_at,
                    finalization_ended_at=datetime.now(timezone.utc),
                )
                read_ok, stored = await self._read_stored_job(job.job_id, "assembled")
                adopted = await self._adopt_if_finalized(
                    job.job_id, stored, "assembled"
                )
                if adopted is not None:
                    return adopted
                if not has_output_file_ids(job):
                    # Assembly was skipped and deleted nothing, so the job
                    # keeps its data and gets no marker.
                    synced = await self._save_terminal_state(job)
                else:
                    # Without a stored doc nothing resumes the job after a
                    # restart, so its inputs are released right after the save.
                    reclaimer_owned = (
                        not read_ok or stored is not None
                    ) and await self._record_pending_cleanup(job.job_id)
                    synced = await self._save_terminal_state(job)
                    if synced.status.state == BatchJobState.FINALIZED:
                        await self._release_after_commit(job, reclaimer_owned)
            except Exception as e:
                # A finalizer that stopped earlier may have saved the job
                # while this one ran; its inputs may already be released.
                adopted = await self._adopt_stored_terminal_state(
                    job.job_id, type(e).__name__
                )
                if adopted is not None:
                    return adopted
                raise
            logger.debug("Finalized job", job_id=job.job_id)  # type: ignore[call-arg]
            self._log_completed(synced)
        except Exception as e:
            logger.error(
                "Error finalizing job output data",
                job_id=job.job_id,
                error=str(e),
            )  # type: ignore[call-arg]
            raise BatchJobError(
                BatchJobErrorCode.FINALIZING_ERROR,
                message=str(e),
            )
        finally:
            # Memory hygiene: drop the per-job accumulator now that the
            # final usage is on the status object.
            self._drop_usage_state(job.job_id)

        return synced

    def _build_response(
        self,
        custom_id: str,
        job_id: str,
        request_id: int,
        job_spec: BatchJobSpec,
        request_output: Any = None,
        error: Optional[Exception] = None,
        request_payload: Optional[Dict[str, Any]] = None,
    ) -> dict[str, Any]:
        response: dict[str, Any] = {
            "id": uuid.uuid4().hex,
            "error": None,
            "response": None,
            "custom_id": custom_id,
        }

        if error is not None:
            log_extra: Dict[str, Any] = {
                "job_id": job_id,
                "request_id": request_id,
            }
            if request_payload is not None:
                log_extra["request_payload"] = request_payload
            if isinstance(error, InferenceError):
                log_extra["error_code"] = error.code.value
                log_extra["status_code"] = error.status_code
                log_extra["response_body"] = error.response_body
            logger.error(
                f"All inference attempts failed after retries: {error}",
                **log_extra,
            )  # type: ignore[call-arg]
            response["error"] = BatchJobError(
                code=BatchJobErrorCode.INFERENCE_FAILED, message=str(error)
            )
        else:
            if isinstance(request_output, dict):
                request_output = self._shape_output_payload(request_output, job_spec)
            response["response"] = {
                "status_code": 200,
                "request_id": f"{job_id}-{request_id}",
                "body": request_output,
            }

        return response
