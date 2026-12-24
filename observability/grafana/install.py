#!/usr/bin/env python3
"""Install the AIBrix workload dashboards in an existing Grafana instance."""

import argparse
import json
import os
import sys
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    # Never forward the service account token to another origin.
    def redirect_request(self, *args):
        return None


def grafana(url, token):
    parsed = urlsplit(url)
    local = parsed.hostname in ("localhost", "127.0.0.1", "::1")
    if not parsed.hostname or parsed.username or parsed.query or parsed.fragment or (
        parsed.scheme != "https" and not (local and parsed.scheme == "http")
    ):
        raise ValueError("Use an HTTPS Grafana URL or HTTP on localhost")
    opener = build_opener(NoRedirect())

    def api(path, body=None, optional=False):
        request = Request(
            url + "/api/" + path,
            data=json.dumps(body).encode() if body is not None else None,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + token},
        )
        try:
            with opener.open(request, timeout=20) as response:
                return json.load(response)
        except HTTPError as exc:
            if optional and exc.code == 404:
                return None
            raise

    return api


def dashboards(datasource):
    for name in ("Workload_Overview", "ModelWarmup", "Orchestration"):
        path = Path(__file__).with_name(f"AIBrix_{name}_Dashboard.json")

        def bind(obj):
            if obj.get("uid") == "${DS_PROMETHEUS}" and obj.get("type") == "prometheus":
                obj["uid"] = datasource
            return obj

        dashboard = json.loads(path.read_text(encoding="utf-8"), object_hook=bind)
        dashboard.pop("__inputs")
        yield dashboard


def install(api, url, datasource, folder, apply):
    source = api("datasources/uid/" + quote(datasource, safe=""))
    if source["type"] != "prometheus":
        raise ValueError("Select a Prometheus data source UID")
    if folder:
        api("folders/" + quote(folder, safe=""))

    for metric in ("aibrix_modelwarmup_collect_success", "aibrix_orchestration_collect_success"):
        query = urlencode({"query": metric})
        try:
            result = api(f"datasources/proxy/uid/{quote(datasource, safe='')}/api/v1/query?{query}")
            samples = result["data"]["result"]
            if not samples or any(s["value"][1] != "1" for s in samples):
                print(f"Warning: check controller collection for {metric}")
        except (URLError, KeyError, ValueError):
            print(f"Warning: cannot query {metric}. Check data source access.")

    pending = []
    for dashboard in dashboards(datasource):
        uid = dashboard["uid"]
        existing = api("dashboards/uid/" + uid, optional=True)
        if existing:
            current = existing["dashboard"]
            if (existing["meta"].get("folderUid", "") != folder
                    or current["title"] != dashboard["title"]
                    or "aibrix-workloads" not in current.get("tags", [])):
                raise ValueError(f"Conflicting dashboard UID {uid}. No dashboards written.")
            print(f"Keep {url}/d/{uid}")
        else:
            pending.append(dashboard)
            print(f"Create {url}/d/{uid}")

    if not apply:
        print("Dry run. Use --apply to create missing dashboards.")
        return
    for dashboard in pending:
        result = api("dashboards/db", {
            "dashboard": dashboard, "folderUid": folder, "overwrite": False,
        })
        print(f"Installed {url}/d/{result['uid']}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--datasource", required=True, help="Prometheus data source UID")
    parser.add_argument("--folder", default="", help="Existing folder UID (default: General)")
    parser.add_argument("--apply", action="store_true", help="Create missing dashboards")
    args = parser.parse_args()
    url = os.environ.get("GRAFANA_URL", "").rstrip("/")
    token = os.environ.get("GRAFANA_TOKEN")
    if not url or not token:
        parser.error("Set GRAFANA_URL and GRAFANA_TOKEN")
    install(grafana(url, token), url, args.datasource, args.folder, args.apply)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, URLError, TimeoutError) as exc:
        sys.exit(f"Grafana installation failed: {exc}")
