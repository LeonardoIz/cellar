package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

const origin = "https://artifacts.example"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fixture struct {
	ctx      context.Context
	svc      *core.Service
	arts     *core.Artifacts
	d        *Delivery
	clock    *clock
	owner, a core.Principal
	project  core.Project
}

func setup(t *testing.T, maxGrants int) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	bs, err := blobs.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{ctx: ctx, svc: core.New(db), clock: &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	token := must(f.svc.BootstrapOwner(ctx, false))
	f.owner = must(f.svc.Authenticate(ctx, token))
	f.a, _ = must2(f.svc.CreateClient(ctx, f.owner, "Client A", core.AccessProjects))
	f.project = must(f.svc.CreateProject(ctx, f.owner, "alpha", "Alpha"))
	f.arts = must(core.NewArtifacts(f.svc, bs, 4<<20))
	f.d = must(New(f.arts, Config{Origin: origin, MaxGrants: maxGrants, Now: f.clock.now}))
	return f
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

func (f *fixture) create(t *testing.T, name, mediaType, body string) core.Artifact {
	t.Helper()
	return must(f.arts.Create(f.ctx, f.owner, f.project.ID, "", core.ArtifactInput{Filename: name, MediaType: mediaType}, strings.NewReader(body)))
}

func (f *fixture) issue(t *testing.T, actor core.Principal, x core.Artifact, mode Mode) Grant {
	t.Helper()
	return must(f.d.Issue(f.ctx, actor, f.project.Slug, x.ID, 0, mode))
}

func (f *fixture) do(method, target string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for _, m := range mutate {
		m(r)
	}
	w := httptest.NewRecorder()
	f.d.Handler().ServeHTTP(w, r)
	return w
}

func checkIsolation(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Result().Header
	for k, v := range map[string]string{
		"Cache-Control":                "no-store",
		"X-Content-Type-Options":       "nosniff",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Resource-Policy": "same-origin",
		"X-Frame-Options":              "DENY",
	} {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	if c := h.Get("Content-Security-Policy"); !strings.HasPrefix(c, "default-src 'none';") || !strings.HasSuffix(c, "; sandbox") {
		t.Errorf("Content-Security-Policy = %q", c)
	}
	for k := range h {
		if strings.HasPrefix(k, "Access-Control-") || k == "Set-Cookie" || k == "Location" || k == "Etag" || k == "Last-Modified" {
			t.Errorf("unexpected header %s: %q", k, h.Values(k))
		}
	}
}

func TestNewValidatesOrigin(t *testing.T) {
	f := setup(t, 0)
	for _, o := range []string{"https://a.example", "https://A.example:8443/", "http://localhost:8081",
		"http://artifacts.localhost:8081", "http://127.0.0.1:9", "http://[::1]:9"} {
		if _, err := New(f.arts, Config{Origin: o}); err != nil {
			t.Errorf("New(%q): %v", o, err)
		}
	}
	for _, o := range []string{"", "a.example", "http://a.example", "ftp://a.example", "https://", "https://u:p@a.example",
		"https://a.example/base", "https://a.example?x=1", "https://a.example/?", "https://a.example#f", "http://10.0.0.1",
		"http://localhost.example"} {
		if _, err := New(f.arts, Config{Origin: o}); err == nil {
			t.Errorf("New(%q) accepted", o)
		}
	}
	if _, err := New(nil, Config{Origin: origin}); err == nil {
		t.Error("New accepted nil artifacts")
	}
	if _, err := New(f.arts, Config{Origin: origin, MaxGrants: -1}); err == nil {
		t.Error("New accepted negative MaxGrants")
	}
}

func TestDownloadServesPinnedRevision(t *testing.T) {
	f := setup(t, 0)
	x := f.create(t, `report "v1" ñ.html`, "text/html", "<script>alert(1)</script>")
	g := f.issue(t, f.a, x, Download)
	if !strings.HasPrefix(g.URL, origin+"/g/") || strings.Contains(g.URL, x.ID) || strings.Contains(g.URL, x.Digest) ||
		g.Revision != 1 || !g.ExpiresAt.Equal(f.clock.now().Add(TTL)) || g.Mode != Download {
		t.Fatalf("grant = %+v", g)
	}
	must(f.arts.Update(f.ctx, f.owner, f.project.ID, x.ID, "", 1, core.ArtifactInput{Filename: "other.bin"}, strings.NewReader("second")))

	w := f.do(http.MethodGet, g.URL, func(r *http.Request) {
		r.Header.Set("Cookie", "session=x")
		r.Header.Set("Authorization", "Bearer cellar_x")
		r.Header.Set("Origin", "https://evil.example")
	})
	checkIsolation(t, w)
	if w.Code != http.StatusOK || w.Body.String() != "<script>alert(1)</script>" {
		t.Fatalf("GET = %d %q", w.Code, w.Body)
	}
	h := w.Result().Header
	if h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("Content-Type = %q", h.Get("Content-Type"))
	}
	if d := h.Get("Content-Disposition"); d != `attachment; filename*=utf-8''report%20%22v1%22%20%C3%B1.html` {
		t.Errorf("Content-Disposition = %q", d)
	}

	head := f.do(http.MethodHead, g.URL)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Result().Header.Get("Content-Length") != "25" {
		t.Errorf("HEAD = %d %q len %q", head.Code, head.Body, head.Result().Header.Get("Content-Length"))
	}
	ranged := f.do(http.MethodGet, g.URL, func(r *http.Request) { r.Header.Set("Range", "bytes=1-6") })
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != "script" {
		t.Errorf("Range = %d %q", ranged.Code, ranged.Body)
	}
	outside := f.do(http.MethodGet, g.URL, func(r *http.Request) { r.Header.Set("Range", "bytes=999-") })
	if outside.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("out-of-bounds range = %d", outside.Code)
	}
	checkIsolation(t, outside)

	// A new grant follows the current revision at issue time.
	g2 := f.issue(t, f.owner, x, Download)
	if w := f.do(http.MethodGet, g2.URL); g2.Revision != 2 || w.Body.String() != "second" ||
		w.Result().Header.Get("Content-Disposition") != `attachment; filename=other.bin` {
		t.Errorf("revision 2 grant = %+v, %q %q", g2, w.Body, w.Result().Header.Get("Content-Disposition"))
	}
}

