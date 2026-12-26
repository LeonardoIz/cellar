// Package webauth signs the owner into the web view through OpenID Connect when configured.
// Otherwise the owner can enable username and password sign-in.
//
// Each method is optional and owner-only: the configured username, or one issuer and
// account, map to the owner. A successful login creates a short-lived server-side session
// held in memory and referenced by an opaque host-only cookie. Provider tokens are
// discarded after the ID token is verified. See docs/sign-in.md for the protocol.
package webauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/webui"
)

// Browser routes. They answer with redirects, not JSON.
const (
	LoginPath    = "/auth/oidc/login"
	CallbackPath = "/auth/oidc/callback"
)

const (
	MaxSessions = 32 // concurrent owner sessions; a new one evicts the oldest
	MaxFlows    = 64 // pending logins; a new one evicts the oldest
	httpTimeout = 10 * time.Second

	maxFailures = 10 // wrong passwords accepted per failureWindow, from everyone together
	maxBack     = 4096
)

const failureWindow = time.Minute

// Config is the explicit opt-in. PublicURL alone enables no sign-in method; Username and
// Password enable one, and the OIDC fields, of which Subject and OIDCUsername are
// alternatives, the other.
type Config struct {
	PublicURL string // origin of the web view, such as https://cellar.example.org

	Username string
	Password string

	Issuer       string // compared exactly with the discovery document and the ID token
	ClientID     string
	ClientSecret string
	Subject      string // the provider's sub claim of the owner
	OIDCUsername string // or the owner's preferred_username claim
}

// LoadConfig reads CELLAR_PUBLIC_URL and the CELLAR_USERNAME, CELLAR_PASSWORD and CELLAR_OIDC_*
// variables. It returns nil when none is set, and an error when a method is partial or invalid.
func LoadConfig(getenv func(string) string) (*Config, error) {
	c := &Config{
		PublicURL:    getenv("CELLAR_PUBLIC_URL"),
		Username:     getenv("CELLAR_USERNAME"),
		Issuer:       getenv("CELLAR_OIDC_ISSUER"),
		ClientID:     getenv("CELLAR_OIDC_CLIENT_ID"),
		Subject:      getenv("CELLAR_OIDC_SUBJECT"),
		OIDCUsername: getenv("CELLAR_OIDC_USERNAME"),
	}
	var err error
	if c.Password, err = secret(getenv, "CELLAR_PASSWORD"); err != nil {
		return nil, err
	}
	if c.ClientSecret, err = secret(getenv, "CELLAR_OIDC_CLIENT_SECRET"); err != nil {
		return nil, err
	}
	if *c == (Config{}) {
		return nil, nil
	}
	return c, c.validate()
}

// secret reads name, or the file that name_FILE points to, such as a Docker secret.
func secret(getenv func(string) string, name string) (string, error) {
	v, file := getenv(name), getenv(name+"_FILE")
	switch {
	case file == "":
		return v, nil
	case v != "":
		return "", fmt.Errorf("sign-in: set %s or %s_FILE, not both", name, name)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("sign-in: read %s_FILE: %w", name, err)
	}
	if v = strings.TrimSpace(string(b)); v == "" {
		return "", fmt.Errorf("sign-in: the file named by %s_FILE is empty", name)
	}
	return v, nil
}

func (c *Config) password() bool { return c.Username != "" || c.Password != "" }

func (c *Config) oidc() bool {
	return c.Issuer != "" || c.ClientID != "" || c.ClientSecret != "" || c.Subject != "" || c.OIDCUsername != ""
}

