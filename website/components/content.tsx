"use client";

import { useEffect, useRef } from "react";
import { useTheme } from "next-themes";

export function Content({ html, zh }: { html: string; zh: boolean }) {
  const container = useRef<HTMLDivElement>(null);
  const { resolvedTheme } = useTheme();

  useEffect(() => {
    const root = container.current!;
    const controls: HTMLButtonElement[] = [];
    for (const pre of root.querySelectorAll(".highlight pre")) {
      const button = document.createElement("button");
      button.className = "copy-code";
      const label = zh ? "复制" : "Copy";
      button.textContent = label;
      button.onclick = async () => {
        try {
          await navigator.clipboard.writeText(pre.textContent ?? "");
          button.textContent = zh ? "已复制" : "Copied";
        } catch {
          button.textContent = zh ? "请手动复制" : "Select and copy";
        }
        setTimeout(() => { button.textContent = label; }, 1800);
      };
      pre.before(button);
      controls.push(button);
    }
    return () => controls.forEach(button => button.remove());
  }, [html, zh]);

  useEffect(() => {
    const diagrams = container.current!.querySelectorAll<HTMLPreElement>("pre.mermaid");
    if (!diagrams.length || !resolvedTheme) return;
    let disposed = false;
    async function render() {
      const {default: mermaid} = await import("mermaid");
      if (disposed) return;
      mermaid.initialize({ startOnLoad: false, theme: resolvedTheme === "dark" ? "dark" : "default", suppressErrorRendering: true });
      for (const node of diagrams) {
        node.dataset.diagram ??= node.textContent ?? "";
        const {svg} = await mermaid.render("diagram-" + crypto.randomUUID(), node.dataset.diagram);
        if (disposed) return;
        node.innerHTML = svg;
      }
    }
    render().catch(console.error);
    return () => { disposed = true; };
  }, [html, resolvedTheme]);

  return <div ref={container} className="manual" dangerouslySetInnerHTML={{ __html: html }}/>;
}
