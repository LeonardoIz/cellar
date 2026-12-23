import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { DeleteButton, deleteGlobal, useDeleter, type Deletable } from "./Delete";
import { ApiError, type Api, type GlobalEntry, type GlobalKind, type GlobalSummary } from "./api";
import { Go, Row } from "./Row";
import { frontmatter, Markdown } from "./markdown";
import { MarkdownField, Modes, Outline, readingTime, saveShortcut, TitleField, WritingHelp } from "./Prose";
import { Back, dateTimeFormat, descriptionProblem, EarlierRevision, Icon, PAGES_HELP, WhenToUse, Loaded, NewMenu, message, textProblem, useLoad, typeIcon, useRefresh, When } from "./ui";

const KINDS: [GlobalKind, string, string, string][] = [
  ["context", "Context", "Standing context and instructions every agent can start from.", "For every agent"],
  ["skill", "Skills", "Instructions for one kind of task. Agents see the name and when to use it, and read the rest only then.", "How to do a task"],
  ["decision", "Decisions", "Choices that hold across projects, and why.", "What and why"],
  ["finding", "Findings", "What is known, with the evidence it rests on.", "With evidence"],
];
const LABEL: Record<GlobalKind, string> = { context: "Context", decision: "Decision", finding: "Finding", skill: "Skill" };
const ACTION: Record<string, string> = { create: "created", update: "updated", remove: "deleted", restore: "restored" };
const MAX_BODY = 256 * 1024;
const entryPath = (id: string, rest = "") => `/global/entries/${encodeURIComponent(id)}${rest}`;

type Props = {
  api: Api;
  entry: string; // empty: the list
  revision: number; // 0: the current revision
  refresh: number;
  href: (entryId?: string, revision?: number) => string;
  onOpen: (entryId?: string, revision?: number) => void;
  onDirty: (dirty: boolean) => void; // an unsaved draft here: App asks before anything would drop it
  accessHref: string;
  onAccess: () => void;
  onDeleted: (gone: Deletable[]) => void;
};
const deletable = (e: GlobalSummary): Deletable => ({ id: e.entry_id, revision: e.revision, title: e.title });

// Global memory: entries that belong to no project, grouped by kind. Only the owner writes; every write names the
// revision it replaces, so a change made elsewhere meanwhile is never overwritten.
export function GlobalMemory(props: Props) {
  const flash = useRef(""); // a message for the entry view that opens next
  return props.entry ? <GlobalDetail key={JSON.stringify([props.entry, props.revision])} flash={flash} {...props} /> : <GlobalList {...props} />;
}

function Scope({ accessHref, onAccess }: Pick<Props, "accessHref" | "onAccess">) {
  return (
    <p className="hint">
      What holds in every project. Each connection’s access decides whether it reads or writes here.{" "}
      <Go href={accessHref} onGo={onAccess}>Manage access</Go>
    </p>
  );
}

