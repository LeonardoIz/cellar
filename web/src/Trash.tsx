import { useEffect, useRef, useState, type FormEvent } from "react";
import type { Api, LogEntry, TrashItem } from "./api";
import { Icon, Loaded, message, typeIcon, useLoad, useRefresh, When, type IconName } from "./ui";

const NAME: Record<string, string> = { document: "Note", note: "Private note", finding: "Finding", decision: "Decision", handoff: "Handoff", skill: "Skill" };
const GROUPS = [["", "Everything"], ["documents", "Notes and canvases"], ["memory", "Memory"], ["global", "Global"], ["artifact", "Artifacts"], ["project", "Projects"]] as const;
const groupOf = (x: TrashItem) => (x.kind !== "object" ? x.kind : x.type === "document" || x.type === "note" ? "documents" : "memory");
const kindName = (x: TrashItem) =>
  x.kind === "project" ? "Project" : x.kind === "artifact" ? "Artifact" : x.kind === "global" ? `Global ${x.type}` : x.format === "canvas" ? (x.type === "note" ? "Private canvas" : "Canvas") : (NAME[x.type!] ?? "Entry");
const iconOf = (x: TrashItem): IconName => (x.kind === "project" ? "folder" : x.kind === "artifact" ? "file" : typeIcon(x.type!, x.format));

// Everything deleted: restoring it, or deleting them for good, which only the owner can do.
export function Trash({ api, refresh, onChanged }: { api: Api; refresh: number; onChanged: () => void }) {
  const items = useLoad(() => api<{ items: TrashItem[] }>("/trash").then((r) => r.items), [api]);
  const log = useLoad(() => api<{ changes: LogEntry[] }>("/log?limit=200").then((r) => r.changes.filter((c) => c.action === "purge")), [api]);
  useRefresh(refresh, items.reload);
  useRefresh(refresh, log.reload);
  const [group, setGroup] = useState("");
  const [asked, setAsked] = useState<TrashItem | null>(null);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const form = useRef<HTMLFormElement>(null);
  useEffect(() => {
    if (asked) (form.current?.querySelector("input") ?? form.current)?.focus();
  }, [asked]);
  const ask = (x: TrashItem | null) => (setResult(null), setTyped(""), setAsked(x));

  async function act(x: TrashItem, restore: boolean) {
    setBusy(true);
    setResult(null);
    try {
      const path = `/trash/${encodeURIComponent(x.id)}`;
      await (restore ? api(`${path}/restore`, { method: "POST" }) : api(path, { method: "DELETE" }));
      setAsked(null);
      setResult({ ok: true, text: restore ? `Restored ${x.title}.` : `Deleted ${x.title} for good.` });
      onChanged();
    } catch (err) {
      setResult({ ok: false, text: `${restore ? "Not restored" : "Not deleted"}: ${message(err)}` });
    } finally {
      setBusy(false);
      items.reload();
      log.reload();
    }
  }
  // A project is a lot to lose, so its slug has to be typed.
  const blocked = busy || (asked?.kind === "project" && typed.trim() !== asked.slug);

  return (
    <div>
      <div className="cap"><h2>Trash</h2></div>
      <p className="hint">What you or an agent delete stays here for 30 days. Agents with full access can restore it, but only you can delete it for good.</p>
      {result && <p role={result.ok ? "status" : "alert"} className={result.ok ? "success" : "error"}>{result.text}</p>}
      <Loaded state={items} what="the trash" empty="The trash is empty.">
        {(all) => {
          const groups = GROUPS.filter(([g]) => !g || all.some((x) => groupOf(x) === g));
          const active = groups.some(([g]) => g === group) ? group : ""; // the last one of its type may be gone
          return (
          <>
          {groups.length > 2 && (
            <div className="filters">
              <select aria-label="Show" value={active} onChange={(e) => setGroup(e.target.value)}>
                {groups.map(([g, label]) => <option key={g} value={g}>{label}</option>)}
              </select>
            </div>
          )}
          <ul className="lines" aria-label="Trash">
            {all.filter((x) => !active || groupOf(x) === active).map((x) => (
              <li key={x.id} className="line">
                <div className="entry-line">
                  <Icon name={iconOf(x)} />
                  <div>
                    <span className="ref-title clamp" title={x.title}>{x.title}</span>
                    {x.kind === "project" ? <small className="mono cut">{x.slug}</small> : x.kind !== "global" && <small className="cut">in {x.project}</small>}
                    <small>
                      {kindName(x)} deleted by {x.deleted_by.name}, <When at={x.deleted_at} />. Kept until <When at={x.expires_at} />.
                    </small>
                  </div>
                  <button className="secondary small" disabled={busy} aria-label={`Restore ${x.title}`} onClick={() => act(x, true)}>Restore</button>
                  {asked?.id !== x.id && (
                    <button className="secondary small" disabled={busy} aria-label={`Delete ${x.title} for good…`} onClick={() => ask(x)}>Delete for good…</button>
                  )}
                </div>
                {asked?.id === x.id && (
                  <form
                    role="alertdialog" aria-labelledby="purge-q" aria-describedby="purge-effect" tabIndex={-1} ref={form} className="confirm"
                    onSubmit={(e: FormEvent) => (e.preventDefault(), blocked || act(x, false))}
                    onKeyDown={(e) => e.key === "Escape" && !busy && ask(null)}
                  >
                    <p id="purge-q"><strong>Delete {x.title} for good?</strong></p>
                    <p id="purge-effect">
                      {x.kind === "project" ? "Its documents, notes, memory and artifacts are deleted with their history." : x.kind === "artifact" ? "Every revision and its page are deleted." : "Its text and every revision are deleted. Entries that cite it keep only its title."} This cannot be undone.
                    </p>
                    {x.kind === "project" && (
                      <>
                        <label htmlFor="purge-slug">Type <code>{x.slug}</code> to confirm</label>
                        <input id="purge-slug" className="mono" value={typed} autoComplete="off" autoCapitalize="none" spellCheck={false} onChange={(e) => setTyped(e.target.value)} />
                      </>
                    )}
                    <div className="actions">
                      <button className="danger" disabled={blocked}>{busy ? "Deleting…" : "Delete for good"}</button>
                      <button type="button" className="secondary" disabled={busy} onClick={() => ask(null)}>Cancel</button>
                    </div>
                  </form>
                )}
              </li>
            ))}
          </ul>
          </>
          );
        }}
      </Loaded>
      {!!log.data?.length && (
        <details className="panel">
          <summary><span>Projects and artifacts deleted for good</span><small>{log.data.length}</small></summary>
          <ul className="lines" aria-label="Deleted for good">
            {log.data.map((c) => (
              <li key={c.id} className="line">
                <div className="row"><span className="ref-title">{c.title}</span></div>
                <small>{c.artifact_id ? "Artifact" : "Project"} deleted {c.author ? `by ${c.author.name}` : "after 30 days in the trash"}, <When at={c.created_at} /></small>
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}
