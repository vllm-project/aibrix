"use client";

import { useEffect, useState } from "react";
import { siGithub } from "simple-icons";

const repo = "vllm-project/aibrix";
let request: Promise<string | null> | undefined;

async function fetchStars() {
  try {
    const response = await fetch(`https://img.shields.io/github/stars/${repo}.json`, {
      credentials: "omit",
      signal: AbortSignal.timeout(5000),
    });
    if (!response.ok) return null;
    const badge = await response.json();
    if (badge?.label !== "stars" || badge.isError || typeof badge.message !== "string") return null;
    const count = badge.message.toUpperCase();
    return /^\d+(?:\.\d+)?[KMGTPEZY]?$/.test(count) ? count : null;
  } catch {
    return null;
  }
}

export function GitHubLink() {
  const [stars, setStars] = useState<string | null>(null);
  useEffect(() => {
    request ??= fetchStars();
    request.then(setStars);
  }, []);

  return (
    <a className="site-github-link" href={`https://github.com/${repo}`}
      target="_blank" rel="noopener noreferrer" aria-label={stars ? `GitHub · ${stars} stars` : "GitHub"}>
      <svg viewBox="0 0 24 24" className="site-github-icon" fill="currentColor" aria-hidden="true">
        <path d={siGithub.path}/>
      </svg>
      <span className="site-github-count">{stars}</span>
    </a>
  );
}
