package delivery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/webui"
)

const (
	pagePrefix = "/d/"
	signInPath = "/sign-in"
	returnPath = "/sign-in/return"

	signInTTL  = 10 * time.Minute // to finish signing in on the application origin
	codeTTL    = time.Minute      // from there back to this origin
	viewerTTL  = 8 * time.Hour    // at most; the owner's session decides
	maxViewers = 32
	sniffBytes = 64 << 10
)

// Recheck resolves the owner's application session again, failing once it has ended.
type Recheck = func(context.Context) (core.Principal, error)

// entry is a pending code or a signed-in browser, both backed by an application session.
type entry struct {
	check   Recheck
	state   string // codes only: the sign-in attempt it answers
	expires time.Time
}

// PageURL is the lasting address of an artifact, named by its page's key.
func (d *Delivery) PageURL(key string) string { return d.origin + pagePrefix + key }

func validKey(s string) bool {
	return len(s) == 12 && !strings.ContainsFunc(s, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
	})
}

func randomToken() string {
	b := make([]byte, tokenBytes)
	rand.Read(b) // never fails; panics on a broken system source
	return base64.RawURLEncoding.EncodeToString(b)
}

// HandOff returns the address that signs the browser in on the artifact origin with the
// session behind check. The code in it works once, within a minute, and only in the browser
// that started the attempt named state. ok is false for a malformed state.
func (d *Delivery) HandOff(check Recheck, state string) (to string, ok bool) {
	if !validToken(state) {
		return "", false
	}
	code := randomToken()
	d.mu.Lock()
	put(d.codes, code, entry{check: check, state: state, expires: d.now().Add(codeTTL)}, d.now())
	d.mu.Unlock()
	return d.origin + returnPath + "?" + url.Values{"code": {code}, "state": {state}}.Encode(), true
}

// put stores e, dropping expired entries and, when m is full, the one expiring first.
func put[K comparable](m map[K]entry, key K, e entry, now time.Time) {
	var oldest K
	var first time.Time
	for k, v := range m {
		if !now.Before(v.expires) {
			delete(m, k)
		} else if first.IsZero() || v.expires.Before(first) {
			oldest, first = k, v.expires
		}
	}
	if len(m) >= maxViewers {
		delete(m, oldest)
	}
	m[key] = e
}

func (d *Delivery) cookie(name string) string {
	if strings.HasPrefix(d.origin, "https:") {
		return "__Host-" + name
	}
	return name
}

func (d *Delivery) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	age := int(ttl / time.Second)
	if ttl <= 0 {
		age = -1
	}
	// Lax: the browser arrives from the application, which may be another site. Artifacts run
	// in an opaque origin, so nothing they request carries the cookie.
	http.SetCookie(w, &http.Cookie{Name: d.cookie(name), Value: value, Path: "/", MaxAge: age,
		HttpOnly: true, Secure: strings.HasPrefix(d.origin, "https:"), SameSite: http.SameSiteLaxMode})
}

// viewer returns the owner behind the request's cookie, or the zero Principal.
func (d *Delivery) viewer(r *http.Request) (core.Principal, error) {
	c, err := r.Cookie(d.cookie("cellar_viewer"))
	if err != nil {
		return core.Principal{}, nil
	}
	key := sha256.Sum256([]byte(c.Value))
	d.mu.Lock()
	e, ok := d.viewers[key]
	d.mu.Unlock()
	if !ok || !d.now().Before(e.expires) {
		return core.Principal{}, nil
	}
	p, err := e.check(r.Context())
	if errors.Is(err, core.ErrUnauthenticated) {
		d.mu.Lock()
		delete(d.viewers, key)
		d.mu.Unlock()
		return core.Principal{}, nil
	}
	return p, err
}

func (d *Delivery) signIn(w http.ResponseWriter, r *http.Request) {
	if d.signInURL == "" {
		fail(w, http.StatusNotFound)
		return
	}
	// The cookie also remembers the page to return to, which can only be one of this origin.
	state, key := randomToken(), strings.TrimPrefix(r.URL.Query().Get("to"), pagePrefix)
	if !validKey(key) {
		key = ""
	}
	d.setCookie(w, "cellar_sign_in", state+"."+key, signInTTL)
	http.Redirect(w, r, d.signInURL+"?state="+state, http.StatusSeeOther)
}

