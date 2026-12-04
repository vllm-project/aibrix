#!/usr/bin/env python3
# Copyright 2024 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""One-time maintenance CLI for metastore and batch intermediate cleanup."""

from __future__ import annotations

import argparse
import asyncio
import hashlib
import inspect
import json
import os
import signal
from collections import Counter
from contextlib import suppress
from dataclasses import asdict, dataclass
from pathlib import Path
from typing import Any, Iterable, Optional, Sequence, TypedDict

from aibrix import envs
from aibrix.batch.storage import batch_metastore
from aibrix.batch.storage.batch_metastore import (
    METASTORE_LIST_PAGE_SIZE,
    initialize_batch_metastore,
    list_batch_jobs,
    list_metastore_all_keys,
)
from aibrix.client.redis import AsyncRedis
from aibrix.logger import init_logger
from aibrix.metadata.setting import settings
from aibrix.storage import BaseStorage, StorageType, create_storage

TIMESTAMPS_ALL_KEY = "timestamps:all"
STORAGE_VERSION_KEY = "storage:version"
INTERNAL_KEY_PREFIXES = ("timestamps:",)
INTERNAL_KEY_SUFFIXES = (":index",)
DONE_KEY_PREFIX_TEMPLATE = "batch:{job_id}:done/"
STATUS_COPIES_PREFIX_TEMPLATE = "batchstatus_copies:{job_id}/"
MULTIPART_PREFIX_TEMPLATE = ".multipart/{upload_id}/"
METASTORE_DELETE_CHUNK_SIZE = 100
STORAGE_DELETE_CHUNK_SIZE = 100
CHECKPOINT_SCHEMA_VERSION = 1
CHECKPOINT_FILE_NAME = ".aibrix_cleanup_timestamps_all.checkpoint.json"
LEAKS_FILE_NAME = ".aibrix_cleanup_timestamps_all.leaks.jsonl"
COMPLETED_JOBS_FILE_NAME = ".aibrix_cleanup_timestamps_all.completed_jobs.jsonl"

logger = init_logger(__name__)


@dataclass(frozen=True)
class LeakRecord:
    storage_key: str
    logical_key: str
    reason: str


@dataclass(frozen=True)
class CleanupStats:
    original_members: int
    scanned_members: int
    leaked_members: int
    removed_members: int
    leaked_by_reason: Counter[str]
    samples: list[LeakRecord]


@dataclass(frozen=True)
class FinalizedJobCleanupPlan:
    job_id: str
    status_copy_prefix: str
    done_prefix: str
    multipart_prefixes: tuple[str, ...]


@dataclass(frozen=True)
class FinalizedJobCleanupStats:
    scanned_jobs: int
    finalized_jobs: int
    metastore_keys_found: int
    metastore_keys_removed: int
    multipart_objects_found: int
    multipart_objects_removed: int
    timestamps_all_candidate_keys: frozenset[str]
    sample_jobs: list[str]


class FinalizedJobCleanupResult(TypedDict):
    metastore_keys_found: int
    metastore_keys_removed: int
    multipart_objects_found: int
    multipart_objects_removed: int
    timestamps_all_candidate_keys: set[str]


@dataclass
class CleanupCheckpoint:
    schema_version: int = CHECKPOINT_SCHEMA_VERSION
    config_fingerprint: str = ""
    timestamps_scan_cursor: int = 0
    timestamps_scan_complete: bool = False
    timestamps_scanned_members: int = 0
    timestamps_leaked_members: int = 0
    timestamps_candidates_written: int = 0
    timestamps_candidates_applied: int = 0
    timestamps_removed_members: int = 0
    timestamps_apply_complete: bool = False
    finalized_jobs_completed: int = 0
    finalized_metastore_keys_removed: int = 0
    finalized_multipart_objects_removed: int = 0
    current_job: Optional[dict[str, Any]] = None


@dataclass
class StopController:
    signal_name: Optional[str] = None

    @property
    def stop_requested(self) -> bool:
        return self.signal_name is not None

    def request_stop(self, signal_name: str) -> None:
        if self.signal_name is not None:
            return
        self.signal_name = signal_name
        logger.warning("Cleanup interruption requested", signal=signal_name)


class InterruptedCleanup(RuntimeError):
    pass


