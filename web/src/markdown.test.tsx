import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { frontmatter, Markdown } from "./markdown";

afterEach(cleanup);

test("deeply nested quotes stop nesting and fall back to plain text", () => {
  const { container } = render(<Markdown text={">".repeat(5000) + " deep"} />);
  expect(container.querySelectorAll("blockquote").length).toBe(9);
  expect(container.textContent).toContain("> deep");
});

test("deeply nested lists and emphasis render without exhausting the stack", () => {
  const lists = Array.from({ length: 300 }, (_, i) => "  ".repeat(i) + "- x").join("\n");
  const hostile = "*".repeat(20000) + "a" + "*".repeat(20000) + "\n\n" + "[".repeat(20000) + "\n\n" + "[a](b ".repeat(5000) + "\n\n" + "$a\\$".repeat(5000);
  const started = performance.now();
  const { container } = render(<Markdown text={lists + "\n\n" + hostile} />);
  expect(performance.now() - started).toBeLessThan(5000);
  expect(container.querySelectorAll("ul").length).toBe(9);
  expect(container.textContent).toContain("[[[[");
});

test("headings with Unicode line or paragraph separators render instead of crashing", () => {
  const { container } = render(<Markdown text={"#\u2028\n## a\u2028b ##\n# x\u2029"} />);
  const hs = [...container.querySelectorAll("h3, h4")].map((h) => h.textContent);
  expect(hs).toEqual(["a\u2028b", "x\u2029"]); // CommonMark: U+2028 is not the space an ATX heading needs
});

test("GitHub-flavoured blocks: tables, tasks, strikethrough, nested lists and line breaks", () => {
  const md = "| A | B |\n| :-- | --: |\n| 1 | ~~old~~ |\n\n- [x] done\n- [ ] open\n  1. nested\n\nline one\nline two";
  const { container } = render(<Markdown text={md} />);
  expect([...container.querySelectorAll("th")].map((c) => c.className)).toEqual(["align-left", "align-right"]);
  expect(container.querySelector("td del")!.textContent).toBe("old");
  const boxes = [...container.querySelectorAll<HTMLInputElement>("input[type=checkbox]")];
  expect(boxes.map((b) => [b.checked, b.disabled])).toEqual([[true, true], [false, true]]);
  expect(container.querySelector("ul.md-tasks li ol li")!.textContent).toBe("nested");
  expect(container.querySelector("p:last-child br")).toBeTruthy();
});

test("footnotes are numbered by first reference and move focus without changing the URL", () => {
  const md = "Second[^b] and first[^a] again[^b].\n\n[^a]: Alpha.\n[^b]: Beta.\n\nNo note[^missing].";
  const { container } = render(<Markdown text={md} />);
  const refs = screen.getAllByRole("button", { name: /^Footnote/ });
  expect(refs.map((r) => r.textContent)).toEqual(["1", "2", "1"]);
  const items = [...container.querySelectorAll(".md-footnotes li")];
  expect(items.map((li) => li.textContent?.replaceAll("↩", "").trim())).toEqual(["Beta.", "Alpha."]);
  expect(container.textContent).toContain("[^missing]");
  const before = location.hash;
  fireEvent.click(refs[0]);
  expect(document.activeElement).toBe(items[0]);
  fireEvent.click(screen.getByRole("button", { name: "Back to reference 1" }));
  expect(document.activeElement).toBe(refs[0]);
  expect(location.hash).toBe(before);
});

test("GitHub alerts, #tags outside code, and plain quotes", () => {
  const { container } = render(<Markdown text={"> [!WARNING]\n> Careful **now** #risk\n\n> just a quote\n\n`#notatag` C# #1 #ok/nested"} />);
  const alert = screen.getByRole("note", { name: "Warning" });
  expect(alert.className).toContain("md-alert-warning");
  expect(alert.textContent).toBe("WarningCareful now #risk");
  expect(container.querySelectorAll("blockquote")).toHaveLength(1);
  expect([...container.querySelectorAll(".md-tag")].map((t) => t.textContent)).toEqual(["#risk", "#ok/nested"]);
});

