import { useEffect, useRef, useState, type DragEvent, type ReactNode } from "react";
import { ApiError, p, type Api, type Artifact, type ArtifactPreview, type Grant } from "./api";
import { MAX_PREVIEW, RASTER, rasterImage, verifiedRaster } from "./CanvasBoard";
import { Markdown } from "./markdown";
import { Player } from "./media";
import { message, timeFormat, useLoad } from "./ui";

// Artifact bytes reach the application origin only as base64 inside JSON (/content). They are shown as React text,
// a verified raster data URL, or static HTML inside a sandboxed, scriptless frame. Everything else is a download.

export const art = (projectId: string, id: string, rest = "") => p(projectId, `/artifacts/${encodeURIComponent(id)}${rest}`);
export const fileSize = (n: number) => (n < 1024 ? `${n} B` : n < 1024 ** 2 ? `${(n / 1024).toFixed(1)} KB` : `${(n / 1024 ** 2).toFixed(1)} MB`);

const THUMB_MAX = 1024 * 1024; // gallery thumbnails load only small raster images
const TEXT_SHOWN = 200_000; // characters of text shown at once; the rest is a download

const ext = (name: string) => name.toLowerCase().match(/\.([a-z0-9]+)$/)?.[1] ?? "";
const base = (t: string) => t.split(";")[0].trim().toLowerCase();

// The family of an artifact from its metadata, for filters and labels only: rendering always follows the bytes.
export type Family = "image" | "text" | "pdf" | "other";
export function family(a: Pick<Artifact, "filename" | "declared_media_type">): Family {
  const t = base(a.declared_media_type);
  const e = ext(a.filename);
  if (t.startsWith("image/") || ["png", "jpg", "jpeg", "gif", "webp", "svg"].includes(e)) return "image";
  if (t === "application/pdf" || e === "pdf") return "pdf";
  if (t.startsWith("text/") || /json|xml|javascript|yaml|toml|markdown/.test(t) || TEXT_EXT.has(e)) return "text";
  return "other";
}
const TEXT_EXT = new Set("md markdown txt csv tsv json html htm xml yaml yml toml ini log js mjs ts tsx jsx css go py rb rs java c h cpp sh sql svg".split(" "));

type TextView = "markdown" | "html" | "source";
export function textView(a: Pick<Artifact, "filename" | "declared_media_type">): TextView {
  const t = base(a.declared_media_type);
  const e = ext(a.filename);
  if (t === "text/markdown" || e === "md" || e === "markdown") return "markdown";
  if (t === "text/html" || e === "html" || e === "htm") return "html";
  return "source";
}

// ---------- Uploads ----------

type Target = { artifactId: string; expected: number };
type Upload = { file: File; state: "sending" | "failed" | "done"; error?: string; retry?: boolean; result?: Artifact };

export function uploadError(err: unknown): { text: string; retry: boolean } {
  if (!(err instanceof ApiError)) return { text: message(err), retry: true };
  const again = "Try again: a retry never stores the file twice.";
  if (err.status === 0) return { text: `${err.message} ${again}`, retry: true };
  if (err.status === 413) return { text: "This file is larger than this server accepts for one artifact revision.", retry: false };
  if (err.status === 409 && err.currentRevision)
    return { text: `Someone published r${err.currentRevision} while you were uploading. Review it, then upload again.`, retry: false };
  if (err.status === 400 && /interrupted/.test(err.message)) return { text: `The upload was interrupted. ${again}`, retry: true };
  if (err.status >= 500) return { text: `${err.message}. ${again}`, retry: true };
  return { text: err.message, retry: false };
}

