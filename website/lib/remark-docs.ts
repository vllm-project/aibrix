import { replaceSource } from "fumadocs-core/mdx-plugins/stringifier";
import type { Root } from "mdast";
import { visit } from "unist-util-visit";
import type { VFile } from "vfile";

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

    visit(tree, "code", node => {
      if (node.meta && /^(lines|start-at)=/.test(node.meta)) {
        node.value = excerpt(node.value, node.meta);
        node.meta = null;
        replaceSource(file, node, "```" + node.lang + "\n" + node.value + "\n```");
      }
      replaceSource(file, node, node.value, "search");
    });
  };
}
