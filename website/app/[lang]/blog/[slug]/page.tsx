import { readFileSync } from "node:fs";
import Link from "next/link";
import { ArrowLeft, ArrowUpRight } from "lucide-react";
import { Content } from "../../../../components/content";
import { journal } from "../../../../components/posts";
import { Byline, Cover, Entry } from "../../../../components/journal";

type Props = { params: Promise<{ lang: string; slug: string }> };
export const dynamicParams = false;
export function generateStaticParams() {
  return ["en", "zh"].flatMap((lang) => journal(false).map(({ slug }) => ({ lang, slug })));
}
export async function generateMetadata({ params }: Props) {
  const { lang, slug } = await params;
  return { title: journal(lang === "zh").find((post) => post.slug === slug)?.title };
}
export default async function Article({ params }: Props) {
  const { lang, slug } = await params;
  const zh = lang === "zh";
  const posts = journal(zh);
  const index = posts.findIndex((p) => p.slug === slug);
  const post = posts[index];
  const next = posts[index + 1];
  const article: { html: string; headings: { id: string; label: string }[] } = JSON.parse(
    readFileSync(`.generated/articles/${slug}.json`, "utf8"),
  );
  return (
    <main className="publication reading">
      <Link href={`/${lang}/blog/`} className="back">
        <ArrowLeft size={16} />
        {zh ? "全部文章" : "All posts"}
      </Link>
      <div className="article-grid">
        <article>
          <h1 lang="en">{post.title}</h1>
          <Byline post={post} />
          <Cover post={post} />
          <div lang="en">
            <Content html={article.html} zh={zh} />
          </div>
          <a className="back" href={`https://aibrix.github.io/posts/${slug}/`}>
            AIBrix Blogs <ArrowUpRight size={15} />
          </a>
        </article>
        <aside>
          <strong>{zh ? "文章目录" : "On this page"}</strong>
          {article.headings.map((h) => (
            <a key={h.id} href={"#" + h.id}>
              {h.label}
            </a>
          ))}
        </aside>
      </div>
      {next && (
        <section className="archive">
          <h2>{zh ? "下一篇" : "Next article"}</h2>
          <Entry post={next} />
        </section>
      )}
    </main>
  );
}
