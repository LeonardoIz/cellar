import { act, cleanup, createEvent, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ApiError, type Api, type CanvasObject } from "./api";
import { CanvasEditor, CanvasView } from "./Canvas";
import { clean, raise, type El } from "./canvasModel";

const owner = { id: "u-owner", kind: "owner", name: "Owner" };
const a: El = { id: "a", kind: "sticky", x: 0, y: 0, width: 200, height: 160, text: "Alpha", color: "yellow" };
const b: El = { id: "b", kind: "shape", shape: "ellipse", x: 400, y: 0, width: 180, height: 120, text: "Beta" };

let canvas: CanvasObject;
let posts: { path: string; body: { expected_revision: number; upsert?: El[]; delete?: string[]; front?: string[]; title?: string }; key: string }[];
let fail: ApiError[];
let uploads: string[];

function obj(elements: El[], extra: Partial<CanvasObject> = {}): CanvasObject {
  return { id: "board", type: "document", revision: 1, current_revision: 1, removed: false, format: "canvas", title: "Board", body: "", fields: {}, references: [], author: owner, created_at: "2026-12-18T09:00:00Z", canvas: { version: 1, elements }, ...extra };
}

const api = vi.fn(async (path: string, init?: { method?: string; body?: unknown; headers?: Record<string, string> }) => {
  if (path.endsWith("/canvas") && init?.method === "POST") {
    const body = init.body as (typeof posts)[number]["body"];
    posts.push({ path, body, key: init.headers!["Idempotency-Key"] });
    const err = fail.shift();
    if (err) throw err;
    const els = canvas.canvas.elements.filter((e) => !body.delete?.includes(e.id));
    for (const e of body.upsert ?? []) {
      const i = els.findIndex((x) => x.id === e.id);
      if (i >= 0) els[i] = e;
      else els.push(e);
    }
    canvas = obj(raise(els, body.front ?? []), { revision: canvas.revision + 1, current_revision: canvas.revision + 1, title: body.title ?? canvas.title });
    return canvas;
  }
  if (path.startsWith("/projects/p1/objects/board/canvas")) return canvas;
  if (path.startsWith("/projects/p1/artifacts?filename=")) return uploads.push(path), { id: `up${uploads.length}`, revision: 1, current_revision: 1, filename: decodeURIComponent(path.split("=")[1]) };
  if (path === "/projects/p1/artifacts")
    return {
      artifacts: [
        { id: "png", revision: 2, current_revision: 2, filename: "gauge.png", declared_media_type: "image/png", digest: "", size: 10, author: owner, created_at: "" },
        { id: "svg", revision: 1, current_revision: 1, filename: "diagram.svg", declared_media_type: "image/svg+xml", digest: "", size: 10, author: owner, created_at: "" },
      ],
    };
  if (path === "/projects/p1/artifacts/png/content?revision=2") return { kind: "image", media_type: "image/png", data: "iVBORw0KGgo=" };
  if (path === "/projects/p1/artifacts/svg/content?revision=1") return { kind: "text", media_type: "text/plain; charset=utf-8", data: "PHN2Zz4=" };
  if (path === "/projects") return { projects: [{ id: "p1", slug: "harbor", name: "Harbor" }, { id: "p2", slug: "pier", name: "Pier repairs" }] };
  if (path === "/projects/p2/objects") return { objects: [{ object_id: "scour", type: "finding", revision: 2, title: "Pier scour", removed: false }] };
  if (path === "/projects/p1/objects")
    return {
      objects: [
        { object_id: "report", type: "document", revision: 3, title: "Tide gauge review", removed: false },
        { object_id: "secret", type: "note", revision: 1, title: "Budget worries", removed: false },
        { object_id: "old", type: "finding", revision: 2, title: "Withdrawn finding", removed: true },
        { object_id: "board", type: "document", revision: 1, title: "Board", removed: false },
      ],
    };
  throw new ApiError(404, "not_found", `not found: ${path}`);
}) as unknown as Api & ReturnType<typeof vi.fn>;

