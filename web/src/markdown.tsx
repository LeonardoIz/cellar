import { Fragment, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import MarkdownIt from "markdown-it";
import footnote from "markdown-it-footnote";
import type StateBlock from "markdown-it/lib/rules_block/state_block.mjs";
import type StateInline from "markdown-it/lib/rules_inline/state_inline.mjs";
import type Token from "markdown-it/lib/token.mjs";

// GitHub-flavoured Markdown rendered as React elements only, never as HTML: raw HTML stays literal text, except the exact
// tags <kbd>, <mark> and <details> with <summary>, which become those React elements with no attributes and Markdown inside.
// Links show their target instead of becoming anchors, and images never load from a URL: only an attachments/ reference
// becomes media, through media, which shows a project artifact (media.tsx); without it, it stays a placeholder. [[Title]] and [[Title|label]] are internal
// links: wiki turns one into a way to a pinned reference, and without one it stays text. Code is highlighted, math is
// MathML and Mermaid diagrams draw in a sandboxed frame, all loaded on demand from Cellar; until then, or when they fail,
// the source is shown. A leading YAML front matter block is not shown; frontmatter() reads its tags. markdown-it parses
// in linear time and caps nesting, so hostile input cannot stall or crash the page.
const MAX_DEPTH = 8; // nested quotes, lists and collapsibles deeper than this stay plain source
const MAX_INLINE = 32; // emphasis nested deeper than this shows its text only
const MAX_HIGHLIGHT = 50_000;
const MAX_TEX = 2_000;
const MAX_DIAGRAM = 20_000;
const MAX_FRONTMATTER = 4_000;

type Wiki = (target: string, label: string) => ReactNode;
type Media = (src: string, alt: string) => ReactNode;
type Node = { t: Token; kids: Node[] };
type Ctx = { budget: { diagrams: number; media: number }; lines: string[]; links: string[]; wiki?: Wiki; media?: Media; id: string };

// attachments/<filename> or attachments/<sha256>/<filename>, percent-decoded; anything else is not an attachment.
const ATTACHMENT = /^attachments\/(?:[0-9a-f]{64}\/)?[^/\\]+$/;
export function attachmentRef(src: string): string | null {
  try {
    const ref = decodeURIComponent(src);
    return ATTACHMENT.test(ref) && !/[\x00-\x1f\x7f]/.test(ref) ? ref : null;
  } catch {
    return null;
  }
}

const FRONT = /^---[ \t]*\n([\s\S]*?)\n(?:---|\.\.\.)[ \t]*(?:\n|$)/;
const INLINE_HTML = /^<(\/?)(kbd|mark)>$/i;
const DETAILS = /^<details( open)?>[ \t]*(?:\n?[ \t]*<summary>([^\n<]{0,300})<\/summary>)?[ \t]*\n?([\s\S]*)$/i;
const DETAILS_END = /^<\/details>\s*$/i;
const EMOJI_CODE = /:([a-z0-9_+-]{1,30}):/g;
// Shiki-style line notes at the end of a code line, after a //, #, -- or <!-- comment.
const CODE_NOTE = /[ \t]*(?:\/\/|#|--|<!--)[ \t]*\[!code (highlight|hl|\+\+|--)\][ \t]*(?:-->)?[ \t]*$/;

// Common GitHub shortcodes; any other :name: stays as typed.
const EMOJI: Record<string, string> = {
  "+1": "👍", "-1": "👎", "100": "💯", angry: "😠", bar_chart: "📊", beer: "🍺", bell: "🔔", blush: "😊", book: "📖", books: "📚",
  bookmark: "🔖", boom: "💥", broken_heart: "💔", bug: "🐛", bulb: "💡", calendar: "📆", chart_with_upwards_trend: "📈", check: "✔️",
  clap: "👏", clipboard: "📋", coffee: "☕", confused: "😕", construction: "🚧", cry: "😢", date: "📅", email: "📧", eyes: "👀",
  fire: "🔥", gear: "⚙️", grin: "😁", grinning: "😀", hammer: "🔨", heart: "❤️", heart_eyes: "😍", heavy_check_mark: "✔️",
  hourglass: "⌛", inbox_tray: "📥", information_source: "ℹ️", joy: "😂", key: "🔑", laughing: "😆", link: "🔗", lock: "🔒",
  mag: "🔍", memo: "📝", muscle: "💪", no_entry: "⛔", ok_hand: "👌", outbox_tray: "📤", package: "📦", paperclip: "📎",
  pencil: "📝", pencil2: "✏️", pushpin: "📌", pray: "🙏", question: "❓", raised_hands: "🙌", recycle: "♻️", rocket: "🚀",
  rotating_light: "🚨", scream: "😱", see_no_evil: "🙈", ship: "🚢", slightly_smiling_face: "🙂", smile: "😄", smiley: "😃",
  sob: "😭", sparkles: "✨", speech_balloon: "💬", star: "⭐", stop_sign: "🛑", sunglasses: "😎", sweat_smile: "😅", tada: "🎉",
  thinking: "🤔", thumbsdown: "👎", thumbsup: "👍", trophy: "🏆", unlock: "🔓", warning: "⚠️", wave: "👋", white_check_mark: "✅",
  wink: "😉", wrench: "🔧", x: "❌", zap: "⚡",
};

// The tags of a leading front matter block, as `tags: [a, b]`, `tags: a, b` or a `- a` list, and the text after it.
export function frontmatter(text: string): { tags: string[]; body: string } {
  const src = text.replace(/\r\n?/g, "\n");
  const m = FRONT.exec(src.slice(0, MAX_FRONTMATTER + 8));
  const lines = m?.[1].split("\n") ?? [];
  // Only YAML-looking lines: a rule over a setext heading ("---\nTitle\n---") stays visible.
  if (!m || !lines.every((l) => /^(?:\s*(?:#.*)?|[\w-]+[ \t]*:.*|[ \t]+\S.*|[ \t]*-[ \t].*)$/.test(l))) return { tags: [], body: text };
  const at = lines.findIndex((l) => /^tags[ \t]*:/.test(l));
  let raw: string[] = [];
  if (at >= 0) {
    const inline = lines[at].replace(/^tags[ \t]*:/, "").trim().replace(/^\[|\]$/g, "");
    if (inline) raw = inline.split(",");
    else for (let i = at + 1, item; i < lines.length && (item = /^[ \t]*-[ \t]+(.*)$/.exec(lines[i])); i++) raw.push(item[1]);
  }
  const tags = raw.map((t) => t.trim().replace(/^["']|["']$/g, "").replace(/^#/, "")).filter((t) => /^[\p{L}\p{N}_/-]{1,60}$/u.test(t));
  return { tags: [...new Set(tags)], body: src.slice(m[0].length) };
}

// [[links]] become placeholders before parsing, so Markdown inside a title cannot split them; code gets them back as typed.
const WIKI = /\[\[([^[\]\n]{1,200})\]\]/g;
const SLOT = /\uE000(\d+)\uE001/g;
const TEXT = /\uE000(\d+)\uE001|(?<=^|\s)#([\p{L}\p{N}_/-]*[\p{L}_][\p{L}\p{N}_/-]*)/gu;
const ALERT = /^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*$/i;
const TASK = /^\[([ xX])\](?:[ \t]|$)/;

// html: true only to see tags as html_block and html_inline tokens; the renderer shows every one as text unless it is
// one of the exact tags above. typographer: curly quotes, dashes and ellipses in text, never in code.
const md = new MarkdownIt("default", { html: true, linkify: true, breaks: true, typographer: true }).use(footnote as unknown as (md: MarkdownIt) => void).use(mathRules); // its types describe the CommonJS build

export function Markdown({ text, wiki, media }: { text: string; wiki?: Wiki; media?: Media }) {
  const id = useId();
  const { tree, lines, links } = useMemo(() => {
    const links: string[] = [];
    const src = frontmatter(text).body.replace(/\r\n?/g, "\n").replace(/[\uE000\uE001]/g, "\uFFFD").replace(WIKI, (m) => `\uE000${links.push(m) - 1}\uE001`);
    return { tree: parse(src), lines: src.split("\n"), links };
  }, [text]);
  return <>{blocks(tree, { budget: { diagrams: 0, media: 0 }, lines, links, wiki, media, id }, 0)}</>;
}

const parse = (src: string) => build(marks(md.parse(src, {})));

// GitHub task items and alerts are marked on the tokens: their markers leave the text.
function marks(tokens: Token[]) {
  for (let i = 0; i + 2 < tokens.length; i++) {
    const [open, para, inline] = [tokens[i], tokens[i + 1], tokens[i + 2]];
    if (para.type !== "paragraph_open" || inline.type !== "inline") continue;
    const first = inline.children?.[0];
    if (first?.type !== "text") continue;
    if (open.type === "list_item_open") {
      const m = TASK.exec(first.content);
      if (!m) continue;
      open.meta = { checked: m[1] !== " " };
      first.content = first.content.slice(m[0].length);
    } else if (open.type === "blockquote_open") {
      const m = ALERT.exec(first.content);
      const next = inline.children![1];
      if (!m || (next && next.type !== "softbreak" && next.type !== "hardbreak")) continue;
      open.meta = { alert: m[1].toLowerCase() };
      inline.children!.splice(0, next ? 2 : 1);
    }
  }
  return tokens;
}

function build(tokens: Token[]): Node[] {
  const root: Node[] = [];
  const stack = [root];
  for (const t of tokens) {
    if (t.nesting === -1) {
      if (stack.length > 1) stack.pop();
      continue;
    }
    const n: Node = { t, kids: t.children ? build(t.children) : [] };
    stack.at(-1)!.push(n);
    if (t.nesting === 1) stack.push(n.kids);
  }
  return root;
}

// The app routes by the URL hash, so footnotes move focus instead of linking to #fragments.
function jump(id: string) {
  const el = document.getElementById(id);
  el?.scrollIntoView?.({ block: "center" });
  el?.focus({ preventScroll: true });
}

const raw = (s: string, c: Ctx) => s.replace(SLOT, (m, i) => c.links[+i] ?? m);
const source = (n: Node, c: Ctx) => raw(n.t.map ? c.lines.slice(n.t.map[0], n.t.map[1]).join("\n") : n.t.content, c);
const title = (s: string) => s[0].toUpperCase() + s.slice(1);
const fnId = (c: Ctx, kind: "fn" | "fnref", id: number, sub = 0) => `${c.id}${kind}${id + 1}${sub ? `-${sub}` : ""}`;

function blocks(ns: Node[], c: Ctx, depth: number): ReactNode[] {
  const out: ReactNode[] = [];
  const pairs = depth <= MAX_DEPTH ? detailsPairs(ns) : undefined;
  for (let i = 0; i < ns.length; i++) {
    const end = pairs?.get(i) ?? -1;
    if (end < 0) out.push(block(ns[i], c, depth, i));
    else {
      out.push(collapsible(ns[i], ns.slice(i + 1, end), c, depth, i));
      i = end;
    }
  }
  return out;
}

// Pair siblings in one pass so repeated unmatched openings cannot trigger a quadratic scan.
function detailsPairs(ns: Node[]) {
  const starts: number[] = [];
  const pairs = new Map<number, number>();
  ns.forEach(({ t }, i) => {
    if (t.type !== "html_block") return;
    if (DETAILS_END.test(t.content)) {
      const start = starts.pop();
      if (start !== undefined) pairs.set(start, i);
      return;
    }
    const m = DETAILS.exec(t.content.trimEnd());
    if (!m) return;
    if (/<\/details>$/i.test(m[3])) pairs.set(i, i);
    else starts.push(i);
  });
  return pairs;
}

// <details>: the summary as inline Markdown, then any text in the opening block and the blocks up to </details>.
function collapsible(n: Node, inner: Node[], c: Ctx, depth: number, k: number): ReactNode {
  const [, open, summary, rest] = DETAILS.exec(n.t.content.trimEnd())!;
  const own = rest.replace(/<\/details>$/i, "");
  const sub: Ctx = { ...c, lines: own.split("\n") };
  const head = summary ? md.parseInline(summary, {}) : [];
  return (
    <details key={k} className="md-details" open={!!open}>
      <summary>{head.length ? inlines(build(head)[0].kids, c, 0) : "Details"}</summary>
      {own.trim() && blocks(parse(own), sub, depth + 1)}
      {blocks(inner, c, depth + 1)}
    </details>
  );
}

function block(n: Node, c: Ctx, depth: number, k: number): ReactNode {
  const t = n.t;
  const kids = () => blocks(n.kids, c, depth);
  switch (t.type) {
    case "inline":
      return <Fragment key={k}>{inlines(n.kids, c, 0)}</Fragment>;
    case "paragraph_open":
      if (n.kids.length === 1 && n.kids[0].t.type === "inline" && !n.kids[0].kids.length) return null; // an alert's marker line
      return t.hidden ? <Fragment key={k}>{kids()}</Fragment> : <p key={k}>{kids()}</p>;
    case "heading_open": {
      const H = `h${Math.min(Number(t.tag.slice(1)) + 2, 6)}` as "h3"; // h1 and h2 belong to the page
      return <H key={k} tabIndex={-1}>{kids()}</H>; // focusable for the page outline
    }
    case "hr":
      return <hr key={k} />;
    case "blockquote_open": {
      if (depth >= MAX_DEPTH + 1) return <p key={k} className="plain">{source(n, c)}</p>;
      const inner = blocks(n.kids, c, depth + 1);
      const kind = t.meta?.alert as string | undefined;
      if (!kind) return <blockquote key={k}>{inner}</blockquote>;
      return (
        <div key={k} className={`md-alert md-alert-${kind}`} role="note" aria-label={title(kind)}>
          <p className="md-alert-title">{title(kind)}</p>
          {inner}
        </div>
      );
    }
    case "bullet_list_open":
    case "ordered_list_open": {
      if (depth >= MAX_DEPTH + 1) return <p key={k} className="plain">{source(n, c)}</p>;
      const tasks = n.kids.some((i) => typeof i.t.meta?.checked === "boolean") ? "md-tasks" : undefined;
      const items = blocks(n.kids, c, depth + 1);
      const start = Number(t.attrGet("start") ?? 1);
      return t.type === "ordered_list_open" ? (
        <ol key={k} start={start !== 1 ? start : undefined} className={tasks}>{items}</ol>
      ) : (
        <ul key={k} className={tasks}>{items}</ul>
      );
    }
    case "list_item_open": {
      const done = t.meta?.checked as boolean | undefined;
      return (
        <li key={k} className={typeof done === "boolean" ? "md-task" : undefined}>
          {typeof done === "boolean" && <input type="checkbox" checked={done} disabled aria-label={done ? "Done" : "Not done"} />}
          {kids()}
        </li>
      );
    }
    case "fence":
    case "code_block": {
      const lang = t.info.trim().split(/\s+/)[0].toLowerCase();
      const code = raw(t.content.replace(/\n$/, ""), c);
      if (lang === "mermaid") {
        // Each live diagram runs a separate copy of Mermaid. Bound work for pasted or generated notes.
        if (code.length > MAX_DIAGRAM || c.budget.diagrams++ >= 6) return <Code key={k} lang="" value={code} />;
        return <Diagram key={k} code={code} />;
      }
      if (lang === "math") return <TeX key={k} tex={code} display />;
      return <Code key={k} lang={lang} value={code} />;
    }
    case "math_block":
      return <TeX key={k} tex={raw(t.content, c)} display />;
    case "table_open":
      return <div key={k} className="md-table"><table>{kids()}</table></div>;
    case "thead_open":
      return <thead key={k}>{kids()}</thead>;
    case "tbody_open":
      return <tbody key={k}>{kids()}</tbody>;
    case "tr_open":
      return <tr key={k}>{kids()}</tr>;
    case "th_open":
    case "td_open": {
      const align = /text-align:(left|center|right)/.exec(t.attrGet("style") ?? "")?.[1];
      const Cell = t.type === "th_open" ? "th" : "td";
      return <Cell key={k} className={align ? `align-${align}` : undefined}>{kids()}</Cell>;
    }
    case "footnote_block_open":
      return <section key={k} className="md-footnotes" aria-label="Footnotes"><ol>{kids()}</ol></section>;
    case "footnote_open":
      return <li key={k} id={fnId(c, "fn", t.meta.id)} tabIndex={-1}>{kids()}</li>;
    case "footnote_anchor": {
      const { id, subId } = t.meta as { id: number; subId: number };
      return (
        <Fragment key={k}>
          {" "}
          <button type="button" className="link md-fn-back" aria-label={`Back to reference ${id + 1}${subId ? ` (${subId + 1})` : ""}`} onClick={() => jump(fnId(c, "fnref", id, subId))}>
            ↩
          </button>
        </Fragment>
      );
    }
    default: // anything unknown: its source, as text
      return t.nesting === 1 || t.map ? <p key={k} className="plain">{source(n, c)}</p> : null;
  }
}

function inlines(ns: Node[], c: Ctx, depth: number): ReactNode[] {
  const out: ReactNode[] = [];
  // <kbd> and <mark> become elements only with their closing tag among the same siblings; anything else stays text.
  const tags = ns.map((n) => (n.t.type === "html_inline" ? INLINE_HTML.exec(n.t.content) : null));
  const close: number[] = []; // the nearest closing tag of the same name after each index, found in one pass
  for (let i = ns.length - 1, kbd = -1, mark = -1; i >= 0; i--) {
    close[i] = tags[i]?.[2].toLowerCase() === "kbd" ? kbd : mark;
    if (tags[i]?.[1]) tags[i]![2].toLowerCase() === "kbd" ? (kbd = i) : (mark = i);
  }
  for (let i = 0; i < ns.length; i++) {
    const tag = tags[i];
    const end = tag && !tag[1] && depth < MAX_INLINE ? close[i] : -1;
    if (end < 0) out.push(inline(ns[i], c, depth, i));
    else {
      const Tag = tag![2].toLowerCase() as "kbd" | "mark";
      out.push(<Tag key={i}>{inlines(ns.slice(i + 1, end), c, depth + 1)}</Tag>);
      i = end;
    }
  }
  return out;
}

// The text inside, without markup, walked without recursion.
function flat(ns: Node[], c: Ctx): string {
  let out = "";
  const stack = [...ns].reverse();
  while (stack.length) {
    const n = stack.pop()!;
    out += n.t.type === "softbreak" || n.t.type === "hardbreak" ? "\n" : n.t.content;
    for (let i = n.kids.length - 1; i >= 0; i--) stack.push(n.kids[i]);
  }
  return raw(out, c);
}

// Limit automatic requests and decoded media for large or generated notes.
function DeferredAttachment({ src, alt, media }: { src: string; alt: string; media: Media }) {
  const [shown, setShown] = useState(false);
  return shown ? media(src, alt) : <button type="button" className="link" onClick={() => setShown(true)}>Load {alt || src.slice(src.lastIndexOf("/") + 1)}</button>;
}

function inline(n: Node, c: Ctx, depth: number, k: number): ReactNode {
  const t = n.t;
  const kids = () => inlines(n.kids, c, depth + 1);
  if (n.kids.length && depth >= MAX_INLINE) return <Fragment key={k}>{flat(n.kids, c)}</Fragment>;
  switch (t.type) {
    case "text":
      return <Fragment key={k}>{text(t.content, c)}</Fragment>;
    case "strong_open":
      return <strong key={k}>{kids()}</strong>;
    case "em_open":
      return <em key={k}>{kids()}</em>;
    case "s_open":
      return <del key={k}>{kids()}</del>;
    case "code_inline":
      return <code key={k}>{raw(t.content, c)}</code>;
    case "softbreak":
    case "hardbreak":
      return <br key={k} />;
    case "math_inline":
      return <TeX key={k} tex={raw(t.content, c)} />;
    case "link_open": {
      // Agents write notes too: a link opens only http(s), in a new tab that learns nothing about this one, and its
      // real target always shows. A bare URL already is its target, unless its domain only looks like the one written.
      const href = t.attrGet("href") ?? "";
      const label = webLink(href) ? <a className="md-link" href={href} target="_blank" rel="noopener noreferrer" title={href}>{kids()}</a> : <span className="md-link">{kids()}</span>;
      const bare = t.markup === "linkify" || t.markup === "autolink";
      if (bare && !href.includes("xn--")) return <Fragment key={k}>{label}</Fragment>;
      return <Fragment key={k}>{label} <span className="md-target">({webLink(href) ? href : raw(md.normalizeLinkText(href), c)})</span></Fragment>;
    }
    case "image": {
      const ref = c.media && attachmentRef(t.attrGet("src") ?? "");
      if (ref) {
        const alt = flat(n.kids, c);
        if (++c.budget.media > 10) return <DeferredAttachment key={k + ref} src={ref} alt={alt} media={c.media!} />;
        return <Fragment key={k}>{c.media!(ref, alt)}</Fragment>;
      }
      return <span key={k} className="md-image">[image: {raw(t.content, c) || "no description"}, not loaded]</span>;
    }
    case "footnote_ref": {
      const { id, subId } = t.meta as { id: number; subId: number };
      return (
        <sup key={k} className="md-fn-ref">
          <button type="button" className="link" id={fnId(c, "fnref", id, subId)} aria-label={`Footnote ${id + 1}`} onClick={() => jump(fnId(c, "fn", id))}>
            {id + 1}
          </button>
        </sup>
      );
    }
    default:
      return <Fragment key={k}>{raw(t.content, c)}{kids()}</Fragment>;
  }
}

const emoji = (s: string) => s.replace(EMOJI_CODE, (m, name: string) => Object.hasOwn(EMOJI, name) ? EMOJI[name] : m);

// An absolute http(s) address. One holding a [[link]] placeholder (U+E000, encoded) is not what its author sees.
const webLink = (href: string) => /^https?:\/\/[^/?#]/i.test(href) && !/%EE%80%80|\uE000/i.test(href);

// Plain text with [[links]], #tags and :emoji: shortcodes.
function text(value: string, c: Ctx): ReactNode[] {
  const out: ReactNode[] = [];
  let last = 0;
  for (const m of value.matchAll(TEXT)) {
    if (m.index > last) out.push(emoji(value.slice(last, m.index)));
    const k = out.length;
    if (m[1] !== undefined) {
      const inner = (c.links[+m[1]] ?? "").slice(2, -2);
      const bar = inner.indexOf("|");
      const target = (bar < 0 ? inner : inner.slice(0, bar)).trim();
      const label = (bar < 0 ? "" : inner.slice(bar + 1)).trim() || target;
      // A pinned title that itself contains | still matches whole, as before labels existed.
      const way = (bar < 0 ? null : c.wiki?.(inner.trim(), inner.trim())) ?? c.wiki?.(target, label);
      out.push(<Fragment key={k}>{way ?? <span className="md-wiki" title={label === target ? undefined : target}>{label}</span>}</Fragment>);
    } else out.push(<span key={k} className="md-tag">{m[0]}</span>);
    last = m.index + m[0].length;
  }
  if (last < value.length) out.push(emoji(value.slice(last)));
  return out;
}

// $inline$ and $$display$$ math. Inline math stays on one line and is bounded, so a run of $ cannot make parsing slow.
function mathRules(md: MarkdownIt) {
  md.inline.ruler.after("escape", "math_inline", (state: StateInline, silent: boolean) => {
    const s = state.src;
    const start = state.pos;
    if (s.charCodeAt(start) !== 0x24 || s.charCodeAt(start + 1) === 0x24 || /\s/.test(s[start + 1] ?? " ")) return false;
    const limit = Math.min(s.length, start + 1 + MAX_TEX);
    let end = start + 1;
    for (; end < limit; end++) {
      const ch = s.charCodeAt(end);
      if (ch === 0x0a) return false;
      if (ch === 0x5c) end++; // \$ does not close
      else if (ch === 0x24) break;
    }
    if (end >= limit || /\s/.test(s[end - 1]) || /\d/.test(s[end + 1] ?? "")) return false; // "$5 and $6" is money
    if (!silent) state.push("math_inline", "math", 0).content = s.slice(start + 1, end);
    state.pos = end + 1;
    return true;
  });
  md.block.ruler.before(
    "fence",
    "math_block",
    (state: StateBlock, startLine: number, endLine: number, silent: boolean) => {
      if (state.sCount[startLine] - state.blkIndent >= 4) return false;
      const at = (l: number) => state.src.slice(state.bMarks[l] + state.tShift[l], state.eMarks[l]);
      const first = at(startLine);
      if (!first.startsWith("$$")) return false;
      if (silent) return true;
      const rest = first.slice(2).trimEnd();
      let line = startLine;
      const body: string[] = [];
      if (rest.endsWith("$$")) body.push(rest.slice(0, -2));
      else {
        body.push(rest);
        for (line++; line < endLine && state.sCount[line] >= state.blkIndent; line++) {
          const s = at(line).trimEnd();
          if (s.endsWith("$$")) {
            body.push(s.slice(0, -2));
            break;
          }
          body.push(s);
        }
      }
      state.line = Math.min(line + 1, endLine);
      const t = state.push("math_block", "math", 0);
      t.block = true;
      t.content = body.join("\n").trim();
      t.map = [startLine, state.line];
      return true;
    },
    { alt: ["paragraph", "reference", "blockquote", "list"] },
  );
}

function useLazy<T>(load: (() => Promise<T>) | null, deps: unknown[]): T | undefined {
  const [out, setOut] = useState<T>();
  useEffect(() => {
    setOut(undefined);
    if (!load) return;
    let live = true;
    load().then((v) => live && setOut(v), () => {});
    return () => void (live = false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
  return out;
}

function Code({ lang, value }: { lang: string; value: string }) {
  const lines = value.split("\n").map((l) => ({ note: CODE_NOTE.exec(l)?.[1], text: l.replace(CODE_NOTE, "") }));
  return lines.some((l) => l.note) ? <NotedCode lang={lang} lines={lines} /> : <PlainCode lang={lang} value={value} />;
}

// [!code ++], [!code --] and [!code highlight] mark whole lines; each line is highlighted on its own.
function NotedCode({ lang, lines }: { lang: string; lines: { note?: string; text: string }[] }) {
  const key = lines.map((l) => l.text).join("\n");
  const trees = useLazy(lang && key.length <= MAX_HIGHLIGHT ? () => import("./highlight").then((h) => lines.map((l) => h.highlight(lang, l.text))) : null, [lang, key]);
  return (
    <pre className="md-noted">
      <code className={trees ? "hljs" : undefined}>
        {lines.map((l, i) => {
          const Line = l.note === "++" ? "ins" : l.note === "--" ? "del" : l.note ? "mark" : "span";
          return <Line key={i} className="md-line">{trees?.[i] ?? l.text}{i < lines.length - 1 && "\n"}</Line>;
        })}
      </code>
    </pre>
  );
}

function PlainCode({ lang, value }: { lang: string; value: string }) {
  const tree = useLazy(lang && value.length <= MAX_HIGHLIGHT ? () => import("./highlight").then((h) => h.highlight(lang, value)) : null, [lang, value]);
  return (
    <pre>
      <code className={tree ? "hljs" : undefined}>{tree ?? value}</code>
    </pre>
  );
}

function TeX({ tex, display = false }: { tex: string; display?: boolean }) {
  const out = useLazy(tex.length <= MAX_TEX ? () => import("./math").then((m) => m.mathml(tex, display)) : null, [tex, display]);
  if (out) return display ? <div className="md-math">{out}</div> : <span className="md-math">{out}</span>;
  return display ? <pre className="md-math-source"><code>{tex}</code></pre> : <code>{tex}</code>;
}

function Diagram({ code }: { code: string }) {
  const [isDark, setDark] = useState(dark);
  useEffect(() => {
    const refresh = () => setDark(dark());
    const observer = new MutationObserver(refresh);
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
    const media = window.matchMedia?.("(prefers-color-scheme: dark)");
    media?.addEventListener("change", refresh);
    refresh();
    return () => {
      observer.disconnect();
      media?.removeEventListener("change", refresh);
    };
  }, []);
  return <DiagramFrame key={String(isDark) + code} code={code} />;
}

const dark = () => {
  const t = document.documentElement.dataset.theme;
  return t === "dark" || (t !== "light" && !!window.matchMedia?.("(prefers-color-scheme: dark)").matches);
};

// The diagram draws in a sandboxed frame with an opaque origin and a CSP that allows no requests. It gets the source and
// the theme, and answers only with its height or a failure; until it draws, the source is shown.
function DiagramFrame({ code }: { code: string }) {
  const frame = useRef<HTMLIFrameElement>(null);
  const [height, setHeight] = useState(0);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const onMessage = (e: MessageEvent) => {
      const w = frame.current?.contentWindow;
      if (!w || e.source !== w || e.origin !== "null") return;
      const d = e.data as { type?: unknown; height?: unknown } | null;
      if (d?.type === "ready") w.postMessage({ code, dark: dark() }, "*"); // an opaque origin cannot be named
      else if (d?.type === "size" && typeof d.height === "number" && d.height > 0) setHeight(Math.min(Math.ceil(d.height), 3000));
      else if (d?.type === "error") setFailed(true);
    };
    addEventListener("message", onMessage);
    return () => removeEventListener("message", onMessage);
  }, [code]);
  const shown = height > 0 && !failed;
  return (
    <div className="md-diagram">
      {!shown && <pre><code>{code}</code></pre>}
      {failed && <p className="muted small">This diagram could not be drawn, so its source is shown.</p>}
      {!failed && <iframe ref={frame} src="/mermaid.html" sandbox="allow-scripts" title="Diagram" className={shown ? undefined : "pending"} height={shown ? height : 0} />}
    </div>
  );
}
