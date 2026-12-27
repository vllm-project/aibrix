// English uses the site root for its homepage and /en/ for all other pages.
export function localizedPath(path: string, locale: string) {
  const local = path.replace(/^\/(en|zh)(?:\/|(?=[?#]|$))/, "/");
  return locale === "en" && /^\/(?:[?#]|$)/.test(local) ? local : "/" + locale + local;
}
