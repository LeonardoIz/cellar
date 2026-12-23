import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { p, type Api, type Artifact, type Change, type LogEntry, type SearchHit, type SearchMode } from "./api";
import type { Selection } from "./Detail";
import { deleteEntry, useDeleter, type Deletable, type Deleter } from "./Delete";
import type { EditTarget } from "./Editor";
import { family, fileSize, Icon as ArtIcon, Thumb, Uploader } from "./artifacts";
import { ContextPreview } from "./Memory";
import { OutdatedCitations } from "./Outdated";
import { SemanticToggle, type Semantic } from "./Semantic";
import { MAX_FOLDER, setFolder, toggleFavorite, usePrefs } from "./prefs";
import { Row } from "./Row";
import { kindLabel } from "./graph";
import { animate, dayFormat, Icon, Indicator, nearDay, NewMenu, Loaded, message, operation, TypeTag, typeIcon, useLoad, useRefresh, When, type IconName, plainLine } from "./ui";

export const SECTIONS = [
  ["documents", "Documents"],
  ["memory", "Memory"],
  ["artifacts", "Artifacts"],
  ["activity", "Activity"],
] as const;
export type SectionName = (typeof SECTIONS)[number][0];
const SECTION_ICON: Record<SectionName, IconName> = { documents: "doc", memory: "memory", artifacts: "box", activity: "activity" };

export const DOCS = ["document", "note"];
// Memory keeps what lets any agent resume: where work stands, what was decided and what is known.
const MEMORY = [
  { type: "handoff", title: "Handoffs", noun: "handoff", text: "Where the work stands and the next action, so another agent or device can resume it." },
  { type: "decision", title: "Decisions", noun: "decision", text: "Choices that were made and why. The title states the decision." },
  { type: "finding", title: "Findings", noun: "finding", text: "What the project has established, with the evidence it rests on." },
  { type: "skill", title: "Skills", noun: "skill", text: "Instructions for one kind of task in this project. Agents see the name and when to use it, and read the rest only then." },
] as const;
const SEARCH_LIMIT = 25;

type ListProps = {
  api: Api;
  owner: string; // the owner's ID: favorites and folders are kept per owner and project on this device
  projectId: string;
  current?: string;
  onSelect: (s: Selection) => void;
  onOpenArtifact: (id: string, revision?: number) => void;
  onArtifactsChanged: () => void; // after an upload from here: App refreshes every artifact list
  refresh: number;
  artifactsRefresh: number;
  manual: boolean; // the live stream is down: lists offer a manual refresh
};

type Props = ListProps & {
  title: string;
  elsewhere: number; // changes with any project: a target cited from here may live in another
  section: SectionName;
  onSection: (s: SectionName) => void;
  onNew: (target: EditTarget) => void;
  onDeleted: (gone: Deletable[]) => void;
  semantic: Semantic;
  ask?: { query: string; n: number }; // a search asked for elsewhere (the command palette); n tells repeats apart
  returned: string; // a search of every project to show again: Back came here from one of its results
  hitHref: (h: SearchHit) => string;
  onOpenHit: (h: SearchHit, query: string) => void; // a result of that search in Global or another project
  searchEpoch: number; // bumps when the search mode changes: a shown query is dropped, never resent to a new provider
  onSearchSettings: () => void;
};

