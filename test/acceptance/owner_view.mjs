// Drives the real owner view bundle served by Cellar in jsdom: sign in with the owner token, open the project from Home, open an entry by title
// from the Memory section (or from Activity once it is removed), delete it and confirm, or restore it if it is in the trash.
// Reads one JSON line on stdin: {"base", "token", "title"}. Prints {"list", "did", "status"}.
// The token never reaches stdout.
import { rmSync } from "node:fs";
import { mkdtemp, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { JSDOM } from "jsdom";

const input = JSON.parse(await new Promise((ok) => {
  let s = "";
  process.stdin.on("data", (d) => (s += d)).on("end", () => ok(s));
}));
const nodeFetch = globalThis.fetch;
const get = async (path) => {
  const res = await nodeFetch(new URL(path, input.base));
  if (!res.ok) throw new Error(`GET ${path}: ${res.status}`);
  return res.text();
};

const html = await get("/");
const dom = new JSDOM(html, { url: input.base, pretendToBeVisual: true });
const { window } = dom;
const define = (key, value) => Object.defineProperty(globalThis, key, { configurable: true, writable: true, value });
for (const key of Object.getOwnPropertyNames(window)) if (!(key in globalThis)) define(key, window[key]);
// jsdom's own versions, so React and FormData see jsdom elements and events.
for (const key of ["document", "navigator", "FormData", "HTMLElement", "MutationObserver", "Event", "localStorage", "sessionStorage"]) define(key, window[key]);
define("window", window);
// Inherited from EventTarget, so not own properties: the view listens to popstate and hashchange as bare globals.
for (const key of ["addEventListener", "removeEventListener", "dispatchEvent"]) define(key, window[key].bind(window));
// The view calls fetch with paths like /api/v1/me: resolve them against the test server.
globalThis.fetch = window.fetch = (url, init) => nodeFetch(new URL(url, input.base), init);

const src = window.document.querySelector('script[type="module"]')?.getAttribute("src");
if (!src) throw new Error("no module script in the served page");
// Mirror the entry and every chunk it reaches (static and lazy imports) under their served names, so chunks that
// import the entry back share one instance and lazy Markdown chunks still resolve later in the run.
const dir = await mkdtemp(join(tmpdir(), "cellar-view-"));
process.on("exit", () => rmSync(dir, { recursive: true, force: true }));
await writeFile(join(dir, "package.json"), '{"type":"module"}');
const entry = new URL(src, input.base);
const assetDir = new URL("/assets/", input.base).href;
const seen = new Set([entry.href]);
for (const queue = [entry]; queue.length; ) {
  const url = queue.shift();
  // Only bare hashed sibling files: no paths, no traversal, nothing outside the entry's served directory.
  const name = url.pathname.slice(url.pathname.lastIndexOf("/") + 1);
  if (!/^[\w-]+(\.[\w-]+)*\.js$/.test(name) || url.href !== assetDir + name) throw new Error(`unexpected module ${url.href}`);
  const code = await get(url.href);
  await writeFile(join(dir, name), code);
  for (const [, dep] of code.matchAll(/["'`]\.\/([\w-]+(?:\.[\w-]+)*\.js)["'`]/g)) {
    const next = new URL(dep, url);
    if (!seen.has(next.href)) seen.add(next.href), queue.push(next);
  }
}
await import(pathToFileURL(join(dir, entry.pathname.slice(entry.pathname.lastIndexOf("/") + 1))).href);

const doc = window.document;
async function waitFor(what, find, ms = 10000) {
  for (const end = Date.now() + ms; Date.now() < end; await new Promise((r) => setTimeout(r, 25))) {
    const x = find();
    if (x) return x;
  }
  const detail = doc.querySelector('section[aria-label="Revision detail"]')?.textContent;
  throw new Error(`timed out waiting for ${what}. Detail pane: ${detail}`);
}
// Only what the owner can see: nothing inside a hidden view.
const shown = (el) => !el.closest("[hidden]");
const button = (re, root = doc) => root && [...root.querySelectorAll("button")].find((b) => re.test(b.textContent) && !b.disabled && shown(b));
const section = (name) => button(new RegExp(`^${name}$`), doc.querySelector('nav[aria-label="Project sections"]'));
const row = () => [...doc.querySelectorAll(".project button.doc-title")].find((b) => shown(b) && b.textContent === input.title);

const form = await waitFor("sign-in form", () => doc.querySelector("form"));
form.querySelector("#token").value = input.token;
form.requestSubmit();
await waitFor("signed-in header", () => /Signed in as/.test(doc.body.textContent) || null);
// Home is the landing page: open the trial's only project from its spaces, as the owner would.
(await waitFor("project on Home", () => [...doc.querySelectorAll('section[aria-labelledby="spaces-title"] a.space[href$="/documents"]')].find(shown))).click();
// Memory lists current findings, decisions and context only; a removed entry is reached through Activity.
(await waitFor("Memory section", () => section("Memory"))).click();
const decisions = await waitFor("Decisions loaded", () => {
  const group = doc.getElementById("memory-decision")?.closest("section");
  return group && shown(group) && group.querySelector("ul.docs, .empty") ? group : null;
});
let list = "Memory";
let change = decisions.querySelector("ul.docs") && row();
if (!change) {
  list = "Activity";
  section("Activity").click();
  await waitFor("activity", () => [...doc.querySelectorAll(".project section h2.day")].find(shown));
  change = await waitFor(`activity row "${input.title}"`, row);
}
change.click();
await waitFor(`heading "${input.title}"`, () => [...doc.querySelectorAll(".entry h1")].find((h) => h.textContent === input.title));
// One click each, as soon as it is offered: a lost click fails the trial.
const offer = await waitFor("Delete or Restore", () => button(/^(Delete…|Restore)$/, doc.querySelector(".entry")));
let did = offer.textContent;
offer.click();
let status = "restored";
if (did === "Restore") {
  await waitFor("the restored entry", () => ![...doc.querySelectorAll(".entry .note")].some((n) => /in the trash/.test(n.textContent)) && button(/^Delete…$/, doc.querySelector(".entry")));
} else {
  const confirm = await waitFor("confirmation", () => button(/^Move to trash$/, doc.querySelector('[role="alertdialog"]')), 2000);
  did = confirm.textContent;
  confirm.click();
  status = (await waitFor("notice", () => [...doc.querySelectorAll('[role="status"]')].find((x) => x.textContent.includes(`Moved ${input.title} to the trash.`)))).textContent;
}
process.stdout.write(JSON.stringify({ list, did, status }) + "\n");
window.close();
process.exit(0);
