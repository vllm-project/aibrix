"""Offline checks for the workload dashboard bundle."""

import json
import unittest
from unittest.mock import Mock

import install


class WorkloadDashboardTest(unittest.TestCase):
    def setUp(self):
        self.bundle = list(install.dashboards("test-prom"))
        self.existing = {}
        self.writes = []

    def api(self, path, body=None, optional=False):
        if body is not None:
            self.assertEqual(path, "dashboards/db")
            self.assertFalse(body["overwrite"])
            self.assertEqual(body["folderUid"], "monitoring")
            uid = body["dashboard"]["uid"]
            self.writes.append(uid)
            self.existing[uid] = {
                "dashboard": body["dashboard"], "meta": {"folderUid": "monitoring"}
            }
            return {"uid": uid}
        if optional:
            return self.existing.get(path.split("/")[-1])
        if "/proxy/" in path:
            return {"data": {"result": []}}
        if path.startswith("folders/"):
            return {}
        return {"type": "prometheus"}

    def test_bundle(self):
        self.assertEqual(len({d["uid"] for d in self.bundle}), 3)
        for dashboard in self.bundle:
            self.assertNotIn("DS_PROMETHEUS", json.dumps(dashboard))
            self.assertNotIn("__inputs", dashboard)
            panels = dashboard["panels"]
            self.assertEqual(len({p["id"] for p in panels}), len(panels))
            for item in panels + dashboard["templating"]["list"]:
                self.assertEqual(item["datasource"]["uid"], "test-prom")

    def test_create_once_without_collectors(self):
        args = (self.api, "https://grafana.test", "test-prom", "monitoring")
        install.install(*args, apply=False)
        self.assertEqual(self.writes, [])
        install.install(*args, apply=True)
        install.install(*args, apply=True)
        self.assertEqual(self.writes, [d["uid"] for d in self.bundle])

    def test_conflict_precedes_any_write(self):
        self.existing[self.bundle[-1]["uid"]] = {
            "meta": {"folderUid": "other"}, "dashboard": self.bundle[-1]
        }
        with self.assertRaisesRegex(ValueError, "Conflicting"):
            install.install(self.api, "https://grafana.test", "test-prom", "monitoring", True)
        self.assertEqual(self.writes, [])

    def test_wrong_datasource(self):
        api = Mock(return_value={"type": "loki"})
        with self.assertRaisesRegex(ValueError, "Prometheus"):
            install.install(api, "https://grafana.test", "logs", "", True)
        api.assert_called_once_with("datasources/uid/logs")

    def test_remote_plaintext_rejected(self):
        with self.assertRaises(ValueError):
            install.grafana("http://grafana.test", "unused")
