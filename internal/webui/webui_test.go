package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestServesBundle(t *testing.T) {
	h := handler(fstest.MapFS{
		"index.html":      {Data: []byte("<!doctype html><title>Cellar</title>")},
		"assets/app-1.js": {Data: []byte("console.log(1)")},
	})
	res := get(h, "/")
	if res.Code != 200 || !strings.Contains(res.Body.String(), "<title>Cellar</title>") {
		t.Fatalf("index: %d %q", res.Code, res.Body)
	}
	if csp := res.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") ||
		!strings.Contains(csp, "media-src blob:;") {
		t.Fatalf("csp: %q", csp)
	}
	if res.Header().Get("Cache-Control") != "" {
		t.Fatalf("index must not be cached as immutable")
	}
	res = get(h, "/assets/app-1.js")
	if res.Code != 200 || !strings.Contains(res.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset: %d %q", res.Code, res.Header().Get("Cache-Control"))
	}
	for _, path := range []string{"/assets/missing.js", "/evil", "/api/x", "//p/harbor"} {
		if res := get(h, path); res.Code != 404 {
			t.Fatalf("%s: %d", path, res.Code)
		}
	}
	for _, path := range []string{"/p/harbor/documents/x/r2", "/global", "/settings/search", "/artifacts", "/connect"} {
		if res := get(h, path); res.Code != 200 || !strings.Contains(res.Body.String(), "<title>Cellar</title>") {
			t.Fatalf("view address %s: %d", path, res.Code)
		}
	}
}

func TestNoticeWithoutBundle(t *testing.T) {
	h := handler(fstest.MapFS{})
	res := get(h, "/")
	if res.Code != http.StatusServiceUnavailable || !strings.Contains(res.Body.String(), "npm run build") {
		t.Fatalf("notice: %d %q", res.Code, res.Body)
	}
	if res := get(h, "/assets/app.js"); res.Code != 404 {
		t.Fatalf("asset without bundle: %d", res.Code)
	}
}

func TestDiagramFrameIsSandboxed(t *testing.T) {
	h := handler(fstest.MapFS{"index.html": {Data: []byte("x")}, "mermaid.html": {Data: []byte("d")}})
	res := get(h, "/mermaid.html")
	csp := res.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'self'", "sandbox allow-scripts"} {
		if res.Code != 200 || !strings.Contains(csp, want) {
			t.Fatalf("frame %d, csp %q lacks %q", res.Code, csp, want)
		}
	}
	if strings.Contains(csp, "connect-src") || strings.Contains(csp, "allow-same-origin") || res.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("frame headers: %q %q", csp, res.Header().Get("X-Frame-Options"))
	}
	// The app itself keeps its policy.
	if get(h, "/").Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("app must stay unframeable")
	}
}
