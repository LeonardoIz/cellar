package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
	"github.com/LeonardoIz/cellar/internal/embeddings"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/mcpserver"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

type env struct {
	t   *testing.T
	dir string
	db  *store.DB
	srv *httptest.Server
	// grants is the artifact origin's delivery, nil unless start enabled it.
	grants *delivery.Delivery
	// embedder is the only profile, "fake", of the semantic catalog. It never leaves the process.
	embedder *fakeEmbedder
	sem      *semantic.Manager
	svc      *core.Service
	// seen records every REST exchange checked against the OpenAPI contract.
	seen sync.Map
}

// start opens dir (creating it on first use) and serves the API on a loopback ephemeral port.
// An artifactOrigin enables grant issuing for that artifact origin.
func start(t *testing.T, dir string, artifactOrigin ...string) *env {
	t.Helper()
	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &env{t: t, dir: dir, db: db}
	svc := core.New(db)
	e.svc = svc
	arts := newArtifacts(t, svc, testArtifactLimit)
	if len(artifactOrigin) > 0 {
		e.grants = newDelivery(t, arts, artifactOrigin[0])
	}
	e.embedder = &fakeEmbedder{}
	e.sem = must(semantic.NewManager(svc, map[string]embeddings.Embedder{"fake": e.embedder}))
	e.srv = httptest.NewServer(conformance(t, &e.seen, Handler(svc, arts, e.grants, db, live.New(svc, log), webauth.New(nil, svc, log), e.sem, log)))
	t.Cleanup(e.stop)
	return e
}

func (e *env) stop() {
	e.srv.Close()
	e.sem.Close()
	e.svc.Close()
	e.db.Close()
}

func (e *env) bootstrap() string {
	token, err := core.New(e.db).BootstrapOwner(context.Background(), false)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

type response struct {
	status int
	body   map[string]any
	header http.Header
}

func (e *env) do(method, path, token string, body any) response {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		buf, _ := json.Marshal(b)
		rd = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	r := response{status: res.StatusCode, header: res.Header}
	raw, _ := io.ReadAll(res.Body)
	if len(raw) > 0 && strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &r.body); err != nil {
			e.t.Fatalf("%s %s: bad JSON %q", method, path, raw)
		}
	}
	return r
}

func (e *env) expect(want int, method, path, token string, body any) response {
	e.t.Helper()
	r := e.do(method, path, token, body)
	if r.status != want {
		e.t.Fatalf("%s %s = %d %v, want %d", method, path, r.status, r.body, want)
	}
	return r
}

func projectSlugs(r response) []string {
	out := []string{}
	for _, p := range r.body["projects"].([]any) {
		out = append(out, p.(map[string]any)["slug"].(string))
	}
	return out
}

func TestHealth(t *testing.T) {
	e := start(t, t.TempDir())
	r := e.expect(200, "GET", "/health", "", nil)
	if r.body["status"] != "ok" {
		t.Fatalf("health = %v", r.body)
	}
}

// Only the owner reads the version and when each client was last used.
func TestLastUsedAndVersion(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Client A", "access": "full"}).body
	token := c["token"].(string)
	listed := func() map[string]any {
		return e.expect(200, "GET", "/api/v1/clients", owner, nil).body["clients"].([]any)[0].(map[string]any)
	}
	if got, ok := listed()["last_used_at"]; ok {
		t.Fatalf("before any use: %v", got)
	}
	if me := e.expect(200, "GET", "/api/v1/me", token, nil).body; me["version"] != nil || me["last_used_at"] != nil {
		t.Fatalf("client me = %v", me)
	}
	e.svc.Close() // waits for the write
	if got := listed()["last_used_at"]; got == nil {
		t.Fatal("no use recorded")
	}
	e.expect(403, "GET", "/api/v1/clients", token, nil)
	if me := e.expect(200, "GET", "/api/v1/me", owner, nil).body; me["version"] != mcpserver.Version {
		t.Fatalf("owner me = %v", me)
	}
	for _, path := range []string{"/health", "/api/v1/auth"} {
		if body := e.expect(200, "GET", path, "", nil).body; strings.Contains(fmt.Sprint(body), mcpserver.Version) {
			t.Fatalf("%s reveals the version: %v", path, body)
		}
	}
}

func TestOwnerWorkflowSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	e := start(t, dir)
	owner := e.bootstrap()

	me := e.expect(200, "GET", "/api/v1/me", owner, nil)
	if me.body["kind"] != "owner" {
		t.Fatalf("me = %v", me.body)
	}
	a := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Client A", "access": "projects"}).body
	aID := a["client"].(map[string]any)["id"].(string)
	aToken := a["token"].(string)
	b := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Client B", "access": "projects"}).body
	bToken := b["token"].(string)
	if aToken == bToken || !strings.HasPrefix(aToken, "cellar_") {
		t.Fatalf("tokens not distinct: %q %q", aToken, bToken)
	}

	p := e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor-survey", "name": "Harbor survey"}).body
	pID := p["id"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "private", "name": "Private"})

	e.expect(204, "PUT", "/api/v1/clients/"+aID+"/access", owner, map[string]string{"access": "read"})

	// Restart on the same data directory.
	e.stop()
	e = start(t, dir)

	e.expect(200, "GET", "/api/v1/me", owner, nil)
	if got := projectSlugs(e.expect(200, "GET", "/api/v1/projects", owner, nil)); len(got) != 2 {
		t.Fatalf("owner sees %v after restart", got)
	}
	for _, token := range []string{aToken, bToken} {
		if got := projectSlugs(e.expect(200, "GET", "/api/v1/projects", token, nil)); len(got) != 2 {
			t.Fatalf("client sees %v after restart", got)
		}
	}
	e.expect(200, "GET", "/api/v1/projects/"+pID, aToken, nil)
	clients := e.expect(200, "GET", "/api/v1/clients", owner, nil).body["clients"].([]any)
	if len(clients) != 2 {
		t.Fatalf("clients after restart = %v", clients)
	}
	if c := clients[0].(map[string]any); c["access"] != "read" || clients[1].(map[string]any)["access"] != "projects" {
		t.Fatalf("access after restart = %v", clients)
	}
}

func TestAuthorizationAndImmediateRevocation(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Client A", "access": "projects"}).body
	cID := c["client"].(map[string]any)["id"].(string)
	token := c["token"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "demo", "name": "Demo"})

	// Clients cannot administer.
	e.expect(403, "POST", "/api/v1/clients", token, map[string]string{"name": "X"})
	e.expect(403, "GET", "/api/v1/clients", token, nil)
	e.expect(403, "DELETE", "/api/v1/clients/"+cID, token, nil)
	e.expect(403, "POST", "/api/v1/projects", token, map[string]string{"slug": "x", "name": "X"})
	e.expect(403, "PUT", "/api/v1/clients/"+cID+"/access", token, map[string]string{"access": "full"})

	// A change of access applies on the next request.
	finding := map[string]any{"type": "finding", "title": "Found"}
	e.expect(201, "POST", "/api/v1/projects/demo/objects", token, finding)
	e.expect(403, "GET", "/api/v1/global/entries", token, nil)
	e.expect(204, "PUT", "/api/v1/clients/"+cID+"/access", owner, map[string]string{"access": "read"})
	r := e.expect(403, "POST", "/api/v1/projects/demo/objects", token, finding)
	if !strings.Contains(fmt.Sprint(r.body), "read-only access") {
		t.Fatalf("refused write: %v", r.body)
	}
	e.expect(200, "GET", "/api/v1/global/entries", token, nil)
	e.expect(400, "PUT", "/api/v1/clients/"+cID+"/access", owner, map[string]string{"access": "none"})

	// Revoke the credential: the very next request fails.
	e.expect(204, "DELETE", "/api/v1/clients/"+cID, owner, nil)
	for _, path := range []string{"/api/v1/me", "/api/v1/projects", "/api/v1/projects/demo"} {
		r := e.expect(401, "GET", path, token, nil)
		if !strings.Contains(r.header.Get("WWW-Authenticate"), "invalid_token") {
			t.Fatalf("missing WWW-Authenticate: %v", r.header)
		}
	}
	e.expect(409, "PUT", "/api/v1/clients/"+cID+"/access", owner, map[string]string{"access": "read"})
	e.expect(404, "DELETE", "/api/v1/clients/missing", owner, nil)
	clients := e.expect(200, "GET", "/api/v1/clients", owner, nil).body["clients"].([]any)
	if clients[0].(map[string]any)["revoked_at"] == nil {
		t.Fatalf("revocation not recorded: %v", clients)
	}
}

