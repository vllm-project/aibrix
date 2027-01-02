import { replaceSource } from "fumadocs-core/mdx-plugins/stringifier";
import type { Root } from "mdast";
import { visit } from "unist-util-visit";
import type { VFile } from "vfile";
import { withBasePath } from "./urls";

function excerpt(value: string, meta: string) {
  const lines = value.split(/\r?\n/);
  const range = /^lines=(\d+)-(\d+)$/.exec(meta);
  if (range) {
    const start = Number(range[1]);
    const end = Number(range[2]);
    if (start >= 1 && end >= start && end <= lines.length) return lines.slice(start - 1, end).join("\n");
  }
  const section = /^start-at=(\S+) end-before=(\S+) dedent=(\d+)$/.exec(meta);
  if (section) {
    const [, first, last, indent] = section;
    const start = lines.findIndex(line => line.trim() === first);
    const end = lines.findIndex((line, i) => i > start && line.trim() === last);
    const prefix = " ".repeat(Number(indent));
    const selected = lines.slice(start, end);
    if (start >= 0 && end > start && selected.every(line => !line.trim() || line.startsWith(prefix))) {
      return selected.map(line => line.slice(prefix.length)).join("\n");
    }
  }
  throw new Error(`Invalid or missing code excerpt: ${meta}`);
}

// Run after remarkInclude so the page, search and copied Markdown use the same lines.
export function remarkDocs() {
  return (tree: Root, file: VFile) => {
    // Move the leading anchor onto the page title rendered by DocsTitle.
    const first = tree.children[0];
    if (first?.type === "mdxJsxFlowElement" && first.name === "span") {
      const id = first.attributes.find(attr => attr.type === "mdxJsxAttribute" && attr.name === "id");
      if (id?.type === "mdxJsxAttribute" && typeof id.value === "string" && !first.children.length) {
        file.data.titleId = id.value;
        replaceSource(file, first, "");
        tree.children.shift();
      }
    }

    visit(tree, node => {
      if (node.type === "link" || node.type === "image" || node.type === "definition") {
        const original = node.url;
        node.url = withBasePath(original);
        if (node.url !== original) {
          // A linked image can use the same URL twice. Edit this node's own destination.
          replaceSource(file, node, s => {
            const markdown = s.stringify(node);
            const start = markdown.lastIndexOf(original);
            if (start < 0) throw new Error(`Cannot locate ${original} in ${file.path}`);
            return markdown.slice(0, start) + node.url + markdown.slice(start + original.length);
          });
        }
      }
      if (node.type === "mdxJsxFlowElement" || node.type === "mdxJsxTextElement") {
        for (const attr of node.attributes) {
          if (attr.type === "mdxJsxAttribute" && typeof attr.value === "string" &&
              (attr.name === "src" || attr.name === "poster" || (node.name === "a" && attr.name === "href"))) {
            attr.value = withBasePath(attr.value);
          }
        }
      }
      if (node.type !== "code") return;
      if (node.meta && /^(lines|start-at)=/.test(node.meta)) {
        node.value = excerpt(node.value, node.meta);
        node.meta = null;
        replaceSource(file, node, "```" + node.lang + "\n" + node.value + "\n```");
      }
      replaceSource(file, node, node.value, "search");
    });
  };
}
