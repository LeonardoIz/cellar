package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
	"github.com/LeonardoIz/cellar/internal/embeddings"
	"github.com/LeonardoIz/cellar/internal/httpapi"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
)

const reportR1 = "Intro.\n\n## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken hourly.\n"

type env struct {
	t      *testing.T
	ctx    context.Context
	svc    *core.Service
	srv    *httptest.Server
	art    *httptest.Server // artifact listener, when delivery is enabled
	arts   *core.Artifacts
	owner  core.Principal
	a, b   core.Principal
	tokens map[string]string
	sem    *semantic.Manager
}

func setup(t *testing.T) *env { return setupWith(t, 1<<20, false) }

// setupWith limits artifacts to maxBytes and, with withDelivery, serves the artifact
// listener on a second loopback server.
func setupWith(t *testing.T, maxBytes int64, withDelivery bool) *env {
	return setupCatalog(t, maxBytes, withDelivery, nil)
}

// setupCatalog is setupWith with an embedding profile catalog for semantic search.
func setupCatalog(t *testing.T, maxBytes int64, withDelivery bool, catalog map[string]embeddings.Embedder) *env {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(db)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	arts := testArtifacts(t, svc, maxBytes)
	e := &env{t: t, ctx: ctx, svc: svc, arts: arts, tokens: map[string]string{}}
	var grants *delivery.Delivery
	if withDelivery {
		e.art = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { grants.Handler().ServeHTTP(w, r) }))
		t.Cleanup(e.art.Close)
		grants = must(delivery.New(arts, delivery.Config{Origin: e.art.URL}))
	}
	e.sem = must(semantic.NewManager(svc, catalog))
	e.srv = httptest.NewUnstartedServer(nil)
	var cfg *webauth.Config // with a public address only where the test needs what depends on it
	if withDelivery {
		cfg = &webauth.Config{PublicURL: "http://" + e.srv.Listener.Addr().String()}
	}
	e.srv.Config.Handler = httpapi.Handler(svc, arts, grants, db, live.New(svc, log), webauth.New(cfg, svc, log), e.sem, log)
	e.srv.Start()
	t.Cleanup(func() { e.srv.Close(); e.sem.Close(); svc.Close(); db.Close() })
	ownerToken := must(svc.BootstrapOwner(ctx, false))
	e.owner = must(svc.Authenticate(ctx, ownerToken))
	e.tokens["owner"] = ownerToken
	for _, name := range []string{"Client A", "Client B"} {
		p, token, err := svc.CreateClient(ctx, e.owner, name, core.AccessProjects)
		if err != nil {
			t.Fatal(err)
		}
		e.tokens[name] = token
		if name == "Client A" {
			e.a = p
		} else {
			e.b = p
		}
	}
	return e
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens a session with the official Go SDK client over real HTTP.
func (e *env) connect(name string) *mcp.ClientSession {
	e.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test-" + name, Version: "1"}, nil)
	cs, err := c.Connect(e.ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{e.tokens[name]}}}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cs.Close() })
	return cs
}

// call returns the single text block of a tool result and whether it is an error.
func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if len(res.Content) != 1 || res.StructuredContent != nil {
		t.Fatalf("%s: want one content block and no structured content, got %d blocks, structured %v", tool, len(res.Content), res.StructuredContent)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func ok(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, v any) string {
	t.Helper()
	text, isErr := call(t, cs, tool, args)
	if isErr {
		t.Fatalf("%s %v: %s", tool, args, text)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(text), v); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, text)
		}
	}
	return text
}

func fails(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, prefix string) {
	t.Helper()
	text, isErr := call(t, cs, tool, args)
	if !isErr || !strings.HasPrefix(text, prefix) {
		t.Fatalf("%s %v: want error %q, got %v %s", tool, args, prefix, isErr, text)
	}
}

func exec(name string, args map[string]any) map[string]any {
	return map[string]any{"name": name, "arguments": args}
}