// App keys this pane by project, so query, results and every pending response die with a project switch. App only
// hides it while an entry is open, so the section, the search and the results are still there on the way back.
export function ProjectPane(props: Props) {
  const { api, projectId, title, section, onSection, onNew, refresh, semantic, ask, searchEpoch, onSearchSettings, returned } = props;
  const [query, setQuery] = useState(returned);
  const [widened, setWidened] = useState(returned); // the query searched in every project: a new one starts in this project
  const active = semantic.status?.state === "active" ? semantic.status.active : undefined;
  // One request lists every current entry; Documents and Memory filter it here.
  const objects = useLoad(
    () => api<{ objects: Change[] }>(p(projectId, "/objects?excerpt=true")).then((r) => r.objects.sort((a, b) => b.created_at.localeCompare(a.created_at))),
    [api, projectId],
  );
  useRefresh(refresh, objects.reload);

  const clear = () => (setQuery(""), setWidened(""));
  // A new search mode never receives the previous query on its own.
  const epoch = useRef(searchEpoch);
  useEffect(() => {
    if (epoch.current !== searchEpoch) setQuery("");
    epoch.current = searchEpoch;
  }, [searchEpoch]);
  // Another section drops the results shown instead of the previous one.
  const shown = useRef(section);
  useEffect(() => {
    if (shown.current !== section) clear();
    shown.current = section;
  }, [section]);
  // Only a search asked for here: one left from the project shown before says nothing about this one.
  const asked = useRef(ask);
  useEffect(() => {
    if (ask && ask !== asked.current) (setQuery(ask.query), setWidened(""));
    asked.current = ask;
  }, [ask]);

  return (
    <section className="project" aria-labelledby="project-title">
      <div className="top head">
        <h1 id="project-title" tabIndex={-1} title={title}>{title}</h1>
        <NewMenu items={NEW.map(([label, hint, icon, target]) => ({ label, hint, icon, onNew: () => onNew(target) }))} />
      </div>
      <nav className="sections" aria-label="Project sections">
        <Indicator />
        {SECTIONS.map(([s, label]) => (
          <button key={s} className="link" aria-current={section === s ? "page" : undefined} onClick={() => (section === s ? clear() : onSection(s))}>
            <Icon name={SECTION_ICON[s]} />
            {label}
          </button>
        ))}
      </nav>

      {/* Hidden rather than unmounted, so changing section or searching asks nothing again. */}
      <div hidden={!!query || (section !== "documents" && section !== "memory")}>
        <OutdatedCitations api={api} projectId={projectId} refresh={refresh + props.elsewhere} manual={props.manual} onSelect={props.onSelect} />
      </div>

      {query ? (
        <Search key={query} {...props} canvases={new Set(objects.data?.filter((c) => c.format === "canvas").map((c) => c.object_id))} query={query} wide={widened === query} onWide={(w) => setWidened(w ? query : "")} active={active} semantic={semantic} onSearchSettings={onSearchSettings} onClear={() => (clear(), document.getElementById("project-title")?.focus())} />
      ) : section === "documents" ? (
        <Documents {...props} objects={objects} />
      ) : section === "memory" ? (
        <MemoryLists {...props} objects={objects} active={active} />
      ) : section === "artifacts" ? (
        <Artifacts {...props} />
      ) : (
        <Activity {...props} />
      )}
    </section>
  );
}

// + New offers everything a project holds, whichever section is shown.
const NEW: [string, string, IconName, EditTarget][] = [
  ["Note", "Markdown", "doc", { type: "note" }],
  ["Canvas", "Visual board", "canvas", { canvas: "note" }],
  ["Handoff", "Next action", "handoff", { type: "handoff" }],
  ["Decision", "What and why", "check", { type: "decision" }],
  ["Finding", "With evidence", "finding", { type: "finding" }],
  ["Skill", "How to do a task", "skill", { type: "skill" }],
];

function Listing<T extends unknown[]>({ state, what, empty, summary, manual, children }: {
  state: ReturnType<typeof useLoad<T>>;
  what: string;
  empty: ReactNode;
  summary?: (d: T) => ReactNode;
  manual: boolean;
  children: (d: T) => ReactNode;
}) {
  return (
    <>
      {state.data && (summary || manual) && (
        <div className="list-head">
          <p aria-live="polite">{summary?.(state.data)}</p>
          {/* While live, lists follow changes by themselves; a manual refresh is offered only while the stream is down. */}
          {manual && (
            <button className="link" onClick={state.reload} disabled={state.loading}>
              {state.loading ? "Refreshing…" : "Refresh"}
            </button>
          )}
        </div>
      )}
      <Loaded state={state} what={what}>
        {(d) => (d.length ? children(d) : <div className="empty">{empty}</div>)}
      </Loaded>
    </>
  );
}

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;
const deletable = (c: Change): Deletable => ({ id: c.object_id, revision: c.revision, title: c.title, cited: c.cited_by });
type Objects = ReturnType<typeof useLoad<Change[]>>;
const only = (objects: Objects, types: readonly string[]) => ({ ...objects, data: objects.data && objects.data.filter((c) => types.includes(c.type)) });

const FAVORITES = "\u0000favorites"; // never a folder name: those cannot hold control characters
const NEW_FOLDER = "\u0000new";