beforeEach(() => {
  canvas = obj([a, b]);
  posts = [];
  fail = [];
  uploads = [];
  api.mockClear();
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

async function open(onSaved = vi.fn()) {
  const user = userEvent.setup();
  const onDirty = vi.fn();
  render(<CanvasEditor api={api} projectId="p1" projectName="Harbor" base={canvas} onDirty={onDirty} onSaved={onSaved} onClose={() => {}} />);
  const editor = await screen.findByRole("region", { name: "Canvas editor" });
  return { user, editor, onDirty, onSaved };
}
const el = (id: string) => document.querySelector<SVGGElement>(`[data-id="${id}"]`)!;
const save = (user: ReturnType<typeof userEvent.setup>) => user.click(screen.getByRole("button", { name: "Save" }));

test("keyboard moves and resizes the selection, consecutive steps undo as one, and redo restores them", async () => {
  const { user, onDirty } = await open();
  act(() => el("a").focus());
  expect(el("a").getAttribute("aria-pressed")).toBe("true");
  await user.keyboard("{ArrowRight}{ArrowRight}{Shift>}{ArrowDown}{/Shift}");
  await user.keyboard("{Alt>}{ArrowRight}{/Alt}");
  expect(onDirty).toHaveBeenLastCalledWith(true);
  await user.keyboard("{Control>}z{/Control}"); // the resize
  await user.keyboard("{Control>}z{/Control}"); // all three moves
  expect(onDirty).toHaveBeenLastCalledWith(false);
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  await user.keyboard("{Control>}{Shift>}z{/Shift}{/Control}");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body).toEqual({ expected_revision: 1, upsert: [{ ...a, x: 20, y: 1 }] });
});

test("a keyboard multi-selection groups, connects and deletes; a deleted end takes its connector with it", async () => {
  const { user } = await open();
  act(() => el("a").focus());
  await user.keyboard("{Shift>} {/Shift}");
  act(() => el("b").focus());
  await user.keyboard("{Shift>} {/Shift}");
  expect(el("b").getAttribute("aria-pressed")).toBe("true");
  expect(el("a").getAttribute("aria-pressed")).toBe("true");
  await user.click(screen.getByRole("button", { name: "Connect" }));
  const arrow = canvasEls().find((e) => e.getAttribute("aria-label")?.startsWith("Connector"))!;
  expect(arrow.getAttribute("aria-label")).toBe("Connector from sticky note “Alpha” to shape “Beta”");

  act(() => el("a").focus());
  await user.keyboard(" ");
  await user.click(screen.getByRole("button", { name: "Group" }));
  expect(screen.getByRole("complementary", { name: "Selected element" }).textContent).toContain("Group");
  await save(user);
  await screen.findByText("Saved as r2.");
  const sent = posts[0].body.upsert!;
  const group = sent.find((e) => e.kind === "group")!;
  expect(sent.find((e) => e.id === "a")!.parent).toBe(group.id);
  expect(sent.find((e) => e.kind === "arrow")).toMatchObject({ from: "a", to: "b" });

  act(() => el("b").focus());
  await user.keyboard("{Delete}");
  await save(user);
  await screen.findByText("Saved as r3.");
  expect(posts[1].body).toEqual({ expected_revision: 2, delete: ["b", sent.find((e) => e.kind === "arrow")!.id] });
});
const canvasEls = () => [...document.querySelectorAll<SVGGElement>(".cv-el")];

function panBackground(svg: HTMLElement) {
  const scene = svg.querySelector(".cv-scene")!;
  const before = scene.getAttribute("transform");
  fireEvent.pointerDown(svg, { pointerId: 2, pointerType: "mouse", button: 0, clientX: 0, clientY: 0 });
  fireEvent.pointerMove(svg, { pointerId: 2, clientX: 100, clientY: 0 });
  fireEvent.pointerUp(svg, { pointerId: 2 });
  expect(scene.getAttribute("transform")).not.toBe(before);
}

test("pointer drags move the selection as one undo step and pan the background", async () => {
  const { user } = await open();
  const svg = screen.getByRole("group", { name: "Board, 2 elements" });
  const target = el("a").querySelector("rect")!;
  fireEvent.pointerDown(target, { pointerId: 1, pointerType: "mouse", button: 0, clientX: 10, clientY: 10 });
  fireEvent.pointerMove(svg, { pointerId: 1, clientX: 30, clientY: 50 });
  fireEvent.pointerMove(svg, { pointerId: 1, clientX: 60, clientY: 90 });
  fireEvent.pointerUp(svg, { pointerId: 1 });
  panBackground(svg);
  await save(user);
  await screen.findByText("Saved as r2.");
  const moved = posts[0].body.upsert![0];
  expect(moved.id).toBe("a");
  expect(moved.x! - a.x!).toBeGreaterThan(0);
  expect(moved.y! - a.y!).toBeGreaterThan(moved.x! - a.x!);
  expect(el("a").getAttribute("aria-pressed")).toBe("false"); // a background press clears the selection
  await user.click(screen.getByRole("button", { name: "Undo" }));
  expect((screen.getByRole("button", { name: "Undo" }) as HTMLButtonElement).disabled).toBe(true);
});

test("text, color and shape are edited in the inspector, and Escape returns to the element", async () => {
  const { user } = await open();
  act(() => el("b").focus());
  const text = screen.getByRole("textbox", { name: "Text" });
  await user.clear(text);
  await user.type(text, "Pier <b>4</b>");
  await user.click(screen.getByRole("button", { name: "Green" }));
  await user.selectOptions(screen.getByRole("combobox", { name: "Shape" }), "diamond");
  await user.keyboard("{Escape}");
  await user.click(text);
  await user.keyboard("{Escape}");
  expect(document.activeElement).toBe(el("b"));
  expect(el("b").innerHTML).not.toContain("<b>"); // untrusted text stays text
  expect(el("b").textContent).toMatch(/Pier\s*<b>4<\/b>/);
  await user.click(screen.getByRole("button", { name: "Undo" })); // the shape
  await user.click(screen.getByRole("button", { name: "Undo" })); // the color
  await user.click(screen.getByRole("button", { name: "Redo" }));
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert).toEqual([{ ...b, y: undefined, text: "Pier <b>4</b>", color: "green" }]);
});

