import { useEffect, useId, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type PointerEvent, type ReactNode, type RefObject } from "react";
import { p, type Api, type Artifact, type ArtifactPreview, type Change, type Project } from "./api";
import { ProjectSelect } from "./References";
import * as M from "./canvasModel";
import type { El } from "./canvasModel";
import { Loaded, message, TypeTag, useLoad } from "./ui";

// What a card shows about the entry it cites. Unknown when the server did not resolve it (no access, not saved yet).
export type CardInfo = { title: string; type: string; current_revision: number; removed?: boolean; project?: string }; // project: the name of another one

type Props = {
  api: Api;
  projectId: string;
  title: string; // names exports and the canvas region
  elements: El[];
  cardInfo: (e: El) => CardInfo | undefined;
  readOnly?: boolean;
  onChange?: (els: El[], merge?: string) => void; // merge: consecutive changes with the same key are one undo step
  history?: { undo: () => void; redo: () => void; canUndo: boolean; canRedo: boolean };
  // Images from outside: staged for consent, then placed around a point of the canvas. panel asks; note reports.
  files?: { stage: (files: File[], at: { x: number; y: number }) => void; choose: (at: { x: number; y: number }) => void; panel: ReactNode; note: string };
  picking?: { selfId: string; canvasType: string; onCardInfo: (objectId: string, info: CardInfo) => void };
};

type View = { x: number; y: number; zoom: number };
type Drag =
  | { kind: "pan"; sx: number; sy: number; vx: number; vy: number }
  | { kind: "move"; sx: number; sy: number; origin: El[]; ids: Set<string>; key: string; moved: boolean; b: M.Box | null; others: M.Box[] }
  | { kind: "area"; from: { x: number; y: number }; keep: string[] }
  | { kind: "resize"; sx: number; sy: number; origin: El[]; id: string; b: M.Box; key: string }
  | { kind: "pinch"; dist: number; mid: { x: number; y: number }; view: View };

const ZOOM = { min: 0.1, max: 4 };
export const RASTER = ["image/png", "image/jpeg", "image/gif", "image/webp"];
export const MAX_PREVIEW = 4 * 1024 * 1024;
const TEXT_KINDS = ["text", "sticky", "shape"];
const INLINE = [...TEXT_KINDS, "group", "arrow"]; // their text is written on the board; the others only have a caption
const SNAP = 6; // screen pixels
const CLIP = "application/x-cellar-canvas+json"; // elements on the clipboard, beside their text for other applications

export const MAGIC: Record<string, (b: string) => boolean> = {
  "image/png": (b) => b.startsWith("\x89PNG\r\n\x1a\n"),
  "image/jpeg": (b) => b.startsWith("\xff\xd8\xff"),
  "image/gif": (b) => b.startsWith("GIF87a") || b.startsWith("GIF89a"),
  "image/webp": (b) => b.startsWith("RIFF") && b.slice(8, 12) === "WEBP",
};

// A data URL for a raster image whose server-detected type, base64 and leading bytes all agree; null otherwise.
export function verifiedRaster(x: ArtifactPreview): string | null {
  if (x.kind !== "image" || !RASTER.includes(x.media_type) || !/^[A-Za-z0-9+/]*={0,2}$/.test(x.data) || x.data.length % 4) return null;
  let head: string;
  try {
    head = atob(x.data.slice(0, 16));
  } catch {
    return null;
  }
  return MAGIC[x.media_type](head) ? `data:${x.media_type};base64,${x.data}` : null;
}

// Image bytes come only from /content, as base64 the browser never renders as a page. Only raster types detected from
// the bytes are placed: SVG and anything else is refused. Cached per session, so a sign-out drops them.
const images = new WeakMap<Api, Map<string, Promise<string>>>();
export function rasterImage(api: Api, projectId: string, artifactId: string, revision?: number): Promise<string> {
  let cache = images.get(api);
  if (!cache) images.set(api, (cache = new Map()));
  const key = `${projectId}\n${artifactId}\n${revision ?? 0}`;
  let got = cache.get(key);
  if (!got) {
    got = api<ArtifactPreview>(p(projectId, `/artifacts/${encodeURIComponent(artifactId)}/content${revision ? `?revision=${revision}` : ""}`)).then((x) => {
      const url = verifiedRaster(x);
      if (!url) throw new Error("Only PNG, JPEG, GIF and WebP images can be placed on a canvas.");
      return url;
    });
    const c = cache;
    got.catch(() => c.delete(key)); // a failure can be retried
    cache.set(key, got);
  }
  return got;
}

// The size to place an image at, from the file itself; the default when the browser cannot decode it.
export async function naturalSize(file: Blob): Promise<{ width: number; height: number }> {
  try {
    const bitmap = await createImageBitmap(file);
    const size = M.imageSize(bitmap.width, bitmap.height);
    bitmap.close();
    return size;
  } catch {
    return M.imageSize(0, 0);
  }
}

const ICON: Record<string, ReactNode> = {
  undo: <path d="M5 3.5 2 6.5l3 3M2.5 6.5H10a3.5 3.5 0 0 1 0 7H7" />,
  redo: <path d="m11 3.5 3 3-3 3M13.5 6.5H6a3.5 3.5 0 0 0 0 7h3" />,
  text: <path d="M3 4.5V3h10v1.5M8 3v10M6 13h4" />,
  sticky: <path d="M3 3h10v6l-4 4H3ZM13 9H9v4" />,
  shape: <><rect x="2" y="2.5" width="7" height="7" rx="1" /><circle cx="10.5" cy="10.5" r="3.5" /></>,
  card: <><rect x="2" y="3.5" width="12" height="9" rx="1.5" /><path d="M4.5 6.5h7M4.5 9h4" /></>,
  image: <><rect x="2" y="3" width="12" height="10" rx="1.5" /><circle cx="6" cy="6.5" r="1.2" /><path d="m2.5 12 3.5-3.5 2.5 2.5 2-2 3 3" /></>,
  group: <><rect x="1.5" y="1.5" width="13" height="13" rx="2" strokeDasharray="2 2" /><rect x="4" y="4" width="4" height="4" /><rect x="8.5" y="8.5" width="3.5" height="3.5" /></>,
  ungroup: <><rect x="2" y="2" width="5" height="5" /><rect x="9" y="9" width="5" height="5" /></>,
  connect: <><circle cx="3.5" cy="12.5" r="1.5" /><path d="M5 11 12.5 3.5M8.5 3.5h4v4" /></>,
  duplicate: <><rect x="5.5" y="5.5" width="8" height="8" rx="1" /><path d="M10.5 5.5v-3h-8v8h3" /></>,
  area: <><rect x="2" y="2" width="9.5" height="9.5" rx="1" strokeDasharray="2 2" /><path d="m9 9 2 5 1-2 2-1Z" /></>,
  left: <><path d="M2.5 2v12" /><rect x="5" y="3.5" width="8" height="3" /><rect x="5" y="9.5" width="5" height="3" /></>,
  center: <><path d="M8 2v12" /><rect x="3" y="3.5" width="10" height="3" /><rect x="5" y="9.5" width="6" height="3" /></>,
  right: <><path d="M13.5 2v12" /><rect x="3" y="3.5" width="8" height="3" /><rect x="6" y="9.5" width="5" height="3" /></>,
  top: <><path d="M2 2.5h12" /><rect x="3.5" y="5" width="3" height="8" /><rect x="9.5" y="5" width="3" height="5" /></>,
  middle: <><path d="M2 8h12" /><rect x="3.5" y="3" width="3" height="10" /><rect x="9.5" y="5" width="3" height="6" /></>,
  bottom: <><path d="M2 13.5h12" /><rect x="3.5" y="3" width="3" height="8" /><rect x="9.5" y="6" width="3" height="5" /></>,
  spreadX: <><path d="M2.5 2v12M13.5 2v12" /><rect x="6" y="4.5" width="4" height="7" /></>,
  spreadY: <><path d="M2 2.5h12M2 13.5h12" /><rect x="4.5" y="6" width="7" height="4" /></>,
  front: <><rect x="2" y="2" width="8" height="8" rx="1" fill="currentColor" /><path d="M12.5 6.5h1v7h-7v-1" /></>,
  back: <><rect x="6" y="6" width="8" height="8" rx="1" fill="currentColor" /><path d="M3.5 9.5h-1v-7h7v1" /></>,
  delete: <path d="M3 4.5h10M6.5 4.5V3h3v1.5M4.5 4.5l.7 9h5.6l.7-9" />,
  zoomOut: <><circle cx="7" cy="7" r="5" /><path d="m11 11 3 3M5 7h4" /></>,
  zoomIn: <><circle cx="7" cy="7" r="5" /><path d="m11 11 3 3M5 7h4M7 5v4" /></>,
  fit: <><path d="M2 5V2h3M11 2h3v3M14 11v3h-3M5 14H2v-3" /><rect x="5.5" y="5.5" width="5" height="5" /></>,
  full: <path d="M2 6V2h4M2 2l4 4M14 6V2h-4M14 2l-4 4M2 10v4h4M2 14l4-4M14 10v4h-4M14 14l-4-4" />,
  exitFull: <path d="M6 2v4H2m4 0L2 2M10 2v4h4m-4 0 4-4M6 14v-4H2m4 0-4 4M10 14v-4h4m-4 0 4 4" />,
  export: <path d="M8 2v8M4.5 6.5 8 10l3.5-3.5M3 13h10" />,
};

