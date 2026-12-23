// Owner-workspace trial. Start it with run.sh.
// Real `cellar serve` with the embedded Vite build on an ephemeral loopback port, two independent headless
// Chromium contexts signed in as the owner, and one real MCP TypeScript SDK client. Every step goes through the
// visible controls of the workspace: the project menu, the Documents, Memory, Artifacts and Activity sections,
// Settings, the command palette and the canvas editor. Prints one JSON evidence line per check and exits non-zero
// at the first failed check. Tokens stay in memory and are redacted from any output. Synthetic data only.
import { spawn, execFileSync } from "node:child_process";
import { createInterface } from "node:readline";
import { createHash } from "node:crypto";
import { chromium } from "playwright-core";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { createRequire } from "node:module";
import { mkdirSync, readFileSync } from "node:fs";

const work = process.argv[2];
const bin = `${work}/cellar`;
const data = `${work}/data`;
const PROJECT = "harbor-survey";
const REPORT = "Tide gauge review";
const NOTE = { title: "Private: ferry contact", body: "Call Marisol Quint at 555-0147" };
const PRIVATE = ["Marisol", "555-0147", "ferry contact"];
const PLAN = "Berth 14 plan";
const CANVAS = "Berth 14 evidence map";
const SKETCH = "Private: berth sketch";
const R1 = "## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken hourly.\n";
const R2 = "## Findings\n\nGauge G-7 drifts 9 mm per month.\n\n## Method\n\nReadings taken hourly.\n";
const A_DRAFT = "## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken every 30 minutes.\n";
const MERGED = "## Findings\n\nGauge G-7 drifts 9 mm per month.\n\n## Method\n\nReadings taken every 30 minutes.\n";
const FINDING = "G-7 drift is 4 mm per month";
const DECISION = "Replace gauge G-7 before March";
const HANDOFF = { objective: "Decide G-7 replacement", progress: "Finding and decision recorded", next_action: "Request quote from Brightwater Marine" };

const sha256 = (b) => createHash("sha256").update(b).digest("hex");
const secrets = [];
const redact = (s) => secrets.reduce((t, x) => t.split(x).join("[redacted]"), String(s));
const record = (step, observed = {}) => console.log(redact(JSON.stringify({ step, ...observed })));
function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${what}`);
}

const loopback = (u) => ["127.0.0.1", "localhost", "[::1]"].includes(new URL(u).hostname) || /^(blob|data):/.test(u);
const blocked = []; // any non-loopback request a browser tried
const pageErrors = []; // uncaught errors and CSP violations in either context
const seen = []; // every text the MCP client received, checked for private content

let server, browser, mcp;
const serverLog = [];

async function startServer() {
  const ownerToken = execFileSync(bin, ["bootstrap", "-data", data], { stdio: ["ignore", "pipe", "ignore"] }).toString().trim();
  secrets.push(ownerToken);
  // Only what the server needs: no OIDC or other CELLAR_* variables from the caller's environment.
  server = spawn(bin, ["serve", "-addr", "127.0.0.1:0", "-data", data], { env: { PATH: process.env.PATH, HOME: process.env.HOME }, stdio: ["ignore", "ignore", "pipe"] });
  const lines = createInterface({ input: server.stderr });
  const base = await new Promise((resolve, reject) => {
    server.once("exit", (c) => reject(new Error(`server exited ${c}`)));
    setTimeout(() => reject(new Error("server did not report its address within 10 s")), 10_000).unref();
    lines.on("line", (l) => {
      serverLog.push(l);
      const m = l.match(/cellar listening"? addr=(127\.0\.0\.1:\d+)/);
      if (m) resolve(`http://${m[1]}`);
    });
  });
  return { base, ownerToken };
}

const { base, ownerToken } = await startServer().catch((e) => (console.error(redact(e.message)), server?.kill("SIGKILL"), process.exit(1)));
const owner = async (method, path, body, status) => {
  const res = await fetch(`${base}/api/v1${path}`, {
    method,
    headers: { Authorization: `Bearer ${ownerToken}`, ...(body ? { "Content-Type": "application/json" } : {}) },
    body: body && JSON.stringify(body),
  });
  if (status) check(res.status === status, `${method} ${path} → ${res.status}`);
  return res.status === 204 ? null : res.json();
};

