// Artifact delivery trial. Start it with `run.sh artifacts`.
// Real `cellar serve` with the application at http://127.0.0.1, the artifact listener at http://127.0.0.3 (another
// loopback host, so cookies cannot follow), a synthetic OpenID provider at http://127.0.0.2, a headless Chromium owner
// session and a real MCP TypeScript SDK client. Prints one JSON evidence line per check and exits non-zero at the first
// failed check. Tokens, cookies, grant URLs and payloads stay in memory; only sizes, digests and statuses are printed.
// Grant expiry is covered by the deterministic clock tests in internal/delivery, not here.
import { spawn, execFileSync } from "node:child_process";
import { createInterface } from "node:readline";
import { createHash } from "node:crypto";
import { createRequire } from "node:module";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { chromium } from "playwright-core";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { startProvider, freePort, rnd } from "./idp.mjs";

const work = process.argv[2];
const bin = `${work}/cellar`;
const data = `${work}/data`;
const APP_HOST = "127.0.0.1";
const IDP_HOST = "127.0.0.2";
const ART_HOST = "127.0.0.3";
const CLIENT_ID = "cellar-e2e";
const SUBJECT = "owner-subject-e2e";
const PROJECT = "tide-archive";
const NOTE = { type: "note", title: "Private: dock access", body: "Gate code TIDE-4471-PRIVATE for Ilse Varga" };
const PRIVATE = ["TIDE-4471-PRIVATE", "Ilse Varga", "dock access"];

