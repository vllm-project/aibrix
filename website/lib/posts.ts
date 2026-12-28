import { blog } from "../.source/server";

const posts = [...blog].sort((a, b) => Date.parse(b.date) - Date.parse(a.date));

function localize(zh: boolean) {
  return posts.map(({ authors, date, title, description, body, toc, info }) => {
    const slug = info.path.replace(/\.mdx$/, "");
    return {
      title, description, date, slug, body, toc,
      url: `/${zh ? "zh" : "en"}/blog/${slug}/`,
      cover: `/images/blog/${slug.replace(/^\d{4}-\d{2}-\d{2}-/, "")}/cover.svg`,
      byline: authors.join(", "),
      published: new Date(date).toLocaleDateString(zh ? "zh-CN" : "en-US", {
        year: "numeric",
        month: "short",
        day: "numeric",
        timeZone: "UTC",
      }),
    };
  });
}

const en = localize(false);
const zh = localize(true);
export const journal = (chinese: boolean) => chinese ? zh : en;
export type Post = (typeof en)[number];
