"""Check the importable Grafana JSON, including panels inside collapsed rows."""

import json
import re
import shutil
import subprocess
import unittest
from pathlib import Path

import install


def panels(items):
    for item in items:
        yield item
        yield from panels(item.get("panels", []))


def queries(dashboard):
    for panel in panels(dashboard["panels"]):
        for target in panel.get("targets", []):
            yield panel["id"], target


class DashboardTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.files = sorted(Path(__file__).parent.glob("AIBrix_*_Dashboard.json"))
        cls.bundle = [json.loads(path.read_text(encoding="utf-8")) for path in cls.files]
        cls.uids = {d["uid"] for d in cls.bundle}

    def test_groups_cover_bundle_once(self):
        installed = [d["uid"] for group in install.GROUPS
                     for d in install.dashboards("test", group)]
        self.assertEqual(len(self.files), len(self.uids))
        self.assertCountEqual(installed, self.uids)

    def test_panel_identity_layout_and_links(self):
        for d in self.bundle:
            with self.subTest(uid=d["uid"]):
                seen = set()
                for p in panels(d["panels"]):
                    self.assertNotIn(p["id"], seen)
                    seen.add(p["id"])
                    g = p["gridPos"]
                    self.assertGreaterEqual(g["x"], 0)
                    self.assertGreater(min(g["w"], g["h"]), 0)
                    self.assertLessEqual(g["x"] + g["w"], 24)
                    refs = [t["refId"] for t in p.get("targets", [])]
                    self.assertEqual(len(set(refs)), len(refs))
                for uid in re.findall(r'"/d/([a-zA-Z0-9_-]+)', json.dumps(d)):
                    self.assertIn(uid, self.uids)

    def test_prometheus_inputs_and_variables(self):
        for d in self.bundle:
            with self.subTest(uid=d["uid"]):
                self.assertEqual([v["name"] for v in d["__inputs"]], ["DS_PROMETHEUS"])
                variables = set()
                for v in d["templating"]["list"]:
                    self.assertNotIn(v["name"], variables)
                    if v["type"] == "query":
                        self.assertEqual(v["datasource"]["uid"], "${DS_PROMETHEUS}")
                        self.check_variables(v["definition"], variables)
                    variables.add(v["name"])
                for _, t in queries(d):
                    self.assertEqual(t["datasource"]["uid"], "${DS_PROMETHEUS}")
                    self.check_variables(t["expr"], variables)

    def check_variables(self, expr, variables):
        for name in re.findall(r"\$\{?([a-zA-Z_]\w*)", expr):
            self.assertIn(name, variables | {"__range", "__rate_interval", "__interval"})

    @unittest.skipUnless(shutil.which("promtool"), "promtool is not installed")
    def test_promql(self):
        rules = []
        for d in self.bundle:
            for panel_id, target in queries(d):
                expr = re.sub(r"\$\{?([a-zA-Z_]\w*)\}?", "5m", target["expr"])
                name = f"{d['uid']}_{panel_id}_{target['refId']}".replace("-", "_")
                rules.append({"record": "test_" + name, "expr": expr})
        payload = json.dumps({"groups": [{"name": "dashboards", "rules": rules}]})
        result = subprocess.run(["promtool", "check", "rules", "/dev/stdin"],
                                input=payload, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
