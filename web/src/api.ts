import type { Preferences } from "./account";
import type { CanvasContent } from "./canvasModel";

// Types mirror internal/core JSON. See docs/api.md.
export type Author = { id: string; name: string; kind: string };
export type Principal = { id: string; kind: string; name: string };
export type Me = Principal & { preferences?: Preferences; version?: string }; // preferences: absent until the owner chooses something
export type Access = "full" | "projects" | "read";
export type Client = Principal & { access: Access; created_at: string; revoked_at?: string; last_used_at?: string };
export type Project = { id: string; slug: string; name: string };
export type TrashItem = { id: string; kind: "project" | "artifact" | "object" | "global"; type?: string; format?: Format; title: string; project_id: string; project: string; slug: string; deleted_at: string; deleted_by: Author; expires_at: string };
export type LogEntry = {
  id: number;
  action: "rename" | "page" | "delete" | "restore" | "purge";
  project_id: string;
  artifact_id?: string;
  title: string;
  before?: Record<string, string>;
  after?: Record<string, string>;
  author?: Author; // absent when the trash expired
  created_at: string;
  revertible: boolean;
};
export type Change = {
  object_id: string;
  type: string;
  revision: number;
  action: "create" | "update" | "undo" | "delete";
  undoes?: number;
  removed: boolean;
  title: string;
  author: Author;
  created_at: string;
  format?: Format; // absent from older servers: markdown
  closed?: boolean; // a handoff whose work is done
  historical?: boolean; // a superseded entry
  excerpt?: string; // a short plain-text line from the current body, when the list endpoint provides one
  cited_by?: number; // how many other entries cite it, in the same listing
};
export type Reference = {
  object_id: string;
  type: string;
  title: string;
  section?: string;
  cited_revision: number;
  current_revision: number;
  outdated: boolean;
  removed: boolean;
  purged?: boolean; // deleted for good: only the title is left
} & Foreign;
// An artifact of the same project that a revision cites. filename is that of the cited revision; a purged one, deleted
// for good or not imported, has nothing else left.
export type ArtifactReference = {
  artifact_id: string;
  filename: string;
  media_type: string;
  cited_revision: number;
  current_revision: number;
  outdated: boolean;
  removed: boolean;
  purged?: boolean;
};
// The project at the other end of a reference, absent when it is the same one. A project deleted for good has no slug.
export type Foreign = { project_id?: string; project?: string; project_slug?: string };
// GET /objects/{id}/citations: an entry whose current revision cites this one.
export type Citation = { object_id: string; type: string; format: Format; title: string; revision: number; cited_revision: number; outdated: boolean } & Foreign;
// GET /citations/outdated: one reference to a revision its target has left behind.
export type OutdatedCitation = {
  object_id: string;
  type: string;
  format: Format;
  title: string;
  revision: number;
  target: { object_id: string; type: string; title: string; section?: string; cited_revision: number; current_revision: number; section_missing?: boolean } & Foreign;
};
export type CellarObject = {
  id: string;
  type: string;
  revision: number;
  current_revision: number;
  removed: boolean;
  format?: Format;
  title: string;
  body: string; // for a canvas, plain text derived from its elements
  fields: Record<string, string> | null; // a canvas keeps its JSON in fields.canvas: never shown or edited here
  references: Reference[] | null;
  artifacts?: ArtifactReference[];
  cited_by?: number;
  author: Author;
  created_at: string;
};
// GET and POST /objects/{id}/canvas: the revision with its decoded content.
export type CanvasObject = CellarObject & { canvas: CanvasContent };
// GET /artifacts/{id}/content: kind and media_type come from the bytes, never from the declared type.
export type ArtifactPreview = { artifact: Artifact; kind: "text" | "image" | "audio" | "video" | "pdf"; media_type: string; data: string };
// POST /artifacts/{id}/grants: a bearer link on the separate artifact origin. Kept in memory only, never stored.
export type Grant = { url: string; mode: "download" | "preview"; revision: number; expires_at: string };
export type SearchHit = { object_id: string; type: string; title: string; revision: number; snippet: string; author: Author; created_at: string; historical?: boolean; project_id?: string; project?: string; project_slug?: string; global?: boolean }; // the last four: only from the search of everything
export type SearchMode = "fts5" | "semantic";
export type SemanticCategory = "rate_limited" | "transient" | "permanent" | "invalid_input" | "invalid_response" | "provider_failed" | "indexing_failed";
export type SemanticProfile = {
  name: string;
  provider: "gemini" | "openai-compatible";
  endpoint: string;
  model: string;
  dimensions: number;
  request_dimensions: boolean;
  preprocessing: string;
  has_key: boolean;
  tested: boolean;
  last_test?: "ok" | SemanticCategory;
};
// PUT /semantic/profiles/{name}. An empty key keeps the stored one; no response ever carries a key.
export type SemanticProfileInput = Pick<SemanticProfile, "provider" | "endpoint" | "model" | "dimensions" | "request_dimensions"> & { api_key: string };
export type SemanticStatus = {
  state: "disabled" | "active" | "unavailable";
  active?: string;
  generation?: number;
  indexer?: { passes: number; stored: number; skipped: number; failed: number; idle: boolean; last_error?: SemanticCategory };
  last_search?: SemanticCategory;
  profiles: SemanticProfile[];
};
export type Format = "markdown" | "canvas";
export type Artifact = {
  id: string;
  project_id: string;
  revision: number;
  current_revision: number;
  filename: string;
  declared_media_type: string;
  digest: string;
  size: number;
  author: Author;
  created_at: string;
};
// GET /artifacts: every project's, with who can open each one's page.
export type Visibility = "private" | "unlisted";
export type ListedArtifact = { artifact: Artifact; project: string; page: { visibility: Visibility; title: string; description: string } };
// GET /context, as the agent receives it. Private notes are never part of it.
export type ContextItem = { id: string; revision: number; title: string; section?: string; fields?: Record<string, string>; text?: string; text_truncated?: boolean; author: string; created_at: string };
export type AgentContext = {
  project: { id: string; slug: string; name: string };
  search_modes: SearchMode[];
  max_tokens: number;
  tokens: number;
  truncated: boolean;
  omitted: number;
  skills?: { name: string; description: string }[];
  handoffs: ContextItem[];
  decisions: ContextItem[];
  findings: ContextItem[];
  documents: ContextItem[];
  more?: { id: string; type: string; title: string }[];
};
export type Section = { title: string; section: string; revision: number; content: string };
// GET /overview: the owner's bounded workspace graph. Nodes never carry bodies; edges join returned nodes only.
export type OverviewNode = { kind: "object" | "artifact" | "global"; id: string; project_id?: string; type?: string; format?: Format; media_type?: string; title: string; closed?: boolean; historical?: boolean; revision: number; updated_at: string };
export type OverviewEdge = { from: string; to: string; kind: "reference" | "image"; revision: number; section?: string; outdated: boolean };
export type Overview = { project_id?: string; limit: number; truncated: boolean; edges_truncated: boolean; nodes: OverviewNode[] | null; edges: OverviewEdge[] | null };
export type GlobalKind = "context" | "decision" | "finding" | "skill";
export type GlobalSummary = { entry_id: string; kind: GlobalKind; revision: number; action: string; removed: boolean; title: string; author: Author; created_at: string; excerpt?: string };
export type GlobalEntry = { id: string; kind: GlobalKind; revision: number; current_revision: number; removed: boolean; title: string; description?: string; body: string; author: Author; created_at: string };

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly currentRevision?: number,
  ) {
    super(message);
  }
}

