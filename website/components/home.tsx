import localFont from "next/font/local";
import Link from "next/link";
import { ArrowRight, ArrowUpRight } from "lucide-react";
import { siGithub } from "simple-icons";
import en from "../.generated/en/excerpts.json";
import cn from "../.generated/zh/excerpts.json";
import { Cluster } from "./cluster";
import { FeatureIcon } from "./feature-icon";

const project = "https://github.com/vllm-project/aibrix";
const headline = localFont({
  src: "../app/fonts/ibm-plex-serif/ibm-plex-serif.woff2",
  weight: "100 700",
  adjustFontFallback: "Times New Roman",
  display: "swap",
});

function Mark({ path }: { path: string }) {
  return <svg aria-hidden="true" width="1em" height="1em" fill="currentColor" viewBox="0 0 24 24"><path d={path}/></svg>;
}

export function Home({ zh }: { zh: boolean }) {
  const docs = zh ? "/zh/docs/" : "/en/docs/";
  const copy = zh ? cn : en;
  const split = copy.title.indexOf("LLM");
  const features = ["gateway", "autoscaling", "cache", "pd-disaggregation", "lora", "omni"] as const;
  return (
    <>
      <main className="home">
        <section className="hero">
          <div className="wrap hero-inner">
            <div className="intro">
              <h1 className={zh ? "font-display" : headline.className}>
                {copy.title.slice(0, split)}<br/><span>{copy.title.slice(split)}</span>
              </h1>
              <p>{copy.intro}</p>
              <div className="actions">
                <Link className="cta primary" href={docs + "getting_started/quickstart/"}>
                  {zh ? "快速开始" : "Get started"} <ArrowRight size={18}/>
                </Link>
                <a className="cta" href={project}>
                  <Mark path={siGithub.path}/> {zh ? "查看 GitHub" : "View on GitHub"}
                </a>
              </div>
            </div>
            <Cluster/>
          </div>
        </section>

        <div className="engine-band">
          <div className="wrap engines">
            <Link className="engine-label" href={docs + "features/model-serving/multi-engine/"}>
              {copy.engines} <ArrowUpRight size={14}/>
            </Link>
            <span className="engine-vllm">
              <img className="on-light" src="/engines/vllm-light.png" alt="vLLM"/>
              <img className="on-dark" src="/engines/vllm-dark.png" alt="vLLM"/>
            </span>
            <img className="engine-sglang" src="/engines/sglang.svg" alt="SGLang"/>
            <span className="engine-nvidia">
              <img className="on-light" src="/engines/nvidia-blk.svg" alt="NVIDIA"/>
              <img className="on-dark" src="/engines/nvidia-wht.svg" alt="NVIDIA"/>
            </span>
            <img className="engine-xllm" src="/engines/xllm.png" alt="xLLM"/>
          </div>
        </div>
        <section className="wrap features">
          <h2>{copy.heading}</h2>
          <div className="feature-grid">
            {features.map(name => {
              const { href, title, body } = copy.features[name];
              return (
                <Link className="feature" key={href} href={href}>
                  <div><FeatureIcon name={name}/><ArrowUpRight size={17}/></div>
                  <h3>{title}</h3>
                  <p>{body}</p>
                </Link>
              );
            })}
          </div>
        </section>
      </main>
    </>
  );
}
