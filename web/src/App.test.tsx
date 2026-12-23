import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { browser } from "./Connect";
import { App } from "./App";
import { LOGOUT_TIMEOUT, type LogEntry, type TrashItem } from "./api";
import prePaint from "../public/theme.js?raw";
import { forgetPrefs } from "./prefs";
import styles from "./styles.css?raw";

const owner = { id: "u-owner", kind: "owner", name: "Owner" };
const clientA = { id: "u-a", kind: "client", name: "Client A" };
const project = { id: "p1", slug: "harbor-survey", name: "Harbor survey" };
const t = (m: number) => new Date(Date.UTC(2026, 11, 18, 9, m)).toISOString();

type Rev = { revision: number; action: string; undoes?: number; removed: boolean; title: string; body: string; fields: Record<string, string>; references: unknown[]; artifacts?: unknown[]; author: typeof owner; created_at: string };
type Obj = { id: string; type: string; revs: Rev[] };

let objects: Record<string, Obj>;
let byProject: Record<string, Record<string, Obj>>;
let projects: { id: string; slug: string; name: string }[];
let calls: { method: string; path: string; body?: unknown; headers: Record<string, string>; query: string; credentials?: RequestCredentials }[];
let conflictOnce: boolean;
let delays: Record<string, number>; // path prefix (or "METHOD path" prefix) → extra latency, to reorder responses
let idem: Record<string, unknown>; // Idempotency-Key → stored result, as on the server
let dropNext: boolean; // apply the next write but lose its response, like a dropped connection
let gates: Record<string, Promise<void>>; // "METHOD path" prefix → response held until the test resolves it
let version: string;
let clients: { id: string; kind: string; name: string; access: string; created_at: string; revoked_at?: string; last_used_at?: string }[];
// The server's OIDC side. status: a promise holds GET /auth until it settles; "fail" drops it. session: the HttpOnly
// cookie the browser would attach; the script never sees it. logout: a gate or a failure for POST /auth/logout.
let oidc: { enabled: boolean; password?: boolean; mcp?: boolean; session: boolean; status?: Promise<void> | "fail" | Response; logout?: Promise<void> | Response };
let authCalls: { method: string; path: string; init: RequestInit }[];
// The server's semantic side: the stored profiles, the opt-in, each profile's next test result, a gate that
// holds tests until the test resolves it, and whether the active provider contributes to searches.
type Sem = { state: "disabled" | "active" | "unavailable"; active?: string; epoch: number; tested: Record<string, boolean>; last: Record<string, string>; last_search?: string };
let catalog: { name: string; provider: string; endpoint: string; model: string; dimensions: number; request_dimensions: boolean; preprocessing: string; has_key: boolean }[];
let sem: Sem;
let testResult: Record<string, string>;
let testGate: Promise<void> | undefined;
let semanticHits: boolean;
let semanticDown: boolean;
// Artifact revisions per project, oldest first, as the server keeps them.
type Art = { id: string; revision: number; current_revision: number; filename: string; declared_media_type: string; digest: string; size: number; author: typeof owner; created_at: string };
let artifacts: Record<string, Art[]>;
let contextCalls: string[];
// Artifact content by "id:revision": a preview the server would send, or an error status. Absent: a small PNG.
let contents: Record<string, { kind: string; media_type: string; data: string } | number>;
let grantOrigin: string | null; // null: artifact delivery is off
let artifactPage: { visibility: string; title: string; description: string };
// Global memory entries, revisions oldest first, as the server keeps them.
type GlobalRev = { title: string; description?: string; body: string; removed?: boolean; action?: string; author: typeof owner; created_at: string };
let globals: { id: string; kind: string; revs: GlobalRev[] }[];
let grantTtl: number;
let historyPage: number; // revisions per page of both histories
let searchPartial: boolean; // no entry has every word

// Only per-device preferences may be stored: IDs under the owner's and project's key, never titles, bodies or tokens.
function onlyPrefs(...secrets: string[]) {
  expect(sessionStorage.length).toBe(0);
  for (const k of Object.keys(localStorage)) expect(k).toMatch(/^cellar-(prefs:u-owner:p\d|theme|map)$/);
  const stored = Object.values(localStorage).join(" ");
  for (const x of ["token", ...secrets]) expect(stored).not.toContain(x);
}

function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => (resolve = done));
  return { promise, resolve };
}