const UNEXPECTED = "Cellar sent an unexpected response. Check any proxy in front of it and try again.";

// A Blob body is sent as raw bytes (artifact uploads) with its own Content-Type; anything else as JSON.
export type Api = <T>(path: string, init?: { method?: string; body?: unknown; headers?: Record<string, string> }) => Promise<T>;

// Sends one request on this origin and returns its JSON body, or null for a 204. A redirect or a success without a
// JSON body came from something in front of Cellar (a proxy's sign-in or error page), never from Cellar itself.
async function send(url: string, init: RequestInit) {
  let res: Response;
  try {
    res = await fetch(url, { cache: "no-store", ...init });
  } catch {
    throw new ApiError(0, "network", "Cellar is unreachable. Check the connection and try again.");
  }
  if (res.redirected) throw new ApiError(res.status, "unexpected", UNEXPECTED);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => null);
  if (res.ok && (data === null || typeof data !== "object")) throw new ApiError(res.status, "unexpected", UNEXPECTED);
  if (!res.ok) {
    const e = data?.error ?? {};
    throw new ApiError(res.status, e.code ?? "error", e.message ?? `Request failed (${res.status})`, e.current_revision);
  }
  return data;
}

// A token sends it as a bearer and never sends cookies. null uses the owner's session cookie instead, with no
// Authorization header at all: the server never falls back to the cookie when one is present.
export function client(token: string | null): Api {
  return (path, init = {}) => {
    const headers: Record<string, string> = { ...(token === null ? {} : { Authorization: `Bearer ${token}` }), ...init.headers };
    const raw = init.body instanceof Blob;
    if (raw) headers["Content-Type"] ??= (init.body as Blob).type || "application/octet-stream";
    else if (init.body !== undefined) headers["Content-Type"] = "application/json";
    return send(`/api/v1${path}`, {
      method: init.method ?? "GET",
      headers,
      body: init.body === undefined ? undefined : raw ? (init.body as Blob) : JSON.stringify(init.body),
      credentials: token === null ? "same-origin" : "omit",
    });
  };
}

