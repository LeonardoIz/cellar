import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { ApiError, o, type Api, type ArtifactReference, type CellarObject, type Change, type Citation, type Reference, type Section } from "./api";
import { CanvasView } from "./Canvas";
import { DeleteButton, deleteEntry, type Deletable } from "./Delete";
import { Compare } from "./Compare";
import { frontmatter, Markdown } from "./markdown";
import { Attachment } from "./media";
import { Modes, Outline, readingTime } from "./Prose";
import type { SectionName } from "./ProjectPane";
import { linked, pinnedArtifacts, ReplacementPicker } from "./References";
import { dateTimeFormat, describe, EarlierRevision, Loaded, message, NOUN, TypeTag, useLoad, useRefresh, WhenToUse } from "./ui";

// back: where the Back link returns, when this entry was opened from another entry's reference.
// projectId and section: where it lives, when choosing it may leave the project shown.
export type Selection = { objectId: string; revision: number; back?: { to: Selection; title: string }; projectId?: string; section?: SectionName };
export type Follow = Pick<Reference, "object_id" | "type" | "project_id" | "project"> & { revision: number };

type Props = {
  api: Api;
  projectId: string;
  selection: Selection;
  onSelect: (s: Selection) => void;
  onFollow: (to: Follow, title: string) => void; // opens an entry at the other end of a citation; title names this one on the way back
  onChanged: () => void;
  onDeleted: (gone: Deletable[]) => void;
  onEdit: (latest: CellarObject) => void;
  refresh: number; // changes when this project changed: current revisions and reference states may differ
  draft?: boolean; // an unsaved draft of this entry waits in the hidden editor
  onOpenArtifact?: (id: string, revision: number) => void;
};

