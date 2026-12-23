// Optional semantic search trial. Start it with `run.sh semantic`.
// Real `cellar serve` on 127.0.0.1 with two profiles the owner adds, pointing at synthetic loopback providers (embedders.mjs):
// native Gemini on 127.0.0.4 and OpenAI-compatible on 127.0.0.5, with fake keys. A headless Chromium owner tests,
// activates, switches and disables profiles in the UI; REST and a real MCP TypeScript SDK client check retrieval. The
// server is killed mid-indexing, restarted, given a new key while active, and restarted after disabling.
// Prints one JSON evidence line per check and exits non-zero at the first failed check. Keys, tokens and private text
// stay in memory and are redacted from any output; ports print as <ephemeral>.
import { spawn, execFileSync } from "node:child_process";
import { createInterface } from "node:readline";
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { lookup } from "node:dns/promises";
import { chromium } from "playwright-core";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { freePort, rnd } from "./idp.mjs";
import { startEmbedder, WRONG_KEY } from "./embedders.mjs";

const work = process.argv[2];
const bin = `${work}/cellar`;
const data = `${work}/data`;
const APP_HOST = "127.0.0.1";
const GEMINI_HOST = "127.0.0.4";
const OPENAI_HOST = "127.0.0.5";
const SAMPLE = "Cellar semantic search connection test.";
const GEMINI_MODEL = "gemini-embedding-2";
const OPENAI_MODEL = "synthetic-embed-small";

const A = { slug: "pier-survey", name: "Pier survey" };
const B = { slug: "dock-ledger", name: "Dock ledger" };
const PIER = { type: "document", title: "North pier pilings inspection", body: "## Observations\n\nDense barnacle encrustation covers pilings 4 to 9 below the waterline.\n" };
const DOCS = [
  PIER,
  { type: "document", title: "Crane rail survey", body: "## Observations\n\nThe crane rails show surface rust and oxidation near the east bollards.\n" },
  { type: "document", title: "Gauge calibration", body: "## Method\n\nThe tide gauge was calibrated against the benchmark.\n" },
  { type: "document", title: "Lighting log", body: "Lamp posts 1 to 12 checked; two bulbs replaced.\n" },
  { type: "document", title: "Fender inventory", body: "Rubber fenders counted on berths A and B.\n" },
];
const NOTE = { type: "note", title: "Private: diver roster", body: "Barnacle crew lead QUILL-7731-PRIVATE is Orla Penhallow" };
const B_DOC = { type: "document", title: "Dock B scraping", body: "Barnacle scraping for dock B, ref HARBOR-B-ONLY-5520" };
const PRIVATE = ["QUILL-7731-PRIVATE", "Orla Penhallow", "diver roster"];
// No object contains any of these words, so full-text search alone finds nothing; the barnacle passages match in meaning.
const MEANING = "marine organisms fouling";
const WORDS = "waterline";

