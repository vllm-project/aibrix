import { createMDX } from "fumadocs-mdx/next";

export default createMDX()({
  output: "export",
  trailingSlash: true,
  devIndicators: false,
  experimental: { cpus: 3 },
});
