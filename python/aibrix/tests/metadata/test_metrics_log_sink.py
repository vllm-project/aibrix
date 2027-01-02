# Copyright 2026 The Aibrix Team.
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

import json
import logging

import pytest

from aibrix.metadata.core.httpx_client import HTTPXClientWrapper
from aibrix.metadata.core.json_profiler import JsonProfiler
from aibrix.metadata.core.metrics import (
    FanoutSink,
    LogSink,
    MetricsConfig,
    metrics_names,
    setup_metrics,
    shutdown_metrics,
)
from aibrix.metadata.core.metrics.sink import GlobalEmitter, T


def _payloads_for_metric(caplog, metric_name):
    payloads = []
    for record in caplog.records:
        payload = json.loads(record.message)
        if payload.get("metric_name") == metric_name:
            payloads.append(payload)
    return payloads


def test_fanout_sink_isolates_child_emit_failures():
    class FailingSink:
        def counter(self, name, value, *tags):
            raise RuntimeError("metrics sink failed")

        gauge = counter
        timer = counter
        store = counter
        rate = counter

        def close(self):
            return None

    class RecordingSink:
        def __init__(self):
            self.samples = []

        def _record(self, metric_type, name, value, *tags):
            self.samples.append((metric_type, name, value, tags))

        def counter(self, name, value, *tags):
            self._record("counter", name, value, *tags)

        def gauge(self, name, value, *tags):
            self._record("gauge", name, value, *tags)

        def timer(self, name, value, *tags):
            self._record("timer", name, value, *tags)

        def store(self, name, value, *tags):
            self._record("store", name, value, *tags)

        def rate(self, name, value, *tags):
            self._record("rate", name, value, *tags)

        def close(self):
            return None

    recording = RecordingSink()
    sink = FanoutSink((FailingSink(), recording))

    sink.gauge("metadata.example.metric", 1.0, T("tag", "value"))

    assert recording.samples == [
        ("gauge", "metadata.example.metric", 1.0, (T("tag", "value"),))
    ]


def test_global_emitter_isolates_single_sink_failures_with_rate_limited_logs(
    caplog,
    monkeypatch,
):
    class FailingSink:
        def counter(self, name, value, *tags):
            raise RuntimeError(f"metrics sink failed for {name}")

        gauge = counter
        timer = counter
        store = counter
        rate = counter

        def close(self):
            raise RuntimeError("metrics sink close failed")

    timestamps = iter((0.0, 10.0, 61.0))
    monkeypatch.setattr(
        "aibrix.metadata.core.metrics.sink.perf_counter",
        lambda: next(timestamps),
    )
    emitter = GlobalEmitter(failure_log_interval_seconds=60.0)
    emitter.set_sink(FailingSink())

    with caplog.at_level(logging.ERROR):
        emitter.gauge("metadata.example.first", 1.0)
        emitter.counter("metadata.example.suppressed", 1.0)
        emitter.timer("metadata.example.third", 1.0)

    records = [
        record
        for record in caplog.records
        if "Metrics sink failed during global emission" in record.message
    ]
    assert len(records) == 2


def test_log_sink_logs_included_metric(caplog):
    sink = LogSink(include_patterns=("metadata.batch.finalize.*",), exclude_patterns=())

    with caplog.at_level(logging.INFO):
        sink.timer(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION,
            12.5,
            T("stage", "total"),
        )

    assert len(caplog.records) == 1
    payload = json.loads(caplog.records[0].message)
    assert payload["event"] == "Metric sink sample"
    assert payload["metric_type"] == "timer"
    assert (
        payload["metric_name"]
        == metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION
    )
    assert payload["metric_value"] == 12.5
    assert payload["metric_tags"] == {"stage": "total"}


