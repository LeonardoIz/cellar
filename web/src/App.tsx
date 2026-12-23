import { useCallback, useEffect, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { downloadZip, ApiError, authStatus, client, live, login, logout, o, OIDC_LOGIN, type Api, type Artifact, type AuthStatus, type CellarObject, type LiveEvent, type LiveHandlers, type LiveStatus, type OverviewNode, type Me, type Project, type SearchHit } from "./api";
import { Editor, type EditTarget } from "./Editor";
import { CanvasEditor, NewCanvas } from "./Canvas";
import { ArtifactDetail } from "./ArtifactDetail";
import { Detail, type Follow, type Selection } from "./Detail";
import { Download, Projects } from "./Projects";
import { Trash } from "./Trash";
import { DOCS, ProjectPane, SECTIONS, type SectionName } from "./ProjectPane";
import { Go } from "./Row";
import { fromFragment, parsePath, START, TABS, toPath, type Page, type Route, type View } from "./routes";
import { Clients, type Issued } from "./Clients";
import { artifactSignIn, browser, Connect, connectRequest } from "./Connect";
import { SemanticPanel, useSemantic } from "./Semantic";
import { animate, Back, dateTimeFormat, Icon, Loaded, Logo, message, textProblem, useLoad } from "./ui";
import { Home, type HomeLinks } from "./Home";
import { ArtifactsPage } from "./ArtifactsPage";
import { GlobalMemory } from "./Global";
import { Palette, type Command } from "./Palette";
import { keepPreferences, preferencesChanged } from "./account";
import { movedText, type Deletable } from "./Delete";
import { addRecent, readMapShown, setMapShown, updatePrefs, useMapShown } from "./prefs";
import { currentTheme, setTheme, ThemeButton, ThemeChoice } from "./theme";

export type Session = { api: Api; zip: () => Promise<Blob>; me: Me; cookie: boolean; expiresAt?: string; subscribe: (on: LiveHandlers) => () => void };

const LOST_TOKEN = "The token was rejected, perhaps after rotation. Sign in again.";
const LOST_COOKIE = "Your session ended or expired. Sign in again.";

// token null: the session cookie of a password or SSO sign-in. A 401 ends this session only, never a later one.
function makeSession(token: string | null, me: Me, expiresAt: string | undefined, lost: (s: Session, reason: string) => void): Session {
  const raw = client(token);
  const s: Session = {
    me,
    cookie: token === null,
    expiresAt,
    zip: () => downloadZip(token),
    api: <T,>(path: string, init?: Parameters<Api>[1]) =>
      raw<T>(path, init).catch((err: unknown) => {
        if (err instanceof ApiError && err.status === 401) lost(s, token === null ? LOST_COOKIE : LOST_TOKEN);
        throw err;
      }),
    subscribe: (on) => live(token, on),
  };
  return s;
}

// Fixed text for each failure the callback reports; the raw value is never shown.
const OIDC_ERRORS: Record<string, string> = {
  provider_unavailable: "The SSO provider could not be reached. Try again later, or sign in another way.",
  invalid_request: "The SSO sign-in expired or was started in another browser or tab. Start it again.",
  access_denied: "The SSO provider did not complete the sign-in, perhaps because it was cancelled.",
  failed: "The SSO provider's answer could not be verified. Start the sign-in again.",
  not_owner: "That SSO account is not this Cellar's owner.",
  no_owner: "This Cellar has no owner yet. Run cellar bootstrap first.",
};

function oidcErrorFromUrl() {
  const code = new URLSearchParams(location.search).get("oidc_error");
  return code === null ? "" : Object.hasOwn(OIDC_ERRORS, code) ? OIDC_ERRORS[code] : "SSO sign-in failed. Start it again.";
}

// Rewrites an address of before 0.1, a fragment, as today's path.
function upgradeAddress() {
  const path = fromFragment(location.hash);
  if (path) history.replaceState(history.state, "", path);
}

export function App() {
  useState(upgradeAddress); // before anything below reads the address
  const [session, setSession] = useState<Session | null>(null);
  const [notice, setNotice] = useState("");
  const [oidcError, setOidcError] = useState(oidcErrorFromUrl);
  const [resume, setResume] = useState(true); // only the first load enters an existing session by itself
  const [connect, setConnect] = useState(connectRequest); // an MCP client waiting for the owner, over everything else
  const [artifacts, setArtifacts] = useState(artifactSignIn);
  const current = useRef<Session | null>(null);

  // The artifact site takes over a session, never the owner token: with that one, stay here.
  const handOver = !!artifacts && !!session?.cookie;
  useEffect(() => {
    if (handOver) browser.go(`/auth/artifacts?state=${encodeURIComponent(artifacts)}`);
    else if (session && artifacts) setArtifacts("");
  }, [handOver, session, artifacts]);

  // Drops only oidc_error from the address, keeping the path, other parameters, the hash and history state.
  useEffect(() => {
    const url = new URL(location.href);
    if (!url.searchParams.has("oidc_error")) return;
    url.searchParams.delete("oidc_error");
    history.replaceState(history.state, "", url.pathname + url.search + url.hash);
  }, []);

  const end = useCallback((s: Session, reason: string) => {
    if (current.current !== s) return; // a late response from an earlier session
    current.current = null;
    setResume(false);
    setSession(null);
    setNotice(reason);
  }, []);

  const start = useCallback((s: Session) => {
    if (current.current) return; // whichever sign-in finished first stays
    current.current = s;
    setNotice("");
    setOidcError("");
    setSession(s);
  }, []);

  if (!session) return <SignIn connecting={!!connect} notice={notice || (artifacts && "Sign in to see all your artifacts.")} oidcError={oidcError} resume={resume} onSignedIn={start} onAuthLost={end} />;
  if (handOver) return <main className="wrap"><p className="muted" role="status">Returning to your artifacts…</p></main>;
  if (connect)
    return (
      <Connect
        api={session.api}
        request={connect}
        onLeave={() => {
          history.replaceState(null, "", "/");
          setConnect("");
        }}
      />
    );
  return (
    <Workspace
      session={session}
      onSignOut={() => {
        // A deliberate sign-out forgets the place too; a lost session keeps it, so signing in again returns there.
        history.replaceState(null, "", "/");
        end(session, session.cookie ? "Signed out of Cellar. If you used SSO, you are still signed in at your provider." : "Signed out. The token was cleared from this tab.");
      }}
    />
  );
}

type SignInProps = { connecting: boolean; notice: string; oidcError: string; resume: boolean; onSignedIn: (s: Session) => void; onAuthLost: (s: Session, reason: string) => void };

// The token lives only in a session closure: never in storage, cookies or the URL. The session cookie is HttpOnly and
// never touched by script. One way in is offered: SSO, else the password, else the token, which also stands in while the
// server's methods cannot be read.
function SignIn({ connecting, notice, oidcError, resume, onSignedIn, onAuthLost }: SignInProps) {
  const [error, setError] = useState("");
  const [passwordError, setPasswordError] = useState("");
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState<AuthStatus | "loading" | "unavailable">("loading");
  const [check, setCheck] = useState(0);
  const [resuming, setResuming] = useState(false);
  const [resumeError, setResumeError] = useState("");
  const autoResume = useRef(resume);
  const attempt = useRef(0); // bumped by every session check and submission: older results are ignored
  const mounted = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => void (mounted.current = false);
  }, []);

  async function continueSession(expiresAt: string) {
    const n = ++attempt.current;
    setResuming(true);
    setResumeError("");
    try {
      const me = await client(null)<Me>("/me");
      if (n !== attempt.current || !mounted.current) return;
      if (me.kind !== "owner") throw new Error("The session does not belong to the owner.");
      onSignedIn(makeSession(null, me, expiresAt, onAuthLost));
    } catch (err) {
      if (n !== attempt.current || !mounted.current) return;
      if (err instanceof ApiError && err.status === 401) {
        setStatus((s) => (typeof s === "object" ? { ...s, session: undefined } : s));
        setResumeError("The session has ended. Sign in again.");
      } else setResumeError(`Could not open the session: ${message(err)}`);
    } finally {
      if (n === attempt.current && mounted.current) setResuming(false);
    }
  }

  useEffect(() => {
    const abort = new AbortController();
    setStatus("loading");
    authStatus(abort.signal).then(
      (s) => {
        if (abort.signal.aborted) return;
        setStatus(s);
        if (s.session && autoResume.current && attempt.current === 0) continueSession(s.session.expires_at);
        autoResume.current = false;
      },
      () => !abort.signal.aborted && setStatus("unavailable"),
    );
    return () => abort.abort();
  }, [check]);

  // A session check still running can no longer take over from a submission.
  function begin() {
    autoResume.current = false;
    setResuming(false);
    setBusy(true);
    setError("");
    setPasswordError("");
    return ++attempt.current;
  }

  async function submitPassword(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = e.currentTarget;
    const data = new FormData(form);
    const n = begin();
    try {
      const expiresAt = await login(data.get("username") as string, data.get("password") as string);
      if (n !== attempt.current || !mounted.current) return;
      form.reset();
      await continueSession(expiresAt);
    } catch (err) {
      if (n !== attempt.current || !mounted.current) return;
      setPasswordError(err instanceof ApiError && err.status === 401 ? "Wrong username or password." : message(err));
      form.querySelector<HTMLInputElement>("[name=password]")?.select();
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  async function submitToken(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = e.currentTarget;
    const token = (new FormData(form).get("token") as string).trim();
    if (!token) return setError("Enter the owner token.");
    const n = begin();
    try {
      const me = await client(token)<Me>("/me");
      if (n !== attempt.current || !mounted.current) return;
      form.reset();
      if (me.kind !== "owner") {
        setError(`This token belongs to the client “${me.name}”. The activity view needs the owner token.`);
        return;
      }
      onSignedIn(makeSession(token, me, undefined, onAuthLost));
    } catch (err) {
      if (n !== attempt.current || !mounted.current) return;
      setError(err instanceof ApiError && err.status === 401 ? "Token not recognised or revoked." : message(err));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  const known = typeof status === "object" ? status : null;
  const oidc = !!known?.oidc_enabled;
  const password = !oidc && !!known?.password_enabled;
  const token = status === "unavailable" || (!!known && !oidc && !password);
  // The provider sends the browser back to the place it left, which may be a waiting MCP client.
  const here = location.pathname + location.hash;
  const back = here === "/" ? "" : `?back=${encodeURIComponent(here)}`;
  return (
    <>
      <header className="bar">
        <div className="wrap bar-inner">
          <span className="brand"><Logo />Cellar</span>
          <nav aria-label="Main">
            <ThemeButton />
          </nav>
        </div>
      </header>
      <main className="wrap signin">
        <div className="narrow">
          <h1 id="signin-title">Sign in</h1>
          {connecting && <p className="muted">An MCP client is asking to connect. Sign in to review it.</p>}
          {notice && <p role="status" className="note">{notice}</p>}
          {oidcError && <p role="alert" className="error">{oidcError}</p>}
          <div aria-live="polite">
            {resuming ? <p className="muted small">Opening your session…</p> : status === "loading" && <p className="muted small loading">Checking how you can sign in…</p>}
            {resumeError && <p className="error small">{resumeError}</p>}
          </div>
          {known?.session && !resuming && (
            <button type="button" className="wide" disabled={busy} onClick={() => continueSession(known.session!.expires_at)}>
              Continue your session
            </button>
          )}
          {password && (
            <form onSubmit={submitPassword} aria-labelledby="signin-title">
              <label htmlFor="username">Username</label>
              <input id="username" name="username" autoComplete="username" autoCapitalize="none" spellCheck={false} required autoFocus />
              <label htmlFor="password">Password</label>
              <input id="password" name="password" type="password" autoComplete="current-password" required aria-invalid={!!passwordError} />
              {passwordError && <p role="alert" className="error">{passwordError}</p>}
              <button className="wide" disabled={busy}>{busy ? "Checking…" : "Sign in"}</button>
            </form>
          )}
          {oidc && <a className="button wide" href={OIDC_LOGIN + back}>Sign in with SSO</a>}
          {token && (
            <form onSubmit={submitToken} aria-describedby="signin-help">
              <p id="signin-help" className="muted">
                Paste the owner token printed by <code>cellar bootstrap</code>. It stays in this tab’s memory and is forgotten on reload or sign out.
              </p>
              <label htmlFor="token">Owner token</label>
              <input id="token" name="token" type="password" autoComplete="off" spellCheck={false} required aria-invalid={!!error} />
              {error && <p role="alert" className="error">{error}</p>}
              <button className="wide" disabled={busy}>{busy ? "Checking…" : "Sign in"}</button>
            </form>
          )}
          {status === "unavailable" && (
            <p className="muted small" role="status">
              The ways to sign in could not be read. The owner token still works.{" "}
              <button type="button" className="link strong" onClick={() => setCheck((c) => c + 1)}>Check again</button>
            </p>
          )}
        </div>
      </main>
    </>
  );
}

// The pages of the whole workspace, in the header.
const PLACES = [["home", "Home"], ["global", "Global"], ["artifacts", "Artifacts"]] as const;
const TAB_ICON = { account: "user", data: "folder", search: "search", trash: "trash" } as const;
const sectionOf = (type: string): SectionName => (DOCS.includes(type) ? "documents" : "memory");
const sameSelection = (a: Selection | null | undefined, b: Selection | null | undefined) => a?.objectId === b?.objectId && a?.revision === b?.revision;

function resolve(r: Route | null, cur: View, list: Project[] | null): View | null {
  if (!r) return null;
  if (r.page === "global") return { ...cur, page: "global", entry: r.entry, entryRev: r.entryRev };
  if (r.page === "settings") return { ...cur, page: "settings", tab: r.tab };
  if (r.page !== "project") return { ...cur, page: r.page };
  const pr = list?.find((x) => x.slug === r.slug);
  if (!pr) return null;
  // The same entry keeps its way back to the entry that cited it.
  const selection = r.selection ? (sameSelection(r.selection, cur.selection) ? cur.selection : r.selection) : null;
  return { ...cur, page: "project", projectId: pr.id, section: r.section, selection, artifact: r.artifact ?? "", artifactRev: r.artifactRev ?? 0 };
}

// A project address waits for the project list; anything else applies at once. No address, or a bad one, is Home.
function initialView(): View {
  const r = parsePath(location.pathname);
  return r?.page === "project" ? { ...START, page: "project" } : (resolve(r, START, null) ?? START);
}

const LIVE_TEXT: Record<LiveStatus, string> = { connecting: "Connecting…", live: "Live", offline: "Offline: reconnecting. Refresh lists by hand meanwhile." };

function Workspace({ session, onSignOut }: { session: Session; onSignOut: () => void }) {
  const { api, me, subscribe } = session;
  const [signingOut, setSigningOut] = useState(false);
  const [signOutError, setSignOutError] = useState("");
  const signOutButton = useRef<HTMLButtonElement>(null);
  const projects = useLoad(() => api<{ projects: Project[] }>("/projects").then((r) => r.projects), [api]);
  const [view, setView] = useState<View>(initialView);
  const { page, projectId, section, selection, artifact, tab } = view;
  const viewRef = useRef(view);
  viewRef.current = view;
  const [recent, setRecent] = useState(""); // the entry last opened, marked and focused on the way back to the list
  const [refresh, setRefresh] = useState(0);
  const [artifactsRefresh, setArtifactsRefresh] = useState(0);
  const [homeRefresh, setHomeRefresh] = useState({ overview: 0, global: 0 });
  const [newForm, setNewForm] = useState(0); // remounts the new project form after a creation
  const [pending, setPending] = useState(false);
  const [created, setCreated] = useState<{ project: Project; opened: boolean } | null>(null);
  const [editing, setEditing] = useState<{ target: EditTarget; n: number } | null>(null);
  // Read while a Markdown entry is being edited: its saved revision shows and the editor waits, hidden, with the draft.
  const [reading, setReading] = useState(false);
  const resuming = useRef(false); // back from Read: the text takes focus once the editor shows, whenever its transition applies
  useEffect(() => {
    if (reading || !resuming.current) return;
    resuming.current = false;
    document.getElementById("editor-body")?.focus();
  }, [reading]);
  const [saved, setSaved] = useState("");
  const [clientsOpened, setClientsOpened] = useState(view.page === "settings" && view.tab === "account"); // mounted on first visit, then kept while hidden
  const [issued, setIssued] = useState<Issued | null>(null); // never kept in the hidden DOM: forgotten on leaving Account
  const [creatingClient, setCreatingClient] = useState(false);
  const [searchEpoch, setSearchEpoch] = useState(0);
  const semantic = useSemantic(api, () => setSearchEpoch((n) => n + 1));
  const dirty = useRef(false);
  const navigations = useRef(0);
  const navAtSubmit = useRef(0);
  const toList = useRef(false);
  const markDirty = useCallback((d: boolean) => void (dirty.current = d), []);
  const globalDirty = useRef(false); // a global memory draft, kept apart from the project editor's
  const markGlobalDirty = useCallback((d: boolean) => void (globalDirty.current = d), []);
  const [globalOpened, setGlobalOpened] = useState(view.page === "global"); // mounted on first visit, then kept while hidden
  const [liveStatus, setLiveStatus] = useState<LiveStatus>("connecting");
  const [clientsRefresh, setClientsRefresh] = useState(0);
  const [latest, setLatest] = useState<Record<string, number>>({}); // object ID → newest revision announced
  const projectRef = useRef(projectId);
  projectRef.current = projectId;
  const reloadProjects = projects.reload;
  const editedRef = useRef<{ projectId: string; id: string } | null>(null);
  editedRef.current = editing && "base" in editing.target ? { projectId, id: editing.target.base.id } : null;
  const project = projects.data?.find((x) => x.id === projectId) ?? (created?.project.id === projectId ? created.project : undefined);
  const firstUse = projects.data?.length === 0 && !created;
  const lockedInClients = page === "settings" && tab === "account" && creatingClient;
  const projectsRef = useRef(projects.data);
  projectsRef.current = projects.data;
  const [palette, setPalette] = useState(false);
  const paletteFrom = useRef<Element | null>(null);
  const [toast, setToast] = useState<{ text: string; undo?: () => Promise<unknown> } | null>(null);
  // Both kinds of entry land in the same trash. The notice offers the way back for a moment.
  const onDeleted = useCallback((gone: Deletable[]) => {
    const put = () => Promise.all(gone.map((x) => api(`/trash/${encodeURIComponent(x.id)}/restore`, { method: "POST" })));
    const changed = () => (setRefresh((n) => n + 1), setHomeRefresh((r) => ({ overview: r.overview + 1, global: r.global + 1 })));
    changed();
    setToast({
      text: movedText(gone),
      undo: () =>
        put().then(
          () => setToast({ text: gone.length === 1 ? `Restored ${gone[0].title}.` : `Restored ${gone.length} entries.` }),
          (err) => setToast({ text: `Not restored: ${message(err)} It is in Settings, Trash.` }),
        ).finally(changed),
    });
  }, [api]);

  // The account's choices replace this browser's; an account without any takes them from here.
  useEffect(() => {
    if (me.preferences) {
      if (me.preferences.theme !== currentTheme()) setTheme(me.preferences.theme);
      if (me.preferences.map !== readMapShown()) setMapShown(me.preferences.map);
    }
    const stop = keepPreferences(() => api("/me/preferences", { method: "PUT", body: { theme: currentTheme(), map: readMapShown() } }));
    if (!me.preferences && (currentTheme() !== "system" || !readMapShown())) preferencesChanged();
    return stop;
  }, [api, me]);
  const [ask, setAsk] = useState<{ query: string; n: number }>(); // a full-text search asked for from the commands
  const left = useRef<{ projectId: string; query: string }>(undefined); // results left for another project
  const [returned, setReturned] = useState(""); // their query, when Back or Forward shows that project again
  const paletteBlocked = useRef(false);
  paletteBlocked.current = signingOut || lockedInClients;

  // Ctrl/Cmd+K anywhere opens the search, and closes it again; so does / outside a field.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const typing = !!(e.target as Element).closest?.("input, textarea, select, [contenteditable], [role=group][tabindex], .board");
      const slash = e.key === "/" && !e.ctrlKey && !e.metaKey && !e.altKey && !typing;
      if (!slash && (e.key.toLowerCase() !== "k" || !(e.ctrlKey || e.metaKey) || e.altKey || e.shiftKey)) return;
      e.preventDefault();
      setPalette((open) => {
        if (open) return false;
        if (paletteBlocked.current) return false;
        paletteFrom.current = document.activeElement;
        return true;
      });
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);
  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), toast.undo ? 8000 : 4000);
    return () => clearTimeout(t);
  }, [toast]);

  // Recently opened entries and artifacts, by ID only, for the commands' Recent group on this device.
  useEffect(() => {
    const id = selection ? `o:${selection.objectId}` : artifact ? `a:${artifact}` : "";
    if (id && projectId) updatePrefs(me.id, projectId, addRecent(id));
  }, [me.id, projectId, selection?.objectId, artifact]);

  // A project address opens its project once the list arrives; an unknown one leaves for Home.
  useEffect(() => {
    if (projectId || page !== "project" || !projects.data) return;
    const list = projects.data;
    setView((v) => {
      const r = parsePath(location.pathname);
      return (r?.page === "project" && resolve(r, v, list)) || { ...v, page: "home" };
    });
  }, [projects.data, projectId, page]);

  // Address ↔ view. A navigation in the page pushes an entry; Back and Forward apply the entry they reach, through the same
  // guards as a click: a refused one (an unsaved draft, a shown token) puts the address back.
  const path = toPath(view, project?.slug);
  const shownPath = useRef(location.pathname);
  const replaceNext = useRef(true);
  const scrolls = useRef(new Map<string, number>());
  const restore = useRef<number | null>(null);
  useEffect(() => {
    if (!path) return;
    if (path !== location.pathname) {
      if (replaceNext.current) history.replaceState(history.state, "", path);
      else history.pushState(null, "", path);
    }
    replaceNext.current = false;
    shownPath.current = path;
  }, [path]);
  useLayoutEffect(() => {
    if (restore.current === null) return;
    document.documentElement.scrollTop = restore.current;
    restore.current = null;
  }, [view]);
  const showRef = useRef<(next: View, fromHistory?: boolean) => boolean>(() => false);
  useEffect(() => {
    const onPop = () => {
      upgradeAddress(); // an old link pasted over this page
      if (location.pathname === shownPath.current) return;
      const next = resolve(parsePath(location.pathname), viewRef.current, projectsRef.current ?? null);
      if (!next || !showRef.current(next, true)) history.replaceState(history.state, "", shownPath.current);
      else shownPath.current = location.pathname; // popstate and hashchange both report one move: the second must not repeat it
    };
    addEventListener("popstate", onPop);
    addEventListener("hashchange", onPop);
    return () => (removeEventListener("popstate", onPop), removeEventListener("hashchange", onPop));
  }, []);

  // Live updates only trigger reloads through the API. Notices arriving together are applied in one batch, so a
  // burst of writes elsewhere costs one reload per affected list. Selection, views, drafts and tokens stay as they are.
  useEffect(() => {
    let batch: LiveEvent[] = [];
    let timer: ReturnType<typeof setTimeout> | undefined;
    const apply = (all: boolean) => {
      const events = batch;
      batch = [];
      const has = (kind: LiveEvent["kind"], here = false) => all || events.some((e) => e.kind === kind && (!here || e.project_id === projectRef.current));
      if (has("projects")) reloadProjects();
      if (has("objects", true)) setRefresh((n) => n + 1);
      if (has("artifacts", true) || has("projects", true)) setArtifactsRefresh((n) => n + 1);
      const global = has("global");
      if (global || has("projects") || has("objects") || has("artifacts")) setHomeRefresh((r) => ({ overview: r.overview + 1, global: r.global + +global }));
      if (has("clients")) setClientsRefresh((n) => n + 1);
      const revs = events.filter((e) => e.kind === "objects" && e.object_id);
      if (revs.length)
        setLatest((m) => {
          const next = { ...m }; // the highest revision wins, whatever order notices arrive in
          for (const e of revs) next[e.object_id!] = Math.max(e.revision ?? 0, next[e.object_id!] ?? 0);
          return next;
        });
    };
    const stop = subscribe({
      status: setLiveStatus,
      // Notices are not replayed, so writes made before this subscription, even before the first one, are only
      // seen by reloading. useLoad drops responses superseded by a later load.
      ready: () => {
        apply(true);
        // The same holds for the draft: ask for the edited object's current revision.
        const ed = editedRef.current;
        if (ed) api<CellarObject>(o(ed.projectId, ed.id)).then((x) => setLatest((m) => ({ ...m, [x.id]: Math.max(x.current_revision, m[x.id] ?? 0) })), () => {});
      },
      change: (e) => {
        batch.push(e);
        timer ??= setTimeout(() => ((timer = undefined), apply(false)), 250);
      },
      rejected: () => void api("/me").catch(() => {}), // a 401 there signs out, as for any request
    });
    return () => {
      clearTimeout(timer);
      stop();
    };
  }, [subscribe, api, reloadProjects]);

  // Back on the list, focus returns to the entry it left from, or to the project heading.
  useEffect(() => {
    if (!toList.current || selection || artifact || editing || page !== "project") return;
    toList.current = false;
    const row = [...document.querySelectorAll<HTMLElement>(".project [data-object]")].find((b) => b.dataset.object === recent && !b.closest("[hidden]"));
    (row ?? document.getElementById("project-title"))?.focus({ preventScroll: true });
  });

  // A page change announces itself by moving focus to the new page's heading; the first render leaves focus alone.
  const shownPage = useRef(page);
  useEffect(() => {
    if (shownPage.current === page) return;
    shownPage.current = page;
    if (page !== "project") document.getElementById(`${page}-title`)?.focus({ preventScroll: true });
  }, [page]);
  useEffect(() => void (signOutError && signOutButton.current?.focus()), [signOutError]); // after the heading above: retry is one key away

  const top = () => void (document.documentElement.scrollTop = 0);
  const keepDraft = (d = dirty.current) => d && !confirm("Discard your unsaved draft? It is not stored anywhere else.");

  // Every navigation away from the editor passes here, so an unsaved draft is never dropped silently.
  function leaveEditor() {
    if (keepDraft()) return false;
    dirty.current = false;
    setEditing(null);
    setReading(false);
    return true;
  }

  // Every navigation passes here, from a click or from Back and Forward. Settings and the new project page leave the
  // project view mounted behind them, draft included; connections stay mounted after their first visit. Leaving them
  // mid-creation could hide a token issued meanwhile.
  function show(next: View, fromHistory = false) {
    const cur = viewRef.current;
    const inClients = (v: View) => v.page === "settings" && v.tab === "account";
    const leavingClients = inClients(cur) && !inClients(next);
    if (leavingClients && creatingClient) return false;
    // The global memory page stays mounted behind the others; only showing another entry or revision replaces its draft.
    if ((next.entry !== cur.entry || next.entryRev !== cur.entryRev) && keepDraft(globalDirty.current)) return false;
    if (issued && !inClients(next) && !confirm(`Leave without the token for ${issued.client.name}? It is shown only once, and Cellar forgets it when you leave.`)) return false;
    const where = (v: View) => [v.projectId, v.section, v.selection?.objectId, v.selection?.revision, v.artifact, v.artifact && (v.artifactRev ?? 0)].join("\n");
    const moved = where(next) !== where(cur);
    if (moved && !leaveEditor()) return false;
    if (issued && !inClients(next)) setIssued(null);
    if (inClients(next)) setClientsOpened(true);
    if (next.page === "global") setGlobalOpened(true);
    if (!moved && next.page === cur.page && next.tab === cur.tab && next.entry === cur.entry && next.entryRev === cur.entryRev) return true;
    navigations.current++;
    if (next.projectId !== cur.projectId) {
      setCreated((c) => (c && !c.opened ? { ...c, opened: c.project.id === next.projectId } : null));
      setRecent("");
      setSaved("");
    } else if (moved) {
      setSaved("");
      if (next.selection && !sameSelection(next.selection, cur.selection)) setRecent(next.selection.objectId);
      else if (next.artifact && next.artifact !== cur.artifact) setRecent(next.artifact);
      else if (!next.selection && (cur.selection || cur.artifact)) toList.current = true;
    }
    scrolls.current.set(shownPath.current, document.documentElement.scrollTop);
    restore.current = fromHistory ? (scrolls.current.get(toPath(next, projectsRef.current?.find((x) => x.id === next.projectId)?.slug)) ?? 0) : 0;
    replaceNext.current = fromHistory;
    const shows = (v: View) => (v.page === "global" ? v.entry : v.page === "project" ? v.selection?.objectId || v.artifact : "");
    const back = fromHistory && left.current?.projectId === next.projectId ? left.current.query : "";
    animate(() => (next.projectId !== cur.projectId && setReturned(back), setView(next)), { entry: shows(next) || shows(cur) });
    return true;
  }
  showRef.current = show;

  // The open project may be the one deleted: forget it, so that leaving Settings does not go back there.
  const onProjectDeleted = (id: string) => {
    if (created?.project.id === id) setCreated(null);
    if (projectId !== id) return;
    dirty.current = false; // a draft in it has nowhere to be saved
    setEditing(null);
    setReading(false);
    setView((v) => ({ ...v, projectId: "", selection: null, artifact: "" }));
  };
  const chooseProject = (id: string) => show(id === projectId ? { ...view, page: "project" } : { ...view, page: "project", projectId: id, selection: null, artifact: "" });
  const select = (s: Selection) => show({ ...view, page: "project", projectId: s.projectId ?? projectId, section: s.section ?? section, selection: s, artifact: "" });
  // The other end of a citation, perhaps in another project; Back returns to the entry it was followed from.
  function follow(to: Follow, title: string) {
    const away = !!to.project_id && to.project_id !== projectId;
    if (away && projects.data && !projects.data.some((x) => x.id === to.project_id)) return setToast({ text: `The project ${to.project} is in the trash.` });
    select({
      objectId: to.object_id,
      revision: to.revision,
      back: { to: { ...selection!, projectId, section }, title },
      ...(away ? { projectId: to.project_id, section: sectionOf(to.type) } : {}),
    });
  }
  const openArtifact = (id: string, revision = 0) => show({ ...view, page: "project", selection: null, artifact: id, artifactRev: revision });
  const artifactsChanged = useCallback(() => setArtifactsRefresh((n) => n + 1), []);
  const backToList = () => show({ ...view, selection: null, artifact: "" });
  const slugOf = (id: string) => projects.data?.find((x) => x.id === id)?.slug;
  const goHome = () => show({ ...view, page: "home" });
  const openGlobal = (entry = "", entryRev = 0) => show({ ...view, page: "global", entry, entryRev });
  // An item on Home opens where it lives: an entry in its project section, an artifact, or a global memory entry.
  const nodeView = (n: OverviewNode): View =>
    n.kind === "global"
      ? { ...view, page: "global", entry: n.id, entryRev: 0 }
      : n.kind === "artifact"
        ? artifactView({ id: n.id, project_id: n.project_id! })
        : { ...view, page: "project", projectId: n.project_id!, section: sectionOf(n.type ?? ""), selection: { objectId: n.id, revision: n.revision }, artifact: "" };
  const hitView = (h: SearchHit) => nodeView({ kind: h.global ? "global" : "object", id: h.object_id, project_id: h.project_id, type: h.type, title: h.title, revision: h.revision, updated_at: h.created_at });
  // A result of the search of every project that opens in another one: Back returns to those results.
  function openHit(h: SearchHit, query: string) {
    if (!h.global) left.current = { projectId, query };
    show(hitView(h));
  }
  const artifactView = (x: Pick<Artifact, "id" | "project_id">): View => ({ ...view, page: "project", projectId: x.project_id, section: "artifacts", selection: null, artifact: x.id, artifactRev: 0 });
  const projectView = (id: string): View => (id === projectId ? { ...view, page: "project" } : { ...view, page: "project", projectId: id, selection: null, artifact: "" });
  const homeLinks: HomeLinks = {
    node: (n) => toPath(nodeView(n), n.project_id && slugOf(n.project_id)),
    project: (x) => toPath(projectView(x.id), x.slug),
    global: (entry) => toPath({ ...view, page: "global", entry: entry ?? "", entryRev: 0 }),
    artifact: (x) => toPath(artifactView(x), slugOf(x.project_id)),
    connections: "/settings/account",
    onNode: (n) => show(nodeView(n)),
    onProject: chooseProject,
    onGlobal: openGlobal,
    onConnections: () => show({ ...view, page: "settings", tab: "account" }),
    onNewProject: () => show({ ...view, page: "new" }),
  };
  // Settings and the new project page lead back to the page they were opened from.
  const lastMain = useRef<Page>(view.page === "settings" || view.page === "new" ? "home" : view.page);
  if (page !== "settings" && page !== "new") lastMain.current = page;
  const returnTo: Page = lastMain.current === "project" && !project ? "home" : lastMain.current;
  const leave = () => show({ ...view, page: returnTo });

  function edit(target: EditTarget) {
    if (reading && editing && "base" in editing.target && "base" in target && editing.target.base.id === target.base.id) {
      animate(() => setReading(false), { still: true }); // back to the waiting draft
      resuming.current = true;
      return;
    }
    if (!leaveEditor()) return;
    setSaved("");
    animate(() => {
      setEditing({ target, n: (editing?.n ?? 0) + 1 });
      setReading(false);
      top();
    }, { still: true });
  }

  function closeEditor() {
    if (!leaveEditor()) return;
    toList.current = !selection && !artifact;
  }

  // A session sign-out is signed out only once the server ended the session; until then everything stays, draft included.
  // While it is pending the workspace is inert, so a late success cannot drop anything typed after the confirmation.
  async function signOut() {
    if (keepDraft(dirty.current || globalDirty.current)) return;
    if (issued && !confirm(`Sign out without the token for ${issued.client.name}? It is shown only once, and Cellar forgets it.`)) return;
    if (!session.cookie) return onSignOut();
    setSigningOut(true);
    setSignOutError("");
    try {
      await logout();
      onSignOut();
    } catch (err) {
      setSignOutError(`Not signed out: ${message(err)}`);
      setView((v) => ({ ...v, page: "settings", tab: "account" })); // where it can be read and retried
      setSigningOut(false);
    }
  }

  function onPending(busy: boolean) {
    setPending(busy);
    if (busy) navAtSubmit.current = navigations.current;
  }

  // A late creation opens the new project only if the owner has not moved on or started a draft meanwhile.
  function onCreated(x: Project) {
    const open = navigations.current === navAtSubmit.current && !dirty.current;
    setPending(false);
    setNewForm((n) => n + 1);
    setCreated({ project: x, opened: open });
    if (open) {
      setEditing(null);
      setReading(false);
      setView((v) => ({ ...v, page: "project", projectId: x.id, selection: null, artifact: "" }));
      setRecent("");
    }
    projects.reload();
  }

  function onSaved(x: CellarObject, stillOpen: boolean) {
    setRefresh((n) => n + 1);
    if (!stillOpen) return; // the owner already moved on; only the lists refresh
    setEditing(null);
    setReading(false);
    setView((v) => ({ ...v, artifact: "", selection: { objectId: x.id, revision: x.revision, back: v.selection?.objectId === x.id ? v.selection.back : undefined } }));
    setRecent(x.id);
    setSaved(`Saved “${x.title}” as r${x.revision}.`);
  }

  // A new canvas opens straight in the visual editor, with its entry behind it, unless the owner already moved on.
  function onCanvasCreated(x: CellarObject, stillOpen: boolean) {
    setRefresh((n) => n + 1);
    if (!stillOpen) return;
    setEditing((e) => ({ target: { base: x }, n: (e?.n ?? 0) + 1 }));
    setView((v) => ({ ...v, artifact: "", selection: { objectId: x.id, revision: x.revision } }));
    setRecent(x.id);
  }

  // Each canvas save keeps the editor open; the entry behind it follows the new revision.
  function onCanvasSaved(x: CellarObject) {
    setRefresh((n) => n + 1);
    setView((v) => (v.selection?.objectId === x.id ? { ...v, selection: { ...v.selection, revision: x.revision } } : v));
  }

  // A token is never left in a hidden page.
  function onIssued(x: Issued | null) {
    setIssued(x);
    if (x) setView((v) => (v.page === "settings" && v.tab === "account" ? v : { ...v, page: "settings", tab: "account" }));
  }

  function openPalette() {
    paletteFrom.current = document.activeElement;
    setPalette(true);
  }

  function closePalette(refocus: boolean) {
    if (!refocus) paletteFrom.current = null;
    setPalette(false);
  }

  // Focus the previous control only after React removes inert from the workspace.
  useLayoutEffect(() => {
    if (palette) return;
    const from = paletteFrom.current;
    paletteFrom.current = null;
    if (from instanceof HTMLElement && from.isConnected) from.focus({ preventScroll: true });
  }, [palette]);

  // The link names only the place: slug, section and IDs. Tokens, drafts and queries are never part of an address.
  async function copyLink() {
    try {
      await navigator.clipboard.writeText(location.origin + (toPath(viewRef.current, project?.slug) || "/"));
      setToast({ text: "Link to this page copied." });
    } catch {
      setToast({ text: "Could not copy the link: the browser refused clipboard access." });
    }
  }

  const inProject = (then: () => void) => show({ ...view, page: "project" }) && then();
  const commands: Command[] = [
    ...(project
      ? [
          ...SECTIONS.map(([s, label]): Command => ({ id: `go:${s}`, label, group: project.name, run: () => show({ ...view, page: "project", section: s, selection: null, artifact: "" }) })),
          { id: "new:note", label: "New note", group: "Create", hint: "Markdown", run: () => inProject(() => edit({ type: "note" })) },
          { id: "new:canvas", label: "New canvas", group: "Create", hint: "Visual board", run: () => inProject(() => edit({ canvas: "note" })) },
        ]
      : []),
    { id: "go:home", label: "Home", keywords: "workspace overview map graph", group: "Go to", run: goHome },
    { id: "go:all-artifacts", label: "All artifacts", keywords: "files pages", group: "Go to", run: () => show({ ...view, page: "artifacts" }) },
    { id: "go:global", label: "Global", keywords: "memory context decisions findings skills", group: "Go to", run: () => openGlobal() },
    { id: "new:project", label: "New project", group: "Create", run: () => show({ ...view, page: "new" }) },
    ...(projects.data ?? []).filter((x) => x.id !== projectId).map((x): Command => ({ id: `p:${x.id}`, label: x.name, keywords: x.slug, group: "Projects", hint: "Switch project", run: () => chooseProject(x.id) })),
    ...TABS.map(([t, label]): Command => ({ id: `settings:${t}`, label: `Settings: ${label}`, keywords: "preferences", group: "Settings", run: () => show({ ...view, page: "settings", tab: t }) })),
    { id: "copy-link", label: "Copy link to this page", keywords: "share url address", group: "Page", run: () => void copyLink() },
  ];

  const sectionLabel = SECTIONS.find(([s]) => s === section)![1];
  const backLabel = (s: Selection | null) => s?.back?.title ?? sectionLabel;
  const leaveTarget = returnTo === "project" ? project!.name : PLACES.find(([p]) => p === returnTo)?.[1] ?? "Home";
  const place = PLACES.find(([p]) => p === page)?.[1];
  const goPlace = (p: Page) => (p === "global" && !(page !== "global" && globalDirty.current) ? openGlobal() : show({ ...view, page: p }));

  return (
    <>
      <header className="bar" inert={palette}>
        <div className="wrap bar-inner">
          <Go className="brand" href="/" aria-label="Cellar" onGo={() => !signingOut && goHome()}>
            <Logo />
            <span className="wide">Cellar</span>
          </Go>
          <nav aria-label="Main" className="places wide" inert={signingOut}>
            {PLACES.map(([p, label]) => (
              <Go key={p} href={toPath({ ...START, page: p })} aria-current={page === p ? "page" : undefined} onGo={() => goPlace(p)}>{label}</Go>
            ))}
          </nav>
          <ProjectMenu
            projects={projects.data}
            current={place ? undefined : project}
            place={place}
            disabled={signingOut || lockedInClients}
            onChoose={chooseProject}
            onNew={() => show({ ...view, page: "new" })}
            onPlace={goPlace}
          />
          <div className="tools" inert={signingOut}>
            <span className={`live live-${liveStatus}`} title={LIVE_TEXT[liveStatus]}>
              <span className="dot" aria-hidden="true" />
              <span aria-live="polite" className={liveStatus === "offline" ? "live-text" : "sr-only"}>
                {liveStatus === "connecting" ? "" : LIVE_TEXT[liveStatus]}
              </span>
            </span>
            <button
              className="link find"
              aria-label="Search and commands"
              title="Search and commands (Ctrl K or /)"
              aria-keyshortcuts="Control+K Meta+K /"
              aria-haspopup="dialog"
              aria-expanded={palette}
              disabled={lockedInClients}
              onClick={openPalette}
            >
              <Icon name="search" />
              <span className="wide" aria-hidden="true">Search</span>
              <kbd className="wide" aria-hidden="true">Ctrl K</kbd>
            </button>
            <button
              className="link"
              aria-label="Settings"
              title="Settings"
              aria-current={page === "settings" ? "page" : undefined}
              onClick={() => show({ ...view, page: "settings" })}
            >
              <Icon name="settings" />
            </button>
            <UserMenu name={me.name} onSignOut={signOut} />
          </div>
        </div>
      </header>

      {palette && (
        <Palette
          api={api}
          owner={me.id}
          projectId={page === "project" ? projectId : ""}
          place={page === "project" ? project?.name : undefined}
          commands={commands}
          projectName={(id) => projects.data?.find((x) => x.id === id)?.name ?? ""}
          onOpenNode={(n) => show(nodeView(n))}
          onOpenEntry={(c) => select({ objectId: c.object_id, revision: c.revision })}
          onOpenArtifact={(id) => openArtifact(id)}
          onOpenHit={(h) => show(hitView(h))}
          onSearch={page === "project" && project ? (query) => void (show({ ...view, page: "project", section: section === "artifacts" || section === "activity" ? "documents" : section, selection: null, artifact: "" }) && setAsk((a) => ({ query, n: (a?.n ?? 0) + 1 }))) : undefined}
          onClose={closePalette}
        />
      )}
      {toast && (
        <div className="toast">
          <span role="status">{toast.text}</span>
          {toast.undo && <button className="link" onClick={() => (setToast({ text: "Restoring…" }), toast.undo!())}>Undo</button>}
        </div>
      )}

      <main className="wrap" inert={signingOut || palette}>
        {page === "home" && (
          <Home
            api={api}
            projects={projects}
            refresh={{ overview: homeRefresh.overview, clients: clientsRefresh }}
            links={homeLinks}
            firstUse={
              firstUse ? (
                <div className="first-use" aria-labelledby="first-title" role="group">
                  <h3 id="first-title">Create your first project</h3>
                  <p className="muted">A project holds notes, canvases, memory for agents and artifacts. Agents reach it by its slug.</p>
                  <NewProject api={api} onCreated={onCreated} onPending={onPending} />
                </div>
              ) : undefined
            }
          />
        )}
        {page === "artifacts" && <ArtifactsPage api={api} refresh={homeRefresh.overview} href={(x) => homeLinks.artifact(x)} onOpen={(x) => show(artifactView(x))} />}
        {globalOpened && (
          <div hidden={page !== "global"}>
            <GlobalMemory
              api={api}
              entry={view.entry}
              revision={view.entryRev}
              refresh={homeRefresh.global}
              href={(entry, entryRev) => toPath({ ...view, page: "global", entry: entry ?? "", entryRev: entryRev ?? 0 })}
              onOpen={openGlobal}
              onDirty={markGlobalDirty}
              accessHref="/settings/account"
              onAccess={() => show({ ...view, page: "settings", tab: "account" })}
              onDeleted={onDeleted}
            />
          </div>
        )}
        {/* Kept mounted, like the other pages, so a project creation still pending stays visible on the way back. */}
        <section className="new-page" aria-labelledby="new-title" hidden={page !== "new"}>
          <Back label={leaveTarget} disabled={pending} onClick={leave} />
          <div className="top head">
            <h1 id="new-title" tabIndex={-1}>New project</h1>
          </div>
          <p className="hint">A project holds notes, canvases, memory for agents and artifacts. Agents reach it by its slug.</p>
          {created && !created.opened && <p className="success" role="status">Created {created.project.name}. Open it from the project menu.</p>}
          {(!firstUse || page === "new") && <NewProject key={newForm} api={api} onCreated={onCreated} onPending={onPending} onCancel={leave} />}
        </section>

        <section className="settings" aria-labelledby="settings-title" hidden={page !== "settings"}>
          <div className="top head">
            <h1 id="settings-title" tabIndex={-1}>Settings</h1>
          </div>
          <div className="with-side">
          <nav className="side" aria-label="Settings sections">
            {TABS.map(([t, label]) => (
              <button key={t} className="link" aria-current={tab === t ? "page" : undefined} disabled={lockedInClients && t !== "account"} onClick={() => show({ ...view, page: "settings", tab: t })}>
                <Icon name={TAB_ICON[t]} />
                {label}
              </button>
            ))}
          </nav>
          <div className="side-body">
          <section hidden={tab !== "account"} aria-labelledby="session-title" className="account">
            <div className="cap">
              <h2 id="session-title">Session</h2>
              <button ref={signOutButton} className="link cap-action" disabled={signingOut} onClick={signOut}>{signingOut ? "Signing out…" : "Sign out"}</button>
            </div>
            <p className="signed-in">
              Signed in as {me.name}
              {session.expiresAt && <> until <time dateTime={session.expiresAt}>{dateTimeFormat.format(new Date(session.expiresAt))}</time></>}
            </p>
            <p className="hint">{session.cookie ? "Signing out ends this Cellar session. If you used SSO, you stay signed in at your provider." : "Signing out forgets the owner token in this tab."}</p>
            {signOutError && <p role="alert" className="error">{signOutError}</p>}
          </section>
          <section hidden={tab !== "account"} aria-labelledby="appearance-title" className="account">
            <div className="cap"><h2 id="appearance-title">Appearance</h2></div>
            <div className="pair">
              <ThemeChoice />
              <MapChoice />
            </div>
          </section>
          {clientsOpened && (
            <div hidden={tab !== "account"}>
              <Clients
                api={api}
                issued={issued}
                onIssued={onIssued}
                onCreating={setCreatingClient}
                refresh={clientsRefresh}
              />
            </div>
          )}
          {page === "settings" && tab === "data" && (
            <>
              <Download direct={session.cookie} fetchZip={session.zip} />
              <Projects api={api} projects={projects} onDeleted={onProjectDeleted} onNew={() => show({ ...view, page: "new" })} />
            </>
          )}
          <div hidden={tab !== "search"}>
            <SemanticPanel s={semantic} />
          </div>
          {page === "settings" && tab === "trash" && <Trash api={api} refresh={homeRefresh.overview + homeRefresh.global} onChanged={() => (projects.reload(), artifactsChanged(), setRefresh((n) => n + 1))} />}
          {me.version && (
            <p className="hint version">
              <a href={`https://github.com/LeonardoIz/cellar/releases/tag/v${encodeURIComponent(me.version)}`} target="_blank" rel="noreferrer">Cellar {me.version}</a>
            </p>
          )}
          </div>
          </div>
        </section>

        {/* Hidden, not unmounted, behind the other pages: drafts, the open entry, the section and search survive the visit. */}
        <div hidden={page !== "project"}>
          {project ? (
            <>
              {/* Only until the first entry is opened or saved: a notice that outlives its moment reads as news. */}
              {created?.opened && created.project.id === projectId && !recent && !selection && !editing && (
                <p className="success" role="status">Created {created.project.name}.</p>
              )}
              <div hidden={!!(selection || editing || artifact)}>
                <ProjectPane
                  key={project.id}
                  api={api}
                  owner={me.id}
                  projectId={project.id}
                  title={project.name}
                  section={section}
                  onSection={(s) => show({ ...view, section: s, selection: null, artifact: "" })}
                  current={recent}
                  onSelect={select}
                  onOpenArtifact={openArtifact}
                  onArtifactsChanged={artifactsChanged}
                  onNew={edit}
                  onDeleted={onDeleted}
                  refresh={refresh}
                  elsewhere={homeRefresh.overview}
                  artifactsRefresh={artifactsRefresh}
                  manual={liveStatus !== "live"}
                  semantic={semantic}
                  ask={ask}
                  returned={returned}
                  hitHref={(h) => toPath(hitView(h), h.project_slug)}
                  onOpenHit={openHit}
                  searchEpoch={searchEpoch}
                  onSearchSettings={() => show({ ...view, page: "settings", tab: "search" })}
                />
              </div>
              {editing && (
                <section className="entry" aria-label="Revision detail" hidden={reading}>
                  <Back label={"base" in editing.target ? editing.target.base.title : backLabel(selection)} onClick={closeEditor} />
                  {"canvas" in editing.target ? (
                    <NewCanvas
                      key={`${project.id}:${editing.n}`}
                      api={api}
                      projectId={project.id}
                      type={editing.target.canvas}
                      onDirty={markDirty}
                      onSaved={onCanvasCreated}
                      onDiscard={() => ((toList.current = !selection && !artifact), setEditing(null), setReading(false))}
                    />
                  ) : "base" in editing.target && editing.target.base.format === "canvas" ? (
                    <CanvasEditor
                      key={`${project.id}:${editing.n}`}
                      api={api}
                      projectId={project.id}
                      projectName={project.name}
                      base={editing.target.base}
                      latestRevision={latest[editing.target.base.id]}
                      onDirty={markDirty}
                      onSaved={onCanvasSaved}
                      onClose={closeEditor}
                    />
                  ) : (
                    <Editor
                      key={`${project.id}:${editing.n}`}
                      api={api}
                      projectId={project.id}
                      projectName={project.name}
                      target={editing.target}
                      onDirty={markDirty}
                      latestRevision={"base" in editing.target ? latest[editing.target.base.id] : undefined}
                      onSaved={onSaved}
                      onDiscard={() => ((toList.current = !selection && !artifact), setEditing(null), setReading(false))}
                      onRead={"base" in editing.target && selection?.objectId === editing.target.base.id ? () => animate(() => setReading(true), { still: true }) : undefined}
                    />
                  )}
                </section>
              )}
              {editing && !reading ? null : selection ? (
                <section className="entry" aria-label="Revision detail">
                  <Back label={backLabel(selection)} onClick={() => (selection.back ? select(selection.back.to) : backToList())} />
                  {saved && <p role="status" className="success">{saved}</p>}
                  <Detail
                    key={`${project.id}:${selection.objectId}`}
                    api={api}
                    projectId={project.id}
                    selection={selection}
                    onSelect={select}
                    onFollow={follow}
                    onEdit={(base) => edit({ base })}
                    onChanged={() => setRefresh((n) => n + 1)}
                    onDeleted={(gone) => {
                      onDeleted(gone);
                      if (selection.back) select(selection.back.to);
                      else backToList();
                    }}
                    refresh={refresh}
                    draft={reading && dirty.current}
                    onOpenArtifact={openArtifact}
                  />
                </section>
              ) : artifact ? (
                <section className="entry" aria-label="Artifact detail">
                  <Back label={sectionLabel} onClick={backToList} />
                  <ArtifactDetail
                    key={`${project.id}:${artifact}`}
                    api={api}
                    projectId={project.id}
                    artifactId={artifact}
                    revision={view.artifactRev ?? 0}
                    refresh={artifactsRefresh}
                    entriesRefresh={refresh}
                    onOpenEntry={(c) => select({ objectId: c.object_id, revision: c.revision, section: sectionOf(c.type) })}
                    onRevision={(n) => openArtifact(artifact, n)}
                    onUploaded={artifactsChanged}
                    onDeleted={(x) => {
                      setToast({ text: `Moved ${x.filename} to the trash.` });
                      artifactsChanged();
                      backToList();
                    }}
                  />
                </section>
              ) : null}
            </>
          ) : (
            <Loaded state={projects} what="projects">{() => null}</Loaded>
          )}
        </div>
      </main>
    </>
  );
}