function Tool({ icon, label, onClick, disabled, pressed, shortcut }: { icon: string; label: string; onClick: () => void; disabled?: boolean; pressed?: boolean; shortcut?: string }) {
  return (
    <button type="button" className="tool" aria-label={label} title={shortcut ? `${label} (${shortcut})` : label} onClick={onClick} disabled={disabled} aria-pressed={pressed}>
      <svg className="icon" aria-hidden="true" viewBox="0 0 16 16">{ICON[icon]}</svg>
    </button>
  );
}

// Light-theme values for the theme classes, so an exported SVG or PNG reads the same anywhere.
const EXPORT_CSS =
  ".cv-ink{fill:#1c1917}.cv-muted{fill:#78716c}.cv-surface{fill:#ffffff}.cv-line{stroke:#918b86}.cv-arrow{stroke:#78716c;fill:none}.cv-head{fill:#78716c}.cv-label{fill:#ffffff}text{font-family:ui-sans-serif,system-ui,sans-serif}";

export function exportSvg(svg: SVGSVGElement, els: El[]) {
  const b = M.extent(els) ?? { x: 0, y: 0, w: 200, h: 120 };
  const pad = 40;
  const [x, y, w, h] = [b.x - pad, b.y - pad, b.w + pad * 2, b.h + pad * 2];
  const out = svg.cloneNode(true) as SVGSVGElement;
  out.querySelectorAll(".cv-ui").forEach((n) => n.remove());
  out.querySelector(".cv-scene")?.removeAttribute("transform");
  for (const a of ["class", "role", "tabindex", "aria-label", "aria-roledescription", "aria-describedby", "style"]) out.removeAttribute(a);
  out.querySelectorAll("[data-id]").forEach((n) => ["tabindex", "role", "aria-pressed", "aria-label", "data-id"].forEach((a) => n.removeAttribute(a)));
  out.setAttribute("viewBox", `${x} ${y} ${w} ${h}`);
  out.setAttribute("width", String(Math.round(w)));
  out.setAttribute("height", String(Math.round(h)));
  const ns = "http://www.w3.org/2000/svg";
  const style = document.createElementNS(ns, "style");
  style.textContent = EXPORT_CSS;
  const bg = document.createElementNS(ns, "rect");
  Object.entries({ x, y, width: w, height: h, fill: "#fafaf9" }).forEach(([k, v]) => bg.setAttribute(k, String(v)));
  out.prepend(style, bg);
  return { text: new XMLSerializer().serializeToString(out), w, h };
}

function download(blob: Blob, name: string) {
  const a = document.createElement("a");
  a.href = URL.createObjectURL(blob);
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

async function png(svg: string, w: number, h: number): Promise<Blob> {
  const img = new Image();
  img.src = `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
  await img.decode();
  const scale = Math.min(2, 8192 / Math.max(w, h));
  const c = document.createElement("canvas");
  c.width = Math.round(w * scale);
  c.height = Math.round(h * scale);
  c.getContext("2d")!.drawImage(img, 0, 0, c.width, c.height);
  return new Promise((ok, fail) => c.toBlob((b) => (b ? ok(b) : fail(new Error("The browser could not encode the PNG."))), "image/png"));
}

function Lines({ text, b, size, pad, center, className, fill, weight }: { text: string; b: M.Box; size: number; pad: number; center?: boolean; className?: string; fill?: string; weight?: number }) {
  const lh = size * 1.35;
  const lines = M.wrapLines(text, b.w - pad * 2, size, Math.floor((b.h - pad * 2) / lh));
  if (!lines.length) return null;
  const top = center ? b.y + b.h / 2 - (lines.length * lh) / 2 : b.y + pad;
  return (
    <text className={className} fill={fill} fontSize={size} fontWeight={weight} textAnchor={center ? "middle" : "start"}>
      {lines.map((l, i) => (
        <tspan key={i} x={center ? b.x + b.w / 2 : b.x + pad} y={top + i * lh + size * 0.95}>{l}</tspan>
      ))}
    </text>
  );
}

// Where a shape's text goes: the box that fits inside its outline.
const shapeInner = (e: El, b: M.Box): M.Box => (e.shape === "rectangle" || !e.shape ? b : { x: b.x + b.w / 6, y: b.y + b.h / 6, w: (b.w * 2) / 3, h: (b.h * 2) / 3 });

function ImageBody({ api, projectId, e, b }: { api: Api; projectId: string; e: El; b: M.Box }) {
  const [s, setS] = useState<{ src?: string; error?: string }>({});
  useEffect(() => {
    let live = true;
    setS({});
    rasterImage(api, projectId, e.artifact_id!, e.revision).then((src) => live && setS({ src }), (err) => live && setS({ error: message(err) }));
    return () => void (live = false);
  }, [api, projectId, e.artifact_id, e.revision]);
  if (s.src) return <image href={s.src} x={b.x} y={b.y} width={b.w} height={b.h} preserveAspectRatio="xMidYMid meet" />;
  return (
    <>
      <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={6} className="cv-surface cv-line" strokeDasharray="4 4" />
      <Lines text={s.error ? `Image unavailable. ${e.text ?? ""}` : "Loading image…"} b={b} size={13} pad={12} center className="cv-muted" />
    </>
  );
}

const TYPE_NAME: Record<string, string> = { document: "Note", note: "Private note", finding: "Finding", decision: "Decision", handoff: "Handoff", skill: "Skill" };

function describeEl(e: El, byId: Map<string, El>, info?: CardInfo) {
  const short = (t?: string) => (t ? `: ${t.length > 80 ? `${t.slice(0, 80)}…` : t}` : "");
  if (e.kind === "card") return `Card: ${info?.title ?? "unavailable entry"}`;
  if (e.kind === "arrow") {
    const end = (id?: string) => { const x = id ? byId.get(id) : undefined; return x ? `${M.NAME[x.kind].toLowerCase()}${x.text ? ` “${x.text.slice(0, 30)}”` : ""}` : "?"; };
    return `Connector from ${end(e.from)} to ${end(e.to)}${short(e.text)}`;
  }
  return `${M.NAME[e.kind]}${short(e.text)}`;
}

function Item({ e, byId, info, api, projectId, head }: { e: El; byId: Map<string, El>; info?: CardInfo; api: Api; projectId: string; head: string }) {
  const b = M.box(e);
  const pal = e.color && M.PALETTE[e.color];
  switch (e.kind) {
    case "arrow": {
      const from = e.from ? byId.get(e.from) : undefined;
      const to = e.to ? byId.get(e.to) : undefined;
      if (!from || !to) return null;
      const { d, mid: { x: mx, y: my } } = M.arrowShape(M.box(from), M.box(to), e.from_side, e.to_side);
      const tip = `url(#${head})`;
      return (
        <>
          <path d={d} stroke="transparent" strokeWidth={16} fill="none" />
          <path d={d} className={pal ? undefined : "cv-arrow"} stroke={pal?.stroke} strokeWidth={2} markerStart={e.from_end === "arrow" ? tip : undefined} markerEnd={e.to_end === "none" ? undefined : tip} fill="none" />
          {e.text && (
            <>
              <rect x={mx - Math.min(e.text.length, 30) * 3.6 - 6} y={my - 11} width={Math.min(e.text.length, 30) * 7.2 + 12} height={22} rx={4} className="cv-surface cv-label" />
              <text x={mx} y={my + 4.5} fontSize={13} textAnchor="middle" className="cv-ink">{e.text.length > 30 ? `${e.text.slice(0, 29)}…` : e.text}</text>
            </>
          )}
        </>
      );
    }
    case "group":
      return (
        <>
          <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={12} fill={pal ? pal.fill : "transparent"} fillOpacity={pal ? 0.45 : undefined} stroke={pal?.stroke} className={pal ? undefined : "cv-line"} strokeDasharray="6 5" strokeWidth={1.5} />
          <Lines text={e.text ?? ""} b={{ ...b, h: 34 }} size={13} pad={12} weight={600} className="cv-muted" />
        </>
      );
    case "sticky":
      return (
        <>
          <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={4} fill={(pal ?? M.PALETTE.yellow).fill} stroke={(pal ?? M.PALETTE.yellow).stroke} strokeOpacity={0.35} />
          <Lines text={e.text ?? ""} b={b} size={16} pad={14} fill={M.PAPER_INK} />
        </>
      );
    case "shape": {
      const fill = pal?.fill;
      const common = { fill, stroke: pal?.stroke, strokeWidth: 1.5, className: pal ? undefined : "cv-surface cv-line" };
      const shape =
        e.shape === "ellipse" ? <ellipse cx={b.x + b.w / 2} cy={b.y + b.h / 2} rx={b.w / 2} ry={b.h / 2} {...common} />
        : e.shape === "diamond" ? <polygon points={`${b.x + b.w / 2},${b.y} ${b.x + b.w},${b.y + b.h / 2} ${b.x + b.w / 2},${b.y + b.h} ${b.x},${b.y + b.h / 2}`} {...common} />
        : <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={8} {...common} />;
      return (
        <>
          {shape}
          <Lines text={e.text ?? ""} b={shapeInner(e, b)} size={15} pad={10} center fill={pal ? M.PAPER_INK : undefined} className={pal ? undefined : "cv-ink"} />
        </>
      );
    }
    case "text":
      return (
        <>
          <rect x={b.x} y={b.y} width={b.w} height={b.h} fill="transparent" />
          <Lines text={e.text ?? ""} b={b} size={18} pad={4} fill={pal?.stroke} className={pal ? undefined : "cv-ink"} weight={500} />
        </>
      );
    case "image":
      return <ImageBody api={api} projectId={projectId} e={e} b={b} />;
    case "card": {
      const outdated = info && info.current_revision > (e.revision ?? 0);
      const meta = info
        ? [`${TYPE_NAME[info.type] ?? info.type} r${e.revision ?? info.current_revision}`, e.section && `§ ${e.section}`, info.project && `in ${info.project}`, info.removed ? "Removed" : outdated && `Newer r${info.current_revision}`].filter(Boolean).join(", ")
        : "Not available";
      return (
        <>
          <rect x={b.x} y={b.y} width={b.w} height={b.h} rx={8} className="cv-surface cv-line" strokeWidth={1} />
          {pal && <rect x={b.x} y={b.y} width={5} height={b.h} rx={2} fill={pal.stroke} />}
          <Lines text={info?.title ?? "Unavailable entry"} b={{ ...b, h: Math.min(b.h, 66) }} size={15} pad={14} weight={600} className="cv-ink" />
          <Lines text={meta} b={{ x: b.x, y: b.y + Math.min(b.h, 66) - 16, w: b.w, h: 48 }} size={12} pad={14} className="cv-muted" />
          {e.text && b.h > 100 && <Lines text={e.text} b={{ x: b.x, y: b.y + 84, w: b.w, h: b.h - 84 }} size={13} pad={14} className="cv-ink" />}
        </>
      );
    }
  }
}

