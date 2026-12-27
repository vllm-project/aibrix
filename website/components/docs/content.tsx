"use client";

import { useEffect, useRef, useState, type ReactNode } from "react";
import { ArrowUp, Check, Link2 } from "lucide-react";
import { copyText } from "../../lib/document-text";
import { useTheme } from "next-themes";
import { useI18n } from "fumadocs-ui/contexts/i18n";

export function BackToTop() {
  const { locale } = useI18n();
  const [visible, setVisible] = useState(false);

  useEffect(() => {
    let last = window.scrollY;
    function onScroll() {
      const y = window.scrollY;
      setVisible(y > window.innerHeight / 2 && y < last);
      last = y;
    }
    window.addEventListener("scroll", onScroll, { passive: true });
    return () => window.removeEventListener("scroll", onScroll);
  }, []);

  if (!visible) return null;
  return (
    <button type="button" className="back-to-top" onClick={() => {
      const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      window.scrollTo({ top: 0, behavior: reduce ? "instant" : "smooth" });
    }}>
      <ArrowUp aria-hidden size={15}/>
      {locale === "zh" ? "回到顶部" : "Back to top"}
    </button>
  );
}

export function HeadingLink({ id }: { id: string }) {
  const zh = useI18n().locale === "zh";
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 1800);
    return () => clearTimeout(timer);
  }, [copied]);

  const label = copied ? (zh ? "已复制" : "Copied") : (zh ? "复制章节链接" : "Copy section link");
  const Icon = copied ? Check : Link2;
  return (
    <a href={`#${id}`} className="heading-link" title={label} aria-label={label}
      onClick={async event => {
        if (event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        const href = event.currentTarget.href;
        if (!navigator.clipboard) return;
        event.preventDefault();
        try {
          await navigator.clipboard.writeText(href);
          setCopied(true);
        } catch {
          location.hash = id;
        }
      }}>
      <Icon aria-hidden size={16}/>
    </a>
  );
}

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
      await navigator.clipboard.writeText(copyText(pre.current!.textContent!));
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
