import { useEffect, useRef, useState, type FormEvent } from "react";
import { ApiError, o, p, type Api, type ArtifactReference, type CellarObject, type Change, type Reference, type Project } from "./api";
import { LinkTextarea } from "./LinkTextarea";
import { MarkdownField, Modes, saveShortcut, TitleField, WritingHelp } from "./Prose";
import { foreign, MAX_REFERENCES, pinnedArtifacts, ReferencePicker } from "./References";
import { descriptionProblem, message, NOUN, PAGES_HELP, textProblem } from "./ui";

export type ObjectType = "document" | "note" | "finding" | "decision" | "handoff" | "skill";
// canvas: a new, empty canvas of that type (document shared, note private), created by NewCanvas instead of this editor.
export type EditTarget = { type: ObjectType } | { base: CellarObject } | { canvas: "document" | "note" };

type Props = {
  api: Api;
  projectId: string;
  projectName: string; // named where attaching files asks for consent
  target: EditTarget;
  onDirty: (dirty: boolean) => void;
  latestRevision?: number; // newest revision of the base object announced by live updates
  onSaved: (obj: CellarObject, stillOpen: boolean) => void;
  onDiscard: () => void;
  onRead?: () => void; // shows the saved entry while this draft waits, hidden
};

type Status =
  | { step: "idle" }
  | { step: "saving" }
  | { step: "error"; text: string }
  | { step: "uncertain" }
  | { step: "conflict"; text: string; latest?: CellarObject; loadError?: string };

type Draft = { title: string; body: string; progress: string; nextAction: string; description: string; refs: Reference[]; artifacts: ArtifactReference[] };
type Errors = { title?: string; progress?: string; nextAction?: string; description?: string };

const MAX_BODY = 256 * 1024;
const MAX_FIELD = 4000;

export const PRIVACY: Record<ObjectType, string> = {
  note: "Private. Only you can see it; agents never receive it.",
  document: "Shared. Every connected client can read it.",
  finding: "Shared. Every connected client can read it. Let the title state the finding.",
  decision: "Shared. Every connected client can read it. Let the title state the decision.",
  handoff: "Shared. Every connected client can read it and resume from it.",
  skill: "Shared. Agents that work in this project see its name and when to use it, and read the rest when a task matches.",
};

const fromObject = (x: CellarObject | null): Draft => ({
  title: x?.title ?? "",
  body: x?.body ?? "",
  progress: x?.fields?.progress ?? "",
  nextAction: x?.fields?.next_action ?? "",
  description: x?.fields?.description ?? "",
  refs: x?.references ?? [],
  artifacts: x?.artifacts ?? [],
});

// The write body for a draft. The fields of a handoff or a skill come from the form; any other stored fields are kept as they were.
function content(type: ObjectType, base: CellarObject | null, d: Draft) {
  const fields: Record<string, string> = { ...base?.fields };
  if (type === "handoff") {
    fields.next_action = d.nextAction;
    if (d.progress.trim()) fields.progress = d.progress;
    else delete fields.progress;
  }
  if (type === "skill") fields.description = d.description;
  return {
    title: d.title,
    body: d.body,
    ...(Object.keys(fields).length ? { fields } : {}),
    ...(d.refs.length
      ? { references: d.refs.map((r) => ({ object_id: r.object_id, revision: r.cited_revision, ...(r.section ? { section: r.section } : {}) })) }
      : {}),
    ...pinnedArtifacts(d.artifacts),
  };
}

const runes = (s: string) => [...s].length;

