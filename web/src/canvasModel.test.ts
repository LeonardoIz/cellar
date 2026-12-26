import { expect, test } from "vitest";
import * as M from "./canvasModel";
import type { El } from "./canvasModel";

const sticky = (id: string, x = 0, extra: Partial<El> = {}): El => ({ id, kind: "sticky", x, y: 0, width: 100, height: 80, text: id, ...extra });

test("clean drops empty fields and orders keys, so equal elements compare equal", () => {
  expect(M.clean({ text: "", id: "a", kind: "text", x: 0, revision: 0, color: undefined, width: 5, height: 5 } as El)).toEqual({ id: "a", kind: "text", width: 5, height: 5 });
  expect(JSON.stringify(M.clean({ width: 1, id: "a", kind: "shape", height: 1 } as El))).toBe('{"id":"a","kind":"shape","width":1,"height":1}');
  expect(M.same({ id: "a", kind: "text", x: 0 }, { id: "a", kind: "text" })).toBe(true);
});

test("diff sends only changed or new elements and the removed IDs", () => {
  const base = [sticky("a"), sticky("b"), sticky("c")];
  const draft = [sticky("a"), { ...sticky("b"), text: "B" }, sticky("d")];
  expect(M.diff(base, draft)).toEqual({ upsert: [M.clean(draft[1]), M.clean(draft[2])], delete: ["c"], front: [] });
  expect(M.diff(base, base)).toEqual({ upsert: [], delete: [], front: [] });
});

test("removing elements drops dangling connectors and clears orphaned parents", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 0, y: 0, width: 300, height: 300 }, sticky("a", 0, { parent: "g" }), sticky("b"), { id: "ar", kind: "arrow", from: "a", to: "b" }];
  expect(M.remove(els, ["b"]).map((e) => e.id)).toEqual(["g", "a"]);
  expect(M.remove(els, ["g"]).find((e) => e.id === "a")!.parent).toBeUndefined();
});

test("rebase applies mine on top of theirs, mine winning clashes, and keeps their other changes", () => {
  const base = [sticky("a"), sticky("b"), sticky("c")];
  const mine = [{ ...sticky("a"), text: "mine" }, sticky("b"), sticky("n")]; // edit a, delete c, add n
  const theirs = [{ ...sticky("a"), text: "theirs" }, { ...sticky("b"), text: "theirs b" }, sticky("c"), sticky("t")];
  const r = M.rebase(base, mine, theirs);
  expect(r.elements.map((e) => [e.id, e.text])).toEqual([["a", "mine"], ["b", "theirs b"], ["t", "t"], ["n", "n"]]);
  expect(r.clashes).toBe(1);
});

test("translate moves group members with their group and clamps coordinates; resize clamps sizes", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 0, y: 0, width: 300, height: 300 }, sticky("a", 10, { parent: "g" }), sticky("b", 500)];
  const moved = M.translate(els, new Set(["g"]), 5, 7);
  expect(moved.map((e) => [e.x, e.y])).toEqual([[5, 7], [15, 7], [500, 0]]);
  expect(M.translate(els, new Set(["b"]), 1e9, 0)[2].x).toBe(M.LIMITS.coord);
  const r = M.resize(els, "b", 1, 1e9)[2];
  expect([r.width, r.height]).toEqual([M.MIN_SIZE, M.LIMITS.size]);
});

test("group wraps the members' bounds and ungrouping by removal frees them; connect refuses bad ends", () => {
  const els = [sticky("a", 0), sticky("b", 200), { id: "ar", kind: "arrow", from: "a", to: "b" } as El];
  const g = M.group(els, ["a", "b", "ar"])!;
  const grp = g.elements.find((e) => e.id === g.id)!;
  expect(grp).toMatchObject({ kind: "group", x: -24, y: -40, width: 348, height: 144 });
  expect(g.elements.filter((e) => e.parent === g.id).map((e) => e.id)).toEqual(["a", "b"]);
  expect(M.group(els, ["ar"])).toBeNull();
  expect(M.connect(els, "a", "a")).toBeNull();
  expect(M.connect(els, "a", "ar")).toBeNull();
  expect(M.connect(els, "a", "b")!.elements.at(-1)).toMatchObject({ kind: "arrow", from: "a", to: "b" });
});