// The project switcher in the header. Its filter runs locally on the names already loaded: nothing is sent while typing.
function ProjectMenu({ projects, current, place, disabled, onChoose, onNew, onPlace }: {
  projects: Project[] | null;
  current?: Project;
  place?: string; // the page shown, outside a project: a narrow screen reaches the others from here
  disabled: boolean;
  onChoose: (id: string) => void;
  onNew: () => void;
  onPlace: (p: Page) => void;
}) {
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState("");
  const toggle = useRef<HTMLButtonElement>(null);
  const find = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (open) find.current?.focus();
    else setFilter("");
  }, [open]);
  const close = (refocus = true) => (setOpen(false), refocus && toggle.current?.focus());
  const f = filter.trim().toLowerCase();
  const shown = (projects ?? []).filter((x) => !f || x.name.toLowerCase().includes(f) || x.slug.includes(f));
  return (
    <div
      className="project-menu"
      onKeyDown={(e) => open && e.key === "Escape" && (e.preventDefault(), close())}
      onBlur={(e) => open && !e.currentTarget.contains(e.relatedTarget as Node | null) && setOpen(false)}
    >
      <button
        ref={toggle}
        className={`link project-switch${current ? "" : " none"}`}
        aria-label={current ? `Project: ${current.name}` : "Choose project"}
        aria-expanded={open}
        aria-controls="project-menu-panel"
        disabled={disabled || !projects}
        onClick={() => setOpen(!open)}
      >
        <span className="project-name" title={current?.name}>{current?.name ?? <><span className="wide">Projects</span><span className="narrow-only" aria-hidden="true">{place ?? "Projects"}</span></>}</span>
        <Icon name="chevron" />
      </button>
      {open && (
        <div id="project-menu-panel" className="menu-panel">
          <div className="menu-places narrow-only">
            {PLACES.map(([p, label]) => (
              <button key={p} aria-current={place === label ? "true" : undefined} onClick={() => (close(false), onPlace(p))}>{label}</button>
            ))}
          </div>
          <input
            ref={find}
            type="search"
            aria-label="Find project"
            placeholder="Find project"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && shown.length === 1 && (e.preventDefault(), close(false), onChoose(shown[0].id))}
          />
          <ul aria-label="Projects">
            {shown.map((x) => (
              <li key={x.id}>
                <button title={x.name} aria-current={x.id === current?.id ? "true" : undefined} onClick={() => (close(false), onChoose(x.id))}>
                  <span className="cut">{x.name}</span>
                  <small className="mono muted cut">{x.slug}</small>
                </button>
              </li>
            ))}
            {!shown.length && <li className="muted small">No project matches.</li>}
          </ul>
          <button className="secondary small" onClick={() => (close(false), onNew())}>
            <Icon name="add" />
            New project
          </button>
        </div>
      )}
    </div>
  );
}

