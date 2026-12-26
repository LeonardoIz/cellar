// The canvas content model, mirroring internal/core/canvas.go. Pure functions only: the board and editor build on them.

export const COLORS = ["gray", "red", "orange", "yellow", "green", "blue", "purple", "pink"] as const;
export type Color = (typeof COLORS)[number];
export const SHAPES = ["rectangle", "ellipse", "diamond"] as const;
export type Shape = (typeof SHAPES)[number];
export const SIDES = ["top", "right", "bottom", "left"] as const;
export type Side = (typeof SIDES)[number];
export type End = "none" | "arrow";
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
  from_side?: Side; // absent: the nearest
  to_side?: Side;
  from_end?: End; // absent: none
  to_end?: End; // absent: arrow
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

const FIELDS = ["id", "kind", "x", "y", "width", "height", "text", "shape", "color", "parent", "from", "to", "from_side", "to_side", "from_end", "to_end", "artifact_id", "object_id", "revision", "section"] as const;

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
export function make(kind: Exclude<Kind, "arrow" | "group">, cx: number, cy: number, extra: Partial<El> = {}, at = { width: SIZE[kind].w, height: SIZE[kind].h }): El {
  const { width: w, height: h } = at;
  const base: El = { id: newId(kind), kind, x: coord(cx - w / 2), y: coord(cy - h / 2), width: w, height: h };
  if (kind === "sticky") base.color = "yellow";
  if (kind === "shape") base.shape = "rectangle";
  return { ...base, ...extra };
}

// The size an image of w by h pixels is placed at: its own shape, no larger than the default space for one.
export function imageSize(w: number, h: number): { width: number; height: number } {
  if (!(w > 0 && h > 0)) return { width: SIZE.image.w, height: SIZE.image.h };
  const k = Math.min(1, SIZE.image.w / w, SIZE.image.h / h);
  return { width: size(w * k), height: size(h * k) };
}

// Draws ids above the rest, in their order; IDs that are not in els are ignored.
export function raise(els: El[], ids: string[]): El[] {
  const byId = new Map(els.map((e) => [e.id, e]));
  const up = ids.flatMap((id) => byId.get(id) ?? []);
  const set = new Set(ids);
  return [...els.filter((e) => !set.has(e.id)), ...up];
}

// Moves elements, and the members of any group among them, above or below everything else. The same array when they
// are already there.
export function restack(els: El[], ids: Iterable<string>, to: "front" | "back"): El[] {
  const set = new Set([...ids, ...pick(els, ids).map((e) => e.id)]);
  const [moved, rest] = [els.filter((e) => set.has(e.id)), els.filter((e) => !set.has(e.id))];
  const out = to === "front" ? [...rest, ...moved] : [...moved, ...rest];
  return out.every((e, i) => e === els[i]) ? els : out;
}