def test_log_sink_aggregates_httpx_numeric_metrics(caplog):
    sink = LogSink(include_patterns=("metadata.http.client.telemetry.*",))
    base_tags = (
        T("event", "HTTPX client telemetry summary"),
        T("client_id", "client-1"),
        T("purpose", "batch_runtime_http"),
        T("final", "false"),
        T("is_closed", "false"),
        T("log_context", "client_id,purpose,final,is_closed"),
        T("log_context_bool", "final,is_closed"),
    )

    with caplog.at_level(logging.INFO):
        sink.gauge(
            "metadata.http.client.telemetry.started_qps",
            1.5,
            *base_tags,
            T("log_field", "started_qps"),
        )
        sink.gauge(
            "metadata.http.client.telemetry.exception_count",
            2,
            *base_tags,
            T("log_map", "exception_types"),
            T("log_key", "TimeoutError"),
        )
        sink.gauge(
            "metadata.http.client.telemetry.latency_bucket_count",
            3,
            *base_tags,
            T("log_list", "latency_histogram"),
            T("log_index", "1"),
        )
        sink.gauge(
            "metadata.http.client.telemetry.summary",
            1.0,
            *base_tags,
            T("flush", "true"),
        )

    payload = json.loads(caplog.records[-1].message)
    assert payload["event"] == "HTTPX client telemetry summary"
    assert payload["metric_name"] == "metadata.http.client.telemetry.summary"
    assert payload["client_id"] == "client-1"
    assert payload["purpose"] == "batch_runtime_http"
    assert payload["final"] is False
    assert payload["is_closed"] is False
    assert payload["started_qps"] == 1.5
    assert payload["exception_types"] == {"TimeoutError": 2}
    assert payload["latency_histogram"] == [0, 3]


def test_log_sink_converts_empty_context_tag_to_null(caplog):
    sink = LogSink(include_patterns=("metadata.http.client.telemetry.*",))

    with caplog.at_level(logging.INFO):
        sink.gauge(
            "metadata.http.client.telemetry.summary",
            1.0,
            T("event", "HTTPX client telemetry summary"),
            T("client_id", "client-1"),
            T("purpose", ""),
            T("log_context", "client_id,purpose"),
            T("log_context_null_if_empty", "purpose"),
            T("flush", "true"),
        )

    payload = json.loads(caplog.records[-1].message)
    assert payload["purpose"] is None


@pytest.mark.parametrize("fields", ["{", "[]", "null", '{"event":"other","count":99}'])
def test_invalid_log_fields_preserve_pending_metrics_and_defaults(caplog, fields):
    sink = LogSink(include_patterns=["test.*"])
    tags = (T("event", "summary"), T("job_id", "A"))
    with caplog.at_level(logging.INFO):
        sink.gauge("test.count", 3, *tags, T("log_field", "count"))
        sink.gauge(
            "test.summary",
            1,
            *tags,
            T("log_fields", fields),
            T("log_default_map", "stages"),
            T("flush", "true"),
        )

    [payload] = _payloads_for_metric(caplog, "test.summary")
    assert payload["event"] == "summary"
    assert payload["job_id"] == "A"
    assert payload["count"] == 3
    assert payload["stages"] == {}


def test_log_sink_applies_flush_defaults(caplog):
    sink = LogSink(include_patterns=("metadata.json.telemetry.*",))

    with caplog.at_level(logging.INFO):
        sink.gauge(
            "metadata.json.telemetry.summary",
            1.0,
            T("event", "JSON profiler telemetry summary"),
            T("purpose", "json"),
            T("log_context", "purpose"),
            T("log_default_null", "avg_latency_seconds,p90_latency_seconds"),
            T("log_default_map", "exception_types"),
            T("flush", "true"),
        )

    payload = json.loads(caplog.records[-1].message)
    assert payload["avg_latency_seconds"] is None
    assert payload["p90_latency_seconds"] is None
    assert payload["exception_types"] == {}


def test_log_sink_aggregates_batch_finalize_numeric_metrics_once(caplog):
    sink = LogSink(include_patterns=("metadata.batch.finalize.*",))
    base_tags = (
        T("event", "Batch finalize telemetry summary"),
        T("job_id", "job-1"),
        T("log_context", "job_id"),
        T("log_group", "job-1"),
    )

    with caplog.at_level(logging.INFO):
        sink.timer(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION,
            12.5,
            *base_tags,
            T("stage", "list_metastore_keys"),
            T("log_map", "stage_duration_ms"),
            T("log_key", "list_metastore_keys"),
        )
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS,
            10.0,
            *base_tags,
            T("stage", "list_metastore_keys"),
            T("item", "keys"),
            T("log_nested_map", "stage_items"),
            T("log_outer", "list_metastore_keys"),
            T("log_inner", "keys"),
        )
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_FIELD,
            2.0,
            *base_tags,
            T("stage", "assemble_parts"),
            T("field", "output_parts"),
            T("log_nested_map", "stage_fields"),
            T("log_outer", "assemble_parts"),
            T("log_inner", "output_parts"),
        )
        sink.timer(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_TOTAL_DURATION,
            20.0,
            *base_tags,
            T("failed_finalize", "false"),
            T("log_field", "job_total_duration_ms"),
        )
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_SUMMARY,
            1.0,
            *base_tags,
            T("failed_finalize", "false"),
            T("log_context", "job_id,failed_finalize"),
            T("flush", "true"),
        )

    assert len(caplog.records) == 1
    payload = json.loads(caplog.records[0].message)
    assert payload["event"] == "Batch finalize telemetry summary"
    assert (
        payload["metric_name"]
        == metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_SUMMARY
    )
    assert payload["job_id"] == "job-1"
    assert payload["failed_finalize"] == "false"
    assert payload["stage_duration_ms"] == {
        "list_metastore_keys": 12.5,
    }
    assert payload["stage_items"] == {
        "list_metastore_keys": {"keys": 10.0},
    }
    assert payload["stage_fields"] == {
        "assemble_parts": {"output_parts": 2.0},
    }
    assert payload["job_total_duration_ms"] == 20.0


