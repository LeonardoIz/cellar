package oauthserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

const (
	origin   = "https://cellar.example"
	callback = "http://127.0.0.1:4000/cb"
)

var verifier = strings.Repeat("v", 43)

type fixture struct {
	*testing.T
	s     *Server
	svc   *core.Service
	owner core.Principal
}

func setup(t *testing.T) *fixture {
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := core.New(db)
	if err := svc.EnsureOwner(context.Background()); err != nil {
		t.Fatal(err)
	}
	owner, err := svc.Owner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t, New(origin, svc, slog.New(slog.NewTextHandler(io.Discard, nil))), svc, owner}
}

func (f *fixture) register(body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	f.s.Register(rec, httptest.NewRequest("POST", RegisterPath, strings.NewReader(body)))
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *fixture) query(id string) url.Values {
	sum := sha256.Sum256([]byte(verifier))
	return url.Values{"client_id": {id}, "redirect_uri": {callback}, "response_type": {"code"}, "state": {"s1"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {origin + "/mcp"}}
}

func (f *fixture) token(v url.Values) (int, map[string]any) {
	r := httptest.NewRequest("POST", TokenPath, strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.s.Token(rec, r)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// code approves a request for a new client and returns the exchange that would redeem it.
func (f *fixture) code(id string) url.Values {
	f.Helper()
	req, err := f.s.Parse(f.query(id))
	if err != nil {
		f.Fatal(err)
	}
	to, err := f.s.Approve(context.Background(), f.owner, req, core.OAuthApproval{Name: "Agent", Access: core.AccessProjects})
	if err != nil {
		f.Fatal(err)
	}
	u, _ := url.Parse(to)
	q := u.Query()
	if q.Get("state") != "s1" || q.Get("iss") != origin || q.Get("code") == "" || !strings.HasPrefix(to, callback+"?") {
		f.Fatalf("redirect %s", to)
	}
	return url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "client_id": {id}, "redirect_uri": {callback}, "code_verifier": {verifier}}
}

func (f *fixture) client() string {
	f.Helper()
	code, out := f.register(`{"client_name":"Agent","redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"client_secret_basic"}`)
	if code != http.StatusCreated || out["token_endpoint_auth_method"] != "none" || out["client_secret"] != nil {
		f.Fatalf("register: %d %v", code, out)
	}
	return out["client_id"].(string)
}

func TestRegistrationTrailingData(t *testing.T) {
	f := setup(t)
	for _, tail := range []string{"{}", "garbage", strings.Repeat(" ", maxBody)} {
		if code, out := f.register(`{"redirect_uris":["https://example.org/cb"]}` + tail); code != 400 || out["error"] != "invalid_client_metadata" {
			t.Errorf("trailing %.10q: %d %v", tail, code, out)
		}
	}
}

func TestRedirectPolicy(t *testing.T) {
	f := setup(t)
	for _, u := range []string{"https://claude.ai/api/mcp/auth_callback", "http://localhost:3000/cb", "http://127.0.0.1/cb", "http://[::1]:9/cb", "cursor://anysphere.cursor/cb", "com.example.app:/cb"} {
		if code, out := f.register(`{"redirect_uris":["` + u + `"]}`); code != 201 {
			t.Errorf("%s refused: %v", u, out)
		}
	}
	for _, u := range []string{"http://evil.example/cb", "javascript:alert(1)", "javascript://x/%0aalert(1)", "JavaScript://x", "data:text/html,x", "file:///etc", "https://u:p@x.example/", "https://x.example/#f", "https:///x", "/cb", "", "https://x.example/a b"} {
		if code, _ := f.register(`{"redirect_uris":["` + u + `"]}`); code != 400 {
			t.Errorf("%s accepted", u)
		}
	}
	for _, body := range []string{`{}`, `[]`, `{"redirect_uris":[]}`, `{"client_name":"a\nb","redirect_uris":["https://x.example/"]}`, `{"redirect_uris":["https://x.example/` + strings.Repeat("a", 600) + `"]}`} {
		if code, _ := f.register(body); code != 400 {
			t.Errorf("%.60s accepted", body)
		}
	}
}

func TestAuthorizeRefusals(t *testing.T) {
	f := setup(t)
	id := f.client()
	forged := registration{Name: "x", Redirects: []string{"javascript://x"}}.id()
	for name, change := range map[string]func(url.Values){
		"unknown client":   func(q url.Values) { q.Set("client_id", "nope") },
		"forged client":    func(q url.Values) { q.Set("client_id", forged); q.Set("redirect_uri", "javascript://x") },
		"other path":       func(q url.Values) { q.Set("redirect_uri", "http://127.0.0.1:4000/other") },
		"other host":       func(q url.Values) { q.Set("redirect_uri", "http://localhost:4000/cb") },
		"no PKCE":          func(q url.Values) { q.Del("code_challenge") },
		"plain PKCE":       func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"token response":   func(q url.Values) { q.Set("response_type", "token") },
		"another resource": func(q url.Values) { q.Set("resource", "https://other.example/mcp") },
		"repeated":         func(q url.Values) { q.Add("redirect_uri", callback) },
	} {
		q := f.query(id)
		change(q)
		rec := httptest.NewRecorder()
		f.s.Authorize(rec, httptest.NewRequest("GET", AuthorizePath+"?"+q.Encode(), nil))
		if rec.Code != 400 || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d to %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	req, _ := f.s.Parse(f.query(id))
	if _, err := f.s.Approve(context.Background(), core.Principal{ID: "c", Kind: core.KindClient}, req, core.OAuthApproval{Name: "x"}); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("a client approved: %v", err)
	}
	if to := f.s.Deny(req); !strings.Contains(to, "error=access_denied") || strings.Contains(to, "code=") {
		t.Fatalf("deny: %s", to)
	}
}

func TestCodeExchange(t *testing.T) {
	f := setup(t)
	id := f.client()
	for name, change := range map[string]func(url.Values){
		"wrong verifier": func(v url.Values) { v.Set("code_verifier", strings.Repeat("w", 43)) },
		"no verifier":    func(v url.Values) { v.Del("code_verifier") },
		"other client":   func(v url.Values) { v.Set("client_id", id+"x") },
		"other redirect": func(v url.Values) { v.Set("redirect_uri", callback+"x") },
	} {
		v := f.code(id)
		change(v)
		if code, out := f.token(v); code != 400 || out["error"] != "invalid_grant" {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	v := f.code(id)
	now := time.Now()
	f.s.now = func() time.Time { return now.Add(codeTTL + time.Second) }
	if code, _ := f.token(v); code != 400 {
		t.Error("expired code accepted")
	}
	f.s.now = time.Now
	if c, _ := f.svc.ListClients(context.Background(), f.owner); len(c) != 0 {
		t.Fatalf("failed exchanges created clients: %v", c)
	}

	v = f.code(id)
	code, out := f.token(v)
	if code != 200 || out["token_type"] != "Bearer" || out["expires_in"] != 3600.0 {
		t.Fatalf("exchange: %d %v", code, out)
	}
	if code, _ := f.token(v); code != 400 {
		t.Error("code accepted twice")
	}
	access := out["access_token"].(string)
	if p, err := f.svc.AuthenticateMCP(context.Background(), access); err != nil || p.Name != "Agent" || p.IsOwner() {
		t.Fatalf("access token: %+v %v", p, err)
	}
	// It is issued for /mcp alone.
	if _, err := f.svc.Authenticate(context.Background(), access); !errors.Is(err, core.ErrUnauthenticated) {
		t.Fatalf("REST accepted an MCP token: %v", err)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {id}, "refresh_token": {out["refresh_token"].(string)}}
	if code, out = f.token(refresh); code != 200 || out["access_token"] == access {
		t.Fatalf("refresh: %d", code)
	}
	refresh.Set("client_id", "other")
	if code, _ := f.token(refresh); code != 400 {
		t.Error("refresh accepted for another client")
	}
	if code, out := f.token(url.Values{"grant_type": {"password"}}); code != 400 || out["error"] != "unsupported_grant_type" {
		t.Errorf("password grant: %d %v", code, out)
	}
}