function GlobalList(props: Props) {
  const { api, refresh, href, onOpen, onDirty, onDeleted } = props;
  const entries = useLoad(() => api<{ entries: GlobalSummary[] }>("/global/entries?excerpt=true").then((r) => r.entries ?? []), [api]);
  useRefresh(refresh, entries.reload);
  const deleter = useDeleter(deleteGlobal(api), onDeleted);
  const [creating, setCreating] = useState<GlobalKind | null>(null);
  const draft = useRef(false);
  const markDirty = useCallback((d: boolean) => ((draft.current = d), onDirty(d)), [onDirty]);
  const close = () => ((reopened.current = true), setCreating(null));
  const heading = useRef<HTMLHeadingElement>(null);
  const reopened = useRef(false);
  useEffect(() => {
    if (!creating && reopened.current) heading.current?.focus();
  }, [creating]);
  const row = (e: GlobalSummary) => (
    <Row
      key={e.entry_id}
      id={e.entry_id}
      icon={typeIcon(e.kind)}
      labelId={`doc-${e.entry_id}`}
      title={e.title}
      href={href(e.entry_id)}
      onOpen={() => onOpen(e.entry_id)}
      excerpt={e.excerpt}
      choice={deleter.choice(deletable(e))}
      meta={<>{!deleter.selecting && <span className="row-tools">{deleter.button(deletable(e), `doc-${e.entry_id}`)}</span>}<span>{e.author.name}</span><When at={e.created_at} /></>}
    />
  );

  if (creating)
    return (
      <section className="entry" aria-label="New global entry">
        <Back label="Global" onClick={() => (!draft.current || confirm("Discard your unsaved draft? It is not stored anywhere else.")) && close()} />
        <GlobalEditor
          api={api}
          base={null}
          kind={creating}
          onDirty={markDirty}
          onSaved={(e, open) => {
            entries.reload();
            if (open) onOpen(e.id);
          }}
          onClose={close}
        />
      </section>
    );

  return (
    <section className="global" aria-labelledby="global-title">
      <div className="top head">
        <h1 id="global-title" ref={heading} tabIndex={-1}>Global</h1>
        <NewMenu items={KINDS.map(([kind, , , hint]) => ({ label: LABEL[kind], hint, icon: typeIcon(kind), onNew: () => setCreating(kind) }))} />
      </div>
      <Scope {...props} />
      <Loaded state={entries} what="global entries">
        {(list) => {
          const sorted = (l: GlobalSummary[]) => [...l].sort((a, b) => b.created_at.localeCompare(a.created_at));
          return (
            <>
              {deleter.bar(list.map(deletable))}
              {KINDS.map(([kind, title, text]) => {
                const mine = sorted(list.filter((e) => e.kind === kind));
                return (
                  <section key={kind} className="group" aria-labelledby={`global-${kind}`}>
                    <div className="cap">
                      <h2 id={`global-${kind}`}>{title}</h2>
                      <button className="link cap-action" onClick={() => setCreating(kind)}><Icon name="add" />New {LABEL[kind].toLowerCase()}</button>
                    </div>
                    {mine.length ? <ul className="docs">{mine.map(row)}</ul> : <p className="muted line-empty">{text}</p>}
                  </section>
                );
              })}
            </>
          );
        }}
      </Loaded>
    </section>
  );
}

