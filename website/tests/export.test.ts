import assert from "node:assert/strict";
import { globSync, readFileSync } from "node:fs";
import { test } from "node:test";
import { createDocsSearchClient } from "../lib/search.ts";
import { copyText } from "../components/document-text.ts";

const read = (path: string) => readFileSync(path, "utf8");
const files = new Set(globSync("**/*", { cwd: "out", withFileTypes: true })
  .filter(entry => entry.isFile()).map(entry => entry.parentPath + "/" + entry.name));

// Exercise the exported Fumadocs databases through the same client as the browser.
test("both languages publish every guide and blog article", async t => {
  t.mock.method(globalThis, "fetch", async (path: string) => new Response(read("out" + path)));
  const paths = (lang: string) => globSync("**/*.mdx", { cwd: "content/docs/" + lang }).sort();
  const guides = paths("en");
  assert.ok(guides.length);
  assert.deepEqual(paths("zh"), guides);
  for (const lang of ["en", "zh"]) {
    // Each guide can return a page plus two matching sections.
    const client = createDocsSearchClient(lang, guides.length * 3);
    const results = await client.search("");
    const urls = new Set(results.filter(hit => hit.type === "page").map(page => page.url));
    assert.equal(urls.size, guides.length);
    for (const guide of guides) {
      const url = `/${lang}/docs/` + guide.replace(/(^|\/)index\.mdx$/, "$1").replace(/\.mdx$/, "/");
      assert.ok(urls.has(url), `Missing search entry: ${url}`);
      assert.ok(files.has("out" + url + "index.html"), url);
    }
    for (const article of globSync("*.mdx", { cwd: "content/blog" })) {
      const slug = article.slice(0, -4);
      assert.ok(files.has(`out/${lang}/blog/${slug}/index.html`), slug);
    }
  }
});

test("copying a shell transcript keeps commands, variables and continuation lines", () => {
  assert.equal(copyText('$ kubectl get svc\nNAME  PORT\naibrix  80\n$ echo "$HOST"\n'), 'kubectl get svc\necho "$HOST"');
  assert.equal(copyText('  $ kubectl get \\\n    pods\nNAME'), 'kubectl get \\\n    pods');
  assert.equal(copyText('export HOST="$(hostname)"\necho "$HOST"\n'), 'export HOST="$(hostname)"\necho "$HOST"');
});

test("contributor numbers and first commits match the registry in the exported build", () => {
  const registry = JSON.parse(read("data/contributors.json"));
  const { revision, directory } = JSON.parse(read(".generated/people.json"));
  assert.ok(directory.length);
  for (const { id, serial, firstCommit } of directory) {
    assert.match(serial, /^\d{4,}$/);
    assert.deepEqual(registry[Number(serial) - 1], { id, firstCommit });
  }
  for (const lang of ["en", "zh"]) {
    const html = read(`out/${lang}/contributor/index.html`);
    assert.ok(html.includes(`https://github.com/vllm-project/aibrix/commit/${revision}`));
  }
});

test("internal links, anchors and assets resolve in the static export", () => {
  const anchors = new Map<string, Set<string>>();
  const links: [string, URL][] = [];
  for (const file of files) {
    if (!file.endsWith("/index.html")) continue;
    const route = file.slice(3, -"index.html".length);
    const html = read(file).replace(/<script\b[^>]*>[\s\S]*?<\/script>/g, "");
    const lang = route.startsWith("/zh/") ? "zh-CN" : "en";
    assert.ok(html.includes(`<html lang="${lang}"`), route);
    if (/^\/(en|zh)\/docs\//.test(route)) {
      const toc = html.split('id="nd-toc"')[1];
      for (const [, id] of html.matchAll(/<h4 id="([^"]+)"/g)) {
        assert.ok(toc?.includes(`href="#${id}"`), `Missing TOC entry: ${route}#${id}`);
      }
    }
    anchors.set(route, new Set(Array.from(html.matchAll(/\sid="([^"]+)"/g), m => m[1])));
    for (const [, target] of html.matchAll(/<(?:a|img|video|source|link)\b[^>]*?\s(?:href|src)="([^"]+)"/g)) {
      const url = new URL(target, "https://site.test" + route);
      if (url.origin === "https://site.test") links.push([route, url]);
    }
  }
  assert.ok(links.length);
  const broken = new Set();
  for (const [from, url] of links) {
    const path = decodeURIComponent(url.pathname);
    if (/^\/(en|zh)\/blog\//.test(from) && /^\/(en|zh)\/docs\//.test(path)) {
      assert.equal(path.split("/")[1], from.split("/")[1], `${from} -> ${path}`);
    }
    const page = anchors.get(path.endsWith("/") ? path : path + "/");
    if (page ? url.hash && !page.has(decodeURIComponent(url.hash.slice(1))) : !files.has("out" + path)) {
      broken.add(`${from} -> ${path}${url.hash}`);
    }
  }
  assert.deepEqual([...broken], []);
});
