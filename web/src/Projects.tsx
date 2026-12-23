import { useEffect, useRef, useState, type FormEvent } from "react";
import { ApiError, DOWNLOAD, p, type Api, type Project } from "./api";
import { Icon, Loaded, message, textProblem, useLoad } from "./ui";

// Everything in one ZIP of files that open without Cellar.
export function Download({ direct, fetchZip }: { direct: boolean; fetchZip: () => Promise<Blob> }) {
  const [state, setState] = useState<"" | "busy" | { error: string }>("");
  async function get() {
    setState("busy");
    try {
      const url = URL.createObjectURL(await fetchZip());
      const a = Object.assign(document.createElement("a"), { href: url, download: "cellar.zip" });
      a.click();
      setTimeout(() => URL.revokeObjectURL(url), 60_000);
      setState("");
    } catch (err) {
      setState({ error: message(err) });
    }
  }
  return (
    <section aria-labelledby="export-title" className="account">
      <div className="cap"><h2 id="export-title">Export</h2></div>
      <p className="hint">
        A ZIP with Global and every project as files that open anywhere: Markdown, canvases for Obsidian and your artifacts. It includes your private notes, and leaves out earlier revisions and the trash.
      </p>
      <div className="actions">
        {direct ? (
          <a className="button secondary" href={DOWNLOAD} download>Download ZIP</a>
        ) : (
          <button className="secondary" disabled={state === "busy"} onClick={get}>{state === "busy" ? "Preparing…" : "Download ZIP"}</button>
        )}
      </div>
      {typeof state === "object" && <p role="alert" className="error">Not downloaded: {state.error}</p>}
    </section>
  );
}

// Every project: renaming one, and moving it to the trash.
export function Projects({ api, projects, onDeleted, onNew }: { api: Api; onNew: () => void; projects: ReturnType<typeof useLoad<Project[]>>; onDeleted: (id: string) => void }) {
  const [editing, setEditing] = useState("");
  const [asked, setAsked] = useState<Project | null>(null);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (asked) box.current?.focus();
  }, [asked]);
  const ask = (x: Project | null) => (setResult(null), setEditing(""), setAsked(x));

  async function remove(x: Project) {
    setBusy(true);
    try {
      await api(p(x.id), { method: "DELETE" }).catch((err) => {
        if (!(err instanceof ApiError && err.status === 404)) throw err; // already gone: an earlier try got through
      });
      ask(null);
      setResult({ ok: true, text: `Moved ${x.name} to the trash.` });
      onDeleted(x.id);
    } catch (err) {
      setResult({ ok: false, text: `Could not delete ${x.name}: ${message(err)} Trying again is safe.` });
    } finally {
      setBusy(false);
      projects.reload();
    }
  }

  return (
    <div>
      <div className="cap">
        <h2>Projects</h2>
        <button className="link cap-action" onClick={onNew}><Icon name="add" />New project</button>
      </div>
      <p className="hint">Agents reach a project by its slug.</p>
      {result && <p role={result.ok ? "status" : "alert"} className={result.ok ? "success" : "error"}>{result.text}</p>}
      <Loaded state={projects} what="projects" empty="No projects yet.">
        {(all) => (
          <ul className="lines" aria-label="Projects">
            {all.map((x) => (
              <li key={x.id} className="line">
                <div className="entry-line">
                  <div>
                    <span className="ref-title clamp" title={x.name}>{x.name}</span>
                    <small className="mono cut">{x.slug}</small>
                  </div>
                  {asked?.id !== x.id && editing !== x.id && (
                    <>
                      <button className="secondary small" disabled={busy} aria-label={`Rename ${x.name}`} onClick={() => (ask(null), setEditing(x.id))}>Rename</button>
                      <button className="secondary small" disabled={busy} aria-label={`Delete ${x.name}…`} onClick={() => ask(x)}>Delete…</button>
                    </>
                  )}
                </div>
                {editing === x.id && (
                  <Rename
                    api={api}
                    x={x}
                    onDone={(saved) => {
                      setEditing("");
                      if (!saved) return;
                      setResult({ ok: true, text: `Saved ${saved.name}.` });
                      projects.reload();
                    }}
                  />
                )}
                {asked?.id === x.id && (
                  <div role="alertdialog" aria-labelledby="delete-q" aria-describedby="delete-effect" tabIndex={-1} ref={box} className="confirm" onKeyDown={(e) => e.key === "Escape" && !busy && ask(null)}>
                    <p id="delete-q"><strong>Move {x.name} to the trash?</strong></p>
                    <p id="delete-effect">Everything in it disappears and its artifact pages stop working. You can restore it from Trash for 30 days.</p>
                    <div className="actions">
                      <button className="danger" disabled={busy} onClick={() => remove(x)}>{busy ? "Moving…" : "Move to trash"}</button>
                      <button className="secondary" disabled={busy} onClick={() => ask(null)}>Cancel</button>
                    </div>
                  </div>
                )}
              </li>
            ))}
          </ul>
        )}
      </Loaded>
    </div>
  );
}

// The slug is part of the project's address and what agents call it, so changing it asks for a second look.
function Rename({ api, x, onDone }: { api: Api; x: Project; onDone: (saved: Project | null) => void }) {
  const [name, setName] = useState(x.name);
  const [slug, setSlug] = useState(x.slug);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function save(e: FormEvent) {
    e.preventDefault();
    const problem = textProblem(name.trim(), "a name");
    if (problem) return setError(problem);
    setBusy(true);
    setError("");
    try {
      onDone(await api<Project>(p(x.id), { method: "PUT", body: { name: name.trim(), slug: slug.trim() } }));
    } catch (err) {
      setError(err instanceof ApiError && err.status === 409 ? `The slug “${slug}” is already used.` : message(err).replace(/^invalid: /, ""));
      setBusy(false);
    }
  }
  return (
    <form className="confirm" aria-label={`Rename ${x.name}`} noValidate onSubmit={save} onKeyDown={(e) => e.key === "Escape" && !busy && onDone(null)}>
      <label htmlFor="rename-name">Name</label>
      <input id="rename-name" autoFocus value={name} maxLength={200} autoComplete="off" disabled={busy} onChange={(e) => setName(e.target.value)} />
      <label htmlFor="rename-slug">Slug</label>
      <input id="rename-slug" className="mono" value={slug} maxLength={64} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={busy} aria-describedby="rename-help" onChange={(e) => setSlug(e.target.value)} />
      <p id="rename-help" className="hint">{slug.trim() === x.slug ? "Agents reach the project by its slug." : `Agents and links that use “${x.slug}” stop finding the project.`}</p>
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions">
        <button disabled={busy}>{busy ? "Saving…" : "Save"}</button>
        <button type="button" className="secondary" disabled={busy} onClick={() => onDone(null)}>Cancel</button>
      </div>
    </form>
  );
}
