import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ApiError, type Api, type CanvasObject } from "./api";
import { CanvasEditor, CanvasView } from "./Canvas";
import { clean, type El } from "./canvasModel";

const owner = { id: "u-owner", kind: "owner", name: "Owner" };
const a: El = { id: "a", kind: "sticky", x: 0, y: 0, width: 200, height: 160, text: "Alpha", color: "yellow" };
const b: El = { id: "b", kind: "shape", shape: "ellipse", x: 400, y: 0, width: 180, height: 120, text: "Beta" };

let canvas: CanvasObject;
let posts: { path: string; body: { expected_revision: number; upsert?: El[]; delete?: string[]; title?: string }; key: string }[];
let fail: ApiError[];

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
    canvas = obj(els, { revision: canvas.revision + 1, current_revision: canvas.revision + 1, title: body.title ?? canvas.title });
    return canvas;
  }
  if (path.startsWith("/projects/p1/objects/board/canvas")) return canvas;
  if (path === "/projects/p1/artifacts")
    return {
      artifacts: [
        { id: "png", revision: 2, current_revision: 2, filename: "gauge.png", declared_media_type: "image/png", digest: "", size: 10, author: owner, created_at: "" },
        { id: "svg", revision: 1, current_revision: 1, filename: "diagram.svg", declared_media_type: "image/svg+xml", digest: "", size: 10, author: owner, created_at: "" },
      ],
    };
  if (path === "/projects/p1/artifacts/png/content?revision=2") return { kind: "image", media_type: "image/png", data: "iVBORw0KGgo=" };
  if (path === "/projects/p1/artifacts/svg/content?revision=1") return { kind: "text", media_type: "text/plain; charset=utf-8", data: "PHN2Zz4=" };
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
  api.mockClear();
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

async function open(onSaved = vi.fn()) {
  const user = userEvent.setup();
  const onDirty = vi.fn();
  render(<CanvasEditor api={api} projectId="p1" base={canvas} onDirty={onDirty} onSaved={onSaved} onClose={() => {}} />);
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

test("pointer drags move the selection as one undo step and pan the background", async () => {
  const { user } = await open();
  const svg = screen.getByRole("group", { name: "Board, 2 elements" });
  const target = el("a").querySelector("rect")!;
  fireEvent.pointerDown(target, { pointerId: 1, pointerType: "mouse", button: 0, clientX: 10, clientY: 10 });
  fireEvent.pointerMove(svg, { pointerId: 1, clientX: 30, clientY: 50 });
  fireEvent.pointerMove(svg, { pointerId: 1, clientX: 60, clientY: 90 });
  fireEvent.pointerUp(svg, { pointerId: 1 });
  fireEvent.pointerDown(svg, { pointerId: 2, pointerType: "mouse", button: 0, clientX: 0, clientY: 0 });
  fireEvent.pointerMove(svg, { pointerId: 2, clientX: 100, clientY: 0 });
  fireEvent.pointerUp(svg, { pointerId: 2 });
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
  await user.keyboard("{Enter}");
  const text = screen.getByRole("textbox", { name: "Text" });
  expect(document.activeElement).toBe(text);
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
