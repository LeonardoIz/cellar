package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

const testPassword = "correct horse battery"

// signInApp is Cellar as serve starts it with the given sign-in configuration and no bootstrap.
func signInApp(t *testing.T, cfg *webauth.Config) *app {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc, logs := core.New(db), &lockedBuffer{}
	for range 2 { // idempotent
		if err := svc.EnsureOwner(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return newAppWith(t, db, &sync.Map{}, cfg, httptest.NewUnstartedServer(nil), svc, slog.New(slog.NewTextHandler(logs, nil)), logs)
}

func passwordApp(t *testing.T) (*app, *http.Client) {
	a := signInApp(t, &webauth.Config{Username: "leo", Password: testPassword})
	b := browser(t)
	if code, body := a.call(b, "POST", "/api/v1/auth/login", `{"username":"leo","password":"`+testPassword+`"}`, "Origin", a.srv.URL); code != 200 || body["expires_at"] == nil {
		t.Fatalf("login: %d %v", code, body)
	}
	return a, b
}

func TestPasswordSignIn(t *testing.T) {
	a, b := passwordApp(t)
	if code, me := a.call(b, "GET", "/api/v1/me", ""); code != 200 || me["kind"] != "owner" {
		t.Fatalf("me: %d %v", code, me)
	}
	if code, st := a.call(b, "GET", "/api/v1/auth", ""); code != 200 || st["password_enabled"] != true || st["oidc_enabled"] != false || st["session"] == nil {
		t.Fatalf("status: %d %v", code, st)
	}
	if res := get(t, b, a.srv.URL+webauth.LoginPath); res.StatusCode != 404 {
		t.Fatalf("OIDC login without OIDC: %d", res.StatusCode)
	}
	if code, _ := a.call(b, "POST", "/api/v1/auth/logout", "", "Origin", a.srv.URL); code != 204 {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := a.call(b, "GET", "/api/v1/me", ""); code != 401 {
		t.Fatalf("after logout: %d", code)
	}
}

func TestPasswordSignInRefusals(t *testing.T) {
	a, _ := passwordApp(t)
	b := browser(t)
	good := `{"username":"leo","password":"` + testPassword + `"}`
	if code, out := a.call(b, "POST", "/api/v1/auth/login", good, "Origin", "https://evil.example"); code != 403 || !strings.Contains(out["error"].(map[string]any)["message"].(string), "open Cellar at "+a.srv.URL) {
		t.Fatalf("foreign origin: %d %v", code, out)
	}
	for i := range 10 {
		body := `{"username":"leo","password":"wrong"}`
		if i%2 == 1 {
			body = `{"username":"someone","password":"` + testPassword + `"}`
		}
		if code, _ := a.call(b, "POST", "/api/v1/auth/login", body, "Origin", a.srv.URL); code != 401 {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	if code, _ := a.call(b, "POST", "/api/v1/auth/login", good, "Origin", a.srv.URL); code != 429 {
		t.Fatalf("after 10 failures: %d", code)
	}
	if sessionCookie(t, b, a.srv.URL) != "" {
		t.Fatal("a refused sign-in set a session")
	}
	if l := a.logs.String(); strings.Contains(l, testPassword) || strings.Contains(l, "someone") {
		t.Fatalf("credentials in the log: %s", l)
	}
}

// The owner is named by username, which the provider reveals only through userinfo.
func TestOIDCUsername(t *testing.T) {
	p := newProvider(t)
	a := signInApp(t, &webauth.Config{Issuer: p.srv.URL, ClientID: testClientID, ClientSecret: testSecret, OIDCUsername: "leo"})
	p.set(func(p *provider) { p.username = "leo" })
	if dest := a.login(browser(t)); dest != "/" {
		t.Fatalf("destination %q", dest)
	}
	if got := p.lastAuth.Get("scope"); got != "openid profile" {
		t.Fatalf("scope %q", got)
	}
	for _, other := range []string{"Leo", "eve", ""} {
		p.set(func(p *provider) { p.username = other })
		if dest := a.login(browser(t)); dest != "/?oidc_error=not_owner" {
			t.Fatalf("%q: destination %q", other, dest)
		}
	}
}

// A sign-in returns to the view it started from, and only to a view of this origin.
func TestOIDCReturnsToView(t *testing.T) {
	_, a := oidcEnv(t)
	for back, want := range map[string]string{
		"/connect#client_id=a&redirect_uri=http%3A%2F%2Flocalhost%2Fcb": "/connect#client_id=a&redirect_uri=http%3A%2F%2Flocalhost%2Fcb",
		"/p/harbor/documents/x/r2":                                      "/p/harbor/documents/x/r2",
		"//evil.example":                                                "/", "https://evil.example": "/", "/evil": "/", "/\\evil.example": "/", "/p/../../evil": "/", "/p//evil\r\nx": "/",
		"/auth/oidc/login": "/", "/p/a?oidc_error=x": "/", "/p/" + strings.Repeat("a", 4096): "/", "": "/",
	} {
		b := browser(t)
		res := get(t, b, a.srv.URL+webauth.LoginPath+"?back="+url.QueryEscape(back))
		res = get(t, b, res.Header.Get("Location"))
		if got := get(t, b, res.Header.Get("Location")).Header.Get("Location"); got != want {
			t.Errorf("%.60q returned to %q", back, got)
		}
	}
}

// oauthClient connects the official SDK's client, which discovers, registers and signs in
// by itself. decide answers for the owner with the consent page's calls.
func oauthClient(t *testing.T, a *app, decide func(query string) string) (*mcp.ClientSession, error) {
	t.Helper()
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "SDK agent", RedirectURIs: []string{"http://127.0.0.1:1/callback"}}},
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			res := get(t, browser(t), args.URL)
			loc := res.Header.Get("Location")
			query, ok := strings.CutPrefix(loc, "/connect#")
			if res.StatusCode != http.StatusSeeOther || !ok {
				t.Fatalf("authorize: %d %q", res.StatusCode, loc)
			}
			to, err := url.Parse(decide(query))
			if err != nil || to.Host != "127.0.0.1:1" || to.Path != "/callback" {
				t.Fatalf("redirect %v %v", to, err)
			}
			q := to.Query()
			if e := q.Get("error"); e != "" {
				return nil, auth.ErrOAuth
			}
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return mcp.NewClient(&mcp.Implementation{Name: "sdk", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: a.srv.URL + "/mcp", OAuthHandler: h, DisableStandaloneSSE: true}, nil)
}

func TestMCPSignIn(t *testing.T) {
	a, b := passwordApp(t)
	origin := []string{"Origin", a.srv.URL}
	for _, slug := range []string{"seen"} {
		if code, _ := a.call(b, "POST", "/api/v1/projects", `{"slug":"`+slug+`","name":"`+slug+`"}`, origin...); code != 201 {
			t.Fatal(code)
		}
	}
	var revoked atomic.Bool
	decide := func(extra string) func(string) string {
		return func(query string) string {
			code, info := a.call(b, "GET", "/api/v1/oauth/request?request="+url.QueryEscape(query), "")
			if code != 200 || info["client_name"] != "SDK agent" {
				t.Fatalf("request: %d %v", code, info)
			}
			answer := extra
			if revoked.Load() {
				answer = `"allow":false`
			}
			code, out := a.call(b, "POST", "/api/v1/oauth/decision", `{"request":"`+query+`",`+answer+`}`, origin...)
			if code != 200 {
				t.Fatalf("decision: %d %v", code, out)
			}
			return out["redirect_to"].(string)
		}
	}
	if _, err := oauthClient(t, a, decide(`"allow":false`)); err == nil {
		t.Fatal("connected although the owner refused")
	}
	if _, out := a.call(b, "GET", "/api/v1/clients", ""); len(out["clients"].([]any)) != 0 {
		t.Fatalf("a refusal left a client: %v", out)
	}

	cs, err := oauthClient(t, a, decide(`"allow":true,"name":"Laptop","access":"read"`))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(cs *mcp.ClientSession, project string) string {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "context", Arguments: map[string]any{"project": project}})
		if err != nil {
			return "refused: " + err.Error()
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if got := call(cs, "seen"); !strings.Contains(got, `"slug":"seen"`) {
		t.Fatalf("project: %s", got)
	}
	write := map[string]any{"name": "findings.record", "arguments": map[string]any{"project": "seen", "title": "x"}}
	if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "execute", Arguments: write}); err != nil || !res.IsError {
		t.Fatalf("read-only write: %v %v", res, err)
	}
	_, out := a.call(b, "GET", "/api/v1/clients", "")
	clients := out["clients"].([]any)
	if len(clients) != 1 || clients[0].(map[string]any)["name"] != "Laptop" || clients[0].(map[string]any)["access"] != "read" {
		t.Fatalf("clients: %v", clients)
	}
	id := clients[0].(map[string]any)["id"].(string)

	// Signing in again as the same client keeps one identity and its access.
	again, err := oauthClient(t, a, decide(`"allow":true,"client_id":"`+id+`"`))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if got := call(again, "seen"); !strings.Contains(got, `"slug":"seen"`) {
		t.Fatalf("same client: %s", got)
	}
	if _, out := a.call(b, "GET", "/api/v1/clients", ""); len(out["clients"].([]any)) != 1 {
		t.Fatalf("clients after reconnecting: %v", out)
	}

	// Revoking the client ends every sign-in at the next request.
	if code, _ := a.call(b, "DELETE", "/api/v1/clients/"+id, "", origin...); code != 204 {
		t.Fatal(code)
	}
	revoked.Store(true) // the client asks to sign in again; the owner refuses
	for _, s := range []*mcp.ClientSession{cs, again} {
		if _, err := s.ListTools(context.Background(), nil); err == nil {
			t.Error("a revoked client still works")
		}
	}
}

func TestMCPSignInOffWithoutPublicURL(t *testing.T) {
	e := start(t, t.TempDir())
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", "/oauth/authorize"} {
		if res := get(t, http.DefaultClient, e.srv.URL+p); res.StatusCode != 404 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
}
