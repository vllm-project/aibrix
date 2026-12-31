import assert from "node:assert/strict";
import { globSync, readFileSync } from "node:fs";
import { test } from "node:test";
import { frontmatter } from "fumadocs-core/content/md/frontmatter";
import { pageSchema } from "fumadocs-core/source/schema";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createDocsSearchClient } from "../lib/search.ts";
import { basePath } from "../lib/urls.ts";
import { copyText } from "../lib/copy-text.ts";

const read = (path: string) => readFileSync(path, "utf8");
const files = new Set(globSync("**/*", { cwd: "out", withFileTypes: true })
  .filter(entry => entry.isFile()).map(entry => entry.parentPath + "/" + entry.name));

// Exercise the exported Fumadocs databases through the same client as the browser.
test("both languages publish every guide and blog article", async t => {
  t.mock.method(globalThis, "fetch", async (path: string) => {
    assert.ok(path.startsWith(basePath + "/"), path);
    return new Response(read("out" + path.slice(basePath.length)));
  });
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
    for (const article of globSync("*.mdx", { cwd: "content/blog/en" })) {
      const slug = article.slice(0, -4);
      assert.ok(files.has(`out/${lang}/blog/${slug}/index.html`), slug);
    }
  }
});

test("page metadata matches the source language, front matter and canonical URLs", () => {
  const deployment = process.env.READTHEDOCS_CANONICAL_URL;
  const publicSite = deployment && process.env.READTHEDOCS_VERSION_TYPE !== "external" &&
    !deployment.includes(".readthedocs.build/") ? deployment.replace(/\/$/, "") : "https://aibrix.readthedocs.io/latest";
  const expected = new Set<string>();

  function check(path: string, source?: string, article = false) {
    const head = read(`out${path}index.html`).split("</head>")[0];
    const description = source ? pageSchema.parse(frontmatter(read(source)).data).description : undefined;
    const meta = description ? renderToStaticMarkup(createElement("meta", { name: "description", content: description })) : null;
    assert.deepEqual(head.match(/<meta name="description"[^>]*>/g) ?? [], meta ? [meta] : [], path);

    const en = publicSite + path.replace(/^\/zh\/$/, "/").replace(/^\/zh\//, "/en/");
    const zh = publicSite + (path === "/" ? "/zh/" : path.replace(/^\/en\//, "/zh/"));
    const canonical = article ? en : publicSite + path;
    expected.add(canonical);
    assert.deepEqual([...head.matchAll(/<link rel="canonical" href="([^"]+)"/g)].map(m => m[1]), [canonical], path);
    const alternates = [...head.matchAll(/<link rel="alternate" hreflang="([^"]+)" href="([^"]+)"/gi)];
    assert.deepEqual(Object.fromEntries(alternates.map(([, lang, url]) => [lang, url])),
      article ? {} : { en, "zh-CN": zh, "x-default": en }, path);
    return head;
  }

  for (const lang of ["en", "zh"]) {
    const home = check(lang === "en" ? "/" : "/zh/", `content/docs/${lang}/index.mdx`);
    const title = lang === "en" ? "Control Plane for LLM Inference on Kubernetes" : "Kubernetes 上的 LLM 推理控制面";
    assert.ok(home.includes(`<title>AIBrix — ${title}</title>`));
    for (const file of globSync("**/*.mdx", { cwd: `content/docs/${lang}` })) {
      const slug = file.replace(/(^|\/)index\.mdx$/, "$1").replace(/\.mdx$/, "/");
      check(`/${lang}/docs/${slug}`, `content/docs/${lang}/${file}`);
    }
    check(`/${lang}/blog/`);
    for (const file of globSync("*.mdx", { cwd: "content/blog/en" })) {
      check(`/${lang}/blog/${file.slice(0, -4)}/`, `content/blog/en/${file}`, true);
    }
  }

  for (const version of ["release-0.1", "release-0.2"]) {
    expected.add(new URL(`/${version}/`, publicSite).href);
  }
  const sitemap = read("out/sitemap.xml");
  const urls = [...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map(m => m[1]);
  assert.equal(urls.length, expected.size);
  assert.deepEqual(new Set(urls), expected);
});

test("copying a shell transcript keeps commands, variables and continuation lines", () => {
  assert.equal(copyText('$ kubectl get svc\nNAME  PORT\naibrix  80\n$ echo "$HOST"\n'), 'kubectl get svc\necho "$HOST"');
  assert.equal(copyText('  $ kubectl get \\\n    pods\nNAME'), 'kubectl get \\\n    pods');
  assert.equal(copyText('export HOST="$(hostname)"\necho "$HOST"\n'), 'export HOST="$(hostname)"\necho "$HOST"');
});

test("internal links, anchors and assets resolve in the static export", () => {
  const anchors = new Map<string, Set<string>>();
  const links: [string, URL][] = [];
  for (const file of files) {
    if (!file.endsWith("/index.html")) continue;
    const route = file.slice(3, -"index.html".length);
    const source = read(file);
    const html = source.replace(/<script\b[^>]*>[\s\S]*?<\/script>/g, "");
    const lang = route.startsWith("/zh/") ? "zh-CN" : "en";
    assert.ok(html.includes(`<html lang="${lang}"`), route);
    if (/^\/(en|zh)\/docs\//.test(route)) {
      const toc = html.split('id="nd-toc"')[1];
      for (const [, id] of html.matchAll(/<h4 id="([^"]+)"/g)) {
        assert.ok(toc?.includes(`href="#${id}"`), `Missing TOC entry: ${route}#${id}`);
      }
    }
    anchors.set(route, new Set(Array.from(html.matchAll(/\sid="([^"]+)"/g), m => m[1])));
    for (const [, target] of source.matchAll(/<(?:a|img|video|source|link|script)\b[^>]*?\s(?:href|src)="([^"]+)"/g)) {
      const url = new URL(target, "https://site.test" + basePath + route);
      if (url.origin === "https://site.test") links.push([route, url]);
    }
  }
  assert.ok(links.length);
  const broken = new Set();
  for (const [from, url] of links) {
    assert.ok(url.pathname.startsWith(basePath + "/"), `${from} -> ${url.pathname}`);
    const path = decodeURIComponent(url.pathname.slice(basePath.length));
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
