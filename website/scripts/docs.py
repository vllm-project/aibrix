"""Render the existing RST and gettext catalogs for the Next.js documentation UI."""

import json
import re
import shutil
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import urljoin

from bs4 import BeautifulSoup
from markdownify import markdownify
from sphinx.application import Sphinx

from navigation import card_list, document_blocks, landing_page, related_links

ROOT = Path(__file__).resolve().parents[1]
SOURCE = ROOT.parent / "docs/source"
BUILD = ROOT / ".generated"
PUBLIC = ROOT / "public/manual"


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, ensure_ascii=False), encoding="utf-8")


def site_excerpts(work, base, pages):
    """Reuse the same localized Sphinx output on the homepage and contributor pages."""
    def document(path):
        return BeautifulSoup(json.loads((work / f"{path}.fjson").read_text())["body"], "html.parser")

    index = document("index").select_one("#welcome-to-aibrix")
    overview = document("getting_started/overview")
    community = document("community/community")
    # The localized list has the same order as the English RST bullet list.
    labels = re.findall(r"^- \*\*(.+?)\*\*:", (SOURCE / "index.rst").read_text(), re.M)
    descriptions = {}
    for label, item in zip(labels, index.select("ul > li > p"), strict=True):
        item.strong.decompose()
        descriptions[label] = item.get_text(strip=True).lstrip(":： ")

    # Use the same localized title and URL as the documentation page tree.
    def feature(url, description):
        return {"href": url, "title": pages[url]["name"], "body": description}

    routing = base + "features/gateway-routing/"
    features = {
        "gateway": feature(routing + "gateway-plugins/", descriptions["LLM Gateway and Routing"]),
        "autoscaling": feature(base + "features/scaling-performance/autoscaling/autoscaling/",
                               descriptions["LLM App-Tailored Autoscaler"]),
        "cache": feature(base + "features/scaling-performance/kvcache-offloading/",
                         descriptions["KVCache Offloading and Cross-Engine KV Reuse"]),
        "pd-disaggregation": feature(routing + "pd-disaggregation/",
                                     descriptions["Prefill-Decode Disaggregation (PD)"]),
        "lora": feature(base + "features/model-serving/lora-dynamic-loading/",
                        descriptions["High-Density LoRA Management"]),
        "omni": feature(routing + "omni/", descriptions["Multi-Modal Serving"]),
    }

    focus = {}
    for row in community.select("#maintainers-areas-of-focus tbody tr"):
        account, area = row.find_all("td")
        focus[account.a.get_text(strip=True).removeprefix("@").lower()] = area.get_text(strip=True)
    return {
        "title": overview.select_one("#what-aibrix-is > p > strong").get_text(strip=True),
        "intro": re.split(r"(?<=[。.])", index.p.get_text(strip=True), maxsplit=1)[0],
        "heading": index.find_all("p", recursive=False)[1].get_text(strip=True).rstrip(":："),
        "engines": pages[base + "features/model-serving/multi-engine/"]["name"],
        "features": features,
        "thanks": community.select_one("#how-to-become-a-maintainer > p:last-child").get_text(strip=True),
        "focus": focus,
    }


