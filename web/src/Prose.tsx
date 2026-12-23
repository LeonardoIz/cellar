import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode, type Ref, type RefObject, type TextareaHTMLAttributes } from "react";
import { frontmatter, Markdown } from "./markdown";
import { Attachment, attachmentMarkdown, useAttach, type AttachTarget } from "./media";
import { animate, Icon, Indicator, type IconName } from "./ui";

// Writing and reading Markdown: the Edit/Read switch, the formatting toolbar with its shortcuts, the outline of a long
// text and its reading time. Shared by project entries and global memory.

const mod = (e: { ctrlKey: boolean; metaKey: boolean; altKey: boolean }) => (e.ctrlKey || e.metaKey) && !e.altKey;
const MAC = typeof navigator !== "undefined" && /Mac|iP(hone|ad)/.test(navigator.platform);
const keyName = (k: string) => (MAC ? `⌘${k.toUpperCase()}` : `Ctrl+${k.toUpperCase()}`);

// Edit and Read of one entry. editLabel names the entry for assistive tech ("Edit note"); the button shows "Edit".
export function Modes({ mode, onEdit, onRead, editLabel = "Edit", readTitle }: { mode: "edit" | "read"; onEdit: () => void; onRead: () => void; editLabel?: string; readTitle?: string }) {
  return (
    <div className="modes" role="group" aria-label="View">
      <Indicator />
      <button type="button" className="link" aria-pressed={mode === "edit"} aria-label={editLabel} onClick={onEdit}>
        <Icon name="edit" />
        Edit
      </button>
      <button type="button" className="link" aria-pressed={mode === "read"} title={readTitle} onClick={onRead}>
        <Icon name="book" />
        Read
      </button>
    </div>
  );
}

// Ctrl/Cmd+S anywhere in an editor form saves it, through the form's own validation and submit.
export function saveShortcut(e: KeyboardEvent<HTMLFormElement>) {
  if (!mod(e) || e.shiftKey || e.key.toLowerCase() !== "s") return;
  e.preventDefault();
  e.currentTarget.requestSubmit();
}

// A title that wraps instead of scrolling sideways; it stays one line of text, so Enter saves nothing and adds nothing.
export function TitleField({ onValue, ...rest }: { ref?: Ref<HTMLTextAreaElement>; value: string; onValue: (v: string) => void } & Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, "value" | "onChange">) {
  return (
    <textarea
      rows={1}
      maxLength={200}
      autoComplete="off"
      {...rest}
      className="title-field"
      onKeyDown={(e) => e.key === "Enter" && e.preventDefault()}
      onChange={(e) => onValue(e.target.value.replace(/[\r\n]+/g, " "))}
    />
  );
}

export function WritingHelp({ id, children }: { id: string; children?: ReactNode }) {
  return (
    <p id={id} className="hint writing-help">
      {children} Headings become sections agents can cite. {keyName("s")} saves.
    </p>
  );
}

const words = (s: string) => s.split(/\s+/).filter(Boolean).length;
export const readingTime = (text: string) => `${Math.max(1, Math.ceil(words(frontmatter(text).body) / 220))} min read`;

type Format = { label: string; icon: IconName; key?: string } & (
  | { wrap: [string, string]; sample: string; block?: boolean } // around the selection, or around a sample to type over
  | { line: (l: string) => string; sample: string } // on every selected line
);

