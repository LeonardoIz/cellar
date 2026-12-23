// Package delivery serves artifact revisions on the dedicated artifact origin. The
// application issues short-lived, opaque URL grants for an authenticated principal; the
// artifact handler redeems them. It also serves the artifacts' lasting pages and their
// index, showing the owner every one after a sign-in handed over by the application. Grants
// and sign-ins live in memory only, so a restart ends them all.
package delivery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/core"
)

// Mode is what a grant allows: a download or a sandboxed preview.
type Mode string

const (
	Download Mode = "download"
	Preview  Mode = "preview"
)

const (
	// TTL is the lifetime of every grant.
	TTL = 5 * time.Minute
	// DefaultMaxGrants bounds the grants held in memory when Config.MaxGrants is zero.
	DefaultMaxGrants = 10000
	// MaxPreviewBytes is the largest artifact rendered as a text preview.
	MaxPreviewBytes = 1 << 20

	pathPrefix = "/g/"
	tokenBytes = 32
)

// ErrTooManyGrants means the grant store is full of unexpired grants.
var ErrTooManyGrants = errors.New("too many active artifact grants")

// Config configures the artifact origin.
type Config struct {
	// Origin is the public base URL of the artifact listener, such as
	// https://artifacts.example.com. Plain HTTP is accepted only for loopback and
	// .localhost hosts. It must have no path, query, fragment or credentials.
	Origin string
	// MaxGrants bounds the grants held in memory; zero means DefaultMaxGrants.
	MaxGrants int
	// SignInURL is the application's address that hands its session over; empty offers no sign-in.
	SignInURL string
	// HomeURL is the application's list of artifacts, where this origin's root leads; empty leaves it unknown.
	HomeURL string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Grant is an issued link. URL is a bearer capability: show it only to its principal.
type Grant struct {
	URL       string    `json:"url"`
	Mode      Mode      `json:"mode"`
	Revision  int       `json:"revision"`
	ExpiresAt time.Time `json:"expires_at"`
}

type grant struct {
	actor      core.Principal
	projectID  string
	artifactID string
	revision   int
	mode       Mode
	expires    time.Time
}

// Delivery issues grants and serves them.
type Delivery struct {
	arts   *core.Artifacts
	origin string // scheme://host, validated
	host   string // expected Host header, lowercase
	max    int
	now    func() time.Time

	signInURL string
	homeURL   string

	mu        sync.Mutex
	grants    map[string]grant
	codes     map[string]entry   // sign-ins on their way back from the application
	viewers   map[[32]byte]entry // signed-in browsers, by hash of the cookie value
	lastSweep time.Time
}

// New validates cfg and returns a Delivery serving artifacts from arts.
func New(arts *core.Artifacts, cfg Config) (*Delivery, error) {
	if arts == nil {
		return nil, errors.New("delivery: artifacts service is required")
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("delivery: origin must be scheme://host[:port], got %q", cfg.Origin)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && isLocal(u.Hostname()):
	default:
		return nil, fmt.Errorf("delivery: origin must use https, or http on a loopback or .localhost host")
	}
	if cfg.MaxGrants < 0 {
		return nil, fmt.Errorf("delivery: MaxGrants must not be negative")
	}
	if cfg.MaxGrants == 0 {
		cfg.MaxGrants = DefaultMaxGrants
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	host := strings.ToLower(u.Host)
	return &Delivery{arts: arts, origin: u.Scheme + "://" + host, host: host, max: cfg.MaxGrants,
		now: cfg.Now, signInURL: cfg.SignInURL, homeURL: cfg.HomeURL, grants: map[string]grant{}, codes: map[string]entry{}, viewers: map[[32]byte]entry{}}, nil
}

func isLocal(host string) bool {
	host = strings.ToLower(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Issue authorizes actor for revision rev of an artifact (0 for the current one) and
// returns a link pinned to that exact revision, valid for TTL. Access is checked again on
// every request. Callers must have authenticated actor on the application origin.
func (d *Delivery) Issue(ctx context.Context, actor core.Principal, projectRef, artifactID string, rev int, mode Mode) (Grant, error) {
	if mode != Download && mode != Preview {
		return Grant{}, fmt.Errorf("%w: mode must be %q or %q", core.ErrInvalid, Download, Preview)
	}
	if rev < 0 {
		return Grant{}, fmt.Errorf("%w: revision must be positive", core.ErrInvalid)
	}
	x, err := d.arts.Get(ctx, actor, projectRef, artifactID, rev)
	if err != nil {
		return Grant{}, err
	}
	token := randomToken()

	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if len(d.grants) >= d.max || now.Sub(d.lastSweep) >= TTL {
		d.sweep(now)
	}
	if len(d.grants) >= d.max {
		return Grant{}, ErrTooManyGrants
	}
	g := grant{actor: actor, projectID: x.ProjectID, artifactID: x.ID, revision: x.Revision, mode: mode, expires: now.Add(TTL)}
	d.grants[token] = g
	return Grant{URL: d.origin + pathPrefix + token, Mode: mode, Revision: x.Revision, ExpiresAt: g.expires}, nil
}

// sweep drops expired grants. d.mu must be held.
func (d *Delivery) sweep(now time.Time) {
	for k, g := range d.grants {
		if !now.Before(g.expires) {
			delete(d.grants, k)
		}
	}
	d.lastSweep = now
}

// lookup returns the unexpired grant for token, dropping it if it has expired.
func (d *Delivery) lookup(token string) (grant, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	g, ok := d.grants[token]
	if ok && !d.now().Before(g.expires) {
		delete(d.grants, token)
		return grant{}, false
	}
	return g, ok
}

func (d *Delivery) revoke(token string) {
	d.mu.Lock()
	delete(d.grants, token)
	d.mu.Unlock()
}

// Handler returns the handler for the artifact listener: grant URLs, artifact pages and
// their sign-in. It sends no CORS headers. A grant URL ignores cookies.
func (d *Delivery) Handler() http.Handler { return http.HandlerFunc(d.serve) }

func (d *Delivery) serve(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", csp)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")

	if !strings.EqualFold(r.Host, d.host) {
		fail(w, http.StatusMisdirectedRequest)
		return
	}
	get := r.Method == http.MethodGet || r.Method == http.MethodHead
	key, isPage := strings.CutPrefix(r.URL.Path, pagePrefix)
	switch {
	case r.URL.Path == "/" && get && d.homeURL != "":
		http.Redirect(w, r, d.homeURL, http.StatusSeeOther)
		return
	case strings.HasPrefix(r.URL.Path, "/fonts/") && get:
		d.font(w, r, r.URL.Path[len("/fonts/"):])
		return
	case isPage && get:
		d.page(w, r, key)
		return
	case r.URL.Path == signInPath && r.Method == http.MethodGet:
		d.signIn(w, r)
		return
	case r.URL.Path == returnPath && r.Method == http.MethodGet:
		d.signInReturn(w, r)
		return
	}
	token, ok := strings.CutPrefix(r.URL.Path, pathPrefix)
	if !ok || r.URL.RawPath != "" || r.URL.RawQuery != "" || !validToken(token) {
		fail(w, http.StatusNotFound)
		return
	}
	if !get {
		h.Set("Allow", "GET, HEAD")
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	g, ok := d.lookup(token)
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	// Recheck access: the client may have been revoked or removed from the project.
	x, rc, err := d.arts.Open(r.Context(), g.actor, g.projectID, g.artifactID, g.revision)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrForbidden) || errors.Is(err, core.ErrUnauthenticated) {
		d.revoke(token)
		fail(w, http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	defer rc.Close()

	if g.mode == Download {
		disp := mime.FormatMediaType("attachment", map[string]string{"filename": x.Filename})
		if disp == "" {
			disp = "attachment"
		}
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", disp)
		http.ServeContent(downloadWriter{w}, r, "", time.Time{}, rc)
		return
	}
	preview(w, r, x, rc)
}

// ServeContent removes Cache-Control on errors such as an unsatisfiable range.
type downloadWriter struct{ http.ResponseWriter }

func (w downloadWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store")
	if status >= 400 {
		w.Header().Del("Content-Disposition")
	}
	w.ResponseWriter.WriteHeader(status)
}

func validToken(s string) bool {
	if len(s) != base64.RawURLEncoding.EncodedLen(tokenBytes) {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func fail(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, http.StatusText(status)+"\n")
}

// previewStyle is the only style the preview CSP allows, by hash.
const previewStyle = `body{margin:0;font:14px/1.5 ui-monospace,monospace}header{padding:8px 16px;border-bottom:1px solid #8884}` +
	`pre{margin:0;padding:16px;white-space:pre-wrap;overflow-wrap:anywhere}p{padding:16px}`

var (
	csp = func() string {
		sum := sha256.Sum256([]byte(previewStyle))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox"
	}()
	previewPage = template.Must(template.New("preview").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>{{.Name}}</title>
<style>` + previewStyle + `</style></head>
<body><header>{{.Name}}, revision {{.Revision}}</header>{{if .Notice}}<p>{{.Notice}}</p>{{else}}<pre>{{.Text}}</pre>{{end}}</body></html>
`))
)

// preview renders bounded, valid UTF-8 text escaped in a fixed page. The declared media
// type is ignored: content is inspected, and anything else gets a fixed notice.
func preview(w http.ResponseWriter, r *http.Request, x core.Artifact, rc io.Reader) {
	data := struct {
		Name, Notice, Text string
		Revision           int
	}{Name: x.Filename, Revision: x.Revision}
	status := http.StatusOK
	if x.Size > MaxPreviewBytes {
		status, data.Notice = http.StatusUnsupportedMediaType, "This artifact is too large to preview. Download it instead."
	} else {
		b, err := io.ReadAll(io.LimitReader(rc, MaxPreviewBytes+1))
		if err != nil {
			fail(w, http.StatusInternalServerError)
			return
		}
		if len(b) > MaxPreviewBytes || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
			status, data.Notice = http.StatusUnsupportedMediaType, "This artifact is not text and cannot be previewed. Download it instead."
		} else {
			data.Text = string(b)
		}
	}
	var out bytes.Buffer
	if err := previewPage.Execute(&out, data); err != nil {
		fail(w, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(out.Len()))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(out.Bytes())
	}
}
