import Link from "next/link";
import { ArrowRight } from "lucide-react";
import type { Post } from "../../lib/posts";
import { withBasePath } from "../../lib/urls";

export function Cover({ post }: { post: Post }) {
  return (
    <div className="cover" aria-hidden="true">
      <img src={withBasePath(post.cover)} width="1200" height="675" alt="" />
    </div>
  );
}

export function Byline({ post }: { post: Post }) {
  return (
    <div className="byline">
      {post.byline && (
        <span>
          <img src={withBasePath("/images/author-mark.svg")} alt="" width="20" />
          {post.byline}
        </span>
      )}
      <time dateTime={post.date}>{post.published}</time>
    </div>
  );
}

export function Entry({ post, featured = false }: { post: Post; featured?: boolean }) {
  const Heading = featured ? "h2" : "h3";
  return (
    <Link className={featured ? "entry lead-post" : "entry earlier-post"} href={post.url}>
      <Cover post={post} />
      <div className="entry-text">
        <Byline post={post} />
        <Heading lang="en">{post.title}</Heading>
        {featured && (
          <span className="read-link">
            {post.url.startsWith("/zh/") ? "阅读原文" : "Read article"} <ArrowRight size={16} />
          </span>
        )}
      </div>
    </Link>
  );
}
