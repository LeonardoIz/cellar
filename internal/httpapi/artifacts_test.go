package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
)

// testArtifactLimit keeps oversize cases cheap.
const testArtifactLimit = 1024

func newArtifacts(t testing.TB, svc *core.Service, maxBytes int64) *core.Artifacts {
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

// testGrantLimit keeps a full grant store cheap to reach.
const testGrantLimit = 4

// newDelivery issues grants for origin, by default a local artifact hostname.
func newDelivery(t testing.TB, arts *core.Artifacts, origin ...string) *delivery.Delivery {
	t.Helper()
	o := "http://artifacts.localhost:8081"
	if len(origin) > 0 {
		o = origin[0]
	}
	d, err := delivery.New(arts, delivery.Config{Origin: o, MaxGrants: testGrantLimit})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// redeem fetches a grant URL from the artifact handler, as the artifact listener would.
func (e *env) redeem(grantURL string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.grants.Handler().ServeHTTP(w, httptest.NewRequest("GET", grantURL, nil))
	return w
}

// upload sends body as a raw artifact upload. A nil contentType sends no Content-Type;
// an unsized body (not a *strings.Reader) is sent chunked, without Content-Length.
func (e *env) upload(path, token string, body io.Reader, header ...string) response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	r := response{status: res.StatusCode, header: res.Header}
	raw, _ := io.ReadAll(res.Body)
	if err := json.Unmarshal(raw, &r.body); err != nil {
		e.t.Fatalf("POST %s: bad JSON %q", path, raw)
	}
	if strings.Contains(string(raw), e.dir) || strings.Contains(string(raw), "staging") || strings.Contains(string(raw), "sha256/") {
		e.t.Fatalf("POST %s: response reveals a storage path: %s", path, raw)
	}
	return r
}

func (e *env) wantUpload(want int, path, token string, body io.Reader, header ...string) map[string]any {
	e.t.Helper()
	r := e.upload(path, token, body, header...)
	if r.status != want {
		e.t.Fatalf("POST %s = %d %v, want %d", path, r.status, r.body, want)
	}
	return r.body
}

func (e *env) artifactRows() int {
	e.t.Helper()
	var n int
	if err := e.db.Read.QueryRow(`SELECT COUNT(*) FROM artifact_revisions`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// chunked hides the length of s, so the client sends it without Content-Length.
func chunked(s string) io.Reader { return io.MultiReader(strings.NewReader(s)) }

func TestArtifactUploadsREST(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Plotter", "access": "projects"}).body
	clientID, client := c["client"].(map[string]any)["id"].(string), c["token"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	arts := "/api/v1/projects/harbor/artifacts"

	// Without a token nothing is stored.
	e.wantUpload(401, arts+"?filename=tides.csv", "", strings.NewReader("x"))

	v1 := "day,mm\n1,4\n"
	x := e.wantUpload(201, arts+"?filename=tides.csv", client, strings.NewReader(v1),
		"Content-Type", "text/CSV; Charset=utf-8", "Idempotency-Key", "tides-1")
	id := x["id"].(string)
	if x["revision"] != 1.0 || x["current_revision"] != 1.0 || x["filename"] != "tides.csv" ||
		x["declared_media_type"] != "text/csv; charset=utf-8" || x["digest"] != digest(v1) || x["size"] != float64(len(v1)) {
		t.Fatalf("created: %v", x)
	}
	// A retry returns the original result; the same key for other bytes is a conflict.
	if again := e.wantUpload(201, arts+"?filename=tides.csv", client, chunked(v1),
		"Content-Type", "text/csv; charset=utf-8", "Idempotency-Key", "tides-1"); again["id"] != id || again["revision"] != 1.0 {
		t.Fatalf("replay: %v", again)
	}
	e.wantUpload(409, arts+"?filename=tides.csv", client, strings.NewReader("other"),
		"Content-Type", "text/csv; charset=utf-8", "Idempotency-Key", "tides-1")

	// Without Content-Type the declared type is octet-stream; an empty body is valid.
	if y := e.wantUpload(201, arts+"?filename=empty.bin", owner, strings.NewReader("")); y["declared_media_type"] != "application/octet-stream" || y["size"] != 0.0 {
		t.Fatalf("empty: %v", y)
	}

	revs := arts + "/" + id + "/revisions"
	v2 := "day,mm\n1,4\n2,9\n"
	if y := e.wantUpload(201, revs+"?expected_revision=1&filename=tides-v2.csv", owner, chunked(v2), "Content-Type", "text/csv"); y["revision"] != 2.0 || y["digest"] != digest(v2) {
		t.Fatalf("update: %v", y)
	}
	stale := e.wantUpload(409, revs+"?expected_revision=1&filename=late.csv", client, strings.NewReader("late"))
	if stale["error"].(map[string]any)["current_revision"] != 2.0 {
		t.Fatalf("stale: %v", stale)
	}

	// Exact and current metadata; never the bytes.
	cur := e.expect(200, "GET", arts+"/"+id, client, nil).body
	old := e.expect(200, "GET", arts+"/"+id+"?revision=1", client, nil).body
	if cur["revision"] != 2.0 || cur["filename"] != "tides-v2.csv" || old["revision"] != 1.0 || old["current_revision"] != 2.0 || old["digest"] != digest(v1) {
		t.Fatalf("metadata: current %v, revision 1 %v", cur, old)
	}
	e.expect(404, "GET", arts+"/"+id+"?revision=3", client, nil)
	e.expect(400, "GET", arts+"/"+id+"?revision=0", client, nil)
	e.expect(400, "GET", arts+"/"+id+"?revision=1&revision=2", client, nil)
	e.expect(400, "GET", arts+"/"+id+"?rev=1", client, nil)
	e.expect(404, "GET", arts+"/0196f0c2-0000-7000-8000-000000000000", client, nil)
	// Only the owner reads content, and then only as base64 JSON.
	e.expect(403, "GET", arts+"/"+id+"/content", client, nil)
	e.wantUpload(404, arts+"/0196f0c2-0000-7000-8000-000000000000/revisions?expected_revision=1&filename=a", owner, strings.NewReader("x"))

	rows := e.artifactRows()
	// Invalid and ambiguous inputs store nothing.
	for _, bad := range []struct {
		path   string
		header []string
	}{
		{arts, nil}, // no filename
		{arts + "?filename=a/b.txt", nil},
		{arts + "?filename=..", nil},
		{arts + "?filename=a.txt&filename=b.txt", nil},
		{arts + "?filename=a.txt&expected_revision=1", nil},
		{arts + "?filename=a.txt&x=%zz", nil},
		{arts + "?filename=a.txt", []string{"Content-Type", "not a type"}},
		{arts + "?filename=a.txt", []string{"Content-Type", "text/plain", "Content-Type", "text/csv"}},
		{arts + "?filename=a.txt", []string{"Idempotency-Key", "a", "Idempotency-Key", "b"}},
		{arts + "?filename=a.txt", []string{"Idempotency-Key", "has space"}},
		{revs + "?filename=a.txt", nil},
		{revs + "?filename=a.txt&expected_revision=0", nil},
		{revs + "?filename=a.txt&expected_revision=two", nil},
		{revs + "?filename=a.txt&expected_revision=2&expected_revision=2", nil},
	} {
		e.wantUpload(400, bad.path, client, strings.NewReader("x"), bad.header...)
	}
	e.wantUpload(415, arts+"?filename=a.txt.gz", client, strings.NewReader("x"), "Content-Encoding", "gzip")

	// Oversize with a declared or an unknown length; the limit itself is accepted.
	big := strings.Repeat("a", testArtifactLimit+1)
	e.wantUpload(413, arts+"?filename=big.bin", client, strings.NewReader(big))
	e.wantUpload(413, arts+"?filename=big.bin", client, chunked(big))
	e.wantUpload(413, revs+"?expected_revision=2&filename=big.bin", client, chunked(big))
	if n := e.artifactRows(); n != rows {
		t.Fatalf("rejected uploads stored %d revisions", n-rows)
	}
	e.wantUpload(201, arts+"?filename=limit.bin", client, chunked(big[1:]))

	// Read-only access and revocation apply to the next upload.
	e.expect(204, "PUT", "/api/v1/clients/"+clientID+"/access", owner, map[string]string{"access": "read"})
	e.wantUpload(403, arts+"?filename=late.txt", client, strings.NewReader("x"))
	e.expect(200, "GET", arts+"/"+id, client, nil)
	e.expect(204, "DELETE", "/api/v1/clients/"+clientID, owner, nil)
	e.wantUpload(401, arts+"?filename=late.txt", client, strings.NewReader("x"))
}

// failingBody yields some bytes, then fails like a dropped connection.
type failingBody struct{ sent bool }

func (f *failingBody) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

// cancelling yields bytes but cancels the request on its first read, as a disconnect would.
type cancelling struct{ cancel context.CancelFunc }

func (c cancelling) Read(p []byte) (int, error) {
	c.cancel()
	return copy(p, "partial"), nil
}

func TestArtifactUploadInterrupted(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	h := newHandler(t, e.db, slog.New(slog.NewTextHandler(io.Discard, nil)))

	for name, req := range map[string]func() *http.Request{
		"broken body": func() *http.Request {
			return httptest.NewRequest("POST", "/api/v1/projects/harbor/artifacts?filename=a.bin", &failingBody{})
		},
		"client gone": func() *http.Request {
			ctx, cancel := context.WithCancel(context.Background())
			return httptest.NewRequestWithContext(ctx, "POST", "/api/v1/projects/harbor/artifacts?filename=a.bin", cancelling{cancel})
		},
	} {
		r := req()
		r.Header.Set("Authorization", "Bearer "+owner)
		r.Header.Set("Idempotency-Key", "retry-me")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "interrupted") {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if n := e.artifactRows(); n != 0 {
		t.Fatalf("interrupted uploads stored %d revisions", n)
	}
	// The key was not consumed: a complete retry succeeds.
	e.wantUpload(201, "/api/v1/projects/harbor/artifacts?filename=a.bin", owner, strings.NewReader("data"), "Idempotency-Key", "retry-me")
}

func TestArtifactUploadSessionOrigin(t *testing.T) {
	_, a := oidcEnv(t)
	a.call(http.DefaultClient, "POST", "/api/v1/projects", `{"slug":"dock","name":"Dock"}`, "Authorization", "Bearer "+a.owner)
	b := browser(t)
	a.login(b)
	path := "/api/v1/projects/dock/artifacts?filename=plan.txt"
	if code, _ := a.call(b, "POST", path, "draft"); code != 403 {
		t.Fatalf("cookie upload without origin: %d", code)
	}
	if code, _ := a.call(b, "POST", path, "draft", "Origin", "http://evil.example"); code != 403 {
		t.Fatalf("cross-origin cookie upload: %d", code)
	}
	code, x := a.call(b, "POST", path, "draft", "Origin", a.srv.URL)
	if code != 201 || x["filename"] != "plan.txt" {
		t.Fatalf("same-origin cookie upload: %d %v", code, x)
	}
	if code, _ := a.call(b, "GET", "/api/v1/projects/dock/artifacts/"+x["id"].(string), ""); code != 200 {
		t.Fatalf("cookie metadata read: %d", code)
	}

	grants := "/api/v1/projects/dock/artifacts/" + x["id"].(string) + "/grants"
	for _, origin := range []string{"", "http://evil.example", "http://artifacts.localhost:8081"} {
		h := []string{"Content-Type", "application/json"}
		if origin != "" {
			h = append(h, "Origin", origin)
		}
		if code, _ := a.call(b, "POST", grants, `{"mode":"preview"}`, h...); code != 403 {
			t.Fatalf("cookie grant from origin %q: %d", origin, code)
		}
	}
	code, g := a.call(b, "POST", grants, `{"mode":"preview"}`, "Content-Type", "application/json", "Origin", a.srv.URL)
	if code != 201 || g["revision"] != 1.0 {
		t.Fatalf("same-origin cookie grant: %d %v", code, g)
	}
	if strings.Contains(a.logs.String(), "/g/") {
		t.Fatal("a grant URL reached the logs")
	}
}

func TestArtifactGrantsDisabledByDefault(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	id := e.wantUpload(201, "/api/v1/projects/harbor/artifacts?filename=a.txt", owner, strings.NewReader("a"))["id"].(string)
	path := "/api/v1/projects/harbor/artifacts/" + id + "/grants"
	e.expect(401, "POST", path, "", map[string]string{"mode": "download"})
	if r := e.expect(404, "POST", path, owner, map[string]string{"mode": "download"}); r.body["error"].(map[string]any)["message"] != "artifact delivery is not enabled" {
		t.Fatalf("disabled: %v", r.body)
	}
}

func TestArtifactGrantsREST(t *testing.T) {
	const origin = "http://artifacts.localhost:8081"
	e := start(t, t.TempDir(), origin)
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Plotter", "access": "projects"}).body
	client := c["token"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "harbor", "name": "Harbor"})
	arts := "/api/v1/projects/harbor/artifacts"
	id := e.wantUpload(201, arts+"?filename=tides.txt", owner, strings.NewReader("first"))["id"].(string)
	e.wantUpload(201, arts+"/"+id+"/revisions?expected_revision=1&filename=tides-v2.txt", owner, strings.NewReader("second"))
	path := arts + "/" + id + "/grants"

	// Authorization: no token and a missing artifact fail before a grant exists.
	e.expect(401, "POST", path, "", map[string]string{"mode": "download"})
	e.expect(404, "POST", arts+"/missing/grants", client, map[string]string{"mode": "download"})

	// Omitted revision means the current one; the link stays pinned to it.
	cur := e.expect(201, "POST", path, client, map[string]string{"mode": "download"})
	u, _ := cur.body["url"].(string)
	if !strings.HasPrefix(u, origin+"/g/") || strings.Contains(u, id) || cur.body["revision"] != 2.0 ||
		cur.body["mode"] != "download" || cur.body["expires_at"] == nil || cur.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("current grant: %v %v", cur.body, cur.header)
	}
	if w := e.redeem(u); w.Code != 200 || w.Body.String() != "second" {
		t.Fatalf("current download: %d %q", w.Code, w.Body)
	}

	// An exact historical revision.
	old := e.expect(201, "POST", path, client, map[string]any{"mode": "preview", "revision": 1}).body
	if old["revision"] != 1.0 || old["mode"] != "preview" {
		t.Fatalf("historical grant: %v", old)
	}
	if w := e.redeem(old["url"].(string)); w.Code != 200 || !strings.Contains(w.Body.String(), "<pre>first</pre>") {
		t.Fatalf("historical preview: %d %q", w.Code, w.Body)
	}
	e.expect(404, "POST", path, client, map[string]any{"mode": "download", "revision": 3})

	// Isolation: the application origin never serves the grant, and the artifact handler refuses the application host.
	if code, b := e.raw(strings.TrimPrefix(u, origin), client); strings.Contains(string(b), "second") {
		t.Fatalf("application origin served artifact bytes: %d", code)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", u, nil)
	r.Host = strings.TrimPrefix(e.srv.URL, "http://")
	if e.grants.Handler().ServeHTTP(w, r); w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("artifact handler on the application host: %d", w.Code)
	}

	for _, bad := range []any{
		map[string]any{"mode": "download", "revision": 0},
		map[string]any{"mode": "download", "revision": nil},
		map[string]any{"mode": "download", "revision": -1},
		map[string]any{"mode": "inline"},
		map[string]any{},
		map[string]any{"mode": "download", "revision": "1"},
		map[string]any{"mode": "download", "ttl": 60},
	} {
		e.expect(400, "POST", path, client, bad)
	}
	e.expect(400, "POST", path+"?revision=1", client, map[string]string{"mode": "download"})
	e.wantUpload(415, path, client, strings.NewReader(`{"mode":"download"}`))

	// A full grant store answers 503 instead of evicting live links.
	for i := 2; i < testGrantLimit; i++ {
		e.expect(201, "POST", path, owner, map[string]string{"mode": "download"})
	}
	if r := e.expect(503, "POST", path, owner, map[string]string{"mode": "download"}); r.header.Get("Retry-After") == "" {
		t.Fatalf("full store: %v %v", r.body, r.header)
	}
}

// TestArtifactLibraryREST covers listing, per-artifact revisions, owner activity and
// the owner's base64 preview content: privacy, project isolation, idempotent retries,
// content detection independent of the declared type, and revocation.
func TestArtifactLibraryREST(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Plotter", "access": "projects"}).body
	clientID, client := c["client"].(map[string]any)["id"].(string), c["token"].(string)
	for _, slug := range []string{"harbor", "other"} {
		e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": slug, "name": slug})
	}
	arts := "/api/v1/projects/harbor/artifacts"

	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	pdf := "%PDF-1.7\n%\xe2\xe3\n1 0 obj\n"
	html := "<script>alert(1)</script>"
	bin := "\x00\x01\x02\xff"
	up := func(name, body, declared, key string) string {
		x := e.wantUpload(201, arts+"?filename="+name, client, strings.NewReader(body), "Content-Type", declared, "Idempotency-Key", key)
		return x["id"].(string)
	}
	imgID := up("chart.png", png, "text/html", "img") // the declared type is a lie and must not matter
	pdfID := up("report.pdf", pdf, "application/pdf", "pdf")
	htmlID := up("page.html", html, "text/html", "html")
	binID := up("blob.bin", bin, "image/png", "bin")
	// A retried upload returns the same artifact and records nothing new.
	if again := up("page.html", html, "text/html", "html"); again != htmlID || e.artifactRows() != 4 {
		t.Fatalf("idempotent retry: %s rows %d", again, e.artifactRows())
	}
	e.wantUpload(201, arts+"/"+htmlID+"/revisions?filename=page.md&expected_revision=1", owner, strings.NewReader("# Title"),
		"Content-Type", "text/markdown")
	foreign := e.wantUpload(201, "/api/v1/projects/other/artifacts?filename=x.txt", owner, strings.NewReader("other"))["id"].(string)

	list := e.expect(200, "GET", arts, client, nil).body["artifacts"].([]any)
	if len(list) != 4 {
		t.Fatalf("list: %v", list)
	}
	if first := list[0].(map[string]any); first["id"] != htmlID || first["revision"] != 2.0 || first["filename"] != "page.md" {
		t.Fatalf("most recent first: %v", first)
	}
	revs := e.expect(200, "GET", arts+"/"+htmlID+"/revisions", client, nil).body["revisions"].([]any)
	if len(revs) != 2 || revs[0].(map[string]any)["revision"] != 1.0 || revs[1].(map[string]any)["author"].(map[string]any)["kind"] != "owner" ||
		revs[0].(map[string]any)["author"].(map[string]any)["id"] != clientID {
		t.Fatalf("revisions: %v", revs)
	}
	hist := e.expect(200, "GET", "/api/v1/projects/harbor/history/artifacts", owner, nil).body["revisions"].([]any)
	if len(hist) != 5 || hist[0].(map[string]any)["id"] != htmlID || hist[0].(map[string]any)["revision"] != 2.0 {
		t.Fatalf("history: %v", hist)
	}
	for _, h := range hist {
		if h.(map[string]any)["id"] == foreign {
			t.Fatal("history leaks another project's artifact")
		}
	}
	e.expect(403, "GET", "/api/v1/projects/harbor/history/artifacts", client, nil)
	page := e.expect(200, "GET", "/api/v1/projects/harbor/history/artifacts?limit=3", owner, nil).body
	rest := e.expect(200, "GET", "/api/v1/projects/harbor/history/artifacts?before="+page["next_before"].(string), owner, nil).body
	if joined := append(page["revisions"].([]any), rest["revisions"].([]any)...); rest["next_before"] != nil || !reflect.DeepEqual(joined, hist) {
		t.Fatalf("pages %v, %v", page, rest)
	}

	content := func(id, q string) map[string]any {
		r := e.expect(200, "GET", arts+"/"+id+"/content"+q, owner, nil)
		if ct := r.header.Get("Content-Type"); ct != "application/json" || r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("content headers: %v", r.header)
		}
		return r.body
	}
	for id, want := range map[string][3]string{
		imgID:  {"image", "image/png", png},
		pdfID:  {"pdf", "application/pdf", pdf},
		htmlID: {"text", "text/plain; charset=utf-8", html},
	} {
		q := ""
		if id == htmlID {
			q = "?revision=1"
		}
		b := content(id, q)
		raw, err := base64.StdEncoding.DecodeString(b["data"].(string))
		if err != nil || b["kind"] != want[0] || b["media_type"] != want[1] || !bytes.Equal(raw, []byte(want[2])) {
			t.Fatalf("content %s: %v", id, b)
		}
	}
	if b := content(htmlID, ""); b["artifact"].(map[string]any)["revision"] != 2.0 {
		t.Fatalf("current content: %v", b)
	}
	e.expect(415, "GET", arts+"/"+binID+"/content", owner, nil)
	e.expect(403, "GET", arts+"/"+imgID+"/content", client, nil)
	e.expect(404, "GET", arts+"/"+imgID+"/content?revision=2", owner, nil)
	e.expect(400, "GET", arts+"/"+imgID+"/content?revision=1&revision=1", owner, nil)
	e.expect(400, "GET", arts+"/"+imgID+"/content?raw=true", owner, nil)

	// Another project's artifact is invisible through this project, even to the owner.
	e.expect(404, "GET", arts+"/"+foreign+"/revisions", owner, nil)
	e.expect(404, "GET", arts+"/"+foreign+"/content", owner, nil)
	e.expect(404, "GET", arts+"/"+foreign+"/revisions", client, nil)

	// Revocation applies to the next request.
	e.expect(204, "DELETE", "/api/v1/clients/"+clientID, owner, nil)
	e.expect(401, "GET", arts, client, nil)
}

// Synthetic headers only: enough bytes for each signature, never a playable file.
var mediaSamples = map[string][3]string{
	"tone.mp3":    {"audio", "audio/mpeg", "ID3\x04\x00\x00\x00\x00\x00\x00rest"},
	"frame.mp3":   {"audio", "audio/mpeg", "\xff\xfb\x90\x64\x00\x00\x00\x00"},
	"tone.wav":    {"audio", "audio/wave", "RIFF\x24\x00\x00\x00WAVEfmt "},
	"tone.ogg":    {"audio", "audio/ogg", "OggS\x00\x02\x00\x00\x00\x00\x00\x00"},
	"clip.mp4":    {"video", "video/mp4", "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"},
	"clip.webm":   {"video", "video/webm", "\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01"},
	"adts.aac":    {"", "", "\xff\xf1\x50\x80\x00\x1f\xfc"},
	"riff.avi":    {"", "", "RIFF\x24\x00\x00\x00AVI LIST"},
	"photo.jpeg":  {"image", "image/jpeg", "\xff\xd8\xff\xe0\x00\x10JFIF"},
	"notes.plain": {"text", "text/plain; charset=utf-8", "plain"},
}

func TestPreviewKindAudioVideo(t *testing.T) {
	for name, want := range mediaSamples {
		if kind, typ := previewKind([]byte(want[2])); kind != want[0] || typ != want[1] {
			t.Errorf("%s: %q %q, want %q %q", name, kind, typ, want[0], want[1])
		}
	}
}

func TestAttachmentsREST(t *testing.T) {
	e := start(t, t.TempDir())
	owner := e.bootstrap()
	c := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Reader", "access": "projects"}).body
	client := c["token"].(string)
	for _, slug := range []string{"harbor", "other"} {
		e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": slug, "name": slug})
	}
	arts := "/api/v1/projects/harbor/artifacts"
	resolve := func(want int, token, ref string) map[string]any {
		return e.expect(want, "GET", "/api/v1/projects/harbor/attachments?ref="+url.QueryEscape(ref), token, nil).body
	}

	clip := mediaSamples["clip.mp4"][2]
	id := e.wantUpload(201, arts+"?filename=clip.mp4", owner, strings.NewReader(clip), "Content-Type", "video/mp4")["id"].(string)
	e.wantUpload(201, arts+"/"+id+"/revisions?filename=clip.mp4&expected_revision=1", owner, strings.NewReader(mediaSamples["clip.webm"][2]))
	e.wantUpload(201, "/api/v1/projects/other/artifacts?filename=elsewhere.mp3", owner, strings.NewReader(mediaSamples["tone.mp3"][2]))

	// The pinned form reaches the earlier revision; its bytes play as video. The name form follows the current one.
	pinned := resolve(200, client, "attachments/"+digest(clip)+"/My clip (draft).mp4")
	if pinned["id"] != id || pinned["revision"] != 1.0 {
		t.Fatalf("pinned: %v", pinned)
	}
	if b := e.expect(200, "GET", arts+"/"+id+"/content?revision=1", owner, nil).body; b["kind"] != "video" || b["media_type"] != "video/mp4" {
		t.Fatalf("content: %v", b)
	}
	if named := resolve(200, owner, "attachments/clip.mp4"); named["revision"] != 2.0 {
		t.Fatalf("named: %v", named)
	}
	resolve(404, owner, "attachments/elsewhere.mp3")
	resolve(404, owner, "attachments/"+digest(mediaSamples["tone.mp3"][2])+"/elsewhere.mp3")
	resolve(400, owner, "https://example.com/clip.mp4")
	resolve(400, owner, "attachments/../clip.mp4")
	e.expect(400, "GET", "/api/v1/projects/harbor/attachments", owner, nil)
	e.expect(400, "GET", "/api/v1/projects/harbor/attachments?ref=attachments/clip.mp4&ref=attachments/clip.mp4", owner, nil)
	e.expect(400, "GET", "/api/v1/projects/harbor/attachments?ref=attachments/clip.mp4&raw=1", owner, nil)

	e.wantUpload(201, arts+"?filename=clip.mp4", client, strings.NewReader("other bytes"))
	if b := resolve(409, owner, "attachments/clip.mp4"); !strings.Contains(fmt.Sprint(b["error"]), "attachments/<sha256>/clip.mp4") {
		t.Fatalf("ambiguous: %v", b)
	}
}

func TestArtifactPageREST(t *testing.T) {
	const origin = "http://artifacts.localhost:8081"
	e := start(t, t.TempDir(), origin)
	owner := e.bootstrap()
	client := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Plotter", "access": "projects"}).body["token"].(string)
	e.expect(201, "POST", "/api/v1/projects", owner, map[string]string{"slug": "alpha", "name": "Alpha"})
	id := e.wantUpload(201, "/api/v1/projects/alpha/artifacts?filename=a.html", owner, strings.NewReader("<p>hi"))["id"].(string)
	path := "/api/v1/projects/alpha/artifacts/" + id + "/page"
	p := e.expect(200, "GET", path, owner, nil).body
	to := p["url"].(string)
	if p["visibility"] != "private" || !strings.HasPrefix(to, origin+"/d/") || e.redeem(to).Code != 404 {
		t.Fatalf("page %v", p)
	}
	e.expect(200, "GET", path, client, nil)
	reader := e.expect(201, "POST", "/api/v1/clients", owner, map[string]string{"name": "Reader", "access": "read"}).body["token"].(string)
	e.expect(403, "GET", path, reader, nil)
	e.expect(403, "PUT", path, reader, map[string]string{"visibility": "unlisted"})
	e.expect(400, "PUT", path, owner, map[string]string{"visibility": "open"})
	if p := e.expect(200, "PUT", path, owner, map[string]string{"visibility": "unlisted", "title": "Hi"}).body; p["title"] != "Hi" || p["url"] != to {
		t.Fatalf("page %v", p)
	}
	if w := e.redeem(to); w.Code != 200 || w.Body.String() != "<p>hi" {
		t.Fatalf("public page %d %q", w.Code, w.Body)
	}
	if p := e.expect(200, "PUT", "/api/v1/projects/alpha", owner, map[string]string{"slug": "scratch", "name": "Scratch"}).body; p["slug"] != "scratch" {
		t.Fatalf("project %v", p)
	}
	e.expect(403, "PUT", "/api/v1/projects/scratch", client, map[string]string{"slug": "x", "name": "X"})
	e.expect(403, "DELETE", "/api/v1/projects/scratch", client, nil)
	e.expect(204, "DELETE", "/api/v1/projects/scratch", owner, nil)
	e.expect(404, "DELETE", "/api/v1/projects/scratch", owner, nil)
	if w := e.redeem(to); w.Code != 404 {
		t.Fatalf("a deleted project's page: %d", w.Code)
	}
}
