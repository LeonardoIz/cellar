// Synthetic embedding providers for semantic.mjs: a native Gemini batchEmbedContents endpoint and
// an OpenAI-compatible /embeddings endpoint on loopback. Both check the wire format and the fake key, answer with
// deterministic concept vectors and log every request (purpose, model, dimensions, texts) so the scenario can assert
// exactly what left Cellar. Tests steer them with `hold` (park matching requests until released, a deterministic
// barrier) and `limit` (answer the next N matching requests with 429).
import { createServer } from "node:http";

// Words that share a direction: a query and a passage with no word in common still meet in meaning.
const CONCEPTS = [
  ["barnacle", "barnacles", "encrustation", "encrusted", "fouling", "marine", "organisms", "biofouling"],
  ["rust", "rusted", "corrosion", "oxidation", "corroded", "decay"],
  ["tide", "tides", "gauge", "water", "level"],
];
export function vector(text, dims) {
  const v = new Array(dims).fill(0);
  v[0] = 0.1; // never a zero vector
  for (const w of text.toLowerCase().match(/[a-z]+/g) ?? []) CONCEPTS.forEach((c, i) => c.includes(w) && (v[1 + i] += 1));
  return v;
}

const GEMINI_PASSAGE = "title: none | text: ";
const GEMINI_QUERY = "task: search result | query: ";

// A provider answers this key with 401, without logging the request; any other wrong key is a violation.
export const WRONG_KEY = "fake-wrong-key";

// kind: "gemini" or "openai"; models: { name: dims }; key: the fake key the requests must carry.
export function startEmbedder({ kind, host, key, models }) {
  const p = { kind, host, requests: [], violations: [], held: [], holdRules: [], limits: [], waiters: [] };
  const violation = (what) => p.violations.push(what);

  // Each request: { purpose, model, dims, texts } with Gemini's task prefixes removed.
  function parse(req, url, body) {
    if (url.search) violation("query string sent");
    if (kind === "gemini") {
      const m = url.pathname.match(/^\/v1beta\/models\/([^/:]+):batchEmbedContents$/);
      if (!m || !(m[1] in models)) return violation(`path ${url.pathname}`);
      if (req.headers["x-goog-api-key"] !== key) violation("gemini key header");
      if (req.headers.authorization) violation("authorization header sent to gemini");
      const rs = body.requests ?? [];
      const purposes = new Set();
      const texts = rs.map((r) => {
        if (r.model !== `models/${m[1]}`) violation("request model");
        if (r.embedContentConfig?.outputDimensionality !== models[m[1]] || r.embedContentConfig?.autoTruncate !== false) violation("embedContentConfig");
        const t = r.content?.parts?.[0]?.text ?? "";
        if (t.startsWith(GEMINI_QUERY)) return purposes.add("query"), t.slice(GEMINI_QUERY.length);
        if (t.startsWith(GEMINI_PASSAGE)) return purposes.add("passage"), t.slice(GEMINI_PASSAGE.length);
        violation("missing task prefix");
        return t;
      });
      if (purposes.size !== 1 || !rs.length) violation("mixed or empty batch");
      return { purpose: [...purposes][0], model: m[1], dims: models[m[1]], texts };
    }
    if (url.pathname !== "/v1/embeddings") return violation(`path ${url.pathname}`);
    if (req.headers.authorization !== `Bearer ${key}`) violation("bearer key");
    if (!(body.model in models) || !Array.isArray(body.input) || !body.input.length) return violation("body");
    if (body.dimensions !== models[body.model]) violation("dimensions field");
    // OpenAI-compatible requests carry no purpose; the scenario tells queries from passages by their text.
    return { purpose: "unknown", model: body.model, dims: models[body.model], texts: body.input };
  }

  const srv = createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", async () => {
      const url = new URL(req.url, `http://${host}`);
      if ([req.headers["x-goog-api-key"], req.headers.authorization?.slice(7)].includes(WRONG_KEY)) return res.writeHead(401).end();
      let body = {};
      try {
        body = JSON.parse(Buffer.concat(chunks));
      } catch {
        violation("malformed JSON");
      }
      const r = req.method === "POST" && req.headers["content-type"] === "application/json" ? parse(req, url, body) : violation(`${req.method} ${req.headers["content-type"]}`);
      if (!r) return res.writeHead(400).end();
      r.seq = p.requests.length;
      p.requests.push(r);
      const rule = p.holdRules.find((h) => h.match(r));
      if (rule) {
        p.holdRules.splice(p.holdRules.indexOf(rule), 1);
        await new Promise((release) => {
          const h = { request: r, release };
          p.held.push(h);
          rule.resolve(h);
        });
        if (req.socket.destroyed) return (r.status = "abandoned"); // the caller gave up or died while held
      }
      const limit = p.limits.find((l) => l.left > 0 && l.match(r));
      if (limit) {
        limit.left--;
        r.status = 429;
        return res.writeHead(429, { "Content-Type": "application/json", "Retry-After": String(limit.retryAfter) }).end('{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}');
      }
      r.status = 200;
      const vecs = r.texts.map((t) => vector(t, r.dims));
      const out = kind === "gemini" ? { embeddings: vecs.map((values) => ({ values })) } : { object: "list", model: r.model, data: vecs.map((embedding, index) => ({ object: "embedding", index, embedding })).reverse() };
      res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(out));
    });
  });

  // Park the next request matching `match`; resolves with { request, release } once it arrives.
  p.hold = (match) => new Promise((resolve) => p.holdRules.push({ match, resolve }));
  // Answer the next `n` requests matching `match` with 429 and Retry-After.
  p.limit = (n, match = () => true, retryAfter = 1) => p.limits.push({ left: n, match, retryAfter });
  p.unlimit = () => (p.limits.length = 0);
  p.since = (seq) => p.requests.slice(seq);
  p.close = () => {
    for (const h of p.held) h.release();
    srv.closeAllConnections?.();
    return new Promise((r) => srv.close(r));
  };
  return new Promise((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(0, host, () => {
      p.port = srv.address().port;
      p.base = kind === "gemini" ? `http://${host}:${p.port}/v1beta` : `http://${host}:${p.port}/v1`;
      resolve(p);
    });
  });
}