// Favorites come first; folders are optional labels. Both live only on this device and hold IDs and folder names, never titles.
function Documents({ api, owner, projectId, current, onSelect, objects, onNew, onDeleted, manual }: ListProps & Pick<Props, "onNew" | "onDeleted"> & { objects: Objects }) {
  const deleter = useDeleter(deleteEntry(api, projectId), onDeleted);
  const [prefs, update] = usePrefs(owner, projectId);
  const [shelf, setShelf] = useState("");
  const docs = only(objects, DOCS);
  const ids = new Set(docs.data?.map((c) => c.object_id));
  const folders = [...new Set(Object.entries(prefs.folders).flatMap(([id, f]) => (ids.has(id) ? [f] : [])))].sort((a, b) => a.localeCompare(b));
  const favorites = new Set(prefs.favorites.filter((id) => ids.has(id)));
  const active = shelf === FAVORITES ? (favorites.size ? shelf : "") : folders.includes(shelf) ? shelf : "";
  const fav = (c: Change) => +favorites.has(c.object_id);
  const shown = {
    ...docs,
    data:
      docs.data &&
      docs.data
        .filter((c) => !active || (active === FAVORITES ? favorites.has(c.object_id) : prefs.folders[c.object_id] === active))
        .sort((a, b) => fav(b) - fav(a)),
  };

  function move(c: Change, value: string) {
    if (value !== NEW_FOLDER) return update(setFolder(c.object_id, value));
    const name = prompt(`New folder for “${c.title}” (kept on this device only)`)?.trim();
    if (name) update(setFolder(c.object_id, name.slice(0, MAX_FOLDER)));
  }

  return (
    <>
      {(favorites.size > 0 || folders.length > 0) && (
        <div className="filters" role="group" aria-label="Filter documents">
          <select aria-label="Show" value={active} onChange={(e) => setShelf(e.target.value)}>
            <option value="">All notes and canvases</option>
            {favorites.size > 0 && <option value={FAVORITES}>Favorites</option>}
            {folders.map((f) => <option key={f} value={f}>Folder: {f}</option>)}
          </select>
          {active && <button className="link" onClick={() => setShelf("")}>Show all</button>}
        </div>
      )}
      {deleter.bar(shown.data?.map(deletable) ?? [])}
      <Listing
        state={shown}
        what="entries"
        manual={manual}
        empty={
          <p>
            No notes or canvases yet.{" "}
            <button className="link strong" onClick={() => onNew({ type: "note" })}>Write the first note</button>
          </p>
        }
      >
        {(list) => (
          <Rows
            list={list}
            current={current}
            onSelect={onSelect}
            deleter={deleter}
            tools={(c) => (
              <>
                <button
                  className={`link icon-button fav${favorites.has(c.object_id) ? " on" : ""}`}
                  aria-pressed={favorites.has(c.object_id)}
                  aria-label="Favorite"
                  aria-describedby={`doc-${c.object_id}`}
                  title={favorites.has(c.object_id) ? "Remove from favorites" : "Add to favorites"}
                  onClick={() => update(toggleFavorite(c.object_id))}
                >
                  <Icon name="star" />
                </button>
                <span className="folder-pick" title="Folder, on this device only">
                <Icon name="folder" />
                {prefs.folders[c.object_id]}
                <select aria-label="Folder" aria-describedby={`doc-${c.object_id}`} value={prefs.folders[c.object_id] ?? ""} onChange={(e) => move(c, e.target.value)}>
                  <option value="">No folder</option>
                  {folders.map((f) => <option key={f} value={f}>{f}</option>)}
                  <option value={NEW_FOLDER}>New folder…</option>
                </select>
                </span>
              </>
            )}
          />
        )}
      </Listing>
    </>
  );
}