func TestIssueHistoricalRevision(t *testing.T) {
	f := setup(t, 0)
	x := f.create(t, "a.txt", "", "first")
	must(f.arts.Update(f.ctx, f.owner, f.project.ID, x.ID, "", 1, core.ArtifactInput{Filename: "b.txt"}, strings.NewReader("second")))
	g := must(f.d.Issue(f.ctx, f.a, f.project.Slug, x.ID, 1, Download))
	if w := f.do(http.MethodGet, g.URL); g.Revision != 1 || !g.ExpiresAt.Equal(f.clock.now().Add(TTL)) ||
		w.Body.String() != "first" || w.Result().Header.Get("Content-Disposition") != "attachment; filename=a.txt" {
		t.Fatalf("revision 1 grant = %+v, %d %q", g, w.Code, w.Body)
	}
	for _, rev := range []int{3, -1} {
		if _, err := f.d.Issue(f.ctx, f.a, f.project.ID, x.ID, rev, Download); err == nil {
			t.Errorf("revision %d issued", rev)
		}
	}
	outsider, _ := must2(f.svc.CreateClient(f.ctx, f.owner, "Outsider", core.AccessRead))
	if err := f.svc.RevokeClient(f.ctx, f.owner, outsider.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Issue(f.ctx, outsider, f.project.ID, x.ID, 1, Download); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("historical issue without access: %v", err)
	}
}

