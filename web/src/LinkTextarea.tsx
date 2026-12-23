import { useLayoutEffect, useRef, useState, type KeyboardEvent, type TextareaHTMLAttributes } from "react";
import { p, type Api, type Change, type Project } from "./api";
import { TypeTag, useLoad } from "./ui";

type Props = Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, "value" | "onChange"> & {
  api: Api;
  projectId: string;
  sourceType: string; // only private notes may link private notes, as references require
  selfId?: string;
  value: string;
  onValue: (v: string) => void;
  onLink: (c: Change, from?: Project) => void; // the chosen entry, to pin as a reference, and its project when it is another one
};

const OPEN = /\[\[([^[\]|\n]{0,100})$/; // typing | after a title starts a label: [[Title|label]]
const LIMIT = 8;
type Option = { entry: Change; from?: Project } | { entry?: undefined; from: Project }; // without an entry: a project to look in
const optionId = (x: Option) => `link-${x.entry?.object_id ?? x.from!.id}`;

// The Markdown body. Typing [[ suggests this project's entries by title, filtered here as the owner types; choosing one
// writes [[Title]] and pins its current revision. The slug of another project and a colon suggest that project's entries.
// Each list loads once per suggestion, only from Cellar.
export function LinkTextarea({ api, projectId, sourceType, selfId, value, onValue, onLink, ...rest }: Props) {
  const ref = useRef<HTMLTextAreaElement>(null);
  const [q, setQ] = useState<string | null>(null);
  const [active, setActive] = useState(0);
  const caret = useRef<number | null>(null);
  const open = q !== null;
  const objects = useLoad(() => (open ? api<{ objects: Change[] }>(p(projectId, "/objects")).then((r) => r.objects) : Promise.resolve(null)), [api, projectId, open]);
  const projects = useLoad(() => (open ? api<{ projects: Project[] }>("/projects").then((r) => r.projects.filter((x) => x.id !== projectId)) : Promise.resolve(null)), [api, projectId, open]);
  const f = (q ?? "").trim().toLowerCase();
  const [, slug, title] = f.match(/^([a-z0-9-]+):\s*(.*)$/) ?? [];
  const from = slug === undefined ? undefined : projects.data?.find((x) => x.slug === slug);
  const away = useLoad(() => (from ? api<{ objects: Change[] }>(p(from.id, "/objects")).then((r) => ({ id: from.id, objects: r.objects })) : Promise.resolve(null)), [api, from?.id]);
  const matching = (list: Change[] | undefined, text: string) =>
    (list ?? []).filter((c) => !c.removed && c.object_id !== selfId && (sourceType === "note" || c.type !== "note") && !/[[\]]/.test(c.title) && c.title.toLowerCase().includes(text));
  // This project's entries, then those of the project whose slug was typed, then the projects one could go on with.
  const options: Option[] = [
    ...matching(objects.data ?? undefined, f).map((entry): Option => ({ entry })),
    ...(from && away.data?.id === from.id ? matching(away.data.objects, title) : []).map((entry): Option => ({ entry, from })),
  ].slice(0, LIMIT);
  if (f && slug === undefined)
    options.push(...(projects.data ?? []).filter((x) => x.slug.startsWith(f) || x.name.toLowerCase().includes(f)).slice(0, 3).map((x): Option => ({ from: x })));
  const loading = (objects.loading && !objects.data) || (!!from && away.data?.id !== from.id && !away.error);
  const current = Math.min(active, options.length - 1);

  useLayoutEffect(() => {
    if (caret.current === null || !ref.current) return;
    ref.current.setSelectionRange(caret.current, caret.current);
    caret.current = null;
  });

  function detect(el: HTMLTextAreaElement, text = el.value) {
    const m = el.selectionStart === el.selectionEnd ? text.slice(0, el.selectionStart).match(OPEN) : null;
    setQ(m ? m[1] : null);
    setActive(0);
  }

  function choose({ entry, from }: Option) {
    const el = ref.current!;
    const end = el.selectionStart;
    const start = end - (q ?? "").length - 2;
    const link = entry ? `[[${from ? `${from.slug}:` : ""}${entry.title}]]` : `[[${from.slug}:`;
    caret.current = start + link.length;
    onValue(value.slice(0, start) + link + value.slice(end));
    setActive(0);
    if (!entry) return setQ(`${from.slug}:`);
    onLink(entry, from);
    setQ(null);
  }

  function onKeyDown(e: KeyboardEvent<HTMLTextAreaElement>) {
    if (!open) return;
    if (e.key === "Escape") return e.preventDefault(), e.stopPropagation(), setQ(null);
    if (!options.length) return;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      setActive((current + (e.key === "ArrowDown" ? 1 : -1) + options.length) % options.length);
    } else if (e.key === "Enter" || e.key === "Tab") {
      e.preventDefault();
      choose(options[current]);
    }
  }

  return (
    <div className="link-textarea">
      <textarea
        {...rest}
        ref={ref}
        value={value}
        aria-autocomplete="list"
        aria-controls={open ? "link-options" : undefined}
        aria-activedescendant={open && options[current] ? optionId(options[current]) : undefined}
        onChange={(e) => (onValue(e.target.value), detect(e.target, e.target.value))}
        onClick={(e) => detect(e.currentTarget)}
        onKeyDown={onKeyDown}
        onBlur={() => setQ(null)}
      />
      {open && (
        <div className="link-options">
          <ul id="link-options" role="listbox" aria-label="Link to an entry">
            {options.map((x, i) => (
              <li
                key={optionId(x)}
                id={optionId(x)}
                role="option"
                aria-selected={i === current}
                onMouseDown={(e) => (e.preventDefault(), choose(x))}
              >
                <span>{x.entry ? x.entry.title : `${x.from.slug}:`}</span>
                {x.from && <small className="muted">{x.entry ? `in ${x.from.name}` : `Entries of ${x.from.name}`}</small>}
                {x.entry && <TypeTag type={x.entry.type} format={x.entry.format} />}
              </li>
            ))}
          </ul>
          <p className="muted small" aria-live="polite">
            {loading ? "Loading entries…" : objects.error || away.error ? "Could not load entries." : options.length ? "Enter to link and pin, Esc to close." : `No entry matches.${sourceType === "note" ? "" : " Private notes cannot be linked from here."}`}
          </p>
        </div>
      )}
    </div>
  );
}
