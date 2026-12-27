import Link from "next/link";
import { Directory } from "../../../components/contributors/directory";
import { FestiveBackdrop, FestiveScript } from "../../../components/contributors/festive/festive-backdrop";
import { FestiveToggle } from "../../../components/contributors/festive/festive-toggle";
import { contributors, revision } from "../../../components/contributors/people";
import styles from "../../../components/contributors/contributors.module.css";

type Props = { params: Promise<{ lang: string }> };
export const dynamicParams = false;
export function generateStaticParams() {
  return [{ lang: "en" }, { lang: "zh" }];
}
export async function generateMetadata({ params }: Props) {
  return { title: (await params).lang === "zh" ? "贡献者" : "Contributors" };
}
export default async function People({ params }: Props) {
  const zh = (await params).lang === "zh";
  const lang = zh ? "zh" : "en";
  const { people, thanks } = contributors(lang);
  const maintainers = people.filter(person => person.role === "Maintainer").length;
  return (
    <>
      <FestiveScript/>
      <FestiveBackdrop/>
      <main className={styles.main}>
        <FestiveToggle lang={lang} floating/>
        <p className={`${styles.eyebrow} ${styles.besideSwitch}`}>
          <span>AIBrix / 2026</span>
          <span>{people.length} {zh ? "位贡献者" : "contributors"}</span>
          <span>{maintainers} {zh ? "位维护者" : "maintainers"}</span>
        </p>
        <h1>{zh ? "贡献者" : "Contributors"}</h1>
        <p className={styles.lead}>{thanks}</p>
        <Directory lang={lang} people={people}/>
        <p className={styles.source}>
          <a href={`https://github.com/vllm-project/aibrix/commit/${revision}`}>{revision.slice(0, 8)}</a>
          {" · "}<Link href={`/${lang}/docs/community/contribution/`}>{zh ? "参与贡献" : "Contribute"}</Link>
        </p>
      </main>
    </>
  );
}