test("citations count distinct object revisions and sections, like the server's limit", () => {
  const card = (id: string, object_id: string, revision: number, section?: string): El => ({ id, kind: "card", object_id, revision, section });
  expect(M.citations([card("1", "o", 1), card("2", "o", 1), card("3", "o", 2), card("4", "o", 1, "S")])).toBe(3);
});

test("wrapLines breaks words, keeps paragraphs and ends a cut with an ellipsis", () => {
  expect(M.wrapLines("one two three", 10 * 0.56 * 10, 10, 5)).toEqual(["one two", "three"]);
  expect(M.wrapLines("a\nb", 100, 10, 5)).toEqual(["a", "b"]);
  expect(M.wrapLines("abcdefghij", 4 * 0.56 * 10, 10, 5)).toEqual(["abcd", "efgh", "ij"]);
  expect(M.wrapLines("aaaa bbbb cccc", 4 * 0.56 * 10, 10, 2)).toEqual(["aaaa", "bbb…"]);
  expect(M.wrapLines("text", 100, 10, 0)).toEqual([]);
});

test("arrowPoints leave and reach each box at its edge", () => {
  const pt = M.arrowPoints({ x: 0, y: 0, w: 100, h: 100 }, { x: 300, y: 0, w: 100, h: 100 });
  expect(pt).toEqual({ x1: 100, y1: 50, x2: 300, y2: 50 });
});

test("an image is placed in its own shape, inside the default space for one", () => {
  expect(M.imageSize(1000, 2000)).toEqual({ width: 120, height: 240 });
  expect(M.imageSize(2000, 1000)).toEqual({ width: 320, height: 160 });
  expect(M.imageSize(100, 50)).toEqual({ width: 100, height: 50 });
});

test("make centres a new element and gives each kind sensible defaults; slug names exports", () => {
  expect(M.make("sticky", 100, 100)).toMatchObject({ kind: "sticky", x: 0, y: 20, width: 200, height: 160, color: "yellow" });
  expect(M.make("shape", 0, 0).shape).toBe("rectangle");
  expect(M.make("text", 0, 0).id).toMatch(/^text-[0-9a-f]{8}$/);
  expect(M.slug("Pier 4: layout!")).toBe("pier-4-layout");
  expect(M.slug("¡¿")).toBe("canvas");
});

test("a copied group brings its members and inner connectors; a copied member stays in its group", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 0, y: 0, width: 300, height: 300 }, sticky("a", 10, { parent: "g" }), sticky("b", 150, { parent: "g" }), sticky("c", 500), { id: "in", kind: "arrow", from: "a", to: "b" }, { id: "out", kind: "arrow", from: "a", to: "c" }];
  const clip = M.pick(els, ["g"]);
  expect(clip.map((e) => e.id)).toEqual(["g", "a", "b", "in"]);
  const r = M.insert(els, clip, 5, 5);
  const [g, a, b, arrow] = r.elements.slice(els.length);
  expect(r.ids).toEqual([g.id]);
  expect([a.parent, b.parent, arrow.from, arrow.to]).toEqual([g.id, g.id, a.id, b.id]);
  expect([a.x, a.y]).toEqual([15, 5]);
  expect(M.insert(els, M.pick(els, ["a"]), 0, 0).elements.at(-1)!.parent).toBe("g");
  expect(M.insert([], M.pick(els, ["a"]), 0, 0).elements[0].parent).toBeUndefined();
});

test("parseElements keeps only known, well-typed fields", () => {
  const got = M.parseElements([{ id: "a", kind: "shape", x: "1", y: 2, width: 1e9, height: -5, shape: "star", color: "constructor", text: "t", onload: "x" }, { id: "a", kind: "text" }, { id: "b", kind: "toString" }, { id: "c", kind: "card" }, { id: "d", kind: "arrow", from: "a", to: "nowhere" }])!;
  expect(got).toEqual([{ id: "a", kind: "shape", x: 0, y: 2, width: M.LIMITS.size, height: M.MIN_SIZE, shape: "rectangle", text: "t" }]);
  expect(M.parseElements({})).toBeNull();
  expect(M.parseElements([])).toBeNull();
});

