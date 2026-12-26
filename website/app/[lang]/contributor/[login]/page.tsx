import { readFileSync } from "node:fs";
import Link from "next/link";
import { notFound } from "next/navigation";
import { Card } from "../../../../components/contributors/card";
import { AnnualBadge } from "../../../../components/contributors/festive/annual-badge";
import { FestiveBackdrop, FestiveOnly, FestiveScript } from "../../../../components/contributors/festive/festive-backdrop";
import { FestiveToggle } from "../../../../components/contributors/festive/festive-toggle";
import { commitCount, type Evidence, evidenceLabel, evidenceUrl } from "../../../../components/contributors/types";
import styles from "../../../../components/contributors/contributors.module.css";
import { contributors, logins } from "../../../../components/contributors/people";

type Props = { params: Promise<{ lang: string; login: string }> };
export const dynamicParams = false;
export function generateStaticParams() {
  return ["en", "zh"].flatMap(lang => logins.map(login => ({ lang, login })));
}

export async function generateMetadata({ params }: Props) {
  const { login } = await params;
  return { title: login };
}

function History({ commits }: {commits: Evidence[]}) {
  return <ol className={styles.history}>
    {commits.map(commit => (
      <li key={commit.id}>
        <a href={evidenceUrl(commit)}>
          <code>{evidenceLabel(commit)}</code>
          <span>{commit.title}</span>
          <time dateTime={commit.date}>{commit.date}</time>
        </a>
      </li>
    ))}
  </ol>;
}

export default async function Profile({ params }: Props) {
  const route = await params;
  const zh = route.lang === "zh";
  const lang = zh ? "zh" : "en";
  const p = contributors(lang).people.find(person => person.login === route.login);
  if (!p) notFound();
  const history: Evidence[] = JSON.parse(readFileSync(`.generated/profiles/${p.login}.json`, "utf8"));
  return (
    <>
      <FestiveScript/>
      <FestiveBackdrop/>
      <main className={styles.profile}>
        <FestiveToggle lang={lang} floating/>
        <Link className={styles.backlink} href={`/${lang}/contributor/`}>
          ← {zh ? "全部贡献者" : "All contributors"}
        </Link>
        <div className={styles.cardBlock}>
          <Card person={p} lang={lang} share interactive3d/>
        </div>
        <div className={styles.profileHead}>
          <div>
            <p className={styles.eyebrow}>
              No. {p.serial}
              {p.role !== "Contributor" && <span className={styles.tag}>{p.role}</span>}
            </p>
            <h1>{p.login}</h1>
          </div>
          <a href={"https://github.com/" + p.login}>GitHub ↗</a>
        </div>
        <p className={styles.summary}>
          {zh ? "首次提交" : "Since"} {p.since} · {commitCount(p.total, lang)}
          <FestiveOnly><AnnualBadge annual={p.annual} lang={lang}/></FestiveOnly>
        </p>
        {p.focus && <p className={styles.intro}>{p.focus}</p>}
        <h2 id="history">{zh ? "贡献记录" : "Contributions"}</h2>
        <History commits={history}/>
      </main>
    </>
  );
}
