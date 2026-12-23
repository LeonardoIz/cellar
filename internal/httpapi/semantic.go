package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/semantic"
)

// semanticTimeout bounds an owner change, including the wait for the change
// lock and both provider calls of a test, so the reply is written before the server's
// 60-second WriteTimeout. A var so tests can shorten it.
var semanticTimeout = 45 * time.Second

func (a *api) semanticStatus(w http.ResponseWriter, r *http.Request, p core.Principal) {
	st, err := a.sem.Status(r.Context(), p)
	a.respond(w, r, http.StatusOK, st, err)
}

func (a *api) testSemantic(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.changeSemantic(w, r, p, a.sem.Test)
}

func (a *api) activateSemantic(w http.ResponseWriter, r *http.Request, p core.Principal) {
	a.changeSemantic(w, r, p, a.sem.Activate)
}

func (a *api) disableSemantic(w http.ResponseWriter, r *http.Request, p core.Principal) {
	ctx, cancel := context.WithTimeout(r.Context(), semanticTimeout)
	defer cancel()
	a.semanticResult(w, r, p, a.sem.Disable(ctx, p))
}

// saveSemanticProfile stores a provider with its key. No response ever carries the key.
func (a *api) saveSemanticProfile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if !p.IsOwner() {
		a.fail(w, r, core.ErrForbidden)
		return
	}
	var in struct {
		Provider       string `json:"provider"`
		Endpoint       string `json:"endpoint"`
		Model          string `json:"model"`
		Dimensions     int    `json:"dimensions"`
		SendDimensions bool   `json:"request_dimensions"`
		APIKey         string `json:"api_key"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), semanticTimeout)
	defer cancel()
	a.semanticResult(w, r, p, a.sem.SaveProfile(ctx, p, core.EmbeddingProfile{Name: r.PathValue("name"), Provider: in.Provider,
		Endpoint: in.Endpoint, Model: in.Model, Dimensions: in.Dimensions, SendDimensions: in.SendDimensions, APIKey: in.APIKey}))
}

func (a *api) deleteSemanticProfile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	ctx, cancel := context.WithTimeout(r.Context(), semanticTimeout)
	defer cancel()
	a.semanticResult(w, r, p, a.sem.DeleteProfile(ctx, p, r.PathValue("name")))
}

// changeSemantic runs change for the profile named in the body, which carries nothing else:
// a test sends the fixed sample to the stored address, never text or an address from it.
func (a *api) changeSemantic(w http.ResponseWriter, r *http.Request, p core.Principal,
	change func(context.Context, core.Principal, string) error) {
	if !p.IsOwner() {
		a.fail(w, r, core.ErrForbidden)
		return
	}
	var in struct {
		Profile string `json:"profile"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Profile) == "" {
		writeError(w, http.StatusBadRequest, "invalid", "profile is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), semanticTimeout)
	defer cancel()
	a.semanticResult(w, r, p, change(ctx, p, in.Profile))
}

// semanticResult reports the category of this attempt without reading mutable test status.
func (a *api) semanticResult(w http.ResponseWriter, r *http.Request, p core.Principal, err error) {
	var failure *semantic.TestFailure
	if errors.As(err, &failure) {
		writeError(w, http.StatusBadGateway, "test_failed", "embedding profile test failed: "+failure.Category)
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.semanticStatus(w, r, p)
}
