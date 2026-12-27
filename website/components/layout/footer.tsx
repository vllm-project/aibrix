import { SiteFooterShell } from "@astrafoundry/design/ui";
import Link from "next/link";
import { Wordmark } from "./wordmark";

export function Footer({ lang, intro }: { lang: "en" | "zh"; intro: string }) {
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
      tagline={intro}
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

// The three lanes leave separate ports on the gateway. Mirror only the wiring:
// each worker has a solid base and meets its lane on a straight segment.
const lanes = [
  "M48 -10L104 -38Q112 -42 122 -42H298Q308 -42 316 -46L356 -66Q364 -70 374 -70H522Q532 -70 540 -66L580 -46Q588 -42 598 -42H774Q784 -42 792 -46L840 -70",
  "M80 0H326Q336 0 344 -4L356 -10Q364 -14 374 -14H382Q392 -14 400 -10L412 -4Q420 0 430 0H840",
  "M48 10L132 52Q140 56 150 56H354Q364 56 372 52L384 46Q392 42 402 42H550Q560 42 568 46L580 52Q588 56 598 56H840",
];

function Worker({ x, y, layers }: { x: number; y: number; layers: number }) {
  return (
    <g transform={`translate(${x} ${y})`}>
      <ellipse cy="5" rx="48" ry="24" fill="url(#gateway-glow)" opacity=".6"/>
      <path d="M-34 0 0 -17 34 0 0 17Z" fill="var(--footer-surface)" stroke="currentColor"/>
      <path d="M-30 0 0 -15 30 0 0 15Z" fill="currentColor" opacity=".2"/>
      {Array.from({length: layers}, (_, i) =>
        <use key={i} href="#worker-slice" y={-i * 14}/>)}
    </g>
  );
}

function FooterBlocks() {
  return (
    <svg aria-hidden="true" className="footer-cluster" viewBox="-840 -116 1680 206" fill="none" strokeLinejoin="round">
      <defs>
        <pattern id="floor-grid" width="56" height="28" patternUnits="userSpaceOnUse">
          <path d="M0 0 56 28M56 0 0 28" stroke="currentColor" strokeWidth=".7" opacity=".22"/>
          <circle cx="28" cy="14" r="1.2" fill="currentColor" opacity=".45"/>
        </pattern>
        <linearGradient id="floor-fade" x2="0" y2="1">
          <stop stopColor="white" stopOpacity="0"/>
          <stop offset=".62" stopColor="white"/>
          <stop offset="1" stopColor="white" stopOpacity=".45"/>
        </linearGradient>
        <mask id="floor-mask">
          <path d="M-840 -116H840V90H-840Z" fill="url(#floor-fade)"/>
        </mask>
        <radialGradient id="gateway-glow">
          <stop stopColor="var(--primary)" stopOpacity=".26"/>
          <stop offset="1" stopColor="var(--primary)" stopOpacity="0"/>
        </radialGradient>
        <linearGradient id="brick-cap" x1="0" y1="0" x2="1" y2="1">
          <stop stopColor="#3182fc"/><stop offset="1" stopColor="#9ce9ff"/>
        </linearGradient>
        <linearGradient id="brick-face" x2="1" y2="1">
          <stop stopColor="#2171f2"/><stop offset="1" stopColor="#52adff"/>
        </linearGradient>
        <linearGradient id="brick-side" x2=".9" y2="1">
          <stop stopColor="#297bf8"/><stop offset="1" stopColor="#1146bb"/>
        </linearGradient>
        <linearGradient id="worker-cap" x2=".8" y2="1">
          <stop stopColor="currentColor" stopOpacity=".26"/>
          <stop offset="1" stopColor="currentColor" stopOpacity=".02"/>
        </linearGradient>
        <g id="worker-slice">
          <path d="M-25 -12 0 -24.5 25 -12V0L0 12.5 -25 0Z" fill="var(--footer-surface)"/>
          <path d="M-25 -12 0 .5V12.5L-25 0Z" fill="currentColor" opacity=".2"/>
          <path d="M25 -12 0 .5V12.5L25 0Z" fill="currentColor" opacity=".42"/>
          <path d="M-25 -12 0 -24.5 25 -12 0 .5Z" fill="url(#worker-cap)"/>
          <path d="M-25 -12 0 -24.5 25 -12V0L0 12.5 -25 0ZM-25 -12 0 .5 25 -12M0 .5v12" stroke="currentColor"/>
          <path d="M-20 -4l4 2m3 1.5 1 .5" stroke="var(--primary)" strokeWidth="1.8" strokeLinecap="round"/>
        </g>
        <g id="gateway-brick" stroke="var(--footer-surface)" strokeWidth="1.3">
          <path d="M-25 -26 0 -39 25 -26 0 -13Z" fill="url(#brick-cap)"/>
          <path d="M-25 -26 0 -13V13L-25 0Z" fill="url(#brick-face)"/>
          <path d="M25 -26 0 -13V13L25 0Z" fill="url(#brick-side)"/>
          <path d="M-19 -26 0 -36 19 -26 0 -16Z" stroke="white" strokeOpacity=".42" strokeWidth=".85"/>
          <path d="M-19 -3l5 2.6m3 1.5 1.5 .8" stroke="#c8f6ff" strokeWidth="1.7"/>
        </g>
      </defs>
      <path d="M-840 -116H840V90H-840Z" fill="url(#floor-grid)" mask="url(#floor-mask)"/>
      <ellipse cy="5" rx="152" ry="78" fill="url(#gateway-glow)"/>
      {[-1, 1].map(side =>
        <g key={side} transform={`scale(${side} 1)`}>
          {lanes.map((d, i) =>
            <g key={d} strokeLinecap="round">
              <path d={d} stroke="var(--footer-surface)" strokeWidth="5"/>
              <path d={d} stroke="currentColor" strokeWidth="1.5" opacity=".82"/>
              <path className="footer-signal" d={d} pathLength="100" strokeWidth="2.6"
                style={{ animationDelay: `-${(i + 1) * 1.6 + side * .5}s` }}/>
            </g>)}
          {[[140,56],[168,0],[308,-42],[476,-70],[588,56],[644,0],[784,-42]].map(([x,y]) =>
            <circle key={x} cx={x} cy={y} r="3" stroke="currentColor" strokeWidth="1.5" fill="var(--footer-surface)"/>)}
        </g>)}
      <Worker x={-224} y={-42} layers={2}/>
      <Worker x={-252} y={56} layers={2}/>
      <Worker x={196} y={-42} layers={1}/>
      <Worker x={280} y={56} layers={2}/>
      <g className="footer-middle">
        <Worker x={-476} y={0} layers={3}/>
        <Worker x={504} y={0} layers={3}/>
      </g>
      <g className="footer-outer">
        <Worker x={-672} y={-42} layers={1}/>
        <Worker x={-728} y={56} layers={2}/>
        <Worker x={700} y={-42} layers={2}/>
        <Worker x={756} y={56} layers={1}/>
      </g>
      <path d="M-84 0 0 -42 84 0V7L0 49 -84 7Z" fill="var(--footer-surface)" stroke="currentColor"/>
      <path d="M-84 0V7L0 49 84 7V0L0 42Z" fill="currentColor" opacity=".45"/>
      <path d="M-76 0 0 -38 76 0 0 38Z" fill="currentColor" fillOpacity=".16" stroke="currentColor" strokeOpacity=".55"/>
      <path d="M-68 0 0 34 68 0" stroke="var(--primary)" strokeOpacity=".5" strokeWidth="1.5"/>
      <use href="#gateway-brick" y="-30"/>
      <use href="#gateway-brick" x="-28" y="14"/>
      <use href="#gateway-brick" x="28" y="14"/>
    </svg>
  );
}
