import posts from "../.generated/posts.json";

export function journal(zh: boolean) {
  return posts.map((post) => {
    const key = post.slug.slice(11);
    return {
      ...post,
      url: `/${zh ? "zh" : "en"}/blog/${post.slug}/`,
      cover: `/covers/${key}.svg`,
      byline: post.authors.join(", "),
      published: new Date(post.date).toLocaleDateString(zh ? "zh-CN" : "en-US", {
        year: "numeric",
        month: "short",
        day: "numeric",
        timeZone: "UTC",
      }),
    };
  });
}

export type Post = ReturnType<typeof journal>[number];