func TestInvalidRequests(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()

	// Authentication.
	e.expect(401, "GET", "/api/v1/projects", "", nil)
	e.expect(401, "GET", "/api/v1/projects", "cellar_forged", nil)
	e.expect(401, "GET", "/api/v1/projects", owner+"x", nil)
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/projects", nil)
	req.Header.Set("Authorization", "Basic "+owner)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 401 {
		t.Fatalf("basic auth accepted: %d", res.StatusCode)
	}

	// Bodies.
	cases := []struct {
		body any
		want int
	}{
		{"", 400},
		{"{", 400},
		{`[]`, 400},
		{`{"slug":"a","name":"A","extra":1}`, 400},
		{`{"slug":"a","name":"A"}{"slug":"b"}`, 400},
		{`{"slug":1,"name":"A"}`, 400},
		{`{"slug":"Bad Slug","name":"A"}`, 400},
		{`{"slug":"ok","name":""}`, 400},
		{`{"slug":"ok","name":"` + strings.Repeat("x", maxBodyBytes) + `"}`, 413},
		{`{"slug":"ok","name":"Ok"}` + strings.Repeat(" ", maxBodyBytes), 413},
	}
	for _, c := range cases {
		r := e.do("POST", "/api/v1/projects", owner, c.body)
		if r.status != c.want || r.body["error"] == nil {
			t.Errorf("body %.40q: got %d %v, want %d with error", c.body, r.status, r.body, c.want)
		}
	}
	for _, tc := range []struct {
		contentType string
		want        int
	}{
		{"text/plain", 415}, {"application/jsonp", 415}, {"Application/JSON; charset=utf-8", 201},
	} {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/projects", strings.NewReader(`{"slug":"ok","name":"Ok"}`))
		req.Header.Set("Authorization", "Bearer "+owner)
		req.Header.Set("Content-Type", tc.contentType)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: got %d, want %d", tc.contentType, res.StatusCode, tc.want)
		}
	}
	e.expect(409, "POST", "/api/v1/projects", owner, map[string]string{"slug": "ok", "name": "Again"})
	e.expect(404, "PUT", "/api/v1/clients/missing/access", owner, map[string]string{"access": "read"})
	e.expect(400, "POST", "/api/v1/clients", owner, map[string]string{"name": "No access given"})
	e.expect(404, "GET", "/api/v1/projects/missing", owner, nil)
	e.expect(405, "PATCH", "/api/v1/projects", owner, nil)
	e.expect(404, "GET", "/api/v1/nothing", owner, nil)

	if got := projectSlugs(e.expect(200, "GET", "/api/v1/projects", owner, nil)); len(got) != 1 {
		t.Fatalf("invalid requests created projects: %v", got)
	}
}

