import { readFileSync } from "node:fs";
import { join } from "node:path";
import { cache } from "react";
import { DocsLayout } from "fumadocs-ui/layouts/docs";
import { Card, Cards } from "fumadocs-ui/components/card";
import { DocsPage, DocsTitle, DocsBody } from "fumadocs-ui/page";
import type { Root } from "fumadocs-core/page-tree";
import type { TOCItemType } from "fumadocs-core/toc";
import { Content } from "../../../../components/content";
import { CopyPageButton } from "../../../../components/copy-page";

interface Params { lang: string; slug?: string[] }
type Block =
  | { html: string }
  | { cards: { href: string; title: string }[] }
  | { id: string; children: Block[] };
interface DocumentPage { title: string; blocks: Block[]; toc: TOCItemType[]; source: string }
type Props = { params: Promise<Params> };

const read = cache(function read(lang: string, file: string) {
  return JSON.parse(readFileSync(join(process.cwd(), ".generated", lang, file), "utf8"));
});

export const dynamicParams = false;

export function generateStaticParams() {
  return ["en", "zh"].flatMap(lang => {
    const urls: string[] = read(lang, "urls.json");
    return urls.map(url => ({ lang, slug: url.split("/").filter(Boolean).slice(2) }));
  });
}

function getPage({lang, slug = []}: Params): DocumentPage {
  return read(lang, join("pages", ...slug, "page.json"));
}

function DocumentBlocks({ blocks, zh }: { blocks: Block[]; zh: boolean }) {
  return blocks.map((block, index) => {
    if ("cards" in block) {
      return <Cards key={index} className="guide-cards">
        {block.cards.map(card => <Card key={card.href} {...card}/>)}
      </Cards>;
    }
    if ("children" in block) {
      return <section id={block.id} key={block.id}>
        <DocumentBlocks blocks={block.children} zh={zh}/>
      </section>;
    }
    return block.html.trim() && <Content key={index} html={block.html} zh={zh}/>;
  });
}

export async function generateMetadata({params}: Props) {
  return { title: getPage(await params).title };
}

export default async function Page({params}: Props) {
  const route = await params;
  const { lang } = route;
  const page = getPage(route);
  const tree: Root = read(lang, "tree.json");
  const copyPage = (
    <div className="site-toc-actions">
      <CopyPageButton lang={lang === "zh" ? "zh" : "en"}
        markdownUrl={["/manual",lang,...(route.slug ?? []),"index.md"].join("/")}/>
    </div>
  );
  return (
    <DocsLayout tree={tree} i18n={false} searchToggle={{enabled:false}} themeSwitch={{enabled:false}}
      containerProps={{className:"site-docs"}} sidebar={{defaultOpenLevel:0}}
      nav={{title: <span className="site-docs-section">{lang === "zh" ? "文档" : "Documentation"}</span>, url: "/" + lang + "/docs/"}}>
      <DocsPage toc={page.toc} tableOfContent={{header:copyPage}} breadcrumb={{enabled:false}}
        tableOfContentPopover={{footer:copyPage}}
        editOnGithub={{owner:"vllm-project", repo:"aibrix", sha:"main", path:"docs/source/" + page.source}}>
        <DocsTitle>{page.title}</DocsTitle>
        <DocsBody><DocumentBlocks blocks={page.blocks} zh={lang === "zh"}/></DocsBody>
      </DocsPage>
    </DocsLayout>
  );
}