// The text of an element, written where it is drawn. It covers the element's own text, which is hidden meanwhile, and
// never gets too small to read when the board is zoomed out.
function InlineText({ e, b, view, selectAll, onText, onClose }: { e: El; b: M.Box; view: View; selectAll: boolean; onText: (text: string) => void; onClose: () => void }) {
  const ref = useRef<HTMLTextAreaElement>(null);
  useLayoutEffect(() => {
    ref.current?.focus({ preventScroll: true });
    if (selectAll) ref.current?.select();
    else ref.current?.setSelectionRange(ref.current.value.length, ref.current.value.length);
  }, []);
  const [at, size, pad, weight] =
    e.kind === "sticky" ? [b, 16, 14, 400]
    : e.kind === "shape" ? [shapeInner(e, b), 15, 10, 400]
    : e.kind === "group" ? [{ ...b, h: 34 }, 13, 8, 600]
    : e.kind === "arrow" ? [{ x: b.x + b.w / 2 - 100, y: b.y + b.h / 2 - 17, w: 200, h: 34 }, 13, 8, 400]
    : [b, 18, 4, 500];
  const centered = e.kind === "shape" || e.kind === "arrow";
  const font = Math.max(12, size * view.zoom);
  const k = font / size;
  const width = Math.max(at.w * view.zoom, 120);
  const height = Math.max(at.h * view.zoom, font * 1.35 + pad * k * 2);
  const lines = centered ? Math.max(1, M.wrapLines(e.text ?? "", width / k - pad * 2, size, 1000).length) : 0;
  const pal = e.color ? M.PALETTE[e.color] : e.kind === "sticky" ? M.PALETTE.yellow : undefined;
  const paper = pal && (e.kind === "sticky" || e.kind === "shape");
  const style: CSSProperties = {
    left: view.x + (at.x + at.w / 2) * view.zoom - width / 2,
    top: view.y + at.y * view.zoom,
    width,
    height,
    padding: pad * k,
    paddingTop: centered ? Math.max(pad * k, (height - lines * font * 1.35) / 2) : pad * k,
    fontSize: font,
    fontWeight: weight,
    textAlign: centered ? "center" : "left",
    color: paper ? M.PAPER_INK : "var(--text)",
    background: paper ? pal.fill : e.kind === "text" ? "var(--bg)" : "var(--surface)",
  };
  return (
    <textarea
      ref={ref}
      className="board-inline"
      aria-label={`Edit ${TEXT_LABEL[e.kind].toLowerCase()}`}
      data-for={e.id}
      maxLength={M.LIMITS.text}
      value={e.text ?? ""}
      style={style}
      onChange={(ev) => onText(ev.target.value)}
      onBlur={(ev) => document.activeElement !== ev.target && onClose()} // switching to another window keeps it open
    />
  );
}

