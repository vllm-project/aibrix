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

"""The batch worker's storage env references credentials instead of holding them."""

import json
from unittest.mock import patch

import pytest

from aibrix import envs
from aibrix.batch.manifest.storage_env import (
    build_storage_env,
    build_worker_pod_identity,
)
from aibrix.storage import StorageType, create_storage


@pytest.fixture(autouse=True)
def clean_credentials(monkeypatch):
    for name in (
        "STORAGE_AWS_ACCESS_KEY_ID",
        "STORAGE_AWS_SECRET_ACCESS_KEY",
        "STORAGE_TOS_ACCESS_KEY",
        "STORAGE_TOS_SECRET_KEY",
        "STORAGE_AZURE_CONNECTION_STRING",
        "STORAGE_AZURE_ACCOUNT_KEY",
        "STORAGE_AZURE_SAS_TOKEN",
        "STORAGE_AWS_ENDPOINT_URL",
        "STORAGE_TOS_ENDPOINT",
        "STORAGE_AZURE_ACCOUNT_URL",
    ):
        monkeypatch.setattr(envs, name, None)
    for provider in ("AWS", "TOS", "AZURE"):
        monkeypatch.delenv(f"WORKER_STORAGE_{provider}_SECRET_NAME", raising=False)


@pytest.mark.parametrize(
    "backend,provider,secret,credentials",
    [
        (
            "s3",
            "AWS",
            "aibrix-s3-credentials",
            {
                "STORAGE_AWS_ACCESS_KEY_ID": "access-key-id",
                "STORAGE_AWS_SECRET_ACCESS_KEY": "secret-access-key",
            },
        ),
        (
            "tos",
            "TOS",
            "aibrix-tos-credentials",
            {
                "STORAGE_TOS_ACCESS_KEY": "access-key",
                "STORAGE_TOS_SECRET_KEY": "secret-key",
            },
        ),
        (
            "azure",
            "AZURE",
            "aibrix-azure-credentials",
            {"STORAGE_AZURE_CONNECTION_STRING": "connection-string"},
        ),
        (
            "azure",
            "AZURE",
            "aibrix-azure-credentials",
            {"STORAGE_AZURE_SAS_TOKEN": "sas-token"},
        ),
        (
            "azure",
            "AZURE",
            "aibrix-azure-credentials",
            {"STORAGE_AZURE_ACCOUNT_KEY": "account-key"},
        ),
    ],
)
@pytest.mark.parametrize("custom_name", [None, "", "batch-storage"])
def test_credentials_are_required_secret_references(
    monkeypatch, backend, provider, secret, credentials, custom_name
):
    monkeypatch.setenv("STORAGE_TYPE", backend)
    if custom_name is not None:
        monkeypatch.setenv(f"WORKER_STORAGE_{provider}_SECRET_NAME", custom_name)
    for name in credentials:
        monkeypatch.setattr(envs, name, f"test-value-{name}")
    rendered = build_storage_env()
    entries = {entry["name"]: entry for entry in rendered}
    for name, key in credentials.items():
        assert entries[name] == {
            "name": name,
            "valueFrom": {"secretKeyRef": {"name": custom_name or secret, "key": key}},
        }
    assert "test-value-" not in json.dumps(rendered)


@pytest.mark.parametrize("connection_string", [None, "test-connection-string"])
@pytest.mark.parametrize("sas_token", [None, "?", "?test-sas-token"])
@pytest.mark.parametrize("account_key", [None, "test-account-key"])
def test_worker_references_the_azure_credential_that_the_storage_uses(
    monkeypatch, connection_string, sas_token, account_key
):
    configured = {
        "STORAGE_AZURE_CONNECTION_STRING": connection_string,
        "STORAGE_AZURE_SAS_TOKEN": sas_token,
        "STORAGE_AZURE_ACCOUNT_KEY": account_key,
    }
    monkeypatch.setenv("STORAGE_TYPE", "azure")
    monkeypatch.setattr(envs, "STORAGE_AZURE_CONTAINER", "batch-data")
    monkeypatch.setattr(envs, "STORAGE_AZURE_ACCOUNT_NAME", "myaccount")
    for name, value in configured.items():
        monkeypatch.setattr(envs, name, value)
    referenced = {e["name"] for e in build_storage_env() if "valueFrom" in e}

    # Ask the storage itself which of the settings it passes to the SDK.
    with (
        patch("azure.storage.blob.BlobServiceClient") as client,
        patch("azure.identity.DefaultAzureCredential"),
    ):
        create_storage(StorageType.AZURE)
    if client.from_connection_string.called:
        used = client.from_connection_string.call_args.args[0]
    else:
        used = client.call_args.kwargs["credential"]
    assert referenced == {
        name
        for name, value in configured.items()
        if value and value.lstrip("?") == used
    }
    # Without a static credential, the worker needs the Pod's Azure identity.
    labels, _ = build_worker_pod_identity()
    assert bool(labels) == (not referenced)


@pytest.mark.parametrize("backend", ["s3", "azure", "local"])
def test_credential_free_configuration_injects_no_static_secrets(monkeypatch, backend):
    monkeypatch.setenv("STORAGE_TYPE", backend)
    assert all("valueFrom" not in entry for entry in build_storage_env())


@pytest.mark.parametrize(
    "backend,name",
    [
        ("s3", "STORAGE_AWS_ENDPOINT_URL"),
        ("tos", "STORAGE_TOS_ENDPOINT"),
        ("azure", "STORAGE_AZURE_ACCOUNT_URL"),
    ],
)
@pytest.mark.parametrize("override", [True, False])
@pytest.mark.parametrize(
    "url",
    [
        "https://storage.example/?sig=test-value",
        "https://user:test-value@storage.example/",
        "https:/user:test-value@storage.example/",
        "user:test-value@storage.example",
        "https://storage.example/#test-value",
    ],
)
def test_endpoint_with_credentials_is_rejected(
    monkeypatch, backend, name, override, url
):
    monkeypatch.setenv("STORAGE_TYPE", backend)
    if override:
        monkeypatch.setattr(envs, name, "http://storage.example")
        monkeypatch.setenv(f"WORKER_{name}", url)
    else:
        monkeypatch.setattr(envs, name, url)
        monkeypatch.delenv(f"WORKER_{name}", raising=False)
    with pytest.raises(ValueError) as error:
        build_storage_env()
    # The error names the setting to fix, but not its value.
    setting = f"WORKER_{name}" if override else name
    assert str(error.value).startswith(f"{setting} must be ")
    assert "test-value" not in str(error.value)


@pytest.mark.parametrize(
    "backend,setting,url",
    [
        ("s3", "WORKER_STORAGE_AWS_ENDPOINT_URL", "http://minio.storage.svc:9000"),
        ("tos", "WORKER_STORAGE_TOS_ENDPOINT", "tos-cn-beijing.volces.com"),
        ("azure", "WORKER_STORAGE_AZURE_ACCOUNT_URL", "http://azurite:10000/account"),
    ],
)
def test_plain_endpoint_is_rendered(monkeypatch, backend, setting, url):
    monkeypatch.setenv("STORAGE_TYPE", backend)
    monkeypatch.setenv(setting, url)
    assert url in [entry.get("value") for entry in build_storage_env()]