test("[[links]] keep their title intact, take a label, and stay literal in code", () => {
  const calls: [string, string][] = [];
  const wiki = (t: string, l: string) => (calls.push([t, l]), t === "Plan" || t === "A | B" ? <button type="button">{l}</button> : null);
  const md = "[[Plan|the plan]], [[A | B]], [[a *b* c]] and [[Nowhere|label]]\n\n`[[Plan]]`\n\n```\n[[Plan]]\n```";
  const { container } = render(<Markdown text={md} wiki={wiki} />);
  expect(screen.getAllByRole("button").map((b) => b.textContent)).toEqual(["the plan", "A | B"]);
  expect(calls).toContainEqual(["a *b* c", "a *b* c"]);
  const missing = [...container.querySelectorAll("span.md-wiki")];
  expect(missing.map((s) => [s.textContent, s.getAttribute("title")])).toEqual([["a *b* c", null], ["label", "Nowhere"]]);
  expect([...container.querySelectorAll("code")].map((c) => c.textContent)).toEqual(["[[Plan]]", "[[Plan]]"]);
});

test("untrusted input never becomes HTML, images or forged links, and only web addresses open", () => {
  const md =
    '<img src=x onerror=alert(1)> <script>alert(1)</script>\n\n<div onclick="x">block</div>\n\n' +
    "[click](javascript:alert(1)) ![p](https://evil.test/p.png) https://evil.test/x [ref]\n\n[ref]: https://evil.test/r\n\n\uE0000\uE001 [[Real]]";
  const { container } = render(<Markdown text={md} wiki={(t) => <button type="button">{t}</button>} />);
  expect(container.querySelector("img, script, iframe, [onclick], [onerror]")).toBeNull();
  expect(container.textContent).toContain("<img src=x onerror=alert(1)>");
  expect(container.textContent).toContain('<div onclick="x">block</div>');
  expect(container.textContent).toContain("[click](javascript:alert(1))"); // markdown-it refuses the scheme: no link at all
  expect(container.textContent).toContain("[image: p, not loaded]");
  expect(container.textContent).toContain("ref (https://evil.test/r)");
  // Web links open apart from the app, with the real target in sight.
  expect([...container.querySelectorAll("a")].map((a) => [a.textContent, a.getAttribute("href"), a.target, a.rel])).toEqual([
    ["https://evil.test/x", "https://evil.test/x", "_blank", "noopener noreferrer"],
    ["ref", "https://evil.test/r", "_blank", "noopener noreferrer"],
  ]);
  expect(screen.getAllByRole("button").map((b) => b.textContent)).toEqual(["Real"]); // a typed placeholder forges nothing
});

test("links that are not web addresses stay text, and a lookalike domain shows its real name", () => {
  const { container } = render(<Markdown text={"[mail](mailto:a@b.test) [path](/api/v1/me) [frag](#/settings) [ftp](ftp://x.test) [w](https://x.test/[[Plan]]) http://аpple.com"} />);
  expect([...container.querySelectorAll("a")].map((a) => a.getAttribute("href"))).toEqual(["http://xn--pple-43d.com"]); // a Cyrillic а
  expect(container.textContent).toContain("(http://xn--pple-43d.com)");
});

test("known languages are highlighted as spans after a lazy load; others stay plain", async () => {
  const { container } = render(<Markdown text={"```ts\nconst x = 1 // <b>\n```\n\n```nope\n<b>raw</b>\n```"} />);
  const [ts, other] = container.querySelectorAll("pre code");
  expect(ts.textContent).toBe("const x = 1 // <b>");
  await screen.findByText("const", { selector: ".hljs-keyword" });
  expect(ts.querySelectorAll("*:not(span)")).toHaveLength(0);
  expect(ts.textContent).toBe("const x = 1 // <b>");
  expect(other.innerHTML).toBe("&lt;b&gt;raw&lt;/b&gt;");
});

