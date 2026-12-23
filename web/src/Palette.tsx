import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { p, type Api, type Artifact, type Change, type Overview, type OverviewNode, type SearchHit } from "./api";
import { kindLabel } from "./graph";
import { usePrefs } from "./prefs";
import { Icon, useLoad, plainLine } from "./ui";

export type Command = { id: string; label: string; group: string; keywords?: string; hint?: string; detail?: string; run: () => void };

type Props = {
  api: Api;
  owner: string;
  place?: string; // the open project's name
  live: boolean; // searching reaches this server only: the text is searched while typing, not just titles
  projectId: string; // "" outside a project: then everything recent, wherever it lives, is offered
  commands: Command[];
  projectName: (id: string) => string;
  onOpenNode: (n: OverviewNode) => void;
  onOpenEntry: (c: Pick<Change, "object_id" | "revision">) => void;
  onOpenArtifact: (id: string) => void;
  onSearch?: (query: string) => void; // full-text search of the open project: only when chosen, never while typing
  onClose: (refocus: boolean) => void;
};

const PER_GROUP = 12;
const flagged = (hint: string, historical?: boolean) => (historical ? `${hint}, historical` : hint);
const TYPE: Record<string, string> = { document: "Note", note: "Private note", finding: "Finding", decision: "Decision", handoff: "Handoff", skill: "Skill" };

