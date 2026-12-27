"use client";

import { HomeLayout } from "fumadocs-ui/layouts/home";
import { RootProvider } from "fumadocs-ui/provider/next";
import { usePathname, useRouter } from "next/navigation";
import { lazy, type ComponentProps, type ReactNode } from "react";
import { SiteFooter } from "./site-footer";
import { Wordmark } from "./wordmark";
import { ThemeSwitch } from "./theme-switch";
import { GitHubLink } from "./github-link";
import { FestiveToggle } from "./contributors/festive/festive-toggle";

const Search = lazy(() => import("./search"));

const translations = {
  "On this page(table of contents)": "本页内容",
  "Previous Page(pagination)": "上一页",
  "Next Page(pagination)": "下一页",
  "Edit on GitHub(edit page)": "在 GitHub 上编辑",
  "Open Sidebar(sidebar)(aria-label)": "展开侧栏",
  "Close Sidebar(sidebar)(aria-label)": "关闭侧栏",
  "Collapse Sidebar(sidebar)(aria-label)": "收起侧栏",
  "Choose a language(language switcher)": "选择语言",
  "Choose a language(language switcher)(aria-label)": "选择语言",
  "Toggle Menu(home layout header)(aria-label)": "导航",
  "Search(search trigger)": "搜索",
  "Open Search(search trigger)(aria-label)": "搜索文档",
  "Search(search dialog)": "搜索文档",
  "No results found(search dialog)": "没有相关结果",
  "Search failed(search dialog)": "搜索失败",
};

function isChinese(path: string) {
  return path === "/zh" || path.startsWith("/zh/");
}

export function Html({ children, className }: ComponentProps<"html">) {
  const lang = isChinese(usePathname()) ? "zh-CN" : "en";
  return <html lang={lang} data-scroll-behavior="smooth" suppressHydrationWarning className={className}>{children}</html>;
}

// Each route already provides its own main landmark.
function Frame({children}: ComponentProps<"main">) {
  return <div id="nd-home-layout">{children}</div>;
}

export function Site({children, intros}: {children: ReactNode; intros: Record<"en" | "zh", string>}) {
  const path = usePathname();
  const router = useRouter();
  const zh = isChinese(path);
  const lang = zh ? "zh" : "en";
  const docs = `/${lang}/docs/`;
  const benchmark = path.startsWith(docs + "features/benchmark/");

  function changeLanguage(next: string) {
    if (next === lang) return;
    const local = path.replace(/^\/(zh|en)(?=\/|$)/, "") || "/";
    const destination = next === "en" && local === "/" ? "/" : "/" + next + local;
    router.push(destination + window.location.search + window.location.hash, { scroll: false });
  }

  return (
    <RootProvider
      theme={{ defaultTheme: "light", enableSystem: true }}
      search={{ SearchDialog: Search }}
      i18n={{
        locale: lang, defaultLanguage: "en", onLocaleChange: changeLanguage,
        locales: [{locale:"en", name:"English"}, {locale:"zh", name:"简体中文"}],
        translations: zh ? translations : {},
      }}>
      <HomeLayout
        slots={{themeSwitch:ThemeSwitch, container:Frame}}
        i18n
        nav={{
          title: <Wordmark className="brand" role="img" aria-label="AIBrix"/>,
          url: zh ? "/zh/" : "/",
        }}
        links={[
          {text:zh ? "文档" : "Docs", url:docs, active:benchmark ? "none" : "nested-url"},
          {text:zh ? "基准测试" : "Benchmarks", url:docs+"features/benchmark/brixbench/"},
          {text:zh ? "博客" : "Blog", url:`/${lang}/blog/`, active:"nested-url"},
          {text:zh ? "贡献者" : "Contributors", url:`/${lang}/contributor/`, active:"nested-url"},
          ...(path.startsWith(`/${lang}/contributor`) ? [
            {type:"custom" as const, secondary:true, children:<FestiveToggle lang={lang}/>},
          ] : []),
          {type:"custom",secondary:true,children:<GitHubLink/>},
        ]}>
        {children}
        <SiteFooter lang={lang} intro={intros[lang]}/>
      </HomeLayout>
    </RootProvider>
  );
}
