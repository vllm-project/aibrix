// Read the Docs supplies a different URL for each version and PR preview.
const canonical = process.env.READTHEDOCS_CANONICAL_URL;
export const basePath = canonical ? new URL(canonical).pathname.replace(/\/$/, "") : "";

// Next.js handles Link and router.push. Only prefix raw site URLs.
export function withBasePath(url: string) {
  return url.startsWith("/") && !url.startsWith("//") ? basePath + url : url;
}
