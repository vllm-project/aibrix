import localFont from "next/font/local";
import Link from "next/link";
import { ArrowRight, ArrowUpRight } from "lucide-react";
import { siGithub } from "simple-icons";
import { guide } from "../lib/source";
import { Cluster } from "./cluster";
import { FeatureIcon } from "./feature-icon";

const project = "https://github.com/vllm-project/aibrix";
const headline = localFont({
  src: "../app/fonts/ibm-plex/ibm-plex-serif.woff2",
  weight: "100 700",
  adjustFontFallback: "Times New Roman",
  display: "swap",
});

function Mark({ path }: { path: string }) {
  return <svg aria-hidden="true" width="1em" height="1em" fill="currentColor" viewBox="0 0 24 24"><path d={path}/></svg>;
}

export function Home({ zh }: { zh: boolean }) {
  const docs = zh ? "/zh/docs/" : "/en/docs/";
  const lang = zh ? "zh" : "en";
  const { hero, description, features: heading } = guide(lang).data;
  if (!hero || !heading) throw new Error(`Missing homepage metadata in ${lang}/index.mdx`);
  const split = hero.indexOf("LLM");
  const features = [
    ["gateway", "features/gateway-routing/gateway-plugins"],
    ["autoscaling", "features/scaling-performance/autoscaling/autoscaling"],
    ["cache", "features/scaling-performance/kvcache-offloading"],
    ["pd-disaggregation", "features/gateway-routing/pd-disaggregation"],
    ["lora", "features/model-serving/lora-dynamic-loading"],
    ["omni", "features/gateway-routing/omni"],
  ] as const;
  return (
    <>
      <main className="home">
        <section className="hero">
          <div className="wrap hero-inner">
            <div className="intro">
              <h1 className={zh ? "font-display" : headline.className}>
                {hero.slice(0, split)}<br/><span>{hero.slice(split)}</span>
              </h1>
              <p>{description}</p>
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
              {guide(lang, "features/model-serving/multi-engine").data.title} <ArrowUpRight size={14}/>
            </Link>
            <span className="engine-vllm">
              <img className="on-light" src="/images/vllm-light.png" alt="vLLM"/>
              <img className="on-dark" src="/images/vllm-dark.png" alt="vLLM"/>
            </span>
            <img className="engine-sglang" src="/images/sglang.svg" alt="SGLang"/>
            <span className="engine-nvidia">
              <img className="on-light" src="/images/nvidia-light.svg" alt="NVIDIA"/>
              <img className="on-dark" src="/images/nvidia-dark.svg" alt="NVIDIA"/>
            </span>
            <img className="engine-xllm" src="/images/xllm.png" alt="xLLM"/>
          </div>
        </div>
        <section className="wrap features">
          <h2>{heading}</h2>
          <div className="feature-grid">
            {features.map(([name, path]) => {
              const { url, data } = guide(lang, path);
              return (
                <Link className="feature" key={name} href={url + "/"}>
                  <div><FeatureIcon name={name}/><ArrowUpRight size={17}/></div>
                  <h3>{data.title}</h3>
                  <p>{data.description}</p>
                </Link>
              );
            })}
          </div>
        </section>
      </main>
    </>
  );
}