def test_log_sink_aggregates_batch_running_jobs_once(caplog):
    sink = LogSink(include_patterns=("metadata.batch.job.running",))
    base_tags = (
        T("event", "Batch running job summary"),
        T("log_context", ""),
        T("log_group", "batch_running_jobs"),
    )

    with caplog.at_level(logging.INFO):
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_JOB_RUNNING,
            3.0,
            *base_tags,
            T("state", "in_progress"),
            T("template_name", "gpu-h100"),
            T("gpu_type", "h100"),
            T("log_map", "running_jobs"),
            T("log_key", "in_progress|gpu-h100|h100"),
        )
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_JOB_RUNNING,
            1.0,
            *base_tags,
            T("state", "validating"),
            T("template_name", "gpu-h100"),
            T("gpu_type", "h100"),
            T("log_map", "running_jobs"),
            T("log_key", "validating|gpu-h100|h100"),
            T("flush", "true"),
        )

    assert len(caplog.records) == 1
    payload = json.loads(caplog.records[0].message)
    assert payload["event"] == "Batch running job summary"
    assert payload["metric_name"] == metrics_names.METRIC_METADATA_BATCH_JOB_RUNNING
    assert payload["running_jobs"] == {
        "in_progress|gpu-h100|h100": 3.0,
        "validating|gpu-h100|h100": 1.0,
    }


def test_log_sink_aggregates_loop_lag_metrics_once(caplog):
    sink = LogSink(include_patterns=("metadata.loop.lag.telemetry.*",))
    base_tags = (
        T("event", "Metadata event loop lag summary"),
        T("warn_threshold_exceeded", "true"),
        T("log_context", "warn_threshold_exceeded"),
        T("log_context_bool", "warn_threshold_exceeded"),
        T("log_group", "metadata_event_loop_lag"),
    )

    with caplog.at_level(logging.INFO):
        sink.gauge(
            "metadata.loop.lag.telemetry.window_s",
            30.0,
            *base_tags,
            T("log_field", "window_s"),
        )
        sink.gauge(
            "metadata.loop.lag.telemetry.samples",
            297.0,
            *base_tags,
            T("log_field", "samples"),
        )
        sink.gauge(
            "metadata.loop.lag.telemetry.p99_lag_ms",
            30.0,
            *base_tags,
            T("log_field", "p99_lag_ms"),
        )
        sink.gauge(
            metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY_SUMMARY,
            1.0,
            *base_tags,
            T("flush", "true"),
        )

    assert len(caplog.records) == 1
    payload = json.loads(caplog.records[0].message)
    assert payload["event"] == "Metadata event loop lag summary"
    assert payload["warn_threshold_exceeded"] is True
    assert (
        payload["metric_name"]
        == metrics_names.METRIC_METADATA_LOOP_LAG_TELEMETRY_SUMMARY
    )
    assert payload["window_s"] == 30.0
    assert payload["samples"] == 297.0
    assert payload["p99_lag_ms"] == 30.0


def test_log_sink_accumulates_repeated_batch_finalize_pages(caplog):
    sink = LogSink(include_patterns=("metadata.batch.finalize.*",))
    base_tags = (
        T("event", "Batch finalize telemetry summary"),
        T("job_id", "job-1"),
        T("log_context", "job_id"),
        T("log_group", "job-1"),
    )

    with caplog.at_level(logging.INFO):
        for value in (1000.0, 750.0):
            sink.gauge(
                metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS,
                value,
                *base_tags,
                T("stage", "read_completed_parts"),
                T("item", "requests"),
                T("log_nested_map", "stage_items"),
                T("log_outer", "read_completed_parts"),
                T("log_inner", "requests"),
            )
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_JOB_SUMMARY,
            1.0,
            *base_tags,
            T("failed_finalize", "false"),
            T("log_context", "job_id,failed_finalize"),
            T("flush", "true"),
        )

    payload = json.loads(caplog.records[0].message)
    assert payload["stage_items"] == {
        "read_completed_parts": {"requests": 1750.0},
    }