func (c *Config) validate() error {
	if c.PublicURL == "" {
		return errors.New("sign-in: CELLAR_PUBLIC_URL is required to sign in with a password or OIDC")
	}
	u, err := checkURL(c.PublicURL, true)
	if err != nil {
		return fmt.Errorf("CELLAR_PUBLIC_URL: %w", err)
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("CELLAR_PUBLIC_URL must be an origin without a path")
	}
	// As browsers write it in Origin: lowercase, without the scheme's default port.
	host := strings.ToLower(u.Host)
	host = strings.TrimSuffix(host, map[string]string{"https": ":443", "http": ":80"}[u.Scheme])
	c.PublicURL = u.Scheme + "://" + host

	if c.password() {
		if c.Username == "" || c.Password == "" {
			return errors.New("sign-in: set both CELLAR_USERNAME and CELLAR_PASSWORD (or CELLAR_PASSWORD_FILE)")
		}
	}
	if !c.oidc() {
		return nil
	}
	for name, v := range map[string]string{"CELLAR_OIDC_ISSUER": c.Issuer, "CELLAR_OIDC_CLIENT_ID": c.ClientID,
		"CELLAR_OIDC_CLIENT_SECRET": c.ClientSecret} {
		if v == "" {
			return fmt.Errorf("oidc: %s is required when OIDC is configured", name)
		}
	}
	if (c.Subject == "") == (c.OIDCUsername == "") {
		return errors.New("oidc: set exactly one of CELLAR_OIDC_USERNAME and CELLAR_OIDC_SUBJECT to name the owner")
	}
	if _, err := checkURL(c.Issuer, false); err != nil {
		return fmt.Errorf("oidc: CELLAR_OIDC_ISSUER: %w", err)
	}
	return nil
}

// checkURL accepts https, or plain http to a loopback host for local development only.
// Browsers resolve every .localhost name to this host, so localNames admits them for the web view.
func checkURL(raw string, localNames bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, err
	case u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
		return nil, errors.New("must be an absolute URL without credentials, query or fragment")
	case u.Scheme == "https":
		return u, nil
	case u.Scheme == "http" && (isLoopback(u.Hostname()) || localNames && strings.HasSuffix(u.Hostname(), ".localhost")):
		return u, nil
	}
	return nil, errors.New("must use https (plain http is accepted only for a loopback host)")
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type session struct {
	ownerID string
	expires time.Time
}

type flow struct {
	binding  [32]byte // hash of the browser's flow cookie
	nonce    string
	verifier string // PKCE
	back     string // address of the web view to return to
	expires  time.Time
}

// Auth serves the login flow and resolves session cookies. A nil config disables it:
// it then authenticates nothing and its browser routes answer 404.
type Auth struct {
	// Lifetimes, set by New. Change them only before serving.
	SessionTTL time.Duration // absolute; sessions are never extended
	FlowTTL    time.Duration // from login to callback

	cfg           *Config
	svc           *core.Service
	log           *slog.Logger
	client        *http.Client
	secure        bool
	devHTTP       bool // the issuer is a plain-http loopback development issuer
	sessionCookie string
	flowCookie    string

	pmu      sync.Mutex // serializes discovery, so a slow provider never blocks session checks
	provider *oidc.Provider

	mu       sync.Mutex
	sessions map[[32]byte]session // by hash of the cookie value
	flows    map[string]flow      // by state
	failures []time.Time          // recent wrong passwords
}

func New(cfg *Config, svc *core.Service, log *slog.Logger) *Auth {
	a := &Auth{SessionTTL: 8 * time.Hour, FlowTTL: 10 * time.Minute, cfg: cfg, svc: svc, log: log,
		sessions: map[[32]byte]session{}, flows: map[string]flow{}}
	a.client = &http.Client{Timeout: httpTimeout, CheckRedirect: a.checkRedirect}
	if cfg != nil {
		a.secure = strings.HasPrefix(cfg.PublicURL, "https:")
		a.devHTTP = strings.HasPrefix(cfg.Issuer, "http:") // validate admits http only for loopback
	}
	// __Host- makes browsers require Secure, Path=/ and no Domain. Plain-http loopback cannot use it.
	a.sessionCookie, a.flowCookie = "cellar_session", "cellar_oidc"
	if a.secure {
		a.sessionCookie, a.flowCookie = "__Host-cellar_session", "__Host-cellar_oidc"
	}
	return a
}

// Enabled reports whether any sign-in method is configured.
func (a *Auth) Enabled() bool { return a.PasswordEnabled() || a.OIDCEnabled() }

