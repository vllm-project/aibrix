import { guide } from "../source";
import type { Metadata } from "next";
import { siGithub } from "simple-icons";
import { fontVariables } from "./fonts";
import stars from "../.generated/stars.json";
import { Site } from "../components/site";
import "./global.css";

export const metadata: Metadata = {
  title: { default: "AIBrix", template: "%s · AIBrix" },
};

export default function Layout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en" suppressHydrationWarning className={fontVariables}>
      <body>
        <Site intros={{en:guide("en").data.description!, zh:guide("zh").data.description!}} github={
          <a className="site-github-link" href="https://github.com/vllm-project/aibrix"
            target="_blank" rel="noopener noreferrer" aria-label={`GitHub · ${stars} stars`}>
            <svg viewBox="0 0 24 24" className="site-github-icon" fill="currentColor" aria-hidden="true">
              <path d={siGithub.path}/>
            </svg>
            <span className="site-github-count">{new Intl.NumberFormat("en-US", {notation:"compact"}).format(stars)}</span>
          </a>
        }>{children}</Site>
      </body>
    </html>
  );
}