// Mount one Detail per project and object (App keys it), so nothing from another object survives a switch.
export function Detail({ api, projectId, selection, onSelect, onFollow, onChanged, onDeleted, onEdit, refresh, draft, onOpenArtifact }: Props) {
  const { objectId, revision } = selection;
  // Another revision of this object keeps the way back.
  const show = (n: number) => onSelect({ objectId, revision: n, back: selection.back });
  // Keeps the shown revision while another revision of this object loads, so Undo keeps its result message.
  const obj = useLoad(() => api<CellarObject>(o(projectId, objectId, `?revision=${revision}`)), [api, projectId, objectId, revision], true);
  const revs = useLoad(
    () => api<{ revisions: Change[] }>(o(projectId, objectId, "/revisions")).then((r) => r.revisions),
    [api, projectId, objectId],
  );
  // Reloading keeps the shown revision and focus: only its metadata (current revision, references) can change.
  useRefresh(refresh, obj.reload);
  useRefresh(refresh, revs.reload);
  // The comparison opens on demand and closes when another revision is chosen.
  const [comparing, setComparing] = useState(false);
  useEffect(() => setComparing(false), [revision]);
  const [restored, setRestored] = useState({ revision: 0, text: "" }); // said while the revision it made is shown
  useEffect(() => setRestored((r) => (r.revision === revision ? r : { revision: 0, text: "" })), [revision]);
  const heading = useRef<HTMLHeadingElement>(null);
  const article = useRef<HTMLElement>(null);
  // Remember what had focus when this revision was asked for; a late load moves focus only if the owner has not moved on.
  const trigger = useRef<Element | null>(null);
  useLayoutEffect(() => void (trigger.current = document.activeElement), [objectId, revision]);
  useEffect(() => {
    const h = heading.current;
    const a = document.activeElement;
    if (h && (!a || a === document.body || a === trigger.current || a.closest("[hidden]") || h.closest(".entry")?.contains(a))) h.focus();
  }, [obj.data?.id, obj.data?.revision]);

  return (
    <Loaded state={obj} what="revision">
      {(x) => (
        <div className={x.format === "canvas" ? "entry-body" : "entry-body doc"}>
          <section className="reading">
            <div className="head">
              <h1 ref={heading} tabIndex={-1} data-title={x.id}>{x.title}</h1>
              {x.revision < x.current_revision ? (
                <button className="secondary" onClick={() => show(x.current_revision)}>View current</button>
              ) : (
                // Only the latest live revision is editable, so an edit never starts from history. A canvas opens in
                // its visual editor, never as text.
                !x.removed && x.type in NOUN && <Modes mode="read" editLabel={`Edit ${x.format === "canvas" ? "canvas" : NOUN[x.type]}`} onEdit={() => onEdit(x)} onRead={() => {}} />
              )}
            </div>
            <div className="meta">
              <TypeTag type={x.type} format={x.format} />
              <span>{x.author.name}</span>
              <time dateTime={x.created_at}>{dateTimeFormat.format(new Date(x.created_at))}</time>
              <span>r{x.revision} of r{x.current_revision}</span>
              {x.format !== "canvas" && x.body && <span>{readingTime(x.body)}</span>}
              {x.format !== "canvas" && frontmatter(x.body ?? "").tags.map((t) => <span key={t} className="md-tag">#{t}</span>)}
            </div>
          </section>
          {draft && x.revision === x.current_revision && <p className="note" role="status">You have an unsaved draft of this {NOUN[x.type]}. Choose Edit to continue it.</p>}

          {x.revision === restored.revision && <p className="success" role="status">{restored.text}</p>}
          {x.revision < x.current_revision && (
            <EarlierRevision
              key={x.revision}
              current={x.current_revision}
              // Not for a removal, nor while the entry is in the trash.
              restore={x.removed || !revs.data || revs.data.at(-1)?.removed ? undefined : async () => {
                const res = await api<CellarObject>(o(projectId, objectId, "/restore"), {
                  method: "POST",
                  body: { expected_revision: x.current_revision, revision: x.revision },
                  headers: { "Idempotency-Key": `ui-restore-${crypto.randomUUID()}` },
                });
                return res.revision;
              }}
              onRestored={(n) => (setRestored({ revision: n, text: `r${x.revision} restored as r${n}.` }), revs.reload(), onChanged(), show(n))}
              onLatest={(n) => (revs.reload(), onChanged(), n && show(n))}
            >
              <button className="secondary small" aria-expanded={comparing} aria-controls={comparing ? "compare" : undefined} onClick={() => setComparing(!comparing)}>
                {comparing ? "Hide comparison" : "Compare revisions"}
              </button>
            </EarlierRevision>
          )}
          {comparing && x.revision < x.current_revision && (
            <div id="compare">
              <Compare api={api} projectId={projectId} selected={x} />
            </div>
          )}
          {revs.data?.at(-1)?.removed && <InTrash api={api} id={x.id} onRestored={() => (onChanged(), revs.reload(), show(revs.data!.at(-1)!.revision + 1))} />}

          {/* While comparing, the panes show this revision's fields and body; references keep their own actions below. */}
          {!comparing && x.type === "handoff" && !x.removed && (
            <dl className="facts">
              <dt>Objective</dt>
              <dd>{x.title}</dd>
              <dt>Progress</dt>
              <dd>{x.fields?.progress || <span className="muted">Not recorded</span>}</dd>
              <dt>Next action</dt>
              <dd>{x.fields?.next_action}</dd>
              <dt>Status</dt>
              <dd>
                {x.fields?.status === "done" ? "Done. Agents no longer get it as context." : "Open"}
                {x.revision === x.current_revision && (
                  <Finish api={api} projectId={projectId} x={x} onSaved={(n) => (revs.reload(), onChanged(), show(n))} />
                )}
              </dd>
            </dl>
          )}

          {!comparing && x.type === "skill" && !x.removed && <WhenToUse text={x.fields?.description} />}
          {!comparing && x.type !== "handoff" && x.type !== "skill" && !x.removed && (x.revision === x.current_revision || x.fields?.status === "historical") && (
            <Superseded
              api={api}
              projectId={projectId}
              x={x}
              onSaved={(n) => (revs.reload(), onChanged(), show(n))}
              onFollow={(to) => onFollow(to, x.title)}
            />
          )}

          {!comparing && x.format === "canvas" && <CanvasView api={api} projectId={projectId} obj={x} />}
          {/* A canvas body is plain text derived from its elements: shown as is, never as Markdown and never its JSON. */}
          {!comparing && x.format === "canvas" && (
            x.body ? (
              <details className="panel">
                <summary><span>Text version</span><small>What search and agents read</small></summary>
                <div className="canvas-text" role="region" aria-label="Canvas text">{x.body}</div>
              </details>
            ) : <p className="empty">This canvas is empty.</p>
          )}
          {/* Untrusted text: the renderer only ever produces React text nodes, never HTML or links; images only from this project's attachments. */}
          {!comparing && x.format !== "canvas" && x.body && (
            <div className="doc-body">
            <Outline root={article} text={x.body} />
            <article ref={article} className="markdown" aria-label="Body">
              <Markdown
                text={x.body}
                media={(src, alt) => <Attachment api={api} projectId={projectId} src={src} alt={alt} onOpen={onOpenArtifact} />}
                wiki={(name, label) => {
                  // Only a pinned reference becomes a way through: the server already checked who may see it.
                  // [[Title|label]] matches the title and shows the label.
                  const r = linked(x.references, name);
                  return r && (
                    <button type="button" className="link md-wiki" title={r.project && `In ${r.project}`} onClick={() => onFollow({ ...r, revision: r.cited_revision }, x.title)}>
                      {label}
                    </button>
                  );
                }}
              />
            </article>
            </div>
          )}

          <section className="sources">
            {!!(x.references?.length || x.artifacts?.length) && (
              <section aria-labelledby="refs-title">
                <h2 id="refs-title">References</h2>
                <ul className="lines">
                  {x.references?.map((r, i) => (
                    <RefItem
                      key={`${r.object_id}:${r.cited_revision}:${r.section}:${i}`}
                      id={`ref-${i}`}
                      api={api}
                      projectId={projectId}
                      r={r}
                      onOpen={() => onFollow({ ...r, revision: r.cited_revision }, x.title)}
                    />
                  ))}
                  {x.artifacts?.map((a, i) => (
                    <ArtifactItem key={`${a.artifact_id}:${a.cited_revision}`} id={`cited-artifact-${i}`} a={a} onOpen={onOpenArtifact} />
                  ))}
                </ul>
              </section>
            )}

            {!!x.cited_by && <CitedBy key={x.revision} api={api} path={o(projectId, x.id, "/citations")} count={x.cited_by} refresh={refresh} onOpen={(c) => onFollow(c, x.title)} />}

            <details className="panel history">
              <summary>
                <span>Revision history</span>
                {revs.data && <small>{revs.data.length === 1 ? "1 revision" : `${revs.data.length} revisions`}</small>}
              </summary>
              <div>
                <Undo api={api} projectId={projectId} objectId={objectId} revs={revs} onSelect={show} onChanged={onChanged} />
                <Loaded state={revs} what="revisions">
                  {(list) => (
                    <ol className="lines" aria-label="Revisions of this entry">
                      {list.map((c, i) => (
                        <li key={c.revision} className="line row">
                          <button className="link strong" aria-current={c.revision === x.revision ? "true" : undefined} onClick={() => show(c.revision)}>
                            {list[i - 1]?.removed && !c.removed ? `r${c.revision} restored` : describe(c)}
                          </button>
                          <span className="flex">by {c.author.name}</span>
                          <time className="faint" dateTime={c.created_at}>{dateTimeFormat.format(new Date(c.created_at))}</time>
                        </li>
                      )).reverse()}
                    </ol>
                  )}
                </Loaded>
              </div>
            </details>
            {/* The latest revision is the one deleted. A waiting draft would have nowhere to be saved. */}
            {x.revision === x.current_revision && !x.removed && !draft && (
              <DeleteButton item={{ id: x.id, revision: x.revision, title: x.title, cited: x.cited_by }} remove={deleteEntry(api, projectId)} onDeleted={onDeleted} />
            )}
          </section>
        </div>
      )}
    </Loaded>
  );
}

// What an entry in the trash shows instead of its actions.
function InTrash({ api, id, onRestored }: { api: Api; id: string; onRestored: () => void }) {
  const [state, setState] = useState<"" | "busy" | { error: string }>("");
  async function restore() {
    setState("busy");
    try {
      await api(`/trash/${encodeURIComponent(id)}/restore`, { method: "POST" });
      onRestored();
    } catch (err) {
      setState({ error: message(err) });
    }
  }
  return (
    <div className="note row spread">
      <p>This entry is in the trash.{typeof state === "object" && <span role="alert" className="error"> Not restored: {state.error}</span>}</p>
      <button className="secondary small" disabled={state === "busy"} onClick={restore}>{state === "busy" ? "Restoring…" : "Restore"}</button>
    </div>
  );
}

type UndoProps = Omit<Props, "selection" | "onEdit" | "refresh" | "onSelect" | "onFollow" | "onDeleted"> & { objectId: string; revs: ReturnType<typeof useLoad<Change[]>>; onSelect: (revision: number) => void };

type MarkProps = { api: Api; projectId: string; x: CellarObject; onSaved: (revision: number) => void };

// Saves a new revision that changes only the fields.
function useSaveFields({ api, projectId, x, onSaved }: MarkProps, key: string) {
  const [state, setState] = useState({ busy: false, error: "" });
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => void (mounted.current = false);
  }, []);
  async function save(fields: Record<string, string>) {
    setState({ busy: true, error: "" });
    try {
      const res = await api<CellarObject>(o(projectId, x.id, "/revisions"), {
        method: "POST",
        body: {
          expected_revision: x.revision,
          title: x.title,
          body: x.body,
          fields,
          references: (x.references ?? []).map((r) => ({ object_id: r.object_id, revision: r.cited_revision, ...(r.section ? { section: r.section } : {}) })),
          ...pinnedArtifacts(x.artifacts),
        },
        headers: { "Idempotency-Key": `${key}-${crypto.randomUUID()}` },
      });
      if (!mounted.current) return; // the owner moved on; the live stream refreshes the lists
      setState({ busy: false, error: "" });
      onSaved(res.revision);
    } catch (err) {
      if (mounted.current) setState({ busy: false, error: message(err) });
    }
  }
  return { ...state, save };
}

