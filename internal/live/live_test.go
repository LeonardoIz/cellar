package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/httpapi"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

type env struct {
	t      *testing.T
	ctx    context.Context
	svc    *core.Service
	arts   *core.Artifacts
	hub    *live.Hub
	srv    *httptest.Server
	owner  core.Principal
	token  string // owner
	client string // a client token
	cid    string
}

func setup(t *testing.T, tune ...func(*live.Hub)) *env {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := live.New(svc, log)
	for _, f := range tune {
		f(hub)
	}
	sem, _ := semantic.NewManager(svc, nil) // an empty catalog is always valid
	arts := testArtifacts(t, svc)
	e := &env{t: t, ctx: ctx, svc: svc, arts: arts, hub: hub, srv: httptest.NewServer(httpapi.Handler(svc, arts, nil, db, hub, webauth.New(nil, svc, log), sem, log))}
	t.Cleanup(func() { hub.Close(); e.srv.Close(); db.Close() })
	if e.token, err = svc.BootstrapOwner(ctx, false); err != nil {
		t.Fatal(err)
	}
	if e.owner, err = svc.Authenticate(ctx, e.token); err != nil {
		t.Fatal(err)
	}
	c, token, err := svc.CreateClient(ctx, e.owner, "Agent", core.AccessProjects)
	if err != nil {
		t.Fatal(err)
	}
	e.client, e.cid = token, c.ID
	return e
}

func (e *env) url() string { return "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/api/v1/live" }

// dial opens a same-origin stream and sends the auth message with token.
func (e *env) dial(token string) *websocket.Conn {
	e.t.Helper()
	c, _, err := websocket.Dial(e.ctx, e.url(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {e.srv.URL}}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.CloseNow() })
	if err := c.Write(e.ctx, websocket.MessageText, []byte(`{"type":"auth","token":"`+token+`"}`)); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// subscribe dials as the owner and waits for ready.
func (e *env) subscribe() *websocket.Conn {
	e.t.Helper()
	c := e.dial(e.token)
	if m := next(e.t, c); m["type"] != "ready" {
		e.t.Fatalf("want ready, got %v", m)
	}
	return c
}

func next(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	// Notices carry identifiers only: no titles, bodies, names or tokens.
	for k := range m {
		if !strings.Contains(" type kind project_id object_id artifact_id revision ", " "+k+" ") {
			t.Fatalf("unexpected field %q in %s", k, b)
		}
	}
	return m
}

// closed waits for the server to close c and returns the close code.
func closed(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, b, err := c.Read(ctx); err != nil {
			code := websocket.CloseStatus(err)
			if code == -1 {
				t.Fatalf("want a close frame, got %v", err)
			}
			return code
		} else if !strings.Contains(string(b), `"change"`) {
			t.Fatalf("unexpected message %s", b)
		}
	}
}

func (e *env) rest(method, path, token string, body string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+"/api/v1"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		e.t.Fatalf("%s %s: %d", method, path, res.StatusCode)
	}
}