test("only raster images verified through /content are placed", async () => {
  const { user, editor } = await open();
  await user.click(within(editor).getByRole("button", { name: "Add image" }));
  const picker = await screen.findByRole("dialog", { name: "Place an image" });
  await user.click(await within(picker).findByRole("button", { name: /diagram\.svg/ }));
  expect((await within(picker).findByRole("alert")).textContent).toBe("diagram.svg: Only PNG, JPEG, GIF and WebP images can be placed on a canvas.");
  await user.click(within(picker).getByRole("button", { name: /gauge\.png/ }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  const img = await waitFor(() => document.querySelector("image")!);
  expect(img.getAttribute("href")).toBe("data:image/png;base64,iVBORw0KGgo=");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert![0]).toMatchObject({ kind: "image", artifact_id: "png", revision: 2, text: "gauge.png" });
});

test("cards cite another entry at its current revision; a shared canvas never offers private notes or itself", async () => {
  const { user, editor } = await open();
  await user.click(within(editor).getByRole("button", { name: "Add card" }));
  const picker = await screen.findByRole("dialog", { name: "Cite an entry" });
  await within(picker).findByRole("button", { name: /Tide gauge review/ });
  expect(within(picker).queryByRole("button", { name: /Budget worries/ })).toBeNull();
  expect(within(picker).queryByRole("button", { name: /Withdrawn/ })).toBeNull();
  expect(within(picker).queryByRole("button", { name: /^Board/ })).toBeNull();
  await user.type(within(picker).getByRole("textbox", { name: "Filter entries" }), "nothing");
  expect(within(picker).getByText(/Private notes can only be cited from a private canvas/)).toBeTruthy();
  await user.clear(within(picker).getByRole("textbox", { name: "Filter entries" }));
  await user.click(within(picker).getByRole("button", { name: /Tide gauge review/ }));
  const card = canvasEls().at(-1)!;
  expect(card.getAttribute("aria-label")).toBe("Card: Tide gauge review");
  expect(card.textContent).toContain("Note r3");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert![0]).toMatchObject({ kind: "card", object_id: "report", revision: 3 });
});

