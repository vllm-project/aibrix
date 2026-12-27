import { execFileSync, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import type { Contributor, Evidence } from "../components/contributors/types";

type Account = { id: number; login: string };
type Author = [sha: string, account: Account | null];
const repository = "vllm-project/aibrix";
const registryPath = "data/contributors.json";
const cachePath = ".generated/authors.json";
mkdirSync(".generated/profiles", { recursive: true });

function save(file: string, data: string) {
  writeFileSync(file + ".tmp", data);
  renameSync(file + ".tmp", file);
}

function authors(ref: string, page: number): Author[] {
  return JSON.parse(execFileSync("gh", [
    "api", `repos/${repository}/commits?sha=${ref}&per_page=100&page=${page}`,
    "--jq", '[.[] | [.sha, (if .author.type=="User" then (.author | {login,id}) else null end)]]',
  ], { encoding: "utf8" }));
}

// Resolve main once, then pin pagination and Git history to the same snapshot.
const head = authors("main", 1);
const revision = head[0]?.[0];
if (!/^[0-9a-f]{40}$/.test(revision)) throw new Error("Cannot resolve AIBrix main");
if (execFileSync("git", ["rev-parse", "--is-shallow-repository"], { encoding: "utf8" }).trim() === "true") {
  throw new Error("Fetch the full AIBrix history before building the directory");
}
if (spawnSync("git", ["cat-file", "-e", revision]).status !== 0) {
  execFileSync("git", ["fetch", "--no-tags", "--no-write-fetch-head", `https://github.com/${repository}.git`, revision]);
}

const log = execFileSync("git", ["log", "--no-merges", "--reverse", "--format=%H%x09%ct%x09%s", revision],
  { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
const commits = log.trimEnd().split("\n").map(line => line.split("\t"));

// GitHub can link older commits to accounts later. Refresh all pages daily
// without extending the expiry on incremental builds.
function loadAuthors() {
  const now = Date.now();
  const cached: { updated: number; rows: Author[] } | undefined =
    existsSync(cachePath) ? JSON.parse(readFileSync(cachePath, "utf8")) : undefined;
  const fresh = cached && now - cached.updated < 86_400_000;
  const accounts = new Map<string, Account | null>(fresh ? cached.rows : []);
  const missing = new Set(commits.map(([sha]) => sha).filter(sha => !accounts.has(sha)));
  for (let page = 1; ; page++) {
    const rows = page === 1 ? head : authors(revision, page);
    for (const [sha, account] of rows) {
      accounts.set(sha, account);
      missing.delete(sha);
    }
    if (!missing.size) break;
    if (rows.length < 100) throw new Error(`Missing GitHub data for ${missing.size} commits at ${revision}`);
  }
  save(cachePath, JSON.stringify({ updated: fresh ? cached.updated : now, rows: [...accounts] }));
  return accounts;
}

const accounts = loadAuthors();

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
const people = new Map<number, Account & { history: Evidence[] }>();
for (const [sha, timestamp, ...subject] of commits) {
  const account = accounts.get(sha);
  if (!account) continue;
  if (!people.has(account.id)) people.set(account.id, { ...account, history: [] });
  const person = people.get(account.id)!;
  person.login = account.login;
  const date = new Date(Number(timestamp) * 1000).toISOString().slice(0, 10);
  person.history.push({ id: sha, date, title: subject.join("\t") });
}

// The position in this append-only list is the card number. Reserve it even
// when an account is renamed or temporarily disappears from the history.
const registry: { id: number; firstCommit: string }[] = JSON.parse(readFileSync(registryPath, "utf8"));
const numbers = new Map(registry.map(({ id }, index) => [id, index + 1]));
if (numbers.size !== registry.length) throw new Error("Duplicate contributor ID in " + registryPath);
const originalSize = registry.length;
for (const { id, history } of people.values()) {
  if (!numbers.has(id)) numbers.set(id, registry.push({ id, firstCommit: history[0].id }));
}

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
const directory = Array.from(people.values(), ({ login, id, history }) => {
  const number = numbers.get(id)!;
  const first = history[0];
  history.reverse().sort((a, b) => b.date.localeCompare(a.date));
  const year = history[0].date.slice(0, 4);
  const count = history.filter(entry => entry.date.startsWith(year)).length;
  const key = login.toLowerCase();
  writeFileSync(`.generated/profiles/${login}.json`, JSON.stringify(history));
  return {
    login, id, serial: String(number).padStart(4, "0"), since: first.date, firstCommit: registry[number - 1].firstCommit,
    role: en[key]?.role ?? "Contributor", total: history.length, latest: history.slice(0, 2),
    highlights: highlights(history), annual: { year, count, icon: icons[id % icons.length] },
    focus: { en: en[key]?.focus, zh: zh[key]?.focus },
  } satisfies Omit<Contributor, "focus"> & { focus: Record<string, string | undefined> };
});
directory.sort((a, b) => b.total - a.total);
if (registry.length !== originalSize) {
  save(registryPath, "[\n" + registry.map(entry => "  " + JSON.stringify(entry)).join(",\n") + "\n]\n");
}
save(".generated/people.json", JSON.stringify({ revision, directory }));
console.log(`${directory.length} contributors at ${revision.slice(0, 8)}`);
