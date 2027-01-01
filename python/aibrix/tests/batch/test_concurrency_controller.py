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

import pytest

from aibrix.batch.client import (
    CapacitySignal,
    ConcurrencyOutcome,
    FixedConcurrencyController,
    InferenceError,
    InferenceErrorCode,
    LLMAdaptiveConcurrencyController,
    LLMAdaptiveConcurrencySettings,
    concurrency_outcome_from_result,
)
from aibrix.batch.client.engine import _CapacityScaledConcurrencyController


def test_llm_controller_ignores_isolated_overload_error():
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=128,
        max_limit=128,
    )
    overload = ConcurrencyOutcome(
        success=False,
        status_code=429,
        error_code=InferenceErrorCode.HTTP_ERROR.value,
        retryable=True,
    )

    controller.on_complete(overload)
    for _ in range(127):
        controller.on_complete(ConcurrencyOutcome(success=True))

    assert controller.limit() == 128


def test_llm_controller_reduces_once_per_overloaded_sample_window():
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=128,
        max_limit=128,
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)

    for _ in range(128):
        controller.on_complete(overload)
    assert controller.limit() == 115

    for _ in range(115):
        controller.on_complete(overload)
    assert controller.limit() == 103


def test_llm_controller_uses_additive_increase_after_overload():
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=128,
        max_limit=128,
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    healthy = ConcurrencyOutcome(success=True)

    for outcome in [*([overload] * 16), *([healthy] * 112)]:
        controller.on_complete(outcome)
    assert controller.limit() == 115

    for _ in range(7):
        controller.on_complete(healthy)
    assert controller.limit() == 115

    controller.on_complete(healthy)
    assert controller.limit() == 116

    for _ in range(96):
        controller.on_complete(healthy)
    assert controller.limit() == 128


def test_llm_controller_adapts_probe_increase_to_current_limit():
    settings = LLMAdaptiveConcurrencySettings(healthy_window=2)
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=4,
        max_limit=64,
        settings=settings,
    )
    healthy = ConcurrencyOutcome(success=True)

    controller.on_complete(healthy)
    assert controller.limit() == 4

    controller.on_complete(healthy)
    assert controller.limit() == 5

    for _ in range(2):
        controller.on_complete(healthy)
    assert controller.limit() == 7


def test_llm_controller_uses_configured_increase_after_decrease():
    settings = LLMAdaptiveConcurrencySettings(
        healthy_window=2,
        additive_increase=4,
        overload_decrease_factor=0.5,
    )
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=8,
        max_limit=16,
        settings=settings,
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    healthy = ConcurrencyOutcome(success=True)

    for _ in range(8):
        controller.on_complete(overload)
    assert controller.limit() == 4

    for _ in range(2):
        controller.on_complete(healthy)
    assert controller.limit() == 8


def test_llm_controller_honors_configured_min_limit():
    settings = LLMAdaptiveConcurrencySettings(
        min_limit=4,
        healthy_window=4,
        overload_decrease_factor=0.5,
    )
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=32,
        max_limit=32,
        settings=settings,
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)

    for _ in range(96):
        controller.on_complete(overload)

    assert controller.limit() == 4


def test_llm_controller_ignores_non_retryable_client_error():
    controller = LLMAdaptiveConcurrencyController(initial_limit=8, max_limit=8)

    controller.on_complete(
        ConcurrencyOutcome(
            success=False,
            status_code=400,
            error_code=InferenceErrorCode.HTTP_ERROR.value,
            retryable=False,
        )
    )

    assert controller.limit() == 8


def test_llm_controller_reduces_on_slow_e2e_tpot():
    settings = LLMAdaptiveConcurrencySettings(target_e2e_tpot_seconds=0.1)
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=8, max_limit=8, settings=settings
    )
    outcome = concurrency_outcome_from_result(
        {
            "usage": {
                "prompt_tokens": 10,
                "completion_tokens": 10,
            }
        },
        None,
        latency_seconds=2.0,
    )

    controller.on_complete(outcome)

    assert outcome.e2e_tpot_seconds == 0.2
    assert controller.limit() == 6


def test_llm_controller_recovers_after_healthy_window():
    settings = LLMAdaptiveConcurrencySettings(
        healthy_window=2,
        target_e2e_tpot_seconds=0.1,
    )
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=4, max_limit=4, settings=settings
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    controller.on_complete(overload)
    controller.on_complete(overload)
    controller.on_complete(ConcurrencyOutcome(success=True))
    controller.on_complete(ConcurrencyOutcome(success=True))
    assert controller.limit() == 3

    healthy = ConcurrencyOutcome(success=True, e2e_tpot_seconds=0.05)
    controller.on_complete(healthy)
    assert controller.limit() == 3
    controller.on_complete(healthy)
    assert controller.limit() == 4