// The visual board: an SVG scene with pan, zoom, selection, moves and resizes by pointer, touch and keyboard.
// It never renders HTML from the content: every string becomes an SVG text node.
export function CanvasBoard({ api, projectId, title, elements, cardInfo, readOnly, onChange, history, files, picking }: Props) {
  const uid = useId().replace(/:/g, "");
  const head = `cv-head-${uid}`;
  const svg = useRef<SVGSVGElement>(null);
  const stage = useRef<HTMLDivElement>(null);
  const [view, setView] = useState<View>({ x: 0, y: 0, zoom: 1 });
  const viewRef = useRef(view);
  viewRef.current = view;
  const [sel, setSel] = useState<string[]>([]);
  const [multi, setMulti] = useState(false); // Shift+Space started a keyboard multi-selection: focus no longer replaces it
  const [connecting, setConnecting] = useState<string | null>(null);
  const [full, setFull] = useState(false);
  const [menu, setMenu] = useState<"card" | "image" | "export" | null>(null);
  const [note, setNote] = useState("");
  const [areaMode, setAreaMode] = useState(false); // dragging the background selects instead of panning
  const [area, setArea] = useState<M.Box | null>(null);
  const [over, setOver] = useState(false); // files are being dragged over the board
  const [guides, setGuides] = useState<M.Guide[]>([]);
  const [inline, setInline] = useState<{ id: string; n: number; selectAll: boolean } | null>(null);
  const inlineN = useRef(0);
  const [focusId, setFocusId] = useState<{ id: string } | null>(null); // focus this element once it is drawn
  const [editText, setEditText] = useState(0);
  const textBox = useRef<HTMLTextAreaElement>(null);
  const drag = useRef<Drag | null>(null);
  const pointers = useRef(new Map<number, { x: number; y: number }>());
  const fromPointer = useRef(false);
  const dragN = useRef(0);
  const pastes = useRef(0);
  const adds = useRef(0);
  const byId = new Map(elements.map((e) => [e.id, e]));
  const selected = sel.filter((id) => byId.has(id));
  const selEls = selected.map((id) => byId.get(id)!);
  const editable = !readOnly && !!onChange;
  const change = (els: El[], merge?: string) => onChange?.(els, merge);
  const writing = editable && inline ? byId.get(inline.id) : undefined;

  const stageSize = () => {
    const r = stage.current?.getBoundingClientRect();
    return { w: r?.width || 800, h: r?.height || 500 };
  };
  function fit() {
    const { w, h } = stageSize();
    const b = M.extent(elements);
    if (!b) return setView({ x: w / 2, y: h / 2, zoom: 1 });
    const zoom = Math.min(1.5, Math.max(ZOOM.min, Math.min((w - 80) / b.w, (h - 80) / b.h)));
    setView({ zoom, x: w / 2 - (b.x + b.w / 2) * zoom, y: h / 2 - (b.y + b.h / 2) * zoom });
  }
  function zoomBy(f: number, at?: { x: number; y: number }) {
    const { w, h } = stageSize();
    const c = at ?? { x: w / 2, y: h / 2 };
    setView((v) => {
      const zoom = Math.min(ZOOM.max, Math.max(ZOOM.min, v.zoom * f));
      return { zoom, x: c.x - (c.x - v.x) * (zoom / v.zoom), y: c.y - (c.y - v.y) * (zoom / v.zoom) };
    });
  }
  useLayoutEffect(fit, []); // only the first content is fitted: later changes keep the owner's view

  // Ctrl or Cmd with the wheel (and trackpad pinch) zooms at the pointer; the plain wheel pans.
  useEffect(() => {
    const el = svg.current;
    if (!el) return;
    const wheel = (e: WheelEvent) => {
      e.preventDefault();
      const r = el.getBoundingClientRect();
      if (e.ctrlKey || e.metaKey) zoomBy(Math.exp(-e.deltaY / 300), { x: e.clientX - r.left, y: e.clientY - r.top });
      else setView((v) => ({ ...v, x: v.x - e.deltaX, y: v.y - e.deltaY }));
    };
    el.addEventListener("wheel", wheel, { passive: false });
    return () => el.removeEventListener("wheel", wheel);
  }, []);

  useEffect(() => {
    if (editText) textBox.current?.focus();
  }, [editText]);

  useEffect(() => {
    if (focusId) document.querySelector<SVGGElement>(`[data-id="${focusId.id}"]`)?.focus({ preventScroll: true });
  }, [focusId]);

  // Clipboard events reach the page's focus or selection, not always the board, so they are heard on the document.
  const clipboard = useRef<(e: ClipboardEvent) => void>(() => {});
  clipboard.current = (e) => {
    const at = document.activeElement;
    if (!editable || !e.clipboardData || !at || (at !== document.body && !svg.current?.closest(".board")?.contains(at)) || at.matches("input, textarea, select")) return;
    if (e.type === "paste") {
      const raw = e.clipboardData.getData(CLIP);
      const list = [...(e.clipboardData.files ?? [])];
      if (raw) e.preventDefault(), paste(raw);
      else if (list.length && files) e.preventDefault(), files.stage(list, center());
      return;
    }
    const clip = M.pick(elements, selected);
    if (!clip.length || window.getSelection()?.toString()) return; // text selected on the page is copied as usual
    e.preventDefault();
    const cards = Object.fromEntries(clip.flatMap((x) => { const info = x.kind === "card" && cardInfo(x); return info ? [[x.object_id!, info]] : []; }));
    e.clipboardData.setData(CLIP, JSON.stringify({ site: location.origin, project: projectId, cards, elements: clip.map(M.clean) }));
    e.clipboardData.setData("text/plain", clip.map((x) => x.text?.trim()).filter(Boolean).join("\n\n"));
    pastes.current = 0;
    if (e.type === "cut") return del();
    setNote(clip.length === 1 ? "Copied 1 element." : `Copied ${clip.length} elements.`);
  };
  useEffect(() => {
    const on = (e: ClipboardEvent) => clipboard.current(e);
    for (const t of ["copy", "cut", "paste"] as const) document.addEventListener(t, on);
    return () => { for (const t of ["copy", "cut", "paste"] as const) document.removeEventListener(t, on); };
  }, []);

  useEffect(() => {
    if (files?.note) setNote(files.note);
  }, [files?.note]);

  // The part of the board on screen, in canvas coordinates.
  function visible(): M.Box {
    const { w, h } = stageSize();
    return { x: -view.x / view.zoom, y: -view.y / view.zoom, w: w / view.zoom, h: h / view.zoom };
  }
  function insert(clip: El[], dx: number, dy: number, done: string) {
    const r = M.insert(elements, clip, dx, dy);
    if (r.elements.length > M.LIMITS.elements) return setNote(`A canvas holds at most ${M.LIMITS.elements} elements.`);
    if (M.citations(r.elements) > M.LIMITS.cards) return setNote(`Cards may cite at most ${M.LIMITS.cards} distinct revisions.`);
    change(r.elements);
    setSel(r.ids);
    setMulti(false);
    setNote(`${done} ${clip.length === 1 ? "1 element" : `${clip.length} elements`}.`);
    if (r.ids.length) setFocusId({ id: r.ids[0] });
  }
  function duplicate() {
    const clip = M.pick(elements, selected);
    if (clip.length) insert(clip, 24, 24, "Duplicated");
  }
  // Pasted elements land beside the original while it is on screen, else in the middle of the view. Images
  // of another project, entries of another Cellar, private notes on a shared canvas and the canvas itself cannot be used, so they are left out.
  function paste(raw: string) {
    let data: { site?: unknown; project?: unknown; cards?: Record<string, CardInfo>; elements?: unknown } | null = null;
    try {
      data = JSON.parse(raw);
    } catch {
      // reported below
    }
    const all = M.parseElements(data?.elements);
    if (!data || !all) return setNote("The clipboard has no canvas elements that can be pasted.");
    const known = (e: El): CardInfo | undefined => {
      const x = data.cards && Object.hasOwn(data.cards, e.object_id!) ? data.cards[e.object_id!] : undefined;
      return x && typeof x.title === "string" && typeof x.type === "string" && typeof x.current_revision === "number" ? { title: x.title, type: x.type, current_revision: x.current_revision, removed: !!x.removed, project: data.project === projectId && typeof x.project === "string" ? x.project : undefined } : undefined; // the server names it on saving
    };
    const fits = (e: El) => {
      if (e.kind === "image") return data.project === projectId;
      if (e.kind !== "card") return true;
      if (data.project !== projectId && (data.site !== location.origin || !known(e))) return false;
      return !!picking && e.object_id !== picking.selfId && (picking.canvasType === "note" || (known(e) ?? cardInfo(e))?.type !== "note");
    };
    const clip = M.remove(all, all.filter((e) => !fits(e)).map((e) => e.id));
    const left = all.filter((e) => !fits(e)).length;
    const b = M.bounds(clip);
    if (!b) return setNote("Nothing was pasted: cards and images cannot be used on this canvas.");
    for (const e of clip) {
      const info = e.kind === "card" ? known(e) : undefined;
      if (info) picking?.onCardInfo(e.object_id!, info);
    }
    const n = ++pastes.current * 24;
    const v = visible();
    const mid = { x: b.x + b.w / 2 + n, y: b.y + b.h / 2 + n };
    const near = mid.x > v.x && mid.x < v.x + v.w && mid.y > v.y && mid.y < v.y + v.h;
    const [dx, dy] = near ? [n, n] : [v.x + v.w / 2 - mid.x + n, v.y + v.h / 2 - mid.y + n];
    insert(clip, dx, dy, left ? `Left out ${left} that this canvas cannot use. Pasted` : "Pasted");
  }

  // Opens the text of an element: on the board, or in the inspector for the caption of a card or an image.
  function write(e: El, selectAll = false) {
    setSel([e.id]);
    if (!INLINE.includes(e.kind)) return setEditText((n) => n + 1);
    const b = inlineBox(e);
    const v = visible();
    if (b && (b.x < v.x || b.y < v.y || b.x + Math.min(b.w, v.w) > v.x + v.w || b.y + Math.min(b.h, v.h) > v.y + v.h)) {
      const { w, h } = stageSize();
      setView((o) => ({ ...o, x: w / 2 - (b.x + b.w / 2) * o.zoom, y: h / 2 - (b.y + b.h / 2) * o.zoom }));
    }
    setInline({ id: e.id, n: ++inlineN.current, selectAll });
  }
  // The space the text of an element takes: a connector's is around its middle.
  function inlineBox(e: El): M.Box | null {
    if (e.kind === "group") return { ...M.box(e), h: 34 };
    if (e.kind !== "arrow") return M.box(e);
    const [from, to] = [byId.get(e.from ?? ""), byId.get(e.to ?? "")];
    if (!from || !to) return null;
    return { ...M.arrowShape(M.box(from), M.box(to), e.from_side, e.to_side).mid, w: 0, h: 0 };
  }

  function center() {
    const { w, h } = stageSize();
    const n = adds.current++ % 6;
    return { x: (w / 2 - view.x) / view.zoom + n * 24, y: (h / 2 - view.y) / view.zoom + n * 24 };
  }
  function add(el: El) {
    if (elements.length >= M.LIMITS.elements) return setNote(`A canvas holds at most ${M.LIMITS.elements} elements.`);
    change([...elements, el]);
    setSel([el.id]);
    setMenu(null);
    setNote(`Added a ${M.NAME[el.kind].toLowerCase()}.`);
    if (TEXT_KINDS.includes(el.kind)) write(el, true);
  }
  const addKind = (kind: "text" | "sticky" | "shape") => {
    const c = center();
    add(M.make(kind, c.x, c.y, kind === "text" ? { text: "Text" } : {}));
  };
  function del() {
    if (!selected.length) return;
    change(M.remove(elements, selected));
    setNote(selected.length === 1 ? "Deleted 1 element." : `Deleted ${selected.length} elements.`);
    setSel([]);
    svg.current?.focus();
  }
  function doGroup() {
    const r = M.group(elements, selected);
    if (!r) return;
    change(r.elements);
    setSel([r.id]);
    setNote("Grouped. Moving the group moves its members.");
  }
  function ungroup() {
    const groups = selEls.filter((e) => e.kind === "group").map((e) => e.id);
    if (!groups.length) return;
    change(M.remove(elements, groups));
    setSel(elements.filter((e) => e.parent && groups.includes(e.parent)).map((e) => e.id));
  }
  function restack(to: "front" | "back") {
    const next = M.restack(elements, selected, to);
    if (next !== elements) change(next);
    if (selected.length) setNote(to === "front" ? "Brought to the front." : "Sent to the back.");
  }
  function finishConnect(from: string, to: string) {
    const r = M.connect(elements, from, to);
    setConnecting(null);
    if (!r) return setNote("A connector joins two different elements that are not connectors.");
    change(r.elements);
    setSel([r.id]);
    setNote("Connected.");
  }
  function startConnect() {
    const ends = selEls.filter((e) => e.kind !== "arrow");
    if (ends.length === 2) return finishConnect(ends[0].id, ends[1].id);
    if (ends.length === 1) {
      setConnecting(ends[0].id);
      setNote("Choose the element to connect to. Escape cancels.");
    }
  }
  const patch = (ids: string[], p: Partial<El>, merge?: string) => change(elements.map((e) => (ids.includes(e.id) ? { ...e, ...p } : e)), merge);

  async function exportAs(kind: "png" | "svg" | "json") {
    setMenu(null);
    const name = M.slug(title);
    try {
      if (kind === "json") {
        const doc = { version: 1, elements: elements.map(M.clean) };
        return download(new Blob([JSON.stringify(doc, null, 2)], { type: "application/json" }), `${name}.json`);
      }
      const out = exportSvg(svg.current!, elements);
      if (kind === "svg") return download(new Blob([out.text], { type: "image/svg+xml" }), `${name}.svg`);
      download(await png(out.text, out.w, out.h), `${name}.png`);
    } catch (err) {
      setNote(`Export failed: ${message(err)}`);
    }
  }

  // Pointer: drag the background to pan, or with Shift or the area tool to select; an element to move the selection, a
  // handle to resize; two fingers pinch.
  function local(x: number, y: number) {
    const r = svg.current!.getBoundingClientRect();
    return { x: x - r.left, y: y - r.top };
  }
  function down(e: PointerEvent<SVGSVGElement>) {
    if (e.pointerType === "mouse" && e.button !== 0) return;
    try {
      svg.current?.setPointerCapture(e.pointerId); // keeps a drag going outside the board
    } catch {
      // a synthetic or already released pointer cannot be captured; the drag still works inside the board
    }
    pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
    if (pointers.current.size === 2) {
      const [a, b] = [...pointers.current.values()];
      setArea(null);
      setGuides([]);
      drag.current = { kind: "pinch", dist: Math.hypot(a.x - b.x, a.y - b.y) || 1, mid: local((a.x + b.x) / 2, (a.y + b.y) / 2), view };
      return;
    }
    const t = e.target as Element;
    const handle = t.closest?.("[data-handle]")?.getAttribute("data-handle");
    const id = t.closest?.("[data-id]")?.getAttribute("data-id");
    if (editable && handle && byId.has(handle)) {
      drag.current = { kind: "resize", sx: e.clientX, sy: e.clientY, origin: elements, id: handle, b: M.box(byId.get(handle)!), key: `drag-${++dragN.current}` };
      return;
    }
    if (editable && id) {
      fromPointer.current = true;
      if (connecting) return finishConnect(connecting, id);
      let next = selected;
      if (e.shiftKey || e.metaKey || e.ctrlKey) next = selected.includes(id) ? selected.filter((x) => x !== id) : [...selected, id];
      else if (!selected.includes(id)) next = [id];
      setSel(next);
      setMulti(false);
      const ids = new Set(next.includes(id) ? next : []);
      const moving = new Set(M.pick(elements, ids).map((x) => x.id));
      const inView = new Set(M.inArea(elements, visible()));
      drag.current = {
        kind: "move", sx: e.clientX, sy: e.clientY, origin: elements, ids, key: `drag-${++dragN.current}`, moved: false,
        b: M.bounds(elements.filter((x) => moving.has(x.id))),
        others: elements.filter((x) => inView.has(x.id) && !moving.has(x.id)).map(M.box),
      };
      return;
    }
    if (!e.shiftKey) setSel([]);
    setMulti(false);
    if (editable && (areaMode || e.shiftKey)) {
      const at = local(e.clientX, e.clientY);
      drag.current = { kind: "area", from: { x: (at.x - view.x) / view.zoom, y: (at.y - view.y) / view.zoom }, keep: e.shiftKey ? selected : [] };
      return;
    }
    drag.current = { kind: "pan", sx: e.clientX, sy: e.clientY, vx: view.x, vy: view.y };
  }
  function move(e: PointerEvent<SVGSVGElement>) {
    if (!pointers.current.has(e.pointerId)) return;
    pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
    const d = drag.current;
    if (!d) return;
    if (d.kind === "pinch") {
      const [a, b] = [...pointers.current.values()];
      if (!b) return;
      const zoom = Math.min(ZOOM.max, Math.max(ZOOM.min, (d.view.zoom * Math.hypot(a.x - b.x, a.y - b.y)) / d.dist));
      const mid = local((a.x + b.x) / 2, (a.y + b.y) / 2);
      setView({ zoom, x: mid.x - (d.mid.x - d.view.x) * (zoom / d.view.zoom), y: mid.y - (d.mid.y - d.view.y) * (zoom / d.view.zoom) });
      return;
    }
    if (d.kind === "area") {
      const at = local(e.clientX, e.clientY);
      const v = viewRef.current;
      const to = { x: (at.x - v.x) / v.zoom, y: (at.y - v.y) / v.zoom };
      const box = { x: Math.min(d.from.x, to.x), y: Math.min(d.from.y, to.y), w: Math.abs(to.x - d.from.x), h: Math.abs(to.y - d.from.y) };
      setArea(box);
      return setSel([...new Set([...d.keep, ...M.inArea(elements, box)])]);
    }
    const dx = e.clientX - d.sx;
    const dy = e.clientY - d.sy;
    const z = viewRef.current.zoom;
    if (d.kind === "pan") setView((v) => ({ ...v, x: d.vx + dx, y: d.vy + dy }));
    else if (d.kind === "resize") change(M.resize(d.origin, d.id, d.b.w + dx / z, d.b.h + dy / z), d.key);
    else if (d.ids.size && (d.moved || Math.hypot(dx, dy) > 3)) {
      d.moved = true;
      // Alt moves freely.
      const s = d.b && !e.altKey ? M.snap({ ...d.b, x: d.b.x + dx / z, y: d.b.y + dy / z }, d.others, SNAP / z) : { dx: 0, dy: 0, guides: [] };
      setGuides(s.guides);
      change(M.translate(d.origin, d.ids, dx / z + s.dx, dy / z + s.dy), d.key);
    }
  }
  function up(e: PointerEvent<SVGSVGElement>) {
    pointers.current.delete(e.pointerId);
    if (pointers.current.size < 2 && drag.current?.kind === "pinch") drag.current = null;
    if (!pointers.current.size) drag.current = null;
    fromPointer.current = false;
    setArea(null);
    setGuides([]);
  }

  function focusEl(id: string) {
    if (fromPointer.current) return void (fromPointer.current = false);
    if (!editable) return;
    setSel((s) => (multi || s.includes(id) ? s : [id]));
  }

  function canvasKey(e: KeyboardEvent<SVGSVGElement>) {
    const focused = (e.target as Element).closest?.("[data-id]")?.getAttribute("data-id") ?? null;
    const mod = e.ctrlKey || e.metaKey;
    const arrows: Record<string, [number, number]> = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] };
    let handled = true;
    if (arrows[e.key]) {
      const [dx, dy] = arrows[e.key];
      if (!editable || !selected.length) setView((v) => ({ ...v, x: v.x - dx * 40, y: v.y - dy * 40 }));
      else {
        const step = e.shiftKey ? 1 : 10;
        if (e.altKey) {
          let els = elements;
          for (const x of selEls.filter((x) => x.kind !== "arrow")) els = M.resize(els, x.id, M.box(x).w + dx * step, M.box(x).h + dy * step);
          change(els, "key-resize");
        } else change(M.translate(elements, new Set(selected), dx * step, dy * step), "key-move");
      }
    } else if ((e.key === "+" || e.key === "=") && !mod) zoomBy(1.2);
    else if (e.key === "-" && !mod) zoomBy(1 / 1.2);
    else if (e.key === "0" && !mod) fit();
    else if (!editable) handled = false;
    else if (e.key === "Delete" || e.key === "Backspace") del();
    else if (e.key === "]") restack("front");
    else if (e.key === "[") restack("back");
    else if (mod && e.key.toLowerCase() === "a") setSel(elements.map((x) => x.id));
    else if (e.key === "Enter" && focused) {
      if (connecting) finishConnect(connecting, focused);
      else write(byId.get(focused)!);
    } else if (e.key === " " && focused) {
      if (!e.shiftKey) setSel([focused]), setMulti(false);
      else if (!multi) setMulti(true), setSel((s) => (s.includes(focused) ? s : [...s, focused]));
      else setSel((s) => (s.includes(focused) ? s.filter((x) => x !== focused) : [...s, focused]));
    } else handled = false;
    if (handled) e.preventDefault();
  }

  function rootKey(e: KeyboardEvent<HTMLDivElement>) {
    const t = e.target as HTMLElement;
    const typing = t.matches("input, textarea, select");
    const mod = e.ctrlKey || e.metaKey;
    if (e.key === "Escape") {
      if (typing && t.dataset.for) return (document.querySelector<SVGGElement>(`[data-id="${t.dataset.for}"]`) ?? svg.current)?.focus();
      if (menu) setMenu(null);
      else if (connecting) setConnecting(null), setNote("");
      else if (selected.length && !typing) setSel([]), setMulti(false);
      else if (areaMode) setAreaMode(false);
      else if (full) setFull(false);
      else return;
      e.preventDefault();
      return;
    }
    if (typing || !mod) return;
    const k = e.key.toLowerCase();
    if (k === "d" && editable) duplicate();
    else if (!history) return;
    else if (k === "z" && !e.shiftKey) history.undo();
    else if ((k === "z" && e.shiftKey) || k === "y") history.redo();
    else return;
    e.preventDefault();
  }

  const single = selEls.length === 1 ? selEls[0] : null;
  const ends = selEls.filter((e) => e.kind !== "arrow");
  const groups = [...elements.filter((e) => e.kind === "group"), ...elements.filter((e) => e.kind === "arrow"), ...elements.filter((e) => e.kind !== "group" && e.kind !== "arrow")];
  const pct = `${Math.round(view.zoom * 100)}%`;

  return (
    <div className={`board${full ? " full" : ""}`} onKeyDown={rootKey}>
      <div className="board-bar" role="toolbar" aria-label="Canvas tools">
        {editable && (
          <>
            {history && (
              <>
                <Tool icon="undo" label="Undo" shortcut="Ctrl+Z" onClick={history.undo} disabled={!history.canUndo} />
                <Tool icon="redo" label="Redo" shortcut="Ctrl+Shift+Z" onClick={history.redo} disabled={!history.canRedo} />
                <span className="sep" />
              </>
            )}
            <Tool icon="text" label="Add text" onClick={() => addKind("text")} />
            <Tool icon="sticky" label="Add sticky note" onClick={() => addKind("sticky")} />
            <Tool icon="shape" label="Add shape" onClick={() => addKind("shape")} />
            {picking && <Tool icon="card" label="Add card" onClick={() => setMenu(menu === "card" ? null : "card")} pressed={menu === "card"} />}
            <Tool icon="image" label="Add image" onClick={() => setMenu(menu === "image" ? null : "image")} pressed={menu === "image"} />
            <span className="sep" />
            <Tool icon="area" label="Select an area" shortcut="Shift+drag" onClick={() => setAreaMode(!areaMode)} pressed={areaMode} />
            <Tool icon="duplicate" label="Duplicate" shortcut="Ctrl+D" onClick={duplicate} disabled={!M.pick(elements, selected).length} />
            <Tool icon="group" label="Group" onClick={doGroup} disabled={!selEls.some((e) => e.kind !== "arrow" && e.kind !== "group")} />
            <Tool icon="ungroup" label="Ungroup" onClick={ungroup} disabled={!selEls.some((e) => e.kind === "group")} />
            <Tool icon="connect" label="Connect" onClick={startConnect} disabled={ends.length < 1 || ends.length > 2} pressed={!!connecting} />
            <Tool icon="delete" label="Delete" shortcut="Delete" onClick={del} disabled={!selected.length} />
            <span className="sep" />
          </>
        )}
        <Tool icon="zoomOut" label="Zoom out" shortcut="-" onClick={() => zoomBy(1 / 1.2)} />
        <span className="zoom-level" aria-label={`Zoom ${pct}`}>{pct}</span>
        <Tool icon="zoomIn" label="Zoom in" shortcut="+" onClick={() => zoomBy(1.2)} />
        <Tool icon="fit" label="Fit to content" shortcut="0" onClick={fit} />
        <span className="flex" />
        <Tool icon={full ? "exitFull" : "full"} label={full ? "Exit full screen" : "Full screen"} onClick={() => setFull(!full)} pressed={full} />
        <Tool icon="export" label="Export" onClick={() => setMenu(menu === "export" ? null : "export")} pressed={menu === "export"} />
      </div>

      <div
        className={`board-stage${over ? " over" : ""}`}
        ref={stage}
        onDragOver={(e) => {
          if (!editable || !files || !e.dataTransfer.types.includes("Files")) return;
          e.preventDefault();
          e.dataTransfer.dropEffect = "copy";
          setOver(true);
        }}
        onDragLeave={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setOver(false)}
        onDrop={(e) => {
          if (!editable || !files || !e.dataTransfer.types.includes("Files")) return;
          e.preventDefault();
          setOver(false);
          const at = local(e.clientX, e.clientY);
          files.stage([...e.dataTransfer.files], { x: (at.x - view.x) / view.zoom, y: (at.y - view.y) / view.zoom });
        }}
        style={{ backgroundSize: `${24 * view.zoom}px ${24 * view.zoom}px`, backgroundPosition: `${view.x}px ${view.y}px` }}>
        <svg
          ref={svg}
          className={`board-svg${areaMode && editable ? " picking" : ""}`}
          tabIndex={0}
          role="group"
          aria-roledescription="canvas"
          aria-label={`${title}, ${elements.length === 1 ? "1 element" : `${elements.length} elements`}`}
          aria-describedby={`${uid}-help`}
          onPointerDown={down}
          onPointerMove={move}
          onPointerUp={up}
          onPointerCancel={up}
          onDoubleClick={(e) => {
            // A captured pointer reports the board itself as the target, so the element is looked up by position.
            const at = document.elementFromPoint?.(e.clientX, e.clientY);
            const id = [e.target as Element, at].map((x) => x?.closest?.("[data-id]")?.getAttribute("data-id")).find(Boolean);
            if (editable && id && byId.has(id)) write(byId.get(id)!);
          }}
          onKeyDown={canvasKey}
        >
          <defs className="cv-defs">
            <marker id={head} viewBox="0 0 10 10" refX="9" refY="5" markerWidth="8" markerHeight="8" orient="auto-start-reverse">
              <path d="M0 0 10 5 0 10Z" className="cv-head" />
            </marker>
          </defs>
          <g className="cv-scene" transform={`translate(${view.x} ${view.y}) scale(${view.zoom})`}>
            {groups.map((e) => (
              <g
                key={e.id}
                data-id={e.id}
                className="cv-el"
                tabIndex={editable ? 0 : undefined}
                role={editable ? "button" : undefined}
                aria-pressed={editable ? selected.includes(e.id) : undefined}
                aria-label={editable ? describeEl(e, byId, e.kind === "card" ? cardInfo(e) : undefined) : undefined}
                onFocus={() => focusEl(e.id)}
              >
                <Item e={e.id === writing?.id ? { ...e, text: "" } : e} byId={byId} info={e.kind === "card" ? cardInfo(e) : undefined} api={api} projectId={projectId} head={head} />
              </g>
            ))}
            {editable &&
              selEls.map((e) => {
                if (e.kind === "arrow") {
                  const a = e.from && byId.get(e.from);
                  const b = e.to && byId.get(e.to);
                  return a && b ? <path key={`s-${e.id}`} d={M.arrowShape(M.box(a), M.box(b), e.from_side, e.to_side).d} className="cv-ui cv-sel" strokeWidth={6} strokeOpacity={0.25} /> : null;
                }
                const b = M.box(e);
                const r = 7 / view.zoom;
                return (
                  <g key={`s-${e.id}`} className="cv-ui">
                    <rect x={b.x - 4 / view.zoom} y={b.y - 4 / view.zoom} width={b.w + 8 / view.zoom} height={b.h + 8 / view.zoom} rx={4 / view.zoom} className="cv-sel" />
                    {single && (
                      <g data-handle={e.id} className="cv-handle-hit">
                        <circle cx={b.x + b.w} cy={b.y + b.h} r={r * 2.2} fill="transparent" />
                        <circle cx={b.x + b.w} cy={b.y + b.h} r={r} className="cv-handle" />
                      </g>
                    )}
                  </g>
                );
              })}
            {area && <rect x={area.x} y={area.y} width={area.w} height={area.h} className="cv-ui cv-area" />}
            {guides.map((g, i) => <line key={`g-${i}`} {...g} className="cv-ui cv-guide" />)}
          </g>
        </svg>
        {writing && inline && inlineBox(writing) && (
          <InlineText key={inline.n} e={writing} b={inlineBox(writing)!} view={view} selectAll={inline.selectAll} onText={(text) => patch([writing.id], { text }, `inline-${inline.n}`)} onClose={() => setInline((x) => (x?.n === inline.n ? null : x))} />
        )}
        <p id={`${uid}-help`} hidden>
          {editable
            ? "Tab moves between elements. Arrow keys move the selection, Shift for small steps, Alt resizes. Shift+Space adds the focused element to the selection. Enter edits its text and Escape leaves it, Delete removes the selection. Control or Command with C, X and V copies, cuts and pastes, and with D duplicates. The right and left square brackets bring the selection to the front and send it to the back. Plus, minus and 0 zoom and fit."
            : "Arrow keys pan. Plus, minus and 0 zoom and fit."}
        </p>

        {editable && !elements.length && (
          <div className="board-empty">
            <div>
              <h2>Start your canvas</h2>
              <p className="muted">Add a first element, then drag it anywhere. Everything can be undone until you save.</p>
              <div className="actions">
                <button type="button" onClick={() => addKind("sticky")}>Add a sticky note</button>
                <button type="button" className="secondary" onClick={() => addKind("text")}>Add text</button>
                <button type="button" className="secondary" onClick={() => addKind("shape")}>Add a shape</button>
                {picking && <button type="button" className="secondary" onClick={() => setMenu("card")}>Cite an entry</button>}
                <button type="button" className="secondary" onClick={() => setMenu("image")}>Place an image</button>
              </div>
            </div>
          </div>
        )}

        {editable && files && <div className="board-files">{files.panel}</div>}
        {menu === "export" && (
          <div className="board-menu end" role="menu" aria-label="Export">
            <button type="button" role="menuitem" className="quiet" onClick={() => exportAs("png")}>PNG image</button>
            <button type="button" role="menuitem" className="quiet" onClick={() => exportAs("svg")}>SVG image</button>
            <button type="button" role="menuitem" className="quiet" onClick={() => exportAs("json")}>JSON data</button>
          </div>
        )}
        {menu === "card" && picking && (
          <CardPicker
            api={api}
            projectId={projectId}
            selfId={picking.selfId}
            canvasType={picking.canvasType}
            onClose={() => setMenu(null)}
            onPick={(c, project) => {
              if (M.citations([...elements, { id: "x", kind: "card", object_id: c.object_id, revision: c.revision }]) > M.LIMITS.cards)
                return setNote(`Cards may cite at most ${M.LIMITS.cards} distinct revisions.`);
              picking.onCardInfo(c.object_id, { title: c.title, type: c.type, current_revision: c.revision, project });
              const at = center();
              add(M.make("card", at.x, at.y, { object_id: c.object_id, revision: c.revision }));
            }}
          />
        )}
        {menu === "image" && (
          <ImagePicker
            api={api}
            projectId={projectId}
            onClose={() => setMenu(null)}
            onUpload={files && (() => (setMenu(null), files.choose(center())))}
            onPick={(a, size) => {
              const at = center();
              add(M.make("image", at.x, at.y, { artifact_id: a.id, revision: a.revision, text: a.filename }, size));
            }}
          />
        )}

        {editable && selEls.length > 0 && (
          <Inspector
            els={selEls}
            info={single?.kind === "card" ? cardInfo(single) : undefined}
            textBox={textBox}
            onPatch={patch}
            onDelete={del}
            onUngroup={ungroup}
            arrangeable={M.units(elements, selected).length}
            onRestack={restack}
            onAlign={(how) => change(M.align(elements, selected, how))}
            onDistribute={(axis) => change(M.distribute(elements, selected, axis))}
          />
        )}
        <p className="board-note" role="status">{connecting ? "Choose the element to connect to. Escape cancels." : note}</p>
      </div>
    </div>
  );
}