test("an area picks what it touches, but a group only when it is inside", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 0, y: 0, width: 300, height: 300 }, sticky("a", 10, { parent: "g" }), sticky("b", 150, { parent: "g" }), { id: "ar", kind: "arrow", from: "a", to: "b" }];
  expect(M.inArea(els, { x: 5, y: 5, w: 50, h: 5 })).toEqual(["a"]);
  expect(M.inArea(els, { x: -1, y: -1, w: 302, h: 302 })).toEqual(["g", "a", "b"]);
});

test("align and distribute move a group with its members, once", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 100, y: 50, width: 300, height: 300 }, sticky("a", 110, { parent: "g", y: 60 }), sticky("b", 0), sticky("c", 900)];
  expect(M.align(els, ["g", "a", "b"], "left").map((e) => e.x)).toEqual([0, 10, 0, 900]);
  expect(M.align(els, ["g", "b"], "bottom").map((e) => e.y)).toEqual([50, 60, 270, 0]);
  expect(M.align(els, ["g", "a"], "left")).toBe(els); // one thing has nothing to align with
  expect(M.distribute(els, ["b", "g", "c"], "x").map((e) => e.x)).toEqual([350, 360, 0, 900]);
  expect(M.distribute(els, ["b", "c"], "x")).toBe(els);
});

test("snap takes the closest line on each axis within reach", () => {
  const o = { x: 200, y: 0, w: 100, h: 100 };
  expect(M.snap({ x: 197, y: 300, w: 40, h: 40 }, [o], 5)).toEqual({ dx: 3, dy: 0, guides: [{ x1: 200, x2: 200, y1: 0, y2: 340 }] });
  expect(M.snap({ x: 20, y: 300, w: 40, h: 40 }, [o], 5)).toEqual({ dx: 0, dy: 0, guides: [] });
});

test("restack moves a group with its members; diff and rebase carry the order", () => {
  const els: El[] = [{ id: "g", kind: "group", x: 0, y: 0, width: 300, height: 300 }, sticky("a", 10, { parent: "g" }), sticky("b"), sticky("c")];
  const ids = (list: El[]) => list.map((e) => e.id).join("");
  const front = M.restack(els, ["g"], "front");
  expect(ids(front)).toBe("bcga");
  expect(M.restack(front, ["g"], "front")).toBe(front);
  const back = M.restack(els, ["c"], "back");
  expect(ids(back)).toBe("cgab");
  for (const draft of [front, back, [...back.slice(1), sticky("n"), back[0]]]) {
    const d = M.diff(els, draft);
    const kept = els.filter((e) => !d.delete.includes(e.id));
    const added = d.upsert.filter((e) => !els.some((x) => x.id === e.id));
    expect(ids(M.raise([...kept, ...added], d.front))).toBe(ids(draft)); // as the server applies it
  }
  expect(ids(M.rebase(els, front, [...els.filter((e) => e.id !== "a"), sticky("t")]).elements)).toBe("bctg");
});

test("a connector curves only once a side is fixed, and the curve counts for the extent", () => {
  const [p, q] = [{ x: 0, y: 0, w: 100, h: 100 }, { x: 300, y: 0, w: 100, h: 100 }];
  expect(M.arrowShape(p, q)).toMatchObject({ d: "M100 50L300 50", mid: { x: 200, y: 50 } });
  const top = M.arrowShape(p, q, "top", "top");
  expect(top.d).toBe("M50 0C50 -150 350 -150 350 0");
  expect(top.mid).toEqual({ x: 200, y: -112.5 });
  expect(M.arrowShape(p, q, undefined, "bottom").d).toMatch(/^M100 50C/); // the free end leaves towards the other
  const els: El[] = [{ id: "a", kind: "text", width: 100, height: 100 }, { id: "b", kind: "text", x: 300, width: 100, height: 100 }, { id: "c", kind: "arrow", from: "a", to: "b", from_side: "top", to_side: "top" }];
  expect(M.extent(els)).toEqual({ x: 0, y: -112.5, w: 400, h: 212.5 });
  expect(M.extent(els.slice(0, 2))).toEqual(M.bounds(els));
});
