export type LanguageKey = "en" | "zh";
export const CONTRIBUTOR_ROLES = ["Maintainer", "Emeritus", "Contributor"] as const;
export type Evidence = { id: string; title: string; date: string };
export type AnnualStats = { year: string; count: number; icon: "snowflake" | "pine" | "sparkle" };
export type Contributor = {
  login: string;
  id: number;
  serial: string;
  focus?: string;
  role: (typeof CONTRIBUTOR_ROLES)[number];
  since: string;
  firstCommit: string;
  total: number;
  latest: Evidence[];
  highlights: Evidence[];
  annual: AnnualStats;
};

export function commitCount(count: number, lang: LanguageKey) {
  return lang === "zh" ? `${count} 次提交` : `${count} ${count === 1 ? "commit" : "commits"}`;
}

export function profilePath(lang: LanguageKey, login: string) {
  return `/${lang}/contributor/${encodeURIComponent(login)}/`;
}

export function avatar(person: Contributor) {
  return `https://avatars.githubusercontent.com/u/${person.id}?s=160`;
}

export function evidenceLabel(commit: Evidence) {
  return commit.id.slice(0, 7);
}

export function evidenceUrl(commit: Evidence) {
  return "https://github.com/vllm-project/aibrix/commit/" + commit.id;
}
