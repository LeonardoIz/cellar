import { useEffect, useRef, useState } from "react";
import { ApiError, p, type Api, type Artifact, type Citation } from "./api";
import { PageActions, Sharing, usePage, VISIBILITY } from "./ArtifactPage";
import { art, Download, fileSize, Preview, TemporaryLinks, Uploader } from "./artifacts";
import { CitedBy } from "./Detail";
import { dateTimeFormat, Loaded, message, useLoad, useRefresh } from "./ui";

// One artifact: a revision chosen from its history (0 follows the current one), its safe preview, downloads and
// temporary links on demand, and uploads of a new revision against the revision last seen.
export function ArtifactDetail({ api, projectId, artifactId, revision, refresh, entriesRefresh, onRevision, onUploaded, onDeleted, onOpenEntry }: {
  api: Api;
  projectId: string;
  artifactId: string;
  revision: number;
  refresh: number;
  entriesRefresh: number; // changes when entries of this project did: what cites the artifact may differ
  onOpenEntry: (c: Citation) => void;
  onRevision: (n: number) => void;
  onUploaded: (x: Artifact) => void;
  onDeleted: (x: Artifact) => void;
}) {
  const revs = useLoad(
    () => api<{ revisions: Artifact[] }>(p(projectId, `/artifacts/${encodeURIComponent(artifactId)}/revisions`)).then((r) => r.revisions),
    [api, projectId, artifactId],
  );
  useRefresh(refresh, revs.reload);
  const page = usePage(api, projectId, { id: artifactId }, refresh);
  const [note, setNote] = useState("");
  const heading = useRef<HTMLHeadingElement>(null);
  const loaded = !!revs.data;
  useEffect(() => void (loaded && heading.current?.focus({ preventScroll: true })), [loaded]);
  return (
    <Loaded state={revs} what="artifact">
      {(list) => {
        const latest = list.at(-1);
        if (!latest) return <p className="muted">This artifact has no revisions.</p>;
        const picked = revision ? list.find((r) => r.revision === revision) : latest;
        const x = picked ?? latest;
        return (
          <div className="entry-body artifact-body">
            <section className="reading">
              <div className="head">
                <h1 ref={heading} tabIndex={-1} title={x.filename} data-title={x.id}>{x.filename}</h1>
              </div>
              <div className="meta">
                <span>{x.declared_media_type}</span>
                <span>{fileSize(x.size)}</span>
                <span>{x.author.name}</span>
                <time dateTime={x.created_at}>{dateTimeFormat.format(new Date(x.created_at))}</time>
                <span>r{x.revision} of r{latest.revision}</span>
              </div>
              {!picked && <p className="note" role="status">Revision r{revision} does not exist. Showing the current revision.</p>}
              {x !== latest && (
                <p className="note row">
                  <span className="flex">A newer revision exists.</span>
                  <button className="link strong" onClick={() => onRevision(0)}>View current revision</button>
                </p>
              )}
            </section>
            <div className="actions art-actions">
              {page.data && <PageActions page={page.data} onNote={setNote} />}
              <Download key={`d:${x.revision}`} api={api} projectId={projectId} a={x} onNote={setNote} />
              <span className="small muted" role="status">{note}</span>
            </div>
            <section className="art-preview" aria-label={`Preview of r${x.revision}`}>
              <Preview key={`p:${x.revision}`} api={api} projectId={projectId} a={x} />
            </section>
            <section aria-labelledby="artifact-share">
              <div className="cap">
                <h2 id="artifact-share">Sharing</h2>
                {page.data?.url && <span className="tag">{VISIBILITY[page.data.visibility]}</span>}
              </div>
              <Sharing api={api} projectId={projectId} a={latest} page={page} />
              <TemporaryLinks key={`l:${x.revision}`} api={api} projectId={projectId} a={x} />
            </section>
            <section aria-labelledby="artifact-revs">
              <div className="cap"><h2 id="artifact-revs">Revisions</h2></div>
              <Uploader
                api={api}
                projectId={projectId}
                target={{ artifactId, expected: latest.revision }}
                label="Upload new revision"
                hint={`or drop a file here. It becomes r${latest.revision + 1}.`}
                onUploaded={onUploaded}
                onConflict={revs.reload}
              />
              <ol className="lines" aria-label="Revisions of this artifact">
                {[...list].reverse().map((r) => (
                  <li key={r.revision} className="line">
                    <div className="row">
                      <button className="link strong" aria-current={r === x ? "true" : undefined} aria-label={`Show r${r.revision}`} onClick={() => onRevision(r === latest ? 0 : r.revision)}>
                        r{r.revision}
                      </button>
                      <span className="flex">{r.filename}, {fileSize(r.size)}, by {r.author.name}</span>
                      <time className="faint" dateTime={r.created_at}>{dateTimeFormat.format(new Date(r.created_at))}</time>
                    </div>
                    <p className="ref-meta"><span className="mono" title="SHA-256 of the content">{r.digest.slice(0, 16)}…</span></p>
                  </li>
                ))}
              </ol>
            </section>
            <CitedBy api={api} path={art(projectId, artifactId, "/citations")} refresh={entriesRefresh} onOpen={onOpenEntry} />
            <Delete api={api} projectId={projectId} a={latest} onDeleted={() => onDeleted(latest)} />
          </div>
        );
      }}
    </Loaded>
  );
}

function Delete({ api, projectId, a, onDeleted }: { api: Api; projectId: string; a: Artifact; onDeleted: () => void }) {
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (asking) box.current?.focus();
  }, [asking]);

  async function remove() {
    setBusy(true);
    setError("");
    try {
      await api(p(projectId, `/artifacts/${encodeURIComponent(a.id)}`), { method: "DELETE" });
    } catch (err) {
      if (!(err instanceof ApiError && err.status === 404)) { // 404: an earlier try got through
        setError(`Not deleted: ${message(err)} Trying again is safe.`);
        setBusy(false);
        return;
      }
    }
    onDeleted();
  }

  if (!asking)
    return (
      <div className="actions">
        <button className="secondary small" onClick={() => setAsking(true)}>Delete artifact…</button>
      </div>
    );
  return (
    <div role="alertdialog" aria-labelledby="art-delete-q" aria-describedby="art-delete-effect" tabIndex={-1} ref={box} className="confirm">
      <p id="art-delete-q"><strong>Move {a.filename} to the trash?</strong></p>
      <p id="art-delete-effect">
        Its page and links stop working, and notes that embed it show it as missing. You can restore it from Settings, Trash, for 30 days.
      </p>
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions">
        <button className="danger" disabled={busy} onClick={remove}>{busy ? "Moving…" : "Move to trash"}</button>
        <button className="secondary" disabled={busy} onClick={() => setAsking(false)}>Cancel</button>
      </div>
    </div>
  );
}
