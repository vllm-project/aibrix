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

import os
from typing import List, Optional

ENV_VARS_TRUE_VALUES = {"1", "ON", "YES", "TRUE"}


def _is_true(value: Optional[str]) -> bool:
    if value is None:
        return False
    return value.upper() in ENV_VARS_TRUE_VALUES


def _parse_list_str(value: Optional[str], sep: str = ",") -> Optional[List[str]]:
    if value is None:
        return None
    return [str(item).strip() for item in value.split(sep)]


def _parse_int_or_none(value: Optional[str]) -> Optional[int]:
    if value is None:
        return None
    return int(value)


def _parse_float(value: Optional[str], default: float) -> float:
    if value is None:
        return default
    try:
        return float(value)
    except ValueError:
        return default


# Model Download Related Config

# Downloader Default Directory
DOWNLOADER_LOCAL_DIR = os.getenv("DOWNLOADER_LOCAL_DIR", "/tmp/aibrix/models/")


DOWNLOADER_NUM_THREADS = int(os.getenv("DOWNLOADER_NUM_THREADS", "32"))
DOWNLOADER_PART_THRESHOLD = _parse_int_or_none(
    os.getenv("DOWNLOADER_PART_THRESHOLD", "67108864")
)  # 64MB
DOWNLOADER_PART_CHUNKSIZE = _parse_int_or_none(
    os.getenv("DOWNLOADER_PART_CHUNKSIZE", "67108864")
)  # 64MB
DOWNLOADER_ALLOW_FILE_SUFFIX = _parse_list_str(
    os.getenv("DOWNLOADER_ALLOW_FILE_SUFFIX")
)
# Small runtime-critical files (remote code, tokenizer vocabularies, chat
# templates) that are always downloaded when DOWNLOADER_ALLOW_FILE_SUFFIX is
# set, since that filter is meant to skip large weight files only. Without
# this, the documented "json, safetensors" filter silently drops files like
# `modeling_*.py` (breaking --trust-remote-code models, see #834),
# `merges.txt`/`tokenizer.model` and `chat_template.jinja`.
# Set to an empty value in DownloadExtraConfig to disable.
DOWNLOADER_ALWAYS_ALLOW_FILE_SUFFIX = _parse_list_str(
    os.getenv("DOWNLOADER_ALWAYS_ALLOW_FILE_SUFFIX", "py,txt,jinja,model,tiktoken")
)
DOWNLOADER_S3_MAX_IO_QUEUE = _parse_int_or_none(
    os.getenv("DOWNLOADER_S3_MAX_IO_QUEUE", "100")
)
DOWNLOADER_S3_IO_CHUNKSIZE = _parse_int_or_none(
    os.getenv("DOWNLOADER_S3_IO_CHUNKSIZE", "16777216")
)  # 16MB

DOWNLOADER_FORCE_DOWNLOAD = _is_true(os.getenv("DOWNLOADER_FORCE_DOWNLOAD", "0"))
DOWNLOADER_CHECK_FILE_EXIST = _is_true(os.getenv("DOWNLOADER_CHECK_FILE_EXIST", "1"))

# Downloader Regex
DOWNLOADER_S3_REGEX = r"^s3://"
DOWNLOADER_TOS_REGEX = r"^tos://"
DOWNLOADER_GCS_REGEX = r"^(gcs|gs)://"
DOWNLOADER_AZURE_REGEX = r"^az://"

# Downloader HuggingFace Envs
DOWNLOADER_HF_TOKEN = os.getenv("HF_TOKEN")
DOWNLOADER_HF_ENDPOINT = os.getenv("HF_ENDPOINT")
DOWNLOADER_HF_REVISION = os.getenv("HF_REVISION")

# Downloader TOS Envs
DOWNLOADER_TOS_VERSION = os.getenv("DOWNLOADER_TOS_VERSION", "v2")
DOWNLOADER_TOS_ACCESS_KEY = os.getenv("TOS_ACCESS_KEY")
DOWNLOADER_TOS_SECRET_KEY = os.getenv("TOS_SECRET_KEY")
DOWNLOADER_TOS_ENDPOINT = os.getenv("TOS_ENDPOINT")
DOWNLOADER_TOS_REGION = os.getenv("TOS_REGION")
DOWNLOADER_TOS_ENABLE_CRC = _is_true(os.getenv("TOS_ENABLE_CRC"))