// One file at a time, from the file picker or a drop. The Idempotency-Key belongs to the file and its target, so
// Try again after a lost answer returns the stored revision instead of a duplicate. Leaving the page mid-upload asks
// first; leaving the view does not stop it, and its late answer only refreshes lists.
export function Uploader({ api, projectId, target, label, hint, onUploaded, onConflict, onOpen }: {
  api: Api;
  projectId: string;
  target?: Target;
  label: string;
  hint: ReactNode;
  onUploaded: (x: Artifact) => void;
  onConflict?: () => void; // a newer revision exists: the caller reloads, and the next upload targets it
  onOpen?: (x: Artifact) => void;
}) {
  const [up, setUp] = useState<Upload | null>(null);
  const [over, setOver] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const attempt = useRef<{ file: File; target: string; key: string } | null>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => void (mounted.current = false);
  }, []);
  const sending = up?.state === "sending";
  useEffect(() => {
    if (!sending) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [sending]);

  async function send(file: File) {
    if (sending) return;
    const id = target ? `${target.artifactId}@${target.expected}` : "new";
    if (attempt.current?.file !== file || attempt.current.target !== id) attempt.current = { file, target: id, key: `ui-upload-${crypto.randomUUID()}` };
    const { key } = attempt.current;
    setUp({ file, state: "sending" });
    const q = `?filename=${encodeURIComponent(file.name)}${target ? `&expected_revision=${target.expected}` : ""}`;
    const path = target ? art(projectId, target.artifactId, `/revisions${q}`) : p(projectId, `/artifacts${q}`);
    try {
      const x = await api<Artifact>(path, { method: "POST", body: file, headers: { "Idempotency-Key": key } });
      attempt.current = null;
      onUploaded(x);
      if (mounted.current) setUp({ file, state: "done", result: x });
    } catch (err) {
      const e = uploadError(err);
      if (err instanceof ApiError && err.status === 409 && err.currentRevision) onConflict?.();
      if (mounted.current) setUp({ file, state: "failed", error: e.text, retry: e.retry });
    }
  }

  function pick(files: FileList | null) {
    if (!files?.length) return;
    if (files.length > 1) return setUp({ file: files[0], state: "failed", error: "Upload one file at a time." });
    void send(files[0]);
  }

  const isFiles = (e: DragEvent) => [...e.dataTransfer.types].includes("Files");
  return (
    <div
      className={`drop${over ? " over" : ""}`}
      onDragOver={(e) => {
        if (!isFiles(e) || sending) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
        setOver(true);
      }}
      onDragLeave={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setOver(false)}
      onDrop={(e) => {
        if (!isFiles(e)) return;
        e.preventDefault();
        setOver(false);
        if (!sending) pick(e.dataTransfer.files);
      }}
    >
      <input ref={input} type="file" hidden onChange={(e) => (pick(e.target.files), (e.target.value = ""))} />
      <div className="drop-row">
        <button type="button" className="secondary small" disabled={sending} onClick={() => input.current?.click()}>
          <Icon name="upload" />
          {label}
        </button>
        <span className="hint">{hint}</span>
      </div>
      <div aria-live="polite">
        {up?.state === "sending" && <p className="muted small">Uploading {up.file.name} ({fileSize(up.file.size)})…</p>}
        {up?.state === "done" && up.result && (
          <p className="success">
            Uploaded {up.result.filename} as r{up.result.revision}.{" "}
            {onOpen && <button type="button" className="link strong" onClick={() => onOpen(up.result!)}>Open</button>}
          </p>
        )}
      </div>
      {up?.state === "failed" && (
        <div role="alert" className="error-box">
          <p>Could not upload {up.file.name}: {up.error}</p>
          {up.retry && <button type="button" className="secondary small" onClick={() => void send(up.file)}>Try again</button>}
        </div>
      )}
    </div>
  );
}

// ---------- Gallery thumbnails ----------

// At most THUMBS thumbnails load at once, and only once their card is near the viewport.
const THUMBS = 3;
let loading = 0;
const queue: (() => void)[] = [];
function limited<T>(alive: () => boolean, fn: () => Promise<T>): Promise<T | null> {
  return new Promise((ok, fail) => {
    const run = () => {
      if (!alive()) {
        ok(null);
        return queue.shift()?.();
      }
      loading++;
      fn().then(ok, fail).finally(() => (loading--, queue.shift()?.()));
    };
    if (loading < THUMBS) run();
    else queue.push(run);
  });
}

export function Thumb({ api, projectId, a }: { api: Api; projectId: string; a: Artifact }) {
  const [url, setUrl] = useState<string | null>(null);
  const [near, setNear] = useState(typeof IntersectionObserver === "undefined");
  const box = useRef<HTMLDivElement>(null);
  const eligible = RASTER.includes(base(a.declared_media_type)) && a.size <= THUMB_MAX;
  useEffect(() => {
    if (!eligible || near || !box.current) return;
    const io = new IntersectionObserver((es) => es.some((e) => e.isIntersecting) && setNear(true), { rootMargin: "200px" });
    io.observe(box.current);
    return () => io.disconnect();
  }, [eligible, near]);
  useEffect(() => {
    if (!eligible || !near) return;
    let alive = true;
    limited(() => alive, () => rasterImage(api, projectId, a.id, a.revision)).then((u) => alive && setUrl(u), () => {});
    return () => void (alive = false);
  }, [api, projectId, a.id, a.revision, eligible, near]);
  return (
    <div ref={box} className="thumb" aria-hidden="true">
      {url ? <img src={url} alt="" decoding="async" /> : <span className="thumb-kind">{ext(a.filename).toUpperCase().slice(0, 5) || "FILE"}</span>}
    </div>
  );
}

