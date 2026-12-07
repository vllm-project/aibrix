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
import time
from unittest.mock import MagicMock

import pytest

from aibrix.metadata.core import loop_lag
from aibrix.metadata.core.loop_lag import EventLoopLagMonitor, _percentile

# Idle p99 measured on a developer laptop over 30 one-second windows peaked at
# 7.4 ms. The bound leaves room for noisy CI hosts.
IDLE_P99_BOUND_MS = 50.0


@pytest.fixture
def fake_logger(monkeypatch):
    fake = MagicMock()
    monkeypatch.setattr(loop_lag, "logger", fake)
    return fake


def _windows(fake_logger):
    return [("info", c.args, c.kwargs) for c in fake_logger.info.call_args_list] + [
        ("warning", c.args, c.kwargs) for c in fake_logger.warning.call_args_list
    ]


def test_percentile_nearest_rank():
    ordered = [float(v) for v in range(1, 101)]
    assert _percentile(ordered, 0.50) == 50.0
    assert _percentile(ordered, 0.99) == 99.0
    assert _percentile([3.0], 0.99) == 3.0


@pytest.mark.asyncio
async def test_blocked_loop_logs_warning(fake_logger):
    monitor = EventLoopLagMonitor(interval_s=0.1, window_s=1.0)
    monitor.start()
    await asyncio.sleep(0.25)
    time.sleep(0.3)  # Block the event loop once.
    await asyncio.sleep(1.2)
    await monitor.stop()

    windows = _windows(fake_logger)
    assert windows
    blocked = [w for w in windows if w[2]["max_ms"] >= 250]
    assert len(blocked) == 1
    level, args, fields = blocked[0]
    assert level == "warning"
    assert args == ("Event loop lag",)
    assert set(fields) == {"window_s", "samples", "p50_ms", "p99_ms", "max_ms"}


@pytest.mark.asyncio
async def test_idle_loop_logs_info_with_small_p99(fake_logger):
    monitor = EventLoopLagMonitor(interval_s=0.1, window_s=1.0)
    monitor.start()
    await asyncio.sleep(2.3)
    await monitor.stop()

    windows = _windows(fake_logger)
    assert len(windows) == 2
    for level, args, fields in windows:
        assert level == "info"
        assert args == ("Event loop lag",)
        assert fields["samples"] >= 8
        assert fields["p99_ms"] < IDLE_P99_BOUND_MS


def test_emit_without_samples_logs_nothing(fake_logger):
    # _run always appends a sample before it checks the window, so this only
    # guards a future caller: an empty window is nothing to report, not a crash
    # on ordered[-1].
    EventLoopLagMonitor()._emit([], 30.0)

    fake_logger.info.assert_not_called()
    fake_logger.warning.assert_not_called()


@pytest.mark.asyncio
async def test_stop_cancels_task_and_is_idempotent(fake_logger):
    monitor = EventLoopLagMonitor(interval_s=0.1, window_s=30.0)
    monitor.start()
    task = monitor._task
    assert task is not None and not task.done()
    await monitor.stop()
    assert task.cancelled()
    await monitor.stop()
    fake_logger.info.assert_not_called()
    fake_logger.warning.assert_not_called()
