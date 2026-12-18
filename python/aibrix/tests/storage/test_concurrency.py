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

import pytest

from aibrix.storage.concurrency import gather_bounded


class _Tracker:
    """Records how much work ran at once and in what order it was started."""

    def __init__(self) -> None:
        self.in_flight = 0
        self.peak = 0
        self.started: list[int] = []

    def factory(self, index: int, delay: float = 0.005):
        async def _run() -> int:
            self.started.append(index)
            self.in_flight += 1
            self.peak = max(self.peak, self.in_flight)
            try:
                await asyncio.sleep(delay)
                return index * 10
            finally:
                self.in_flight -= 1

        return _run

    def factories(self, count: int, delay: float = 0.005):
        return [self.factory(index, delay) for index in range(count)]


@pytest.mark.asyncio
async def test_gather_bounded_returns_results_in_order():
    tracker = _Tracker()

    results = await gather_bounded(tracker.factories(25), 4)

    assert results == [index * 10 for index in range(25)]
    assert await asyncio.gather(*[f() for f in tracker.factories(25)]) == results


@pytest.mark.asyncio
async def test_gather_bounded_never_exceeds_the_limit():
    tracker = _Tracker()

    await gather_bounded(tracker.factories(200), 8)

    assert tracker.peak == 8
    # Started in order: the window rolls forward, not per chunk.
    assert tracker.started == list(range(200))


@pytest.mark.asyncio
async def test_gather_bounded_does_not_wait_for_a_whole_chunk():
    """A chunked scheduler would stall the window on item 0; a rolling one does not."""
    tracker = _Tracker()
    factories = [tracker.factory(0, delay=0.2)] + tracker.factories(9, delay=0.001)[1:]

    await asyncio.wait_for(gather_bounded(factories, 2), timeout=1.0)

    assert tracker.started == list(range(9))


@pytest.mark.asyncio
async def test_gather_bounded_starts_nothing_beyond_the_count():
    tracker = _Tracker()

    results = await gather_bounded(tracker.factories(3), 64)

    assert results == [0, 10, 20]
    assert tracker.peak == 3


@pytest.mark.asyncio
async def test_gather_bounded_empty():
    assert await gather_bounded([], 4) == []


@pytest.mark.asyncio
async def test_gather_bounded_rejects_a_limit_below_one():
    with pytest.raises(ValueError):
        await gather_bounded([], 0)


@pytest.mark.asyncio
async def test_gather_bounded_raises_the_first_error_and_leaves_nothing_running():
    tracker = _Tracker()
    cancelled = []

    def _failing():
        async def _run():
            raise RuntimeError("boom")

        return _run

    def _watcher(index: int):
        async def _run():
            try:
                await asyncio.sleep(5)
            except asyncio.CancelledError:
                cancelled.append(index)
                raise

        return _run

    factories = [_watcher(0), _failing(), _watcher(2), _watcher(3)]

    with pytest.raises(RuntimeError, match="boom"):
        await asyncio.wait_for(gather_bounded(factories, 4), timeout=1.0)

    # Siblings are cancelled and drained before the error surfaces.
    await asyncio.sleep(0)
    assert sorted(cancelled) == [0, 2, 3]
    assert tracker.in_flight == 0


@pytest.mark.asyncio
async def test_gather_bounded_does_not_start_work_after_a_failure():
    started: list[int] = []

    def _factory(index: int):
        async def _run():
            started.append(index)
            await asyncio.sleep(0.01)
            if index == 1:
                raise ValueError("stop")

        return _run

    with pytest.raises(ValueError, match="stop"):
        await gather_bounded([_factory(index) for index in range(20)], 2)

    assert started == [0, 1]
