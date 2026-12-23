import { afterEach, expect, test, vi } from "vitest";
import { fromFragment, parsePath, toPath } from "./routes";
import { animate } from "./ui";

const view = { page: "project" as const, projectId: "p1", section: "memory" as const, selection: null, artifact: "", tab: "account" as const, entry: "", entryRev: 0 };

test("addresses round-trip and anything malformed reads as no route or a safe default", () => {
  const sel = { objectId: "id with/slash", revision: 3 };
  for (const v of [view, { ...view, selection: sel }, { ...view, artifact: "a 1" }]) {
    const r = parsePath(toPath(v, "harbor-survey"))!;
    expect(r.page).toBe("project");
    if (r.page !== "project") continue;
    expect([r.slug, r.section, r.selection?.objectId, r.selection?.revision, r.artifact ?? ""]).toEqual(["harbor-survey", "memory", v.selection?.objectId, v.selection?.revision, v.artifact]);
  }
  expect(toPath(view, "harbor-survey")).toBe("/p/harbor-survey/memory");
  expect(toPath(view)).toBe(""); // no project known yet
  expect(parsePath("/")).toEqual({ page: "home" });
  expect(parsePath("/%E0%A4%A")).toBeNull(); // malformed escape
  expect(parsePath("/nowhere")).toBeNull();
  expect(parsePath("/settings/nope")).toEqual({ page: "settings", tab: "account" });
  expect(parsePath("/settings/projects")).toEqual({ page: "settings", tab: "data" }); // its name before rc.14
  expect(parsePath("/p/harbor-survey/elsewhere")).toEqual({ page: "project", slug: "harbor-survey", section: "documents" });
  expect(parsePath("/p/harbor-survey/documents/report/r0")).toEqual({ page: "project", slug: "harbor-survey", section: "documents" });
  for (const slug of ["settings", "new-project", "global", "map", "p"]) {
    expect(parsePath(toPath(view, slug))).toEqual({ page: "project", slug, section: "memory" });
  }
});

test("every page outside a project has its own address", () => {
  for (const [page, path] of [["home", "/"], ["artifacts", "/artifacts"], ["new", "/new-project"]] as const) {
    expect(toPath({ ...view, page })).toBe(path);
    expect(parsePath(path)).toEqual({ page });
  }
  expect(parsePath("/map")).toEqual({ page: "home" }); // a page until the map moved to Home
  expect(toPath({ ...view, page: "settings", tab: "account" })).toBe("/settings/account");
  expect(toPath({ ...view, page: "global" })).toBe("/global");
  const id = "0190b2a0-0000-7000-8000-000000000001";
  expect(toPath({ ...view, page: "global", entry: id, entryRev: 2 })).toBe(`/global/${id}/r2`);
  expect(parsePath(`/global/${id}/r2`)).toEqual({ page: "global", entry: id, entryRev: 2 });
  expect(parsePath(`/global/${id}/r0`)).toEqual({ page: "global", entry: id, entryRev: 0 });
  expect(parsePath("/global")).toEqual({ page: "global", entry: "", entryRev: 0 });
});

test("addresses saved while they were fragments still lead to their place", () => {
  for (const [old, now] of [
    ["#/", "/"],
    ["#/map", "/map"],
    ["#/global", "/global"],
    ["#/global/id-1/r2", "/global/id-1/r2"],
    ["#/global/memory", "/p/global/memory"], // a project named global
    ["#/settings/account", "/settings/account"],
    ["#/new-project", "/new-project"],
    ["#/map/documents", "/p/map/documents"],
    ["#/harbor-survey/documents/id-1/r3", "/p/harbor-survey/documents/id-1/r3"],
    ["#section", ""],
    ["", ""],
  ]) expect(fromFragment(old)).toBe(now);
});

afterEach(() => {
  vi.unstubAllGlobals();
  delete (document as { startViewTransition?: unknown }).startViewTransition;
});

test("navigations use a View Transition when available and motion is welcome, and apply at once otherwise", () => {
  const update = vi.fn();
  animate(update); // jsdom has no View Transitions
  expect(update).toHaveBeenCalledTimes(1);

  const start = vi.fn((cb: () => void) => cb());
  Object.assign(document, { startViewTransition: start });
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  animate(update);
  expect(start).toHaveBeenCalledTimes(1);
  expect(update).toHaveBeenCalledTimes(2);

  vi.stubGlobal("matchMedia", (q: string) => ({ matches: q.includes("reduce") }));
  animate(update);
  expect(start).toHaveBeenCalledTimes(1); // reduced motion skips the transition
  expect(update).toHaveBeenCalledTimes(3);
});

test("a skipped View Transition still applies its update and leaves no unhandled rejection", async () => {
  const update = vi.fn();
  // What a browser returns when a newer navigation skips this one's animation.
  const start = vi.fn((cb: () => void) => (cb(), { ready: Promise.reject(new DOMException("Transition was skipped", "AbortError")) }));
  Object.assign(document, { startViewTransition: start });
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  animate(update);
  await new Promise((r) => setTimeout(r)); // an unhandled rejection would surface here and fail the run
  expect(update).toHaveBeenCalledTimes(1);
});

test("the interface uses no middle dots or em dashes", () => {
  const sources = import.meta.glob<string>("./*.{ts,tsx,css}", { query: "?raw", import: "default", eager: true });
  expect(Object.keys(sources).length).toBeGreaterThan(20);
  expect(Object.entries(sources).filter(([, text]) => /[\u00b7\u2014]/.test(text)).map(([file]) => file)).toEqual([]);
});
