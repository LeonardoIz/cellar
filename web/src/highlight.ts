import type { RootContent } from "hast";
import { common, createLowlight } from "lowlight";
import type { ReactNode } from "react";
import { createElement } from "react";

// Loaded on demand by the Markdown renderer. Only a named, known language is highlighted, with no guessing, and the
// result becomes React spans: highlight.js classes and the original text, never HTML.
const low = createLowlight(common);

export function highlight(lang: string, value: string): ReactNode[] | undefined {
  const l = lang.toLowerCase();
  if (!low.registered(l)) return undefined;
  return low.highlight(l, value).children.map(toReact);
}

function toReact(n: RootContent, k: number): ReactNode {
  if (n.type === "text") return n.value;
  if (n.type !== "element") return null;
  const cls = n.properties.className;
  return createElement("span", { key: k, className: Array.isArray(cls) ? cls.join(" ") : undefined }, n.children.map(toReact));
}