// PasswordEnabled reports whether the password signs in. Once an OIDC provider is configured it
// does not: the provider is the only way in, and a password nobody needs is one less to guess.
func (a *Auth) PasswordEnabled() bool { return a.cfg != nil && a.cfg.password() && !a.cfg.oidc() }

func (a *Auth) OIDCEnabled() bool { return a.cfg != nil && a.cfg.oidc() }

// PublicURL returns the configured origin of the web view, or "".
func (a *Auth) PublicURL() string {
	if a.cfg == nil {
		return ""
	}
	return a.cfg.PublicURL
}

// ErrTooManyFailures refuses password sign-ins for a while after repeated wrong ones.
var ErrTooManyFailures = errors.New("too many failed sign-ins")

// PasswordLogin checks the owner's configured credentials and creates a session. Failures
// are limited for all callers together: behind a proxy the peer address says nothing, and
// there is a single account to guess.
func (a *Auth) PasswordLogin(ctx context.Context, w http.ResponseWriter, username, password string) (time.Time, error) {
	if !a.PasswordEnabled() {
		return time.Time{}, core.ErrNotFound
	}
	now := time.Now()
	a.mu.Lock()
	for len(a.failures) > 0 && now.Sub(a.failures[0]) >= failureWindow {
		a.failures = a.failures[1:]
	}
	if len(a.failures) >= maxFailures {
		a.mu.Unlock()
		return time.Time{}, ErrTooManyFailures
	}
	// Equal-length hashes keep both comparisons constant-time.
	gotUser, wantUser := sha256.Sum256([]byte(username)), sha256.Sum256([]byte(a.cfg.Username))
	gotPass, wantPass := sha256.Sum256([]byte(password)), sha256.Sum256([]byte(a.cfg.Password))
	if subtle.ConstantTimeCompare(gotUser[:], wantUser[:])&subtle.ConstantTimeCompare(gotPass[:], wantPass[:]) != 1 {
		a.failures = append(a.failures, now)
		a.mu.Unlock()
		a.log.Warn("sign-in: wrong username or password")
		return time.Time{}, core.ErrUnauthenticated
	}
	a.mu.Unlock()
	owner, err := a.svc.Owner(ctx)
	if err != nil {
		return time.Time{}, err
	}
	a.log.Info("sign-in: owner signed in with a password")
	return a.newSession(w, owner.ID), nil
}

// newSession stores a session for ownerID and sets its cookie.
func (a *Auth) newSession(w http.ResponseWriter, ownerID string) time.Time {
	value := randomString()
	now := time.Now()
	expires := now.Add(a.SessionTTL)
	a.mu.Lock()
	prune(a.sessions, now, MaxSessions, func(s session) time.Time { return s.expires })
	a.sessions[sha256.Sum256([]byte(value))] = session{ownerID: ownerID, expires: expires}
	a.mu.Unlock()
	// Strict: no cross-site request ever carries the session.
	a.setCookie(w, a.sessionCookie, value, a.SessionTTL, http.SameSiteStrictMode)
	return expires
}

// Close forgets every session and pending login and releases provider connections.
func (a *Auth) Close() {
	a.mu.Lock()
	clear(a.sessions)
	clear(a.flows)
	a.mu.Unlock()
	a.client.CloseIdleConnections()
}

// discover fetches the provider metadata once. A failure is retried at the next login,
// so an outage at startup never prevents local access.
func (a *Auth) discover(ctx context.Context) (*oidc.Provider, error) {
	a.pmu.Lock()
	defer a.pmu.Unlock()
	if a.provider != nil {
		return a.provider, nil
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, a.client), a.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	var m struct {
		JWKS string `json:"jwks_uri"`
	}
	if err := p.Claims(&m); err != nil {
		return nil, err
	}
	e := p.Endpoint()
	urls := []string{e.AuthURL, e.TokenURL, m.JWKS}
	if a.cfg.OIDCUsername != "" && p.UserInfoEndpoint() != "" {
		urls = append(urls, p.UserInfoEndpoint())
	}
	for _, raw := range urls {
		if !a.allowEndpoint(raw) {
			return nil, errUnsafeURL
		}
	}
	a.provider = p
	return p, nil
}

