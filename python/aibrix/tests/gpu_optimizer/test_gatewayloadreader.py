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
import json
import unittest

import numpy as np
from redis import ConnectionError

from aibrix.gpu_optimizer.load_monitor.load_reader import (
    GatewayLoadReader,
    LoadReadError,
)


class FakeRedis:
    """Holds one request trace. Commands named in `failing` lose the connection."""

    def __init__(self):
        self.failing = set()
        self.data = {
            b"aibrix:test_model_request_trace_1000": b'{"7:6":20,"meta_v":3,"meta_precision":1,"meta_interval_sec":10,"meta_total_reqs":20}'
        }

    def scan(self, cursor=0, match=None):
        if "scan" in self.failing:
            raise ConnectionError("connection refused")
        return 0, list(self.data)

    def get(self, key):
        if "get" in self.failing:
            raise ConnectionError("connection refused")
        return self.data.get(key.encode() if isinstance(key, str) else key)


class TestGatewayLoadReader(unittest.TestCase):
    def __init__(self, methodName: str = "runTest") -> None:
        super().__init__(methodName)

        self.reader = GatewayLoadReader(None, "test_model")  # type: ignore

    def test_parse_profiles_v2(self):
        load_profile = '{"103:46":1,"103:50":1,"103:56":1,"103:60":1,"103:66":1,"104:53":1,"104:54":1,"105:60":1,"113:57":1,"113:59":1,"119:57":1,"119:59":1,"120:56":1,"120:58":1,"120:60":3,"120:62":2,"121:56":2,"121:60":1,"125:38":1,"125:53":2,"125:54":1,"126:52":3,"126:55":1,"126:56":1,"126:60":1,"126:61":1,"126:63":1,"126:68":1,"127:53":1,"127:57":1,"130:40":1,"130:49":1,"130:56":1,"79:46":1,"79:48":2,"79:49":2,"79:50":1,"79:52":2,"80:46":1,"80:48":1,"80:49":2,"80:50":2,"80:51":1,"80:52":4,"81:48":1,"81:49":1,"81:52":2,"82:50":1,"82:51":1,"83:10":1,"83:47":1,"83:48":3,"83:49":2,"83:52":1,"84:48":2,"84:49":1,"84:50":2,"84:52":1,"85:47":1,"85:49":1,"85:51":2,"86:51":1,"87:49":1,"meta_interval_sec":10,"meta_precision":10,"meta_v":2}'
        ts = 1735693670.0

        profile = json.loads(load_profile)

        records, total, pending = self.reader._parse_profiles(profile, ts)

        np.testing.assert_equal(len(records), 63)
        sum_count = np.sum([record.freq for record in records])
        np.testing.assert_equal(sum_count, 85)
        np.testing.assert_equal(total, sum_count)
        np.testing.assert_equal(pending, 0)

        # A bug that read twice willout out_record input will add up old records
        records2, _, _ = self.reader._parse_profiles(profile, ts)
        np.testing.assert_equal(len(records2), 63)

    def test_parse_profiles_v3(self):
        load_profile = '{"103:46":1,"103:50":1,"103:56":1,"103:60":1,"103:66":1,"104:53":1,"104:54":1,"105:60":1,"113:57":1,"113:59":1,"119:57":1,"119:59":1,"120:56":1,"120:58":1,"120:60":3,"120:62":2,"121:56":2,"121:60":1,"125:38":1,"125:53":2,"125:54":1,"126:52":3,"126:55":1,"126:56":1,"126:60":1,"126:61":1,"126:63":1,"126:68":1,"127:53":1,"127:57":1,"130:40":1,"130:49":1,"130:56":1,"79:46":1,"79:48":2,"79:49":2,"79:50":1,"79:52":2,"80:46":1,"80:48":1,"80:49":2,"80:50":2,"80:51":1,"80:52":4,"81:48":1,"81:49":1,"81:52":2,"82:50":1,"82:51":1,"83:10":1,"83:47":1,"83:48":3,"83:49":2,"83:52":1,"84:48":2,"84:49":1,"84:50":2,"84:52":1,"85:47":1,"85:49":1,"85:51":2,"86:51":1,"87:49":1,"meta_interval_sec":10,"meta_precision":10,"meta_v":3,"meta_total_reqs":90, "meta_pending_reqs":10}'
        ts = 1735693670.0

        profile = json.loads(load_profile)

        records, total, pending = self.reader._parse_profiles(profile, ts)

        np.testing.assert_equal(len(records), 63)
        sum_count = np.sum([record.freq for record in records])
        np.testing.assert_equal(sum_count, 85)
        np.testing.assert_equal(total, 90)
        np.testing.assert_equal(pending, 10)

    def test_get_rate(self):
        # Use a clean reader
        reader = GatewayLoadReader(None, "test_model")  # type: ignore
        reader.key_ts_alignment = 10

        rate = reader._get_rate(40, 0)
        np.testing.assert_equal(rate, 4.0)

        rate = reader._get_rate(40, 8)
        np.testing.assert_equal(rate, 4.0)

    def test_failed_first_read_is_repeated(self):
        # "get" fails after the scan has already found the trace
        for command in ("scan", "get"):
            with self.subTest(command=command):
                redis = FakeRedis()
                reader = GatewayLoadReader(redis, "test_model")  # type: ignore

                redis.failing = {command}
                with self.assertRaises(LoadReadError):
                    reader.read(1005.0)

                redis.failing = set()
                records, rate = reader.read(1015.0)
                self.assertEqual([record.freq for record in records], [20])
                self.assertEqual(rate, 2.0)

    def test_failed_read_differs_from_no_traffic(self):
        redis = FakeRedis()
        reader = GatewayLoadReader(redis, "test_model")  # type: ignore
        reader.read(1005.0)

        self.assertEqual(reader.read(1025.0), ([], 0.0))
        redis.failing = {"get"}
        with self.assertRaises(LoadReadError):
            reader.read(1035.0)


if __name__ == "__main__":
    unittest.main()
