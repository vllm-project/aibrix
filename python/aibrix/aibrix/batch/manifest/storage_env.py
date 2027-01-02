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

"""Generate batch-worker storage/metastore env from the metadata service's config.

In ``KubernetesJob`` mode the worker self-hosts and does its own storage I/O: it
reads ``input.jsonl`` / writes ``output.jsonl`` against the *same* store the
metadata service uploaded the input to, and records request-level state in the
*same* metastore the metadata service finalizes the output from. So both env
sets mirror the metadata process's own configuration — the per-batch profile is
not consulted.

Worker pods often need a different *address* than the metadata service: when the
metadata service runs off-cluster and reaches storage/redis via a port-forwarded
``localhost`` endpoint, a pod would resolve that to its own loopback.
``WORKER_REDIS_HOST`` / ``WORKER_REDIS_PORT``,
``WORKER_STORAGE_AWS_ENDPOINT_URL``, and ``WORKER_STORAGE_TOS_ENDPOINT`` override
the addresses with in-cluster-reachable ones. Static storage credentials are
Secret references, resolved in the worker's namespace.

The output structure matches the Kubernetes V1EnvVar dict shape so it can be
appended directly into the worker container's env list.
"""

import os
from typing import Any, Dict, List, Optional, Tuple

from aibrix import envs
from aibrix.logger import init_logger
from aibrix.storage import StorageType

logger = init_logger(__name__)

AZURE_WORKLOAD_IDENTITY_LABEL = "azure.workload.identity/use"


def resolve_storage_type() -> str:
    """Resolve the effective storage type the way the metadata service does."""
    storage_type = os.getenv("STORAGE_TYPE")
    if not storage_type or storage_type.lower() == StorageType.AUTO.value:
        if (
            envs.STORAGE_TOS_ACCESS_KEY
            and envs.STORAGE_TOS_SECRET_KEY
            and envs.STORAGE_TOS_ENDPOINT
            and envs.STORAGE_TOS_REGION
        ):
            storage_type = StorageType.TOS.value
        elif envs.STORAGE_AWS_ACCESS_KEY_ID and envs.STORAGE_AWS_SECRET_ACCESS_KEY:
            storage_type = StorageType.S3.value
        elif envs.STORAGE_AZURE_CONTAINER and (
            envs.STORAGE_AZURE_CONNECTION_STRING
            or envs.STORAGE_AZURE_ACCOUNT_NAME
            or envs.STORAGE_AZURE_ACCOUNT_URL
        ):
            storage_type = StorageType.AZURE.value
        else:
            storage_type = StorageType.LOCAL.value
    return storage_type.lower()


def _credential_env(
    provider: str, default_secret: str, keys: Dict[str, str]
) -> List[Dict[str, Any]]:
    """Secret references for the credentials that the metadata service has set.

    ``keys`` maps each env var to its key in the Secret.
    """
    secret = os.getenv(f"WORKER_STORAGE_{provider}_SECRET_NAME") or default_secret
    return [
        {"name": name, "valueFrom": {"secretKeyRef": {"name": secret, "key": key}}}
        for name, key in keys.items()
        if getattr(envs, name)
    ]


def _azure_credential_keys() -> Dict[str, str]:
    """The Azure credential to use, in the same order as ``AzureBlobStorage``."""
    if envs.STORAGE_AZURE_CONNECTION_STRING:
        return {"STORAGE_AZURE_CONNECTION_STRING": "connection-string"}
    if (envs.STORAGE_AZURE_SAS_TOKEN or "").lstrip("?"):
        return {"STORAGE_AZURE_SAS_TOKEN": "sas-token"}
    if envs.STORAGE_AZURE_ACCOUNT_KEY:
        return {"STORAGE_AZURE_ACCOUNT_KEY": "account-key"}
    return {}


def _validate_endpoint(name: str, endpoint: Optional[str]) -> None:
    """Endpoints are rendered as plain values, so keep credentials out of them."""
    if endpoint and any(char in endpoint for char in "@?#"):
        # Name the setting that the value came from. Leave the value out of the
        # message, since it may contain a credential.
        source = f"WORKER_{name}" if os.getenv(f"WORKER_{name}") else name
        raise ValueError(
            f"{source} must be an endpoint without userinfo, query, or fragment"
        )


def _override_connection_string_blob_endpoint(conn_str: str, endpoint_url: str) -> str:
    """Replace or append ``BlobEndpoint`` in an Azure Storage connection string."""
    normalized_url = endpoint_url.rstrip("/")
    trailing_semicolon = conn_str.endswith(";")
    segments = [seg for seg in conn_str.split(";") if seg]
    replaced = False
    updated: List[str] = []
    for seg in segments:
        key, sep, _ = seg.partition("=")
        if sep and key.strip().lower() == "blobendpoint":
            updated.append(f"BlobEndpoint={normalized_url}")
            replaced = True
        else:
            updated.append(seg)
    if not replaced:
        updated.append(f"BlobEndpoint={normalized_url}")
    result = ";".join(updated)
    return f"{result};" if trailing_semicolon else result