function Rows({ list, current, onSelect, deleter, tools }: { list: Change[]; current?: string; onSelect: (s: Selection) => void; deleter: Deleter; tools?: (c: Change) => ReactNode }) {
  return (
    <ul className="docs">
      {list.map((c) => (
        <Row
          key={c.object_id}
          id={c.object_id}
          icon={typeIcon(c.type, c.format)}
          labelId={`doc-${c.object_id}`}
          title={c.title}
          current={current === c.object_id}
          onOpen={() => onSelect({ objectId: c.object_id, revision: c.revision })}
          excerpt={c.excerpt}
          choice={deleter.choice(deletable(c))}
          tag={<TypeTag type={c.type} format={c.format} quiet />}
          meta={
            <>
              {!deleter.selecting && <span className="row-tools">{tools?.(c)}{deleter.button(deletable(c), `doc-${c.object_id}`)}</span>}
              {c.closed && <span>Done</span>}
              {c.historical && <span className="flag">Historical</span>}
              <span>{c.author.name}</span>
              <When at={c.created_at} />
            </>
          }
        />
      ))}
    </ul>
  );
}

// Finished handoffs go below the open ones.
const openFirst = (list: Change[]) => [...list.filter((c) => !c.closed), ...list.filter((c) => c.closed)];

function MemoryLists(props: ListProps & Pick<Props, "onNew" | "onDeleted"> & { objects: Objects; active?: string }) {
  const { api, projectId, objects, onNew, onDeleted, current, onSelect, manual, active } = props;
  const deleter = useDeleter(deleteEntry(api, projectId), onDeleted);
  return (
    <>
      {deleter.bar(only(objects, MEMORY.map((m) => m.type)).data?.map(deletable) ?? [])}
      {MEMORY.map((m) => {
        const list = only(objects, [m.type]);
        return (
          <section key={m.type} className="memory-group" aria-labelledby={`memory-${m.type}`}>
            <div className="cap">
              <h2 id={`memory-${m.type}`}>{m.title}</h2>
              <button className="link cap-action" onClick={() => onNew({ type: m.type })}>
                <Icon name="add" />
                New {m.noun}
              </button>
            </div>
            <Listing state={list} what={m.title.toLowerCase()} manual={manual && m.type === "handoff"} empty={<p>{m.text}</p>}>
              {(l) => <Rows list={openFirst(l)} current={current} onSelect={onSelect} deleter={deleter} />}
            </Listing>
          </section>
        );
      })}
      <ContextPreview api={api} projectId={projectId} active={active} />
    </>
  );
}

export const fileIcon = (a: Artifact): IconName => {
  const f = family(a);
  return f === "image" ? "image" : f === "text" ? "doc" : /^(audio|video)\//.test(a.declared_media_type) ? "media" : "file";
};
export const FAMILIES = [["", "All files"], ["image", "Images"], ["text", "Text and code"], ["pdf", "PDF"], ["other", "Other"]] as const;

