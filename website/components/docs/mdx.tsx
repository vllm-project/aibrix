import { Card, Cards } from "fumadocs-ui/components/card";
import { isValidElement, type ComponentProps } from "react";
import { CodeBlock, Diagram, HeadingLink } from "./elements";

function heading(Tag: "h2" | "h3" | "h4") {
  return function Heading({ children, id, ...props }: ComponentProps<"h2">) {
    return <Tag id={id} {...props}>{children}{id && <HeadingLink id={id}/>}</Tag>;
  };
}

export const components = {
  h2: heading("h2"),
  h3: heading("h3"),
  h4: heading("h4"),
  Card,
  Cards,
  HeadingLink,
  pre({ children }: ComponentProps<"pre">) {
    const language = isValidElement<{ className?: string }>(children)
      ? children.props.className?.replace("language-", "") : "";
    if (language === "mermaid") return <Diagram>{children}</Diagram>;
    return <CodeBlock language={language ?? ""}>{children}</CodeBlock>;
  },
};
