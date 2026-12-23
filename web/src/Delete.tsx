import { useCallback, useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { ApiError, o, type Api } from "./api";
import { Icon, message } from "./ui";

// Moving entries to the trash, from a list or from the entry itself: one at a time, or several chosen in the list.
export type Deletable = { id: string; revision: number; title: string; cited?: number };

const entries = (n: number) => `${n} ${n === 1 ? "entry" : "entries"}`;
// Each request names the revision it deletes, so a change made meanwhile is never thrown away; its key makes a retry safe.
const send = (api: Api, path: string, x: Deletable) => api(path, { method: "POST", body: { expected_revision: x.revision }, headers: { "Idempotency-Key": `ui-delete-${x.id}-${x.revision}` } });
export const deleteEntry = (api: Api, projectId: string) => (x: Deletable) => send(api, o(projectId, x.id, "/delete"), x);
export const deleteGlobal = (api: Api) => (x: Deletable) => send(api, `/global/entries/${encodeURIComponent(x.id)}/remove`, x);

// A question over the page: Escape or Cancel leaves everything as it was, and Tab stays inside.
function Ask({ items, remove, onClose, onDeleted }: { items: Deletable[]; remove: (x: Deletable) => Promise<unknown>; onClose: () => void; onDeleted: (gone: Deletable[]) => void }) {
  const box = useRef<HTMLDivElement>(null);
  const [left, setLeft] = useState(items); // what a failure leaves for another try
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => {
    const from = document.activeElement;
    box.current?.focus();
    return () => void (from instanceof HTMLElement && from.isConnected && from.focus({ preventScroll: true }));
  }, []);

  async function run() {
    setBusy(true);
    setError("");
    const gone: Deletable[] = [];
    const failed: [Deletable, unknown][] = [];
    for (const x of left)
      await remove(x).then(
        () => gone.push(x),
        (err) => void (err instanceof ApiError && err.status === 404 ? gone.push(x) : failed.push([x, err])), // 404: gone already
      );
    if (gone.length) onDeleted(gone);
    if (!failed.length) return onClose();
    setLeft(failed.map(([x]) => x));
    setBusy(false);
    const [x, err] = failed[0];
    const why = err instanceof ApiError && err.status === 409 ? `“${x.title}” changed meanwhile. Look at it, then delete it again.` : `${message(err)} Trying again is safe.`;
    setError(`${failed.length === 1 ? "Not deleted" : `${failed.length} not deleted`}: ${why}`);
    box.current?.focus();
  }

  function onKey(e: KeyboardEvent) {
    if (e.key === "Escape" && !busy) return e.stopPropagation(), onClose();
    if (e.key !== "Tab") return;
    const all = [...box.current!.querySelectorAll<HTMLButtonElement>("button:not(:disabled)")];
    const [first, last] = [all[0], all.at(-1)];
    const at = document.activeElement;
    if (!first || (e.shiftKey ? at === first || at === box.current : at === last)) {
      e.preventDefault();
      (e.shiftKey ? last : first)?.focus();
    }
  }

  const one = left.length === 1 ? left[0] : null;
  const cited = left.filter((x) => x.cited).length;
  return createPortal(
    <div className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && !busy && onClose()}>
      <div role="alertdialog" aria-modal="true" aria-labelledby="delete-q" aria-describedby="delete-effect" tabIndex={-1} ref={box} className="modal" onKeyDown={onKey}>
        <p id="delete-q"><strong>Move {one ? one.title : entries(left.length)} to the trash?</strong></p>
        <p id="delete-effect">
          {cited > 0 && <strong>{one ? `${entries(one.cited!)} ${one.cited === 1 ? "cites" : "cite"} it. ` : `Other entries cite ${cited === left.length ? "them" : `${cited} of them`}. `}</strong>}
          Agents stop seeing {one ? "it" : "them"}. You can restore {one ? "it" : "them"} from Settings, Trash, for 30 days.
        </p>
        {error && <p role="alert" className="error">{error}</p>}
        <div className="actions">
          <button className="danger" disabled={busy} onClick={run}>{busy ? "Moving…" : "Move to trash"}</button>
          <button className="secondary" disabled={busy} onClick={onClose}>Cancel</button>
        </div>
      </div>
    </div>,
    document.body, // above the header too
  );
}

// At the end of an entry.
export function DeleteButton({ item, remove, onDeleted }: { item: Deletable; remove: (x: Deletable) => Promise<unknown>; onDeleted: (gone: Deletable[]) => void }) {
  const [asking, setAsking] = useState(false);
  return (
    <div className="actions">
      <button className="secondary small" onClick={() => setAsking(true)}>Delete…</button>
      {asking && <Ask items={[item]} remove={remove} onClose={() => setAsking(false)} onDeleted={onDeleted} />}
    </div>
  );
}

// For a page of lists. button goes in each row; choice, while selecting, is the row's checkbox; bar goes above the lists.
export type Deleter = {
  selecting: boolean;
  button: (x: Deletable, labelId: string) => ReactNode; // labelId: the row's title, which says what is deleted
  choice: (x: Deletable) => { checked: boolean; onToggle: () => void } | undefined;
  bar: (shown: Deletable[]) => ReactNode;
};
export function useDeleter(remove: (x: Deletable) => Promise<unknown>, onDeleted: (gone: Deletable[]) => void): Deleter {
  const [chosen, setChosen] = useState<Set<string> | null>(null); // null: not selecting
  const [asked, setAsked] = useState<Deletable[] | null>(null);
  const toggle = useCallback((id: string) => setChosen((s) => (s?.has(id) ? new Set([...s].filter((x) => x !== id)) : new Set([...(s ?? []), id]))), []);
  return {
    selecting: !!chosen,
    button: (x, labelId) => (
      <button className="link icon-button fav" aria-label="Delete…" aria-describedby={labelId} title="Delete…" onClick={() => setAsked([x])}><Icon name="trash" /></button>
    ),
    choice: (x) => (chosen ? { checked: chosen.has(x.id), onToggle: () => toggle(x.id) } : undefined),
    bar: (shown) => {
      const picked = shown.filter((x) => chosen?.has(x.id));
      return (
        <>
          {!chosen && shown.length > 1 && <div className="select-bar"><button className="link" onClick={() => setChosen(new Set())}>Select</button></div>}
          {chosen && (
            <div className="select-bar on" role="group" aria-label="Selection">
              <span role="status">{picked.length} selected</span>
              <button className="link" onClick={() => setChosen(new Set(picked.length === shown.length ? [] : shown.map((x) => x.id)))}>{picked.length === shown.length ? "Select none" : "Select all"}</button>
              <button className="danger small" disabled={!picked.length} onClick={() => setAsked(picked)}>Delete…</button>
              <button className="secondary small" onClick={() => setChosen(null)}>Done</button>
            </div>
          )}
          {asked && (
            <Ask
              items={asked}
              remove={remove}
              onClose={() => setAsked(null)}
              onDeleted={(gone) => {
                if (chosen && gone.length === asked.length) setChosen(null);
                onDeleted(gone);
              }}
            />
          )}
        </>
      );
    },
  };
}

export const movedText = (gone: Deletable[]) => `Moved ${gone.length === 1 ? gone[0].title : entries(gone.length)} to the trash.`;