var (
	errUnsafeURL = errors.New("oidc: provider endpoint URL refused")
	errRedirect  = errors.New("oidc: provider redirect refused")
)

// allowEndpoint applies allowURL to a discovered endpoint. Queries are kept; the
// endpoints may live on other hosts than the issuer.
func (a *Auth) allowEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && !strings.Contains(raw, "#") && a.allowURL(u)
}

// allowURL is the policy for every outgoing provider request: https, or plain http to a
// loopback host only when the issuer itself is a loopback development issuer. No credentials.
func (a *Auth) allowURL(u *url.URL) bool {
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && a.devHTTP && isLoopback(u.Hostname())
}

// checkRedirect follows only credential-free GET redirects to allowed URLs. A token request
// carries the client secret, code and verifier, so it is never replayed or moved by a redirect.
func (a *Auth) checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0]
	if len(via) >= 10 || first.Method != http.MethodGet || first.Header.Get("Authorization") != "" || !a.allowURL(req.URL) {
		return errRedirect
	}
	return nil
}

// failure maps an outgoing-request error to a fixed log category. Provider and library
// error text is never logged: it can echo provider payloads.
func failure(err error) string {
	var te *oidc.TokenExpiredError
	switch {
	case errors.Is(err, errUnsafeURL):
		return "unsafe_endpoint"
	case errors.Is(err, errRedirect):
		return "redirect_refused"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return "timeout"
	case errors.As(err, &te):
		return "expired"
	}
	return "unavailable_or_invalid"
}

