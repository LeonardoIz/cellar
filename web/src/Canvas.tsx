import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { ApiError, o, p, type Api, type CanvasObject, type CellarObject, type Reference } from "./api";
import { CanvasBoard, naturalSize, type CardInfo } from "./CanvasBoard";
import * as M from "./canvasModel";
import type { El } from "./canvasModel";
import { PRIVACY, PrivacyChoice } from "./Editor";
import { useAttach } from "./media";
import { Loaded, message, textProblem, useLoad } from "./ui";

type Props = {
  api: Api;
  projectId: string;
  type: "document" | "note";
  onDirty: (dirty: boolean) => void;
  onSaved: (obj: CellarObject, stillOpen: boolean) => void;
  onDiscard: () => void;
};

// Creates an empty canvas, which then opens in the visual editor.
export function NewCanvas({ api, projectId, type: initial, onDirty, onSaved, onDiscard }: Props) {
  const [type, setType] = useState(initial);
  const [title, setTitle] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState<"idle" | "saving" | "uncertain">("idle");
  const input = useRef<HTMLInputElement>(null);
  const attempt = useRef<{ req: string; key: string } | null>(null);
  const mounted = useRef(true);
  const dirty = title.trim() !== "";
  const busy = status === "saving";

  useEffect(() => {
    mounted.current = true;
    input.current?.focus();
    return () => void (mounted.current = false);
  }, []);
  useEffect(() => onDirty(dirty), [dirty, onDirty]);

  async function save(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    const problem = textProblem(title.trim(), "a title");
    if (problem) return setError(problem), input.current?.focus();
    const payload = { type, title: title.trim(), canvas: { version: 1, elements: [] } };
    // An unconfirmed creation is retried with the same key, so it never creates two canvases.
    const req = JSON.stringify(payload);
    if (attempt.current?.req !== req) attempt.current = { req, key: `ui-canvas-${crypto.randomUUID()}` };
    setError("");
    setStatus("saving");
    try {
      const res = await api<CellarObject>(p(projectId, "/canvases"), { method: "POST", body: payload, headers: { "Idempotency-Key": attempt.current.key } });
      if (mounted.current) onDirty(false);
      onSaved({ ...res, format: "canvas" }, mounted.current);
    } catch (err) {
      if (!mounted.current) return;
      if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) return setStatus("uncertain");
      setStatus("idle");
      setError(message(err));
    }
  }

  function discard() {
    if (dirty && !confirm("Discard this new canvas? Its title is not stored anywhere else.")) return;
    onDirty(false);
    onDiscard();
  }

  return (
    <form className="editor doc" aria-label="New canvas" noValidate onSubmit={save}>
      <div className="head">
        <h1 className="kicker">New canvas</h1>
      </div>
      <PrivacyChoice value={type} onChange={setType} disabled={busy} />
      <p className="hint privacy sr-only">{PRIVACY[type]}</p>
      <label htmlFor="canvas-title" className="sr-only">Title</label>
      <input
        id="canvas-title"
        className="title-field"
        placeholder="Title"
        ref={input}
        value={title}
        maxLength={200}
        autoComplete="off"
        readOnly={busy}
        aria-invalid={!!error}
        onChange={(e) => setTitle(e.target.value)}
      />
      <p className="hint">It opens empty in the visual editor.</p>
      {error && <p role="alert" className="error">Not created: {error}</p>}
      {status === "uncertain" && (
        <p role="alert" className="error">
          Cellar did not confirm the creation, so it may or may not exist. Create again to retry: the identical request is never applied twice.
        </p>
      )}
      <div className="actions">
        <button disabled={busy}>{busy ? "Creating…" : status === "uncertain" ? "Retry" : "Create canvas"}</button>
        <button type="button" className="secondary" onClick={discard} disabled={busy}>{dirty ? "Discard" : "Close"}</button>
      </div>
    </form>
  );
}

// What a card shows: the reference the server resolved for this exact citation, else what the owner picked in this
// session, else any reference to the same entry.
export function cardInfoFrom(refs: Reference[] | null, picked: Record<string, CardInfo> = {}) {
  return (e: El): CardInfo | undefined => {
    const exact = refs?.find((r) => r.object_id === e.object_id && r.cited_revision === e.revision && (r.section ?? "") === (e.section ?? ""));
    const any = exact ?? (e.object_id ? picked[e.object_id] : undefined) ?? refs?.find((r) => r.object_id === e.object_id);
    if (!any) return undefined;
    return "cited_revision" in any ? { title: any.title, type: any.type, current_revision: any.current_revision, removed: any.removed, project: any.project } : any;
  };
}