// Who is signed in, the theme and the way out.
function UserMenu({ name, onSignOut }: { name: string; onSignOut: () => void }) {
  const [open, setOpen] = useState(false);
  const toggle = useRef<HTMLButtonElement>(null);
  return (
    <div
      className="user-menu"
      onKeyDown={(e) => open && e.key === "Escape" && (e.preventDefault(), setOpen(false), toggle.current?.focus())}
      onBlur={(e) => open && !e.currentTarget.contains(e.relatedTarget as Node | null) && setOpen(false)}
    >
      <button ref={toggle} className="link" aria-label="Your menu" title={name} aria-expanded={open} aria-controls="user-menu-panel" onClick={() => setOpen(!open)}>
        <Icon name="user" />
      </button>
      {open && (
        <div id="user-menu-panel" className="menu-panel">
          <p className="cut strong">{name}</p>
          <ThemeChoice />
          <button className="secondary small" onClick={() => (setOpen(false), onSignOut())}>Sign out</button>
        </div>
      )}
    </div>
  );
}

function MapChoice() {
  const [shown, show] = useMapShown();
  return (
    <label className="check">
      <input type="checkbox" checked={shown} onChange={(e) => show(e.target.checked)} />
      Show the map beside the spaces
    </label>
  );
}

const SLUG = /^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

