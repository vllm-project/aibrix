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

import copy
import json
import time

import pytest
import redis

from aibrix_kvcache.l2.connectors import Connector, ConnectorConfig
from aibrix_kvcache.l2.placement import Placement, PlacementConfig
from aibrix_kvcache.meta_service import MetaServiceConfig, RedisMetaService


@pytest.fixture
def simple_cluster_data():
    return {
        "nodes": [
            {
                "addr": "10.0.0.1",
                "port": 8000,
                "slots": [{"start": 0, "end": 511}],
            },
            {
                "addr": "10.0.0.2",
                "port": 8000,
                "slots": [{"start": 512, "end": 1023}],
            },
        ]
    }


@pytest.fixture
def complex_cluster_data():
    return {
        "nodes": [
            {
                "addr": "10.0.0.1",
                "port": 8000,
                "slots": [{"start": 0, "end": 100}, {"start": 200, "end": 300}],
            },
            {
                "addr": "10.0.0.2",
                "port": 8000,
                "slots": [
                    {"start": 101, "end": 199},
                    {"start": 301, "end": 400},
                ],
            },
        ]
    }


PLACEMENT_CONFIG = PlacementConfig(
    placement_policy="SIMPLE",
    conn_config=ConnectorConfig(
        backend_name="MOCK",
        namespace="test_namespace",
        partition_id="test_partition",
        executor=None,
    ),
)


def test_invalid_json():
    placement = Placement.create(config=PLACEMENT_CONFIG)
    status = placement.construct_cluster("invalid json")
    assert status.is_invalid()


def test_missing_fields():
    placement = Placement.create(config=PLACEMENT_CONFIG)
    bad_data = {"nodes": [{"addr": "10.0.0.1"}]}  # Missing port and slots
    status = placement.construct_cluster(json.dumps(bad_data))
    assert status.is_invalid()