const canvasPath = (projectId: string, id: string, revision?: number) => o(projectId, id, `/canvas${revision ? `?revision=${revision}` : ""}`);

// A read-only canvas, for any revision: historical and removed ones included. Pan, zoom, full screen and export only.
export function CanvasView({ api, projectId, obj }: { api: Api; projectId: string; obj: CellarObject }) {
  const c = useLoad(() => api<CanvasObject>(canvasPath(projectId, obj.id, obj.revision)), [api, projectId, obj.id, obj.revision], true);
  if (c.error)
    return (
      <div className="note row spread">
        <p>The visual canvas could not be loaded: {message(c.error)}</p>
        <button className="secondary small" onClick={c.reload}>Try again</button>
      </div>
    );
  if (!c.data?.canvas.elements.length) return null; // the canvas text below says it is empty
  return <CanvasBoard key={c.data.revision} api={api} projectId={projectId} title={c.data.title} elements={c.data.canvas.elements} cardInfo={cardInfoFrom(c.data.references)} readOnly />;
}

type EditorProps = {
  api: Api;
  projectId: string;
  projectName: string; // named where uploading images asks for consent
  base: CellarObject;
  latestRevision?: number; // newest revision announced by live updates
  onDirty: (dirty: boolean) => void;
  onSaved: (x: CanvasObject) => void; // each revision the editor moves to, saved here or adopted from elsewhere; it stays open
  onClose: () => void;
};

// Loads the current revision of the canvas, then edits it.
export function CanvasEditor(props: EditorProps) {
  const { api, projectId, base } = props;
  const first = useLoad(() => api<CanvasObject>(canvasPath(projectId, base.id)), [api, projectId, base.id]);
  return (
    <Loaded state={first} what="canvas">
      {(x) => x.removed ? (
        <div role="alert" className="error-box">
          <p>This canvas was deleted before the editor opened.</p>
          <button onClick={props.onClose}>Back to history</button>
        </div>
      ) : <Workbench {...props} initial={x} />}
    </Loaded>
  );
}

type History = { past: El[][]; present: El[]; future: El[][] };
type Status =
  | { step: "idle"; text?: string }
  | { step: "saving" }
  | { step: "error"; text: string }
  | { step: "uncertain" };

const MAX_UNDO = 200;