// oauthErrors are the RFC 6749 token error codes, the only provider strings worth logging.
var oauthErrors = map[string]bool{"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true}

func (a *Auth) oauth(p *oidc.Provider) *oauth2.Config {
	scopes := []string{oidc.ScopeOpenID}
	if a.cfg.OIDCUsername != "" {
		scopes = append(scopes, "profile")
	}
	return &oauth2.Config{ClientID: a.cfg.ClientID, ClientSecret: a.cfg.ClientSecret, Endpoint: p.Endpoint(),
		RedirectURL: a.cfg.PublicURL + CallbackPath, Scopes: scopes}
}

// Login starts an authorization code flow with PKCE (S256), state and nonce.
// back is where the browser returns afterwards. It is always an address of the web view
// itself, so it cannot lead to another site or route.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	if !a.OIDCEnabled() {
		http.NotFound(w, r)
		return
	}
	back := r.URL.Query().Get("back")
	if !viewAddress(back) {
		back = "/"
	}
	p, err := a.discover(r.Context())
	if err != nil {
		a.log.Warn("oidc: provider discovery failed", "reason", failure(err))
		a.finish(w, r, "provider_unavailable", back)
		return
	}
	state, nonce, binding := randomString(), randomString(), randomString()
	verifier := oauth2.GenerateVerifier()
	now := time.Now()
	a.mu.Lock()
	prune(a.flows, now, MaxFlows, func(f flow) time.Time { return f.expires })
	a.flows[state] = flow{binding: sha256.Sum256([]byte(binding)), nonce: nonce, verifier: verifier, back: back, expires: now.Add(a.FlowTTL)}
	a.mu.Unlock()
	// Lax: the provider returns the browser to the callback with a cross-site top-level navigation.
	a.setCookie(w, a.flowCookie, binding, a.FlowTTL, http.SameSiteLaxMode)
	http.Redirect(w, r, a.oauth(p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

// viewAddress accepts a plain path of the web view with an optional fragment.
func viewAddress(s string) bool {
	path, _, _ := strings.Cut(s, "#")
	return len(s) <= maxBack && webui.IsView(path) && !strings.Contains(path, "/.") &&
		!strings.ContainsFunc(s, func(c rune) bool { return c <= ' ' || c == '\\' || c > '~' }) && !strings.ContainsAny(path, "?;")
}

// Callback completes the flow and creates the owner's session.
func (a *Auth) Callback(w http.ResponseWriter, r *http.Request) {
	if !a.OIDCEnabled() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer") // the URL holds the code
	a.setCookie(w, a.flowCookie, "", -1, http.SameSiteLaxMode)
	q := r.URL.Query()
	a.mu.Lock()
	f, found := a.flows[q.Get("state")]
	delete(a.flows, q.Get("state")) // single use, whatever the outcome
	a.mu.Unlock()
	c, err := r.Cookie(a.flowCookie)
	if !found || err != nil || time.Now().After(f.expires) {
		a.finish(w, r, "invalid_request", f.back)
		return
	}
	if h := sha256.Sum256([]byte(c.Value)); subtle.ConstantTimeCompare(h[:], f.binding[:]) != 1 {
		a.finish(w, r, "invalid_request", f.back)
		return
	}
	if q.Get("error") != "" {
		a.finish(w, r, "access_denied", f.back)
		return
	}
	if q.Get("code") == "" {
		a.finish(w, r, "invalid_request", f.back)
		return
	}
	ownerID, reason := a.verify(r.Context(), q.Get("code"), f)
	if reason != "" {
		a.finish(w, r, reason, f.back)
		return
	}
	a.newSession(w, ownerID)
	a.log.Info("oidc: owner signed in")
	http.Redirect(w, r, f.back, http.StatusSeeOther)
}

// verify exchanges the code and checks the ID token. It returns the owner ID or a failure reason.
// Provider tokens never leave this function.
func (a *Auth) verify(ctx context.Context, code string, f flow) (string, string) {
	p, err := a.discover(ctx)
	if err != nil {
		a.log.Warn("oidc: provider discovery failed", "reason", failure(err))
		return "", "provider_unavailable"
	}
	ctx = oidc.ClientContext(ctx, a.client)
	tok, err := a.oauth(p).Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			code := "other"
			if oauthErrors[re.ErrorCode] {
				code = re.ErrorCode
			}
			a.log.Warn("oidc: code exchange refused", "status", re.Response.StatusCode, "error", code)
			return "", "failed"
		}
		a.log.Warn("oidc: token endpoint unavailable", "reason", failure(err))
		return "", "provider_unavailable"
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		a.log.Warn("oidc: token response has no ID token")
		return "", "failed"
	}
	// Checks signature, issuer, audience and expiry.
	id, err := p.Verifier(&oidc.Config{ClientID: a.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		a.log.Warn("oidc: ID token rejected", "reason", failure(err))
		return "", "failed"
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(f.nonce)) != 1 {
		a.log.Warn("oidc: ID token nonce mismatch")
		return "", "failed"
	}
	if id.Issuer != a.cfg.Issuer {
		a.log.Warn("oidc: ID token issuer mismatch")
		return "", "not_owner"
	}
	if a.cfg.Subject != "" && id.Subject != a.cfg.Subject {
		a.log.Warn("oidc: ID token subject is not the configured owner")
		return "", "not_owner"
	}
	if a.cfg.OIDCUsername != "" {
		name, err := username(ctx, p, tok, id)
		if err != nil {
			a.log.Warn("oidc: username unavailable", "reason", failure(err))
			return "", "failed"
		}
		if name != a.cfg.OIDCUsername {
			a.log.Warn("oidc: the signed-in username is not the configured owner")
			return "", "not_owner"
		}
	}
	owner, err := a.svc.Owner(ctx)
	if err != nil {
		a.log.Warn("oidc: owner unavailable", "err", err)
		return "", "no_owner"
	}
	return owner.ID, ""
}

// username returns the preferred_username claim from the ID token or, for providers such as
// Authelia that leave it out, from the userinfo endpoint for the same subject.
func username(ctx context.Context, p *oidc.Provider, tok *oauth2.Token, id *oidc.IDToken) (string, error) {
	var c struct {
		Username string `json:"preferred_username"`
	}
	if err := id.Claims(&c); err != nil || c.Username != "" {
		return c.Username, err
	}
	info, err := p.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil {
		return "", err
	}
	if info.Subject != id.Subject {
		return "", errors.New("oidc: userinfo describes another subject")
	}
	err = info.Claims(&c)
	return c.Username, err
}

// finish ends a browser flow in the web view with a fixed error code.
func (a *Auth) finish(w http.ResponseWriter, r *http.Request, code, back string) {
	path, fragment, _ := strings.Cut(back, "#")
	if path == "" { // the flow is unknown
		path = "/"
	}
	if fragment != "" {
		fragment = "#" + fragment
	}
	http.Redirect(w, r, path+"?oidc_error="+code+fragment, http.StatusSeeOther)
}

// Session returns the owner authenticated by the request's session cookie. ok is false
// when the request has no live session; err reports other failures.
func (a *Auth) Session(ctx context.Context, r *http.Request) (p core.Principal, expires time.Time, ok bool, err error) {
	c, cerr := r.Cookie(a.sessionCookie)
	if !a.Enabled() || cerr != nil {
		return core.Principal{}, time.Time{}, false, nil
	}
	p, expires, err = a.check(ctx, sha256.Sum256([]byte(c.Value)))
	if errors.Is(err, core.ErrUnauthenticated) {
		return core.Principal{}, time.Time{}, false, nil
	}
	return p, expires, err == nil, err
}

// check resolves a session by key, rereading the owner so that a session can never
// outlive the identity it was created for.
func (a *Auth) check(ctx context.Context, key [32]byte) (core.Principal, time.Time, error) {
	a.mu.Lock()
	s, found := a.sessions[key]
	if found && !time.Now().Before(s.expires) {
		delete(a.sessions, key)
		found = false
	}
	a.mu.Unlock()
	if !found {
		return core.Principal{}, time.Time{}, core.ErrUnauthenticated
	}
	owner, err := a.svc.Owner(ctx)
	if errors.Is(err, core.ErrNotFound) || err == nil && owner.ID != s.ownerID {
		return core.Principal{}, time.Time{}, core.ErrUnauthenticated
	}
	return owner, s.expires, err
}

// LiveSession lets a same-origin WebSocket upgrade authenticate with its session cookie.
// The returned function rechecks the session; it is nil without a cookie or origin match.
func (a *Auth) LiveSession(r *http.Request) func(context.Context) (core.Principal, error) {
	if !a.SameOrigin(r) {
		return nil
	}
	return a.Recheck(r)
}

// Recheck returns a function that resolves the request's session again at any later time, so
// that whatever it backs ends with the session. It is nil without a session cookie.
func (a *Auth) Recheck(r *http.Request) func(context.Context) (core.Principal, error) {
	c, err := r.Cookie(a.sessionCookie)
	if !a.Enabled() || err != nil {
		return nil
	}
	key := sha256.Sum256([]byte(c.Value))
	return func(ctx context.Context) (core.Principal, error) {
		p, _, err := a.check(ctx, key)
		return p, err
	}
}

// Logout ends the request's session, if any, and clears its cookie.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(a.sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(c.Value)))
		a.mu.Unlock()
	}
	a.setCookie(w, a.sessionCookie, "", -1, http.SameSiteStrictMode)
}

// SameOrigin reports whether a browser sent r from the configured public origin.
func (a *Auth) SameOrigin(r *http.Request) bool {
	if !a.Enabled() || r.Header.Get("Origin") != a.cfg.PublicURL {
		return false
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "same-origin"
}

func (a *Auth) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration, mode http.SameSite) {
	maxAge := int(ttl / time.Second)
	if ttl < 0 {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: a.secure, SameSite: mode})
}

// prune drops expired entries and, when m is full, the one expiring first.
func prune[K comparable, V any](m map[K]V, now time.Time, max int, expiry func(V) time.Time) {
	var oldest K
	var first time.Time
	for k, v := range m {
		e := expiry(v)
		if !now.Before(e) {
			delete(m, k)
		} else if first.IsZero() || e.Before(first) {
			oldest, first = k, e
		}
	}
	if len(m) >= max {
		delete(m, oldest)
	}
}

func randomString() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails; see crypto/rand
	return base64.RawURLEncoding.EncodeToString(b)
}
