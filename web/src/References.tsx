import { useEffect, useRef, useState, type ReactNode } from "react";
import { o, p, type Api, type Artifact, type ArtifactReference, type CellarObject, type Change, type Foreign, type Project, type Reference, type Section } from "./api";
import { Loaded, NOUN, TypeTag, useLoad, WhenToUse } from "./ui";

export const MAX_REFERENCES = 50;
export const MAX_SECTION_BYTES = 200; // the API limit on a reference's section, in UTF-8 bytes
const tooLong = (h: string) => new TextEncoder().encode(h).length > MAX_SECTION_BYTES;
export const refKey = (r: Pick<Reference, "object_id" | "cited_revision" | "section">) => `${r.object_id}:${r.cited_revision}:${r.section ?? ""}`;

const artifactKey = (a: Pick<ArtifactReference, "artifact_id" | "cited_revision">) => `${a.artifact_id}:${a.cited_revision}`;

// The artifacts of a write. A revision cites only what it sends, so every write of an entry sends them along.
export const pinnedArtifacts = (list: ArtifactReference[] | undefined) =>
  list?.length ? { artifacts: list.map((a) => ({ artifact_id: a.artifact_id, revision: a.cited_revision })) } : {};

// The columns of space line starts with.
function indentation(line: string) {
  let n = 0;
  for (const c of line) {
    if (c === " ") n++;
    else if (c === "\t") n += 4 - (n % 4);
    else break;
  }
  return n;
}