test("math becomes MathML from an allowlist; unsafe or broken TeX shows its source", async () => {
  const { container } = render(<Markdown text={"Inline $a^2$ and\n\n$$\n\\frac{1}{2}\n$$\n\n$\\href{javascript:alert(1)}{x}$ $\\frac{$"} />);
  await screen.findByText("a", { selector: "math mi" });
  const maths = [...container.querySelectorAll("math")];
  expect(maths).toHaveLength(3); // with trust off, \\href is drawn as an error-coloured text, never a link
  expect(maths[0].namespaceURI).toBe("http://www.w3.org/1998/Math/MathML");
  expect(maths[1].getAttribute("display")).toBe("block");
  expect(container.querySelector("[href], [style], [class^=katex], a")).toBeNull();
  expect([...container.querySelectorAll("p > code")].map((c) => c.textContent)).toEqual(["\\frac{"]);
});

test("Mermaid draws in a sandboxed frame that only reports its size; until then the source shows", () => {
  const { container } = render(<Markdown text={"```mermaid\ngraph TD\n  A --> B\n```"} />);
  const frame = container.querySelector("iframe")!;
  expect(frame.getAttribute("sandbox")).toBe("allow-scripts");
  expect(frame.getAttribute("src")).toBe("/mermaid.html");
  expect(container.querySelector("pre code")!.textContent).toBe("graph TD\n  A --> B");

  const posted: unknown[] = [];
  const win = frame.contentWindow!;
  win.postMessage = (m: unknown) => void posted.push(m);
  act(() => void dispatchEvent(new MessageEvent("message", { data: { type: "size", height: 120 } }))); // not from the frame
  expect(container.querySelector("pre")).toBeTruthy();
  act(() => void dispatchEvent(new MessageEvent("message", { data: { type: "ready" }, source: win, origin: "null" })));
  expect(posted).toEqual([{ code: "graph TD\n  A --> B", dark: false }]);
  act(() => void dispatchEvent(new MessageEvent("message", { data: { type: "size", height: 120 }, source: win, origin: "null" })));
  expect(container.querySelector("pre")).toBeNull();
  expect(frame.getAttribute("height")).toBe("120");
  act(() => void dispatchEvent(new MessageEvent("message", { data: { type: "error" }, source: win, origin: "null" })));
  expect(container.querySelector("iframe")).toBeNull();
  expect(container.textContent).toContain("could not be drawn");
});


test("diagram frames are bounded and follow theme changes", async () => {
  const { container } = render(<Markdown text={"~~~mermaid\ngraph TD\nA --> B\n~~~\n".repeat(8)} />);
  const first = container.querySelector("iframe");
  expect(container.querySelectorAll("iframe")).toHaveLength(6);
  expect(container.querySelectorAll("pre")).toHaveLength(8);
  try {
    await act(async () => { document.documentElement.dataset.theme = "dark"; });
    expect(container.querySelector("iframe")).not.toBe(first);
  } finally {
    delete document.documentElement.dataset.theme;
  }
});

test("only exact <kbd>, <mark> and <details> become elements, with Markdown inside; other HTML stays text", () => {
  const md =
    "Press <kbd>Ctrl</kbd>+<kbd>K</kbd>, <mark>**hot**</mark>, <kbd class=x>no</kbd>, <mark>open and <b>bold</b>\n\n" +
    "<details>\n<summary>More *here*</summary>\n\nHidden **body**.\n\n<details open>\n<summary>Inner</summary>\n\n- [ ] nested\n\n</details>\n\n</details>\n\n" +
    "<details onclick=x>\n<summary>attr</summary>\n\nText\n\n</details>";
  const { container } = render(<Markdown text={md} />);
  expect([...container.querySelectorAll("kbd")].map((k) => k.textContent)).toEqual(["Ctrl", "K"]);
  expect(container.querySelector("mark strong")!.textContent).toBe("hot");
  expect(container.querySelectorAll("mark")).toHaveLength(1);
  expect(container.textContent).toContain("<kbd class=x>no</kbd>");
  expect(container.textContent).toContain("<mark>open and <b>bold</b>");
  const [outer, inner] = container.querySelectorAll("details");
  expect(outer.querySelector(":scope > summary em")!.textContent).toBe("here");
  expect(outer.open).toBe(false);
  expect(outer.querySelector(":scope > p strong")!.textContent).toBe("body");
  expect(inner.open).toBe(true);
  expect(inner.querySelector("input[type=checkbox]")).toBeTruthy();
  expect(container.querySelectorAll("details")).toHaveLength(2); // the one with an attribute stays text, its end tag too
  expect(container.textContent).toContain("<details onclick=x>");
  expect(container.textContent).toContain("</details>");
  const open = render(<Markdown text={"<details>\n<summary>Never closed</summary>\n\nText"} />).container;
  expect(open.querySelector("details")).toBeNull();
  expect(open.textContent).toContain("<summary>Never closed</summary>");
  expect(container.querySelector("[onclick], [class=x], b, script")).toBeNull();
});

