from __future__ import annotations

import asyncio
import contextlib
from math import ceil
from typing import Optional

from aibrix import envs
from aibrix.metadata.core.metrics import Emitter, T, metrics_names


def _telemetry_enabled() -> bool:
    return envs.METADATA_SERVICE_TELEMETRY_ENABLE


def _telemetry_interval_seconds() -> float:
    return max(envs.METADATA_SERVICE_TELEMETRY_INTERVAL_SECONDS, 0.0)


def _percentile(samples: list[float], percentile: float) -> Optional[float]:
    if not samples:
        return None
    ordered = sorted(samples)
    index = min(ceil(len(ordered) * percentile) - 1, len(ordered) - 1)
    return ordered[max(index, 0)]


def _average(samples: list[float]) -> Optional[float]:
    if not samples:
        return None
    return sum(samples) / len(samples)


class EventLoopLagMonitor:
    """Emit metadata-service event-loop lag through the metrics pipeline."""

    def __init__(
        self,
        *,
        telemetry_enabled: Optional[bool] = None,
        telemetry_interval_seconds: Optional[float] = None,
        sample_interval_seconds: Optional[float] = None,
        warn_threshold_ms: float = 200.0,
    ) -> None:
        self._telemetry_enabled = (
            telemetry_enabled if telemetry_enabled is not None else _telemetry_enabled()
        )
        self._telemetry_interval_seconds = (
            max(telemetry_interval_seconds, 0.0)
            if telemetry_interval_seconds is not None
            else _telemetry_interval_seconds()
        )
        interval = (
            sample_interval_seconds
            if sample_interval_seconds is not None
            else min(0.1, max(self._telemetry_interval_seconds, 0.1))
        )
        self._sample_interval_seconds = max(interval, 0.01)
        self._warn_threshold_ms = max(warn_threshold_ms, 0.0)
        self._task: Optional[asyncio.Task[None]] = None

    def start(self) -> None:
        if not self._telemetry_enabled or self._telemetry_interval_seconds <= 0:
            return
        if self._task is None or self._task.done():
            self._task = asyncio.create_task(
                self._run(),
                name="metadata-event-loop-lag",
            )

    async def stop(self) -> None:
        if self._task is None:
            return
        self._task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await self._task
        self._task = None

    async def _run(self) -> None:
        loop = asyncio.get_running_loop()
        samples_ms: list[float] = []
        window_start = loop.time()
        while True:
            expected = loop.time() + self._sample_interval_seconds
            await asyncio.sleep(self._sample_interval_seconds)
            now = loop.time()
            samples_ms.append(max(0.0, now - expected) * 1000.0)
            elapsed = now - window_start
            if elapsed >= self._telemetry_interval_seconds:
                self._emit(samples_ms, elapsed)
                samples_ms = []
                window_start = now

    def _emit(self, samples_ms: list[float], window_s: float) -> None:
        if not samples_ms:
            return
        max_lag_ms = max(samples_ms)
        threshold_exceeded = max_lag_ms >= self._warn_threshold_ms
        event = "Metadata event loop lag summary"
        base_tags = (
            T("event", event),
            T("warn_threshold_exceeded", str(threshold_exceeded).lower()),
            T("log_context", "warn_threshold_exceeded"),
            T("log_context_bool", "warn_threshold_exceeded"),
            T("log_group", "metadata_event_loop_lag"),
        )
        numeric_fields = {
            "window_s": round(window_s, 3),
            "samples": len(samples_ms),
            "avg_lag_ms": round(_average(samples_ms) or 0.0, 3),
            "p50_lag_ms": round(_percentile(samples_ms, 0.50) or 0.0, 3),
            "p99_lag_ms": round(_percentile(samples_ms, 0.99) or 0.0, 3),
            "max_lag_ms": round(max_lag_ms, 3),
            "warn_threshold_ms": round(self._warn_threshold_ms, 3),
        }
        for metric_field, value in numeric_fields.items():
            Emitter.gauge(
                f"{metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY}.{metric_field}",
                float(value),
                *base_tags,
                T("log_field", metric_field),
            )
        Emitter.gauge(
            metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY_SUMMARY,
            1.0,
            *base_tags,
            T("flush", "true"),
        )
