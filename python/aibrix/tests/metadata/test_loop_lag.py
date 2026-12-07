import asyncio
from types import SimpleNamespace

import pytest

from aibrix.metadata.core import loop_lag
from aibrix.metadata.core.loop_lag import EventLoopLagMonitor
from aibrix.metadata.core.metrics import metrics_names


def test_loop_lag_emit_uses_metrics_pipeline(monkeypatch):
    gauges = []
    monkeypatch.setattr(
        loop_lag,
        "Emitter",
        SimpleNamespace(
            gauge=lambda name, value, *tags: gauges.append((name, value, tags))
        ),
        raising=False,
    )

    monitor = EventLoopLagMonitor(
        telemetry_enabled=True,
        telemetry_interval_seconds=30.0,
        sample_interval_seconds=0.1,
        warn_threshold_ms=200.0,
    )

    monitor._emit([0.0, 1.0, 320.0], 30.0)

    metric_map = {
        name: (value, {tag.name: tag.value for tag in tags})
        for name, value, tags in gauges
    }

    max_value, max_tags = metric_map["metadata.loop.lag.telemetry.max_lag_ms"]
    assert max_value == 320.0
    assert max_tags["event"] == "Metadata event loop lag summary"
    assert max_tags["warn_threshold_exceeded"] == "true"
    assert max_tags["log_field"] == "max_lag_ms"

    summary_value, summary_tags = metric_map[
        metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY_SUMMARY
    ]
    assert summary_value == 1.0
    assert summary_tags["flush"] == "true"


@pytest.mark.asyncio
async def test_loop_lag_monitor_start_stop_emits_summary(monkeypatch):
    gauges = []
    monkeypatch.setattr(
        loop_lag,
        "Emitter",
        SimpleNamespace(
            gauge=lambda name, value, *tags: gauges.append((name, value, tags))
        ),
        raising=False,
    )

    monitor = EventLoopLagMonitor(
        telemetry_enabled=True,
        telemetry_interval_seconds=0.05,
        sample_interval_seconds=0.01,
        warn_threshold_ms=0.0,
    )
    monitor.start()
    await asyncio.sleep(0.08)
    await monitor.stop()

    assert any(
        name == metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY_SUMMARY
        for name, _, _ in gauges
    )