# Downloader AWS S3 Envs
DOWNLOADER_AWS_ACCESS_KEY_ID = os.getenv("AWS_ACCESS_KEY_ID")
DOWNLOADER_AWS_SECRET_ACCESS_KEY = os.getenv("AWS_SECRET_ACCESS_KEY")
DOWNLOADER_AWS_ENDPOINT_URL = os.getenv("AWS_ENDPOINT_URL")
DOWNLOADER_AWS_REGION = os.getenv("AWS_REGION")

# Downloader Azure Blob Storage Envs
DOWNLOADER_AZURE_STORAGE_CONNECTION_STRING = os.getenv(
    "AZURE_STORAGE_CONNECTION_STRING"
)
DOWNLOADER_AZURE_STORAGE_ACCOUNT_NAME = os.getenv("AZURE_STORAGE_ACCOUNT_NAME")
DOWNLOADER_AZURE_STORAGE_ENDPOINT_SUFFIX = os.getenv(
    "AZURE_STORAGE_ENDPOINT_SUFFIX", "blob.core.windows.net"
)
DOWNLOADER_AZURE_STORAGE_SAS_TOKEN = os.getenv("AZURE_STORAGE_SAS_TOKEN")
DOWNLOADER_AZURE_STORAGE_ACCOUNT_KEY = os.getenv("AZURE_STORAGE_ACCOUNT_KEY")

# Staged parts read ahead while completing a small-parts multipart upload.
# Separate from StorageConfig.max_session_concurrency, which bounds a storage
# session's own operations. Values <= 1 read one staged part at a time.
STORAGE_PART_PREFETCH_CONCURRENCY = int(
    os.getenv("AIBRIX_STORAGE_PART_PREFETCH_CONCURRENCY", "64")
)

# Storage TOS Envs
STORAGE_TOS_VERSION = os.getenv("STORAGE_TOS_VERSION", "v2")
STORAGE_TOS_ACCESS_KEY = os.getenv("STORAGE_TOS_ACCESS_KEY")
STORAGE_TOS_SECRET_KEY = os.getenv("STORAGE_TOS_SECRET_KEY")
STORAGE_TOS_ENDPOINT = os.getenv("STORAGE_TOS_ENDPOINT")
STORAGE_TOS_REGION = os.getenv("STORAGE_TOS_REGION")
STORAGE_TOS_BUCKET = os.getenv("STORAGE_TOS_BUCKET")
STORAGE_TOS_ENABLE_CRC = _is_true(os.getenv("STORAGE_TOS_ENABLE_CRC"))

# Storage AWS S3 Envs
STORAGE_AWS_ACCESS_KEY_ID = os.getenv("STORAGE_AWS_ACCESS_KEY_ID")
STORAGE_AWS_SECRET_ACCESS_KEY = os.getenv("STORAGE_AWS_SECRET_ACCESS_KEY")
STORAGE_AWS_ENDPOINT_URL = os.getenv("STORAGE_AWS_ENDPOINT_URL")
STORAGE_AWS_REGION = os.getenv("STORAGE_AWS_REGION")
STORAGE_AWS_BUCKET = os.getenv("STORAGE_AWS_BUCKET")

# Storage Azure Blob Storage Envs
STORAGE_AZURE_CONNECTION_STRING = os.getenv(
    "STORAGE_AZURE_CONNECTION_STRING"
) or os.getenv("AZURE_STORAGE_CONNECTION_STRING")
STORAGE_AZURE_ACCOUNT_NAME = os.getenv("STORAGE_AZURE_ACCOUNT_NAME") or os.getenv(
    "AZURE_STORAGE_ACCOUNT_NAME"
)
STORAGE_AZURE_ACCOUNT_URL = os.getenv("STORAGE_AZURE_ACCOUNT_URL")
STORAGE_AZURE_ENDPOINT_SUFFIX = os.getenv("STORAGE_AZURE_ENDPOINT_SUFFIX") or os.getenv(
    "AZURE_STORAGE_ENDPOINT_SUFFIX", "blob.core.windows.net"
)
STORAGE_AZURE_CONTAINER = os.getenv("STORAGE_AZURE_CONTAINER") or os.getenv(
    "AZURE_STORAGE_CONTAINER"
)
STORAGE_AZURE_ACCOUNT_KEY = os.getenv("STORAGE_AZURE_ACCOUNT_KEY") or os.getenv(
    "AZURE_STORAGE_ACCOUNT_KEY"
)
STORAGE_AZURE_SAS_TOKEN = os.getenv("STORAGE_AZURE_SAS_TOKEN") or os.getenv(
    "AZURE_STORAGE_SAS_TOKEN"
)

