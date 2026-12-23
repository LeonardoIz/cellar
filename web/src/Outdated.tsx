import { useEffect, useRef, useState } from "react";
import { ApiError, o, p, type Api, type CanvasObject, type CellarObject, type OutdatedCitation } from "./api";
import { Compare } from "./Compare";
import type { Selection } from "./Detail";
import { pinnedArtifacts } from "./References";
import { Loaded, message, TypeTag, useLoad, useRefresh } from "./ui";

const PAGE = 50;
const MOST = 500; // in one request

const keyOf = ({ object_id, target: t }: OutdatedCitation) => `${object_id}:${t.object_id}:${t.cited_revision}:${t.section ?? ""}`;

// Saves a revision of the citing entry where only this reference moves to the target's current revision.
async function pin(api: Api, projectId: string, { object_id, format, revision, target: t }: OutdatedCitation) {
  const path = o(projectId, object_id);
  const headers = { "Idempotency-Key": `ui-cite-${crypto.randomUUID()}` };
  const same = (id: string | undefined, rev: number | undefined, section = "") => id === t.object_id && rev === t.cited_revision && section === (t.section ?? "");
  if (format === "canvas") {
    // A canvas's references are those of its cards, so the cards that make this one change.
    const x = await api<CanvasObject>(`${path}/canvas?revision=${revision}`);
    const upsert = x.canvas.elements.filter((e) => e.kind === "card" && same(e.object_id, e.revision, e.section)).map((e) => ({ ...e, revision: t.current_revision }));
    return api<CanvasObject>(`${path}/canvas`, { method: "POST", body: { expected_revision: revision, upsert }, headers });
  }
  const x = await api<CellarObject>(`${path}?revision=${revision}`);
  const pinned = { object_id: t.object_id, revision: t.current_revision, ...(t.section ? { section: t.section } : {}) };
  const refs = (x.references ?? []).map((r) =>
    same(r.object_id, r.cited_revision, r.section) ? pinned : { object_id: r.object_id, revision: r.cited_revision, ...(r.section ? { section: r.section } : {}) },
  );
  // The entry may already cite the current revision too: once is enough.
  const isPinned = (r: typeof pinned) => r.object_id === pinned.object_id && r.revision === pinned.revision && r.section === pinned.section;
  const first = refs.findIndex(isPinned);
  // A [[link]] finds its reference by the cited title, so it follows a new one.
  const old = x.references?.find((r) => same(r.object_id, r.cited_revision, r.section))?.title;
  let body = x.body;
  if (old && old !== t.title && !x.references!.some((r) => r.title === old && r.object_id !== t.object_id))
    for (const at of ["", ...(t.project_slug ? [`${t.project_slug}:`] : [])]) body = body.split(`[[${at}${old}]]`).join(`[[${at}${t.title}]]`);
  return api<CellarObject>(`${path}/revisions`, {
    method: "POST",
    body: { expected_revision: revision, title: x.title, body, fields: x.fields ?? {}, references: refs.filter((r, i) => i === first || !isPinned(r)), ...pinnedArtifacts(x.artifacts) },
    headers,
  });
}

type Props = { api: Api; projectId: string; refresh: number; manual: boolean; onSelect: (s: Selection) => void };

