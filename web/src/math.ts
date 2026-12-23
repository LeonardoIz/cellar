import katex from "katex";
import type { ReactNode } from "react";
import { createElement } from "react";

// Loaded on demand by the Markdown renderer. KaTeX writes MathML only, so no fonts or styles are needed, with trust off
// (no \href, \url or \html*). Its output is then copied element by element through an allowlist into React elements,
// so even a KaTeX bug cannot place HTML, links or event handlers in the page. Undefined means: show the source.
const MATHML = "http://www.w3.org/1998/Math/MathML";
const TAGS = new Set(
  "math semantics annotation mrow mi mn mo ms mtext mspace msup msub msubsup mfrac msqrt mroot mover munder munderover mtable mtr mtd mlabeledtr mstyle mpadded mphantom menclose merror mmultiscripts mprescripts none".split(" "),
);
const ATTRS = new Set(
  "display mathvariant stretchy fence separator lspace rspace width height depth voffset displaystyle scriptlevel columnalign rowalign columnspacing rowspacing columnlines rowlines frame framespacing encoding accent accentunder minsize maxsize movablelimits largeop symmetric notation mathcolor mathbackground linethickness".split(" "),
);

export function mathml(tex: string, display: boolean): ReactNode | undefined {
  let html: string;
  try {
    html = katex.renderToString(tex, { output: "mathml", displayMode: display, throwOnError: true, trust: false, strict: "ignore", maxSize: 20, maxExpand: 500 });
  } catch {
    return undefined;
  }
  const root = new DOMParser().parseFromString(html, "text/html").querySelector("math");
  return root ? toReact(root) : undefined;
}

function toReact(n: Node): ReactNode {
  if (n.nodeType === Node.TEXT_NODE) return n.nodeValue;
  const el = n as Element;
  if (n.nodeType !== Node.ELEMENT_NODE || el.namespaceURI !== MATHML || !TAGS.has(el.localName)) return null;
  const props: Record<string, string> = {};
  for (const a of el.attributes) if (ATTRS.has(a.name)) props[a.name] = a.value;
  return createElement(el.localName, props, ...[...el.childNodes].map(toReact));
}