// Like section() in internal/core: the content under the first heading with this exact text.
function sectionOf(body: string, name: string) {
  const lines = body.split("\n");
  const start = lines.findIndex((l) => l.replace(/^#+\s+/, "") === name && /^#+\s/.test(l));
  if (start < 0) return null;
  const level = lines[start].match(/^#+/)![0].length;
  const end = lines.findIndex((l, i) => i > start && /^#+\s/.test(l) && l.match(/^#+/)![0].length <= level);
  return lines.slice(start + 1, end < 0 ? undefined : end).join("\n").trim();
}

// Resolves write references as the server does, including its validation errors.
function resolveRefs(store: Record<string, Obj>, srcType: string, refs: { object_id: string; revision?: number; section?: string }[] = []) {
  return refs.map((r, i) => {
    const [pid, home] = Object.entries(byProject).find(([, s]) => s[r.object_id]) ?? [];
    const target = home?.[r.object_id];
    if (!target) throw `reference ${i + 1}: object not found`;
    const other = home !== store && projects.find((x) => x.id === pid);
    if (target.type === "note" && srcType !== "note") throw `reference ${i + 1}: private notes can only be cited by notes`;
    const n = r.revision || target.revs.length;
    const tr = target.revs[n - 1];
    if (!tr) throw `reference ${i + 1}: revision ${n} does not exist`;
    if (tr.removed) throw `reference ${i + 1}: revision ${n} is a removal`;
    if (r.section && sectionOf(tr.body, r.section) === null) throw `reference ${i + 1}: section "${r.section}" not found in revision ${n}`;
    const cur = target.revs.length;
    return { object_id: target.id, type: target.type, title: tr.title, ...(r.section ? { section: r.section } : {}), cited_revision: n, current_revision: cur, outdated: n < cur, removed: target.revs[cur - 1].removed, ...(other && { project_id: other.id, project: other.name, project_slug: other.slug }) };
  });
}

// Pins the artifacts of a write as the server does.
function resolveArtifacts(pid: string, list: { artifact_id: string; revision?: number }[] = []) {
  return list.map(({ artifact_id, revision }) => {
    const revs = (artifacts[pid] ?? []).filter((a) => a.id === artifact_id);
    const n = revision || revs.length;
    const a = revs[n - 1];
    return { artifact_id, filename: a.filename, media_type: a.declared_media_type, cited_revision: n, current_revision: revs.length, outdated: n < revs.length, removed: false };
  });
}

function rev(n: number, title: string, extra: Partial<Rev> = {}): Rev {
  return { revision: n, action: n === 1 ? "create" : "update", removed: false, title, body: "", fields: {}, references: [], author: clientA, created_at: t(n), ...extra };
}

let preferences: { theme: string; map: boolean } | null = null; // null: the owner has chosen nothing yet
let trash: { item: TrashItem; restore: () => void }[] = [];
let logged: LogEntry[] = [];

function seed() {
  trash = [];
  logged = [];
  preferences = null;
  objects = {
    report: {
      id: "report",
      type: "document",
      revs: [
        rev(1, "Tide gauge review", { author: owner, body: "## Findings\n\nGauge G-7 drifts 4 mm per month." }),
        rev(2, "Tide gauge review", { author: owner, body: "## Findings\n\nGauge G-7 drifts 9 mm per month.", created_at: t(10) }),
      ],
    },
    handoff: {
      id: "handoff",
      type: "handoff",
      revs: [
        rev(1, "Decide G-7 replacement <img src=x onerror=alert(1)>", {
          created_at: t(5),
          fields: { progress: "Finding and decision recorded", next_action: "Request quote from Brightwater Marine" },
          references: [{ object_id: "report", type: "document", title: "Tide gauge review", section: "Findings", cited_revision: 1, current_revision: 2, outdated: true, removed: false }],
        }),
      ],
    },
    decision: {
      id: "decision",
      type: "decision",
      revs: [rev(1, "Replace gauge G-7 before March", { created_at: t(3) }), { ...rev(2, "Replace gauge G-7 before March", { created_at: t(20), author: owner }), action: "undo", undoes: 1, removed: true }],
    },
    private: { id: "private", type: "note", revs: [rev(1, "Budget worries", { author: owner, created_at: t(7), body: "Keep the G-7 budget under review." })] },
  };
  byProject = {
    p1: objects,
    p2: { pier: { id: "pier", type: "finding", revs: [rev(1, "Pier 4 pilings show scour", { created_at: t(2), body: "Scour depth 30 cm at pier 4." })] } },
  };
  projects = [project, { id: "p2", slug: "pier-repairs", name: "Pier repairs" }];
  version = "";
  clients = [
    { ...clientA, access: "projects", created_at: t(0) },
    { id: "u-old", kind: "client", name: "Old laptop", access: "projects", created_at: t(0), revoked_at: t(1) },
  ];
}

const summary = (o: Obj, r: Rev) => ({ object_id: o.id, type: o.type, revision: r.revision, action: r.action, undoes: r.undoes, removed: r.removed, format: r.fields.canvas ? "canvas" : "markdown", title: r.title, ...(o.type === "handoff" && r.fields.status === "done" && { closed: true }), ...(r.fields.status === "historical" && { historical: true }), author: r.author, created_at: r.created_at });
const full = (o: Obj, r: Rev) => ({ ...summary(o, r), id: o.id, current_revision: o.revs.length, body: r.body, fields: r.fields, references: r.references, ...(r.artifacts?.length && { artifacts: r.artifacts }), ...(citing(o.id).length && { cited_by: citing(o.id).length }) });
// Every entry that cites id now, with its project.
const citing = (id: string) =>
  Object.entries(byProject).flatMap(([pid, store]) =>
    Object.values(store).flatMap((x) => {
      const r = x.revs.at(-1)!;
      const cites = (r.references as { object_id: string; cited_revision: number; outdated: boolean }[]).find((c) => c.object_id === id);
      return cites && !r.removed && x.id !== id ? [{ pid, x, r, cites }] : [];
    }),
  );
const invalid = (msg: string) => json(400, { error: { code: "invalid", message: `invalid: ${msg}` } });
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

async function fakeFetch(input: RequestInfo | URL, init: RequestInit = {}) {
  const url = new URL(String(input), "http://cellar.test");
  const method = init.method ?? "GET";
  if (url.pathname.startsWith("/api/v1/auth")) {
    authCalls.push({ method, path: url.pathname, init });
    if (url.pathname === "/api/v1/auth/logout") {
      if (oidc.logout instanceof Response) return oidc.logout;
      const signal = init.signal;
      // Like a browser's fetch: an abort rejects a request still waiting for its answer.
      await Promise.race([oidc.logout, new Promise((_, fail) => signal?.addEventListener("abort", () => fail(new DOMException("aborted", "AbortError"))))]);
      if (!oidc.enabled && !oidc.password) return json(404, { error: { code: "not_found", message: "OIDC sign-in is not enabled" } });
      oidc.session = false;
      return new Response(null, { status: 204 });
    }
    if (url.pathname === "/api/v1/auth/login") {
      const { username, password } = JSON.parse(String(init.body));
      if (username !== "leo" || password !== "correct horse battery") return json(401, { error: { code: "unauthenticated", message: "wrong username or password" } });
      oidc.session = true;
      return json(200, { expires_at: t(59) });
    }
    if (oidc.status === "fail") throw new TypeError("Failed to fetch");
    if (oidc.status instanceof Response) return oidc.status;
    await oidc.status;
    if (init.signal?.aborted) throw new DOMException("aborted", "AbortError");
    const cookie = oidc.session && init.credentials === "same-origin";
    return json(200, { password_enabled: !!oidc.password, mcp_oauth_enabled: !!oidc.mcp, oidc_enabled: oidc.enabled, ...(oidc.enabled ? { login_url: "/auth/oidc/login" } : {}), ...(cookie ? { session: { expires_at: t(59) } } : {}) });
  }
  const headers = init.headers as Record<string, string>;
  const body = init.body instanceof Blob ? init.body : init.body ? JSON.parse(String(init.body)) : undefined;
  const path = url.pathname.replace("/api/v1", "");
  calls.push({ method, path, body, headers, query: url.search, credentials: init.credentials });
  const delay = Object.entries(delays).find(([prefix]) => path.startsWith(prefix) || `${method} ${path}`.startsWith(prefix))?.[1];
  if (delay) await new Promise((done) => setTimeout(done, delay));
  const gate = Object.entries(gates).find(([prefix]) => `${method} ${path}`.startsWith(prefix))?.[1];
  if (gate) await gate;
  const token = headers.Authorization?.replace("Bearer ", "");
  // Like the server: the cookie counts only when no Authorization header is sent at all.
  const byCookie = !("Authorization" in headers) && init.credentials === "same-origin" && oidc.session;
  const who = token === "owner-token" ? owner : token === "client-token" ? clientA : byCookie ? owner : null;
  if (!who) return json(401, { error: { code: "unauthenticated", message: "invalid or revoked token" } });
  if (path === "/me") return json(200, { ...who, ...(preferences ? { preferences } : {}), ...(version && { version }) });
  if (path === "/download") return new Response("PK", { headers: { "Content-Type": "application/zip" } });
  if (path === "/me/preferences") return json(200, (preferences = body as typeof preferences));
  const key = headers["Idempotency-Key"];
  if (method === "POST" && key && key in idem) return json(201, idem[key]);
  const written = (data: unknown) => {
    if (key) idem[key] = data;
    if (dropNext) {
      dropNext = false;
      throw new TypeError("Failed to fetch");
    }
    return json(201, data);
  };
  if (path === "/oauth/request") return json(200, { client_name: "Claude Code", redirect_uri: "http://localhost:4123/callback" });
  if (path === "/oauth/decision") return json(200, { redirect_to: `http://localhost:4123/callback?${(body as { allow: boolean }).allow ? "code=c1" : "error=access_denied"}` });
  if (path === "/clients" && method === "POST") {
    const created = { id: `u-new${clients.length}`, kind: "client", ...(body as { name: string; access: string }), created_at: t(55) };
    clients.push(created);
    return written({ client: created, token: `secret-token-${clients.length}` });
  }
  if (path === "/clients") return json(200, { clients });
  const cm = path.match(/^\/clients\/([^/]+)$/);
  if (cm && method === "DELETE") {
    const c = clients.find((x) => x.id === cm[1]);
    if (!c) return json(404, { error: { code: "not_found", message: "not found" } });
    c.revoked_at ??= t(56);
    return new Response(null, { status: 204 });
  }
  const am = path.match(/^\/clients\/([^/]+)\/access$/);
  if (am && method === "PUT") {
    const c = clients.find((x) => x.id === am[1])!;
    if (c.revoked_at) return json(409, { error: { code: "conflict", message: `conflict: client "${c.id}" is revoked` } });
    c.access = (body as { access: string }).access;
    return new Response(null, { status: 204 });
  }
  if (path === "/search") {
    // Like the server: every project's current entries, then Global, by every word.
    const words = (url.searchParams.get("q") ?? "").toLowerCase().split(/\s+/).filter(Boolean);
    const has = (text: string) => words.every((w) => text.toLowerCase().includes(w));
    const found = Object.entries(byProject).flatMap(([pid, store]) => {
      const x = projects.find((q) => q.id === pid)!;
      return Object.values(store)
        .map((o) => ({ o, r: o.revs.at(-1)! }))
        .filter(({ r }) => !r.removed && has(`${r.title} ${r.body}`))
        .map(({ o, r }) => ({ object_id: o.id, type: o.type, title: r.title, revision: r.revision, snippet: r.body, author: r.author, created_at: r.created_at, project_id: pid, project: x.name, project_slug: x.slug }));
    });
    const inGlobal = globals
      .map((g) => ({ g, r: g.revs.at(-1)! }))
      .filter(({ r }) => !r.removed && has(`${r.title} ${r.body}`))
      .map(({ g, r }) => ({ object_id: g.id, type: g.kind, title: r.title, revision: g.revs.length, snippet: r.body, author: r.author, created_at: r.created_at, global: true }));
    return json(200, { results: [...found, ...inGlobal], search_modes: ["fts5"], ...(searchPartial && { partial: true }) });
  }
  if (path === "/projects" && method === "POST") {
    const { slug, name } = body as { slug: string; name: string };
    if (projects.some((x) => x.slug === slug)) return json(409, { error: { code: "conflict", message: `conflict: slug "${slug}" is already used` } });
    const created = { id: `p${projects.length + 1}`, slug, name };
    projects.push(created);
    byProject[created.id] = {};
    return json(201, created);
  }
  const dm = path.match(/^\/projects\/([^/]+)$/);
  if (dm && method === "DELETE") {
    const i = projects.findIndex((x) => x.id === dm[1]);
    if (i < 0) return json(404, { error: { code: "not_found", message: "not found" } });
    const [x] = projects.splice(i, 1);
    const held = byProject[x.id];
    delete byProject[x.id];
    trash.unshift({ item: { id: x.id, kind: "project", title: x.name, project_id: x.id, project: x.name, slug: x.slug, deleted_at: t(57), deleted_by: clientA, expires_at: t(58) }, restore: () => (projects.push(x), (byProject[x.id] = held)) });
    return new Response(null, { status: 204 });
  }
  // Entries are in the trash while their latest revision removes them, as on the server.
  const gone = Object.entries(byProject).flatMap(([pid, store]) =>
    Object.values(store).filter((x) => x.revs.at(-1)!.removed).map((x) => ({ store, x, item: { id: x.id, kind: "object", type: x.type, title: x.revs.at(-1)!.title, project_id: pid, project: projects.find((q) => q.id === pid)?.name ?? "", slug: "", deleted_at: t(57), deleted_by: owner, expires_at: t(58) } })),
  );
  const goneGlobal = globals.filter((x) => x.revs.at(-1)!.removed);
  if (path === "/trash")
    return json(200, {
      items: [
        ...gone.map((x) => x.item),
        ...goneGlobal.map((x) => ({ id: x.id, kind: "global", type: x.kind, title: x.revs.at(-1)!.title, project_id: "", project: "", slug: "", deleted_at: t(57), deleted_by: owner, expires_at: t(58) })),
        ...trash.map((x) => x.item),
      ],
    });
  const tm = path.match(/^\/trash\/([^/]+)(\/restore)?$/);
  const entry = tm && gone.find((x) => x.x.id === tm[1]);
  const kept = tm && goneGlobal.find((x) => x.id === tm[1]);
  if (tm && entry) {
    const n = entry.x.revs.length;
    if (tm[2]) entry.x.revs.push({ ...entry.x.revs[n - 1], revision: n + 1, action: "undo", undoes: n, removed: false, author: owner, created_at: t(58) });
    else delete entry.store[entry.x.id];
    return new Response(null, { status: 204 });
  }
  if (tm && kept) {
    if (tm[2]) kept.revs.push({ ...kept.revs.at(-1)!, action: "restore", removed: false, author: owner, created_at: t(58) });
    else globals = globals.filter((x) => x !== kept);
    return new Response(null, { status: 204 });
  }
  if (tm) {
    const i = trash.findIndex((x) => x.item.id === tm[1]);
    if (i < 0) return json(404, { error: { code: "not_found", message: "not found" } });
    const [x] = trash.splice(i, 1);
    if (tm[2]) x.restore();
    else logged.unshift({ id: logged.length + 1, action: "purge", project_id: x.item.project_id, title: x.item.title, author: owner, created_at: t(58), revertible: false });
    return new Response(null, { status: 204 });
  }
  if (path === "/log") {
    const only = url.searchParams.get("project");
    return json(200, { changes: logged.filter((c) => !only || c.project_id === only) });
  }
  const lm = path.match(/^\/log\/(\d+)\/revert$/);
  if (lm) {
    const c = logged.find((x) => x.id === Number(lm[1]))!;
    if (!c.revertible) return json(409, { error: { code: "conflict", message: "conflict: it has changed since" } });
    c.revertible = false;
    logged.unshift({ ...c, id: logged.length + 1, before: c.after, after: c.before, author: owner, created_at: t(58), revertible: true });
    return new Response(null, { status: 204 });
  }
  if (path === "/projects") return json(200, { projects: [...projects].sort((a, b) => a.slug.localeCompare(b.slug)) });
  if (path === "/overview") {
    if (who.kind !== "owner") return json(403, { error: { code: "forbidden", message: "forbidden" } });
    // Like the server: current unremoved objects, artifacts and global entries, newest first; edges between returned nodes.
    const only = url.searchParams.get("project") ?? "";
    const limit = Number(url.searchParams.get("limit") ?? 200);
    const all = [
      ...Object.entries(byProject).filter(([pid]) => !only || pid === only).flatMap(([pid, store]) =>
        Object.values(store)
          .filter((o) => !o.revs.at(-1)!.removed)
          .map((o) => { const r = o.revs.at(-1)!; return { kind: "object", id: o.id, project_id: pid, type: o.type, format: r.fields.canvas ? "canvas" : "markdown", title: r.title, ...(r.fields.status === "done" && { closed: true }), revision: r.revision, updated_at: r.created_at }; }),
      ),
      ...Object.entries(artifacts).filter(([pid]) => !only || pid === only).flatMap(([pid, revs]) =>
        [...new Set(revs.map((a) => a.id))].map((id) => { const a = revs.filter((x) => x.id === id).at(-1)!; return { kind: "artifact", id, project_id: pid, media_type: a.declared_media_type, title: a.filename, revision: a.revision, updated_at: a.created_at }; }),
      ),
      ...globals.filter((g) => !only && !g.revs.at(-1)!.removed).map((g) => ({ kind: "global", id: g.id, type: g.kind, title: g.revs.at(-1)!.title, revision: g.revs.length, updated_at: g.revs.at(-1)!.created_at })),
    ].sort((a, b) => b.updated_at.localeCompare(a.updated_at));
    const nodes = all.slice(0, limit);
    const ids = new Set(nodes.map((n) => n.id));
    const edges = Object.values(byProject).flatMap((store) =>
      Object.values(store).flatMap((o) =>
        ids.has(o.id) ? (o.revs.at(-1)!.references as { object_id: string; cited_revision: number; outdated: boolean }[]).filter((r) => ids.has(r.object_id)).map((r) => ({ from: o.id, to: r.object_id, kind: "reference", revision: r.cited_revision, outdated: r.outdated })) : [],
      ),
    );
    return json(200, { ...(only && { project_id: only }), limit, truncated: all.length > limit, edges_truncated: false, nodes, edges });
  }
  // Global memory, as the server keeps it: owner-only writes with expected_revision, soft removal.
  const gsum = (g: (typeof globals)[number], n = g.revs.length) => {
    const r = g.revs[n - 1];
    return { entry_id: g.id, kind: g.kind, revision: n, action: r.action ?? (n === 1 ? "create" : "update"), removed: !!r.removed, title: r.title, author: r.author, created_at: r.created_at, ...(r.description ? { description: r.description, excerpt: r.description } : {}) };
  };
  const gfull = (g: (typeof globals)[number], n = g.revs.length) => {
    const r = g.revs[n - 1];
    return { id: g.id, kind: g.kind, revision: n, current_revision: g.revs.length, removed: !!r.removed, title: r.title, body: r.body, author: r.author, created_at: r.created_at, ...(r.description ? { description: r.description } : {}) };
  };
  if (path === "/global/entries" && method === "POST") {
    const { kind, title, description, body: text } = body as { kind: string; title: string; description?: string; body: string };
    const g = { id: `0190b2a0-0000-7000-8000-${String(globals.length + 100).padStart(12, "0")}`, kind, revs: [{ title, description, body: text, action: "create", author: owner, created_at: t(50) }] };
    globals.push(g);
    return written(gfull(g));
  }
  const gm = path.match(/^\/global\/entries(?:\/([^/]+))?(\/revisions|\/remove|\/restore-revision|\/restore)?$/);
  if (gm && !gm[1]) {
    const all = url.searchParams.get("include_removed") === "true";
    return json(200, { entries: globals.filter((g) => all || !g.revs.at(-1)!.removed).map((g) => gsum(g)) });
  }
  const g = gm && globals.find((x) => x.id === gm[1]);
  if (gm && !g) return json(404, { error: { code: "not_found", message: "not found" } });
  if (gm && g && method === "GET") {
    if (gm[2] === "/revisions") return json(200, { revisions: g.revs.map((_, i) => gsum(g, i + 1)) });
    const n = Number(url.searchParams.get("revision") ?? g.revs.length);
    if (!g.revs[n - 1]) return json(404, { error: { code: "not_found", message: "not found" } });
    return json(200, gfull(g, n));
  }
  if (gm && g && method === "POST") {
    const cur = g.revs.length;
    const last = g.revs.at(-1)!;
    const { expected_revision, title, description, body: text } = body as { expected_revision: number; title: string; description?: string; body: string };
    if (expected_revision !== cur) return json(409, { error: { code: "conflict", message: `conflict: expected revision ${expected_revision}, current is ${cur} by ${last.author.name}`, current_revision: cur } });
    if (gm[2] === "/restore-revision") {
      g.revs.push({ ...g.revs[(body as { revision: number }).revision - 1], action: "update", author: owner, created_at: t(52) });
      return written(gfull(g));
    }
    const remove = gm[2] === "/remove";
    if (gm[2] !== "/revisions" && !!last.removed === remove) return json(409, { error: { code: "conflict", message: `conflict: the entry is already ${remove ? "removed" : "present"}`, current_revision: cur } });
    if (gm[2] === "/revisions" && last.removed) return json(409, { error: { code: "conflict", message: "conflict: the entry is removed, restore it first", current_revision: cur } });
    g.revs.push(gm[2] === "/revisions" ? { title, description, body: text, action: "update", author: owner, created_at: t(51) } : { ...last, action: remove ? "remove" : "restore", removed: remove, author: owner, created_at: t(52) });
    return written(gfull(g));
  }
  if (path.startsWith("/semantic")) {
    if (semanticDown) return json(500, { error: { code: "internal", message: "internal error" } });
    const st = sem;
    const view = () =>
      json(200, {
        state: st.state,
        ...(st.state === "active" ? { active: st.active, generation: 2, indexer: { passes: 1, stored: 3, skipped: 1, failed: 1, idle: false, last_error: "rate_limited" } } : {}),
        ...(st.state === "unavailable" ? { generation: 1 } : {}),
        ...(st.last_search ? { last_search: st.last_search } : {}),
        profiles: catalog.map((c) => ({ ...c, tested: !!st.tested[c.name], ...(st.last[c.name] ? { last_test: st.last[c.name] } : {}) })),
      });
    const name = (body as { profile?: string } | undefined)?.profile ?? "";
    if (method === "GET") return view();
    const pn = path.match(/^\/semantic\/profiles\/(.+)$/)?.[1];
    if (pn) {
      const old = catalog.find((c) => c.name === pn);
      const { api_key, ...rest } = (body ?? {}) as { api_key: string } & (typeof catalog)[number];
      if (api_key === "bad key") return json(400, { error: { code: "invalid", message: "invalid input: API key contains whitespace or control characters" } });
      catalog = catalog.filter((c) => c !== old);
      if (method === "PUT") catalog = [...catalog, { ...rest, name: pn, preprocessing: "x", has_key: !!api_key || !!old?.has_key }];
      delete st.tested[pn];
      return view();
    }
    if (method === "DELETE") {
      st.epoch++;
      st.state = "disabled";
      delete st.active;
      st.tested = {};
      return view();
    }
    if (!catalog.some((c) => c.name === name)) return invalid(`unknown profile "${name}"`);
    if (path === "/semantic/test") {
      const epoch = st.epoch;
      st.tested[name] = false;
      await testGate;
      if (st.epoch !== epoch) return json(409, { error: { code: "conflict", message: "conflict: the test was cancelled" } });
      const result = testResult[name] ?? "ok";
      st.last[name] = result;
      if (result !== "ok") return json(502, { error: { code: "test_failed", message: `embedding profile test failed: ${result}` } });
      st.tested[name] = true;
      return view();
    }
    if (!st.tested[name]) return json(409, { error: { code: "conflict", message: `conflict: profile "${name}" has not passed a test` } });
    st.tested[name] = false;
    st.state = "active";
    st.active = name;
    return view();
  }
  const pm = path.match(/^\/projects\/(p\d+)(\/.*)$/);
  const store = pm && byProject[pm[1]];
  if (!store) return json(404, { error: { code: "not_found", message: "not found" } });
  const current = () => Object.values(store).map((o) => summary(o, o.revs.at(-1)!));
  const up = pm[2].match(/^\/artifacts(?:\/([^/]+)\/revisions)?$/);
  if (up && method === "POST") {
    const list = (artifacts[pm[1]] ??= []);
    const id = up[1] ?? `a${list.length + 10}`;
    const cur = Math.max(0, ...list.filter((a) => a.id === id).map((a) => a.revision));
    if (up[1] && !cur) return json(404, { error: { code: "not_found", message: "not found" } });
    const expected = url.searchParams.get("expected_revision");
    if (up[1] && Number(expected) !== cur) return json(409, { error: { code: "conflict", message: `conflict: expected revision ${expected} but the artifact is at revision ${cur}`, current_revision: cur } });
    const file = body as Blob;
    if (file.size > 5000) return json(413, { error: { code: "too_large", message: "too large" } });
    const a: Art = { id, revision: cur + 1, current_revision: cur + 1, filename: url.searchParams.get("filename")!, declared_media_type: headers["Content-Type"], digest: "ef".repeat(32), size: file.size, author: owner, created_at: t(50 + list.length) };
    for (const x of list) if (x.id === id) x.current_revision = cur + 1;
    list.push(a);
    return written(a);
  }
  const gr = pm[2].match(/^\/artifacts\/([^/]+)\/grants$/);
  const pg = pm[2].match(/^\/artifacts\/([^/]+)\/page$/);
  if (pg) {
    if (method === "PUT") artifactPage = body as typeof artifactPage;
    return json(200, { ...artifactPage, ...(grantOrigin && { url: `${grantOrigin}/d/Ab12Cd34Ef56` }) });
  }
  if (gr && method === "POST") {
    if (!grantOrigin) return json(404, { error: { code: "not_found", message: "artifact delivery is not enabled" } });
    const b = body as { mode: string; revision: number };
    return json(201, { url: `${grantOrigin}/g/${"Tk".repeat(21)}x`, mode: b.mode, revision: b.revision, expires_at: new Date(Date.now() + grantTtl).toISOString() });
  }
  // One page of a history; the cursor names its last revision, so new ones do not move it.
  const paged = (name: string, all: { created_at: string; id?: string; object_id?: string; revision: number }[]) => {
    const key = (x: (typeof all)[number]) => `${x.id ?? x.object_id}_${x.revision}`;
    all.sort((a, b) => b.created_at.localeCompare(a.created_at));
    const from = all.findIndex((x) => key(x) === url.searchParams.get("before")) + 1;
    const page = all.slice(from, from + historyPage);
    return json(200, { [name]: page, ...(from + historyPage < all.length && { next_before: key(page.at(-1)!) }) });
  };
  const cit = pm[2].match(/^\/artifacts\/([^/]+)\/citations$/);
  if (cit) {
    return json(200, {
      citations: Object.values(store).flatMap((x) => {
        const r = x.revs.at(-1)!;
        const c = (r.artifacts as { artifact_id: string; cited_revision: number; outdated: boolean }[] | undefined)?.find((a) => a.artifact_id === cit[1]);
        return c ? [{ object_id: x.id, type: x.type, format: "markdown", title: r.title, revision: r.revision, cited_revision: c.cited_revision, outdated: c.outdated }] : [];
      }),
    });
  }
  if (pm[2] === "/history/artifacts") return paged("revisions", [...(artifacts[pm[1]] ?? [])]);
  if (pm[2] === "/artifacts") {
    const all = artifacts[pm[1]] ?? [];
    const current = all.filter((a) => a.revision === Math.max(...all.filter((b) => b.id === a.id).map((b) => b.revision)));
    return json(200, { artifacts: current.sort((a, b) => b.created_at.localeCompare(a.created_at)) });
  }
  const ac = pm[2].match(/^\/artifacts\/([^/]+)\/content$/);
  if (ac) {
    const a = (artifacts[pm[1]] ?? []).find((x) => x.id === ac[1] && x.revision === (Number(url.searchParams.get("revision")) || x.current_revision));
    if (!a) return json(404, { error: { code: "not_found", message: "not found" } });
    const c = contents[`${a.id}:${a.revision}`];
    if (typeof c === "number") return json(c, { error: { code: c === 413 ? "too_large" : "unsupported_media_type", message: "no preview" } });
    if (c) return json(200, { artifact: a, ...c });
    if (a.filename.endsWith(".svg")) return json(200, { artifact: a, kind: "text", media_type: "text/plain; charset=utf-8", data: "PHN2Zz4=" });
    return json(200, { artifact: a, kind: "image", media_type: "image/png", data: "iVBORw0KGgo=" });
  }
  const ad = pm[2].match(/^\/artifacts\/([^/]+)$/);
  if (ad && method === "DELETE") {
    artifacts[pm[1]] = artifacts[pm[1]].filter((a) => a.id !== ad[1]);
    return new Response(null, { status: 204 });
  }
  const ar = pm[2].match(/^\/artifacts\/([^/]+)\/revisions$/);
  if (ar) {
    const list = (artifacts[pm[1]] ?? []).filter((a) => a.id === ar[1]);
    return list.length ? json(200, { revisions: list }) : json(404, { error: { code: "not_found", message: "not found" } });
  }
  if (pm[2] === "/context") {
    contextCalls.push(url.search);
    const pick = (type: string) => Object.values(store).filter((o) => o.type === type && !o.revs.at(-1)!.removed).map((o) => ({ id: o.id, revision: o.revs.length, title: o.revs.at(-1)!.title, fields: o.revs.at(-1)!.fields, text: o.revs.at(-1)!.body, author: "Client A", created_at: t(1) }));
    return json(200, { project: { id: pm[1], slug: "harbor-survey", name: "Harbor survey" }, search_modes: ["fts5"], max_tokens: Number(url.searchParams.get("max_tokens")), tokens: 321, truncated: true, omitted: 1, handoffs: pick("handoff"), decisions: pick("decision"), findings: pick("finding"), documents: pick("document"), more: [{ id: "x", type: "document", title: "Left-out survey" }] });
  }
  if (pm[2] === "/canvases" && method === "POST") {
    const b = body as { type: string; title: string; canvas: unknown };
    const id = `canvas${Object.keys(store).length}`;
    store[id] = { id, type: b.type, revs: [rev(1, b.title, { author: owner, body: "", fields: { canvas: JSON.stringify(b.canvas) }, created_at: t(50) })] };
    return written({ ...full(store[id], store[id].revs[0]), canvas: b.canvas });
  }
  if (pm[2] === "/history") {
    const all = Object.values(store).flatMap((o) => o.revs.map((r) => summary(o, r)));
    return paged("changes", all);
  }
  if (pm[2] === "/objects" && method === "POST") {
    const b = body as { type: string; title: string; body: string; fields?: Record<string, string>; references?: [] };
    if (b.type === "handoff" && !b.fields?.next_action?.trim()) return invalid("a handoff needs a next_action field");
    let references;
    try {
      references = resolveRefs(store, b.type, b.references);
    } catch (e) {
      return invalid(String(e));
    }
    const id = `new${Object.keys(store).length}`;
    const cited = resolveArtifacts(pm[1], (b as { artifacts?: [] }).artifacts);
    store[id] = { id, type: b.type, revs: [rev(1, b.title, { author: owner, body: b.body, fields: b.fields ?? {}, references, artifacts: cited, created_at: t(50) })] };
    return written(full(store[id], store[id].revs[0]));
  }
  if (pm[2] === "/objects") {
    const type = url.searchParams.get("type") ?? "";
    return json(200, { objects: current().filter((c) => !c.removed && (!type || c.type === type)) });
  }
  if (pm[2] === "/search") {
    const words = (url.searchParams.get("q") ?? "").toLowerCase().split(/\s+/).filter(Boolean);
    const results = Object.values(store)
      .map((o) => ({ o, r: o.revs.at(-1)! }))
      .filter(({ r }) => !r.removed && words.every((w) => `${r.title} ${r.body}`.toLowerCase().includes(w)))
      .map(({ o, r }) => ({ object_id: o.id, type: o.type, title: r.title, revision: r.revision, snippet: r.body, author: r.author, created_at: r.created_at }));
    if (sem.state !== "active" || !semanticHits) return json(200, { results, search_modes: ["fts5"], ...(searchPartial && { partial: true }) });
    // A meaning match: the report contains none of the words.
    const o = store.report;
    const extra = o && !results.some((x) => x.object_id === o.id) ? [{ object_id: o.id, type: o.type, title: o.revs.at(-1)!.title, revision: o.revs.length, snippet: "Gauge G-7 drifts", author: owner, created_at: t(10) }] : [];
    return json(200, { results: [...results, ...extra], search_modes: ["fts5", "semantic"] });
  }
  if (pm[2] === "/citations/outdated") {
    // One item per reference behind its target, by entry; historical entries and finished handoffs are left out.
    const all = Object.values(store).sort((a, b) => a.id.localeCompare(b.id)).flatMap((x) => {
      const c = x.revs.at(-1)!;
      if (c.removed || c.fields.status) return [];
      return (c.references as { object_id: string; cited_revision: number; section?: string }[]).flatMap((ref) => {
        const [pid, home] = Object.entries(byProject).find(([, s]) => s[ref.object_id])!;
        const target = home[ref.object_id];
        const now = target.revs.at(-1)!;
        const other = pid !== pm[1] && projects.find((q) => q.id === pid);
        if (now.removed || target.revs.length <= ref.cited_revision) return [];
        return [{ object_id: x.id, type: x.type, format: c.fields.canvas ? "canvas" : "markdown", title: c.title, revision: x.revs.length, target: { object_id: target.id, type: target.type, title: now.title, ...(ref.section && { section: ref.section }), cited_revision: ref.cited_revision, current_revision: target.revs.length, ...(ref.section && sectionOf(now.body, ref.section) === null && { section_missing: true }), ...(other && { project_id: other.id, project: other.name, project_slug: other.slug }) } }];
      });
    });
    const limit = Number(url.searchParams.get("limit") ?? 100);
    return json(200, { citations: all.slice(0, limit), ...(all.length > limit && { next_after: "more" }) });
  }
  const m = pm[2].match(/^\/objects\/([^/]+)(\/\w+)?$/);
  const o = m && store[m[1]];
  if (!o) return json(404, { error: { code: "not_found", message: "not found" } });
  const n = Number(url.searchParams.get("revision")) || o.revs.length;
  const r = o.revs[n - 1];
  switch (m[2]) {
    case undefined:
      await new Promise((done) => setTimeout(done, 20)); // network latency: the view renders while loading
      return json(200, full(o, r));
    case "/revisions": {
      if (method === "GET") return json(200, { revisions: o.revs.map((x) => summary(o, x)) });
      const b = body as { expected_revision: number; title: string; body: string; fields?: Record<string, string>; references?: unknown[] };
      const cur = o.revs.length;
      if (b.expected_revision !== cur) {
        const by = o.revs[cur - 1].author.name;
        return json(409, { error: { code: "conflict", message: `conflict: expected revision ${b.expected_revision} but the object is at revision ${cur} by ${by}`, current_revision: cur } });
      }
      if (o.type === "handoff" && !b.fields?.next_action?.trim()) return invalid("a handoff needs a next_action field");
      // Like the server, a new replacement is cited even if the request leaves it out.
      const given = (b.references ?? []) as { object_id: string }[];
      const by = b.fields?.replaced_by;
      let references;
      try {
        references = resolveRefs(store, o.type, (by && !given.some((x) => x.object_id === by) ? [...given, { object_id: by }] : given) as []);
      } catch (e) {
        return invalid(String(e));
      }
      const cited = resolveArtifacts(pm[1], (b as { artifacts?: [] }).artifacts);
      o.revs.push(rev(cur + 1, b.title, { author: owner, body: b.body, fields: b.fields ?? {}, references, artifacts: cited, created_at: t(50 + cur) }));
      return written(full(o, o.revs[cur]));
    }
    case "/canvas": {
      type CEl = { id: string; kind: string; text?: string; object_id?: string; revision?: number; section?: string };
      const decoded = (x: Rev) => JSON.parse(x.fields.canvas) as { version: number; elements: CEl[] };
      const view = (x: Rev) => ({ ...full(o, x), fields: {}, canvas: decoded(x) });
      if (method === "GET") return json(200, view(r));
      const b = body as { expected_revision: number; title?: string; upsert?: CEl[]; delete?: string[] };
      const cur = o.revs.length;
      if (b.expected_revision !== cur) {
        return json(409, { error: { code: "conflict", message: `conflict: expected revision ${b.expected_revision} but the object is at revision ${cur} by ${o.revs[cur - 1].author.name}`, current_revision: cur } });
      }
      const els = decoded(o.revs[cur - 1]).elements.filter((e) => !b.delete?.includes(e.id));
      for (const e of b.upsert ?? []) {
        const i = els.findIndex((x) => x.id === e.id);
        if (i >= 0) els[i] = e;
        else els.push(e);
      }
      let references;
      try {
        references = resolveRefs(store, o.type, els.filter((e) => e.kind === "card").map((e) => ({ object_id: e.object_id!, revision: e.revision, section: e.section })));
      } catch (e) {
        return invalid(String(e));
      }
      const text = els.map((e) => e.text?.trim()).filter(Boolean).join("\n\n");
      o.revs.push(rev(cur + 1, b.title || o.revs[cur - 1].title, { author: owner, body: text, fields: { canvas: JSON.stringify({ version: 1, elements: els }) }, references, created_at: t(50 + cur) }));
      return written(view(o.revs[cur]));
    }
    case "/citations":
      return json(200, {
        citations: citing(o.id).map(({ pid, x, r: c, cites }) => {
          const other = pid !== pm[1] && projects.find((q) => q.id === pid);
          return { object_id: x.id, type: x.type, format: "markdown", title: c.title, revision: c.revision, cited_revision: cites.cited_revision, outdated: cites.cited_revision < o.revs.length, ...(other && { project_id: other.id, project: other.name, project_slug: other.slug }) };
        }),
      });
    case "/section": {
      const name = url.searchParams.get("name")!;
      const content = sectionOf(r.body, name);
      if (content === null) return json(404, { error: { code: "not_found", message: `not found: section "${name}" in revision ${n}` } });
      return json(200, { object_id: o.id, title: r.title, section: url.searchParams.get("name"), revision: n, current_revision: o.revs.length, content });
    }
    case "/restore": {
      const b = body as { expected_revision: number; revision: number };
      const cur = o.revs.length;
      if (conflictOnce) {
        conflictOnce = false;
        o.revs.push(rev(cur + 1, "Replace gauge G-7 by April", { author: clientA, created_at: t(30) }));
      }
      if (b.expected_revision !== o.revs.length) {
        return json(409, { error: { code: "conflict", message: `conflict: expected revision ${cur} but the object is at revision ${o.revs.length} by Client A`, current_revision: o.revs.length } });
      }
      o.revs.push({ ...o.revs[b.revision - 1], revision: cur + 1, action: "update", undoes: undefined, author: owner, created_at: t(41) });
      return written(full(o, o.revs[cur]));
    }
    case "/delete": {
      const n = o.revs.length;
      if (conflictOnce) {
        conflictOnce = false;
        return json(409, { error: { code: "conflict", message: "conflict: it is at another revision by Client A", current_revision: n } });
      }
      o.revs.push({ ...o.revs[n - 1], revision: n + 1, action: "delete", removed: true, author: owner, created_at: t(57) });
      return written(full(o, o.revs[n]));
    }
    case "/undo": {
      await new Promise((done) => setTimeout(done, 50));
      const latest = o.revs.length;
      if (conflictOnce) {
        conflictOnce = false;
        o.revs.push(rev(latest + 1, "Replace gauge G-7 by April", { author: clientA, created_at: t(30) }));
      }
      if ((body as { expected_revision: number }).expected_revision !== o.revs.length) {
        const cur = o.revs.length;
        return json(409, { error: { code: "conflict", message: `conflict: expected revision ${latest} but the object is at revision ${cur} by Client A`, current_revision: cur } });
      }
      const prev = latest === 1 ? { ...o.revs[0], removed: true } : { ...o.revs[latest - 2] };
      o.revs.push({ ...prev, revision: latest + 1, action: "undo", undoes: latest, author: owner, created_at: t(40) });
      return json(201, full(o, o.revs[latest]));
    }
  }
  return json(404, { error: { code: "not_found", message: "not found" } });
}

// Stands in for the browser WebSocket: tests play the server's side of /api/v1/live.
class FakeSocket {
  static all: FakeSocket[] = [];
  static autoOpen = true; // false: the test opens each socket itself
  sent: string[] = [];
  closedWith?: number;
  onopen?: () => void;
  onmessage?: (m: { data: string }) => void;
  onclose?: (e: { code: number }) => void;
  constructor(readonly url: string) {
    FakeSocket.all.push(this);
    if (FakeSocket.autoOpen) queueMicrotask(() => this.onopen?.());
  }
  send(data: string) {
    this.sent.push(data);
  }
  close(code = 1000) {
    this.closedWith = code;
  }
  serve(msg: object) {
    act(() => this.onmessage?.({ data: JSON.stringify(msg) }));
  }
  drop(code: number) {
    act(() => this.onclose?.({ code }));
  }
}
const socket = () => FakeSocket.all.at(-1)!;
const change = (e: object) => socket().serve({ type: "change", ...e });
async function liveReady() {
  await waitFor(() => expect(socket().sent).toHaveLength(1));
  socket().serve({ type: "ready" });
}

beforeEach(() => {
  seed();
  historyPage = 100;
  searchPartial = false;
  FakeSocket.all = [];
  FakeSocket.autoOpen = true;
  vi.stubGlobal("WebSocket", FakeSocket);
  calls = [];
  conflictOnce = false;
  delays = {};
  idem = {};
  dropNext = false;
  gates = {};
  oidc = { enabled: false, session: false };
  authCalls = [];
  catalog = [];
  sem = { state: "disabled", epoch: 0, tested: {}, last: {} };
  testResult = {};
  testGate = undefined;
  semanticHits = true;
  semanticDown = false;
  artifacts = {
    p1: [
      { id: "a1", revision: 1, current_revision: 2, filename: "gauge-chart.png", declared_media_type: "image/png", digest: "ab".repeat(32), size: 2048, author: clientA, created_at: t(4) },
      { id: "a1", revision: 2, current_revision: 2, filename: "gauge-chart.png", declared_media_type: "image/png", digest: "cd".repeat(32), size: 3_500_000, author: clientA, created_at: t(12) },
    ],
  };
  contextCalls = [];
  contents = {};
  grantOrigin = "http://artifacts.localhost:8081";
  artifactPage = { visibility: "private", title: "", description: "" };
  grantTtl = 300_000;
  globals = [];
  vi.stubGlobal("fetch", vi.fn(fakeFetch));
});
afterEach(() => {
  vi.useRealTimers();
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  delete document.documentElement.dataset.theme;
  localStorage.clear();
  sessionStorage.clear();
  forgetPrefs();
  history.replaceState(null, "", "/");
});

// Home is the landing page; most tests work inside the first project, so they arrive by its address, unless they set one.
const atProject = () => location.pathname + location.hash === "/" && projects.length && history.replaceState(null, "", "/p/harbor-survey");
async function signIn(token = "owner-token", strict = false) {
  atProject();
  const user = userEvent.setup();
  render(<App />, { reactStrictMode: strict }); // main.tsx renders in StrictMode
  await user.type(await screen.findByLabelText("Owner token"), token);
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  return user;
}

type User = ReturnType<typeof userEvent.setup>;

// A shared or private note comes from + New in Documents; decisions, findings and handoffs from their place in Memory.
async function newObject(user: User, noun: string) {
  await backToList(user);
  if (noun === "document" || noun === "private note") {
    await user.click(await screen.findByRole("button", { name: "New" }));
    await user.click(screen.getByRole("button", { name: /^Note/ }));
    if (noun === "document") await user.click(screen.getByRole("radio", { name: /Shared/ }));
    return;
  }
  await goSection(user, "Memory");
  await user.click(await screen.findByRole("button", { name: `New ${noun}` }));
}

async function goSection(user: User, name: string) {
  const tab = await within(await screen.findByRole("navigation", { name: "Project sections" })).findByRole("button", { name });
  if (tab.getAttribute("aria-current") !== "page") await user.click(tab);
}

// Settings live behind the header button: Account (sign out, appearance and connections), Data, Search and Trash.
async function openSettings(user: User, tab: "Account" | "Data" | "Search" | "Trash") {
  await user.click(screen.getByRole("button", { name: "Settings" }));
  await user.click(within(screen.getByRole("navigation", { name: "Settings sections" })).getByRole("button", { name: tab }));
}

async function signOutNow(user: User) {
  if (!screen.queryByRole("button", { name: "Sign out" })) await user.click(screen.getByRole("button", { name: "Your menu" }));
  await user.click(screen.getByRole("button", { name: "Sign out" }));
}

// One view at a time: an open entry or editor hides the list, and its Back link (always its first button) leaves it.
async function backToList(user: User) {
  const entry = screen.queryByRole("region", { name: "Revision detail" });
  if (entry) await user.click(within(entry).getAllByRole("button")[0]);
}

// Opens a change from the Activity view, which also lists historical and removed revisions.
async function openChange(user: User, title: RegExp) {
  await backToList(user);
  await goSection(user, "Activity");
  const items = await screen.findAllByRole("button", { name: title });
  await user.click(items[0]);
  return screen.findByRole("heading", { level: 1, name: title });
}

// Projects are chosen from the menu in the header.
async function openProjects(user: User) {
  await user.click(screen.getByRole("button", { name: /^(Project:|Choose project)/ }));
  return screen.getByRole("list", { name: "Projects" });
}
async function switchProject(user: User, name: RegExp) {
  await user.click(await within(await openProjects(user)).findByRole("button", { name }));
}

// The revision history, with undo, is folded under the entry.
async function openHistory(user: User) {
  const summary = await screen.findByText("Revision history");
  if (!summary.closest("details")!.open) await user.click(summary);
}

test("rejects client and unknown tokens and keeps nothing in storage", async () => {
  const user = await signIn("client-token");
  expect((await screen.findByRole("alert")).textContent).toContain("belongs to the client “Client A”");
  expect((screen.getByLabelText("Owner token") as HTMLInputElement).value).toBe("");
  await user.type(screen.getByLabelText("Owner token"), "nope");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  expect(await screen.findByText("Token not recognised or revoked.")).toBeTruthy();
  expect(localStorage.length + sessionStorage.length).toBe(0);
  expect(document.cookie).toBe("");
});

test("shows activity, handoff fields and cited versus current section, rendering text safely", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" }); // the first project opens by itself
  await openChange(user, /Decide G-7 replacement/);

  expect(document.querySelector("img")).toBeNull();
  expect(screen.getAllByText(/<img src=x onerror=alert\(1\)>/).length).toBeGreaterThan(0);
  expect(screen.getByText("Request quote from Brightwater Marine")).toBeTruthy();
  expect(screen.getByText("Finding and decision recorded")).toBeTruthy();
  expect(screen.getByText("Cited r1")).toBeTruthy();
  expect(screen.getByText("Current r2")).toBeTruthy();
  expect(screen.getByText("Newer revision exists")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Compare section" }));
  const cited = await screen.findByRole("figure", { name: "Cited r1" });
  const current = screen.getByRole("figure", { name: "Current r2" });
  expect(await within(cited).findByText("Gauge G-7 drifts 4 mm per month.")).toBeTruthy();
  expect(await within(current).findByText("Gauge G-7 drifts 9 mm per month.")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Open r1" }));
  expect(await screen.findByText(/Earlier revision. The current revision is r2./)).toBeTruthy();
  expect(screen.getByText(/drifts 4 mm/)).toBeTruthy();
});

test("undo needs confirmation, sends expected_revision and shows the result", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await openHistory(user);
  await user.click(await screen.findByRole("button", { name: "Undo r2…" }));
  const dialog = screen.getByRole("alertdialog");
  expect(dialog.textContent).toContain("Adds r3 with the content of r1");
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(calls.some((c) => c.method === "POST")).toBe(false);

  await user.click(screen.getByRole("button", { name: "Undo r2…" }));
  const historyCalls = calls.filter((c) => c.path.endsWith("/history")).length;
  await user.click(screen.getByRole("button", { name: "Confirm undo of r2" }));
  expect((await screen.findByRole("status")).textContent).toBe("Undid r2. r3 is now current.");
  const post = calls.find((c) => c.method === "POST")!;
  expect(post.path).toBe("/projects/p1/objects/report/undo");
  expect(post.body).toEqual({ expected_revision: 2 });
  expect(post.headers["Idempotency-Key"]).toMatch(/^ui-undo-/);
  await waitFor(() => expect(calls.filter((c) => c.path.endsWith("/history")).length).toBeGreaterThan(historyCalls));
  expect(await screen.findByText("r3 of r3")).toBeTruthy();
  // The result stays visible once the new revision has loaded.
  expect(screen.getByRole("status").textContent).toBe("Undid r2. r3 is now current.");
});

test("an earlier revision is restored as a new one, which is shown with a message", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await openHistory(user);
  expect(screen.queryByRole("button", { name: "Restore this revision" })).toBeNull(); // the current one
  await user.click(within(detailPane()).getByRole("button", { name: "r1 created" }));
  await user.click(await screen.findByRole("button", { name: "Restore this revision" }));
  expect(await screen.findByText("r3 of r3")).toBeTruthy();
  expect(screen.getByRole("status").textContent).toBe("r1 restored as r3.");
  const post = calls.find((c) => c.method === "POST")!;
  expect(post.path).toBe("/projects/p1/objects/report/restore");
  expect(post.body).toEqual({ expected_revision: 2, revision: 1 });
  expect(post.headers["Idempotency-Key"]).toMatch(/^ui-restore-/);
  expect(screen.queryByRole("button", { name: "Restore this revision" })).toBeNull();
});

test("an earlier revision is not restored over a change that came first", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await openHistory(user);
  await user.click(within(detailPane()).getByRole("button", { name: "r1 created" }));
  conflictOnce = true;
  await user.click(await screen.findByRole("button", { name: "Restore this revision" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Another change came first");
  await user.click(screen.getByRole("button", { name: "Load latest revision" }));
  expect(await screen.findByText("r3 of r3")).toBeTruthy();
  expect(screen.queryByText(/restored as/)).toBeNull();
});

test("an entry in the trash offers no revision to restore", async () => {
  const user = await signIn();
  await openChange(user, /Replace gauge G-7/);
  await openHistory(user);
  await user.click(await screen.findByRole("button", { name: "r1 created" }));
  expect(await screen.findByText(/Earlier revision/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Restore this revision" })).toBeNull();
});

test("an earlier revision of a global entry is restored as a new one", async () => {
  seedGlobal();
  globals[0].revs.push({ ...globals[0].revs.at(-1)!, title: "Search remotely" });
  const n = globals[0].revs.length;
  history.replaceState(null, "", `/#/global/${GLOBAL_ID}/r1`);
  const user = await signIn();
  await user.click(await screen.findByRole("button", { name: "Restore this revision" }));
  expect(await screen.findByText(`r1 restored as r${n + 1}.`)).toBeTruthy();
  expect(await screen.findByText(`r${n + 1} of r${n + 1}`)).toBeTruthy();
  const post = calls.find((c) => c.method === "POST")!;
  expect(post.path).toBe(`/global/entries/${GLOBAL_ID}/restore-revision`);
  expect(post.body).toEqual({ expected_revision: n, revision: 1 });
});

test("switching objects quickly offers only the new object's actions, which work on the first click", async () => {
  const user = await signIn();
  await user.click((await screen.findAllByRole("button", { name: /Tide gauge review/ }))[0]);
  await backToList(user);
  await user.click(screen.getByRole("button", { name: "Activity" }));
  await user.click((await screen.findAllByRole("button", { name: /Replace gauge G-7/ }))[0]);
  // Nothing from the report is offered while the decision loads.
  expect(screen.queryByRole("button", { name: "Undo r2…" })).toBeNull();
  await openHistory(user);
  await user.click(await screen.findByRole("button", { name: "Restore" }));
  await screen.findByText("r3 of r3");
  expect(calls.filter((c) => c.method === "POST").map((c) => c.path)).toEqual(["/trash/decision/restore"]);
});

test("an undo that finishes after switching objects does not switch back", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  const undo = deferred();
  gates = { "POST /projects/p1/objects/report/undo": undo.promise };
  await openHistory(user);
  await user.click(await screen.findByRole("button", { name: "Undo r2…" }));
  await user.click(screen.getByRole("button", { name: "Confirm undo of r2" }));
  expect(await openChange(user, /Decide G-7 replacement/)).toBeTruthy();
  expect(objects.report.revs).toHaveLength(2); // the undo is still held, so the switch came first
  const histories = calls.filter((c) => c.path.endsWith("/history")).length;
  undo.resolve();
  await waitFor(() => expect(objects.report.revs).toHaveLength(3));
  // The activity reload follows the undo's result in the same step that decides whether to switch back.
  await waitFor(() => expect(calls.filter((c) => c.path.endsWith("/history")).length).toBeGreaterThan(histories));
  const detail = screen.getByRole("region", { name: "Revision detail" });
  expect(within(detail).getByRole("heading", { level: 1 }).textContent).toMatch(/Decide G-7 replacement/);
  expect(screen.queryByText(/Undid r2/)).toBeNull();
});

test("an entry in the trash offers only to restore it", async () => {
  const user = await signIn();
  await openChange(user, /Replace gauge G-7/);
  expect(await screen.findByText("This entry is in the trash.")).toBeTruthy();
  await openHistory(user);
  expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
  expect(screen.queryByRole("button", { name: "Delete…" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Restore" }));
  expect(await screen.findByRole("button", { name: "r3 restored" })).toBeTruthy();
  expect(await screen.findByText("r3 of r3")).toBeTruthy();
  expect(screen.queryByText("This entry is in the trash.")).toBeNull();
  expect(objects.decision.revs[2].removed).toBe(false);
});

test("an entry is deleted from its page or its row, and the notice takes it back", async () => {
  const real = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    const res = await real(input, init);
    if (!/\/objects\/report(\?.*)?$/.test(String(input))) return res;
    return json(200, { ...((await res.json()) as object), cited_by: 2 });
  });
  const user = await signIn();
  await user.click(await screen.findByRole("button", { name: /Tide gauge review/ }));
  await user.click(await screen.findByRole("button", { name: "Delete…" }));
  const ask = screen.getByRole("alertdialog", { name: "Move Tide gauge review to the trash?" });
  expect(document.activeElement).toBe(ask);
  expect(ask.textContent).toContain("2 entries cite it.");
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("alertdialog")).toBeNull();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Delete…" }));
  await user.click(screen.getByRole("button", { name: "Delete…" }));
  await user.click(screen.getByRole("button", { name: "Move to trash" }));
  expect(await screen.findByText("Moved Tide gauge review to the trash.")).toBeTruthy();
  expect(calls.find((c) => c.path === "/projects/p1/objects/report/delete")).toMatchObject({ method: "POST", body: { expected_revision: 2 }, headers: { "Idempotency-Key": "ui-delete-report-2" } });
  await waitFor(() => expect(within(projectPane()).queryByRole("button", { name: /Tide gauge review/ })).toBeNull()); // back in the list
  await user.click(screen.getByRole("button", { name: "Undo" }));
  expect(await screen.findByText("Restored Tide gauge review.")).toBeTruthy();
  const row = (await within(projectPane()).findByRole("button", { name: /Tide gauge review/ })).closest("li")!;

  // From the row, with a change made meanwhile.
  conflictOnce = true;
  await user.click(within(row).getByRole("button", { name: "Delete…" }));
  await user.click(screen.getByRole("button", { name: "Move to trash" }));
  expect((await screen.findByRole("alert")).textContent).toContain("changed meanwhile");
  await user.click(screen.getByRole("button", { name: "Move to trash" }));
  expect(await screen.findByText("Moved Tide gauge review to the trash.")).toBeTruthy();
  await openSettings(user, "Trash");
  expect((await screen.findByRole("list", { name: "Trash" })).textContent).toContain("Note deleted by Owner");
});

test("several entries are chosen in the list and deleted together, and the trash filters them by type", async () => {
  seedGlobal();
  globals[0].revs.push({ ...globals[0].revs.at(-1)!, action: "remove", removed: true });
  const user = await signIn();
  await screen.findByRole("button", { name: /Tide gauge review/ });
  await user.click(screen.getByRole("button", { name: "Select" }));
  const bar = screen.getByRole("group", { name: "Selection" });
  expect(within(bar).getByRole<HTMLButtonElement>("button", { name: "Delete…" }).disabled).toBe(true);
  await user.click(screen.getByRole("checkbox", { name: "Budget worries" })); // the title is its label: the row does not open
  expect(within(bar).getByRole("status").textContent).toBe("1 selected");
  await user.click(within(bar).getByRole("button", { name: "Select all" }));
  await user.click(within(bar).getByRole("button", { name: "Delete…" }));
  await user.click(within(screen.getByRole("alertdialog", { name: "Move 2 entries to the trash?" })).getByRole("button", { name: "Move to trash" }));
  expect(await screen.findByText("Moved 2 entries to the trash.")).toBeTruthy();
  expect(await screen.findByText(/No notes or canvases yet/)).toBeTruthy();
  expect(screen.queryByRole("group", { name: "Selection" })).toBeNull();

  await openSettings(user, "Trash");
  const list = await screen.findByRole("list", { name: "Trash" });
  expect(within(list).getAllByRole("listitem")).toHaveLength(4);
  await user.selectOptions(screen.getByRole("combobox", { name: "Show" }), "Global");
  expect(within(screen.getByRole("list", { name: "Trash" })).getAllByRole("listitem")).toHaveLength(1);
  await user.selectOptions(screen.getByRole("combobox", { name: "Show" }), "Notes and canvases");
  await user.click(screen.getByRole("button", { name: "Delete Budget worries for good…" }));
  expect(screen.getByRole("alertdialog").textContent).toContain("keep only its title");
  await user.click(screen.getByRole("button", { name: "Delete for good" }));
  expect(await screen.findByText("Deleted Budget worries for good.")).toBeTruthy();
});

test("a conflicting change is reported and the latest revision can be loaded", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  conflictOnce = true;
  await openHistory(user);
  await user.click(await screen.findByRole("button", { name: "Undo r2…" }));
  await user.click(screen.getByRole("button", { name: "Confirm undo of r2" }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("at revision 3 by Client A");
  await user.click(within(alert).getByRole("button", { name: "Load latest revision" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Replace gauge G-7 by April" })).toBeTruthy();
  expect(await screen.findByRole("button", { name: "Undo r3…" })).toBeTruthy();
  expect(objects.report.revs).toHaveLength(3);
});

test("sign out forgets the session", async () => {
  const user = await signIn();
  await signOutNow(user);
  expect(screen.getByLabelText("Owner token")).toBeTruthy();
  expect(screen.getByRole("status").textContent).toContain("Signed out");
});

const detailPane = () => screen.getByRole("region", { name: "Revision detail" });
const projectPane = () => screen.getByRole("region", { name: /Harbor survey|Pier repairs|Field notes/ });

test("the new project address works before the first project exists", async () => {
  projects = [];
  history.replaceState(null, "", "/#/new-project");
  await signIn();
  await screen.findByRole("heading", { level: 1, name: "New project" });
  expect(screen.getByRole("form", { name: "New project" })).toBeTruthy();
  expect(screen.getByLabelText("Slug")).toBeTruthy();
});

test("first use offers project creation with slug validation and conflicts", async () => {
  projects = [];
  const user = await signIn();
  expect(await screen.findByRole("heading", { name: "Create your first project" })).toBeTruthy();
  expect(screen.getByRole("heading", { level: 1, name: "Home" })).toBeTruthy(); // Home, even without projects
  const name = screen.getByLabelText("Name");
  const slug = screen.getByLabelText("Slug") as HTMLInputElement;
  await waitFor(() => expect(document.activeElement).toBe(name));
  await user.type(name, "Café Notes: 2027");
  expect(slug.value).toBe("cafe-notes-2027");

  await user.clear(slug);
  await user.type(slug, "Bad_Slug");
  await user.click(screen.getByRole("button", { name: "Create project" }));
  expect(screen.getByText("Use 1 to 64 lowercase letters, digits or inner hyphens.")).toBeTruthy();
  expect(document.activeElement).toBe(slug);
  await user.clear(slug);
  await user.type(slug, "0190b2a0-0000-7000-8000-000000000000");
  await user.click(screen.getByRole("button", { name: "Create project" }));
  expect(screen.getByText("A slug cannot have the shape of a UUID.")).toBeTruthy();
  expect(calls.some((c) => c.method === "POST")).toBe(false);

  projects.push({ id: "p9", slug: "taken", name: "Taken" });
  await user.clear(slug);
  await user.type(slug, "taken");
  await user.click(screen.getByRole("button", { name: "Create project" }));
  expect(await screen.findByText("The slug “taken” is already used. Choose another.")).toBeTruthy();
  expect(slug.getAttribute("aria-invalid")).toBe("true");

  await user.clear(slug);
  await user.type(slug, "field-notes");
  await user.click(screen.getByRole("button", { name: "Create project" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Café Notes: 2027" })).toBeTruthy();
  expect(calls.filter((c) => c.method === "POST").at(-1)!.body).toEqual({ slug: "field-notes", name: "Café Notes: 2027" });
  expect(await screen.findByText(/No notes or canvases yet\./)).toBeTruthy();
  expect(location.pathname).toBe("/p/field-notes/documents");
  const list = await openProjects(user);
  await waitFor(() => expect(within(list).getByRole("button", { name: /Café Notes: 2027/ }).getAttribute("aria-current")).toBe("true"));
});

const GLOBAL_ID = "0190b2a0-0000-7000-8000-00000000000a";
const seedGlobal = () =>
  (globals = [
    {
      id: GLOBAL_ID,
      kind: "decision",
      revs: [
        { title: "Search locally first", body: "Old text.", author: owner, created_at: t(30) },
        { title: "Search locally first", body: "## Why\n\nQueries stay **on this machine** unless the owner opts in.", author: owner, created_at: t(40) },
      ],
    },
  ]);
const home = () => screen.getByRole("region", { name: "Home" });
const map = () => screen.getByRole("group", { name: "Workspace map" });

test("Home is the landing page: spaces, where work stopped and what changed last, with the map beside the spaces", async () => {
  seedGlobal();
  history.replaceState(null, "", "/#/"); // Home's own address; the helper would otherwise open the first project
  const user = await signIn();
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  expect(location.pathname).toBe("/");
  expect(screen.getByRole("button", { name: "Choose project" }).textContent).toMatch(/^Projects/);
  await waitFor(() => expect(calls.some((c) => c.path === "/overview")).toBe(true));
  expect(calls.some((c) => c.path.startsWith("/projects/p1/objects"))).toBe(false); // Home reads only the bounded overview

  // The spaces: Global first, then every project, with what each holds.
  const spaces = within(await within(home()).findByRole("region", { name: "Spaces" }));
  await spaces.findAllByText("1 item");
  expect(within(spaces.getAllByRole("list")[0]).getAllByRole("link").map((a) => [a.querySelector("span")?.textContent, a.getAttribute("href")])).toEqual([
    ["Global", "/global"],
    ["Harbor survey", "/p/harbor-survey/documents"],
    ["Pier repairs", "/p/pier-repairs/documents"],
  ]);
  // Where work stopped, then the rest by recency; no revoked or connected client clutters it.
  expect(within(within(home()).getByRole("region", { name: "Continue" })).getAllByRole("link").map((a) => a.getAttribute("href"))).toEqual(["/p/harbor-survey/memory/handoff/r1"]);
  const recent = within(within(home()).getByRole("region", { name: "Recent" })).getAllByRole("link");
  expect(recent[0].textContent).toBe("Search locally first, Decision");
  expect(recent[0].getAttribute("href")).toBe(`/global/${GLOBAL_ID}`);
  expect(within(home()).queryByText(/No agent is connected yet/)).toBeNull();

  // The map: a hub per project and for Global, every current item, and the one stored reference between them.
  const m = await waitFor(map);
  const names = within(m).getAllByRole("link").map((a) => a.getAttribute("aria-label"));
  expect(names).toEqual(expect.arrayContaining(["Harbor survey, project", "Pier repairs, project", "Global, shared by every project", "Tide gauge review, Note in Harbor survey", "Pier 4 pilings show scour, Finding in Pier repairs", "gauge-chart.png, Artifact in Harbor survey", "Search locally first, Decision in Global"]));
  expect(names.some((n) => n?.startsWith("Replace gauge G-7"))).toBe(false); // removed entries are not mapped
  expect(m.querySelectorAll("path.ref")).toHaveLength(1); // the handoff cites the report
  expect(m.querySelectorAll("path.member")).toHaveLength(names.length - 3);

  // A node opens its entry at the mapped revision, in its section; the browser's Back returns to Home.
  await user.click(within(m).getByRole("link", { name: "Tide gauge review, Note in Harbor survey" }));
  expect(await within(await screen.findByRole("region", { name: "Revision detail" })).findByText("r2 of r2")).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/documents/report/r2");
  expect(screen.getByRole("button", { name: "Project: Harbor survey" })).toBeTruthy();
  history.back();
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  expect(calls.filter((c) => c.path === "/overview" && c.query)).toHaveLength(0); // the map draws what Home loaded
  // An artifact node opens the artifact; a project hub opens the project.
  await user.click(within(await waitFor(map)).getByRole("link", { name: "gauge-chart.png, Artifact in Harbor survey" }));
  expect(await screen.findByRole("heading", { level: 1, name: "gauge-chart.png" })).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/artifacts/artifact/a1");
  history.back();
  await user.click(within(await waitFor(map)).getByRole("link", { name: "Pier repairs, project" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();
  expect(location.pathname).toBe("/p/pier-repairs/artifacts"); // the section stays, as with the project menu
});

test("the map draws every loaded item, zooms, and follows the space pointed at", async () => {
  byProject.p1 = { ...objects };
  for (let i = 0; i < 30; i++) byProject.p1[`n${i}`] = { id: `n${i}`, type: "document", revs: [rev(1, `Extra note ${i}`, { created_at: t(-1 - i) })] };
  history.replaceState(null, "", "/#/map"); // the map's address, from when it was a page, leads Home
  const user = await signIn();
  const m = await waitFor(map);
  expect(location.pathname).toBe("/");
  expect(within(m).getAllByRole("link", { name: /^Extra note/ })).toHaveLength(30);
  const place = () => m.querySelector("g")!.getAttribute("transform");
  const start = place();
  const fit = screen.getByRole("button", { name: "Fit everything" }) as HTMLButtonElement;
  expect(fit.disabled).toBe(true);
  await user.click(screen.getByRole("button", { name: "Zoom in" }));
  expect(place()).not.toBe(start);
  await user.click(fit);
  expect(place()).toBe(start);
  // A page already scrolling goes on past the map, unless Ctrl is held, as a pinch sends. Otherwise the wheel zooms.
  const wheel = (ctrlKey: boolean) => {
    const e = new WheelEvent("wheel", { deltaY: -200, ctrlKey, bubbles: true, cancelable: true });
    act(() => void m.dispatchEvent(e));
    return e.defaultPrevented;
  };
  window.dispatchEvent(new Event("scroll"));
  expect(wheel(false)).toBe(false);
  expect(fit.disabled).toBe(true);
  expect(wheel(true)).toBe(true);
  expect(fit.disabled).toBe(false);
  await user.click(fit);
  await new Promise((r) => setTimeout(r, 300));
  expect(wheel(false)).toBe(true);
  expect(fit.disabled).toBe(false);

  const spaces = within(screen.getByRole("region", { name: "Spaces" }));
  const dim = (name: string) => within(m).getByRole("link", { name }).classList.contains("dim");
  await user.hover(spaces.getAllByRole("link", { name: /^Harbor survey/ })[0]);
  expect(dim("Harbor survey, project")).toBe(false);
  expect(dim("Pier repairs, project")).toBe(true);
  await user.unhover(spaces.getAllByRole("link", { name: /^Harbor survey/ })[0]);
  expect(dim("Pier repairs, project")).toBe(false);
});

test("Account turns the map off, and Home keeps its spaces", async () => {
  history.replaceState(null, "", "/#/settings/account");
  const user = await signIn();
  const choice = (await screen.findByRole("checkbox", { name: "Show the map beside the spaces" })) as HTMLInputElement;
  expect(choice.checked).toBe(true);
  await user.click(choice);
  expect(localStorage.getItem("cellar-map")).toBe("off");
  await user.click(screen.getByRole("link", { name: "Home" }));
  expect(await screen.findByRole("region", { name: "Recent" })).toBeTruthy();
  expect(screen.queryByRole("group", { name: "Workspace map" })).toBeNull();
  expect(within(screen.getByRole("region", { name: "Spaces" })).getByRole("link", { name: /^Harbor survey/ })).toBeTruthy();
  await openSettings(user, "Account");
  await user.click(screen.getByRole("checkbox", { name: "Show the map beside the spaces" }));
  expect(localStorage.getItem("cellar-map")).toBeNull();
  await user.click(screen.getByRole("link", { name: "Home" }));
  expect(await waitFor(map)).toBeTruthy();
});

test("Home shows loading, empty and error states, retries, and follows live changes", async () => {
  byProject = { p1: {}, p2: {} };
  artifacts = {};
  clients = [];
  let fail = true;
  const real = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (input, init) => (fail && String(input).endsWith("/api/v1/overview") ? json(500, { error: { code: "internal", message: "internal error" } }) : real(input, init)));
  history.replaceState(null, "", "/#/"); // Home's own address; the helper would otherwise open the first project
  const user = await signIn();
  expect((await screen.findAllByText(/^Could not load recent updates: internal error/)).length).toBe(1);
  fail = false;
  await user.click(within(home()).getAllByRole("button", { name: "Try again" })[0]);
  expect(await screen.findAllByText("Empty")).toHaveLength(3); // Global and both projects
  expect(screen.getByRole("link", { name: "Connect the first one" }).getAttribute("href")).toBe("/settings/account");

  await liveReady();
  const loads = (path: string) => calls.filter((c) => c.path === path).length;
  const ov = loads("/overview");
  seedGlobal();
  change({ kind: "global", object_id: GLOBAL_ID, revision: 2 });
  expect(await within(home()).findByRole("link", { name: "Search locally first, Decision" })).toBeTruthy();
  expect(loads("/overview")).toBe(ov + 1);
  byProject.p2.pier = { id: "pier", type: "finding", revs: [rev(1, "Pier 4 pilings show scour")] };
  change({ kind: "objects", project_id: "p2", object_id: "pier", revision: 1 });
  expect(await within(home()).findByRole("link", { name: "Pier 4 pilings show scour, Finding" })).toBeTruthy();
  expect(within(map()).getByRole("link", { name: "Pier 4 pilings show scour, Finding in Pier repairs" })).toBeTruthy(); // the map follows too
  expect(loads("/global/entries")).toBe(0); // the overview is all Home reads
});

test("global memory lists entries by kind and reads one at any revision, by address too", async () => {
  seedGlobal();
  history.replaceState(null, "", `/#/global/${GLOBAL_ID}/r1`);
  const user = await signIn();
  expect(await screen.findByRole("heading", { level: 1, name: "Search locally first" })).toBeTruthy();
  expect(screen.getByText("r1 of r2")).toBeTruthy();
  expect(screen.getByText("Old text.")).toBeTruthy();
  await user.click(screen.getByRole("link", { name: "View current" }));
  expect(await screen.findByText("r2 of r2")).toBeTruthy();
  expect(location.pathname).toBe(`/global/${GLOBAL_ID}`);
  expect(screen.getByText("on this machine").tagName).toBe("STRONG"); // Markdown, rendered as React nodes
  await user.click(screen.getByRole("button", { name: "Global" })); // Back
  expect(await screen.findByRole("heading", { level: 1, name: "Global" })).toBeTruthy();
  expect(location.pathname).toBe("/global");
  for (const h of ["Context", "Decisions", "Findings"]) expect(screen.getByRole("heading", { level: 2, name: h })).toBeTruthy();
  expect(screen.getByRole("link", { name: /Search locally first/ })).toBeTruthy();
  // The header menu leads Home and to global memory; an unknown project address on load lands Home.
  await openProjects(user);
  await user.click(screen.getByRole("button", { name: "Home" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  cleanup();
  history.replaceState(null, "", "/#/no-such-project/memory");
  await signIn();
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  await waitFor(() => expect(location.pathname).toBe("/"));
});

const globalPosts = () => calls.filter((c) => c.method === "POST" && c.path.startsWith("/global/"));
const globalPage = () => screen.getByRole("region", { name: "Global entry" });

test("the owner creates a global entry with Edit and Preview, edits it in Read and Edit, and follows its history", async () => {
  history.replaceState(null, "", "/#/global");
  const user = await signIn();
  expect(await screen.findByText(/access decides whether it reads or writes here/)).toBeTruthy();
  await user.click(await screen.findByRole("button", { name: "New" }));
  await user.click(screen.getByRole("button", { name: /^Finding/ }));
  const form = screen.getByRole("form", { name: "New global finding" });
  await user.type(within(form).getByLabelText("Title"), "Gauges drift in winter");
  await user.type(within(form).getByLabelText("Body"), "Drift is **seasonal**.");
  await user.click(within(form).getByRole("button", { name: "Preview" }));
  expect(within(form).getByText("seasonal").tagName).toBe("STRONG");
  expect(within(form).getByRole("button", { name: "Preview" }).getAttribute("aria-pressed")).toBe("true");
  await user.click(within(form).getByRole("button", { name: "Preview" }));
  expect((within(form).getByLabelText("Body") as HTMLTextAreaElement).value).toBe("Drift is **seasonal**.");
  await user.click(within(form).getByRole("button", { name: "Create finding" }));

  expect(await screen.findByRole("heading", { level: 1, name: "Gauges drift in winter" })).toBeTruthy();
  const created = globals[0];
  expect(location.pathname).toBe(`/global/${created.id}`);
  expect(globalPosts()[0]).toMatchObject({ path: "/global/entries", body: { kind: "finding", title: "Gauges drift in winter", body: "Drift is **seasonal**." } });
  expect(globalPosts()[0].headers["Idempotency-Key"]).toMatch(/^ui-global-/);

  // Read shows the saved text while the draft waits in Edit.
  await user.click(within(globalPage()).getByRole("button", { name: "Edit" }));
  const title = within(globalPage()).getByLabelText("Title");
  await user.clear(title);
  await user.type(title, "Gauges drift every winter");
  await user.click(within(globalPage()).getByRole("button", { name: "Read" }));
  expect(screen.getByText(/You have an unsaved draft of this entry/)).toBeTruthy();
  expect(screen.getByRole("heading", { level: 1, name: "Gauges drift in winter" })).toBeTruthy();
  await user.click(within(globalPage()).getByRole("button", { name: "Edit" }));
  expect((within(globalPage()).getByLabelText("Title") as HTMLInputElement).value).toBe("Gauges drift every winter");
  await user.click(within(globalPage()).getByRole("button", { name: "Save revision" }));
  expect(await screen.findByText("Saved as r2.")).toBeTruthy();
  expect(globalPosts()[1]).toMatchObject({ path: `/global/entries/${created.id}/revisions`, body: { expected_revision: 1, title: "Gauges drift every winter" } });
  expect(await screen.findByRole("heading", { level: 1, name: "Gauges drift every winter" })).toBeTruthy();

  await user.click(screen.getByText("Revision history"));
  const revisions = await screen.findByRole("list", { name: "Revisions" });
  await within(revisions).findByRole("link", { name: /r2 updated/ });
  expect(within(revisions).getByRole("link", { name: /r2 updated/ }).getAttribute("aria-current")).toBe("page");
  // Accepting discard on a history link must drop the old editor, even for the same entry ID.
  await user.click(within(globalPage()).getByRole("button", { name: "Edit" }));
  await user.type(within(globalPage()).getByLabelText("Body"), " draft");
  await user.click(within(globalPage()).getByRole("button", { name: "Read" }));
  const discard = vi.spyOn(window, "confirm").mockReturnValue(true);
  await user.click(screen.getByText("Revision history"));
  await user.click(within(await screen.findByRole("list", { name: "Revisions" })).getByRole("link", { name: /r1 created/ }));
  expect(discard).toHaveBeenCalledOnce();
  discard.mockRestore();
  expect(await screen.findByText("r1 of r2")).toBeTruthy();
  expect(location.pathname).toBe(`/global/${created.id}/r1`);
  expect(within(globalPage()).queryByRole("button", { name: "Edit" })).toBeNull(); // only the current revision is edited
});

test("a Global skill needs a name and when to use it, and shows both where agents and the owner look", async () => {
  history.replaceState(null, "", "/#/global");
  const user = await signIn();
  await user.click(await screen.findByRole("button", { name: "New skill" }));
  const form = screen.getByRole("form", { name: "New global skill" });
  expect(within(form).getByText(/opens a reference page/)).toBeTruthy();
  await user.type(within(form).getByLabelText("Name"), "Zeroko");
  await user.type(within(form).getByLabelText("Body"), "Write one module.");
  await user.click(within(form).getByRole("button", { name: "Create skill" }));
  expect(within(form).getByText(/agents choose a skill by this text/)).toBeTruthy();
  expect(document.activeElement).toBe(within(form).getByLabelText("When to use it"));
  expect(globalPosts()).toHaveLength(0);
  await user.type(within(form).getByLabelText("When to use it"), "Deploy a small service");
  await user.click(within(form).getByRole("button", { name: "Create skill" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Zeroko" })).toBeTruthy();
  expect(globalPosts()[0].body).toEqual({ kind: "skill", title: "Zeroko", description: "Deploy a small service", body: "Write one module." });
  expect(within(globalPage()).getByText("Deploy a small service")).toBeTruthy();

  // An edit starts from the stored text and sends all of it.
  await user.click(within(globalPage()).getByRole("button", { name: "Edit" }));
  await user.type(within(globalPage()).getByLabelText("When to use it"), " or a webhook");
  await user.click(within(globalPage()).getByRole("button", { name: "Save revision" }));
  expect(await screen.findByText("Saved as r2.")).toBeTruthy();
  expect(globalPosts()[1].body).toEqual({ expected_revision: 1, title: "Zeroko", description: "Deploy a small service or a webhook", body: "Write one module." });
  await user.click(screen.getByRole("button", { name: "Global" }));
  const skills = await screen.findByRole("region", { name: "Skills" });
  expect(within(skills).getByText("Deploy a small service or a webhook")).toBeTruthy();
});

test("a project keeps its own skills in Memory", async () => {
  const user = await signIn();
  await newObject(user, "skill");
  const form = screen.getByRole("form", { name: "New skill" });
  await user.type(within(form).getByLabelText("Name"), "Release a survey");
  await user.click(within(form).getByRole("button", { name: "Create skill" }));
  expect(within(form).getByText(/agents choose a skill by this text/)).toBeTruthy();
  await user.type(within(form).getByLabelText("When to use it"), "Publish the quarterly survey");
  await user.type(within(form).getByLabelText("Body"), "Check the gauges.");
  await user.click(within(form).getByRole("button", { name: "Create skill" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Release a survey" })).toBeTruthy();
  expect(within(detailPane()).getByText("Publish the quarterly survey")).toBeTruthy();
  const save = calls.find((c) => c.method === "POST" && c.path === "/projects/p1/objects")!;
  expect(save.body).toEqual({ type: "skill", title: "Release a survey", body: "Check the gauges.", fields: { description: "Publish the quarterly survey" } });
  expect(location.pathname).toMatch(/^\/p\/harbor-survey\/memory\//);
});

test("a global entry goes to the trash, leaves the list and comes back", async () => {
  seedGlobal();
  history.replaceState(null, "", `/#/global/${GLOBAL_ID}`);
  const user = await signIn();
  await user.click(await within(await waitFor(globalPage)).findByRole("button", { name: "Delete…" }));
  const ask = screen.getByRole("alertdialog", { name: "Move Search locally first to the trash?" });
  dropNext = true; // applied, but the answer is lost
  await user.click(within(ask).getByRole("button", { name: "Move to trash" }));
  expect((await within(ask).findByRole("alert")).textContent).toContain("Trying again is safe");
  await user.click(within(ask).getByRole("button", { name: "Move to trash" }));
  expect(await screen.findByText("Moved Search locally first to the trash.")).toBeTruthy();
  const [first, retry] = globalPosts();
  expect(first).toMatchObject({ path: `/global/entries/${GLOBAL_ID}/remove`, body: { expected_revision: 2 } });
  expect(retry.headers["Idempotency-Key"]).toBe(first.headers["Idempotency-Key"]);
  expect(globals[0].revs).toHaveLength(3); // the retry was not applied twice
  expect(within(await screen.findByRole("region", { name: "Decisions" })).queryByRole("link", { name: /Search locally first/ })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Undo" }));
  expect(await within(screen.getByRole("region", { name: "Decisions" })).findByRole("link", { name: /Search locally first/ })).toBeTruthy();
});

test("the account keeps the theme and the map: it takes this browser's first, and then rules", async () => {
  localStorage.setItem("cellar-map", "off");
  forgetPrefs();
  const user = await signIn();
  await waitFor(() => expect(preferences).toEqual({ theme: "system", map: false }));
  await openSettings(user, "Account");
  await user.click(screen.getByRole("button", { name: "Dark" }));
  await waitFor(() => expect(preferences).toEqual({ theme: "dark", map: false }));
  await signOutNow(user);

  // Another browser has its own copy: the account's choices replace it.
  localStorage.setItem("cellar-theme", "light");
  document.documentElement.dataset.theme = "light";
  preferences = { theme: "dark", map: true };
  const sent = calls.length;
  await user.type(await screen.findByLabelText("Owner token"), "owner-token{Enter}");
  await waitFor(() => expect(document.documentElement.dataset.theme).toBe("dark"));
  expect(localStorage.getItem("cellar-theme")).toBe("dark");
  expect(localStorage.getItem("cellar-map")).toBeNull();
  expect(calls.slice(sent).some((c) => c.path === "/me/preferences")).toBe(false);
  delete document.documentElement.dataset.theme;
  forgetPrefs();
});

test("a global draft survives other pages, asks before it is dropped, and a concurrent revision stops the save", async () => {
  seedGlobal();
  history.replaceState(null, "", `/#/global/${GLOBAL_ID}`);
  const user = await signIn();
  await liveReady();
  await user.click(await within(globalPage()).findByRole("button", { name: "Edit" }));
  await user.type(within(globalPage()).getByLabelText("Body"), " Mine.");

  // Settings leaves the draft mounted behind it; Back brings it back unchanged.
  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  await openSettings(user, "Account");
  await user.click(within(screen.getByRole("navigation", { name: "Main" })).getByRole("link", { name: "Global" }));
  expect((within(globalPage()).getByLabelText("Body") as HTMLTextAreaElement).value).toMatch(/Mine\.$/);
  expect(ask).not.toHaveBeenCalled();
  // Another entry, the list or signing out would drop it: each asks, and declining keeps it.
  await user.click(within(globalPage()).getAllByRole("button", { name: "Global" })[0]);
  expect(ask).toHaveBeenCalledTimes(1);
  expect(location.pathname).toBe(`/global/${GLOBAL_ID}`);
  await signOutNow(user);
  expect(ask).toHaveBeenCalledTimes(2);
  expect(screen.queryByLabelText("Owner token")).toBeNull();
  await user.click(within(screen.getByRole("navigation", { name: "Main" })).getByRole("link", { name: "Global" }));

  // A revision saved elsewhere is announced and never overwritten.
  globals[0].revs.push({ title: "Search locally first", body: "Their text.", author: clientA, created_at: t(45) });
  change({ kind: "global", object_id: GLOBAL_ID, revision: 3 });
  expect(await screen.findByText(/r3 was saved after r2, the revision your draft is based on/)).toBeTruthy();
  await user.click(within(globalPage()).getByRole("button", { name: "Save revision" }));
  const conflict = await screen.findByRole("alert", { name: "This entry changed while you were editing" });
  expect(await within(conflict).findByText("Their text.")).toBeTruthy();
  expect(globals[0].revs).toHaveLength(3);
  await user.click(within(conflict).getByRole("button", { name: "Keep my draft over r3" }));
  await user.click(within(globalPage()).getByRole("button", { name: "Save revision" }));
  expect(await screen.findByText("Saved as r4.")).toBeTruthy();
  expect(globalPosts().map((c) => (c.body as { expected_revision: number }).expected_revision)).toEqual([2, 3]);
  expect(globals[0].revs[3].body).toMatch(/Mine\.$/);
});

test("Global leads to the connections, where a change of access elsewhere shows up", async () => {
  history.replaceState(null, "", "/#/global");
  const user = await signIn();
  await user.click(await screen.findByRole("link", { name: "Manage access" }));
  expect(location.pathname).toBe("/settings/account");
  expect((await accessOf("Client A")).value).toBe("projects");
  await liveReady();
  clients[0].access = "full";
  change({ kind: "clients" });
  await waitFor(async () => expect((await accessOf("Client A")).value).toBe("full"));
});

test("a project can be created later from the project menu, which filters locally, and Escape cancels", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  const menu = await openProjects(user);
  expect(document.activeElement).toBe(screen.getByRole("searchbox", { name: "Find project" }));
  const sent = calls.length;
  await user.type(screen.getByRole("searchbox", { name: "Find project" }), "pier");
  expect(within(menu).getAllByRole("button").map((b) => b.textContent)).toEqual(["Pier repairspier-repairs"]);
  expect(calls).toHaveLength(sent); // the filter never asks the server
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("list", { name: "Projects" })).toBeNull();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Project: Harbor survey" }));

  await openProjects(user);
  await user.click(await screen.findByRole("button", { name: "New project" }));
  expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "New project" }));
  expect(location.pathname).toBe("/new-project");
  expect(screen.getByRole("form", { name: "New project" })).toBeTruthy();
  screen.getByLabelText("Name").focus();
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("form", { name: "New project" })).toBeNull();
  expect(screen.getByRole("heading", { level: 1, name: "Harbor survey" })).toBeTruthy();

  await openProjects(user);
  await user.click(screen.getByRole("button", { name: "New project" }));
  await user.type(screen.getByLabelText("Name"), "Field notes");
  await user.keyboard("{Enter}");
  expect(await screen.findByRole("heading", { level: 1, name: "Field notes" })).toBeTruthy();
  expect(screen.getByRole("status").textContent).toBe("Created Field notes.");
  expect(calls.filter((c) => c.method === "POST")[0].body).toEqual({ slug: "field-notes", name: "Field notes" });
  // The notice goes with the first entry opened from the new project, and does not come back on the way back.
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "First page");
  await user.click(screen.getByRole("button", { name: "Create note" }));
  await screen.findByText(/^Saved “First page” as r1\.$/);
  await user.click(screen.getByRole("button", { name: "Documents" }));
  await screen.findByRole("heading", { level: 1, name: "Field notes" });
  expect(screen.queryByText("Created Field notes.")).toBeNull();
  for (const name of [/Harbor survey/, /Field notes/]) {
    await switchProject(user, name);
    await screen.findByRole("heading", { level: 1, name });
  }
  expect(screen.queryByText("Created Field notes.")).toBeNull();
});

test("starts on Documents, keeps memory apart without new requests, and follows the address with Back and Forward", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await waitFor(() => expect(location.pathname).toBe("/p/harbor-survey/documents"));
  const nav = screen.getByRole("navigation", { name: "Project sections" });
  expect(within(nav).getAllByRole("button").map((b) => b.textContent)).toEqual(["Documents", "Memory", "Artifacts", "Activity"]);
  expect(within(nav).getByRole("button", { name: "Documents" }).getAttribute("aria-current")).toBe("page");
  // Shared and private notes together; decisions, findings and handoffs live in Memory. Rows carry no IDs or revisions.
  const rows = await within(projectPane()).findAllByRole("button", { name: /Tide gauge review|Budget worries/ });
  expect(rows).toHaveLength(2);
  expect(within(projectPane()).queryByRole("button", { name: /Decide G-7/ })).toBeNull();
  const note = rows.find((r) => r.textContent === "Budget worries")!.closest("li")!;
  expect(within(note).getByText("Private note")).toBeTruthy();
  expect(projectPane().querySelector(".docs")!.textContent).not.toMatch(/\br\d|\breport\b|\bprivate\b/);
  const lists = calls.filter((c) => c.path === "/projects/p1/objects").length;

  await goSection(user, "Memory");
  expect(location.pathname).toBe("/p/harbor-survey/memory");
  expect(screen.getByText("Preview agent context")).toBeTruthy();
  for (const h of ["Handoffs", "Decisions", "Findings"]) expect(screen.getByRole("heading", { level: 2, name: h })).toBeTruthy();
  expect(within(projectPane()).getByRole("button", { name: /Decide G-7 replacement/ })).toBeTruthy();
  expect(within(projectPane()).queryByRole("button", { name: /Replace gauge G-7/ })).toBeNull(); // removed
  expect(calls.filter((c) => c.path === "/projects/p1/objects")).toHaveLength(lists);
  expect(calls.some((c) => c.path.endsWith("/context"))).toBe(false); // the agent context loads only on demand

  history.back();
  await waitFor(() => expect(screen.getByRole("button", { name: "Documents", current: "page" })).toBeTruthy());
  history.forward();
  await waitFor(() => expect(screen.getByRole("button", { name: "Memory", current: "page" })).toBeTruthy());

  await goSection(user, "Documents");
  await user.click(await screen.findByRole("button", { name: /Tide gauge review/ }));
  expect(await within(detailPane()).findByText("r2 of r2")).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/documents/report/r2");
  expect(screen.queryByRole("region", { name: "Harbor survey" })).toBeNull(); // one view at a time
  // Back returns to the same section, with focus on the entry it left from.
  await user.click(within(detailPane()).getByRole("button", { name: "Documents" }));
  const row = screen.getByRole("button", { name: /Tide gauge review/ });
  expect(row.getAttribute("aria-current")).toBe("true");
  await waitFor(() => expect(document.activeElement).toBe(row));
  expect(location.pathname).toBe("/p/harbor-survey/documents");
  // The browser's Back reopens the entry; Forward closes it again.
  history.back();
  expect(await within(await screen.findByRole("region", { name: "Revision detail" })).findByText("r2 of r2")).toBeTruthy();
  history.forward();
  await waitFor(() => expect(screen.queryByRole("region", { name: "Revision detail" })).toBeNull());
  expect(screen.getByRole("button", { name: "Documents", current: "page" })).toBeTruthy();
});

test("an address opens its project, section and revision on load, and a refused Back keeps the draft and the address", async () => {
  history.replaceState(null, "", "/#/pier-repairs/memory");
  const user = await signIn();
  expect(await screen.findByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Memory", current: "page" })).toBeTruthy();
  expect(await screen.findByRole("button", { name: /Pier 4 pilings show scour/ })).toBeTruthy();
  cleanup();

  history.replaceState(null, "", "/#/harbor-survey/activity/report/r1");
  const again = await signIn();
  expect(await within(await screen.findByRole("region", { name: "Revision detail" })).findByText("r1 of r2")).toBeTruthy();
  await again.click(within(detailPane()).getByRole("button", { name: "Activity" }));
  expect(location.pathname).toBe("/p/harbor-survey/activity");
  await newObject(again, "document");
  await again.type(screen.getByLabelText("Title"), "Unsaved");
  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  history.back();
  await waitFor(() => expect(ask).toHaveBeenCalledTimes(1));
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Unsaved");
  expect(location.pathname).toBe("/p/harbor-survey/activity");
  void user;
});

test("a list row shows the excerpt the list endpoint sends, and nothing in its place otherwise", async () => {
  const user = await signIn();
  const fetchMock = vi.mocked(fetch);
  fetchMock.mockImplementation(async (input, init) => {
    const res = await fakeFetch(input, init);
    if (!String(input).endsWith("/projects/p1/objects?excerpt=true")) return res;
    const data = (await res.json()) as { objects: { object_id: string; excerpt?: string }[] };
    for (const o of data.objects) if (o.object_id === "report") o.excerpt = "Gauge G-7 drifts 9 mm per month.";
    return json(200, data);
  });
  await user.click(await screen.findByRole("button", { name: "Refresh" }));
  const report = (await screen.findByText("Gauge G-7 drifts 9 mm per month.")).closest("li")!;
  expect(within(report).getByRole("button", { name: "Tide gauge review" })).toBeTruthy();
  const note = screen.getByRole("button", { name: "Budget worries" }).closest("li")!;
  expect(note.querySelector("p")).toBeNull();
  expect(calls.some((c) => c.path.includes("/objects/") && c.method === "GET")).toBe(false); // no request per row
  // The list asks for excerpts in its one request; other listings keep the default response.
  const lists = calls.filter((c) => c.path === "/projects/p1/objects" && c.method === "GET");
  expect(lists.length).toBeGreaterThan(0);
  expect(lists.every((c) => c.query === "?excerpt=true")).toBe(true);
});

test("deleting from the detail refreshes the current objects list", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await goSection(user, "Memory");
  await user.click(await screen.findByRole("button", { name: /Decide G-7 replacement/ }));
  await openHistory(user);
  expect(screen.queryByRole("button", { name: /^Undo r/ })).toBeNull(); // nothing before r1
  await user.click(await screen.findByRole("button", { name: "Delete…" }));
  await user.click(screen.getByRole("button", { name: "Move to trash" }));
  await waitFor(() => expect(within(projectPane()).queryByRole("button", { name: /Decide G-7 replacement/ })).toBeNull());
  expect(within(projectPane()).getAllByText(/^(Where the work stands|Choices that were made|What the project has established)/)).toHaveLength(3);
});

const palette = () => screen.getByRole("dialog", { name: "Search and commands" });
const paletteField = () => within(palette()).getByRole("combobox", { name: "Search" });
// The header's search, asked for the text of the open project; "/" opens it as well.
async function searchFor(user: User, text: string) {
  await user.click(screen.getByRole("button", { name: "Search and commands" }));
  await user.type(paletteField(), text);
  await user.click(within(palette()).getByRole("option", { name: `Search the text for “${text}”` }));
}
// Full searches; the few hits shown while typing ask for less.
const searches = () => calls.filter((c) => c.path.endsWith("/search") && c.query.endsWith("&limit=25"));

test("searches the project, marks matches safely and opens the hit", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.keyboard("/");
  expect(document.activeElement).toBe(paletteField());
  await user.type(paletteField(), "--"); // no letter or digit: nothing to search
  expect(within(palette()).queryByRole("option", { name: /^Search the text/ })).toBeNull();
  await new Promise((done) => setTimeout(done, 250));
  expect(calls.some((c) => c.path.endsWith("/search"))).toBe(false);
  await user.keyboard("{Escape}");

  await searchFor(user, "G-7 budget");
  expect(await screen.findByText("1 result for “G-7 budget”, best first")).toBeTruthy();
  expect(searches().map((c) => c.query)).toEqual(["?q=G-7%20budget&limit=25"]);
  expect(screen.getByText(/private notes included\. Searched on this server only/)).toBeTruthy();
  expect([...document.querySelectorAll("mark")].map((m) => m.textContent)).toEqual(["Budget", "G", "7", "budget"]);
  expect(location.pathname).toBe("/p/harbor-survey/documents"); // a query never goes in the address

  await user.click(screen.getByRole("button", { name: /Budget worries/ }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Budget worries" })).toBeTruthy();
  // Back keeps the query and its results, without searching again.
  await backToList(user);
  expect(screen.getByText("1 result for “G-7 budget”, best first")).toBeTruthy();
  expect(searches()).toHaveLength(1);

  await searchFor(user, "nothing here");
  expect(await screen.findByText("No current revisions match “nothing here”.")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Clear search" }));
  expect(screen.getByRole("button", { name: "Documents", current: "page" })).toBeTruthy();
  expect(await within(projectPane()).findByRole("button", { name: /Tide gauge review/ })).toBeTruthy();
});

test("typing in the header's search also looks inside the open project's text, and opens a hit", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.keyboard("/");
  await user.type(paletteField(), "budget");
  await waitFor(() => expect(calls.filter((c) => c.path === "/search").at(-1)?.query).toBe("?q=budget&limit=50"));
  // A hit already listed by its title is not repeated.
  expect(within(palette()).getAllByRole("option", { name: /Budget worries/ })).toHaveLength(1);
  await user.click(within(palette()).getByRole("option", { name: /Budget worries/ }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Budget worries" })).toBeTruthy();
});

test("typing in the header's search also finds text in other projects and in Global, the open project first", async () => {
  seedGlobal();
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  byProject.p2.pier.revs[0].body = "Scour depth 30 cm at pier 4, on this machine.";
  byProject.p1.report.revs.at(-1)!.body = "Readings kept on this machine.";
  await user.keyboard("/");
  await user.type(paletteField(), "machine");
  await within(palette()).findByRole("option", { name: /Search locally first/ });
  const hints = within(palette()).getAllByRole("option").map((o) => o.textContent);
  expect(hints[0]).toMatch(/^Tide gauge review.*Note$/);
  expect(hints[1]).toContain("Pier repairs, Finding");
  expect(hints[2]).toContain("Global, Decision");

  await user.click(within(palette()).getByRole("option", { name: /Pier 4 pilings/ }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Pier 4 pilings show scour" })).toBeTruthy();
  expect(location.pathname).toBe("/p/pier-repairs/memory/pier/r1");

  // Outside a project too, where nothing is the open one.
  await user.click(screen.getByRole("link", { name: "Cellar" }));
  await user.keyboard("/");
  await user.type(paletteField(), "machine");
  await user.click(await within(palette()).findByRole("option", { name: /Search locally first.*Global, Decision/ }));
  await waitFor(() => expect(location.pathname).toBe(`/global/${GLOBAL_ID}`));
});

test("a project's search widens to every project and Global, and Back returns to the results", async () => {
  seedGlobal();
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  byProject.p2.pier.revs[0].body = "Scour depth 30 cm at pier 4, on this machine.";
  await searchFor(user, "machine");
  expect(await screen.findByText("No current revisions match “machine”.")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Search in every project" }));
  expect(await screen.findByText("2 results for “machine”, best first")).toBeTruthy();
  expect(calls.filter((c) => c.path === "/search").at(-1)?.query).toBe("?q=machine&limit=25");
  const global = screen.getByRole("link", { name: "Search locally first" });
  const pier = screen.getByRole("link", { name: "Pier 4 pilings show scour" });
  expect(global.getAttribute("href")).toBe(`/global/${GLOBAL_ID}`);
  expect(pier.getAttribute("href")).toBe("/p/pier-repairs/memory/pier/r1");
  expect(pier.closest("li")!.textContent).toContain("Pier repairs");

  await user.click(global);
  await waitFor(() => expect(location.pathname).toBe(`/global/${GLOBAL_ID}`));
  history.back();
  await waitFor(() => expect(location.pathname).toBe("/p/harbor-survey/documents"));
  expect(screen.getByText("2 results for “machine”, best first")).toBeTruthy();

  await user.click(screen.getByRole("link", { name: "Pier 4 pilings show scour" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Pier 4 pilings show scour" })).toBeTruthy();
  history.back();
  expect(await screen.findByText("2 results for “machine”, best first")).toBeTruthy();
  expect(screen.getByRole("heading", { level: 1, name: "Harbor survey" })).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Search only in this project" }));
  expect(await screen.findByText("No current revisions match “machine”.")).toBeTruthy();
  // Chosen from the menu rather than by Back, a project opens without the old search.
  await switchProject(user, /Pier repairs/);
  await switchProject(user, /Harbor survey/);
  expect(screen.queryByRole("heading", { name: /^Results for/ })).toBeNull();
});

test("switching projects never shows the previous project's data, even from late responses", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.click(await screen.findAllByRole("button", { name: /Tide gauge review/ }).then((b) => b[0]));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Tide gauge review" });
  await backToList(user);

  delays = { "/projects/p1/search": 150, "/projects/p2/objects": 400 };
  await searchFor(user, "gauge");
  await switchProject(user, /Pier repairs/);
  // While the new project loads, nothing from Harbor survey remains on screen.
  expect(screen.getByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();
  expect(screen.queryByText(/Tide gauge review/)).toBeNull();
  expect(screen.getByText("Loading entries…")).toBeTruthy();
  await goSection(user, "Memory"); // the section stays across projects; a finding lives in Memory
  expect(await screen.findByRole("button", { name: /Pier 4 pilings show scour/ })).toBeTruthy();
  await new Promise((done) => setTimeout(done, 200)); // the late search response from Harbor survey has arrived
  expect(screen.queryByText(/Tide gauge review|result/)).toBeNull();
  expect(screen.queryByRole("region", { name: "Revision detail" })).toBeNull();
});

const posts = () => calls.filter((c) => c.method === "POST");

test("a late project creation keeps the owner on Clients", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { name: "Harbor survey" });
  await openProjects(user);
  await user.click(screen.getByRole("button", { name: "New project" }));
  await user.type(screen.getByLabelText("Name"), "Field notes");
  const create = deferred();
  gates = { "POST /projects": create.promise };
  await user.keyboard("{Enter}");
  await openSettings(user, "Account");
  create.resolve();
  await screen.findByText("Created Field notes. Open it from the project menu.");
  expect(screen.getByRole("heading", { name: "Connections" })).toBeTruthy();
});

test("deleting a project asks first, moves it to the trash and leaves the one that was open", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openSettings(user, "Data");
  await user.click(await screen.findByRole("button", { name: "Delete Harbor survey…" }));
  const ask = screen.getByRole("alertdialog", { name: "Move Harbor survey to the trash?" });
  expect(document.activeElement).toBe(ask);
  expect(calls.some((c) => c.method === "DELETE")).toBe(false);
  await user.click(within(ask).getByRole("button", { name: "Move to trash" }));
  expect((await screen.findByRole("status")).textContent).toBe("Moved Harbor survey to the trash.");
  await waitFor(() => expect(screen.queryByRole("button", { name: "Delete Harbor survey…" })).toBeNull());
  expect(calls.filter((c) => c.method === "DELETE").map((c) => c.path)).toEqual(["/projects/p1"]);
  await user.click(screen.getByRole("button", { name: "Choose project" })); // none is open any more
  expect(screen.queryByRole("button", { name: /^Harbor survey/ })).toBeNull();
});

test("the trash restores a project, and deletes one for good only once its slug is typed", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  const drop = async () => {
    await openSettings(user, "Data");
    await user.click(await screen.findByRole("button", { name: "Delete Harbor survey…" }));
    await user.click(screen.getByRole("button", { name: "Move to trash" }));
    await screen.findByText("Moved Harbor survey to the trash.");
    await openSettings(user, "Trash");
  };
  await drop();
  expect((await screen.findByRole("list", { name: "Trash" })).textContent).toContain("Project deleted by");
  await user.click(screen.getByRole("button", { name: "Restore Harbor survey" }));
  await screen.findByText("Restored Harbor survey.");
  await waitFor(() => expect(screen.queryByRole("button", { name: "Restore Harbor survey" })).toBeNull());

  await drop();
  await user.click(await screen.findByRole("button", { name: "Delete Harbor survey for good…" }));
  const ask = screen.getByRole("alertdialog", { name: "Delete Harbor survey for good?" });
  const go = within(ask).getByRole<HTMLButtonElement>("button", { name: "Delete for good" });
  const slug = within(ask).getByRole("textbox");
  expect(document.activeElement).toBe(slug);
  await user.type(slug, "harbor{Enter}");
  expect(go.disabled).toBe(true);
  expect(calls.some((c) => c.method === "DELETE" && c.path.startsWith("/trash"))).toBe(false);
  await user.type(slug, "-survey");
  await user.click(go);
  await screen.findByText("Deleted Harbor survey for good.");
  expect((await screen.findByRole("list", { name: "Deleted for good" })).textContent).toContain("Harbor survey");
});

test("activity shows what left no revision and undoes it while nothing else has changed it", async () => {
  logged.push(
    { id: 2, action: "page", project_id: "p1", artifact_id: "a1", title: "gauge-chart.png", before: { visibility: "private", title: "", description: "" }, after: { visibility: "unlisted", title: "Chart", description: "" }, author: clientA, created_at: t(55), revertible: true },
    { id: 1, action: "rename", project_id: "p1", title: "Harbor survey", before: { slug: "old", name: "Harbor survey" }, after: { slug: "harbor-survey", name: "Harbor survey" }, author: clientA, created_at: t(54), revertible: false },
  );
  const user = await signIn();
  await goSection(user, "Activity");
  const row = (await within(projectPane()).findByText("now open to anyone with the link, title")).closest("li")!;
  expect(row.textContent).toContain("Page changed");
  expect(within(projectPane()).getByText("old → harbor-survey").closest("li")!.querySelector("button")).toBeNull();
  await user.click(within(row).getByRole("button", { name: "Undo: page changed gauge-chart.png" }));
  await screen.findByText("Undone: page changed gauge-chart.png.");
  expect(calls.filter((c) => c.method === "POST").map((c) => c.path)).toEqual(["/log/2/revert"]);
  await within(projectPane()).findByText("now private, title");
});

test("a project creation that finishes after the owner moved on neither steals the selection nor can be cancelled midway", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openProjects(user);
  await user.click(screen.getByRole("button", { name: "New project" }));
  await user.type(screen.getByLabelText("Name"), "Field notes");
  const create = deferred();
  gates = { "POST /projects": create.promise };
  await user.keyboard("{Enter}");
  await user.keyboard("{Enter}"); // a second submit while pending sends nothing
  expect(screen.getByRole("button", { name: "Creating…" })).toBeTruthy();
  await user.keyboard("{Escape}");
  expect(screen.getByRole("form", { name: "New project" })).toBeTruthy();
  for (const b of screen.getAllByRole("button", { name: "Cancel" })) expect((b as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole("button", { name: "Harbor survey" }) as HTMLButtonElement).disabled).toBe(true); // the way back too

  await switchProject(user, /Pier repairs/);
  expect(await screen.findByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();
  create.resolve();
  await waitFor(() => expect(posts()).toHaveLength(1));
  await new Promise((done) => setTimeout(done, 20));
  expect(screen.getByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy(); // the late creation did not take over
  await history.back(); // to the new project page, where the result waits with a fresh form
  await waitFor(() => expect(screen.getByRole("heading", { level: 1, name: "New project" })).toBeTruthy());
  expect(screen.getByText("Created Field notes. Open it from the project menu.")).toBeTruthy();
  expect((screen.getByLabelText("Name") as HTMLInputElement).value).toBe("");
  const list = await openProjects(user);
  expect(within(list).getByRole("button", { name: /Pier repairs/ }).getAttribute("aria-current")).toBe("true");
  expect(posts()).toHaveLength(1);
  await user.click(await within(list).findByRole("button", { name: /Field notes/ }));
  expect(await screen.findByRole("heading", { level: 1, name: "Field notes" })).toBeTruthy();
  expect(screen.getByRole("status").textContent).toBe("Created Field notes.");
});

test("creates a document with a safe preview and refreshes activity, search and the detail", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await searchFor(user, "pier");
  expect(await screen.findByText("No current revisions match “pier”.")).toBeTruthy();

  await newObject(user, "document");
  const form = screen.getByRole("form", { name: "New note" });
  expect(within(form).getByText(/Shared. Every connected client can read/)).toBeTruthy();
  expect((screen.getByRole("radio", { name: /Shared/ }) as HTMLInputElement).checked).toBe(true);
  await user.type(screen.getByLabelText("Title"), "Pier survey");
  const body = "# Scope\n\nCheck **pier** 4 <img src=x onerror=alert(1)> and ![photo](https://evil.test/p.png) per [guide](https://evil.test/g).\n\n- one\n- two";
  await user.click(screen.getByRole("textbox", { name: "Body" }));
  await user.paste(body);

  await user.click(screen.getByRole("button", { name: "Preview" }));
  const preview = screen.getByRole("region", { name: "Preview" });
  expect(within(preview).getByRole("heading", { level: 3, name: "Scope" })).toBeTruthy();
  expect(preview.querySelector("strong")!.textContent).toBe("pier");
  expect(preview.querySelectorAll("li")).toHaveLength(2);
  expect(preview.querySelector("img, iframe, script")).toBeNull();
  expect(within(preview).getByRole("link", { name: "guide" }).getAttribute("target")).toBe("_blank");
  expect(preview.textContent).toContain("<img src=x onerror=alert(1)>");
  expect(preview.textContent).toContain("[image: photo, not loaded]");
  expect(preview.textContent).toContain("guide (https://evil.test/g)");
  expect(calls.some((c) => c.path.includes("evil"))).toBe(false);
  expect(screen.queryByRole("textbox", { name: "Body" })).toBeNull(); // hidden while the preview shows
  await user.click(screen.getByRole("button", { name: "Preview" }));
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toBe(body);
  expect(localStorage.length + sessionStorage.length).toBe(0);

  const before = searches().length;
  await user.click(screen.getByRole("button", { name: "Create note" }));
  expect(await waitFor(() => within(detailPane()).getByRole("heading", { level: 1, name: "Pier survey" }))).toBeTruthy();
  expect(screen.getByText("Saved “Pier survey” as r1.")).toBeTruthy();
  const post = posts()[0];
  expect(post.path).toBe("/projects/p1/objects");
  expect(post.body).toEqual({ type: "document", title: "Pier survey", body });
  expect(post.headers["Idempotency-Key"]).toMatch(/^ui-save-/);
  await waitFor(() => expect(searches().length).toBeGreaterThan(before));
  // The detail shows the saved body through the safe renderer.
  expect(within(detailPane()).getByRole("heading", { level: 3, name: "Scope" })).toBeTruthy();
  expect(detailPane().querySelector("img, iframe, script")).toBeNull();
  await backToList(user); // the search is still there, refreshed
  expect(await within(projectPane()).findByRole("button", { name: /Pier survey/ })).toBeTruthy();
});

test("a private note is marked private while editing and saved as a note", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "private note");
  const form = screen.getByRole("form", { name: "New note" });
  // A new note starts private, with the title focused; visibility is chosen only here.
  expect((within(form).getByRole("radio", { name: /Private/ }) as HTMLInputElement).checked).toBe(true);
  expect(document.activeElement).toBe(screen.getByLabelText("Title"));
  expect(within(form).getByText(/Only you can see it; agents never receive it/)).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Create note" }));
  expect(screen.getByText("Enter a title.")).toBeTruthy();
  expect(posts()).toHaveLength(0);
  await user.type(screen.getByLabelText("Title"), "Supplier doubts");
  await user.click(screen.getByRole("button", { name: "Create note" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Supplier doubts" })).toBeTruthy();
  expect(posts()[0].body).toEqual({ type: "note", title: "Supplier doubts", body: "" });
  onlyPrefs("Supplier doubts");
});

test("only the latest live revision is editable, and an update keeps type, fields and references", async () => {
  objects.private.revs[0].references = [{ object_id: "report", type: "document", title: "Tide gauge review", section: "Findings", cited_revision: 1, current_revision: 2, outdated: true, removed: false }];
  objects.private.revs[0].fields = { mood: "worried" };
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.click(screen.getByRole("button", { name: "Activity" }));
  const reportRevs = await screen.findAllByRole("button", { name: /Tide gauge review/ });
  await user.click(reportRevs[1]); // r1, historical
  expect(await within(detailPane()).findByText("r1 of r2")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /^Edit/ })).toBeNull();
  await openChange(user, /Replace gauge G-7/); // removed
  expect(screen.queryByRole("button", { name: /^Edit/ })).toBeNull();

  await openChange(user, /Budget worries/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  expect(within(screen.getByRole("region", { name: "Pinned references" })).getByText("Tide gauge review")).toBeTruthy();
  const box = screen.getByRole("textbox", { name: "Body" });
  await user.type(box, " Ask twice.");
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r2 of r2")).toBeTruthy();
  expect(posts()[0].path).toBe("/projects/p1/objects/private/revisions");
  expect(posts()[0].body).toEqual({
    expected_revision: 1,
    title: "Budget worries",
    body: "Keep the G-7 budget under review. Ask twice.",
    fields: { mood: "worried" },
    references: [{ object_id: "report", revision: 1, section: "Findings" }],
  });
  // The revision list of the detail reloaded too.
  expect(await within(detailPane()).findByRole("button", { name: "r2 updated" })).toBeTruthy();
});

test("Read shows the saved note while the draft waits; Edit returns to it, and leaving still asks", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  const meta = within(detailPane()).getByText("r2 of r2").parentElement!;
  expect(meta.textContent).toContain("1 min read");
  expect(within(detailPane()).getByRole("button", { name: "Read" }).getAttribute("aria-pressed")).toBe("true");
  await user.click(screen.getByRole("button", { name: "Edit note" }));
  const box = screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
  await user.type(box, "\n\nWaiting draft");
  await user.click(screen.getByRole("button", { name: "Read" }));
  await waitFor(() => expect(screen.getByRole("heading", { level: 1, name: "Tide gauge review" })).toBe(document.activeElement));
  expect(screen.getByRole("article", { name: "Body" }).textContent).not.toContain("Waiting draft");
  expect(screen.getByText("You have an unsaved draft of this note. Choose Edit to continue it.")).toBeTruthy();
  expect(screen.queryByRole("textbox", { name: "Body" })).toBeNull(); // hidden, not gone
  await user.click(screen.getByRole("button", { name: "Edit note" }));
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toBe("## Findings\n\nGauge G-7 drifts 9 mm per month.\n\nWaiting draft");
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("textbox", { name: "Body" })));
  fireEvent.keyDown(screen.getByRole("textbox", { name: "Body" }), { key: "s", ctrlKey: true });
  expect(await waitFor(() => within(detailPane()).getByText("r3 of r3"))).toBeTruthy();
  expect(posts()).toHaveLength(1);
  expect(posts()[0].body).toMatchObject({ expected_revision: 2, body: "## Findings\n\nGauge G-7 drifts 9 mm per month.\n\nWaiting draft" });

  await user.click(screen.getByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " more");
  await user.click(screen.getByRole("button", { name: "Read" }));
  await screen.findByRole("heading", { level: 1, name: "Tide gauge review" });
  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  await user.click(detailPane().querySelector<HTMLButtonElement>(".back button")!);
  expect(ask).toHaveBeenCalledOnce(); // the hidden draft still guards navigation
  expect(screen.getByRole("heading", { level: 1, name: "Tide gauge review" })).toBeTruthy();
  ask.mockRestore();
});

test("a stale edit is reported with the latest revision next to the draft and never overwrites silently", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  const box = screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
  await user.clear(box);
  await user.type(box, "My draft");
  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Client A wording", created_at: t(30) }));

  await user.click(screen.getByRole("button", { name: "Save revision" }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("at revision 3 by Client A");
  expect(alert.textContent).toContain("Nothing was overwritten");
  expect(within(await within(alert).findByRole("figure", { name: "Latest r3" })).getByText(/Client A wording/)).toBeTruthy();
  expect(within(alert).getByRole("figure", { name: "Your draft" }).textContent).toContain("My draft");
  expect(objects.report.revs).toHaveLength(3);
  expect(box.value).toBe("My draft");
  expect((screen.getByRole("button", { name: "Save revision" }) as HTMLButtonElement).disabled).toBe(true);

  await user.click(within(alert).getByRole("button", { name: "Keep my draft over r3" }));
  expect(screen.getByText(/Saving replaces r3 with your draft/)).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r4 of r4")).toBeTruthy();
  expect(posts().map((c) => (c.body as { expected_revision: number }).expected_revision)).toEqual([2, 3]);
  expect(posts()[0].headers["Idempotency-Key"]).not.toBe(posts()[1].headers["Idempotency-Key"]);
  expect(objects.report.revs[3].body).toBe("My draft");
});

test("choosing the latest revision over the draft asks first", async () => {
  const confirm = vi.fn(() => true);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " mine");
  objects.report.revs.push(rev(3, "Tide gauge review v3", { body: "theirs", created_at: t(30) }));
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  await user.click(await screen.findByRole("button", { name: "Use r3 instead of my draft" }));
  expect(confirm).toHaveBeenCalledOnce();
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Tide gauge review v3");
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toBe("theirs");
  expect(screen.getByRole("heading", { name: "Edit note (r3)" })).toBeTruthy();
});

test("an unconfirmed save is retried with the same key and written once; a changed request gets a new key", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Pier survey");
  dropNext = true;
  await user.click(screen.getByRole("button", { name: "Create note" }));
  expect((await screen.findByRole("alert")).textContent).toContain("may or may not have been stored");
  expect(Object.keys(objects).filter((k) => k.startsWith("new"))).toHaveLength(1); // the write did land
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Pier survey");

  await user.click(screen.getByRole("button", { name: "Retry save" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Pier survey" })).toBeTruthy();
  expect(posts()).toHaveLength(2);
  expect(posts()[1].headers["Idempotency-Key"]).toBe(posts()[0].headers["Idempotency-Key"]);
  expect(Object.keys(objects).filter((k) => k.startsWith("new"))).toHaveLength(1);

  await user.click(screen.getByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), "a");
  dropNext = true;
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  await screen.findByRole("button", { name: "Retry save" });
  await user.type(screen.getByRole("textbox", { name: "Body" }), "b");
  await user.click(screen.getByRole("button", { name: "Retry save" }));
  const keys = posts().slice(2).map((c) => c.headers["Idempotency-Key"]);
  expect(keys[0]).not.toBe(keys[1]);
});

test("unsaved drafts are guarded on navigation, discard, sign out and reload", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  // An untouched editor closes without asking.
  await user.click(screen.getByRole("button", { name: "Close" }));
  expect(confirm).not.toHaveBeenCalled();

  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Draft only");
  const unload = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(unload);
  expect(unload.defaultPrevented).toBe(true);

  await user.click(screen.getByRole("button", { name: "Documents" })); // Back
  await user.click(screen.getByRole("button", { name: "Discard draft" }));
  await signOutNow(user);
  // Visiting another page keeps the draft without asking; switching project asks.
  await switchProject(user, /Pier repairs/);
  expect(confirm).toHaveBeenCalledTimes(4);
  // Home is another page: the draft waits behind it, and coming back to the same project does not ask.
  await user.click(screen.getByRole("link", { name: "Cellar" }));
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  expect(location.pathname).toBe("/");
  await switchProject(user, /Harbor survey/);
  expect(confirm).toHaveBeenCalledTimes(4);
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Draft only");
  expect(screen.getByRole("heading", { level: 1, name: "New note" })).toBeTruthy();
  expect(localStorage.length + sessionStorage.length).toBe(0);

  confirm.mockReturnValue(true);
  await switchProject(user, /Pier repairs/);
  expect(screen.queryByRole("form", { name: "New note" })).toBeNull();
  expect(await screen.findByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();
  const after = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(after);
  expect(after.defaultPrevented).toBe(false);
  expect(posts()).toHaveLength(0);
});

test("the draft is read-only while a save is pending, so nothing typed meanwhile is dropped", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Pier survey");
  const save = deferred();
  gates = { "POST /projects/p1/objects": save.promise };
  await user.click(screen.getByRole("button", { name: "Create note" }));
  const title = screen.getByLabelText("Title") as HTMLInputElement;
  const box = screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
  expect(title.readOnly && box.readOnly).toBe(true);
  await user.type(box, "lost?");
  expect(box.value).toBe("");
  save.resolve();
  expect(await waitFor(() => within(detailPane()).getByRole("heading", { level: 1, name: "Pier survey" }))).toBeTruthy();
  expect(posts()).toHaveLength(1);
});

test("a save that finishes after the owner left neither closes nor unguards the draft opened meanwhile", async () => {
  const confirm = vi.fn(() => true);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "First");
  const save = deferred();
  gates = { "POST /projects/p1/objects": save.promise };
  await user.click(screen.getByRole("button", { name: "Create note" }));
  await user.click(screen.getByRole("button", { name: "Documents" })); // Back, while the save is pending
  expect(confirm).toHaveBeenCalledOnce();
  await user.click(screen.getAllByRole("button", { name: /Tide gauge review/ })[0]);
  await within(detailPane()).findByRole("heading", { level: 1, name: "Tide gauge review" }); // it takes focus once loaded
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Second");
  save.resolve();

  // The late save landed and the list behind the editor refreshed.
  expect(await screen.findByRole("button", { name: /First/, hidden: true })).toBeTruthy();
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Second");
  expect(screen.queryByText(/Saved “First”/)).toBeNull();
  confirm.mockReturnValue(false);
  await switchProject(user, /Pier repairs/);
  expect(confirm).toHaveBeenCalledTimes(2);
  await user.click(screen.getByRole("link", { name: "Cellar" }));
  await screen.findByRole("heading", { level: 1, name: "Home" });
  await switchProject(user, /Harbor survey/);
  expect(confirm).toHaveBeenCalledTimes(2);
  expect(screen.getByRole("form", { name: "New note" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Documents" })).toBeTruthy();
  expect(posts()).toHaveLength(1);
});

test("after a conflict, a failed load of the latest revision can be retried without losing the draft", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  const box = screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
  await user.clear(box);
  await user.type(box, "My draft");
  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Client A wording", created_at: t(30) }));
  let failLoads = 1;
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL, init: RequestInit = {}) => {
      const latest = (init.method ?? "GET") === "GET" && String(input).endsWith("/objects/report");
      if (latest && failLoads-- > 0) return Promise.reject(new TypeError("Failed to fetch"));
      return fakeFetch(input, init);
    }),
  );

  await user.click(screen.getByRole("button", { name: "Save revision" }));
  const alert = await screen.findByRole("alert");
  expect(await within(alert).findByText(/Could not load the latest revision/)).toBeTruthy();
  expect((screen.getByRole("button", { name: "Save revision" }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.submit(screen.getByRole("form", { name: "Edit note" })); // the handler refuses too, not just the button
  expect(posts()).toHaveLength(1);

  await user.click(within(alert).getByRole("button", { name: "Try again" }));
  expect(await within(alert).findByRole("figure", { name: "Latest r3" })).toBeTruthy();
  expect(box.value).toBe("My draft");
  await user.click(within(alert).getByRole("button", { name: "Keep my draft over r3" }));
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r4 of r4")).toBeTruthy();
  expect(objects.report.revs[3].body).toBe("My draft");
});

async function openRefs(user: User) {
  const details = document.querySelector<HTMLDetailsElement>("details.ref-picker")!;
  if (!details.open) await user.click(within(details).getByText("References"));
}

async function pin(user: User, source: string, revision?: number, section?: string) {
  await openRefs(user);
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  const add = screen.getByRole("group", { name: "Add a reference" });
  await user.selectOptions(await within(add).findByLabelText("Source"), source);
  if (revision) await user.selectOptions(await within(add).findByLabelText("Revision"), String(revision));
  if (section) await user.selectOptions(await within(add).findByLabelText("Section"), section);
  const evidence = await within(add).findByRole("figure", { name: "Evidence" });
  await waitFor(() => expect(within(add).getByRole("button", { name: /^Pin r\d/ }).hasAttribute("disabled")).toBe(false));
  return { add, evidence };
}

test("creates a finding, a decision and a handoff with fields and pinned references", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });

  await newObject(user, "finding");
  expect(within(screen.getByRole("form", { name: "New finding" })).getByText(/^Shared\. .*state the finding/)).toBeTruthy();
  await user.type(screen.getByLabelText("Title"), "G-7 drift doubled");
  const { add, evidence } = await pin(user, "report");
  expect(within(add).getByRole("option", { name: "r2 (current): Tide gauge review" })).toBeTruthy();
  expect(evidence.textContent).toContain("drifts 9 mm");
  await user.click(within(add).getByRole("button", { name: "Pin r2" }));
  expect(screen.queryByRole("group", { name: "Add a reference" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Create finding" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "G-7 drift doubled" })).toBeTruthy();
  expect(posts()[0].body).toEqual({ type: "finding", title: "G-7 drift doubled", body: "", references: [{ object_id: "report", revision: 2 }] });

  await newObject(user, "decision");
  await user.type(screen.getByLabelText("Title"), "Replace G-7 now");
  await user.click(screen.getByRole("textbox", { name: "Detail" }));
  await user.paste("## Why\n\nDrift doubled.");
  const second = await pin(user, "new4");
  await user.click(within(second.add).getByRole("button", { name: "Pin r1" }));
  await user.click(screen.getByRole("button", { name: "Create decision" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Replace G-7 now" })).toBeTruthy();
  expect(posts()[1].body).toEqual({ type: "decision", title: "Replace G-7 now", body: "## Why\n\nDrift doubled.", references: [{ object_id: "new4", revision: 1 }] });

  await newObject(user, "handoff");
  const form = screen.getByRole("form", { name: "New handoff" });
  await user.type(within(form).getByLabelText("Objective"), "Get G-7 replaced");
  await user.type(within(form).getByLabelText(/Progress/), "Decision made");
  await user.type(within(form).getByLabelText("Next action"), "Order the gauge");
  const third = await pin(user, "new5", undefined, "Why");
  expect(third.evidence.textContent).toContain("Drift doubled.");
  await user.click(within(third.add).getByRole("button", { name: "Pin r1 § Why" }));
  await user.click(screen.getByRole("button", { name: "Create handoff" }));
  expect(await within(detailPane()).findByText("Order the gauge")).toBeTruthy();
  expect(posts()[2].body).toEqual({
    type: "handoff",
    title: "Get G-7 replaced",
    body: "",
    fields: { next_action: "Order the gauge", progress: "Decision made" },
    references: [{ object_id: "new5", revision: 1, section: "Why" }],
  });
  expect(within(detailPane()).getByText("Decision made")).toBeTruthy();
});

test("handoff fields are validated before sending and the objective is required", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "handoff");
  await user.click(screen.getByRole("button", { name: "Create handoff" }));
  expect(screen.getByText("Enter an objective.")).toBeTruthy();
  expect(screen.getByText("Enter the next action.")).toBeTruthy();
  expect(document.activeElement).toBe(screen.getByLabelText("Objective"));
  await user.type(screen.getByLabelText("Objective"), "Close out");
  await user.type(screen.getByLabelText("Next action"), "   ");
  await user.click(screen.getByRole("button", { name: "Create handoff" }));
  expect(document.activeElement).toBe(screen.getByLabelText("Next action"));
  expect(screen.getByLabelText("Next action").getAttribute("aria-invalid")).toBe("true");
  fireEvent.change(screen.getByLabelText(/Progress/), { target: { value: "x".repeat(4001) } });
  await user.type(screen.getByLabelText("Next action"), "Call");
  await user.click(screen.getByRole("button", { name: "Create handoff" }));
  expect(screen.getByText("Use at most 4000 characters.")).toBeTruthy();
  expect(posts()).toHaveLength(0);
});

test("edits a finding, a decision and a handoff, keeping older pins and removing or adding others", async () => {
  byProject.p1.finding = { id: "finding", type: "finding", revs: [rev(1, "Drift is seasonal", { created_at: t(8), references: resolveRefs(objects, "finding", [{ object_id: "report", revision: 1, section: "Findings" }]) })] };
  objects.decision.revs.push({ ...rev(3, "Replace gauge G-7 before March", { created_at: t(21), author: owner }), action: "undo", undoes: 2 });
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });

  await openChange(user, /Drift is seasonal/);
  await user.click(await screen.findByRole("button", { name: "Edit finding" }));
  expect(screen.getByText("No changes")).toBeTruthy();
  await pin(user, "decision");
  await user.click(screen.getByRole("button", { name: "Pin r3" }));
  expect(screen.getByText("Unsaved changes")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r2 of r2")).toBeTruthy();
  expect(posts()[0].body).toEqual({
    expected_revision: 1,
    title: "Drift is seasonal",
    body: "",
    references: [{ object_id: "report", revision: 1, section: "Findings" }, { object_id: "decision", revision: 3 }],
  });

  await user.click(screen.getByRole("button", { name: "Edit finding" }));
  await user.click(screen.getByRole("button", { name: "Remove reference to Tide gauge review r1 § Findings" }));
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r3 of r3")).toBeTruthy();
  expect((posts()[1].body as { references: unknown }).references).toEqual([{ object_id: "decision", revision: 3 }]);

  await openChange(user, /Replace gauge G-7/);
  await user.click(await screen.findByRole("button", { name: "Edit decision" }));
  await user.clear(screen.getByLabelText("Title"));
  await user.type(screen.getByLabelText("Title"), "Replace G-7 in February");
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Replace G-7 in February" })).toBeTruthy();
  expect(posts()[2].body).toEqual({ expected_revision: 3, title: "Replace G-7 in February", body: "" });

  await openChange(user, /Decide G-7 replacement/);
  await user.click(await screen.findByRole("button", { name: "Edit handoff" }));
  const next = screen.getByLabelText("Next action");
  expect((next as HTMLTextAreaElement).value).toBe("Request quote from Brightwater Marine");
  await user.clear(screen.getByLabelText(/Progress/));
  await user.type(next, " by Friday");
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("Request quote from Brightwater Marine by Friday")).toBeTruthy();
  expect(posts()[3].body).toEqual({
    expected_revision: 1,
    title: "Decide G-7 replacement <img src=x onerror=alert(1)>",
    body: "",
    fields: { next_action: "Request quote from Brightwater Marine by Friday" },
    references: [{ object_id: "report", revision: 1, section: "Findings" }],
  });
});

test("a historical revision and section can be cited, with its evidence shown before pinning", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  await user.type(screen.getByLabelText("Title"), "Drift was 4 mm");
  const { add, evidence } = await pin(user, "report", 1, "Findings");
  expect(within(evidence).getByText("Gauge G-7 drifts 4 mm per month.")).toBeTruthy();
  expect(evidence.textContent).toContain("Tide gauge review r1 § Findings by Owner, current is r2");
  await user.click(within(add).getByRole("button", { name: "Pin r1 § Findings" }));
  const pinned = screen.getByRole("region", { name: "Pinned references" });
  expect(within(pinned).getByText("Cited r1")).toBeTruthy();
  expect(within(pinned).getByText("Newer revision exists")).toBeTruthy();
  // The same pin cannot be added twice.
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  await user.selectOptions(await screen.findByLabelText("Source"), "report");
  await user.selectOptions(await screen.findByLabelText("Revision"), "1");
  await user.selectOptions(await screen.findByLabelText("Section"), "Findings");
  expect(await screen.findByText("This revision and section are already pinned.")).toBeTruthy();
  expect((screen.getByRole("button", { name: "Pin r1 § Findings" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  await user.click(screen.getByRole("button", { name: "Create finding" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Drift was 4 mm" })).toBeTruthy();
  expect((posts()[0].body as { references: unknown }).references).toEqual([{ object_id: "report", revision: 1, section: "Findings" }]);
  expect(await within(detailPane()).findByText("Cited r1")).toBeTruthy();
});

test("removal revisions are not offered and private notes are offered only to notes", async () => {
  objects.decision.revs.push({ ...rev(3, "Replace gauge G-7 before March", { created_at: t(21), author: owner }), action: "undo", undoes: 2 });
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "decision");
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  const source = await screen.findByLabelText("Source");
  const names = within(source).getAllByRole("option").map((x) => x.textContent);
  expect(names).toEqual(["Choose an entry…", "Decide G-7 replacement <img src=x onerror=alert(1)> (handoff)", "Replace gauge G-7 before March (decision)", "Tide gauge review (note)"]);
  expect(screen.getByText(/Private notes cannot be cited here/)).toBeTruthy();
  await user.selectOptions(source, "decision");
  const revision = await screen.findByLabelText("Revision");
  expect(within(revision).getAllByRole("option").map((x) => x.textContent)).toEqual([
    "r3 (current): Replace gauge G-7 before March",
    "r1: Replace gauge G-7 before March",
  ]);
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  await user.click(screen.getByRole("button", { name: "Close" }));

  await newObject(user, "private note");
  await user.type(screen.getByLabelText("Title"), "Budget link");
  const { add } = await pin(user, "private");
  await user.click(within(add).getByRole("button", { name: "Pin r1" }));
  await user.click(screen.getByRole("button", { name: "Create note" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Budget link" })).toBeTruthy();
  expect(posts()[0].body).toEqual({ type: "note", title: "Budget link", body: "", references: [{ object_id: "private", revision: 1 }] });
});

test("a slow response for an earlier choice never shows or pins the wrong evidence", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  await user.type(screen.getByLabelText("Title"), "Stale check");
  const slow = deferred();
  gates = { "GET /projects/p1/objects/report": slow.promise };
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  const source = await screen.findByLabelText("Source");
  await user.selectOptions(source, "report");
  await user.selectOptions(source, "handoff");
  const evidence = await screen.findByRole("figure", { name: "Evidence" });
  expect(evidence.textContent).toContain("Decide G-7 replacement");
  slow.resolve();
  await waitFor(() => expect(calls.filter((c) => c.path.startsWith("/projects/p1/objects/report")).length).toBeGreaterThan(0));
  await new Promise((done) => setTimeout(done)); // let the released responses settle
  expect(screen.getByRole("figure", { name: "Evidence" }).textContent).not.toContain("Tide gauge");
  expect(screen.getByLabelText("Revision").textContent).not.toContain("Tide gauge");
  await user.click(screen.getByRole("button", { name: "Pin r1" }));
  await user.click(screen.getByRole("button", { name: "Create finding" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Stale check" })).toBeTruthy();
  expect((posts()[0].body as { references: unknown }).references).toEqual([{ object_id: "handoff", revision: 1 }]);
});

test("a stale edit compares fields and pins, keeps them with the draft and guards switching", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn();
  await openChange(user, /Decide G-7 replacement/);
  await user.click(await screen.findByRole("button", { name: "Edit handoff" }));
  await user.click(screen.getByRole("button", { name: "Remove reference to Tide gauge review r1 § Findings" }));
  // A pin change alone is an unsaved change that navigation asks about.
  await user.click(within(detailPane()).getAllByRole("button")[0]); // Back
  expect(confirm).toHaveBeenCalledOnce();
  await pin(user, "report", 2, "Findings");
  await user.click(screen.getByRole("button", { name: "Pin r2 § Findings" }));
  await user.clear(screen.getByLabelText("Next action"));
  await user.type(screen.getByLabelText("Next action"), "Ask Client A");
  objects.handoff.revs.push(rev(2, objects.handoff.revs[0].title, { created_at: t(30), fields: { next_action: "Their next step" }, references: objects.handoff.revs[0].references }));

  await user.click(screen.getByRole("button", { name: "Save revision" }));
  const alert = await screen.findByRole("alert");
  const latest = await within(alert).findByRole("figure", { name: "Latest r2" });
  expect(latest.textContent).toContain("Next action: Their next step");
  expect(latest.textContent).toContain("Tide gauge review r1 § Findings");
  const mine = within(alert).getByRole("figure", { name: "Your draft" });
  expect(mine.textContent).toContain("Next action: Ask Client A");
  expect(mine.textContent).toContain("Tide gauge review r2 § Findings");
  expect(mine.textContent).not.toContain("r1 § Findings");

  await user.click(within(alert).getByRole("button", { name: "Keep my draft over r2" }));
  expect(screen.getByText("Unsaved changes")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  expect(await within(detailPane()).findByText("r3 of r3")).toBeTruthy();
  expect(posts()[1].body).toEqual({
    expected_revision: 2,
    title: objects.handoff.revs[0].title,
    body: "",
    fields: { next_action: "Ask Client A", progress: "Finding and decision recorded" },
    references: [{ object_id: "report", revision: 2, section: "Findings" }],
  });
});

test("the server's validation errors keep the draft", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  await user.type(screen.getByLabelText("Title"), "Cites a vanished section");
  const { add } = await pin(user, "report", 2, "Findings");
  await user.click(within(add).getByRole("button", { name: "Pin r2 § Findings" }));
  objects.report.revs[1].body = "No headings any more"; // simulates a server-side rule the picker could not see
  await user.click(screen.getByRole("button", { name: "Create finding" }));
  expect((await screen.findByRole("alert")).textContent).toContain('Not saved: invalid: reference 1: section "Findings" not found in revision 2');
  expect(within(screen.getByRole("region", { name: "Pinned references" })).getByText("§ Findings")).toBeTruthy();
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Cites a vanished section");
});

// Client management

// StrictMode, as in main.tsx: effects run, clean up and run again on the same refs.
async function openClients() {
  const user = await signIn("owner-token", true);
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openSettings(user, "Account");
  await screen.findByRole("heading", { name: "Connections" });
  await newClient(user);
  return user;
}
// The form waits behind a button once there are clients.
async function newClient(user: User) {
  await screen.findAllByRole("listitem"); // the clients have loaded
  const open = screen.getByRole("button", { name: "New client" });
  if (open.getAttribute("aria-expanded") !== "true") await user.click(open);
}
const clientList = () => screen.getByRole("list", { name: "Clients" });
const accessOf = async (client: string, i = 0) => (await screen.findAllByRole("combobox", { name: `Access of ${client}` }))[i] as HTMLSelectElement;
const revokedList = async (user: User) => {
  await user.click(await screen.findByText("Revoked clients"));
  return screen.getByRole("list", { name: "Revoked clients" });
};
const row = (list: HTMLElement, name: string) => within(list).getByText(name).closest("li")!;
const state = (li: HTMLElement) => li.querySelector(".state")?.textContent;

test("creates a client once, shows its token only until dismissed, and never stores or logs it", async () => {
  const log = vi.spyOn(console, "log");
  const user = await openClients();
  await within(await screen.findByRole("list", { name: "Clients" })).findByText("Client A");
  expect(state(row(clientList(), "Client A"))).toBeUndefined();
  const old = row(await revokedList(user), "Old laptop");
  expect(state(old)).toBe("Revoked");
  expect(within(old).queryByRole("button")).toBeNull();

  await user.click(screen.getByRole("button", { name: "Create client" }));
  expect(screen.getByText("Enter a name.")).toBeTruthy();
  delays = { "POST /clients": 50 };
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.keyboard("{Enter}");
  await user.keyboard("{Enter}"); // a second submit while pending sends nothing
  const token = (await screen.findByLabelText("Client token")) as HTMLInputElement;
  expect(posts().filter((c) => c.path === "/clients")).toHaveLength(1);
  expect(token.value).toBe("secret-token-3");
  expect(screen.getByText("This token is shown only once.")).toBeTruthy();
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("heading", { name: "Token for Field tablet" })));
  expect(await within(clientList()).findByText("Field tablet")).toBeTruthy();

  const writeText = vi.fn(() => Promise.resolve());
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
  await user.click(screen.getByRole("button", { name: "Copy token" }));
  expect(writeText).toHaveBeenCalledWith("secret-token-3");
  expect(await screen.findByText("Copied to the clipboard.")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Copy Claude Code command" }));
  expect(writeText).toHaveBeenLastCalledWith(`claude mcp add --transport http cellar ${location.origin}/mcp --header "Authorization: Bearer secret-token-3"`);

  // Nothing persists the token or carries it in a URL or a log.
  expect(localStorage.length + sessionStorage.length).toBe(0);
  expect(document.cookie).toBe("");
  expect(location.href).not.toContain("secret-token");
  expect(calls.every((c) => !`${c.path}${c.query}`.includes("secret-token"))).toBe(true);
  expect(JSON.stringify(log.mock.calls)).not.toContain("secret-token");

  await user.click(screen.getByRole("button", { name: "Done, hide token" }));
  expect(screen.queryByLabelText("Client token")).toBeNull();
  expect(document.body.innerHTML).not.toContain("secret-token");
  expect(screen.getByRole("button", { name: "New client" })).toBeTruthy();
  log.mockRestore();
});

test("sign out forgets an issued token, and a failed copy leaves the token selected to copy by hand", async () => {
  const user = await openClients();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.click(screen.getByRole("button", { name: "Create client" }));
  const token = (await screen.findByLabelText("Client token")) as HTMLInputElement;
  Object.defineProperty(navigator, "clipboard", { value: { writeText: () => Promise.reject(new Error("denied")) }, configurable: true });
  await user.click(screen.getByRole("button", { name: "Copy token" }));
  expect(await screen.findByText(/Could not copy automatically/)).toBeTruthy();
  expect(token.selectionStart).toBe(0);
  expect(token.selectionEnd).toBe(token.value.length);

  const ask = vi.spyOn(window, "confirm").mockReturnValue(true);
  await signOutNow(user); // it would lose the token, so it asks first
  expect(ask.mock.calls[0][0]).toMatch(/Sign out without the token for Field tablet/);
  expect(document.body.innerHTML).not.toContain("secret-token");
  await user.type(screen.getByLabelText("Owner token"), "owner-token");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await screen.findByRole("heading", { level: 1, name: "Home" }); // a deliberate sign-out forgot the place
  await openSettings(user, "Account");
  await screen.findByLabelText("Client name");
  expect(screen.queryByLabelText("Client token")).toBeNull();
});

test("an unconfirmed client creation is reported as uncertain, keeps the name and reloads the list", async () => {
  const user = await openClients();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  dropNext = true;
  await user.click(screen.getByRole("button", { name: "Create client" }));
  expect((await screen.findByRole("alert")).textContent).toContain("did not confirm whether “Field tablet” was created");
  expect(await within(clientList()).findByText("Field tablet")).toBeTruthy();
  expect((screen.getByLabelText("Client name") as HTMLInputElement).value).toBe("Field tablet");
  expect(screen.queryByLabelText("Client token")).toBeNull();
  expect(posts().filter((c) => c.path === "/clients")).toHaveLength(1);
});

test("one choice sets a client's access everywhere, and a failure puts the previous one back", async () => {
  const user = await openClients();
  const select = await accessOf("Client A");
  expect(select.value).toBe("projects");
  const old = row(await revokedList(user), "Old laptop");
  expect(state(old)).toBe("Revoked");
  expect(within(old).queryByRole("combobox")).toBeNull();

  const gate = deferred();
  gates = { "PUT /clients/u-a/access": gate.promise };
  await user.selectOptions(select, "read");
  expect([select.value, select.disabled]).toEqual(["read", true]);
  gate.resolve();
  expect(await screen.findByText("Access of Client A (ID u-a) is now “Read only”.")).toBeTruthy();
  expect(calls.filter((c) => c.method !== "GET").map((c) => [c.method, c.path, c.body])).toEqual([["PUT", "/clients/u-a/access", { access: "read" }]]);
  await waitFor(() => expect(select.disabled).toBe(false));

  clients[0].revoked_at = t(56); // revoked elsewhere meanwhile
  await user.selectOptions(select, "full");
  await waitFor(() => expect(screen.queryByRole("combobox", { name: "Access of Client A" })).toBeNull());
  expect(clients[0].access).toBe("read");
});

test("shows when each connection was last used", async () => {
  clients.push({ id: "u-b", kind: "client", name: "Client B", access: "read", created_at: t(0), last_used_at: t(30) });
  const user = await openClients();
  await within(await screen.findByRole("list", { name: "Clients" })).findByText("Client B");
  const used = row(clientList(), "Client B");
  expect(used.textContent).toContain("Last used ");
  expect(used.querySelector(`time[datetime="${t(30)}"]`)).toBeTruthy();
  expect(row(clientList(), "Client A").textContent).toContain("No use recorded");
  const old = row(await revokedList(user), "Old laptop"); // as an import leaves them
  expect(old.textContent).not.toMatch(/Last used|No use recorded/);
});

test("Settings shows the installed version with its release notes", async () => {
  version = "9.8.7";
  const user = await signIn();
  await openSettings(user, "Account");
  const link = screen.getByRole("link", { name: "Cellar 9.8.7" });
  expect(link.getAttribute("href")).toBe("https://github.com/LeonardoIz/cellar/releases/tag/v9.8.7");
  expect([link.getAttribute("target"), link.getAttribute("rel")]).toEqual(["_blank", "noreferrer"]);
});

test("revoking a client asks first, is permanent everywhere and keeps its attribution", async () => {
  const user = await openClients();
  await user.click(await screen.findByRole("button", { name: "Revoke Client A…" }));
  const dialog = screen.getByRole("alertdialog");
  expect(dialog.textContent).toContain("every project");
  expect(dialog.textContent).toContain("cannot be restored");
  expect(dialog.textContent).toContain("Its name stays on everything it wrote");
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(calls.some((c) => c.method === "DELETE")).toBe(false);

  await user.click(screen.getByRole("button", { name: "Revoke Client A…" }));
  const confirmButton = within(screen.getByRole("alertdialog")).getByRole("button", { name: "Revoke Client A" });
  await user.dblClick(confirmButton);
  expect(await screen.findByText(/Revoked Client A \(ID u-a\)\. Its token no longer works in any project/)).toBeTruthy();
  expect(calls.filter((c) => c.method === "DELETE").map((c) => c.path)).toEqual(["/clients/u-a"]);
  await waitFor(() => expect(screen.queryByRole("list", { name: "Clients" })).toBeNull()); // no active client is left
  const revoked = row(await revokedList(user), "Client A");
  expect(state(revoked)).toBe("Revoked");
  expect(within(revoked).queryByRole("combobox")).toBeNull();
  expect(within(revoked).queryByRole("button")).toBeNull();

  await toProject(user);
  await goSection(user, "Activity");
  expect((await within(projectPane()).findAllByText(/Client A/)).length).toBeGreaterThan(0);
});

test("leaving clients with a token shown asks first and forgets it, keeping the project draft", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn("owner-token", true);
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Draft only");
  await openSettings(user, "Account");
  await newClient(user);
  await user.type(await screen.findByLabelText("Client name"), "Field tablet");
  await user.click(screen.getByRole("button", { name: "Create client" }));
  await screen.findByLabelText("Client token");

  await toProject(user);
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(String(confirm.mock.calls[0])).toContain("shown only once");
  expect((screen.getByLabelText("Client token") as HTMLInputElement).value).toBe("secret-token-3"); // cancelled: still here

  confirm.mockReturnValue(true);
  await toProject(user);
  expect(document.body.innerHTML).not.toContain("secret-token"); // not even in the hidden clients page
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Draft only");
  expect(confirm).toHaveBeenCalledTimes(2); // the editor draft was not asked about
  await openSettings(user, "Account");
  expect(screen.queryByLabelText("Client token")).toBeNull();
  expect(screen.getByLabelText("Client name")).toBeTruthy();
  await toProject(user);
  expect(confirm).toHaveBeenCalledTimes(2); // nothing to lose any more
});

test("the way back is closed while a client is created, so a late token is shown; signing out still works", async () => {
  const user = await openClients();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  const gate = deferred();
  gates = { "POST /clients": gate.promise };
  await user.click(screen.getByRole("button", { name: "Create client" }));
  await screen.findByRole("button", { name: "Creating…" });
  expect((screen.getByRole("button", { name: "Search" }) as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole("button", { name: /^Project:/ }) as HTMLButtonElement).disabled).toBe(true);
  gate.resolve();
  expect(((await screen.findByLabelText("Client token")) as HTMLInputElement).value).toBe("secret-token-3");
  expect((screen.getByRole("button", { name: /^Project:/ }) as HTMLButtonElement).disabled).toBe(false);

  // A late response after signing out is dropped and shows nothing.
  await user.click(screen.getByRole("button", { name: "Done, hide token" }));
  await newClient(user);
  await user.type(screen.getByLabelText("Client name"), "Spare phone");
  const late = deferred();
  gates = { "POST /clients": late.promise };
  await user.click(screen.getByRole("button", { name: "Create client" }));
  await signOutNow(user);
  late.resolve();
  await new Promise((done) => setTimeout(done, 20));
  expect(screen.getByLabelText("Owner token")).toBeTruthy();
  expect(document.body.innerHTML).not.toContain("secret-token");
});

test("revoking the client whose token is shown forgets the token", async () => {
  const user = await openClients();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.click(screen.getByRole("button", { name: "Create client" }));
  await screen.findByLabelText("Client token");
  await user.click(await screen.findByRole("button", { name: "Revoke Field tablet…" }));
  await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Revoke Field tablet" }));
  await screen.findByText(/Revoked Field tablet \(ID u-new2\)/);
  await waitFor(() => expect(screen.queryByLabelText("Client token")).toBeNull());
  expect(document.body.innerHTML).not.toContain("secret-token");
});

test("clients with the same name are told apart by ID, and an uncertain creation never points at an older one", async () => {
  clients.push({ id: "u-a2", kind: "client", name: "Client A", access: "read", created_at: t(3) });
  const user = await openClients();
  const byId = (list: HTMLElement, id: string) => within(list).getByText(`ID ${id}`).closest("li")!;
  await within(await screen.findByRole("list", { name: "Clients" })).findByText("ID u-a2");
  await accessOf("Client A");
  const access = (id: string) => (within(byId(clientList(), id)).getByRole("combobox") as HTMLSelectElement).value;
  expect([access("u-a"), access("u-a2")]).toEqual(["projects", "read"]);

  await user.click(within(byId(clientList(), "u-a2")).getByRole("button", { name: "Revoke Client A…" }));
  expect(within(screen.getByRole("alertdialog")).getByText("ID u-a2")).toBeTruthy();
  await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }));

  await user.type(screen.getByLabelText("Client name"), "Client A");
  dropNext = true;
  await user.click(screen.getByRole("button", { name: "Create client" }));
  const alert = await screen.findByRole("alert");
  await waitFor(() => expect(alert.textContent).toContain("New since this attempt: ID u-new3"));
  expect(alert.textContent).toContain("revoke that ID");
  expect(alert.textContent).toMatch(/Already listed before this attempt, and unaffected: ID u-a,.*ID u-a2/);
  const fresh = within(alert).getByText(/New since this attempt/).textContent!;
  expect(fresh).not.toMatch(/ID u-a[,2;]/);

  // A creation that succeeds shows the new client's ID next to its token.
  await user.click(screen.getByRole("button", { name: "Create client" }));
  const issued = await screen.findByRole("region", { name: "Token for Client A" });
  expect(within(issued).getByText("ID u-new4")).toBeTruthy();
});

test("visiting clients keeps an open draft and the client name draft, without asking", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Draft only");
  await openSettings(user, "Account");
  expect(screen.queryByRole("textbox", { name: "Title" })).toBeNull();
  await newClient(user);
  await user.type(await screen.findByLabelText("Client name"), "Half typed");
  await toProject(user);
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Draft only");
  await openSettings(user, "Account");
  expect((screen.getByLabelText("Client name") as HTMLInputElement).value).toBe("Half typed");
  expect(confirm).not.toHaveBeenCalled();
});

test("first use explains clients and projects, and losing authorization signs out", async () => {
  clients = [];
  projects = [];
  const user = await signIn();
  await screen.findByRole("heading", { name: "Create your first project" });
  await openSettings(user, "Account");
  expect(await screen.findByText("No clients yet.")).toBeTruthy();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  const fetchMock = vi.mocked(fetch);
  fetchMock.mockImplementationOnce(async () => json(401, { error: { code: "unauthenticated", message: "invalid or revoked token" } }));
  await user.click(screen.getByRole("button", { name: "Create client" }));
  expect(await screen.findByText(/The token was rejected/)).toBeTruthy();
  expect(screen.getByLabelText("Owner token")).toBeTruthy();
  expect(document.body.innerHTML).not.toContain("Field tablet");
});

// Review findings

test("a late revision load does not take focus from a control chosen meanwhile", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  const load = deferred();
  gates = { "GET /projects/p1/objects/report": load.promise };
  await user.click((await screen.findAllByRole("button", { name: /Tide gauge review/ }))[0]);
  const chosen = screen.getByRole("button", { name: "Your menu" });
  await user.click(chosen);
  expect(document.activeElement).toBe(chosen);
  load.resolve();
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Tide gauge review" })).toBeTruthy();
  expect(document.activeElement).toBe(chosen);
});

test("+ New opens by keyboard, offers every kind of entry, and closes on Escape", async () => {
  const user = await signIn();
  const toggle = await screen.findByRole("button", { name: "New" });
  toggle.focus();
  await user.keyboard("{Enter}");
  const menu = screen.getByRole("list", { name: "New" });
  expect(within(menu).getAllByRole("button").map((b) => b.textContent)).toEqual(["Note Markdown", "Canvas Visual board", "Handoff Next action", "Decision What and why", "Finding With evidence", "Skill How to do a task"]);
  expect(document.activeElement).toBe(within(menu).getByRole("button", { name: /^Note/ }));
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("list", { name: "New" })).toBeNull();
  expect(document.activeElement).toBe(toggle);
});

test("the detail heading takes focus when nothing else was chosen meanwhile", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await waitFor(() => expect(document.activeElement).toBe(within(detailPane()).getByRole("heading", { level: 1 })));
});

test("headings over 200 UTF-8 bytes cannot be cited and say why", async () => {
  const long = "é".repeat(101); // 101 characters, 202 bytes
  objects.report.revs[1].body = `## Findings\n\nok\n\n## ${long}\n\ntoo long`;
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  await pin(user, "report");
  const option = screen.getByRole("option", { name: `§ ${long} (too long to cite)` }) as HTMLOptionElement;
  expect(option.disabled).toBe(true);
  expect((screen.getByRole("option", { name: "§ Findings" }) as HTMLOptionElement).disabled).toBe(false);
  expect(screen.getByText(/One heading is longer than 200 bytes and cannot be cited as a section/)).toBeTruthy();
});

test("whole-handoff evidence shows its progress and next action", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  const { evidence } = await pin(user, "handoff");
  expect(within(evidence).getByText("Request quote from Brightwater Marine")).toBeTruthy();
  expect(within(evidence).getByText("Finding and decision recorded")).toBeTruthy();
  expect(evidence.textContent).not.toContain("The title is the content");
});

// Themes

// One header button cycles System → Light → Dark; its name states the current choice.
// The theme is chosen in the user menu, left open here.
const themes = () => screen.getByRole("group", { name: "Theme" });
async function openTheme(user: User) {
  if (!screen.queryByRole("group", { name: "Theme" })) await user.click(screen.getByRole("button", { name: "Your menu" }));
}
const themeName = () => within(themes()).getByRole("button", { pressed: true }).textContent!.toLowerCase();
async function chooseTheme(user: User, name: "System" | "Light" | "Dark") {
  await openTheme(user);
  await user.click(within(themes()).getByRole("button", { name }));
  expect(themeName()).toBe(name.toLowerCase());
}
// Before signing in one button goes through them.
async function cycleTheme(user: User, name: "System" | "Light" | "Dark") {
  const button = screen.getByRole("button", { name: /^Theme: / });
  for (let i = 0; i < 3 && button.getAttribute("aria-label") !== `Theme: ${name}`; i++) await user.click(button);
  expect(button.getAttribute("aria-label")).toBe(`Theme: ${name}`);
}
const themeAttr = () => document.documentElement.dataset.theme;

test("the theme defaults to System, applies at once and stores only the explicit choice", async () => {
  const user = userEvent.setup();
  render(<App />);
  expect(screen.getByRole("button", { name: "Theme: System" })).toBeTruthy();
  expect(themeAttr()).toBeUndefined();
  await cycleTheme(user, "Dark");
  expect(themeAttr()).toBe("dark");
  expect({ ...localStorage }).toEqual({ "cellar-theme": "dark" });
  await cycleTheme(user, "Light");
  expect(themeAttr()).toBe("light");
  // System removes the override, so the stylesheet's prefers-color-scheme rule follows the OS live.
  await cycleTheme(user, "System");
  expect(themeAttr()).toBeUndefined();
  expect(localStorage.length).toBe(0);
});

test("changing the theme keeps the session, the open project, an editor draft and the client name draft", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  const user = userEvent.setup();
  atProject();
  render(<App />);
  await cycleTheme(user, "Dark");
  await user.type(await screen.findByLabelText("Owner token"), "owner-token");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openTheme(user);
  expect(themeName()).toBe("dark"); // the workspace picker shows the choice made at sign in
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Half written");
  await user.type(screen.getByLabelText("Body"), "Draft body");
  await chooseTheme(user, "Light");
  await chooseTheme(user, "System");
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Half written");
  expect((screen.getByLabelText("Body") as HTMLTextAreaElement).value).toBe("Draft body");
  expect(screen.getByRole("button", { name: "Documents" })).toBeTruthy(); // the editor's way back

  await openSettings(user, "Account");
  await newClient(user);
  await user.type(await screen.findByLabelText("Client name"), "Tablet");
  await chooseTheme(user, "Dark");
  expect((screen.getByLabelText("Client name") as HTMLInputElement).value).toBe("Tablet");
  await toProject(user);
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Half written");
  expect(confirm).not.toHaveBeenCalled();
  expect(screen.getByText(/Signed in as Owner/)).toBeTruthy();
});

test("a theme choice still applies when storage is denied", async () => {
  const denied = () => {
    throw new DOMException("denied", "SecurityError");
  };
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(denied);
  vi.spyOn(Storage.prototype, "removeItem").mockImplementation(denied);
  const user = userEvent.setup();
  render(<App />);
  await cycleTheme(user, "Dark");
  expect(themeAttr()).toBe("dark");
  await cycleTheme(user, "System");
  expect(themeAttr()).toBeUndefined();

  vi.spyOn(window, "localStorage", "get").mockImplementation(denied);
  await cycleTheme(user, "Light");
  expect(themeAttr()).toBe("light");
});

test("the pre-paint script applies a stored choice and ignores anything else or denied storage", () => {
  const run = () => new Function(prePaint)();
  localStorage.setItem("cellar-theme", "dark");
  run();
  expect(themeAttr()).toBe("dark");
  delete document.documentElement.dataset.theme;
  localStorage.setItem("cellar-theme", "purple");
  run();
  expect(themeAttr()).toBeUndefined();
  vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
    throw new DOMException("denied", "SecurityError");
  });
  expect(run).not.toThrow();
  expect(themeAttr()).toBeUndefined();
});

test("System follows the OS dark preference unless Light is forced, with the same tokens as Dark", () => {
  // The declarations after the first occurrence of a selector, up to its closing brace.
  const block = (selector: string) => {
    const at = styles.indexOf(`${selector} {`);
    return at < 0 ? undefined : styles.slice(at + selector.length + 2, styles.indexOf("}", at)).replace(/\s+/g, " ").trim();
  };
  const system = block('@media (prefers-color-scheme: dark) {\n  :root:not([data-theme="light"])');
  const forced = block(':root[data-theme="dark"]');
  expect(system).toBeTruthy();
  expect(system).toBe(forced);
  expect(forced).toContain("color-scheme: dark");
});

// Client review fixes

test("same-named clients' actions are described by their own ID", async () => {
  clients.push({ id: "u-a2", kind: "client", name: "Client A", access: "read", created_at: t(3) });
  await openClients();
  await within(await screen.findByRole("list", { name: "Clients" })).findByText("ID u-a2");
  const description = (b: HTMLElement) => document.getElementById(b.getAttribute("aria-describedby")!.split(" ")[0])?.textContent;
  const revokes = within(clientList()).getAllByRole("button", { name: "Revoke Client A…" });
  expect(revokes.map(description)).toEqual(["ID u-a", "ID u-a2"]);
  expect(description(await accessOf("Client A"))).toBe("ID u-a");
  expect(description(await accessOf("Client A", 1))).toBe("ID u-a2");
});

test("a successful revocation hides the shown token even if the list cannot reload", async () => {
  const user = await openClients();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.click(screen.getByRole("button", { name: "Create client" }));
  await screen.findByLabelText("Client token");
  vi.mocked(fetch).mockImplementation(async (input, init) =>
    !init?.method && String(input).endsWith("/clients") ? json(500, { error: { code: "internal", message: "down" } }) : fakeFetch(input, init),
  );
  await user.click(await screen.findByRole("button", { name: "Revoke Field tablet…" }));
  await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Revoke Field tablet" }));
  await screen.findByText(/Revoked Field tablet \(ID u-new2\)/);
  expect(screen.queryByLabelText("Client token")).toBeNull();
  expect(document.body.innerHTML).not.toContain("secret-token");
});

test("an uncertain creation whose client is not listed yet never says it was not created, and can be checked again", async () => {
  const user = await openClients();
  let late: (() => void) | undefined;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (init?.method === "POST" && String(input).endsWith("/clients")) {
      late = () => clients.push({ id: "u-late", kind: "client", name: "Field tablet", access: "projects", created_at: t(59) });
      throw new TypeError("Failed to fetch");
    }
    return fakeFetch(input, init);
  });
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.click(screen.getByRole("button", { name: "Create client" }));
  const alert = await screen.findByRole("alert");
  await waitFor(() => expect(alert.textContent).toContain("is listed yet"));
  expect(alert.textContent).not.toMatch(/was not created|Create it again/);
  late!(); // the write commits after the list was read
  await user.click(within(alert).getByRole("button", { name: "Check again" }));
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("New since this attempt: ID u-late"));
});

// Live updates

test("live changes refresh lists and the open revision's metadata in one batch, keeping selection and focus", async () => {
  const user = await signIn();
  await liveReady();
  const heading = await openChange(user, /Tide gauge review/);
  await waitFor(() => expect(document.activeElement).toBe(heading));
  expect(within(detailPane()).getByText("r2 of r2")).toBeTruthy();
  const history = () => calls.filter((c) => c.path === "/projects/p1/history").length;
  const before = history();

  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Agent wording", created_at: t(30) }));
  objects.handoff.revs.push(rev(2, "Request a second quote", { created_at: t(31) }));
  change({ kind: "objects", project_id: "p1", object_id: "report", revision: 3 });
  change({ kind: "objects", project_id: "p1", object_id: "handoff", revision: 2 });
  change({ kind: "objects", project_id: "p2", object_id: "pier", revision: 1 });

  expect(await within(detailPane()).findByText("r2 of r3")).toBeTruthy();
  expect(screen.getByText(/Earlier revision. The current revision is r3./)).toBeTruthy();
  expect(within(detailPane()).getByText(/drifts 9 mm/)).toBeTruthy(); // still the chosen revision
  // The Activity list behind the entry refreshed too.
  expect(await screen.findByRole("button", { name: /Request a second quote/, hidden: true })).toBeTruthy();
  await new Promise((done) => setTimeout(done, 400));
  expect(history()).toBe(before + 1); // three notices, one reload; the other project's notice reloads nothing here
  expect(document.activeElement).toBe(heading);
  expect(screen.getByRole("heading", { level: 1, name: /Tide gauge review/ })).toBe(heading);
  await backToList(user);
  expect(screen.getByRole("button", { name: /Request a second quote/ })).toBeTruthy();
});

test("a revision saved elsewhere while editing is announced, never merged, and can be compared", async () => {
  const user = await signIn();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  const box = screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
  await user.clear(box);
  await user.type(box, "My draft");

  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Client A wording", created_at: t(30) }));
  change({ kind: "objects", project_id: "p1", object_id: "report", revision: 3 });
  const notice = (await screen.findByText(/r3 of this note was saved after r2/)).closest("p")!;
  expect(box.value).toBe("My draft");
  expect(document.activeElement).toBe(box);
  expect(screen.getByRole("heading", { name: "Edit note (r2)" })).toBeTruthy();

  await user.click(within(notice).getByRole("button", { name: "Compare now" }));
  const alert = await screen.findByRole("alert");
  expect(within(await within(alert).findByRole("figure", { name: "Latest r3" })).getByText(/Client A wording/)).toBeTruthy();
  expect(within(alert).getByRole("figure", { name: "Your draft" }).textContent).toContain("My draft");
  expect(posts()).toHaveLength(0);
  await user.click(within(alert).getByRole("button", { name: "Keep my draft over r3" }));
  expect(screen.queryByText(/was saved after r2/)).toBeNull();
  expect(box.value).toBe("My draft");
});

test("a dropped stream shows offline, keeps manual use, reconnects and refreshes; the token never goes in the URL", async () => {
  const user = await signIn();
  await liveReady();
  expect(socket().url).toMatch(/^ws:\/\/[^/?]+\/api\/v1\/live$/);
  expect(JSON.parse(socket().sent[0])).toEqual({ type: "auth", token: "owner-token" });
  expect(await screen.findByText("Live")).toBeTruthy();
  await user.click(await screen.findByRole("button", { name: "Activity" }));
  await screen.findAllByRole("button", { name: /Tide gauge review/ });

  const first = socket();
  first.drop(1006);
  expect(screen.getByText(/Offline: reconnecting/)).toBeTruthy();
  const n = calls.length;
  await user.click(screen.getByRole("button", { name: "Refresh" }));
  await waitFor(() => expect(calls.slice(n).map((c) => c.path)).toContain("/projects/p1/history"));

  objects.report.revs.push(rev(3, "Tide gauge review", { created_at: t(30) }));
  const m = calls.length;
  await waitFor(() => expect(socket()).not.toBe(first), { timeout: 3000 });
  expect(calls.length).toBe(m); // nothing reloads until the stream is back
  await liveReady();
  await waitFor(() => expect(calls.slice(m).map((c) => c.path)).toEqual(expect.arrayContaining(["/projects", "/projects/p1/history"])));
  await waitFor(() => expect(screen.getAllByRole("button", { name: /Tide gauge review/ })).toHaveLength(3)); // r3 is listed
  expect(screen.getByText("Live")).toBeTruthy();
});

test("a revision saved while the stream was down is announced to the draft after reconnecting", async () => {
  const user = await signIn();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " more");
  const first = socket();
  first.drop(1006);
  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Offline edit", created_at: t(30) }));
  await waitFor(() => expect(socket()).not.toBe(first), { timeout: 3000 });
  await liveReady();
  expect(await screen.findByText(/r3 of this note was saved after r2/)).toBeTruthy();
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toContain(" more");
});

test("a client created elsewhere joins the list and keep a shown token", async () => {
  const user = await openClients();
  await liveReady();
  await user.type(screen.getByLabelText("Client name"), "Field tablet");
  await user.keyboard("{Enter}");
  const token = (await screen.findByLabelText("Client token")) as HTMLInputElement;

  clients.push({ id: "u-cli", kind: "client", name: "CLI laptop", access: "read", created_at: t(56) });
  change({ kind: "clients" });
  expect(await within(clientList()).findByText("CLI laptop")).toBeTruthy();
  expect((await accessOf("CLI laptop")).value).toBe("read");
  expect(token.value).toBe("secret-token-3");
  expect(screen.getByLabelText("Client token")).toBe(token);
});

test("a stream closed as unauthenticated checks the token and signs out if it was rotated", async () => {
  await signIn();
  await liveReady();
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  vi.mocked(fetch).mockImplementation(async () => json(401, { error: { code: "unauthenticated", message: "invalid or revoked token" } }));
  socket().drop(4401);
  expect(await screen.findByText(/The token was rejected/)).toBeTruthy();
  expect(FakeSocket.all).toHaveLength(1); // no reconnect with a rejected token
});

test("writes made before the first ready, even across a failed first connection, show once the stream is ready", async () => {
  const user = await signIn();
  await user.click(await screen.findByRole("button", { name: "Activity" }));
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  const first = socket();
  first.drop(1006); // the first attempt fails before ready
  expect(screen.getByText(/Offline: reconnecting/)).toBeTruthy();
  const n = calls.length;
  await user.click(screen.getByRole("button", { name: "Refresh" })); // manual use still works
  await waitFor(() => expect(calls.slice(n).map((c) => c.path)).toContain("/projects/p1/history"));

  objects.report.revs.push(rev(3, "Tide gauge review", { created_at: t(30) })); // written while disconnected
  await waitFor(() => expect(socket()).not.toBe(first), { timeout: 3000 });
  expect(screen.getAllByRole("button", { name: /Tide gauge review/ })).toHaveLength(2);
  await liveReady(); // the first ready this view ever sees
  await waitFor(() => expect(screen.getAllByRole("button", { name: /Tide gauge review/ })).toHaveLength(3)); // r3 is listed
  expect(screen.getByText("Live")).toBeTruthy();
});

test("a draft opened before the first ready learns of a revision saved before it", async () => {
  const user = await signIn();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " more");
  objects.report.revs.push(rev(3, "Tide gauge review", { body: "Elsewhere", created_at: t(30) }));
  await liveReady();
  expect(await screen.findByText(/r3 of this note was saved after r2/)).toBeTruthy();
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toContain(" more");
});

test("notices in one batch keep the highest revision per object, whatever their order", async () => {
  const user = await signIn();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  objects.report.revs.push(rev(3, "Tide gauge review", { created_at: t(30) }), rev(4, "Tide gauge review", { created_at: t(31) }));
  change({ kind: "objects", project_id: "p1", object_id: "report", revision: 4 });
  change({ kind: "objects", project_id: "p1", object_id: "report", revision: 3 });
  expect(await screen.findByText(/r4 of this note was saved after r2/)).toBeTruthy();
  change({ kind: "objects", project_id: "p1", object_id: "report", revision: 3 }); // a late, older notice
  await new Promise((done) => setTimeout(done, 400));
  expect(screen.getByText(/r4 of this note was saved after r2/)).toBeTruthy();
});

test("replaced and stopped sockets are inert, and a stopped socket never sends the token", async () => {
  const user = await signIn();
  await liveReady();
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  const first = socket();
  FakeSocket.autoOpen = false;
  first.drop(1006);
  await waitFor(() => expect(socket()).not.toBe(first), { timeout: 3000 });
  const second = socket(); // still connecting
  const n = calls.length;
  act(() => first.onopen?.());
  first.serve({ type: "ready" });
  first.serve({ type: "change", kind: "projects" });
  first.drop(1006);
  await new Promise((done) => setTimeout(done, 400));
  expect(first.sent).toHaveLength(1);
  expect(calls.length).toBe(n);
  expect(screen.getByText(/Offline: reconnecting/)).toBeTruthy();
  expect(FakeSocket.all).toHaveLength(2);

  await signOutNow(user); // opening settings loads the connections it shows
  const m = calls.length;
  expect(second.closedWith).toBe(1000);
  act(() => second.onopen?.()); // opens late, after sign-out
  second.serve({ type: "ready" });
  second.drop(1006);
  await new Promise((done) => setTimeout(done, 1600));
  expect(second.sent.length).toBe(0);
  expect(FakeSocket.all).toHaveLength(2); // no retry after sign-out
  expect(calls.length).toBe(m);
});

test("a socket that cannot even be constructed leaves the view usable and is retried", async () => {
  let fail = true;
  vi.stubGlobal(
    "WebSocket",
    class extends FakeSocket {
      constructor(url: string) {
        if (fail) throw new SyntaxError("blocked");
        super(url);
      }
    },
  );
  const user = await signIn();
  await user.click(await screen.findByRole("button", { name: "Activity" }));
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  expect(screen.getByText(/Offline: reconnecting/)).toBeTruthy();
  expect(FakeSocket.all).toHaveLength(0);
  const n = calls.length;
  await user.click(screen.getByRole("button", { name: "Refresh" }));
  await waitFor(() => expect(calls.slice(n).map((c) => c.path)).toContain("/projects/p1/history"));
  fail = false;
  await waitFor(() => expect(FakeSocket.all).toHaveLength(1), { timeout: 3000 });
  await liveReady();
  expect(await screen.findByText("Live")).toBeTruthy();
});

// OIDC sign-in. The session cookie is HttpOnly: the fake server decides from credentials and the missing header alone.
const signedInByOidc = () => screen.findByText(/Signed in as Owner until/);
const noSecrets = () => {
  onlyPrefs("Owner");
  expect(document.cookie).toBe("");
  expect(location.href).not.toMatch(/token|code=|state=/);
};

test("with no other method or its status unavailable, only the token form is offered", async () => {
  const user = await signIn("owner-token", true);
  expect(await screen.findByText(/Signed in as Owner/)).toBeTruthy();
  expect(screen.queryByText(/Signed in as Owner until/)).toBeNull();
  expect(authCalls.every((c) => c.init.credentials === "same-origin" && !c.init.headers)).toBe(true);
  expect(calls.every((c) => c.headers.Authorization === "Bearer owner-token" && c.credentials === "omit")).toBe(true);
  await liveReady();
  expect(JSON.parse(socket().sent[0])).toEqual({ type: "auth", token: "owner-token" });
  await signOutNow(user);
  expect(screen.getByRole("status").textContent).toContain("Signed out. The token was cleared");
  expect(authCalls.some((c) => c.method === "POST")).toBe(false); // a token sign-out stays local
  expect(screen.queryByRole("link", { name: "Sign in with SSO" })).toBeNull();
  cleanup();

  // The methods cannot be read: the token stands in and the check can be repeated.
  oidc = { enabled: true, session: false, status: "fail" };
  const u2 = userEvent.setup();
  render(<App />);
  const retry = await screen.findByRole("button", { name: "Check again" });
  expect(screen.getByText(/The ways to sign in could not be read/)).toBeTruthy();
  expect((screen.getByRole("button", { name: "Sign in" }) as HTMLButtonElement).disabled).toBe(false);
  oidc.status = undefined;
  await u2.click(retry);
  const link = await screen.findByRole("link", { name: "Sign in with SSO" });
  expect(link.getAttribute("href")).toBe("/auth/oidc/login"); // from Home; any other place is named
  expect(screen.queryByLabelText("Owner token")).toBeNull(); // SSO is the only way in
  noSecrets();
});

test("an OIDC session enters without a token, writes over REST with the cookie only and subscribes without a token", async () => {
  oidc = { enabled: true, session: true };
  const user = userEvent.setup();
  atProject();
  render(<App />, { reactStrictMode: true });
  await signedInByOidc();
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  await openProjects(user);
  await user.click(screen.getByRole("button", { name: "New project" }));
  await user.type(screen.getByLabelText("Name"), "Dock audit");
  await user.click(screen.getByRole("button", { name: "Create project" }));
  await waitFor(() => expect(projects.some((x) => x.slug === "dock-audit")).toBe(true));
  const post = calls.find((c) => c.method === "POST" && c.path === "/projects")!;
  expect(post.headers["Content-Type"]).toBe("application/json");
  expect(calls.every((c) => !("Authorization" in c.headers) && c.credentials === "same-origin")).toBe(true);
  await liveReady();
  expect(JSON.parse(socket().sent[0])).toEqual({ type: "auth" });
  expect(await screen.findByText("Live")).toBeTruthy();
  noSecrets();

  // The session expires on the server: the stream is closed as unauthenticated, one check confirms it, and the view
  // returns to sign-in without reconnecting or entering again by itself.
  oidc.session = false;
  const sockets = FakeSocket.all.length;
  socket().drop(4401);
  expect(await screen.findByText("Your session ended or expired. Sign in again.")).toBeTruthy();
  expect(FakeSocket.all).toHaveLength(sockets);
  expect(await screen.findByRole("link", { name: "Sign in with SSO" })).toBeTruthy();
});

test("OIDC sign-out asks before dropping a draft, ends the server session, and a failure claims nothing", async () => {
  oidc = { enabled: true, session: true, logout: json(403, { error: { code: "forbidden", message: "cross-origin request refused" } }) };
  const user = userEvent.setup();
  atProject();
  render(<App />);
  await signedInByOidc();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " draft");
  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  await signOutNow(user);
  expect(ask).toHaveBeenCalledTimes(1);
  expect(authCalls.some((c) => c.method === "POST")).toBe(false);

  ask.mockReturnValue(true);
  await signOutNow(user);
  expect((await screen.findByRole("alert")).textContent).toContain("Not signed out: cross-origin request refused");
  expect((screen.getByRole("textbox", { name: "Body", hidden: true }) as HTMLTextAreaElement).value).toContain(" draft"); // kept behind settings
  expect(screen.getByText(/Signed in as Owner/)).toBeTruthy();
  expect(socket().closedWith).toBeUndefined();

  // While the request is pending nothing can be edited, so a late success cannot drop typing after the confirmation.
  const held = deferred();
  oidc.logout = held.promise;
  await signOutNow(user);
  expect((screen.getByRole("button", { name: "Signing out…" }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByRole("textbox", { name: "Body", hidden: true }).closest("[inert]")).not.toBeNull();
  held.resolve();
  expect(await screen.findByText(/Signed out of Cellar/)).toBeTruthy();
  const out = authCalls.filter((c) => c.method === "POST");
  expect(out.at(-1)).toMatchObject({ path: "/api/v1/auth/logout", init: { credentials: "same-origin" } });
  expect(out.at(-1)!.init.body).toBeUndefined();
  expect(oidc.session).toBe(false);
  await waitFor(() => expect(socket().closedWith).toBe(1000)); // closed by an effect, after the page shows it
  expect(await screen.findByRole("link", { name: "Sign in with SSO" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Continue your session" })).toBeNull();
  noSecrets();
});

const html = (status: number) => new Response("<html><body>Proxy says <b>sign in here</b></body></html>", { status, headers: { "Content-Type": "text/html" } });

test("a status that is not Cellar's (proxy HTML, malformed JSON, a redirect) leaves the token form and a retry", async () => {
  const redirected = json(200, { oidc_enabled: true, session: { expires_at: t(59) } });
  Object.defineProperty(redirected, "redirected", { value: true });
  const bad = [
    html(200), json(200, null), json(200, { oidc_enabled: "yes" }), json(200, { oidc_enabled: true, session: "open" }), redirected,
    new Response(null, { status: 204 }), // no status at all
    json(200, { oidc_enabled: true, session: null }),
    json(200, { oidc_enabled: true, session: { expires_at: 1766048340 } }),
    json(200, { oidc_enabled: true, session: { expires_at: "soon" } }), // not a time
  ];
  for (const res of bad) {
    oidc = { enabled: true, session: true, status: res };
    const user = userEvent.setup();
    render(<App />);
    const retry = await screen.findByRole("button", { name: "Check again" });
    expect(document.body.textContent).not.toMatch(/Proxy says|sign in here/);
    expect(screen.queryByRole("button", { name: "Continue your session" })).toBeNull();
    expect(screen.queryByText(/Signed in as Owner/)).toBeNull(); // nothing entered by itself
    oidc.status = undefined;
    await user.click(retry);
    await signedInByOidc(); // a well-formed status on retry resumes as a first check would
    cleanup();
  }
  oidc = { enabled: true, session: false, status: html(200) };
  await signIn("owner-token");
  expect(await screen.findByText(/Signed in as Owner/)).toBeTruthy();
  noSecrets();
});

test("an OIDC sign-out not confirmed by Cellar's 204 keeps the workspace and draft, and can be retried", async () => {
  oidc = { enabled: true, session: true };
  const user = userEvent.setup();
  atProject();
  render(<App />);
  await signedInByOidc();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " draft");
  vi.spyOn(window, "confirm").mockReturnValue(true);
  // A proxy's 404 or 200 page, or a 2xx with JSON, all look like success to a careless client.
  for (const res of [html(404), html(200), json(200, { ok: true }), new Response(null, { status: 202 }), new Response(null, { status: 205 })]) {
    oidc.logout = res;
    await signOutNow(user);
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(/^Not signed out: /);
    expect(alert.textContent).not.toMatch(/Proxy says|sign in here/);
    const button = screen.getByRole("button", { name: "Sign out" });
    expect(document.activeElement).toBe(button);
    const body = screen.getByRole("textbox", { name: "Body", hidden: true }) as HTMLTextAreaElement;
    expect(body.closest("[inert]")).toBeNull();
    expect(body.value).toContain(" draft");
    expect(screen.getByText(/Signed in as Owner/)).toBeTruthy();
    expect(socket().closedWith).toBeUndefined();
  }
  expect(oidc.session).toBe(true);

  // A delayed failure releases the workspace again; typing there afterwards is kept.
  const held = deferred();
  oidc.logout = held.promise;
  oidc.enabled = false; // Cellar's own 404: still not a confirmed sign-out
  await signOutNow(user);
  expect(screen.getByRole("textbox", { name: "Body", hidden: true }).closest("[inert]")).not.toBeNull();
  held.resolve();
  expect((await screen.findByRole("alert")).textContent).toContain("Not signed out: OIDC sign-in is not enabled");
  await toProject(user);
  await user.type(screen.getByRole("textbox", { name: "Body" }), " more");
  expect((screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement).value).toContain(" draft more");

  oidc.enabled = true;
  oidc.logout = undefined;
  await signOutNow(user);
  expect(await screen.findByText(/Signed out of Cellar/)).toBeTruthy();
  expect(oidc.session).toBe(false);
});

test("an OIDC sign-out with no answer is abandoned in time, reported unconfirmed, and keeps the draft for a retry", async () => {
  oidc = { enabled: true, session: true, logout: new Promise<void>(() => {}) }; // never answers
  const user = userEvent.setup();
  atProject();
  render(<App />);
  await signedInByOidc();
  await liveReady();
  await openChange(user, /Tide gauge review/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  await user.type(screen.getByRole("textbox", { name: "Body" }), " draft");
  vi.spyOn(window, "confirm").mockReturnValue(true);

  await openSettings(user, "Account");
  vi.useFakeTimers();
  fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
  expect(screen.getByRole("textbox", { name: "Body", hidden: true }).closest("[inert]")).not.toBeNull();
  await act(() => vi.advanceTimersByTimeAsync(LOGOUT_TIMEOUT - 1));
  expect(screen.getByRole("button", { name: "Signing out…" })).toBeTruthy(); // not abandoned early
  await act(() => vi.advanceTimersByTimeAsync(1));
  vi.useRealTimers();

  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("Not signed out: Cellar did not confirm the sign-out in time, so the session may still be open. Try again.");
  const body = screen.getByRole("textbox", { name: "Body", hidden: true }) as HTMLTextAreaElement;
  expect(body.closest("[inert]")).toBeNull();
  expect(body.value).toContain(" draft");
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Sign out" }));
  expect(screen.getByText(/Signed in as Owner/)).toBeTruthy();
  expect(socket().closedWith).toBeUndefined();
  expect(oidc.session).toBe(true);

  oidc.logout = undefined;
  await signOutNow(user);
  expect(await screen.findByText(/Signed out of Cellar/)).toBeTruthy();
  expect(oidc.session).toBe(false);
});

test("callback errors show fixed text only and leave the rest of the address intact", async () => {
  history.replaceState({ keep: 1 }, "", "/?view=x&oidc_error=%3Cimg%20src%3Dx%20onerror%3Dalert(1)%3E#frag");
  render(<App />, { reactStrictMode: true });
  expect((await screen.findByRole("alert")).textContent).toBe("SSO sign-in failed. Start it again.");
  expect(document.querySelector("img")).toBeNull();
  expect(location.pathname + location.search + location.hash).toBe("/?view=x#frag");
  expect(history.state).toEqual({ keep: 1 });
  cleanup();

  history.replaceState(null, "", "/?oidc_error=not_owner");
  oidc = { enabled: true, session: false };
  render(<App />);
  expect((await screen.findByRole("alert")).textContent).toBe("That SSO account is not this Cellar's owner.");
  expect(location.search).toBe("");
  expect(await screen.findByRole("link", { name: "Sign in with SSO" })).toBeTruthy();
  expect(screen.queryByLabelText("Owner token")).toBeNull();
});

test("a token sign-in started while a session check is pending wins, and late cookie results are ignored", async () => {
  // The session check is pending when the token is submitted; it answers first, and is still ignored.
  oidc = { enabled: false, session: true };
  const me = deferred();
  gates["GET /me"] = me.promise;
  const user = userEvent.setup();
  render(<App />, { reactStrictMode: true });
  expect(await screen.findByText("Opening your session…")).toBeTruthy();
  await user.type(screen.getByLabelText("Owner token"), "owner-token");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  delete gates["GET /me"];
  me.resolve();
  expect(await screen.findByText(/Signed in as Owner/)).toBeTruthy();
  await new Promise((done) => setTimeout(done, 50));
  expect(screen.queryByText(/Signed in as Owner until/)).toBeNull();
  await liveReady();
  expect(JSON.parse(socket().sent[0])).toEqual({ type: "auth", token: "owner-token" });
  expect(calls.filter((c) => c.path !== "/me").every((c) => c.headers.Authorization === "Bearer owner-token" && c.credentials === "omit")).toBe(true);

  // After a token sign-out the cookie session is offered, not entered by itself; a 401 left over from the token
  // session then never signs the new one out.
  const held = deferred();
  vi.mocked(fetch).mockImplementation(async (input, init = {}) => {
    if ((init.headers as Record<string, string> | undefined)?.Authorization && String(input).endsWith("/objects")) {
      await held.promise;
      return json(401, { error: { code: "unauthenticated", message: "invalid or revoked token" } });
    }
    return fakeFetch(input, init);
  });
  change({ kind: "objects", project_id: "p1" }); // a reload with the token is still pending at sign-out
  await new Promise((done) => setTimeout(done, 300));
  await signOutNow(user);
  await user.click(await screen.findByRole("button", { name: "Continue your session" }));
  await signedInByOidc();
  held.resolve();
  await new Promise((done) => setTimeout(done, 50));
  expect(screen.getByText(/Signed in as Owner until/)).toBeTruthy();
  expect(screen.queryByText(/The token was rejected/)).toBeNull();
  noSecrets();
});

test("the owner signs in with a username and password; a wrong one says so and nothing else is offered", async () => {
  oidc = { enabled: false, password: true, session: false };
  const user = userEvent.setup();
  render(<App />, { reactStrictMode: true });
  await user.type(await screen.findByLabelText("Username"), "leo");
  await user.type(screen.getByLabelText("Password"), "nope");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Wrong username or password.");
  expect(screen.queryByRole("link", { name: "Sign in with SSO" })).toBeNull();
  expect(screen.queryByLabelText("Owner token")).toBeNull();
  await user.clear(screen.getByLabelText("Password"));
  await user.type(screen.getByLabelText("Password"), "correct horse battery");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await signedInByOidc();
  expect(calls.every((c) => !("Authorization" in c.headers))).toBe(true);
  await signOutNow(user);
  expect(await screen.findByLabelText("Username")).toBeTruthy();
  noSecrets();
});

test("an MCP client waits for the sign-in, gets the access the owner chooses, and can be refused or reuse a client", async () => {
  const go = vi.spyOn(browser, "go").mockImplementation(() => {});
  const query = "client_id=x&redirect_uri=http%3A%2F%2Flocalhost%3A4123%2Fcallback&state=s";
  const open = async () => {
    history.replaceState(null, "", `/connect#${query}`);
    const user = userEvent.setup();
    render(<App />);
    return user;
  };
  const decision = () => calls.filter((c) => c.path === "/oauth/decision").at(-1)!.body;

  oidc = { enabled: true, password: true, session: false };
  let user = await open();
  expect(await screen.findByText(/An MCP client is asking to connect/)).toBeTruthy();
  // SSO comes back to the same request.
  expect((await screen.findByRole("link", { name: "Sign in with SSO" })).getAttribute("href")).toBe(`/auth/oidc/login?back=${encodeURIComponent(`/connect#${query}`)}`);
  expect(screen.queryByLabelText("Password")).toBeNull();
  cleanup();
  oidc.session = true; // back from the provider
  user = await open();
  expect(await screen.findByRole("heading", { name: "Connect Claude Code?" })).toBeTruthy();
  expect(calls.find((c) => c.path === "/oauth/request")!.query).toBe(`?request=${encodeURIComponent(query)}`);
  expect(screen.getByText("an application on this device (localhost:4123)")).toBeTruthy();
  expect((screen.getByLabelText("Access") as HTMLSelectElement).value).toBe("projects");
  expect(calls.some((c) => c.path === "/oauth/decision")).toBe(false);
  await user.selectOptions(screen.getByLabelText("Access"), "read");
  expect(screen.getByText("Reads every project and Global, and changes nothing.")).toBeTruthy();
  await user.clear(screen.getByLabelText("Client name"));
  await user.click(screen.getByRole("button", { name: "Allow" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  await user.type(screen.getByLabelText("Client name"), "Laptop");
  await user.click(screen.getByRole("button", { name: "Allow" }));
  expect(await screen.findByRole("heading", { name: "Allowed" })).toBeTruthy();
  expect(decision()).toEqual({ request: query, allow: true, name: "Laptop", access: "read" });
  expect(go).toHaveBeenLastCalledWith("http://localhost:4123/callback?code=c1");
  await user.click(screen.getByRole("button", { name: "Open Cellar" }));
  expect(await screen.findByRole("region", { name: "Spaces" })).toBeTruthy();
  expect(location.pathname).toBe("/");
  cleanup();

  user = await open(); // the session is still there
  await user.selectOptions(await screen.findByLabelText("Connect as"), "u-a");
  expect(screen.queryByLabelText("Access")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Allow" }));
  await screen.findByRole("heading", { name: "Allowed" });
  expect(decision()).toEqual({ request: query, allow: true, client_id: "u-a" });
  cleanup();

  user = await open();
  await user.click(await screen.findByRole("button", { name: "Refuse" }));
  expect(await screen.findByRole("heading", { name: "Refused" })).toBeTruthy();
  expect(decision()).toEqual({ request: query, allow: false });
  expect(go).toHaveBeenLastCalledWith("http://localhost:4123/callback?error=access_denied");
});

const gemini = { name: "gemini", provider: "gemini", endpoint: "https://generativelanguage.googleapis.com/v1beta", model: "gemini-embedding-001", dimensions: 768, request_dimensions: true, preprocessing: "gemini-retrieval-prefix-v1", has_key: true };
const local = { name: "local", provider: "openai-compatible", endpoint: "http://embedder.lan:8080/v1", model: "nomic-embed-text", dimensions: 1024, request_dimensions: false, preprocessing: "openai-v1", has_key: false };
const semCalls = () => calls.filter((c) => c.path.includes("/semantic"));
// The search mode over the results; it stays readable while the settings page hides it.
const toggle = () => screen.getByRole("button", { name: /Search settings/, hidden: true });
const toProject = (user: User) => switchProject(user, /^Harbor survey/); // back from Settings
const panel = () => screen.getByRole("region", { name: "Semantic search" });

test("without profiles, search stays local and the settings explain how to get semantic search", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await searchFor(user, "G-7");
  await waitFor(() => expect(toggle().getAttribute("aria-label")).toMatch(/^Local search only/));
  expect(await screen.findByText(/Searched on this server only/)).toBeTruthy();
  await user.click(toggle());
  expect(screen.getByRole("button", { name: "Search", current: "page" })).toBeTruthy();
  expect(within(panel()).getByText(/^No provider yet, so search is local only/)).toBeTruthy();
  expect(within(panel()).getByText(/Private notes are indexed locally only/)).toBeTruthy();
  expect(within(panel()).queryByRole("button", { name: /Disable/ })).toBeNull();
  expect(semCalls().map((c) => c.method)).toEqual(["GET"]);
});

test("tests, then explicitly activates a profile without resending the shown query, and reports hybrid and fallback results", async () => {
  catalog = [gemini, local];
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await searchFor(user, "budget");
  expect(await screen.findByText("1 result for “budget”, best first")).toBeTruthy();

  await user.click(toggle());
  const card = within(within(panel()).getByRole("listitem", { name: "gemini" }));
  expect(card.getByText("https://generativelanguage.googleapis.com/v1beta")).toBeTruthy();
  expect(card.getByText("gemini-embedding-001")).toBeTruthy();
  expect(card.getByText("768 (requested)")).toBeTruthy();
  expect(within(panel()).getByText(/Cellar semantic search connection test\./)).toBeTruthy();
  const activate = card.getByRole("button", { name: "Activate gemini" }) as HTMLButtonElement;
  expect(activate.disabled).toBe(true); // only after a passing test

  await user.click(card.getByRole("button", { name: "Test gemini" }));
  expect(await within(panel()).findByText(/Test passed\. Activate gemini/)).toBeTruthy();
  expect(semCalls().at(-1)).toMatchObject({ method: "POST", path: "/semantic/test", body: { profile: "gemini" } });
  const before = searches().length;
  await user.click(card.getByRole("button", { name: "Activate gemini" }));
  expect(await within(panel()).findByText(/Semantic search is on with gemini/)).toBeTruthy();
  expect(semCalls().at(-1)).toMatchObject({ method: "PUT", body: { profile: "gemini" } });
  expect(within(panel()).getByText(/Indexing in the background/).parentElement!.textContent).toContain("3 stored, 1 skipped, 1 failed");
  expect(within(panel()).getByText(/Last indexing error: rate limited by the provider/)).toBeTruthy();

  // The shown results are dropped and nothing goes to the new provider until the owner searches, typing included.
  expect(screen.queryByText(/result for “budget”/)).toBeNull();
  await new Promise((done) => setTimeout(done, 50));
  expect(searches()).toHaveLength(before);

  await toProject(user);
  // A project's search reaches the provider; the search of everything, by words only, does not.
  const projectSearches = () => calls.filter((c) => /^\/projects\/.+\/search$/.test(c.path)).length;
  const sent = projectSearches();
  await user.keyboard("/");
  await user.type(paletteField(), "budget");
  await new Promise((done) => setTimeout(done, 250));
  expect(projectSearches()).toBe(sent);
  await user.click(within(palette()).getByRole("option", { name: "Search the text for “budget”" })); // sent only when the owner asks
  expect(await screen.findByText("2 results for “budget”, best first (hybrid)")).toBeTruthy();
  expect(screen.getByText(/Local and semantic matches via gemini/)).toBeTruthy();
  expect(toggle().getAttribute("aria-label")).toMatch(/Local \+ semantic via gemini \(generativelanguage\.googleapis\.com\)/);

  semanticHits = false;
  sem.last_search = "transient";
  await searchFor(user, "nothing");
  expect(await screen.findByText(/Local matches only this time/)).toBeTruthy();
  expect(screen.getByText(/None of the words appear/)).toBeTruthy();
  const gets = semCalls().filter((c) => c.method === "GET").length;
  await user.click(toggle());
  await user.click(within(panel()).getByRole("button", { name: "Refresh" }));
  expect(await within(panel()).findByText(/Last semantic query error: temporary provider or network failure/)).toBeTruthy();
  expect(semCalls().filter((c) => c.method === "GET")).toHaveLength(gets + 1);

  // Switching needs its own passing test.
  const other = within(within(panel()).getByRole("listitem", { name: "local" }));
  expect((other.getByRole("button", { name: "Switch to local" }) as HTMLButtonElement).disabled).toBe(true);
  expect(other.getByText("1024 (native)")).toBeTruthy();
});

test("adds a provider with its key, tests it on saving, and edits and deletes it", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openSettings(user, "Search");
  await user.click(await within(panel()).findByRole("button", { name: "Add provider" }));
  const form = () => within(within(panel()).getByRole("form"));
  const save = () => user.click(form().getByRole("button", { name: "Save and test" }));
  const key = () => form().getByLabelText(/^API key/) as HTMLInputElement;
  expect(key().type).toBe("password");

  // What the server refuses shows in the form, which stays as it was.
  await user.type(key(), "bad key");
  await save();
  expect((await form().findByRole("alert")).textContent).toMatch(/API key contains whitespace/);
  await user.clear(key());
  await user.type(key(), "sk-1");
  await save();
  expect(await within(panel()).findByText(/Test passed\. Activate gemini/)).toBeTruthy();
  expect(semCalls().slice(-2).map((c) => [c.method, c.path])).toEqual([["PUT", "/semantic/profiles/gemini"], ["POST", "/semantic/test"]]);
  expect(semCalls().at(-2)!.body).toEqual({ provider: "gemini", endpoint: "https://generativelanguage.googleapis.com/v1beta", model: "gemini-embedding-2", dimensions: 3072, request_dimensions: false, api_key: "sk-1" });
  expect(within(panel()).queryByRole("form")).toBeNull();
  expect(document.body.innerHTML).not.toContain("sk-1");
  onlyPrefs("sk-1");

  // Editing starts without the key and may leave it out.
  await user.click(within(panel()).getByRole("button", { name: "Edit gemini" }));
  expect(key().value).toBe("");
  await user.clear(form().getByLabelText("Dimensions"));
  await user.type(form().getByLabelText("Dimensions"), "768");
  await save();
  await waitFor(() => expect(semCalls().at(-2)!.body).toMatchObject({ dimensions: 768, api_key: "" }));

  // While active, only the key can change and there is no Delete.
  await user.click(await within(panel()).findByRole("button", { name: "Activate gemini" }));
  await within(panel()).findByText(/Semantic search is on with gemini/);
  expect(within(panel()).queryByRole("button", { name: "Delete gemini…" })).toBeNull();
  await user.click(within(panel()).getByRole("button", { name: "Edit gemini" }));
  expect((form().getByLabelText("Model") as HTMLInputElement).disabled).toBe(true);
  expect(key().disabled).toBe(false);
  await user.click(form().getByRole("button", { name: "Cancel" }));

  // A second one of another kind. A key typed before choosing the provider is dropped.
  await user.click(within(panel()).getByRole("button", { name: "Add provider" }));
  expect((form().getByLabelText("Name") as HTMLInputElement).value).toBe(""); // gemini is taken
  await user.type(key(), "sk-2");
  await user.selectOptions(form().getByLabelText("Provider"), "openai-compatible");
  expect(key().value).toBe("");
  await user.type(form().getByLabelText("Address"), "http://embeddings:8000/v1");
  await user.type(form().getByLabelText("Model"), "nomic");
  await user.type(form().getByLabelText("Dimensions"), "768");
  await save();
  expect(await within(panel()).findByText(/Test passed\. Activate local/)).toBeTruthy();
  await user.click(within(panel()).getByRole("button", { name: "Delete local…" }));
  await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Delete" }));
  expect(await within(panel()).findByText("Deleted local and its key.")).toBeTruthy();
  expect(within(panel()).queryByRole("listitem", { name: "local" })).toBeNull();
});

test("a failed test shows its category, and disable stays usable during a slow test and cancels it", async () => {
  catalog = [gemini];
  testResult = { gemini: "rate_limited" };
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openSettings(user, "Search");
  const card = () => within(within(panel()).getByRole("listitem", { name: "gemini" }));
  await user.click(card().getByRole("button", { name: "Test gemini" }));
  expect(await within(panel()).findByText("Test failed: rate limited by the provider")).toBeTruthy();
  expect(await card().findByText("Last test: rate limited by the provider")).toBeTruthy();
  expect((card().getByRole("button", { name: "Activate gemini" }) as HTMLButtonElement).disabled).toBe(true);

  // Active now, then a slow retest.
  testResult = {};
  sem.state = "active";
  sem.active = "gemini";
  await user.click(within(panel()).getByRole("button", { name: "Refresh" }));
  await within(panel()).findByRole("button", { name: "Disable semantic search" });
  const slow = deferred();
  testGate = slow.promise;
  await user.click(card().getByRole("button", { name: "Test gemini" }));
  expect(card().getByRole("button", { name: "Testing…" })).toBeTruthy();
  expect(within(panel()).getByText("Disabling cancels the running test.")).toBeTruthy();
  const disable = within(panel()).getByRole("button", { name: "Disable semantic search" }) as HTMLButtonElement;
  expect(disable.disabled).toBe(false);
  await user.click(disable);
  expect(await within(panel()).findByText(/Semantic search is off/)).toBeTruthy();
  slow.resolve();
  await waitFor(() => expect(within(panel()).queryByRole("button", { name: "Testing…" })).toBeNull());
  expect(within(panel()).queryByText(/Test failed/)).toBeNull(); // the cancelled test's 409 is stale
  expect(within(panel()).getByText(/Semantic search is off/)).toBeTruthy();

  // Back in the project, the results say which mode found them.
  await toProject(user);
  await searchFor(user, "budget");
  expect(screen.queryByRole("region", { name: "Semantic search" })).toBeNull();
  expect(screen.getByRole("button", { name: /Search settings/ }).getAttribute("aria-label")).toMatch(/^Local search only/);
});

test("an unavailable profile, a load error and a second project all show the server's one semantic state", async () => {
  catalog = [gemini];
  sem = { state: "unavailable", epoch: 0, tested: {}, last: {} };
  semanticDown = true;
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await openSettings(user, "Search");
  expect(within(panel()).getByRole("alert").textContent).toMatch(/Could not load semantic settings: internal error/);
  semanticDown = false;
  await user.click(within(panel()).getByRole("button", { name: "Try again" }));
  expect(await within(panel()).findByText(/could not be loaded/)).toBeTruthy();
  expect(within(panel()).getByRole("button", { name: "Disable semantic search" })).toBeTruthy();

  // A test still pending when the owner opens another project finishes for the whole server.
  const slow = deferred();
  testGate = slow.promise;
  await user.click(within(panel()).getByRole("button", { name: "Test gemini" }));
  await switchProject(user, /Pier repairs/);
  await screen.findByRole("heading", { level: 1, name: "Pier repairs" });
  await searchFor(user, "pier");
  expect(toggle().getAttribute("aria-label")).toMatch(/Semantic profile unavailable, local only/);
  slow.resolve();
  await openSettings(user, "Search");
  expect(await within(panel()).findByText(/Test passed\./)).toBeTruthy();
  await switchProject(user, /Harbor survey/);
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  // Search keeps working throughout.
  await searchFor(user, "budget");
  expect(await screen.findByText("1 result for “budget”, best first")).toBeTruthy();
});

function seedHandoffHistory() {
  const refs = (n: number) => [{ object_id: "report", type: "document", title: "Tide gauge review", section: "Findings", cited_revision: n, current_revision: 2, outdated: n < 2, removed: false }];
  objects.handoff.revs.push(
    rev(2, "Decide G-7 replacement", {
      author: owner,
      created_at: t(12),
      body: "Quote from **Brightwater** due Friday.\n\nKeep the old gauge as spare.",
      fields: { progress: "Quote requested", next_action: "Request quote from Brightwater Marine" },
      references: refs(1),
    }),
    rev(3, "Decide G-7 replacement", {
      created_at: t(14),
      body: "Quote from **Brightwater** due Monday.\n\nKeep the old gauge as spare.",
      fields: { progress: "Quote received", next_action: "Request quote from Brightwater Marine" },
      references: refs(2),
    }),
  );
}
const currentGets = (id: string, n: number) => calls.filter((c) => c.method === "GET" && c.path === `/projects/p1/objects/${id}` && c.query === `?revision=${n}`).length;

test("a historical revision compares with the current one on demand: fields, body, references, authors and changes marked safely", async () => {
  seedHandoffHistory();
  const user = await signIn();
  await openChange(user, /Decide G-7 replacement/);
  await openHistory(user);
  expect(screen.queryByRole("button", { name: "Compare revisions" })).toBeNull(); // the current revision has nothing to compare
  await user.click(within(detailPane()).getByRole("button", { name: "r2 updated" }));
  await screen.findByText(/Earlier revision. The current revision is r3./);
  const before = currentGets("handoff", 3);

  const toggle = screen.getByRole("button", { name: "Compare revisions" });
  expect(toggle.getAttribute("aria-expanded")).toBe("false");
  await user.click(toggle);
  expect(toggle.getAttribute("aria-expanded")).toBe("true");
  const selected = await screen.findByRole("figure", { name: "Selected r2" });
  const current = await screen.findByRole("figure", { name: "Current r3" });
  expect(currentGets("handoff", 3)).toBe(before + 1);
  expect(screen.getByRole("heading", { name: "Compare r2 with current r3" })).toBeTruthy();
  expect(selected.textContent).toContain("Owner");
  expect(current.textContent).toContain("Client A");
  expect([...selected.querySelectorAll("del")].map((d) => d.textContent)).toEqual([
    "[removed: requested]",
    "[removed: Friday.]",
    "[removed: Tide gauge review r1 § Findings\n]",
  ]);
  expect([...current.querySelectorAll("ins")].map((d) => d.textContent)).toEqual([
    "[added: received]",
    "[added: Monday.]",
    "[added: Tide gauge review r2 § Findings\n]",
  ]);
  expect(selected.querySelector("ins") ?? current.querySelector("del")).toBeNull();
  // Markdown is shown as its source text, so ** stays literal and nothing is rendered from it.
  expect(within(current).getByText(/Keep the old gauge as spare/).textContent).toContain("**Brightwater**");
  // The single-revision body gives way to the panes; Back, View current, references and history stay.
  expect(within(detailPane()).queryByRole("article", { name: "Body" })).toBeNull();
  expect(screen.getByRole("button", { name: "View current" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Compare section" })).toBeTruthy();
  expect(screen.getByText("Revision history")).toBeTruthy();

  await user.click(toggle);
  expect(screen.queryByRole("figure", { name: "Selected r2" })).toBeNull();
  expect(within(detailPane()).getByRole("article", { name: "Body" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "View current" }));
  expect(await screen.findByText("r3 of r3")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Compare revisions" })).toBeNull();
});

test("a comparison never shows a stale current revision when the owner navigates or the object changes", async () => {
  seedHandoffHistory();
  const user = await signIn();
  await liveReady();
  await openChange(user, /Decide G-7 replacement/);
  await openHistory(user);
  await user.click(within(detailPane()).getByRole("button", { name: "r2 updated" }));
  await screen.findByText(/Earlier revision. The current revision is r3./);

  // A slow current revision answered after choosing r1 never opens a comparison there.
  const slow = deferred();
  gates["GET /projects/p1/objects/handoff"] = slow.promise;
  await user.click(screen.getByRole("button", { name: "Compare revisions" }));
  expect(await screen.findByText("Loading current revision…")).toBeTruthy();
  delete gates["GET /projects/p1/objects/handoff"];
  await user.click(within(detailPane()).getByRole("button", { name: "r1 created" }));
  await screen.findByText("r1 of r3");
  slow.resolve();
  await new Promise((done) => setTimeout(done, 50));
  expect(screen.queryByRole("figure", { name: /^Current/ })).toBeNull();
  expect(screen.getByRole("button", { name: "Compare revisions" }).getAttribute("aria-expanded")).toBe("false");

  // r1's title carries markup: it is compared as text, and nothing is rendered from it.
  await user.click(screen.getByRole("button", { name: "Compare revisions" }));
  const selected = await screen.findByRole("figure", { name: "Selected r1" });
  expect(selected.querySelector("del")!.textContent).toBe("[removed:  <img src=x onerror=alert(1)>]");
  expect(document.querySelector("img")).toBeNull();

  // A newer current revision replaces the old one in the open comparison.
  objects.handoff.revs.push(rev(4, "Decide G-7 replacement", { created_at: t(16), body: "Quote approved.", fields: { progress: "Done", next_action: "Install the gauge" } }));
  change({ kind: "objects", project_id: "p1", object_id: "handoff", revision: 4 });
  const latest = await screen.findByRole("figure", { name: "Current r4" });
  expect(screen.queryByRole("figure", { name: "Current r3" })).toBeNull();
  expect(latest.textContent).toContain("Quote approved.");
  expect(screen.getByRole("heading", { name: "Compare r1 with current r4" })).toBeTruthy();
});

test("comparing with a removal shows that the current revision removes the entry", async () => {
  const user = await signIn();
  await openChange(user, /Replace gauge G-7/);
  await openHistory(user);
  await user.click(within(detailPane()).getByRole("button", { name: "r1 created" }));
  await user.click(await screen.findByRole("button", { name: "Compare revisions" }));
  const current = await screen.findByRole("figure", { name: "Current r2" });
  expect(current.textContent).toContain("This revision moves the entry to the trash.");
  expect(screen.getByRole("figure", { name: "Selected r1" }).textContent).not.toContain("to the trash");
});

test("a canvas is created empty with a clear privacy choice, opens in the visual editor, saves one batch, and never shows its JSON", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.click(await screen.findByRole("button", { name: "New" }));
  await user.click(screen.getByRole("button", { name: /^Canvas/ }));
  const form = screen.getByRole("form", { name: "New canvas" });
  expect((within(form).getByRole("radio", { name: /Private/ }) as HTMLInputElement).checked).toBe(true);
  await user.click(within(form).getByRole("button", { name: "Create canvas" }));
  expect(within(form).getByRole("alert").textContent).toContain("Enter a title.");
  expect(posts()).toHaveLength(0);
  await user.click(within(form).getByRole("radio", { name: /Shared/ }));
  await user.type(within(form).getByLabelText("Title"), "Pier layout");
  await user.click(within(form).getByRole("button", { name: "Create canvas" }));

  // First use: the empty board offers clear first actions.
  const editor = await screen.findByRole("region", { name: "Canvas editor" });
  const post = posts()[0];
  expect(post.path).toBe("/projects/p1/canvases");
  expect(post.body).toEqual({ type: "document", title: "Pier layout", canvas: { version: 1, elements: [] } });
  expect(post.headers["Idempotency-Key"]).toMatch(/^ui-canvas-/);
  expect(within(editor).getByText("Start your canvas")).toBeTruthy();
  await user.click(within(editor).getByRole("button", { name: "Add a sticky note" }));
  const text = within(editor).getByRole("textbox", { name: "Edit text" });
  expect(document.activeElement).toBe(text);
  await user.type(text, "Check pier 4");
  expect(within(editor).getByText("Unsaved changes")).toBeTruthy();
  await user.click(within(editor).getByRole("button", { name: "Save" }));
  await within(editor).findByText("Saved as r2.");
  const save = posts()[1];
  expect(save.path).toBe("/projects/p1/objects/canvas4/canvas");
  expect(save.headers["Idempotency-Key"]).toMatch(/^ui-canvas-/);
  expect(save.body).toEqual({ expected_revision: 1, upsert: [{ id: expect.stringMatching(/^sticky-/), kind: "sticky", x: expect.any(Number), y: expect.any(Number), width: 200, height: 160, text: "Check pier 4", color: "yellow" }] });
  expect(editor.textContent).not.toMatch(/"kind"|"elements"/);

  await user.click(within(editor).getByRole("button", { name: "Done" }));
  const detail = await screen.findByRole("region", { name: "Revision detail" });
  expect(await within(detail).findByRole("heading", { level: 1, name: "Pier layout" })).toBeTruthy();
  expect(within(detail).getByText("r2 of r2")).toBeTruthy();
  expect((await within(detail).findByRole("region", { name: "Canvas text" })).textContent).toBe("Check pier 4");
  expect(within(detail).getByText("Canvas")).toBeTruthy();
  expect(within(detail).getByRole("button", { name: "Edit canvas" })).toBeTruthy(); // the visual editor, never Markdown
  expect(detail.textContent).not.toMatch(/"kind"|"elements"|sticky/);
  await backToList(user);
  const row = (await within(projectPane()).findByRole("button", { name: "Pier layout" })).closest("li")!;
  expect(within(row).getByText("Canvas")).toBeTruthy();
});

test("an existing canvas shows its board, derived text and pinned cards read-only, and its comparison leaves out the canvas JSON", async () => {
  const json1 = JSON.stringify({ version: 1, elements: [{ id: "e1", kind: "sticky", text: "Order spare gauge" }] });
  const json2 = JSON.stringify({ version: 1, elements: [{ id: "e1", kind: "sticky", text: "Order two spare gauges" }, { id: "c1", kind: "card", object_id: "report", revision: 2 }] });
  objects.board = {
    id: "board",
    type: "note",
    revs: [
      rev(1, "Gauge board", { author: owner, body: "Order spare gauge", fields: { canvas: json1 }, created_at: t(31) }),
      rev(2, "Gauge board", {
        author: owner,
        body: "Order two spare gauges\nTide gauge review",
        fields: { canvas: json2 },
        created_at: t(32),
        references: [{ object_id: "report", type: "document", title: "Tide gauge review", cited_revision: 2, current_revision: 2, outdated: false, removed: false }],
      }),
    ],
  };
  const user = await signIn();
  const row = (await within(await screen.findByRole("region", { name: "Harbor survey" })).findByRole("button", { name: "Gauge board" })).closest("li")!;
  expect(within(row).getByText("Private canvas")).toBeTruthy();
  await user.click(within(row).getByRole("button", { name: "Gauge board" }));
  const detail = await screen.findByRole("region", { name: "Revision detail" });
  expect((await within(detail).findByRole("region", { name: "Canvas text" })).textContent).toBe("Order two spare gauges\nTide gauge review");
  const board = await within(detail).findByRole("group", { name: "Gauge board, 2 elements" });
  expect(board.textContent).toMatch(/Order two spare\s*gauges/); // wrapped into lines
  expect(board.textContent).toContain("Tide gauge review"); // the card's title, from its pinned reference
  expect(within(detail).getByRole("button", { name: "Zoom in" })).toBeTruthy();
  expect(within(detail).queryByRole("button", { name: "Add sticky note" })).toBeNull();
  expect(within(detail).getByRole("heading", { name: "References" })).toBeTruthy();
  expect(within(detail).getByRole("button", { name: "Edit canvas" })).toBeTruthy();
  expect(detail.textContent).not.toMatch(/"kind"|sticky|"elements"/);

  await openHistory(user);
  await user.click(within(detail).getByRole("button", { name: "r1 created" }));
  await within(detail).findByText("r1 of r2");
  expect(within(detail).queryByRole("button", { name: "Edit canvas" })).toBeNull(); // history is read-only
  await within(detail).findByRole("group", { name: "Gauge board, 1 element" });
  await user.click(await within(detailPane()).findByRole("button", { name: "Compare revisions" }));
  const compare = await screen.findByRole("region", { name: /Compare r1 with current r2/ });
  await within(compare).findByRole("figure", { name: "Current r2" });
  expect(within(compare).getAllByText("Canvas text").length).toBeGreaterThan(0);
  expect(compare.textContent).not.toMatch(/"kind"|sticky|"elements"|canvas\b(?! text)/);
});

function seedBoard() {
  const canvas = (elements: object[]) => ({ canvas: JSON.stringify({ version: 1, elements }) });
  const s1 = { id: "s1", kind: "sticky", x: 0, y: 0, width: 200, height: 160, text: "Drift 9 mm", color: "yellow" };
  objects.board = { id: "board", type: "document", revs: [rev(1, "Gauge board", { author: owner, body: "Drift 9 mm", fields: canvas([s1]), created_at: t(31) })] };
  return (n: number, text: string) => objects.board.revs.push(rev(n, "Gauge board", { body: text, fields: canvas([{ ...s1, text }]), created_at: t(31 + n) }));
}

test("a canvas edited by an agent refreshes a clean editor, and a dirty draft is kept and merged on request", async () => {
  const agentSaves = seedBoard();
  const user = await signIn();
  await liveReady();
  await user.click(await within(projectPane()).findByRole("button", { name: "Gauge board" }));
  await user.click(await screen.findByRole("button", { name: "Edit canvas" }));
  const editor = await screen.findByRole("region", { name: "Canvas editor" });
  const board = within(editor).getByRole("group", { name: "Gauge board, 1 element" });
  expect(board.textContent).toContain("Drift 9 mm");

  agentSaves(2, "Drift 12 mm");
  change({ kind: "objects", project_id: "p1", object_id: "board", revision: 2 });
  await within(editor).findByText("Updated to r2, saved by Client A.");
  expect(board.textContent).toContain("Drift 12 mm");

  await user.click(within(editor).getByRole("button", { name: "Add text" }));
  agentSaves(3, "Drift 15 mm");
  change({ kind: "objects", project_id: "p1", object_id: "board", revision: 3 });
  const alert = await within(editor).findByRole("alert");
  expect(alert.textContent).toContain("r3 was saved by Client A while you edited r2. Your draft is kept.");
  expect((within(editor).getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(within(alert).getByRole("button", { name: "Apply my changes to r3" }));
  await user.click(within(editor).getByRole("button", { name: "Undo" }));
  expect(board.textContent).toContain("Drift 15 mm");
  expect(board.textContent).not.toContain("Text");
  expect((within(editor).getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(within(editor).getByRole("button", { name: "Redo" }));
  expect(board.textContent).toContain("Drift 15 mm");
  expect(board.textContent).toContain("Text");
  await user.click(within(editor).getByRole("button", { name: "Save" }));
  await within(editor).findByText("Saved as r4.");
  const save = posts().at(-1)!;
  expect(save.body).toMatchObject({ expected_revision: 3, upsert: [{ kind: "text", text: "Text" }] });
  expect(save.body).not.toHaveProperty("delete");
});

test("a save that loses the race is a conflict, never an overwrite; an unsaved canvas draft is guarded on leaving", async () => {
  const agentSaves = seedBoard();
  const user = await signIn();
  await user.click(await within(await screen.findByRole("region", { name: "Harbor survey" })).findByRole("button", { name: "Gauge board" }));
  await user.click(await screen.findByRole("button", { name: "Edit canvas" }));
  const editor = await screen.findByRole("region", { name: "Canvas editor" });
  await user.click(within(editor).getByRole("button", { name: "Add shape" }));
  agentSaves(2, "Drift 12 mm"); // no live notice: the save finds out
  await user.click(within(editor).getByRole("button", { name: "Save" }));
  const alert = await within(editor).findByRole("alert");
  expect(alert.textContent).toContain("r2 was saved by Client A while you edited r1.");
  expect(objects.board.revs).toHaveLength(2);

  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  await user.click(within(screen.getByRole("region", { name: "Revision detail" })).getAllByRole("button")[0]); // Back
  expect(ask).toHaveBeenCalledOnce();
  expect(screen.getByRole("region", { name: "Canvas editor" })).toBe(editor);
  await user.click(within(alert).getByRole("button", { name: "Discard mine and load r2" }));
  expect(ask).toHaveBeenCalledTimes(2);
  expect(screen.getByRole("region", { name: "Canvas editor" })).toBe(editor); // refused: the draft stays
  ask.mockReturnValue(true);
  await user.click(within(alert).getByRole("button", { name: "Discard mine and load r2" }));
  await within(editor).findByText("Loaded r2.");
  expect(within(editor).getByRole("group", { name: "Gauge board, 1 element" }).textContent).toContain("Drift 12 mm");
  await user.click(within(editor).getByRole("button", { name: "Done" }));
  expect(await screen.findByRole("button", { name: "Edit canvas" })).toBeTruthy();
});

test("editing a note keeps its visibility fixed: no privacy choice, and the type is never sent", async () => {
  const user = await signIn();
  await openChange(user, /Budget worries/);
  await user.click(await screen.findByRole("button", { name: "Edit note" }));
  expect(screen.queryByRole("radio")).toBeNull();
  await user.type(screen.getByLabelText("Title"), "!");
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Budget worries!" });
  expect(posts()[0].body).not.toHaveProperty("type");
  expect(objects.private.type).toBe("note");
});

test("Memory explains each kind and previews the real agent context only on demand, with its budget and tokens", async () => {
  const user = await signIn();
  await goSection(user, "Memory");
  expect(screen.getByText(/What the project has established/)).toBeTruthy(); // each empty kind says what it is for
  await user.click(screen.getByText("Preview agent context"));
  expect(screen.getByText(/Private notes are never included/)).toBeTruthy();

  const form = screen.getByRole("form", { name: "Preview agent context" });
  const budget = within(form).getByLabelText("Token budget");
  await user.type(within(form).getByLabelText(/Task/), "gauge replacement");
  expect(contextCalls).toHaveLength(0); // typing sends nothing
  await user.clear(budget);
  await user.type(budget, "40000");
  await user.click(within(form).getByRole("button", { name: "Preview" }));
  expect(screen.getByText("Use a whole number from 1 to 32000.")).toBeTruthy();
  expect(contextCalls).toHaveLength(0);

  await user.clear(budget);
  await user.type(budget, "1500");
  await user.click(within(form).getByRole("button", { name: "Preview" }));
  const result = await screen.findByRole("region", { name: "Agent context" });
  expect(contextCalls).toEqual(["?max_tokens=1500&task=gauge+replacement"]);
  expect(within(result).getByRole("status").textContent).toBe("321 of 1,500 tokens, truncated, 1 left out, ranked locally");
  expect(within(result).getByText(/Next action: Request quote from Brightwater Marine/)).toBeTruthy();
  expect(within(result).getByText(/available to read on request: Left-out survey\./)).toBeTruthy();
  expect(result.textContent).not.toContain("Budget worries"); // private notes never reach agents

  // New context entries start from Memory.
  await user.click(screen.getByRole("button", { name: "New handoff" }));
  expect(screen.getByRole("form", { name: "New handoff" })).toBeTruthy();
  expect(screen.queryByRole("radio")).toBeNull();
});

test("with semantic search on, the context preview says the task goes to the provider", async () => {
  catalog = [gemini];
  sem = { state: "active", active: "gemini", epoch: 0, tested: {}, last: {} };
  const user = await signIn();
  await goSection(user, "Memory");
  expect(await screen.findByText(/Semantic search is on, so a task is also sent to gemini/)).toBeTruthy();
});

test("artifacts list real metadata, open a revision history with a bounded preview and no link, and follow live notices", async () => {
  const user = await signIn();
  await liveReady();
  await goSection(user, "Artifacts");
  expect(location.pathname).toBe("/p/harbor-survey/artifacts");
  const row = (await within(projectPane()).findByRole("button", { name: "gauge-chart.png" })).closest("li")!;
  expect(row.textContent).toContain("image/png");
  expect(row.textContent).toContain("3.3 MB");
  expect(row.textContent).not.toMatch(/\ba1\b|r2/);
  expect(screen.queryByRole("button", { name: "Refresh" })).toBeNull(); // live: no manual refresh

  await user.click(within(row).getByRole("button", { name: "gauge-chart.png" }));
  const detail = await screen.findByRole("region", { name: "Artifact detail" });
  expect(await within(detail).findByRole("heading", { level: 1, name: "gauge-chart.png" })).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/artifacts/artifact/a1");
  const revs = within(within(detail).getByRole("list", { name: "Revisions of this artifact" })).getAllByRole("listitem");
  expect(revs.map((r) => within(r).getByRole("button").textContent)).toEqual(["r2", "r1"]);
  expect(detail.textContent).toContain("cdcdcdcdcdcdcdcd…");
  const img = await within(detail).findByRole("img", { name: "Preview of gauge-chart.png, revision 2" });
  expect(img.getAttribute("src")).toBe("data:image/png;base64,iVBORw0KGgo=");
  expect(calls.filter((c) => c.path.includes("/content")).map((c) => c.query)).toEqual(["?revision=2"]);
  expect(calls.some((c) => c.path.endsWith("/grants"))).toBe(false); // links only on request

  artifacts.p1.push({ ...artifacts.p1[1], revision: 3, current_revision: 3, size: 10, created_at: t(40) });
  const n = calls.length;
  change({ kind: "artifacts", project_id: "p1", artifact_id: "a1", revision: 3 });
  await waitFor(() => expect(within(detail).getAllByRole("listitem")).toHaveLength(3));
  expect(calls.slice(n).map((c) => c.path)).toContain("/projects/p1/artifacts/a1/revisions");
  await user.click(within(detail).getByRole("button", { name: "Artifacts" }));
  await waitFor(() => expect(within(projectPane()).getByRole("button", { name: "gauge-chart.png" }).closest("li")!.textContent).toContain("10 B"));
});

test("deleting an artifact asks first and returns to a list without it", async () => {
  const user = await signIn();
  await goSection(user, "Artifacts");
  await user.click(await within(projectPane()).findByRole("button", { name: "gauge-chart.png" }));
  const detail = await screen.findByRole("region", { name: "Artifact detail" });
  await user.click(await within(detail).findByRole("button", { name: "Delete artifact…" }));
  const ask = within(detail).getByRole("alertdialog", { name: "Move gauge-chart.png to the trash?" });
  expect(ask.textContent).toContain("for 30 days");
  await user.click(within(ask).getByRole("button", { name: "Cancel" }));
  expect(calls.some((c) => c.method === "DELETE")).toBe(false);
  await user.click(within(detail).getByRole("button", { name: "Delete artifact…" }));
  await user.click(within(detail).getByRole("button", { name: "Move to trash" }));
  await screen.findByText("Moved gauge-chart.png to the trash.");
  expect(calls.filter((c) => c.method === "DELETE").map((c) => c.path)).toEqual(["/projects/p1/artifacts/a1"]);
  expect(location.pathname).toBe("/p/harbor-survey/artifacts");
  await waitFor(() => expect(within(projectPane()).queryByRole("button", { name: "gauge-chart.png" })).toBeNull());
});

test("activity loads older changes on demand and never shows a gap between its lists", async () => {
  historyPage = 2;
  const user = await signIn();
  await goSection(user, "Activity");
  const titles = () => within(projectPane()).getAllByRole("button").filter((b) => b.classList.contains("doc-title")).map((b) => b.textContent);
  const all = [
    "Replace gauge G-7 before March",
    "gauge-chart.png",
    "Tide gauge review",
    "Budget worries",
    "Decide G-7 replacement <img src=x onerror=alert(1)>",
    "gauge-chart.png",
    "Replace gauge G-7 before March",
    "Tide gauge review",
  ];
  // Two entries are loaded, and both changes of the file: the older one waits for the entries in between.
  await waitFor(() => expect(titles()).toEqual(all.slice(0, 3)));
  const older = () => screen.findByRole("button", { name: "Show older changes" });
  await user.click(await older());
  await waitFor(() => expect(titles()).toEqual(all.slice(0, 5)));

  // A new change arrives: the pages already shown stay, without repeats.
  objects.handoff.revs.push(rev(2, "Request a second quote", { created_at: t(40), fields: { next_action: "Wait" } }));
  change({ kind: "objects", project_id: "p1", object_id: "handoff", revision: 2 });
  await waitFor(() => expect(titles()[0]).toBe("Request a second quote"));
  expect(new Set(titles()).size).toBe(titles().length);

  while (screen.queryByRole("button", { name: "Show older changes" })) {
    const n = titles().length;
    await user.click(await older());
    await waitFor(() => expect(titles().length).toBeGreaterThan(n));
  }
  expect(titles()).toEqual(["Request a second quote", ...all]);
});

test("a handoff is marked as done and reopened, keeping its content, and leaves Continue on Home", async () => {
  const user = await signIn();
  await goSection(user, "Memory");
  await user.click(await screen.findByRole("button", { name: /Decide G-7 replacement/ }));
  await user.click(await screen.findByRole("button", { name: "Mark as done" }));
  expect(await screen.findByText(/Done\. Agents no longer get it as context\./)).toBeTruthy();
  const before = objects.handoff.revs[0];
  const post = calls.filter((c) => c.method === "POST").at(-1)!;
  expect(post.path).toBe("/projects/p1/objects/handoff/revisions");
  expect(post.body).toMatchObject({ expected_revision: 1, title: before.title, body: before.body, fields: { ...before.fields, status: "done" } });
  expect((post.body as { references: unknown[] }).references).toHaveLength(before.references.length);

  // Editing a finished handoff keeps it finished.
  await user.click(screen.getByRole("button", { name: "Edit handoff" }));
  await user.type(await screen.findByLabelText(/Next action/), " now");
  await user.click(screen.getByRole("button", { name: /^Save/ }));
  await waitFor(() => expect(objects.handoff.revs).toHaveLength(3));
  expect(objects.handoff.revs[2].fields.status).toBe("done");

  await user.click(await screen.findByRole("button", { name: "Reopen" }));
  expect(await screen.findByRole("button", { name: "Mark as done" })).toBeTruthy();
  expect(objects.handoff.revs[3].fields).toEqual({ ...before.fields, next_action: `${before.fields.next_action} now` });
});

test("Home continues with the open handoff, not a newer finished one, and Memory lists it first", async () => {
  byProject.p1.closed = { id: "closed", type: "handoff", revs: [rev(1, "Already finished", { created_at: t(45), fields: { next_action: "None", status: "done" } })] };
  history.replaceState(null, "", "/#/");
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Home" });
  const links = within(await within(home()).findByRole("region", { name: "Continue" })).getAllByRole("link");
  expect(links.map((a) => a.getAttribute("href"))).toEqual(["/p/harbor-survey/memory/handoff/r1"]);
  await user.click(links[0]);
  await backToList(user);
  const rows = within(await screen.findByRole("region", { name: "Handoffs" })).getAllByRole("listitem");
  expect(rows.map((r) => /Done/.test(r.textContent!))).toEqual([false, true]);
});

const addFinding = () => (byProject.p1.drift = { id: "drift", type: "finding", revs: [rev(1, "Gauge G-7 drifts", { created_at: t(3), body: "4 mm per month." })] });

test("an entry is marked as historical with its replacement, flagged in lists and marked as current again", async () => {
  addFinding();
  const user = await signIn();
  await goSection(user, "Memory");
  await user.click(await screen.findByRole("button", { name: /Gauge G-7 drifts/ }));
  const before = objects.drift.revs[0];

  const open = await screen.findByRole("button", { name: "Mark as historical" });
  await user.click(open);
  const picker = await screen.findByRole("group", { name: "Mark as historical" });
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("group", { name: "Mark as historical" })).toBeNull();
  expect(document.activeElement).toBe(open);
  await user.click(open);

  const group = await screen.findByRole("group", { name: "Mark as historical" });
  const select = await within(group).findByLabelText("Replaced by (optional)");
  expect(within(select).queryByRole("option", { name: /Gauge G-7 drifts|Budget worries/ })).toBeNull(); // itself and a note
  await user.selectOptions(select, "report");
  await user.click(within(group).getByRole("button", { name: "Mark as historical" }));
  expect(await screen.findByText("Agents no longer get it as context.", { exact: false })).toBeTruthy();
  expect(picker.isConnected).toBe(false);
  const post = calls.filter((c) => c.method === "POST").at(-1)!;
  expect(post.path).toBe("/projects/p1/objects/drift/revisions");
  expect(post.body).toMatchObject({ expected_revision: 1, title: before.title, body: before.body, fields: { status: "historical", replaced_by: "report" } });
  const flagged = () => within(screen.getByRole("region", { name: "Findings" })).queryByText("Historical");
  await backToList(user);
  await waitFor(() => expect(flagged()).toBeTruthy());

  await user.click(screen.getByRole("button", { name: /Gauge G-7 drifts/ }));
  const title = objects.report.revs.at(-1)!.title;
  await user.click(within((await screen.findByText("Replaced by")).closest("dl")!).getByRole("button", { name: title }));
  expect(await screen.findByRole("heading", { level: 1, name: title })).toBeTruthy();
  await user.click(within(screen.getByRole("region", { name: "Revision detail" })).getAllByRole("button")[0]); // back to the entry

  await user.click(await screen.findByRole("button", { name: "Mark as current" }));
  expect(await screen.findByRole("button", { name: "Mark as historical" })).toBeTruthy();
  expect(objects.drift.revs.at(-1)!.fields).toEqual({});
  expect(screen.queryByText("Replaced by")).toBeNull();
});

test("marking as historical without a replacement reports a failed save", async () => {
  addFinding();
  const user = await signIn();
  await goSection(user, "Memory");
  await user.click(await screen.findByRole("button", { name: /Gauge G-7 drifts/ }));
  await user.click(await screen.findByRole("button", { name: "Mark as historical" }));
  objects.drift.revs.push(rev(2, "Gauge G-7 drifts fast", { created_at: t(40) })); // meanwhile
  await user.click(within(await screen.findByRole("group", { name: "Mark as historical" })).getByRole("button", { name: "Mark as historical" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Not saved: conflict");
  expect(calls.filter((c) => c.method === "POST").at(-1)!.body).toMatchObject({ fields: { status: "historical" } });
  expect((calls.filter((c) => c.method === "POST").at(-1)!.body as { fields: object }).fields).not.toHaveProperty("replaced_by");
});

// The entries of the review list, opened.
async function outdated(user: User) {
  const summary = await screen.findByText("Outdated citations", { selector: "summary span" });
  await user.click(summary);
  await screen.findByRole("list", { name: "Outdated citations" });
  return { panel: summary.closest("details")!, rows: () => within(screen.getByRole("list", { name: "Outdated citations" })).getAllByRole("listitem") };
}
const report = (cited: number, section?: string) => ({ object_id: "report", type: "document", title: "Tide gauge review", ...(section && { section }), cited_revision: cited, current_revision: 2, outdated: cited < 2, removed: false });
const pier = { object_id: "pier", type: "finding", title: "Pier 4 pilings show scour", cited_revision: 1, current_revision: 1, outdated: false, removed: false, project_id: "p2", project: "Pier repairs", project_slug: "pier-repairs" };

test("outdated citations are listed, compared and pinned one reference at a time", async () => {
  delete (byProject.p1 as Partial<typeof byProject.p1>).handoff;
  byProject.p1.plan = { id: "plan", type: "decision", revs: [rev(1, "Plan the survey", { body: "Why. [[pier-repairs:Pier 4 pilings show scour]]", references: [report(1), report(1, "Findings"), pier], artifacts: resolveArtifacts("p1", [{ artifact_id: "a1", revision: 1 }]) })] };
  byProject.p2.pier.revs.push(rev(2, "Pier 4 scour is deeper"));
  const user = await signIn();
  const { panel, rows } = await outdated(user);
  expect(panel.querySelector("small")!.textContent).toBe("1 entry");
  await waitFor(() => expect(rows()).toHaveLength(3));
  expect(rows()[0].textContent).toContain("cites Tide gauge review r1, now r2");
  expect(rows()[2].textContent).toContain("in Pier repairs");

  await user.click(within(rows()[0]).getByRole("button", { name: "Compare" }));
  expect(await screen.findByRole("heading", { name: "Compare r1 with current r2" })).toBeTruthy();
  await user.click(within(rows()[0]).getByRole("button", { name: "Hide comparison" }));

  await user.click(within(rows()[0]).getByRole("button", { name: "Cite r2" }));
  await waitFor(() => expect(rows()).toHaveLength(2));
  const post = calls.filter((c) => c.method === "POST").at(-1)!;
  expect(post.path).toBe("/projects/p1/objects/plan/revisions");
  expect(post.body).toMatchObject({
    expected_revision: 1,
    title: "Plan the survey",
    body: "Why. [[pier-repairs:Pier 4 pilings show scour]]",
    references: [{ object_id: "report", revision: 2 }, { object_id: "report", revision: 1, section: "Findings" }, { object_id: "pier", revision: 1 }],
  });
  expect((post.body as { references: unknown[] }).references).toHaveLength(3);
  expect(post.body).toMatchObject({ artifacts: [{ artifact_id: "a1", revision: 1 }] });
  expect(screen.getByText("Plan the survey now cites r2 of Tide gauge review.")).toBeTruthy();
  await waitFor(() => expect(document.activeElement).toBe(within(rows()[0]).getByRole("button", { name: "Plan the survey" })));

  await user.click(within(rows()[0]).getByRole("button", { name: "Cite r2" }));
  await waitFor(() => expect(rows()).toHaveLength(1));
  await user.click(within(rows()[0]).getByRole("button", { name: "Cite r2" }));
  await waitFor(() => expect(screen.queryByText("Outdated citations")).toBeNull());
  expect(calls.filter((c) => c.method === "POST").at(-1)!.body).toMatchObject({ body: "Why. [[pier-repairs:Pier 4 scour is deeper]]" }); // the link follows the new title
  expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: project.name }));
});

test("a canvas citation is pinned in its cards, and a conflict shows on the row until retried", async () => {
  delete (byProject.p1 as Partial<typeof byProject.p1>).handoff;
  const card = (id: string, extra = {}) => ({ id, kind: "card", object_id: "report", revision: 1, ...extra });
  const elements = [card("a"), card("b", { section: "Findings" }), card("c")];
  byProject.p1.board = { id: "board", type: "document", revs: [rev(1, "Board", { fields: { canvas: JSON.stringify({ version: 1, elements }) }, references: [report(1), report(1, "Findings")] })] };
  const user = await signIn();
  const { rows } = await outdated(user);
  const held = deferred();
  gates["POST /projects/p1/objects/board/canvas"] = held.promise;
  await user.click(within(rows()[0]).getByRole("button", { name: "Cite r2" }));
  expect((within(rows()[0]).getByRole("button", { name: "Saving…" }) as HTMLButtonElement).disabled).toBe(true);
  byProject.p1.board.revs.push({ ...byProject.p1.board.revs[0], revision: 2, title: "Board two" }); // meanwhile
  held.resolve();
  expect((await within(rows()[0]).findByRole("alert")).textContent).toContain("Not saved, the entry changed meanwhile");
  await waitFor(() => expect(within(rows()[0]).getByRole("button", { name: "Board two" })).toBeTruthy());

  delete gates["POST /projects/p1/objects/board/canvas"];
  await user.click(within(rows()[0]).getByRole("button", { name: "Cite r2" }));
  await waitFor(() => expect(rows()).toHaveLength(1));
  const post = calls.filter((c) => c.method === "POST").at(-1)!;
  expect(post.body).toEqual({ expected_revision: 2, upsert: [card("a", { revision: 2 }), card("c", { revision: 2 })] });
});

test("a gone section cannot be pinned", async () => {
  objects.report.revs.push(rev(3, "Tide gauge review", { body: "## Results\n\nNew." }));
  const user = await signIn();
  const { rows } = await outdated(user);
  expect(rows()[0].textContent).toContain("The section “Findings” is gone from r3.");
  expect(within(rows()[0]).queryByRole("button", { name: /Cite r/ })).toBeNull();
  await user.click(within(rows()[0]).getByRole("button", { name: "Open entry" }));
  expect(await screen.findByRole("heading", { level: 1, name: /Decide G-7 replacement/ })).toBeTruthy();

});

test("nothing to review shows no list of outdated citations", async () => {
  objects.handoff.revs[0].fields.status = "done";
  await signIn();
  await screen.findByRole("button", { name: /Tide gauge review/ });
  await waitFor(() => expect(calls.filter((c) => c.path.endsWith("/citations/outdated"))).not.toHaveLength(0));
  expect(screen.queryByText("Outdated citations")).toBeNull();
});

test("a search that finds only some of the words says so", async () => {
  searchPartial = true;
  const user = await signIn();
  await searchFor(user, "budget");
  expect(await screen.findByText("Nothing has every word. These results have some of them.")).toBeTruthy();
});

test("activity merges entry and artifact changes newest first and filters them by author, section, operation and date", async () => {
  const user = await signIn();
  await goSection(user, "Activity");
  const titles = () => within(projectPane()).getAllByRole("button").filter((b) => b.classList.contains("doc-title")).map((b) => b.textContent);
  await waitFor(() => expect(titles()).toContain("gauge-chart.png"));
  expect(titles()).toEqual([
    "Replace gauge G-7 before March",
    "gauge-chart.png",
    "Tide gauge review",
    "Budget worries",
    "Decide G-7 replacement <img src=x onerror=alert(1)>",
    "gauge-chart.png",
    "Replace gauge G-7 before March",
    "Tide gauge review",
  ]);
  const sent = calls.length;
  await user.selectOptions(screen.getByRole("combobox", { name: "Section" }), "Artifacts");
  expect(titles()).toEqual(["gauge-chart.png", "gauge-chart.png"]);
  expect(screen.getByText("2 changes of 8")).toBeTruthy();
  await user.selectOptions(screen.getByRole("combobox", { name: "Section" }), "Memory");
  await user.selectOptions(screen.getByRole("combobox", { name: "Operation" }), "Deleted");
  expect(titles()).toEqual(["Replace gauge G-7 before March"]);
  await user.selectOptions(screen.getByRole("combobox", { name: "Operation" }), "Any change");
  await user.selectOptions(screen.getByRole("combobox", { name: "Author" }), "Owner");
  expect(titles()).toEqual(["Replace gauge G-7 before March"]);
  await user.click(screen.getByRole("button", { name: "Clear filters" }));
  await user.selectOptions(screen.getByRole("combobox", { name: "Date" }), "Last 24 hours");
  expect(screen.getByText("No changes match these filters.")).toBeTruthy(); // the seed is from December 2026
  expect(calls).toHaveLength(sent); // filtering never asks the server
  await user.click(screen.getByRole("button", { name: "Clear filters" }));

  await user.click(within(projectPane()).getAllByRole("button", { name: "gauge-chart.png" })[0]);
  expect(await screen.findByRole("region", { name: "Artifact detail" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Activity" }));
  await waitFor(() => expect(document.activeElement?.textContent).toBe("gauge-chart.png"));
});

test("activity reports a failed artifact history and recovers with Try again", async () => {
  let fail = true;
  vi.mocked(fetch).mockImplementation(async (input, init) => {
    if (fail && String(input).includes("/history/artifacts")) return json(500, { error: { code: "internal", message: "internal error" } });
    return fakeFetch(input, init);
  });
  const user = await signIn();
  await goSection(user, "Activity");
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("Could not load activity: internal error");
  fail = false;
  await user.click(within(alert).getByRole("button", { name: "Try again" }));
  expect(await within(projectPane()).findAllByRole("button", { name: "gauge-chart.png" })).toHaveLength(2);
});

test("lists offer Refresh only while the stream is down, the live state stays discreet in the header, and there is no footer", async () => {
  const user = await signIn();
  await screen.findAllByRole("button", { name: /Tide gauge review/ });
  await liveReady();
  await waitFor(() => expect(screen.queryByRole("button", { name: "Refresh" })).toBeNull());
  const banner = screen.getByRole("banner");
  expect(within(banner).getByText("Live").className).toBe("sr-only");
  expect(document.querySelector("footer")).toBeNull();
  socket().drop(1006);
  expect(within(banner).getByText(/Offline: reconnecting/).className).toBe("live-text");
  expect(await screen.findByRole("button", { name: "Refresh" })).toBeTruthy();
  void user;
});

test("settings keep the account, data, search and trash apart, each with its own address", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await user.click(screen.getByRole("button", { name: "Settings" }));
  expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Settings" }));
  expect(within(screen.getByRole("navigation", { name: "Settings sections" })).getAllByRole("button").map((b) => b.textContent)).toEqual(["Account", "Data", "Search", "Trash"]);
  expect(location.pathname).toBe("/settings/account");
  expect(await screen.findByRole("heading", { name: "Connections" })).toBeTruthy();
  expect(screen.getByText(/^Signed in as Owner$/)).toBeTruthy();
  expect(screen.getByText(/forgets the owner token in this tab/)).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Data" }));
  expect(location.pathname).toBe("/settings/data");
  expect(await screen.findByRole("list", { name: "Projects" })).toBeTruthy();
  // A token cannot travel in a link, so the page fetches the ZIP itself.
  const made = vi.fn(() => "blob:zip");
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: made, revokeObjectURL: () => {} }));
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  await user.click(screen.getByRole("button", { name: "Download ZIP" }));
  await waitFor(() => expect(made).toHaveBeenCalled());
  expect(calls.at(-1)).toMatchObject({ path: "/download", headers: { Authorization: "Bearer owner-token" } });
  history.back();
  await waitFor(() => expect(screen.getByRole("button", { name: "Account", current: "page" })).toBeTruthy());
  await toProject(user);
  expect(screen.getByRole("heading", { level: 1, name: "Harbor survey" })).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/documents");
});

const b64 = (text: string) => btoa(String.fromCharCode(...new TextEncoder().encode(text)));
const uploadInput = (scope: HTMLElement) => scope.querySelector<HTMLInputElement>('input[type="file"]')!;
async function openArtifactRow(user: User, name: string) {
  await goSection(user, "Artifacts");
  await user.click(await within(projectPane()).findByRole("button", { name }));
  return screen.findByRole("region", { name: "Artifact detail" });
}

test("uploads a picked file raw with its Content-Type, retries a lost answer under the same key without a duplicate, and opens it", async () => {
  const user = await signIn();
  await goSection(user, "Artifacts");
  await within(projectPane()).findByRole("button", { name: "gauge-chart.png" });
  const file = new File(["# Survey notes\n"], "survey notes.md", { type: "text/markdown" });
  dropNext = true;
  await user.upload(uploadInput(projectPane()), file);
  const alert = await within(projectPane()).findByRole("alert");
  expect(alert.textContent).toContain("Could not upload survey notes.md: Cellar is unreachable");
  expect(alert.textContent).toContain("a retry never stores the file twice");
  await user.click(within(alert).getByRole("button", { name: "Try again" }));
  expect(await within(projectPane()).findByText(/Uploaded survey notes.md as r1/)).toBeTruthy();

  const posts = calls.filter((c) => c.method === "POST" && c.path === "/projects/p1/artifacts");
  expect(posts).toHaveLength(2);
  expect(posts[0].query).toBe("?filename=survey%20notes.md");
  expect(posts[0].headers["Content-Type"]).toBe("text/markdown");
  expect(posts[0].headers.Authorization).toBe("Bearer owner-token");
  expect(posts[0].body).toBe(file); // the bytes as they are, never JSON
  expect(posts[1].headers["Idempotency-Key"]).toBe(posts[0].headers["Idempotency-Key"]);
  expect(artifacts.p1.filter((a) => a.filename === "survey notes.md")).toHaveLength(1);
  await waitFor(() => expect(within(projectPane()).getAllByRole("button", { name: "survey notes.md" })).toHaveLength(1));

  await user.click(within(projectPane()).getByRole("button", { name: "Open" }));
  const detail = await screen.findByRole("region", { name: "Artifact detail" });
  expect(await within(detail).findByRole("heading", { level: 1, name: "survey notes.md" })).toBeTruthy();
});

test("a file without a type goes as application/octet-stream, drops take one file, and oversize uploads explain themselves", async () => {
  const user = await signIn();
  await goSection(user, "Artifacts");
  await within(projectPane()).findByRole("button", { name: "gauge-chart.png" });
  const zone = projectPane().querySelector(".drop")!;
  const two = [new File(["a"], "a.bin"), new File(["b"], "b.bin")];
  fireEvent.drop(zone, { dataTransfer: { types: ["Files"], files: two } });
  expect((await within(projectPane()).findByRole("alert")).textContent).toContain("Upload one file at a time.");
  expect(calls.some((c) => c.method === "POST")).toBe(false);

  fireEvent.dragOver(zone, { dataTransfer: { types: ["Files"], files: [] } });
  expect(zone.className).toContain("over");
  fireEvent.drop(zone, { dataTransfer: { types: ["Files"], files: [new File(["xyz"], "raw.bin")] } });
  expect(await within(projectPane()).findByText(/Uploaded raw.bin as r1/)).toBeTruthy();
  expect(calls.at(-3)?.headers["Content-Type"] ?? calls.find((c) => c.method === "POST")!.headers["Content-Type"]).toBe("application/octet-stream");

  fireEvent.drop(zone, { dataTransfer: { types: ["Files"], files: [new File(["x".repeat(6000)], "big.bin")] } });
  const alert = await within(projectPane()).findByRole("alert");
  expect(alert.textContent).toContain("larger than this server accepts");
  expect(within(alert).queryByRole("button", { name: "Try again" })).toBeNull();
});

test("a new revision names the revision it replaces, and a conflict reloads before a fresh attempt", async () => {
  const user = await signIn();
  const detail = await openArtifactRow(user, "gauge-chart.png");
  await within(detail).findByText("Upload new revision");
  artifacts.p1.push({ ...artifacts.p1[1], revision: 3, current_revision: 3, size: 10, created_at: t(40) }); // published elsewhere, unseen
  const file = new File(["png"], "gauge-chart.png", { type: "image/png" });
  await user.upload(uploadInput(detail), file);
  const alert = await within(detail).findByRole("alert");
  expect(alert.textContent).toContain("Someone published r3 while you were uploading");
  expect(within(alert).queryByRole("button", { name: "Try again" })).toBeNull();
  await waitFor(() => expect(within(detail).getAllByRole("button", { name: /^Show r\d$/ })).toHaveLength(3));

  await user.upload(uploadInput(detail), file);
  expect(await within(detail).findByText(/Uploaded gauge-chart.png as r4/)).toBeTruthy();
  const posts = calls.filter((c) => c.method === "POST" && c.path === "/projects/p1/artifacts/a1/revisions");
  expect(posts.map((c) => c.query)).toEqual(["?filename=gauge-chart.png&expected_revision=2", "?filename=gauge-chart.png&expected_revision=3"]);
  expect(posts[1].headers["Idempotency-Key"]).not.toBe(posts[0].headers["Idempotency-Key"]);
  await waitFor(() => expect(within(detail).getByText("r4 of r4")).toBeTruthy());
});

test("an upload survives leaving the view, its late answer only refreshes lists, and closing the page meanwhile asks first", async () => {
  const user = await signIn();
  await goSection(user, "Artifacts");
  await within(projectPane()).findByRole("button", { name: "gauge-chart.png" });
  const gate = deferred();
  gates["POST /projects/p1/artifacts"] = gate.promise;
  await user.upload(uploadInput(projectPane()), new File(["x"], "late.txt", { type: "text/plain" }));
  await within(projectPane()).findByText(/Uploading late.txt/);
  const unload = new Event("beforeunload", { cancelable: true });
  dispatchEvent(unload);
  expect(unload.defaultPrevented).toBe(true);

  await switchProject(user, /Pier repairs/);
  await screen.findByRole("heading", { level: 1, name: "Pier repairs" });
  await act(async () => gate.resolve());
  await waitFor(() => expect(artifacts.p1.some((a) => a.filename === "late.txt")).toBe(true));
  expect(screen.getByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy(); // never navigated by the late answer
  const after = new Event("beforeunload", { cancelable: true });
  dispatchEvent(after);
  expect(after.defaultPrevented).toBe(false);
});

test("activity opens the exact artifact revision, which has its own address and preview", async () => {
  const user = await signIn();
  await goSection(user, "Activity");
  const rows = await within(projectPane()).findAllByRole("button", { name: "gauge-chart.png" });
  await user.click(rows[1]); // the older change: r1
  const detail = await screen.findByRole("region", { name: "Artifact detail" });
  expect(await within(detail).findByText("r1 of r2")).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/activity/artifact/a1/r1");
  await within(detail).findByRole("img", { name: /revision 1/ });
  expect(calls.filter((c) => c.path.endsWith("/content")).map((c) => c.query)).toEqual(["?revision=1"]);
  expect(within(detail).getByRole("button", { name: "Show r1" }).getAttribute("aria-current")).toBe("true");
  await user.click(within(detail).getByRole("button", { name: "Show r2" }));
  expect(await within(detail).findByText("r2 of r2")).toBeTruthy();
  expect(location.pathname).toBe("/p/harbor-survey/activity/artifact/a1");
  history.back();
  expect(await within(detail).findByText("r1 of r2")).toBeTruthy();
});

test("text previews show Markdown, HTML, SVG and code safely, and PDFs and unverified images stay out of the page", async () => {
  const add = (id: string, filename: string, type: string, c: (typeof contents)[string]) => {
    artifacts.p1.push({ id, revision: 1, current_revision: 1, filename, declared_media_type: type, digest: "12".repeat(32), size: 100, author: clientA, created_at: t(30) });
    contents[`${id}:1`] = c;
  };
  const text = (s: string) => ({ kind: "text", media_type: "text/plain; charset=utf-8", data: b64(s) });
  add("md", "readme.md", "text/markdown", text("# Tides <img src=x onerror=alert(1)>\n\n**Bold** [site](https://example.org)"));
  add("html", "page.html", "text/html", text('<h1 onclick="x()">Report</h1><script>alert(1)</script><img src="https://example.org/t.png"><a href="https://example.org">Café</a><style>body{background:url(https://example.org/x)}</style>'));
  add("svg", "logo.svg", "image/svg+xml", text('<svg onload="alert(1)"></svg>'));
  add("go", "main.go", "text/x-go", text("package main\n"));
  add("pdf", "report.pdf", "application/pdf", { kind: "pdf", media_type: "application/pdf", data: b64("%PDF-1.7") });
  add("fake", "fake.png", "image/png", { kind: "image", media_type: "image/png", data: b64("GIF89a not a png") });
  add("zip", "data.zip", "application/zip", 415);
  const user = await signIn();

  let detail = await openArtifactRow(user, "readme.md");
  const md = await within(detail).findByRole("heading", { level: 3 });
  expect(md.textContent).toBe("Tides <img src=x onerror=alert(1)>");
  expect(detail.querySelector(".art-preview img")).toBeNull();
  expect(within(detail).getByRole("link", { name: "site" }).getAttribute("rel")).toBe("noopener noreferrer");
  await user.click(within(detail).getByRole("button", { name: "Source" }));
  expect(within(detail).getByLabelText("Source").textContent).toContain("**Bold**");

  const open = async (name: string) => {
    await user.click(within(detail).getAllByRole("button")[0]); // Back
    return openArtifactRow(user, name);
  };
  detail = await open("page.html");
  expect((await within(detail).findByLabelText("Source")).textContent).toContain("<script>alert(1)</script>");
  expect(document.querySelector("script")).toBeNull();
  await user.click(within(detail).getByRole("button", { name: "Rendered (static)" }));
  const frame = within(detail).getByTitle("Rendered HTML (static)") as HTMLIFrameElement;
  expect(frame.getAttribute("sandbox")).toBe("");
  const doc = frame.getAttribute("srcdoc")!;
  expect(doc).toContain(`content="default-src 'none'; img-src data:; base-uri 'none'; form-action 'none'"`);
  expect(doc).toContain("<h1>Report</h1>");
  expect(doc).toContain("<a>Café</a>");
  expect(doc).not.toMatch(/script|onclick|example\.org|<style|<img/);

  detail = await open("logo.svg");
  expect((await within(detail).findByLabelText("Source")).textContent).toBe('<svg onload="alert(1)"></svg>');
  expect(within(detail).queryByRole("button", { name: /Rendered/ })).toBeNull();
  expect(detail.querySelector(".art-preview svg, .art-preview img")).toBeNull();

  detail = await open("main.go");
  expect((await within(detail).findByLabelText("Source")).textContent).toBe("package main\n");

  detail = await open("report.pdf");
  expect(await within(detail).findByText(/PDFs are not shown inside Cellar/)).toBeTruthy();
  expect(document.querySelector("iframe, object, embed")).toBeNull();

  detail = await open("fake.png");
  expect(await within(detail).findByText(/could not be verified/)).toBeTruthy();
  expect(detail.querySelector(".art-preview img")).toBeNull();

  detail = await open("data.zip");
  expect(await within(detail).findByText(/No preview for this kind of file/)).toBeTruthy();
});

test("a revision above the preview limit is never fetched, and a late preview answer for a left revision is dropped", async () => {
  artifacts.p1.push({ id: "huge", revision: 1, current_revision: 1, filename: "huge.csv", declared_media_type: "text/csv", digest: "12".repeat(32), size: 5 * 1024 * 1024, author: clientA, created_at: t(30) });
  const user = await signIn();
  let detail = await openArtifactRow(user, "huge.csv");
  expect(await within(detail).findByText(/too large to preview here/)).toBeTruthy();
  expect(calls.some((c) => c.path.includes("/huge/content"))).toBe(false);

  await user.click(within(detail).getAllByRole("button")[0]);
  const gate = deferred();
  gates["GET /projects/p1/artifacts/a1/content"] = gate.promise;
  detail = await openArtifactRow(user, "gauge-chart.png");
  await within(detail).findByText("Loading preview…");
  delete gates["GET /projects/p1/artifacts/a1/content"]; // only r2 waits on the gate
  await user.click(within(detail).getByRole("button", { name: "Show r1" }));
  await within(detail).findByRole("img", { name: /revision 1/ });
  await act(async () => gate.resolve());
  expect(within(detail).getAllByRole("img").map((i) => i.getAttribute("alt"))).toEqual(["Preview of gauge-chart.png, revision 1"]);
});

test("downloads and temporary links come from grants only on request, show their expiry, copy, expire and are never stored", async () => {
  const clicks: string[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
    clicks.push(this.href);
  });
  const user = await signIn();
  const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
  const detail = await openArtifactRow(user, "gauge-chart.png");
  await within(detail).findByRole("img");
  expect(calls.some((c) => c.path.endsWith("/grants"))).toBe(false);

  await user.click(within(detail).getByRole("button", { name: "Download" }));
  await waitFor(() => expect(clicks).toEqual([`http://artifacts.localhost:8081/g/${"Tk".repeat(21)}x`]));
  expect(calls.filter((c) => c.path.endsWith("/grants")).map((c) => c.body)).toEqual([{ mode: "download", revision: 2 }]);
  expect(within(detail).queryByLabelText("Download link")).toBeNull(); // a download shows no link

  grantTtl = 1500;
  await user.click(within(detail).getByRole("button", { name: "Preview link" }));
  const input = (await within(detail).findByLabelText("Preview link")) as HTMLInputElement;
  expect(input.value).toBe(`http://artifacts.localhost:8081/g/${"Tk".repeat(21)}x`);
  expect(within(detail).getByText(/Expires at/).textContent).toMatch(/0:0\d left/);
  await user.click(within(detail).getByRole("button", { name: "Copy" }));
  expect(writeText).toHaveBeenCalledWith(input.value);
  expect(await within(detail).findByText("Link copied.")).toBeTruthy();
  const stored = [location.href, JSON.stringify(history.state), ...Object.values(localStorage), ...Object.values(sessionStorage)].join(" ");
  expect(stored).not.toContain("TkTk");
  expect(await within(detail).findByText(/The link expired/, {}, { timeout: 3000 })).toBeTruthy();
  expect(within(detail).queryByLabelText("Preview link")).toBeNull();
});

test("an artifact's page is private until the owner changes it, and Open takes the session along while it is", async () => {
  const user = await signIn();
  const detail = await openArtifactRow(user, "gauge-chart.png");
  const open = async () => ((await within(detail).findByRole("link", { name: "Open" })) as HTMLAnchorElement).href;
  expect(await open()).toBe("http://artifacts.localhost:8081/sign-in?to=/d/Ab12Cd34Ef56");
  const save = within(detail).getByRole("button", { name: "Save" }) as HTMLButtonElement;
  expect(save.disabled).toBe(true);
  await user.selectOptions(within(detail).getByRole("combobox", { name: "Who can open it" }), "unlisted");
  await user.type(within(detail).getByRole("textbox", { name: "Title" }), " Gauges ");
  await user.click(save);
  await waitFor(async () => expect(await open()).toBe("http://artifacts.localhost:8081/d/Ab12Cd34Ef56"));
  expect(calls.filter((c) => c.method === "PUT").map((c) => c.body)).toEqual([{ visibility: "unlisted", title: "Gauges", description: "" }]);
});

test("links refuse an address on the app origin and explain when delivery is off", async () => {
  const user = await signIn();
  const detail = await openArtifactRow(user, "gauge-chart.png");
  grantOrigin = location.origin;
  await user.click(await within(detail).findByRole("button", { name: "Download link" }));
  expect((await within(detail).findByRole("alert")).textContent).toContain("does not point to the artifact origin");
  expect(within(detail).queryByLabelText("Download link")).toBeNull();
  grantOrigin = null;
  await user.click(within(detail).getByRole("button", { name: "Download link" }));
  await waitFor(() => expect(within(detail).getByRole("alert").textContent).toContain("Links are not enabled on this server"));
});

test("the library filters locally, switches to a gallery and loads thumbnails only for small raster images", async () => {
  artifacts.p1.push(
    { id: "small", revision: 1, current_revision: 1, filename: "pier.png", declared_media_type: "image/png", digest: "12".repeat(32), size: 2048, author: clientA, created_at: t(31) },
    { id: "notes", revision: 1, current_revision: 1, filename: "notes.txt", declared_media_type: "text/plain", digest: "34".repeat(32), size: 20, author: clientA, created_at: t(32) },
  );
  const user = await signIn();
  await goSection(user, "Artifacts");
  await within(projectPane()).findByRole("button", { name: "notes.txt" });
  const sent = calls.length;
  await user.selectOptions(screen.getByRole("combobox", { name: "Kind" }), "image");
  expect(screen.getByText("2 files of 3")).toBeTruthy();
  await user.type(screen.getByRole("searchbox", { name: "Filter by name or type" }), "pier");
  expect(within(projectPane()).getAllByRole("button").filter((b) => b.classList.contains("doc-title")).map((b) => b.textContent)).toEqual(["pier.png"]);
  expect(calls).toHaveLength(sent);
  await user.click(screen.getByRole("button", { name: "Clear filters" }));

  await user.click(screen.getByRole("button", { name: "Gallery" }));
  expect(screen.getByRole("button", { name: "Gallery" }).getAttribute("aria-pressed")).toBe("true");
  const card = within(projectPane()).getByRole("button", { name: "pier.png" }).closest("li")!;
  await waitFor(() => expect(card.querySelector("img")?.getAttribute("src")).toBe("data:image/png;base64,iVBORw0KGgo="));
  expect(calls.filter((c) => c.path.endsWith("/content")).map((c) => c.path)).toEqual(["/projects/p1/artifacts/small/content"]);
  const big = within(projectPane()).getByRole("button", { name: "gauge-chart.png" }).closest("li")!;
  expect(big.querySelector("img")).toBeNull();
  expect(big.textContent).toContain("PNG");
});

// ---------- Commands, favorites and folders, internal links ----------


test("Ctrl/Cmd+K finds titles locally, opens them, and Escape returns focus", async () => {
  // Chromium returns a Promise from scrollIntoView: closing the palette must not treat it as an effect cleanup.
  Element.prototype.scrollIntoView = () => Promise.resolve() as unknown as void;
  onTestFinished(() => void delete (Element.prototype as Partial<Element>).scrollIntoView);
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await within(projectPane()).findByRole("button", { name: "Tide gauge review" });
  const sectionTab = screen.getByRole("button", { name: "Memory" });
  sectionTab.focus();
  await user.keyboard("{Control>}k{/Control}");
  expect(document.activeElement).toBe(paletteField());
  // The titles load once from Cellar and are filtered here.
  await user.type(paletteField(), "b");
  await within(palette()).findByRole("option", { name: /Budget worries/ });
  const before = calls.length;
  await user.type(paletteField(), "udget");
  expect(calls.slice(before).filter((c) => !c.path.endsWith("/search"))).toEqual([]);
  expect(within(palette()).getAllByRole("option").map((o) => o.textContent)).toEqual(["Budget worriesPrivate note", "Search the text for “budget”"]);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(document.activeElement).toBe(sectionTab);

  // The header button opens the same commands; arrows and Enter open an artifact.
  await user.click(screen.getByRole("button", { name: "Search and commands" }));
  await user.type(paletteField(), "gauge");
  await within(palette()).findByRole("option", { name: /gauge-chart\.png/ });
  const options = within(palette()).getAllByRole("option");
  expect(options[0].getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{ArrowDown}");
  expect(paletteField().getAttribute("aria-activedescendant")).toBe(options[1].id);
  await user.keyboard("{Enter}");
  await waitFor(() => expect(location.pathname).toBe("/p/harbor-survey/documents/artifact/a1"));

  // Meta+K works too; the artifact is now recent, kept by ID only.
  await user.keyboard("{Meta>}k{/Meta}");
  expect(within(palette()).getAllByRole("option")[0].textContent).toMatch(/gauge-chart\.png/);
  expect(Object.values(localStorage).join(" ")).toContain("a:a1");
  onlyPrefs("gauge-chart");
  await user.keyboard("{Control>}k{/Control}"); // the shortcut closes it again
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("commands switch project, create, open Settings and copy an internal link without secrets", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await within(projectPane()).findByRole("button", { name: "Tide gauge review" });
  const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
  await user.keyboard("{Control>}k{/Control}");
  await user.type(paletteField(), "copy link");
  await user.keyboard("{Enter}");
  expect(await screen.findByText("Link to this page copied.")).toBeTruthy();
  expect(writeText).toHaveBeenCalledWith("http://localhost:3000/p/harbor-survey/documents".replace("http://localhost:3000", location.origin));
  expect(writeText.mock.calls[0][0]).not.toMatch(/token/);

  await user.keyboard("{Control>}k{/Control}");
  await user.type(paletteField(), "settings: search");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(location.pathname).toBe("/settings/search"));

  await user.keyboard("{Control>}k{/Control}");
  await user.type(paletteField(), "pier-rep"); // a project matches by slug too
  await user.keyboard("{Enter}");
  expect(await screen.findByRole("heading", { level: 1, name: "Pier repairs" })).toBeTruthy();

  await user.keyboard("{Control>}k{/Control}");
  await user.type(paletteField(), "new note");
  await user.keyboard("{Enter}");
  expect(await screen.findByRole("form", { name: "New note" })).toBeTruthy();
  await user.type(screen.getByLabelText("Title"), "Draft");
  // Leaving through a command passes the same draft guard as any navigation.
  const ask = vi.spyOn(window, "confirm").mockReturnValue(false);
  await user.keyboard("{Control>}k{/Control}");
  await user.type(paletteField(), "harbor");
  await user.keyboard("{Enter}");
  expect(ask).toHaveBeenCalled();
  expect((screen.getByLabelText("Title") as HTMLInputElement).value).toBe("Draft");
});

test("favorites and folders in Documents stay on this device, by ID, and survive storage being unavailable", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  const pane = projectPane();
  await within(pane).findByRole("button", { name: "Tide gauge review" });
  const titles = () => [...pane.querySelectorAll(".docs .doc-title")].map((b) => b.textContent);
  const first = titles();
  const star = within(pane).getAllByRole("button", { name: "Favorite" }).find((b) => b.getAttribute("aria-describedby") === "doc-private")!;
  await user.click(star);
  expect(star.getAttribute("aria-pressed")).toBe("true");
  expect(titles()[0]).toBe("Budget worries");
  expect(first).not.toEqual(titles());

  vi.spyOn(window, "prompt").mockReturnValue("Suppliers");
  const folder = within(pane).getAllByRole("combobox", { name: "Folder" }).find((s) => s.getAttribute("aria-describedby") === "doc-report")!;
  await user.selectOptions(folder, "New folder…");
  const show = within(pane).getByRole("combobox", { name: "Show" });
  await user.selectOptions(show, "Folder: Suppliers");
  expect(titles()).toEqual(["Tide gauge review"]);
  await user.selectOptions(show, "Favorites");
  expect(titles()).toEqual(["Budget worries"]);

  const stored = JSON.parse(localStorage.getItem("cellar-prefs:u-owner:p1")!);
  expect(stored).toMatchObject({ favorites: ["private"], folders: { report: "Suppliers" } });
  onlyPrefs("Budget worries", "Tide gauge");

  // Another project keeps its own preferences.
  await switchProject(user, /Pier repairs/);
  await within(projectPane()).findByRole("heading", { level: 1, name: "Pier repairs" });
  expect(screen.queryByRole("combobox", { name: "Show" })).toBeNull();
});

test("preferences work for the tab when storage is denied, and corrupt storage is ignored", async () => {
  localStorage.setItem("cellar-prefs:u-owner:p1", '{"favorites":[42,"<b>"],"folders":{"report":"\\u0000"},"recent":["x:1"]}');
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
    throw new Error("denied");
  });
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  const pane = projectPane();
  await within(pane).findByRole("button", { name: "Tide gauge review" });
  expect(screen.queryByRole("combobox", { name: "Show" })).toBeNull();
  await user.click(within(pane).getAllByRole("button", { name: "Favorite" })[0]);
  expect(within(pane).getAllByRole("button", { name: "Favorite" }).some((b) => b.getAttribute("aria-pressed") === "true")).toBe(true);
  expect(within(pane).getByRole("combobox", { name: "Show" })).toBeTruthy();
});

test("[[ suggests entries the draft may cite, writes the link, pins it, and the saved link opens the pinned revision", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Weekly");
  const body = screen.getByRole("textbox", { name: "Body" });
  await user.type(body, "See [[[[bud");
  // A shared note never offers a private one.
  expect(await screen.findByText(/No entry matches\. Private notes cannot be linked from here\./)).toBeTruthy();
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("listbox", { name: "Link to an entry" })).toBeNull();
  expect(screen.getByRole("form", { name: "New note" })).toBeTruthy(); // Escape closed only the suggestions

  await user.clear(body);
  await user.type(body, "See [[[[tide");
  const option = await screen.findByRole("option", { name: /Tide gauge review/ });
  expect(body.getAttribute("aria-activedescendant")).toBe(option.id);
  await user.keyboard("{Enter}");
  expect((body as HTMLTextAreaElement).value).toBe("See [[Tide gauge review]]");
  expect(screen.getByText("1 pinned")).toBeTruthy();
  // A label after | closes the suggestions and keeps the pinned reference: [[Title|label]] links the same entry.
  await user.type(body, "{Backspace}{Backspace}|the review]]");
  expect(screen.queryByRole("listbox", { name: "Link to an entry" })).toBeNull();
  expect((body as HTMLTextAreaElement).value).toBe("See [[Tide gauge review|the review]]");
  await user.click(screen.getByRole("button", { name: "Create note" }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Weekly" });
  expect(posts().at(-1)!.body).toMatchObject({ type: "document", body: "See [[Tide gauge review|the review]]", references: [{ object_id: "report", revision: 2 }] });

  // In the body the link is a way to the pinned revision, with the way back; an unpinned link stays text.
  await user.click(within(screen.getByRole("article", { name: "Body" })).getByRole("button", { name: "the review" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "Tide gauge review" })).toBeTruthy();
  await waitFor(() => expect(location.pathname).toBe("/p/harbor-survey/documents/report/r2"));
});

test("[[slug: cites an entry of another project; its link, its reference and Cited by lead there and back", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "document");
  await user.type(screen.getByLabelText("Title"), "Weekly");
  const body = screen.getByRole("textbox", { name: "Body" });
  await user.type(body, "See [[[[pier");
  await user.click(await screen.findByRole("option", { name: /pier-repairs:.*Entries of Pier repairs/ }));
  expect((body as HTMLTextAreaElement).value).toBe("See [[pier-repairs:");
  await user.type(body, "scour");
  await screen.findByRole("option", { name: /Pier 4 pilings show scour.*in Pier repairs/ });
  await user.keyboard("{Enter}");
  expect((body as HTMLTextAreaElement).value).toBe("See [[pier-repairs:Pier 4 pilings show scour]]");
  expect(within(screen.getByRole("region", { name: "Pinned references" })).getByText("in Pier repairs")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Create note" }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Weekly" });
  expect(posts().at(-1)!.body).toMatchObject({ references: [{ object_id: "pier", revision: 1 }] });

  await user.click(await within(await screen.findByRole("article", { name: "Body" })).findByRole("button", { name: /Pier 4 pilings/ }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Pier 4 pilings show scour" });
  await waitFor(() => expect(location.pathname).toBe("/p/pier-repairs/memory/pier/r1"));
  // Cited by names the project of the entry that cites it, and opens it there.
  await user.click(within(detailPane()).getByText("Cited by"));
  const list = await within(detailPane()).findByRole("list", { name: "Entries that cite this one" });
  expect(list.textContent).toContain("in Harbor survey");
  await user.click(within(list).getByRole("button", { name: "Weekly" }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Weekly" });
  await waitFor(() => expect(location.pathname).toMatch(/^\/p\/harbor-survey\/documents\/new\d+\/r1$/));
  await user.click(within(detailPane()).getAllByRole("button", { name: /Pier 4 pilings show scour/ })[0]); // Back
  await within(detailPane()).findByRole("heading", { level: 1, name: "Pier 4 pilings show scour" });
  await waitFor(() => expect(location.pathname).toBe("/p/pier-repairs/memory/pier/r1"));
});

test("the reference picker cites from another project, and a cited project in the trash is said so instead of opened", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "decision");
  await user.type(screen.getByLabelText("Title"), "Close the pier");
  await user.click(screen.getByText("References"));
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  await user.selectOptions(await screen.findByLabelText("Project"), "Pier repairs");
  await waitFor(() => expect(within(screen.getByLabelText("Source")).queryByRole("option", { name: /Pier 4/ })).toBeTruthy());
  expect(within(screen.getByLabelText("Source")).queryByRole("option", { name: /Tide gauge/ })).toBeNull();
  await user.selectOptions(screen.getByLabelText("Source"), "pier");
  await user.click(await screen.findByRole("button", { name: "Pin r1" }));
  await user.click(screen.getByRole("button", { name: "Create decision" }));
  await within(detailPane()).findByRole("heading", { level: 1, name: "Close the pier" });
  expect(within(detailPane()).getByText("in Pier repairs")).toBeTruthy();
  const ref = byProject.p1[Object.keys(byProject.p1).at(-1)!].revs[0].references[0] as { removed: boolean; project_id: string };
  expect(ref.project_id).toBe("p2");
  ref.project_id = "p9"; // as when that project was deleted meanwhile
  cleanup();
  history.replaceState(null, "", `/p/harbor-survey/memory/${Object.keys(byProject.p1).at(-1)}/r1`);
  await signIn();
  await user.click(await screen.findByRole("button", { name: "Open r1" }));
  expect(await screen.findByText("The project Pier repairs is in the trash.")).toBeTruthy();
  expect(within(detailPane()).getByRole("heading", { level: 1, name: "Close the pier" })).toBeTruthy();
  Object.assign(ref, { removed: true, purged: true, project_slug: "" }); // as after an import without that project
  cleanup();
  await signIn();
  expect(await screen.findByText("Not available")).toBeTruthy();
  expect(within(detailPane()).getByText("in Pier repairs")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Open r1" })).toBeNull();
});

test("a private note may link a private note and an unpinned [[link]] renders as text", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "private note");
  const body = screen.getByRole("textbox", { name: "Body" });
  await user.type(body, "[[[[bud");
  await user.click(await screen.findByRole("option", { name: /Budget worries/ }));
  expect((body as HTMLTextAreaElement).value).toBe("[[Budget worries]]");
  expect(screen.getByRole<HTMLInputElement>("radio", { name: /^Shared/ }).disabled).toBe(true);
  expect(screen.getByText(/Remove private references/)).toBeTruthy();
  await user.type(body, " and [[[[Nowhere]]");
  await user.click(screen.getByRole("button", { name: "Preview" }));
  const preview = screen.getByRole("region", { name: "Preview" });
  expect(preview.querySelector("a, button")).toBeNull();
  expect(preview.textContent).toBe("Budget worries and Nowhere");
});

test("an entry cites an artifact at a revision, keeps it through other changes and is listed by the artifact", async () => {
  const user = await signIn();
  await screen.findByRole("heading", { level: 1, name: "Harbor survey" });
  await newObject(user, "finding");
  await user.type(screen.getByLabelText("Title"), "The chart shows drift");
  await openRefs(user);
  await user.click(screen.getByRole("button", { name: "Add reference" }));
  const add = screen.getByRole("group", { name: "Add a reference" });
  await user.selectOptions(within(add).getByLabelText("Cite"), "artifact");
  await user.selectOptions(await within(add).findByLabelText("Artifact"), "a1");
  await user.selectOptions(await within(add).findByLabelText("Revision"), "1");
  await user.click(within(add).getByRole("button", { name: "Pin r1" }));
  expect(screen.getByRole("button", { name: "Remove artifact gauge-chart.png r1" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Create finding" }));
  expect(await within(detailPane()).findByRole("heading", { level: 1, name: "The chart shows drift" })).toBeTruthy();
  const cited = { artifacts: [{ artifact_id: "a1", revision: 1 }] };
  expect(posts()[0].body).toEqual({ type: "finding", title: "The chart shows drift", body: "", ...cited });
  const row = within(detailPane()).getByText("gauge-chart.png").closest("li")!;
  expect(row.textContent).toContain("Cited r1");
  expect(row.textContent).toContain("Current r2");
  expect(row.textContent).toContain("Newer revision exists");

  await user.click(within(detailPane()).getByRole("button", { name: "Mark as historical" }));
  await user.click(within(await screen.findByRole("group", { name: "Mark as historical" })).getByRole("button", { name: "Mark as historical" }));
  await within(detailPane()).findByText("r2 of r2");
  expect(posts()[1].body).toMatchObject({ fields: { status: "historical" }, ...cited });

  await user.click(within(detailPane()).getByRole("button", { name: "Edit finding" }));
  await user.click(screen.getByRole("button", { name: "Remove artifact gauge-chart.png r1" }));
  await user.click(screen.getByRole("button", { name: "Save revision" }));
  await within(detailPane()).findByText("r3 of r3");
  expect(posts()[2].body).not.toHaveProperty("artifacts");
  await user.click(within(detailPane()).getByText("Revision history"));
  await user.click(await within(detailPane()).findByRole("button", { name: /^r1 / }));
  await user.click(await within(detailPane()).findByRole("button", { name: "Compare revisions" }));
  const selected = await within(detailPane()).findByRole("figure", { name: "Selected r1" });
  expect(within(selected).getByText("Artifacts").nextElementSibling!.textContent).toContain("gauge-chart.png r1");

  // The artifact lists what cites it now.
  objects[Object.keys(objects).at(-1)!].revs.push(rev(4, "The chart shows drift", { artifacts: resolveArtifacts("p1", [{ artifact_id: "a1", revision: 1 }]) }));
  await user.click(within(detailPane()).getByRole("button", { name: "Open r1" }));
  await screen.findByRole("heading", { level: 1, name: "gauge-chart.png" });
  expect(location.pathname).toBe("/p/harbor-survey/memory/artifact/a1/r1");
  await user.click(screen.getByText("Cited by"));
  const list = await screen.findByRole("list", { name: "Entries that cite this one" });
  expect(list.textContent).toContain("Cites an older revision");
  await user.click(within(list).getByRole("button", { name: "The chart shows drift" }));
  expect(await within(detailPane()).findByText("r4 of r4")).toBeTruthy();
});