// ---------- Preview ----------

type Content = ArtifactPreview | "unsupported";

// The revision's bytes, verified and shown by what they are. Nothing is fetched above the /content limit.
export function Preview({ api, projectId, a }: { api: Api; projectId: string; a: Artifact }) {
  if (a.size > MAX_PREVIEW) return <p className="muted preview-note">This revision is too large to preview here. Download it or create a link.</p>;
  return <ContentPreview api={api} projectId={projectId} a={a} />;
}

function ContentPreview({ api, projectId, a }: { api: Api; projectId: string; a: Artifact }) {
  const content = useLoad<Content>(
    () =>
      api<ArtifactPreview>(art(projectId, a.id, `/content?revision=${a.revision}`)).catch((err) => {
        if (err instanceof ApiError && (err.status === 415 || err.status === 413)) return "unsupported" as const;
        throw err;
      }),
    [api, projectId, a.id, a.revision],
  );
  if (content.error)
    return (
      <div role="alert" className="error-box">
        <p>Could not load the preview: {message(content.error)}</p>
        <button className="secondary small" onClick={content.reload}>Try again</button>
      </div>
    );
  const x = content.data;
  if (!x) return <p className="muted preview-note" role="status">Loading preview…</p>;
  if (x === "unsupported") return <p className="muted preview-note">No preview for this kind of file. Download it instead.</p>;
  if (x.kind === "image") {
    const url = verifiedRaster(x);
    if (!url) return <p className="muted preview-note">This image could not be verified, so it is not shown. Download it instead.</p>;
    return (
      <figure className="art-image">
        <img src={url} alt={`Preview of ${a.filename}, revision ${a.revision}`} />
      </figure>
    );
  }
  if (x.kind === "audio" || x.kind === "video")
    return (
      <figure className="art-image art-media">
        <Player x={x} label={`${a.filename}, revision ${a.revision}`} />
      </figure>
    );
  if (x.kind === "pdf")
    return <p className="muted preview-note">PDFs are not shown inside Cellar: a PDF viewer here would run in the app’s own origin. Download it instead.</p>;
  if (x.kind !== "text") return <p className="muted preview-note">No preview for this kind of file. Download it instead.</p>;
  const text = decode(x.data);
  if (text === null) return <p className="muted preview-note">This text is not valid UTF-8, so it is not shown. Download it instead.</p>;
  return <TextPreview text={text} view={textView(a)} />;
}

function decode(b64: string) {
  try {
    return new TextDecoder("utf-8", { fatal: true }).decode(Uint8Array.from(atob(b64), (c) => c.charCodeAt(0)));
  } catch {
    return null;
  }
}

function TextPreview({ text, view }: { text: string; view: TextView }) {
  const [mode, setMode] = useState<"rendered" | "source">(view === "markdown" ? "rendered" : "source");
  const cut = text.length > TEXT_SHOWN;
  const shown = cut ? text.slice(0, TEXT_SHOWN) : text;
  return (
    <div className="art-text">
      {view !== "source" && (
        <div className="tabs" role="group" aria-label="Preview mode">
          <button className="link" aria-pressed={mode === "rendered"} onClick={() => setMode("rendered")}>{view === "html" ? "Rendered (static)" : "Rendered"}</button>
          <button className="link" aria-pressed={mode === "source"} onClick={() => setMode("source")}>Source</button>
        </div>
      )}
      {cut && <p className="hint">Showing the first {TEXT_SHOWN.toLocaleString("en")} characters. Download the file for the rest.</p>}
      {mode === "source" || view === "source" ? (
        <pre className="art-source" tabIndex={0} aria-label="Source"><code>{shown}</code></pre>
      ) : view === "markdown" ? (
        <div className="markdown"><Markdown text={shown} /></div>
      ) : (
        <>
          <p className="hint">Static rendering in an isolated frame: no scripts, no network, no links, no styles.</p>
          <iframe className="art-frame" title="Rendered HTML (static)" sandbox="" referrerPolicy="no-referrer" srcDoc={staticHtml(shown)} />
        </>
      )}
    </div>
  );
}