test("an unconfirmed save is retried with the same key; other errors keep the draft", async () => {
  const { user } = await open();
  await user.click(screen.getByRole("button", { name: "Add sticky note" }));
  fail = [new ApiError(0, "network", "Cellar is unreachable."), new ApiError(400, "invalid", "invalid: canvas: something")];
  await save(user);
  expect((await screen.findByRole("alert")).textContent).toContain("Cellar did not confirm the save");
  await user.click(screen.getByRole("button", { name: "Retry save" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Not saved: invalid: canvas: something");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts).toHaveLength(3);
  expect(posts[1].key).toBe(posts[0].key);
  expect(posts[2].key).toBe(posts[0].key); // still the identical request
  await user.click(screen.getByRole("button", { name: "Add text" }));
  await save(user);
  await screen.findByText("Saved as r3.");
  expect(posts[3].key).not.toBe(posts[0].key);
});

test("a renamed canvas saves its title in the same batch, and an empty title is refused", async () => {
  const { user, onSaved } = await open();
  const title = screen.getByRole("textbox", { name: "Canvas title" });
  await user.clear(title);
  await save(user);
  expect(screen.getByRole("alert").textContent).toBe("Not saved: Enter a title.");
  await user.type(title, "Pier board");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body).toEqual({ expected_revision: 1, title: "Pier board" });
  expect(onSaved).toHaveBeenCalledWith(expect.objectContaining({ revision: 2, title: "Pier board" }));
});

test("exports JSON and a standalone SVG without selection marks; full screen toggles and Escape leaves it", async () => {
  const blobs: Blob[] = [];
  Object.assign(URL, { createObjectURL: (x: Blob) => (blobs.push(x), "blob:x"), revokeObjectURL: () => {} });
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  const { user } = await open();
  act(() => el("a").focus());
  await user.click(screen.getByRole("button", { name: "Export" }));
  await user.click(screen.getByRole("menuitem", { name: "JSON data" }));
  expect(JSON.parse(await blobs[0].text())).toEqual({ version: 1, elements: [clean(a), clean(b)] });
  await user.click(screen.getByRole("button", { name: "Export" }));
  await user.click(screen.getByRole("menuitem", { name: "SVG image" }));
  const svg = await blobs[1].text();
  expect(svg).toMatch(/^<svg[^>]+xmlns="http:\/\/www.w3.org\/2000\/svg"[^>]+viewBox="-40 -40 660 240"/);
  expect(svg).toContain("<style>.cv-ink{fill:#1c1917}");
  expect(svg).toContain("Alpha");
  expect(svg).not.toMatch(/cv-sel|cv-handle|tabindex|data-id/);
  expect(click.mock.contexts.map((x) => (x as HTMLAnchorElement).download)).toEqual(["board.json", "board.svg"]);

  const full = screen.getByRole("button", { name: "Full screen" });
  await user.click(full);
  expect(document.querySelector(".board")!.classList.contains("full")).toBe(true);
  await user.keyboard("{Escape}"); // first the selection
  expect(document.querySelector(".board")!.classList.contains("full")).toBe(true);
  await user.keyboard("{Escape}");
  expect(document.querySelector(".board")!.classList.contains("full")).toBe(false);
});

test("the read-only view pans, zooms and exports, but offers no editing", async () => {
  const user = userEvent.setup();
  render(<CanvasView api={api} projectId="p1" obj={{ ...canvas, revision: 1, current_revision: 3 }} />);
  const svg = await screen.findByRole("group", { name: "Board, 2 elements" });
  expect(api).toHaveBeenCalledWith("/projects/p1/objects/board/canvas?revision=1");
  expect(screen.queryByRole("button", { name: "Add text" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Undo" })).toBeNull();
  expect(el("a").getAttribute("tabindex")).toBeNull();
  panBackground(svg);
  const zoom = document.querySelector(".zoom-level")!;
  const fitted = zoom.textContent;
  await user.click(screen.getByRole("button", { name: "Zoom in" }));
  expect(zoom.textContent).not.toBe(fitted);
  act(() => svg.focus());
  await user.keyboard("0{Delete}");
  expect(zoom.textContent).toBe(fitted);
  expect(document.querySelectorAll(".cv-el")).toHaveLength(2);
  expect(screen.getByRole("button", { name: "Export" })).toBeTruthy();
});

test("an empty read-only canvas renders nothing; a failed load says so and retries", async () => {
  canvas = obj([]);
  const { container } = render(<CanvasView api={api} projectId="p1" obj={canvas} />);
  await waitFor(() => expect(api).toHaveBeenCalled());
  expect(container.textContent).toBe("");
  cleanup();
  render(<CanvasView api={api} projectId="p1" obj={{ ...canvas, id: "gone" }} />);
  expect((await screen.findByText(/The visual canvas could not be loaded/)).textContent).toContain("not found");
});

test("Enter or a double click writes on the element itself; one session is one undo step and Escape returns to it", async () => {
  const { user, onDirty } = await open();
  act(() => el("a").focus());
  await user.keyboard("{Enter}");
  const text = screen.getByRole("textbox", { name: "Edit text" }) as HTMLTextAreaElement;
  expect(document.activeElement).toBe(text);
  await user.keyboard(" one{Enter}two{Delete}");
  expect(text.value).toBe("Alpha one\ntwo");
  expect(el("a").textContent).toBe(""); // not drawn twice
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("textbox", { name: "Edit text" })).toBeNull();
  expect(document.activeElement).toBe(el("a"));
  expect(el("a").textContent).toContain("Alpha one");
  await user.keyboard("{Control>}z{/Control}");
  expect(onDirty).toHaveBeenLastCalledWith(false);

  fireEvent.doubleClick(el("b").querySelector("ellipse")!);
  expect((screen.getByRole("textbox", { name: "Edit text" }) as HTMLTextAreaElement).value).toBe("Beta");
  await user.click(screen.getByRole("button", { name: "Zoom in" })); // leaving it closes it
  expect(screen.queryByRole("textbox", { name: "Edit text" })).toBeNull();
});

const clipboard = () => {
  const data: Record<string, string> = {};
  return { data, setData: (t: string, v: string) => void (data[t] = v), getData: (t: string) => data[t] ?? "" };
};
const CLIP = "application/x-cellar-canvas+json";

test("copy, cut, paste and duplicate make new elements, with the connectors between them", async () => {
  canvas = obj([a, b, { id: "ar", kind: "arrow", from: "a", to: "b" }]);
  const { user } = await open();
  act(() => el("a").focus());
  await user.keyboard("{Control>}a{/Control}");
  const clip = clipboard();
  expect(fireEvent.copy(el("a"), { clipboardData: clip })).toBe(false); // handled
  expect(clip.data["text/plain"]).toBe("Alpha\n\nBeta");
  fireEvent.paste(el("a"), { clipboardData: clip });
  expect(canvasEls()).toHaveLength(6);
  expect(canvasEls().filter((e) => e.getAttribute("aria-pressed") === "true")).toHaveLength(2);
  await save(user);
  await screen.findByText("Saved as r2.");
  const sent = posts[0].body.upsert!;
  expect(sent.map((e) => [e.kind, e.x, e.y])).toEqual([["sticky", 24, 24], ["shape", 424, 24], ["arrow", undefined, undefined]]);
  expect([sent[2].from, sent[2].to]).toEqual([sent[0].id, sent[1].id]);
  expect(new Set([...sent.map((e) => e.id), "a", "b", "ar"]).size).toBe(6);

  act(() => el("b").focus());
  await user.keyboard(" {Control>}d{/Control}");
  expect(canvasEls()).toHaveLength(7);
  const copy = canvasEls().find((e) => e.getAttribute("aria-pressed") === "true")!;
  expect(document.activeElement).toBe(copy);
  fireEvent.cut(copy, { clipboardData: clip });
  expect(canvasEls()).toHaveLength(6);
  expect(JSON.parse(clip.data[CLIP]).elements).toMatchObject([{ kind: "shape", text: "Beta", x: 424, y: 24 }]);

  // A text field keeps the browser's own clipboard.
  act(() => screen.getByRole("textbox", { name: "Canvas title" }).focus());
  expect(fireEvent.paste(document.activeElement!, { clipboardData: clip })).toBe(true);
  expect(canvasEls()).toHaveLength(6);
});

test("a card may cite an entry of another project and names it", async () => {
  const { user, editor } = await open();
  await user.click(within(editor).getByRole("button", { name: "Add card" }));
  const picker = await screen.findByRole("dialog", { name: "Cite an entry" });
  await user.selectOptions(await within(picker).findByLabelText("Project"), "Pier repairs");
  await user.click(await within(picker).findByRole("button", { name: /Pier scour/ }));
  expect(canvasEls().at(-1)!.textContent).toContain("in Pier repairs");
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert![0]).toMatchObject({ kind: "card", object_id: "scour", revision: 2 });
});

test("an export is named after the title, without accents, or canvas when nothing of it can be kept", async () => {
  Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => {} });
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  for (const title of ["Revisión del muelle", "¡¿"]) {
    canvas = obj([a], { title });
    const { user } = await open();
    await user.click(screen.getByRole("button", { name: "Export" }));
    await user.click(screen.getByRole("menuitem", { name: "JSON data" }));
    cleanup();
  }
  expect(click.mock.contexts.map((x) => (x as HTMLAnchorElement).download)).toEqual(["revision-del-muelle.json", "canvas.json"]);
});

test("a card that cites a handoff calls it a handoff", async () => {
  await open();
  const clip = clipboard();
  const card = { id: "c", kind: "card", object_id: "h", revision: 1, x: 0, y: 0, width: 260, height: 110 };
  clip.setData(CLIP, JSON.stringify({ project: "p1", cards: { h: { title: "Order the gauge", type: "handoff", current_revision: 1 } }, elements: [card] }));
  act(() => el("a").focus());
  fireEvent.paste(document.activeElement!, { clipboardData: clip });
  expect(canvasEls().at(-1)!.textContent).toContain("Handoff r1");
});

test("a paste leaves out what this canvas cannot cite, and refuses a malformed clipboard", async () => {
  await open();
  act(() => el("a").focus());
  const card = (id: string, object_id: string): El => ({ id, kind: "card", object_id, revision: 1, x: 0, y: 0, width: 260, height: 110 });
  const info = (title: string, type: string) => ({ title, type, current_revision: 1 });
  const paste = (value: unknown) => {
    const clip = clipboard();
    clip.setData(CLIP, typeof value === "string" ? value : JSON.stringify(value));
    fireEvent.paste(document.activeElement!, { clipboardData: clip });
  };
  const elements = [card("c1", "report"), card("c2", "secret"), card("c3", "board"), { ...a, id: "s" }, { id: "x", kind: "arrow", from: "c2", to: "s" }];
  const cards = { report: info("Tide gauge review", "document"), secret: info("Budget worries", "note") };
  paste({ project: "p1", cards, elements });
  expect(canvasEls().map((e) => e.getAttribute("aria-label"))).toEqual(["Sticky note: Alpha", "Shape: Beta", "Card: Tide gauge review", "Sticky note: Alpha"]);
  paste({ project: "elsewhere", cards, elements: [card("c1", "report"), { id: "i", kind: "image", artifact_id: "png", revision: 2 }] });
  // From another project of the same Cellar the card stays, but its image does not.
  paste({ site: location.origin, project: "elsewhere", cards, elements: [card("c1", "report"), card("c2", "secret"), { id: "i", kind: "image", artifact_id: "png", revision: 2 }] });
  expect(canvasEls()).toHaveLength(5);
  paste("{");
  paste({ elements: [{ id: "e", kind: "script" }, null, 3] });
  expect(canvasEls()).toHaveLength(5);
  expect(screen.getByText("The clipboard has no canvas elements that can be pasted.")).toBeTruthy();
});

test("Shift or the area tool selects by dragging the background, and the selection aligns and spreads out", async () => {
  canvas = obj([a, { ...b, y: 50 }, { ...a, id: "c", x: 700, y: 20, text: "Gamma" }]);
  const { user } = await open();
  const svg = screen.getByRole("group", { name: "Board, 3 elements" });
  const pressed = () => canvasEls().filter((e) => e.getAttribute("aria-pressed") === "true").map((e) => e.dataset.id);
  const drag = (x: number, extra = {}) => {
    fireEvent.pointerDown(svg, { pointerId: 1, pointerType: "mouse", button: 0, clientX: 0, clientY: 0, ...extra });
    fireEvent.pointerMove(svg, { pointerId: 1, clientX: x, clientY: 500 });
    expect(document.querySelector(".cv-area")).toBeTruthy();
    fireEvent.pointerUp(svg, { pointerId: 1 });
    expect(document.querySelector(".cv-area")).toBeNull();
  };
  drag(200, { shiftKey: true });
  expect(pressed()).toEqual(["a"]);
  await user.click(screen.getByRole("button", { name: "Select an area" }));
  drag(800);
  expect(pressed()).toEqual(["a", "b", "c"]);
  await user.click(screen.getByRole("button", { name: "Align top" }));
  await user.click(screen.getByRole("button", { name: "Distribute horizontally" }));
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert!.map((e) => [e.id, e.x, e.y])).toEqual([["b", 360, undefined], ["c", 700, undefined]]);
});