// What in a project cites an older revision of something. Nothing is shown while there is nothing to review.
export function OutdatedCitations({ api, projectId, refresh, manual, onSelect }: Props) {
  const [limit, setLimit] = useState(PAGE);
  const list = useLoad(
    () => api<{ citations: OutdatedCitation[]; next_after?: string }>(p(projectId, `/citations/outdated?limit=${limit}`)),
    [api, projectId, limit],
    true,
  );
  useRefresh(refresh, list.reload);
  const [open, setOpen] = useState(false); // rows are rendered only while open, as in Cited by
  const [saving, setSaving] = useState("");
  const [comparing, setComparing] = useState("");
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [pinned, setPinned] = useState<string[]>([]); // hidden until the list catches up
  const [notice, setNotice] = useState("");
  const [focus, setFocus] = useState<{ key: string } | null>(null);
  const root = useRef<HTMLDivElement>(null);
  const rows = (list.data?.citations ?? []).filter((c) => !pinned.includes(`${keyOf(c)}:${c.revision}`));
  const more = !!list.data?.next_after;
  const entries = new Set(rows.map((c) => c.object_id)).size;

  // The row that had focus is gone: move to its neighbour, or to the project's name, unless the owner moved on.
  useEffect(() => {
    const at = document.activeElement;
    if (!focus || !root.current || root.current.closest("[hidden]") || (at && at !== document.body && !root.current.contains(at))) return;
    const next = [...root.current.querySelectorAll<HTMLElement>("[data-citing]")].find((x) => x.dataset.citing === focus.key);
    (next ?? document.getElementById("project-title"))?.focus();
  }, [focus]);

  async function cite(c: OutdatedCitation) {
    const key = keyOf(c);
    const i = rows.indexOf(c);
    const near = rows[i + 1] ?? rows[i - 1];
    setSaving(key);
    setNotice("");
    setErrors(({ [key]: _, ...rest }) => rest);
    try {
      await pin(api, projectId, c);
      setPinned((x) => [...x, `${key}:${c.revision}`]);
      setNotice(`${c.title} now cites r${c.target.current_revision} of ${c.target.title}.`);
      setFocus({ key: near ? keyOf(near) : "" });
    } catch (err) {
      const conflict = err instanceof ApiError && err.status === 409;
      setErrors((x) => ({ ...x, [key]: conflict ? `Not saved, the entry changed meanwhile: ${message(err).replace(/^conflict: /, "")}. Try again.` : `Not saved: ${message(err)}` }));
    } finally {
      setSaving("");
      list.reload();
    }
  }

  const openEntry = (c: OutdatedCitation) => onSelect({ objectId: c.object_id, revision: c.revision });
  const openTarget = ({ target: t }: OutdatedCitation) =>
    onSelect({
      objectId: t.object_id,
      revision: t.current_revision,
      ...(t.project_id ? { projectId: t.project_id, section: t.type === "document" || t.type === "note" ? "documents" : "memory" } : {}),
    });

  if (!list.data) return list.error ? <Loaded state={list} what="outdated citations">{() => null}</Loaded> : null;
  return (
    <div ref={root}>
      {notice && <p role="status" className="success">{notice}</p>}
      {(rows.length > 0 || more) && (
        <details className="panel outdated" onToggle={(e) => setOpen(e.currentTarget.open)}>
          <summary>
            <span>Outdated citations</span>
            <small>{more ? `${entries}+ entries` : entries === 1 ? "1 entry" : `${entries} entries`}</small>
          </summary>
          {open && (
            <div>
              <p className="hint">These cite an older revision. Review what changed before citing the current one.</p>
              {manual && <button className="link" onClick={list.reload} disabled={list.loading}>{list.loading ? "Refreshing…" : "Refresh"}</button>}
              {!!list.error && <p role="alert" className="error">Could not refresh the list: {message(list.error)}</p>}
              <ul className="lines" aria-label="Outdated citations">
                {rows.map((c) => {
                  const key = keyOf(c);
                  const t = c.target;
                  const id = `outdated-${key.replace(/\s/g, "-")}`;
                  return (
                    <li key={key} className="line">
                      <div className="flex">
                        <div className="row">
                          <div className="flex largetext">
                            <button id={id} className="link strong" data-citing={key} onClick={() => openEntry(c)}>{c.title}</button>
                            <small className="parts">
                              <span><TypeTag type={c.type} format={c.format} /></span>
                              <span>
                                cites <button className="link" onClick={() => openTarget(c)}>{t.title}</button> r{t.cited_revision}, now r{t.current_revision}
                              </span>
                              {t.section && <span>§ {t.section}</span>}
                              {t.project && <span>in {t.project}</span>}
                            </small>
                          </div>
                          <button className="link" aria-describedby={id} aria-expanded={comparing === key} onClick={() => setComparing(comparing === key ? "" : key)}>
                            {comparing === key ? "Hide comparison" : "Compare"}
                          </button>
                          {t.section_missing ? (
                            <button className="secondary small" aria-describedby={id} onClick={() => openEntry(c)}>Open entry</button>
                          ) : (
                            <button className="secondary small" aria-describedby={id} disabled={!!saving || list.loading} onClick={() => cite(c)}>
                              {saving === key ? "Saving…" : `Cite r${t.current_revision}`}
                            </button>
                          )}
                        </div>
                        {t.section_missing && <p className="hint">The section “{t.section}” is gone from r{t.current_revision}. Edit the entry to cite something else.</p>}
                        {errors[key] && <p role="alert" className="error">{errors[key]}</p>}
                        {comparing === key && <Changes api={api} projectId={t.project_id ?? projectId} id={t.object_id} revision={t.cited_revision} />}
                      </div>
                    </li>
                  );
                })}
              </ul>
              {more && limit < MOST && (
                <button className="secondary small" disabled={list.loading} onClick={() => setLimit(limit + PAGE)}>Show more</button>
              )}
              {more && limit >= MOST && <p className="hint">The first {MOST} references are listed.</p>}
            </div>
          )}
        </details>
      )}
    </div>
  );
}

// The cited revision of a target beside its current one.
function Changes({ api, projectId, id, revision }: { api: Api; projectId: string; id: string; revision: number }) {
  const cited = useLoad(() => api<CellarObject>(o(projectId, id, `?revision=${revision}`)), [api, projectId, id, revision]);
  return (
    <Loaded state={cited} what="cited revision">
      {(x) => <Compare api={api} projectId={projectId} selected={x} />}
    </Loaded>
  );
}