def build_worker_pod_identity() -> Tuple[Dict[str, str], Optional[str]]:
    """Return ``(pod_labels, service_account_override)`` for worker storage auth.

    On AKS deployments using credential-free Azure Blob Storage (Workload
    Identity), generated worker pods need ``azure.workload.identity/use: "true"``
    so the AKS webhook projects the federated token, plus an optional
    ``WORKER_STORAGE_AZURE_SERVICE_ACCOUNT`` override if a dedicated
    ServiceAccount carries ``azure.workload.identity/client-id``.
    """
    if resolve_storage_type() != StorageType.AZURE.value:
        return {}, None

    has_static_creds = bool(_azure_credential_keys())
    explicit_wi = os.getenv("WORKER_STORAGE_AZURE_WORKLOAD_IDENTITY", "").lower() in (
        "1",
        "true",
        "yes",
    )
    labels: Dict[str, str] = {}
    if explicit_wi or not has_static_creds:
        labels[AZURE_WORKLOAD_IDENTITY_LABEL] = "true"
    sa_override = os.getenv("WORKER_STORAGE_AZURE_SERVICE_ACCOUNT") or None
    return labels, sa_override


def worker_uses_aws_pod_identity() -> bool:
    """Whether the worker reaches S3 with the Pod's AWS identity.

    Without static credentials, boto3 falls back to the IAM role of the Job's
    ServiceAccount on Amazon EKS.
    """
    return resolve_storage_type() == StorageType.S3.value and not (
        envs.STORAGE_AWS_ACCESS_KEY_ID or envs.STORAGE_AWS_SECRET_ACCESS_KEY
    )


def build_storage_env() -> List[Dict[str, Any]]:
    """Worker file-storage env, mirroring the metadata service's storage.

    The metadata service uploads input files to *its* storage; the worker must
    read/write the same place. Static credentials use required Secret references,
    with names configurable through ``WORKER_STORAGE_<provider>_SECRET_NAME``.
    The operator provisions the Secret in the worker Job's namespace.
    ``WORKER_STORAGE_AWS_ENDPOINT_URL`` and ``WORKER_STORAGE_AZURE_ACCOUNT_URL``
    override endpoints when the metadata service reaches storage via a
    port-forwarded ``localhost`` address that pods can't resolve.
    """
    storage_type = resolve_storage_type()
    env: List[Dict[str, Any]] = [{"name": "STORAGE_TYPE", "value": storage_type}]
    if storage_type == StorageType.S3.value:
        env.extend(
            _credential_env(
                "AWS",
                "aibrix-s3-credentials",
                {
                    "STORAGE_AWS_ACCESS_KEY_ID": "access-key-id",
                    "STORAGE_AWS_SECRET_ACCESS_KEY": "secret-access-key",
                },
            )
        )
        passthrough = {
            "STORAGE_AWS_REGION": envs.STORAGE_AWS_REGION,
            "STORAGE_AWS_BUCKET": envs.STORAGE_AWS_BUCKET,
        }
        for name, val in passthrough.items():
            if val:
                env.append({"name": name, "value": val})
        endpoint = (
            os.getenv("WORKER_STORAGE_AWS_ENDPOINT_URL")
            or envs.STORAGE_AWS_ENDPOINT_URL
        )
        _validate_endpoint("STORAGE_AWS_ENDPOINT_URL", endpoint)
        if endpoint:
            env.append({"name": "STORAGE_AWS_ENDPOINT_URL", "value": endpoint})
    elif storage_type == StorageType.AZURE.value:
        worker_account_url = os.getenv("WORKER_STORAGE_AZURE_ACCOUNT_URL")
        env.extend(
            _credential_env(
                "AZURE",
                "aibrix-azure-credentials",
                _azure_credential_keys(),
            )
        )
        if envs.STORAGE_AZURE_CONNECTION_STRING and worker_account_url:
            # The worker rewrites the endpoint after Kubernetes resolves the Secret.
            env.append(
                {
                    "name": "WORKER_STORAGE_AZURE_ACCOUNT_URL",
                    "value": worker_account_url,
                }
            )
        passthrough = {
            "STORAGE_AZURE_CONTAINER": envs.STORAGE_AZURE_CONTAINER,
            "STORAGE_AZURE_ACCOUNT_NAME": envs.STORAGE_AZURE_ACCOUNT_NAME,
            "STORAGE_AZURE_ENDPOINT_SUFFIX": envs.STORAGE_AZURE_ENDPOINT_SUFFIX,
        }
        for name, val in passthrough.items():
            if val:
                env.append({"name": name, "value": val})
        account_url = worker_account_url or envs.STORAGE_AZURE_ACCOUNT_URL
        _validate_endpoint("STORAGE_AZURE_ACCOUNT_URL", account_url)
        if account_url:
            env.append({"name": "STORAGE_AZURE_ACCOUNT_URL", "value": account_url})
        worker_client_id = os.getenv("WORKER_STORAGE_AZURE_CLIENT_ID")
        if worker_client_id:
            env.append({"name": "AZURE_CLIENT_ID", "value": worker_client_id})
    elif storage_type == StorageType.TOS.value:
        env.extend(
            _credential_env(
                "TOS",
                "aibrix-tos-credentials",
                {
                    "STORAGE_TOS_ACCESS_KEY": "access-key",
                    "STORAGE_TOS_SECRET_KEY": "secret-key",
                },
            )
        )
        endpoint = os.getenv("WORKER_STORAGE_TOS_ENDPOINT") or envs.STORAGE_TOS_ENDPOINT
        _validate_endpoint("STORAGE_TOS_ENDPOINT", endpoint)
        passthrough = {
            "STORAGE_TOS_VERSION": envs.STORAGE_TOS_VERSION,
            "STORAGE_TOS_ENDPOINT": endpoint,
            "STORAGE_TOS_REGION": envs.STORAGE_TOS_REGION,
            "STORAGE_TOS_BUCKET": envs.STORAGE_TOS_BUCKET,
            "STORAGE_TOS_ENABLE_CRC": str(envs.STORAGE_TOS_ENABLE_CRC).lower(),
        }
        for name, val in passthrough.items():
            if val:
                env.append({"name": name, "value": val})
    elif storage_type == StorageType.LOCAL.value:
        env.append(
            {
                "name": "STORAGE_LOCAL_PATH",
                "value": os.getenv("WORKER_STORAGE_LOCAL_PATH")
                or os.getenv("STORAGE_LOCAL_PATH")
                or ".storage",
            }
        )
    return env


