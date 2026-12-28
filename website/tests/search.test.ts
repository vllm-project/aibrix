import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { renderToMarkdown } from "fumadocs-core/server";
import { createSearchAPI } from "fumadocs-core/search/server";
import { register } from "fumadocs-mdx/node";
import { basePath } from "../lib/urls.ts";
import { createDocsSearchClient, resultRows, searchTokenizer } from "../lib/search.ts";

register();
const fixture = "./fixtures/guide.mdx?collection=en";
const guide = await import(fixture);

test("MDX renders equations, heading IDs, line numbers and highlighted code", () => {
  const html = renderToStaticMarkup(createElement(guide.default));
  assert.match(html, /<math\b/);
  assert.match(html, /<h2 id="session">/);
  const block = html.match(/<code data-line-numbers[^>]*>([\s\S]*?)<\/code>/)?.[1];
  assert.ok(block);
  const lines = [...block.matchAll(/<span class="line( highlighted)?">/g)];
  assert.deepEqual(lines.map(line => Boolean(line[1])), [false, true, true]);
  for (const theme of ["light", "dark"]) {
    const colors = block.match(new RegExp(`--shiki-${theme}:#[0-9a-f]+`, "gi"));
    assert.ok(new Set(colors).size > 1);
  }
});

test("linked images keep the deployment prefix in HTML and copied Markdown", async () => {
  const path = basePath + "/images/guide.png";
  const html = renderToStaticMarkup(createElement(guide.default));
  assert.ok(html.includes(`href="${path}"`) && html.includes(`src="${path}"`));
  const markdown = await renderToMarkdown(createElement(guide._markdown));
  assert.ok(markdown.includes(`[![Diagram](${path})](${path})`));
});

test("search matches word forms, commands and YAML excerpts in the selected language", async t => {
  const indexes = new Map<string, string>();
  t.mock.method(globalThis, "fetch", async (path: string) => new Response(indexes.get(path)));

  for (const lang of ["en", "zh"]) {
    const url = `/${lang}/docs/example/`;
    const title = lang === "en" ? guide.frontmatter.title : "路由";
    const api = createSearchAPI("advanced", {
      tokenizer: searchTokenizer(lang),
      indexes: [
        { id: url, url, title, structuredData: guide.structuredData },
        {
          id: url + "other/", url: url + "other/", title: "Other",
          structuredData: { headings: [], contents: [{ heading: undefined, content: title }] },
        },
      ],
    });
    indexes.set(`${basePath}/${lang}/search-index.json`, await (await api.staticGET()).text());

    const client = createDocsSearchClient(lang);
    for (const [term, excerpt] of [
      ["NODE_PORT", "export NODE_PORT=8080"],
      ["apiVersion", "apiVersion: v1\nkind: List"],
      ["schedulerName", "spec:\n  schedulerName: custom"],
    ]) {
      const hits = await client.search(term);
      assert.ok(hits.some(hit => hit.content === excerpt && hit.url === url + "#session"), term);
    }
    const results = resultRows(await client.search(title), title);
    assert.deepEqual(results.map(row => row.url), [url, url + "other/"]);
    if (lang === "en") {
      for (const term of ["affinity", "affinities"]) {
        assert.equal(resultRows(await client.search(term), term)[0].url, url + "#session");
      }
    }
  }
});