const TEXT_LABEL: Record<M.Kind, string> = { text: "Text", sticky: "Text", shape: "Text", group: "Label", image: "Alt text", card: "Caption", arrow: "Label" };

const ALIGN: [M.Align, string][] = [["left", "Align left"], ["center", "Align centers"], ["right", "Align right"], ["top", "Align top"], ["middle", "Align middles"], ["bottom", "Align bottom"]];

function Inspector({ els, info, textBox, onPatch, onDelete, onUngroup, arrangeable, onRestack, onAlign, onDistribute }: {
  els: El[];
  info?: CardInfo;
  textBox: RefObject<HTMLTextAreaElement | null>;
  onPatch: (ids: string[], p: Partial<El>, merge?: string) => void;
  onDelete: () => void;
  onUngroup: () => void;
  arrangeable: number; // how many parts of the selection move on their own
  onRestack: (to: "front" | "back") => void;
  onAlign: (how: M.Align) => void;
  onDistribute: (axis: "x" | "y") => void;
}) {
  const one = els.length === 1 ? els[0] : null;
  const ids = els.map((e) => e.id);
  const colorable = els.every((e) => e.kind !== "image");
  const color = els.every((e) => e.color === els[0].color) ? els[0].color : undefined;
  return (
    <aside className="board-inspector" aria-label="Selected element">
      <h2>{one ? M.NAME[one.kind] : `${els.length} elements`}</h2>
      {one?.kind === "card" && (
        <p className="small">
          {info ? <><strong>{info.title}</strong> <TypeTag type={info.type} />{info.project && <> <span className="muted">in {info.project}</span></>}</> : <span className="muted">This entry is not available.</span>}
          <br />
          <span className="muted">Pinned to r{one.revision}{one.section ? `, § ${one.section}` : ""}.</span>
          {info && !info.removed && info.current_revision > (one.revision ?? 0) && (
            <button type="button" className="link strong" onClick={() => onPatch(ids, { revision: info.current_revision })}> Pin r{info.current_revision}</button>
          )}
        </p>
      )}
      {one?.kind === "image" && <p className="small muted">Artifact revision r{one.revision}.</p>}
      {one && (
        <>
          <label htmlFor={`txt-${one.id}`}>{TEXT_LABEL[one.kind]}</label>
          <textarea
            id={`txt-${one.id}`}
            ref={textBox}
            data-for={one.id}
            rows={one.kind === "text" || one.kind === "sticky" || one.kind === "shape" ? 4 : 2}
            maxLength={M.LIMITS.text}
            value={one.text ?? ""}
            onChange={(e) => onPatch(ids, { text: e.target.value }, `text-${one.id}`)}
          />
        </>
      )}
      {one?.kind === "shape" && (
        <>
          <label htmlFor={`shape-${one.id}`}>Shape</label>
          <select id={`shape-${one.id}`} value={one.shape ?? "rectangle"} onChange={(e) => onPatch(ids, { shape: e.target.value as M.Shape })}>
            {M.SHAPES.map((s) => <option key={s} value={s}>{s[0].toUpperCase() + s.slice(1)}</option>)}
          </select>
        </>
      )}
      {colorable && (
        <fieldset className="swatches">
          <legend>Color</legend>
          <button type="button" className="swatch none" aria-label="No color" aria-pressed={!color} onClick={() => onPatch(ids, { color: undefined })} />
          {M.COLORS.map((c) => (
            <button key={c} type="button" className="swatch" aria-label={c[0].toUpperCase() + c.slice(1)} aria-pressed={color === c} style={{ background: M.PALETTE[c].fill, borderColor: M.PALETTE[c].stroke }} onClick={() => onPatch(ids, { color: c })} />
          ))}
        </fieldset>
      )}
      {one?.kind === "arrow" && (["from", "to"] as const).map((end) => {
        const name = end === "from" ? "Start" : "End";
        const pointed = end === "from" ? one.from_end === "arrow" : one.to_end !== "none";
        return (
          <div key={end} className="arrow-end">
            <label htmlFor={`${end}-${one.id}`}>{name}</label>
            <select id={`${end}-${one.id}`} value={one[`${end}_side`] ?? ""} onChange={(e) => onPatch(ids, { [`${end}_side`]: e.target.value || undefined })}>
              <option value="">Nearest side</option>
              {M.SIDES.map((s) => <option key={s} value={s}>{s[0].toUpperCase() + s.slice(1)}</option>)}
            </select>
            <label className="arrow-tip">
              <input type="checkbox" aria-label={`Arrowhead at the ${name.toLowerCase()}`} checked={pointed} onChange={(e) => onPatch(ids, end === "from" ? { from_end: e.target.checked ? "arrow" : undefined } : { to_end: e.target.checked ? undefined : "none" })} />
              Arrowhead
            </label>
          </div>
        );
      })}
      {arrangeable > 0 && (
        <div className="arrange" role="group" aria-label="Arrange">
          <Tool icon="front" label="Bring to front" shortcut="]" onClick={() => onRestack("front")} />
          <Tool icon="back" label="Send to back" shortcut="[" onClick={() => onRestack("back")} />
          {arrangeable > 1 && (
            <>
              {ALIGN.map(([how, label]) => <Tool key={how} icon={how} label={label} onClick={() => onAlign(how)} />)}
              <Tool icon="spreadX" label="Distribute horizontally" onClick={() => onDistribute("x")} disabled={arrangeable < 3} />
              <Tool icon="spreadY" label="Distribute vertically" onClick={() => onDistribute("y")} disabled={arrangeable < 3} />
            </>
          )}
        </div>
      )}
      <div className="actions">
        {one?.kind === "group" && <button type="button" className="secondary small" onClick={onUngroup}>Ungroup</button>}
        <button type="button" className="secondary small" onClick={onDelete}>Delete</button>
      </div>
    </aside>
  );
}