def build_metastore_env() -> List[Dict[str, Any]]:
    """Worker metastore env, mirroring the metadata service's metastore.

    The worker records request-level state the metadata service finalizes the
    output from, so it must share the same metastore. Inherits the
    process-global metastore type; ``WORKER_REDIS_HOST`` overrides the address
    for in-cluster reachability.
    """
    # Lazy import to avoid module-load-time side effects in tests that don't
    # exercise the metastore.
    import aibrix.batch.storage.batch_metastore as metastore_module

    try:
        metastore_type = metastore_module.get_metastore_type()
    except Exception:
        # If metastore type can't be resolved, inject nothing (worker falls
        # back to its own default).
        return []

    if metastore_type == StorageType.REDIS:
        return _redis_env()
    return []


def _redis_env() -> List[Dict[str, Any]]:
    """Worker env vars for a Redis metastore.

    ``WORKER_REDIS_HOST`` / ``WORKER_REDIS_PORT`` override the address injected
    into worker pods; without them, fall back to the metadata service's own
    ``REDIS_HOST`` / ``REDIS_PORT``.

    Production (metadata in-cluster): set only ``REDIS_HOST`` — workers and
    metadata share the same Service DNS name. Dev (metadata on host): set
    ``REDIS_HOST=localhost`` for the metadata process and
    ``WORKER_REDIS_HOST=<service-dns>`` for the workers.

    On an authenticated metastore, set ``WORKER_REDIS_PASSWORD_SECRET_NAME`` and
    ``WORKER_REDIS_PASSWORD_SECRET_KEY`` to inject ``REDIS_PASSWORD`` from a
    Secret via ``valueFrom.secretKeyRef``. The worker reads it through
    ``envs.STORAGE_REDIS_PASSWORD`` (which falls back to ``REDIS_PASSWORD``).
    Nothing is injected when either var is unset, so the Deployment path and
    no-auth dev setups are unchanged. A partial config, or a metastore password
    with no secret ref, is logged as a warning.
    """
    worker_host = (
        os.getenv("WORKER_REDIS_HOST")
        or envs.STORAGE_REDIS_HOST
        or "aibrix-redis-master.aibrix-system.svc.cluster.local"
    )
    worker_port = os.getenv("WORKER_REDIS_PORT") or str(envs.STORAGE_REDIS_PORT)
    env: List[Dict[str, Any]] = [
        {"name": "REDIS_HOST", "value": worker_host},
        {"name": "REDIS_PORT", "value": worker_port},
        {"name": "REDIS_DB", "value": str(envs.STORAGE_REDIS_DB)},
    ]
    secret_name = os.getenv("WORKER_REDIS_PASSWORD_SECRET_NAME")
    secret_key = os.getenv("WORKER_REDIS_PASSWORD_SECRET_KEY")
    if secret_name and secret_key:
        env.append(
            {
                "name": "REDIS_PASSWORD",
                "valueFrom": {
                    "secretKeyRef": {"name": secret_name, "key": secret_key},
                },
            }
        )
    elif secret_name or secret_key:
        logger.warning(
            "Ignoring partial worker Redis password config; set both "
            "WORKER_REDIS_PASSWORD_SECRET_NAME and "
            "WORKER_REDIS_PASSWORD_SECRET_KEY to inject REDIS_PASSWORD."
        )
    elif envs.STORAGE_REDIS_PASSWORD:
        logger.warning(
            "Metastore Redis password is set but no worker secret ref is "
            "configured; set WORKER_REDIS_PASSWORD_SECRET_NAME and "
            "WORKER_REDIS_PASSWORD_SECRET_KEY so workers can authenticate."
        )
    return env
