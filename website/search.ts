import type { SortedResult } from "fumadocs-core/search";
import { staticClient } from "fumadocs-core/search/client/orama-static";

export function createDocsSearchClient(locale: string) {
  return staticClient({
    from: `/${locale}/search-index.json`,
    locale,
    search: {
      groupBy: { properties: ["page_id"], maxResult: 2 },
      // Prefer title hits over repeated terms in large code blocks.
      sortBy: (a, b) => b[1] * (b[2].type === "page" ? 2 : 1) - a[1] * (a[2].type === "page" ? 2 : 1),
    },
  });
}

// Fumadocs returns a page followed by its matching headings and text.
// Keep one row per page, linking the preview to the best matching section.
export function resultRows(results: SortedResult[], query: string) {
  const term = query.trim().toLowerCase();
  const rows = [];
  for (const [i, page] of results.entries()) {
    if (page.type !== "page") continue;
    const next = results[i + 1];
    const hit = term && next?.type !== "page" ? next : undefined;
    const text = (hit?.content ?? page.breadcrumbs?.join(" › ") ?? "").replace(/\s+/g, " ").trim();
    const start = Math.max(0, text.toLowerCase().indexOf(term) - 32);
    rows.push({
      id: page.id,
      title: page.content,
      url: hit && !page.content.toLowerCase().includes(term) ? hit.url : page.url,
      excerpt: (start ? "…" : "") + text.slice(start, start + 125),
    });
    if (!term && rows.length === 12) break;
  }
  return rows;
}
