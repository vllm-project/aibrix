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
import unittest
from datetime import datetime
from unittest import mock

from aibrix.gpu_optimizer.load_monitor import clusterer as clusterer_module
from aibrix.gpu_optimizer.load_monitor import monitor as monitor_module
from aibrix.gpu_optimizer.load_monitor.load_reader import LoadReadError, LoadRecord
from aibrix.gpu_optimizer.load_monitor.monitor import (
    DeploymentStates,
    ModelMonitor,
)
from aibrix.gpu_optimizer.optimizer import GPUProfile


class ProfileReader:
    def __init__(self, cost: float, created: float):
        self.set(cost, created)

    def set(self, cost: float, created: float):
        # gen_profile names the profile after the deployment, without namespace
        self.profile = dict(
            gpu="llama-a100",
            cost=cost,
            tputs=[[5.0]],
            indexes=[[64], [128]],
            created=created,
        )

    def read(self):
        return [GPUProfile(**self.profile)]


class NoLoadReader:
    def read(self, ts=0.0):
        return [], 0.0

    def progress(self):
        return ""

    def next_available(self):
        return 0.0


class FailingLoadReader(NoLoadReader):
    failing = True

    def read(self, ts=0.0):
        if self.failing:
            raise LoadReadError("connection refused")
        return [], 0.0


class ScriptedLoadReader(NoLoadReader):
    """Returns the next scripted batch, or fails if it is None."""

    def __init__(self, batches):
        self.batches = iter(batches)

    def read(self, ts=0.0):
        freq = next(self.batches)
        if freq is None:
            raise LoadReadError("connection refused")
        if freq == 0:
            return [], 0.0
        return [LoadRecord(ts, 7.0, 6.0, freq)], freq / 10


class TestModelMonitorLoad(unittest.TestCase):
    def setUp(self):
        self.reader = FailingLoadReader()
        self.monitor = ModelMonitor(
            "llama",
            "1",
            self.reader,
            deployment=DeploymentStates("llama-a100", "default", 4),
            namespace="default",
        )

    def replicas(self):
        return self.monitor.read_deployment_num_replicas("llama-a100", "default")

    def test_suggestion_is_kept_while_load_is_unknown(self):
        rounds = self.monitor._run_yieldable(True)
        next(rounds)
        next(rounds)
        self.assertEqual(self.replicas(), 4)

        # Redis answers again and there is no traffic: scale to the minimum
        self.reader.failing = False
        next(rounds)
        self.assertEqual(self.replicas(), 0)

    def run_batches(self, batches):
        """Run one round every 10s, one for each batch."""
        self.monitor._load_reader = ScriptedLoadReader(batches)
        now = 1_000_000.0
        clock = mock.Mock()
        clock.now.side_effect = lambda: datetime.fromtimestamp(now)
        with (
            mock.patch.object(monitor_module, "datetime", clock),
            mock.patch.object(clusterer_module, "datetime", clock),
        ):
            rounds = self.monitor._run_yieldable(True)
            for _ in batches:
                next(rounds)
                now += 10

    def test_window_is_kept_during_an_outage_longer_than_the_window(self):
        # The window (240s) fills, Redis is down for 480s, and the first read
        # after that finds no new records.
        self.run_batches([20] * 24 + [None] * 48 + [0])
        self.assertGreater(self.monitor._data.len, 0)
        self.assertEqual(self.replicas(), 4)

    def test_outage_does_not_lower_the_average_request_rate(self):
        rates = []
        with mock.patch.object(
            self.monitor, "_optimize", lambda centers, rate: rates.append(rate)
        ):
            # 15 and 5 rps in turn: the average is 10. The first read after the
            # outage finds no new records.
            self.run_batches([150, 50] * 12 + [None] * 60 + [0] + [150, 50] * 12)
        self.assertEqual(len(rates), 49)
        self.assertGreaterEqual(min(rates), 10)

    def test_monitor_waits_before_it_reads_again(self):
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.monitor.done = len(waits) == 3

        with mock.patch.object(monitor_module.time, "sleep", sleep):
            self.monitor._run()
        self.assertEqual(waits, [monitor_module.READ_RETRY_INTERVAL] * 3)


class TestModelMonitorProfiles(unittest.TestCase):
    def assert_cost(self, monitor: ModelMonitor, cost: float):
        profile = monitor.deployments["default/llama-a100"].profile
        assert profile is not None
        self.assertEqual(profile.cost, cost)
        gpu_info = monitor._optimizer._config.gpu_info
        self.assertEqual(gpu_info["default/llama-a100"]["cost"], cost)

    def test_updated_profile_loaded_before_deployment(self):
        # Order used by the optimizer app: profiles, then the deployment
        reader = ProfileReader(cost=1.0, created=100.0)
        monitor = ModelMonitor(
            "llama",
            "1",
            NoLoadReader(),
            deployment=DeploymentStates("llama-a100", "default", 2),
            namespace="default",
            profile_reader=reader,
            gpu_fraction=1.0,
        )
        self.assert_cost(monitor, 1.0)
        self.assertEqual(monitor._cost, 1.0 * 2)

        # Regenerated profile for the same deployment with a new cost
        reader.set(cost=3.0, created=200.0)
        self.assertTrue(monitor.load_profiles())
        self.assert_cost(monitor, 3.0)
        self.assertEqual(monitor._cost, 3.0 * 2)

    def test_updated_profile_loaded_after_deployment(self):
        monitor = ModelMonitor(
            "llama",
            "1",
            NoLoadReader(),
            deployment=DeploymentStates("llama-a100", "default", 2),
            namespace="default",
            gpu_fraction=1.0,
        )
        reader = ProfileReader(cost=1.0, created=100.0)
        self.assertTrue(monitor.load_profiles(reader))
        self.assert_cost(monitor, 1.0)

        reader.set(cost=3.0, created=200.0)
        self.assertTrue(monitor.load_profiles())
        self.assert_cost(monitor, 3.0)


if __name__ == "__main__":
    unittest.main()
