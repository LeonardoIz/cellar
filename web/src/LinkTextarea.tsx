import { useLayoutEffect, useRef, useState, type KeyboardEvent, type TextareaHTMLAttributes } from "react";
import { p, type Api, type Change } from "./api";
import { TypeTag, useLoad } from "./ui";

type Props = Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, "value" | "onChange"> & {
  api: Api;
  projectId: string;
  sourceType: string; // only private notes may link private notes, as references require
  selfId?: string;
  value: string;
  onValue: (v: string) => void;
  onLink: (c: Change) => void; // the chosen entry, to pin as a reference
};

const OPEN = /\[\[([^[\]|\n]{0,100})$/; // typing | after a title starts a label: [[Title|label]]
const LIMIT = 8;

// The Markdown body. Typing [[ suggests this project's entries by title, filtered here as the owner types; choosing one
// writes [[Title]] and pins its current revision. The list loads once per suggestion, only from Cellar.
export function LinkTextarea({ api, projectId, sourceType, selfId, value, onValue, onLink, ...rest }: Props) {
  const ref = useRef<HTMLTextAreaElement>(null);
  const [q, setQ] = useState<string | null>(null);
  const [active, setActive] = useState(0);
  const caret = useRef<number | null>(null);
  const open = q !== null;
  const objects = useLoad(() => (open ? api<{ objects: Change[] }>(p(projectId, "/objects")).then((r) => r.objects) : Promise.resolve(null)), [api, projectId, open]);
  const f = (q ?? "").trim().toLowerCase();
  const options = (objects.data ?? [])
    .filter((c) => !c.removed && c.object_id !== selfId && (sourceType === "note" || c.type !== "note") && !/[[\]]/.test(c.title) && c.title.toLowerCase().includes(f))
    .slice(0, LIMIT);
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

  function choose(c: Change) {
    const el = ref.current!;
    const end = el.selectionStart;
    const start = end - (q ?? "").length - 2;
    const link = `[[${c.title}]]`;
    caret.current = start + link.length;
    onValue(value.slice(0, start) + link + value.slice(end));
    onLink(c);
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
        aria-activedescendant={open && options[current] ? `link-${options[current].object_id}` : undefined}
        onChange={(e) => (onValue(e.target.value), detect(e.target, e.target.value))}
        onClick={(e) => detect(e.currentTarget)}
        onKeyDown={onKeyDown}
        onBlur={() => setQ(null)}
      />
      {open && (
        <div className="link-options">
          <ul id="link-options" role="listbox" aria-label="Link to an entry">
            {options.map((c, i) => (
              <li
                key={c.object_id}
                id={`link-${c.object_id}`}
                role="option"
                aria-selected={i === current}
                onMouseDown={(e) => (e.preventDefault(), choose(c))}
              >
                <span>{c.title}</span>
                <TypeTag type={c.type} format={c.format} />
              </li>
            ))}
          </ul>
          <p className="muted small" aria-live="polite">
            {objects.loading && !objects.data ? "Loading entries…" : objects.error ? "Could not load entries." : options.length ? "Enter to link and pin, Esc to close." : `No entry matches.${sourceType === "note" ? "" : " Private notes cannot be linked from here."}`}
          </p>
        </div>
      )}
    </div>
  );
}