// Marks a handoff as done or opens it again.
function Finish(props: MarkProps) {
  const { busy, error, save } = useSaveFields(props, "ui-finish");
  const { status, ...fields } = props.x.fields ?? {};
  return (
    <>
      {" "}
      <button className="secondary small" onClick={() => save(status === "done" ? fields : { ...fields, status: "done" })} disabled={busy}>
        {status === "done" ? "Reopen" : "Mark as done"}
      </button>
      {error && <span role="alert" className="error"> Not saved: {error}</span>}
    </>
  );
}

// Whether an entry is historical and what replaces it, with the actions to change that on its current revision.
function Superseded({ onFollow, ...props }: MarkProps & { onFollow: (to: Follow) => void }) {
  const { api, projectId, x } = props;
  const [picking, setPicking] = useState(false);
  const toggle = useRef<HTMLButtonElement>(null);
  const { busy, error, save } = useSaveFields({ ...props, onSaved: (n) => (setPicking(false), props.onSaved(n)) }, "ui-historical");
  const { status, replaced_by, ...fields } = x.fields ?? {};
  const historical = status === "historical";
  const by = historical ? x.references?.find((r) => r.object_id === replaced_by) : undefined;
  const latest = x.revision === x.current_revision;
  return (
    <>
      <dl className="facts">
        <dt>Status</dt>
        <dd>
          {historical ? <><span className="flag">Historical</span> Agents no longer get it as context.</> : "Current"}
          {latest && (historical ? (
            <>
              {" "}
              <button className="secondary small" disabled={busy} onClick={() => save(fields)}>Mark as current</button>
            </>
          ) : (
            <>
              {" "}
              <button ref={toggle} className="secondary small" aria-expanded={picking} disabled={busy} onClick={() => setPicking(!picking)}>Mark as historical</button>
            </>
          ))}
          {error && <span role="alert" className="error"> Not saved: {error}</span>}
        </dd>
        {by && (
          <>
            <dt>Replaced by</dt>
            <dd>
              {by.purged ? by.title : (
                // The replacement as it is now; one in the trash only shows as it was cited.
                <button className="link strong" onClick={() => onFollow({ ...by, revision: by.removed ? by.cited_revision : by.current_revision })}>{by.title}</button>
              )}
              {by.project && <span className="muted"> in {by.project}</span>}
              {by.removed && <span className="flag"> {by.purged ? (by.project_id ? "Not available" : "Deleted for good") : "In the trash"}</span>}
            </dd>
          </>
        )}
      </dl>
      {picking && latest && !historical && (
        <ReplacementPicker
          api={api}
          projectId={projectId}
          selfId={x.id}
          sourceType={x.type}
          disabled={busy}
          onConfirm={(id) => save({ ...fields, status: "historical", ...(id ? { replaced_by: id } : {}) })}
          onCancel={() => (setPicking(false), toggle.current?.focus())}
        />
      )}
    </>
  );
}