// TestHandoffWorkflow runs the handoff scenario of test/acceptance over MCP with two identities.
func TestHandoffWorkflow(t *testing.T) {
	e := setup(t)
	ctx, hs := e.ctx, "harbor-survey"
	for _, slug := range []string{hs, "other"} {
		must(e.svc.CreateProject(ctx, e.owner, slug, slug))
	}
	report := must(e.svc.CreateObject(ctx, e.owner, hs, "", core.Draft{Type: core.TypeDocument, Title: "Tide gauge review", Body: reportR1}))
	note := must(e.svc.CreateObject(ctx, e.owner, hs, "", core.Draft{Type: core.TypeNote, Title: "Private: ferry contact", Body: "Call Marisol Quint at 555-0147"}))
	a, b := e.connect("Client A"), e.connect("Client B")

	tools := must(b.ListTools(ctx, nil))
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
		if tl.OutputSchema != nil {
			t.Fatalf("%s declares an output schema", tl.Name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"context", "describe", "discover", "execute", "read", "search"}) {
		t.Fatalf("tools %v", names)
	}

	// Step 1: every client lists every project, the private note stays invisible.
	var projects struct{ Projects []core.Project }
	ok(t, b, "execute", exec("projects.list", nil), &projects)
	if len(projects.Projects) != 2 {
		t.Fatalf("B projects %+v", projects)
	}
	ok(t, a, "execute", exec("projects.list", map[string]any{}), &projects)
	if len(projects.Projects) != 2 {
		t.Fatalf("A projects %+v", projects)
	}
	for _, q := range []string{"Marisol", "555-0147", "ferry contact"} {
		var res core.SearchResult
		ok(t, b, "search", map[string]any{"project": hs, "query": q}, &res)
		if len(res.Results) != 0 {
			t.Fatalf("B found %q: %+v", q, res)
		}
	}
	fails(t, b, "read", map[string]any{"project": hs, "object_id": note.ID}, "not_found:")
	var objs struct{ Objects []core.Change }
	ok(t, b, "execute", exec("objects.list", map[string]any{"project": hs}), &objs)
	if len(objs.Objects) != 1 || objs.Objects[0].ObjectID != report.ID {
		t.Fatalf("B objects %+v", objs)
	}

	// Steps 2-4: A discovers the write operations and records with pinned references.
	var found struct {
		Operations []struct{ Name, Effects string }
	}
	ok(t, a, "discover", map[string]any{"query": "record decision"}, &found)
	if found.Operations[0].Name != "decisions.record" || found.Operations[0].Effects != "write" {
		t.Fatalf("discover %+v", found)
	}
	ok(t, a, "discover", map[string]any{}, &found)
	if len(found.Operations) != 45 { // eight content, four skill, three project, four trash and log, three revision, eight global, eight artifact and seven document operations
		t.Fatalf("catalog %+v", found)
	}
	var desc struct {
		Name        string
		InputSchema struct {
			Required             []string
			Properties           map[string]any
			AdditionalProperties any `json:"additionalProperties"`
		} `json:"input_schema"`
	}
	ok(t, a, "describe", map[string]any{"name": "handoffs.record"}, &desc)
	slices.Sort(desc.InputSchema.Required)
	if !slices.Equal(desc.InputSchema.Required, []string{"next_action", "objective", "project"}) || desc.InputSchema.Properties["references"] == nil {
		t.Fatalf("describe %+v", desc)
	}
	fails(t, a, "describe", map[string]any{"name": "clients.create"}, "not_found:")
	if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "clients.create"}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("unknown tool: %v", err)
	}

	cite := []map[string]any{{"object_id": report.ID, "revision": 1, "section": "Findings"}}
	finding := map[string]any{"project": hs, "title": "G-7 drift is 4 mm per month", "references": cite, "idempotency_key": "finding-1"}
	var first, retry core.Object
	ok(t, a, "execute", exec("findings.record", finding), &first)
	ok(t, a, "execute", exec("findings.record", finding), &retry)
	if first.ID != retry.ID || retry.Revision != 1 || first.Author.Name != "Client A" || first.References[0].CitedRevision != 1 {
		t.Fatalf("idempotent finding: %+v %+v", first, retry)
	}
	finding["title"] = "Something else"
	fails(t, a, "execute", exec("findings.record", finding), "conflict:")
	var decision, handoff core.Object
	ok(t, a, "execute", exec("decisions.record", map[string]any{"project": hs, "title": "Replace gauge G-7 before March", "references": cite}), &decision)
	ok(t, a, "execute", exec("handoffs.record", map[string]any{"project": hs, "objective": "Decide G-7 replacement",
		"progress": "Finding and decision recorded", "next_action": "Request quote from Brightwater Marine", "references": cite}), &handoff)
	if handoff.Fields["next_action"] != "Request quote from Brightwater Marine" || handoff.Type != core.TypeHandoff {
		t.Fatalf("handoff %+v", handoff)
	}
	history := must(e.svc.History(ctx, e.owner, hs, "", 0))
	if len(history) != 5 || history[0].Author.Name != "Client A" {
		t.Fatalf("owner history %+v", history)
	}

	// Input validation and safe errors.
	fails(t, a, "execute", exec("findings.record", map[string]any{"project": hs, "title": "x", "type": "note"}), "invalid:")
	fails(t, a, "execute", exec("findings.record", map[string]any{"project": hs}), "invalid:")
	fails(t, a, "execute", exec("findings.record", map[string]any{"project": hs, "title": "x",
		"references": []map[string]any{{"object_id": note.ID}}}), "invalid: invalid input: reference 1: object not found")
	fails(t, a, "execute", exec("objects.list", map[string]any{"project": "nope"}), "not_found:")
	fails(t, a, "execute", map[string]any{"name": "clients.create", "arguments": map[string]any{"name": "x"}}, "not_found:")
	fails(t, a, "context", map[string]any{"project": hs, "max_tokens": 5}, "invalid:")
	fails(t, a, "search", map[string]any{"project": hs, "query": "***"}, "invalid:")
	if _, isErr := call(t, a, "read", map[string]any{"object_id": report.ID}); !isErr {
		t.Fatal("read without project succeeded")
	}
	if _, isErr := call(t, a, "read", map[string]any{"project": hs, "object_id": report.ID, "extra": 1}); !isErr {
		t.Fatal("unknown argument accepted")
	}

	// Step 5: the owner writes r2.
	must(e.svc.UpdateObject(ctx, e.owner, hs, report.ID, "", 1, core.Draft{Title: report.Title, Body: strings.Replace(reportR1, "4 mm", "9 mm", 1)}))

	// Step 7: B's context is the service payload verbatim, within budget.
	text := ok(t, b, "context", map[string]any{"project": hs, "max_tokens": 2000}, nil)
	direct := must(e.svc.Context(ctx, e.b, hs, "", 2000))
	if text != string(direct) {
		t.Fatalf("context differs from the service payload:\n%s\n%s", text, direct)
	}
	var cres core.ContextResult
	if err := json.Unmarshal([]byte(text), &cres); err != nil {
		t.Fatal(err)
	}
	if n := core.CountTokens(text); n > 2000 || n != cres.Tokens {
		t.Fatalf("context has %d tokens, reports %d", n, cres.Tokens)
	}
	for _, want := range []string{"Replace gauge G-7 before March", "Request quote from Brightwater Marine", `"cited_revision":1,"current_revision":2,"outdated":true`, `"author":"Client A"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("context lacks %q: %s", want, text)
		}
	}
	for _, secret := range []string{"Marisol", "555-0147", "ferry contact"} {
		if strings.Contains(text, secret) {
			t.Fatalf("context leaks %q", secret)
		}
	}
	// A small budget truncates rather than overflowing.
	small := ok(t, b, "context", map[string]any{"project": hs, "max_tokens": 150, "task": "drift"}, &cres)
	if core.CountTokens(small) > 150 || !cres.Truncated {
		t.Fatalf("small context: %s", small)
	}

	// Steps 8-9: the cited and the current section.
	var sec core.Section
	ok(t, b, "read", map[string]any{"project": hs, "object_id": report.ID, "revision": 1, "section": "Findings"}, &sec)
	if sec.Content != "Gauge G-7 drifts 4 mm per month." || sec.Revision != 1 || sec.CurrentRevision != 2 {
		t.Fatalf("r1 section %+v", sec)
	}
	ok(t, b, "read", map[string]any{"project": hs, "object_id": report.ID, "section": "Findings"}, &sec)
	if sec.Content != "Gauge G-7 drifts 9 mm per month." || sec.Revision != 2 {
		t.Fatalf("current section %+v", sec)
	}
	fails(t, b, "read", map[string]any{"project": hs, "object_id": report.ID, "section": "Nope"}, "not_found:")
	var obj core.Object
	ok(t, b, "read", map[string]any{"project": hs, "object_id": report.ID, "revision": 1}, &obj)
	if obj.Revision != 1 || !strings.Contains(obj.Body, "4 mm") {
		t.Fatalf("r1 object %+v", obj)
	}
	fails(t, b, "context", map[string]any{"project": "missing"}, "not_found:")

	// Step 10: revoking a client stops every read at once, with identical requests.
	reads := []struct {
		tool string
		args map[string]any
	}{
		{"context", map[string]any{"project": hs, "max_tokens": 2000}},
		{"search", map[string]any{"project": hs, "query": "G-7"}},
		{"search", map[string]any{"project": hs, "query": "drifts"}},
		{"read", map[string]any{"project": hs, "object_id": handoff.ID}},
		{"read", map[string]any{"project": hs, "object_id": report.ID, "revision": 1, "section": "Findings"}},
	}
	for _, r := range reads {
		ok(t, b, r.tool, r.args, nil)
	}
	if err := e.svc.RevokeClient(ctx, e.owner, e.a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "execute", Arguments: exec("projects.list", nil)}); err == nil {
		t.Fatal("revoked client still calls tools")
	}
	if _, err := a.ListTools(ctx, nil); err == nil {
		t.Fatal("revoked client still lists tools")
	}
	for _, r := range reads {
		if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: r.tool, Arguments: r.args}); err == nil {
			t.Fatalf("revoked client still runs %s", r.tool)
		}
	}
	ok(t, b, "search", map[string]any{"project": hs, "query": "G-7"}, nil)
	if h := must(e.svc.History(ctx, e.owner, hs, "", 0)); len(h) != 6 {
		t.Fatalf("history after revocation has %d changes", len(h))
	}
}

func post(t *testing.T, url, token, protocol string, msg any) (*http.Response, []byte) {
	t.Helper()
	body, _ := json.Marshal(msg)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res, out
}

// TestRawHTTP checks the wire behaviour other SDKs rely on: bearer rejection on every
// request, the 2025-06-18 initialize then call sequence without a session ID, JSON
// responses and no caching.
func TestRawHTTP(t *testing.T) {
	e := setup(t)
	must(e.svc.CreateProject(e.ctx, e.owner, "harbor-survey", "Harbor survey"))
	url := e.srv.URL + "/mcp"
	initialize := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "raw", "version": "1"}}}

	for _, token := range []string{"", "cellar_unknown", "garbage"} {
		res, _ := post(t, url, token, "", initialize)
		// The SDK middleware sends a challenge only for a presented token (RFC 6750 §3.1).
		if res.StatusCode != http.StatusUnauthorized || (token != "") != strings.Contains(res.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Fatalf("token %q: %d %v", token, res.StatusCode, res.Header)
		}
	}
	res, body := post(t, url, e.tokens["Client B"], "", initialize)
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") ||
		res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Mcp-Session-Id") != "" ||
		!strings.Contains(string(body), `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize: %d %v %s", res.StatusCode, res.Header, body)
	}
	listProjects := map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
		"name": "execute", "arguments": map[string]any{"name": "projects.list"}}}
	res, body = post(t, url, e.tokens["Client B"], "2025-06-18", listProjects)
	if res.StatusCode != 200 || !strings.Contains(string(body), "harbor-survey") {
		t.Fatalf("B call: %d %s", res.StatusCode, body)
	}
	// Same request, owner token: the identity is per request.
	res, body = post(t, url, e.tokens["owner"], "2025-06-18", listProjects)
	if res.StatusCode != 200 || !strings.Contains(string(body), "harbor-survey") {
		t.Fatalf("owner call: %d %s", res.StatusCode, body)
	}
	if err := e.svc.RevokeClient(e.ctx, e.owner, e.b.ID); err != nil {
		t.Fatal(err)
	}
	if res, _ = post(t, url, e.tokens["Client B"], "2025-06-18", listProjects); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked B: %d", res.StatusCode)
	}
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(m, url, nil)
		req.Header.Set("Authorization", "Bearer "+e.tokens["owner"])
		req.Header.Set("Accept", "text/event-stream")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d", m, res.StatusCode)
		}
	}
}