def test_llm_controller_clamps_to_updated_max_and_regrows():
    settings = LLMAdaptiveConcurrencySettings(healthy_window=1)
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=8,
        max_limit=8,
        settings=settings,
    )

    controller.set_max_limit(4)
    assert controller.limit() == 4

    controller.set_max_limit(8)
    assert controller.limit() == 4
    controller.on_complete(ConcurrencyOutcome(success=True))
    assert controller.limit() == 5


def test_llm_controller_waits_for_warmup_before_relative_slowdown():
    settings = LLMAdaptiveConcurrencySettings(
        relative_slowdown_warmup=2,
        relative_slowdown_factor=1.5,
    )
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=8, max_limit=8, settings=settings
    )

    controller.on_complete(ConcurrencyOutcome(success=True, tpot_seconds=0.01))
    controller.on_complete(ConcurrencyOutcome(success=True, tpot_seconds=0.10))
    assert controller.limit() == 8

    controller.on_complete(ConcurrencyOutcome(success=True, tpot_seconds=0.10))
    assert controller.limit() == 6


def test_llm_controller_adds_backoff_after_overloaded_sample_window():
    settings = LLMAdaptiveConcurrencySettings(
        healthy_window=2,
        failure_backoff_after=2,
        failure_backoff_base_seconds=0.5,
        failure_backoff_max_seconds=2.0,
    )
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=2, max_limit=4, settings=settings
    )

    controller.on_complete(
        ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    )
    assert controller.admission_delay_seconds() == 0.0
    controller.on_complete(
        ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    )
    delay = controller.admission_delay_seconds()
    assert 0.0 < delay <= 0.5

    controller.on_complete(ConcurrencyOutcome(success=True))
    assert controller.admission_delay_seconds() == 0.0


@pytest.mark.parametrize(
    "error_count,base,maximum,expected,expected_limit",
    [
        (2, 0.5, 10.0, 0.5, 1),
        (3, 0.5, 10.0, 1.0, 2),
        (6, 0.5, 10.0, 8.0, 5),
        (7, 0.5, 10.0, 10.0, 6),
        (1026, 0.5, 10.0, 10.0, 923),
        (4096, 0.5, 10.0, 10.0, 3686),
        (4096, 0.0, 10.0, 0.0, 3686),
        (4096, 0.5, 0.0, 0.0, 3686),
        (1026, float.fromhex("0x0.0000000000001p-1022"), 10.0, 2.0**-50, 923),
    ],
)
def test_llm_controller_backoff_handles_large_overload_windows(
    monkeypatch, error_count, base, maximum, expected, expected_limit
):
    monkeypatch.setattr("aibrix.batch.client.concurrency.monotonic", lambda: 0.0)
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=error_count,
        max_limit=error_count,
        settings=LLMAdaptiveConcurrencySettings(
            healthy_window=1,
            failure_backoff_base_seconds=base,
            failure_backoff_max_seconds=maximum,
        ),
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)

    for _ in range(error_count):
        controller.on_complete(overload)

    assert controller.admission_delay_seconds() == expected
    assert controller.limit() == expected_limit

    controller.on_complete(ConcurrencyOutcome(success=True))
    assert controller.admission_delay_seconds() == 0.0


def test_llm_controller_backoff_with_large_healthy_window(monkeypatch):
    monkeypatch.setattr("aibrix.batch.client.concurrency.monotonic", lambda: 0.0)
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=32,
        max_limit=32,
        settings=LLMAdaptiveConcurrencySettings(healthy_window=2048),
    )
    overload = ConcurrencyOutcome(success=False, status_code=429, retryable=True)

    for _ in range(2048):
        controller.on_complete(overload)

    assert controller.limit() == 28
    assert controller.admission_delay_seconds() == 10.0


def test_concurrency_outcome_preserves_error_metadata():
    err = InferenceError(
        InferenceErrorCode.HTTP_ERROR,
        "unavailable",
        status_code=503,
        retryable=True,
    )

    outcome = concurrency_outcome_from_result(None, err, latency_seconds=0.25)

    assert outcome.success is False
    assert outcome.status_code == 503
    assert outcome.retryable is True
    assert outcome.error_code == InferenceErrorCode.HTTP_ERROR.value


def test_concurrency_outcome_extracts_nested_llm_latency_metrics():
    outcome = concurrency_outcome_from_result(
        {
            "usage": {
                "input_tokens": 7,
                "output_tokens": 5,
            },
            "metrics": {
                "time_to_first_token_ms": 120,
            },
            "timings": {
                "time_per_output_token_ms": 25,
            },
        },
        None,
        latency_seconds=0.5,
    )

    assert outcome.success is True
    assert outcome.prompt_tokens == 7
    assert outcome.output_tokens == 5
    assert outcome.ttft_seconds == 0.12
    assert outcome.tpot_seconds == 0.025
    assert outcome.e2e_tpot_seconds == 0.1


