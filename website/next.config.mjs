import { createMDX } from "fumadocs-mdx/next";
import { basePath } from "./lib/urls.ts";

export default createMDX()({
  output: "export",
  basePath,
  env: { READTHEDOCS_CANONICAL_URL: process.env.READTHEDOCS_CANONICAL_URL ?? "" },
  trailingSlash: true,
  devIndicators: false,
  experimental: { cpus: 3 },
});