// TestConcurrentIdentities runs both clients at once; each must only ever act as itself.
func TestConcurrentIdentities(t *testing.T) {
	e := setup(t)
	for _, slug := range []string{"one", "two"} {
		must(e.svc.CreateProject(e.ctx, e.owner, slug, slug))
	}
	sessions := map[string]*mcp.ClientSession{"Client A": e.connect("Client A"), "Client B": e.connect("Client B")}
	if err := e.svc.SetClientAccess(e.ctx, e.owner, e.b.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	refused := map[string]bool{"Client A": false, "Client B": true}
	var wg sync.WaitGroup
	for name, cs := range sessions {
		for range 8 {
			wg.Go(func() {
				for range 5 {
					res, err := cs.CallTool(e.ctx, &mcp.CallToolParams{Name: "execute", Arguments: exec("findings.record", map[string]any{"project": "one", "title": name})})
					if err != nil {
						t.Error(err)
						return
					}
					if res.IsError != refused[name] {
						t.Errorf("%s: %s", name, res.Content[0].(*mcp.TextContent).Text)
						return
					}
				}
			})
		}
	}
	wg.Wait()
}

// TestCatalogCompatibility pins the six MCP tools, discover and the input schemas of
// the five content operations to testdata/catalog.json, recorded before the registry,
// allows exactly the revisions, global memory, skill, artifact and document modules beside them, and
// checks that execute follows access changes made after discover and describe.
func TestCatalogCompatibility(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	var want map[string]json.RawMessage
	if err := json.Unmarshal(must(os.ReadFile("testdata/catalog.json")), &want); err != nil {
		t.Fatal(err)
	}
	same := func(what string, got any, want json.RawMessage) {
		t.Helper()
		var g, w any
		json.Unmarshal(must(json.Marshal(got)), &g)
		json.Unmarshal(want, &w)
		if !reflect.DeepEqual(g, w) {
			t.Fatalf("%s changed:\n%s", what, must(json.Marshal(got)))
		}
	}
	a := e.connect("Client A")
	same("tools", must(a.ListTools(ctx, nil)).Tools, want["tools"])
	// The baseline lists the five content operations; later modules may only add entries.
	var found struct{ Operations []map[string]any }
	ok(t, a, "discover", map[string]any{}, &found)
	added := []string{"citations.list", "citations.outdated", "objects.delete", "trash.list", "trash.restore", "log.list", "log.revert", "projects.create", "projects.update", "projects.delete", "artifacts.delete", "revisions.undo", "objects.restore_revision", "global.restore_revision", "global.remove", "global.restore", "global.revisions",
		"artifacts.export", "artifacts.get", "artifacts.grant", "artifacts.list", "artifacts.page", "artifacts.upload", "artifacts.write", "revisions.list",
		"canvases.apply", "canvases.create", "canvases.list", "canvases.read", "documents.create", "documents.update", "memory.update", "global.list", "global.read", "global.record", "global.update",
		"skills.list", "skills.read", "skills.record", "skills.update"}
	baseline := found
	baseline.Operations = slices.DeleteFunc(slices.Clone(found.Operations), func(op map[string]any) bool { return slices.Contains(added, op["name"].(string)) })
	same("discover", map[string]any{"operations": baseline.Operations}, want["discover"])
	if len(found.Operations) != len(baseline.Operations)+len(added) {
		t.Fatalf("discover: want the baseline plus %v, got %+v", added, found.Operations)
	}

	var schemas map[string]json.RawMessage
	json.Unmarshal(want["input_schemas"], &schemas)
	for name, schema := range schemas {
		var desc struct {
			Name, Version, Effects string
			Permissions            []string
			TimeoutMS              int `json:"timeout_ms"`
			MaxOutputBytes         int `json:"max_output_bytes"`
			InputSchema            any `json:"input_schema"`
			OutputSchema           any `json:"output_schema"`
		}
		ok(t, a, "describe", map[string]any{"name": name}, &desc)
		same(name+" input schema", desc.InputSchema, schema)
		if desc.Name != name || desc.Version == "" || len(desc.Permissions) == 0 || desc.TimeoutMS <= 0 || desc.MaxOutputBytes <= 0 || desc.OutputSchema == nil {
			t.Fatalf("describe %s: %+v", name, desc)
		}
	}

	must(e.svc.CreateProject(ctx, e.owner, "cc", "Compat"))
	var obj core.Object
	ok(t, a, "execute", exec("findings.record", map[string]any{"project": "cc", "title": "Pump P-2 cycles hourly"}), &obj)
	if obj.Author.ID != e.a.ID || obj.Author.Name != "Client A" {
		t.Fatalf("attribution %+v", obj.Author)
	}
	fails(t, a, "execute", exec("findings.record", map[string]any{"project": "cc"}), "invalid:")
	fails(t, a, "execute", exec("objects.list", map[string]any{"project": "cc", "extra": true}), "invalid:")
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, core.AccessRead); err != nil {
		t.Fatal(err)
	}
	ok(t, a, "execute", exec("objects.list", map[string]any{"project": "cc"}), nil)
	fails(t, a, "execute", exec("findings.record", map[string]any{"project": "cc", "title": "Read only"}), "forbidden: the owner has given this client read-only access")
	if objs := must(e.svc.ListObjects(ctx, e.owner, "cc", "", false)); len(objs) != 1 {
		t.Fatalf("objects after a refused write: %+v", objs)
	}
}