// signInReturn redeems a code. Whatever the outcome, the browser ends on the page it came
// from or the application's list of artifacts.
func (d *Delivery) signInReturn(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d.mu.Lock()
	e, ok := d.codes[q.Get("code")]
	delete(d.codes, q.Get("code"))
	d.mu.Unlock()
	c, err := r.Cookie(d.cookie("cellar_sign_in"))
	d.setCookie(w, "cellar_sign_in", "", 0)
	to, state := "/", ""
	if err == nil {
		var key string
		if state, key, _ = strings.Cut(c.Value, "."); validKey(key) {
			to = pagePrefix + key
		}
	}
	if ok && err == nil && d.now().Before(e.expires) && e.state == q.Get("state") &&
		subtle.ConstantTimeCompare([]byte(state), []byte(e.state)) == 1 {
		value := randomToken()
		d.mu.Lock()
		put(d.viewers, sha256.Sum256([]byte(value)), entry{check: e.check, expires: d.now().Add(viewerTTL)}, d.now())
		d.mu.Unlock()
		d.setCookie(w, "cellar_viewer", value, viewerTTL)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// HTML runs its own scripts, but in an opaque origin: it cannot read this origin's pages,
// cookies or storage. It may load anything over https, as a self-contained page expects.
const htmlCSP = "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-forms allow-modals allow-downloads; " +
	"default-src 'none'; script-src 'unsafe-inline' 'unsafe-eval' https: blob:; style-src 'unsafe-inline' https:; " +
	"img-src https: data: blob:; media-src https: data: blob:; font-src https: data:; connect-src https: data: blob:; " +
	"worker-src blob:; frame-src https:; form-action https:; frame-ancestors 'none'; base-uri https:"

const staticCSP = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'"

// pageType decides how a browser shows content, from its first bytes. The name and declared
// type only choose between the kinds of text; everything unknown is a download.
func pageType(x core.Artifact, head []byte, whole bool) (mediaType, policy string) {
	const inert = "frame-ancestors 'none'" // the verified type runs nothing; a sandbox would stop the PDF viewer and seeking
	if bytes.HasPrefix(head, []byte("%PDF-")) {
		return "application/pdf", inert
	}
	switch t := http.DetectContentType(head); t {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "audio/mpeg", "audio/wave", "application/ogg", "video/mp4", "video/webm":
		return t, inert
	}
	if !whole { // the cut may split a character
		for i := 0; i < utf8.UTFMax && !utf8.Valid(head); i++ {
			head = head[:len(head)-1]
		}
	}
	if !utf8.Valid(head) || bytes.IndexByte(head, 0) >= 0 {
		return "", ""
	}
	declared, _, _ := mime.ParseMediaType(x.DeclaredMediaType)
	switch ext := strings.ToLower(path.Ext(x.Filename)); {
	case ext == ".html" || ext == ".htm" || declared == "text/html":
		return "text/html; charset=utf-8", htmlCSP
	case ext == ".svg" || declared == "image/svg+xml":
		return "image/svg+xml", staticCSP
	}
	return "text/plain; charset=utf-8", staticCSP
}

// page serves an artifact at its lasting address, or as a file with ?download.
func (d *Delivery) page(w http.ResponseWriter, r *http.Request, key string) {
	viewer, err := d.viewer(r)
	if err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	e, rc, err := d.arts.OpenPage(r.Context(), viewer, key)
	if errors.Is(err, core.ErrNotFound) {
		// The same answer for a private artifact and for none, so it reveals nothing.
		back := ""
		if d.signInURL != "" && !viewer.IsOwner() && validKey(key) {
			back = signInPath + "?to=" + pagePrefix + key
		}
		render(w, r, http.StatusNotFound, missingPage, back)
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	defer rc.Close()
	h := w.Header()
	h.Set("X-Robots-Tag", "noindex")
	if e.Page.Visibility != core.PagePrivate {
		h.Set("Cross-Origin-Resource-Policy", "cross-origin") // anyone may read it, so other pages may show it
	}
	head := make([]byte, sniffBytes)
	n, err := io.ReadFull(rc, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		fail(w, http.StatusInternalServerError)
		return
	}
	if _, err := rc.Seek(0, io.SeekStart); err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	mediaType, policy := pageType(e.Artifact, head[:n], err != nil)
	disposition := "inline"
	if mediaType == "" || r.URL.Query().Has("download") {
		mediaType, disposition = "application/octet-stream", "attachment"
	} else {
		h.Set("Content-Security-Policy", policy)
	}
	if v := mime.FormatMediaType(disposition, map[string]string{"filename": e.Artifact.Filename}); v != "" {
		disposition = v
	}
	h.Set("Content-Type", mediaType)
	h.Set("Content-Disposition", disposition)
	http.ServeContent(downloadWriter{w}, r, "", time.Time{}, rc)
}

func render(w http.ResponseWriter, r *http.Request, status int, t *template.Template, data any) {
	var out bytes.Buffer
	if err := t.Execute(&out, data); err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", pageCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(out.Bytes())
	}
}

// pageFonts are the web view's own typefaces, which missingPage loads from this origin.
var pageFonts = []string{"geist-latin-wght-normal", "lora-latin-wght-normal"}

func (d *Delivery) font(w http.ResponseWriter, r *http.Request, file string) {
	name, ok := strings.CutSuffix(file, ".woff2")
	var body []byte
	if ok && slices.Contains(pageFonts, name) {
		body = webui.Font(name)
	}
	if body == nil { // unknown, or a server built without the web view: the pages fall back to system fonts
		fail(w, http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("Content-Type", "font/woff2")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// pageStyle repeats the parts of the web view's stylesheet (web/src/styles.css) this page uses:
// its tokens, header and titles. Keep them alike.
const pageStyle = `@font-face{font-family:Geist;font-display:swap;font-weight:100 900;src:url(/fonts/geist-latin-wght-normal.woff2) format("woff2")}
@font-face{font-family:Lora;font-display:swap;font-weight:400 700;src:url(/fonts/lora-latin-wght-normal.woff2) format("woff2")}
:root{--bg:#f4efe6;--text:#211a14;--muted:#6a5e52;--border:#dacfbf;--accent:#2f5f47;--accent-text:#fbf8f2;--ring:rgb(47 95 71/.24);--sans:Geist,ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;--serif:Lora,Georgia,"Times New Roman",serif;color-scheme:light}
@media(prefers-color-scheme:dark){:root{--bg:#14100d;--text:#efe8dd;--muted:#b0a496;--border:#3a3129;--accent:#9ac7a9;--accent-text:#14100d;--ring:rgb(154 199 169/.28);color-scheme:dark}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font:15px/1.55 var(--sans);-webkit-font-smoothing:antialiased;-webkit-text-size-adjust:100%}
.wrap{width:100%;max-width:1032px;margin-inline:auto;padding-inline:1rem}
.bar{border-bottom:1px solid var(--border)}
.bar .wrap{display:flex;align-items:center;height:3.5rem}
.brand{display:inline-flex;align-items:center;gap:.5rem;font:500 20px var(--serif);letter-spacing:-.02em}
.logo{flex:none;width:24px;height:24px}
.narrow{max-width:360px;margin-inline:auto;padding-top:12vh}
h1{margin:0 0 .75rem;font:450 2.1rem/1.2 var(--serif);letter-spacing:-.02em}
p{margin:0 0 1.25rem;color:var(--muted)}
.button{display:flex;justify-content:center;padding:.45rem .95rem;border-radius:6px;background:var(--accent);color:var(--accent-text);font-size:14px;font-weight:500;text-decoration:none}
.button:focus-visible{outline:none;box-shadow:0 0 0 3px var(--ring)}`

var (
	pageCSP = func() string {
		sum := sha256.Sum256([]byte(pageStyle))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	}()
	missingPage = template.Must(template.New("missing").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Not available - Cellar</title>
<style>` + pageStyle + `</style></head>
<body><header class="bar"><div class="wrap"><span class="brand"><svg class="logo" aria-hidden="true" viewBox="0 0 24 24"><rect width="24" height="24" rx="6" fill="var(--accent)"/><path d="M9.5 6.1a2.4 2.4 0 1 0 0 3.6" fill="none" stroke="var(--accent-text)" stroke-width="2" stroke-linecap="round"/><path d="M12.7 7.9a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0M4.5 16.1a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0M12.7 16.1a3.4 3.4 0 1 0 6.8 0a3.4 3.4 0 1 0-6.8 0" fill="var(--accent-text)"/></svg>Cellar</span></div></header>
<main class="wrap"><div class="narrow"><h1>Not available</h1><p>This artifact does not exist, or it is private.</p>{{with .}}<a class="button" href="{{.}}">Sign in to open it</a>{{end}}</div></main></body></html>
`))
)