// The project's files: uploaded here or by agents over MCP. The filter runs locally; the gallery loads thumbnails
// only for small raster images, a few at a time.
function Artifacts({ api, projectId, current, onOpenArtifact, onArtifactsChanged, artifactsRefresh, manual }: ListProps) {
  const list = useLoad(() => api<{ artifacts: Artifact[] }>(p(projectId, "/artifacts")).then((r) => r.artifacts), [api, projectId]);
  useRefresh(artifactsRefresh, list.reload);
  const [layout, setLayout] = useState<"list" | "gallery">("list");
  const [text, setText] = useState("");
  const [kind, setKind] = useState("");
  const q = text.trim().toLowerCase();
  const filtered = !!(q || kind);
  const shown = { ...list, data: list.data && list.data.filter((a) => (!kind || family(a) === kind) && (!q || `${a.filename} ${a.declared_media_type}`.toLowerCase().includes(q))) };
  return (
    <>
      <Uploader
        api={api}
        projectId={projectId}
        label="Upload file"
        hint="or drop one here"
        onUploaded={onArtifactsChanged}
        onOpen={(x) => onOpenArtifact(x.id)}
      />
      <div className="filters" role="group" aria-label="Filter artifacts">
        <input type="search" aria-label="Filter by name or type" placeholder="Filter by name or type" value={text} onChange={(e) => setText(e.target.value)} maxLength={200} />
        <select aria-label="Kind" value={kind} onChange={(e) => setKind(e.target.value)}>
          {FAMILIES.map(([k, v]) => <option key={k} value={k}>{v}</option>)}
        </select>
        <div className="segmented" role="group" aria-label="Layout">
          <Indicator />
          <button className="link icon-button" aria-pressed={layout === "list"} aria-label="List" title="List" onClick={() => animate(() => setLayout("list"), { still: true })}><ArtIcon name="list" /></button>
          <button className="link icon-button" aria-pressed={layout === "gallery"} aria-label="Gallery" title="Gallery" onClick={() => animate(() => setLayout("gallery"), { still: true })}><ArtIcon name="grid" /></button>
        </div>
        {filtered && <button className="link" onClick={() => (setText(""), setKind(""))}>Clear filters</button>}
      </div>
      <Listing
        state={shown}
        what="artifacts"
        manual={manual}
        summary={filtered ? (l) => `${plural(l.length, "file")} of ${list.data?.length ?? 0}` : undefined}
        empty={<p>{filtered ? "No artifacts match these filters." : "No artifacts yet. Upload a file or let an agent publish one over MCP."}</p>}
      >
        {(l) =>
          layout === "gallery" ? (
            <ul className="gallery">
              {l.map((a) => (
                <li key={a.id} className="card">
                  <Thumb api={api} projectId={projectId} a={a} />
                  <button className="doc-title" data-object={a.id} aria-current={current === a.id ? "true" : undefined} onClick={() => onOpenArtifact(a.id)}>
                    {a.filename}
                  </button>
                  <div className="meta">
                    <span>{fileSize(a.size)}</span>
                    <When at={a.created_at} />
                  </div>
                </li>
              ))}
            </ul>
          ) : (
            <ul className="docs">
              {l.map((a) => (
                <Row
                  key={a.id}
                  id={a.id}
                  icon={fileIcon(a)}
                  title={a.filename}
                  current={current === a.id}
                  onOpen={() => onOpenArtifact(a.id)}
                  meta={
                    <>
                      <span className="mono">{a.declared_media_type}</span>
                      <span>{fileSize(a.size)}</span>
                      <span>{a.author.name}</span>
                      <When at={a.created_at} />
                    </>
                  }
                />
              ))}
            </ul>
          )
        }
      </Listing>
    </>
  );
}

type Entry = { key: string; id: string; icon: IconName; title: string; area: "documents" | "memory" | "artifacts" | "project"; op: string; author: string; at: string; open?: () => void; tag: ReactNode; detail?: string; undo?: number };
const AREA = { documents: "Documents", memory: "Memory", artifacts: "Artifacts", project: "Project" };
const LOGGED = { delete: "Deleted", rename: "Renamed", page: "Page changed", restore: "Restored", purge: "Deleted for good" };

// What a logged change replaced: "now private", or the name of the field when its text is long.
function difference(c: LogEntry) {
  const was = c.before ?? {};
  const is = c.after ?? {};
  return Object.keys(is)
    .filter((k) => was[k] !== is[k])
    .map((k) => (k === "title" || k === "description" ? k : k === "visibility" ? (is[k] === "private" ? "now private" : "now open to anyone with the link") : `${was[k]} → ${is[k]}`))
    .join(", ");
}
const PERIOD: Record<string, number> = { day: 1, week: 7, month: 30 };

type Page<T> = { list: T[]; next?: string };

// A list loaded newest first in pages. Reloading reads the first page again and keeps the older ones that still follow it.
function usePages<T>(load: (before: string) => Promise<Page<T>>, key: (x: T) => string, deps: unknown[]) {
  const shown = useRef<Page<T>>({ list: [] });
  const older = useRef(false);
  const state = useLoad(async () => {
    const before = older.current ? shown.current.next : undefined;
    older.current = false;
    const page = await load(before ? `?before=${encodeURIComponent(before)}` : "");
    const had = shown.current;
    if (before) {
      // A reload that ended meanwhile may have moved the end of the list.
      if (had.next === before) shown.current = { list: [...had.list, ...page.list], next: page.next };
    } else {
      const last = page.list.at(-1);
      const joins = last ? had.list.findIndex((x) => key(x) === key(last)) : -1;
      const rest = page.next && joins >= 0 ? had.list.slice(joins + 1) : [];
      shown.current = rest.length ? { list: [...page.list, ...rest], next: had.next } : page;
    }
    return shown.current;
  }, deps);
  return { ...state, more: () => ((older.current = true), state.reload()) };
}

