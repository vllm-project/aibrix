import { pageSchema } from "fumadocs-core/source/schema";
import { defineCollections, defineConfig, defineDocs, remarkInclude } from "fumadocs-mdx/config";
import { z } from "zod";

function manual(lang: string) {
  return defineDocs({
    dir: `content/docs/${lang}`,
    docs: {
      schema: pageSchema.extend({ hero: z.string().optional(), features: z.string().optional() }),
      postprocess: {
        includeProcessedMarkdown: {
          headingIds: false,
          output: "function",
          filterElement(node) {
            if (node.type === "mdxJsxFlowElement" && node.name === "span") return false;
            return true;
          },
        },
      },
    },
  });
}

export const en = manual("en");
export const zh = manual("zh");
export const blog = defineCollections({
  type: "doc",
  dir: "content/blog",
  schema: pageSchema.extend({ date: z.string(), authors: z.array(z.string()) }),
});

export default defineConfig({
  mdxOptions: {
    remarkPlugins: [remarkInclude],
    remarkImageOptions: false,
    remarkNpmOptions: false,
    remarkCodeTabOptions: false,
    rehypeCodeOptions: { themes: { light: "github-light", dark: "github-dark" }, addLanguageClass: true, fallbackLanguage: "text", icon: false },
  },
});