def _capacity_scaled(
    *,
    initial_capacity: int,
    initial_limit: int,
    full_max_limit: int,
    configured_capacity: int = 5,
    settings: LLMAdaptiveConcurrencySettings | None = None,
):
    controller = LLMAdaptiveConcurrencyController(
        initial_limit=initial_limit,
        max_limit=full_max_limit,
        settings=settings,
    )
    scaled = _CapacityScaledConcurrencyController(
        controller,
        configured_capacity=configured_capacity,
        full_max_limit=full_max_limit,
        capacity=CapacitySignal(count=initial_capacity),
    )
    return controller, scaled


def test_capacity_growth_raises_limit_to_new_endpoint_count():
    _, scaled = _capacity_scaled(
        initial_capacity=1, initial_limit=1, full_max_limit=384
    )
    assert scaled.limit() == 1

    scaled.update_capacity(CapacitySignal(count=5, version=1))

    assert scaled.limit() == 5


def test_capacity_growth_scales_limit_with_capacity_ratio():
    _, scaled = _capacity_scaled(
        initial_capacity=3, initial_limit=12, full_max_limit=384
    )
    assert scaled.limit() == 12

    scaled.update_capacity(CapacitySignal(count=5, version=1))

    assert scaled.limit() == 20


def test_capacity_growth_raise_stays_within_scaled_max_limit():
    # 3 of 5 endpoints scale the max limit 16 to 10; 5 of 5 restore 16.
    _, scaled = _capacity_scaled(
        initial_capacity=3, initial_limit=10, full_max_limit=16
    )
    assert scaled.limit() == 10

    scaled.update_capacity(CapacitySignal(count=5, version=1))

    assert scaled.limit() == 16  # ceil(10 * 5 / 3) = 17 is capped.


def test_capacity_shrink_only_clamps_limit_as_before():
    controller, scaled = _capacity_scaled(
        initial_capacity=5, initial_limit=20, full_max_limit=20
    )
    reference = LLMAdaptiveConcurrencyController(initial_limit=20, max_limit=20)

    scaled.update_capacity(CapacitySignal(count=2, version=1))
    reference.set_max_limit(8)

    assert scaled.limit() == reference.limit() == 8
    assert controller._probing is reference._probing

    scaled.update_capacity(CapacitySignal(count=5, version=2))
    assert scaled.limit() == 20  # ceil(8 * 5 / 2) = 20 regains the loss.


def test_capacity_flap_returns_limit_to_its_earlier_value():
    # 40 sits below the scaled max of 64, so dropping to 7 of 8 endpoints does
    # not clamp it. The recovery must not scale it up as though it had.
    _, scaled = _capacity_scaled(
        initial_capacity=8,
        initial_limit=40,
        full_max_limit=64,
        configured_capacity=8,
    )
    assert scaled.limit() == 40

    scaled.update_capacity(CapacitySignal(count=7, version=1))
    assert scaled.limit() == 35  # 40 * 7 / 8

    scaled.update_capacity(CapacitySignal(count=8, version=2))
    assert scaled.limit() == 40  # ceil(35 * 8 / 7), back where it started


def test_repeated_capacity_flaps_do_not_drift_the_limit():
    _, scaled = _capacity_scaled(
        initial_capacity=8,
        initial_limit=40,
        full_max_limit=64,
        configured_capacity=8,
    )

    for version in range(1, 7):
        scaled.update_capacity(
            CapacitySignal(count=7 if version % 2 else 8, version=version)
        )

    assert scaled.limit() == 40


def test_capacity_growth_from_zero_raises_to_endpoint_count():
    _, scaled = _capacity_scaled(
        initial_capacity=0, initial_limit=1, full_max_limit=384
    )

    scaled.update_capacity(CapacitySignal(count=3, version=1))

    assert scaled.limit() == 3


def test_capacity_growth_keeps_additive_increase_after_decrease():
    settings = LLMAdaptiveConcurrencySettings(healthy_window=8, additive_increase=1)
    # 1 of 4 endpoints scales the max limit 40 to 10.
    controller, scaled = _capacity_scaled(
        initial_capacity=1,
        initial_limit=10,
        full_max_limit=40,
        configured_capacity=4,
        settings=settings,
    )
    overload = ConcurrencyOutcome(success=False, status_code=503, retryable=True)
    for _ in range(10):
        scaled.on_complete(overload)
    assert scaled.limit() == 9
    assert controller._probing is False

    scaled.update_capacity(CapacitySignal(count=2, version=1))
    assert scaled.limit() == 18  # ceil(9 * 2 / 1)
    assert controller._probing is False

    for _ in range(8):
        scaled.on_complete(ConcurrencyOutcome(success=True))
    # Additive +1, not the probing step of +max(1, ceil(18 * 25%)) = +5.
    assert scaled.limit() == 19


def test_capacity_growth_leaves_fixed_controller_behavior_unchanged():
    scaled = _CapacityScaledConcurrencyController(
        FixedConcurrencyController(20),
        configured_capacity=5,
        full_max_limit=20,
        capacity=CapacitySignal(count=1),
    )
    assert scaled.limit() == 4

    scaled.update_capacity(CapacitySignal(count=5, version=1))

    assert scaled.limit() == 20
