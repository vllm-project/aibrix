import assert from "node:assert/strict";
import { globSync, readFileSync } from "node:fs";
import { test } from "node:test";
import { createDocsSearchClient, resultRows } from "../search.ts";
import { copyText } from "../components/document-text.ts";

const read = path => readFileSync(path, "utf8");
const files = new Set(globSync("**/*", { cwd: "out", withFileTypes: true })
  .filter(entry => entry.isFile()).map(entry => entry.parentPath + "/" + entry.name));

// Exercise the exported Fumadocs databases through the same client as the browser.
function serveIndexes(t) {
  return t.mock.method(globalThis, "fetch", async path => new Response(read("out" + path)));
}

test("both languages publish every guide and blog article", async t => {
  serveIndexes(t);
  const paths = lang => globSync("**/*.mdx", { cwd: "content/docs/" + lang }).sort();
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

test("English search finds the same guides for singular and plural forms", async t => {
  serveIndexes(t);
  const client = createDocsSearchClient("en");
  const guides = async term => new Set(resultRows(await client.search(term), term).map(row => row.id));
  const affinity = await guides("affinity");
  assert.ok(affinity.has("/en/docs/features/gateway-routing/agentic-routing"));
  assert.deepEqual(await guides("affinities"), affinity);
});

test("native search links to sections and retains code and exact YAML excerpts", async t => {
  serveIndexes(t);
  const adapter = read("../samples/adapter/adapter-multi-replica.yaml").split(/\r?\n/).slice(0, 31).join("\n");
  const warmup = read("../samples/modelwarmup/vllm-qwen-warmup.yaml")
    .match(/imagePreload:[\s\S]*?(?=\n  custom:)/)[0].replace(/^  /gm, "");

  for (const lang of ["en", "zh"]) {
    const client = createDocsSearchClient(lang);
    const docs = `/${lang}/docs/`;
    const search = async term => resultRows(await client.search(term), term);
    for (const [query, target] of [
      ["NODE_PORT", "getting_started/faq/#using-nodeport-or-clusterip-to-expose-the-gateway-api"],
      ["aibrix-core-crds-v0.8.0.yaml", "getting_started/quickstart/#install-aibrix-components"],
      [lang === "zh" ? "容量如何学习" : "How Capacity Is Learned", "features/model-serving/heterogeneous-gpu/#how-capacity-is-learned"],
    ]) {
      const results = await search(query);
      assert.equal(results[0].url, docs + target);
      assert.ok(results.every(row => row.url.startsWith(docs)));
      const [path, id] = results[0].url.split("#");
      assert.ok(read("out" + path + "index.html").includes(`id="${id}"`));
    }
    const title = lang === "zh" ? "自动扩缩容" : "Autoscaling";
    assert.equal((await search(title))[0].url, docs + "features/scaling-performance/autoscaling/autoscaling/");
    const commands = await search("--server-side");
    assert.ok(commands.some(row => row.url.startsWith(docs + "getting_started/quickstart/")));
    for (const [query, expected, guide] of [
      ["schedulerName", adapter, "lora-dynamic-loading"],
      ["imagePreload", warmup, "model-warmup"],
    ]) {
      const hits = await client.search(query);
      assert.ok(hits.some(hit => hit.url.startsWith(docs + "features/model-serving/" + guide + "/#")
        && hit.content === expected), guide);
    }
  }
});

test("guides render equations, permalinks and annotated code before hydration", () => {
  for (const lang of ["en", "zh"]) {
    const page = slug => read(`out/${lang}/docs/${slug}/index.html`).split("<script>self.__next_f.push")[0];
    const gpu = page("features/model-serving/heterogeneous-gpu");
    assert.match(gpu, /class="katex-display".*?<math\b/s);
    assert.match(gpu, /<h3 id="scoring"[^>]*>[^<]*<a href="#scoring"/);

    const cache = page("features/scaling-performance/kvcache-offloading");
    const blocks = [...cache.matchAll(/<pre[^>]*><code([^>]*)>([\s\S]*?)<\/code><\/pre>/g)];
    const command = blocks.find(([, , code]) => code.replace(/<[^>]+>/g, "").includes("kubectl get pods -n aibrix-system"));
    assert.ok(command, "Expected the gateway pod listing");
    const lines = [...command[2].matchAll(/<span class="line( highlighted)?">/g)];
    assert.deepEqual(lines.flatMap((line, i) => line[1] ? [i + 1] : []), [5, 13, 14]);
    assert.ok(blocks.some(([, attrs, code]) =>
      attrs.includes("data-line-numbers") && code.includes("AIBrixOffloadingConnectorV1Type3")));

    for (const [slug, language] of [
      ["designs/aibrix-gateway", "go"],
      ["features/model-serving/multi-node-inference", "dockerfile"],
      ["features/scaling-performance/kvcache-offloading", "rst"],
      ["features/scaling-performance/kv-event-sync", "bash"],
    ]) {
      const code = page(slug).split(`class="language-${language}">`)[1]?.split("</code>")[0];
      assert.ok(code, `${slug} must render a ${language} block`);
      for (const theme of ["light", "dark"]) {
        const colors = code.match(new RegExp(`--shiki-${theme}:#[0-9a-f]+`, "gi"));
        assert.ok(new Set(colors).size > 1, `${slug} needs ${theme} syntax highlighting`);
      }
    }
  }
});

test("contributor cards retain their registered number and design across both locales", () => {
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
  const anchors = new Map();
  const links = [];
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
    const page = anchors.get(path.endsWith("/") ? path : path + "/");
    if (page ? url.hash && !page.has(decodeURIComponent(url.hash.slice(1))) : !files.has("out" + path)) {
      broken.add(`${from} -> ${path}${url.hash}`);
    }
  }
  assert.deepEqual([...broken], []);
});
