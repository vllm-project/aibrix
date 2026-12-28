import Link from "next/link";
import { notFound } from "next/navigation";
import { publicUrl } from "../../../../lib/metadata";
import { withBasePath } from "../../../../lib/urls";
import { ArrowLeft } from "lucide-react";
import { components } from "../../../../components/docs/mdx";
import { journal } from "../../../../lib/posts";
import { Byline, Cover, Entry } from "../../../../components/blog/post";

type Props = { params: Promise<{ lang: string; slug: string }> };
export const dynamicParams = false;
export function generateStaticParams() {
  return ["en", "zh"].flatMap((lang) => journal(false).map(({ slug }) => ({ lang, slug })));
}
export async function generateMetadata({ params }: Props) {
  const { slug } = await params;
  // Both interfaces display the same English article.
  const post = journal(false).find(post => post.slug === slug);
  if (!post) notFound();
  return { title: post.title, description: post.description, alternates: { canonical: publicUrl(post.url) } };
}
export default async function Article({ params }: Props) {
  const { lang, slug } = await params;
  const zh = lang === "zh";
  const posts = journal(zh);
  const index = posts.findIndex((p) => p.slug === slug);
  const post = posts[index];
  const next = posts[index + 1];
  const Body = post.body;
  const englishDocs = withBasePath("/en/docs/");
  const articleComponents = {
    ...components,
    a: ({ href, ...props }: React.ComponentProps<"a">) => (
      <a {...props} href={href?.startsWith(englishDocs) ? href.replace(englishDocs, withBasePath(`/${lang}/docs/`)) : href} />
    ),
  };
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
            <div className="manual"><Body components={articleComponents}/></div>
          </div>
        </article>
        <aside>
          <strong>{zh ? "文章目录" : "On this page"}</strong>
          {post.toc.filter(h => h.depth === 2).map((h) => (
            <a key={h.url} href={h.url}>
              {h.title}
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