// Changes to entries and artifacts, newest first and in pages; the filters cover those loaded.
function Activity({ api, projectId, current, onSelect, onOpenArtifact, onArtifactsChanged, refresh, artifactsRefresh, manual }: ListProps) {
  const history = usePages(
    (q) => api<{ changes: Change[]; next_before?: string }>(p(projectId, `/history${q}`)).then((r) => ({ list: r.changes, next: r.next_before })),
    (c) => `${c.object_id}:${c.revision}`,
    [api, projectId],
  );
  const files = usePages(
    (q) => api<{ revisions: Artifact[]; next_before?: string }>(p(projectId, `/history/artifacts${q}`)).then((r) => ({ list: r.revisions, next: r.next_before })),
    (a) => `${a.id}:${a.revision}`,
    [api, projectId],
  );
  // The artifacts that can be opened: a change may be about one uploaded before the pages loaded.
  const openableFiles = useLoad(() => api<{ artifacts: Artifact[] }>(p(projectId, "/artifacts")).then((r) => r.artifacts), [api, projectId]);
  useRefresh(artifactsRefresh, openableFiles.reload);
  useRefresh(refresh, history.reload);
  // Renames, page changes, deletions and restorations leave no revision: the newest 200.
  const log = useLoad(() => api<{ changes: LogEntry[] }>(`/log?limit=200&project=${encodeURIComponent(projectId)}`).then((r) => r.changes), [api, projectId]);
  useRefresh(artifactsRefresh, files.reload);
  useRefresh(artifactsRefresh, log.reload);
  const [undoing, setUndoing] = useState(0);
  const [notice, setNotice] = useState<{ ok: boolean; text: string } | null>(null);
  async function undo(e: Entry) {
    setUndoing(e.undo!);
    setNotice(null);
    try {
      await api(`/log/${e.undo}/revert`, { method: "POST" });
      setNotice({ ok: true, text: `Undone: ${e.op.toLowerCase()} ${e.title}.` });
      onArtifactsChanged();
    } catch (err) {
      setNotice({ ok: false, text: `Not undone: ${message(err)}` });
    } finally {
      setUndoing(0);
      log.reload();
    }
  }
  const [filter, setFilter] = useState({ author: "", area: "", op: "", period: "" });

  const all = useMemo(() => {
    const out: Entry[] = [];
    for (const c of history.data?.list ?? [])
      out.push({
        key: `o:${c.object_id}:${c.revision}`,
        id: c.object_id,
        icon: typeIcon(c.type, c.format),
        title: c.title,
        area: DOCS.includes(c.type) ? "documents" : "memory",
        op: operation(c),
        author: c.author.name,
        at: c.created_at,
        open: () => onSelect({ objectId: c.object_id, revision: c.revision }),
        tag: <TypeTag type={c.type} format={c.format} />,
      });
    for (const a of files.data?.list ?? [])
      out.push({
        key: `a:${a.id}:${a.revision}`,
        id: a.id,
        icon: fileIcon(a),
        title: a.filename,
        area: "artifacts",
        op: a.revision === 1 ? "Created" : "Updated",
        author: a.author.name,
        at: a.created_at,
        open: () => onOpenArtifact(a.id, a.revision),
        tag: <span className="tag">File</span>,
      });
    const openable = new Set((openableFiles.data ?? []).map((a) => a.id));
    for (const c of log.data ?? [])
      out.push({
        key: `l:${c.id}`,
        id: c.artifact_id || c.project_id,
        icon: c.artifact_id ? "file" : "folder",
        title: c.title,
        area: c.artifact_id ? "artifacts" : "project",
        op: LOGGED[c.action],
        author: c.author?.name ?? "Cellar",
        at: c.created_at,
        open: c.artifact_id && openable.has(c.artifact_id) ? () => onOpenArtifact(c.artifact_id!) : undefined,
        tag: <span className="tag">{c.artifact_id ? "File" : "Project"}</span>,
        detail: difference(c),
        undo: c.revertible ? c.id : undefined,
      });
    // Show nothing older than the end of a list that has more: something in between may be missing.
    const from = [history.data?.next && history.data.list.at(-1)?.created_at, files.data?.next && files.data.list.at(-1)?.created_at].filter(Boolean).sort().at(-1) ?? "";
    return out.filter((e) => e.at >= from).sort((a, b) => b.at.localeCompare(a.at));
  }, [history.data, files.data, openableFiles.data, log.data, onSelect, onOpenArtifact]);

  const authors = useMemo(() => [...new Set(all.map((e) => e.author))].sort(), [all]);
  const since = filter.period ? Date.now() - PERIOD[filter.period] * 86_400_000 : 0;
  const shown = all.filter(
    (e) => (!filter.author || e.author === filter.author) && (!filter.area || e.area === filter.area) && (!filter.op || e.op === filter.op) && (!since || Date.parse(e.at) >= since),
  );
  const days: [string, Entry[]][] = [];
  for (const e of shown) {
    const day = dayFormat.format(new Date(e.at));
    if (days.at(-1)?.[0] !== day) days.push([day, []]);
    days.at(-1)![1].push(e);
  }
  const failed = history.error ?? files.error ?? log.error;
  const more = !!(history.data?.next || files.data?.next);
  const state = {
    data: history.data && files.data && log.data ? shown : null,
    error: failed,
    loading: history.loading || files.loading || log.loading,
    reload: () => (history.reload(), files.reload(), log.reload()),
  };
  const set = (k: keyof typeof filter) => (e: { target: { value: string } }) => setFilter((f) => ({ ...f, [k]: e.target.value }));
  const filtered = Object.values(filter).some(Boolean);

  return (
    <>
      <div className="filters" role="group" aria-label="Filter activity">
        <select aria-label="Author" value={filter.author} onChange={set("author")}>
          <option value="">Anyone</option>
          {authors.map((a) => <option key={a} value={a}>{a}</option>)}
        </select>
        <select aria-label="Section" value={filter.area} onChange={set("area")}>
          <option value="">All sections</option>
          {Object.entries(AREA).map(([k, v]) => <option key={k} value={k}>{v}</option>)}
        </select>
        <select aria-label="Operation" value={filter.op} onChange={set("op")}>
          <option value="">Any change</option>
          {["Created", "Updated", "Undone", ...Object.values(LOGGED)].map((o) => <option key={o}>{o}</option>)}
        </select>
        <select aria-label="Date" value={filter.period} onChange={set("period")}>
          <option value="">Any time</option>
          <option value="day">Last 24 hours</option>
          <option value="week">Last 7 days</option>
          <option value="month">Last 30 days</option>
        </select>
        {filtered && <button className="link" onClick={() => setFilter({ author: "", area: "", op: "", period: "" })}>Clear filters</button>}
      </div>
      {notice && <p role={notice.ok ? "status" : "alert"} className={notice.ok ? "success" : "error"}>{notice.text}</p>}
      <Listing
        state={state}
        what="activity"
        manual={manual}
        empty={<p>{filtered ? "No changes match these filters." : "No activity in this project yet."}</p>}
        summary={filtered ? (l) => `${plural(l.length, "change")} of ${more ? "the latest " : ""}${all.length}` : undefined}
      >
        {() =>
          days.map(([day, items]) => (
            <section key={day} aria-label={day}>
              <h2 className="day">{nearDay(new Date(items[0].at)) || day}</h2>
              <ul className="docs">
                {items.map((e) => (
                  <Row
                    key={e.key}
                    id={e.id}
                    icon={e.icon}
                    title={e.title}
                    current={current === e.id}
                    onOpen={e.open}
                    tag={e.tag}
                    meta={
                      <>
                        <span>{e.op}</span>
                        {e.detail && <span>{e.detail}</span>}
                        <span>{e.author}</span>
                        <When at={e.at} />
                        {e.undo && <button className="link" disabled={!!undoing} aria-label={`Undo: ${e.op.toLowerCase()} ${e.title}`} onClick={() => undo(e)}>Undo</button>}
                      </>
                    }
                  />
                ))}
              </ul>
            </section>
          ))
        }
      </Listing>
      {more && !state.error && (
        <button className="secondary" disabled={state.loading} onClick={() => (history.data?.next && history.more(), files.data?.next && files.more())}>
          Show older changes
        </button>
      )}
    </>
  );
}