// TestFullAccessOverMCP runs what only the owner and clients with full access may do.
func TestFullAccessOverMCP(t *testing.T) {
	e := setup(t)
	a := e.connect("Client A")
	fails(t, a, "execute", exec("projects.create", map[string]any{"slug": "lab", "name": "Lab"}), "forbidden: only the owner or a client with full access")
	if err := e.svc.SetClientAccess(e.ctx, e.owner, e.a.ID, core.AccessFull); err != nil {
		t.Fatal(err)
	}
	var p core.Project
	ok(t, a, "execute", exec("projects.create", map[string]any{"slug": "lab", "name": "Lab"}), &p)
	ok(t, a, "execute", exec("projects.update", map[string]any{"project": "lab", "slug": "lab-2", "name": "Lab 2"}), &p)
	if p.Slug != "lab-2" || p.Name != "Lab 2" {
		t.Fatalf("renamed %+v", p)
	}

	var obj core.Object
	ok(t, a, "execute", exec("findings.record", map[string]any{"project": "lab-2", "title": "Wrong"}), &obj)
	for rev, removed := range []bool{true, false} {
		var undone core.Object
		ok(t, a, "execute", exec("revisions.undo", map[string]any{"project": "lab-2", "object_id": obj.ID, "expected_revision": rev + 1}), &undone)
		if undone.Removed != removed {
			t.Fatalf("undo of revision %d: %+v", rev+1, undone)
		}
	}

	var back core.Object
	ok(t, a, "execute", exec("objects.restore_revision", map[string]any{"project": "lab-2", "object_id": obj.ID, "expected_revision": 3, "revision": 1}), &back)
	if back.Revision != 4 || back.Removed || back.Title != "Wrong" {
		t.Fatalf("restored revision: %+v", back)
	}

	var g core.GlobalEntry
	ok(t, a, "execute", exec("global.record", map[string]any{"kind": "finding", "title": "Stale"}), &g)
	ok(t, a, "execute", exec("global.remove", map[string]any{"entry_id": g.ID, "expected_revision": 1}), nil)
	var list struct{ Entries, Revisions []core.GlobalChange }
	if ok(t, a, "execute", exec("global.list", nil), &list); len(list.Entries) != 0 {
		t.Fatalf("a removed entry is listed: %+v", list.Entries)
	}
	if ok(t, a, "execute", exec("global.list", map[string]any{"include_removed": true}), &list); len(list.Entries) != 1 || !list.Entries[0].Removed {
		t.Fatalf("removed entries: %+v", list.Entries)
	}
	ok(t, a, "execute", exec("global.restore", map[string]any{"entry_id": g.ID, "expected_revision": 2}), nil)
	if ok(t, a, "execute", exec("global.revisions", map[string]any{"entry_id": g.ID}), &list); len(list.Revisions) != 3 {
		t.Fatalf("revisions: %+v", list.Revisions)
	}
	ok(t, a, "execute", exec("global.update", map[string]any{"entry_id": g.ID, "expected_revision": 3, "title": "Fresh", "body": "x"}), nil)
	ok(t, a, "execute", exec("global.restore_revision", map[string]any{"entry_id": g.ID, "expected_revision": 4, "revision": 1}), &g)
	if g.Revision != 5 || g.Title != "Stale" {
		t.Fatalf("restored global revision: %+v", g)
	}

	fails(t, a, "execute", exec("projects.delete", map[string]any{"project": "lab-2"}), "invalid:")
	fails(t, a, "execute", exec("projects.delete", map[string]any{"project": "lab-2", "confirm": "lab"}), "invalid:")
	ok(t, a, "execute", exec("projects.delete", map[string]any{"project": "lab-2", "confirm": "lab-2"}), nil)
	fails(t, a, "execute", exec("objects.list", map[string]any{"project": "lab-2"}), "not_found:")

	var trash struct{ Items []core.TrashItem }
	if ok(t, a, "execute", exec("trash.list", nil), &trash); len(trash.Items) != 1 || trash.Items[0].ID != p.ID {
		t.Fatalf("trash: %+v", trash)
	}
	ok(t, a, "execute", exec("trash.restore", map[string]any{"id": p.ID}), nil)
	ok(t, a, "execute", exec("objects.list", map[string]any{"project": "lab-2"}), nil)
	var log struct{ Changes []core.LogEntry }
	ok(t, a, "execute", exec("log.list", map[string]any{"project": "lab-2"}), &log)
	if len(log.Changes) != 3 || log.Changes[2].Action != core.LogRename || !log.Changes[2].Revertible {
		t.Fatalf("log: %+v", log)
	}
	ok(t, a, "execute", exec("log.revert", map[string]any{"id": log.Changes[2].ID}), nil)
	ok(t, a, "execute", exec("objects.list", map[string]any{"project": "lab"}), nil)
}

func testArtifacts(t *testing.T, svc *core.Service, maxBytes int64) *core.Artifacts {
	t.Helper()
	bs, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arts, err := core.NewArtifacts(svc, bs, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	return arts
}