class CheckpointStore:
    def __init__(self, directory: Path, config_fingerprint: str):
        self.directory = directory
        self.config_fingerprint = config_fingerprint
        self.checkpoint_path = directory / CHECKPOINT_FILE_NAME
        self.leaks_path = directory / LEAKS_FILE_NAME
        self.completed_jobs_path = directory / COMPLETED_JOBS_FILE_NAME

    def load(self) -> tuple[CleanupCheckpoint, bool]:
        if not self.checkpoint_path.exists():
            return CleanupCheckpoint(config_fingerprint=self.config_fingerprint), False

        payload = json.loads(self.checkpoint_path.read_text(encoding="utf-8"))
        checkpoint = CleanupCheckpoint(**payload)
        if checkpoint.schema_version != CHECKPOINT_SCHEMA_VERSION:
            raise RuntimeError(
                f"Unsupported checkpoint schema {checkpoint.schema_version}; "
                f"delete {self.checkpoint_path} and rerun."
            )
        if checkpoint.config_fingerprint != self.config_fingerprint:
            raise RuntimeError(
                "Checkpoint configuration does not match the current environment; "
                f"delete {self.checkpoint_path}, {self.leaks_path}, and "
                f"{self.completed_jobs_path} before rerunning."
            )
        return checkpoint, True

    def save(self, checkpoint: CleanupCheckpoint) -> None:
        self.directory.mkdir(parents=True, exist_ok=True)
        self._atomic_write_json(self.checkpoint_path, asdict(checkpoint))

    def append_leak_records(self, leak_records: Sequence["LeakRecord"]) -> None:
        if not leak_records:
            return
        self.directory.mkdir(parents=True, exist_ok=True)
        with self.leaks_path.open("a", encoding="utf-8") as handle:
            for record in leak_records:
                handle.write(json.dumps(asdict(record), sort_keys=True))
                handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())

    def iter_leak_record_batches(
        self,
        *,
        start_offset: int,
        batch_size: int,
    ) -> Iterable[list["LeakRecord"]]:
        if not self.leaks_path.exists():
            return
        batch: list[LeakRecord] = []
        offset = 0
        with self.leaks_path.open("r", encoding="utf-8") as handle:
            for line in handle:
                record = self._load_json_line(line, self.leaks_path)
                if record is None:
                    continue
                if offset < start_offset:
                    offset += 1
                    continue
                batch.append(LeakRecord(**record))
                offset += 1
                if len(batch) >= batch_size:
                    yield batch
                    batch = []
        if batch:
            yield batch

    def append_completed_job(self, job_id: str) -> None:
        self.directory.mkdir(parents=True, exist_ok=True)
        with self.completed_jobs_path.open("a", encoding="utf-8") as handle:
            handle.write(json.dumps({"job_id": job_id}, sort_keys=True))
            handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())

    def load_completed_jobs(self) -> set[str]:
        if not self.completed_jobs_path.exists():
            return set()
        completed_jobs: set[str] = set()
        with self.completed_jobs_path.open("r", encoding="utf-8") as handle:
            for line in handle:
                record = self._load_json_line(line, self.completed_jobs_path)
                if record is None:
                    continue
                job_id = record.get("job_id")
                if isinstance(job_id, str) and job_id:
                    completed_jobs.add(job_id)
        return completed_jobs

    def clear(self) -> None:
        for path in (
            self.checkpoint_path,
            self.leaks_path,
            self.completed_jobs_path,
        ):
            with suppress(FileNotFoundError):
                path.unlink()

    def _atomic_write_json(self, path: Path, payload: dict[str, Any]) -> None:
        temp_path = path.with_suffix(f"{path.suffix}.tmp")
        temp_path.write_text(
            json.dumps(payload, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        temp_path.replace(path)

    def _load_json_line(
        self, raw_line: str, source_path: Path
    ) -> Optional[dict[str, Any]]:
        line = raw_line.strip()
        if not line:
            return None
        try:
            return json.loads(line)
        except json.JSONDecodeError:
            logger.warning(
                "Ignoring incomplete checkpoint record",
                checkpoint_file=str(source_path),
            )
            return None


def _prefixed_key(key: str) -> str:
    global_prefix = (envs.DB_REDIS_PREFIX or "").strip()
    if not global_prefix:
        return key
    return f"{global_prefix}:{key}"


def _strip_prefixed_key(key: str) -> str:
    global_prefix = (envs.DB_REDIS_PREFIX or "").strip()
    if not global_prefix:
        return key
    expected_prefix = f"{global_prefix}:"
    if key.startswith(expected_prefix):
        return key[len(expected_prefix) :]
    return key


def classify_timestamps_all_member(
    logical_key: str,
    *,
    payload_exists: bool,
) -> Optional[str]:
    """Return the leak reason if a ``timestamps:all`` member should be removed."""
    if logical_key == STORAGE_VERSION_KEY:
        return "internal_storage_version"
    if logical_key.startswith(INTERNAL_KEY_PREFIXES):
        return "internal_timestamp_index"
    if logical_key.endswith(INTERNAL_KEY_SUFFIXES):
        return "internal_parent_index"
    if payload_exists:
        return None
    return "missing_payload"


def _decode_storage_key(raw_member: Any) -> str:
    if isinstance(raw_member, bytes):
        return raw_member.decode("utf-8")
    return str(raw_member)


async def _lookup_exists(
    redis_client: AsyncRedis, storage_keys: Sequence[str]
) -> list[bool]:
    pipeline = redis_client.pipeline(transaction=False)
    for storage_key in storage_keys:
        pipeline.exists(storage_key)
    raw_results = await pipeline.execute()
    return [bool(result) for result in raw_results]


def _chunked(items: Sequence[str], size: int) -> Iterable[Sequence[str]]:
    for offset in range(0, len(items), size):
        yield items[offset : offset + size]


async def _close_storage_if_supported(storage: Any) -> None:
    close_method = getattr(storage, "close", None)
    if callable(close_method):
        close_result = close_method()
        if inspect.isawaitable(close_result):
            await close_result


def _build_config_fingerprint() -> str:
    payload = {
        "db_redis_prefix": envs.DB_REDIS_PREFIX,
        "metastore_type": settings.METASTORE_TYPE.value,
        "storage_type": settings.STORAGE_TYPE.value,
        "storage_local_path": getattr(settings, "STORAGE_LOCAL_PATH", None),
        "storage_s3_bucket": getattr(settings, "STORAGE_S3_BUCKET", None),
        "storage_tos_bucket": getattr(settings, "STORAGE_TOS_BUCKET", None),
    }
    return hashlib.sha256(
        json.dumps(payload, sort_keys=True, default=str).encode("utf-8")
    ).hexdigest()


def _build_checkpoint_store() -> CheckpointStore:
    return CheckpointStore(Path.cwd(), _build_config_fingerprint())


def _raise_if_stop_requested(
    stop_controller: StopController,
    *,
    stage: str,
    checkpoint_store: CheckpointStore,
) -> None:
    if not stop_controller.stop_requested:
        return
    raise InterruptedCleanup(
        f"Interrupted by {stop_controller.signal_name} during {stage}. "
        f"Resume by rerunning in {checkpoint_store.directory}."
    )


def _serialize_plan(plan: FinalizedJobCleanupPlan) -> dict[str, Any]:
    return {
        "job_id": plan.job_id,
        "status_copy_prefix": plan.status_copy_prefix,
        "done_prefix": plan.done_prefix,
        "multipart_prefixes": list(plan.multipart_prefixes),
        "metastore_done": False,
        "multipart_done": False,
    }


def _deserialize_plan(raw_plan: dict[str, Any]) -> FinalizedJobCleanupPlan:
    return FinalizedJobCleanupPlan(
        job_id=str(raw_plan["job_id"]),
        status_copy_prefix=str(raw_plan["status_copy_prefix"]),
        done_prefix=str(raw_plan["done_prefix"]),
        multipart_prefixes=tuple(raw_plan.get("multipart_prefixes", [])),
    )


def _format_ratio(numerator: int, denominator: int) -> str:
    if denominator <= 0:
        return "0.00%"
    return f"{(numerator / denominator) * 100:.2f}%"


async def clear_leaked_timestamps_all_entries(
    *,
    batch_size: int,
    sample_limit: int,
    apply_changes: bool,
    redis_client: AsyncRedis,
    checkpoint_store: CheckpointStore,
    checkpoint: CleanupCheckpoint,
    stop_controller: StopController,
) -> CleanupStats:
    timestamps_all_key = _prefixed_key(TIMESTAMPS_ALL_KEY)
    if not await redis_client.exists(timestamps_all_key):
        checkpoint.timestamps_scan_complete = True
        checkpoint.timestamps_apply_complete = True
        checkpoint.timestamps_scan_cursor = 0
        checkpoint_store.save(checkpoint)
        return CleanupStats(
            original_members=0,
            scanned_members=0,
            leaked_members=0,
            removed_members=0,
            leaked_by_reason=Counter(),
            samples=[],
        )
    original_members = int(await redis_client.zcard(timestamps_all_key))

    logger.info(
        "Starting timestamps:all cleanup",
        apply_changes=apply_changes,
        checkpoint_file=str(checkpoint_store.checkpoint_path),
        leaks_file=str(checkpoint_store.leaks_path),
        original_members=original_members,
        resumed_scan=checkpoint.timestamps_scan_cursor > 0
        or checkpoint.timestamps_scan_complete,
        timestamps_all_key=timestamps_all_key,
    )

    leaked_by_reason: Counter[str] = Counter()
    samples: list[LeakRecord] = []
    if not checkpoint.timestamps_scan_complete:
        cursor = checkpoint.timestamps_scan_cursor
        while True:
            cursor, members = await redis_client.zscan(
                timestamps_all_key, cursor=cursor, count=batch_size
            )
            storage_keys = [_decode_storage_key(member) for member, _ in members]
            batch_leaks = await _collect_leaks(redis_client, storage_keys)
            checkpoint_store.append_leak_records(batch_leaks)
            checkpoint.timestamps_scanned_members += len(storage_keys)
            checkpoint.timestamps_leaked_members += len(batch_leaks)
            checkpoint.timestamps_candidates_written += len(batch_leaks)
            checkpoint.timestamps_scan_cursor = int(cursor)
            checkpoint.timestamps_scan_complete = cursor == 0
            checkpoint_store.save(checkpoint)
            logger.info(
                "timestamps:all scan progress",
                scanned_members=checkpoint.timestamps_scanned_members,
                leaked_members=checkpoint.timestamps_leaked_members,
                candidates_written=checkpoint.timestamps_candidates_written,
                cursor=checkpoint.timestamps_scan_cursor,
                scan_complete=checkpoint.timestamps_scan_complete,
            )
            _raise_if_stop_requested(
                stop_controller,
                stage="timestamps scan",
                checkpoint_store=checkpoint_store,
            )
            if checkpoint.timestamps_scan_complete:
                break

    for batch_leaks in checkpoint_store.iter_leak_record_batches(
        start_offset=checkpoint.timestamps_candidates_applied,
        batch_size=batch_size,
    ):
        revalidated_leaks = await _revalidate_leak_records(redis_client, batch_leaks)
        batch_removed = await _process_leak_batch(
            redis_client,
            timestamps_all_key=timestamps_all_key,
            leak_records=revalidated_leaks,
            sample_limit=sample_limit,
            leaked_by_reason=leaked_by_reason,
            samples=samples,
            apply_changes=apply_changes,
        )
        checkpoint.timestamps_candidates_applied += len(batch_leaks)
        checkpoint.timestamps_removed_members += batch_removed
        checkpoint.timestamps_apply_complete = (
            checkpoint.timestamps_candidates_applied
            >= checkpoint.timestamps_candidates_written
        )
        checkpoint_store.save(checkpoint)
        logger.info(
            "timestamps:all apply progress",
            apply_changes=apply_changes,
            candidates_applied=checkpoint.timestamps_candidates_applied,
            candidates_total=checkpoint.timestamps_candidates_written,
            removed_members=checkpoint.timestamps_removed_members,
            revalidated_leaks=len(revalidated_leaks),
            apply_complete=checkpoint.timestamps_apply_complete,
        )
        _raise_if_stop_requested(
            stop_controller,
            stage="timestamps apply",
            checkpoint_store=checkpoint_store,
        )

    return CleanupStats(
        original_members=original_members,
        scanned_members=checkpoint.timestamps_scanned_members,
        leaked_members=checkpoint.timestamps_leaked_members,
        removed_members=checkpoint.timestamps_removed_members,
        leaked_by_reason=leaked_by_reason,
        samples=samples,
    )


async def _collect_leaks(
    redis_client: AsyncRedis, storage_keys: Sequence[str]
) -> list[LeakRecord]:
    exists_results = await _lookup_exists(redis_client, storage_keys)
    leak_records: list[LeakRecord] = []

    for storage_key, payload_exists in zip(storage_keys, exists_results):
        logical_key = _strip_prefixed_key(storage_key)
        reason = classify_timestamps_all_member(
            logical_key,
            payload_exists=payload_exists,
        )
        if reason is None:
            continue
        leak_records.append(
            LeakRecord(
                storage_key=storage_key,
                logical_key=logical_key,
                reason=reason,
            )
        )

    return leak_records


async def _revalidate_leak_records(
    redis_client: AsyncRedis, leak_records: Sequence[LeakRecord]
) -> list[LeakRecord]:
    if not leak_records:
        return []
    exists_results = await _lookup_exists(
        redis_client, [record.storage_key for record in leak_records]
    )
    revalidated_records: list[LeakRecord] = []
    for record, payload_exists in zip(leak_records, exists_results):
        reason = classify_timestamps_all_member(
            record.logical_key,
            payload_exists=payload_exists,
        )
        if reason is None:
            continue
        revalidated_records.append(
            LeakRecord(
                storage_key=record.storage_key,
                logical_key=record.logical_key,
                reason=reason,
            )
        )
    return revalidated_records


async def _process_leak_batch(
    redis_client: AsyncRedis,
    *,
    timestamps_all_key: str,
    leak_records: Sequence[LeakRecord],
    sample_limit: int,
    leaked_by_reason: Counter[str],
    samples: list[LeakRecord],
    apply_changes: bool,
) -> int:
    leaked_by_reason.update(record.reason for record in leak_records)
    if len(samples) < sample_limit:
        samples.extend(leak_records[: sample_limit - len(samples)])
    if not apply_changes or not leak_records:
        return 0

    removed_members = 0
    leak_storage_keys = [record.storage_key for record in leak_records]
    for chunk in _chunked(leak_storage_keys, size=1000):
        removed_members += int(await redis_client.zrem(timestamps_all_key, *chunk))
    return removed_members


def _load_all_leak_logical_keys(
    checkpoint_store: CheckpointStore, *, batch_size: int
) -> set[str]:
    leak_keys: set[str] = set()
    for batch in checkpoint_store.iter_leak_record_batches(
        start_offset=0, batch_size=batch_size
    ):
        for record in batch:
            leak_keys.add(record.logical_key)
    return leak_keys


def build_finalized_job_cleanup_plan(job: Any) -> Optional[FinalizedJobCleanupPlan]:
    status = getattr(job, "status", None)
    if status is None or not getattr(status, "finished", False):
        return None

    job_id = getattr(job, "job_id", None)
    if not isinstance(job_id, str) or not job_id:
        return None

    upload_ids: list[str] = []
    for upload_id in (
        getattr(status, "temp_output_file_id", None),
        getattr(status, "temp_error_file_id", None),
    ):
        if isinstance(upload_id, str) and upload_id and upload_id not in upload_ids:
            upload_ids.append(upload_id)

    return FinalizedJobCleanupPlan(
        job_id=job_id,
        status_copy_prefix=STATUS_COPIES_PREFIX_TEMPLATE.format(job_id=job_id),
        done_prefix=DONE_KEY_PREFIX_TEMPLATE.format(job_id=job_id),
        multipart_prefixes=tuple(
            MULTIPART_PREFIX_TEMPLATE.format(upload_id=upload_id)
            for upload_id in upload_ids
        ),
    )


async def _list_storage_keys(
    storage: BaseStorage,
    prefix: str,
    *,
    limit: int,
) -> list[str]:
    keys: list[str] = []
    continuation_token: Optional[str] = None
    while True:
        batch_keys, continuation_token = await storage.list_objects(
            prefix=prefix,
            continuation_token=continuation_token,
            limit=limit,
        )
        keys.extend(batch_keys)
        if continuation_token is None:
            return keys


async def _delete_storage_keys(
    storage: BaseStorage,
    keys: Sequence[str],
    *,
    apply_changes: bool,
) -> int:
    if not apply_changes or not keys:
        return 0
    removed = 0
    for chunk in _chunked(list(keys), size=STORAGE_DELETE_CHUNK_SIZE):
        delete_results = await asyncio.gather(
            *(_safe_delete_storage_key(storage, key) for key in chunk)
        )
        removed += sum(1 for deleted in delete_results if deleted)
    return removed


async def _safe_delete_storage_key(storage: BaseStorage, key: str) -> bool:
    try:
        await storage.delete_object(key)
    except FileNotFoundError:
        return False
    return True


async def _safe_delete_metadata(key: str) -> bool:
    try:
        await batch_metastore.delete_metadata(key)
    except FileNotFoundError:
        return False
    return True


async def _iter_all_jobs(*, limit: int):
    after: Optional[str] = None
    while True:
        jobs = await list_batch_jobs(after=after, limit=limit)
        if not jobs:
            return
        for job in jobs:
            yield job
        after = jobs[-1].job_id
        if len(jobs) < limit:
            return


async def clear_finalized_job_intermediate_data(
    *,
    storage: BaseStorage,
    metastore_updates_timestamps_all: bool,
    storage_updates_timestamps_all: bool,
    batch_size: int,
    sample_limit: int,
    apply_changes: bool,
    checkpoint_store: CheckpointStore,
    checkpoint: CleanupCheckpoint,
    stop_controller: StopController,
) -> FinalizedJobCleanupStats:
    scanned_jobs = 0
    finalized_jobs = 0
    metastore_keys_found = 0
    metastore_keys_removed = 0
    multipart_objects_found = 0
    multipart_objects_removed = 0
    timestamps_all_candidate_keys: set[str] = set()
    sample_jobs: list[str] = []
    completed_jobs = checkpoint_store.load_completed_jobs() if apply_changes else set()

    if apply_changes and checkpoint.current_job is not None:
        resumed_plan = _deserialize_plan(checkpoint.current_job)
        logger.info(
            "Resuming finalized job cleanup from checkpoint",
            job_id=resumed_plan.job_id,
            checkpoint_file=str(checkpoint_store.checkpoint_path),
        )
        resumed_stats = await _apply_finalized_job_cleanup_plan(
            resumed_plan,
            storage=storage,
            metastore_updates_timestamps_all=metastore_updates_timestamps_all,
            storage_updates_timestamps_all=storage_updates_timestamps_all,
            apply_changes=True,
            checkpoint_store=checkpoint_store,
            checkpoint=checkpoint,
            stop_controller=stop_controller,
        )
        metastore_keys_found += resumed_stats["metastore_keys_found"]
        metastore_keys_removed += resumed_stats["metastore_keys_removed"]
        multipart_objects_found += resumed_stats["multipart_objects_found"]
        multipart_objects_removed += resumed_stats["multipart_objects_removed"]
        timestamps_all_candidate_keys.update(
            resumed_stats["timestamps_all_candidate_keys"]
        )
        finalized_jobs += 1
        scanned_jobs += 1
        if len(sample_jobs) < sample_limit:
            sample_jobs.append(resumed_plan.job_id)
        completed_jobs.add(resumed_plan.job_id)

    async for job in _iter_all_jobs(limit=batch_size):
        scanned_jobs += 1
        plan = build_finalized_job_cleanup_plan(job)
        if plan is None:
            continue
        if apply_changes and plan.job_id in completed_jobs:
            continue

        finalized_jobs += 1
        if len(sample_jobs) < sample_limit:
            sample_jobs.append(plan.job_id)
        job_stats = await _apply_finalized_job_cleanup_plan(
            plan,
            storage=storage,
            metastore_updates_timestamps_all=metastore_updates_timestamps_all,
            storage_updates_timestamps_all=storage_updates_timestamps_all,
            apply_changes=apply_changes,
            checkpoint_store=checkpoint_store,
            checkpoint=checkpoint,
            stop_controller=stop_controller,
        )
        metastore_keys_found += job_stats["metastore_keys_found"]
        metastore_keys_removed += job_stats["metastore_keys_removed"]
        multipart_objects_found += job_stats["multipart_objects_found"]
        multipart_objects_removed += job_stats["multipart_objects_removed"]
        timestamps_all_candidate_keys.update(job_stats["timestamps_all_candidate_keys"])
        logger.info(
            "Finalized job cleanup progress",
            apply_changes=apply_changes,
            scanned_jobs=scanned_jobs,
            finalized_jobs=finalized_jobs,
            completed_jobs=checkpoint.finalized_jobs_completed,
            metastore_keys_removed=checkpoint.finalized_metastore_keys_removed,
            multipart_objects_removed=checkpoint.finalized_multipart_objects_removed,
        )
        _raise_if_stop_requested(
            stop_controller,
            stage="finalized job scan",
            checkpoint_store=checkpoint_store,
        )

    return FinalizedJobCleanupStats(
        scanned_jobs=scanned_jobs,
        finalized_jobs=finalized_jobs,
        metastore_keys_found=metastore_keys_found,
        metastore_keys_removed=metastore_keys_removed,
        multipart_objects_found=multipart_objects_found,
        multipart_objects_removed=multipart_objects_removed,
        timestamps_all_candidate_keys=frozenset(timestamps_all_candidate_keys),
        sample_jobs=sample_jobs,
    )


async def _apply_finalized_job_cleanup_plan(
    plan: FinalizedJobCleanupPlan,
    *,
    storage: BaseStorage,
    metastore_updates_timestamps_all: bool,
    storage_updates_timestamps_all: bool,
    apply_changes: bool,
    checkpoint_store: CheckpointStore,
    checkpoint: CleanupCheckpoint,
    stop_controller: StopController,
) -> FinalizedJobCleanupResult:
    if apply_changes and checkpoint.current_job is None:
        checkpoint.current_job = _serialize_plan(plan)
        checkpoint_store.save(checkpoint)
        logger.info(
            "Checkpointed finalized job cleanup plan",
            job_id=plan.job_id,
            checkpoint_file=str(checkpoint_store.checkpoint_path),
        )

    current_job = checkpoint.current_job if apply_changes else None
    metastore_keys_found = 0
    metastore_keys_removed = 0
    multipart_objects_found = 0
    multipart_objects_removed = 0
    timestamps_all_candidate_keys: set[str] = set()

    metastore_done = bool(current_job and current_job.get("metastore_done"))
    if not metastore_done:
        metastore_keys: list[str] = []
        for prefix in (plan.status_copy_prefix, plan.done_prefix):
            metastore_keys.extend(await list_metastore_all_keys(prefix, delimiter="/"))
        metastore_keys_found = len(metastore_keys)
        if metastore_updates_timestamps_all:
            timestamps_all_candidate_keys.update(metastore_keys)
        if apply_changes and metastore_keys:
            for chunk in _chunked(metastore_keys, size=METASTORE_DELETE_CHUNK_SIZE):
                delete_results = await asyncio.gather(
                    *(_safe_delete_metadata(key) for key in chunk)
                )
                chunk_removed = sum(1 for deleted in delete_results if deleted)
                metastore_keys_removed += chunk_removed
                checkpoint.finalized_metastore_keys_removed += chunk_removed
                checkpoint_store.save(checkpoint)
                logger.info(
                    "Finalized job metastore cleanup progress",
                    job_id=plan.job_id,
                    metastore_keys_removed=checkpoint.finalized_metastore_keys_removed,
                    chunk_removed=chunk_removed,
                )
                _raise_if_stop_requested(
                    stop_controller,
                    stage=f"metastore cleanup for {plan.job_id}",
                    checkpoint_store=checkpoint_store,
                )
            assert checkpoint.current_job is not None
            checkpoint.current_job["metastore_done"] = True
            checkpoint_store.save(checkpoint)

    multipart_done = bool(current_job and current_job.get("multipart_done"))
    if not multipart_done:
        multipart_keys: list[str] = []
        for prefix in plan.multipart_prefixes:
            multipart_keys.extend(
                await _list_storage_keys(
                    storage, prefix, limit=METASTORE_LIST_PAGE_SIZE
                )
            )
        multipart_objects_found = len(multipart_keys)
        if storage_updates_timestamps_all:
            timestamps_all_candidate_keys.update(multipart_keys)
        if apply_changes and multipart_keys:
            for chunk in _chunked(multipart_keys, size=STORAGE_DELETE_CHUNK_SIZE):
                chunk_removed = await _delete_storage_keys(
                    storage,
                    list(chunk),
                    apply_changes=True,
                )
                multipart_objects_removed += chunk_removed
                checkpoint.finalized_multipart_objects_removed += chunk_removed
                checkpoint_store.save(checkpoint)
                logger.info(
                    "Finalized job multipart cleanup progress",
                    job_id=plan.job_id,
                    multipart_objects_removed=checkpoint.finalized_multipart_objects_removed,
                    chunk_removed=chunk_removed,
                )
                _raise_if_stop_requested(
                    stop_controller,
                    stage=f"multipart cleanup for {plan.job_id}",
                    checkpoint_store=checkpoint_store,
                )
            assert checkpoint.current_job is not None
            checkpoint.current_job["multipart_done"] = True
            checkpoint_store.save(checkpoint)

    if apply_changes:
        checkpoint_store.append_completed_job(plan.job_id)
        checkpoint.finalized_jobs_completed += 1
        checkpoint.current_job = None
        checkpoint_store.save(checkpoint)
        logger.info(
            "Completed finalized job cleanup",
            job_id=plan.job_id,
            completed_jobs=checkpoint.finalized_jobs_completed,
        )

    return FinalizedJobCleanupResult(
        metastore_keys_found=metastore_keys_found,
        metastore_keys_removed=metastore_keys_removed,
        multipart_objects_found=multipart_objects_found,
        multipart_objects_removed=multipart_objects_removed,
        timestamps_all_candidate_keys=timestamps_all_candidate_keys,
    )


def build_parser() -> argparse.ArgumentParser:
    class HelpFormatter(
        argparse.ArgumentDefaultsHelpFormatter, argparse.RawDescriptionHelpFormatter
    ):
        pass

    parser = argparse.ArgumentParser(
        description="""
Clean leaked metastore entries and finalized batch intermediates.

The command uses the same environment-driven backend selection as metadata-service:
  - `METASTORE_TYPE` chooses the batch metastore backend
  - `STORAGE_TYPE` chooses the file/object storage backend
  - Redis/TOS/S3 connection envs are resolved through the normal AIBrix settings

Cleanup runs in two phases:
  1. `timestamps:all` leak cleanup on Redis-backed metastores only
  2. finalized-job intermediate cleanup for:
     - `batchstatus_copies:<job_id>/...`
     - `batch:<job_id>:done/...`
     - `.multipart/<upload_id>/...` staging objects for finalized jobs

Dry-run is the default. Use `--apply` to perform deletions.
        """.strip(),
        formatter_class=HelpFormatter,
        epilog="""
Examples:
  # Preview cleanup using the same envs as metadata-service
  aibrix_cleanup_timestamps_all_leaks

  # Apply both cleanup phases
  aibrix_cleanup_timestamps_all_leaks --apply

  # Override envs before running
  METASTORE_TYPE=redis STORAGE_TYPE=tos poetry run aibrix_cleanup_timestamps_all_leaks

Notes:
  - `timestamps:all` cleanup is skipped automatically when the metastore is not Redis.
  - Finalized-job cleanup still runs for the configured metastore/storage backends.
        """,
    )
    parser.add_argument(
        "--batch-size",
        type=int,
        default=1000,
        help="Page size for Redis scan, job listing, and object listing.",
    )
    parser.add_argument(
        "--sample-limit",
        type=int,
        default=20,
        help="Number of leaked members or finalized jobs to print in summaries.",
    )
    parser.add_argument(
        "--apply",
        action="store_true",
        help="Apply the cleanup. Without this flag the command runs in dry-run mode.",
    )
    return parser


async def _run(args: argparse.Namespace) -> int:
    storage = create_storage(settings.STORAGE_TYPE)
    initialize_batch_metastore(settings.METASTORE_TYPE, {})
    checkpoint_store = _build_checkpoint_store()
    checkpoint, resumed_from_checkpoint = checkpoint_store.load()
    stop_controller = StopController()

    timestamps_stats: Optional[CleanupStats] = None
    timestamps_skipped_reason: Optional[str] = None
    finalized_stats: Optional[FinalizedJobCleanupStats] = None

    loop = asyncio.get_running_loop()
    for handled_signal in (signal.SIGINT, signal.SIGTERM):
        with suppress(NotImplementedError):
            loop.add_signal_handler(
                handled_signal,
                stop_controller.request_stop,
                handled_signal.name,
            )

    logger.info(
        "Starting cleanup command",
        apply_changes=args.apply,
        batch_size=args.batch_size,
        sample_limit=args.sample_limit,
        checkpoint_file=str(checkpoint_store.checkpoint_path),
        resumed_from_checkpoint=resumed_from_checkpoint,
    )

    try:
        metastore = batch_metastore.p_metastore
        if metastore is None:
            raise RuntimeError("Batch metastore did not initialize")
        resolved_storage_type = storage.get_type()
        resolved_metastore_type = metastore.get_type()

        if resolved_metastore_type == StorageType.REDIS:
            redis_client = await metastore._get_redis()  # type: ignore[attr-defined]
            timestamps_stats = await clear_leaked_timestamps_all_entries(
                batch_size=args.batch_size,
                sample_limit=args.sample_limit,
                apply_changes=args.apply,
                redis_client=redis_client,
                checkpoint_store=checkpoint_store,
                checkpoint=checkpoint,
                stop_controller=stop_controller,
            )
        else:
            timestamps_skipped_reason = (
                f"metastore backend is {resolved_metastore_type.value}, not redis"
            )

        finalized_stats = await clear_finalized_job_intermediate_data(
            storage=storage,
            metastore_updates_timestamps_all=resolved_metastore_type
            == StorageType.REDIS,
            storage_updates_timestamps_all=resolved_storage_type == StorageType.REDIS,
            batch_size=args.batch_size,
            sample_limit=args.sample_limit,
            apply_changes=args.apply,
            checkpoint_store=checkpoint_store,
            checkpoint=checkpoint,
            stop_controller=stop_controller,
        )
    except InterruptedCleanup as exc:
        logger.warning("Cleanup interrupted", error=str(exc))
        print(str(exc))
        return 130
    finally:
        await _close_storage_if_supported(storage)
        if batch_metastore.p_metastore is not None:
            await _close_storage_if_supported(batch_metastore.p_metastore)

    if args.apply:
        checkpoint_store.clear()
        logger.info(
            "Cleanup completed; removed checkpoint files",
            checkpoint_file=str(checkpoint_store.checkpoint_path),
        )

    mode = "apply" if args.apply else "dry-run"
    leak_logical_keys = (
        _load_all_leak_logical_keys(checkpoint_store, batch_size=args.batch_size)
        if timestamps_stats is not None
        else set()
    )
    assert finalized_stats is not None
    estimated_all_cleanup_removed_members = len(
        leak_logical_keys | set(finalized_stats.timestamps_all_candidate_keys)
    )
    print(f"mode={mode}")
    print(f"storage_type={settings.STORAGE_TYPE.value}")
    print(f"metastore_type={settings.METASTORE_TYPE.value}")
    print(f"resolved_storage_type={resolved_storage_type.value}")
    print(f"resolved_metastore_type={resolved_metastore_type.value}")
    print(f"checkpoint_file={checkpoint_store.checkpoint_path}")
    print(f"resumed_from_checkpoint={resumed_from_checkpoint}")
    print("timestamps_all_cleanup:")
    if timestamps_stats is None:
        print("  skipped=true")
        print(f"  reason={timestamps_skipped_reason}")
    else:
        estimated_removed_members = (
            timestamps_stats.leaked_members
            if mode == "dry-run"
            else timestamps_stats.removed_members
        )
        estimated_remaining_members = max(
            timestamps_stats.original_members - estimated_removed_members,
            0,
        )
        estimated_all_cleanup_remaining_members = max(
            timestamps_stats.original_members - estimated_all_cleanup_removed_members,
            0,
        )
        print("  skipped=false")
        print(f"  timestamps_all_key={_prefixed_key(TIMESTAMPS_ALL_KEY)}")
        print(f"  original_members={timestamps_stats.original_members}")
        print(f"  scanned_members={timestamps_stats.scanned_members}")
        print(f"  leaked_members={timestamps_stats.leaked_members}")
        print(f"  removed_members={timestamps_stats.removed_members}")
        print(f"  estimated_removed_members={estimated_removed_members}")
        print(f"  estimated_remaining_members={estimated_remaining_members}")
        print(
            "  estimated_removed_members_after_all_cleanup="
            f"{estimated_all_cleanup_removed_members}"
        )
        print(
            "  estimated_additional_removed_members_from_finalized_cleanup="
            f"{max(estimated_all_cleanup_removed_members - estimated_removed_members, 0)}"
        )
        print(
            "  estimated_remaining_members_after_all_cleanup="
            f"{estimated_all_cleanup_remaining_members}"
        )
        print(
            "  estimated_reduction_percent="
            f"{_format_ratio(estimated_removed_members, timestamps_stats.original_members)}"
        )
        print(
            "  estimated_reduction_percent_after_all_cleanup="
            f"{_format_ratio(estimated_all_cleanup_removed_members, timestamps_stats.original_members)}"
        )
        if timestamps_stats.leaked_by_reason:
            print("  leaked_by_reason:")
            for reason, count in sorted(timestamps_stats.leaked_by_reason.items()):
                print(f"    {reason}: {count}")
        if timestamps_stats.samples:
            print("  sample_leaks:")
            for record in timestamps_stats.samples:
                print(f"    - {record.logical_key} ({record.reason})")
    print("finalized_job_cleanup:")
    print(f"  scanned_jobs={finalized_stats.scanned_jobs}")
    print(f"  finalized_jobs={finalized_stats.finalized_jobs}")
    print(f"  metastore_keys_found={finalized_stats.metastore_keys_found}")
    print(f"  metastore_keys_removed={finalized_stats.metastore_keys_removed}")
    print(f"  multipart_objects_found={finalized_stats.multipart_objects_found}")
    print(f"  multipart_objects_removed={finalized_stats.multipart_objects_removed}")
    print(
        "  timestamps_all_candidate_members="
        f"{len(finalized_stats.timestamps_all_candidate_keys)}"
    )
    if finalized_stats.sample_jobs:
        print("  sample_jobs:")
        for job_id in finalized_stats.sample_jobs:
            print(f"    - {job_id}")
    return 0


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    if args.batch_size <= 0:
        parser.error("--batch-size must be greater than 0")
    if args.sample_limit < 0:
        parser.error("--sample-limit must be non-negative")
    try:
        return asyncio.run(_run(args))
    except KeyboardInterrupt:
        print("Interrupted before checkpoint flush completed.")
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