// Everything as a ZIP. The session cookie lets the browser download it by itself; a token has to fetch it.
export const DOWNLOAD = "/api/v1/download";
export async function downloadZip(token: string | null) {
  const res = await fetch(DOWNLOAD, { headers: token === null ? {} : { Authorization: `Bearer ${token}` }, credentials: token === null ? "same-origin" : "omit" });
  if (!res.ok) throw new ApiError(res.status, "error", `Request failed (${res.status})`);
  return res.blob();
}

export type AuthStatus = { password_enabled: boolean; oidc_enabled: boolean; mcp_oauth_enabled: boolean; session?: { expires_at: string } };
export const OIDC_LOGIN = "/auth/oidc/login"; // fixed and same-origin: the view never navigates to a URL from a response

// Only a well-formed status is trusted; anything else reads as unavailable, which still leaves the token form.
export const STATUS_TIMEOUT = 10_000; // without an answer the sign-in page offers the token
export async function authStatus(signal: AbortSignal): Promise<AuthStatus> {
  const s = await send("/api/v1/auth", { credentials: "same-origin", signal: AbortSignal.any([signal, AbortSignal.timeout(STATUS_TIMEOUT)]) });
  if (s === null) throw new ApiError(204, "unexpected", UNEXPECTED); // a 204 carries no status at all
  const session = s.session;
  const valid = (x: unknown) => typeof x === "object" && x !== null && typeof (x as { expires_at?: unknown }).expires_at === "string" && !Number.isNaN(Date.parse((x as { expires_at: string }).expires_at));
  if (typeof s.oidc_enabled !== "boolean" || (session !== undefined && !valid(session)))
    throw new ApiError(200, "unexpected", UNEXPECTED);
  return {
    password_enabled: s.password_enabled === true,
    oidc_enabled: s.oidc_enabled,
    mcp_oauth_enabled: s.mcp_oauth_enabled === true,
    session: session && { expires_at: session.expires_at },
  };
}

