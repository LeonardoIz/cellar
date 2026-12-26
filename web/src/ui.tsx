import { useCallback, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { flushSync } from "react-dom";
import { ApiError, type Change } from "./api";

export function describe(c: Pick<Change, "action" | "revision" | "undoes" | "removed">) {
  if (c.action === "undo") return c.removed ? `r${c.revision} deleted (undo of r${c.undoes})` : `r${c.revision} undo of r${c.undoes}`;
  return `r${c.revision} ${c.action === "create" ? "created" : c.removed ? "deleted" : "updated"}`;
}

// A shared document and a private note are both a Note: privacy is chosen once, at creation, and shown as a lock.
export const NOUN: Record<string, string> = { document: "note", note: "note", finding: "finding", decision: "decision", handoff: "handoff", skill: "skill" };

export const LABEL: Record<string, string> = { document: "Note", note: "Private note", finding: "Finding", decision: "Decision", handoff: "Handoff", skill: "Skill" };
export const CANVAS: Record<string, string> = { document: "Canvas", note: "Private canvas" };

// quiet: where the place already says the type, only privacy stays visible; assistive tech still hears the rest.
export function TypeTag({ type, format, quiet }: { type: string; format?: string; quiet?: boolean }) {
  return (
    <span className={`tag tag-${type}${quiet && type !== "note" ? " sr-only" : ""}`}>
      {type === "note" && <Icon name="lock" />}
      {(format === "canvas" && CANVAS[type]) || LABEL[type] || type}
    </span>
  );
}

// The one-word operation of a change, for activity rows.
export function operation(c: Pick<Change, "action" | "removed">) {
  return c.removed ? "Deleted" : c.action === "undo" ? "Undone" : c.action === "create" ? "Created" : "Updated";
}

// The title of an entry as it shows now: its heading when it is open, else its name in a list or on the map.
const titleOf = (id?: string) => (id ? [...document.querySelectorAll<HTMLElement>("[data-object], [data-title]")].find((e) => (e.dataset.object === id || e.dataset.title === id) && e.checkVisibility?.()) : undefined);
const MORPH = "entry-title";

// Applies a change inside a View Transition where the browser has one and motion is welcome; otherwise at once.
// entry: the one opened or left, whose title travels between its row and its heading.
// still: the change happens in place, so the page fades instead of rising.
export function animate(update: () => void, { entry, still }: { entry?: string; still?: boolean } = {}) {
  const doc = document as Document & { startViewTransition?: (cb: () => Promise<void> | void) => { ready?: Promise<void>; finished?: Promise<void> } };
  if (!doc.startViewTransition || matchMedia("(prefers-reduced-motion: reduce)").matches) return update();
  const from = titleOf(entry);
  let to: HTMLElement | undefined;
  document.documentElement.toggleAttribute("data-still", !!still);
  from?.style.setProperty("view-transition-name", MORPH);
  const t = doc.startViewTransition(async () => {
    flushSync(update);
    from?.style.removeProperty("view-transition-name");
    // The page holds still while the next one loads, briefly: most answers arrive in time and nothing flashes.
    const loading = () => [...document.querySelectorAll("main [data-loading]")].some((e) => e.checkVisibility?.());
    for (let i = 0; i < 15 && loading(); i++) await new Promise((r) => setTimeout(r, 16));
    if (from) (to = titleOf(entry))?.style.setProperty("view-transition-name", MORPH);
  });
  const done = () => void to?.style.removeProperty("view-transition-name");
  // A quick next navigation skips this animation and rejects `ready`; the update itself still applies.
  t?.ready?.catch(() => {});
  t?.finished?.then(done, done);
}

// The marker of the current option in a row of tabs or modes: it slides there instead of jumping.
export function Indicator() {
  const ref = useRef<HTMLSpanElement>(null);
  const placed = useRef(false);
  const place = useCallback(() => {
    const el = ref.current;
    const on = el?.parentElement?.querySelector<HTMLElement>('[aria-current="page"], [aria-pressed="true"]');
    if (!el || !on?.offsetWidth) return; // hidden: placed once it shows
    el.style.transitionDuration = placed.current ? "" : "0s";
    el.style.transform = `translate(${on.offsetLeft}px, ${on.offsetTop}px)`;
    el.style.width = `${on.offsetWidth}px`;
    el.style.height = `${on.offsetHeight}px`;
    placed.current = true;
  }, []);
  useLayoutEffect(place);
  useEffect(() => void document.fonts?.ready.then(place), [place]); // the options take their width from the typeface
  useEffect(() => {
    if (typeof ResizeObserver === "undefined" || !ref.current?.parentElement) return;
    const ro = new ResizeObserver(place); // also when a hidden page shows again
    ro.observe(ref.current.parentElement);
    return () => ro.disconnect();
  }, [place]);
  return <span ref={ref} className="indicator" aria-hidden="true" />;
}

const ICONS = {
  search: <><circle cx="7" cy="7" r="5" /><path d="m11 11 3 3" /></>,
  add: <path d="M8 3v10M3 8h10" />,
  minus: <path d="M3 8h10" />,
  moon: <path d="M13.8 9.2A6 6 0 0 1 6.7 2a6.1 6.1 0 1 0 7.1 7.2Z" />,
  sun: <><circle cx="8" cy="8" r="3" /><path d="M8 1v1m0 12v1M1 8h1m12 0h1M3 3l1 1m8 8 1 1M3 13l1-1m8-8 1-1" /></>,
  system: <><circle cx="8" cy="8" r="6" /><path className="solid" d="M8 2a6 6 0 0 0 0 12Z" /></>,
  back: <path d="M13 8H3M7.5 3.5 3 8l4.5 4.5" />,
  lock: <><rect x="3" y="7" width="10" height="7" rx="1.5" /><path d="M5 7V5a3 3 0 0 1 6 0v2" /></>,
  edit: <path d="m2 14 3.5-.8L14 4.5 11.5 2 3 10.5Z M10 3.5 12.5 6" />,
  chevron: <path d="m4 6 4 4 4-4" />,
  star: <path d="m8 2 1.8 3.8 4.2.5-3.1 2.9.8 4.1L8 11.3l-3.7 2 .8-4.1L2 6.3l4.2-.5Z" />,
  expand: <path d="M2.5 6V2.5H6M10 2.5h3.5V6M13.5 10v3.5H10M6 13.5H2.5V10" />,
  settings: <><circle cx="10.5" cy="4.5" r="2" /><circle cx="5.5" cy="11.5" r="2" /><path d="M1.5 4.5h7M12.5 4.5h2M1.5 11.5h2M7.5 11.5h7" /></>,
  finding: <path d="M5.5 10.8a4.5 4.5 0 1 1 5 0v1.4h-5ZM6.5 14.5h3" />,
  handoff: <path d="M3 14.5v-12M3 3h9l-2 3 2 3H3" />,
  skill: <path d="M9.2 1.8 3.5 9H8l-1.2 5.2L12.5 7H8Z" />,
  folder: <path d="M1.8 12.8V3.2h4.4l1.5 1.7h6.5v7.9Z" />,
  image: <><rect x="1.8" y="2.8" width="12.4" height="10.4" rx="1.2" /><circle cx="5.4" cy="6.2" r="1.1" /><path d="m2.5 12 3.8-3.6 2.3 2.1 2.2-2 3 2.9" /></>,
  media: <><rect x="1.8" y="2.8" width="12.4" height="10.4" rx="1.2" /><path d="m6.6 5.8 3.6 2.2-3.6 2.2Z" /></>,
  doc: <path d="M4 1.8h5l3 3v9.4H4ZM9 1.8v3h3M6 8h4M6 10.7h4" />,
  canvas: <><circle cx="3.5" cy="8" r="1.6" /><circle cx="12.5" cy="3.5" r="1.6" /><circle cx="12.5" cy="12.5" r="1.6" /><path d="M5 7.2 11 4.3M5 8.8l6 2.9" /></>,
  memory: <path d="M8 3v10M8 3.2A2.4 2.4 0 0 0 4.2 4.4 2.4 2.4 0 0 0 2.7 8.5 2.4 2.4 0 0 0 5 12.7 2 2 0 0 0 8 13m0-9.8a2.4 2.4 0 0 1 3.8 1.2 2.4 2.4 0 0 1 1.5 4.1 2.4 2.4 0 0 1-2.3 4.2A2 2 0 0 1 8 13" />,
  box: <path d="M8 1.8 14 5v6.2l-6 3.2-6-3.2V5Zm-6 3.2 6 3.2L14 5M8 8.2v6.2" />,
  activity: <path d="M1.5 8h2.8l2-5 3.4 10 2-5h2.8" />,
  check: <path d="m3 8.5 3 3 7-7" />,
  trash: <path d="M2.5 4.2h11M6 4V2.3h4V4M4 4.2l.7 9.5h6.6l.7-9.5M6.7 7v4M9.3 7v4" />,
  user: <><circle cx="8" cy="5.5" r="2.8" /><path d="M2.5 14a5.5 5.5 0 0 1 11 0" /></>,
  file: <path d="M4 1.8h5l3 3v9.4H4ZM9 1.8v3h3" />,
  // Markdown formatting and reading
  heading: <path d="M3 3v10M9 3v10M3 8h6M11.5 7.5 13.5 6v7" />,
  bold: <path d="M4.5 2.8h4.2a2.6 2.6 0 0 1 0 5.2H4.5ZM4.5 8h5a2.6 2.6 0 0 1 0 5.2h-5Z" />,
  italic: <path d="M10 2.8H6.5M9.5 13.2H6M8.8 2.8 7.2 13.2" />,
  strike: <path d="M2.5 8h11M11 4.6c-.5-1.2-1.6-1.8-3-1.8-1.8 0-3 1-3 2.3 0 .8.4 1.4 1.3 1.9M5 11.2c.5 1.2 1.6 2 3.1 2 1.9 0 3.1-1 3.1-2.4 0-.5-.1-.9-.4-1.3" />,
  highlight: <path d="m9.5 2.5 4 4-5.5 5.5H5v-3ZM5 12l-2 2h4M7 5l4 4" />,
  code: <path d="M5.5 4.5 2 8l3.5 3.5M10.5 4.5 14 8l-3.5 3.5" />,
  link: <path d="M7 9a2.7 2.7 0 0 0 3.8 0l2.4-2.4a2.7 2.7 0 0 0-3.8-3.8L8.6 3.6M9 7a2.7 2.7 0 0 0-3.8 0L2.8 9.4a2.7 2.7 0 0 0 3.8 3.8l.8-.8" />,
  task: <><rect x="2" y="2.5" width="4.5" height="4.5" rx="1" /><path d="m2.8 11.2 1.2 1.2 2.2-2.4M9 4.8h5M9 11.2h5" /></>,
  collapse: <path d="m5 6 3-3 3 3M5 10l3 3 3-3" />,
  eye: <><path d="M1.5 8S4 3.5 8 3.5 14.5 8 14.5 8 12 12.5 8 12.5 1.5 8 1.5 8Z" /><circle cx="8" cy="8" r="2" /></>,
  book: <path d="M8 4.2C6.6 3 4.5 2.7 2 2.9v9.6c2.5-.2 4.6.1 6 1.3 1.4-1.2 3.5-1.5 6-1.3V2.9c-2.5-.2-4.6.1-6 1.3Zm0 0v9.6" />,
  attach: <path d="m13 7.5-5.3 5.3a3.2 3.2 0 0 1-4.5-4.5l5.6-5.6a2.1 2.1 0 0 1 3 3l-5.6 5.6a1 1 0 0 1-1.5-1.5L9.9 4.6" />,
  upload: <path d="M8 11V2.5M4.5 6 8 2.5 11.5 6M2.5 10.5v3h11v-3" />,
  download: <path d="M8 2.5V11M4.5 7.5 8 11l3.5-3.5M2.5 13.5h11" />,
  grid: <><rect x="2" y="2" width="5" height="5" rx="1" /><rect x="9" y="2" width="5" height="5" rx="1" /><rect x="2" y="9" width="5" height="5" rx="1" /><rect x="9" y="9" width="5" height="5" rx="1" /></>,
  rows: <path d="M2.5 4h11M2.5 8h11M2.5 12h11" />,
  list: <path d="M5.5 4h8M5.5 8h8M5.5 12h8M2.5 4h.01M2.5 8h.01M2.5 12h.01" />,
};
export type IconName = keyof typeof ICONS;

// The quiet icon that leads a row, by entry type and format.
export function typeIcon(type: string, format?: string): IconName {
  return format === "canvas" ? "canvas" : type === "decision" ? "check" : type === "finding" ? "finding" : type === "handoff" ? "handoff" : type === "skill" ? "skill" : type === "context" ? "book" : "doc";
}

export function Icon({ name }: { name: IconName }) {
  return <svg className="icon" aria-hidden="true" viewBox="0 0 16 16">{ICONS[name]}</svg>;
}

// What a skill is for: agents see it beside the name and choose by it.
export function WhenToUse({ text }: { text?: string }) {
  return (
    <dl className="facts">
      <dt>When to use it</dt>
      <dd>{text}</dd>
    </dl>
  );
}

export const MAX_DESCRIPTION = 1000;
export const descriptionProblem = (text: string) =>
  !text.trim() ? "Say when to use it: agents choose a skill by this text." : [...text].length > MAX_DESCRIPTION ? `Use at most ${MAX_DESCRIPTION} characters.` : "";
export const PAGES_HELP = "A heading with a single # after the start opens a reference page: agents see its name and read it only when they need it.";

// The Cellar mark: a bottle rack whose first place is a C. public/favicon.svg and the artifact origin's page repeat it.
export function Logo() {
  return (
    <svg className="logo" aria-hidden="true" viewBox="0 0 24 24">
      <rect width="24" height="24" rx="6" />
      <path d="M9.5 6.1a2.4 2.4 0 1 0 0 3.6" />
      <path className="full" d="M12.7 7.9a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0M4.5 16.1a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0M12.7 16.1a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0" />
    </svg>
  );
}

// A piece of an entry's source as one plain line: Markdown's marks say nothing out of place.
export const plainLine = (s: string) =>
  s
    .replace(/!?\[([^\]]*)\]\([^)\s]*\)?/g, "$1")
    .replace(/(^|\s)(#{1,6}|[-*+>]|\||:?-{3,}:?|`{3,}\S*)(?=\s|$)/g, " ")
    .replace(/\*\*|`/g, "")
    .replace(/\s+/g, " ")
    .trim();

export function slugify(name: string) {
  return name.normalize("NFKD").replace(/[\u0300-\u036f]/g, "").toLowerCase().replace(/[^a-z0-9]+/g, "-").slice(0, 64).replace(/^-+|-+$/g, "");
}

// "+ New" and what it can create here.
export function NewMenu({ items }: { items: { label: string; hint: string; icon: IconName; onNew: () => void }[] }) {
  const [open, setOpen] = useState(false);
  const toggle = useRef<HTMLButtonElement>(null);
  const first = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (open) first.current?.focus();
  }, [open]);
  return (
    <div
      className="new-menu"
      onKeyDown={(e) => open && e.key === "Escape" && (e.preventDefault(), setOpen(false), toggle.current?.focus())}
      onBlur={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setOpen(false)}
    >
      <button ref={toggle} aria-expanded={open} aria-controls="new-menu-list" onClick={() => setOpen(!open)}>
        <Icon name="add" />
        New
      </button>
      {open && (
        <ul id="new-menu-list" className="menu" aria-label="New">
          {items.map((x, i) => (
            <li key={x.label}>
              <button ref={i ? undefined : first} onClick={() => (setOpen(false), x.onNew())}>
                <Icon name={x.icon} />
                {x.label} <small className="muted">{x.hint}</small>
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// One step back in the single-view layout, named after where it leads.
export function Back({ label, onClick, disabled }: { label: string; onClick: () => void; disabled?: boolean }) {
  return (
    <div className="back">
      <button type="button" className="link" onClick={onClick} disabled={disabled} title={label}>
        <Icon name="back" />
        <span className="cut">{label}</span>
      </button>
    </div>
  );
}

export type Load<T> = { data: T | null; error: unknown; loading: boolean; reload: () => void };

// keepOnChange: keep showing the previous data while changed dependencies load, not only on reload.
export function useLoad<T>(fn: () => Promise<T>, deps: unknown[], keepOnChange = false): Load<T> {
  const [state, setState] = useState<{ data: T | null; error: unknown; loading: boolean }>({ data: null, error: null, loading: true });
  const [tick, setTick] = useState(0);
  const fnRef = useRef(fn);
  fnRef.current = fn;
  const lastTick = useRef(tick);
  useEffect(() => {
    let live = true;
    const keep = keepOnChange || lastTick.current !== tick; // a reload keeps showing the previous data while it loads
    lastTick.current = tick;
    setState((s) => ({ data: keep ? s.data : null, loading: true, error: null }));
    fnRef.current().then(
      (data) => live && setState({ data, error: null, loading: false }),
      (error) => live && setState((s) => ({ data: s.data, error, loading: false })),
    );
    return () => {
      live = false;
    };
  }, [...deps, tick]);
  return { ...state, reload: useCallback(() => setTick((t) => t + 1), []) };
}

// Reloads when refresh changes, but not on mount: the first load already ran.
export function useRefresh(refresh: number, reload: () => void) {
  const initial = useRef(refresh);
  useEffect(() => {
    if (refresh !== initial.current) reload();
  }, [refresh, reload]);
}

// Asks before the page is left while on.
export function useUnsavedWarning(on: boolean) {
  useEffect(() => {
    if (!on) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [on]);
}

// False once the component is gone, so a late answer can be dropped.
export function useMounted() {
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true; // StrictMode runs cleanup then setup again on the same refs
    return () => void (mounted.current = false);
  }, []);
  return mounted;
}

export function Loaded<T>({ state, what, empty, children }: { state: Load<T>; what: string; empty?: string; children: (d: T) => ReactNode }) {
  if (state.error) {
    return (
      <div role="alert" className="error-box">
        <p>Could not load {what}: {message(state.error)}</p>
        <button className="secondary small" onClick={state.reload}>Try again</button>
      </div>
    );
  }
  if (state.data === null) return state.loading ? <p className="muted loading" role="status" data-loading>Loading {what}…</p> : null;
  if (empty && Array.isArray(state.data) && state.data.length === 0) return <p className="muted empty">{empty}</p>;
  return <>{children(state.data)}</>;
}

// Mirrors the server's 1 to 200 characters without control characters for names and titles.
export function textProblem(value: string, what: string) {
  if (!value) return `Enter ${what}.`;
  if ([...value].length > 200) return "Use at most 200 characters.";
  if (/[\u0000-\u001f\u007f]/.test(value)) return "Remove control characters.";
  return "";
}

export function message(err: unknown) {
  return err instanceof Error ? err.message : String(err);
}

export const dayFormat = new Intl.DateTimeFormat("en", { weekday: "short", day: "numeric", month: "long", year: "numeric" });
export const timeFormat = new Intl.DateTimeFormat("en", { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
const shortDay = new Intl.DateTimeFormat("en", { day: "numeric", month: "short" });
const shortYear = new Intl.DateTimeFormat("en", { day: "numeric", month: "short", year: "numeric" });
// "Today", "Yesterday" or nothing.
export function nearDay(d: Date) {
  const now = new Date();
  if (d.toDateString() === now.toDateString()) return "Today";
  return d.toDateString() === new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1).toDateString() ? "Yesterday" : "";
}

// The note above an earlier revision, with the actions on it. restore saves it as a new revision and is absent
// when that is not offered. Nothing is lost by restoring, so it does not ask first.
export function EarlierRevision({ current, restore, onRestored, onLatest, children }: {
  current: number;
  restore?: () => Promise<number>;
  onRestored: (revision: number) => void;
  onLatest: (current?: number) => void; // after a conflict
  children?: ReactNode;
}) {
  const [state, setState] = useState<{ step: "idle" | "busy" } | { step: "conflict"; text: string; current?: number } | { step: "error"; text: string }>({ step: "idle" });
  const mounted = useMounted();
  async function run() {
    setState({ step: "busy" });
    try {
      const n = await restore!();
      if (!mounted.current) return; // the owner moved on; the live stream refreshes the lists
      setState({ step: "idle" });
      onRestored(n);
    } catch (err) {
      if (!mounted.current) return;
      if (err instanceof ApiError && err.status === 409) setState({ step: "conflict", text: err.message.replace(/^conflict: /, ""), current: err.currentRevision });
      else setState({ step: "error", text: message(err) });
    }
  }
  return (
    <>
      <div className="note row spread">
        <p>Earlier revision. The current revision is r{current}.</p>
        <span className="row">
          {restore && <button className="secondary small" disabled={state.step === "busy"} onClick={() => void run()}>{state.step === "busy" ? "Restoring…" : "Restore this revision"}</button>}
          {children}
        </span>
      </div>
      {state.step === "conflict" && (
        <div role="alert" className="error-box">
          <p>Another change came first ({state.text}). Review the latest revision before restoring.</p>
          <button className="secondary small" onClick={() => (setState({ step: "idle" }), onLatest(state.current))}>Load latest revision</button>
        </div>
      )}
      {state.step === "error" && <p role="alert" className="error">Restore failed: {state.text}</p>}
    </>
  );
}

// Brief dates for list rows: the time today, then Yesterday, the day this year and the full date before. The title
// carries the exact time.
export function When({ at }: { at: string }) {
  const d = new Date(at);
  const now = new Date();
  const near = nearDay(d);
  const text = near === "Today" ? timeFormat.format(d) : near || (d.getFullYear() === now.getFullYear() ? shortDay : shortYear).format(d);
  return <time dateTime={at} title={dateTimeFormat.format(d)}>{text}</time>;
}

export const dateTimeFormat = new Intl.DateTimeFormat("en", { dateStyle: "medium", timeStyle: "short", hourCycle: "h23" });