func TestOriginAndAuthentication(t *testing.T) {
	e := setup(t)
	for name, origin := range map[string]string{"missing": "", "cross-site": "https://evil.example"} {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		_, res, err := websocket.Dial(e.ctx, e.url(), &websocket.DialOptions{HTTPHeader: h})
		if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s origin: want 403, got %v %v", name, res, err)
		}
	}
	// A plain GET without the upgrade is refused before any token is read.
	if res, err := http.Get(e.srv.URL + "/api/v1/live"); err != nil || res.StatusCode < 400 {
		t.Fatalf("plain GET: %v %v", res, err)
	}

	for name, tc := range map[string]struct {
		token string
		want  websocket.StatusCode
	}{
		"unknown token": {"cellar_nope", live.CloseUnauthenticated},
		"client token":  {e.client, live.CloseForbidden},
	} {
		if got := closed(t, e.dial(tc.token)); got != tc.want {
			t.Fatalf("%s: close %d, want %d", name, got, tc.want)
		}
	}

	// The first message must be the auth message, and it must come in time.
	c, _, err := websocket.Dial(e.ctx, e.url(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {e.srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	c.Write(e.ctx, websocket.MessageText, []byte(`{"type":"hello"}`))
	if got := closed(t, c); got != websocket.StatusPolicyViolation {
		t.Fatalf("wrong first message: close %d", got)
	}
}

func TestSilentConnectionIsDropped(t *testing.T) {
	e := setup(t, func(h *live.Hub) { h.AuthTimeout = 50 * time.Millisecond })
	c, _, err := websocket.Dial(e.ctx, e.url(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {e.srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("want the server to drop a silent connection, got %v", err)
	}
}

// Writes over REST, MCP and the shared service all reach the owner, after commit, as identifiers only.
func TestNoticesFromEveryAdapter(t *testing.T) {
	e := setup(t)
	c := e.subscribe()

	e.rest("POST", "/projects", e.token, `{"slug":"lab","name":"Lab"}`)
	if m := next(t, c); m["type"] != "change" || m["kind"] != "projects" {
		t.Fatalf("project: %v", m)
	}
	p, err := e.svc.GetProject(e.ctx, e.owner, "lab")
	if err != nil {
		t.Fatal(err)
	}
	e.rest("PUT", "/clients/"+e.cid+"/access", e.token, `{"access":"full"}`)
	if m := next(t, c); m["kind"] != "clients" {
		t.Fatalf("access: %v", m)
	}

	// An MCP client writes; an idempotent retry writes nothing and announces nothing.
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(e.ctx,
		&mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer(e.client)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	args := map[string]any{"name": "findings.record", "arguments": map[string]any{
		"project": "lab", "title": "Secret finding title", "idempotency_key": "k1"}}
	var obj core.Object
	for range 2 {
		res, err := cs.CallTool(e.ctx, &mcp.CallToolParams{Name: "execute", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("mcp: %v %v", err, res)
		}
		json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &obj)
	}
	if m := next(t, c); m["kind"] != "objects" || m["project_id"] != p.ID || m["object_id"] != obj.ID || m["revision"] != 1.0 {
		t.Fatalf("mcp write: %v", m)
	}

	// The shared service, as any other adapter would call it.
	if _, err := e.svc.UpdateObject(e.ctx, e.owner, "lab", obj.ID, "", 1, core.Draft{Title: "Edited", Body: "private body"}); err != nil {
		t.Fatal(err)
	}
	if m := next(t, c); m["object_id"] != obj.ID || m["revision"] != 2.0 {
		t.Fatalf("service write: %v", m)
	}
	// An artifact upload by another client is announced once, even when retried with its key.
	var art core.Artifact
	for range 2 {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/projects/lab/artifacts?filename=chart.png", strings.NewReader("secret bytes"))
		req.Header.Set("Authorization", "Bearer "+e.client)
		req.Header.Set("Idempotency-Key", "upload-1")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusCreated {
			t.Fatalf("upload: %v %v", res, err)
		}
		json.NewDecoder(res.Body).Decode(&art)
		res.Body.Close()
	}
	if m := next(t, c); m["kind"] != "artifacts" || m["project_id"] != p.ID || m["artifact_id"] != art.ID || m["revision"] != 1.0 {
		t.Fatalf("artifact upload: %v", m)
	}
	if _, err := e.arts.Update(e.ctx, e.owner, "lab", art.ID, "", 1, core.ArtifactInput{Filename: "chart.png"}, strings.NewReader("v2")); err != nil {
		t.Fatal(err)
	}
	if m := next(t, c); m["artifact_id"] != art.ID || m["revision"] != 2.0 {
		t.Fatalf("artifact update: %v", m)
	}
	if _, err := e.arts.Update(e.ctx, e.owner, "lab", art.ID, "", 1, core.ArtifactInput{Filename: "chart.png"}, strings.NewReader("stale")); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale artifact update: %v", err)
	}

	// A refused write announces nothing: the next notice is the revocation.
	if _, err := e.svc.UpdateObject(e.ctx, e.owner, "lab", obj.ID, "", 1, core.Draft{Title: "Stale"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	e.rest("DELETE", "/clients/"+e.cid, e.token, "")
	if m := next(t, c); m["kind"] != "clients" {
		t.Fatalf("revoke: %v", m)
	}
}

func TestRotationEndsTheStream(t *testing.T) {
	e := setup(t, func(h *live.Hub) { h.RecheckEvery = 200 * time.Millisecond })
	c := e.subscribe()
	if _, err := e.svc.BootstrapOwner(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	// The next notice is checked against the rotated token and never sent.
	if _, err := e.svc.CreateProject(e.ctx, e.owner, "after", "After"); err != nil {
		t.Fatal(err)
	}
	if got := closed(t, c); got != live.CloseUnauthenticated {
		t.Fatalf("close %d", got)
	}

	// Without writes, the periodic check notices a rotation done by another process.
	e.token, _ = e.svc.BootstrapOwner(e.ctx, true)
	c = e.subscribe()
	if _, err := e.svc.BootstrapOwner(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := closed(t, c); got != live.CloseUnauthenticated {
		t.Fatalf("idle stream: close %d", got)
	}
}

// The server's read and write timeouts, meant for plain requests, must not cut a stream.
func TestStreamOutlivesServerTimeouts(t *testing.T) {
	e := setup(t)
	srv := httptest.NewUnstartedServer(e.srv.Config.Handler)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	srv.Start()
	defer srv.Close()
	e.srv = srv
	c := e.subscribe()
	time.Sleep(300 * time.Millisecond)
	if _, err := e.svc.CreateProject(e.ctx, e.owner, "late", "Late"); err != nil {
		t.Fatal(err)
	}
	if m := next(t, c); m["kind"] != "projects" {
		t.Fatalf("%v", m)
	}
}

func TestShutdownClosesStreams(t *testing.T) {
	e := setup(t)
	c := e.subscribe()
	e.hub.Close()
	if got := closed(t, c); got != websocket.StatusGoingAway {
		t.Fatalf("close %d", got)
	}
	if got := closed(t, e.dial(e.token)); got != websocket.StatusTryAgainLater {
		t.Fatalf("after shutdown: close %d", got)
	}
}

func TestSubscriberLimit(t *testing.T) {
	e := setup(t)
	for range live.MaxSubscribers {
		e.subscribe()
	}
	if got := closed(t, e.dial(e.token)); got != websocket.StatusTryAgainLater {
		t.Fatalf("close %d", got)
	}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func testArtifacts(t *testing.T, svc *core.Service) *core.Artifacts {
	t.Helper()
	bs, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arts, err := core.NewArtifacts(svc, bs, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return arts
}
