"""Prepare navigation shared by the website, Markdown export and search index."""

from bs4 import Tag


def related_links(body, lang):
    for section in body.select("section#see-also, section#related-pages, section#where-to-go-next"):
        section["class"] = ["related-documents"]

    # Keep both source sections when See also and What's next share a destination.
    for block in body.select(".admonition.seealso, .sd-card:has(ul)"):
        seealso = "seealso" in block["class"]
        anchor = "related-documents" if seealso else "whats-next"
        section = body.new_tag("section", id=anchor, attrs={"class": "related-documents"})
        heading = body.new_tag("h2")
        heading.string = block.select_one(".admonition-title, .sd-card-title").get_text(strip=True)
        section.append(heading)
        if seealso:
            links = body.new_tag("ul")
            for entry in block.select("dt"):
                description = entry.find_next_sibling("dd").p
                entry.name = "li"
                entry.append("：" if lang == "zh" else ": ")
                entry.extend(list(description.contents))
                links.append(entry)
            section.append(links)
        else:
            section.append(block.ul)
        block.decompose()
        body.append(section)


def card_list(body, links):
    # A semantic list keeps the same destinations in the copied Markdown.
    listing = body.new_tag("ul", attrs={"class": "guide-cards"})
    for link in links:
        item = body.new_tag("li")
        item.append(link)
        listing.append(item)
    return listing


def landing_page(body):
    intro = body.select_one("#welcome-to-aibrix")
    start = body.select_one("#where-to-start")
    # The sidebar already contains the full Sphinx table of contents.
    body.select_one("#documentation").decompose()
    tracks = start.select(".sd-card")
    title = start.h1.extract()
    title.name = "h2"
    start.clear()
    start.append(title)
    for track in tracks:
        heading = body.new_tag("h3")
        heading.string = track.select_one(".sd-card-title").get_text(strip=True)
        section = body.new_tag("section", id=track.a["href"].rstrip("/").split("/")[-1])
        section.append(heading)
        section.append(track.select_one("p.sd-card-text"))
        section.append(card_list(body, track.select("a[href]")))
        start.append(section)
    intro.p.insert_after(start)
    features = start.find_next_sibling("p")
    features.name = "h2"
    feature_section = body.new_tag("section", id="features")
    intro.append(feature_section)
    feature_section.extend([features, intro.find("ul", recursive=False)])


def document_blocks(container):
    """Keep sections and anchors around native Fumadocs card slots."""
    parts = []
    for child in container.contents:
        cards = isinstance(child, Tag) and "guide-cards" in child.get("class", [])
        if not cards and not (child.name == "section" and child.select_one(".guide-cards")):
            parts.append(str(child))
            continue
        if parts:
            yield {"html": "".join(parts)}
            parts.clear()
        if cards:
            yield {"cards": [
                {"href": li.a["href"], "title": li.a.get_text(strip=True)}
                for li in child.find_all("li")
            ]}
        else:
            yield {"id": child["id"], "children": list(document_blocks(child))}
    if parts:
        yield {"html": "".join(parts)}
