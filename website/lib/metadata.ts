import { localizedPath } from "./language";

// Local builds and temporary Read the Docs previews point at the public site.
const latest = new URL("https://aibrix.readthedocs.io/latest/");
const deployment = new URL(process.env.READTHEDOCS_CANONICAL_URL || latest);
const preview = process.env.READTHEDOCS_VERSION_TYPE === "external" ||
  deployment.hostname.endsWith(".readthedocs.build");
const site = preview ? latest : deployment;

export function publicUrl(path: string) {
  return new URL(site.pathname.replace(/\/$/, "") + path, site.origin).href;
}

export function localizedAlternates(path: string) {
  const en = publicUrl(localizedPath(path, "en"));
  return {
    canonical: publicUrl(path),
    languages: {
      en,
      "zh-CN": publicUrl(localizedPath(path, "zh")),
      "x-default": en,
    },
  };
}
