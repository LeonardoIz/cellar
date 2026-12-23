package httpapi

import (
	"context"
	"net/http"

	"github.com/LeonardoIz/cellar/internal/core"
)

func (a *api) listGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	q := r.URL.Query()
	entries, err := a.svc.ListGlobal(r.Context(), p, q.Get("kind"), q.Get("include_removed") == "true", "", 0)
	if err == nil && q.Get("excerpt") == "true" {
		err = a.svc.ExcerptGlobal(r.Context(), entries)
	}
	a.respond(w, r, http.StatusOK, map[string]any{"entries": entries}, err)
}

func (a *api) createGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.GlobalDraft
	if !a.decode(w, r, &in) {
		return
	}
	e, err := a.svc.CreateGlobal(r.Context(), p, r.Header.Get("Idempotency-Key"), in)
	a.respond(w, r, http.StatusCreated, e, err)
}

func (a *api) getGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	rev, ok := revisionParam(w, r)
	if !ok {
		return
	}
	e, err := a.svc.GetGlobal(r.Context(), p, r.PathValue("entry"), rev)
	a.respond(w, r, http.StatusOK, e, err)
}

func (a *api) globalRevisions(w http.ResponseWriter, r *http.Request, p core.Principal) {
	revs, err := a.svc.GlobalRevisions(r.Context(), p, r.PathValue("entry"))
	a.respond(w, r, http.StatusOK, map[string]any{"revisions": revs}, err)
}

func (a *api) updateGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in struct {
		ExpectedRevision int `json:"expected_revision"`
		core.GlobalDraft
	}
	if !a.decode(w, r, &in) {
		return
	}
	e, err := a.svc.UpdateGlobal(r.Context(), p, r.PathValue("entry"), r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.GlobalDraft)
	a.respond(w, r, http.StatusCreated, e, err)
}

func (a *api) removeGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.setGlobalRemoved(w, r, p, a.svc.RemoveGlobal)
}

func (a *api) restoreGlobal(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.setGlobalRemoved(w, r, p, a.svc.RestoreGlobal)
}

func (a *api) restoreGlobalRevision(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in restoreRevisionIn
	if !a.decode(w, r, &in) {
		return
	}
	e, err := a.svc.RestoreGlobalRevision(r.Context(), p, r.PathValue("entry"),
		r.Header.Get("Idempotency-Key"), in.ExpectedRevision, in.Revision)
	a.respond(w, r, http.StatusCreated, e, err)
}

func (a *api) setGlobalRemoved(w http.ResponseWriter, r *http.Request, p core.Principal,
	fn func(context.Context, core.Principal, string, string, int) (core.GlobalEntry, error)) {
	var in struct {
		ExpectedRevision int `json:"expected_revision"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	e, err := fn(r.Context(), p, r.PathValue("entry"), r.Header.Get("Idempotency-Key"), in.ExpectedRevision)
	a.respond(w, r, http.StatusCreated, e, err)
}

func (a *api) overview(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	ov, err := a.svc.Overview(r.Context(), p, r.URL.Query().Get("project"), limit)
	a.respond(w, r, http.StatusOK, ov, err)
}