def test_log_sink_bounds_pending_aggregations(caplog):
    sink = LogSink(
        include_patterns=("metadata.batch.finalize.*",),
        max_pending_events=2,
    )

    with caplog.at_level(logging.WARNING):
        for job_id in ("job-1", "job-2", "job-3"):
            sink.timer(
                metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_DURATION,
                12.5,
                T("event", "Batch finalize telemetry summary"),
                T("job_id", job_id),
                T("log_context", "job_id"),
                T("log_group", job_id),
                T("log_map", "stage_duration_ms"),
                T("log_key", "list_metastore_keys"),
            )

    assert len(sink._pending) == 2
    assert (
        "Batch finalize telemetry summary",
        (("log_group", "job-1"),),
    ) not in sink._pending
    assert (
        "Batch finalize telemetry summary",
        (("log_group", "job-2"),),
    ) in sink._pending
    assert (
        "Batch finalize telemetry summary",
        (("log_group", "job-3"),),
    ) in sink._pending
    assert "Dropped pending log metric aggregation" in caplog.records[-1].message


def test_log_sink_aggregates_batch_job_latency_metrics_once(caplog):
    sink = LogSink(include_patterns=("metadata.batch.api.job.execution*ms",))
    base_tags = (
        T("event", "Batch job latency telemetry"),
        T("job_id", "job-1"),
        T("console_job_id", "console-1"),
        T("endpoint", "/v1/chat/completions"),
        T("completion_window", "86400"),
        T("log_context", "job_id,console_job_id,endpoint,completion_window"),
        T("log_group", "job-1"),
    )

    with caplog.at_level(logging.INFO):
        sink.timer(
            f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_PHASE_TIME}.ms",
            12.5,
            *base_tags,
            T("phase", "scheduling"),
            T("phase_order", "010"),
            T("log_map", "phase_duration_ms"),
            T("log_key", "scheduling"),
        )
        sink.timer(
            f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_PHASE_TIME}.ms",
            30.0,
            *base_tags,
            T("phase", "task_execution"),
            T("phase_order", "050"),
            T("log_map", "phase_duration_ms"),
            T("log_key", "task_execution"),
        )
        sink.timer(
            f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_PHASE_TIME}.ms",
            7.5,
            *base_tags,
            T("phase", "finalization"),
            T("phase_order", "060"),
            T("log_map", "phase_duration_ms"),
            T("log_key", "finalization"),
        )
        sink.timer(
            f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_TIME}.ms",
            50.0,
            *base_tags,
            T("finalize_type", "completed"),
            T("error_code", "none"),
            T(
                "log_context",
                "job_id,console_job_id,endpoint,completion_window,finalize_type,error_code",
            ),
            T("log_field", "execution_duration_ms"),
            T("log_default_map", "phase_duration_ms"),
            T("flush", "true"),
        )

    assert len(caplog.records) == 1
    payload = json.loads(caplog.records[0].message)
    assert payload["event"] == "Batch job latency telemetry"
    assert payload["metric_name"] == (
        f"{metrics_names.METRIC_METADATA_BATCH_API_JOB_EXECUTION_TIME}.ms"
    )
    assert payload["job_id"] == "job-1"
    assert payload["console_job_id"] == "console-1"
    assert payload["finalize_type"] == "completed"
    assert payload["error_code"] == "none"
    assert payload["phase_duration_ms"] == {
        "scheduling": 12.5,
        "task_execution": 30.0,
        "finalization": 7.5,
    }
    assert payload["execution_duration_ms"] == 50.0


def test_setup_metrics_routes_httpx_summary_through_log_sink(caplog):
    setup_metrics(
        MetricsConfig(
            log_enabled=True,
            log_include_patterns=["metadata.http.client.telemetry.*"],
        )
    )
    try:
        wrapper = HTTPXClientWrapper(
            client_id="configured-httpx-client",
            purpose="metrics_log_sink_httpx",
            telemetry_enabled=True,
            telemetry_interval_seconds=0,
        )
        wrapper._telemetry_stats.record_start(call_site="setup.metrics.httpx")
        wrapper._telemetry_stats.record_completion(
            call_site="setup.metrics.httpx",
            failed=False,
            latency_seconds=0.123,
            exception_type=None,
        )

        with caplog.at_level(logging.INFO):
            wrapper._emit_telemetry(final=False, elapsed=1.0)

        payloads = _payloads_for_metric(
            caplog,
            "metadata.http.client.telemetry.summary",
        )
        assert len(payloads) == 1
        payload = payloads[0]
        assert payload["event"] == "HTTP client telemetry summary"
        assert payload["client_id"] == "configured-httpx-client"
        assert payload["purpose"] == "metrics_log_sink_httpx"
        assert payload["completed"] == 1
        assert payload["exception_types"] == {}
        assert "completed_qps" in payload
        assert payload["final"] is False
        assert payload["is_closed"] is True
    finally:
        shutdown_metrics()