// ---------- Static HTML ----------

// Elements kept as they are; anything else is unwrapped to its children, and DROPPED elements go with their content.
const KEEP = new Set(
  "a abbr article aside b blockquote br caption cite code dd del details dfn div dl dt em figcaption figure footer h1 h2 h3 h4 h5 h6 header hr i img ins kbd li main mark nav ol p pre q s samp section small span strong sub summary sup table tbody td tfoot th thead time tr u ul var".split(" "),
);
const DROPPED = new Set(
  "script style template iframe frame frameset object embed applet link meta base noscript noembed noframes svg math form input button select textarea option video audio source track picture canvas portal dialog slot".split(" "),
);
const ATTRS = new Set(["title", "alt", "colspan", "rowspan", "lang", "dir", "datetime", "start", "reversed", "scope", "abbr", "open", "width", "height"]);
const DATA_IMAGE = /^data:image\/(png|jpeg|gif|webp);base64,[A-Za-z0-9+/]+={0,2}$/;
// Belt and braces: the frame's own policy also refuses every load but data: images, inside sandbox="" (no scripts,
// forms, popups or navigation of the app) on top of the app's inherited policy.
const FRAME_CSP = "default-src 'none'; img-src data:; base-uri 'none'; form-action 'none'";

// Parses untrusted HTML in an inert document (no scripts run, nothing loads) and keeps only static structure: no
// scripts, styles, frames, forms, event handlers or URLs except inline raster images.
export function sanitizeHtml(html: string): string {
  // Template contents stay disconnected, including while resource attributes are stripped.
  const doc = document.implementation.createHTMLDocument();
  const template = doc.createElement("template");
  template.innerHTML = html;
  const walk = (el: Element | DocumentFragment) => {
    for (const n of [...el.childNodes]) if (n.nodeType === Node.COMMENT_NODE) n.remove();
    for (const child of [...el.children]) {
      const tag = child.localName;
      if (DROPPED.has(tag) || child.namespaceURI !== "http://www.w3.org/1999/xhtml") {
        child.remove();
        continue;
      }
      walk(child);
      if (!KEEP.has(tag)) {
        child.replaceWith(...child.childNodes);
        continue;
      }
      for (const attr of [...child.attributes]) {
        const keep = ATTRS.has(attr.name) || (tag === "img" && attr.name === "src" && DATA_IMAGE.test(attr.value.trim()));
        if (!keep) child.removeAttribute(attr.name);
      }
      if (tag === "img" && !child.hasAttribute("src")) child.replaceWith(doc.createTextNode(child.getAttribute("alt") ?? ""));
    }
  };
  walk(template.content);
  return template.innerHTML;
}

export const staticHtml = (html: string) =>
  `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${FRAME_CSP}"></head><body>${sanitizeHtml(html)}</body></html>`;

// ---------- Links ----------

// A grant URL is shown only if it is an absolute http(s) link on another origin than the app, under /g/.
export function grantUrl(g: Grant): string | null {
  try {
    const u = new URL(g.url);
    if (!/^https?:$/.test(u.protocol) || u.origin === location.origin || !u.pathname.startsWith("/g/") || u.search || u.hash || u.username || u.password) return null;
    return Number.isNaN(Date.parse(g.expires_at)) ? null : u.href;
  } catch {
    return null;
  }
}

function grantError(err: unknown) {
  if (err instanceof ApiError && err.status === 404 && /not enabled/.test(err.message)) return "Links are not enabled on this server: it has no artifact origin configured.";
  if (err instanceof ApiError && err.status === 503) return "Too many links are active right now. Try again in a few minutes.";
  return message(err);
}

function useNow(on: boolean) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!on) return;
    setNow(Date.now());
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, [on]);
  return now;
}

const left = (ms: number) => `${Math.floor(ms / 60_000)}:${String(Math.floor((ms % 60_000) / 1000)).padStart(2, "0")}`;

// Asks for a link to one revision, checked to lead to the artifact origin.
async function issueGrant(api: Api, projectId: string, a: Artifact, mode: Grant["mode"]) {
  const g = await api<Grant>(art(projectId, a.id, "/grants"), { method: "POST", body: { mode, revision: a.revision } });
  const url = grantUrl(g);
  if (!url || g.revision !== a.revision) throw new Error("Cellar sent a link that does not point to the artifact origin, so it is not used.");
  return { url, mode, expires: Date.parse(g.expires_at) };
}

