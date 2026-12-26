// Package httpapi exposes the core services as JSON over HTTP under /api/v1.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/LeonardoIz/cellar/internal/artifactops"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/delivery"
	"github.com/LeonardoIz/cellar/internal/download"
	"github.com/LeonardoIz/cellar/internal/live"
	"github.com/LeonardoIz/cellar/internal/mcpserver"
	"github.com/LeonardoIz/cellar/internal/oauthserver"
	"github.com/LeonardoIz/cellar/internal/semantic"
	"github.com/LeonardoIz/cellar/internal/store"
	"github.com/LeonardoIz/cellar/internal/webauth"
	"github.com/LeonardoIz/cellar/internal/webui"
)

const maxBodyBytes = 1 << 20

// ArtifactSignInPath hands the owner's session over to the artifact origin.
const ArtifactSignInPath = "/auth/artifacts"

type api struct {
	svc  *core.Service
	arts *core.Artifacts
	// grants issues artifact links for the separate artifact origin; nil when it is disabled.
	grants  *delivery.Delivery
	uploads *artifactops.Uploads
	db      *store.DB
	signIn  *webauth.Auth
	oauth   *oauthserver.Server
	sem     *semantic.Manager
	log     *slog.Logger
}

// Handler returns the application router. arts stores artifact uploads and their
// metadata; the application router never serves raw artifact bytes, only the owner's
// size-bounded, base64 JSON preview content. grants, if not nil,
// issues links to the separate artifact origin. hub serves the owner's live updates and
// signIn the optional owner sign-in, which may be disabled; its public
// URL also lets MCP clients connect through OAuth. sem manages the
// optional semantic search; with an empty catalog the server stays offline.
func Handler(svc *core.Service, arts *core.Artifacts, grants *delivery.Delivery, db *store.DB, hub *live.Hub, signIn *webauth.Auth, sem *semantic.Manager, log *slog.Logger) http.Handler {
	a := &api{svc: svc, arts: arts, grants: grants, uploads: artifactops.NewUploads(arts, grants, signIn.PublicURL()), db: db, signIn: signIn, oauth: oauthserver.New(signIn.PublicURL(), svc, log), sem: sem, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", a.health)

	mux.HandleFunc("GET /api/v1/auth", a.authStatus)
	mux.HandleFunc("POST /api/v1/auth/logout", a.logout)
	mux.HandleFunc("POST /api/v1/auth/login", a.login)
	mux.HandleFunc("GET /auth/oidc/login", signIn.Login) // browser redirects, outside the REST contract
	mux.HandleFunc("GET /auth/oidc/callback", signIn.Callback)
	mux.HandleFunc("GET "+ArtifactSignInPath, a.artifactSignIn)

	// OAuth for MCP clients: discovery and protocol endpoints with their own error format,
	// and the owner's side of a sign-in.
	mux.HandleFunc("GET "+oauthserver.ResourceMetadataPath, a.oauth.Guard(a.oauth.ResourceMetadata))
	mux.HandleFunc("GET "+oauthserver.ResourceMetadataPath+"/mcp", a.oauth.Guard(a.oauth.ResourceMetadata))
	mux.HandleFunc("GET "+oauthserver.ServerMetadataPath, a.oauth.Guard(a.oauth.ServerMetadata))
	mux.HandleFunc("POST "+oauthserver.RegisterPath, a.oauth.Guard(a.oauth.Register))
	mux.HandleFunc("GET "+oauthserver.AuthorizePath, a.oauth.Guard(a.oauth.Authorize))
	mux.HandleFunc("POST "+oauthserver.TokenPath, a.oauth.Guard(a.oauth.Token))
	mux.HandleFunc("GET /api/v1/oauth/request", a.auth(a.oauthRequest))
	mux.HandleFunc("POST /api/v1/oauth/decision", a.auth(a.oauthDecision))

	mux.HandleFunc("GET /api/v1/me", a.auth(a.me))
	mux.HandleFunc("PUT /api/v1/me/preferences", a.auth(a.setPreferences))
	mux.HandleFunc("GET /api/v1/download", a.auth(a.download))
	mux.Handle("GET /api/v1/live", hub) // authenticates with its first message, not a header
	mux.HandleFunc("GET /api/v1/clients", a.auth(a.listClients))
	mux.HandleFunc("POST /api/v1/clients", a.auth(a.createClient))
	mux.HandleFunc("PUT /api/v1/clients/{id}/access", a.auth(a.setClientAccess))
	mux.HandleFunc("DELETE /api/v1/clients/{id}", a.auth(a.revokeClient))
	mux.HandleFunc("GET /api/v1/overview", a.auth(a.overview))
	mux.HandleFunc("GET /api/v1/projects", a.auth(a.listProjects))
	mux.HandleFunc("POST /api/v1/projects", a.auth(a.createProject))
	mux.HandleFunc("GET /api/v1/projects/{project}", a.auth(a.getProject))
	mux.HandleFunc("PUT /api/v1/projects/{project}", a.auth(a.updateProject))
	mux.HandleFunc("DELETE /api/v1/projects/{project}", a.auth(a.deleteProject))
	mux.HandleFunc("GET /api/v1/projects/{project}/history", a.auth(a.history))
	mux.HandleFunc("GET /api/v1/trash", a.auth(a.listTrash))
	mux.HandleFunc("POST /api/v1/trash/{id}/restore", a.auth(a.restoreTrash))
	mux.HandleFunc("DELETE /api/v1/trash/{id}", a.auth(a.purgeTrash))
	mux.HandleFunc("GET /api/v1/log", a.auth(a.changeLog))
	mux.HandleFunc("POST /api/v1/log/{id}/revert", a.auth(a.revertChange))
	mux.HandleFunc("GET /api/v1/projects/{project}/history/artifacts", a.auth(a.artifactHistory))
	mux.HandleFunc("GET /api/v1/projects/{project}/search", a.auth(a.search))
	mux.HandleFunc("GET /api/v1/search", a.auth(a.searchAll))
	mux.HandleFunc("GET /api/v1/projects/{project}/context", a.auth(a.context))
	mux.HandleFunc("GET /api/v1/semantic", a.auth(a.semanticStatus))
	mux.HandleFunc("PUT /api/v1/semantic", a.auth(a.activateSemantic))
	mux.HandleFunc("DELETE /api/v1/semantic", a.auth(a.disableSemantic))
	mux.HandleFunc("POST /api/v1/semantic/test", a.auth(a.testSemantic))
	mux.HandleFunc("PUT /api/v1/semantic/profiles/{name}", a.auth(a.saveSemanticProfile))
	mux.HandleFunc("DELETE /api/v1/semantic/profiles/{name}", a.auth(a.deleteSemanticProfile))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects", a.auth(a.listObjects))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects", a.auth(a.createObject))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects/{object}", a.auth(a.getObject))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects/{object}/section", a.auth(a.readSection))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects/{object}/revisions", a.auth(a.listRevisions))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects/{object}/citations", a.auth(a.listCitations))
	mux.HandleFunc("GET /api/v1/projects/{project}/citations/outdated", a.auth(a.listOutdatedCitations))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects/{object}/revisions", a.auth(a.updateObject))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects/{object}/undo", a.auth(a.undoObject))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects/{object}/restore", a.auth(a.restoreRevision))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects/{object}/delete", a.auth(a.deleteObject))
	mux.HandleFunc("POST /api/v1/projects/{project}/canvases", a.auth(a.createCanvas))
	mux.HandleFunc("GET /api/v1/projects/{project}/objects/{object}/canvas", a.auth(a.getCanvas))
	mux.HandleFunc("POST /api/v1/projects/{project}/objects/{object}/canvas", a.auth(a.applyCanvas))
	mux.HandleFunc("GET /api/v1/artifacts", a.auth(a.allArtifacts))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts", a.auth(a.listArtifacts))
	mux.HandleFunc("GET /api/v1/projects/{project}/attachments", a.auth(a.resolveAttachment))
	mux.HandleFunc("POST /api/v1/projects/{project}/artifacts", a.auth(a.createArtifact))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts/{artifact}", a.auth(a.getArtifact))
	mux.HandleFunc("DELETE /api/v1/projects/{project}/artifacts/{artifact}", a.auth(a.deleteArtifact))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts/{artifact}/revisions", a.auth(a.listArtifactRevisions))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts/{artifact}/citations", a.auth(a.listArtifactCitations))
	mux.HandleFunc("POST /api/v1/projects/{project}/artifacts/{artifact}/revisions", a.auth(a.updateArtifact))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts/{artifact}/content", a.auth(a.artifactContent))
	mux.HandleFunc("POST /api/v1/projects/{project}/artifacts/{artifact}/grants", a.auth(a.issueGrant))
	mux.HandleFunc("GET /api/v1/projects/{project}/artifacts/{artifact}/page", a.auth(a.getPage))
	mux.HandleFunc("PUT /api/v1/projects/{project}/artifacts/{artifact}/page", a.auth(a.setPage))
	mux.HandleFunc("GET /api/v1/global/entries", a.auth(a.listGlobal))
	mux.HandleFunc("POST /api/v1/global/entries", a.auth(a.createGlobal))
	mux.HandleFunc("GET /api/v1/global/entries/{entry}", a.auth(a.getGlobal))
	mux.HandleFunc("GET /api/v1/global/entries/{entry}/revisions", a.auth(a.globalRevisions))
	mux.HandleFunc("POST /api/v1/global/entries/{entry}/revisions", a.auth(a.updateGlobal))
	mux.HandleFunc("POST /api/v1/global/entries/{entry}/remove", a.auth(a.removeGlobal))
	mux.HandleFunc("POST /api/v1/global/entries/{entry}/restore", a.auth(a.restoreGlobal))
	mux.HandleFunc("POST /api/v1/global/entries/{entry}/restore-revision", a.auth(a.restoreGlobalRevision))
	mux.HandleFunc("PUT "+artifactops.UploadPath+"{token}", a.uploadByLink) // the link is the credential
	mcpHandler := mcpserver.Handler(svc, sem, a.oauth.ResourceMetadataURL(), log, artifactops.Operations(arts, svc, grants, a.uploads))
	for _, m := range []string{"GET", "POST", "DELETE"} { // GET and DELETE answer 405: the server is stateless
		mux.Handle(m+" /mcp", mcpHandler)
	}
	mux.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
	})
	mux.Handle("GET /", webui.Handler())
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

