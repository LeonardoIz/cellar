import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, p, type Api, type Artifact, type ArtifactPreview } from "./api";
import { art, fileSize, uploadError } from "./artifacts";
import { MAGIC, MAX_PREVIEW, verifiedRaster } from "./CanvasBoard";
import { message, useLoad } from "./ui";

// Project media in Markdown. ![alt](attachments/<sha256>/<filename>) names exact bytes and survives export and import;
// ![alt](attachments/<filename>) names the one artifact with that current filename. The server resolves both strictly
// inside the project; the bytes arrive only as base64 JSON from /content and are shown when their leading bytes match
// the type the server detected: images as data URLs, audio and video as blob: URLs (the page's CSP allows no other media).
// Uploads happen only after the owner confirms that every client of the project will be able to read the files.

type Kind = "image" | "audio" | "video";
const AV: Record<string, { kind: "audio" | "video"; magic: (b: string) => boolean }> = {
  "audio/mpeg": { kind: "audio", magic: (b) => b.startsWith("ID3") || (b.charCodeAt(0) === 0xff && (b.charCodeAt(1) & 0xe0) === 0xe0 && (b.charCodeAt(1) & 0x06) !== 0) },
  "audio/wave": { kind: "audio", magic: (b) => b.startsWith("RIFF") && b.slice(8, 12) === "WAVE" },
  "audio/ogg": { kind: "audio", magic: (b) => b.startsWith("OggS") },
  "video/mp4": { kind: "video", magic: (b) => b.slice(4, 8) === "ftyp" && b.slice(8, 32).includes("mp4") },
  "video/webm": { kind: "video", magic: (b) => b.startsWith("\x1a\x45\xdf\xa3") },
};
const KINDS = "a PNG, JPEG, GIF or WebP image, MP3, WAV or Ogg audio, or MP4 or WebM video";
const MAX_FILES = 10;

// What a file's leading bytes say it is; the declared type and the extension are never trusted.
export function sniff(head: string): { kind: Kind; type: string } | null {
  for (const [type, ok] of Object.entries(MAGIC)) if (ok(head)) return { kind: "image", type };
  for (const [type, m] of Object.entries(AV)) if (m.magic(head)) return { kind: m.kind, type };
  return null;
}