# Storage Redis Envs
STORAGE_REDIS_HOST = os.getenv("STORAGE_REDIS_HOST") or os.getenv("REDIS_HOST")
STORAGE_REDIS_AVAILABLE = STORAGE_REDIS_HOST is not None
_STORAGE_REDIS_PORT = os.getenv("STORAGE_REDIS_PORT") or os.getenv("REDIS_PORT")
STORAGE_REDIS_PORT = int(_STORAGE_REDIS_PORT or "6379")
_STORAGE_REDIS_DB = os.getenv("STORAGE_REDIS_DB") or os.getenv("REDIS_DB")
STORAGE_REDIS_DB = int(_STORAGE_REDIS_DB or "0")
STORAGE_REDIS_PASSWORD = os.getenv("STORAGE_REDIS_PASSWORD") or os.getenv(
    "REDIS_PASSWORD"
)

# Database Redis Envs, other settings simply reuse Storage Redis Envs
DB_REDIS_PREFIX = os.getenv("DB_REDIS_PREFIX", "")

BATCH_JOB_POOL_SIZE = int(os.getenv("AIBRIX_BATCH_JOB_POOL_SIZE", "10"))
BATCH_ERROR_INJECTION_ENABLED = _is_true(
    os.getenv("AIBRIX_BATCH_ERROR_INJECTION_ENABLED", "0")
)
# Number of job input requests whose locks are acquired concurrently ahead of
# processing. Values <= 1 lock one request at a time.
BATCH_INPUT_LOCK_PREFETCH = int(os.getenv("AIBRIX_BATCH_INPUT_LOCK_PREFETCH", "32"))
# Controls how many additional times a batch job runtime session retries the
# provision/reconnect bracket after a session setup failure.
BATCH_SESSION_RETRY_ATTEMPTS = int(
    os.getenv("AIBRIX_BATCH_SESSION_RETRY_ATTEMPTS", "5")
)
# Controls the initial exponential-backoff sleep, in seconds, between failed
# batch job runtime session attempts.
BATCH_SESSION_RETRY_BASE_DELAY_S = float(
    os.getenv("AIBRIX_BATCH_SESSION_RETRY_BASE_DELAY_S", "2.0")
)
# Caps the exponential-backoff sleep, in seconds, between failed batch job
# runtime session attempts.
BATCH_SESSION_RETRY_MAX_DELAY_S = float(
    os.getenv("AIBRIX_BATCH_SESSION_RETRY_MAX_DELAY_S", "60.0")
)
BATCH_SESSION_LIVENESS_FAILURE_THRESHOLD = int(
    os.getenv("AIBRIX_BATCH_SESSION_LIVENESS_FAILURE_THRESHOLD", "5")
)
# When enabled, graceful metadata service shutdown detaches active job runtimes
# (and releases their ownership lease) instead of tearing them down, so a
# replacement metadata service can reconnect without a cold start. Disabled by
# default to avoid leaking provisioned workloads on permanent shutdown.
BATCH_DETACH_RUNTIME_ON_SHUTDOWN = _is_true(
    os.getenv("AIBRIX_BATCH_DETACH_RUNTIME_ON_SHUTDOWN", "0")
)

# Metric Standardizing Related Config
# Scrape config
METRIC_SCRAPE_PATH = os.getenv("METRIC_SCRAPE_PATH", "/metrics")

# Runtime Metric config
PROMETHEUS_MULTIPROC_DIR = os.getenv("PROMETHEUS_MULTIPROC_DIR", "/tmp/aibrix/metrics/")