test("a dragged element snaps to its neighbours and shows the guide, except with Alt", async () => {
  const { user } = await open();
  const svg = screen.getByRole("group", { name: "Board, 2 elements" });
  const zoom = 720 / 580; // the board fits its content in 800 by 500 here
  const drag = (altKey: boolean) => {
    fireEvent.pointerDown(el("b").querySelector("ellipse")!, { pointerId: 1, pointerType: "mouse", button: 0, clientX: 0, clientY: 0 });
    fireEvent.pointerMove(svg, { pointerId: 1, clientX: 50 * zoom, clientY: 37 * zoom, altKey }); // the bottom edges are 3 apart
    const n = document.querySelectorAll(".cv-guide").length;
    fireEvent.pointerUp(svg, { pointerId: 1 });
    return n;
  };
  expect(drag(false)).toBe(1);
  expect(document.querySelector(".cv-guide")).toBeNull();
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert![0]).toMatchObject({ x: 450, y: 40 });
  await user.click(screen.getByRole("button", { name: "Undo" }));
  expect(drag(true)).toBe(0);
  await save(user);
  await screen.findByText("Saved as r3.");
  expect(posts[1].body.upsert![0]).toMatchObject({ x: 450, y: 37 });
});

const png = (name: string, extra = 0) => new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, ...new Uint8Array(extra)])], name, { type: "image/png" });

