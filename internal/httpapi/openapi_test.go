package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// The contract lives with the documentation; these tests keep it and the router in step.
const specPath = "../../docs/openapi.json"

// nonREST are routes served by the router that the contract deliberately leaves out:
// the WebSocket, the JSON 404 for unknown API paths, the web UI and the OIDC browser redirects. /mcp and OAuth are
// registered from computed patterns, so they never appear as literals.
var nonREST = []string{"GET /api/v1/live", "GET /api/", "GET /", "GET /auth/oidc/login", "GET /auth/oidc/callback"}

type specOp struct {
	key string // "METHOD /template"
	re  *regexp.Regexp
	op  map[string]any
	// path-level parameters, merged with the operation's
	params []any
}

type openAPI struct {
	doc  map[string]any
	defs any
	ops  []specOp

	mu       sync.Mutex
	compiled map[string]*jsonschema.Resolved
}

var (
	specOnce   sync.Once
	loadedSpec *openAPI
	specErr    error
)

func loadSpec(t testing.TB) *openAPI {
	t.Helper()
	specOnce.Do(func() { loadedSpec, specErr = parseSpec(specPath) })
	if specErr != nil {
		t.Fatalf("load %s: %v", specPath, specErr)
	}
	return loadedSpec
}

func parseSpec(path string) (*openAPI, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &openAPI{compiled: map[string]*jsonschema.Resolved{}}
	if err := json.Unmarshal(raw, &s.doc); err != nil {
		return nil, err
	}
	s.defs = s.doc["components"].(map[string]any)["schemas"]
	param := regexp.MustCompile(`\\\{[^/]+?\\\}`) // a {name} after QuoteMeta
	for path, item := range s.doc["paths"].(map[string]any) {
		item := item.(map[string]any)
		shared, _ := item["parameters"].([]any)
		for method, op := range item {
			if method == "parameters" {
				continue
			}
			s.ops = append(s.ops, specOp{
				key:    strings.ToUpper(method) + " " + path,
				re:     regexp.MustCompile("^" + param.ReplaceAllString(regexp.QuoteMeta(path), `[^/]+`) + "$"),
				op:     op.(map[string]any),
				params: shared,
			})
		}
	}
	return s, nil
}

// pointer resolves a local JSON pointer such as #/components/schemas/Error.
func (s *openAPI) pointer(ref string) (any, error) {
	rest, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil, fmt.Errorf("%s: only local references are allowed", ref)
	}
	var node any = s.doc
	for _, tok := range strings.Split(rest, "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		m, ok := node.(map[string]any)
		if !ok || m[tok] == nil {
			return nil, fmt.Errorf("%s does not resolve", ref)
		}
		node = m[tok]
	}
	return node, nil
}

// deref follows a $ref on a response, parameter or request body object.
func (s *openAPI) deref(v any) map[string]any {
	m, _ := v.(map[string]any)
	for m != nil && m["$ref"] != nil {
		n, err := s.pointer(m["$ref"].(string))
		if err != nil {
			return nil
		}
		m, _ = n.(map[string]any)
	}
	return m
}

func (s *openAPI) find(method, path string) *specOp {
	for i := range s.ops {
		o := &s.ops[i]
		if strings.HasPrefix(o.key, method+" ") && o.re.MatchString(path) {
			return o
		}
	}
	return nil
}

// validate checks instance against a schema from the contract. Component references
// are rewritten to $defs so the schema can be resolved on its own.
func (s *openAPI) validate(schema, instance any) error {
	b, err := json.Marshal(map[string]any{"$defs": s.defs, "allOf": []any{schema}})
	if err != nil {
		return err
	}
	b = bytes.ReplaceAll(b, []byte(`"#/components/schemas/`), []byte(`"#/$defs/`))
	s.mu.Lock()
	rs, ok := s.compiled[string(b)]
	if !ok {
		var js jsonschema.Schema
		if err = json.Unmarshal(b, &js); err == nil {
			rs, err = js.Resolve(nil)
		}
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("compile schema: %w", err)
		}
		s.compiled[string(b)] = rs
	}
	s.mu.Unlock()
	return rs.Validate(instance)
}

// jsonSchema returns the application/json schema of a response or request body, or nil.
func (s *openAPI) jsonSchema(obj map[string]any) any {
	content, _ := obj["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	return media["schema"]
}

func TestOpenAPIReferencesResolve(t *testing.T) {
	s := loadSpec(t)
	if v := s.doc["openapi"]; v != "3.1.0" {
		t.Fatalf("openapi = %v", v)
	}
	count := 0
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				count++
				if _, err := s.pointer(ref); err != nil {
					t.Error(err)
				}
			}
			for _, c := range v {
				walk(c)
			}
		case []any:
			for _, c := range v {
				walk(c)
			}
		}
	}
	walk(s.doc)
	if count == 0 {
		t.Fatal("no references found")
	}
	// Every schema must also compile as JSON Schema 2020-12.
	for name := range s.defs.(map[string]any) {
		if err := s.validate(map[string]any{"$ref": "#/components/schemas/" + name}, nil); err != nil && strings.HasPrefix(err.Error(), "compile") {
			t.Errorf("schema %s: %v", name, err)
		}
	}
}