type UndoState =
  | { step: "idle" }
  | { step: "confirm" }
  | { step: "busy" }
  | { step: "done"; text: string }
  | { step: "conflict"; text: string; current?: number }
  | { step: "error"; text: string };

function Undo({ api, projectId, objectId, revs, onSelect, onChanged }: UndoProps) {
  const [state, setState] = useState<UndoState>({ step: "idle" });
  const confirmRef = useRef<HTMLDivElement>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  useEffect(() => {
    if (state.step === "confirm") confirmRef.current?.focus();
  }, [state.step]);

  const latest = revs.data?.at(-1);
  // Undo goes back to an earlier text. Deleting and restoring have their own buttons.
  if (!latest || latest.revision === 1 || latest.removed || revs.data!.at(-2)?.removed) return null;
  const n = latest.revision;

  async function undo() {
    setState({ step: "busy" });
    try {
      const res = await api<CellarObject>(o(projectId, objectId, "/undo"), {
        method: "POST",
        body: { expected_revision: n },
        headers: { "Idempotency-Key": `ui-undo-${crypto.randomUUID()}` },
      });
      setState({
        step: "done",
        text: `Undid r${n}. r${res.revision} is now current.`,
      });
      revs.reload();
      onChanged();
      if (mounted.current) onSelect(res.revision); // the owner may have moved on to another object
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        setState({ step: "conflict", text: err.message.replace(/^conflict: /, ""), current: err.currentRevision });
      } else {
        setState({ step: "error", text: message(err) });
      }
    }
  }

  function loadLatest(current?: number) {
    setState({ step: "idle" });
    revs.reload();
    onChanged();
    if (current) onSelect(current);
  }

  return (
    <section className="undo line" aria-label="Undo">
      <p>
        Latest change: <strong>{describe(latest)}</strong> by {latest.author.name}.
      </p>
      {state.step === "confirm" || state.step === "busy" ? (
        <div role="alertdialog" aria-labelledby="undo-q" aria-describedby="undo-effect" tabIndex={-1} ref={confirmRef} className="confirm">
          <p id="undo-q"><strong>Undo r{n}?</strong></p>
          <p id="undo-effect">Adds r{n + 1} with the content of r{n - 1}. No revision is deleted.</p>
          <div className="actions">
            <button className="danger" onClick={undo} disabled={state.step === "busy"}>
              {state.step === "busy" ? "Undoing…" : `Confirm undo of r${n}`}
            </button>
            <button className="secondary" onClick={() => setState({ step: "idle" })} disabled={state.step === "busy"}>Cancel</button>
          </div>
        </div>
      ) : (
        <button className="secondary small" onClick={() => setState({ step: "confirm" })}>
          Undo r{n}…
        </button>
      )}
      {state.step === "done" && <p role="status" className="success">{state.text}</p>}
      {state.step === "conflict" && (
        <div role="alert" className="error-box">
          <p>Another change came first ({state.text}). Review the latest revision before undoing.</p>
          <button className="secondary small" onClick={() => loadLatest(state.current)}>Load latest revision</button>
        </div>
      )}
      {state.step === "error" && <p role="alert" className="error">Undo failed: {state.text}</p>}
    </section>
  );
}