type authedHandler func(http.ResponseWriter, *http.Request, core.Principal)

// auth accepts a bearer token or, only when no Authorization header is sent, a
// session cookie. A cookie never rescues a rejected or empty Authorization header.
// Cookie-authenticated requests that can change state must come from the public origin.
func (a *api) auth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, sent := r.Header["Authorization"]; !sent {
			p, _, ok, err := a.signIn.Session(r.Context(), r)
			if err != nil {
				a.fail(w, r, err)
				return
			}
			if ok {
				if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.signIn.SameOrigin(r) {
					a.wrongOrigin(w)
					return
				}
				next(w, r, p)
				return
			}
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="cellar"`)
			writeError(w, http.StatusUnauthorized, "unauthenticated", "missing bearer token")
			return
		}
		p, err := a.svc.Authenticate(r.Context(), strings.TrimSpace(token))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		next(w, r, p)
	}
}

// wrongOrigin refuses a browser request from another address. The usual cause is the owner
// opening Cellar by IP or another name, so it says where to go; the address is public anyway.
func (a *api) wrongOrigin(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "forbidden", "cross-origin request refused: open Cellar at "+a.signIn.PublicURL())
}

func (a *api) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.db.Ping(ctx); err != nil {
		a.log.Error("health check failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *api) authStatus(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"password_enabled": a.signIn.PasswordEnabled(), "oidc_enabled": a.signIn.OIDCEnabled(),
		"mcp_oauth_enabled": a.oauth.Enabled()}
	if a.signIn.OIDCEnabled() {
		out["login_url"] = webauth.LoginPath
	}
	_, expires, ok, err := a.signIn.Session(r.Context(), r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if ok {
		out["session"] = map[string]any{"expires_at": expires.UTC()}
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	switch {
	case !a.signIn.PasswordEnabled():
		writeError(w, http.StatusNotFound, "not_found", "password sign-in is not enabled")
		return
	case !a.signIn.SameOrigin(r):
		a.wrongOrigin(w)
		return
	case !a.decode(w, r, &in):
		return
	}
	expires, err := a.signIn.PasswordLogin(r.Context(), w, in.Username, in.Password)
	switch {
	case errors.Is(err, webauth.ErrTooManyFailures):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many failed sign-ins, wait a minute")
	case errors.Is(err, core.ErrUnauthenticated):
		writeError(w, http.StatusUnauthorized, "unauthenticated", "wrong username or password")
	case err != nil:
		a.fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"expires_at": expires.UTC()})
	}
}

// oauthParams reads the authorization request that the web view passes on for the owner.
func (a *api) oauthParams(w http.ResponseWriter, p core.Principal, raw string) (oauthserver.Request, bool) {
	if !p.IsOwner() {
		writeError(w, http.StatusForbidden, "forbidden", "only the owner can do this")
		return oauthserver.Request{}, false
	}
	if !a.oauth.Enabled() {
		writeError(w, http.StatusNotFound, "not_found", "MCP sign-in is not enabled")
		return oauthserver.Request{}, false
	}
	q, err := url.ParseQuery(raw)
	if err == nil {
		var req oauthserver.Request
		if req, err = a.oauth.Parse(q); err == nil {
			return req, true
		}
	}
	writeError(w, http.StatusBadRequest, "invalid", err.Error())
	return oauthserver.Request{}, false
}

func (a *api) oauthRequest(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if req, ok := a.oauthParams(w, p, r.URL.Query().Get("request")); ok {
		writeJSON(w, http.StatusOK, map[string]string{"client_name": req.ClientName, "redirect_uri": req.RedirectURI})
	}
}

func (a *api) oauthDecision(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Request string `json:"request"`
		Allow   bool   `json:"allow"`
		core.OAuthApproval
	}
	if !a.decode(w, r, &in) {
		return
	}
	req, ok := a.oauthParams(w, p, in.Request)
	if !ok {
		return
	}
	if !in.Allow {
		writeJSON(w, http.StatusOK, map[string]string{"redirect_to": a.oauth.Deny(req)})
		return
	}
	to, err := a.oauth.Approve(r.Context(), p, req, in.OAuthApproval)
	a.respond(w, r, http.StatusOK, map[string]string{"redirect_to": to}, err)
}

func (a *api) logout(w http.ResponseWriter, r *http.Request) {
	switch {
	case !a.signIn.Enabled():
		writeError(w, http.StatusNotFound, "not_found", "no sign-in with a session is enabled")
	case !a.signIn.SameOrigin(r):
		a.wrongOrigin(w)
	default:
		a.signIn.Logout(w, r)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *api) me(w http.ResponseWriter, r *http.Request, p core.Principal) {
	out := struct {
		core.Principal
		Preferences *core.Preferences `json:"preferences,omitempty"`
		Version     string            `json:"version,omitempty"` // of this server, for the owner's Settings
	}{Principal: p}
	var err error
	if p.IsOwner() {
		out.Version = mcpserver.Version
		out.Preferences, err = a.svc.Preferences(r.Context(), p)
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *api) setPreferences(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.Preferences
	if !a.decode(w, r, &in) {
		return
	}
	a.respond(w, r, http.StatusOK, in, a.svc.SetPreferences(r.Context(), p, in))
}

// download sends everything the owner has as a ZIP of readable files.
func (a *api) download(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if !p.IsOwner() {
		a.fail(w, r, core.ErrForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="cellar-`+time.Now().UTC().Format(time.DateOnly)+`.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	if err := download.Write(r.Context(), &patientWriter{w, http.NewResponseController(w)}, a.svc, a.arts, p); err != nil {
		if r.Context().Err() == nil {
			a.log.Error("download failed", "err", err)
		}
		panic(http.ErrAbortHandler) // part of it may be sent: the browser must see a failed download
	}
}

// patientWriter gives each write a minute, as the server's own limit covers a whole response.
type patientWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (p *patientWriter) Write(b []byte) (int, error) {
	p.rc.SetWriteDeadline(time.Now().Add(time.Minute)) // unsupported only in tests
	return p.w.Write(b)
}

func (a *api) listClients(w http.ResponseWriter, r *http.Request, p core.Principal) {
	clients, err := a.svc.ListClients(r.Context(), p)
	a.respond(w, r, http.StatusOK, map[string]any{"clients": clients}, err)
}

func (a *api) createClient(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Name   string `json:"name"`
		Access string `json:"access"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	client, token, err := a.svc.CreateClient(r.Context(), p, in.Name, in.Access)
	a.respond(w, r, http.StatusCreated, map[string]any{"client": client, "token": token}, err)
}