func TestOpenAPIExamplesMatchSchemas(t *testing.T) {
	s := loadSpec(t)
	n := 0
	for _, o := range s.ops {
		bodies := []map[string]any{s.deref(o.op["requestBody"])}
		for _, r := range o.op["responses"].(map[string]any) {
			bodies = append(bodies, s.deref(r))
		}
		for _, b := range bodies {
			content, _ := b["content"].(map[string]any)
			media, _ := content["application/json"].(map[string]any)
			if ex, ok := media["example"]; ok {
				n++
				if err := s.validate(media["schema"], ex); err != nil {
					t.Errorf("%s example: %v", o.key, err)
				}
			}
		}
	}
	for name, def := range s.defs.(map[string]any) {
		for _, ex := range toSlice(def.(map[string]any)["examples"]) {
			n++
			if err := s.validate(def, ex); err != nil {
				t.Errorf("schema %s example: %v", name, err)
			}
		}
	}
	if n == 0 {
		t.Fatal("no examples checked")
	}
}

// TestOpenAPIMatchesRoutes compares the patterns registered in Handler with the contract.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	s := loadSpec(t)
	f, err := parser.ParseFile(token.NewFileSet(), "httpapi.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var routes []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle" {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			pattern, _ := strconv.Unquote(lit.Value)
			if !slices.Contains(nonREST, pattern) {
				routes = append(routes, pattern)
			}
		}
		return true
	})
	var documented []string
	for _, o := range s.ops {
		documented = append(documented, o.key)
	}
	slices.Sort(routes)
	slices.Sort(documented)
	if !slices.Equal(routes, documented) {
		t.Fatalf("routes and contract differ\nrouter:   %q\ncontract: %q", routes, documented)
	}
	for _, p := range []string{"/mcp", "/api/v1/live"} {
		if s.doc["paths"].(map[string]any)[p] != nil {
			t.Errorf("%s is not REST and must not be a path in the contract", p)
		}
	}
}

// recorder keeps the status and body that pass through a ResponseWriter.
type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the connection, for upload deadlines.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

// conformance checks every REST exchange that reaches next against the contract and
// records "METHOD /template STATUS" in seen. Other routes pass through untouched, so
// WebSocket upgrades keep their Hijacker.
func conformance(t testing.TB, seen *sync.Map, next http.Handler) http.Handler {
	s := loadSpec(t)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := s.find(r.Method, r.URL.Path)
		if o == nil {
			next.ServeHTTP(w, r)
			return
		}
		reqBody, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(reqBody))
		rec := &recorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := strconv.Itoa(rec.status)
		seen.Store(o.key+" "+status, true)
		where := fmt.Sprintf("%s %s -> %s", r.Method, r.URL.RequestURI(), status)

		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control %q", where, rec.Header().Get("Cache-Control"))
		}
		resp := s.deref(o.op["responses"].(map[string]any)[status])
		if resp == nil {
			t.Errorf("%s: status not declared in the contract (body %s)", where, rec.body.Bytes())
			return
		}
		if schema := s.jsonSchema(resp); schema != nil {
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("%s: Content-Type %q", where, ct)
			}
			var body any
			if err := json.Unmarshal(rec.body.Bytes(), &body); err != nil {
				t.Errorf("%s: body is not JSON: %v", where, err)
			} else if err := s.validate(schema, body); err != nil {
				t.Errorf("%s: response does not match the contract: %v\n%s", where, err, rec.body.Bytes())
			}
		} else if content, _ := resp["content"].(map[string]any); len(content) > 0 {
			if ct := rec.Header().Get("Content-Type"); content[ct] == nil {
				t.Errorf("%s: Content-Type %q is not in the contract", where, ct)
			}
		} else if rec.body.Len() > 0 {
			t.Errorf("%s: contract declares no body, got %s", where, rec.body.Bytes())
		}
		if rec.status >= 300 {
			return
		}
		// A request the server accepted must also be one the contract allows.
		declared := map[string]map[string]any{}
		for _, p := range append(slices.Clone(o.params), toSlice(o.op["parameters"])...) {
			p := s.deref(p)
			declared[p["in"].(string)+":"+strings.ToLower(p["name"].(string))] = p
		}
		for name := range r.URL.Query() {
			if declared["query:"+strings.ToLower(name)] == nil {
				t.Errorf("%s: query parameter %q is not in the contract", where, name)
			}
		}
		if r.Header.Get("Idempotency-Key") != "" && declared["header:idempotency-key"] == nil {
			t.Errorf("%s: Idempotency-Key is not in the contract", where)
		}
		for key, p := range declared {
			if in, name, _ := strings.Cut(key, ":"); in == "query" && p["required"] == true && !r.URL.Query().Has(p["name"].(string)) {
				t.Errorf("%s: required query parameter %q missing", where, name)
			}
		}
		rb := s.deref(o.op["requestBody"])
		switch {
		case rb == nil && len(reqBody) > 0:
			t.Errorf("%s: contract declares no request body", where)
		case rb != nil && s.jsonSchema(rb) == nil:
			// A raw upload: any bytes are a valid body.
		case rb != nil:
			var in any
			if err := json.Unmarshal(reqBody, &in); err != nil {
				t.Errorf("%s: accepted a request body that is not JSON", where)
			} else if err := s.validate(s.jsonSchema(rb), in); err != nil {
				t.Errorf("%s: accepted request does not match the contract: %v", where, err)
			}
		}
	})
}

