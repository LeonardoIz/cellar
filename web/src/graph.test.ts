import { expect, test } from "vitest";
import type { Overview, OverviewNode } from "./api";
import { fitView, graph, groupOverview, kindLabel, labels } from "./graph";

const at = (m: number) => new Date(Date.UTC(2026, 11, 20, 9, 59 - m)).toISOString();
const obj = (id: string, project_id: string, m: number, extra: Partial<OverviewNode> = {}): OverviewNode => ({ kind: "object", id, project_id, type: "document", format: "markdown", title: id, revision: 1, updated_at: at(m), ...extra });
const projects = [
  { id: "p1", slug: "harbor", name: "Harbor" },
  { id: "p2", slug: "empty", name: "Empty" },
  { id: "p3", slug: "pier", name: "Pier" },
];

test("groups follow the project order, skip empty projects and put global memory last", () => {
  const ov: Overview = {
    limit: 200,
    truncated: false,
    edges_truncated: false,
    nodes: [obj("a", "p3", 0), { kind: "global", id: "g", type: "decision", title: "Rule", revision: 2, updated_at: at(1) }, obj("b", "p1", 2), obj("c", "p1", 3), obj("orphan", "p9", 4)],
    edges: null,
  };
  const groups = groupOverview(ov, projects);
  expect(groups.map((g) => [g.id, g.color, g.nodes.map((n) => n.id)])).toEqual([
    ["p1", 0, ["b", "c"]],
    ["p3", 2, ["a"]], // the tint follows the project's place in the list, so it is stable as others fill up
    ["global", "global", ["g"]],
  ]);
  expect(groupOverview({ ...ov, nodes: null }, projects)).toEqual([]);
});

test("the map draws only real lines, the same way every time", () => {
  const ov: Overview = {
    limit: 200,
    truncated: false,
    edges_truncated: true,
    nodes: [obj("n1", "p1", 0), obj("n2", "p1", 1), obj("m1", "p3", 3)],
    edges: [
      { from: "n1", to: "m1", kind: "reference", revision: 1, outdated: true },
      { from: "n1", to: "gone", kind: "image", revision: 1, outdated: false }, // its target is not loaded
    ],
  };
  const map = graph(groupOverview(ov, projects), ov.edges);
  expect(map.points.map((p) => p.id)).toEqual(["hub:p1", "n1", "n2", "hub:p3", "m1"]);
  expect(map.links).toEqual([
    { from: "n1", to: "hub:p1", kind: "member" },
    { from: "n2", to: "hub:p1", kind: "member" },
    { from: "m1", to: "hub:p3", kind: "member" },
    { from: "n1", to: "m1", kind: "reference" },
  ]);
  expect(graph(groupOverview(ov, projects), ov.edges)).toEqual(map);
});

test("points never pile up, items stay nearest their own project, and everything fits the frame with every hub named", () => {
  for (const [count, per] of [[1, 1], [1, 60], [3, 12], [14, 9], [2, 249]]) {
    const many = Array.from({ length: count }, (_, g) => ({ id: `q${g}`, slug: `q${g}`, name: `Project ${g}` }));
    const nodes = many.flatMap((p, g) => Array.from({ length: per }, (_, i) => obj(`q${g}-${i}`, p.id, i % 50, { title: `Entry ${i} with a title` })));
    const map = graph(groupOverview({ limit: 500, truncated: false, edges_truncated: false, nodes, edges: null }, many), null, count % 2 ? 2 : 0.5);
    const pure = 0.9;
    const near = (a: { x: number; y: number }, b: { x: number; y: number }) => Math.hypot(a.x - b.x, a.y - b.y);
    const hubs = map.points.filter((p) => !p.node);
    let own = 0;
    map.points.forEach((p, i) => {
      expect(Number.isFinite(p.x + p.y)).toBe(true);
      for (const q of map.points.slice(i + 1)) expect(near(p, q), `${count}x${per} ${p.id} ${q.id}`).toBeGreaterThan(9);
      if (p.node) own += +(hubs.reduce((a, b) => (near(p, a) <= near(p, b) ? a : b)).group.id === p.group.id);
    });
    expect(own / nodes.length, `${count}x${per}`).toBeGreaterThan(pure);
    for (const [w, h] of [[343, 420], [1280, 640]]) {
      const v = fitView(map.points, w, h);
      for (const p of map.points) {
        expect(p.x * v.k + v.x).toBeGreaterThan(0);
        expect(p.x * v.k + v.x).toBeLessThan(w);
        expect(p.y * v.k + v.y).toBeGreaterThan(0);
        expect(p.y * v.k + v.y).toBeLessThan(h);
      }
      const shown = labels(map, v.k);
      for (const p of hubs) expect(shown.has(p.id)).toBe(true);
      expect(labels(map, v.k * 2.5).size).toBeGreaterThanOrEqual(shown.size); // closer in, more names fit
    }
  }
});

test("kinds are named as in the lists", () => {
  expect(kindLabel({ kind: "object", type: "note", format: "canvas" })).toBe("Private canvas");
  expect(kindLabel({ kind: "object", type: "handoff" })).toBe("Handoff");
  expect(kindLabel({ kind: "artifact" })).toBe("Artifact");
  expect(kindLabel({ kind: "global", type: "finding" })).toBe("Finding");
});