METRICS_SERVICE_NAME = os.getenv("METRICS_SERVICE_NAME", "aibrix-metadata")
METRICS_PROMETHEUS_ENABLED = _is_true(os.getenv("METRICS_PROMETHEUS_ENABLED", "0"))
METRICS_STATSD_ADDR = os.getenv("METRICS_STATSD_ADDR", "")
METRICS_STATSITE_ADDR = os.getenv("METRICS_STATSITE_ADDR", "")
METRICS_DOGSTATSD_ADDR = os.getenv("METRICS_DOGSTATSD_ADDR", "")
# OpenTSDB deployments must allow at least 8 tags per data point
# (`tsd.storage.max_tags >= 8`) for AIBrix metadata telemetry.
METRICS_OPENTSDB_ADDR = os.getenv("METRICS_OPENTSDB_ADDR", "")
METRICS_OPENTSDB_PREFIX = os.getenv("METRICS_OPENTSDB_PREFIX", "")
METRICS_OPENTSDB_TIMEOUT_SECONDS = _parse_float(
    os.getenv("METRICS_OPENTSDB_TIMEOUT_SECONDS"),
    0.2,
)
METRICS_DOGSTATSD_TAGS = [
    item
    for item in (_parse_list_str(os.getenv("METRICS_DOGSTATSD_TAGS")) or [])
    if item
]
METRICS_LOG_ENABLED = _is_true(os.getenv("METRICS_LOG_ENABLED", "0"))
DEFAULT_METRICS_LOG_INCLUDE = [
    # Controlled by METADATA_SERVICE_TELEMETRY_ENABLE and
    # METADATA_SERVICE_TELEMETRY_INTERVAL_SECONDS.
    "metadata.metrics.emit.*",
    "metadata.process.*",
    "metadata.gc.*",
    "metadata.loop.lag.telemetry.*",
    # Controlled by AIBRIX_HTTPX_CLIENT_TELEMETRY_ENABLED and
    # AIBRIX_HTTPX_CLIENT_TELEMETRY_INTERVAL_SECONDS.
    "metadata.http.client.telemetry.*",
    # Controlled by AIBRIX_BATCH_DISPATCH_TELEMETRY_ENABLED and
    # AIBRIX_BATCH_DISPATCH_TELEMETRY_INTERVAL_SECONDS.
    "metadata.batch.dispatch.telemetry.*",
    # "metadata.batch.job.running",
    # Controlled by AIBRIX_JSON_PROFILER_TELEMETRY_ENABLED and
    # AIBRIX_JSON_PROFILER_TELEMETRY_INTERVAL_SECONDS.
    "metadata.json.telemetry.*",
    # Controlled by BATCH_FINALIZE_TELEMETRY_ENABLED.
    "metadata.batch.finalize.*",
]
METRICS_LOG_INCLUDE = [
    item
    for item in (
        _parse_list_str(
            os.getenv("METRICS_LOG_INCLUDE", ",".join(DEFAULT_METRICS_LOG_INCLUDE))
        )
        or []
    )
    if item
]
METRICS_LOG_EXCLUDE = [
    item for item in (_parse_list_str(os.getenv("METRICS_LOG_EXCLUDE")) or []) if item
]

# HTTP metrics collector transformation config.
#
# When enabled, HTTPCollector applies the configured standardization rules to
# scraped Prometheus text before exposing metrics. When disabled, HTTPCollector
# forces raw passthrough and returns scraped metrics unchanged.
METRICS_ENABLE_TRANSFORMATION = _is_true(
    os.getenv("METRICS_ENABLE_TRANSFORMATION", "1")
)
# Explicit raw passthrough bypasses transformation even when transformation is
# globally enabled. This is useful when scraping endpoints that already expose
# the desired metric names/labels or when debugging transformation rules.
METRICS_RAW_PASSTHROUGH_MODE = _is_true(os.getenv("METRICS_RAW_PASSTHROUGH_MODE", "0"))

# Inference Engine Config
INFERENCE_ENGINE = os.getenv("INFERENCE_ENGINE", "vllm")
INFERENCE_ENGINE_VERSION = os.getenv("INFERENCE_ENGINE_VERSION", "0.6.1")
INFERENCE_ENGINE_ENDPOINT = os.getenv(
    "INFERENCE_ENGINE_ENDPOINT", "http://localhost:8000"
)
INFERENCE_ENGINE_API_KEY = os.getenv("INFERENCE_ENGINE_API_KEY")
INFERENCE_TASK_TIMEOUT = int(os.getenv("INFERENCE_TASK_TIMEOUT", "600"))