const secrets = [];
const secret = (v) => (secrets.push(v), v);
const GEMINI_KEY = secret(`fake-gemini-${rnd()}`);
const OPENAI_KEY = secret(`fake-openai-${rnd()}`);
const redact = (s) => secrets.reduce((t, x) => t.split(x).join("[redacted]"), String(s)).replace(/(127\.0\.0\.\d):\d+/g, "$1:<ephemeral>");
const record = (step, observed = {}) => console.log(redact(JSON.stringify({ step, ...observed })));
function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${what}`);
}
// Fail with a diagnostic if a regression prevents the expected request from arriving.
async function waitForRequest(request, what) {
  let timer;
  try {
    return await Promise.race([request, new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error(`timed out waiting for ${what}`)), 10_000);
    })]);
  } finally {
    clearTimeout(timer);
  }
}

// Indexer progress has no push channel: poll the owner's status endpoint for a condition, never a fixed pause.
async function until(what, f, ms = 20_000) {
  const end = Date.now() + ms;
  for (;;) {
    const v = await f();
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 25));
  }
}

const loopback = (u) => new URL(u).hostname === APP_HOST;
const blocked = [];
const pageErrors = [];
const serverLog = [];
const seen = []; // every MCP response text
let server, browser, gem, oai, mcp, base, appPort;

async function startServer() {
  // Only what the server needs: no OIDC, artifact or other CELLAR_* variables from the caller's environment.
  const env = { PATH: process.env.PATH, HOME: process.env.HOME };
  server = spawn(bin, ["serve", "-addr", `${APP_HOST}:${appPort}`, "-data", data], { env, stdio: ["ignore", "ignore", "pipe"] });
  const lines = createInterface({ input: server.stderr });
  await new Promise((resolve, reject) => {
    server.once("exit", (c) => reject(new Error(`server exited ${c}`)));
    setTimeout(() => reject(new Error("server did not report its address within 10 s")), 10_000).unref();
    lines.on("line", (l) => {
      serverLog.push(l);
      if (l.includes(`cellar listening`) && l.includes(`addr=${APP_HOST}:${appPort}`)) resolve();
    });
  });
  server.removeAllListeners("exit");
}

async function stopServer(signal = "SIGTERM") {
  if (!server || server.exitCode !== null || server.signalCode !== null) return;
  const exited = new Promise((r) => server.once("exit", r));
  server.kill(signal);
  await exited;
}

async function mcpConnect(token) {
  await mcp?.close().catch(() => {});
  const c = new Client({ name: "cellar-e2e", version: "1.0.0" });
  await c.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`), { requestInit: { headers: { Authorization: `Bearer ${token}` } } }));
  mcp = {
    async call(name, args) {
      const r = await c.callTool({ name, arguments: args });
      seen.push(r.content[0].text);
      return { isError: !!r.isError, text: r.content[0].text };
    },
    async ok(name, args) {
      const r = await this.call(name, args);
      check(!r.isError, `${name}: ${redact(r.text).slice(0, 200)}`);
      return JSON.parse(r.text);
    },
    close: () => c.close(),
  };
}

