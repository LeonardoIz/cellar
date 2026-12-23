// OIDC sign-in trial. Start it with `run.sh oidc`.
// Real `cellar serve` with the embedded Vite build at http://127.0.0.1, a disposable synthetic OpenID provider at
// http://127.0.0.2 (another loopback host, so another site), and fresh headless Chromium contexts. Prints one JSON
// evidence line per check and exits non-zero at the first failed check. Every secret, code, state and cookie value
// stays in memory and is redacted from any output.
import { spawn, execFileSync } from "node:child_process";
import { createInterface } from "node:readline";
import { createRequire } from "node:module";
import { createHash } from "node:crypto";
import { chromium } from "playwright-core";
import { startProvider, freePort, rnd } from "./idp.mjs";

const work = process.argv[2];
const bin = `${work}/cellar`;
const data = `${work}/data`;
const APP_HOST = "127.0.0.1";
const IDP_HOST = "127.0.0.2";
const CLIENT_ID = "cellar-e2e";
const SUBJECT = "owner-subject-e2e";

const secrets = [];
const secret = (v) => (secrets.push(v), v);
const CLIENT_SECRET = secret(rnd()); // synthetic, generated per run, never written to disk
const PASSWORD = secret(rnd());
const redact = (s) => secrets.reduce((t, x) => t.split(x).join("[redacted]"), String(s));
const record = (step, observed = {}) => console.log(redact(JSON.stringify({ step, ...observed })));
function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${what}`);
}

const loopback = (u) => [APP_HOST, IDP_HOST].includes(new URL(u).hostname);
const blocked = [];
const pageErrors = [];
const serverLog = [];
let server, browser, idp;

async function startServer(env, addr) {
  server = spawn(bin, ["serve", "-addr", addr, "-data", data], { env: { PATH: process.env.PATH, HOME: process.env.HOME, ...env }, stdio: ["ignore", "ignore", "pipe"] });
  const lines = createInterface({ input: server.stderr });
  const listening = await new Promise((resolve, reject) => {
    server.once("exit", (c) => reject(new Error(`server exited ${c}`)));
    setTimeout(() => reject(new Error("server did not report its address within 10 s")), 10_000).unref();
    lines.on("line", (l) => {
      serverLog.push(l);
      const m = l.match(/cellar listening"? addr=(127\.0\.0\.1:\d+).* oidc=(true|false)/);
      if (m) resolve({ base: `http://${m[1]}`, oidc: m[2] === "true" });
    });
  });
  server.removeAllListeners("exit");
  return listening;
}

async function stopServer() {
  if (!server || server.exitCode !== null) return;
  server.kill("SIGTERM");
  await new Promise((r) => (server.exitCode !== null ? r() : server.once("exit", r)));
}

async function context(label) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  await ctx.route((u) => !loopback(u.href), (r) => (blocked.push(r.request().url()), r.abort()));
  const page = await ctx.newPage();
  const ws = { urls: [], sent: [], changes: [] };
  page.on("pageerror", (e) => pageErrors.push(`${label}: ${e.message}`));
  page.on("console", (m) => /Content.Security.Policy/i.test(m.text()) && pageErrors.push(`${label}: ${m.text()}`));
  page.on("websocket", (s) => {
    ws.urls.push(s.url());
    // In an OIDC session the auth frame carries no token; only its keys are kept. Token frames are never parsed.
    s.on("framesent", (f) => {
      try {
        ws.sent.push(Object.keys(JSON.parse(f.payload)).sort().join(","));
      } catch {}
    });
    s.on("framereceived", (f) => {
      try {
        const m = JSON.parse(f.payload);
        if (m.type === "change") ws.changes.push(m.kind);
      } catch {}
    });
  });
  return { ctx, page, ws };
}

