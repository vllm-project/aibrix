import { SiteFooterShell } from "@astrafoundry/design/ui";
import Link from "next/link";
import en from "../.generated/en/excerpts.json";
import cn from "../.generated/zh/excerpts.json";
import { FooterBlocks } from "./footer-blocks";
import { Wordmark } from "./wordmark";

export function SiteFooter({ lang }: { lang: "en" | "zh" }) {
  const zh = lang === "zh";
  const docs = `/${lang}/docs/`;

  return (
    <SiteFooterShell
      className="footer"
      brand={
        <Link id="footer" className="w-fit" aria-label="AIBrix" href={zh ? "/zh/" : "/"}>
          <Wordmark className="brand" aria-hidden="true"/>
        </Link>
      }
      tagline={zh ? cn.intro : en.intro}
      columns={[
        {
          title: zh ? "产品" : "Product",
          links: [
            { label: zh ? "文档" : "Docs", href: docs },
            { label: zh ? "架构" : "Architecture", href: docs + "designs/architecture/" },
            { label: zh ? "基准测试" : "Benchmarks", href: docs + "features/benchmark/brixbench/" },
          ],
        },
        {
          title: zh ? "资源" : "Resources",
          links: [
            { label: zh ? "博客" : "Blog", href: `/${lang}/blog/` },
            { label: "Paper", href: "https://arxiv.org/abs/2504.03648" },
            { label: "GitHub", href: "https://github.com/vllm-project/aibrix" },
          ],
        },
        {
          title: zh ? "社区" : "Community",
          links: [
            { label: zh ? "贡献者" : "Contributors", href: `/${lang}/contributor/` },
            { label: zh ? "贡献指南" : "Contributing", href: docs + "community/contribution/" },
            { label: "Slack", href: "https://vllm-dev.slack.com/archives/C08EQ883CSV" },
          ],
        },
      ]}
      legal={<>© 2026, <Link className="text-foreground hover:underline" href={docs + "community/community/"}>AIBrix Team</Link></>}
      linkAs={Link}
      illustration={<FooterBlocks/>}
    />
  );
}