func (a *api) setClientAccess(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Access string `json:"access"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	a.respond(w, r, http.StatusNoContent, nil, a.svc.SetClientAccess(r.Context(), p, r.PathValue("id"), in.Access))
}

func (a *api) revokeClient(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.respond(w, r, http.StatusNoContent, nil, a.svc.RevokeClient(r.Context(), p, r.PathValue("id")))
}

func (a *api) listProjects(w http.ResponseWriter, r *http.Request, p core.Principal) {
	projects, err := a.svc.ListProjects(r.Context(), p)
	a.respond(w, r, http.StatusOK, map[string]any{"projects": projects}, err)
}

func (a *api) createProject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	project, err := a.svc.CreateProject(r.Context(), p, in.Slug, in.Name)
	a.respond(w, r, http.StatusCreated, project, err)
}

func (a *api) updateProject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	project, err := a.svc.UpdateProject(r.Context(), p, r.PathValue("project"), in.Slug, in.Name)
	a.respond(w, r, http.StatusOK, project, err)
}

func (a *api) deleteProject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.respond(w, r, http.StatusNoContent, nil, a.svc.DeleteProject(r.Context(), p, r.PathValue("project")))
}

func (a *api) listTrash(w http.ResponseWriter, r *http.Request, p core.Principal) {
	list, err := a.svc.Trash(r.Context(), p)
	a.respond(w, r, http.StatusOK, map[string]any{"items": list}, err)
}

func (a *api) restoreTrash(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.respond(w, r, http.StatusNoContent, nil, a.svc.Restore(r.Context(), p, r.PathValue("id")))
}

func (a *api) purgeTrash(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.respond(w, r, http.StatusNoContent, nil, a.svc.Purge(r.Context(), p, r.PathValue("id")))
}

func (a *api) changeLog(w http.ResponseWriter, r *http.Request, p core.Principal) {
	q, ok := strictQuery(w, r, "project", "before", "limit")
	if !ok {
		return
	}
	before, limit := 0, 50
	for name, v := range map[string]*int{"before": &before, "limit": &limit} {
		if !q.Has(name) {
			continue
		}
		n, err := strconv.Atoi(q.Get(name))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid", name+" must be an integer")
			return
		}
		*v = n
	}
	list, err := a.svc.Log(r.Context(), p, q.Get("project"), int64(before), limit)
	a.respond(w, r, http.StatusOK, map[string]any{"changes": list}, err)
}

func (a *api) revertChange(w http.ResponseWriter, r *http.Request, p core.Principal) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	a.respond(w, r, http.StatusNoContent, nil, a.svc.Revert(r.Context(), p, id))
}

func (a *api) getProject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	project, err := a.svc.GetProject(r.Context(), p, r.PathValue("project"))
	a.respond(w, r, http.StatusOK, project, err)
}

func (a *api) history(w http.ResponseWriter, r *http.Request, p core.Principal) {
	before, limit, ok := historyQuery(w, r)
	if !ok {
		return
	}
	list, err := a.svc.History(r.Context(), p, r.PathValue("project"), before, limit+1)
	out := map[string]any{"changes": list}
	if len(list) > limit {
		last := list[limit-1]
		out["changes"], out["next_before"] = list[:limit], core.HistoryCursor(last.CreatedAt, last.ObjectID, last.Revision)
	}
	a.respond(w, r, http.StatusOK, out, err)
}

// historyQuery reads the page of a history: 100 revisions unless limit says otherwise.
func historyQuery(w http.ResponseWriter, r *http.Request) (string, int, bool) {
	q, ok := strictQuery(w, r, "before", "limit")
	if !ok {
		return "", 0, false
	}
	limit := 100
	if q.Has("limit") {
		if limit, ok = pageLimit(w, q.Get("limit"), 500); !ok {
			return "", 0, false
		}
	}
	return q.Get("before"), limit, true
}

func pageLimit(w http.ResponseWriter, v string, most int) (int, bool) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > most {
		writeError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("limit must be 1 to %d", most))
		return 0, false
	}
	return n, true
}

func (a *api) listObjects(w http.ResponseWriter, r *http.Request, p core.Principal) {
	q := r.URL.Query()
	opt := core.ListOptions{Type: q.Get("type"), IncludeRemoved: q.Get("include_removed") == "true", Excerpts: q.Get("excerpt") == "true", After: q.Get("after")}
	limit := 0
	if q.Has("limit") {
		var ok bool
		if limit, ok = pageLimit(w, q.Get("limit"), 500); !ok {
			return
		}
		opt.Limit = limit + 1 // one more tells whether another page exists
	}
	list, err := a.svc.ListObjectsPage(r.Context(), p, r.PathValue("project"), opt)
	out := map[string]any{"objects": list}
	if limit > 0 && len(list) > limit {
		out["objects"], out["next_after"] = list[:limit], list[limit-1].ObjectID
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *api) createObject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.Draft
	if !a.decode(w, r, &in) {
		return
	}
	o, err := a.svc.CreateObject(r.Context(), p, r.PathValue("project"), r.Header.Get("Idempotency-Key"), in)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) getObject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	o, err := a.svc.GetObject(r.Context(), p, r.PathValue("project"), r.PathValue("object"), rev)
	a.respond(w, r, http.StatusOK, o, err)
}

func (a *api) listCitations(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.citations(w, r, p, r.PathValue("object"), a.svc.Citations)
}

func (a *api) listArtifactCitations(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.citations(w, r, p, r.PathValue("artifact"), a.svc.ArtifactCitations)
}

// citations answers with one page of what list finds citing id.
func (a *api) citations(w http.ResponseWriter, r *http.Request, p core.Principal, id string,
	find func(context.Context, core.Principal, string, string, string, int) ([]core.Citation, error)) {
	q, limit := r.URL.Query(), 100
	if q.Has("limit") {
		var ok bool
		if limit, ok = pageLimit(w, q.Get("limit"), 500); !ok {
			return
		}
	}
	list, err := find(r.Context(), p, r.PathValue("project"), id, q.Get("after"), limit+1)
	out := map[string]any{"citations": list}
	if len(list) > limit { // one more tells whether another page exists
		out["citations"], out["next_after"] = list[:limit], list[limit-1].ObjectID
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *api) listOutdatedCitations(w http.ResponseWriter, r *http.Request, p core.Principal) {
	q, limit := r.URL.Query(), 100
	if q.Has("limit") {
		var ok bool
		if limit, ok = pageLimit(w, q.Get("limit"), 500); !ok {
			return
		}
	}
	list, err := a.svc.OutdatedCitations(r.Context(), p, r.PathValue("project"), q.Get("after"), limit+1)
	out := map[string]any{"citations": list}
	if len(list) > limit { // one more tells whether another page exists
		out["citations"], out["next_after"] = list[:limit], list[limit-1].Cursor()
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *api) readSection(w http.ResponseWriter, r *http.Request, p core.Principal) {
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	sec, err := a.svc.ReadSection(r.Context(), p, r.PathValue("project"), r.PathValue("object"), rev, r.URL.Query().Get("name"))
	a.respond(w, r, http.StatusOK, sec, err)
}

func (a *api) listRevisions(w http.ResponseWriter, r *http.Request, p core.Principal) {
	revs, err := a.svc.ListRevisions(r.Context(), p, r.PathValue("project"), r.PathValue("object"))
	a.respond(w, r, http.StatusOK, map[string]any{"revisions": revs}, err)
}

func (a *api) updateObject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		ExpectedRevision int `json:"expected_revision"`
		core.Draft
	}
	if !a.decode(w, r, &in) {
		return
	}
	o, err := a.svc.UpdateObject(r.Context(), p, r.PathValue("project"), r.PathValue("object"),
		r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.Draft)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) undoObject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.changeRevision(w, r, p, a.svc.UndoObject)
}

type restoreRevisionIn struct {
	ExpectedRevision int `json:"expected_revision"`
	Revision         int `json:"revision"`
}

func (a *api) restoreRevision(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in restoreRevisionIn
	if !a.decode(w, r, &in) {
		return
	}
	o, err := a.svc.RestoreRevision(r.Context(), p, r.PathValue("project"), r.PathValue("object"),
		r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.Revision)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) deleteObject(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.changeRevision(w, r, p, a.svc.DeleteObject)
}

func (a *api) changeRevision(w http.ResponseWriter, r *http.Request, p core.Principal,
	fn func(context.Context, core.Principal, string, string, string, int) (core.Object, error)) {
	var in struct {
		ExpectedRevision int `json:"expected_revision"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	o, err := fn(r.Context(), p, r.PathValue("project"), r.PathValue("object"),
		r.Header.Get("Idempotency-Key"), in.ExpectedRevision)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) createCanvas(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		Type   string      `json:"type"`
		Title  string      `json:"title"`
		Canvas core.Canvas `json:"canvas"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	o, err := a.svc.CreateCanvas(r.Context(), p, r.PathValue("project"), r.Header.Get("Idempotency-Key"), in.Type, in.Title, in.Canvas)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) getCanvas(w http.ResponseWriter, r *http.Request, p core.Principal) {
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	o, err := a.svc.GetCanvas(r.Context(), p, r.PathValue("project"), r.PathValue("object"), rev)
	a.respond(w, r, http.StatusOK, o, err)
}

func (a *api) applyCanvas(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		ExpectedRevision int `json:"expected_revision"`
		core.CanvasChange
	}
	if !a.decode(w, r, &in) {
		return
	}
	o, err := a.svc.ApplyCanvas(r.Context(), p, r.PathValue("project"), r.PathValue("object"),
		r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.CanvasChange)
	a.respond(w, r, http.StatusCreated, o, err)
}

func (a *api) search(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	res, err := a.svc.HybridSearch(r.Context(), p, r.PathValue("project"), r.URL.Query().Get("q"), limit, a.sem)
	a.respond(w, r, http.StatusOK, res, err)
}

func (a *api) searchAll(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	res, err := a.svc.SearchAll(r.Context(), p, r.URL.Query().Get("q"), limit)
	a.respond(w, r, http.StatusOK, res, err)
}

// context writes the service payload byte for byte, so its token count stays exact.
func (a *api) context(w http.ResponseWriter, r *http.Request, p core.Principal) {
	maxTokens, ok := intParam(w, r, "max_tokens")
	if !ok {
		return
	}
	payload, err := a.svc.HybridContext(r.Context(), p, r.PathValue("project"), r.URL.Query().Get("task"), maxTokens, a.sem)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(payload)
}

// intParam reads an optional positive integer query parameter, where absent means 0.
func intParam(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "invalid", name+" must be a positive integer")
		return 0, false
	}
	return n, true
}

// revisionParam accepts a positive revision. An omitted or empty value returns 0 for the current revision.
func revisionParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	return intParam(w, r, "revision")
}

// decode reads exactly one JSON object with known fields into v, or writes an error response.
func (a *api) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	message := "body must contain a single JSON object"
	if err != nil {
		message = err.Error()
	} else if err = dec.Decode(&struct{}{}); err == io.EOF {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body is too large")
	} else {
		writeError(w, http.StatusBadRequest, "invalid_json", message)
	}
	return false
}

func (a *api) respond(w http.ResponseWriter, r *http.Request, status int, body any, err error) {
	switch {
	case err != nil:
		a.fail(w, r, err)
	case status == http.StatusNoContent:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, body)
	}
}

func (a *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	var stale *core.ConflictError
	switch {
	case r.Context().Err() != nil: // the caller left, so nobody reads an answer and nothing went wrong here
	case errors.Is(err, core.ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="cellar", error="invalid_token"`)
		writeError(w, http.StatusUnauthorized, "unauthenticated", "invalid or revoked token")
	case errors.Is(err, core.ErrNoGlobalAccess), errors.Is(err, core.ErrReadOnly), errors.Is(err, core.ErrNeedsFull):
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, core.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "only the owner can do this")
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "conflict", "message": err.Error(), "current_revision": stale.CurrentRevision}})
	case errors.Is(err, core.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, core.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.Is(err, delivery.ErrTooManyGrants):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "too many active artifact links, retry later")
	case errors.Is(err, core.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, semantic.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the server is shutting down")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "timeout", "the request took too long")
	default:
		a.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