let failed = false;
try {
  const ownerToken = secret(execFileSync(bin, ["bootstrap", "-data", data], { stdio: ["ignore", "pipe", "ignore"] }).toString().trim());
  const pw = createRequire(import.meta.url)("playwright-core/package.json").version;
  const sdk = JSON.parse(readFileSync(new URL("node_modules/@modelcontextprotocol/sdk/package.json", import.meta.url))).version;
  browser = await chromium.launch({ headless: true, args: [`--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE ${APP_HOST}`] });
  // run.sh starts this trial in a private network namespace when it can: only loopback exists, so nothing can leave.
  const netns = process.env.CELLAR_E2E_NETNS === "1";
  let external = "not probed (no private namespace)";
  if (netns) external = await lookup("example.com").then(() => "resolved", (e) => `unreachable (${e.code})`);
  check(!netns || external !== "resolved", "a public name resolved inside the private network namespace");
  record("versions", { playwright_core: pw, chromium: browser.version(), mcp_sdk: sdk, node: process.version, network_namespace: netns, external_dns: external });

  // 1. Two synthetic providers. The server starts knowing neither.
  gem = await startEmbedder({ kind: "gemini", host: GEMINI_HOST, key: GEMINI_KEY, models: { [GEMINI_MODEL]: 768 } });
  oai = await startEmbedder({ kind: "openai", host: OPENAI_HOST, key: OPENAI_KEY, models: { [OPENAI_MODEL]: 256 } });
  appPort = await freePort(APP_HOST);
  base = `http://${APP_HOST}:${appPort}`;
  await startServer();
  check(gem.requests.length === 0 && oai.requests.length === 0, "startup contacted a provider");
  record("providers", { gemini: gem.base, openai_compatible: oai.base, requests_at_startup: 0 });

  const owner = async (method, path, body, status) => {
    const res = await fetch(`${base}/api/v1${path}`, { method, body: body && JSON.stringify(body),
      headers: { Authorization: `Bearer ${ownerToken}`, ...(body ? { "Content-Type": "application/json" } : {}) } });
    if (status) check(res.status === status, `${method} ${path} → ${res.status}`);
    return res.status === 204 ? null : res.json();
  };
  const status = () => owner("GET", "/semantic", null, 200);
  const search = (q, slug = A.slug) => owner("GET", `/projects/${slug}/search?q=${encodeURIComponent(q)}&limit=10`, null, 200);
  const context = (task, slug = A.slug) => owner("GET", `/projects/${slug}/context?task=${encodeURIComponent(task)}&max_tokens=4000`, null, 200);
  const idle = (what) => until(what, async () => { const s = await status(); return s.indexer?.idle && s.indexer.passes >= 1 && s; });
  const providerTexts = () => [...gem.requests, ...oai.requests].flatMap((r) => r.texts);

  // 2. Synthetic data: project A with five documents and a private note, and a client.
  await owner("POST", "/projects", { slug: A.slug, name: A.name }, 201);
  const docs = [];
  for (const d of DOCS) docs.push(await owner("POST", `/projects/${A.slug}/objects`, d, 201));
  const pier = docs[0];
  const note = await owner("POST", `/projects/${A.slug}/objects`, NOTE, 201);
  const { token: clientToken } = await owner("POST", "/clients", { name: "Pier agent", access: "projects" }, 201);
  secret(clientToken);
  await mcpConnect(clientToken);
  const cite = [{ object_id: pier.id, revision: 1, section: "Observations" }];
  await mcp.ok("execute", { name: "findings.record", arguments: { project: A.slug, title: "Barnacle load on pilings 4 to 9 exceeds the design allowance", references: cite, idempotency_key: "e2e-sem-finding" } });
  await mcp.ok("execute", { name: "decisions.record", arguments: { project: A.slug, title: "Schedule piling cleaning before May", references: cite, idempotency_key: "e2e-sem-decision" } });
  await mcp.ok("execute", { name: "handoffs.record", arguments: { project: A.slug, objective: "Plan piling cleaning", progress: "Inspection and finding recorded", next_action: "Ask divers for a cleaning quote", references: cite, idempotency_key: "e2e-sem-handoff" } });
  const SHARED = DOCS.length + 3;
  record("data", { project_a_shared: SHARED, project_a_private_notes: 1, client_access: "projects" });

  // 3. Baseline: local only, the meaning query finds nothing, no provider is contacted.
  const sNone = await status();
  check(sNone.state === "disabled" && sNone.profiles.length === 0, `status without profiles ${JSON.stringify(sNone)}`);
  await owner("PUT", "/semantic/profiles/openai-small", { provider: "openai-compatible", endpoint: oai.base, model: OPENAI_MODEL, dimensions: 256, request_dimensions: true, api_key: OPENAI_KEY }, 200);
  await owner("PUT", "/semantic/profiles/gemini", { provider: "gemini", endpoint: gem.base, dimensions: 768, api_key: WRONG_KEY }, 200);
  const s0 = await status();
  check(s0.state === "disabled" && s0.profiles.map((p) => p.name).join() === "gemini,openai-small" && s0.profiles.every((p) => !p.tested), `initial status ${JSON.stringify(s0)}`);
  const g0 = s0.profiles[0], o0 = s0.profiles[1];
  check(g0.provider === "gemini" && g0.endpoint === gem.base && g0.model === GEMINI_MODEL && g0.dimensions === 768 && g0.request_dimensions && g0.preprocessing === "gemini-retrieval-prefix-v1", "gemini profile status");
  check(o0.provider === "openai-compatible" && o0.endpoint === oai.base && o0.model === OPENAI_MODEL && o0.dimensions === 256 && o0.request_dimensions && o0.preprocessing === "plain-v1", "openai profile status");
  const local0 = await search(MEANING);
  check(local0.results.length === 0 && local0.search_modes.join() === "fts5", "meaning query is not a word match");
  check((await search(WORDS)).results[0]?.object_id === pier.id, "word query matches locally");
  check(gem.requests.length + oai.requests.length === 0, "provider contacted while disabled");
  record("baseline", { state: s0.state, meaning_results: 0, search_modes: local0.search_modes, word_match: true, provider_requests: 0 });

  // 4. Owner UI: sign in, open project A, read the mode, test Gemini with the fixed sample.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  await ctx.route((u) => !loopback(u.href), (r) => (blocked.push(r.request().url()), r.abort()));
  const page = await ctx.newPage();
  page.on("pageerror", (e) => pageErrors.push(e.message));
  page.on("console", (m) => /Content.Security.Policy/i.test(m.text()) && pageErrors.push(m.text()));
  await page.goto(base);
  await page.getByLabel("Owner token").fill(ownerToken);
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.locator("header .live [aria-live]").filter({ hasText: /^Live$/ }).waitFor({ state: "attached" });
  // Project A through the project menu in the header, from Home.
  await page.getByRole("button", { name: "Choose project" }).click();
  await page.getByRole("list", { name: "Projects" }).getByRole("button").filter({ hasText: A.slug }).click();
  await page.getByRole("heading", { level: 1, name: A.name }).waitFor();
  // The header's search, asked for the text of the project. Typing alone searches every
  // project by words on this server, and never reaches a provider.
  const searchFor = async (q) => {
    await page.keyboard.press("Control+K");
    const dialog = page.getByRole("dialog", { name: "Search and commands" });
    await dialog.getByRole("combobox", { name: "Search" }).fill(q);
    const queries = () => [...gem.requests, ...oai.requests].filter((r) => r.purpose === "query").length;
    const before = queries();
    let early = 0;
    const count = (r) => r.url().includes("/projects/") && r.url().includes("/search?") && early++;
    page.on("request", count);
    await page.waitForTimeout(400);
    page.off("request", count);
    check(early === 0 && queries() === before, "typing sent a query to a provider");
    const sent = page.waitForRequest((r) => r.url().includes(`/search?q=${encodeURIComponent(q)}&limit=25`));
    await dialog.getByRole("option", { name: `Search the text for “${q}”` }).click();
    await sent;
  };
  // The mode shows over the results and opens Settings > Search; the project menu returns to the project.
  const toggle = page.getByRole("button", { name: /, Search settings$/ });
  const panel = page.getByRole("region", { name: "Semantic search" });
  const settings = async () => {
    await page.getByRole("banner").getByRole("button", { name: "Settings", exact: true }).click();
    await page.getByRole("navigation", { name: "Settings sections" }).getByRole("button", { name: "Search", exact: true }).click();
    await panel.waitFor();
  };
  const project = async () => {
    await page.getByRole("button", { name: /^(Project:|Choose project)/ }).click();
    await page.getByRole("list", { name: "Projects" }).getByRole("button").filter({ hasText: A.slug }).click();
    await page.getByRole("heading", { level: 1, name: A.name }).waitFor();
  };
  await searchFor("ladder");
  await page.getByRole("button", { name: /^Local search only/ }).waitFor();
  await toggle.click();
  await panel.waitFor();
  const card = (name) => panel.getByRole("listitem", { name });
  await panel.getByText(/Testing sends only the fixed sample “Cellar semantic search connection test\.”/).waitFor();
  check(await card("gemini").getByRole("button", { name: "Activate gemini" }).isDisabled(), "activation needs a passing test");
  check((await card("gemini").innerText()).includes(gem.base) && (await card("openai-small").innerText()).includes("256 (requested)"), "cards show destination and dimensions");
  // The owner corrects the key in the form. Saving tests it with the fixed sample.
  await card("gemini").getByRole("button", { name: "Edit gemini" }).click();
  await panel.getByLabel("API key").fill(GEMINI_KEY);
  await panel.getByRole("button", { name: "Save and test" }).click();
  await panel.getByText(/^Test passed\. Activate gemini to start sending/).waitFor();
  check((await panel.getByRole("form").count()) === 0, "the form closes after saving");
  const testReqs = gem.requests.map((r) => ({ purpose: r.purpose, texts: r.texts }));
  check(JSON.stringify(testReqs) === JSON.stringify([{ purpose: "passage", texts: [SAMPLE] }, { purpose: "query", texts: [SAMPLE] }]) && oai.requests.length === 0, `test requests ${JSON.stringify(testReqs)}`);
  check((await status()).state === "disabled", "a test does not activate");
  record("ui-test", { profile: "gemini", key_entered_in_ui: true, requests: testReqs.map((r) => r.purpose), only_fixed_sample: true, state_after_test: "disabled" });

  // 5. Activate in the UI with the 4th passage request held, then kill the server mid-indexing.
  const fourth = gem.hold((r) => r.purpose === "passage" && gem.requests.filter((x) => x.purpose === "passage" && x.texts[0] !== SAMPLE).length === 4);
  await card("gemini").getByRole("button", { name: "Activate gemini" }).click();
  await panel.getByText(/^Semantic search is on with gemini\./).waitFor();
  await project();
  const held = await waitForRequest(fourth, "fourth indexing request");
  const s1 = await status();
  check(s1.state === "active" && s1.active === "gemini" && s1.generation >= 1 && s1.indexer.stored === 3 && !s1.indexer.idle, `mid-indexing status ${JSON.stringify(s1)}`);
  const firstPassages = gem.requests.filter((r) => r.purpose === "passage" && r.texts[0] !== SAMPLE);
  const storedTexts = firstPassages.slice(0, 3).flatMap((r) => r.texts);
  await stopServer("SIGKILL");
  held.release();
  record("interrupt", { activated_in_ui: true, held_request: 4, stored_before_kill: s1.indexer.stored, signal: "SIGKILL", generation: s1.generation });

  // 6. Restart: the stored profile resumes and only unfinished objects are sent.
  const mark1 = gem.requests.length;
  await startServer();
  await mcpConnect(clientToken);
  const s2 = await idle("indexing to finish after restart");
  const resumed = gem.since(mark1);
  const resumedTexts = resumed.flatMap((r) => r.texts);
  check(s2.state === "active" && s2.active === "gemini" && s2.generation === s1.generation, `restored status ${JSON.stringify(s2)}`);
  check(s2.indexer.stored === SHARED - 3 && s2.indexer.failed === 0 && s2.indexer.skipped === 0, `resumed indexer ${JSON.stringify(s2.indexer)}`);
  check(resumed.length === SHARED - 3 && resumed.every((r) => r.purpose === "passage" && r.status === 200), `resumed requests ${resumed.length}`);
  check(!storedTexts.some((t) => resumedTexts.includes(t)) && held.request.texts.every((t) => resumedTexts.includes(t)), "stored passages were resent or the interrupted one was not");
  check(oai.requests.length === 0, "openai contacted before its activation");
  record("restart-exact-profile", { state: s2.state, active: s2.active, same_generation: true, passes: s2.indexer.passes, resumed_requests: resumed.length, stored_resent: 0, interrupted_resent: true });

  // 7. Semantic-only retrieval with citations through REST and MCP; notes stay out.
  const hit = await search(MEANING);
  check(hit.search_modes.join() === "fts5,semantic" && hit.results[0]?.object_id === pier.id && hit.results[0].revision === 1, `REST meaning search ${JSON.stringify(hit.search_modes)}`);
  check(gem.requests.at(-1).purpose === "query" && gem.requests.at(-1).texts[0] === MEANING, "query sent to gemini");
  const ids = hit.results.map((r) => r.object_id);
  check(!ids.includes(note.id), "note in semantic results");
  const cx = await context(MEANING);
  const cxText = JSON.stringify(cx);
  check(cx.search_modes.includes("semantic") && cx.documents[0]?.id === pier.id && cx.documents[0].revision === 1 && /barnacle/i.test(cx.documents[0].text ?? ""), "REST context ranks the passage");
  const cited = cx.findings[0]?.references?.[0];
  check(cited?.object_id === pier.id && cited.cited_revision === 1 && cited.section === "Observations", `context citation ${JSON.stringify(cited)}`);
  const mHit = await mcp.ok("search", { project: A.slug, query: MEANING, limit: 10 });
  check(mHit.search_modes.join() === "fts5,semantic" && mHit.results[0]?.object_id === pier.id, "MCP meaning search");
  const mCx = await mcp.ok("context", { project: A.slug, task: MEANING, max_tokens: 4000 });
  check(mCx.search_modes.includes("semantic") && mCx.documents[0]?.id === pier.id && mCx.findings[0]?.references?.[0]?.cited_revision === 1, "MCP context");
  check(![cxText, ...seen].some((t) => PRIVATE.some((p) => t.includes(p))), "private text in retrieval");
  await searchFor(MEANING);
  await page.getByText(/^Local and semantic matches via gemini: some results match in meaning/).waitFor();
  record("semantic-retrieval", { rest_search_modes: hit.search_modes, top_is_semantic_only_match: true, rest_context_modes: cx.search_modes, citation: { revision: cited.cited_revision, section: cited.section },
    mcp_search_modes: mHit.search_modes, mcp_context_modes: mCx.search_modes, ui_modes: "local and semantic", note_in_results: false });

  // 8. A project created later is covered without another opt-in, and each project's results stay its own.
  await owner("POST", "/projects", { slug: B.slug, name: B.name }, 201);
  const bDoc = await owner("POST", `/projects/${B.slug}/objects`, B_DOC, 201);
  await until("project B to be indexed", async () => { const s = await status(); return s.indexer?.idle && s.indexer.stored === SHARED - 3 + 1; }, 80_000); // the indexer looks for changes once a minute
  const bRes = await search(MEANING, B.slug);
  const mB = await mcp.ok("search", { project: B.slug, query: MEANING });
  check([bRes, mB].every((x) => x.search_modes.join() === "fts5,semantic" && x.results.length === 1 && x.results[0].object_id === bDoc.id), `project B results ${JSON.stringify(bRes)}`);
  check(!(await search(MEANING)).results.some((r) => r.object_id === bDoc.id), "project B in project A's results");
  check(!providerTexts().some((t) => PRIVATE.some((p) => t.includes(p))), "private note text sent to a provider");
  record("new-project", { indexed_without_opt_in: true, results_from_other_projects: 0, note_texts_sent: 0 });

  // 9. A slow provider and an exhausted quota fall back to local results; the category is shown, never a message.
  const slow = gem.hold((r) => r.purpose === "query" && r.texts[0] === WORDS);
  const t0 = Date.now();
  const slowRes = search(WORDS);
  const heldQuery = await waitForRequest(slow, "slow query");
  const slowOut = await slowRes;
  const waited = Date.now() - t0;
  heldQuery.release();
  check(slowOut.search_modes.join() === "fts5" && slowOut.results[0]?.object_id === pier.id && waited >= 1400 && waited < 5000, `timeout fallback after ${waited} ms`);
  gem.limit(Infinity, (r) => r.purpose === "query", 30);
  const q1 = await search(MEANING);
  const q2 = await mcp.ok("context", { project: A.slug, task: MEANING, max_tokens: 4000 });
  const q3 = await search(WORDS);
  check(q1.search_modes.join() === "fts5" && q1.results.length === 0 && q2.search_modes.join() === "fts5" && q3.results[0]?.object_id === pier.id, "quota fallback");
  check(gem.requests.slice(-3).every((r) => r.status === 429), "quota requests were not refused");
  const sq = await status();
  check(sq.last_search === "rate_limited" && !JSON.stringify(sq).includes("RESOURCE_EXHAUSTED"), `quota status ${sq.last_search}`);
  await searchFor("fouling organisms");
  await page.getByText(/^Local matches only this time: the semantic provider added nothing, failed or was too slow\./).waitFor();
  await settings();
  await panel.getByRole("button", { name: "Refresh" }).click();
  await panel.getByText("Last semantic query error: rate limited by the provider.").waitFor();
  gem.unlimit();
  record("fallback", { timeout_ms: waited, timeout_modes: slowOut.search_modes, quota_modes: q1.search_modes, quota_context_modes: q2.search_modes, local_word_match: true, last_search: sq.last_search, ui_category: "rate limited by the provider" });

  // 10. Switch model and dimensions to the OpenAI-compatible profile in the UI; quota hits its first indexing requests.
  await card("openai-small").getByRole("button", { name: "Test openai-small" }).click();
  await panel.getByText(/^Test passed\. Activate openai-small to start sending/).waitFor();
  check(oai.requests.length === 2 && oai.requests.every((r) => r.texts.length === 1 && r.texts[0] === SAMPLE && r.dims === 256), "openai test requests");
  oai.limit(2, () => true, 1);
  const gemAtSwitch = gem.requests.length;
  const oaiAtSwitch = oai.requests.length;
  await card("openai-small").getByRole("button", { name: "Switch to openai-small" }).click();
  await panel.getByText(/^Semantic search is on with openai-small\./).waitFor();
  await project();
  const s3 = await idle("openai indexing");
  const switched = oai.since(oaiAtSwitch);
  await settings();
  check(s3.active === "openai-small" && s3.generation > s1.generation && s3.indexer.stored === SHARED + 1 && s3.indexer.failed === 0 && s3.indexer.last_error === "rate_limited", `switched status ${JSON.stringify(s3)}`);
  check(switched.filter((r) => r.status === 429).length === 2 && switched.filter((r) => r.status === 200).length === SHARED + 1 && switched.every((r) => r.model === OPENAI_MODEL && r.dims === 256), "openai indexing requests");
  await panel.getByRole("button", { name: "Refresh" }).click();
  await panel.getByText("Last indexing error: rate limited by the provider. Failed objects are retried on a later pass.").waitFor();
  const sw = await search(MEANING);
  const swM = await mcp.ok("search", { project: A.slug, query: MEANING });
  check(sw.search_modes.join() === "fts5,semantic" && sw.results[0]?.object_id === pier.id && swM.results[0]?.object_id === pier.id, "search after switch");
  check(oai.requests.at(-1).texts[0] === MEANING && gem.requests.length === gemAtSwitch, "previous provider contacted after the switch");
  record("switch", { from: { profile: "gemini", model: GEMINI_MODEL, dimensions: 768 }, to: { profile: "openai-small", model: OPENAI_MODEL, dimensions: 256 }, tested_in_ui: true,
    reindexed: s3.indexer.stored, quota_429_during_indexing: 2, last_error: s3.indexer.last_error, previous_provider_requests_after_switch: 0, search_modes: sw.search_modes });

  // 11. Narrow viewport: the open settings fit without horizontal scrolling.
  await page.setViewportSize({ width: 360, height: 800 });
  const fit = await page.evaluate(() => {
    const p = document.getElementById("semantic-panel");
    const r = p.getBoundingClientRect();
    return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, panel: p.scrollWidth - p.clientWidth, left: r.left, right: r.right, vw: innerWidth };
  });
  check(fit.page <= 0 && fit.panel <= 0 && fit.left >= 0 && fit.right <= fit.vw, `narrow overflow ${JSON.stringify(fit)}`);
  await page.setViewportSize({ width: 1280, height: 900 });
  record("narrow-viewport", { width: 360, page_overflow_px: Math.max(0, fit.page), panel_overflow_px: Math.max(0, fit.panel) });

  // 12. The active profile accepts a new key and nothing else. It resumes with its index, also after a restart.
  const [gm, om] = [gem.requests.length, oai.requests.length];
  const oaiProfile = { provider: "openai-compatible", endpoint: oai.base, model: OPENAI_MODEL, dimensions: 256, request_dimensions: true };
  await owner("PUT", "/semantic/profiles/openai-small", { ...oaiProfile, dimensions: 128 }, 409);
  await owner("DELETE", "/semantic/profiles/openai-small", null, 409);
  await owner("PUT", "/semantic/profiles/openai-small", { ...oaiProfile, endpoint: gem.base }, 400); // the stored key stays with its address
  await owner("PUT", "/semantic/profiles/openai-small", { ...oaiProfile, api_key: WRONG_KEY }, 200);
  const u1 = await search(MEANING);
  const u2 = await search(WORDS);
  check(u1.search_modes.join() === "fts5" && u2.results[0]?.object_id === pier.id, "local search with a refused key");
  await owner("PUT", "/semantic/profiles/openai-small", { ...oaiProfile, api_key: OPENAI_KEY }, 200);
  const s4 = await idle("idle pass with the new key");
  await stopServer();
  await startServer();
  await mcpConnect(clientToken);
  const s5 = await idle("idle pass after a restart");
  check([s4, s5].every((x) => x.state === "active" && x.active === "openai-small" && x.generation === s3.generation && x.indexer.stored === 0), `key change ${JSON.stringify(s5)}`);
  check(oai.requests.slice(om).every((r) => r.purpose !== "passage" || r.texts.every((t) => [MEANING, WORDS].includes(t))) && gem.requests.length === gm, "passages were sent again after a key change");
  check((await search(MEANING)).search_modes.join() === "fts5,semantic", "semantic with the new key");
  record("key-change", { active_edit_refused: 409, key_to_other_address: 400, wrong_key_modes: u1.search_modes, local_word_match: true, same_generation: true, passages_resent: 0 });
  await project();

  // 13. Disable in the UI: no further provider requests, local retrieval continues, also after a restart.
  await settings();
  await panel.getByRole("button", { name: "Refresh" }).click();
  await panel.getByText(/^Semantic search is on with openai-small\./).waitFor();
  await panel.getByRole("button", { name: "Disable semantic search" }).click();
  await panel.getByText("Semantic search is off. Search is local only.").waitFor();
  await project();
  await searchFor(WORDS);
  await page.getByRole("button", { name: /^Local search only/ }).waitFor();
  const [gd, od] = [gem.requests.length, oai.requests.length];
  const d1 = await search(MEANING);
  const d2 = await search(WORDS);
  const d3 = await context(MEANING);
  const d4 = await mcp.ok("search", { project: A.slug, query: WORDS });
  const d5 = await mcp.ok("context", { project: A.slug, task: MEANING, max_tokens: 4000 });
  const ladder = await owner("POST", `/projects/${A.slug}/objects`, { type: "document", title: "Ladder inspection", body: "Barnacle growth on the access ladder rungs.\n" }, 201);
  const d6 = await search("ladder rungs");
  await page.getByText(/Searched on this server only/).waitFor();
  check((await status()).state === "disabled" && d1.results.length === 0 && [d1, d2, d3, d4, d5, d6].every((x) => x.search_modes.join() === "fts5"), "modes after disable");
  check(d2.results[0]?.object_id === pier.id && d4.results[0]?.object_id === pier.id && d6.results[0]?.object_id === ladder.id && d3.documents.length > 0, "local retrieval after disable");
  await stopServer();
  await startServer();
  await mcpConnect(clientToken);
  const s6 = await status();
  const d7 = await search(MEANING);
  const d8 = await mcp.ok("search", { project: A.slug, query: "ladder" });
  check(s6.state === "disabled" && !s6.indexer && d7.search_modes.join() === "fts5" && d8.results[0]?.object_id === ladder.id, "disabled after restart");
  check(gem.requests.length === gd && oai.requests.length === od, "provider contacted after disable");
  record("disable", { disabled_in_ui: true, provider_requests_after_disable: 0, search_modes: d1.search_modes, local_word_match: true, new_object_found_locally: true, state_after_restart: s6.state });

  // 14. Wire format, privacy and hygiene.
  check(gem.violations.length === 0 && oai.violations.length === 0, `provider wire violations ${JSON.stringify([...gem.violations, ...oai.violations])}`);
  check(!providerTexts().some((t) => PRIVATE.some((p) => t.includes(p))), "private note text sent to a provider");
  check(!seen.some((t) => PRIVATE.some((p) => t.includes(p))), "private note text in an MCP response");
  check(blocked.length === 0, `non-loopback browser requests ${blocked.length}`);
  check(pageErrors.length === 0, `page errors ${redact(pageErrors.join(" | "))}`);
  const html = await page.content();
  const logText = serverLog.join("\n");
  check(![GEMINI_KEY, OPENAI_KEY].some((k) => html.includes(k) || logText.includes(k) || JSON.stringify(s6).includes(k)), "a provider key reached the page, log or status");
  check(!secrets.some((s) => logText.includes(s)), "a secret reached the server log");
  record("network-and-errors", { gemini_requests: gem.requests.length, openai_requests: oai.requests.length, wire_violations: 0, private_texts_sent: 0, non_loopback_browser_requests: 0, page_errors: 0, keys_in_page_log_or_status: 0 });
  record("result", { status: "pass" });
} catch (e) {
  failed = true;
  console.error(redact(e.stack ?? e));
  console.error(redact(serverLog.slice(-20).join("\n")));
} finally {
  await mcp?.close().catch(() => {});
  await browser?.close().catch(() => {});
  await stopServer().catch(() => {});
  await gem?.close().catch(() => {});
  await oai?.close().catch(() => {});
}
process.exit(failed ? 1 : 0);
