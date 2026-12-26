import en from "../../.generated/en/excerpts.json";
import zh from "../../.generated/zh/excerpts.json";
import directory from "../../.generated/people.json";
import type { Contributor, LanguageKey } from "./types";

export const logins = directory.map(person => person.login);

function localize(lang: LanguageKey) {
  const { thanks, focus } = lang === "zh" ? zh : en;
  const areas: Record<string, string> = focus;
  const people = (directory as Contributor[]).map(person => ({
    ...person, focus: areas[person.login.toLowerCase()],
  }));
  return { people, thanks };
}

const localized = { en: localize("en"), zh: localize("zh") };

export function contributors(lang: LanguageKey) {
  return localized[lang];
}
