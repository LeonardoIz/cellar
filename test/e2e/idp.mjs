// Shared helpers for the OIDC-backed trials (oidc.mjs, artifacts.mjs): a disposable synthetic OpenID provider and a
// free loopback port probe. Every code, state, nonce, token and the ID token are passed to `secret` for redaction.
import { createServer } from "node:http";
import { createHash, generateKeyPairSync, randomBytes, sign } from "node:crypto";

export const rnd = () => randomBytes(32).toString("base64url");

// Discovery, JWKS, an authorize endpoint that consents at once as `idp.subject`, and a token endpoint that checks
// client credentials, redirect URI, single-use code and PKCE before signing an ID token.
export function startProvider({ host, clientId, clientSecret, subject, secret }) {
  const { privateKey, publicKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
  const jwk = { ...publicKey.export({ format: "jwk" }), kid: "k1", alg: "RS256", use: "sig" };
  const b64 = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
  const p = { subject, codes: new Map(), authorize: [], tokens: [], cookieSeen: 0 };
  const srv = createServer(async (req, res) => {
    if (/cellar_/.test(req.headers.cookie ?? "")) p.cookieSeen++;
    const url = new URL(req.url, p.issuer);
    const json = (status, body) => (res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" }), res.end(JSON.stringify(body)));
    if (req.method === "GET" && url.pathname === "/.well-known/openid-configuration") {
      return json(200, { issuer: p.issuer, authorization_endpoint: `${p.issuer}/authorize`, token_endpoint: `${p.issuer}/token`, jwks_uri: `${p.issuer}/jwks`,
        response_types_supported: ["code"], subject_types_supported: ["public"], id_token_signing_alg_values_supported: ["RS256"], code_challenge_methods_supported: ["S256"] });
    }
    if (req.method === "GET" && url.pathname === "/jwks") return json(200, { keys: [jwk] });
    if (req.method === "GET" && url.pathname === "/authorize") {
      const q = url.searchParams;
      secret(q.get("state"));
      secret(q.get("nonce"));
      p.authorize.push({ response_type: q.get("response_type"), scope: q.get("scope"), client_id: q.get("client_id") === clientId,
        code_challenge_method: q.get("code_challenge_method"), redirect_uri: q.get("redirect_uri"), state: !!q.get("state"), nonce: !!q.get("nonce") });
      const code = secret(rnd());
      p.codes.set(code, { challenge: q.get("code_challenge"), nonce: q.get("nonce"), redirect: q.get("redirect_uri"), subject: p.subject });
      const back = new URL(q.get("redirect_uri"));
      back.search = new URLSearchParams({ code, state: q.get("state") }).toString();
      res.writeHead(302, { Location: back.href, "Cache-Control": "no-store" });
      return res.end();
    }
    if (req.method === "POST" && url.pathname === "/token") {
      let body = "";
      for await (const c of req) body += c;
      const f = new URLSearchParams(body);
      const basic = `Basic ${Buffer.from(`${encodeURIComponent(clientId)}:${encodeURIComponent(clientSecret)}`).toString("base64")}`;
      const g = p.codes.get(f.get("code"));
      p.codes.delete(f.get("code"));
      const pkce = g && createHash("sha256").update(f.get("code_verifier") ?? "").digest("base64url") === g.challenge;
      const ok = req.headers.authorization === basic && g && f.get("grant_type") === "authorization_code" && f.get("redirect_uri") === g.redirect && pkce;
      p.tokens.push({ ok: !!ok });
      if (!ok) return json(400, { error: "invalid_grant" });
      const now = Math.floor(Date.now() / 1000);
      const head = b64({ alg: "RS256", kid: "k1", typ: "JWT" });
      const claims = b64({ iss: p.issuer, sub: g.subject, aud: clientId, iat: now, exp: now + 60, nonce: g.nonce });
      const idToken = `${head}.${claims}.${sign("sha256", Buffer.from(`${head}.${claims}`), privateKey).toString("base64url")}`;
      secret(idToken);
      return json(200, { access_token: secret(rnd()), token_type: "Bearer", expires_in: 60, id_token: idToken });
    }
    json(404, { error: "not_found" });
  });
  return new Promise((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(0, host, () => {
      p.issuer = `http://${host}:${srv.address().port}`;
      p.close = () => new Promise((r) => (srv.closeAllConnections(), srv.close(() => r())));
      resolve(p);
    });
  });
}

// shortcut: the port is probed then released before cellar binds it, so another process could take it in between;
// cellar would then fail to start and the run fails loudly. CELLAR_PUBLIC_URL needs the port before startup.
export function freePort(host) {
  return new Promise((resolve, reject) => {
    const s = createServer().once("error", reject).listen(0, host, () => {
      const { port } = s.address();
      s.close(() => resolve(port));
    });
  });
}