def test_construct_simple_cluster(simple_cluster_data):
    placement = Placement.create(config=PLACEMENT_CONFIG)
    placement.construct_cluster(json.dumps(simple_cluster_data))

    assert len(placement.members) == 2
    assert len(placement.slots) == 1024

    # Verify members
    members = placement.members
    assert members[0].meta["addr"] == "10.0.0.1"
    assert members[0].meta["port"] == 8000
    assert members[1].meta["addr"] == "10.0.0.2"
    assert members[1].meta["port"] == 8000

    # Verify slot assignments
    assert placement.slots[0][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[511][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[512][1].meta["addr"] == "10.0.0.2"
    assert placement.slots[1023][1].meta["addr"] == "10.0.0.2"


def test_construct_complex_cluster(complex_cluster_data):
    placement = Placement.create(config=PLACEMENT_CONFIG)
    placement.construct_cluster(json.dumps(complex_cluster_data))

    assert len(placement.members) == 2
    assert len(placement.slots) == 401

    # Test boundary slots
    assert placement.slots[0][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[100][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[101][1].meta["addr"] == "10.0.0.2"
    assert placement.slots[199][1].meta["addr"] == "10.0.0.2"
    assert placement.slots[200][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[300][1].meta["addr"] == "10.0.0.1"
    assert placement.slots[301][1].meta["addr"] == "10.0.0.2"
    assert placement.slots[400][1].meta["addr"] == "10.0.0.2"


def test_select(simple_cluster_data):
    placement = Placement.create(config=PLACEMENT_CONFIG)
    placement.construct_cluster(json.dumps(simple_cluster_data))

    # Test keys that should hash to different slots
    test_cases = {
        "key1": (0, "10.0.0.1"),
        "key2": (511, "10.0.0.1"),
        "a_long_key": (512, "10.0.0.2"),
        "12345": (100, "10.0.0.1"),
        "special!chars#key": (1023, "10.0.0.2"),
    }

    placement.hash_fn = lambda x: test_cases[x][0]

    for key, value in test_cases.items():
        _, expected_addr = value
        status = placement.select(key)
        assert status.is_ok()
        member = status.get()
        assert member.meta["addr"] == expected_addr


def test_missing_cluster_metadata(redis_server):
    redis_host, redis_port = redis_server
    config = MetaServiceConfig(
        url=f"redis://{redis_host}:{redis_port}",
        cluster_meta_key="missing_key",
    )
    redis_ms = RedisMetaService(config)
    assert redis_ms.open().is_ok()
    placement = None
    try:
        status = redis_ms.get_cluster_metadata()
        assert not status.is_ok()

        config = copy.deepcopy(PLACEMENT_CONFIG)
        config.meta_service = redis_ms
        config.refresh_interval_s = 2
        placement = Placement.create(config=config)
        assert not placement.open().is_ok()
    finally:
        if placement is not None:
            placement.close()
        redis_ms.close()


def test_background_refresh_survives_missing_key(redis_server):
    """Test that the refresh thread keeps running while the key is missing."""
    data = {
        "nodes": [
            {
                "addr": "initial.host",
                "port": 1234,
                "slots": [{"start": 0, "end": 100}],
            }
        ]
    }

    redis_key = "test_missing_during_refresh"
    redis_host, redis_port = redis_server
    config = MetaServiceConfig(
        url=f"redis://{redis_host}:{redis_port}",
        cluster_meta_key=redis_key,
    )
    redis_ms = RedisMetaService(config)
    assert redis_ms.open().is_ok()
    # Closed in finally: an open client keeps the fake server's handler
    # thread alive, which blocks pytest from exiting after a failure.
    redis_client = None
    placement = None
    try:
        redis_client = redis.Redis(host=redis_host, port=redis_port)
        redis_client.set(redis_key, json.dumps(data))

        config = copy.deepcopy(PLACEMENT_CONFIG)
        config.meta_service = redis_ms
        config.refresh_interval_s = 1
        placement = Placement.create(config=config)
        assert placement.open().is_ok()

        # The key disappears for at least one refresh, then comes back.
        redis_client.delete(redis_key)
        time.sleep(1.5)
        data["nodes"][0]["addr"] = "updated.host"
        redis_client.set(redis_key, json.dumps(data))
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if placement.members[0].meta["addr"] == "updated.host":
                break
            time.sleep(0.1)

        assert placement._refresh_thread is not None
        assert placement._refresh_thread.is_alive()
        assert placement.members[0].meta["addr"] == "updated.host"
    finally:
        if placement is not None:
            placement.close()
        redis_ms.close()
        if redis_client is not None:
            redis_client.delete(redis_key)
            redis_client.close()


def test_background_refresh(redis_server, redis_client):
    """Test that background refresh works correctly."""
    # Initial test data
    initial_data = {
        "nodes": [
            {
                "addr": "initial.host",
                "port": 1234,
                "slots": [{"start": 0, "end": 100}],
            }
        ]
    }

    redis_key = "test_key"
    redis_host, redis_port = redis_server
    redis_url = f"redis://{redis_host}:{redis_port}"
    config = MetaServiceConfig(
        url=redis_url,
        cluster_meta_key=redis_key,
    )
    redis_ms = RedisMetaService(config)
    redis_ms.open()

    # Store initial data in Redis
    redis_client.set(redis_key, json.dumps(initial_data))

    config = copy.deepcopy(PLACEMENT_CONFIG)
    config.meta_service = redis_ms
    config.refresh_interval_s = 2
    placement = Placement.create(config=config)
    placement.open()

    # Verify initial state
    assert len(placement.members) == 1
    assert placement.members[0].meta["addr"] == "initial.host"
    assert placement.members[0].meta["port"] == 1234

    # Update the data in Redis
    updated_data = {
        "nodes": [
            {
                "addr": "updated.host",
                "port": 5678,
                "slots": [{"start": 0, "end": 200}],
            }
        ]
    }
    redis_client.set(redis_key, json.dumps(updated_data))

    # Wait for refresh to pick up changes (should happen within 4 seconds)
    time.sleep(4)

    # Verify refresh happened
    assert placement.members[0].meta["addr"] == "updated.host"
    assert placement.members[0].meta["port"] == 5678

    placement.close()
    redis_ms.close()


@pytest.mark.parametrize(
    "bad_slots",
    [
        [{"start": "0", "end": 10}],
        [{"start": 10, "end": 5}],
        [{"start": -1, "end": 5}],
        [{"start": 0, "end": 1_000_000_000}],
    ],
)
def test_invalid_slot_ranges(bad_slots):
    placement = Placement.create(config=PLACEMENT_CONFIG)
    bad_data = {
        "nodes": [{"addr": "10.0.0.1", "port": 8000, "slots": bad_slots}]
    }
    status = placement.construct_cluster(json.dumps(bad_data))
    assert status.is_invalid()


def test_connector_create_exception_returns_invalid(monkeypatch):
    placement = Placement.create(config=PLACEMENT_CONFIG)

    def _raise_assertion(*args, **kwargs):
        raise AssertionError("Invalid host_addr")

    monkeypatch.setattr(
        "aibrix_kvcache.l2.placement.placement.Connector.create",
        _raise_assertion,
    )
    data = {
        "nodes": [
            {
                "addr": "not-an-ip",
                "port": 8000,
                "slots": [{"start": 0, "end": 15}],
            }
        ]
    }
    status = placement.construct_cluster(json.dumps(data))
    assert status.is_invalid()


@pytest.fixture
def partial_connector_cluster(simple_cluster_data, monkeypatch):
    original_create = Connector.create

    def _create(config, **kwargs):
        if kwargs["addr"] == "10.0.0.2":
            raise AssertionError("Invalid host_addr")
        return original_create(config, **kwargs)

    monkeypatch.setattr(
        "aibrix_kvcache.l2.placement.placement.Connector.create",
        staticmethod(_create),
    )
    placement = Placement.create(config=PLACEMENT_CONFIG)
    assert placement.construct_cluster(json.dumps(simple_cluster_data)).is_ok()
    assert placement.members[0].conn is not None
    assert placement.members[1].conn is None
    return placement


def test_refresh_drops_member_with_failed_connector(
    partial_connector_cluster, simple_cluster_data
):
    placement = partial_connector_cluster
    conn_a = placement.members[0].conn

    data = {"nodes": [simple_cluster_data["nodes"][0]]}
    status = placement.construct_cluster(json.dumps(data))

    assert status.is_ok()
    assert len(placement.members) == 1
    assert placement.members[0].meta["addr"] == "10.0.0.1"
    assert placement.members[0].conn is conn_a
    assert len(placement.slots) == 512


def test_refresh_rejects_cluster_with_only_failed_connectors(
    partial_connector_cluster, simple_cluster_data
):
    placement = partial_connector_cluster
    previous_members = placement.members
    previous_slots = placement.slots
    previous_feature = placement.conn_feature

    data = {"nodes": [simple_cluster_data["nodes"][1]]}
    status = placement.construct_cluster(json.dumps(data))

    assert status.is_invalid()
    assert placement.members is previous_members
    assert placement.slots is previous_slots
    assert placement.conn_feature is previous_feature


def test_background_refresh_survives_malformed_metadata(
    redis_server, monkeypatch
):
    """Refresh thread stays alive after malformed metadata and recovers."""
    initial = {
        "nodes": [
            {
                "addr": "10.0.0.1",
                "port": 1234,
                "slots": [{"start": 0, "end": 100}],
            }
        ]
    }
    redis_key = "test_malformed_during_refresh"
    redis_host, redis_port = redis_server
    ms_cfg = MetaServiceConfig(
        url=f"redis://{redis_host}:{redis_port}",
        cluster_meta_key=redis_key,
    )
    redis_ms = RedisMetaService(ms_cfg)
    assert redis_ms.open().is_ok()
    redis_client = None
    placement = None
    try:
        redis_client = redis.Redis(host=redis_host, port=redis_port)
        redis_client.set(redis_key, json.dumps(initial))

        cfg = copy.deepcopy(PLACEMENT_CONFIG)
        cfg.meta_service = redis_ms
        cfg.refresh_interval_s = 1
        placement = Placement.create(config=cfg)
        assert placement.open().is_ok()

        # 1. Malformed slot type + oversized range
        for bad in (
            {
                "nodes": [
                    {
                        "addr": "10.0.0.9",
                        "port": 1234,
                        "slots": [{"start": "0", "end": 10}],
                    }
                ]
            },
            {
                "nodes": [
                    {
                        "addr": "10.0.0.9",
                        "port": 1234,
                        "slots": [{"start": 0, "end": 1_000_000_000}],
                    }
                ]
            },
        ):
            redis_client.set(redis_key, json.dumps(bad))
            time.sleep(1.3)
            assert placement._refresh_thread is not None
            assert placement._refresh_thread.is_alive()
            assert placement.members[0].meta["addr"] == "10.0.0.1"

        # 2. Unexpected exception in _refresh_cluster
        orig_refresh = placement._refresh_cluster
        raised = {"done": False}

        def _flaky_refresh():
            if not raised["done"]:
                raised["done"] = True
                raise RuntimeError("boom")
            return orig_refresh()

        monkeypatch.setattr(placement, "_refresh_cluster", _flaky_refresh)
        time.sleep(1.3)
        assert placement._refresh_thread.is_alive()

        # 3. Valid update is applied
        recovered = copy.deepcopy(initial)
        recovered["nodes"][0]["addr"] = "10.0.0.2"
        redis_client.set(redis_key, json.dumps(recovered))
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if placement.members[0].meta["addr"] == "10.0.0.2":
                break
            time.sleep(0.1)

        assert placement._refresh_thread.is_alive()
        assert placement.members[0].meta["addr"] == "10.0.0.2"
    finally:
        if placement is not None:
            placement.close()
        redis_ms.close()
        if redis_client is not None:
            redis_client.delete(redis_key)
            redis_client.close()


def test_slot_range_above_65536_is_accepted():
    placement = Placement.create(config=PLACEMENT_CONFIG)
    data = {
        "nodes": [
            {
                "addr": "10.0.0.1",
                "port": 8000,
                "slots": [{"start": 0, "end": 70000}],
            }
        ]
    }
    status = placement.construct_cluster(json.dumps(data))
    assert status.is_ok()
    assert len(placement.slots) == 70001


def _placement_with_recoverable_b(simple_cluster_data, monkeypatch):
    original_create = Connector.create
    fail_b = {"enabled": True}

    def _create(config, **kwargs):
        if kwargs["addr"] == "10.0.0.2" and fail_b["enabled"]:
            raise AssertionError("Invalid host_addr")
        return original_create(config, **kwargs)

    monkeypatch.setattr(
        "aibrix_kvcache.l2.placement.placement.Connector.create",
        staticmethod(_create),
    )
    placement = Placement.create(config=PLACEMENT_CONFIG)
    assert placement.construct_cluster(json.dumps(simple_cluster_data)).is_ok()
    assert placement.members[0].conn is not None
    assert placement.members[1].conn is None
    return placement, fail_b


def test_refresh_retries_failed_connector_when_metadata_unchanged(
    simple_cluster_data, monkeypatch
):
    placement, fail_b = _placement_with_recoverable_b(
        simple_cluster_data, monkeypatch
    )
    conn_a = placement.members[0].conn

    fail_b["enabled"] = False
    status = placement.construct_cluster(json.dumps(simple_cluster_data))

    assert status.is_ok()
    assert placement.members[0].conn is conn_a
    assert placement.members[1].conn is not None
    assert placement.members[1].meta["addr"] == "10.0.0.2"


def test_refresh_reconnects_recovered_member_when_cluster_shrinks(
    simple_cluster_data, monkeypatch
):
    placement, fail_b = _placement_with_recoverable_b(
        simple_cluster_data, monkeypatch
    )

    fail_b["enabled"] = False
    data = {"nodes": [simple_cluster_data["nodes"][1]]}
    status = placement.construct_cluster(json.dumps(data))

    assert status.is_ok()
    assert len(placement.members) == 1
    assert placement.members[0].meta["addr"] == "10.0.0.2"
    assert placement.members[0].conn is not None
