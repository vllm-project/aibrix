"use client";

import { useMemo } from "react";
import { useDocsSearch } from "fumadocs-core/search/client";
import { useI18n } from "fumadocs-ui/contexts/i18n";
import {
  SearchDialog, SearchDialogClose, SearchDialogContent, SearchDialogHeader,
  SearchDialogIcon, SearchDialogInput, SearchDialogList, SearchDialogOverlay,
  type SharedProps,
} from "fumadocs-ui/components/dialog/search";
import { createDocsSearchClient, resultRows } from "../../lib/search";

export default function Search(props: SharedProps) {
  const { locale } = useI18n();
  const lang = locale === "zh" ? "zh" : "en";
  const client = useMemo(() => createDocsSearchClient(lang), [lang]);
  const { search, setSearch, query } = useDocsSearch({ client, allowEmpty: props.open });
  const items = query.isLoading || query.error || query.data === "empty" ? null :
    resultRows(query.data, search).map(({ id, title, url, excerpt }) => ({
      id, type: "page" as const, url,
      content: <span className="block min-w-0">{title}
        <small className="block truncate text-fd-muted-foreground">{excerpt}</small>
      </span>,
    }));

  return (
    <SearchDialog {...props} search={search} onSearchChange={setSearch} error={query.error}
      isLoading={query.isLoading}>
      <SearchDialogOverlay className="backdrop-blur-none"/>
      <SearchDialogContent className="site-search-dialog flex max-w-2xl flex-col">
        <SearchDialogHeader className="gap-3 px-5 pt-5 pb-4">
          <SearchDialogIcon/>
          <SearchDialogInput placeholder={lang === "zh" ? "搜索文档" : "Search docs"}/>
          <SearchDialogClose/>
        </SearchDialogHeader>
        <SearchDialogList className="min-h-0" items={items}/>
      </SearchDialogContent>
    </SearchDialog>
  );
}
