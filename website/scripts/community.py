"""Prepare public AIBrix posts and contributor cards for a static export."""

import json
import re
import shutil
import subprocess
import tarfile
from collections import Counter
from datetime import datetime, timezone
from pathlib import Path

import nh3
import yaml
from bs4 import BeautifulSoup
from markdown_it import MarkdownIt

ROOT = Path(__file__).resolve().parents[1]
CACHE = ROOT / ".generated"
ASSETS = ROOT / "public/journal"
BLOG_REV = "899799a4c2ab05d9d3fb371d7244e79ab3454d27"
CODE_REV = "84bdcd94fba9b7c0c57f7cc5587c6df892714146"


def download(name, *args):
    path = CACHE / name
    if not path.exists():
        temp = path.with_suffix(".part")
        with temp.open("wb") as file:
            subprocess.run(["gh", "api", *args], check=True, stdout=file)
        temp.replace(path)
    return path


def save(name, data):
    path = CACHE / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")


def card_highlights(history):
    featured = history[0]
    highlights = [featured]
    seen = {featured["title"].strip().lower()}
    for commit in history:
        title = commit["title"].strip().lower()
        if title in seen or re.match(r"merge (branch|pull request|remote-tracking branch)\b", title):
            continue
        highlights.append(commit)
        seen.add(title)
        if len(highlights) == 4:
            break
    return highlights


def contributors():
    authors = download(
        CODE_REV + ".jsonl", "--paginate",
        f"repos/vllm-project/aibrix/commits?per_page=100&sha={CODE_REV}",
        "--jq", '.[] | select(.author.type=="User") | [.sha,.author.login,.author.id]',
    )
    accounts = {}
    for row in authors.read_text().splitlines():
        sha, login, user_id = json.loads(row)
        accounts[sha] = login, user_id
    # Resolve roles against the project's published roster, independent of rank.
    roster = (ROOT.parent / "docs/source/community/community.rst").read_text()
    active, emeritus = roster.split("Emeritus Maintainers will", 1)
    roles = {}
    for section, role in [(active, "Maintainer"), (emeritus, "Emeritus")]:
        for login in re.findall(r"`@([\w-]+) <https://github.com/", section):
            roles[login.lower()] = role

    commits = subprocess.check_output(
        ["git", "log", "--no-merges", "--reverse", "--format=%H%x09%ct%x09%s", CODE_REV],
        cwd=ROOT, text=True,
    )
    people = {}
    for line in commits.splitlines():
        sha, timestamp, subject = line.split("\t", 2)
        if sha not in accounts:
            continue
        date = datetime.fromtimestamp(int(timestamp), tz=timezone.utc).date().isoformat()
        login, user_id = accounts[sha]
        if user_id not in people:
            people[user_id] = {
                "login": login, "id": user_id, "since": date, "serial": f"{len(people) + 1:04}",
                "role": roles.get(login.lower(), "Contributor"), "commits": [], "seal": "commit:" + sha,
            }
        people[user_id]["commits"].append({"id": sha, "date": date, "title": subject})
    if len(accounts) != sum(len(p["commits"]) for p in people.values()):
        raise RuntimeError("Fetch the full AIBrix history before building the directory")

    directory = []
    for person in people.values():
        history = sorted(reversed(person.pop("commits")), key=lambda c: c["date"], reverse=True)
        year = history[0]["date"][:4]
        count = sum(entry["date"].startswith(year) for entry in history)
        save(f'profiles/{person["login"]}.json', history)
        directory.append({
            **person, "total": len(history), "latest": history[:2],
            "highlights": card_highlights(history),
            "annual": {"year": year, "count": count, "icon": ("pine", "snowflake", "sparkle")[person["id"] % 3]},
        })
    directory.sort(key=lambda p: -p["total"])
    save("people.json", directory)
    print(f"Contributors: {len(directory)} GitHub accounts at {CODE_REV[:8]}")


def blog():
    archive = download(BLOG_REV + ".tar.gz", "repos/aibrix/aibrix.github.io/tarball/" + BLOG_REV)
    renderer = MarkdownIt().enable(["table", "strikethrough"])
    posts = []
    with tarfile.open(archive) as files:
        for member in files:
            if not member.isfile():
                continue
            path = Path(*Path(member.name).parts[1:])
            if ".." in path.parts:
                raise ValueError(f"Invalid archive path {path}")
            if path.parts[:2] in (("static", "images"), ("static", "videos")) or path.name == "LICENSE":
                dest = ASSETS / (path.relative_to("static") if path.parts[0] == "static" else path)
                dest.parent.mkdir(parents=True, exist_ok=True)
                with dest.open("wb") as output:
                    shutil.copyfileobj(files.extractfile(member), output)
            if path.parent != Path("content/posts") or path.suffix != ".md":
                continue
            _, header, markdown = files.extractfile(member).read().decode().split("---", 2)
            meta = yaml.safe_load(header)
            if meta["draft"]:
                continue
            html = nh3.clean(
                renderer.render(markdown), tags=nh3.ALLOWED_TAGS | {"video", "source"},
                attributes={**nh3.ALLOWED_ATTRIBUTES, "video": {"controls", "playsinline", "preload"},
                            "source": {"src", "type"}, "code": {"class"}},
            )
            body = BeautifulSoup(html, "html.parser")
            headings = []
            anchors = Counter()
            for heading in body.select("h2, h3, h4"):
                label = heading.get_text(" ", strip=True)
                key = re.sub(r"[^\w -]", "", label.lower()).replace(" ", "-")
                anchor = key if not anchors[key] else f"{key}-{anchors[key]}"
                anchors[key] += 1
                heading["id"] = anchor
                if heading.name == "h2":
                    headings.append({"id": anchor, "label": label})
            for tag in body.select("[src], a[href]"):
                attr = "src" if tag.has_attr("src") else "href"
                url = tag[attr].removeprefix("https://aibrix.github.io")
                if url.startswith(("/images/", "/videos/")):
                    tag[attr] = "/journal" + url
                elif url.startswith("/posts/"):
                    tag[attr] = "../" + url.removeprefix("/posts/")
            for pre in body.select("pre"):
                language = pre.code.get("class", [""])[0].removeprefix("language-") if pre.code else ""
                wrapper = body.new_tag("div", attrs={"class": "highlight", "data-language": language})
                pre.wrap(wrapper)
            posts.append({"slug": path.stem, "title": meta["title"], "date": meta["date"],
                          "authors": meta.get("author", [])})
            save(f"articles/{path.stem}.json", {"html": str(body), "headings": headings})
    save("posts.json", sorted(posts, key=lambda p: p["date"], reverse=True))
    print(f"Blog: {len(posts)} posts at {BLOG_REV[:8]}")


if __name__ == "__main__":
    CACHE.mkdir(exist_ok=True)
    download("stars.json", "repos/vllm-project/aibrix", "--jq", ".stargazers_count")
    blog()
    contributors()