// Cellar's redirects by path; failure locations hold only a fixed oidc_error code.
function redirects(page) {
  const out = [];
  page.on("response", (r) => r.status() >= 300 && r.status() < 400 && new URL(r.url()).hostname === APP_HOST && out.push(`${new URL(r.url()).pathname} ${r.status()} ${r.headers().location}`));
  return out;
}
// The live state sits in the header; its text is for screen readers while live, so it is attached rather than shown.
const live = (page) => page.locator("header .live [aria-live]").filter({ hasText: /^Live$/ }).waitFor({ state: "attached" });
// Who is signed in shows under Settings > Account, reached by the header's Settings button and the Account tab.
async function account(page) {
  await page.getByRole("banner").getByRole("button", { name: "Settings", exact: true }).click();
  await page.getByRole("navigation", { name: "Settings sections" }).getByRole("button", { name: "Account", exact: true }).click();
  await page.getByText("Signed in as Owner until").waitFor();
}
const oidcLink = (page) => page.getByRole("link", { name: "Sign in with SSO" });
const sessionCookies = async (ctx) => (await ctx.cookies()).filter((c) => c.name.startsWith("cellar_"));

async function tokenSignIn(page, token) {
  await page.getByLabel("Owner token").fill(token);
  await page.getByLabel("Owner token").press("Enter");
  await live(page);
}