type SearchProps = ListProps & Pick<Props, "elsewhere" | "hitHref" | "onOpenHit"> & {
  query: string;
  wide: boolean; // every project and Global, not only this project
  onWide: (wide: boolean) => void;
  canvases: Set<string>;
  active?: string;
  semantic: Semantic;
  onSearchSettings: () => void;
  onClear: () => void;
};

function Search({ api, projectId, current, onSelect, refresh, elsewhere, hitHref, onOpenHit, query, wide, onWide, active, canvases, semantic, onSearchSettings, onClear, manual }: SearchProps) {
  const res = useLoad(
    () => {
      const search = `/search?q=${encodeURIComponent(query)}&limit=${SEARCH_LIMIT}`;
      return api<{ results: SearchHit[]; search_modes?: SearchMode[]; partial?: boolean }>(wide ? search : p(projectId, search));
    },
    [api, projectId, query, wide],
  );
  const hits = { ...res, data: res.data?.results ?? null };
  useRefresh(refresh, res.reload);
  // Other projects and Global matter only while they are searched.
  const widely = useRef(wide);
  widely.current = wide;
  useRefresh(elsewhere, useCallback(() => void (widely.current && res.reload()), [res.reload]));
  const words = useMemo(() => query.match(/[\p{L}\p{N}]+/gu) ?? [], [query]);
  const hybrid = !!res.data?.search_modes?.includes("semantic");
  return (
    <>
      <div className="cap">
        <h2 className="cut">Results for “{query}”</h2>
        <span className="cap-actions">
          <SemanticToggle s={semantic} onOpen={onSearchSettings} />
          <button className="link cap-action" onClick={onClear}>Clear search</button>
        </span>
      </div>
      <div className="search-scope">
        <p className="hint search-modes">
          {!res.data ? "" : res.data.partial
            ? "Nothing has every word. These results have some of them."
            : wide
            ? "Current revisions in every project and Global, private notes included. Searched by words, on this server only."
            : hybrid
            ? `Local and semantic matches${active ? ` via ${active}` : ""}: some results match in meaning without every word.`
            : active
              ? "Local matches only this time: the semantic provider added nothing, failed or was too slow."
              : "Current revisions, private notes included. Searched on this server only."}
        </p>
        <button className="link cap-action" onClick={() => onWide(!wide)}>{wide ? "Search only in this project" : "Search in every project"}</button>
      </div>
      <Listing
        state={hits}
        what="results"
        manual={manual}
        empty={
          <>
            <p>No current revisions match “{query}”.</p>
            <p>
              {hybrid ? "Nothing matched by words or meaning." : "None of the words appear."} Older revisions and the trash are not searchable.
            </p>
          </>
        }
        summary={(list) =>
          `${list.length === SEARCH_LIMIT ? `Top ${SEARCH_LIMIT} results` : plural(list.length, "result")} for “${query}”, best first${hybrid ? " (hybrid)" : ""}`
        }
      >
        {(list) => (
          <ul className="docs">
            {list.map((h) => {
              const here = !h.global && (!h.project_id || h.project_id === projectId);
              const format = canvases.has(h.object_id) ? "canvas" : undefined;
              return (
                <Row
                  key={h.object_id}
                  id={h.object_id}
                  icon={typeIcon(h.type, format)}
                  title={<Highlight text={h.title} words={words} />}
                  name={h.title}
                  current={current === h.object_id}
                  href={wide ? hitHref(h) : undefined}
                  onOpen={() => (here ? onSelect({ objectId: h.object_id, revision: h.revision }) : onOpenHit(h, query))}
                  snippet={h.snippet && <Highlight text={plainLine(h.snippet)} words={words} />}
                  tag={h.global ? <span className="tag">{kindLabel({ kind: "global", type: h.type })}</span> : <TypeTag type={h.type} format={format} />}
                  meta={
                    <>
                      {wide && <span>{h.global ? "Global" : h.project}</span>}
                      {h.historical && <span className="flag">Historical</span>}
                      <span>{h.author.name}</span>
                      <When at={h.created_at} />
                    </>
                  }
                />
              );
            })}
          </ul>
        )}
      </Listing>
    </>
  );
}

// Marks query words in untrusted text without ever producing HTML. Only letters and digits reach the pattern.
function Highlight({ text, words }: { text: string; words: string[] }) {
  if (!words.length) return <>{text}</>;
  const parts = text.split(new RegExp(`(${words.join("|")})`, "giu"));
  return <>{parts.map((s, i) => (i % 2 ? <mark key={i}>{s}</mark> : <Fragment key={i}>{s}</Fragment>))}</>;
}
