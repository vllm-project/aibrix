import { guide } from "../lib/source";
import type { Metadata } from "next";
import { fontVariables } from "../fonts";
import { Html, Site } from "../components/layout/site-layout";
import "../styles/global.css";

export const metadata: Metadata = {
  title: { default: "AIBrix", template: "%s · AIBrix" },
};

export default function Layout({ children }: { children: React.ReactNode }) {
  return (
    <Html className={fontVariables}>
      <body>
        <Site intros={{en:guide("en").data.description!, zh:guide("zh").data.description!}}>
          {children}
        </Site>
      </body>
    </Html>
  );
}
