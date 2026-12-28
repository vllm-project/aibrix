import { asMarkdown } from "fumadocs-core/server";
import { notFound } from "next/navigation";
import { DocsLayout } from "fumadocs-ui/layouts/docs";
import { DocsPage, DocsTitle, DocsBody } from "fumadocs-ui/page";
import { BackToTop, HeadingLink } from "../../../../components/docs/elements";
import { components } from "../../../../components/docs/mdx";
import { CopyPageButton } from "../../../../components/docs/copy-page";
import { localizedAlternates } from "../../../../lib/metadata";
import { manuals } from "../../../../lib/source";
import { withBasePath } from "../../../../lib/urls";

type Params = { lang: keyof typeof manuals; slug?: string[] };
type Props = { params: Promise<Params> };

export const dynamicParams = false;

export function generateStaticParams() {
  return Object.entries(manuals).flatMap(([lang, manual]) =>
    manual.getPages().map(page => ({ lang, slug: page.slugs })),
  );
}

function getPage({ lang, slug = [] }: Params) {
  const page = manuals[lang].getPage(slug);
  if (!page) notFound();
  return page;
}

export async function generateMetadata({ params }: Props) {
  const { url, data } = getPage(await params);
  return { title: data.title, description: data.description, alternates: localizedAlternates(url + "/") };
}

export default async function Page({ params }: Props) {
  const route = await params;
  const { lang } = route;
  const page = getPage(route).data;
  const Body = page.body;
  const titleId = typeof page._exports.titleId === "string" ? page._exports.titleId : "page-title";
  const markdown = await page.getText("processed", {
    components: {
      Cards({ children }) {
        asMarkdown();
        return children;
      },
      Card({ title, href }) {
        asMarkdown();
        return `- [${title}](${withBasePath(href)})`;
      },
    },
  });
  const copyPage = (
    <div className="site-toc-actions">
      <CopyPageButton lang={lang} markdown={`# ${page.title}\n\n${markdown}`}/>
    </div>
  );
  return (
    <DocsLayout tree={manuals[lang].pageTree} i18n={false} searchToggle={{enabled:false}} themeSwitch={{enabled:false}}
      containerProps={{className:"site-docs"}} sidebar={{defaultOpenLevel:0}}
      nav={{title: <span className="site-docs-section">{lang === "zh" ? "文档" : "Documentation"}</span>, url: "/" + lang + "/docs/"}}>
      <DocsPage toc={page.toc} tableOfContent={{header:copyPage}} breadcrumb={{enabled:false}}
        tableOfContentPopover={{footer:copyPage}}
        editOnGithub={{owner:"vllm-project", repo:"aibrix", sha:"main", path:"website/" + page.info.fullPath}}>
        <DocsTitle id={titleId}>{page.title}<HeadingLink id={titleId}/></DocsTitle>
        <DocsBody>
          <div className="manual"><Body components={components}/></div>
        </DocsBody>
        <BackToTop/>
      </DocsPage>
    </DocsLayout>
  );
}
