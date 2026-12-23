import { useState, type FormEvent } from "react";
import type { Api, Artifact, Visibility } from "./api";
import { art } from "./artifacts";
import { message, useLoad, useRefresh, type Load } from "./ui";

export type Page = { visibility: Visibility; title: string; description: string; url?: string };

const WHO: Record<Visibility, string> = {
  private: "Only you, signed in to Cellar.",
  unlisted: "Anyone who has the link. Nothing lists it.",
};
export const VISIBILITY: Record<Visibility, string> = { private: "Private", unlisted: "Anyone with the link" };

export function usePage(api: Api, projectId: string, a: Pick<Artifact, "id">, refresh: number) {
  const page = useLoad(() => api<Page>(art(projectId, a.id, "/page")), [api, projectId, a.id], true);
  useRefresh(refresh, page.reload);
  return page;
}

// The address that opens the page now. A private one first takes this session along to the artifact site.
const openHref = (x: Page) => (x.visibility === "private" ? new URL(`/sign-in?to=${new URL(x.url!).pathname}`, x.url).href : x.url);

// Opens the artifact at its lasting address, which always shows the current revision, or copies that address.
export function PageActions({ page, onNote }: { page: Page; onNote: (text: string) => void }) {
  async function copy() {
    try {
      await navigator.clipboard.writeText(page.url!);
      onNote(page.visibility === "private" ? "Link copied. It opens only for you until you share it below." : "Link copied. Anyone who has it can open it.");
    } catch {
      onNote(`Could not copy. The link is ${page.url}`);
    }
  }
  if (!page.url) return null; // the server has no artifact origin
  return (
    <>
      <a className="button" href={openHref(page)} target="_blank" rel="noopener noreferrer">Open</a>
      <button type="button" className="secondary" onClick={copy}>Copy link</button>
    </>
  );
}

// Who can open the page, and how it is presented in the list of artifacts.
export function Sharing({ api, projectId, a, page }: { api: Api; projectId: string; a: Artifact; page: Load<Page> }) {
  const x = page.data;
  if (page.error && !x) return <p role="alert" className="error">Could not load who can open it: {message(page.error)}</p>;
  if (!x?.url) return null;
  return <Form key={`${x.visibility}\n${x.title}\n${x.description}`} api={api} path={art(projectId, a.id, "/page")} page={x} filename={a.filename} onSaved={page.reload} />;
}

function Form({ api, path, page, filename, onSaved }: { api: Api; path: string; page: Page; filename: string; onSaved: () => void }) {
  const [visibility, setVisibility] = useState(page.visibility);
  const [title, setTitle] = useState(page.title);
  const [description, setDescription] = useState(page.description);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const changed = visibility !== page.visibility || title.trim() !== page.title || description.trim() !== page.description;

  async function save(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api(path, { method: "PUT", body: { visibility, title: title.trim(), description: description.trim() } });
      onSaved();
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={save} className="art-page">
      <label htmlFor="page-visibility">Who can open it</label>
      <select id="page-visibility" value={visibility} disabled={busy} aria-describedby="page-who" onChange={(e) => setVisibility(e.target.value as Visibility)}>
        {Object.entries(VISIBILITY).map(([v, label]) => <option key={v} value={v}>{label}</option>)}
      </select>
      <p id="page-who" className="hint">{WHO[visibility]}</p>
      <label htmlFor="page-title">Title</label>
      <input id="page-title" value={title} maxLength={200} placeholder={filename} disabled={busy} onChange={(e) => setTitle(e.target.value)} />
      <label htmlFor="page-description">Description</label>
      <input id="page-description" value={description} maxLength={500} disabled={busy} onChange={(e) => setDescription(e.target.value)} />
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions"><button disabled={busy || !changed}>{busy ? "Saving…" : "Save"}</button></div>
    </form>
  );
}
