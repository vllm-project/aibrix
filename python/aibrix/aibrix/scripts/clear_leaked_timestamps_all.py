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
from collections import Counter
from dataclasses import dataclass
from typing import Any, Iterable, Optional, Sequence

from aibrix import envs
from aibrix.batch.storage import batch_metastore
from aibrix.batch.storage.batch_metastore import (
    METASTORE_LIST_PAGE_SIZE,
    initialize_batch_metastore,
    list_batch_jobs,
    list_metastore_all_keys,
)
from aibrix.metadata.setting import settings
from aibrix.storage import BaseStorage, StorageType, create_storage

TIMESTAMPS_ALL_KEY = "timestamps:all"
STORAGE_VERSION_KEY = "storage:version"
INTERNAL_KEY_PREFIXES = ("timestamps:",)
INTERNAL_KEY_SUFFIXES = (":index",)
DONE_KEY_PREFIX_TEMPLATE = "batch:{job_id}:done/"
STATUS_COPIES_PREFIX_TEMPLATE = "batchstatus_copies:{job_id}/"
MULTIPART_PREFIX_TEMPLATE = ".multipart/{upload_id}/"


@dataclass(frozen=True)
class LeakRecord:
    storage_key: str
    logical_key: str
    reason: str


@dataclass(frozen=True)
class CleanupStats:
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
    sample_jobs: list[str]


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


async def _iter_zscan_members(
    redis_client: Any,
    key: str,
    *,
    batch_size: int,
):
    cursor = 0
    while True:
        cursor, members = await redis_client.zscan(key, cursor=cursor, count=batch_size)
        for member, _ in members:
            yield _decode_storage_key(member)
        if cursor == 0:
            return


async def _lookup_exists(redis_client: Any, storage_keys: Sequence[str]) -> list[bool]:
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
        await close_method()


async def clear_leaked_timestamps_all_entries(
    *,
    batch_size: int,
    sample_limit: int,
    apply_changes: bool,
    redis_client: Any,
) -> CleanupStats:
    timestamps_all_key = _prefixed_key(TIMESTAMPS_ALL_KEY)
    if not await redis_client.exists(timestamps_all_key):
        return CleanupStats(
            scanned_members=0,
            leaked_members=0,
            removed_members=0,
            leaked_by_reason=Counter(),
            samples=[],
        )

    scanned_members = 0
    leaked_members = 0
    removed_members = 0
    leaked_by_reason: Counter[str] = Counter()
    samples: list[LeakRecord] = []
    pending_storage_keys: list[str] = []

    async for storage_key in _iter_zscan_members(
        redis_client, timestamps_all_key, batch_size=batch_size
    ):
        pending_storage_keys.append(storage_key)
        if len(pending_storage_keys) < batch_size:
            continue
        batch_records = await _collect_leaks(redis_client, pending_storage_keys)
        pending_storage_keys = []
        batch_removed = await _process_leak_batch(
            redis_client,
            timestamps_all_key=timestamps_all_key,
            leak_records=batch_records,
            sample_limit=sample_limit,
            leaked_by_reason=leaked_by_reason,
            samples=samples,
            apply_changes=apply_changes,
        )
        scanned_members += len(batch_records["scanned"])
        leaked_members += len(batch_records["leaks"])
        removed_members += batch_removed

    if pending_storage_keys:
        batch_records = await _collect_leaks(redis_client, pending_storage_keys)
        batch_removed = await _process_leak_batch(
            redis_client,
            timestamps_all_key=timestamps_all_key,
            leak_records=batch_records,
            sample_limit=sample_limit,
            leaked_by_reason=leaked_by_reason,
            samples=samples,
            apply_changes=apply_changes,
        )
        scanned_members += len(batch_records["scanned"])
        leaked_members += len(batch_records["leaks"])
        removed_members += batch_removed

    return CleanupStats(
        scanned_members=scanned_members,
        leaked_members=leaked_members,
        removed_members=removed_members,
        leaked_by_reason=leaked_by_reason,
        samples=samples,
    )


async def _collect_leaks(
    redis_client: Any, storage_keys: Sequence[str]
) -> dict[str, Any]:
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

    return {"scanned": list(storage_keys), "leaks": leak_records}


async def _process_leak_batch(
    redis_client: Any,
    *,
    timestamps_all_key: str,
    leak_records: dict[str, Any],
    sample_limit: int,
    leaked_by_reason: Counter[str],
    samples: list[LeakRecord],
    apply_changes: bool,
) -> int:
    leaks: list[LeakRecord] = leak_records["leaks"]
    leaked_by_reason.update(record.reason for record in leaks)
    if len(samples) < sample_limit:
        samples.extend(leaks[: sample_limit - len(samples)])
    if not apply_changes or not leaks:
        return 0

    removed_members = 0
    leak_storage_keys = [record.storage_key for record in leaks]
    for chunk in _chunked(leak_storage_keys, size=1000):
        removed_members += int(await redis_client.zrem(timestamps_all_key, *chunk))
    return removed_members