const FORMATS: Format[] = [
  { label: "Heading", icon: "heading", line: (l) => (/^#{1,5} /.test(l) ? `#${l}` : /^#{6} /.test(l) ? l.replace(/^#+ /, "") : `## ${l}`), sample: "Heading" },
  { label: "Bold", icon: "bold", key: "b", wrap: ["**", "**"], sample: "bold text" },
  { label: "Italic", icon: "italic", key: "i", wrap: ["_", "_"], sample: "italic text" },
  { label: "Strikethrough", icon: "strike", wrap: ["~~", "~~"], sample: "struck text" },
  { label: "Highlight", icon: "highlight", wrap: ["<mark>", "</mark>"], sample: "highlighted text" },
  { label: "Code", icon: "code", key: "e", wrap: ["`", "`"], sample: "code" },
  { label: "Link", icon: "link", wrap: ["[", "](https://)"], sample: "link text" },
  { label: "Task", icon: "task", line: (l) => `- [ ] ${l.replace(/^\s*[-*+] (\[[ xX]\] )?/, "")}`, sample: "Task" },
  { label: "Collapsible", icon: "collapse", wrap: ["<details>\n<summary>Details</summary>\n\n", "\n\n</details>"], sample: "Hidden content", block: true },
];

// Replaces start..end with text and selects from..to, through the browser's editing so Undo works; where that is not
// available (tests, old engines), by setting the value.
function replace(el: HTMLTextAreaElement, onValue: (v: string) => void, start: number, end: number, text: string, from: number, to: number) {
  const want = el.value.slice(0, start) + text + el.value.slice(end);
  el.focus();
  el.setSelectionRange(start, end);
  let done = false;
  try {
    // Only into this field: a hidden one cannot take focus, and the command would type wherever focus is.
    done = document.activeElement === el && document.execCommand?.("insertText", false, text) && el.value === want;
  } catch {
    // not supported: set the value below
  }
  if (!done) {
    el.value = want;
    onValue(want);
  }
  el.setSelectionRange(from, to);
}

function format(el: HTMLTextAreaElement, onValue: (v: string) => void, f: Format) {
  const { selectionStart: a, selectionEnd: b, value } = el;
  const picked = value.slice(a, b);
  if ("line" in f) {
    const start = value.lastIndexOf("\n", a - 1) + 1;
    const end = value.indexOf("\n", b) < 0 ? value.length : value.indexOf("\n", b);
    const lines = value.slice(start, end).split("\n");
    const blank = lines.every((l) => !l.trim());
    const text = blank ? f.line(f.sample) : lines.map((l) => (l.trim() ? f.line(l) : l)).join("\n");
    const from = start + (blank ? text.length - f.sample.length : text.length);
    return replace(el, onValue, start, end, text, from, start + text.length);
  }
  const [before, after] = f.wrap;
  const lead = f.block && a > 0 && value[a - 1] !== "\n" ? "\n\n" : "";
  const trail = f.block && value[b] !== undefined && value[b] !== "\n" ? "\n\n" : "";
  const inner = picked || f.sample;
  const at = a + lead.length + before.length;
  replace(el, onValue, a, b, lead + before + inner + after + trail, at, at + inner.length);
}

// Enter in a list item or quote starts the next one; Enter on an empty item ends the list.
const ITEM = /^([ \t]*)([-*+] \[[ xX]\] |[-*+] |(\d{1,9})([.)]) |> )/;
function continueList(el: HTMLTextAreaElement, onValue: (v: string) => void): boolean {
  const { selectionStart: a, selectionEnd: b, value } = el;
  if (a !== b) return false;
  const start = value.lastIndexOf("\n", a - 1) + 1;
  const m = ITEM.exec(value.slice(start, a));
  if (!m) return false;
  const lineEnd = value.indexOf("\n", a);
  if (value.slice(start, a) === m[0] && !value.slice(a, lineEnd < 0 ? value.length : lineEnd).trim()) {
    replace(el, onValue, start, a, "", start, start);
    return true;
  }
  const next = m[3] ? `${Number(m[3]) + 1}${m[4]} ` : m[2].replace(/\[[xX]\]/, "[ ]");
  const text = `\n${m[1]}${next}`;
  replace(el, onValue, a, a, text, a + text.length, a + text.length);
  return true;
}

// The Markdown body of an editor: a toolbar, the source (children: one textarea) and its preview. The textarea stays
// mounted while the preview shows, so its undo history and the draft survive the switch. With attach, files chosen,
// pasted or dropped become project artifacts after the owner confirms; without it, none are accepted.
export function MarkdownField({ value, onValue, preview, onPreview, disabled, attach, children }: {
  value: string;
  onValue: (v: string) => void;
  preview: boolean;
  onPreview: (on: boolean) => void;
  disabled?: boolean;
  attach?: AttachTarget;
  children: ReactNode;
}) {
  const box = useRef<HTMLDivElement>(null);
  const bar = useRef<HTMLDivElement>(null);
  const [stop, setStop] = useState(0);
  const area = () => box.current?.querySelector("textarea") ?? null;
  const tools = FORMATS.length + (attach ? 1 : 0); // Attach, then the Preview switch, come after the formats
  const current = preview || disabled ? tools : stop;
  // Uploaded files go on their own line after the cursor, so a selection is never replaced.
  const files = useAttach(attach, (a) => {
    const md = attachmentMarkdown(a);
    const el = area();
    if (!el) return;
    const at = el.selectionEnd;
    const text = `${at > 0 && el.value[at - 1] !== "\n" ? "\n" : ""}${md}\n`;
    replace(el, onValue, at, at, text, at + text.length, at + text.length);
  });
  const hasFiles = (t: DataTransfer | null) => !!t && [...t.types].includes("Files");

  function apply(f: Format) {
    const el = area();
    if (el && !el.readOnly) format(el, onValue, f);
  }

  function onKey(e: KeyboardEvent<HTMLDivElement>) {
    const el = area();
    if (e.defaultPrevented || !el || e.target !== el || el.readOnly) return; // the [[ link suggestions handle their own keys
    if (e.key === "Enter" && !e.shiftKey && !mod(e) && !e.nativeEvent.isComposing) {
      if (continueList(el, onValue)) e.preventDefault();
      return;
    }
    const f = mod(e) && !e.shiftKey ? FORMATS.find((x) => x.key === e.key.toLowerCase()) : undefined;
    if (f) {
      e.preventDefault();
      format(el, onValue, f);
    }
  }

  // One tab stop for the toolbar; arrows, Home and End move along it.
  function rove(e: KeyboardEvent<HTMLDivElement>) {
    const list = [...(bar.current?.querySelectorAll<HTMLButtonElement>("button:not(:disabled)") ?? [])];
    const i = list.indexOf(document.activeElement as HTMLButtonElement);
    const to = { ArrowRight: i + 1, ArrowLeft: i - 1, Home: 0, End: list.length - 1 }[e.key];
    if (i < 0 || to === undefined) return;
    e.preventDefault();
    list[(to + list.length) % list.length].focus();
  }

  return (
    <div className="md-field">
      <div ref={bar} className="md-toolbar" role="toolbar" aria-label="Formatting" onKeyDown={rove}>
        {FORMATS.map((f, i) => (
          <button
            key={f.label}
            type="button"
            className="tool"
            aria-label={f.label}
            title={f.key ? `${f.label} (${keyName(f.key)})` : f.label}
            tabIndex={i === current ? 0 : -1}
            disabled={preview || disabled}
            onFocus={() => setStop(i)}
            onMouseDown={(e) => e.preventDefault()} // keep the selection in the text
            onClick={() => apply(f)}
          >
            <Icon name={f.icon} />
          </button>
        ))}
        {attach && (
          <button
            type="button"
            className="tool"
            aria-label="Attach files"
            title="Attach images, audio or video"
            tabIndex={current === FORMATS.length ? 0 : -1}
            disabled={preview || disabled}
            onFocus={() => setStop(FORMATS.length)}
            onClick={files.choose}
          >
            <Icon name="attach" />
          </button>
        )}
        <span className="sep" aria-hidden="true" />
        <button type="button" className="tool preview-switch" aria-pressed={preview} tabIndex={current === tools ? 0 : -1} onFocus={() => setStop(tools)} onClick={() => animate(() => onPreview(!preview), { still: true })}>
          <Icon name="eye" />
          Preview
        </button>
      </div>
      {files.panel}
      <div
        ref={box}
        hidden={preview}
        onKeyDown={onKey}
        // Files are never inserted or uploaded by the browser: they wait for the owner's confirmation, or are refused.
        onPaste={(e) => {
          if (!e.clipboardData.files.length || disabled) return;
          e.preventDefault();
          void files.stage([...e.clipboardData.files]);
        }}
        onDragOver={(e) => hasFiles(e.dataTransfer) && (e.preventDefault(), (e.dataTransfer.dropEffect = "copy"))}
        onDrop={(e) => {
          if (!hasFiles(e.dataTransfer)) return;
          e.preventDefault();
          if (!disabled) void files.stage([...e.dataTransfer.files]);
        }}
      >
        {children}
      </div>
      {preview && (
        <div className="previewtext markdown" role="region" aria-label="Preview">
          {value.trim() ? (
            <Markdown text={value} media={attach && ((src, alt) => <Attachment api={attach.api} projectId={attach.projectId} src={src} alt={alt} />)} />
          ) : (
            <p className="muted">Nothing to preview.</p>
          )}
        </div>
      )}
    </div>
  );
}

// "On this page": the headings of a rendered text, read from the page once it is drawn. Beside the text on wide
// screens, where it follows the scroll; a disclosure above it on narrow ones.
export function Outline({ root, text }: { root: RefObject<HTMLElement | null>; text: string }) {
  const id = useId();
  const [heads, setHeads] = useState<HTMLElement[]>([]);
  const [active, setActive] = useState(0);
  const [open, setOpen] = useState(false);
  useEffect(() => setHeads([...(root.current?.querySelectorAll<HTMLElement>(":scope > h3, :scope > h4, :scope > h5") ?? [])]), [root, text]);
  useEffect(() => {
    if (heads.length < 2) return;
    const track = () => setActive(Math.max(0, heads.filter((h) => h.getBoundingClientRect().top < 140).length - 1));
    track();
    addEventListener("scroll", track, { passive: true });
    return () => removeEventListener("scroll", track);
  }, [heads]);
  if (heads.length < 2) return null;

  function go(h: HTMLElement) {
    setOpen(false);
    h.scrollIntoView?.({ block: "start" });
    h.focus({ preventScroll: true }); // the app routes by the URL hash, so no #fragment links
  }

  return (
    <aside className="outline">
      <nav aria-label="On this page">
        <button type="button" className="link outline-toggle" aria-expanded={open} aria-controls={id} onClick={() => setOpen(!open)}>
          <Icon name="list" />
          On this page
          <Icon name="chevron" />
        </button>
        <p className="kicker outline-title" aria-hidden="true">On this page</p>
        <ol id={id} className={open ? "open" : undefined}>
          {heads.map((h, i) => (
            <li key={i} className={`outline-${h.tagName.toLowerCase()}`}>
              <button type="button" className="link" aria-current={i === active ? "location" : undefined} onClick={() => go(h)}>
                {h.textContent}
              </button>
            </li>
          ))}
        </ol>
      </nav>
    </aside>
  );
}