const MOST = 500; // in one page of citations

// The entries that cite an entry or an artifact now, listed at path. Loaded only when opened. count is how many, when known.
export function CitedBy({ api, path, count, refresh, onOpen }: { api: Api; path: string; count?: number; refresh: number; onOpen: (c: Citation) => void }) {
  const [open, setOpen] = useState(false);
  const list = useLoad(() => (open ? api<{ citations: Citation[] }>(`${path}?limit=${MOST}`).then((r) => r.citations) : Promise.resolve(null)), [api, path, open], true);
  useRefresh(refresh, list.reload);
  return (
    <details className="panel cited-by" onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary><span>Cited by</span>{count !== undefined && <small>{count === 1 ? "1 entry" : `${count} entries`}</small>}</summary>
      {open && (
        <Loaded state={{ ...list, data: list.data as Citation[] }} what="citations" empty="Nothing cites it any more.">
          {(l) => (
            <>
              <ul className="lines" aria-label="Entries that cite this one">
                {l.map((c) => (
                  <li key={c.object_id} className="line row">
                    <div className="flex largetext">
                      <button className="link strong" onClick={() => onOpen(c)}>{c.title}</button>
                      <small className="parts">
                        <span><TypeTag type={c.type} format={c.format} /></span>
                        {c.project && <span>in {c.project}</span>}
                        <span>Cites r{c.cited_revision}</span>
                        {c.outdated && <span className="flag">Cites an older revision</span>}
                      </small>
                    </div>
                  </li>
                ))}
              </ul>
              {l.length === MOST && (count === undefined || count > MOST) && <p className="hint">The first {MOST}{count !== undefined && ` of ${count}`}.</p>}
            </>
          )}
        </Loaded>
      )}
    </details>
  );
}

