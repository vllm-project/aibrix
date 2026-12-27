import { loader } from "fumadocs-core/source";
import { en, zh } from "../.source/server";

export const manuals = {
  en: loader({ baseUrl: "/en/docs", source: en.toFumadocsSource() }),
  zh: loader({ baseUrl: "/zh/docs", source: zh.toFumadocsSource() }),
};

export function guide(lang: keyof typeof manuals, path = "") {
  const page = manuals[lang].getPage(path.split("/").filter(Boolean));
  if (!page) throw new Error(`Missing guide: ${lang}/${path}`);
  return page;
}
