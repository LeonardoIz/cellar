package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

const (
	testClientID = "cellar-test"
	testSecret   = "synthetic-secret"
	testSubject  = "owner-subject-1"
)

// provider is a local synthetic OpenID provider: discovery, JWKS, an authorize endpoint
// that consents at once as subject, and a token endpoint that checks the client, the
// redirect URI and PKCE before issuing a signed ID token.
type provider struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu       sync.Mutex
	subject  string         // who "signs in" at the next authorize
	idTTL    time.Duration  // ID token lifetime; negative issues an expired token
	nonce    string         // overrides the nonce when set
	deny     bool           // answer authorize with error=access_denied
	tokenErr string         // answer the token endpoint with this error and a provider payload
	meta     map[string]any // overrides discovery fields
	codes    map[string]grant
	lastAuth url.Values
	username string // preferred_username, served by userinfo only, as Authelia does
}

type grant struct{ challenge, nonce, redirect, subject string }

func newProvider(t *testing.T) *provider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{t: t, key: key, subject: testSubject, idTTL: time.Minute, codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		m := map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"jwks_uri": p.srv.URL + "/jwks", "userinfo_endpoint": p.srv.URL + "/userinfo", "response_types_supported": []string{"code"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported": []string{"S256"}}
		p.mu.Lock()
		for k, v := range p.meta {
			m[k] = v
		}
		p.mu.Unlock()
		json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"sub": p.subject, "preferred_username": p.username})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAuth = q
	back, _ := url.Parse(q.Get("redirect_uri"))
	out := url.Values{"state": {q.Get("state")}}
	if p.deny {
		out.Set("error", "access_denied")
	} else {
		code := rand.Text()
		p.codes[code] = grant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri"), subject: p.subject}
		out.Set("code", code)
	}
	back.RawQuery = out.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *provider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	tokenErr := p.tokenErr
	p.mu.Unlock()
	if tokenErr != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": tokenErr, "error_description": leakMarker + " " + r.FormValue("code")})
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok || id != testClientID || secret != testSecret {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
		return
	}
	p.mu.Lock()
	g, found := p.codes[r.FormValue("code")]
	delete(p.codes, r.FormValue("code"))
	ttl, nonce := p.idTTL, p.nonce
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if !found || r.FormValue("grant_type") != "authorization_code" || r.FormValue("redirect_uri") != g.redirect ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}
	if nonce == "" {
		nonce = g.nonce
	}
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	now := time.Now()
	raw, err := jwt.Signed(signer).Claims(map[string]any{"iss": p.srv.URL, "sub": g.subject, "aud": testClientID,
		"iat": now.Unix(), "exp": now.Add(ttl).Unix(), "nonce": nonce}).Serialize()
	if err != nil {
		p.t.Error(err)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 60, "id_token": raw})
}

