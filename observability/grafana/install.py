#!/usr/bin/env python3
"""Install AIBrix dashboards in an existing Grafana instance."""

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


GROUPS = {
    "workloads": ("Workload_Overview", "ModelWarmup", "Orchestration", "Control_Plane_Runtime"),
    "inference": ("Model_Serving_Overview", "Envoy_Gateway", "Envoy_Gateway_Plugins",
                  "vLLM_Engine", "ModelClaim_Runtime", "Phase0_Performance_Baseline"),
}
SIGNALS = {
    "workloads": ("aibrix_modelwarmup_collect_success", "aibrix_orchestration_collect_success",
                  "controller_runtime_reconcile_total"),
    "inference": ("gateway_in_flight_requests", "envoy_server_live", "vllm:generation_tokens_total",
                  "aibrix_modelclaim_desired_replicas", "aibrix_perf_requests_completed_total"),
}
MANAGED = "aibrix-installer"


def dashboards(datasource, group="all"):
    names = GROUPS[group] if group != "all" else sum(GROUPS.values(), ())
    for name in names:
        path = Path(__file__).with_name(f"AIBrix_{name}_Dashboard.json")

        def bind(obj):
            if obj.get("uid") == "${DS_PROMETHEUS}" and obj.get("type") == "prometheus":
                obj["uid"] = datasource
            return obj

        dashboard = json.loads(path.read_text(encoding="utf-8"), object_hook=bind)
        dashboard.pop("__inputs")
        dashboard["tags"].append(MANAGED)
        yield dashboard


def check_signals(api, datasource, group):
    groups = SIGNALS if group == "all" else [group]
    for key in groups:
        for metric in SIGNALS[key]:
            query = urlencode({"query": "count(" + metric + ")"})
            if metric.endswith("_collect_success"):
                query = urlencode({"query": "min(" + metric + ")"})
            try:
                result = api(f"datasources/proxy/uid/{datasource}/api/v1/query?{query}")
                samples = result["data"]["result"]
                if not samples or float(samples[0]["value"][1]) < 1:
                    print(f"Warning: missing or unhealthy signal {metric}")
            except (URLError, KeyError, ValueError, TimeoutError):
                print(f"Warning: cannot query {metric}. Check data source access.")


def install(api, url, datasource, folder, apply, group="all", create_folder=None,
            upgrade=False, backup_dir=None):
    source_uid = quote(datasource, safe="")
    source = api("datasources/uid/" + source_uid)
    if source["type"] != "prometheus":
        raise ValueError("Select a Prometheus data source UID")
    if create_folder and not folder:
        raise ValueError("--create-folder requires --folder UID")
    if upgrade and apply and not backup_dir:
        raise ValueError("--upgrade --apply requires --backup-dir")
    missing = False
    if folder:
        found = api("folders/" + quote(folder, safe=""), optional=True)
        missing = found is None
        if missing and not create_folder:
            raise ValueError("Folder not found. Supply --create-folder TITLE to create it.")
        if not missing and create_folder and found["title"] != create_folder:
            raise ValueError("Folder UID already belongs to a different title")

    check_signals(api, source_uid, group)
    pending = []
    backups = {}
    for dashboard in dashboards(datasource, group):
        uid = dashboard["uid"]
        existing = api("dashboards/uid/" + uid, optional=True)
        if existing:
            current = existing["dashboard"]
            if (existing["meta"].get("folderUid", "") != folder
                    or current["title"] != dashboard["title"]
                    or "aibrix" not in current.get("tags", [])):
                raise ValueError(f"Conflicting dashboard UID {uid}. No dashboards written.")
            if not upgrade:
                print(f"Keep {url}/d/{uid}")
                continue
            if MANAGED not in current["tags"] or existing["meta"].get("provisioned"):
                raise ValueError(f"Cannot upgrade unmanaged dashboard {uid}")
            # Keep optimistic concurrency checks enabled even for explicit upgrades.
            dashboard.update(id=current["id"], version=current["version"])
            if dashboard == current:
                print(f"Keep {url}/d/{uid}")
                continue
            backups[uid] = current
        pending.append(dashboard)
        action = "Update" if existing else "Create"
        print(f"{action} {url}/d/{uid}")

    if missing:
        print(f"Create folder {create_folder} ({folder})")
    if not apply:
        print("Dry run. Use --apply to write changes.")
        return
    if backups:
        path = Path(backup_dir)
        path.mkdir(parents=True, exist_ok=True)
        for uid, current in backups.items():
            with (path / f"{uid}.json").open("x", encoding="utf-8") as out:
                json.dump(current, out, indent=2)
    if missing:
        api("folders", {"uid": folder, "title": create_folder})
    for dashboard in pending:
        result = api("dashboards/db", {
            "dashboard": dashboard, "folderUid": folder, "overwrite": False,
        })
        print(f"Installed {url}/d/{result['uid']}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--datasource", required=True, help="Prometheus data source UID")
    parser.add_argument("--folder", default="", help="Folder UID (default: General)")
    parser.add_argument("--create-folder", metavar="TITLE", help="Create the folder if missing")
    selection = parser.add_mutually_exclusive_group()
    selection.add_argument("--group", choices=GROUPS, default="all")
    selection.add_argument("--all", dest="group", action="store_const", const="all",
                           help="Install all dashboards (default)")
    parser.add_argument("--upgrade", action="store_true", help="Replace managed dashboards")
    parser.add_argument("--backup-dir", help="Save previous JSON files before upgrading")
    parser.add_argument("--apply", action="store_true", help="Write changes after preflight")
    args = parser.parse_args()
    url = os.environ.get("GRAFANA_URL", "").rstrip("/")
    token = os.environ.get("GRAFANA_TOKEN")
    if not url or not token:
        parser.error("Set GRAFANA_URL and GRAFANA_TOKEN")
    install(grafana(url, token), url, args.datasource, args.folder, args.apply,
            args.group, args.create_folder, args.upgrade, args.backup_dir)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError) as exc:
        sys.exit(f"Grafana installation failed: {exc}")