// Entries this canvas may cite: never itself, removed entries, or a private note from a shared canvas.
function CardPicker({ api, projectId: here, selfId, canvasType, onPick, onClose }: { api: Api; projectId: string; selfId: string; canvasType: string; onPick: (c: Change, project?: string) => void; onClose: () => void }) {
  const [project, setProject] = useState<Project | null>(null); // null: this one
  const projectId = project?.id ?? here;
  const list = useLoad(() => api<{ objects: Change[] }>(p(projectId, "/objects")).then((r) => r.objects), [api, projectId]);
  const [q, setQ] = useState("");
  return (
    <div className="board-menu" role="dialog" aria-label="Cite an entry">
      <div className="row spread">
        <h2>Cite an entry</h2>
        <button type="button" className="link" onClick={onClose}>Close</button>
      </div>
      <ProjectSelect api={api} id="card-project" value={projectId} onChange={setProject} />
      <input aria-label="Filter entries" placeholder="Filter by title" value={q} autoFocus onChange={(e) => setQ(e.target.value)} />
      <Loaded state={list} what="entries">
        {(all) => {
          const rows = all.filter((c) => !c.removed && c.object_id !== selfId && (canvasType === "note" || c.type !== "note") && c.title.toLowerCase().includes(q.trim().toLowerCase()));
          return rows.length ? (
            <ul className="lines picker">
              {rows.map((c) => (
                <li key={c.object_id}>
                  <button type="button" className="quiet" onClick={() => onPick(c, projectId === here ? undefined : project!.name)}>
                    <span className="flex">{c.title}</span>
                    <TypeTag type={c.type} format={c.format} />
                    <small className="muted">r{c.revision}</small>
                  </button>
                </li>
              ))}
            </ul>
          ) : (
            <p className="muted small">No entries to cite.{canvasType !== "note" && " Private notes can only be cited from a private canvas."}</p>
          );
        }}
      </Loaded>
      <p className="hint">The card pins the current revision. Newer revisions are flagged on the card.</p>
    </div>
  );
}