// The one search. It lists what this project already shows the owner and filters it here as they type; the lists load
// once per opening. The text of entries is searched too while that stays on this server. With an embedding provider
// active, which receives every search, nothing typed is sent until the owner asks for it.
export function Palette({ api, owner, place, live, projectId, commands, projectName, onOpenNode, onOpenEntry, onOpenArtifact, onSearch, onClose }: Props) {
  const [q, setQ] = useState("");
  const [active, setActive] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const list = useRef<HTMLUListElement>(null);
  const [prefs] = usePrefs(owner, projectId);
  const objects = useLoad(() => (projectId ? api<{ objects: Change[] }>(p(projectId, "/objects")).then((r) => r.objects) : Promise.resolve([])), [api, projectId]);
  const files = useLoad(() => (projectId ? api<{ artifacts: Artifact[] }>(p(projectId, "/artifacts")).then((r) => r.artifacts) : Promise.resolve([])), [api, projectId]);
  const nodes = useLoad(() => (projectId ? Promise.resolve([]) : api<Overview>("/overview?limit=500").then((r) => r.nodes ?? [])), [api, projectId]);
  useEffect(() => input.current?.focus(), []);

  const text = q.trim();
  const [hits, setHits] = useState<SearchHit[]>([]);
  useEffect(() => {
    setHits([]);
    if (!live || !projectId || !/[\p{L}\p{N}]{2}/u.test(text)) return;
    let current = true;
    const t = setTimeout(() => api<{ results: SearchHit[]; partial?: boolean }>(p(projectId, `/search?q=${encodeURIComponent(text)}&limit=8`)).then((r) => current && setHits(r.partial ? [] : r.results), () => {}), 180);
    return () => ((current = false), clearTimeout(t));
  }, [api, live, projectId, text]);

  const entries = useMemo(() => {
    const out: Command[] = [];
    for (const c of objects.data ?? [])
      if (!c.removed)
        out.push({ id: `o:${c.object_id}`, label: c.title, group: "Documents and memory", hint: flagged(c.format === "canvas" ? (c.type === "note" ? "Private canvas" : "Canvas") : (TYPE[c.type] ?? c.type), c.historical), run: () => onOpenEntry(c) });
    for (const a of files.data ?? []) out.push({ id: `a:${a.id}`, label: a.filename, group: "Artifacts", hint: a.declared_media_type, run: () => onOpenArtifact(a.id) });
    for (const n of nodes.data ?? [])
      out.push({ id: `n:${n.id}`, label: n.title, group: "Everywhere", hint: flagged(`${n.kind === "global" ? "Global" : projectName(n.project_id!)}, ${kindLabel(n)}`, n.historical), run: () => onOpenNode(n) });
    return out;
  }, [objects.data, files.data, nodes.data, projectName, onOpenNode, onOpenEntry, onOpenArtifact]);

  const f = q.trim().toLowerCase();
  const shown = useMemo(() => {
    if (!f) {
      if (!projectId) return [...entries.slice(0, 5).map((e) => ({ ...e, group: "Recent" })), ...commands];
      const byId = new Map(entries.map((e) => [e.id, e]));
      const recent = prefs.recent.flatMap((id) => (byId.has(id) ? [{ ...byId.get(id)!, id: `r:${id}`, group: "Recent" }] : []));
      return [...recent, ...commands];
    }
    const match = (c: Command) => `${c.label} ${c.keywords ?? ""}`.toLowerCase().includes(f);
    const groups = new Map<string, Command[]>();
    for (const c of [...entries, ...commands].filter(match)) {
      const g = groups.get(c.group) ?? [];
      if (g.length < PER_GROUP) groups.set(c.group, [...g, c]);
    }
    const listed = new Set([...groups.values()].flat().map((c) => c.id));
    const inside = hits.filter((h) => !listed.has(`o:${h.object_id}`)).map((h): Command => ({
      id: `h:${h.object_id}`,
      label: h.title,
      group: "In the text",
      hint: flagged(TYPE[h.type] ?? h.type, h.historical),
      detail: plainLine(h.snippet),
      run: () => onOpenEntry(h),
    }));
    const search: Command[] = onSearch && /[\p{L}\p{N}]/u.test(text) ? [{ id: "search", label: `Search the text for “${text}”`, group: "Search", run: () => onSearch(text) }] : [];
    return [...[...groups.values()].flat(), ...inside, ...search];
  }, [f, text, entries, hits, commands, prefs.recent, onSearch, onOpenEntry]);
  const current = Math.min(active, shown.length - 1);

  useEffect(() => setActive(0), [f]);
  // void: newer browsers return a Promise from scrollIntoView, which React would call as the effect's cleanup.
  useEffect(() => void list.current?.querySelector('[aria-selected="true"]')?.scrollIntoView?.({ block: "nearest" }), [current]);

  const run = (c: Command) => (onClose(false), c.run());

  function onKey(e: KeyboardEvent) {
    const move = (n: number) => (e.preventDefault(), shown.length && setActive((current + n + shown.length) % shown.length));
    if (e.key === "ArrowDown") move(1);
    else if (e.key === "ArrowUp") move(-1);
    else if (e.key === "Home" && shown.length) (e.preventDefault(), setActive(0));
    else if (e.key === "End" && shown.length) (e.preventDefault(), setActive(shown.length - 1));
    else if (e.key === "Enter" && shown[current]) (e.preventDefault(), run(shown[current]));
    else if (e.key === "Escape") (e.preventDefault(), e.stopPropagation(), onClose(true));
    else if (e.key === "Tab") e.preventDefault(); // the field is the only stop: the list is reached with the arrows
  }

  const loading = objects.loading || files.loading || nodes.loading;
  const failed = !!(objects.error || files.error || nodes.error);
  return (
    <div className="palette-backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose(true)}>
      <div className="palette" role="dialog" aria-modal="true" aria-label="Search and commands" onKeyDown={onKey}>
        <div className="palette-field">
          <Icon name="search" />
          <input
            ref={input}
            role="combobox"
            aria-label="Search"
            aria-expanded="true"
            aria-controls="palette-list"
            aria-autocomplete="list"
            aria-activedescendant={shown[current] ? `palette-${shown[current].id}` : undefined}
            placeholder={place ? `Search ${place}, or type a command` : "Search every project, or type a command"}
            autoComplete="off"
            spellCheck={false}
            maxLength={200}
            value={q}
            onChange={(e) => setQ(e.target.value)}
          />
          <kbd className="muted small">Esc</kbd>
        </div>
        <ul id="palette-list" ref={list} role="listbox" aria-label="Results">
          {shown.map((c, i) => (
            <li
              key={c.id}
              id={`palette-${c.id}`}
              role="option"
              aria-selected={i === current}
              data-group={i === 0 || shown[i - 1].group !== c.group ? c.group : undefined}
              onMouseDown={(e) => e.preventDefault()} // focus stays in the field
              onMouseMove={() => i !== current && setActive(i)}
              onClick={() => run(c)}
            >
              <span className="palette-label"><span className="clamp">{c.label}</span>{c.detail && <small className="muted cut">{c.detail}</small>}</span>
              {c.hint && <small className="muted cut">{c.hint}</small>}
            </li>
          ))}
        </ul>
        <p className="palette-foot muted small" aria-live="polite">
          {!shown.length ? (loading ? "Loading titles…" : `Nothing matches “${q.trim()}”.`) : failed ? "Some titles could not be loaded." : "↑ ↓ to move, Enter to open"}
        </p>
      </div>
    </div>
  );
}
