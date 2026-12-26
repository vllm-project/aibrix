import assert from "node:assert/strict";
import { globSync, readFileSync } from "node:fs";
import { test } from "node:test";

const read = path => readFileSync(path, "utf8");
const files = new Set(globSync("**/*", { cwd: "out", withFileTypes: true })
  .filter(entry => entry.isFile()).map(entry => entry.parentPath + "/" + entry.name));

test("both languages publish every guide and blog article", () => {
  const paths = lang => globSync("**/*.mdx", { cwd: "content/docs/" + lang }).sort();
  const guides = paths("en");
  assert.ok(guides.length);
  assert.deepEqual(paths("zh"), guides);
  for (const lang of ["en", "zh"]) {
    const index = JSON.parse(read(`out/${lang}/search.json`));
    const urls = new Set(index.map(page => page.url));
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

test("internal links, anchors and assets resolve in the static export", () => {
  const anchors = new Map();
  const links = [];
  for (const file of files) {
    if (!file.endsWith("/index.html")) continue;
    const route = file.slice(3, -"index.html".length);
    const html = read(file).replace(/<script\b[^>]*>[\s\S]*?<\/script>/g, "");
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
    const page = anchors.get(path.endsWith("/") ? path : path + "/");
    if (page ? url.hash && !page.has(decodeURIComponent(url.hash.slice(1))) : !files.has("out" + path)) {
      broken.add(`${from} -> ${path}${url.hash}`);
    }
  }
  assert.deepEqual([...broken], []);
});