async function mcpConnect(token) {
  const c = new Client({ name: "cellar-e2e", version: "1.0.0" });
  await c.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`), { requestInit: { headers: { Authorization: `Bearer ${token}` } } }));
  return {
    instructions: c.getInstructions() ?? "",
    async call(name, args) {
      const r = await c.callTool({ name, arguments: args });
      seen.push(r.content[0].text);
      return { isError: !!r.isError, text: r.content[0].text };
    },
    async ok(name, args) {
      const r = await this.call(name, args);
      check(!r.isError, `${name} ${JSON.stringify(args)}: ${r.text.slice(0, 200)}`);
      return JSON.parse(r.text);
    },
    close: () => c.close(),
  };
}

async function ownerContext(label, options = {}) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 }, acceptDownloads: true, ...options });
  await ctx.route((u) => !loopback(u.href), (r) => (blocked.push(r.request().url()), r.abort()));
  // Counts the View Transitions the workspace starts; navigation itself is unchanged.
  await ctx.addInitScript(() => {
    const start = Document.prototype.startViewTransition;
    if (start) Document.prototype.startViewTransition = function (...a) {
      window.__transitions = (window.__transitions ?? 0) + 1;
      return start.apply(this, a);
    };
  });
  const page = await ctx.newPage();
  const frames = { changes: [], urls: [] };
  const api = []; // every API request this page made, method and path with query
  page.on("pageerror", (e) => pageErrors.push(`${label}: ${e.message}`));
  page.on("console", (m) => /Content.Security.Policy/i.test(m.text()) && pageErrors.push(`${label}: ${m.text()}`));
  page.on("request", (r) => r.url().startsWith(`${base}/api/`) && api.push(`${r.method()} ${new URL(r.url()).pathname}${new URL(r.url()).search}`));
  // Only received notices are parsed; the sent auth frame carries the token and is never read.
  page.on("websocket", (ws) => {
    frames.urls.push(ws.url());
    ws.on("framereceived", (f) => {
      try {
        const m = JSON.parse(f.payload);
        if (m.type === "change") frames.changes.push(m.kind);
      } catch {}
    });
  });
  await page.goto(base);
  await page.getByLabel("Owner token").fill(ownerToken);
  await page.getByRole("button", { name: "Sign in" }).click();
  await live(page);
  return { ctx, page, frames, api };
}

const TITLE = "Harbor survey";
// The live state sits in the header; while live its text is for screen readers only, so it is attached, not shown.
const liveStatus = (page) => page.locator("header .live [aria-live]");
const live = (page) => liveStatus(page).filter({ hasText: /^Live$/ }).waitFor({ state: "attached" });
const nav = (page) => page.getByRole("navigation", { name: "Main" });
const sections = (page) => page.getByRole("navigation", { name: "Project sections" });
// A row of the visible project list (a section, activity or search); the hidden list behind an open entry never matches.
const item = (page, title) => page.locator(".project button.doc-title:visible", { hasText: title }).first();
const rowOf = (page, title) => page.locator(".project ul.docs > li:visible").filter({ has: page.locator("button.doc-title", { hasText: title }) });
const rows = (page) => page.locator(".project ul.docs > li:visible");
const saved = (page, title, rev) => page.getByText(`Saved “${title}” as r${rev}.`).waitFor();
const path = (page) => new URL(page.url()).pathname;
const focused = (page) => page.evaluate(() => document.activeElement?.getAttribute("aria-label") ?? document.activeElement?.textContent ?? "");
async function toProject(page) {
  await page.getByRole("button", { name: /^(Project:|Choose project)/ }).click();
  await page.getByRole("list", { name: "Projects" }).getByRole("button", { name: new RegExp(`^${TITLE}`) }).click();
}
// One Back control at a time leads back from an entry, an editor or Settings; here it ends on the project list.
async function back(page) {
  const control = page.locator(".back button:visible");
  if (await control.count()) await control.click();
  else await toProject(page); // Settings has no way back of its own: the header leads anywhere
  await page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
}
async function section(page, name) {
  await sections(page).getByRole("button", { name, exact: true }).click();
  await sections(page).locator('button[aria-current="page"]', { hasText: name }).waitFor();
}
async function open(page, title) {
  await item(page, title).click();
  await page.getByRole("heading", { level: 1, name: title }).waitFor();
}
async function settings(page, tab) {
  await page.getByRole("banner").getByRole("button", { name: "Settings", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Settings" }).waitFor();
  await page.getByRole("navigation", { name: "Settings sections" }).getByRole("button", { name: tab, exact: true }).click();
}
// Revision history and undo live in a folded details element: open it as the owner would, by its summary.
async function openHistory(page) {
  const d = page.locator(".entry details.history:visible");
  if (!(await d.evaluate((e) => e.open))) await d.locator("summary").click();
  check(await d.evaluate((e) => e.open), "history opened");
  return d;
}
// From a report revision, choose r2 in the history and compare it with the current r3: Method went from hourly to every 30 minutes.
async function compareR2(page, id) {
  const h = await openHistory(page);
  await h.getByRole("button", { name: "r2 updated" }).click();
  await page.getByText("r2 of r3").waitFor();
  await page.getByRole("button", { name: "Compare revisions" }).click();
  check((await page.getByRole("button", { name: "Hide comparison" }).getAttribute("aria-expanded")) === "true", "compare expanded");
  const [a, b] = [page.getByRole("figure", { name: "Selected r2" }), page.getByRole("figure", { name: "Current r3" })];
  await b.locator("ins").first().waitFor();
  const del = await a.locator("del").allInnerTexts();
  const ins = await b.locator("ins").allInnerTexts();
  check(del.join("|").includes("hourly") && ins.join("|").includes("every 30 minutes") && !del.join().includes("drifts"), `marked changes ${del} / ${ins}`);
  const by = (await owner("GET", `/projects/${PROJECT}/objects/${id}/revisions`)).revisions.map((r) => r.author.name);
  check((await a.innerText()).includes(by[1]) && (await b.innerText()).includes(by[2]), `authors shown ${by}`);
  check((await page.getByRole("button", { name: "View current" }).count()) === 1, "View current kept");
  return [a, b];
}

// Opt-in screenshots for review: CELLAR_E2E_SCREENSHOTS=<dir> (outside the repo). Normal runs write nothing.
const shots = process.env.CELLAR_E2E_SCREENSHOTS;
if (shots) mkdirSync(shots, { recursive: true });
const taken = [];
const shot = async (page, name) => {
  if (!shots) return;
  await page.waitForTimeout(400); // after transitions
  await page.screenshot({ path: `${shots}/${name}.png`, fullPage: true });
  taken.push(name);
};

// The + New menu offers Note and Canvas. A new note is private until Shared is chosen, once, at creation.
async function newNote(page, title, body, { shared = false, typed } = {}) {
  await page.getByRole("button", { name: "New", exact: true }).click();
  await page.getByRole("list", { name: "New" }).getByRole("button", { name: /^Note/ }).click();
  check(await page.getByRole("radio", { name: /^Private/ }).isChecked(), "a new note starts private");
  check((await page.locator("#editor-privacy").innerText()).startsWith("Private. Only you can see it"), "private hint");
  if (shared) {
    await page.getByRole("radio", { name: /^Shared/ }).check();
    check((await page.locator("#editor-privacy").innerText()).startsWith("Shared. Every connected client"), "shared hint");
  }
  await page.locator("#editor-title").fill(title);
  if (body) await page.locator("#editor-body").fill(body);
  if (typed) await typed();
  await page.getByRole("button", { name: "Create note" }).click();
  await saved(page, title, 1);
  await page.getByRole("heading", { level: 1, name: title }).waitFor();
}

// Page overflow, plus any visible element sticking out of the viewport (a clipped overflow would hide it from scrollWidth).
async function overflow(page, view) {
  const o = await page.evaluate(() => {
    const vw = document.documentElement.clientWidth;
    const out = [...document.querySelectorAll("body *")].filter((e) => {
      const r = e.getBoundingClientRect();
      if (!r.width || !r.height || (r.right <= vw + 0.5 && r.left >= -0.5)) return false;
      // Content inside a scrolling or clipping box (code blocks, the canvas stage) is that box's business, which is checked itself.
      for (let a = e.parentElement; a && a !== document.body; a = a.parentElement) if (getComputedStyle(a).overflowX !== "visible") return false;
      return true;
    });
    // Text spilling out of its own text-only box (a squeezed flex item) overlaps its neighbours without widening the page.
    // SVG text has no such box; the map's labels are checked by their real bounds (mapGeometry).
    const spill = [...document.querySelectorAll("body *")].filter((e) => {
      const st = getComputedStyle(e);
      return !(e instanceof SVGElement) && !e.children.length && e.clientWidth && st.display !== "inline" && st.overflowX === "visible" && e.scrollWidth > e.clientWidth + 1 && e.checkVisibility();
    });
    const name = (e) => `${e.tagName.toLowerCase()}.${e.className?.baseVal ?? e.className}: ${e.textContent.slice(0, 30)}`;
    return { px: document.documentElement.scrollWidth - vw, out: out.slice(0, 3).map(name), spill: spill.slice(0, 3).map(name) };
  });
  check(o.px <= 0 && !o.out.length && !o.spill.length, `horizontal overflow in ${view}: ${JSON.stringify(o)}`);
  return Math.max(0, o.px);
}
// The map as drawn: every hub named and in the frame, no two names touching, text at a legible size, and every point,
// named or not, a link with its full name for assistive tech.
async function mapGeometry(page, view, items) {
  await page.waitForTimeout(700); // the points have popped in
  const g = await page.evaluate(() => {
    const box = (e) => (({ left: l, right: r, top: t, bottom: b }) => ({ l, r, t, b }))(e.getBoundingClientRect());
    const svg = document.querySelector("svg.chart");
    return {
      frame: box(svg),
      hubs: [...svg.querySelectorAll(".hub")].map((a) => ({ text: a.querySelector("text")?.textContent ?? "", ...box(a.querySelector("circle:not(.hit)")) })),
      texts: [...svg.querySelectorAll("text")].map((t) => ({ text: t.textContent, px: parseFloat(getComputedStyle(t).fontSize), ...box(t) })),
      links: [...svg.querySelectorAll("a")].map((a) => a.getAttribute("aria-label")),
    };
  });
  const meet = (a, b) => a.l < b.r - 1 && b.l < a.r - 1 && a.t < b.b - 1 && b.t < a.b - 1;
  const overlaps = g.texts.flatMap((a, i) => g.texts.slice(i + 1).filter((b) => meet(a, b)).map((b) => `${a.text} / ${b.text}`));
  const out = g.hubs.filter((h) => !h.text || h.l < g.frame.l || h.r > g.frame.r || h.t < g.frame.t || h.b > g.frame.b);
  const missing = items.filter((t) => !g.links.some((l) => l?.startsWith(`${t}, `)));
  check(!overlaps.length && !out.length && !missing.length && g.texts.every((t) => t.px >= 11), `map in ${view}: ${JSON.stringify({ overlaps, out, missing })}`);
  return { points: g.links.length, named: g.texts.length };
}
const bodyBg = (page) => page.evaluate(() => getComputedStyle(document.body).backgroundColor);

// Opens the command palette with Ctrl+K; its filter field takes focus.
async function palette(page) {
  await page.keyboard.press("Control+K");
  const dialog = page.getByRole("dialog", { name: "Search and commands" });
  await dialog.waitFor();
  const field = dialog.getByRole("combobox", { name: "Search" });
  check(await field.evaluate((e) => e === document.activeElement), "palette focuses its field");
  return { dialog, field };
}

async function download(page, trigger) {
  const [dl] = await Promise.all([page.waitForEvent("download"), trigger()]);
  const path = `${work}/${dl.suggestedFilename()}`;
  await dl.saveAs(path);
  return { name: dl.suggestedFilename(), bytes: readFileSync(path) };
}

let failed = false;
try {
  const pw = createRequire(import.meta.url)("playwright-core/package.json").version;
  // The SDK's export map redirects package.json to a stub, so read the real file.
  const sdk = JSON.parse(readFileSync(new URL("node_modules/@modelcontextprotocol/sdk/package.json", import.meta.url))).version;
  // Unresolvable non-loopback names: nothing can leave the host even if a request slipped past the route guard.
  browser = await chromium.launch({ headless: true, args: ["--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"] });
  record("versions", { playwright_core: pw, chromium: browser.version(), mcp_sdk: sdk, server: base.replace(/\d+$/, "<ephemeral>") });

  // Two independent owner contexts: separate storage, cookies and sockets. B follows a dark system theme.
  const A = await ownerContext("A");
  const B = await ownerContext("B", { colorScheme: "dark" });
  check(A.frames.urls.every(loopback) && B.frames.urls.every(loopback) && A.frames.urls[0].endsWith("/api/v1/live"), "live sockets");
  record("sign-in", { contexts: 2, live: true, websocket: "/api/v1/live", live_status_in: "header" });

  // 1. Both land on Home. A creates the first project through the UI from there; B sees it arrive on Home by live
  // update, without reloading, and opens it.
  // The first list load asks for excerpts; every later reload too.
  const listUrls = [];
  A.page.on("request", (r) => /\/projects\/[^/]+\/objects(\?|$)/.test(r.url()) && r.method() === "GET" && listUrls.push(new URL(r.url()).search));
  await A.page.getByRole("heading", { level: 1, name: "Home" }).waitFor();
  check(path(A.page) === "/", `home address ${path(A.page)}`);
  await A.page.getByRole("heading", { name: "Create your first project" }).waitFor();
  await A.page.getByLabel("Name", { exact: true }).fill("Harbor survey");
  check((await A.page.getByLabel("Slug").inputValue()) === PROJECT, "slug follows name");
  await shot(A.page, "desktop-new-project");
  await A.page.getByRole("button", { name: "Create project" }).click();
  await A.page.getByRole("heading", { name: TITLE, level: 1 }).waitFor();
  const homeProject = B.page.getByRole("region", { name: "Spaces" }).getByRole("link", { name: new RegExp(TITLE) });
  await homeProject.waitFor();
  check((await homeProject.getAttribute("href")) === `/p/${PROJECT}/documents`, "Home links the project by its address");
  await homeProject.click();
  await B.page.getByRole("heading", { name: TITLE, level: 1 }).waitFor();
  check(B.frames.changes.includes("projects"), "B received a projects notice");
  check(path(A.page) === `/p/${PROJECT}/documents`, `project address ${path(A.page)}`);
  // The project menu in the header names the current project, filters locally and closes with Escape.
  const switcher = A.page.getByRole("button", { name: `Project: ${TITLE}` });
  await switcher.click();
  const find = A.page.getByRole("searchbox", { name: "Find project" });
  check(await find.evaluate((e) => e === document.activeElement), "project menu focuses its filter");
  const projectRows = A.page.getByRole("list", { name: "Projects" }).getByRole("button");
  check((await projectRows.count()) === 1 && (await projectRows.innerText()).includes(PROJECT) && (await projectRows.getAttribute("aria-current")) === "true", "project menu lists the current project");
  const sentBefore = A.api.length;
  await find.fill("zzz");
  await A.page.getByText("No project matches.").waitFor();
  await find.fill("harb");
  check((await projectRows.count()) === 1 && A.api.length === sentBefore, "project filter is local");
  await find.press("Escape");
  check((await find.count()) === 0 && (await switcher.evaluate((e) => e === document.activeElement)), "Escape closes the menu and returns focus");
  await switcher.click();
  await projectRows.click();
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
  record("project", { created_by: "A via UI", seen_by_B_live: true, project_menu: { current: true, local_filter: true, escape_refocus: true } });

  // 2. A shared note (a document) and a private note through + New; Documents lists both with their privacy.
  await newNote(A.page, REPORT, R1, { shared: true });
  await back(A.page);
  await newNote(A.page, NOTE.title, NOTE.body);
  await back(A.page);
  await item(B.page, NOTE.title).waitFor();
  check(listUrls.length >= 1 && listUrls.every((s) => s === "?excerpt=true"), `list requests ${listUrls}`);
  const objs = (await owner("GET", `/projects/${PROJECT}/objects`)).objects;
  const report = objs.find((x) => x.title === REPORT).object_id;
  const note = objs.find((x) => x.type === "note").object_id;
  check(objs.find((x) => x.object_id === report).type === "document", "Shared stores a document");
  // Documents is the initial section, newest first, each row with its plain-text excerpt (no Markdown marks) and privacy tag.
  for (const ctx of [A, B]) {
    check((await sections(ctx.page).getByRole("button", { name: "Documents" }).getAttribute("aria-current")) === "page", "Documents is the initial section");
    check((await rows(ctx.page).count()) === 2 && (await rows(ctx.page).first().locator("button.doc-title").innerText()) === NOTE.title, "newest first");
    const ex = await rowOf(ctx.page, REPORT).locator("p.short").innerText();
    check(ex === "Gauge G-7 drifts 4 mm per month. Method Readings taken hourly.", `report excerpt ${ex}`);
    const noteEx = await rowOf(ctx.page, NOTE.title).locator("p.short").innerText();
    check(noteEx === NOTE.body, `note excerpt ${noteEx}`);
    check((await rowOf(ctx.page, REPORT).locator(".tag").innerText()) === "Note" && (await rowOf(ctx.page, NOTE.title).locator(".tag").innerText()) === "Private note", "privacy tags");
  }
  check((await A.page.getByText("Created Harbor survey.").count()) === 0, "creation notice gone after the first entry");
  record("objects", { shared_note_r1: true, private_note: true, private_by_default: true, seen_by_B_live: true, list_query: "?excerpt=true", excerpt_shown: true });

  // 3. Provision a client that reads and writes every project, without Global, through Settings > Account.
  await settings(A.page, "Account");
  check(path(A.page) === "/settings/account", `settings address ${path(A.page)}`);
  await A.page.getByLabel("Client name").fill("Client A");
  await A.page.getByRole("button", { name: "Create client" }).click();
  const clientToken = await A.page.locator("#issued-token").inputValue();
  secrets.push(clientToken);
  check(clientToken.length > 20 && clientToken !== ownerToken, "client token issued");
  await A.page.getByRole("button", { name: "Done, hide token" }).click();
  check((await A.page.locator("#issued-token").count()) === 0, "token hidden");
  const access = A.page.getByRole("combobox", { name: "Access of Client A" });
  check((await access.inputValue()) === "projects", "a new client gets the projects without Global");
  await back(A.page);
  record("client", { created_via_ui: "Settings > Account", token_shown_once: true, access: "projects" });

  // 4. The MCP client lists the project, cannot see the note, and records finding, decision and handoff.
  mcp = await mcpConnect(clientToken);
  const slugs = (await mcp.ok("execute", { name: "projects.list" })).projects.map((p) => p.slug);
  check(JSON.stringify(slugs) === JSON.stringify([PROJECT]), "projects.list");
  const listed = (await mcp.ok("execute", { name: "objects.list", arguments: { project: PROJECT } })).objects.map((o) => o.object_id);
  check(listed.includes(report) && !listed.includes(note), "objects.list omits note");
  for (const q of PRIVATE) check((await mcp.ok("search", { project: PROJECT, query: q })).results.length === 0, `search ${q}`);
  const noteRead = await mcp.call("read", { project: PROJECT, object_id: note });
  check(noteRead.isError && noteRead.text.startsWith("not_found"), "note read refused");
  record("mcp-privacy", { projects: slugs, note_listed: false, private_searches: 0, note_read: noteRead.text });

  // Both owners watch Memory while the agent writes: each kind arrives in its own group.
  for (const ctx of [A, B]) await section(ctx.page, "Memory");
  check(path(A.page) === `/p/${PROJECT}/memory`, `memory address ${path(A.page)}`);
  const cite = [{ object_id: report, revision: 1, section: "Findings" }];
  const finding = await mcp.ok("execute", { name: "findings.record", arguments: { project: PROJECT, title: FINDING, references: cite, idempotency_key: "e2e-finding-1" } });
  const decision = await mcp.ok("execute", { name: "decisions.record", arguments: { project: PROJECT, title: DECISION, references: cite, idempotency_key: "e2e-decision-1" } });
  const handoff = await mcp.ok("execute", { name: "handoffs.record", arguments: { project: PROJECT, ...HANDOFF, references: cite, idempotency_key: "e2e-handoff-1" } });
  for (const o of [finding, decision, handoff]) {
    const r = o.references[0];
    check(o.author.name === "Client A" && r.object_id === report && r.cited_revision === 1 && r.section === "Findings", `${o.title} attribution and pin`);
  }
  for (const ctx of [A, B])
    for (const [group, t] of [["Findings", FINDING], ["Decisions", DECISION], ["Handoffs", HANDOFF.objective]])
      await ctx.page.getByRole("region", { name: group }).locator("button.doc-title", { hasText: t }).waitFor();
  check(B.frames.changes.filter((k) => k === "objects").length >= 5, "B object notices");
  record("mcp-writes", { author: "Client A", pinned: "r1 § Findings", seen_live_in: ["A", "B"], memory_groups: ["Handoffs", "Decisions", "Findings"] });

  // 5. Same note edited from both contexts: stale warning, a real 409, the draft kept, a deliberate choice.
  for (const ctx of [A, B]) await section(ctx.page, "Documents");
  await open(A.page, REPORT);
  await A.page.getByRole("button", { name: "Edit note" }).click();
  await open(B.page, REPORT);
  await B.page.getByRole("button", { name: "Edit note" }).click();
  await B.page.locator("#editor-body").fill(R2);
  await B.page.getByRole("button", { name: "Save revision" }).click();
  await saved(B.page, REPORT, 2);
  const stale = A.page.locator(".stale");
  await stale.waitFor();
  check((await stale.innerText()).includes("r2 of this note was saved after r1"), "stale warning text");
  check((await A.page.locator("#editor-body").inputValue()) === R1, "draft untouched by notice");
  await A.page.locator("#editor-body").fill(A_DRAFT);
  const [conflict] = await Promise.all([
    A.page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith(`/objects/${report}/revisions`)),
    A.page.getByRole("button", { name: "Save revision" }).click(),
  ]);
  check(conflict.status() === 409, `save status ${conflict.status()}`);
  const box = A.page.locator("section.conflict");
  await box.getByRole("figure", { name: "Latest r2" }).waitFor();
  check((await box.getByRole("figure", { name: "Latest r2" }).innerText()).includes("9 mm"), "latest shown");
  check((await box.getByRole("figure", { name: "Your draft" }).innerText()).includes("every 30 minutes"), "draft shown");
  check((await A.page.locator("#editor-body").inputValue()) === A_DRAFT, "draft preserved after 409");
  check(await A.page.getByRole("button", { name: "Save revision" }).isDisabled(), "save blocked until a choice");
  let revs = (await owner("GET", `/projects/${PROJECT}/objects/${report}/revisions`)).revisions.map((r) => r.revision);
  check(JSON.stringify(revs) === "[1,2]", "nothing overwritten");
  record("conflict", { stale_warning: true, status: 409, draft_preserved: true, revisions: revs });

  // Deliberate resolution: take r2 (confirmed), then reapply only the Method change.
  A.page.once("dialog", (d) => d.accept());
  await box.getByRole("button", { name: "Use r2 instead of my draft" }).click();
  check((await A.page.locator("#editor-body").inputValue()) === R2, "r2 loaded");
  await A.page.locator("#editor-body").fill(MERGED);

  // 6. The save commits on the real server, then its response is lost; Retry save resends the same request.
  const keys = [];
  let first = null;
  await A.page.route(`**/objects/${report}/revisions`, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    keys.push(route.request().headers()["idempotency-key"]);
    if (keys.length > 1) return route.continue();
    const res = await route.fetch(); // reaches the server, which commits
    first = { status: res.status(), revision: (await res.json()).revision };
    await route.abort("failed");
  });
  await A.page.getByRole("button", { name: "Save revision" }).click();
  await A.page.getByText("Cellar did not confirm the save").waitFor();
  check(first?.status === 201 && first.revision === 3, `first attempt committed ${JSON.stringify(first)}`);
  check((await A.page.locator("#editor-body").inputValue()) === MERGED, "draft kept while uncertain");
  const [retry] = await Promise.all([
    A.page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith(`/objects/${report}/revisions`)),
    A.page.getByRole("button", { name: "Retry save" }).click(),
  ]);
  await saved(A.page, REPORT, 3);
  await A.page.unroute(`**/objects/${report}/revisions`);
  check(keys.length === 2 && keys[0] && keys[0] === keys[1], "same idempotency key");
  const replay = await retry.json();
  revs = (await owner("GET", `/projects/${PROJECT}/objects/${report}/revisions`)).revisions;
  const current = await owner("GET", `/projects/${PROJECT}/objects/${report}`);
  check(replay.revision === 3 && revs.map((r) => r.revision).join() === "1,2,3" && current.body === MERGED, "exactly one r3");
  const history = (await owner("GET", `/projects/${PROJECT}/history`)).changes.filter((c) => c.object_id === report);
  check(history.length === 3, "history has three revisions of the report");
  for (const ctx of [A, B]) {
    await live(ctx.page);
    await back(ctx.page);
    await open(ctx.page, REPORT);
    const h = await openHistory(ctx.page);
    const list = h.getByRole("list", { name: "Revisions of this entry" }).locator("li");
    await list.nth(2).waitFor();
    check((await list.count()) === 3 && (await h.locator("summary").innerText()).includes("3 revisions"), "UI shows three revisions");
    check((await list.first().getByRole("button").innerText()) === "r3 updated", "newest revision first");
  }
  record("lost-response", { first_status: first.status, retry_status: retry.status(), same_key: true, revisions: revs.map((r) => `${r.revision}:${r.author.name}`), ui_revisions_A_B: 3 });

  // 7. Cited vs current from the finding's pinned reference, in the UI and over MCP.
  await back(A.page);
  await section(A.page, "Memory");
  await open(A.page, FINDING);
  check(path(A.page) === `/p/${PROJECT}/memory/${finding.id}/r1`, `entry address ${path(A.page)}`);
  const ref = A.page.getByRole("region", { name: "References" }).getByRole("listitem").first();
  const meta = await ref.locator(".parts").innerText();
  check(meta.includes("Cited r1") && meta.includes("Current r3") && meta.includes("Newer revision exists"), `ref meta ${meta}`);
  await ref.getByRole("button", { name: "Compare section" }).click();
  await ref.getByRole("figure", { name: "Cited r1" }).getByText("Gauge G-7 drifts 4 mm per month.").waitFor();
  await ref.getByRole("figure", { name: "Current r3" }).getByText("Gauge G-7 drifts 9 mm per month.").waitFor();
  // Opening the cited revision leads back to the citing entry, by name, then to the project.
  await ref.getByRole("button", { name: "Open r1" }).click();
  await A.page.getByRole("heading", { level: 1, name: REPORT }).waitFor();
  await A.page.getByText("Historical revision. The current revision is r3.").waitFor();
  // Another historical revision (r2, not r1) next to the current one, side by side on a desktop.
  await compareR2(A.page, report);
  const panes = await Promise.all(["Selected r2", "Current r3"].map((n) => A.page.getByRole("figure", { name: n }).boundingBox()));
  check(Math.abs(panes[0].y - panes[1].y) < 1 && panes[1].x > panes[0].x + panes[0].width, `desktop panes side by side ${JSON.stringify(panes)}`);
  await overflow(A.page, "desktop compare");
  await shot(A.page, "desktop-compare");
  await A.page.getByRole("button", { name: "Hide comparison" }).click();
  check(!(await A.page.getByRole("figure", { name: "Current r3" }).count()), "comparison hides");
  await A.page.getByRole("button", { name: FINDING, exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  // The editor's reference picker starts open when the draft has pins, and folds like any details element.
  await A.page.getByRole("button", { name: "Edit finding" }).click();
  const picker = A.page.locator("form.editor details.ref-picker");
  check(await picker.evaluate((e) => e.open), "picker open with pins");
  const pinMeta = await picker.locator("li.ref .ref-meta").innerText();
  check(pinMeta.includes("Cited r1") && pinMeta.includes("Newer revision exists"), `picker pin ${pinMeta}`);
  await picker.locator("summary").click();
  await A.page.waitForTimeout(350); // it folds smoothly
  check(!(await picker.evaluate((e) => e.open)) && !(await picker.locator("li.ref").isVisible()), "picker folds");
  await picker.locator("summary").click();
  await picker.locator("li.ref").waitFor();
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  const cited = await mcp.ok("read", { project: PROJECT, object_id: report, revision: 1, section: "Findings" });
  const now = await mcp.ok("read", { project: PROJECT, object_id: report, section: "Findings" });
  check(cited.content === "Gauge G-7 drifts 4 mm per month." && cited.revision === 1, "MCP cited read");
  check(now.content === "Gauge G-7 drifts 9 mm per month." && now.revision === 3, "MCP current read");
  record("cited-vs-current", { ui: "Cited r1 / Current r3, compare shows 4 mm vs 9 mm", mcp_cited: cited.revision, mcp_current: now.revision });

  // 8. Addresses: Back and Forward follow them, an old #/ link still opens its section, a bad one is ignored.
  await back(A.page);
  await open(A.page, FINDING);
  await A.page.goBack();
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
  check(path(A.page) === `/p/${PROJECT}/memory`, `back address ${path(A.page)}`);
  await A.page.goForward();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  await A.page.evaluate((p) => (location.hash = `#/${p}/activity`), PROJECT);
  await sections(A.page).locator('button[aria-current="page"]', { hasText: "Activity" }).waitFor();
  await A.page.locator(".project section h2.day").first().waitFor();
  await A.page.evaluate(() => (location.hash = "#/no-such-project/memory"));
  await A.page.waitForFunction((p) => location.pathname === `/p/${p}/activity` && !location.hash, PROJECT);
  check((await sections(A.page).getByRole("button", { name: "Activity" }).getAttribute("aria-current")) === "page", "an unknown project address is ignored");
  const transitions = await A.page.evaluate(() => window.__transitions ?? 0);
  check(transitions > 5, `view transitions ${transitions}`);
  // Home: the brand leads there and Back returns; the map opens an entry where it lives.
  await A.page.getByRole("link", { name: "Cellar" }).click();
  await A.page.getByRole("heading", { level: 1, name: "Home" }).waitFor();
  check(path(A.page) === "/", `home address ${path(A.page)}`);
  const mapLink = A.page.getByRole("group", { name: "Workspace map" }).getByRole("link", { name: new RegExp(`^${FINDING}, Finding in ${TITLE}$`) });
  await mapLink.click();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  check(new RegExp(`^/p/${PROJECT}/memory/[\\w-]+/r\\d+$`).test(path(A.page)), `map entry address ${path(A.page)}`);
  await A.page.goBack();
  await A.page.getByRole("heading", { level: 1, name: "Home" }).waitFor();
  await A.page.goForward();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  await back(A.page);
  record("addresses", { home: "/", map_opens_entry: true, entry: "/p/<slug>/memory/<id>/r1", back_forward: true, old_fragment_link: "activity", unknown_project_restored: true, view_transitions: transitions });

  // 9. Favorites and folders, kept on this device by ID only, then a [[link]] between notes.
  await section(A.page, "Documents");
  const fav = rowOf(A.page, REPORT).getByRole("button", { name: "Favorite" });
  check((await fav.getAttribute("aria-pressed")) === "false", "not a favorite yet");
  await fav.click();
  check((await fav.getAttribute("aria-pressed")) === "true" && (await rows(A.page).first().locator("button.doc-title").innerText()) === REPORT, "favorite first");
  const show = A.page.getByRole("group", { name: "Filter documents" }).getByRole("combobox", { name: "Show" });
  await show.selectOption({ label: "Favorites" });
  check((await rows(A.page).count()) === 1, "Favorites shows only favorites");
  await A.page.getByRole("button", { name: "Show all", exact: true }).click();
  A.page.once("dialog", (d) => d.accept("Contacts"));
  await rowOf(A.page, NOTE.title).getByRole("combobox", { name: "Folder" }).selectOption({ label: "New folder…" });
  await show.selectOption({ label: "Folder: Contacts" });
  check((await rows(A.page).count()) === 1 && (await rows(A.page).first().locator("button.doc-title").innerText()) === NOTE.title, "folder filter");
  await show.selectOption({ label: "All notes and canvases" });
  const stored = await A.page.evaluate(() => JSON.stringify({ ...localStorage }));
  check(stored.includes(report) && stored.includes("Contacts") && !stored.includes(REPORT) && !stored.includes(NOTE.title) && !stored.includes(ownerToken), "prefs keep IDs and folder names only");
  await back(B.page);
  check((await B.page.getByRole("group", { name: "Filter documents" }).count()) === 0, "favorites stay on their device");
  // Typing [[ suggests shared entries only (this note is shared), filtered locally; Enter writes the link and pins it.
  const before = A.api.length;
  await newNote(A.page, PLAN, "", {
    shared: true,
    typed: async () => {
      const body = A.page.locator("#editor-body");
      await body.pressSequentially("Plan follows [[Private");
      await A.page.getByText("No entry matches. Private notes cannot be linked from here.").waitFor();
      for (let i = 0; i < "Private".length; i++) await body.press("Backspace");
      await body.pressSequentially("Tide");
      const options = A.page.getByRole("listbox", { name: "Link to an entry" }).getByRole("option");
      await options.first().waitFor();
      check((await options.count()) === 1 && (await options.first().innerText()).includes(REPORT), "one matching entry offered");
      await body.press("Enter");
      await body.pressSequentially(" before berthing.");
      check((await body.inputValue()) === `Plan follows [[${REPORT}]] before berthing.`, `linked body ${await body.inputValue()}`);
      check((await A.page.locator("form.editor details.ref-picker summary").innerText()).includes("1 pinned"), "the link pins a reference");
    },
  });
  const typedReqs = A.api.slice(before);
  check(!typedReqs.some((r) => /\/search|\/context/.test(r)), `typing sent a query: ${typedReqs}`);
  const wiki = A.page.getByRole("article", { name: "Body" }).getByRole("button", { name: REPORT });
  await wiki.click();
  await A.page.getByRole("heading", { level: 1, name: REPORT }).waitFor();
  await A.page.getByRole("button", { name: PLAN, exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: PLAN }).waitFor();
  const plan = (await owner("GET", `/projects/${PROJECT}/objects`)).objects.find((x) => x.title === PLAN).object_id;
  const planRead = await mcp.ok("read", { project: PROJECT, object_id: plan });
  check(planRead.references?.[0]?.object_id === report && planRead.references[0].cited_revision === 3, "the agent reads the pinned link");
  record("favorites-links", { favorite_first: true, favorites_filter: true, folder: "Contacts", storage: "IDs and folder names", other_device: "unaffected", link: "[[title]] pins r3", private_offered: false, link_opens_entry: true, back_to_citing_note: true });

  // 10. Agent context preview in Memory: nothing is sent while typing; Preview sends one request and shows the result.
  await back(A.page);
  await section(A.page, "Memory");
  const contextReqs = () => A.api.filter((r) => r.includes("/context?"));
  await A.page.getByText("Preview agent context").click();
  await A.page.getByLabel(/^Task/).click(); // waits for the section to unfold
  await A.page.getByLabel(/^Task/).pressSequentially("G-7 replacement quote");
  await A.page.getByLabel("Token budget").fill("1500");
  await A.page.waitForTimeout(600);
  check(contextReqs().length === 0, "typing sent a context request");
  await A.page.getByRole("button", { name: "Preview", exact: true }).click();
  const agentContext = A.page.getByRole("region", { name: "Agent context", exact: true });
  await agentContext.waitFor();
  const shownContext = await agentContext.innerText();
  check(contextReqs().length === 1 && contextReqs()[0].includes("max_tokens=1500") && contextReqs()[0].includes("task=G-7"), `context request ${contextReqs()}`);
  check(/of 1,500 tokens/.test(shownContext) && [HANDOFF.objective, DECISION, FINDING, REPORT].every((t) => shownContext.includes(t)) && shownContext.includes(`Next action: ${HANDOFF.next_action}`), `context shown: ${shownContext.slice(0, 600)}`);
  check(!PRIVATE.some((p) => shownContext.includes(p)), "a private note reached the context preview");
  await shot(A.page, "desktop-memory-light");
  record("context-preview", { requests_while_typing: 0, requests_on_preview: 1, max_tokens: 1500, private_text: 0 });

  // 11. Canvas: create a shared canvas, edit it with the pointer, save, follow the agent's live edits, export PNG and SVG.
  await section(A.page, "Documents");
  await A.page.getByRole("button", { name: "New", exact: true }).click();
  await A.page.getByRole("list", { name: "New" }).getByRole("button", { name: /^Canvas/ }).click();
  check(await A.page.getByRole("radio", { name: /^Private/ }).isChecked(), "a new canvas starts private");
  await A.page.getByRole("radio", { name: /^Shared/ }).check();
  await A.page.getByLabel("Title", { exact: true }).fill(CANVAS);
  await A.page.getByRole("button", { name: "Create canvas" }).click();
  const editor = A.page.getByRole("region", { name: "Canvas editor" });
  const board = editor.getByRole("group", { name: new RegExp(`^${CANVAS}, `) });
  const canvasState = editor.locator(".canvas-state");
  await editor.getByText("Start your canvas").waitFor();
  await editor.getByRole("button", { name: "Add a sticky note" }).click();
  const inspector = editor.getByRole("complementary", { name: "Selected element" });
  const text = inspector.getByRole("textbox", { name: "Text" });
  const inline = editor.getByRole("textbox", { name: "Edit text" });
  check(await inline.evaluate((e) => e === document.activeElement), "a new sticky opens its text on the board");
  await A.page.keyboard.type("Check G-7 drift");
  await shot(A.page, "desktop-canvas-inline");
  await editor.getByRole("button", { name: "Add shape" }).click();
  await text.fill("Quote");
  const sticky = editor.getByRole("button", { name: "Sticky note: Check G-7 drift" });
  const shape = editor.getByRole("button", { name: "Shape: Quote" });
  const b0 = await shape.boundingBox();
  const [cx, cy] = [b0.x + b0.width / 2, b0.y + b0.height / 2];
  await A.page.mouse.move(cx, cy);
  await A.page.mouse.down();
  await A.page.mouse.move(cx + 260, cy + 64, { steps: 10 }); // clear of the lines it would snap to
  await A.page.mouse.up();
  const b1 = await shape.boundingBox();
  const moved = (b) => [Math.round(b.x - b0.x), Math.round(b.y - b0.y)];
  check(Math.abs(moved(b1)[0] - 260) <= 2 && Math.abs(moved(b1)[1] - 64) <= 2, `pointer drag ${moved(b1)}`);
  await editor.getByRole("button", { name: "Undo", exact: true }).click();
  check(moved(await shape.boundingBox()).join() === "0,0", "undo puts the shape back");
  await editor.getByRole("button", { name: "Redo", exact: true }).click();
  check(moved(await shape.boundingBox()).join() === moved(b1).join(), "redo moves it again");
  await shape.dblclick();
  check((await inline.inputValue()) === "Quote" && (await inline.evaluate((e) => e === document.activeElement)), "a double click writes on the element");
  await A.page.keyboard.press("Escape");
  await inline.waitFor({ state: "detached" });
  // The real clipboard, an area selection, alignment and a snapped drag; all undone before going on.
  const count = async (n, what) => check((await board.getAttribute("aria-label")) === `${CANVAS}, ${n} elements`, `${what}: ${await board.getAttribute("aria-label")}`);
  await A.page.keyboard.press("Control+c");
  await A.page.keyboard.press("Control+v");
  await count(3, "copy and paste");
  await A.page.keyboard.press("Control+d");
  await count(4, "duplicate");
  await A.page.keyboard.press("Control+x");
  await count(3, "cut");
  await editor.getByRole("button", { name: "Fit to content" }).click();
  const area = await board.boundingBox();
  await A.page.keyboard.down("Shift");
  await A.page.mouse.move(area.x + 4, area.y + area.height - 4);
  await A.page.mouse.down();
  await A.page.mouse.move(area.x + area.width - 300, area.y + 4, { steps: 8 });
  await shot(A.page, "desktop-canvas-area");
  await A.page.mouse.move(area.x + area.width - 4, area.y + 4, { steps: 4 });
  await A.page.mouse.up();
  await A.page.keyboard.up("Shift");
  await inspector.getByRole("heading", { name: "3 elements" }).waitFor();
  await inspector.getByRole("button", { name: "Align top" }).click();
  const tops = await board.locator(".cv-el").evaluateAll((all) => all.map((e) => Math.round(e.getBoundingClientRect().top)));
  check(Math.max(...tops) - Math.min(...tops) <= 1, `aligned tops ${tops}`);
  await shot(A.page, "desktop-canvas-aligned");
  await A.page.mouse.click(area.x + 8, area.y + area.height - 8);
  const s0 = await sticky.boundingBox();
  await A.page.mouse.move(s0.x + 20, s0.y + s0.height - 20);
  await A.page.mouse.down();
  await A.page.mouse.move(s0.x + 20, s0.y + s0.height - 17, { steps: 3 });
  await A.page.mouse.move(s0.x + 20, s0.y + s0.height - 15, { steps: 2 });
  await editor.locator(".cv-guide").first().waitFor({ state: "attached" });
  await shot(A.page, "desktop-canvas-guide");
  await A.page.mouse.up();
  check(Math.abs((await sticky.boundingBox()).y - s0.y) <= 1, "the drag snapped back in line");
  const undo = editor.getByRole("button", { name: "Undo", exact: true });
  for (let i = 0; i < 20 && (await board.locator(".cv-el").count()) !== 2; i++) await undo.click();
  await count(2, "undone");
  check((await sticky.count()) === 1 && (await shape.count()) === 1, "the first two elements are left");
  await editor.getByRole("button", { name: "Fit to content" }).click();
  record("canvas-arrange", { inline_text: true, clipboard: "copy, cut, paste, duplicate", area: 3, aligned: true, snapped: true });
  await sticky.click();
  await shape.click({ modifiers: ["Shift"] });
  await editor.getByRole("button", { name: "Connect", exact: true }).click();
  await editor.getByRole("button", { name: /^Connector from sticky note “Check G-7 drift” to shape “Quote”/ }).waitFor();
  check((await board.getAttribute("aria-label")) === `${CANVAS}, 3 elements` && (await canvasState.innerText()) === "Unsaved changes", "three elements, unsaved");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await canvasState.filter({ hasText: "Saved as r2." }).waitFor();
  const canvasId = (await owner("GET", `/projects/${PROJECT}/objects`)).objects.find((x) => x.title === CANVAS).object_id;
  let els = (await owner("GET", `/projects/${PROJECT}/objects/${canvasId}/canvas`)).canvas.elements;
  const [sEl, shEl, arrow] = ["sticky", "shape", "arrow"].map((k) => els.find((e) => e.kind === k));
  check(els.length === 3 && sEl.text === "Check G-7 drift" && shEl.text === "Quote" && arrow.from === sEl.id && arrow.to === shEl.id, `saved canvas ${JSON.stringify(els.map((e) => e.kind))}`);
  record("canvas-edit", { created: "shared, private by default", pointer_drag_px: moved(b1), undo_redo: true, connector: true, saved_revision: 2 });

  // The agent edits the same canvas over MCP: the clean editor follows at once; a dirty one keeps its draft and asks.
  const canvasRead = await mcp.ok("execute", { name: "canvases.read", arguments: { project: PROJECT, object_id: canvasId } });
  check(canvasRead.revision === 2, `agent reads r${canvasRead.revision}`);
  const agentText = (id, text, y) => ({ id, kind: "text", x: sEl.x, y, width: 240, height: 60, text });
  await mcp.ok("execute", { name: "canvases.apply", arguments: { project: PROJECT, object_id: canvasId, expected_revision: 2, upsert: [agentText("agent-note", "Added by agent", sEl.y - 120)], idempotency_key: "e2e-canvas-1" } });
  await canvasState.filter({ hasText: "Updated to r3, saved by Client A." }).waitFor();
  check((await board.getAttribute("aria-label")) === `${CANVAS}, 4 elements`, "agent element shown live");
  await editor.getByRole("button", { name: "Add text", exact: true }).click();
  await text.fill("Owner draft");
  await mcp.ok("execute", { name: "canvases.apply", arguments: { project: PROJECT, object_id: canvasId, expected_revision: 3, upsert: [agentText("agent-2", "Second agent note", sEl.y + 220)], idempotency_key: "e2e-canvas-2" } });
  const clash = editor.getByRole("alert").filter({ hasText: "r4 was saved by Client A while you edited r3. Your draft is kept." });
  await clash.waitFor();
  check(await editor.getByRole("button", { name: "Save", exact: true }).isDisabled(), "save waits for a choice");
  await clash.getByRole("button", { name: "Apply my changes to r4" }).click();
  await editor.getByText("Your changes now apply on top of r4. Review them, then save.").waitFor();
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await canvasState.filter({ hasText: "Saved as r5." }).waitFor();
  els = (await owner("GET", `/projects/${PROJECT}/objects/${canvasId}/canvas`)).canvas.elements;
  check(els.length === 6 && ["Added by agent", "Second agent note", "Owner draft", "Check G-7 drift"].every((t) => els.some((e) => e.text === t)), `merged canvas ${els.map((e) => e.text)}`);
  await overflow(A.page, "desktop canvas editor");
  await shot(A.page, "desktop-canvas-editor");
  record("canvas-live", { agent_r3_followed: true, dirty_conflict_r4: "kept draft, applied on top", saved: 5, elements: els.length });

  // Exports: a PNG that decodes and an SVG without scripts, IDs or editor chrome, both named after the canvas.
  const exportAs = (label) => download(A.page, async () => {
    await editor.getByRole("button", { name: "Export", exact: true }).click();
    await editor.getByRole("menuitem", { name: label }).click();
  });
  const pngFile = await exportAs("PNG image");
  const svgFile = await exportAs("SVG image");
  const PNG_SIG = "89504e470d0a1a0a";
  const [pw0, ph0] = [pngFile.bytes.readUInt32BE(16), pngFile.bytes.readUInt32BE(20)];
  check(pngFile.name === "berth-14-evidence-map.png" && pngFile.bytes.subarray(0, 8).toString("hex") === PNG_SIG && pngFile.bytes.subarray(12, 16).toString() === "IHDR" && pw0 > 200 && ph0 > 200, `png ${pngFile.name} ${pw0}x${ph0}`);
  const decoded = await A.page.evaluate(async (b64) => {
    const bmp = await createImageBitmap(new Blob([Uint8Array.from(atob(b64), (c) => c.charCodeAt(0))], { type: "image/png" }));
    return [bmp.width, bmp.height];
  }, pngFile.bytes.toString("base64"));
  check(decoded[0] === pw0 && decoded[1] === ph0, `png decodes ${decoded}`);
  const svg = svgFile.bytes.toString();
  const parsed = await A.page.evaluate((t) => {
    const d = new DOMParser().parseFromString(t, "image/svg+xml");
    return { error: !!d.querySelector("parsererror"), root: d.documentElement.localName, texts: [...d.querySelectorAll("text")].map((x) => x.textContent) };
  }, svg);
  check(svgFile.name === "berth-14-evidence-map.svg" && !parsed.error && parsed.root === "svg" && ["Check G-7 drift", "Added by agent", "Owner draft"].every((t) => parsed.texts.join(" ").includes(t)), `svg ${JSON.stringify(parsed).slice(0, 200)}`);
  check(!/<script|data-id|cv-ui|aria-|tabindex|on[a-z]+=/.test(svg) && !svg.replace(/http:\/\/www\.w3\.org\/[\w/]+/g, "").includes("http"), "svg is static and self-contained");
  record("canvas-export", { png: { name: pngFile.name, width: pw0, height: ph0, decodes: true }, svg: { name: svgFile.name, bytes: svgFile.bytes.length, texts: parsed.texts.length, scripts: 0, external_urls: 0 } });

  // Done shows the read-only canvas and its text; Documents lists it as a Canvas.
  await editor.getByRole("button", { name: "Done", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: CANVAS }).waitFor();
  await A.page.getByText("Text version").click();
  await A.page.waitForTimeout(350);
  const canvasText = await A.page.getByRole("region", { name: "Canvas text" }).innerText();
  check(canvasText.includes("Check G-7 drift") && canvasText.includes("Second agent note"), "canvas text shown");
  await A.page.getByRole("toolbar", { name: "Canvas tools" }).getByRole("button", { name: "Fit to content" }).waitFor();
  check((await A.page.getByRole("toolbar", { name: "Canvas tools" }).getByRole("button", { name: "Add text" }).count()) === 0, "read-only view has no edit tools");
  await back(A.page);
  check((await rowOf(A.page, CANVAS).locator(".tag").innerText()) === "Canvas", "Canvas tag");

  // 12. The header's search: Ctrl+K, titles filtered in the page and only the text looked up here, Escape returns focus;
  // commands and Recent.
  const searchBox = A.page.getByRole("button", { name: "Search and commands" });
  await searchBox.focus();
  let { dialog, field } = await palette(A.page);
  check(await A.page.locator("main").evaluate((m) => m.inert), "the workspace is inert behind the palette");
  await dialog.getByRole("option").first().waitFor();
  await A.page.waitForTimeout(300);
  const loads = A.api.length;
  await field.pressSequentially("ferry");
  await dialog.getByRole("option").filter({ hasText: NOTE.title }).filter({ hasText: "Private note" }).waitFor();
  await field.fill("");
  await field.pressSequentially("gauge");
  await dialog.getByRole("option").filter({ hasText: REPORT }).waitFor();
  await A.page.waitForTimeout(400);
  check(A.api.slice(loads).every((r) => r.startsWith(`GET /api/v1/projects/`) && r.includes("/search?") && r.endsWith("&limit=8")), `typing in the palette sent ${A.api.slice(loads)}`);
  await overflow(A.page, "desktop palette");
  await shot(A.page, "desktop-palette");
  await field.press("Escape");
  check((await dialog.count()) === 0 && (await focused(A.page)) === "Search and commands", `Escape closes and refocuses the search button, focus on ${await focused(A.page)}`);
  ({ dialog } = await palette(A.page));
  await A.page.keyboard.press("Control+K");
  check((await dialog.count()) === 0, "Ctrl+K closes it again");
  ({ dialog, field } = await palette(A.page));
  await field.pressSequentially(CANVAS);
  await field.press("Enter");
  await A.page.getByRole("heading", { level: 1, name: CANVAS }).waitFor();
  ({ dialog, field } = await palette(A.page));
  const recentFirst = dialog.getByRole("option").first();
  await dialog.locator('[role="option"][data-group="Recent"]').first().waitFor(); // once the titles have loaded
  check((await recentFirst.getAttribute("data-group")) === "Recent" && (await recentFirst.innerText()).includes(CANVAS), "Recent lists the canvas first");
  await field.pressSequentially("Settings: Account");
  await field.press("Enter");
  await A.page.getByText("Signed in as Owner").waitFor();
  check(path(A.page) === "/settings/account", `palette command address ${path(A.page)}`);
  // A private canvas from the palette's New canvas command: the agent never sees it.
  ({ dialog, field } = await palette(A.page));
  await field.pressSequentially("New canvas");
  await field.press("Enter");
  check(await A.page.getByRole("radio", { name: /^Private/ }).isChecked(), "palette canvas starts private");
  await A.page.getByLabel("Title", { exact: true }).fill(SKETCH);
  await A.page.getByRole("button", { name: "Create canvas" }).click();
  await editor.getByRole("button", { name: "Add a sticky note" }).click();
  await text.fill("Gate code sketch");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await canvasState.filter({ hasText: "Saved as r2." }).waitFor();
  await editor.getByRole("button", { name: "Done", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: SKETCH }).waitFor();
  const agentCanvases = JSON.stringify(await mcp.ok("execute", { name: "canvases.list", arguments: { project: PROJECT } }));
  check(agentCanvases.includes(canvasId) && !agentCanvases.includes("berth sketch"), "the agent lists only the shared canvas");
  check((await mcp.ok("search", { project: PROJECT, query: "Gate code sketch" })).results.length === 0, "private canvas text searchable by the agent");
  await back(A.page);
  record("palette", { shortcut: "Ctrl+K", requests_while_typing: 0, escape_refocus: true, toggle: true, open_entry: true, recent: true, command: "Settings: Account", private_canvas_hidden_from_agent: true });

  // 13. Artifacts: upload a file through the visible button, open it, filter the list and switch to the gallery.
  await section(A.page, "Artifacts");
  await A.page.getByText("No artifacts yet. Upload a file or let an agent publish one over MCP.").waitFor();
  const [chooser] = await Promise.all([A.page.waitForEvent("filechooser"), A.page.getByRole("button", { name: "Upload file" }).click()]);
  await chooser.setFiles({ name: "berth-map.png", mimeType: "image/png", buffer: pngFile.bytes });
  await A.page.getByText("Uploaded berth-map.png as r1.").waitFor();
  await A.page.getByRole("button", { name: "Open", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: "berth-map.png" }).waitFor();
  await A.page.getByRole("img", { name: "Preview of berth-map.png, revision 1" }).waitFor();
  check(/^\/p\/harbor-survey\/artifacts\/artifact\/[\w-]+$/.test(path(A.page)), `artifact address ${path(A.page)}`);
  // Without an artifact origin this server offers no links, and says so.
  await A.page.getByText("Temporary links").click();
  await A.page.getByRole("button", { name: "Preview link" }).click();
  await A.page.getByText("Links are not enabled on this server: it has no artifact origin configured.").waitFor();
  await back(A.page);
  const artFilter = A.page.getByRole("group", { name: "Filter artifacts" });
  await artFilter.getByRole("searchbox", { name: "Filter by name or type" }).fill("zzz");
  await A.page.getByText("No artifacts match these filters.").waitFor();
  await artFilter.getByRole("button", { name: "Clear filters" }).click();
  await artFilter.getByRole("combobox", { name: "Kind" }).selectOption("image");
  await A.page.getByText("1 file of 1").waitFor();
  await artFilter.getByRole("combobox", { name: "Kind" }).selectOption("pdf");
  await A.page.getByText("0 files of 1").waitFor();
  await artFilter.getByRole("button", { name: "Clear filters" }).click();
  await artFilter.getByRole("button", { name: "Gallery" }).click();
  await artFilter.getByRole("button", { name: "Gallery", pressed: true }).waitFor();
  check((await artFilter.getByRole("button", { name: "Gallery" }).getAttribute("aria-pressed")) === "true", "gallery layout");
  await A.page.locator(".gallery .card .thumb img").waitFor();
  await shot(A.page, "desktop-artifacts-light");
  record("artifacts-ui", { uploaded: "berth-map.png r1 via file chooser", preview: "verified image", links_without_origin: "explained", filters: ["text", "kind"], gallery_thumbnail: true });

  // 14. B deletes the decision through the UI; A sees it live in Activity; MCP context no longer lists it.
  await section(A.page, "Activity");
  await A.page.locator(".project section h2.day").first().waitFor();
  await section(B.page, "Memory");
  await open(B.page, DECISION);
  await B.page.getByRole("button", { name: "Delete…" }).filter({ visible: true }).click();
  await B.page.getByRole("alertdialog", { name: `Move ${DECISION} to the trash?` }).getByRole("button", { name: "Move to trash" }).click();
  await B.page.getByText(`Moved ${DECISION} to the trash.`).waitFor();
  // Current lists drop the deleted entry; Activity keeps it, and opening it from there leads back to Activity.
  const removedRow = rowOf(A.page, DECISION).filter({ hasText: "Deleted" });
  await removedRow.waitFor();
  await removedRow.locator("button.doc-title").click();
  await A.page.getByRole("heading", { level: 1, name: DECISION }).waitFor();
  await A.page.getByText("This entry is in the trash.").waitFor();
  check((await A.page.getByRole("button", { name: /^Edit / }).count()) === 0, "a deleted entry is not editable");
  check((await A.page.locator(".back button:visible").innerText()) === "Activity", "Back is named after Activity");
  await back(A.page);
  check((await sections(A.page).getByRole("button", { name: "Activity" }).getAttribute("aria-current")) === "page", "back returns to Activity");
  check(await A.page.evaluate(() => document.activeElement?.classList.contains("doc-title")), "focus returns to the row");
  // Activity filters run locally on what is listed.
  const actFilter = A.page.getByRole("group", { name: "Filter activity" });
  const allChanges = (await owner("GET", `/projects/${PROJECT}/history`)).changes.length + 1; // plus the artifact
  await actFilter.getByRole("combobox", { name: "Operation" }).selectOption("Deleted");
  await A.page.getByText(`1 change of ${allChanges}`).waitFor();
  check((await rows(A.page).count()) === 1 && (await rows(A.page).first().locator("button.doc-title").innerText()) === DECISION, "operation filter");
  await actFilter.getByRole("button", { name: "Clear filters" }).click();
  await actFilter.getByRole("combobox", { name: "Section" }).selectOption("artifacts");
  await A.page.getByText(`1 change of ${allChanges}`).waitFor();
  await actFilter.getByRole("combobox", { name: "Section" }).selectOption("");
  await actFilter.getByRole("combobox", { name: "Author" }).selectOption("Client A");
  const byAgent = (await owner("GET", `/projects/${PROJECT}/history`)).changes.filter((c) => c.author.name === "Client A").length;
  await A.page.getByText(`${byAgent} changes of ${allChanges}`).waitFor();
  await actFilter.getByRole("combobox", { name: "Date" }).selectOption("day");
  await A.page.getByText(`${byAgent} changes of ${allChanges}`).waitFor();
  await actFilter.getByRole("button", { name: "Clear filters" }).click();
  await shot(A.page, "desktop-activity-light");
  await section(A.page, "Memory");
  await A.page.getByRole("region", { name: "Decisions" }).getByText(/^Choices that were made and why/).waitFor();
  check((await item(A.page, DECISION).count()) === 0 && (await item(A.page, FINDING).count()) === 1, "deleted entry left Memory");
  const ctx = await mcp.ok("context", { project: PROJECT, max_tokens: 2000 });
  check(!ctx.decisions?.some((d) => d.title === DECISION), "decision gone from context");
  check(ctx.findings.some((f) => f.title === FINDING && f.author === "Client A"), "finding unchanged");
  check(ctx.handoffs.some((h) => h.title === HANDOFF.objective && h.fields.next_action === HANDOFF.next_action), "handoff unchanged");
  const decRevs = (await owner("GET", `/projects/${PROJECT}/objects/${decision.id}/revisions`)).revisions;
  check(decRevs.length === 2 && decRevs[0].author.name === "Client A" && decRevs[1].action === "delete" && decRevs[1].author.kind === "owner", "deletion history");
  record("delete", { via: "B UI", seen_live_by_A: "Activity", activity_filters: ["Operation", "Section", "Author", "Date"], context_decisions: ctx.decisions?.length ?? 0, tokens: ctx.tokens, truncated: ctx.truncated, history: decRevs.map((r) => `${r.revision}:${r.action}:${r.author.name}`) });

  // 14a. Media in a private note: a drop and a paste only stage files; nothing is uploaded until the owner confirms that
  // every client of the project can read them, which a private note also asks to acknowledge. Synthetic bytes: the real
  // PNG exported above, a playable 0.1 s WAV, and MP3 and MP4 headers. Uploads are pinned by digest; the sample's short
  // attachments/<name> form shows the earlier upload; an external image never loads. Discarding a draft keeps its upload.
  {
  const MEDIA_NOTE = "Private: berth media log";
  const wav = (() => {
    const n = 800, b = Buffer.alloc(44 + n);
    b.write("RIFF", 0); b.writeUInt32LE(36 + n, 4); b.write("WAVEfmt ", 8); b.writeUInt32LE(16, 16); b.writeUInt16LE(1, 20); b.writeUInt16LE(1, 22);
    b.writeUInt32LE(8000, 24); b.writeUInt32LE(8000, 28); b.writeUInt16LE(1, 32); b.writeUInt16LE(8, 34); b.write("data", 36); b.writeUInt32LE(n, 40);
    for (let i = 0; i < n; i++) b[44 + i] = 128 + Math.round(60 * Math.sin(i / 3));
    return b;
  })();
  const mp3 = Buffer.from("ID3\x04\x00\x00\x00\x00\x00\x00synthetic", "latin1");
  const mp4 = Buffer.from("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\x00\x00\x08free", "latin1");
  const uploads = () => A.api.filter((r) => /^POST \/api\/v1\/projects\/[^/]+\/artifacts\?/.test(r)).length;
  const uploaded0 = uploads();
  await section(A.page, "Documents");
  await A.page.getByRole("button", { name: "New", exact: true }).click();
  await A.page.getByRole("list", { name: "New" }).getByRole("button", { name: /^Note/ }).click();
  check(await A.page.getByRole("radio", { name: /^Private/ }).isChecked(), "media note starts private");
  await A.page.locator("#editor-title").fill(MEDIA_NOTE);
  const body = A.page.locator("#editor-body");
  await body.fill("Survey media\n\n![gauge photo](attachments/berth-map.png)\n\n![remote](https://example.com/remote.png)");
  const give = (kind, files) => body.evaluate((el, [kind, files]) => {
    const dt = new DataTransfer();
    for (const f of files) dt.items.add(new File([Uint8Array.from(atob(f.b64), (c) => c.charCodeAt(0))], f.name, { type: f.type }));
    el.focus();
    el.setSelectionRange(el.value.length, el.value.length);
    const e = kind === "paste" ? new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }) : new DragEvent("drop", { dataTransfer: dt, bubbles: true, cancelable: true });
    el.dispatchEvent(e);
    return e.defaultPrevented;
  }, [kind, files.map(([name, type, bytes]) => ({ name, type, b64: bytes.toString("base64") }))]);
  const consent = A.page.getByRole("region", { name: `Upload to ${TITLE}?` });
  check(await give("drop", [["dropped.png", "image/png", pngFile.bytes]]), "the browser does not handle the drop");
  await consent.waitFor();
  check((await consent.innerText()).includes("This note is private, but its attachments will not be") && (await consent.innerText()).includes("stay in the project even if you discard this draft"), "consent discloses sharing and persistence");
  check(await consent.getByRole("button", { name: "Upload and insert" }).isDisabled(), "a private note needs the acknowledgement");
  await consent.getByRole("button", { name: "Cancel" }).click();
  check(uploads() === uploaded0 && !(await body.inputValue()).includes("dropped"), "a cancelled drop uploads and inserts nothing");
  check(await give("paste", [["tone.wav", "audio/wav", wav]]), "the browser does not paste the file");
  await consent.waitFor();
  check(uploads() === uploaded0, "a paste uploads nothing uploaded0 consent");
  await consent.getByRole("checkbox", { name: `Share these files with every client of ${TITLE}` }).check();
  await consent.getByRole("button", { name: "Upload and insert" }).click();
  await A.page.getByText(`Uploaded 1 file to the artifacts of ${TITLE} and inserted its link.`).waitFor();
  const [chooser2] = await Promise.all([A.page.waitForEvent("filechooser"), A.page.getByRole("toolbar", { name: "Formatting" }).getByRole("button", { name: "Attach files" }).click()]);
  await chooser2.setFiles([{ name: "gauge.png", mimeType: "image/png", buffer: pngFile.bytes }, { name: "tone.mp3", mimeType: "audio/mpeg", buffer: mp3 }, { name: "dawn.mp4", mimeType: "video/mp4", buffer: mp4 }]);
  await consent.waitFor();
  check(uploads() === uploaded0 + 1, "chosen files wait for consent");
  await consent.getByRole("checkbox").check();
  await consent.getByRole("button", { name: "Upload 3 and insert" }).click();
  await A.page.getByText(`Uploaded 3 files to the artifacts of ${TITLE} and inserted their links.`).waitFor();
  const text = await body.inputValue();
  for (const [name, bytes] of [["tone.wav", wav], ["gauge.png", pngFile.bytes], ["tone.mp3", mp3], ["dawn.mp4", mp4]])
    check(text.includes(`](attachments/${sha256(bytes)}/${name})`), `pinned link for ${name}: ${text.slice(-400)}`);
  check(uploads() === uploaded0 + 4, "one upload per confirmed file");

  // Preview and Read show the project's media from verified bytes, with controls, never playing on their own.
  const mediaIn = (root) => root.evaluate((r) => ({
    img: [...r.querySelectorAll("img")].map((i) => [i.alt, i.src.slice(0, 15), i.naturalWidth > 0]),
    av: [...r.querySelectorAll("audio, video")].map((m) => [m.tagName.toLowerCase(), m.src.slice(0, 5), m.controls, m.autoplay, m.paused]),
    placeholder: r.textContent.includes("[image: remote, not loaded]"),
  }));
  await A.page.getByRole("button", { name: "Preview", exact: true }).click();
  const previewRegion = A.page.getByRole("region", { name: "Preview" });
  await A.page.waitForFunction(() => document.querySelectorAll('[aria-label="Preview"] img, [aria-label="Preview"] audio, [aria-label="Preview"] video').length === 5);
  const inPreview = await mediaIn(previewRegion);
  await A.page.getByRole("button", { name: "Preview", exact: true }).click();
  await A.page.getByRole("button", { name: "Create note" }).click();
  await saved(A.page, MEDIA_NOTE, 1);
  const article = A.page.locator('article[aria-label="Body"]:visible');
  await A.page.waitForFunction(() => [...document.querySelectorAll('article[aria-label="Body"]')].some((a) => a.checkVisibility() && a.querySelectorAll("img, audio, video").length === 5));
  // The real WAV loads its metadata through a blob: URL, which the page's media-src allows.
  const wavDuration = await article.locator("audio").first().evaluate((a) => (a.readyState >= 1 ? a.duration : new Promise((ok) => a.addEventListener("loadedmetadata", () => ok(a.duration), { once: true }))));
  const inRead = await mediaIn(article);
  for (const m of [inPreview, inRead]) {
    check(m.placeholder && m.img.length === 2 && m.img.every(([, src, drawn]) => src.startsWith("data:image/png") && drawn), `images ${JSON.stringify(m.img)}`);
    check(JSON.stringify(m.av.map(([t, src, controls, autoplay, paused]) => [t, src, controls, autoplay, paused])) === JSON.stringify([["audio", "blob:", true, false, true], ["audio", "blob:", true, false, true], ["video", "blob:", true, false, true]]), `audio and video ${JSON.stringify(m.av)}`);
  }
  check(Math.abs(wavDuration - 0.1) < 0.01, `wav duration ${wavDuration}`);
  check(!blocked.some((u) => u.includes("example.com")), "the external image was never requested");

  // The note stays private; its attachments are artifacts the project's client can list, as disclosed.
  const noteListed = (await mcp.ok("execute", { name: "objects.list", arguments: { project: PROJECT } })).objects.some((o) => o.title === MEDIA_NOTE);
  const listedFiles = (await mcp.ok("execute", { name: "artifacts.list", arguments: { project: PROJECT } })).artifacts.map((a) => a.filename);
  check(!noteListed && ["tone.wav", "gauge.png", "tone.mp3", "dawn.mp4"].every((f) => listedFiles.includes(f)), `client view ${noteListed} ${listedFiles}`);

  // An upload made in a draft that is then discarded stays in the project, as the consent said.
  await A.page.getByRole("button", { name: "Edit note" }).click();
  await give("drop", [["late.mp3", "audio/mpeg", mp3]]);
  await consent.getByRole("checkbox").check();
  await consent.getByRole("button", { name: "Upload and insert" }).click();
  await A.page.getByText(/Uploaded 1 file to the artifacts/).waitFor();
  A.page.once("dialog", (d) => d.accept());
  await A.page.getByRole("button", { name: "Discard draft" }).click();
  await A.page.getByRole("heading", { level: 1, name: MEDIA_NOTE }).waitFor();
  const kept = (await owner("GET", `/projects/${PROJECT}/artifacts`)).artifacts.some((a) => a.filename === "late.mp3");
  check(kept && uploads() === uploaded0 + 5, "the discarded draft's upload stays in the project");
  await back(A.page);
  record("markdown-media", { staged_before_consent: ["drop", "paste", "file chooser"], cancelled_uploads: 0, private_ack_required: true, uploads: uploads() - uploaded0, links: "attachments/<sha256>/<name>", short_form: "attachments/berth-map.png", preview_and_read: { images: 2, audio: 2, video: 1, autoplay: 0, media_src: "blob:" }, wav_duration_s: wavDuration, external_image_loaded: false, note_listed_to_client: false, attachments_listed_to_client: true, discarded_draft_upload_kept: kept });

  // Layers and connector ends, then an image dropped where it should land; a new revision keeps all three.
  await section(A.page, "Documents");
  await open(A.page, CANVAS);
  await A.page.getByRole("button", { name: "Edit canvas" }).click();
  await editor.getByRole("button", { name: "Fit to content" }).click();
  await sticky.click();
  await inspector.getByRole("button", { name: "Bring to front" }).click();
  await editor.getByRole("button", { name: /^Connector from/ }).focus();
  await inspector.getByRole("combobox", { name: "Start" }).selectOption("Bottom");
  await inspector.getByRole("combobox", { name: "End" }).selectOption("Bottom");
  await inspector.getByRole("checkbox", { name: "Arrowhead at the start" }).check();
  await shot(A.page, "desktop-canvas-connector");
  const target = await board.boundingBox();
  const dropAt = { x: Math.round(target.x + 120), y: Math.round(target.y + target.height - 120) };
  const taken0 = await editor.locator(".board-stage").evaluate((el, [b64, at]) => {
    const dt = new DataTransfer();
    dt.items.add(new File([Uint8Array.from(atob(b64), (c) => c.charCodeAt(0))], "dropped-map.png", { type: "image/png" }));
    const e = new DragEvent("drop", { dataTransfer: dt, bubbles: true, cancelable: true, clientX: at.x, clientY: at.y });
    el.dispatchEvent(e);
    return e.defaultPrevented;
  }, [pngFile.bytes.toString("base64"), dropAt]);
  check(taken0, "the browser does not handle the drop on the canvas");
  const place = editor.getByRole("region", { name: `Upload to ${TITLE}?` });
  await place.waitFor();
  await shot(A.page, "desktop-canvas-upload");
  await place.getByRole("button", { name: "Upload and place" }).click();
  const placed = editor.getByRole("button", { name: "Image: dropped-map.png" });
  await placed.locator("image").waitFor();
  const pb = await placed.locator("image").boundingBox();
  check(Math.abs(pb.x + pb.width / 2 - dropAt.x) < 3 && Math.abs(pb.y + pb.height / 2 - dropAt.y) < 3, `the image lands where it was dropped ${JSON.stringify([pb, dropAt])}`);
  check(Math.abs(pb.width / pb.height - pngFile.bytes.readUInt32BE(16) / pngFile.bytes.readUInt32BE(20)) < 0.05, "the image keeps its proportions");
  await editor.getByRole("button", { name: "Save", exact: true }).click();
  await canvasState.filter({ hasText: "Saved as r6." }).waitFor();
  els = (await owner("GET", `/projects/${PROJECT}/objects/${canvasId}/canvas`)).canvas.elements;
  const link = els.find((e) => e.kind === "arrow");
  check(els.at(-2).id === sEl.id && els.at(-1).kind === "image", `order ${els.map((e) => e.id)}`);
  check(link.from_side === "bottom" && link.to_side === "bottom" && link.from_end === "arrow" && !link.to_end, `connector ${JSON.stringify(link)}`);
  record("canvas-layers", { front: true, connector_sides: true, image_dropped: true, saved: 6 });
  await editor.getByRole("button", { name: "Done", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: CANVAS }).waitFor();
  await back(A.page);

  }

  // 14b. Global memory: the owner writes it in the UI; the client reads it over MCP only while its access
  // includes it, and never sees a removed entry.
  const GLOBAL = { title: "Gauge replacements need two quotes", body: "Applies to **every** harbor project." };
  await nav(A.page).getByRole("link", { name: "Global" }).click();
  await A.page.getByRole("heading", { level: 1, name: "Global" }).waitFor();
  await A.page.getByRole("button", { name: "New", exact: true }).click();
  await A.page.getByRole("list", { name: "New" }).getByRole("button", { name: /^Decision/ }).click();
  const gform = A.page.getByRole("form", { name: "New global decision" });
  await gform.getByLabel("Title").fill(GLOBAL.title);
  await gform.getByLabel("Body").fill(GLOBAL.body);
  await gform.getByRole("button", { name: "Preview" }).click();
  await gform.locator("strong", { hasText: "every" }).waitFor();
  await gform.getByRole("button", { name: "Create decision" }).click();
  await A.page.getByRole("heading", { level: 1, name: GLOBAL.title }).waitFor();
  const globalId = decodeURIComponent(path(A.page).split("/")[2]);
  const denied = await mcp.call("execute", { name: "global.list", arguments: {} });
  check(denied.isError && /given this client no access to global memory/.test(denied.text), `global.list without grant: ${denied.text.slice(0, 120)}`);
  await A.page.getByRole("button", { name: "Global", exact: true }).click(); // the entry's way back to the list
  await A.page.getByRole("link", { name: "Manage access" }).click();
  await access.selectOption("read");
  await A.page.getByText(/^Access of Client A \(ID .*\) is now “Read only”\.$/).waitFor();
  const granted = await mcp.ok("execute", { name: "global.list", arguments: {} });
  const gread = await mcp.ok("execute", { name: "global.read", arguments: { entry_id: globalId } });
  check(granted.entries?.some((e) => e.entry_id === globalId) && gread.body === GLOBAL.body && gread.revision === 1, "client reads global memory");
  const refusedWrite = await mcp.call("execute", { name: "findings.record", arguments: { project: PROJECT, title: "Refused" } });
  check(refusedWrite.isError && /read-only access/.test(refusedWrite.text), "a read-only client writes nothing");
  await shot(A.page, "desktop-global-access");
  // Deletion is confirmed in the UI and hides the entry from the client at once; Undo brings it back.
  await nav(A.page).getByRole("link", { name: "Global" }).click();
  await A.page.getByRole("link", { name: new RegExp(GLOBAL.title) }).click();
  await A.page.getByRole("heading", { level: 1, name: GLOBAL.title }).waitFor();
  await A.page.getByRole("button", { name: "Delete…" }).filter({ visible: true }).click();
  await A.page.getByRole("alertdialog").getByRole("button", { name: "Move to trash" }).click();
  await A.page.getByText(`Moved ${GLOBAL.title} to the trash.`).waitFor();
  const undoToast = A.page.getByRole("button", { name: "Undo", exact: true });
  const hidden = await mcp.call("execute", { name: "global.read", arguments: { entry_id: globalId } });
  check(hidden.isError && /not_found/.test(hidden.text), "deleted global entry hidden from client");
  await undoToast.click();
  await A.page.getByText(`Restored ${GLOBAL.title}.`).waitFor();
  await A.page.getByRole("link", { name: new RegExp(GLOBAL.title) }).click();
  await A.page.getByRole("heading", { level: 1, name: GLOBAL.title }).waitFor();
  await openHistory(A.page);
  await A.page.getByRole("list", { name: "Revisions" }).getByRole("link", { name: /r2 deleted/ }).waitFor();
  check(!(await mcp.call("execute", { name: "global.read", arguments: { entry_id: globalId } })).isError, "restored global entry readable");
  await settings(A.page, "Account");
  await access.selectOption("projects");
  await A.page.getByText(/^Access of Client A \(ID .*\) is now “Read and write, without Global”\.$/).waitFor();
  const revokedRead = await mcp.call("execute", { name: "global.read", arguments: { entry_id: globalId } });
  check(revokedRead.isError && /no access to global memory/.test(revokedRead.text), "an access change applies to the next call");
  const projectStill = await mcp.call("execute", { name: "projects.list" });
  check(!projectStill.isError, "projects stay readable without Global");
  for (let i = 0; i < 50 && !(B.frames.changes.includes("global") && B.frames.changes.includes("clients")); i++) await new Promise((r) => setTimeout(r, 100));
  check(B.frames.changes.includes("global") && B.frames.changes.includes("clients"), "global notices reach other owner views");
  record("global-memory", { via: "A UI", mcp_without_global: "forbidden", mcp_read_only: granted.entries.length, deleted_entry: "not_found", read_only_write: "forbidden", notices_B: ["global", "clients"] });
  await toProject(A.page);
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();

  // 15. Revoke the client through Settings > Account; its next MCP call and a fresh initialize are refused.
  await settings(A.page, "Account");
  await A.page.getByRole("button", { name: "Revoke Client A…" }).click();
  await A.page.getByRole("button", { name: "Revoke Client A", exact: true }).click();
  await A.page.getByText(/^Revoked Client A/).waitFor();
  let after;
  try {
    after = await mcp.call("execute", { name: "projects.list" });
  } catch (e) {
    after = { thrown: e.message };
  }
  check(after.thrown || after.isError, "call after revocation refused");
  const init = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${clientToken}`, "Content-Type": "application/json", Accept: "application/json, text/event-stream" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "e2e", version: "1" } } }),
  });
  check(init.status === 401, `initialize after revocation ${init.status}`);
  const attributed = (await owner("GET", `/projects/${PROJECT}/history`)).changes.filter((c) => c.author.name === "Client A");
  const perObject = (id) => attributed.filter((c) => c.object_id === id).length;
  check(attributed.length === 5 && [finding.id, decision.id, handoff.id].every((id) => perObject(id) === 1) && perObject(canvasId) === 2, "attribution kept");
  record("revoke", { next_call: redact(after.thrown ?? after.text).slice(0, 120), initialize_status: init.status, history_attributed_to_client: attributed.length });

  // 16. Privacy: no MCP response carried the private note or canvas; the owner still finds the note.
  check(!seen.some((t) => [...PRIVATE, "berth sketch", "Gate code sketch"].some((p) => t.includes(p))), "private text reached the client");
  // The header's search looks inside the project while typing, on this server; the whole list comes on request.
  await back(B.page);
  const searches = [];
  B.page.on("request", (r) => r.url().includes("/search?") && searches.push(new URL(r.url()).search));
  const b = await palette(B.page);
  await b.field.pressSequentially("Marisol");
  const inText = b.dialog.getByRole("option").filter({ hasText: NOTE.title });
  await inText.waitFor();
  check((await inText.innerText()).includes("Marisol") && searches.every((q) => q.endsWith("&limit=8")), `text hits while typing ${searches}`);
  await b.dialog.getByRole("option", { name: "Search the text for “Marisol”" }).click();
  await B.page.getByText("1 result for “Marisol”, best first").waitFor();
  await item(B.page, NOTE.title).waitFor();
  check(searches.at(-1) === "?q=Marisol&limit=25" && (await B.page.locator(".project p.snippet mark").first().innerText()) === "Marisol", "results with highlight");
  const sent = searches.length;
  await B.page.getByRole("button", { name: "Clear search" }).click();
  await item(B.page, FINDING).waitFor();
  check(searches.length === sent, "clearing sends nothing");
  record("privacy", { mcp_responses: seen.length, private_found: 0, owner_search_finds_note: true, text_hits_while_typing: true });

  // 17. Desktop and phone layouts with long synthetic content, then themes.
  const LONG = "Sounding notes for berth 14 " + "G7-drift-".repeat(14) + "end";
  const longBody = "## Readings\n\nSensor " + "hourly-reading-".repeat(20) + "end.\n\n```\n" + "tide,".repeat(60) + "\n```\n\n- Item one\n- Item two\n";
  await owner("POST", `/projects/${PROJECT}/objects`, { type: "document", title: LONG, body: longBody }, 201);
  await back(A.page); // from Settings
  await section(A.page, "Documents");
  await item(A.page, LONG).waitFor();
  const desk = { documents: await overflow(A.page, "desktop documents") };
  await shot(A.page, "desktop-documents-light");
  await open(A.page, REPORT);
  await openHistory(A.page);
  desk.entry = await overflow(A.page, "desktop entry");
  await shot(A.page, "desktop-detail-light");
  await back(A.page);
  await open(A.page, LONG);
  desk.long_entry = await overflow(A.page, "desktop long entry");
  await back(A.page);
  for (const s of ["Memory", "Artifacts", "Activity"]) {
    await section(A.page, s);
    desk[s.toLowerCase()] = await overflow(A.page, `desktop ${s}`);
  }
  await section(A.page, "Documents");
  await switcher.click();
  desk.project_menu = await overflow(A.page, "desktop project menu");
  await A.page.keyboard.press("Escape");
  for (const t of ["Account", "Data", "Search", "Trash"]) {
    await settings(A.page, t);
    desk[`settings_${t.toLowerCase()}`] = await overflow(A.page, `desktop settings ${t}`);
    await shot(A.page, `desktop-settings-${t.toLowerCase()}`);
  }
  await back(A.page);

  // 16b. A Markdown note read and written like a document: the Marknotes showcase (synthetic) with its outline, the
  // safe HTML subset, the formatting bar, Read keeping a draft and Ctrl+S, at desktop and phone width, light and dark.
  const SHOWCASE = "Markdown showcase";
  await owner("POST", `/projects/${PROJECT}/objects`, { type: "document", title: SHOWCASE, body: readFileSync(new URL("./markdown-showcase.md", import.meta.url), "utf8") }, 201);
  await item(A.page, SHOWCASE).waitFor();
  await open(A.page, SHOWCASE);
  const doc = A.page.getByRole("article", { name: "Body" });
  await doc.locator("pre.md-noted .hljs-keyword").first().waitFor(); // highlighting loads on demand
  const reading = await A.page.evaluate(() => {
    const a = [...document.querySelectorAll('article[aria-label="Body"]')].find((e) => e.checkVisibility()); // global memory stays mounted, hidden
    const head = a.closest(".doc").querySelector(".reading");
    const lines = (sel) => [...a.querySelectorAll(`pre.md-noted ${sel}.md-line`)].map((l) => l.textContent.trim());
    return {
      title_font: getComputedStyle(head.querySelector("h1")).fontFamily,
      heading_font: getComputedStyle(a.querySelector("h4")).fontFamily,
      column_px: Math.round(a.getBoundingClientRect().width),
      meta: head.querySelector(".meta").textContent,
      kbd: [...a.querySelectorAll("kbd")].map((k) => k.textContent),
      mark: a.querySelector("p mark")?.textContent,
      details: a.querySelectorAll("details").length,
      links: [...a.querySelectorAll("a")].map((l) => [l.getAttribute("href"), l.target, l.rel].join(" ")),
      text: a.textContent,
      noted: { added: lines("ins"), removed: lines("del"), highlighted: lines("mark") },
      unsafe: a.querySelectorAll("img, video, audio, script, [onclick], iframe:not([sandbox='allow-scripts'])").length,
    };
  });
  check(/^Lora/.test(reading.title_font) && /^Lora/.test(reading.heading_font) && reading.column_px <= 740, `reading type ${JSON.stringify(reading).slice(0, 300)}`);
  check(/\d+ min read/.test(reading.meta) && reading.meta.includes("#demo") && reading.meta.includes("#meta") && !reading.text.includes("tags:"), `meta and front matter ${reading.meta}`);
  check(reading.kbd.join() === "Ctrl,K" && reading.mark === "highlights" && reading.details === 1, `safe HTML subset ${reading.kbd} ${reading.mark} ${reading.details}`);
  check(reading.text.includes("🚀 🎉") && reading.text.includes("“curly quotes”, dashes – and ellipses…"), "emoji and typography");
  check(reading.noted.added.join() === "function sum(a: number, b: number): number {" && reading.noted.removed.length === 1 && reading.noted.highlighted.join() === "return `Hello, ${name}!`;" && !reading.text.includes("[!code"), `code notes ${JSON.stringify(reading.noted)}`);
  check(reading.unsafe === 0 && reading.text.includes('<span onclick="alert(1)">span</span>') && reading.text.includes('<div class="box">A block of HTML</div>'), "unsupported HTML stays text");
  check(reading.links.length === 2 && reading.links.every((l) => l === "https://example.com _blank noopener noreferrer") && reading.text.includes("(https://example.com)"), `web links ${reading.links}`);
  const fold = doc.locator("details");
  await fold.locator("summary").click();
  check((await fold.evaluate((d) => d.open)) && (await fold.locator("strong").innerText()) === "markdown", "the collapsible opens on its Markdown");
  const outline = A.page.getByRole("navigation", { name: "On this page" });
  const [ob, ab] = [await outline.boundingBox(), await doc.boundingBox()];
  check(ob.x >= ab.x + ab.width + 30, `outline beside the column ${JSON.stringify([ob, ab])}`);
  await outline.getByRole("button", { name: "Math", exact: true }).click();
  await A.page.waitForFunction(() => document.activeElement?.textContent === "Math" && document.activeElement.getBoundingClientRect().top < 200);
  const stuck = await outline.boundingBox();
  check(stuck.y > 50 && stuck.y < 150 && (await outline.getByRole("button", { name: "Math", exact: true }).getAttribute("aria-current")) === "location", `outline sticky and current ${stuck.y}`);
  const markdown = { desktop_read: await overflow(A.page, "desktop markdown read") };
  // Both diagrams report a drawn height from their sandboxed frames before the screenshot.
  await A.page.waitForFunction(() => [...document.querySelectorAll(".doc .md-diagram iframe")].filter((f) => !f.classList.contains("pending") && f.height > 50).length === 2);
  if (shots) await doc.locator(".md-diagram").first().screenshot({ path: `${shots}/desktop-markdown-diagram-light.png` });
  await A.page.evaluate(() => scrollTo(0, 0));
  await shot(A.page, "desktop-markdown-read-light");

  await A.page.getByRole("button", { name: "Edit note" }).click();
  const src = A.page.locator("#editor-body");
  const caret = (find, len = 0) => src.evaluate((el, [f, n]) => { const i = f === null ? el.value.length : el.value.indexOf(f); el.focus(); el.setSelectionRange(i, i + n); }, [find, len]);
  await caret("Plain paragraphs", 5);
  await A.page.getByRole("toolbar", { name: "Formatting" }).getByRole("button", { name: "Bold" }).click();
  check((await src.inputValue()).includes("**Plain** paragraphs"), "Bold wraps the selection");
  await A.page.keyboard.press("Control+z");
  check(!(await src.inputValue()).includes("**Plain**"), "the browser's Undo takes a toolbar edit back");
  await caret(null);
  await A.page.keyboard.press("Enter");
  await A.page.keyboard.press("Enter");
  await A.page.keyboard.type("- [ ] first");
  await A.page.keyboard.press("Enter"); // continues the task list
  await A.page.keyboard.type("second");
  await src.evaluate((el) => el.setSelectionRange(el.value.length - 6, el.value.length));
  await A.page.keyboard.press("Control+b");
  check((await src.inputValue()).endsWith("\n\n- [ ] first\n- [ ] **second**"), `list continued and Ctrl+B: ${(await src.inputValue()).slice(-40)}`);
  markdown.desktop_edit = await overflow(A.page, "desktop markdown editor");
  const top = () => A.page.evaluate(() => scrollTo(0, 0)); // the header and the formatting bar stick where the page is scrolled
  await top();
  await shot(A.page, "desktop-markdown-edit-light");
  await A.page.getByRole("button", { name: "Preview", exact: true }).click();
  const preview = A.page.getByRole("region", { name: "Preview" });
  check((await preview.locator("li strong").innerText()) === "second" && (await preview.locator("kbd").count()) === 2, "Preview renders the draft");
  await top();
  await shot(A.page, "desktop-markdown-preview-light");
  await A.page.getByRole("button", { name: "Preview", exact: true }).click();
  await A.page.getByRole("button", { name: "Read", exact: true }).click();
  await A.page.getByText("You have an unsaved draft of this note. Choose Edit to continue it.").waitFor();
  check(!(await doc.innerText()).includes("second"), "Read shows the saved revision");
  await A.page.getByRole("button", { name: "Edit note" }).click();
  check((await src.inputValue()).endsWith("**second**"), "Edit returns to the draft");
  await A.page.waitForFunction(() => document.activeElement?.id === "editor-body"); // ready to type
  await A.page.keyboard.press("Control+s");
  await saved(A.page, SHOWCASE, 2);
  await A.page.getByText("r2 of r2").waitFor();

  // Dark, then the phone: the outline becomes a disclosure above the text, and the formatting bar wraps to keep Preview visible.
  await A.page.emulateMedia({ colorScheme: "dark" });
  await shot(A.page, "desktop-markdown-read-dark");
  await A.page.getByRole("button", { name: "Edit note" }).click();
  await top();
  await shot(A.page, "desktop-markdown-edit-dark");
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.setViewportSize({ width: 375, height: 812 });
  await A.page.getByRole("heading", { level: 1, name: SHOWCASE }).waitFor();
  await doc.locator("pre.md-noted .hljs-keyword").first().waitFor(); // highlighted again: plain lines measure differently
  markdown.phone_read = await overflow(A.page, "phone markdown read");
  await shot(A.page, "mobile-markdown-read-dark");
  await A.page.emulateMedia({ colorScheme: "light" });
  const toggle = outline.getByRole("button", { name: "On this page" });
  check(!(await outline.getByRole("button", { name: "Math", exact: true }).isVisible()), "phone outline starts folded");
  await toggle.click();
  check((await toggle.getAttribute("aria-expanded")) === "true", "phone outline opens");
  await shot(A.page, "mobile-markdown-outline-light");
  await outline.getByRole("button", { name: "Math", exact: true }).click();
  await A.page.waitForFunction(() => document.activeElement?.textContent === "Math");
  check((await toggle.getAttribute("aria-expanded")) === "false", "choosing a heading folds the outline");
  await A.page.getByRole("button", { name: "Edit note" }).click();
  markdown.phone_edit = await overflow(A.page, "phone markdown editor");
  await top();
  await shot(A.page, "mobile-markdown-edit-light");
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.setViewportSize({ width: 1280, height: 900 });
  await back(A.page);
  record("markdown-document", { reading: { font: "Lora", column_px: reading.column_px, outline: "beside, sticky; phone disclosure" }, html_subset: ["kbd", "mark", "details"], code_notes: 3, toolbar_undo: true, shortcuts: ["Ctrl+B", "Ctrl+S"], read_keeps_draft: true, overflow_px: markdown });

  // The user menu chooses the theme; dark matches B, whose system theme is dark.
  const themeOf = () => A.page.evaluate(() => document.documentElement.dataset.theme ?? "system");
  const pickTheme = async (name) => {
    await A.page.getByRole("button", { name: "Your menu" }).click();
    const choice = A.page.getByRole("group", { name: "Theme" }).getByRole("button", { name });
    await choice.click();
    await A.page.waitForTimeout(450); // the theme fades in
    check((await choice.getAttribute("aria-pressed")) === "true" && (await themeOf()) === name.toLowerCase(), `theme ${name}`);
    await A.page.keyboard.press("Escape");
  };
  check((await themeOf()) === "system", "theme starts at System");
  const system = await bodyBg(A.page);
  await pickTheme("Light");
  const light = await bodyBg(A.page);
  await pickTheme("Dark");
  const dark = await bodyBg(A.page);
  const systemDark = await bodyBg(B.page);
  check(light === system && light !== dark && dark === systemDark, `themes ${light} ${dark} ${systemDark}`);
  await shot(A.page, "desktop-documents-dark");
  await open(A.page, CANVAS);
  await shot(A.page, "desktop-canvas-dark");
  await back(A.page);
  await open(A.page, REPORT);
  await shot(A.page, "desktop-detail-dark");
  await back(A.page);
  check((await liveStatus(A.page).textContent()) === "Live", "theme change keeps the session");

  // Phone width: the section links stay one tap away, filters wrap, and nothing scrolls sideways.
  await A.page.setViewportSize({ width: 375, height: 812 });
  const phone = { documents: await overflow(A.page, "phone documents dark") };
  await shot(A.page, "mobile-documents-dark");
  await pickTheme("System");
  check((await bodyBg(A.page)) === light, "back to System");
  for (const s of ["Documents", "Memory", "Artifacts", "Activity"]) check(await sections(A.page).getByRole("button", { name: s }).isVisible(), `phone shows ${s}`);
  await shot(A.page, "mobile-documents-light");
  for (const s of ["Memory", "Artifacts", "Activity"]) {
    await section(A.page, s);
    phone[s.toLowerCase()] = await overflow(A.page, `phone ${s}`);
    await shot(A.page, `mobile-${s.toLowerCase()}-light`);
  }
  // A filter survives opening an entry and coming back.
  await actFilter.getByRole("combobox", { name: "Author" }).selectOption("Client A");
  await item(A.page, FINDING).click();
  await A.page.getByRole("heading", { level: 1, name: FINDING }).waitFor();
  await openHistory(A.page);
  phone.entry = await overflow(A.page, "phone entry");
  await shot(A.page, "mobile-detail-light");
  await back(A.page);
  check((await sections(A.page).getByRole("button", { name: "Activity" }).getAttribute("aria-current")) === "page" && (await actFilter.getByRole("combobox", { name: "Author" }).inputValue()) === "Client A", "filter kept on the way back");
  await actFilter.getByRole("button", { name: "Clear filters" }).click();
  await section(A.page, "Documents");
  await open(A.page, LONG);
  phone.long_entry = await overflow(A.page, "phone long entry");
  await back(A.page);
  await open(A.page, REPORT);
  await compareR2(A.page, report);
  const stacked = await Promise.all(["Selected r2", "Current r3"].map((n) => A.page.getByRole("figure", { name: n }).boundingBox()));
  check(stacked[1].y >= stacked[0].y + stacked[0].height && Math.abs(stacked[0].x - stacked[1].x) < 1, `phone panes stacked ${JSON.stringify(stacked)}`);
  phone.compare = await overflow(A.page, "phone compare");
  await shot(A.page, "mobile-compare");
  await A.page.getByRole("button", { name: "View current" }).click();
  await back(A.page);
  await open(A.page, CANVAS);
  await A.page.getByRole("button", { name: "Edit canvas" }).click();
  await editor.waitFor();
  phone.canvas_editor = await overflow(A.page, "phone canvas editor");
  await shot(A.page, "mobile-canvas-editor");
  await editor.getByRole("button", { name: "Done", exact: true }).click();
  await back(A.page);
  ({ dialog, field } = await palette(A.page));
  await field.fill("gauge");
  await dialog.getByRole("option", { name: "Search the text for “gauge”" }).click();
  await A.page.getByText(/result.* for “gauge”, best first/).waitFor();
  phone.search = await overflow(A.page, "phone search");
  await A.page.getByRole("button", { name: "Clear search" }).click();
  await searchBox.focus();
  ({ dialog, field } = await palette(A.page));
  await field.pressSequentially("berth");
  await dialog.getByRole("option").filter({ hasText: CANVAS }).waitFor();
  phone.palette = await overflow(A.page, "phone palette");
  await shot(A.page, "mobile-palette");
  await field.press("Escape");
  check((await focused(A.page)) === "Search and commands", "phone palette refocuses");
  await A.page.getByRole("button", { name: "New", exact: true }).click();
  await A.page.getByRole("list", { name: "New" }).waitFor();
  phone.new_menu = await overflow(A.page, "phone new menu");
  await A.page.getByRole("list", { name: "New" }).getByRole("button", { name: /^Note/ }).click();
  await A.page.locator("#editor-title").waitFor();
  phone.note_editor = await overflow(A.page, "phone note editor");
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
  await section(A.page, "Memory");
  await A.page.getByRole("button", { name: "New handoff" }).click();
  await A.page.locator("#editor-next").waitFor();
  phone.handoff_editor = await overflow(A.page, "phone handoff editor");
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
  await switcher.click();
  phone.project_menu = await overflow(A.page, "phone project menu");
  await A.page.keyboard.press("Escape");
  for (const t of ["Account", "Data", "Search", "Trash"]) {
    await settings(A.page, t);
    phone[`settings_${t.toLowerCase()}`] = await overflow(A.page, `phone settings ${t}`);
    await shot(A.page, `mobile-settings-${t.toLowerCase()}`);
  }
  await back(A.page);
  await switcher.click(); // on a phone the menu also holds the other pages
  await A.page.locator(".menu-places").getByRole("button", { name: "Global", exact: true }).click();
  await A.page.getByRole("heading", { level: 1, name: "Global" }).waitFor();
  phone.global = await overflow(A.page, "phone global memory");
  await shot(A.page, "mobile-global");
  await A.page.getByRole("link", { name: /Gauge replacements need two quotes/ }).click();
  await A.page.getByRole("button", { name: "Edit", exact: true }).click();
  await A.page.getByLabel("Body").waitFor();
  phone.global_editor = await overflow(A.page, "phone global editor");
  await shot(A.page, "mobile-global-editor");
  await A.page.getByRole("button", { name: "Close", exact: true }).click();
  await A.page.getByRole("button", { name: /^(Project:|Choose project)/ }).click(); // no current project on global memory
  await A.page.getByRole("list", { name: "Projects" }).getByRole("button", { name: new RegExp(`^${TITLE}`) }).click();
  await A.page.getByRole("heading", { level: 1, name: TITLE }).waitFor();
  await A.page.setViewportSize({ width: 1280, height: 900 });

  // 18. The map with two synthetic projects of 10 and 2 items and real references, beside this run's own data: desktop
  // and phone, zoomed and moved, then turned off in Settings. One project's name is as long as names get.
  const TEN = Array.from({ length: 10 }, (_, i) => `Lamp survey log ${String(i).padStart(2, "0")}`); // 18 characters
  const TWO = ["Buoy chain report", "Mooring check 2026"];
  const MAPS = [{ slug: "lighthouse-archive", name: "Lighthouse archive", titles: TEN }, { slug: "buoy-maintenance", name: "Buoy maintenance", titles: TWO }];
  const LONG_NAME = "Regional harbour infrastructure survey and maintenance records of the northern coast";
  await owner("POST", "/projects", { slug: "long-name", name: LONG_NAME }, 201);
  await owner("POST", "/projects/long-name/objects", { type: "document", title: "Quay wall notes", body: "Quay." }, 201);
  const made = {};
  const cites = { [TEN[9]]: [TEN[0], TEN[3]], [TWO[1]]: [TWO[0]] }; // within a project; each cited item exists by then
  for (const m of MAPS) {
    await owner("POST", "/projects", { slug: m.slug, name: m.name }, 201);
    for (const title of m.titles) {
      const references = (cites[title] ?? []).map((t) => ({ object_id: made[t] }));
      made[title] = (await owner("POST", `/projects/${m.slug}/objects`, { type: "document", title, body: `${title}.`, references }, 201)).id;
    }
  }
  await A.page.getByRole("link", { name: "Cellar" }).click();
  await A.page.getByRole("heading", { level: 1, name: "Home" }).waitFor();
  const homeMap = () => A.page.getByRole("group", { name: "Workspace map" });
  await homeMap().getByRole("link", { name: "Buoy maintenance, project" }).waitFor();
  const mapView = {};
  for (const [w, h] of [[1280, 900], [375, 812]]) {
    await A.page.setViewportSize({ width: w, height: h });
    mapView[`all_${w}`] = await mapGeometry(A.page, `all ${w}`, [...TWO, ...TEN]);
    await overflow(A.page, `map ${w}`);
    await shot(A.page, `map-${w}`);
    check((await homeMap().locator("path.ref").count()) >= 3, `the map draws the stored references at ${w}`);
  }
  // The wheel zooms around the pointer, but a page already scrolling goes on past the map. A drag moves and never opens what it started on.
  await A.page.setViewportSize({ width: 1280, height: 900 });
  await A.page.waitForTimeout(150);
  const mapPlace = () => homeMap().locator("g").first().getAttribute("transform");
  const hub = async () => {
    const b = await homeMap().getByRole("link", { name: "Lighthouse archive, project" }).locator("circle").last().boundingBox();
    return { x: b.x + b.width / 2, y: b.y + b.height / 2 };
  };
  const fitted = await mapPlace();
  let lamp = await hub();
  await A.page.evaluate(() => {
    addEventListener("scroll", () => {
      const e = new WheelEvent("wheel", { deltaY: 120, bubbles: true, cancelable: true });
      document.querySelector("svg.chart").dispatchEvent(e);
      window.wheelTaken = e.defaultPrevented;
    }, { once: true });
    scrollTo(0, 40);
  });
  await A.page.waitForFunction(() => window.wheelTaken !== undefined);
  check((await A.page.evaluate(() => window.wheelTaken)) === false && (await mapPlace()) === fitted, "a page already scrolling goes on past the map");
  await A.page.evaluate(() => scrollTo(0, 0));
  await A.page.waitForFunction(() => scrollY === 0);
  await A.page.waitForTimeout(300);
  lamp = await hub();
  await A.page.mouse.move(lamp.x, lamp.y);
  await A.page.mouse.wheel(0, -400);
  await A.page.waitForFunction((t) => document.querySelector("svg.chart g").getAttribute("transform") !== t, fitted);
  const near = await hub();
  check(Math.abs(near.x - lamp.x) < 3 && Math.abs(near.y - lamp.y) < 3 && (await A.page.evaluate(() => scrollY)) === 0, "the wheel zooms around the pointer");
  await A.page.mouse.down();
  await A.page.mouse.move(lamp.x + 60, lamp.y + 40, { steps: 5 });
  await A.page.mouse.up();
  check(path(A.page) === "/", "a drag opens nothing");
  await A.page.getByRole("button", { name: "Fit everything" }).click();
  check((await mapPlace()) === fitted, "Fit everything returns to the whole map");
  // The address of the old map page leads Home.
  await A.page.evaluate(() => { history.pushState(null, "", "/map"); dispatchEvent(new PopStateEvent("popstate")); });
  await homeMap().waitFor();
  check(await A.page.getByRole("heading", { level: 1, name: "Home" }).isVisible(), "the old map address shows Home");
  // Off: the spaces are cards, and a long name stays on one line inside its own.
  await settings(A.page, "Account");
  await A.page.getByRole("checkbox", { name: "Show the map beside the spaces" }).uncheck();
  await nav(A.page).getByRole("link", { name: "Home" }).click();
  await A.page.getByRole("heading", { level: 1, name: "Home" }).waitFor();
  check((await homeMap().count()) === 0, "no map once turned off");
  await A.page.getByRole("link", { name: new RegExp(`^${LONG_NAME}`) }).first().waitFor();
  for (const [w, h] of [[375, 812], [1280, 900]]) {
    await A.page.setViewportSize({ width: w, height: h });
    await overflow(A.page, `spaces as cards ${w}`);
    await shot(A.page, `home-cards-${w}`);
  }
  await settings(A.page, "Account");
  await A.page.getByRole("checkbox", { name: "Show the map beside the spaces" }).check();
  await nav(A.page).getByRole("link", { name: "Home" }).click();
  await homeMap().waitFor();
  record("map", { scrolling_page_goes_on: true, wheel_zooms: true, drag_opens_nothing: true, turned_off_and_on: true, synthetic: "10 + 2 + 1 items, 18-character titles, an 84-character project name, 3 references", ...mapView });

  // 19. Skills: the owner writes a Global one and a project's own; an agent is told of the first on connecting and of
  // the second in context, and reads the instructions and one reference page apart.
  await nav(A.page).getByRole("link", { name: "Global" }).click();
  await A.page.getByRole("button", { name: "New skill" }).click();
  const skillForm = A.page.getByRole("form", { name: "New global skill" });
  await skillForm.getByLabel("Name").fill("Harbour notices");
  await skillForm.getByLabel("When to use it").fill("Publish a notice to mariners");
  await skillForm.getByLabel("Body").fill("Check the date first.\n\n# Templates\n\nNotice number, area, dates.");
  await skillForm.getByRole("button", { name: "Create skill" }).click();
  await A.page.getByRole("heading", { level: 1, name: "Harbour notices" }).waitFor();
  await shot(A.page, "skill");
  await owner("POST", "/projects/buoy-maintenance/objects", { type: "skill", title: "Lift a buoy", body: "Call the crane.", fields: { description: "Plan a buoy lift" } }, 201);
  const reader = await mcpConnect(ownerToken);
  check(reader.instructions.includes("- Harbour notices: Publish a notice to mariners"), "an agent is told of the Global skill on connecting");
  const offered = await reader.ok("execute", { name: "skills.list", arguments: { project: "buoy-maintenance" } });
  check(offered.skills.map((k) => `${k.scope} ${k.name}`).sort().join() === "global Harbour notices,project Lift a buoy", `skills ${JSON.stringify(offered)}`);
  const skillText = await reader.ok("execute", { name: "skills.read", arguments: { skill: "Harbour notices" } });
  check(skillText.content.includes("Check the date first.") && !skillText.content.includes("Notice number") && skillText.pages.join() === "Templates", `skill ${JSON.stringify(skillText)}`);
  check((await reader.ok("execute", { name: "skills.read", arguments: { skill: "Harbour notices", page: "Templates" } })).content.includes("Notice number"), "one page");
  const told = await reader.ok("context", { project: "buoy-maintenance" });
  check(told.skills?.[0]?.name === "Lift a buoy", "context names the project's skill");
  await reader.close();
  record("skills", { owner_writes: ["global", "project"], offered_on_connect: true, pages_read_apart: true, in_context: true });
  await A.page.setViewportSize({ width: 1280, height: 900 });
  record("layout-theme", { viewports: ["1280x900", "375x812"], overflow_px: { desktop: desk, phone }, light, dark, system_dark_B: systemDark, screenshots: shots ? taken.length : "off" });

  check(blocked.length === 0, `non-loopback requests ${blocked.join(" ")}`);
  check(pageErrors.length === 0, `page errors ${pageErrors.join(" | ")}`);
  record("network-and-errors", { non_loopback_requests: 0, page_errors: 0, notices_received: { A: A.frames.changes.length, B: B.frames.changes.length } });
  record("result", { status: "pass" });
} catch (e) {
  failed = true;
  console.error(redact(e.stack ?? e));
  console.error(redact(serverLog.slice(-20).join("\n")));
} finally {
  await mcp?.close().catch(() => {});
  await browser?.close().catch(() => {});
  server.kill("SIGTERM");
  await new Promise((r) => (server.exitCode !== null ? r() : server.once("exit", r)));
}
process.exit(failed ? 1 : 0);
