import { journal } from "../../../components/posts";
import { Entry } from "../../../components/journal";

type Props = { params: Promise<{ lang: string }> };
export const dynamicParams = false;
export function generateStaticParams() {
  return [{ lang: "en" }, { lang: "zh" }];
}
export async function generateMetadata({ params }: Props) {
  return { title: (await params).lang === "zh" ? "博客" : "Blog" };
}
export default async function Blog({ params }: Props) {
  const zh = (await params).lang === "zh";
  const [latest, ...posts] = journal(zh);
  return (
    <main className="publication">
      <header className="page-heading">
        <h1>{zh ? "博客" : "Blog"}</h1>
      </header>
      <Entry post={latest} featured />
      <section className="archive">
        <h2>
          {zh ? "往期文章" : "Earlier posts"} <span>· {posts.length}</span>
        </h2>
        {posts.map((post) => (
          <Entry key={post.slug} post={post} />
        ))}
      </section>
    </main>
  );
}