function useMounted() {
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => void (mounted.current = false);
  }, []);
  return mounted;
}

export function Download({ api, projectId, a, onNote }: { api: Api; projectId: string; a: Artifact; onNote: (text: string) => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const mounted = useMounted();
  async function download() {
    setBusy(true);
    setError("");
    onNote("");
    try {
      const g = await issueGrant(api, projectId, a, "download");
      if (!mounted.current) return;
      const el = document.createElement("a");
      el.href = g.url;
      el.rel = "noopener noreferrer";
      el.click(); // served as an attachment from the artifact origin: the page stays here
      onNote(`Download of r${a.revision} started.`);
    } catch (err) {
      if (mounted.current) setError(grantError(err));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }
  return (
    <>
      <button className="secondary" disabled={busy} onClick={download}><Icon name="download" />{busy ? "Preparing…" : "Download"}</button>
      {error && <p role="alert" className="error">{error}</p>}
    </>
  );
}

// Temporary links to one revision. One is created only on request, kept in this component's state only (never in the
// address or storage), and dropped when it expires or the revision changes (the parent keys it).
export function TemporaryLinks({ api, projectId, a }: { api: Api; projectId: string; a: Artifact }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [link, setLink] = useState<Awaited<ReturnType<typeof issueGrant>> | null>(null);
  const [note, setNote] = useState("");
  const mounted = useMounted();
  const now = useNow(!!link);
  const remaining = link ? link.expires - now : 0;
  useEffect(() => {
    if (link && remaining <= 0) (setLink(null), setNote("The link expired. Create another one if you still need it."));
  }, [link, remaining]);

  async function share(mode: Grant["mode"]) {
    setBusy(true);
    setError("");
    setNote("");
    try {
      const g = await issueGrant(api, projectId, a, mode);
      if (mounted.current) setLink(g);
    } catch (err) {
      if (mounted.current) setError(grantError(err));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  async function copy() {
    if (!link) return;
    try {
      await navigator.clipboard.writeText(link.url);
      setNote("Link copied.");
    } catch {
      setNote("Could not copy: select the link and copy it.");
    }
  }

  return (
    <details className="panel">
      <summary><span>Temporary links</span><small>To exactly r{a.revision}, for 5 minutes</small></summary>
      <div>
        <p className="hint">Anyone with one can get this revision until it expires. Preview shows plain text only.</p>
        <div className="actions">
          <button className="secondary small" disabled={busy} onClick={() => share("download")}>Download link</button>
          <button className="secondary small" disabled={busy} onClick={() => share("preview")}>Preview link</button>
        </div>
        {link && (
          <div className="grant">
            <label htmlFor="grant-url">{link.mode === "preview" ? "Preview link" : "Download link"}</label>
            <div className="grant-row">
              <input id="grant-url" readOnly value={link.url} onFocus={(e) => e.target.select()} aria-describedby="grant-expiry" />
              <button className="secondary" onClick={copy}>Copy</button>
            </div>
            <p id="grant-expiry" className="hint">
              Expires at {timeFormat.format(new Date(link.expires))} (<span className="mono">{left(Math.max(0, remaining))}</span> left)
            </p>
          </div>
        )}
        <p className="small muted" aria-live="polite">{note}</p>
        {error && <p role="alert" className="error">{error}</p>}
      </div>
    </details>
  );
}

// ---------- Icons ----------

const ICONS = {
  upload: <path d="M8 11V2.5M4.5 6 8 2.5 11.5 6M2.5 10.5v3h11v-3" />,
  download: <path d="M8 2.5V11M4.5 7.5 8 11l3.5-3.5M2.5 13.5h11" />,
  grid: <><rect x="2" y="2" width="5" height="5" rx="1" /><rect x="9" y="2" width="5" height="5" rx="1" /><rect x="2" y="9" width="5" height="5" rx="1" /><rect x="9" y="9" width="5" height="5" rx="1" /></>,
  list: <path d="M2.5 4h11M2.5 8h11M2.5 12h11" />,
};
export function Icon({ name }: { name: keyof typeof ICONS }) {
  return <svg className="icon" aria-hidden="true" viewBox="0 0 16 16">{ICONS[name]}</svg>;
}