function ImagePicker({ api, projectId, onPick, onUpload, onClose }: { api: Api; projectId: string; onPick: (a: Artifact, size: { width: number; height: number }) => void; onUpload?: () => void; onClose: () => void }) {
  const list = useLoad(() => api<{ artifacts: Artifact[] }>(p(projectId, "/artifacts")).then((r) => r.artifacts), [api, projectId]);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  async function choose(a: Artifact) {
    setBusy(a.id);
    setError("");
    try {
      const url = await rasterImage(api, projectId, a.id, a.revision);
      onPick(a, await naturalSize(new Blob([Uint8Array.from(atob(url.slice(url.indexOf(",") + 1)), (c) => c.charCodeAt(0))])));
    } catch (err) {
      setError(`${a.filename}: ${message(err)}`);
    } finally {
      setBusy("");
    }
  }
  return (
    <div className="board-menu" role="dialog" aria-label="Place an image">
      <div className="row spread">
        <h2>Place an image</h2>
        <button type="button" className="link" onClick={onClose}>Close</button>
      </div>
      <Loaded state={list} what="artifacts" empty="This project has no artifacts yet.">
        {(all) => (
          <ul className="lines picker">
            {all.map((a) => (
              <li key={a.id}>
                <button type="button" className="quiet" disabled={!!busy || a.size > MAX_PREVIEW} onClick={() => choose(a)}>
                  <span className="flex">{a.filename}</span>
                  <small className="muted">{busy === a.id ? "Checking…" : a.size > MAX_PREVIEW ? "Too large" : `r${a.revision}`}</small>
                </button>
              </li>
            ))}
          </ul>
        )}
      </Loaded>
      {error && <p role="alert" className="error small">{error}</p>}
      {onUpload && <div className="actions"><button type="button" className="secondary small" onClick={onUpload}>Upload images</button></div>}
      <p className="hint">PNG, JPEG, GIF or WebP up to 4 MiB, checked from the file itself.{onUpload && " You can also paste or drop images on the canvas."}</p>
    </div>
  );
}
