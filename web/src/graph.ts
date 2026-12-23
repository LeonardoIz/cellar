import type { Overview, OverviewEdge, OverviewNode, Project } from "./api";

// The map: one hub per project (and one for global memory) with its items around it. Every line is
// stored data: membership joins an item to its project, references and canvas images come from GET /overview.
export const GLOBAL_GROUP = "global";
export const COLORS = 5; // project tints --g0…--g4 in styles.css; global memory uses --gg

export type Group = { id: string; label: string; color: number | "global"; total: number; nodes: OverviewNode[] };
export type Point = { id: string; group: Group; node?: OverviewNode; x: number; y: number; r: number }; // no node: the group's hub
export type Link = { from: string; to: string; kind: "member" | OverviewEdge["kind"] };
export type Graph = { points: Point[]; links: Link[] };

// Groups follow the project list order, so a project keeps its tint; nodes keep the overview order, newest first.
export function groupOverview(ov: Overview, projects: Project[]): Group[] {
  const nodes = ov.nodes ?? [];
  const groups: Group[] = [];
  projects.forEach((p, i) => {
    const mine = nodes.filter((n) => n.kind !== "global" && n.project_id === p.id);
    if (mine.length) groups.push({ id: p.id, label: p.name, color: i % COLORS, total: mine.length, nodes: mine });
  });
  const global = nodes.filter((n) => n.kind === "global");
  if (global.length) groups.push({ id: GLOBAL_GROUP, label: "Global", color: "global", total: global.length, nodes: global });
  return groups;
}

export const hubId = (g: Group) => `hub:${g.id}`;

// Places every item near its group's hub and near what it cites: points push each other apart while lines pull. No
// randomness, so the same data always draws the same map. Bounded: fewer rounds for more points. aspect: the frame's
// width over its height, which the drawing leans towards.
export function graph(groups: Group[], edges: OverviewEdge[] | null, aspect = 1): Graph {
  const points: Point[] = [];
  const spread = groups.length > 1 ? 150 + 45 * groups.length : 0;
  groups.forEach((g, i) => {
    const a = (i / groups.length) * 2 * Math.PI - Math.PI / 2;
    const [cx, cy] = [Math.cos(a) * spread, Math.sin(a) * spread];
    points.push({ id: hubId(g), group: g, x: cx, y: cy, r: 11 });
    // A sunflower around the hub: a start with no two points in the same place.
    g.nodes.forEach((node, j) => points.push({ id: node.id, group: g, node, x: cx + Math.cos(j * 2.4) * (40 + 9 * Math.sqrt(j)), y: cy + Math.sin(j * 2.4) * (40 + 9 * Math.sqrt(j)), r: 5 }));
  });
  const at = new Map(points.map((p, i) => [p.id, i]));
  const links: Link[] = points.flatMap((p) => (p.node ? [{ from: p.id, to: hubId(p.group), kind: "member" as const }] : []));
  for (const e of edges ?? []) if (at.has(e.from) && at.has(e.to) && e.from !== e.to) links.push({ from: e.from, to: e.to, kind: e.kind });

  const n = points.length;
  const rounds = Math.min(260, Math.ceil(3e7 / (n * n + 1)));
  const dx = new Float64Array(n);
  const dy = new Float64Array(n);
  for (let t = 0; t < rounds; t++) {
    const heat = 14 * (1 - t / rounds) + 0.5; // the farthest a point moves this round
    dx.fill(0);
    dy.fill(0);
    for (let i = 0; i < n; i++)
      for (let j = i + 1; j < n; j++) {
        const x = points[i].x - points[j].x;
        const y = points[i].y - points[j].y;
        const d2 = Math.max(x * x + y * y, 1);
        const apart = points[i].group !== points[j].group;
        const f = (points[i].node || points[j].node ? (apart ? 5200 : 1900) : 24000) / d2; // groups keep apart, hubs most of all
        const d = Math.sqrt(d2);
        dx[i] += (x / d) * f, dy[i] += (y / d) * f;
        dx[j] -= (x / d) * f, dy[j] -= (y / d) * f;
      }
    for (const l of links) {
      const [i, j] = [at.get(l.from)!, at.get(l.to)!];
      const x = points[j].x - points[i].x;
      const y = points[j].y - points[i].y;
      const d = Math.max(Math.hypot(x, y), 1);
      const f = (l.kind === "member" ? 0.09 : 0.03) * (d - 62);
      dx[i] += (x / d) * f, dy[i] += (y / d) * f;
      dx[j] -= (x / d) * f, dy[j] -= (y / d) * f;
    }
    for (let i = 0; i < n; i++) {
      dx[i] -= (points[i].x * 0.012) / aspect; // a light pull to the middle keeps everything together
      dy[i] -= points[i].y * 0.012 * aspect;
      const d = Math.max(Math.hypot(dx[i], dy[i]), 1e-6);
      const step = Math.min(d, heat) / d;
      points[i].x += dx[i] * step;
      points[i].y += dy[i] * step;
    }
  }
  return { points, links };
}

