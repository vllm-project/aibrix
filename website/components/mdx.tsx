import { Card, Cards } from "fumadocs-ui/components/card";
import { isValidElement, type ComponentProps } from "react";
import { CodeBlock, Diagram } from "./content";

export const components = {
  Card,
  Cards,
  pre({ children }: ComponentProps<"pre">) {
    const language = isValidElement<{ className?: string }>(children)
      ? children.props.className?.replace("language-", "") : "";
    if (language === "mermaid") return <Diagram>{children}</Diagram>;
    return <CodeBlock language={language ?? ""}>{children}</CodeBlock>;
  },
};