def build_finalized_job_cleanup_plan(job: Any) -> Optional[FinalizedJobCleanupPlan]:
    if not getattr(job, "finished", False):
        return None

    job_id = getattr(job, "job_id", None)
    if not isinstance(job_id, str) or not job_id:
        return None

    status = getattr(job, "status", None)
    upload_ids: list[str] = []
    if status is not None:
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
    for chunk in _chunked(list(keys), size=METASTORE_LIST_PAGE_SIZE):
        await storage.delete_objects(list(chunk))
        removed += len(chunk)
    return removed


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
    batch_size: int,
    sample_limit: int,
    apply_changes: bool,
) -> FinalizedJobCleanupStats:
    scanned_jobs = 0
    finalized_jobs = 0
    metastore_keys_found = 0
    metastore_keys_removed = 0
    multipart_objects_found = 0
    multipart_objects_removed = 0
    sample_jobs: list[str] = []

    async for job in _iter_all_jobs(limit=batch_size):
        scanned_jobs += 1
        plan = build_finalized_job_cleanup_plan(job)
        if plan is None:
            continue

        finalized_jobs += 1
        if len(sample_jobs) < sample_limit:
            sample_jobs.append(plan.job_id)

        metastore_keys: list[str] = []
        for prefix in (plan.status_copy_prefix, plan.done_prefix):
            metastore_keys.extend(await list_metastore_all_keys(prefix, delimiter="/"))
        metastore_keys_found += len(metastore_keys)
        if apply_changes and metastore_keys:
            for chunk in _chunked(metastore_keys, size=METASTORE_LIST_PAGE_SIZE):
                await asyncio.gather(
                    *(batch_metastore.delete_metadata(key) for key in chunk)
                )
            metastore_keys_removed += len(metastore_keys)

        multipart_keys: list[str] = []
        for prefix in plan.multipart_prefixes:
            multipart_keys.extend(
                await _list_storage_keys(
                    storage, prefix, limit=METASTORE_LIST_PAGE_SIZE
                )
            )
        multipart_objects_found += len(multipart_keys)
        multipart_objects_removed += await _delete_storage_keys(
            storage,
            multipart_keys,
            apply_changes=apply_changes,
        )

    return FinalizedJobCleanupStats(
        scanned_jobs=scanned_jobs,
        finalized_jobs=finalized_jobs,
        metastore_keys_found=metastore_keys_found,
        metastore_keys_removed=metastore_keys_removed,
        multipart_objects_found=multipart_objects_found,
        multipart_objects_removed=multipart_objects_removed,
        sample_jobs=sample_jobs,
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

    timestamps_stats: Optional[CleanupStats] = None
    timestamps_skipped_reason: Optional[str] = None
    finalized_stats: Optional[FinalizedJobCleanupStats] = None

    try:
        metastore = batch_metastore.p_metastore
        if metastore is None:
            raise RuntimeError("Batch metastore did not initialize")

        if metastore.get_type() == StorageType.REDIS:
            redis_client = await metastore._get_redis()  # type: ignore[attr-defined]
            timestamps_stats = await clear_leaked_timestamps_all_entries(
                batch_size=args.batch_size,
                sample_limit=args.sample_limit,
                apply_changes=args.apply,
                redis_client=redis_client,
            )
        else:
            timestamps_skipped_reason = (
                f"metastore backend is {metastore.get_type().value}, not redis"
            )

        finalized_stats = await clear_finalized_job_intermediate_data(
            storage=storage,
            batch_size=args.batch_size,
            sample_limit=args.sample_limit,
            apply_changes=args.apply,
        )
    finally:
        await _close_storage_if_supported(storage)
        if batch_metastore.p_metastore is not None:
            await _close_storage_if_supported(batch_metastore.p_metastore)

    mode = "apply" if args.apply else "dry-run"
    print(f"mode={mode}")
    print(f"storage_type={settings.STORAGE_TYPE.value}")
    print(f"metastore_type={settings.METASTORE_TYPE.value}")
    print("timestamps_all_cleanup:")
    if timestamps_stats is None:
        print("  skipped=true")
        print(f"  reason={timestamps_skipped_reason}")
    else:
        print("  skipped=false")
        print(f"  timestamps_all_key={_prefixed_key(TIMESTAMPS_ALL_KEY)}")
        print(f"  scanned_members={timestamps_stats.scanned_members}")
        print(f"  leaked_members={timestamps_stats.leaked_members}")
        print(f"  removed_members={timestamps_stats.removed_members}")
        if timestamps_stats.leaked_by_reason:
            print("  leaked_by_reason:")
            for reason, count in sorted(timestamps_stats.leaked_by_reason.items()):
                print(f"    {reason}: {count}")
        if timestamps_stats.samples:
            print("  sample_leaks:")
            for record in timestamps_stats.samples:
                print(f"    - {record.logical_key} ({record.reason})")
    assert finalized_stats is not None
    print("finalized_job_cleanup:")
    print(f"  scanned_jobs={finalized_stats.scanned_jobs}")
    print(f"  finalized_jobs={finalized_stats.finalized_jobs}")
    print(f"  metastore_keys_found={finalized_stats.metastore_keys_found}")
    print(f"  metastore_keys_removed={finalized_stats.metastore_keys_removed}")
    print(f"  multipart_objects_found={finalized_stats.multipart_objects_found}")
    print(f"  multipart_objects_removed={finalized_stats.multipart_objects_removed}")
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
    return asyncio.run(_run(args))


if __name__ == "__main__":
    raise SystemExit(main())
