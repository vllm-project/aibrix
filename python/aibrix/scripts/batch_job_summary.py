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

"""Summarize a batch job from combined worker and coordinator logs."""

import argparse
import json
import math
import sys
from collections.abc import Iterable, Iterator
from typing import Any


def read_events(lines: Iterable[str]) -> Iterator[dict[str, Any]]:
    """Accept JSON lines with or without the standard logging prefix."""
    for line in lines:
        start = line.find("{")
        if start < 0:
            continue
        try:
            event = json.loads(line[start:])
        except json.JSONDecodeError:
            continue
        if isinstance(event, dict):
            yield event


def _seconds(value: Any) -> float | None:
    if type(value) in (int, float) and 0 <= value < math.inf:
        return value
    return None


def _position(event: dict[str, Any]) -> tuple[bool, float]:
    elapsed = _seconds(event.get("worker_elapsed_seconds"))
    # Unknown elapsed time sorts before even a zero-second snapshot.
    return bool(event.get("final")), elapsed if elapsed is not None else -1.0


def summarize(events: Iterable[dict[str, Any]], job_id: str) -> dict[str, Any]:
    latest: dict[tuple[str, str], dict[str, Any]] = {}
    lifecycle: dict[str, Any] = {}
    finalize: dict[str, Any] = {}
    for event in events:
        if event.get("job_id") != job_id:
            continue
        name = event.get("event")
        if name == "Batch job latency telemetry":
            lifecycle = event
        elif name == "Batch finalize telemetry summary":
            finalize = event
        elif name == "Batch dispatch telemetry summary":
            worker = event.get("worker_id")
            execution = event.get("execution_id")
            if not isinstance(worker, str) or not worker:
                continue
            if not isinstance(execution, str) or not execution:
                continue
            if not isinstance(event.get("stages"), dict):
                continue
            key = worker, execution
            # A later cumulative snapshot replaces every earlier window.
            previous = latest.get(key)
            if previous is None or _position(event) > _position(previous):
                latest[key] = event

    if not (latest or lifecycle or finalize):
        raise ValueError(f"No batch summary records for job {job_id}")

    stages: dict[str, dict[str, Any]] = {}
    waits = []
    for (worker, execution), event in sorted(latest.items()):
        for name, values in event["stages"].items():
            if not isinstance(values, dict):
                continue
            count = values.get("count")
            seconds = _seconds(values.get("total_seconds"))
            # Only include complete pairs in the weighted mean.
            if type(count) is not int or count <= 0 or seconds is None:
                continue
            stage = stages.setdefault(name, {"count": 0, "total_seconds": 0.0})
            stage["count"] += count
            stage["total_seconds"] += seconds
        if not event.get("final") and event.get("pending_step"):
            waits.append(
                {
                    "worker_id": worker,
                    "execution_id": execution,
                    "step": event["pending_step"],
                    "age_seconds": event.get("pending_age_seconds"),
                }
            )

    for stage in stages.values():
        stage["avg_seconds"] = stage["total_seconds"] / stage["count"]
    elapsed_ms = lifecycle.get("execution_duration_ms")
    return {
        "job_id": job_id,
        "worker_executions": len(latest),
        "elapsed_seconds": elapsed_ms / 1000 if elapsed_ms is not None else None,
        "active_waits": waits,
        "dominant_stage": max(
            (name for name in stages if stages[name]["total_seconds"] > 0),
            key=lambda key: stages[key]["total_seconds"],
            default=None,
        ),
        "stages": stages,
        "phase_duration_ms": lifecycle.get("phase_duration_ms", {}),
        "finalize_duration_ms": finalize.get("job_total_duration_ms"),
        "finalize_stage_duration_ms": finalize.get("stage_duration_ms", {}),
    }


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--job-id", required=True)
    parser.add_argument(
        "log", nargs="?", type=argparse.FileType("r"), default=sys.stdin
    )
    args = parser.parse_args()
    try:
        result = summarize(read_events(args.log), args.job_id)
    except ValueError as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