export type View = { k: number; x: number; y: number }; // screen = point × k + (x, y)

// The view that shows every point, with room around it for labels.
export function fitView(points: Point[], width: number, height: number): View {
  if (!points.length) return { k: 1, x: width / 2, y: height / 2 };
  const xs = points.map((p) => p.x);
  const ys = points.map((p) => p.y);
  const [l, r, t, b] = [Math.min(...xs), Math.max(...xs), Math.min(...ys), Math.max(...ys)];
  const k = clampZoom(Math.min((width - Math.min(200, width * 0.38)) / Math.max(r - l, 1), (height - 90) / Math.max(b - t, 1), 1.7));
  return { k, x: width / 2 - ((l + r) / 2) * k, y: height / 2 - ((t + b) / 2) * k };
}
export const clampZoom = (k: number) => Math.min(4, Math.max(0.15, k));

// A name as the map draws it: long ones end at a word where they can, and their point's tooltip and accessible name
// keep the rest.
export function short(text: string, hub = false) {
  const all = [...text];
  const max = hub ? 24 : 28;
  if (all.length <= max) return text;
  const cut = all.slice(0, max - 1).join("");
  const word = cut.lastIndexOf(" ");
  return `${(word > cut.length / 2 ? cut.slice(0, word) : cut).trimEnd()}…`;
}

export type Measure = (text: string, hub: boolean) => number; // label width in px: 13px sans, or the 600 15px serif hub name
export const estimate: Measure = (t, hub) => [...short(t, hub)].length * (hub ? 9 : 7); // generous, for when nothing can measure

const CLEAR = 120; // how far from its point a hub's name may go to find room

// Which labels show at this zoom, and how far under (or, negative, over) their point the text sits: every hub's, at
// the nearest place that covers nothing, then as many items as fit beside their point, the most connected and then the
// newest first. The rest show on hover, on focus or further in.
export function labels(g: Graph, k: number, measure: Measure = estimate): Map<string, number> {
  const degree = new Map<string, number>();
  for (const l of g.links) for (const id of [l.from, l.to]) degree.set(id, (degree.get(id) ?? 0) + 1);
  const boxes = g.points.map((p) => ({ id: p.id, l: p.x * k - p.r, r: p.x * k + p.r, t: p.y * k - p.r, b: p.y * k + p.r }));
  const hubs = g.points.filter((p) => !p.node);
  const shown = new Map<string, number>();
  const order = [...g.points].sort((a, b) => +!!a.node - +!!b.node || degree.get(b.id)! - degree.get(a.id)! || (b.node?.updated_at ?? "").localeCompare(a.node?.updated_at ?? ""));
  for (const p of order) {
    const w = measure(p.node?.title ?? p.group.label, !p.node) / 2 + 3;
    const h = p.node ? 16 : 20;
    let best = { hits: Infinity, dy: 0, box: boxes[0] };
    for (let away = 4; best.hits && away <= (p.node ? 4 : CLEAR); away += 6)
      for (const top of [p.r + away, -p.r - away - h]) {
        const t = p.y * k + top;
        const box = { id: `label:${p.id}`, l: p.x * k - w, r: p.x * k + w, t, b: t + h };
        // Another project's hub nearer than its own would make the name read as that project's.
        const from = (q: (typeof hubs)[number]) => Math.hypot(q.x * k - p.x * k, q.y * k - t - h / 2);
        if (!p.node && hubs.some((q) => q !== p && from(q) < from(p))) continue;
        const hits = boxes.filter((o) => o.id !== p.id && o.l < box.r && box.l < o.r && o.t < box.b && box.t < o.b)
          .reduce((n, o) => n + (o.id.startsWith("label:") ? 100 : 1), 0); // a name over a point is still readable
        if (hits < best.hits) best = { hits, dy: top + h - 5, box };
      }
    if (p.node && best.hits) continue;
    boxes.push(best.box);
    shown.set(p.id, best.dy);
  }
  return shown;
}

const OBJECT: Record<string, string> = { document: "Note", note: "Private note", handoff: "Handoff", decision: "Decision", finding: "Finding", skill: "Skill" };
const CANVAS: Record<string, string> = { document: "Canvas", note: "Private canvas" };
const GLOBAL: Record<string, string> = { context: "Context", decision: "Decision", finding: "Finding", skill: "Skill" };

export function kindLabel(n: Pick<OverviewNode, "kind" | "type" | "format">) {
  if (n.kind === "artifact") return "Artifact";
  if (n.kind === "global") return GLOBAL[n.type ?? ""] ?? "Global";
  return (n.format === "canvas" && CANVAS[n.type ?? ""]) || OBJECT[n.type ?? ""] || n.type || "Entry";
}
