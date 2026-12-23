// Renews the README images in docs/images from a real server with synthetic data, in light and dark.
// Run it from any directory after `npm ci` here and `npm run build` in web/. Needs Go and Playwright's Chromium headless shell.
import { execFileSync, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";

const root = new URL("../..", import.meta.url).pathname;
const images = join(root, "docs/images");
const work = mkdtempSync(join(tmpdir(), "cellar-shots-"));
const bin = join(work, "cellar");
const env = { PATH: process.env.PATH, HOME: process.env.HOME };
let server, browser;

const REVIEW = `The gauge at berth 14 reads high. This review compares it with the reference station and proposes what to do before the spring survey.

> [!IMPORTANT]
> Readings from G-7 since October need a correction before anyone uses them.

## Findings

| Gauge | Drift per month | State |
| --- | ---: | --- |
| G-5 | 0.3 mm | In service |
| G-6 | 0.4 mm | In service |
| **G-7** | **4.1 mm** | Replace |

The drift is steady, so earlier readings can be corrected with a line instead of being discarded.

## Method

\`\`\`mermaid
flowchart LR
  G7[Gauge G-7] --> C{Compare}
  R[Reference station] --> C
  C -->|drift| D[Correct readings]
  C -->|limit passed| N[Replace the gauge]
\`\`\`

- [x] Collect hourly readings
- [x] Compare them with the reference
- [ ] Check the bracket at low tide

## Next steps

Order the replacement and repeat the comparison one month after it is installed.
`;

async function seed(base, owner) {
  const as = (token) => async (method, path, body) => {
    const raw = body?.raw;
    const res = await fetch(`${base}/api/v1${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body && { "Content-Type": raw ? body.type : "application/json" }) },
      body: raw ?? (body && JSON.stringify(body)),
    });
    if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${await res.text()}`);
    return res.status === 204 ? null : res.json();
  };
  const me = as(owner);
  const [claude, codex] = await Promise.all(["Claude Code", "Codex"].map(async (name) => as((await me("POST", "/clients", { name, access: "full" })).token)));
  for (const [slug, name] of [["harbor-survey", "Harbor survey"], ["field-notes", "Field notes"], ["ferry-timetable", "Ferry timetable"]]) await me("POST", "/projects", { slug, name });
  const add = async (who, project, type, title, body, refs = [], fields = {}) =>
    (await who("POST", `/projects/${project}/objects`, { type, title, body, fields, references: refs.map((r) => ({ object_id: r })) })).id;
  const file = (who, project, name, type, raw) => who("POST", `/projects/${project}/artifacts?filename=${name}`, { raw, type });

  await me("POST", "/global/entries", { kind: "context", title: "How I like to work", body: "Short answers, and tests before a change is done." });
  await me("POST", "/global/entries", { kind: "skill", title: "Write a survey report", description: "Use it when a survey ends and its results need a report.", body: "Start from the findings." });
  const stops = await add(codex, "ferry-timetable", "document", "Winter stops", "Stops that close between November and March.");
  const early = await add(codex, "ferry-timetable", "finding", "The first ferry leaves before the bus arrives", "", [stops]);
  await add(claude, "ferry-timetable", "decision", "Move the first ferry to 07:20", "", [early, stops]);
  await file(codex, "ferry-timetable", "timetable.csv", "text/csv", "stop,time\nPier 1,07:20\n");
  const birds = await add(me, "field-notes", "document", "Shore birds in December", "Counts from three walks.");
  await add(claude, "field-notes", "finding", "Turnstones prefer the north wall", "", [birds]);
  await add(me, "field-notes", "note", "Questions for the ranger", "Ask about the closed path.", [birds]);
  const readings = await add(codex, "harbor-survey", "document", "Hourly readings", "Readings from October to December.");
  await add(me, "harbor-survey", "note", "Ideas for the spring survey", "Borrow the small boat.");
  await file(codex, "harbor-survey", "readings.csv", "text/csv", "hour,mm\n0,412\n1,398\n");
  await file(claude, "harbor-survey", "drift-report.html", "text/html", "<h1>Drift report</h1>");
  const review = await add(claude, "harbor-survey", "document", "Tide gauge review", REVIEW, [readings]);
  const drift = await add(claude, "harbor-survey", "finding", "G-7 drifts 4 mm per month", "", [review, readings]);
  const replace = await add(claude, "harbor-survey", "decision", "Replace gauge G-7 before March", "", [drift, review]);
  await add(codex, "harbor-survey", "handoff", "Order the replacement for G-7", "", [replace, review], {
    progress: "Finding and decision recorded",
    next_action: "Ask two suppliers for a quote",
  });
  return `/p/harbor-survey/documents/${review}/r1`;
}

try {
  mkdirSync(images, { recursive: true });
  execFileSync("go", ["build", "-o", bin, "./cmd/cellar"], { cwd: root, stdio: "inherit" });
  const owner = execFileSync(bin, ["bootstrap", "-data", join(work, "data")], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
  server = spawn(bin, ["serve", "-addr", "127.0.0.1:0", "-data", join(work, "data")], { env, stdio: ["ignore", "ignore", "pipe"] });
  const base = await new Promise((resolve, reject) => {
    setTimeout(() => reject(new Error("the server did not start")), 10_000).unref();
    server.stderr.on("data", (d) => {
      const m = String(d).match(/addr=(127\.0\.0\.1:\d+)/);
      if (m) resolve(`http://${m[1]}`);
    });
  });
  const document = await seed(base, owner);
  browser = await chromium.launch();
  for (const colorScheme of ["light", "dark"]) {
    const page = await browser.newPage({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 2, colorScheme, reducedMotion: "reduce" });
    for (const [name, path] of [["home", "/"], ["document", document]]) {
      await page.goto(base + path); // the token lives in the page, so each address signs in again
      await page.getByLabel("Owner token").fill(owner);
      await page.getByRole("button", { name: "Sign in" }).click();
      if (name === "home") await page.getByText("Tide gauge review").first().waitFor({ state: "attached" });
      else await page.getByRole("heading", { level: 1, name: "Tide gauge review" }).waitFor();
      await page.waitForTimeout(2500); // the map settles, and the diagram loads in its frame
      await page.mouse.move(0, 0);
      await page.screenshot({ path: join(images, `${name}-${colorScheme}.png`) });
    }
    await page.close();
  }
} finally {
  await browser?.close();
  server?.kill();
  rmSync(work, { recursive: true, force: true });
}
