import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import type { Contributor, Evidence } from "../components/contributors/types";

const revision = "84bdcd94fba9b7c0c57f7cc5587c6df892714146";
const repo = "repos/vllm-project/aibrix";
mkdirSync(".generated/profiles", { recursive: true });

function github(file: string, ...args: string[]) {
  const path = ".generated/" + file;
  if (!existsSync(path)) {
    const data = execFileSync("gh", ["api", ...args], { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
    writeFileSync(path, data);
  }
  return readFileSync(path, "utf8").trim();
}

github("stars.json", repo, "--jq", ".stargazers_count");
const rows = github(revision + ".jsonl", "--paginate", `${repo}/commits?per_page=100&sha=${revision}`,
  "--jq", '.[] | select(.author.type=="User") | [.sha,.author.login,.author.id]');
const accounts = new Map<string, { login: string; id: number }>();
for (const row of rows.split("\n")) {
  const [sha, login, id] = JSON.parse(row);
  accounts.set(sha, { login, id });
}

// The first table lists active maintainers. The second lists emeritus maintainers.
function roster(lang: string) {
  const source = readFileSync(`content/docs/${lang}/community/community.mdx`, "utf8");
  const tables = source.split("[#maintainers-areas-of-focus]")[1]?.split(/\r?\n\r?\n/).filter(s => s.startsWith("|"));
  if (tables?.length !== 2) throw new Error(`Expected two maintainer tables in ${lang}/community/community.mdx`);
  return Object.fromEntries(tables.flatMap((table, i) => table.split(/\r?\n/).slice(2).filter(Boolean).map(row => {
    const match = row.match(/^\|\s*\[@([\w-]+)\]\([^)]+\)\s*\|\s*(.+?)\s*\|$/);
    if (!match) throw new Error(`Invalid maintainer row in ${lang}: ${row}`);
    const [, login, focus] = match;
    return [login.toLowerCase(), { role: i ? "Emeritus" as const : "Maintainer" as const, focus }];
  })));
}

const en = roster("en");
const zh = roster("zh");
const log = execFileSync("git", ["log", "--no-merges", "--reverse", "--format=%H%x09%ct%x09%s", revision],
  { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
const people = new Map<number, { login: string; id: number; history: Evidence[] }>();
for (const line of log.trimEnd().split("\n")) {
  const [sha, timestamp, ...subject] = line.split("\t");
  const account = accounts.get(sha);
  if (!account) continue;
  accounts.delete(sha);
  if (!people.has(account.id)) people.set(account.id, { ...account, history: [] });
  const date = new Date(Number(timestamp) * 1000).toISOString().slice(0, 10);
  people.get(account.id)!.history.push({ id: sha, date, title: subject.join("\t") });
}
if (accounts.size) throw new Error("Fetch the full AIBrix history before building the directory");

function highlights(history: Evidence[]) {
  const seen = new Set<string>();
  const selected: Evidence[] = [];
  for (const entry of history) {
    const title = entry.title.trim().toLowerCase();
    if (seen.has(title) || (selected.length && /^merge (branch|pull request|remote-tracking branch)\b/.test(title))) continue;
    selected.push(entry);
    seen.add(title);
    if (selected.length === 4) break;
  }
  return selected;
}

const icons = ["pine", "snowflake", "sparkle"] as const;
const directory = Array.from(people.values(), ({ login, id, history }, i) => {
  const first = history[0];
  history.reverse().sort((a, b) => b.date.localeCompare(a.date));
  const year = history[0].date.slice(0, 4);
  const count = history.filter(entry => entry.date.startsWith(year)).length;
  const key = login.toLowerCase();
  writeFileSync(`.generated/profiles/${login}.json`, JSON.stringify(history));
  return {
    login, id, serial: String(i + 1).padStart(4, "0"), since: first.date, firstCommit: first.id,
    role: en[key]?.role ?? "Contributor", total: history.length, latest: history.slice(0, 2),
    highlights: highlights(history), annual: { year, count, icon: icons[id % icons.length] },
    focus: { en: en[key]?.focus, zh: zh[key]?.focus },
  } satisfies Omit<Contributor, "focus"> & { focus: Record<string, string | undefined> };
});
directory.sort((a, b) => b.total - a.total);
writeFileSync(".generated/people.json", JSON.stringify(directory));
console.log(`${directory.length} contributors at ${revision.slice(0, 8)}`);
