// Package oauthserver is the small OAuth 2.1 authorization server that lets MCP clients
// connect by signing in instead of pasting a token.
//
// It serves public clients only: dynamic registration, the authorization code grant with
// PKCE (S256) and rotating refresh tokens, all for the single resource /mcp. The owner
// approves each application in the web view, whichever way they signed in there. Registration
// is open, so it proves nothing: the owner's decision is the only thing that grants access.
package oauthserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
)

const (
	ResourceMetadataPath = "/.well-known/oauth-protected-resource"
	ServerMetadataPath   = "/.well-known/oauth-authorization-server"
	RegisterPath         = "/oauth/register"
	AuthorizePath        = "/oauth/authorize"
	TokenPath            = "/oauth/token"

	codeTTL          = time.Minute
	maxCodes         = 64
	maxBody          = 64 << 10
	maxRedirects     = 10
	maxRedirectURI   = 512
	maxRegistration  = 4096 // encoded client_id, which travels in URLs
	maxState         = 2048
	challengeLength  = 43 // base64url of a SHA-256
	maxVerifier      = 128
	invalidRequest   = "invalid_request"
	invalidGrant     = "invalid_grant"
	registrationMark = "cellar1."
)

// Server holds issued codes in memory; a restart only voids sign-ins in progress.
type Server struct {
	origin string
	svc    *core.Service
	log    *slog.Logger
	now    func() time.Time

	mu    sync.Mutex
	codes map[[32]byte]code // by hash
}

type code struct {
	owner    core.Principal
	req      Request
	approval core.OAuthApproval
	expires  time.Time
}

// New returns a server for the web view's public origin. Without one it is disabled:
// clients could not be told where to sign in.
func New(origin string, svc *core.Service, log *slog.Logger) *Server {
	return &Server{origin: origin, svc: svc, log: log, now: time.Now, codes: map[[32]byte]code{}}
}

func (s *Server) Enabled() bool { return s.origin != "" }

func (s *Server) resource() string { return s.origin + "/mcp" }

// ResourceMetadataURL is where a 401 from /mcp sends clients, or "" when disabled.
func (s *Server) ResourceMetadataURL() string {
	if !s.Enabled() {
		return ""
	}
	return s.origin + ResourceMetadataPath + "/mcp"
}