func toSlice(v any) []any { s, _ := v.([]any); return s }

// TestOpenAPIConformance drives every operation and the main error statuses through
// the real handler. Every exchange is checked by conformance, wired in start.
func TestOpenAPIConformance(t *testing.T) {
	e := start(t, t.TempDir(), "https://artifacts.example")
	e.expect(200, "GET", "/health", "", nil)
	owner := e.bootstrap()

	e.expect(200, "GET", "/api/v1/me", owner, nil)
	if r := e.expect(401, "GET", "/api/v1/me", "", nil); r.header.Get("WWW-Authenticate") == "" {
		t.Fatal("401 without WWW-Authenticate")
	}
	e.expect(401, "GET", "/api/v1/me", "cellar_unknown", nil)

	e.expect(200, "GET", "/api/v1/auth", "", nil)
	e.expect(404, "POST", "/api/v1/auth/logout", "", nil)
	o := newApp(t, e.db, &e.seen, "http://127.0.0.1:1") // OIDC on; logout never contacts the issuer
	for want, h := range map[int][]string{403: nil, 204: {"Origin", o.srv.URL}} {
		if code, _ := o.call(http.DefaultClient, "POST", "/api/v1/auth/logout", "", h...); code != want {
			t.Fatalf("logout: %d, want %d", code, want)
		}
	}
	o.call(http.DefaultClient, "GET", "/api/v1/auth", "")
	for issuer, want := range map[string]int{"http://127.0.0.1:1": 404, "": 200} { // OIDC replaces the password
		x := newApp(t, e.db, &e.seen, issuer)
		if code, _ := x.call(http.DefaultClient, "POST", "/api/v1/auth/login", `{"username":"leo","password":"`+testPassword+`"}`, "Origin", x.srv.URL); code != want {
			t.Fatalf("login with issuer %q: %d, want %d", issuer, code, want)
		}
	}
	registered, err := http.Post(o.srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://app.example/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var app struct {
		ID string `json:"client_id"`
	}
	json.NewDecoder(registered.Body).Decode(&app)
	registered.Body.Close()
	oauthQuery := url.Values{"client_id": {app.ID}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {strings.Repeat("a", 43)}}.Encode()
	bearer := []string{"Authorization", "Bearer " + owner}
	o.call(http.DefaultClient, "GET", "/api/v1/oauth/request?request="+url.QueryEscape(oauthQuery), "", bearer...)
	o.call(http.DefaultClient, "POST", "/api/v1/oauth/decision", `{"request":"`+oauthQuery+`","allow":false}`, bearer...)

	a := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Survey laptop", "access": "projects"}).body
	clientID := a["client"].(map[string]any)["id"].(string)
	client := a["token"].(string)
	e.expect(200, "GET", "/api/v1/clients", owner, nil)
	e.expect(403, "GET", "/api/v1/clients", client, nil)

	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor-survey", "name": "Harbor survey"})
	e.expect(409, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor-survey", "name": "Again"})
	e.expect(400, "POST", "/api/v1/projects", owner, `{"slug":`)
	e.expect(400, "POST", "/api/v1/projects", owner, map[string]string{"slug": "Bad Slug", "name": "Bad"})
	e.expect(200, "GET", "/api/v1/projects", owner, nil)
	p := "/api/v1/projects/harbor-survey"
	e.expect(200, "GET", p, owner, nil)
	e.expect(404, "GET", p+"-missing", client, nil)
	e.expect(200, "GET", "/api/v1/projects", client, nil)

	objs := p + "/objects"
	doc := e.doKeyed("POST", objs, owner, "doc-1", map[string]any{
		"type": "document", "title": "Tide gauge review", "body": "## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nMonthly readings.",
	})
	if doc.status != 201 {
		t.Fatalf("create document: %d %v", doc.status, doc.body)
	}
	docID := doc.body["id"].(string)
	e.expect(201, "POST", objs, client, map[string]any{
		"type": "handoff", "title": "Decide G-7 replacement", "fields": map[string]string{"next_action": "Request a quote", "progress": "Drift measured"},
		"references": []map[string]any{{"object_id": docID, "revision": 1, "section": "Findings"}},
	})
	e.expect(201, "POST", objs, client, map[string]any{"type": "decision", "title": "Replace gauge G-7 before March",
		"references": []map[string]any{{"object_id": docID}}})
	e.expect(403, "POST", objs, client, map[string]any{"type": "note", "title": "Private"})
	note := e.expect(201, "POST", objs, owner, map[string]any{"type": "note", "title": "Supplier contact", "body": "Fictional"}).body
	e.expect(404, "GET", objs+"/"+note["id"].(string), client, nil)
	e.expect(400, "POST", objs, client, map[string]any{"type": "memo", "title": "Unknown type"})

	e.expect(200, "GET", objs+"?type=document&include_removed=true", client, nil)
	// Excerpts are opt-in: the default listing has none, and a client never gets the private note's.
	for q, want := range map[string]map[string]string{
		"": {},
		"?excerpt=true": {
			"Tide gauge review":      "Gauge G-7 drifts 4 mm per month. Method Monthly readings.",
			"Decide G-7 replacement": "Request a quote",
		},
	} {
		got := map[string]string{}
		for _, o := range e.expect(200, "GET", objs+q, client, nil).body["objects"].([]any) {
			m := o.(map[string]any)
			if x, ok := m["excerpt"]; ok {
				got[m["title"].(string)] = x.(string)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("GET objects%s excerpts = %v, want %v", q, got, want)
		}
	}
	e.expect(400, "GET", objs+"?type=memo", client, nil)
	e.expect(200, "GET", objs+"/"+docID+"?revision=1", client, nil)
	e.expect(400, "GET", objs+"/"+docID+"?revision=0", client, nil)
	e.expect(200, "GET", objs+"/"+docID+"/section?name=Findings&revision=1", client, nil)
	e.expect(404, "GET", objs+"/"+docID+"/section?name=Missing", client, nil)
	e.expect(200, "GET", objs+"/"+docID+"/citations?limit=1", client, nil)
	e.expect(400, "GET", objs+"/"+docID+"/citations?limit=0", client, nil)
	e.expect(404, "GET", objs+"/missing/citations", client, nil)

	upd := e.doKeyed("POST", objs+"/"+docID+"/revisions", client, "doc-2", map[string]any{
		"expected_revision": 1, "title": "Tide gauge review", "body": "## Findings\n\nGauge G-7 drifts 9 mm per month.",
	})
	if upd.status != 201 {
		t.Fatalf("update: %d %v", upd.status, upd.body)
	}
	stale := e.expect(409, "POST", objs+"/"+docID+"/revisions", client, map[string]any{"expected_revision": 1, "title": "Stale"})
	if stale.body["error"].(map[string]any)["current_revision"] != float64(2) {
		t.Fatalf("stale write: %v", stale.body)
	}
	e.expect(200, "GET", objs+"/"+docID+"/revisions", client, nil)
	// A finding that cites r1 is now behind.
	e.expect(201, "POST", objs, client, map[string]any{"type": "finding", "title": "Drift",
		"references": []map[string]any{{"object_id": docID, "revision": 1, "section": "Findings"}, {"object_id": docID, "revision": 1}}})
	outdated := p + "/citations/outdated"
	page := e.expect(200, "GET", outdated+"?limit=1", client, nil)
	e.expect(200, "GET", outdated+"?after="+page.body["next_after"].(string), client, nil)
	e.expect(400, "GET", outdated+"?after=x", client, nil)
	e.expect(400, "GET", outdated+"?limit=0", client, nil)
	e.expect(404, "GET", "/api/v1/projects/missing/citations/outdated", client, nil)
	e.expect(403, "POST", objs+"/"+docID+"/undo", client, map[string]any{"expected_revision": 2})
	e.expect(201, "POST", objs+"/"+docID+"/undo", owner, map[string]any{"expected_revision": 2})
	e.expect(201, "POST", objs+"/"+docID+"/restore", client, map[string]any{"expected_revision": 3, "revision": 2})
	e.expect(400, "POST", objs+"/"+docID+"/restore", client, map[string]any{"expected_revision": 4, "revision": 9})
	e.expect(409, "POST", objs+"/"+docID+"/restore", client, map[string]any{"expected_revision": 3, "revision": 1})
	e.expect(200, "GET", p+"/history", owner, nil)
	e.expect(403, "GET", p+"/history", client, nil)

	e.expect(200, "GET", p+"/search?q=G-7&limit=5", client, nil)
	e.expect(400, "GET", p+"/search?q=%21%21", client, nil)
	e.expect(400, "GET", p+"/search?q=gauge&limit=51", client, nil)
	e.expect(200, "GET", "/api/v1/search?q=G-7&limit=5", client, nil)
	e.expect(400, "GET", "/api/v1/search?q=%21%21", client, nil)
	e.expect(400, "GET", "/api/v1/search?q=gauge&limit=51", client, nil)
	e.expect(200, "GET", p+"/context?task=gauge+replacement&max_tokens=2000", client, nil)
	e.expect(200, "GET", p+"/context?max_tokens=200", client, nil) // small budget: truncated, with pointers
	e.expect(400, "GET", p+"/context?max_tokens=1", client, nil)

	sem, fake := "/api/v1/semantic", map[string]string{"profile": "fake"}
	e.expect(200, "PUT", sem+"/profiles/mine", owner, map[string]any{"provider": "openai-compatible", "endpoint": "http://embedder/v1",
		"model": "m", "dimensions": 4, "request_dimensions": true, "api_key": "k"})
	e.expect(200, "DELETE", sem+"/profiles/mine", owner, nil)
	e.expect(200, "GET", sem, owner, nil)
	e.expect(403, "GET", sem, client, nil)
	e.expect(409, "PUT", sem, owner, fake)
	e.expect(200, "POST", sem+"/test", owner, fake)
	e.expect(200, "PUT", sem, owner, fake)
	e.expect(200, "GET", sem, owner, nil)
	e.expect(200, "DELETE", sem, owner, nil)

	e.expect(413, "POST", objs, client, `{"type":"document","title":"Big","body":"`+strings.Repeat("a", maxBodyBytes)+`"}`)
	req, _ := http.NewRequest("POST", e.srv.URL+objs, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+client)
	req.Header.Set("Content-Type", "text/plain")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 415 {
		t.Fatalf("text/plain body: %v %v", res, err)
	} else {
		res.Body.Close()
	}

	art := e.wantUpload(201, p+"/artifacts?filename=tides.csv", client, strings.NewReader("day,mm\n1,4\n"),
		"Content-Type", "text/csv", "Idempotency-Key", "art-1")
	artPath := p + "/artifacts/" + art["id"].(string)
	e.wantUpload(201, artPath+"/revisions?filename=tides.csv&expected_revision=1", client, chunked("day,mm\n1,9\n"), "Idempotency-Key", "art-2")
	e.wantUpload(409, artPath+"/revisions?filename=tides.csv&expected_revision=1", client, strings.NewReader("stale"))
	e.wantUpload(413, p+"/artifacts?filename=big.bin", client, chunked(strings.Repeat("a", testArtifactLimit+1)))
	e.wantUpload(415, p+"/artifacts?filename=a.gz", client, strings.NewReader("x"), "Content-Encoding", "gzip")
	e.wantUpload(400, p+"/artifacts", client, strings.NewReader("x"))
	e.expect(200, "GET", artPath+"?revision=1", client, nil)
	e.expect(404, "GET", artPath+"?revision=9", client, nil)
	e.expect(201, "POST", artPath+"/grants", client, map[string]any{"mode": "preview", "revision": 1})
	e.expect(400, "POST", artPath+"/grants", client, map[string]any{"mode": "preview", "revision": 0})
	e.expect(200, "PUT", artPath+"/page", owner, map[string]string{"visibility": "unlisted", "title": "Tides"})
	e.expect(200, "GET", artPath+"/page", owner, nil)
	e.expect(200, "PUT", artPath+"/page", client, map[string]string{"visibility": "private"})
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "short-lived", "name": "Short lived"})
	e.expect(403, "DELETE", "/api/v1/projects/short-lived", client, nil)
	e.expect(204, "DELETE", "/api/v1/projects/short-lived", owner, nil)
	e.expect(200, "GET", p+"/artifacts", client, nil)
	e.expect(200, "GET", "/api/v1/artifacts", owner, nil)
	e.expect(403, "GET", "/api/v1/artifacts", client, nil)
	e.expect(400, "GET", "/api/v1/artifacts?limit=5", owner, nil)
	e.expect(400, "GET", p+"/artifacts?limit=5", client, nil)
	e.expect(200, "GET", p+"/attachments?ref=attachments%2Ftides.csv", client, nil)
	e.expect(200, "GET", artPath+"/revisions", client, nil)
	e.expect(200, "GET", p+"/history/artifacts", owner, nil)
	e.expect(403, "GET", p+"/history/artifacts", client, nil)
	e.expect(200, "GET", artPath+"/content?revision=1", owner, nil)
	e.expect(403, "GET", artPath+"/content", client, nil)
	cite := []map[string]any{{"artifact_id": art["id"], "revision": 1}}
	cited := e.expect(201, "POST", objs, client, map[string]any{"type": "finding", "title": "From the table", "artifacts": cite}).body["id"].(string)
	e.expect(200, "GET", objs+"/"+cited, client, nil)
	e.expect(201, "POST", objs+"/"+cited+"/revisions", client, map[string]any{"expected_revision": 1, "title": "From the table", "artifacts": cite})
	e.expect(200, "GET", artPath+"/citations?limit=1", client, nil)
	e.expect(400, "GET", artPath+"/citations?limit=0", client, nil)
	e.expect(404, "GET", p+"/artifacts/missing/citations", client, nil)
	e.expect(200, "GET", p+"/context", client, nil)

	spare := e.wantUpload(201, p+"/artifacts?filename=spare.txt", client, strings.NewReader("x"))
	e.expect(403, "DELETE", p+"/artifacts/"+spare["id"].(string), client, nil)
	e.expect(204, "DELETE", p+"/artifacts/"+spare["id"].(string), owner, nil)
	e.expect(404, "DELETE", p+"/artifacts/"+spare["id"].(string), owner, nil)
	spareID := spare["id"].(string)
	e.expect(403, "GET", "/api/v1/trash", client, nil)
	if items := e.expect(200, "GET", "/api/v1/trash", owner, nil).body["items"].([]any); len(items) != 2 {
		t.Fatalf("trash: %v", items)
	}
	e.expect(403, "POST", "/api/v1/trash/"+spareID+"/restore", client, nil)
	e.expect(204, "POST", "/api/v1/trash/"+spareID+"/restore", owner, nil)
	e.expect(404, "POST", "/api/v1/trash/"+spareID+"/restore", owner, nil)
	e.expect(404, "DELETE", "/api/v1/trash/"+spareID, owner, nil)
	e.expect(204, "DELETE", p+"/artifacts/"+spareID, owner, nil)
	e.expect(403, "DELETE", "/api/v1/trash/"+spareID, client, nil)
	e.expect(204, "DELETE", "/api/v1/trash/"+spareID, owner, nil)
	doomed := e.expect(201, "POST", objs, client, map[string]any{"type": "finding", "title": "Doomed", "references": []map[string]any{{"object_id": docID}}}).body["id"].(string)
	citing := e.expect(201, "POST", objs, client, map[string]any{"type": "finding", "title": "Citing", "references": []map[string]any{{"object_id": doomed}}}).body["id"].(string)
	e.expect(403, "POST", objs+"/"+doomed+"/delete", client, map[string]any{"expected_revision": 1})
	e.expect(409, "POST", objs+"/"+doomed+"/delete", owner, map[string]any{"expected_revision": 2})
	if gone := e.expect(201, "POST", objs+"/"+doomed+"/delete", owner, map[string]any{"expected_revision": 1}).body; gone["cited_by"] != 1.0 || gone["removed"] != true {
		t.Fatalf("deleted %v", gone)
	}
	entry := e.expect(201, "POST", "/api/v1/global/entries", owner, map[string]any{"kind": "context", "title": "Doomed too", "body": ""}).body["id"].(string)
	e.expect(201, "POST", "/api/v1/global/entries/"+entry+"/remove", owner, map[string]any{"expected_revision": 1})
	if items := e.expect(200, "GET", "/api/v1/trash", owner, nil).body["items"].([]any); len(items) != 3 {
		t.Fatalf("trash: %v", items)
	}
	e.expect(204, "POST", "/api/v1/trash/"+entry+"/restore", owner, nil)
	e.expect(200, "GET", objs+"/"+doomed+"/revisions", owner, nil)
	e.expect(204, "DELETE", "/api/v1/trash/"+doomed, owner, nil)
	e.expect(404, "GET", objs+"/"+doomed, owner, nil)
	if refs := e.expect(200, "GET", objs+"/"+citing, owner, nil).body["references"].([]any); refs[0].(map[string]any)["purged"] != true {
		t.Fatalf("references %v", refs)
	}
	e.expect(204, "DELETE", p, owner, nil)
	e.expect(204, "POST", "/api/v1/trash/"+e.expect(200, "GET", "/api/v1/trash", owner, nil).body["items"].([]any)[0].(map[string]any)["id"].(string)+"/restore", owner, nil)
	e.expect(403, "PUT", "/api/v1/me/preferences", client, map[string]any{"theme": "dark", "map": false})
	e.expect(400, "PUT", "/api/v1/me/preferences", owner, map[string]any{"theme": "pink", "map": false})
	e.expect(200, "PUT", "/api/v1/me/preferences", owner, map[string]any{"theme": "dark", "map": false})
	if me := e.expect(200, "GET", "/api/v1/me", owner, nil).body; me["preferences"].(map[string]any)["theme"] != "dark" {
		t.Fatalf("me %v", me)
	}
	e.expect(403, "GET", "/api/v1/download", client, nil)
	zipped := e.do("GET", "/api/v1/download", owner, nil)
	if zipped.status != 200 || !strings.HasPrefix(zipped.header.Get("Content-Disposition"), "attachment; filename=\"cellar-20") {
		t.Fatalf("download: %d %v", zipped.status, zipped.header)
	}
	e.expect(409, "POST", "/api/v1/projects", owner, map[string]string{"slug": "short-lived", "name": "Again"})
	e.expect(403, "GET", "/api/v1/log", client, nil)
	e.expect(400, "GET", "/api/v1/log?limit=0", owner, nil)
	e.expect(404, "GET", "/api/v1/log?project=short-lived", owner, nil)
	gone := e.expect(200, "GET", "/api/v1/log?limit=200", owner, nil).body["changes"].([]any)
	byAction := map[string]string{}
	for _, c := range gone {
		c := c.(map[string]any)
		byAction[c["action"].(string)] = fmt.Sprintf("/api/v1/log/%v/revert", c["id"])
	}
	e.expect(403, "POST", byAction["delete"], client, nil)
	e.expect(400, "POST", byAction["purge"], owner, nil)
	e.expect(204, "POST", byAction["delete"], owner, nil)
	e.expect(409, "POST", byAction["delete"], owner, nil)
	e.expect(404, "POST", "/api/v1/log/999999/revert", owner, nil)
	e.expect(204, "DELETE", "/api/v1/projects/short-lived", owner, nil)

	canvas := map[string]any{"version": 1, "elements": []map[string]any{
		{"id": "g1", "kind": "group", "width": 600, "height": 300, "text": "Gauge G-7"},
		{"id": "s1", "kind": "sticky", "x": 20, "y": 40, "width": 200, "height": 120, "text": "Drift 4 mm", "color": "yellow", "parent": "g1"},
		{"id": "c1", "kind": "card", "x": 300, "y": 40, "width": 240, "height": 120, "object_id": docID},
		{"id": "i1", "kind": "image", "x": 0, "y": 400, "width": 320, "height": 200, "artifact_id": art["id"], "text": "Tide chart"},
		{"id": "a1", "kind": "arrow", "from": "s1", "to": "c1", "from_side": "right", "to_side": "left", "from_end": "arrow", "to_end": "none"},
	}}
	cv := e.expect(201, "POST", p+"/canvases", client, map[string]any{"title": "G-7 evidence map", "canvas": canvas}).body
	cvPath := objs + "/" + cv["id"].(string)
	if cv["format"] != "canvas" || cv["body"] != "Gauge G-7\n\nDrift 4 mm\n\nTide chart" || len(cv["references"].([]any)) != 1 {
		t.Fatalf("created canvas: %v", cv)
	}
	e.expect(403, "POST", p+"/canvases", client, map[string]any{"type": "note", "title": "Private map", "canvas": canvas})
	e.expect(400, "POST", p+"/canvases", client, map[string]any{"title": "Bad", "canvas": map[string]any{"version": 1,
		"elements": []map[string]any{{"id": "x", "kind": "arrow", "from": "x", "to": "y"}}}})
	e.expect(200, "GET", cvPath+"/canvas?revision=1", client, nil)
	e.expect(400, "GET", objs+"/"+docID+"/canvas", client, nil)
	e.expect(400, "POST", cvPath+"/revisions", client, map[string]any{"expected_revision": 1, "title": "Now Markdown", "body": "text"})
	e.expect(400, "POST", cvPath+"/canvas", client, map[string]any{"expected_revision": 1, "delete": []string{"s1"}}) // a1 would dangle
	e.expect(201, "POST", cvPath+"/canvas", client, map[string]any{"expected_revision": 1, "delete": []string{"a1", "s1"},
		"upsert": []map[string]any{{"id": "t1", "kind": "text", "width": 100, "height": 40, "text": "Replaced"}}})
	e.expect(400, "POST", cvPath+"/canvas", client, map[string]any{"expected_revision": 2, "front": []string{"s1"}}) // deleted
	e.expect(201, "POST", cvPath+"/canvas", client, map[string]any{"expected_revision": 2, "front": []string{"i1"}})
	e.expect(409, "POST", cvPath+"/canvas", client, map[string]any{"expected_revision": 1, "title": "Stale"})

	// Overview: owner-only workspace graph with real edges and no bodies.
	ov := e.expect(200, "GET", "/api/v1/overview", owner, nil).body
	kinds := map[string]bool{}
	for _, x := range ov["edges"].([]any) {
		edge := x.(map[string]any)
		kinds[edge["kind"].(string)] = edge["from"] == cv["id"]
	}
	if !kinds["image"] || !kinds["reference"] || ov["truncated"] != false || strings.Contains(fmt.Sprint(ov), "Tide chart") || strings.Contains(fmt.Sprint(ov), "Monthly readings") {
		t.Fatalf("overview: %v", ov)
	}
	if ov := e.expect(200, "GET", "/api/v1/overview?project=harbor-survey&limit=1", owner, nil).body; ov["truncated"] != true || len(ov["nodes"].([]any)) != 1 {
		t.Fatalf("truncated overview: %v", ov)
	}
	e.expect(400, "GET", "/api/v1/overview?limit=501", owner, nil)
	e.expect(404, "GET", "/api/v1/overview?project=missing", owner, nil)
	e.expect(403, "GET", "/api/v1/overview", client, nil)

	// Global memory: owner CRUD with no project in the path, and clients as far as their access goes.
	gl := "/api/v1/global"
	e.expect(403, "GET", gl+"/entries", client, nil)
	g := e.doKeyed("POST", gl+"/entries", owner, "global-1", map[string]any{"kind": "context", "title": "Answer in Spanish", "body": "Unless asked."})
	if g.status != 201 || g.body["revision"] != float64(1) {
		t.Fatalf("create global: %d %v", g.status, g.body)
	}
	if again := e.doKeyed("POST", gl+"/entries", owner, "global-1", map[string]any{"kind": "context", "title": "Answer in Spanish", "body": "Unless asked."}); again.body["id"] != g.body["id"] {
		t.Fatalf("idempotent replay: %v", again.body)
	}
	gp := gl + "/entries/" + g.body["id"].(string)
	e.expect(403, "POST", gl+"/entries", client, map[string]any{"kind": "finding", "title": "Client write"})
	e.expect(400, "POST", gl+"/entries", owner, map[string]any{"kind": "note", "title": "Bad kind"})
	e.expect(201, "POST", gp+"/revisions", owner, map[string]any{"expected_revision": 1, "title": "Answer in Spanish", "body": "Always."})
	e.expect(409, "POST", gp+"/revisions", owner, map[string]any{"expected_revision": 1, "title": "Stale"})
	level := "/api/v1/clients/" + clientID + "/access"
	e.expect(204, "PUT", level, owner, map[string]string{"access": "read"})
	e.expect(403, "PUT", level, client, map[string]string{"access": "full"})
	e.expect(400, "PUT", level, owner, map[string]string{"access": "all"})
	e.expect(200, "GET", gl+"/entries?kind=context", client, nil)
	e.expect(200, "GET", gp+"?revision=1", client, nil)
	e.expect(403, "GET", gp+"/revisions", client, nil)
	e.expect(201, "POST", gp+"/remove", owner, map[string]any{"expected_revision": 2})
	e.expect(404, "GET", gp, client, nil)
	e.expect(200, "GET", gl+"/entries?include_removed=true", owner, nil)
	e.expect(200, "GET", gp+"/revisions", owner, nil)
	e.expect(201, "POST", gp+"/restore", owner, map[string]any{"expected_revision": 3})
	e.expect(409, "POST", gp+"/restore", owner, map[string]any{"expected_revision": 4})
	e.expect(201, "POST", gp+"/restore-revision", owner, map[string]any{"expected_revision": 4, "revision": 1})
	e.expect(400, "POST", gp+"/restore-revision", owner, map[string]any{"expected_revision": 5, "revision": 3})
	e.expect(403, "POST", gp+"/restore-revision", client, map[string]any{"expected_revision": 5, "revision": 1})
	e.expect(204, "PUT", level, owner, map[string]string{"access": "projects"})
	e.expect(403, "GET", gp, client, nil)
	if search := e.expect(200, "GET", p+"/search?q=Spanish", owner, nil).body["results"].([]any); len(search) != 0 {
		t.Fatalf("project search found global memory: %v", search)
	}
	if search := e.expect(200, "GET", "/api/v1/search?q=Spanish", owner, nil).body["results"].([]any); len(search) != 1 || search[0].(map[string]any)["global"] != true {
		t.Fatalf("search everywhere: %v", search)
	}
	if search := e.expect(200, "GET", "/api/v1/search?q=Spanish", client, nil).body["results"].([]any); len(search) != 0 {
		t.Fatalf("search everywhere without global access: %v", search)
	}

	e.expect(404, "PUT", "/api/v1/clients/0196f0c2-0000-7000-8000-000000000000/access", owner, map[string]string{"access": "read"})
	e.expect(204, "DELETE", "/api/v1/clients/"+clientID, owner, nil)
	e.expect(409, "PUT", level, owner, map[string]string{"access": "read"})
	e.expect(404, "DELETE", "/api/v1/clients/"+clientID+"x", owner, nil)
	e.expect(401, "GET", p, client, nil)

	e.expect(200, "PUT", p, owner, map[string]string{"slug": "renamed", "name": "Renamed"})

	s := loadSpec(t)
	for _, o := range s.ops {
		ok := false
		for code := range o.op["responses"].(map[string]any) {
			if _, hit := e.seen.Load(o.key + " " + code); hit && code[0] == '2' {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s: no successful exchange checked", o.key)
		}
	}
	for _, status := range []string{"400", "401", "403", "404", "409", "413", "415"} {
		hit := false
		e.seen.Range(func(k, _ any) bool {
			hit = hit || strings.HasSuffix(k.(string), " "+status)
			return !hit
		})
		if !hit {
			t.Errorf("no %s exchange checked", status)
		}
	}
}
