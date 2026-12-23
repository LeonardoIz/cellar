// The canvas content model, mirroring internal/core/canvas.go. Pure functions only: the board and editor build on them.

export const COLORS = ["gray", "red", "orange", "yellow", "green", "blue", "purple", "pink"] as const;
export type Color = (typeof COLORS)[number];
export const SHAPES = ["rectangle", "ellipse", "diamond"] as const;
export type Shape = (typeof SHAPES)[number];
export type Kind = "text" | "sticky" | "shape" | "group" | "image" | "card" | "arrow";

export type El = {
  id: string;
  kind: Kind;
  x?: number;
  y?: number;
  width?: number;
  height?: number;
  text?: string;
  shape?: Shape;
  color?: Color;
  parent?: string;
  from?: string;
  to?: string;
  artifact_id?: string;
  object_id?: string;
  revision?: number;
  section?: string;
};
export type CanvasContent = { version: number; elements: El[] };

// The server's limits: anything beyond them is refused when saving.
export const LIMITS = { elements: 1000, text: 4000, coord: 1e6, size: 1e5, cards: 50 };
export const MIN_SIZE = 20;

// Pastel fills keep dark text readable in both themes; strokes carry the hue.
export const PALETTE: Record<Color, { fill: string; stroke: string }> = {
  gray: { fill: "#f5f5f4", stroke: "#78716c" },
  red: { fill: "#fee2e2", stroke: "#dc2626" },
  orange: { fill: "#ffedd5", stroke: "#ea580c" },
  yellow: { fill: "#fef3c7", stroke: "#d97706" },
  green: { fill: "#dcfce7", stroke: "#16a34a" },
  blue: { fill: "#dbeafe", stroke: "#2563eb" },
  purple: { fill: "#ede9fe", stroke: "#7c3aed" },
  pink: { fill: "#fce7f3", stroke: "#db2777" },
};
export const PAPER_INK = "#1c1917"; // text on a pastel fill, whatever the theme

const SIZE: Record<Kind, { w: number; h: number }> = {
  text: { w: 240, h: 60 },
  sticky: { w: 200, h: 160 },
  shape: { w: 180, h: 120 },
  group: { w: 320, h: 240 },
  image: { w: 320, h: 240 },
  card: { w: 260, h: 110 },
  arrow: { w: 0, h: 0 },
};

export const NAME: Record<Kind, string> = { text: "Text", sticky: "Sticky note", shape: "Shape", group: "Group", image: "Image", card: "Card", arrow: "Connector" };

const FIELDS = ["id", "kind", "x", "y", "width", "height", "text", "shape", "color", "parent", "from", "to", "artifact_id", "object_id", "revision", "section"] as const;

// The element as the server stores it: fields in one order, empty ones left out.
export function clean(e: El): El {
  const out: Record<string, unknown> = {};
  for (const f of FIELDS) if (e[f] !== undefined && e[f] !== "" && e[f] !== 0) out[f] = e[f];
  return out as El;
}

export const same = (a?: El, b?: El) => !!a && !!b && JSON.stringify(clean(a)) === JSON.stringify(clean(b));

export const newId = (kind: Kind) => `${kind}-${crypto.randomUUID().slice(0, 8)}`;

export type Box = { x: number; y: number; w: number; h: number };
export const box = (e: El): Box => ({ x: e.x ?? 0, y: e.y ?? 0, w: e.width || SIZE[e.kind].w, h: e.height || SIZE[e.kind].h });
const clamp = (v: number, lo: number, hi: number) => Math.min(hi, Math.max(lo, v));
const coord = (v: number) => clamp(Math.round(v), -LIMITS.coord, LIMITS.coord);
const size = (v: number) => clamp(Math.round(v), MIN_SIZE, LIMITS.size);

// A new element of kind centred on (cx, cy).
export function make(kind: Exclude<Kind, "arrow" | "group">, cx: number, cy: number, extra: Partial<El> = {}): El {
  const { w, h } = SIZE[kind];
  const base: El = { id: newId(kind), kind, x: coord(cx - w / 2), y: coord(cy - h / 2), width: w, height: h };
  if (kind === "sticky") base.color = "yellow";
  if (kind === "shape") base.shape = "rectangle";
  return { ...base, ...extra };
}

// The batch that turns base into draft: changed or new elements, and removed IDs.
export function diff(base: El[], draft: El[]) {
  const before = new Map(base.map((e) => [e.id, e]));
  const ids = new Set(draft.map((e) => e.id));
  return {
    upsert: draft.filter((e) => !same(before.get(e.id), e)).map(clean),
    delete: base.filter((e) => !ids.has(e.id)).map((e) => e.id),
  };
}

// Drops what would dangle: arrows whose ends are gone, and parents that are no longer groups.
export function tidy(els: El[]): El[] {
  const kinds = new Map(els.map((e) => [e.id, e.kind]));
  return els
    .filter((e) => e.kind !== "arrow" || (e.from !== e.to && [e.from, e.to].every((id) => !!id && kinds.has(id!) && kinds.get(id!) !== "arrow")))
    .map((e) => (e.parent && kinds.get(e.parent) !== "group" ? { ...e, parent: undefined } : e));
}

export const remove = (els: El[], ids: Iterable<string>) => {
  const gone = new Set(ids);
  return tidy(els.filter((e) => !gone.has(e.id)));
};