// Guard answers 404 while the server is disabled.
func (s *Server) Guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Enabled() {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

// ResourceMetadata serves RFC 9728 metadata.
func (s *Server) ResourceMetadata(w http.ResponseWriter, r *http.Request) {
	public(w, map[string]any{
		"resource": s.resource(), "resource_name": "Cellar",
		"authorization_servers": []string{s.origin}, "bearer_methods_supported": []string{"header"},
	})
}

// ServerMetadata serves RFC 8414 metadata.
func (s *Server) ServerMetadata(w http.ResponseWriter, r *http.Request) {
	public(w, map[string]any{
		"issuer":                                         s.origin,
		"authorization_endpoint":                         s.origin + AuthorizePath,
		"token_endpoint":                                 s.origin + TokenPath,
		"registration_endpoint":                          s.origin + RegisterPath,
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// public writes discovery metadata, which any site may read.
func public(w http.ResponseWriter, v any) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

// registration is everything the server knows about an application. The client_id is the
// registration itself, encoded: anybody may register anything, so there is nothing to
// protect or to store, and strangers cannot fill the database. It is not authenticated and
// is validated again every time it is read.
type registration struct {
	Name      string   `json:"n"`
	Redirects []string `json:"r"`
}

func (r registration) validate() error {
	if err := core.ValidateName(r.Name); err != nil {
		return err
	}
	if len(r.Redirects) == 0 || len(r.Redirects) > maxRedirects {
		return fmt.Errorf("register 1 to %d redirect URIs", maxRedirects)
	}
	for _, u := range r.Redirects {
		if err := checkRedirect(u); err != nil {
			return err
		}
	}
	return nil
}

func (r registration) id() string {
	b, _ := json.Marshal(r) // strings only: cannot fail
	return registrationMark + base64.RawURLEncoding.EncodeToString(b)
}

func parseClientID(id string) (registration, error) {
	var r registration
	enc, ok := strings.CutPrefix(id, registrationMark)
	if !ok || len(id) > maxRegistration {
		return r, errors.New("unknown client_id: register the client again")
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err == nil {
		err = r.validate()
	}
	if err != nil {
		return r, errors.New("invalid client_id: register the client again")
	}
	return r, nil
}

// browserSchemes run or show something in the browser itself instead of opening an application.
var browserSchemes = []string{"javascript", "data", "vbscript", "file", "blob", "about", "view-source", "filesystem", "ws", "wss", "ftp"}

// checkRedirect accepts https, http to this machine, and an application's own scheme.
func checkRedirect(raw string) error {
	bad := fmt.Errorf("redirect URI refused: use https, http on a loopback host or the application's own scheme")
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxRedirectURI || u.Scheme == "" || u.Opaque != "" || u.User != nil || strings.Contains(raw, "#") {
		return bad
	}
	for _, c := range raw {
		if c <= 0x20 || c >= 0x7f || c == '\\' {
			return bad
		}
	}
	switch {
	case u.Scheme == "https" && u.Host != "", u.Scheme == "http" && loopback(u):
		return nil
	case u.Scheme == "http" || u.Scheme == "https" || slices.Contains(browserSchemes, u.Scheme):
		return bad
	}
	return nil
}

func loopback(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}

// allows matches exactly, except that a native application may listen on any loopback port
// (RFC 8252, section 7.3).
func (r registration) allows(raw string) bool {
	if checkRedirect(raw) != nil {
		return false
	}
	u, _ := url.Parse(raw)
	return slices.ContainsFunc(r.Redirects, func(known string) bool {
		if known == raw {
			return true
		}
		k, err := url.Parse(known)
		return err == nil && k.Scheme == "http" && u.Scheme == "http" && k.Hostname() == u.Hostname() &&
			k.EscapedPath() == u.EscapedPath() && k.RawQuery == u.RawQuery
	})
}

// Register implements RFC 7591 for public clients.
func (s *Server) Register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if dec.Decode(&in) != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "the body must be a JSON object")
		return
	}
	reg := registration{Name: strings.TrimSpace(in.Name), Redirects: in.Redirects}
	if reg.Name == "" {
		reg.Name = "MCP client"
	}
	if err := reg.validate(); err != nil {
		kind := "invalid_redirect_uri"
		if errors.Is(err, core.ErrInvalid) {
			kind = "invalid_client_metadata"
		}
		writeError(w, http.StatusBadRequest, kind, err.Error())
		return
	}
	id := reg.id()
	if len(id) > maxRegistration {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration is too long")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_id_issued_at": s.now().Unix(), "client_name": reg.Name, "redirect_uris": reg.Redirects,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// Request is a valid authorization request.
type Request struct {
	ClientID, ClientName string
	RedirectURI, State   string
	challenge            string
}

// Parse validates the parameters of an authorization request. Its errors are for the
// person at the browser: they never go to the redirect URI, because with open registration
// that would let anyone turn this origin into a redirector.
func (s *Server) Parse(q url.Values) (Request, error) {
	for name, v := range q {
		if len(v) > 1 && name != "resource" {
			return Request{}, fmt.Errorf("%s is repeated", name)
		}
	}
	reg, err := parseClientID(q.Get("client_id"))
	if err != nil {
		return Request{}, err
	}
	req := Request{ClientID: q.Get("client_id"), ClientName: reg.Name, RedirectURI: q.Get("redirect_uri"),
		State: q.Get("state"), challenge: q.Get("code_challenge")}
	if req.RedirectURI == "" && len(reg.Redirects) == 1 {
		req.RedirectURI = reg.Redirects[0]
	}
	switch {
	case !reg.allows(req.RedirectURI):
		return Request{}, errors.New("redirect_uri is not registered for this client")
	case q.Get("response_type") != "code":
		return Request{}, errors.New("response_type must be code")
	case q.Get("code_challenge_method") != "S256" || len(req.challenge) != challengeLength:
		return Request{}, errors.New("PKCE with code_challenge_method S256 is required")
	case len(req.State) > maxState:
		return Request{}, errors.New("state is too long")
	case !s.targets(q["resource"]):
		return Request{}, fmt.Errorf("resource must be %s", s.resource())
	}
	return req, nil
}

// targets accepts the resource indicators (RFC 8707) that name /mcp, or none.
func (s *Server) targets(resources []string) bool {
	return !slices.ContainsFunc(resources, func(r string) bool {
		return !strings.EqualFold(strings.TrimSuffix(r, "/"), s.resource())
	})
}

// Authorize sends the browser to the web view, where the owner signs in and decides. The
// request travels in the fragment and is validated again there, so nothing is kept for
// strangers.
func (s *Server) Authorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	if _, err := s.Parse(r.URL.Query()); err != nil {
		http.Error(w, "This application's sign-in request is not valid: "+err.Error()+".", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/connect#"+r.URL.Query().Encode(), http.StatusSeeOther)
}

// Approve issues a single-use code and returns the URL that hands it to the application.
func (s *Server) Approve(ctx context.Context, owner core.Principal, req Request, a core.OAuthApproval) (string, error) {
	a, err := s.svc.CheckOAuthApproval(ctx, owner, a)
	if err != nil {
		return "", err
	}
	b := make([]byte, 32)
	rand.Read(b) // never fails; see crypto/rand
	value := base64.RawURLEncoding.EncodeToString(b)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range s.codes {
		if !now.Before(c.expires) {
			delete(s.codes, k)
		}
	}
	if len(s.codes) >= maxCodes { // only the owner issues codes
		return "", fmt.Errorf("%w: too many sign-ins in progress, retry in a minute", core.ErrConflict)
	}
	s.codes[sha256.Sum256([]byte(value))] = code{owner: owner, req: req, approval: a, expires: now.Add(codeTTL)}
	return s.answer(req, "code", value), nil
}

// Deny returns the URL that tells the application the owner refused.
func (s *Server) Deny(req Request) string { return s.answer(req, "error", "access_denied") }

func (s *Server) answer(req Request, key, value string) string {
	u, _ := url.Parse(req.RedirectURI) // validated by Parse
	q := u.Query()
	q.Set(key, value)
	q.Set("iss", s.origin) // RFC 9207
	if req.State != "" {
		q.Set("state", req.State)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Token exchanges a code or a refresh token.
func (s *Server) Token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, invalidRequest, "the body must be form encoded")
		return
	}
	f := r.PostForm // never the URL, which ends up in logs
	if !s.targets(f["resource"]) {
		writeError(w, http.StatusBadRequest, "invalid_target", "resource must be "+s.resource())
		return
	}
	var tokens core.OAuthTokens
	var err error
	switch f.Get("grant_type") {
	case "authorization_code":
		c, ok := s.redeem(f)
		if !ok {
			writeError(w, http.StatusBadRequest, invalidGrant, "the code is invalid, expired or already used")
			return
		}
		tokens, err = s.svc.ConnectOAuth(r.Context(), c.owner, c.req.ClientID, c.approval)
	case "refresh_token":
		tokens, err = s.svc.RefreshOAuth(r.Context(), f.Get("client_id"), f.Get("refresh_token"))
	default:
		writeError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	switch {
	case errors.Is(err, core.ErrUnauthenticated), errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrConflict):
		writeError(w, http.StatusBadRequest, invalidGrant, "the grant is no longer valid: sign in again")
		return
	case err != nil:
		s.log.Error("oauth: token request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": tokens.Access, "token_type": "Bearer",
		"expires_in": int(core.OAuthAccessTTL / time.Second), "refresh_token": tokens.Refresh})
}

// redeem consumes a code, whatever the outcome, and checks it against its request.
func (s *Server) redeem(f url.Values) (code, bool) {
	key := sha256.Sum256([]byte(f.Get("code")))
	s.mu.Lock()
	c, found := s.codes[key]
	delete(s.codes, key)
	s.mu.Unlock()
	verifier := f.Get("code_verifier")
	if !found || !s.now().Before(c.expires) || len(verifier) < challengeLength || len(verifier) > maxVerifier ||
		f.Get("client_id") != c.req.ClientID || f.Has("redirect_uri") && f.Get("redirect_uri") != c.req.RedirectURI {
		return code{}, false
	}
	sum := sha256.Sum256([]byte(verifier))
	return c, subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(c.req.challenge)) == 1
}