// A playable URL for verified /content bytes, or null. A blob: URL must be revoked by the caller.
export function verifiedMedia(x: ArtifactPreview): { kind: Kind; url: string } | null {
  if (x.kind === "image") {
    const url = verifiedRaster(x);
    return url ? { kind: "image", url } : null;
  }
  const m = AV[x.media_type];
  if (!m || m.kind !== x.kind || !/^[A-Za-z0-9+/]*={0,2}$/.test(x.data) || x.data.length % 4) return null;
  let bytes: Uint8Array;
  try {
    bytes = Uint8Array.from(atob(x.data), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
  if (!m.magic(String.fromCharCode(...bytes.subarray(0, 32)))) return null;
  return { kind: m.kind, url: URL.createObjectURL(new Blob([bytes as BlobPart], { type: x.media_type })) };
}

// An image, or audio and video with controls that never start on their own.
export function Player({ x, label }: { x: ArtifactPreview; label: string }) {
  const [media, setMedia] = useState<{ kind: Kind; url: string } | null | undefined>();
  useEffect(() => {
    const m = verifiedMedia(x);
    setMedia(m);
    return () => void (m && m.kind !== "image" && URL.revokeObjectURL(m.url));
  }, [x]);
  if (media === undefined) return null;
  if (!media) return <span className="muted">This file could not be verified, so it is not shown. Download it instead.</span>;
  if (media.kind === "image") return <img src={media.url} alt={label} />;
  if (media.kind === "audio") return <audio src={media.url} controls preload="metadata" aria-label={label} />;
  return <video src={media.url} controls preload="metadata" playsInline aria-label={label} />;
}

type Resolved = { a: Artifact; x?: ArtifactPreview; problem?: "large" | "type" };

// One attachments/ reference in rendered Markdown. onOpen opens the artifact, where it can be downloaded.
export function Attachment({ api, projectId, src, alt, onOpen }: { api: Api; projectId: string; src: string; alt: string; onOpen?: (id: string, revision: number) => void }) {
  const name = src.slice(src.lastIndexOf("/") + 1);
  const got = useLoad<Resolved>(async () => {
    const a = await api<Artifact>(p(projectId, `/attachments?ref=${encodeURIComponent(src)}`));
    if (a.size > MAX_PREVIEW) return { a, problem: "large" };
    try {
      return { a, x: await api<ArtifactPreview>(art(projectId, a.id, `/content?revision=${a.revision}`)) };
    } catch (err) {
      if (err instanceof ApiError && (err.status === 413 || err.status === 415)) return { a, problem: "type" };
      throw err;
    }
  }, [api, projectId, src]);
  const open = (a: Artifact) =>
    onOpen ? (
      <button type="button" className="link strong" onClick={() => onOpen(a.id, a.revision)}>Open in Artifacts</button>
    ) : (
      "Open it from Artifacts to download it."
    );
  let body: ReactNode;
  if (got.error) {
    const e = got.error;
    body = <span className="muted">{e instanceof ApiError && e.status === 404 ? `${name} is not an artifact of this project.` : `${name}: ${message(e)}`}</span>;
  } else if (!got.data) body = <span className="muted" role="status">Loading {name}…</span>;
  else {
    const { a, x, problem } = got.data;
    if (x && ["image", "audio", "video"].includes(x.kind)) body = <Player x={x} label={alt || a.filename} />;
    else
      body = (
        <span className="muted">
          {problem === "large"
            ? `${a.filename} (${fileSize(a.size)}) is larger than ${fileSize(MAX_PREVIEW)}, so it is not shown here. `
            : `${a.filename} is not ${KINDS}, so it is not shown here. `}
          {open(a)}
        </span>
      );
  }
  return (
    <span className="md-media">
      {body}
      <span className="md-media-name">{got.data?.a.filename ?? name}</span>
    </span>
  );
}

// ---------- Attaching ----------

export type AttachTarget = { api: Api; projectId: string; projectName: string; isPrivate: boolean; place?: "canvas"; onUploading?: (busy: boolean) => void; disabled?: boolean; onOpen?: (id: string, revision: number) => void };
type Item = { file: File; key: string; kind?: Kind; problem?: string; state: "waiting" | "sending" | "done" | "failed"; error?: string };

// The Markdown for an uploaded file, pinned to its bytes. Brackets in the name are escaped, the name is percent-encoded.
export function attachmentMarkdown(a: Pick<Artifact, "digest" | "filename">) {
  const label = a.filename.replace(/\.[^.]*$/, "").replace(/[[\]\\]/g, "\\$&") || "attachment";
  const path = encodeURIComponent(a.filename).replace(/[()'!*]/g, (c) => `%${c.charCodeAt(0).toString(16).toUpperCase()}`);
  return `![${label}](attachments/${a.digest}/${path})`;
}

const head = async (f: File) => String.fromCharCode(...new Uint8Array(await f.slice(0, 32).arrayBuffer()));

// Files to attach wait here, uploaded only when the owner confirms. Each file keeps its Idempotency-Key, so Try again
// after a lost answer returns the stored artifact instead of a second one. insert receives each stored artifact. A canvas
// takes only the images it can draw.
export function useAttach(target: AttachTarget | undefined, insert: (a: Artifact, file: File) => void) {
  const canvas = target?.place === "canvas";
  const [items, setItems] = useState<Item[]>([]);
  const [note, setNote] = useState("");
  const [agreed, setAgreed] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const sending = items.some((i) => i.state === "sending");
  const live = useRef(true);
  const staged = useRef(0);
  useEffect(() => {
    live.current = true;
    return () => { live.current = false; };
  }, []);
  useEffect(() => {
    if (!sending) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [sending]);

  async function stage(files: File[]) {
    if (!files.length || sending) return;
    if (!target) return setNote("Files cannot be attached here: global entries hold text only. Attach files to a project entry instead.");
    if (files.length > MAX_FILES) return setNote(`Attach at most ${MAX_FILES} files at once.`);
    const ticket = ++staged.current;
    const next = await Promise.all(
      files.map(async (file): Promise<Item> => {
        const m = file.size ? sniff(await head(file).catch(() => "")) : null;
        const item: Item = { file, key: `ui-attach-${crypto.randomUUID()}`, state: "waiting" };
        if (canvas && m?.kind !== "image") return { ...item, problem: "Not a PNG, JPEG, GIF or WebP image." };
        if (canvas && file.size > MAX_PREVIEW) return { ...item, problem: `Over ${fileSize(MAX_PREVIEW)}, too large for a canvas.` };
        return m ? { ...item, kind: m.kind } : { ...item, problem: `Not ${KINDS}. Upload other files from Artifacts.` };
      }),
    );
    if (!live.current || ticket !== staged.current) return;
    setItems(next);
    setAgreed(false);
    setNote("");
  }

  async function upload() {
    if (!target || target.disabled || sending || (target.isPrivate && !agreed)) return;
    ++staged.current;
    target.onUploading?.(true);
    const list = items;
    const set = (i: number, patch: Partial<Item>) => live.current && setItems((all) => all.map((x, j) => (j === i ? { ...x, ...patch } : x)));
    let failed = 0;
    let done = 0;
    for (const [i, it] of list.entries()) {
      if (!live.current) return;
      if (it.problem || it.state === "done") continue;
      set(i, { state: "sending", error: undefined });
      try {
        const q = `/artifacts?filename=${encodeURIComponent(it.file.name)}`;
        const a = await target.api<Artifact>(p(target.projectId, q), { method: "POST", body: it.file, headers: { "Idempotency-Key": it.key } });
        if (live.current) insert(a, it.file);
        set(i, { state: "done" });
        done++;
      } catch (err) {
        set(i, { state: "failed", error: uploadError(err).text });
        failed++;
      }
    }
    if (!live.current) return;
    target.onUploading?.(false);
    if (failed) return;
    setItems([]);
    setNote(`Uploaded ${done === 1 ? "1 file" : `${done} files`} to the artifacts of ${target.projectName} and ${canvas ? `placed ${done === 1 ? "it" : "them"} here` : `inserted ${done === 1 ? "its link" : "their links"}`}. Uploads stay in the project even if you discard this draft.`);
  }

  const valid = items.filter((i) => !i.problem && i.state !== "done").length;
  const panel = (
    <>
      <input ref={input} type="file" multiple hidden accept={`image/png,image/jpeg,image/gif,image/webp${canvas ? "" : ",audio/*,video/mp4,video/webm"}`} onChange={(e) => (void stage([...(e.target.files ?? [])]), (e.target.value = ""))} />
      {note && !canvas && <p className="hint attach-note" role="status">{note}</p>}
      {items.length > 0 && target && (
        <section className="attach-panel" aria-labelledby="attach-title">
          <p id="attach-title" className="strong">Upload to {target.projectName}?</p>
          <ul>
            {items.map((it, i) => (
              <li key={i}>
                <span>{it.file.name}</span> <span className="muted small">{it.kind ?? "file"}, {fileSize(it.file.size)}</span>
                {it.problem && <span className="field-error"> {it.problem}</span>}
                {!it.problem && it.file.size > MAX_PREVIEW && <span className="muted small"> Over {fileSize(MAX_PREVIEW)}: readers open it from Artifacts instead of here.</span>}
                {it.state === "sending" && <span className="muted small"> Uploading…</span>}
                {it.state === "done" && <span className="muted small"> Uploaded</span>}
                {it.state === "failed" && <span className="field-error"> {it.error}</span>}
              </li>
            ))}
          </ul>
          <p className="hint privacy">
            Uploaded files become artifacts of {target.projectName}: every connected client and agent can list, read and download
            them. Uploading stores them at once, and they stay in the project even if you discard this draft or {canvas ? "remove the image" : "delete the link"}.
          </p>
          {target.isPrivate && (
            <>
              <p className="hint privacy privacy-private">This {canvas ? "canvas is private, but the images placed on it" : "note is private, but its attachments"} will not be. Do not {canvas ? "upload" : "attach"} anything you want to keep to yourself.</p>
              <label className="attach-agree">
                <input type="checkbox" checked={agreed} disabled={sending} onChange={(e) => setAgreed(e.target.checked)} />
                Share these files with every client of {target.projectName}
              </label>
            </>
          )}
          <div className="actions">
            <button type="button" disabled={target.disabled || sending || !valid || (target.isPrivate && !agreed)} onClick={() => void upload()}>
              {sending ? "Uploading…" : items.some((i) => i.state === "failed") ? "Try again" : valid > 1 ? `Upload ${valid} and ${canvas ? "place" : "insert"}` : `Upload and ${canvas ? "place" : "insert"}`}
            </button>
            <button type="button" className="secondary" disabled={sending} onClick={() => { ++staged.current; setItems([]); }}>
              {items.some((i) => i.state === "done") ? "Close" : "Cancel"}
            </button>
          </div>
        </section>
      )}
    </>
  );
  return { stage, choose: () => input.current?.click(), panel, note };
}