let failed = false;
try {
  const ownerToken = secret(execFileSync(bin, ["bootstrap", "-data", data], { stdio: ["ignore", "pipe", "ignore"] }).toString().trim());
  const pw = createRequire(import.meta.url)("playwright-core/package.json").version;
  // Every name but the two loopback hosts is unresolvable, so nothing can leave the host.
  browser = await chromium.launch({ headless: true, args: [`--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE ${APP_HOST}, EXCLUDE ${IDP_HOST}`] });
  record("versions", { playwright_core: pw, chromium: browser.version(), node: process.version, app_host: APP_HOST, provider_host: IDP_HOST });

  // 1. OIDC disabled: no OIDC link, both browser routes 404, the owner token works.
  {
    const { base, oidc } = await startServer({}, `${APP_HOST}:0`);
    check(!oidc, "server started with OIDC off");
    const D = await context("disabled");
    await D.page.goto(base);
    await D.page.getByLabel("Owner token").waitFor();
    const status = await (await D.page.request.get(`${base}/api/v1/auth`)).json();
    const login = (await D.page.request.get(`${base}/auth/oidc/login`, { maxRedirects: 0 })).status();
    const callback = (await D.page.request.get(`${base}/auth/oidc/callback`, { maxRedirects: 0 })).status();
    await D.page.waitForLoadState("networkidle");
    check(status.oidc_enabled === false && login === 404 && callback === 404, `disabled ${JSON.stringify(status)} ${login} ${callback}`);
    check((await oidcLink(D.page).count()) === 0, "no OIDC link when disabled");
    await tokenSignIn(D.page, ownerToken);
    check((await sessionCookies(D.ctx)).length === 0, "token sign-in sets no cookie");
    record("disabled", { oidc_enabled: false, login_status: login, callback_status: callback, oidc_link: false, token_sign_in: "Live", cookies: 0 });
    await D.ctx.close();
    await stopServer();
  }

  idp = await startProvider({ host: IDP_HOST, clientId: CLIENT_ID, clientSecret: CLIENT_SECRET, subject: SUBJECT, secret });
  const port = await freePort(APP_HOST);
  const base = `http://${APP_HOST}:${port}`;
  const oidcEnv = { CELLAR_PUBLIC_URL: base, CELLAR_OIDC_ISSUER: idp.issuer, CELLAR_OIDC_CLIENT_ID: CLIENT_ID, CELLAR_OIDC_CLIENT_SECRET: CLIENT_SECRET, CELLAR_OIDC_SUBJECT: SUBJECT, CELLAR_USERNAME: "harbor", CELLAR_PASSWORD: PASSWORD };
  check((await startServer(oidcEnv, `${APP_HOST}:${port}`)).oidc, "server started with OIDC on");
  const owner = async (method, path, body) => {
    const res = await fetch(`${base}/api/v1${path}`, { method, headers: { Authorization: `Bearer ${ownerToken}`, ...(body ? { "Content-Type": "application/json" } : {}) }, body: body && JSON.stringify(body) });
    return { status: res.status, body: res.status === 204 ? null : await res.json() };
  };

  // 2. Sign in from the button: app → provider (other site) → callback → clean "/".
  const A = await context("A");
  const hops = [];
  A.page.on("request", (r) => r.isNavigationRequest() && r.frame() === A.page.mainFrame() && hops.push(new URL(r.url()).host + new URL(r.url()).pathname));
  const callbackHeaders = [];
  A.page.on("response", (r) => new URL(r.url()).pathname === "/auth/oidc/callback" && callbackHeaders.push({ status: r.status(), referrer: r.headers()["referrer-policy"], location: r.headers().location }));
  await A.page.goto(base);
  await oidcLink(A.page).click();
  await live(A.page);
  const auth = idp.authorize[0];
  check(auth && auth.response_type === "code" && auth.scope === "openid" && auth.code_challenge_method === "S256" && auth.client_id && auth.state && auth.nonce, `authorize params ${JSON.stringify(auth)}`);
  check(auth.redirect_uri === `${base}/auth/oidc/callback`, "exact redirect URI");
  check(idp.tokens.length === 1 && idp.tokens[0].ok, "one valid code exchange");
  check(A.page.url() === `${base}/`, "clean URL after callback");
  const cb = callbackHeaders[0];
  check(cb?.status === 303 && cb.location === "/" && cb.referrer === "no-referrer", `callback ${JSON.stringify(cb)}`);
  const hostPath = hops.map((h) => h.replace(String(port), "app").replace(idp.issuer.split(":").pop(), "idp"));
  check(JSON.stringify(hostPath) === JSON.stringify([`${APP_HOST}:app/`, `${APP_HOST}:app/auth/oidc/login`, `${IDP_HOST}:idp/authorize`, `${APP_HOST}:app/auth/oidc/callback`, `${APP_HOST}:app/`]), `hops ${hostPath}`);
  const cookies = await sessionCookies(A.ctx);
  const sess = cookies.find((c) => c.name === "cellar_session");
  check(cookies.length === 1 && sess && sess.httpOnly && sess.sameSite === "Strict" && sess.domain === APP_HOST && sess.path === "/", `cookies ${cookies.map((c) => c.name)}`);
  secret(sess.value);
  check(idp.cookieSeen === 0, "provider never received a Cellar cookie");
  check(A.ws.urls.length >= 1 && A.ws.urls.every((u) => u === `ws://${APP_HOST}:${port}/api/v1/live`), `live sockets ${A.ws.urls}`);
  check(A.ws.sent.length >= 1 && A.ws.sent.every((k) => k === "type"), `auth frame keys ${A.ws.sent}`);
  check(await A.page.evaluate(() => document.cookie === "" && localStorage.length === 0 && sessionStorage.length === 0), "nothing readable or stored by script");
  await account(A.page);
  check(new URL(A.page.url()).pathname === "/settings/account", `settings address ${A.page.url()}`);
  record("oidc-sign-in", { hops: hostPath, authorize: { ...auth, redirect_uri: "<public>/auth/oidc/callback" }, token_exchanges: 1, callback: cb, final_url: "<public>/",
    cookie: { name: sess.name, httpOnly: sess.httpOnly, sameSite: sess.sameSite, host_only: sess.domain === APP_HOST }, flow_cookie_left: false, provider_saw_cellar_cookie: false, websocket_auth_frame_keys: A.ws.sent[0] });

  // 3. Real live updates: a bearer REST write elsewhere reaches the cookie-authenticated stream.
  check((await owner("POST", "/projects", { slug: "tide-log", name: "Tide log" })).status === 201, "bearer create");
  // Home lists the project that just arrived, which opens from there.
  await A.page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Home" }).click();
  await A.page.getByRole("region", { name: "Spaces" }).getByRole("link", { name: /Tide log/ }).click();
  await A.page.getByRole("heading", { name: "Tide log", level: 1 }).waitFor();
  check(A.ws.changes.includes("projects"), "projects notice over the OIDC-session stream");
  record("live", { written_by: "owner bearer REST", seen_in_A_without_reload: true, notices: A.ws.changes.length });

  // 4. Session survives a reload: the first load re-enters the workspace by itself.
  await A.page.reload();
  await A.page.getByRole("heading", { name: "Tide log", level: 1 }).waitFor();
  await live(A.page);
  await account(A.page);
  record("reload", { workspace: true, live: true, sockets_opened: A.ws.urls.length });

  // 5. A cookie-authenticated REST mutation from the UI, with no Authorization header, then the CSRF guard.
  // From Settings, through the project menu in the header.
  await A.page.getByRole("button", { name: "Project: Tide log" }).click();
  await A.page.getByRole("button", { name: "New project" }).click();
  await A.page.getByRole("heading", { name: "New project", level: 1 }).waitFor();
  await A.page.getByLabel("Name", { exact: true }).fill("Harbor survey");
  const created = A.page.waitForResponse((r) => r.request().method() === "POST" && new URL(r.url()).pathname === "/api/v1/projects");
  await A.page.getByRole("button", { name: "Create project" }).click();
  const res = await created;
  const reqHeaders = await res.request().allHeaders();
  check(res.status() === 201 && !("authorization" in reqHeaders) && /cellar_session=/.test(reqHeaders.cookie ?? "") && reqHeaders.origin === base, `UI mutation ${res.status()}`);
  await A.page.getByRole("heading", { name: "Harbor survey", level: 1 }).waitFor();
  const listed = (await owner("GET", "/projects")).body.projects.map((p) => p.slug).sort();
  check(JSON.stringify(listed) === '["harbor-survey","tide-log"]', `projects ${listed}`);
  const forged = await A.ctx.request.post(`${base}/api/v1/projects`, { data: { slug: "forged", name: "Forged" }, headers: { Origin: idp.issuer } });
  check(forged.status() === 403, `cross-origin cookie write ${forged.status()}`);
  record("cookie-rest", { status: res.status(), authorization_header: false, cookie_sent: true, origin: "<public>", persisted: listed, foreign_origin_status: forged.status() });

  // 6. Sign out: confirmed by a 204, then the session is gone server-side and after a reload.
  await account(A.page);
  const loggedOut = A.page.waitForResponse((r) => new URL(r.url()).pathname === "/api/v1/auth/logout");
  await A.page.getByRole("button", { name: "Sign out" }).click();
  const lo = await loggedOut;
  await A.page.getByText("Signed out of Cellar. If you used SSO, you are still signed in at your provider.").waitFor();
  const replay = await fetch(`${base}/api/v1/me`, { headers: { Cookie: `cellar_session=${sess.value}` } });
  await A.page.reload();
  await oidcLink(A.page).waitFor();
  const afterStatus = await (await A.page.request.get(`${base}/api/v1/auth`)).json();
  check(lo.status() === 204 && replay.status === 401 && !afterStatus.session && (await sessionCookies(A.ctx)).length === 0, `logout ${lo.status()} ${replay.status}`);
  check((await A.page.getByRole("button", { name: "Continue your session" }).count()) === 0 && (await A.page.getByText("Signed in as").count()) === 0, "no session after reload");
  record("sign-out", { logout_status: lo.status(), old_cookie_replay_status: replay.status, session_after_reload: false, cookies_left: 0 });
  await A.ctx.close();

  // 7. An MCP client connects: its authorization URL leads through the provider back to the consent page, and the
  // token it gets has the access the owner chose, over MCP only.
  {
    const M = await context("M");
    const redirect = `http://${IDP_HOST}:1/callback`; // nothing listens there: only the request itself matters
    const post = async (path, body, headers = {}) => {
      const res = await fetch(base + path, { method: "POST", headers, body });
      return { status: res.status, body: await res.json() };
    };
    const app = await post("/oauth/register", JSON.stringify({ client_name: "Trial agent", redirect_uris: [`http://${IDP_HOST}/callback`] }), { "Content-Type": "application/json" });
    check(app.status === 201, `registration ${app.status}`);
    const verifier = secret(rnd());
    const query = new URLSearchParams({ response_type: "code", client_id: app.body.client_id, redirect_uri: redirect, state: "trial-state", resource: `${base}/mcp`,
      code_challenge: createHash("sha256").update(verifier).digest("base64url"), code_challenge_method: "S256" });
    await M.page.goto(`${base}/oauth/authorize?${query}`);
    await M.page.getByText("An MCP client is asking to connect.").waitFor();
    await oidcLink(M.page).click();
    await M.page.getByRole("heading", { name: "Connect Trial agent?" }).waitFor();
    await M.page.getByLabel("Access").selectOption({ label: "Read only" });
    const leaving = M.page.waitForRequest((r) => r.url().startsWith(redirect));
    await M.page.getByRole("button", { name: "Allow" }).click();
    const answer = new URL((await leaving).url()).searchParams;
    const code = secret(answer.get("code"));
    check(code && answer.get("state") === "trial-state" && answer.get("iss") === base, "answer to the application");
    const exchange = () => post("/oauth/token", new URLSearchParams({ grant_type: "authorization_code", code, client_id: app.body.client_id, redirect_uri: redirect, code_verifier: verifier }));
    const tokens = await exchange();
    check(tokens.status === 200, `token ${tokens.status}`);
    const access = secret(tokens.body.access_token);
    secret(tokens.body.refresh_token);
    const replayed = await exchange();
    const call = async (name, args) => {
      const res = await post("/mcp", JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args } }),
        { Authorization: `Bearer ${access}`, "Content-Type": "application/json", Accept: "application/json, text/event-stream" });
      return res.body.result.content[0].text;
    };
    const seen = [await call("context", { project: "tide-log" }), await call("context", { project: "harbor-survey" })];
    const refused = await call("execute", { name: "findings.record", arguments: { project: "tide-log", title: "Refused" } });
    const rest = await fetch(`${base}/api/v1/me`, { headers: { Authorization: `Bearer ${access}` } });
    check(seen[0].includes('"slug":"tide-log"') && seen[1].includes('"slug":"harbor-survey"') && refused.startsWith("forbidden:") && rest.status === 401 && replayed.status === 400, `access ${refused} ${rest.status} ${replayed.status}`);
    record("mcp-connect", { signed_in_through: "provider", access: "read", projects_read: 2, write: "forbidden", token_on_rest: rest.status, code_replay: replayed.status });
    await M.ctx.close();
  }

  // 8. The same installation has a username and password set: with SSO on, neither the page nor the server takes them.
  {
    const P = await context("P");
    await P.page.goto(base);
    await oidcLink(P.page).waitFor();
    check((await P.page.getByLabel("Password").count()) === 0 && (await P.page.getByLabel("Owner token").count()) === 0, "SSO is the only way in shown");
    const tried = await P.page.request.post(`${base}/api/v1/auth/login`, { headers: { Origin: base }, data: { username: "harbor", password: PASSWORD } });
    check(tried.status() === 404 && (await sessionCookies(P.ctx)).length === 0, `password with SSO on ${tried.status()}`);
    record("password-off-with-sso", { login_status: 404 });
    await P.ctx.close();
  }

  // 9. Wrong subject: the provider authenticates someone else; Cellar refuses with a fixed message and no session.
  idp.subject = "someone-else-e2e";
  const W = await context("W");
  const wHops = redirects(W.page);
  await W.page.goto(base);
  await oidcLink(W.page).click();
  const alert = W.page.getByRole("alert");
  await alert.waitFor();
  const alertText = await alert.innerText();
  await W.page.waitForURL(`${base}/`);
  check(alertText === "That SSO account is not this Cellar's owner." && !alertText.includes("someone-else"), `wrong subject alert`);
  await oidcLink(W.page).waitFor();
  check((await sessionCookies(W.ctx)).length === 0 && (await oidcLink(W.page).count()) === 1, "no session for the wrong subject");
  check(idp.tokens.length === 3 && idp.tokens[2].ok, "the code itself was valid");
  check(wHops.at(-1) === "/auth/oidc/callback 303 /?oidc_error=not_owner", `wrong subject redirect ${wHops.at(-1)}`);
  record("wrong-subject", { redirect: wHops.at(-1), message: alertText, final_url: "<public>/", oidc_error_removed: true, cookies: 0 });
  await W.ctx.close();

  // 10. Provider gone: restart Cellar (fresh discovery), the OIDC button reports it, and the token still works over REST.
  await stopServer();
  await idp.close();
  check((await startServer(oidcEnv, `${APP_HOST}:${port}`)).oidc, "restart with OIDC on");
  const U = await context("U");
  const uHops = redirects(U.page);
  await U.page.goto(base);
  await oidcLink(U.page).click();
  await U.page.getByText("The SSO provider could not be reached. Try again later, or sign in another way.").waitFor();
  await U.page.waitForURL(`${base}/`);
  await oidcLink(U.page).waitFor();
  check((await fetch(`${base}/api/v1/me`, { headers: { Authorization: `Bearer ${ownerToken}` } })).status === 200, "owner token over REST");
  check((await sessionCookies(U.ctx)).length === 0, "no session while provider is down");
  check(JSON.stringify(uHops) === '["/auth/oidc/login 303 /?oidc_error=provider_unavailable"]', `provider down redirect ${uHops}`);
  record("provider-unavailable", { redirect: uHops[0], message: "provider_unavailable text shown", final_url: "<public>/", owner_token_rest: 200, oidc_cookie: false });
  await U.ctx.close();

  // 11. Without the SSO settings the same installation takes the configured username and password.
  {
    await stopServer();
    const { CELLAR_USERNAME, CELLAR_PASSWORD, CELLAR_PUBLIC_URL } = oidcEnv;
    await startServer({ CELLAR_USERNAME, CELLAR_PASSWORD, CELLAR_PUBLIC_URL }, `${APP_HOST}:${port}`);
    const P = await context("P");
    await P.page.goto(base);
    await P.page.getByLabel("Username").fill("harbor");
    await P.page.getByLabel("Password").fill("wrong");
    await P.page.getByRole("button", { name: "Sign in", exact: true }).click();
    await P.page.getByText("Wrong username or password.").waitFor();
    await P.page.getByLabel("Password").fill(PASSWORD);
    await P.page.getByRole("button", { name: "Sign in", exact: true }).click();
    await live(P.page);
    const [cookie] = await sessionCookies(P.ctx);
    secret(cookie.value);
    check(cookie.httpOnly && cookie.sameSite === "Strict" && P.ws.sent.every((k) => k === "type"), "password session cookie");
    record("password-sign-in", { wrong_password: "refused", live: true, cookie: cookie.name });
    await P.ctx.close();
  }

  check(blocked.length === 0, `non-loopback requests ${blocked.join(" ")}`);
  check(pageErrors.length === 0, `page errors ${pageErrors.join(" | ")}`);
  const logText = serverLog.join("\n");
  check(!secrets.some((s) => s && logText.includes(s)), "a secret, code, state or cookie reached the server log");
  record("network-and-errors", { non_loopback_requests: 0, page_errors: 0, secrets_in_server_log: 0 });
  record("result", { status: "pass" });
} catch (e) {
  failed = true;
  console.error(redact(e.stack ?? e));
  console.error(redact(serverLog.slice(-20).join("\n")));
} finally {
  await browser?.close().catch(() => {});
  await idp?.close().catch(() => {});
  await stopServer().catch(() => {});
}
process.exit(failed ? 1 : 0);
