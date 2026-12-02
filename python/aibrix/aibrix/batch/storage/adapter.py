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

import asyncio
import hashlib
import json
import math
import time
import uuid
from typing import Any, AsyncIterator, Dict, List, Optional, Tuple, cast

from aibrix import envs
from aibrix.batch.job_entity import BatchJob, BatchJobError, BatchJobErrorCode
from aibrix.batch.job_entity.batch_job import BatchUsage
from aibrix.batch.storage.batch_metastore import (
    METASTORE_LIST_PAGE_SIZE,
    delete_metadata,
    get_metadata,
    get_metastore_type,
    is_request_done,
    is_request_locking_supported,
    list_metastore_keys,
    lock_request,
    unlock_request,
)
from aibrix.logger import init_logger
from aibrix.metadata.core import JsonProfiler
from aibrix.metadata.core.metrics import Emitter, T, metrics_names
from aibrix.storage.base import (
    LOCAL_PART_PROVIDER_MARKER,
    LOCAL_PART_PROVIDER_MARKER_VALUE,
    BaseStorage,
)

logger = init_logger(__name__)
JSON_PROFILER = JsonProfiler(purpose="batch_json")

BATCH_FINALIZE_TELEMETRY_EVENT = "Batch finalize telemetry summary"
UNREADABLE_COMPLETED_OUTPUT_PART_MESSAGE = (
    "Failed to read completed request output part during batch finalization"
)
UNREADABLE_FAILED_ERROR_PART_MESSAGE = (
    "Failed to read failed request error part during batch finalization"
)


def has_output_file_ids(job: BatchJob) -> bool:
    """Whether the job has every file id that finalize needs to assemble.

    Mirrors the check that makes ``finalize_job_output_data`` skip assembly.
    """
    status = job.status
    return None not in (
        status.output_file_id,
        status.error_file_id,
        status.temp_output_file_id,
        status.temp_error_file_id,
    )


