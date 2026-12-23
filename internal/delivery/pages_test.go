package delivery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/webui"
)

func (f *fixture) publish(t *testing.T, x core.Artifact, visibility, title string) string {
	t.Helper()
	p := must(f.arts.SetPage(f.ctx, f.owner, f.project.ID, x.ID, core.ArtifactPage{Visibility: visibility, Title: title}))
	return f.d.PageURL(p.Key)
}

func cookies(w *httptest.ResponseRecorder) func(*http.Request) {
	return func(r *http.Request) {
		for _, c := range w.Result().Cookies() {
			if c.MaxAge > 0 {
				r.AddCookie(c)
			}
		}
	}
}

func TestPagesByKind(t *testing.T) {
	f := setup(t, 0)
	for _, c := range []struct{ name, declared, body, mediaType, csp string }{
		{"a.html", "", "<script>1</script>", "text/html; charset=utf-8", "sandbox allow-scripts"},
		{"a.svg", "", "<svg/>", "image/svg+xml", "sandbox; default-src 'none'"},
		{"a.md", "text/markdown", "# <b>Hi</b>", "text/plain; charset=utf-8", "sandbox; default-src 'none'"},
		{"a.html", "text/html", "\x89PNG\r\n\x1a\n", "image/png", "frame-ancestors 'none'"},
		{"a.pdf", "", "%PDF-1.7", "application/pdf", "frame-ancestors 'none'"},
		{"a.html", "text/html", "bin\x00ary", "application/octet-stream", "default-src 'none'"},
	} {
		w := f.do("GET", f.publish(t, f.create(t, c.name, c.declared, c.body), core.PageUnlisted, ""))
		h := w.Result().Header
		if w.Code != 200 || w.Body.String() != c.body || h.Get("Content-Type") != c.mediaType || !strings.HasPrefix(h.Get("Content-Security-Policy"), c.csp) {
			t.Errorf("%s %q: %d %s %q", c.name, c.body, w.Code, h.Get("Content-Type"), h.Get("Content-Security-Policy"))
		}
		if strings.Contains(h.Get("Content-Security-Policy"), "allow-same-origin") || h.Get("X-Robots-Tag") != "noindex" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", c.name, h)
		}
	}
	// Well above the text preview's limit, cut inside a character, and with ranges and downloads.
	big := strings.Repeat("a", sniffBytes-1) + strings.Repeat("ñ", 1<<20)
	to := f.publish(t, f.create(t, "big.html", "", big), core.PageUnlisted, "")
	if w := f.do("GET", to); w.Code != 200 || w.Body.Len() != len(big) || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("big page %d %d %s", w.Code, w.Body.Len(), w.Header().Get("Content-Type"))
	}
	if w := f.do("GET", to, func(r *http.Request) { r.Header.Set("Range", "bytes=0-1") }); w.Code != 206 || w.Body.String() != "aa" {
		t.Fatalf("range %d %q", w.Code, w.Body)
	}
	w := f.do("GET", to+"?download")
	if h := w.Header(); h.Get("Content-Disposition") != "attachment; filename=big.html" || h.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download %v", h)
	}
}

func TestRootAndSignIn(t *testing.T) {
	f := setup(t, 0)
	const app, home = "https://cellar.example/auth/artifacts", "https://cellar.example/artifacts"
	f.d = must(New(f.arts, Config{Origin: origin, Now: f.clock.now, SignInURL: app, HomeURL: home}))
	secret := f.publish(t, f.create(t, "s.html", "", "private"), core.PagePrivate, "Diary")

	if w := f.do("GET", origin+"/"); w.Code != 303 || w.Header().Get("Location") != home {
		t.Fatalf("root %d %v", w.Code, w.Header())
	}
	for _, name := range pageFonts { // served only when the web view was built in
		if w := f.do("GET", origin+"/fonts/"+name+".woff2"); (w.Code == 200) != (webui.Font(name) != nil) {
			t.Fatalf("font %s: %d", name, w.Code)
		}
	}
	if w := f.do("GET", origin+"/fonts/index.html"); w.Code != 404 {
		t.Fatalf("other file as a font: %d", w.Code)
	}
	missing := f.do("GET", origin+"/d/"+strings.Repeat("A", 12))
	private := f.do("GET", secret)
	key := strings.TrimPrefix(secret, origin+"/d/")
	if private.Code != 404 || strings.ReplaceAll(private.Body.String(), key, strings.Repeat("A", 12)) != missing.Body.String() {
		t.Fatalf("a private page differs from none: %d %s", private.Code, private.Body)
	}

	live := true
	check := func(context.Context) (core.Principal, error) {
		if !live {
			return core.Principal{}, core.ErrUnauthenticated
		}
		return f.owner, nil
	}
	start := f.do("GET", origin+"/sign-in?to=/d/"+key)
	to := must(url.Parse(start.Header().Get("Location")))
	state := to.Query().Get("state")
	if start.Code != 303 || !strings.HasPrefix(to.String(), app+"?state=") {
		t.Fatalf("sign-in %d %s", start.Code, to)
	}
	if _, ok := f.d.HandOff(check, "short"); ok {
		t.Fatal("malformed state accepted")
	}
	// Another browser cannot use the code, and trying spends it.
	stolen, _ := f.d.HandOff(check, state)
	for _, m := range [][]func(*http.Request){nil, {cookies(start)}} {
		if w := f.do("GET", stolen, m...); w.Code != 303 || strings.Contains(strings.Join(w.Header().Values("Set-Cookie"), ";"), "cellar_viewer") {
			t.Fatalf("stolen code signed in: %v", w.Header())
		}
	}
	late, _ := f.d.HandOff(check, state)
	f.clock.add(codeTTL)
	if w := f.do("GET", late, cookies(start)); strings.Contains(strings.Join(w.Header().Values("Set-Cookie"), ";"), "cellar_viewer") {
		t.Fatal("expired code signed in")
	}
	back, _ := f.d.HandOff(check, state)
	in := f.do("GET", back, cookies(start))
	if in.Header().Get("Location") != "/d/"+key {
		t.Fatalf("returned to %q", in.Header().Get("Location"))
	}
	for _, c := range in.Result().Cookies() {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
			t.Fatalf("cookie %+v", c)
		}
	}
	if w := f.do("GET", secret, cookies(in)); w.Code != 200 || w.Body.String() != "private" || w.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatalf("owner page %d %v", w.Code, w.Header())
	}
	live = false // signing out of the application ends this too
	if w := f.do("GET", secret, cookies(in)); w.Code != 404 {
		t.Fatalf("after the session ended %d", w.Code)
	}
	live = true
	if w := f.do("GET", secret, cookies(in)); w.Code != 404 {
		t.Fatal("an ended sign-in came back")
	}
	// The return address can only be a page of this origin.
	evil := f.do("GET", origin+"/sign-in?to=//evil.example")
	state = must(url.Parse(evil.Header().Get("Location"))).Query().Get("state")
	back, _ = f.d.HandOff(check, state)
	in = f.do("GET", back, cookies(evil))
	if in.Header().Get("Location") != "/" {
		t.Fatalf("returned to %q", in.Header().Get("Location"))
	}
}