// TestHandoffScenarioOverREST runs the two-client handoff scenario of test/acceptance up to the MCP steps.
func TestHandoffScenarioOverREST(t *testing.T) {
	dir := t.TempDir()
	e := start(t, dir)
	owner := e.bootstrap()
	client := func(name string) (string, string) {
		b := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": name, "access": "projects"}).body
		return b["client"].(map[string]any)["id"].(string), b["token"].(string)
	}
	aID, a := client("Client A")
	_, b := client("Client B")
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor-survey", "name": "Harbor survey"})
	objs := "/api/v1/projects/harbor-survey/objects"
	report := e.expect(201, "POST", objs, owner, map[string]any{"type": "document", "title": "Tide gauge review",
		"body": "## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken hourly.\n"}).body["id"].(string)
	note := e.expect(201, "POST", objs, owner, map[string]any{"type": "note", "title": "Private: ferry contact",
		"body": "Call Marisol Quint at 555-0147"}).body["id"].(string)

	// Steps 2-4: A records a finding, a decision and a handoff, each citing r1.
	cite := []map[string]any{{"object_id": report, "revision": 1, "section": "Findings"}}
	e.expect(201, "POST", objs, a, map[string]any{"type": "finding", "title": "G-7 drift is 4 mm per month", "references": cite})
	decision := e.expect(201, "POST", objs, a, map[string]any{"type": "decision", "title": "Replace gauge G-7 before March", "references": cite}).body
	handoffReq := map[string]any{"type": "handoff", "title": "Decide G-7 replacement", "references": cite,
		"fields": map[string]string{"progress": "Finding and decision recorded", "next_action": "Request quote from Brightwater Marine"}}
	handoff := e.doKeyed("POST", objs, a, "handoff-1", handoffReq)
	retry := e.doKeyed("POST", objs, a, "handoff-1", handoffReq)
	if handoff.status != 201 || retry.status != 201 || retry.body["id"] != handoff.body["id"] {
		t.Fatalf("handoff retry: %d %v / %d %v", handoff.status, handoff.body, retry.status, retry.body)
	}
	hID := handoff.body["id"].(string)

	// Step 5: the owner writes r2; a stale writer gets a conflict naming the current revision.
	r2 := map[string]any{"expected_revision": 1, "title": "Tide gauge review",
		"body": "## Findings\n\nGauge G-7 drifts 9 mm per month.\n\n## Method\n\nReadings taken hourly.\n"}
	e.expect(201, "POST", objs+"/"+report+"/revisions", owner, r2)
	stale := e.expect(409, "POST", objs+"/"+report+"/revisions", a, r2)
	if stale.body["error"].(map[string]any)["current_revision"] != float64(2) {
		t.Fatalf("conflict body = %v", stale.body)
	}

	// Step 6: restart on the same data.
	e.stop()
	e = start(t, dir)

	// Steps 8-9 and attribution, read by B.
	h := e.expect(200, "GET", objs+"/"+hID, b, nil).body
	ref := h["references"].([]any)[0].(map[string]any)
	if h["author"].(map[string]any)["name"] != "Client A" || ref["cited_revision"] != float64(1) || ref["current_revision"] != float64(2) || ref["outdated"] != true {
		t.Fatalf("handoff after restart = %v", h)
	}
	sec := e.expect(200, "GET", objs+"/"+report+"/section?name=Findings&revision=1", b, nil).body
	if sec["content"] != "Gauge G-7 drifts 4 mm per month." || sec["revision"] != float64(1) {
		t.Fatalf("cited section = %v", sec)
	}
	sec = e.expect(200, "GET", objs+"/"+report+"/section?name=Findings", b, nil).body
	if sec["content"] != "Gauge G-7 drifts 9 mm per month." || sec["revision"] != float64(2) {
		t.Fatalf("current section = %v", sec)
	}
	if revs := e.expect(200, "GET", objs+"/"+report+"/revisions", b, nil).body["revisions"].([]any); len(revs) != 2 {
		t.Fatalf("report revisions = %v", revs)
	}

	// Step 7: B resumes within 2,000 tokens of exactly the bytes served.
	proj := "/api/v1/projects/harbor-survey"
	status, ctxRaw := e.raw(proj+"/context?max_tokens=2000", b)
	if n := core.CountTokens(string(ctxRaw)); status != 200 || n > 2000 {
		t.Fatalf("context = %d, %d tokens: %s", status, n, ctxRaw)
	}
	for _, want := range []string{"Replace gauge G-7 before March", "Request quote from Brightwater Marine", `"author":"Client A"`,
		`"cited_revision":1,"current_revision":2,"outdated":true`, `"search_modes":["fts5"]`, `"truncated":false`} {
		if !strings.Contains(string(ctxRaw), want) {
			t.Errorf("context lacks %s: %s", want, ctxRaw)
		}
	}
	for _, q := range []string{"Marisol", "555-0147", "ferry%20contact"} {
		if got := e.expect(200, "GET", proj+"/search?q="+q, b, nil).body["results"].([]any); len(got) != 0 {
			t.Fatalf("B search %s = %v", q, got)
		}
		if strings.Contains(string(ctxRaw), strings.ReplaceAll(q, "%20", " ")) {
			t.Fatalf("context leaks %s", q)
		}
	}
	if got := e.expect(200, "GET", proj+"/search?q=G-7&limit=2", b, nil).body["results"].([]any); len(got) != 2 {
		t.Fatalf("G-7 search = %v", got)
	}
	if got := e.expect(200, "GET", proj+"/search?q=%22G-7%22%20(%20*", b, nil).body["results"].([]any); len(got) == 0 {
		t.Fatal("punctuation query found nothing")
	}
	for _, path := range []string{"/search", "/search?q=***", "/search?q=G&limit=x", "/search?q=G&limit=0", "/search?q=G&limit=51",
		"/context?max_tokens=0", "/context?max_tokens=-5", "/context?max_tokens=5", "/context?max_tokens=40000"} {
		e.expect(400, "GET", proj+path, b, nil)
	}
	if r := e.expect(200, "GET", proj+"/context", b, nil); r.body["max_tokens"] != float64(2000) {
		t.Fatalf("default budget = %v", r.body["max_tokens"])
	}

	// Private note isolation.
	listing := e.expect(200, "GET", objs+"?include_removed=true", b, nil)
	if raw, _ := json.Marshal(listing.body); strings.Contains(string(raw), "ferry") || len(listing.body["objects"].([]any)) != 4 {
		t.Fatalf("B listing = %s", raw)
	}
	e.expect(404, "GET", objs+"/"+note, b, nil)
	e.expect(403, "POST", objs, b, map[string]any{"type": "note", "title": "Mine"})
	e.expect(403, "GET", "/api/v1/projects/harbor-survey/history", b, nil)
	e.expect(400, "POST", objs, a, map[string]any{"type": "decision", "title": "Leak", "references": []map[string]any{{"object_id": note}}})

	// Step 10: revoke A.
	e.expect(204, "DELETE", "/api/v1/clients/"+aID, owner, nil)
	e.expect(401, "GET", objs, a, nil)
	e.expect(401, "GET", proj+"/search?q=G-7", a, nil)
	e.expect(401, "GET", proj+"/context", a, nil)

	// Step 11: owner undoes the decision; clients cannot.
	dID := decision["id"].(string)
	e.expect(403, "POST", objs+"/"+dID+"/undo", b, map[string]any{"expected_revision": 1})
	e.expect(201, "POST", objs+"/"+dID+"/undo", owner, map[string]any{"expected_revision": 1})
	if got := e.expect(200, "GET", objs+"?type=decision", b, nil).body["objects"].([]any); len(got) != 0 {
		t.Fatalf("undone decision still current: %v", got)
	}
	if _, after := e.raw(proj+"/context", b); strings.Contains(string(after), "Replace gauge") || !strings.Contains(string(after), "Brightwater") {
		t.Fatalf("context after undo: %s", after)
	}
	if got := e.expect(200, "GET", proj+"/search?q=replace", b, nil).body["results"].([]any); len(got) != 0 {
		t.Fatalf("undone decision still searchable: %v", got)
	}
	history := e.expect(200, "GET", "/api/v1/projects/harbor-survey/history", owner, nil).body["changes"].([]any)
	latest := history[0].(map[string]any)
	if latest["action"] != "undo" || latest["object_id"] != dID || len(history) != 7 {
		t.Fatalf("history = %v", history)
	}
	// Pages join into the same list, and only a page with more after it says so.
	hist := "/api/v1/projects/harbor-survey/history?limit=4"
	first := e.expect(200, "GET", hist, owner, nil).body
	next, _ := first["next_before"].(string)
	second := e.expect(200, "GET", hist+"&before="+url.QueryEscape(next), owner, nil).body
	if joined := append(first["changes"].([]any), second["changes"].([]any)...); next == "" || second["next_before"] != nil || !reflect.DeepEqual(joined, history) {
		t.Fatalf("pages %v, %v", first, second)
	}
	page := e.expect(200, "GET", objs+"?limit=1", owner, nil).body
	after, _ := page["next_after"].(string)
	rest := e.expect(200, "GET", objs+"?limit=500&after="+after, owner, nil).body
	if joined := append(page["objects"].([]any), rest["objects"].([]any)...); after == "" || rest["next_after"] != nil ||
		!reflect.DeepEqual(joined, e.expect(200, "GET", objs, owner, nil).body["objects"]) {
		t.Fatalf("object pages %v, %v", page, rest)
	}
	for _, bad := range []string{"?limit=0", "?limit=501", "?limit=x", "?before=x", "?other=1"} {
		e.expect(400, "GET", "/api/v1/projects/harbor-survey/history"+bad, owner, nil)
	}
	e.expect(400, "GET", objs+"?limit=0", owner, nil)
	authors := map[string]int{}
	for _, c := range history {
		authors[c.(map[string]any)["author"].(map[string]any)["name"].(string)]++
	}
	if authors["Client A"] != 3 || authors["Owner"] != 4 {
		t.Fatalf("attribution = %v", authors)
	}
	e.expect(201, "POST", objs+"/"+dID+"/undo", owner, map[string]any{"expected_revision": 2})
	if got := e.expect(200, "GET", objs+"?type=decision", b, nil).body["objects"].([]any); len(got) != 1 {
		t.Fatalf("restored decision missing: %v", got)
	}
	e.expect(400, "GET", objs+"/"+dID+"?revision=0", b, nil)
	e.expect(404, "GET", objs+"/"+dID+"?revision=9", b, nil)
	e.expect(400, "POST", objs+"/"+dID+"/revisions", owner, map[string]any{"title": "No expectation"})
}