def test_setup_metrics_routes_json_summary_through_log_sink(caplog):
    setup_metrics(
        MetricsConfig(
            log_enabled=True,
            log_include_patterns=["metadata.json.telemetry.*"],
        )
    )
    try:
        profiler = JsonProfiler(
            purpose="metrics_log_sink_json",
            telemetry_enabled=True,
            telemetry_interval_seconds=0,
        )
        profiler.profile("decode_response", lambda: {"ok": True})

        with caplog.at_level(logging.INFO):
            profiler.emit_telemetry(final=False, elapsed=1.0)

        payloads = _payloads_for_metric(caplog, "metadata.json.telemetry.summary")
        assert len(payloads) == 1
        payload = payloads[0]
        assert payload["event"] == "JSON profiler telemetry summary"
        assert payload["purpose"] == "metrics_log_sink_json"
        assert payload["completed"] >= 1
        assert payload["exception_types"] == {}
        assert "completed_qps" in payload
        assert payload["final"] is False
    finally:
        shutdown_metrics()


def test_setup_metrics_routes_empty_httpx_summary_defaults_through_log_sink(caplog):
    setup_metrics(
        MetricsConfig(
            log_enabled=True,
            log_include_patterns=["metadata.http.client.telemetry.*"],
        )
    )
    try:
        wrapper = HTTPXClientWrapper(
            client_id="empty-httpx-client",
            purpose=None,
            telemetry_enabled=True,
            telemetry_interval_seconds=0,
        )

        with caplog.at_level(logging.INFO):
            wrapper._emit_telemetry(final=True, elapsed=1.0)

        payloads = _payloads_for_metric(
            caplog,
            "metadata.http.client.telemetry.summary",
        )
        assert len(payloads) == 1
        payload = payloads[0]
        assert payload["purpose"] is None
        assert payload["final"] is True
        assert payload["is_closed"] is True
        assert payload["avg_latency_seconds"] is None
        assert payload["p90_latency_seconds"] is None
        assert payload["exception_types"] == {}
    finally:
        shutdown_metrics()


def test_setup_metrics_routes_empty_json_summary_defaults_through_log_sink(caplog):
    setup_metrics(
        MetricsConfig(
            log_enabled=True,
            log_include_patterns=["metadata.json.telemetry.*"],
        )
    )
    try:
        profiler = JsonProfiler(
            purpose="empty-json",
            telemetry_enabled=True,
            telemetry_interval_seconds=0,
        )

        with caplog.at_level(logging.INFO):
            profiler.emit_telemetry(final=True, elapsed=1.0)

        payloads = _payloads_for_metric(caplog, "metadata.json.telemetry.summary")
        assert len(payloads) == 1
        payload = payloads[0]
        assert payload["final"] is True
        assert payload["avg_latency_seconds"] is None
        assert payload["p90_latency_seconds"] is None
        assert payload["exception_types"] == {}
    finally:
        shutdown_metrics()


def test_log_sink_exclude_overrides_include(caplog):
    sink = LogSink(
        include_patterns=("metadata.batch.finalize.*",),
        exclude_patterns=(metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS,),
    )

    with caplog.at_level(logging.INFO):
        sink.gauge(
            metrics_names.METRIC_METADATA_BATCH_FINALIZE_STAGE_ITEMS,
            1000.0,
            T("stage", "delete"),
        )

    assert caplog.records == []


def test_setup_metrics_attaches_log_sink():
    runtime = setup_metrics(
        MetricsConfig(
            log_enabled=True,
            log_include_patterns=["metadata.http.client.telemetry.*"],
        )
    )
    try:
        assert isinstance(runtime.sink, LogSink)
    finally:
        shutdown_metrics()


def test_setup_metrics_fans_out_prometheus_and_log_sink():
    runtime = setup_metrics(
        MetricsConfig(
            prometheus_enabled=True,
            log_enabled=True,
            log_include_patterns=["metadata.http.client.telemetry.*"],
        )
    )
    try:
        assert isinstance(runtime.sink, FanoutSink)
    finally:
        shutdown_metrics()