class BatchStorageAdapter:
    """Adapter that bridges the new async storage interface with the batch storage interface.

    This adapter provides batch-specific operations while using the new
    aibrix.storage module underneath. It handles the sync/async conversion and maps
    batch-specific operations to the generic object storage interface.
    """

    def __init__(self, storage: BaseStorage):
        self.storage = storage

    def _request_lock_timeout_seconds(self, job: BatchJob) -> int:
        timeout_seconds = int(envs.INFERENCE_TASK_TIMEOUT)
        client = job.spec.aibrix.client if job.spec.aibrix else None
        request_timeout_seconds = getattr(client, "request_timeout_seconds", None)
        if request_timeout_seconds is None:
            return timeout_seconds
        return max(1, math.ceil(float(request_timeout_seconds)))

    def _emit_finalize_stage_duration(
        self,
        job_id: str,
        stage: str,
        start: float,
        **fields: int | float | str | bool | None,
    ) -> None:
        if not envs.BATCH_FINALIZE_TELEMETRY_ENABLED:
            return
        duration_ms = (time.perf_counter() - start) * 1000.0
        base_tags = (
            T("event", BATCH_FINALIZE_TELEMETRY_EVENT),
            T("job_id", job_id),
            T("stage", stage),
            T("log_context", "job_id"),
            T("log_group", job_id),
        )
        Emitter.timer(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION,
            duration_ms,
            *base_tags,
            T("log_map", "stage_duration_ms"),
            T("log_key", stage),
        )
        for field_name, field_value in fields.items():
            numeric_value = self._numeric_metric_value(field_value)
            if numeric_value is None:
                continue
            Emitter.gauge(
                metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_FIELD,
                numeric_value,
                *base_tags,
                T("log_nested_map", "stage_fields"),
                T("log_outer", stage),
                T("log_inner", field_name),
                T("field", field_name),
            )

    def _emit_finalize_stage_items(
        self,
        job_id: str,
        stage: str,
        item_name: str,
        value: int,
    ) -> None:
        if not envs.BATCH_FINALIZE_TELEMETRY_ENABLED:
            return
        Emitter.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS,
            float(value),
            T("event", BATCH_FINALIZE_TELEMETRY_EVENT),
            T("job_id", job_id),
            T("stage", stage),
            T("item", item_name),
            T("log_context", "job_id"),
            T("log_group", job_id),
            T("log_nested_map", "stage_items"),
            T("log_outer", stage),
            T("log_inner", item_name),
        )

    def _emit_finalize_job_total_duration(
        self,
        job_id: str,
        start: float,
        *,
        failed_finalize: bool,
    ) -> None:
        if not envs.BATCH_FINALIZE_TELEMETRY_ENABLED:
            return
        failed_finalize_tag = T("failed_finalize", str(failed_finalize).lower())
        Emitter.timer(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_TOTAL_DURATION,
            (time.perf_counter() - start) * 1000.0,
            T("event", BATCH_FINALIZE_TELEMETRY_EVENT),
            T("job_id", job_id),
            failed_finalize_tag,
            T("log_context", "job_id"),
            T("log_group", job_id),
            T("log_field", "job_total_duration_ms"),
        )
        Emitter.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_SUMMARY,
            1.0,
            T("event", BATCH_FINALIZE_TELEMETRY_EVENT),
            T("job_id", job_id),
            failed_finalize_tag,
            T("log_context", "job_id,failed_finalize"),
            T("log_group", job_id),
            T("flush", "true"),
        )

    def _numeric_metric_value(
        self,
        value: int | float | str | bool | None,
    ) -> float | None:
        if value is None or isinstance(value, str):
            return None
        if isinstance(value, bool):
            return 1.0 if value else 0.0
        return float(value)

    async def write_job_input_data(
        self, file_id: str, input_data_file_name: str
    ) -> None:
        """Write job input data from a file to storage.

        Reads the JSONL file and stores the entire file content
        """
        # Read the entire JSONL file
        with open(input_data_file_name, "r") as file:
            file_content = file.read()

        # Store the whole file content
        await self.storage.put_object(file_id, file_content, "application/jsonl")

        logger.info(f"Stored complete input file for {file_id}")

    async def read_job_input_info(self, job: BatchJob) -> Tuple[int, bool]:
        """Read job input info from storage.

        Args:
            job: BatchJob

        Returns:
            Tuple of total line number and input existence
        """
        try:
            await self.storage.head_object(job.spec.input_file_id)
            return 0, True
        except Exception:
            return 0, False

    async def read_job_next_input_data(
        self, job: BatchJob, start_index: int
    ) -> AsyncIterator[Dict[str, Any]]:
        """Read job input data line by line with request locking.

        Args:
            job: BatchJob
            start_index: Index of the first request to read. Blank lines
                are not requests, so they are not counted.

        Returns:
            AsyncIterator of lines that were successfully locked for processing
        """
        idx = 0
        done = 0  # Track done requests so far
        # Locking relies on TTL + set-if-not-exists, which some metastore
        # backends (e.g. the LOCAL dev/test metastore) do not support. Probe
        # once up front so we don't emit an identical "locking not supported"
        # warning for every request in the job.
        locking_supported = is_request_locking_supported()
        if not locking_supported:
            logger.info(
                "Metastore does not support request locking; "
                "processing all requests without dedup",
                job_id=job.job_id,
            )  # type:ignore[call-arg]
        # Request indices count non-blank lines, as input validation does, so
        # read from the first line and skip the requests before start_index.
        async for line in self.storage.readline_iter(job.spec.input_file_id):
            line = line.strip()
            if len(line) == 0:
                continue
            if idx < start_index:
                idx += 1
                continue

            # Try to lock this request before processing.
            lock_key = self._get_request_meta_output_key(job, idx)
            if not locking_supported:
                # Locking is unavailable on this backend; process every request
                # without dedup, preserving the previous behavior (minus the
                # per-request warning, which we already logged once above).
                locked = True
            else:
                try:
                    # Try to acquire lock with configurable expiration
                    locked = await lock_request(
                        lock_key,
                        expiration_seconds=self._request_lock_timeout_seconds(job),
                    )
                except Exception as e:
                    logger.warning(
                        "Error on locking request in the job, assuming locking not supported",
                        job_id=job.job_id,
                        line_no=idx,
                        error=e,
                    )  # type:ignore[call-arg]
                    locked = True

            if locked:
                request_data = JSON_PROFILER.profile(
                    "batch.input.json_loads",
                    json.loads,
                    line,
                )
                request_data["_request_index"] = idx  # Add index for tracking
                request_data["_done"] = done  # return done requests so far
                logger.debug(
                    "Locked and will processing request in the job",
                    job_id=job.job_id,
                    line_no=idx,
                )  # type:ignore[call-arg]
                yield request_data
            elif await is_request_done(lock_key):
                done += 1
            else:
                logger.debug(
                    "Skipping already locked request in the job",
                    job_id=job.job_id,
                    line_no=idx,
                )  # type:ignore[call-arg]

            idx += 1

    async def is_request_done(self, job: BatchJob, request_index: int) -> bool:
        """Check if a request is done.

        Args:
            job: BatchJob
            request_index: Index of the request being processed

        Returns:
            True if the request is done, False otherwise
        """
        lock_key = self._get_request_meta_output_key(job, request_index)
        return await is_request_done(lock_key)

    async def prepare_job_ouput_files(self, job: BatchJob) -> BatchJob:
        """Prepare job output and error files for batch processing.

        This method creates two separate multipart uploads:
        1. **Output file**: Stores successful request responses
        2. **Error file**: Stores failed request responses

        Both files are ALWAYS created upfront, regardless of whether errors occur.
        Workers write to the appropriate file based on request success/failure.

        File ID generation:
        - output_file_id: UUID v3 derived from job_id + "output"
        - error_file_id: UUID v3 derived from job_id + "error"
        - temp_output_file_id: Multipart upload ID for output file
        - temp_error_file_id: Multipart upload ID for error file

        Args:
            job: BatchJob object to prepare files for

        Returns:
            Updated BatchJob with file IDs populated

        Note:
            Error files will exist even if no requests fail. The file will simply
            be empty or contain no parts if all requests succeed.
        """
        if job.status.temp_output_file_id or job.status.temp_error_file_id:
            return job

        job_uuid = uuid.UUID(job.job_id)
        job.status.output_file_id, job.status.error_file_id = (
            str(uuid.uuid3(job_uuid, "output")),
            str(uuid.uuid3(job_uuid, "error")),
        )
        tasks = [
            self.storage.create_multipart_upload(
                job.status.output_file_id, "application/jsonl", small_parts=True
            ),
            self.storage.create_multipart_upload(
                job.status.error_file_id, "application/jsonl", small_parts=True
            ),
        ]
        (
            job.status.temp_output_file_id,
            job.status.temp_error_file_id,
        ) = await asyncio.gather(*tasks)

        logger.info(
            "Prepared batch job output files",
            job_id=job.job_id,
            output_file_id=job.status.output_file_id,
            error_file_id=job.status.error_file_id,
        )  # type: ignore[call-arg]

        return job

    async def write_job_output_data(
        self, job: BatchJob, request_index: int, output_data: Dict[str, Any]
    ) -> None:
        """Write job result to storage and unlock the request.

        Args:
            job: BatchJob object
            request_index: Index of the request being processed
            output_data: Single result dictionary
        """
        required_file_ids = {
            "output_file_id": job.status.output_file_id,
            "error_file_id": job.status.error_file_id,
            "temp_output_file_id": job.status.temp_output_file_id,
            "temp_error_file_id": job.status.temp_error_file_id,
        }
        missing_file_ids = [
            name for name, value in required_file_ids.items() if not value
        ]
        if missing_file_ids:
            raise RuntimeError(
                f"Batch output files are not prepared for job {job.job_id}: "
                f"missing {', '.join(missing_file_ids)}"
            )

        # output_data["error"] may be a BatchJobError when inference
        # fails (see job_driver.create_response_record). The class
        # exposes ``json_serializer`` for exactly this case; without
        # ``default=`` json.dumps raises TypeError, which would then
        # surface as the batch-level error message.
        json_str = json.dumps(output_data, default=BatchJobError.json_serializer) + "\n"
        is_error = "error" in output_data and output_data["error"] is not None
        custom_id = output_data.get("custom_id")
        result_type = "error" if is_error else "output"
        file_id = cast(
            str,
            job.status.error_file_id if is_error else job.status.output_file_id,
        )
        upload_id = cast(
            str,
            (
                job.status.temp_error_file_id
                if is_error
                else job.status.temp_output_file_id
            ),
        )
        storage_type = self.storage.get_type().value
        try:
            etag = await self.storage.upload_part(
                file_id,
                upload_id,
                request_index,
                json_str,
            )
        except Exception as e:
            logger.error(
                "Failed to persist batch request result",
                job_id=job.job_id,
                request_index=request_index,
                custom_id=custom_id,
                stage="output_storage_upload",
                result_type=result_type,
                storage_type=storage_type,
                file_id=file_id,
                upload_id=upload_id,
                exception_type=type(e).__name__,
                exception_repr=repr(e),
                exc_info=True,
            )  # type: ignore[call-arg]
            raise

        # Unlock the request by setting completion status.
        unlock_key = self._get_request_meta_output_key(job, request_index)
        completion_status = self._get_request_meta_output_val(is_error, etag, custom_id)
        try:
            metastore_type = get_metastore_type().value
        except Exception:
            metastore_type = "unknown"
        try:
            await unlock_request(unlock_key, completion_status)
        except Exception as e:
            logger.error(
                "Failed to persist batch request result",
                job_id=job.job_id,
                request_index=request_index,
                custom_id=custom_id,
                stage="completion_metastore_write",
                result_type=result_type,
                metastore_type=metastore_type,
                metastore_key=unlock_key,
                exception_type=type(e).__name__,
                exception_repr=repr(e),
                exc_info=True,
            )  # type: ignore[call-arg]
            raise

        logger.debug(
            f"Stored result for job {job.job_id} request {request_index}, status: {completion_status}"
        )

    async def finalize_job_output_data(self, job: BatchJob) -> BatchJob:
        authoritative_total = job.status.request_counts.total
        if (
            job.status.output_file_id is None
            or job.status.error_file_id is None
            or job.status.temp_output_file_id is None
            or job.status.temp_error_file_id is None
        ):
            # Skipping aggregation leaves the job with no output file, yet the
            # caller still marks it done -- so this path is indistinguishable
            # from a clean finish unless it says so here.
            logger.error(
                "Skipping output aggregation: job is missing output file ids",
                job_id=job.job_id,
                output_file_id=job.status.output_file_id,
                error_file_id=job.status.error_file_id,
                temp_output_file_id=job.status.temp_output_file_id,
                temp_error_file_id=job.status.temp_error_file_id,
            )  # type: ignore[call-arg]
            return job

        total_start = time.perf_counter()
        prefix = self._get_request_meta_output_key(job, None)
        output: List[Dict[str, str | int]] = []
        error: List[Dict[str, str | int]] = []
        completed = 0
        failed = 0
        valid_keys: List[str] = []
        launched = 0
        max_index = -1
        continuation_token = None
        # Requests dropped from both the assembled output and the recomputed
        # counts below: ``missing`` lost its metastore key entirely, ``pending``
        # still holds the lock value instead of a result etag.
        missing_keys = 0
        pending_keys = 0

        total_emitted = False
        try:
            while True:
                # 1. Get keys
                stage_start = time.perf_counter()
                keys, continuation_token = await list_metastore_keys(
                    prefix,
                    delimiter="/",
                    limit=METASTORE_LIST_PAGE_SIZE,
                    continuation_token=continuation_token,
                )
                self._emit_finalize_stage_duration(
                    job.job_id,
                    "list_metastore_keys",
                    stage_start,
                    key_count=len(keys),
                    has_continuation_token=continuation_token is not None,
                )
                self._emit_finalize_stage_items(
                    job.job_id,
                    "list_metastore_keys",
                    "keys",
                    len(keys),
                )

                logger.debug(
                    "Metastore key batch found during job finalizing",
                    job_id=job.job_id,
                    prefix=prefix,
                    key_count=len(keys),
                    continuation_token=continuation_token,
                )  # type: ignore[call-arg]

                # 2. Extract indices from keys and determine maximum index for total count
                indexed_keys: List[Tuple[int, str]] = []
                for key in keys:
                    try:
                        idx = int(key[len(prefix) :])
                        indexed_keys.append((idx, key))
                    except ValueError:
                        logger.warning(
                            "Invalid key format found in metastore",
                            key=key,
                            job_id=job.job_id,
                        )  # type: ignore[call-arg]

                if indexed_keys:
                    indexed_keys.sort(key=lambda item: item[0])
                    launched += len(indexed_keys)
                    max_index = max(max_index, indexed_keys[-1][0])

                    stage_start = time.perf_counter()
                    etag_results = await asyncio.gather(
                        *[get_metadata(key) for _, key in indexed_keys]
                    )
                    self._emit_finalize_stage_duration(
                        job.job_id,
                        "get_metastore_values",
                        stage_start,
                        key_count=len(indexed_keys),
                    )
                    self._emit_finalize_stage_items(
                        job.job_id,
                        "get_metastore_values",
                        "keys",
                        len(indexed_keys),
                    )

                    # 3. Calculate actual counts based on metastore keys
                    stage_start = time.perf_counter()
                    for (idx, key), (meta_val, exist) in zip(
                        indexed_keys, etag_results
                    ):
                        if not exist:
                            missing_keys += 1
                            continue

                        etag, is_error, custom_id = self._parse_request_meta_output_val(
                            meta_val
                        )
                        if etag == "":
                            pending_keys += 1
                            continue

                        valid_keys.append(key)
                        val: Dict[str, str | int] = {"etag": etag, "part_number": idx}
                        if custom_id is not None:
                            val["custom_id"] = custom_id

                        if is_error:
                            error.append(val)
                            failed += 1
                        else:
                            output.append(val)
                            completed += 1
                    self._emit_finalize_stage_duration(
                        job.job_id,
                        "assemble_parts",
                        stage_start,
                        key_count=len(indexed_keys),
                        output_parts=len(output),
                        error_parts=len(error),
                        valid_key_count=len(valid_keys),
                        missing_keys=missing_keys,
                        pending_keys=pending_keys,
                    )

                if continuation_token is None:
                    break

            metastore_total = max_index + 1 if launched > 0 else 0
            total = max(authoritative_total, metastore_total)

            logger.info(
                "Finalizing job output data using metastore keys",
                job_id=job.job_id,
                launched=launched,
                total=total,
                metastore_total=metastore_total,
                authoritative_total=authoritative_total,
                missing_keys=missing_keys,
                pending_keys=pending_keys,
            )  # type: ignore[call-arg]

            if missing_keys or pending_keys:
                # These requests are absent from the assembled output file and from
                # the counts written below, so total will exceed completed + failed.
                logger.warning(
                    "Dropped requests while assembling job output",
                    job_id=job.job_id,
                    missing_keys=missing_keys,
                    pending_keys=pending_keys,
                    total=total,
                    completed=completed,
                    failed=failed,
                )  # type: ignore[call-arg]

            # Aggregate results sequentially: parallel completes hammer
            # MinIO bucket-level locks under small_parts mode (each complete
            # does N list/delete/put_object calls under .multipart/).
            stage_start = time.perf_counter()
            failed_output_parts = await self.storage.complete_multipart_upload(
                job.status.output_file_id,
                job.status.temp_output_file_id,
                output,
                tolerate_part_get_error=True,
                release_staging=False,
            )
            failed_output_parts = failed_output_parts or []
            self._emit_finalize_stage_duration(
                job.job_id,
                "complete_output_upload",
                stage_start,
                output_parts=len(output),
                failed_output_part_count=len(failed_output_parts),
            )
            self._emit_finalize_stage_items(
                job.job_id,
                "complete_output_upload",
                "output_parts",
                len(output),
            )
            self._emit_finalize_stage_items(
                job.job_id,
                "complete_output_upload",
                "failed_output_parts",
                len(failed_output_parts),
            )
            rerouted_output_parts: List[Dict[str, str | int]] = []
            if failed_output_parts:
                rerouted_output_parts, skipped_rerouted_parts = (
                    self._filter_rerouted_output_parts(error, failed_output_parts)
                )
                stage_start = time.perf_counter()
                synthesized_error_parts = self._synthesize_unreadable_error_parts(
                    rerouted_output_parts,
                    message=UNREADABLE_COMPLETED_OUTPUT_PART_MESSAGE,
                )
                error, inserted_rerouted_parts, duplicate_rerouted_parts = (
                    self._merge_error_parts_by_part_number(
                        error, synthesized_error_parts
                    )
                )
                self._emit_finalize_stage_duration(
                    job.job_id,
                    "assemble_parts",
                    stage_start,
                    rerouted_output_part_count=len(rerouted_output_parts),
                    inserted_rerouted_part_count=inserted_rerouted_parts,
                    duplicate_rerouted_part_count=duplicate_rerouted_parts,
                    skipped_rerouted_part_count=skipped_rerouted_parts,
                )
                completed -= inserted_rerouted_parts
                failed += inserted_rerouted_parts
                logger.warning(
                    "Synthesizing error records for unreadable output parts",
                    job_id=job.job_id,
                    failed_output_part_count=len(rerouted_output_parts),
                    skipped_rerouted_part_count=skipped_rerouted_parts,
                    inserted_rerouted_part_count=inserted_rerouted_parts,
                    duplicate_rerouted_part_count=duplicate_rerouted_parts,
                    completed=completed,
                    failed=failed,
                )  # type: ignore[call-arg]

            # 4. Update job object with calculated request counts if they differ.
            # Preserve the validated input total when it is larger, but allow
            # metastore truth to grow a stale lower total after restart recovery.
            if (
                job.status.request_counts.total != total
                or job.status.request_counts.launched != launched
                or job.status.request_counts.completed != completed
                or job.status.request_counts.failed != failed
            ):
                logger.info(
                    "Updating job request counts based on metastore data",
                    job_id=job.job_id,
                    old_total=job.status.request_counts.total,
                    new_total=total,
                    old_launched=job.status.request_counts.launched,
                    new_launched=launched,
                    old_completed=job.status.request_counts.completed,
                    new_completed=completed,
                    old_failed=job.status.request_counts.failed,
                    new_failed=failed,
                )  # type: ignore[call-arg]

                if total > job.status.request_counts.total:
                    job.status.request_counts.total = total
                job.status.request_counts.launched = launched
                job.status.request_counts.completed = completed
                job.status.request_counts.failed = failed

            async def provide_local_error_part(
                part: Dict[str, str | int],
            ) -> bytes | None:
                if (
                    part.get(LOCAL_PART_PROVIDER_MARKER)
                    == LOCAL_PART_PROVIDER_MARKER_VALUE
                ):
                    return self._build_unreadable_error_part_body(
                        part,
                        message=UNREADABLE_COMPLETED_OUTPUT_PART_MESSAGE,
                    )
                return self._build_unreadable_error_part_body(
                    part,
                    message=UNREADABLE_FAILED_ERROR_PART_MESSAGE,
                )

            # The local provider is consulted only for parts carrying
            # LOCAL_PART_PROVIDER_MARKER=LOCAL_PART_PROVIDER_MARKER_VALUE for the
            # local-only rerouted output records. During tolerant reads, BaseStorage2
            # also asks the provider for an unmarked error part if its staged object
            # cannot be loaded, so unreadable original error records are synthesized
            # in the same pass instead of requiring a second completion attempt.
            stage_start = time.perf_counter()
            unexpected_failed_error_parts = (
                await self.storage.complete_multipart_upload(
                    job.status.error_file_id,
                    job.status.temp_error_file_id,
                    error,
                    tolerate_part_get_error=True,
                    local_part_provider=provide_local_error_part,
                    release_staging=False,
                )
            )
            unexpected_failed_error_parts = unexpected_failed_error_parts or []
            self._emit_finalize_stage_duration(
                job.job_id,
                "complete_error_upload",
                stage_start,
                error_parts=len(error),
                unexpected_failed_error_part_count=len(unexpected_failed_error_parts),
            )
            self._emit_finalize_stage_items(
                job.job_id,
                "complete_error_upload",
                "error_parts",
                len(error),
            )
            self._emit_finalize_stage_items(
                job.job_id,
                "complete_error_upload",
                "unexpected_failed_error_parts",
                len(unexpected_failed_error_parts),
            )
            if unexpected_failed_error_parts:
                raise RuntimeError(
                    "Error-file completion unexpectedly returned unreadable parts "
                    "after local fallback was enabled"
                )
            # Staging is kept until the job is finalized; see
            # release_job_temp_data().

            # Sum usage from the assembled output file.
            stage_start = time.perf_counter()
            job.status.usage = await self._sum_usage_from_output(
                job.status.output_file_id
            )
            self._emit_finalize_stage_duration(
                job.job_id,
                "sum_usage_output",
                stage_start,
                input_tokens=job.status.usage.input_tokens,
                output_tokens=job.status.usage.output_tokens,
                total_tokens=job.status.usage.total_tokens,
            )
            if rerouted_output_parts:
                stage_start = time.perf_counter()
                self._merge_usage(
                    job.status.usage,
                    await self._sum_usage_from_output(job.status.error_file_id),
                )
                self._emit_finalize_stage_duration(
                    job.job_id,
                    "sum_usage_error",
                    stage_start,
                    input_tokens=job.status.usage.input_tokens,
                    output_tokens=job.status.usage.output_tokens,
                    total_tokens=job.status.usage.total_tokens,
                )

            # Done keys are kept until the job is finalized; see
            # release_job_temp_data().
            self._emit_finalize_stage_duration(
                job.job_id,
                "total",
                total_start,
                launched=launched,
                completed=completed,
                failed=failed,
                total=total,
                missing_keys=missing_keys,
                pending_keys=pending_keys,
                failed_finalize=False,
            )
            self._emit_finalize_job_total_duration(
                job.job_id,
                total_start,
                failed_finalize=False,
            )
            total_emitted = True
            return job
        except Exception:
            if not total_emitted:
                metastore_total = max_index + 1 if launched > 0 else 0
                self._emit_finalize_stage_duration(
                    job.job_id,
                    "total",
                    total_start,
                    launched=launched,
                    completed=completed,
                    failed=failed,
                    total=max(authoritative_total, metastore_total),
                    missing_keys=missing_keys,
                    pending_keys=pending_keys,
                    failed_finalize=True,
                )
                self._emit_finalize_job_total_duration(
                    job.job_id,
                    total_start,
                    failed_finalize=True,
                )
            raise

    async def release_job_temp_data(
        self,
        job_id: str,
        temp_output_file_id: Optional[str],
        temp_error_file_id: Optional[str],
        index_end: int,
    ) -> None:
        """Delete a finalized job's assembly inputs. Idempotent.

        The staging metadata objects go first: a finalizer that is still
        assembling checks for them before each final write, so it fails instead
        of writing a partial file. Then the staged parts, then the done keys by
        index range, so nothing has to be listed. Raises if a staging prefix is
        not empty at the end, so the caller keeps its marker and retries.
        """
        upload_ids = [u for u in (temp_output_file_id, temp_error_file_id) if u]
        await self.release_staging_metadata(temp_output_file_id, temp_error_file_id)
        for upload_id in upload_ids:
            await self.storage.delete_staged_parts(upload_id)
        prefix = self._request_meta_output_prefix(job_id)
        for start in range(0, index_end, METASTORE_LIST_PAGE_SIZE):
            end = min(start + METASTORE_LIST_PAGE_SIZE, index_end)
            await asyncio.gather(
                *[delete_metadata(f"{prefix}{idx}") for idx in range(start, end)]
            )
        for upload_id in upload_ids:
            if await self.storage.has_staged_objects(upload_id):
                raise RuntimeError(
                    f"Staging prefix of upload {upload_id} is not empty after release"
                )

    async def release_staging_metadata(
        self,
        temp_output_file_id: Optional[str],
        temp_error_file_id: Optional[str],
    ) -> None:
        """Delete only the staging metadata objects of a job's two uploads.

        A finalizer checks for them before each final write, so once they are
        gone it fails instead of rewriting a file. Idempotent.
        """
        for upload_id in (temp_output_file_id, temp_error_file_id):
            if upload_id:
                await self.storage.delete_staging_metadata(upload_id)

    async def _sum_usage_from_output(self, output_file_id: str) -> BatchUsage:
        """Read the merged output JSONL and sum the per-line usage.

        Returns a zero BatchUsage if the output is empty or no line
        carries usage (e.g. rerank batches). Tolerates malformed lines:
        skips JSON-decode failures rather than aborting finalize.
        """
        usage = BatchUsage()
        try:
            async for line in self.storage.readline_iter(output_file_id):
                if isinstance(line, bytes):
                    line = line.decode("utf-8", errors="replace")
                line = line.strip()
                if not line:
                    continue
                try:
                    obj = json.loads(line)
                    response = obj.get("response")
                    if not isinstance(response, dict):
                        continue
                    body = response.get("body")
                    if not isinstance(body, dict):
                        continue
                    raw = body.get("usage")
                    if not isinstance(raw, dict):
                        continue
                    # OpenAI-flavored usage uses prompt/completion;
                    # AIBrix's BatchUsage stores input/output. Map both.
                    usage.input_tokens += int(
                        raw.get("input_tokens") or raw.get("prompt_tokens") or 0
                    )
                    usage.output_tokens += int(
                        raw.get("output_tokens") or raw.get("completion_tokens") or 0
                    )
                    usage.total_tokens += int(raw.get("total_tokens") or 0)
                    prompt_details = raw.get("prompt_tokens_details")
                    if isinstance(prompt_details, dict):
                        usage.input_tokens_details.cached_tokens += int(
                            prompt_details.get("cached_tokens") or 0
                        )
                    completion_details = raw.get("completion_tokens_details")
                    if isinstance(completion_details, dict):
                        usage.output_tokens_details.reasoning_tokens += int(
                            completion_details.get("reasoning_tokens") or 0
                        )
                except (json.JSONDecodeError, ValueError, TypeError, AttributeError):
                    # Skip malformed lines / unexpected nested types
                    # rather than aborting finalize.
                    continue
        except FileNotFoundError:
            return usage
        return usage

    async def read_job_output_data(self, file_id: str) -> List[Dict[str, Any]]:
        """Read job results output from storage.

        Args:
            file_id: File identifier

        Returns:
            List of result dictionaries
        """
        request_results = []

        async for line in self.storage.readline_iter(file_id):
            json_obj = json.loads(line)
            request_results.append(json_obj)

        logger.info(f"Loaded complete output file for {file_id}")

        return request_results

    async def delete_job_data(self, file_id: str) -> None:
        """Delete all data for the given job ID (both input and output)."""
        # List all objects with the job prefix
        try:
            await self.storage.delete_object(file_id)

            logger.info(f"Deleted file {file_id}")
        except Exception as e:
            logger.error(f"Failed to delete data for job {file_id}: {e}")

    @staticmethod
    def _request_meta_output_prefix(job_id: str) -> str:
        return f"batch:{job_id}:done/"

    def _get_request_meta_output_key(self, job: BatchJob, idx: Optional[int]) -> str:
        prefix = self._request_meta_output_prefix(job.job_id)
        if idx is None:
            return prefix
        return f"{prefix}{idx}"

    def _get_request_meta_output_val(
        self,
        is_error: bool,
        etag: str,
        custom_id: Optional[str] = None,
    ) -> str:
        payload: Dict[str, str] = {
            "result": "error" if is_error else "output",
            "etag": etag,
        }
        if custom_id:
            payload["custom_id"] = custom_id
        return json.dumps(payload, separators=(",", ":"))

    def _parse_request_meta_output_val(
        self, meta_val: str
    ) -> Tuple[str, bool, Optional[str]]:
        """valid output can be:
        1. {"result":"output","etag":"...","custom_id":"..."}
        2. output:[etag]
        3. error:[etag]
        4. processing
        """
        try:
            parsed = json.loads(meta_val)
        except Exception:
            parsed = None

        if isinstance(parsed, dict):
            result = parsed.get("result")
            etag = parsed.get("etag")
            custom_id = parsed.get("custom_id")
            if isinstance(result, str) and isinstance(etag, str):
                return (
                    etag,
                    result == "error",
                    (custom_id if isinstance(custom_id, str) else None),
                )

        status = meta_val.split(":", 1)
        if len(status) == 2:
            is_error, etag = status
            return etag, is_error == "error", None
        else:
            return "", False, None

    def _merge_usage(self, target: BatchUsage, source: BatchUsage) -> None:
        target.input_tokens += source.input_tokens
        target.output_tokens += source.output_tokens
        target.total_tokens += source.total_tokens
        target.input_tokens_details.cached_tokens += (
            source.input_tokens_details.cached_tokens
        )
        target.output_tokens_details.reasoning_tokens += (
            source.output_tokens_details.reasoning_tokens
        )

    def _merge_error_parts_by_part_number(
        self,
        existing_error_parts: List[Dict[str, str | int]],
        rerouted_error_parts: List[Dict[str, str | int]],
    ) -> Tuple[List[Dict[str, str | int]], int, int]:
        merged_by_part_number: Dict[int, Dict[str, str | int]] = {
            int(part["part_number"]): dict(part) for part in existing_error_parts
        }
        inserted = 0
        duplicates = 0

        for part in rerouted_error_parts:
            part_number = int(part["part_number"])
            if part_number in merged_by_part_number:
                duplicates += 1
                continue
            merged_by_part_number[part_number] = dict(part)
            inserted += 1

        merged_parts = [
            merged_by_part_number[part_number]
            for part_number in sorted(merged_by_part_number)
        ]
        return merged_parts, inserted, duplicates

    def _filter_rerouted_output_parts(
        self,
        existing_error_parts: List[Dict[str, str | int]],
        candidate_rerouted_parts: List[Dict[str, str | int]],
    ) -> Tuple[List[Dict[str, str | int]], int]:
        existing_part_numbers = {
            int(part["part_number"]) for part in existing_error_parts
        }
        filtered_parts: List[Dict[str, str | int]] = []
        seen_part_numbers: set[int] = set()
        skipped_parts = 0

        for part in sorted(
            candidate_rerouted_parts, key=lambda item: int(item["part_number"])
        ):
            part_number = int(part["part_number"])
            if part_number in existing_part_numbers or part_number in seen_part_numbers:
                skipped_parts += 1
                continue
            filtered_parts.append(dict(part))
            seen_part_numbers.add(part_number)

        return filtered_parts, skipped_parts

    def _build_unreadable_error_part_body(
        self,
        part: Dict[str, str | int],
        *,
        message: str,
    ) -> bytes:
        part_number = int(part["part_number"])
        custom_id = part.get("custom_id")
        if not isinstance(custom_id, str) or not custom_id:
            custom_id = f"request-{part_number}"

        error_record = {
            "id": f"unreadable-{part_number}",
            "error": BatchJobError(
                code=BatchJobErrorCode.INTERNAL_ERROR,
                message=message,
                line=part_number,
            ),
            "response": None,
            "custom_id": custom_id,
        }
        return (
            json.dumps(error_record, default=BatchJobError.json_serializer) + "\n"
        ).encode("utf-8")

    def _synthesize_unreadable_error_parts(
        self,
        unreadable_parts: List[Dict[str, str | int]],
        *,
        message: str,
    ) -> List[Dict[str, str | int]]:
        synthesized_error_parts: List[Dict[str, str | int]] = []

        for part in unreadable_parts:
            part_number = int(part["part_number"])
            custom_id = part.get("custom_id")
            if not isinstance(custom_id, str) or not custom_id:
                custom_id = f"request-{part_number}"

            error_body = self._build_unreadable_error_part_body(
                part,
                message=message,
            )
            etag = hashlib.md5(error_body).hexdigest()
            synthesized_error_parts.append(
                {
                    "etag": etag,
                    "part_number": part_number,
                    "custom_id": custom_id,
                    # Mark this synthesized part as local-only so error-file
                    # completion consumes the in-memory body instead of trying
                    # to fetch a staged part object that was never uploaded.
                    LOCAL_PART_PROVIDER_MARKER: LOCAL_PART_PROVIDER_MARKER_VALUE,
                }
            )

        return synthesized_error_parts