function GlobalDetail(props: Props & { flash: { current: string } }) {
  const { api, entry, revision, refresh, href, onOpen, onDirty, onDeleted, flash } = props;
  const x = useLoad(() => api<GlobalEntry>(entryPath(entry, revision ? `?revision=${revision}` : "")), [api, entry, revision], true);
  const revs = useLoad(() => api<{ revisions: GlobalSummary[] }>(entryPath(entry, "/revisions")).then((r) => r.revisions ?? []), [api, entry]);
  useRefresh(refresh, x.reload);
  useRefresh(refresh, revs.reload);
  const heading = useRef<HTMLHeadingElement>(null);
  const article = useRef<HTMLElement>(null);
  // The editor stays mounted while Read shows the saved text, so switching never drops the draft.
  const [editBase, setEditBase] = useState<GlobalEntry | null>(null);
  const [mode, setMode] = useState<"read" | "edit">("read");
  const [dirty, setDirty] = useState(false);
  const [notice, setNotice] = useState(() => flash.current);
  useEffect(() => void (flash.current = ""), [flash]);
  const [reuseError, setReuseError] = useState("");
  const markDirty = useCallback((d: boolean) => (setDirty(d), onDirty(d)), [onDirty]);
  const reload = () => (x.reload(), revs.reload());

  // A late load takes focus only if nothing else on the page has it, as for project entries.
  useEffect(() => {
    const a = document.activeElement;
    if (heading.current && (!a || a === document.body || a.closest("[hidden]"))) heading.current.focus();
  }, [x.data?.id, x.data?.revision]);

  async function restore(e: GlobalEntry) {
    setReuseError("");
    try {
      await api(`/trash/${encodeURIComponent(e.id)}/restore`, { method: "POST" });
      setNotice("Restored. Clients with access to Global see it again.");
      if (revision) onOpen(e.id);
      else reload();
    } catch (err) {
      setReuseError(message(err));
      reload();
    }
  }

  return (
    <section className="entry" aria-label="Global entry">
      <Back label="Global" onClick={() => onOpen()} />
      <Loaded state={x} what="the entry">
        {(e) => {
          const current = e.revision === e.current_revision;
          const editable = current && !e.removed;
          return (
            <div className="entry-body doc">
              <section className="reading">
                <div className="head">
                  <h1 id="global-title" ref={heading} tabIndex={-1} title={e.title} data-title={e.id}>{e.title}</h1>
                  {!current && <Go className="button secondary" href={href(e.id)} onGo={() => onOpen(e.id)}>View current</Go>}
                  {(editable || editBase) && (
                    <Modes mode={mode} onRead={() => setMode("read")} onEdit={() => (editBase || (setEditBase(e), setNotice("")), setMode("edit"))} />
                  )}
                </div>
                <div className="meta">
                  <span className={`tag tag-${e.kind}`}>{LABEL[e.kind] ?? e.kind}</span>
                  <span>{e.author.name}</span>
                  <time dateTime={e.created_at}>{dateTimeFormat.format(new Date(e.created_at))}</time>
                  <span>r{e.revision} of r{e.current_revision}</span>
                  {e.body && <span>{readingTime(e.body)}</span>}
                  {frontmatter(e.body).tags.map((t) => <span key={t} className="md-tag">#{t}</span>)}
                </div>
              </section>
              {notice && <p className="success" role="status">{notice}</p>}
              {editBase && (
                <div hidden={mode !== "edit"}>
                  <GlobalEditor
                    api={api}
                    base={editBase}
                    latestRevision={x.data?.id === editBase.id ? x.data.current_revision : undefined}
                    onDirty={markDirty}
                    onSaved={(saved, open) => {
                      if (!open) return;
                      setEditBase(null);
                      setMode("read");
                      setNotice(`Saved as r${saved.revision}.`);
                      if (revision) onOpen(saved.id);
                      else reload();
                    }}
                    onClose={() => (setEditBase(null), setMode("read"))}
                  />
                </div>
              )}
              {mode === "read" && (
                <>
                  {editBase && dirty && <p className="note" role="status">You have an unsaved draft of this entry. Choose Edit to continue it.</p>}
                  {!current && (
                    <EarlierRevision
                      current={e.current_revision}
                      // Not for a removal, nor while the entry is in the trash.
                      restore={dirty || e.removed || !revs.data || revs.data.at(-1)?.removed ? undefined : async () => {
                        const saved = await api<GlobalEntry>(entryPath(e.id, "/restore-revision"), {
                          method: "POST",
                          body: { expected_revision: e.current_revision, revision: e.revision },
                          headers: { "Idempotency-Key": `ui-restore-${crypto.randomUUID()}` },
                        });
                        return saved.revision;
                      }}
                      onRestored={(n) => ((flash.current = `r${e.revision} restored as r${n}.`), onOpen(e.id))}
                      onLatest={reload}
                    />
                  )}
                  {reuseError && <p role="alert" className="error">{reuseError}</p>}
                  {e.removed && current && (
                    <div className="note row spread">
                      <p>This entry is in the trash.</p>
                      <button className="secondary small" onClick={() => void restore(e)}>Restore</button>
                    </div>
                  )}
                  {e.kind === "skill" && <WhenToUse text={e.description} />}
                  {/* Untrusted text: the renderer only produces React nodes, never raw HTML. */}
                  {e.body ? (
                    <div className="doc-body">
                      <Outline root={article} text={e.body} />
                      <article ref={article} className="markdown" aria-label="Body">
                        <Markdown text={e.body} />
                      </article>
                    </div>
                  ) : (
                    <p className="muted">This entry has no body.</p>
                  )}
                  <History revs={revs} id={e.id} shown={e.revision} href={href} onOpen={onOpen} />
                  {editable && !editBase && <DeleteButton item={{ id: e.id, revision: e.revision, title: e.title }} remove={deleteGlobal(api)} onDeleted={(gone) => (onDeleted(gone), onOpen())} />}
                </>
              )}
            </div>
          );
        }}
      </Loaded>
    </section>
  );
}

function History({ revs, id, shown, href, onOpen }: { revs: ReturnType<typeof useLoad<GlobalSummary[]>>; id: string; shown: number; href: Props["href"]; onOpen: Props["onOpen"] }) {
  return (
    <details className="panel history">
      <summary>
        <span>Revision history</span>
        {revs.data && <small>{revs.data.length === 1 ? "1 revision" : `${revs.data.length} revisions`}</small>}
      </summary>
      <div>
      <Loaded state={revs} what="the history">
        {(list) => (
          <ul className="rows" aria-label="Revisions">
            {[...list].reverse().map((r) => (
              <li key={r.revision}>
                <Go className="line" href={href(id, r.revision)} onGo={() => onOpen(id, r.revision)} {...(r.revision === shown ? { "aria-current": "page" } : {})}>
                  <span>
                    r{r.revision} {ACTION[r.action] ?? r.action}
                    <small>{r.title}, {r.author.name}</small>
                  </span>
                  <When at={r.created_at} />
                </Go>
              </li>
            ))}
          </ul>
        )}
      </Loaded>
      </div>
    </details>
  );
}

type Draft = { kind: GlobalKind; title: string; description: string; body: string };
type Status =
  | { step: "idle" }
  | { step: "saving" }
  | { step: "error"; text: string }
  | { step: "uncertain" }
  | { step: "conflict"; text: string; latest?: GlobalEntry; loadError?: string };

const fromEntry = (e: GlobalEntry | null, kind: GlobalKind = "context"): Draft => ({ kind: e?.kind ?? kind, title: e?.title ?? "", description: e?.description ?? "", body: e?.body ?? "" });

// Drafts live only in this component's state, never in storage. Leaving with unsaved text asks first (App and beforeunload).
function GlobalEditor({ api, base: initial, kind, latestRevision, onDirty, onSaved, onClose }: {
  api: Api;
  base: GlobalEntry | null;
  kind?: GlobalKind; // of a new entry, fixed once created
  latestRevision?: number;
  onDirty: (d: boolean) => void;
  onSaved: (e: GlobalEntry, stillOpen: boolean) => void;
  onClose: () => void;
}) {
  const [base, setBase] = useState(initial);
  const [draft, setDraft] = useState<Draft>(() => fromEntry(initial, kind));
  const [preview, setPreview] = useState(false);
  const [titleError, setTitleError] = useState("");
  const [descriptionError, setDescriptionError] = useState("");
  const [status, setStatus] = useState<Status>({ step: "idle" });
  const [rebased, setRebased] = useState(0);
  const titleRef = useRef<HTMLTextAreaElement>(null);
  const descriptionRef = useRef<HTMLTextAreaElement>(null);
  const attempt = useRef<{ req: string; key: string } | null>(null);
  const saving = useRef(false);
  const latestReq = useRef(0);
  const mounted = useRef(true);
  const dirty = JSON.stringify(draft) !== JSON.stringify(fromEntry(base, draft.kind));
  const skill = draft.kind === "skill";
  const set = (patch: Partial<Draft>) => setDraft((d) => ({ ...d, ...patch }));

  useEffect(() => {
    mounted.current = true;
    titleRef.current?.focus();
    return () => {
      mounted.current = false;
      onDirty(false); // closed or replaced: App no longer guards it
    };
  }, [onDirty]);
  useEffect(() => onDirty(dirty), [dirty, onDirty]);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  async function save(e: FormEvent) {
    e.preventDefault();
    if (saving.current || status.step === "conflict") return;
    const problem = textProblem(draft.title.trim(), skill ? "a name" : "a title");
    const unclear = skill ? descriptionProblem(draft.description) : "";
    setTitleError(problem);
    setDescriptionError(unclear);
    if (problem) return titleRef.current?.focus();
    if (unclear) return descriptionRef.current?.focus();
    if (new TextEncoder().encode(draft.body).length > MAX_BODY) return setStatus({ step: "error", text: "The body is larger than 256 KiB." });
    const path = base ? entryPath(base.id, "/revisions") : "/global/entries";
    const payload = {
      ...(base ? { expected_revision: base.revision } : { kind: draft.kind }),
      title: draft.title.trim(),
      ...(skill ? { description: draft.description } : {}),
      body: draft.body,
    };
    // The same request keeps its key, so retrying an uncertain save never writes twice; any change gets a new key.
    const req = JSON.stringify([path, payload]);
    if (attempt.current?.req !== req) attempt.current = { req, key: `ui-global-${crypto.randomUUID()}` };
    saving.current = true;
    setStatus({ step: "saving" });
    try {
      const res = await api<GlobalEntry>(path, { method: "POST", body: payload, headers: { "Idempotency-Key": attempt.current.key } });
      attempt.current = null;
      if (mounted.current) onDirty(false);
      onSaved(res, mounted.current);
    } catch (err) {
      if (!mounted.current) return;
      if (err instanceof ApiError && err.status === 409 && base && err.currentRevision) loadLatest(base.id, err.message.replace(/^conflict: /, ""));
      else if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) setStatus({ step: "uncertain" });
      else setStatus({ step: "error", text: message(err) });
    } finally {
      saving.current = false;
    }
  }

  function loadLatest(id: string, text: string) {
    const req = ++latestReq.current;
    setStatus({ step: "conflict", text });
    const now = () => mounted.current && req === latestReq.current;
    api<GlobalEntry>(entryPath(id)).then(
      (latest) => now() && setStatus({ step: "conflict", text, latest }),
      (e2) => now() && setStatus({ step: "conflict", text, loadError: message(e2) }),
    );
  }

  function keepDraft(latest: GlobalEntry) {
    latestReq.current++;
    setBase(latest);
    setRebased(latest.revision);
    setStatus({ step: "idle" });
  }

  function takeLatest(latest: GlobalEntry) {
    if (dirty && !confirm(`Replace your draft with r${latest.revision}? Your unsaved changes will be lost.`)) return;
    latestReq.current++;
    setBase(latest);
    setDraft(fromEntry(latest));
    setRebased(0);
    setStatus({ step: "idle" });
  }

  function discard() {
    if (dirty && !confirm("Discard your unsaved draft? It is not stored anywhere else.")) return;
    onDirty(false);
    onClose();
  }

  const busy = status.step === "saving";
  const noun = LABEL[draft.kind].toLowerCase();
  const heading = base ? `Edit ${noun}` : `New global ${noun}`;
  return (
    <form className="editor doc" aria-label={heading} noValidate onSubmit={save} onKeyDown={saveShortcut}>
      {!base && (
        <div className="head">
          <h1 id="global-title" className="kicker" tabIndex={-1}>{heading}</h1>
        </div>
      )}
      <p className="hint privacy" id="global-privacy">Clients with access to Global can read this entry and earlier revisions, and those with full access can change it.</p>
      {rebased > 0 && status.step === "idle" && <p className="note" role="status">Your draft is now based on r{rebased}. Saving replaces r{rebased} with your draft.</p>}
      {base && latestRevision !== undefined && latestRevision > base.revision && (status.step === "idle" || status.step === "error") && (
        <p className="note stale" role="status">
          r{latestRevision} was saved after r{base.revision}, the revision your draft is based on. Your draft is unchanged; saving will stop and show
          both.{" "}
          <button type="button" className="link strong" onClick={() => loadLatest(base.id, `r${latestRevision} was saved after r${base.revision}, the revision your draft is based on`)}>
            Compare now
          </button>
        </p>
      )}

      <label htmlFor="global-title-field" className="sr-only">{skill ? "Name" : "Title"}</label>
      <TitleField
        id="global-title-field"
        ref={titleRef}
        placeholder={skill ? "Name" : "Title"}
        value={draft.title}
        readOnly={busy}
        aria-invalid={!!titleError}
        aria-describedby={titleError ? "global-title-error" : undefined}
        onValue={(v) => set({ title: v })}
      />
      {titleError && <p id="global-title-error" className="field-error">{titleError}</p>}
      {skill && (
        <>
          <label htmlFor="global-description">When to use it</label>
          <textarea
            id="global-description"
            ref={descriptionRef}
            className="field"
            rows={2}
            required
            value={draft.description}
            readOnly={busy}
            aria-invalid={!!descriptionError}
            aria-describedby={descriptionError ? "global-description-error" : undefined}
            onChange={(e) => set({ description: e.target.value })}
          />
          {descriptionError && <p id="global-description-error" className="field-error">{descriptionError}</p>}
        </>
      )}

      <MarkdownField value={draft.body} onValue={(v) => set({ body: v })} preview={preview} onPreview={setPreview} disabled={busy}>
        <textarea
          id="global-body"
          className="source"
          aria-label="Body"
          aria-describedby="global-privacy global-body-help"
          placeholder={skill ? "Write the instructions…" : "Write the entry…"}
          value={draft.body}
          spellCheck
          readOnly={busy}
          onChange={(e) => set({ body: e.target.value })}
        />
      </MarkdownField>
      <WritingHelp id="global-body-help">{skill && PAGES_HELP}</WritingHelp>

      {status.step === "error" && <p role="alert" className="error">Not saved: {status.text}</p>}
      {status.step === "uncertain" && (
        <p role="alert" className="error">
          Cellar did not confirm the save, so it may or may not have been stored. Your draft is kept. Save again to retry: the identical request is
          never applied twice.
        </p>
      )}
      {status.step === "conflict" && (
        <section role="alert" aria-labelledby="global-conflict" className="conflict error-box">
          <h2 id="global-conflict">This entry changed while you were editing</h2>
          <p>{status.text}. Nothing was overwritten and your draft is kept. Compare before you choose.</p>
          {status.loadError && (
            <p>
              Could not load the latest revision: {status.loadError}{" "}
              <button type="button" className="link strong" onClick={() => loadLatest(base!.id, status.text)}>Try again</button>
            </p>
          )}
          {!status.latest && !status.loadError && <p role="status">Loading the latest revision…</p>}
          {status.latest && (
            <>
              <div className="diff">
                <figure className="panel" aria-label={`Latest r${status.latest.revision}`}>
                  <figcaption>Latest r{status.latest.revision} by {status.latest.author.name}{status.latest.removed ? " (removes the entry)" : ""}</figcaption>
                  <div className="body"><strong>{status.latest.title}</strong>{"\n\n"}{skill && `When to use it: ${status.latest.description}\n\n`}{status.latest.body}</div>
                </figure>
                <figure className="panel" aria-label="Your draft">
                  <figcaption>Your draft</figcaption>
                  <div className="body"><strong>{draft.title}</strong>{"\n\n"}{skill && `When to use it: ${draft.description}\n\n`}{draft.body}</div>
                </figure>
              </div>
              {status.latest.removed ? (
                <p>r{status.latest.revision} removed this entry. Copy your draft, then restore the entry before editing it again.</p>
              ) : (
                <div className="actions">
                  <button type="button" className="secondary" onClick={() => keepDraft(status.latest!)}>Keep my draft over r{status.latest.revision}</button>
                  <button type="button" className="secondary" onClick={() => takeLatest(status.latest!)}>Use r{status.latest.revision} instead of my draft</button>
                </div>
              )}
            </>
          )}
        </section>
      )}

      <div className="actions">
        <button disabled={busy || status.step === "conflict"}>
          {busy ? "Saving…" : status.step === "uncertain" ? "Retry save" : base ? "Save revision" : `Create ${noun}`}
        </button>
        <button type="button" className="secondary" onClick={discard} disabled={busy}>{dirty ? "Discard draft" : "Close"}</button>
        <span className="muted small right" aria-live="polite">{dirty ? "Unsaved changes" : base ? "No changes" : ""}</span>
      </div>
    </form>
  );
}
