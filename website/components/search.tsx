"use client";

import { useEffect, useState } from "react";
import { useI18n } from "fumadocs-ui/contexts/i18n";
import {
  SearchDialog, SearchDialogClose, SearchDialogContent, SearchDialogHeader,
  SearchDialogIcon, SearchDialogInput, SearchDialogList, SearchDialogOverlay,
  type SharedProps,
} from "fumadocs-ui/components/dialog/search";

type Result = { title: string; url: string; text: string };

export default function Search(props: SharedProps) {
  const {locale} = useI18n();
  const [pages, setPages] = useState<Result[]>([]);
  const [query, setQuery] = useState("");
  const [error, setError] = useState<Error>();

  useEffect(() => {
    if (!props.open) return;
    const controller = new AbortController();
    setError(undefined);
    fetch(`/manual/${locale}/search.json`, {signal:controller.signal})
      .then(response => {
        if (!response.ok) throw new Error(response.statusText);
        return response.json();
      })
      .then(setPages)
      .catch(error => { if (!controller.signal.aborted) setError(error); });
    return () => controller.abort();
  }, [props.open, locale]);

  const term = query.trim().toLowerCase();
  const items = pages.filter(p => p.title.toLowerCase().includes(term) || p.text.toLowerCase().includes(term))
    .sort((a,b) => Number(b.title.toLowerCase().includes(term)) - Number(a.title.toLowerCase().includes(term)))
    .slice(0,12)
    .map(p => {
      const start = Math.max(p.text.toLowerCase().indexOf(term) - 32, 0);
      return {
        id: p.url, type: "page" as const, url: p.url,
        content: <span className="block min-w-0">{p.title}
          <small className="block truncate text-fd-muted-foreground">{start>0 && "…"}{p.text.slice(start,start+125)}</small>
        </span>,
      };
    });

  return (
    <SearchDialog {...props} search={query} onSearchChange={setQuery} error={error}
      isLoading={!pages.length && !error}>
      <SearchDialogOverlay className="backdrop-blur-none"/>
      <SearchDialogContent className="site-search-dialog flex max-w-2xl flex-col">
        <SearchDialogHeader className="gap-3 px-5 pt-5 pb-4">
          <SearchDialogIcon/>
          <SearchDialogInput placeholder={locale === "zh" ? "搜索文档" : "Search docs"}/>
          <SearchDialogClose/>
        </SearchDialogHeader>
        <SearchDialogList className="min-h-0" items={items}/>
      </SearchDialogContent>
    </SearchDialog>
  );
}
