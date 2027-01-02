import { createFromSource } from "fumadocs-core/search/server";
import { notFound } from "next/navigation";
import { searchTokenizer } from "../../../lib/search";
import { manuals } from "../../../lib/source";

export const dynamic = "force-static";
export const dynamicParams = false;

export function generateStaticParams() {
  return Object.keys(manuals).map(lang => ({ lang }));
}

export async function GET(_: Request, { params }: { params: Promise<{ lang: string }> }) {
  const { lang } = await params;
  if (lang !== "en" && lang !== "zh") notFound();

  return createFromSource(manuals[lang], {
    tokenizer: searchTokenizer(lang),
    sort: { enabled: false },
    buildIndex: ({ url, data }) => ({
      id: url,
      url: url + "/",
      title: data.title,
      description: data.description,
      structuredData: data.structuredData,
    }),
  }).staticGET();
}