// Signs the owner in: the server answers with the HttpOnly session cookie and says when it ends.
export async function login(username: string, password: string): Promise<string> {
  const s = await send("/api/v1/auth/login", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ username, password }) });
  if (typeof s?.expires_at !== "string" || Number.isNaN(Date.parse(s.expires_at))) throw new ApiError(200, "unexpected", UNEXPECTED);
  return s.expires_at;
}

// Ends the session on the server. Only Cellar's 204 confirms it: any other answer, a 404 included (which a
// proxy can send as well as a Cellar without sessions), leaves the session possibly open. A request with no answer
// within LOGOUT_TIMEOUT is abandoned and reported as unconfirmed, so the workspace never stays inert indefinitely.
export const LOGOUT_TIMEOUT = 10_000;
export async function logout() {
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), LOGOUT_TIMEOUT);
  let res: unknown;
  try {
    res = await send("/api/v1/auth/logout", { method: "POST", credentials: "same-origin", signal: abort.signal });
  } catch (err) {
    if (abort.signal.aborted)
      throw new ApiError(0, "timeout", "Cellar did not confirm the sign-out in time, so the session may still be open. Try again.");
    throw err;
  } finally {
    clearTimeout(timer);
  }
  if (res !== null) throw new ApiError(200, "unexpected", UNEXPECTED);
}

export const p = (projectId: string, rest = "") => `/projects/${encodeURIComponent(projectId)}${rest}`;
export const o = (projectId: string, objectId: string, rest = "") =>
  p(projectId, `/objects/${encodeURIComponent(objectId)}${rest}`);

// A committed change elsewhere, by identifiers only. The view reloads what it shows through the API.
export type LiveEvent = { kind: "projects" | "clients" | "objects" | "artifacts" | "global"; project_id?: string; object_id?: string; artifact_id?: string; revision?: number };
export type LiveStatus = "connecting" | "live" | "offline";
export type LiveHandlers = {
  status: (s: LiveStatus) => void;
  ready: () => void; // after every successful subscription: anything may have changed since the view last loaded
  change: (e: LiveEvent) => void;
  rejected: () => void; // the token no longer authenticates the owner; no reconnect follows
};

const MAX_BACKOFF = 30_000;

// Opens the owner's change stream on this origin and reconnects with jittered backoff until the returned stop runs.
// The token goes in the first message, never in the URL; without one the server uses the session cookie of the upgrade. A stopped or replaced socket is inert: it sends nothing and
// reports nothing.
export function live(token: string | null, on: LiveHandlers): () => void {
  let ws: WebSocket | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let delay = 1000;
  let stopped = false;
  const retry = () => {
    on.status("offline");
    timer = setTimeout(open, delay * (0.5 + Math.random()));
    delay = Math.min(delay * 2, MAX_BACKOFF);
  };
  const open = () => {
    timer = undefined;
    if (stopped) return;
    let socket: WebSocket;
    try {
      socket = new WebSocket(`${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/api/v1/live`);
    } catch {
      ws = null;
      return retry();
    }
    ws = socket;
    const current = () => !stopped && ws === socket;
    socket.onopen = () => current() && socket.send(JSON.stringify(token === null ? { type: "auth" } : { type: "auth", token }));
    socket.onmessage = (m) => {
      if (!current()) return;
      let msg: { type?: string } & LiveEvent;
      try {
        msg = JSON.parse(String(m.data));
      } catch {
        return;
      }
      if (msg.type === "ready") {
        delay = 1000;
        on.status("live");
        on.ready();
      } else if (msg.type === "change") {
        on.change({ kind: msg.kind, project_id: msg.project_id, object_id: msg.object_id, artifact_id: msg.artifact_id, revision: msg.revision });
      }
    };
    socket.onclose = (e) => {
      if (!current()) return;
      ws = null;
      if (e.code !== 4401 && e.code !== 4403) return retry();
      on.status("offline");
      on.rejected();
    };
  };
  on.status("connecting"); // only once: during retries the view stays offline until ready
  open();
  return () => {
    stopped = true;
    clearTimeout(timer);
    const s = ws;
    ws = null;
    s?.close(1000);
  };
}