// Mirrors section() in internal/core/objects.go: ATX headings outside code fences as CommonMark delimits them, first match wins.
export function sections(body: string): string[] {
  const out: string[] = [];
  let fence = "";
  let opened = 0;
  for (const line of body.split("\n")) {
    // [^] and not the dot, which stops at U+2028 and then tries every shorter run: a long one would freeze the page.
    const [, run, info] = line.match(/^[ \t]*(`{3,}|~{3,})([^]*)$/) ?? [];
    if (fence) {
      if (run?.startsWith(fence) && /^[ \t\r]*$/.test(info) && indentation(line) <= opened + 3) fence = "";
    } else if (run && !(run[0] === "`" && info.includes("`"))) {
      fence = run;
      opened = indentation(line);
    } else {
      const m = line.match(/^ {0,3}(#{1,6})(?:[ \t]+([^]*))?$/);
      if (!m) continue;
      let text = (m[2] ?? "").trim();
      let end = text.length;
      while (text[end - 1] === "#") end--;
      const closed = text.slice(0, end);
      if (closed === "" || /[ \t]$/.test(closed)) text = closed.trim();
      if (text && !out.includes(text)) out.push(text);
    }
  }
  return out;
}

// What a reference from project here says about its target's project.
export const foreign = (x: Project | null | undefined, here: string): Foreign => (x && x.id !== here ? { project_id: x.id, project: x.name, project_slug: x.slug } : {});

// The reference a [[link]] names: [[Title]] in this project, [[slug:Title]] in another. The title alone is enough when
// only one entry elsewhere has it, so a link survives a change of slug. An ambiguous one names nothing.
export function linked(refs: Reference[] | null, name: string): Reference | null {
  const [, slug, rest] = name.match(/^([a-z0-9-]+):\s*(.+)$/) ?? [];
  const live = (refs ?? []).filter((r) => !r.purged);
  const away = live.filter((r) => r.project_id);
  const found = [
    live.filter((r) => !r.project_id && r.title === name),
    away.filter((r) => r.project_slug === slug && r.title === rest),
    away.filter((r) => r.title === name),
    away.filter((r) => r.title === rest),
  ].find((x) => x.length);
  const r = found?.[0];
  return r && found.every((x) => x.object_id === r.object_id && x.cited_revision === r.cited_revision) ? r : null;
}

// Chooses the project to cite from. With a single project there is nothing to choose.
export function ProjectSelect({ api, id, value, onChange, disabled }: { api: Api; id: string; value: string; onChange: (x: Project) => void; disabled?: boolean }) {
  const projects = useLoad(() => api<{ projects: Project[] }>("/projects").then((r) => r.projects), [api]);
  if (projects.error) return <p className="hint">Other projects could not be loaded.</p>;
  if (!projects.data || projects.data.length < 2) return null;
  return (
    <>
      <label htmlFor={id}>Project</label>
      <select id={id} value={value} disabled={disabled} onChange={(e) => onChange(projects.data!.find((x) => x.id === e.target.value)!)}>
        {projects.data.map((x) => <option key={x.id} value={x.id}>{x.name}</option>)}
      </select>
    </>
  );
}

type Props = {
  api: Api;
  projectId: string;
  sourceType: string;
  refs: Reference[];
  onChange: (refs: Reference[]) => void;
  artifacts: ArtifactReference[];
  onArtifacts: (artifacts: ArtifactReference[]) => void;
  disabled: boolean;
};

// Lists the draft's pinned references and artifacts and adds new ones. Only notes may cite notes, as the API requires.
export function ReferencePicker({ api, projectId, sourceType, refs, onChange, artifacts, onArtifacts, disabled }: Props) {
  const [adding, setAdding] = useState(false);
  const pinned = refs.length + artifacts.length;
  const [open, setOpen] = useState(pinned > 0); // folded until there is something to show or the owner opens it
  const full = refs.length >= MAX_REFERENCES;
  const filesFull = artifacts.length >= MAX_REFERENCES;
  return (
    <details className="panel ref-picker" open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary>
        <span>References</span>
        <small>{pinned ? `${pinned} pinned` : "None pinned"}</small>
      </summary>
      <section aria-label="Pinned references">
        {pinned ? (
          <ul className="refs">
            {refs.map((r) => (
              <li key={refKey(r)} className="ref">
                <div className="ref-head">
                  <TypeTag type={r.type} />
                  <span className="ref-title">{r.title}</span>
                  {r.project && <span className="muted">in {r.project}</span>}
                  {r.section && <span className="muted">§ {r.section}</span>}
                </div>
                <p className="ref-meta">
                  <span>Cited r{r.cited_revision}</span>
                  {r.outdated && !r.removed && <span className="flag">Newer revision exists</span>}
                  {r.removed && <span className="flag">{r.purged ? (r.project_id ? "Not available" : "Deleted for good") : "In the trash"}</span>}
                  <button
                    type="button"
                    className="link"
                    disabled={disabled}
                    aria-label={`Remove reference to ${r.title} r${r.cited_revision}${r.section ? ` § ${r.section}` : ""}`}
                    onClick={() => onChange(refs.filter((x) => refKey(x) !== refKey(r)))}
                  >
                    Remove
                  </button>
                </p>
              </li>
            ))}
            {artifacts.map((a) => (
              <li key={artifactKey(a)} className="ref">
                <div className="ref-head">
                  <span className="tag">Artifact</span>
                  <span className="ref-title">{a.filename}</span>
                </div>
                <p className="ref-meta">
                  <span>Cited r{a.cited_revision}</span>
                  {a.outdated && !a.removed && <span className="flag">Newer revision exists</span>}
                  {a.removed && <span className="flag">{a.purged ? "Not available" : "In the trash"}</span>}
                  <button
                    type="button"
                    className="link"
                    disabled={disabled}
                    aria-label={`Remove artifact ${a.filename} r${a.cited_revision}`}
                    onClick={() => onArtifacts(artifacts.filter((x) => artifactKey(x) !== artifactKey(a)))}
                  >
                    Remove
                  </button>
                </p>
              </li>
            ))}
          </ul>
        ) : (
          <p className="hint">No references. Pin the exact revision, and optionally the section, that supports this {NOUN[sourceType]}.</p>
        )}
        {full && <p className="hint">At most {MAX_REFERENCES} references.</p>}
        {filesFull && <p className="hint">At most {MAX_REFERENCES} artifacts.</p>}
        {adding ? (
          <Add
            entries={!full}
            files={!filesFull}
            onCancel={() => setAdding(false)}
            entry={
              <AddReference
                api={api}
                projectId={projectId}
                sourceType={sourceType}
                taken={new Set(refs.map(refKey))}
                disabled={disabled}
                onPin={(r) => (onChange([...refs, r]), setAdding(false))}
                onCancel={() => setAdding(false)}
              />
            }
            artifact={
              <AddArtifact
                api={api}
                projectId={projectId}
                taken={new Set(artifacts.map(artifactKey))}
                disabled={disabled}
                onPin={(a) => (onArtifacts([...artifacts, a]), setAdding(false))}
                onCancel={() => setAdding(false)}
              />
            }
          />
        ) : (
          <button type="button" className="secondary small" disabled={disabled || (full && filesFull)} onClick={() => setAdding(true)}>
            Add reference
          </button>
        )}
      </section>
    </details>
  );
}

type ReplacementProps = { api: Api; projectId: string; selfId: string; sourceType: string; disabled: boolean; onConfirm: (objectId: string) => void; onCancel: () => void };

// Marks an entry as historical, optionally naming the one that replaces it. The server cites it if the entry does not yet.
export function ReplacementPicker({ api, projectId: here, selfId, sourceType, disabled, onConfirm, onCancel }: ReplacementProps) {
  const [project, setProject] = useState<Project | null>(null); // null: this one
  const projectId = project?.id ?? here;
  const [chosen, setChosen] = useState("");
  const objects = useCitable(api, projectId, sourceType);
  const group = useRef<HTMLDivElement>(null);
  useEffect(() => group.current?.focus(), []);
  return (
    <div className="ref-add" role="group" aria-label="Mark as historical" tabIndex={-1} ref={group} onKeyDown={(e) => e.key === "Escape" && (e.preventDefault(), onCancel())}>
      <ProjectSelect api={api} id="replacement-project" value={projectId} disabled={disabled} onChange={(x) => (setProject(x), setChosen(""))} />
      <Loaded state={objects} what="entries">
        {(list) => (
          <>
            <label htmlFor="replacement">Replaced by (optional)</label>
            <select id="replacement" value={chosen} disabled={disabled} onChange={(e) => setChosen(e.target.value)}>
              <option value="">No replacement</option>
              {list.filter((c) => c.object_id !== selfId).map((c) => <EntryOption key={c.object_id} c={c} />)}
            </select>
          </>
        )}
      </Loaded>
      <div className="actions">
        <button type="button" className="secondary" disabled={disabled} onClick={() => onConfirm(chosen)}>{disabled ? "Saving…" : "Mark as historical"}</button>
        <button type="button" className="secondary" disabled={disabled} onClick={onCancel}>Cancel</button>
      </div>
    </div>
  );
}

// The entries of a project that an entry of sourceType may cite, by title.
const useCitable = (api: Api, projectId: string, sourceType: string) =>
  useLoad(
    () =>
      api<{ objects: Change[] }>(p(projectId, "/objects")).then((r) =>
        r.objects.filter((c) => sourceType === "note" || c.type !== "note").sort((a, b) => a.title.localeCompare(b.title)),
      ),
    [api, projectId, sourceType],
  );

const EntryOption = ({ c }: { c: Change }) => (
  <option value={c.object_id}>
    {c.title} ({c.type === "note" ? "private note" : (NOUN[c.type] ?? c.type)}{c.historical ? ", historical" : ""})
  </option>
);

type AddProps = { api: Api; projectId: string; sourceType: string; taken: Set<string>; disabled: boolean; onPin: (r: Reference) => void; onCancel: () => void };

function AddReference({ api, projectId: here, sourceType, taken, disabled, onPin, onCancel }: AddProps) {
  const [project, setProject] = useState<Project | null>(null); // null: this one
  const projectId = project?.id ?? here;
  const [source, setSource] = useState("");
  const [chosenRev, setChosenRev] = useState(0); // 0 follows the current revision
  const [section, setSection] = useState("");

  const objects = useCitable(api, projectId, sourceType);
  const revsLoad = useLoad(
    () => (source ? api<{ revisions: Change[] }>(o(projectId, source, "/revisions")).then((r) => r.revisions) : Promise.resolve(null)),
    [api, projectId, source],
  );
  // Each response is checked against the current choice, so one that arrives late never shows or pins the wrong evidence.
  const revs = revsLoad.data?.[0]?.object_id === source ? revsLoad.data : null;
  const citable = revs?.filter((c) => !c.removed).reverse() ?? []; // a removal revision cannot be cited
  const current = revs?.at(-1)?.revision ?? 0;
  const revision = chosenRev || citable[0]?.revision || 0;
  const objLoad = useLoad(
    () => (source && revision ? api<CellarObject>(o(projectId, source, `?revision=${revision}`)) : Promise.resolve(null)),
    [api, projectId, source, revision],
  );
  const obj = objLoad.data?.id === source && objLoad.data.revision === revision ? objLoad.data : null;
  const secLoad = useLoad(
    () =>
      obj && section
        ? api<Section>(o(projectId, source, `/section?name=${encodeURIComponent(section)}&revision=${revision}`))
        : Promise.resolve(null),
    [api, projectId, obj, section],
  );
  const sec = obj && section && secLoad.data?.section === section && secLoad.data.revision === revision ? secLoad.data : null;
  const headings = obj ? sections(obj.body) : [];
  const overlong = headings.filter(tooLong).length;
  const evidence = section ? sec?.content : obj?.body;
  const ready = !!obj && evidence !== undefined;
  const duplicate = !!obj && taken.has(refKey({ object_id: source, cited_revision: revision, section }));

  function pin() {
    if (!obj || !ready || duplicate) return;
    onPin({
      object_id: obj.id,
      type: obj.type,
      title: obj.title,
      ...(section ? { section } : {}),
      cited_revision: revision,
      current_revision: obj.current_revision,
      outdated: revision < obj.current_revision,
      removed: false,
      ...foreign(project, here),
    });
  }

  return (
    <>
      <ProjectSelect api={api} id="ref-project" value={projectId} disabled={disabled} onChange={(x) => (setProject(x), setSource(""), setChosenRev(0), setSection(""))} />
      <Loaded state={objects} what="entries" empty={project && project.id !== here ? `Nothing to cite in ${project.name}.` : "Nothing to cite yet: this project has no other current entries."}>
        {(list) => (
          <>
            <label htmlFor="ref-source">Source</label>
            <select
              id="ref-source"
              value={source}
              disabled={disabled}
              onChange={(e) => (setSource(e.target.value), setChosenRev(0), setSection(""))}
            >
              <option value="">Choose an entry…</option>
              {list.map((c) => <EntryOption key={c.object_id} c={c} />)}
            </select>
            {sourceType !== "note" && <p className="hint">Private notes cannot be cited here: clients would see a reference to them.</p>}
          </>
        )}
      </Loaded>

      {source && (
        <Loaded state={{ ...revsLoad, data: revs }} what="revisions">
          {() => (
            <>
              <label htmlFor="ref-revision">Revision</label>
              <select
                id="ref-revision"
                value={revision}
                disabled={disabled}
                onChange={(e) => (setChosenRev(Number(e.target.value)), setSection(""))}
              >
                {citable.map((c) => (
                  <option key={c.revision} value={c.revision}>
                    r{c.revision}
                    {c.revision === current ? " (current)" : ""}: {c.title}
                  </option>
                ))}
              </select>
            </>
          )}
        </Loaded>
      )}

      {source && revision > 0 && (
        <Loaded state={{ ...objLoad, data: obj }} what="revision">
          {(x) => (
            <>
              <label htmlFor="ref-section">Section</label>
              <select id="ref-section" value={section} disabled={disabled} onChange={(e) => setSection(e.target.value)}>
                <option value="">Whole {NOUN[x.type] ?? x.type}</option>
                {headings.map((h) => (
                  <option key={h} value={h} disabled={tooLong(h)}>
                    § {h}
                    {tooLong(h) ? " (too long to cite)" : ""}
                  </option>
                ))}
              </select>
              {!headings.length && <p className="hint">r{revision} has no Markdown headings to cite.</p>}
              {overlong > 0 && (
                <p className="hint">
                  {overlong === 1 ? "One heading is" : `${overlong} headings are`} longer than {MAX_SECTION_BYTES} bytes and cannot be cited as a
                  section. Cite the whole {NOUN[x.type] ?? x.type} or shorten the heading in a new revision.
                </p>
              )}
              <figure className="panel" aria-label="Evidence">
                <figcaption>
                  Evidence: {x.title} r{revision}
                  {section && ` § ${section}`} by {x.author.name}
                  {revision < x.current_revision && `, current is r${x.current_revision}`}
                </figcaption>
                {section ? (
                  <Loaded state={{ ...secLoad, data: sec }} what="section">
                    {(s) => <div className="body evidence">{s.content || <span className="muted">Empty section</span>}</div>}
                  </Loaded>
                ) : (
                  <div className="evidence">
                    {x.type === "handoff" && (
                      <dl className="facts">
                        <dt>Objective</dt>
                        <dd>{x.title}</dd>
                        <dt>Progress</dt>
                        <dd>{x.fields?.progress || <span className="muted">Not recorded</span>}</dd>
                        <dt>Next action</dt>
                        <dd>{x.fields?.next_action}</dd>
                      </dl>
                    )}
                    {x.type === "skill" && <WhenToUse text={x.fields?.description} />}
                    {x.body ? (
                      <div className="body">{x.body}</div>
                    ) : (
                      x.type !== "handoff" && <p className="muted">No body. The title is the content.</p>
                    )}
                  </div>
                )}
              </figure>
            </>
          )}
        </Loaded>
      )}

      {duplicate && <p className="hint">This revision and section are already pinned.</p>}
      <div className="actions">
        <button type="button" className="secondary" disabled={disabled || !ready || duplicate} onClick={pin}>
          {obj ? `Pin r${revision}${section ? ` § ${section}` : ""}` : "Pin reference"}
        </button>
        <button type="button" className="secondary" onClick={onCancel}>Cancel</button>
      </div>
    </>
  );
}

// Chooses what to cite, an entry or an artifact, when there is room for both.
function Add({ entries, files, entry, artifact, onCancel }: { entries: boolean; files: boolean; entry: ReactNode; artifact: ReactNode; onCancel: () => void }) {
  const [kind, setKind] = useState(entries ? "entry" : "artifact");
  return (
    <div className="ref-add" role="group" aria-label="Add a reference" onKeyDown={(e) => e.key === "Escape" && (e.preventDefault(), onCancel())}>
      <label htmlFor="ref-kind">Cite</label>
      <select id="ref-kind" value={kind} onChange={(e) => setKind(e.target.value)}>
        <option value="entry" disabled={!entries}>Entry</option>
        <option value="artifact" disabled={!files}>Artifact</option>
      </select>
      {kind === "entry" ? entry : artifact}
    </div>
  );
}

type AddArtifactProps = { api: Api; projectId: string; taken: Set<string>; disabled: boolean; onPin: (a: ArtifactReference) => void; onCancel: () => void };

// An artifact of this project, at one of its revisions.
function AddArtifact({ api, projectId, taken, disabled, onPin, onCancel }: AddArtifactProps) {
  const [source, setSource] = useState("");
  const [chosenRev, setChosenRev] = useState(0); // 0 follows the current revision
  const files = useLoad(
    () => api<{ artifacts: Artifact[] }>(p(projectId, "/artifacts")).then((r) => [...r.artifacts].sort((a, b) => a.filename.localeCompare(b.filename))),
    [api, projectId],
  );
  const revsLoad = useLoad(
    () => (source ? api<{ revisions: Artifact[] }>(p(projectId, `/artifacts/${encodeURIComponent(source)}/revisions`)).then((r) => r.revisions) : Promise.resolve(null)),
    [api, projectId, source],
  );
  const revs = revsLoad.data?.[0]?.id === source ? revsLoad.data : null; // never the revisions of an earlier choice
  const current = revs?.at(-1)?.revision ?? 0;
  const picked = revs?.find((r) => r.revision === (chosenRev || current));
  const duplicate = !!picked && taken.has(artifactKey({ artifact_id: source, cited_revision: picked.revision }));

  function pin() {
    if (!picked || duplicate) return;
    onPin({
      artifact_id: source,
      filename: picked.filename,
      media_type: picked.declared_media_type,
      cited_revision: picked.revision,
      current_revision: current,
      outdated: picked.revision < current,
      removed: false,
    });
  }

  return (
    <>
      <Loaded state={files} what="artifacts" empty="Nothing to cite yet: this project has no artifacts.">
        {(list) => (
          <>
            <label htmlFor="ref-artifact">Artifact</label>
            <select id="ref-artifact" value={source} disabled={disabled} onChange={(e) => (setSource(e.target.value), setChosenRev(0))}>
              <option value="">Choose an artifact…</option>
              {list.map((a) => <option key={a.id} value={a.id}>{a.filename}</option>)}
            </select>
          </>
        )}
      </Loaded>
      {source && (
        <Loaded state={{ ...revsLoad, data: revs }} what="revisions">
          {(list) => (
            <>
              <label htmlFor="ref-artifact-revision">Revision</label>
              <select id="ref-artifact-revision" value={picked?.revision ?? current} disabled={disabled} onChange={(e) => setChosenRev(Number(e.target.value))}>
                {[...list].reverse().map((r) => (
                  <option key={r.revision} value={r.revision}>
                    r{r.revision}
                    {r.revision === current ? " (current)" : ""}: {r.filename}
                  </option>
                ))}
              </select>
            </>
          )}
        </Loaded>
      )}
      {duplicate && <p className="hint">This revision is already pinned.</p>}
      <div className="actions">
        <button type="button" className="secondary" disabled={disabled || !picked || duplicate} onClick={pin}>
          {picked ? `Pin r${picked.revision}` : "Pin artifact"}
        </button>
        <button type="button" className="secondary" onClick={onCancel}>Cancel</button>
      </div>
    </>
  );
}
