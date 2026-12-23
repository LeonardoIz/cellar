import { expect, test } from "vitest";
import { diff, MAX_CELLS, referenceDiff } from "./Compare";

const marked = (s: { text: string; changed: boolean }[]) => s.map((x) => (x.changed ? `[${x.text}]` : x.text)).join("");

test("marks changed words on each side and keeps the shared text", () => {
  const [a, b] = diff("record every 15 minutes, keep a copy", "record every 10 minutes and keep a copy");
  expect(marked(a)).toBe("record every [15] [minutes,] keep a copy");
  expect(marked(b)).toBe("record every [10] [minutes and] keep a copy");
  expect(diff("same", "same")).toEqual([[{ text: "same", changed: false }], [{ text: "same", changed: false }]]);
  expect(diff("", "new")).toEqual([[], [{ text: "new", changed: true }]]);
});

test("line mode compares whole lines", () => {
  const [a, b] = diff("A r1\nB r1\n", "A r1\nB r2\nC r1\n", true);
  expect(marked(a)).toBe("A r1\n[B r1\n]");
  expect(marked(b)).toBe("A r1\n[B r2\nC r1\n]");
});

test("large inputs fall back to lines, then to the whole changed middle, in bounded time", () => {
  const words = (n: number, w: string) => Array.from({ length: n }, (_, i) => `${w}${i}`).join(" ");
  // Too many words to align, few lines: lines are aligned instead.
  const a = `${words(600, "a")}\nshared line\n${words(600, "b")}`;
  const b = `${words(600, "c")}\nshared line\n${words(600, "d")}`;
  expect(marked(diff(a, b)[0])).toBe(`[${words(600, "a")}\n]shared line\n[${words(600, "b")}]`);
  // Too many lines too: one changed block between the shared ends.
  const n = Math.ceil(Math.sqrt(MAX_CELLS)) + 10;
  const lines = (w: string) => Array.from({ length: n }, (_, i) => `${w}${i}`).join("\n");
  const start = performance.now();
  const [x, y] = diff(`head\n${lines("x")}\ntail`, `head\n${lines("y")}\ntail`);
  expect(performance.now() - start).toBeLessThan(500);
  expect(x.map((s) => s.changed)).toEqual([false, true, false]);
  expect(y[1].text.startsWith("y0\n")).toBe(true);
});

test("replacing a citation with another source of the same title and revision is visible", () => {
  const ref = { object_id: "first", title: "Survey", type: "document", cited_revision: 1, current_revision: 1, outdated: false, removed: false };
  const [a, b] = referenceDiff([ref], [{ ...ref, object_id: "second" }]);
  expect(marked(a)).toBe("[Survey (first) r1\n]");
  expect(marked(b)).toBe("[Survey (second) r1\n]");
});