export function slugify(name: string) {
  return name.normalize("NFKD").replace(/[\u0300-\u036f]/g, "").toLowerCase().replace(/[^a-z0-9]+/g, "-").slice(0, 64).replace(/^-+|-+$/g, "");
}

// Mirrors the server rules in internal/core so most mistakes show before the request; the server still decides.
export function slugProblem(slug: string) {
  if (!slug) return "Enter a slug.";
  if (!SLUG.test(slug)) return "Use 1 to 64 lowercase letters, digits or inner hyphens.";
  if (UUID.test(slug)) return "A slug cannot have the shape of a UUID.";
  return "";
}

type Errors = { name?: string; slug?: string; form?: string };

function NewProject({ api, onCreated, onPending, onCancel }: { api: Api; onCreated: (p: Project) => void; onPending: (busy: boolean) => void; onCancel?: () => void }) {
  const [name, setName] = useState("");
  const [slugInput, setSlugInput] = useState<string | null>(null); // null follows the name
  const [errors, setErrors] = useState<Errors>({});
  const [busy, setBusy] = useState(false);
  const sending = useRef(false); // blocks a second submit before the disabled button renders
  const nameRef = useRef<HTMLInputElement>(null);
  const slugRef = useRef<HTMLInputElement>(null);
  const slug = slugInput ?? slugify(name);
  useEffect(() => nameRef.current?.focus(), []);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (sending.current) return;
    const next: Errors = { name: textProblem(name.trim(), "a name"), slug: slugProblem(slug) };
    if (next.name || next.slug) {
      setErrors(next);
      (next.name ? nameRef : slugRef).current?.focus();
      return;
    }
    sending.current = true;
    setBusy(true);
    onPending(true);
    setErrors({});
    try {
      onCreated(await api<Project>("/projects", { method: "POST", body: { slug, name: name.trim() } }));
    } catch (err) {
      sending.current = false;
      onPending(false);
      if (err instanceof ApiError && err.status === 409) {
        setErrors({ slug: `The slug “${slug}” is already used. Choose another.` });
        slugRef.current?.focus();
      } else {
        setErrors({ form: `Could not create the project: ${message(err)}` });
      }
      setBusy(false);
    }
  }

  return (
    <form className="panel new-project" aria-label="New project" noValidate onSubmit={submit} onKeyDown={(e) => onCancel && !busy && e.key === "Escape" && onCancel()}>
      <label htmlFor="project-name">Name</label>
      <input
        id="project-name"
        ref={nameRef}
        value={name}
        maxLength={200}
        autoComplete="off"
        aria-invalid={!!errors.name}
        aria-describedby={errors.name ? "project-name-error" : undefined}
        onChange={(e) => setName(e.target.value)}
      />
      {errors.name && <p id="project-name-error" className="field-error">{errors.name}</p>}
      <label htmlFor="project-slug">Slug</label>
      <input
        id="project-slug"
        ref={slugRef}
        className="mono"
        value={slug}
        maxLength={64}
        autoComplete="off"
        autoCapitalize="none"
        spellCheck={false}
        aria-invalid={!!errors.slug}
        aria-describedby={`project-slug-help${errors.slug ? " project-slug-error" : ""}`}
        onChange={(e) => setSlugInput(e.target.value)}
      />
      <p id="project-slug-help" className="hint">Lowercase letters, digits and hyphens. Agents use it to name the project.</p>
      {errors.slug && <p id="project-slug-error" className="field-error">{errors.slug}</p>}
      {errors.form && <p role="alert" className="error">{errors.form}</p>}
      <div className="actions">
        <button disabled={busy}>{busy ? "Creating…" : "Create project"}</button>
        {onCancel && <button type="button" className="secondary" onClick={onCancel} disabled={busy}>Cancel</button>}
      </div>
    </form>
  );
}
