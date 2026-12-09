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
from typing import Any, Awaitable, Callable, Iterable, List, TypeVar, cast

T = TypeVar("T")


async def gather_bounded(
    factories: Iterable[Callable[[], Awaitable[T]]], limit: int
) -> List[T]:
    """Await the given work with at most ``limit`` of it in flight.

    Like ``asyncio.gather``, for a fan-out whose size comes from the workload
    rather than from a bound. The window is rolling, so a slow item does not
    hold the rest back, and results keep the order given. Takes factories, not
    coroutines, so the awaitables are not all created up front. On the first
    failure the siblings are cancelled and drained before it is re-raised.

    Raises:
        ValueError: If ``limit`` is below 1
    """
    if limit < 1:
        raise ValueError("limit must be at least 1")

    queued = list(factories)
    if not queued:
        return []

    results: List[Any] = [None] * len(queued)
    running: dict[asyncio.Future, int] = {}
    next_index = 0

    def _start_next() -> bool:
        nonlocal next_index
        if next_index >= len(queued):
            return False
        index = next_index
        next_index += 1
        running[asyncio.ensure_future(queued[index]())] = index
        return True

    for _ in range(min(limit, len(queued))):
        _start_next()

    while running:
        done, _ = await asyncio.wait(set(running), return_when=asyncio.FIRST_COMPLETED)
        try:
            for task in done:
                results[running.pop(task)] = task.result()
        except BaseException:
            for task in running:
                task.cancel()
            await asyncio.gather(*running, return_exceptions=True)
            raise
        for _ in range(len(done)):
            if not _start_next():
                break

    return cast(List[T], results)