func TestGrantExpiresAtExactBoundary(t *testing.T) {
	f := setup(t, 0)
	x := f.create(t, "a.txt", "", "hello")
	g := f.issue(t, f.a, x, Download)
	f.clock.add(TTL - time.Nanosecond)
	if w := f.do(http.MethodGet, g.URL); w.Code != http.StatusOK {
		t.Fatalf("just before expiry = %d", w.Code)
	}
	f.clock.add(time.Nanosecond)
	if w := f.do(http.MethodGet, g.URL); w.Code != http.StatusNotFound {
		t.Fatalf("at expiry = %d", w.Code)
	}
	f.clock.add(-time.Minute) // a clock step back does not revive a dropped grant
	if w := f.do(http.MethodGet, g.URL); w.Code != http.StatusNotFound {
		t.Fatalf("after clock step back = %d", w.Code)
	}
}

func TestAccessIsCheckedAtIssueAndRedemption(t *testing.T) {
	f := setup(t, 0)
	x := f.create(t, "a.txt", "", "hello")
	outsider, _ := must2(f.svc.CreateClient(f.ctx, f.owner, "Outsider", core.AccessRead))
	if err := f.svc.RevokeClient(f.ctx, f.owner, outsider.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Issue(f.ctx, outsider, f.project.ID, x.ID, 0, Download); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("issue without access: %v", err)
	}
	if _, err := f.d.Issue(f.ctx, f.a, f.project.ID, "missing", 0, Download); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("issue for missing artifact: %v", err)
	}
	if _, err := f.d.Issue(f.ctx, f.a, f.project.ID, x.ID, 0, "inline"); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("issue with bad mode: %v", err)
	}

	revoked := f.issue(t, f.a, x, Preview)
	if err := f.svc.RevokeClient(f.ctx, f.owner, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.do(http.MethodGet, revoked.URL); w.Code != http.StatusNotFound {
		t.Fatalf("after client revocation = %d", w.Code)
	}
	token := strings.TrimPrefix(revoked.URL, origin+"/g/")
	if _, ok := f.d.lookup(token); ok {
		t.Error("grant retained after client revocation")
	}
}

func TestHandlerServesNothingElse(t *testing.T) {
	f := setup(t, 0)
	x := f.create(t, "a.txt", "", "hello")
	g := f.issue(t, f.owner, x, Download)
	token := strings.TrimPrefix(g.URL, origin+"/g/")

	for _, p := range []string{"/api/projects", "/mcp", "/auth/login", "/healthz", "/live", "/g/", "/g",
		"/g/" + token + "/", "/g/" + token + "/x", "/g/" + token + "?download=1", "/G/" + token, "//g/" + token,
		"/x/../g/" + token, "/g/" + strings.Repeat("A", len(token)), "/g/" + token[:len(token)-1] + "%" + fmt.Sprintf("%02X", token[len(token)-1]),
		"/" + x.ID, "/blobs/sha256/" + x.Digest} {
		w := f.do(http.MethodGet, origin+p)
		checkIsolation(t, w)
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		w := f.do(m, g.URL, func(r *http.Request) { r.Header.Set("Access-Control-Request-Method", "GET") })
		checkIsolation(t, w)
		if w.Code != http.StatusMethodNotAllowed || w.Result().Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s = %d", m, w.Code)
		}
	}
	for _, host := range []string{"app.example", "artifacts.example:443", "artifacts.example.evil", ""} {
		w := f.do(http.MethodGet, g.URL, func(r *http.Request) { r.Host = host })
		checkIsolation(t, w)
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q = %d", host, w.Code)
		}
	}
	if w := f.do(http.MethodGet, g.URL, func(r *http.Request) { r.Host = "ARTIFACTS.example" }); w.Code != http.StatusOK {
		t.Errorf("Host case-insensitive = %d", w.Code)
	}
}