// Drafts live only in this component's state: never in storage. Leaving with unsaved text asks first (App and beforeunload).
export function Editor({ api, projectId, projectName, target, onDirty, latestRevision, onSaved, onDiscard, onRead }: Props) {
  const [base, setBase] = useState<CellarObject | null>("base" in target ? target.base : null);
  const [chosen, setChosen] = useState<ObjectType>("type" in target ? target.type : "document");
  const type = (base?.type ?? chosen) as ObjectType;
  const privacyChoice = !base && (chosen === "document" || chosen === "note"); // only at creation: never changes who can read an entry
  const [draft, setDraft] = useState<Draft>(() => fromObject(base));
  const { title, body, progress, nextAction, description, refs, artifacts } = draft;
  const privateRefs = refs.some((r) => r.type === "note");
  const set = (patch: Partial<Draft>) => setDraft((d) => ({ ...d, ...patch }));
  const [preview, setPreview] = useState(false);
  const [errors, setErrors] = useState<Errors>({});
  const [status, setStatus] = useState<Status>({ step: "idle" });
  const [rebased, setRebased] = useState(0);
  const titleRef = useRef<HTMLTextAreaElement>(null);
  const progressRef = useRef<HTMLTextAreaElement>(null);
  const nextRef = useRef<HTMLTextAreaElement>(null);
  const descriptionRef = useRef<HTMLTextAreaElement>(null);
  const attempt = useRef<{ req: string; key: string } | null>(null);
  const saving = useRef(false);
  const [uploading, setUploading] = useState(false);
  const latestReq = useRef(0); // only the newest load of the latest revision may update the conflict
  const mounted = useRef(true);
  // Every edited part counts: title, body, handoff fields and pinned references.
  const dirty = JSON.stringify(content(type, base, draft)) !== JSON.stringify(content(type, base, fromObject(base)));
  const noun = NOUN[type];
  const handoff = type === "handoff";
  const skill = type === "skill";
  const long = type === "document" || type === "note" || skill; // the body is the content, not an optional detail

  useEffect(() => {
    mounted.current = true;
    titleRef.current?.focus();
    return () => {
      mounted.current = false;
    };
  }, []);
  useEffect(() => onDirty(dirty || uploading), [dirty, uploading, onDirty]);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  // Mirrors the server's checks so most mistakes show before the request; the server still decides.
  function validate(): Errors {
    const next: Errors = { title: textProblem(title.trim(), handoff ? "an objective" : skill ? "a name" : "a title") };
    if (handoff) {
      if (runes(progress) > MAX_FIELD) next.progress = `Use at most ${MAX_FIELD} characters.`;
      next.nextAction = !nextAction.trim() ? "Enter the next action." : runes(nextAction) > MAX_FIELD ? `Use at most ${MAX_FIELD} characters.` : "";
    }
    if (skill) next.description = descriptionProblem(description);
    return next;
  }

  async function save(e: FormEvent) {
    e.preventDefault();
    if (saving.current || uploading || status.step === "conflict") return;
    const problems = validate();
    setErrors(problems);
    const first = problems.title ? titleRef : problems.progress ? progressRef : problems.nextAction ? nextRef : problems.description ? descriptionRef : null;
    if (first) return first.current?.focus();
    if (new TextEncoder().encode(body).length > MAX_BODY) return setStatus({ step: "error", text: "The body is larger than 256 KiB." });
    if (refs.length > MAX_REFERENCES) return setStatus({ step: "error", text: `Pin at most ${MAX_REFERENCES} references.` });
    if (artifacts.length > MAX_REFERENCES) return setStatus({ step: "error", text: `Pin at most ${MAX_REFERENCES} artifacts.` });

    const path = base ? o(projectId, base.id, "/revisions") : p(projectId, "/objects");
    const write = { ...content(type, base, draft), title: title.trim() };
    const payload = base ? { expected_revision: base.revision, ...write } : { type, ...write };
    // The same request keeps its key, so retrying an uncertain save never writes twice; any change gets a new key.
    const req = JSON.stringify([path, payload]);
    if (attempt.current?.req !== req) attempt.current = { req, key: `ui-save-${crypto.randomUUID()}` };
    const key = attempt.current.key;

    saving.current = true;
    setStatus({ step: "saving" });
    try {
      const res = await api<CellarObject>(path, { method: "POST", body: payload, headers: { "Idempotency-Key": key } });
      attempt.current = null;
      // A save that finishes after this editor closed must not touch the dirty flag of whatever is open now.
      if (mounted.current) onDirty(false);
      onSaved(res, mounted.current);
    } catch (err) {
      if (!mounted.current) return;
      if (err instanceof ApiError && err.status === 409 && base && err.currentRevision) {
        loadLatest(base.id, err.message.replace(/^conflict: /, ""));
      } else if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) {
        setStatus({ step: "uncertain" });
      } else {
        setStatus({ step: "error", text: message(err) });
      }
    } finally {
      saving.current = false;
    }
  }

  function loadLatest(id: string, text: string) {
    const req = ++latestReq.current;
    setStatus({ step: "conflict", text });
    const current = () => mounted.current && req === latestReq.current;
    api<CellarObject>(o(projectId, id)).then(
      (latest) => current() && setStatus({ step: "conflict", text, latest }),
      (e2) => current() && setStatus({ step: "conflict", text, loadError: message(e2) }),
    );
  }

  function keepDraft(latest: CellarObject) {
    latestReq.current++;
    setBase(latest);
    setRebased(latest.revision);
    setStatus({ step: "idle" });
  }

  function takeLatest(latest: CellarObject) {
    if (dirty && !confirm(`Replace your draft with r${latest.revision}? Your unsaved changes, including fields and references, will be lost.`)) return;
    latestReq.current++;
    setBase(latest);
    setDraft(fromObject(latest));
    setRebased(0);
    setStatus({ step: "idle" });
  }

  // A [[link]] pins the entry's current revision once; one already cited, at any revision, is left as it is.
  function link(c: Change, from?: Project) {
    setDraft((d) =>
      d.refs.some((r) => r.object_id === c.object_id) || d.refs.length >= MAX_REFERENCES
        ? d
        : { ...d, refs: [...d.refs, { object_id: c.object_id, type: c.type, title: c.title, cited_revision: c.revision, current_revision: c.revision, outdated: false, removed: false, ...foreign(from, projectId) }] },
    );
  }

  function discard() {
    if (dirty && !confirm("Discard your unsaved draft? It is not stored anywhere else.")) return;
    onDirty(false);
    onDiscard();
  }

  const busy = status.step === "saving";
  const noTitle = handoff ? "Objective" : skill ? "Name" : "Title";
  const blocked = status.step === "conflict";
  const heading = base ? `Edit ${noun}` : `New ${noun}`;
  const fieldProps = (key: keyof Errors, id: string) => ({
    id,
    "aria-invalid": !!errors[key],
    "aria-describedby": errors[key] ? `${id}-error` : undefined,
    readOnly: busy,
  });

  return (
    <form className="editor doc" aria-label={heading} noValidate onSubmit={save} onKeyDown={saveShortcut}>
      <div className="head">
        <h1 className="kicker">{heading}{base && ` (r${base.revision})`}</h1>
        {base && onRead && <Modes mode="edit" editLabel={`Edit ${noun}`} onEdit={() => {}} onRead={onRead} readTitle="Read the saved revision. Your draft stays here." />}
      </div>
      {privacyChoice && <PrivacyChoice value={type} onChange={setChosen} disabled={busy} privateRefs={privateRefs} />}
      <p className={`hint privacy${type === "note" ? " privacy-private" : ""}${privacyChoice ? " sr-only" : ""}`} id="editor-privacy">
        {PRIVACY[type]}
      </p>
      {rebased > 0 && status.step === "idle" && (
        <p className="note" role="status">Your draft is now based on r{rebased}. Saving replaces r{rebased} with your draft.</p>
      )}
      {/* A newer revision never changes the draft: the owner compares and chooses, as after a refused save. */}
      {base && latestRevision !== undefined && latestRevision > base.revision && (status.step === "idle" || status.step === "error") && (
        <p className="note stale" role="status">
          r{latestRevision} of this {noun} was saved after r{base.revision}, the revision your draft is based on. Your draft is unchanged; saving
          will stop and show both.{" "}
          <button type="button" className="link strong" onClick={() => loadLatest(base.id, `r${latestRevision} was saved after r${base.revision}, the revision your draft is based on`)}>
            Compare now
          </button>
        </p>
      )}

      <label htmlFor="editor-title" className="visually-hidden">{noTitle}</label>
      <TitleField {...fieldProps("title", "editor-title")} ref={titleRef} placeholder={noTitle} value={title} onValue={(v) => set({ title: v })} />
      {errors.title && <p id="editor-title-error" className="field-error">{errors.title}</p>}

      {handoff && (
        <>
          <label htmlFor="editor-progress">Progress <span className="muted">(optional)</span></label>
          <textarea
            {...fieldProps("progress", "editor-progress")}
            ref={progressRef}
            className="field"
            rows={3}
            value={progress}
            onChange={(e) => set({ progress: e.target.value })}
          />
          {errors.progress && <p id="editor-progress-error" className="field-error">{errors.progress}</p>}
          <label htmlFor="editor-next">Next action</label>
          <textarea
            {...fieldProps("nextAction", "editor-next")}
            ref={nextRef}
            className="field"
            rows={2}
            required
            value={nextAction}
            onChange={(e) => set({ nextAction: e.target.value })}
          />
          {errors.nextAction && <p id="editor-next-error" className="field-error">{errors.nextAction}</p>}
        </>
      )}

      {skill && (
        <>
          <label htmlFor="editor-description">When to use it</label>
          <textarea
            {...fieldProps("description", "editor-description")}
            ref={descriptionRef}
            className="field"
            rows={2}
            required
            value={description}
            onChange={(e) => set({ description: e.target.value })}
          />
          {errors.description && <p id="editor-description-error" className="field-error">{errors.description}</p>}
        </>
      )}

      <MarkdownField value={body} onValue={(v) => set({ body: v })} preview={preview} onPreview={setPreview} disabled={busy} attach={{ api, projectId, projectName, isPrivate: type === "note", onUploading: setUploading, disabled: busy }}>
        <LinkTextarea
          api={api}
          projectId={projectId}
          sourceType={type}
          selfId={base?.id}
          onLink={link}
          id="editor-body"
          className={long ? "source" : "source short"}
          aria-label={long ? "Body" : "Detail"}
          aria-describedby="editor-body-help editor-privacy"
          placeholder={skill ? "Write the instructions…" : long ? "Write an entry…" : "Add detail…"}
          value={body}
          spellCheck
          readOnly={busy}
          onValue={(v) => set({ body: v })}
        />
      </MarkdownField>
      <WritingHelp id="editor-body-help">
        {skill && `${PAGES_HELP} `}Type [[ to link another entry at its current revision, or [[ with the slug of another project and a colon for one of its entries. Paste or drop images, audio or video to attach them to the project.
      </WritingHelp>

      <ReferencePicker api={api} projectId={projectId} sourceType={type} refs={refs} onChange={(r) => set({ refs: r })} artifacts={artifacts} onArtifacts={(a) => set({ artifacts: a })} disabled={busy} />

      {status.step === "error" && <p role="alert" className="error">Not saved: {status.text}</p>}
      {status.step === "uncertain" && (
        <p role="alert" className="error">
          Cellar did not confirm the save, so it may or may not have been stored. Your draft is kept. Save again to retry: the
          identical request is never applied twice.
        </p>
      )}
      {status.step === "conflict" && (
        <section role="alert" aria-labelledby="conflict-title" className="conflict error-box">
          <h2 id="conflict-title">This {noun} changed while you were editing</h2>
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
                <Snapshot
                  label={`Latest r${status.latest.revision}`}
                  caption={`Latest r${status.latest.revision} by ${status.latest.author.name}${status.latest.removed ? " (removes the entry)" : ""}`}
                  type={type}
                  draft={fromObject(status.latest)}
                />
                <Snapshot label="Your draft" caption="Your draft" type={type} draft={draft} />
              </div>
              {status.latest.removed ? (
                <p>r{status.latest.revision} removed this {noun}. Copy your draft, then restore the {noun} with undo before editing it again.</p>
              ) : (
                <div className="actions">
                  <button type="button" className="secondary" onClick={() => keepDraft(status.latest!)}>
                    Keep my draft over r{status.latest.revision}
                  </button>
                  <button type="button" className="secondary" onClick={() => takeLatest(status.latest!)}>
                    Use r{status.latest.revision} instead of my draft
                  </button>
                </div>
              )}
            </>
          )}
        </section>
      )}

      <div className="actions">
        <button disabled={busy || uploading || blocked}>
          {busy ? "Saving…" : status.step === "uncertain" ? "Retry save" : base ? "Save revision" : `Create ${noun}`}
        </button>
        <button type="button" className="secondary" onClick={discard} disabled={busy || uploading}>
          {dirty ? "Discard draft" : "Close"}
        </button>
        <span className="muted small right" aria-live="polite">{dirty ? "Unsaved changes" : base ? "No changes" : ""}</span>
      </div>
    </form>
  );
}

// Who can read a new Note or Canvas. Private comes first and is the default, so nothing is shared by accident.
export function PrivacyChoice({ value, onChange, disabled, privateRefs }: { value: string; onChange: (t: "note" | "document") => void; disabled?: boolean; privateRefs?: boolean }) {
  return (
    <fieldset className="privacy-choice" disabled={disabled}>
      <legend>Visibility</legend>
      <label>
        <input type="radio" name="privacy" checked={value === "note"} onChange={() => onChange("note")} />
        Private
        <span className="muted">only you</span>
      </label>
      <label>
        <input type="radio" name="privacy" disabled={privateRefs} checked={value === "document"} onChange={() => onChange("document")} />
        Shared
        <span className="muted">with this project’s clients</span>
      </label>
      <p className="hint">Fixed once created.</p>
      {privateRefs && <p className="hint">Remove private references and review the note text before sharing.</p>}
    </fieldset>
  );
}

// One side of the conflict comparison: every part a save would write, so nothing differs unseen.
function Snapshot({ label, caption, type, draft }: { label: string; caption: string; type: ObjectType; draft: Draft }) {
  return (
    <figure className="panel" aria-label={label}>
      <figcaption>{caption}</figcaption>
      <div className="body">
        <strong>{draft.title}</strong>
        {type === "handoff" && `\n\nProgress: ${draft.progress || "not recorded"}\nNext action: ${draft.nextAction}`}
        {type === "skill" && `\n\nWhen to use it: ${draft.description}`}
        {"\n\n"}
        {draft.body}
        {"\n\n"}
        {draft.refs.length
          ? `References:\n${draft.refs.map((r) => `- ${r.title} r${r.cited_revision}${r.section ? ` § ${r.section}` : ""}`).join("\n")}`
          : "No references"}
        {draft.artifacts.length > 0 && `\n\nArtifacts:\n${draft.artifacts.map((a) => `- ${a.filename} r${a.cited_revision}`).join("\n")}`}
      </div>
    </figure>
  );
}