// The draft lives only in this component: never in storage. Saving sends the difference from the revision it started
// from as one batch with expected_revision, so a write elsewhere meanwhile is a conflict, never overwritten.
function Workbench({ api, projectId, projectName, initial, latestRevision, onDirty, onSaved, onClose }: EditorProps & { initial: CanvasObject }) {
  const [server, setServer] = useState(initial);
  const [title, setTitle] = useState(initial.title);
  const [hist, setHist] = useState<History>({ past: [], present: initial.canvas.elements, future: [] });
  const [status, setStatus] = useState<Status>({ step: "idle" });
  const [conflict, setConflict] = useState<CanvasObject | null>(null); // a newer revision seen while the draft was dirty
  const [picked, setPicked] = useState<Record<string, CardInfo>>({});
  const lastMerge = useRef<string | undefined>(undefined);
  const attempt = useRef<{ req: string; key: string } | null>(null);
  const mounted = useRef(true);
  const titleRef = useRef<HTMLInputElement>(null);
  const els = hist.present;
  const change = useMemo(() => M.diff(server.canvas.elements, els), [server, els]);
  const titleChanged = title.trim() !== server.title;
  const dirty = titleChanged || change.upsert.length > 0 || change.delete.length > 0 || change.front.length > 0;
  const dirtyRef = useRef(dirty);
  dirtyRef.current = dirty;
  const busy = status.step === "saving";

  // Pasted, dropped or chosen images are uploaded with the owner's consent and land where they were dropped, one step
  // apart. Their upload outlasts other edits, so each is added to the draft as it is by then.
  const [uploading, setUploading] = useState(false);
  const landing = useRef({ x: 0, y: 0 });
  const files = useAttach({ api, projectId, projectName, isPrivate: initial.type === "note", place: "canvas", onUploading: setUploading }, (a, file) => {
    const { x, y } = landing.current;
    landing.current = { x: x + 24, y: y + 24 };
    void naturalSize(file).then((size) => {
      if (!mounted.current) return;
      const el = M.make("image", x, y, { artifact_id: a.id, revision: a.revision, text: a.filename }, size);
      lastMerge.current = undefined;
      setHist((h) => (h.present.length >= M.LIMITS.elements ? h : { past: [...h.past, h.present].slice(-MAX_UNDO), present: [...h.present, el], future: [] }));
    });
  });

  useEffect(() => {
    mounted.current = true;
    return () => void (mounted.current = false);
  }, []);
  useEffect(() => onDirty(dirty || uploading), [dirty, uploading, onDirty]);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  function edit(next: El[], merge?: string) {
    const merging = merge !== undefined && merge === lastMerge.current;
    lastMerge.current = merge;
    setHist((h) => (merging ? { ...h, present: next, future: [] } : { past: [...h.past, h.present].slice(-MAX_UNDO), present: next, future: [] }));
  }
  const undo = () => ((lastMerge.current = undefined), setHist((h) => (h.past.length ? { past: h.past.slice(0, -1), present: h.past.at(-1)!, future: [h.present, ...h.future] } : h)));
  const redo = () => ((lastMerge.current = undefined), setHist((h) => (h.future.length ? { past: [...h.past, h.present], present: h.future[0], future: h.future.slice(1) } : h)));

  // Replaces the draft with x: after a refresh while clean, or when the owner discards theirs for it.
  function adopt(x: CanvasObject, text?: string) {
    lastMerge.current = undefined;
    onSaved(x);
    setServer(x);
    setTitle(x.title);
    setHist({ past: [], present: x.canvas.elements, future: [] });
    setConflict(null);
    setStatus({ step: "idle", text });
  }

  // Another agent saved meanwhile: a clean editor follows it at once, a dirty one keeps the draft and asks.
  useEffect(() => {
    if (!latestRevision || latestRevision <= server.revision || busy || (conflict && conflict.revision >= latestRevision)) return;
    let live = true;
    api<CanvasObject>(canvasPath(projectId, server.id)).then(
      (x) => {
        if (!live || x.revision <= server.revision) return;
        if (dirtyRef.current || x.removed) setConflict(x);
        else adopt(x, `Updated to r${x.revision}, saved by ${x.author.name}.`);
      },
      () => {},
    );
    return () => void (live = false);
  }, [latestRevision, server.revision, busy]);

  async function save() {
    if (busy || conflict || server.removed || !dirty) return;
    const problem = textProblem(title.trim(), "a title");
    if (problem) return setStatus({ step: "error", text: problem }), titleRef.current?.focus();
    const body = {
      expected_revision: server.revision,
      ...(titleChanged ? { title: title.trim() } : {}),
      ...(change.upsert.length ? { upsert: change.upsert } : {}),
      ...(change.delete.length ? { delete: change.delete } : {}),
      ...(change.front.length ? { front: change.front } : {}),
    };
    // The same request keeps its key, so retrying an unconfirmed save never writes twice.
    const req = JSON.stringify([server.id, body]);
    if (attempt.current?.req !== req) attempt.current = { req, key: `ui-canvas-${crypto.randomUUID()}` };
    const sent = els;
    lastMerge.current = undefined;
    setStatus({ step: "saving" });
    try {
      const res = await api<CanvasObject>(canvasPath(projectId, server.id), { method: "POST", body, headers: { "Idempotency-Key": attempt.current.key } });
      attempt.current = null;
      if (!mounted.current) return;
      onSaved(res);
      setServer(res);
      // The server pins revisions; edits made while saving stay in the draft, measured against the new revision.
      setHist((h) => (h.present === sent ? { ...h, present: res.canvas.elements } : h));
      setTitle((t) => (t.trim() === (body.title ?? server.title) ? res.title : t));
      setStatus({ step: "idle", text: `Saved as r${res.revision}.` });
    } catch (err) {
      if (!mounted.current) return;
      if (err instanceof ApiError && err.status === 409) {
        setStatus({ step: "idle" });
        api<CanvasObject>(canvasPath(projectId, server.id)).then(
          (x) => mounted.current && (x.revision > server.revision ? setConflict(x) : setStatus({ step: "error", text: message(err) })),
          (e2) => mounted.current && setStatus({ step: "error", text: `${message(err)} The latest revision could not be loaded: ${message(e2)}` }),
        );
      } else if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) setStatus({ step: "uncertain" });
      else setStatus({ step: "error", text: message(err) });
    }
  }

  function keepMine(latest: CanvasObject) {
    const r = M.rebase(server.canvas.elements, els, latest.canvas.elements);
    lastMerge.current = undefined;
    onSaved(latest);
    setServer(latest);
    // Undo must never put the pre-merge snapshot back over another author's edits.
    const delta = M.diff(latest.canvas.elements, r.elements);
    const past = delta.upsert.length || delta.delete.length || delta.front.length ? [latest.canvas.elements] : [];
    setHist({ past, present: r.elements, future: [] });
    if (!titleChanged) setTitle(latest.title);
    setConflict(null);
    const clash = r.clashes === 1 ? " 1 element changed on both sides keeps your version." : r.clashes ? ` ${r.clashes} elements changed on both sides keep your version.` : "";
    setStatus({ step: "idle", text: `Your changes now apply on top of r${latest.revision}.${clash} Review them, then save.` });
  }

  function takeTheirs(latest: CanvasObject) {
    if (!confirm(`Discard your unsaved changes and load r${latest.revision}?`)) return;
    adopt(latest, `Loaded r${latest.revision}.`);
  }

  const shared = server.type !== "note";
  return (
    <section
      className="canvas-editor"
      aria-label="Canvas editor"
      onKeyDown={(e) => {
        if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") e.preventDefault(), save();
      }}
    >
      <div className="canvas-head">
        <input
          ref={titleRef}
          className="canvas-title"
          aria-label="Canvas title"
          value={title}
          maxLength={200}
          autoComplete="off"
          readOnly={busy}
          onChange={(e) => setTitle(e.target.value)}
        />
        <span className="canvas-state muted small" role="status">
          {busy ? "Saving…" : dirty ? "Unsaved changes" : status.step === "idle" && status.text ? status.text : `r${server.revision}`}
        </span>
        <button onClick={save} disabled={!dirty || busy || !!conflict || server.removed}>{busy ? "Saving…" : status.step === "uncertain" ? "Retry save" : "Save"}</button>
        <button className="secondary" onClick={onClose}>Done</button>
      </div>
      <p className={shared ? "hint privacy" : "hint privacy privacy-private"}>
        {shared ? "Shared canvas: every connected client can read it." : "Private canvas: only you can see it."}
      </p>
      {conflict &&
        (conflict.removed ? (
          <div role="alert" className="error-box">
            <p>This canvas was deleted, so your draft cannot be saved. Export it to keep a copy, then restore the canvas from Settings, Trash.</p>
          </div>
        ) : (
          <div role="alert" className="error-box">
            <p>
              r{conflict.revision} was saved by {conflict.author.name} while you edited r{server.revision}. Your draft is kept.
            </p>
            <div className="actions">
              <button className="small" onClick={() => keepMine(conflict)}>Apply my changes to r{conflict.revision}</button>
              <button className="secondary small" onClick={() => takeTheirs(conflict)}>Discard mine and load r{conflict.revision}</button>
            </div>
          </div>
        ))}
      {status.step === "error" && <p role="alert" className="error">Not saved: {status.text}</p>}
      {status.step === "uncertain" && (
        <p role="alert" className="error">Cellar did not confirm the save, so it may or may not be stored. Save again to retry: the identical request is never applied twice.</p>
      )}
      {status.step === "idle" && status.text && dirty && <p role="status" className="hint">{status.text}</p>}
      <CanvasBoard
        api={api}
        projectId={projectId}
        title={title.trim() || server.title}
        elements={els}
        cardInfo={cardInfoFrom(server.references, picked)}
        onChange={edit}
        history={{ undo, redo, canUndo: hist.past.length > 0, canRedo: hist.future.length > 0 }}
        files={{ note: files.note, panel: files.panel, choose: (at) => ((landing.current = at), files.choose()), stage: (list, at) => ((landing.current = at), void files.stage(list)) }}
        picking={{ selfId: server.id, canvasType: server.type, onCardInfo: (id, info) => setPicked((m) => ({ ...m, [id]: info })) }}
      />
    </section>
  );
}
