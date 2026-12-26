"use client";

import { useEffect, useRef, useState, type ReactNode } from "react";
import { useTheme } from "next-themes";
import { useI18n } from "fumadocs-ui/contexts/i18n";

export function CodeBlock({ children, language }: { children: ReactNode; language: string }) {
  const { locale } = useI18n();
  const zh = locale === "zh";
  const pre = useRef<HTMLPreElement>(null);
  const [message, setMessage] = useState("");
  useEffect(() => {
    if (!message) return;
    const timer = setTimeout(() => setMessage(""), 1800);
    return () => clearTimeout(timer);
  }, [message]);

  async function copy() {
    try {
      await navigator.clipboard.writeText(pre.current!.textContent!);
      setMessage(zh ? "已复制" : "Copied");
    } catch {
      setMessage(zh ? "请手动复制" : "Select and copy");
    }
  }

  return (
    <div className="highlight" data-language={language}>
      <button type="button" className="copy-code" onClick={copy}>{message || (zh ? "复制" : "Copy")}</button>
      <pre ref={pre} tabIndex={0}>{children}</pre>
    </div>
  );
}

export function Diagram({ children }: { children: ReactNode }) {
  const source = useRef<HTMLPreElement>(null);
  const { resolvedTheme } = useTheme();
  const [svg, setSvg] = useState("");

  useEffect(() => {
    if (!resolvedTheme) return;
    let disposed = false;
    async function render() {
      const { default: mermaid } = await import("mermaid");
      if (disposed) return;
      mermaid.initialize({ startOnLoad: false, theme: resolvedTheme === "dark" ? "dark" : "default", suppressErrorRendering: true });
      const result = await mermaid.render("diagram-" + crypto.randomUUID(), source.current!.textContent!);
      if (!disposed) setSvg(result.svg);
    }
    render().catch(console.error);
    return () => { disposed = true; };
  }, [children, resolvedTheme]);

  return (
    <>
      <pre ref={source} hidden={!!svg}>{children}</pre>
      {svg && <div className="mermaid" dangerouslySetInnerHTML={{ __html: svg }}/>}
    </>
  );
}