func TestPreviewEscapesTextAndRefusesOthers(t *testing.T) {
	f := setup(t, 0)
	page := f.create(t, "<b>x<i>.html", "text/html", "<script>alert(1)</script>\n<img src=x onerror=alert(2)> & ñ")
	g := f.issue(t, f.a, page, Preview)
	w := f.do(http.MethodGet, g.URL)
	checkIsolation(t, w)
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Result().Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		strings.Contains(body, "<script>") || strings.Contains(body, "<img") || strings.Contains(body, "<b>") ||
		!strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(body, "&amp; ñ") {
		t.Fatalf("preview = %d %s", w.Code, body)
	}
	// The only inline style is the fixed one, allowed by hash.
	sum := sha256.Sum256([]byte(previewStyle))
	if c := w.Result().Header.Get("Content-Security-Policy"); !strings.Contains(c, "style-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") ||
		!strings.Contains(body, "<style>"+previewStyle+"</style>") || strings.Contains(c, "script-src") {
		t.Errorf("CSP %q does not match the page style", c)
	}
	if head := f.do(http.MethodHead, g.URL); head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD preview = %d %q", head.Code, head.Body)
	}

	for name, content := range map[string]string{
		"binary.txt":  "PNG\x00\x01\x02",
		"latin1.txt":  "caf\xe9",
		"large.txt":   strings.Repeat("a", MaxPreviewBytes+1),
		"exact.txt":   strings.Repeat("b", MaxPreviewBytes),
		"declared.md": "plain text despite a binary claim",
	} {
		mt := "text/plain"
		if name == "declared.md" {
			mt = "image/png"
		}
		x := f.create(t, name, mt, content)
		w := f.do(http.MethodGet, f.issue(t, f.a, x, Preview).URL)
		checkIsolation(t, w)
		want := http.StatusUnsupportedMediaType
		if name == "exact.txt" || name == "declared.md" {
			want = http.StatusOK
		}
		if w.Code != want || w.Result().Header.Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("%s: preview = %d %q", name, w.Code, w.Result().Header.Get("Content-Type"))
		}
		if want != http.StatusOK && (!strings.Contains(w.Body.String(), "Download it instead.") || strings.Contains(w.Body.String(), "<pre>")) {
			t.Errorf("%s: notice missing", name)
		}
	}
}

func TestGrantStorageIsBounded(t *testing.T) {
	f := setup(t, 2)
	x := f.create(t, "a.txt", "", "hello")
	first := f.issue(t, f.a, x, Download)
	f.clock.add(time.Minute)
	f.issue(t, f.a, x, Preview)
	if _, err := f.d.Issue(f.ctx, f.a, f.project.ID, x.ID, 0, Download); !errors.Is(err, ErrTooManyGrants) {
		t.Fatalf("third grant: %v", err)
	}
	f.clock.add(TTL - time.Minute) // only the first grant has expired
	third := f.issue(t, f.a, x, Download)
	if n := len(f.d.grants); n != 2 {
		t.Errorf("grants held = %d", n)
	}
	if w := f.do(http.MethodGet, first.URL); w.Code != http.StatusNotFound {
		t.Errorf("swept grant = %d", w.Code)
	}
	if w := f.do(http.MethodGet, third.URL); w.Code != http.StatusOK {
		t.Errorf("new grant = %d", w.Code)
	}
	// Expired grants are swept periodically even when the store is not full.
	big := setup(t, 0)
	y := big.create(t, "b.txt", "", "x")
	big.issue(t, big.a, y, Download)
	big.clock.add(TTL)
	big.issue(t, big.a, y, Download)
	if n := len(big.d.grants); n != 1 {
		t.Errorf("after periodic sweep grants held = %d", n)
	}
}

func TestConcurrentIssueAndRedeem(t *testing.T) {
	f := setup(t, 0)
	srv := httptest.NewServer(f.d.Handler())
	defer srv.Close()
	local := must(New(f.arts, Config{Origin: srv.URL, Now: f.clock.now}))
	srv.Config.Handler = local.Handler()

	x := f.create(t, "a.txt", "", "pinned")
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mode := Download
			if i%2 == 1 {
				mode = Preview
			}
			g, err := local.Issue(f.ctx, f.a, f.project.ID, x.ID, 0, mode)
			if err != nil {
				errs <- err
				return
			}
			resp, err := srv.Client().Get(g.URL)
			if err != nil {
				errs <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("%s: %d", mode, resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := len(local.grants); n != 32 {
		t.Errorf("grants held = %d", n)
	}
}
