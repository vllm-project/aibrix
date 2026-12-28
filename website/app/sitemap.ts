import type { MetadataRoute } from "next";
import { publicUrl } from "../lib/metadata";
import { journal } from "../lib/posts";
import { manuals } from "../lib/source";

export const dynamic = "force-static";

export default function sitemap(): MetadataRoute.Sitemap {
  const paths = [
    "/", "/zh/", "/en/blog/", "/zh/blog/",
    ...Object.values(manuals).flatMap(manual => manual.getPages().map(page => page.url + "/")),
    ...journal(false).map(post => post.url),
  ];
  const urls = new Set(paths.map(publicUrl));

  // A custom sitemap replaces the version index provided by Read the Docs.
  for (const version of ["release-0.1", "release-0.2"]) {
    urls.add(new URL(`/${version}/`, publicUrl("/")).href);
  }
  return Array.from(urls, url => ({ url }));
}
