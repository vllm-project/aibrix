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
import contextlib
import math
from typing import Optional

from aibrix.logger import init_logger

logger = init_logger(__name__)


def _percentile(sorted_ms: list[float], q: float) -> float:
    """Nearest-rank percentile of an ascending list."""
    rank = max(1, math.ceil(q * len(sorted_ms)))
    return sorted_ms[rank - 1]


class EventLoopLagMonitor:
    """Measure how late the event loop wakes a periodic sleep.

    Every ``interval_s`` the monitor sleeps and records how much later than
    expected it resumed. Every ``window_s`` it logs one "Event loop lag"
    summary, at WARNING when the window's maximum exceeds ``warn_ms``. It only
    observes; it changes no behavior.
    """

    def __init__(
        self,
        interval_s: float = 0.1,
        window_s: float = 30.0,
        warn_ms: float = 200.0,
    ) -> None:
        self._interval_s = interval_s
        self._window_s = window_s
        self._warn_ms = warn_ms
        self._task: Optional[asyncio.Task] = None

    def start(self) -> None:
        if self._task is None or self._task.done():
            self._task = asyncio.create_task(self._run(), name="event-loop-lag")

    async def stop(self) -> None:
        if self._task is None:
            return
        self._task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await self._task
        self._task = None

    async def _run(self) -> None:
        loop = asyncio.get_running_loop()
        samples: list[float] = []
        window_start = loop.time()
        while True:
            expected = loop.time() + self._interval_s
            await asyncio.sleep(self._interval_s)
            now = loop.time()
            samples.append(max(0.0, now - expected) * 1000.0)
            if now - window_start >= self._window_s:
                self._emit(samples, now - window_start)
                samples = []
                window_start = now

    def _emit(self, samples: list[float], window_s: float) -> None:
        if not samples:
            return
        ordered = sorted(samples)
        max_ms = ordered[-1]
        log = logger.warning if max_ms > self._warn_ms else logger.info
        log(
            "Event loop lag",
            window_s=round(window_s, 3),
            samples=len(ordered),
            p50_ms=round(_percentile(ordered, 0.50), 3),
            p99_ms=round(_percentile(ordered, 0.99), 3),
            max_ms=round(max_ms, 3),
        )  # type: ignore[call-arg]