func (p *provider) set(f func(*provider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

// app is Cellar with OIDC enabled for issuer, served at a loopback public URL.
type app struct {
	t     *testing.T
	srv   *httptest.Server
	svc   *core.Service
	auth  *webauth.Auth
	hub   *live.Hub
	owner string // owner bearer token
	logs  *lockedBuffer
}

// leakMarker stands for provider-controlled text that must never reach the logs.
const leakMarker = "PROVIDER-PAYLOAD-7f3a"

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newApp(t *testing.T, db *store.DB, seen *sync.Map, issuer string) *app {
	t.Helper()
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	svc := core.New(db)
	srv := httptest.NewUnstartedServer(nil)
	cfg := &webauth.Config{Username: "leo", Password: testPassword}
	if issuer != "" { // the password stays configured, and must not sign in
		cfg.Issuer, cfg.ClientID, cfg.ClientSecret, cfg.Subject = issuer, testClientID, testSecret, testSubject
	}
	return newAppWith(t, db, seen, cfg, srv, svc, log, logs)
}

// newAppWith serves Cellar with the given sign-in methods at srv's address.
func newAppWith(t *testing.T, db *store.DB, seen *sync.Map, cfg *webauth.Config, srv *httptest.Server, svc *core.Service, log *slog.Logger, logs *lockedBuffer) *app {
	t.Helper()
	cfg.PublicURL = "http://" + srv.Listener.Addr().String()
	a := &app{t: t, srv: srv, svc: svc, auth: webauth.New(cfg, svc, log), hub: live.New(svc, log), logs: logs}
	a.hub.Session = a.auth.LiveSession
	arts := newArtifacts(t, svc, testArtifactLimit)
	srv.Config.Handler = conformance(t, seen, Handler(svc, arts, newDelivery(t, arts), db, a.hub, a.auth, must(semantic.NewManager(svc, nil)), log))
	srv.Start()
	t.Cleanup(func() { a.hub.Close(); srv.Close(); a.auth.Close() })
	return a
}

func oidcEnv(t *testing.T) (*provider, *app) {
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := newProvider(t)
	a := newApp(t, db, &sync.Map{}, p.srv.URL)
	if a.owner, err = a.svc.BootstrapOwner(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	return p, a
}

// browser keeps cookies and stops at every redirect, so each hop can be checked.
func browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func get(t *testing.T, c *http.Client, u string) *http.Response {
	t.Helper()
	res, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res
}

// login runs the browser flow and returns where the callback sent the browser.
func (a *app) login(c *http.Client) string {
	a.t.Helper()
	res := get(a.t, c, a.srv.URL+webauth.LoginPath)
	if res.StatusCode != http.StatusFound {
		return res.Header.Get("Location")
	}
	res = get(a.t, c, res.Header.Get("Location")) // provider consents
	cb := res.Header.Get("Location")
	if !strings.HasPrefix(cb, a.srv.URL+webauth.CallbackPath+"?") {
		a.t.Fatalf("provider redirected to %q", cb)
	}
	res = get(a.t, c, cb)
	if res.StatusCode != http.StatusSeeOther {
		a.t.Fatalf("callback status %d", res.StatusCode)
	}
	return res.Header.Get("Location")
}

// call sends a request with the browser's cookies and the given extra headers.
func (a *app) call(c *http.Client, method, path, body string, header ...string) (int, map[string]any) {
	a.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, a.srv.URL+path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func sessionCookie(t *testing.T, c *http.Client, u string) string {
	t.Helper()
	pu, _ := url.Parse(u)
	for _, ck := range c.Jar.Cookies(pu) {
		if ck.Name == "cellar_session" {
			return ck.Value
		}
	}
	return ""
}

func TestOIDCLoginAndSession(t *testing.T) {
	p, a := oidcEnv(t)
	b := browser(t)
	origin := []string{"Origin", a.srv.URL}

	if code, st := a.call(b, "GET", "/api/v1/auth", ""); code != 200 || st["oidc_enabled"] != true || st["session"] != nil {
		t.Fatalf("status before login: %d %v", code, st)
	}
	if dest := a.login(b); dest != "/" {
		t.Fatalf("post-login destination %q", dest)
	}
	// The authorization request used PKCE S256, a nonce, openid only and the exact callback.
	q := p.lastAuth
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" ||
		q.Get("scope") != "openid" || q.Get("redirect_uri") != a.srv.URL+webauth.CallbackPath || q.Get("response_type") != "code" {
		t.Fatalf("authorization request: %v", q)
	}
	cookie := sessionCookie(t, b, a.srv.URL)
	if cookie == "" {
		t.Fatal("no session cookie")
	}

	if code, me := a.call(b, "GET", "/api/v1/me", ""); code != 200 || me["kind"] != "owner" {
		t.Fatalf("me with session: %d %v", code, me)
	}
	if code, st := a.call(b, "GET", "/api/v1/auth", ""); code != 200 || st["session"] == nil {
		t.Fatalf("status after login: %d %v", code, st)
	}

	// Changes with the cookie need the public origin.
	body := `{"slug":"harbor","name":"Harbor"}`
	if code, _ := a.call(b, "POST", "/api/v1/projects", body); code != 403 {
		t.Fatalf("no Origin: %d", code)
	}
	if code, _ := a.call(b, "POST", "/api/v1/projects", body, "Origin", "http://evil.example"); code != 403 {
		t.Fatalf("foreign Origin: %d", code)
	}
	if code, _ := a.call(b, "POST", "/api/v1/projects", body, "Origin", a.srv.URL, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Fatalf("cross-site fetch: %d", code)
	}
	if code, _ := a.call(b, "POST", "/api/v1/projects", body, origin...); code != 201 {
		t.Fatalf("same-origin change: %d", code)
	}
	// Semantic changes follow the same rule; reading the status needs no Origin.
	sem := "/api/v1/semantic"
	for _, m := range []string{"PUT", "DELETE"} {
		if code, _ := a.call(b, m, sem, `{"profile":"fake"}`, "Origin", "http://evil.example"); code != 403 {
			t.Fatalf("cross-origin semantic %s: %d", m, code)
		}
	}
	if code, _ := a.call(b, "POST", sem+"/test", `{"profile":"fake"}`, "Origin", "http://evil.example"); code != 403 {
		t.Fatalf("cross-origin semantic test: %d", code)
	}
	if code, st := a.call(b, "GET", sem, ""); code != 200 || st["state"] != "disabled" {
		t.Fatalf("semantic status with session: %d %v", code, st)
	}
	if code, _ := a.call(b, "DELETE", sem, "", origin...); code != 200 {
		t.Fatalf("same-origin semantic disable: %d", code)
	}

	// An explicit bearer token is authoritative: a bad one never falls back to the cookie.
	if code, _ := a.call(b, "GET", "/api/v1/me", "", "Authorization", "Bearer cellar_wrong"); code != 401 {
		t.Fatalf("invalid bearer with cookie: %d", code)
	}
	if code, _ := a.call(b, "GET", "/api/v1/me", "", "Authorization", "Basic eDp5"); code != 401 {
		t.Fatalf("other scheme with cookie: %d", code)
	}
	if code, _ := a.call(b, "GET", "/api/v1/me", "", "Authorization", ""); code != 401 {
		t.Fatalf("empty Authorization with cookie: %d", code)
	}
	// Local bearer authentication is unchanged.
	if code, me := a.call(http.DefaultClient, "GET", "/api/v1/me", "", "Authorization", "Bearer "+a.owner); code != 200 || me["kind"] != "owner" {
		t.Fatalf("owner bearer: %d", code)
	}
	// MCP never accepts the cookie.
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	if code, _ := a.call(b, "POST", "/mcp", init, "Origin", a.srv.URL, "Accept", "application/json, text/event-stream"); code != 401 {
		t.Fatalf("MCP with session cookie: %d", code)
	}

	// Live updates authenticate with the cookie, never sending it from script.
	ctx := context.Background()
	dial := func(msg string, h http.Header) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(a.srv.URL, "http")+"/api/v1/live", &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		c.Write(ctx, websocket.MessageText, []byte(msg))
		return c
	}
	withCookie := http.Header{"Origin": {a.srv.URL}, "Cookie": {"cellar_session=" + cookie}}
	ws := dial(`{"type":"auth"}`, withCookie)
	if m := readMsg(t, ws); m["type"] != "ready" {
		t.Fatalf("session stream: %v", m)
	}
	if code := closeCode(t, dial(`{"type":"auth","token":"cellar_wrong"}`, withCookie)); code != live.CloseUnauthenticated {
		t.Fatalf("invalid token with cookie: close %d", code)
	}
	if code := closeCode(t, dial(`{"type":"auth","token":""}`, withCookie)); code != live.CloseUnauthenticated {
		t.Fatalf("empty token with cookie: close %d", code)
	}
	if code := closeCode(t, dial(`{"type":"auth"}`, http.Header{"Origin": {a.srv.URL}})); code != live.CloseUnauthenticated {
		t.Fatalf("no token, no cookie: close %d", code)
	}
	a.call(http.DefaultClient, "POST", "/api/v1/projects", `{"slug":"dock","name":"Dock"}`, "Authorization", "Bearer "+a.owner)
	if m := readMsg(t, ws); m["type"] != "change" || m["kind"] != "projects" {
		t.Fatalf("notice: %v", m)
	}

	// Logout needs the origin, ends the session everywhere and is idempotent.
	if code, _ := a.call(b, "POST", "/api/v1/auth/logout", "", "Origin", "http://evil.example"); code != 403 {
		t.Fatalf("cross-origin logout: %d", code)
	}
	if code, _ := a.call(b, "GET", "/api/v1/me", ""); code != 200 {
		t.Fatal("refused logout ended the session")
	}
	if code, _ := a.call(b, "POST", "/api/v1/auth/logout", "", origin...); code != 204 {
		t.Fatalf("logout: %d", code)
	}
	if sessionCookie(t, b, a.srv.URL) != "" {
		t.Fatal("logout left the cookie")
	}
	replay := &http.Client{}
	if code, _ := a.call(replay, "GET", "/api/v1/me", "", "Cookie", "cellar_session="+cookie); code != 401 {
		t.Fatalf("old cookie after logout: %d", code)
	}
	a.call(http.DefaultClient, "POST", "/api/v1/projects", `{"slug":"quay","name":"Quay"}`, "Authorization", "Bearer "+a.owner)
	if code := closeCode(t, ws); code != live.CloseUnauthenticated {
		t.Fatalf("stream after logout: close %d", code)
	}
	if code, _ := a.call(b, "POST", "/api/v1/auth/logout", "", origin...); code != 204 {
		t.Fatalf("second logout: %d", code)
	}
}

func readMsg(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func closeCode(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func TestOIDCRejectedLogins(t *testing.T) {
	p, a := oidcEnv(t)
	cases := []struct {
		name, want string
		setup      func()
	}{
		{"wrong subject", "not_owner", func() { p.set(func(p *provider) { p.subject = "someone-else" }) }},
		{"denied", "access_denied", func() { p.set(func(p *provider) { p.deny = true }) }},
		{"expired ID token", "failed", func() { p.set(func(p *provider) { p.idTTL = -time.Minute }) }},
		{"wrong nonce", "failed", func() { p.set(func(p *provider) { p.nonce = "forged" }) }},
	}
	for _, c := range cases {
		p.set(func(p *provider) { p.subject, p.idTTL, p.nonce, p.deny = testSubject, time.Minute, "", false })
		c.setup()
		b := browser(t)
		if dest := a.login(b); dest != "/?oidc_error="+c.want {
			t.Errorf("%s: destination %q", c.name, dest)
		}
		if sessionCookie(t, b, a.srv.URL) != "" {
			t.Errorf("%s: session cookie set", c.name)
		}
	}
}

func TestOIDCInvalidCallbacks(t *testing.T) {
	_, a := oidcEnv(t)
	start := func(b *http.Client) string { // login up to the provider's redirect back
		res := get(t, b, a.srv.URL+webauth.LoginPath)
		return get(t, b, res.Header.Get("Location")).Header.Get("Location")
	}
	expectErr := func(name string, b *http.Client, u string) {
		t.Helper()
		res := get(t, b, u)
		if loc := res.Header.Get("Location"); loc != "/?oidc_error=invalid_request" {
			t.Errorf("%s: %d %q", name, res.StatusCode, loc)
		}
		if sessionCookie(t, b, a.srv.URL) != "" {
			t.Errorf("%s: session cookie set", name)
		}
	}

	b := browser(t)
	cb := start(b)
	expectErr("other browser", browser(t), cb) // state bound to the browser that started
	expectErr("replay after use", b, cb)       // the attempt consumed the state

	b = browser(t)
	cb = start(b)
	u, _ := url.Parse(cb)
	q := u.Query()
	q.Set("state", "forged")
	u.RawQuery = q.Encode()
	expectErr("unknown state", b, u.String())

	a.auth.FlowTTL = time.Millisecond
	b = browser(t)
	cb = start(b)
	time.Sleep(5 * time.Millisecond)
	expectErr("expired flow", b, cb)
}

func TestOIDCSessionExpiry(t *testing.T) {
	_, a := oidcEnv(t)
	a.auth.SessionTTL = 300 * time.Millisecond
	b := browser(t)
	a.login(b)
	if code, _ := a.call(b, "GET", "/api/v1/me", ""); code != 200 {
		t.Fatalf("fresh session: %d", code)
	}
	cookie := sessionCookie(t, b, a.srv.URL)
	time.Sleep(400 * time.Millisecond)
	h := []string{"Cookie", "cellar_session=" + cookie}
	if code, _ := a.call(&http.Client{}, "GET", "/api/v1/me", "", h...); code != 401 {
		t.Fatalf("expired session: %d", code)
	}
	if _, st := a.call(&http.Client{}, "GET", "/api/v1/auth", "", h...); st["session"] != nil {
		t.Fatalf("expired session in status: %v", st)
	}
}

// An unreachable provider fails the login only; the server and bearer access keep working.
func TestOIDCProviderUnavailable(t *testing.T) {
	dead := httptest.NewServer(nil)
	issuer := dead.URL
	dead.Close()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := newApp(t, db, &sync.Map{}, issuer)
	owner, _ := a.svc.BootstrapOwner(context.Background(), false)
	if dest := a.login(browser(t)); dest != "/?oidc_error=provider_unavailable" {
		t.Fatalf("destination %q", dest)
	}
	if code, _ := a.call(http.DefaultClient, "GET", "/api/v1/me", "", "Authorization", "Bearer "+owner); code != 200 {
		t.Fatalf("bearer during outage: %d", code)
	}
}

// With OIDC disabled, the browser routes do not exist and the status says so.
func TestOIDCDisabled(t *testing.T) {
	e := start(t, t.TempDir())
	if r := e.expect(200, "GET", "/api/v1/auth", "", nil); r.body["oidc_enabled"] != false || r.body["login_url"] != nil {
		t.Fatalf("status: %v", r.body)
	}
	for _, p := range []string{webauth.LoginPath, webauth.CallbackPath + "?state=x&code=y"} {
		if res := get(t, http.DefaultClient, e.srv.URL+p); res.StatusCode != 404 {
			t.Fatalf("%s: %d", p, res.StatusCode)
		}
	}
	e.expect(404, "POST", "/api/v1/auth/logout", "", nil)
}

func TestOIDCSecureCookies(t *testing.T) {
	p := newProvider(t)
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	auth := webauth.New(&webauth.Config{PublicURL: "https://cellar.example", Issuer: p.srv.URL, ClientID: testClientID,
		ClientSecret: testSecret, Subject: testSubject}, core.New(db), slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	auth.Login(rec, httptest.NewRequest("GET", webauth.LoginPath, nil))
	c := rec.Result().Cookies()
	if len(c) != 1 || c[0].Name != "__Host-cellar_oidc" || !c[0].Secure || !c[0].HttpOnly || c[0].Path != "/" || c[0].Domain != "" ||
		c[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("flow cookie: %+v", c)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, url.QueryEscape("https://cellar.example/auth/oidc/callback")) {
		t.Fatalf("redirect_uri: %s", loc)
	}
}

// Failed logins log fixed categories only: no provider payload, secret, code, state or token.
func TestOIDCLogPrivacy(t *testing.T) {
	p, a := oidcEnv(t)
	var urls []string
	for _, setup := range []func(*provider){
		func(p *provider) { p.tokenErr = leakMarker },
		func(p *provider) { p.tokenErr = "invalid_grant" },
		func(p *provider) { p.idTTL = -time.Minute },
	} {
		p.set(func(p *provider) { p.tokenErr, p.idTTL = "", time.Minute })
		p.set(setup)
		b := browser(t)
		res := get(t, b, a.srv.URL+webauth.LoginPath)
		cb := get(t, b, res.Header.Get("Location")).Header.Get("Location")
		urls = append(urls, cb)
		if dest := get(t, b, cb).Header.Get("Location"); dest != "/?oidc_error=failed" {
			t.Fatalf("destination %q", dest)
		}
	}
	logs := a.logs.String()
	if !strings.Contains(logs, "error=other") || !strings.Contains(logs, "error=invalid_grant") || !strings.Contains(logs, "reason=expired") {
		t.Fatalf("missing categories:\n%s", logs)
	}
	leaks := []string{leakMarker, testSecret, "synthetic-access", "eyJ"}
	for _, cb := range urls {
		u, _ := url.Parse(cb)
		leaks = append(leaks, u.Query().Get("code"), u.Query().Get("state"))
	}
	for _, s := range leaks {
		if strings.Contains(logs, s) {
			t.Errorf("log contains %q:\n%s", s, logs)
		}
	}

	// A discovery failure whose body echoes provider text is logged as a category too.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, leakMarker, http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	db, _ := store.Open(context.Background(), t.TempDir())
	t.Cleanup(func() { db.Close() })
	b := newApp(t, db, &sync.Map{}, bad.URL)
	if dest := b.login(browser(t)); dest != "/?oidc_error=provider_unavailable" {
		t.Fatalf("destination %q", dest)
	}
	if logs := b.logs.String(); strings.Contains(logs, leakMarker) || !strings.Contains(logs, "provider discovery failed") {
		t.Fatalf("discovery log:\n%s", logs)
	}
}

// Discovered endpoints must pass the transport policy, and the token request never follows a redirect.
func TestOIDCEndpointPolicy(t *testing.T) {
	for name, meta := range map[string]map[string]any{
		"http token endpoint off loopback": {"token_endpoint": "http://id.example/token"},
		"credentials in JWKS URL":          {"jwks_uri": "https://user:pw@id.example/jwks"},
		"fragment in authorize URL":        {"authorization_endpoint": "https://id.example/authorize#x"},
	} {
		p, a := oidcEnv(t)
		p.set(func(p *provider) { p.meta = meta })
		if dest := a.login(browser(t)); dest != "/?oidc_error=provider_unavailable" {
			t.Errorf("%s: destination %q", name, dest)
		}
		if !strings.Contains(a.logs.String(), "reason=unsafe_endpoint") {
			t.Errorf("%s: logs %s", name, a.logs.String())
		}
	}

	p, a := oidcEnv(t)
	var moved sync.Map
	p.srv.Config.Handler.(*http.ServeMux).HandleFunc("POST /token-moved", func(w http.ResponseWriter, r *http.Request) {
		moved.Store("hit", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusBadRequest)
	})
	p.srv.Config.Handler.(*http.ServeMux).HandleFunc("POST /token-redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, p.srv.URL+"/token-moved", http.StatusTemporaryRedirect)
	})
	p.set(func(p *provider) { p.meta = map[string]any{"token_endpoint": p.srv.URL + "/token-redirect?tenant=a"} })
	if dest := a.login(browser(t)); dest != "/?oidc_error=provider_unavailable" {
		t.Fatalf("redirected token request: destination %q", dest)
	}
	if _, hit := moved.Load("hit"); hit {
		t.Fatal("token request followed a redirect")
	}
}
