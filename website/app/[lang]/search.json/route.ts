import { manuals } from "../../../source";

export const dynamic = "force-static";

export function generateStaticParams() {
  return Object.keys(manuals).map(lang => ({ lang }));
}

export async function GET(_: Request, { params }: { params: Promise<{ lang: string }> }) {
  const { lang } = await params;
  if (lang !== "en" && lang !== "zh") return new Response(null, { status: 404 });
  return Response.json(manuals[lang].getPages().map(({ data, url }) => ({
    title: data.title,
    url: url + "/",
    text: [...data.structuredData.headings, ...data.structuredData.contents]
      .map(item => item.content).join(" ").replace(/\s+/g, " "),
  })));
}