test("dropped images wait for consent, then land where they were dropped at their own shape", async () => {
  vi.stubGlobal("createImageBitmap", async () => ({ width: 1600, height: 800, close: () => {} }));
  const { user } = await open();
  const stage = document.querySelector(".board-stage")!;
  const doc = new File(["%PDF-1.7"], "doc.png", { type: "image/png" });
  const drop = createEvent.drop(stage, { dataTransfer: { types: ["Files"], files: [png("one.png"), png("two.png"), png("big.png", 4 * 1024 * 1024), doc] } });
  Object.assign(drop, { clientX: 40, clientY: 90 }); // jsdom gives drag events no position
  fireEvent(stage, drop);
  const consent = await screen.findByRole("region", { name: "Upload to Harbor?" });
  expect(consent.textContent).toMatch(/big\.png.*Over 4\.0 MB, too large for a canvas.*doc\.png.*Not a PNG, JPEG, GIF or WebP image/s);
  expect(uploads).toEqual([]);
  await user.click(within(consent).getByRole("button", { name: "Upload 2 and place" }));
  await waitFor(() => expect(canvasEls()).toHaveLength(4));
  expect(screen.getByText(/Uploaded 2 files to the artifacts of Harbor and placed them here/)).toBeTruthy();
  await save(user);
  await screen.findByText("Saved as r2.");
  const [one, two] = posts[0].body.upsert!;
  expect(one).toMatchObject({ kind: "image", artifact_id: "up1", revision: 1, text: "one.png", width: 320, height: 160 });
  expect([two.x! - one.x!, two.y! - one.y!]).toEqual([24, 24]);
  vi.unstubAllGlobals();
});

