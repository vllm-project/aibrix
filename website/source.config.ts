import { transformerMetaHighlight } from "@shikijs/transformers";
import { remarkStructureDefaultOptions } from "fumadocs-core/mdx-plugins/remark-structure";
import { rehypeCodeDefaultOptions } from "fumadocs-core/mdx-plugins/rehype-code";
import rehypeKatex from "rehype-katex";
import remarkMath from "remark-math";
import { pageSchema } from "fumadocs-core/source/schema";
import { defineCollections, defineConfig, defineDocs, remarkInclude } from "fumadocs-mdx/config";
import { z } from "zod";
import { remarkDocs } from "./remark-docs";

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
            if (node.type === "mdxJsxTextElement" && node.name === "HeadingLink") return false;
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
    remarkPlugins: [[remarkMath, { singleDollarTextMath: false }], remarkInclude, remarkDocs],
    valueToExport: ["titleId"],
    remarkStructureOptions: {
      // Keep MDX component markup out of search snippets.
      filterElement: () => false,
      // Index the children of blockquotes without their Markdown quote prefixes.
      types: [...remarkStructureDefaultOptions.types.filter(t => t !== "blockquote"), "code", "math"],
    },
    rehypePlugins: plugins => [rehypeKatex, ...plugins],
    remarkImageOptions: false,
    remarkNpmOptions: false,
    remarkCodeTabOptions: false,
    rehypeCodeOptions: {
      themes: { light: "github-light", dark: "github-dark" },
      addLanguageClass: true,
      fallbackLanguage: "text",
      icon: false,
      transformers: [
        ...(rehypeCodeDefaultOptions.transformers ?? []),
        transformerMetaHighlight(),
        {
          name: "line-numbers",
          code(node) {
            if (this.options.meta?.["data-line-numbers"]) node.properties["data-line-numbers"] = "";
          },
        },
      ],
    },
  },
});