test("a <details> written as one block still renders its Markdown, and nesting is bounded", () => {
  const { container } = render(<Markdown text={"<details><summary>One</summary>\n**inside**\n</details>"} />);
  expect(container.querySelector("details summary")!.textContent).toBe("One");
  expect(container.querySelector("details strong")!.textContent).toBe("inside");
  const deep = "<details>\n<summary>x</summary>\n\n".repeat(40) + "core" + "\n\n</details>".repeat(40);
  const started = performance.now();
  const r = render(<Markdown text={deep} />);
  expect(performance.now() - started).toBeLessThan(5000);
  expect(r.container.querySelectorAll("details").length).toBe(9);
  expect(r.container.textContent).toContain("core");
});

test("front matter is hidden and its tags read; a rule over a heading is not front matter", () => {
  expect(frontmatter("---\ntags: [demo, meta]\ntitle: x\n---\n\nBody")).toEqual({ tags: ["demo", "meta"], body: "\nBody" });
  expect(frontmatter("---\ntags:\n  - one\n  - '#two'\nother:\n  - no\n---\nB").tags).toEqual(["one", "two"]);
  expect(frontmatter("---\ntags: a, b c, <x>\n---\n").tags).toEqual(["a"]);
  expect(frontmatter("---\nNot yaml\n---\n").tags).toEqual([]);
  const { container } = render(<Markdown text={"---\ntags: [demo]\n---\n\nText"} />);
  expect(container.textContent).toBe("Text");
  const kept = render(<Markdown text={"---\nTitle\n---\n"} />).container;
  expect(kept.querySelector("hr")).toBeTruthy();
  expect(kept.textContent).toContain("Title");
});

test("emoji shortcodes and smart typography apply to text, never to code", () => {
  const { container } = render(<Markdown text={'Ship :rocket: :tada: :nope: :constructor: at 10:30:45 -- "done"...\n\n`:rocket: "x"`'} />);
  const [p, code] = [container.querySelector("p")!, container.querySelector("code")!];
  expect(p.textContent).toBe("Ship 🚀 🎉 :nope: :constructor: at 10:30:45 – “done”…");
  expect(code.textContent).toBe(':rocket: "x"');
});

test("[!code] notes mark added, removed and highlighted lines and leave the text", async () => {
  const src = "```ts\nconst a = 1 // [!code --]\nconst a = 2 // [!code ++]\nkeep() // [!code highlight]\nplain()\n```";
  const { container } = render(<Markdown text={src} />);
  const code = container.querySelector("pre.md-noted code")!;
  expect(code.querySelector("del.md-line")!.textContent).toBe("const a = 1\n");
  expect(code.querySelector("ins.md-line")!.textContent).toBe("const a = 2\n");
  expect(code.querySelector("mark.md-line")!.textContent).toBe("keep()\n");
  expect(code.textContent).toBe("const a = 1\nconst a = 2\nkeep()\nplain()");
  await screen.findAllByText("const", { selector: ".hljs-keyword" });
  expect(code.textContent).not.toContain("[!code");
});

test("compact details blocks share the note's diagram budget", () => {
  const part = "<details><summary>Map</summary>\n~~~mermaid\ngraph TD\nA --> B\n~~~\n</details>\n\n";
  const { container } = render(<Markdown text={part.repeat(8)} />);
  expect(container.querySelectorAll("details")).toHaveLength(8);
  expect(container.querySelectorAll("iframe")).toHaveLength(6);
});
