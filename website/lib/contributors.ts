import snapshot from "../.generated/people.json";
import { guide } from "./source";
import type { Contributor, LanguageKey } from "../components/contributors/types";

const { directory } = snapshot;
export const revision = snapshot.revision;
export const logins = directory.map(person => person.login);

function localize(lang: LanguageKey) {
  const people = directory.map(person => ({ ...person, focus: person.focus[lang] })) as Contributor[];
  return { people, thanks: guide(lang, "community/community").data.description };
}

const localized = { en: localize("en"), zh: localize("zh") };

export function contributors(lang: LanguageKey) {
  return localized[lang];
}