// Re-applies the changes from base to mine on top of theirs. Mine wins where both sides changed the same element;
// clashes counts those elements.
export function rebase(base: El[], mine: El[], theirs: El[]) {
  const { upsert, delete: del } = diff(base, mine);
  const before = new Map(base.map((e) => [e.id, e]));
  const after = new Map(theirs.map((e) => [e.id, e]));
  const changedByThem = (id: string) => (before.has(id) ? !same(before.get(id), after.get(id)) : after.has(id));
  const clashes = upsert.filter((e) => changedByThem(e.id)).length + del.filter((id) => after.has(id) && changedByThem(id)).length;
  const gone = new Set(del);
  const up = new Map(upsert.map((e) => [e.id, e]));
  const out = theirs.filter((e) => !gone.has(e.id)).map((e) => up.get(e.id) ?? e);
  for (const e of upsert) if (!after.has(e.id)) out.push(e);
  return { elements: tidy(out), clashes };
}

// Moves ids, and the children of any group among them, by (dx, dy) from their positions in els.
export function translate(els: El[], ids: Set<string>, dx: number, dy: number): El[] {
  return els.map((e) =>
    e.kind !== "arrow" && (ids.has(e.id) || (e.parent && ids.has(e.parent))) ? { ...e, x: coord(box(e).x + dx), y: coord(box(e).y + dy) } : e,
  );
}

export const resize = (els: El[], id: string, w: number, h: number) =>
  els.map((e) => (e.id === id && e.kind !== "arrow" ? { ...e, ...{ x: box(e).x, y: box(e).y }, width: size(w), height: size(h) } : e));

export function bounds(els: El[]): Box | null {
  const boxes = els.filter((e) => e.kind !== "arrow").map(box);
  if (!boxes.length) return null;
  const x = Math.min(...boxes.map((b) => b.x));
  const y = Math.min(...boxes.map((b) => b.y));
  return { x, y, w: Math.max(...boxes.map((b) => b.x + b.w)) - x, h: Math.max(...boxes.map((b) => b.y + b.h)) - y };
}

// Wraps the members (elements that are neither arrows nor groups) in a new group. Groups do not nest.
export function group(els: El[], ids: string[]): { elements: El[]; id: string } | null {
  const members = els.filter((e) => ids.includes(e.id) && e.kind !== "arrow" && e.kind !== "group");
  const b = bounds(members);
  if (!b) return null;
  const g: El = { id: newId("group"), kind: "group", x: coord(b.x - 24), y: coord(b.y - 40), width: size(b.w + 48), height: size(b.h + 64), text: "Group" };
  const set = new Set(members.map((e) => e.id));
  return { elements: tidy([...els.map((e) => (set.has(e.id) ? { ...e, parent: g.id } : e)), g]), id: g.id };
}

export function connect(els: El[], from: string, to: string): { elements: El[]; id: string } | null {
  const ok = (id: string) => els.some((e) => e.id === id && e.kind !== "arrow");
  if (from === to || !ok(from) || !ok(to)) return null;
  const a: El = { id: newId("arrow"), kind: "arrow", from, to };
  return { elements: [...els, a], id: a.id };
}

// Distinct card citations, as the server counts them against its limit.
export const citations = (els: El[]) => new Set(els.filter((e) => e.kind === "card").map((e) => `${e.object_id}\n${e.revision ?? 0}\n${e.section ?? ""}`)).size;

// Text broken into lines of roughly width pixels at fontSize, at most max lines; a cut ends with an ellipsis.
export function wrapLines(text: string, width: number, fontSize: number, max: number): string[] {
  const per = Math.max(1, Math.floor(width / (fontSize * 0.56)));
  const lines: string[] = [];
  for (const para of text.split("\n")) {
    let line = "";
    for (let word of para.split(/\s+/).filter(Boolean)) {
      while (word.length > per) {
        if (line) lines.push(line), (line = "");
        lines.push(word.slice(0, per));
        word = word.slice(per);
      }
      if (!line) line = word;
      else if (line.length + 1 + word.length <= per) line += ` ${word}`;
      else lines.push(line), (line = word);
    }
    lines.push(line);
  }
  while (lines.length && !lines.at(-1)) lines.pop();
  if (max < 1) return [];
  if (lines.length <= max) return lines;
  const cut = lines.slice(0, max);
  cut[max - 1] = `${cut[max - 1].slice(0, Math.max(0, per - 1))}…`;
  return cut;
}

// Where a connector from a to b leaves a and reaches b: centre to centre, clipped at each box's edge.
export function arrowPoints(a: Box, b: Box) {
  const ca = { x: a.x + a.w / 2, y: a.y + a.h / 2 };
  const cb = { x: b.x + b.w / 2, y: b.y + b.h / 2 };
  const dx = cb.x - ca.x;
  const dy = cb.y - ca.y;
  const edge = (bx: Box) => {
    const t = Math.min(dx ? bx.w / 2 / Math.abs(dx) : Infinity, dy ? bx.h / 2 / Math.abs(dy) : Infinity);
    return Number.isFinite(t) ? Math.min(t, 0.5) : 0;
  };
  const ta = edge(a);
  const tb = edge(b);
  return { x1: ca.x + dx * ta, y1: ca.y + dy * ta, x2: cb.x - dx * tb, y2: cb.y - dy * tb };
}

export const slug = (title: string) => title.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "canvas";