const secrets = [];
const secret = (v) => (secrets.push(v), v);
const CLIENT_SECRET = secret(rnd());
const redact = (s) => secrets.reduce((t, x) => t.split(x).join("[redacted]"), String(s));
const record = (step, observed = {}) => console.log(redact(JSON.stringify({ step, ...observed })));
function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${what}`);
}
const sha256 = (b) => createHash("sha256").update(b).digest("hex");

const loopback = (u) => [APP_HOST, IDP_HOST, ART_HOST].includes(new URL(u).hostname);
const blocked = [];
const pageErrors = [];
const serverLog = [];
const seen = []; // every MCP response text, checked for private content
let server, browser, idp, clientSDK;

async function startServer(env, addr) {
  server = spawn(bin, ["serve", "-addr", addr, "-data", data], { env: { PATH: process.env.PATH, HOME: process.env.HOME, ...env }, stdio: ["ignore", "ignore", "pipe"] });
  const lines = createInterface({ input: server.stderr });
  const listening = await new Promise((resolve, reject) => {
    server.once("exit", (c) => reject(new Error(`server exited ${c}`)));
    setTimeout(() => reject(new Error("server did not report its address within 10 s")), 10_000).unref();
    lines.on("line", (l) => {
      serverLog.push(l);
      const m = l.match(/cellar listening"? addr=(127\.0\.0\.1:\d+).* oidc=(true|false).* artifact_addr=(\S+) artifact_origin=(\S+)/);
      if (m) resolve({ addr: m[1], oidc: m[2] === "true", artAddr: m[3], artOrigin: m[4] });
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

let failed = false;
try {
  const ownerToken = secret(execFileSync(bin, ["bootstrap", "-data", data], { stdio: ["ignore", "pipe", "ignore"] }).toString().trim());
  const pw = createRequire(import.meta.url)("playwright-core/package.json").version;
  const sdk = JSON.parse(readFileSync(new URL("node_modules/@modelcontextprotocol/sdk/package.json", import.meta.url))).version;
  browser = await chromium.launch({ headless: true, args: [`--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE ${APP_HOST}, EXCLUDE ${IDP_HOST}, EXCLUDE ${ART_HOST}`] });
  record("versions", { playwright_core: pw, chromium: browser.version(), mcp_sdk: sdk, node: process.version, app_host: APP_HOST, artifact_host: ART_HOST, provider_host: IDP_HOST });

  // 1. One production binary, two listeners on distinct loopback hosts and ephemeral ports.
  idp = await startProvider({ host: IDP_HOST, clientId: CLIENT_ID, clientSecret: CLIENT_SECRET, subject: SUBJECT, secret });
  const [appPort, artPort] = [await freePort(APP_HOST), await freePort(ART_HOST)];
  const base = `http://${APP_HOST}:${appPort}`;
  const art = `http://${ART_HOST}:${artPort}`;
  const up = await startServer({ CELLAR_PUBLIC_URL: base, CELLAR_ARTIFACT_PUBLIC_URL: art, CELLAR_ARTIFACT_ADDR: `${ART_HOST}:${artPort}`,
    CELLAR_OIDC_ISSUER: idp.issuer, CELLAR_OIDC_CLIENT_ID: CLIENT_ID, CELLAR_OIDC_CLIENT_SECRET: CLIENT_SECRET, CELLAR_OIDC_SUBJECT: SUBJECT }, `${APP_HOST}:${appPort}`);
  check(up.oidc && up.addr === `${APP_HOST}:${appPort}` && up.artAddr === `${ART_HOST}:${artPort}` && up.artOrigin === art, `listeners ${JSON.stringify(up)}`);
  record("listeners", { app: "127.0.0.1:<ephemeral>", artifact: "127.0.0.3:<ephemeral>", oidc: true });

  const owner = async (method, path, body, { status, headers = {}, raw } = {}) => {
    const res = await fetch(`${base}/api/v1${path}`, { method, body: raw ?? (body && JSON.stringify(body)),
      headers: { Authorization: `Bearer ${ownerToken}`, ...(body ? { "Content-Type": "application/json" } : {}), ...headers } });
    if (status) check(res.status === status, `${method} ${path.replace(/[A-Za-z0-9_-]{20,}/g, "<id>")} → ${res.status}`);
    return res.status === 204 ? null : res.json();
  };

  // 2. Synthetic data: five ~240 KiB documents (doc 0 later gets r2), a private note and a client.
  await owner("POST", "/projects", { slug: PROJECT, name: "Tide archive" }, { status: 201 });
  const docs = [];
  for (let i = 0; i < 5; i++) {
    const body = `## Part ${i}\n\n` + `station ${i} reading within tolerance\n`.repeat((240 << 10) / 36);
    docs.push(await owner("POST", `/projects/${PROJECT}/objects`, { type: "document", title: `Station log ${i}`, body }, { status: 201 }));
  }
  const r1Digest = sha256(docs[0].body);
  await owner("POST", `/projects/${PROJECT}/objects/${docs[0].id}/revisions`, { expected_revision: 1, title: "Station log 0", body: "rewritten after export selection" }, { status: 201 });
  const note = await owner("POST", `/projects/${PROJECT}/objects`, NOTE, { status: 201 });
  const { client, token: clientToken } = await owner("POST", "/clients", { name: "Archive agent", access: "projects" }, { status: 201 });
  secret(clientToken);
  record("data", { documents: docs.length, doc0_revisions: 2, private_note: true, client: "Archive agent", access: "projects" });

  // 3. Real OIDC owner sign-in in the browser; the session cookie is host-only on the app host.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  await ctx.route((u) => !loopback(u.href), (r) => (blocked.push(r.request().url()), r.abort()));
  ctx.on("page", (p) => {
    p.on("pageerror", (e) => pageErrors.push(e.message));
    p.on("console", (m) => /Content.Security.Policy|sandbox|blocked/i.test(m.text()) && pageErrors.push(m.text()));
  });
  const app = await ctx.newPage();
  await app.goto(base);
  await app.getByRole("link", { name: "Sign in with SSO" }).click();
  const liveStatus = app.locator("header .live [aria-live]");
  await liveStatus.filter({ hasText: /^Live$/ }).waitFor({ state: "attached" });
  // Home first, then the project from its list.
  await app.getByRole("region", { name: "Spaces" }).getByRole("link", { name: /^Tide archive \d/ }).click();
  await app.getByRole("heading", { level: 1, name: "Tide archive" }).waitFor();
  await app.getByRole("banner").getByRole("button", { name: "Settings", exact: true }).click();
  await app.getByRole("navigation", { name: "Settings sections" }).getByRole("button", { name: "Account", exact: true }).click();
  await app.getByText("Signed in as Owner until").waitFor();
  await app.getByRole("button", { name: /^Project:/ }).click();
  await app.getByRole("list", { name: "Projects" }).getByRole("button", { name: /^Tide archive/ }).click();
  await app.getByRole("heading", { level: 1, name: "Tide archive" }).waitFor();
  const cookies = (await ctx.cookies()).filter((c) => c.name.startsWith("cellar_"));
  const sess = cookies.find((c) => c.name === "cellar_session");
  check(cookies.length === 1 && sess && sess.httpOnly && sess.sameSite === "Strict" && sess.domain === APP_HOST, `cookies ${cookies.map((c) => c.name)}`);
  secret(sess.value);
  const forArtifactHost = await ctx.cookies(art);
  check(forArtifactHost.length === 0, "no cookie applies to the artifact origin");
  record("owner-session", { cookie: sess.name, host_only: sess.domain === APP_HOST, httpOnly: true, sameSite: sess.sameSite, cookies_for_artifact_origin: 0 });

  // 4. Active-looking text: every element would hit the app origin if it ever became live.
  const ACTIVE = [`<script>document.title="pwned";fetch("${base}/api/v1/me")</script>`, `<img src="${base}/health" onerror="document.title='img'">`,
    `<iframe src="${base}/"></iframe>`, `<link rel="stylesheet" href="${base}/x.css">`, `<meta http-equiv="refresh" content="0;url=${base}/">`,
    `<a href="javascript:alert(1)">link</a>`, `<svg onload="fetch('${base}/api/v1/auth')"></svg>`, `</pre><form action="${base}/api/v1/projects" method="post"><button>go</button></form>`].join("\n") + "\n";
  const upload = await owner("POST", `/projects/${PROJECT}/artifacts?filename=field-notes.html`, null,
    { status: 201, raw: ACTIVE, headers: { "Content-Type": "text/html", "Idempotency-Key": "e2e-active-1" } });
  check(upload.revision === 1 && upload.digest === sha256(ACTIVE) && upload.size === Buffer.byteLength(ACTIVE), "active text stored byte for byte");

  // The owner's page asks for a preview grant with its cookie only, as a same-origin request.
  const grantRes = app.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith("/grants"));
  const grant = await app.evaluate(async (path) => {
    const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "preview", revision: 1 }) });
    return { status: r.status, body: await r.json() };
  }, `/api/v1/projects/${PROJECT}/artifacts/${upload.id}/grants`);
  const grantHeaders = await (await grantRes).request().allHeaders();
  check(grant.status === 201 && grant.body.mode === "preview" && grant.body.revision === 1, `preview grant ${grant.status}`);
  check(!("authorization" in grantHeaders) && /cellar_session=/.test(grantHeaders.cookie ?? ""), "grant issued from the cookie session");
  const previewURL = secret(grant.body.url);
  check(previewURL.startsWith(`${art}/g/`), "grant points at the artifact origin");
  const ttl = Math.round((Date.parse(grant.body.expires_at) - Date.now()) / 1000);
  check(ttl > 240 && ttl <= 300, `grant lifetime ${ttl}s`);

  // 5. Open the preview in the same signed-in browser and watch every request it makes.
  const reqs = [];
  const P = await ctx.newPage();
  P.on("request", (r) => reqs.push(r));
  const nav = await P.goto(previewURL);
  await P.waitForTimeout(1500); // room for a refresh, image, frame or script fetch to show up
  const sent = await reqs[0].allHeaders();
  const h = nav.headers();
  check(reqs.length === 1 && reqs[0].url() === previewURL && !("cookie" in sent) && !("authorization" in sent), `preview requests ${reqs.length}`);
  check(nav.status() === 200 && h["content-type"] === "text/html; charset=utf-8" && /(^|; )sandbox$/.test(h["content-security-policy"]) &&
    /default-src 'none'/.test(h["content-security-policy"]) && h["x-content-type-options"] === "nosniff" && h["x-frame-options"] === "DENY" &&
    h["referrer-policy"] === "no-referrer" && h["cache-control"] === "no-store" && h["cross-origin-resource-policy"] === "same-origin" &&
    !("access-control-allow-origin" in h) && !("set-cookie" in h), `preview headers ${JSON.stringify(h)}`);
  const html = await nav.text();
  check(html.includes("&lt;script&gt;") && !html.includes("<script") && !html.includes("<img") && !html.includes("<iframe"), "payload escaped in the page source");
  check(P.url() === previewURL && (await P.title()) === "field-notes.html", "no refresh or title change");
  check((await P.locator("pre").textContent()) === ACTIVE, "payload shown verbatim as text");
  check((await P.locator("script, img, iframe, link[rel=stylesheet], meta[http-equiv], svg, form, a").count()) === 0, "no live elements");
  await P.close();
  record("preview", { requests: reqs.length, cookie_sent: false, authorization_sent: false, status: nav.status(), csp_sandbox: true, default_src_none: true,
    nosniff: true, frame_deny: true, live_elements: 0, rendered_verbatim: true, subrequests: 0, grant_ttl_s_at_most: 300 });

  // 6. The application session is untouched.
  const me = await app.evaluate(async () => (await fetch("/api/v1/me")).status);
  check(me === 200 && (await liveStatus.textContent()) === "Live", `app after preview ${me}`);
  check((await ctx.cookies()).some((c) => c.name === "cellar_session" && c.value === sess.value), "session cookie kept");
  record("app-after-preview", { me_status: me, live: true, session_cookie_kept: true });

  // 6b. The owner's own workflow in the UI: upload a file and a second revision through the visible buttons, then get
  // each revision back through links on the artifact listener, and see the active HTML rendered statically, isolated.
  const shots = process.env.CELLAR_E2E_SCREENSHOTS;
  if (shots) mkdirSync(shots, { recursive: true });
  const shot = async (name) => shots && (await app.waitForTimeout(400), await app.screenshot({ path: `${shots}/${name}.png`, fullPage: true }));
  const appReqs = [];
  ctx.on("request", (r) => appReqs.push(r.url()));
  const LOG = ["berth 14 tide log r1\n", "berth 14 tide log r2, corrected\n"];
  const pick = async (button, body) => {
    const [chooser] = await Promise.all([app.waitForEvent("filechooser"), app.getByRole("button", { name: button }).click()]);
    await chooser.setFiles({ name: "berth-log.txt", mimeType: "text/plain", buffer: Buffer.from(body) });
  };
  await app.getByRole("navigation", { name: "Project sections" }).getByRole("button", { name: "Artifacts", exact: true }).click();
  await app.locator(".project button.doc-title:visible", { hasText: "field-notes.html" }).waitFor();
  await pick("Upload file", LOG[0]);
  await app.getByText("Uploaded berth-log.txt as r1.").waitFor();
  await app.getByRole("button", { name: "Open", exact: true }).click();
  await app.getByRole("heading", { level: 1, name: "berth-log.txt" }).waitFor();
  const r1Source = app.getByRole("region", { name: "Preview of r1" }).getByLabel("Source");
  await r1Source.waitFor();
  check((await r1Source.innerText()).trim() === LOG[0].trim(), `r1 preview ${await r1Source.innerText()}`);
  await pick("Upload new revision", LOG[1]);
  await app.getByText("Uploaded berth-log.txt as r2.").waitFor();
  const revList = app.getByRole("list", { name: "Revisions of this artifact" });
  await revList.getByRole("button", { name: "Show r2" }).waitFor();
  check((await app.locator(".entry .meta").first().innerText()).includes("r2 of r2") && (await revList.getByRole("listitem").count()) === 2, "r2 is current");
  await app.getByRole("region", { name: "Preview of r2" }).getByText("corrected").waitFor();
  await revList.getByRole("button", { name: "Show r1" }).click();
  await app.getByText("A newer revision exists.").waitFor();
  check(/\/artifacts\/artifact\/[\w-]+\/r1$/.test(new URL(app.url()).pathname), `r1 address ${app.url()}`);
  await app.getByText("Temporary links").click();
  const linkFor = async (button) => {
    await app.getByRole("button", { name: button }).click();
    const url = secret(await app.locator("#grant-url").inputValue());
    check(url.startsWith(`${art}/g/`), `${button} points at the artifact listener`);
    return url;
  };
  const r1Link = await linkFor("Download link");
  const r1Bytes = Buffer.from(await (await fetch(r1Link)).arrayBuffer()).toString();
  const r1Preview = await fetch(await linkFor("Preview link"));
  const r1PreviewText = await r1Preview.text();
  check(r1Bytes === LOG[0] && r1Preview.status === 200 && r1PreviewText.includes("berth 14 tide log r1") && !r1PreviewText.includes("corrected"), "links serve the pinned r1");
  await app.getByRole("button", { name: "View current revision" }).click();
  await app.getByRole("region", { name: "Preview of r2" }).waitFor();
  const [saved] = await Promise.all([app.waitForEvent("download"), app.getByRole("button", { name: "Download", exact: true }).click()]);
  const dlPath = `${work}/download-r2.txt`;
  await saved.saveAs(dlPath);
  check(readFileSync(dlPath, "utf8") === LOG[1] && new URL(saved.url()).origin === art && app.url().startsWith(base), "Download fetches r2 from the artifact listener");
  secret(saved.url());
  await app.getByText("Download of r2 started.").waitFor();
  await shot("desktop-artifact-detail");
  const uploaded = (await owner("GET", `/projects/${PROJECT}/artifacts`)).artifacts.find((a) => a.filename === "berth-log.txt");
  check(uploaded?.revision === 2, "stored as one artifact with two revisions");
  record("ui-upload", { revisions: 2, via: "file chooser", r1_link: { host: "artifact listener", bytes_match: true }, r1_preview: r1Preview.status, r2_download: { bytes_match: true, page_stayed: true } });

  // The active HTML from step 4, rendered statically: a scriptless sandboxed frame with nothing that loads.
  await app.getByRole("button", { name: "Artifacts", exact: true }).click(); // Back, named after the section
  await app.locator(".project button.doc-title:visible", { hasText: "field-notes.html" }).click();
  await app.getByRole("heading", { level: 1, name: "field-notes.html" }).waitFor();
  const titleBefore = await app.title();
  const reqMark = appReqs.length;
  await app.getByRole("button", { name: "Rendered (static)" }).click();
  const frameEl = app.locator('iframe[title="Rendered HTML (static)"]');
  await frameEl.waitFor();
  await app.waitForTimeout(1500); // room for any script, image, style, frame or refresh to fire
  check((await frameEl.getAttribute("sandbox")) === "" && (await frameEl.getAttribute("referrerpolicy")) === "no-referrer", "frame sandboxed without allowances");
  const inner = await (await frameEl.elementHandle()).contentFrame();
  const live = await inner.locator("script, iframe, link, meta[http-equiv=refresh], form, button, svg, img, a[href], [onerror], [onload]").count();
  const innerText = await inner.locator("body").innerText();
  // The link keeps its text without its URL; the form goes with its button.
  check(live === 0 && innerText.includes("link") && !innerText.includes("go"), `static frame: ${live} live elements, text ${JSON.stringify(innerText).slice(0, 120)}`);
  check(appReqs.length === reqMark && (await app.title()) === titleBefore, `rendering made requests ${appReqs.slice(reqMark).map((u) => new URL(u).pathname)}`);
  await shot("desktop-artifact-html-static");
  record("ui-static-html", { sandbox: "", live_elements: 0, requests_while_rendering: 0, title_unchanged: true });

  // 7. MCP: export pinned revisions above 1 MiB, get back only a reference, then redeem an exact grant.
  clientSDK = new Client({ name: "cellar-e2e", version: "1.0.0" });
  await clientSDK.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`), { requestInit: { headers: { Authorization: `Bearer ${clientToken}` } } }));
  const mcp = {
    async call(name, args) {
      const r = await clientSDK.callTool({ name: "execute", arguments: { name, arguments: args } });
      seen.push(r.content[0].text);
      return { isError: !!r.isError, text: r.content[0].text };
    },
    async ok(name, args) {
      const r = await this.call(name, args);
      check(!r.isError, `${name}: ${redact(r.text).slice(0, 200)}`);
      return JSON.parse(r.text);
    },
  };
  const picks = docs.map((d) => ({ object_id: d.id, revision: 1 }));
  const exportArgs = { project: PROJECT, objects: picks, idempotency_key: "e2e-export-1" };
  const first = await mcp.call("artifacts.export", exportArgs);
  check(!first.isError, `export ${first.text.slice(0, 120)}`);
  const ref = JSON.parse(first.text);
  check(ref.size > 1 << 20 && /^[0-9a-f]{64}$/.test(ref.digest) && ref.revision === 1 && ref.objects === 5 && ref.media_type === "application/json", "export reference");
  check(first.text.length < 1024 && !first.text.includes("http") && !first.text.includes("station"), `reference only, ${first.text.length} bytes`);
  const again = await mcp.call("artifacts.export", exportArgs);
  check(again.text === first.text, "idempotent retry returns the same reference");
  const noteExport = await mcp.call("artifacts.export", { project: PROJECT, objects: [{ object_id: note.id, revision: 1 }], idempotency_key: "e2e-note" });
  check(noteExport.isError && /^not_found/.test(noteExport.text), "private note refused");
  record("mcp-export", { size: ref.size, over_1MiB: true, digest: ref.digest, revision: ref.revision, objects: ref.objects, response_bytes: first.text.length, retry_same: true, note_export: "not_found" });

  const g1 = await mcp.ok("artifacts.grant", { project: PROJECT, artifact_id: ref.artifact_id, revision: ref.revision, mode: "download" });
  const dlURL = secret(g1.url);
  check(dlURL.startsWith(`${art}/g/`) && g1.revision === 1 && g1.mode === "download", "download grant");
  const dl = await fetch(dlURL);
  const bytes = Buffer.from(await dl.arrayBuffer());
  check(dl.status === 200 && dl.headers.get("content-type") === "application/octet-stream" && /^attachment; filename=/.test(dl.headers.get("content-disposition")), `download ${dl.status}`);
  check(bytes.length === ref.size && sha256(bytes) === ref.digest, "download matches size and digest");
  const exp = JSON.parse(bytes);
  check(exp.objects.length === 5 && exp.objects.every((o, i) => o.object_id === docs[i].id && o.revision === 1) && sha256(exp.objects[0].body) === r1Digest, "export pins r1 although doc 0 is at r2");
  const text = bytes.toString();
  check(!PRIVATE.some((p) => text.includes(p)) && !text.includes(note.id), "no private note in the export");
  record("mcp-download", { status: dl.status, size_match: true, digest_match: true, pinned_doc0_revision: 1, doc0_current_revision: 2, private_content: 0 });

  // A newer artifact revision does not move a pinned grant.
  const r2 = await owner("POST", `/projects/${PROJECT}/artifacts/${ref.artifact_id}/revisions?expected_revision=1&filename=objects-export.json`, null,
    { status: 201, raw: '{"replaced":true}\n', headers: { "Content-Type": "application/json", "Idempotency-Key": "e2e-export-r2" } });
  check(r2.revision === 2 && r2.digest !== ref.digest, "artifact r2 written");
  const g1b = await mcp.ok("artifacts.grant", { project: PROJECT, artifact_id: ref.artifact_id, revision: 1, mode: "download" });
  const again1 = Buffer.from(await (await fetch(secret(g1b.url))).arrayBuffer());
  const g2 = await mcp.ok("artifacts.grant", { project: PROJECT, artifact_id: ref.artifact_id, revision: 2, mode: "download" });
  const got2 = Buffer.from(await (await fetch(secret(g2.url))).arrayBuffer());
  check(sha256(again1) === ref.digest && sha256(got2) === r2.digest, "each grant serves its exact revision");
  const stillOld = await fetch(dlURL, { method: "HEAD" });
  check(stillOld.status === 200 && Number(stillOld.headers.get("content-length")) === ref.size, "first link still pinned to r1");
  record("pinning", { r1_digest_match: true, r2_digest_match: true, first_link_size_after_r2: ref.size });

  // 7b. Lasting pages: a private one asks to sign in, takes over the owner's session and returns to it; its scripts run
  // in an opaque origin. Sharing it by link opens it to anyone, and the front page leads to the panel, which lists everything to the owner.
  const PAGE = `<!doctype html><title>Tide</title><p id="o"></p><script>let c;try{c=document.cookie}catch{c="blocked"}document.getElementById("o").textContent=self.origin+" "+c</script>`;
  const px = await owner("POST", `/projects/${PROJECT}/artifacts?filename=tide.html`, null, { status: 201, raw: PAGE, headers: { "Content-Type": "text/html", "Idempotency-Key": "e2e-page" } });
  const pagePath = `/projects/${PROJECT}/artifacts/${px.id}/page`;
  const pageURL = (await owner("GET", pagePath)).url;
  check(/^\/d\/[A-Za-z0-9]{12}$/.test(new URL(pageURL).pathname) && (await fetch(pageURL)).status === 404, "private page hidden from visitors");
  const viewer = await app.context().newPage();
  await viewer.goto(pageURL);
  await viewer.getByRole("link", { name: "Sign in to open it" }).click();
  await viewer.getByText("null blocked").waitFor();
  check(viewer.url() === pageURL, `returned to ${viewer.url()}`);
  await owner("PUT", pagePath, { visibility: "unlisted", title: "Tide table", description: "" });
  check((await fetch(pageURL)).status === 200, "a shared page opens for anyone with the link");
  const front = await fetch(`${art}/`, { redirect: "manual" });
  check(front.status === 303 && front.headers.get("location") === `${base}/artifacts`, `front page ${front.status} ${front.headers.get("location")}`);
  await viewer.goto(`${art}/`);
  await viewer.getByRole("heading", { level: 1, name: "Artifacts" }).waitFor();
  await viewer.getByRole("listitem").filter({ hasText: "Tide table" }).filter({ hasText: "Shared" }).waitFor();
  await viewer.close();
  record("pages", { path: "/d/<key>", origin_inside: "null", sign_in_returns_to_page: true, front_page: "303 to the panel" });

  // 7c. An agent publishes a file over MCP: the content goes through the link with the command given, not the model.
  await owner("POST", "/projects", { slug: "short-lived", name: "Short lived" }, { status: 201 });
  const report = `<!doctype html><title>Report</title>${"<p>reading</p>".repeat(100_000)}`;
  writeFileSync(`${work}/report.html`, report);
  const link = await mcp.ok("artifacts.upload", { project: "short-lived", filename: "report.html", visibility: "unlisted" });
  secret(new URL(link.url).pathname.split("/").pop());
  const filed = JSON.parse(execFileSync("sh", ["-c", link.command.replace("FILE", `'${work}/report.html'`)]).toString());
  const shown = await fetch(filed.page.url);
  check(filed.revision === 1 && shown.status === 200 && (await shown.text()) === report, "the uploaded file opens at its page");
  record("mcp-upload", { size: filed.size, over_1MiB: filed.size > 1 << 20, page: shown.status });

  // The owner deletes one artifact from its view: its page and its open links end.
  const spare = await mcp.ok("artifacts.write", { project: "short-lived", filename: "spare.txt", content: "spare", visibility: "unlisted" });
  const spareLink = secret((await mcp.ok("artifacts.grant", { project: "short-lived", artifact_id: spare.artifact_id, revision: 1, mode: "download" })).url);
  check((await fetch(spareLink)).status === 200, "link before the deletion");
  await app.goto("about:blank"); // load the page anew: an open one learns of the new project a moment later
  await app.goto(`${base}/p/short-lived/artifacts/artifact/${spare.artifact_id}`);
  await app.getByRole("heading", { level: 1, name: "spare.txt" }).waitFor();
  await app.getByRole("button", { name: "Delete artifact…" }).click();
  await app.getByRole("alertdialog", { name: "Move spare.txt to the trash?" }).scrollIntoViewIfNeeded();
  await app.waitForTimeout(400); // the panel's entrance
  await app.screenshot({ path: `${work}/delete.png` });
  await app.getByRole("button", { name: "Move to trash", exact: true }).click();
  await app.getByText("Moved spare.txt to the trash.").waitFor();
  check((await fetch(spare.page.url)).status === 404 && (await fetch(spareLink)).status === 404 && (await fetch(filed.page.url)).status === 200, "only the deleted artifact is gone");
  record("artifact-deleted", { page_after: 404, link_after: 404 });

  // It is in the activity, whose Undo brings it back at the same address.
  await app.getByRole("button", { name: "Activity", exact: true }).click();
  await app.getByRole("button", { name: "Undo: deleted spare.txt" }).waitFor();
  await app.screenshot({ path: `${work}/activity-log.png` });
  await app.getByRole("button", { name: "Undo: deleted spare.txt" }).click();
  await app.getByText("Undone: deleted spare.txt.").waitFor();
  check((await fetch(spare.page.url)).status === 200, "the restored artifact is at its address");
  record("artifact-restored", { page_after: 200 });

  // 7d. The owner deletes that project in Settings, and its page is gone.
  await app.goto(`${base}/settings/data`);
  await app.getByRole("button", { name: "Delete Short lived…" }).click();
  await app.screenshot({ path: `${work}/projects.png` });
  await app.getByRole("button", { name: "Move to trash" }).click();
  await app.getByText("Moved Short lived to the trash.").waitFor();
  check((await fetch(filed.page.url)).status === 404 && (await owner("GET", "/projects")).projects.length === 1, "the project and its page are gone");
  record("project-deleted", { page_after: 404 });

  // Everything the workspace holds comes down as one ZIP of readable files.
  const [zip] = await Promise.all([app.waitForEvent("download"), app.getByRole("link", { name: "Download ZIP" }).click()]);
  const zipBytes = readFileSync(await zip.path());
  check(/^cellar-.*\.zip$/.test(zip.suggestedFilename()) && zipBytes.subarray(0, 2).toString() === "PK" && zipBytes.includes(`projects/${PROJECT}/artifacts/`) && !zipBytes.includes("projects/short-lived/"), `download ${zip.suggestedFilename()}`);
  record("data-downloaded", { bytes: zipBytes.length });

  // 7e. The trash gives it back whole; then it is deleted for good.
  const settings = app.getByRole("navigation", { name: "Settings sections" });
  await settings.getByRole("button", { name: "Trash", exact: true }).click();
  await app.getByRole("button", { name: "Restore Short lived" }).click();
  await app.getByText("Restored Short lived.").waitFor();
  check((await fetch(filed.page.url)).status === 200 && (await fetch(spare.page.url)).status === 200, "the restored project's pages open");
  await owner("DELETE", "/projects/short-lived", null, { status: 204 });
  await app.getByRole("button", { name: "Delete Short lived for good…" }).click();
  await app.getByRole("alertdialog").getByRole("textbox").fill("short-lived");
  await app.screenshot({ path: `${work}/trash.png` });
  await app.getByRole("button", { name: "Delete for good", exact: true }).click();
  await app.getByText("Deleted Short lived for good.").waitFor();
  check((await owner("GET", "/trash")).items.length === 0, "the trash is empty");
  record("project-purged", { restored_first: true });

  // 8. The artifact listener serves artifacts only: application routes, with or without credentials, are 404.
  const probes = [["GET", "/health", {}], ["GET", "/api/v1/auth", {}], ["GET", "/api/v1/me", { Authorization: `Bearer ${ownerToken}` }],
    ["GET", `/api/v1/projects/${PROJECT}/artifacts/${ref.artifact_id}`, { Authorization: `Bearer ${ownerToken}` }], ["GET", "/auth/oidc/login", {}],
    ["GET", "/api/v1/live", {}], ["POST", "/mcp", { Authorization: `Bearer ${clientToken}`, "Content-Type": "application/json" }],
    ["GET", "/assets/", {}], ["GET", "/g/", {}], ["GET", `/g/${"A".repeat(43)}`, {}]];
  const statuses = {};
  for (const [method, path, headers] of probes) {
    const r = await fetch(`${art}${path}`, { method, headers, redirect: "manual", body: method === "POST" ? "{}" : undefined });
    const key = `${method} ${path.replace(/[A-Za-z0-9_-]{20,}/g, "<id>")}`;
    statuses[key] = r.status;
    check(r.status === 404 && !r.headers.get("set-cookie") && !r.headers.get("access-control-allow-origin"), `${key} → ${r.status}`);
  }
  const appHasGrant = await fetch(`${base}/api/v1/me`, { headers: { Authorization: `Bearer ${ownerToken}` } });
  check(appHasGrant.status === 200, "app routes still live on the app origin");
  record("artifact-listener-routes", { statuses });

  // 9. A read-only client still downloads; revoking it ends its outstanding link and its session.
  await owner("PUT", `/clients/${client.id}/access`, { access: "read" }, { status: 204 });
  const last = await mcp.ok("artifacts.grant", { project: PROJECT, artifact_id: ref.artifact_id, revision: 1, mode: "download" });
  const lastLink = secret(last.url);
  check((await fetch(lastLink, { method: "HEAD" })).status === 200, "a read-only client downloads");
  await owner("DELETE", `/clients/${client.id}`, null, { status: 204 });
  const afterRevoke = (await fetch(lastLink)).status;
  let call;
  try {
    call = await mcp.call("artifacts.grant", { project: PROJECT, artifact_id: ref.artifact_id, revision: 1, mode: "download" });
  } catch (e) {
    call = { thrown: true };
  }
  check(afterRevoke === 404 && (call.thrown || call.isError), `after revocation ${afterRevoke}`);
  // The owner's own preview grant is unaffected by the client's revocation.
  const ownerLink = await fetch(previewURL, { method: "HEAD" });
  check(ownerLink.status === 200, "owner preview link still valid");
  record("revocation", { read_only_client_downloads: true, link_after_client_revoked: afterRevoke, mcp_after_revoke: "refused", owner_link: ownerLink.status });

  // 10. Privacy and hygiene.
  check(!seen.some((t) => PRIVATE.some((p) => t.includes(p))), "private note text in an MCP response");
  check(blocked.length === 0, `non-loopback requests ${blocked.length}`);
  check(pageErrors.length === 0, `page errors ${redact(pageErrors.join(" | "))}`);
  const logText = serverLog.join("\n");
  check(!secrets.some((s) => s && logText.includes(s)) && !logText.includes("/g/"), "a secret or grant path reached the server log");
  record("network-and-errors", { mcp_responses: seen.length, private_found: 0, non_loopback_requests: 0, page_errors: 0, secrets_or_grant_paths_in_server_log: 0 });
  record("result", { status: "pass" });
} catch (e) {
  failed = true;
  console.error(redact(e.stack ?? e));
  console.error(redact(serverLog.slice(-20).join("\n")));
} finally {
  await clientSDK?.close().catch(() => {});
  await browser?.close().catch(() => {});
  await idp?.close().catch(() => {});
  await stopServer().catch(() => {});
}
process.exit(failed ? 1 : 0);
