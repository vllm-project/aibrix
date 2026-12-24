"""Offline checks for the dashboard bundle."""

import json
import tempfile
import unittest
from pathlib import Path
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
        if "/proxy/" in path:
            return {"data": {"result": []}}
        if path.startswith("folders/"):
            return {"title": "Monitoring"}
        if optional:
            return self.existing.get(path.split("/")[-1])
        return {"type": "prometheus"}

    def test_bundle(self):
        self.assertEqual(len({d["uid"] for d in self.bundle}), 10)
        for dashboard in self.bundle:
            self.assertNotIn("DS_PROMETHEUS", json.dumps(dashboard))
            self.assertNotIn("__inputs", dashboard)
            panels = dashboard["panels"]
            self.assertEqual(len({p["id"] for p in panels}), len(panels))
            for item in panels + dashboard["templating"]["list"]:
                if item.get("type") not in ("row", "text", "custom"):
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

    def test_create_folder_only_on_apply(self):
        calls = []

        def api(path, body=None, optional=False):
            if path == "folders/monitoring":
                return None
            if body:
                calls.append(path)
                if path == "folders":
                    self.assertEqual(body, {"uid": "monitoring", "title": "Monitoring"})
                    return body
            return self.api(path, body, optional)

        for apply in (False, True):
            install.install(api, "https://grafana.test", "test-prom", "monitoring",
                            apply, group="workloads", create_folder="Monitoring")
            self.assertEqual(calls, ["folders"] + ["dashboards/db"] * 4 if apply else [])

    def test_upgrade_backs_up_current_version_and_checks_identity(self):
        args = (self.api, "https://grafana.test", "test-prom", "monitoring")
        install.install(*args, apply=True)
        self.writes.clear()
        uid = self.bundle[0]["uid"]
        old = self.existing[uid]["dashboard"]
        old.update(id=42, version=7, description="local edits")
        with tempfile.TemporaryDirectory() as directory:
            install.install(*args, apply=False, upgrade=True, backup_dir=directory)
            self.assertEqual(list(Path(directory).iterdir()), [])
            self.assertFalse(self.writes)
            install.install(*args, apply=True, upgrade=True, backup_dir=directory)
            self.assertEqual(self.writes, [uid])
            self.assertEqual(json.loads((Path(directory) / f"{uid}.json").read_text()), old)
            current = self.existing[uid]["dashboard"]
            self.assertEqual((current["id"], current["version"]), (42, 7))
            current["tags"].remove(install.MANAGED)
            with self.assertRaisesRegex(ValueError, "unmanaged"):
                install.install(*args, apply=True, upgrade=True, backup_dir=directory)

    def test_upgrade_needs_backups(self):
        with self.assertRaisesRegex(ValueError, "backup-dir"):
            install.install(self.api, "https://grafana.test", "test-prom",
                            "monitoring", True, upgrade=True)
        self.assertFalse(self.writes)