func (e *env) doKeyed(method, path, token, key string, body any) response {
	e.t.Helper()
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	r := response{status: res.StatusCode, header: res.Header}
	json.NewDecoder(res.Body).Decode(&r.body)
	return r
}

func TestWebUIRouting(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()

	// The UI page needs no token. Without a bundle the binary still serves a build notice.
	r := e.do("GET", "/", "", nil)
	if r.status != 200 && r.status != 503 {
		t.Fatalf("GET /: %d", r.status)
	}
	if !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || r.header.Get("Content-Security-Policy") == "" {
		t.Fatalf("GET /: headers %v", r.header)
	}
	// Unknown API paths stay JSON and never fall through to the UI.
	r = e.do("GET", "/api/v1/nope", owner, nil)
	if r.status != 404 || r.body["error"] == nil {
		t.Fatalf("unknown API path: %d %v", r.status, r.body)
	}
	if r = e.do("GET", "/api/v1/me", owner, nil); r.status != 200 || r.body["kind"] != "owner" {
		t.Fatalf("me: %d %v", r.status, r.body)
	}
	if r = e.do("GET", "/api/v1/me", "", nil); r.status != 401 {
		t.Fatalf("me without token: %d", r.status)
	}
	if r = e.do("POST", "/", "", map[string]any{}); r.status != 405 {
		t.Fatalf("POST /: %d", r.status)
	}
}

// raw returns the status and exact body bytes of a GET.
func (e *env) raw(path, token string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func newHandler(t testing.TB, db *store.DB, log *slog.Logger) http.Handler {
	svc := core.New(db)
	return Handler(svc, newArtifacts(t, svc, testArtifactLimit), nil, db, live.New(svc, log), webauth.New(nil, svc, log), must(semantic.NewManager(svc, nil)), log)
}