# Metadata service telemetry config.
#
# When enabled, metadata metrics are wrapped by SystemTelemetry. Each emitted
# metric records metric-pipeline cost, and periodic snapshots are sent through
# the configured metrics sinks. With METRICS_LOG_ENABLED, those snapshots become
# structured log records that can be collected into CSV artifacts. With
# Prometheus/OpenTSDB enabled, the same samples are exported as dashboard metrics.
METADATA_SERVICE_TELEMETRY_ENABLE = _is_true(
    os.getenv("METADATA_SERVICE_TELEMETRY_ENABLE", "0")
)
METADATA_SERVICE_TELEMETRY_INTERVAL_SECONDS = max(
    _parse_float(
        os.getenv("METADATA_SERVICE_TELEMETRY_INTERVAL_SECONDS"),
        15.0,
    ),
    15.0,
)

# Metadata service HTTPX client config.
#
# Telemetry helps diagnose client-side load and failure modes in the shared
# metadata HTTPX AsyncClient: request volume, concurrency, latency, and
# exception spikes become visible in logs without requiring a separate metrics
# backend. These settings are referenced when `metadata.app.build_app()`
# instantiates the shared `HTTPClient`, when
# `metadata.app.build_app_arg_parser()` exposes CLI defaults, and when
# `metadata.core.httpx_client` falls back to env-backed telemetry defaults.
#
# Metadata shared HTTPX AsyncClient timeout in seconds.
CORE_HTTPX_ASYNC_CLIENT_TIMEOUT_SECOND = _parse_float(
    os.getenv("AIBRIX_HTTPX_ASYNC_CLIENT_TIMEOUT_SECOND"),
    10.0,
)
# Metadata shared HTTPX AsyncClient telemetry logging toggle.
CORE_HTTPX_ASYNC_CLIENT_TELEMETRY_ENABLED = _is_true(
    os.getenv("AIBRIX_HTTPX_CLIENT_TELEMETRY_ENABLED", "0")
)
# Metadata shared HTTPX AsyncClient telemetry emission interval in seconds.
CORE_HTTPX_ASYNC_CLIENT_TELEMETRY_INTERVAL_SECONDS = max(
    _parse_float(
        os.getenv("AIBRIX_HTTPX_CLIENT_TELEMETRY_INTERVAL_SECONDS"),
        15.0,
    ),
    15.0,
)
BATCH_RUNTIME_HTTP_CLIENT = os.getenv(
    "AIBRIX_BATCH_RUNTIME_HTTP_CLIENT",
    "aiohttp_client",
)

# Lightweight JSON CPU-cost profiler used by batch stress experiments. It is
# disabled by default and only logs aggregated latency windows when enabled.
JSON_PROFILER_TELEMETRY_ENABLED = _is_true(
    os.getenv("AIBRIX_JSON_PROFILER_TELEMETRY_ENABLED", "0")
)
JSON_PROFILER_TELEMETRY_INTERVAL_SECONDS = max(
    _parse_float(
        os.getenv("AIBRIX_JSON_PROFILER_TELEMETRY_INTERVAL_SECONDS"),
        60.0,
    ),
    15.0,
)

# Batch dispatch engine telemetry used by stress experiments. It emits
# aggregated dispatch windows through the metrics sink, which can also be logged
# into CSV artifacts.
BATCH_DISPATCH_TELEMETRY_ENABLED = _is_true(
    os.getenv("AIBRIX_BATCH_DISPATCH_TELEMETRY_ENABLED", "0")
)
BATCH_DISPATCH_TELEMETRY_INTERVAL_SECONDS = max(
    _parse_float(
        os.getenv(
            "AIBRIX_BATCH_DISPATCH_TELEMETRY_INTERVAL_SECONDS",
            os.getenv("AIBRIX_BATCH_TELEMETRY_INTERVAL_SECONDS", "5.0"),
        ),
        15.0,
    ),
    15.0,
)

# Batch finalization telemetry config.
BATCH_FINALIZE_TELEMETRY_ENABLED = _is_true(
    os.getenv("BATCH_FINALIZE_TELEMETRY_ENABLED", "0")
)