function ArtifactItem({ id, a, onOpen }: { id: string; a: ArtifactReference; onOpen?: (id: string, revision: number) => void }) {
  return (
    <li className="line">
      <div className="row">
        <div className="flex largetext">
          <span id={id} className="ref-title">{a.filename}</span>
          <small className="parts">
            <span><span className="tag">Artifact</span></span>
            <span>Cited r{a.cited_revision}</span>
            {!a.purged && <span>Current r{a.current_revision}</span>}
            {a.outdated && !a.removed && <span className="flag">Newer revision exists</span>}
            {a.removed && <span className="flag">{a.purged ? "Not available" : "In the trash"}</span>}
          </small>
        </div>
        {!a.removed && onOpen && <button className="link" aria-describedby={id} onClick={() => onOpen(a.artifact_id, a.cited_revision)}>Open r{a.cited_revision}</button>}
      </div>
    </li>
  );
}

function RefItem({ id, api, projectId, r, onOpen }: { id: string; api: Api; projectId: string; r: Reference; onOpen: () => void }) {
  const [open, setOpen] = useState(false);
  return (
    <li className="line">
      <div className="row">
        <div className="flex largetext">
          <span id={id} className="ref-title">{r.title}</span>
          <small className="parts">
            <span><TypeTag type={r.type} /></span>
            {r.project && <span>in {r.project}</span>}
            {r.section && <span>§ {r.section}</span>}
            <span>Cited r{r.cited_revision}</span>
            {!r.purged && <span>Current r{r.current_revision}</span>}
            {r.outdated && !r.removed && <span className="flag">Newer revision exists</span>}
            {r.removed && <span className="flag">{r.purged ? (r.project_id ? "Not available" : "Deleted for good") : "In the trash"}</span>}
          </small>
        </div>
        {r.section && !r.purged && !(r.removed && r.project_id) && (
          <button className="secondary small" aria-expanded={open} aria-describedby={id} onClick={() => setOpen(!open)}>
            {open ? "Hide section" : r.outdated ? "Compare section" : "Show section"}
          </button>
        )}
        {!r.purged && <button className="link" aria-describedby={id} onClick={onOpen}>Open r{r.cited_revision}</button>}
      </div>
      {open && r.section && (
        <div className="diff">
          <SectionPane api={api} projectId={projectId} r={r} revision={r.cited_revision} label={`Cited r${r.cited_revision}`} />
          {r.outdated && <SectionPane api={api} projectId={projectId} r={r} revision={r.current_revision} label={`Current r${r.current_revision}`} />}
        </div>
      )}
    </li>
  );
}

function SectionPane({ api, projectId, r, revision, label }: { api: Api; projectId: string; r: Reference; revision: number; label: string }) {
  const sec = useLoad(
    () => api<Section>(o(r.project_id ?? projectId, r.object_id, `/section?name=${encodeURIComponent(r.section!)}&revision=${revision}`)),
    [api, projectId, r.project_id, r.object_id, r.section, revision],
  );
  return (
    <figure className="panel" aria-label={label}>
      <figcaption>{label}</figcaption>
      {sec.error instanceof ApiError && sec.error.status === 404 ? (
        <p className="muted">This section is not present in r{revision}.</p>
      ) : (
        <Loaded state={sec} what="section">
          {(s) => <div className="markdown">{s.content ? <Markdown text={s.content} /> : <span className="muted">Empty section</span>}</div>}
        </Loaded>
      )}
    </figure>
  );
}