// The batch that turns base into draft: changed or new elements, removed IDs and, when the order is not what those
// leave, the IDs to bring to the front.
export function diff(base: El[], draft: El[]) {
  const before = new Map(base.map((e) => [e.id, e]));
  const ids = new Set(draft.map((e) => e.id));
  const order = [...base.filter((e) => ids.has(e.id)), ...draft.filter((e) => !before.has(e.id))];
  let kept = 0; // how much of the draft's start is already in order: the rest goes to the front
  for (const e of order) if (e.id === draft[kept]?.id) kept++;
  return {
    upsert: draft.filter((e) => !same(before.get(e.id), e)).map(clean),
    delete: base.filter((e) => !ids.has(e.id)).map((e) => e.id),
    front: draft.slice(kept).map((e) => e.id),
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
  const { upsert, delete: del, front } = diff(base, mine);
  const before = new Map(base.map((e) => [e.id, e]));
  const after = new Map(theirs.map((e) => [e.id, e]));
  const changedByThem = (id: string) => (before.has(id) ? !same(before.get(id), after.get(id)) : after.has(id));
  const clashes = upsert.filter((e) => changedByThem(e.id)).length + del.filter((id) => after.has(id) && changedByThem(id)).length;
  const gone = new Set(del);
  const up = new Map(upsert.map((e) => [e.id, e]));
  const out = theirs.filter((e) => !gone.has(e.id)).map((e) => up.get(e.id) ?? e);
  for (const e of upsert) if (!after.has(e.id)) out.push(e);
  return { elements: tidy(raise(out, front)), clashes };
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

// ---------- Copies ----------

// What a copy of ids carries: the elements, the members of any group among them and the connectors between them.
export function pick(els: El[], ids: Iterable<string>): El[] {
  const set = new Set(ids);
  for (const e of els) if (e.parent && set.has(e.parent)) set.add(e.id);
  return els.filter((e) => (e.kind === "arrow" ? set.has(e.from!) && set.has(e.to!) : set.has(e.id)));
}

// Adds copies of clip under new IDs, shifted by (dx, dy). A copied member stays in its group when that group is not
// copied but exists here. ids: the copies to select, without connectors or the members of a copied group.
export function insert(els: El[], clip: El[], dx: number, dy: number): { elements: El[]; ids: string[] } {
  const ids = new Map(clip.map((e) => [e.id, newId(e.kind)]));
  const here = new Set(els.filter((e) => e.kind === "group").map((e) => e.id));
  const copies = clip.map((e): El => {
    const id = ids.get(e.id)!;
    if (e.kind === "arrow") return { ...e, id, from: ids.get(e.from!), to: ids.get(e.to!) };
    const b = box(e);
    const parent = e.parent && (ids.get(e.parent) ?? (here.has(e.parent) ? e.parent : undefined));
    return { ...e, id, x: coord(b.x + dx), y: coord(b.y + dy), width: b.w, height: b.h, parent };
  });
  const made = new Set(ids.values());
  return { elements: tidy([...els, ...copies]), ids: copies.filter((e) => e.kind !== "arrow" && !(e.parent && made.has(e.parent))).map((e) => e.id) };
}

// Clipboard elements are untrusted: only known fields of the right type and range get through. Null when nothing does.
export function parseElements(raw: unknown): El[] | null {
  if (!Array.isArray(raw) || raw.length > LIMITS.elements) return null;
  const seen = new Set<string>();
  const out: El[] = [];
  for (const r of raw as Record<string, unknown>[]) {
    if (!r || typeof r !== "object" || typeof r.id !== "string" || !/^[\w-]{1,64}$/.test(r.id) || seen.has(r.id)) continue;
    if (typeof r.kind !== "string" || !Object.hasOwn(NAME, r.kind)) continue;
    const e: Record<string, unknown> = {};
    for (const f of FIELDS) {
      const number = f === "x" || f === "y" || f === "width" || f === "height" || f === "revision";
      if (number ? Number.isFinite(r[f]) : typeof r[f] === "string") e[f] = r[f];
    }
    const el = e as El;
    if (el.kind === "image" && !el.artifact_id) continue;
    if (el.kind === "card" && !el.object_id) continue;
    if (el.kind === "shape" && !SHAPES.includes(el.shape!)) el.shape = "rectangle";
    if (el.color && !COLORS.includes(el.color)) delete el.color;
    for (const f of ["from_side", "to_side"] as const) if (el[f] && !SIDES.includes(el[f])) delete el[f];
    for (const f of ["from_end", "to_end"] as const) if (el[f] && el[f] !== "none" && el[f] !== "arrow") delete el[f];
    if (el.text) el.text = el.text.slice(0, LIMITS.text);
    if (el.kind !== "arrow") {
      const b = box(el);
      Object.assign(el, { x: coord(b.x), y: coord(b.y), width: size(b.w), height: size(b.h) });
    }
    seen.add(el.id);
    out.push(el);
  }
  return out.length ? tidy(out) : null;
}

// ---------- Arranging ----------

const meets = (a: Box, b: Box) => a.x <= b.x + b.w && b.x <= a.x + a.w && a.y <= b.y + b.h && b.y <= a.y + a.h;

// The elements an area selects: those it touches, but a group only when it is wholly inside, so that dragging within
// a group picks its members. Connectors follow their ends and are never picked.
export const inArea = (els: El[], area: Box) =>
  els
    .filter((e) => {
      if (e.kind === "arrow") return false;
      const b = box(e);
      return e.kind === "group" ? b.x >= area.x && b.y >= area.y && b.x + b.w <= area.x + area.w && b.y + b.h <= area.y + area.h : meets(b, area);
    })
    .map((e) => e.id);

// The parts of a selection that move on their own: no connectors, and no members of a group that is also selected.
export const units = (els: El[], ids: Iterable<string>) => {
  const set = new Set(ids);
  return els.filter((e) => set.has(e.id) && e.kind !== "arrow" && !(e.parent && set.has(e.parent)));
};

export type Align = "left" | "center" | "right" | "top" | "middle" | "bottom";

// Lines the selection up on its own bounds. A group moves with its members.
export function align(els: El[], ids: Iterable<string>, how: Align): El[] {
  const us = units(els, ids);
  const all = bounds(us);
  if (!all || us.length < 2) return els;
  return us.reduce((out, e) => {
    const b = box(e);
    const dx = how === "left" ? all.x - b.x : how === "center" ? all.x + all.w / 2 - (b.x + b.w / 2) : how === "right" ? all.x + all.w - (b.x + b.w) : 0;
    const dy = how === "top" ? all.y - b.y : how === "middle" ? all.y + all.h / 2 - (b.y + b.h / 2) : how === "bottom" ? all.y + all.h - (b.y + b.h) : 0;
    return translate(out, new Set([e.id]), dx, dy);
  }, els);
}

// Leaves the same gap between neighbours along an axis; the first and the last stay where they are.
export function distribute(els: El[], ids: Iterable<string>, axis: "x" | "y"): El[] {
  const side = axis === "x" ? "w" : "h";
  const us = units(els, ids).sort((a, b) => box(a)[axis] + box(a)[side] / 2 - (box(b)[axis] + box(b)[side] / 2));
  if (us.length < 3) return els;
  const first = box(us[0]);
  const last = box(us.at(-1)!);
  const inner = us.slice(1, -1);
  const gap = (last[axis] - (first[axis] + first[side]) - inner.reduce((n, e) => n + box(e)[side], 0)) / (us.length - 1);
  let at = first[axis] + first[side] + gap;
  return inner.reduce((out, e) => {
    const d = at - box(e)[axis];
    at += box(e)[side] + gap;
    return translate(out, new Set([e.id]), axis === "x" ? d : 0, axis === "y" ? d : 0);
  }, els);
}

export type Guide = { x1: number; y1: number; x2: number; y2: number };

// The nudge that lines an edge or the centre of b up with one of others, at most tol away on each axis, and the lines
// to draw for it.
export function snap(b: Box, others: Box[], tol: number): { dx: number; dy: number; guides: Guide[] } {
  const lines = (o: Box, axis: "x" | "y") => (axis === "x" ? [o.x, o.x + o.w / 2, o.x + o.w] : [o.y, o.y + o.h / 2, o.y + o.h]);
  const nearest = (axis: "x" | "y") => {
    let best: { d: number; at: number; o: Box } | null = null;
    for (const o of others)
      for (const at of lines(o, axis))
        for (const mine of lines(b, axis)) {
          const d = at - mine;
          if (Math.abs(d) <= tol && (!best || Math.abs(d) < Math.abs(best.d))) best = { d, at, o };
        }
    return best;
  };
  const x = nearest("x");
  const y = nearest("y");
  const m = { ...b, x: b.x + (x?.d ?? 0), y: b.y + (y?.d ?? 0) };
  const guides: Guide[] = [];
  if (x) guides.push({ x1: x.at, x2: x.at, y1: Math.min(m.y, x.o.y), y2: Math.max(m.y + m.h, x.o.y + x.o.h) });
  if (y) guides.push({ y1: y.at, y2: y.at, x1: Math.min(m.x, y.o.x), x2: Math.max(m.x + m.w, y.o.x + y.o.w) });
  return { dx: x?.d ?? 0, dy: y?.d ?? 0, guides };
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

type Point = { x: number; y: number };
const NORMAL: Record<Side, Point> = { top: { x: 0, y: -1 }, right: { x: 1, y: 0 }, bottom: { x: 0, y: 1 }, left: { x: -1, y: 0 } };

// How a connector is drawn: a straight line between the nearest edges, or, once a side is fixed, a curve that leaves
// and arrives square to its sides. mid is where its label goes; points outline it.
export function arrowShape(a: Box, b: Box, from?: Side, to?: Side): { d: string; mid: Point; points: Point[] } {
  if (!from && !to) {
    const { x1, y1, x2, y2 } = arrowPoints(a, b);
    return { d: `M${x1} ${y1}L${x2} ${y2}`, mid: { x: (x1 + x2) / 2, y: (y1 + y2) / 2 }, points: [{ x: x1, y: y1 }, { x: x2, y: y2 }] };
  }
  const facing = (one: Box, other: Box): Side => {
    const dx = other.x + other.w / 2 - (one.x + one.w / 2);
    const dy = other.y + other.h / 2 - (one.y + one.h / 2);
    return Math.abs(dx) * one.h >= Math.abs(dy) * one.w ? (dx >= 0 ? "right" : "left") : dy >= 0 ? "bottom" : "top";
  };
  const [n, m] = [NORMAL[from ?? facing(a, b)], NORMAL[to ?? facing(b, a)]];
  const on = (o: Box, v: Point) => ({ x: o.x + (o.w * (1 + v.x)) / 2, y: o.y + (o.h * (1 + v.y)) / 2 });
  const [p, q] = [on(a, n), on(b, m)];
  const reach = clamp(Math.hypot(q.x - p.x, q.y - p.y) / 2, 24, 160);
  const [c, d] = [{ x: p.x + n.x * reach, y: p.y + n.y * reach }, { x: q.x + m.x * reach, y: q.y + m.y * reach }];
  const at = (t: number): Point => {
    const u = 1 - t;
    const mix = (k: "x" | "y") => u ** 3 * p[k] + 3 * u * u * t * c[k] + 3 * u * t * t * d[k] + t ** 3 * q[k];
    return { x: mix("x"), y: mix("y") };
  };
  return { d: `M${p.x} ${p.y}C${c.x} ${c.y} ${d.x} ${d.y} ${q.x} ${q.y}`, mid: at(0.5), points: Array.from({ length: 9 }, (_, i) => at(i / 8)) };
}

// Everything drawn: the elements, and the connectors that curve beyond them.
export function extent(els: El[]): Box | null {
  const b = bounds(els);
  if (!b) return null;
  const byId = new Map(els.map((e) => [e.id, e]));
  const points = els.flatMap((e) => {
    const [from, to] = [byId.get(e.from ?? ""), byId.get(e.to ?? "")];
    return e.kind === "arrow" && from && to ? arrowShape(box(from), box(to), e.from_side, e.to_side).points : [];
  });
  const [x, y] = [Math.min(b.x, ...points.map((p) => p.x)), Math.min(b.y, ...points.map((p) => p.y))];
  return { x, y, w: Math.max(b.x + b.w, ...points.map((p) => p.x)) - x, h: Math.max(b.y + b.h, ...points.map((p) => p.y)) - y };
}

export const slug = (title: string) => title.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "canvas";