test("an image pasted on a private canvas needs the acknowledgement; Cancel uploads nothing", async () => {
  canvas = obj([a, b], { type: "note" });
  const { user } = await open();
  act(() => el("a").focus());
  const paste = () => fireEvent.paste(el("a"), { clipboardData: { getData: () => "", files: [png("image.png")] } });
  expect(paste()).toBe(false);
  let consent = await screen.findByRole("region", { name: "Upload to Harbor?" });
  expect(consent.textContent).toContain("This canvas is private, but the images placed on it will not be.");
  expect((within(consent).getByRole("button", { name: "Upload and place" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(within(consent).getByRole("button", { name: "Cancel" }));
  expect(uploads).toEqual([]);
  paste();
  consent = await screen.findByRole("region", { name: "Upload to Harbor?" });
  await user.click(within(consent).getByRole("checkbox"));
  await user.click(within(consent).getByRole("button", { name: "Upload and place" }));
  await waitFor(() => expect(canvasEls()).toHaveLength(3));
  expect(uploads).toEqual(["/projects/p1/artifacts?filename=image.png"]);
});

test("elements go to the front or the back, also from the keyboard, and saving sends only the new order", async () => {
  const { user, onDirty } = await open();
  act(() => el("a").focus());
  await user.click(screen.getByRole("button", { name: "Bring to front" }));
  expect(canvasEls().map((e) => e.dataset.id)).toEqual(["b", "a"]);
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body).toEqual({ expected_revision: 1, front: ["a"] });
  expect(onDirty).toHaveBeenLastCalledWith(false);
  act(() => el("a").focus());
  await user.keyboard("[[");
  expect(canvasEls().map((e) => e.dataset.id)).toEqual(["a", "b"]);
  await user.keyboard("{Control>}z{/Control}"); // the second press changed nothing, so one undo is enough
  expect(onDirty).toHaveBeenLastCalledWith(false);
});

test("a connector takes fixed sides and arrowheads, and goes back to the defaults", async () => {
  canvas = obj([a, b, { id: "ar", kind: "arrow", from: "a", to: "b" }]);
  const { user } = await open();
  const line = () => el("ar").querySelectorAll("path")[1];
  expect(line().getAttribute("d")).toMatch(/^M[^C]+L/);
  act(() => el("ar").focus());
  await user.selectOptions(screen.getByRole("combobox", { name: "Start" }), "bottom");
  await user.click(screen.getByRole("checkbox", { name: "Arrowhead at the start" }));
  await user.click(screen.getByRole("checkbox", { name: "Arrowhead at the end" }));
  expect(line().getAttribute("d")).toMatch(/^M100 160C100 /);
  expect([line().hasAttribute("marker-start"), line().hasAttribute("marker-end")]).toEqual([true, false]);
  await save(user);
  await screen.findByText("Saved as r2.");
  expect(posts[0].body.upsert).toEqual([{ id: "ar", kind: "arrow", from: "a", to: "b", from_side: "bottom", from_end: "arrow", to_end: "none" }]);
  await user.selectOptions(screen.getByRole("combobox", { name: "Start" }), "");
  await user.click(screen.getByRole("checkbox", { name: "Arrowhead at the start" }));
  await user.click(screen.getByRole("checkbox", { name: "Arrowhead at the end" }));
  await save(user);
  await screen.findByText("Saved as r3.");
  expect(posts[1].body.upsert).toEqual([{ id: "ar", kind: "arrow", from: "a", to: "b" }]);
});