def render(lang, locale, work):
    out = BUILD / lang
    # Sphinx's JSON builder resolves cross-references, sample includes and
    # translations, but leaves all layout, navigation and styling to Fumadocs.
    Sphinx(
        str(SOURCE), str(SOURCE), str(work), str(work / ".doctrees"), "json",
        confoverrides={
            "language": locale, "html_theme": "basic", "html_theme_options": {},
            "intersphinx_mapping": {},
        },
        status=None,
        freshenv=True,
    ).build(force_all=True)

    base = f"/{lang}/docs/"
    pages = {}
    search = []
    for source in sorted(SOURCE.rglob("*.rst")):
        name = source.relative_to(SOURCE).with_suffix("")
        slug = name.parent if name.name == "index" else name
        url = urljoin(base, f"{slug}/")
        data = json.loads((work / name.with_suffix(".fjson")).read_text())
        body = BeautifulSoup(data["body"], "html.parser")
        # Fumadocs builds its own navigation from the section headings.
        for element in body.select(".headerlink, nav.contents.local"):
            element.decompose()
        for link in body.select("a.toc-backref"):
            link.unwrap()
        for block in body.select(".highlight"):
            for cls in block.parent.get("class", []):
                if cls.startswith("highlight-"):
                    block["data-language"] = cls.removeprefix("highlight-")
        title = body.h1.get_text(" ", strip=True)
        body.h1.decompose()
        if url == base:
            body.select_one(".image-reference").decompose()

        for tag in body.select("[href], [src]"):
            attr = "href" if tag.has_attr("href") else "src"
            # Explicit HTML links are relative to the original .html file.
            # Sphinx-generated references already target directory URLs.
            target = tag[attr]
            if target.endswith(".html") and "://" not in target:
                path = urljoin(base + str(name) + ".html", target[:-5] + "/")
            elif target.startswith("../../../pkg/"):
                path = urljoin("https://github.com/vllm-project/aibrix/blob/main/",
                               target.removeprefix("../../../"))
            else:
                path = urljoin(url, target)
            for folder in ("_images", "_downloads"):
                path = path.replace(f"{base}{folder}/", f"/manual/{lang}/{folder}/")
            tag[attr] = path

        groups = []
        for tree in body.select(".toctree-wrapper"):
            caption = tree.select_one(".caption")
            links = tree.select("li.toctree-l1 > a")
            groups.append((caption.get_text(strip=True) if caption else "", [a["href"] for a in links]))
            if url != base:
                if caption:
                    tree.insert_before(caption.extract())
                tree.replace_with(card_list(body, links))

        if url == base:
            landing_page(body)
        else:
            related_links(body, lang)

        toc = []
        for heading in body.select("section > h2, section > h3"):
            anchor = heading.parent.get("id")
            if anchor:
                toc.append({"title": heading.get_text(" ", strip=True),
                            "url": "#" + anchor, "depth": int(heading.name[1])})

        pages[url] = {"name": title, "groups": groups}
        markdown = PUBLIC / lang / slug / "index.md"
        markdown.parent.mkdir(parents=True, exist_ok=True)
        markdown.write_text(f"# {title}\n\n" + markdownify(str(body), heading_style="ATX"), encoding="utf-8")
        search.append({"title": title, "url": url, "text": " ".join(body.stripped_strings)})
        write_json(out / "pages" / slug / "page.json", {
            "title": title, "blocks": list(document_blocks(body)), "toc": toc, "source": str(name) + ".rst"
        })

    write_json(out / "excerpts.json", site_excerpts(work, base, pages))

    def item(url):
        page = pages[url]
        # Fumadocs matches active folders against a slashless pathname.
        entry = {"type": "page", "url": url.rstrip("/"), "name": page["name"]}
        children = [item(sub) for _, links in page["groups"] for sub in links]
        if children:
            return {"type": "folder", "name": page["name"], "index": entry,
                    "children": children}
        return entry

    nodes = []
    for group, links in pages[base]["groups"]:
        children = [item(link) for link in links]
        if len(children) == 1:
            nodes.extend(children)
        elif children:
            nodes.append({"type": "folder", "name": group, "children": children})
    write_json(out / "tree.json", {"$id": lang, "name": "AIBrix", "children": nodes})
    write_json(out / "urls.json", list(pages))
    write_json(PUBLIC / lang / "search.json", search)
    for directory in ("_images", "_downloads"):
        if (work / directory).exists():
            shutil.copytree(work / directory, PUBLIC / lang / directory, dirs_exist_ok=True)
    print(f"{lang}: {len(pages)} pages")


if __name__ == "__main__":
    # Each locale needs its own process because Sphinx registers global directives.
    if len(sys.argv) == 1:
        for language in ("en", "zh"):
            subprocess.run([sys.executable, __file__, language], check=True)
    else:
        with TemporaryDirectory() as tmp:
            render(sys.argv[1], {"en": "en", "zh": "zh_CN"}[sys.argv[1]], Path(tmp))
